package model

import "time"

/**
 * @brief 代理流量的归属维度，一次传输只对应一组取值。
 * @details 客户端侧传输的 ChannelID 为 0 且 ForwardModel 为空；网关自身开销的 AuthTokenID 为 0。
 */
type TrafficDims struct {
	ChannelID    int64  ///< 上游渠道的稳定 ID，客户端侧为 0。
	AuthTokenID  int64  ///< API 令牌的稳定 ID，无令牌归属时为 0。
	RequestModel string ///< 客户端请求的模型，无法确定时为空。
	ForwardModel string ///< 本次尝试实际发往上游的模型，客户端侧为空。
	Protocol     string ///< 入口协议。
	Source       string ///< 来源，取 LogSource* 常量，不含 LogSourceAll。
}

/**
 * @brief 四个方向的业务数据字节数，压缩传输按压缩后计。
 */
type TrafficBytes struct {
	ClientIn    int64 `json:"client_in"`    ///< 客户端 → ccLoad。
	ClientOut   int64 `json:"client_out"`   ///< ccLoad → 客户端。
	UpstreamIn  int64 `json:"upstream_in"`  ///< 上游 → ccLoad。
	UpstreamOut int64 `json:"upstream_out"` ///< ccLoad → 上游。
}

/**
 * @brief 计算入站流量。
 * @return 客户端与上游两侧的入站字节数之和。
 */
func (b TrafficBytes) In() int64 { return b.ClientIn + b.UpstreamIn }

/**
 * @brief 计算出站流量。
 * @return 客户端与上游两侧的出站字节数之和。
 */
func (b TrafficBytes) Out() int64 { return b.ClientOut + b.UpstreamOut }

/**
 * @brief 合并两组字节数。
 * @param other 要累加的字节数。
 * @return 各方向分别相加的结果。
 */
func (b TrafficBytes) Plus(other TrafficBytes) TrafficBytes {
	return TrafficBytes{
		ClientIn:    b.ClientIn + other.ClientIn,
		ClientOut:   b.ClientOut + other.ClientOut,
		UpstreamIn:  b.UpstreamIn + other.UpstreamIn,
		UpstreamOut: b.UpstreamOut + other.UpstreamOut,
	}
}

/**
 * @brief 独立保存秒级峰值的统计范围类别。
 */
type TrafficScopeKind string

/**
 * @brief 可查询峰值的统计范围；其他筛选组合没有峰值。
 */
const (
	TrafficScopeGlobal       TrafficScopeKind = "global"        ///< 全部代理流量，ID 为空。
	TrafficScopeChannel      TrafficScopeKind = "channel"       ///< 单个渠道的上游收发量，ID 为渠道 ID 的十进制文本。
	TrafficScopeToken        TrafficScopeKind = "token"         ///< 单个令牌的两侧收发量，ID 为令牌 ID 的十进制文本。
	TrafficScopeRequestModel TrafficScopeKind = "request_model" ///< 单个请求模型的两侧收发量，ID 为模型名。
	TrafficScopeForwardModel TrafficScopeKind = "forward_model" ///< 单个转发模型的上游收发量，ID 为模型名。
)

/**
 * @brief 一个峰值统计范围。
 */
type TrafficScope struct {
	Kind TrafficScopeKind ///< 决定 ID 的含义与计量的传输侧。
	ID   string           ///< 按 Kind 取实体 ID 或模型名，global 为空。
}

/**
 * @brief 一个方向各自独立的秒级峰值，单位为字节每秒。
 */
type TrafficPeak struct {
	In  int64 `json:"in"`  ///< 单秒内收到的最大字节数。
	Out int64 `json:"out"` ///< 单秒内发出的最大字节数，与 In 不一定出现在同一秒。
}

/**
 * @brief 某分钟某组维度的流量增量。
 */
type TrafficPoint struct {
	MinuteAt int64        ///< 分钟起点，Unix 秒。
	Dims     TrafficDims  ///< 增量归属。
	Bytes    TrafficBytes ///< 本分钟内的字节增量，非累计值。
}

/**
 * @brief 某分钟某统计范围目前观测到的秒级峰值。
 */
type TrafficPeakPoint struct {
	MinuteAt int64        ///< 分钟起点，Unix 秒。
	Scope    TrafficScope ///< 峰值所属范围。
	Peak     TrafficPeak  ///< 本分钟内的秒级峰值，字节每秒。
}

/**
 * @brief 渠道或令牌最后记录的显示名称，实体删除后用于历史展示。
 */
type TrafficEntityName struct {
	Kind TrafficScopeKind ///< 只取 TrafficScopeChannel 或 TrafficScopeToken。
	ID   int64            ///< 渠道或令牌的稳定 ID。
	Name string           ///< 不得包含令牌明文或渠道密钥。
}

/**
 * @brief 一次批量写入的流量数据；Points 累加，Peaks 取最大值，Names 覆盖。
 */
type TrafficBatch struct {
	Points []TrafficPoint      ///< 字节增量。
	Peaks  []TrafficPeakPoint  ///< 秒级峰值观测。
	Names  []TrafficEntityName ///< 本批涉及实体的当前名称。
}

/**
 * @brief 流量历史查询的筛选条件，非空条件取交集。
 */
type TrafficFilter struct {
	Since        time.Time ///< 含起点。
	Until        time.Time ///< 不含终点。
	ChannelID    *int64    ///< nil 不限；0 匹配客户端侧流量。
	AuthTokenID  *int64    ///< nil 不限；0 匹配无令牌归属的流量。
	RequestModel string    ///< 客户端请求的模型，空串不限。
	ForwardModel string    ///< 实际发往上游的模型，空串不限。
	Protocol     string    ///< 入口协议，空串不限。
	Source       string    ///< LogSource* 来源，空串不限。
}

/**
 * @brief 历史趋势的时间粒度。
 */
type TrafficGranularity string

/**
 * @brief 支持的历史粒度；分钟汇总留存期以外只能按天查询。
 */
const (
	TrafficGranularityHour TrafficGranularity = "hour" ///< 本地整点小时，只能查分钟汇总留存期内的数据。
	TrafficGranularityDay  TrafficGranularity = "day"  ///< 本地自然日。
)

/**
 * @brief 历史趋势中的一个时间桶。
 */
type TrafficSeriesPoint struct {
	At    int64        `json:"at"`    ///< 桶起点，Unix 秒，按服务器本地时区对齐。
	Bytes TrafficBytes `json:"bytes"` ///< 桶内合计字节数。
}

/**
 * @brief 取时刻所在本地小时的起点。
 * @param t 任意时刻。
 * @return 服务器本地时区下该小时的起点。
 * @details 按偏移回退而非重新组装墙钟时间，夏令时回拨的两个同名小时保持独立。
 */
func TrafficHourStart(t time.Time) time.Time {
	at := time.Unix(t.Unix()-t.Unix()%900, 0)
	return at.Add(-time.Duration(at.Minute()) * time.Minute)
}

/**
 * @brief 流量排行的分组维度。
 */
type TrafficGroupBy string

/**
 * @brief 支持的排行维度。
 */
const (
	TrafficGroupChannel      TrafficGroupBy = "channel"       ///< 按上游渠道，不含客户端侧流量。
	TrafficGroupToken        TrafficGroupBy = "token"         ///< 按 API 令牌，不含无令牌归属的流量。
	TrafficGroupRequestModel TrafficGroupBy = "request_model" ///< 按客户端请求的模型。
	TrafficGroupForwardModel TrafficGroupBy = "forward_model" ///< 按实际发往上游的模型，不含客户端侧流量。
	TrafficGroupProtocol     TrafficGroupBy = "protocol"      ///< 按入口协议。
)

/**
 * @brief 排行中的一组流量。
 */
type TrafficRankRow struct {
	Key     string       `json:"key"`               ///< 渠道或令牌为 ID 的十进制文本，其余为维度值。
	Name    string       `json:"name"`              ///< 当前名称；已删除的实体为最后记录的名称。
	Deleted bool         `json:"deleted,omitempty"` ///< 渠道或令牌已删除。
	Bytes   TrafficBytes `json:"bytes"`             ///< 筛选范围内该组的合计字节数。
}

/**
 * @brief 筛选项中的一个渠道或令牌。
 */
type TrafficEntity struct {
	ID      int64  `json:"id"`                ///< 渠道或令牌的稳定 ID。
	Name    string `json:"name"`              ///< 当前名称；已删除的实体为最后记录的名称。
	Deleted bool   `json:"deleted,omitempty"` ///< 渠道或令牌已删除。
}

/**
 * @brief 筛选范围内出现过的各维度取值，不含空值。
 */
type TrafficFilterOptions struct {
	Channels      []TrafficEntity `json:"channels"`       ///< 按 ID 升序。
	Tokens        []TrafficEntity `json:"tokens"`         ///< 按 ID 升序。
	RequestModels []string        `json:"request_models"` ///< 请求模型，升序。
	ForwardModels []string        `json:"forward_models"` ///< 转发模型，升序。
	Protocols     []string        `json:"protocols"`      ///< 入口协议，升序。
	Sources       []string        `json:"sources"`        ///< LogSource* 来源，升序。
}
