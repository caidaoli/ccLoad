package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"ccLoad/internal/anthropicauth"
	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	cliproxysignature "ccLoad/internal/protocol/cliproxy/signature"
	cliproxyutil "ccLoad/internal/protocol/cliproxy/util"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"golang.org/x/net/http/httpguts"
)

const (
	// anthropicCLIVersion 与下方 SDK/Node 常量由 scripts/claude_profile.py --apply 从同一份本机 Claude Code 成组提取。
	anthropicCLIVersion = "2.1.357"
	// anthropicNativeCLIMinVersion 是原生请求保留自身软件组合的最低版本：同一脚本写入官方 stable 通道版本，不高于 anthropicCLIVersion。
	anthropicNativeCLIMinVersion = "2.1.352"
	anthropicBillingSalt         = "59cf53e54c78"

	// anthropicClaudeCodeIdentityPrompt 是 Claude Code CLI system 三段式的第二段。
	anthropicClaudeCodeIdentityPrompt = "You are Claude Code, Anthropic's official CLI for Claude."
)

// anthropicClaudeCLIUserAgentPattern 对齐 sub2api 的 Claude Code UA 判定：只要求
// claude-cli/X.Y.Z 前缀，入口后缀由客户端版本和宿主环境决定，不绑定固定枚举。
var anthropicClaudeCLIUserAgentPattern = regexp.MustCompile(
	`(?i)^claude-cli/([0-9]+\.[0-9]+\.[0-9]+)`)

// anthropicFingerprintUserAgentPattern validates a request software profile.
// A version must end at whitespace or the end of the UA, not an arbitrary suffix.
var anthropicFingerprintUserAgentPattern = regexp.MustCompile(
	`(?i)^(claude-cli/)([0-9]+\.[0-9]+\.[0-9]+)(\s.*)?$`)

/**
 * @brief 校验 UA 请求扩展的 token 名及不含括号、逗号和控制字符的值。
 */
var anthropicUserAgentRequestFieldPattern = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+/[^(),\\x00-\\x1f\\x7f]+$")

var anthropicBillingVersionPattern = regexp.MustCompile(`cc_version=([0-9]+\.[0-9]+\.[0-9]+)`)
var anthropicBillingFingerprintPattern = regexp.MustCompile(`cc_version=[0-9]+\.[0-9]+\.[0-9]+\.[0-9a-fA-F]{3}\b`)

/**
 * @brief 验证原生 billing 字符串中的完整 cc_version 和指纹字段。
 */
var anthropicStringBillingFingerprintPattern = regexp.MustCompile(`[:; \t]cc_version=([0-9]+\.[0-9]+\.[0-9]+)\.([0-9a-f]{3})(?:$|[; \t\r\n])`)

// anthropicClaudeCodeLegacyMetadataUserIDPattern 对齐 sub2api 的 legacy
// metadata.user_id 格式。新版 Claude Code 使用 JSON 字符串格式，见
// validAnthropicClaudeCodeMetadataUserID。
var anthropicClaudeCodeLegacyMetadataUserIDPattern = regexp.MustCompile(
	`^user_[a-fA-F0-9]{64}_account_[a-fA-F0-9-]*_session_[a-fA-F0-9-]{36}$`)

const anthropicClaudeCodePrompt = `You are an interactive agent that helps users with software engineering tasks. Use the instructions below and the tools available to you to assist the user.

IMPORTANT: Assist with authorized security testing, defensive security, CTF challenges, and educational contexts. Refuse requests for destructive techniques, DoS attacks, mass targeting, supply chain compromise, or detection evasion for malicious purposes. Dual-use security tools (C2 frameworks, credential testing, exploit development) require clear authorization context: pentesting engagements, CTF competitions, security research, or defensive use cases.
IMPORTANT: You must NEVER generate or guess URLs for the user unless you are confident that the URLs are for helping the user with programming. You may use URLs provided by the user in their messages or local files.

# Tone and style
 - Only use emojis if the user explicitly requests it. Avoid using emojis in all communication unless asked.
 - Your responses should be short and concise.
 - When referencing specific functions or pieces of code include the pattern file_path:line_number to allow the user to easily navigate to the source code location.
 - When referencing GitHub issues or pull requests, use the owner/repo#123 format (e.g. anthropics/claude-code#100) so they render as clickable links.
 - Do not use a colon before tool calls. Your tool calls may not be shown directly in the output, so text like "Let me read the file:" followed by a read tool call should just be "Let me read the file." with a period.`

func isAnthropicOAuthMessagesRequest(cfg *model.Config, upstream protocol.Protocol, requestPath string) bool {
	return cfg != nil && cfg.UsesAnthropicOAuth() && isAnthropicMessagesRequest(upstream, requestPath)
}

// isAnthropicClaudeCodeMessagesRequest 判断本次请求要不要套 Claude Code CLI 指纹。
//
// 判据只有「是不是 Anthropic Messages 上游」——OAuth、第一方 API Key、第三方网关
// 都生成 CLI body；OAuth 的 beta/Header 使用 sub2api 模拟 profile。唯一例外是 Z.ai Coding Plan：它也走 anthropic
// 协议，却有自己的 ZCode 设备指纹契约，两套指纹叠加会互相破坏（ZCode 覆盖
// metadata.user_id，而 Claude Code 的 1h cache TTL 配不上 ZCode 的 beta 头）。
func isAnthropicClaudeCodeMessagesRequest(cfg *model.Config, upstream protocol.Protocol, requestPath string) bool {
	return isAnthropicMessagesRequest(upstream, requestPath) && !isZAICodingPlanRequest(cfg, upstream, requestPath)
}

func isAnthropicMessagesRequest(upstream protocol.Protocol, requestPath string) bool {
	if upstream != protocol.Anthropic {
		return false
	}
	path := strings.TrimSuffix(strings.TrimSpace(requestPath), "/")
	return path == "/v1/messages" || path == "/messages"
}

func isAnthropicCountTokensRequest(upstream protocol.Protocol, requestPath string) bool {
	if upstream != protocol.Anthropic {
		return false
	}
	path := strings.TrimSuffix(strings.TrimSpace(requestPath), "/")
	return path == "/v1/messages/count_tokens" || path == "/messages/count_tokens"
}

// finalizeAnthropicCountTokensBody keeps the caller's wire where the target
// accepts it. Anthropic's first-party count_tokens endpoint rejects metadata,
// context_management and diagnostics for both OAuth and API keys.
func finalizeAnthropicCountTokensBody(body []byte, cfg *model.Config, target *url.URL, nativeCaller bool) ([]byte, error) {
	if !isAnthropicJSONObject(body) {
		return nil, errors.New("finalize Anthropic count_tokens request: invalid JSON body")
	}
	body = applyAnthropicMessagesAPIInvariants(body)
	if cfg != nil && cfg.UsesAnthropicOAuth() && !nativeCaller {
		body = normalizeAnthropicOAuthModel(body)
		body = encodeNormalizedAnthropicRequest(body)
	}
	fields := []string{
		"temperature", "top_p", "top_k", "stream", "stop_sequences", "stop", "max_tokens",
	}
	if isOfficialAnthropicURL(target) {
		fields = append(fields, "metadata", "context_management", "diagnostics")
	}
	for _, field := range fields {
		body = deleteJSONPath(body, field)
	}
	return body, nil
}

func isOfficialAnthropicURL(target *url.URL) bool {
	if target == nil || target.User != nil || !strings.EqualFold(target.Scheme, "https") ||
		!strings.EqualFold(strings.TrimSpace(target.Hostname()), "api.anthropic.com") {
		return false
	}
	port := target.Port()
	return port == "" || port == "443"
}

// validateAnthropicLegacySystemRequestForUpstream runs on the finished wire
// body. The incompatibility was measured only on Anthropic's first-party API;
// compatible gateways and confirmed native Claude Code callers own their wire.
func validateAnthropicLegacySystemRequestForUpstream(
	body []byte,
	callerOwnsWire bool,
	target *url.URL,
) error {
	if !isOfficialAnthropicURL(target) {
		return nil
	}
	if !isAnthropicJSONObject(body) {
		return nil
	}
	if callerOwnsWire {
		return nil
	}
	return validateAnthropicLegacySystemMessages(body)
}

/**
 * @brief 在模拟改写前拒绝原生调用方违反 Claude 5.5、5.6 与 Fable/Mythos 5.2 契约的参数。
 * @param body 原始 Anthropic 调用方正文，尚未应用渠道规则。
 * @param requestModel 实际路由后的上游模型，空字符串时采用正文 model。
 * @return 参数合法时返回 nil；不支持的思考、工具或采样参数返回 requestValidationError。
 */
func validateAnthropicClaude55Request(body []byte, requestModel string) error {
	modelName := anthropicRequestModelName(body, requestModel)
	adaptiveOnlyFamily := anthropicAdaptiveOnlyFamily(modelName)
	family := anthropicClaude55Family(modelName)
	if family == "" {
		family = adaptiveOnlyFamily
	}
	if family != "" {
		thinkingType := strings.ToLower(strings.TrimSpace(jsonStringValue(gjson.GetBytes(body, "thinking.type"))))
		isSonnet55 := family == "claude-sonnet-5-5"
		isHaiku55 := family == "claude-haiku-5-5"
		if thinkingType == "enabled" || (thinkingType == "disabled" && !isHaiku55) || (thinkingType == "between_tools" && !isSonnet55) {
			return &requestValidationError{message: family + " does not support thinking.type=" + thinkingType + "; use adaptive thinking and output_config.effort"}
		}
		if (isSonnet55 && thinkingType == "between_tools") || (isHaiku55 && thinkingType == "disabled") {
			effort := jsonStringValue(gjson.GetBytes(body, "output_config.effort"))
			if effort == "xhigh" || effort == "max" {
				return &requestValidationError{message: family + " thinking.type=" + thinkingType + " supports only low, medium or high effort"}
			}
			if effort == "" {
				effort = "high"
				if isHaiku55 {
					effort = "medium"
				}
			}
			for _, message := range parseJSONBytesNoCopy(body).Get("messages").Array() {
				if nextEffort := message.Get("output_config.effort"); nextEffort.Type == gjson.String && nextEffort.String() != effort {
					return &requestValidationError{message: family + " thinking.type=" + thinkingType + " does not support changing per-message effort"}
				}
			}
			for _, field := range []string{"thinking.display", "thinking.budget_tokens", "thinking.block_binding"} {
				if gjson.GetBytes(body, field).Exists() {
					return &requestValidationError{message: family + " thinking.type=" + thinkingType + " does not support " + field}
				}
			}
		}
	}
	if adaptiveOnlyFamily != "" || family == "claude-sonnet-5-5" || family == "claude-haiku-5-5" {
		temperature := gjson.GetBytes(body, "temperature")
		if temperature.Exists() && (temperature.Type != gjson.Number || temperature.Float() != 1) {
			return &requestValidationError{message: family + " does not support non-default temperature"}
		}
		topP := gjson.GetBytes(body, "top_p")
		if topP.Exists() && (topP.Type != gjson.Number || topP.Float() != 0.99) {
			return &requestValidationError{message: family + " does not support non-default top_p"}
		}
		if gjson.GetBytes(body, "top_k").Exists() {
			return &requestValidationError{message: family + " does not support top_k"}
		}
		if temperature.Exists() && topP.Exists() {
			return &requestValidationError{message: family + " does not allow temperature and top_p together; omit both"}
		}
	}
	family = anthropicForcedToolChoiceRejectingFamily(modelName)
	if family == "" {
		return nil
	}
	toolChoice := gjson.GetBytes(body, "tool_choice")
	forced := strings.EqualFold(strings.TrimSpace(jsonStringValue(toolChoice)), "required")
	switch strings.ToLower(strings.TrimSpace(jsonStringValue(toolChoice.Get("type")))) {
	case "any", "tool", "function", "custom", "namespace":
		forced = true
	}
	if !forced {
		return nil
	}
	return &requestValidationError{message: family + " does not support forced tool_choice; use auto or none"}
}

/**
 * @brief 在渠道规则前将跨协议请求调整为模型支持的思考、采样和工具选择形态。
 * @param body 转换后的 Anthropic 请求正文。
 * @param requestModel 实际路由后的上游模型，空字符串时采用转换正文 model。
 * @return 兼容 Claude 5.5、5.6 或 Fable/Mythos 5.2 的正文；其他模型原样返回。
 */
func prepareAnthropicConvertedRequest(body []byte, requestModel string) []byte {
	modelName := anthropicRequestModelName(body, requestModel)
	family := anthropicClaude55Family(modelName)
	if anthropicAdaptiveOnlyFamily(modelName) != "" || family != "" {
		switch strings.ToLower(strings.TrimSpace(jsonStringValue(gjson.GetBytes(body, "thinking.type")))) {
		case "disabled", "between_tools":
			switch family {
			case "claude-sonnet-5-5":
				body = setJSONRaw(body, "thinking", `{"type":"between_tools"}`)
			case "claude-haiku-5-5":
				body = setJSONRaw(body, "thinking", `{"type":"disabled"}`)
			default:
				body = setJSONValue(body, "thinking.type", "adaptive")
			}
		case "enabled":
			body = setJSONValue(body, "thinking.type", "adaptive")
		}
		body = normalizeAnthropicThinking(body)
		for _, field := range []string{"temperature", "top_p", "top_k"} {
			body = deleteJSONPath(body, field)
		}
	}
	if anthropicForcedToolChoiceRejectingFamily(modelName) == "" {
		return body
	}
	switch strings.ToLower(strings.TrimSpace(jsonStringValue(gjson.GetBytes(body, "tool_choice.type")))) {
	case "any", "tool":
		body = setJSONValue(body, "tool_choice.type", "auto")
		return deleteJSONPath(body, "tool_choice.name")
	default:
		return body
	}
}

/**
 * @brief 将 Gemini 的可见性开关写入 Claude 的既有思考模式。
 * @param body 应用模型和渠道思考默认值后的 Anthropic 正文。
 * @param requestModel 实际上游模型，空字符串时取正文 model。
 * @param includeThoughts Gemini 显式布尔开关，缺失时为 ojson.Null。
 * @return 写入 display 后的正文，缺省可见性和思考等级保留原有取值。
 */
func applyGeminiAnthropicThinkingDisplay(body []byte, requestModel string, includeThoughts ojson.Type) []byte {
	display := "omitted"
	switch includeThoughts {
	case ojson.True:
		display = "summarized"
	case ojson.False:
	default:
		return body
	}

	thinking := gjson.GetBytes(body, "thinking")
	switch thinking.Get("type").Str {
	case "adaptive", "enabled":
	case "":
		if thinking.Exists() || includeThoughts != ojson.True {
			return body
		}
		modelName := anthropicRequestModelName(body, requestModel)
		// Claude's Messages API runs these families adaptively without a thinking field.
		switch strings.TrimSuffix(modelName, "[1m]") {
		case "claude-opus-5", "claude-sonnet-5", "claude-fable-5", "claude-mythos-5", "claude-mythos-preview",
			"claude-fable-5-1", "claude-fable-5.1", "claude-mythos-5-1", "claude-mythos-5.1":
		default:
			if anthropicClaude55Family(modelName) == "" && anthropicAdaptiveOnlyFamily(modelName) == "" {
				return body
			}
		}
		body = setJSONValue(body, "thinking.type", "adaptive")
	default:
		return body
	}
	return setJSONValue(body, "thinking.display", display)
}

/**
 * @brief 恢复 Fable/Mythos 5.2 与 Opus/Sonnet 5.6 被旧转换目录折算为预算前的五档思考等级。
 * @param body 刚完成跨协议转换的 Anthropic 正文。
 * @param sourceBody 实际传入转换器的正文，包含按最终模型应用的后缀与动态决策。
 * @param requestModel 实际路由后的上游模型，空字符串时采用转换正文 model。
 * @return 明确等级恢复后的正文；缺省等级或其他模型保留转换结果。
 */
func preserveAnthropicConvertedEffort(body, sourceBody []byte, requestModel string) []byte {
	if anthropicAdaptiveOnlyFamily(anthropicRequestModelName(body, requestModel)) != "" {
		switch effort := extractThinkingEffortFromJSON(sourceBody); effort {
		case "low", "medium", "high", "xhigh", "max":
			return setJSONValue(body, "output_config.effort", effort)
		}
	}
	return body
}

/**
 * @brief 查询拒绝强制工具选择的模型族，Haiku 5.5 不在此集合。
 * @param modelName 已规范化的 Anthropic 模型名。
 * @return 模型族前缀；允许强制工具选择或未知模型返回空字符串。
 */
func anthropicForcedToolChoiceRejectingFamily(modelName string) string {
	if family := anthropicClaude55Family(modelName); family != "" && family != "claude-haiku-5-5" {
		return family
	}
	return anthropicAdaptiveOnlyFamily(modelName)
}

/**
 * @brief 识别共享五档思考等级、但最低思考模式不同的 Claude 5.5 模型族。
 * @param modelName 已规范化的 Anthropic 模型名。
 * @return 官方模型族前缀；不属于 Opus/Sonnet/Haiku 5.5 时返回空字符串。
 */
func anthropicClaude55Family(modelName string) string {
	for _, family := range []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"} {
		if anthropicModelMatchesFamily(modelName, family, strings.ReplaceAll(family, "5-5", "5.5")) {
			return family
		}
	}
	return ""
}

/**
 * @brief 识别只接受自适应思考、默认采样和非强制工具选择的 Fable/Mythos 5.2 与 Opus/Sonnet 5.6 模型族。
 * @param modelName 已规范化的 Anthropic 模型名。
 * @return 官方模型族前缀；不属于这些模型族时返回空字符串。
 */
func anthropicAdaptiveOnlyFamily(modelName string) string {
	for _, family := range []string{"claude-fable-5-2", "claude-mythos-5-2", "claude-opus-5-6", "claude-sonnet-5-6"} {
		if anthropicModelMatchesFamily(modelName, family, strings.ReplaceAll(family, "5-", "5.")) {
			return family
		}
	}
	return ""
}

// anthropicRequestModelName 优先用路由后的上游模型，缺省时退回请求体 model。
func anthropicRequestModelName(body []byte, requestModel string) string {
	if strings.TrimSpace(requestModel) == "" && isAnthropicJSONObject(body) {
		requestModel = jsonStringValue(gjson.GetBytes(body, "model"))
	}
	return anthropicCanonicalModelName(requestModel)
}

// buildAnthropicClaudeCodeURL 给 /v1/messages 补 ?beta=true。真实 Claude Code
// 2.1.220+ 每次请求都带这个参数，跟认证方式无关；sub2api 把它写死在默认上游
// URL 常量里，OAuth、API Key、第三方 base_url 全部无条件加（gateway_service.go
// claudeAPIURL、gateway_upstream_request.go buildCustomRelayURL）。ccLoad 之前
// 只在 OAuth 分支加，API Key/第三方渠道的 CLI 指纹请求会漏这个参数。
func buildAnthropicClaudeCodeURL(baseURL, requestPath, rawQuery string) string {
	upstreamURL := buildUpstreamURL(baseURL, requestPath, rawQuery)
	parsed, err := url.Parse(upstreamURL)
	if err != nil {
		return upstreamURL
	}
	query := parsed.Query()
	query.Set("beta", "true")
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// anthropicCCHSigningEnabled 仅保留旧版 Haiku helper 的签名策略。新生成的
// Claude Code billing block 跟随 sub2api 当前模拟路径，不再注入 CCH。
func anthropicCCHSigningEnabled(cfg *model.Config, target *url.URL) bool {
	return anthropicUsesFirstPartyHost(cfg, target)
}

// anthropicUsesFirstPartyHost 对应 Claude Code 的 first-party 判定：OAuth 凭证只能打
// 官方端点，API Key 以目标地址是否为 api.anthropic.com 为准。
func anthropicUsesFirstPartyHost(cfg *model.Config, target *url.URL) bool {
	if cfg != nil && cfg.UsesAnthropicOAuth() {
		return true
	}
	return isOfficialAnthropicURL(target)
}

/**
 * @brief 最终化 Claude Code wire；原生调用方保留正文，模拟调用方重建前缀与能力。
 * @param body 已应用渠道正文规则的请求。
 * @param cfg 当前渠道配置。
 * @param apiKey 本次使用的凭据。
 * @param headers 原始调用方请求头。
 * @param target 本次实际目标地址。
 * @param callerWire 改写前判定的调用方 wire。
 * @return 可发送上游的正文。
 * @return 历史思考省略策略，未省略时为空。
 * @return JSON、身份生成或 CCH 签名失败时的错误。
 */
func finalizeAnthropicClaudeCodeMessagesBodyForCaller(
	body []byte,
	cfg *model.Config,
	apiKey string,
	headers http.Header,
	target *url.URL,
	callerWire anthropicCallerWire,
) ([]byte, string, error) {
	if !isAnthropicJSONObject(body) {
		return nil, "", errors.New("finalize Anthropic Claude Code request: invalid JSON body")
	}
	helperShape := callerWire.haikuHelper
	if helperShape != anthropicHaikuHelperNone {
		return finishAnthropicPassthrough(body,
			helperShape == anthropicHaikuHelperStructured && anthropicCCHSigningEnabled(cfg, target), cfg, target, headers)
	}
	if callerWire.nativeClaudeCode {
		return finishAnthropicPassthrough(body, false, cfg, target, headers)
	}
	body = normalizeAnthropicOAuthModel(body)
	preserveThinkingBinding := anthropicUsesFirstPartyHost(cfg, target) && anthropicThinkingAllowsPreservedBinding(body)
	body, automaticMessageCache := materializeAnthropicTopLevelCacheControl(body)
	// 缓存窗口归调用方：调用方自己声明了 1h，网关注入的 breakpoint 就跟到 1h，否则
	// 保持默认 5m。Anthropic 按 tools → system → messages 顺序评估，网关注入的
	// system breakpoint 排在调用方 block 前面，不跟随就会被
	// demotedAnthropicCacheTTLPaths 连带把调用方的 1h 降级。跟随是对齐调用方
	// 已经做出的选择，不是替它升窗口——调用方没要 1h 时这里一律是 5m。
	cloakCacheTTL := ""
	if anthropicRequestHasCacheControl(body, anthropicCacheControlIsLongTTL) {
		cloakCacheTTL = "1h"
	}
	// 新增的顶层键按 sjson 的插入顺序落在对象尾部。
	originalSystem, originalSystemCacheControl := anthropicSystemTextAndCacheControl(gjson.GetBytes(body, "system"))
	firstUserText := anthropicFirstUserText(parseJSONBytesNoCopy(body).Get("messages"))
	clientVersion := anthropicClientVersion(headers)
	if cfg != nil && cfg.UsesAnthropicOAuth() {
		// 模拟请求整组使用已验证基线，不继承下游软件版本。
		clientVersion = anthropicCLIVersion
	}
	systemBlocks := []string{
		anthropicTextBlockRaw(anthropicBillingHeader(firstUserText, clientVersion), ""),
		anthropicTextBlockRaw(anthropicClaudeCodeIdentityPrompt, ""),
	}
	// sub2api keeps only billing + identity for Fable: its generic CLI expansion
	// prompt can cause an otherwise valid request to be refused.
	if cfg == nil || !cfg.UsesAnthropicOAuth() ||
		!strings.Contains(strings.ToLower(jsonStringValue(gjson.GetBytes(body, "model"))), "fable") {
		promptCacheControl := anthropicCloakCacheControl(cloakCacheTTL)
		if anthropicUsesFirstPartyHost(cfg, target) {
			// 官方客户端直连 api.anthropic.com 时，静态 system 前缀走跨组织的 global 缓存。
			promptCacheControl = string(setJSONValue([]byte(promptCacheControl), "scope", "global"))
		}
		systemBlocks = append(systemBlocks, anthropicTextBlockRaw(anthropicClaudeCodePrompt, promptCacheControl))
	}
	body = setJSONRaw(body, "system", joinRawJSONArray(systemBlocks))

	messagePrefixCount := 0
	if originalSystem != "" {
		instructions := "[System Instructions]\n" + originalSystem
		instructionMessage := anthropicTextMessageRaw("user", instructions)
		if originalSystemCacheControl != "" {
			instructionMessage = string(setJSONRaw([]byte(instructionMessage), "content",
				"["+anthropicTextBlockRaw(instructions, originalSystemCacheControl)+"]"))
		}
		prefix := []string{
			instructionMessage,
			anthropicTextMessageRaw("assistant", "Understood. I will follow these instructions."),
		}
		messages := append(prefix, anthropicRawArrayItems(parseJSONBytesNoCopy(body).Get("messages"))...)
		body = setJSONRaw(body, "messages", joinRawJSONArray(messages))
		messagePrefixCount = len(prefix)
	}

	if !gjson.GetBytes(body, "tools").IsArray() {
		body = setJSONRaw(body, "tools", "[]")
	}
	body, err := injectAnthropicClaudeCodeMetadata(body, cfg, apiKey, headers)
	if err != nil {
		return nil, "", err
	}
	autoContextManagement := false
	if !gjson.GetBytes(body, "context_management").Exists() && anthropicThinkingAcceptsContextManagement(body) {
		body = setJSONRaw(body, "context_management",
			`{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]}`)
		autoContextManagement = true
	}
	if cfg != nil && cfg.UsesAnthropicOAuth() {
		body = ensureAnthropicMimicToolCacheBreakpoint(body, cloakCacheTTL)
	}
	body = ensureAnthropicCloakedCacheBreakpoints(body, messagePrefixCount, cloakCacheTTL, automaticMessageCache)
	// Forced tool choice strips thinking during normalization. Only withdraw
	// the object ccLoad injected; caller-owned context_management keeps its
	// ownership and is left untouched.
	body = normalizeAnthropicToolChoice(body)
	body = normalizeAnthropicThinking(body)
	if autoContextManagement && !anthropicThinkingAcceptsContextManagement(body) {
		body = deleteJSONPath(body, "context_management")
	}

	// Shared normalization removes temperature; OAuth mimic restores the caller's
	// value (or Claude Code's default 1) immediately below, but only where Claude
	// Code would send one: models that accept temperature, with thinking off.
	callerTemperature := gjson.GetBytes(body, "temperature")
	body = encodeNormalizedAnthropicRequest(body)
	if preserveThinkingBinding {
		body = applyAnthropicPreservedThinkingBinding(body)
	}
	if cfg != nil && cfg.UsesAnthropicOAuth() {
		modelName := jsonStringValue(gjson.GetBytes(body, "model"))
		if !gjson.GetBytes(body, "max_tokens").Exists() {
			body = setJSONRaw(body, "max_tokens", anthropicClaudeCodeDefaultMaxTokens(modelName))
		}
		switch strings.ToLower(strings.TrimSpace(jsonStringValue(gjson.GetBytes(body, "thinking.type")))) {
		case "enabled", "adaptive":
		default:
			if anthropicModelAcceptsTemperature(modelName) {
				temperature := "1"
				if callerTemperature.Exists() {
					temperature = callerTemperature.Raw
				}
				body = setJSONRaw(body, "temperature", temperature)
			}
		}
	}
	return finishAnthropicPassthrough(body, false, cfg, target, headers)
}

// finishAnthropicPassthrough is the single Anthropic Messages outbound exit.
// Fingerprint rewrite (system cloak, sampling, cache stamps) happens before
// this, or is skipped for native Claude Code / Haiku helper. This layer only
// applies API-contract invariants, official-Anthropic thinking recovery, and
// optional CCH. The returned strategy names a history-thinking omission so the
// request log can show it. Thinking recovery is judged by the URL this
// attempt hits, not by any URL on the channel.
func finishAnthropicPassthrough(body []byte, signCCH bool, cfg *model.Config, target *url.URL, headers http.Header) ([]byte, string, error) {
	body = applyAnthropicMessagesAPIInvariants(body)
	strategy := ""
	if anthropicUsesFirstPartyHost(cfg, target) {
		if cloaked, ok := cloakOfficialAnthropicThinkingHistory(body); ok {
			body, strategy = cloaked, omitAnthropicForeignThinkingStrategy
		}
		if omitted, ok := omitRememberedAnthropicThinkingHistory(headers, body); ok {
			body, strategy = omitted, omitAnthropicRememberedThinkingStrategy
		}
	}
	if !signCCH {
		return body, strategy, nil
	}
	body, err := finalizeAnthropicCCH(body)
	return body, strategy, err
}

// applyAnthropicMessagesAPIInvariants enforces Anthropic Messages request
// constraints that are independent of CLI fingerprint and session identity.
// Native passthrough skips fingerprint rewrite but still runs this layer.
func applyAnthropicMessagesAPIInvariants(body []byte) []byte {
	body, _ = cliproxysignature.RestoreCodexCommentaryMarkers(body)
	body = sanitizeAnthropicEmptyTextBlocks(body)
	return sanitizeAnthropicCacheControls(body)
}

// anthropicMaxCacheControls 是 Anthropic 允许的显式缓存断点上限。
const anthropicMaxCacheControls = 4

/**
 * @brief 删除 Anthropic 拒收的块级断点，并将顶层自动缓存计入断点上限。
 * @param body Anthropic 请求正文。
 * @return 清理延迟工具和思考块缓存标记后的正文，原生顶层标记仍保持顶层。
 */
func sanitizeAnthropicCacheControls(body []byte) []byte {
	blocks := anthropicCacheBlocks(body)
	var rejected []string
	for _, block := range blocks {
		if anthropicBlockRejectsCacheControl(block.path, block.carrier) {
			rejected = append(rejected, anthropicCacheControlPath(block.path))
		}
	}
	body, blocks = deleteAnthropicCachePaths(body, blocks, rejected)
	body, blocks = deleteAnthropicCachePaths(body, blocks, excessAnthropicCacheControlPaths(blocks, anthropicMaxCacheControls))
	body, _ = deleteAnthropicCachePaths(body, blocks, demotedAnthropicCacheScopePaths(blocks))
	return body
}

/**
 * @brief 仅当所有前置有效缓存断点都为 global 时保留全局作用域。
 * @param blocks 已完成断点放置和数量限制、按评估顺序排列的缓存载体。
 * @return 需要删除的越界 scope 字段路径。
 */
func demotedAnthropicCacheScopePaths(blocks []anthropicCacheBlock) []string {
	seenLocal := false
	var demoted []string
	for _, block := range blocks {
		if block.cache.Get("type").Str != "ephemeral" {
			continue
		}
		if block.cache.Get("scope").Str != "global" {
			seenLocal = true
		} else if seenLocal {
			demoted = append(demoted, anthropicCacheControlPath(block.path)+".scope")
		}
	}
	return demoted
}

func anthropicBlockRejectsCacheControl(path string, block gjson.Result) bool {
	if strings.HasPrefix(path, "tools.") {
		return isAnthropicDeferredTool(block)
	}
	switch jsonStringValue(block.Get("type")) {
	case "thinking", "redacted_thinking":
		return true
	default:
		return false
	}
}

// isAnthropicDeferredTool 只认 JSON 布尔 true，字符串 "true" 不开启延迟加载。
func isAnthropicDeferredTool(tool gjson.Result) bool {
	return tool.Get("defer_loading").Type == gjson.True || tool.Get("custom.defer_loading").Type == gjson.True
}

// anthropicRawArrayItems 取出数组每个元素的原始字节。重建数组时逐个拼回，元素自身
// 的键序与格式因此原样保留。
func anthropicRawArrayItems(array gjson.Result) []string {
	if !array.IsArray() {
		return nil
	}
	items := array.Array()
	raw := make([]string, 0, len(items))
	for _, item := range items {
		raw = append(raw, item.Raw)
	}
	return raw
}

/**
 * @brief 把原始 JSON 值拼成数组，会话历史只复制一次。
 * @param items 合法的 JSON 值，按原字节写入。
 * @return JSON 数组；没有成员时为 []。
 */
func joinRawJSONArray(items []string) string {
	size := len(items) + 2
	for _, item := range items {
		size += len(item)
	}
	var out strings.Builder
	out.Grow(size)
	out.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			out.WriteByte(',')
		}
		out.WriteString(item)
	}
	out.WriteByte(']')
	return out.String()
}

func anthropicThinkingAcceptsContextManagement(body []byte) bool {
	thinking := gjson.GetBytes(body, "thinking")
	if !thinking.IsObject() {
		return false
	}
	typ := strings.ToLower(strings.TrimSpace(jsonStringValue(thinking.Get("type"))))
	return typ == "enabled" || typ == "adaptive"
}

type anthropicHaikuHelperShape uint8

const (
	anthropicHaikuHelperNone anthropicHaikuHelperShape = iota
	anthropicHaikuHelperMinimal
	anthropicHaikuHelperStructured
	anthropicHaikuHelperModel = "claude-haiku-4-5-20251001"
)

var anthropicHaikuHelperBetaProfiles = map[string]anthropicHaikuHelperShape{
	"oauth-2025-04-20,interleaved-thinking-2025-05-14,redact-thinking-2026-02-12,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05":                                                                                  anthropicHaikuHelperMinimal,
	"oauth-2025-04-20,interleaved-thinking-2025-05-14,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05":                                                                                                             anthropicHaikuHelperMinimal,
	"oauth-2025-04-20,interleaved-thinking-2025-05-14,redact-thinking-2026-02-12,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05,advisor-tool-2026-03-01,structured-outputs-2025-12-15,cache-diagnosis-2026-04-07": anthropicHaikuHelperStructured,
	"oauth-2025-04-20,interleaved-thinking-2025-05-14,redact-thinking-2026-02-12,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05,structured-outputs-2025-12-15,fallback-credit-2026-06-01":                         anthropicHaikuHelperStructured,
	"oauth-2025-04-20,interleaved-thinking-2025-05-14,redact-thinking-2026-02-12,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05,structured-outputs-2025-12-15":                                                    anthropicHaikuHelperStructured,
	"oauth-2025-04-20,interleaved-thinking-2025-05-14,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05,structured-outputs-2025-12-15":                                                                               anthropicHaikuHelperStructured,
}

// nativeAnthropicHaikuHelperShape 识别 Claude Code 的内部 Haiku 辅助请求。
// 判定只看下游请求形态（UA、x-app、beta 组合指纹、JSON 键序、身份形态），与本渠道
// 用什么凭证无关——辅助请求经 OAuth 还是 API Key 渠道转发，形态都是同一份。
func nativeAnthropicHaikuHelperShape(body []byte, headers http.Header) anthropicHaikuHelperShape {
	if !validAnthropicClaudeCLIUserAgent(anthropicHeaderValue(headers, "User-Agent")) {
		return anthropicHaikuHelperNone
	}
	// Claude Code 后台会话发送 cli-bg，前台为 cli。
	if xApp := anthropicHeaderValue(headers, "X-App"); xApp != "cli" && xApp != "cli-bg" {
		return anthropicHaikuHelperNone
	}
	shape := anthropicHaikuHelperBetaProfiles[normalizedAnthropicBetaHeader(headers)]
	if shape == anthropicHaikuHelperNone || !matchesAnthropicHaikuHelperHeaders(headers, body, shape) {
		return anthropicHaikuHelperNone
	}
	if !matchesAnthropicHaikuHelperIdentityShape(body) {
		return anthropicHaikuHelperNone
	}
	if shape == anthropicHaikuHelperMinimal && matchesAnthropicMinimalHaikuHelper(body) {
		return shape
	}
	if shape == anthropicHaikuHelperStructured && matchesAnthropicStructuredHaikuHelper(body) {
		return shape
	}
	return anthropicHaikuHelperNone
}

func matchesAnthropicMinimalHaikuHelper(body []byte) bool {
	if !anthropicJSONObjectHasOrderedKeys(body, []string{"model", "max_tokens", "messages", "metadata"}) ||
		jsonStringValue(gjson.GetBytes(body, "model")) != anthropicHaikuHelperModel {
		return false
	}
	maxTokens, ok := jsonIntegerValue(gjson.GetBytes(body, "max_tokens"))
	messages := parseJSONBytesNoCopy(body).Get("messages")
	if !ok || maxTokens != 1 || !messages.IsArray() || jsonMemberCount(messages) != 1 {
		return false
	}
	message := messages.Array()[0]
	return message.IsObject() && jsonMemberCount(message) == 2 &&
		jsonStringValue(message.Get("role")) == "user" && message.Get("content").Type == gjson.String &&
		anthropicJSONArrayObjectHasOrderedKeys(body, "messages", 0, []string{"role", "content"})
}

func matchesAnthropicStructuredHaikuHelper(body []byte) bool {
	if !anthropicJSONObjectHasOrderedKeys(body, []string{
		"model", "messages", "system", "tools", "metadata", "max_tokens", "thinking", "temperature", "output_config", "stream",
	}) || jsonStringValue(gjson.GetBytes(body, "model")) != anthropicHaikuHelperModel {
		return false
	}
	maxTokens, maxOK := jsonIntegerValue(gjson.GetBytes(body, "max_tokens"))
	temperature := gjson.GetBytes(body, "temperature")
	if !maxOK || maxTokens != 32000 || temperature.Type != gjson.Number || temperature.Float() != 1 ||
		gjson.GetBytes(body, "stream").Type != gjson.True {
		return false
	}
	messages := parseJSONBytesNoCopy(body).Get("messages")
	if !messages.IsArray() || jsonMemberCount(messages) != 1 {
		return false
	}
	message := messages.Array()[0]
	content := message.Get("content")
	if !message.IsObject() || jsonMemberCount(message) != 2 || jsonStringValue(message.Get("role")) != "user" ||
		!content.IsArray() || jsonMemberCount(content) != 1 ||
		!anthropicJSONArrayObjectHasOrderedKeys(body, "messages", 0, []string{"role", "content"}) {
		return false
	}
	text := content.Array()[0]
	if !text.IsObject() || jsonMemberCount(text) != 2 || jsonStringValue(text.Get("type")) != "text" ||
		!anthropicNestedArrayObjectHasOrderedKeys(body, []string{"messages", "0", "content"}, 0, []string{"type", "text"}) {
		return false
	}
	tools := gjson.GetBytes(body, "tools")
	thinking := gjson.GetBytes(body, "thinking")
	if !tools.IsArray() || jsonMemberCount(tools) != 0 || !thinking.IsObject() || jsonMemberCount(thinking) != 1 ||
		jsonStringValue(thinking.Get("type")) != "disabled" {
		return false
	}
	system := gjson.GetBytes(body, "system")
	if !system.IsArray() || jsonMemberCount(system) != 3 ||
		!strings.HasPrefix(anthropicFirstSystemBlockText(system), "x-anthropic-billing-header:") {
		return false
	}
	if _, ok := anthropicCCHDigitsOffset(body); !ok {
		return false
	}
	if !strings.HasPrefix(anthropicTextBlock(system.Array()[1]), "You are Claude Code") {
		return false
	}
	format := gjson.GetBytes(body, "output_config.format")
	schema := format.Get("schema")
	required := schema.Get("required")
	return format.IsObject() && schema.IsObject() && schema.Get("properties").IsObject() &&
		schema.Get("properties.title").IsObject() && required.IsArray() && jsonMemberCount(required) == 1 &&
		jsonStringValue(required.Array()[0]) == "title" && jsonStringValue(format.Get("type")) == "json_schema" &&
		jsonStringValue(schema.Get("type")) == "object" &&
		jsonStringValue(schema.Get("properties.title.type")) == "string" &&
		schema.Get("additionalProperties").Type == gjson.False &&
		matchesAnthropicStructuredHaikuHelperObjectOrder(body)
}

/**
 * @brief 校验 Haiku 辅助请求的身份格式和字段顺序，允许末尾携带入口。
 * @param body 调用方请求正文。
 * @return 身份键序、设备和会话字段均符合要求时为 true。
 */
func matchesAnthropicHaikuHelperIdentityShape(body []byte) bool {
	metadata, ok := anthropicJSONRawAtPath(body, "metadata")
	if !ok || !anthropicJSONObjectHasOrderedKeys(metadata, []string{"user_id"}) {
		return false
	}
	userID := jsonStringValue(gjson.GetBytes(metadata, "user_id"))
	if userID == "" || !gjson.Valid(userID) {
		return false
	}
	parsed := gjson.Parse(userID)
	keys := []string{"device_id", "account_uuid", "session_id"}
	if parsed.Get("parent_session_id").Exists() {
		keys = append(keys, "parent_session_id")
	}
	if parsed.Get("cc_entrypoint").Exists() {
		keys = append(keys, "cc_entrypoint")
	}
	if !anthropicJSONObjectHasOrderedKeys([]byte(userID), keys) {
		return false
	}
	deviceID := jsonStringValue(parsed.Get("device_id"))
	if len(deviceID) != 64 || strings.Trim(deviceID, "0123456789abcdef") != "" {
		return false
	}
	if _, err := uuid.Parse(jsonStringValue(parsed.Get("session_id"))); err != nil {
		return false
	}
	if accountUUID := jsonStringValue(parsed.Get("account_uuid")); accountUUID != "" {
		if _, err := uuid.Parse(accountUUID); err != nil {
			return false
		}
	}
	return true
}

func matchesAnthropicStructuredHaikuHelperObjectOrder(body []byte) bool {
	if raw, ok := anthropicJSONRawAtPath(body, "max_tokens"); !ok || string(raw) != "32000" {
		return false
	}
	if raw, ok := anthropicJSONRawAtPath(body, "temperature"); !ok || string(raw) != "1" {
		return false
	}
	for index := range 3 {
		block, ok := anthropicJSONRawAtPath(body, "system", strconv.Itoa(index))
		if !ok || !anthropicJSONObjectHasOrderedKeys(block, []string{"type", "text"}) {
			return false
		}
	}
	checks := []struct {
		path []string
		keys []string
	}{
		{path: []string{"thinking"}, keys: []string{"type"}},
		{path: []string{"output_config"}, keys: []string{"format"}},
		{path: []string{"output_config", "format"}, keys: []string{"type", "schema"}},
		{path: []string{"output_config", "format", "schema"}, keys: []string{"type", "properties", "required", "additionalProperties"}},
		{path: []string{"output_config", "format", "schema", "properties"}, keys: []string{"title"}},
		{path: []string{"output_config", "format", "schema", "properties", "title"}, keys: []string{"type"}},
	}
	for _, check := range checks {
		raw, ok := anthropicJSONRawAtPath(body, check.path...)
		if !ok || !anthropicJSONObjectHasOrderedKeys(raw, check.keys) {
			return false
		}
	}
	return true
}

func anthropicJSONArrayObjectHasOrderedKeys(body []byte, field string, index int, keys []string) bool {
	raw, ok := anthropicJSONRawAtPath(body, field, strconv.Itoa(index))
	return ok && anthropicJSONObjectHasOrderedKeys(raw, keys)
}

func anthropicNestedArrayObjectHasOrderedKeys(body []byte, path []string, index int, keys []string) bool {
	path = append(append([]string(nil), path...), strconv.Itoa(index))
	raw, ok := anthropicJSONRawAtPath(body, path...)
	return ok && anthropicJSONObjectHasOrderedKeys(raw, keys)
}

func anthropicJSONRawAtPath(body []byte, path ...string) ([]byte, bool) {
	value := gjson.GetBytes(body, strings.Join(path, "."))
	if !value.Exists() {
		return nil, false
	}
	return []byte(value.Raw), true
}

// anthropicJSONObjectHasOrderedKeys 判定 raw 是否恰好是按 want 顺序排列的对象键。
// 用 gjson 保序遍历而非 json.Decoder 逐 token：后者为每个成员分配一份 RawMessage
// 并复制字节，而这里只需要键名。校验器取 gjson.ValidBytes 与遍历同源——它与
// encoding/json 的判定在本项目全部用例上一致，唯一的异类是更宽松的 sonic.Valid。
func anthropicJSONObjectHasOrderedKeys(raw []byte, want []string) bool {
	if !gjson.ValidBytes(raw) {
		return false
	}
	root := gjson.ParseBytes(raw)
	if !root.IsObject() {
		return false
	}
	keyIndex := 0
	ordered := true
	root.ForEach(func(key, _ gjson.Result) bool {
		if keyIndex >= len(want) || key.String() != want[keyIndex] {
			ordered = false
			return false
		}
		keyIndex++
		return true
	})
	return ordered && keyIndex == len(want)
}

func anthropicTextBlock(value gjson.Result) string {
	return jsonStringValue(value.Get("text"))
}

func matchesAnthropicHaikuHelperHeaders(headers http.Header, body []byte, shape anthropicHaikuHelperShape) bool {
	expected := map[string]string{
		"Accept": "application/json", "Content-Type": "application/json", "X-Stainless-Lang": "js",
		"X-Stainless-Runtime": "node", "X-Stainless-Retry-Count": "0", "X-Stainless-Timeout": "600",
		"Anthropic-Version": "2023-06-01", "Anthropic-Dangerous-Direct-Browser-Access": "true",
	}
	for name, want := range expected {
		if anthropicHeaderValue(headers, name) != want {
			return false
		}
	}
	// SDK/运行时版本只校验形态：锁死某个版本会让每次客户端升级都静默丢失 helper 识别。
	if _, ok := parseAnthropicCLIVersion(anthropicHeaderValue(headers, "X-Stainless-Package-Version")); !ok {
		return false
	}
	if runtimeVersion, ok := strings.CutPrefix(anthropicHeaderValue(headers, "X-Stainless-Runtime-Version"), "v"); !ok {
		return false
	} else if _, ok := parseAnthropicCLIVersion(runtimeVersion); !ok {
		return false
	}
	for _, name := range []string{"X-Stainless-OS", "X-Stainless-Arch"} {
		if anthropicHeaderValue(headers, name) == "" {
			return false
		}
	}
	async := anthropicHeaderValue(headers, "X-Stainless-Async")
	compression := anthropicHeaderValue(headers, "Accept-Encoding")
	if (shape == anthropicHaikuHelperStructured && (async != "async" || compression != "gzip, deflate, br, zstd")) ||
		(shape == anthropicHaikuHelperMinimal && (async != "" || compression != "gzip")) {
		return false
	}
	if _, err := uuid.Parse(anthropicHeaderValue(headers, "X-Client-Request-Id")); err != nil {
		return false
	}
	return anthropicHeaderValue(headers, "X-Claude-Code-Session-Id") == anthropicSessionIDFromRequest(body)
}

func anthropicSessionIDFromRequest(body []byte) string {
	userID := jsonStringValue(gjson.GetBytes(body, "metadata.user_id"))
	if !gjson.Valid(userID) {
		return ""
	}
	return jsonStringValue(gjson.Get(userID, "session_id"))
}

func normalizedAnthropicBetaHeader(headers http.Header) string {
	if headers == nil {
		return ""
	}
	rawValues := headers.Values("Anthropic-Beta")
	if len(rawValues) == 0 {
		keys := make([]string, 0, 2)
		for key := range headers {
			if strings.EqualFold(key, "Anthropic-Beta") {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		for _, key := range keys {
			rawValues = append(rawValues, headers[key]...)
		}
	}
	values := make([]string, 0, 12)
	for _, rawValue := range rawValues {
		for raw := range strings.SplitSeq(rawValue, ",") {
			if value := strings.TrimSpace(raw); value != "" {
				values = append(values, value)
			}
		}
	}
	return strings.Join(values, ",")
}

func anthropicHeaderValue(headers http.Header, name string) string {
	if value := headers.Get(name); value != "" {
		return value
	}
	for key, values := range headers {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}

/**
 * @brief 将 Claude Code 出站请求中的官方 4.5 短名转换为对应的日期 ID。
 * @param body 即将发送的 Messages 请求 JSON。
 * @return 可识别短名使用日期 ID，其余模型保留原正文。
 */
func normalizeAnthropicOAuthModel(body []byte) []byte {
	modelName := strings.TrimSpace(jsonStringValue(gjson.GetBytes(body, "model")))
	if resolved := cliproxyutil.ResolveClaude45ModelAlias(modelName); resolved != modelName {
		return setJSONValue(body, "model", resolved)
	}
	return body
}

/**
 * @brief 通过 CLI UA 和用户身份识别原生请求，显式入口冲突时禁止账单回退。
 * @param body 改写前的调用方正文。
 * @param headers 原始请求头。
 * @return 直接匹配或通过非空用户身份与账单恢复时为 true。
 * @details 中转可能丢失 UA，恢复时不要求 X-App、beta 或 CCH。
 */
func isNativeAnthropicClaudeCodeRequest(body []byte, headers http.Header) bool {
	userID := anthropicMetadataUserID(body)
	ua := anthropicHeaderValue(headers, "User-Agent")
	if validAnthropicClaudeCLIUserAgent(ua) {
		if !anthropicEntrypointMatches(userID, ua) {
			return false
		}
		if validAnthropicClaudeCodeMetadataUserID(userID) {
			return true
		}
	}
	return strings.TrimSpace(userID) != "" && anthropicSystemHasBillingAttributionBlock(body)
}

/**
 * @brief 新版 Claude Code 声明的身份入口必须与同一请求的 UA 一致。
 * @param userID 调用方原始 metadata.user_id。
 * @param ua 调用方 Claude Code User-Agent。
 * @return 旧版未声明入口，或入口非空且匹配时为 true。
 */
func anthropicEntrypointMatches(userID, ua string) bool {
	declared := gjson.Get(userID, "cc_entrypoint")
	if !declared.Exists() {
		return true
	}
	entrypoint, _ := anthropicUserAgentRequestParts(strings.TrimSpace(ua))
	return entrypoint != "" && declared.Type == gjson.String && declared.String() == entrypoint
}

func validAnthropicClaudeCLIUserAgent(userAgent string) bool {
	return anthropicClaudeCLIUserAgentPattern.MatchString(strings.TrimSpace(userAgent))
}

func anthropicMetadataUserID(body []byte) string {
	if !isAnthropicJSONObject(body) {
		return ""
	}
	userID := gjson.GetBytes(body, "metadata.user_id")
	if userID.Type != gjson.String {
		return ""
	}
	return strings.TrimSpace(userID.String())
}

func validAnthropicClaudeCodeMetadataUserID(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	if strings.HasPrefix(raw, "{") && gjson.Valid(raw) {
		identity := gjson.Parse(raw)
		deviceID := identity.Get("device_id")
		sessionID := identity.Get("session_id")
		return deviceID.Type == gjson.String && deviceID.String() != "" &&
			sessionID.Type == gjson.String && sessionID.String() != ""
	}
	return anthropicClaudeCodeLegacyMetadataUserIDPattern.MatchString(raw)
}

func anthropicSystemHasBillingAttributionBlock(body []byte) bool {
	system := gjson.GetBytes(body, "system")
	if !system.IsArray() {
		return false
	}
	for _, item := range system.Array() {
		text := jsonStringValue(item.Get("text"))
		if strings.HasPrefix(text, "x-anthropic-billing-header") && strings.Contains(text, "cc_entrypoint=") {
			return true
		}
	}
	return false
}

func anthropicFirstSystemBlockText(system gjson.Result) string {
	if !system.IsArray() {
		return ""
	}
	blocks := system.Array()
	if len(blocks) == 0 {
		return ""
	}
	return anthropicTextBlock(blocks[0])
}

// injectAnthropicClaudeCodeMetadata 写入 metadata.user_id。身份 JSON 的键序
// device_id → account_uuid → session_id 是契约的一部分：
// matchesAnthropicHaikuHelperIdentityShape 正是按这个顺序识别原生请求，用 map 编码
// 会按字母序排成 account_uuid → device_id → session_id，与原生形态对不上。
func injectAnthropicClaudeCodeMetadata(
	body []byte,
	cfg *model.Config,
	apiKey string,
	headers http.Header,
) ([]byte, error) {
	// sub2api 的 OAuth 模拟路径只在缺失时注入 metadata.user_id。
	if cfg != nil && cfg.UsesAnthropicOAuth() && anthropicMetadataUserID(body) != "" {
		return body, nil
	}
	credential := anthropicCredentialForWire(cfg, apiKey)
	if credential == nil {
		return nil, errors.New("finalize Anthropic Claude Code request: credential identity is incomplete")
	}
	identitySeed := anthropicWireIdentitySeed(cfg, credential)
	if credential.DeviceID == "" || identitySeed == "" {
		return nil, errors.New("finalize Anthropic Claude Code request: credential identity is incomplete")
	}
	deviceID := credential.DeviceID
	if cfg != nil && cfg.UsesAnthropicOAuth() {
		// 原生与模拟请求共用同一个账号级 ClientID。
		deviceID = anthropicSub2APIClientID(cfg.ID, identitySeed)
	}
	scope := identitySeed
	if cfg != nil && cfg.UsesAnthropicOAuth() {
		scope = strconv.FormatInt(cfg.ID, 10) + "\x00" + deviceID
	}
	sessionID := anthropicMimicSessionID(scope, headers, body)
	identity := "{}"
	var err error
	for _, field := range []struct{ key, value string }{
		{"device_id", deviceID},
		{"account_uuid", credential.AccountUUID},
		{"session_id", sessionID},
	} {
		if identity, err = sjson.Set(identity, field.key, field.value); err != nil {
			return nil, errors.New("finalize Anthropic Claude Code request: encode credential identity")
		}
	}
	updated, err := sjson.SetBytes(body, "metadata.user_id", identity)
	if err != nil {
		return nil, errors.New("finalize Anthropic Claude Code request: encode credential identity")
	}
	return updated, nil
}

// anthropicCredentialForWire 解析 Claude Code 指纹使用的凭证身份。
//
// OAuth 渠道从凭证取账号身份，再按渠道稳定派生模拟客户端 ID；API Key 渠道
// （含第三方网关）按 Key 稳定派生身份。合成身份复用 anthropicauth.Credential。
func anthropicCredentialForWire(cfg *model.Config, apiKey string) *anthropicauth.Credential {
	if cfg != nil && cfg.UsesAnthropicOAuth() {
		if strings.TrimSpace(cfg.OAuthCredential) == "" {
			return nil
		}
		credential, err := anthropicauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return nil
		}
		return credential
	}
	return synthesizeAnthropicAPIKeyCredential(apiKey)
}

// rebaseAnthropicNativeOAuthIdentity applies the account identity policy used by
// sub2api to a confirmed native Claude Code request. The selected OAuth account
// owns the device/client id, account UUID and session namespace; the caller's
// session tail is retained so retries and subsequent turns stay in one logical
// conversation while account switching cannot leak the source account.
func rebaseAnthropicNativeOAuthIdentity(
	body, callerBody []byte,
	cfg *model.Config,
	callerWire anthropicCallerWire,
	incoming http.Header,
) ([]byte, string, error) {
	if cfg == nil || !cfg.UsesAnthropicOAuth() || !callerWire.nativeClaudeCode {
		return body, "", nil
	}
	credential := anthropicCredentialForWire(cfg, "")
	if credential == nil {
		return body, "", nil
	}
	// setup-token 等凭证没有账号 UUID 时也要重写：account_uuid 发空（与模拟路径及
	// 真实 CLI 一致），device 用账号级 ClientID，调用方自己的身份不能原样透传。
	targetAccount := credential.AccountUUID
	current, currentValid := parseAnthropicSub2APIUserIdentity(anthropicMetadataUserID(body))
	if !currentValid {
		// An explicit body rule can remove metadata.user_id. sub2api only
		// rewrites an identity that is present in the final body, so do not
		// recreate a field the caller deliberately removed.
		return body, "", nil
	}

	// sub2api keeps a random 64-hex ClientID in an account fingerprint cache.
	// ccLoad has no equivalent external cache, so derive the same account-scoped
	// value deterministically from the stable channel/account identity.
	clientID := anthropicSub2APIClientID(cfg.ID, anthropicOAuthIdentitySeed(credential))
	parsed := current
	if source, sourceValid := parseAnthropicSub2APIUserIdentity(anthropicMetadataUserID(callerBody)); sourceValid {
		// A retry may start from an already rewritten upstream body. Reuse the
		// original session only when the current identity is exactly the mapping
		// we produced; otherwise honor a caller/body-rule change in the final body.
		if current.deviceID == clientID && current.accountUUID == targetAccount &&
			current.sessionID == anthropicSub2APISessionID(cfg.ID, source.sessionID) {
			parsed = source
		}
	}

	// sub2api derives UUID(v4-shaped) sessions from accountID::originalSession.
	mappedSession := anthropicSub2APISessionID(cfg.ID, parsed.sessionID)

	version := anthropicUserAgentVersion(incoming)
	if version == "" {
		version = anthropicBillingVersion(body)
	}
	if version == "" {
		version = anthropicCLIVersion
	}
	identity := anthropicFormatSub2APIUserIdentity(clientID, targetAccount, mappedSession, version)
	updated, err := sjson.SetBytes(body, "metadata.user_id", identity)
	if err != nil {
		return nil, "", errors.New("rebase Anthropic native identity: encode user_id")
	}
	return updated, mappedSession, nil
}

/**
 * @brief 返回派生 ClientID、会话 ID 与 MCP 别名所用的凭证身份种子
 * @param cfg 渠道配置
 * @param credential anthropicCredentialForWire 返回的非 nil 凭证
 * @return OAuth 取账号 UUID 或邮箱；API Key 取 Key 派生的 device_id；空串表示身份不完整
 * @details API Key 凭证没有账号，account_uuid 按真实 CLI 发空，不能再兼作身份种子。
 */
func anthropicWireIdentitySeed(cfg *model.Config, credential *anthropicauth.Credential) string {
	if cfg != nil && cfg.UsesAnthropicOAuth() {
		return anthropicOAuthIdentitySeed(credential)
	}
	return credential.DeviceID
}

// anthropicOAuthIdentitySeed 是账号级身份：优先账号 UUID，setup-token 等只有邮箱的凭证用邮箱。
func anthropicOAuthIdentitySeed(credential *anthropicauth.Credential) string {
	if credential.AccountUUID != "" {
		return credential.AccountUUID
	}
	return strings.ToLower(credential.EmailAddress)
}

func anthropicSub2APIClientID(channelID int64, accountUUID string) string {
	seed := "ccload:anthropic:sub2api-client-id\x00" + strconv.FormatInt(channelID, 10) + "\x00" + accountUUID
	digest := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(digest[:])
}

func anthropicSub2APISessionID(channelID int64, originalSession string) string {
	return anthropicDeterministicUUIDv4(strconv.FormatInt(channelID, 10) + "::" + originalSession)
}

/**
 * @brief 把派生种子映射为确定性的 RFC 4122 UUIDv4
 * @param seed 已包含凭证作用域的派生输入
 * @return 版本位为 4、变体位为 RFC 4122 的 UUID 字符串
 * @details 官方 Claude Code 的会话 ID 来自 randomUUID；用 UUIDv5 派生会在版本位上暴露网关。
 */
func anthropicDeterministicUUIDv4(seed string) string {
	digest := sha256.Sum256([]byte(seed))
	var id uuid.UUID
	copy(id[:], digest[:len(id)])
	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80
	return id.String()
}

type anthropicSub2APIUserIdentity struct {
	deviceID    string
	accountUUID string
	sessionID   string
}

// parseAnthropicSub2APIUserIdentity mirrors sub2api's parser: JSON identities
// only require non-empty device/session values, while the legacy form keeps its
// 64-hex device and 36-character session contract.
func parseAnthropicSub2APIUserIdentity(raw string) (anthropicSub2APIUserIdentity, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return anthropicSub2APIUserIdentity{}, false
	}
	if strings.HasPrefix(raw, "{") && gjson.Valid(raw) {
		identity := gjson.Parse(raw)
		deviceID := jsonStringValue(identity.Get("device_id"))
		sessionID := jsonStringValue(identity.Get("session_id"))
		if deviceID == "" || sessionID == "" {
			return anthropicSub2APIUserIdentity{}, false
		}
		return anthropicSub2APIUserIdentity{
			deviceID:    deviceID,
			accountUUID: jsonStringValue(identity.Get("account_uuid")),
			sessionID:   sessionID,
		}, true
	}
	if !anthropicClaudeCodeLegacyMetadataUserIDPattern.MatchString(raw) {
		return anthropicSub2APIUserIdentity{}, false
	}
	accountAt := strings.Index(raw, "_account_")
	sessionAt := strings.LastIndex(raw, "_session_")
	return anthropicSub2APIUserIdentity{
		deviceID:    raw[len("user_"):accountAt],
		accountUUID: raw[accountAt+len("_account_") : sessionAt],
		sessionID:   raw[sessionAt+len("_session_"):],
	}, true
}

func anthropicFormatSub2APIUserIdentity(deviceID, accountUUID, sessionID, version string) string {
	if anthropicCLIVersionGTE(version, "2.1.78") {
		identity := "{}"
		identity, _ = sjson.Set(identity, "device_id", deviceID)
		identity, _ = sjson.Set(identity, "account_uuid", accountUUID)
		identity, _ = sjson.Set(identity, "session_id", sessionID)
		return identity
	}
	return "user_" + deviceID + "_account_" + accountUUID + "_session_" + sessionID
}

func synthesizeAnthropicAPIKeyCredential(apiKey string) *anthropicauth.Credential {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil
	}
	device := sha256.Sum256([]byte("ccload:anthropic:device\x00" + apiKey))
	// Claude Code 2.1.335 的 metadata 只在订阅 OAuth 登录时写 account_uuid，API Key 用户发空串。
	return &anthropicauth.Credential{DeviceID: hex.EncodeToString(device[:])}
}

func anthropicStableSessionID(accountUUID, firstUserText string) string {
	return anthropicDeterministicUUIDv4(accountUUID + "\x00" + firstUserText)
}

/**
 * @brief 派生模拟请求发往上游的会话 ID
 * @param scope 渠道账号或 API Key 的身份种子；不同凭证得到不同会话 ID
 * @param headers 下游请求头，提供客户端会话标识
 * @param body 请求体；没有会话头时按首条用户消息锚定，多轮保持稳定
 * @return 确定性 UUIDv4
 * @details 下游会话标识不原样外发：同一会话切换账号时，上游会看到相同 session_id
 * 并据此关联账号（对齐 CLIProxyAPI 901b3aa6c）。
 */
func anthropicMimicSessionID(scope string, headers http.Header, body []byte) string {
	if sessionID := anthropicSessionIDFromHeaders(headers); sessionID != "" {
		return anthropicDeterministicUUIDv4(scope + "\x00session\x00" + sessionID)
	}
	return anthropicStableSessionID(scope, anthropicFirstUserText(parseJSONBytesNoCopy(body).Get("messages")))
}

func anthropicSessionIDFromHeaders(headers http.Header) string {
	if headers == nil {
		return ""
	}
	if nativeSessionID := strings.TrimSpace(headers.Get("X-Claude-Code-Session-Id")); nativeSessionID != "" {
		if parsed, err := uuid.Parse(nativeSessionID); err == nil {
			return parsed.String()
		}
	}
	seed := responsesExecutionSessionID(headers)
	if seed == "" {
		seed = strings.TrimSpace(headers.Get("Session_id"))
		if seed != "" {
			if threadID := strings.TrimSpace(headers.Get("Thread-Id")); threadID != "" {
				seed += "\x00thread\x00" + threadID
			}
		}
	}
	if seed == "" {
		return ""
	}
	if parsed, err := uuid.Parse(seed); err == nil {
		return parsed.String()
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("ccload:anthropic:session\x00"+seed)).String()
}

func sanitizeAnthropicOAuthMessages(body []byte) []byte {
	body = applyAnthropicMessagesAPIInvariants(body)
	var deletions []string
	if tools := gjson.GetBytes(body, "tools"); tools.IsArray() {
		for index, tool := range tools.Array() {
			if !tool.IsObject() || !strings.HasPrefix(jsonStringValue(tool.Get("type")), "web_search_") {
				continue
			}
			for _, field := range []string{"allowed_domains", "blocked_domains"} {
				if domains := tool.Get(field); domains.IsArray() && jsonMemberCount(domains) == 0 {
					deletions = append(deletions, "tools."+strconv.Itoa(index)+"."+field)
				}
			}
		}
	}
	for _, path := range deletions {
		body = deleteJSONPath(body, path)
	}
	return body
}

/**
 * @brief 删除 Anthropic Messages API 以 400 "text content blocks must be non-empty" 拒绝的空 text 块
 * @param body Anthropic Messages 请求体
 * @return 清理后的请求体；无可清理内容或不是 JSON 对象时原样返回
 * @details Claude Code 常把仅含 tool_use 的 assistant 轮序列化为空 text 加 tool_use，
 * 只删这些空 text 块（含 tool_result 内嵌的空 text）；剩余块的 cache_control 与未触及成员键序保持原样。
 * 内容全是空 text 的 assistant 轮整轮删除（参照 CLIProxyAPI ffbb016cb），否则上游仍拒绝该轮；
 * user 轮与 system 清空后会变成空数组，保持原样不改写。
 */
func sanitizeAnthropicEmptyTextBlocks(body []byte) []byte {
	if !isAnthropicJSONObject(body) {
		return body
	}
	root := parseJSONBytesNoCopy(body)
	var patches []anthropicRawPatch
	var emptiedAssistants []int
	if messages := root.Get("messages"); messages.IsArray() {
		for index, message := range messages.Array() {
			// 先探测数组元素：直接读取字符串 content 会反转义整段文本。
			if !message.IsObject() || !message.Get("content.0").Exists() {
				continue
			}
			cleaned, changed := stripEmptyAnthropicTextBlocks(message.Get("content"))
			if changed && cleaned == "[]" && message.Get("role").String() == "assistant" {
				emptiedAssistants = append(emptiedAssistants, index)
				continue
			}
			if !changed || cleaned == "" || cleaned == "[]" {
				continue
			}
			patches = append(patches, anthropicRawPatch{
				path: "messages." + strconv.Itoa(index) + ".content", raw: cleaned,
			})
		}
	}
	if system := root.Get("system"); system.IsArray() {
		cleaned, changed := stripEmptyAnthropicTextBlocks(system)
		if changed && cleaned != "" && cleaned != "[]" {
			patches = append(patches, anthropicRawPatch{path: "system", raw: cleaned})
		}
	}
	for _, patch := range patches {
		body = setJSONRaw(body, patch.path, patch.raw)
	}
	// 倒序删除，前面的消息下标在删除后保持有效。
	for _, index := range slices.Backward(emptiedAssistants) {
		body = deleteJSONPath(body, "messages."+strconv.Itoa(index))
	}
	return body
}

// anthropicRawPatch 是「先遍历收集、后统一改写」的一条待写记录。遍历读的是入参
// 快照，边遍历边改写会让后续路径指向旧字节。
type anthropicRawPatch struct{ path, raw string }

// stripEmptyAnthropicTextBlocks 删除空 text 块并递归清理 tool_result。返回值是新的
// 数组原始 JSON；第二个返回值为 false 表示没有任何块被删除，调用方不必改写字节——
// 保留原字节才能让未触及的成员键序原样过关。
func stripEmptyAnthropicTextBlocks(blocks gjson.Result) (string, bool) {
	if !blocks.IsArray() {
		return "", false
	}
	items := blocks.Array()
	kept := make([]string, 0, len(items))
	changed := false
	for _, block := range items {
		if !block.IsObject() {
			kept = append(kept, block.Raw)
			continue
		}
		switch jsonStringValue(block.Get("type")) {
		case "text":
			if isBlankAnthropicTextBlock(block) {
				changed = true
				continue
			}
		case "tool_result":
			nested, nestedChanged := stripEmptyAnthropicTextBlocks(block.Get("content"))
			if nestedChanged {
				if updated, err := sjson.SetRaw(block.Raw, "content", nested); err == nil {
					kept = append(kept, updated)
					changed = true
					continue
				}
			}
		}
		kept = append(kept, block.Raw)
	}
	if !changed {
		return "", false
	}
	return joinRawJSONArray(kept), true
}

/**
 * @brief 把模拟请求的顶层自动缓存落在最后一个可缓存块上。
 * @param body 重建 Claude Code 前缀前的请求正文。
 * @return 顶层缓存已具象化后的正文；无有效标记或可缓存块时保留原文。
 * @return 标记是否已落在消息中，供滚动断点注入避免重复。
 */
func materializeAnthropicTopLevelCacheControl(body []byte) ([]byte, bool) {
	cache := gjson.GetBytes(body, "cache_control")
	if !cache.IsObject() || jsonStringValue(cache.Get("type")) != "ephemeral" {
		return body, false
	}
	path := ""
	var target gjson.Result
	messages := parseJSONBytesNoCopy(body).Get("messages")
	if messages.IsArray() {
		items := messages.Array()
		for index, message := range slices.Backward(items) {
			role := strings.ToLower(strings.TrimSpace(jsonStringValue(message.Get("role"))))
			content := message.Get("content")
			if role != "user" && role != "assistant" && (role != "system" || index != len(items)-1 || content.Type != gjson.String) {
				continue
			}
			contentPath := "messages." + strconv.Itoa(index) + ".content"
			if content.Type == gjson.String && strings.TrimSpace(content.String()) != "" {
				path, target = contentPath, content
				break
			}
			if content.IsArray() {
				blocks := content.Array()
				if blockIndex := anthropicRollingCacheBlockIndex(blocks, role); blockIndex >= 0 {
					path, target = contentPath+"."+strconv.Itoa(blockIndex), blocks[blockIndex]
					break
				}
			}
		}
	}
	if path == "" {
		system := gjson.GetBytes(body, "system")
		if system.Type == gjson.String && strings.TrimSpace(system.String()) != "" {
			path, target = "system", system
		} else if system.IsArray() {
			blocks := system.Array()
			if index := anthropicRollingCacheBlockIndex(blocks, "system"); index >= 0 {
				path, target = "system."+strconv.Itoa(index), blocks[index]
			}
		}
	}
	if path == "" {
		tools := gjson.GetBytes(body, "tools")
		if tools.IsArray() {
			for index, tool := range slices.Backward(tools.Array()) {
				if tool.IsObject() && !isAnthropicDeferredTool(tool) {
					path, target = "tools."+strconv.Itoa(index), tool
					break
				}
			}
		}
	}
	if path == "" {
		return body, false
	}
	if target.Type == gjson.String {
		body = setJSONRaw(body, path, "["+anthropicTextBlockRaw(target.String(), cache.Raw)+"]")
	} else {
		existing := target.Get("cache_control")
		validExisting := existing.IsObject() && jsonStringValue(existing.Get("type")) == "ephemeral"
		if !validExisting || (jsonMemberCount(existing) == 1 && jsonMemberCount(cache) > 1) {
			body = setJSONRaw(body, path+".cache_control", cache.Raw)
		}
	}
	return deleteJSONPath(body, "cache_control"), strings.HasPrefix(path, "messages.")
}

/**
 * @brief 给模拟请求补齐 system 和滚动消息断点，窗口跟随调用方。
 * @param body 已重建前缀的请求正文。
 * @param skipMessagePrefix 网关前置消息数，不在这些消息上补滚动断点。
 * @param cacheTTL 调用方使用的缓存窗口；空字符串表示默认 5m。
 * @param automaticMessageCache 顶层自动缓存是否已经落在消息上。
 * @return 不重复注入末尾断点的正文。
 */
func ensureAnthropicCloakedCacheBreakpoints(body []byte, skipMessagePrefix int, cacheTTL string, automaticMessageCache bool) []byte {
	cacheControl := anthropicCloakCacheControl(cacheTTL)
	if system := gjson.GetBytes(body, "system"); system.IsArray() {
		hasBreakpoint := false
		lastEligible := -1
		for index, block := range system.Array() {
			if !block.IsObject() {
				continue
			}
			if block.Get("cache_control").Exists() {
				hasBreakpoint = true
				break
			}
			if !isBlankAnthropicTextBlock(block) {
				lastEligible = index
			}
		}
		if !hasBreakpoint && lastEligible >= 0 {
			body = setJSONRaw(body, "system."+strconv.Itoa(lastEligible)+".cache_control", cacheControl)
		}
	}
	if automaticMessageCache {
		return body
	}
	messages := parseJSONBytesNoCopy(body).Get("messages")
	if !messages.IsArray() {
		return body
	}
	items := messages.Array()
	lastEligible := -1
	lastEligibleRole := ""
	for index := len(items) - 1; index >= skipMessagePrefix; index-- {
		message := items[index]
		if !message.IsObject() {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(jsonStringValue(message.Get("role"))))
		if role != "user" && role != "assistant" {
			continue
		}
		if anthropicMessageEligibleForRollingCache(message, role) {
			lastEligible, lastEligibleRole = index, role
			break
		}
	}
	if lastEligible < 0 {
		return body
	}
	if lastIndex := len(items) - 1; lastIndex >= skipMessagePrefix {
		final := items[lastIndex]
		if final.IsObject() && strings.EqualFold(jsonStringValue(final.Get("role")), "system") {
			content := final.Get("content")
			if content.Type == gjson.String && strings.TrimSpace(content.String()) != "" {
				return setJSONRaw(body, "messages."+strconv.Itoa(lastIndex)+".content",
					"["+anthropicTextBlockRaw(content.String(), cacheControl)+"]")
			}
		}
	}
	target := "messages." + strconv.Itoa(lastEligible) + ".content"
	content := items[lastEligible].Get("content")
	switch {
	case content.Type == gjson.String:
		return setJSONRaw(body, target, "["+anthropicTextBlockRaw(content.String(), cacheControl)+"]")
	case content.IsArray():
		blocks := content.Array()
		for _, block := range blocks {
			if block.IsObject() && block.Get("cache_control").Exists() {
				return body
			}
		}
		if index := anthropicRollingCacheBlockIndex(blocks, lastEligibleRole); index >= 0 {
			return setJSONRaw(body, target+"."+strconv.Itoa(index)+".cache_control", cacheControl)
		}
	}
	return body
}

func ensureAnthropicMimicToolCacheBreakpoint(body []byte, cacheTTL string) []byte {
	tools := gjson.GetBytes(body, "tools")
	if !tools.IsArray() {
		return body
	}
	lastEligible := -1
	for index, tool := range tools.Array() {
		if !tool.IsObject() {
			continue
		}
		if isAnthropicDeferredTool(tool) {
			body = deleteJSONPath(body, "tools."+strconv.Itoa(index)+".cache_control")
			continue
		}
		lastEligible = index
	}
	if lastEligible < 0 {
		return body
	}
	path := "tools." + strconv.Itoa(lastEligible) + ".cache_control"
	if gjson.GetBytes(body, path).Exists() {
		return body
	}
	return setJSONRaw(body, path, anthropicCloakCacheControl(cacheTTL))
}

func anthropicMessageEligibleForRollingCache(message gjson.Result, role string) bool {
	content := message.Get("content")
	switch {
	case content.Type == gjson.String:
		return strings.TrimSpace(content.String()) != ""
	case content.IsArray():
		return anthropicRollingCacheBlockIndex(content.Array(), role) >= 0
	default:
		return false
	}
}

// anthropicRollingCacheBlockIndex 返回消息里承载滚动断点的块下标，-1 表示这条消息不能承载。
// 空白 text 块 Anthropic 拒收 cache_control，出站前还会被删掉，跳过它往前找（对齐
// CLIProxyAPI df07b1e5）；assistant 以 thinking 收尾时断点无处可挂，原生选择器跳过整条消息。
func anthropicRollingCacheBlockIndex(blocks []gjson.Result, role string) int {
	for index, block := range slices.Backward(blocks) {
		if !block.IsObject() || isBlankAnthropicTextBlock(block) {
			continue
		}
		if role == "assistant" {
			switch strings.ToLower(strings.TrimSpace(jsonStringValue(block.Get("type")))) {
			case "thinking", "redacted_thinking":
				return -1
			}
		}
		return index
	}
	return -1
}

func isBlankAnthropicTextBlock(block gjson.Result) bool {
	return jsonStringValue(block.Get("type")) == "text" && !startsWithAnthropicText(block.Raw) &&
		strings.TrimSpace(jsonStringValue(block.Get("text"))) == ""
}

/**
 * @brief 只看开头判断 text 块是否有可见内容，避免为判空而反转义整段长文本。
 * @param block 内容块的原始 JSON。
 * @return 能确认顶层 text 不是空白时为 true；false 表示仍需完整解码。
 */
func startsWithAnthropicText(block string) bool {
	const key = `"text"`
	for from := 0; ; {
		at := strings.Index(block[from:], key)
		if at < 0 {
			return false
		}
		at += from
		from = at + len(key)
		value, isKey := strings.CutPrefix(strings.TrimLeft(block[from:], " \t\r\n"), ":")
		if !isKey {
			continue
		}
		// 反斜杠说明引号属于更长的键名，前面的括号说明字段可能在嵌套对象里。
		if block[at-1] == '\\' || strings.ContainsAny(block[1:at], "{[") {
			return false
		}
		text, isString := strings.CutPrefix(strings.TrimLeft(value, " \t\r\n"), `"`)
		if !isString {
			return false
		}
		text = strings.TrimLeftFunc(text, unicode.IsSpace)
		return text[0] != '"' && text[0] != '\\'
	}
}

/**
 * @brief 将缓存标记按原生 type、ttl、scope、其余字母序排列。
 * @param body Anthropic 请求正文。
 * @param blocks 从 body 收集的缓存载体。
 * @return 只改写缓存对象键序、保留其余字节的正文。
 */
func orderAnthropicCacheControlWireShape(body []byte, blocks []anthropicCacheBlock) []byte {
	for _, block := range blocks {
		if !block.cache.IsObject() {
			continue
		}
		if ordered, changed := orderedAnthropicCacheControlRaw(block.cache); changed {
			body = setJSONRaw(body, anthropicCacheControlPath(block.path), ordered)
		}
	}
	return body
}

// orderedAnthropicCacheControlRaw 按原生键序重拼 cache_control。成员用 gjson 的
// key.Raw / value.Raw 原样搬运，所以转义与数字字面量都不会在重排中漂移；第二个
// 返回值为 false 表示顺序已经正确，调用方不必改写字节。
func orderedAnthropicCacheControlRaw(cache gjson.Result) (string, bool) {
	type member struct{ key, rawKey, rawValue string }
	members := make([]member, 0, 3)
	cache.ForEach(func(key, value gjson.Result) bool {
		members = append(members, member{key.String(), key.Raw, value.Raw})
		return true
	})
	rank := func(key string) int {
		switch key {
		case "type":
			return 0
		case "ttl":
			return 1
		case "scope":
			return 2
		default:
			return 3
		}
	}
	ordered := make([]member, len(members))
	copy(ordered, members)
	sort.SliceStable(ordered, func(left, right int) bool {
		if rank(ordered[left].key) != rank(ordered[right].key) {
			return rank(ordered[left].key) < rank(ordered[right].key)
		}
		return ordered[left].key < ordered[right].key
	})
	changed := false
	for index := range ordered {
		if ordered[index].key != members[index].key {
			changed = true
			break
		}
	}
	if !changed {
		return "", false
	}
	var out strings.Builder
	out.WriteByte('{')
	for index, entry := range ordered {
		if index > 0 {
			out.WriteByte(',')
		}
		out.WriteString(entry.rawKey)
		out.WriteByte(':')
		out.WriteString(entry.rawValue)
	}
	out.WriteByte('}')
	return out.String(), true
}

// anthropicCloakCacheControl 生成网关注入 breakpoint 用的 cache_control 原始 JSON。
// ttl 为空即 Anthropic 默认的 5m 窗口；只有调用方自己声明了 1h 才会传 "1h"。
func anthropicCloakCacheControl(ttl string) string {
	if ttl == "" {
		return anthropicEphemeralCacheControl()
	}
	cache, err := sjson.Set(anthropicEphemeralCacheControl(), "ttl", ttl)
	if err != nil {
		return anthropicEphemeralCacheControl()
	}
	return cache
}

// anthropicRequestHasCacheControl 判断 body 里是否存在满足 match 的 cache_control。
// 缓存窗口归调用方所有：网关不主动改写 5m/1h，所以既要按 body 实际用到的 ttl 决定
// beta，也要按调用方声明的 1h 决定自己注入的 breakpoint 跟到哪个窗口。
func anthropicRequestHasCacheControl(body []byte, match func(cache gjson.Result) bool) bool {
	return slices.ContainsFunc(anthropicCacheBlocks(body), func(block anthropicCacheBlock) bool {
		return block.cache.IsObject() && match(block.cache)
	})
}

// anthropicCacheControlHasTTL 命中任何显式 ttl 字段。
func anthropicCacheControlHasTTL(cache gjson.Result) bool { return cache.Get("ttl").Exists() }

// anthropicCacheControlIsLongTTL 只命中 1h 窗口。
func anthropicCacheControlIsLongTTL(cache gjson.Result) bool {
	return jsonStringValue(cache.Get("ttl")) == "1h"
}

/**
 * @brief 选出超过断点上限、需要删除的缓存标记，顶层自动缓存计入总数。
 * @param blocks 按评估顺序排列的缓存载体。
 * @param limit 允许的断点数。
 * @return 需要删除的 cache_control 路径，优先保留末尾工具、system 与自动缓存标记。
 */
func excessAnthropicCacheControlPaths(blocks []anthropicCacheBlock, limit int) []string {
	excess := len(blocks) - limit
	if excess <= 0 {
		return nil
	}
	var tools, system, messages, automatic []string
	for _, block := range blocks {
		path := anthropicCacheControlPath(block.path)
		switch {
		case block.path == "":
			automatic = append(automatic, path)
		case strings.HasPrefix(path, "tools."):
			tools = append(tools, path)
		case strings.HasPrefix(path, "system."):
			system = append(system, path)
		default:
			messages = append(messages, path)
		}
	}
	// Preserve the last tool and last system breakpoint as long as possible;
	// each one covers the complete prefix of its section.
	lastSystem, lastTool := max(len(system)-1, 0), max(len(tools)-1, 0)
	return slices.Concat(system[:lastSystem], tools[:lastTool], messages, system[lastSystem:], tools[lastTool:], automatic)[:excess]
}

// anthropicSystemTextAndCacheControl 把原始 system 拼成下沉用的纯文本，并带出要保留的
// cache_control。已识别为 Claude Code/Agent SDK/Explore/Compact 官方提示词的 block 会被
// 逐块剔除（而不是整段原文一旦命中前缀就整体丢弃）：真实抓包的 CC 请求为了控制缓存断点，
// 官方样板文本和调用方自己的内容（比如 CLAUDE.md）本来就分属不同 block，逐块判断才能既去掉
// 重复样板、又不连带丢失调用方自己的内容和它的 cache_control。
func anthropicSystemTextAndCacheControl(system gjson.Result) (string, string) {
	switch {
	case system.Type == gjson.String:
		text := strings.TrimSpace(system.String())
		if anthropicHasClaudeCodePromptPrefix(text) {
			return "", ""
		}
		return text, ""
	case system.IsArray():
		blocks := system.Array()
		parts := make([]string, 0, len(blocks))
		cacheControl := ""
		for _, block := range blocks {
			if !block.IsObject() {
				continue
			}
			text := jsonStringValue(block.Get("text"))
			if strings.TrimSpace(text) == "" || anthropicHasClaudeCodePromptPrefix(text) {
				continue
			}
			parts = append(parts, text)
			if cache := block.Get("cache_control"); cache.IsObject() {
				cacheControl = cache.Raw
			}
		}
		return strings.Join(parts, "\n\n"), cacheControl
	default:
		return "", ""
	}
}

// anthropicHasClaudeCodePromptPrefix 识别调用方自带的官方样板提示词开头。前缀是对 Anthropic
// 官方 Claude Code CLI / Claude Agent SDK / Explore 与 Compact 子代理系统提示词的最佳猜测
// （无法在本仓库内引用权威常量核对全文），上游措辞变化会导致漏判、退化为重复样板，但不会造成
// 数据丢失——调用方真正追加的内容始终落在不匹配的 block 里，逐块下沉。
func anthropicHasClaudeCodePromptPrefix(system string) bool {
	system = strings.TrimSpace(system)
	for _, prefix := range []string{
		"You are Claude Code, Anthropic's official CLI for Claude",
		"You are a Claude agent, built on Anthropic's Claude Agent SDK",
		"You are a file search specialist for Claude Code",
		"You are a helpful AI assistant tasked with summarizing conversations",
	} {
		if strings.HasPrefix(system, prefix) {
			return true
		}
	}
	return false
}

func anthropicFirstUserText(messages gjson.Result) string {
	if !messages.IsArray() {
		return ""
	}
	for _, message := range messages.Array() {
		if !message.IsObject() || jsonStringValue(message.Get("role")) != "user" {
			continue
		}
		content := message.Get("content")
		switch {
		case content.Type == gjson.String:
			return content.String()
		case content.IsArray():
			for _, block := range content.Array() {
				if !block.IsObject() || jsonStringValue(block.Get("type")) != "text" {
					continue
				}
				if text := block.Get("text"); text.Type == gjson.String {
					return text.String()
				}
			}
		}
	}
	return ""
}

func anthropicBillingHeader(firstUserText, clientVersion string) string {
	return "x-anthropic-billing-header: cc_version=" + clientVersion + "." + anthropicBillingFingerprint(firstUserText, clientVersion) + "; cc_entrypoint=cli;"
}

func anthropicBillingFingerprint(firstUserText, clientVersion string) string {
	indices := [...]int{4, 7, 20}
	// JS string indices count UTF-16 units; only the prefix through index 20 matters.
	units := make([]uint16, 0, 22)
	for _, r := range firstUserText {
		units = utf16.AppendRune(units, r)
		if len(units) > indices[len(indices)-1] {
			break
		}
	}
	selected := [3]uint16{'0', '0', '0'}
	for index, offset := range indices {
		if offset < len(units) {
			selected[index] = units[offset]
		}
	}
	// Join before decoding: sampled halves can pair up; lone halves become U+FFFD.
	sample := string(utf16.Decode(selected[:]))
	digest := sha256.Sum256([]byte(anthropicBillingSalt + sample + clientVersion))
	return hex.EncodeToString(digest[:])[:3]
}

func anthropicBillingVersion(body []byte) string {
	billing := jsonStringValue(gjson.GetBytes(body, "system.0.text"))
	if !strings.HasPrefix(billing, "x-anthropic-billing-header:") {
		return ""
	}
	match := anthropicBillingVersionPattern.FindStringSubmatch(billing)
	if len(match) == 2 {
		return match[1]
	}
	return ""
}

/**
 * @brief 对齐出站软件版本和原生入口，为缺少身份声明的官方 OAuth Messages 请求补齐归因。
 * @param body 已应用渠道规则的请求正文。
 * @param userAgent 本次请求选定的出站 UA。
 * @param incoming 调用方原始请求头。
 * @param nativeCaller 是否为已确认的 Claude Code 原生请求。
 * @param target 本次请求的实际上游地址。
 * @return 同步账单身份后的正文，原生 billing 字符串仅在可验证并改写时转为单个文本块。
 */
func syncAnthropicOAuthBillingIdentity(body []byte, userAgent string, incoming http.Header, nativeCaller bool, target *url.URL) []byte {
	version := anthropicUserAgentVersion(http.Header{"User-Agent": {userAgent}})
	if version == "" {
		return body
	}
	var entrypoint string
	if nativeCaller {
		entrypoint, _ = anthropicUserAgentRequestParts(strings.TrimSpace(anthropicHeaderValue(incoming, "User-Agent")))
	}
	system := gjson.GetBytes(body, "system")
	if nativeCaller && system.Type == gjson.String {
		return syncAnthropicOAuthStringBillingIdentity(body, system.String(), version, entrypoint)
	}
	if !system.IsArray() {
		return body
	}
	firstUserText := anthropicFirstUserText(parseJSONBytesNoCopy(body).Get("messages"))
	blocks := system.Array()
	hasBilling := false
	for index, block := range blocks {
		field := block.Get("text")
		if field.Type != gjson.String || !strings.HasPrefix(field.String(), "x-anthropic-billing-header") {
			continue
		}
		hasBilling = true
		fingerprint := anthropicBillingFingerprint(firstUserText, version)
		updated := anthropicBillingFingerprintPattern.ReplaceAllString(field.String(), "cc_version="+version+"."+fingerprint)
		updated = anthropicBillingVersionPattern.ReplaceAllString(updated, "cc_version="+version)
		updated = syncAnthropicBillingEntrypoint(updated, entrypoint)
		if updated != field.String() {
			if rewritten, err := sjson.SetBytes(body, "system."+strconv.Itoa(index)+".text", updated); err == nil {
				body = rewritten
			}
		}
	}
	if hasBilling || !nativeCaller || !isOfficialAnthropicURL(target) || !isAnthropicMessagesRequest(protocol.Anthropic, target.Path) {
		return body
	}
	// 后台分类请求关闭归因后只剩任务指令，官方 OAuth 会返回无额度头的 429。
	if len(blocks) == 0 || anthropicTextBlock(blocks[0]) == anthropicClaudeCodeIdentityPrompt {
		return body
	}
	billing := syncAnthropicBillingEntrypoint(anthropicBillingHeader(firstUserText, version), entrypoint)
	return setJSONRaw(body, "system", "["+anthropicTextBlockRaw(billing, "")+","+system.Raw[1:])
}

/**
 * @brief 入口变更时同步已有来源标签，同一入口保留原始来源。
 * @param billing 现有 Claude Code 账单文本。
 * @param entrypoint 已确认的原生 UA 入口，空值保留原账单。
 * @return 仅调整已存在的入口和来源字段后的文本。
 */
func syncAnthropicBillingEntrypoint(billing, entrypoint string) string {
	if entrypoint == "" {
		return billing
	}
	current := anthropicBillingTag(billing, "cc_entrypoint")
	if current == "" || current == entrypoint {
		return billing
	}
	billing = strings.Replace(billing, "cc_entrypoint="+current, "cc_entrypoint="+entrypoint, 1)
	if origin := anthropicBillingTag(billing, "cc_turn_origin"); origin != "" {
		target := "human"
		switch strings.ToLower(entrypoint) {
		case "sdk-cli", "sdk-ts", "sdk-py":
			target = "sdk"
		}
		billing = strings.Replace(billing, "cc_turn_origin="+origin, "cc_turn_origin="+target, 1)
	}
	return billing
}

/**
 * @brief 按原生指纹验证字符串 billing，改写时转为 CCH 签名器可读取的单个文本块。
 * @param body 账单所属请求正文，使用首条 user 消息采样。
 * @param billing 原始字符串形式的 system。
 * @param version 本次出站 Claude Code 软件版本。
 * @param entrypoint 已确认的原生入口。
 * @return 只有可复算且需要切换版本或入口时才改写，否则返回原正文。
 */
func syncAnthropicOAuthStringBillingIdentity(body []byte, billing, version, entrypoint string) []byte {
	if !strings.HasPrefix(billing, "x-anthropic-billing-header:") {
		return body
	}
	match := anthropicStringBillingFingerprintPattern.FindStringSubmatchIndex(billing)
	if match == nil {
		return body
	}
	clientVersion := billing[match[2]:match[3]]
	content := gjson.GetBytes(body, `messages.#(role=="user").content`)
	text := jsonStringValue(content)
	if content.IsArray() {
		for _, block := range content.Array() {
			if block.Get("type").String() != "text" {
				continue
			}
			if candidate := jsonStringValue(block.Get("text")); !claudeCodeInjectedContext(candidate) {
				text = candidate
				break
			}
		}
	}
	if billing[match[4]:match[5]] != anthropicBillingFingerprint(text, clientVersion) {
		return body
	}
	updated := billing
	if clientVersion != version {
		updated = billing[:match[2]] + version + "." + anthropicBillingFingerprint(text, version) + billing[match[5]:]
	}
	updated = syncAnthropicBillingEntrypoint(updated, entrypoint)
	if updated == billing {
		return body
	}
	return setJSONRaw(body, "system", "["+anthropicTextBlockRaw(updated, "")+"]")
}

func anthropicUserAgentVersion(headers http.Header) string {
	matches := anthropicClaudeCLIUserAgentPattern.FindStringSubmatch(
		strings.TrimSpace(anthropicHeaderValue(headers, "User-Agent")),
	)
	if len(matches) > 1 {
		return matches[1]
	}
	return ""
}

func anthropicCLIVersionGTE(version, min string) bool {
	v, vok := parseAnthropicCLIVersion(version)
	m, mok := parseAnthropicCLIVersion(min)
	if !vok || !mok {
		return false
	}
	for i := range 3 {
		if v[i] != m[i] {
			return v[i] > m[i]
		}
	}
	return true
}

func parseAnthropicCLIVersion(version string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(strings.TrimSpace(version), ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, part := range parts {
		for _, digit := range part {
			if digit < '0' || digit > '9' {
				return out, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// anthropicClientVersion keeps a current Claude Code version on the wire.
// Callers older than anthropicCLIVersion are raised to the pin so Anthropic
// does not 400 new models; newer official CLIs keep their real version.
func anthropicClientVersion(headers http.Header) string {
	floor := anthropicCLIVersion
	if version := anthropicUserAgentVersion(headers); version != "" &&
		anthropicCLIVersionGTE(version, floor) {
		return version
	}
	return floor
}

// Software fingerprints are selected per request; only the account platform is persisted.
type anthropicOAuthFingerprint = anthropicauth.Fingerprint

// 用户提供的 Claude Code 2.1.314 原生请求抓包（2026-10-30）：软件版本必须整组更新。
const (
	anthropicStainlessPackageVersion = "0.128.0"
	anthropicStainlessRuntimeVersion = "v26.12.1"
)

func defaultAnthropicOAuthFingerprint() anthropicOAuthFingerprint {
	return anthropicOAuthFingerprint{
		UserAgent:               "claude-cli/" + anthropicCLIVersion + " (external, cli)",
		StainlessLang:           "js",
		StainlessPackageVersion: anthropicStainlessPackageVersion,
		StainlessOS:             "MacOS",
		StainlessArch:           "arm64",
		StainlessRuntime:        "node",
		StainlessRuntimeVersion: anthropicStainlessRuntimeVersion,
	}
}

// anthropicOAuthPlatform is the only account-scoped part of the header fingerprint.
type anthropicOAuthPlatform struct {
	OS   string
	Arch string
}

/**
 * @brief 选择完整原生软件组合；回退基线时保留本次 UA 入口与请求扩展。
 * @param incoming 已确认原生调用方的原始软件头，模拟调用方传空头。
 * @return 本次请求的软件指纹，不从调用方学习账号持久平台。
 */
func anthropicRequestFingerprint(incoming http.Header) anthropicOAuthFingerprint {
	fp := defaultAnthropicOAuthFingerprint()
	ua := strings.TrimSpace(anthropicHeaderValue(incoming, "User-Agent"))
	entrypoint, fields := anthropicUserAgentRequestParts(ua)
	if entrypoint != "" {
		fp.UserAgent = "claude-cli/" + anthropicCLIVersion + " (external, " + entrypoint + ")"
	}
	if len(fields) != 0 {
		fp.UserAgent = strings.TrimSuffix(fp.UserAgent, ")") + ", " + strings.Join(fields, ", ") + ")"
	}
	if !anthropicAcceptableFingerprintUserAgent(ua) {
		return fp
	}
	pkg := strings.TrimSpace(anthropicHeaderValue(incoming, "X-Stainless-Package-Version"))
	runtimeVersion := strings.TrimSpace(anthropicHeaderValue(incoming, "X-Stainless-Runtime-Version"))
	if _, ok := parseAnthropicCLIVersion(pkg); !ok {
		return fp
	}
	nodeVersion, ok := strings.CutPrefix(runtimeVersion, "v")
	if !ok {
		return fp
	}
	if _, ok := parseAnthropicCLIVersion(nodeVersion); !ok ||
		anthropicHeaderValue(incoming, "X-Stainless-Lang") != "js" ||
		anthropicHeaderValue(incoming, "X-Stainless-Runtime") != "node" {
		return fp
	}
	fp.UserAgent = ua
	fp.StainlessPackageVersion = pkg
	fp.StainlessRuntimeVersion = runtimeVersion
	return fp
}

/**
 * @brief 从原生 UA 提取当前请求的入口与扩展，排除 agent-sdk 软件身份。
 * @param userAgent 已确认原生调用方的 UA；版本可以低于内置基线。
 * @return 合法入口名；UA 结构无效时返回空字符串。
 * @return 合法扩展的原始字段；扩展结构无效时返回 nil。
 */
func anthropicUserAgentRequestParts(userAgent string) (string, []string) {
	if len(userAgent) > 256 || !anthropicFingerprintUserAgentPattern.MatchString(userAgent) {
		return "", nil
	}
	_, comment, ok := strings.Cut(userAgent, "(")
	if !ok || !strings.HasSuffix(comment, ")") {
		return "", nil
	}
	fields := strings.Split(strings.TrimSuffix(comment, ")"), ",")
	if len(fields) < 2 || !strings.EqualFold(strings.TrimSpace(fields[0]), "external") {
		return "", nil
	}
	entrypoint := strings.TrimSpace(fields[1])
	if entrypoint == "" {
		return "", nil
	}
	var requestFields []string
	for _, raw := range fields[2:] {
		field := strings.TrimSpace(raw)
		if !anthropicUserAgentRequestFieldPattern.MatchString(field) {
			return "", nil
		}
		name, _, _ := strings.Cut(field, "/")
		if !strings.EqualFold(name, "agent-sdk") {
			requestFields = append(requestFields, field)
		}
	}
	if !httpguts.ValidHeaderFieldName(entrypoint) {
		entrypoint = ""
	}
	return entrypoint, requestFields
}

func anthropicOAuthFingerprintKey(cfg *model.Config) string {
	if cfg == nil {
		return ""
	}
	identity := ""
	if credential := anthropicCredentialForWire(cfg, ""); credential != nil {
		identity = anthropicOAuthIdentitySeed(credential)
	}
	if identity == "" {
		identity = strings.TrimSpace(cfg.Name)
	}
	return strconv.FormatInt(cfg.ID, 10) + "\x00" + identity
}

/**
 * @brief 判断原生 UA 的软件版本能否原样出站。
 * @param userAgent 已确认原生调用方的 UA。
 * @return 与内置基线同主版本且不低于官方 stable 通道版本时为 true；结构无效时为 false。
 */
func anthropicAcceptableFingerprintUserAgent(userAgent string) bool {
	userAgent = strings.TrimSpace(userAgent)
	if userAgent == "" || len(userAgent) > 256 {
		return false
	}
	matches := anthropicFingerprintUserAgentPattern.FindStringSubmatch(userAgent)
	if len(matches) != 4 {
		return false
	}
	version, ok := parseAnthropicCLIVersion(matches[2])
	baseline, _ := parseAnthropicCLIVersion(anthropicCLIVersion)
	return ok && version[0] == baseline[0] && anthropicCLIVersionGTE(matches[2], anthropicNativeCLIMinVersion)
}

// getAnthropicOAuthFingerprint combines this request's software tuple with the
// account's durable platform. Historical software fields are never candidates.
func (s *Server) getAnthropicOAuthFingerprint(ctx context.Context, cfg *model.Config, incoming http.Header) *anthropicOAuthFingerprint {
	fp := anthropicRequestFingerprint(incoming)
	if !cfg.UsesAnthropicOAuth() {
		return &fp
	}
	key := anthropicOAuthFingerprintKey(cfg)
	s.anthropicOAuthFingerprintMu.Lock()
	if s.anthropicOAuthFingerprints == nil {
		s.anthropicOAuthFingerprints = make(map[string]anthropicOAuthPlatform)
	}
	if s.anthropicOAuthFingerprintDirty == nil {
		s.anthropicOAuthFingerprintDirty = make(map[string]bool)
	}
	if s.anthropicOAuthFingerprintSaving == nil {
		s.anthropicOAuthFingerprintSaving = make(map[string]bool)
	}
	if s.anthropicOAuthFingerprintRetryAt == nil {
		s.anthropicOAuthFingerprintRetryAt = make(map[string]time.Time)
	}
	platform, exists := s.anthropicOAuthFingerprints[key]
	if !exists {
		if credential := anthropicCredentialForWire(cfg, ""); credential != nil && credential.Fingerprint != nil {
			platform = anthropicOAuthPlatform{OS: credential.Fingerprint.StainlessOS, Arch: credential.Fingerprint.StainlessArch}
		}
	}
	incomplete := platform.OS == "" || platform.Arch == ""
	if platform.OS == "" {
		platform.OS = fp.StainlessOS
	}
	if platform.Arch == "" {
		platform.Arch = fp.StainlessArch
	}
	s.anthropicOAuthFingerprints[key] = platform
	if incomplete {
		s.anthropicOAuthFingerprintDirty[key] = true
	}
	save := s.anthropicOAuthFingerprintDirty[key] && !s.anthropicOAuthFingerprintSaving[key] &&
		!time.Now().Before(s.anthropicOAuthFingerprintRetryAt[key])
	if save {
		s.anthropicOAuthFingerprintSaving[key] = true
	}
	s.anthropicOAuthFingerprintMu.Unlock()

	if save {
		persisted, err := s.persistAnthropicOAuthPlatform(ctx, cfg, platform)
		s.anthropicOAuthFingerprintMu.Lock()
		delete(s.anthropicOAuthFingerprintSaving, key)
		if err != nil {
			s.anthropicOAuthFingerprintRetryAt[key] = time.Now().Add(time.Minute)
		} else {
			platform = persisted
			s.anthropicOAuthFingerprints[key] = platform
			delete(s.anthropicOAuthFingerprintDirty, key)
			delete(s.anthropicOAuthFingerprintRetryAt, key)
		}
		s.anthropicOAuthFingerprintMu.Unlock()
		if err != nil {
			log.Printf("[WARN] persist Anthropic OAuth platform for channel %d: %v", cfg.ID, err)
		}
	}
	fp.StainlessOS, fp.StainlessArch = platform.OS, platform.Arch
	return &fp
}

func (s *Server) persistAnthropicOAuthPlatform(ctx context.Context, cfg *model.Config, proposed anthropicOAuthPlatform) (anthropicOAuthPlatform, error) {
	if cfg.ID <= 0 || cfg.OAuthCredential == "" {
		return proposed, nil
	}
	currentCfg := cfg
	for range 3 {
		if err := ctx.Err(); err != nil {
			return proposed, err
		}
		credential, err := anthropicauth.ParseCredential([]byte(currentCfg.OAuthCredential))
		if err != nil {
			return proposed, err
		}
		if credential.Fingerprint == nil {
			credential.Fingerprint = &anthropicOAuthFingerprint{}
		}
		// A concurrent initializer wins. Preserve legacy software fields without
		// interpreting or rewriting them when filling a missing platform field.
		stored := credential.Fingerprint
		if stored.StainlessOS != "" && stored.StainlessArch != "" {
			return anthropicOAuthPlatform{OS: stored.StainlessOS, Arch: stored.StainlessArch}, nil
		}
		if stored.StainlessOS == "" {
			stored.StainlessOS = proposed.OS
		}
		if stored.StainlessArch == "" {
			stored.StainlessArch = proposed.Arch
		}
		chosen := anthropicOAuthPlatform{OS: stored.StainlessOS, Arch: stored.StainlessArch}
		payload, err := credential.JSON()
		if err != nil {
			return proposed, err
		}
		updated, err := s.store.CompareAndSwapOAuthCredential(ctx, currentCfg.ID, model.AuthTypeAnthropicOAuth, currentCfg.OAuthCredential, payload)
		if err != nil {
			return proposed, err
		}
		if updated {
			s.InvalidateChannelListCache()
			return chosen, nil
		}
		currentCfg, err = s.store.GetConfig(ctx, cfg.ID)
		if err != nil {
			return proposed, err
		}
		if !currentCfg.UsesAnthropicOAuth() {
			return proposed, errors.New("anthropic OAuth channel changed while saving platform")
		}
		if anthropicOAuthFingerprintKey(currentCfg) != anthropicOAuthFingerprintKey(cfg) {
			return proposed, errors.New("anthropic OAuth account changed while saving platform")
		}
	}
	return proposed, errors.New("anthropic OAuth credential changed during platform save")
}

func applyAnthropicOAuthFingerprint(req *http.Request, fingerprint *anthropicOAuthFingerprint) {
	if req == nil {
		return
	}
	if fingerprint == nil {
		fallback := defaultAnthropicOAuthFingerprint()
		fingerprint = &fallback
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"User-Agent", fingerprint.UserAgent},
		{"X-Stainless-Lang", fingerprint.StainlessLang},
		{"X-Stainless-Package-Version", fingerprint.StainlessPackageVersion},
		{"X-Stainless-OS", fingerprint.StainlessOS},
		{"X-Stainless-Arch", fingerprint.StainlessArch},
		{"X-Stainless-Runtime", fingerprint.StainlessRuntime},
		{"X-Stainless-Runtime-Version", fingerprint.StainlessRuntimeVersion},
	} {
		if strings.TrimSpace(field.value) != "" {
			setRawHeader(req.Header, field.name, field.value)
		}
	}
}

func injectAnthropicOAuthHeadersWithFingerprint(
	req *http.Request,
	accessToken string,
	body []byte,
	callerOwnsWire bool,
	fingerprint *anthropicOAuthFingerprint,
	incomingHeaders ...http.Header,
) {
	if req == nil {
		return
	}
	incoming := anthropicIncomingHeaders(req, incomingHeaders)
	if callerOwnsWire {
		applyAnthropicNativeHeaders(req, incoming)
		applyAnthropicNativeOAuthDefaults(req, body, fingerprint)
		setRawHeader(req.Header, "Anthropic-Beta", anthropicNativeOAuthCredentialBetas(
			normalizedAnthropicBetaHeader(req.Header), normalizedAnthropicBetaHeader(incoming), incoming, body, isOfficialAnthropicURL(req.URL),
		))
		applyAnthropicFirstPartyTransportHeaders(req)
		setRawHeader(req.Header, "Authorization", "Bearer "+strings.TrimSpace(accessToken))
		return
	}
	for name := range req.Header {
		delete(req.Header, name)
	}
	setRawHeader(req.Header, "Authorization", "Bearer "+strings.TrimSpace(accessToken))
	clientVersion := anthropicBillingVersion(body)
	if clientVersion == "" {
		clientVersion = anthropicCLIVersion
	}
	applyAnthropicClaudeCodeHeaders(req, anthropicClaudeCodeMimicBetas(body, true), anthropicSessionIDFromBody(body), clientVersion)
	applyAnthropicOAuthFingerprint(req, fingerprint)
}

// injectAnthropicAPIKeyHeaders 为 API Key 渠道重建 Claude Code CLI 请求头。
// CLI 能力头与 OAuth 共用，认证头走 applyAnthropicAPIKeyAuth；body 的 CCH 已在最终化边界排除。
func injectAnthropicAPIKeyHeaders(
	req *http.Request,
	cfg *model.Config,
	apiKey string,
	body []byte,
	callerOwnsWire bool,
	incomingHeaders ...http.Header,
) {
	if req == nil {
		return
	}
	incoming := anthropicIncomingHeaders(req, incomingHeaders)
	if callerOwnsWire {
		applyAnthropicNativeHeaders(req, incoming)
		applyAnthropicFirstPartyTransportHeaders(req)
		applyAnthropicAPIKeyAuth(req, apiKey)
		return
	}
	for name := range req.Header {
		delete(req.Header, name)
	}
	applyAnthropicAPIKeyAuth(req, apiKey)
	applyAnthropicClaudeCodeHeaders(
		req, anthropicClaudeCodeMimicBetas(body, false), resolveAnthropicSessionID(body, cfg, apiKey, incoming),
		anthropicClientVersion(incoming),
	)
}

/**
 * @brief 按凭证类型重建计数请求头，只透传原生调用方声明的第一方请求类别。
 * @param req 待写入请求头的上游请求。
 * @param cfg 目标渠道，nil 时使用 API Key。
 * @param apiKey 当前认证凭证。
 * @param body 已处理的计数请求正文。
 * @param callerOwnsWire 调用方是否持有原生请求格式。
 * @param fingerprint OAuth 请求的软件组合，nil 时采用内置基线。
 * @param incoming 原始请求头。
 */
func injectAnthropicCountTokensHeadersWithFingerprint(req *http.Request, cfg *model.Config, apiKey string, body []byte, callerOwnsWire bool, fingerprint *anthropicOAuthFingerprint, incoming http.Header) {
	if cfg != nil && cfg.UsesAnthropicOAuth() {
		if callerOwnsWire {
			applyAnthropicNativeHeaders(req, incoming)
			if normalizedAnthropicBetaHeader(incoming) == "" {
				setRawHeader(req.Header, "Anthropic-Beta", "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14")
			}
			applyAnthropicNativeOAuthDefaults(req, body, fingerprint)
			setAnthropic1PRequestClass(req, anthropicHeaderValue(incoming, "X-Claude-1P-Request-Class"))
			applyAnthropicFirstPartyTransportHeaders(req)
			betas := normalizedAnthropicBetaHeader(req.Header)
			setRawHeader(req.Header, "Anthropic-Beta", appendAnthropicBeta(betas, "token-counting-2024-11-01"))
		} else {
			for name := range req.Header {
				delete(req.Header, name)
			}
			betas := anthropicClaudeCodeMimicBetas(body, true)
			for beta := range strings.SplitSeq(normalizedAnthropicBetaHeader(incoming), ",") {
				betas = appendAnthropicBeta(betas, beta)
			}
			applyAnthropicClaudeCodeHeaders(req, appendAnthropicBeta(betas, "token-counting-2024-11-01"),
				"", anthropicCLIVersion)
			applyAnthropicOAuthFingerprint(req, fingerprint)
		}
		setRawHeader(req.Header, "Authorization", "Bearer "+strings.TrimSpace(apiKey))
		return
	}
	applyAnthropicNativeHeaders(req, incoming)
	if callerOwnsWire {
		setAnthropic1PRequestClass(req, anthropicHeaderValue(incoming, "X-Claude-1P-Request-Class"))
	}
	if anthropicHeaderValue(req.Header, "Content-Type") == "" {
		setRawHeader(req.Header, "Content-Type", "application/json")
	}
	if anthropicHeaderValue(req.Header, "Anthropic-Version") == "" {
		setRawHeader(req.Header, "Anthropic-Version", "2023-06-01")
	}
	applyAnthropicAPIKeyAuth(req, apiKey)
}

func appendAnthropicBeta(betas, token string) string {
	token = strings.TrimSpace(token)
	if token == "" || slices.Contains(strings.Split(betas, ","), token) {
		return betas
	}
	if betas == "" {
		return token
	}
	return betas + "," + token
}

func anthropicIncomingHeaders(req *http.Request, override []http.Header) http.Header {
	if len(override) > 0 && override[0] != nil {
		return override[0]
	}
	return req.Header.Clone()
}

type anthropicCallerWire struct {
	haikuHelper      anthropicHaikuHelperShape
	nativeClaudeCode bool
}

func (wire anthropicCallerWire) ownsWire() bool {
	return wire.haikuHelper != anthropicHaikuHelperNone || wire.nativeClaudeCode
}

/**
 * @brief 在应用渠道规则前识别原生身份和辅助请求。
 * @param body 调用方原始正文。
 * @param incoming 调用方请求头。
 * @return 未确认原生身份时返回零值。
 */
func classifyAnthropicCallerWire(body []byte, incoming http.Header) anthropicCallerWire {
	if !isAnthropicJSONObject(body) {
		return anthropicCallerWire{}
	}
	if !isNativeAnthropicClaudeCodeRequest(body, incoming) {
		return anthropicCallerWire{}
	}
	return anthropicCallerWire{haikuHelper: nativeAnthropicHaikuHelperShape(body, incoming), nativeClaudeCode: true}
}

/**
 * @brief 代理与管理测试共用调用方身份判定，原生计数请求可省略账单和用户身份。
 * @param body 调用方原始正文。
 * @param incoming 调用方请求头。
 * @param upstreamProtocol 上游协议。
 * @param requestPath 目标请求路径。
 * @param callerBodyIsAnthropic 调用方是否直接使用 Anthropic 协议。
 * @return 原生身份和辅助请求类型，未确认时为零值。
 */
func classifyAnthropicRequestCallerWire(
	body []byte,
	incoming http.Header,
	upstreamProtocol protocol.Protocol,
	requestPath string,
	callerBodyIsAnthropic bool,
) anthropicCallerWire {
	wire := classifyAnthropicCallerWire(body, incoming)
	if !wire.nativeClaudeCode && callerBodyIsAnthropic && isAnthropicCountTokensRequest(upstreamProtocol, requestPath) {
		ua := anthropicHeaderValue(incoming, "User-Agent")
		wire.nativeClaudeCode = validAnthropicClaudeCLIUserAgent(ua) && anthropicEntrypointMatches(anthropicMetadataUserID(body), ua)
	}
	return wire
}

// anthropicAPIKeyAuthorizationAllowed 判断 x-api-key 之外能否再带 Bearer。第一方
// API 只认 x-api-key，多带一个 Authorization 会被拒；第三方网关两种形态都可能认，
// 都给才不挑上游。策略与写法分离：通用转发路径用 canonical 头，Claude Code 指纹
// 路径用 raw 头，两边共用这一条判定。
func anthropicAPIKeyAuthorizationAllowed(target *url.URL) bool {
	return !isOfficialAnthropicURL(target)
}

// applyAnthropicAPIKeyAuth 以 Claude Code CLI 的 raw 头形态重建 API Key 认证头。
func applyAnthropicAPIKeyAuth(req *http.Request, apiKey string) {
	apiKey = strings.TrimSpace(apiKey)
	setRawHeader(req.Header, "x-api-key", apiKey)
	if !anthropicAPIKeyAuthorizationAllowed(req.URL) {
		deleteRawHeader(req.Header, "Authorization")
		return
	}
	setRawHeader(req.Header, "Authorization", "Bearer "+apiKey)
}

/**
 * @brief 仅 Claude Code 2.1.345 起的 2.1 系列发送第一方请求类别。
 * @param req 已选择出站软件版本的请求。
 * @param class 原生调用方的类别或主请求默认值，空值不发送。
 */
func setAnthropic1PRequestClass(req *http.Request, class string) {
	if class == "" {
		return
	}
	version, ok := parseAnthropicCLIVersion(anthropicUserAgentVersion(req.Header))
	if ok && version[0] == 2 && version[1] == 1 && version[2] >= 345 {
		setRawHeader(req.Header, "x-claude-1p-request-class", class)
	}
}

func applyAnthropicNativeHeaders(req *http.Request, incoming http.Header) {
	for name := range req.Header {
		delete(req.Header, name)
	}
	for _, name := range []string{
		"Accept", "Accept-Encoding", "Accept-Language", "Content-Type", "Sec-Fetch-Mode", "User-Agent", "X-App", "Anthropic-Beta", "Anthropic-Version",
		"Anthropic-Dangerous-Direct-Browser-Access", "X-Claude-Code-Session-Id", "X-Client-Request-Id",
		"X-Stainless-Async", "X-Stainless-Lang", "X-Stainless-Runtime", "X-Stainless-Package-Version",
		"X-Stainless-Runtime-Version", "X-Stainless-OS", "X-Stainless-Arch", "X-Stainless-Retry-Count", "X-Stainless-Timeout",
		"X-Stainless-Helper-Method",
	} {
		if value := anthropicHeaderValue(incoming, name); value != "" {
			setRawHeader(req.Header, name, value)
		}
	}
	// Claude Code 的 agent/subagent、remote、请求类别与压缩标记都在这些前缀下；
	// 丢掉它们，上游就分不清 subagent 与压缩请求。
	for name, values := range incoming {
		lower := strings.ToLower(name)
		passthrough := strings.HasPrefix(lower, "x-claude-code-") || strings.HasPrefix(lower, "x-claude-remote-") ||
			lower == "x-client-app" || lower == "x-anthropic-additional-protection"
		if !passthrough || len(values) == 0 || strings.TrimSpace(values[0]) == "" {
			continue
		}
		if anthropicHeaderValue(req.Header, name) == "" {
			setRawHeader(req.Header, name, strings.TrimSpace(values[0]))
		}
	}
}

// applyAnthropicFirstPartyTransportHeaders 补齐原生客户端直连第一方时才会发的传输头：
// Claude Code 只对第一方 base URL 生成 x-client-request-id，经网关转发时自然缺失。
func applyAnthropicFirstPartyTransportHeaders(req *http.Request) {
	if !isOfficialAnthropicURL(req.URL) {
		return
	}
	if anthropicHeaderValue(req.Header, "X-Client-Request-Id") == "" {
		setRawHeader(req.Header, "x-client-request-id", uuid.NewString())
	}
	setRawHeader(req.Header, "Connection", "keep-alive")
}

/**
 * @brief 补齐 Claude Code 直连 Messages 的请求类别、提示 ID 和首方 beta。
 * @param req 目标和基础 Claude Code 头已确定的出站请求。
 * @param body 已最终化的 Anthropic Messages 正文。
 * @param incoming 调用方的入站头，仅对确认的原生调用方读取身份。
 * @param callerWire 改写前判定的调用方 wire。
 * @note 先于渠道 HeaderRules 执行。自定义网关、探针和标题 helper 沿用各自的头。
 */
func applyAnthropicFirstPartyMessagesProfile(req *http.Request, body []byte, incoming http.Header, callerWire anthropicCallerWire) {
	if callerWire.nativeClaudeCode {
		setAnthropic1PRequestClass(req, anthropicHeaderValue(incoming, "X-Claude-1P-Request-Class"))
	}
	if !isOfficialAnthropicURL(req.URL) {
		return
	}
	inline := !callerWire.nativeClaudeCode && hasAnthropicInlineTools(body)
	if gjson.GetBytes(body, "max_tokens").Int() == 1 || anthropicIsTitleHelperRequest(body) || callerWire.haikuHelper != anthropicHaikuHelperNone {
		if inline {
			injectAnthropicBetaFlag(req, anthropicToolChangesBeta)
			injectAnthropicBetaFlag(req, anthropicInlineToolsBeta)
		}
		return
	}
	subagent := callerWire.nativeClaudeCode && anthropicIsSubagentRequest(incoming, body)
	if !subagent {
		if anthropicHeaderValue(req.Header, "X-Claude-Code-Request-Class") == "" {
			setRawHeader(req.Header, "x-claude-code-request-class", "main")
		}
		if anthropicHeaderValue(req.Header, "X-Claude-1P-Request-Class") == "" {
			setAnthropic1PRequestClass(req, "main")
		}
	}
	system := gjson.GetBytes(body, "system")
	billing := anthropicFirstSystemBlockText(system)
	if system.Type == gjson.String {
		billing = system.String()
	}
	if promptID := anthropicBillingTag(billing, "cc_prompt_id"); uuid.Validate(promptID) == nil {
		setRawHeader(req.Header, "x-claude-code-prompt-id", promptID)
	} else if anthropicHeaderValue(req.Header, "X-Claude-Code-Prompt-Id") == "" {
		setRawHeader(req.Header, "x-claude-code-prompt-id", uuid.NewString())
	}
	if anthropicHeaderValue(req.Header, "X-Claude-Code-Sandy-Plover") == "" {
		setRawHeader(req.Header, "x-claude-code-sandy-plover", "[]")
	}

	var betas []string
	if existing := normalizedAnthropicBetaHeader(req.Header); existing != "" {
		betas = strings.Split(existing, ",")
	}
	modelName := anthropicCanonicalModelName(jsonStringValue(gjson.GetBytes(body, "model")))
	progress := anthropicModelPreservesThinking(modelName) || anthropicModelMatchesFamily(modelName, "claude-sonnet-5")
	tokens := []string{"tool-provenance-2026-10-26"}
	if inline {
		tokens = append(tokens, anthropicToolChangesBeta, anthropicInlineToolsBeta)
	}
	if callerWire.nativeClaudeCode {
		tokens = append(tokens, "prompt-caching-scope-2026-01-05")
		if !cliproxyutil.IsClaudeLegacySystemReminderModel(modelName) &&
			(progress || slices.ContainsFunc(parseJSONBytesNoCopy(body).Get("messages").Array(), func(message gjson.Result) bool {
				return message.Get("clear_at").Exists()
			})) {
			tokens = append(tokens, "mid-conversation-system-clear-at-2026-08-21")
		}
		if gjson.GetBytes(body, "diagnostics").IsObject() {
			tokens = append(tokens, "cache-diagnosis-2026-04-07")
		}
	}
	if gjson.GetBytes(body, "thinking.block_binding").Exists() ||
		(progress && jsonStringValue(gjson.GetBytes(body, "thinking.type")) != "disabled") {
		tokens = append(tokens, "thinking-binding-controls-2026-08-01")
	}
	for _, token := range tokens {
		betas = insertAnthropicFirstPartyBeta(betas, token)
	}
	setRawHeader(req.Header, "Anthropic-Beta", strings.Join(betas, ","))
}

/**
 * @brief 从第一个 billing block 获取指定字段，普通系统提示不参与。
 * @param text 第一个系统文本块或 system 字符串。
 * @param name 所需 billing 字段名。
 * @return 字段值；缺少 billing block 或字段时为空。
 */
func anthropicBillingTag(text, name string) string {
	fields, ok := strings.CutPrefix(text, "x-anthropic-billing-header:")
	if ok {
		for field := range strings.SplitSeq(fields, ";") {
			key, value, _ := strings.Cut(strings.TrimSpace(field), "=")
			if key == name {
				return value
			}
		}
	}
	return ""
}

/**
 * @brief 按首方相对顺序插入缺失的 beta，同时保留原有声明的相对顺序。
 * @param betas 已声明的 beta 集合及顺序。
 * @param token 需要补回的首方 beta，必须出现在固定顺序表中。
 * @return 已包含该 beta 的集合及顺序。
 */
func insertAnthropicFirstPartyBeta(betas []string, token string) []string {
	if slices.Contains(betas, token) {
		return betas
	}
	order := [...]string{
		"claude-code-20250219", "oauth-2025-04-20", "context-1m-2025-08-07", "interleaved-thinking-2025-05-14",
		"redact-thinking-2026-02-12", "context-management-2025-06-27", "prompt-caching-scope-2026-01-05",
		"mid-conversation-system-2026-04-07", "per-turn-control-2026-07-01", "timing-2026-09-09",
		anthropicToolChangesBeta, anthropicInlineToolsBeta,
		"tool-provenance-2026-10-26", "thinking-token-count-2026-05-13", "advanced-tool-use-2025-11-20",
		"mid-conversation-system-clear-at-2026-08-21", "effort-2025-11-24", "thinking-binding-controls-2026-08-01",
		"thinking-display-updates-2026-08-18", "fast-mode-2026-02-01", "extended-cache-ttl-2025-04-11",
		"cache-diagnosis-2026-04-07", "message-threads-2026-08-12",
	}
	index := slices.Index(order[:], token)
	for prev := index - 1; prev >= 0; prev-- {
		if pos := slices.Index(betas, order[prev]); pos >= 0 {
			return slices.Insert(betas, pos+1, token)
		}
	}
	for _, next := range order[index+1:] {
		if pos := slices.Index(betas, next); pos >= 0 {
			return slices.Insert(betas, pos, token)
		}
	}
	return append(betas, token)
}

const (
	anthropicGzipRequestMinVersion = "2.1.300"
	// anthropicGzipRequestMinChars 是官方 api 场景的门槛，按 JS 字符串长度（UTF-16 码元）计。
	anthropicGzipRequestMinChars = 4096
)

// compressAnthropicFirstPartyBody 对齐 Claude Code 2.1.300+ 的请求体 gzip
// （CLAUDE_CODE_GZIP_REQUEST_BODIES）：只对直连 api.anthropic.com、不少于 4096 个 JS 字符
// 的请求体生效，压缩前追加 "\n" 与 0–256 个随机空格/Tab，Content-Encoding: gzip。
// 以出站 UA 的 claude-cli 版本门控，旧版本 UA 保持明文以免指纹自相矛盾。Bun fetch
// compress:"gzip" 的头字节（XFL=0、OS=255）与 compress/gzip 默认级别一致。
// 与 Codex zstd 相同，req 原位替换为压缩字节，调用方保留的明文 body 继续用于调试与重放。
func compressAnthropicFirstPartyBody(req *http.Request) error {
	if req == nil || req.Method != http.MethodPost || req.GetBody == nil ||
		anthropicHeaderValue(req.Header, "Content-Encoding") != "" || !isOfficialAnthropicURL(req.URL) ||
		!anthropicCLIVersionGTE(anthropicUserAgentVersion(req.Header), anthropicGzipRequestMinVersion) {
		return nil
	}
	reader, err := req.GetBody()
	if err != nil {
		return fmt.Errorf("read Anthropic request body for gzip: %w", err)
	}
	body, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil {
		return fmt.Errorf("read Anthropic request body for gzip: %w", err)
	}
	if jsStringLength(body) < anthropicGzipRequestMinChars {
		return nil
	}
	padding := make([]byte, 1+rand.IntN(257))
	padding[0] = '\n'
	for i := 1; i < len(padding); i++ {
		padding[i] = " \t"[rand.IntN(2)]
	}
	compressRequestBody(req, "gzip", append(body, padding...))
	return nil
}

// jsStringLength 返回 UTF-8 文本按 JS String.length（UTF-16 码元）计的长度。
func jsStringLength(body []byte) int {
	n := 0
	for _, r := range string(body) {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

/**
 * @brief 补回把网关当 API Key 上游的原生调用方未声明的 OAuth 缓存 beta。
 * @param betas 已补 OAuth 认证 beta 的出站列表。
 * @param callerBetas 客户端声明的原始 beta 列表。
 * @param incoming 客户端请求头。
 * @param body Anthropic 消息正文。
 * @param firstParty 是否直接发往官方 API。
 * @return 保留客户端探针、标题 helper 与子代理缓存策略的 beta 列表。
 */
func anthropicNativeOAuthCredentialBetas(betas, callerBetas string, incoming http.Header, body []byte, firstParty bool) string {
	if callerBetas == "" || slices.Contains(strings.Split(callerBetas, ","), "oauth-2025-04-20") {
		return betas
	}
	if gjson.GetBytes(body, "max_tokens").Int() == 1 || anthropicIsTitleHelperRequest(body) {
		return betas
	}
	if anthropicIsSubagentRequest(incoming, body) && !anthropicRequestHasCacheControl(body, anthropicCacheControlIsLongTTL) {
		return betas
	}
	if firstParty {
		return strings.Join(insertAnthropicFirstPartyBeta(strings.Split(betas, ","), "extended-cache-ttl-2025-04-11"), ",")
	}
	return appendAnthropicBeta(betas, "extended-cache-ttl-2025-04-11")
}

/**
 * @brief 判断调用方或正文是否标记为 Claude Code 子代理。
 * @param incoming 原生调用方的请求头，模拟请求传 nil。
 * @param body Anthropic 请求正文。
 * @return 存在子代理身份时为 true。
 */
func anthropicIsSubagentRequest(incoming http.Header, body []byte) bool {
	return anthropicHeaderValue(incoming, "X-Claude-Code-Agent-Id") != "" ||
		anthropicHeaderValue(incoming, "X-Claude-Code-Parent-Agent-Id") != "" ||
		strings.Contains(anthropicMetadataUserID(body), "parent_session_id") ||
		anthropicBillingTag(anthropicFirstSystemBlockText(gjson.GetBytes(body, "system")), "cc_is_subagent") == "true"
}

// anthropicIsTitleHelperRequest 识别 Claude Code 生成会话标题的结构化输出 helper。
func anthropicIsTitleHelperRequest(body []byte) bool {
	properties := gjson.GetBytes(body, "output_config.format.schema.properties")
	return properties.IsObject() && len(properties.Map()) == 1 && properties.Get("title").Exists()
}

// applyAnthropicNativeOAuthDefaults applies the selected request profile before
// filling the remaining required OAuth headers.
func applyAnthropicNativeOAuthDefaults(req *http.Request, body []byte, fingerprint *anthropicOAuthFingerprint) {
	// Software was selected from the original request as one tuple; platform
	// comes from the account, independently of the calling client.
	applyAnthropicOAuthFingerprint(req, fingerprint)
	for _, header := range [][2]string{
		{"Accept", "application/json"}, {"Content-Type", "application/json"},
		{"Anthropic-Version", "2023-06-01"}, {"X-App", "cli"},
		{"X-Stainless-Lang", "js"}, {"X-Stainless-Package-Version", anthropicStainlessPackageVersion},
		{"X-Stainless-OS", "Linux"}, {"X-Stainless-Arch", "arm64"},
		{"X-Stainless-Runtime", "node"}, {"X-Stainless-Runtime-Version", anthropicStainlessRuntimeVersion},
		{"X-Stainless-Retry-Count", "0"}, {"X-Stainless-Timeout", "600"},
		{"Anthropic-Dangerous-Direct-Browser-Access", "true"},
	} {
		if anthropicHeaderValue(req.Header, header[0]) == "" {
			setRawHeader(req.Header, header[0], header[1])
		}
	}
	betas := normalizedAnthropicBetaHeader(req.Header)
	if betas == "" {
		if strings.Contains(strings.ToLower(jsonStringValue(gjson.GetBytes(body, "model"))), "haiku") {
			betas = "oauth-2025-04-20,interleaved-thinking-2025-05-14"
		} else {
			betas = "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14,fine-grained-tool-streaming-2025-05-14"
		}
	} else if !slices.Contains(strings.Split(betas, ","), "oauth-2025-04-20") {
		parts := strings.Split(betas, ",")
		if index := slices.Index(parts, "claude-code-20250219"); index >= 0 {
			parts = slices.Insert(parts, index+1, "oauth-2025-04-20")
		} else {
			parts = append([]string{"oauth-2025-04-20"}, parts...)
		}
		betas = strings.Join(parts, ",")
	}
	setRawHeader(req.Header, "Anthropic-Beta", betas)
}

/**
 * @brief 按模拟请求的模型能力及实际字段组装 Claude Code beta。
 * @param body 已最终化的 Anthropic 请求正文。
 * @param oauth 是否使用 OAuth 凭据；API Key 不声明 OAuth beta。
 * @return 保持既有基线顺序并包含 per-turn、timing、thread 所需能力的 beta 列表。
 */
func anthropicClaudeCodeMimicBetas(body []byte, oauth bool) string {
	modelName := anthropicCanonicalModelName(jsonStringValue(gjson.GetBytes(body, "model")))
	var betas []string
	if !oauth && strings.Contains(modelName, "haiku") {
		betas = []string{"interleaved-thinking-2025-05-14"}
		if anthropicRequestHasCacheControl(body, func(cache gjson.Result) bool { return cache.Get("scope").Exists() }) {
			betas = append(betas, "prompt-caching-scope-2026-01-05")
		}
		if !cliproxyutil.IsClaudeLegacySystemReminderModel(modelName) {
			for _, message := range parseJSONBytesNoCopy(body).Get("messages").Array() {
				if strings.EqualFold(strings.TrimSpace(jsonStringValue(message.Get("role"))), "system") {
					betas = append(betas, "mid-conversation-system-2026-04-07")
					break
				}
			}
		}
		if gjson.GetBytes(body, "output_config.effort").Exists() {
			betas = append(betas, "effort-2025-11-24")
		}
		if gjson.GetBytes(body, "context_management").Exists() {
			betas = append(betas, "context-management-2025-06-27")
		}
		if anthropicModelPreservesThinking(modelName) || anthropicHasMessageOutputConfig(body) {
			betas = append(betas, "per-turn-control-2026-07-01")
		}
	} else {
		betas = []string{"claude-code-20250219"}
		if oauth {
			betas = append(betas, "oauth-2025-04-20")
		}
		// Claude 3 既没有 interleaved thinking，也不支持 tool search 的 tool_reference。
		claude3 := strings.HasPrefix(modelName, "claude-3-")
		if !claude3 {
			betas = append(betas, "interleaved-thinking-2025-05-14", "thinking-token-count-2026-05-13")
		}
		betas = append(betas, "context-management-2025-06-27", "prompt-caching-scope-2026-01-05")
		midConversation := !cliproxyutil.IsClaudeLegacySystemReminderModel(modelName)
		if midConversation {
			betas = append(betas, "mid-conversation-system-2026-04-07")
		}
		if anthropicModelPreservesThinking(modelName) || anthropicHasMessageOutputConfig(body) {
			betas = append(betas, "per-turn-control-2026-07-01")
		}
		if anthropicRequestUsesPerTurnTiming(body, modelName) {
			betas = append(betas, "timing-2026-09-09")
		}
		if !claude3 {
			betas = append(betas, "advanced-tool-use-2025-11-20")
		}
		if midConversation {
			betas = append(betas, "mid-conversation-system-clear-at-2026-08-21")
		}
		if anthropicModelSupportsEffort(modelName) || gjson.GetBytes(body, "output_config.effort").Exists() {
			betas = append(betas, "effort-2025-11-24")
		}
		if oauth {
			betas = append(betas, "thinking-binding-controls-2026-08-01")
		}
	}
	if !slices.Contains(betas, "thinking-binding-controls-2026-08-01") &&
		gjson.GetBytes(body, "thinking.block_binding").Exists() {
		betas = append(betas, "thinking-binding-controls-2026-08-01")
	}
	if strings.EqualFold(strings.TrimSpace(jsonStringValue(gjson.GetBytes(body, "thinking.display"))), "updates") {
		betas = append(betas, "thinking-display-updates-2026-08-18")
	}
	if strings.EqualFold(strings.TrimSpace(jsonStringValue(gjson.GetBytes(body, "speed"))), "fast") {
		betas = append(betas, "fast-mode-2026-02-01")
	}
	// OAuth 凭证默认 1h 窗口，官方总是声明；API Key 只在 body 实际用到 ttl 时声明。
	if oauth || anthropicRequestHasCacheControl(body, anthropicCacheControlHasTTL) {
		betas = append(betas, "extended-cache-ttl-2025-04-11")
	}
	if gjson.GetBytes(body, "diagnostics").IsObject() {
		betas = append(betas, "cache-diagnosis-2026-04-07")
	}
	if gjson.GetBytes(body, "thread").IsObject() {
		betas = append(betas, "message-threads-2026-08-12")
	}
	return strings.Join(betas, ",")
}

/**
 * @brief 匹配规范模型 ID 及其日期、上下文变体，不把相邻版本当成同一型号。
 * @param modelName 已去 provider 前缀并转小写的模型名。
 * @param families 本次能力对应的模型前缀。
 * @return 模型属于任一指定型号时为 true。
 */
func anthropicModelMatchesFamily(modelName string, families ...string) bool {
	for _, family := range families {
		if modelName == family || strings.HasPrefix(modelName, family+"-") || strings.HasPrefix(modelName, family+"[") {
			return true
		}
	}
	return false
}

/**
 * @brief 查询同时支持 preserved thinking 与 per-turn control 的模型集合。
 * @param modelName 已规范化的 Anthropic 模型名。
 * @return 模型采用签名前缀绑定时为 true。
 */
func anthropicModelPreservesThinking(modelName string) bool {
	return anthropicModelMatchesFamily(modelName, "claude-opus-5-5", "claude-sonnet-5-5",
		"claude-haiku-5-5", "claude-haiku-5.5", "claude-fable-5-1", "claude-fable-5.1",
		"claude-fable-5-2", "claude-fable-5.2", "claude-mythos-5-2", "claude-mythos-5.2",
		"claude-opus-5-6", "claude-opus-5.6", "claude-sonnet-5-6", "claude-sonnet-5.6")
}

/**
 * @brief 在归一化删除 disabled/off 之前判定是否允许补前缀绑定默认值。
 * @param body 已应用调用方与渠道规则的模拟请求正文。
 * @return 模型、思考模式与工具选择允许默认 drop_block 时为 true。
 */
func anthropicThinkingAllowsPreservedBinding(body []byte) bool {
	modelName := anthropicCanonicalModelName(jsonStringValue(gjson.GetBytes(body, "model")))
	if !anthropicModelPreservesThinking(modelName) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(jsonStringValue(gjson.GetBytes(body, "tool_choice.type")))) {
	case "any", "tool":
		return false
	}
	thinking := gjson.GetBytes(body, "thinking")
	if !thinking.Exists() {
		return true
	}
	if thinking.Get("block_binding.prefix_mismatch_behavior").Exists() {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(jsonStringValue(thinking.Get("type")))) {
	case "adaptive", "auto":
		return true
	case "enabled":
		return !anthropicModelMatchesFamily(modelName, "claude-sonnet-5-5", "claude-haiku-5-5", "claude-haiku-5.5")
	default:
		return false
	}
}

/**
 * @brief 对重塑前缀后仍保留的官方签名历史允许上游只丢弃绑定不匹配的块。
 * @param body 已通过模型、模式及显式策略门控并完成签名清理的模拟请求。
 * @return 有签名历史时补 adaptive/drop_block 的正文，否则原样返回。
 */
func applyAnthropicPreservedThinkingBinding(body []byte) []byte {
	for _, message := range parseJSONBytesNoCopy(body).Get("messages").Array() {
		if jsonStringValue(message.Get("role")) != "assistant" {
			continue
		}
		for _, block := range message.Get("content").Array() {
			typ := jsonStringValue(block.Get("type"))
			if (typ == "thinking" && strings.TrimSpace(jsonStringValue(block.Get("signature"))) != "") ||
				(typ == "redacted_thinking" && strings.TrimSpace(jsonStringValue(block.Get("data"))) != "") {
				if !gjson.GetBytes(body, "thinking").Exists() {
					body = setJSONRaw(body, "thinking", `{"type":"adaptive"}`)
				}
				return setJSONRaw(body, "thinking.block_binding.prefix_mismatch_behavior", `"drop_block"`)
			}
		}
	}
	return body
}

/**
 * @brief 按模型能力和实际 timing 字段判断是否需要 timing beta。
 * @param body 已最终化的模拟请求正文。
 * @param modelName 已规范化的 Anthropic 模型名。
 * @return 非 Haiku 的受支持模型实际携带顶层或消息级 timing 时为 true。
 */
func anthropicRequestUsesPerTurnTiming(body []byte, modelName string) bool {
	if anthropicModelMatchesFamily(modelName, "claude-haiku-5-5", "claude-haiku-5.5") ||
		(!anthropicModelPreservesThinking(modelName) && !anthropicModelMatchesFamily(modelName,
			"claude-mythos-5-1", "claude-mythos-5.1", "claude-mythos-5-2", "claude-mythos-5.2")) {
		return false
	}
	if gjson.GetBytes(body, "output_config.timing").Exists() {
		return true
	}
	for _, message := range parseJSONBytesNoCopy(body).Get("messages").Array() {
		if message.Get("output_config.timing").Exists() {
			return true
		}
	}
	return false
}

// anthropicCanonicalModelName 去掉 provider 前缀并小写，供按官方模型名判定能力。
func anthropicCanonicalModelName(modelName string) string {
	modelName = strings.ToLower(strings.TrimSpace(modelName))
	if slash := strings.LastIndexByte(modelName, '/'); slash >= 0 {
		modelName = modelName[slash+1:]
	}
	return modelName
}

// anthropicModelSupportsEffort 对应 Claude Code 的 effort 能力表：Claude 3 与
// Opus 4/4.1、Sonnet 4/4.5、Haiku 4.5 不支持 output_config.effort。
func anthropicModelSupportsEffort(modelName string) bool {
	modelName = anthropicCanonicalModelName(modelName)
	if strings.HasPrefix(modelName, "claude-3-") {
		return false
	}
	switch strings.TrimSuffix(modelName, "[1m]") {
	case "claude-opus-4", "claude-opus-4-0", "claude-opus-4-20250514",
		"claude-opus-4-1", "claude-opus-4-1-20250805",
		"claude-sonnet-4", "claude-sonnet-4-0", "claude-sonnet-4-20250514",
		"claude-sonnet-4-5", "claude-sonnet-4-5-20250929",
		"claude-haiku-4-5", "claude-haiku-4-5-20251001":
		return false
	default:
		return true
	}
}

// anthropicModelAcceptsTemperature 对应 Claude Code 的 temperature 能力表：只有
// Claude 3 与 Opus 4.7 之前的 4.x 模型接受 temperature，更新的模型官方从不发送。
func anthropicModelAcceptsTemperature(modelName string) bool {
	modelName = anthropicCanonicalModelName(modelName)
	return strings.HasPrefix(modelName, "claude-3-") ||
		cliproxyutil.IsClaudeLegacySystemReminderModel(modelName) && !strings.HasPrefix(modelName, "claude-opus-4-7")
}

// anthropicClaudeCodeDefaultMaxTokens 是 Claude Code 模型目录的 max_output_tokens
// 默认值；未知模型落在官方的 32000 兜底。
func anthropicClaudeCodeDefaultMaxTokens(modelName string) string {
	modelName = anthropicCanonicalModelName(modelName)
	hasPrefix := func(prefixes ...string) bool {
		for _, prefix := range prefixes {
			if strings.HasPrefix(modelName, prefix) {
				return true
			}
		}
		return false
	}
	switch {
	case hasPrefix("claude-opus-5-5", "claude-sonnet-5-5", "claude-opus-5-6", "claude-sonnet-5-6"):
		return "128000"
	case hasPrefix("claude-3-5-"):
		return "8192"
	case hasPrefix("claude-opus-4-6", "claude-opus-4-7", "claude-opus-4-8", "claude-opus-5",
		"claude-sonnet-5", "claude-fable-", "claude-mythos-"):
		return "64000"
	default:
		return "32000"
	}
}

func anthropicHasMessageOutputConfig(body []byte) bool {
	for _, message := range parseJSONBytesNoCopy(body).Get("messages").Array() {
		if strings.EqualFold(strings.TrimSpace(jsonStringValue(message.Get("role"))), "system") &&
			message.Get("output_config").IsObject() {
			return true
		}
	}
	return false
}

/**
 * @brief 重建模拟路径的 Claude Code CLI 请求头
 * @param req 出站请求；直接改写其请求头
 * @param betas 最终 Anthropic-Beta 值
 * @param sessionID 写入 X-Claude-Code-Session-Id 的会话 ID，须与 body metadata.user_id 同值；为空时不发该头
 * @param clientVersion UA 中的 Claude Code 版本，须与 billing cc_version 一致
 * @details 2.1.335 实测 OAuth 与 API Key 都发会话头（对齐 CLIProxyAPI）；流式请求也不发
 * x-stainless-helper-method：2.1.283 实测 stream:true 时官方不带该头。
 */
func applyAnthropicClaudeCodeHeaders(req *http.Request, betas, sessionID, clientVersion string) {
	setRawHeader(req.Header, "Accept", "application/json")
	setRawHeader(req.Header, "Content-Type", "application/json")
	setRawHeader(req.Header, "User-Agent", "claude-cli/"+clientVersion+" (external, cli)")
	if sessionID != "" {
		setRawHeader(req.Header, "X-Claude-Code-Session-Id", sessionID)
	}
	// 平台与 OAuth 默认指纹一致固定；取网关宿主机会让同一渠道的指纹随部署机器漂移。
	setRawHeader(req.Header, "X-Stainless-Arch", "arm64")
	setRawHeader(req.Header, "X-Stainless-Lang", "js")
	setRawHeader(req.Header, "X-Stainless-OS", "Linux")
	setRawHeader(req.Header, "X-Stainless-Package-Version", anthropicStainlessPackageVersion)
	setRawHeader(req.Header, "X-Stainless-Retry-Count", "0")
	setRawHeader(req.Header, "X-Stainless-Runtime", "node")
	setRawHeader(req.Header, "X-Stainless-Runtime-Version", anthropicStainlessRuntimeVersion)
	setRawHeader(req.Header, "X-Stainless-Timeout", "600")
	setRawHeader(req.Header, "anthropic-beta", betas)
	setRawHeader(req.Header, "anthropic-dangerous-direct-browser-access", "true")
	setRawHeader(req.Header, "anthropic-version", "2023-06-01")
	setRawHeader(req.Header, "x-app", "cli")
	setRawHeader(req.Header, "x-client-request-id", uuid.NewString())
	setRawHeader(req.Header, "Connection", "keep-alive")
	setRawHeader(req.Header, "Accept-Encoding", "gzip, deflate, br, zstd")
}

// setRawHeader 以给定大小写写入请求头。Claude Code CLI 的线上头名全部小写，Go 的
// http.Header.Set 会做 canonical 化，所以指纹路径必须直接操作 map。
func setRawHeader(headers http.Header, name, value string) {
	deleteRawHeader(headers, name)
	headers[name] = []string{value}
}

// deleteRawHeader 按大小写不敏感删除请求头（http.Header.Del 只认 canonical 键）。
func deleteRawHeader(headers http.Header, name string) {
	for existing := range headers {
		if strings.EqualFold(existing, name) {
			delete(headers, existing)
		}
	}
}

// resolveAnthropicSessionID 解析写入 X-Claude-Code-Session-Id 的会话 ID。
//
// 优先级：body 的 metadata.user_id.session_id → 凭证作用域内按下游会话头或首条用户
// 消息派生 → 随机。body 优先：最终化已把按凭证派生的 session_id 写进
// metadata.user_id，读回来才能保证 header 与 body 同值。
func resolveAnthropicSessionID(body []byte, cfg *model.Config, apiKey string, headers http.Header) string {
	if sessionID := anthropicSessionIDFromBody(body); sessionID != "" {
		return sessionID
	}
	if credential := anthropicCredentialForWire(cfg, apiKey); credential != nil {
		if seed := anthropicWireIdentitySeed(cfg, credential); seed != "" {
			return anthropicMimicSessionID(seed, headers, body)
		}
	}
	return uuid.NewString()
}

func anthropicSessionIDFromBody(body []byte) string {
	userID := jsonStringValue(gjson.GetBytes(body, "metadata.user_id"))
	if gjson.Valid(userID) {
		sessionID := jsonStringValue(gjson.Get(userID, "session_id"))
		if parsed, err := uuid.Parse(strings.TrimSpace(sessionID)); err == nil {
			return parsed.String()
		}
	}
	if _, after, ok := strings.CutLast(userID, "_session_"); ok {
		if parsed, err := uuid.Parse(strings.TrimSpace(after)); err == nil {
			return parsed.String()
		}
	}
	return ""
}
