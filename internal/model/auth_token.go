// Package model 定义核心业务模型和数据结构
package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"ccLoad/internal/util"
)

// ErrAuthTokenNotFound distinguishes a missing token from a storage failure.
var ErrAuthTokenNotFound = errors.New("auth token not found")

/**
 * @brief API 访问令牌的配置和累计用量。
 */
type AuthToken struct {
	ID          int64     `json:"id"`
	Token       string    `json:"token"`                  // SHA256哈希值(存储时)或明文(创建时返回)
	Description string    `json:"description"`            // 令牌用途描述
	CreatedAt   time.Time `json:"created_at"`             // 创建时间
	ExpiresAt   *int64    `json:"expires_at,omitempty"`   // 过期时间(Unix毫秒时间戳)，nil/0 表示永不过期
	LastUsedAt  *int64    `json:"last_used_at,omitempty"` // 最后使用时间(Unix毫秒时间戳)
	IsActive    bool      `json:"is_active"`              // 是否启用

	// 统计字段（2025-11新增）
	SuccessCount  int64   `json:"success_count"`   // 成功调用次数
	FailureCount  int64   `json:"failure_count"`   // 失败调用次数
	StreamAvgTTFB float64 `json:"stream_avg_ttfb"` // 成功流式请求平均首字节时间(秒)
	AvgDuration   float64 `json:"avg_duration"`    // 成功请求平均耗时(秒)
	StreamCount   int64   `json:"stream_count"`    // 首字节样本数(用于计算平均值)
	DurationCount int64   `json:"duration_count"`  // 耗时样本数(用于计算平均值)

	SpeedOutputTokens    int64   `json:"speed_output_tokens"`    // 有输出的成功请求的输出Token，速度 = 它 / SpeedDurationSeconds
	SpeedDurationSeconds float64 `json:"speed_duration_seconds"` // 同批请求的生成耗时(秒)，流式扣除首字

	// Token成本统计（2025-12新增）
	PromptTokensTotal        int64   `json:"prompt_tokens_total"`         // 累计输入Token数
	CompletionTokensTotal    int64   `json:"completion_tokens_total"`     // 累计输出Token数
	CacheReadTokensTotal     int64   `json:"cache_read_tokens_total"`     // 累计缓存读Token数
	CacheCreationTokensTotal int64   `json:"cache_creation_tokens_total"` // 累计缓存写Token数
	TotalCostUSD             float64 `json:"total_cost_usd"`              // 累计标准成本(美元)
	EffectiveCostUSD         float64 `json:"effective_cost_usd"`          // 累计倍率后成本(美元)

	// 费用限额（2026-01新增）
	// 使用微美元整数存储，避免浮点误差。JSON序列化时自动转换为USD浮点数。
	// 1 USD = 1,000,000 微美元
	CostUsedMicroUSD  int64 `json:"-"` // 已消耗费用（微美元）
	CostLimitMicroUSD int64 `json:"-"` // 总限额（微美元；0=无限制）

	// 日/月限额（2026-08新增）。周期起点是服务器本地日历日/自然月 0 点的 Unix 毫秒。
	CostDailyUsedMicroUSD    int64 `json:"-"`
	CostDailyLimitMicroUSD   int64 `json:"-"`
	CostDailyPeriodStart     int64 `json:"-"`
	CostMonthlyUsedMicroUSD  int64 `json:"-"`
	CostMonthlyLimitMicroUSD int64 `json:"-"`
	CostMonthlyPeriodStart   int64 `json:"-"`

	// RPM统计（2025-12新增，用于tokens.html显示）
	PeakRPM   float64 `json:"peak_rpm,omitempty"`   // 峰值RPM
	AvgRPM    float64 `json:"avg_rpm,omitempty"`    // 平均RPM
	RecentRPM float64 `json:"recent_rpm,omitempty"` // 最近一分钟RPM

	TrafficIn  *int64 `json:"traffic_in,omitempty"`  ///< 所选时间范围的接收字节，口径同 StatsEntry.TrafficIn；累计统计不含流量，为 nil
	TrafficOut *int64 `json:"traffic_out,omitempty"` ///< 所选时间范围的发送字节，nil 含义同 TrafficIn

	// 模型限制（2026-01新增）
	AllowedModels        []string `json:"allowed_models,omitempty"`         ///< 模型限制列表，空表示无限制。
	ModelRestrictionMode string   `json:"model_restriction_mode,omitempty"` ///< allow 为白名单，deny 为黑名单。

	// 渠道限制（2026-04新增）
	// AllowedChannelIDs 为限制列表：空表示无限制。
	// ChannelRestrictionMode 决定列表语义：allow=白名单，deny=黑名单。
	AllowedChannelIDs      []int64 `json:"allowed_channel_ids,omitempty"`
	ChannelRestrictionMode string  `json:"channel_restriction_mode,omitempty"` // allow|deny，空视为 allow
	PrivacyMode            string  `json:"privacy_mode"`                       ///< 为空时遵循系统隐私脱敏开关。

	// 并发限制（2026-04新增）
	RPMLimit       int `json:"rpm_limit"`       // 每分钟请求数限制，0表示无限制
	MaxConcurrency int `json:"max_concurrency"` // 最大并发请求数，0表示无限制
}

/**
 * @brief API 令牌的隐私脱敏模式。
 */
const (
	TokenPrivacyModeInherit = ""    ///< 遵循系统隐私脱敏开关。
	TokenPrivacyModeOn      = "on"  ///< 强制启用隐私脱敏。
	TokenPrivacyModeOff     = "off" ///< 强制关闭隐私脱敏。
)

/**
 * @brief 检查令牌隐私模式是否属于允许的值。
 * @param mode 待检查的隐私模式。
 * @return 模式无效时返回校验错误，否则为 nil。
 */
func ValidateTokenPrivacyMode(mode string) error {
	switch mode {
	case TokenPrivacyModeInherit, TokenPrivacyModeOn, TokenPrivacyModeOff:
		return nil
	default:
		return errors.New("privacy_mode must be empty, on, or off")
	}
}

/**
 * @brief 令牌模型限制列表的匹配模式。
 */
const (
	ModelRestrictionModeAllow = "allow" ///< 只允许列表中的模型。
	ModelRestrictionModeDeny  = "deny"  ///< 拒绝列表中的模型。
)

/**
 * @brief 规范化模型限制模式。
 * @param mode 模型限制模式，空值兼容旧令牌并默认 allow。
 * @return 规范的 allow 或 deny，模式无效时为空。
 * @return 无效模式的校验错误，否则为 nil。
 */
func NormalizeModelRestrictionMode(mode string) (string, error) {
	switch mode {
	case "", ModelRestrictionModeAllow:
		return ModelRestrictionModeAllow, nil
	case ModelRestrictionModeDeny:
		return ModelRestrictionModeDeny, nil
	default:
		return "", fmt.Errorf("model_restriction_mode must be %q or %q, got %q", ModelRestrictionModeAllow, ModelRestrictionModeDeny, mode)
	}
}

/**
 * @brief 令牌的不可变模型限制策略，零值允许所有模型。
 */
type ModelRestriction struct {
	deny  bool                ///< 列表是否为黑名单。
	names map[string]struct{} ///< 大小写归一化后的公开模型名。
}

/**
 * @brief 构建令牌的模型限制策略，供目录和代理共用。
 * @param mode 白名单或黑名单模式，空值默认白名单。
 * @param names 参与匹配的模型列表，空列表始终允许所有模型。
 * @return 模型限制策略，校验失败时返回零值。
 * @return 模式无效时返回校验错误，否则为 nil。
 */
func NewModelRestriction(mode string, names []string) (ModelRestriction, error) {
	normalizedMode, err := NormalizeModelRestrictionMode(mode)
	if err != nil {
		return ModelRestriction{}, err
	}
	if len(names) == 0 {
		return ModelRestriction{}, nil
	}
	restriction := ModelRestriction{deny: normalizedMode == ModelRestrictionModeDeny, names: make(map[string]struct{}, len(names))}
	for _, name := range names {
		restriction.names[restriction.modelKey(name)] = struct{}{}
	}
	return restriction, nil
}

/**
 * @brief 判断令牌是否配置了模型限制。
 * @return 列表非空时为 true。
 */
func (r ModelRestriction) Restricted() bool {
	return len(r.names) != 0
}

/**
 * @brief 报告策略是否包含需要屏蔽的模型。
 * @return 非空黑名单返回 true。
 */
func (r ModelRestriction) IsDenyList() bool {
	return r.deny
}

/**
 * @brief 生成大小写无关的模型匹配键。黑名单覆盖同一模型的思考后缀变体。
 * @param name 公开模型名。
 * @return 对应策略的模型匹配键。
 */
func (r ModelRestriction) modelKey(name string) string {
	if r.deny {
		name = RoutingModelName(name)
	}
	return strings.ToLower(name)
}

/**
 * @brief 以大小写无关方式匹配公开模型名。
 * @param name 已按调用协议解析的模型名。
 * @return 模型符合策略或没有限制时为 true。
 */
func (r ModelRestriction) Allows(name string) bool {
	if !r.Restricted() {
		return true
	}
	_, listed := r.names[r.modelKey(name)]
	return listed != r.deny
}

// 渠道限制模式常量
const (
	ChannelRestrictionModeAllow = "allow"
	ChannelRestrictionModeDeny  = "deny"
)

// NormalizeChannelRestrictionMode 规范化渠道限制模式。
// 空值用于兼容未显式配置的令牌，默认 allow；其他值必须是规范的 allow 或 deny。
func NormalizeChannelRestrictionMode(mode string) (string, error) {
	switch mode {
	case "", ChannelRestrictionModeAllow:
		return ChannelRestrictionModeAllow, nil
	case ChannelRestrictionModeDeny:
		return ChannelRestrictionModeDeny, nil
	default:
		return "", fmt.Errorf(
			"channel_restriction_mode must be %q or %q, got %q",
			ChannelRestrictionModeAllow,
			ChannelRestrictionModeDeny,
			mode,
		)
	}
}

// ChannelRestriction 是经过校验的渠道访问策略。
// ids 不导出，构造后只能通过 Allows 查询，避免调用方各自实现 allow/deny 极性。
type ChannelRestriction struct {
	deny bool
	ids  map[int64]struct{}
}

// NewChannelRestriction 构造经过校验的渠道访问策略。
func NewChannelRestriction(mode string, channelIDs []int64) (ChannelRestriction, error) {
	normalizedMode, err := NormalizeChannelRestrictionMode(mode)
	if err != nil {
		return ChannelRestriction{}, err
	}

	ids := make(map[int64]struct{}, len(channelIDs))
	for _, channelID := range channelIDs {
		ids[channelID] = struct{}{}
	}

	return ChannelRestriction{
		deny: normalizedMode == ChannelRestrictionModeDeny,
		ids:  ids,
	}, nil
}

// Restricted 报告该策略是否配置了渠道列表。空列表始终表示无限制。
func (r ChannelRestriction) Restricted() bool {
	return len(r.ids) > 0
}

// Allows 判断渠道是否符合该策略。
func (r ChannelRestriction) Allows(channelID int64) bool {
	if !r.Restricted() {
		return true
	}
	_, listed := r.ids[channelID]
	if r.deny {
		return !listed
	}
	return listed
}

// ChannelRestriction 返回令牌的经过校验的渠道访问策略。
func (t *AuthToken) ChannelRestriction() (ChannelRestriction, error) {
	return NewChannelRestriction(t.ChannelRestrictionMode, t.AllowedChannelIDs)
}

// AuthTokenRangeStats 某个时间范围内的token统计（从logs表聚合，2025-12新增）
type AuthTokenRangeStats struct {
	SuccessCount         int64   `json:"success_count"`          // 成功次数
	FailureCount         int64   `json:"failure_count"`          // 失败次数
	PromptTokens         int64   `json:"prompt_tokens"`          // 输入Token总数
	CompletionTokens     int64   `json:"completion_tokens"`      // 输出Token总数
	CacheReadTokens      int64   `json:"cache_read_tokens"`      // 缓存读Token总数
	CacheCreationTokens  int64   `json:"cache_creation_tokens"`  // 缓存写Token总数
	TotalCost            float64 `json:"total_cost"`             // 标准成本(美元)
	EffectiveCost        float64 `json:"effective_cost"`         // 倍率后成本(美元)
	StreamAvgTTFB        float64 `json:"stream_avg_ttfb"`        // 成功流式请求平均首字节时间
	AvgDuration          float64 `json:"avg_duration"`           // 成功请求平均耗时
	StreamCount          int64   `json:"stream_count"`           // 首字节样本数
	DurationCount        int64   `json:"duration_count"`         // 耗时样本数
	SpeedOutputTokens    int64   `json:"speed_output_tokens"`    // 输出速度分子：有输出的成功请求的输出Token
	SpeedDurationSeconds float64 `json:"speed_duration_seconds"` // 输出速度分母：同批请求的生成耗时(秒)
	TrafficIn            *int64  `json:"traffic_in,omitempty"`   ///< 接收字节，口径同 StatsEntry.TrafficIn；nil 表示没有计量过的日志
	TrafficOut           *int64  `json:"traffic_out,omitempty"`  ///< 发送字节，口径同 StatsEntry.TrafficOut；nil 含义同 TrafficIn
	// RPM统计（2025-12新增）
	PeakRPM   float64 `json:"peak_rpm"`   // 峰值RPM（每分钟最大请求数）
	AvgRPM    float64 `json:"avg_rpm"`    // 平均RPM
	RecentRPM float64 `json:"recent_rpm"` // 最近一分钟RPM（仅本日有效）
}

// HashToken 计算令牌的SHA256哈希值
// 用于安全存储令牌到数据库
func HashToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

// IsExpired 检查令牌是否已过期
func (t *AuthToken) IsExpired() bool {
	if t.ExpiresAt == nil || *t.ExpiresAt == 0 {
		return false
	}
	return time.Now().UnixMilli() > *t.ExpiresAt
}

// IsValid 检查令牌是否有效(启用且未过期)
func (t *AuthToken) IsValid() bool {
	return t.IsActive && !t.IsExpired()
}

// MaskToken 脱敏显示令牌(仅显示前4后4字符)
// 例如: "sk-ant-1234567890abcdef" -> "sk-a****cdef"
func MaskToken(token string) string {
	if len(token) <= 8 {
		return "****"
	}
	return token[:4] + "****" + token[len(token)-4:]
}

// UpdateLastUsed 更新最后使用时间为当前时间
func (t *AuthToken) UpdateLastUsed() {
	now := time.Now().UnixMilli()
	if t.LastUsedAt != nil && now <= *t.LastUsedAt {
		now = *t.LastUsedAt + 1
	}
	t.LastUsedAt = &now
}

// TokenStatsOutcome 决定一次请求计入令牌的哪个计数器。
// token 与费用按调用方传入值累加，与归属无关：是否计费由调用方判定，不计费时传 0。
type TokenStatsOutcome uint8

// TokenStatsOutcome 取值。
const (
	TokenStatsSuccess TokenStatsOutcome = iota
	TokenStatsFailure
	// TokenStatsCanceled 客户端取消（499）：不计成功/失败次数与耗时，与 logs 聚合排除 499 一致；
	// 已提交后才取消的流仍要累加上游已收费的用量。
	TokenStatsCanceled
)

// AuthTokenCostPeriodStarts 返回服务器本地日历日/自然月的周期起点（Unix 毫秒）。
func AuthTokenCostPeriodStarts(now time.Time) (dayStartMs, monthStartMs int64) {
	loc := now.Location()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)
	return dayStart.UnixMilli(), monthStart.UnixMilli()
}

func usdToLimitMicroUSD(usd float64) int64 {
	if usd <= 0 {
		return 0
	}
	return util.USDToMicroUSD(usd)
}

// CostUsedUSD 返回已消耗费用（美元）
func (t *AuthToken) CostUsedUSD() float64 {
	return util.MicroUSDToUSD(t.CostUsedMicroUSD)
}

// CostLimitUSD 返回总限额（美元）
func (t *AuthToken) CostLimitUSD() float64 {
	return util.MicroUSDToUSD(t.CostLimitMicroUSD)
}

// CostDailyUsedUSD 返回当日已消耗费用（美元，未按当前周期校正）
func (t *AuthToken) CostDailyUsedUSD() float64 {
	return util.MicroUSDToUSD(t.CostDailyUsedMicroUSD)
}

// CostDailyLimitUSD 返回日限额（美元）
func (t *AuthToken) CostDailyLimitUSD() float64 {
	return util.MicroUSDToUSD(t.CostDailyLimitMicroUSD)
}

// CostMonthlyUsedUSD 返回当月已消耗费用（美元，未按当前周期校正）
func (t *AuthToken) CostMonthlyUsedUSD() float64 {
	return util.MicroUSDToUSD(t.CostMonthlyUsedMicroUSD)
}

// CostMonthlyLimitUSD 返回月限额（美元）
func (t *AuthToken) CostMonthlyLimitUSD() float64 {
	return util.MicroUSDToUSD(t.CostMonthlyLimitMicroUSD)
}

// SetCostLimitUSD 设置总限额（从美元转换为微美元）
func (t *AuthToken) SetCostLimitUSD(usd float64) {
	t.CostLimitMicroUSD = usdToLimitMicroUSD(usd)
}

// SetCostDailyLimitUSD 设置日限额（从美元转换为微美元）
func (t *AuthToken) SetCostDailyLimitUSD(usd float64) {
	t.CostDailyLimitMicroUSD = usdToLimitMicroUSD(usd)
}

// SetCostMonthlyLimitUSD 设置月限额（从美元转换为微美元）
func (t *AuthToken) SetCostMonthlyLimitUSD(usd float64) {
	t.CostMonthlyLimitMicroUSD = usdToLimitMicroUSD(usd)
}

// HasCostLimit 报告令牌是否启用了任一费用限额。
func (t *AuthToken) HasCostLimit() bool {
	return t.CostLimitMicroUSD > 0 || t.CostDailyLimitMicroUSD > 0 || t.CostMonthlyLimitMicroUSD > 0
}

// CurrentPeriodCostUsed 返回按当前本地日/月校正后的窗口用量；周期不一致视为 0。
func (t *AuthToken) CurrentPeriodCostUsed(now time.Time) (dailyUsed, monthlyUsed int64) {
	dayStart, monthStart := AuthTokenCostPeriodStarts(now)
	if t.CostDailyPeriodStart == dayStart {
		dailyUsed = t.CostDailyUsedMicroUSD
	}
	if t.CostMonthlyPeriodStart == monthStart {
		monthlyUsed = t.CostMonthlyUsedMicroUSD
	}
	return dailyUsed, monthlyUsed
}

// ValidateUsageLimits enforces invariants that keep limit checks bounded.
func (t *AuthToken) ValidateUsageLimits() error {
	if t.CostLimitMicroUSD < 0 {
		return errors.New("cost_limit_usd must be >= 0")
	}
	if t.CostDailyLimitMicroUSD < 0 {
		return errors.New("cost_daily_limit_usd must be >= 0")
	}
	if t.CostMonthlyLimitMicroUSD < 0 {
		return errors.New("cost_monthly_limit_usd must be >= 0")
	}
	if t.RPMLimit < 0 {
		return errors.New("rpm_limit must be >= 0")
	}
	if t.MaxConcurrency < 0 {
		return errors.New("max_concurrency must be >= 0")
	}
	if t.HasCostLimit() && t.MaxConcurrency <= 0 {
		return errors.New("cost-limited auth token requires max_concurrency > 0")
	}
	return nil
}

/**
 * @brief 令牌响应的字段契约，费用以美元表示。
 */
type authTokenJSON struct {
	ID                       int64     `json:"id"`
	Token                    string    `json:"token"`
	Description              string    `json:"description"`
	CreatedAt                time.Time `json:"created_at"`
	ExpiresAt                *int64    `json:"expires_at,omitempty"`
	LastUsedAt               *int64    `json:"last_used_at,omitempty"`
	IsActive                 bool      `json:"is_active"`
	SuccessCount             int64     `json:"success_count"`
	FailureCount             int64     `json:"failure_count"`
	StreamAvgTTFB            float64   `json:"stream_avg_ttfb"`
	AvgDuration              float64   `json:"avg_duration"`
	StreamCount              int64     `json:"stream_count"`
	DurationCount            int64     `json:"duration_count"`
	SpeedOutputTokens        int64     `json:"speed_output_tokens"`
	SpeedDurationSeconds     float64   `json:"speed_duration_seconds"`
	PromptTokensTotal        int64     `json:"prompt_tokens_total"`
	CompletionTokensTotal    int64     `json:"completion_tokens_total"`
	CacheReadTokensTotal     int64     `json:"cache_read_tokens_total"`
	CacheCreationTokensTotal int64     `json:"cache_creation_tokens_total"`
	TotalCostUSD             float64   `json:"total_cost_usd"`
	EffectiveCostUSD         float64   `json:"effective_cost_usd"`
	CostUsedUSD              float64   `json:"cost_used_usd"`
	CostLimitUSD             float64   `json:"cost_limit_usd"`
	CostDailyUsedUSD         float64   `json:"cost_daily_used_usd"`
	CostDailyLimitUSD        float64   `json:"cost_daily_limit_usd"`
	CostMonthlyUsedUSD       float64   `json:"cost_monthly_used_usd"`
	CostMonthlyLimitUSD      float64   `json:"cost_monthly_limit_usd"`
	PeakRPM                  float64   `json:"peak_rpm,omitempty"`
	AvgRPM                   float64   `json:"avg_rpm,omitempty"`
	RecentRPM                float64   `json:"recent_rpm,omitempty"`
	TrafficIn                *int64    `json:"traffic_in,omitempty"`     ///< 接收字节，缺省表示范围内没有计量过的日志。
	TrafficOut               *int64    `json:"traffic_out,omitempty"`    ///< 发送字节，缺省含义同 TrafficIn。
	AllowedModels            []string  `json:"allowed_models,omitempty"` ///< 令牌模型限制列表。
	ModelRestrictionMode     string    `json:"model_restriction_mode"`   ///< 限制列表的模式，始终返回 allow 或 deny。
	AllowedChannelIDs        []int64   `json:"allowed_channel_ids,omitempty"`
	ChannelRestrictionMode   string    `json:"channel_restriction_mode,omitempty"`
	PrivacyMode              string    `json:"privacy_mode"` ///< 为空时遵循系统设置。
	RPMLimit                 int       `json:"rpm_limit"`
	MaxConcurrency           int       `json:"max_concurrency"`
}

/**
 * @brief 将令牌配置与用量序列化，微美元转换为美元，限制模式填入规范值。
 * @return 令牌响应 JSON，失败时为 nil。
 * @return 模式无效或序列化失败时返回错误，否则为 nil。
 */
func (t AuthToken) MarshalJSON() ([]byte, error) {
	modelRestrictionMode, err := NormalizeModelRestrictionMode(t.ModelRestrictionMode)
	if err != nil {
		return nil, err
	}
	channelRestrictionMode, err := NormalizeChannelRestrictionMode(t.ChannelRestrictionMode)
	if err != nil {
		return nil, err
	}

	dailyUsed, monthlyUsed := t.CurrentPeriodCostUsed(time.Now())
	return json.Marshal(authTokenJSON{
		ID:                       t.ID,
		Token:                    t.Token,
		Description:              t.Description,
		CreatedAt:                t.CreatedAt,
		ExpiresAt:                t.ExpiresAt,
		LastUsedAt:               t.LastUsedAt,
		IsActive:                 t.IsActive,
		SuccessCount:             t.SuccessCount,
		FailureCount:             t.FailureCount,
		StreamAvgTTFB:            t.StreamAvgTTFB,
		AvgDuration:              t.AvgDuration,
		StreamCount:              t.StreamCount,
		DurationCount:            t.DurationCount,
		SpeedOutputTokens:        t.SpeedOutputTokens,
		SpeedDurationSeconds:     t.SpeedDurationSeconds,
		PromptTokensTotal:        t.PromptTokensTotal,
		CompletionTokensTotal:    t.CompletionTokensTotal,
		CacheReadTokensTotal:     t.CacheReadTokensTotal,
		CacheCreationTokensTotal: t.CacheCreationTokensTotal,
		TotalCostUSD:             t.TotalCostUSD,
		EffectiveCostUSD:         t.EffectiveCostUSD,
		CostUsedUSD:              t.CostUsedUSD(),
		CostLimitUSD:             t.CostLimitUSD(),
		CostDailyUsedUSD:         util.MicroUSDToUSD(dailyUsed),
		CostDailyLimitUSD:        t.CostDailyLimitUSD(),
		CostMonthlyUsedUSD:       util.MicroUSDToUSD(monthlyUsed),
		CostMonthlyLimitUSD:      t.CostMonthlyLimitUSD(),
		PeakRPM:                  t.PeakRPM,
		AvgRPM:                   t.AvgRPM,
		RecentRPM:                t.RecentRPM,
		TrafficIn:                t.TrafficIn,
		TrafficOut:               t.TrafficOut,
		AllowedModels:            t.AllowedModels,
		ModelRestrictionMode:     modelRestrictionMode,
		AllowedChannelIDs:        t.AllowedChannelIDs,
		ChannelRestrictionMode:   channelRestrictionMode,
		PrivacyMode:              t.PrivacyMode,
		RPMLimit:                 t.RPMLimit,
		MaxConcurrency:           t.MaxConcurrency,
	})
}
