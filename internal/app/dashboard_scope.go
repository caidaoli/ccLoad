package app

import (
	"context"
	"regexp"
	"strings"

	"ccLoad/internal/model"
	"ccLoad/internal/util"

	"github.com/gin-gonic/gin"
)

var (
	tokenLogURLPattern    = regexp.MustCompile(`https?://[^\s"'<>]+`)
	tokenLogSecretPattern = regexp.MustCompile(`\b(?:sk[-_]|key[-_]|AIza)[A-Za-z0-9._-]+`)
)

type tokenLogChannelMetadata struct {
	APIKeys      []string
	APIKeyHashes map[string]struct{}
}

/**
 * @brief 令牌用户可见的日志字段，真实计费量与展示估算分别返回。
 */
type tokenLogEntry struct {
	ID                       int64                       `json:"id"`
	Time                     model.JSONTime              `json:"time"`
	ChannelID                int64                       `json:"channel_id,omitempty"`
	ChannelName              string                      `json:"channel_name,omitempty"`
	ClientProtocol           string                      `json:"client_protocol,omitempty"`
	UpstreamProtocol         string                      `json:"upstream_protocol,omitempty"`
	LogSource                string                      `json:"log_source"`
	Model                    string                      `json:"model"`
	ActualModel              string                      `json:"actual_model,omitempty"`
	ResponseModel            string                      `json:"response_model,omitempty"`
	StatusCode               int                         `json:"status_code"`
	Message                  string                      `json:"message"`
	Duration                 float64                     `json:"duration"`
	IsStreaming              bool                        `json:"is_streaming"`
	UpstreamWebsocket        bool                        `json:"upstream_websocket,omitempty"`
	FirstByteTime            float64                     `json:"first_byte_time"`
	ServiceTier              string                      `json:"service_tier,omitempty"`
	ThinkingEffort           string                      `json:"thinking_effort,omitempty"`
	InputTokens              int                         `json:"input_tokens"`
	OutputTokens             int                         `json:"output_tokens"`
	ReasoningTokens          int                         `json:"reasoning_tokens,omitempty"`
	UsageEstimate            *model.TokenUsageEstimate   `json:"usage_estimate,omitempty"` ///< 不参与实际用量或费用汇总。
	CacheReadInputTokens     int                         `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int                         `json:"cache_creation_input_tokens"`
	Cache5mInputTokens       int                         `json:"cache_5m_input_tokens"`
	Cache30mInputTokens      int                         `json:"cache_30m_input_tokens"` ///< OpenAI 30 分钟缓存写入。
	Cache12hInputTokens      int                         `json:"cache_12h_input_tokens"` ///< OpenAI 12 小时缓存写入。
	Cache1hInputTokens       int                         `json:"cache_1h_input_tokens"`
	Cost                     float64                     `json:"cost"`
	EffectiveCost            float64                     `json:"effective_cost"`
	CostBreakdown            *util.StandardCostBreakdown `json:"cost_breakdown,omitempty"`
	ClientIn                 *int64                      `json:"client_in,omitempty"`    ///< 四向流量字节数，写入规则见 model.LogEntry。
	ClientOut                *int64                      `json:"client_out,omitempty"`   ///< ccLoad → 客户端。
	UpstreamIn               *int64                      `json:"upstream_in,omitempty"`  ///< 上游 → ccLoad。
	UpstreamOut              *int64                      `json:"upstream_out,omitempty"` ///< ccLoad → 上游。
}

type dashboardLogEntry struct {
	*model.LogEntry
	CostBreakdown *util.StandardCostBreakdown `json:"cost_breakdown,omitempty"`
}

// logModelPriceFunc 返回当前可确定的渠道价格与 service_tier 价目；无法辨别选中行时不展示重算明细。
type logModelPriceFunc func(entry *model.LogEntry) (*util.CustomModelPrice, util.OpenAIRateCard, bool)

/**
 * @brief 为没有计费明细快照的日志加载当前渠道价目。
 * @param ctx 查询渠道配置的上下文。
 * @param logs 当前页的日志。
 * @return 用于重现历史明细的价目解析器；渠道无法读取时按全局价目解析。
 */
func (s *Server) logModelPrices(ctx context.Context, logs []*model.LogEntry) logModelPriceFunc {
	configs := make(map[int64]*model.Config)
	for _, entry := range logs {
		if entry == nil || entry.CostBreakdown != nil || entry.ChannelID <= 0 || entry.Cost <= 0 {
			continue
		}
		if _, loaded := configs[entry.ChannelID]; loaded {
			continue
		}
		cfg, err := s.GetConfig(ctx, entry.ChannelID)
		if err != nil {
			cfg = nil
		}
		configs[entry.ChannelID] = cfg
	}
	return func(entry *model.LogEntry) (*util.CustomModelPrice, util.OpenAIRateCard, bool) {
		cfg := configs[entry.ChannelID]
		// 只有 Codex OAuth 日志会带 CodexHasCredits，渠道已删除时仍可确定积分价目。
		rateCard := openAIRateCard(entry.CodexHasCredits || cfg.UsesCodexOAuth(), entry.CodexHasCredits)
		if cfg == nil {
			return nil, rateCard, true
		}
		actual := entry.ActualModel
		if actual == "" {
			actual = model.RoutingModelName(entry.Model)
		}
		logical := s.resolveChannelRoutingModel(cfg, entry.Model)
		var matched *util.CustomModelPrice
		matches := 0
		for _, row := range cfg.ModelEntries {
			if !strings.EqualFold(model.RoutingModelName(row.Model), logical) {
				continue
			}
			selected := modelRoutingSelection{
				logicalModel: logical,
				entry:        row,
				fuzzyMatched: !strings.EqualFold(model.RoutingModelName(entry.Model), logical),
			}
			if strings.EqualFold(s.resolveFinalUpstreamModel(cfg, selected, entry.UpstreamProtocol), actual) {
				if matches > 0 && !matched.Equal(row.Pricing) {
					return nil, rateCard, false
				}
				matched = row.Pricing
				matches++
			}
		}
		if matches == 0 && cfg.UsesAntigravityOAuth() && strings.EqualFold(actual, antigravityWebSearchFallbackModel) {
			// Web Search replaces the routed model after row selection. Its log retains
			// the selected row's price, which cannot be recovered from this model name.
			return nil, rateCard, false
		}
		return matched, rateCard, true
	}
}

/**
 * @brief 读取计费明细快照，旧日志沿用当前价目推算明细。
 * @param entry 待投影的日志。
 * @param modelPrice 没有明细快照时使用的价目解析器，可为 nil。
 * @return 标准成本明细；没有快照且费用为零或渠道价目不确定时返回 nil。
 */
func buildLogCostBreakdown(entry *model.LogEntry, modelPrice logModelPriceFunc) *util.StandardCostBreakdown {
	if entry == nil {
		return nil
	}
	if entry.CostBreakdown != nil {
		return entry.CostBreakdown
	}
	if entry.Cost <= 0 {
		return nil
	}
	var price *util.CustomModelPrice
	rateCard := openAIRateCard(entry.CodexHasCredits, entry.CodexHasCredits)
	if modelPrice != nil {
		var identifiable bool
		price, rateCard, identifiable = modelPrice(entry)
		if !identifiable {
			return nil
		}
	}
	billingModel := util.ResolveBillingModel(entry.ActualModel, entry.Model)
	if entry.UpstreamProtocol == util.ProtocolSystemOne {
		price = util.DecisionModelPrice(billingModel, price)
	}
	cache5mTokens := entry.Cache5mInputTokens
	cache1hTokens := entry.Cache1hInputTokens
	if cache5mTokens+cache1hTokens+entry.Cache30mInputTokens+entry.Cache12hInputTokens == 0 && entry.CacheCreationInputTokens > 0 {
		// 旧日志只有缓存创建总量；历史计费语义等同 5m 缓存创建。
		cache5mTokens = entry.CacheCreationInputTokens
	}
	breakdown := util.CalculateStandardCostBreakdownWithPrice(
		billingModel,
		entry.ServiceTier,
		rateCard,
		entry.Time.Time,
		price,
		entry.InputTokens,
		entry.OutputTokens,
		entry.CacheReadInputTokens,
		cache5mTokens,
		cache1hTokens, entry.Cache30mInputTokens, entry.Cache12hInputTokens,
	)
	return &breakdown
}

func projectDashboardLogs(logs []*model.LogEntry, modelPrice logModelPriceFunc) []dashboardLogEntry {
	projected := make([]dashboardLogEntry, 0, len(logs))
	for _, entry := range logs {
		if entry == nil {
			continue
		}
		projected = append(projected, dashboardLogEntry{
			LogEntry:      entry,
			CostBreakdown: buildLogCostBreakdown(entry, modelPrice),
		})
	}
	return projected
}

/**
 * @brief 按令牌日志白名单投影并清除消息中的渠道秘密。
 * @param logs 已按令牌身份筛选的日志。
 * @param channels 用于消息脱敏的渠道元数据。
 * @param modelPrice 当前渠道价格解析器。
 * @return 可向令牌用户返回的日志，估算不影响实际成本。
 */
func projectTokenLogs(logs []*model.LogEntry, channels map[int64]tokenLogChannelMetadata, modelPrice logModelPriceFunc) []tokenLogEntry {
	projected := make([]tokenLogEntry, 0, len(logs))
	for _, entry := range logs {
		if entry == nil {
			continue
		}
		multiplier := entry.CostMultiplier
		if multiplier < 0 {
			multiplier = 1
		}
		channel, channelExists := channels[entry.ChannelID]
		message := "[redacted]"
		canSanitize := entry.ChannelID <= 0
		if channelExists && entry.APIKeyHash != "" {
			_, canSanitize = channel.APIKeyHashes[entry.APIKeyHash]
		}
		if canSanitize {
			message = sanitizeTokenLogMessage(entry, channel.APIKeys)
		}
		projected = append(projected, tokenLogEntry{
			ID:                       entry.ID,
			Time:                     entry.Time,
			ChannelID:                entry.ChannelID,
			ChannelName:              entry.ChannelName,
			ClientProtocol:           entry.ClientProtocol,
			UpstreamProtocol:         entry.UpstreamProtocol,
			LogSource:                entry.LogSource,
			Model:                    entry.Model,
			ActualModel:              entry.ActualModel,
			ResponseModel:            entry.ResponseModel,
			StatusCode:               entry.StatusCode,
			Message:                  message,
			Duration:                 entry.Duration,
			IsStreaming:              entry.IsStreaming,
			UpstreamWebsocket:        entry.UpstreamWebsocket,
			FirstByteTime:            entry.FirstByteTime,
			ServiceTier:              entry.ServiceTier,
			ThinkingEffort:           entry.ThinkingEffort,
			InputTokens:              entry.InputTokens,
			OutputTokens:             entry.OutputTokens,
			ReasoningTokens:          entry.ReasoningTokens,
			UsageEstimate:            entry.UsageEstimate,
			CacheReadInputTokens:     entry.CacheReadInputTokens,
			CacheCreationInputTokens: entry.CacheCreationInputTokens,
			Cache5mInputTokens:       entry.Cache5mInputTokens,
			Cache1hInputTokens:       entry.Cache1hInputTokens,
			Cache30mInputTokens:      entry.Cache30mInputTokens,
			Cache12hInputTokens:      entry.Cache12hInputTokens,
			Cost:                     entry.Cost,
			EffectiveCost:            entry.Cost * multiplier,
			CostBreakdown:            buildLogCostBreakdown(entry, modelPrice),
			ClientIn:                 entry.ClientIn,
			ClientOut:                entry.ClientOut,
			UpstreamIn:               entry.UpstreamIn,
			UpstreamOut:              entry.UpstreamOut,
		})
	}
	return projected
}

func sanitizeTokenLogMessage(entry *model.LogEntry, channelAPIKeys []string) string {
	message := entry.Message
	sensitiveValues := []string{
		entry.BaseURL,
		entry.APIKeyUsed,
		entry.APIKeyHash,
		entry.ChannelName,
		entry.ClientIP,
	}
	sensitiveValues = append(sensitiveValues, channelAPIKeys...)
	for _, sensitive := range sensitiveValues {
		if sensitive != "" {
			message = strings.ReplaceAll(message, sensitive, "[redacted]")
		}
	}
	message = tokenLogURLPattern.ReplaceAllString(message, "[redacted]")
	message = tokenLogSecretPattern.ReplaceAllString(message, "[redacted]")
	const maxSummaryRunes = 512
	runes := []rune(message)
	if len(runes) > maxSummaryRunes {
		message = string(runes[:maxSummaryRunes]) + "…"
	}
	return message
}

// ApplyWebIdentityScope forces API-token sessions to their bound log scope.
func ApplyWebIdentityScope(c *gin.Context, filter *model.LogFilter) {
	identity, ok := WebIdentityFromContext(c)
	if !ok || identity.Role != model.WebRoleAPIToken {
		return
	}
	tokenID := identity.AuthTokenID
	if tokenID <= 0 {
		tokenID = 1<<63 - 1
	}
	filter.AuthTokenID = &tokenID
	filter.LogSource = model.LogSourceProxy
	if identity.HideChannels {
		filter.ChannelID = nil
		filter.ChannelName = ""
		filter.ChannelNameLike = ""
	}
}

func hideTokenChannels(c *gin.Context) bool {
	identity, ok := WebIdentityFromContext(c)
	return ok && identity.Role == model.WebRoleAPIToken && identity.HideChannels
}

func isAPITokenWebRequest(c *gin.Context) bool {
	identity, ok := WebIdentityFromContext(c)
	return ok && identity.Role == model.WebRoleAPIToken
}
