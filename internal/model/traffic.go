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
	Kind TrafficScopeKind
	ID   string
}

/**
 * @brief 一个方向各自独立的秒级峰值，单位为字节每秒。
 */
type TrafficPeak struct {
	In  int64 `json:"in"`
	Out int64 `json:"out"`
}

/**
 * @brief 某分钟某组维度的流量增量。
 */
type TrafficPoint struct {
	MinuteAt int64 ///< 分钟起点，Unix 秒。
	Dims     TrafficDims
	Bytes    TrafficBytes
}

/**
 * @brief 某分钟某统计范围目前观测到的秒级峰值。
 */
type TrafficPeakPoint struct {
	MinuteAt int64 ///< 分钟起点，Unix 秒。
	Scope    TrafficScope
	Peak     TrafficPeak
}

/**
 * @brief 渠道或令牌最后记录的显示名称，实体删除后用于历史展示。
 */
type TrafficEntityName struct {
	Kind TrafficScopeKind ///< 只取 TrafficScopeChannel 或 TrafficScopeToken。
	ID   int64
	Name string ///< 不得包含令牌明文或渠道密钥。
}

/**
 * @brief 一次批量写入的流量数据；Points 累加，Peaks 取最大值，Names 覆盖。
 */
type TrafficBatch struct {
	Points []TrafficPoint
	Peaks  []TrafficPeakPoint
	Names  []TrafficEntityName
}

/**
 * @brief 流量历史查询的筛选条件，非空条件取交集。
 */
type TrafficFilter struct {
	Since        time.Time ///< 含起点。
	Until        time.Time ///< 不含终点。
	ChannelID    *int64
	AuthTokenID  *int64
	RequestModel string
	ForwardModel string
	Protocol     string
	Source       string
}

/**
 * @brief 历史趋势的时间粒度。
 */
type TrafficGranularity string

/**
 * @brief 支持的历史粒度；分钟汇总留存期以外只能按天查询。
 */
const (
	TrafficGranularityHour TrafficGranularity = "hour"
	TrafficGranularityDay  TrafficGranularity = "day"
)

/**
 * @brief 历史趋势中的一个时间桶。
 */
type TrafficSeriesPoint struct {
	At    int64        `json:"at"` ///< 桶起点，Unix 秒，按服务器本地时区对齐。
	Bytes TrafficBytes `json:"bytes"`
}

/**
 * @brief 流量排行的分组维度。
 */
type TrafficGroupBy string

/**
 * @brief 支持的排行维度。
 */
const (
	TrafficGroupChannel      TrafficGroupBy = "channel"
	TrafficGroupToken        TrafficGroupBy = "token"
	TrafficGroupRequestModel TrafficGroupBy = "request_model"
	TrafficGroupForwardModel TrafficGroupBy = "forward_model"
	TrafficGroupProtocol     TrafficGroupBy = "protocol"
)

/**
 * @brief 排行中的一组流量。
 */
type TrafficRankRow struct {
	Key     string       `json:"key"`               ///< 渠道或令牌为 ID 的十进制文本，其余为维度值。
	Name    string       `json:"name"`              ///< 当前名称；已删除的实体为最后记录的名称。
	Deleted bool         `json:"deleted,omitempty"` ///< 渠道或令牌已删除。
	Bytes   TrafficBytes `json:"bytes"`
}

/**
 * @brief 筛选项中的一个渠道或令牌。
 */
type TrafficEntity struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`              ///< 当前名称；已删除的实体为最后记录的名称。
	Deleted bool   `json:"deleted,omitempty"` ///< 渠道或令牌已删除。
}

/**
 * @brief 筛选范围内出现过的各维度取值，不含空值。
 */
type TrafficFilterOptions struct {
	Channels      []TrafficEntity `json:"channels"` ///< 按 ID 升序。
	Tokens        []TrafficEntity `json:"tokens"`   ///< 按 ID 升序。
	RequestModels []string        `json:"request_models"`
	ForwardModels []string        `json:"forward_models"`
	Protocols     []string        `json:"protocols"`
	Sources       []string        `json:"sources"`
}
