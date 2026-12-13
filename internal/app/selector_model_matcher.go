package app

import (
	modelpkg "ccLoad/internal/model"
)

// configSupportsModel 检查渠道是否支持指定模型
func (s *Server) configSupportsModel(cfg *modelpkg.Config, model string) bool {
	if model == "*" {
		return true
	}
	return cfg.SupportsModel(model)
}

// configSupportsModelWithFuzzyMatch 检查渠道是否支持指定模型（含模糊匹配）
//
// 匹配策略（按优先级）：
// 1. 精确匹配：cfg.SupportsModel(model)
// 2. 模糊匹配（需启用 model_fuzzy_match）：sonnet → claude-sonnet-4-5-20250929
//
// 模糊匹配会返回匹配到的完整模型名，在 prepareRequestBody 中用于替换请求体中的模型名。
func (s *Server) configSupportsModelWithFuzzyMatch(cfg *modelpkg.Config, model string) bool {
	if s.configSupportsModel(cfg, model) {
		return true
	}
	if model == "*" {
		return false
	}

	// 模糊匹配：sonnet -> claude-sonnet-4-5-20250929
	if s.modelFuzzyMatch {
		if _, ok := cfg.FuzzyMatchModel(model); ok {
			return true
		}
	}

	return false
}

/**
 * @brief 校验模糊匹配解析出的公开模型名，保留精确匹配与显式别名的权限语义。
 * @param cfg 候选渠道。
 * @param name 请求已归一化的路由模型。
 * @param restriction 令牌模型权限快照。
 * @return 模糊匹配的实际公开模型在黑名单中时返回 true。
 */
func (s *Server) fuzzyModelDenied(cfg *modelpkg.Config, name string, restriction modelpkg.ModelRestriction) bool {
	if !s.modelFuzzyMatch || !restriction.IsDenyList() || name == "*" || cfg.SupportsModel(name) {
		return false
	}
	matched, ok := cfg.FuzzyMatchModel(name)
	return ok && !restriction.Allows(matched)
}
