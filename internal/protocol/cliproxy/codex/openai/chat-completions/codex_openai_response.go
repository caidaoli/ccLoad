// Package openai provides response translation functionality for Codex to OpenAI API compatibility.
// This package handles the conversion of Codex API responses into OpenAI Chat Completions-compatible
// JSON format, transforming streaming events and non-streaming responses into the format
// expected by OpenAI API clients. It supports both streaming and non-streaming modes,
// handling text content, tool calls, reasoning content, and usage metadata appropriately.
package chat_completions

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"

	applypatch "ccLoad/internal/protocol/cliproxy/applypatch"
	translatorcommon "ccLoad/internal/protocol/cliproxy/common"
	"ccLoad/internal/protocol/cliproxy/util"
)

var (
	dataTag = []byte("data:")
)

const codexMessageSeparator = "\n\n"

type toolCallStreamState struct {
	Index            int
	ArgumentsEmitted bool
	Patch            bool
	Custom           bool
	InputStarted     bool
	InputClosed      bool
	Input            strings.Builder
	Done             bool
}

// codexChatToolMetadata carries request-derived tool facts shared by the
// streaming and non-streaming translators. It is resolved once, on first
// tool call, instead of re-scanning the original request per tool event;
// callers pass the same request bytes for a stream's lifetime.
type codexChatToolMetadata struct {
	resolved           bool
	reverseToolNames   map[string]string
	functionToolNames  map[string]struct{}
	customPatchWinners map[string]bool
	// chatCustomToolNames holds tools declared in OpenAI Chat's nested custom
	// form (ccLoad local), which expect native custom tool_calls.
	chatCustomToolNames map[string]struct{}
}

func (m *codexChatToolMetadata) resolve(original []byte) {
	if m.resolved {
		return
	}
	m.resolved = true
	m.reverseToolNames = buildReverseMapFromOriginalOpenAI(original)
	m.functionToolNames = map[string]struct{}{}
	for _, tool := range ojson.GetBytes(original, "tools").Array() {
		if tool.Get("type").String() == "function" {
			m.functionToolNames[tool.Get("function.name").String()] = struct{}{}
		}
	}
	m.customPatchWinners = map[string]bool{}
	for name, winner := range util.CollectResponsesToolWinners(ojson.ParseBytes(original)) {
		if applypatch.IsCustomTool(winner.Tool) {
			m.customPatchWinners[name] = true
		}
	}
	m.chatCustomToolNames = map[string]struct{}{}
	for _, tool := range ojson.GetBytes(original, "tools").Array() {
		if tool.Get("type").String() == "custom" && tool.Get("custom").IsObject() {
			m.chatCustomToolNames[tool.Get("custom.name").String()] = struct{}{}
		}
	}
}

// restoreToolName maps a shortened upstream tool name back to the
// client-declared original, matching buildReverseMapFromOriginalOpenAI.
func (m *codexChatToolMetadata) restoreToolName(original []byte, name string) string {
	m.resolve(original)
	if orig, ok := m.reverseToolNames[name]; ok {
		return orig
	}
	return name
}

// isCustomPatch never promotes an ordinary same-name function to custom:
// Chat Completions prefers ordinary functions for ambiguous names, regardless
// of order.
func (m *codexChatToolMetadata) isCustomPatch(original []byte, item ojson.Result) bool {
	if item.Get("type").String() != "custom_tool_call" {
		return false
	}
	m.resolve(original)
	name := util.QualifyResponsesNamespaceToolName(item.Get("namespace").String(), item.Get("name").String())
	if _, ok := m.functionToolNames[name]; ok {
		return false
	}
	return m.customPatchWinners[name]
}

// isChatCustomTool reports whether the client declared the called tool in
// OpenAI Chat's nested custom form, which expects native custom tool_calls.
// Chat Completions prefers ordinary functions for ambiguous names.
func (m *codexChatToolMetadata) isChatCustomTool(original []byte, item ojson.Result, name string) bool {
	if item.Get("type").String() != "custom_tool_call" {
		return false
	}
	m.resolve(original)
	if _, ok := m.functionToolNames[name]; ok {
		return false
	}
	_, ok := m.chatCustomToolNames[name]
	return ok
}

// ConvertCliToOpenAIParams holds parameters for response conversion.
type ConvertCliToOpenAIParams struct {
	translatorcommon.ApplyPatchErrorState
	PatchEnabled          bool
	Completed             bool
	ServiceTier           string
	toolMetadata          codexChatToolMetadata
	ResponseID            string
	CreatedAt             int64
	Model                 string
	FunctionCallIndex     int
	toolCallStates        map[string]*toolCallStreamState
	currentToolCall       *toolCallStreamState
	citationKeys          map[string]struct{}
	emittedTextRunes      int64
	messages              translatorcommon.ResponsesMessageStream
	chatMessages          chatMessageStream
	LastImageHashByItemID map[string][32]byte
}

// ConvertCodexResponseToOpenAI translates a single chunk of a streaming response from the
// Codex API format to the OpenAI Chat Completions streaming format.
// It processes various Codex event types and transforms them into OpenAI-compatible JSON responses.
// The function handles text content, tool calls, reasoning content, and usage metadata, outputting
// responses that match the OpenAI API format. It supports incremental updates for streaming responses.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response
//   - rawJSON: The raw JSON response from the Codex API
//   - param: A pointer to a parameter object for maintaining state between calls
//
// Returns:
//   - [][]byte: A slice of OpenAI-compatible JSON responses
func ConvertCodexResponseToOpenAI(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	if *param == nil {
		*param = &ConvertCliToOpenAIParams{
			Model:                 modelName,
			CreatedAt:             0,
			ResponseID:            "",
			FunctionCallIndex:     -1,
			toolCallStates:        make(map[string]*toolCallStreamState),
			citationKeys:          make(map[string]struct{}),
			LastImageHashByItemID: make(map[string][32]byte),
		}
	}

	if !bytes.HasPrefix(rawJSON, dataTag) {
		return [][]byte{}
	}
	rawJSON = bytes.TrimSpace(rawJSON[5:])

	// Initialize the OpenAI SSE template.
	template := []byte(`{"id":"","object":"chat.completion.chunk","created":12345,"model":"model","choices":[{"index":0,"delta":{},"finish_reason":null,"native_finish_reason":null}]}`)

	rootResult := ojson.ParseBytes(rawJSON)

	p := (*param).(*ConvertCliToOpenAIParams)
	if p.ToolInputError() != nil || p.Completed {
		return nil
	}
	var terminalChunks [][]byte
	if tier := codexResponseServiceTier(rootResult.Get("response")); tier != "" {
		p.ServiceTier = tier
	} else if tier := codexResponseServiceTier(rootResult); tier != "" {
		p.ServiceTier = tier
	}
	if p.ServiceTier != "" {
		template, _ = ojson.SetBytes(template, "service_tier", p.ServiceTier)
	}

	typeResult := rootResult.Get("type")
	dataType := typeResult.String()
	p.messages.ObserveEvent(dataType, rootResult)
	if dataType == "response.created" {
		p.messages = translatorcommon.ResponsesMessageStream{}
		p.chatMessages = chatMessageStream{}
		p.emittedTextRunes = 0
		(*param).(*ConvertCliToOpenAIParams).ResponseID = rootResult.Get("response.id").String()
		(*param).(*ConvertCliToOpenAIParams).CreatedAt = rootResult.Get("response.created_at").Int()
		(*param).(*ConvertCliToOpenAIParams).Model = rootResult.Get("response.model").String()
		if (*param).(*ConvertCliToOpenAIParams).LastImageHashByItemID == nil {
			(*param).(*ConvertCliToOpenAIParams).LastImageHashByItemID = make(map[string][32]byte)
		}
		return [][]byte{}
	}
	if p.ResponseID == "" {
		p.ResponseID = rootResult.Get("response.id").String()
	}

	// Extract and set the model version.
	cachedModel := (*param).(*ConvertCliToOpenAIParams).Model
	if modelResult := ojson.GetBytes(rawJSON, "model"); modelResult.Exists() {
		template, _ = ojson.SetBytes(template, "model", modelResult.String())
	} else if cachedModel != "" {
		template, _ = ojson.SetBytes(template, "model", cachedModel)
	} else if modelName != "" {
		template, _ = ojson.SetBytes(template, "model", modelName)
	}

	template, _ = ojson.SetBytes(template, "created", (*param).(*ConvertCliToOpenAIParams).CreatedAt)

	// Extract and set the response ID.
	template, _ = ojson.SetBytes(template, "id", (*param).(*ConvertCliToOpenAIParams).ResponseID)
	messageTemplate := template

	// Extract and set usage metadata (token counts).
	if usageResult := ojson.GetBytes(rawJSON, "response.usage"); usageResult.Exists() {
		template = setOpenAIUsage(template, usageResult)
		template = setCodexCacheWriteTokens(template, usageResult)
	}

	switch dataType {
	case "response.failed", "error":
		for _, event := range p.messages.MissingMessageDoneEvents(rootResult.Get("response.output"), p.chatMessages.needsDone) {
			terminalChunks = append(terminalChunks, ConvertCodexResponseToOpenAI(ctx, modelName, originalRequestRawJSON, requestRawJSON, event, param)...)
		}
		terminalChunks = append(terminalChunks, p.finishChatMessages(messageTemplate)...)
		return append(terminalChunks, buildCodexFailedOpenAIError(rootResult))
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if deltaResult := rootResult.Get("delta"); deltaResult.Exists() {
			template, _ = ojson.SetBytes(template, "choices.0.delta.role", "assistant")
			template, _ = ojson.SetBytes(template, "choices.0.delta.reasoning_content", p.chatMessages.reasoningDelta(nil, deltaResult.String()))
		}
	case "response.reasoning_summary_text.done", "response.reasoning_text.done":
		template, _ = ojson.SetBytes(template, "choices.0.delta.role", "assistant")
		template, _ = ojson.SetBytes(template, "choices.0.delta.reasoning_content", codexMessageSeparator)
		p.chatMessages.reasoningStarted = true
		p.chatMessages.reasoningOwner = nil
		p.chatMessages.reasoningTail = len(codexMessageSeparator)
	case "response.output_text.delta", "response.refusal.delta":
		if deltaResult := rootResult.Get("delta"); deltaResult.Exists() {
			delta := deltaResult.String()
			state := p.chatMessages.message(rootResult, ojson.Result{}, false)
			if state.id == "" && !state.indexed {
				state.phaseKnown = true
			}
			if !p.messages.ObserveDelta(rootResult, delta) {
				return nil
			}
			if delta != "" {
				state.pending = append(state.pending, translatorcommon.ResponsesFinishedPart{Text: delta})
			}
			return p.emitChatMessage(template, state)
		}
	case "response.output_text.annotation.added", "response.output_text.done", "response.content_part.done":
		annotations := codexAnnotationsFromEvent(rootResult)
		if len(annotations) == 0 {
			return nil
		}
		state := p.chatMessages.message(rootResult, ojson.Result{}, false)
		state.addAnnotations(annotations)
		return p.emitChatMessage(template, state)
	case "response.image_generation_call.partial_image":
		itemID := rootResult.Get("item_id").String()
		b64 := rootResult.Get("partial_image_b64").String()
		if b64 == "" {
			return [][]byte{}
		}
		if itemID != "" {
			p := (*param).(*ConvertCliToOpenAIParams)
			if p.LastImageHashByItemID == nil {
				p.LastImageHashByItemID = make(map[string][32]byte)
			}
			hash := sha256.Sum256([]byte(b64))
			if last, ok := p.LastImageHashByItemID[itemID]; ok && last == hash {
				return [][]byte{}
			}
			p.LastImageHashByItemID[itemID] = hash
		}

		outputFormat := rootResult.Get("output_format").String()
		mimeType := mimeTypeFromCodexOutputFormat(outputFormat)
		imageURL := "data:" + mimeType + ";base64," + b64

		imagesResult := ojson.GetBytes(template, "choices.0.delta.images")
		if !imagesResult.Exists() || !imagesResult.IsArray() {
			template, _ = ojson.SetRawBytes(template, "choices.0.delta.images", []byte(`[]`))
		}
		imageIndex := len(ojson.GetBytes(template, "choices.0.delta.images").Array())
		imagePayload := []byte(`{"type":"image_url","image_url":{"url":""}}`)
		imagePayload, _ = ojson.SetBytes(imagePayload, "index", imageIndex)
		imagePayload, _ = ojson.SetBytes(imagePayload, "image_url.url", imageURL)

		template, _ = ojson.SetBytes(template, "choices.0.delta.role", "assistant")
		template, _ = ojson.SetRawBytes(template, "choices.0.delta.images.-1", imagePayload)
	case "response.completed", "response.incomplete":
		for index, item := range rootResult.Get("response.output").Array() {
			state := p.toolCallStates["item:"+item.Get("id").String()]
			if state == nil {
				state = p.toolCallStates[fmt.Sprintf("output:%d", index)]
			}
			if state == nil || !state.Patch {
				continue
			}
			tail, errFinish := finishPatchChatArguments(state, item.Get("input").String())
			if errFinish != nil {
				p.SetToolInputError(errFinish)
				return nil
			}
			if tail != "" {
				call := []byte(`{"index":0,"function":{"arguments":""}}`)
				call, _ = ojson.SetBytes(call, "index", state.Index)
				call, _ = ojson.SetBytes(call, "function.arguments", tail)
				chunk, _ := ojson.SetRawBytes(template, "choices.0.delta.tool_calls", translatorcommon.JoinRawArray([][]byte{call}))
				terminalChunks = append(terminalChunks, chunk)
			}
		}
		for _, state := range p.toolCallStates {
			if state.Patch && !state.InputClosed {
				p.SetToolInputError(fmt.Errorf("incomplete apply_patch input at protocol completion"))
				return nil
			}
		}
		if state := p.currentToolCall; state != nil && state.Patch && !state.InputClosed {
			p.SetToolInputError(fmt.Errorf("incomplete apply_patch input at protocol completion"))
			return nil
		}
		for _, event := range p.messages.MissingMessageDoneEvents(rootResult.Get("response.output"), p.chatMessages.needsDone) {
			terminalChunks = append(terminalChunks, ConvertCodexResponseToOpenAI(ctx, modelName, originalRequestRawJSON, requestRawJSON, event, param)...)
		}
		terminalChunks = append(terminalChunks, p.finishChatMessages(messageTemplate)...)
		p.Completed = true
		finishReason := "stop"
		nativeFinishReason := finishReason
		if dataType == "response.incomplete" {
			nativeFinishReason = rootResult.Get("response.incomplete_details.reason").String()
			switch nativeFinishReason {
			case "max_tokens", "max_output_tokens":
				finishReason = "length"
			case "content_filter":
				finishReason = "content_filter"
			}
		} else if (*param).(*ConvertCliToOpenAIParams).FunctionCallIndex != -1 {
			finishReason = "tool_calls"
			nativeFinishReason = finishReason
		}
		template, _ = ojson.SetBytes(template, "choices.0.finish_reason", finishReason)
		template, _ = ojson.SetBytes(template, "choices.0.native_finish_reason", nativeFinishReason)
	case "response.output_item.added":
		itemResult := rootResult.Get("item")
		if itemResult.Get("type").String() == "message" {
			state := p.chatMessages.message(rootResult, itemResult, true)
			state.setPhase(itemResult.Get("phase").String())
			return p.emitChatMessage(template, state)
		}
		if !itemResult.Exists() || !isCodexToolCallType(itemResult.Get("type").String()) {
			return [][]byte{}
		}

		// Increment index for this new tool call item.
		p := (*param).(*ConvertCliToOpenAIParams)
		// Restore original tool name if it was shortened.
		name := p.toolMetadata.restoreToolName(originalRequestRawJSON, itemResult.Get("name").String())

		p.FunctionCallIndex++
		state := &toolCallStreamState{
			Index:  p.FunctionCallIndex,
			Patch:  p.toolMetadata.isCustomPatch(originalRequestRawJSON, itemResult),
			Custom: p.toolMetadata.isChatCustomTool(originalRequestRawJSON, itemResult, name),
		}
		p.PatchEnabled = p.PatchEnabled || state.Patch
		registerToolCallState(p, rootResult, itemResult, state)

		functionCallItemTemplate := newChatToolCall(state, itemResult.Get("call_id").String(), name, "")

		template, _ = ojson.SetBytes(template, "choices.0.delta.role", "assistant")
		template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls", []byte(`[]`))
		template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls.-1", functionCallItemTemplate)

	case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		p := (*param).(*ConvertCliToOpenAIParams)
		state := findToolCallState(p, rootResult, ojson.Result{})
		deltaValue := rootResult.Get("delta").String()
		if state == nil || state.Done || deltaValue == "" {
			return [][]byte{}
		}
		state.ArgumentsEmitted = true
		if state.Patch {
			if state.InputClosed {
				p.SetToolInputError(fmt.Errorf("apply_patch input delta after its completed snapshot"))
				return nil
			}
			state.Input.WriteString(deltaValue)
			deltaValue = applypatch.EscapeInputFragment(deltaValue)
			if !state.InputStarted {
				deltaValue = `{"input":"` + deltaValue
				state.InputStarted = true
			}
		}

		functionCallItemTemplate := chatToolCallArguments(state, deltaValue)

		template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls", []byte(`[]`))
		template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls.-1", functionCallItemTemplate)

	case "response.function_call_arguments.done", "response.custom_tool_call_input.done":
		p := (*param).(*ConvertCliToOpenAIParams)
		state := findToolCallState(p, rootResult, ojson.Result{})
		if state == nil || ((state.Done || state.ArgumentsEmitted) && !state.Patch) {
			return [][]byte{}
		}

		// Fallback: no delta events were received, emit the full arguments as a single chunk.
		fullArgsField := "arguments"
		if dataType == "response.custom_tool_call_input.done" {
			fullArgsField = "input"
		}
		state.ArgumentsEmitted = true
		fullArgs := rootResult.Get(fullArgsField).String()
		if state.Patch {
			var errFinish error
			fullArgs, errFinish = finishPatchChatArguments(state, fullArgs)
			if errFinish != nil {
				p.SetToolInputError(errFinish)
				return nil
			}
		}
		if fullArgs == "" {
			return [][]byte{}
		}
		functionCallItemTemplate := chatToolCallArguments(state, fullArgs)

		template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls", []byte(`[]`))
		template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls.-1", functionCallItemTemplate)

	case "response.output_item.done":
		itemResult := rootResult.Get("item")
		if !itemResult.Exists() {
			return [][]byte{}
		}
		if itemResult.Get("type").String() == "message" {
			state := p.chatMessages.message(rootResult, itemResult, false)
			state.setPhase(itemResult.Get("phase").String())
			state.pending = append(state.pending, p.messages.FinishMessage(rootResult)...)
			state.addAnnotations(codexAnnotationsFromEvent(rootResult))
			return p.finishChatMessage(template, state)
		}
		itemType := itemResult.Get("type").String()
		if itemType == "image_generation_call" {
			itemID := itemResult.Get("id").String()
			b64 := itemResult.Get("result").String()
			if b64 == "" {
				return [][]byte{}
			}
			if itemID != "" {
				p := (*param).(*ConvertCliToOpenAIParams)
				if p.LastImageHashByItemID == nil {
					p.LastImageHashByItemID = make(map[string][32]byte)
				}
				hash := sha256.Sum256([]byte(b64))
				if last, ok := p.LastImageHashByItemID[itemID]; ok && last == hash {
					return [][]byte{}
				}
				p.LastImageHashByItemID[itemID] = hash
			}

			outputFormat := itemResult.Get("output_format").String()
			mimeType := mimeTypeFromCodexOutputFormat(outputFormat)
			imageURL := "data:" + mimeType + ";base64," + b64

			imagesResult := ojson.GetBytes(template, "choices.0.delta.images")
			if !imagesResult.Exists() || !imagesResult.IsArray() {
				template, _ = ojson.SetRawBytes(template, "choices.0.delta.images", []byte(`[]`))
			}
			imageIndex := len(ojson.GetBytes(template, "choices.0.delta.images").Array())
			imagePayload := []byte(`{"type":"image_url","image_url":{"url":""}}`)
			imagePayload, _ = ojson.SetBytes(imagePayload, "index", imageIndex)
			imagePayload, _ = ojson.SetBytes(imagePayload, "image_url.url", imageURL)

			template, _ = ojson.SetBytes(template, "choices.0.delta.role", "assistant")
			template, _ = ojson.SetRawBytes(template, "choices.0.delta.images.-1", imagePayload)
			return [][]byte{template}
		}
		if !isCodexToolCallType(itemType) {
			return [][]byte{}
		}

		p := (*param).(*ConvertCliToOpenAIParams)
		// A done event with no item id or output index can only complete a
		// still-open announced call; once that call is done, each further bare
		// done event is an independent tool call, not a duplicate.
		var state *toolCallStreamState
		if hasToolCallIdentity(rootResult, itemResult) {
			state = findToolCallState(p, rootResult, itemResult)
		} else if p.currentToolCall != nil && !p.currentToolCall.Done {
			state = p.currentToolCall
		}
		if state != nil {
			if state.Done && !state.Patch {
				return [][]byte{}
			}
			state.Done = true
			if state.ArgumentsEmitted && !state.Patch {
				return [][]byte{}
			}

			// The tool was announced, but no argument event arrived. Emit only the
			// completed arguments so the id and name are not duplicated.
			state.ArgumentsEmitted = true
			fullArgs := codexToolCallArguments(itemResult)
			if state.Patch {
				var errFinish error
				fullArgs, errFinish = finishPatchChatArguments(state, fullArgs)
				if errFinish != nil {
					p.SetToolInputError(errFinish)
					return nil
				}
			}
			if fullArgs == "" {
				return [][]byte{}
			}
			functionCallItemTemplate := chatToolCallArguments(state, fullArgs)
			template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls", []byte(`[]`))
			template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls.-1", functionCallItemTemplate)
			return [][]byte{template}
		}

		// Fallback path: model skipped output_item.added, so emit the complete tool call now.
		// Restore original tool name if it was shortened.
		name := p.toolMetadata.restoreToolName(originalRequestRawJSON, itemResult.Get("name").String())

		p.FunctionCallIndex++
		state = &toolCallStreamState{
			Index:            p.FunctionCallIndex,
			ArgumentsEmitted: true,
			Done:             true,
			Patch:            p.toolMetadata.isCustomPatch(originalRequestRawJSON, itemResult),
			Custom:           p.toolMetadata.isChatCustomTool(originalRequestRawJSON, itemResult, name),
		}
		p.PatchEnabled = p.PatchEnabled || state.Patch
		registerToolCallState(p, rootResult, itemResult, state)

		template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls", []byte(`[]`))

		fullArgs := codexToolCallArguments(itemResult)
		if state.Patch {
			var errFinish error
			fullArgs, errFinish = finishPatchChatArguments(state, fullArgs)
			if errFinish != nil {
				p.SetToolInputError(errFinish)
				return nil
			}
		}
		functionCallItemTemplate := newChatToolCall(state, itemResult.Get("call_id").String(), name, fullArgs)
		template, _ = ojson.SetBytes(template, "choices.0.delta.role", "assistant")
		template, _ = ojson.SetRawBytes(template, "choices.0.delta.tool_calls.-1", functionCallItemTemplate)

	default:
		return [][]byte{}
	}

	if dataType == "response.completed" || dataType == "response.incomplete" {
		return append(terminalChunks, template, []byte("[DONE]"))
	}
	return [][]byte{template}
}

type chatMessage struct {
	id         string
	indexed    bool
	phaseKnown bool
	commentary bool
	started    bool
	done       bool
	queued     bool
	pending    []translatorcommon.ResponsesFinishedPart
}

// chatMessageStream projects Responses message boundaries and phases onto the single Chat delta.
type chatMessageStream struct {
	byID             map[string]*chatMessage
	byIndex          map[int64]*chatMessage
	states           []*chatMessage
	current          *chatMessage
	active           *chatMessage
	queue            []*chatMessage
	reasoningOwner   *chatMessage
	reasoningStarted bool
	reasoningTail    int
}

func (s *chatMessageStream) find(id string, index int64, indexed bool) *chatMessage {
	if state := s.byID[id]; state != nil {
		return state
	}
	if state := s.byIndex[index]; indexed && state != nil && (id == "" || state.id == "") {
		return state
	}
	return nil
}

func (s *chatMessageStream) needsDone(index int64, item ojson.Result) bool {
	state := s.find(item.Get("id").String(), index, true)
	return state != nil && !state.done && (state.started || len(state.pending) > 0)
}

func (s *chatMessageStream) message(event, item ojson.Result, added bool) *chatMessage {
	id := cmp.Or(item.Get("id").String(), event.Get("item_id").String())
	index := event.Get("output_index")
	indexed := index.Type == ojson.Number
	state := s.find(id, index.Int(), indexed)
	if state == nil && s.current != nil && !s.current.done {
		current := s.current
		if (!added && id == "" && !indexed) || (current.id == "" && !current.indexed && (!added || !current.phaseKnown)) {
			state = current
		}
	}
	if state == nil {
		state = &chatMessage{}
		s.states = append(s.states, state)
	}
	if id != "" && state.id == "" {
		if s.byID == nil {
			s.byID = make(map[string]*chatMessage)
		}
		state.id = strings.Clone(id)
		s.byID[state.id] = state
	}
	if indexed {
		if s.byIndex == nil {
			s.byIndex = make(map[int64]*chatMessage)
		}
		state.indexed = true
		s.byIndex[index.Int()] = state
	}
	s.current = state
	return state
}

func (m *chatMessage) setPhase(phase string) {
	if phase != "" || !m.phaseKnown {
		m.commentary = phase == "commentary"
	}
	m.phaseKnown = true
}

func (m *chatMessage) addAnnotations(annotations []ojson.Result) {
	for _, annotation := range annotations {
		m.pending = append(m.pending, translatorcommon.ResponsesFinishedPart{Annotations: ojson.Parse(strings.Clone(annotation.Raw))})
	}
}

func (s *chatMessageStream) reasoningDelta(owner *chatMessage, delta string) string {
	if delta == "" {
		return delta
	}
	if s.reasoningStarted && s.reasoningOwner != owner && s.reasoningTail < len(codexMessageSeparator) {
		delta = codexMessageSeparator + delta
	}
	s.reasoningStarted = true
	s.reasoningOwner = owner
	withoutNewlines := strings.TrimRight(delta, "\n")
	if withoutNewlines != "" {
		s.reasoningTail = 0
	}
	s.reasoningTail += len(delta) - len(withoutNewlines)
	return delta
}

func (p *ConvertCliToOpenAIParams) emitChatMessage(template []byte, state *chatMessage) [][]byte {
	if !state.phaseKnown || len(state.pending) == 0 {
		return nil
	}
	stream := &p.chatMessages
	if !state.commentary && stream.active != nil && stream.active != state {
		if !state.queued {
			state.queued = true
			stream.queue = append(stream.queue, state)
		}
		return nil
	}
	var text strings.Builder
	var citations [][]byte
	textPath := "choices.0.delta.content"
	if state.commentary {
		textPath = "choices.0.delta.reasoning_content"
		for _, part := range state.pending {
			text.WriteString(part.Text)
		}
	} else {
		if !state.started {
			for _, part := range state.pending {
				if part.Text == "" {
					continue
				}
				if p.emittedTextRunes > 0 {
					text.WriteString(codexMessageSeparator)
					p.emittedTextRunes += int64(len(codexMessageSeparator))
				}
				state.started = true
				stream.active = state
				break
			}
			if !state.started && !state.done {
				return nil
			}
		}
		for _, part := range state.pending {
			citations = append(citations, buildCodexURLCitations(codexAnnotationResults(part.Annotations), p.emittedTextRunes, p.citationKeys)...)
			text.WriteString(part.Text)
			p.emittedTextRunes += int64(utf8.RuneCountInString(part.Text))
		}
	}
	clear(state.pending)
	state.pending = state.pending[:0]
	if text.Len() == 0 && len(citations) == 0 {
		return nil
	}
	template, _ = ojson.SetBytes(template, "choices.0.delta.role", "assistant")
	if text.Len() > 0 {
		delta := text.String()
		if state.commentary {
			delta = stream.reasoningDelta(state, delta)
		}
		template, _ = ojson.SetBytes(template, textPath, delta)
	}
	if len(citations) > 0 {
		template, _ = ojson.SetRawBytes(template, "choices.0.delta.annotations", translatorcommon.JoinRawArray(citations))
	}
	return [][]byte{template}
}

func (p *ConvertCliToOpenAIParams) finishChatMessage(template []byte, state *chatMessage) [][]byte {
	state.done = true
	output := p.emitChatMessage(template, state)
	stream := &p.chatMessages
	for stream.active == nil || stream.active.done {
		stream.active = nil
		if len(stream.queue) == 0 {
			break
		}
		next := stream.queue[0]
		stream.queue = stream.queue[1:]
		next.queued = false
		output = append(output, p.emitChatMessage(template, next)...)
	}
	return output
}

func (p *ConvertCliToOpenAIParams) finishChatMessages(template []byte) [][]byte {
	var output [][]byte
	if active := p.chatMessages.active; active != nil {
		output = p.finishChatMessage(template, active)
	}
	for _, state := range p.chatMessages.states {
		state.phaseKnown = true
		output = append(output, p.finishChatMessage(template, state)...)
	}
	return output
}

func setOpenAIUsage(template []byte, usageResult ojson.Result) []byte {
	if !usageResult.Exists() {
		return template
	}
	if outputTokensResult := usageResult.Get("output_tokens"); outputTokensResult.Exists() {
		template, _ = ojson.SetBytes(template, "usage.completion_tokens", outputTokensResult.Int())
	}
	if totalTokensResult := usageResult.Get("total_tokens"); totalTokensResult.Exists() {
		template, _ = ojson.SetBytes(template, "usage.total_tokens", totalTokensResult.Int())
	}
	if inputTokensResult := usageResult.Get("input_tokens"); inputTokensResult.Exists() {
		template, _ = ojson.SetBytes(template, "usage.prompt_tokens", inputTokensResult.Int())
	}
	if cachedTokensResult := usageResult.Get("input_tokens_details.cached_tokens"); cachedTokensResult.Exists() {
		template, _ = ojson.SetBytes(template, "usage.prompt_tokens_details.cached_tokens", cachedTokensResult.Int())
	}
	if cacheWriteTokensResult := usageResult.Get("input_tokens_details.cache_write_tokens"); cacheWriteTokensResult.Exists() {
		template, _ = ojson.SetBytes(template, "usage.prompt_tokens_details.cached_creation_tokens", cacheWriteTokensResult.Int())
	}
	if cacheCreationTokensResult := usageResult.Get("cache_creation_input_tokens"); cacheCreationTokensResult.Exists() {
		template, _ = ojson.SetBytes(template, "usage.prompt_tokens_details.cached_creation_tokens", cacheCreationTokensResult.Int())
	}
	if reasoningTokensResult := usageResult.Get("output_tokens_details.reasoning_tokens"); reasoningTokensResult.Exists() {
		template, _ = ojson.SetBytes(template, "usage.completion_tokens_details.reasoning_tokens", reasoningTokensResult.Int())
	}
	return template
}

// ConvertCodexResponseToOpenAINonStream converts a non-streaming Codex response to a non-streaming OpenAI response.
// This function processes the complete Codex response and transforms it into a single OpenAI-compatible
// JSON response. It handles message content, tool calls, reasoning content, and usage metadata, combining all
// the information into a single response that matches the OpenAI API format.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response (unused in current implementation)
//   - rawJSON: The raw JSON response from the Codex API
//   - param: A pointer to a parameter object for the conversion (unused in current implementation)
//
// Returns:
//   - []byte: An OpenAI-compatible JSON response containing all message content and metadata
func ConvertCodexResponseToOpenAINonStream(_ context.Context, _ string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, _ *any) []byte {
	rootResult := ojson.ParseBytes(rawJSON)
	// Verify this is a terminal response event.
	responseType := rootResult.Get("type").String()
	if responseType == "response.failed" || responseType == "error" {
		return buildCodexFailedOpenAIError(rootResult)
	}
	if responseType != "response.completed" && responseType != "response.incomplete" {
		return []byte{}
	}

	unixTimestamp := time.Now().Unix()

	responseResult := rootResult.Get("response")

	template := []byte(`{"id":"","object":"chat.completion","created":123456,"model":"model","choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":null},"finish_reason":null,"native_finish_reason":null}]}`)

	if tier := codexResponseServiceTier(responseResult); tier != "" {
		template, _ = ojson.SetBytes(template, "service_tier", tier)
	} else if tier := codexResponseServiceTier(rootResult); tier != "" {
		template, _ = ojson.SetBytes(template, "service_tier", tier)
	}

	// Extract and set the model version.
	if modelResult := responseResult.Get("model"); modelResult.Exists() {
		template, _ = ojson.SetBytes(template, "model", modelResult.String())
	}

	// Extract and set the creation timestamp.
	if createdAtResult := responseResult.Get("created_at"); createdAtResult.Exists() {
		template, _ = ojson.SetBytes(template, "created", createdAtResult.Int())
	} else {
		template, _ = ojson.SetBytes(template, "created", unixTimestamp)
	}

	// Extract and set the response ID.
	if idResult := responseResult.Get("id"); idResult.Exists() {
		template, _ = ojson.SetBytes(template, "id", idResult.String())
	}

	// Extract and set usage metadata (token counts).
	if usageResult := responseResult.Get("usage"); usageResult.Exists() {
		template = setOpenAIUsage(template, usageResult)
		template = setCodexCacheWriteTokens(template, usageResult)
	}

	// Process the output array for content and function calls
	var toolMetadata codexChatToolMetadata
	var toolCalls [][]byte
	var images [][]byte
	outputResult := responseResult.Get("output")
	if outputResult.IsArray() {
		outputArray := outputResult.Array()
		var contentText, reasoningText strings.Builder
		var lastReasoningFromCommentary bool
		var messageAnnotations [][]byte
		annotationKeys := make(map[string]struct{})
		var contentRuneOffset int64

		for _, outputItem := range outputArray {
			outputType := outputItem.Get("type").String()

			switch outputType {
			case "reasoning":
				var itemText strings.Builder
				if contentResult := outputItem.Get("content"); contentResult.IsArray() {
					for _, contentItem := range contentResult.Array() {
						if contentItem.Get("type").String() == "reasoning_text" {
							itemText.WriteString(contentItem.Get("text").String())
						}
					}
				}
				if itemText.Len() == 0 {
					if summaryResult := outputItem.Get("summary"); summaryResult.IsArray() {
						for _, summaryItem := range summaryResult.Array() {
							if summaryItem.Get("type").String() == "summary_text" {
								itemText.WriteString(summaryItem.Get("text").String())
							}
						}
					}
				}
				if itemText.Len() > 0 {
					if lastReasoningFromCommentary && !strings.HasSuffix(reasoningText.String(), codexMessageSeparator) {
						reasoningText.WriteString(codexMessageSeparator)
					}
					reasoningText.WriteString(itemText.String())
					lastReasoningFromCommentary = false
				}
			case "message":
				if outputItem.Get("phase").String() == "commentary" {
					var commentary strings.Builder
					for _, part := range outputItem.Get("content").Array() {
						commentary.WriteString(translatorcommon.ResponsesMessagePartText(part).String())
					}
					if commentary.Len() > 0 {
						if reasoningText.Len() > 0 && !strings.HasSuffix(reasoningText.String(), codexMessageSeparator) {
							reasoningText.WriteString(codexMessageSeparator)
						}
						reasoningText.WriteString(commentary.String())
						lastReasoningFromCommentary = true
					}
					continue
				}
				// Extract message content and URL citations.
				if contentResult := outputItem.Get("content"); contentResult.IsArray() {
					messageStarted := false
					for _, contentItem := range contentResult.Array() {
						partType := contentItem.Get("type").String()
						if partType != "output_text" && partType != "refusal" {
							continue
						}
						text := translatorcommon.ResponsesMessagePartText(contentItem).String()
						if text != "" && !messageStarted {
							if contentText.Len() > 0 {
								contentText.WriteString(codexMessageSeparator)
								contentRuneOffset += int64(len(codexMessageSeparator))
							}
							messageStarted = true
						}
						contentText.WriteString(text)
						messageAnnotations = append(messageAnnotations, buildCodexURLCitations(
							codexAnnotationResults(contentItem.Get("annotations")),
							contentRuneOffset,
							annotationKeys,
						)...)
						contentRuneOffset += int64(utf8.RuneCountInString(text))
					}
				}
			case "function_call", "custom_tool_call":
				// Handle function and custom tool call content.
				n := toolMetadata.restoreToolName(originalRequestRawJSON, outputItem.Get("name").String())
				state := &toolCallStreamState{Index: -1, Custom: toolMetadata.isChatCustomTool(originalRequestRawJSON, outputItem, n)}

				fullArgs := codexToolCallArguments(outputItem)
				if toolMetadata.isCustomPatch(originalRequestRawJSON, outputItem) {
					fullArgs = applypatch.WrapInput(fullArgs)
				}
				functionCallTemplate := newChatToolCall(state, outputItem.Get("call_id").String(), n, fullArgs)

				toolCalls = append(toolCalls, functionCallTemplate)
			case "image_generation_call":
				b64 := outputItem.Get("result").String()
				if b64 == "" {
					break
				}
				outputFormat := outputItem.Get("output_format").String()
				mimeType := mimeTypeFromCodexOutputFormat(outputFormat)
				imageURL := "data:" + mimeType + ";base64," + b64

				imagePayload := []byte(`{"type":"image_url","image_url":{"url":""}}`)
				imagePayload, _ = ojson.SetBytes(imagePayload, "index", len(images))
				imagePayload, _ = ojson.SetBytes(imagePayload, "image_url.url", imageURL)
				images = append(images, imagePayload)
			}
		}

		// Set content and reasoning content if found
		if contentText.Len() > 0 {
			template, _ = ojson.SetBytes(template, "choices.0.message.content", contentText.String())
		}

		if reasoningText.Len() > 0 {
			template, _ = ojson.SetBytes(template, "choices.0.message.reasoning_content", reasoningText.String())
		}

		if len(messageAnnotations) > 0 {
			template, _ = ojson.SetRawBytes(template, "choices.0.message.annotations", translatorcommon.JoinRawArray(messageAnnotations))
		}

		// Add tool calls if any
		if len(toolCalls) > 0 {
			template, _ = ojson.SetRawBytes(template, "choices.0.message.tool_calls", translatorcommon.JoinRawArray(toolCalls))
		}

		// Add images if any
		if len(images) > 0 {
			template, _ = ojson.SetRawBytes(template, "choices.0.message.images", translatorcommon.JoinRawArray(images))
		}
	}

	// Extract and set the finish reason based on status.
	if statusResult := responseResult.Get("status"); statusResult.Exists() {
		status := statusResult.String()
		finishReason := ""
		nativeFinishReason := ""
		switch status {
		case "completed":
			finishReason = "stop"
			nativeFinishReason = finishReason
			if len(toolCalls) > 0 {
				finishReason = "tool_calls"
				nativeFinishReason = finishReason
			}
		case "incomplete":
			nativeFinishReason = responseResult.Get("incomplete_details.reason").String()
			switch nativeFinishReason {
			case "max_tokens", "max_output_tokens":
				finishReason = "length"
			case "content_filter":
				finishReason = "content_filter"
			default:
				finishReason = "stop"
			}
		}
		if finishReason != "" {
			template, _ = ojson.SetBytes(template, "choices.0.finish_reason", finishReason)
			template, _ = ojson.SetBytes(template, "choices.0.native_finish_reason", nativeFinishReason)
		}
	}

	return template
}

func buildCodexFailedOpenAIError(rootResult ojson.Result) []byte {
	errNode := rootResult.Get("response.error")
	if !errNode.Exists() || errNode.Type == ojson.Null {
		errNode = rootResult.Get("error")
	}
	var msg string
	if errNode.Type == ojson.String {
		msg = strings.TrimSpace(errNode.String())
	} else {
		msg = strings.TrimSpace(errNode.Get("message").String())
	}
	if msg == "" {
		msg = strings.TrimSpace(rootResult.Get("message").String())
	}
	if msg == "" {
		msg = "upstream response failed"
	}
	errType := strings.TrimSpace(errNode.Get("type").String())
	if errType == "" {
		errType = "server_error"
	}
	out := []byte(`{"error":{"message":"","type":""}}`)
	out, _ = ojson.SetBytes(out, "error.message", msg)
	out, _ = ojson.SetBytes(out, "error.type", errType)
	code := errNode.Get("code")
	if !code.Exists() || code.Type == ojson.Null {
		code = rootResult.Get("code")
	}
	if code.Exists() && code.Type != ojson.Null && strings.TrimSpace(code.String()) != "" {
		out, _ = ojson.SetBytes(out, "error.code", strings.TrimSpace(code.String()))
	}
	return out
}

func codexAnnotationResults(value ojson.Result) []ojson.Result {
	if !value.Exists() {
		return nil
	}
	if value.IsArray() {
		results := make([]ojson.Result, 0, len(value.Array()))
		value.ForEach(func(_, item ojson.Result) bool {
			results = append(results, item)
			return true
		})
		return results
	}
	return []ojson.Result{value}
}

func codexAnnotationsFromEvent(event ojson.Result) []ojson.Result {
	annotations := make([]ojson.Result, 0)
	for _, path := range []string{"annotation", "annotations", "part.annotations"} {
		annotations = append(annotations, codexAnnotationResults(event.Get(path))...)
	}
	item := event.Get("item")
	if item.Exists() {
		annotations = append(annotations, codexAnnotationResults(item.Get("annotations"))...)
		if content := item.Get("content"); content.IsArray() {
			for _, contentItem := range content.Array() {
				annotations = append(annotations, codexAnnotationResults(contentItem.Get("annotations"))...)
			}
		}
	}
	return annotations
}

func buildCodexURLCitations(annotations []ojson.Result, runeOffset int64, seen map[string]struct{}) [][]byte {
	citations := make([][]byte, 0, len(annotations))
	for _, annotation := range annotations {
		if annotation.Get("type").String() != "url_citation" {
			continue
		}

		rawStartIndex := annotation.Get("start_index").Int()
		rawEndIndex := annotation.Get("end_index").Int()
		startIndex := rawStartIndex + runeOffset
		endIndex := rawEndIndex + runeOffset
		if startIndex < 0 || endIndex < startIndex {
			continue
		}

		url := annotation.Get("url").String()
		key := url + "\x00" + strconv.FormatInt(rawStartIndex, 10)
		if url == "" {
			key = annotation.Get("id").String() + "\x00" + strconv.FormatInt(rawStartIndex, 10)
		}
		keys := []string{key}
		if id := annotation.Get("id").String(); id != "" {
			keys = append(keys, "id\x00"+id)
		}
		if seen != nil {
			duplicate := false
			for _, key := range keys {
				if _, exists := seen[key]; exists {
					duplicate = true
					break
				}
			}
			if duplicate {
				continue
			}
			for _, key := range keys {
				seen[key] = struct{}{}
			}
		}

		citation := []byte(`{"type":"url_citation","url":"","title":"","start_index":0,"end_index":0}`)
		citation, _ = ojson.SetBytes(citation, "url", url)
		citation, _ = ojson.SetBytes(citation, "title", annotation.Get("title").String())
		citation, _ = ojson.SetBytes(citation, "start_index", startIndex)
		citation, _ = ojson.SetBytes(citation, "end_index", endIndex)
		citations = append(citations, citation)
	}
	return citations
}

func registerToolCallState(p *ConvertCliToOpenAIParams, eventResult, itemResult ojson.Result, state *toolCallStreamState) {
	if p.toolCallStates == nil {
		p.toolCallStates = make(map[string]*toolCallStreamState)
	}
	if itemID := eventResult.Get("item_id").String(); itemID != "" {
		p.toolCallStates["item:"+itemID] = state
	}
	if itemID := itemResult.Get("id").String(); itemID != "" {
		p.toolCallStates["item:"+itemID] = state
	}
	if outputIndex := eventResult.Get("output_index"); outputIndex.Exists() {
		p.toolCallStates["output:"+outputIndex.Raw] = state
	}
	p.currentToolCall = state
}

func hasToolCallIdentity(eventResult, itemResult ojson.Result) bool {
	return eventResult.Get("item_id").String() != "" ||
		itemResult.Get("id").String() != "" ||
		eventResult.Get("output_index").Exists()
}

func findToolCallState(p *ConvertCliToOpenAIParams, eventResult, itemResult ojson.Result) *toolCallStreamState {
	if itemID := eventResult.Get("item_id").String(); itemID != "" {
		if state := p.toolCallStates["item:"+itemID]; state != nil {
			return state
		}
	}
	if itemID := itemResult.Get("id").String(); itemID != "" {
		if state := p.toolCallStates["item:"+itemID]; state != nil {
			return state
		}
	}
	if outputIndex := eventResult.Get("output_index"); outputIndex.Exists() {
		if state := p.toolCallStates["output:"+outputIndex.Raw]; state != nil {
			return state
		}
	}
	return p.currentToolCall
}

func isCodexToolCallType(itemType string) bool {
	return itemType == "function_call" || itemType == "custom_tool_call"
}

func codexToolCallArguments(itemResult ojson.Result) string {
	if itemResult.Get("type").String() == "custom_tool_call" {
		return itemResult.Get("input").String()
	}
	return itemResult.Get("arguments").String()
}

// buildReverseMapFromOriginalOpenAI builds a map of shortened tool name -> original tool name
// from the original OpenAI-style request JSON using the same shortening logic.
func buildReverseMapFromOriginalOpenAI(original []byte) map[string]string {
	rev := map[string]string{}
	names := collectRequestToolNames(original)
	if len(names) > 0 {
		m := buildShortNameMap(names)
		for orig, short := range m {
			rev[short] = orig
		}
	}
	return rev
}

func mimeTypeFromCodexOutputFormat(outputFormat string) string {
	if outputFormat == "" {
		return "image/png"
	}
	if strings.Contains(outputFormat, "/") {
		return outputFormat
	}
	switch strings.ToLower(outputFormat) {
	case "png":
		return "image/png"
	case "jpg", "jpeg":
		return "image/jpeg"
	case "webp":
		return "image/webp"
	case "gif":
		return "image/gif"
	default:
		return "image/png"
	}
}

// codexResponseServiceTier returns only an actual nonempty upstream tier.
func codexResponseServiceTier(response ojson.Result) string {
	tier := response.Get("service_tier")
	if tier.Type != ojson.String || strings.TrimSpace(tier.Str) == "" {
		return ""
	}
	return strings.TrimSpace(tier.Str)
}

// setCodexCacheWriteTokens preserves the upstream integer without float conversion.
func setCodexCacheWriteTokens(template []byte, usage ojson.Result) []byte {
	value := usage.Get("input_tokens_details.cache_write_tokens")
	if !value.Exists() || value.Type == ojson.Null {
		return template
	}
	valid := value.Type == ojson.Number && value.Raw != ""
	for _, digit := range value.Raw {
		if digit < '0' || digit > '9' {
			valid = false
			break
		}
	}
	if !valid {
		return template
	}
	template, _ = ojson.SetRawBytes(template, "usage.prompt_tokens_details.cache_write_tokens", []byte(value.Raw))
	template, _ = ojson.SetRawBytes(template, "usage.prompt_tokens_details.cached_creation_tokens", []byte(value.Raw))
	return template
}

// newChatToolCall builds the first tool_calls entry; a negative index omits it (non-stream).
func newChatToolCall(state *toolCallStreamState, id, name, args string) []byte {
	call := []byte(`{"id":"","type":"function","function":{"name":"","arguments":""}}`)
	if state.Custom {
		call = []byte(`{"id":"","type":"custom","custom":{"name":"","input":""}}`)
	}
	if state.Index >= 0 {
		call, _ = ojson.SetBytes(call, "index", state.Index)
	}
	call, _ = ojson.SetBytes(call, "id", id)
	if state.Custom {
		call, _ = ojson.SetBytes(call, "custom.name", name)
		call, _ = ojson.SetBytes(call, "custom.input", args)
		return call
	}
	call, _ = ojson.SetBytes(call, "function.name", name)
	call, _ = ojson.SetBytes(call, "function.arguments", args)
	return call
}

// chatToolCallArguments builds a streamed argument (or custom input) fragment.
func chatToolCallArguments(state *toolCallStreamState, args string) []byte {
	if state.Custom {
		fragment := []byte(`{"index":0,"custom":{"input":""}}`)
		fragment, _ = ojson.SetBytes(fragment, "index", state.Index)
		fragment, _ = ojson.SetBytes(fragment, "custom.input", args)
		return fragment
	}
	fragment := []byte(`{"index":0,"function":{"arguments":""}}`)
	fragment, _ = ojson.SetBytes(fragment, "index", state.Index)
	fragment, _ = ojson.SetBytes(fragment, "function.arguments", args)
	return fragment
}

func finishPatchChatArguments(state *toolCallStreamState, input string) (string, error) {
	previous := state.Input.String()
	if state.InputClosed {
		if input != previous {
			return "", fmt.Errorf("conflicting apply_patch input snapshots")
		}
		return "", nil
	}
	if !strings.HasPrefix(input, previous) {
		return "", fmt.Errorf("apply_patch input snapshot conflicts with streamed prefix")
	}
	tail := input[len(previous):]
	state.Input.WriteString(tail)
	state.InputClosed = true
	if state.InputStarted {
		return applypatch.EscapeInputFragment(tail) + `"}`, nil
	}
	return applypatch.WrapInput(input), nil
}

// FinalizeToolInput rejects an observed patch call without protocol completion.
func (p *ConvertCliToOpenAIParams) FinalizeToolInput() [][]byte {
	if p.ToolInputError() == nil && p.PatchEnabled && !p.Completed {
		p.SetToolInputError(fmt.Errorf("upstream apply_patch stream ended before protocol completion"))
	}
	return nil
}
