package model

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"ccLoad/internal/util"
)

/**
 * @brief 按 ID 读取的渠道不存在。
 */
var ErrChannelNotFound = errors.New("not found")

/**
 * @brief 渠道或 Key 编辑状态已变化，拒绝按旧快照保存。
 */
var ErrChannelEditConflict = errors.New("channel edit conflict")

/**
 * @brief 新建渠道未指定检测间隔时使用的分钟数。
 */
const DefaultReachabilityIntervalMinutes = 300

/**
 * @brief 校验渠道连通性检测的开关和间隔。
 * @param authType 已归一化的渠道认证类型。
 * @param enabled 是否启用检测。
 * @param minutes 两次计划检测间隔的分钟数。
 * @return 启用时认证类型不受支持或分钟数不在 1–1440 内则返回错误。
 */
func ValidateReachabilitySettings(authType string, enabled bool, minutes int) error {
	if enabled && authType != AuthTypeAPIKey {
		return errors.New("reachability_enabled is only supported for api_key channels")
	}
	if minutes < 1 || minutes > 1440 {
		return errors.New("reachability_interval_minutes must be an integer between 1 and 1440")
	}
	return nil
}

/**
 * @brief Accio 账号额度窗口在模型冷却表中的保留键；普通模型名禁止换行。
 */
const AccioQuotaWindowModel = "\n"

/**
 * @brief 定义渠道认证机制与协议转换模式。
 */
const (
	AuthTypeAPIKey           = "api_key"
	AuthTypeCodexOAuth       = "codex_oauth"
	AuthTypeAntigravityOAuth = "antigravity_oauth"
	AuthTypeXAIOAuth         = "xai_oauth"
	AuthTypeAnthropicOAuth   = "anthropic_oauth"
	AuthTypeZAIOAuth         = "zai_oauth"
	AuthTypeCursorOAuth      = "cursor_oauth"
	AuthTypeCodeBuddyOAuth   = "codebuddy_oauth"
	AuthTypeLoomySession     = "loomy_session" ///< Loomy 会话认证，无已知续期接口。
	AuthTypeQoderOAuth       = "qoder_oauth"
	AuthTypeAccioOAuth       = "accio_oauth"
	// AuthTypeVertexOAuth authenticates Vertex AI with a Google service account.
	AuthTypeVertexOAuth = "vertex_oauth"
	// AuthTypeSystemOne is a decision-only channel authenticated by API keys.
	AuthTypeSystemOne = "system_one"

	// ProtocolTransformModeAuto tries the client protocol first, then falls back through
	// Anthropic, OpenAI, Codex, Gemini while skipping the native protocol already attempted.
	ProtocolTransformModeAuto = "auto"
	// ProtocolTransformModeUpstream always forwards the client protocol natively.
	ProtocolTransformModeUpstream = "upstream"
	// ProtocolTransformModeLocal translates to URL-declared protocols or the local fallback order.
	ProtocolTransformModeLocal = "local"
	// ExactUpstreamURLMarker marks a configured channel URL as the exact upstream request URL.
	ExactUpstreamURLMarker = "#"
)

/**
 * @brief 归一渠道认证类型并拒绝未登记的机制。
 * @param value 待归一的认证类型文本。
 * @return 返回去空白和小写后的已知类型；空输入采用 api_key，未知类型返回空字符串。
 */
func NormalizeAuthType(value string) string {
	switch strings.TrimSpace(strings.ToLower(value)) {
	case "", AuthTypeAPIKey:
		return AuthTypeAPIKey
	case AuthTypeCodexOAuth:
		return AuthTypeCodexOAuth
	case AuthTypeAntigravityOAuth:
		return AuthTypeAntigravityOAuth
	case AuthTypeXAIOAuth:
		return AuthTypeXAIOAuth
	case AuthTypeAnthropicOAuth:
		return AuthTypeAnthropicOAuth
	case AuthTypeZAIOAuth:
		return AuthTypeZAIOAuth
	case AuthTypeCursorOAuth:
		return AuthTypeCursorOAuth
	case AuthTypeAccioOAuth:
		return AuthTypeAccioOAuth
	case AuthTypeQoderOAuth:
		return AuthTypeQoderOAuth
	case AuthTypeCodeBuddyOAuth:
		return AuthTypeCodeBuddyOAuth
	case AuthTypeLoomySession:
		return AuthTypeLoomySession
	case AuthTypeVertexOAuth:
		return AuthTypeVertexOAuth
	case AuthTypeSystemOne:
		return AuthTypeSystemOne
	default:
		return ""
	}
}

// UsesAPIKeyCredentials reports whether the auth type stores credentials as
// api_keys rows rather than one channel-level OAuth credential.
func UsesAPIKeyCredentials(authType string) bool {
	switch NormalizeAuthType(authType) {
	case AuthTypeAPIKey, AuthTypeSystemOne:
		return true
	default:
		return false
	}
}

// TracksQuotaCost 报告该认证方式是否按令牌窗口累计标准成本。
//
// 唯一真值表：凭证层（决定是否解码/写回 quota_cost_usage）与存储层（决定事务里
// 是否对账日志成本）必须读同一份。两边各写一份 switch 的话，新增提供商漏改任一
// 侧都不会报错，只会让管理端的标准成本静默变成 0。
func TracksQuotaCost(authType string) bool {
	switch NormalizeAuthType(authType) {
	case AuthTypeCodexOAuth, AuthTypeAnthropicOAuth, AuthTypeAntigravityOAuth, AuthTypeXAIOAuth:
		return true
	default:
		return false
	}
}

// CountsTowardQuotaWindows 判断日志的标准成本是否进入周期额度账本。
func CountsTowardQuotaWindows(authType string, cost float64, codexHasCredits bool) bool {
	normalized := NormalizeAuthType(authType)
	return TracksQuotaCost(normalized) && cost > 0 &&
		(!codexHasCredits || normalized != AuthTypeCodexOAuth)
}

/**
 * @brief 判断渠道是否使用 Loomy 短信会话认证。
 * @return 非 nil 配置且归一认证类型为 loomy_session 时返回 true，否则返回 false。
 */
func (c *Config) UsesLoomySession() bool {
	return c != nil && c.GetAuthType() == AuthTypeLoomySession
}

// UsesAccioOAuth reports whether this channel uses Accio credentials.
func (c *Config) UsesAccioOAuth() bool { return c != nil && c.GetAuthType() == AuthTypeAccioOAuth }

// UsesQoderOAuth reports whether this channel uses Qoder credentials.
func (c *Config) UsesQoderOAuth() bool {
	return c != nil && c.GetAuthType() == AuthTypeQoderOAuth
}

// UsesCodeBuddyOAuth reports whether this channel uses CodeBuddy credentials.
func (c *Config) UsesCodeBuddyOAuth() bool {
	return c != nil && c.GetAuthType() == AuthTypeCodeBuddyOAuth
}

// NormalizeProtocolTransformMode normalizes persisted/admin values.
// Empty means the current default policy: automatic negotiation.
func NormalizeProtocolTransformMode(value string) string {
	switch strings.TrimSpace(strings.ToLower(value)) {
	case "", ProtocolTransformModeAuto:
		return ProtocolTransformModeAuto
	case ProtocolTransformModeUpstream:
		return ProtocolTransformModeUpstream
	case ProtocolTransformModeLocal:
		return ProtocolTransformModeLocal
	default:
		return ""
	}
}

// HasExactUpstreamURLMarker reports whether raw ends with the exact upstream URL marker.
func HasExactUpstreamURLMarker(raw string) bool {
	return strings.HasSuffix(strings.TrimSpace(raw), ExactUpstreamURLMarker)
}

// StripExactUpstreamURLMarker trims spaces and removes the exact upstream URL marker when present.
func StripExactUpstreamURLMarker(raw string) string {
	return strings.TrimSuffix(strings.TrimSpace(raw), ExactUpstreamURLMarker)
}

var supportedURLProtocols = map[string]struct{}{
	"anthropic": {},
	"codex":     {},
	"openai":    {},
	"gemini":    {},
}

// ChannelURL is one configured upstream endpoint. Protocols is the ordered list
// of wire protocols accepted by this endpoint; an empty list means automatic detection.
type ChannelURL struct {
	URL       string   `json:"url"`
	Exact     bool     `json:"exact,omitempty"`
	Protocols []string `json:"protocols,omitempty"`
}

// ChannelURLs is the persisted ordered URL configuration.
type ChannelURLs []ChannelURL

// UsesAutomaticProtocolDetection reports whether runtime capability learning owns
// protocol selection for this URL.
func (u ChannelURL) UsesAutomaticProtocolDetection() bool {
	return len(u.Protocols) == 0
}

// SupportsProtocol reports whether this URL can accept protocol. URLs without an
// explicit declaration remain eligible for automatic detection.
func (u ChannelURL) SupportsProtocol(value string) bool {
	if u.UsesAutomaticProtocolDetection() {
		return true
	}
	value = strings.ToLower(strings.TrimSpace(value))
	return slices.Contains(u.Protocols, value)
}

// RuntimeURL returns the existing forwarding key used by URL selection and exact
// URL handling. The marker is derived at runtime and is never persisted.
func (u ChannelURL) RuntimeURL() string {
	if u.Exact {
		return u.URL + ExactUpstreamURLMarker
	}
	return u.URL
}

// Normalize validates and canonicalizes URL entries in place.
func (urls *ChannelURLs) Normalize() error {
	if urls == nil {
		return errors.New("urls cannot be nil")
	}
	if len(*urls) == 0 {
		return errors.New("urls cannot be empty")
	}
	seenURLs := make(map[string]int, len(*urls))
	for i := range *urls {
		entry := &(*urls)[i]
		entry.URL = strings.TrimSpace(entry.URL)
		if entry.URL == "" {
			return fmt.Errorf("urls[%d].url cannot be empty", i)
		}
		if strings.HasSuffix(entry.URL, ExactUpstreamURLMarker) {
			return fmt.Errorf("urls[%d].url must not contain exact marker", i)
		}

		selected := make(map[string]struct{}, len(entry.Protocols))
		normalized := make([]string, 0, len(entry.Protocols))
		for _, rawProtocol := range entry.Protocols {
			value := strings.ToLower(strings.TrimSpace(rawProtocol))
			if _, ok := supportedURLProtocols[value]; !ok {
				return fmt.Errorf("urls[%d].protocols contains unsupported protocol %q", i, rawProtocol)
			}
			if _, exists := selected[value]; exists {
				continue
			}
			selected[value] = struct{}{}
			normalized = append(normalized, value)
		}
		entry.Protocols = normalized
		if len(entry.Protocols) == 0 {
			entry.Protocols = nil
		}

		runtimeURL := entry.RuntimeURL()
		if previous, ok := seenURLs[runtimeURL]; ok {
			return fmt.Errorf("urls[%d] duplicates urls[%d]", i, previous)
		}
		seenURLs[runtimeURL] = i
	}
	return nil
}

// ValidateForAuthType rejects chat protocol declarations on System One channels,
// whose native decision API is never negotiated or converted.
func (urls ChannelURLs) ValidateForAuthType(authType string) error {
	if NormalizeAuthType(authType) != AuthTypeSystemOne {
		return nil
	}
	for i, entry := range urls {
		if len(entry.Protocols) != 0 {
			return fmt.Errorf("urls[%d]: System One channels cannot declare URL protocols", i)
		}
	}
	return nil
}

// IsSystemOne reports whether the channel is dedicated to decision requests.
func (c *Config) IsSystemOne() bool {
	return c != nil && c.GetAuthType() == AuthTypeSystemOne
}

// Clone returns a deep copy of URL configuration.
func (urls ChannelURLs) Clone() ChannelURLs {
	if urls == nil {
		return nil
	}
	clone := make(ChannelURLs, len(urls))
	for i := range urls {
		clone[i] = urls[i]
		clone[i].Protocols = append([]string(nil), urls[i].Protocols...)
	}
	return clone
}

// Value serializes ChannelURLs for the channels.url TEXT column.
func (urls ChannelURLs) Value() (driver.Value, error) {
	clone := urls.Clone()
	if err := clone.Normalize(); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(clone)
	if err != nil {
		return nil, fmt.Errorf("marshal channel urls: %w", err)
	}
	return string(encoded), nil
}

// Scan decodes the structured channels.url column.
func (urls *ChannelURLs) Scan(src any) error {
	var raw []byte
	switch value := src.(type) {
	case string:
		raw = []byte(value)
	case []byte:
		raw = value
	default:
		return fmt.Errorf("scan channel urls from %T", src)
	}
	if err := json.Unmarshal(raw, urls); err != nil {
		return fmt.Errorf("decode structured channel urls: %w", err)
	}
	if err := urls.Normalize(); err != nil {
		return fmt.Errorf("normalize structured channel urls: %w", err)
	}
	return nil
}

// ModelEntry 模型配置条目
type ModelEntry struct {
	Model         string `json:"model"`                    // 模型名称
	RedirectModel string `json:"redirect_model,omitempty"` // 重定向目标模型（空表示不重定向）
	Disabled      bool   `json:"disabled,omitempty"`       // 是否停用该渠道的此模型
	// Pricing 是该渠道此模型的价格，整份替换系统目录与全局自定义价格；nil 表示沿用全局价格。
	Pricing *util.CustomModelPrice `json:"pricing,omitempty"`
}

// ModelEntryIdentity identifies one configured upstream target within a request-model group.
type ModelEntryIdentity struct {
	Model  string
	Target string
}

// Identity normalizes the request model and effective upstream target for deduplication.
func (e ModelEntry) Identity() ModelEntryIdentity {
	target := e.RedirectModel
	if target == "" {
		target = e.Model
	}
	return ModelEntryIdentity{Model: strings.ToLower(e.Model), Target: strings.ToLower(RoutingModelName(target))}
}

// ErrInvalidModelEntries 标记模型行校验失败，管理接口据此返回 400 而非 500。
var ErrInvalidModelEntries = errors.New("invalid model entries")

// ValidateModelEntries validates one channel's complete model list and returns
// normalized copies. A request model may have several distinct upstream targets.
func ValidateModelEntries(entries []ModelEntry) ([]ModelEntry, error) {
	result := CloneModelEntries(entries)
	spelling := make(map[string]string, len(result))
	targets := make(map[string]map[string]struct{}, len(result))
	for i := range result {
		entry := &result[i]
		if err := entry.Validate(); err != nil {
			return nil, fmt.Errorf("%w: models[%d]: %w", ErrInvalidModelEntries, i, err)
		}
		group := strings.ToLower(entry.Model)
		if original, ok := spelling[group]; ok && original != entry.Model {
			return nil, fmt.Errorf("%w: models[%d]: duplicate model %q differs in case from %q", ErrInvalidModelEntries, i, entry.Model, original)
		}
		spelling[group] = entry.Model
		if entry.RedirectModel == entry.Model {
			entry.RedirectModel = ""
		}
		identity := entry.Identity()
		if targets[group] == nil {
			targets[group] = make(map[string]struct{})
		}
		if _, exists := targets[group][identity.Target]; exists {
			return nil, fmt.Errorf("%w: models[%d]: duplicate model target %q for %q", ErrInvalidModelEntries, i, entry.RedirectModel, entry.Model)
		}
		if len(targets[group]) > 0 && RoutingModelName(entry.Model) != entry.Model {
			return nil, fmt.Errorf("%w: models[%d]: model %q cannot have multiple rows", ErrInvalidModelEntries, i, entry.Model)
		}
		targets[group][identity.Target] = struct{}{}
	}
	return result, nil
}

// Equal compares every persisted field, including pricing values.
func (e ModelEntry) Equal(other ModelEntry) bool {
	return e.Model == other.Model &&
		e.RedirectModel == other.RedirectModel &&
		e.Disabled == other.Disabled &&
		e.Pricing.Equal(other.Pricing)
}

// CarryModelPricing 返回 next 的副本，未携带价格的条目沿用 previous 中同身份行的价格。
// 用于模型列表整体替换（批量导入、上游刷新），这些入口不表达价格，不能顺手清掉已配置的渠道价格。
func CarryModelPricing(previous, next []ModelEntry) []ModelEntry {
	pricingByModel := make(map[ModelEntryIdentity]*util.CustomModelPrice, len(previous))
	for _, entry := range previous {
		if entry.Pricing != nil {
			pricingByModel[entry.Identity()] = entry.Pricing
		}
	}
	result := append([]ModelEntry(nil), next...)
	for i := range result {
		if result[i].Pricing == nil {
			result[i].Pricing = pricingByModel[result[i].Identity()]
		}
	}
	return result
}

// CloneModelEntries returns a deep copy, including pricing pointers.
func CloneModelEntries(entries []ModelEntry) []ModelEntry {
	if entries == nil {
		return nil
	}
	cloned := make([]ModelEntry, len(entries))
	for i, entry := range entries {
		entry.Pricing = entry.Pricing.Clone()
		cloned[i] = entry
	}
	return cloned
}

const (
	// ModelImportModeAppend 保留原有模型并追加新模型。
	ModelImportModeAppend = "append"
	// ModelImportModeReplace 用导入模型完全替换原有模型。
	ModelImportModeReplace = "replace"
)

// BatchConfigPatch 只修改显式提供的渠道字段。
// ModelImportMode 为空时不修改模型；非空时 ModelEntries 必须至少包含一个条目。
type BatchConfigPatch struct {
	Priority              *int
	Weight                *int ///< 渠道权重，0 为自动；范围 0..MaxRoutingWeight
	CostMultiplier        *float64
	DailyCostLimit        *float64
	RPMLimit              *int
	MaxConcurrency        *int
	ProtocolTransformMode *string
	// ProxyURL 由调用方校验；空串表示改为直连。
	ProxyURL        *string
	ModelEntries    []ModelEntry
	ModelImportMode string
}

// BatchConfigPatchResult 汇总一次原子批量更新的结果。
type BatchConfigPatchResult struct {
	Updated   int
	Unchanged int
	NotFound  []int64
}

// BatchModelDeleteOperation 描述一个渠道需要删除的模型集合。
type BatchModelDeleteOperation struct {
	ChannelID int64
	Models    []string
}

// BatchModelDeleteResult 汇总一次批量模型删除的结果。
type BatchModelDeleteResult struct {
	Updated   int
	Unchanged int
	NotFound  []int64
}

// Normalize validates a batch patch and returns an independent normalized copy.
func (p BatchConfigPatch) Normalize() (BatchConfigPatch, error) {
	if p.Priority == nil && p.Weight == nil && p.CostMultiplier == nil && p.DailyCostLimit == nil && p.RPMLimit == nil && p.MaxConcurrency == nil &&
		p.ProtocolTransformMode == nil && p.ProxyURL == nil && p.ModelImportMode == "" && p.ModelEntries == nil {
		return BatchConfigPatch{}, errors.New("batch config patch cannot be empty")
	}
	if p.Priority != nil {
		value := *p.Priority
		p.Priority = &value
	}
	if p.Weight != nil {
		value := *p.Weight
		if value < 0 || value > MaxRoutingWeight {
			return BatchConfigPatch{}, fmt.Errorf("weight must be between 0 and %d (got %d)", MaxRoutingWeight, value)
		}
		p.Weight = &value
	}
	if p.CostMultiplier != nil {
		value := *p.CostMultiplier
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return BatchConfigPatch{}, fmt.Errorf("cost_multiplier must be a finite number >= 0 (got %v)", value)
		}
		p.CostMultiplier = &value
	}
	if p.DailyCostLimit != nil {
		value := *p.DailyCostLimit
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return BatchConfigPatch{}, fmt.Errorf("daily_cost_limit must be a finite number >= 0 (got %v)", value)
		}
		p.DailyCostLimit = &value
	}
	if p.RPMLimit != nil {
		value := *p.RPMLimit
		if value < 0 {
			return BatchConfigPatch{}, fmt.Errorf("rpm_limit must be >= 0 (got %d)", value)
		}
		p.RPMLimit = &value
	}
	if p.MaxConcurrency != nil {
		value := *p.MaxConcurrency
		if value < 0 {
			return BatchConfigPatch{}, fmt.Errorf("max_concurrency must be >= 0 (got %d)", value)
		}
		p.MaxConcurrency = &value
	}
	if p.ProtocolTransformMode != nil {
		rawMode := strings.TrimSpace(*p.ProtocolTransformMode)
		mode := NormalizeProtocolTransformMode(rawMode)
		if rawMode == "" || mode == "" {
			return BatchConfigPatch{}, fmt.Errorf("invalid protocol_transform_mode %q", *p.ProtocolTransformMode)
		}
		p.ProtocolTransformMode = &mode
	}
	if p.ProxyURL != nil {
		value := strings.TrimSpace(*p.ProxyURL)
		p.ProxyURL = &value
	}

	p.ModelImportMode = strings.ToLower(strings.TrimSpace(p.ModelImportMode))
	if p.ModelImportMode == "" {
		if p.ModelEntries != nil {
			return BatchConfigPatch{}, errors.New("model_import_mode is required when models are provided")
		}
		return p, nil
	}
	if p.ModelImportMode != ModelImportModeAppend && p.ModelImportMode != ModelImportModeReplace {
		return BatchConfigPatch{}, fmt.Errorf("invalid model_import_mode %q", p.ModelImportMode)
	}
	if len(p.ModelEntries) == 0 {
		return BatchConfigPatch{}, errors.New("models cannot be empty")
	}

	normalizedModels, err := ValidateModelEntries(p.ModelEntries)
	if err != nil {
		return BatchConfigPatch{}, err
	}
	p.ModelEntries = normalizedModels
	return p, nil
}

// Validate 验证并规范化模型条目
// 返回 error 如果验证失败，否则返回 nil
// 副作用：会 trim 空白字符并写回 Model 和 RedirectModel 字段
func (e *ModelEntry) Validate() error {
	e.Model = strings.TrimSpace(e.Model)
	if e.Model == "" {
		return errors.New("model cannot be empty")
	}
	if e.Model == "*" {
		return errors.New("wildcard model is not supported")
	}
	if strings.ContainsAny(e.Model, "\x00\r\n") {
		return errors.New("model contains illegal characters")
	}

	e.RedirectModel = strings.TrimSpace(e.RedirectModel)
	if strings.ContainsAny(e.RedirectModel, "\x00\r\n") {
		return errors.New("redirect_model contains illegal characters")
	}
	if e.Pricing.IsEmpty() {
		e.Pricing = nil
		return nil
	}
	if _, err := e.Pricing.ModelPricing(); err != nil {
		return fmt.Errorf("pricing: %w", err)
	}
	return nil
}

// 自定义请求规则动作常量
const (
	RuleActionRemove   = "remove"
	RuleActionOverride = "override"
	RuleActionAppend   = "append"
)

// CustomHeaderRule 单条自定义 HTTP 请求头规则
type CustomHeaderRule struct {
	Action string `json:"action"`          // remove | override | append
	Name   string `json:"name"`            // header 名，保持原大小写
	Value  string `json:"value,omitempty"` // remove 时忽略
}

// CustomBodyRule 单条自定义 JSON 请求体规则
type CustomBodyRule struct {
	Action string          `json:"action"`          // remove | override
	Path   string          `json:"path"`            // 点分路径，支持整数数组索引
	Value  json.RawMessage `json:"value,omitempty"` // remove 时忽略；任意 JSON 字面量
}

// CustomRequestRules 渠道级自定义请求改写规则集
type CustomRequestRules struct {
	Headers []CustomHeaderRule `json:"headers,omitempty"`
	Body    []CustomBodyRule   `json:"body,omitempty"`
}

// IsEmpty 当两类规则均为空时返回 true
func (r *CustomRequestRules) IsEmpty() bool {
	if r == nil {
		return true
	}
	return len(r.Headers) == 0 && len(r.Body) == 0
}

// Clone returns an independent copy suitable for config-cache boundaries.
func (r *CustomRequestRules) Clone() *CustomRequestRules {
	if r == nil {
		return nil
	}
	out := &CustomRequestRules{
		Headers: append([]CustomHeaderRule(nil), r.Headers...),
		Body:    make([]CustomBodyRule, len(r.Body)),
	}
	for i, rule := range r.Body {
		out.Body[i] = rule
		out.Body[i].Value = append(json.RawMessage(nil), rule.Value...)
	}
	return out
}

const (
	// CooldownScopeKey cools the currently selected API key.
	CooldownScopeKey = "key"
	// CooldownScopeModel cools the actual upstream model for this channel.
	CooldownScopeModel = "model"
	// CooldownScopeChannel cools the entire channel.
	CooldownScopeChannel = "channel"

	// CooldownModeFixed uses a configured fixed duration.
	CooldownModeFixed = "fixed"
	// CooldownModeResetTime parses a named regex capture into an exact reset time.
	CooldownModeResetTime = "reset_time"

	// CooldownTimeFormatDateTime parses the capture with a Go time layout.
	CooldownTimeFormatDateTime = "datetime"
	// CooldownTimeFormatTimeOfDay resolves a captured clock value to its next occurrence.
	CooldownTimeFormatTimeOfDay = "time_of_day"
	// CooldownTimeFormatUnix treats the capture as Unix seconds.
	CooldownTimeFormatUnix = "unix"
	// CooldownTimeFormatUnixMilliseconds treats the capture as Unix milliseconds.
	CooldownTimeFormatUnixMilliseconds = "unix_ms"
	// CooldownTimeFormatDurationSeconds treats the capture as seconds after the response.
	CooldownTimeFormatDurationSeconds = "duration_seconds"
)

// CooldownDetectionRule describes one configured upstream error policy.
// Rules are evaluated by ascending Priority; the first match wins.
type CooldownDetectionRule struct {
	Enabled        bool   `json:"enabled"`
	Name           string `json:"name,omitempty"`
	Priority       int    `json:"priority"`
	StatusCodes    []int  `json:"status_codes,omitempty"`
	MessagePattern string `json:"message_pattern,omitempty"`

	Scope string `json:"scope"` // key | model | channel
	Mode  string `json:"mode"`  // fixed | reset_time

	CooldownSeconds int64  `json:"cooldown_seconds,omitempty"`
	TimeCapture     string `json:"time_capture,omitempty"`
	TimeFormat      string `json:"time_format,omitempty"` // datetime | time_of_day | unix | unix_ms | duration_seconds
	TimeLayout      string `json:"time_layout,omitempty"`
	Timezone        string `json:"timezone,omitempty"`
}

// CooldownDetectionRules groups configured upstream error rules.
type CooldownDetectionRules struct {
	Rules []CooldownDetectionRule `json:"rules,omitempty"`
}

// IsEmpty reports whether there are no configured cooldown detection rules.
func (r *CooldownDetectionRules) IsEmpty() bool {
	return r == nil || len(r.Rules) == 0
}

// Clone returns an independent copy suitable for config-cache boundaries.
func (r *CooldownDetectionRules) Clone() *CooldownDetectionRules {
	if r == nil {
		return nil
	}
	out := &CooldownDetectionRules{Rules: make([]CooldownDetectionRule, len(r.Rules))}
	for i, rule := range r.Rules {
		out.Rules[i] = rule
		out.Rules[i].StatusCodes = append([]int(nil), rule.StatusCodes...)
	}
	return out
}

// ChannelInfo 渠道基础信息的批量查询投影（统计与渠道列表角标用）。
// 成本倍率为区间：api_key 渠道取启用 Key 的 min/max，OAuth 渠道取渠道级倍率（min=max）。
type ChannelInfo struct {
	Name              string
	Priority          int
	AuthType          string
	CostMultiplierMin float64
	CostMultiplierMax float64
}

/**
 * @brief 渠道权重与 Key 权重的上限；下限为 0（自动权重）
 */
const MaxRoutingWeight = 10000

// MaxSameChannelRetries 是渠道级同渠道原地重试次数上限。
const MaxSameChannelRetries = 10

/**
 * @brief 渠道配置及选路快照。
 */
type Config struct {
	// AntigravityCredits is request-local; never accepted or persisted by admin APIs.
	AntigravityCredits            bool        `json:"-"`
	ID                            int64       `json:"id"`
	Name                          string      `json:"name"`
	AuthType                      string      `json:"auth_type"`
	Websockets                    bool        `json:"websockets,omitempty"`
	OAuthQuotaPassthrough         bool        `json:"oauth_quota_passthrough"`
	ProtocolTransformMode         string      `json:"protocol_transform_mode"`
	URLs                          ChannelURLs `json:"urls"`
	Priority                      int         `json:"priority"`
	Weight                        int         `json:"weight"`          ///< 同优先级渠道分流权重，0 为自动（按可用 Key 数）
	RPMLimit                      int         `json:"rpm_limit"`       // 每分钟请求数限制，0表示无限制
	MaxConcurrency                int         `json:"max_concurrency"` // 最大并发请求数，0表示无限制
	Enabled                       bool        `json:"enabled"`
	ScheduledCheckEnabled         bool        `json:"scheduled_check_enabled"`
	ScheduledCheckModel           string      `json:"scheduled_check_model"`
	ScheduledCheckIntervalMinutes int         `json:"scheduled_check_interval_minutes"`
	ScheduledCheckStartTime       string      `json:"scheduled_check_start_time"`
	ReachabilityEnabled           bool        `json:"reachability_enabled"`          ///< 是否检测普通 API Key 渠道的连通性。
	ReachabilityIntervalMinutes   int         `json:"reachability_interval_minutes"` ///< 连通性检查的间隔，单位为分钟。

	// 模型配置（统一管理模型和重定向）
	ModelEntries []ModelEntry `json:"models"`

	// 渠道级冷却（从cooldowns表迁移）
	CooldownUntil      int64 `json:"cooldown_until"`       // Unix秒时间戳，0表示无冷却
	CooldownDurationMs int64 `json:"cooldown_duration_ms"` // 冷却持续时间（毫秒）

	// 每日成本限额
	DailyCostLimit float64 `json:"daily_cost_limit"` // 每日成本限额（美元），0表示无限制

	// 成本倍率：标准成本×倍率=实际计费成本，默认1。
	// 仅 OAuth 渠道生效（凭证 1:1）；api_key 渠道的权威倍率在 api_keys.cost_multiplier。
	CostMultiplier float64 `json:"cost_multiplier"`

	// 自定义请求规则（nil 表示无改写）
	CustomRequestRules *CustomRequestRules `json:"custom_request_rules,omitempty"`

	// 渠道级上游错误冷却探测规则（nil 表示仅使用内置分类器）
	CooldownDetectionRules *CooldownDetectionRules `json:"cooldown_detection_rules,omitempty"`

	// 渠道级代理（http/https/socks5/socks5h），空串=环境变量代理
	ProxyURL string `json:"proxy_url,omitempty"`

	// 渠道可用时段（服务器本地时间，格式 HH:MM）；均为空表示全天可用。
	AvailableTimeStart string `json:"available_time_start,omitempty"`
	AvailableTimeEnd   string `json:"available_time_end,omitempty"`

	// 渠道故障时先将当前 Key 冷却并尝试同渠道其他 Key。
	// 用于一个中转站下的 Key 实际对应不同上游服务商的场景；默认关闭，保持原有渠道/模型级切换语义。
	RetryOtherKeysOnFailure bool `json:"retry_other_keys_on_failure"`

	// 同渠道原地重试次数：上游网络错误或 5xx 时在同一渠道再试 N 次后才切换，
	// 中间失败不累计冷却。0 表示不重试（默认）。
	SameChannelRetries int `json:"same_channel_retries"`

	// OAuthCredential is the private CLIProxy-compatible OAuth JSON stored in
	// the channels table. It must never be serialized by an API response.
	OAuthCredential        string    `json:"-"`
	CodexAccessToken       string    `json:"-"`
	CodexAccountID         string    `json:"-"`
	CodexUserID            string    `json:"-"`
	CodexQuotaEpochAt      time.Time `json:"-"`
	CodexAccountFedRAMP    bool      `json:"-"`
	AntigravityAccessToken string    `json:"-"`
	AntigravityProjectID   string    `json:"-"`
	// ZAIDeviceID is the ZCode device fingerprint reported in metadata.user_id.
	ZAIDeviceID string `json:"-"`

	CreatedAt JSONTime `json:"created_at"` // 使用JSONTime确保序列化格式一致（RFC3339）
	UpdatedAt JSONTime `json:"updated_at"` // 使用JSONTime确保序列化格式一致（RFC3339）

	// 缓存Key数量，避免冷却判断时的N+1查询
	KeyCount int `json:"key_count"` // API Key数量（查询时JOIN计算）

	// 运行时路由标记：该候选来自“所有渠道冷却”兜底，不持久化、不序列化。
	CooldownFallback bool `json:"-"`

	// 模型查找索引（懒加载，不序列化）
	modelIndex map[string][]*ModelEntry `json:"-"`
	indexMu    sync.RWMutex             `json:"-"` // 保护索引的并发访问
}

/**
 * @brief 为程序内部新构建的渠道填充连通性检测间隔并校验。
 * @param authType 已确认且归一化的实际认证类型。
 * @return 启用时认证类型不受支持或分钟数超出范围则返回错误。
 * @note 修改接收者中的零值间隔；管理入口在此之前校验用户显式提交的零值。
 */
func (c *Config) NormalizeReachabilitySettings(authType string) error {
	if c.ReachabilityIntervalMinutes == 0 {
		c.ReachabilityIntervalMinutes = DefaultReachabilityIntervalMinutes
	}
	return ValidateReachabilitySettings(authType, c.ReachabilityEnabled, c.ReachabilityIntervalMinutes)
}

/**
 * @brief 复制渠道配置并在副本中重新建立懒加载索引。
 * @return 独立的配置副本；接收者为空时返回 nil。
 */
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	dst := &Config{
		AntigravityCredits:            c.AntigravityCredits,
		ID:                            c.ID,
		Name:                          c.Name,
		AuthType:                      c.AuthType,
		Websockets:                    c.Websockets,
		OAuthQuotaPassthrough:         c.OAuthQuotaPassthrough,
		ProtocolTransformMode:         c.ProtocolTransformMode,
		URLs:                          c.URLs.Clone(),
		Priority:                      c.Priority,
		Weight:                        c.Weight,
		RPMLimit:                      c.RPMLimit,
		MaxConcurrency:                c.MaxConcurrency,
		Enabled:                       c.Enabled,
		ScheduledCheckEnabled:         c.ScheduledCheckEnabled,
		ScheduledCheckModel:           c.ScheduledCheckModel,
		ScheduledCheckIntervalMinutes: c.ScheduledCheckIntervalMinutes,
		ScheduledCheckStartTime:       c.ScheduledCheckStartTime,
		ReachabilityEnabled:           c.ReachabilityEnabled,
		ReachabilityIntervalMinutes:   c.ReachabilityIntervalMinutes,
		CooldownUntil:                 c.CooldownUntil,
		CooldownDurationMs:            c.CooldownDurationMs,
		DailyCostLimit:                c.DailyCostLimit,
		CostMultiplier:                c.CostMultiplier,
		CustomRequestRules:            c.CustomRequestRules.Clone(),
		CooldownDetectionRules:        c.CooldownDetectionRules.Clone(),
		ProxyURL:                      c.ProxyURL,
		AvailableTimeStart:            c.AvailableTimeStart,
		AvailableTimeEnd:              c.AvailableTimeEnd,
		RetryOtherKeysOnFailure:       c.RetryOtherKeysOnFailure,
		SameChannelRetries:            c.SameChannelRetries,
		OAuthCredential:               c.OAuthCredential,
		CodexAccessToken:              c.CodexAccessToken,
		CodexAccountID:                c.CodexAccountID,
		CodexUserID:                   c.CodexUserID,
		CodexQuotaEpochAt:             c.CodexQuotaEpochAt,
		CodexAccountFedRAMP:           c.CodexAccountFedRAMP,
		AntigravityAccessToken:        c.AntigravityAccessToken,
		AntigravityProjectID:          c.AntigravityProjectID,
		ZAIDeviceID:                   c.ZAIDeviceID,
		CreatedAt:                     c.CreatedAt,
		UpdatedAt:                     c.UpdatedAt,
		KeyCount:                      c.KeyCount,
		CooldownFallback:              c.CooldownFallback,
	}
	dst.ModelEntries = CloneModelEntries(c.ModelEntries)
	return dst
}

// GetAuthType returns the normalized credential mechanism.
func (c *Config) GetAuthType() string {
	if c == nil {
		return AuthTypeAPIKey
	}
	authType := NormalizeAuthType(c.AuthType)
	if authType == "" {
		return AuthTypeAPIKey
	}
	return authType
}

// UsesCodexOAuth reports whether this channel is backed by a dynamic Codex credential.
func (c *Config) UsesCodexOAuth() bool {
	return c != nil && c.GetAuthType() == AuthTypeCodexOAuth
}

// UsesAntigravityOAuth reports whether this channel is backed by an Antigravity credential.
func (c *Config) UsesAntigravityOAuth() bool {
	return c != nil && c.GetAuthType() == AuthTypeAntigravityOAuth
}

// UsesXAIOAuth reports whether this channel is backed by an xAI credential.
func (c *Config) UsesXAIOAuth() bool {
	return c != nil && c.GetAuthType() == AuthTypeXAIOAuth
}

// UsesAnthropicOAuth reports whether this channel is backed by an Anthropic credential.
func (c *Config) UsesAnthropicOAuth() bool {
	return c != nil && c.GetAuthType() == AuthTypeAnthropicOAuth
}

// UsesZAIOAuth reports whether this channel is backed by a Z.ai Coding Plan credential.
func (c *Config) UsesZAIOAuth() bool {
	return c != nil && c.GetAuthType() == AuthTypeZAIOAuth
}

// UsesCursorOAuth reports whether this channel is backed by a Cursor credential.
func (c *Config) UsesCursorOAuth() bool {
	return c != nil && c.GetAuthType() == AuthTypeCursorOAuth
}

// UsesVertexOAuth reports whether this channel is backed by a Vertex AI service account.
func (c *Config) UsesVertexOAuth() bool {
	return c != nil && c.GetAuthType() == AuthTypeVertexOAuth
}

// UsesOAuth reports whether API keys are replaced by a private OAuth credential.
func (c *Config) UsesOAuth() bool {
	return c != nil && !UsesAPIKeyCredentials(c.GetAuthType())
}

// GetModels 获取所有已启用的模型名称列表
// GetModels 返回渠道对外暴露且可路由的模型名。条目字面带思考后缀时按基名归一，
// 保证模型列表与选路索引使用同一套名字。
func (c *Config) GetModels() []string {
	models := make([]string, 0, len(c.ModelEntries))
	seen := make(map[string]struct{}, len(c.ModelEntries))
	for _, e := range c.ModelEntries {
		if e.Disabled {
			continue
		}
		name := RoutingModelName(e.Model)
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}
		models = append(models, name)
	}
	return models
}

// GetProtocolTransformMode returns the normalized channel policy.
func (c *Config) GetProtocolTransformMode() string {
	mode := NormalizeProtocolTransformMode(c.ProtocolTransformMode)
	if mode == "" {
		return ProtocolTransformModeAuto
	}
	return mode
}

// NormalizeAvailableTime validates and canonicalizes an availability window.
// An empty pair means all day. A window may cross midnight, for example 22:00-08:00.
func (c *Config) NormalizeAvailableTime() error {
	start := strings.TrimSpace(c.AvailableTimeStart)
	end := strings.TrimSpace(c.AvailableTimeEnd)
	if start == "" && end == "" {
		c.AvailableTimeStart = ""
		c.AvailableTimeEnd = ""
		return nil
	}
	if start == "" || end == "" {
		return errors.New("available time start and end must both be set")
	}
	if _, err := time.Parse("15:04", start); err != nil {
		return fmt.Errorf("invalid available_time_start %q (expected HH:MM)", start)
	}
	if _, err := time.Parse("15:04", end); err != nil {
		return fmt.Errorf("invalid available_time_end %q (expected HH:MM)", end)
	}
	c.AvailableTimeStart = start
	c.AvailableTimeEnd = end
	return nil
}

// IsAvailableAt reports whether the channel accepts traffic at local time t.
// The interval is half-open; equal start/end is treated as all day.
func (c *Config) IsAvailableAt(t time.Time) bool {
	if c.AvailableTimeStart == "" && c.AvailableTimeEnd == "" {
		return true
	}
	start, startErr := time.Parse("15:04", c.AvailableTimeStart)
	end, endErr := time.Parse("15:04", c.AvailableTimeEnd)
	if startErr != nil || endErr != nil {
		return false
	}
	startMinutes := start.Hour()*60 + start.Minute()
	endMinutes := end.Hour()*60 + end.Minute()
	nowMinutes := t.Hour()*60 + t.Minute()
	if startMinutes == endMinutes {
		return true
	}
	if startMinutes < endMinutes {
		return nowMinutes >= startMinutes && nowMinutes < endMinutes
	}
	return nowMinutes >= startMinutes || nowMinutes < endMinutes
}

// GetURLs returns the runtime URL keys used by forwarding and URL state.
func (c *Config) GetURLs() []string {
	urls := make([]string, len(c.URLs))
	for i := range c.URLs {
		urls[i] = c.URLs[i].RuntimeURL()
	}
	return urls
}

// buildIndexIfNeeded 懒加载构建模型查找索引（性能优化：O(n) → O(1)）
// 使用双重检查锁定（DCL）模式保证并发安全
func (c *Config) buildIndexIfNeeded() {
	// 快路径：读锁检查
	c.indexMu.RLock()
	if c.modelIndex != nil {
		c.indexMu.RUnlock()
		return
	}
	c.indexMu.RUnlock()

	// 慢路径：写锁构建
	c.indexMu.Lock()
	defer c.indexMu.Unlock()
	// 双重检查：可能其他 goroutine 已构建
	if c.modelIndex != nil {
		return
	}
	c.modelIndex = make(map[string][]*ModelEntry, len(c.ModelEntries))
	for i := range c.ModelEntries {
		if c.ModelEntries[i].Disabled {
			continue
		}
		name := c.ModelEntries[i].Model
		c.modelIndex[name] = append(c.modelIndex[name], &c.ModelEntries[i])
	}
	// 条目字面写成 gpt-5.6-luna(max) 时，选路用的基名也必须命中它，否则模型列表里
	// 看得到却路由不到。显式配置的基名条目优先，不被别名覆盖。
	for i := range c.ModelEntries {
		if c.ModelEntries[i].Disabled {
			continue
		}
		base := RoutingModelName(c.ModelEntries[i].Model)
		if base == c.ModelEntries[i].Model {
			continue
		}
		if _, exists := c.modelIndex[base]; !exists {
			c.modelIndex[base] = []*ModelEntry{&c.ModelEntries[i]}
		}
	}
}

// EnabledModelEntries returns the enabled rows for an exact model or its
// thinking-suffix alias, preserving the channel's configured order.
func (c *Config) EnabledModelEntries(name string) []ModelEntry {
	c.buildIndexIfNeeded()
	c.indexMu.RLock()
	defer c.indexMu.RUnlock()
	indexed := c.modelIndex[name]
	entries := make([]ModelEntry, len(indexed))
	for i, entry := range indexed {
		entries[i] = *entry
	}
	return entries
}

// GetRedirectModel returns the first enabled row's redirect for a model name.
// Chained routing uses one additional lookup without advancing that model group's cursor.
func (c *Config) GetRedirectModel(name string) (string, bool) {
	if c == nil {
		return "", false
	}
	c.buildIndexIfNeeded()
	c.indexMu.RLock()
	defer c.indexMu.RUnlock()
	if entries := c.modelIndex[name]; len(entries) > 0 && entries[0].RedirectModel != "" {
		return entries[0].RedirectModel, true
	}
	return "", false
}

// SupportsModel 检查渠道是否支持指定模型
func (c *Config) SupportsModel(model string) bool {
	c.buildIndexIfNeeded()
	c.indexMu.RLock()
	defer c.indexMu.RUnlock()
	_, exists := c.modelIndex[model]
	return exists
}

// IsCoolingDown 检查渠道是否处于冷却状态
func (c *Config) IsCoolingDown(now time.Time) bool {
	return c.CooldownUntil > now.Unix()
}

// KeyStrategy 常量定义
const (
	KeyStrategySequential = "sequential"  // 顺序选择：按索引顺序尝试Key
	KeyStrategyRoundRobin = "round_robin" // 轮询选择：均匀分布请求到各个Key
)

// IsValidKeyStrategy 验证KeyStrategy是否有效
func IsValidKeyStrategy(s string) bool {
	return s == "" || s == KeyStrategySequential || s == KeyStrategyRoundRobin
}

// APIKey 表示渠道的 API 密钥配置
type APIKey struct {
	ID              int64    `json:"id"`
	ChannelID       int64    `json:"channel_id"`
	KeyIndex        int      `json:"key_index"`
	APIKey          string   `json:"api_key"`
	Note            string   `json:"note"`
	AllowedModels   []string `json:"allowed_models,omitempty"`    // 空表示该 Key 不限制模型
	DetectedModels  []string `json:"detected_models,omitempty"`   // 最近一次模型探测确认的上游模型；空表示尚未探测
	ModelScopeEmpty bool     `json:"model_scope_empty,omitempty"` // true 表示该 Key 当前不允许任何模型
	ModelScopeAuto  bool     `json:"model_scope_auto,omitempty"`  // true 表示范围来自明确应用的模型探测，可自动刷新

	Priority    int    `json:"priority"`     // 数值越大越优先，仅在渠道内比较
	Weight      int    `json:"weight"`       ///< 同 Key 优先级档内的分流权重，0 为自动（与同档自动 Key 等分）
	KeyStrategy string `json:"key_strategy"` // 历史配置字段，保留读写；同优先级统一轮询
	Disabled    bool   `json:"disabled"`

	// 成本倍率：api_key 渠道的权威倍率存在每条 Key 上（OAuth 渠道仍用 Config.CostMultiplier）。
	// 标准成本×倍率=实际计费成本，默认1，0=免费。
	CostMultiplier float64 `json:"cost_multiplier"`

	// Key级冷却（从key_cooldowns表迁移）
	CooldownUntil      int64 `json:"cooldown_until"`
	CooldownDurationMs int64 `json:"cooldown_duration_ms"`

	CreatedAt JSONTime `json:"created_at"`
	UpdatedAt JSONTime `json:"updated_at"`
}

// APIKeyModelScope is the persisted model authorization state for one API key.
type APIKeyModelScope struct {
	AllowedModels   []string
	DetectedModels  []string
	ModelScopeEmpty bool
	ModelScopeAuto  bool
	Disabled        bool
}

// IsCoolingDown 检查密钥是否处于冷却状态
func (k *APIKey) IsCoolingDown(now time.Time) bool {
	return k.CooldownUntil > now.Unix()
}

// AllowsModel reports whether this key may serve a logical channel model.
// An empty allowlist preserves the legacy unrestricted behavior.
func (k *APIKey) AllowsModel(modelName string) bool {
	if k.ModelScopeEmpty {
		return false
	}
	modelName = RoutingModelName(modelName)
	if len(k.AllowedModels) == 0 || modelName == "" || modelName == "*" {
		return true
	}
	for _, allowed := range k.AllowedModels {
		if strings.EqualFold(RoutingModelName(allowed), modelName) {
			return true
		}
	}
	return false
}

// AllowsUpstreamModel applies the last successful model discovery to the
// selected row's final upstream model. Keys without discovery data stay usable.
func (k *APIKey) AllowsUpstreamModel(actual string) bool {
	if k == nil {
		return false
	}
	actual = RoutingModelName(actual)
	if len(k.DetectedModels) == 0 || actual == "" || actual == "*" {
		return true
	}
	for _, detected := range k.DetectedModels {
		if strings.EqualFold(RoutingModelName(detected), RoutingModelName(actual)) {
			return true
		}
	}
	return false
}

// ChannelWithKeys 渠道和API Keys的完整数据
// 用于批量导入导出等需要完整渠道数据的场景
type ChannelWithKeys struct {
	Config  *Config  `json:"config"`
	APIKeys []APIKey `json:"api_keys"` // 不使用指针避免额外分配
	// CSV 导入暂存字段；管理账号封套仍通过 oauth_credential 列迁移。
	ChannelManagementCheckinSet     bool   `json:"-"`
	ChannelManagementCheckinEnabled bool   `json:"-"`
	ChannelManagementCheckinTime    string `json:"-"`
}

// FuzzyMatchModel 模糊匹配模型名称
// 当精确匹配失败时，查找包含 query 子串的模型，按版本排序返回最新的
// 返回 (匹配到的模型名, 是否匹配成功)
func (c *Config) FuzzyMatchModel(query string) (string, bool) {
	if query == "" {
		return "", false
	}

	queryLower := strings.ToLower(query)
	var matches []string
	seen := make(map[string]struct{}, len(c.ModelEntries))

	for _, entry := range c.ModelEntries {
		if entry.Disabled {
			continue
		}
		name := RoutingModelName(entry.Model)
		if _, exists := seen[name]; exists {
			continue
		}
		if !strings.Contains(strings.ToLower(name), queryLower) {
			continue
		}
		seen[name] = struct{}{}
		matches = append(matches, name)
	}

	if len(matches) == 0 {
		return "", false
	}
	if len(matches) == 1 {
		return matches[0], true
	}

	// 多个匹配：按版本排序，取最新
	sortModelsByVersion(matches)
	return matches[0], true
}

// sortModelsByVersion 按版本排序模型列表（最新优先）
// 排序优先级：1.日期后缀 2.版本数字 3.字典序
// 使用标准库 slices.SortFunc，O(n log n) 复杂度
func sortModelsByVersion(models []string) {
	slices.SortFunc(models, func(a, b string) int {
		return -compareModelVersion(a, b) // 降序（最新优先）
	})
}

// compareModelVersion 比较两个模型版本
// 返回 >0 表示 a 更新，<0 表示 b 更新，0 表示相同
func compareModelVersion(a, b string) int {
	// 1. 日期后缀优先（YYYYMMDD）
	dateA := extractDateSuffix(a)
	dateB := extractDateSuffix(b)
	if dateA != dateB {
		if dateA > dateB {
			return 1
		}
		return -1
	}

	// 2. 版本数字序列比较
	verA := extractVersionNumbers(a)
	verB := extractVersionNumbers(b)
	maxLen := max(len(verB), len(verA))
	for i := range maxLen {
		va, vb := 0, 0
		if i < len(verA) {
			va = verA[i]
		}
		if i < len(verB) {
			vb = verB[i]
		}
		if va != vb {
			return va - vb
		}
	}

	// 3. 兜底：字典序
	if a > b {
		return 1
	} else if a < b {
		return -1
	}
	return 0
}

// extractDateSuffix 提取模型名称末尾的日期后缀（YYYYMMDD）
// 返回日期字符串，无日期返回空串
func extractDateSuffix(model string) string {
	// 查找最后一个分隔符
	lastDash := strings.LastIndexByte(model, '-')
	lastDot := strings.LastIndexByte(model, '.')
	lastSep := max(lastDot, lastDash)
	if lastSep < 0 {
		return ""
	}

	suffix := model[lastSep+1:]
	if len(suffix) != 8 {
		return ""
	}

	// 验证是否全数字
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return ""
		}
	}

	// 简单验证年份范围
	year := (int(suffix[0]-'0') * 1000) + (int(suffix[1]-'0') * 100) +
		(int(suffix[2]-'0') * 10) + int(suffix[3]-'0')
	if year < 2000 || year > 2100 {
		return ""
	}

	return suffix
}

// extractVersionNumbers 提取模型名称中的版本数字
// 例如：gpt-5.2 → [5,2], claude-sonnet-4-5-20250929 → [4,5]
func extractVersionNumbers(model string) []int {
	// 移除日期后缀避免干扰
	if date := extractDateSuffix(model); date != "" {
		model = model[:len(model)-len(date)-1]
	}

	var nums []int
	var current int
	inNumber := false

	for i := 0; i < len(model); i++ {
		c := model[i]
		if c >= '0' && c <= '9' {
			current = current*10 + int(c-'0')
			inNumber = true
		} else {
			if inNumber {
				nums = append(nums, current)
				current = 0
				inNumber = false
			}
		}
	}
	if inNumber {
		nums = append(nums, current)
	}

	return nums
}

// HeaderRules 返回自定义请求头规则，nil-safe
func (c *Config) HeaderRules() []CustomHeaderRule {
	if c == nil || c.CustomRequestRules == nil {
		return nil
	}
	return c.CustomRequestRules.Headers
}

// BodyRules 返回自定义请求体规则，nil-safe
func (c *Config) BodyRules() []CustomBodyRule {
	if c == nil || c.CustomRequestRules == nil {
		return nil
	}
	return c.CustomRequestRules.Body
}
