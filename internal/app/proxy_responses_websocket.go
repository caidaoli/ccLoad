package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/cooldown"
	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	"ccLoad/internal/traffic"
	"ccLoad/internal/util"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	responsesWebsocketRequestCreate      = "response.create"
	responsesWebsocketRequestAppend      = "response.append"
	responsesWebsocketRequestInterrupt   = "response.interrupt"
	responsesWebsocketIdleTimeout        = 5 * time.Minute
	responsesWebsocketPingInterval       = 2 * time.Minute
	responsesWebsocketWriteTimeout       = 30 * time.Second
	responsesWebsocketRetryCode          = "upstream_unavailable"
	responsesWebsocketRetryMessage       = "upstream channel failed before response output; retry the request"
	responsesWebsocketInterruptedCode    = "upstream_stream_interrupted"
	responsesWebsocketInterruptedMessage = "upstream response was interrupted; reconnect and replay the full conversation state"
)

/**
 * @brief Google OAuth 令牌及上游 API Key 不允许出现在下游申诉地址里。
 */
var responsesWebsocketAppealCredential = regexp.MustCompile(`\b(?:ya29\.[A-Za-z0-9._-]+|1//[A-Za-z0-9._-]+|sk-[A-Za-z0-9._-]{16,})`)

// responsesWebsocketUpgradePaths lists every downstream path that terminates a
// Responses WebSocket. /backend-api/codex/responses is the Codex CLI direct
// route alias (chatgpt_base_url compatible), mirrored from CLIProxyAPI
// (internal/api/server.go's codexDirect route group). /v1/codex/responses is
// the omp/pi Codex flavor path (baseUrl + "/codex/responses").
var responsesWebsocketUpgradePaths = []string{"/v1/responses", "/v1/codex/responses", "/backend-api/codex/responses"}

var responsesWebsocketUpgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	// The endpoint sits behind Bearer token auth (auth_service.go's
	// isResponsesWebsocketUpgradeRequest branch runs after token validation),
	// and a browser cross-origin WebSocket does not carry an Authorization
	// header automatically, so Origin adds no CSRF protection here. Matches
	// CLIProxyAPI, which does not check Origin on this endpoint either.
	CheckOrigin: func(*http.Request) bool { return true },
}

func isResponsesWebsocketUpgradeRequest(r *http.Request) bool {
	return r != nil && r.Method == http.MethodGet &&
		isResponsesWebsocketPath(r.URL.Path) &&
		websocket.IsWebSocketUpgrade(r)
}

func isResponsesWebsocketPath(path string) bool {
	return slices.Contains(responsesWebsocketUpgradePaths, path)
}

// responsesWebsocketTimeouts resolves the idle read deadline and ping
// interval for a connection. The two Server fields exist only so tests can
// shorten the clock to exercise the keepalive path; production never sets
// them, so this always falls back to the package constants below.
func (s *Server) responsesWebsocketTimeouts() (idle, ping time.Duration) {
	idle = s.responsesWebsocketIdleTimeoutOverride
	if idle <= 0 {
		idle = responsesWebsocketIdleTimeout
	}
	ping = s.responsesWebsocketPingIntervalOverride
	if ping <= 0 {
		ping = responsesWebsocketPingInterval
	}
	return idle, ping
}

/**
 * @brief 终结下游 Responses WebSocket 连接并按回合转发。
 * @param c 已通过鉴权的升级请求。
 * @details 显式 Session-Id 把会话状态绑定到鉴权主体，下游重连不丢失会话记录与上游亲和。
 * @note 阻塞到连接关闭；服务关闭时发送 CloseGoingAway 并断开。升级前的拒绝写 HTTP 错误响应。
 */
func (s *Server) HandleResponsesWebsocket(c *gin.Context) {
	if !websocket.IsWebSocketUpgrade(c.Request) {
		c.JSON(http.StatusUpgradeRequired, gin.H{"error": "websocket upgrade required"})
		return
	}
	tokenHash, _ := c.Get("token_hash")
	tokenHashString, _ := tokenHash.(string)
	if !s.authService.IsTokenActive(tokenHashString) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid or expired authorization"})
		return
	}
	releaseConnection, connectionLimit := s.responsesWebsocketConnections.acquire(tokenHashString)
	if connectionLimit != nil {
		setting := responsesWebsocketMaxConnectionsSetting
		message := fmt.Sprintf(
			"Responses WebSocket process-wide downstream connection limit reached (current: %d, limit: %d). Close an existing connection or increase %s, then try again.",
			connectionLimit.active,
			connectionLimit.limit,
			setting,
		)
		if connectionLimit.scope == "token" {
			setting = responsesWebsocketMaxConnectionsPerTokenSetting
			message = fmt.Sprintf(
				"Responses WebSocket downstream connection limit for this API token reached (current: %d, limit: %d). Close an existing connection for this token or increase %s, then try again.",
				connectionLimit.active,
				connectionLimit.limit,
				setting,
			)
		}
		c.JSON(http.StatusTooManyRequests, gin.H{"error": openAIProxyErrorBody{
			Message:      message,
			Type:         "rate_limit_error",
			Code:         "responses_websocket_connection_limit_exceeded",
			Setting:      setting,
			SettingValue: int64(connectionLimit.limit),
			Current:      int64(connectionLimit.active),
			Unit:         "connections",
		}})
		return
	}
	defer releaseConnection()

	upgraded, err := responsesWebsocketUpgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	conn := &responsesWebsocketDownstream{Conn: upgraded}
	defer func() { _ = conn.Close() }()
	connectionCtx, cancelConnection := context.WithCancel(context.Background())
	defer cancelConnection()
	stopShutdownClose := context.AfterFunc(s.baseCtx, func() {
		_ = conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseGoingAway, "server shutting down"),
			time.Now().Add(responsesWebsocketWriteTimeout),
		)
		cancelConnection()
		_ = conn.Close()
	})
	defer stopShutdownClose()
	idleTimeout, pingInterval := s.responsesWebsocketTimeouts()
	_ = conn.SetReadDeadline(time.Now().Add(idleTimeout))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(idleTimeout))
	})
	startResponsesWebsocketPingLoop(connectionCtx, cancelConnection, conn.Conn, pingInterval, func() bool {
		return s.authService.IsTokenActive(tokenHashString)
	})
	interrupt := &responsesWebsocketInterrupt{}
	// 读取 goroutine 可能晚于 handler 结束，不能在回调里访问会被 gin 复用的 c。
	requestPath, tokenID, maxMessageBytes := c.Request.URL.Path, c.GetInt64("token_id"), s.bodyLimits.maxForPath("/v1/responses")
	messages := readResponsesWebsocketMessages(connectionCtx, cancelConnection, conn.Conn, idleTimeout, interrupt, maxMessageBytes, func() {
		reason := fmt.Sprintf("message exceeds max_body_bytes=%d bytes (%.2f MiB)", maxMessageBytes, float64(maxMessageBytes)/(1<<20))
		log.Printf("[WARN] closed responses websocket: path=%q token_id=%d: %s", requestPath, tokenID, reason)
		_ = conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseMessageTooBig, reason),
			time.Now().Add(responsesWebsocketWriteTimeout),
		)
	})
	var executionSession *responsesExecutionSession
	var releaseExecutionSession func()
	defer func() {
		if releaseExecutionSession != nil {
			releaseExecutionSession()
		}
	}()
	for {
		var message responsesWebsocketInboundMessage
		select {
		case <-connectionCtx.Done():
			return
		case message = <-messages:
		}
		if !s.authService.IsTokenActive(tokenHashString) {
			_ = closeResponsesWebsocketPolicyViolation(conn.Conn, "authorization expired or revoked")
			return
		}
		if message.messageType != websocket.TextMessage {
			conn.countReceived(message.payload)
			if errWrite := writeResponsesWebsocketError(conn, "unsupported_frame", "only text websocket messages are supported"); errWrite != nil {
				return
			}
			continue
		}

		eventType := strings.TrimSpace(gjson.GetBytes(message.payload, "type").String())
		switch eventType {
		case responsesWebsocketRequestCreate, responsesWebsocketRequestAppend:
			if shouldClose := func() bool {
				turnTraffic, endTurnTraffic := s.beginTraffic(traffic.RequestInfo{
					AuthTokenID: tokenID, Protocol: string(protocol.Codex), Source: model.LogSourceProxy,
				})
				defer endTurnTraffic()
				conn.turn = turnTraffic
				conn.countReceived(message.payload)
				if executionSession == nil {
					sessionID := responsesExecutionSessionID(c.Request.Header)
					var errSession error
					executionSession, releaseExecutionSession, errSession = s.responsesExecutionSessions.acquire(tokenHashString, sessionID)
					if errSession != nil {
						return writeResponsesWebsocketRateLimit(conn, errSession) != nil
					}
				}
				if errAcquire := executionSession.acquireTurn(connectionCtx); errAcquire != nil {
					return true
				}
				defer executionSession.releaseTurn()
				if errAdmit := s.responsesExecutionSessions.admitTurn(executionSession); errAdmit != nil {
					if errWrite := writeResponsesWebsocketRateLimit(conn, errAdmit); errWrite != nil {
						return true
					}
					return false
				}
				turnCtx, cancelTurn := context.WithCancel(traffic.WithRequest(connectionCtx, turnTraffic))
				defer cancelTurn()
				interrupt.begin(cancelTurn, executionSession.upstream, turnTraffic)
				defer interrupt.end()
				releaseSlots, errSlots := s.acquireResponsesWebsocketTurnSlots(turnCtx, tokenHashString, c.GetInt64("token_id"))
				if errSlots != nil {
					var errWrite error
					if rpmErr, ok := errors.AsType[*tokenRPMExceededError](errSlots); ok {
						errWrite = writeResponsesWebsocketErrorPayload(conn, http.StatusTooManyRequests, openAIProxyErrorBody{
							Type: "rate_limit_error", Code: "token_rpm_exceeded", Message: rpmErr.Error(),
							RetryAfter: rpmErr.retryAfterSeconds(),
						})
					} else if errors.Is(errSlots, errTokenConcurrencyExceeded) {
						errWrite = writeResponsesWebsocketErrorPayload(conn, http.StatusTooManyRequests, openAIProxyErrorBody{
							Type: "rate_limit_error", Code: "token_concurrency_exceeded", Message: errSlots.Error(),
						})
					} else {
						errWrite = writeResponsesWebsocketError(conn, "upstream_error", errSlots.Error())
					}
					if errWrite != nil {
						return true
					}
					return false
				}
				defer releaseSlots()
				privacyMode, active := s.authService.activeTokenPrivacyMode(tokenHashString)
				if !active {
					_ = closeResponsesWebsocketPolicyViolation(conn.Conn, "authorization expired or revoked")
					return true
				}
				c.Set(tokenPrivacyModeContextKey, privacyMode)
				emptySession := len(executionSession.transcript.lastRequest) == 0
				requestBody, nativeRequestBody, errNormalize := executionSession.transcript.normalizeRequests(message.payload)
				if errNormalize != nil {
					if errors.Is(errNormalize, errResponsesWebsocketPreviousResponseNotFound) {
						s.responsesExecutionSessions.recordPreviousResponseMiss(
							executionSession,
							gjson.GetBytes(message.payload, "previous_response_id").String(),
							emptySession,
						)
						if errWrite := writeResponsesWebsocketPreviousResponseNotFound(
							conn,
							s.responsesExecutionSessions.sessionTTL(),
						); errWrite != nil {
							return true
						}
						return false
					}
					if errWrite := writeResponsesWebsocketError(conn, "invalid_request", errNormalize.Error()); errWrite != nil {
						return true
					}
					return false
				}
				// 不引用上一轮的预热自带完整输入，可留到真正生成时再发送；恢复会话时网关可能仍保存着旧历史。
				standalonePrewarm := gjson.GetBytes(message.payload, "generate").Type == gjson.False &&
					strings.TrimSpace(gjson.GetBytes(message.payload, "previous_response_id").String()) == ""
				turnResult, errTurn := s.executeResponsesWebsocketTurn(
					turnCtx, c, conn, message.payload, requestBody, nativeRequestBody, executionSession, standalonePrewarm, interrupt,
				)
				if errTurn != nil {
					if turnResult.interrupted {
						s.responsesExecutionSessions.commit(executionSession, requestBody, turnResult)
					}
					var retryErr *responsesWebsocketClientRetryError
					clientRetry := errors.As(errTurn, &retryErr)
					if clientRetry {
						executionSession.transcript.requireReplacementReplay()
					}
					if clientRetry {
						if errWrite := turnResult.writeError(conn, errTurn); errWrite != nil {
							return true
						}
						_ = closeResponsesWebsocketForClientRetry(conn.Conn)
						return true
					}
					var terminalErr *responsesWebsocketTerminalError
					if errors.As(errTurn, &terminalErr) && terminalErr.forwarded {
						turnResult.finishPrivacy()
						return false
					}
					if errWrite := turnResult.writeError(conn, errTurn); errWrite != nil {
						return true
					}
					return false
				}
				s.responsesExecutionSessions.commit(executionSession, requestBody, turnResult)
				turnResult.finishPrivacy()
				return false
			}(); shouldClose {
				return
			}
		case responsesWebsocketRequestInterrupt:
			conn.countReceived(message.payload)
			// 进行中的回合已由读协程直接中断；到这里说明没有可中断的回合，
			// 对应响应的终结事件已发出。此时回错误会被客户端算到它的下一个回合上。
			if responsesWebsocketInterruptResponseID(message.payload) == "" {
				if errWrite := writeResponsesWebsocketError(conn, "invalid_request", "response.interrupt requires response_id"); errWrite != nil {
					return
				}
			}
		default:
			conn.countReceived(message.payload)
			if errWrite := writeResponsesWebsocketError(conn, "unsupported_event", "unsupported websocket request type"); errWrite != nil {
				return
			}
		}
	}
}

/**
 * @brief 下游 Responses WebSocket 连接及其消息的流量归属。
 */
type responsesWebsocketDownstream struct {
	*websocket.Conn                  ///< 已升级的下游连接。
	turn            *traffic.Request ///< 最近回合的请求句柄，回合外的消息也归它；首个回合前为 nil。
}

/**
 * @brief 把客户端消息计入最近回合。
 * @param payload 客户端消息载荷。
 */
func (d *responsesWebsocketDownstream) countReceived(payload []byte) {
	if d.turn != nil {
		d.turn.AddClientIn(len(payload))
	}
}

type responsesWebsocketInboundMessage struct {
	messageType int
	payload     []byte
}

// readResponsesWebsocketMessages 是下游连接唯一的读者。response.interrupt 在这里
// 直接交给进行中的回合，否则它会排在要中断的回合之后，等回合结束才被读到。
func readResponsesWebsocketMessages(
	ctx context.Context,
	cancel context.CancelFunc,
	conn *websocket.Conn,
	idleTimeout time.Duration,
	interrupt *responsesWebsocketInterrupt,
	maxMessageBytes int64,
	onTooLarge func(),
) <-chan responsesWebsocketInboundMessage {
	messages := make(chan responsesWebsocketInboundMessage)
	go func() {
		defer cancel()
		for {
			messageType, reader, err := conn.NextReader()
			if err != nil {
				return
			}
			// 不用 conn.SetReadLimit：它自行发出的 1009 不带原因，客户端看不到上限。
			payload, err := io.ReadAll(io.LimitReader(reader, maxMessageBytes+1))
			if err != nil {
				return
			}
			if int64(len(payload)) > maxMessageBytes {
				onTooLarge()
				return
			}
			_ = conn.SetReadDeadline(time.Now().Add(idleTimeout))
			if messageType == websocket.TextMessage && interrupt.deliver(payload) {
				continue
			}
			select {
			case messages <- responsesWebsocketInboundMessage{messageType: messageType, payload: payload}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return messages
}

// responsesWebsocketInterrupt 把 response.interrupt 路由到当前回合。原生上游 WS
// 回合把原帧原样写到在用的上游 socket，由上游回 response.incomplete 结束回合；
// HTTP/协议转换回合在本地取消并合成 response.incomplete；原生上游失效时
// 保留既有终态或 1011 完整重放路径，不能伪造取消成功。
type responsesWebsocketInterrupt struct {
	mu         sync.Mutex
	cancel     context.CancelFunc
	upstream   *codexUpstreamWebsocketSession
	turn       *traffic.Request ///< 当前回合的请求句柄，cancel 非 nil 时有效。
	local      []byte
	responseID string
	native     bool
}

/**
 * @brief 开始接收当前回合的中断。
 * @param cancel 取消当前回合。
 * @param upstream 当前执行会话的原生上游连接。
 * @param turn 当前回合的请求句柄，读协程直接处理的中断帧计入它。
 * @note 调用方须在回合结束时调用 end。
 */
func (i *responsesWebsocketInterrupt) begin(
	cancel context.CancelFunc,
	upstream *codexUpstreamWebsocketSession,
	turn *traffic.Request,
) {
	i.mu.Lock()
	i.cancel, i.upstream, i.turn, i.local = cancel, upstream, turn, nil
	i.responseID, i.native = "", false
	i.mu.Unlock()
}

func (i *responsesWebsocketInterrupt) end() {
	i.mu.Lock()
	i.cancel, i.upstream, i.local = nil, nil, nil
	i.responseID = ""
	i.mu.Unlock()
}

// deliver 处理一个下游帧；返回 false 表示它不是可交给当前回合的中断帧。
func (i *responsesWebsocketInterrupt) deliver(payload []byte) bool {
	if i == nil || !json.Valid(payload) ||
		strings.TrimSpace(gjson.GetBytes(payload, "type").String()) != responsesWebsocketRequestInterrupt ||
		responsesWebsocketInterruptResponseID(payload) == "" {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.cancel == nil {
		return false
	}
	i.turn.AddClientIn(len(payload))
	if i.responseID == "" || i.responseID != responsesWebsocketInterruptResponseID(payload) {
		return true
	}
	if i.local != nil {
		return true
	}
	if i.native {
		// 已终结或断开的原生回合由原终态/1011重放路径收尾。
		i.upstream.forwardInterrupt(payload)
		return true
	}
	i.local = bytes.Clone(payload)
	i.cancel()
	return true
}

// observe binds cancellation to the response actually emitted by this turn and
// retires ownership before a terminal payload becomes visible downstream.
func (i *responsesWebsocketInterrupt) observe(payload []byte) {
	if i == nil {
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	switch gjson.GetBytes(payload, "type").String() {
	case "response.completed", "response.done", "response.incomplete", "response.failed", "error":
		i.responseID = ""
	default:
		if id := strings.TrimSpace(gjson.GetBytes(payload, "response.id").String()); id != "" {
			i.responseID = id
		}
	}
}

func (i *responsesWebsocketInterrupt) setNative(native bool) {
	i.mu.Lock()
	i.native = native
	i.mu.Unlock()
}

// localPayload 返回本地取消当前回合的中断帧；未本地中断时为 nil。
func (i *responsesWebsocketInterrupt) localPayload() []byte {
	if i == nil {
		return nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.local
}

func responsesWebsocketInterruptResponseID(payload []byte) string {
	responseID := gjson.GetBytes(payload, "response_id")
	if responseID.Type != gjson.String {
		return ""
	}
	return strings.TrimSpace(responseID.String())
}

/**
 * @brief 以可在当前执行会话续接的 response.incomplete 结束本地取消。
 * @param conn 下游 WebSocket 连接。
 * @param interruptPayload 含被取消响应 ID 的中断事件。
 * @param output 已交付的完整输出条目。
 * @return 已发送的完成信息，响应 ID 由本地续接；失败时为零值。
 * @return 编码或写出失败时返回错误。
 */
func writeResponsesWebsocketLocalInterrupt(
	conn *responsesWebsocketDownstream,
	interruptPayload []byte,
	output []byte,
) (responsesWebsocketTurnResult, error) {
	responseID := responsesWebsocketInterruptResponseID(interruptPayload)
	incomplete := []byte(`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"interrupted"}}}`)
	incomplete, err := sjson.SetBytes(incomplete, "response.id", responseID)
	if err != nil {
		return responsesWebsocketTurnResult{}, err
	}
	if incomplete, err = sjson.SetRawBytes(incomplete, "response.output", output); err != nil {
		return responsesWebsocketTurnResult{}, err
	}
	if err = writeResponsesWebsocketPayload(conn, incomplete); err != nil {
		return responsesWebsocketTurnResult{}, err
	}
	return responsesWebsocketTurnResult{
		completedOutput:     output,
		completedResponseID: responseID,
		localResponseID:     true,
		pendingToolCallIDs:  responsesWebsocketPendingToolCallIDs(output),
	}, nil
}

func startResponsesWebsocketPingLoop(
	ctx context.Context,
	cancel context.CancelFunc,
	conn *websocket.Conn,
	interval time.Duration,
	authorized func() bool,
) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if authorized != nil && !authorized() {
					_ = closeResponsesWebsocketPolicyViolation(conn, "authorization expired or revoked")
					cancel()
					_ = conn.Close()
					return
				}
				if err := conn.WriteControl(
					websocket.PingMessage, nil, time.Now().Add(responsesWebsocketWriteTimeout),
				); err != nil {
					cancel()
					_ = conn.Close()
					return
				}
			}
		}
	}()
}

func closeResponsesWebsocketPolicyViolation(conn *websocket.Conn, reason string) error {
	if conn == nil {
		return errors.New("websocket connection is nil")
	}
	return conn.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.ClosePolicyViolation, reason),
		time.Now().Add(responsesWebsocketWriteTimeout),
	)
}

/**
 * @brief 保存客户端可见的 Responses 终态及会话续轮信息。
 */
type responsesWebsocketTurnResult struct {
	completedOutput      []byte
	completedResponseID  string
	localResponseID      bool                           ///< 本地生成或转换的 ID 无法续接原生 Responses 上游。
	cursorHTTPToolReplay *cursorResponsesHTTPToolReplay ///< 最后一轮 HTTP Cursor 工具续轮的可重放响应。
	pendingToolCallIDs   []string
	interrupted          bool
	privacyOutput        *privacyResponseWriter
	privacyRequestID     int64
	privacyStats         *privacyStats
}

func (r responsesWebsocketTurnResult) finishPrivacy() {
	if r.privacyOutput != nil {
		r.privacyStats.finish(r.privacyOutput, r.privacyRequestID)
	}
}

/**
 * @brief 输出回合最终错误及安全重试时间，并完成同一回合的隐私诊断
 * @param conn 下游 WebSocket 连接
 * @param turnErr 回合执行失败；重放错误保持其状态与错误码
 * @return 编码或下游写入失败；成功返回 nil
 */
func (r responsesWebsocketTurnResult) writeError(conn *responsesWebsocketDownstream, turnErr error) error {
	defer r.finishPrivacy()
	var payload []byte
	if terminalErr, ok := errors.AsType[*responsesWebsocketTerminalError](turnErr); ok {
		var err error
		payload, err = normalizeResponsesWebsocketErrorCodes(terminalErr.payload)
		if err != nil {
			return err
		}
	} else {
		status := http.StatusBadRequest
		body := openAIProxyErrorBody{Type: "invalid_request_error", Code: "upstream_error", Message: turnErr.Error()}
		var retryAfter string
		if retryErr, ok := errors.AsType[*responsesWebsocketClientRetryError](turnErr); ok {
			status = retryErr.responseStatus()
			body = openAIProxyErrorBody{Type: "server_error", Code: retryErr.responseCode(), Message: retryErr.Error()}
			retryAfter = retryErr.retryAfter
		}
		event := gin.H{"type": "error", "status": status, "error": body}
		if retryAfter != "" {
			event["headers"] = map[string]string{"Retry-After": retryAfter}
		}
		var err error
		payload, err = json.Marshal(event)
		if err != nil {
			return err
		}
		payload = append(payload, '\n') // match the existing WriteJSON framing
	}
	if r.privacyOutput != nil {
		// The error body is already restored. Observe remaining placeholders
		// without replacing tokens that may be part of an original value.
		_, _ = r.privacyOutput.observer.RestoreJSON(payload)
	}
	return writeResponsesWebsocketPayload(conn, payload)
}

type responsesWebsocketTerminalError struct {
	payload   []byte
	forwarded bool
}

func (e *responsesWebsocketTerminalError) Error() string {
	if e == nil {
		return "responses websocket terminal error"
	}
	return safeBodyToString(e.payload)
}

/**
 * @brief 以 1011 关闭连接并要求客户端完整重放的回合错误
 */
type responsesWebsocketClientRetryError struct {
	status     int    ///< 客户端可见状态；零值使用默认网关错误
	code       string ///< 客户端错误码；空值使用默认重放错误码
	message    string ///< 错误说明；空值使用默认重放提示
	retryAfter string ///< 最终限流响应的安全重试时间；空值不输出
}

func (e *responsesWebsocketClientRetryError) Error() string {
	if e != nil && e.message != "" {
		return e.message
	}
	return responsesWebsocketRetryMessage
}

func (e *responsesWebsocketClientRetryError) responseCode() string {
	if e != nil && e.code != "" {
		return e.code
	}
	return responsesWebsocketRetryCode
}

func (e *responsesWebsocketClientRetryError) responseStatus() int {
	if e != nil && e.status != 0 {
		return e.status
	}
	return http.StatusBadGateway
}

/**
 * @brief 令牌并发槽已满，WebSocket 回合按 HTTP 同语义返回 429 token_concurrency_exceeded
 */
var errTokenConcurrencyExceeded = errors.New("token concurrency limit exceeded")

// acquireResponsesWebsocketTurnSlots admits one client turn before transcript
// normalization or execution. Replays and retries inside the turn reuse it.
func (s *Server) acquireResponsesWebsocketTurnSlots(ctx context.Context, tokenHash string, tokenID int64) (func(), error) {
	releaseGlobal, err := s.acquireConcurrencySlotForContext(ctx)
	if err != nil {
		return nil, err
	}
	releaseToken, active, limit, acquired := s.authService.acquireTokenConcurrencySlot(tokenHash)
	if !acquired {
		releaseGlobal()
		return nil, fmt.Errorf("%w: %d active of %d limit", errTokenConcurrencyExceeded, active, limit)
	}
	if err := ctx.Err(); err != nil {
		releaseToken()
		releaseGlobal()
		return nil, err
	}
	if err := s.authService.reserveTokenRPM(tokenID); err != nil {
		releaseToken()
		releaseGlobal()
		return nil, err
	}
	return func() {
		releaseToken()
		releaseGlobal()
	}, nil
}

/**
 * @brief 执行一个 Responses WebSocket 回合，保留最终上游错误的状态与结构
 * @param ctx 回合上下文
 * @param c 客户端请求上下文
 * @param conn 下游 WebSocket 连接
 * @param clientPayload 客户端原始事件
 * @param requestBody 完整会话请求
 * @param nativeRequestBody 原生上游增量请求
 * @param executionSession 当前执行会话
 * @param standalonePrewarm 本轮是否为不引用上一轮响应的预热，可在本地完成
 * @param interrupt 当前回合的中断状态
 * @return 已发送响应和待提交会话状态
 * @return 请求、上游或传输失败；终态与重放错误由调用方按类型处理
 */
func (s *Server) executeResponsesWebsocketTurn(
	ctx context.Context,
	c *gin.Context,
	conn *responsesWebsocketDownstream,
	clientPayload []byte,
	requestBody []byte,
	nativeRequestBody []byte,
	executionSession *responsesExecutionSession,
	standalonePrewarm bool,
	interrupt *responsesWebsocketInterrupt,
) (turnResult responsesWebsocketTurnResult, turnErr error) {
	nativeCodexWS := executionSession.upstream
	requestedModel := strings.TrimSpace(gjson.GetBytes(requestBody, "model").String())
	if requestedModel == "" {
		return responsesWebsocketTurnResult{}, errors.New("missing model in normalized websocket request")
	}
	clientModel := model.RoutingModelName(requestedModel)
	conn.turn.SetModel(clientModel)
	// 原始帧可省略 model，归一化会继承上一轮带后缀的模型名；
	// 仅非 auto 后缀跳过判断，请求体中本轮或继承的等级都允许自动改写。
	reasoningModel := requestedModel
	// 多模态回退：按完整 transcript 检测。一旦某轮带图，历史里会一直留着这张图，
	// 用完整体检测才能让后续每一轮的判定保持稳定。改写必须在令牌模型权限校验
	// 和候选选择之前，与 HTTP 入口同契约。
	if fallback := s.multimodalFallbackModel(requestedModel, requestHasNonTextContent(protocol.Codex, requestBody)); fallback != "" {
		requestedModel = fallback
	}
	// 完整 transcript 与增量回合都是 Codex 协议原始体，后缀改写必须同时落到两者上，
	// 否则重放和增量提交会带着不同的思考参数。
	requestBody = applyThinkingSuffix(requestBody, protocol.Codex, requestedModel)
	nativeRequestBody = applyThinkingSuffix(nativeRequestBody, protocol.Codex, requestedModel)
	thinkingEffort := thinkingEffortFromRequest(requestedModel, requestBody)
	modelName := model.RoutingModelName(requestedModel)

	tokenHash, _ := c.Get("token_hash")
	tokenHashString, _ := tokenHash.(string)

	if tokenHashString != "" && !s.authService.IsModelAllowed(tokenHashString, modelName) {
		return responsesWebsocketTurnResult{}, fmt.Errorf("model %q is not allowed for this token", modelName)
	}
	if tokenHashString != "" {
		_, _, exceeded := s.authService.IsCostLimitExceeded(tokenHashString)
		if exceeded {
			return responsesWebsocketTurnResult{}, errors.New("token cost limit exceeded")
		}
	}
	ctx = withChannelRestrictionToken(ctx, tokenHashString)

	candidates, err := s.selectCandidatesByModelAndClientProtocol(ctx, modelName, string(protocol.Codex))
	if err == nil {
		candidates = s.appendAntigravityCreditsCandidates(ctx, candidates, modelName, string(protocol.Codex), requestBody)
	}
	if errors.Is(err, errGenerationModelDenied) {
		return responsesWebsocketTurnResult{}, fmt.Errorf("model %q is not allowed for this token", modelName)
	}
	if err != nil {
		return responsesWebsocketTurnResult{}, fmt.Errorf("select upstream candidates: %w", err)
	}
	if tokenHashString != "" {
		if filtered, restricted := s.authService.FilterAllowedChannels(tokenHashString, candidates); restricted {
			candidates = filtered
		}
	}
	if len(candidates) == 0 {
		status, body := s.noRouteError(ctx, modelName, protocol.Codex)
		if err := writeResponsesWebsocketErrorPayload(conn, status, body); err != nil {
			return responsesWebsocketTurnResult{}, err
		}
		return responsesWebsocketTurnResult{}, &responsesWebsocketTerminalError{forwarded: true}
	}
	reqChannelFilter := extractRequestedChannelFilter(c.Request)
	if reqChannelFilter.hasFilter {
		candidates, _ = filterByRequestedChannel(candidates, reqChannelFilter)
		if len(candidates) == 0 {
			return responsesWebsocketTurnResult{}, errors.New(requestedChannelUnavailableMessage)
		}
	}
	// 客户端启动就会预热，未必有后续请求；真正生成时再占用上游连接与额度。
	if standalonePrewarm {
		return writeResponsesWebsocketSyntheticPrewarm(conn, requestBody)
	}
	sessionAffinityKey, sessionAffinity, hasSessionAffinity := s.lookupCodexSessionAffinity(tokenHashString, c.Request.Header, time.Now())
	if hasSessionAffinity {
		candidates = s.preferSessionAffinityChannel(candidates, sessionAffinity.channelID)
	}
	if channelID, ok := executionSession.routeChannelSnapshot(); ok {
		candidates = prioritizePinnedChannel(candidates, channelID)
	}

	startTime := time.Now()
	tokenID, _ := c.Get("token_id")
	tokenIDInt64, _ := tokenID.(int64)
	privacySession := s.privacySession(c)
	requestBody, err = privacySession.MaskJSON(requestBody)
	if err == nil {
		nativeRequestBody, err = privacySession.MaskJSON(nativeRequestBody)
	}
	if err == nil {
		clientPayload, err = privacySession.MaskJSON(clientPayload)
	}
	if err != nil {
		return responsesWebsocketTurnResult{}, s.rejectPrivacyRequest(&proxyRequestContext{
			clientModel: clientModel, clientProtocol: protocol.Codex, isStreaming: true,
			tokenID: tokenIDInt64, clientIP: c.ClientIP(), startTime: startTime, privacySession: privacySession,
			trafficRequest: traffic.RequestFrom(ctx),
		}, err)
	}
	ctx = withPrivacySession(ctx, privacySession)
	header := responsesWebsocketUpstreamHeaders(c.Request.Header)
	header.Set("Content-Type", "application/json")
	reqCtx := &proxyRequestContext{
		clientModel:        clientModel,
		originalModel:      modelName,
		requestedModel:     requestedModel,
		clientProtocol:     protocol.Codex,
		codexClient:        isCodexMultiAgentClient(codexMultiAgentUserAgent(c.Request.Header)),
		requestMethod:      http.MethodPost,
		requestPath:        "/v1/responses",
		rawQuery:           c.Request.URL.RawQuery,
		body:               requestBody,
		translatedBody:     requestBody,
		header:             header,
		isStreaming:        true,
		tokenHash:          tokenHashString,
		tokenID:            tokenIDInt64,
		clientIP:           c.ClientIP(),
		startTime:          startTime,
		thinkingEffort:     thinkingEffort,
		privacySession:     privacySession,
		trafficRequest:     traffic.RequestFrom(ctx),
		routingSession:     executionSession,
		nativeCodexWS:      nativeCodexWS,
		nativeCodexBody:    nativeRequestBody,
		sessionAffinityKey: sessionAffinityKey,
		sessionAffinity:    sessionAffinity,
	}
	if s.reasoningTarget(reqCtx) {
		s.prepareReasoningTurn(ctx, reqCtx, candidates, requestBody, clientPayload, hasExplicitThinkingSuffix(reasoningModel))
	}
	ctx = withReasoningRequest(ctx, reqCtx)
	reqCtx.observer = &ForwardObserver{
		OnBytesRead: func(n int64) {
			s.activeRequests.AddBytes(reqCtx.activeReqID, n)
		},
		OnFirstByteRead: func(firstByteTime time.Duration) {
			s.activeRequests.SetClientFirstByteTime(reqCtx.activeReqID, firstByteTime)
		},
		OnUpstreamWebsocket: func(upstreamWebsocket bool) {
			interrupt.setNative(upstreamWebsocket)
			s.activeRequests.SetUpstreamWebsocket(reqCtx.activeReqID, upstreamWebsocket)
		},
		OnDebugCapture: func(dc *debugCapture) {
			dc.captureSessionRequest(responsesSessionRequestBody(reqCtx))
			s.activeRequests.SetDebugCapture(reqCtx.activeReqID, dc)
		},
		OnThinkingEffort: func(sent, client string) {
			s.activeRequests.SetThinkingEffort(reqCtx.activeReqID, sent, client)
		},
	}
	defer func() {
		if reqCtx.activeReqID > 0 {
			s.activeRequests.Remove(reqCtx.activeReqID)
		}
	}()

	bridgeWriter := newResponsesWebsocketBridgeWriter(conn, s.bodyLimits.maxForPath("/v1/responses"))
	bridgeWriter.interrupt = interrupt
	var outputWriter http.ResponseWriter = bridgeWriter
	var privacyOutput *privacyResponseWriter
	if privacySession != nil {
		privacyOutput = newPrivacyResponseWriter(bridgeWriter, privacySession)
		outputWriter = privacyOutput
		defer func() {
			turnResult.privacyOutput = privacyOutput
			turnResult.privacyRequestID = reqCtx.activeReqID
			turnResult.privacyStats = &s.privacyStats
		}()
	}
	clientReplay := false
	stopBeforeNativeWebsocket := func(current, next *model.Config, result *proxyResult) bool {
		// 管理员中断要继续切渠道，不在此处收口。
		if result == nil || result.operatorAborted {
			return false
		}
		if isNativeCodexWebsocketCandidate(current) || !isNativeCodexWebsocketCandidate(next) {
			return false
		}
		if !isResponsesWebsocketClientRetryAction(result.nextAction) {
			return false
		}
		clientReplay = true
		return true
	}
	lastResult, succeeded := s.runProxyAttemptLoopWithFailureBoundary(
		ctx, candidates, reqCtx, outputWriter, stopBeforeNativeWebsocket,
	)
	if privacyOutput != nil {
		if finishErr := privacyOutput.Finish(); finishErr != nil {
			return responsesWebsocketTurnResult{}, &responsesWebsocketClientRetryError{
				code: responsesWebsocketInterruptedCode, message: "privacy response restoration failed",
			}
		}
		if lastResult != nil && len(lastResult.body) > 0 {
			if restored, restoreErr := privacySession.RestoreJSON(lastResult.body); restoreErr == nil {
				lastResult.body = restored
			}
		}
	}
	if bridgeWriter.closedForMessageTooBig {
		return responsesWebsocketTurnResult{}, &responsesWebsocketTerminalError{forwarded: true}
	}
	if bridgeWriter.failed && isResponsesWebsocketTerminalPayload(bridgeWriter.failedPayload) {
		return responsesWebsocketTurnResult{}, &responsesWebsocketTerminalError{
			payload: bytes.Clone(bridgeWriter.failedPayload), forwarded: true,
		}
	}
	// 本地中断按客户端取消收尾（499、不冷却、不换渠道）；上游抢先终结时以上游为准。
	if payload := interrupt.localPayload(); payload != nil && !bridgeWriter.completed {
		return writeResponsesWebsocketLocalInterrupt(conn, payload, bridgeWriter.collectedOutput())
	}
	if clientReplay && !succeeded {
		return responsesWebsocketTurnResult{}, &responsesWebsocketClientRetryError{}
	}
	if succeeded {
		if !bridgeWriter.completed {
			// 裸 error 事件（server_is_overloaded 等）终结不了回合，和流被截断是同一种
			// 故障：回合没有终结事件，只能中断连接让客户端完整重放。
			message := responsesWebsocketInterruptedMessage
			if bridgeWriter.failed {
				message = responsesWebsocketUpstreamErrorMessage(bridgeWriter.failedPayload)
			}
			interruptedOutput := bridgeWriter.collectedOutput()
			pendingToolCallIDs := responsesWebsocketPendingToolCallIDs(interruptedOutput)
			turnResult := responsesWebsocketTurnResult{}
			if len(pendingToolCallIDs) > 0 {
				// Preserve completed tool calls in the execution transcript so the
				// client's matching tool output is not orphaned on reconnect.
				turnResult = responsesWebsocketTurnResult{
					completedOutput:    interruptedOutput,
					pendingToolCallIDs: pendingToolCallIDs,
					interrupted:        true,
				}
			}
			return turnResult, &responsesWebsocketClientRetryError{
				code:    responsesWebsocketInterruptedCode,
				message: message,
			}
		}
		return responsesWebsocketTurnResult{
			completedOutput:     bytes.Clone(bridgeWriter.completedOutput),
			completedResponseID: bridgeWriter.completedResponseID,
			localResponseID: lastResult.responsesTurn.localResponseID &&
				lastResult.responsesTurn.completedResponseID == bridgeWriter.completedResponseID,
			pendingToolCallIDs: responsesWebsocketPendingToolCallIDs(bridgeWriter.completedOutput),
		}, nil
	}
	hasPoolRetryAfter := s.annotatePoolCooldownRetryAfter(ctx, reqCtx, lastResult)
	originalStatus := determineFinalClientStatus(lastResult)
	status := s.clientFacingFinalStatus(reqCtx.codexClient, lastResult)
	if originalStatus == http.StatusTooManyRequests && status == http.StatusServiceUnavailable {
		return responsesWebsocketTurnResult{}, &responsesWebsocketClientRetryError{
			status:     http.StatusServiceUnavailable,
			code:       "upstream_rate_limited",
			message:    "all upstream channels were rate limited; reconnect and retry the request",
			retryAfter: lastResult.header.Get("Retry-After"),
		}
	}
	if lastResult != nil && status == http.StatusForbidden && lastResult.channelID != nil &&
		slices.ContainsFunc(candidates, func(cfg *model.Config) bool {
			return cfg.ID == *lastResult.channelID && cfg.UsesAntigravityOAuth()
		}) && isAntigravityPermissionReason(status, lastResult.body, "TOS_VIOLATION") {
		return responsesWebsocketTurnResult{}, &responsesWebsocketTerminalError{
			payload: responsesWebsocketAntigravityTOSError(lastResult.body),
		}
	}
	if lastResult != nil && status == http.StatusRequestEntityTooLarge &&
		isResponsesWebsocketMessageTooBigPayload(lastResult.body) {
		if errClose := conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseMessageTooBig, "upstream websocket message too big"),
			time.Now().Add(responsesWebsocketWriteTimeout),
		); errClose != nil {
			return responsesWebsocketTurnResult{}, errClose
		}
		return responsesWebsocketTurnResult{}, &responsesWebsocketTerminalError{forwarded: true}
	}
	if lastResult != nil && lastResult.upstreamErrorEvent && isResponsesWebsocketFailurePayload(lastResult.body) {
		payload := normalizeResponsesWebsocketAccountQuotaError(lastResult.body)
		if isResponsesWebsocketTerminalPayload(payload) {
			if hasPoolRetryAfter {
				payload = reconcileResponsesWebsocketRetryAfter(payload, lastResult.header.Get("Retry-After"))
			}
			return responsesWebsocketTurnResult{}, &responsesWebsocketTerminalError{payload: bytes.Clone(payload)}
		}
		// 候选全部失败后剩下的裸 error 事件同样终结不了回合，转发给客户端只会让它
		// 一直等下去，必须按中断处理。
		return responsesWebsocketTurnResult{}, &responsesWebsocketClientRetryError{
			code:    responsesWebsocketInterruptedCode,
			message: responsesWebsocketUpstreamErrorMessage(lastResult.body),
		}
	}
	// A 598/599 result is an internal stream failure, not a client-visible
	// Responses error payload. When every candidate is exhausted (including an
	// administrator abort of a heartbeat-only stream), forwarding its diagnostic
	// text through the generic error path would emit a 400 `upstream_error` and
	// leave the WebSocket open with no turn terminator. Make it client-retryable,
	// matching the already-committed interruption path above.
	if lastResult != nil && (lastResult.operatorAborted || util.IsModelScopedStreamFailure(lastResult.status)) {
		return responsesWebsocketTurnResult{}, &responsesWebsocketClientRetryError{
			status:  status,
			code:    responsesWebsocketInterruptedCode,
			message: responsesWebsocketInterruptedMessage,
		}
	}
	message := fmt.Sprintf("upstream status %d", status)
	errorType := "invalid_request_error"
	if status == http.StatusTooManyRequests {
		errorType = "rate_limit_error"
	} else if status >= http.StatusInternalServerError {
		errorType = "server_error"
	}
	var errorBody any
	headers := make(map[string]string)
	if lastResult != nil {
		if len(lastResult.body) > 0 {
			message += ": " + safeBodyToString(lastResult.body)
			if upstreamError := responsesWebsocketHTTPErrorObject(lastResult.body); upstreamError != nil {
				errorBody = upstreamError
			}
		}
		for name, values := range lastResult.header {
			if isForwardableWebsocketErrorHeader(name) && len(values) > 0 {
				headers[name] = values[0]
			}
		}
		if !lastResult.upstreamErrorEvent && !hasPoolRetryAfter {
			addResponsesWebsocketRetryHeaders(headers, lastResult.body)
		}
	}
	if errorBody == nil {
		errorBody = openAIProxyErrorBody{Type: errorType, Code: "upstream_error", Message: message}
	}
	event := gin.H{"type": "error", "status": status, "error": errorBody}
	if len(headers) > 0 {
		event["headers"] = headers
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return responsesWebsocketTurnResult{}, err
	}
	if hasPoolRetryAfter {
		payload = reconcileResponsesWebsocketRetryAfter(payload, lastResult.header.Get("Retry-After"))
	}
	return responsesWebsocketTurnResult{}, &responsesWebsocketTerminalError{payload: payload}
}

/**
 * @brief 生成终结 Responses WebSocket 回合的 Antigravity 服务条款拒绝事件。
 * @param body 已确认包含 Antigravity 403 TOS ErrorInfo 的上游错误正文。
 * @return 标准权限错误及上游提供的有效 HTTPS 申诉地址。
 */
func responsesWebsocketAntigravityTOSError(body []byte) []byte {
	detail := gin.H{
		"type": "permission_error", "code": "tos_violation",
		"message": "Antigravity account suspended for TOS_VIOLATION", "retryable": false,
	}
appeal:
	for failure := range antigravityauth.RPCErrorObjects(body) {
		for _, info := range failure.Get("details").Array() {
			if info.Get("@type").Str != "type.googleapis.com/google.rpc.ErrorInfo" ||
				!antigravityauth.IsTOSViolationReason(info.Get("reason").Str) {
				continue
			}
			link := strings.TrimSpace(info.Get("metadata.appeal_url").Str)
			parsed, err := url.Parse(link)
			if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil {
				continue
			}
			query, err := url.ParseQuery(parsed.RawQuery)
			if err != nil {
				continue
			}
			for name := range query {
				if strings.EqualFold(name, "plt") {
					query.Set(name, "[REDACTED]")
				}
			}
			parsed.RawQuery = query.Encode()
			decoded, err := url.QueryUnescape(parsed.String())
			if err != nil || responsesWebsocketAppealCredential.MatchString(decoded) {
				continue
			}
			detail["appeal_url"] = parsed.String()
			break appeal
		}
	}
	payload, _ := json.Marshal(gin.H{"type": "error", "status": http.StatusForbidden, "error": detail})
	return payload
}

/**
 * @brief 让最终 WebSocket 失败帧只暴露池级重试时间。
 * @param payload 将下发的错误 JSON。
 * @param deadline 网关根据全部可用渠道计算的 Retry-After 秒数。
 * @return 保留其他字段，更新顶层和已有重试提示的内层 headers。
 */
func reconcileResponsesWebsocketRetryAfter(payload []byte, deadline string) []byte {
	for _, path := range [...]string{"headers", "error.headers", "body.headers", "body.error.headers", "response.error.headers"} {
		var hints map[string]json.RawMessage
		if obj := gjson.GetBytes(payload, path); obj.IsObject() {
			_ = json.Unmarshal([]byte(obj.Raw), &hints)
		}
		rewrite := path == "headers"
		for name := range hints {
			switch http.CanonicalHeaderKey(strings.TrimSpace(name)) {
			case "Retry-After", "Retry-After-Ms":
				delete(hints, name)
				rewrite = true
			}
		}
		if rewrite {
			if hints == nil {
				hints = make(map[string]json.RawMessage)
			}
			hints["Retry-After"] = json.RawMessage(jsonEscapedString(deadline))
			payload, _ = sjson.SetBytes(payload, path, hints)
		}
	}
	return payload
}

/**
 * @brief 补充最终 HTTP 错误正文携带的有效重试提示。
 * @param headers 已保留的 HTTP 响应头；同名 HTTP 头优先。
 * @param body 上游 HTTP 错误正文。
 */
func addResponsesWebsocketRetryHeaders(headers map[string]string, body []byte) {
	_, embedded := websocketErrorStatusAndHeaders(body)
	for name := range headers {
		embedded.Del(name)
	}
	if _, valid := util.ParseRetryAfterHint(embedded, time.Now()); valid {
		headers["Retry-After"] = embedded.Get("Retry-After")
	}
	millisValue := embedded.Get("Retry-After-Ms")
	if millis, err := strconv.ParseUint(millisValue, 10, 64); err == nil && millis <= uint64((1<<63-1)/time.Millisecond) {
		headers["Retry-After-Ms"] = millisValue
	}
}

func isNativeCodexWebsocketCandidate(candidate *model.Config) bool {
	return candidate != nil && candidate.Websockets && !candidate.UsesXAIOAuth() &&
		configCanUseUpstreamProtocol(candidate, protocol.Codex)
}

/**
 * @brief 判断从 HTTP 切到原生 WebSocket 前是否要求客户端重连重放。
 * @param action 当前渠道耗尽后的动作。
 * @return 需要客户端重放时为 true。ActionSkipKey 不冷却当前渠道，重连会再次选中它，
 * 因此由网关在本轮直接向新连接发送完整历史。
 */
func isResponsesWebsocketClientRetryAction(action cooldown.Action) bool {
	switch action {
	case cooldown.ActionRetryKey, cooldown.ActionRetryModel, cooldown.ActionRetryChannel, cooldown.ActionSkipChannel:
		return true
	default:
		return false
	}
}

/**
 * @brief 在本地完成自带完整输入的预热，不访问上游；预热输入由会话保存，随下一个生成回合完整发送。
 * @param conn 下游连接。
 * @param request 归一化后的预热请求。
 * @return 已发送的响应 ID 与空输出，供会话续接。
 * @return 响应编码或写入下游失败时返回错误。
 */
func writeResponsesWebsocketSyntheticPrewarm(
	conn *responsesWebsocketDownstream,
	request []byte,
) (responsesWebsocketTurnResult, error) {
	responseID := "resp_prewarm_" + util.NewUUIDv4()
	createdAt := time.Now().Unix()
	modelName := strings.TrimSpace(gjson.GetBytes(request, "model").String())
	response := map[string]any{
		"id": responseID, "object": "response", "created_at": createdAt,
		"status": "in_progress", "background": false, "error": nil,
		"model": modelName, "output": []any{},
	}
	created, err := json.Marshal(map[string]any{
		"type": "response.created", "sequence_number": 0, "response": response,
	})
	if err != nil {
		return responsesWebsocketTurnResult{}, err
	}
	if err = writeResponsesWebsocketPayload(conn, created); err != nil {
		return responsesWebsocketTurnResult{}, err
	}
	response["status"] = "completed"
	response["usage"] = map[string]any{"input_tokens": 0, "output_tokens": 0, "total_tokens": 0}
	completed, err := json.Marshal(map[string]any{
		"type": "response.completed", "sequence_number": 1, "response": response,
	})
	if err != nil {
		return responsesWebsocketTurnResult{}, err
	}
	if err = writeResponsesWebsocketPayload(conn, completed); err != nil {
		return responsesWebsocketTurnResult{}, err
	}
	return responsesWebsocketTurnResult{
		completedOutput: []byte("[]"), completedResponseID: responseID, localResponseID: true,
	}, nil
}

/**
 * @brief 识别可作为失败回合正文的上游 JSON 事件。
 * @param payload 上游返回的正文。
 * @return 正文是合法 JSON 且代表失败时返回 true。
 */
func isResponsesWebsocketFailurePayload(payload []byte) bool {
	if !json.Valid(payload) {
		return false
	}
	event := parseJSONBytesNoCopy(payload)
	eventType := strings.TrimSpace(event.Get("type").Str)
	return eventType == "error" || responsesTerminalType(eventType, event) == "response.failed"
}

/**
 * @brief 判断上游失败正文能否终结客户端回合。
 * @param payload 上游失败事件的正文。
 * @return response.failed 或携带 HTTP 状态的 error 返回 true。
 * @details 裸 error 缺少 HTTP 状态时客户端会继续等待终态，连接断开后才能重放。
 */
func isResponsesWebsocketTerminalPayload(payload []byte) bool {
	event := parseJSONBytesNoCopy(payload)
	eventType := strings.TrimSpace(event.Get("type").Str)
	if responsesTerminalType(eventType, event) == "response.failed" {
		return true
	}
	if eventType == "error" {
		status, _ := websocketErrorStatusAndHeaders(payload)
		return status != 0
	}
	return false
}

/**
 * @brief 让结构化凭证额度错误在 Responses WebSocket 中携带可终结回合的状态。
 * @param payload 响应流中的 JSON 消息。
 * @return 带 HTTP 429 状态的凭证额度 error 帧；普通失败事件保留原结构。
 */
func normalizeResponsesWebsocketAccountQuotaError(payload []byte) []byte {
	event := gjson.ParseBytes(payload)
	eventType := event.Get("type").Str
	reason := util.AccountQuotaErrorReason(payload)
	if reason == util.CodexSubscriptionSharingQuotaCode &&
		(eventType == "error" || responsesTerminalType(eventType, event) == "response.failed") {
		if eventType != "error" {
			payload, _ = sjson.SetBytes(payload, "type", "error")
			payload, _ = sjson.DeleteBytes(payload, "response")
			eventType = "error"
		}
		switch {
		case event.Get("error").IsObject():
		case event.Get("response.error").IsObject():
			payload, _ = sjson.SetRawBytes(payload, "error", []byte(event.Get("response.error").Raw))
		case event.Get("body.error").IsObject():
			failure := event.Get("body.error")
			payload, _ = sjson.SetRawBytes(payload, "error", []byte(failure.Raw))
			payload, _ = sjson.DeleteBytes(payload, "body")
		default:
			message := cmp.Or(event.Get("message").Str, "ChatGPT subscription sharing usage limit exceeded")
			payload, _ = sjson.SetBytes(payload, "error", openAIProxyErrorBody{
				Type: "rate_limit_error", Code: reason, Message: message,
			})
		}
	}
	status := event.Get("status")
	if eventType == "error" && reason != "" && (status.Type != gjson.Number || status.Int() != http.StatusTooManyRequests) {
		payload, _ = sjson.SetBytes(payload, "status", http.StatusTooManyRequests)
	}
	return payload
}

/**
 * @brief 从上游 HTTP 错误中提取可放入 WebSocket error 字段的对象。
 * @param body 上游 HTTP 错误正文，可能使用 Google 单元素数组包装。
 * @return 结构化错误对象；没有可用对象时返回 nil，由调用方生成通用错误。
 */
func responsesWebsocketHTTPErrorObject(body []byte) json.RawMessage {
	parsed, err := parseOrderedJSON(body)
	if err != nil {
		return nil
	}
	wrapped := parsed.kind == '[' && len(parsed.array) == 1
	if wrapped {
		parsed = parsed.array[0]
	}
	_, upstreamError := parsed.objectMember("error")
	if upstreamError == nil && !wrapped {
		if _, code := parsed.objectMember("code"); code != nil {
			upstreamError = parsed
		}
	}
	if upstreamError != nil && upstreamError.kind == '{' {
		return upstreamError.render()
	}
	return nil
}

/**
 * @brief 在 Responses WebSocket 下发前把错误码统一为客户端接受的字符串或 null。
 * @param payload 终态错误帧，分类与重试已基于原始上游错误完成。
 * @return 归一后的帧，保留已有字符串、null 和其余字段。
 * @return 上游帧无法解析时返回 JSON 错误。
 */
func normalizeResponsesWebsocketErrorCodes(payload []byte) ([]byte, error) {
	event, err := parseOrderedJSON(payload)
	if err != nil {
		return nil, err
	}
	_, response := event.objectMember("response")
	for _, parent := range [...]*orderedJSONNode{event, response} {
		if parent == nil {
			continue
		}
		_, upstreamError := parent.objectMember("error")
		if upstreamError == nil {
			continue
		}
		_, rawCode := upstreamError.objectMember("code")
		if rawCode == nil {
			continue
		}
		code := gjson.Parse(rawCode.raw)
		if code.Type == gjson.String || code.Type == gjson.Null {
			continue
		}
		var replacement string
		if _, status := upstreamError.objectMember("status"); status != nil {
			replacement = strings.TrimSpace(gjson.Parse(status.raw).Str)
		}
		if replacement == "" && (code.Type == gjson.Number || code.Type == gjson.True || code.Type == gjson.False) {
			replacement = code.Raw
		}
		if replacement == "" {
			upstreamError.removePath([]string{"code"})
		} else {
			upstreamError.overridePath([]string{"code"}, &orderedJSONNode{kind: 's', raw: jsonEscapedString(replacement)})
		}
	}
	return event.render(), nil
}

// responsesWebsocketUpstreamErrorMessage 把上游错误事件的原因带进中断提示，
// 客户端重放前才能看到真实故障，而不是只有一句通用的中断说明。
func responsesWebsocketUpstreamErrorMessage(payload []byte) string {
	message := strings.TrimSpace(gjson.GetBytes(payload, "error.message").String())
	if message == "" {
		return responsesWebsocketInterruptedMessage
	}
	return message + "; " + responsesWebsocketInterruptedMessage
}

func isResponsesWebsocketMessageTooBigPayload(payload []byte) bool {
	return strings.TrimSpace(gjson.GetBytes(payload, "error.code").String()) == "message_too_big"
}

func prioritizePinnedChannel(candidates []*model.Config, channelID int64) []*model.Config {
	for index, candidate := range candidates {
		if candidate == nil || candidate.ID != channelID || index == 0 {
			continue
		}
		ordered := make([]*model.Config, 0, len(candidates))
		ordered = append(ordered, candidate)
		ordered = append(ordered, candidates[:index]...)
		ordered = append(ordered, candidates[index+1:]...)
		return ordered
	}
	return candidates
}

func responsesWebsocketUpstreamHeaders(source http.Header) http.Header {
	header := source.Clone()
	for key := range header {
		if strings.EqualFold(key, "Origin") || strings.HasPrefix(strings.ToLower(key), "sec-websocket-") {
			header.Del(key)
		}
	}
	header.Del("Connection")
	header.Del("Upgrade")
	return header
}

/**
 * @brief 把一个回合的上游 SSE 转写为下游 WebSocket 消息的 ResponseWriter。
 */
type responsesWebsocketBridgeWriter struct {
	interrupt              *responsesWebsocketInterrupt
	conn                   *responsesWebsocketDownstream ///< 接收转写消息并做流量归属的下游连接。
	header                 http.Header
	pending                bytes.Buffer
	completed              bool
	completedOutput        []byte
	completedResponseID    string
	failed                 bool
	failedPayload          []byte
	closedForMessageTooBig bool
	outputItemsByIndex     map[int64][]byte
	outputItemsUnindexed   [][]byte
	outputItemsBytes       int64
	maxBodyBytes           int64
}

/**
 * @brief 建立一个回合的转写器。
 * @param conn 下游 WebSocket 连接。
 * @param maxBodyBytes 单个事件与输出快照的字节上限。
 * @return 转写器，仅供当前回合使用。
 */
func newResponsesWebsocketBridgeWriter(conn *responsesWebsocketDownstream, maxBodyBytes int64) *responsesWebsocketBridgeWriter {
	return &responsesWebsocketBridgeWriter{
		conn:               conn,
		header:             make(http.Header),
		outputItemsByIndex: make(map[int64][]byte),
		maxBodyBytes:       maxBodyBytes,
	}
}

func (w *responsesWebsocketBridgeWriter) Header() http.Header {
	return w.header
}

/**
 * @brief 满足 http.ResponseWriter；WebSocket 帧不携带 HTTP 状态码，因此忽略。
 */
func (w *responsesWebsocketBridgeWriter) WriteHeader(int) {}

/**
 * @brief 将上游 SSE 字节写入下游 WebSocket，并收集跨轮续接数据。
 * @param data 要写入的 SSE 字节，可包含部分事件。
 * @return 接收的字节数；写入失败或关闭连接时返回 0。
 * @return 正文超限、事件畸形或 WebSocket 写入失败时返回错误。
 */
func (w *responsesWebsocketBridgeWriter) Write(data []byte) (int, error) {
	if w == nil || w.conn == nil {
		return 0, errors.New("websocket connection is nil")
	}
	originalLen := len(data)
	_, _ = w.pending.Write(data)
	if int64(w.pending.Len()) > w.maxBodyBytes {
		return 0, errors.New("upstream SSE event exceeds websocket body limit")
	}
	for {
		rawEvent, ok := nextSSEEvent(&w.pending)
		if !ok {
			break
		}
		eventType, payload := parseSSEEventChunk(rawEvent)
		if len(payload) == 0 || bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
			continue
		}
		if !json.Valid(payload) {
			return 0, errors.New("invalid JSON in upstream SSE event")
		}
		event := parseJSONBytesNoCopy(payload)
		payloadType := strings.TrimSpace(event.Get("type").Str)
		// 缺少 type 的错误帧与 SSE 解析器同样按 error 处理，并补齐 type 再下发。
		eventType = cmp.Or(payloadType, eventType, codexResponseEventType(payload, false))
		if payloadType == "" && eventType != "" {
			var err error
			payload, err = sjson.SetBytes(payload, "type", eventType)
			if err != nil {
				return 0, err
			}
		}
		w.interrupt.observe(payload)
		if err := w.collectOutputItem(eventType, payload); err != nil {
			return 0, err
		}
		terminalType := responsesTerminalType(eventType, event)
		if isSuccessfulResponsesTerminal(terminalType) {
			w.completed = true
			output := event.Get("response.output")
			if output.IsArray() && len(output.Array()) > 0 {
				w.completedOutput = w.reconcileCompletedOutput(output)
			} else {
				w.completedOutput = w.collectedOutput()
			}
			if (output.IsArray() || !bytes.Equal(w.completedOutput, []byte("[]"))) &&
				!bytes.Equal(w.completedOutput, []byte(output.Raw)) {
				if reconciled, errSet := sjson.SetRawBytes(payload, "response.output", w.completedOutput); errSet == nil {
					payload = reconciled
				}
			}
			w.completedResponseID = strings.Clone(strings.TrimSpace(event.Get("response.id").String()))
		}
		if isResponsesWebsocketMessageTooBigPayload(payload) {
			if err := w.conn.WriteControl(
				websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseMessageTooBig, "upstream websocket message too big"),
				time.Now().Add(responsesWebsocketWriteTimeout),
			); err != nil {
				return 0, err
			}
			w.failed = true
			w.failedPayload = bytes.Clone(payload)
			w.closedForMessageTooBig = true
			return 0, nil
		}
		if eventType == "error" || terminalType == "response.failed" {
			payload = normalizeResponsesWebsocketAccountQuotaError(payload)
			w.failed = true
			w.failedPayload = bytes.Clone(payload)
			// 裸 error 不能终结回合，由回合层尝试换候选或让客户端重连。
			if eventType == "error" && !isResponsesWebsocketTerminalPayload(payload) {
				continue
			}
			var err error
			payload, err = normalizeResponsesWebsocketErrorCodes(payload)
			if err != nil {
				return 0, err
			}
		}
		if err := writeResponsesWebsocketPayload(w.conn, payload); err != nil {
			return 0, err
		}
	}
	return originalLen, nil
}

func (w *responsesWebsocketBridgeWriter) Flush() {}

func (w *responsesWebsocketBridgeWriter) SetWriteDeadline(deadline time.Time) error {
	if w == nil || w.conn == nil {
		return errors.New("websocket connection is nil")
	}
	return w.conn.SetWriteDeadline(deadline)
}

// collectOutputItem 累积单轮 output item 快照供 transcript 回放。pending 的
// 单事件上限挡不住海量小事件：每个事件解析完就被清空，快照却逐条 clone
// 留在内存里，所以这里必须再压一道累计字节上限（与请求侧 transcript 同限）。
func (w *responsesWebsocketBridgeWriter) collectOutputItem(eventType string, payload []byte) error {
	if eventType != "response.output_item.done" {
		return nil
	}
	item := gjson.GetBytes(payload, "item")
	if !item.Exists() || !item.IsObject() {
		return nil
	}
	itemBytes := bytes.Clone([]byte(item.Raw))
	index := gjson.GetBytes(payload, "output_index")
	if index.Exists() {
		key := index.Int()
		w.outputItemsBytes += int64(len(itemBytes)) - int64(len(w.outputItemsByIndex[key]))
		w.outputItemsByIndex[key] = itemBytes
	} else {
		w.outputItemsBytes += int64(len(itemBytes))
		w.outputItemsUnindexed = append(w.outputItemsUnindexed, itemBytes)
	}
	if w.outputItemsBytes > w.maxBodyBytes {
		return errors.New("upstream response output exceeds websocket transcript limit")
	}
	return nil
}

func (w *responsesWebsocketBridgeWriter) collectedOutput() []byte {
	items := make([]json.RawMessage, 0, len(w.outputItemsByIndex)+len(w.outputItemsUnindexed))
	appendItem := func(raw []byte) {
		item := gjson.ParseBytes(raw)
		if isResponsesWebsocketToolCallType(item.Get("type").String()) &&
			!isCompleteResponsesWebsocketToolCall(item) {
			return
		}
		items = append(items, bytes.Clone(raw))
	}
	indices := make([]int, 0, len(w.outputItemsByIndex))
	for index := range w.outputItemsByIndex {
		indices = append(indices, int(index))
	}
	sort.Ints(indices)
	for _, index := range indices {
		appendItem(w.outputItemsByIndex[int64(index)])
	}
	for _, item := range w.outputItemsUnindexed {
		appendItem(item)
	}
	if len(items) == 0 {
		return []byte("[]")
	}
	encoded, err := json.Marshal(items)
	if err != nil {
		return []byte("[]")
	}
	return encoded
}

func (w *responsesWebsocketBridgeWriter) reconcileCompletedOutput(output gjson.Result) []byte {
	collected := make(map[string]json.RawMessage)
	record := func(raw []byte) {
		item := gjson.ParseBytes(raw)
		if !isCompleteResponsesWebsocketToolCall(item) {
			return
		}
		collected[strings.TrimSpace(item.Get("call_id").String())] = bytes.Clone(raw)
	}
	for _, raw := range w.outputItemsByIndex {
		record(raw)
	}
	for _, raw := range w.outputItemsUnindexed {
		record(raw)
	}
	if len(collected) == 0 {
		return bytes.Clone([]byte(output.Raw))
	}

	items := output.Array()
	reconciled := make([]json.RawMessage, 0, len(items))
	changed := false
	for _, item := range items {
		raw := json.RawMessage(item.Raw)
		if isResponsesWebsocketToolCallType(item.Get("type").String()) {
			callID := strings.TrimSpace(item.Get("call_id").String())
			if complete, ok := collected[callID]; ok && !bytes.Equal(raw, complete) {
				raw = complete
				changed = true
			}
		}
		reconciled = append(reconciled, raw)
	}
	if !changed {
		return bytes.Clone([]byte(output.Raw))
	}
	encoded, err := json.Marshal(reconciled)
	if err != nil {
		return bytes.Clone([]byte(output.Raw))
	}
	return encoded
}

/**
 * @brief 提取完整工具调用的 ID，以便在后续回合配对工具结果。
 * @param output 响应的 output JSON 数组。
 * @return 按原顺序去重的独立 ID；没有完整工具调用时返回 nil。
 */
func responsesWebsocketPendingToolCallIDs(output []byte) []string {
	result := parseJSONBytesNoCopy(output)
	if !result.IsArray() {
		return nil
	}
	seen := make(map[string]struct{})
	var callIDs []string
	for _, item := range result.Array() {
		itemType := strings.TrimSpace(item.Get("type").String())
		if !isResponsesWebsocketToolCallType(itemType) || !isCompleteResponsesWebsocketToolCall(item) {
			continue
		}
		callID := strings.TrimSpace(item.Get("call_id").String())
		if _, ok := seen[callID]; ok {
			continue
		}
		seen[callID] = struct{}{}
		callIDs = append(callIDs, strings.Clone(callID))
	}
	return callIDs
}

func isResponsesWebsocketToolCallType(itemType string) bool {
	itemType = strings.TrimSpace(itemType)
	return itemType == "function_call" || itemType == "custom_tool_call"
}

// isResponsesWebsocketToolCallOutputType is the output-side counterpart of
// isResponsesWebsocketToolCallType.
func isResponsesWebsocketToolCallOutputType(itemType string) bool {
	itemType = strings.TrimSpace(itemType)
	return itemType == "function_call_output" || itemType == "custom_tool_call_output"
}

func isCompleteResponsesWebsocketToolCall(item gjson.Result) bool {
	if !item.Exists() || !item.IsObject() {
		return false
	}
	callID := item.Get("call_id")
	name := item.Get("name")
	if callID.Type != gjson.String || strings.TrimSpace(callID.String()) == "" ||
		name.Type != gjson.String || strings.TrimSpace(name.String()) == "" {
		return false
	}
	switch strings.TrimSpace(item.Get("type").String()) {
	case "function_call":
		return item.Get("arguments").Type == gjson.String
	case "custom_tool_call":
		return item.Get("input").Type == gjson.String
	default:
		return false
	}
}

func nextSSEEvent(buffer *bytes.Buffer) ([]byte, bool) {
	if buffer == nil || buffer.Len() == 0 {
		return nil, false
	}
	data := buffer.Bytes()
	end := bytes.Index(data, []byte("\n\n"))
	delimiterLen := 2
	if crlfEnd := bytes.Index(data, []byte("\r\n\r\n")); crlfEnd >= 0 && (end < 0 || crlfEnd < end) {
		end = crlfEnd
		delimiterLen = 4
	}
	if end < 0 {
		return nil, false
	}
	raw := append([]byte(nil), data[:end+delimiterLen]...)
	buffer.Next(end + delimiterLen)
	return raw, true
}

func sseEventData(rawEvent []byte) []byte {
	lines := bytes.Split(rawEvent, []byte("\n"))
	var dataLines [][]byte
	for _, line := range lines {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimPrefix(line, []byte("data:"))
		data = bytes.TrimPrefix(data, []byte(" "))
		dataLines = append(dataLines, data)
	}
	return bytes.Join(dataLines, []byte("\n"))
}

/**
 * @brief 发送状态为 400 的请求错误。
 * @param conn 下游 WebSocket 连接。
 * @param code 客户端错误码。
 * @param message 错误说明。
 * @return 下游写入失败时返回错误。
 */
func writeResponsesWebsocketError(conn *responsesWebsocketDownstream, code string, message string) error {
	return writeResponsesWebsocketErrorPayload(conn, http.StatusBadRequest, openAIProxyErrorBody{
		Type: "invalid_request_error", Code: code, Message: message,
	})
}

/**
 * @brief 发送状态为 429 的执行会话限额错误。
 * @param conn 下游 WebSocket 连接。
 * @param limitErr 限额错误；responsesExecutionLimitError 额外带出对应设置与当前值。
 * @return 下游写入失败时返回错误。
 */
func writeResponsesWebsocketRateLimit(conn *responsesWebsocketDownstream, limitErr error) error {
	body := openAIProxyErrorBody{
		Type: "rate_limit_error", Code: "rate_limit", Message: limitErr.Error(),
	}
	if executionLimitErr, ok := errors.AsType[*responsesExecutionLimitError](limitErr); ok {
		body.Setting = executionLimitErr.setting
		body.SettingValue = executionLimitErr.limit
		body.Current = executionLimitErr.current
		body.Unit = executionLimitErr.unit
	}
	return writeResponsesWebsocketErrorPayload(conn, http.StatusTooManyRequests, body)
}

/**
 * @brief 发送 error 事件。
 * @param conn 下游 WebSocket 连接。
 * @param status 客户端可见的状态码。
 * @param errorBody 错误内容。
 * @return 编码或下游写入失败时返回错误。
 */
func writeResponsesWebsocketErrorPayload(
	conn *responsesWebsocketDownstream,
	status int,
	errorBody openAIProxyErrorBody,
) error {
	payload, err := json.Marshal(gin.H{
		"type":   "error",
		"status": status,
		"error":  errorBody,
	})
	if err != nil {
		return err
	}
	return writeResponsesWebsocketPayload(conn, append(payload, '\n')) // 保持 WriteJSON 末尾换行的线上字节
}

/**
 * @brief 发送上一响应不在当前执行会话中的错误，提示客户端完整重发。
 * @param conn 下游 WebSocket 连接。
 * @param sessionTTL 空闲会话的保留时长。
 * @return 下游写入失败时返回错误。
 */
func writeResponsesWebsocketPreviousResponseNotFound(conn *responsesWebsocketDownstream, sessionTTL time.Duration) error {
	minutes := int64(sessionTTL / time.Minute)
	minuteLabel := "minutes"
	if minutes == 1 {
		minuteLabel = "minute"
	}
	return writeResponsesWebsocketErrorPayload(conn, http.StatusBadRequest, openAIProxyErrorBody{
		Type:  "invalid_request_error",
		Code:  "previous_response_not_found",
		Param: "previous_response_id",
		Message: fmt.Sprintf(
			"previous_response_id is not available in this execution session. Resend the full conversation input without previous_response_id. Idle sessions are retained for %d %s by %s.",
			minutes,
			minuteLabel,
			responsesWebsocketSessionTTLSetting,
		),
		Setting:      responsesWebsocketSessionTTLSetting,
		SettingValue: minutes,
		Unit:         "minutes",
	})
}

func closeResponsesWebsocketForClientRetry(conn *websocket.Conn) error {
	if conn == nil {
		return errors.New("websocket connection is nil")
	}
	return conn.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(
			websocket.CloseInternalServerErr,
			"upstream unavailable; reconnect to retry",
		),
		time.Now().Add(responsesWebsocketWriteTimeout),
	)
}

/**
 * @brief 发送一条文本消息并计入最近回合；下游数据消息都从这里写出。
 * @param conn 下游 WebSocket 连接。
 * @param payload 消息载荷。
 * @return 连接为空或写入失败时返回错误。
 */
func writeResponsesWebsocketPayload(conn *responsesWebsocketDownstream, payload []byte) error {
	if conn == nil {
		return errors.New("websocket connection is nil")
	}
	if err := conn.SetWriteDeadline(time.Now().Add(responsesWebsocketWriteTimeout)); err != nil {
		return err
	}
	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		return err
	}
	if conn.turn != nil {
		conn.turn.AddClientOut(len(payload))
	}
	return nil
}
