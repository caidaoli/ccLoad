// Package claude provides response translation functionality for Claude API.
// This package handles the conversion of backend client responses into Claude-compatible
// Server-Sent Events (SSE) format, implementing a sophisticated state machine that manages
// different response types including text content, thinking processes, and function calls.
// The translation ensures proper sequencing of SSE events and maintains state across
// multiple response chunks to provide a seamless streaming experience.
package claude

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	translatorcommon "ccLoad/internal/protocol/cliproxy/common"
	geminicommon "ccLoad/internal/protocol/cliproxy/gemini/common"
	"ccLoad/internal/protocol/cliproxy/util"

	"github.com/MoeForge/moego/ojson"
)

// Params holds parameters for response conversion.
type Params struct {
	translatorcommon.ApplyPatchErrorState
	IsGlAPIKey                   bool
	HasFirstResponse             bool
	ResponseType                 int
	ResponseIndex                int
	HasContent                   bool // Tracks whether any content (text, thinking, or tool use) has been output
	ToolNameMap                  map[string]string
	SanitizedNameMap             map[string]string
	SawToolCall                  bool
	HasVisibleOutput             bool
	HasFinalEvents               bool
	FinishReason                 string
	Usage                        translatorcommon.GeminiUsageSnapshot
	FilteredUsage                translatorcommon.GeminiUsageSnapshot
	CurrentToolName              string // Client-facing name of the currently open tool_use block
	CurrentToolIsParameterless   bool   // Whether the open tool_use block was declared parameterless
	CurrentToolInput             translatorcommon.ClaudeToolInput
	ActiveToolCall               *translatorcommon.VertexStreamingToolCall
	PendingToolThoughtSignatures []string
	HasIncompleteToolCall        bool
	LastSignatureTarget          string
	LastThinkingSigned           bool
	UsedToolIDs                  map[string]struct{}
}

const geminiMalformedFunctionCallErrorPayload = `{"type":"error","error":{"type":"api_error","message":"Gemini response finished with MALFORMED_FUNCTION_CALL"}}`

func isGeminiMalformedFunctionCall(finishReason string, hasVisibleOutput bool) bool {
	return strings.EqualFold(strings.TrimSpace(finishReason), "MALFORMED_FUNCTION_CALL") && !hasVisibleOutput
}

func isGeminiNonEmptyFunctionCall(fc ojson.Result) bool {
	if !fc.IsObject() {
		return false
	}
	if strings.TrimSpace(fc.Get("name").String()) != "" || strings.TrimSpace(fc.Get("id").String()) != "" {
		return true
	}
	if partial := fc.Get("partialArgs"); partial.IsArray() && len(partial.Array()) > 0 {
		return true
	}
	if partial := fc.Get("partial_args"); partial.IsArray() && len(partial.Array()) > 0 {
		return true
	}
	if args := fc.Get("args"); args.IsObject() && len(args.Map()) > 0 {
		return true
	}
	return false
}

func resolveGeminiClaudeStopReason(finishReason string, sawToolCall bool) string {
	if sawToolCall {
		return "tool_use"
	}
	switch finishReason {
	case "MAX_TOKENS":
		return "max_tokens"
	case "SAFETY", "RECITATION", "PROHIBITED_CONTENT", "SPII", "BLOCKLIST", "IMAGE_SAFETY", "MALFORMED_RESPONSE":
		return "refusal"
	case "STOP", "FINISH_REASON_UNSPECIFIED", "UNKNOWN", "":
		return "end_turn"
	default:
		return "end_turn"
	}
}

// toolUseIDCounter provides a process-wide unique counter for tool use identifiers.
var toolUseIDCounter uint64

func nextGeminiClaudeFallbackToolUseID(toolName string) string {
	prefix := strings.TrimSpace(toolName)
	if prefix == "" {
		prefix = "tool"
	}
	return util.SanitizeClaudeToolID(fmt.Sprintf("%s-%d_%d", prefix, time.Now().UnixNano(), atomic.AddUint64(&toolUseIDCounter, 1)))
}

func isValidPreservedClaudeToolUseID(rawID string) (string, bool) {
	trimmed := strings.TrimSpace(rawID)
	if trimmed == "" {
		return "", false
	}
	sanitized := util.SanitizeClaudeToolID(trimmed)
	if sanitized != trimmed || util.IsGeminiClaudeToolUseID(sanitized) {
		return "", false
	}
	return sanitized, true
}

func resolveGeminiClaudeToolUseID(rawID, fallbackToolName string, used, reserved map[string]struct{}) string {
	trimmed := strings.TrimSpace(rawID)
	isOccupied := func(id string, allowFirstReserved bool) bool {
		if used != nil {
			if _, exists := used[id]; exists {
				return true
			}
		}
		if !allowFirstReserved && reserved != nil {
			if _, exists := reserved[id]; exists {
				return true
			}
		}
		return false
	}

	if validID, ok := isValidPreservedClaudeToolUseID(trimmed); ok && !isOccupied(validID, true) {
		cloned := strings.Clone(validID)
		if used != nil {
			used[cloned] = struct{}{}
		}
		return cloned
	}

	fallbackPrefix := fallbackToolName
	if trimmed != "" {
		sanitized := util.SanitizeClaudeToolID(trimmed)
		if !util.IsGeminiClaudeToolUseID(sanitized) {
			fallbackPrefix = sanitized
		}
	}
	candidate := nextGeminiClaudeFallbackToolUseID(fallbackPrefix)
	for isOccupied(candidate, false) {
		candidate = nextGeminiClaudeFallbackToolUseID(fallbackPrefix)
	}
	if used != nil {
		used[candidate] = struct{}{}
	}
	return candidate
}

// ConvertGeminiResponseToClaude performs sophisticated streaming response format conversion.
// This function implements a complex state machine that translates backend client responses
// into Claude-compatible Server-Sent Events (SSE) format. It manages different response types
// and handles state transitions between content blocks, thinking processes, and function calls.
//
// Response type states: 0=none, 1=content, 2=thinking, 3=function
// The function maintains state across multiple calls to ensure proper SSE event sequencing.
//
// Parameters:
//   - ctx: The context for the request.
//   - modelName: The name of the model.
//   - rawJSON: The raw JSON response from the Gemini API.
//   - param: A pointer to a parameter object for the conversion.
//
// Returns:
//   - [][]byte: A slice of bytes, each containing a Claude-compatible SSE payload.
func ConvertGeminiResponseToClaude(_ context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	if *param == nil {
		*param = &Params{
			IsGlAPIKey:       false,
			HasFirstResponse: false,
			ResponseType:     0,
			ResponseIndex:    0,
			ToolNameMap:      util.UnambiguousToolNameMapFromClaudeRequest(originalRequestRawJSON),
			SanitizedNameMap: util.SanitizedToolNameMap(originalRequestRawJSON),
			SawToolCall:      false,
			UsedToolIDs:      make(map[string]struct{}),
		}
	}

	output := make([]byte, 0, 1024)
	appendEvent := func(event, payload string) {
		output = translatorcommon.AppendSSEEventString(output, event, payload, 3)
	}
	p := (*param).(*Params)
	if p.ToolInputError() != nil {
		return nil
	}
	emitToolInput := func(partialJSON string) {
		if partialJSON == "" {
			return
		}
		data, _ := translatorcommon.SetStringWithoutHTMLEscape([]byte(fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":""}}`, p.ResponseIndex)), "delta.partial_json", partialJSON)
		appendEvent("content_block_delta", string(data))
	}
	emitCarrierThinkingBlock := func(signature string) {
		appendEvent("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"thinking","thinking":""}}`, p.ResponseIndex))
		data, _ := ojson.SetBytes([]byte(fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"signature_delta","signature":""}}`, p.ResponseIndex)), "delta.signature", signature)
		appendEvent("content_block_delta", string(data))
		appendEvent("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, p.ResponseIndex))
		p.ResponseIndex++
		p.HasContent = true
	}
	closeCurrentBlock := func() {
		if p.ResponseType == 0 {
			return
		}
		wasTool := p.ResponseType == 3
		if wasTool {
			emitToolInput(p.CurrentToolInput.Finish())
		}
		appendEvent("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, p.ResponseIndex))
		p.ResponseIndex++
		p.ResponseType = 0
		if wasTool {
			for _, signature := range p.PendingToolThoughtSignatures {
				emitCarrierThinkingBlock(translatorcommon.EncodeGeminiClaudeCarrierSignature(signature, translatorcommon.GeminiClaudeCarrierPrevious, translatorcommon.GeminiClaudeCarrierFunction))
			}
			p.PendingToolThoughtSignatures = nil
		}
	}
	abortActiveToolCall := func() {
		p.HasIncompleteToolCall = true
		p.LastSignatureTarget = ""
		if p.ActiveToolCall != nil {
			p.ActiveToolCall = nil
			p.PendingToolThoughtSignatures = nil
			if p.ResponseType == 3 {
				p.ResponseIndex++
				p.ResponseType = 0
			}
		}
	}
	appendFinalMessage := func() {
		if p.HasFirstResponse && !p.HasContent {
			appendEvent("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, p.ResponseIndex))
			p.ResponseType = 1
			p.HasContent = true
		}
		if !p.HasContent {
			return
		}
		closeCurrentBlock()
		stopReason := resolveGeminiClaudeStopReason(p.FinishReason, p.SawToolCall)
		usage := p.Usage
		if !usage.Present {
			usage = p.FilteredUsage
		}
		delta := []byte(fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":"%s","stop_sequence":null},"usage":{"input_tokens":%d,"output_tokens":%d}}`, stopReason, usage.ClaudeInputTokens(), usage.ClaudeOutputTokens()))
		if usage.Cached > 0 {
			delta, _ = ojson.SetBytes(delta, "usage.cache_read_input_tokens", usage.Cached)
		}
		appendEvent("message_delta", string(delta))
		appendEvent("message_stop", `{"type":"message_stop"}`)
		p.HasFinalEvents = true
	}

	if bytes.Equal(rawJSON, []byte("[DONE]")) {
		if p.HasFinalEvents || p.ActiveToolCall != nil || p.HasIncompleteToolCall {
			return [][]byte{}
		}
		if isGeminiMalformedFunctionCall(p.FinishReason, p.HasVisibleOutput) {
			closeCurrentBlock()
			if !p.HasFinalEvents {
				appendEvent("error", geminiMalformedFunctionCallErrorPayload)
				p.HasFinalEvents = true
			}
			if len(output) > 0 {
				return [][]byte{output}
			}
			return [][]byte{}
		}
		appendFinalMessage()
		if len(output) > 0 {
			return [][]byte{output}
		}
		return [][]byte{}
	}

	if p.HasFinalEvents {
		return [][]byte{}
	}

	appendSignatureDelta := func(signature string) {
		if signature == "" || (*param).(*Params).ResponseType != 2 {
			return
		}
		data, _ := ojson.SetBytes([]byte(fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"signature_delta","signature":""}}`, (*param).(*Params).ResponseIndex)), "delta.signature", signature)
		appendEvent("content_block_delta", string(data))
		(*param).(*Params).HasContent = true
		p.LastThinkingSigned = true
	}

	appendCarrierThinkingBlock := func(signature string) {
		if signature == "" {
			return
		}
		closeCurrentBlock()
		emitCarrierThinkingBlock(signature)
	}

	appendTrailingCarrierThinkingBlock := func(signature string) {
		target := p.LastSignatureTarget
		if target == geminiClaudeUnsupportedSignatureTarget {
			return
		}
		if p.LastThinkingSigned {
			signature = translatorcommon.EncodeGeminiClaudeCarrierSignature(signature, translatorcommon.GeminiClaudeCarrierStandalone, translatorcommon.GeminiClaudeCarrierAny)
		} else if target != "" {
			signature = translatorcommon.EncodeGeminiClaudeCarrierSignature(signature, translatorcommon.GeminiClaudeCarrierPrevious, target)
		}
		appendCarrierThinkingBlock(signature)
	}

	// Initialize the streaming session with a message_start event
	// This is only sent for the very first response chunk
	if !(*param).(*Params).HasFirstResponse {
		// Create the initial message structure with default values
		// This follows the Claude API specification for streaming message initialization
		messageStartTemplate := []byte(`{"type":"message_start","message":{"id":"","type":"message","role":"assistant","content":[],"model":"claude-3-5-sonnet-20241022","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":0,"output_tokens":0}}}`)

		// Override default values with actual response metadata if available
		if modelVersionResult := ojson.GetBytes(rawJSON, "modelVersion"); modelVersionResult.Exists() {
			messageStartTemplate, _ = ojson.SetBytes(messageStartTemplate, "message.model", modelVersionResult.String())
		}
		if modelName != "" {
			messageStartTemplate, _ = ojson.SetBytes(messageStartTemplate, "message.model", modelName)
		}
		messageStartTemplate, _ = ojson.SetBytes(messageStartTemplate, "message.id",
			translatorcommon.GeminiClaudeMessageID(ojson.GetBytes(rawJSON, "responseId")))
		appendEvent("message_start", string(messageStartTemplate))

		(*param).(*Params).HasFirstResponse = true
	}

	// Process the response parts array from the backend client
	// Each part can contain text content, thinking content, or function calls
	partsResult := ojson.GetBytes(rawJSON, "candidates.0.content.parts")
	if partsResult.IsArray() {
		partResults := partsResult.Array()
		for i := 0; i < len(partResults); i++ {
			partResult := partResults[i]
			if geminicommon.HasUnsupportedPartPayload(partResult, "text", "functionCall") {
				if p.ActiveToolCall != nil {
					abortActiveToolCall()
				}
				closeCurrentBlock()
				p.LastSignatureTarget = geminiClaudeUnsupportedSignatureTarget
				p.LastThinkingSigned = false
				continue
			}

			// Extract the different types of content from each part
			partTextResult := partResult.Get("text")
			functionCallResult := partResult.Get("functionCall")
			partSig := geminicommon.ThoughtSignature(partResult)
			hasThoughtSignature := partSig != ""
			isThought := partResult.Get("thought").Bool()

			if active := p.ActiveToolCall; active != nil && (partTextResult.String() != "" || (functionCallResult.Exists() && !active.CanContinueWith(functionCallResult))) {
				p.SetToolInputError(fmt.Errorf("upstream Gemini content or call identity interrupted incomplete tool arguments"))
				abortActiveToolCall()
				break
			}

			if hasThoughtSignature && (!partTextResult.Exists() || partTextResult.String() == "") && !functionCallResult.Exists() {
				if p.ResponseType == 2 && !p.LastThinkingSigned {
					appendSignatureDelta(partSig)
					continue
				}
				if p.ResponseType == 3 {
					p.PendingToolThoughtSignatures = append(p.PendingToolThoughtSignatures, partSig)
					continue
				}
				appendTrailingCarrierThinkingBlock(partSig)
				continue
			}

			if isThought {
				partText := partTextResult.String()
				if partText == "" || p.ActiveToolCall != nil {
					continue
				}

				if p.ResponseType == 2 && p.LastThinkingSigned {
					closeCurrentBlock()
				}
				if (*param).(*Params).ResponseType == 2 {
					data, _ := ojson.SetBytes([]byte(fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"thinking_delta","thinking":""}}`, (*param).(*Params).ResponseIndex)), "delta.thinking", partText)
					appendEvent("content_block_delta", string(data))
					(*param).(*Params).HasContent = true
				} else {
					closeCurrentBlock()

					appendEvent("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"thinking","thinking":""}}`, (*param).(*Params).ResponseIndex))
					data, _ := ojson.SetBytes([]byte(fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"thinking_delta","thinking":""}}`, (*param).(*Params).ResponseIndex)), "delta.thinking", partText)
					appendEvent("content_block_delta", string(data))
					(*param).(*Params).ResponseType = 2
					(*param).(*Params).HasContent = true
				}
				p.LastThinkingSigned = false
				p.LastSignatureTarget = translatorcommon.GeminiClaudeCarrierText
				if hasThoughtSignature {
					appendSignatureDelta(partSig)
				}
				continue
			}

			// From here on, !isThought (visible text, functionCall, or standalone signature)
			if functionCallResult.Exists() {
				rawToolName := strings.TrimSpace(functionCallResult.Get("name").String())
				upstreamToolName := util.RestoreSanitizedToolName((*param).(*Params).SanitizedNameMap, rawToolName)
				clientToolName := util.MapToolName((*param).(*Params).ToolNameMap, upstreamToolName)

				if active := p.ActiveToolCall; active != nil && active.CanContinueWith(functionCallResult) {
					p.SawToolCall = true
					p.HasVisibleOutput = true
					delta, fcDone := active.Assembler.PushFunctionCall(functionCallResult)
					if err := active.Assembler.Err(); err != nil {
						p.SetToolInputError(err)
						abortActiveToolCall()
						break
					}
					if p.CurrentToolIsParameterless {
						delta = ""
						if fcDone {
							delta = "{}"
						}
					}
					emitToolInput(delta)
					if hasThoughtSignature {
						p.PendingToolThoughtSignatures = append(p.PendingToolThoughtSignatures, partSig)
					}
					if fcDone {
						p.ActiveToolCall = nil
						closeCurrentBlock()
					}
					continue
				}

				if translatorcommon.IsVertexStreamingFunctionCall(functionCallResult) {
					if rawToolName == "" {
						abortActiveToolCall()
						continue
					}
					upstreamID := translatorcommon.VertexFunctionCallID(functionCallResult)
					toolID := resolveGeminiClaudeToolUseID(upstreamID, upstreamToolName, p.UsedToolIDs, nil)
					active := translatorcommon.NewVertexStreamingToolCall(rawToolName, clientToolName, upstreamID, toolID, 0)
					if len(originalRequestRawJSON) > 0 {
						toolNameForClean := clientToolName
						origReq := originalRequestRawJSON
						transReq := requestRawJSON
						active.Assembler.SetArgumentCleaner(func(rawArgs string) string {
							return util.CleanClaudeToolArgumentsWithTranslated(rawArgs, toolNameForClean, origReq, transReq)
						})
					}
					delta, fcDone := active.Assembler.PushFunctionCall(functionCallResult)
					if err := active.Assembler.Err(); err != nil {
						p.SetToolInputError(err)
						p.HasIncompleteToolCall = true
						break
					}

					p.SawToolCall = true
					p.HasVisibleOutput = true
					if hasThoughtSignature {
						appendCarrierThinkingBlock(partSig)
					}
					closeCurrentBlock()

					p.CurrentToolName = clientToolName
					p.CurrentToolIsParameterless = util.ClaudeToolIsParameterless(clientToolName, originalRequestRawJSON)
					data := []byte(fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"","name":"","input":{}}}`, p.ResponseIndex))
					data, _ = ojson.SetBytes(data, "content_block.id", toolID)
					data, _ = ojson.SetBytes(data, "content_block.name", clientToolName)
					appendEvent("content_block_start", string(data))
					p.ResponseType = 3
					p.HasContent = true
					p.LastSignatureTarget = translatorcommon.GeminiClaudeCarrierFunction
					p.LastThinkingSigned = false

					if p.CurrentToolIsParameterless {
						delta = ""
						if fcDone {
							delta = "{}"
						}
					}
					emitToolInput(delta)
					if fcDone {
						closeCurrentBlock()
					} else {
						p.ActiveToolCall = active
					}
					continue
				}

				if p.ResponseType == 3 && upstreamToolName == "" {
					if args := functionCallResult.Get("args"); args.Exists() {
						p.SawToolCall = true
						if args.IsObject() && len(args.Map()) > 0 {
							p.HasVisibleOutput = true
						}
						cleaned := util.CleanClaudeToolArgumentsWithTranslated(args.Raw, p.CurrentToolName, originalRequestRawJSON, requestRawJSON)
						emitToolInput(p.CurrentToolInput.Append(cleaned, p.CurrentToolIsParameterless))
					}
					if hasThoughtSignature {
						p.PendingToolThoughtSignatures = append(p.PendingToolThoughtSignatures, partSig)
					}
					continue
				}
				if !isGeminiNonEmptyFunctionCall(functionCallResult) {
					if hasThoughtSignature {
						appendTrailingCarrierThinkingBlock(partSig)
					}
					continue
				}
				(*param).(*Params).SawToolCall = true
				(*param).(*Params).HasVisibleOutput = true

				if hasThoughtSignature {
					appendCarrierThinkingBlock(partSig)
				}

				closeCurrentBlock()

				p.CurrentToolName = clientToolName
				p.CurrentToolIsParameterless = util.ClaudeToolIsParameterless(clientToolName, originalRequestRawJSON)
				toolID := resolveGeminiClaudeToolUseID(translatorcommon.VertexFunctionCallID(functionCallResult), upstreamToolName, p.UsedToolIDs, nil)
				data := []byte(fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"","name":"","input":{}}}`, p.ResponseIndex))
				data, _ = ojson.SetBytes(data, "content_block.id", toolID)
				data, _ = ojson.SetBytes(data, "content_block.name", clientToolName)
				appendEvent("content_block_start", string(data))

				if args := functionCallResult.Get("args"); args.Exists() {
					cleaned := util.CleanClaudeToolArgumentsWithTranslated(args.Raw, clientToolName, originalRequestRawJSON, requestRawJSON)
					emitToolInput(p.CurrentToolInput.Append(cleaned, p.CurrentToolIsParameterless))
				}
				p.ResponseType = 3
				p.HasContent = true
				p.LastSignatureTarget = translatorcommon.GeminiClaudeCarrierFunction
				p.LastThinkingSigned = false
				continue
			}

			if partTextResult.Exists() {
				partText := partTextResult.String()
				if p.ActiveToolCall != nil {
					continue
				}
				if hasThoughtSignature {
					appendCarrierThinkingBlock(partSig)
				}
				if (*param).(*Params).ResponseType == 1 {
					data, _ := ojson.SetBytes([]byte(fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":""}}`, (*param).(*Params).ResponseIndex)), "delta.text", partText)
					appendEvent("content_block_delta", string(data))
					(*param).(*Params).HasContent = true
				} else {
					closeCurrentBlock()
					appendEvent("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":""}}`, (*param).(*Params).ResponseIndex))
					data, _ := ojson.SetBytes([]byte(fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":""}}`, (*param).(*Params).ResponseIndex)), "delta.text", partText)
					appendEvent("content_block_delta", string(data))
					(*param).(*Params).ResponseType = 1
					(*param).(*Params).HasContent = true
				}
				if partText != "" {
					p.LastSignatureTarget = translatorcommon.GeminiClaudeCarrierText
					p.LastThinkingSigned = false
					if strings.TrimSpace(partText) != "" {
						p.HasVisibleOutput = true
					}
				}
				if hasThoughtSignature && partText != "" {
					// Keep explicitly signed text parts isolated from subsequent unsigned text.
					closeCurrentBlock()
				}
				continue
			}
		}
	}

	finishReason := strings.ToUpper(strings.TrimSpace(ojson.GetBytes(rawJSON, "candidates.0.finishReason").Str))
	if finishReason != "" {
		p.FinishReason = finishReason
	}

	hasUsage := p.Usage.Merge(ojson.GetBytes(rawJSON, "usageMetadata")) ||
		p.Usage.Merge(ojson.GetBytes(rawJSON, "usage_metadata"))
	if !p.Usage.Present && !p.FilteredUsage.Merge(ojson.GetBytes(rawJSON, "cpaUsageMetadata")) {
		p.FilteredUsage.Merge(ojson.GetBytes(rawJSON, "cpa_usage_metadata"))
	}

	if isGeminiMalformedFunctionCall(p.FinishReason, p.HasVisibleOutput) {
		closeCurrentBlock()
		appendEvent("error", geminiMalformedFunctionCallErrorPayload)
		p.HasFinalEvents = true
		return [][]byte{output}
	}

	if hasUsage && finishReason != "" && p.ActiveToolCall == nil && !p.HasIncompleteToolCall {
		appendFinalMessage()
	}

	return [][]byte{output}
}

// ConvertGeminiResponseToClaudeNonStream converts a non-streaming Gemini response to a non-streaming Claude response.
//
// Parameters:
//   - ctx: The context for the request.
//   - modelName: The name of the model.
//   - rawJSON: The raw JSON response from the Gemini API.
//   - param: A pointer to a parameter object for the conversion.
//
// Returns:
//   - []byte: A Claude-compatible JSON response.
func ConvertGeminiResponseToClaudeNonStream(_ context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, _ *any) []byte {
	_ = requestRawJSON

	root := ojson.ParseBytes(rawJSON)
	toolNameMap := util.UnambiguousToolNameMapFromClaudeRequest(originalRequestRawJSON)
	sanitizedNameMap := util.SanitizedToolNameMap(originalRequestRawJSON)

	out := []byte(`{"id":"","type":"message","role":"assistant","model":"","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":0,"output_tokens":0}}`)
	out, _ = ojson.SetBytes(out, "id", translatorcommon.GeminiClaudeMessageID(root.Get("responseId")))
	out, _ = ojson.SetBytes(out, "model", root.Get("modelVersion").String())
	if modelName != "" {
		out, _ = ojson.SetBytes(out, "model", modelName)
	}

	var usage translatorcommon.GeminiUsageSnapshot
	if usage.Merge(root.Get("usageMetadata")) {
		out, _ = ojson.SetBytes(out, "usage.input_tokens", usage.ClaudeInputTokens())
		out, _ = ojson.SetBytes(out, "usage.output_tokens", usage.ClaudeOutputTokens())
		if usage.Cached > 0 {
			out, _ = ojson.SetBytes(out, "usage.cache_read_input_tokens", usage.Cached)
		}
	} else {
		out, _ = ojson.DeleteBytes(out, "usage")
	}

	parts := root.Get("candidates.0.content.parts")
	textBuilder := strings.Builder{}
	thinkingBuilder := strings.Builder{}
	var thinkingSignature string
	hasToolCall := false
	hasVisibleOutput := false
	lastSignatureTarget := ""
	lastBlockSignedThinking := false
	usedToolIDs := make(map[string]struct{})
	reservedToolIDs := make(map[string]struct{})
	if parts.IsArray() {
		parts.ForEach(func(_, part ojson.Result) bool {
			if !part.Get("thought").Bool() {
				if id, ok := isValidPreservedClaudeToolUseID(translatorcommon.VertexFunctionCallID(part.Get("functionCall"))); ok {
					reservedToolIDs[id] = struct{}{}
				}
			}
			return true
		})
	}
	var blocks [][]byte

	flushText := func() {
		if textBuilder.Len() == 0 {
			return
		}
		block := []byte(`{"type":"text","text":""}`)
		block, _ = ojson.SetBytes(block, "text", textBuilder.String())
		blocks = append(blocks, block)
		textBuilder.Reset()
	}

	flushThinking := func() {
		if thinkingBuilder.Len() == 0 && thinkingSignature == "" {
			return
		}
		block := []byte(`{"type":"thinking","thinking":""}`)
		block, _ = ojson.SetBytes(block, "thinking", thinkingBuilder.String())
		if thinkingSignature != "" {
			block, _ = ojson.SetBytes(block, "signature", thinkingSignature)
		}
		blocks = append(blocks, block)
		thinkingBuilder.Reset()
		lastBlockSignedThinking = thinkingSignature != ""
		thinkingSignature = ""
	}

	appendCarrierThinkingBlock := func(signature string) {
		if signature == "" {
			return
		}
		carrier := []byte(`{"type":"thinking","thinking":"","signature":""}`)
		carrier, _ = ojson.SetBytes(carrier, "signature", signature)
		blocks = append(blocks, carrier)
	}

	if parts.IsArray() {
		for _, part := range parts.Array() {
			if geminicommon.HasUnsupportedPartPayload(part, "text", "functionCall") {
				flushThinking()
				flushText()
				lastSignatureTarget = geminiClaudeUnsupportedSignatureTarget
				lastBlockSignedThinking = false
				continue
			}
			partSig := geminicommon.ThoughtSignature(part)

			text := part.Get("text")
			functionCall := part.Get("functionCall")
			isThought := part.Get("thought").Bool()

			if isThought && (text.String() != "" || partSig == "") {
				flushText()
				if thinkingSignature != "" && text.String() != "" {
					flushThinking()
				}
				if partSig != "" {
					thinkingSignature = partSig
				}
				if text.Exists() && text.String() != "" {
					thinkingBuilder.WriteString(text.String())
					lastSignatureTarget = translatorcommon.GeminiClaudeCarrierText
					lastBlockSignedThinking = false
				}
				continue
			}

			// If this is a part without visible text or function call, and thinking is in progress:
			// this signature belongs to the thinking block!
			if (!text.Exists() || text.String() == "") && !functionCall.Exists() {
				if thinkingBuilder.Len() > 0 && thinkingSignature == "" && partSig != "" {
					thinkingSignature = partSig
					continue
				}
				if partSig != "" {
					if lastSignatureTarget == geminiClaudeUnsupportedSignatureTarget {
						continue
					}
					flushThinking()
					flushText()
					if lastBlockSignedThinking {
						partSig = translatorcommon.EncodeGeminiClaudeCarrierSignature(partSig, translatorcommon.GeminiClaudeCarrierStandalone, translatorcommon.GeminiClaudeCarrierAny)
					} else if lastSignatureTarget != "" {
						partSig = translatorcommon.EncodeGeminiClaudeCarrierSignature(partSig, translatorcommon.GeminiClaudeCarrierPrevious, lastSignatureTarget)
					}
					appendCarrierThinkingBlock(partSig)
					continue
				}
				continue
			}

			// From here on, !isThought (visible text or functionCall)
			flushThinking()

			if functionCall.Exists() {
				if !isGeminiNonEmptyFunctionCall(functionCall) {
					if partSig != "" {
						flushText()
						appendCarrierThinkingBlock(partSig)
					}
					continue
				}
				flushText()
				if partSig != "" {
					appendCarrierThinkingBlock(partSig)
				}
				hasToolCall = true
				hasVisibleOutput = true
				lastSignatureTarget = translatorcommon.GeminiClaudeCarrierFunction
				lastBlockSignedThinking = false

				upstreamToolName := functionCall.Get("name").String()
				upstreamToolName = util.RestoreSanitizedToolName(sanitizedNameMap, upstreamToolName)
				clientToolName := util.MapToolName(toolNameMap, upstreamToolName)
				toolID := resolveGeminiClaudeToolUseID(translatorcommon.VertexFunctionCallID(functionCall), upstreamToolName, usedToolIDs, reservedToolIDs)
				toolBlock := []byte(`{"type":"tool_use","id":"","name":"","input":{}}`)
				toolBlock, _ = ojson.SetBytes(toolBlock, "id", toolID)
				toolBlock, _ = ojson.SetBytes(toolBlock, "name", clientToolName)
				inputRaw := "{}"
				if args := functionCall.Get("args"); args.Exists() && ojson.Valid(args.Raw) && args.IsObject() {
					inputRaw = util.CleanClaudeToolArgumentsWithTranslated(args.Raw, clientToolName, originalRequestRawJSON, requestRawJSON)
				}
				toolBlock, _ = ojson.SetRawBytes(toolBlock, "input", []byte(inputRaw))
				blocks = append(blocks, toolBlock)
				continue
			}

			if text.Exists() && text.String() != "" {
				if partSig != "" {
					flushText()
					appendCarrierThinkingBlock(partSig)
				}
				textBuilder.WriteString(text.String())
				if strings.TrimSpace(text.String()) != "" {
					hasVisibleOutput = true
				}
				lastSignatureTarget = translatorcommon.GeminiClaudeCarrierText
				lastBlockSignedThinking = false
				if partSig != "" {
					flushText()
				}
				continue
			}

			if partSig != "" {
				flushText()
				appendCarrierThinkingBlock(partSig)
				continue
			}
		}
	}

	flushThinking()
	flushText()

	if len(blocks) > 0 {
		out, _ = ojson.SetRawBytes(out, "content", translatorcommon.JoinRawArray(blocks))
	}

	finishReason := strings.ToUpper(strings.TrimSpace(root.Get("candidates.0.finishReason").Str))
	if isGeminiMalformedFunctionCall(finishReason, hasVisibleOutput) {
		return []byte(geminiMalformedFunctionCallErrorPayload)
	}
	out, _ = ojson.SetBytes(out, "stop_reason", resolveGeminiClaudeStopReason(finishReason, hasToolCall))

	return out
}

// ClaudeTokenCount builds an Anthropic token count response.
func ClaudeTokenCount(ctx context.Context, count int64) []byte {
	return translatorcommon.ClaudeInputTokensJSON(count)
}

// FinalizeToolInput reports invalid or truncated Vertex tool arguments at EOF.
func (p *Params) FinalizeToolInput() [][]byte {
	if p.ToolInputError() == nil && (p.ActiveToolCall != nil || p.HasIncompleteToolCall) {
		p.SetToolInputError(fmt.Errorf("upstream Gemini function call ended before complete arguments"))
	}
	return nil
}
