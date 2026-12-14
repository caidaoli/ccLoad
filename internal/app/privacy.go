package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"time"

	"ccLoad/internal/cooldown"
	"ccLoad/internal/model"
	"ccLoad/internal/privacy"

	"github.com/gin-gonic/gin"
)

const privacySettingKey = "privacy_redaction"

var errPrivacyMasking = errors.New("privacy masking failed; request was not sent")

type privacyContextKey struct{}

func withPrivacySession(ctx context.Context, session *privacy.Session) context.Context {
	if session == nil {
		return ctx
	}
	return context.WithValue(ctx, privacyContextKey{}, session)
}

func parsePrivacyPolicy(raw string) (*privacy.Policy, error) {
	config, err := privacy.ParseConfig(raw)
	if err != nil {
		return nil, err
	}
	return privacy.NewPolicy(config)
}

/**
 * @brief 在 HTTP 请求或 WebSocket 回合开始时固定令牌的有效策略，所有重试沿用同一会话。
 * @param c 已认证的代理请求。
 * @return 按令牌隔离的会话，未启用且没有旧映射时为 nil。
 */
func (s *Server) privacySession(c *gin.Context) *privacy.Session {
	policy := s.privacyPolicy.Load()
	switch s.authService.tokenPrivacyModeFromGin(c) {
	case model.TokenPrivacyModeOn:
		policy = policy.WithEnabled(true)
	case model.TokenPrivacyModeOff:
		policy = policy.WithEnabled(false)
	}
	scope := c.GetString("token_hash")
	if !policy.Enabled() && (scope == "" || !s.privacyEngine.HasMappings(scope)) {
		return nil
	}
	if scope == "" {
		// No authenticated identity must never share a reversible dictionary.
		return privacy.NewEngine().RequestSession("", policy)
	}
	return s.privacyEngine.RequestSession(scope, policy)
}

/**
 * @brief 仅保留拦截类型，丢弃可能包含原文的外层错误和内部错误。
 * @param err 脱敏阶段返回的错误。
 * @return 可安全返回给客户端的错误。
 */
func privacyRequestError(err error) error {
	if blocked, ok := errors.AsType[*privacy.BlockedError](err); ok {
		return blocked
	}
	return errPrivacyMasking
}

/**
 * @brief 统计并记录一次隐私拒绝外发，返回可回给客户端的错误。
 * @param reqCtx 请求上下文；须已填入日志所需的模型、令牌、协议、客户端 IP 与开始时间
 * @param err 脱敏或映射提交返回的错误
 * @return 客户端可见错误，见 privacyRequestError
 * @note 递增拦截计数并异步写日志（含脱敏耗时）；skipProxyLog 时由外层统一落日志。
 *       日志不带渠道，避免本地拒绝计入渠道成功率与健康度。
 */
func (s *Server) rejectPrivacyRequest(reqCtx *proxyRequestContext, err error) error {
	clientErr := privacyRequestError(err)
	s.privacyStats.blocked.Add(1)
	if !reqCtx.skipProxyLog {
		s.addProxyLog(reqCtx, &model.LogEntry{
			Time:           model.JSONTime{Time: reqCtx.startTime},
			Model:          reqCtx.requestLogModel(),
			LogSource:      model.LogSourceProxy,
			AuthTokenID:    reqCtx.tokenID,
			ClientProtocol: string(reqCtx.clientProtocol),
			StatusCode:     http.StatusBadRequest,
			Message:        "local: " + clientErr.Error(),
			Duration:       time.Since(reqCtx.startTime).Seconds(),
			IsStreaming:    reqCtx.isStreaming,
			ClientIP:       reqCtx.clientIP,
		})
	}
	return clientErr
}

/**
 * @brief 生成隐私拒绝外发的尝试结果，交由最终响应按客户端协议成形。
 * @param reqCtx 请求上下文
 * @param err 脱敏或映射提交返回的错误
 * @return 400 本地失败结果；无响应头，body 为 {"error": ...}，不重试、不冷却
 */
func (s *Server) privacyRejectedResult(reqCtx *proxyRequestContext, err error) *proxyResult {
	body, _ := json.Marshal(gin.H{"error": s.rejectPrivacyRequest(reqCtx, err).Error()})
	return &proxyResult{
		status:          http.StatusBadRequest,
		body:            body,
		nextAction:      cooldown.ActionReturnClient,
		proxyLogWritten: !reqCtx.skipProxyLog,
	}
}

/**
 * @brief 判断是否应停止当前尝试且不触发渠道重试或冷却。
 * @param err 外发准备阶段的错误。
 * @return 是否因隐私策略或脱敏失败而拒绝外发。
 */
func isPrivacyRequestError(err error) bool {
	return errors.Is(err, errPrivacyMasking) || errors.Is(err, privacy.ErrBlocked)
}

/**
 * @brief 处理请求 JSON 中的签名思考重放，并按会话策略遮蔽请求正文。
 * @param session 当前脱敏会话，nil 时仅处理签名思考重放。
 * @param body 请求正文。
 * @param contentType 请求的 Content-Type，省略时按 JSON 处理。
 * @return 处理后的请求正文。
 * @return 重放、格式或遮蔽失败时的错误，成功为 nil。
 */
func maskPrivacyBody(session *privacy.Session, body []byte, contentType string) ([]byte, error) {
	if len(body) == 0 {
		return body, nil
	}
	enabled := session != nil && session.Enabled()
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil && contentType != "" {
		if !enabled {
			return body, nil
		}
		return nil, errors.New("privacy masking requires a valid Content-Type")
	}
	if mediaType == "" || mediaType == "application/json" || strings.HasSuffix(mediaType, "+json") {
		return session.MaskJSON(body)
	}
	if !enabled {
		return body, nil
	}
	if mediaType != "multipart/form-data" {
		if strings.HasPrefix(mediaType, "text/") {
			masked, maskErr := session.MaskText(string(body))
			return []byte(masked), maskErr
		}
		return nil, errors.New("privacy masking does not support this request Content-Type")
	}
	var output bytes.Buffer
	writer := multipart.NewWriter(&output)
	if err := writer.SetBoundary(params["boundary"]); err != nil {
		return nil, errors.New("privacy masking requires a valid multipart boundary")
	}
	reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, readErr := reader.NextRawPart()
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, errors.New("privacy masking could not read multipart request")
		}
		data, readErr := io.ReadAll(part)
		_ = part.Close()
		if readErr != nil {
			return nil, errors.New("privacy masking could not read multipart field")
		}
		if part.FileName() == "" && (part.FormName() == "prompt" || part.FormName() == "text" || part.FormName() == "input") {
			masked, maskErr := session.MaskText(string(data))
			if maskErr != nil {
				return nil, maskErr
			}
			data = []byte(masked)
		}
		dest, writeErr := writer.CreatePart(part.Header)
		if writeErr != nil {
			return nil, writeErr
		}
		if _, writeErr = dest.Write(data); writeErr != nil {
			return nil, writeErr
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

// Keep Gin's status/size bookkeeping on the underlying writer while routing all
// body writes through the same restorer used by the WebSocket SSE bridge.
type privacyGinWriter struct {
	gin.ResponseWriter
	output *privacyResponseWriter
}

func (w *privacyGinWriter) Write(data []byte) (int, error)       { return w.output.Write(data) }
func (w *privacyGinWriter) WriteString(data string) (int, error) { return w.Write([]byte(data)) }
func (w *privacyGinWriter) WriteHeader(status int)               { w.output.WriteHeader(status) }
func (w *privacyGinWriter) Flush()                               { w.output.Flush() }
func (w *privacyGinWriter) Unwrap() http.ResponseWriter          { return w.output }

func privacySessionFromContext(ctx context.Context) *privacy.Session {
	session, _ := ctx.Value(privacyContextKey{}).(*privacy.Session)
	return session
}

/**
 * @brief 在最终外发正文上遮蔽渠道规则与协议改写引入的文本。
 * @param ctx 携带入口脱敏会话的请求上下文。
 * @param body 准备外发的正文。
 * @param contentType 正文的 Content-Type，省略时按 JSON 处理。
 * @return 处理后的正文；禁用脱敏时直接返回正文。
 * @return 策略拒绝时返回可匹配 privacy.ErrBlocked 的错误，其他处理失败返回 errPrivacyMasking，成功为 nil。
 */
func maskPrivacyBodyFromContext(ctx context.Context, body []byte, contentType string) ([]byte, error) {
	session := privacySessionFromContext(ctx)
	if session == nil || !session.Enabled() {
		return body, nil
	}
	masked, err := maskPrivacyBody(session, body, contentType)
	if err != nil {
		return nil, privacyRequestError(err)
	}
	return masked, nil
}
