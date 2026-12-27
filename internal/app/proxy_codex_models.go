package app

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"ccLoad/internal/codexauth"
	"ccLoad/internal/cursorauth"
	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	cliproxyregistry "ccLoad/internal/protocol/cliproxy/registry"
	"ccLoad/internal/protocol/cliproxy/thinking"
	"ccLoad/internal/util"

	"github.com/gin-gonic/gin"
	"golang.org/x/mod/semver"
)

/**
 * @brief GPT-6.3 Astra 的客户端持续工作指令与单轮时间预算，随 Codex 目录下发。
 */
var (
	//go:embed codex_prompts/persistent.md
	codexPersistentInstructions string ///< 会话持续工作指令。
	//go:embed codex_prompts/persistent_turn_budget.json
	codexPersistentTurnBudget json.RawMessage ///< 单轮指令、截止时间模板及刷新周期。
)

/**
 * @brief 一个公开 Responses 模型的路由元数据。
 */
type codexModelMetadata struct {
	audioInput       bool            ///< 所有候选路由都声明音频输入。
	grammarTools     bool            ///< 所有候选均能原生处理自定义语法工具。
	serviceTiers     json.RawMessage ///< 路由声明的服务等级，未知时为 nil。
	contextWindow    int             ///< 所有候选路由共同支持的上下文窗口，未知时为 0。
	reasoningLevels  []string        ///< 实际路由共同可用的等级。
	reasoningModes   []string        ///< 全部原生路由共同支持的客户端工作模式。
	multiAgentEffort string          ///< Ultra 使用的共同推理档位，空值交给客户端选择。
	reasoningKnown   bool            ///< 至少一条路由有明确的思考能力信息，包括不支持思考。
	cursorOnly       bool            ///< 所有候选均能由 Cursor Local Agent 传递内联图片。
	defaultEffort    string          ///< 全部候选一致声明的默认思考档位。
	cursorReasoning  bool            ///< 至少有一个候选含 Cursor 账号目录的证据。
}

/**
 * @brief 按已配置的 Responses 路由筛选模型并汇总目录信息，无需请求上游。
 * @param channels 当前令牌可访问的已启用渠道。
 * @param visibleModels 当前令牌可访问的公开模型名。
 * @return 至少有一个文本 Responses 路由的公开模型名。
 * @return 按公开模型名索引的路由元数据；没有候选时可为 nil。
 * @details Cursor 上下文窗口仅在所有候选路由都有相同目录值时声明，思考等级限定为共同支持的等级。
 */
func (s *Server) filterCodexResponsesModels(channels []*model.Config, visibleModels []string) ([]string, map[string]codexModelMetadata) {
	if len(visibleModels) == 0 {
		return visibleModels, nil
	}

	visible := make(map[string]struct{}, len(visibleModels))
	for _, modelID := range visibleModels {
		visible[modelID] = struct{}{}
	}

	metadata := make(map[string]codexModelMetadata, len(visibleModels))
	targets := make(map[string]string, len(visibleModels))
	for _, cfg := range channels {
		cfg = s.withOAuthBaseURLOverride(cfg)
		routes := s.codexResponsesRoutes(cfg)
		if len(routes) == 0 {
			continue
		}
		var sources []codexRouteSource
		var cursor *cursorauth.Credential
		for _, modelID := range cfg.GetModels() {
			if _, ok := visible[modelID]; !ok || modelID == "*" {
				continue
			}
			for _, selected := range s.enumerateModelRows(cfg, modelID) {
				for i, route := range routes {
					actualModel := s.resolveFinalUpstreamModel(cfg, selected, string(route.upstream))
					if !codexResponsesTextModel(actualModel) {
						continue
					}
					if sources == nil {
						sources = codexRouteSources(cfg, routes)
						cursor = cursorCatalogCredential(cfg)
					}
					declared := sources[i].serviceTiers(actualModel)
					modes, multiAgentEffort := sources[i].reasoningModes(actualModel)
					var window int
					var cursorModel, defaultEffort string
					if cursor != nil {
						cursorModel = s.resolveFinalUpstreamModel(cfg, selected, string(protocol.Codex))
						window, _ = cursorCatalogValue(cursor.ContextWindows, cursorModel)
						defaultEffort, _ = cursorCatalogValue(cursor.DefaultEfforts, cursorModel)
					}
					entry, seen := metadata[modelID]
					audio, grammar := route.inputCapabilities(actualModel, cfg)
					if !seen {
						entry.audioInput, entry.grammarTools = audio, grammar
						entry.serviceTiers, entry.contextWindow = declared, window
						entry.defaultEffort, entry.cursorOnly = defaultEffort, cfg.UsesCursorOAuth()
						entry.multiAgentEffort = multiAgentEffort
						targets[modelID] = actualModel
					} else {
						entry.audioInput = entry.audioInput && audio
						entry.grammarTools = entry.grammarTools && grammar
						entry.cursorOnly = entry.cursorOnly && cfg.UsesCursorOAuth()
						if entry.multiAgentEffort != multiAgentEffort {
							entry.multiAgentEffort = ""
						}
						if entry.defaultEffort != defaultEffort {
							entry.defaultEffort = ""
						}
						if targets[modelID] != actualModel || !bytes.Equal(entry.serviceTiers, declared) {
							entry.serviceTiers = nil
						}
						if entry.contextWindow != window {
							entry.contextWindow = 0
						}
					}
					levels, known := cursorCatalogEffortLevels(cursor, cursorModel)
					entry.cursorReasoning = entry.cursorReasoning || known
					if !known {
						levels, known = reasoningModelLevels(actualModel, route.upstream)
					}
					entry.reasoningKnown = entry.reasoningKnown || known
					entry.reasoningLevels = intersectReasoningLevels(entry.reasoningLevels, levels)
					entry.reasoningModes = intersectReasoningLevels(entry.reasoningModes, modes)
					metadata[modelID] = entry
				}
			}
		}
	}

	filtered := make([]string, 0, len(visibleModels))
	for _, modelID := range visibleModels {
		if _, ok := metadata[modelID]; ok {
			filtered = append(filtered, modelID)
		}
	}
	return filtered, metadata
}

type codexResponsesRoute struct {
	url      model.ChannelURL
	upstream protocol.Protocol
}

/**
 * @brief 仅公布目录和实际路由都支持的输入能力。
 * @param actualModel 解析别名后的上游模型。
 * @param cfg 本次候选路由所属渠道。
 * @return 该模型声明音频输入且转换链支持时为 true。
 * @return 原生 Codex 路由匹配官方 freeform 工具模板时为 true。
 */
func (route codexResponsesRoute) inputCapabilities(actualModel string, cfg *model.Config) (audio, grammar bool) {
	switch route.upstream {
	case protocol.Codex:
		if !cfg.UsesCodexOAuth() && cfg.GetAuthType() != model.AuthTypeAPIKey {
			return false, false
		}
		// Freeform templates in the official Codex client catalog.
		switch actualModel {
		case "gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-reserve", "gpt-6.1-terra", "gpt-6.1-sol",
			"gpt-6-astra", "gpt-6-sol", "gpt-6-luna", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna", "codex-auto-review", "gpt-5.5":
			grammar = true
		}
	case protocol.Gemini:
		if cfg.UsesAntigravityOAuth() {
			return false, false
		}
	default:
		return false, false
	}
	info := cliproxyregistry.LookupModelInfo(actualModel, string(route.upstream))
	return info != nil && slices.Contains(info.InputModalities, "audio"), grammar
}

func (s *Server) codexResponsesRoutes(cfg *model.Config) []codexResponsesRoute {
	var routes []codexResponsesRoute
	order := localUpstreamProtocolOrder(cfg.URLs)
	for _, candidateURL := range orderChannelAttemptURLs(s.urlSelector, cfg, cfg.GetURLs()) {
		if s.urlSelector.IsDisabled(cfg.ID, candidateURL.url) {
			continue
		}
		entry := cfg.URLs[candidateURL.idx]
		candidates, _ := protocolCandidatesForURL(
			entry, cfg.GetProtocolTransformMode(), protocol.Codex, protocol.RequestFamilyResponses, order,
		)
		for _, candidate := range candidates {
			routes = append(routes, codexResponsesRoute{url: entry, upstream: candidate})
		}
	}
	return routes
}

/**
 * @brief 生成模型目录时每条上游路由能提供的能力依据。
 */
type codexRouteSource struct {
	manifest    *codexauth.ModelManifest ///< 与当前账号和端点匹配的 OAuth 快照。
	officialAPI bool                     ///< 使用静态 Key 的 OpenAI 官方 API。
	nativeModes bool                     ///< 原生 Responses 路由且账号允许使用工作模式。
}

/**
 * @brief 每个渠道只解析一次凭证，按端点区分原生与转换路由。
 * @param cfg 令牌可见的渠道。
 * @param routes 渠道上的 Responses 候选路由。
 * @return 与 routes 顺序一致的能力来源。
 */
func codexRouteSources(cfg *model.Config, routes []codexResponsesRoute) []codexRouteSource {
	sources := make([]codexRouteSource, len(routes))
	var credential *codexauth.Credential
	if cfg.UsesCodexOAuth() {
		credential, _ = codexauth.ParseCredential([]byte(cfg.OAuthCredential))
	}
	for i, route := range routes {
		// Only native Responses keeps service_tier; Responses -> Chat conversion drops it.
		if route.upstream != protocol.Codex {
			continue
		}
		if cfg.UsesCodexOAuth() {
			sources[i].nativeModes = credential != nil && !strings.EqualFold(credential.PlanType, "free")
			endpoint, err := codexauth.ModelsEndpoint(route.url.URL)
			if err == nil && credential != nil && credential.ModelManifest.Matches(credential, endpoint) {
				sources[i].manifest = credential.ModelManifest
			}
			continue
		}
		parsed, err := url.Parse(route.url.URL)
		sources[i].nativeModes = cfg.GetAuthType() == model.AuthTypeAPIKey
		sources[i].officialAPI = sources[i].nativeModes && err == nil && isOfficialOpenAIAPIURL(parsed)
	}
	return sources
}

/**
 * @brief 判断地址是否为 OpenAI 官方公开 API
 * @param u 渠道或出站请求地址
 * @return 仅 https、默认端口且不含用户信息的 api.openai.com 为 true
 */
func isOfficialOpenAIAPIURL(u *url.URL) bool {
	return u.Scheme == "https" && u.User == nil &&
		strings.EqualFold(u.Hostname(), "api.openai.com") && (u.Port() == "" || u.Port() == "443")
}

/**
 * @brief 匹配实际目标的工作模式及官方多代理推理档位。
 * @param actualModel 已应用模型重定向和请求体规则的上游模型。
 * @return 可向 Codex 声明的模式；公开 API 的 Persistent 使用独立对象，不能接收客户端的 disabled。
 * @return Ultra 首选的固定档位；空值沿用客户端选择。
 */
func (source codexRouteSource) reasoningModes(actualModel string) ([]string, string) {
	if !source.nativeModes {
		return nil, ""
	}
	modes := cliproxyregistry.LookupCodexModes(actualModel)
	if source.officialAPI || actualModel != "gpt-6.3-astra" {
		modes = slices.DeleteFunc(modes, func(mode string) bool { return mode == "persistent" })
	}
	switch actualModel {
	case "gpt-6.3-astra", "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-astra":
		return modes, "xhigh"
	}
	return modes, ""
}

/**
 * @brief 按账号快照或官方 API 的服务等级策略生成目录字段。
 * @param actualModel 当前路由的实际模型。
 * @return JSON 服务等级列表，未知时为 nil，目录中省略该字段。
 */
func (source codexRouteSource) serviceTiers(actualModel string) json.RawMessage {
	if source.manifest != nil {
		for _, entry := range source.manifest.Models {
			if entry.Slug == actualModel && !bytes.Equal(bytes.TrimSpace(entry.ServiceTiers), []byte("null")) {
				return entry.ServiceTiers
			}
		}
		return nil
	}
	if !source.officialAPI {
		return nil
	}
	tiers := []codexauth.ServiceTier{{ID: "priority", Name: "Fast", Description: "Priority processing for lower latency."}}
	if util.IsOpenAIModelOrSnapshot(actualModel, "gpt-6-astra") {
		tiers = append(tiers, codexauth.ServiceTier{ID: "ultrafast", Name: "Ultrafast", Description: fmt.Sprintf("Lowest latency; %gx Standard token pricing.",
			util.OpenAIServiceTierMultiplier(actualModel, "ultrafast", util.OpenAIRateCardAPI, time.Now()))})
	} else if !util.IsOpenAIModelOrSnapshot(actualModel, "gpt-6.3-astra") {
		return nil
	}
	encoded, _ := json.Marshal(tiers)
	return encoded
}

func codexResponsesTextModel(modelID string) bool {
	if _, imageOnly := canonicalCodexImageModel(modelID); imageOnly {
		return false
	}
	baseModelID := modelID
	if slash := strings.LastIndexByte(baseModelID, '/'); slash >= 0 {
		baseModelID = baseModelID[slash+1:]
	}
	if util.ModelFamily(modelID) == "text-embedding" || strings.HasPrefix(strings.ToLower(baseModelID), "text-embedding-") {
		return false
	}
	if modalities, known := util.ModelOutputModalities(modelID); known {
		return slices.Contains(modalities, "text")
	}
	// Unknown custom aliases keep the administrator's configured route semantics.
	return true
}

/**
 * @brief 写出 Codex 模型目录并处理 ETag 条件请求。
 * @param c 当前 HTTP 请求和响应。
 * @param modelIDs 可以提供 Responses 的公开模型名。
 * @param multiAgent 是否为 Codex 客户端声明多代理能力。
 * @param metadata 按公开模型名索引的路由元数据。
 */
func handleListCodexModels(c *gin.Context, modelIDs []string, multiAgent bool, metadata map[string]codexModelMetadata) {
	version := strings.TrimSpace(c.Query("client_version"))
	pi := version == "pi"
	if i := strings.IndexAny(version, "-+"); i >= 0 {
		version = version[:i]
	}
	version = "v" + strings.TrimLeft(version, "vV")
	valid := semver.IsValid(version)
	extended := !valid || semver.Compare(version, "v0.144.0") >= 0
	persistent := !valid || semver.Compare(version, "v0.177.0") >= 0
	models := make([]map[string]any, 0, len(modelIDs))
	for _, modelID := range modelIDs {
		entry := codexModelDescriptor(modelID, multiAgent, extended, persistent, metadata[modelID])
		if pi {
			entry["supports_openai_grammar_tools"] = metadata[modelID].grammarTools
		}
		models = append(models, entry)
	}
	body, err := json.Marshal(struct {
		Models []map[string]any `json:"models"`
	}{Models: models})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to encode models"})
		return
	}

	digest := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(digest[:]) + `"`
	c.Header("Cache-Control", "private, no-cache")
	c.Header("ETag", etag)
	if matchesCodexModelsETag(c.GetHeader("If-None-Match"), etag) {
		c.Status(http.StatusNotModified)
		c.Writer.WriteHeaderNow()
		return
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", body)
}

func matchesCodexModelsETag(header, etag string) bool {
	for candidate := range strings.SplitSeq(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || strings.TrimPrefix(candidate, "W/") == etag {
			return true
		}
	}
	return false
}

/**
 * @brief 为公开模型生成 Codex 目录项。
 * @param modelID 对客户端公开的模型名。
 * @param multiAgent 是否声明多代理能力。
 * @param extended 客户端是否支持 max 和 Ultra。
 * @param persistent 客户端是否支持 Persistent 时间预算。
 * @param metadata 已从候选路由确认的服务等级、上下文窗口和思考等级。
 * @return Codex 模型目录项；`service_tiers` 保留未知、空列表与已声明列表的区别。
 */
func codexModelDescriptor(modelID string, multiAgent, extended, persistent bool, metadata codexModelMetadata) map[string]any {
	openAIInfo := cliproxyregistry.LookupModelInfo(modelID, "openai")
	info := openAIInfo
	if info == nil {
		info = cliproxyregistry.LookupModelInfo(modelID)
	}
	preset, hasPreset := codexModelPresets[modelID]
	if info == nil && !hasPreset {
		preset.reasoningLevels = defaultCodexReasoningLevels
		if metadata.reasoningKnown {
			preset.reasoningLevels = metadata.reasoningLevels
		}
	}
	defaultReasoning, reasoningLevels := codexModelReasoningLevels(openAIInfo, preset, metadata, extended)
	contextWindow := metadata.contextWindow
	if contextWindow == 0 {
		contextWindow = 200000
		if info != nil && info.ContextLength > 0 {
			contextWindow = info.ContextLength
		} else if preset.contextWindow > 0 {
			contextWindow = preset.contextWindow
		}
	}
	supportsImage := metadata.cursorOnly || preset.supportsImage
	if info != nil {
		if slices.Contains(info.InputModalities, "image") {
			supportsImage = true
		}
	}
	inputModalities := []string{"text"}
	if supportsImage {
		inputModalities = append(inputModalities, "image")
	}
	if metadata.audioInput {
		inputModalities = append(inputModalities, "audio")
	}
	messages := map[string]any{
		"instructions_template":  "You are a coding assistant. Follow the user's instructions and any applicable repository guidance.",
		"instructions_variables": nil,
		"approvals":              nil,
		"collaboration_modes":    nil,
		"auto_review":            nil,
		"permissions":            nil,
		"multi_agent":            nil,
		"token_budget":           nil,
		"guardian_v2":            nil,
	}
	model := map[string]any{
		"slug":                                 modelID,
		"display_name":                         formatModelDisplayName(modelID),
		"description":                          "Model available through ccLoad.",
		"default_reasoning_level":              defaultReasoning,
		"multi_agent_reasoning_effort":         nil,
		"shell_type":                           "unified_exec",
		"visibility":                           "list",
		"supported_in_api":                     true,
		"priority":                             50,
		"additional_speed_tiers":               []string{},
		"default_service_tier":                 nil,
		"availability_nux":                     nil,
		"upgrade":                              nil,
		"model_messages":                       messages,
		"include_skills_usage_instructions":    false,
		"include_plugin_usage_instructions":    false,
		"include_apps_usage_instructions":      false,
		"supports_reasoning_summary_parameter": false,
		"default_reasoning_summary":            "auto",
		"support_verbosity":                    false,
		"default_verbosity":                    nil,
		"apply_patch_tool_type":                nil,
		"web_search_tool_type":                 "text",
		"truncation_policy":                    map[string]any{"mode": "bytes", "limit": 10000},
		"supports_image_detail_original":       false,
		"supports_parallel_tool_calls":         false,
		"context_window":                       contextWindow,
		"max_context_window":                   nil,
		"auto_compact_token_limit":             nil,
		"comp_hash":                            nil,
		"effective_context_window_percent":     95,
		"experimental_supported_tools":         []string{},
		"input_modalities":                     inputModalities,
		"supports_search_tool":                 false,
		"use_responses_lite":                   false,
		"node_repl_auto_review_required":       false,
		"node_repl_disabled":                   false,
		"auto_review_model_override":           nil,
		"model_specialty":                      nil,
		"tool_mode":                            nil,
		"multi_agent_version":                  nil,
	}
	if len(metadata.serviceTiers) > 0 {
		model["service_tiers"] = metadata.serviceTiers
	}
	if multiAgent {
		model["multi_agent_version"] = "v2"
	}
	if extended && slices.Contains(metadata.reasoningModes, "ultra") {
		reasoningLevels = append(reasoningLevels, map[string]string{"effort": "ultra", "description": "Maximum reasoning with automatic task delegation"})
		if metadata.multiAgentEffort != "" {
			model["multi_agent_reasoning_effort"] = metadata.multiAgentEffort
		}
	}
	if persistent && slices.Contains(metadata.reasoningModes, "persistent") {
		reasoningLevels = append(reasoningLevels, map[string]string{"effort": "persistent", "description": "Keep working on long-running tasks"})
		messages["persistent_instructions"] = codexPersistentInstructions
		messages["persistent_turn_budget"] = codexPersistentTurnBudget
		model["supports_reasoning_effort_updates"] = true
	}
	model["supported_reasoning_levels"] = reasoningLevels
	return model
}

type codexModelPreset struct {
	contextWindow   int
	reasoningLevels []string
	supportsImage   bool
}

/**
 * @brief Codex 目录中五档模型与未知模型共用的思考等级。
 */
var defaultCodexReasoningLevels = []string{"low", "medium", "high", "xhigh", "max"}

var codexModelPresets = map[string]codexModelPreset{
	"gpt-6.2-astra": {contextWindow: 272000, reasoningLevels: defaultCodexReasoningLevels, supportsImage: true},
	"gpt-6.2-sol":   {contextWindow: 500000, reasoningLevels: defaultCodexReasoningLevels, supportsImage: true},
	"gpt-6.1-sol":   {contextWindow: 272000, reasoningLevels: defaultCodexReasoningLevels, supportsImage: true},
	"gpt-6-sol":     {contextWindow: 272000, reasoningLevels: defaultCodexReasoningLevels, supportsImage: true},
	"gpt-6-luna":    {contextWindow: 272000, reasoningLevels: defaultCodexReasoningLevels, supportsImage: true},
	"gpt-4o":        {contextWindow: 128000, supportsImage: true},
}

/**
 * @brief 生成 Codex 可选档位列表及其显示默认值。
 * @param info 公开模型名对应的 OpenAI 内置目录项，未收录时为 nil。
 * @param preset 公开模型名的补充静态目录。
 * @param metadata Cursor 账号或原生工作模式路由共同支持的档位。
 * @param extended 客户端能否识别 max。
 * @return 优先取候选一致的目录默认值，再选 medium 或首个可用档位；无档位时为 none。
 * @return Codex 思考等级对象列表；没有共同等级时只列 none。
 */
func codexModelReasoningLevels(info *cliproxyregistry.ModelInfo, preset codexModelPreset, metadata codexModelMetadata, extended bool) (string, []map[string]string) {
	fallback := []map[string]string{{"effort": "none", "description": "No reasoning effort"}}
	var supported []string
	if info != nil && info.Thinking != nil {
		supported = info.Thinking.Levels
	} else {
		supported = preset.reasoningLevels
	}
	if metadata.cursorReasoning || len(metadata.reasoningModes) > 0 {
		supported = metadata.reasoningLevels
	}

	descriptions := map[string]string{
		"low":    "Fast responses with lighter reasoning",
		"medium": "Balanced reasoning for everyday tasks",
		"high":   "Greater reasoning depth for complex tasks",
		"xhigh":  "Extra-high reasoning depth for difficult tasks",
	}
	if extended {
		descriptions["max"] = "Maximum reasoning depth for the hardest tasks"
	}
	if metadata.cursorReasoning {
		descriptions[string(thinking.LevelNone)] = "No reasoning effort"
		descriptions[string(thinking.LevelMinimal)] = "Minimal reasoning for simple tasks"
	}
	levels := make([]map[string]string, 0, len(supported))
	defaultLevel := ""
	for _, level := range supported {
		if description, ok := descriptions[level]; ok {
			levels = append(levels, map[string]string{"effort": level, "description": description})
			if defaultLevel == "" || (defaultLevel == "none" && level != "none") || level == "medium" {
				defaultLevel = level
			}
		}
	}
	if len(levels) == 0 {
		return "none", fallback
	}
	if descriptions[metadata.defaultEffort] != "" && slices.Contains(supported, metadata.defaultEffort) {
		defaultLevel = metadata.defaultEffort
	}
	return defaultLevel, levels
}
