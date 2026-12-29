package protocol

import (
	"encoding/json"
	"strings"

	"ccLoad/internal/protocol/cliproxy/registry"
	"ccLoad/internal/protocol/cliproxy/thinking"
	"ccLoad/internal/protocol/cliproxy/util"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

/**
 * @brief 将关闭请求映射到目标 Gemini 模型支持的最低思考量。
 * @param model 实际上游模型。
 * @return 支持等级时返回最低档，否则为空。
 * @return 无等级时使用的 token 预算，允许关闭或目录未知时为零。
 */
func GeminiMinimumThinking(model string) (string, int) {
	// Gemini 目录也包含 Antigravity 变体，但 Claude 的等级不能用作 Gemini 思考等级。
	if util.IsClaudeModel(model) {
		return "", 0
	}
	info := registry.LookupModelInfo(strings.ToLower(model), "gemini")
	if info == nil || info.Thinking == nil {
		return "", 0
	}
	if len(info.Thinking.Levels) > 0 {
		return thinking.ClampEffortToLevels("minimal", info.Thinking.Levels), 0
	}
	if info.Thinking.ZeroAllowed {
		return "", 0
	}
	return "", info.Thinking.Min
}

/**
 * @brief 把跨协议的显式关闭转换为 Gemini 可用的等级或预算，移除转换器自动请求的思考摘要。
 * @param from 客户端协议，原生 Gemini 的预算由调用方决定。
 * @param model 实际上游模型。
 * @param source 传入转换器的请求，已应用消息级思考指令。
 * @param body 转换后的 Gemini 请求。
 * @param antigravity 请求是否带 Antigravity 的 request 信封。
 * @return 修正后的请求，未显式关闭时保留转换结果。
 * @return 写入思考配置失败时返回 JSON 编辑错误。
 */
func ApplyGeminiThinkingOff(from Protocol, model string, source, body []byte, antigravity bool) ([]byte, error) {
	var off bool
	switch from {
	case Anthropic:
		cfg := gjson.GetBytes(source, "thinking")
		switch cfg.Get("type").Str {
		case "disabled":
			off = true
		case "enabled":
			budget := cfg.Get("budget_tokens")
			off = budget.Type == gjson.Number && budget.Num == 0
		}
	case OpenAI:
		off = strings.EqualFold(strings.TrimSpace(gjson.GetBytes(source, "reasoning_effort").Str), "none")
	case Codex:
		off = strings.EqualFold(strings.TrimSpace(gjson.GetBytes(source, "reasoning.effort").Str), "none")
	}
	if !off {
		return body, nil
	}
	path := "generationConfig.thinkingConfig"
	if antigravity {
		path = "request." + path
	}
	config := make(map[string]any)
	if from == OpenAI {
		// Chat 可携带原生配置和显式摘要开关，其他转换器会自行生成 includeThoughts。
		gjson.GetBytes(body, path).ForEach(func(key, value gjson.Result) bool {
			if key.Str != "thinkingBudget" && key.Str != "thinkingLevel" {
				config[key.Str] = json.RawMessage(value.Raw)
			}
			return true
		})
	}
	if level, budget := GeminiMinimumThinking(model); level != "" {
		config["thinkingLevel"] = level
	} else {
		config["thinkingBudget"] = budget
	}
	return sjson.SetBytes(body, path, config)
}
