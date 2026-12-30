package model

import "time"

// MetricPoint 指标数据点（用于趋势图）
type MetricPoint struct {
	Ts                      time.Time                `json:"ts"`
	Success                 int                      `json:"success"`
	Error                   int                      `json:"error"`
	RateLimited             int                      `json:"rate_limited,omitempty"`                // 429 次数（Error 的子集）
	AvgFirstByteTimeSeconds *float64                 `json:"avg_first_byte_time_seconds,omitempty"` // 平均首字节响应时间(秒)
	AvgDurationSeconds      *float64                 `json:"avg_duration_seconds,omitempty"`        // 平均总耗时(秒)
	TotalCost               *float64                 `json:"total_cost,omitempty"`                  // 标准成本（美元）
	EffectiveCost           *float64                 `json:"effective_cost,omitempty"`              // 倍率后成本（美元）
	FirstByteSampleCount    int                      `json:"first_byte_count,omitempty"`            // 首字节样本数（流式成功且有首字节时间）
	DurationSampleCount     int                      `json:"duration_count,omitempty"`              // 总耗时样本数（成功且有耗时）
	InputTokens             int64                    `json:"input_tokens,omitempty"`                // 输入Token
	OutputTokens            int64                    `json:"output_tokens,omitempty"`               // 输出Token
	CacheReadTokens         int64                    `json:"cache_read_tokens,omitempty"`           // 缓存读取Token
	CacheCreationTokens     int64                    `json:"cache_creation_tokens,omitempty"`       // 缓存创建Token
	TrafficIn               *int64                   `json:"traffic_in,omitempty"`                  ///< 接收业务数据字节，口径同 StatsEntry.TrafficIn；nil 表示该桶没有计量过的日志
	TrafficOut              *int64                   `json:"traffic_out,omitempty"`                 ///< 发送业务数据字节，口径同 StatsEntry.TrafficOut；nil 含义同 TrafficIn
	Channels                map[string]ChannelMetric `json:"channels,omitempty"`
}

// ChannelMetric 单个渠道的指标
type ChannelMetric struct {
	Success                 int      `json:"success"`
	Error                   int      `json:"error"`
	AvgFirstByteTimeSeconds *float64 `json:"avg_first_byte_time_seconds,omitempty"` // 平均上游首块响应体时间(秒)
	AvgDurationSeconds      *float64 `json:"avg_duration_seconds,omitempty"`        // 平均总耗时(秒)
	TotalCost               *float64 `json:"total_cost,omitempty"`                  // 标准成本（美元）
	EffectiveCost           *float64 `json:"effective_cost,omitempty"`              // 倍率后成本（美元）
	InputTokens             int64    `json:"input_tokens,omitempty"`                // 输入Token
	OutputTokens            int64    `json:"output_tokens,omitempty"`               // 输出Token
	CacheReadTokens         int64    `json:"cache_read_tokens,omitempty"`           // 缓存读取Token
	CacheCreationTokens     int64    `json:"cache_creation_tokens,omitempty"`       // 缓存创建Token
	TrafficIn               *int64   `json:"traffic_in,omitempty"`                  ///< 接收业务数据字节，口径与 nil 含义同 MetricPoint.TrafficIn
	TrafficOut              *int64   `json:"traffic_out,omitempty"`                 ///< 发送业务数据字节，口径与 nil 含义同 MetricPoint.TrafficOut
}

// HealthPoint 健康状态数据点（用于健康状态指示器）
type HealthPoint struct {
	Ts                       time.Time `json:"ts"`                              // 时间点
	SuccessRate              float64   `json:"rate"`                            // 成功率 (0-1), -1表示无数据
	SuccessCount             int       `json:"success,omitempty"`               // 成功次数
	ErrorCount               int       `json:"error,omitempty"`                 // 失败次数
	RateLimitedCount         int       `json:"rate_limited,omitempty"`          // 429限流次数（ErrorCount的子集）
	AvgFirstByteTime         float64   `json:"avg_first_byte_time,omitempty"`   // 平均上游首块响应体时间(秒)
	AvgDuration              float64   `json:"avg_duration,omitempty"`          // 平均耗时(秒)
	TotalInputTokens         int64     `json:"input_tokens,omitempty"`          // 输入Token
	TotalOutputTokens        int64     `json:"output_tokens,omitempty"`         // 输出Token
	TotalCacheReadTokens     int64     `json:"cache_read_tokens,omitempty"`     // 缓存读取Token
	TotalCacheCreationTokens int64     `json:"cache_creation_tokens,omitempty"` // 缓存创建Token
	TotalCost                float64   `json:"cost,omitempty"`                  // 标准成本(美元)
	EffectiveCost            float64   `json:"effective_cost,omitempty"`        // 倍率后成本(美元)
}

// StatsEntry 统计数据条目
type StatsEntry struct {
	ChannelID               *int     `json:"channel_id,omitempty"`
	ChannelName             string   `json:"channel_name"`
	ChannelAuthType         string   `json:"channel_auth_type,omitempty"`   // 渠道认证类型（前端渠道头像）
	ChannelPriority         *int     `json:"channel_priority,omitempty"`    // 渠道优先级（用于前端排序）
	CostMultiplierMin       *float64 `json:"cost_multiplier_min,omitempty"` // 成本倍率区间下限（默认1，api_key 渠道为启用 Key 的最小倍率）
	CostMultiplierMax       *float64 `json:"cost_multiplier_max,omitempty"` // 成本倍率区间上限；min 与 max 都为 1 时不下发
	Model                   string   `json:"model"`
	Success                 int      `json:"success"`
	Error                   int      `json:"error"`
	Total                   int      `json:"total"`
	AvgFirstByteTimeSeconds *float64 `json:"avg_first_byte_time_seconds,omitempty"` // 流式请求平均上游首块响应体时间(秒)
	AvgDurationSeconds      *float64 `json:"avg_duration_seconds,omitempty"`        // 成功请求平均总耗时(秒)
	FirstByteSampleCount    int      `json:"first_byte_count,omitempty"`            // 首字节样本数，渠道/合计行按它加权首字均值
	DurationSampleCount     int      `json:"duration_count,omitempty"`              // 耗时样本数，渠道/合计行按它加权耗时均值
	LastSuccessAt           *int64   `json:"last_success_at,omitempty"`             // 最近一次成功请求时间(毫秒)
	LastSuccessID           *int64   `json:"last_success_id,omitempty"`             // 最近一次成功请求日志ID
	LastRequestAt           *int64   `json:"last_request_at,omitempty"`             // 最近一次非499请求时间(毫秒)
	LastRequestID           *int64   `json:"last_request_id,omitempty"`             // 最近一次非499请求日志ID
	LastRequestStatus       *int     `json:"last_request_status,omitempty"`         // 最近一次非499请求状态码
	LastRequestMessage      string   `json:"last_request_message,omitempty"`        // 最近一次非499请求日志

	// RPM/QPS统计（基于分钟级数据）
	PeakRPM   *float64 `json:"peak_rpm,omitempty"`   // 峰值RPM（该渠道+模型的最大每分钟请求数）
	AvgRPM    *float64 `json:"avg_rpm,omitempty"`    // 平均RPM
	RecentRPM *float64 `json:"recent_rpm,omitempty"` // 最近一分钟RPM（仅本日有效）
	// 渠道峰值RPM（该渠道所有模型合并后的最大每分钟请求数，同渠道各条目相同；峰值不可按模型相加）
	ChannelPeakRPM *float64 `json:"channel_peak_rpm,omitempty"`

	// Token统计（2025-11新增）
	TotalInputTokens              *int64   `json:"total_input_tokens,omitempty"`                // 总输入Token
	TotalOutputTokens             *int64   `json:"total_output_tokens,omitempty"`               // 总输出Token
	SpeedOutputTokens             *int64   `json:"speed_output_tokens,omitempty"`               // 有效成功请求的输出Token，用于渠道速度汇总
	SpeedDurationSeconds          *float64 `json:"speed_duration_seconds,omitempty"`            // 有效成功请求的生成耗时，用于渠道速度汇总
	TotalCacheReadInputTokens     *int64   `json:"total_cache_read_input_tokens,omitempty"`     // 总缓存读取Token
	TotalCacheCreationInputTokens *int64   `json:"total_cache_creation_input_tokens,omitempty"` // 总缓存创建Token
	TotalCost                     *float64 `json:"total_cost,omitempty"`                        // 标准成本（美元）
	EffectiveCost                 *float64 `json:"effective_cost,omitempty"`                    // 倍率后成本（美元）
	TrafficIn                     *int64   `json:"traffic_in,omitempty"`                        ///< 接收业务数据字节：客户端 → ccLoad 与上游 → ccLoad 之和；nil 表示范围内没有计量过的日志
	TrafficOut                    *int64   `json:"traffic_out,omitempty"`                       ///< 发送业务数据字节：ccLoad → 客户端与 ccLoad → 上游之和；nil 含义同 TrafficIn

	// 健康状态时间线（2025-12新增）
	HealthTimeline []HealthPoint `json:"health_timeline,omitempty"` // 固定24个时间点的健康状态
}

/**
 * @brief 累加可能未计量的字节数
 * @param total 累计值；首次遇到已计量的值前保持 nil
 * @param value 单行合计；nil 表示该行没有计量过的日志，不参与累加
 * @note 首次累加时新建累计值，不与 value 共享指针
 */
func AddMetered(total **int64, value *int64) {
	if value == nil {
		return
	}
	if *total == nil {
		*total = new(int64)
	}
	**total += *value
}

// UsageTotals 首页各汇总维度共用的请求、Token、费用与流量累计；请求数不含 499。
type UsageTotals struct {
	TotalRequests            int     `json:"total_requests"`
	SuccessRequests          int     `json:"success_requests"`
	ErrorRequests            int     `json:"error_requests"`
	TotalInputTokens         int64   `json:"total_input_tokens,omitempty"`
	TotalOutputTokens        int64   `json:"total_output_tokens,omitempty"`
	TotalCacheReadTokens     int64   `json:"total_cache_read_tokens,omitempty"`
	TotalCacheCreationTokens int64   `json:"total_cache_creation_tokens,omitempty"`
	TotalCost                float64 `json:"total_cost,omitempty"`
	EffectiveCost            float64 `json:"effective_cost"`
	TrafficIn                *int64  `json:"traffic_in,omitempty"`  ///< 接收业务数据字节，口径同 StatsEntry.TrafficIn；nil 表示没有计量过的日志
	TrafficOut               *int64  `json:"traffic_out,omitempty"` ///< 发送业务数据字节，口径同 StatsEntry.TrafficOut；nil 含义同 TrafficIn
}

// Add 累加另一组用量。
func (u *UsageTotals) Add(other UsageTotals) {
	u.TotalRequests += other.TotalRequests
	u.SuccessRequests += other.SuccessRequests
	u.ErrorRequests += other.ErrorRequests
	u.TotalInputTokens += other.TotalInputTokens
	u.TotalOutputTokens += other.TotalOutputTokens
	u.TotalCacheReadTokens += other.TotalCacheReadTokens
	u.TotalCacheCreationTokens += other.TotalCacheCreationTokens
	u.TotalCost += other.TotalCost
	u.EffectiveCost += other.EffectiveCost
	AddMetered(&u.TrafficIn, other.TrafficIn)
	AddMetered(&u.TrafficOut, other.TrafficOut)
}

// UsageBreakdownRow 按入口协议×渠道×模型聚合的用量；首页摘要据此派生各维度汇总。
// 渠道已删除时 ChannelName 与 AuthType 为空。
type UsageBreakdownRow struct {
	ClientProtocol string
	ChannelID      int64
	ChannelName    string
	AuthType       string
	Model          string
	UsageTotals
}

// ClientProtocolStats 按客户端入口协议聚合首页统计。
type ClientProtocolStats struct {
	ClientProtocol string `json:"client_protocol"`
	UsageTotals
}

// AuthTypeStats 按渠道认证类型聚合首页统计。
type AuthTypeStats struct {
	AuthType string `json:"auth_type"`
	UsageTotals
}

// ModelUsageStats 按请求模型聚合首页统计。
type ModelUsageStats struct {
	Model string `json:"model"`
	UsageTotals
}

// ChannelUsageStats 按渠道聚合首页统计。
type ChannelUsageStats struct {
	ChannelID   int64  `json:"channel_id"`
	ChannelName string `json:"channel_name"`
	AuthType    string `json:"auth_type,omitempty"`
	UsageTotals
}

// RPMStats 包含RPM/QPS相关的统计数据
type RPMStats struct {
	PeakRPM   float64 `json:"peak_rpm"`   // 峰值RPM（每分钟最大请求数）
	PeakQPS   float64 `json:"peak_qps"`   // 峰值QPS（每秒最大请求数）
	AvgRPM    float64 `json:"avg_rpm"`    // 平均RPM
	AvgQPS    float64 `json:"avg_qps"`    // 平均QPS
	RecentRPM float64 `json:"recent_rpm"` // 最近一分钟RPM（仅本日有效）
	RecentQPS float64 `json:"recent_qps"` // 最近一分钟QPS（仅本日有效）
}

// HealthTimelineParams 健康时间线查询参数
type HealthTimelineParams struct {
	SinceMs  int64      // 起始时间（毫秒）
	UntilMs  int64      // 结束时间（毫秒）
	BucketMs int64      // 时间桶大小（毫秒）
	Filter   *LogFilter // 复用日志筛选条件，避免 stats 页和时间线查询口径漂移
}

// HealthTimelineRow 健康时间线数据行
type HealthTimelineRow struct {
	BucketTs            int64
	ChannelID           int
	Model               string
	Success             int
	ErrorCount          int
	RateLimitedCount    int // 429 限流次数（ErrorCount 的子集）
	AvgFirstByteTime    float64
	AvgDuration         float64
	InputTokens         int64
	OutputTokens        int64
	CacheReadTokens     int64
	CacheCreationTokens int64
	TotalCost           float64
	EffectiveCost       float64
}

// ChannelNameID 渠道ID和名称（用于筛选下拉框）
type ChannelNameID struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}
