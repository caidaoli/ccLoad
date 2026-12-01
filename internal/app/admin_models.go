package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ccLoad/internal/anthropicauth"
	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/codebuddyauth"
	"ccLoad/internal/codexauth"
	"ccLoad/internal/cursorauth"
	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	cliproxyregistry "ccLoad/internal/protocol/cliproxy/registry"
	"ccLoad/internal/util"
	"ccLoad/internal/vertexauth"
	"ccLoad/internal/zaiauth"

	"github.com/gin-gonic/gin"
)

var fetchModelsHTTPStatusPattern = regexp.MustCompile(`HTTP\s+(\d{3})`)

// Bound the whole batch's upstream probing so hanging keys or endpoints
// cannot hold an admin request indefinitely.
const batchModelRefreshTimeout = 30 * time.Second

// Per-key discovery probes this many keys of one channel at a time.
const modelFetchKeyConcurrency = 4

/**
 * @brief 模型发现的探测范围和保存约束。
 */
type modelFetchMode int

/**
 * @brief 读取、合并和覆盖刷新使用的模型发现策略。
 */
const (
	modelFetchFirstAvailableKey modelFetchMode = iota ///< 默认读取，探测首个可用 Key。
	modelFetchPerAvailableKey                         ///< 逐 Key 读取或合并，探测所有可用 Key。
	modelFetchForReplace                              ///< 覆盖刷新，包含范围为空的 Key，Cursor 要求实时目录。
)

// ============================================================
// Admin API: 获取渠道可用模型列表
// ============================================================

/**
 * @brief 获取模型列表的临时渠道配置。
 */
type FetchModelsRequest struct {
	URLs                   model.ChannelURLs         `json:"urls" binding:"required,min=1"`
	Protocol               string                    `json:"protocol,omitempty"`
	APIKeys                []string                  `json:"api_keys" binding:"required,min=1"`
	ProxyURL               string                    `json:"proxy_url,omitempty"`
	PerKey                 bool                      `json:"per_key,omitempty"`
	LowercaseModels        bool                      `json:"lowercase_models,omitempty"`
	StripModelSourcePrefix bool                      `json:"strip_model_source_prefix,omitempty"`
	AuthType               string                    `json:"auth_type,omitempty"`            // 空值按 api_key；system_one 仅发现决策模型
	CustomRequestRules     *model.CustomRequestRules `json:"custom_request_rules,omitempty"` ///< 复用渠道规则；模型发现仅应用请求头改写
}

/**
 * @brief 模型发现结果及保存时所需的来源信息。
 */
type FetchModelsResponse struct {
	Models        []model.ModelEntry       `json:"models"`          // 模型列表（包含redirect_model便于编辑）
	Protocol      string                   `json:"protocol"`        // 成功请求使用的实际上游协议
	Source        string                   `json:"source"`          // 数据来源: "api"(从API获取) 或 "predefined"(预定义)
	Debug         *FetchModelsDebug        `json:"debug,omitempty"` // 调试信息（仅开发环境）
	KeyModels     []FetchKeyModelsItem     `json:"key_models,omitempty"`
	cursorCatalog *cursorDiscoverySnapshot ///< 实时 Cursor 目录来源，仅供批量刷新检查。
}

/**
 * @brief 批量保存 Cursor 模型时核对实时探测所依据的凭证和目录。
 */
type cursorDiscoverySnapshot struct {
	apiKeyHash [sha256.Size]byte       ///< 探测所用 User API Key 的指纹。
	catalog    cursorauth.ModelCatalog ///< 探测后保存的目录元数据。
}

// FetchKeyModelsItem identifies keys by row index and never exposes the credential.
// probedKey records the probed row; it is unexported so it never reaches JSON.
type FetchKeyModelsItem struct {
	KeyIndex  int                `json:"key_index"`
	Models    []model.ModelEntry `json:"models"`
	Protocol  string             `json:"protocol,omitempty"`
	Source    string             `json:"source,omitempty"`
	Error     string             `json:"error,omitempty"`
	probedKey probedAPIKey
}

// probedAPIKey identifies a probed row by its stable ID and credential.
// The same credential may appear on several rows, so neither alone suffices.
type probedAPIKey struct {
	id     int64
	apiKey string
}

// FetchModelsDebug 调试信息结构
type FetchModelsDebug struct {
	NormalizedProtocol string `json:"normalized_protocol"` // 规范化后的上游协议
	Fetcher            string `json:"fetcher"`             // 使用的 Fetcher 实现
	ChannelURL         string `json:"channel_url"`         // 渠道URL（脱敏）
}

// BatchRefreshModelsRequest 批量刷新模型请求
type BatchRefreshModelsRequest struct {
	ChannelIDs             []int64 `json:"channel_ids"`
	Mode                   string  `json:"mode"`                                // merge(增量,默认) / replace(覆盖)
	Protocol               string  `json:"protocol,omitempty"`                  // 可选：限制模型发现使用的上游协议
	LowercaseModels        bool    `json:"lowercase_models,omitempty"`          // 客户端模型别名转小写，保留原始上游模型名
	StripModelSourcePrefix bool    `json:"strip_model_source_prefix,omitempty"` // 客户端模型别名仅保留最后一段，保留原始上游模型名
}

// BatchRefreshModelsItem 批量刷新单渠道结果
type BatchRefreshModelsItem struct {
	ChannelID   int64  `json:"channel_id"`
	ChannelName string `json:"channel_name,omitempty"`
	Status      string `json:"status"` // updated / unchanged / failed
	Error       string `json:"error,omitempty"`
	Warning     string `json:"warning,omitempty"`
	Fetched     int    `json:"fetched"`
	Added       int    `json:"added,omitempty"`   // merge模式
	Removed     int    `json:"removed,omitempty"` // replace模式
	Total       int    `json:"total"`             // 刷新后总模型数
}

// HandleFetchModels 获取指定渠道的可用模型列表
// 路由: GET /admin/channels/:id/models/fetch
// 功能:
//   - 根据 URL 声明的协议调用对应的 Models API
//   - Anthropic/Codex/OpenAI/Gemini: 调用官方/v1/models接口
//   - 其它渠道: 返回预定义列表
//
// 设计模式: 适配器模式(Adapter Pattern) + 策略模式(Strategy Pattern)
func (s *Server) HandleFetchModels(c *gin.Context) {
	// 1. 解析路径参数
	channelID, err := ParseInt64Param(c, "id")
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "无效的渠道ID")
		return
	}

	// 2. 查询渠道配置
	channel, err := s.channelCache.GetConfig(c.Request.Context(), channelID)
	if err != nil {
		RespondErrorMsg(c, http.StatusNotFound, "渠道不存在")
		return
	}

	perKey := false
	if rawPerKey := strings.TrimSpace(c.Query("per_key")); rawPerKey != "" {
		perKey, err = strconv.ParseBool(rawPerKey)
		if err != nil {
			RespondErrorMsg(c, http.StatusBadRequest, "per_key 参数无效")
			return
		}
	}
	keyMode := modelFetchFirstAvailableKey
	if perKey {
		keyMode = modelFetchPerAvailableKey
	}
	response, err := s.fetchModelsForChannel(c.Request.Context(), channel, c.Query("protocol"), keyMode)
	if err != nil {
		// [INFO] 修复：统一返回200，通过success字段区分成功/失败（上游错误是预期内的）
		RespondErrorMsg(c, http.StatusOK, err.Error())
		return
	}

	RespondJSON(c, http.StatusOK, response)
}

/**
 * @brief 使用未保存的渠道配置获取模型目录。
 * @param c POST /admin/channels/models/fetch 的请求上下文
 * @note 校验渠道请求规则后仅应用请求头；不保存配置或应用请求体规则。
 */
func (s *Server) HandleFetchModelsPreview(c *gin.Context) {
	var req FetchModelsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "参数无效: "+err.Error())
		return
	}

	authType := model.NormalizeAuthType(req.AuthType)
	if !model.UsesAPIKeyCredentials(authType) {
		RespondErrorMsg(c, http.StatusBadRequest, "auth_type 无效")
		return
	}
	var err error
	if req.Protocol, err = modelDiscoveryProtocol(authType, req.Protocol); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, err.Error())
		return
	}
	var perKeyAPIKeys []*model.APIKey
	if req.PerKey {
		perKeyAPIKeys = make([]*model.APIKey, 0, len(req.APIKeys))
		for i, apiKey := range req.APIKeys {
			if apiKey = strings.TrimSpace(apiKey); apiKey != "" {
				perKeyAPIKeys = append(perKeyAPIKeys, &model.APIKey{KeyIndex: i, APIKey: apiKey})
			}
		}
	} else {
		req.APIKeys = normalizeModelFetchKeys(req.APIKeys)
	}
	if (!req.PerKey && len(req.APIKeys) == 0) || (req.PerKey && len(perKeyAPIKeys) == 0) {
		RespondErrorMsg(c, http.StatusBadRequest, "urls、api_keys为必填字段")
		return
	}

	req.URLs, err = validateChannelURLConfigs(req.URLs, authType)
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "urls无效: "+err.Error())
		return
	}
	req.ProxyURL, err = normalizeChannelProxyURL(req.ProxyURL)
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateCustomRequestRules(req.CustomRequestRules); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, err.Error())
		return
	}

	var response *FetchModelsResponse
	cfg := &model.Config{ProxyURL: req.ProxyURL, CustomRequestRules: req.CustomRequestRules}
	client := s.modelDiscoveryClient(cfg)
	if req.PerKey {
		response, err = s.fetchModelsPerKeyWithURLFallback(c.Request.Context(), 0, req.URLs, req.Protocol, perKeyAPIKeys, client, cfg.HeaderRules())
	} else {
		response, err = s.fetchModelsWithURLFallback(c.Request.Context(), 0, req.URLs, req.Protocol, req.APIKeys, client, cfg.HeaderRules())
	}
	if err != nil {
		// [INFO] 修复：统一返回200，通过success字段区分成功/失败（上游错误是预期内的）
		RespondErrorMsg(c, http.StatusOK, err.Error())
		return
	}
	if req.LowercaseModels || req.StripModelSourcePrefix {
		options := modelNormalizationOptions{
			lowercaseModels:        req.LowercaseModels,
			stripModelSourcePrefix: req.StripModelSourcePrefix,
		}
		response.Models = normalizeModelEntriesForSave(response.Models, options)
		for i := range response.KeyModels {
			response.KeyModels[i].Models = normalizeModelEntriesForSave(response.KeyModels[i].Models, options)
		}
	}
	RespondJSON(c, http.StatusOK, response)
}

// HandleBatchRefreshModels 批量获取并刷新渠道模型
// 路由: POST /admin/channels/models/refresh-batch
func (s *Server) HandleBatchRefreshModels(c *gin.Context) {
	var req BatchRefreshModelsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "参数无效: "+err.Error())
		return
	}

	channelIDs := normalizeBatchChannelIDs(req.ChannelIDs)
	if len(channelIDs) == 0 {
		RespondErrorMsg(c, http.StatusBadRequest, "channel_ids不能为空")
		return
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "merge"
	}
	if mode != "merge" && mode != "replace" {
		RespondErrorMsg(c, http.StatusBadRequest, "mode 仅支持 merge 或 replace")
		return
	}

	overrideProtocol := strings.TrimSpace(req.Protocol)
	normalization := modelNormalizationOptions{
		lowercaseModels:        req.LowercaseModels,
		stripModelSourcePrefix: req.StripModelSourcePrefix,
	}
	ctx := c.Request.Context()
	fetchCtx, cancelFetch := context.WithTimeout(ctx, batchModelRefreshTimeout)
	defer cancelFetch()

	results := make([]BatchRefreshModelsItem, 0, len(channelIDs))
	updated := 0
	unchanged := 0
	failed := 0
	changed := false
	changedChannelIDs := make([]int64, 0, len(channelIDs))

	for _, channelID := range channelIDs {
		item := BatchRefreshModelsItem{ChannelID: channelID}

		cfg, err := s.store.GetConfig(ctx, channelID)
		if err != nil {
			item.Status = "failed"
			item.Error = "渠道不存在"
			failed++
			results = append(results, item)
			continue
		}
		item.ChannelName = cfg.Name

		fetchMode := modelFetchPerAvailableKey
		if mode == "replace" {
			fetchMode = modelFetchForReplace
		}
		resp, err := s.fetchModelsForChannel(fetchCtx, cfg, overrideProtocol, fetchMode)
		if err != nil {
			item.Status = "failed"
			item.Error = err.Error()
			failed++
			results = append(results, item)
			continue
		}
		partialKeyFailure := mode == "replace" && fetchModelsResponseHasKeyErrors(resp)
		for i := range resp.KeyModels {
			resp.KeyModels[i].Models = normalizeModelEntriesForSave(resp.KeyModels[i].Models, normalization)
		}

		fetched := normalizeModelEntriesForSave(resp.Models, normalization)
		if len(fetched) == 0 {
			item.Status = "failed"
			item.Error = "获取到的模型列表为空，拒绝刷新"
			failed++
			results = append(results, item)
			continue
		}
		item.Fetched = len(fetched)
		item, persisted := s.applyFetchedModels(ctx, item, fetched, resp, mode, normalization)
		if partialKeyFailure {
			item.Warning = "部分 API Key 模型探测失败，失败 Key 保留原范围，其已有模型仍留在渠道中"
		}
		switch item.Status {
		case "updated":
			updated++
		case "unchanged":
			unchanged++
		default:
			failed++
		}
		if persisted {
			changed = true
			changedChannelIDs = append(changedChannelIDs, channelID)
		}
		results = append(results, item)
	}

	if changed {
		for _, channelID := range changedChannelIDs {
			s.InvalidateAPIKeysCache(channelID)
		}
		s.InvalidateChannelListCache()
	}

	RespondJSON(c, http.StatusOK, gin.H{
		"mode":      mode,
		"total":     len(channelIDs),
		"updated":   updated,
		"unchanged": unchanged,
		"failed":    failed,
		"results":   results,
	})
}

// modelsRetainedFromFailedProbes 把探测失败的 Key 仍被允许的渠道模型留在覆盖结果里。
// 失败不代表这些模型消失；丢掉它们会让只有该 Key 能提供的模型从渠道中被删掉。
// 不受限的失败 Key 可能提供任意渠道模型，此时保留全部现有模型。
// 保留条目与 fetched 走同一归一化；同名条目指向不同上游时拒绝覆盖，避免失败 Key 被错误重定向。
func modelsRetainedFromFailedProbes(
	keys []*model.APIKey,
	channelModels []model.ModelEntry,
	alreadyFetched []model.ModelEntry,
	keyModels []FetchKeyModelsItem,
	normalization modelNormalizationOptions,
) ([]model.ModelEntry, error) {
	failed := make(map[int]struct{})
	for _, result := range keyModels {
		if strings.TrimSpace(result.Error) != "" {
			failed[result.KeyIndex] = struct{}{}
		}
	}
	if len(failed) == 0 {
		return nil, nil
	}
	allowed := make(map[string]struct{})
	keepAll := false
	for _, key := range keys {
		if key == nil || key.ModelScopeEmpty {
			continue
		}
		if _, ok := failed[key.KeyIndex]; !ok {
			continue
		}
		if len(key.AllowedModels) == 0 {
			keepAll = true
			break
		}
		for _, name := range key.AllowedModels {
			allowed[strings.ToLower(strings.TrimSpace(model.RoutingModelName(name)))] = struct{}{}
		}
	}
	candidates := make([]model.ModelEntry, 0, len(channelModels))
	for _, entry := range channelModels {
		name := strings.ToLower(model.RoutingModelName(entry.Model))
		if _, ok := allowed[name]; keepAll || ok {
			candidates = append(candidates, entry)
		}
	}
	seen := make(map[model.ModelEntryIdentity]struct{}, len(alreadyFetched))
	for _, entry := range alreadyFetched {
		seen[entry.Identity()] = struct{}{}
	}
	retained := make([]model.ModelEntry, 0, len(candidates))
	for _, entry := range normalizeExistingModelEntriesForRefresh(candidates, normalization) {
		identity := entry.Identity()
		if _, exists := seen[identity]; exists {
			continue
		}
		seen[identity] = struct{}{}
		retained = append(retained, entry)
	}
	// Validate the final replacement, including preserved multi-target groups.
	previous := &model.Config{ModelEntries: channelModels}
	final := previous.Clone()
	combined := append(model.CloneModelEntries(alreadyFetched), retained...)
	replaceModelEntries(final, combined, normalization)
	candidateConfig := &model.Config{ModelEntries: candidates}
	names := candidateConfig.GetModels()
	upstreams := func(cfg *model.Config, name string) []string {
		entries := cfg.EnabledModelEntries(name)
		result := make([]string, 0, len(entries))
		for _, entry := range entries {
			result = append(result, resolveActualModel(cfg, modelRoutingSelection{logicalModel: name, entry: entry}))
		}
		slices.Sort(result)
		return slices.Compact(result)
	}
	groupCounts := make(map[string]int, len(channelModels))
	for _, entry := range channelModels {
		groupCounts[strings.ToLower(entry.Model)]++
	}
	for _, name := range names {
		alias, _ := normalizeModelAlias(name, normalization)
		// Existing multi-target groups retain their names, including disabled rows.
		if groupCounts[strings.ToLower(name)] > 1 {
			alias = name
		}
		before, after := upstreams(previous, name), upstreams(final, alias)
		if !slices.Equal(before, after) {
			return nil, fmt.Errorf("模型刷新冲突: %q 对应不同上游模型 %q 和 %q", alias, after, before)
		}
	}
	return retained, nil
}

/**
 * @brief 趁渠道与探测凭证仍匹配时，合并或覆盖模型配置。
 * @param ctx 本次保存操作的取消与截止时间上下文。
 * @param item 单渠道刷新结果，已填入渠道 ID 和探测统计。
 * @param fetched 待保存的归一化模型条目。
 * @param response 探测结果，保存时用来核对仍在使用的凭证。
 * @param mode merge 或 replace。
 * @param normalization 保存前使用的模型名归一化选项。
 * @return 更新、无变化或失败的单渠道结果。
 * @return 确实写入渠道模型或 Key 范围时为 true。
 */
func (s *Server) applyFetchedModels(
	ctx context.Context, item BatchRefreshModelsItem, fetched []model.ModelEntry,
	response *FetchModelsResponse, mode string, normalization modelNormalizationOptions,
) (BatchRefreshModelsItem, bool) {
	for {
		cfg, err := s.store.GetConfig(ctx, item.ChannelID)
		if err != nil {
			item.Status, item.Error = "failed", "读取渠道失败: "+err.Error()
			return item, false
		}
		if discovery := response.cursorCatalog; discovery != nil {
			credential, parseErr := cursorauth.ParseCredential([]byte(cfg.OAuthCredential))
			if !cfg.UsesCursorOAuth() || parseErr != nil || sha256.Sum256([]byte(credential.APIKey)) != discovery.apiKeyHash {
				item.Status, item.Error = "failed", "Cursor 凭证已变更，请重试"
				return item, false
			}
			if !cursorCatalogMatches(credential, discovery.catalog.ContextWindows, discovery.catalog.EffortLevels, discovery.catalog.DefaultEfforts) {
				item.Status, item.Error = "failed", "Cursor 模型目录已并发更新，请重试"
				return item, false
			}
		}
		expected := cfg.Clone()
		var keys []*model.APIKey
		if !cfg.UsesOAuth() {
			keys, err = s.store.GetAPIKeys(ctx, item.ChannelID)
			if err != nil {
				item.Status, item.Error = "failed", "读取 API Key 失败: "+err.Error()
				return item, false
			}
		}
		keyModels := bindKeyModelsToCurrentKeys(keys, response.KeyModels)
		modelEntriesChanged := false
		if (normalization.lowercaseModels || normalization.stripModelSourcePrefix) && mode == "merge" {
			normalizedExisting := normalizeExistingModelEntriesForRefresh(cfg.ModelEntries, normalization)
			modelEntriesChanged = !modelEntriesEqual(cfg.ModelEntries, normalizedExisting)
			cfg.ModelEntries = normalizedExisting
		}
		if mode == "replace" {
			replacement := model.CloneModelEntries(fetched)
			retained, retainErr := modelsRetainedFromFailedProbes(keys, cfg.ModelEntries, replacement, keyModels, normalization)
			if retainErr != nil {
				item.Status, item.Error = "failed", retainErr.Error()
				return item, false
			}
			replacement = append(replacement, retained...)
			item.Removed, modelEntriesChanged = replaceModelEntries(cfg, replacement, normalization)
		} else {
			var added bool
			item.Added, added = mergeModelEntries(cfg, fetched)
			modelEntriesChanged = modelEntriesChanged || added
		}
		item.Total = len(cfg.ModelEntries)
		scheduledCheckChanged := reconcileScheduledCheckModel(cfg, normalization)
		scopeUpdates := s.remapNormalizedAPIKeyScopes(keys, expected, cfg, normalization)
		// Replace adopts every successful probe. Merge refreshes only scopes that
		// came from discovery; unrestricted Keys and manual allowlists are policy,
		// not stale probe data. DetectedModels also holds normalized manual
		// boundaries, so only the explicit source marker permits refresh.
		// Failed or skipped Keys retain their scope.
		refreshed := keyModels
		if mode == "merge" {
			discovered := make(map[int]bool, len(keys))
			for _, key := range keys {
				if key != nil {
					discovered[key.KeyIndex] = key.ModelScopeAuto
				}
			}
			refreshed = slices.DeleteFunc(slices.Clone(keyModels), func(result FetchKeyModelsItem) bool {
				return !discovered[result.KeyIndex]
			})
		}
		for _, result := range refreshed {
			if strings.TrimSpace(result.Error) == "" {
				delete(scopeUpdates, result.KeyIndex)
			}
		}
		fetchedScopes, scopeErr := s.buildFetchedAPIKeyModelScopes(keys, cfg, refreshed)
		if scopeErr != nil {
			item.Status, item.Error = "failed", scopeErr.Error()
			return item, false
		}
		for index, scope := range fetchedScopes {
			if scopeUpdates == nil {
				scopeUpdates = make(map[int]model.APIKeyModelScope)
			}
			scopeUpdates[index] = scope
		}
		configChanged := modelEntriesChanged || scheduledCheckChanged
		if !configChanged && len(scopeUpdates) == 0 {
			item.Status = "unchanged"
			return item, false
		}
		matched, saveErr := s.store.UpdateModelStateAndAPIKeyScopesIfSnapshotMatches(
			ctx, expected, cfg.ModelEntries, cfg.ScheduledCheckModel, keys, scopeUpdates,
		)
		if saveErr != nil {
			item.Status, item.Error = "failed", "保存模型与 API Key 范围失败: "+saveErr.Error()
			return item, false
		}
		if !matched {
			continue
		}
		item.Status = "updated"
		return item, true
	}
}

// bindKeyModelsToCurrentKeys re-keys probe results to the rows just read.
// Keys may be deleted, reindexed, or edited while probes are in flight; a row
// that was not probed with its current credential stays unprobed and keeps its scope.
func bindKeyModelsToCurrentKeys(keys []*model.APIKey, probes []FetchKeyModelsItem) []FetchKeyModelsItem {
	byRow := make(map[probedAPIKey]FetchKeyModelsItem, len(probes))
	for _, result := range probes {
		byRow[result.probedKey] = result
	}
	bound := make([]FetchKeyModelsItem, 0, len(probes))
	for _, key := range keys {
		if key == nil {
			continue
		}
		if result, ok := byRow[probedAPIKey{id: key.ID, apiKey: key.APIKey}]; ok {
			result.KeyIndex = key.KeyIndex
			bound = append(bound, result)
		}
	}
	return bound
}

func fetchModelsResponseHasKeyErrors(response *FetchModelsResponse) bool {
	if response == nil {
		return true
	}
	for _, item := range response.KeyModels {
		if strings.TrimSpace(item.Error) != "" {
			return true
		}
	}
	return false
}

// remapNormalizedAPIKeyScopes keeps restricted Keys attached to existing
// logical models when batch normalization changes their names. A target is
// safe only when the final row still points at the same upstream model.
func (s *Server) remapNormalizedAPIKeyScopes(
	keys []*model.APIKey,
	previousConfig, currentConfig *model.Config,
	options modelNormalizationOptions,
) map[int]model.APIKeyModelScope {
	if !options.lowercaseModels && !options.stripModelSourcePrefix {
		return nil
	}
	previous, current := previousConfig.ModelEntries, currentConfig.ModelEntries
	currentByName := make(map[string][]model.ModelEntry, len(current))
	configured := make(map[string]struct{}, len(current))
	for _, entry := range current {
		currentByName[strings.ToLower(entry.Model)] = append(currentByName[strings.ToLower(entry.Model)], entry)
		name := strings.ToLower(model.RoutingModelName(entry.Model))
		configured[name] = struct{}{}
	}
	upstreamModel := func(entry model.ModelEntry) string {
		name := entry.RedirectModel
		if name == "" {
			name = entry.Model
		}
		return model.RoutingModelName(name)
	}
	renamed := make(map[string]string, len(previous))
	for _, entry := range previous {
		alias, _ := normalizeModelAlias(entry.Model, options)
		if alias == entry.Model {
			continue
		}
		unchanged := slices.ContainsFunc(currentByName[strings.ToLower(entry.Model)], func(candidate model.ModelEntry) bool {
			return candidate.Model == entry.Model && upstreamModel(entry) == upstreamModel(candidate)
		})
		if unchanged {
			continue
		}
		matches := currentByName[strings.ToLower(alias)]
		index := slices.IndexFunc(matches, func(candidate model.ModelEntry) bool {
			return upstreamModel(entry) == upstreamModel(candidate)
		})
		if index < 0 {
			continue
		}
		after := matches[index]
		oldName := strings.ToLower(model.RoutingModelName(entry.Model))
		target := model.RoutingModelName(after.Model)
		if existing, exists := renamed[oldName]; exists && !strings.EqualFold(existing, target) {
			renamed[oldName] = ""
		} else if !exists {
			renamed[oldName] = target
		}
	}
	if len(renamed) == 0 {
		return nil
	}

	upstreams := func(cfg *model.Config, entry model.ModelEntry) []string {
		selected := modelRoutingSelection{logicalModel: entry.Model, entry: entry}
		return []string{
			s.resolveFinalUpstreamModel(cfg, selected, string(protocol.OpenAI)),
			s.resolveFinalUpstreamModel(cfg, selected, string(protocol.Gemini)),
		}
	}
	updates := make(map[int]model.APIKeyModelScope)
	for _, key := range keys {
		if key == nil || key.ModelScopeEmpty || len(key.AllowedModels) == 0 {
			continue
		}
		allowed := make([]string, 0, len(key.AllowedModels))
		changed := false
		for _, name := range key.AllowedModels {
			identity := strings.ToLower(strings.TrimSpace(model.RoutingModelName(name)))
			if replacement := renamed[identity]; replacement != "" {
				changed = changed || name != replacement
				name = replacement
				identity = strings.ToLower(model.RoutingModelName(name))
			}
			if _, exists := configured[identity]; exists {
				allowed = append(allowed, name)
			}
		}
		// A renamed group may now contain targets that this Key's old logical
		// scope excluded. Preserve that boundary even for an unchanged group
		// name when another normalized group merges into it.
		oldTargets := make([]string, 0, len(previous))
		for _, entry := range previous {
			if !key.AllowsModel(entry.Model) {
				continue
			}
			for _, actual := range upstreams(previousConfig, entry) {
				if key.AllowsUpstreamModel(actual) {
					oldTargets = append(oldTargets, actual)
				}
			}
		}
		detected := slices.Clone(key.DetectedModels)
		candidateKey := *key
		candidateKey.AllowedModels = allowed
		for _, entry := range current {
			if !candidateKey.AllowsModel(entry.Model) {
				continue
			}
			for _, actual := range upstreams(currentConfig, entry) {
				if key.AllowsUpstreamModel(actual) && !slices.ContainsFunc(oldTargets, func(old string) bool {
					return strings.EqualFold(old, actual)
				}) {
					detected = normalizeDetectedModels(oldTargets)
					changed = true
					break
				}
			}
		}
		if !changed {
			continue
		}
		scopeEmpty := len(allowed) == 0 || len(oldTargets) == 0
		if scopeEmpty {
			allowed = nil
		}
		scope := model.APIKeyModelScope{
			AllowedModels: allowed, DetectedModels: detected, ModelScopeEmpty: scopeEmpty, ModelScopeAuto: key.ModelScopeAuto,
			Disabled: key.Disabled || scopeEmpty,
		}
		if !apiKeyModelScopeEqual(key, scope) {
			updates[key.KeyIndex] = scope
		}
	}
	return updates
}

// buildFetchedAPIKeyModelScopes converts per-Key discovery results into the
// persisted scope state. A probe error leaves the Key unchanged: a 429 or
// timeout must not wipe a cooling Key's scope. A successful Key with no
// configured-model match is explicitly marked empty; an empty allowlist
// without ModelScopeEmpty means unrestricted and would silently route that
// Key to every model.
func (s *Server) buildFetchedAPIKeyModelScopes(
	keys []*model.APIKey,
	cfg *model.Config,
	keyModels []FetchKeyModelsItem,
) (map[int]model.APIKeyModelScope, error) {
	keysByIndex := make(map[int]*model.APIKey, len(keys))
	for _, key := range keys {
		if key != nil {
			keysByIndex[key.KeyIndex] = key
		}
	}

	updates := make(map[int]model.APIKeyModelScope)
	for _, result := range keyModels {
		key := keysByIndex[result.KeyIndex]
		if key == nil || strings.TrimSpace(result.Error) != "" {
			continue
		}

		allowedModels := []string(nil)
		detectedModels := []string(nil)
		scopeEmpty := len(result.Models) == 0
		if !scopeEmpty {
			allowedModels, detectedModels = s.detectedChannelModelScope(cfg, result.Models)
			scopeEmpty = len(allowedModels) == 0
		}
		if scopeEmpty {
			allowedModels = nil
		}
		if encoded, err := json.Marshal(detectedModels); err != nil || len(encoded) > maxAPIKeyAllowedModelsJSONLength {
			return nil, fmt.Errorf("api key %d detected_models is too long (max %d bytes)", key.KeyIndex, maxAPIKeyAllowedModelsJSONLength)
		}
		if encoded, err := json.Marshal(allowedModels); err != nil || len(encoded) > maxAPIKeyAllowedModelsJSONLength {
			return nil, fmt.Errorf("api key %d allowed_models is too long (max %d bytes)", key.KeyIndex, maxAPIKeyAllowedModelsJSONLength)
		}
		scope := model.APIKeyModelScope{
			AllowedModels:   allowedModels,
			DetectedModels:  detectedModels,
			ModelScopeAuto:  true,
			ModelScopeEmpty: scopeEmpty,
			// A manually disabled Key is never probed, but preserve that
			// state if a caller supplies one in a future fetch path.
			Disabled: (key.Disabled && !key.ModelScopeEmpty) || scopeEmpty,
		}
		if apiKeyModelScopeEqual(key, scope) {
			continue
		}
		updates[result.KeyIndex] = scope
	}
	return updates, nil
}

func apiKeyModelScopeEqual(key *model.APIKey, scope model.APIKeyModelScope) bool {
	if key == nil || key.ModelScopeEmpty != scope.ModelScopeEmpty || key.ModelScopeAuto != scope.ModelScopeAuto || key.Disabled != scope.Disabled ||
		!slices.Equal(key.DetectedModels, scope.DetectedModels) || len(key.AllowedModels) != len(scope.AllowedModels) {
		return false
	}
	for i := range key.AllowedModels {
		if key.AllowedModels[i] != scope.AllowedModels[i] {
			return false
		}
	}
	return true
}

func (s *Server) detectedChannelModelScope(cfg *model.Config, fetched []model.ModelEntry) ([]string, []string) {
	detected := make(map[string]struct{}, len(fetched)*2)
	for _, entry := range fetched {
		value := entry.RedirectModel
		if value == "" {
			value = entry.Model
		}
		if name := model.RoutingModelName(strings.TrimSpace(value)); name != "" {
			detected[strings.ToLower(name)] = struct{}{}
		}
	}

	matched := make([]string, 0, len(cfg.ModelEntries))
	actualModels := make([]string, 0, len(cfg.ModelEntries))
	seen := make(map[string]struct{}, len(cfg.ModelEntries))
	seenActual := make(map[string]struct{}, len(cfg.ModelEntries))
	var protocols []protocol.Protocol
	for _, client := range automaticFallbackProtocolOrder {
		for _, upstream := range possibleUpstreamProtocols(cfg, client) {
			if !slices.Contains(protocols, upstream) {
				protocols = append(protocols, upstream)
			}
		}
	}
	for _, row := range cfg.ModelEntries {
		logicalModel := strings.TrimSpace(row.Model)
		if logicalModel == "" {
			continue
		}
		selected := modelRoutingSelection{logicalModel: logicalModel, entry: row}
		for _, upstream := range protocols {
			// Match the same final model as routing, including body rules.
			actual := model.RoutingModelName(s.resolveFinalUpstreamModel(cfg, selected, string(upstream)))
			actualKey := strings.ToLower(actual)
			if _, ok := detected[actualKey]; !ok {
				continue
			}
			if _, exists := seenActual[actualKey]; !exists {
				seenActual[actualKey] = struct{}{}
				actualModels = append(actualModels, actual)
			}
			key := strings.ToLower(logicalModel)
			if _, exists := seen[key]; !exists {
				seen[key] = struct{}{}
				matched = append(matched, logicalModel)
			}
		}
	}
	return matched, actualModels
}

// availableModelFetchAPIKeys 选出单结果模型探测（逐个尝试、首个成功即返回）的候选 Key。
// 手动禁用的 Key 始终排除；作用域被裁剪空而自动禁用的 Key（model_scope_empty=true）
// 凭据仍有效，降级作为后备。正常可用 Key 优先，全部冷却时只取最早恢复的一个。
func availableModelFetchAPIKeys(keys []*model.APIKey, now time.Time) []*model.APIKey {
	available := make([]*model.APIKey, 0, len(keys))
	scopeEmpty := make([]*model.APIKey, 0, len(keys))
	var cooldownFallback *model.APIKey
	for _, key := range keys {
		if key == nil || strings.TrimSpace(key.APIKey) == "" {
			continue
		}
		if key.Disabled {
			if !key.ModelScopeEmpty || key.IsCoolingDown(now) {
				continue
			}
			scopeEmpty = append(scopeEmpty, key)
			continue
		}
		if key.IsCoolingDown(now) {
			if cooldownFallback == nil ||
				key.CooldownUntil < cooldownFallback.CooldownUntil ||
				(key.CooldownUntil == cooldownFallback.CooldownUntil && key.KeyIndex < cooldownFallback.KeyIndex) {
				cooldownFallback = key
			}
			continue
		}
		available = append(available, key)
	}
	if len(available) > 0 {
		return append(available, scopeEmpty...)
	}
	if cooldownFallback != nil {
		return append([]*model.APIKey{cooldownFallback}, scopeEmpty...)
	}
	return scopeEmpty
}

// modelScopeProbeAPIKeys 选出逐 Key 模型探测的 Key。探测结果会写回每个 Key 的作用域，
// 覆盖刷新还以结果并集删除渠道模型，所以除手动禁用外的 Key 都必须参与：冷却只影响路由，
// 跳过冷却 Key 会让它的作用域停留在旧值，且只有它能提供的模型被删掉。
// 可路由的 Key 先探测，批量刷新的共享超时不会先耗在冷却或作用域为空的 Key 上。
func modelScopeProbeAPIKeys(keys []*model.APIKey, now time.Time) []*model.APIKey {
	ready := make([]*model.APIKey, 0, len(keys))
	deferred := make([]*model.APIKey, 0, len(keys))
	for _, key := range keys {
		if key == nil || strings.TrimSpace(key.APIKey) == "" || (key.Disabled && !key.ModelScopeEmpty) {
			continue
		}
		if key.Disabled || key.IsCoolingDown(now) {
			deferred = append(deferred, key)
			continue
		}
		ready = append(ready, key)
	}
	return append(ready, deferred...)
}

func availableModelFetchKeys(keys []*model.APIKey, now time.Time) []string {
	available := availableModelFetchAPIKeys(keys, now)
	apiKeys := make([]string, 0, len(available))
	for _, key := range available {
		apiKeys = append(apiKeys, key.APIKey)
	}
	return normalizeModelFetchKeys(apiKeys)
}

func normalizeModelFetchKeys(apiKeys []string) []string {
	seen := make(map[string]struct{}, len(apiKeys))
	normalized := make([]string, 0, len(apiKeys))
	for _, apiKey := range apiKeys {
		apiKey = strings.TrimSpace(apiKey)
		if apiKey == "" {
			continue
		}
		if _, exists := seen[apiKey]; exists {
			continue
		}
		seen[apiKey] = struct{}{}
		normalized = append(normalized, apiKey)
	}
	return normalized
}

/**
 * @brief 按渠道认证能力和目标协议发现可用模型。
 * @param ctx 本次操作的取消与截止时间上下文。
 * @param cfg 本次操作使用的渠道配置及私有凭证快照。
 * @param overrideProtocol 显式模型发现协议；空值使用渠道默认协议。
 * @param mode 模型发现的探测范围；覆盖刷新要求 Cursor 返回实时目录。
 * @return 模型目录；失败时为 nil。
 * @return 渠道缺失、协议不支持、凭证不可用或上游请求失败时返回错误。
 * @note API Key 请求应用渠道请求头规则；OAuth 沿用提供商专属身份，可能刷新凭证。
 */
func (s *Server) fetchModelsForChannel(
	ctx context.Context,
	cfg *model.Config,
	overrideProtocol string,
	mode modelFetchMode,
) (*FetchModelsResponse, error) {
	if cfg == nil {
		return nil, fmt.Errorf("渠道不存在")
	}
	overrideProtocol, err := modelDiscoveryProtocol(cfg.GetAuthType(), overrideProtocol)
	if err != nil {
		return nil, err
	}
	cfg = withAntigravityDefaultFallbackURLs(cfg)
	cfg = s.withOAuthBaseURLOverride(cfg)
	if cfg.UsesLoomySession() {
		return s.fetchLoomyModels(ctx, cfg, overrideProtocol)
	}
	if cfg.UsesAccioOAuth() {
		return sortOAuthFetchModels(s.fetchAccioOAuthModels(ctx, cfg, overrideProtocol))
	}
	if cfg.UsesQoderOAuth() {
		return sortOAuthFetchModels(s.fetchQoderOAuthModels(ctx, cfg, overrideProtocol))
	}
	if cfg.UsesCodeBuddyOAuth() {
		return sortOAuthFetchModels(s.fetchCodeBuddyOAuthModels(ctx, cfg, overrideProtocol))
	}
	if cfg.UsesXAIOAuth() {
		return sortOAuthFetchModels(fetchXAIOAuthModels(cfg, overrideProtocol))
	}
	if cfg.UsesAnthropicOAuth() {
		return sortOAuthFetchModels(s.fetchAnthropicOAuthModels(ctx, cfg, overrideProtocol))
	}
	if cfg.UsesZAIOAuth() {
		return sortOAuthFetchModels(s.fetchZAIOAuthModels(ctx, cfg, overrideProtocol))
	}
	if cfg.UsesCursorOAuth() {
		return sortOAuthFetchModels(s.fetchCursorOAuthModels(ctx, cfg, overrideProtocol, mode == modelFetchForReplace))
	}
	if cfg.UsesVertexOAuth() {
		return sortOAuthFetchModels(s.fetchVertexOAuthModels(ctx, cfg, overrideProtocol))
	}
	if cfg.UsesAntigravityOAuth() {
		return sortOAuthFetchModels(s.fetchAntigravityModelsWithURLFallback(ctx, cfg, overrideProtocol))
	}
	if cfg.UsesCodexOAuth() {
		return sortOAuthFetchModels(s.fetchCodexOAuthModels(ctx, cfg, overrideProtocol))
	}

	keys, err := s.store.GetAPIKeys(ctx, cfg.ID)
	if err != nil {
		return nil, fmt.Errorf("该渠道没有可用的API Key")
	}
	client := s.modelDiscoveryClient(cfg)
	if mode != modelFetchFirstAvailableKey {
		var probeKeys []*model.APIKey
		if mode == modelFetchForReplace {
			probeKeys = modelScopeProbeAPIKeys(keys, time.Now())
		} else {
			probeKeys = availableModelFetchAPIKeys(keys, time.Now())
		}
		if len(probeKeys) == 0 {
			return nil, fmt.Errorf("该渠道没有可用的API Key")
		}
		return s.fetchModelsPerKeyWithURLFallback(ctx, cfg.ID, cfg.URLs, overrideProtocol, probeKeys, client, cfg.HeaderRules())
	}
	apiKeys := availableModelFetchKeys(keys, time.Now())
	if len(apiKeys) == 0 {
		return nil, fmt.Errorf("该渠道没有可用的API Key")
	}
	return s.fetchModelsWithURLFallback(ctx, cfg.ID, cfg.URLs, overrideProtocol, apiKeys, client, cfg.HeaderRules())
}

/**
 * @brief 将决策渠道的模型发现与聊天协议覆盖隔离。
 * @param authType 渠道认证类型；决策渠道固定使用独立目录语义
 * @param override 显式模型发现协议；其他渠道允许聊天协议覆盖
 * @return 模型发现协议；空值按渠道 URL 声明探测
 * @return 非决策渠道指定不支持的协议时返回错误
 */
func modelDiscoveryProtocol(authType, override string) (string, error) {
	if model.NormalizeAuthType(authType) == model.AuthTypeSystemOne {
		return util.ProtocolSystemOne, nil
	}
	override = strings.ToLower(strings.TrimSpace(override))
	if override != "" && !protocol.IsValid(protocol.Protocol(override)) {
		return "", fmt.Errorf("不支持的上游协议: %s", override)
	}
	return override, nil
}

// OAuth 模型目录由系统生成，不能把上游或静态表的偶然顺序当成展示顺序。
// 普通渠道仍保留用户输入顺序，不在存储层或通用模型规范化里排序。
func sortOAuthModelEntries(entries []model.ModelEntry) {
	sort.SliceStable(entries, func(i, j int) bool {
		left := strings.ToLower(strings.TrimSpace(entries[i].Model))
		right := strings.ToLower(strings.TrimSpace(entries[j].Model))
		if left == right {
			return entries[i].Model < entries[j].Model
		}
		return left < right
	})
}

func oauthModelEntries(modelNames []string) []model.ModelEntry {
	entries := make([]model.ModelEntry, len(modelNames))
	for i, modelName := range modelNames {
		entries[i] = model.ModelEntry{Model: modelName}
	}
	sortOAuthModelEntries(entries)
	return entries
}

func sortOAuthFetchModels(response *FetchModelsResponse, err error) (*FetchModelsResponse, error) {
	if err != nil || response == nil {
		return response, err
	}
	sortOAuthModelEntries(response.Models)
	return response, nil
}

func (s *Server) fetchCodeBuddyOAuthModels(ctx context.Context, cfg *model.Config, overrideProtocol string) (*FetchModelsResponse, error) {
	if overrideProtocol != "" && util.NormalizeProtocol(overrideProtocol) != util.ProtocolOpenAI {
		return nil, errors.New("CodeBuddy model discovery requires openai protocol")
	}
	credential, err := codebuddyauth.ParseCredential([]byte(cfg.OAuthCredential))
	if err != nil {
		return nil, err
	}
	// Unsaved previews have no credential row to update; saved channels share the
	// normal refresh/CAS lifecycle used by proxy requests.
	if cfg.ID > 0 {
		credential, err = s.codeBuddyCredentials.credential(ctx, cfg, false, "")
		if err != nil {
			return nil, err
		}
	}
	service := *s.codeBuddyService
	service.Client = s.getClientForChannel(cfg)
	names, err := service.FetchModels(ctx, credential)
	var apiErr *codebuddyauth.APIError
	if cfg.ID > 0 && errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized {
		credential, err = s.codeBuddyCredentials.credential(ctx, cfg, true, credential.AccessToken)
		if err == nil {
			names, err = service.FetchModels(ctx, credential)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("CodeBuddy 模型目录获取失败: %w", err)
	}
	entries := make([]model.ModelEntry, len(names))
	for i, name := range names {
		entries[i] = model.ModelEntry{Model: name}
	}
	return &FetchModelsResponse{Models: entries, Protocol: util.ProtocolOpenAI, Source: "api"}, nil
}

// fetchZAIOAuthModels lists the Coding Plan lineup live from the account
// catalog. The built-in lineup is only a fallback for an unreachable catalog,
// so a model that Z.ai adds to the plan shows up without a ccLoad release.
func (s *Server) fetchZAIOAuthModels(
	ctx context.Context,
	cfg *model.Config,
	overrideProtocol string,
) (*FetchModelsResponse, error) {
	overrideProtocol = strings.ToLower(strings.TrimSpace(overrideProtocol))
	if overrideProtocol != "" {
		if !protocol.IsValid(protocol.Protocol(overrideProtocol)) {
			return nil, fmt.Errorf("不支持的上游协议: %s", overrideProtocol)
		}
		if util.NormalizeProtocol(overrideProtocol) != util.ProtocolAnthropic {
			return nil, fmt.Errorf("模型发现: Z.ai Coding Plan 仅支持 anthropic 协议")
		}
	}

	names, source := zaiauth.DefaultModels, "predefined"
	credential, err := zaiauth.ParseCredential([]byte(cfg.OAuthCredential))
	if err != nil {
		return nil, fmt.Errorf("模型发现: 解析 Z.ai 凭证失败: %w", err)
	}
	if live, listErr := s.zaiAvailableModels(ctx, cfg, credential); listErr != nil {
		if credential.JWTToken != "" {
			return nil, listErr
		}
		log.Printf("[WARN] Z.ai 模型目录不可用，回退内置列表 (channel=%d): %v", cfg.ID, listErr)
	} else {
		names, source = live, "api"
	}

	models := make([]model.ModelEntry, len(names))
	for i, name := range names {
		models[i] = model.ModelEntry{Model: name}
	}
	channelURL := ""
	if len(cfg.URLs) > 0 {
		channelURL = cfg.URLs[0].RuntimeURL()
	}
	return &FetchModelsResponse{
		Models: models, Protocol: util.ProtocolAnthropic, Source: source,
		Debug: &FetchModelsDebug{
			NormalizedProtocol: util.ProtocolAnthropic,
			Fetcher:            "zai_coding_plan_catalog", ChannelURL: channelURL,
		},
	}, nil
}

// zaiCodingPlanModels resolves the Coding Plan lineup, newest source first:
// the account catalog (authoritative), then models.dev (keyless, tracks the
// plan without a ccLoad release), and only then the built-in lineup.
func (s *Server) zaiCodingPlanModels(ctx context.Context, cfg *model.Config, credential *zaiauth.Credential) ([]string, error) {
	service := s.zaiPlanService(cfg, credential)
	models, err := service.ListModels(ctx, credential.APIKey)
	if err == nil && len(models) > 0 {
		return models, nil
	}
	accountErr := err
	models, err = service.ListCommunityModels(ctx)
	if err == nil && len(models) > 0 {
		log.Printf("[INFO] Z.ai 账号目录不可用，改用 models.dev 目录: %v", accountErr)
		return models, nil
	}
	if accountErr != nil {
		return nil, accountErr
	}
	return nil, err
}

/**
 * @brief 获取 Cursor SDK 模型目录，覆盖刷新仅接受实时目录。
 * @param ctx 本次目录查询的取消与截止时间上下文。
 * @param cfg 包含 Cursor User API Key 的渠道配置。
 * @param overrideProtocol 可选协议，仅支持 Anthropic 或 OpenAI。
 * @param requireLiveCatalog 为 true 时拒绝查询失败或返回空目录。
 * @return 模型目录及来源；失败时为 nil。
 * @return 协议、凭证或保存失败时返回错误；要求实时目录时也返回查询错误。
 * @note 成功查询实时目录时保存上下文上限，内置目录不改动已保存的上限。
 */
func (s *Server) fetchCursorOAuthModels(
	ctx context.Context,
	cfg *model.Config,
	overrideProtocol string,
	requireLiveCatalog bool,
) (*FetchModelsResponse, error) {
	overrideProtocol = strings.ToLower(strings.TrimSpace(overrideProtocol))
	if overrideProtocol != "" {
		if !protocol.IsValid(protocol.Protocol(overrideProtocol)) {
			return nil, fmt.Errorf("不支持的上游协议: %s", overrideProtocol)
		}
		normalized := util.NormalizeProtocol(overrideProtocol)
		if normalized != util.ProtocolAnthropic && normalized != util.ProtocolOpenAI {
			return nil, fmt.Errorf("模型发现: Cursor OAuth 仅支持 anthropic 或 openai 协议")
		}
	}

	credential, err := cursorauth.ParseCredential([]byte(cfg.OAuthCredential))
	if err != nil {
		return nil, fmt.Errorf("模型发现: 解析 Cursor 凭证失败: %w", err)
	}
	catalog, listErr := s.listCursorSDKModels(ctx, credential)
	names := catalog.Models
	source := "api"
	var discovery *cursorDiscoverySnapshot
	if listErr != nil {
		if requireLiveCatalog {
			return nil, fmt.Errorf("获取 Cursor SDK 模型目录失败: %w", listErr)
		}
		log.Printf("[WARN] Cursor SDK 模型目录不可用，回退内置列表 (channel=%d): %v", cfg.ID, listErr)
		names, source = cursorauth.DefaultModels, "predefined"
	} else {
		if err := s.persistCursorCatalog(ctx, cfg.ID, credential, catalog); err != nil {
			return nil, fmt.Errorf("保存 Cursor 模型目录失败: %w", err)
		}
		discovery = &cursorDiscoverySnapshot{apiKeyHash: sha256.Sum256([]byte(credential.APIKey)), catalog: catalog}
	}
	models := make([]model.ModelEntry, len(names))
	for i, name := range names {
		models[i] = model.ModelEntry{Model: name}
	}
	channelURL := ""
	if len(cfg.URLs) > 0 {
		channelURL = cfg.URLs[0].RuntimeURL()
	}
	discoveredProtocol := util.ProtocolAnthropic
	if util.NormalizeProtocol(overrideProtocol) == util.ProtocolOpenAI {
		discoveredProtocol = util.ProtocolOpenAI
	}
	return &FetchModelsResponse{
		Models: models, Protocol: discoveredProtocol, Source: source, cursorCatalog: discovery,
		Debug: &FetchModelsDebug{
			NormalizedProtocol: discoveredProtocol,
			Fetcher:            "cursor_sdk_catalog", ChannelURL: channelURL,
		},
	}, nil
}

/**
 * @brief 使用渠道 OAuth 凭证获取完整的 Anthropic 模型目录。
 * @param ctx 请求上下文；取消时停止模型分页和凭证刷新等待
 * @param cfg 渠道配置，包含账号凭证、上游地址与代理
 * @param overrideProtocol 可选上游协议，仅接受 Anthropic 协议
 * @return 上游模型目录，模型名同时作为默认重定向目标
 * @return 协议不支持、凭证刷新失败、上游请求失败或分页响应无效时返回错误
 * @note 凭证过期或首次收到 401 时复用凭证管理器刷新并持久化；请求失败不回退静态目录。
 */
func (s *Server) fetchAnthropicOAuthModels(ctx context.Context, cfg *model.Config, overrideProtocol string) (*FetchModelsResponse, error) {
	if overrideProtocol != "" && util.NormalizeProtocol(overrideProtocol) != util.ProtocolAnthropic {
		return nil, fmt.Errorf("模型发现: Anthropic OAuth 仅支持 anthropic 协议")
	}
	credential, err := s.anthropicCredentials.credential(ctx, cfg, false)
	if err != nil {
		return nil, fmt.Errorf("模型发现: 获取 Anthropic 凭证失败: %w", err)
	}
	channelURL := anthropicauth.DefaultUpstreamURL
	if len(cfg.URLs) > 0 {
		channelURL = cfg.URLs[0].RuntimeURL()
	}
	client := s.getClientForChannel(cfg)
	models, err := requestAnthropicModels(ctx, client, channelURL, credential.AccessToken)
	var statusErr *oauthUsageHTTPStatusError
	if errors.As(err, &statusErr) && statusErr.statusCode == http.StatusUnauthorized {
		credential, err = s.anthropicCredentials.credentialAfterUnauthorized(ctx, cfg, credential.AccessToken)
		if err != nil {
			return nil, fmt.Errorf("模型发现: 刷新 Anthropic 凭证失败: %w", err)
		}
		models, err = requestAnthropicModels(ctx, client, channelURL, credential.AccessToken)
	}
	if err != nil {
		return nil, err
	}
	return &FetchModelsResponse{
		Models: models, Protocol: util.ProtocolAnthropic, Source: "api",
		Debug: &FetchModelsDebug{
			NormalizedProtocol: util.ProtocolAnthropic,
			Fetcher:            "anthropic_oauth_catalog", ChannelURL: channelURL,
		},
	}, nil
}

/**
 * @brief 使用已取得的 OAuth 令牌读取完整 Anthropic 模型目录。
 * @param ctx 请求上下文；取消时停止读取
 * @param client 具有渠道代理与账号传输配置的 HTTP 客户端
 * @param baseURL 渠道上游基础地址
 * @param accessToken OAuth access token，不含 Bearer 前缀
 * @return 完整模型目录，每项默认重定向到同名模型
 * @return 上游请求失败、响应或分页游标无效、目录为空时返回错误
 * @note 全部分页共用十秒请求预算；不刷新令牌、不保存渠道或回退静态目录。
 */
func requestAnthropicModels(ctx context.Context, client *http.Client, baseURL, accessToken string) ([]model.ModelEntry, error) {
	requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	endpoint := buildUpstreamURL(baseURL, "/v1/models", "")
	models := make([]model.ModelEntry, 0)
	cursor := ""
	seenCursors := make(map[string]bool)
	for {
		req, err := newAnthropicOAuthMetadataRequest(requestCtx, endpoint, accessToken, true)
		if err != nil {
			return nil, fmt.Errorf("模型发现: 创建 Anthropic 请求失败: %w", err)
		}
		req.Header.Set("anthropic-version", "2023-06-01")
		if cursor != "" {
			query := req.URL.Query()
			query.Set("after_id", cursor)
			req.URL.RawQuery = query.Encode()
		}
		body, err := executeOAuthUsageRequest(client, req, "Anthropic models")
		if err != nil {
			return nil, fmt.Errorf("模型发现: 获取 Anthropic 模型目录失败: %w", err)
		}
		var page struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
			HasMore bool   `json:"has_more"`
			LastID  string `json:"last_id"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("模型发现: 解析 Anthropic 模型目录失败: %w", err)
		}
		for _, entry := range page.Data {
			if entry.ID != "" {
				models = append(models, model.ModelEntry{Model: entry.ID, RedirectModel: entry.ID})
			}
		}
		if !page.HasMore {
			break
		}
		if page.LastID == "" || seenCursors[page.LastID] {
			return nil, errors.New("模型发现: Anthropic 模型目录分页游标无效")
		}
		cursor = page.LastID
		seenCursors[cursor] = true
	}
	if len(models) == 0 {
		return nil, errors.New("模型发现: Anthropic 未返回任何模型")
	}
	return models, nil
}

func fetchXAIOAuthModels(cfg *model.Config, overrideProtocol string) (*FetchModelsResponse, error) {
	overrideProtocol = strings.ToLower(strings.TrimSpace(overrideProtocol))
	if overrideProtocol != "" {
		if !protocol.IsValid(protocol.Protocol(overrideProtocol)) {
			return nil, fmt.Errorf("不支持的上游协议: %s", overrideProtocol)
		}
		if util.NormalizeProtocol(overrideProtocol) != util.ProtocolCodex {
			return nil, fmt.Errorf("模型发现: xAI 仅支持 codex 协议")
		}
	}
	models := make([]model.ModelEntry, len(xaiOAuthDefaultModels))
	for i, name := range xaiOAuthDefaultModels {
		models[i] = model.ModelEntry{Model: name, RedirectModel: name}
	}
	channelURL := ""
	if len(cfg.URLs) > 0 {
		channelURL = cfg.URLs[0].RuntimeURL()
	}
	return &FetchModelsResponse{
		Models: models, Protocol: util.ProtocolCodex, Source: "predefined",
		Debug: &FetchModelsDebug{
			NormalizedProtocol: util.ProtocolCodex,
			Fetcher:            "xai_oauth_catalog",
			ChannelURL:         channelURL,
		},
	}, nil
}

// fetchVertexOAuthModels lists the Gemini models the channel's Vertex host
// serves. The embedded catalog is only a fallback for an unreachable list.
func (s *Server) fetchVertexOAuthModels(ctx context.Context, cfg *model.Config, overrideProtocol string) (*FetchModelsResponse, error) {
	if overrideProtocol != "" && util.NormalizeProtocol(overrideProtocol) != util.ProtocolGemini {
		return nil, errors.New("模型发现: Vertex 仅支持 gemini 协议")
	}
	if len(cfg.URLs) == 0 {
		return nil, errors.New("模型发现: Vertex 渠道缺少 URL")
	}
	names, source := vertexCatalogModels(), "predefined"
	if live, listErr := s.listVertexPublisherModels(ctx, cfg, cfg.URLs[0].URL); listErr != nil {
		log.Printf("[WARN] Vertex 模型列表不可用，回退内置目录 (channel=%d): %v", cfg.ID, listErr)
	} else {
		names, source = live, "api"
	}
	models := make([]model.ModelEntry, len(names))
	for i, name := range names {
		models[i] = model.ModelEntry{Model: name}
	}
	return &FetchModelsResponse{
		Models: models, Protocol: util.ProtocolGemini, Source: source,
		Debug: &FetchModelsDebug{NormalizedProtocol: util.ProtocolGemini, Fetcher: "vertex_publisher_models", ChannelURL: cfg.URLs[0].RuntimeURL()},
	}, nil
}

// vertexCatalogModels is the embedded Vertex catalog without Imagen, which
// needs the predict API the proxy does not route.
func vertexCatalogModels() []string {
	ids := cliproxyregistry.CatalogModelIDs(vertexauth.ChannelType)
	models := make([]string, 0, len(ids))
	for _, id := range ids {
		if !strings.HasPrefix(id, "imagen-") {
			models = append(models, id)
		}
	}
	return models
}

/**
 * @brief 获取 Codex 账号目录并补入套餐允许的内置图片模型，能力快照只保存上游原始目录
 * @param ctx 请求上下文
 * @param cfg 待发现模型的 Codex OAuth 渠道
 * @param overrideProtocol 协议覆盖；空值或 codex 有效
 * @return 模型列表及来源信息；失败时为 nil
 * @return 凭证、协议、上游目录获取或快照持久化失败时返回错误
 */
func (s *Server) fetchCodexOAuthModels(
	ctx context.Context,
	cfg *model.Config,
	overrideProtocol string,
) (*FetchModelsResponse, error) {
	overrideProtocol = strings.ToLower(strings.TrimSpace(overrideProtocol))
	if overrideProtocol != "" {
		if !protocol.IsValid(protocol.Protocol(overrideProtocol)) {
			return nil, fmt.Errorf("不支持的上游协议: %s", overrideProtocol)
		}
		if util.NormalizeProtocol(overrideProtocol) != util.ProtocolCodex {
			return nil, fmt.Errorf("模型发现: Codex 仅支持 codex 协议")
		}
	}

	credential, err := s.codexCredentials.credential(ctx, cfg, false)
	if err != nil {
		return nil, fmt.Errorf("获取 Codex 凭证失败: %w", err)
	}
	requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	sampledAt := time.Now().UnixNano()
	var catalog []codexauth.ManifestModel
	var endpoint string
	var fetchErr error
	refreshed := false
	for _, route := range s.codexResponsesRoutes(cfg) {
		if route.upstream != protocol.Codex {
			continue
		}
		endpoint, fetchErr = codexauth.ModelsEndpoint(route.url.URL)
		if fetchErr != nil {
			continue
		}
		catalog, fetchErr = codexauth.FetchModelManifest(requestCtx, s.getClientForChannel(cfg), endpoint, credential)
		var statusError interface{ StatusCode() int }
		if errors.As(fetchErr, &statusError) && statusError.StatusCode() == http.StatusUnauthorized && !refreshed {
			refreshed = true
			credential, err = s.codexCredentials.credentialAfterUnauthorized(requestCtx, cfg, credential.AccessToken)
			if err != nil {
				return nil, fmt.Errorf("模型发现: 刷新 Codex 凭证失败: %w", err)
			}
			catalog, fetchErr = codexauth.FetchModelManifest(requestCtx, s.getClientForChannel(cfg), endpoint, credential)
		}
		if fetchErr == nil {
			break
		}
	}
	if len(catalog) == 0 {
		if fetchErr == nil {
			fetchErr = errors.New("没有可尝试的 Codex 上游 URL")
		}
		return nil, fmt.Errorf("模型发现: 获取 Codex 账号目录失败: %w", fetchErr)
	}
	manifest := &codexauth.ModelManifest{
		AccountID: credential.AccountID, UserID: credential.ChatGPTUserID, PlanType: credential.PlanType,
		Endpoint: endpoint, SampledAt: sampledAt, Models: catalog,
	}
	if err := s.codexCredentials.persistModelManifest(ctx, cfg, credential, manifest); err != nil {
		return nil, err
	}
	models := make([]model.ModelEntry, len(catalog))
	for i, entry := range catalog {
		models[i] = model.ModelEntry{Model: entry.Slug, RedirectModel: entry.Slug}
	}
	for _, name := range codexOAuthDefaultModels {
		if _, imageModel := canonicalCodexImageModel(name); !imageModel || !codexOAuthModelAllowed(name, credential.PlanType) {
			continue
		}
		if slices.ContainsFunc(models, func(entry model.ModelEntry) bool { return entry.Model == name }) {
			continue
		}
		models = append(models, model.ModelEntry{Model: name, RedirectModel: name})
	}
	models = model.CarryModelPricing(cfg.ModelEntries, models)
	channelURL := ""
	if len(cfg.URLs) > 0 {
		channelURL = cfg.URLs[0].RuntimeURL()
	}
	return &FetchModelsResponse{
		Models: models, Protocol: util.ProtocolCodex, Source: "api",
		Debug: &FetchModelsDebug{
			NormalizedProtocol: util.ProtocolCodex,
			Fetcher:            "codex_oauth_manifest",
			ChannelURL:         channelURL,
		},
	}, nil
}

func (s *Server) fetchAntigravityModelsWithURLFallback(
	ctx context.Context,
	cfg *model.Config,
	overrideProtocol string,
) (*FetchModelsResponse, error) {
	if len(cfg.URLs) == 0 {
		return nil, fmt.Errorf("渠道URL为空")
	}
	overrideProtocol = strings.ToLower(strings.TrimSpace(overrideProtocol))
	if overrideProtocol != "" {
		if !protocol.IsValid(protocol.Protocol(overrideProtocol)) {
			return nil, fmt.Errorf("不支持的上游协议: %s", overrideProtocol)
		}
		if util.NormalizeProtocol(overrideProtocol) != util.ProtocolGemini {
			return nil, fmt.Errorf("模型发现: Antigravity 仅支持 gemini 协议")
		}
	}

	service := *s.antigravityService
	if client := s.getClientForChannel(cfg); client != nil {
		service.Client = client
	}

	selectorEnabled := cfg.ID > 0
	var selector *URLSelector
	if selectorEnabled {
		selector = s.urlSelector
	}
	runtimeURLs := make([]string, len(cfg.URLs))
	for i := range cfg.URLs {
		runtimeURLs[i] = cfg.URLs[i].RuntimeURL()
	}
	sortedURLs := orderChannelAttemptURLs(selector, cfg, runtimeURLs)
	sortedURLs = prioritizeDeclaredProtocolURLs(sortedURLs, cfg.URLs)

	var lastErr error
	var legacyCredential *antigravityauth.Credential
	for _, sorted := range sortedURLs {
		if sorted.idx < 0 || sorted.idx >= len(cfg.URLs) {
			continue
		}
		entry := cfg.URLs[sorted.idx]
		if len(entry.Protocols) > 0 && !entry.SupportsProtocol(util.ProtocolGemini) {
			continue
		}
		if overrideProtocol != "" && !entry.SupportsProtocol(overrideProtocol) {
			continue
		}

		start := time.Now()
		if err := antigravityauth.ValidateAICodeURL(sorted.url); err != nil {
			return nil, err
		}
		usingAICode := antigravityauth.IsAICodeURL(sorted.url)
		var credential *antigravityauth.Credential
		var credentialErr error
		if usingAICode {
			credential, credentialErr = antigravityauth.ParseCredential([]byte(cfg.OAuthCredential))
		} else {
			if legacyCredential == nil {
				legacyCredential, credentialErr = s.antigravityCredentials.credential(ctx, cfg, false)
			}
			credential = legacyCredential
		}
		if credentialErr != nil {
			return nil, fmt.Errorf("获取 Antigravity 凭证失败: %w", credentialErr)
		}
		modelNames, fetchErr := service.FetchAvailableModels(ctx, sorted.url, credential)
		if fetchErr == nil && !usingAICode {
			modelNames = antigravityOAuthAvailableModels(modelNames)
			if len(modelNames) == 0 {
				fetchErr = fmt.Errorf("上游未返回受支持的 Antigravity 模型")
			}
		}
		if fetchErr == nil {
			if selectorEnabled {
				latency := time.Since(start)
				if latency <= 0 {
					latency = time.Millisecond
				}
				s.urlSelector.RecordLatency(cfg.ID, sorted.url, latency)
			}
			models := make([]model.ModelEntry, len(modelNames))
			for i, name := range modelNames {
				models[i] = model.ModelEntry{Model: name, RedirectModel: name}
			}
			return &FetchModelsResponse{
				Models: models, Protocol: util.ProtocolGemini, Source: "api",
				Debug: &FetchModelsDebug{
					NormalizedProtocol: util.ProtocolGemini,
					Fetcher:            "antigravity_oauth",
					ChannelURL:         sorted.url,
				},
			}, nil
		}
		lastErr = fmt.Errorf(
			"获取模型列表失败(上游协议:%s, 规范化协议:%s, 数据来源:api): %w",
			util.ProtocolGemini, util.ProtocolGemini, fetchErr,
		)
		if usingAICode {
			return nil, lastErr
		}
		if selectorEnabled && shouldCooldownURLOnFetchModelsError(lastErr) {
			s.urlSelector.CooldownURL(cfg.ID, sorted.url)
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("获取模型列表失败: 未找到可用URL")
}

// modelDiscoveryClient 返回渠道代理客户端。未配置代理时返回 nil，调用方继续使用默认客户端。
func (s *Server) modelDiscoveryClient(cfg *model.Config) *http.Client {
	if strings.TrimSpace(cfg.ProxyURL) == "" {
		return nil
	}
	return s.getClientForChannel(cfg)
}

/**
 * @brief 按渠道 URL、协议和 Key 顺序发现模型目录。
 * @param ctx 本次发现的取消与截止时间上下文
 * @param channelID 渠道 ID；0 表示未保存的预览配置
 * @param configuredURLs 渠道配置的 URL 与协议
 * @param overrideProtocol 指定协议；空值按 URL 声明探测
 * @param apiKeys 可用于探测的 API Key
 * @param client 渠道客户端；nil 使用模型发现默认客户端
 * @param headerRules 已校验的渠道请求头改写规则
 * @return 首个成功的模型目录；失败时为 nil
 * @return 配置不可用或所有探测失败时返回错误，保留上游错误链
 * @note 已保存渠道会更新 URL 延迟或冷却状态。
 */
func (s *Server) fetchModelsWithURLFallback(
	ctx context.Context,
	channelID int64,
	configuredURLs model.ChannelURLs,
	overrideProtocol string,
	apiKeys []string,
	client *http.Client,
	headerRules []model.CustomHeaderRule,
) (*FetchModelsResponse, error) {
	if len(configuredURLs) == 0 {
		return nil, fmt.Errorf("渠道URL为空")
	}
	apiKeys = normalizeModelFetchKeys(apiKeys)
	if len(apiKeys) == 0 {
		return nil, fmt.Errorf("API Key为空")
	}
	overrideProtocol = strings.ToLower(strings.TrimSpace(overrideProtocol))
	if overrideProtocol != "" && overrideProtocol != util.ProtocolSystemOne && !protocol.IsValid(protocol.Protocol(overrideProtocol)) {
		return nil, fmt.Errorf("不支持的上游协议: %s", overrideProtocol)
	}

	selectorEnabled := channelID > 0
	var selector *URLSelector
	if selectorEnabled {
		selector = s.urlSelector
	}
	runtimeURLs := make([]string, len(configuredURLs))
	for i := range configuredURLs {
		runtimeURLs[i] = configuredURLs[i].RuntimeURL()
	}
	sortedURLs := orderURLsWithSelector(selector, channelID, runtimeURLs)
	sortedURLs = prioritizeDeclaredProtocolURLs(sortedURLs, configuredURLs)
	localProtocolOrder := localUpstreamProtocolOrder(configuredURLs)

	var lastErr error
	for _, sorted := range sortedURLs {
		if sorted.idx < 0 || sorted.idx >= len(configuredURLs) {
			continue
		}
		entry := configuredURLs[sorted.idx]
		protocols := entry.Protocols
		if overrideProtocol != "" {
			if !entry.SupportsProtocol(overrideProtocol) {
				continue
			}
			protocols = []string{overrideProtocol}
		} else if len(protocols) == 0 {
			protocols = make([]string, len(localProtocolOrder))
			for i, candidate := range localProtocolOrder {
				protocols[i] = string(candidate)
			}
		}
		urlFailed := false
		for _, upstreamProtocol := range protocols {
			for _, apiKey := range apiKeys {
				start := time.Now()
				resp, err := fetchModelsForConfig(ctx, upstreamProtocol, sorted.url, apiKey, client, headerRules)
				if err == nil {
					if selectorEnabled {
						latency := time.Since(start)
						if latency <= 0 {
							latency = time.Millisecond
						}
						s.urlSelector.RecordLatency(channelID, sorted.url, latency)
					}
					return resp, nil
				}
				lastErr = err
				if shouldTryNextKeyOnFetchModelsError(err) {
					continue
				}
				if selectorEnabled && shouldCooldownURLOnFetchModelsError(err) {
					s.urlSelector.CooldownURL(channelID, sorted.url)
					urlFailed = true
				}
				break
			}
			if urlFailed {
				break
			}
		}
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("获取模型列表失败: 未找到可用URL")
}

/**
 * @brief 并发发现各 Key 的模型目录，按 Key 顺序聚合结果。
 * @param ctx 所有 Key 共享的取消与截止时间上下文
 * @param channelID 渠道 ID；0 表示预览配置
 * @param configuredURLs 渠道配置的 URL 与协议
 * @param overrideProtocol 指定协议；空值按 URL 声明探测
 * @param apiKeys 待探测的 Key 行
 * @param client 渠道客户端；nil 使用模型发现默认客户端
 * @param headerRules 已校验的渠道请求头改写规则，只读共享
 * @return 合并目录及逐 Key 结果；全部失败时为 nil
 * @return 无可用 Key 或所有 Key 探测失败时返回安全错误
 * @note 启动有界并发探测，并等待全部请求结束。
 */
func (s *Server) fetchModelsPerKeyWithURLFallback(
	ctx context.Context,
	channelID int64,
	configuredURLs model.ChannelURLs,
	overrideProtocol string,
	apiKeys []*model.APIKey,
	client *http.Client,
	headerRules []model.CustomHeaderRule,
) (*FetchModelsResponse, error) {
	if len(apiKeys) == 0 {
		return nil, fmt.Errorf("API Key为空")
	}

	probeKeys := make([]*model.APIKey, 0, len(apiKeys))
	for _, apiKey := range apiKeys {
		if apiKey != nil && strings.TrimSpace(apiKey.APIKey) != "" {
			probeKeys = append(probeKeys, apiKey)
		}
	}
	// Probe concurrently, then aggregate in key order so the result matches a sequential run.
	type keyProbe struct {
		fetched *FetchModelsResponse
		err     error
	}
	probes := make([]keyProbe, len(probeKeys))
	sem := make(chan struct{}, modelFetchKeyConcurrency)
	var wg sync.WaitGroup
	for i, apiKey := range probeKeys {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			probes[i].fetched, probes[i].err = s.fetchModelsWithURLFallback(
				ctx, channelID, configuredURLs, overrideProtocol, []string{apiKey.APIKey}, client, headerRules,
			)
		})
	}
	wg.Wait()

	response := &FetchModelsResponse{
		Models:    make([]model.ModelEntry, 0),
		KeyModels: make([]FetchKeyModelsItem, 0, len(probeKeys)),
	}
	seenModels := make(map[string]struct{})
	successfulKeys := 0
	var firstKeyErr error
	for i, apiKey := range probeKeys {
		item := FetchKeyModelsItem{
			KeyIndex: apiKey.KeyIndex, Models: make([]model.ModelEntry, 0),
			probedKey: probedAPIKey{id: apiKey.ID, apiKey: apiKey.APIKey},
		}
		fetched, err := probes[i].fetched, probes[i].err
		if err != nil {
			item.Error = publicFetchModelsError(err)
			response.KeyModels = append(response.KeyModels, item)
			if firstKeyErr == nil {
				firstKeyErr = errors.New(item.Error)
			}
			continue
		}
		if len(fetched.Models) == 0 {
			item.Error = "上游未返回任何模型"
			response.KeyModels = append(response.KeyModels, item)
			if firstKeyErr == nil {
				firstKeyErr = errors.New(item.Error)
			}
			continue
		}
		successfulKeys++
		item.Models = append(item.Models, fetched.Models...)
		item.Protocol = fetched.Protocol
		item.Source = fetched.Source
		response.KeyModels = append(response.KeyModels, item)
		if response.Protocol == "" {
			response.Protocol = fetched.Protocol
			response.Source = fetched.Source
			response.Debug = fetched.Debug
		}
		for _, entry := range fetched.Models {
			key := strings.ToLower(model.RoutingModelName(entry.Model))
			if _, exists := seenModels[key]; exists {
				continue
			}
			seenModels[key] = struct{}{}
			response.Models = append(response.Models, entry)
		}
	}
	if successfulKeys == 0 {
		if firstKeyErr != nil {
			return nil, fmt.Errorf("所有 API Key 模型探测均失败: %w", firstKeyErr)
		}
		return nil, errors.New("所有 API Key 模型探测均失败")
	}
	return response, nil
}

/**
 * @brief 生成不包含上游正文的模型发现提示，保留 Cloudflare 验证原因。
 * @param err 探测错误；nil 返回通用失败提示
 * @return 可直接展示给管理员的错误描述
 */
func publicFetchModelsError(err error) string {
	if err == nil {
		return "模型探测失败"
	}
	if statusCode, headers, body, ok := parseFetchModelsStatus(err); ok {
		if util.ClassifyHTTPResponseWithMeta(statusCode, headers, []byte(body)).ChannelCooldownReason == "cloudflare_challenge" {
			return fmt.Sprintf("模型探测失败: 上游触发 Cloudflare 验证 (HTTP %d)", statusCode)
		}
		return fmt.Sprintf("模型探测失败: 上游返回 HTTP %d", statusCode)
	}
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(strings.ToLower(err.Error()), "timeout") {
		return "模型探测失败: 请求超时"
	}
	return "模型探测失败"
}

/**
 * @brief 判断模型发现失败是否仅与当前 Key 有关。
 * @param err 探测错误；nil 不切换 Key
 * @return 仅 Key 级错误返回 true，Cloudflare 验证返回 false
 */
func shouldTryNextKeyOnFetchModelsError(err error) bool {
	if err == nil {
		return false
	}
	statusCode, headers, body, ok := parseFetchModelsStatus(err)
	if !ok {
		return false
	}
	if statusCode == http.StatusTooManyRequests {
		return true
	}
	classification := util.ClassifyHTTPResponseWithMeta(statusCode, headers, []byte(body))
	return classification.Level == util.ErrorLevelKey
}

/**
 * @brief 判断模型发现失败是否需要冷却渠道 URL。
 * @param err 探测错误；nil 不冷却
 * @return 渠道级 HTTP 错误或网络失败返回 true
 */
func shouldCooldownURLOnFetchModelsError(err error) bool {
	if err == nil {
		return false
	}
	errMsg := err.Error()
	if statusCode, headers, body, ok := parseFetchModelsStatus(err); ok {
		if isAntigravityModelCapacityExhausted(statusCode, []byte(body)) {
			return false
		}
		classification := util.ClassifyHTTPResponseWithMeta(statusCode, headers, []byte(body))
		return classification.Level == util.ErrorLevelChannel
	}

	msgLower := strings.ToLower(errMsg)
	networkErrorMarkers := []string{
		"请求失败:",
		"读取响应失败:",
		"context deadline exceeded",
		"i/o timeout",
		"connection refused",
		"connection reset",
		"no route to host",
	}
	for _, marker := range networkErrorMarkers {
		if strings.Contains(msgLower, marker) {
			return true
		}
	}
	return false
}

/**
 * @brief 提取模型发现 HTTP 错误元数据，保留其他提供商已有的文本错误解析。
 * @param err 非 nil 的探测错误，可包含包装链
 * @return 上游状态码；无法识别时为 0
 * @return 上游响应头；文本错误没有响应头时为 nil
 * @return 上游错误正文；无法识别时为空
 * @return 是否识别出 HTTP 状态码
 */
func parseFetchModelsStatus(err error) (statusCode int, headers http.Header, body string, ok bool) {
	if statusErr, ok := errors.AsType[*util.ModelsHTTPError](err); ok {
		return statusErr.StatusCode, statusErr.Header, string(statusErr.Body), true
	}
	if metadataErr, ok := errors.AsType[*antigravityauth.MetadataError](err); ok {
		return metadataErr.HTTPStatus, nil, metadataErr.UpstreamResponseBody(), true
	}
	errMsg := err.Error()
	matches := fetchModelsHTTPStatusPattern.FindStringSubmatch(errMsg)
	if len(matches) < 2 {
		return 0, nil, "", false
	}

	code, err := strconv.Atoi(matches[1])
	if err != nil {
		return 0, nil, "", false
	}

	body = errMsg
	if fullMatch := matches[0]; fullMatch != "" {
		if _, after, ok := strings.Cut(errMsg, fullMatch); ok {
			body = strings.TrimLeft(after, "): \t")
		}
	}
	return code, nil, strings.TrimSpace(body), true
}

/**
 * @brief 使用单个 URL 和 Key 获取模型目录，并应用渠道请求头规则。
 * @param ctx 本次发现的取消与截止时间上下文
 * @param upstreamProtocol 上游模型发现协议
 * @param channelURL 上游基础地址
 * @param apiKey 用于认证的 API Key
 * @param client 渠道客户端；nil 使用模型发现默认客户端
 * @param headerRules 已校验的请求头规则，在默认 UA 和认证头设置后执行
 * @return 模型目录；失败时为 nil
 * @return 协议无目录或上游请求失败时返回错误，保留上游错误链
 * @details 官方原生决策目录与接口已支持模型取交集，不合成上游未列出的模型。
 */
func fetchModelsForConfig(ctx context.Context, upstreamProtocol, channelURL, apiKey string, client *http.Client, headerRules []model.CustomHeaderRule) (*FetchModelsResponse, error) {
	official := isOpenCodeOfficialEndpoint(channelURL)
	systemOne := util.NormalizeProtocol(upstreamProtocol) == util.ProtocolSystemOne
	fetchProtocol := upstreamProtocol
	fetchURL := channelURL
	decisionModel := ""
	if systemOne {
		fetchURL = strings.TrimRight(model.StripExactUpstreamURLMarker(channelURL), "/")
		target, err := url.Parse(channelURL)
		if err != nil {
			return nil, fmt.Errorf("解析模型目录 URL 失败: %w", err)
		}
		switch {
		case official:
			// OpenCode lists its jev-* models in the OpenAI catalog.
			fetchProtocol = util.ProtocolOpenAI
			fetchURL = strings.TrimSuffix(strings.TrimSuffix(fetchURL, "/systemone"), "/v1")
		case isGeminiAPIURL(target):
			fetchProtocol = util.ProtocolGemini
			decisionModel = "gemini-decision-1"
			fetchURL = strings.TrimSuffix(strings.TrimSuffix(fetchURL, "/decisions"), "/v1beta")
		case strings.EqualFold(target.Hostname(), "api.openai.com"):
			fetchProtocol = util.ProtocolOpenAI
			decisionModel = "gpt-6-luna"
			fetchURL = strings.TrimSuffix(strings.TrimSuffix(fetchURL, "/decisions"), "/v1")
		default:
			fetchURL = strings.TrimSuffix(fetchURL, "/systemone")
		}
	}
	normalizedProtocol := util.NormalizeProtocol(fetchProtocol)
	source := determineSource(fetchProtocol)

	var (
		modelNames []string
		fetcherStr string
		err        error
	)

	// 没有模型发现接口的协议直接返回预设列表。
	if source == "predefined" {
		modelNames = util.PredefinedModels(normalizedProtocol)
		if len(modelNames) == 0 {
			return nil, fmt.Errorf("协议 %s 暂无预设模型列表", normalizedProtocol)
		}
		fetcherStr = "predefined"
	} else {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		fetcher := util.NewModelsFetcher(fetchProtocol, client)
		fetcherStr = fmt.Sprintf("%T", fetcher)

		modelNames, err = fetcher.FetchModels(ctx, fetchURL, apiKey, func(req *http.Request) {
			applyHeaderRules(req.Header, headerRules)
		})
		if err != nil {
			return nil, fmt.Errorf(
				"获取模型列表失败(上游协议:%s, 规范化协议:%s, 数据来源:%s): %w",
				upstreamProtocol, normalizedProtocol, source, err,
			)
		}
	}

	if decisionModel != "" {
		modelNames = slices.DeleteFunc(modelNames, func(name string) bool { return name != decisionModel })
	} else if official {
		filtered := modelNames[:0]
		for _, name := range modelNames {
			if isOpenCodeSystemOneModel(name) == systemOne {
				filtered = append(filtered, name)
			}
		}
		modelNames = filtered
	}
	// 转换为 ModelEntry 格式，填充 RedirectModel 为 Model（方便前端编辑）
	models := make([]model.ModelEntry, len(modelNames))
	for i, name := range modelNames {
		models[i] = model.ModelEntry{
			Model:         name,
			RedirectModel: name, // 填充为请求模型名称
		}
	}

	return &FetchModelsResponse{
		Models:   models,
		Protocol: upstreamProtocol,
		Source:   source,
		Debug: &FetchModelsDebug{
			NormalizedProtocol: normalizedProtocol,
			Fetcher:            fetcherStr,
			ChannelURL:         channelURL,
		},
	}, nil
}

// determineSource 判断模型列表来源（辅助函数）
func determineSource(upstreamProtocol string) string {
	switch util.NormalizeProtocol(upstreamProtocol) {
	case util.ProtocolOpenAI, util.ProtocolGemini, util.ProtocolAnthropic, util.ProtocolCodex, util.ProtocolSystemOne:
		return "api" // 从API获取
	default:
		return "predefined" // 预定义列表
	}
}

type modelNormalizationOptions struct {
	lowercaseModels        bool
	stripModelSourcePrefix bool
}

type normalizedModelCandidate struct {
	upstreamModel   string
	sourcePrefixed  bool
	exactAliasMatch bool
}

func normalizeModelEntriesForSave(entries []model.ModelEntry, options modelNormalizationOptions) []model.ModelEntry {
	if len(entries) == 0 {
		return nil
	}

	seen := make(map[model.ModelEntryIdentity]int, len(entries))
	spelling := make(map[string]string, len(entries))
	candidates := make([]normalizedModelCandidate, 0, len(entries))
	normalized := make([]model.ModelEntry, 0, len(entries))
	for _, entry := range entries {
		clean := entry
		if err := clean.Validate(); err != nil {
			continue
		}
		if clean.Model == "" {
			continue
		}

		upstreamModel := clean.RedirectModel
		if upstreamModel == "" {
			upstreamModel = clean.Model
		}
		alias, sourcePrefixed := normalizeModelAlias(clean.Model, options)
		group := strings.ToLower(alias)
		if chosen, exists := spelling[group]; exists {
			alias = chosen
		} else {
			spelling[group] = alias
		}
		clean.Model = alias
		if upstreamModel == alias {
			clean.RedirectModel = ""
		} else {
			clean.RedirectModel = upstreamModel
		}

		candidate := normalizedModelCandidate{
			upstreamModel:   upstreamModel,
			sourcePrefixed:  sourcePrefixed,
			exactAliasMatch: upstreamModel == alias,
		}
		key := clean.Identity()
		if index, exists := seen[key]; exists {
			if preferNormalizedModelCandidate(candidate, candidates[index]) {
				candidates[index] = candidate
				normalized[index] = clean
			}
			continue
		}
		seen[key] = len(normalized)
		candidates = append(candidates, candidate)
		normalized = append(normalized, clean)
	}
	return normalized
}

func normalizeModelAlias(modelName string, options modelNormalizationOptions) (string, bool) {
	alias := modelName
	sourcePrefixed := false
	if options.stripModelSourcePrefix {
		if separator := strings.LastIndexByte(alias, '/'); separator >= 0 && separator+1 < len(alias) {
			alias = alias[separator+1:]
			sourcePrefixed = true
		}
	}
	if options.lowercaseModels {
		alias = strings.ToLower(alias)
	}
	return alias, sourcePrefixed
}

func preferNormalizedModelCandidate(candidate, current normalizedModelCandidate) bool {
	if candidate.exactAliasMatch != current.exactAliasMatch {
		return candidate.exactAliasMatch
	}
	if candidate.sourcePrefixed != current.sourcePrefixed {
		return !candidate.sourcePrefixed
	}
	return candidate.upstreamModel < current.upstreamModel
}

func modelEntriesEqual(left, right []model.ModelEntry) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if !left[i].Equal(right[i]) {
			return false
		}
	}
	return true
}

// reconcileScheduledCheckModel 在刷新归一化或移除模型后，保证定时检测别名仍然有效。
func reconcileScheduledCheckModel(cfg *model.Config, options modelNormalizationOptions) bool {
	if cfg == nil || cfg.ScheduledCheckModel == "" {
		return false
	}

	original := cfg.ScheduledCheckModel
	normalizedOriginal, _ := normalizeModelAlias(original, options)
	for _, entry := range cfg.ModelEntries {
		if strings.EqualFold(entry.Model, original) ||
			strings.EqualFold(entry.Model, normalizedOriginal) ||
			strings.EqualFold(entry.RedirectModel, original) {
			cfg.ScheduledCheckModel = entry.Model
			return cfg.ScheduledCheckModel != original
		}
	}

	cfg.ScheduledCheckModel = ""
	return true
}

func mergeModelEntries(cfg *model.Config, fetched []model.ModelEntry) (added int, changed bool) {
	configured := make(map[string]struct{}, len(cfg.ModelEntries)*2)
	seen := make(map[model.ModelEntryIdentity]struct{}, len(cfg.ModelEntries)+len(fetched))
	for _, entry := range cfg.ModelEntries {
		configured[strings.ToLower(entry.Model)] = struct{}{}
		if entry.RedirectModel != "" {
			configured[strings.ToLower(entry.RedirectModel)] = struct{}{}
		}
		seen[entry.Identity()] = struct{}{}
	}

	for _, entry := range fetched {
		if _, exists := configured[strings.ToLower(entry.Model)]; exists {
			continue
		}
		key := entry.Identity()
		if _, exists := seen[key]; exists {
			continue
		}
		cfg.ModelEntries = append(cfg.ModelEntries, entry)
		seen[key] = struct{}{}
		added++
	}

	return added, added > 0
}

func replaceModelEntries(cfg *model.Config, fetched []model.ModelEntry, options modelNormalizationOptions) (removed int, changed bool) {
	oldEntries := cfg.ModelEntries
	oldSet := make(map[string]struct{}, len(oldEntries))
	disabledAliases := make(map[string]struct{}, len(oldEntries))
	newSet := make(map[string]struct{}, len(fetched))
	modelIdentities := func(name string) []string {
		if name == "" {
			return nil
		}
		normalized, _ := normalizeModelAlias(name, options)
		return []string{
			strings.ToLower(name),
			strings.ToLower(normalized),
			strings.ToLower(model.RoutingModelName(name)),
			strings.ToLower(model.RoutingModelName(normalized)),
		}
	}
	rememberDisabled := func(name string) {
		for _, identity := range modelIdentities(name) {
			disabledAliases[identity] = struct{}{}
		}
	}
	isDisabled := func(name string) bool {
		for _, identity := range modelIdentities(name) {
			if _, exists := disabledAliases[identity]; exists {
				return true
			}
		}
		return false
	}

	// A normalized alias can contain several upstream targets. Carry row state by
	// target first; alias fallback is safe only for one-to-one groups.
	pricingByIdentity := make(map[string]*util.CustomModelPrice, len(oldEntries))
	pricingByRow := make(map[model.ModelEntryIdentity]*util.CustomModelPrice, len(oldEntries))
	disabledByRow := make(map[model.ModelEntryIdentity]bool, len(oldEntries))
	oldAliasCounts := make(map[string]int, len(oldEntries))
	fetchedGroupCounts := make(map[string]int, len(fetched))
	oldRoutingCounts := make(map[string]int, len(oldEntries))
	fetchedRoutingCounts := make(map[string]int, len(fetched))
	for _, entry := range fetched {
		fetchedGroupCounts[strings.ToLower(entry.Model)]++
		fetchedRoutingCounts[strings.ToLower(model.RoutingModelName(entry.Model))]++
	}
	for _, entry := range oldEntries {
		key := strings.ToLower(entry.Model)
		oldSet[key] = struct{}{}
		alias, _ := normalizeModelAlias(entry.Model, options)
		oldAliasCounts[strings.ToLower(alias)]++
		oldRoutingCounts[strings.ToLower(model.RoutingModelName(alias))]++
		rowIdentity := entry.Identity()
		rowIdentity.Model = strings.ToLower(alias)
		if entry.Pricing != nil {
			pricingByRow[rowIdentity] = entry.Pricing
			for _, identity := range modelIdentities(entry.Model) {
				if _, exists := pricingByIdentity[identity]; !exists {
					pricingByIdentity[identity] = entry.Pricing
				}
			}
		}
		if !entry.Disabled {
			continue
		}
		disabledByRow[rowIdentity] = true
		rememberDisabled(entry.Model)
		rememberDisabled(entry.RedirectModel)
	}
	for i := range fetched {
		key := strings.ToLower(fetched[i].Model)
		newSet[key] = struct{}{}
		rowIdentity := fetched[i].Identity()
		disabled := disabledByRow[rowIdentity]
		routingKey := strings.ToLower(model.RoutingModelName(fetched[i].Model))
		oneToOne := (oldAliasCounts[key] == 1 && fetchedGroupCounts[key] == 1) ||
			(oldRoutingCounts[routingKey] == 1 && fetchedRoutingCounts[routingKey] == 1)
		if oneToOne {
			disabled = disabled || isDisabled(fetched[i].Model) || isDisabled(fetched[i].RedirectModel)
		}
		fetched[i].Disabled = fetched[i].Disabled || disabled
		if fetched[i].Pricing == nil {
			fetched[i].Pricing = pricingByRow[rowIdentity]
			if fetched[i].Pricing == nil && oneToOne {
				for _, identity := range modelIdentities(fetched[i].Model) {
					if pricing := pricingByIdentity[identity]; pricing != nil {
						fetched[i].Pricing = pricing
						break
					}
				}
			}
		}
	}
	fetched = preserveConfiguredVariants(oldEntries, fetched)
	for _, entry := range fetched {
		newSet[strings.ToLower(entry.Model)] = struct{}{}
	}
	for key := range oldSet {
		if _, exists := newSet[key]; !exists {
			removed++
		}
	}

	if modelEntriesEqual(oldEntries, fetched) {
		return 0, false
	}

	cfg.ModelEntries = fetched
	return removed, true
}

// A discovery response cannot express an administrator's multi-target group.
// Keep those groups intact through replacement refreshes, including their order.
func preserveConfiguredVariants(existing, fetched []model.ModelEntry) []model.ModelEntry {
	counts := make(map[string]int, len(existing))
	for _, entry := range existing {
		counts[strings.ToLower(entry.Model)]++
	}
	protected := make(map[string]bool, len(counts))
	for name, count := range counts {
		protected[name] = count > 1
	}
	// A preserved variant can depend on one exact second-hop redirect. Keep that
	// bridge as configured, even when discovery lists its name as a direct model.
	lookup := &model.Config{ModelEntries: existing}
	for _, entry := range existing {
		if counts[strings.ToLower(entry.Model)] < 2 || entry.RedirectModel == "" {
			continue
		}
		if next := lookup.EnabledModelEntries(entry.RedirectModel); len(next) > 0 && next[0].RedirectModel != "" {
			protected[strings.ToLower(next[0].Model)] = true
		}
	}
	groups := make(map[string][]model.ModelEntry)
	order := make([]string, 0)
	for _, entry := range existing {
		key := strings.ToLower(entry.Model)
		if !protected[key] {
			continue
		}
		if len(groups[key]) == 0 {
			order = append(order, key)
		}
		groups[key] = append(groups[key], entry)
	}
	result := make([]model.ModelEntry, 0, len(existing)+len(fetched))
	inserted := make(map[string]bool, len(groups))
	for _, entry := range fetched {
		key := strings.ToLower(entry.Model)
		if group := groups[key]; len(group) > 0 {
			if !inserted[key] {
				result = append(result, group...)
				inserted[key] = true
			}
			continue
		}
		result = append(result, entry)
	}
	for _, key := range order {
		if !inserted[key] {
			result = append(result, groups[key]...)
		}
	}
	return result
}

// Existing single rows that normalize into a configured group remain distinct by target.
// Only newly discovered rows may be replaced wholesale by that group's configuration.
func normalizeExistingModelEntriesForRefresh(existing []model.ModelEntry, options modelNormalizationOptions) []model.ModelEntry {
	counts := make(map[string]int, len(existing))
	for _, entry := range existing {
		counts[strings.ToLower(entry.Model)]++
	}
	singles := make([]model.ModelEntry, 0, len(existing))
	groupSpelling := make(map[string]string)
	groupRows := make(map[model.ModelEntryIdentity]struct{})
	for _, entry := range existing {
		key := strings.ToLower(entry.Model)
		if counts[key] == 1 {
			singles = append(singles, entry)
		} else {
			groupSpelling[key] = entry.Model
			groupRows[entry.Identity()] = struct{}{}
		}
	}
	normalizedSingles := make(map[model.ModelEntryIdentity]model.ModelEntry, len(singles))
	for _, entry := range normalizeModelEntriesForSave(singles, options) {
		if spelling, exists := groupSpelling[strings.ToLower(entry.Model)]; exists {
			entry.Model = spelling
		}
		normalizedSingles[entry.Identity()] = entry
	}
	result := make([]model.ModelEntry, 0, len(existing))
	seenSingles := make(map[model.ModelEntryIdentity]struct{}, len(singles))
	for _, entry := range existing {
		if counts[strings.ToLower(entry.Model)] > 1 {
			result = append(result, entry)
			continue
		}
		one := normalizeModelEntriesForSave([]model.ModelEntry{entry}, options)
		if len(one) == 0 {
			continue
		}
		identity := one[0].Identity()
		if _, exists := groupRows[identity]; exists {
			continue
		}
		if _, exists := seenSingles[identity]; exists {
			continue
		}
		if normalized, exists := normalizedSingles[identity]; exists {
			result = append(result, normalized)
			seenSingles[identity] = struct{}{}
		}
	}
	return result
}
