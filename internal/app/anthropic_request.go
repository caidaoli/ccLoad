package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	clauderesponses "ccLoad/internal/protocol/cliproxy/claude/openai/responses"
	"ccLoad/internal/protocol/cliproxy/common"
	cliproxysignature "ccLoad/internal/protocol/cliproxy/signature"
	cliproxyutil "ccLoad/internal/protocol/cliproxy/util"

	"github.com/tidwall/gjson"
)

/**
 * @brief Claude 会话中途添加工具所需的两个第一方 beta 标记。
 */
const (
	anthropicToolChangesBeta = "mid-conversation-tool-changes-2026-07-01" ///< 允许会话期间修改工具集。
	anthropicInlineToolsBeta = "inline-tools-2026-09-15"                  ///< 允许原位声明新工具。
)

/**
 * @brief 按实际出站目标选择 Claude 的会话中途指令与工具声明格式。
 */
type anthropicTranslationPolicy struct {
	topLevelSystem bool ///< 网关只接受顶层系统指令。
	inlineTools    bool ///< 第一方支持会话中途新增工具。
}

/**
 * @brief 让请求和响应转换使用同一套工具名称与声明位置。
 * @param ctx 当前路由尝试的上下文。
 * @return 携带目标兼容策略的上下文，默认策略沿用原上下文。
 */
func (p anthropicTranslationPolicy) apply(ctx context.Context) context.Context {
	if p.topLevelSystem {
		return common.WithClaudeTopLevelSystemItems(ctx, true)
	}
	if p.inlineTools {
		return clauderesponses.WithInlineAdditionalTools(ctx, true)
	}
	return ctx
}

/**
 * @brief 根据渠道和实际模型判断能否保留会话中途的系统项和工具。
 * @param cfg 本次请求的渠道。
 * @param target 本次选中的上游 URL。
 * @param plan 协议和模型映射。
 * @return 当前目标的转换策略，其他协议返回零值。
 */
func anthropicTranslationFor(cfg *model.Config, target string, plan protocol.TransformPlan) anthropicTranslationPolicy {
	if plan.UpstreamProtocol != protocol.Anthropic || (plan.ClientProtocol != protocol.Codex && plan.ClientProtocol != protocol.OpenAI) {
		return anthropicTranslationPolicy{}
	}
	if isOpenCodeAPIKeyEndpoint(cfg, target) || cfg.UsesZAIOAuth() {
		return anthropicTranslationPolicy{topLevelSystem: true}
	}
	if plan.ClientProtocol != protocol.Codex {
		return anthropicTranslationPolicy{}
	}
	endpoint, err := url.Parse(target)
	if err != nil || !isOfficialAnthropicURL(endpoint) {
		return anthropicTranslationPolicy{}
	}
	name := anthropicCanonicalModelName(plan.RequestModel())
	sonnet5 := anthropicModelMatchesFamily(name, "claude-sonnet-5") && !anthropicModelMatchesFamily(name, "claude-sonnet-5-5", "claude-sonnet-5-6")
	if sonnet5 || cliproxyutil.IsClaudeLegacySystemReminderModel(name) {
		return anthropicTranslationPolicy{}
	}
	if rules := cfg.HeaderRules(); len(rules) != 0 {
		headers := http.Header{"Anthropic-Beta": {anthropicToolChangesBeta + "," + anthropicInlineToolsBeta}}
		applyHeaderRules(headers, rules)
		betas := strings.Split(normalizedAnthropicBetaHeader(headers), ",")
		if !slices.Contains(betas, anthropicToolChangesBeta) || !slices.Contains(betas, anthropicInlineToolsBeta) {
			return anthropicTranslationPolicy{}
		}
	}
	return anthropicTranslationPolicy{inlineTools: true}
}

// Anthropic 线协议改写全程以 []byte 为唯一表示：gjson 读、sjson 就地写。
//
// 不用 map[string]any 中转不是风格偏好——map 丢键序。上游按 body 形态做 Claude Code
// 指纹识别，一旦把请求解成 map 再整体重编码，所有网关新增的键都会按字母序落位，与
// 原生客户端形态对不上；为了绕开这一点还要额外维护一层「原始字节 vs 目标 map」的
// 差分渲染。就地改写让未触及的字节原样保留，键序问题从根上不存在。

// normalizeAnthropicMessagesBody is the single native Claude body boundary.
// Protocol conversion produces the shape; this function only enforces Anthropic
// wire invariants shared by API-key and OAuth attempts.
func normalizeAnthropicMessagesBody(body []byte) ([]byte, error) {
	if !isAnthropicJSONObject(body) {
		return nil, errors.New("normalize Anthropic request: invalid JSON body")
	}
	return encodeNormalizedAnthropicRequest(body), nil
}

// isAnthropicJSONObject 是所有 sjson 就地改写的准入守卫。守卫必须与消费者同源：
// sjson 对截断输入静默返回损坏结果且 err == nil，所以入口这一次校验是唯一防线。
func isAnthropicJSONObject(body []byte) bool {
	return gjson.ValidBytes(body) && parseJSONBytesNoCopy(body).IsObject()
}

/**
 * @brief 去掉 advisor 服务端工具自身模型的已知思考后缀，保留未知后缀和其他工具。
 * @param body Anthropic 请求正文。
 * @return 仅改写 advisor 工具模型后的正文；没有已知后缀时返回原正文。
 * @note 在渠道 BodyRules 之前调用，用户显式覆盖的模型不再归一。
 */
func normalizeAnthropicAdvisorToolModels(body []byte) []byte {
	tools := gjson.GetBytes(body, "tools")
	if !tools.IsArray() {
		return body
	}
	for i, tool := range tools.Array() {
		if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(tool.Get("type").String())), "advisor_") {
			continue
		}
		toolModel := tool.Get("model")
		if toolModel.Type != gjson.String {
			continue
		}
		if base, _, ok := model.ParseThinkingSuffix(strings.TrimSpace(toolModel.String())); ok {
			body = setJSONValue(body, fmt.Sprintf("tools.%d.model", i), base)
		}
	}
	return body
}

/**
 * @brief Claude 工具 input_schema 属性名回退参数（参考 CLIProxyAPI f0c9c2d01）
 */
const (
	anthropicToolPropertyKeyMaxLength  = 64                  ///< Claude 接受的属性名最大长度
	anthropicToolSchemaMaxInspectDepth = 256                 ///< schema 递归检查深度上限，超过按需要回退处理
	anthropicToolSchemaFallbackSchema  = `{"type":"object"}` ///< 回退后的开放对象 schema
)

/**
 * @brief 回退时追加到工具描述的固定前缀，与上游逐字一致；模型据此按原属性名调用工具
 */
const anthropicToolSchemaFallbackPrefix = "The input object must conform to the following JSON Schema. Use its property names exactly as written, including any characters such as brackets:\n"

/**
 * @brief 判断 Claude 是否接受该 input_schema 属性名。
 * @param name 属性名字面量。
 * @return 名称匹配 ^[a-zA-Z0-9_.-]{1,64}$ 时返回 true。
 */
func anthropicPropertyKeyAccepted(name string) bool {
	if len(name) == 0 || len(name) > anthropicToolPropertyKeyMaxLength {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-' {
			continue
		}
		return false
	}
	return true
}

/**
 * @brief 按 JSON Schema 关键字的模式位置递归检查属性名。
 * @param schema 待检查的 schema 节点。
 * @param depth 当前递归深度。
 * @return schema 或其可达子 schema 声明了 Claude 拒收的属性名时返回 true；深度超过
 * 上限时同样返回 true（按回退处理，正文仍完整保留在 description 中）。
 * @details 关键字名只在 schema 位置解释：以关键字命名的 definition/property 按其角色
 * 处理；const/default/enum/examples 等数据值与未知注解不检查。
 */
func anthropicSchemaHasRejectedPropertyKey(schema gjson.Result, depth int) bool {
	if !schema.IsObject() {
		return false
	}
	if depth > anthropicToolSchemaMaxInspectDepth {
		return true
	}
	found := false
	subschema := func(value gjson.Result) bool {
		found = anthropicSchemaHasRejectedPropertyKey(value, depth+1)
		return !found
	}
	subschemas := func(value gjson.Result) {
		value.ForEach(func(_, item gjson.Result) bool { return subschema(item) })
	}
	schema.ForEach(func(key, value gjson.Result) bool {
		switch key.String() {
		case "properties":
			if !value.IsObject() {
				return true
			}
			value.ForEach(func(name, item gjson.Result) bool {
				if !anthropicPropertyKeyAccepted(name.String()) {
					found = true
					return false
				}
				return subschema(item)
			})
		case "$defs", "definitions", "patternProperties", "dependentSchemas", "dependencies":
			// 命名子 schema 的映射；dependencies 也可能是名称数组，非对象由 subschema 跳过。
			if value.IsObject() {
				subschemas(value)
			}
		case "allOf", "anyOf", "oneOf", "prefixItems":
			if value.IsArray() {
				subschemas(value)
			}
		case "items":
			if value.IsArray() {
				subschemas(value)
			} else {
				subschema(value)
			}
		case "additionalProperties", "unevaluatedProperties", "additionalItems", "unevaluatedItems",
			"contains", "propertyNames", "not", "if", "then", "else", "contentSchema":
			subschema(value)
		}
		return !found
	})
	return found
}

/**
 * @brief 判断一个客户端工具声明的 input_schema 是否会被 Claude 拒收。
 * @param tool 工具声明节点。
 * @return 客户端工具的 schema 含拒收属性名时返回 true；服务端工具返回 false。
 */
func anthropicToolNeedsSchemaFallback(tool gjson.Result) bool {
	if !isAnthropicClientToolDeclaration(tool) {
		return false
	}
	schema := tool.Get("input_schema")
	return schema.IsObject() && anthropicSchemaHasRejectedPropertyKey(schema, 0)
}

/**
 * @brief 工具定义在原始请求中的位置，供 schema 和别名改写共用。
 */
type anthropicToolDeclaration struct {
	path string       ///< 指向工具定义对象的路径。
	tool gjson.Result ///< 原始工具定义，保留字节偏移。
}

/**
 * @brief 按顶层工具、会话中途工具的顺序收集声明。
 * @param body Anthropic 请求正文。
 * @return 供本次请求改写的声明，无工具时为空。
 */
func anthropicToolDeclarations(body []byte) []anthropicToolDeclaration {
	var declarations []anthropicToolDeclaration
	if tools := gjson.GetBytes(body, "tools"); tools.IsArray() {
		for i, tool := range tools.Array() {
			declarations = append(declarations, anthropicToolDeclaration{"tools." + strconv.Itoa(i), tool})
		}
	}
	if messages := parseJSONBytesNoCopy(body).Get("messages"); messages.IsArray() {
		for i, message := range messages.Array() {
			content := message.Get("content")
			if !content.IsArray() {
				continue
			}
			for j, part := range content.Array() {
				if part.Get("type").Str == "tool_addition" && part.Get("tool.type").Str == "tool_definition" {
					path := fmt.Sprintf("messages.%d.content.%d.tool.definition", i, j)
					declarations = append(declarations, anthropicToolDeclaration{path, part.Get("tool.definition")})
				}
			}
		}
	}
	return declarations
}

/**
 * @brief 检查会话中途的工具定义，供工具选择和第一方 beta 头共用。
 * @param body Anthropic 请求正文。
 * @return system 消息中有具名工具定义时返回 true。
 */
func hasAnthropicInlineTools(body []byte) bool {
	return gjson.GetBytes(body, `messages.#(role=="system")#.content.#(type=="tool_addition").tool.definition.name`).Get("#").Int() > 0
}

/**
 * @brief 把 input_schema 含 Claude 拒收属性名的工具改写为开放对象描述形态。
 * @param body 转换后的 Anthropic 请求正文。
 * @return 需要回退的工具被保留并改写后的正文；无可回退工具时返回原正文。
 * @details 遍历 tools[] 与 messages[].content[] 中 type=tool_addition、
 * tool.type=tool_definition 的 tool.definition，跳过服务端工具。命中时 description
 * 追加固定前缀与原 schema 原文，input_schema 置为 {"type":"object"}，并删除 strict：
 * 模型仍能看到全部原始属性名与约束，按原名调用工具，历史 tool_use 与响应均无需改写。
 * @note 在渠道 BodyRules 之前调用，用户规则可以覆盖 description。
 */
func normalizeAnthropicToolPropertyNames(body []byte) []byte {
	for _, declaration := range anthropicToolDeclarations(body) {
		path, tool := declaration.path, declaration.tool
		if !anthropicToolNeedsSchemaFallback(tool) {
			continue
		}
		var description strings.Builder
		if existing := jsonStringValue(tool.Get("description")); strings.TrimSpace(existing) != "" {
			description.WriteString(existing)
			description.WriteString("\n\n")
		}
		description.WriteString(anthropicToolSchemaFallbackPrefix)
		description.WriteString(tool.Get("input_schema").Raw)
		body = setJSONValue(body, path+".description", description.String())
		body = setJSONRaw(body, path+".input_schema", anthropicToolSchemaFallbackSchema)
		if tool.Get("strict").Exists() {
			body = deleteJSONPath(body, path+".strict")
		}
	}
	return body
}

// encodeNormalizedAnthropicRequest 只收尾 Anthropic Messages 的通用 wire 形状。
// 入口守卫由调用方（normalizeAnthropicMessagesBody / 最终化边界）负责，这里两步
// 都不会失败，所以不返回 error。
//
// CCH 不在这里签：模拟请求省略它；旧版结构化 Haiku helper 在专用分支处理。
func encodeNormalizedAnthropicRequest(body []byte) []byte {
	body = normalizeAnthropicMessagesRequest(body)
	body, _ = cliproxysignature.SanitizeClaudeMessagesForClaudeUpstream(
		body, jsonStringValue(gjson.GetBytes(body, "model")),
	)
	return body
}

func normalizeAnthropicMessagesRequest(body []byte) []byte {
	body = normalizeAnthropicToolChoice(body)
	body = normalizeAnthropicThinking(body)
	body = normalizeAnthropicSampling(body)
	body = sanitizeAnthropicOAuthMessages(body)
	blocks := anthropicCacheBlocks(body)
	if len(blocks) == 0 {
		body = ensureAnthropicCacheControls(body)
		blocks = anthropicCacheBlocks(body)
	}
	body, blocks = deleteAnthropicCachePaths(body, blocks, demotedAnthropicCacheTTLPaths(blocks))
	body, blocks = deleteAnthropicCachePaths(body, blocks, excessAnthropicCacheControlPaths(blocks, anthropicMaxCacheControls))
	return orderAnthropicCacheControlWireShape(body, blocks)
}

func validateAnthropicLegacySystemMessages(body []byte) error {
	modelName := jsonStringValue(gjson.GetBytes(body, "model"))
	if !cliproxyutil.IsClaudeLegacySystemReminderModel(modelName) {
		return nil
	}
	messages := parseJSONBytesNoCopy(body).Get("messages")
	if !messages.IsArray() {
		return nil
	}
	var failure error
	index := 0
	messages.ForEach(func(_, message gjson.Result) bool {
		current := index
		index++
		if !message.IsObject() {
			return true
		}
		if strings.EqualFold(strings.TrimSpace(jsonStringValue(message.Get("role"))), "system") {
			failure = &requestValidationError{message: fmt.Sprintf(
				"Anthropic model %q does not support system messages in messages[%d]", modelName, current,
			)}
			return false
		}
		return true
	})
	return failure
}

/**
 * @brief 强制工具选择不移除显式关闭，Haiku 5.5 还允许保留其他思考模式和输出等级。
 * @param body 待最终化的 Anthropic 正文。
 * @return 移除无工具选择及旧模型强制工具思考冲突后的正文。
 */
func normalizeAnthropicToolChoice(body []byte) []byte {
	choice := gjson.GetBytes(body, "tool_choice")
	if !choice.Exists() {
		return body
	}
	if !gjson.GetBytes(body, "tools.0").Exists() && !hasAnthropicInlineTools(body) {
		return deleteJSONPath(body, "tool_choice")
	}
	choiceType := strings.ToLower(strings.TrimSpace(jsonStringValue(choice.Get("type"))))
	if choiceType != "any" && choiceType != "tool" {
		return body
	}
	if anthropicClaude55Family(anthropicRequestModelName(body, "")) == "claude-haiku-5-5" {
		return body
	}
	// 关闭与强制工具不冲突，交给紧随其后的 normalizeAnthropicThinking 按模型处理。
	switch strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "thinking.type").Str)) {
	case "disabled", "off", "none":
		return body
	}
	body = deleteJSONPath(body, "thinking")
	return deleteAnthropicOutputEffort(body)
}

/**
 * @brief 将旧思考别名和自适应预算归一，保留默认开启模型的显式关闭语义。
 * @param body 待最终化的 Anthropic 正文。
 * @return 归一后的正文；Haiku 5.5 关闭思考时仍保留输出等级。
 */
func normalizeAnthropicThinking(body []byte) []byte {
	thinking := gjson.GetBytes(body, "thinking")
	if !thinking.IsObject() {
		return body
	}
	typ := strings.ToLower(strings.TrimSpace(jsonStringValue(thinking.Get("type"))))
	switch typ {
	case "auto":
		body = setJSONRaw(body, "thinking.type", `"adaptive"`)
		typ = "adaptive"
	case "disabled", "off", "none":
		modelName := anthropicRequestModelName(body, "")
		if anthropicClaude55Family(modelName) == "claude-haiku-5-5" {
			return setJSONValue(body, "thinking.type", "disabled")
		}
		if anthropicClaude5RequiresExplicitThinkingDisable(modelName) {
			body = setJSONRaw(body, "thinking", `{"type":"disabled"}`)
			body = clearAnthropicEffortDirectives(body)
		} else {
			body = deleteJSONPath(body, "thinking")
		}
		return deleteAnthropicOutputEffort(body)
	}
	if typ != "adaptive" {
		return body
	}
	if budget, ok := jsonIntegerValue(gjson.GetBytes(body, "thinking.budget_tokens")); ok && budget > 0 {
		body = setAnthropicOutputEffort(body, anthropicBudgetToEffort(int(budget)))
	}
	return deleteJSONPath(body, "thinking.budget_tokens")
}

/**
 * @brief 识别默认开启思考且接受显式关闭的初代 Opus 5 和 Sonnet 5。
 * @param modelName 已规范化的 Anthropic 模型名。
 * @return 省略 thinking 会重新开启思考且模型允许 disabled 时为 true。
 */
func anthropicClaude5RequiresExplicitThinkingDisable(modelName string) bool {
	return anthropicModelMatchesFamily(modelName, "claude-opus-5", "claude-sonnet-5") &&
		anthropicClaude55Family(modelName) == "" && anthropicAdaptiveOnlyFamily(modelName) == ""
}

func deleteAnthropicOutputEffort(body []byte) []byte {
	if !gjson.GetBytes(body, "output_config").IsObject() {
		return body
	}
	body = deleteJSONPath(body, "output_config.effort")
	if jsonMemberCount(gjson.GetBytes(body, "output_config")) == 0 {
		body = deleteJSONPath(body, "output_config")
	}
	return body
}

func normalizeAnthropicSampling(body []byte) []byte {
	// Claude Code does not forward caller sampling knobs. Keeping both temperature
	// and top_p is invalid, and thinking requests reject top_k as well.
	body = deleteJSONPath(body, "temperature")
	body = deleteJSONPath(body, "top_p")
	switch strings.ToLower(strings.TrimSpace(jsonStringValue(gjson.GetBytes(body, "thinking.type")))) {
	case "enabled", "adaptive", "auto":
		body = deleteJSONPath(body, "top_k")
	}
	return body
}

/**
 * @brief 按最终上游 beta（含渠道规则）移除未获授权的请求字段。
 * @param body 已最终化的 Anthropic 请求正文。
 * @param betaHeader 实际发送的 Anthropic-Beta。
 * @return 保留已授权能力后的正文，不改变当前轮思考模式。
 */
func sanitizeAnthropicBodyForBetaTokens(body []byte, betaHeader string) []byte {
	activeBetas := make(map[string]bool)
	for part := range strings.SplitSeq(betaHeader, ",") {
		if token := strings.TrimSpace(part); token != "" {
			activeBetas[token] = true
		}
	}
	hasBeta := func(tokens ...string) bool {
		for _, token := range tokens {
			if activeBetas[token] {
				return true
			}
		}
		return false
	}
	for _, field := range []struct {
		path  string
		betas []string
	}{
		{"context_management", []string{"context-management-2025-06-27"}},
		{"thinking.block_binding", []string{"thinking-binding-controls-2026-08-01"}},
		{"output_config.timing", []string{"timing-2026-09-09"}},
		{"thread", []string{"message-threads-2026-08-12"}},
		{"fallbacks", []string{"server-side-fallback-2026-07-01"}},
		{"fallback_credit_token", []string{"server-side-fallback-2026-07-01", "fallback-credit-2026-07-01", "fallback-credit-2026-06-01"}},
	} {
		if !hasBeta(field.betas...) && gjson.GetBytes(body, field.path).Exists() {
			body = deleteJSONPath(body, field.path)
		}
	}
	// 2.1.283 起消息级 output_config 由 per-turn-control 承载；旧 beta 名保留给旧客户端。
	for index, message := range parseJSONBytesNoCopy(body).Get("messages").Array() {
		if !message.Get("output_config").Exists() {
			continue
		}
		path := "messages." + strconv.Itoa(index) + ".output_config"
		if !hasBeta("per-turn-control-2026-07-01", "mid-conversation-output-config-2026-07-01") {
			body = deleteJSONPath(body, path)
		} else if !hasBeta("timing-2026-09-09") {
			body = deleteJSONPath(body, path+".timing")
		}
	}
	// display:"updates" needs thinking-display-updates-2026-08-18. Drop the
	// field (model default omitted) instead of killing adaptive thinking.
	if !hasBeta("thinking-display-updates-2026-08-18") {
		display := strings.TrimSpace(jsonStringValue(gjson.GetBytes(body, "thinking.display")))
		if strings.EqualFold(display, "updates") {
			body = deleteJSONPath(body, "thinking.display")
		}
	}
	return body
}

func ensureAnthropicCacheControls(body []byte) []byte {
	body = ensureAnthropicToolCacheControl(body)
	body = ensureAnthropicSystemCacheControl(body)
	return ensureAnthropicMessageCacheControl(body)
}

func ensureAnthropicToolCacheControl(body []byte) []byte {
	tools := gjson.GetBytes(body, "tools")
	if !tools.IsArray() {
		return body
	}
	lastEligible := -1
	for index, tool := range tools.Array() {
		if !tool.IsObject() {
			continue
		}
		if tool.Get("cache_control").Exists() {
			return body
		}
		if !isAnthropicDeferredTool(tool) {
			lastEligible = index
		}
	}
	if lastEligible < 0 {
		return body
	}
	return setJSONRaw(body, "tools."+strconv.Itoa(lastEligible)+".cache_control", anthropicEphemeralCacheControl())
}

func ensureAnthropicSystemCacheControl(body []byte) []byte {
	system := gjson.GetBytes(body, "system")
	switch {
	case !system.Exists():
		return body
	case system.Type == gjson.String:
		if strings.TrimSpace(system.String()) == "" {
			return body
		}
		block := anthropicTextBlockRaw(system.String(), anthropicEphemeralCacheControl())
		return setJSONRaw(body, "system", "["+block+"]")
	case system.IsArray():
		last := -1
		for index, block := range system.Array() {
			if !block.IsObject() {
				continue
			}
			if block.Get("cache_control").Exists() {
				return body
			}
			last = index
		}
		if last < 0 {
			return body
		}
		return setJSONRaw(body, "system."+strconv.Itoa(last)+".cache_control", anthropicEphemeralCacheControl())
	default:
		return body
	}
}

func ensureAnthropicMessageCacheControl(body []byte) []byte {
	messages := parseJSONBytesNoCopy(body).Get("messages")
	if !messages.IsArray() {
		return body
	}
	userIndexes := make([]int, 0, 2)
	for index, message := range messages.Array() {
		if !message.IsObject() {
			continue
		}
		if content := message.Get("content"); content.IsArray() {
			for _, block := range content.Array() {
				if block.IsObject() && block.Get("cache_control").Exists() {
					return body
				}
			}
		}
		if jsonStringValue(message.Get("role")) == "user" {
			userIndexes = append(userIndexes, index)
		}
	}
	if len(userIndexes) < 2 {
		return body
	}
	target := "messages." + strconv.Itoa(userIndexes[len(userIndexes)-2])
	content := gjson.GetBytes(body, target+".content")
	switch {
	case content.Type == gjson.String:
		block := anthropicTextBlockRaw(content.String(), anthropicEphemeralCacheControl())
		return setJSONRaw(body, target+".content", "["+block+"]")
	case content.IsArray():
		blocks := content.Array()
		for index, block := range slices.Backward(blocks) {
			if block.IsObject() {
				return setJSONRaw(body, target+".content."+strconv.Itoa(index)+".cache_control",
					anthropicEphemeralCacheControl())
			}
		}
	}
	return body
}

// anthropicEphemeralCacheControl 是 Anthropic 线上默认（5m）缓存断点的原始 JSON。
func anthropicEphemeralCacheControl() string { return `{"type":"ephemeral"}` }

// anthropicTextBlockRaw 按原生键序拼一个 text 块：type → text → cache_control。
// 文本按 JS JSON.stringify 转义（`<`、`>`、`&` 原样），与 Claude Code 线上字节一致。
func anthropicTextBlockRaw(text, cacheControlRaw string) string {
	block := `{"type":"text","text":` + jsonStringifyString(text)
	if cacheControlRaw != "" {
		block += `,"cache_control":` + cacheControlRaw
	}
	return block + "}"
}

// anthropicTextMessageRaw 按原生键序拼一条纯文本消息：role → content。
func anthropicTextMessageRaw(role, content string) string {
	return `{"role":` + jsonStringifyString(role) + `,"content":` + jsonStringifyString(content) + "}"
}

/**
 * @brief 找出排在 5m 断点之后的 1h TTL，Anthropic 要求长窗口在前。
 * @param blocks 按评估顺序排列的缓存载体，包含末尾的顶层自动缓存。
 * @return 需要删除的 ttl 字段路径。
 */
func demotedAnthropicCacheTTLPaths(blocks []anthropicCacheBlock) []string {
	seenFiveMinutes := false
	var demoted []string
	for _, block := range blocks {
		if jsonStringValue(block.cache.Get("ttl")) != "1h" {
			seenFiveMinutes = true
		} else if seenFiveMinutes {
			demoted = append(demoted, anthropicCacheControlPath(block.path)+".ttl")
		}
	}
	return demoted
}

/**
 * @brief 带 cache_control 的工具、内容块或请求根对象。
 */
type anthropicCacheBlock struct {
	path    string       ///< 载体的 JSON 路径，空字符串表示请求根对象。
	carrier gjson.Result ///< 载体对象，引用正文底层内存。
	cache   gjson.Result ///< cache_control 的值，可能不是对象。
}

/**
 * @brief 按 tools、system、messages、顶层自动缓存的评估顺序收集缓存载体。
 * @param body 有效的 Anthropic 请求正文，返回值引用其内存。
 * @return 缓存载体，没有标记时为 nil。
 * @details 先扫描一遍定位标记，再按偏移跳过不含标记的元素。长会话中标记只有几个，逐层搜索会反复扫描全文。
 */
func anthropicCacheBlocks(body []byte) []anthropicCacheBlock {
	marker := []byte(`"cache_control"`)
	var marks []int
	for from := 0; ; {
		at := bytes.Index(body[from:], marker)
		if at < 0 {
			break
		}
		marks = append(marks, from+at)
		from += at + len(marker)
	}
	root := parseJSONBytesNoCopy(body)
	if len(marks) == 0 || !root.IsObject() {
		return nil
	}
	var tools, system, messages, automatic gjson.Result
	root.ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "tools":
			tools = value
		case "system":
			system = value
		case "messages":
			messages = value
		case "cache_control":
			automatic = value
		}
		return true
	})
	marked := func(value gjson.Result) bool {
		next := sort.SearchInts(marks, value.Index)
		return next < len(marks) && marks[next] < value.Index+len(value.Raw)
	}
	eachMarked := func(container gjson.Result, visit func(index string, item gjson.Result)) {
		if !container.IsArray() || !marked(container) {
			return
		}
		index := 0
		container.ForEach(func(_, item gjson.Result) bool {
			if item.IsObject() && marked(item) {
				visit(strconv.Itoa(index), item)
			}
			index++
			return true
		})
	}
	var blocks []anthropicCacheBlock
	collect := func(container gjson.Result, prefix string) {
		eachMarked(container, func(index string, item gjson.Result) {
			if cache := item.Get("cache_control"); cache.Exists() {
				blocks = append(blocks, anthropicCacheBlock{path: prefix + index, carrier: item, cache: cache})
			}
		})
	}
	collect(tools, "tools.")
	collect(system, "system.")
	eachMarked(messages, func(index string, message gjson.Result) {
		collect(message.Get("content"), "messages."+index+".content.")
	})
	if automatic.Exists() {
		blocks = append(blocks, anthropicCacheBlock{carrier: root, cache: automatic})
	}
	return blocks
}

/**
 * @brief 删除缓存相关字段，仅在正文改变后重新收集载体。
 * @param body Anthropic 请求正文。
 * @param blocks 从 body 收集的缓存载体。
 * @param paths 待删除的 cache_control 或其成员路径，不得改变数组下标。
 * @return 删除后的正文。
 * @return 与返回正文对应的缓存载体。
 */
func deleteAnthropicCachePaths(body []byte, blocks []anthropicCacheBlock, paths []string) ([]byte, []anthropicCacheBlock) {
	if len(paths) == 0 {
		return body, blocks
	}
	for _, path := range paths {
		body = deleteJSONPath(body, path)
	}
	return body, anthropicCacheBlocks(body)
}

/**
 * @brief 返回块级或顶层缓存标记的 JSON 路径。
 * @param blockPath 缓存载体路径；空字符串表示请求根对象。
 * @return cache_control 字段路径。
 */
func anthropicCacheControlPath(blockPath string) string {
	if blockPath == "" {
		return "cache_control"
	}
	return blockPath + ".cache_control"
}
