package app

import (
	"encoding/json"
	"fmt"
	"math"
	neturl "net/url"
	"strings"
	"time"

	"ccLoad/internal/cooldown"
	"ccLoad/internal/model"
	"ccLoad/internal/util"
	"ccLoad/internal/zaiauth"
)

// ==================== 共享数据结构 ====================
// 从admin.go提取共享类型,遵循SRP原则

/**
 * @brief 渠道创建/更新输入；ZAI 账号允许在套餐提供模型前保存空目录。
 */
type ChannelRequest struct {
	Name                          string                        `json:"name" binding:"required"`
	AuthType                      string                        `json:"auth_type,omitempty"`
	APIKey                        string                        `json:"api_key"`
	APIKeys                       []ChannelAPIKeyRequest        `json:"api_keys,omitempty"`
	Websockets                    bool                          `json:"websockets,omitempty"`
	OAuthQuotaPassthrough         bool                          `json:"oauth_quota_passthrough"`
	ProtocolTransformMode         string                        `json:"protocol_transform_mode,omitempty"`
	KeyStrategy                   string                        `json:"key_strategy,omitempty"` // Key使用策略:sequential, round_robin
	URLs                          model.ChannelURLs             `json:"urls" binding:"required,min=1"`
	Priority                      int                           `json:"priority"`
	Weight                        *int                          `json:"weight,omitempty"` ///< 渠道权重；省略时更新保留原值、创建取 0（自动）
	RPMLimit                      int                           `json:"rpm_limit"`        // 每分钟请求数限制，0表示无限制
	MaxConcurrency                int                           `json:"max_concurrency"`  // 最大并发请求数，0表示无限制
	Models                        []model.ModelEntry            `json:"models"`           ///< 模型配置；最少数量按认证类型校验。
	Enabled                       bool                          `json:"enabled"`
	ScheduledCheckEnabled         bool                          `json:"scheduled_check_enabled"`
	ScheduledCheckModel           string                        `json:"scheduled_check_model"`
	ScheduledCheckIntervalMinutes *int                          `json:"scheduled_check_interval_minutes,omitempty"`
	ScheduledCheckStartTime       *string                       `json:"scheduled_check_start_time,omitempty"`
	ReachabilityEnabled           *bool                         `json:"reachability_enabled,omitempty"`          ///< nil 时更新沿用当前开关。
	ReachabilityIntervalMinutes   *int                          `json:"reachability_interval_minutes,omitempty"` ///< nil 时更新沿用当前间隔，创建采用默认间隔。
	DailyCostLimit                float64                       `json:"daily_cost_limit"`                        // 每日成本限额（美元），0表示无限制
	CustomRequestRules            *model.CustomRequestRules     `json:"custom_request_rules,omitempty"`
	CooldownDetectionRules        *model.CooldownDetectionRules `json:"cooldown_detection_rules,omitempty"`
	ProxyURL                      string                        `json:"proxy_url,omitempty"` // 渠道级代理（http/https/socks5/socks5h）
	AvailableTimeStart            string                        `json:"available_time_start,omitempty"`
	AvailableTimeEnd              string                        `json:"available_time_end,omitempty"`
	RetryOtherKeysOnFailure       bool                          `json:"retry_other_keys_on_failure"`
	SameChannelRetries            int                           `json:"same_channel_retries"`
	ManagementAccount             *channelManagementInput       `json:"management_account,omitempty"`

	oauthQuotaPassthroughSet  bool
	managementAccountSet      bool
	forbiddenCredentialFields bool
}

// UnmarshalJSON tracks JSON field presence for credential safety checks.
func (cr *ChannelRequest) UnmarshalJSON(data []byte) error {
	type plain ChannelRequest
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*cr = ChannelRequest(decoded)
	_, cr.managementAccountSet = fields["management_account"]
	_, cr.oauthQuotaPassthroughSet = fields["oauth_quota_passthrough"]
	for _, field := range []string{"oauth_credential", "credential", "access_token"} {
		if _, present := fields[field]; present {
			cr.forbiddenCredentialFields = true
			break
		}
	}
	return nil
}

// ChannelAPIKeyRequest describes one submitted API key and its admin-only note.
type ChannelAPIKeyRequest struct {
	APIKey          string   `json:"api_key"`
	Note            string   `json:"note,omitempty"`
	AllowedModels   []string `json:"allowed_models,omitempty"`
	DetectedModels  []string `json:"detected_models,omitempty"`
	ModelScopeEmpty bool     `json:"model_scope_empty,omitempty"`
	ModelScopeAuto  bool     `json:"model_scope_auto,omitempty"`
	// CostMultiplier 用指针区分「未提交」：nil 保留现值（Key 更新）或取默认 1（创建）；
	// 0 是合法的「免费 Key」。OAuth 渠道的合成 Key 行也用它携带渠道倍率。
	CostMultiplier *float64 `json:"cost_multiplier,omitempty"`
	Priority       *int     `json:"priority,omitempty"`
	Weight         *int     `json:"weight,omitempty"` ///< Key 权重；省略时更新保留原值、创建取 0（自动）
	// allowedModelsSet distinguishes an omitted field from an explicit empty list.
	// Updates preserve an existing scope when old clients do not send the new field.
	allowedModelsSet  bool
	detectedModelsSet bool
	modelScopeAutoSet bool
}

// UnmarshalJSON records whether allowed_models was submitted so updates can preserve omitted scopes.
func (r *ChannelAPIKeyRequest) UnmarshalJSON(data []byte) error {
	var raw struct {
		APIKey          string          `json:"api_key"`
		Note            string          `json:"note,omitempty"`
		AllowedModels   json.RawMessage `json:"allowed_models"`
		DetectedModels  json.RawMessage `json:"detected_models"`
		ModelScopeEmpty bool            `json:"model_scope_empty,omitempty"`
		ModelScopeAuto  *bool           `json:"model_scope_auto"`
		CostMultiplier  *float64        `json:"cost_multiplier"`
		Priority        *int            `json:"priority"`
		Weight          *int            `json:"weight"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	r.APIKey = raw.APIKey
	r.Note = raw.Note
	r.ModelScopeEmpty = raw.ModelScopeEmpty
	r.modelScopeAutoSet = raw.ModelScopeAuto != nil
	r.ModelScopeAuto = raw.ModelScopeAuto != nil && *raw.ModelScopeAuto
	r.CostMultiplier = raw.CostMultiplier
	r.Priority = raw.Priority
	r.Weight = raw.Weight
	r.AllowedModels = nil
	r.DetectedModels = nil
	r.allowedModelsSet = raw.AllowedModels != nil
	r.detectedModelsSet = raw.DetectedModels != nil
	if r.detectedModelsSet && string(raw.DetectedModels) != "null" {
		if err := json.Unmarshal(raw.DetectedModels, &r.DetectedModels); err != nil {
			return err
		}
	}
	if !r.allowedModelsSet || string(raw.AllowedModels) == "null" {
		return nil
	}
	return json.Unmarshal(raw.AllowedModels, &r.AllowedModels)
}

// apiKeyCostMultiplier 解析提交的 Key 倍率：未提交默认 1（与 api_keys 列默认值一致），0 是合法的免费 Key。
func apiKeyCostMultiplier(entry ChannelAPIKeyRequest) float64 {
	if entry.CostMultiplier == nil {
		return 1
	}
	return *entry.CostMultiplier
}

func apiKeyPriority(entry ChannelAPIKeyRequest) int {
	if entry.Priority == nil {
		return 0
	}
	return *entry.Priority
}

/**
 * @brief 解析提交的权重
 * @param weight 提交值；nil 表示未提交
 * @return 权重；未提交时为 0（自动权重）
 */
func submittedWeight(weight *int) int {
	if weight == nil {
		return 0
	}
	return *weight
}

/**
 * @brief 校验渠道权重或 Key 权重的取值范围
 * @param field 出错时报告的字段名
 * @param weight 提交值；nil 表示未提交
 * @return 超出 0～model.MaxRoutingWeight 时返回错误
 */
func validateWeight(field string, weight *int) error {
	if weight != nil && (*weight < 0 || *weight > model.MaxRoutingWeight) {
		return fmt.Errorf("%s must be between 0 and %d", field, model.MaxRoutingWeight)
	}
	return nil
}

const (
	maxAPIKeyNoteLength              = 512
	maxAPIKeyAllowedModelsJSONLength = 8000
)

func (cr *ChannelRequest) normalizeAPIKeys() []ChannelAPIKeyRequest {
	if len(cr.APIKeys) > 0 {
		keys := make([]ChannelAPIKeyRequest, 0, len(cr.APIKeys))
		for _, item := range cr.APIKeys {
			apiKey := strings.TrimSpace(item.APIKey)
			if apiKey == "" {
				continue
			}
			keys = append(keys, ChannelAPIKeyRequest{
				APIKey:            apiKey,
				Note:              strings.TrimSpace(item.Note),
				AllowedModels:     append([]string(nil), item.AllowedModels...),
				DetectedModels:    append([]string(nil), item.DetectedModels...),
				ModelScopeEmpty:   item.ModelScopeEmpty,
				ModelScopeAuto:    item.ModelScopeAuto,
				modelScopeAutoSet: item.modelScopeAutoSet,
				CostMultiplier:    item.CostMultiplier,
				Priority:          item.Priority,
				Weight:            item.Weight,
				allowedModelsSet:  item.allowedModelsSet,
				detectedModelsSet: item.detectedModelsSet,
			})
		}
		return keys
	}

	legacyKeys := util.ParseAPIKeys(cr.APIKey)
	keys := make([]ChannelAPIKeyRequest, 0, len(legacyKeys))
	for _, apiKey := range legacyKeys {
		keys = append(keys, ChannelAPIKeyRequest{APIKey: apiKey})
	}
	return keys
}

func apiKeyStrings(keys []ChannelAPIKeyRequest) []string {
	values := make([]string, 0, len(keys))
	for _, key := range keys {
		values = append(values, key.APIKey)
	}
	return values
}

/**
 * @brief 校验渠道地址，决策渠道允许版本基址与原生决策端点。
 * @param raw 渠道地址；尾部 # 表示保持原始精确端点
 * @param authType 渠道认证类型，用于选择提供商基址规则
 * @return 去除尾斜线的标准化地址，保留精确端点标记；失败时为空
 * @return 地址格式、认证类型的路径规则不合法时返回错误
 */
func validateChannelBaseURL(raw, authType string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("url cannot be empty")
	}

	exactURL := model.HasExactUpstreamURLMarker(raw)
	parseRaw := raw
	if exactURL {
		parseRaw = model.StripExactUpstreamURLMarker(raw)
	}

	u, err := neturl.Parse(parseRaw)
	if err != nil || u == nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid url: %q", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("invalid url scheme: %q (allowed: http, https)", u.Scheme)
	}
	if u.User != nil {
		return "", fmt.Errorf("url must not contain user info")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("url must not contain query or fragment")
	}

	// 普通渠道的 URL 不包含协议端点，运行时会追加 /v1/messages 等路径。
	// xAI OAuth 是提供商例外：其固定 base URL 本身以 /v1 结尾，运行时只追加 /responses。
	isXAIVersionedBasePath := model.NormalizeAuthType(authType) == model.AuthTypeXAIOAuth &&
		strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/v1")
	decisionPath := strings.TrimRight(u.Path, "/")
	isSystemOneBasePath := model.NormalizeAuthType(authType) == model.AuthTypeSystemOne &&
		(strings.HasSuffix(decisionPath, "/v1") || strings.HasSuffix(decisionPath, "/v1beta") ||
			strings.HasSuffix(decisionPath, "/systemone") || strings.HasSuffix(decisionPath, "/decisions"))
	// 允许读取旧 ZCode 付费地址；URL 列表校验会将其归一为站点直连地址。
	isZAIRoutedBasePath := model.NormalizeAuthType(authType) == model.AuthTypeZAIOAuth
	// Vertex publisher bases are versioned (…/v1/projects/{p}/locations/{l}/publishers/google
	// or …/v1/publishers/google); runtime appends /models/{model}:{action}.
	isVertexPublisherBasePath := strings.HasSuffix(strings.TrimRight(u.Path, "/"), vertexPublisherPathSuffix)
	if !exactURL && !isVertexPublisherBasePath && model.NormalizeAuthType(authType) == model.AuthTypeVertexOAuth {
		return "", fmt.Errorf("vertex_oauth url must end with %s (current path: %q)", vertexPublisherPathSuffix, u.Path)
	}
	if !exactURL && !isXAIVersionedBasePath && !isSystemOneBasePath && !isZAIRoutedBasePath && !isVertexPublisherBasePath && strings.Contains(u.Path, "/v1") {
		return "", fmt.Errorf("url should not contain API endpoint path like /v1 (current path: %q)", u.Path)
	}

	// 强制返回标准化格式（scheme://host+path，移除 trailing slash）
	// 例如: "https://example.com/api/" → "https://example.com/api"
	normalizedPath := strings.TrimSuffix(u.Path, "/")
	normalized := u.Scheme + "://" + u.Host + normalizedPath
	if exactURL {
		normalized += model.ExactUpstreamURLMarker
	}
	return normalized, nil
}

/**
 * @brief 校验管理端输入的渠道代理地址，原样保留连接所需认证信息。
 * @param raw 可为空的渠道代理设置。
 * @return 去除首尾空白后的有效设置，或者空字符串。
 * @return 无法作为渠道代理地址时返回诊断。
 */
func normalizeChannelProxyURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if _, err := parseChannelProxyURL(raw); err != nil {
		return "", err
	}
	return raw, nil
}

/**
 * @brief 校验独立 URL 副本，并将 ZCode 旧付费端点归一为直连地址。
 * @param urls 待校验的渠道地址列表，不修改传入切片。
 * @param authType 当前认证类型，用于选择地址规则。
 * @return 已归一化的独立地址副本；失败时为 nil。
 * @return 地址为空、格式非法或不符合认证类型规则时返回错误；成功时为 nil。
 */
func validateChannelURLConfigs(urls model.ChannelURLs, authType string) (model.ChannelURLs, error) {
	urls = urls.Clone()
	if len(urls) == 0 {
		return nil, fmt.Errorf("urls cannot be empty")
	}
	if err := urls.Normalize(); err != nil {
		return nil, err
	}
	for i := range urls {
		raw := urls[i].URL
		if urls[i].Exact {
			raw += model.ExactUpstreamURLMarker
		}
		normalized, err := validateChannelBaseURL(raw, authType)
		if err != nil {
			return nil, fmt.Errorf("urls[%d]: %w", i, err)
		}
		urls[i].Exact = model.HasExactUpstreamURLMarker(normalized)
		urls[i].URL = model.StripExactUpstreamURLMarker(normalized)
		if model.NormalizeAuthType(authType) == model.AuthTypeZAIOAuth {
			urls[i].URL = zaiauth.NormalizeCodingPlanURL(urls[i].URL)
		}
	}
	if err := urls.Normalize(); err != nil {
		return nil, err
	}
	if err := urls.ValidateForAuthType(authType); err != nil {
		return nil, err
	}
	return urls, nil
}

/**
 * @brief 在写入前校验管理请求的模型、认证、地址及调度配置。
 * @return 请求无效时返回可用于管理端错误响应的原因。
 * @note 在请求上归一化可编辑字段。
 */
func (cr *ChannelRequest) Validate() error {
	// 必填字段校验（现有逻辑保留）
	if strings.TrimSpace(cr.Name) == "" {
		return fmt.Errorf("name cannot be empty")
	}
	authType := model.NormalizeAuthType(cr.AuthType)
	if authType == "" {
		return fmt.Errorf("invalid auth_type %q", cr.AuthType)
	}
	cr.AuthType = authType
	reachabilityEnabled, reachabilityMinutes := cr.reachabilitySettings()
	if err := model.ValidateReachabilitySettings(authType, reachabilityEnabled, reachabilityMinutes); err != nil {
		return err
	}
	apiKeys := cr.normalizeAPIKeys()
	if model.UsesAPIKeyCredentials(authType) && len(apiKeys) == 0 {
		return fmt.Errorf("api_key cannot be empty")
	}
	// OAuth 渠道最多携带一条合成 Key 行（管理页现场合成），只用来回传倍率，永不落库。
	if !model.UsesAPIKeyCredentials(authType) && len(apiKeys) > 1 {
		return fmt.Errorf("OAuth channel accepts at most one synthetic API key row")
	}
	for i, key := range apiKeys {
		if strings.ContainsAny(key.APIKey, "\x00\r\n") {
			return fmt.Errorf("api_keys[%d].api_key contains illegal characters", i)
		}
		if len(key.Note) > maxAPIKeyNoteLength {
			return fmt.Errorf("api_keys[%d].note is too long (max %d bytes)", i, maxAPIKeyNoteLength)
		}
		if strings.Contains(key.Note, "\x00") {
			return fmt.Errorf("api_keys[%d].note contains illegal characters", i)
		}
		if key.ModelScopeEmpty && len(key.AllowedModels) != 0 {
			return fmt.Errorf("api_keys[%d].model_scope_empty requires empty allowed_models", i)
		}
		if key.Priority != nil {
			if !model.UsesAPIKeyCredentials(authType) {
				return fmt.Errorf("OAuth channel API key priority is read-only")
			}
			if *key.Priority < -99999 || *key.Priority > 9999999 {
				return fmt.Errorf("api_keys[%d].priority must be between -99999 and 9999999", i)
			}
		}
		if key.Weight != nil && !model.UsesAPIKeyCredentials(authType) {
			return fmt.Errorf("OAuth channel API key weight is read-only")
		}
		if err := validateWeight(fmt.Sprintf("api_keys[%d].weight", i), key.Weight); err != nil {
			return err
		}
		if key.CostMultiplier != nil && (math.IsNaN(*key.CostMultiplier) || math.IsInf(*key.CostMultiplier, 0) || *key.CostMultiplier < 0) {
			return fmt.Errorf("api_keys[%d].cost_multiplier must be finite and >= 0 (got %v)", i, *key.CostMultiplier)
		}
	}
	if len(cr.Models) == 0 && authType != model.AuthTypeZAIOAuth {
		return fmt.Errorf("models cannot be empty")
	}
	normalizedModels, validationErr := model.ValidateModelEntries(cr.Models)
	if validationErr != nil {
		return validationErr
	}
	cr.Models = normalizedModels
	canonicalModels := make(map[string]string, len(cr.Models))
	for _, entry := range cr.Models {
		routingModel := model.RoutingModelName(entry.Model)
		canonicalModels[strings.ToLower(routingModel)] = routingModel
	}
	for i := range apiKeys {
		allowedModels, err := normalizeAPIKeyAllowedModels(apiKeys[i].AllowedModels, canonicalModels)
		if err != nil {
			return fmt.Errorf("api_keys[%d].allowed_models: %w", i, err)
		}
		apiKeys[i].AllowedModels = allowedModels
		apiKeys[i].DetectedModels = normalizeDetectedModels(apiKeys[i].DetectedModels)
		encoded, err := json.Marshal(allowedModels)
		if err != nil {
			return fmt.Errorf("api_keys[%d].allowed_models: %w", i, err)
		}
		if len(encoded) > maxAPIKeyAllowedModelsJSONLength {
			return fmt.Errorf("api_keys[%d].allowed_models is too long (max %d bytes)", i, maxAPIKeyAllowedModelsJSONLength)
		}
		encoded, err = json.Marshal(apiKeys[i].DetectedModels)
		if err != nil || len(encoded) > maxAPIKeyAllowedModelsJSONLength {
			return fmt.Errorf("api_keys[%d].detected_models is too long or invalid", i)
		}
	}
	cr.APIKeys = apiKeys
	cr.APIKey = strings.Join(apiKeyStrings(apiKeys), ",")

	minutes, start := cr.scheduledCheckSchedule()
	if err := model.ValidateScheduledCheckSchedule(minutes, start); err != nil {
		return err
	}
	cr.ScheduledCheckModel = strings.TrimSpace(cr.ScheduledCheckModel)
	if cr.ScheduledCheckModel != "" {
		if _, exists := canonicalModels[strings.ToLower(model.RoutingModelName(cr.ScheduledCheckModel))]; !exists {
			return fmt.Errorf("scheduled_check_model %q must exist in models", cr.ScheduledCheckModel)
		}
	}

	// URL 能力属于具体端点；先规范化结构，再逐项验证网络地址。
	var err error
	cr.URLs, err = validateChannelURLConfigs(cr.URLs, authType)
	if err != nil {
		return err
	}

	rawProtocolTransformMode := cr.ProtocolTransformMode
	cr.ProtocolTransformMode = model.NormalizeProtocolTransformMode(rawProtocolTransformMode)
	if cr.ProtocolTransformMode == "" {
		return fmt.Errorf("invalid protocol_transform_mode: %q (allowed: auto, upstream, local)", rawProtocolTransformMode)
	}
	// [FIX] key_strategy 白名单校验 + 标准化
	// 设计：空值允许（使用默认值sequential），非空值必须合法
	cr.KeyStrategy = strings.TrimSpace(cr.KeyStrategy)
	if cr.KeyStrategy != "" {
		// 先标准化（小写化）
		normalized := strings.ToLower(cr.KeyStrategy)
		// 再白名单校验
		if !model.IsValidKeyStrategy(normalized) {
			return fmt.Errorf("invalid key_strategy: %q (allowed: sequential, round_robin)", cr.KeyStrategy)
		}
		cr.KeyStrategy = normalized // 应用标准化结果
	}

	if err := validateCustomRequestRules(cr.CustomRequestRules); err != nil {
		return err
	}
	if cr.CustomRequestRules != nil && cr.CustomRequestRules.IsEmpty() {
		cr.CustomRequestRules = nil
	}
	if err := cooldown.NormalizeCooldownDetectionRules(cr.CooldownDetectionRules); err != nil {
		return err
	}
	if cr.CooldownDetectionRules != nil && cr.CooldownDetectionRules.IsEmpty() {
		cr.CooldownDetectionRules = nil
	}

	normalizedProxyURL, err := normalizeChannelProxyURL(cr.ProxyURL)
	if err != nil {
		return err
	}
	cr.ProxyURL = normalizedProxyURL
	cr.AvailableTimeStart = strings.TrimSpace(cr.AvailableTimeStart)
	cr.AvailableTimeEnd = strings.TrimSpace(cr.AvailableTimeEnd)
	available := &model.Config{
		AvailableTimeStart: cr.AvailableTimeStart,
		AvailableTimeEnd:   cr.AvailableTimeEnd,
	}
	if err := available.NormalizeAvailableTime(); err != nil {
		return err
	}
	cr.AvailableTimeStart = available.AvailableTimeStart
	cr.AvailableTimeEnd = available.AvailableTimeEnd

	if cr.RPMLimit < 0 {
		return fmt.Errorf("rpm_limit must be >= 0 (got %d)", cr.RPMLimit)
	}
	if cr.MaxConcurrency < 0 {
		return fmt.Errorf("max_concurrency must be >= 0 (got %d)", cr.MaxConcurrency)
	}
	if cr.SameChannelRetries < 0 || cr.SameChannelRetries > model.MaxSameChannelRetries {
		return fmt.Errorf("same_channel_retries must be between 0 and %d (got %d)", model.MaxSameChannelRetries, cr.SameChannelRetries)
	}
	if err := validateWeight("weight", cr.Weight); err != nil {
		return err
	}

	return nil
}

func normalizeAPIKeyAllowedModels(values []string, canonicalModels map[string]string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		modelName := model.RoutingModelName(strings.TrimSpace(value))
		if modelName == "" {
			continue
		}
		if modelName == "*" {
			return nil, nil
		}
		key := strings.ToLower(modelName)
		if _, exists := seen[key]; exists {
			continue
		}
		canonical, exists := canonicalModels[key]
		if !exists {
			return nil, fmt.Errorf("model %q must exist in channel models", modelName)
		}
		if exists {
			modelName = canonical
		}
		seen[key] = struct{}{}
		result = append(result, modelName)
	}
	return result, nil
}

func normalizeDetectedModels(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		name := model.RoutingModelName(strings.TrimSpace(value))
		if name == "" || strings.ContainsAny(name, "\x00\r\n") {
			continue
		}
		key := strings.ToLower(name)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, name)
	}
	return result
}

func (cr *ChannelRequest) scheduledCheckSchedule() (int, string) {
	minutes, start := model.DefaultScheduledCheckIntervalMinutes, model.DefaultScheduledCheckStartTime
	if cr.ScheduledCheckIntervalMinutes != nil {
		minutes = *cr.ScheduledCheckIntervalMinutes
	}
	if cr.ScheduledCheckStartTime != nil {
		start = strings.TrimSpace(*cr.ScheduledCheckStartTime)
	}
	return minutes, start
}

/**
 * @brief 读取渠道连通性检测配置，未提供的字段采用创建默认值。
 * @return 是否启用检测，未提供时返回 false。
 * @return 检测间隔（分钟），未提供时返回 model.DefaultReachabilityIntervalMinutes。
 */
func (cr *ChannelRequest) reachabilitySettings() (bool, int) {
	minutes := model.DefaultReachabilityIntervalMinutes
	if cr.ReachabilityIntervalMinutes != nil {
		minutes = *cr.ReachabilityIntervalMinutes
	}
	return cr.ReachabilityEnabled != nil && *cr.ReachabilityEnabled, minutes
}

/**
 * @brief 将已校验的管理请求转为持久化配置。
 * @return 独立的渠道配置；API Key 单独保存，相同的请求及重定向模型归一为透传。
 */
func (cr *ChannelRequest) ToConfig() *model.Config {
	minutes, start := cr.scheduledCheckSchedule()
	reachabilityEnabled, reachabilityMinutes := cr.reachabilitySettings()
	// 规范化模型条目：同名重定向清空为透传
	normalizedModels := make([]model.ModelEntry, len(cr.Models))
	for i, m := range cr.Models {
		normalizedModels[i] = m
		if m.RedirectModel == m.Model {
			normalizedModels[i].RedirectModel = ""
		}
	}

	// 倍率属于凭证：OAuth 渠道从合成 Key 行取，api_key 渠道的渠道级字段固定写 1
	// （0 在 channels.cost_multiplier 语义是「免费」，渠道级写 0 会让 api_key 渠道整体免费）。
	costMultiplier := 1.0
	if !model.UsesAPIKeyCredentials(cr.AuthType) && len(cr.APIKeys) > 0 && cr.APIKeys[0].CostMultiplier != nil {
		costMultiplier = *cr.APIKeys[0].CostMultiplier
	}

	return &model.Config{
		Name:                          strings.TrimSpace(cr.Name),
		AuthType:                      cr.AuthType,
		Websockets:                    cr.Websockets,
		OAuthQuotaPassthrough:         cr.OAuthQuotaPassthrough,
		ProtocolTransformMode:         cr.ProtocolTransformMode,
		URLs:                          cr.URLs.Clone(),
		Priority:                      cr.Priority,
		Weight:                        submittedWeight(cr.Weight),
		RPMLimit:                      cr.RPMLimit,
		MaxConcurrency:                cr.MaxConcurrency,
		ModelEntries:                  normalizedModels,
		Enabled:                       cr.Enabled,
		ScheduledCheckEnabled:         cr.ScheduledCheckEnabled,
		ScheduledCheckModel:           cr.ScheduledCheckModel,
		ScheduledCheckIntervalMinutes: minutes,
		ScheduledCheckStartTime:       start,
		ReachabilityEnabled:           reachabilityEnabled,
		ReachabilityIntervalMinutes:   reachabilityMinutes,
		DailyCostLimit:                cr.DailyCostLimit,
		CostMultiplier:                costMultiplier,
		CustomRequestRules:            cr.CustomRequestRules.Clone(),
		CooldownDetectionRules:        cr.CooldownDetectionRules.Clone(),
		ProxyURL:                      cr.ProxyURL,
		AvailableTimeStart:            cr.AvailableTimeStart,
		AvailableTimeEnd:              cr.AvailableTimeEnd,
		RetryOtherKeysOnFailure:       cr.RetryOtherKeysOnFailure,
		SameChannelRetries:            cr.SameChannelRetries,
	}
}

const (
	maxCustomRuleEntries = 32
	maxCustomRuleValue   = 8 * 1024
	maxCustomRuleName    = 256
)

// validateCustomRequestRules 校验渠道自定义请求规则；副作用：修剪名称/路径空白并丢弃 remove 规则的 value。
func validateCustomRequestRules(r *model.CustomRequestRules) error {
	if r == nil {
		return nil
	}
	if len(r.Headers) > maxCustomRuleEntries {
		return fmt.Errorf("custom_request_rules.headers: too many entries (max %d)", maxCustomRuleEntries)
	}
	if len(r.Body) > maxCustomRuleEntries {
		return fmt.Errorf("custom_request_rules.body: too many entries (max %d)", maxCustomRuleEntries)
	}

	for i := range r.Headers {
		h := &r.Headers[i]
		action := strings.ToLower(strings.TrimSpace(h.Action))
		if action != model.RuleActionRemove && action != model.RuleActionOverride && action != model.RuleActionAppend {
			return fmt.Errorf("custom_request_rules.headers[%d]: invalid action %q (allowed: remove, override, append)", i, h.Action)
		}
		h.Action = action

		name := strings.TrimSpace(h.Name)
		if name == "" {
			return fmt.Errorf("custom_request_rules.headers[%d]: name cannot be empty", i)
		}
		if len(name) > maxCustomRuleName {
			return fmt.Errorf("custom_request_rules.headers[%d]: name too long (max %d)", i, maxCustomRuleName)
		}
		if strings.ContainsAny(name, "\r\n\x00") {
			return fmt.Errorf("custom_request_rules.headers[%d]: name contains illegal characters", i)
		}
		h.Name = name

		// remove：value 为空=删整条；非空=按逗号 token 精确移除（与 override/append 同等做校验）
		if len(h.Value) > maxCustomRuleValue {
			return fmt.Errorf("custom_request_rules.headers[%d]: value too long (max %d bytes)", i, maxCustomRuleValue)
		}
		if strings.ContainsAny(h.Value, "\r\n\x00") {
			return fmt.Errorf("custom_request_rules.headers[%d]: value contains illegal characters", i)
		}
	}

	for i := range r.Body {
		b := &r.Body[i]
		action := strings.ToLower(strings.TrimSpace(b.Action))
		if action != model.RuleActionRemove && action != model.RuleActionOverride {
			return fmt.Errorf("custom_request_rules.body[%d]: invalid action %q (allowed: remove, override)", i, b.Action)
		}
		b.Action = action

		path := strings.TrimSpace(b.Path)
		if path == "" {
			return fmt.Errorf("custom_request_rules.body[%d]: path cannot be empty", i)
		}
		if len(path) > maxCustomRuleName {
			return fmt.Errorf("custom_request_rules.body[%d]: path too long (max %d)", i, maxCustomRuleName)
		}
		if !isValidCustomRulePath(path) {
			return fmt.Errorf("custom_request_rules.body[%d]: path contains illegal characters (allowed: letters, digits, _, -, .)", i)
		}
		b.Path = path

		if action == model.RuleActionRemove {
			b.Value = nil
			continue
		}
		if len(b.Value) == 0 {
			return fmt.Errorf("custom_request_rules.body[%d]: override requires value", i)
		}
		if len(b.Value) > maxCustomRuleValue {
			return fmt.Errorf("custom_request_rules.body[%d]: value too long (max %d bytes)", i, maxCustomRuleValue)
		}
		if err := json.Unmarshal(b.Value, new(json.RawMessage)); err != nil {
			return fmt.Errorf("custom_request_rules.body[%d]: value is not valid JSON (%v)", i, err)
		}
	}
	return nil
}

// isValidCustomRulePath 允许字符：字母、数字、下划线、连字符、点。
func isValidCustomRulePath(p string) bool {
	for _, r := range p {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '_' || r == '-' || r == '.':
		default:
			return false
		}
	}
	return true
}

// KeyCooldownInfo Key级别冷却信息
type KeyCooldownInfo struct {
	KeyIndex            int        `json:"key_index"`
	CooldownUntil       *time.Time `json:"cooldown_until,omitempty"`
	CooldownRemainingMS int64      `json:"cooldown_remaining_ms,omitempty"`
}

// ModelCooldownInfo 模型级冷却信息。Model 是实际上游模型名，不是外部别名。
type ModelCooldownInfo struct {
	Model               string     `json:"model"`
	CooldownUntil       *time.Time `json:"cooldown_until,omitempty"`
	CooldownRemainingMS int64      `json:"cooldown_remaining_ms,omitempty"`
}

// ChannelModelStats 是渠道编辑器需要的轻量模型统计，避免复用完整统计接口时额外计算 RPM 和健康时间线。
type ChannelModelStats struct {
	Model                   string   `json:"model"`
	Success                 int      `json:"success"`
	Error                   int      `json:"error"`
	Total                   int      `json:"total"`
	AvgFirstByteTimeSeconds *float64 `json:"avg_first_byte_time_seconds,omitempty"`
	AvgDurationSeconds      *float64 `json:"avg_duration_seconds,omitempty"`
}

/**
 * @brief 组合渠道配置、冷却与公开凭证状态供管理视图使用。
 * @details Loomy 签到日独立提供，避免额度读取失败导致签到状态丢失。
 */
type ChannelWithCooldown struct {
	ModelPreview []string `json:"model_preview,omitempty"` ///< 列表摘要中的前 12 个请求模型名，此时 models 不含配置。
	ModelCount   int      `json:"model_count,omitempty"`   ///< 摘要对应的去重请求模型总数。
	*model.Config
	CodexRequiresReauthorization  bool                     `json:"codex_requires_reauthorization,omitempty"`
	CodexPlanType                 string                   `json:"codex_plan_type,omitempty"`
	CodexSubscriptionActiveUntil  *time.Time               `json:"codex_subscription_active_until,omitempty"`
	AnthropicPlanType             string                   `json:"anthropic_plan_type,omitempty"`
	OAuthUsage                    *oauthUsageSummary       `json:"oauth_usage,omitempty"`
	LoomyLastCheckinDay           string                   `json:"loomy_last_checkin_day,omitempty"` ///< 最近确认的北京时间签到日，空值表示尚未确认。
	QoderInternational            bool                     `json:"qoder_international,omitempty"`    ///< 国际版 Free 不参加每日积分签到。
	AntigravityPaidTier           string                   `json:"antigravity_paid_tier,omitempty"`
	XAIEmail                      string                   `json:"xai_email,omitempty"`
	XAISubscriptionTier           string                   `json:"xai_subscription_tier,omitempty"`
	XAIEntitlementStatus          string                   `json:"xai_entitlement_status,omitempty"`
	CodeBuddyEnterprise           bool                     `json:"codebuddy_enterprise,omitempty"`
	CodeBuddyInternational        bool                     `json:"codebuddy_international,omitempty"`
	KeyStrategy                   string                   `json:"key_strategy,omitempty"` // [INFO] 修复 (2025-10-11): 添加key_strategy字段
	CooldownUntil                 *time.Time               `json:"cooldown_until,omitempty"`
	CooldownRemainingMS           int64                    `json:"cooldown_remaining_ms,omitempty"`
	KeyCooldowns                  []KeyCooldownInfo        `json:"key_cooldowns,omitempty"`
	ModelCooldowns                []ModelCooldownInfo      `json:"model_cooldowns,omitempty"`
	ProtocolProbeRetryCount       int                      `json:"protocol_probe_retry_count,omitempty"`
	ProtocolProbeRetryAt          *time.Time               `json:"protocol_probe_retry_at,omitempty"`
	ProtocolProbeRetryRemainingMS int64                    `json:"protocol_probe_retry_remaining_ms,omitempty"`
	EffectivePriority             *float64                 `json:"effective_priority,omitempty"` // 健康度模式下的有效优先级
	SuccessRate                   *float64                 `json:"success_rate,omitempty"`       // 成功率(0-1)
	ManagementAccount             *channelManagementView   `json:"management_account,omitempty"`
	Reachability                  *channelReachabilityView `json:"reachability,omitempty"` ///< 渠道列表中当前配置下的探活摘要。

	// 成本倍率区间（角标展示）：api_key 渠道按启用 Key 计算，OAuth 渠道即渠道倍率；
	// min 与 max 都为 1 时不下发。
	CostMultiplierMin *float64 `json:"cost_multiplier_min,omitempty"`
	CostMultiplierMax *float64 `json:"cost_multiplier_max,omitempty"`
}

// ChannelImportSummary 导入结果统计
type ChannelImportSummary struct {
	Created   int      `json:"created"`
	Updated   int      `json:"updated"`
	Skipped   int      `json:"skipped"`
	Processed int      `json:"processed"`
	Errors    []string `json:"errors,omitempty"`
}

// CheckDuplicateRequest 渠道重复检测请求
type CheckDuplicateRequest struct {
	URLs model.ChannelURLs `json:"urls" binding:"required,min=1"`
}

// Validate implements RequestValidator.
func (r *CheckDuplicateRequest) Validate() error {
	urls, err := validateChannelURLConfigs(r.URLs, model.AuthTypeAPIKey)
	if err != nil {
		return err
	}
	r.URLs = urls
	return nil
}

// DuplicateChannelInfo 重复渠道信息
type DuplicateChannelInfo struct {
	ID   int64             `json:"id"`
	Name string            `json:"name"`
	URLs model.ChannelURLs `json:"urls"`
}

// CheckDuplicateResponse 重复检测响应
type CheckDuplicateResponse struct {
	Duplicates []DuplicateChannelInfo `json:"duplicates"`
}
