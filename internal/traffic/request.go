package traffic

import (
	"strconv"

	"ccLoad/internal/model"
)

/**
 * @brief 建立请求句柄时已知的归属信息。
 */
type RequestInfo struct {
	AuthTokenID int64  ///< API 令牌稳定 ID，网关自身开销与后台测试为 0。
	TokenName   string ///< 令牌显示名称，不得包含令牌明文。
	Protocol    string ///< 入口协议。
	Source      string ///< 来源，取 model.LogSource* 常量。
}

/**
 * @brief 一次客户端请求（WebSocket 为一个回合）的计量句柄。
 * @details 请求模型确定前的字节立即计入全局、令牌、渠道与转发模型的逐秒合计；
 *          分钟增量与请求模型峰值暂存，由 SetModel 或 Done 按原来的秒补记。
 *          日志经 Log 写出：只暂存最近一条，使最后一条能带上请求结束时的客户端收发量。
 */
type Request struct {
	rec        *Recorder          ///< 所属记账器。
	tokenID    int64              ///< 令牌稳定 ID，无归属时为 0。
	tokenScope model.TrafficScope ///< 无令牌时为零值。
	protocol   string             ///< 入口协议。
	source     string             ///< 来源。

	// 以下字段由 rec.mu 保护。
	model        string                            ///< 请求模型。
	resolved     bool                              ///< 请求模型是否已确定。
	pending      map[pendingKey]model.TrafficBytes ///< 请求模型确定前暂存的字节。
	pendingSince int64                             ///< 最早暂存字节的秒。
	logBytes     model.TrafficBytes                ///< 供日志读取：客户端侧累计，上游侧为尚未写入日志的部分。
	heldLog      *heldLog                          ///< 最近一条尚未写出的日志。
	ended        bool                              ///< 是否已结束，结束后到达的日志不再暂存。
}

/**
 * @brief 等待补齐流量的日志。
 */
type heldLog struct {
	entry *model.LogEntry       ///< 待写出的日志。
	write func(*model.LogEntry) ///< 写出目标。
}

/**
 * @brief 请求模型确定前暂存字节的键。
 */
type pendingKey struct {
	second       int64  ///< 字节发生的 Unix 秒。
	channelID    int64  ///< 客户端侧为 0。
	forwardModel string ///< 客户端侧为空。
}

/**
 * @brief 建立请求句柄。
 * @param info 归属信息。
 * @return 请求句柄。
 * @note 使用完毕须调用 Done，否则模型未定期间的分钟增量不会写出。
 */
func (r *Recorder) NewRequest(info RequestInfo) *Request {
	req := &Request{rec: r, tokenID: info.AuthTokenID, protocol: info.Protocol, source: info.Source}
	if info.AuthTokenID != 0 {
		req.tokenScope = entityScope(model.TrafficScopeToken, info.AuthTokenID)
		r.setName(model.TrafficScopeToken, info.AuthTokenID, info.TokenName)
	}
	return req
}

/**
 * @brief 记录实体最近的显示名称。
 * @param kind 渠道或令牌。
 * @param id 实体稳定 ID。
 * @param name 显示名称。
 */
func (r *Recorder) setName(kind model.TrafficScopeKind, id int64, name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.names[entityKey{kind, id}] = name
}

/**
 * @brief 构造按 ID 区分的统计范围。
 * @param kind 渠道或令牌。
 * @param id 实体稳定 ID。
 * @return 统计范围。
 */
func entityScope(kind model.TrafficScopeKind, id int64) model.TrafficScope {
	return model.TrafficScope{Kind: kind, ID: strconv.FormatInt(id, 10)}
}

/**
 * @brief 确定请求模型并补记此前暂存的字节。
 * @param name 请求模型，无法确定时为空。
 * @note 只有 SetModel 与 Done 中最先的一次调用生效。
 */
func (q *Request) SetModel(name string) {
	q.rec.mu.Lock()
	defer q.rec.mu.Unlock()
	if q.resolved {
		return
	}
	q.model, q.resolved = name, true
	for key, bytes := range q.pending {
		q.attribute(key, bytes)
	}
	q.pending = nil
	delete(q.rec.waiting, q)
}

/**
 * @brief 结束请求：模型仍未确定时按空模型补记，并写出带客户端收发量的最后一条日志。
 * @note 须在最后一次写客户端之后调用。之后仍可经句柄继续记账（例如后台排空上游响应）。
 */
func (q *Request) Done() {
	q.SetModel("")

	q.rec.mu.Lock()
	q.ended = true
	last := q.takeHeldLog()
	if last != nil {
		last.entry.ClientIn, last.entry.ClientOut = new(q.logBytes.ClientIn), new(q.logBytes.ClientOut)
	}
	q.rec.mu.Unlock()
	last.release()
}

/**
 * @brief 写出本请求的一条日志，补齐自上一条日志以来的上游收发量。
 * @param entry 待写出的日志，移交后调用方不得再修改。
 * @param write 写出目标，恰好调用一次，不得回调本句柄。
 * @note 并发安全。日志暂存到下一条日志、下一次上游发送或请求结束中最先发生的时刻，
 *       因此失败尝试的日志不会等待后续长流；请求结束后到达的日志立即写出，不带客户端收发量。
 *       接收者为 nil（请求未计量）时立即原样写出。
 */
func (q *Request) Log(entry *model.LogEntry, write func(*model.LogEntry)) {
	if q == nil {
		write(entry)
		return
	}
	q.rec.mu.Lock()
	previous := q.takeHeldLog()
	q.heldLog = &heldLog{entry: entry, write: write}
	var late *heldLog
	if q.ended {
		late = q.takeHeldLog()
	}
	q.rec.mu.Unlock()
	previous.release()
	late.release()
}

/**
 * @brief 取出暂存的日志，并把尚未写入日志的上游收发量记到它名下。
 * @return 待写出的日志，没有暂存时为 nil。
 * @note 调用方须持有 rec.mu，并在释放锁后调用 release。
 */
func (q *Request) takeHeldLog() *heldLog {
	held := q.heldLog
	if held == nil {
		return nil
	}
	held.entry.UpstreamIn, held.entry.UpstreamOut = new(q.logBytes.UpstreamIn), new(q.logBytes.UpstreamOut)
	q.logBytes.UpstreamIn, q.logBytes.UpstreamOut = 0, 0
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
func (q *Request) AddClientIn(n int) {
	q.add(0, model.TrafficScope{}, "", model.TrafficBytes{ClientIn: int64(n)})
}

/**
 * @brief 记录发给客户端的字节。
 * @param n 字节数。
 */
func (q *Request) AddClientOut(n int) {
	q.add(0, model.TrafficScope{}, "", model.TrafficBytes{ClientOut: int64(n)})
}

/**
 * @brief 按当前时刻记账一次传输。
 * @param channelID 客户端侧为 0。
 * @param channelScope 客户端侧为零值。
 * @param forwardModel 客户端侧为空。
 * @param bytes 只有一个方向非零。
 */
func (q *Request) add(channelID int64, channelScope model.TrafficScope, forwardModel string, bytes model.TrafficBytes) {
	if bytes == (model.TrafficBytes{}) {
		return
	}
	r := q.rec
	r.mu.Lock()
	defer r.mu.Unlock()

	q.logBytes = q.logBytes.Plus(bytes)
	second := r.now().Unix()
	r.addSecond(second, model.TrafficScope{Kind: model.TrafficScopeGlobal}, bytes)
	if q.tokenID != 0 {
		r.addSecond(second, q.tokenScope, bytes)
	}
	if channelID != 0 {
		r.addSecond(second, channelScope, bytes)
	}
	if forwardModel != "" {
		r.addSecond(second, model.TrafficScope{Kind: model.TrafficScopeForwardModel, ID: forwardModel}, bytes)
	}

	key := pendingKey{second: second, channelID: channelID, forwardModel: forwardModel}
	if q.resolved {
		q.attribute(key, bytes)
		return
	}
	if q.pending == nil {
		q.pending = make(map[pendingKey]model.TrafficBytes)
		q.pendingSince = second
		r.waiting[q] = struct{}{}
	}
	q.pending[key] = q.pending[key].Plus(bytes)
}

/**
 * @brief 补齐依赖请求模型的归属：分钟增量与请求模型峰值。
 * @param key 字节发生的秒与上游归属。
 * @param bytes 字节增量。
 * @note 调用方须持有 rec.mu，且请求模型已确定。
 */
func (q *Request) attribute(key pendingKey, bytes model.TrafficBytes) {
	point := pointKey{
		minuteAt: key.second - key.second%60,
		dims: model.TrafficDims{
			ChannelID:    key.channelID,
			AuthTokenID:  q.tokenID,
			RequestModel: q.model,
			ForwardModel: key.forwardModel,
			Protocol:     q.protocol,
			Source:       q.source,
		},
	}
	q.rec.points[point] = q.rec.points[point].Plus(bytes)
	if q.model != "" {
		q.rec.addSecond(key.second, model.TrafficScope{Kind: model.TrafficScopeRequestModel, ID: q.model}, bytes)
	}
}

/**
 * @brief 一次上游尝试的计量句柄，固定渠道与转发模型。
 */
type Attempt struct {
	req          *Request           ///< 所属请求。
	channelID    int64              ///< 渠道稳定 ID。
	channelScope model.TrafficScope ///< 渠道 ID 为 0 时为零值。
	forwardModel string             ///< 实际发往上游的模型。
}

/**
 * @brief 派生一次上游尝试的句柄，并立即写出上一次尝试留下的日志。
 * @param channelID 渠道稳定 ID。
 * @param channelName 渠道显示名称。
 * @param forwardModel 本次实际发往上游的模型。
 * @return 尝试句柄，请求结束后仍可记账。
 * @note 须在发送开始时调用，此后的上游字节计入下一条日志。
 */
func (q *Request) Attempt(channelID int64, channelName, forwardModel string) *Attempt {
	q.rec.mu.Lock()
	previous := q.takeHeldLog()
	q.rec.mu.Unlock()
	previous.release()

	attempt := &Attempt{req: q, channelID: channelID, forwardModel: forwardModel}
	if channelID != 0 {
		attempt.channelScope = entityScope(model.TrafficScopeChannel, channelID)
		q.rec.setName(model.TrafficScopeChannel, channelID, channelName)
	}
	return attempt
}

/**
 * @brief 记录发给上游的字节。
 * @param n 字节数。
 */
func (a *Attempt) AddUpstreamOut(n int) {
	a.req.add(a.channelID, a.channelScope, a.forwardModel, model.TrafficBytes{UpstreamOut: int64(n)})
}

/**
 * @brief 记录从上游收到的字节。
 * @param n 字节数。
 */
func (a *Attempt) AddUpstreamIn(n int) {
	a.req.add(a.channelID, a.channelScope, a.forwardModel, model.TrafficBytes{UpstreamIn: int64(n)})
}
