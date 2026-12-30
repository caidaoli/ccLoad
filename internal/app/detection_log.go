package app

import (
	"context"
	"log"
	"strings"
	"time"

	"ccLoad/internal/config"
	"ccLoad/internal/model"
	"ccLoad/internal/traffic"
	"ccLoad/internal/util"
)

func selectScheduledCheckModel(cfg *model.Config) (string, string) {
	if cfg == nil || len(cfg.ModelEntries) == 0 {
		return "", "no models configured"
	}
	if cfg.ScheduledCheckModel == "" {
		models := cfg.GetModels()
		if len(models) == 0 {
			return "", "no enabled models"
		}
		return models[0], ""
	}
	if cfg.SupportsModel(cfg.ScheduledCheckModel) {
		return cfg.ScheduledCheckModel, ""
	}
	return "", "scheduled_check_model is not configured on this channel"
}

func detectionLogFromResult(cfg *model.Config, logSource, requestModel, actualModel string, key channelTestKeySelection, clientIP, requestThinkingEffort string, result map[string]any) *model.LogEntry {
	entry := &model.LogEntry{
		Time:             model.JSONTime{Time: time.Now()},
		LogSource:        logSource,
		Model:            requestModel,
		ClientIP:         clientIP,
		APIKeyUsed:       key.apiKey,
		CostMultiplier:   key.costMultiplier,
		BaseURL:          getResultString(result, "base_url"),
		ClientProtocol:   getResultString(result, "client_protocol"),
		UpstreamProtocol: getResultString(result, "upstream_protocol"),
		StatusCode:       getResultIntOrDefault(result, "status_code", 0),
		Duration:         float64(getResultInt64OrDefault(result, "duration_ms", 0)) / 1000,
		FirstByteTime:    float64(getResultInt64OrDefault(result, "first_byte_duration_ms", 0)) / 1000,
		Cost:             getResultFloat64OrDefault(result, "cost_usd", 0),
		IsStreaming:      getResultBoolOrDefault(result, "is_streaming", false),
		ThinkingEffort:   detectionThinkingEffort(requestThinkingEffort, result),
		CodexHasCredits:  cfg != nil && cfg.UsesCodexOAuth() && result["codex_has_credits"] == true,
	}
	entry.CostBreakdown, _ = result["cost_breakdown"].(*util.StandardCostBreakdown)
	if cfg != nil {
		entry.ChannelID = cfg.ID
	}
	if actualModel != "" && actualModel != requestModel {
		entry.ActualModel = actualModel
	}
	if result["cost_unknown"] == true {
		entry.ReasoningDecision = &model.ReasoningDecision{Status: "manual_test", CostUnknown: true}
	}
	populateDetectionUsage(entry, result, entry.UpstreamProtocol)
	entry.Message = detectionMessage(result)
	if debugData, ok := getResultDebugData(result, "debug_data"); ok {
		entry.DebugData = debugData
	}
	return entry
}

func detectionThinkingEffort(requestThinkingEffort string, result map[string]any) string {
	effort := normalizeThinkingEffort(requestThinkingEffort)
	if upstream := extractThinkingEffortFromPayload(result); upstream != "" {
		effort = upstream
	}
	if apiResponse, ok := getResultMap(result, "api_response"); ok {
		if upstream := extractThinkingEffortFromPayload(apiResponse); upstream != "" {
			effort = upstream
		}
	}
	return effort
}

func detectionSkipLog(cfg *model.Config, logSource, modelName, reason string) *model.LogEntry {
	return &model.LogEntry{
		Time:           model.JSONTime{Time: time.Now()},
		LogSource:      logSource,
		ChannelID:      cfg.ID,
		Model:          modelName,
		StatusCode:     0,
		Message:        detectionLogError(reason),
		CostMultiplier: cfg.CostMultiplier,
	}
}

/**
 * @brief 写入检测或测试日志，成功后记录 URL 结果。
 * @param ctx 检测请求的上下文，提供流量句柄；调用时已取消则不写入，被取消的检测不计为渠道失败。
 * @param entry 待写入的日志，移交后不得再修改。
 * @note 有流量句柄时最迟在请求结束时写入，此时 ctx 往往已取消，故写入不受取消影响；否则同步写入。
 */
func (s *Server) persistDetectionLog(ctx context.Context, entry *model.LogEntry) {
	if err := ctx.Err(); err != nil {
		log.Printf("[WARN] 检测日志写入失败: %v", err)
		return
	}
	traffic.RequestFrom(ctx).Log(entry, func(entry *model.LogEntry) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), config.LogFlushTimeoutMs*time.Millisecond)
		defer cancel()
		if err := s.store.AddLog(ctx, entry); err != nil {
			log.Printf("[WARN] 检测日志写入失败: %v", err)
			return
		}
		s.recordURLRequestFromLog(entry)
	})
}

/**
 * @brief 提取检测结果中的真实用量，并独立保留不参与计费的估算。
 * @param entry 待填充的日志。
 * @param result 管理测试或聊天的执行结果。
 * @param upstreamProtocol 用于归一化客户端响应的上游协议。
 */
func populateDetectionUsage(entry *model.LogEntry, result map[string]any, upstreamProtocol string) {
	entry.UsageEstimate, _ = result["usage_estimate"].(*model.TokenUsageEstimate)
	if usage, ok := getResultMap(result, "usage"); ok {
		populateLogEntryUsage(entry, usage)
		return
	}

	usage, ok := getNestedMap(result, "api_response", "usage")
	if !ok {
		return
	}
	if normalized, ok := normalizeDetectionUsage(usage, upstreamProtocol); ok {
		populateLogEntryUsage(entry, normalized)
		return
	}
	populateLogEntryUsage(entry, usage)
}

func normalizeDetectionUsage(usage map[string]any, upstreamProtocol string) (map[string]any, bool) {
	var accumulator usageAccumulator
	accumulator.applyUsage(usage, upstreamProtocol)
	if accumulator.usageVersion == 0 {
		return nil, false
	}

	input, output, cacheRead, cacheCreation := accumulator.normalizedUsage(upstreamProtocol)
	return map[string]any{
		"input_tokens":                input,
		"output_tokens":               output,
		"reasoning_tokens":            accumulator.ReasoningTokens,
		"cache_read_input_tokens":     cacheRead,
		"cache_creation_input_tokens": cacheCreation,
		"cache_5m_input_tokens":       accumulator.Cache5mInputTokens,
		"cache_1h_input_tokens":       accumulator.Cache1hInputTokens,
		"cache_30m_input_tokens":      accumulator.Cache30mInputTokens,
		"cache_12h_input_tokens":      accumulator.Cache12hInputTokens,
	}, true
}

func populateLogEntryUsage(entry *model.LogEntry, usage map[string]any) {
	entry.InputTokens = getMapIntOrDefault(usage, "input_tokens", 0)
	entry.OutputTokens = getMapIntOrDefault(usage, "output_tokens", 0)
	entry.ReasoningTokens = getMapIntOrDefault(usage, "reasoning_tokens", 0)
	entry.CacheReadInputTokens = getMapIntOrDefault(usage, "cache_read_input_tokens", 0)
	entry.Cache5mInputTokens = getMapIntOrDefault(usage, "cache_5m_input_tokens", 0)
	entry.Cache1hInputTokens = getMapIntOrDefault(usage, "cache_1h_input_tokens", 0)
	entry.Cache30mInputTokens = getMapIntOrDefault(usage, "cache_30m_input_tokens", 0)
	entry.Cache12hInputTokens = getMapIntOrDefault(usage, "cache_12h_input_tokens", 0)
	entry.CacheCreationInputTokens = getMapIntOrDefault(usage, "cache_creation_input_tokens", entry.Cache5mInputTokens+entry.Cache1hInputTokens+entry.Cache30mInputTokens+entry.Cache12hInputTokens)
	if entry.CacheCreationInputTokens == 0 {
		entry.CacheCreationInputTokens = entry.Cache5mInputTokens + entry.Cache1hInputTokens + entry.Cache30mInputTokens + entry.Cache12hInputTokens
	}
}

/**
 * @brief 提取检测的日志文本，保留上游原文及管理接口的本地化响应。
 * @param result 手动或定时检测结果。
 * @return 检测摘要，没有消息时返回 unknown。
 */
func detectionMessage(result map[string]any) string {
	if msg := strings.TrimSpace(getResultString(result, "error")); msg != "" {
		apiError, _ := getResultMap(result, "api_error")
		if extractTestAPIErrorMessage(apiError) == msg || strings.Contains(getResultString(result, "upstream_response_body"), msg) {
			return truncateUTF8(msg, maxProxyLogMessageBytes)
		}
		return detectionLogError(msg)
	}
	if msg := getResultString(result, "message"); strings.TrimSpace(msg) != "" {
		return msg
	}
	return "unknown"
}

/**
 * @brief 管理接口的中文提示还用于 URL 故障分类，仅在写检测日志时替换本地标题。
 */
var detectionErrorTitles = map[string]string{
	"流式请求首个有效内容超时":                 "gateway timeout",
	"流式请求总超时":                      "gateway timeout",
	"非流式请求超时":                      "gateway timeout",
	"网络请求失败":                       "upstream request failed",
	"读取响应失败":                       "upstream read failed",
	"读取流式响应失败":                     "upstream stream read failed",
	"API返回错误状态":                    "upstream status",
	"渠道测试已取消":                      "channel test canceled",
	"客户端已取消请求":                     "downstream: canceled",
	"渠道已达到RPM限制":                   "channel RPM limit reached",
	"渠道已达到并发限制":                    "channel concurrency limit reached",
	"渠道URL为空":                      "missing channel URL",
	"渠道测试失败":                       "channel test failed",
	"未找到可用URL":                     "no available channel URL",
	"未找到支持 OpenAI Images API 的URL": "no URL supports the OpenAI Images API",
	"上游返回空结果":                      "empty upstream result",
	"上游返回空响应":                      "empty upstream response",
	"上游返回空响应体":                     "empty upstream response",
	"上游返回了非预期响应":                   "unexpected upstream response",
	"上游返回了无效的 JSON 响应":             "invalid upstream JSON",
	"上游返回错误":                       "upstream error",
	"上游返回了结构化错误":                   "upstream error",
	"上游响应中没有可显示文本":                 "no text in upstream response",
	"上游响应中没有可显示图片":                 "no image in upstream response",
	"Chat Completions 响应中没有可显示图片":  "no image in chat completion",
	"解析 WebSocket URL 失败":          "invalid WebSocket URL",
	"创建HTTP请求失败":                   "HTTP request creation failed",
	"构造测试请求失败":                     "test request creation failed",
	"构造 Anthropic 测试身份失败":          "Anthropic identity setup failed",
	"解码 Anthropic 测试响应失败":          "Anthropic response decoding failed",
	"解码 Anthropic 对话响应失败":          "Anthropic response decoding failed",
	"解包 Antigravity 测试请求失败":        "Antigravity request unwrapping failed",
	"解包 Antigravity 测试响应失败":        "Antigravity response unwrapping failed",
	"转换测试响应失败":                     "response conversion failed",
	"刷新 OAuth 凭证失败":                "OAuth refresh failed",
	"Cursor 凭证不可用":                 "Cursor credentials unavailable",
	"Cursor 推理需要导入 User API Key":   "Cursor requires a user API key",
	"Cursor SDK Bridge 未返回结果":      "empty Cursor SDK bridge result",
	"该模型未配置可用 Key":                 "no available API key for model",
	"URL 不支持 OpenAI Images API":    "URL does not support the OpenAI Images API",
}

/**
 * @brief 保留模型、协议、凭证类型和底层错误等诊断信息。
 * @param message 检测失败或跳过原因。
 * @return 英文摘要，外部错误保留原文。
 */
func detectionLogError(message string) string {
	message = truncateUTF8(strings.TrimSpace(message), maxProxyLogMessageBytes)
	title, detail, _ := strings.Cut(message, ": ")
	switch {
	case strings.HasPrefix(title, "加载 ") && strings.HasSuffix(title, " 凭证失败"):
		title = strings.TrimSuffix(strings.TrimPrefix(title, "加载 "), " 凭证失败") + " credential load failed"
	case strings.HasPrefix(title, "URL 不支持当前协议 "):
		title = "URL does not support " + strings.TrimPrefix(title, "URL 不支持当前协议 ")
	case strings.HasPrefix(title, "上游返回错误 HTTP "):
		title = "upstream status " + strings.TrimPrefix(title, "上游返回错误 HTTP ")
	case strings.HasSuffix(title, "没有可用的 API Key"):
		title = "no available API key for model"
	case strings.HasSuffix(title, "的配置行均已停用"):
		title = "all model entries disabled"
	case strings.HasSuffix(title, "不在此渠道的支持列表中"):
		title = "model not supported by channel"
	case strings.HasPrefix(title, "生图响应超过 "):
		title = "image response too large"
	case strings.HasPrefix(title, "不支持的 OAuth 认证类型 "):
		title = "unsupported OAuth type " + strings.TrimPrefix(title, "不支持的 OAuth 认证类型 ")
	case strings.HasSuffix(title, "不受 Codex Images API 支持；可用模型"), strings.HasPrefix(title, "xAI Images API 不支持模型 "):
		title = "unsupported image model, available models"
	case detectionErrorTitles[title] != "":
		title = detectionErrorTitles[title]
	default:
		return message
	}
	if detail != "" {
		if translated := detectionErrorTitles[detail]; translated != "" {
			detail = translated
		}
		title += ": " + detail
	}
	return truncateUTF8(title, maxProxyLogMessageBytes)
}

func getResultString(result map[string]any, key string) string {
	if result == nil {
		return ""
	}
	if value, ok := result[key].(string); ok {
		return value
	}
	return ""
}

func getResultIntOrDefault(result map[string]any, key string, fallback int) int {
	if result == nil {
		return fallback
	}
	if value, ok := getResultInt(result[key]); ok {
		return value
	}
	return fallback
}

func getResultInt64OrDefault(result map[string]any, key string, fallback int64) int64 {
	if result == nil {
		return fallback
	}
	if value, ok := getResultInt64(result[key]); ok {
		return value
	}
	return fallback
}

func getResultFloat64OrDefault(result map[string]any, key string, fallback float64) float64 {
	if result == nil {
		return fallback
	}
	switch value := result[key].(type) {
	case float64:
		return value
	case int:
		return float64(value)
	case int64:
		return float64(value)
	default:
		return fallback
	}
}

func getResultBoolOrDefault(result map[string]any, key string, fallback bool) bool {
	if result == nil {
		return fallback
	}
	if value, ok := result[key].(bool); ok {
		return value
	}
	return fallback
}

func getResultDebugData(result map[string]any, key string) (*model.DebugLogEntry, bool) {
	if result == nil {
		return nil, false
	}
	value, ok := result[key].(*model.DebugLogEntry)
	return value, ok && value != nil
}

func getNestedMap(result map[string]any, outerKey, innerKey string) (map[string]any, bool) {
	outer, ok := result[outerKey].(map[string]any)
	if !ok {
		return nil, false
	}
	inner, ok := outer[innerKey].(map[string]any)
	return inner, ok
}

func getResultMap(result map[string]any, key string) (map[string]any, bool) {
	if result == nil {
		return nil, false
	}
	value, ok := result[key].(map[string]any)
	return value, ok
}

func getMapIntOrDefault(m map[string]any, key string, fallback int) int {
	if value, ok := getResultInt(m[key]); ok {
		return value
	}
	return fallback
}
