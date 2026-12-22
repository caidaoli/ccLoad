package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"ccLoad/internal/codebuddyauth"
	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	"ccLoad/internal/util"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func isCodeBuddyChatRequest(cfg *model.Config, upstream protocol.Protocol) bool {
	return cfg != nil && cfg.UsesCodeBuddyOAuth() && upstream == protocol.OpenAI
}

const codeBuddyDefaultSystemPrompt = "You are CodeBuddy Code.You are an interactive CLI tool that helps users with software engineering tasks."

func prepareCodeBuddyDefaults(body, source []byte) []byte {
	if !strings.HasPrefix(gjson.GetBytes(body, "model").String(), "hy3") || gjson.GetBytes(body, "reasoning_effort").Exists() {
		return body
	}
	for _, key := range []string{"reasoning_effort", "reasoning", "thinking", "generationConfig.thinkingConfig"} {
		if gjson.GetBytes(source, key).Exists() {
			return body
		}
	}
	updated, err := sjson.SetBytes(body, "reasoning_effort", "high")
	if err == nil {
		return updated
	}
	return body
}

/**
 * @brief 将 Chat 请求最终化为 CodeBuddy 接受的角色、参数和提示词格式。
 * @param body 已完成协议转换与渠道请求体规则的 JSON 请求。
 * @param matcher 系统提示词混淆规则；nil 表示不执行配置的敏感词混淆。
 * @return 独立编码的上游请求，保留消息顺序及工具调用数据。
 * @return 请求不是 JSON 对象或不包含非空消息数组时返回错误。
 * @note 不修改输入字节；不将系统指令降级为用户消息。
 */
func finalizeCodeBuddyBody(body []byte, matcher *regexp.Regexp) ([]byte, error) {
	var request map[string]json.RawMessage
	if json.Unmarshal(body, &request) != nil || request == nil {
		return nil, errors.New("invalid CodeBuddy chat request")
	}
	var messages []map[string]json.RawMessage
	if json.Unmarshal(request["messages"], &messages) != nil || len(messages) == 0 {
		return nil, errors.New("CodeBuddy requires chat messages")
	}
	// CodeBuddy 的 chat endpoint 要求首条消息必须是 system。标准 OpenAI
	// 请求允许省略 system，因此管理测试和普通 OpenAI 客户端都可能只带 user。
	// 注入 CodeBuddy CLI 默认提示词，保持与官方 CLI 的请求契约一致。
	var firstRole string
	_ = json.Unmarshal(messages[0]["role"], &firstRole)
	if firstRole != "system" {
		messages = append([]map[string]json.RawMessage{
			{
				"role":    json.RawMessage(`"system"`),
				"content": json.RawMessage(`"` + codeBuddyDefaultSystemPrompt + `"`),
			},
		}, messages...)
	}
	replacer := strings.NewReplacer(
		"You are Claude Code, Anthropic's official CLI for Claude.", codeBuddyDefaultSystemPrompt,
		"Main branch (you will usually use this for PRs)", "Default branch (you will usually use this for PRs)",
	)
	promptReplacer := strings.NewReplacer(
		"You are an AI agent powered by DeepSeek Harness", "You are an AI agent, powered by DeepSeek Harness",
		"Web GUI whose URL the runtime context names. When the user refers", "Web GUI whose URL the runtime context names. The interface, when the user refers",
		"Tokens prefixed with @ are paths the user explicitly referenced. Relative paths resolve from the workspace root",
		"T"+sensitiveWordJoiner+"okens prefixed with @ are paths the user explicitly referenced. Relative paths resolve from the workspace root",
	)
	for _, message := range messages {
		var role string
		_ = json.Unmarshal(message["role"], &role)
		if role == "developer" {
			role = "system"
			message["role"] = json.RawMessage(`"system"`)
		}
		if role == "assistant" {
			normalizeCodeBuddyAssistantReasoning(message)
		}
		// Rewrite only text content, never serialized function arguments or tool results.
		if role == "tool" {
			continue
		}
		rewrite := func(text string) string {
			text = replacer.Replace(text)
			if role == "system" || role == "assistant" {
				text = promptReplacer.Replace(text)
			}
			if matcher != nil && role == "system" {
				text = obfuscateAntigravityText(text, matcher)
			}
			return text
		}
		var content string
		if json.Unmarshal(message["content"], &content) == nil {
			message["content"], _ = json.Marshal(rewrite(content))
			continue
		}
		var parts []map[string]json.RawMessage
		if json.Unmarshal(message["content"], &parts) == nil && parts != nil {
			for _, part := range parts {
				if rawType, exists := part["type"]; exists {
					var partType string
					if json.Unmarshal(rawType, &partType) != nil || partType != "text" {
						continue
					}
				}
				if json.Unmarshal(part["text"], &content) == nil {
					part["text"], _ = json.Marshal(rewrite(content))
				}
			}
			message["content"], _ = json.Marshal(parts)
		}
	}
	request["messages"], _ = json.Marshal(messages)
	if limit, exists := request["max_completion_tokens"]; exists {
		if _, explicit := request["max_tokens"]; !explicit {
			request["max_tokens"] = limit
		}
		delete(request, "max_completion_tokens")
	}
	request["stream"] = json.RawMessage("true")
	if _, ok := request["stream_options"]; !ok {
		request["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	}
	finalizeCodeBuddyThinking(request)
	return json.Marshal(request)
}

/**
 * @brief 将助手历史中的思考别名转换为 CodeBuddy 的 reasoning 文本。
 * @param message 助手消息对象；已有非空 reasoning 优先，其次是 reasoning_content、reasoning_details。
 * @note 原地改写消息并删除两个思考别名；工具调用、content 及其他字段不变。
 */
func normalizeCodeBuddyAssistantReasoning(message map[string]json.RawMessage) {
	var reasoning string
	_ = json.Unmarshal(message["reasoning"], &reasoning)
	if reasoning == "" {
		_ = json.Unmarshal(message["reasoning_content"], &reasoning)
		if reasoning == "" {
			var text strings.Builder
			details := gjson.ParseBytes(message["reasoning_details"])
			if details.IsArray() {
				for _, detail := range details.Array() {
					part := detail.Get("text")
					if part.Type != gjson.String || part.Str == "" {
						part = detail.Get("summary")
					}
					if part.Type == gjson.String {
						text.WriteString(part.Str)
					}
				}
			}
			reasoning = text.String()
		}
		if reasoning != "" {
			message["reasoning"], _ = json.Marshal(reasoning)
		}
	}
	delete(message, "reasoning_content")
	delete(message, "reasoning_details")
}

/**
 * @brief 为 DeepSeek 补充默认思考参数，尊重调用方显式关闭思考的设置。
 * @param request 即将发送的 CodeBuddy Chat 请求，默认值直接写入该对象。
 */
func finalizeCodeBuddyThinking(request map[string]json.RawMessage) {
	var modelName string
	_ = json.Unmarshal(request["model"], &modelName)
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(modelName)), "deepseek") {
		return
	}
	thinkingType := strings.ToLower(strings.TrimSpace(gjson.GetBytes(request["thinking"], "type").String()))
	if thinkingType == "disabled" {
		return
	}
	for _, effort := range [...]gjson.Result{gjson.ParseBytes(request["reasoning_effort"]), gjson.GetBytes(request["reasoning"], "effort")} {
		switch strings.ToLower(strings.TrimSpace(effort.String())) {
		case "none", "off":
			return
		}
	}
	if _, ok := request["thinking"]; !ok || thinkingType == "" {
		request["thinking"] = json.RawMessage(`{"type":"enabled"}`)
	}
	if _, ok := request["reasoning_effort"]; ok {
		return
	}
	if _, ok := request["reasoning"]; ok {
		return
	}
	request["reasoning_effort"] = json.RawMessage(`"high"`)
	request["reasoning"] = json.RawMessage(`{"effort":"high"}`)
}

func injectCodeBuddyHeaders(req *http.Request, cfg *model.Config, accessToken string) error {
	credential, err := codebuddyauth.ParseCredential([]byte(cfg.OAuthCredential))
	if err != nil {
		return err
	}
	credential.AccessToken = accessToken
	req.Header = make(http.Header)
	codebuddyauth.ApplyChatHeaders(req.Header, credential)
	applyHeaderRules(req.Header, cfg.HeaderRules())
	// Provider identity is authoritative even if a custom rule targets identity headers.
	identityHeaders := make(http.Header)
	codebuddyauth.ApplyCredentialHeaders(identityHeaders, credential)
	for _, name := range []string{"Authorization", "X-User-Id", "X-Enterprise-Id", "X-No-Authorization", "X-No-User-Id", "X-No-Enterprise-Id", "X-No-Department-Info", "X-Product"} {
		req.Header.Del(name)
		for _, value := range identityHeaders.Values(name) {
			req.Header.Add(name, value)
		}
	}
	codebuddyauth.EnsureChatFingerprint(req.Header, req.URL)
	return nil
}

func (s *Server) tryCodeBuddyOAuthChannel(ctx context.Context, cfg *model.Config, reqCtx *proxyRequestContext, w http.ResponseWriter) (*proxyResult, error) {
	return s.tryOAuthChannel(ctx, cfg, reqCtx, w, "CodeBuddy", true, func(force bool, rejected string) (*model.Config, string, error) {
		credential, err := s.codeBuddyCredentials.credential(ctx, cfg, force, rejected)
		if credential == nil {
			return cfg, "", err
		}
		runtime := cfg.Clone()
		runtime.OAuthCredential, _ = credential.JSON()
		return runtime, credential.AccessToken, err
	}, func(result *proxyResult) bool {
		return result != nil && !result.succeeded && result.status == http.StatusUnauthorized
	})
}

/**
 * @brief 在 CodeBuddy 的响应信封中定位首个明确业务码。
 * @param root 当前响应对象。
 * @param depth 剩余允许读取的信封层数。
 * @return 携带业务码的对象；没有业务码时为空。
 * @return 业务码；信封未声明时为零。
 */
func codeBuddyBusinessNode(root gjson.Result, depth int) (gjson.Result, int64) {
	if depth == 0 {
		return gjson.Result{}, 0
	}
	if code, err := strconv.ParseInt(root.Get("code").String(), 10, 64); err == nil && code >= 1000 {
		return root, code
	}
	for _, path := range [...]string{"data", "error", "response.data"} {
		child := root.Get(path)
		if child.IsObject() {
			if node, code := codeBuddyBusinessNode(child, depth-1); code != 0 {
				return node, code
			}
		}
	}
	return gjson.Result{}, 0
}

/**
 * @brief 将已知 CodeBuddy 业务码映射到代理的认证、限频、容量和额度策略。
 * @param code CodeBuddy 响应声明的业务码。
 * @return 代理 HTTP 状态；未归类的业务码返回零。
 */
func codeBuddyBusinessStatus(code int64) int {
	switch code {
	case 12153:
		return http.StatusUnauthorized
	case 6003:
		return http.StatusTooManyRequests
	case 14003:
		return http.StatusServiceUnavailable
	case 14001, 14012, 14013, 14014, 14018, 14019:
		return http.StatusPaymentRequired
	default:
		return 0
	}
}

/**
 * @brief 从 CodeBuddy 业务节点及外层响应读取明确的额度或限频重置时间。
 * @param root 最外层响应对象。
 * @param node 携带业务码的对象。
 * @param now 时间有效性校验基准。
 * @return 实际 Unix 毫秒截止时间；缺失或无效时返回零值。
 */
func codeBuddyErrorResetAt(root, node gjson.Result, now time.Time) time.Time {
	for _, value := range []gjson.Result{node, root} {
		for _, field := range [...]string{"resetAt", "reset_at"} {
			if ms, ok := jsonIntegerValue(value.Get(field)); ok && ms > now.UnixMilli() {
				until := time.UnixMilli(ms).Add(time.Second - time.Nanosecond).Truncate(time.Second)
				if now.Add(until.Sub(now)).Equal(until) {
					return time.UnixMilli(ms)
				}
			}
		}
	}
	return time.Time{}
}

/**
 * @brief 解释 CodeBuddy 失败后应等待的确切截止时间。
 * @param body 上游 HTTP JSON 错误或已归一的 SSE 错误。
 * @param headers HTTP 响应头，流内错误优先使用事件声明的同名头。
 * @param status 已归一的 HTTP 状态。
 * @param now 判断时间提示是否过期的基准。
 * @return 是否有与该状态匹配的明确业务码。
 * @return 上游给出的截止时间并向上取整到存储精度；没有有效提示时为零。
 */
func codeBuddyFailureRecovery(body []byte, headers http.Header, status int, now time.Time) (bool, time.Time) {
	if !gjson.ValidBytes(body) {
		return false, time.Time{}
	}
	root := gjson.ParseBytes(body)
	node, code := codeBuddyBusinessNode(root, 6)
	if codeBuddyBusinessStatus(code) != status {
		return false, time.Time{}
	}
	until := codeBuddyErrorResetAt(root, node, now)
	if until.IsZero() {
		var ok bool
		if until, ok = util.ParseRetryAfter(headers, now); !ok {
			return true, time.Time{}
		}
	}
	until = until.Add(time.Second - time.Nanosecond).Truncate(time.Second)
	if !now.Add(until.Sub(now)).Equal(until) {
		return true, time.Time{}
	}
	return true, until
}

/**
 * @brief 对上游确认的 CodeBuddy 账号额度错误写入凭证冷却。
 * @param ctx 当前代理请求上下文。
 * @param cfg 发送请求所用的渠道及凭证。
 * @param res 上游错误响应，可能来自已提交的流。
 * @param startedAt 本次尝试开始时间；此后渠道已恢复时忽略明确的额度重置时间。
 * @return 已按 CodeBuddy 账号额度处理且应跳过该账号时为 true。
 * @note 凭证匹配与冷却写入同一事务，避免惩罚重新登录的账号。
 */
func (s *Server) recordCodeBuddyQuotaState(ctx context.Context, cfg *model.Config, res *fwResult, startedAt time.Time) bool {
	if !cfg.UsesCodeBuddyOAuth() || res.Status != http.StatusPaymentRequired {
		return false
	}
	now := time.Now()
	matched, until := codeBuddyFailureRecovery(res.Body, res.Header, res.Status, now)
	if !matched {
		return false
	}
	var duration time.Duration
	if !until.IsZero() {
		if s.cooldownManager.ChannelRecoveredSince(cfg.ID, startedAt) {
			return true
		}
		duration = until.Sub(now)
	}
	s.applyOAuthCredentialCooldown(ctx, cfg.ID, "CodeBuddy", cfg.GetAuthType(), cfg.OAuthCredential, res.Status, duration, oauthCooldownCredential)
	return true
}

/**
 * @brief 将明确的 CodeBuddy 业务错误转换为不包含上游回显信息的标准错误。
 * @param root 已校验的上游 JSON 对象。
 * @return 含业务码和明确时间提示的错误 JSON；未识别时为 nil。
 * @return 归一后的 HTTP 状态；未识别时为零。
 */
func normalizeCodeBuddyBusinessError(root gjson.Result) ([]byte, int) {
	node, code := codeBuddyBusinessNode(root, 6)
	status := codeBuddyBusinessStatus(code)
	if status == 0 {
		return nil, 0
	}
	body := map[string]any{
		"error":  map[string]any{"type": "upstream_error", "code": code, "message": fmt.Sprintf("CodeBuddy upstream business error %d", code)},
		"status": status,
	}
	if status != http.StatusUnauthorized {
		now := time.Now()
		if until := codeBuddyErrorResetAt(root, node, now); !until.IsZero() {
			body["resetAt"] = until.UnixMilli()
		}
		root.Get("headers").ForEach(func(name, value gjson.Result) bool {
			if strings.EqualFold(name.String(), "Retry-After") {
				retryAfter := value.String()
				if _, ok := util.ParseRetryAfter(http.Header{"Retry-After": {retryAfter}}, now); ok {
					body["headers"] = map[string]string{"Retry-After": retryAfter}
				}
				return false
			}
			return true
		})
	}
	errorBody, _ := json.Marshal(body)
	return errorBody, status
}

/**
 * @brief 归一 CodeBuddy SSE 别名及已识别的业务错误。
 * @param raw 原始完整 SSE 事件。
 * @return 归一后的事件；空数据、DONE 或无法解析的事件保持原样。
 * @details 尾部仅含用量、choices 缺失或为 null 的帧补空 choices 数组，满足 Chat Completions 流式转换契约。
 */
func normalizeCodeBuddySSEEvent(raw []byte) []byte {
	data := sseEventData(raw)
	if len(data) == 0 || bytes.Equal(data, sseDoneMarker) {
		return raw
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(data, &payload) != nil {
		return raw
	}
	root := gjson.ParseBytes(data)
	if errorBody, _ := normalizeCodeBuddyBusinessError(root); errorBody != nil {
		return append(append([]byte("data: "), errorBody...), '\n', '\n')
	}
	if code := root.Get("code"); code.Exists() && code.Int() != 0 {
		errorBody, _ := json.Marshal(map[string]any{"error": map[string]any{"type": "upstream_error", "code": code.Int(), "message": fmt.Sprintf("CodeBuddy upstream business error %d", code.Int())}})
		if code.Int() == 11128 {
			errorBody = setJSONValue(errorBody, "status", http.StatusBadRequest)
		}
		return append(append([]byte("data: "), errorBody...), '\n', '\n')
	}
	if isCodeBuddyInvocationRefused(data) {
		data = setJSONValue(data, "status", http.StatusBadRequest)
		return append(append([]byte("data: "), data...), '\n', '\n')
	}
	if root.Get("choices").Type == gjson.Null && root.Get("usage").IsObject() {
		payload["choices"] = json.RawMessage(`[]`)
	}
	var choices []map[string]json.RawMessage
	if json.Unmarshal(payload["choices"], &choices) != nil {
		return raw
	}
	// CodeBuddy's chat endpoint currently labels Chat Completions chunks as
	// "response". Normalize this provider-specific alias before the protocol
	// registry sees the event; otherwise the OpenAI -> Responses converter
	// rejects every chunk and the downstream response is empty.
	if root.Get("object").String() == "response" {
		payload["object"] = json.RawMessage(`"chat.completion.chunk"`)
	}
	for _, choice := range choices {
		var delta map[string]json.RawMessage
		if json.Unmarshal(choice["delta"], &delta) != nil || delta == nil {
			continue
		}
		for name, value := range delta {
			switch string(bytes.TrimSpace(value)) {
			case "null", `""`, "[]", "{}":
				delete(delta, name)
			}
		}
		choice["delta"], _ = json.Marshal(delta)
	}
	payload["choices"], _ = json.Marshal(choices)
	data, err := json.Marshal(payload)
	if err != nil {
		return raw
	}
	return append(append([]byte("data: "), data...), '\n', '\n')
}

type codeBuddyToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}
type codeBuddyChoice struct {
	role, finish       string
	content, reasoning strings.Builder
	tools              map[int]*codeBuddyToolCall
}

// collectCodeBuddyCompletion shares the application's bounded SSE reader and
// usage parser. It never writes a partial completion to the downstream client.
func collectCodeBuddyCompletion(ctx context.Context, reader io.Reader, onEvent func(*sseUsageParser)) ([]byte, *sseUsageParser, error) {
	return collectChatCompletion(ctx, reader, onEvent, normalizeCodeBuddySSEEvent, "CodeBuddy")
}

/**
 * @brief 将 Chat Completions SSE 聚合为完整 JSON 响应。
 * @param ctx 约束上游读取的请求上下文。
 * @param reader 上游 SSE 响应体。
 * @param onEvent 上游事件处理完毕后的可选回调。
 * @param normalize 适配供应商 SSE 格式的可选函数。
 * @param provider 用于诊断的供应商名称。
 * @return 聚合后的 JSON 响应，失败时为 nil。
 * @return 保留用量和终态的上游解析器。
 * @return 传输、解析或终态错误；无输出时为 util.ErrUpstreamEmptyResponse。
 */
func collectChatCompletion(ctx context.Context, reader io.Reader, onEvent func(*sseUsageParser), normalize func([]byte) []byte, provider string) ([]byte, *sseUsageParser, error) {
	parser := newSSEUsageParser("openai")
	choices := make(map[int]*codeBuddyChoice)
	var id, responseModel string
	var created int64
	var usage json.RawMessage
	var done bool
	total := 0
	consume := func(raw []byte) error {
		total += len(raw)
		if total > maxCodexNonStreamOutputBytes {
			return fmt.Errorf("%s completion exceeds output limit", provider)
		}
		if normalize != nil {
			raw = normalize(raw)
		}
		if err := parser.Feed(raw); err != nil {
			return err
		}
		if onEvent != nil {
			onEvent(parser)
		}
		if parser.GetLastError() != nil {
			return fmt.Errorf("%s upstream stream error", provider)
		}
		data := sseEventData(raw)
		if len(data) == 0 {
			return nil
		}
		if bytes.Equal(data, sseDoneMarker) {
			done = true
			return nil
		}
		var chunk struct {
			ID      string          `json:"id"`
			Model   string          `json:"model"`
			Created int64           `json:"created"`
			Usage   json.RawMessage `json:"usage"`
			Choices []struct {
				Index  int    `json:"index"`
				Finish string `json:"finish_reason"`
				Delta  struct {
					Role      string              `json:"role"`
					Content   string              `json:"content"`
					Reasoning string              `json:"reasoning_content"`
					ToolCalls []codeBuddyToolCall `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal(data, &chunk) != nil {
			return fmt.Errorf("invalid %s completion event", provider)
		}
		if chunk.ID != "" {
			id = chunk.ID
		}
		if chunk.Model != "" {
			responseModel = chunk.Model
		}
		if chunk.Created != 0 {
			created = chunk.Created
		}
		if len(chunk.Usage) > 0 && string(chunk.Usage) != "null" {
			usage = bytes.Clone(chunk.Usage)
		}
		for _, part := range chunk.Choices {
			choice := choices[part.Index]
			if choice == nil {
				choice = &codeBuddyChoice{role: "assistant", tools: make(map[int]*codeBuddyToolCall)}
				choices[part.Index] = choice
			}
			if part.Delta.Role != "" {
				choice.role = part.Delta.Role
			}
			choice.content.WriteString(part.Delta.Content)
			choice.reasoning.WriteString(part.Delta.Reasoning)
			if part.Finish != "" {
				choice.finish = part.Finish
			}
			for _, delta := range part.Delta.ToolCalls {
				call := choice.tools[delta.Index]
				if call == nil {
					call = &codeBuddyToolCall{Type: "function"}
					choice.tools[delta.Index] = call
				}
				if delta.ID != "" {
					call.ID = delta.ID
				}
				if delta.Type != "" {
					call.Type = delta.Type
				}
				call.Function.Name += delta.Function.Name
				call.Function.Arguments += delta.Function.Arguments
			}
		}
		return nil
	}
	err := streamTransformSSEEventsUntil(ctx, reader, discardHTTPResponseWriter{}, nil, func(raw []byte) ([][]byte, error) {
		return nil, consume(raw)
	}, func() bool { return done })
	if err != nil {
		return nil, parser, err
	}
	if !parser.HasStreamOutput() {
		return nil, parser, util.ErrUpstreamEmptyResponse
	}
	if len(choices) == 0 || !parser.IsStreamComplete() {
		return nil, parser, fmt.Errorf("%s stream ended without completion", provider)
	}
	indices := make([]int, 0, len(choices))
	for index := range choices {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	output := make([]any, 0, len(choices))
	for _, index := range indices {
		choice := choices[index]
		if choice.finish == "" {
			if !done {
				return nil, parser, fmt.Errorf("%s choice did not finish", provider)
			}
			choice.finish = "stop"
		}
		message := map[string]any{"role": choice.role, "content": choice.content.String()}
		if choice.reasoning.Len() > 0 {
			message["reasoning_content"] = choice.reasoning.String()
		}
		toolIndices := make([]int, 0, len(choice.tools))
		for index := range choice.tools {
			toolIndices = append(toolIndices, index)
		}
		sort.Ints(toolIndices)
		calls := make([]any, 0, len(toolIndices))
		for _, index := range toolIndices {
			call := choice.tools[index]
			calls = append(calls, map[string]any{"id": call.ID, "type": call.Type, "function": call.Function})
		}
		if len(calls) > 0 {
			message["tool_calls"] = calls
		}
		output = append(output, map[string]any{"index": index, "message": message, "finish_reason": choice.finish})
	}
	result := map[string]any{"id": id, "object": "chat.completion", "created": created, "model": responseModel, "choices": output}
	if len(usage) > 0 {
		result["usage"] = usage
	}
	body, err := json.Marshal(result)
	return body, parser, err
}

func (s *Server) handleCodeBuddyNonStream(reqCtx *requestContext, resp *http.Response, headers http.Header, w http.ResponseWriter, stats *streamReadStats) (*fwResult, float64, error) {
	return s.handleChatNonStream(reqCtx, resp, headers, w, stats, normalizeCodeBuddySSEEvent, "CodeBuddy")
}

/**
 * @brief 聚合已归一的 Chat SSE，并按客户端协议返回非流式结果或压缩摘要。
 * @param reqCtx 当前请求及协议转换上下文。
 * @param resp 上游响应，正文由调用方管理。
 * @param headers 待返回的上游响应头。
 * @param w 下游响应写入器。
 * @param stats 上游读取与首字节统计。
 * @param normalize 可选的事件归一函数；nil 表示事件已是标准 Chat SSE。
 * @param provider 用于错误与诊断的提供商名称。
 * @return 包含用量、终态和响应提交状态的转发结果。
 * @return 当前请求耗时，单位为秒。
 * @return 读取、协议转换、无成功摘要终态或下游写入错误。
 * @note 压缩摘要仅在收到成功终态时发布；写入响应后不得重放。
 */
func (s *Server) handleChatNonStream(reqCtx *requestContext, resp *http.Response, headers http.Header, w http.ResponseWriter, stats *streamReadStats, normalize func([]byte) []byte, provider string) (*fwResult, float64, error) {
	summaryFinished := false
	if reqCtx.responsesCompaction != nil {
		normalizeEvent := normalize
		normalize = func(raw []byte) []byte {
			normalized := raw
			if normalizeEvent != nil {
				normalized = normalizeEvent(raw)
			}
			if responsesCompactionSummaryComplete(protocol.OpenAI, sseEventData(normalized)) {
				summaryFinished = true
			}
			return normalized
		}
	}
	body, parser, err := collectChatCompletion(reqCtx.ctx, resp.Body, func(parser *sseUsageParser) {
		if shouldMarkUpstreamFirstByte(parser) {
			markFirstStreamResponse(reqCtx, stats)
		}
	}, normalize, provider)
	result := &fwResult{Status: resp.StatusCode, UpstreamStatus: resp.StatusCode, Header: headers, FirstByteTime: responseFirstByteSec(reqCtx, stats), BytesReceived: stats.totalBytes}
	populateFWResultFromUsageParser(result, parser)
	if result.SSEErrorEvent != nil {
		return result, reqCtx.Duration().Seconds(), nil
	}
	if err != nil {
		if !isClientDisconnectError(err) {
			result.StreamDiagMsg = err.Error()
		}
		return result, reqCtx.Duration().Seconds(), err
	}
	if reqCtx.responsesCompaction != nil {
		// The ordinary collector permits [DONE] without a finish_reason. A
		// context capsule must only be produced after an actual successful stop.
		if !parser.IsStreamComplete() || !summaryFinished {
			result.StreamDiagMsg = provider + " compaction summary ended without a successful stop"
			return result, reqCtx.Duration().Seconds(), errors.New(result.StreamDiagMsg)
		}
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.Header = headers.Clone()
		resp.Header.Set("Content-Type", "application/json")
		resp.Header.Del("Content-Encoding")
		resp.Header.Del("Content-Length")
		resp.ContentLength = int64(len(body))
		return s.handleTranslatedNonStreamSuccessResponse(reqCtx, resp, resp.Header, w, string(protocol.OpenAI), stats)
	}
	plan := reqCtx.transformPlan
	if plan.NeedsTransform {
		body, err = s.protocolRegistry.TranslateResponseNonStream(reqCtx.ctx, protocol.OpenAI, plan.ClientProtocol, plan.ResponseModel(), plan.OriginalBody, plan.TranslatedBody, body)
		if err != nil {
			return result, reqCtx.Duration().Seconds(), err
		}
	}
	headers = headers.Clone()
	headers.Set("Content-Type", "application/json")
	headers.Del("Content-Length")
	headers.Del("Content-Encoding")
	disableResponseWriteTimeout(w, provider+"非流式")
	filterAndWriteResponseHeaders(w, headers)
	w.WriteHeader(resp.StatusCode)
	_, err = w.Write(body)
	result.ResponseCommitted = true
	return result, reqCtx.Duration().Seconds(), err
}
