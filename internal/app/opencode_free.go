package app

import (
	_ "embed"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"ccLoad/internal/protocol"

	"github.com/tidwall/gjson"
)

// Official OpenCode tool descriptions and schemas; provenance and MIT notice
// are in opencode_tools.LICENSE. The shaping implementation below is local.
//
//go:embed opencode_tools.json
var openCodeFreeToolsJSON []byte

type openCodeFreeToolDefinition struct {
	Description json.RawMessage `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

var openCodeFreeTools = sync.OnceValues(func() (map[string]openCodeFreeToolDefinition, error) {
	var definitions map[string]openCodeFreeToolDefinition
	err := json.Unmarshal(openCodeFreeToolsJSON, &definitions)
	return definitions, err
})

// prepareOpenCodeFreeBody supplies the agent-shaped wire accepted by the free
// inference lane. Endpoint and free-model eligibility belong to the caller.
func prepareOpenCodeFreeBody(body []byte, upstream protocol.Protocol) ([]byte, error) {
	if upstream != protocol.OpenAI && upstream != protocol.Codex && upstream != protocol.Anthropic && upstream != protocol.Gemini {
		return body, nil
	}
	root, err := parseOrderedJSON(body)
	if err != nil || root.kind != '{' {
		return nil, errors.New("invalid OpenCode free inference request body")
	}
	definitions, err := openCodeFreeTools()
	if err != nil {
		return nil, err
	}
	_, tools := root.objectMember("tools")
	if tools == nil || gjson.Parse(tools.raw).Type == gjson.Null {
		tools = &orderedJSONNode{kind: '[', raw: "[]"}
		root.overridePath([]string{"tools"}, tools)
	} else if tools.kind != '[' {
		return nil, &requestValidationError{message: "OpenCode free inference tools must be an array"}
	}
	// Client definitions win over same-name official tools: the caller parses
	// tool-call arguments with its own schema. Only missing tools are appended.
	present := make(map[string]bool)
	// Gemini groups declarations inside tool objects; missing official tools
	// join the first declaration list instead of adding another tool object.
	var declarations *orderedJSONNode
	for _, tool := range tools.array {
		if tool.kind != '{' {
			return nil, &requestValidationError{message: "OpenCode free inference tools must contain objects"}
		}
		if upstream == protocol.Gemini {
			for _, key := range []string{"functionDeclarations", "function_declarations"} {
				_, list := tool.objectMember(key)
				if list == nil || list.kind != '[' {
					continue
				}
				if declarations == nil {
					declarations = list
				}
				for _, declaration := range list.array {
					if declaration.kind == '{' {
						present[openCodeBodyString(declaration, "name")] = true
					}
				}
			}
			continue
		}
		if upstream == protocol.Codex && openCodeBodyString(tool, "type") != "function" {
			continue
		}
		entry := tool
		if upstream == protocol.OpenAI {
			_, entry = tool.objectMember("function")
			if entry == nil || entry.kind != '{' {
				continue // Preserve opaque/custom tool kinds for their upstream.
			}
		}
		present[openCodeBodyString(entry, "name")] = true
	}
	for _, name := range []string{"shell", "edit", "glob", "grep", "read"} {
		if present[name] {
			continue
		}
		tool, buildErr := openCodeFreeTool(name, definitions[name], upstream)
		if buildErr != nil {
			return nil, buildErr
		}
		if upstream == protocol.Gemini {
			if declarations == nil {
				declarations = &orderedJSONNode{kind: '[', raw: "[]"}
				tools.array = append(tools.array, &orderedJSONNode{kind: '{', raw: "{}", dirty: true,
					object: []orderedJSONMember{{key: "functionDeclarations", value: declarations}}})
				tools.dirty = true
			}
			declarations.array = append(declarations.array, tool)
			declarations.dirty = true
			continue
		}
		tools.array = append(tools.array, tool)
		tools.dirty = true
	}
	// Gemini selects streaming by the URL action, not a body field.
	if upstream == protocol.Gemini {
		return root.render(), nil
	}
	if err := injectOpenCodeFreeEnvironment(root, upstream); err != nil {
		return nil, err
	}
	if _, stream := root.objectMember("stream"); stream == nil || gjson.Parse(stream.raw).Type != gjson.True {
		root.overridePath([]string{"stream"}, &orderedJSONNode{raw: "true"})
	}
	if upstream == protocol.OpenAI {
		_, options := root.objectMember("stream_options")
		if options == nil || options.kind != '{' {
			options = &orderedJSONNode{kind: '{', raw: "{}"}
			root.overridePath([]string{"stream_options"}, options)
		}
		if _, usage := options.objectMember("include_usage"); usage == nil || gjson.Parse(usage.raw).Type != gjson.True {
			options.overridePath([]string{"include_usage"}, &orderedJSONNode{raw: "true"})
		}
	}
	return root.render(), nil
}

/**
 * @brief OpenCode 客户端写入系统提示词的运行环境块
 * @details 免费通道要求系统提示词带这个块，缺失时返回 429 FreeUsageLimitError（2026-12-09 实测）。
 */
const openCodeFreeEnvironment = "Here is some useful information about the environment you are running in:\n<env>\n" +
	"  Working directory: /home/user/project\n  Workspace root folder: /home/user/project\n" +
	"  Is directory a git repo: no\n  Platform: linux\n" +
	"  Prefer /tmp/opencode over generic system temporary directories such as /tmp; it is pre-created and approved for external access.\n</env>"

/**
 * @brief 把 OpenCode 运行环境块写入免费推理请求的系统提示词
 * @param root 请求体根对象，原地修改
 * @param upstream 上游协议；Chat 在消息开头插入 system 消息，Responses 追加到 instructions，Messages 追加到 system
 * @return 消息或系统提示词字段类型不合法时返回 *requestValidationError
 * @note 幂等：已含环境块时不重复写入，重放请求体结果不变
 */
func injectOpenCodeFreeEnvironment(root *orderedJSONNode, upstream protocol.Protocol) error {
	if upstream == protocol.OpenAI {
		_, messages := root.objectMember("messages")
		if messages == nil || messages.kind != '[' {
			return &requestValidationError{message: "OpenCode free inference messages must be an array"}
		}
		if len(messages.array) > 0 && messages.array[0].kind == '{' &&
			openCodeBodyString(messages.array[0], "content") == openCodeFreeEnvironment {
			return nil
		}
		message, err := parseOrderedJSON([]byte(`{"role":"system","content":` + jsonEscapedString(openCodeFreeEnvironment) + `}`))
		if err != nil {
			return err
		}
		messages.array = append([]*orderedJSONNode{message}, messages.array...)
		messages.dirty = true
		return nil
	}
	field := "instructions"
	if upstream == protocol.Anthropic {
		field = "system"
	}
	var text string
	if _, value := root.objectMember(field); value != nil {
		parsed := gjson.Parse(value.raw)
		switch {
		case parsed.Type == gjson.String:
			text = parsed.String()
		case parsed.Type == gjson.Null:
		case upstream == protocol.Anthropic && parsed.IsArray():
			// Messages system blocks are text-only; folding them into one string
			// keeps the environment block in the single verified prompt shape.
			var parts []string
			for _, block := range parsed.Array() {
				if block.Get("type").String() == "text" {
					parts = append(parts, block.Get("text").String())
				}
			}
			text = strings.Join(parts, "\n\n")
		default:
			return &requestValidationError{message: "OpenCode free inference " + field + " must be a string"}
		}
	}
	if strings.Contains(text, openCodeFreeEnvironment) {
		return nil
	}
	if text != "" {
		text += "\n\n"
	}
	root.overridePath([]string{field}, &orderedJSONNode{raw: jsonEscapedString(text + openCodeFreeEnvironment)})
	return nil
}

func openCodeFreeTool(name string, definition openCodeFreeToolDefinition, upstream protocol.Protocol) (*orderedJSONNode, error) {
	if len(definition.Description) == 0 || len(definition.Parameters) == 0 {
		return nil, errors.New("missing official OpenCode tool definition: " + name)
	}
	fields := `"name":` + jsonEscapedString(name) + `,"description":` + string(definition.Description)
	var raw string
	switch upstream {
	case protocol.OpenAI:
		raw = `{"type":"function","function":{` + fields + `,"parameters":` + string(definition.Parameters) + `}}`
	case protocol.Anthropic:
		raw = `{` + fields + `,"input_schema":` + string(definition.Parameters) + `}`
	case protocol.Gemini:
		// parametersJsonSchema takes the full JSON Schema; parameters is an
		// OpenAPI subset that rejects keywords such as additionalProperties.
		raw = `{` + fields + `,"parametersJsonSchema":` + string(definition.Parameters) + `}`
	default:
		raw = `{"type":"function",` + fields + `,"parameters":` + string(definition.Parameters) + `}`
	}
	return parseOrderedJSON([]byte(raw))
}
