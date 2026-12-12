// Package openai provides response translation functionality for Gemini to OpenAI API compatibility.
// This package handles the conversion of Gemini API responses into OpenAI Chat Completions-compatible
// JSON format, transforming streaming events and non-streaming responses into the format
// expected by OpenAI API clients. It supports both streaming and non-streaming modes,
// handling text content, tool calls, reasoning content, and usage metadata appropriately.
package chat_completions

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	translatorcommon "ccLoad/internal/protocol/cliproxy/common"
	geminicommon "ccLoad/internal/protocol/cliproxy/gemini/common"
	sigcompat "ccLoad/internal/protocol/cliproxy/signature"
	"ccLoad/internal/protocol/cliproxy/util"

	"github.com/MoeForge/moego/ojson"
)

// convertGeminiResponseToOpenAIChatParams holds parameters for response conversion.
type convertGeminiResponseToOpenAIChatParams struct {
	translatorcommon.ApplyPatchErrorState
	UnixTimestamp int64
	// FunctionIndex tracks tool call indices per candidate index to support multiple candidates.
	FunctionIndex map[int]int
	// ImageIndex tracks emitted image indices per candidate index across streaming chunks.
	ImageIndex               map[int]int
	SawToolCall              map[int]bool
	SawFinishReason          map[int]bool
	SawDone                  bool
	UpstreamFinishReason     map[int]string
	ModelVersion             string
	ResponseID               string
	PendingUsageMetadata     []byte
	LastUsageMetadata        string
	SanitizedNameMap         map[string]string
	SanitizedNameMapResolved bool
	ActiveToolCall           map[int]*translatorcommon.VertexStreamingToolCall
	HasIncompleteToolCall    map[int]bool
	LastToolCallIndex        map[int]int
}

// functionCallIDCounter provides a process-wide unique counter for function call identifiers.
var functionCallIDCounter uint64

func geminiOpenAIToolThoughtSignature(raw string) string {
	signature := strings.TrimSpace(raw)
	if sigcompat.IsGeminiThoughtSignatureBypass(sigcompat.SignaturePayloadWithoutProviderPrefix(signature)) {
		return ""
	}
	return signature
}

// geminiOpenAISanitizedToolNameMap reverses tool names after the same allowed_tools
// filtering as request translation. Ambiguous names cannot be restored.
func geminiOpenAISanitizedToolNameMap(rawJSON []byte) map[string]string {
	tools := ojson.GetBytes(rawJSON, "tools")
	if !tools.IsArray() {
		return nil
	}
	allowed, restricted, _ := parseGeminiOpenAIAllowedTools(rawJSON)
	names := make(map[string]string)
	tools.ForEach(func(_, tool ojson.Result) bool {
		var original string
		switch tool.Get("type").String() {
		case "function":
			original = tool.Get("function.name").String()
		case "":
			original = strings.TrimSpace(tool.Get("name").String())
		}
		if original == "" {
			return true
		}
		if _, ok := allowed[original]; restricted && !ok {
			return true
		}
		sanitized := util.SanitizeFunctionName(original)
		if _, exists := names[sanitized]; exists {
			names[sanitized] = ""
		} else {
			names[sanitized] = original
		}
		return true
	})
	for sanitized, original := range names {
		if original == "" || original == sanitized {
			delete(names, sanitized)
		}
	}
	return names
}

// ConvertGeminiResponseToOpenAI translates a single chunk of a streaming response from the
// Gemini API format to the OpenAI Chat Completions streaming format.
// It processes various Gemini event types and transforms them into OpenAI-compatible JSON responses.
// The function handles text content, tool calls, reasoning content, and usage metadata, outputting
// responses that match the OpenAI API format. It supports incremental updates for streaming responses.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response (unused in current implementation)
//   - rawJSON: The raw JSON response from the Gemini API
//   - param: A pointer to a parameter object for maintaining state between calls
//
// Returns:
//   - [][]byte: A slice of OpenAI-compatible JSON responses
func ConvertGeminiResponseToOpenAI(_ context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	if param == nil {
		var local any
		param = &local
	}
	// Initialize parameters if nil.
	if *param == nil {
		*param = &convertGeminiResponseToOpenAIChatParams{
			UnixTimestamp:            0,
			FunctionIndex:            make(map[int]int),
			ImageIndex:               make(map[int]int),
			SawToolCall:              make(map[int]bool),
			SawFinishReason:          make(map[int]bool),
			UpstreamFinishReason:     make(map[int]string),
			SanitizedNameMap:         geminiOpenAISanitizedToolNameMap(originalRequestRawJSON),
			SanitizedNameMapResolved: true,
		}
	}

	// Ensure the Map is initialized (handling cases where param might be reused from older context).
	p := (*param).(*convertGeminiResponseToOpenAIChatParams)
	if p.FunctionIndex == nil {
		p.FunctionIndex = make(map[int]int)
	}
	if p.ImageIndex == nil {
		p.ImageIndex = make(map[int]int)
	}
	if p.SawToolCall == nil {
		p.SawToolCall = make(map[int]bool)
	}
	if p.SawFinishReason == nil {
		p.SawFinishReason = make(map[int]bool)
	}
	if p.UpstreamFinishReason == nil {
		p.UpstreamFinishReason = make(map[int]string)
	}
	if p.ActiveToolCall == nil {
		p.ActiveToolCall = make(map[int]*translatorcommon.VertexStreamingToolCall)
	}
	if p.HasIncompleteToolCall == nil {
		p.HasIncompleteToolCall = make(map[int]bool)
	}
	if p.LastToolCallIndex == nil {
		p.LastToolCallIndex = make(map[int]int)
	}
	if !p.SanitizedNameMapResolved {
		if p.SanitizedNameMap == nil {
			p.SanitizedNameMap = geminiOpenAISanitizedToolNameMap(originalRequestRawJSON)
		}
		p.SanitizedNameMapResolved = true
	}

	if p.ToolInputError() != nil {
		return nil
	}

	if bytes.HasPrefix(rawJSON, []byte("data:")) {
		rawJSON = bytes.TrimSpace(rawJSON[5:])
	}

	if bytes.Equal(rawJSON, []byte("[DONE]")) {
		if p.SawDone {
			return nil
		}
		p.FinalizeToolInput()
		if p.ToolInputError() != nil {
			return nil
		}
		p.SawDone = true
		template := []byte(`{"id":"chatcmpl-proxy","object":"chat.completion.chunk","created":0,"model":"","choices":[{"index":0,"delta":{},"finish_reason":null,"native_finish_reason":null}]}`)
		template, _ = ojson.SetBytes(template, "created", p.UnixTimestamp)
		template, _ = ojson.SetBytes(template, "model", p.ModelVersion)
		if p.ResponseID != "" {
			template, _ = ojson.SetBytes(template, "id", p.ResponseID)
		}
		doneChunks := p.appendTerminalChoices(nil, template)
		if len(doneChunks) > 0 && len(p.PendingUsageMetadata) > 0 {
			last := len(doneChunks) - 1
			doneChunks[last] = applyGeminiOpenAIUsageMetadata(doneChunks[last], ojson.ParseBytes(p.PendingUsageMetadata))
		}
		return append(doneChunks, []byte("[DONE]"))
	}

	// Initialize the OpenAI SSE base template.
	// We use a base template and clone it for each candidate to support multiple candidates.
	baseTemplate := []byte(`{"id":"chatcmpl-proxy","object":"chat.completion.chunk","created":0,"model":"","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":null},"finish_reason":null,"native_finish_reason":null}]}`)
	baseTemplate, _ = ojson.SetBytes(baseTemplate, "model", modelName)

	// Extract and set the model version.
	if modelName != "" {
		p.ModelVersion = modelName
	} else if modelVersionResult := ojson.GetBytes(rawJSON, "modelVersion"); modelVersionResult.Exists() {
		p.ModelVersion = modelVersionResult.String()
	}
	baseTemplate, _ = ojson.SetBytes(baseTemplate, "model", p.ModelVersion)

	// Extract and set the creation timestamp.
	if createTimeResult := ojson.GetBytes(rawJSON, "createTime"); createTimeResult.Exists() {
		t, err := time.Parse(time.RFC3339Nano, createTimeResult.String())
		if err == nil {
			p.UnixTimestamp = t.Unix()
		}
		baseTemplate, _ = ojson.SetBytes(baseTemplate, "created", p.UnixTimestamp)
	} else {
		baseTemplate, _ = ojson.SetBytes(baseTemplate, "created", p.UnixTimestamp)
	}

	// Extract and set the response ID.
	if responseIDResult := ojson.GetBytes(rawJSON, "responseId"); responseIDResult.Exists() {
		p.ResponseID = responseIDResult.String()
		baseTemplate, _ = ojson.SetBytes(baseTemplate, "id", p.ResponseID)
	} else if p.ResponseID != "" {
		baseTemplate, _ = ojson.SetBytes(baseTemplate, "id", p.ResponseID)
	}

	usageResult := ojson.GetBytes(rawJSON, "usageMetadata")
	hasUsage := usageResult.IsObject()
	if hasUsage {
		p.PendingUsageMetadata = nil
	} else if pendingUsage := ojson.GetBytes(rawJSON, "cpaUsageMetadata"); pendingUsage.IsObject() {
		p.PendingUsageMetadata = append(p.PendingUsageMetadata[:0], pendingUsage.Raw...)
	}

	var responseStrings [][]byte
	candidates := ojson.GetBytes(rawJSON, "candidates")

	// Iterate over all candidates to support candidate_count > 1.
	if candidates.IsArray() {
		candidates.ForEach(func(_, candidate ojson.Result) bool {
			candidateIndex := int(candidate.Get("index").Int())
			if p.SawFinishReason[candidateIndex] {
				return true
			}

			// Clone the template for the current candidate.
			template := append([]byte(nil), baseTemplate...)
			template, _ = ojson.SetBytes(template, "choices.0.index", candidateIndex)

			if finishReason := candidate.Get("finishReason"); finishReason.Type == ojson.String {
				if reason := strings.TrimSpace(finishReason.String()); reason != "" {
					p.UpstreamFinishReason[candidateIndex] = strings.ToUpper(reason)
				}
			}

			partsResult := candidate.Get("content.parts")
			assistantRoleSet := false
			sawNoopFunctionCall := false
			setAssistantRole := func() {
				if assistantRoleSet {
					return
				}
				template, _ = ojson.SetBytes(template, "choices.0.delta.role", "assistant")
				assistantRoleSet = true
			}
			appendToolSignature := func(signature string) {
				index, exists := p.LastToolCallIndex[candidateIndex]
				if signature == "" || !exists {
					return
				}
				toolCallsResult := ojson.GetBytes(template, "choices.0.delta.tool_calls")
				if !toolCallsResult.IsArray() {
					template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls", []byte(`[]`))
				}
				call := []byte(`{"index":0}`)
				call, _ = ojson.SetBytes(call, "index", index)
				call, _ = ojson.SetBytes(call, "extra_content.google.thought_signature", signature)
				setAssistantRole()
				template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls.-1", call)
			}

			if partsResult.IsArray() {
				partResults := partsResult.Array()
				var textContent strings.Builder
				var reasoningContent strings.Builder
				hasTextContent := false
				hasReasoningContent := false
				for i := 0; i < len(partResults); i++ {
					partResult := partResults[i]
					if geminicommon.HasUnsupportedPartPayload(partResult, "text", "functionCall", "inlineData", "inline_data", "audioTranscription", "audio_transcription") {
						delete(p.LastToolCallIndex, candidateIndex)
						if p.ActiveToolCall[candidateIndex] != nil {
							p.HasIncompleteToolCall[candidateIndex] = true
							p.ActiveToolCall[candidateIndex] = nil
						}
						sawNoopFunctionCall = true
						continue
					}
					partTextResult := partResult.Get("text")
					functionCallResult := partResult.Get("functionCall")
					inlineDataResult := partResult.Get("inlineData")
					if !inlineDataResult.Exists() {
						inlineDataResult = partResult.Get("inline_data")
					}
					thoughtSignatureResult := partResult.Get("thoughtSignature")
					if !thoughtSignatureResult.Exists() {
						thoughtSignatureResult = partResult.Get("thought_signature")
					}

					// Speech-to-text models (gemini-3.5-transcribe) deliver the
					// transcript in an audioTranscription part instead of text.
					audioTranscriptionResult := partResult.Get("audioTranscription")
					if !audioTranscriptionResult.Exists() {
						audioTranscriptionResult = partResult.Get("audio_transcription")
					}
					if audioTranscriptionResult.Exists() && !partTextResult.Exists() {
						partTextResult = audioTranscriptionResult.Get("text")
					}

					hasThoughtSignature := thoughtSignatureResult.Exists() && thoughtSignatureResult.String() != ""
					hasTextPayload := partTextResult.Exists() && partTextResult.String() != ""
					hasContentPayload := hasTextPayload || functionCallResult.Exists() || inlineDataResult.Exists()

					if active := p.ActiveToolCall[candidateIndex]; active != nil && (partTextResult.String() != "" || (functionCallResult.Exists() && !active.CanContinueWith(functionCallResult))) {
						p.SetToolInputError(fmt.Errorf("upstream Gemini content or call identity interrupted incomplete tool arguments"))
						p.HasIncompleteToolCall[candidateIndex] = true
						p.ActiveToolCall[candidateIndex] = nil
						break
					}

					thoughtSignature := geminiOpenAIToolThoughtSignature(thoughtSignatureResult.String())
					// A late signature is still a tool delta even without argument bytes.
					if hasThoughtSignature && !hasContentPayload {
						appendToolSignature(thoughtSignature)
						if p.ActiveToolCall[candidateIndex] != nil {
							sawNoopFunctionCall = true
						}
						continue
					}

					if partTextResult.Exists() {
						text := partTextResult.String()
						if text != "" {
							delete(p.LastToolCallIndex, candidateIndex)
						}
						if p.ActiveToolCall[candidateIndex] != nil {
							sawNoopFunctionCall = true
							continue
						}
						setAssistantRole()
						// Handle text content, distinguishing between regular content and reasoning/thoughts.
						if partResult.Get("thought").Bool() {
							hasReasoningContent = true
							reasoningContent.WriteString(text)
						} else {
							hasTextContent = true
							textContent.WriteString(text)
						}
					} else if functionCallResult.Exists() {
						// Handle function call content.
						if active := p.ActiveToolCall[candidateIndex]; active != nil && active.CanContinueWith(functionCallResult) {
							p.SawToolCall[candidateIndex] = true
							delta, done := active.Assembler.PushFunctionCall(functionCallResult)
							if err := active.Assembler.Err(); err != nil {
								p.SetToolInputError(err)
								p.HasIncompleteToolCall[candidateIndex] = true
								p.ActiveToolCall[candidateIndex] = nil
								sawNoopFunctionCall = true
								break
							}
							if done {
								p.ActiveToolCall[candidateIndex] = nil
							}
							if delta != "" || thoughtSignature != "" {
								toolCallsResult := ojson.GetBytes(template, "choices.0.delta.tool_calls")
								if !toolCallsResult.Exists() || !toolCallsResult.IsArray() {
									template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls", []byte(`[]`))
								}
								functionCallTemplate := []byte(`{"index":0}`)
								functionCallTemplate, _ = ojson.SetBytes(functionCallTemplate, "index", active.Index)
								if delta != "" {
									functionCallTemplate, _ = translatorcommon.SetStringWithoutHTMLEscape(functionCallTemplate, "function.arguments", delta)
								}
								if thoughtSignature != "" {
									functionCallTemplate, _ = ojson.SetBytes(functionCallTemplate, "extra_content.google.thought_signature", thoughtSignature)
								}
								setAssistantRole()
								template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls.-1", functionCallTemplate)
							} else {
								sawNoopFunctionCall = true
							}
						} else if translatorcommon.IsVertexStreamingFunctionCall(functionCallResult) {
							rawName := strings.TrimSpace(functionCallResult.Get("name").String())
							if rawName == "" {
								p.HasIncompleteToolCall[candidateIndex] = true
								sawNoopFunctionCall = true
								continue
							}
							fcName := util.RestoreSanitizedToolName(p.SanitizedNameMap, rawName)
							upstreamID := translatorcommon.VertexFunctionCallID(functionCallResult)
							fcID := upstreamID
							if fcID == "" {
								fcID = fmt.Sprintf("%s-%d-%d", fcName, time.Now().UnixNano(), atomic.AddUint64(&functionCallIDCounter, 1))
							}
							functionCallIndex := p.FunctionIndex[candidateIndex]
							active := translatorcommon.NewVertexStreamingToolCall(rawName, fcName, upstreamID, fcID, functionCallIndex)
							delta, done := active.Assembler.PushFunctionCall(functionCallResult)
							if err := active.Assembler.Err(); err != nil {
								p.SetToolInputError(err)
								p.HasIncompleteToolCall[candidateIndex] = true
								sawNoopFunctionCall = true
								break
							}
							p.SawToolCall[candidateIndex] = true
							p.FunctionIndex[candidateIndex]++
							p.LastToolCallIndex[candidateIndex] = functionCallIndex
							if !done {
								p.ActiveToolCall[candidateIndex] = active
							}

							toolCallsResult := ojson.GetBytes(template, "choices.0.delta.tool_calls")
							if !toolCallsResult.Exists() || !toolCallsResult.IsArray() {
								template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls", []byte(`[]`))
							}

							functionCallTemplate := []byte(`{"id":"","index":0,"type":"function","function":{"name":"","arguments":""}}`)
							functionCallTemplate, _ = ojson.SetBytes(functionCallTemplate, "id", fcID)
							functionCallTemplate, _ = ojson.SetBytes(functionCallTemplate, "index", functionCallIndex)
							functionCallTemplate, _ = ojson.SetBytes(functionCallTemplate, "function.name", fcName)
							functionCallTemplate, _ = translatorcommon.SetStringWithoutHTMLEscape(functionCallTemplate, "function.arguments", delta)
							if thoughtSignature != "" {
								functionCallTemplate, _ = ojson.SetBytes(functionCallTemplate, "extra_content.google.thought_signature", thoughtSignature)
							}
							setAssistantRole()
							template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls.-1", functionCallTemplate)
						} else {
							rawName := strings.TrimSpace(functionCallResult.Get("name").String())
							args := functionCallResult.Get("args")
							if rawName == "" && !args.IsObject() {
								appendToolSignature(thoughtSignature)
								sawNoopFunctionCall = true
								continue
							}
							p.SawToolCall[candidateIndex] = true
							toolCallsResult := ojson.GetBytes(template, "choices.0.delta.tool_calls")

							// Retrieve the function index for this specific candidate.
							functionCallIndex := p.FunctionIndex[candidateIndex]
							p.FunctionIndex[candidateIndex]++
							p.LastToolCallIndex[candidateIndex] = functionCallIndex

							if !toolCallsResult.Exists() || !toolCallsResult.IsArray() {
								template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls", []byte(`[]`))
							}

							functionCallTemplate := []byte(`{"id":"","index":0,"type":"function","function":{"name":"","arguments":"{}"}}`)
							fcName := util.RestoreSanitizedToolName(p.SanitizedNameMap, rawName)
							fcID := translatorcommon.VertexFunctionCallID(functionCallResult)
							if fcID == "" {
								fcID = fmt.Sprintf("%s-%d-%d", fcName, time.Now().UnixNano(), atomic.AddUint64(&functionCallIDCounter, 1))
							}
							functionCallTemplate, _ = ojson.SetBytes(functionCallTemplate, "id", fcID)
							functionCallTemplate, _ = ojson.SetBytes(functionCallTemplate, "index", functionCallIndex)
							functionCallTemplate, _ = ojson.SetBytes(functionCallTemplate, "function.name", fcName)
							if args.IsObject() {
								functionCallTemplate, _ = ojson.SetBytes(functionCallTemplate, "function.arguments", args.Raw)
							}
							if thoughtSignature != "" {
								functionCallTemplate, _ = ojson.SetBytes(functionCallTemplate, "extra_content.google.thought_signature", thoughtSignature)
							}
							setAssistantRole()
							template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls.-1", functionCallTemplate)
						}
					} else if inlineDataResult.Exists() {
						delete(p.LastToolCallIndex, candidateIndex)
						if p.ActiveToolCall[candidateIndex] != nil {
							p.HasIncompleteToolCall[candidateIndex] = true
							p.ActiveToolCall[candidateIndex] = nil
						}
						if partResult.Get("thought").Bool() {
							sawNoopFunctionCall = true
							continue
						}
						data := inlineDataResult.Get("data").String()
						if data == "" {
							sawNoopFunctionCall = true
							continue
						}
						mimeType := inlineDataResult.Get("mimeType").String()
						if mimeType == "" {
							mimeType = inlineDataResult.Get("mime_type").String()
						}
						if mimeType == "" {
							mimeType = "image/png"
						}
						imageURL := fmt.Sprintf("data:%s;base64,%s", mimeType, data)
						imagesResult := ojson.GetBytes(template, "choices.0.delta.images")
						if !imagesResult.Exists() || !imagesResult.IsArray() {
							template, _ = ojson.SetRawBytes(template, "choices.0.delta.images", []byte(`[]`))
						}
						imageIndex := p.ImageIndex[candidateIndex]
						p.ImageIndex[candidateIndex]++
						imagePayload := []byte(`{"type":"image_url","image_url":{"url":""}}`)
						imagePayload, _ = ojson.SetBytes(imagePayload, "index", imageIndex)
						imagePayload, _ = ojson.SetBytes(imagePayload, "image_url.url", imageURL)
						setAssistantRole()
						template, _ = ojson.SetRawBytes(template, "choices.0.delta.images.-1", imagePayload)
					}
				}
				if hasTextContent {
					template, _ = ojson.SetBytes(template, "choices.0.delta.content", textContent.String())
				}
				if hasReasoningContent {
					template, _ = ojson.SetBytes(template, "choices.0.delta.reasoning_content", reasoningContent.String())
				}
			}

			if p.ToolInputError() != nil {
				return false
			}
			if sawNoopFunctionCall && !assistantRoleSet && !hasUsage {
				return true
			}

			if hasUsage && p.canFinishChoice(candidateIndex) {
				delta := ojson.GetBytes(template, "choices.0.delta")
				if delta.Get("content").String() == "" && delta.Get("reasoning_content").String() == "" && !delta.Get("tool_calls").IsArray() && !delta.Get("images").IsArray() {
					return true
				}
			}
			responseStrings = append(responseStrings, template)
			return true // continue loop
		})
	}
	if hasUsage && p.ToolInputError() == nil {
		// Finish all choices with a cached reason after this frame's deltas. A
		// tool delta carrying finishReason may be followed by a detached signature
		// before the request-wide usage arrives.
		responseStrings = p.appendTerminalChoices(responseStrings, baseTemplate)
		if len(responseStrings) > 0 || usageResult.Raw != p.LastUsageMetadata {
			if len(responseStrings) == 0 {
				chunk, _ := ojson.SetRawBytes(baseTemplate, "choices", []byte(`[]`))
				responseStrings = append(responseStrings, chunk)
			}
			last := len(responseStrings) - 1
			responseStrings[last] = applyGeminiOpenAIUsageMetadata(responseStrings[last], usageResult)
			p.LastUsageMetadata = strings.Clone(usageResult.Raw)
		}
	}

	return responseStrings
}

func (p *convertGeminiResponseToOpenAIChatParams) canFinishChoice(index int) bool {
	return p.UpstreamFinishReason[index] != "" && !p.SawFinishReason[index] && p.ActiveToolCall[index] == nil && !p.HasIncompleteToolCall[index]
}

// HasPendingFinish reports whether a choice with complete tools still needs its terminal chunk.
func (p *convertGeminiResponseToOpenAIChatParams) HasPendingFinish() bool {
	for index := range p.UpstreamFinishReason {
		if p.canFinishChoice(index) {
			return true
		}
	}
	return false
}

func (p *convertGeminiResponseToOpenAIChatParams) appendTerminalChoices(chunks [][]byte, template []byte) [][]byte {
	var indices []int
	for idx := range p.UpstreamFinishReason {
		if p.canFinishChoice(idx) {
			indices = append(indices, idx)
		}
	}
	sort.Ints(indices)
	for _, index := range indices {
		p.SawFinishReason[index] = true
		finishReason, nativeFinishReason := resolveGeminiOpenAIFinishReason(p.UpstreamFinishReason[index], p.SawToolCall[index])
		chunk, _ := ojson.SetBytes(template, "choices.0.index", index)
		chunk, _ = ojson.SetRawBytes(chunk, "choices.0.delta", []byte(`{}`))
		chunk, _ = ojson.SetBytes(chunk, "choices.0.finish_reason", finishReason)
		chunk, _ = ojson.SetBytes(chunk, "choices.0.native_finish_reason", nativeFinishReason)
		chunks = append(chunks, chunk)
	}
	return chunks
}

// ConvertGeminiResponseToOpenAINonStream converts a non-streaming Gemini response to a non-streaming OpenAI response.
// This function processes the complete Gemini response and transforms it into a single OpenAI-compatible
// JSON response. It handles message content, tool calls, reasoning content, and usage metadata, combining all
// the information into a single response that matches the OpenAI API format.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response (unused in current implementation)
//   - rawJSON: The raw JSON response from the Gemini API
//   - param: A pointer to a parameter object for the conversion (unused in current implementation)
//
// Returns:
//   - []byte: An OpenAI-compatible JSON response containing all message content and metadata
func ConvertGeminiResponseToOpenAINonStream(_ context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, _ *any) []byte {
	return convertGeminiResponseToOpenAINonStream(modelName, originalRequestRawJSON, rawJSON, nil)
}

// ConvertGeminiResponseToOpenAINonStreamWithMediaMIMEType allows the upstream
// adapter to resolve inline media without changing other Gemini callers.
func ConvertGeminiResponseToOpenAINonStreamWithMediaMIMEType(modelName string, originalRequestRawJSON, rawJSON []byte, mediaMIMEType func(ojson.Result) string) []byte {
	return convertGeminiResponseToOpenAINonStream(modelName, originalRequestRawJSON, rawJSON, mediaMIMEType)
}

func convertGeminiResponseToOpenAINonStream(modelName string, originalRequestRawJSON, rawJSON []byte, mediaMIMEType func(ojson.Result) string) []byte {
	sanitizedNameMap := geminiOpenAISanitizedToolNameMap(originalRequestRawJSON)
	var unixTimestamp int64
	// Initialize template with an empty choices array to support multiple candidates.
	template := []byte(`{"id":"chatcmpl-proxy","object":"chat.completion","created":0,"model":"","choices":[]}`)
	template, _ = ojson.SetBytes(template, "model", modelName)

	if modelVersionResult := ojson.GetBytes(rawJSON, "modelVersion"); modelName == "" && modelVersionResult.Exists() {
		template, _ = ojson.SetBytes(template, "model", modelVersionResult.String())
	}

	if createTimeResult := ojson.GetBytes(rawJSON, "createTime"); createTimeResult.Exists() {
		t, err := time.Parse(time.RFC3339Nano, createTimeResult.String())
		if err == nil {
			unixTimestamp = t.Unix()
		}
		template, _ = ojson.SetBytes(template, "created", unixTimestamp)
	} else {
		template, _ = ojson.SetBytes(template, "created", unixTimestamp)
	}

	if responseIDResult := ojson.GetBytes(rawJSON, "responseId"); responseIDResult.Exists() {
		template, _ = ojson.SetBytes(template, "id", responseIDResult.String())
	}

	if usageResult := ojson.GetBytes(rawJSON, "usageMetadata"); usageResult.IsObject() {
		template = applyGeminiOpenAIUsageMetadata(template, usageResult)
	}

	// Process the main content part of the response for all candidates.
	candidates := ojson.GetBytes(rawJSON, "candidates")
	omittedInlineMedia := false
	if candidates.IsArray() {
		var choicesList [][]byte
		candidates.ForEach(func(_, candidate ojson.Result) bool {
			// Construct a single Choice object.
			choiceTemplate := []byte(`{"index":0,"message":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":null},"finish_reason":null,"native_finish_reason":null}`)

			// Set the index for this choice.
			choiceTemplate, _ = ojson.SetBytes(choiceTemplate, "index", candidate.Get("index").Int())

			// Set finish reason.
			if reason := strings.TrimSpace(candidate.Get("finishReason").Str); reason != "" {
				finishReason, nativeFinishReason := resolveGeminiOpenAIFinishReason(strings.ToUpper(reason), false)
				choiceTemplate, _ = ojson.SetBytes(choiceTemplate, "finish_reason", finishReason)
				choiceTemplate, _ = ojson.SetBytes(choiceTemplate, "native_finish_reason", nativeFinishReason)
			}

			partsResult := candidate.Get("content.parts")
			hasFunctionCall := false
			if partsResult.IsArray() {
				partsResults := partsResult.Array()
				var toolCalls [][]byte
				lastToolCall := -1
				var images [][]byte
				var textContent strings.Builder
				var reasoningContent strings.Builder
				hasTextContent := false
				hasReasoningContent := false

				for i := 0; i < len(partsResults); i++ {
					partResult := partsResults[i]
					if geminicommon.HasUnsupportedPartPayload(partResult, "text", "functionCall", "inlineData", "inline_data", "audioTranscription", "audio_transcription") {
						lastToolCall = -1
						continue
					}
					partTextResult := partResult.Get("text")
					functionCallResult := partResult.Get("functionCall")
					inlineDataResult := partResult.Get("inlineData")
					if !inlineDataResult.Exists() {
						inlineDataResult = partResult.Get("inline_data")
					}
					thoughtSignatureResult := partResult.Get("thoughtSignature")
					if !thoughtSignatureResult.Exists() {
						thoughtSignatureResult = partResult.Get("thought_signature")
					}

					// Speech-to-text models (gemini-3.5-transcribe) deliver the
					// transcript in an audioTranscription part instead of text.
					audioTranscriptionResult := partResult.Get("audioTranscription")
					if !audioTranscriptionResult.Exists() {
						audioTranscriptionResult = partResult.Get("audio_transcription")
					}
					if audioTranscriptionResult.Exists() && !partTextResult.Exists() {
						partTextResult = audioTranscriptionResult.Get("text")
					}

					rawName := functionCallResult.Get("name").String()
					args := functionCallResult.Get("args")
					hasFunctionCallPayload := functionCallResult.Exists() &&
						(strings.TrimSpace(rawName) != "" || args.IsObject() || translatorcommon.IsVertexStreamingFunctionCall(functionCallResult))
					hasThoughtSignature := thoughtSignatureResult.Exists() && thoughtSignatureResult.String() != ""
					hasTextPayload := partTextResult.Exists() && partTextResult.String() != ""
					hasContentPayload := hasTextPayload || hasFunctionCallPayload || inlineDataResult.Exists()

					// Keep a detached signature on its preceding tool, not across text or images.
					if hasThoughtSignature && !hasContentPayload {
						if signature := geminiOpenAIToolThoughtSignature(thoughtSignatureResult.String()); signature != "" && lastToolCall >= 0 {
							toolCalls[lastToolCall], _ = ojson.SetBytes(toolCalls[lastToolCall], "extra_content.google.thought_signature", signature)
						}
						continue
					}

					if partTextResult.Exists() {
						if partTextResult.String() != "" {
							lastToolCall = -1
						}
						// Append text content, distinguishing between regular content and reasoning.
						if partResult.Get("thought").Bool() {
							hasReasoningContent = true
							reasoningContent.WriteString(partTextResult.String())
						} else {
							hasTextContent = true
							textContent.WriteString(partTextResult.String())
						}
					} else if hasFunctionCallPayload {
						// Append function call content to the tool_calls array.
						hasFunctionCall = true
						functionCallItemTemplate := []byte(`{"id":"","type":"function","function":{"name":"","arguments":"{}"}}`)
						fcName := util.RestoreSanitizedToolName(sanitizedNameMap, rawName)
						functionCallID := translatorcommon.VertexFunctionCallID(functionCallResult)
						if functionCallID == "" {
							functionCallID = fmt.Sprintf("%s-%d-%d", fcName, time.Now().UnixNano(), atomic.AddUint64(&functionCallIDCounter, 1))
						}
						functionCallItemTemplate, _ = ojson.SetBytes(functionCallItemTemplate, "id", functionCallID)
						functionCallItemTemplate, _ = ojson.SetBytes(functionCallItemTemplate, "function.name", fcName)
						if args.IsObject() {
							functionCallItemTemplate, _ = ojson.SetBytes(functionCallItemTemplate, "function.arguments", args.Raw)
						}
						if signature := geminiOpenAIToolThoughtSignature(thoughtSignatureResult.String()); signature != "" {
							functionCallItemTemplate, _ = ojson.SetBytes(functionCallItemTemplate, "extra_content.google.thought_signature", signature)
						}
						toolCalls = append(toolCalls, functionCallItemTemplate)
						lastToolCall = len(toolCalls) - 1
					} else if inlineDataResult.Exists() {
						lastToolCall = -1
						if partResult.Get("thought").Bool() {
							continue
						}
						data := inlineDataResult.Get("data").String()
						var mimeType string
						if mediaMIMEType != nil {
							data = inlineDataResult.Get("data").Str
							mimeType = mediaMIMEType(inlineDataResult)
							if data == "" || mimeType == "" {
								omittedInlineMedia = true
								continue
							}
						} else {
							mimeType = inlineDataResult.Get("mimeType").String()
							if mimeType == "" {
								mimeType = inlineDataResult.Get("mime_type").String()
							}
							if mimeType == "" {
								mimeType = "image/png"
							}
						}
						if data != "" {
							imageURL := fmt.Sprintf("data:%s;base64,%s", mimeType, data)
							imagePayload := []byte(`{"type":"image_url","image_url":{"url":""}}`)
							imagePayload, _ = ojson.SetBytes(imagePayload, "index", len(images))
							imagePayload, _ = ojson.SetBytes(imagePayload, "image_url.url", imageURL)
							images = append(images, imagePayload)
						}
					}
				}

				if hasTextContent {
					choiceTemplate, _ = ojson.SetBytes(choiceTemplate, "message.content", textContent.String())
				}
				if hasReasoningContent {
					choiceTemplate, _ = ojson.SetBytes(choiceTemplate, "message.reasoning_content", reasoningContent.String())
				}
				if len(toolCalls) > 0 {
					choiceTemplate, _ = ojson.SetRawBytes(choiceTemplate, "message.tool_calls", translatorcommon.JoinRawArray(toolCalls))
				}
				if len(images) > 0 {
					choiceTemplate, _ = ojson.SetRawBytes(choiceTemplate, "message.images", translatorcommon.JoinRawArray(images))
				}
			}

			if hasFunctionCall {
				choiceTemplate, _ = ojson.SetBytes(choiceTemplate, "finish_reason", "tool_calls")
				choiceTemplate, _ = ojson.SetBytes(choiceTemplate, "native_finish_reason", "tool_calls")
			}

			// Append the constructed choice to the main choices array.
			choicesList = append(choicesList, choiceTemplate)
			return true
		})
		if len(choicesList) > 0 {
			template = translatorcommon.SetRawArrayItems(template, "choices", choicesList)
		}
	}

	if omittedInlineMedia {
		doc := ojson.NewDoc(template)
		translatorcommon.SetInlineMediaWarning(doc)
		return doc.Bytes()
	}
	return template
}

func resolveGeminiOpenAIFinishReason(upstreamFinishReason string, sawToolCall bool) (finishReason, nativeFinishReason string) {
	switch {
	case sawToolCall:
		finishReason = "tool_calls"
	case upstreamFinishReason == "MAX_TOKENS":
		finishReason = "length"
	case isGeminiContentFilterFinishReason(upstreamFinishReason):
		finishReason = "content_filter"
	default:
		finishReason = "stop"
	}
	nativeFinishReason = "stop"
	if upstreamFinishReason != "" {
		nativeFinishReason = strings.ToLower(upstreamFinishReason)
	}
	return finishReason, nativeFinishReason
}

func applyGeminiOpenAIUsageMetadata(template []byte, usageResult ojson.Result) []byte {
	cachedTokenCount := usageResult.Get("cachedContentTokenCount").Int()
	template, _ = ojson.SetBytes(template, "usage.completion_tokens", usageResult.Get("candidatesTokenCount").Int()+usageResult.Get("thoughtsTokenCount").Int())
	if totalTokenCountResult := usageResult.Get("totalTokenCount"); totalTokenCountResult.Type != ojson.Null {
		template, _ = ojson.SetBytes(template, "usage.total_tokens", totalTokenCountResult.Int())
	}
	promptTokenCount := usageResult.Get("promptTokenCount").Int()
	thoughtsTokenCount := usageResult.Get("thoughtsTokenCount").Int()
	template, _ = ojson.SetBytes(template, "usage.prompt_tokens", promptTokenCount)
	if thoughtsTokenCount > 0 {
		template, _ = ojson.SetBytes(template, "usage.completion_tokens_details.reasoning_tokens", thoughtsTokenCount)
	}
	if cachedTokenCount > 0 {
		var err error
		template, err = ojson.SetBytes(template, "usage.prompt_tokens_details.cached_tokens", cachedTokenCount)
		if err != nil {
			log.Printf("gemini openai response: failed to set cached_tokens: %v", err)
		}
	}
	return template
}

func isGeminiContentFilterFinishReason(reason string) bool {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY", "MALFORMED_RESPONSE", "MALFORMED_FUNCTION_CALL":
		return true
	default:
		return false
	}
}

// FinalizeToolInput reports invalid or truncated Vertex tool arguments at EOF.
func (p *convertGeminiResponseToOpenAIChatParams) FinalizeToolInput() [][]byte {
	if p.ToolInputError() != nil {
		return nil
	}
	for idx, active := range p.ActiveToolCall {
		if active != nil {
			p.SetToolInputError(fmt.Errorf("upstream Gemini function call in candidate %d ended before complete arguments", idx))
			return nil
		}
	}
	for idx, incomplete := range p.HasIncompleteToolCall {
		if incomplete {
			p.SetToolInputError(fmt.Errorf("upstream Gemini function call in candidate %d has invalid or incomplete arguments", idx))
			return nil
		}
	}
	return nil
}
