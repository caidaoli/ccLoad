package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"ccLoad/internal/protocol"
	"ccLoad/internal/protocol/cliproxy/claude/gemini"
	oaiclaude "ccLoad/internal/protocol/cliproxy/claude/openai/chat-completions"
	oairespclaude "ccLoad/internal/protocol/cliproxy/claude/openai/responses"
	claudecodex "ccLoad/internal/protocol/cliproxy/codex/claude"
	geminicodex "ccLoad/internal/protocol/cliproxy/codex/gemini"
	oaicodex "ccLoad/internal/protocol/cliproxy/codex/openai/chat-completions"
	translatorcommon "ccLoad/internal/protocol/cliproxy/common"
	claudegemini "ccLoad/internal/protocol/cliproxy/gemini/claude"
	oaigemini "ccLoad/internal/protocol/cliproxy/gemini/openai/chat-completions"
	openairespgemini "ccLoad/internal/protocol/cliproxy/gemini/openai/responses"
	"ccLoad/internal/protocol/cliproxy/openai/claude"
	openaigemini "ccLoad/internal/protocol/cliproxy/openai/gemini"
	openairesponses "ccLoad/internal/protocol/cliproxy/openai/openai/responses"
	cliproxyutil "ccLoad/internal/protocol/cliproxy/util"
)

/**
 * @brief 将 Chat Completions 请求适配到 Gemini。
 * @param _ 此转换不依赖渠道策略。
 * @param model 上游模型。
 * @param raw Chat Completions 请求正文。
 * @param stream 是否请求流式响应。
 * @return Gemini 请求正文。
 * @return 请求格式错误或目标协议无法表达时的转换错误。
 */
func cliproxyOpenAIRequestToGemini(_ context.Context, model string, raw []byte, stream bool) ([]byte, error) {
	if err := cliproxyValidateOpenAIRequest(raw); err != nil {
		return nil, err
	}
	out, err := cliproxyJSONRequest("openai request to gemini", model, raw, stream, oaigemini.ConvertOpenAIRequestToGemini)
	if err != nil {
		return nil, err
	}
	return protocol.ApplyGeminiThinkingOff(protocol.OpenAI, model, raw, out, false)
}

func cliproxyGeminiResponseToOpenAIStream(ctx context.Context, model string, original, translated, raw []byte, param *any) ([][]byte, error) {
	return cliproxyTranslateStream(ctx, model, original, translated, raw, param, cliproxyStreamGemini, cliproxyStreamOpenAI, oaigemini.ConvertGeminiResponseToOpenAI)
}

func cliproxyGeminiResponseToOpenAINonStream(ctx context.Context, model string, original, translated, raw []byte) ([]byte, error) {
	return cliproxyJSONResponse("gemini response to openai", raw, oaigemini.ConvertGeminiResponseToOpenAINonStream(ctx, model, original, translated, raw, nil))
}

/**
 * @brief 将 Gemini 请求适配到 Chat Completions。
 * @param _ 此转换不依赖渠道策略。
 * @param model 上游模型。
 * @param raw Gemini 请求正文。
 * @param stream 是否请求流式响应。
 * @return Chat Completions 请求正文。
 * @return 请求格式错误或目标协议无法表达时的转换错误。
 */
func cliproxyGeminiRequestToOpenAI(_ context.Context, model string, raw []byte, stream bool) ([]byte, error) {
	return cliproxyJSONRequest("gemini request to openai", model, raw, stream, openaigemini.ConvertGeminiRequestToOpenAI)
}

func cliproxyOpenAIResponseToGeminiStream(ctx context.Context, model string, original, translated, raw []byte, param *any) ([][]byte, error) {
	return cliproxyTranslateOpenAIToGeminiStream(ctx, model, original, translated, raw, param)
}

func cliproxyOpenAIResponseToGeminiNonStream(ctx context.Context, model string, original, translated, raw []byte) ([]byte, error) {
	raw = cliproxyNormalizeOpenAIChatCacheUsage(raw)
	return cliproxyJSONResponse("openai response to gemini", raw, openaigemini.ConvertOpenAIResponseToGeminiNonStream(ctx, model, original, translated, raw, nil))
}

/**
 * @brief 将 Chat Completions 请求适配到 Claude Messages。
 * @param ctx 本次路由的 Claude 会话兼容策略。
 * @param model 上游模型。
 * @param raw Chat Completions 请求正文。
 * @param stream 是否请求流式响应。
 * @return Claude Messages 请求正文。
 * @return 请求格式错误或目标协议无法表达时的转换错误。
 */
func cliproxyOpenAIRequestToAnthropic(ctx context.Context, model string, raw []byte, stream bool) ([]byte, error) {
	if err := cliproxyValidateOpenAIRequest(raw); err != nil {
		return nil, err
	}
	return cliproxyJSONRequest("openai request to anthropic", model, raw, stream, func(model string, raw []byte, stream bool) ([]byte, error) {
		return oaiclaude.ConvertOpenAIRequestToClaudeWithContext(ctx, model, raw, stream)
	})
}

func cliproxyAnthropicResponseToOpenAIStream(ctx context.Context, model string, original, translated, raw []byte, param *any) ([][]byte, error) {
	return cliproxyTranslateStream(ctx, model, original, translated, raw, param, cliproxyStreamAnthropic, cliproxyStreamOpenAI, oaiclaude.ConvertClaudeResponseToOpenAI)
}

func cliproxyAnthropicResponseToOpenAINonStream(ctx context.Context, model string, original, translated, raw []byte) ([]byte, error) {
	normalized, err := translatorcommon.NormalizeAnthropicResponse(raw)
	if err != nil {
		return nil, fmt.Errorf("normalize anthropic response to openai: %w", err)
	}
	return cliproxyJSONResponse("anthropic response to openai", normalized, oaiclaude.ConvertClaudeResponseToOpenAINonStream(ctx, model, original, translated, normalized, nil))
}

/**
 * @brief 将 Claude Messages 请求适配到 Chat Completions。
 * @param _ 此转换不依赖渠道策略。
 * @param model 上游模型。
 * @param raw Claude Messages 请求正文。
 * @param stream 是否请求流式响应。
 * @return Chat Completions 请求正文。
 * @return 请求格式错误或目标协议无法表达时的转换错误。
 */
func cliproxyAnthropicRequestToOpenAI(_ context.Context, model string, raw []byte, stream bool) ([]byte, error) {
	if err := cliproxyValidateAnthropicRequest(raw, protocol.OpenAI); err != nil {
		return nil, err
	}
	raw, err := protocol.NormalizeAnthropicEffortForTranslation(raw)
	if err != nil {
		return nil, err
	}
	return cliproxyJSONRequest("anthropic request to openai", model, raw, stream, claude.ConvertClaudeRequestToOpenAI)
}

func cliproxyOpenAIResponseToAnthropicStream(ctx context.Context, model string, original, translated, raw []byte, param *any) ([][]byte, error) {
	return cliproxyTranslateOpenAIToAnthropicStream(ctx, model, original, translated, raw, param)
}

func cliproxyOpenAIResponseToAnthropicNonStream(ctx context.Context, model string, original, translated, raw []byte) ([]byte, error) {
	raw = cliproxyNormalizeOpenAIChatCacheUsage(raw)
	return cliproxyJSONResponse("openai response to anthropic", raw, claude.ConvertOpenAIResponseToClaudeNonStream(ctx, model, original, translated, raw, nil))
}

/**
 * @brief 将 Chat Completions 请求适配到 Responses。
 * @param _ 此转换不依赖渠道策略。
 * @param model 上游模型。
 * @param raw Chat Completions 请求正文。
 * @param stream 是否请求流式响应。
 * @return Responses 请求正文。
 * @return 请求格式错误或目标协议无法表达时的转换错误。
 */
func cliproxyOpenAIRequestToCodex(_ context.Context, model string, raw []byte, stream bool) ([]byte, error) {
	if err := cliproxyValidateOpenAIRequest(raw); err != nil {
		return nil, err
	}
	return cliproxyJSONRequest("openai request to codex", model, raw, stream, oaicodex.ConvertOpenAIRequestToCodex)
}

func cliproxyCodexResponseToOpenAIStream(ctx context.Context, model string, original, translated, raw []byte, param *any) ([][]byte, error) {
	return cliproxyTranslateStream(ctx, model, original, translated, raw, param, cliproxyStreamCodex, cliproxyStreamOpenAI, oaicodex.ConvertCodexResponseToOpenAI)
}

func cliproxyCodexResponseToOpenAINonStream(ctx context.Context, model string, original, translated, raw []byte) ([]byte, error) {
	normalized, err := cliproxyCodexTerminalResponse(raw)
	if err != nil {
		return nil, err
	}
	return cliproxyJSONResponse("codex response to openai", normalized, oaicodex.ConvertCodexResponseToOpenAINonStream(ctx, model, original, translated, normalized, nil))
}

/**
 * @brief 将 Claude Messages 请求适配到 Gemini。
 * @param _ 此转换不依赖渠道策略。
 * @param model 上游模型。
 * @param raw Claude Messages 请求正文。
 * @param stream 是否请求流式响应。
 * @return Gemini 请求正文。
 * @return 请求格式错误或目标协议无法表达时的转换错误。
 */
func cliproxyAnthropicRequestToGemini(_ context.Context, model string, raw []byte, stream bool) ([]byte, error) {
	if err := cliproxyValidateAnthropicRequest(raw, protocol.Gemini); err != nil {
		return nil, err
	}
	raw, err := protocol.NormalizeAnthropicEffortForTranslation(raw)
	if err != nil {
		return nil, err
	}
	out, err := cliproxyJSONRequest("anthropic request to gemini", model, raw, stream, claudegemini.ConvertClaudeRequestToGemini)
	if err != nil {
		return nil, err
	}
	return protocol.ApplyGeminiThinkingOff(protocol.Anthropic, model, raw, out, false)
}

func cliproxyGeminiResponseToAnthropicStream(ctx context.Context, model string, original, translated, raw []byte, param *any) ([][]byte, error) {
	data, err := cliproxySSEDataEvent(raw)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	if param == nil {
		var local any
		param = &local
	}
	payload := bytes.TrimSpace(bytes.TrimPrefix(data, []byte("data:")))
	if bytes.Equal(payload, []byte("[DONE]")) {
		data = payload
	}
	chunks, frameErr := cliproxyFrameStreamChunks(cliproxyStreamAnthropic, claudegemini.ConvertGeminiResponseToClaude(ctx, model, original, translated, data, param))
	return chunks, errors.Join(frameErr, protocol.ResponseToolInputError(*param))
}

func cliproxyGeminiResponseToAnthropicNonStream(ctx context.Context, model string, original, translated, raw []byte) ([]byte, error) {
	output, err := cliproxyJSONResponse("gemini response to anthropic", raw, claudegemini.ConvertGeminiResponseToClaudeNonStream(ctx, model, original, translated, raw, nil))
	if err != nil {
		return nil, err
	}
	// The converter reports an unrecoverable upstream turn (MALFORMED_FUNCTION_CALL)
	// as an Anthropic error object. A 2xx success body must not carry it.
	if gjson.GetBytes(output, "type").String() == "error" {
		return nil, fmt.Errorf("gemini response to anthropic: %s", gjson.GetBytes(output, "error.message").String())
	}
	return output, nil
}

/**
 * @brief 将 Gemini 请求适配到 Claude Messages。
 * @param _ 此转换不依赖渠道策略。
 * @param model 上游模型。
 * @param raw Gemini 请求正文。
 * @param stream 是否请求流式响应。
 * @return Claude Messages 请求正文。
 * @return 请求格式错误或目标协议无法表达时的转换错误。
 */
func cliproxyGeminiRequestToAnthropic(_ context.Context, model string, raw []byte, stream bool) ([]byte, error) {
	return cliproxyJSONRequest("gemini request to anthropic", model, raw, stream, gemini.ConvertGeminiRequestToClaude)
}

func cliproxyAnthropicResponseToGeminiStream(ctx context.Context, model string, original, translated, raw []byte, param *any) ([][]byte, error) {
	return cliproxyTranslateStream(ctx, model, original, translated, raw, param, cliproxyStreamAnthropic, cliproxyStreamGemini, gemini.ConvertClaudeResponseToGemini)
}

func cliproxyAnthropicResponseToGeminiNonStream(ctx context.Context, model string, original, translated, raw []byte) ([]byte, error) {
	normalized, err := translatorcommon.NormalizeAnthropicResponse(raw)
	if err != nil {
		return nil, fmt.Errorf("normalize anthropic response to gemini: %w", err)
	}
	return cliproxyJSONResponse("anthropic response to gemini", normalized, gemini.ConvertClaudeResponseToGeminiNonStream(ctx, model, original, translated, normalized, nil))
}

/**
 * @brief 将 Responses 请求适配到 Gemini。
 * @param _ 此转换不依赖渠道策略。
 * @param model 上游模型。
 * @param raw Responses 请求正文。
 * @param stream 是否请求流式响应。
 * @return Gemini 请求正文。
 * @return 请求格式错误或目标协议无法表达时的转换错误。
 */
func cliproxyCodexRequestToGemini(_ context.Context, model string, raw []byte, stream bool) ([]byte, error) {
	if err := cliproxyValidateCodexRequest(raw, true, false); err != nil {
		return nil, err
	}
	out, err := cliproxyJSONRequest("codex request to gemini", model, raw, stream, openairespgemini.ConvertOpenAIResponsesRequestToGemini)
	if err != nil {
		return nil, err
	}
	return protocol.ApplyGeminiThinkingOff(protocol.Codex, model, raw, out, false)
}

func cliproxyGeminiResponseToCodexStream(ctx context.Context, model string, original, translated, raw []byte, param *any) ([][]byte, error) {
	return cliproxyTranslateStream(ctx, model, original, translated, raw, param, cliproxyStreamGemini, cliproxyStreamCodex, openairespgemini.ConvertGeminiResponseToOpenAIResponses)
}

func cliproxyGeminiResponseToCodexNonStream(ctx context.Context, model string, original, translated, raw []byte) ([]byte, error) {
	var state any
	response := openairespgemini.ConvertGeminiResponseToOpenAIResponsesNonStream(ctx, model, original, translated, raw, &state)
	return cliproxyJSONResponseWithState("gemini response to codex", raw, response, state)
}

/**
 * @brief 将 Gemini 请求适配到 Responses。
 * @param _ 此转换不依赖渠道策略。
 * @param model 上游模型。
 * @param raw Gemini 请求正文。
 * @param stream 是否请求流式响应。
 * @return Responses 请求正文。
 * @return 请求格式错误或目标协议无法表达时的转换错误。
 */
func cliproxyGeminiRequestToCodex(_ context.Context, model string, raw []byte, stream bool) ([]byte, error) {
	return cliproxyJSONRequest("gemini request to codex", model, raw, stream, geminicodex.ConvertGeminiRequestToCodex)
}

func cliproxyCodexResponseToGeminiStream(ctx context.Context, model string, original, translated, raw []byte, param *any) ([][]byte, error) {
	return cliproxyTranslateStream(ctx, model, original, translated, raw, param, cliproxyStreamCodex, cliproxyStreamGemini, geminicodex.ConvertCodexResponseToGemini)
}

func cliproxyCodexResponseToGeminiNonStream(ctx context.Context, model string, original, translated, raw []byte) ([]byte, error) {
	normalized, err := cliproxyCodexTerminalResponse(raw)
	if err != nil {
		return nil, err
	}
	return cliproxyJSONResponse("codex response to gemini", normalized, geminicodex.ConvertCodexResponseToGeminiNonStream(ctx, model, original, translated, normalized, nil))
}

/**
 * @brief 将 Responses 请求适配到 Claude Messages。
 * @param ctx 本次路由的 Claude 会话兼容策略。
 * @param model 上游模型。
 * @param raw Responses 请求正文。
 * @param stream 是否请求流式响应。
 * @return Claude Messages 请求正文。
 * @return 请求格式错误或目标协议无法表达时的转换错误。
 */
func cliproxyCodexRequestToAnthropic(ctx context.Context, model string, raw []byte, stream bool) ([]byte, error) {
	if err := cliproxyValidateCodexRequest(raw, false, false); err != nil {
		return nil, err
	}
	return cliproxyJSONRequest("codex request to anthropic", model, raw, stream, func(model string, raw []byte, stream bool) ([]byte, error) {
		return oairespclaude.ConvertOpenAIResponsesRequestToClaudeWithContext(ctx, model, raw, stream)
	})
}

func cliproxyAnthropicResponseToCodexStream(ctx context.Context, model string, original, translated, raw []byte, param *any) ([][]byte, error) {
	return cliproxyTranslateStream(ctx, model, original, translated, raw, param, cliproxyStreamAnthropic, cliproxyStreamCodex, oairespclaude.ConvertClaudeResponseToOpenAIResponses)
}

func cliproxyAnthropicResponseToCodexNonStream(ctx context.Context, model string, original, translated, raw []byte) ([]byte, error) {
	normalized, err := translatorcommon.NormalizeAnthropicResponse(raw)
	if err != nil {
		return nil, fmt.Errorf("normalize anthropic response to codex: %w", err)
	}
	var state any
	response := oairespclaude.ConvertClaudeResponseToOpenAIResponsesNonStream(ctx, model, original, translated, normalized, &state)
	return cliproxyJSONResponseWithState("anthropic response to codex", normalized, response, state)
}

/**
 * @brief 将 Claude Messages 请求适配到 Responses。
 * @param _ 此转换不依赖渠道策略。
 * @param model 上游模型。
 * @param raw Claude Messages 请求正文。
 * @param stream 是否请求流式响应。
 * @return Responses 请求正文。
 * @return 请求格式错误或目标协议无法表达时的转换错误。
 */
func cliproxyAnthropicRequestToCodex(_ context.Context, model string, raw []byte, stream bool) ([]byte, error) {
	if err := cliproxyValidateAnthropicRequest(raw, protocol.Codex); err != nil {
		return nil, err
	}
	raw, err := protocol.NormalizeAnthropicEffortForTranslation(raw)
	if err != nil {
		return nil, err
	}
	return cliproxyJSONRequest("anthropic request to codex", model, raw, stream, claudecodex.ConvertClaudeRequestToCodex)
}

func cliproxyCodexResponseToAnthropicStream(ctx context.Context, model string, original, translated, raw []byte, param *any) ([][]byte, error) {
	return cliproxyTranslateStream(ctx, model, original, translated, raw, param, cliproxyStreamCodex, cliproxyStreamAnthropic, claudecodex.ConvertCodexResponseToClaude)
}

func cliproxyCodexResponseToAnthropicNonStream(ctx context.Context, model string, original, translated, raw []byte) ([]byte, error) {
	normalized, err := cliproxyCodexTerminalResponse(raw)
	if err != nil {
		return nil, err
	}
	return cliproxyJSONResponse("codex response to anthropic", normalized, claudecodex.ConvertCodexResponseToClaudeNonStream(ctx, model, original, translated, normalized, nil))
}

/**
 * @brief 将 Responses 请求适配到 Chat Completions。
 * @param ctx 指定接收方能否直接读取工具结果内的附件。
 * @param model 上游模型。
 * @param raw Responses 请求正文。
 * @param stream 是否请求流式响应。
 * @return Chat Completions 请求正文。
 * @return 请求格式错误或目标协议无法表达时的转换错误。
 */
func cliproxyCodexRequestToOpenAI(ctx context.Context, model string, raw []byte, stream bool) ([]byte, error) {
	if err := cliproxyValidateCodexRequest(raw, true, true); err != nil {
		return nil, err
	}
	return cliproxyJSONRequest("codex request to openai", model, raw, stream, func(model string, raw []byte, stream bool) ([]byte, error) {
		return openairesponses.ConvertOpenAIResponsesRequestToOpenAIChatCompletionsWithContext(ctx, model, raw, stream)
	})
}

func cliproxyOpenAIResponseToCodexStream(ctx context.Context, model string, original, translated, raw []byte, param *any) ([][]byte, error) {
	return cliproxyTranslateOpenAIToCodexStream(ctx, model, original, translated, raw, param)
}

/**
 * @brief 将 Chat Completions 响应及缓存创建用量转换到 Responses。
 * @param ctx 当前响应上下文。
 * @param model 目标模型 ID。
 * @param original 客户端请求正文。
 * @param translated 上游请求正文。
 * @param raw Chat Completions 的 JSON 响应。
 * @return Responses JSON。
 * @return 上游响应无效或转换失败时返回错误。
 */
func cliproxyOpenAIResponseToCodexNonStream(ctx context.Context, model string, original, translated, raw []byte) ([]byte, error) {
	raw = cliproxyNormalizeOpenAIChatCacheUsage(raw)
	var state any
	ctx = context.WithValue(ctx, translatorcommon.ChatApplyPatchKey{}, bareApplyPatchHandler{})
	translatedResponse, err := openairesponses.ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStreamWithError(ctx, model, original, translated, raw, &state)
	if err != nil {
		return nil, err
	}
	if cacheCreation := cliproxyChatCacheCreation(ojson.GetBytes(raw, "usage")); cacheCreation != "" {
		translatedResponse, _ = sjson.SetRawBytes(translatedResponse, "usage.cache_creation_input_tokens", []byte(cacheCreation))
	}
	return cliproxyJSONResponseWithState("openai response to codex", raw, translatedResponse, state)
}

/**
 * @brief 读取 Chat 缓存创建总量，优先使用已有顶层字段。
 * @param usage Chat Completions 的用量对象。
 * @return 数值的原始 JSON；缺少有效字段时为空。
 */
func cliproxyChatCacheCreation(usage ojson.Result) string {
	if value := usage.Get("cache_creation_input_tokens"); value.Type == ojson.Number {
		return value.Raw
	}
	if value := usage.Get("prompt_tokens_details.cached_creation_tokens"); value.Type == ojson.Number {
		return value.Raw
	}
	return ""
}

// Normalize DeepSeek's cache-read extension at the ccLoad boundary, before any
// Chat Completions converter consumes JSON or a normalized single-data SSE event.
// Match the usage parser: numeric standard counts, including zero, take priority;
// nonnumeric/missing counts fall back, and invalid numeric hit counts become zero.
func cliproxyNormalizeOpenAIChatCacheUsage(raw []byte) []byte {
	payload := bytes.TrimSpace(bytes.TrimPrefix(raw, []byte("data:")))
	usage := gjson.GetBytes(payload, "usage")
	if usage.Get("prompt_tokens").Type != gjson.Number || usage.Get("completion_tokens").Type != gjson.Number ||
		usage.Get("prompt_tokens_details.cached_tokens").Type == gjson.Number {
		return raw
	}
	hit := usage.Get("prompt_cache_hit_tokens")
	if hit.Type != gjson.Number || !json.Valid(payload) {
		return raw
	}
	tokens := 0
	if value := hit.Float(); value >= 0 && value < math.MaxInt {
		tokens = int(value)
	}
	normalized, _ := sjson.SetBytes(payload, "usage.prompt_tokens_details.cached_tokens", tokens)
	if bytes.HasPrefix(raw, []byte("data:")) {
		return append([]byte("data: "), normalized...)
	}
	return normalized
}

func cliproxyJSONResponseWithState(label string, input, output []byte, state any) ([]byte, error) {
	response, err := cliproxyJSONResponse(label, input, output)
	return response, errors.Join(err, protocol.ResponseToolInputError(state))
}

func cliproxyJSONRequest(label, model string, input []byte, stream bool, convert func(string, []byte, bool) ([]byte, error)) ([]byte, error) {
	if !json.Valid(input) {
		return nil, fmt.Errorf("invalid %s JSON", label)
	}
	output, err := convert(model, input, stream)
	if err != nil {
		return nil, err
	}
	if len(output) == 0 || !json.Valid(output) {
		return nil, fmt.Errorf("translate %s", label)
	}
	return output, nil
}

func cliproxyJSONResponse(label string, input []byte, output []byte) ([]byte, error) {
	if !json.Valid(input) {
		return nil, fmt.Errorf("invalid %s JSON", label)
	}
	if len(output) == 0 || !json.Valid(output) {
		return nil, fmt.Errorf("translate %s", label)
	}
	return output, nil
}

func cliproxyValidateOpenAIRequest(raw []byte) error {
	var request struct {
		Messages []struct {
			Content any `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		return fmt.Errorf("decode openai request: %w", err)
	}
	for _, message := range request.Messages {
		var blocks []any
		switch content := message.Content.(type) {
		case nil, string:
			continue
		case []any:
			blocks = content
		case map[string]any:
			blocks = []any{content}
		default:
			return fmt.Errorf("unsupported OpenAI message content %T", message.Content)
		}
		for _, rawBlock := range blocks {
			block, ok := rawBlock.(map[string]any)
			if !ok {
				return fmt.Errorf("unsupported OpenAI content block %T", rawBlock)
			}
			blockType, _ := block["type"].(string)
			switch blockType {
			case "text", "image_url", "input_audio", "video_url", "file", "refusal":
			default:
				return fmt.Errorf("unsupported OpenAI content block type %q", blockType)
			}
		}
	}
	return nil
}

/**
 * @brief 按目标协议验证 Anthropic 内容块及中途工具声明的可表示性
 * @param raw 客户端请求 JSON
 * @param target 跨协议转换目标
 * @return JSON 无效或内容无法由目标协议表示时返回错误，否则为 nil
 */
func cliproxyValidateAnthropicRequest(raw []byte, target protocol.Protocol) error {
	var request struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		return fmt.Errorf("decode anthropic request: %w", err)
	}
	declaredTools := make(map[string]bool, len(request.Tools))
	for _, tool := range request.Tools {
		declaredTools[tool.Name] = true
	}
	for _, message := range request.Messages {
		blocks, ok := message.Content.([]any)
		if !ok {
			if _, stringContent := message.Content.(string); stringContent || message.Content == nil {
				continue
			}
			return fmt.Errorf("unsupported Anthropic message content %T", message.Content)
		}
		for _, rawBlock := range blocks {
			block, ok := rawBlock.(map[string]any)
			if !ok {
				return fmt.Errorf("unsupported Anthropic content block %T", rawBlock)
			}
			blockType, _ := block["type"].(string)
			switch blockType {
			case "tool_addition":
				if target == protocol.Gemini || message.Role != "system" {
					return fmt.Errorf("unsupported Anthropic tool_addition in %q message for this target", message.Role)
				}
				tool, _ := block["tool"].(map[string]any)
				definition, _ := tool["definition"].(map[string]any)
				if tool["type"] == "tool_reference" && definition != nil {
					return errors.New("unsupported Anthropic tool_addition reference with an inline definition")
				}
				if definition != nil {
					name, _ := definition["name"].(string)
					toolType, _ := definition["type"].(string)
					if strings.TrimSpace(name) == "" || strings.HasPrefix(toolType, "web_search") {
						return fmt.Errorf("unsupported Anthropic tool_addition definition %q", name)
					}
					declaredTools[name] = true
				} else if tool["type"] == "tool_reference" {
					name, _ := tool["name"].(string)
					if name == "" {
						name, _ = tool["tool_name"].(string)
					}
					if name == "" || !declaredTools[name] {
						return fmt.Errorf("unknown Anthropic tool_addition reference %q", name)
					}
				} else {
					return errors.New("unsupported Anthropic tool_addition specification")
				}
			case "tool_reference", "tool_search_tool_result":
				if target != protocol.Codex || message.Role == "system" {
					return fmt.Errorf("unsupported Anthropic %s in %q message for target %s", blockType, message.Role, target)
				}
			case "text", "image", "document", "tool_use", "tool_result", "thinking", "redacted_thinking", "server_tool_use", "web_search_tool_result":
			default:
				return fmt.Errorf("unsupported Anthropic content block type %q", blockType)
			}
		}
	}
	return nil
}

// cliproxyValidateCodexRequest rejects Codex input items the target bridge
// cannot represent. allowToolSearch admits client tool_search history (the
// OpenAI and Gemini converters round-trip it; the Claude converter's switch
// stays off in ccLoad). allowCompaction admits the encrypted compaction item,
// which only the OpenAI bridge drops safely.
func cliproxyValidateCodexRequest(raw []byte, allowToolSearch, allowCompaction bool) error {
	var request struct {
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		return fmt.Errorf("decode Codex request: %w", err)
	}
	if len(request.Input) == 0 {
		return nil
	}
	// The Responses API accepts input as either a plain string or an array of
	// items; a string needs no per-item validation.
	var inputStr string
	if err := json.Unmarshal(request.Input, &inputStr); err == nil {
		return nil
	}
	var input []map[string]any
	if err := json.Unmarshal(request.Input, &input); err != nil {
		return fmt.Errorf("decode Codex request: %w", err)
	}
	for _, item := range input {
		itemType, _ := item["type"].(string)
		if itemType == "" {
			if _, hasRole := item["role"]; hasRole {
				itemType = "message"
			}
		}
		switch itemType {
		case "message":
			content, ok := item["content"].([]any)
			if !ok {
				if _, stringContent := item["content"].(string); stringContent || item["content"] == nil {
					continue
				}
				return fmt.Errorf("unsupported Codex message content %T", item["content"])
			}
			for _, rawBlock := range content {
				block, ok := rawBlock.(map[string]any)
				if !ok {
					return fmt.Errorf("unsupported Codex content block %T", rawBlock)
				}
				blockType, _ := block["type"].(string)
				switch blockType {
				case "input_text", "output_text", "input_image", "input_file", "refusal":
				default:
					return fmt.Errorf("unsupported Codex content block type %q", blockType)
				}
			}
		case "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output", "reasoning", "web_search_call", "computer_call", "computer_call_output", "image_generation_call", "local_shell_call", "local_shell_call_output", "shell_call", "shell_call_output", "apply_patch_call", "apply_patch_call_output", "additional_tools":
		case "compaction":
			// Chat Completions has no equivalent for Codex's encrypted context
			// control item. The OpenAI bridge drops it in the converter while
			// preserving representable messages; other bridges still reject it.
			if !allowCompaction {
				return fmt.Errorf("unsupported Codex input item type %q", itemType)
			}
		case "tool_search_call", "tool_search_output":
			if !allowToolSearch {
				return fmt.Errorf("unsupported Codex input item type %q for this provider", itemType)
			}
		default:
			return fmt.Errorf("unsupported Codex input item type %q", itemType)
		}
	}
	return nil
}

/**
 * @brief 为非流式 Responses 正文保留转换器需要的终态类型。
 * @param raw 上游 Responses 正文或带终态类型的事件。
 * @return 带终态类型的响应 JSON。
 * @return 输入不是 JSON 对象时返回错误。
 */
func cliproxyCodexTerminalResponse(raw []byte) ([]byte, error) {
	response := cliproxyutil.ParseGJSONBytesNoCopy(raw)
	if !json.Valid(raw) || !response.IsObject() {
		return nil, fmt.Errorf("decode codex response: invalid JSON object")
	}
	if response.Get("type").String() == "response.done" {
		return cliproxyNormalizeCodexDone(raw, response.Get("response")), nil
	}
	if response.Get("response").Exists() {
		return raw, nil
	}
	eventType := "response.completed"
	if response.Get("status").String() == "incomplete" {
		eventType = "response.incomplete"
	}
	wrapped := make([]byte, 0, len(raw)+48)
	wrapped = append(wrapped, `{"type":"`...)
	wrapped = append(wrapped, eventType...)
	wrapped = append(wrapped, `","response":`...)
	wrapped = append(wrapped, raw...)
	wrapped = append(wrapped, '}')
	return wrapped, nil
}

/**
 * @brief 将兼容上游的 response.done 终态映射为转换器已识别的事件。
 * @param payload 已验证的终态 JSON。
 * @param response 终态事件内嵌的 Responses 对象。
 * @return 转换器使用的事件 JSON，保留输出、用量及失败详情。
 */
func cliproxyNormalizeCodexDone(payload []byte, response ojson.Result) []byte {
	if !response.IsObject() {
		return payload
	}
	eventType := "response.completed"
	switch strings.ToLower(strings.TrimSpace(response.Get("status").String())) {
	case "incomplete":
		eventType = "response.incomplete"
	case "cancelled":
		eventType = "response.incomplete"
		payload, _ = sjson.SetBytes(payload, "response.status", "incomplete")
		if response.Get("incomplete_details.reason").String() == "" {
			payload, _ = sjson.SetBytes(payload, "response.incomplete_details.reason", "cancelled")
		}
	case "failed":
		eventType = "error"
		if failure := response.Get("error"); failure.IsObject() {
			payload, _ = sjson.SetRawBytes(payload, "error", []byte(failure.Raw))
		}
	}
	payload, _ = sjson.SetBytes(payload, "type", eventType)
	return payload
}

func cliproxySSEDataEvent(rawEvent []byte) ([]byte, error) {
	var dataLines [][]byte
	var eventType string
	for line := range bytes.SplitSeq(rawEvent, []byte{'\n'}) {
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if after, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			eventType = strings.TrimSpace(string(after))
			continue
		}
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		dataLines = append(dataLines, bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:"))))
	}
	if len(dataLines) == 0 {
		return nil, nil
	}
	payload := bytes.Join(dataLines, []byte{'\n'})
	if !bytes.Equal(payload, []byte("[DONE]")) && !json.Valid(payload) {
		return nil, fmt.Errorf("invalid codex SSE data: %s", payload)
	}
	payload = cliproxyNormalizeSSEPayload(eventType, payload)
	out := make([]byte, 0, len(payload)+6)
	out = append(out, "data: "...)
	out = append(out, payload...)
	return out, nil
}

/**
 * @brief 从 SSE 事件名补全 JSON 事件类型，并按 Claude 增量内容推断缺失的 delta.type。
 * @param eventType SSE 的 event 字段。
 * @param payload 当前事件的 data 字段。
 * @return 可交给转换器的事件 JSON；无事件名、无效 JSON 或无字段可补时返回原数据。
 */
func cliproxyNormalizeSSEPayload(eventType string, payload []byte) []byte {
	if eventType == "" || !json.Valid(payload) {
		return payload
	}
	root := cliproxyutil.ParseGJSONBytesNoCopy(payload)
	payloadType := root.Get("type").Str
	if payloadType == "" {
		payload, _ = sjson.SetBytes(payload, "type", eventType)
		payloadType = eventType
	}
	if payloadType != "content_block_delta" || root.Get("delta.type").Exists() {
		return payload
	}
	var deltaType string
	switch {
	case root.Get("delta.text").Exists():
		deltaType = "text_delta"
	case root.Get("delta.thinking").Exists():
		deltaType = "thinking_delta"
	case root.Get("delta.signature").Exists():
		deltaType = "signature_delta"
	case root.Get("delta.partial_json").Exists():
		deltaType = "input_json_delta"
	}
	if deltaType != "" {
		payload, _ = sjson.SetBytes(payload, "delta.type", deltaType)
	}
	return payload
}

/**
 * @brief 为将 Responses SSE 转换成不同线协议的路径归一化 .done。
 * @param data 已提取的 SSE data 行，也可以是流结束时的空切片。
 * @return 带 data 前缀的事件，保持其他输入原样。
 */
func cliproxyNormalizeCodexSSEData(data []byte) []byte {
	payload := bytes.TrimPrefix(data, []byte("data: "))
	if gjson.GetBytes(payload, "type").String() != "response.done" {
		return data
	}
	return append([]byte("data: "), cliproxyNormalizeCodexDone(payload, ojson.GetBytes(payload, "response"))...)
}

type cliproxyStreamFunc func(context.Context, string, []byte, []byte, []byte, *any) [][]byte

type cliproxyStreamProtocol uint8

const (
	cliproxyStreamOpenAI cliproxyStreamProtocol = iota
	cliproxyStreamGemini
	cliproxyStreamAnthropic
	cliproxyStreamCodex
)

type cliproxyOpenAIToGeminiStreamState struct {
	chat      any
	responses any
	response  bool
}

type cliproxyOpenAIToAnthropicStreamState struct {
	chat      any
	responses any
	response  bool
}

/**
 * @brief OpenAI 到 Responses 转换中需要跨 SSE 事件保留的状态。
 */
type cliproxyOpenAIToCodexStreamState struct {
	chat          any
	response      bool
	cacheCreation string ///< 最近一次收到的 Chat 缓存创建总量；空字符串表示未报告。
}

func (s *cliproxyOpenAIToCodexStreamState) ToolInputError() error {
	if s.response {
		return nil
	}
	return protocol.ResponseToolInputError(s.chat)
}

func (s *cliproxyOpenAIToCodexStreamState) FinalizeToolInput() [][]byte {
	if s.response {
		return nil
	}
	chunks, _ := protocol.FinalizeResponseToolInput(s.chat)
	return chunks
}

/**
 * @brief 将 Chat SSE 转为 Responses SSE，保留终态缓存创建用量。
 * @param ctx 当前响应上下文。
 * @param model 目标模型 ID。
 * @param original 客户端请求正文。
 * @param translated 上游请求正文。
 * @param raw 当前上游 SSE 事件；空切片请求流结束处理。
 * @param param 当前转换流的状态。
 * @return 已封装的 Responses SSE 事件。
 * @return 上游 SSE 格式、协议转换或工具输入错误。
 */
func cliproxyTranslateOpenAIToCodexStream(ctx context.Context, model string, original, translated, raw []byte, param *any) ([][]byte, error) {
	data, err := cliproxySSEDataEvent(raw)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 && len(raw) != 0 {
		return nil, nil
	}
	data = cliproxyNormalizeOpenAIChatCacheUsage(data)
	if param == nil {
		var local any
		param = &local
	}
	if *param == nil {
		*param = &cliproxyOpenAIToCodexStreamState{}
	}
	state, ok := (*param).(*cliproxyOpenAIToCodexStreamState)
	if !ok {
		return nil, fmt.Errorf("invalid OpenAI to Codex stream state %T", *param)
	}

	payload := bytes.TrimSpace(bytes.TrimPrefix(data, []byte("data:")))
	if !bytes.Equal(payload, []byte("[DONE]")) {
		root := cliproxyutil.ParseGJSONBytesNoCopy(payload)
		if strings.HasPrefix(root.Get("type").String(), "response.") {
			state.response = true
			return cliproxyFrameStreamChunks(cliproxyStreamCodex, [][]byte{payload})
		}
		if !state.response && root.Get("choices.0.delta.content").String() == "\u200b" {
			return nil, nil
		}
		if cacheCreation := cliproxyChatCacheCreation(root.Get("usage")); cacheCreation != "" {
			state.cacheCreation = strings.Clone(cacheCreation)
		}
	}
	if state.response {
		return nil, nil
	}
	ctx = context.WithValue(ctx, translatorcommon.ChatApplyPatchKey{}, bareApplyPatchHandler{})
	chunks, err := openairesponses.ConvertOpenAIChatCompletionsResponseToOpenAIResponsesWithError(ctx, model, original, translated, data, &state.chat)
	if state.cacheCreation != "" {
		// The snapshot emits terminal events as one event line and one JSON data line.
		for index, chunk := range chunks {
			prefix, payload, _ := bytes.Cut(chunk, []byte("\ndata: "))
			switch string(prefix) {
			case "event: response.completed", "event: response.incomplete":
				chunks[index], _ = sjson.SetRawBytes(bytes.TrimSpace(payload), "response.usage.cache_creation_input_tokens", []byte(state.cacheCreation))
			}
		}
	}
	framed, frameErr := cliproxyFrameStreamChunks(cliproxyStreamCodex, chunks)
	return framed, errors.Join(err, frameErr, state.ToolInputError())
}

func cliproxyTranslateOpenAIToAnthropicStream(ctx context.Context, model string, original, translated, raw []byte, param *any) ([][]byte, error) {
	data, err := cliproxySSEDataEvent(raw)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	data = cliproxyNormalizeOpenAIChatCacheUsage(data)
	if param == nil {
		var local any
		param = &local
	}
	if *param == nil {
		*param = &cliproxyOpenAIToAnthropicStreamState{}
	}
	state, ok := (*param).(*cliproxyOpenAIToAnthropicStreamState)
	if !ok {
		return nil, fmt.Errorf("invalid OpenAI to Anthropic stream state %T", *param)
	}

	payload := bytes.TrimSpace(bytes.TrimPrefix(data, []byte("data:")))
	if !bytes.Equal(payload, []byte("[DONE]")) {
		root := cliproxyutil.ParseGJSONBytesNoCopy(payload)
		if strings.HasPrefix(root.Get("type").String(), "response.") {
			state.response = true
		} else if !state.response && root.Get("choices.0.delta.content").String() == "\u200b" {
			return nil, nil
		}
	}

	var chunks [][]byte
	if state.response {
		data = cliproxyNormalizeCodexSSEData(data)
		chunks = claudecodex.ConvertCodexResponseToClaude(ctx, model, original, translated, data, &state.responses)
	} else {
		chunks = claude.ConvertOpenAIResponseToClaude(ctx, model, original, translated, data, &state.chat)
	}
	return cliproxyFrameStreamChunks(cliproxyStreamAnthropic, chunks)
}

func cliproxyTranslateOpenAIToGeminiStream(ctx context.Context, model string, original, translated, raw []byte, param *any) ([][]byte, error) {
	data, err := cliproxySSEDataEvent(raw)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	data = cliproxyNormalizeOpenAIChatCacheUsage(data)
	if param == nil {
		var local any
		param = &local
	}
	if *param == nil {
		*param = &cliproxyOpenAIToGeminiStreamState{}
	}
	state, ok := (*param).(*cliproxyOpenAIToGeminiStreamState)
	if !ok {
		return nil, fmt.Errorf("invalid OpenAI to Gemini stream state %T", *param)
	}

	payload := bytes.TrimSpace(bytes.TrimPrefix(data, []byte("data:")))
	if !bytes.Equal(payload, []byte("[DONE]")) {
		var event struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(payload, &event); err != nil {
			return nil, fmt.Errorf("decode OpenAI stream event: %w", err)
		}
		if strings.HasPrefix(event.Type, "response.") {
			state.response = true
		}
	}

	var chunks [][]byte
	if state.response {
		data = cliproxyNormalizeCodexSSEData(data)
		chunks = geminicodex.ConvertCodexResponseToGemini(ctx, model, original, translated, data, &state.responses)
	} else {
		chunks = openaigemini.ConvertOpenAIResponseToGemini(ctx, model, original, translated, data, &state.chat)
	}
	return cliproxyFrameStreamChunks(cliproxyStreamGemini, chunks)
}

/**
 * @brief 解析上游 SSE、执行跨协议转换并封装客户端事件。
 * @param ctx 当前响应的上下文。
 * @param model 目标模型名称。
 * @param original 客户端请求正文。
 * @param translated 发给上游的请求正文。
 * @param raw 上游 SSE 事件，空切片表示流结束。
 * @param param 当前流的转换状态。
 * @param source 上游 SSE 线协议。
 * @param target 客户端 SSE 线协议。
 * @param translate 对应该协议对的转换器。
 * @return 可写给客户端的完整 SSE 事件。
 * @return 上游事件解析、工具输入或客户端事件封装错误。
 */
func cliproxyTranslateStream(ctx context.Context, model string, original, translated, raw []byte, param *any, source, target cliproxyStreamProtocol, translate cliproxyStreamFunc) ([][]byte, error) {
	data, err := cliproxySSEDataEvent(raw)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 && len(raw) != 0 {
		return nil, nil
	}
	if source == cliproxyStreamCodex {
		data = cliproxyNormalizeCodexSSEData(data)
	}
	if param == nil {
		var local any
		param = &local
	}
	chunks, frameErr := cliproxyFrameStreamChunks(target, translate(ctx, model, original, translated, data, param))
	return chunks, errors.Join(frameErr, protocol.ResponseToolInputError(*param))
}

func cliproxyFrameStreamChunks(target cliproxyStreamProtocol, chunks [][]byte) ([][]byte, error) {
	framed := make([][]byte, 0, len(chunks))
	for _, chunk := range chunks {
		chunk = bytes.TrimSpace(chunk)
		if len(chunk) == 0 {
			continue
		}
		if bytes.HasPrefix(chunk, []byte("data:")) || bytes.HasPrefix(chunk, []byte("event:")) {
			framed = append(framed, cliproxySplitSSEEvents(chunk)...)
			continue
		}
		if bytes.Equal(chunk, []byte("[DONE]")) {
			framed = append(framed, []byte("data: [DONE]\n\n"))
			continue
		}
		switch target {
		case cliproxyStreamOpenAI, cliproxyStreamGemini:
			if !json.Valid(chunk) {
				return nil, fmt.Errorf("translator emitted invalid stream JSON: %s", chunk)
			}
			out := make([]byte, 0, len(chunk)+8)
			out = append(out, "data: "...)
			out = append(out, chunk...)
			out = append(out, '\n', '\n')
			framed = append(framed, out)
		case cliproxyStreamAnthropic, cliproxyStreamCodex:
			var event struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(chunk, &event); err != nil {
				return nil, fmt.Errorf("decode translated stream event: %w", err)
			}
			if event.Type == "" {
				return nil, fmt.Errorf("translated stream event has no type: %s", chunk)
			}
			out := make([]byte, 0, len(chunk)+len(event.Type)+16)
			out = append(out, "event: "...)
			out = append(out, event.Type...)
			out = append(out, '\n')
			out = append(out, "data: "...)
			out = append(out, chunk...)
			out = append(out, '\n', '\n')
			framed = append(framed, out)
		}
	}
	if len(framed) == 0 {
		return nil, nil
	}
	return framed, nil
}

func cliproxySplitSSEEvents(chunk []byte) [][]byte {
	normalized := bytes.ReplaceAll(chunk, []byte("\r\n"), []byte("\n"))
	blocks := bytes.Split(normalized, []byte("\n\n"))
	out := make([][]byte, 0, len(blocks))
	for _, block := range blocks {
		block = bytes.TrimSpace(block)
		if len(block) == 0 {
			continue
		}
		framed := append([]byte(nil), block...)
		framed = append(framed, '\n', '\n')
		out = append(out, framed)
	}
	return out
}
