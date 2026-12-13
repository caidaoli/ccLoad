package app

import (
	"context"
	"net/url"
	"slices"
	"strings"

	modelpkg "ccLoad/internal/model"
	"ccLoad/internal/protocol"
	"ccLoad/internal/storage"
	"ccLoad/internal/util"
)

func normalizeOptionalProtocol(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	return util.NormalizeProtocol(value)
}

// selectCandidatesByClientProtocol 返回所有启用渠道；clientProtocol 仅用于计算客户端协议对应的模型冷却键。
func (s *Server) selectCandidatesByClientProtocol(ctx context.Context, clientProtocol string) ([]*modelpkg.Config, error) {
	channels, err := s.getEnabledChannelsSnapshotByModel(ctx, "*")
	if err != nil {
		return nil, err
	}
	return s.filterCooldownChannels(ctx, channels, "*", clientProtocol)
}

/**
 * @brief 仅从 System One 渠道精确匹配模型并应用冷却和排序
 * @param ctx 请求上下文
 * @param model 路由模型，不做模糊回退
 * @return 可用候选；无可用渠道时为空
 * @return 候选或冷却状态加载失败
 */
func (s *Server) selectSystemOneCandidates(ctx context.Context, model string) ([]*modelpkg.Config, error) {
	channels, err := s.systemOneCandidatePool(ctx, model)
	if err != nil {
		return nil, err
	}
	return s.filterCooldownChannels(ctx, channels, model, util.ProtocolSystemOne)
}

/**
 * @brief 获取支持模型的全部启用 System One 渠道，不提前剔除冷却候选
 * @param ctx 请求上下文
 * @param model 精确匹配的路由模型
 * @return 原始合格候选，外层切片归调用方所有
 * @return 存储读取失败
 */
func (s *Server) systemOneCandidatePool(ctx context.Context, model string) ([]*modelpkg.Config, error) {
	return readThroughChannelCache(
		s,
		func(cache *storage.ChannelCache) ([]*modelpkg.Config, error) {
			return cache.GetEnabledSystemOneChannelsSnapshotByModel(ctx, model)
		},
		func() ([]*modelpkg.Config, error) {
			return s.store.GetEnabledSystemOneChannelsByModel(ctx, model)
		},
	)
}

// alphaSearchUpstreamURLs removes exact URLs for other Codex endpoints and
// endpoints that recently proved they do not implement alpha/search.
// Exact Codex Responses URLs stay eligible: forwarding rewrites them to the
// sibling alpha/search path, matching CLIProxyAPI's official
// https://chatgpt.com/backend-api/codex/alpha/search target.
// API-key channels must declare the Codex protocol, matching CLIProxyAPI's
// alpha-search opt-in. Normal base URLs remain eligible because the request
// path is appended later.
func (s *Server) alphaSearchUpstreamURLs(cfg *modelpkg.Config) []string {
	if cfg == nil {
		return nil
	}
	compatible := make([]string, 0, len(cfg.URLs))
	for _, entry := range cfg.URLs {
		if !alphaSearchCredentialAllowsURL(cfg, entry) {
			continue
		}
		rawURL := entry.RuntimeURL()
		key := protocolCapabilityKey{
			channelID: cfg.ID, baseURL: rawURL,
			clientProtocol: protocol.Codex, requestFamily: protocol.RequestFamilyAlphaSearch,
		}
		if cached, known := s.protocolCapabilities.get(key); known && cached == protocolUnsupported {
			continue
		}
		if !modelpkg.HasExactUpstreamURLMarker(rawURL) {
			compatible = append(compatible, rawURL)
			continue
		}

		parsed, err := url.Parse(modelpkg.StripExactUpstreamURLMarker(rawURL))
		if err != nil {
			continue
		}
		family := protocol.DetectRequestFamily(parsed.Path)
		if family == protocol.RequestFamilyAlphaSearch {
			compatible = append(compatible, rawURL)
			continue
		}
		if _, ok := protocol.RewriteResponsesPathToAlphaSearch(parsed.Path); ok {
			compatible = append(compatible, rawURL)
		}
	}
	return compatible
}

func alphaSearchCredentialAllowsURL(cfg *modelpkg.Config, entry modelpkg.ChannelURL) bool {
	if cfg != nil && cfg.UsesCodexOAuth() {
		return true
	}
	return slices.Contains(entry.Protocols, string(protocol.Codex))
}

/**
 * @brief 选择具有 Alpha Search 端点能力的渠道，并应用冷却和排序
 * @param ctx 请求上下文
 * @param modelName 路由模型；空值匹配所有模型
 * @return 可用候选；无可用渠道时为空
 * @return 候选或冷却状态加载失败
 */
func (s *Server) selectAlphaSearchCandidates(ctx context.Context, modelName string) ([]*modelpkg.Config, error) {
	channels, err := s.alphaSearchCandidatePool(ctx, modelName)
	if err != nil {
		return nil, err
	}
	routeModel := modelName
	if routeModel == "" {
		routeModel = "*"
	}
	return s.filterCooldownChannels(ctx, channels, routeModel, string(protocol.Codex))
}

/**
 * @brief 获取具备 Alpha Search 端点能力的全部启用候选，保留冷却渠道
 * @param ctx 请求上下文
 * @param modelName 路由模型；空值匹配所有模型
 * @return 端点能力过滤后的候选，外层切片归调用方所有
 * @return 存储读取失败
 */
func (s *Server) alphaSearchCandidatePool(ctx context.Context, modelName string) ([]*modelpkg.Config, error) {
	routeModel := modelName
	if routeModel == "" {
		routeModel = "*"
	}
	channels, err := s.getEnabledChannelsSnapshotByModel(ctx, routeModel)
	if err != nil {
		return nil, err
	}

	compatible := make([]*modelpkg.Config, 0, len(channels))
	for _, cfg := range channels {
		if cfg == nil {
			continue
		}

		urls := s.alphaSearchUpstreamURLs(cfg)
		if len(urls) == 0 {
			continue
		}
		if len(urls) != len(cfg.GetURLs()) {
			configuredURLs := cfg.URLs
			cfg = cfg.Clone()
			allowed := make(map[string]struct{}, len(urls))
			for _, runtimeURL := range urls {
				allowed[runtimeURL] = struct{}{}
			}
			cfg.URLs = cfg.URLs[:0]
			for _, entry := range configuredURLs {
				if _, ok := allowed[entry.RuntimeURL()]; ok {
					cfg.URLs = append(cfg.URLs, entry)
				}
			}
		}
		compatible = append(compatible, cfg)
	}

	return compatible, nil
}

// fuzzyModelCandidates 返回按模糊匹配支持 model 的全部启用渠道（不做冷却过滤）。
func (s *Server) fuzzyModelCandidates(ctx context.Context, model string) ([]*modelpkg.Config, error) {
	if model == "*" {
		return nil, nil
	}
	source, err := s.getEnabledChannelsSnapshotByModel(ctx, "*")
	if err != nil {
		return nil, err
	}
	if len(source) == 0 {
		source, err = s.store.ListConfigs(ctx)
		if err != nil {
			return nil, err
		}
	}

	candidates := make([]*modelpkg.Config, 0, len(source))
	for _, cfg := range source {
		if cfg == nil || !cfg.Enabled || cfg.IsSystemOne() {
			continue
		}
		if s.configSupportsModelWithFuzzyMatch(cfg, model) {
			candidates = append(candidates, cfg)
		}
	}
	return candidates, nil
}

/**
 * @brief 判断启用渠道是否配置了路由模型，忽略临时冷却、额度和时段限制。
 * @param ctx 请求上下文
 * @param model 路由使用的模型名
 * @param clientProtocol System One 使用独立模型池；普通协议沿用精确和模糊匹配
 * @return 有匹配配置时为 true；无具体模型或查询失败时也返回 true，避免误报 404
 */
func (s *Server) modelConfigured(ctx context.Context, model string, clientProtocol protocol.Protocol) bool {
	if model == "" || model == "*" {
		return true
	}
	if clientProtocol == protocol.SystemOne {
		channels, err := s.systemOneCandidatePool(ctx, model)
		return err != nil || len(channels) > 0
	}
	if channels, err := s.getEnabledChannelsSnapshotByModel(ctx, model); err != nil || len(channels) > 0 {
		return true
	}
	candidates, err := s.fuzzyModelCandidates(ctx, model)
	return err != nil || len(candidates) > 0
}

/**
 * @brief 按模型选择通过令牌策略和冷却规则的候选渠道。
 * @param ctx 请求上下文，包含令牌身份。
 * @param model 已归一化的路由模型。
 * @param clientProtocol 客户端协议，参与冷却判定。
 * @return 排序后的可用渠道，无可用渠道时为空。
 * @return 读库失败或全部模糊候选因模型黑名单被排除时返回错误，后者为 errGenerationModelDenied。
 */
func (s *Server) selectCandidatesByModelAndClientProtocol(ctx context.Context, model string, clientProtocol string) ([]*modelpkg.Config, error) {
	normalizedType := normalizeOptionalProtocol(clientProtocol)

	channels, err := s.getEnabledChannelsSnapshotByModel(ctx, model)
	if err != nil {
		return nil, err
	}

	// 先做冷却/成本过滤，但不触发“全冷却兜底”，以便后续还能继续做模糊匹配回退。
	filtered, err := s.filterCooldownChannelsStrict(ctx, channels, model, normalizedType)
	if err != nil {
		return nil, err
	}
	if len(filtered) > 0 {
		return filtered, nil
	}

	// 兜底：全量查询（用于“模糊匹配回退”以及最终“全冷却兜底”场景）
	// 注意：此处不能以 len(channels)==0 作为是否回退的条件。
	// 精确候选可能存在但全部在冷却/成本限额下不可用，这时仍需尝试模糊匹配补充候选。
	allCandidates, err := s.fuzzyModelCandidates(ctx, model)
	if err != nil {
		return nil, err
	}
	if len(allCandidates) > 0 {
		if tokenHash := channelRestrictionTokenFromContext(ctx); tokenHash != "" {
			restriction := s.authService.getModelRestriction(tokenHash)
			allCandidates = slices.DeleteFunc(allCandidates, func(cfg *modelpkg.Config) bool {
				return s.fuzzyModelDenied(cfg, model, restriction)
			})
			if len(allCandidates) == 0 {
				return nil, errGenerationModelDenied
			}
		}
	}

	// 再次过滤，但仍不触发“全冷却兜底”：先把可用的候选尽可能找出来。
	filtered, err = s.filterCooldownChannelsStrict(ctx, allCandidates, model, normalizedType)
	if err != nil {
		return nil, err
	}
	if len(filtered) > 0 {
		return filtered, nil
	}

	// 最终兜底：如果候选存在但全部在冷却中，让全冷却兜底逻辑选择“最早恢复”的渠道。
	return s.filterCooldownChannels(ctx, allCandidates, model, normalizedType)
}
