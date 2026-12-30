// Package traffic 累计代理请求的业务数据字节数，并写入请求日志。
package traffic

import (
	"sync"

	"ccLoad/internal/model"
)

/**
 * @brief 一次客户端请求（WebSocket 为一个回合）的计量句柄，零值可用。
 * @details 日志经 Log 写出：只暂存最近一条，使最后一条能计入请求结束时的客户端收发量。
 */
type Request struct {
	mu          sync.Mutex ///< 保护以下字段。
	clientIn    int64      ///< 累计从客户端收到的字节。
	clientOut   int64      ///< 累计发给客户端的字节。
	upstreamIn  int64      ///< 从上游收到、尚未写入日志的字节。
	upstreamOut int64      ///< 发给上游、尚未写入日志的字节。
	heldLog     *heldLog   ///< 最近一条尚未写出的日志。
	ended       bool       ///< 是否已结束，结束后到达的日志不再暂存。
}

/**
 * @brief 等待补齐流量的日志。
 */
type heldLog struct {
	entry *model.LogEntry       ///< 待写出的日志。
	write func(*model.LogEntry) ///< 写出目标。
}

/**
 * @brief 判断是否有日志正在等待客户端收发量。
 * @return 有暂存日志时为 true；接收者为 nil（请求未计量）时为 false。
 * @note 并发安全。
 */
func (q *Request) HasPendingLog() bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.heldLog != nil
}

/**
 * @brief 读取当前累计的收发量，与请求此刻结束时最后一条日志的取值一致。
 * @return 从客户端与上游收到的字节数，不含已写入先前日志的部分。
 * @return 发给客户端与上游的字节数，范围同上。
 * @note 并发安全。接收者为 nil（请求未计量）时均为 0。
 */
func (q *Request) Totals() (in, out int64) {
	if q == nil {
		return 0, 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.clientIn + q.upstreamIn, q.clientOut + q.upstreamOut
}

/**
 * @brief 结束请求，把客户端收发量计入最后一条日志并写出。
 * @note 须在最后一次写客户端之后调用。之后仍可经句柄继续计数（例如后台排空上游响应）。
 */
func (q *Request) Done() {
	q.mu.Lock()
	q.ended = true
	last := q.takeHeldLog()
	if last != nil {
		*last.entry.TrafficIn += q.clientIn
		*last.entry.TrafficOut += q.clientOut
	}
	q.mu.Unlock()
	last.release()
}

/**
 * @brief 写出本请求的一条日志，补齐自上一条日志以来的上游收发量。
 * @param entry 待写出的日志，移交后调用方不得再修改。
 * @param write 写出目标，恰好调用一次，不得回调本句柄。
 * @note 并发安全。日志暂存到下一条日志、下一次上游发送或请求结束中最先发生的时刻，
 *       因此失败尝试的日志不会等待后续长流；请求结束后到达的日志立即写出，不含客户端收发量。
 *       接收者为 nil（请求未计量）时立即原样写出。
 */
func (q *Request) Log(entry *model.LogEntry, write func(*model.LogEntry)) {
	if q == nil {
		write(entry)
		return
	}
	q.mu.Lock()
	previous := q.takeHeldLog()
	q.heldLog = &heldLog{entry: entry, write: write}
	var late *heldLog
	if q.ended {
		late = q.takeHeldLog()
	}
	q.mu.Unlock()
	previous.release()
	late.release()
}

/**
 * @brief 取出暂存的日志，并把尚未写入日志的上游收发量记到它名下。
 * @return 待写出的日志，没有暂存时为 nil。
 * @note 调用方须持有 q.mu，并在释放锁后调用 release。
 */
func (q *Request) takeHeldLog() *heldLog {
	held := q.heldLog
	if held == nil {
		return nil
	}
	held.entry.TrafficIn, held.entry.TrafficOut = new(q.upstreamIn), new(q.upstreamOut)
	q.upstreamIn, q.upstreamOut = 0, 0
	q.heldLog = nil
	return held
}

/**
 * @brief 写出已补齐流量的日志；接收者为 nil 时不做任何事。
 */
func (h *heldLog) release() {
	if h != nil {
		h.write(h.entry)
	}
}

/**
 * @brief 记录从客户端收到的字节。
 * @param n 字节数。
 */
func (q *Request) AddClientIn(n int) { q.add(&q.clientIn, n) }

/**
 * @brief 记录发给客户端的字节。
 * @param n 字节数。
 */
func (q *Request) AddClientOut(n int) { q.add(&q.clientOut, n) }

/**
 * @brief 累加一个方向的字节数。
 * @param total 本句柄内某个方向的计数。
 * @param n 字节数。
 */
func (q *Request) add(total *int64, n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	*total += int64(n)
}

/**
 * @brief 一次上游尝试的计量句柄；只有带此句柄的上游请求才计量。
 */
type Attempt struct {
	req *Request ///< 所属请求。
}

/**
 * @brief 派生一次上游尝试的句柄，并立即写出上一次尝试留下的日志。
 * @return 尝试句柄，请求结束后仍可计数；接收者为 nil（请求未计量）时为 nil。
 * @note 须在发送开始时调用，此后的上游字节计入下一条日志。
 */
func (q *Request) Attempt() *Attempt {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	previous := q.takeHeldLog()
	q.mu.Unlock()
	previous.release()
	return &Attempt{req: q}
}

/**
 * @brief 记录发给上游的字节。
 * @param n 字节数。
 */
func (a *Attempt) AddUpstreamOut(n int) { a.req.add(&a.req.upstreamOut, n) }

/**
 * @brief 记录从上游收到的字节。
 * @param n 字节数。
 */
func (a *Attempt) AddUpstreamIn(n int) { a.req.add(&a.req.upstreamIn, n) }
