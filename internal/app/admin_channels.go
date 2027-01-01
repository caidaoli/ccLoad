package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"ccLoad/internal/accioauth"
	"ccLoad/internal/anthropicauth"
	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/codebuddyauth"
	"ccLoad/internal/codexauth"
	"ccLoad/internal/cursorauth"
	"ccLoad/internal/loomyauth"
	"ccLoad/internal/model"
	"ccLoad/internal/oauthcost"
	"ccLoad/internal/qoderauth"
	"ccLoad/internal/storage"
	"ccLoad/internal/util"
	"ccLoad/internal/vertexauth"
	"ccLoad/internal/xaiauth"
	"ccLoad/internal/zaiauth"

	"github.com/bytedance/sonic"
	"github.com/gin-gonic/gin"
)

// ==================== 渠道CRUD管理 ====================
// 从admin.go拆分渠道CRUD,遵循SRP原则

// HandleChannels 处理渠道列表请求
func (s *Server) HandleChannels(c *gin.Context) {
	switch c.Request.Method {
	case "GET":
		s.handleListChannels(c)
	case "POST":
		s.handleCreateChannel(c)
	default:
		RespondErrorMsg(c, 405, "method not allowed")
	}
}

func channelKeyStrategy(apiKeys []*model.APIKey) string {
	if len(apiKeys) > 0 && apiKeys[0].KeyStrategy != "" {
		return apiKeys[0].KeyStrategy
	}
	return model.KeyStrategySequential
}

// 获取渠道列表
// 使用批量查询优化N+1问题
// filterConfigs 用谓词筛选 *model.Config 切片，消除 handleListChannels 中重复的
// "make/for/append/cfgs=filtered" 五行片段。空容量预分配避免短切片再次扩容。
func filterConfigs(cfgs []*model.Config, keep func(*model.Config) bool) []*model.Config {
	out := make([]*model.Config, 0, len(cfgs))
	for _, cfg := range cfgs {
		if keep(cfg) {
			out = append(out, cfg)
		}
	}
	return out
}

func configHasURLProtocol(cfg *model.Config, configuredProtocol string) bool {
	configuredProtocol = strings.ToLower(strings.TrimSpace(configuredProtocol))
	if cfg == nil || configuredProtocol == "" {
		return false
	}
	for _, entry := range cfg.URLs {
		if configuredProtocol == "auto" {
			if entry.UsesAutomaticProtocolDetection() {
				return true
			}
			continue
		}
		if !entry.UsesAutomaticProtocolDetection() && entry.SupportsProtocol(configuredProtocol) {
			return true
		}
	}
	return false
}

type channelCooldownSnapshot struct {
	channels map[int64]time.Time
	keys     map[int64]map[int]time.Time
	models   map[int64]map[string]time.Time
}

/**
 * @brief 加载渠道列表与筛选使用的冷却快照。
 * @param ctx 数据查询上下文。
 * @param cfgs 本次请求的渠道配置及私有凭证快照。
 * @param now 本次筛选和展示使用的当前时刻。
 * @return 包含 Antigravity 标准额度投影的管理端快照。
 */
func (s *Server) loadChannelCooldownSnapshot(ctx context.Context, cfgs []*model.Config, now time.Time) channelCooldownSnapshot {
	snapshot := channelCooldownSnapshot{}
	var err error

	snapshot.channels, err = s.getAllChannelCooldowns(ctx)
	if err != nil {
		log.Printf("[WARN] 批量查询渠道冷却状态失败: %v", err)
		snapshot.channels = make(map[int64]time.Time)
	}
	snapshot.keys, err = s.getAllKeyCooldowns(ctx)
	if err != nil {
		log.Printf("[WARN] 批量查询Key冷却状态失败: %v", err)
		snapshot.keys = make(map[int64]map[int]time.Time)
	}
	snapshot.models, err = s.getAllModelCooldowns(ctx)
	if err != nil {
		log.Printf("[WARN] 批量查询模型冷却状态失败: %v", err)
		snapshot.models = make(map[int64]map[string]time.Time)
	}
	for _, cfg := range cfgs {
		if cooldowns := mergeAntigravityStandardQuota(snapshot.models[cfg.ID], cfg, now); len(cooldowns) > 0 {
			snapshot.models[cfg.ID] = cooldowns
		}
	}
	return snapshot
}

/**
 * @brief 将 Antigravity 标准额度恢复时间投影为管理端的模型冷却。
 * @param cooldowns 该请求持有的通用冷却映射，允许为 nil。
 * @param cfg 读取标准额度的渠道配置。
 * @param now 已到期的标准额度截止时间不会投影。
 * @return 每个实际上游模型的最晚截止时间。
 * @note 有较晚的额度截止时间时修改入参映射，仅用于管理端。
 */
func mergeAntigravityStandardQuota(cooldowns map[string]time.Time, cfg *model.Config, now time.Time) map[string]time.Time {
	if !cfg.UsesAntigravityOAuth() {
		return cooldowns
	}
	credential, err := antigravityauth.ParseCredential([]byte(cfg.OAuthCredential))
	if err != nil {
		return cooldowns
	}
	for name, until := range credential.StandardQuota {
		if until.After(now) && until.After(cooldowns[name]) {
			if cooldowns == nil {
				cooldowns = make(map[string]time.Time)
			}
			cooldowns[name] = until
		}
	}
	return cooldowns
}

func (snapshot channelCooldownSnapshot) hasActiveCooldown(channelID int64, now time.Time) bool {
	if until, ok := snapshot.channels[channelID]; ok && until.After(now) {
		return true
	}
	for _, until := range snapshot.keys[channelID] {
		if until.After(now) {
			return true
		}
	}
	for _, until := range snapshot.models[channelID] {
		if until.After(now) {
			return true
		}
	}
	return false
}

/**
 * @brief 返回过滤和分页后的渠道列表及持久化 Codex 恢复提示
 * @param c 管理接口上下文
 * @note 查询失败时返回 HTTP 错误，不省略无法确认的恢复状态。
 */
func (s *Server) handleListChannels(c *gin.Context) {
	listSort, err := parseChannelListSort(c)
	if err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}
	cfgs, err := s.store.ListConfigs(c.Request.Context())
	if err != nil {
		RespondError(c, http.StatusInternalServerError, err)
		return
	}

	now := time.Now()

	// 三类冷却必须使用同一份快照，否则筛选结果和列表状态会互相矛盾。
	cooldowns := s.loadChannelCooldownSnapshot(c.Request.Context(), cfgs, now)

	// 应用所有列表过滤（type / channel_name|search / status / model|model_like）
	// 注意：筛选下拉的全集走独立接口 /admin/channels/filter-options，
	// 这里只负责按所有筛选条件返回当前页，避免列表数据与下拉选项耦合。
	cfgs = applyChannelListFilters(cfgs, c, cooldowns, now)

	hasPagination := c.Query("limit") != "" || c.Query("offset") != ""

	// 批量查询所有API Keys（一次查询替代 N 次）
	allAPIKeys, err := s.store.GetAllAPIKeys(c.Request.Context())
	if err != nil {
		log.Printf("[WARN] 批量查询API Keys失败: %v", err)
		allAPIKeys = make(map[int64][]*model.APIKey) // 降级：使用空map
	}

	// 健康度模式检查
	healthEnabled := s.healthCache.Config().Enabled

	// 排序在分页前完成；健康度开启时优先级键使用 effective_priority。
	priorityMap, successRateMap := s.computeChannelPriorities(cfgs, healthEnabled)
	priority := configPriority
	if healthEnabled {
		priority = func(cfg *model.Config) float64 { return priorityMap[cfg.ID] }
	}
	sortChannelList(cfgs, listSort, priority)

	totalCount := len(cfgs)

	if hasPagination {
		cfgs = paginateChannels(cfgs, c)
	}

	ectx := &channelEnrichmentContext{
		now:                  now,
		healthEnabled:        healthEnabled,
		priorityMap:          priorityMap,
		successRateMap:       successRateMap,
		channelCooldownsMap:  cooldowns.channels,
		keyCooldownsMap:      cooldowns.keys,
		modelCooldownsMap:    cooldowns.models,
		protocolProbeRetries: s.protocolCapabilities.unsupportedRetrySummaries(now),
		apiKeysMap:           allAPIKeys,
	}
	metadata := make([]channelOAuthMetadata, len(cfgs))
	for i, cfg := range cfgs {
		metadata[i] = channelOAuthMetadataFromCredential(cfg)
	}
	s.attachChannelQuotaCosts(c.Request.Context(), cfgs, metadata, now)
	out := make([]ChannelWithCooldown, 0, len(cfgs))
	for i, cfg := range cfgs {
		channel := ectx.enrichChannel(cfg, metadata[i])
		channel.CodexRequiresReauthorization, err = s.codexCredentials.requiresReauthorization(c.Request.Context(), cfg)
		if err != nil {
			RespondError(c, http.StatusInternalServerError, err)
			return
		}
		channel.ManagementAccount = s.managementAccountView(cfg)
		channel.Reachability = s.channelReachability(cfg)
		out = append(out, channel)
	}

	const previewLimit = 12
	preview := c.Query("models") == "preview"
	for i := range out {
		if preview && len(out[i].ModelEntries) > previewLimit {
			// ListConfigs 返回本次请求独有的配置；在所有筛选、统计完成后再移除模型明细。
			out[i].ModelPreview, out[i].ModelCount = channelRequestNames(out[i].ModelEntries, previewLimit)
			out[i].ModelEntries = nil
			continue
		}
		fillChannelRedirectModels(out[i].Config)
	}

	if hasPagination {
		RespondPaginated(c, http.StatusOK, out, totalCount)
		return
	}
	RespondJSON(c, http.StatusOK, out)
}

// applyChannelListFilters 串联应用所有列表过滤条件：
//   - protocol: URL 显式声明的协议，或 auto（存在未声明协议的 URL）
//   - auth_type: api_key / codex_oauth（认证机制，不复用历史 channel_type）
//   - channel_name | search: 名称精确/模糊（互斥，channel_name 优先）
//   - status: enabled / disabled / cooldown（cooldown 包含渠道、Key、模型任一有效冷却）
//   - model | model_like: 模型精确/模糊（互斥，model 优先）
//
// 空字符串或 "all" 视为不过滤。
func applyChannelListFilters(cfgs []*model.Config, c *gin.Context, cooldowns channelCooldownSnapshot, now time.Time) []*model.Config {
	if configuredProtocol := strings.TrimSpace(c.Query("protocol")); configuredProtocol != "" && configuredProtocol != "all" {
		cfgs = filterConfigs(cfgs, func(cfg *model.Config) bool {
			return configHasURLProtocol(cfg, configuredProtocol)
		})
	}

	if authType := strings.TrimSpace(c.Query("auth_type")); authType != "" && authType != "all" {
		normalizedAuthType := model.NormalizeAuthType(authType)
		cfgs = filterConfigs(cfgs, func(cfg *model.Config) bool {
			return normalizedAuthType != "" && cfg.GetAuthType() == normalizedAuthType
		})
	}

	// channel_name | search（互斥）
	if name := strings.TrimSpace(c.Query("channel_name")); name != "" {
		cfgs = filterConfigs(cfgs, func(cfg *model.Config) bool {
			return strings.TrimSpace(cfg.Name) == name
		})
	} else if search := strings.TrimSpace(c.Query("search")); search != "" {
		searchLower := strings.ToLower(search)
		cfgs = filterConfigs(cfgs, func(cfg *model.Config) bool {
			return strings.Contains(strings.ToLower(strings.TrimSpace(cfg.Name)), searchLower)
		})
	}

	// status
	if status := strings.TrimSpace(c.Query("status")); status != "" && status != "all" {
		cfgs = filterConfigs(cfgs, func(cfg *model.Config) bool {
			switch status {
			case "enabled":
				return cfg.Enabled
			case "disabled":
				return !cfg.Enabled
			case "cooldown":
				return cooldowns.hasActiveCooldown(cfg.ID, now)
			}
			return false
		})
	}

	// model | model_like（互斥）
	if modelName := strings.TrimSpace(c.Query("model")); modelName != "" && modelName != "all" {
		cfgs = filterConfigs(cfgs, func(cfg *model.Config) bool {
			for _, entry := range cfg.ModelEntries {
				if entry.Model == modelName {
					return true
				}
			}
			return false
		})
	} else if modelLike := strings.TrimSpace(c.Query("model_like")); modelLike != "" && modelLike != "all" {
		modelLikeLower := strings.ToLower(modelLike)
		cfgs = filterConfigs(cfgs, func(cfg *model.Config) bool {
			for _, entry := range cfg.ModelEntries {
				if strings.Contains(strings.ToLower(strings.TrimSpace(entry.Model)), modelLikeLower) {
					return true
				}
			}
			return false
		})
	}

	return cfgs
}

// computeChannelPriorities 计算健康度模式下的 effectivePriority 与 successRate（仅 SampleCount>0）。
// 健康度关闭时返回空 map。两个 map 供排序与 enrichChannel 复用，避免重复计算。
func (s *Server) computeChannelPriorities(cfgs []*model.Config, healthEnabled bool) (priorityMap, successRateMap map[int64]float64) {
	priorityMap = make(map[int64]float64, len(cfgs))
	successRateMap = make(map[int64]float64, len(cfgs))
	if !healthEnabled {
		return priorityMap, successRateMap
	}
	hcfg := s.healthCache.Config()
	snapshot := s.healthCache.snapshot.Load()
	for _, cfg := range cfgs {
		stats := snapshot.healthStats(cfg.ID)
		priorityMap[cfg.ID] = snapshot.effectivePriority(cfg, hcfg)
		if stats.SampleCount > 0 {
			successRateMap[cfg.ID] = stats.SuccessRate
		}
	}
	return priorityMap, successRateMap
}

// channelListSort 是渠道列表的排序请求；默认按优先级降序。
type channelListSort struct {
	key  string
	desc bool
}

// parseChannelListSort 解析 sort=name|priority|enabled 与 order=asc|desc。
// 省略 order 时名称升序，优先级与启用状态降序；非法取值直接报错。
func parseChannelListSort(c *gin.Context) (channelListSort, error) {
	key := strings.TrimSpace(c.Query("sort"))
	if key == "" {
		key = "priority"
	}
	switch key {
	case "name", "priority", "enabled":
	default:
		return channelListSort{}, fmt.Errorf("invalid sort: %q", key)
	}
	switch order := strings.TrimSpace(c.Query("order")); order {
	case "":
		return channelListSort{key: key, desc: key != "name"}, nil
	case "asc", "desc":
		return channelListSort{key: key, desc: order == "desc"}, nil
	default:
		return channelListSort{}, fmt.Errorf("invalid order: %q", order)
	}
}

// sortChannelList 原地排序 cfgs：先按请求的键，平局依次按优先级降序、名称升序、ID 升序，
// 保证分页跨页顺序稳定。前端 compareChannelsForList 必须保持同一规则。
func sortChannelList(cfgs []*model.Config, order channelListSort, priority func(*model.Config) float64) {
	sort.Slice(cfgs, func(i, j int) bool {
		a, b := cfgs[i], cfgs[j]
		var result int
		switch order.key {
		case "name":
			result = strings.Compare(a.Name, b.Name)
		case "enabled":
			result = cmp.Compare(boolToInt(a.Enabled), boolToInt(b.Enabled))
		default:
			result = cmp.Compare(priority(a), priority(b))
		}
		if result != 0 {
			return (result > 0) == order.desc
		}
		if pa, pb := priority(a), priority(b); pa != pb {
			return pa > pb
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.ID < b.ID
	})
}

func configPriority(cfg *model.Config) float64 {
	return float64(cfg.Priority)
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// paginateChannels 按 query 中的 limit/offset 截取 cfgs。
// limit: [1, 1000]，默认 20；offset: [0, +∞)，默认 0。offset 越界返回空切片。
func paginateChannels(cfgs []*model.Config, c *gin.Context) []*model.Config {
	limit := 20
	offset := 0
	if v, err := strconv.Atoi(strings.TrimSpace(c.DefaultQuery("limit", "20"))); err == nil && v > 0 {
		limit = min(v, 1000)
	}
	if v, err := strconv.Atoi(strings.TrimSpace(c.DefaultQuery("offset", "0"))); err == nil && v >= 0 {
		offset = v
	}
	totalCount := len(cfgs)
	if offset >= totalCount {
		return []*model.Config{}
	}
	end := min(offset+limit, totalCount)
	return cfgs[offset:end]
}

// channelEnrichmentContext 聚合 enrichChannel 所需的批量预计算数据，避免长参数列表。
type channelEnrichmentContext struct {
	now                  time.Time
	healthEnabled        bool
	priorityMap          map[int64]float64
	successRateMap       map[int64]float64
	channelCooldownsMap  map[int64]time.Time
	keyCooldownsMap      map[int64]map[int]time.Time
	modelCooldownsMap    map[int64]map[string]time.Time
	protocolProbeRetries map[int64]protocolProbeRetrySummary
	apiKeysMap           map[int64][]*model.APIKey
}

// enrichChannel 把单个 cfg 拼装为 ChannelWithCooldown：
// 渠道冷却剩余时间、健康度模式下的有效优先级与成功率、Key 策略、Key 与模型冷却详情。
// channelCostMultiplierRange 返回渠道成本倍率区间。
// api_key 渠道取未禁用 Key 的 min/max（无启用 Key 时回退渠道列）；OAuth 渠道即渠道列。
func channelCostMultiplierRange(cfg *model.Config, apiKeys []*model.APIKey) (float64, float64) {
	if model.UsesAPIKeyCredentials(cfg.AuthType) {
		var minValue, maxValue float64
		hasEnabled := false
		for _, key := range apiKeys {
			if key.Disabled {
				continue
			}
			v := key.CostMultiplier
			if v < 0 {
				v = 1
			}
			if !hasEnabled {
				minValue, maxValue = v, v
				hasEnabled = true
				continue
			}
			if v < minValue {
				minValue = v
			}
			if v > maxValue {
				maxValue = v
			}
		}
		if hasEnabled {
			return minValue, maxValue
		}
	}
	m := cfg.CostMultiplier
	if m < 0 {
		m = 1
	}
	return m, m
}

func (ectx *channelEnrichmentContext) enrichChannel(cfg *model.Config, metadata channelOAuthMetadata) ChannelWithCooldown {
	oc := metadata.channelView(cfg)
	oc.CodeBuddyInternational = metadata.codeBuddyInternational

	modelCooldowns := ectx.modelCooldownsMap[cfg.ID]
	oc.applyChannelCooldown(ectx.channelCooldownsMap[cfg.ID], modelCooldowns, ectx.now)

	// 健康度模式：使用预计算的有效优先级和成功率
	if ectx.healthEnabled {
		if rate, ok := ectx.successRateMap[cfg.ID]; ok {
			oc.SuccessRate = &rate
		}
		effPriority := ectx.priorityMap[cfg.ID]
		oc.EffectivePriority = &effPriority
	}

	// 从预加载的map中获取API Keys（O(1)查找）
	apiKeys := ectx.apiKeysMap[cfg.ID]

	// Key 策略属于渠道行为，详情和列表都必须返回同一语义。
	oc.KeyStrategy = channelKeyStrategy(apiKeys)

	// 成本倍率区间角标：api_key 渠道按启用 Key 计算，OAuth 渠道即渠道倍率。
	multiplierMin, multiplierMax := channelCostMultiplierRange(cfg, apiKeys)
	if multiplierMin != 1 || multiplierMax != 1 {
		minValue, maxValue := multiplierMin, multiplierMax
		oc.CostMultiplierMin = &minValue
		oc.CostMultiplierMax = &maxValue
	}

	keyCooldowns := make([]KeyCooldownInfo, 0, len(apiKeys))
	channelKeyCooldowns := ectx.keyCooldownsMap[cfg.ID]
	for _, apiKey := range apiKeys {
		keyInfo := KeyCooldownInfo{KeyIndex: apiKey.KeyIndex}
		if until, cooled := channelKeyCooldowns[apiKey.KeyIndex]; cooled && until.After(ectx.now) {
			u := until
			keyInfo.CooldownUntil = &u
			keyInfo.CooldownRemainingMS = int64(until.Sub(ectx.now) / time.Millisecond)
		}
		keyCooldowns = append(keyCooldowns, keyInfo)
	}
	oc.KeyCooldowns = keyCooldowns
	oc.ModelCooldowns = activeModelCooldownInfos(modelCooldowns, ectx.now)
	applyProtocolProbeRetrySummary(&oc, ectx.protocolProbeRetries[cfg.ID], ectx.now)
	return oc
}

/**
 * @brief 展示渠道实际受限的最晚时间，包含 Accio 已确认的账号额度窗口。
 * @param until 普通渠道冷却的截止时间。
 * @param modelCooldowns 已读取的渠道模型冷却及账号额度窗口。
 * @param now 列表或详情的展示时间。
 */
func (channel *ChannelWithCooldown) applyChannelCooldown(until time.Time, modelCooldowns map[string]time.Time, now time.Time) {
	if quotaUntil := accioQuotaWindowUntil(channel.Config, modelCooldowns); quotaUntil.After(until) {
		until = quotaUntil
	}
	if until.After(now) {
		channel.CooldownUntil = &until
		channel.CooldownRemainingMS = until.Sub(now).Milliseconds()
	}
}

func applyProtocolProbeRetrySummary(channel *ChannelWithCooldown, summary protocolProbeRetrySummary, now time.Time) {
	if channel == nil || summary.count <= 0 || !summary.retryAt.After(now) {
		return
	}
	retryAt := summary.retryAt
	channel.ProtocolProbeRetryCount = summary.count
	channel.ProtocolProbeRetryAt = &retryAt
	channel.ProtocolProbeRetryRemainingMS = max(1, retryAt.Sub(now).Milliseconds())
}

/**
 * @brief 承载可向渠道列表和详情公开的 OAuth 状态投影。
 * @details 凭证解析和展示数据分离，签到日期不依赖额度刷新是否成功。
 */
type channelOAuthMetadata struct {
	planType                string
	subscriptionActiveUntil *time.Time
	anthropicPlanType       string
	oauthUsage              *oauthUsageSummary
	loomyLastCheckinDay     string ///< 最近确认的 Loomy 签到日，YYYY-MM-DD；与额度快照独立。
	antigravityPaidTier     string
	xaiEmail                string
	xaiSubscriptionTier     string
	xaiEntitlementStatus    string
	qoderInternational      bool ///< 国际版按额度快照中的套餐判断签到资格。
	codeBuddyEnterprise     bool
	codeBuddyInternational  bool
	tracksQuotaCost         bool
	quotaUsage              *oauthcost.Usage
}

/**
 * @brief 将公开的 OAuth 元数据投影为列表与详情共有的渠道视图。
 * @param cfg 本次操作使用的渠道配置及私有凭证快照。
 * @return 返回包含原渠道配置引用和公开元数据的视图。
 */
func (metadata channelOAuthMetadata) channelView(cfg *model.Config) ChannelWithCooldown {
	return ChannelWithCooldown{
		Config:                       cfg,
		CodexPlanType:                metadata.planType,
		CodexSubscriptionActiveUntil: metadata.subscriptionActiveUntil,
		AnthropicPlanType:            metadata.anthropicPlanType,
		OAuthUsage:                   metadata.oauthUsage,
		LoomyLastCheckinDay:          metadata.loomyLastCheckinDay,
		QoderInternational:           metadata.qoderInternational,
		CodeBuddyEnterprise:          metadata.codeBuddyEnterprise,
		AntigravityPaidTier:          metadata.antigravityPaidTier,
		XAIEmail:                     metadata.xaiEmail,
		XAISubscriptionTier:          metadata.xaiSubscriptionTier,
		XAIEntitlementStatus:         metadata.xaiEntitlementStatus,
	}
}

/**
 * @brief 按渠道配置顺序去重请求名，与列表标签一致，不暴露重定向目标。
 * @param entries 完整模型配置。
 * @param limit 最多返回的名称数，列表与 CHANNEL_INLINE_MODEL_LIMIT 保持一致。
 * @return 前 limit 个不同请求名。
 * @return 不受 limit 限制的请求名总数。
 */
func channelRequestNames(entries []model.ModelEntry, limit int) ([]string, int) {
	names := make([]string, 0, min(limit, len(entries)))
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		name := strings.TrimSpace(entry.Model)
		if _, exists := seen[name]; name == "" || exists {
			continue
		}
		seen[name] = struct{}{}
		if len(names) < limit {
			names = append(names, name)
		}
	}
	return names, len(seen)
}

func fillChannelRedirectModels(cfg *model.Config) {
	for i := range cfg.ModelEntries {
		if cfg.ModelEntries[i].RedirectModel == "" {
			cfg.ModelEntries[i].RedirectModel = cfg.ModelEntries[i].Model
		}
	}
}

/**
 * @brief 从私有凭证提取可公开的账号、订阅、额度和签到状态。
 * @param cfg 本次操作使用的渠道配置及私有凭证快照。
 * @return 返回安全元数据；配置为空、凭证缺失或解析失败时返回零值。
 * @note 不返回访问令牌或会话；Loomy 签到日期独立于额度快照。
 */
func channelOAuthMetadataFromCredential(cfg *model.Config) channelOAuthMetadata {
	if cfg == nil || cfg.OAuthCredential == "" {
		return channelOAuthMetadata{}
	}
	if cfg.UsesAntigravityOAuth() {
		credential, err := antigravityauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return channelOAuthMetadata{}
		}
		usage, _, _ := persistedOAuthUsage(credential.OAuthUsage, antigravityauth.ChannelType)
		if usage == nil && credential.Credits != nil {
			usage = &oauthUsageSummary{Provider: antigravityauth.ChannelType, Windows: []oauthUsageWindow{}}
		}
		if usage != nil {
			usage.Credits = credential.Credits.Clone()
		}
		return channelOAuthMetadata{
			antigravityPaidTier: credential.PaidTier.DisplayName(),
			oauthUsage:          usage,
			tracksQuotaCost:     true,
			quotaUsage:          oauthcost.EffectiveUsage(credential.QuotaCostUsage, credential.OAuthUsage),
		}
	}
	if cfg.UsesXAIOAuth() {
		credential, err := xaiauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return channelOAuthMetadata{}
		}
		usage, _, _ := persistedOAuthUsage(credential.OAuthUsage, xaiauth.ChannelType)
		return channelOAuthMetadata{
			xaiEmail:             credential.Identity().Email,
			xaiSubscriptionTier:  strings.TrimSpace(credential.SubscriptionTier),
			xaiEntitlementStatus: strings.TrimSpace(credential.EntitlementStatus),
			oauthUsage:           usage,
			tracksQuotaCost:      true,
			quotaUsage:           oauthcost.EffectiveUsage(credential.QuotaCostUsage, credential.OAuthUsage),
		}
	}
	if cfg.UsesAnthropicOAuth() {
		credential, err := anthropicauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return channelOAuthMetadata{}
		}
		active, activeSampledAt, _ := persistedOAuthUsage(credential.OAuthUsage, anthropicauth.ChannelType)
		passiveSampledAt := ""
		if credential.PassiveUsage != nil {
			passiveSampledAt = credential.PassiveUsage.SampledAt
		}
		quotaUsage := oauthcost.EffectiveUsage(credential.QuotaCostUsage, credential.OAuthUsage)
		usage := latestOAuthUsage(
			active, activeSampledAt, anthropicPassiveUsageSummary(credential), passiveSampledAt, quotaUsage,
		)
		return channelOAuthMetadata{
			anthropicPlanType: strings.TrimSpace(credential.PlanType),
			oauthUsage:        usage,
			tracksQuotaCost:   true,
			quotaUsage:        quotaUsage,
		}
	}
	if cfg.UsesZAIOAuth() {
		credential, err := zaiauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return channelOAuthMetadata{}
		}
		usage, _, _ := persistedOAuthUsage(credential.OAuthUsage, zaiauth.ChannelType)
		return channelOAuthMetadata{oauthUsage: usage}
	}
	if cfg.UsesLoomySession() {
		credential, err := loomyauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return channelOAuthMetadata{}
		}
		usage, _, _ := persistedOAuthUsage(credential.OAuthUsage, loomyauth.ChannelType)
		// 签到独立于额度快照；余额请求失败也要向列表和详情返回已确认日期。
		return channelOAuthMetadata{oauthUsage: usage, loomyLastCheckinDay: credential.LastCheckinDay}
	}
	if cfg.UsesAccioOAuth() {
		credential, err := accioauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return channelOAuthMetadata{}
		}
		usage, _, _ := persistedOAuthUsage([]byte(credential.OAuthUsage), accioauth.ChannelType)
		return channelOAuthMetadata{oauthUsage: usage}
	}
	if cfg.UsesQoderOAuth() {
		credential, err := qoderauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return channelOAuthMetadata{}
		}
		usage, _, _ := persistedOAuthUsage([]byte(credential.OAuthUsage), qoderauth.ChannelType)
		return channelOAuthMetadata{oauthUsage: usage, qoderInternational: credential.Region == "global"}
	}
	if cfg.UsesCodeBuddyOAuth() {
		credential, err := codebuddyauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return channelOAuthMetadata{}
		}
		usage, _, _ := persistedOAuthUsage([]byte(credential.OAuthUsage), codebuddyauth.ChannelType)
		return channelOAuthMetadata{
			oauthUsage:             usage,
			codeBuddyEnterprise:    credential.EnterpriseID != "",
			codeBuddyInternational: credential.IsInternational(),
		}
	}
	if cfg.UsesCursorOAuth() {
		credential, err := cursorauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return channelOAuthMetadata{}
		}
		usage, _, _ := persistedOAuthUsage(credential.OAuthUsage, cursorauth.ChannelType)
		return channelOAuthMetadata{oauthUsage: usage}
	}
	if !cfg.UsesCodexOAuth() {
		return channelOAuthMetadata{}
	}
	credential, err := codexauth.ParseCredential([]byte(cfg.OAuthCredential))
	if err != nil {
		return channelOAuthMetadata{}
	}
	active, activeSampledAt, _ := persistedOAuthUsage(credential.OAuthUsage, codexauth.ChannelType)
	passiveSampledAt := ""
	if credential.PassiveUsage != nil {
		passiveSampledAt = credential.PassiveUsage.SampledAt
	}
	quotaUsage := oauthcost.EffectiveUsage(credential.QuotaCostUsage, credential.OAuthUsage)
	usage := latestOAuthUsage(
		active, activeSampledAt, codexPassiveUsageSummary(credential), passiveSampledAt, quotaUsage,
	)
	metadata := channelOAuthMetadata{
		planType:        credential.PlanType,
		oauthUsage:      usage,
		tracksQuotaCost: true,
		quotaUsage:      quotaUsage,
	}
	if until, ok := credential.SubscriptionActiveUntil(); ok {
		metadata.subscriptionActiveUntil = &until
	}
	return metadata
}

/**
 * @brief 返回管理接口展示的实际上游模型冷却。
 * @param cooldowns 渠道的模型冷却和内部额度窗口。
 * @param now 判断冷却是否仍有效的时间。
 * @return 按模型名称排序的有效冷却。
 */
func activeModelCooldownInfos(cooldowns map[string]time.Time, now time.Time) []ModelCooldownInfo {
	infos := make([]ModelCooldownInfo, 0, len(cooldowns))
	for modelName, until := range cooldowns {
		if modelName == model.AccioQuotaWindowModel || !until.After(now) {
			continue
		}
		u := until
		infos = append(infos, ModelCooldownInfo{
			Model:               modelName,
			CooldownUntil:       &u,
			CooldownRemainingMS: int64(until.Sub(now) / time.Millisecond),
		})
	}
	sort.Slice(infos, func(i, j int) bool {
		return infos[i].Model < infos[j].Model
	})
	return infos
}

// HandleChannelsFilterOptions 返回渠道筛选下拉的全集（渠道名/模型），
// 仅按 type/status 联动，与列表分页/搜索/模型筛选解耦。
// GET /admin/channels/filter-options?type=&status=
func (s *Server) HandleChannelsFilterOptions(c *gin.Context) {
	cfgs, err := s.store.ListConfigs(c.Request.Context())
	if err != nil {
		RespondError(c, http.StatusInternalServerError, err)
		return
	}

	status := strings.TrimSpace(c.Query("status"))
	now := time.Now()
	var cooldowns channelCooldownSnapshot
	if status == "cooldown" {
		cooldowns = s.loadChannelCooldownSnapshot(c.Request.Context(), cfgs, now)
	}
	cfgs = filterChannelOptionConfigs(
		cfgs,
		strings.TrimSpace(c.Query("protocol")),
		status,
		cooldowns,
		now,
	)
	RespondJSON(c, http.StatusOK, buildChannelFilterOptions(cfgs))
}

// HandleCheckDuplicateChannel 检测渠道是否与已有渠道重复
// POST /admin/channels/check-duplicate
// 判断条件：任意规范化 URL 与已有渠道相交。
func (s *Server) HandleCheckDuplicateChannel(c *gin.Context) {
	var req CheckDuplicateRequest
	if err := BindAndValidate(c, &req); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	// 构建新渠道 URL 集合（去除空行）
	newURLSet := make(map[string]struct{}, len(req.URLs))
	for _, entry := range req.URLs {
		newURLSet[entry.RuntimeURL()] = struct{}{}
	}

	cfgs, err := s.store.ListConfigs(c.Request.Context())
	if err != nil {
		RespondError(c, http.StatusInternalServerError, err)
		return
	}

	var duplicates []DuplicateChannelInfo
	for _, cfg := range cfgs {
		// 遍历已有渠道的 URL 行，检查是否与新渠道 URL 有交集
		for _, line := range cfg.GetURLs() {
			if _, ok := newURLSet[line]; ok {
				duplicates = append(duplicates, DuplicateChannelInfo{
					ID:   cfg.ID,
					Name: cfg.Name,
					URLs: cfg.URLs.Clone(),
				})
				break // 同一渠道只报告一次
			}
		}
	}

	if duplicates == nil {
		duplicates = []DuplicateChannelInfo{}
	}
	RespondJSON(c, http.StatusOK, CheckDuplicateResponse{Duplicates: duplicates})
}

// 创建新渠道
func (s *Server) handleCreateChannel(c *gin.Context) {
	var req ChannelRequest
	if err := BindAndValidate(c, &req); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	if req.forbiddenCredentialFields {
		RespondErrorMsg(c, http.StatusConflict, "credential fields must be submitted through management_account")
		return
	}
	if req.managementAccountSet && req.AuthType != model.AuthTypeAPIKey {
		RespondErrorMsg(c, http.StatusConflict, "OAuth channels cannot use management_account")
		return
	}
	if req.managementAccountSet && hasOpenCodeURL(req.URLs) {
		RespondErrorMsg(c, http.StatusConflict, "OpenCode channels cannot use management_account")
		return
	}
	if !model.UsesAPIKeyCredentials(req.AuthType) {
		RespondErrorMsg(c, http.StatusBadRequest, "OAuth channels must be created by login or credential import")
		return
	}

	keyStrategy := strings.TrimSpace(req.KeyStrategy)
	if keyStrategy == "" {
		keyStrategy = model.KeyStrategySequential // 默认策略
	}

	now := time.Now()
	apiKeyEntries := req.normalizeAPIKeys()
	keysToCreate := make([]*model.APIKey, 0, len(apiKeyEntries))
	for i, entry := range apiKeyEntries {
		keysToCreate = append(keysToCreate, &model.APIKey{
			KeyIndex:        i,
			APIKey:          entry.APIKey,
			Note:            entry.Note,
			AllowedModels:   append([]string(nil), entry.AllowedModels...),
			DetectedModels:  append([]string(nil), entry.DetectedModels...),
			ModelScopeAuto:  entry.ModelScopeAuto,
			ModelScopeEmpty: entry.ModelScopeEmpty,
			KeyStrategy:     keyStrategy,
			Disabled:        entry.ModelScopeEmpty,
			CostMultiplier:  apiKeyCostMultiplier(entry),
			Priority:        apiKeyPriority(entry),
			Weight:          submittedWeight(entry.Weight),
			CreatedAt:       model.JSONTime{Time: now},
			UpdatedAt:       model.JSONTime{Time: now},
		})
	}
	created, err := s.store.CreateConfigWithAPIKeys(c.Request.Context(), req.ToConfig(), keysToCreate)
	if err != nil {
		RespondError(c, http.StatusInternalServerError, err)
		return
	}
	defer s.InvalidateChannelListCache()
	if req.managementAccountSet {
		if _, err := s.channelManagement.SaveSettings(c.Request.Context(), created, req.ManagementAccount); err != nil {
			s.rollbackCreatedChannel(c.Request.Context(), created.ID)
			respondChannelManagementError(c, err)
			return
		}
	}

	RespondJSON(c, http.StatusCreated, created)
}

// HandleChannelByID 处理单个渠道的CRUD操作
func (s *Server) HandleChannelByID(c *gin.Context) {
	id, err := ParseInt64Param(c, "id")
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid channel id")
		return
	}

	// [INFO] Linus风格：直接switch，删除不必要的抽象
	switch c.Request.Method {
	case "GET":
		s.handleGetChannel(c, id)
	case "PUT":
		s.handleUpdateChannel(c, id)
	case "DELETE":
		s.handleDeleteChannel(c, id)
	default:
		RespondErrorMsg(c, 405, "method not allowed")
	}
}

/**
 * @brief 按 ID 获取管理端渠道详情；models=names 仅返回去重请求名，跳过 Key 与额度查询。
 * @param c 管理接口上下文。
 * @param id 渠道 ID。
 */
func (s *Server) handleGetChannel(c *gin.Context, id int64) {
	cfg, err := s.store.GetConfig(c.Request.Context(), id)
	if err != nil {
		RespondError(c, http.StatusNotFound, fmt.Errorf("channel not found"))
		return
	}
	if c.Query("models") == "names" {
		names, _ := channelRequestNames(cfg.ModelEntries, len(cfg.ModelEntries))
		RespondJSON(c, http.StatusOK, names)
		return
	}
	keys, err := s.getAPIKeys(c.Request.Context(), id)
	if err != nil {
		RespondError(c, http.StatusInternalServerError, err)
		return
	}
	detail, err := s.buildChannelDetail(c.Request.Context(), cfg, keys)
	if err != nil {
		RespondError(c, http.StatusInternalServerError, err)
		return
	}

	RespondJSON(c, http.StatusOK, detail)
}

/**
 * @brief 构建渠道详情及持久化 Codex 刷新恢复提示
 * @param ctx 数据查询上下文
 * @param cfg 当前渠道配置；会补齐显示用重定向模型
 * @param apiKeys 与配置一起读取的 Key 列表
 * @return 供管理端展示的渠道详情
 * @return 查询失败时返回错误
 */
func (s *Server) buildChannelDetail(ctx context.Context, cfg *model.Config, apiKeys []*model.APIKey) (ChannelWithCooldown, error) {
	// 填充空的重定向模型为请求模型（方便前端编辑时显示）
	fillChannelRedirectModels(cfg)

	allModelCooldowns, err := s.getAllModelCooldowns(ctx)
	if err != nil {
		log.Printf("[WARN] 查询渠道模型冷却状态失败 (channel=%d): %v", cfg.ID, err)
		allModelCooldowns = make(map[int64]map[string]time.Time)
	}

	now := time.Now()
	metadata := []channelOAuthMetadata{channelOAuthMetadataFromCredential(cfg)}
	s.attachChannelQuotaCosts(ctx, []*model.Config{cfg}, metadata, now)
	detail := metadata[0].channelView(cfg)
	detail.CodexRequiresReauthorization, err = s.codexCredentials.requiresReauthorization(ctx, cfg)
	if err != nil {
		return ChannelWithCooldown{}, err
	}
	detail.ManagementAccount = s.managementAccountView(cfg)
	detail.KeyStrategy = channelKeyStrategy(apiKeys)
	modelCooldowns := mergeAntigravityStandardQuota(allModelCooldowns[cfg.ID], cfg, now)
	if cfg.UsesAccioOAuth() {
		detail.applyChannelCooldown(time.Unix(cfg.CooldownUntil, 0), modelCooldowns, now)
	}
	detail.ModelCooldowns = activeModelCooldownInfos(modelCooldowns, now)
	applyProtocolProbeRetrySummary(&detail, s.protocolCapabilities.unsupportedRetrySummaries(now)[cfg.ID], now)
	return detail, nil
}

// handleGetChannelKeys 获取渠道的所有 API Keys
// GET /admin/channels/{id}/keys
func (s *Server) handleGetChannelKeys(c *gin.Context, id int64) {
	ctx := c.Request.Context()
	cfg, err := s.store.GetConfig(ctx, id)
	if err != nil {
		RespondError(c, http.StatusNotFound, fmt.Errorf("channel not found"))
		return
	}
	apiKeys, err := s.getAPIKeys(ctx, id)
	if err != nil {
		RespondError(c, http.StatusInternalServerError, err)
		return
	}
	apiKeys, err = channelKeysForAdmin(cfg, apiKeys)
	if err != nil {
		RespondError(c, http.StatusInternalServerError, err)
		return
	}
	RespondJSON(c, http.StatusOK, apiKeys)
}

func channelKeysForAdmin(cfg *model.Config, storedKeys []*model.APIKey) ([]*model.APIKey, error) {
	if cfg == nil || !cfg.UsesOAuth() {
		if storedKeys == nil {
			return make([]*model.APIKey, 0), nil
		}
		return storedKeys, nil
	}

	accessToken, note, err := oauthSyntheticKeyFields(cfg)
	if err != nil {
		return nil, err
	}

	return []*model.APIKey{{
		ChannelID:      cfg.ID,
		KeyIndex:       0,
		APIKey:         util.MaskAPIKey(accessToken),
		Note:           note,
		KeyStrategy:    model.KeyStrategySequential,
		CostMultiplier: cfg.CostMultiplier,
	}}, nil
}

/**
 * @brief 为凭证渠道的合成 Key 行取得认证材料与提供商备注。
 * @param cfg 本次操作使用的渠道配置及私有凭证快照。
 * @return 依次返回原始认证值、备注和错误；解析失败返回错误，不支持的类型返回两个空字符串和 nil。
 * @note 认证值仅用于内部处理；向外展示前必须按权限掩码。
 */
func oauthSyntheticKeyFields(cfg *model.Config) (accessToken, note string, err error) {
	switch {
	case cfg.UsesLoomySession():
		credential, err := loomyauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return "", "", err
		}
		return credential.Session, "Loomy session", nil
	case cfg.UsesAccioOAuth():
		credential, err := accioauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return "", "", err
		}
		return credential.AccessToken, "Accio OAuth AT", nil
	case cfg.UsesQoderOAuth():
		credential, err := qoderauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return "", "", err
		}
		return credential.AccessToken, "Qoder OAuth AT", nil
	case cfg.UsesCodeBuddyOAuth():
		credential, err := codebuddyauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return "", "", err
		}
		return credential.AccessToken, "CodeBuddy OAuth AT", nil
	case cfg.UsesCodexOAuth():
		credential, err := codexauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return "", "", err
		}
		return credential.AccessToken, codexCredentialKeyNote(credential), nil
	case cfg.UsesAntigravityOAuth():
		credential, err := antigravityauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return "", "", err
		}
		return credential.AccessToken, "Antigravity OAuth AT", nil
	case cfg.UsesXAIOAuth():
		credential, err := xaiauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return "", "", err
		}
		return credential.AccessToken, "xAI OAuth AT", nil
	case cfg.UsesAnthropicOAuth():
		credential, err := anthropicauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return "", "", err
		}
		return credential.AccessToken, "Anthropic OAuth AT", nil
	case cfg.UsesZAIOAuth():
		credential, err := zaiauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return "", "", err
		}
		if credential.APIKey == "" {
			return credential.JWTToken, "ZCode 登录", nil
		}
		return credential.APIKey, "Z.ai Coding Plan Key", nil
	case cfg.UsesCursorOAuth():
		credential, err := cursorauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return "", "", err
		}
		return credential.AccessToken, "Cursor session", nil
	case cfg.UsesVertexOAuth():
		credential, err := vertexauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return "", "", err
		}
		return credential.Email, "Vertex Service Account", nil
	}
	return "", "", nil
}

func codexCredentialKeyNote(credential *codexauth.Credential) string {
	if credential != nil && credential.IsPersonalAccessToken() {
		return "Codex Personal Access Token"
	}
	return "Codex OAuth AT"
}

// getChannelModelStats 返回渠道当天的按模型轻量统计，供渠道编辑器使用。
func (s *Server) getChannelModelStats(ctx context.Context, id int64) ([]ChannelModelStats, error) {
	params := &PaginationParams{Range: "today"}
	startTime, endTime := params.GetTimeRange()
	filter := &model.LogFilter{
		ChannelID: &id,
		LogSource: model.LogSourceProxy,
	}
	stats, err := s.statsCache.GetStatsLite(ctx, startTime, endTime, filter)
	if err != nil {
		return nil, err
	}
	result := make([]ChannelModelStats, 0, len(stats))
	for _, entry := range stats {
		result = append(result, ChannelModelStats{
			Model:                   entry.Model,
			Success:                 entry.Success,
			Error:                   entry.Error,
			Total:                   entry.Total,
			AvgFirstByteTimeSeconds: entry.AvgFirstByteTimeSeconds,
			AvgDurationSeconds:      entry.AvgDurationSeconds,
		})
	}
	return result, nil
}

// HandleURLDisable 手动禁用渠道的指定URL
// POST /admin/channels/:id/url-disable
func (s *Server) HandleURLDisable(c *gin.Context) {
	s.handleURLToggle(c, true)
}

// HandleURLEnable 重新启用渠道的指定URL
// POST /admin/channels/:id/url-enable
func (s *Server) HandleURLEnable(c *gin.Context) {
	s.handleURLToggle(c, false)
}

func (s *Server) handleURLToggle(c *gin.Context, disable bool) {
	id, err := ParseInt64Param(c, "id")
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid channel id")
		return
	}

	var req struct {
		URL string `json:"url" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "url is required")
		return
	}

	cfg, err := s.store.GetConfig(c.Request.Context(), id)
	if err != nil {
		RespondErrorMsg(c, http.StatusNotFound, "channel not found")
		return
	}

	// 验证URL属于该渠道
	urls := cfg.GetURLs()
	if !slices.Contains(urls, req.URL) {
		RespondErrorMsg(c, http.StatusBadRequest, "url not found in channel")
		return
	}

	s.disabledURLSyncMu.Lock()
	defer s.disabledURLSyncMu.Unlock()
	if err := s.store.SetURLDisabled(c.Request.Context(), id, req.URL, disable); err != nil {
		RespondErrorMsg(c, http.StatusInternalServerError, "persist url state failed")
		return
	}

	if disable {
		s.urlSelector.DisableURL(id, req.URL)
	} else {
		s.urlSelector.EnableURL(id, req.URL)
	}

	RespondJSON(c, http.StatusOK, gin.H{"ok": true})
}

// HandleAPIKeyDisable 手动禁用渠道的指定 API Key
// POST /admin/channels/:id/key-disable
func (s *Server) HandleAPIKeyDisable(c *gin.Context) {
	s.handleAPIKeyToggle(c, true)
}

// HandleAPIKeyEnable 重新启用渠道的指定 API Key
// POST /admin/channels/:id/key-enable
func (s *Server) HandleAPIKeyEnable(c *gin.Context) {
	s.handleAPIKeyToggle(c, false)
}

func (s *Server) handleAPIKeyToggle(c *gin.Context, disable bool) {
	id, err := ParseInt64Param(c, "id")
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid channel id")
		return
	}

	var req struct {
		KeyIndex *int `json:"key_index"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "key_index is required")
		return
	}
	if req.KeyIndex == nil || *req.KeyIndex < 0 {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid key_index")
		return
	}
	keyIndex := *req.KeyIndex
	if !s.requireMutableAPIKeys(c, id) {
		return
	}

	key, err := s.store.GetAPIKey(c.Request.Context(), id, keyIndex)
	if err != nil {
		RespondErrorMsg(c, http.StatusNotFound, "api key not found")
		return
	}

	ctx := c.Request.Context()
	if key.ModelScopeEmpty && disable {
		// Once an operator explicitly disables an automatically emptied key,
		// the disabled state is manual. Clear the automatic marker so model
		// discovery will not treat this key as a usable fallback later.
		scope := model.APIKeyModelScope{
			AllowedModels:   append([]string(nil), key.AllowedModels...),
			DetectedModels:  append([]string(nil), key.DetectedModels...),
			ModelScopeAuto:  key.ModelScopeAuto,
			ModelScopeEmpty: false,
			Disabled:        true,
		}
		if err := s.store.UpdateAPIKeyModelScopes(ctx, id, map[int]model.APIKeyModelScope{keyIndex: scope}); err != nil {
			RespondErrorMsg(c, http.StatusInternalServerError, "persist key model scope state failed")
			return
		}
	} else if !disable && key.ModelScopeEmpty {
		// An empty model scope is an automatic safety disable caused by a
		// channel model-list change. An explicit enable clears that automatic
		// marker atomically with the disabled flag. Keep any persisted allowlist
		// if one exists (the normal empty-scope state has none).
		scope := model.APIKeyModelScope{
			AllowedModels:   append([]string(nil), key.AllowedModels...),
			DetectedModels:  append([]string(nil), key.DetectedModels...),
			ModelScopeAuto:  key.ModelScopeAuto,
			ModelScopeEmpty: false,
			Disabled:        false,
		}
		if err := s.store.UpdateAPIKeyModelScopes(ctx, id, map[int]model.APIKeyModelScope{keyIndex: scope}); err != nil {
			RespondErrorMsg(c, http.StatusInternalServerError, "persist key model scope state failed")
			return
		}
	} else if err := s.store.SetAPIKeyDisabled(ctx, id, keyIndex, disable); err != nil {
		RespondErrorMsg(c, http.StatusInternalServerError, "persist key disabled state failed")
		return
	}

	s.InvalidateAPIKeysCache(id)
	s.invalidateCooldownCache()
	s.InvalidateChannelListCache()

	RespondJSON(c, http.StatusOK, gin.H{"ok": true})
}

func (s *Server) handleUpdateChannelModelDisabled(c *gin.Context, cfg *model.Config, version, modelName string, disabled bool) {
	modelName = strings.TrimSpace(modelName)
	if modelName == "" {
		RespondErrorMsg(c, http.StatusBadRequest, "model cannot be empty")
		return
	}

	found := false
	changed := false
	for i := range cfg.ModelEntries {
		if strings.EqualFold(cfg.ModelEntries[i].Model, modelName) {
			found = true
			if cfg.ModelEntries[i].Disabled != disabled {
				cfg.ModelEntries[i].Disabled = disabled
				changed = true
			}
		}
	}
	if !found {
		RespondErrorMsg(c, http.StatusNotFound, "model not found")
		return
	}

	if !changed {
		RespondJSON(c, http.StatusOK, cfg)
		return
	}

	upd, err := s.store.UpdateChannelIfEditVersion(c.Request.Context(), cfg.ID, cfg, nil, false, version, nil)
	if err != nil {
		respondChannelEditError(c, err)
		return
	}

	s.InvalidateAPIKeysCache(cfg.ID)
	s.InvalidateChannelListCache()
	RespondJSON(c, http.StatusOK, upd)
}

/**
 * @brief 判断客户端的强 ETag 或通配符是否匹配本次读取的编辑配置。
 * @param headers 请求头；未携带 If-Match 的客户端可直接编辑。
 * @param version 当前编辑快照的不透明摘要。
 * @return 满足前提条件时为 true。
 */
func matchesChannelEditVersion(headers http.Header, version string) bool {
	values := headers.Values("If-Match")
	if len(values) == 0 {
		return true
	}
	current := `"` + version + `"`
	for _, line := range values {
		for tag := range strings.SplitSeq(line, ",") {
			if tag = strings.TrimSpace(tag); tag == current || tag == "*" {
				return true
			}
		}
	}
	return false
}

/**
 * @brief 将渠道编辑冲突映射为条件请求或普通请求对应的 HTTP 响应。
 * @param c 当前 HTTP 请求。
 * @param err 读取或提交编辑快照时的错误。
 */
func respondChannelEditError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, model.ErrChannelNotFound):
		RespondErrorMsg(c, http.StatusNotFound, "channel not found")
	case errors.Is(err, storage.ErrChannelEditConflict):
		status := http.StatusConflict
		if len(c.Request.Header.Values("If-Match")) != 0 {
			status = http.StatusPreconditionFailed
		}
		RespondErrorMsg(c, status, "channel configuration changed; reopen the editor")
	default:
		RespondError(c, http.StatusInternalServerError, err)
	}
}

// 更新渠道
/**
 * @brief 更新渠道开关、单个模型状态或完整编辑表单。
 * @param c 管理请求、编辑版本和响应上下文。
 * @param id 目标渠道 ID。
 * @note 完整编辑省略连通性检测字段时保留原值，并通过编辑版本检查并发修改。
 */
func (s *Server) handleUpdateChannel(c *gin.Context, id int64) {
	// 解析请求为通用map以支持部分更新
	var rawReq map[string]any
	if err := c.ShouldBindJSON(&rawReq); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid request format")
		return
	}

	existing, oldKeys, version, err := s.store.GetChannelEditSnapshot(c.Request.Context(), id)
	if err != nil {
		respondChannelEditError(c, err)
		return
	}
	if !matchesChannelEditVersion(c.Request.Header, version) {
		RespondErrorMsg(c, http.StatusPreconditionFailed, "channel configuration changed; reopen the editor")
		return
	}

	// 检查是否为简单的enabled字段更新
	if len(rawReq) == 1 {
		if enabled, ok := rawReq["enabled"].(bool); ok {
			var upd *model.Config
			if len(c.Request.Header.Values("If-Match")) == 0 {
				upd, err = s.store.UpdateChannelEnabled(c.Request.Context(), id, enabled)
			} else {
				existing.Enabled = enabled
				upd, err = s.store.UpdateChannelIfEditVersion(c.Request.Context(), id, existing, nil, false, version, nil)
			}
			if err != nil {
				respondChannelEditError(c, err)
				return
			}
			if enabled {
				s.clearAllChannelCooldowns(c.Request.Context(), id)
			}
			if upd.UsesXAIOAuth() {
				s.xaiCredentials.invalidate(id)
			}
			// enabled 状态变更影响渠道选择，必须立即失效缓存
			s.InvalidateChannelListCache()
			RespondJSON(c, http.StatusOK, upd)
			return
		}
	}

	if len(rawReq) == 2 {
		modelName, hasModel := rawReq["model"].(string)
		disabled, hasDisabled := rawReq["disabled"].(bool)
		if hasModel && hasDisabled {
			s.handleUpdateChannelModelDisabled(c, existing, version, modelName, disabled)
			return
		}
	}

	// 处理完整更新：重新序列化为ChannelRequest
	reqBytes, err := sonic.Marshal(rawReq)
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid request format")
		return
	}

	var req ChannelRequest
	if err := sonic.Unmarshal(reqBytes, &req); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid request format")
		return
	}
	if !req.oauthQuotaPassthroughSet {
		req.OAuthQuotaPassthrough = existing.OAuthQuotaPassthrough
	}
	rawAuthType := strings.TrimSpace(req.AuthType)
	if rawAuthType == "" {
		req.AuthType = existing.GetAuthType()
	} else {
		req.AuthType = model.NormalizeAuthType(rawAuthType)
		if req.AuthType == "" {
			RespondErrorMsg(c, http.StatusBadRequest, "invalid auth_type")
			return
		}
	}
	if req.forbiddenCredentialFields {
		RespondErrorMsg(c, http.StatusConflict, "credential fields must be submitted through management_account")
		return
	}
	if req.managementAccountSet && req.AuthType != model.AuthTypeAPIKey {
		RespondErrorMsg(c, http.StatusConflict, "OAuth channels cannot use management_account")
		return
	}
	if req.managementAccountSet {
		if req.ManagementAccount == nil {
			RespondErrorMsg(c, http.StatusBadRequest, "invalid management account")
			return
		}
	}
	req.APIKeys = req.normalizeAPIKeys()
	if existing.UsesOAuth() {
		if req.AuthType != existing.GetAuthType() {
			RespondErrorMsg(c, http.StatusConflict, "OAuth channel auth_type is read-only")
			return
		}
		// 合成 Key 行最多一条，只用于回传倍率，永不落库（见下方 UpdateConfig 后的 OAuth 分支，
		// 以及 ToConfig 只取 APIKeys[0].CostMultiplier）。
		// 只校验形状不校验具体值：后台自动刷新会在编辑器打开期间轮换 AT，
		// 比对当前掩码值会把正常保存误判成改写凭证（保存报 409）。
		// 掩码不可逆，任何掩码形状的值都无法还原成可用凭证。
		if len(req.APIKeys) > 1 {
			RespondErrorMsg(c, http.StatusConflict, "OAuth channel accepts at most one synthetic API key row")
			return
		}
		if len(req.APIKeys) == 1 && !util.IsMaskedAPIKey(req.APIKeys[0].APIKey) {
			RespondErrorMsg(c, http.StatusConflict, "OAuth channel API keys are read-only")
			return
		}
		if _, submitted := rawReq["key_strategy"]; submitted {
			RespondErrorMsg(c, http.StatusConflict, "OAuth channel key strategy is read-only")
			return
		}
	}
	if existing.UsesXAIOAuth() {
		for _, field := range []string{"oauth_credential", "credential", "access_token", "refresh_token", "id_token"} {
			if _, submitted := rawReq[field]; submitted {
				RespondErrorMsg(c, http.StatusConflict, "xAI OAuth credential is read-only")
				return
			}
		}
	}
	if req.Weight == nil {
		weight := existing.Weight
		req.Weight = &weight
	}
	if req.ReachabilityEnabled == nil {
		req.ReachabilityEnabled = &existing.ReachabilityEnabled
	}
	if req.ReachabilityIntervalMinutes == nil {
		req.ReachabilityIntervalMinutes = &existing.ReachabilityIntervalMinutes
	}
	if !existing.UsesOAuth() {
		preserveOmittedAPIKeyMetadata(req.APIKeys, oldKeys)
	}
	// Normalize submitted scopes before validation so a stale editor cannot
	// resurrect models that were removed from the channel in the meantime.
	normalizeAPIKeyScopesForModels(req.APIKeys, req.Models)
	req.APIKey = strings.Join(apiKeyStrings(req.APIKeys), ",")

	if err := req.Validate(); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, err.Error())
		return
	}
	// Judge the normalized URLs: percent-encoded raw paths must not bypass this guard.
	if req.managementAccountSet && hasOpenCodeURL(req.URLs) {
		RespondErrorMsg(c, http.StatusConflict, "OpenCode channels cannot use management_account")
		return
	}
	var mergeManagement func(string) (string, error)
	managementChanged := false
	if req.managementAccountSet {
		// Sub2API login creates a real upstream session. Run it only after every
		// local channel field has passed validation, so rejected edits have no
		// remote side effects.
		candidate := req.ToConfig()
		candidate.ID = existing.ID
		candidate.OAuthCredential = existing.OAuthCredential
		resolvedManagement, resolveErr := s.channelManagement.resolveChannelManagementInput(
			c.Request.Context(), candidate, req.ManagementAccount,
		)
		if resolveErr != nil {
			respondChannelManagementError(c, resolveErr)
			return
		}
		_, nextManagement, mergeErr := mergeChannelManagementSettings(existing.OAuthCredential, resolvedManagement)
		if mergeErr != nil {
			RespondErrorMsg(c, http.StatusBadRequest, "invalid management account")
			return
		}
		managementChanged = nextManagement != existing.OAuthCredential
		mergeManagement = func(current string) (string, error) {
			_, raw, err := mergeChannelManagementSettings(current, resolvedManagement)
			return raw, err
		}
	}

	newKeys := req.APIKeys
	keyStrategy := strings.TrimSpace(req.KeyStrategy)
	if keyStrategy == "" {
		keyStrategy = channelKeyStrategy(oldKeys)
	}

	// OAuth 合成 Key 仅回传倍率，不参与实际 API Key 变更判断。
	keyChanged := !existing.UsesOAuth() && len(oldKeys) != len(newKeys)
	if !keyChanged {
		for i, oldKey := range oldKeys {
			if i >= len(newKeys) || oldKey.APIKey != newKeys[i].APIKey {
				keyChanged = true
				break
			}
		}
	}

	routingChanged, otherKeyMetadataChanged := false, false
	if !keyChanged {
		for i, oldKey := range oldKeys {
			if newKeys[i].CostMultiplier == nil {
				newKeys[i].CostMultiplier = &oldKey.CostMultiplier
			}
			key := newKeys[i]
			routingChanged = routingChanged || apiKeyPriority(key) != oldKey.Priority ||
				submittedWeight(key.Weight) != oldKey.Weight
			otherKeyMetadataChanged = otherKeyMetadataChanged || oldKey.Note != key.Note ||
				apiKeyCostMultiplier(key) != oldKey.CostMultiplier ||
				!slices.Equal(oldKey.AllowedModels, key.AllowedModels) ||
				!slices.Equal(oldKey.DetectedModels, key.DetectedModels) ||
				oldKey.ModelScopeEmpty != key.ModelScopeEmpty || oldKey.ModelScopeAuto != key.ModelScopeAuto
		}
	}
	strategyChanged := len(oldKeys) > 0 && keyStrategy != channelKeyStrategy(oldKeys)

	// OAuth 渠道倍率经合成 Key 行回传；未提交时保留现值，避免 UpdateConfig 无条件覆盖成 0。
	if existing.UsesOAuth() {
		if len(req.APIKeys) == 0 || req.APIKeys[0].CostMultiplier == nil {
			multiplier := existing.CostMultiplier
			if len(req.APIKeys) == 0 {
				req.APIKeys = []ChannelAPIKeyRequest{{CostMultiplier: &multiplier}}
			} else {
				req.APIKeys[0].CostMultiplier = &multiplier
			}
		}
	}

	var apiKeys []*model.APIKey
	if keyChanged || routingChanged || otherKeyMetadataChanged || strategyChanged {
		// 同值 Key 的运行状态由存储在事务内合并。

		// 批量创建新的API Keys（优化：单次事务插入替代循环单条插入）
		now := time.Now()
		apiKeys = make([]*model.APIKey, 0, len(newKeys))
		for i, key := range newKeys {

			index := i
			if !keyChanged {
				index = oldKeys[i].KeyIndex
			}
			apiKeys = append(apiKeys, &model.APIKey{
				ChannelID:       id,
				KeyIndex:        index,
				APIKey:          key.APIKey,
				Note:            key.Note,
				AllowedModels:   append([]string(nil), key.AllowedModels...),
				DetectedModels:  append([]string(nil), key.DetectedModels...),
				ModelScopeAuto:  key.ModelScopeAuto,
				ModelScopeEmpty: key.ModelScopeEmpty,
				KeyStrategy:     keyStrategy,
				Disabled:        key.ModelScopeEmpty,
				CostMultiplier:  apiKeyCostMultiplier(key),
				Priority:        apiKeyPriority(key),
				Weight:          submittedWeight(key.Weight),
				CreatedAt:       model.JSONTime{Time: now},
				UpdatedAt:       model.JSONTime{Time: now},
			})
		}
	}
	upd, err := s.store.UpdateChannelIfEditVersion(c.Request.Context(), id, req.ToConfig(), apiKeys, keyChanged, version, mergeManagement)
	if err != nil {
		respondChannelEditError(c, err)
		return
	}
	s.InvalidateChannelListCache()
	s.InvalidateAPIKeysCache(id)
	if existing.UsesXAIOAuth() {
		s.xaiCredentials.invalidate(id)
	}

	// 仅调整优先级或权重不代表凭据已经恢复，保留禁用和冷却状态。
	before, after := existing.Clone(), upd.Clone()
	routingChanged = routingChanged || before.Weight != after.Weight
	after.UpdatedAt = before.UpdatedAt
	after.Weight = before.Weight
	if !existing.UsesOAuth() {
		// API Key 渠道的旧渠道倍率会被 ToConfig 归一为 1，实际计费只读取 Key 倍率。
		after.CostMultiplier = before.CostMultiplier
	}
	routingOnly := routingChanged && !keyChanged && !strategyChanged &&
		!otherKeyMetadataChanged && !managementChanged &&
		reflect.DeepEqual(before, after)
	if !routingOnly {
		s.clearAllChannelCooldowns(c.Request.Context(), id)
	}
	if keyChanged || protocolCapabilityConfigChanged(existing, upd) {
		// URL、协议声明、转换模式或 Key 等可能已变化，只重新探测本渠道。
		s.protocolCapabilities.clearChannels(id)
	}

	// URL 更新后立即清理失效的 URL 状态（内存+数据库同步）
	s.urlSelector.PruneChannel(id, upd.GetURLs())
	// 同步清理数据库中已移除URL的禁用状态记录
	s.cleanupOrphanedURLStates(c.Request.Context(), id, upd.GetURLs())

	RespondJSON(c, http.StatusOK, upd)
}

func preserveOmittedAPIKeyMetadata(submitted []ChannelAPIKeyRequest, existing []*model.APIKey) {
	byValue := make(map[string]*model.APIKey, len(existing))
	for _, key := range existing {
		if key != nil {
			if _, seen := byValue[key.APIKey]; !seen {
				byValue[key.APIKey] = key
			}
		}
	}
	for i := range submitted {
		oldKey := byValue[submitted[i].APIKey]
		if i < len(existing) && existing[i] != nil && existing[i].APIKey == submitted[i].APIKey {
			oldKey = existing[i]
		}
		if oldKey != nil {
			// Old clients omit the source marker. Preserve it only when they
			// leave the scope intact; an explicit range edit is manual policy.
			if !submitted[i].modelScopeAutoSet {
				allowedChanged := submitted[i].allowedModelsSet &&
					(!slices.Equal(submitted[i].AllowedModels, oldKey.AllowedModels) || submitted[i].ModelScopeEmpty != oldKey.ModelScopeEmpty)
				detectedChanged := submitted[i].detectedModelsSet && !slices.Equal(submitted[i].DetectedModels, oldKey.DetectedModels)
				submitted[i].ModelScopeAuto = oldKey.ModelScopeAuto && !allowedChanged && !detectedChanged
			}
			if submitted[i].Priority == nil {
				priority := oldKey.Priority
				submitted[i].Priority = &priority
			}
			if submitted[i].Weight == nil {
				weight := oldKey.Weight
				submitted[i].Weight = &weight
			}
			if !submitted[i].detectedModelsSet {
				submitted[i].DetectedModels = append([]string(nil), oldKey.DetectedModels...)
			}
			if submitted[i].allowedModelsSet {
				continue
			}
			submitted[i].AllowedModels = append([]string(nil), oldKey.AllowedModels...)
			submitted[i].ModelScopeEmpty = oldKey.ModelScopeEmpty
		}
	}
}

// normalizeAPIKeyScopesForModels removes scopes that no longer exist in the
// submitted model table. This is the backend safety net for stale editors: a
// key rebuild must not reintroduce a model deleted from the channel.
func normalizeAPIKeyScopesForModels(keys []ChannelAPIKeyRequest, entries []model.ModelEntry) {
	configured := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		name := strings.ToLower(strings.TrimSpace(model.RoutingModelName(entry.Model)))
		if name != "" {
			configured[name] = struct{}{}
		}
	}
	for i := range keys {
		if keys[i].ModelScopeEmpty || len(keys[i].AllowedModels) == 0 {
			continue
		}
		kept := keys[i].AllowedModels[:0]
		for _, allowed := range keys[i].AllowedModels {
			name := strings.ToLower(strings.TrimSpace(model.RoutingModelName(allowed)))
			if _, ok := configured[name]; ok {
				kept = append(kept, allowed)
			}
		}
		keys[i].AllowedModels = kept
		if len(kept) == 0 {
			keys[i].ModelScopeEmpty = true
		}
	}
}

// resetAllChannelCooldowns 清除渠道、Key、模型和 URL 冷却，并立即失效相关缓存。
func (s *Server) resetAllChannelCooldowns(ctx context.Context, channelID int64) error {
	err := s.cooldownManager.ClearAllCooldowns(ctx, channelID)
	if err == nil {
		s.urlSelector.ClearCooldowns(channelID)
	}
	s.invalidateChannelRelatedCache(channelID)
	return err
}

// clearAllChannelCooldowns 用于配置更新后的尽力清理；失败不回滚已提交的配置。
func (s *Server) clearAllChannelCooldowns(ctx context.Context, channelID int64) {
	if err := s.resetAllChannelCooldowns(ctx, channelID); err != nil {
		log.Printf("[WARN] 清除渠道全部冷却状态失败 (channel=%d): %v", channelID, err)
	}
}

// 删除渠道
func (s *Server) handleDeleteChannel(c *gin.Context, id int64) {
	deleted, err := s.deleteChannelByID(c.Request.Context(), id)
	if err != nil {
		RespondError(c, http.StatusInternalServerError, err)
		return
	}
	if !deleted {
		RespondErrorMsg(c, http.StatusNotFound, "channel not found")
		return
	}

	s.InvalidateChannelListCache()
	// 删除渠道后必须同步失效该渠道的 API Keys 缓存，
	// 否则若后续以同 ID 重新创建渠道（显式主键路径，例如混合存储恢复），可能读到旧 keys。
	s.InvalidateAPIKeysCache(id)
	if err := s.reloadAuthTokensAfterChannelDeletion(); err != nil {
		log.Printf("渠道 %d 已删除，但 API 令牌限制热更新失败: %v", id, err)
		RespondError(c, http.StatusServiceUnavailable, err)
		return
	}
	RespondJSON(c, http.StatusOK, gin.H{"id": id})
}

// cleanupOrphanedURLStates 清理数据库中已移除URL的禁用状态记录，失败仅警告不影响主流程
func (s *Server) cleanupOrphanedURLStates(ctx context.Context, channelID int64, keepURLs []string) {

	if err := s.store.CleanupOrphanedURLStates(ctx, channelID, keepURLs); err != nil {
		log.Printf("[WARN] 清理孤立URL状态失败 (channel=%d, urls=%d): %v", channelID, len(keepURLs), err)
	}
}

func (s *Server) requireMutableAPIKeys(c *gin.Context, channelID int64) bool {
	cfg, err := s.store.GetConfig(c.Request.Context(), channelID)
	if err != nil {
		RespondError(c, http.StatusNotFound, err)
		return false
	}
	if cfg.UsesOAuth() {
		RespondErrorMsg(c, http.StatusConflict, "OAuth channel API keys are read-only")
		return false
	}
	return true
}

// HandleDeleteAPIKey 删除渠道下的单个Key，并保持key_index连续
func (s *Server) HandleDeleteAPIKey(c *gin.Context) {
	// 解析渠道ID
	channelID, err := ParseInt64Param(c, "id")
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid channel id")
		return
	}

	// 解析Key索引
	keyIndexStr := c.Param("keyIndex")
	keyIndex, err := strconv.Atoi(keyIndexStr)
	if err != nil || keyIndex < 0 {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid key index")
		return
	}

	ctx := c.Request.Context()
	if !s.requireMutableAPIKeys(c, channelID) {
		return
	}

	// 获取当前Keys，确认目标存在并计算剩余数量
	apiKeys, err := s.store.GetAPIKeys(ctx, channelID)
	if err != nil {
		RespondError(c, http.StatusNotFound, err)
		return
	}
	if len(apiKeys) == 0 {
		RespondErrorMsg(c, http.StatusNotFound, "channel has no keys")
		return
	}

	found := false
	for _, k := range apiKeys {
		if k.KeyIndex == keyIndex {
			found = true
			break
		}
	}
	if !found {
		RespondErrorMsg(c, http.StatusNotFound, "key not found")
		return
	}

	// 删除目标Key
	if err := s.store.DeleteAPIKey(ctx, channelID, keyIndex); err != nil {
		RespondError(c, http.StatusInternalServerError, err)
		return
	}

	// 紧凑索引，确保key_index连续
	if err := s.store.CompactKeyIndices(ctx, channelID, keyIndex); err != nil {
		RespondError(c, http.StatusInternalServerError, err)
		return
	}

	remaining := len(apiKeys) - 1

	// 失效缓存
	s.InvalidateAPIKeysCache(channelID)
	s.invalidateCooldownCache()

	RespondJSON(c, http.StatusOK, gin.H{
		"remaining_keys": remaining,
	})
}

// HandleAddModels 按请求模型和目标身份追加配置行。
// POST /admin/channels/:id/models
func (s *Server) HandleAddModels(c *gin.Context) {
	channelID, err := ParseInt64Param(c, "id")
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid channel id")
		return
	}

	var req struct {
		Models []model.ModelEntry `json:"models" binding:"required,min=1"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid request")
		return
	}

	ctx := c.Request.Context()
	cfg, err := s.store.GetConfig(ctx, channelID)
	if err != nil {
		RespondError(c, http.StatusNotFound, err)
		return
	}

	// 验证模型条目（DRY: 使用 ModelEntry.Validate()）
	for i := range req.Models {
		if err := req.Models[i].Validate(); err != nil {
			RespondErrorMsg(c, http.StatusBadRequest, fmt.Sprintf("models[%d]: %s", i, err.Error()))
			return
		}
	}

	// 已存在的完整配置行不重复追加；同名不同目标是独立行。
	existing := make(map[model.ModelEntryIdentity]bool)
	for _, e := range cfg.ModelEntries {
		existing[e.Identity()] = true
	}
	for _, e := range req.Models {
		key := e.Identity()
		if !existing[key] {
			cfg.ModelEntries = append(cfg.ModelEntries, e)
			existing[key] = true
		}
	}
	if normalized, err := model.ValidateModelEntries(cfg.ModelEntries); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, err.Error())
		return
	} else {
		cfg.ModelEntries = normalized
	}

	if _, err := s.store.UpdateConfig(ctx, channelID, cfg); err != nil {
		RespondError(c, http.StatusInternalServerError, err)
		return
	}

	s.InvalidateAPIKeysCache(channelID)
	s.InvalidateChannelListCache()
	RespondJSON(c, http.StatusOK, gin.H{"total": len(cfg.ModelEntries)})
}

// HandleDeleteModels 删除渠道中的指定模型
// DELETE /admin/channels/:id/models
func (s *Server) HandleDeleteModels(c *gin.Context) {
	channelID, err := ParseInt64Param(c, "id")
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid channel id")
		return
	}

	var req struct {
		Models []string `json:"models" binding:"required,min=1"` // 只需要模型名称列表
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid request")
		return
	}

	ctx := c.Request.Context()
	cfg, err := s.store.GetConfig(ctx, channelID)
	if err != nil {
		RespondError(c, http.StatusNotFound, err)
		return
	}

	// 过滤掉要删除的模型（大小写不敏感，兼容 MySQL utf8mb4_general_ci）
	toDelete := make(map[string]bool)
	for _, m := range req.Models {
		toDelete[strings.ToLower(m)] = true
	}
	remaining := make([]model.ModelEntry, 0, len(cfg.ModelEntries))
	for _, e := range cfg.ModelEntries {
		if !toDelete[strings.ToLower(e.Model)] {
			remaining = append(remaining, e)
		}
	}

	cfg.ModelEntries = remaining
	if _, err := s.store.UpdateConfig(ctx, channelID, cfg); err != nil {
		RespondError(c, http.StatusInternalServerError, err)
		return
	}

	s.InvalidateAPIKeysCache(channelID)
	s.InvalidateChannelListCache()
	RespondJSON(c, http.StatusOK, gin.H{"remaining": len(remaining)})
}

// HandleBatchDeleteModels 批量删除多个渠道中的指定模型。
// POST /admin/channels/models/batch-delete
func (s *Server) HandleBatchDeleteModels(c *gin.Context) {
	var req struct {
		Operations []struct {
			ChannelID int64    `json:"channel_id"`
			Models    []string `json:"models"`
		} `json:"operations"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}
	if len(req.Operations) == 0 {
		RespondErrorMsg(c, http.StatusBadRequest, "operations cannot be empty")
		return
	}

	operations := make([]model.BatchModelDeleteOperation, 0, len(req.Operations))
	for i, operation := range req.Operations {
		if operation.ChannelID <= 0 {
			RespondErrorMsg(c, http.StatusBadRequest, fmt.Sprintf("operations[%d].channel_id is invalid", i))
			return
		}
		if len(operation.Models) == 0 {
			RespondErrorMsg(c, http.StatusBadRequest, fmt.Sprintf("operations[%d].models cannot be empty", i))
			return
		}
		operations = append(operations, model.BatchModelDeleteOperation{
			ChannelID: operation.ChannelID,
			Models:    operation.Models,
		})
	}

	result, err := s.store.BatchDeleteModels(c.Request.Context(), operations)
	if err != nil {
		log.Printf("批量删除渠道模型失败: %v", err)
		RespondError(c, http.StatusInternalServerError, err)
		return
	}
	for _, operation := range operations {
		s.InvalidateAPIKeysCache(operation.ChannelID)
	}
	if result.Updated > 0 {
		s.InvalidateChannelListCache()
	}

	RespondJSON(c, http.StatusOK, gin.H{
		"total":           len(operations),
		"updated":         result.Updated,
		"unchanged":       result.Unchanged,
		"not_found":       result.NotFound,
		"not_found_count": len(result.NotFound),
	})
}

// HandleBatchUpdatePriority 批量更新渠道优先级
// POST /admin/channels/batch-priority
// 使用单条批量 UPDATE 语句更新多个渠道优先级
func (s *Server) HandleBatchUpdatePriority(c *gin.Context) {
	var req struct {
		Updates []struct {
			ID       int64 `json:"id"`
			Priority int   `json:"priority"`
		} `json:"updates"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}

	if len(req.Updates) == 0 {
		RespondError(c, http.StatusBadRequest, fmt.Errorf("updates cannot be empty"))
		return
	}

	ctx := c.Request.Context()

	// 转换为storage层的类型
	updates := make([]struct {
		ID       int64
		Priority int
	}, len(req.Updates))
	for i, u := range req.Updates {
		updates[i] = struct {
			ID       int64
			Priority int
		}{ID: u.ID, Priority: u.Priority}
	}

	// 调用storage层批量更新方法
	rowsAffected, err := s.store.BatchUpdatePriority(ctx, updates)
	if err != nil {
		log.Printf("批量优先级更新失败: %v", err)
		RespondError(c, http.StatusInternalServerError, err)
		return
	}

	// 清除缓存
	s.InvalidateChannelListCache()

	RespondJSON(c, http.StatusOK, gin.H{
		"updated": rowsAffected,
		"total":   len(req.Updates),
	})
}

// HandleBatchSetEnabled 批量启用/禁用渠道
// POST /admin/channels/batch-enabled
func (s *Server) HandleBatchSetEnabled(c *gin.Context) {
	var req struct {
		ChannelIDs []int64 `json:"channel_ids"`
		Enabled    *bool   `json:"enabled"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}
	if req.Enabled == nil {
		RespondError(c, http.StatusBadRequest, fmt.Errorf("enabled is required"))
		return
	}

	channelIDs := normalizeBatchChannelIDs(req.ChannelIDs)
	if len(channelIDs) == 0 {
		RespondError(c, http.StatusBadRequest, fmt.Errorf("channel_ids cannot be empty"))
		return
	}

	ctx := c.Request.Context()
	updated := 0
	unchanged := 0
	notFound := make([]int64, 0)

	for _, channelID := range channelIDs {
		cfg, err := s.store.GetConfig(ctx, channelID)
		if err != nil {
			notFound = append(notFound, channelID)
			continue
		}

		if cfg.Enabled == *req.Enabled {
			unchanged++
			if *req.Enabled {
				s.clearAllChannelCooldowns(ctx, channelID)
			}
			continue
		}

		cfg.Enabled = *req.Enabled
		if _, err := s.store.UpdateChannelEnabled(ctx, channelID, *req.Enabled); err != nil {
			log.Printf("批量启用更新渠道 %d 失败: %v", channelID, err)
			RespondError(c, http.StatusInternalServerError, err)
			return
		}
		if *req.Enabled {
			s.clearAllChannelCooldowns(ctx, channelID)
		}
		updated++
	}

	if updated > 0 {
		s.InvalidateChannelListCache()
	}

	RespondJSON(c, http.StatusOK, gin.H{
		"enabled":         *req.Enabled,
		"total":           len(channelIDs),
		"updated":         updated,
		"unchanged":       unchanged,
		"not_found":       notFound,
		"not_found_count": len(notFound),
	})
}

// HandleBatchClearCooldowns 清除所选渠道的渠道、Key、模型和 URL 冷却状态。
// POST /admin/channels/batch-clear-cooldowns
func (s *Server) HandleBatchClearCooldowns(c *gin.Context) {
	var req struct {
		ChannelIDs []int64 `json:"channel_ids"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}

	channelIDs := normalizeBatchChannelIDs(req.ChannelIDs)
	if len(channelIDs) == 0 {
		RespondError(c, http.StatusBadRequest, fmt.Errorf("channel_ids cannot be empty"))
		return
	}

	ctx := c.Request.Context()
	cleared := 0
	notFound := make([]int64, 0)
	for _, channelID := range channelIDs {
		if _, err := s.store.GetConfig(ctx, channelID); err != nil {
			notFound = append(notFound, channelID)
			continue
		}
		if err := s.resetAllChannelCooldowns(ctx, channelID); err != nil {
			log.Printf("批量清除渠道 %d 冷却状态失败: %v", channelID, err)
			RespondError(c, http.StatusInternalServerError, err)
			return
		}
		cleared++
	}

	RespondJSON(c, http.StatusOK, gin.H{
		"total":           len(channelIDs),
		"cleared":         cleared,
		"not_found":       notFound,
		"not_found_count": len(notFound),
	})
}

// HandleBatchPatchChannels atomically applies advanced settings to selected channels.
// POST /admin/channels/batch-advanced
func (s *Server) HandleBatchPatchChannels(c *gin.Context) {
	var req struct {
		ChannelIDs            []int64            `json:"channel_ids"`
		Priority              *int               `json:"priority"`
		Weight                *int               `json:"weight"`
		CostMultiplier        *float64           `json:"cost_multiplier"`
		DailyCostLimit        *float64           `json:"daily_cost_limit"`
		RPMLimit              *int               `json:"rpm_limit"`
		MaxConcurrency        *int               `json:"max_concurrency"`
		ProtocolTransformMode *string            `json:"protocol_transform_mode"`
		Models                []model.ModelEntry `json:"models"`
		ModelImportMode       string             `json:"model_import_mode"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}

	channelIDs := normalizeBatchChannelIDs(req.ChannelIDs)
	if len(channelIDs) == 0 {
		RespondError(c, http.StatusBadRequest, fmt.Errorf("channel_ids cannot be empty"))
		return
	}

	patch, err := (model.BatchConfigPatch{
		Priority:              req.Priority,
		Weight:                req.Weight,
		CostMultiplier:        req.CostMultiplier,
		DailyCostLimit:        req.DailyCostLimit,
		RPMLimit:              req.RPMLimit,
		MaxConcurrency:        req.MaxConcurrency,
		ProtocolTransformMode: req.ProtocolTransformMode,
		ModelEntries:          req.Models,
		ModelImportMode:       req.ModelImportMode,
	}).Normalize()
	if err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}

	result, err := s.store.BatchPatchConfigs(c.Request.Context(), channelIDs, patch)
	if err != nil {
		log.Printf("批量更新渠道高级配置失败: %v", err)
		if errors.Is(err, model.ErrInvalidModelEntries) {
			RespondError(c, http.StatusBadRequest, err)
			return
		}
		RespondError(c, http.StatusInternalServerError, err)
		return
	}
	if result.Updated > 0 {
		if patch.ModelImportMode != "" || patch.CostMultiplier != nil {
			for _, channelID := range channelIDs {
				s.InvalidateAPIKeysCache(channelID)
			}
		}
		if patch.ProtocolTransformMode != nil {
			s.protocolCapabilities.clearChannels(channelIDs...)
		}
		s.InvalidateChannelListCache()
	}

	RespondJSON(c, http.StatusOK, gin.H{
		"total":           len(channelIDs),
		"updated":         result.Updated,
		"unchanged":       result.Unchanged,
		"not_found":       result.NotFound,
		"not_found_count": len(result.NotFound),
	})
}

// HandleBatchDeleteChannels 批量删除渠道
func (s *Server) HandleBatchDeleteChannels(c *gin.Context) {
	var req struct {
		ChannelIDs []int64 `json:"channel_ids"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}

	channelIDs := normalizeBatchChannelIDs(req.ChannelIDs)
	if len(channelIDs) == 0 {
		RespondError(c, http.StatusBadRequest, fmt.Errorf("channel_ids cannot be empty"))
		return
	}

	ctx := c.Request.Context()
	deleted := 0
	notFound := make([]int64, 0)

	for _, channelID := range channelIDs {
		wasDeleted, err := s.deleteChannelByID(ctx, channelID)
		if err != nil {
			log.Printf("批量删除渠道 %d 失败: %v", channelID, err)
			if finalizeErr := s.finalizeDeletedChannels(deleted); finalizeErr != nil {
				log.Printf("部分渠道已删除，但删除后状态同步失败: %v", finalizeErr)
				RespondError(c, http.StatusServiceUnavailable, finalizeErr)
				return
			}
			RespondError(c, http.StatusInternalServerError, err)
			return
		}
		if !wasDeleted {
			notFound = append(notFound, channelID)
			continue
		}
		deleted++
	}

	if err := s.finalizeDeletedChannels(deleted); err != nil {
		log.Printf("批量渠道已删除，但删除后状态同步失败: %v", err)
		RespondError(c, http.StatusServiceUnavailable, err)
		return
	}

	RespondJSON(c, http.StatusOK, gin.H{
		"total":           len(channelIDs),
		"deleted":         deleted,
		"not_found":       notFound,
		"not_found_count": len(notFound),
	})
}

func (s *Server) finalizeDeletedChannels(deleted int) error {
	if deleted == 0 {
		return nil
	}
	s.InvalidateChannelListCache()
	s.InvalidateAllAPIKeysCache()
	return s.reloadAuthTokensAfterChannelDeletion()
}

func normalizeBatchChannelIDs(rawIDs []int64) []int64 {
	if len(rawIDs) == 0 {
		return nil
	}

	seen := make(map[int64]struct{}, len(rawIDs))
	ids := make([]int64, 0, len(rawIDs))
	for _, id := range rawIDs {
		if id <= 0 {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids
}

func (s *Server) reloadAuthTokensAfterChannelDeletion() error {
	if err := s.authService.ReloadAuthTokens(); err != nil {
		return fmt.Errorf("reload API tokens after channel deletion: %w", err)
	}
	return nil
}

func (s *Server) deleteChannelByID(ctx context.Context, id int64) (bool, error) {
	if id <= 0 {
		return false, nil
	}

	cfg, err := s.store.GetConfig(ctx, id)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			return false, nil
		}
		return false, err
	}

	if err := s.store.DeleteConfig(ctx, id); err != nil {
		return false, err
	}
	s.removeDeletedChannelRuntimeState(cfg)
	return true, nil
}

func (s *Server) deleteChannelIfOAuthCredentialMatches(
	ctx context.Context,
	cfg *model.Config,
) (bool, error) {
	if cfg == nil || cfg.ID <= 0 || !cfg.UsesOAuth() || strings.TrimSpace(cfg.OAuthCredential) == "" {
		return false, nil
	}
	deleted, err := s.store.DeleteConfigIfOAuthSnapshotMatches(ctx, cfg)
	if err != nil || !deleted {
		return deleted, err
	}
	s.removeDeletedChannelRuntimeState(cfg)
	return true, nil
}

func (s *Server) disableChannelIfOAuthSnapshotMatches(
	ctx context.Context,
	cfg *model.Config,
) (bool, error) {
	if cfg == nil || cfg.ID <= 0 || !cfg.UsesOAuth() || strings.TrimSpace(cfg.OAuthCredential) == "" {
		return false, nil
	}
	disabled, err := s.store.DisableConfigIfOAuthSnapshotMatches(ctx, cfg)
	if err != nil || !disabled {
		return disabled, err
	}
	s.invalidateChannelRelatedCache(cfg.ID)
	s.InvalidateChannelListCache()
	return true, nil
}

/**
 * @brief 清理已删除渠道的运行态，释放凭证、套餐与调度缓存。
 * @param cfg 已从存储删除的渠道快照。
 */
func (s *Server) removeDeletedChannelRuntimeState(cfg *model.Config) {
	id := cfg.ID
	s.protocolCapabilities.clearChannels(id)
	s.keySelector.RemoveChannelCounter(id)
	s.urlSelector.RemoveChannel(id)
	s.channelRPMLimiter.Remove(id)
	s.codexCredentials.invalidate(id)
	s.antigravityCredentials.invalidate(id)
	if cfg.UsesXAIOAuth() {
		s.xaiCredentials.invalidate(id)
	}
	s.anthropicCredentials.invalidate(id)
	s.zaiCredentials.invalidate(id)
	s.invalidateZAIPlans(id)
	s.vertexCredentials.invalidate(id)
}
