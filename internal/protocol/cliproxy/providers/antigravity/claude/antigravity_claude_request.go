// Package claude provides request translation functionality for Claude Code API compatibility.
// This package handles the conversion of Claude Code API requests into Antigravity-compatible
// JSON format, transforming message contents, system instructions, and tool declarations
// into the format expected by Antigravity API clients. It performs JSON data transformation
// to ensure compatibility between Claude Code API format and Antigravity API's expected format.
package claude

import (
	"context"
	"strings"

	translatorcommon "ccLoad/internal/protocol/cliproxy/common"
	"ccLoad/internal/protocol/cliproxy/gemini/common"
	antigravitygemini "ccLoad/internal/protocol/cliproxy/providers/antigravity/gemini"
	sigcompat "ccLoad/internal/protocol/cliproxy/signature"
	"ccLoad/internal/protocol/cliproxy/thinking"
	"ccLoad/internal/protocol/cliproxy/util"

	"github.com/MoeForge/moego/ojson"
)

func resolveThinkingSignature(modelName, thinkingText, rawSignature string) string {
	signature, errSignature := resolveThinkingSignatureRequired(context.Background(), modelName, thinkingText, rawSignature)
	if errSignature != nil {
		return ""
	}
	return signature
}

func resolveThinkingSignatureRequired(ctx context.Context, modelName, thinkingText, rawSignature string) (string, error) {
	targetProvider := sigcompat.SignatureProviderFromModelName(modelName)
	if targetProvider == sigcompat.SignatureProviderGemini {
		innerSignature, _, targetKind, marked, okCarrier := decodeGeminiClaudeCarrierSignature(rawSignature)
		if !okCarrier {
			return "", nil
		}
		blockKind := sigcompat.SignatureBlockKindGeminiModelPart
		if marked && targetKind == geminiClaudeCarrierFunction {
			blockKind = sigcompat.SignatureBlockKindGeminiFunctionCall
		}
		return resolveProviderCompatibleSignature(targetProvider, innerSignature, blockKind), nil
	}
	if signature := resolveProviderCompatibleSignature(targetProvider, rawSignature, sigcompat.SignatureBlockKindUnknown); signature != "" {
		return signature, nil
	}
	return resolveBypassModeSignatureForProvider(targetProvider, rawSignature), nil
}

func resolveBypassModeSignatureForProvider(targetProvider sigcompat.SignatureProvider, rawSignature string) string {
	if rawSignature == "" {
		return ""
	}
	if targetProvider != sigcompat.SignatureProviderClaude && targetProvider != sigcompat.SignatureProviderUnknown {
		return ""
	}
	if targetProvider == sigcompat.SignatureProviderClaude {
		signature, ok := sigcompat.CompatibleAntigravityClaudeThinkingSignature(rawSignature)
		if !ok {
			return ""
		}
		return signature
	}
	normalized, err := normalizeClaudeBypassSignature(rawSignature)
	if err != nil {
		return ""
	}
	return normalized
}

func hasResolvedThinkingSignature(modelName, signature string) bool {
	targetProvider := sigcompat.SignatureProviderFromModelName(modelName)
	if targetProvider == sigcompat.SignatureProviderClaude {
		_, ok := sigcompat.CompatibleAntigravityClaudeThinkingSignature(signature)
		return ok
	}
	if _, ok := sigcompat.CompatibleSignatureForProvider(targetProvider, signature); ok {
		return true
	}
	return signature != ""
}

func resolveProviderCompatibleSignature(targetProvider sigcompat.SignatureProvider, rawSignature string, blockKind sigcompat.SignatureBlockKind) string {
	if rawSignature == "" {
		return ""
	}
	if targetProvider == sigcompat.SignatureProviderClaude {
		signature, ok := sigcompat.CompatibleAntigravityClaudeThinkingSignature(rawSignature)
		if !ok {
			return ""
		}
		return signature
	}
	signature, ok := sigcompat.CompatibleSignatureForProviderBlock(targetProvider, rawSignature, blockKind)
	if !ok {
		return ""
	}
	return signature
}

func resolveToolUseThoughtSignature(modelName string, contentResult ojson.Result, allowSyntheticFallback bool) string {
	targetProvider := sigcompat.SignatureProviderFromModelName(modelName)
	if targetProvider == sigcompat.SignatureProviderGemini {
		for _, path := range []string{
			"signature",
			"thought_signature",
			"extra_content.google.thought_signature",
		} {
			if signatureResult := contentResult.Get(path); signatureResult.Exists() {
				if signature := resolveProviderCompatibleSignature(targetProvider, signatureResult.String(), sigcompat.SignatureBlockKindGeminiFunctionCall); signature != "" {
					return signature
				}
			}
		}
		if allowSyntheticFallback {
			return sigcompat.GeminiSkipThoughtSignatureValidator
		}
		return ""
	}

	for _, path := range []string{
		"signature",
		"thought_signature",
		"extra_content.google.thought_signature",
	} {
		if signatureResult := contentResult.Get(path); signatureResult.Exists() {
			if signature := resolveProviderCompatibleSignature(targetProvider, signatureResult.String(), sigcompat.SignatureBlockKindUnknown); signature != "" {
				return signature
			}
		}
	}
	if targetProvider == sigcompat.SignatureProviderClaude {
		return ""
	}
	return sigcompat.GeminiSkipThoughtSignatureValidator
}

func firstToolUseSignatureField(contentResult ojson.Result) (string, string, bool) {
	for _, path := range []string{
		"signature",
		"thought_signature",
		"extra_content.google.thought_signature",
	} {
		signatureResult := contentResult.Get(path)
		if signatureResult.Exists() {
			return path, signatureResult.String(), true
		}
	}
	return "", "", false
}

func logDroppedAntigravityThinkingSignature(modelName string, messageIndex, contentIndex int, thinkingText string, signatureResult ojson.Result) {
	_, _, _, _, _ = modelName, messageIndex, contentIndex, thinkingText, signatureResult
}

func logDroppedAntigravityEmptyThinking(modelName string, messageIndex, contentIndex int) {
	_, _, _ = modelName, messageIndex, contentIndex
}

func logDroppedAntigravityToolUseSignature(modelName string, messageIndex, contentIndex int, contentResult ojson.Result) {
	path, rawSignature, ok := firstToolUseSignatureField(contentResult)
	if !ok {
		return
	}
	_, _, _, _, _ = modelName, messageIndex, contentIndex, path, rawSignature
}

// ConvertClaudeRequestToAntigravity parses and transforms a Claude Code API request into Antigravity API format.
// It extracts the model name, system instruction, message contents, and tool declarations
// from the raw JSON request and returns them in the format expected by the Antigravity API.
// The function performs the following transformations:
// 1. Extracts the model information from the request
// 2. Restructures the JSON to match Antigravity API format
// 3. Converts system instructions to the expected format
// 4. Maps message contents with proper role transformations
// 5. Handles tool declarations and tool choices
// 6. Maps generation configuration parameters
//
// Parameters:
//   - modelName: The name of the model to use for the request
//   - rawJSON: The raw JSON request data from the Claude Code API
//   - stream: A boolean indicating if the request is for a streaming response (unused in current implementation)
//
// Returns:
//   - []byte: The transformed request data in Antigravity API format
func ConvertClaudeRequestToAntigravity(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	return convertClaudeRequestToAntigravity(modelName, inputRawJSON, stream)

}

// convertClaudeRequestToAntigravity also reports an attachment Antigravity
// cannot receive when it leaves a user turn with nothing to send.
func convertClaudeRequestToAntigravity(modelName string, inputRawJSON []byte, _ bool) ([]byte, error) {
	// The internal commentary marker must be restored as assistant text before
	// any thinking handling, so it is never dropped or treated as reasoning.
	rawJSON, _ := sigcompat.RestoreCodexCommentaryMarkers(inputRawJSON)
	for _, message := range ojson.GetBytesNoCopy(rawJSON, "messages").Array() {
		if err := validateClaudeAttachmentMIME(message.Get("content")); err != nil {
			return nil, err
		}
	}
	if shouldBuildAntigravityWebSearchRequest(modelName, rawJSON) {
		return buildAntigravityWebSearchRequest(modelName, rawJSON), nil
	}
	var drops translatorcommon.UserTurnDrops
	functionNameMap := util.SanitizedFunctionNameMap(rawJSON)

	// system instruction
	systemParts := make([][]byte, 0, 2)
	systemResult := ojson.GetBytes(rawJSON, "system")
	if systemResult.IsArray() {
		systemResults := systemResult.Array()
		for i := 0; i < len(systemResults); i++ {
			systemPromptResult := systemResults[i]
			systemTypePromptResult := systemPromptResult.Get("type")
			if systemTypePromptResult.Type == ojson.String && systemTypePromptResult.String() == "text" {
				systemPrompt := systemPromptResult.Get("text").String()
				if systemPrompt == "" || util.IsClaudeCodeAttributionSystemText(systemPrompt) {
					continue
				}
				partJSON, _ := ojson.SetBytes(nil, "text", systemPrompt)
				systemParts = append(systemParts, partJSON)
			}
		}
	} else if systemResult.Type == ojson.String && systemResult.Str != "" && !util.IsClaudeCodeAttributionSystemText(systemResult.Str) {
		partJSON, _ := ojson.SetBytes(nil, "text", systemResult.Str)
		systemParts = append(systemParts, partJSON)
	}

	// contents
	contentItems := translatorcommon.NewRawArrayItems(ojson.GetBytes(rawJSON, "messages.#").Int())

	// tool_use_id → tool_name lookup, populated incrementally during the main loop.
	// Claude's tool_result references tool_use by ID; Gemini requires functionResponse.name.
	toolNameByID := make(map[string]string)
	var pendingToolUseIDs []string

	messagesResult := ojson.GetBytes(rawJSON, "messages")
	if messagesResult.IsArray() {
		messageResults := messagesResult.Array()
		numMessages := len(messageResults)
		for i := 0; i < numMessages; i++ {
			messageResult := messageResults[i]
			roleResult := messageResult.Get("role")
			if roleResult.Type != ojson.String {
				continue
			}
			originalRole := roleResult.String()
			var precedingToolUseIDs []string
			if originalRole != "system" && originalRole != "developer" {
				precedingToolUseIDs = pendingToolUseIDs
				pendingToolUseIDs = nil
			}
			role := originalRole
			switch role {
			case "assistant":
				role = "model"
			case "system", "developer":
				role = "user"
			}
			partItems := make([][]byte, 0, 4)
			appendDetachedCarrier := func(signature string, _ bool) {
				carrier := []byte(`{"text":"","thoughtSignature":""}`)
				carrier, _ = ojson.SetBytes(carrier, "thoughtSignature", signature)
				partItems = append(partItems, carrier)
			}
			pendingDetachedSignature := ""
			pendingDetachedTargetKind := ""
			clearPendingDetachedSignature := func() {
				pendingDetachedSignature = ""
				pendingDetachedTargetKind = ""
			}
			setPendingDetachedSignature := func(signature, targetKind string) {
				if pendingDetachedSignature != "" {
					appendDetachedCarrier(pendingDetachedSignature, true)
				}
				pendingDetachedSignature = signature
				pendingDetachedTargetKind = targetKind
			}
			contentsResult := messageResult.Get("content")
			if originalRole == "system" || originalRole == "developer" {
				if reminderText, ok := translatorcommon.ClaudeMessageSystemReminderText(contentsResult); ok {
					partJSON := []byte(`{}`)
					partJSON, _ = ojson.SetBytes(partJSON, "text", reminderText)
					partItems = append(partItems, partJSON)
					contentItems = append(contentItems, antigravityClaudeContent(role, partItems))
				}
				continue
			}
			if contentsResult.IsArray() {
				if originalRole == "user" {
					contentsResult = translatorcommon.AlignClaudeToolResults(contentsResult, precedingToolUseIDs)
				}
				contentResults := contentsResult.Array()
				numContents := len(contentResults)
				for j := 0; j < numContents; j++ {
					contentResult := contentResults[j]
					contentTypeResult := contentResult.Get("type")
					if contentTypeResult.Type == ojson.String && contentTypeResult.String() == "thinking" {
						if originalRole != "assistant" {
							continue
						}
						// Use GetThinkingText to handle wrapped thinking objects
						thinkingText := thinking.GetThinkingText(contentResult)
						signatureResult := contentResult.Get("signature")
						signature := resolveThinkingSignature(modelName, thinkingText, signatureResult.String())
						if signature != "" && pendingDetachedSignature != "" {
							if pendingDetachedSignature != signature {
								appendDetachedCarrier(pendingDetachedSignature, false)
							}
							clearPendingDetachedSignature()
						}
						signatureFromPendingCarrier := false
						if signature == "" && thinkingText != "" && pendingDetachedSignature != "" {
							if pendingDetachedTargetKind == "" || pendingDetachedTargetKind == geminiClaudeCarrierAny || pendingDetachedTargetKind == geminiClaudeCarrierText {
								signature = pendingDetachedSignature
								signatureFromPendingCarrier = true
							} else {
								appendDetachedCarrier(pendingDetachedSignature, true)
							}
							clearPendingDetachedSignature()
						}

						isGeminiSignature := sigcompat.SignatureProviderFromModelName(modelName) == sigcompat.SignatureProviderGemini

						isUnsigned := !hasResolvedThinkingSignature(modelName, signature)

						// Drop unsupported history without changing the current thinking request.
						if isUnsigned && !isGeminiSignature {
							logDroppedAntigravityThinkingSignature(modelName, i, j, thinkingText, signatureResult)
							continue
						}

						nextAcceptsDetachedSignature := false
						nextTargetKind := geminiClaudeCarrierAny
						if j+1 < numContents {
							switch contentResults[j+1].Get("type").String() {
							case "text":
								nextAcceptsDetachedSignature = true
								nextTargetKind = geminiClaudeCarrierText
							case "tool_use":
								nextAcceptsDetachedSignature = true
								nextTargetKind = geminiClaudeCarrierFunction
							}
						}
						_, carrierDirection, carrierTargetKind, markedCarrier, validCarrier := decodeGeminiClaudeCarrierSignature(signatureResult.String())

						// Gemini places the signature on the visible text/function part that
						// follows hidden thought text. Keep the thought text, but defer its
						// opaque signature to that native neighboring part.
						if thinkingText != "" {
							partJSON := []byte(`{}`)
							partJSON, _ = ojson.SetBytes(partJSON, "thought", true)
							partJSON, _ = ojson.SetBytes(partJSON, "text", thinkingText)
							if signatureFromPendingCarrier {
								partJSON, _ = ojson.SetBytes(partJSON, "thoughtSignature", signature)
							} else if markedCarrier {
								carrierTargetsNext := carrierTargetKind == geminiClaudeCarrierAny || carrierTargetKind == nextTargetKind
								if validCarrier && carrierDirection == geminiClaudeCarrierStandalone && (carrierTargetKind == geminiClaudeCarrierText || carrierTargetKind == geminiClaudeCarrierAny) {
									partJSON, _ = ojson.SetBytes(partJSON, "thoughtSignature", signature)
								} else if validCarrier && carrierDirection == geminiClaudeCarrierNext && nextAcceptsDetachedSignature && carrierTargetsNext {
									setPendingDetachedSignature(signature, carrierTargetKind)
								}
							} else if isGeminiSignature && nextAcceptsDetachedSignature {
								setPendingDetachedSignature(signature, nextTargetKind)
							} else if signature != "" {
								partJSON, _ = ojson.SetBytes(partJSON, "thoughtSignature", signature)
							}
							partItems = append(partItems, partJSON)
							continue
						}

						if !isGeminiSignature {
							logDroppedAntigravityEmptyThinking(modelName, i, j)
							continue
						}
						if markedCarrier && !validCarrier {
							continue
						}
						if markedCarrier && carrierDirection == geminiClaudeCarrierNext {
							if geminiClaudeCarrierMatchesAdjacent(contentResults, j, carrierDirection, carrierTargetKind) {
								setPendingDetachedSignature(signature, carrierTargetKind)
							}
							continue
						}
						if markedCarrier && carrierDirection == geminiClaudeCarrierStandalone {
							appendDetachedCarrier(signature, false)
							continue
						}

						// Tagged trailing carriers bind backward even when another semantic
						// block follows. Untagged legacy carriers retain adjacency behavior.
						bindBackward := markedCarrier && carrierDirection == geminiClaudeCarrierPrevious
						if bindBackward && !geminiClaudeCarrierMatchesAdjacent(contentResults, j, carrierDirection, carrierTargetKind) {
							continue
						}
						if !bindBackward && nextAcceptsDetachedSignature {
							setPendingDetachedSignature(signature, nextTargetKind)
							continue
						}
						attached := false
						foundSemanticPart := false
						for partIndex := len(partItems) - 1; partIndex >= 0; partIndex-- {
							part := ojson.ParseBytes(partItems[partIndex])
							partTargetKind := ""
							switch {
							case part.Get("functionCall").Exists():
								partTargetKind = geminiClaudeCarrierFunction
							case part.Get("text").Exists() && part.Get("text").String() != "":
								partTargetKind = geminiClaudeCarrierText
							default:
								continue
							}
							foundSemanticPart = true
							if markedCarrier && carrierTargetKind != geminiClaudeCarrierAny && carrierTargetKind != partTargetKind {
								break
							}
							partSignature := strings.TrimSpace(part.Get("thoughtSignature").String())
							replaceFallback := bindBackward && partTargetKind == geminiClaudeCarrierFunction && partSignature == sigcompat.GeminiSkipThoughtSignatureValidator
							if partSignature == "" || replaceFallback {
								partItems[partIndex], _ = ojson.SetBytes(partItems[partIndex], "thoughtSignature", signature)
								attached = true
							}
							break
						}
						if !attached && (foundSemanticPart || bindBackward) {
							appendDetachedCarrier(signature, false)
						} else if !attached {
							setPendingDetachedSignature(signature, carrierTargetKind)
						}
					} else if contentTypeResult.Type == ojson.String && contentTypeResult.String() == "text" {
						prompt := contentResult.Get("text").String()
						// Skip empty text parts to avoid Gemini API error:
						// "required oneof field 'data' must have one initialized field"
						if prompt == "" {
							continue
						}
						partJSON := []byte(`{}`)
						partJSON, _ = ojson.SetBytes(partJSON, "text", prompt)
						if pendingDetachedSignature != "" {
							if pendingDetachedTargetKind == "" || pendingDetachedTargetKind == geminiClaudeCarrierAny || pendingDetachedTargetKind == geminiClaudeCarrierText {
								partJSON, _ = ojson.SetBytes(partJSON, "thoughtSignature", pendingDetachedSignature)
							} else {
								appendDetachedCarrier(pendingDetachedSignature, true)
							}
							clearPendingDetachedSignature()
						}
						partItems = append(partItems, partJSON)
					} else if contentTypeResult.Type == ojson.String && contentTypeResult.String() == "tool_use" {
						// NOTE: Do NOT inject dummy thinking blocks here.
						// Antigravity API validates signatures, so dummy values are rejected.

						originalFunctionName := contentResult.Get("name").String()
						functionName := util.MapSanitizedFunctionName(functionNameMap, originalFunctionName)
						argsResult := contentResult.Get("input")
						functionID := contentResult.Get("id").String()

						if functionID != "" && originalFunctionName != "" {
							toolNameByID[functionID] = originalFunctionName
						}

						argsRaw := argsResult.Raw
						switch argsResult.Type {
						case ojson.Null:
							argsRaw = `{}` // Missing or null input represents a parameterless call.
						case ojson.String:
							// Parse JSON-encoded object strings while preserving other strings as JSON strings.
							if parsed := ojson.Parse(argsResult.String()); parsed.IsObject() {
								argsRaw = parsed.Raw
							}
						}

						partJSON := []byte(`{}`)

						signature := resolveToolUseThoughtSignature(modelName, contentResult, true)
						if pendingDetachedSignature != "" {
							pendingMatchesTool := pendingDetachedTargetKind == "" || pendingDetachedTargetKind == geminiClaudeCarrierAny || pendingDetachedTargetKind == geminiClaudeCarrierFunction
							if pendingMatchesTool && (signature == "" || signature == sigcompat.GeminiSkipThoughtSignatureValidator) {
								signature = pendingDetachedSignature
							} else {
								appendDetachedCarrier(pendingDetachedSignature, true)
							}
							clearPendingDetachedSignature()
						}
						if signature != "" {
							partJSON, _ = ojson.SetBytes(partJSON, "thoughtSignature", signature)
						} else {
							logDroppedAntigravityToolUseSignature(modelName, i, j, contentResult)
						}

						if functionID != "" {
							partJSON, _ = ojson.SetBytes(partJSON, "functionCall.id", functionID)
						}
						partJSON, _ = ojson.SetBytes(partJSON, "functionCall.name", functionName)
						partJSON, _ = ojson.SetRawBytes(partJSON, "functionCall.args", []byte(argsRaw))
						partItems = append(partItems, partJSON)
						if originalRole == "assistant" {
							pendingToolUseIDs = append(pendingToolUseIDs, functionID)
						}
					} else if contentTypeResult.Type == ojson.String && contentTypeResult.String() == "tool_result" {
						toolCallID := contentResult.Get("tool_use_id").String()
						if toolCallID != "" {
							funcName, ok := toolNameByID[toolCallID]
							if !ok {
								// Fallback: derive a semantic name from the ID by stripping
								// the last two dash-separated segments (e.g. "get_weather-call-123" → "get_weather").
								// Only use the raw ID as a last resort when the heuristic produces an empty string.
								parts := strings.Split(toolCallID, "-")
								if len(parts) > 2 {
									funcName = strings.Join(parts[:len(parts)-2], "-")
								}
								if funcName == "" {
									funcName = toolCallID
								}
							}
							functionResponseResult := contentResult.Get("content")

							functionResponseJSON := []byte(`{}`)
							functionResponseJSON, _ = ojson.SetBytes(functionResponseJSON, "id", toolCallID)
							functionResponseJSON, _ = ojson.SetBytes(functionResponseJSON, "name", util.MapSanitizedFunctionName(functionNameMap, funcName))

							responsePath := "response.result"
							if contentResult.Get("is_error").Type == ojson.True {
								responsePath = "response.error"
							}

							responseData := ""
							if functionResponseResult.Type == ojson.String {
								responseData = functionResponseResult.String()
								functionResponseJSON, _ = ojson.SetBytes(functionResponseJSON, responsePath, responseData)
							} else if functionResponseResult.IsArray() {
								frResults := functionResponseResult.Array()
								nonImageItems := make([][]byte, 0, len(frResults))
								imagePartItems := make([][]byte, 0, 2)
								for _, fr := range frResults {
									if fr.Get("type").String() == "image" && fr.Get("source.type").String() == "base64" {
										if part := claudeBase64InlineData(fr.Get("source")); part != nil {
											imagePartItems = append(imagePartItems, part)
										}
										continue
									}
									if fr.Get("type").String() == "document" {
										if docPartJSON := claudeBase64InlineData(fr.Get("source")); docPartJSON != nil {
											imagePartItems = append(imagePartItems, docPartJSON)
											continue
										}
									}

									nonImageItems = append(nonImageItems, []byte(fr.Raw))
								}

								if len(nonImageItems) == 1 {
									functionResponseJSON = translatorcommon.SetGeminiFunctionResponseRaw(functionResponseJSON, responsePath, string(nonImageItems[0]))
								} else if len(nonImageItems) > 1 {
									functionResponseJSON = translatorcommon.SetGeminiFunctionResponseRaw(functionResponseJSON, responsePath, string(translatorcommon.JoinRawArray(nonImageItems)))
								} else {
									functionResponseJSON, _ = ojson.SetBytes(functionResponseJSON, responsePath, "")
								}

								// Place image data inside functionResponse.parts as inlineData
								// instead of as sibling parts in the outer content, to avoid
								// base64 data bloating the text context.
								if len(imagePartItems) > 0 {
									functionResponseJSON, _ = ojson.SetRawBytes(functionResponseJSON, "parts", translatorcommon.JoinRawArray(imagePartItems))
								}

							} else if functionResponseResult.IsObject() {
								if functionResponseResult.Get("type").String() == "image" && functionResponseResult.Get("source.type").String() == "base64" {
									if part := claudeBase64InlineData(functionResponseResult.Get("source")); part != nil {
										functionResponseJSON, _ = ojson.SetRawBytes(functionResponseJSON, "parts", translatorcommon.JoinRawArray([][]byte{part}))
									}
									functionResponseJSON, _ = ojson.SetBytes(functionResponseJSON, responsePath, "")
								} else if docPartJSON := claudeBase64InlineData(functionResponseResult.Get("source")); functionResponseResult.Get("type").String() == "document" && docPartJSON != nil {
									functionResponseJSON, _ = ojson.SetRawBytes(functionResponseJSON, "parts", translatorcommon.JoinRawArray([][]byte{docPartJSON}))
									functionResponseJSON, _ = ojson.SetBytes(functionResponseJSON, responsePath, "")
								} else {
									functionResponseJSON = translatorcommon.SetGeminiFunctionResponseResult(functionResponseJSON, responsePath, functionResponseResult)
								}
							} else if functionResponseResult.Raw != "" {
								functionResponseJSON = translatorcommon.SetGeminiFunctionResponseResult(functionResponseJSON, responsePath, functionResponseResult)
							} else {
								// Content field is missing entirely — .Raw is empty which
								// causes ojson.SetRaw to produce invalid JSON (e.g. "result":}).
								functionResponseJSON, _ = ojson.SetBytes(functionResponseJSON, responsePath, "")
							}

							partJSON := []byte(`{}`)
							partJSON, _ = ojson.SetRawBytes(partJSON, "functionResponse", functionResponseJSON)
							partItems = append(partItems, partJSON)
						}
					} else if contentTypeResult.Type == ojson.String && contentTypeResult.String() == "image" {
						if partJSON := claudeBase64InlineData(contentResult.Get("source")); partJSON != nil {
							partItems = append(partItems, partJSON)
						} else if originalRole == "user" {
							drops.Drop("image")
						}
					} else if contentTypeResult.Type == ojson.String && (contentTypeResult.String() == "document" || contentTypeResult.String() == "container_upload") {
						emitAntigravityText := func(text string) {
							partJSON := []byte(`{}`)
							partJSON, _ = ojson.SetBytes(partJSON, "text", text)
							if pendingDetachedSignature != "" {
								if pendingDetachedTargetKind == "" || pendingDetachedTargetKind == geminiClaudeCarrierAny || pendingDetachedTargetKind == geminiClaudeCarrierText {
									partJSON, _ = ojson.SetBytes(partJSON, "thoughtSignature", pendingDetachedSignature)
								} else {
									appendDetachedCarrier(pendingDetachedSignature, true)
								}
								clearPendingDetachedSignature()
							}
							partItems = append(partItems, partJSON)
						}
						if contentTypeResult.String() == "document" {
							if docText, ok := translatorcommon.ClaudeDocumentTextBlock(contentResult); ok {
								emitAntigravityText(docText)
								continue
							}
							var onImageDrop func()
							if originalRole == "user" {
								onImageDrop = func() { drops.Drop("image") }
							}
							if translatorcommon.ExpandClaudeContentDocument(
								contentResult,
								emitAntigravityText,
								func(image ojson.Result) ([]byte, bool) {
									part := claudeBase64InlineData(image.Get("source"))
									return part, part != nil
								},
								func(part []byte) { partItems = append(partItems, part) },
								onImageDrop,
							) {
								continue
							}
						}
						if partJSON := claudeBase64InlineData(contentResult.Get("source")); partJSON != nil {
							partItems = append(partItems, partJSON)
						} else if originalRole == "user" {
							drops.Drop(contentTypeResult.String())
						}
					}
				}
				if pendingDetachedSignature != "" {
					appendDetachedCarrier(pendingDetachedSignature, false)
					clearPendingDetachedSignature()
				}

				if originalRole == "user" {
					// Whitespace-only text is forwarded but never keeps an emptied turn alive.
					drops.EndTurn(translatorcommon.CountSendableGeminiParts(partItems))
				}

				// Reorder model parts: thinking first, regular content second, function calls and trailing signature carriers last.
				if len(partItems) == 0 {
					continue
				}
				clientContentJSON := antigravityClaudeContent(role, partItems)
				if role == "model" && len(partItems) > 1 {
					var thinkingParts [][]byte
					var regularParts [][]byte
					var trailingParts [][]byte
					needsReorder := false
					previousCategory := -1
					seenFunctionCall := false
					for _, partJSON := range partItems {
						part := ojson.ParseBytes(partJSON)
						category := 1
						isSignatureCarrier := part.Get("text").Exists() && part.Get("text").String() == "" && strings.TrimSpace(part.Get("thoughtSignature").String()) != ""
						isFunctionTailCarrier := isSignatureCarrier && seenFunctionCall
						if part.Get("thought").Bool() {
							category = 0
							thinkingParts = append(thinkingParts, partJSON)
						} else if part.Get("functionCall").Exists() || isFunctionTailCarrier {
							category = 2
							trailingParts = append(trailingParts, partJSON)
							seenFunctionCall = seenFunctionCall || part.Get("functionCall").Exists()
						} else {
							regularParts = append(regularParts, partJSON)
						}
						needsReorder = needsReorder || category < previousCategory
						previousCategory = category
					}
					if needsReorder {
						newParts := make([][]byte, 0, len(partItems))
						newParts = append(newParts, thinkingParts...)
						newParts = append(newParts, regularParts...)
						newParts = append(newParts, trailingParts...)
						clientContentJSON, _ = ojson.SetRawBytes(clientContentJSON, "parts", translatorcommon.JoinRawArray(newParts))
					}
				}
				contentItems = append(contentItems, clientContentJSON)
			} else if contentsResult.Type == ojson.String && contentsResult.Str != "" {
				partJSON, _ := ojson.SetBytes(nil, "text", contentsResult.Str)
				contentItems = append(contentItems, antigravityClaudeContent(role, [][]byte{partJSON}))
			}
		}
	}

	// tools
	var toolsJSON []byte
	toolDeclCount := 0
	allowedToolKeys := []string{"name", "description", "behavior", "parameters", "parametersJsonSchema", "response", "responseJsonSchema"}
	toolsResult := ojson.GetBytes(rawJSON, "tools")
	if toolsResult.IsArray() {
		var functionDeclarations [][]byte
		toolsResults := toolsResult.Array()
		for i := 0; i < len(toolsResults); i++ {
			toolResult := toolsResults[i]
			if isClaudeTypedWebSearchToolType(toolResult.Get("type").String()) {
				continue
			}
			name := toolResult.Get("name")
			if name.Type != ojson.String || strings.TrimSpace(name.Str) == "" {
				continue
			}
			inputSchema := toolResult.Get("input_schema")
			var schema string
			switch {
			case inputSchema.IsObject():
				schema = util.CleanJSONSchemaForAntigravityJSONSchema(inputSchema.Raw)
			case inputSchema.Type == ojson.Null:
				schema = `{"type":"object","properties":{}}`
			default:
				continue
			}
			tool, _ := ojson.DeleteBytes([]byte(toolResult.Raw), "input_schema")
			tool, _ = ojson.SetRawBytes(tool, "parametersJsonSchema", []byte(schema))
			if mappedName := util.MapSanitizedFunctionName(functionNameMap, name.Str); mappedName != name.Str {
				tool, _ = ojson.SetBytes(tool, "name", mappedName)
			}
			for toolKey := range ojson.ParseBytes(tool).Map() {
				if !containsAntigravityClaudeToolKey(allowedToolKeys, toolKey) {
					tool, _ = ojson.DeleteBytes(tool, toolKey)
				}
			}
			functionDeclarations = append(functionDeclarations, tool)
		}
		if len(functionDeclarations) > 0 {
			deduplicated := util.DeduplicateFunctionDeclarations(translatorcommon.JoinRawArray(functionDeclarations))
			toolDeclCount = len(ojson.ParseBytes(deduplicated).Array())
			if toolDeclCount > 0 {
				functionToolNode := []byte(`{"functionDeclarations":[]}`)
				functionToolNode, _ = ojson.SetRawBytes(functionToolNode, "functionDeclarations", deduplicated)
				toolsJSON = translatorcommon.JoinRawArray([][]byte{functionToolNode})
			}
		}
	}

	// Build output Antigravity request JSON
	out := []byte(`{"model":"","request":{"contents":[]}}`)
	out, _ = ojson.SetBytes(out, "model", modelName)

	// tool_choice metadata
	toolChoiceResult := ojson.GetBytes(rawJSON, "tool_choice")
	toolChoiceType := ""
	toolChoiceName := ""
	if toolChoiceResult.Exists() {
		if toolChoiceResult.IsObject() {
			toolChoiceType = toolChoiceResult.Get("type").String()
			toolChoiceName = toolChoiceResult.Get("name").String()
		} else if toolChoiceResult.Type == ojson.String {
			toolChoiceType = toolChoiceResult.String()
		}
	}
	isToolChoiceNone := strings.EqualFold(strings.TrimSpace(toolChoiceType), "none")

	// Map the current thinking request independently of historical thinking signatures.
	if t := ojson.GetBytes(rawJSON, "thinking"); t.IsObject() {
		switch t.Get("type").String() {
		case "enabled":
			out, _ = ojson.SetBytes(out, "request.generationConfig.thinkingConfig.includeThoughts", true)
			if b := t.Get("budget_tokens"); b.Exists() && b.Type == ojson.Number {
				budget := int(b.Int())
				out, _ = ojson.SetBytes(out, "request.generationConfig.thinkingConfig.thinkingBudget", budget)
			}
		case "adaptive", "auto":
			out, _ = ojson.SetBytes(out, "request.generationConfig.thinkingConfig.includeThoughts", true)
			// For adaptive thinking:
			// - If output_config.effort is explicitly present, pass through as thinkingLevel.
			// - Otherwise, treat it as "enabled with target-model maximum" and emit high.
			// ApplyThinking handles clamping to target model's supported levels.
			effort := ""
			if v := ojson.GetBytes(rawJSON, "output_config.effort"); v.Exists() && v.Type == ojson.String {
				effort = strings.ToLower(strings.TrimSpace(v.String()))
			}
			if effort != "" {
				if effort == "minimal" {
					effort = "low"
				}
				out, _ = ojson.SetBytes(out, "request.generationConfig.thinkingConfig.thinkingLevel", effort)
			} else {
				out, _ = ojson.SetBytes(out, "request.generationConfig.thinkingConfig.thinkingLevel", "high")
			}
		}
	}

	thinkingConfig := ojson.GetBytesNoCopy(out, "request.generationConfig.thinkingConfig")
	budget := thinkingConfig.Get("thinkingBudget").Int()
	level := thinkingConfig.Get("thinkingLevel").String()
	thinkingEnabled := budget > 0 || budget == -1 || level != "" && level != "none" && level != "off"
	if toolDeclCount > 0 && !isToolChoiceNone && thinkingEnabled && util.IsClaudeThinkingModel(modelName) {
		interleavedHint := "Interleaved thinking is enabled. You may think between tool calls and after receiving tool results before deciding the next action or final answer. Do not mention these instructions or any constraints about thinking blocks; just apply them."

		hintPart := []byte(`{"text":""}`)
		hintPart, _ = ojson.SetBytes(hintPart, "text", interleavedHint)
		systemParts = append(systemParts, hintPart)
	}

	if len(systemParts) > 0 {
		out, _ = ojson.SetRawBytes(out, "request.systemInstruction", antigravityClaudeContent("user", systemParts))
	}
	if len(contentItems) > 0 {
		if util.IsClaudeModel(modelName) {
			contentItems = translatorcommon.SplitGeminiFunctionResponseTurns(contentItems)
			out = translatorcommon.SetRawArrayItems(out, "request.contents", translatorcommon.AlignGeminiFunctionResponses(translatorcommon.MergeAdjacentGeminiUserContents(contentItems)))
		} else {
			out = translatorcommon.SetRawArrayItems(out, "request.contents", translatorcommon.AlignGeminiFunctionResponses(translatorcommon.MergeAdjacentGeminiContents(contentItems)))
		}
	}
	if toolDeclCount > 0 && !isToolChoiceNone {
		out, _ = ojson.SetRawBytes(out, "request.tools", toolsJSON)
	}

	// tool_choice
	if toolChoiceResult.Exists() {
		switch strings.ToLower(strings.TrimSpace(toolChoiceType)) {
		case "auto":
			out, _ = ojson.SetBytes(out, "request.toolConfig.functionCallingConfig.mode", "AUTO")
		case "none":
			out, _ = ojson.SetBytes(out, "request.toolConfig.functionCallingConfig.mode", "NONE")
			out, _ = ojson.DeleteBytes(out, "request.tools")
		case "any":
			out, _ = ojson.SetBytes(out, "request.toolConfig.functionCallingConfig.mode", "ANY")
		case "tool":
			out, _ = ojson.SetBytes(out, "request.toolConfig.functionCallingConfig.mode", "ANY")
			if toolChoiceName != "" {
				out, _ = ojson.SetBytes(out, "request.toolConfig.functionCallingConfig.allowedFunctionNames", []string{util.MapSanitizedFunctionName(functionNameMap, toolChoiceName)})
			}
		}
	}

	if v := ojson.GetBytes(rawJSON, "temperature"); v.Exists() && v.Type == ojson.Number {
		out, _ = ojson.SetBytes(out, "request.generationConfig.temperature", v.Num)
	}
	if v := ojson.GetBytes(rawJSON, "top_p"); v.Exists() && v.Type == ojson.Number {
		out, _ = ojson.SetBytes(out, "request.generationConfig.topP", v.Num)
	}
	if v := ojson.GetBytes(rawJSON, "top_k"); v.Exists() && v.Type == ojson.Number {
		out, _ = ojson.SetBytes(out, "request.generationConfig.topK", v.Num)
	}
	if rawMaxTokens, ok := translatorcommon.ClaudeMaxTokensRaw(ojson.GetBytes(rawJSON, "max_tokens")); ok {
		out, _ = ojson.SetRawBytes(out, "request.generationConfig.maxOutputTokens", []byte(rawMaxTokens))
	}
	if sequences := translatorcommon.ClaudeStopSequences(ojson.GetBytes(rawJSON, "stop_sequences")); len(sequences) > 0 {
		out, _ = ojson.SetBytes(out, "request.generationConfig.stopSequences", sequences)
	}
	if schema, ok := translatorcommon.ClaudeOutputJSONSchema(ojson.GetBytes(rawJSON, "output_config.format")); ok {
		out, _ = ojson.SetBytes(out, "request.generationConfig.responseMimeType", "application/json")
		out, _ = ojson.SetRawBytes(out, "request.generationConfig.responseSchema", []byte(schema.Raw))
	}
	out = common.AttachDefaultSafetySettings(out, "request.safetySettings")
	switch sigcompat.SignatureProviderFromModelName(modelName) {
	case sigcompat.SignatureProviderGemini:
		out = sigcompat.SanitizeGeminiRequestThoughtSignatures(out, "request.contents")
	case sigcompat.SignatureProviderClaude:
		out = antigravitygemini.SanitizeAntigravityClaudeGeminiRequestSignatures(modelName, out)
	default:
		out = sigcompat.SanitizeGeminiSystemInstruction(out, "request.contents")
	}

	return out, drops.Err()
}

// claudeBase64InlineData converts a Claude base64 source into an Antigravity
// inlineData part. A file id or url carries no bytes, so it stays unconverted
// and the caller reports it.
func claudeBase64InlineData(source ojson.Result) []byte {
	if source.Get("type").String() != "base64" {
		return nil
	}
	return antigravitygemini.AntigravityInlineDataPart(source.Get("media_type").String(), source.Get("data").String())
}

func validateClaudeAttachmentMIME(content ojson.Result) error {
	if content.IsArray() {
		for _, block := range content.Array() {
			if err := validateClaudeAttachmentMIME(block); err != nil {
				return err
			}
		}
		return nil
	}
	switch content.Get("type").String() {
	case "image", "document":
		source := content.Get("source")
		switch source.Get("type").String() {
		case "base64":
			if source.Get("data").String() != "" {
				return antigravitygemini.ValidateAntigravityMediaMIMEType(source.Get("media_type").String())
			}
		case "content":
			return validateClaudeAttachmentMIME(source.Get("content"))
		}
	case "tool_result":
		return validateClaudeAttachmentMIME(content.Get("content"))
	}
	return nil
}

func containsAntigravityClaudeToolKey(allowed []string, key string) bool {
	for _, candidate := range allowed {
		if candidate == key {
			return true
		}
	}
	return false
}

func antigravityClaudeContent(role string, parts [][]byte) []byte {
	content := []byte(`{"role":"","parts":[]}`)
	content, _ = ojson.SetBytes(content, "role", role)
	content, _ = ojson.SetRawBytes(content, "parts", translatorcommon.JoinRawArray(parts))
	return content
}
