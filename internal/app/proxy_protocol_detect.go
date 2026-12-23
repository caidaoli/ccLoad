package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"ccLoad/internal/protocol"
	chatresponses "ccLoad/internal/protocol/cliproxy/openai/openai/responses"

	"github.com/bytedance/sonic"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	clientProtocolContextKey = "ccLoad.clientProtocol"
	clientPathContextKey     = "ccLoad.clientPath"
)

func captureClientRequestMetadata() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(clientProtocolContextKey, detectClientProtocolFromPath(c.Request.URL.Path))
		c.Set(clientPathContextKey, c.Request.URL.Path)
		c.Next()
	}
}

func captureDashboardProxyMetadata() gin.HandlerFunc {
	return func(c *gin.Context) {
		path := strings.TrimPrefix(c.Request.URL.Path, "/dashboard")
		if path == "" {
			path = "/"
		}
		c.Request.URL.Path = path
		c.Set(clientProtocolContextKey, detectClientProtocolFromPath(path))
		c.Set(clientPathContextKey, path)
		c.Next()
	}
}

func clientRequestMetadata(c *gin.Context) (protocol.Protocol, string) {
	clientProtocol, _ := c.Get(clientProtocolContextKey)
	clientPath, _ := c.Get(clientPathContextKey)

	p, _ := clientProtocol.(protocol.Protocol)
	path, _ := clientPath.(string)
	if path == "" {
		path = c.Request.URL.Path
	}
	if p == "" {
		p = detectClientProtocolFromPath(path)
	}
	return p, path
}

func detectClientProtocolFromPath(path string) protocol.Protocol {
	switch protocol.DetectRequestFamily(path) {
	case protocol.RequestFamilyMessages, protocol.RequestFamilyCountTokens:
		return protocol.Anthropic
	case protocol.RequestFamilyResponses, protocol.RequestFamilyAlphaSearch:
		return protocol.Codex
	case protocol.RequestFamilyChatCompletions,
		protocol.RequestFamilyCompletions,
		protocol.RequestFamilyEmbeddings,
		protocol.RequestFamilyImages:
		return protocol.OpenAI
	case protocol.RequestFamilyGenerateContent:
		return protocol.Gemini
	case protocol.RequestFamilySystemOne:
		return protocol.SystemOne
	default:
		return ""
	}
}

func validateClientBodyMatchesProtocol(clientProtocol protocol.Protocol, body []byte) error {
	if clientProtocol == protocol.OpenAI || !looksLikeOpenAIChatCompletionsBody(body) {
		return nil
	}
	return fmt.Errorf("request body looks like OpenAI chat completions but path uses %s protocol", clientProtocol)
}

func sanitizeCodexAlphaSearchBody(body []byte) []byte {
	if !gjson.ParseBytes(body).IsObject() {
		return body
	}

	updated := body
	for _, field := range []string{"prompt_cache_key", "prompt_cache_retention"} {
		if !gjson.GetBytes(updated, field).Exists() {
			continue
		}
		var err error
		updated, err = sjson.DeleteBytes(updated, field)
		if err != nil {
			return body
		}
	}
	return updated
}

// multimodalMarkerWords 是跨协议的多模态特征词。请求体不含任何一个词时
// 纯文本请求零 JSON 解析直接返回；命中才进入 gjson 精确判定。字节短路允许
// 误触发（正文恰好提到 "image"、"file" 之类），但不允许漏掉任何协议的真实标记。
var multimodalMarkerWords = [][]byte{
	[]byte("image"),       // Anthropic image / OpenAI image_url / Codex input_image
	[]byte("document"),    // Anthropic document
	[]byte("video_url"),   // OpenAI video_url
	[]byte("input_audio"), // OpenAI input_audio
	[]byte("file"),        // OpenAI file / Codex input_file / Gemini fileData/file_data
	[]byte("inline"),      // Gemini inlineData / inline_data
}

var (
	anthropicNonTextTypes = map[string]bool{"image": true, "document": true}
	openaiNonTextTypes    = map[string]bool{"image_url": true, "video_url": true, "input_audio": true, "file": true}
	codexNonTextTypes     = map[string]bool{"input_image": true, "input_file": true}
	// Gemini 的 part 没有 type tag，只能按字段存在性判定；camelCase 与 snake_case
	// 两种写法都要试（协议转换器的双向来源都见过）。
	geminiNonTextKeys = []string{"inlineData", "inline_data", "fileData", "file_data"}
)

/**
 * @brief 在转换器折叠原始附件前识别 Cursor Local Agent 无法读取的媒体。
 * @param client 源协议，空协议及 Chat、Anthropic 均使用 messages。
 * @param body 客户端协议的原始输入。
 * @return 首个不支持的附件类型；纯文本或可传递的图片返回空串。
 */
func cursorUnsupportedAttachment(client protocol.Protocol, body []byte) string {
	root := gjson.ParseBytes(body)
	var unsupported string
	inspect := func(part gjson.Result) bool {
		typ := part.Get("type").Str
		switch typ {
		case "document", "file", "input_file", "input_audio", "video_url", "input_video":
			unsupported = typ
		case "input_image", "image_url":
			if part.Get("file_id").Exists() && !part.Get("image_url").Exists() {
				unsupported = "file-backed image"
			}
		case "image":
			if part.Get("source.type").Str == "file" || part.Get("source.file_id").Exists() {
				unsupported = "file-backed image"
			}
		}
		return unsupported != ""
	}
	if client == protocol.Gemini {
		inspectGemini := func(part gjson.Result) bool {
			for _, key := range geminiNonTextKeys {
				data := part.Get(key)
				if !data.Exists() {
					continue
				}
				mime := data.Get("mimeType").Str
				if mime == "" {
					mime = data.Get("mime_type").Str
				}
				if !strings.HasPrefix(strings.ToLower(mime), "image/") {
					unsupported = key
					return true
				}
			}
			return false
		}
		visitGeminiParts(root, inspectGemini)
		return unsupported
	}
	messages := root.Get("messages")
	if client == protocol.Codex {
		messages = root.Get("input")
	}
	forEachJSONValue(messages, 0, func(message gjson.Result) bool {
		switch message.Get("type").Str {
		case "function_call_output", "custom_tool_call_output":
			return forEachJSONValue(message.Get("output"), 0, inspect)
		}
		return forEachJSONValue(message.Get("content"), 0, func(part gjson.Result) bool {
			if part.Get("type").Str == "tool_result" {
				return forEachJSONValue(part.Get("content"), 0, inspect)
			}
			return inspect(part)
		})
	})
	return unsupported
}

/**
 * @brief 按客户端协议判断原始请求是否携带图片、文件或其他非文本块。
 * @param clientProtocol 已按请求路径验证的客户端协议。
 * @param body 客户端的原始请求。
 * @return 消息或该协议支持的工具结果中含有非文本内容时为 true。
 */
func requestHasNonTextContent(clientProtocol protocol.Protocol, body []byte) bool {
	// Tool result types and stringified image parts can be JSON-escaped.
	if clientProtocol == protocol.Codex &&
		(bytes.Contains(body, []byte("call_output")) || bytes.Contains(body, []byte(`\u`))) &&
		hasCodexToolOutputMedia(body) {
		return true
	}
	for _, marker := range multimodalMarkerWords {
		if bytes.Contains(body, marker) {
			switch clientProtocol {
			case protocol.Anthropic:
				if hasNonTextType(body, "messages.#.content.#.type", anthropicNonTextTypes) ||
					hasNonTextType(body, "messages.#.content.#.content.#.type", anthropicNonTextTypes) {
					return true
				}
			case protocol.OpenAI:
				if hasNonTextType(body, "messages.#.content.#.type", openaiNonTextTypes) ||
					hasNonTextType(body, "messages.#.content.type", openaiNonTextTypes) {
					return true
				}
			case protocol.Codex:
				if hasNonTextType(body, "input.#.content.#.type", codexNonTextTypes) ||
					hasNonTextType(body, "input.#.content.type", codexNonTextTypes) {
					return true
				}
			case protocol.Gemini:
				if hasGeminiNonTextPart(body) {
					return true
				}
			}
			// 该 marker 只是候选，某个协议分支未命中不代表整体是纯文本：body 里
			// 可能还包含其它 marker 词，得让外层循环继续匹配下一种 marker。
		}
	}
	return false
}

/**
 * @brief 检查 Responses 历史中的函数或自定义工具结果是否携带图片或文件。
 * @param body 客户端的 Responses 请求。
 * @return 工具结果包含媒体块或可解包的字符串化图片数组时为 true。
 */
func hasCodexToolOutputMedia(body []byte) bool {
	for _, item := range parseJSONBytesNoCopy(body).Get("input").Array() {
		switch item.Get("type").Str {
		case "function_call_output", "custom_tool_call_output":
			output := item.Get("output")
			if output.Type == gjson.String {
				if chatresponses.StringifiedToolOutputHasImage(output.Str) {
					return true
				}
				continue
			}
			for _, part := range output.Array() {
				switch part.Get("type").Str {
				case "input_image", "image_url", "input_file", "file":
					return true
				}
			}
		}
	}
	return false
}

// forEachJSONValue 递归展开嵌套数组，对每个非数组值调用 visit；visit 返回 true
// 表示命中，立即停止全部遍历并返回 true，全部未命中返回 false。`#` 组装的路径
// （如 messages.#.content.#.type）会产生多层嵌套数组，gjson 的 @flatten 对这些
// 结构不压平，必须自递归。
func forEachJSONValue(result gjson.Result, depth int, visit func(gjson.Result) bool) bool {
	if depth > jsonWalkMaxDepth {
		return visit(result)
	}
	if !result.IsArray() {
		return visit(result)
	}
	found := false
	result.ForEach(func(_, child gjson.Result) bool {
		found = forEachJSONValue(child, depth+1, visit)
		return !found
	})
	return found
}

// hasNonTextType 沿 gjson 路径收集 type 值，命中目标集合立即停止遍历。
func hasNonTextType(body []byte, path string, tags map[string]bool) bool {
	return forEachJSONValue(gjson.GetBytes(body, path), 0, func(value gjson.Result) bool {
		return tags[value.String()]
	})
}

// hasGeminiNonTextPart 逐 part 检查四个字段名。Gemini 的 part 没有 type tag，
// 只能按字段存在性判定；对 `#` 聚合路径做 Exists() 会因 gjson 把空命中返回成
// `[]`/`[[]]`（JSON 数组）而恒真，所以必须落到单个 part 对象上逐个查。
// functionResponse.parts 承载工具返回的截图/文件（形状同顶层 part），与 Anthropic
// tool_result 嵌套 content 对应，同样计入。
func hasGeminiNonTextPart(body []byte) bool {
	return visitGeminiParts(gjson.ParseBytes(body), geminiMediaPart)
}

/**
 * @brief 检查 Gemini 的消息和函数结果中的媒体块。
 * @param root Gemini 请求对象。
 * @param visit 检查一个 part，命中时结束遍历。
 * @return 是否找到匹配的 part。
 */
func visitGeminiParts(root gjson.Result, visit func(gjson.Result) bool) bool {
	return forEachJSONValue(root.Get("contents"), 0, func(content gjson.Result) bool {
		return forEachJSONValue(content.Get("parts"), 0, func(part gjson.Result) bool {
			if visit(part) {
				return true
			}
			for _, path := range []string{"functionResponse.parts", "function_response.parts"} {
				if forEachJSONValue(part.Get(path), 0, visit) {
					return true
				}
			}
			return false
		})
	})
}

func geminiMediaPart(part gjson.Result) bool {
	for _, key := range geminiNonTextKeys {
		if part.Get(key).Exists() {
			return true
		}
	}
	return false
}

func looksLikeOpenAIChatCompletionsBody(body []byte) bool {
	root := parseJSONBytesNoCopy(body)
	if !root.IsObject() {
		return false
	}
	var messages, tools, toolChoice gjson.Result
	hasOpenAIField := false
	root.ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "messages":
			messages = value
		case "tools":
			tools = value
		case "tool_choice":
			toolChoice = value
		case "response_format",
			"stream_options",
			"prompt_cache_key",
			"parallel_tool_calls",
			"max_completion_tokens",
			"reasoning_effort",
			"frequency_penalty",
			"presence_penalty",
			"seed":
			hasOpenAIField = true
		}
		return true
	})
	if !messages.Exists() {
		return false
	}
	return hasOpenAIField ||
		isOpenAITools(json.RawMessage(tools.Raw)) ||
		isOpenAIToolChoice(json.RawMessage(toolChoice.Raw)) ||
		hasOpenAIMessageOnlyFields(messages)
}

func isOpenAITools(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var tools []map[string]json.RawMessage
	if err := sonic.Unmarshal(raw, &tools); err != nil {
		return false
	}
	for _, tool := range tools {
		if hasRawKey(tool, "function") || rawStringValue(tool["type"]) == "function" {
			return true
		}
	}
	return false
}

func isOpenAIToolChoice(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var choice string
	if err := sonic.Unmarshal(raw, &choice); err == nil {
		return choice == "none" || choice == "auto" || choice == "required"
	}
	var obj map[string]json.RawMessage
	if err := sonic.Unmarshal(raw, &obj); err != nil {
		return false
	}
	return rawStringValue(obj["type"]) == "function" || hasRawKey(obj, "function")
}

/**
 * @brief 判断消息是否带有 OpenAI Chat 专有的角色或字段
 * @param messages 请求的 messages 成员
 * @return 任一消息使用 developer/tool 角色或携带工具调用、推理字段时为 true
 */
func hasOpenAIMessageOnlyFields(messages gjson.Result) bool {
	if !messages.IsArray() {
		return false
	}
	// 逐条查找字段要扫完每条消息，先排除整段都没出现的字段名。
	fields := slices.DeleteFunc([]string{"tool_calls", "tool_call_id", "reasoning_content"}, func(field string) bool {
		return !strings.Contains(messages.Raw, `"`+field+`"`)
	})
	found := false
	messages.ForEach(func(_, message gjson.Result) bool {
		switch message.Get("role").Str {
		case "developer", "tool":
			found = true
		}
		found = found || slices.ContainsFunc(fields, func(field string) bool { return message.Get(field).Exists() })
		return !found
	})
	return found
}

func hasRawKey(m map[string]json.RawMessage, key string) bool {
	_, ok := m[key]
	return ok
}

func rawStringValue(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value string
	_ = sonic.Unmarshal(raw, &value)
	return value
}
