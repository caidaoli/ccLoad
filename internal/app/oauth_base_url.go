package app

import (
	"strings"

	"ccLoad/internal/config"
	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
)

/**
 * @brief 为 OAuth 请求应用全局地址，旧版 Antigravity 内置地址列表统一使用 daily。
 * @param cfg 渠道配置快照。
 * @return 地址需要覆盖时返回请求私有副本，否则返回原配置。
 * @note 不修改缓存或持久化配置。跨服务回退可能让沙箱 403 覆盖最初的限流或容量错误。
 */
func (s *Server) withOAuthBaseURLOverride(cfg *model.Config) *model.Config {
	var settingKey string
	entry := model.ChannelURL{}
	switch {
	case cfg.UsesCodexOAuth():
		settingKey = config.CodexBaseURLSettingKey
		entry.Exact = true
		entry.Protocols = []string{string(protocol.Codex)}
	case cfg.UsesXAIOAuth():
		settingKey = config.XAIBaseURLSettingKey
		entry.Protocols = []string{string(protocol.Codex)}
	case cfg.UsesAntigravityOAuth():
		settingKey = config.AntigravityURLSettingKey
		entry.Protocols = []string{string(protocol.Gemini)}
	case cfg.UsesAnthropicOAuth():
		settingKey = config.AnthropicBaseURLSettingKey
		entry.Protocols = []string{string(protocol.Anthropic)}
	default:
		return cfg
	}

	entry.URL = strings.TrimSpace(s.configService.GetString(settingKey, ""))
	if entry.URL == "" && cfg.UsesAntigravityOAuth() && usesAntigravityDefaultBaseURLs(cfg.URLs) {
		entry.URL = antigravityDailyBaseURL
	}
	if entry.URL == "" {
		return cfg
	}

	runtimeCfg := cfg.Clone()
	runtimeCfg.URLs = model.ChannelURLs{entry}
	return runtimeCfg
}
