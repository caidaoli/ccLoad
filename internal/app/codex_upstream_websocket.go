package app

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"ccLoad/internal/config"
	"ccLoad/internal/model"
	"ccLoad/internal/traffic"
	"ccLoad/internal/util"

	"github.com/bytedance/sonic"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	codexResponsesWebsocketBeta = "responses_websockets=2026-02-06"
	codexResponsesLiteHeader    = "X-OpenAI-Internal-Codex-Responses-Lite"
	codexResponsesLiteMetadata  = "client_metadata.ws_request_header_x_openai_internal_codex_responses_lite"

	codexWebsocketPingInterval        = 45 * time.Second
	codexWebsocketReadTimeout         = 5 * time.Minute
	codexWebsocketControlWriteTimeout = 10 * time.Second
	codexWebsocketReadQueueFrameLimit = 128
)

const (
	codexInputItemIDLimit                 = 64
	codexMessageItemIDPrefix              = "msg"
	codexReasoningItemIDPrefix            = "rs"
	codexFunctionCallItemIDPrefix         = "fc"
	codexCustomToolCallItemIDPrefix       = "ctc"
	codexCustomToolCallOutputItemIDPrefix = "ctco"
)

/**
 * @brief WebSocket 握手可从入站请求补齐的头。
 * @details Originator 沿用 HTTP 候选的最终值，直连官方 API Key 时该头已移除。
 */
var codexWebsocketForwardHeaders = []string{
	"X-Codex-Turn-State",
	"X-Codex-Turn-Metadata",
	"X-Client-Request-Id",
	"X-ResponsesAPI-Include-Timing-Metrics",
	"X-Codex-Parent-Thread-Id",
	"X-OpenAI-Subagent",
	"X-OpenAI-Memgen-Request",
	"Version",
	"User-Agent",
	"OpenAI-Beta",
	"Session-Id",
}

type codexWebsocketTimeouts struct {
	idle time.Duration
	ping time.Duration
}

const (
	codexWebsocketFailureWindow      = 10 * time.Minute
	codexWebsocketFailureThreshold   = 2
	codexWebsocketTargetCooldownBase = 2 * time.Minute
	codexWebsocketTargetCooldownMax  = 30 * time.Minute
)

type codexWebsocketTarget struct {
	channelID     int64
	keyHash       [sha256.Size]byte
	headerHash    [sha256.Size]byte
	transportHash [sha256.Size]byte
	url           string
	baseURL       string
}

// codexWebsocketFailureTarget intentionally excludes request headers. Session-Id,
// Conversation-Id and similar headers define socket reuse, not upstream health.
type codexWebsocketFailureTarget struct {
	channelID     int64
	keyHash       [sha256.Size]byte
	transportHash [sha256.Size]byte
	baseURL       string
}

func (t codexWebsocketTarget) failureTarget() codexWebsocketFailureTarget {
	return codexWebsocketFailureTarget{
		channelID:     t.channelID,
		keyHash:       t.keyHash,
		transportHash: t.transportHash,
		baseURL:       t.baseURL,
	}
}

type codexWebsocketFailureState struct {
	count            int
	lastFailure      time.Time
	cooldownUntil    time.Time
	cooldownDuration time.Duration
}

// codexWebsocketFailureTracker is shared by all execution sessions in one server.
// It is deliberately in-memory: a process restart also creates fresh sockets.
type codexWebsocketFailureTracker struct {
	mu     sync.Mutex
	states map[codexWebsocketFailureTarget]codexWebsocketFailureState
}

func newCodexWebsocketFailureTracker() *codexWebsocketFailureTracker {
	return &codexWebsocketFailureTracker{
		states: make(map[codexWebsocketFailureTarget]codexWebsocketFailureState),
	}
}

func (t *codexWebsocketFailureTracker) recordFailure(target codexWebsocketFailureTarget, now time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	state := t.states[target]
	if state.count == 0 || state.cooldownDuration == 0 && now.After(state.lastFailure.Add(codexWebsocketFailureWindow)) {
		state = codexWebsocketFailureState{count: 1, lastFailure: now}
		t.states[target] = state
		t.mu.Unlock()
		return
	}

	state.count++
	state.lastFailure = now
	if state.count >= codexWebsocketFailureThreshold {
		duration := codexWebsocketTargetCooldownBase
		if state.cooldownDuration > 0 {
			duration = min(state.cooldownDuration*2, codexWebsocketTargetCooldownMax)
		}
		state.cooldownDuration = duration
		state.cooldownUntil = now.Add(duration)
	}
	t.states[target] = state
	t.mu.Unlock()

	if !state.cooldownUntil.IsZero() {
		log.Printf(
			"[COOLDOWN] Codex WebSocket目标冷却: 渠道=%d 连续异常关闭=%d 时长=%v",
			target.channelID,
			state.count,
			state.cooldownDuration,
		)
	}
}

func (t *codexWebsocketFailureTracker) recordSuccess(target codexWebsocketFailureTarget) {
	if t == nil {
		return
	}
	t.mu.Lock()
	delete(t.states, target)
	t.mu.Unlock()
}

func (t *codexWebsocketFailureTracker) cooldown(
	target codexWebsocketFailureTarget,
	now time.Time,
) (time.Time, bool) {
	if t == nil {
		return time.Time{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	state, ok := t.states[target]
	if !ok || !now.Before(state.cooldownUntil) {
		return time.Time{}, false
	}
	return state.cooldownUntil, true
}

type codexWebsocketDebugSnapshot struct {
	RequestHeaders      http.Header
	ResponseStatus      int
	ResponseHeaders     http.Header
	Reconnects          uint64
	LastReconnectReason string
	LastCloseReason     string
}

/**
 * @brief 持有一个执行会话的原生 Codex 上游连接。
 * @details 续接 ID 及其 reasoning 更新只在原物理连接有效；可回放的对话由 responsesWebsocketSession 保存。
 */
type codexUpstreamWebsocketSession struct {
	turnMu                sync.Mutex
	writeMu               sync.Mutex
	mu                    sync.Mutex
	conn                  *websocket.Conn
	connDone              chan struct{}
	target                codexWebsocketTarget
	affinity              codexWebsocketTarget
	hasAffinity           bool
	reads                 []codexWebsocketRead
	readBytes             int64
	readNotify            chan struct{}
	readSpaceNotify       chan struct{}
	maxBodyBytes          int64
	maxAge                time.Duration
	maxAgeTimer           *time.Timer
	maxAgeExpired         bool
	turnTerminal          bool
	activeResponseID      string
	effortResponseID      string ///< 最近终态响应的续接 ID，由 mu 保护。
	effortUpdate          string ///< 最近终态响应的显式或继承更新，由 mu 保护。
	streamingConn         *websocket.Conn
	pendingHeartbeatConn  *websocket.Conn
	pendingHeartbeatCause error

	handshakeRequestHeaders  http.Header
	handshakeResponseStatus  int
	handshakeResponseHeaders http.Header
	connectedAt              time.Time
	handshakes               uint64
	reuses                   uint64
	heartbeatFailures        uint64
	reconnects               uint64
	lastReconnectReason      string
	lastCloseReason          string
	failureTracker           *codexWebsocketFailureTracker
}

func newCodexUpstreamWebsocketSession(
	maxBodyBytes int64,
	maxAge time.Duration,
	failureTracker *codexWebsocketFailureTracker,
) *codexUpstreamWebsocketSession {
	return &codexUpstreamWebsocketSession{
		readNotify:      make(chan struct{}, 1),
		readSpaceNotify: make(chan struct{}, 1),
		maxBodyBytes:    maxBodyBytes,
		maxAge:          maxAge,
		failureTracker:  failureTracker,
	}
}

/**
 * @brief 上游 WebSocket 读取结果及读取端识别的事件类型。
 */
type codexWebsocketRead struct {
	conn        *websocket.Conn ///< 产生该结果的连接。
	messageType int             ///< WebSocket 帧类型。
	payload     []byte          ///< 原始帧正文。
	err         error           ///< 读取失败时的错误。
	eventType   string          ///< 去除首尾空白的 JSON type。
	terminal    string          ///< 标准 Responses 终态或 error，非终态为空。
}

type codexWebsocketHTTPFallbackError struct {
	cause error
}

func (e *codexWebsocketHTTPFallbackError) Error() string {
	if e == nil || e.cause == nil {
		return "Codex websocket reconnect requires HTTP fallback"
	}
	return "Codex websocket reconnect requires HTTP fallback: " + e.cause.Error()
}

func (e *codexWebsocketHTTPFallbackError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (s *codexUpstreamWebsocketSession) Close() {
	s.mu.Lock()
	s.closeLocked()
	s.clearAffinityLocked()
	s.mu.Unlock()
}

// CloseTransport drops only the physical socket. The durable execution session
// retains its last successful target so a later turn can prefer the same route.
func (s *codexUpstreamWebsocketSession) CloseTransport() {
	s.mu.Lock()
	s.closeLocked()
	s.mu.Unlock()
}

func (s *codexUpstreamWebsocketSession) clearAffinityLocked() {
	s.affinity = codexWebsocketTarget{}
	s.hasAffinity = false
}

/**
 * @brief 释放物理连接及其续接元数据。
 * @note 调用方持有 mu。
 */
func (s *codexUpstreamWebsocketSession) closeLocked() {
	if s.maxAgeTimer != nil {
		s.maxAgeTimer.Stop()
		s.maxAgeTimer = nil
	}
	s.maxAgeExpired = false
	if s.connDone != nil {
		close(s.connDone)
		s.connDone = nil
	}
	if s.conn != nil {
		_ = s.conn.Close()
	}
	s.conn = nil
	s.target = codexWebsocketTarget{}
	s.connectedAt = time.Time{}
	s.pendingHeartbeatConn = nil
	s.pendingHeartbeatCause = nil
	s.effortResponseID = ""
	s.effortUpdate = ""
	s.reads = nil
	s.readBytes = 0
	s.signalReadLocked()
}

func (s *codexUpstreamWebsocketSession) signalReadLocked() {
	select {
	case s.readNotify <- struct{}{}:
	default:
	}
}

func (s *codexUpstreamWebsocketSession) signalReadSpaceLocked() {
	select {
	case s.readSpaceNotify <- struct{}{}:
	default:
	}
}

func (s *codexUpstreamWebsocketSession) enqueueRead(event codexWebsocketRead) bool {
	eventBytes := int64(len(event.payload))
	for {
		s.mu.Lock()
		if s.conn != event.conn {
			s.mu.Unlock()
			return false
		}
		if event.messageType == websocket.TextMessage {
			if id := strings.TrimSpace(gjson.GetBytes(event.payload, "response.id").String()); id != "" {
				s.activeResponseID = id
			}
		}
		if event.terminal != "" && !s.turnTerminal {
			s.turnTerminal = true
			if isSuccessfulResponsesTerminal(event.terminal) {
				s.failureTracker.recordSuccess(s.target.failureTarget())
			}
		}
		maxQueueBytes := s.maxBodyBytes
		// Read failures must remain observable even when the data queue is full.
		if event.err != nil ||
			(len(s.reads) < codexWebsocketReadQueueFrameLimit && eventBytes <= maxQueueBytes-s.readBytes) {
			s.reads = append(s.reads, event)
			s.readBytes += eventBytes
			s.signalReadLocked()
			s.mu.Unlock()
			return true
		}
		done := s.connDone
		s.mu.Unlock()
		if done == nil {
			return false
		}
		select {
		case <-done:
			return false
		case <-s.readSpaceNotify:
		}
	}
}

func (s *codexUpstreamWebsocketSession) nextRead(ctx context.Context, conn *websocket.Conn) (codexWebsocketRead, error) {
	for {
		s.mu.Lock()
		if len(s.reads) > 0 && s.reads[0].conn == conn {
			event := s.reads[0]
			s.reads[0] = codexWebsocketRead{}
			s.reads = s.reads[1:]
			s.readBytes -= int64(len(event.payload))
			if s.readBytes < 0 {
				s.readBytes = 0
			}
			s.signalReadSpaceLocked()
			if len(s.reads) > 0 {
				s.signalReadLocked()
			}
			s.mu.Unlock()
			return event, nil
		}
		if s.conn != conn {
			s.mu.Unlock()
			return codexWebsocketRead{}, net.ErrClosed
		}
		s.mu.Unlock()

		select {
		case <-ctx.Done():
			return codexWebsocketRead{}, ctx.Err()
		case <-s.readNotify:
		}
	}
}

type codexWebsocketRuntimeStats struct {
	connected         bool
	connectedAt       time.Time
	handshakes        uint64
	reuses            uint64
	reconnects        uint64
	heartbeatFailures uint64
	queuedReadBytes   int64
}

func (s *codexUpstreamWebsocketSession) runtimeStats() codexWebsocketRuntimeStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return codexWebsocketRuntimeStats{
		connected:         s.conn != nil,
		connectedAt:       s.connectedAt,
		handshakes:        s.handshakes,
		reuses:            s.reuses,
		reconnects:        s.reconnects,
		heartbeatFailures: s.heartbeatFailures,
		queuedReadBytes:   s.readBytes,
	}
}

func (s *codexUpstreamWebsocketSession) recordReconnect(reason string) {
	s.mu.Lock()
	s.reconnects++
	s.lastReconnectReason = strings.TrimSpace(reason)
	s.mu.Unlock()
}

func (s *codexUpstreamWebsocketSession) debugSnapshot() codexWebsocketDebugSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return codexWebsocketDebugSnapshot{
		RequestHeaders:      s.handshakeRequestHeaders.Clone(),
		ResponseStatus:      s.handshakeResponseStatus,
		ResponseHeaders:     s.handshakeResponseHeaders.Clone(),
		Reconnects:          s.reconnects,
		LastReconnectReason: s.lastReconnectReason,
		LastCloseReason:     s.lastCloseReason,
	}
}

func (s *codexUpstreamWebsocketSession) connectionReusable(target codexWebsocketTarget) (*websocket.Conn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil || s.target != target {
		return nil, false
	}
	if s.maxAgeExpired || s.maxAge > 0 && time.Since(s.connectedAt) >= s.maxAge {
		s.closeLocked()
		return nil, false
	}
	if len(s.reads) > 0 {
		// Any data between turns is either a recorded disconnect or an unsolicited
		// response frame. Neither is safe to associate with the next request.
		s.closeLocked()
		return nil, false
	}
	s.reuses++
	return s.conn, true
}

func (s *codexUpstreamWebsocketSession) expireConnection(conn *websocket.Conn) {
	s.mu.Lock()
	if s.conn != conn {
		s.mu.Unlock()
		return
	}
	s.maxAgeExpired = true
	s.mu.Unlock()

	// An idle socket can close immediately. An active turn owns turnMu and will
	// retire the socket in finishTurn after its terminal event has drained.
	if !s.turnMu.TryLock() {
		return
	}
	s.mu.Lock()
	if s.conn == conn && s.maxAgeExpired {
		s.closeLocked()
	}
	s.mu.Unlock()
	s.turnMu.Unlock()
}

func (s *codexUpstreamWebsocketSession) finishTurn() {
	s.mu.Lock()
	s.streamingConn = nil
	if s.maxAgeExpired {
		s.closeLocked()
	}
	s.mu.Unlock()
	s.turnMu.Unlock()
}

/**
 * @brief 启动上游 WebSocket 的帧读取和心跳。
 * @param conn 已连接的上游 WebSocket。
 * @param done 连接退役时关闭的信号。
 * @param timeouts 上游空闲和心跳的时间限制。
 * @note 启动两个协程；读取错误会使当前连接失效并通知正在等待的回合。
 */
func (s *codexUpstreamWebsocketSession) startReader(
	conn *websocket.Conn,
	done <-chan struct{},
	timeouts codexWebsocketTimeouts,
) {
	refreshReadDeadline := func() error {
		return conn.SetReadDeadline(time.Now().Add(timeouts.idle))
	}
	conn.SetPingHandler(func(appData string) error {
		if err := refreshReadDeadline(); err != nil {
			return err
		}
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		return conn.WriteControl(
			websocket.PongMessage,
			[]byte(appData),
			time.Now().Add(codexWebsocketControlWriteTimeout),
		)
	})
	conn.SetPongHandler(func(string) error { return refreshReadDeadline() })
	go func() {
		for {
			if err := refreshReadDeadline(); err != nil {
				s.detachReadFailure(conn, err, false)
				return
			}
			messageType, payload, err := conn.ReadMessage()
			if err != nil {
				s.detachReadFailure(conn, err, isCodexWebsocketHeartbeatFailure(err))
				return
			}
			var eventType, terminal string
			if messageType == websocket.TextMessage {
				eventType = gjson.GetBytes(payload, "type").Str
			}
			// An interrupt can race the response's terminal event. Its rejection
			// acknowledges the control request, not a failed generation. Drop it
			// before the turn queue, including when the next turn already started.
			if eventType == "response.interrupt.failed" &&
				gjson.GetBytes(payload, "error.code").String() == "response_not_in_progress" {
				continue
			}
			// A nested gateway reports its broken upstream socket as a structured
			// retry event. Restore the transport provenance before retry/cooldown.
			if interruptedErr := codexWebsocketInterruptedEventError(messageType, payload); interruptedErr != nil {
				s.detachReadFailure(conn, interruptedErr, false)
				return
			}
			if messageType == websocket.TextMessage {
				event := parseJSONBytesNoCopy(payload)
				eventType = strings.TrimSpace(eventType)
				terminal = responsesTerminalType(eventType, event)
				if codexResponseEventType(payload, true) == "error" {
					terminal = "error"
				}
			}
			if !s.enqueueRead(codexWebsocketRead{
				conn:        conn,
				messageType: messageType,
				payload:     payload,
				eventType:   eventType,
				terminal:    terminal,
			}) {
				return
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(timeouts.ping)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				s.writeMu.Lock()
				err := conn.WriteControl(
					websocket.PingMessage,
					nil,
					time.Now().Add(codexWebsocketControlWriteTimeout),
				)
				s.writeMu.Unlock()
				if err != nil {
					s.signalHeartbeatFailure(conn, fmt.Errorf("ping upstream websocket: %w", err))
					return
				}
			}
		}
	}()
}

func isCodexWebsocketHeartbeatFailure(cause error) bool {
	var netErr net.Error
	return errors.As(cause, &netErr) && netErr.Timeout()
}

func (s *codexUpstreamWebsocketSession) signalHeartbeatFailure(conn *websocket.Conn, cause error) {
	s.mu.Lock()
	active := s.conn == conn
	if active {
		s.pendingHeartbeatConn = conn
		s.pendingHeartbeatCause = cause
	}
	s.mu.Unlock()
	if active {
		// Reader is the sole detach authority. Closing only wakes it while
		// preserving the order between an already-read terminal frame and EOF.
		_ = conn.Close()
	}
}

func (s *codexUpstreamWebsocketSession) detachReadFailure(
	conn *websocket.Conn,
	cause error,
	heartbeatFailure bool,
) {
	s.mu.Lock()
	if s.conn == conn {
		if s.pendingHeartbeatConn == conn {
			heartbeatFailure = true
			if s.pendingHeartbeatCause != nil {
				cause = s.pendingHeartbeatCause
			}
			s.pendingHeartbeatConn = nil
			s.pendingHeartbeatCause = nil
		}
		target := s.target
		readErr := cause
		if !s.turnTerminal && isCodexWebsocketTransportFailure(cause, heartbeatFailure) {
			failureTarget := target.failureTarget()
			s.failureTracker.recordFailure(failureTarget, time.Now())
			readErr = &codexWebsocketTransportError{cause: cause}
		}
		// Reader is the only detach authority, so one physical connection is counted once.
		s.reads = append(s.reads, codexWebsocketRead{conn: conn, err: readErr})
		if s.maxAgeTimer != nil {
			s.maxAgeTimer.Stop()
			s.maxAgeTimer = nil
		}
		s.maxAgeExpired = false
		if s.connDone != nil {
			close(s.connDone)
			s.connDone = nil
		}
		_ = conn.Close()
		s.conn = nil
		s.target = codexWebsocketTarget{}
		s.connectedAt = time.Time{}
		if heartbeatFailure {
			s.heartbeatFailures++
		}
		if cause != nil {
			s.lastCloseReason = cause.Error()
		}
		s.signalReadLocked()
	}
	s.mu.Unlock()
}

/**
 * @brief 建立上游连接并初始化其续接状态。
 * @param ctx 控制握手取消的上下文。
 * @param dialer 上游 WebSocket 拨号器。
 * @param target 包含渠道、凭据和 URL 的上游目标。
 * @param req 提供 URL 和握手请求头的请求。
 * @param timeouts 连接的空闲与心跳限制。
 * @return 已连接的 WebSocket，握手失败时为 nil。
 * @return 握手响应，握手前失败时为 nil。
 * @return URL 无法转换或握手失败时返回错误。
 * @note 成功时启动连接的帧读取和心跳协程。
 */
func (s *codexUpstreamWebsocketSession) dial(
	ctx context.Context,
	dialer *websocket.Dialer,
	target codexWebsocketTarget,
	req *http.Request,
	timeouts codexWebsocketTimeouts,
) (*websocket.Conn, *http.Response, error) {
	wsURL, err := codexWebsocketURL(req.URL.String())
	if err != nil {
		return nil, nil, err
	}
	wireHeaders := codexWebsocketHeaders(req.Header)
	conn, resp, err := dialer.DialContext(ctx, wsURL, wireHeaders)
	if err != nil {
		return nil, resp, err
	}
	// Negotiate permessage-deflate for upstream responses, but keep outbound
	// request frames uncompressed to match Codex CLI and avoid flate-tail
	// interoperability bugs seen in some gateways.
	conn.EnableWriteCompression(false)
	conn.SetReadLimit(s.maxBodyBytes)
	done := make(chan struct{})
	s.mu.Lock()
	if s.conn != nil {
		s.closeLocked()
	}
	s.conn = conn
	s.connDone = done
	s.target = target
	s.affinity = target
	s.hasAffinity = true
	s.connectedAt = time.Now()
	s.maxAgeExpired = false
	s.turnTerminal = false
	s.activeResponseID = ""
	s.effortResponseID = ""
	s.effortUpdate = ""
	s.pendingHeartbeatConn = nil
	s.pendingHeartbeatCause = nil
	if s.maxAge > 0 {
		s.maxAgeTimer = time.AfterFunc(s.maxAge, func() { s.expireConnection(conn) })
	}
	s.handshakes++
	s.reads = nil
	s.readBytes = 0
	s.handshakeRequestHeaders = wireHeaders.Clone()
	if resp != nil {
		s.handshakeResponseStatus = resp.StatusCode
		s.handshakeResponseHeaders = resp.Header.Clone()
	} else {
		s.handshakeResponseStatus = http.StatusSwitchingProtocols
		s.handshakeResponseHeaders = nil
	}
	s.mu.Unlock()
	s.startReader(conn, done, timeouts)
	return conn, resp, nil
}

/**
 * @brief 记录本轮的发送等级，再向选中的连接写入 response.create。
 * @param ctx 业务请求上下文，用于按当前连接实际生效的等级提交自动判档。
 * @param conn 实际写入的 WebSocket 连接。
 * @param body 已准备的上游正文。
 * @param usage 本轮日志及继承状态。
 * @return 发送失败时返回连接错误。
 * @note 调用方持有回合锁；写入与心跳、中断共用 writeMu。
 */
func (s *codexUpstreamWebsocketSession) writeRequest(ctx context.Context, conn *websocket.Conn, body []byte, usage *codexWebsocketUsageEffort) error {
	if usage.pinned {
		body = s.overrideInheritedEffort(conn, body)
	}
	sent := s.resolveSentEffort(conn, body)
	usage.sent.Store(&sent)
	if r, _ := ctx.Value(reasoningRequestContextKey{}).(*proxyRequestContext); r != nil && ctx.Err() == nil {
		reason := "channel_rules_override"
		if sent.update != "" {
			reason = "configuration_update"
		}
		r.commitSentReasoning(cmp.Or(sent.update, sent.baseline), reason)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if metered, ok := conn.NetConn().(*traffic.WebsocketConn); ok {
		metered.SetAttempt(traffic.AttemptFrom(ctx))
	}
	_ = conn.SetWriteDeadline(time.Now().Add(config.HTTPDialTimeout))
	err := conn.WriteMessage(websocket.TextMessage, body)
	_ = conn.SetWriteDeadline(time.Time{})
	return err
}

func (s *codexUpstreamWebsocketSession) setStreamingConn(conn *websocket.Conn) {
	s.mu.Lock()
	s.streamingConn = conn
	s.mu.Unlock()
}

// forwardInterrupt writes only to the active response's original socket.
// Terminal or disconnected turns retain their existing completion/replay path.
func (s *codexUpstreamWebsocketSession) forwardInterrupt(payload []byte) bool {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	conn := s.streamingConn
	live := conn != nil && s.conn == conn && !s.turnTerminal &&
		s.activeResponseID != "" && s.activeResponseID == responsesWebsocketInterruptResponseID(payload)
	s.mu.Unlock()
	if !live {
		return false
	}
	// The live snapshot accepts this interrupt for the captured socket. A terminal
	// frame or disconnect may follow it while the write is blocked; neither should
	// wait for network I/O, and a replacement socket must never receive this frame.
	_ = conn.SetWriteDeadline(time.Now().Add(config.HTTPDialTimeout))
	err := conn.WriteMessage(websocket.TextMessage, payload)
	_ = conn.SetWriteDeadline(time.Time{})
	if err != nil {
		s.invalidate(conn)
	}
	return err == nil
}

func isCodexWebsocketSemanticEvent(eventType string) bool {
	// eventType != "" 不能省：isResponsesMetadataEvent("") == false，
	// 省掉后未解析出 type 的 WS 帧会被当成语义输出。
	// keepalive 与 ping 同为保活帧，必须在首个语义输出前保持可重连，
	// 与 SSE 路径的 isHeartbeatEvent 判定对齐。
	// 空骨架条目不像 SSE 解析器那样延后（isResponsesPreOutputEvent）：已写入管道的帧
	// 不会随重连撤回，重放会让下游看到两份条目宣告。
	return eventType != "" && !isResponsesMetadataEvent(eventType) && !isHeartbeatEventType(eventType)
}

func (s *codexUpstreamWebsocketSession) invalidate(conn *websocket.Conn) {
	s.mu.Lock()
	if s.conn == conn {
		s.closeLocked()
	}
	s.mu.Unlock()
}

func codexWebsocketTargetForRequest(
	cfg *model.Config,
	req *http.Request,
	skipTLSVerify bool,
	baseURL string,
) codexWebsocketTarget {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		baseURL = req.URL.String()
	}
	return codexWebsocketTarget{
		channelID:     cfg.ID,
		keyHash:       sha256.Sum256([]byte(req.Header.Get("Authorization"))),
		headerHash:    codexWebsocketHeaderHash(codexWebsocketHeaders(req.Header)),
		transportHash: codexWebsocketTransportHash(cfg, skipTLSVerify),
		url:           req.URL.String(),
		baseURL:       baseURL,
	}
}

func codexWebsocketHeaderHash(header http.Header) [sha256.Size]byte {
	normalized := make(map[string][]string, len(header))
	names := make([]string, 0, len(header))
	for name := range header {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		left := strings.ToLower(strings.TrimSpace(names[i]))
		right := strings.ToLower(strings.TrimSpace(names[j]))
		if left == right {
			return names[i] < names[j]
		}
		return left < right
	})
	for _, name := range names {
		key := strings.ToLower(strings.TrimSpace(name))
		// net/http and gorilla/websocket synthesize the default User-Agent when
		// the caller omits it. Downstream HTTP and WebSocket transports therefore
		// represent the same effective handshake differently. User-Agent does not
		// define upstream authorization or routing, so it must not split sessions.
		// The routing hint follows each turn's model/tier; native Codex keeps the
		// handshake value on a reused socket, so a change must not force a redial.
		if key == "user-agent" || key == "x-codex-routing-hint" {
			continue
		}
		normalized[key] = append(normalized[key], header[name]...)
	}
	keys := make([]string, 0, len(normalized))
	for key := range normalized {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	hash := sha256.New()
	for _, key := range keys {
		_, _ = io.WriteString(hash, key)
		for _, value := range normalized[key] {
			_, _ = io.WriteString(hash, "\x00"+value)
		}
		_, _ = io.WriteString(hash, "\xff")
	}
	var out [sha256.Size]byte
	copy(out[:], hash.Sum(nil))
	return out
}

func codexWebsocketTransportHash(cfg *model.Config, skipTLSVerify bool) [sha256.Size]byte {
	hash := sha256.New()
	if cfg != nil {
		_, _ = io.WriteString(hash, strings.TrimSpace(cfg.ProxyURL))
		for _, rule := range cfg.HeaderRules() {
			_, _ = io.WriteString(hash, "\x00"+rule.Action+"\x00"+rule.Name+"\x00"+rule.Value)
		}
	}
	if skipTLSVerify {
		_, _ = io.WriteString(hash, "\x00skip-tls-verify")
	}
	var out [sha256.Size]byte
	copy(out[:], hash.Sum(nil))
	return out
}

func codexWebsocketKeyHash(apiKey string) [sha256.Size]byte {
	return sha256.Sum256([]byte("Bearer " + apiKey))
}

func (s *codexUpstreamWebsocketSession) targetSnapshot() (codexWebsocketTarget, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		return codexWebsocketTarget{}, false
	}
	return s.target, true
}

func (s *codexUpstreamWebsocketSession) affinitySnapshot() (codexWebsocketTarget, bool) {
	if s == nil {
		return codexWebsocketTarget{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.hasAffinity {
		return codexWebsocketTarget{}, false
	}
	return s.affinity, true
}

func codexWebsocketURL(httpURL string) (string, error) {
	switch {
	case strings.HasPrefix(httpURL, "https://"):
		return "wss://" + strings.TrimPrefix(httpURL, "https://"), nil
	case strings.HasPrefix(httpURL, "http://"):
		return "ws://" + strings.TrimPrefix(httpURL, "http://"), nil
	default:
		return "", fmt.Errorf("unsupported websocket upstream URL: %q", httpURL)
	}
}

func isCodexWebsocketHandshakeFallbackError(err error) bool {
	return errors.Is(err, websocket.ErrBadHandshake) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
}

func buildCodexWebsocketRequestBody(body []byte) ([]byte, error) {
	if !sonic.Valid(body) {
		return nil, errors.New("invalid Codex websocket request JSON")
	}
	body = sanitizeCodexInputItemIDs(body)
	prepared, err := sjson.SetBytes(body, "type", responsesWebsocketRequestCreate)
	if err != nil {
		return nil, fmt.Errorf("set Codex websocket request type: %w", err)
	}
	prepared, err = sjson.SetBytes(prepared, "stream", true)
	if err != nil {
		return nil, fmt.Errorf("force Codex websocket streaming: %w", err)
	}
	return prepared, nil
}

// normalizeCodexWebsocketResponsesLite carries the responses-lite signal in
// client_metadata, its WebSocket form (the handshake drops the HTTP header), and
// disables parallel tool calls as native Codex does in lite mode.
func normalizeCodexWebsocketResponsesLite(body []byte, headers http.Header) []byte {
	if !codexResponsesLiteRequested(body, headers) {
		return body
	}
	if metadata := gjson.GetBytes(body, codexResponsesLiteMetadata); metadata.Type != gjson.String || metadata.String() != "true" {
		if updated, err := sjson.SetBytes(body, codexResponsesLiteMetadata, "true"); err == nil {
			body = updated
		}
	}
	if !gjson.GetBytes(body, "parallel_tool_calls").Bool() {
		return body
	}
	updated, err := sjson.SetBytes(body, "parallel_tool_calls", false)
	if err != nil {
		return body
	}
	return updated
}

func sanitizeCodexInputItemIDs(body []byte) []byte {
	input := parseJSONBytesNoCopy(body).Get("input")
	if !input.IsArray() {
		return body
	}
	items := input.Array()
	occupied := make(map[string]struct{}, len(items))
	for _, item := range items {
		if shouldDropCodexEncryptedReasoningItem(item) {
			continue
		}
		itemID := item.Get("id")
		if itemID.Type != gjson.String {
			continue
		}
		originalID := itemID.String()
		if normalizeCodexInputItemID(item, originalID) == originalID &&
			len([]rune(originalID)) <= codexInputItemIDLimit {
			occupied[originalID] = struct{}{}
		}
	}

	type inputItemIDMappingKey struct {
		originalID   string
		normalizedID string
	}
	mapped := make(map[inputItemIDMappingKey]string, len(items))
	rebuilt := make([]string, 0, len(items))
	changed := false
	for _, item := range items {
		if shouldDropCodexEncryptedReasoningItem(item) {
			changed = true
			continue
		}
		raw := item.Raw
		itemID := item.Get("id")
		if itemID.Type == gjson.String {
			originalID := itemID.String()
			id := normalizeCodexInputItemID(item, originalID)
			if id != originalID || len([]rune(id)) > codexInputItemIDLimit {
				mappingKey := inputItemIDMappingKey{originalID: originalID, normalizedID: id}
				shortened, ok := mapped[mappingKey]
				if !ok {
					rawNormalizedID := normalizeCodexInputItemIDPrefix(item, originalID)
					for attempt := 0; ; attempt++ {
						shortened = shortenCodexInputItemID(rawNormalizedID, attempt)
						if _, exists := occupied[shortened]; !exists {
							break
						}
					}
					mapped[mappingKey] = shortened
					occupied[shortened] = struct{}{}
				}
				id = shortened
			}
			if id != originalID {
				if updated, errSet := sjson.SetBytes([]byte(raw), "id", id); errSet == nil {
					raw = string(updated)
					changed = true
				}
			}
		}
		rebuilt = append(rebuilt, raw)
	}
	if !changed {
		return body
	}
	updated, err := sjson.SetRawBytes(body, "input", []byte("["+strings.Join(rebuilt, ",")+"]"))
	if err != nil {
		return body
	}
	return updated
}

func normalizeCodexInputItemID(item gjson.Result, id string) string {
	normalized := normalizeCodexInputItemIDPrefix(item, id)
	if len([]rune(normalized)) > codexInputItemIDLimit {
		return normalized
	}
	return sanitizeCodexInputItemIDChars(normalized)
}

func normalizeCodexInputItemIDPrefix(item gjson.Result, id string) string {
	var prefix string
	switch item.Get("type").String() {
	case "message":
		prefix = codexMessageItemIDPrefix
	case "reasoning":
		prefix = codexReasoningItemIDPrefix
	case "function_call":
		prefix = codexFunctionCallItemIDPrefix
	case "custom_tool_call":
		prefix = codexCustomToolCallItemIDPrefix
	case "custom_tool_call_output":
		prefix = codexCustomToolCallOutputItemIDPrefix
	case "tool_search_call":
		if id == "" || strings.HasPrefix(id, "tsc_") {
			return id
		}
		if strings.HasPrefix(id, "ts_") && len(id) > len("ts_") {
			return "tsc_" + strings.TrimPrefix(id, "ts_")
		}
		return "tsc_" + id
	default:
		return id
	}
	if id == "" || strings.HasPrefix(id, prefix) {
		return id
	}
	return prefix + "_" + id
}

func sanitizeCodexInputItemIDChars(id string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, id)
}

func shouldDropCodexEncryptedReasoningItem(item gjson.Result) bool {
	if item.Get("type").String() != "reasoning" {
		return false
	}
	itemID := item.Get("id")
	if itemID.Type != gjson.String || len([]rune(itemID.String())) <= codexInputItemIDLimit {
		return false
	}
	encrypted := item.Get("encrypted_content")
	return encrypted.Type == gjson.String && encrypted.String() != ""
}

func shortenCodexInputItemID(id string, attempt int) string {
	runes := []rune(id)
	if len(runes) <= codexInputItemIDLimit && attempt == 0 {
		return sanitizeCodexInputItemIDChars(id)
	}
	hashInput := id
	if attempt > 0 {
		hashInput += "\x00" + fmt.Sprint(attempt)
	}
	sum := sha256.Sum256([]byte(hashInput))
	suffix := fmt.Sprintf("_%x", sum[:8])
	prefixLength := min(len(runes), codexInputItemIDLimit-len(suffix))
	return sanitizeCodexInputItemIDChars(string(runes[:prefixLength])) + suffix
}

/**
 * @brief 从已应用渠道规则的 Codex HTTP 候选头补齐 WebSocket 握手头。
 * @param target HTTP 候选头的副本；排除字段、beta 和 Thread-Id 共用已应用规则的值。
 * @param source 客户端头；OAuth 请求的会话值已映射到目标账号。
 * @param rules 渠道头规则；仅再次执行 WebSocket 专用的窗口头规则。
 */
func prepareCodexWebsocketInputHeaders(target, source http.Header, rules []model.CustomHeaderRule) {
	if target == nil {
		return
	}
	// HTTP candidates carry the client window ID, but native WebSocket only
	// sends an explicitly configured value. Rebuild that header's rules once.
	target.Del("X-Codex-Window-Id")
	for i, rule := range rules {
		if strings.EqualFold(strings.TrimSpace(rule.Name), "X-Codex-Window-Id") {
			applyHeaderRules(target, rules[i:i+1])
		}
	}
	for _, name := range codexWebsocketForwardHeaders {
		if target.Get(name) != "" {
			continue
		}
		copyCodexRequestHeader(target, source, name, false)
	}
}

func codexWebsocketHeaders(source http.Header) http.Header {
	header := source.Clone()
	for key := range header {
		lower := strings.ToLower(key)
		if lower == "accept" || lower == "connection" || lower == "content-length" ||
			lower == "content-type" || lower == "upgrade" ||
			strings.EqualFold(key, codexResponsesLiteHeader) ||
			strings.HasPrefix(lower, "sec-websocket-") {
			header.Del(key)
		}
	}
	betaHeader := strings.TrimSpace(header.Get("OpenAI-Beta"))
	if betaHeader == "" || !strings.Contains(betaHeader, "responses_websockets=") {
		betaHeader = codexResponsesWebsocketBeta
	}
	header.Set("OpenAI-Beta", betaHeader)
	return header
}

/**
 * @brief 使用渠道代理配置构建 Codex 上游 WebSocket 拨号器。
 * @param cfg 已选定的渠道。
 * @return 对应的拨号器；代理配置无效时使用全局传输设置。
 */
func (s *Server) codexWebsocketDialer(cfg *model.Config) *websocket.Dialer {
	transport := buildHTTPTransport(s.skipTLSVerify, s.upstreamChannelCount)
	if cfg.ProxyURL != "" {
		proxied, err := buildChannelProxyTransport(cfg.ProxyURL, s.skipTLSVerify, s.upstreamChannelCount)
		if err != nil {
			log.Printf("[WARN] 渠道 %d WebSocket 代理 %q 无效，回退全局: %v", cfg.ID, channelProxyURLForLog(cfg.ProxyURL), err)
		} else {
			transport = proxied
		}
	}
	// 官方 HTTP 与 WebSocket 共用 Cloudflare Cookie；这里取同账号 HTTP 客户端的 jar。
	var jar http.CookieJar
	if cfg.UsesCodexOAuth() {
		jar = s.getClientForChannel(cfg).Jar
	}
	return &websocket.Dialer{
		NetDialContext:    codexWebsocketDialContext(transport, "http"),
		NetDialTLSContext: codexWebsocketDialContext(transport, "https"),
		HandshakeTimeout:  config.HTTPTLSHandshakeTimeout,
		EnableCompression: true,
		Jar:               jar,
	}
}

/**
 * @brief 构建返回计量连接的 WebSocket 拨号函数。
 * @details gorilla 不暴露压缩后的载荷大小，计量须位于 TLS 之上，因此代理隧道与 TLS 握手在这里完成。
 * @param transport 提供代理、底层拨号与 TLS 配置的传输。
 * @param scheme 目标协议 http 或 https，https 时完成与目标的 TLS 握手。
 * @return 拨号函数，返回的连接为 *traffic.WebsocketConn。
 */
func codexWebsocketDialContext(transport *http.Transport, scheme string) codexUTLSDialContext {
	tunnel := newCodexUTLSDialer(transport, scheme)
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := tunnel(ctx, network, addr)
		if err != nil {
			// 代理握手超时表现为连接被关闭，返回 ctx 错误才能归类为超时。
			return nil, cmp.Or(ctx.Err(), err)
		}
		if scheme == "https" {
			tlsConfig := cloneTLSConfig(transport.TLSClientConfig, nil)
			tlsConfig.ServerName, _, _ = net.SplitHostPort(addr)
			tlsConn := tls.Client(conn, tlsConfig)
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				_ = conn.Close()
				return nil, err
			}
			conn = tlsConn
		}
		return traffic.NewWebsocketConn(conn), nil
	}
}

func (s *Server) codexWebsocketTimeouts() codexWebsocketTimeouts {
	timeouts := codexWebsocketTimeouts{
		idle: codexWebsocketReadTimeout,
		ping: codexWebsocketPingInterval,
	}
	if s.responsesWebsocketIdleTimeoutOverride > 0 {
		timeouts.idle = s.responsesWebsocketIdleTimeoutOverride
	}
	if s.responsesWebsocketPingIntervalOverride > 0 {
		timeouts.ping = s.responsesWebsocketPingIntervalOverride
	}
	return timeouts
}

type codexWebsocketResponseBody struct {
	*io.PipeReader
	completed atomic.Bool
	abort     func()
}

/**
 * @brief 一次 Codex 请求实际发送的思考等级。
 */
type codexSentEffort struct {
	baseline string ///< 顶层 reasoning.effort，只在没有会话更新时生效。
	update   string ///< 正文携带或从上一响应继承的最后一次会话更新。
}

/**
 * @brief 确定用量日志记录的等级。
 * @param echo 上游响应声明的等级，可为空。
 * @return 依次取会话更新、上游响应和请求基线；都没有时为空。
 * @details 上游响应的 reasoning.effort 只回显顶层值，不反映会话更新。
 */
func (e codexSentEffort) logged(echo string) string {
	return cmp.Or(e.update, echo, e.baseline)
}

/**
 * @brief 保存一次原生 Codex 尝试的等级来源与实际发送等级。
 */
type codexWebsocketUsageEffort struct {
	pinned bool                            ///< 等级由自动判断或模型后缀指定，须覆盖上游历史中的会话更新。
	sent   atomic.Pointer[codexSentEffort] ///< 代理在消费 SSE 后读取，重连时由上游流协程更新；未发送时为 nil。
}

/**
 * @brief 读取 Codex Responses 输入中最后一次显式等级更新。
 * @param request 已解析的当前轮请求或完整会话。
 * @return 最后一个非空字符串等级，缺失时为空。
 * @note 返回值可能引用请求缓冲区，需在请求有效期内使用或复制。
 */
func lastCodexConfigurationUpdateEffort(request gjson.Result) string {
	var update string
	if input := request.Get("input"); input.IsArray() {
		input.ForEach(func(_, item gjson.Result) bool {
			if item.Get("type").Str == "configuration_update" {
				if effort := normalizeThinkingEffort(item.Get("reasoning.effort").Str); effort != "" {
					update = effort
				}
			}
			return true
		})
	}
	return update
}

/**
 * @brief 续接的上游历史含有不同等级的会话更新时，追加更新使请求基线生效。
 * @param conn 本轮选中的物理连接。
 * @param body 最终上游 WebSocket 请求正文。
 * @return 需要覆盖时为追加更新后的正文，否则为原正文。
 * @note 调用方持有回合锁；仅用于自动判断或模型后缀指定等级的请求。没有基线（如 auto 后缀）或本轮自带更新时不追加。
 * @details 上游保存的更新无法从增量正文清除；完整重放时由 clearCodexEffortUpdates 处理。
 */
func (s *codexUpstreamWebsocketSession) overrideInheritedEffort(conn *websocket.Conn, body []byte) []byte {
	request := parseJSONBytesNoCopy(body)
	baseline := request.Get("reasoning.effort")
	effort := normalizeThinkingEffort(baseline.Str)
	if effort == "" || !request.Get("input").IsArray() || lastCodexConfigurationUpdateEffort(request) != "" {
		return body
	}
	if inherited := s.inheritedEffortUpdate(conn, request); inherited == "" || inherited == effort {
		return body
	}
	return setJSONRaw(body, "input.-1", `{"type":"configuration_update","reasoning":{"effort":`+baseline.Raw+`}}`)
}

/**
 * @brief 读取本轮请求从同一连接的上一响应继承的等级更新。
 * @param conn 本轮选中的物理连接。
 * @param request 已解析的上游请求正文。
 * @return 继承的等级；未续接该连接的最近响应或历史没有更新时为空。
 */
func (s *codexUpstreamWebsocketSession) inheritedEffortUpdate(conn *websocket.Conn, request gjson.Result) string {
	parentID := strings.TrimSpace(request.Get("previous_response_id").Str)
	s.mu.Lock()
	defer s.mu.Unlock()
	if parentID == "" || s.conn != conn || parentID != s.effortResponseID {
		return ""
	}
	return s.effortUpdate
}

/**
 * @brief 从实际发送的正文解析当前回合、续接响应和请求基线的思考等级。
 * @param conn 本轮选中的物理连接。
 * @param body 最终上游 WebSocket 请求正文。
 * @return 本轮实际发送的等级，独立于正文缓冲区。
 * @note 调用方持有回合锁；连接续接信息由 mu 保护。
 */
func (s *codexUpstreamWebsocketSession) resolveSentEffort(conn *websocket.Conn, body []byte) codexSentEffort {
	request := parseJSONBytesNoCopy(body)
	update := lastCodexConfigurationUpdateEffort(request)
	if update == "" {
		update = s.inheritedEffortUpdate(conn, request)
	}
	return codexSentEffort{
		baseline: strings.Clone(normalizeThinkingEffort(request.Get("reasoning.effort").Str)),
		update:   strings.Clone(update),
	}
}

/**
 * @brief 为下一轮保存终态响应的 ID 与可继承的思考等级。
 * @param conn 本轮实际使用的物理连接。
 * @param payload 上游成功终态的原始事件。
 * @param update 本轮显式或继承的更新，空值表示仅有请求基线。
 * @note 只更新当前物理连接。
 */
func (s *codexUpstreamWebsocketSession) rememberUsageEffort(conn *websocket.Conn, payload []byte, update string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == conn {
		s.effortResponseID = strings.TrimSpace(gjson.GetBytes(payload, "response.id").Str)
		s.effortUpdate = update
	}
}

type codexWebsocketTransportError struct {
	cause error
}

var errCodexWebsocketInterruptedEvent = errors.New("upstream websocket reported interrupted stream")

func (e *codexWebsocketTransportError) Error() string {
	if e == nil || e.cause == nil {
		return "upstream websocket transport interrupted"
	}
	return e.cause.Error()
}

func (e *codexWebsocketTransportError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

type codexWebsocketTargetCooldownError struct {
	until time.Time
}

func (e *codexWebsocketTargetCooldownError) Error() string {
	if e == nil || e.until.IsZero() {
		return "upstream websocket target is cooling down"
	}
	return fmt.Sprintf("upstream websocket target is cooling down until %s", e.until.Format(time.RFC3339))
}

func isCodexWebsocketTransportFailure(err error, heartbeatFailure bool) bool {
	if err == nil {
		return false
	}
	var closeErr *websocket.CloseError
	return errors.As(err, &closeErr) && closeErr.Code == websocket.CloseAbnormalClosure ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, errCodexWebsocketInterruptedEvent) ||
		heartbeatFailure
}

func codexWebsocketInterruptedEventError(messageType int, payload []byte) error {
	if messageType != websocket.TextMessage ||
		gjson.GetBytes(payload, "error.code").String() != responsesWebsocketInterruptedCode {
		return nil
	}
	message := strings.TrimSpace(gjson.GetBytes(payload, "error.message").String())
	if message == "" {
		return errCodexWebsocketInterruptedEvent
	}
	return fmt.Errorf("%w: %s", errCodexWebsocketInterruptedEvent, message)
}

func (b *codexWebsocketResponseBody) Close() error {
	if !b.completed.Load() && b.abort != nil {
		b.abort()
	}
	return b.PipeReader.Close()
}

func writeSyntheticSSEFrame(w io.Writer, payload []byte) error {
	payload = bytes.ReplaceAll(payload, []byte("\r\n"), []byte("\n"))
	payload = bytes.TrimRight(payload, "\n")
	if len(payload) == 0 {
		_, err := w.Write([]byte("data: \n\n"))
		return err
	}
	var buf bytes.Buffer
	lines := bytes.Split(payload, []byte("\n"))
	buf.Grow(len(payload) + len(lines)*len("data: ") + 2)
	for _, line := range lines {
		buf.WriteString("data: ")
		buf.Write(line)
		buf.WriteByte('\n')
	}
	buf.WriteByte('\n')
	_, err := w.Write(buf.Bytes())
	return err
}

/**
 * @brief 在新物理连接重放完整的 Codex 请求并重算日志等级。
 * @param ctx 当前回合的请求上下文。
 * @param dialer 上游 WebSocket 拨号器。
 * @param target 重连的目标。
 * @param replayReq 重连握手请求。
 * @param replayBody 重连时发送的完整正文。
 * @param timeouts 拨号后的空闲与心跳限制。
 * @param usage 本轮日志及继承状态。
 * @return 已发送重放请求的连接，失败时为 nil。
 * @return 新连接的额度响应头，未收到时为 nil。
 * @return 拨号、正文构建或写入失败时返回错误；握手降级用 codexWebsocketHTTPFallbackError。
 * @note 调用方持有回合锁。
 */
func (s *codexUpstreamWebsocketSession) reconnectWithReplay(
	ctx context.Context,
	dialer *websocket.Dialer,
	target codexWebsocketTarget,
	replayReq *http.Request,
	replayBody []byte,
	timeouts codexWebsocketTimeouts,
	usage *codexWebsocketUsageEffort,
) (*websocket.Conn, http.Header, error) {
	prepared, err := buildCodexWebsocketRequestBody(replayBody)
	if err != nil {
		return nil, nil, err
	}
	conn, resp, err := s.dial(ctx, dialer, target, replayReq, timeouts)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if resp != nil || isCodexWebsocketHandshakeFallbackError(err) {
			return nil, nil, &codexWebsocketHTTPFallbackError{cause: err}
		}
		return nil, nil, err
	}
	if err = s.writeRequest(ctx, conn, prepared, usage); err != nil {
		s.invalidate(conn)
		return nil, nil, err
	}
	var handshakeHeaders http.Header
	if resp != nil {
		handshakeHeaders = cloneCodexQuotaHeaders(resp.Header)
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}
	return conn, handshakeHeaders, nil
}

/**
 * @brief 将原生 WebSocket 回合封装成 HTTP SSE 响应。
 * @param ctx 当前回合的请求上下文。
 * @param conn 当前使用的上游 WebSocket。
 * @param request 用于填充响应的请求。
 * @param dialer 上游重连时使用的拨号器。
 * @param target 上游重连的目标。
 * @param replayReq 用于上游重连的握手请求。
 * @param replayBody 允许重连时重放的完整请求正文。
 * @param timeouts 上游空闲和心跳的时间限制。
 * @param handshakeHeaders 本轮上游握手响应头。
 * @param turnStateNamespace 标记回合状态元数据的上游账号命名空间。
 * @param usage 本轮日志及继承状态。
 * @param onReconnectHandshake 收到重连握手响应头时调用，可为空。
 * @return 正文为 SSE 流的 HTTP 响应，调用方须关闭正文。
 * @note 启动流式写入协程，退出时释放当前回合锁。
 */
func (s *codexUpstreamWebsocketSession) streamResponse(
	ctx context.Context,
	conn *websocket.Conn,
	request *http.Request,
	dialer *websocket.Dialer,
	target codexWebsocketTarget,
	replayReq *http.Request,
	replayBody []byte,
	timeouts codexWebsocketTimeouts,
	handshakeHeaders http.Header,
	turnStateNamespace string,
	usage *codexWebsocketUsageEffort,
	onReconnectHandshake func(http.Header),
) *http.Response {
	reader, writer := io.Pipe()
	body := &codexWebsocketResponseBody{PipeReader: reader, abort: func() { s.invalidate(conn) }}
	s.setStreamingConn(conn)
	go func() {
		defer s.finishTurn()
		stopCancel := context.AfterFunc(ctx, func() {
			if !body.completed.Load() {
				s.invalidate(conn)
			}
		})
		defer stopCancel()

		semanticOutput := false
		retried := false
		missingStoredItemRetries := 0
		for {
			event, errNext := s.nextRead(ctx, conn)
			if errNext != nil || event.err != nil {
				readErr := errNext
				if readErr == nil {
					readErr = event.err
				}
				s.invalidate(conn)
				if isCodexWebsocketMessageTooBigError(readErr) {
					_ = writeSyntheticSSEFrame(writer, codexWebsocketMessageTooBigPayload())
					_ = writer.Close()
					return
				}
				if !semanticOutput && !retried && ctx.Err() == nil {
					retried = true
					s.recordReconnect("read: " + readErr.Error())
					connRetry, retryHeaders, errRetry := s.reconnectWithReplay(
						ctx, dialer, target, replayReq, replayBody, timeouts, usage,
					)
					if errRetry == nil {
						if onReconnectHandshake != nil && len(retryHeaders) > 0 {
							onReconnectHandshake(retryHeaders)
						}
						conn = connRetry
						s.setStreamingConn(conn)
						continue
					}
					_ = writer.CloseWithError(errRetry)
					return
				}
				_ = writer.CloseWithError(readErr)
				return
			}
			if event.messageType != websocket.TextMessage {
				s.invalidate(conn)
				_ = writer.CloseWithError(fmt.Errorf("unsupported Codex websocket frame type %d", event.messageType))
				return
			}
			payload := event.payload
			eventType := event.eventType
			successfulTerminal := isSuccessfulResponsesTerminal(event.terminal)
			reconnectReason := ""
			if !semanticOutput && !retried && ctx.Err() == nil {
				reconnectReason = codexWebsocketConnectionBoundErrorReason(payload)
			}
			if reconnectReason != "" {
				retried = true
				s.invalidate(conn)
				s.recordReconnect(reconnectReason)
				connRetry, retryHeaders, errRetry := s.reconnectWithReplay(
					ctx, dialer, target, replayReq, replayBody, timeouts, usage,
				)
				if errRetry == nil {
					if onReconnectHandshake != nil && len(retryHeaders) > 0 {
						onReconnectHandshake(retryHeaders)
					}
					conn = connRetry
					s.setStreamingConn(conn)
					continue
				}
				_ = writer.CloseWithError(errRetry)
				return
			}
			if !semanticOutput && ctx.Err() == nil &&
				missingStoredItemRetries < responsesMissingStoredItemRetryLimit {
				if retryReplay, ok := codexWebsocketMissingStoredInputRetryBody(replayBody, payload); ok {
					missingStoredItemRetries++
					s.invalidate(conn)
					s.recordReconnect("missing_stored_input_item")
					connRetry, retryHeaders, errRetry := s.reconnectWithReplay(
						ctx, dialer, target, replayReq, retryReplay, timeouts, usage,
					)
					if errRetry == nil {
						if onReconnectHandshake != nil && len(retryHeaders) > 0 {
							onReconnectHandshake(retryHeaders)
						}
						conn = connRetry
						s.setStreamingConn(conn)
						replayBody = retryReplay
						continue
					}
					_ = writer.CloseWithError(errRetry)
					return
				}
			}
			if successfulTerminal {
				s.rememberUsageEffort(conn, payload, usage.sent.Load().update)
				// The HTTP/SSE consumer may stop reading as soon as it sees the
				// terminal event. Mark the turn complete before the pipe write so
				// Response.Body.Close cannot invalidate a reusable socket in that race.
				body.completed.Store(true)
			}
			payload = tagCodexTurnStateMetadataEvent(payload, eventType, turnStateNamespace)
			if err := writeSyntheticSSEFrame(writer, payload); err != nil {
				s.invalidate(conn)
				_ = writer.CloseWithError(err)
				return
			}
			semanticOutput = semanticOutput || isCodexWebsocketSemanticEvent(eventType)

			switch {
			case successfulTerminal:
				_ = writer.Close()
				return
			case event.terminal == "response.failed" || event.terminal == "error":
				s.invalidate(conn)
				_ = writer.Close()
				return
			}
		}
	}()

	responseHeaders := cloneCodexQuotaHeaders(handshakeHeaders)
	responseHeaders.Set("Content-Type", "text/event-stream")
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     responseHeaders,
		Body:       body,
		Request:    request,
	}
}

func isCodexWebsocketMessageTooBigError(err error) bool {
	var closeErr *websocket.CloseError
	return errors.As(err, &closeErr) && closeErr.Code == websocket.CloseMessageTooBig
}

/**
 * @brief 识别只因当前物理连接失效、换新连接重放即可恢复的上游错误帧
 * @param payload 上游 WebSocket 文本帧
 * @return 重连原因（即错误码）；其他帧返回空串
 * @details previous_response_not_found：Response ID 只在原物理连接上有效；
 * websocket_connection_limit_reached：单条连接已达上游 60 分钟寿命上限。
 * 两者都与渠道、Key 健康无关，不应进入冷却或切换渠道。
 */
func codexWebsocketConnectionBoundErrorReason(payload []byte) string {
	if isCodexWebsocketPreviousResponseNotFound(payload) {
		return "previous_response_not_found"
	}
	if util.IsWebsocketConnectionLimitError(payload) {
		return util.WebsocketConnectionLimitCode
	}
	return ""
}

func isCodexWebsocketPreviousResponseNotFound(payload []byte) bool {
	code := strings.TrimSpace(gjson.GetBytes(payload, "error.code").String())
	if code == "" {
		code = strings.TrimSpace(gjson.GetBytes(payload, "response.error.code").String())
	}
	if code == "previous_response_not_found" {
		return true
	}
	message := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "error.message").String()))
	if message == "" {
		message = strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "response.error.message").String()))
	}
	return strings.Contains(message, "previous_response_id") && strings.Contains(message, "not found")
}

func codexWebsocketMessageTooBigPayload() []byte {
	return []byte(`{"type":"error","status":413,"error":{"message":"upstream websocket message too big","type":"invalid_request_error","code":"message_too_big"}}`)
}

/**
 * @brief 按上游目标选择增量续接或完整重放并等待握手。
 * @param ctx 当前回合的请求上下文。
 * @param cfg 渠道配置。
 * @param dialer 上游 WebSocket 拨号器。
 * @param replayReq 完整重放的请求。
 * @param replayBody 完整重放正文。
 * @param incrementalReq 现有连接可用的增量请求，可为空。
 * @param incrementalBody 增量正文。
 * @param skipTLSVerify 是否跳过上游 TLS 验证。
 * @param timeouts 连接的空闲与心跳限制。
 * @param baseURL 本轮目标地址。
 * @param usage 本轮日志及继承状态。
 * @param onReconnectHandshake 收到重连握手响应头时调用，可为空。
 * @return 封装为 SSE 的响应或握手拒绝的 HTTP 响应；无响应时为 nil。
 * @return 实际选用的请求。
 * @return 实际选用的请求正文。
 * @return 目标冷却、请求无法构建、连接或写入失败时返回错误。
 * @note 成功发送后，流式写入协程释放回合锁。
 */
func (s *codexUpstreamWebsocketSession) roundTrip(
	ctx context.Context,
	cfg *model.Config,
	dialer *websocket.Dialer,
	replayReq *http.Request,
	replayBody []byte,
	incrementalReq *http.Request,
	incrementalBody []byte,
	skipTLSVerify bool,
	timeouts codexWebsocketTimeouts,
	baseURL string,
	usage *codexWebsocketUsageEffort,
	onReconnectHandshake func(http.Header),
) (resp *http.Response, usedReq *http.Request, usedBody []byte, err error) {
	ctx = traffic.WithAttempt(ctx, traffic.RequestFrom(ctx).Attempt())
	s.turnMu.Lock()
	handedOff := false
	defer func() {
		if !handedOff {
			s.finishTurn()
		}
	}()
	target := codexWebsocketTargetForRequest(cfg, replayReq, skipTLSVerify, baseURL)
	turnStateNamespace := codexAccountIdentityNamespace(cfg)
	if until, cooling := s.failureTracker.cooldown(target.failureTarget(), time.Now()); cooling {
		return nil, replayReq, replayBody, &codexWebsocketTargetCooldownError{until: until}
	}

	conn, reuse := s.connectionReusable(target)
	s.mu.Lock()
	if !reuse {
		s.closeLocked()
	}
	s.mu.Unlock()

	usedReq, usedBody = replayReq, replayBody
	var handshakeHeaders http.Header
	if reuse && incrementalReq != nil && len(incrementalBody) > 0 {
		usedReq, usedBody = incrementalReq, incrementalBody
	}
	preparedBody, err := buildCodexWebsocketRequestBody(usedBody)
	if err != nil {
		return nil, usedReq, usedBody, err
	}

	if !reuse {
		conn, resp, err = s.dial(ctx, dialer, target, replayReq, timeouts)
		if err != nil {
			if resp != nil {
				if resp.Body == nil {
					resp.Body = io.NopCloser(strings.NewReader(""))
				}
				return resp, usedReq, usedBody, nil
			}
			return nil, usedReq, usedBody, err
		}
		if resp != nil {
			handshakeHeaders = cloneCodexQuotaHeaders(resp.Header)
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
		}
	} else {
		s.mu.Lock()
		if s.conn == conn {
			s.turnTerminal = false
			s.activeResponseID = ""
		}
		s.mu.Unlock()
	}

	err = s.writeRequest(ctx, conn, preparedBody, usage)
	if err != nil {
		s.invalidate(conn)
		s.recordReconnect("write: " + err.Error())
		preparedReplay, errPrepare := buildCodexWebsocketRequestBody(replayBody)
		if errPrepare == nil {
			connRetry, respRetry, errDial := s.dial(ctx, dialer, target, replayReq, timeouts)
			if errDial == nil {
				var retryHeaders http.Header
				if respRetry != nil {
					retryHeaders = cloneCodexQuotaHeaders(respRetry.Header)
					if respRetry.Body != nil {
						_ = respRetry.Body.Close()
					}
				}
				if errWrite := s.writeRequest(ctx, connRetry, preparedReplay, usage); errWrite == nil {
					response := s.streamResponse(
						ctx, connRetry, replayReq, dialer, target, replayReq, replayBody, timeouts, retryHeaders,
						turnStateNamespace, usage, onReconnectHandshake,
					)
					handedOff = true
					return response, replayReq, replayBody, nil
				}
				s.invalidate(connRetry)
			} else if respRetry != nil {
				if respRetry.Body == nil {
					respRetry.Body = io.NopCloser(strings.NewReader(""))
				}
				return respRetry, replayReq, replayBody, nil
			} else if isCodexWebsocketHandshakeFallbackError(errDial) {
				return nil, replayReq, replayBody, errDial
			}
		}
		return nil, usedReq, usedBody, err
	}
	response := s.streamResponse(
		ctx, conn, usedReq, dialer, target, replayReq, replayBody, timeouts, handshakeHeaders,
		turnStateNamespace, usage, onReconnectHandshake,
	)
	handedOff = true
	return response, usedReq, usedBody, nil
}

/**
 * @brief 取得渠道并发配额并发起原生 Codex WebSocket 回合。
 * @param ctx 当前回合的请求上下文。
 * @param cfg 渠道配置。
 * @param session 持有上游连接的执行会话。
 * @param replayReq 完整重放的请求。
 * @param replayBody 完整重放正文。
 * @param incrementalReq 现有连接可用的增量请求，可为空。
 * @param incrementalBody 增量正文。
 * @param baseURL 本轮目标地址。
 * @param usage 本轮日志及继承状态。
 * @return 上游响应，无响应时为 nil。
 * @return 实际选用的请求。
 * @return 实际选用的请求正文。
 * @return 配额、握手或写入异常。
 * @note 响应有正文时，调用方须关闭以归还并发配额。
 */
func (s *Server) doCodexWebsocketRequest(
	ctx context.Context,
	cfg *model.Config,
	session *codexUpstreamWebsocketSession,
	replayReq *http.Request,
	replayBody []byte,
	incrementalReq *http.Request,
	incrementalBody []byte,
	baseURL string,
	usage *codexWebsocketUsageEffort,
) (*http.Response, *http.Request, []byte, error) {
	// input item 的 status 与 HTTP 侧同样原样保留：官方后端对部分工具项必填，
	// 拒收 status 的上游由 strip_unknown_input_parameter 重试兜底。
	if replayReq != nil {
		replayBody = normalizeCodexWebsocketResponsesLite(replayBody, replayReq.Header)
	}
	if incrementalReq != nil {
		incrementalBody = normalizeCodexWebsocketResponsesLite(incrementalBody, incrementalReq.Header)
	}
	release, err := s.reserveUpstreamRequest(cfg)
	if err != nil {
		return nil, replayReq, replayBody, err
	}
	if err := privacySessionFromContext(ctx).CommitMappings(nil); err != nil {
		release()
		return nil, replayReq, replayBody, privacyRequestError(err)
	}
	resp, usedReq, usedBody, err := session.roundTrip(
		ctx,
		cfg,
		s.codexWebsocketDialer(cfg),
		replayReq,
		replayBody,
		incrementalReq,
		incrementalBody,
		s.skipTLSVerify,
		s.codexWebsocketTimeouts(),
		baseURL,
		usage,
		func(headers http.Header) {
			if len(headers) == 0 {
				return
			}
			s.persistCodexPassiveUsage(ctx, cfg, &http.Response{
				StatusCode: http.StatusOK,
				Header:     headers,
			}, gjson.GetBytes(replayBody, "model").String())
		},
	)
	if err != nil {
		release()
		return nil, usedReq, usedBody, err
	}
	if resp == nil || resp.Body == nil {
		release()
		return resp, usedReq, usedBody, nil
	}
	resp.Body = &releaseOnCloseReadCloser{ReadCloser: resp.Body, release: release}
	return resp, usedReq, usedBody, nil
}
