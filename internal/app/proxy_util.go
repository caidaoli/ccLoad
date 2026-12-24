package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"ccLoad/internal/cooldown"
	"ccLoad/internal/model"
	"ccLoad/internal/privacy"
	"ccLoad/internal/protocol"
	"ccLoad/internal/util"

	"github.com/bytedance/sonic"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const anthropicBillingHeaderPrefix = "x-anthropic-billing-header:"

// ============================================================================
// 常量定义
// ============================================================================

// 常量定义（HTTP状态码统一引用 util 包）
const (
	// HTTP状态码（引用 util 包统一定义）
	StatusClientClosedRequest = util.StatusClientClosedRequest // 499 客户端取消请求

	// 缓冲区大小
	StreamBufferSize = 32 * 1024 // 流式传输缓冲区（32KB，大文件传输）
	SSEBufferSize    = 4 * 1024  // SSE流式传输缓冲区（4KB，优化实时响应）
)

/**
 * @brief 零拷贝解析 JSON 字节为 gjson 结果。
 * @param data JSON 字节；结果直接引用其底层内存。
 * @return 解析结果；data 为空时返回零值结果。
 * @note 使用结果期间不得修改 data，也不得在 data 失效后保留结果；gjson.ParseBytes 会整份复制，大响应事件开销过高。
 */
func parseJSONBytesNoCopy(data []byte) gjson.Result {
	return gjson.Parse(unsafe.String(unsafe.SliceData(data), len(data)))
}

func writeResponseWithHeaders(w http.ResponseWriter, status int, hdr http.Header, body []byte) {
	disableResponseWriteTimeout(w, "最终响应")

	if hdr != nil {
		filterAndWriteResponseHeaders(w, hdr)
	} else if len(body) > 0 {
		// [FIX] 网络/内部错误场景：failure 可能没有 header，设置默认 Content-Type
		// - body 看起来像 JSON：按 JSON 返回
		// - 否则：按纯文本返回
		if looksLikeJSON(body) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
		} else {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		}
	}
	w.WriteHeader(status)
	if len(body) > 0 {
		_, _ = w.Write(body)
	}
}

/**
 * @brief OpenAI 兼容的代理错误详情，同时用于 Responses WebSocket 错误帧。
 */
type openAIProxyErrorBody struct {
	RetryAfter   int    `json:"retry_after,omitempty"`
	Message      string `json:"message"`
	Type         string `json:"type"`
	Code         string `json:"code"`
	Param        string `json:"param,omitempty"`
	Setting      string `json:"setting,omitempty"`
	SettingValue int64  `json:"setting_value,omitempty"`
	Current      int64  `json:"current,omitempty"`
	Unit         string `json:"unit,omitempty"`
}

/**
 * @brief 在候选耗尽时区分访问限制、未配置模型和已配置模型暂不可用。
 * @param ctx 路由请求上下文，含渠道授权筛选结果。
 * @param modelName 筛选候选时使用的路由模型。
 * @param clientProtocol 客户端协议，决定查询哪个模型池。
 * @return 客户端应收到的状态码。
 * @return 可直接用于 OpenAI 兼容响应的错误详情。
 */
func (s *Server) noRouteError(ctx context.Context, modelName string, clientProtocol protocol.Protocol) (int, openAIProxyErrorBody) {
	if channelRestrictionDeniedFromContext(ctx) {
		return http.StatusForbidden, openAIProxyErrorBody{Type: "invalid_request_error", Code: "permission_denied", Message: "no allowed upstream channel for this token"}
	}
	if !s.modelConfigured(ctx, modelName, clientProtocol) {
		return http.StatusNotFound, openAIProxyErrorBody{Type: "invalid_request_error", Code: "model_not_found", Param: "model", Message: fmt.Sprintf("model not found: %s", modelName)}
	}
	return http.StatusServiceUnavailable, openAIProxyErrorBody{Type: "server_error", Code: "upstream_unavailable", Message: "no available upstream (all cooled or none)"}
}

// writeLocalProxyError 写网关自身产生的错误：Anthropic 客户端按官方错误体
// 返回，便于 SDK 按 error.type 分支；其他协议保持既有 {"error": "..."} 形状。
func writeLocalProxyError(c *gin.Context, status int, message string) {
	if clientProtocol, _ := clientRequestMetadata(c); clientProtocol == protocol.Anthropic {
		c.JSON(status, anthropicErrorBody(status, message))
		return
	}
	c.JSON(status, gin.H{"error": message})
}

func anthropicErrorBody(status int, message string) gin.H {
	return gin.H{"type": "error", "error": gin.H{"type": anthropicErrorType(status), "message": message}}
}

/**
 * @brief Formats a Google context overflow for Claude Code's automatic compaction.
 * @param reqCtx Client and actual upstream protocol for this attempt.
 * @param status Proxy status derived from the upstream HTTP response or SSE event.
 * @param body Original upstream error payload.
 * @return Claude-compatible message, or an empty string if this error should stay unchanged.
 */
func anthropicGoogleInputTokenLimitMessage(reqCtx *proxyRequestContext, status int, body []byte) string {
	if reqCtx.clientProtocol != protocol.Anthropic || reqCtx.upstreamProtocol != protocol.Gemini || status != http.StatusBadRequest {
		return ""
	}
	message := util.GoogleInputTokenLimitMessage(body)
	if message == "" || strings.HasPrefix(strings.ToLower(message), "prompt is too long:") {
		return message
	}
	return "prompt is too long: " + message
}

func anthropicErrorType(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusPaymentRequired:
		return "billing_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return "timeout_error"
	case http.StatusServiceUnavailable, 529:
		return "overloaded_error"
	}
	if status >= 500 {
		return "api_error"
	}
	return "invalid_request_error"
}

/**
 * @brief 在已提交的 Anthropic SSE 流末尾写入与真实状态对应的 error 事件。
 * @param w 正在发送响应的客户端连接。
 * @param status 网关判定的上游错误状态。
 * @param message 错误说明。
 */
func writeAnthropicStreamErrorEvent(w http.ResponseWriter, status int, message string) {
	encoded, err := json.Marshal(anthropicErrorBody(status, message))
	if err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "event: error\ndata: %s\n\n", encoded); err != nil {
		return
	}
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

/**
 * @brief 记录 Responses 流的事件位置和可供下一轮恢复的终态。
 */
type responsesStreamCursor struct {
	responseID   string                       ///< 最先观察到的响应 ID，补写失败事件时沿用。
	nextSequence int64                        ///< 补写事件的下一个序号。
	turn         responsesWebsocketTurnResult ///< 转换后的成功终态，供执行会话续轮。
}

/**
 * @brief 从下游 Responses 事件更新流位置并保存成功终态。
 * @param event 下游 Responses 事件；不保留其输入缓冲。
 * @param terminalType 规范化终态名，普通事件为空。
 */
func (c *responsesStreamCursor) observe(event gjson.Result, terminalType string) {
	if seq := event.Get("sequence_number"); seq.Exists() {
		c.nextSequence = seq.Int() + 1
	}
	if c.responseID == "" {
		c.responseID = strings.Clone(event.Get("response.id").String())
	}
	if isSuccessfulResponsesTerminal(terminalType) {
		if response := event.Get("response"); response.IsObject() {
			c.turn = responsesWebsocketTurnFromResponse(response)
		}
	}
}

/**
 * @brief 在已开启的 Responses SSE 流末尾追加失败终态，保留上游错误类型和错误码。
 * @param w 下游 HTTP 响应。
 * @param cursor 已发出的响应 ID 与事件序号，只有保活时为零值。
 * @param body 上游错误正文，断流时可为空。
 */
func writeResponsesStreamFailedEvent(w http.ResponseWriter, cursor responsesStreamCursor, body []byte) {
	payload := []byte(`{"type":"response.failed","sequence_number":0,"response":{"id":"","object":"response","status":"failed","error":{"type":"server_error","code":"upstream_stream_interrupted","message":"","param":null}}}`)
	payload, _ = sjson.SetBytes(payload, "sequence_number", cursor.nextSequence)
	payload, _ = sjson.SetBytes(payload, "response.id", cursor.responseID)
	payload, _ = sjson.SetBytes(payload, "response.error.message", committedStreamFailureMessage(body))
	event := gjson.ParseBytes(body)
	code := event.Get("code").Str
	for _, path := range [...]string{"error", "response.error", "body.error"} {
		failure := event.Get(path)
		if failure.IsObject() {
			// 平铺错误的顶层 type 是事件名，只有嵌套错误才提供错误类别。
			if typ := failure.Get("type").Str; typ != "" {
				payload, _ = sjson.SetBytes(payload, "response.error.type", typ)
			}
			code = cmp.Or(failure.Get("code").Str, code)
			break
		}
	}
	if code != "" {
		payload, _ = sjson.SetBytes(payload, "response.error.code", code)
	}
	if _, err := fmt.Fprintf(w, "event: response.failed\ndata: %s\n\n", payload); err != nil {
		return
	}
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

// writeOpenAIStreamErrorEvent 在已提交的 OpenAI Chat SSE 流末尾追加错误帧；
// OpenAI SDK 读到带 error 字段的数据帧会抛错。不补 [DONE]，它表示正常结束。
func writeOpenAIStreamErrorEvent(w http.ResponseWriter, message string) {
	payload := []byte(`{"error":{"message":"","type":"server_error","code":"upstream_stream_interrupted","param":null}}`)
	payload, _ = sjson.SetBytes(payload, "error.message", message)
	if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
		return
	}
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

/**
 * @brief 将已提交的 Gemini 流错误作为单行 Google RPC JSON 写给 SDK。
 * @param w 已提交流的下游响应。
 * @param status 网关判定的失败状态。
 * @param body 原始流错误正文；读流中断时为空。
 * @param message 没有上游错误文案时的下游提示。
 * @return 下游写入错误，成功返回 nil。
 * @details Google Go SDK 从裸 JSON 行解码 APIError；保留上游标准错误中的状态和详情。
 */
func writeGeminiStreamError(w http.ResponseWriter, status int, body []byte, message string) error {
	type rpcError struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Status  string          `json:"status"`
		Details json.RawMessage `json:"details,omitempty"`
	}
	if status < 400 || status >= util.StatusQuotaExceeded {
		status = http.StatusBadGateway
	}
	detail := rpcError{Code: status, Message: message}
	if len(body) != 0 {
		if json.Valid(body) {
			event := parseJSONBytesNoCopy(body)
			for _, path := range [...]string{"error", "0.error", "response.error", "body.error", "@this"} {
				source := event.Get(path)
				if source.Type == gjson.String && strings.TrimSpace(source.Str) != "" {
					detail.Message = source.Str
					break
				}
				msg := source.Get("message").Str
				if strings.TrimSpace(msg) != "" {
					detail.Message = msg
				}
				if details := source.Get("details"); details.IsArray() {
					detail.Details = json.RawMessage(details.Raw)
				}
				if code, ok := jsonIntegerValue(source.Get("code")); ok && code >= 400 && code < util.StatusQuotaExceeded {
					detail.Code = int(code)
					detail.Status = strings.TrimSpace(source.Get("status").Str)
					break
				}
				if strings.TrimSpace(msg) != "" || len(detail.Details) > 0 {
					break
				}
			}
		} else if text := strings.TrimSpace(string(body)); text != "" {
			detail.Message = text
		}
	}
	if detail.Status == "" {
		detail.Status = geminiRPCStatus(detail.Code)
	}
	frame, err := json.Marshal(struct {
		Error rpcError `json:"error"`
	}{Error: detail})
	if err != nil {
		return err
	}
	return writeSSEChunks(w, [][]byte{append(frame, '\n', '\n')})
}

/**
 * @brief 将失败的 HTTP 状态映射到 Google RPC 的 status 名称。
 * @param code HTTP 错误状态。
 * @return Google RPC status 名称。
 */
func geminiRPCStatus(code int) string {
	switch code {
	case http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case http.StatusForbidden:
		return "PERMISSION_DENIED"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return "DEADLINE_EXCEEDED"
	case http.StatusConflict:
		return "ABORTED"
	case http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case util.StatusClientClosedRequest:
		return "CANCELLED"
	case http.StatusNotImplemented:
		return "UNIMPLEMENTED"
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	default:
		if code >= http.StatusInternalServerError {
			return "INTERNAL"
		}
		return "INVALID_ARGUMENT"
	}
}

/**
 * @brief 优先使用已提交流收到的上游错误消息。
 * @param sseErrorEvent 错误事件的 JSON；连接中断时为空。
 * @return 客户端错误终帧可展示的文案。
 */
func committedStreamFailureMessage(sseErrorEvent []byte) string {
	if len(sseErrorEvent) == 0 {
		return "upstream stream interrupted before completion"
	}
	event := gjson.ParseBytes(sseErrorEvent)
	for _, path := range [...]string{"error", "response.error", "body.error"} {
		failure := event.Get(path)
		if message := cmp.Or(failure.Str, failure.Get("message").Str); strings.TrimSpace(message) != "" {
			return message
		}
	}
	if message := event.Get("message").Str; strings.TrimSpace(message) != "" {
		return message
	}
	return "upstream stream failed before completion"
}

// anthropicLocalFailureBody 把没有上游响应头的本地失败（网络错误、凭证不可用等）
// 改写为 Anthropic 错误体；已是 Anthropic 错误体的保持原样。
func anthropicLocalFailureBody(status int, body []byte) []byte {
	if gjson.GetBytes(body, "type").String() == "error" {
		return body
	}
	message := strings.TrimSpace(string(body))
	if looksLikeJSON(body) {
		if msg := gjson.GetBytes(body, "error.message").String(); msg != "" {
			message = msg
		} else if msg := gjson.GetBytes(body, "error").String(); msg != "" {
			message = msg
		}
	}
	if message == "" {
		message = http.StatusText(status)
	}
	encoded, err := json.Marshal(anthropicErrorBody(status, message))
	if err != nil {
		return body
	}
	return encoded
}

// looksLikeJSON 仅扫描首部空白后的第一个非空字符判定 JSON 形状，
// 避免 bytes.TrimSpace 对长 body 的全量扫描+切片分配。
func looksLikeJSON(body []byte) bool {
	for i := range body {
		switch body[i] {
		case ' ', '\t', '\n', '\r':
			continue
		case '{', '[':
			return true
		default:
			return false
		}
	}
	return false
}

// ============================================================================
// 类型定义
// ============================================================================

// upstreamWireAliases 是同一请求重试间必须沿用的 wire 工具名映射：重试回放的是已改写
// 的 provider body，映射只能从首轮带过来。
type upstreamWireAliases struct {
	openCode       *openCodeResponsesPlan
	xaiTools       *xaiResponsesToolsPlan
	anthropicTools anthropicMCPToolAliases
}

/**
 * @brief 一次上游尝试的响应、原始计费用量及诊断信息。
 */
type fwResult struct {
	zaiTrialStarted     time.Time ///< 实际体验发送时间，恢复历史时不能使用排队起点。
	zaiLocalPlanError   bool      ///< 本地资格拒绝，未请求推理上游，不能产生故障冷却。
	zaiLocalPlanKind    string    ///< 可信本地拒绝类别，区分排队与终态。
	zaiModel            string    ///< ZCode 实际 wire 模型，独立于 -Trial 路由身份。
	zaiTrial            bool      ///< 实际体验请求注入了日期消息，修复错误位置需减一。
	Status              int
	UpstreamStatus      int                           // 原始上游 HTTP 状态码；Status 可被改写为 596-599 等内部分类码
	ConfiguredDetection *cooldown.DetectionEvaluation ///< 对原始响应的冷却规则匹配结果，避免用归一后的错误正文重新匹配
	Header              http.Header
	Body                []byte              // filled for non-2xx or when needed
	upstreamRequestBody []byte              // 实际发送的 provider wire body，仅用于同请求内安全降级重试
	upstreamReplayBody  []byte              // 原生 WS 已应用渠道规则的完整回放体，重连修复不能使用增量体
	wireAliases         upstreamWireAliases // 同请求重试保留 wire 工具身份映射
	FirstByteTime       float64             // 首字节响应时间（秒）

	codeBuddyStreamComplete bool ///< CodeBuddy 已收到上游完成标记；仅完整成功可学习身份句修复。

	// Token统计（2025-11新增，从SSE响应中提取）
	InputTokens              int
	OutputTokens             int
	ReasoningTokens          int
	UsageEstimate            *model.TokenUsageEstimate ///< 真实用量缺失时的展示估算，不参与统计或计费
	cursorUsageIncrements    []util.TokenCostUsage     ///< Cursor 已知计费轮次，按各自上下文选档。
	cursorBillingModel       string                    ///< Cursor 自有模型与有效速度；为空时使用通用价目。
	CacheReadInputTokens     int
	CacheCreationInputTokens int // 5m+1h缓存总和（兼容字段）
	Cache5mInputTokens       int // 5分钟缓存写入Token数（新增2025-12）
	Cache30mInputTokens      int ///< OpenAI 30 分钟缓存写入。
	Cache12hInputTokens      int ///< OpenAI 12 小时缓存写入。
	Cache1hInputTokens       int // 1小时缓存写入Token数（新增2025-12）
	ToolCostUSD              float64
	ImageUsage               *util.ImageGenerationToolUsage

	// 转发诊断信息（2025-12新增）
	StreamDiagMsg    string ///< 流故障的详细诊断，非空会触发失败分类。
	streamLogMessage string ///< 仅供日志列展示的摘要，不参与错误分类。

	// 重试策略（例如 Codex 400 后剥离 reasoning/thinking 再成功）
	RetryStrategy string

	// 上游响应字节数（2026-02新增）
	// 用于499场景诊断：区分客户端在首字节前取消还是接收部分数据后取消
	BytesReceived int64

	// [INFO] SSE错误事件（2025-12新增）
	// 用于捕获SSE流中的error事件（如1308错误），在流结束后触发冷却逻辑
	// 虽然HTTP状态码是200，但error事件表示实际上发生了错误
	SSEErrorEvent []byte // SSE流中检测到的最后一个error事件的完整JSON

	// 响应是否已经提交给客户端（头或正文已发送）
	// false 表示本次尝试仍可在同一请求内切换到其他Key/渠道
	ResponseCommitted bool
	// UpstreamWebsocket 只表示本次实际上游请求采用了WebSocket，不表示下游协议或渠道配置。
	CodexHasCredits   bool
	UpstreamWebsocket bool
	// UpstreamWebsocketTransportFailure 表示原生上游 WebSocket 以 close 1006
	// 或心跳传输错误结束。该故障按物理连接连续计数，不得升级为模型冷却。
	UpstreamWebsocketTransportFailure bool

	// OpenAI service_tier（2026-03新增）。请求中的 priority 是 Fast 模式标记，
	// 计费时不能被上游回显的 default/standard 降档。
	ServiceTier string
	// RateCard 是 service_tier 倍率依据的价目，由渠道认证与 CodexHasCredits 决定。
	RateCard util.OpenAIRateCard

	// ThinkingEffort 记录请求或上游响应声明的思考等级；上游响应非空时覆盖请求值。
	ThinkingEffort string
	// ResponseModel 是上游响应声明的模型；只用于日志，不参与路由、冷却或计费。
	ResponseModel string

	// Debug日志数据（debug开启时填充，传递到日志写入管道）
	DebugData *model.DebugLogEntry
	// 本次尝试实际发出正文中的脱敏占位符计数（与 Debug 捕获同源）
	PrivacyMasked privacy.Counts

	ResponsesTurnResult    responsesWebsocketTurnResult
	HasResponsesTurnResult bool
	// UnterminatedStream 非空表示发给 Responses/OpenAI Chat 客户端的流既没有终态
	// 也没有错误事件；Responses 补写终态时沿用其中的 response id 与 sequence_number。
	UnterminatedStream *responsesStreamCursor
}

// ForwardObserver 封装转发过程中的观测回调（遵循SRP，避免函数签名膨胀）
type ForwardObserver struct {
	OnBytesRead         func(int64)         // 字节读取回调（可选）
	OnFirstByteRead     func(time.Duration) // 客户端首字节耗时回调（可选）
	OnUpstreamWebsocket func(bool)          // 实际上游传输变化回调（可选）
	OnDebugCapture      func(*debugCapture)
	OnThinkingEffort    func(sent, client string) // 动态思考确定实际发送等级（可选）
}

// proxyRequestContext 代理请求上下文（封装请求信息，遵循DIP原则）
type proxyRequestContext struct {
	zaiStart                *zaiStartRequest        ///< ZAI Trial 忙拒绝按下游请求去重，跨渠道保留。
	abortChannel            context.CancelCauseFunc // 覆盖当前渠道所有 Key/URL 和重试等待
	antigravityCreditsTried map[string]bool
	antigravityRateRetried  map[string]bool
	clientModel             string // 客户端请求的原始模型基名；仅用于日志，避免被回退/重定向覆盖
	originalModel           string // 当前用于选路的模型基名，可能已被多模态回退替换
	requestedModel          string // 当前用于选路的字面模型名，可能带思考后缀
	clientProtocol          protocol.Protocol
	codexClient             bool
	upstreamProtocol        protocol.Protocol
	requestMethod           string
	requestPath             string
	rawQuery                string
	body                    []byte
	translatedBody          []byte
	header                  http.Header
	isStreaming             bool
	tokenHash               string                 // Token哈希值（用于统计）
	tokenID                 int64                  // Token ID（用于日志记录，0表示未使用token）
	clientIP                string                 // 客户端IP地址（用于日志记录）
	activeReqID             int64                  // 活跃请求ID（用于更新渠道信息）
	observer                *ForwardObserver       // 转发观测回调（可选）
	startTime               time.Time              // 请求开始时间（用于统计）
	channelStartTime        time.Time              // 当前渠道尝试开始时间（每次切换渠道时重置）
	attemptStartTime        time.Time              // 渠道内单次 Key/URL 尝试开始时间
	attemptActualModel      string                 // 上次尝试实际发往上游的模型（含后缀剥离/重定向后的结果）
	attemptSelectedKey      string                 // 上次尝试选中的 Key 或 OAuth access token
	baseURL                 string                 // 当前尝试使用的上游URL（多URL场景）
	attemptCostMultiplier   float64                // 当前 attempt 的成本倍率（api_key 渠道取 Key 级，OAuth 取渠道级）
	attemptModelPrice       *util.CustomModelPrice // 当前渠道此模型的价格（nil 按全局价格计费）
	attemptModel            modelRoutingSelection  // 本次渠道尝试固定的配置行
	cursorToolRoute         cursorToolRoute        ///< 工具续轮应优先尝试的可用渠道与模型行。
	debugData               *model.DebugLogEntry   // Debug日志数据（debug开启时填充）
	privacyMasked           privacy.Counts         // 当前尝试实际外发的脱敏占位符计数
	privacySession          *privacy.Session       ///< HTTP 请求或 WS 回合共用的脱敏会话。
	privacyLoggedNS         int64                  ///< 已分配给本次请求先前代理日志的脱敏耗时（纳秒）。
	skipProxyLog            bool                   // 管理测试等外层会统一持久化日志的调用路径
	deferCursorCooldown     bool                   ///< 渠道测试由外层统一决定是否持久化 SDK 限流。
	requireFastFallback     bool                   ///< 当前请求经历过 Fast 积分拒绝，备用请求必须保留 Fast。
	thinkingEffort          string
	reasoning               *reasoningTurn
	reasoningExpected       string
	reasoningApplied        string
	reasoningApplyReason    string
	claudeEffort            *claudeEffortHistory       ///< 当前尝试以消息级指令写入的 Claude 等级，发送后提交；其他写法为 nil
	routingSession          *responsesExecutionSession // 当前 Responses execution session 的首选渠道
	sessionAffinityKey      string                     // Anthropic/Codex 会话绑定键（令牌+会话 ID），空表示不绑定
	sessionAffinity         sessionAffinityTarget      // 请求开始时的会话绑定，channelID=0 表示无
	nativeCodexWS           *codexUpstreamWebsocketSession
	nativeCodexBody         []byte
	responsesReplayBody     []byte                         // HTTP Responses 的完整 transcript，供跨协议或本地压缩恢复使用
	responsesReplayLocalID  bool                           ///< 客户端引用了本地 ID，发给原生 Responses 候选前也需完整回放。
	cursorHTTPToolReplay    *cursorResponsesHTTPToolReplay ///< 已验证本地历史后的 HTTP 工具续轮，可在成功后记录重放。
	initialPrewarm          bool                           ///< 下游 WebSocket 首轮仅预热，HTTP 上游不能承接。
}

// countTokens reports the auxiliary count_tokens request: it is never billed,
// logged to the request log, or allowed to cool down a channel, and any
// upstream failure falls back to the local estimator.
func (r *proxyRequestContext) countTokens() bool {
	return r != nil && protocol.DetectRequestFamily(r.requestPath) == protocol.RequestFamilyCountTokens
}

func (r *proxyRequestContext) requestLogModel() string {
	if r == nil {
		return ""
	}
	if r.clientModel != "" {
		return r.clientModel
	}
	return r.originalModel
}

// attemptModelOrOriginal 返回本渠道上次尝试实际发往上游的模型。
// 中断可能落在 forwardAttempt 之前（凭证刷新、选 Key），此时尚无实际模型，退回选路模型。
func (r *proxyRequestContext) attemptModelOrOriginal() string {
	if r == nil {
		return ""
	}
	if r.attemptActualModel != "" {
		return r.attemptActualModel
	}
	return r.originalModel
}

/**
 * @brief 记录一次代理尝试的结果及后续路由动作
 */
type proxyResult struct {
	aicodeScopedUnauthorized  bool ///< AICode rejected the single-scope bearer; the broad OAuth grant was not used.
	status                    int
	header                    http.Header
	body                      []byte
	forwarded                 *fwResult ///< 已消费的上游真实用量及展示估算，供管理测试复用
	channelID                 *int64
	duration                  float64
	firstByteTime             float64
	succeeded                 bool
	isClientCanceled          bool // 客户端主动取消请求（context.Canceled）
	isNetworkError            bool
	operatorAborted           bool            // 管理员跳过当前渠道，不重试同渠道或施加冷却
	nextAction                cooldown.Action // 统一重试决策：RetryKey/RetryChannel/ReturnClient
	keyCooldownPromoted       bool            ///< 429 冷却当前 Key 后因资源耗尽升级为切渠道。
	deferredCooldown          *cooldown.ErrorInput
	deferredLog               *model.LogEntry
	proxyLogWritten           bool
	antigravityCapacity429    bool
	protocolCapabilityMissing bool
	candidateSkipped          bool ///< 凭证或协议不可用，未向模型发出请求，保留此前的失败响应。
	cursorRunReplayed         bool ///< Cursor 返回已完成的工具轮，禁止对重放错误再次恢复或切换。
	// 本地转换无法表示本次请求，不代表端点能力；回退成功后也不写能力缓存。
	requestScopedProtocolMiss bool
	websocketTargetCooling    bool
	upstreamErrorEvent        bool   ///< 错误来自 SSE/原生 WS 事件，而非 HTTP 错误响应体
	localResponsesPrewarm     bool   ///< 本轮应由下游 WebSocket 本地完成预热。
	zaiTrial                  bool   ///< 最终响应来自体验套餐，不能据此刷新付费 Key。
	zaiLocalPlanKind          string ///< 本地 Trial 拒绝，不计入渠道上游故障。
	responsesTurn             responsesWebsocketTurnResult
	hasResponsesTurn          bool
}

// ErrorAction 已迁移到 cooldown.Action (internal/cooldown/manager.go)
// 统一使用 cooldown.Action 类型，遵循DRY原则

// ============================================================================
// 请求检测工具函数
// ============================================================================

// isStreamingRequest 检测是否为流式请求
// 支持多种API的流式标识方式：
// - Gemini: 路径包含 :streamGenerateContent
// - Claude/OpenAI: 请求体中 stream=true
func isStreamingRequest(path string, body []byte) bool {
	// System One 只有 JSON 响应。
	if protocol.DetectRequestFamily(path) == protocol.RequestFamilySystemOne {
		return false
	}
	// Gemini流式请求特征：路径包含 :streamGenerateContent
	if strings.Contains(path, ":streamGenerateContent") {
		return true
	}

	// 快速短路：body 不含 "stream" 字段时直接返回 false，
	// 避免 Gemini :generateContent 等非 chat 请求的全量 Unmarshal。
	// 误判（user content 含 "stream" 子串）只会进入慢路径，最终结果仍正确。
	if !bytes.Contains(body, []byte(`"stream"`)) {
		return false
	}

	// Claude/OpenAI流式请求特征：请求体中 stream=true
	var stream util.FlexibleBool
	_ = stream.UnmarshalJSON([]byte(topLevelJSONMember(body, "stream").Raw))
	return stream.Bool()
}

/**
 * @brief 读取请求对象的顶层成员，不为整份正文建立副本或对象树
 * @param body 已通过语法校验的 JSON 正文
 * @param name 成员名，匹配时不区分大小写
 * @return 同名成员中的最后一个，与 encoding/json 解到结构体的选择一致；缺失或正文不是对象时为零值
 * @note 结果引用 body 底层内存；长期保留须先复制
 */
func topLevelJSONMember(body []byte, name string) gjson.Result {
	root := parseJSONBytesNoCopy(body)
	if !root.IsObject() {
		return gjson.Result{}
	}
	var member gjson.Result
	root.ForEach(func(key, value gjson.Result) bool {
		if strings.EqualFold(key.Str, name) {
			member = value
		}
		return true
	})
	return member
}

/**
 * @brief 把重复的顶层 model 成员收敛为一个，使鉴权、改写与上游读到同一个模型
 * @param body 已通过语法校验的 JSON 正文
 * @return 只含一个 model 成员的正文；没有重复或不是对象时原样返回 body
 * @return 生效的 model 值，即不区分大小写的最后一个；缺失时为零值
 * @note 返回值可能引用 body 底层内存；长期保留须先复制
 */
func convergeJSONModel(body []byte) ([]byte, gjson.Result) {
	root := parseJSONBytesNoCopy(body)
	if !root.IsObject() {
		return body, gjson.Result{}
	}
	var member gjson.Result
	count := 0
	root.ForEach(func(key, value gjson.Result) bool {
		if strings.EqualFold(key.Str, "model") {
			member = value
			count++
		}
		return true
	})
	if count <= 1 {
		return body, member
	}

	converged := make([]byte, 0, len(body))
	converged = append(converged, `{"model":`...)
	converged = append(converged, member.Raw...)
	root.ForEach(func(key, value gjson.Result) bool {
		if !strings.EqualFold(key.Str, "model") {
			converged = append(converged, ',')
			converged = append(converged, key.Raw...)
			converged = append(converged, ':')
			converged = append(converged, value.Raw...)
		}
		return true
	})
	return append(converged, '}'), member
}

// ============================================================================
// URL和请求构建工具函数
// ============================================================================

// buildUpstreamURL 构建上游完整URL（KISS）
func buildUpstreamURL(baseURL string, requestPath, rawQuery string) string {
	upstreamURL := model.StripExactUpstreamURLMarker(baseURL)
	if model.HasExactUpstreamURLMarker(baseURL) {
		if protocol.DetectRequestFamily(requestPath) == protocol.RequestFamilyAlphaSearch {
			if parsed, err := neturl.Parse(upstreamURL); err == nil {
				if rewritten, ok := protocol.RewriteResponsesPathToAlphaSearch(parsed.Path); ok {
					parsed.Path = rewritten
					parsed.RawPath = ""
					upstreamURL = parsed.String()
				}
			}
		}
	} else {
		upstreamURL = strings.TrimRight(upstreamURL, "/") + requestPath
	}

	parsed, err := neturl.Parse(upstreamURL)
	if err != nil || rawQuery == "" {
		return upstreamURL
	}

	// 请求查询参数必须与 Exact URL 自带的查询串合并，不能在已序列化 URL 后再拼第二个 '?'。
	// ParseQuery 会在返回错误时保留其余合法参数。丢弃坏片段，不能让畸形转义绕过 key 剔除。
	requestQuery, _ := neturl.ParseQuery(rawQuery)
	// 移除客户端的 Gemini key 参数，避免把下游凭证泄露到上游；Exact URL 自带参数不受影响。
	requestQuery.Del("key")
	mergedQuery := parsed.Query()
	for key, values := range requestQuery {
		mergedQuery[key] = append(mergedQuery[key], values...)
	}
	parsed.RawQuery = mergedQuery.Encode()
	return parsed.String()
}

// buildUpstreamRequest 创建带上下文的HTTP请求
func buildUpstreamRequest(ctx context.Context, method, upstreamURL string, body []byte) (*http.Request, error) {
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	u, err := neturl.Parse(upstreamURL)
	if err != nil {
		return nil, err
	}
	return http.NewRequestWithContext(ctx, method, u.String(), bodyReader)
}

// hop-by-hop headers 不应被代理透传（RFC 7230）
// 注意：Connection 头中声明的字段也必须视为 hop-by-hop，一并剥离。
var hopByHopHeaders = map[string]struct{}{
	"connection":          {},
	"proxy-connection":    {}, // 非标准但常见
	"keep-alive":          {},
	"proxy-authenticate":  {},
	"proxy-authorization": {},
	"te":                  {},
	"trailer":             {},
	"transfer-encoding":   {},
	"upgrade":             {},
}

func connectionHeaderTokens(h http.Header) map[string]struct{} {
	var tokens map[string]struct{}
	for _, v := range h.Values("Connection") {
		for t := range strings.SplitSeq(v, ",") {
			t = strings.ToLower(strings.TrimSpace(t))
			if t == "" {
				continue
			}
			if tokens == nil {
				tokens = make(map[string]struct{})
			}
			tokens[t] = struct{}{}
		}
	}
	return tokens
}

// shouldSkipHopByHopHeader 检查头是否为 hop-by-hop 头（RFC 7230）
// 包括静态 hop-by-hop 头和 Connection 头中声明的动态字段
func shouldSkipHopByHopHeader(headerName string, connTokens map[string]struct{}) bool {
	lk := strings.ToLower(headerName)

	// 检查静态 hop-by-hop 头
	if _, ok := hopByHopHeaders[lk]; ok {
		return true
	}

	// 检查 Connection 头中声明的动态 hop-by-hop 字段
	if connTokens != nil {
		if _, ok := connTokens[lk]; ok {
			return true
		}
	}

	return false
}

// copyRequestHeaders 复制请求头，跳过认证相关（DRY）
func copyRequestHeaders(dst *http.Request, src http.Header) {
	connTokens := connectionHeaderTokens(src)
	for k, vs := range src {
		// 剥离 hop-by-hop headers（以及 Connection 显式声明的 hop-by-hop 字段）
		if shouldSkipHopByHopHeader(k, connTokens) {
			continue
		}

		// 不透传客户端指定的路由头（x-ccload-channel-id, x-ccload-channel，仅供 ccLoad 内部路由）
		if strings.EqualFold(k, "X-CCLoad-Channel-ID") || strings.EqualFold(k, "X-CCLoad-Channel") {
			continue
		}
		// 不透传认证头（由上游注入）
		if strings.EqualFold(k, "Authorization") ||
			strings.EqualFold(k, "X-Api-Key") ||
			strings.EqualFold(k, "x-goog-api-key") {
			continue
		}
		// 不透传 Accept-Encoding，避免上游返回 br/gzip 压缩导致错误体乱码
		// 让 Go Transport 自动设置并透明解压 gzip（DisableCompression=false）
		if strings.EqualFold(k, "Accept-Encoding") {
			continue
		}
		for _, v := range vs {
			dst.Header.Add(k, v)
		}
	}
	if dst.Header.Get("Accept") == "" {
		dst.Header.Set("Accept", "application/json")
	}
}

// injectAPIKeyHeaders 按运行时上游协议注入 API Key 头。
// 参数简化：直接接受API Key字符串，由调用方从KeySelector获取
func injectAPIKeyHeaders(req *http.Request, apiKey string, upstreamProtocol string) {
	switch strings.TrimSpace(strings.ToLower(upstreamProtocol)) {
	case util.ProtocolGemini:
		// Gemini API: 仅使用 x-goog-api-key
		req.Header.Set("x-goog-api-key", apiKey)
	case util.ProtocolAnthropic:
		req.Header.Set("x-api-key", apiKey)
		if anthropicAPIKeyAuthorizationAllowed(req.URL) {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		} else {
			req.Header.Del("Authorization")
		}
	default:
		// OpenAI/Codex API: 同时设置两个头
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
}

// anthropicProtocolHeaders 是 Anthropic 协议独有的请求头，
// 转发到非 Anthropic 上游（OpenAI/Gemini/Codex）时必须移除。
var anthropicProtocolHeaders = []string{
	"anthropic-version",
	"anthropic-beta",
	"anthropic-dangerous-direct-browser-access",
}

// stripAnthropicProtocolHeaders 当上游非 Anthropic 时，移除客户端携带的 Anthropic 专属头。
func stripAnthropicProtocolHeaders(req *http.Request, upstreamType string) {
	if upstreamType == util.ProtocolAnthropic {
		return
	}
	for _, h := range anthropicProtocolHeaders {
		deleteRawHeader(req.Header, h)
	}
}

// injectAnthropicBetaFlag 确保 anthropic-beta 头包含指定 flag。
// 指纹路径用 setRawHeader 写小写键，http.Header.Get/Set 只认 canonical 键，
// 必须就地改写已有键，否则会拆出第二份同名头。
func injectAnthropicBetaFlag(req *http.Request, flag string) {
	flag = strings.TrimSpace(flag)
	if req == nil || flag == "" {
		return
	}
	h := req.Header
	key, exists := mergeHeaderVariantsToKey(h, "anthropic-beta")
	if !exists {
		h.Set("anthropic-beta", flag)
		return
	}
	tokens := make([]string, 0, len(h[key])+1)
	found := false
	for _, value := range h[key] {
		for token := range strings.SplitSeq(value, ",") {
			token = strings.TrimSpace(token)
			if token == "" {
				continue
			}
			if token == flag {
				found = true
			}
			tokens = append(tokens, token)
		}
	}
	if !found {
		tokens = append(tokens, flag)
	}
	h[key] = []string{strings.Join(tokens, ",")}
}

func ensureAnthropicVersionHeader(req *http.Request, upstreamType string) {
	if upstreamType != util.ProtocolAnthropic {
		return
	}
	if req.Header.Get("anthropic-version") == "" {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
}

// normalizeAnyrouterAdaptiveThinking 为 anyrouter 的 Anthropic /v1/messages 请求补齐 adaptive thinking。
// 自动注入只针对 anyrouter；普通 Anthropic 渠道不做兜底改写。
func normalizeAnyrouterAdaptiveThinking(cfg *model.Config, upstreamProtocol, requestPath string, body []byte) []byte {
	if len(body) == 0 || cfg == nil {
		return body
	}
	if upstreamProtocol != util.ProtocolAnthropic {
		return body
	}
	if !isAnyrouterChannel(cfg) {
		return body
	}
	if requestPath != "/v1/messages" {
		return body
	}
	if !gjson.ParseBytes(body).IsObject() {
		return body
	}
	thinking := gjson.GetBytes(body, "thinking")
	if thinking.Exists() && !thinking.IsObject() {
		return body
	}
	effort := "high"
	if thinking.Exists() {
		if gjson.GetBytes(body, "thinking.type").String() != "enabled" {
			return body
		}
		if budget := gjson.GetBytes(body, "thinking.budget_tokens"); budget.Exists() && budget.Num > 0 {
			effort = anthropicBudgetToEffort(int(budget.Num))
		}
	}

	updated, err := sjson.SetRawBytes(body, "thinking", []byte(`{"type":"adaptive"}`))
	if err != nil {
		return body
	}
	outputConfig := gjson.GetBytes(updated, "output_config")
	if !outputConfig.Exists() || outputConfig.Type == gjson.Null {
		updated, err = sjson.SetRawBytes(updated, "output_config", []byte(`{}`))
		if err != nil {
			return body
		}
		updated, err = sjson.SetBytes(updated, "output_config.effort", effort)
	} else if outputConfig.IsObject() && !gjson.GetBytes(updated, "output_config.effort").Exists() {
		updated, err = sjson.SetBytes(updated, "output_config.effort", effort)
	} else if !outputConfig.IsObject() {
		updated, err = sjson.SetRawBytes(updated, "output_config", []byte(`{}`))
		if err != nil {
			return body
		}
		updated, err = sjson.SetBytes(updated, "output_config.effort", effort)
	}
	if err != nil {
		return body
	}
	return updated
}

func isAnyrouterChannel(cfg *model.Config) bool {
	if cfg == nil {
		return false
	}
	haystack := strings.ToLower(cfg.Name + "\n" + strings.Join(cfg.GetURLs(), "\n"))
	return strings.Contains(haystack, "anyrouter")
}

// setAnthropicOutputEffort 写入 output_config.effort，已有值不覆盖。
func setAnthropicOutputEffort(body []byte, effort string) []byte {
	if effort == "" || gjson.GetBytes(body, "output_config.effort").Exists() {
		return body
	}
	updated, err := sjson.SetBytes(body, "output_config.effort", effort)
	if err != nil {
		return body
	}
	return updated
}

// anthropicBudgetToEffort 把旧 Anthropic budget_tokens 映射成 output_config.effort 档位。
func anthropicBudgetToEffort(budget int) string {
	switch {
	case budget >= 16384:
		return "high"
	case budget >= 4096:
		return "medium"
	case budget > 0:
		return "low"
	default:
		return "medium"
	}
}

// filterAndWriteResponseHeaders 过滤并写回响应头（DRY）
// Go Transport 仅自动解压 gzip（当 DisableCompression=false 且请求无 Accept-Encoding 时）
// 对于 br/deflate 等其他编码，必须保留 Content-Encoding 让客户端自行解压
func filterAndWriteResponseHeaders(w http.ResponseWriter, hdr http.Header) {
	contentEncoding := hdr.Get("Content-Encoding")
	// 仅当 Transport 已自动解压 gzip 时才移除编码头（此时 hdr 中已无 Content-Encoding）
	// 若存在非 gzip 编码，必须透传让客户端处理
	skipContentEncoding := contentEncoding == "" || strings.EqualFold(contentEncoding, "gzip")

	connTokens := connectionHeaderTokens(hdr)
	for k, vs := range hdr {
		// hop-by-hop headers 一律不透传（以及 Connection 显式声明的 hop-by-hop 字段）
		if shouldSkipHopByHopHeader(k, connTokens) {
			continue
		}

		// message framing 相关头不应手工透传
		if strings.EqualFold(k, "Content-Length") {
			continue
		}
		if strings.EqualFold(k, "Content-Encoding") && skipContentEncoding {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
}

// ============================================================================
// 模型和路径解析工具函数
// ============================================================================

/**
 * @brief 从 URL 路径中提取模型名称。
 * @param path 形如 /models/{model}:method 或 /models/{model} 的请求路径。
 * @return 模型名；路径不含 /models/ 时为空串。
 * @details 模型段按首个 / 截断后，按最后一个 : 拆出动作，支持 qwen3:32b 这类含冒号的模型 ID。
 * 不带动作的 /models/qwen3:32b 仍会把末段当成动作。
 */
func extractModelFromPath(path string) string {
	_, remaining, found := strings.Cut(path, "/models/")
	if !found {
		return ""
	}
	segment, _, _ := strings.Cut(remaining, "/")
	if modelName, _, hasAction := strings.CutLast(segment, ":"); hasAction {
		return modelName
	}
	return segment
}

func replaceModelInPath(path string, originalModel string, actualModel string) string {
	if originalModel == "" || actualModel == "" || originalModel == actualModel {
		return path
	}
	modelPrefix := "/models/"
	needle := modelPrefix + originalModel
	idx := strings.Index(path, needle)
	if idx == -1 {
		return path
	}
	end := idx + len(needle)
	if end < len(path) && path[end] != ':' && path[end] != '/' {
		return path
	}
	return path[:idx+len(modelPrefix)] + actualModel + path[end:]
}

// rewriteUpstreamRequestPath 把路径里的模型段换成实际上游模型。以路径自身携带的
// 模型名为准，客户端写的是 gemini-2.5-pro(high) 时同样能替换掉。
func rewriteUpstreamRequestPath(path, actualModel string) string {
	return replaceModelInPath(path, extractModelFromPath(path), actualModel)
}

func buildGeminiGeneratePath(model string, isStreaming bool) string {
	if isStreaming {
		return "/v1beta/models/" + model + ":streamGenerateContent"
	}
	return "/v1beta/models/" + model + ":generateContent"
}

func buildAnthropicMessagesPath() string {
	return "/v1/messages"
}

func buildOpenAIChatPath() string {
	return "/v1/chat/completions"
}

func buildCodexResponsesPath() string {
	return "/v1/responses"
}

type modelRoutingSelection struct {
	logicalModel string
	entry        model.ModelEntry
	wildcard     bool
	fuzzyMatched bool
}

// enumerateModelRows resolves one logical group without advancing its cursor.
func (s *Server) enumerateModelRows(cfg *model.Config, requested string) []modelRoutingSelection {
	if cfg == nil {
		return nil
	}
	name := model.RoutingModelName(requested)
	entries := cfg.EnabledModelEntries(name)
	fuzzyMatched := false
	if len(entries) == 0 && s.modelFuzzyMatch {
		if matched, ok := cfg.FuzzyMatchModel(name); ok {
			name = model.RoutingModelName(matched)
			entries = cfg.EnabledModelEntries(name)
			fuzzyMatched = true
		}
	}
	result := make([]modelRoutingSelection, 0, len(entries))
	for _, entry := range entries {
		result = append(result, modelRoutingSelection{logicalModel: name, entry: entry, fuzzyMatched: fuzzyMatched})
	}
	return result
}

// configuredModelRows includes disabled rows so cursor positions remain stable
// while temporary availability changes.
func (s *Server) configuredModelRows(cfg *model.Config, requested string) []modelRoutingSelection {
	enabled := s.enumerateModelRows(cfg, requested)
	if len(enabled) == 0 {
		return enabled
	}
	name := enabled[0].entry.Model
	rows := make([]modelRoutingSelection, 0, len(enabled))
	for _, entry := range cfg.ModelEntries {
		if entry.Model == name {
			rows = append(rows, modelRoutingSelection{logicalModel: enabled[0].logicalModel, entry: entry, fuzzyMatched: enabled[0].fuzzyMatched})
		}
	}
	return rows
}

func (s *Server) firstModelRow(cfg *model.Config, requested string) (modelRoutingSelection, bool) {
	entries := s.enumerateModelRows(cfg, requested)
	if len(entries) == 0 {
		name := model.RoutingModelName(requested)
		return modelRoutingSelection{logicalModel: name, entry: model.ModelEntry{Model: name}}, false
	}
	return entries[0], true
}

// resolveChannelRoutingModel returns the model identity used by Key scopes.
func (s *Server) resolveChannelRoutingModel(cfg *model.Config, originalModel string) string {
	if selected, ok := s.firstModelRow(cfg, originalModel); ok {
		return selected.logicalModel
	}
	return model.RoutingModelName(originalModel)
}

func resolveActualModel(cfg *model.Config, selected modelRoutingSelection) string {
	target := selected.entry.RedirectModel
	if target == "" || selected.wildcard {
		target = selected.logicalModel
	} else if !selected.fuzzyMatched {
		// Preserve the historical second lookup after an exact redirect.
		// A fuzzy match already consumed that lookup by selecting its configured row.
		if next, ok := cfg.GetRedirectModel(target); ok {
			target = next
		}
	}
	return model.RoutingModelName(target)
}

/**
 * @brief 解析模型行与请求体规则作用后真正发送给上游的模型身份
 * @param cfg 本次候选渠道
 * @param selected 已选定的渠道模型行
 * @param upstreamProtocol 当前上游协议
 * @return 实际上游模型名；Codex 原生图像模型去除路由前缀并规范大小写
 * @details Gemini 模型由 URL 决定，请求体规则不改变其路由模型。
 */
func (s *Server) resolveFinalUpstreamModel(cfg *model.Config, selected modelRoutingSelection, upstreamProtocol string) string {
	actualModel := resolveActualModel(cfg, selected)
	if protocol.Protocol(util.NormalizeProtocol(upstreamProtocol)) != protocol.Gemini {
		actualModel = resolveModelAfterBodyRules(actualModel, cfg.BodyRules())
	}
	if cfg.UsesCodexOAuth() {
		if canonical, ok := canonicalCodexImageModel(actualModel); ok &&
			(canonical == "gpt-image-2.5" || canonical == "gpt-image-2.5-flare" || canonical == "gpt-image-2.5-sunburst" ||
				canonical == "gpt-image-2.6" || canonical == "gpt-image-2.6-flare" || canonical == "gpt-image-2.6-sunburst") {
			return canonical
		}
	}
	return actualModel
}

/**
 * @brief 为本次渠道尝试应用模型路由及思考策略，再交给协议转换。
 * @param cfg 当前尝试的渠道配置。
 * @param reqCtx 本次代理请求上下文。
 * @param upstreamProtocol 当前上游协议。
 * @return 实际上游模型名。
 * @return 转换前的客户端协议请求正文。
 */
func (s *Server) prepareRequestBody(cfg *model.Config, reqCtx *proxyRequestContext, upstreamProtocol protocol.Protocol) (actualModel string, bodyToSend []byte) {
	selected := reqCtx.attemptModel
	if selected.logicalModel == "" && reqCtx.originalModel != "" {
		selected, _ = s.firstModelRow(cfg, reqCtx.originalModel)
	}
	actualModel = s.resolveFinalUpstreamModel(cfg, selected, string(upstreamProtocol))

	bodyToSend = reqCtx.body
	if reqCtx.clientProtocol == protocol.Codex && len(reqCtx.responsesReplayBody) > 0 &&
		(upstreamProtocol != protocol.Codex || reqCtx.responsesReplayLocalID || hasLocalResponsesCompaction(reqCtx.responsesReplayBody)) {
		bodyToSend = reqCtx.responsesReplayBody
	}
	requestedModel := reqCtx.requestedModel
	if requestedModel == "" {
		requestedModel = reqCtx.originalModel
	}
	// 后缀来自客户端字面模型名，能力却属于重定向/模糊匹配后的实际上游模型。
	bodyToSend = applyThinkingSuffixForModel(bodyToSend, reqCtx.clientProtocol, upstreamProtocol, requestedModel, actualModel)
	if reqCtx.clientProtocol == protocol.OpenAI && upstreamProtocol == protocol.Gemini &&
		protocol.DetectRequestFamily(reqCtx.requestPath) == protocol.RequestFamilyChatCompletions {
		bodyToSend = omitOpenAIGoogleThinkingForAuto(bodyToSend, requestedModel)
	}
	bodyToSend = applyAutomaticReasoning(bodyToSend, reqCtx, upstreamProtocol, actualModel)
	// billing/CCH 块是真 Claude Code 请求的身份与签名载体。只有跨协议
	// 转换时才能删除；Anthropic -> Anthropic 必须保留，供 OAuth finalizer
	// 识别并保留原生 Claude Code prompt。
	if reqCtx.clientProtocol == protocol.Anthropic && upstreamProtocol != protocol.Anthropic {
		bodyToSend = stripAnthropicBillingHeaders(bodyToSend)
	}
	bodyToSend = replaceJSONRequestModel(bodyToSend, actualModel)

	return actualModel, bodyToSend
}

// replaceJSONRequestModel 以请求体里现有的 model 值为准做替换：客户端写的可能是
// 带思考后缀的名字，也可能和路由用的基名不一致。没有 model 字段的请求体（Gemini
// 把模型放在 URL 里）保持原样，不能顺手注入一个字段。
func replaceJSONRequestModel(body []byte, actualModel string) []byte {
	if len(body) == 0 || actualModel == "" {
		return body
	}
	if !parseJSONBytesNoCopy(body).IsObject() {
		return body
	}
	current := gjson.GetBytes(body, "model")
	if current.Type != gjson.String {
		return body
	}
	if strings.TrimSpace(current.String()) == "" || current.String() == actualModel {
		return body
	}
	modifiedBody, err := sjson.SetBytes(body, "model", actualModel)
	if err != nil {
		return body
	}
	return modifiedBody
}

// stripAnthropicBillingHeaders 从 Anthropic /v1/messages 请求体的 system 数组中
// 移除固定注入格式的 x-anthropic-billing-header 条目（上游计费元数据，不应转发）
// 注意：仅解析/重建 system 字段，其他字段保留 RawMessage，避免大整数精度丢失。
func stripAnthropicBillingHeaders(body []byte) []byte {
	// 快速路径：不含特征前缀则直接返回，避免 JSON 解析
	if !bytes.Contains(body, []byte(anthropicBillingHeaderPrefix)) {
		return body
	}
	if !gjson.ParseBytes(body).IsObject() {
		return body
	}

	system := gjson.GetBytes(body, "system")
	if !system.IsArray() {
		return body
	}
	indices := make([]int, 0)
	for index, item := range system.Array() {
		if isAnthropicBillingHeaderSystemBlock(json.RawMessage(item.Raw)) {
			indices = append(indices, index)
		}
	}
	if len(indices) == 0 {
		return body
	}
	result := body
	for _, indice := range slices.Backward(indices) {
		var err error
		result, err = sjson.DeleteBytes(result, fmt.Sprintf("system.%d", indice))
		if err != nil {
			return body
		}
	}
	if !gjson.GetBytes(result, "system").IsArray() || len(gjson.GetBytes(result, "system").Array()) == 0 {
		var err error
		result, err = sjson.DeleteBytes(result, "system")
		if err != nil {
			return body
		}
	}
	return result
}

func isAnthropicBillingHeaderSystemBlock(raw json.RawMessage) bool {
	var block struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := sonic.Unmarshal(raw, &block); err != nil {
		return false
	}
	if block.Type != "text" {
		return false
	}

	text := strings.TrimSpace(block.Text)
	if !strings.HasPrefix(text, anthropicBillingHeaderPrefix) {
		return false
	}

	payload := strings.TrimSpace(text[len(anthropicBillingHeaderPrefix):])
	if payload == "" {
		return false
	}

	parts := strings.Split(payload, ";")
	hasKnownKey := false
	hasAnyPair := false
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		key, _, ok := strings.Cut(part, "=")
		if !ok {
			return false
		}
		key = strings.TrimSpace(key)
		if key == "" {
			return false
		}

		hasAnyPair = true
		switch key {
		case "cc_version", "cc_entrypoint", "cch": // cch = client config hash
			hasKnownKey = true
		}
	}

	return hasAnyPair && hasKnownKey
}

// ============================================================================
// 日志和字符串处理工具函数
// ============================================================================

func normalizeThinkingEffort(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

/**
 * @brief 读取 JSON 声明的思考等级，结果独立于解析时的正文缓冲区。
 * @param body 请求或响应的 JSON 正文。
 * @return 规范化的思考等级，缺失或正文无效时为空。
 */
func extractThinkingEffortFromJSON(body []byte) string {
	if !isMutableJSONObject(body) {
		return ""
	}
	payload := make(map[string]any)
	parseJSONBytesNoCopy(body).ForEach(func(key, member gjson.Result) bool {
		switch key.Str {
		case "messages", "input", "contents", "tools", "system", "instructions":
			// 会话正文占请求的绝大部分，且不声明思考等级。
		default:
			var value any
			_ = sonic.UnmarshalString(member.Raw, &value)
			payload[key.Str] = value
		}
		return true
	})
	effort := protocol.AnthropicEffortDirective(body)
	if effort == "" {
		effort = extractThinkingEffortFromPayload(payload)
	}
	return strings.Clone(effort)
}

func extractThinkingEffortFromPayload(payload map[string]any) string {
	if payload == nil {
		return ""
	}

	for _, key := range []string{"response", "message", "provider_request", "request"} {
		if nested, ok := payload[key].(map[string]any); ok {
			if effort := extractThinkingEffortFromPayload(nested); effort != "" {
				return effort
			}
		}
	}

	for _, key := range []string{"reasoning_effort", "thinking_effort", "thinkingLevel", "thinking_level"} {
		if effort := stringMapValue(payload, key); effort != "" {
			return normalizeThinkingEffort(effort)
		}
	}

	if reasoning, ok := payload["reasoning"].(map[string]any); ok {
		if effort := firstStringMapValue(reasoning, "effort", "level", "thinkingLevel", "thinking_level", "type"); effort != "" {
			return normalizeThinkingEffort(effort)
		}
	}

	if outputConfig, ok := payload["output_config"].(map[string]any); ok {
		if effort := firstStringMapValue(outputConfig, "effort", "level", "thinkingLevel", "thinking_level", "type"); effort != "" {
			return normalizeThinkingEffort(effort)
		}
	}

	for _, key := range [...]string{"thinkingConfig", "thinking_config"} {
		if thinkingConfig, ok := payload[key].(map[string]any); ok {
			if effort := firstStringMapValue(thinkingConfig, "thinkingLevel", "thinking_level", "effort", "level"); effort != "" {
				return normalizeThinkingEffort(effort)
			}
		}
	}
	for _, key := range [...]string{"generationConfig", "generation_config"} {
		if generationConfig, ok := payload[key].(map[string]any); ok {
			if effort := extractThinkingEffortFromPayload(generationConfig); effort != "" {
				return effort
			}
		}
	}

	if thinking, ok := payload["thinking"].(map[string]any); ok {
		if effort := firstStringMapValue(thinking, "effort", "level", "thinkingLevel", "thinking_level"); effort != "" {
			return normalizeThinkingEffort(effort)
		}
		if budget, ok := thinking["budget_tokens"].(float64); ok && budget > 0 {
			return anthropicBudgetToEffort(int(budget))
		}
	}

	return ""
}

func firstStringMapValue(values map[string]any, keys ...string) string {
	for _, key := range keys {
		if value := stringMapValue(values, key); value != "" {
			return value
		}
	}
	return ""
}

func stringMapValue(values map[string]any, key string) string {
	value, ok := values[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}

/**
 * @brief 普通代理日志包含来源和重试信息的字节上限。
 */
const maxProxyLogMessageBytes = 2048

// logEntryParams 日志条目构建参数（避免多个 string 参数顺序混淆）
type logEntryParams struct {
	RequestModel     string // 客户端请求的原始模型名称
	ActualModel      string // 实际发给上游的模型名称（可能经过重定向）
	ResponseModel    string // 成功响应声明的模型；只用于日志展示
	RequestPath      string // 客户端请求路径（用于识别按次计费的特殊端点）
	ChannelID        int64
	StatusCode       int
	Duration         float64
	IsStreaming      bool
	APIKeyUsed       string
	AuthTokenID      int64
	ClientProtocol   protocol.Protocol
	UpstreamProtocol protocol.Protocol
	ClientIP         string
	BaseURL          string // 请求使用的上游URL
	Result           *fwResult
	ErrMsg           string
	StartTime        time.Time              // 渠道尝试开始时间（用于日志记录）
	DebugData        *model.DebugLogEntry   // Debug日志数据
	CostMultiplier   float64                // 渠道成本倍率快照（0=免费，<0 视为 1）
	ModelPrice       *util.CustomModelPrice // 渠道模型价格（nil 按全局价格计费）
	ThinkingEffort   string
}

// resolveProxyBillingModel 选择代理请求的计费模型。
// /v1/alpha/search 无 model/token，固定按 search_call 计费。
func resolveProxyBillingModel(requestPath, actualModel, requestModel string) string {
	if protocol.DetectRequestFamily(requestPath) == protocol.RequestFamilyAlphaSearch {
		return util.BillingModelSearchCall
	}
	return util.ResolveBillingModel(actualModel, requestModel)
}

/**
 * @brief 构建请求日志，独立保留真实用量与仅供展示的估算。
 * @param p 当前尝试的请求、上游结果及计费参数。
 * @return 包含诊断信息及按真实用量计算成本的日志条目。
 */
func buildLogEntry(p logEntryParams) *model.LogEntry {
	logTime := p.StartTime
	if logTime.IsZero() {
		logTime = time.Now() // 兜底：未传入开始时间时使用当前时间
	}
	billingModel := resolveProxyBillingModel(p.RequestPath, p.ActualModel, p.RequestModel)
	modelName := p.RequestModel
	if modelName == "" {
		// alpha/search 等无 model 请求：用计费标识落库，避免日志/统计模型列空白
		modelName = billingModel
	}
	entry := &model.LogEntry{
		Time:              model.JSONTime{Time: logTime},
		Model:             modelName,
		LogSource:         model.LogSourceProxy,
		ChannelID:         p.ChannelID,
		StatusCode:        p.StatusCode,
		Duration:          p.Duration,
		IsStreaming:       p.IsStreaming,
		UpstreamWebsocket: p.Result != nil && p.Result.UpstreamWebsocket,
		CodexHasCredits:   p.Result != nil && p.Result.CodexHasCredits,
		APIKeyUsed:        p.APIKeyUsed,
		AuthTokenID:       p.AuthTokenID,
		ClientProtocol:    string(p.ClientProtocol),
		UpstreamProtocol:  string(p.UpstreamProtocol),
		ClientIP:          p.ClientIP,
		BaseURL:           p.BaseURL,
	}
	entry.ThinkingEffort = normalizeThinkingEffort(p.ThinkingEffort)

	// 成本倍率快照：0 表示免费渠道；负数兜底为 1（保护存量数据）
	if p.CostMultiplier >= 0 {
		entry.CostMultiplier = p.CostMultiplier
	} else {
		entry.CostMultiplier = 1
	}

	// 记录实际转发的模型（仅当发生重定向时）
	if p.ActualModel != "" && p.ActualModel != p.RequestModel {
		entry.ActualModel = p.ActualModel
	}
	entry.ResponseModel = p.ResponseModel

	entry.Message = p.message()

	// 用量与消息分支无关：流式中途失败（499/599）也带着已解析的 usage。
	if res := p.Result; res != nil {
		// 流式请求记录首字节响应时间
		if p.IsStreaming && res.FirstByteTime > 0 {
			entry.FirstByteTime = res.FirstByteTime
		}

		// Token统计（2025-11新增，从SSE响应中提取）
		entry.InputTokens = res.InputTokens
		entry.OutputTokens = res.OutputTokens
		entry.ReasoningTokens = res.ReasoningTokens
		entry.UsageEstimate = res.UsageEstimate
		entry.CacheReadInputTokens = res.CacheReadInputTokens
		entry.CacheCreationInputTokens = res.CacheCreationInputTokens
		entry.Cache5mInputTokens = res.Cache5mInputTokens
		entry.Cache1hInputTokens = res.Cache1hInputTokens
		entry.Cache30mInputTokens = res.Cache30mInputTokens
		entry.Cache12hInputTokens = res.Cache12hInputTokens
		entry.ServiceTier = res.ServiceTier

		if billableResult(p.StatusCode, res) {
			// 使用实际转发的模型计算成本（重定向时价格可能不同）；
			// 始终调用以支持按次计费图像模型（tokens=0 时返回固定成本）。
			// 优先 actual（重定向可能换价）；无定价时回退 request（渠道第一列作定价别名）
			// alpha/search 固定按 search_call 计费。
			entry.Cost, entry.CostBreakdown = calculateRequestCost(billingModel, res.ServiceTier, p.ModelPrice, res)
		}
	}
	if p.Result != nil {
		entry.Message = appendRetryStrategyToMessage(entry.Message, p.Result.RetryStrategy)
		if effort := normalizeThinkingEffort(p.Result.ThinkingEffort); effort != "" {
			entry.ThinkingEffort = effort
		}
	}
	entry.Message = truncateUTF8(strings.TrimSpace(entry.Message), maxProxyLogMessageBytes)
	entry.DebugData = p.DebugData
	return entry
}

/**
 * @brief 生成普通日志摘要，保留可粘贴到冷却规则测试的上游状态和正文。
 * @return 本次尝试的消息，未取得结果或错误时返回 unknown。
 */
func (p logEntryParams) message() string {
	res := p.Result
	if res != nil && res.streamLogMessage != "" && (p.StatusCode == StatusClientClosedRequest || p.StatusCode == util.StatusStreamIncomplete) {
		return res.streamLogMessage
	}
	msg := strings.TrimSpace(p.ErrMsg)
	if msg == "" {
		if res == nil {
			return "unknown"
		}
		if p.StatusCode >= 200 && p.StatusCode < 300 {
			if res.StreamDiagMsg != "" {
				return res.StreamDiagMsg
			}
			return "ok"
		}
		switch {
		case len(res.SSEErrorEvent) > 0:
			msg = "upstream SSE error"
		case res.UpstreamStatus >= http.StatusBadRequest:
			msg = fmt.Sprintf("upstream status %d", res.UpstreamStatus)
		case p.StatusCode == util.StatusFirstByteTimeout:
			return "gateway: upstream first byte timeout"
		case p.StatusCode == util.StatusStreamIncomplete:
			msg = "incomplete stream"
		default:
			msg = fmt.Sprintf("upstream status %d", p.StatusCode)
		}
		if res.StreamDiagMsg != "" && len(res.SSEErrorEvent) == 0 {
			msg += " [" + truncateUTF8(res.StreamDiagMsg, maxProxyLogMessageBytes) + "]"
		}
	} else if p.UpstreamProtocol != protocol.SystemOne && msg != errOperatorAbort.Error() {
		switch {
		case p.StatusCode == StatusClientClosedRequest:
			msg = "downstream: " + msg
		case p.StatusCode == util.StatusFirstByteTimeout || p.StatusCode == http.StatusGatewayTimeout:
			msg = "gateway: " + strings.TrimSuffix(msg, ": "+util.ErrUpstreamFirstByteTimeout.Error())
		case p.StatusCode == http.StatusBadGateway && res != nil && res.UpstreamStatus == 0:
			msg = "upstream connection failed before HTTP response: " + msg
		}
	}
	if res != nil {
		body := strings.TrimSpace(safeBodyToString(res.Body))
		included := body == p.ErrMsg || body == res.StreamDiagMsg || (len(res.SSEErrorEvent) > 0 && strings.HasSuffix(p.ErrMsg, body))
		if body != "" && !included {
			msg += ": " + truncateUTF8(body, maxProxyLogMessageBytes)
		}
		if p.ErrMsg != "" && p.IsStreaming && res.BytesReceived > 0 {
			msg += " | in=" + formatBytes(res.BytesReceived)
		}
	}
	return msg
}

func appendRetryStrategyToMessage(message, strategy string) string {
	strategy = strings.TrimSpace(strategy)
	if strategy == "" {
		return message
	}
	message = strings.TrimSpace(message)
	if message == "" {
		message = "ok"
	}
	return fmt.Sprintf("%s [%s]", message, strategy)
}

/**
 * @brief 给用量统计和额度计算取标准请求总成本。
 * @param model 计费模型。
 * @param serviceTier 本次统一服务档位。
 * @param price 渠道模型价格覆盖，nil 时沿用全局或系统目录。
 * @param res 转发结果，nil 时无用量。
 * @return 包含标准 Token 和工具费用的总成本，单位为美元。
 */
func computeRequestCostWithPrice(model string, serviceTier string, price *util.CustomModelPrice, res *fwResult) float64 {
	cost, _ := calculateRequestCost(model, serviceTier, price, res)
	return cost
}

/**
 * @brief 按真实 Token 与服务端工具消费计算一次请求的标准成本。
 * @param model 计费模型。
 * @param serviceTier 请求使用的统一服务档位。
 * @param price 渠道模型价格覆盖，nil 时沿用全局或系统目录。
 * @param res 转发结果，nil 时没有用量。
 * @return 标准总成本，工具费率独立于渠道价格。
 * @return Cursor 自有模型和逐轮费用的分项快照；能由日志统计量重算时返回 nil。
 */
func calculateRequestCost(model, serviceTier string, price *util.CustomModelPrice, res *fwResult) (float64, *util.StandardCostBreakdown) {
	if res == nil {
		return 0, nil
	}
	if res.ImageUsage != nil {
		if cost := util.CalculateImageGenerationToolCost(model, *res.ImageUsage); cost > 0 {
			return cost, nil
		}
	}
	if res.cursorBillingModel != "" && len(res.cursorUsageIncrements) > 0 {
		breakdown, ok := util.CalculateCursorCostBreakdown(model, res.cursorBillingModel, price, res.cursorUsageIncrements)
		if ok {
			return breakdown.Total, &breakdown
		}
	}
	if len(res.cursorUsageIncrements) > 1 {
		breakdown := util.CalculateIncrementalCostBreakdownWithPrice(
			model, serviceTier, res.RateCard, time.Now(), price, res.cursorUsageIncrements,
		)
		return breakdown.Total, &breakdown
	}
	return util.CalculateStandardCostBreakdownWithPrice(
		model,
		serviceTier,
		res.RateCard,
		time.Now(),
		price,
		res.InputTokens,
		res.OutputTokens,
		res.CacheReadInputTokens,
		res.Cache5mInputTokens,
		res.Cache1hInputTokens, res.Cache30mInputTokens, res.Cache12hInputTokens,
	).Total + res.ToolCostUSD, nil
}

// openAIRateCard 选择 service_tier 倍率价目：Codex OAuth 按本次是否落入购买积分区分
// 订阅额度与积分，其余渠道按 API 价目。
func openAIRateCard(codexOAuth, codexHasCredits bool) util.OpenAIRateCard {
	switch {
	case !codexOAuth:
		return util.OpenAIRateCardAPI
	case codexHasCredits:
		return util.OpenAIRateCardCodexCredits
	default:
		return util.OpenAIRateCardCodexAllowance
	}
}

func requestedServiceTier(reqCtx *proxyRequestContext) string {
	if reqCtx == nil {
		return ""
	}
	body := reqCtx.translatedBody
	if len(body) == 0 {
		body = reqCtx.body
	}
	return requestBodyServiceTier(reqCtx.upstreamProtocol, body)
}

// requestBodyServiceTier 读取上游请求体声明的计费档位：Anthropic 用 speed，其余协议用 service_tier。
func requestBodyServiceTier(upstreamProtocol protocol.Protocol, body []byte) string {
	if len(body) == 0 {
		return ""
	}
	if upstreamProtocol == protocol.Anthropic {
		return normalizeBillingServiceTier(gjson.GetBytes(body, "speed").String())
	}
	return normalizeBillingServiceTier(gjson.GetBytes(body, "service_tier").String())
}

/**
 * @brief 将计费档位归一为固定值，使日志中的档位独立于原始 JSON。
 * @param value 上游或客户端声明的档位。
 * @return 已知档位的小写常量，未知档位返回空字符串。
 */
func normalizeBillingServiceTier(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "ultrafast":
		return "ultrafast"
	case "auto":
		return "auto"
	case "priority":
		return "priority"
	case "fast":
		return "fast"
	case "flex":
		return "flex"
	case "default":
		return "default"
	case "standard":
		return "standard"
	default:
		return ""
	}
}

func serviceTierCostRank(value string) (int, bool) {
	switch normalizeBillingServiceTier(value) {
	case "flex":
		return 0, true
	case "default", "standard":
		return 1, true
	case "auto", "priority", "fast":
		return 2, true
	case "ultrafast":
		return 3, true
	default:
		return 0, false
	}
}

// resolveBillingServiceTier merges the requested tier with the upstream tier.
// priority is an explicit Fast-mode purchase and therefore a billing floor:
// gateways that omit it or echo default/standard must not silently undercharge.
// An explicit ultrafast response still wins because it carries a higher charge.
func resolveBillingServiceTier(requested, observed string) string {
	requested = normalizeBillingServiceTier(requested)
	observed = normalizeBillingServiceTier(observed)
	// auto and ultrafast are explicit upstream processing tiers. They must win
	// even when the request asked for a cheaper tier; otherwise the actual
	// upstream charge is lost.
	if observed == "auto" || observed == "ultrafast" {
		return observed
	}
	if requested == "priority" {
		return requested
	}
	if requested == "" {
		if rank, ok := serviceTierCostRank(observed); ok && rank <= 1 {
			return observed
		}
		return ""
	}
	if observed == "" {
		return requested
	}
	requestedRank, requestedOK := serviceTierCostRank(requested)
	observedRank, observedOK := serviceTierCostRank(observed)
	if !requestedOK || !observedOK || observedRank > requestedRank {
		return requested
	}
	return observed
}

// truncateErr 限制控制台和管理接口的错误摘要长度。
func truncateErr(s string) string {
	return truncateUTF8(strings.TrimSpace(s), 512)
}

// formatBytes 格式化字节数为人类可读的格式（KB/MB）
func formatBytes(b int64) string {
	const (
		kb = 1024
		mb = 1024 * 1024
	)
	switch {
	case b >= mb:
		return fmt.Sprintf("%.1fMB", float64(b)/mb)
	case b >= kb:
		return fmt.Sprintf("%.1fKB", float64(b)/kb)
	default:
		return fmt.Sprintf("%dB", b)
	}
}

// safeBodyToString 安全地将响应体转换为字符串，处理可能的gzip压缩
func safeBodyToString(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	// Go Transport 已自动解压 gzip（DisableCompression=false 且无 Accept-Encoding 时）
	// 只需检测二进制/压缩数据（上游强制返回 br/deflate 等非 gzip 编码时）
	if !isLikelyText(data) {
		return "[binary/compressed response]"
	}
	return string(data)
}

// isLikelyText 检测数据是否像文本（用于区分压缩/二进制数据）
func isLikelyText(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	// 采样前512字节
	sample := data
	if len(sample) > 512 {
		sample = sample[:512]
	}
	nonPrintable := 0
	for _, b := range sample {
		// 允许: 可打印ASCII + 常见控制字符(tab/newline/cr) + UTF-8高字节
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
			nonPrintable++
		}
	}
	// 超过10%不可打印字符视为二进制/压缩
	return nonPrintable*10 < len(sample)
}

// ============================================================================
// 超时和参数解析工具函数
// ============================================================================

// parseTimeout 从query参数或header中解析超时时间
func parseTimeout(q map[string][]string, h http.Header) time.Duration {
	// 优先 query: timeout_ms / timeout_s
	if vs, ok := q["timeout_ms"]; ok && len(vs) > 0 && vs[0] != "" {
		if ms, err := strconv.Atoi(vs[0]); err == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	if vs, ok := q["timeout_s"]; ok && len(vs) > 0 && vs[0] != "" {
		if sec, err := strconv.Atoi(vs[0]); err == nil && sec > 0 {
			return time.Duration(sec) * time.Second
		}
	}
	// header 兜底
	if v := h.Get("x-timeout-ms"); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	if v := h.Get("x-timeout-s"); v != "" {
		if sec, err := strconv.Atoi(v); err == nil && sec > 0 {
			return time.Duration(sec) * time.Second
		}
	}
	return 0
}

// ============================================================================
// Gemini相关工具函数
// ============================================================================

// formatModelDisplayName 将模型ID转换为友好的显示名称
func formatModelDisplayName(modelID string) string {
	// 简单的格式化:移除日期后缀,首字母大写
	// 例如:gemini-2.5-flash → Gemini 2.5 Flash
	parts := strings.Split(modelID, "-")
	var words []string
	for _, part := range parts {
		// 跳过日期格式(8位纯数字)
		if len(part) == 8 {
			if _, err := strconv.Atoi(part); err == nil {
				continue
			}
		}
		// 首字母大写
		if len(part) > 0 {
			words = append(words, strings.ToUpper(string(part[0]))+part[1:])
		}
	}
	return strings.Join(words, " ")
}

func looksLikeJSONDocument(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[')
}

// shouldValidateStrictJSONBody treats a declared JSON media type as a hard
// contract, including scalar documents such as true, false and null. The
// leading-byte heuristic remains only for bodies without a JSON declaration;
// multipart payloads are framed data and must never be fed to the JSON parser.
func shouldValidateStrictJSONBody(contentType string, raw []byte) bool {
	if len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	mediaType := strings.ToLower(strings.TrimSpace(contentType))
	if index := strings.IndexByte(mediaType, ';'); index >= 0 {
		mediaType = strings.TrimSpace(mediaType[:index])
	}
	if mediaType == "multipart/form-data" {
		return false
	}
	return isJSONContentType(contentType) || looksLikeJSONDocument(raw)
}

// sjsonPathJoin 拼接 sjson 路径段，用于数组索引或不带 `:` 前缀的键。
func sjsonPathJoin(prefix, segment string) string {
	escaped := sjsonPathEscape(segment)
	if prefix == "" {
		return escaped
	}
	return prefix + "." + escaped
}

// sjsonObjectPathJoin 拼接 sjson 路径段并加 `:` 前缀，强制按对象键寻址。
func sjsonObjectPathJoin(prefix, segment string) string {
	escaped := ":" + sjsonPathEscape(segment)
	if prefix == "" {
		return escaped
	}
	return prefix + "." + escaped
}

var sjsonPathEscaper = strings.NewReplacer(
	`\`, `\\`,
	`.`, `\.`,
	`|`, `\|`,
	`#`, `\#`,
	`@`, `\@`,
	`*`, `\*`,
	`?`, `\?`,
	`:`, `\:`,
)

// sjsonPathEscape 转义 sjson 路径中的特殊字符。
func sjsonPathEscape(segment string) string {
	return sjsonPathEscaper.Replace(segment)
}

// isMutableJSONObject 判定 raw 能否安全交给 gjson/sjson 做就地改写。
//
// 两个条件缺一不可，这不是重复防御：
//   - sonic.Valid 拦语法错误。gjson 对残缺输入是宽松的——`gjson.ParseBytes([]byte("{\"a\":1")).IsObject()`
//     返回 true，而 sjson.SetBytes 对同一份字节会静默返回 `,"z":1}` 且 err == nil，
//     等于把损坏的字节发给上游。
//   - IsObject 拦顶层类型。数组、字符串、null 都能通过语法校验，但按对象键去 set/delete
//     的结果没有意义。
//
// 注意它守的是"能被 sjson 安全改写"，不是"能被 encoding/json 解析"：sonic.Valid 接受
// 非法 `\u` 转义（`{"a":"\u00"}`），这类字节经 sjson 是原样透传的，不产生新的损坏。
// 需要 encoding/json 语义的调用方（如 parseOrderedJSON）必须自己用 gjson.ValidBytes。
func isMutableJSONObject(raw []byte) bool {
	return sonic.Valid(raw) && parseJSONBytesNoCopy(raw).IsObject()
}
