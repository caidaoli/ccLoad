package app

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"
)

// cancelableResponseWriter 把请求取消传递到下游阻塞写入。
// 尚未提交时保留下游连接，以便下一渠道继续使用；结束前等待取消回调退出，
// 防止旧 attempt 的回调影响后续响应。
type cancelableResponseWriter struct {
	http.ResponseWriter
	ctx       context.Context
	mu        sync.Mutex
	started   bool
	writing   atomic.Bool
	headerErr error // 最近一次 WriteHeader 被取消守卫拒绝的原因；由响应写入协程读写。
}

/**
 * @brief 在下游响应已经开始时，用请求取消打断阻塞的写入。
 * @param ctx 下游请求或回合上下文。
 * @param target 下游 HTTP 响应或 Responses WebSocket 桥接写入器。
 * @return 继承下游响应头和写入能力的取消感知写入器。
 * @return 注销并等待取消回调的清理函数；须在本次尝试结束前调用。
 * @details 本地 WebSocket 回合中断保留连接，以便下发 incomplete 并接续下一轮。
 */
func newCancelableResponseWriter(ctx context.Context, target http.ResponseWriter) (*cancelableResponseWriter, func()) {
	w := &cancelableResponseWriter{ResponseWriter: target, ctx: ctx}
	bridgeTarget := target
	if privacy, ok := target.(*privacyResponseWriter); ok {
		bridgeTarget = privacy.Unwrap()
	}
	bridge, ws := bridgeTarget.(*responsesWebsocketBridgeWriter)
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		w.mu.Lock()
		defer w.mu.Unlock()
		if !w.started {
			return
		}
		if ws {
			// A local interrupt cancels only this turn. Keep the socket for its
			// synthetic incomplete event and the next turn; the existing write
			// deadline still bounds any frame already being written.
			if bridge.interrupt.localPayload() != nil {
				return
			}
			// Gorilla 的 SetWriteDeadline 不能与 WriteMessage 并发，Close 可以。
			if w.writing.Load() {
				_ = bridge.conn.Close()
			}
			return
		}
		_ = http.NewResponseController(target).SetWriteDeadline(time.Now())
	})
	return w, func() {
		if !stop() {
			<-done
		}
	}
}

func (w *cancelableResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *cancelableResponseWriter) startWrite() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := context.Cause(w.ctx); err != nil {
		return err
	}
	w.started = true
	return nil
}

func (w *cancelableResponseWriter) WriteHeader(status int) {
	w.headerErr = w.startWrite()
	if w.headerErr == nil {
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *cancelableResponseWriter) Write(p []byte) (int, error) {
	w.writing.Store(true)
	defer w.writing.Store(false)
	if err := w.startWrite(); err != nil {
		return 0, err
	}
	return w.ResponseWriter.Write(p)
}

func (w *cancelableResponseWriter) Flush() {
	if w.startWrite() == nil {
		_ = http.NewResponseController(w.ResponseWriter).Flush()
	}
}

func (w *cancelableResponseWriter) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	// disableResponseWriteTimeout 不能覆盖取消回调已设置的截止时间。
	if err := context.Cause(w.ctx); err != nil {
		return err
	}
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(deadline)
}

// responseHeaderWriteError 在 WriteHeader 返回后读取实际写头结果。
// 不能读取当前取消状态：写头成功后发生的取消不应撤销提交。
func responseHeaderWriteError(w http.ResponseWriter) error {
	for range 8 { // 防御异常包装链导致的无限循环
		if cw, ok := w.(*cancelableResponseWriter); ok {
			return cw.headerErr
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return nil
		}
		next := unwrapper.Unwrap()
		if next == nil {
			return nil
		}
		w = next
	}
	return nil
}

const maxSSEEventBytes = 50 * 1024 * 1024

var (
	errAbortStreamBeforeWrite = errors.New("abort stream before first client write")
	errStopStreamAfterWrite   = errors.New("stop stream after current client write")
)

type stopStreamAfterWriteError struct {
	writeBytes int
}

func (e *stopStreamAfterWriteError) Error() string {
	return errStopStreamAfterWrite.Error()
}

func (e *stopStreamAfterWriteError) Unwrap() error {
	return errStopStreamAfterWrite
}

// ============================================================================
// 流式传输数据结构
// ============================================================================

// streamReadStats 流式传输统计信息
type streamReadStats struct {
	readErr            error ///< 上游响应体的读取错误，用于区分断流与写入、转换失败
	readCount          int
	totalBytes         int64
	firstByteSec       float64 // 上游首个有效事件耗时（秒），用于首字超时控制
	clientFirstByteSec float64 // 首个客户端可见事件耗时（秒），用于实时状态和日志
	lastReadSec        float64 // 从本次请求开始到上游最近一次读取数据的耗时（秒）
	lastWriteSec       float64 // 从本次请求开始到下游最近一次写入数据的耗时（秒）
	lastFlushSec       float64 // 从本次请求开始到下游最近一次Flush的耗时（秒）
	downstreamBytes    int64   // 实际写入下游的字节数（不含仅缓冲在网关内的数据）
	downstreamWrites   int     // 下游实际写入调用次数（用于区分未写出与零字节响应）
	downstreamFlushes  int     // 下游实际Flush调用次数
}

/**
 * @brief 为未完成的流生成普通日志摘要，详细诊断保留在原错误中。
 * @param err 转发错误，缺少终止事件的正常 EOF 可为 nil。
 * @return 收发量与末次活动时间，无法确认来源时返回空串。
 */
func (s *streamReadStats) failureSummary(err error) string {
	var reason string
	switch {
	case isClientDisconnectError(err):
		reason = "downstream: canceled"
	case s.readErr == io.EOF && (err == nil || errors.Is(err, io.ErrUnexpectedEOF)):
		reason = "upstream: EOF before terminal event"
	case s.readErr != nil && errors.Is(err, s.readErr):
		reason = "upstream: " + err.Error()
	default:
		return ""
	}
	return fmt.Sprintf("%s | in=%s out=%s | last read/write/flush=%.0f/%.0f/%.0fms",
		reason, formatBytes(s.totalBytes), formatBytes(s.downstreamBytes),
		s.lastReadSec*1000, s.lastWriteSec*1000, s.lastFlushSec*1000)
}

// firstByteDetector 检测首字节读取时间和传输统计的Reader包装器
type firstByteDetector struct {
	io.ReadCloser
	stats        *streamReadStats
	requestStart time.Time
	onFirstRead  func()
	onBytesRead  func(int64) // 可选：每次读取后的回调（nil 时不触发）
}

// Read 实现io.Reader接口，记录读取统计
func (r *firstByteDetector) Read(p []byte) (n int, err error) {
	n, err = r.ReadCloser.Read(p)
	if r.stats != nil && err != nil {
		r.stats.readErr = err
	}
	if n > 0 {
		// 记录统计信息
		if r.stats != nil {
			r.stats.readCount++
			r.stats.totalBytes += int64(n)
			r.stats.lastReadSec = streamElapsedSeconds(r.requestStart)
		}
		// 触发首次读取回调
		if r.onFirstRead != nil {
			r.onFirstRead()
			r.onFirstRead = nil // 只触发一次
		}
		// 触发字节读取回调（可选）
		if r.onBytesRead != nil {
			r.onBytesRead(int64(n))
		}
	}
	return
}

// streamResponseWriter 记录实际写到客户端的流量及时间。
// 它只包裹流式响应路径；数据仍由底层 ResponseWriter 原样写出，不缓存、不记录正文。
type streamResponseWriter struct {
	target       http.ResponseWriter
	stats        *streamReadStats
	requestStart time.Time
}

func newStreamResponseWriter(target http.ResponseWriter, stats *streamReadStats, requestStart time.Time) *streamResponseWriter {
	return &streamResponseWriter{target: target, stats: stats, requestStart: requestStart}
}

func wrapStreamResponseWriter(target http.ResponseWriter, stats *streamReadStats, requestStart time.Time) http.ResponseWriter {
	if target == nil {
		return nil
	}
	if _, ok := target.(*streamResponseWriter); ok {
		return target
	}
	return newStreamResponseWriter(target, stats, requestStart)
}

func (w *streamResponseWriter) Header() http.Header {
	return w.target.Header()
}

func (w *streamResponseWriter) WriteHeader(statusCode int) {
	w.target.WriteHeader(statusCode)
}

func (w *streamResponseWriter) Write(p []byte) (int, error) {
	n, err := w.target.Write(p)
	if w.stats != nil && n > 0 {
		w.stats.downstreamWrites++
		w.stats.downstreamBytes += int64(n)
		w.stats.lastWriteSec = streamElapsedSeconds(w.requestStart)
	}
	return n, err
}

func (w *streamResponseWriter) Flush() {
	flusher, ok := w.target.(http.Flusher)
	if !ok {
		return
	}
	flusher.Flush()
	if w.stats != nil {
		w.stats.downstreamFlushes++
		w.stats.lastFlushSec = streamElapsedSeconds(w.requestStart)
	}
}

// Unwrap lets http.ResponseController reach the original writer for deadlines
// and other optional ResponseWriter capabilities.
func (w *streamResponseWriter) Unwrap() http.ResponseWriter {
	return w.target
}

func streamElapsedSeconds(requestStart time.Time) float64 {
	if requestStart.IsZero() {
		return 0
	}
	return positiveDuration(time.Since(requestStart)).Seconds()
}

// ============================================================================
// 流式传输核心函数
// ============================================================================

func streamCopyWithBufferSize(ctx context.Context, src io.Reader, dst http.ResponseWriter, onData func([]byte) error, bufSize int) error {
	stopCloseOnCancel := closeReaderOnContextCancel(ctx, src)
	defer stopCloseOnCancel()

	buf := make([]byte, bufSize)
	for {
		select {
		case <-ctx.Done():
			// context.Cause 而不是 ctx.Err()：取消原因决定后续分类。管理端手动中断以
			// WithCancelCause 注入「上游断链」语义，退化成 ctx.Err() 会一律变成
			// context.Canceled，被 isClientDisconnectError 误判为客户端取消（499、
			// 不冷却）。无 cause 的普通取消/超时下两者返回值相同。
			return context.Cause(ctx)
		default:
		}

		n, err := src.Read(buf)
		if n > 0 {
			stopAfterWrite := false
			writeBytes := n
			// [FIX] 2026-01: 先 Feed 数据到 parser，再写入客户端
			// 原因：即使写入失败（客户端断开），也需要检测流结束标志（如 response.completed）
			// 这样当上游完整返回但客户端取消时，可以正确识别为"流完整"而非 499
			if onData != nil {
				if hookErr := onData(buf[:n]); hookErr != nil {
					if errors.Is(hookErr, errAbortStreamBeforeWrite) {
						return hookErr
					}
					if errors.Is(hookErr, errStopStreamAfterWrite) {
						stopAfterWrite = true
						var stopErr *stopStreamAfterWriteError
						if errors.As(hookErr, &stopErr) && stopErr.writeBytes >= 0 && stopErr.writeBytes <= n {
							writeBytes = stopErr.writeBytes
						}
					}
					_ = hookErr // 钩子错误不中断流传输（容错设计）
				}
			}
			if _, writeErr := dst.Write(buf[:writeBytes]); writeErr != nil {
				return writeErr
			}
			if flusher, ok := dst.(http.Flusher); ok {
				flusher.Flush()
			}
			if stopAfterWrite {
				return nil
			}
		}
		if err != nil {
			return normalizeStreamReadError(ctx, err)
		}
	}
}

// normalizeStreamReadError 保留 Read 的真实终止原因。
// context 取消会主动 Close 源，底层可能因此返回 EOF；此时取消/超时必须优先。
// 用 context.Cause 而不是 ctx.Err()：手动中断的「上游断链」语义只存在于 cause 里。
func normalizeStreamReadError(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err == io.EOF {
		return nil
	}
	return err
}

func closeReaderOnContextCancel(ctx context.Context, src io.Reader) func() {
	closer, ok := src.(io.Closer)
	if !ok {
		return func() {}
	}
	stop := context.AfterFunc(ctx, func() {
		_ = closer.Close()
	})
	return func() {
		_ = stop()
	}
}

/**
 * @brief 终止事件后排空上游剩余正文的边界；超出即关闭连接放弃复用
 */
const (
	upstreamStreamDrainLimit   = 64 << 10        ///< 允许排空的剩余正文上限（字节）；正常 chunked 结尾只有几字节
	upstreamStreamDrainTimeout = 2 * time.Second ///< 上游终止事件后不结束响应时的等待上限
)

/**
 * @brief 把终止事件后剩余的原始 transport body 读到 EOF 再关闭响应体，使 HTTP/1.1 连接回到空闲池（参考 CLIProxyAPI ce38c75c6）。
 * @param raw 未经解压与 Debug 包装的原始上游响应体
 * @param body 包装后的响应体，排空结束后关闭
 * @note 阻塞至读到 EOF、读满 64 KiB 或等满 2 秒（超出则关闭连接放弃复用），调用方应在后台 goroutine 执行；
 *       上游请求须已用 newDetachableUpstreamContext 摘离，否则请求 ctx 取消会让 transport 丢弃连接。
 */
func drainAndCloseTerminatedUpstreamBody(raw, body io.ReadCloser) {
	timer := time.AfterFunc(upstreamStreamDrainTimeout, func() { _ = raw.Close() })
	_, _ = io.Copy(io.Discard, io.LimitReader(raw, upstreamStreamDrainLimit))
	timer.Stop()
	_ = body.Close()
}

/**
 * @brief 派生上游 HTTP 请求上下文：摘离前跟随 parent 取消，摘离后不再受其取消影响（参考 CLIProxyAPI ce38c75c6）。
 * @param parent 已构建上游请求的上下文（派生自 reqCtx.ctx）
 * @return 携带 parent 值的上游请求上下文；parent 已结束或带截止时间时原样返回 parent
 * @return detach 停止转发 parent 的取消；parent 仍存活时返回 true，parent 已取消、已摘离过或无法摘离时返回 false
 * @details 带截止时间的 parent 不摘离：转发的取消无法让 Err() 报告 DeadlineExceeded，会改变调用方看到的错误。
 *          摘离后的上下文不再被取消，只用于读完并关闭已终止的响应体。
 */
func newDetachableUpstreamContext(parent context.Context) (context.Context, func() bool) {
	if _, hasDeadline := parent.Deadline(); hasDeadline || parent.Err() != nil {
		return parent, func() bool { return false }
	}
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(parent))
	stop := context.AfterFunc(parent, func() { cancel(context.Cause(parent)) })
	return ctx, func() bool { return stop() && parent.Err() == nil }
}

/**
 * @brief 原生 Responses HTTP 流下游连续无数据事件时的保活间隔。
 */
const (
	responsesKeepaliveInterval = 10 * time.Second                                       ///< 两个可见数据事件之间的空闲上限。
	responsesKeepaliveEvent    = "event: keepalive\ndata: {\"type\":\"keepalive\"}\n\n" ///< Codex 客户端可识别的数据事件。
)

/**
 * @brief 上游阻塞读取期间，为 HTTP Responses 客户端维持 SSE 连接。
 * @details 只在读取期间把下游写入权交给定时器。读取返回时等待写完，避免心跳穿插在
 *          半个事件内，或在下一渠道开始后继续写。心跳绕过当前渠道的响应头和元数据缓冲。
 */
type responsesHTTPStream struct {
	io.ReadCloser                       ///< 可由取消回调关闭的上游正文。
	cursor        responsesStreamCursor ///< 已解析的 Responses 事件位置。
	target        http.ResponseWriter   ///< 包含写入统计与取消控制的下游。
	next          time.Time             ///< 下一次需要发送保活的时刻。
	mu            sync.Mutex            ///< 保护定时器与读取协程之间的写入权交接。
	reading       bool                  ///< 当前是否正在等待上游数据。
	timer         *time.Timer           ///< 仅在阻塞读期间启用。
	writeErr      error                 ///< 使阻塞读提前结束的下游错误。
}

/**
 * @brief 直接发送完整保活事件，不提交本次渠道的缓冲内容。
 * @param event 上游保活或本地生成的 SSE 数据事件。
 * @return 下游写入错误，成功时为 nil。
 */
func (s *responsesHTTPStream) heartbeat(event []byte) error {
	if !responseWritten(s.target) {
		h := s.target.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		h.Set("X-Accel-Buffering", "no")
	}
	if err := writeSSEChunks(s.target, [][]byte{event}); err != nil {
		return fmt.Errorf("downstream keepalive: %w: %w", context.Canceled, err)
	}
	s.next = time.Now().Add(responsesKeepaliveInterval)
	return nil
}

/**
 * @brief 仅在上游读仍阻塞且下游已空闲时发送心跳，写失败则关闭上游以唤醒读取。
 * @note Timer.Stop 不等待已启动的回调，须在锁内复核本次读取及截止时刻。
 */
func (s *responsesHTTPStream) onIdle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.reading || s.writeErr != nil || time.Now().Before(s.next) {
		return
	}
	if err := s.heartbeat([]byte(responsesKeepaliveEvent)); err != nil {
		s.writeErr = err
		_ = s.Close()
		return
	}
	s.timer.Reset(time.Until(s.next))
}

/**
 * @brief 按下游事件而非上游字节的到达时间安排心跳。
 * @param p 上游数据缓冲区。
 * @return 本次读取的字节数；心跳写失败时为零。
 * @return 下游写入错误或上游读取结果，正常读取时为 nil。
 */
func (s *responsesHTTPStream) Read(p []byte) (int, error) {
	s.mu.Lock()
	s.reading = true
	if s.timer == nil {
		s.timer = time.AfterFunc(time.Until(s.next), s.onIdle)
	} else {
		s.timer.Reset(time.Until(s.next))
	}
	s.mu.Unlock()

	n, err := s.ReadCloser.Read(p)
	s.mu.Lock()
	s.reading = false
	s.timer.Stop()
	s.mu.Unlock()
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	return n, err
}

/**
 * @brief 检查底层 HTTP 响应头是否已随保活等数据发出，跨渠道重试时仍然有效。
 * @param w 当前尝试使用的下游写入端。
 * @return 底层写入端已明确报告写入时为 true。
 */
func responseWritten(w http.ResponseWriter) bool {
	for {
		if writer, ok := w.(interface{ Written() bool }); ok {
			return writer.Written()
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return false
		}
		w = unwrapper.Unwrap()
	}
}

// deferredResponseWriter 延迟提交响应头，允许在首个可见输出前中止本次流并切换到其他上游。
type deferredResponseWriter struct {
	target    http.ResponseWriter
	header    http.Header
	status    int
	committed bool
	buffer    bytes.Buffer
}

func newDeferredResponseWriter(target http.ResponseWriter) *deferredResponseWriter {
	return &deferredResponseWriter{
		target: target,
		header: make(http.Header),
	}
}

func (w *deferredResponseWriter) Header() http.Header {
	return w.header
}

func (w *deferredResponseWriter) WriteHeader(status int) {
	if w.committed {
		return
	}
	w.status = status
}

func (w *deferredResponseWriter) Write(p []byte) (int, error) {
	if !w.committed {
		return w.buffer.Write(p)
	}
	return w.target.Write(p)
}

func (w *deferredResponseWriter) Flush() {
	if !w.committed {
		return
	}
	if flusher, ok := w.target.(http.Flusher); ok {
		flusher.Flush()
	}
}

/**
 * @brief 提交当前渠道的输出。下游已收到保活时沿用已发的 HTTP 响应头。
 * @return 下游写入失败时返回原始错误，已提交或写入成功时返回 nil。
 */
func (w *deferredResponseWriter) Commit() error {
	if w.committed {
		return nil
	}
	if !responseWritten(w.target) {
		for key, values := range w.header {
			dstValues := append([]string(nil), values...)
			w.target.Header()[key] = dstValues
		}
		status := w.status
		if status == 0 {
			status = http.StatusOK
		}
		w.target.WriteHeader(status)
		if err := responseHeaderWriteError(w.target); err != nil {
			return err
		}
	}
	w.committed = true
	if w.buffer.Len() > 0 {
		if _, err := w.target.Write(w.buffer.Bytes()); err != nil {
			return err
		}
		w.buffer.Reset()
	}
	return nil
}

func (w *deferredResponseWriter) Committed() bool {
	return w.committed
}

// jsonEventRewriteReader 改写上游 2xx 响应中的 JSON 负载：SSE 逐个完整事件改写 data，
// 非 SSE 读完整个 body 后改写一次。读取同步发生在转发超时/Close 生命周期内；只有完整
// 事件会被改写，EOF 处的残片原样透传。
type jsonEventRewriteReader struct {
	io.ReadCloser
	rewrite  func([]byte) []byte
	scanner  *bufio.Scanner
	pending  []byte
	jsonRead bool
}

// wrapJSONEventRewrite 替换 resp.Body。events 非 nil 时按 SSE 事件读取（调用方可先套
// 帧修复层），nil 表示整段 JSON。
func wrapJSONEventRewrite(resp *http.Response, events io.Reader, rewrite func([]byte) []byte) {
	r := &jsonEventRewriteReader{ReadCloser: resp.Body, rewrite: rewrite}
	if events != nil {
		r.scanner = bufio.NewScanner(events)
		r.scanner.Buffer(make([]byte, SSEBufferSize), maxSSEEventSize)
		r.scanner.Split(func(data []byte, atEOF bool) (int, []byte, error) {
			if end := firstSSEEventEnd(data); end >= 0 {
				return end, data[:end], nil
			}
			if atEOF && len(data) > 0 {
				return len(data), data, nil
			}
			return 0, nil, nil
		})
	}
	resp.Body = r
	resp.ContentLength = -1
	resp.Header.Del("Content-Length")
}

func (r *jsonEventRewriteReader) Read(dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	for len(r.pending) == 0 {
		if r.scanner == nil {
			if r.jsonRead {
				return 0, io.EOF
			}
			r.jsonRead = true
			body, err := io.ReadAll(r.ReadCloser)
			if err != nil {
				return 0, err
			}
			r.pending = r.rewrite(body)
			continue
		}
		if !r.scanner.Scan() {
			if err := r.scanner.Err(); err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		frame := bytes.Clone(r.scanner.Bytes())
		_, data := parseSSEEventChunk(frame)
		if firstSSEEventEnd(frame) < 0 || !gjson.ValidBytes(data) {
			r.pending = frame
			continue
		}
		updated := r.rewrite(data)
		if bytes.Equal(updated, data) {
			r.pending = frame
			continue
		}
		wrote := false
		for _, line := range bytes.SplitAfter(frame, []byte{'\n'}) {
			if !bytes.HasPrefix(line, []byte("data:")) {
				r.pending = append(r.pending, line...)
			} else if !wrote {
				r.pending = append(r.pending, "data: "...)
				r.pending = append(r.pending, updated...)
				r.pending = append(r.pending, '\n')
				wrote = true
			}
		}
	}
	n := copy(dst, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

// streamCopy 流式复制（支持flusher与ctx取消）
// 从proxy.go提取，遵循SRP原则
// 简化实现：直接循环读取与写入，避免为每次读取创建goroutine导致泄漏
// 首字节超时由 requestContext 统一管控（firstByteTimeout + context.AfterFunc 关闭 body），此处不再重复实现
func streamCopy(ctx context.Context, src io.Reader, dst http.ResponseWriter, onData func([]byte) error) error {
	return streamCopyWithBufferSize(ctx, src, dst, onData, StreamBufferSize)
}

// streamCopySSE SSE专用流式复制（使用小缓冲区优化延迟）
// [INFO] SSE优化（2025-10-17）：4KB缓冲区降低首Token延迟60~80%
// [INFO] 支持数据钩子（2025-11）：允许SSE usage解析器增量处理数据流
// 设计原则：SSE事件通常200B-2KB，小缓冲区避免事件积压
func streamCopySSE(ctx context.Context, src io.Reader, dst http.ResponseWriter, onData func([]byte) error) error {
	return streamCopyWithBufferSize(ctx, src, dst, onData, SSEBufferSize)
}

// writeSSEChunks 把已成帧的 SSE chunk 依次写给客户端并立即 flush。
func writeSSEChunks(dst http.ResponseWriter, chunks [][]byte) error {
	for _, chunk := range chunks {
		if len(chunk) == 0 {
			continue
		}
		if _, err := dst.Write(chunk); err != nil {
			return err
		}
		if flusher, ok := dst.(http.Flusher); ok {
			flusher.Flush()
		}
	}
	return nil
}

func streamTransformSSEEventsUntil(
	ctx context.Context,
	src io.Reader,
	dst http.ResponseWriter,
	onRawEvent func([]byte) error,
	transform func([]byte) ([][]byte, error),
	stopAfterEvent func() bool,
) error {
	stopCloseOnCancel := closeReaderOnContextCancel(ctx, src)
	defer stopCloseOnCancel()

	reader := bufio.NewReaderSize(src, SSEBufferSize)
	var eventBuf bytes.Buffer

	for {
		select {
		case <-ctx.Done():
			// 同 streamCopyWithBufferSize：必须返回 cause，否则手动中断退化成 context.Canceled。
			return context.Cause(ctx)
		default:
		}

		line, err := reader.ReadSlice('\n')
		if len(line) > 0 {
			if len(line) > maxSSEEventBytes-eventBuf.Len() {
				return fmt.Errorf("SSE event exceeds %d bytes", maxSSEEventBytes)
			}
			eventBuf.Write(line)
			if !errors.Is(err, bufio.ErrBufferFull) && bytes.Equal(bytes.TrimRight(line, "\r\n"), []byte{}) {
				rawEvent := eventBuf.Bytes()
				if len(rawEvent) > 0 {
					if onRawEvent != nil {
						if hookErr := onRawEvent(rawEvent); hookErr != nil {
							if errors.Is(hookErr, errAbortStreamBeforeWrite) {
								return hookErr
							}
							_ = hookErr
						}
					}
					if transform != nil {
						chunks, transformErr := transform(rawEvent)
						if writeErr := writeSSEChunks(dst, chunks); writeErr != nil {
							return writeErr
						}
						if transformErr != nil {
							return transformErr
						}
					}
					if stopAfterEvent != nil && stopAfterEvent() {
						return nil
					}
				}
				eventBuf.Reset()
			}
		}

		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return normalizeStreamReadError(ctx, err)
		}
	}
}
