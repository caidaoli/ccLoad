// Package openai provides utilities to translate OpenAI Chat Completions
// request JSON into OpenAI Responses API request JSON using gjson/ojson.
// It supports tools, multimodal text/image inputs, and Structured Outputs.
// The package handles the conversion of OpenAI API requests into the format
// expected by the OpenAI Responses API, including proper mapping of messages,
// tools, and generation parameters.
package chat_completions

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"

	applypatch "ccLoad/internal/protocol/cliproxy/applypatch"
	translatorcommon "ccLoad/internal/protocol/cliproxy/common"

	"github.com/MoeForge/moego/ojson"
)

// ConvertOpenAIRequestToCodex converts an OpenAI Chat Completions request JSON
// into an OpenAI Responses API request JSON. The transformation follows the
// examples defined in docs/2.md exactly, including tools, multi-turn dialog,
// multimodal text/image handling, and Structured Outputs mapping.
//
// Parameters:
//   - modelName: The name of the model to use for the request
//   - rawJSON: The raw JSON request data from the OpenAI Chat Completions API
//   - stream: A boolean indicating if the request is for a streaming response
//
// Returns:
//   - []byte: The transformed request data in OpenAI Responses API format
func ConvertOpenAIRequestToCodex(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	return convertOpenAIRequestToCodex(modelName, inputRawJSON, stream)

}

// convertOpenAIRequestToCodex also reports a file, audio or video part Responses cannot
// receive when it leaves a user turn with nothing to send.
func convertOpenAIRequestToCodex(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	rawJSON := inputRawJSON
	var drops translatorcommon.UserTurnDrops
	root := ojson.ParseBytes(rawJSON)
	tools := root.Get("tools")
	toolResults := tools.Array()
	webSearchOptions := root.Get("web_search_options")
	// Start with empty JSON object
	out := []byte(`{"instructions":""}`)

	// Stream must be set to true
	out, _ = ojson.SetBytes(out, "stream", stream)

	for _, path := range []string{"max_completion_tokens", "max_tokens", "max_output_tokens"} {
		if v := root.Get(path); v.Type == ojson.Number {
			out, _ = ojson.SetBytes(out, "max_output_tokens", v.Int())
			break
		}
	}

	// Map reasoning effort
	if v := ojson.GetBytes(rawJSON, "reasoning_effort"); v.Type == ojson.String && strings.TrimSpace(v.String()) != "" {
		out, _ = ojson.SetBytes(out, "reasoning.effort", strings.TrimSpace(v.String()))
	} else {
		out, _ = ojson.SetBytes(out, "reasoning.effort", "medium")
	}
	if serviceTier := translatorcommon.NormalizeCodexServiceTier(root.Get("service_tier")); serviceTier != "" {
		out, _ = ojson.SetBytes(out, "service_tier", serviceTier)
	}
	out, _ = ojson.SetBytes(out, "parallel_tool_calls", ojson.GetBytes(rawJSON, "parallel_tool_calls").Type != ojson.False)
	// OpenAI documents reasoning summaries as explicit opt-in output. Leave
	// reasoning.summary to the source request's canonical summary intent instead
	// of coupling it to reasoning effort.
	out, _ = ojson.SetBytes(out, "include", []string{"reasoning.encrypted_content"})

	// Model
	out, _ = ojson.SetBytes(out, "model", modelName)

	// Build request-local tool metadata and name shortening map.
	originalToolNameMap := map[string]string{}
	customToolNames := map[string]struct{}{}
	functionToolNames := map[string]struct{}{}
	{
		if tools.IsArray() && len(toolResults) > 0 {
			for _, tool := range toolResults {
				switch tool.Get("type").String() {
				case "function":
					functionToolNames[tool.Get("function.name").String()] = struct{}{}
				case "custom":
					customToolNames[chatCustomToolName(tool)] = struct{}{}
				}
			}
			// A normalized function envelope cannot disambiguate declarations that share a name.
			// Preserve function behavior for such ambiguous names.
			for name := range functionToolNames {
				delete(customToolNames, name)
			}
		}
		allNames := collectRequestToolNames(rawJSON)
		if len(allNames) > 0 {
			originalToolNameMap = buildShortNameMap(allNames)
		}
	}

	resolveToolCall := func(toolCall ojson.Result) (callType, name, input string, valid bool) {
		switch toolCall.Get("type").String() {
		case "custom":
			return "custom", toolCall.Get("custom.name").String(), toolCall.Get("custom.input").String(), true
		case "function":
			name = toolCall.Get("function.name").String()
			callType = "function"
			if _, custom := customToolNames[name]; custom {
				callType = "custom"
			}
			input = toolCall.Get("function.arguments").String()
			if callType == "custom" && strings.TrimSpace(name) == "apply_patch" {
				// Only normalized function history carries the JSON envelope. Explicit custom input is raw.
				if unwrapped, errUnwrap := applypatch.UnwrapInput(input); errUnwrap == nil {
					input = unwrapped
				}
			}
			return callType, name, input, true
		default:
			return "", "", "", false
		}
	}

	// Extract system instructions from first system message (string or text object)
	messages := ojson.GetBytes(rawJSON, "messages")
	if messages.IsArray() {
		var instructions []string
		messages.ForEach(func(_, message ojson.Result) bool {
			role := message.Get("role").String()
			if role != "system" && role != "developer" {
				return true
			}
			content := message.Get("content")
			switch {
			case content.Type == ojson.String:
				if content.String() != "" {
					instructions = append(instructions, content.String())
				}
			case content.IsObject() && content.Get("type").String() == "text":
				if text := content.Get("text").String(); text != "" {
					instructions = append(instructions, text)
				}
			case content.IsArray():
				content.ForEach(func(_, part ojson.Result) bool {
					if part.Get("type").String() == "text" {
						if text := part.Get("text").String(); text != "" {
							instructions = append(instructions, text)
						}
					}
					return true
				})
			}
			return true
		})
		if len(instructions) > 0 {
			out, _ = ojson.SetBytes(out, "instructions", strings.Join(instructions, "\n"))
		}
	}
	type pendingToolCall struct {
		callID       string
		sourceCallID string
		callType     string
		consumed     bool
	}
	var batchPendingToolCalls []*pendingToolCall
	var batchAmbiguousToolCallIDs map[string]struct{}
	explicitPendingBySourceID := map[string]*pendingToolCall{}
	explicitPendingByCallID := map[string]*pendingToolCall{}
	ambiguousExplicitIDs := map[string]struct{}{}
	usedCallIDs := map[string]struct{}{}

	removeExplicitPending := func(call *pendingToolCall) {
		if explicitPendingBySourceID[call.sourceCallID] == call {
			delete(explicitPendingBySourceID, call.sourceCallID)
		}
		if explicitPendingByCallID[call.callID] == call {
			delete(explicitPendingByCallID, call.callID)
		}
	}
	markExplicitIDAmbiguous := func(sourceID, callID string) {
		if prev := explicitPendingBySourceID[sourceID]; prev != nil {
			ambiguousExplicitIDs[prev.callID] = struct{}{}
			removeExplicitPending(prev)
		}
		if prev := explicitPendingByCallID[callID]; prev != nil {
			ambiguousExplicitIDs[prev.sourceCallID] = struct{}{}
			removeExplicitPending(prev)
		}
		ambiguousExplicitIDs[sourceID] = struct{}{}
		ambiguousExplicitIDs[callID] = struct{}{}
	}

	// Build input from messages, handling all message types including tool calls
	out, _ = ojson.SetRawBytes(out, "input", []byte(`[]`))
	inputItems := translatorcommon.NewRawArrayItems(messages.Get("#").Int())
	if messages.IsArray() {
		arr := messages.Array()
		// Reserve explicit IDs before shortening or synthesizing IDs in any batch.
		for _, msg := range arr {
			if msg.Get("role").String() != "assistant" {
				continue
			}
			for _, tc := range msg.Get("tool_calls").Array() {
				tcType := tc.Get("type").String()
				if tcType != "function" && tcType != "custom" {
					continue
				}
				if id := tc.Get("id").String(); id != "" {
					usedCallIDs[id] = struct{}{}
				}
			}
		}
		for i := 0; i < len(arr); i++ {
			m := arr[i]
			role := m.Get("role").String()
			if role == "system" || role == "developer" {
				continue
			}

			switch role {
			case "tool":
				// Handle tool response messages as top-level tool call output objects.
				toolCallID := m.Get("tool_call_id").String()
				if _, ambiguous := batchAmbiguousToolCallIDs[toolCallID]; ambiguous {
					continue
				}

				var pendingCall *pendingToolCall
				for _, candidate := range batchPendingToolCalls {
					if !candidate.consumed && (toolCallID == "" || candidate.sourceCallID == toolCallID || candidate.callID == toolCallID) {
						pendingCall = candidate
						break
					}
				}
				if pendingCall == nil && toolCallID != "" {
					if _, ambiguous := ambiguousExplicitIDs[toolCallID]; !ambiguous {
						pendingCall = explicitPendingBySourceID[toolCallID]
						if pendingCall == nil {
							pendingCall = explicitPendingByCallID[toolCallID]
						}
					}
				}
				if pendingCall == nil {
					continue
				}
				pendingCall.consumed = true
				removeExplicitPending(pendingCall)
				toolCallID = pendingCall.callID
				outputType := "function_call_output"
				if pendingCall.callType == "custom" {
					outputType = "custom_tool_call_output"
				}

				toolOutput := []byte(`{}`)
				toolOutput, _ = ojson.SetBytes(toolOutput, "type", outputType)
				toolOutput, _ = ojson.SetBytes(toolOutput, "call_id", toolCallID)
				toolOutput = setToolCallOutputContent(toolOutput, m.Get("content"))
				inputItems = append(inputItems, toolOutput)

			default:
				// ID-less outputs and generated IDs only match the current batch.
				batchPendingToolCalls = nil
				batchAmbiguousToolCallIDs = nil

				// Handle regular messages
				msg := []byte(`{}`)
				msg, _ = ojson.SetBytes(msg, "type", "message")
				if role == "system" {
					msg, _ = ojson.SetBytes(msg, "role", "developer")
				} else {
					msg, _ = ojson.SetBytes(msg, "role", role)
				}

				contentItems := make([][]byte, 0, 4)
				// Counts the parts this user turn really sends; an empty text part does not.
				turnSendable := 0

				// Handle regular content
				c := m.Get("content")
				if c.Exists() && c.Type == ojson.String && c.String() != "" {
					turnSendable++
					// Single string content
					partType := "input_text"
					if role == "assistant" {
						partType = "output_text"
					}
					part := []byte(`{}`)
					part, _ = ojson.SetBytes(part, "type", partType)
					part, _ = ojson.SetBytes(part, "text", c.String())
					contentItems = append(contentItems, part)
				} else if c.Exists() && c.IsArray() {
					items := c.Array()
					for j := 0; j < len(items); j++ {
						it := items[j]
						t := it.Get("type").String()
						switch t {
						case "text":
							partType := "input_text"
							if role == "assistant" {
								partType = "output_text"
							}
							part := []byte(`{}`)
							part, _ = ojson.SetBytes(part, "type", partType)
							part, _ = ojson.SetBytes(part, "text", it.Get("text").String())
							contentItems = append(contentItems, part)
							if it.Get("text").String() != "" {
								turnSendable++
							}
						case "image_url":
							// Map image inputs to input_image for Responses API
							if role == "user" {
								part := []byte(`{}`)
								part, _ = ojson.SetBytes(part, "type", "input_image")
								if u := it.Get("image_url.url"); u.Exists() {
									part, _ = ojson.SetBytes(part, "image_url", u.String())
								}
								contentItems = append(contentItems, part)
								turnSendable++
							}
						case "file":
							if role == "user" {
								if part, ok := codexInputFilePart(it); ok {
									contentItems = append(contentItems, part)
									turnSendable++
								} else {
									drops.Drop(t)
								}
							}
						case "input_audio":
							if role == "user" {
								audioData := it.Get("input_audio.data").String()
								audioFormat := it.Get("input_audio.format").String()
								if audioData != "" {
									part := []byte(`{}`)
									part, _ = ojson.SetBytes(part, "type", "input_audio")
									part, _ = ojson.SetBytes(part, "input_audio.data", audioData)
									if audioFormat != "" {
										part, _ = ojson.SetBytes(part, "input_audio.format", audioFormat)
									}
									contentItems = append(contentItems, part)
									turnSendable++
								} else {
									drops.Drop(t)
								}
							}
						case "video_url":
							if role == "user" {
								drops.Drop(t)
							}
						}
					}
				}
				if role == "user" {
					drops.EndTurn(turnSendable)
				}

				// Don't emit empty assistant messages when only tool_calls
				// are present — Responses API needs function_call items
				// directly, otherwise call_id matching fails (#2132).
				if role != "assistant" || len(contentItems) > 0 {
					msg, _ = ojson.SetRawBytes(msg, "content", translatorcommon.JoinRawArray(contentItems))
					inputItems = append(inputItems, msg)
				}

				// Handle tool calls for assistant messages as separate top-level objects
				if role == "assistant" {
					toolCalls := m.Get("tool_calls")
					if toolCalls.Exists() && toolCalls.IsArray() {
						toolCallsArr := toolCalls.Array()
						callIDCounts := map[string]int{}
						for _, tc := range toolCallsArr {
							_, _, _, valid := resolveToolCall(tc)
							callID := tc.Get("id").String()
							if valid && callID != "" {
								callIDCounts[callID]++
							}
						}
						for callID, count := range callIDCounts {
							if count > 1 {
								if batchAmbiguousToolCallIDs == nil {
									batchAmbiguousToolCallIDs = map[string]struct{}{}
								}
								batchAmbiguousToolCallIDs[callID] = struct{}{}
								if explicitPendingBySourceID[callID] != nil || explicitPendingByCallID[callID] != nil {
									markExplicitIDAmbiguous(callID, callID)
								}
							}
						}

						for j := 0; j < len(toolCallsArr); j++ {
							tc := toolCallsArr[j]
							toolCallType, toolCallName, toolCallInput, valid := resolveToolCall(tc)
							if !valid {
								continue
							}
							sourceCallID := tc.Get("id").String()
							if _, ambiguous := batchAmbiguousToolCallIDs[sourceCallID]; ambiguous {
								continue
							}
							callID := sourceCallID
							if callID == "" {
								baseCallID := "call_missing_" + strconv.Itoa(i) + "_" + strconv.Itoa(j)
								callID = baseCallID
								for suffix := 1; ; suffix++ {
									if _, used := usedCallIDs[callID]; !used {
										break
									}
									callID = baseCallID + "_" + strconv.Itoa(suffix)
								}
								usedCallIDs[callID] = struct{}{}
							}
							// Codex rejects call_id values longer than 64 characters.
							if shortID := shortenCodexCallIDIfNeeded(callID); shortID != callID {
								for attempt := 1; ; attempt++ {
									if _, used := usedCallIDs[shortID]; !used {
										break
									}
									shortID = shortenCodexCallIDIfNeeded(callID + "_" + strconv.Itoa(attempt))
								}
								usedCallIDs[shortID] = struct{}{}
								callID = shortID
							}
							pendingCall := &pendingToolCall{
								callID:       callID,
								sourceCallID: sourceCallID,
								callType:     toolCallType,
							}
							batchPendingToolCalls = append(batchPendingToolCalls, pendingCall)
							if sourceCallID != "" {
								_, sourceAmbiguous := ambiguousExplicitIDs[sourceCallID]
								_, callAmbiguous := ambiguousExplicitIDs[callID]
								if sourceAmbiguous || callAmbiguous || explicitPendingBySourceID[sourceCallID] != nil || explicitPendingByCallID[callID] != nil {
									markExplicitIDAmbiguous(sourceCallID, callID)
								} else {
									explicitPendingBySourceID[sourceCallID] = pendingCall
									explicitPendingByCallID[callID] = pendingCall
								}
							}

							switch toolCallType {
							case "function":
								// Create function_call as top-level object
								funcCall := []byte(`{}`)
								funcCall, _ = ojson.SetBytes(funcCall, "type", "function_call")
								funcCall, _ = ojson.SetBytes(funcCall, "call_id", callID)
								if short, ok := originalToolNameMap[toolCallName]; ok {
									toolCallName = short
								} else {
									toolCallName = shortenNameIfNeeded(toolCallName)
								}
								funcCall, _ = ojson.SetBytes(funcCall, "name", toolCallName)
								funcCall, _ = ojson.SetBytes(funcCall, "arguments", toolCallInput)
								inputItems = append(inputItems, funcCall)
							case "custom":
								customCall := []byte(`{}`)
								customCall, _ = ojson.SetBytes(customCall, "type", "custom_tool_call")
								customCall, _ = ojson.SetBytes(customCall, "call_id", callID)
								if short, ok := originalToolNameMap[toolCallName]; ok {
									toolCallName = short
								} else {
									toolCallName = shortenNameIfNeeded(toolCallName)
								}
								customCall, _ = ojson.SetBytes(customCall, "name", toolCallName)
								customCall, _ = ojson.SetBytes(customCall, "input", toolCallInput)
								inputItems = append(inputItems, customCall)
							}
						}
					}
				}
			}
		}
	}
	out = translatorcommon.SetRawArrayItems(out, "input", inputItems)

	// Map response_format and text settings to Responses API text.format
	rf := ojson.GetBytes(rawJSON, "response_format")
	text := ojson.GetBytes(rawJSON, "text")
	if rf.Exists() {
		// Always create text object when response_format provided
		if !ojson.GetBytes(out, "text").Exists() {
			out, _ = ojson.SetRawBytes(out, "text", []byte(`{}`))
		}

		rft := rf.Get("type").String()
		switch rft {
		case "text":
			out, _ = ojson.SetBytes(out, "text.format.type", "text")
		case "json_schema":
			js := rf.Get("json_schema")
			if js.Exists() {
				out, _ = ojson.SetBytes(out, "text.format.type", "json_schema")
				if v := js.Get("name"); v.Exists() {
					out, _ = ojson.SetBytes(out, "text.format.name", v.Value())
				}
				if v := js.Get("strict"); v.Exists() {
					out, _ = ojson.SetBytes(out, "text.format.strict", v.Value())
				}
				if v := js.Get("schema"); v.Exists() {
					out, _ = ojson.SetRawBytes(out, "text.format.schema", []byte(v.Raw))
				}
			}
		}

		// Map verbosity if provided
		if text.Exists() {
			if v := text.Get("verbosity"); v.Exists() {
				out, _ = ojson.SetBytes(out, "text.verbosity", v.Value())
			}
		}
	} else if text.Exists() {
		// If only text.verbosity present (no response_format), map verbosity
		if v := text.Get("verbosity"); v.Exists() {
			if !ojson.GetBytes(out, "text").Exists() {
				out, _ = ojson.SetRawBytes(out, "text", []byte(`{}`))
			}
			out, _ = ojson.SetBytes(out, "text.verbosity", v.Value())
		}
	}

	// Map tools (flatten function fields)
	hasDeclaredTools := tools.IsArray() && len(toolResults) > 0
	if hasDeclaredTools || webSearchOptions.IsObject() {
		toolItems := make([][]byte, 0, len(toolResults)+1)
		hasWebSearchTool := false
		arr := toolResults
		for i := 0; i < len(arr); i++ {
			t := arr[i]
			toolType := t.Get("type").String()
			if strings.HasPrefix(toolType, "web_search") {
				hasWebSearchTool = true
			}
			if toolType == "custom" {
				item := responsesCustomTool(t)
				name := chatCustomToolName(t)
				if short, ok := originalToolNameMap[name]; ok {
					name = short
				} else {
					name = shortenNameIfNeeded(name)
				}
				item, _ = ojson.SetBytes(item, "name", name)
				toolItems = append(toolItems, item)
				continue
			}

			// Pass through built-in tools (e.g. {"type":"web_search"}) directly for the Responses API.
			// Only function and custom tools need structural conversion.
			if toolType != "" && toolType != "function" && t.IsObject() {
				toolItems = append(toolItems, []byte(t.Raw))
				continue
			}

			if toolType == "function" {
				item := []byte(`{}`)
				item, _ = ojson.SetBytes(item, "type", "function")
				fn := t.Get("function")
				if fn.Exists() {
					if v := fn.Get("name"); v.Exists() {
						name := v.String()
						if short, ok := originalToolNameMap[name]; ok {
							name = short
						} else {
							name = shortenNameIfNeeded(name)
						}
						item, _ = ojson.SetBytes(item, "name", name)
					}
					if v := fn.Get("description"); v.Exists() {
						item, _ = ojson.SetBytes(item, "description", v.Value())
					}
					if v := fn.Get("parameters"); v.Exists() {
						item, _ = ojson.SetRawBytes(item, "parameters", []byte(v.Raw))
					}
					if v := fn.Get("strict"); v.Exists() {
						item, _ = ojson.SetBytes(item, "strict", v.Value())
					} else {
						// Chat Completions defaults strict to false while the Responses API
						// defaults it to true, so an omitted value must be forwarded explicitly.
						item, _ = ojson.SetBytes(item, "strict", false)
					}
				}
				toolItems = append(toolItems, item)
			}
		}
		if webSearchOptions.IsObject() && !hasWebSearchTool {
			item := []byte(webSearchOptions.Raw)
			item, _ = ojson.SetBytes(item, "type", "web_search")
			toolItems = append(toolItems, item)
		}
		out, _ = ojson.SetRawBytes(out, "tools", translatorcommon.JoinRawArray(toolItems))
	}

	// Map tool_choice when present.
	// Chat Completions: "tool_choice" can be a string ("auto"/"none") or an object (e.g. {"type":"function","function":{"name":"..."}}).
	// Responses API: keep built-in tool choices as-is and flatten named choices to {"type":"...","name":"..."}.
	if tc := ojson.GetBytes(rawJSON, "tool_choice"); tc.Exists() {
		switch {
		case tc.Type == ojson.String:
			out, _ = ojson.SetBytes(out, "tool_choice", tc.String())
		case tc.IsObject():
			tcType := tc.Get("type").String()
			if tcType == "function" || tcType == "custom" {
				name := chatCustomToolName(tc)
				if tcType == "function" {
					name = tc.Get("function.name").String()
					if _, custom := customToolNames[name]; custom {
						tcType = "custom"
					}
				}
				if name != "" {
					if short, ok := originalToolNameMap[name]; ok {
						name = short
					} else {
						name = shortenNameIfNeeded(name)
					}
				}
				choice := []byte(`{}`)
				choice, _ = ojson.SetBytes(choice, "type", tcType)
				if name != "" {
					choice, _ = ojson.SetBytes(choice, "name", name)
				}
				out, _ = ojson.SetRawBytes(out, "tool_choice", choice)
			} else if tcType != "" {
				// Built-in tool choices (e.g. {"type":"web_search"}) are already Responses-compatible.
				out, _ = ojson.SetRawBytes(out, "tool_choice", []byte(tc.Raw))
			}
		}
	}

	out, _ = ojson.SetBytes(out, "store", false)
	if input := ojson.GetBytes(out, "input"); input.IsArray() && len(input.Array()) == 0 {
		out, _ = ojson.DeleteBytes(out, "input")
	}
	return out, drops.Err()
}

func setToolCallOutputContent(funcOutput []byte, content ojson.Result) []byte {
	switch {
	case content.Type == ojson.String:
		structuredContent := ojson.Parse(content.String())
		if hasToolOutputImagePart(structuredContent) {
			return setToolCallOutputContent(funcOutput, structuredContent)
		}
		funcOutput, _ = ojson.SetBytes(funcOutput, "output", content.String())
	case content.IsArray():
		outputItems := make([][]byte, 0, 4)
		for _, item := range content.Array() {
			outputItems = append(outputItems, toolOutputContentPart(item))
		}
		funcOutput, _ = ojson.SetRawBytes(funcOutput, "output", translatorcommon.JoinRawArray(outputItems))
	default:
		fallbackOutput := content.Raw
		if fallbackOutput == "" {
			fallbackOutput = content.String()
		}
		funcOutput, _ = ojson.SetBytes(funcOutput, "output", fallbackOutput)
	}
	return funcOutput
}

func toolOutputContentPart(item ojson.Result) []byte {
	itemType := item.Get("type").String()
	switch itemType {
	case "text", "input_text", "output_text":
		part := []byte(`{}`)
		part, _ = ojson.SetBytes(part, "type", "input_text")
		part, _ = ojson.SetBytes(part, "text", item.Get("text").String())
		return part
	case "image_url", "input_image":
		imageURL := item.Get("image_url.url").String()
		fileID := item.Get("image_url.file_id").String()
		if itemType == "input_image" {
			imageURL = item.Get("image_url").String()
			fileID = item.Get("file_id").String()
		}
		if imageURL == "" && fileID == "" {
			return toolOutputFallbackPart(item)
		}
		part := []byte(`{}`)
		part, _ = ojson.SetBytes(part, "type", "input_image")
		if imageURL != "" {
			part, _ = ojson.SetBytes(part, "image_url", imageURL)
		}
		if fileID != "" {
			part, _ = ojson.SetBytes(part, "file_id", fileID)
		}
		detail := item.Get("image_url.detail").String()
		if itemType == "input_image" {
			detail = item.Get("detail").String()
		}
		if detail != "" {
			part, _ = ojson.SetBytes(part, "detail", detail)
		}
		return part
	case "file":
		if part, ok := codexInputFilePart(item); ok {
			return part
		}
		return toolOutputFallbackPart(item)
	default:
		return toolOutputFallbackPart(item)
	}
}

// codexInputFilePart maps a Chat Completions file part onto a Responses input_file
// part. It reports false when the part names no file id, bytes or url.
func codexInputFilePart(item ojson.Result) ([]byte, bool) {
	fileID := item.Get("file.file_id").String()
	fileData := item.Get("file.file_data").String()
	fileURL := item.Get("file.file_url").String()
	if fileID == "" && fileData == "" && fileURL == "" {
		return nil, false
	}
	part := []byte(`{}`)
	part, _ = ojson.SetBytes(part, "type", "input_file")
	if fileID != "" {
		part, _ = ojson.SetBytes(part, "file_id", fileID)
	}
	if fileData != "" {
		part, _ = ojson.SetBytes(part, "file_data", fileData)
	}
	if fileURL != "" {
		part, _ = ojson.SetBytes(part, "file_url", fileURL)
	}
	if filename := item.Get("file.filename").String(); filename != "" {
		part, _ = ojson.SetBytes(part, "filename", filename)
	}
	return part, true
}

func hasToolOutputImagePart(content ojson.Result) bool {
	if !content.IsArray() {
		return false
	}
	for _, item := range content.Array() {
		switch item.Get("type").String() {
		case "image_url":
			if item.Get("image_url.url").String() != "" || item.Get("image_url.file_id").String() != "" {
				return true
			}
		case "input_image":
			if item.Get("image_url").String() != "" || item.Get("file_id").String() != "" {
				return true
			}
		}
	}
	return false
}

func toolOutputFallbackPart(item ojson.Result) []byte {
	text := item.Raw
	if text == "" {
		text = item.String()
	}
	part := []byte(`{}`)
	part, _ = ojson.SetBytes(part, "type", "input_text")
	part, _ = ojson.SetBytes(part, "text", text)
	return part
}

// sanitizeToolName normalizes a tool name by replacing any character outside
// [a-zA-Z0-9_-] with an underscore so it conforms to Codex upstream requirements.
func sanitizeToolName(name string) string {
	if name == "" {
		return ""
	}
	var sb strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('_')
		}
	}
	return sb.String()
}

// shortenNameIfNeeded normalizes invalid characters and applies the shortening rule for a single name.
// If the name length exceeds 64, it will try to preserve the "mcp__" prefix and last segment.
// Otherwise it truncates to 64 characters.
func shortenNameIfNeeded(name string) string {
	const limit = 64
	sanitized := sanitizeToolName(name)
	if len(sanitized) <= limit {
		return sanitized
	}
	if strings.HasPrefix(sanitized, "mcp__") {
		// Keep prefix and last segment after '__'
		idx := strings.LastIndex(sanitized, "__")
		if idx > 0 {
			candidate := "mcp__" + sanitized[idx+2:]
			if len(candidate) > limit {
				return candidate[:limit]
			}
			return candidate
		}
	}
	return sanitized[:limit]
}

// chatCustomToolName reads OpenAI Chat's nested custom tool/choice name and
// keeps accepting the flat Responses-style form.
func chatCustomToolName(tool ojson.Result) string {
	if custom := tool.Get("custom"); custom.IsObject() {
		return custom.Get("name").String()
	}
	return tool.Get("name").String()
}

// responsesCustomTool flattens an OpenAI Chat nested custom tool into the
// Responses declaration shape; flat declarations pass through unchanged.
func responsesCustomTool(tool ojson.Result) []byte {
	custom := tool.Get("custom")
	if !custom.IsObject() {
		return []byte(tool.Raw)
	}
	item := []byte(`{"type":"custom"}`)
	item, _ = ojson.SetBytes(item, "name", custom.Get("name").String())
	if v := custom.Get("description"); v.Exists() {
		item, _ = ojson.SetBytes(item, "description", v.Value())
	}
	format := custom.Get("format")
	switch format.Get("type").String() {
	case "grammar":
		item, _ = ojson.SetBytes(item, "format.type", "grammar")
		item, _ = ojson.SetBytes(item, "format.syntax", format.Get("grammar.syntax").String())
		item, _ = ojson.SetBytes(item, "format.definition", format.Get("grammar.definition").String())
	case "text":
		item, _ = ojson.SetBytes(item, "format.type", "text")
	}
	return item
}

// collectRequestToolNames extracts unique tool names across tools declarations,
// tool_choice, and historical assistant tool_calls in a deterministic order.
func collectRequestToolNames(rawJSON []byte) []string {
	var names []string
	seen := map[string]struct{}{}
	addName := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; !ok {
			names = append(names, name)
			seen[name] = struct{}{}
		}
	}

	// 1. tools declarations
	tools := ojson.GetBytes(rawJSON, "tools")
	if tools.IsArray() {
		for _, tool := range tools.Array() {
			switch tool.Get("type").String() {
			case "function":
				addName(tool.Get("function.name").String())
			case "custom":
				addName(chatCustomToolName(tool))
			}
		}
	}

	// 2. tool_choice
	tc := ojson.GetBytes(rawJSON, "tool_choice")
	if tc.IsObject() {
		switch tc.Get("type").String() {
		case "function":
			fnName := tc.Get("function.name").String()
			if fnName == "" {
				fnName = tc.Get("name").String()
			}
			addName(fnName)
		case "custom":
			addName(chatCustomToolName(tc))
		}
	}

	// 3. assistant tool_calls in messages
	messages := ojson.GetBytes(rawJSON, "messages")
	if messages.IsArray() {
		for _, msg := range messages.Array() {
			if msg.Get("role").String() == "assistant" {
				toolCalls := msg.Get("tool_calls")
				if toolCalls.IsArray() {
					for _, tc := range toolCalls.Array() {
						fnName := tc.Get("function.name").String()
						if fnName != "" {
							addName(fnName)
						} else {
							addName(tc.Get("custom.name").String())
						}
					}
				}
			}
		}
	}

	return names
}

// buildShortNameMap generates unique short names (<=64) for the given list of names.
// It preserves the "mcp__" prefix with the last segment when possible and ensures uniqueness
// by appending suffixes like "_1", "_2" if needed.
func buildShortNameMap(names []string) map[string]string {
	const limit = 64
	used := map[string]struct{}{}
	m := map[string]string{}

	baseCandidate := func(n string) string {
		return shortenNameIfNeeded(n)
	}

	makeUnique := func(cand string) string {
		if _, ok := used[cand]; !ok {
			return cand
		}
		base := cand
		for i := 1; ; i++ {
			suffix := "_" + strconv.Itoa(i)
			allowed := limit - len(suffix)
			if allowed < 0 {
				allowed = 0
			}
			tmp := base
			if len(tmp) > allowed {
				tmp = tmp[:allowed]
			}
			tmp = tmp + suffix
			if _, ok := used[tmp]; !ok {
				return tmp
			}
		}
	}

	for _, n := range names {
		cand := baseCandidate(n)
		uniq := makeUnique(cand)
		used[uniq] = struct{}{}
		m[n] = uniq
	}
	return m
}

// shortenCodexCallIDIfNeeded keeps client tool call IDs within the Codex
// call_id limit with a deterministic, low-collision mapping.
func shortenCodexCallIDIfNeeded(id string) string {
	const limit = 64
	if len(id) <= limit {
		return id
	}

	sum := sha256.Sum256([]byte(id))
	suffix := "_" + hex.EncodeToString(sum[:8])
	return id[:limit-len(suffix)] + suffix
}
