package responses

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	translatorcommon "ccLoad/internal/protocol/cliproxy/common"

	"github.com/MoeForge/moego/ojson"
)

type oaiToResponsesStateReasoning struct {
	ReasoningID   string
	ReasoningData string
	OutputIndex   int
}
type oaiToResponsesStateMessage struct {
	MessageID   string
	Status      string
	Text        string
	OutputIndex int
}
type oaiToResponsesState struct {
	translatorcommon.ApplyPatchErrorState
	ApplyPatchCalls map[string]*translatorcommon.ApplyPatchCallState
	patchHandler    translatorcommon.ChatApplyPatchHandler
	// RequestEcho holds the request fields echoed into the completed
	// response, extracted once at stream init so the request body itself
	// is neither retained nor re-scanned at stream end.
	RequestEcho        responsesRequestEcho
	ToolIndex          *responsesToolIndex
	RequestInitialized bool
	Seq                int
	ResponseID         string
	Created            int64
	Started            bool
	CompletedEmitted   bool
	CompletionPending  bool
	ReasoningID        string
	ReasoningIndex     int
	// aggregation buffers for response.output
	// Per-output message text buffers by index
	MsgTextBuf            map[int]*strings.Builder
	MsgCurrentID          map[int]string
	MsgSegCount           map[int]int
	Messages              []oaiToResponsesStateMessage
	ReasoningBuf          strings.Builder
	Reasonings            []oaiToResponsesStateReasoning
	FuncArgsBuf           map[string]*strings.Builder
	FuncNames             map[string]string
	FuncCallIDs           map[string]string
	FuncIdentityConflicts map[string]bool
	FuncOutputIx          map[string]int
	FuncChoiceIx          map[string]int
	FuncArgsSent          map[string]int
	FuncFinalArgs         map[string]string
	FuncItemStatus        map[string]string
	MsgOutputIx           map[int]int
	NextOutputIx          int
	// message item state per output index
	MsgItemAdded    map[int]bool // whether response.output_item.added emitted for message
	MsgContentAdded map[int]bool // whether response.content_part.added emitted for message
	// function item state
	FuncItemAdded  map[string]bool
	FuncItemCustom map[string]bool
	FuncItemSearch map[string]bool
	FuncArgsDone   map[string]bool
	FuncItemDone   map[string]bool
	// names of freeform ("custom") tools from the original request; calls to
	// these are emitted as custom_tool_call items instead of function_call
	CustomToolNames        map[string]struct{}
	ToolSearchNames        map[string]struct{}
	FinishReason           string
	IncompleteFinishReason string
	ChoiceFinishReason     map[int]string
	TranslationErr         error
	// usage aggregation
	PromptTokens     int64
	CachedTokens     int64
	CompletionTokens int64
	TotalTokens      int64
	ReasoningTokens  int64
	UsageSeen        bool
}

// responseIDCounter provides a process-wide unique counter for synthesized response identifiers.
var responseIDCounter uint64

func emitRespEvent(event string, payload []byte) []byte {
	return translatorcommon.SSEEventData(event, payload)
}

func incompleteByFinishReason(reason string) ([]byte, bool) {
	switch reason {
	case "length", "max_tokens":
		return []byte(`{"reason":"max_output_tokens"}`), true
	case "content_filter":
		return []byte(`{"reason":"content_filter"}`), true
	default:
		return nil, false
	}
}

// responsesRequestEcho carries the typed values of the Responses request
// fields echoed into response objects. Extraction walks the top level of
// the request once; apply writes the fields in the same fixed order and
// with the same typed conversions as the previous per-field lookups, so
// the emitted JSON is unchanged.
type responsesRequestEcho struct {
	instructions          string
	hasInstructions       bool
	maxOutputTokens       int64
	hasMaxOutputTokens    bool
	maxTokens             int64
	hasMaxTokens          bool
	maxToolCalls          int64
	hasMaxToolCalls       bool
	model                 string
	hasModel              bool
	parallelToolCalls     bool
	hasParallelToolCalls  bool
	previousResponseID    string
	hasPreviousResponseID bool
	promptCacheKey        string
	hasPromptCacheKey     bool
	reasoning             any
	hasReasoning          bool
	safetyIdentifier      string
	hasSafetyIdentifier   bool
	serviceTier           string
	hasServiceTier        bool
	store                 bool
	hasStore              bool
	temperature           float64
	hasTemperature        bool
	text                  any
	hasText               bool
	toolChoice            any
	hasToolChoice         bool
	tools                 any
	hasTools              bool
	topLogprobs           int64
	hasTopLogprobs        bool
	topP                  float64
	hasTopP               bool
	truncation            string
	hasTruncation         bool
	user                  any
	hasUser               bool
	metadata              any
	hasMetadata           bool
}

func extractResponsesRequestEcho(root ojson.Result) responsesRequestEcho {
	var e responsesRequestEcho
	root.ForEach(func(key, value ojson.Result) bool {
		switch key.String() {
		case "instructions":
			if !e.hasInstructions {
				e.instructions, e.hasInstructions = value.String(), true
			}
		case "max_output_tokens":
			if !e.hasMaxOutputTokens {
				e.maxOutputTokens, e.hasMaxOutputTokens = value.Int(), true
			}
		case "max_tokens":
			if !e.hasMaxTokens {
				e.maxTokens, e.hasMaxTokens = value.Int(), true
			}
		case "max_tool_calls":
			if !e.hasMaxToolCalls {
				e.maxToolCalls, e.hasMaxToolCalls = value.Int(), true
			}
		case "model":
			if !e.hasModel {
				e.model, e.hasModel = value.String(), true
			}
		case "parallel_tool_calls":
			if !e.hasParallelToolCalls {
				e.parallelToolCalls, e.hasParallelToolCalls = value.Bool(), true
			}
		case "previous_response_id":
			if !e.hasPreviousResponseID {
				e.previousResponseID, e.hasPreviousResponseID = value.String(), true
			}
		case "prompt_cache_key":
			if !e.hasPromptCacheKey {
				e.promptCacheKey, e.hasPromptCacheKey = value.String(), true
			}
		case "reasoning":
			if !e.hasReasoning {
				e.reasoning, e.hasReasoning = value.Value(), true
			}
		case "safety_identifier":
			if !e.hasSafetyIdentifier {
				e.safetyIdentifier, e.hasSafetyIdentifier = value.String(), true
			}
		case "service_tier":
			if !e.hasServiceTier {
				e.serviceTier, e.hasServiceTier = value.String(), true
			}
		case "store":
			if !e.hasStore {
				e.store, e.hasStore = value.Bool(), true
			}
		case "temperature":
			if !e.hasTemperature {
				e.temperature, e.hasTemperature = value.Float(), true
			}
		case "text":
			if !e.hasText {
				e.text, e.hasText = value.Value(), true
			}
		case "tool_choice":
			if !e.hasToolChoice {
				e.toolChoice, e.hasToolChoice = value.Value(), true
			}
		case "tools":
			if !e.hasTools {
				e.tools, e.hasTools = value.Value(), true
			}
		case "top_logprobs":
			if !e.hasTopLogprobs {
				e.topLogprobs, e.hasTopLogprobs = value.Int(), true
			}
		case "top_p":
			if !e.hasTopP {
				e.topP, e.hasTopP = value.Float(), true
			}
		case "truncation":
			if !e.hasTruncation {
				e.truncation, e.hasTruncation = value.String(), true
			}
		case "user":
			if !e.hasUser {
				e.user, e.hasUser = value.Value(), true
			}
		case "metadata":
			if !e.hasMetadata {
				e.metadata, e.hasMetadata = value.Value(), true
			}
		}
		return true
	})
	return e
}

func (e responsesRequestEcho) apply(dst []byte, prefix string) []byte {
	if e.hasInstructions {
		dst, _ = ojson.SetBytes(dst, prefix+"instructions", e.instructions)
	}
	if e.hasMaxOutputTokens {
		dst, _ = ojson.SetBytes(dst, prefix+"max_output_tokens", e.maxOutputTokens)
	}
	if e.hasMaxToolCalls {
		dst, _ = ojson.SetBytes(dst, prefix+"max_tool_calls", e.maxToolCalls)
	}
	if e.hasModel {
		dst, _ = ojson.SetBytes(dst, prefix+"model", e.model)
	}
	if e.hasParallelToolCalls {
		dst, _ = ojson.SetBytes(dst, prefix+"parallel_tool_calls", e.parallelToolCalls)
	}
	if e.hasPreviousResponseID {
		dst, _ = ojson.SetBytes(dst, prefix+"previous_response_id", e.previousResponseID)
	}
	if e.hasPromptCacheKey {
		dst, _ = ojson.SetBytes(dst, prefix+"prompt_cache_key", e.promptCacheKey)
	}
	if e.hasReasoning {
		dst, _ = ojson.SetBytes(dst, prefix+"reasoning", e.reasoning)
	}
	if e.hasSafetyIdentifier {
		dst, _ = ojson.SetBytes(dst, prefix+"safety_identifier", e.safetyIdentifier)
	}
	if e.hasServiceTier {
		dst, _ = ojson.SetBytes(dst, prefix+"service_tier", e.serviceTier)
	}
	if e.hasStore {
		dst, _ = ojson.SetBytes(dst, prefix+"store", e.store)
	}
	if e.hasTemperature {
		dst, _ = ojson.SetBytes(dst, prefix+"temperature", e.temperature)
	}
	if e.hasText {
		dst, _ = ojson.SetBytes(dst, prefix+"text", e.text)
	}
	if e.hasToolChoice {
		dst, _ = ojson.SetBytes(dst, prefix+"tool_choice", e.toolChoice)
	}
	if e.hasTools {
		dst, _ = ojson.SetBytes(dst, prefix+"tools", e.tools)
	}
	if e.hasTopLogprobs {
		dst, _ = ojson.SetBytes(dst, prefix+"top_logprobs", e.topLogprobs)
	}
	if e.hasTopP {
		dst, _ = ojson.SetBytes(dst, prefix+"top_p", e.topP)
	}
	if e.hasTruncation {
		dst, _ = ojson.SetBytes(dst, prefix+"truncation", e.truncation)
	}
	if e.hasUser {
		dst, _ = ojson.SetBytes(dst, prefix+"user", e.user)
	}
	if e.hasMetadata {
		dst, _ = ojson.SetBytes(dst, prefix+"metadata", e.metadata)
	}
	return dst
}

func buildResponsesCompletedEvent(st *oaiToResponsesState, nextSeq func() int) []byte {
	eventType := "response.completed"
	status := "completed"
	incompleteDetails, isIncomplete := incompleteByFinishReason(st.FinishReason)
	if isIncomplete {
		eventType = "response.incomplete"
		status = "incomplete"
	}

	completed := []byte(`{"type":"","sequence_number":0,"response":{"id":"","object":"response","created_at":0,"status":"","background":false,"error":null}}`)
	completed, _ = ojson.SetBytes(completed, "type", eventType)
	completed, _ = ojson.SetBytes(completed, "sequence_number", nextSeq())
	completed, _ = ojson.SetBytes(completed, "response.id", st.ResponseID)
	completed, _ = ojson.SetBytes(completed, "response.created_at", st.Created)
	completed, _ = ojson.SetBytes(completed, "response.status", status)
	if len(incompleteDetails) > 0 {
		completed, _ = ojson.SetRawBytes(completed, "response.incomplete_details", incompleteDetails)
	}
	// Inject original request fields into response as per docs/response.completed.json
	completed = st.RequestEcho.apply(completed, "response.")

	type completedOutputItem struct {
		index int
		raw   []byte
	}
	outputItems := make([]completedOutputItem, 0, len(st.Reasonings)+len(st.Messages)+len(st.FuncArgsBuf))
	if len(st.Reasonings) > 0 {
		for _, r := range st.Reasonings {
			item := []byte(`{"id":"","type":"reasoning","summary":[{"type":"summary_text","text":""}]}`)
			item, _ = ojson.SetBytes(item, "id", r.ReasoningID)
			item, _ = ojson.SetBytes(item, "summary.0.text", r.ReasoningData)
			outputItems = append(outputItems, completedOutputItem{index: r.OutputIndex, raw: item})
		}
	}
	for _, m := range st.Messages {
		item := []byte(`{"id":"","type":"message","status":"completed","content":[{"type":"output_text","annotations":[],"logprobs":[],"text":""}],"role":"assistant"}`)
		item, _ = ojson.SetBytes(item, "id", m.MessageID)
		item, _ = ojson.SetBytes(item, "status", m.Status)
		item, _ = ojson.SetBytes(item, "content.0.text", m.Text)
		outputItems = append(outputItems, completedOutputItem{index: m.OutputIndex, raw: item})
	}
	if len(st.FuncArgsBuf) > 0 {
		for key := range st.FuncArgsBuf {
			if !st.FuncItemDone[key] {
				continue
			}
			args := st.FuncFinalArgs[key]
			callID := st.FuncCallIDs[key]
			name := st.FuncNames[key]
			toolStatus := st.FuncItemStatus[key]
			if st.ToolIndex.isShell(name) {
				item, errShellCallItem := shellCallItem(callID, args, toolStatus)
				if errShellCallItem == nil {
					outputItems = append(outputItems, completedOutputItem{index: st.FuncOutputIx[key], raw: item})
				}
				continue
			}
			if st.FuncItemCustom[key] {
				item := []byte(`{"id":"","type":"custom_tool_call","status":"completed","input":"","call_id":"","name":""}`)
				item, _ = ojson.SetBytes(item, "id", fmt.Sprintf("ctc_%s", callID))
				item, _ = ojson.SetBytes(item, "status", toolStatus)
				input := ""
				if patchCall := st.ApplyPatchCalls[key]; patchCall != nil {
					input = patchCall.Decoder.Input()
				} else {
					input = unwrapCustomToolInput(args)
				}
				item, _ = ojson.SetBytes(item, "input", input)
				item, _ = ojson.SetBytes(item, "call_id", callID)
				item = st.ToolIndex.applyIdentity(item, name, "")
				outputItems = append(outputItems, completedOutputItem{index: st.FuncOutputIx[key], raw: item})
				continue
			}
			if st.FuncItemSearch[key] {
				argumentsJSON := responsesToolSearchArgumentsObject(args)
				if len(argumentsJSON) == 0 {
					continue
				}
				item := []byte(`{"id":"","type":"tool_search_call","status":"completed","execution":"client","arguments":{},"call_id":""}`)
				item, _ = ojson.SetBytes(item, "id", fmt.Sprintf("tsc_%s", callID))
				item, _ = ojson.SetBytes(item, "status", toolStatus)
				item, _ = ojson.SetRawBytes(item, "arguments", argumentsJSON)
				item, _ = ojson.SetBytes(item, "call_id", callID)
				outputItems = append(outputItems, completedOutputItem{index: st.FuncOutputIx[key], raw: item})
				continue
			}
			item := []byte(`{"id":"","type":"function_call","status":"completed","arguments":"","call_id":"","name":""}`)
			item, _ = ojson.SetBytes(item, "id", fmt.Sprintf("fc_%s", callID))
			item, _ = ojson.SetBytes(item, "status", toolStatus)
			item, _ = translatorcommon.SetStringWithoutHTMLEscape(item, "arguments", args)
			item, _ = ojson.SetBytes(item, "call_id", callID)
			item = st.ToolIndex.applyIdentity(item, name, "")
			outputItems = append(outputItems, completedOutputItem{index: st.FuncOutputIx[key], raw: item})
		}
	}
	sort.Slice(outputItems, func(i, j int) bool { return outputItems[i].index < outputItems[j].index })
	outputs := make([][]byte, 0, len(outputItems))
	for _, item := range outputItems {
		outputs = append(outputs, item.raw)
	}
	if len(outputs) > 0 {
		completed, _ = ojson.SetRawBytes(completed, "response.output", translatorcommon.JoinRawArray(outputs))
	}
	if st.UsageSeen {
		completed, _ = ojson.SetBytes(completed, "response.usage.input_tokens", st.PromptTokens)
		completed, _ = ojson.SetBytes(completed, "response.usage.input_tokens_details.cached_tokens", st.CachedTokens)
		completed, _ = ojson.SetBytes(completed, "response.usage.output_tokens", st.CompletionTokens)
		if st.ReasoningTokens > 0 {
			completed, _ = ojson.SetBytes(completed, "response.usage.output_tokens_details.reasoning_tokens", st.ReasoningTokens)
		}
		total := st.TotalTokens
		if total == 0 {
			total = st.PromptTokens + st.CompletionTokens
		}
		completed, _ = ojson.SetBytes(completed, "response.usage.total_tokens", total)
	}
	return emitRespEvent(eventType, completed)
}

func (st *oaiToResponsesState) isBarePatch(args string) bool {
	return st.patchHandler != nil && strings.HasPrefix(strings.TrimLeft(args, " \t\r\n"), "*")
}

// Bare arguments have no safe incremental preview. Only an unambiguous, fully
// terminated call may enter the same decoder as normal JSON arguments.
func (st *oaiToResponsesState) recoverBarePatch(args string, complete bool) (string, error) {
	if !complete {
		return "", fmt.Errorf("incomplete bare apply_patch")
	}
	wrapped, ok := st.patchHandler.RecoverBare(args)
	if !ok {
		return "", fmt.Errorf("invalid bare apply_patch")
	}
	return wrapped, nil
}

// ConvertOpenAIChatCompletionsResponseToOpenAIResponses converts OpenAI Chat
// Completions streaming chunks to OpenAI Responses SSE events (response.*).
// It retains the historical best-effort signature for callers that cannot
// return a conversion error; invalid client tool-search calls are omitted.
func ConvertOpenAIChatCompletionsResponseToOpenAIResponses(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	chunks, _ := ConvertOpenAIChatCompletionsResponseToOpenAIResponsesWithError(ctx, modelName, originalRequestRawJSON, requestRawJSON, rawJSON, param)
	return chunks
}

// ConvertOpenAIChatCompletionsResponseToOpenAIResponsesWithError is the
// error-aware streaming converter used by the protocol registry. It rejects
// malformed client tool-search arguments before a terminal search call or
// response.completed event can be exposed.
func ConvertOpenAIChatCompletionsResponseToOpenAIResponsesWithError(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) ([][]byte, error) {
	if param == nil {
		return nil, fmt.Errorf("OpenAI Responses stream conversion requires state")
	}
	if *param != nil {
		if st, ok := (*param).(*oaiToResponsesState); ok && st.TranslationErr != nil {
			return nil, st.TranslationErr
		}
	}
	chunks := convertOpenAIChatCompletionsResponseToOpenAIResponses(ctx, modelName, originalRequestRawJSON, requestRawJSON, rawJSON, param)
	if st, ok := (*param).(*oaiToResponsesState); ok {
		if terminal, isDone := openAIChatCompletionChunkIsTerminal(rawJSON); terminal {
			if err := validateOpenAIChatCompletionsToolSearchState(st, isDone); err != nil {
				st.TranslationErr = err
				return nil, err
			}
		}
	}
	return chunks, nil
}

func convertOpenAIChatCompletionsResponseToOpenAIResponses(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	if *param == nil {
		*param = &oaiToResponsesState{
			FuncArgsBuf:     make(map[string]*strings.Builder),
			FuncNames:       make(map[string]string),
			FuncCallIDs:     make(map[string]string),
			FuncOutputIx:    make(map[string]int),
			FuncChoiceIx:    make(map[string]int),
			FuncArgsSent:    make(map[string]int),
			FuncFinalArgs:   make(map[string]string),
			FuncItemStatus:  make(map[string]string),
			MsgOutputIx:     make(map[int]int),
			MsgTextBuf:      make(map[int]*strings.Builder),
			MsgCurrentID:    make(map[int]string),
			MsgSegCount:     make(map[int]int),
			MsgItemAdded:    make(map[int]bool),
			MsgContentAdded: make(map[int]bool),
			FuncItemAdded:   make(map[string]bool),
			FuncItemCustom:  make(map[string]bool),
			FuncItemSearch:  make(map[string]bool),
			FuncArgsDone:    make(map[string]bool),
			FuncItemDone:    make(map[string]bool),
			Reasonings:      make([]oaiToResponsesStateReasoning, 0),
		}
	}
	st := (*param).(*oaiToResponsesState)
	if st.ToolInputError() != nil || st.CompletedEmitted {
		return nil
	}

	if bytes.HasPrefix(rawJSON, []byte("data:")) {
		rawJSON = bytes.TrimSpace(rawJSON[5:])
	}

	rawJSON = bytes.TrimSpace(rawJSON)
	if !st.RequestInitialized {
		requestJSON := pickRequestJSON(originalRequestRawJSON, requestRawJSON)
		requestRoot := ojson.ParseBytes(requestJSON)
		st.ToolIndex = newResponsesToolIndex(requestRoot)
		if ctx != nil {
			st.patchHandler, _ = ctx.Value(translatorcommon.ChatApplyPatchKey{}).(translatorcommon.ChatApplyPatchHandler)
		}
		st.RequestEcho = extractResponsesRequestEcho(requestRoot)
		st.ToolSearchNames = responsesToolSearchNames(requestJSON)
		st.RequestInitialized = true
	}
	if len(rawJSON) == 0 {
		return nil
	}
	isDone := bytes.Equal(rawJSON, []byte("[DONE]"))
	if isDone && (!st.Started || st.CompletedEmitted) {
		return [][]byte{}
	}

	root := ojson.ParseBytes(rawJSON)
	if !isDone {
		obj := root.Get("object")
		if obj.Exists() && obj.String() != "" && obj.String() != "chat.completion.chunk" {
			return [][]byte{}
		}
		if !root.Get("choices").Exists() || !root.Get("choices").IsArray() {
			return [][]byte{}
		}
	}

	if usage := root.Get("usage"); usage.Exists() {
		if v := usage.Get("prompt_tokens"); v.Exists() {
			st.PromptTokens = v.Int()
			st.UsageSeen = true
		}
		if v := usage.Get("prompt_tokens_details.cached_tokens"); v.Exists() {
			st.CachedTokens = v.Int()
			st.UsageSeen = true
		}
		if v := usage.Get("completion_tokens"); v.Exists() {
			st.CompletionTokens = v.Int()
			st.UsageSeen = true
		} else if v := usage.Get("output_tokens"); v.Exists() {
			st.CompletionTokens = v.Int()
			st.UsageSeen = true
		}
		if v := usage.Get("output_tokens_details.reasoning_tokens"); v.Exists() {
			st.ReasoningTokens = v.Int()
			st.UsageSeen = true
		} else if v := usage.Get("completion_tokens_details.reasoning_tokens"); v.Exists() {
			st.ReasoningTokens = v.Int()
			st.UsageSeen = true
		}
		if v := usage.Get("total_tokens"); v.Exists() {
			st.TotalTokens = v.Int()
			st.UsageSeen = true
		}
	}

	nextSeq := func() int { st.Seq++; return st.Seq }
	allocOutputIndex := func() int {
		ix := st.NextOutputIx
		st.NextOutputIx++
		return ix
	}
	toolStateKey := func(outputIndex, toolIndex int) string { return fmt.Sprintf("%d:%d", outputIndex, toolIndex) }
	var out [][]byte
	failToolInput := func(err error) {
		if st.ToolInputError() == nil {
			st.SetToolInputError(err)
			out = append(out, emitRespEvent("response.failed", responsesToolInputFailure(st.ResponseID, nextSeq(), err)))
		}
	}
	failPatch := func(key string, err error) {
		if st.patchHandler != nil && st.ToolInputError() == nil {
			st.patchHandler.Reject(err, st.FuncArgsBuf[key].String())
		}
		failToolInput(err)
	}
	emitToolItem := func(key string, force bool) {
		if st.FuncItemAdded[key] {
			return
		}
		callID := st.FuncCallIDs[key]
		name := st.ToolIndex.canonicalName(st.FuncNames[key])
		st.FuncNames[key] = name
		if !force && (callID == "" || name == "") {
			return
		}
		if name == "" {
			if customToolName, ok := st.ToolIndex.singleCustomName(); ok {
				name = customToolName
				st.FuncNames[key] = customToolName
			}
		}
		if st.ToolIndex.isApplyPatch(name) && st.FuncIdentityConflicts[key] {
			failPatch(key, fmt.Errorf("conflicting apply_patch call identity"))
			return
		}
		if callID == "" {
			callID = fmt.Sprintf("call_%s_%s", st.ResponseID, strings.ReplaceAll(key, ":", "_"))
			st.FuncCallIDs[key] = callID
		}

		outputIndex := st.FuncOutputIx[key]
		_, isCustomTool := st.CustomToolNames[name]
		_, isSearchTool := st.ToolSearchNames[name]
		st.FuncItemCustom[key] = isCustomTool
		st.FuncItemSearch[key] = isSearchTool
		if isSearchTool {
			o := []byte(`{"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{"id":"","type":"tool_search_call","status":"in_progress","execution":"client","arguments":{},"call_id":""}}`)
			o, _ = ojson.SetBytes(o, "sequence_number", nextSeq())
			o, _ = ojson.SetBytes(o, "output_index", outputIndex)
			o, _ = ojson.SetBytes(o, "item.id", fmt.Sprintf("tsc_%s", callID))
			o, _ = ojson.SetBytes(o, "item.call_id", callID)
			out = append(out, emitRespEvent("response.output_item.added", o))
		} else if st.ToolIndex.isShell(name) {
			o := []byte(`{"type":"response.output_item.added"}`)
			o, _ = ojson.SetBytes(o, "sequence_number", nextSeq())
			o, _ = ojson.SetBytes(o, "output_index", outputIndex)
			o, _ = ojson.SetRawBytes(o, "item", shellCallPlaceholder(callID))
			out = append(out, emitRespEvent("response.output_item.added", o))
		} else if isCustomTool {
			if st.ToolIndex.isApplyPatch(name) {
				d := st.ToolIndex.byChat[name]
				st.ApplyPatchCalls[key] = &translatorcommon.ApplyPatchCallState{
					ItemID: fmt.Sprintf("ctc_%s", callID), CallID: callID,
					Name: d.localName, Namespace: d.namespace, OutputIndex: outputIndex,
				}
			}
			o := []byte(`{"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{"id":"","type":"custom_tool_call","status":"in_progress","input":"","call_id":"","name":""}}`)
			o, _ = ojson.SetBytes(o, "sequence_number", nextSeq())
			o, _ = ojson.SetBytes(o, "output_index", outputIndex)
			o, _ = ojson.SetBytes(o, "item.id", fmt.Sprintf("ctc_%s", callID))
			o, _ = ojson.SetBytes(o, "item.call_id", callID)
			o = st.ToolIndex.applyIdentity(o, name, "item")
			out = append(out, emitRespEvent("response.output_item.added", o))
		} else {
			o := []byte(`{"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{"id":"","type":"function_call","status":"in_progress","arguments":"","call_id":"","name":""}}`)
			o, _ = ojson.SetBytes(o, "sequence_number", nextSeq())
			o, _ = ojson.SetBytes(o, "output_index", outputIndex)
			o, _ = ojson.SetBytes(o, "item.id", fmt.Sprintf("fc_%s", callID))
			o, _ = ojson.SetBytes(o, "item.call_id", callID)
			o = st.ToolIndex.applyIdentity(o, name, "item")
			out = append(out, emitRespEvent("response.output_item.added", o))
		}
		st.FuncItemAdded[key] = true
	}
	emitPendingFunctionArgs := func(key string) {
		if st.FuncItemDone[key] || st.FuncArgsDone[key] || st.FuncItemSearch[key] || st.ToolInputError() != nil || st.ToolIndex.isShell(st.FuncNames[key]) {
			return
		}
		argsBuf := st.FuncArgsBuf[key]
		if argsBuf == nil || argsBuf.Len() <= st.FuncArgsSent[key] {
			return
		}
		args := argsBuf.String()
		if st.isBarePatch(args) && st.ToolIndex.isApplyPatch(st.FuncNames[key]) {
			// A name can precede the call ID. Do not wait for more frames once
			// the prefix cannot be completed, even if no item was emitted yet.
			if !st.patchHandler.CanBeBarePrefix(args) {
				failPatch(key, fmt.Errorf("invalid bare apply_patch"))
			}
			return
		}
		if !st.FuncItemAdded[key] {
			return
		}
		delta := args[st.FuncArgsSent[key]:]
		if st.FuncItemCustom[key] {
			if patchCall := st.ApplyPatchCalls[key]; patchCall != nil {
				patchDelta, errPushArguments := patchCall.PushArguments(delta)
				if errPushArguments != nil {
					failPatch(key, errPushArguments)
				} else if patchDelta != "" {
					out = append(out, emitRespEvent("response.custom_tool_call_input.delta", translatorcommon.ApplyPatchInputDelta(patchCall, patchDelta, nextSeq())))
				}
				st.FuncArgsSent[key] = len(args)
			}
			return
		}
		callID := st.FuncCallIDs[key]
		ad := []byte(`{"type":"response.function_call_arguments.delta","sequence_number":0,"item_id":"","output_index":0,"delta":""}`)
		ad, _ = ojson.SetBytes(ad, "sequence_number", nextSeq())
		ad, _ = ojson.SetBytes(ad, "item_id", fmt.Sprintf("fc_%s", callID))
		ad, _ = ojson.SetBytes(ad, "output_index", st.FuncOutputIx[key])
		ad, _ = translatorcommon.SetStringWithoutHTMLEscape(ad, "delta", delta)
		out = append(out, emitRespEvent("response.function_call_arguments.delta", ad))
		st.FuncArgsSent[key] = len(args)
	}

	if !st.Started {
		st.ResponseID = root.Get("id").String()
		st.Created = root.Get("created").Int()
		// reset aggregation state for a new streaming response
		st.MsgTextBuf = make(map[int]*strings.Builder)
		st.MsgCurrentID = make(map[int]string)
		st.MsgSegCount = make(map[int]int)
		st.Messages = st.Messages[:0]
		st.ReasoningBuf.Reset()
		st.Reasonings = st.Reasonings[:0]
		st.ReasoningID = ""
		st.ReasoningIndex = 0
		st.ApplyPatchCalls = make(map[string]*translatorcommon.ApplyPatchCallState)
		st.FuncArgsBuf = make(map[string]*strings.Builder)
		st.FuncNames = make(map[string]string)
		st.FuncCallIDs = make(map[string]string)
		st.FuncIdentityConflicts = make(map[string]bool)
		st.FuncOutputIx = make(map[string]int)
		st.FuncChoiceIx = make(map[string]int)
		st.FuncArgsSent = make(map[string]int)
		st.FuncFinalArgs = make(map[string]string)
		st.FuncItemStatus = make(map[string]string)
		st.ChoiceFinishReason = make(map[int]string)
		st.IncompleteFinishReason = ""
		st.MsgOutputIx = make(map[int]int)
		st.NextOutputIx = 0
		st.MsgItemAdded = make(map[int]bool)
		st.MsgContentAdded = make(map[int]bool)
		st.FuncItemAdded = make(map[string]bool)
		st.FuncItemCustom = make(map[string]bool)
		st.FuncItemSearch = make(map[string]bool)
		st.FuncArgsDone = make(map[string]bool)
		st.FuncItemDone = make(map[string]bool)
		st.CustomToolNames = st.ToolIndex.custom
		st.PromptTokens = 0
		st.CachedTokens = 0
		st.CompletionTokens = 0
		st.TotalTokens = 0
		st.ReasoningTokens = 0
		st.FinishReason = ""
		st.TranslationErr = nil
		st.UsageSeen = false
		st.CompletedEmitted = false
		st.CompletionPending = false
		// response.created
		created := []byte(`{"type":"response.created","sequence_number":0,"response":{"id":"","object":"response","created_at":0,"status":"in_progress","background":false,"error":null,"output":[]}}`)
		created, _ = ojson.SetBytes(created, "sequence_number", nextSeq())
		created, _ = ojson.SetBytes(created, "response.id", st.ResponseID)
		created, _ = ojson.SetBytes(created, "response.created_at", st.Created)
		requestModelName := translatorcommon.RequestModelName(originalRequestRawJSON, requestRawJSON)
		if requestModelName == "" {
			requestModelName = modelName
		}
		if requestModelName != "" {
			created, _ = ojson.SetBytes(created, "response.model", requestModelName)
		}
		out = append(out, emitRespEvent("response.created", created))

		inprog := []byte(`{"type":"response.in_progress","sequence_number":0,"response":{"id":"","object":"response","created_at":0,"status":"in_progress","output":[]}}`)
		inprog, _ = ojson.SetBytes(inprog, "sequence_number", nextSeq())
		inprog, _ = ojson.SetBytes(inprog, "response.id", st.ResponseID)
		inprog, _ = ojson.SetBytes(inprog, "response.created_at", st.Created)
		if requestModelName != "" {
			inprog, _ = ojson.SetBytes(inprog, "response.model", requestModelName)
		}
		out = append(out, emitRespEvent("response.in_progress", inprog))
		st.Started = true
	}

	stopReasoning := func(text string) {
		// Emit reasoning done events
		textDone := []byte(`{"type":"response.reasoning_summary_text.done","sequence_number":0,"item_id":"","output_index":0,"summary_index":0,"text":""}`)
		textDone, _ = ojson.SetBytes(textDone, "sequence_number", nextSeq())
		textDone, _ = ojson.SetBytes(textDone, "item_id", st.ReasoningID)
		textDone, _ = ojson.SetBytes(textDone, "output_index", st.ReasoningIndex)
		textDone, _ = ojson.SetBytes(textDone, "text", text)
		out = append(out, emitRespEvent("response.reasoning_summary_text.done", textDone))
		partDone := []byte(`{"type":"response.reasoning_summary_part.done","sequence_number":0,"item_id":"","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":""}}`)
		partDone, _ = ojson.SetBytes(partDone, "sequence_number", nextSeq())
		partDone, _ = ojson.SetBytes(partDone, "item_id", st.ReasoningID)
		partDone, _ = ojson.SetBytes(partDone, "output_index", st.ReasoningIndex)
		partDone, _ = ojson.SetBytes(partDone, "part.text", text)
		out = append(out, emitRespEvent("response.reasoning_summary_part.done", partDone))
		outputItemDone := []byte(`{"type":"response.output_item.done","item":{"id":"","type":"reasoning","encrypted_content":"","summary":[{"type":"summary_text","text":""}]},"output_index":0,"sequence_number":0}`)
		outputItemDone, _ = ojson.SetBytes(outputItemDone, "sequence_number", nextSeq())
		outputItemDone, _ = ojson.SetBytes(outputItemDone, "item.id", st.ReasoningID)
		outputItemDone, _ = ojson.SetBytes(outputItemDone, "output_index", st.ReasoningIndex)
		outputItemDone, _ = ojson.SetBytes(outputItemDone, "item.summary.0.text", text)
		out = append(out, emitRespEvent("response.output_item.done", outputItemDone))

		st.Reasonings = append(st.Reasonings, oaiToResponsesStateReasoning{ReasoningID: st.ReasoningID, ReasoningData: text, OutputIndex: st.ReasoningIndex})
		st.ReasoningID = ""
	}

	emitMessageItemDone := func(idx int) {
		if !st.MsgItemAdded[idx] {
			return
		}
		msgID := st.MsgCurrentID[idx]
		msgOutputIndex := st.MsgOutputIx[idx]
		fullText := ""
		if b := st.MsgTextBuf[idx]; b != nil {
			fullText = b.String()
		}
		done := []byte(`{"type":"response.output_text.done","sequence_number":0,"item_id":"","output_index":0,"content_index":0,"text":"","logprobs":[]}`)
		done, _ = ojson.SetBytes(done, "sequence_number", nextSeq())
		done, _ = ojson.SetBytes(done, "item_id", msgID)
		done, _ = ojson.SetBytes(done, "output_index", msgOutputIndex)
		done, _ = ojson.SetBytes(done, "content_index", 0)
		done, _ = ojson.SetBytes(done, "text", fullText)
		out = append(out, emitRespEvent("response.output_text.done", done))

		partDone := []byte(`{"type":"response.content_part.done","sequence_number":0,"item_id":"","output_index":0,"content_index":0,"part":{"type":"output_text","annotations":[],"logprobs":[],"text":""}}`)
		partDone, _ = ojson.SetBytes(partDone, "sequence_number", nextSeq())
		partDone, _ = ojson.SetBytes(partDone, "item_id", msgID)
		partDone, _ = ojson.SetBytes(partDone, "output_index", msgOutputIndex)
		partDone, _ = ojson.SetBytes(partDone, "content_index", 0)
		partDone, _ = ojson.SetBytes(partDone, "part.text", fullText)
		out = append(out, emitRespEvent("response.content_part.done", partDone))

		msgStatus := "completed"
		if _, isInc := incompleteByFinishReason(st.ChoiceFinishReason[idx]); isInc {
			msgStatus = "incomplete"
		}
		itemDone := []byte(`{"type":"response.output_item.done","sequence_number":0,"output_index":0,"item":{"id":"","type":"message","status":"completed","content":[{"type":"output_text","annotations":[],"logprobs":[],"text":""}],"role":"assistant"}}`)
		itemDone, _ = ojson.SetBytes(itemDone, "sequence_number", nextSeq())
		itemDone, _ = ojson.SetBytes(itemDone, "output_index", msgOutputIndex)
		itemDone, _ = ojson.SetBytes(itemDone, "item.id", msgID)
		itemDone, _ = ojson.SetBytes(itemDone, "item.status", msgStatus)
		itemDone, _ = ojson.SetBytes(itemDone, "item.content.0.text", fullText)
		out = append(out, emitRespEvent("response.output_item.done", itemDone))
		st.Messages = append(st.Messages, oaiToResponsesStateMessage{
			MessageID:   msgID,
			Status:      msgStatus,
			Text:        fullText,
			OutputIndex: msgOutputIndex,
		})
		delete(st.MsgItemAdded, idx)
		delete(st.MsgContentAdded, idx)
		delete(st.MsgOutputIx, idx)
		delete(st.MsgTextBuf, idx)
		delete(st.MsgCurrentID, idx)
	}

	finalizeOpenItems := func(finishedChoice int) {
		if st.ToolInputError() != nil {
			return
		}
		if len(st.MsgItemAdded) > 0 {
			idxs := make([]int, 0, len(st.MsgItemAdded))
			for idx := range st.MsgItemAdded {
				if !isDone && idx != finishedChoice {
					continue
				}
				idxs = append(idxs, idx)
			}
			sort.Slice(idxs, func(i, j int) bool { return st.MsgOutputIx[idxs[i]] < st.MsgOutputIx[idxs[j]] })
			for _, idx := range idxs {
				emitMessageItemDone(idx)
			}
		}

		if st.ReasoningID != "" {
			stopReasoning(st.ReasoningBuf.String())
			st.ReasoningBuf.Reset()
		}

		if len(st.FuncArgsBuf) == 0 {
			return
		}
		keys := make([]string, 0, len(st.FuncArgsBuf))
		for key := range st.FuncArgsBuf {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool {
			left := st.FuncOutputIx[keys[i]]
			right := st.FuncOutputIx[keys[j]]
			return left < right || (left == right && keys[i] < keys[j])
		})
		var callCounts map[string]int
		for _, key := range keys {
			if st.FuncItemDone[key] {
				continue
			}
			if !isDone && st.FuncChoiceIx[key] != finishedChoice {
				continue
			}
			b := st.FuncArgsBuf[key]
			hasArgs := b != nil && b.Len() > 0
			choiceFR := st.ChoiceFinishReason[st.FuncChoiceIx[key]]
			_, isIncomplete := incompleteByFinishReason(choiceFR)
			isExplicitToolFinish := choiceFR == "tool_calls" || choiceFR == "stop"

			// If stream ended without finish_reason:
			// If no arguments or partial/invalid JSON arguments were received, do not synthesize empty arguments
			// or complete the in-flight tool call item as successfully completed.
			name := st.ToolIndex.canonicalName(st.FuncNames[key])
			if name == "" {
				name, _ = st.ToolIndex.singleCustomName()
			}
			isPatch := st.ToolIndex.isApplyPatch(name)
			barePatch := isPatch && hasArgs && st.isBarePatch(b.String())
			if barePatch && st.FuncNames[key] == "" {
				failPatch(key, fmt.Errorf("conflicting apply_patch call identity"))
				return
			}
			if !isPatch && choiceFR == "" && (!hasArgs || !ojson.Valid(b.String())) {
				continue
			}
			// Defer finalizing incomplete JSON tool arguments on an early
			// non-truncating finish_reason so subsequent argument deltas for the same
			// call can still arrive before the item is marked done. For ordinary
			// function calls, also refuse to mark invalid JSON as completed at [DONE].
			if !isIncomplete && !barePatch && hasArgs && !ojson.Valid(b.String()) {
				_, isCustomTool := st.CustomToolNames[name]
				_, isSearchTool := st.ToolSearchNames[name]
				if !isDone || (!st.ToolIndex.isShell(name) && !isSearchTool && !isCustomTool) {
					continue
				}
			}

			emitToolItem(key, true)
			emitPendingFunctionArgs(key)
			if st.ToolInputError() != nil {
				return
			}
			callID := st.FuncCallIDs[key]
			if callID == "" || st.FuncItemDone[key] {
				continue
			}

			outputIndex := st.FuncOutputIx[key]
			toolStatus := "completed"
			args := "{}"
			if hasArgs {
				args = b.String()
			} else if isIncomplete || !isExplicitToolFinish {
				args = ""
			}
			if isIncomplete {
				toolStatus = "incomplete"
			}
			if barePatch {
				if !isDone && isExplicitToolFinish {
					// Keep the item open until a real [DONE], never a synthetic EOF.
					st.FuncArgsDone[key] = true
					continue
				}
				if callCounts == nil {
					callCounts = make(map[string]int)
					for _, id := range st.FuncCallIDs {
						callCounts[id]++
					}
				}
				if callCounts[callID] > 1 {
					failPatch(key, fmt.Errorf("conflicting apply_patch call identity"))
					return
				}
				wrapped, errRecover := st.recoverBarePatch(args, isDone && st.FuncArgsDone[key] && ctx.Err() == nil)
				if errRecover != nil {
					failPatch(key, errRecover)
					return
				}
				args = wrapped
			}
			if st.FuncItemSearch[key] {
				argumentsJSON := responsesToolSearchArgumentsObject(args)
				if len(argumentsJSON) == 0 {
					continue
				}
				itemDone := []byte(`{"type":"response.output_item.done","sequence_number":0,"output_index":0,"item":{"id":"","type":"tool_search_call","status":"completed","execution":"client","arguments":{},"call_id":""}}`)
				itemDone, _ = ojson.SetBytes(itemDone, "sequence_number", nextSeq())
				itemDone, _ = ojson.SetBytes(itemDone, "output_index", outputIndex)
				itemDone, _ = ojson.SetBytes(itemDone, "item.id", fmt.Sprintf("tsc_%s", callID))
				itemDone, _ = ojson.SetBytes(itemDone, "item.status", toolStatus)
				itemDone, _ = ojson.SetRawBytes(itemDone, "item.arguments", argumentsJSON)
				itemDone, _ = ojson.SetBytes(itemDone, "item.call_id", callID)
				out = append(out, emitRespEvent("response.output_item.done", itemDone))
				st.FuncFinalArgs[key] = args
				st.FuncItemStatus[key] = toolStatus
				st.FuncItemDone[key] = true
				st.FuncArgsDone[key] = true
				continue
			}
			if st.ToolIndex.isShell(name) {
				item, errShellCallItem := shellCallItem(callID, args, toolStatus)
				if errShellCallItem != nil {
					failToolInput(errShellCallItem)
					return
				}
				event := []byte(`{"type":"response.output_item.done"}`)
				event, _ = ojson.SetBytes(event, "sequence_number", nextSeq())
				event, _ = ojson.SetBytes(event, "output_index", outputIndex)
				event, _ = ojson.SetRawBytes(event, "item", item)
				out = append(out, emitRespEvent("response.output_item.done", event))
				st.FuncFinalArgs[key] = args
				st.FuncItemStatus[key] = toolStatus
				st.FuncItemDone[key] = true
				st.FuncArgsDone[key] = true
				continue
			}
			if st.FuncItemCustom[key] {
				input := ""
				if patchCall := st.ApplyPatchCalls[key]; patchCall != nil {
					tail, fullInput, errFinishArguments := patchCall.FinishArguments(args)
					if errFinishArguments != nil {
						failPatch(key, errFinishArguments)
						return
					}
					input = fullInput
					if tail != "" {
						out = append(out, emitRespEvent("response.custom_tool_call_input.delta", translatorcommon.ApplyPatchInputDelta(patchCall, tail, nextSeq())))
					}
					out = append(out, emitRespEvent("response.custom_tool_call_input.done", translatorcommon.ApplyPatchInputDone(patchCall, input, nextSeq())))
				} else {
					input = unwrapCustomToolInput(args)
					inputDone := []byte(`{"type":"response.custom_tool_call_input.done","sequence_number":0,"item_id":"","output_index":0,"input":""}`)
					inputDone, _ = ojson.SetBytes(inputDone, "sequence_number", nextSeq())
					inputDone, _ = ojson.SetBytes(inputDone, "item_id", fmt.Sprintf("ctc_%s", callID))
					inputDone, _ = ojson.SetBytes(inputDone, "output_index", outputIndex)
					inputDone, _ = ojson.SetBytes(inputDone, "input", input)
					out = append(out, emitRespEvent("response.custom_tool_call_input.done", inputDone))
				}

				itemDone := []byte(`{"type":"response.output_item.done","sequence_number":0,"output_index":0,"item":{"id":"","type":"custom_tool_call","status":"completed","input":"","call_id":"","name":""}}`)
				itemDone, _ = ojson.SetBytes(itemDone, "sequence_number", nextSeq())
				itemDone, _ = ojson.SetBytes(itemDone, "output_index", outputIndex)
				itemDone, _ = ojson.SetBytes(itemDone, "item.id", fmt.Sprintf("ctc_%s", callID))
				itemDone, _ = ojson.SetBytes(itemDone, "item.status", toolStatus)
				itemDone, _ = ojson.SetBytes(itemDone, "item.input", input)
				itemDone, _ = ojson.SetBytes(itemDone, "item.call_id", callID)
				itemDone = st.ToolIndex.applyIdentity(itemDone, st.FuncNames[key], "item")
				out = append(out, emitRespEvent("response.output_item.done", itemDone))
				st.FuncFinalArgs[key] = args
				st.FuncItemStatus[key] = toolStatus
				st.FuncItemDone[key] = true
				st.FuncArgsDone[key] = true
				continue
			}
			fcDone := []byte(`{"type":"response.function_call_arguments.done","sequence_number":0,"item_id":"","output_index":0,"arguments":""}`)
			fcDone, _ = ojson.SetBytes(fcDone, "sequence_number", nextSeq())
			fcDone, _ = ojson.SetBytes(fcDone, "item_id", fmt.Sprintf("fc_%s", callID))
			fcDone, _ = ojson.SetBytes(fcDone, "output_index", outputIndex)
			fcDone, _ = translatorcommon.SetStringWithoutHTMLEscape(fcDone, "arguments", args)
			out = append(out, emitRespEvent("response.function_call_arguments.done", fcDone))

			itemDone := []byte(`{"type":"response.output_item.done","sequence_number":0,"output_index":0,"item":{"id":"","type":"function_call","status":"completed","arguments":"","call_id":"","name":""}}`)
			itemDone, _ = ojson.SetBytes(itemDone, "sequence_number", nextSeq())
			itemDone, _ = ojson.SetBytes(itemDone, "output_index", outputIndex)
			itemDone, _ = ojson.SetBytes(itemDone, "item.id", fmt.Sprintf("fc_%s", callID))
			itemDone, _ = ojson.SetBytes(itemDone, "item.status", toolStatus)
			itemDone, _ = translatorcommon.SetStringWithoutHTMLEscape(itemDone, "item.arguments", args)
			itemDone, _ = ojson.SetBytes(itemDone, "item.call_id", callID)
			itemDone = st.ToolIndex.applyIdentity(itemDone, st.FuncNames[key], "item")
			out = append(out, emitRespEvent("response.output_item.done", itemDone))
			st.FuncFinalArgs[key] = args
			st.FuncItemStatus[key] = toolStatus
			st.FuncItemDone[key] = true
			st.FuncArgsDone[key] = true
		}
	}

	if isDone {
		finalizeOpenItems(-1)
		if st.ToolInputError() != nil {
			return out
		}
		if st.hasUnfinishedToolCall() {
			return out
		}
		hasMessageOrTool := len(st.Messages) > 0 || len(st.FuncItemAdded) > 0
		if !hasMessageOrTool && st.FinishReason == "" {
			return out
		}
		st.CompletedEmitted = true
		out = append(out, buildResponsesCompletedEvent(st, nextSeq))
		return out
	}

	// choices[].delta content / tool_calls / reasoning_content
	if choices := root.Get("choices"); choices.Exists() && choices.IsArray() {
		emitReasoningDelta := func(idx int, reasoningText string) {
			if reasoningText == "" {
				return
			}
			// Close any open assistant message item before starting a new reasoning block
			// so interleaved message -> reasoning -> message segments remain sequential.
			emitMessageItemDone(idx)
			// On first appearance, add reasoning item and part
			if st.ReasoningID == "" {
				if len(st.Reasonings) == 0 {
					st.ReasoningID = fmt.Sprintf("rs_%s_%d", st.ResponseID, idx)
				} else {
					st.ReasoningID = fmt.Sprintf("rs_%s_%d_%d", st.ResponseID, idx, len(st.Reasonings))
				}
				st.ReasoningIndex = allocOutputIndex()
				item := []byte(`{"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{"id":"","type":"reasoning","status":"in_progress","summary":[]}}`)
				item, _ = ojson.SetBytes(item, "sequence_number", nextSeq())
				item, _ = ojson.SetBytes(item, "output_index", st.ReasoningIndex)
				item, _ = ojson.SetBytes(item, "item.id", st.ReasoningID)
				out = append(out, emitRespEvent("response.output_item.added", item))
				part := []byte(`{"type":"response.reasoning_summary_part.added","sequence_number":0,"item_id":"","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":""}}`)
				part, _ = ojson.SetBytes(part, "sequence_number", nextSeq())
				part, _ = ojson.SetBytes(part, "item_id", st.ReasoningID)
				part, _ = ojson.SetBytes(part, "output_index", st.ReasoningIndex)
				out = append(out, emitRespEvent("response.reasoning_summary_part.added", part))
			}
			// Append incremental text to reasoning buffer
			st.ReasoningBuf.WriteString(reasoningText)
			msg := []byte(`{"type":"response.reasoning_summary_text.delta","sequence_number":0,"item_id":"","output_index":0,"summary_index":0,"delta":""}`)
			msg, _ = ojson.SetBytes(msg, "sequence_number", nextSeq())
			msg, _ = ojson.SetBytes(msg, "item_id", st.ReasoningID)
			msg, _ = ojson.SetBytes(msg, "output_index", st.ReasoningIndex)
			msg, _ = ojson.SetBytes(msg, "delta", reasoningText)
			out = append(out, emitRespEvent("response.reasoning_summary_text.delta", msg))
		}

		emitTextDelta := func(idx int, text string) {
			if text == "" {
				return
			}
			// Ensure the message item and its first content part are announced before any text deltas
			if st.ReasoningID != "" {
				stopReasoning(st.ReasoningBuf.String())
				st.ReasoningBuf.Reset()
			}
			if _, exists := st.MsgOutputIx[idx]; !exists {
				st.MsgOutputIx[idx] = allocOutputIndex()
				seg := st.MsgSegCount[idx]
				st.MsgSegCount[idx] = seg + 1
				if seg == 0 {
					st.MsgCurrentID[idx] = fmt.Sprintf("msg_%s_%d", st.ResponseID, idx)
				} else {
					st.MsgCurrentID[idx] = fmt.Sprintf("msg_%s_%d_%d", st.ResponseID, idx, seg)
				}
			}
			msgID := st.MsgCurrentID[idx]
			msgOutputIndex := st.MsgOutputIx[idx]
			if !st.MsgItemAdded[idx] {
				item := []byte(`{"type":"response.output_item.added","sequence_number":0,"output_index":0,"item":{"id":"","type":"message","status":"in_progress","content":[],"role":"assistant"}}`)
				item, _ = ojson.SetBytes(item, "sequence_number", nextSeq())
				item, _ = ojson.SetBytes(item, "output_index", msgOutputIndex)
				item, _ = ojson.SetBytes(item, "item.id", msgID)
				out = append(out, emitRespEvent("response.output_item.added", item))
				st.MsgItemAdded[idx] = true
			}
			if !st.MsgContentAdded[idx] {
				part := []byte(`{"type":"response.content_part.added","sequence_number":0,"item_id":"","output_index":0,"content_index":0,"part":{"type":"output_text","annotations":[],"logprobs":[],"text":""}}`)
				part, _ = ojson.SetBytes(part, "sequence_number", nextSeq())
				part, _ = ojson.SetBytes(part, "item_id", msgID)
				part, _ = ojson.SetBytes(part, "output_index", msgOutputIndex)
				part, _ = ojson.SetBytes(part, "content_index", 0)
				out = append(out, emitRespEvent("response.content_part.added", part))
				st.MsgContentAdded[idx] = true
			}

			msg := []byte(`{"type":"response.output_text.delta","sequence_number":0,"item_id":"","output_index":0,"content_index":0,"delta":"","logprobs":[]}`)
			msg, _ = ojson.SetBytes(msg, "sequence_number", nextSeq())
			msg, _ = ojson.SetBytes(msg, "item_id", msgID)
			msg, _ = ojson.SetBytes(msg, "output_index", msgOutputIndex)
			msg, _ = ojson.SetBytes(msg, "content_index", 0)
			msg, _ = ojson.SetBytes(msg, "delta", text)
			out = append(out, emitRespEvent("response.output_text.delta", msg))
			// aggregate for response.output
			if st.MsgTextBuf[idx] == nil {
				st.MsgTextBuf[idx] = &strings.Builder{}
			}
			st.MsgTextBuf[idx].WriteString(text)
		}

		choices.ForEach(func(_, choice ojson.Result) bool {
			idx := int(choice.Get("index").Int())
			delta := choice.Get("delta")
			if delta.Exists() {
				reasoningTexts := collectOpenAIObjectReasoningTexts(delta)
				for _, reasoningText := range reasoningTexts {
					emitReasoningDelta(idx, reasoningText)
				}
				forEachOpenAIContentSegment(delta.Get("content"), func(isReasoning bool, text string) {
					if !isReasoning {
						emitTextDelta(idx, text)
					} else if len(reasoningTexts) == 0 {
						emitReasoningDelta(idx, text)
					}
				})

				// tool calls
				if tcs := delta.Get("tool_calls"); tcs.Exists() && tcs.IsArray() && len(tcs.Array()) > 0 {
					tcs.ForEach(func(_, tc ojson.Result) bool {
						toolIndex := int(tc.Get("index").Int())
						key := toolStateKey(idx, toolIndex)
						// Once a tool call item has emitted its done events, ignore any
						// further deltas for the same call so post-done deltas cannot be
						// emitted or mutate the final response snapshot.
						if st.FuncItemDone[key] {
							return true
						}
						if st.ReasoningID != "" {
							stopReasoning(st.ReasoningBuf.String())
							st.ReasoningBuf.Reset()
						}
						// Before emitting any function events, if a message is open for this index,
						// close its text/content to match Codex expected ordering.
						emitMessageItemDone(idx)
						if st.FuncArgsBuf[key] == nil {
							st.FuncArgsBuf[key] = &strings.Builder{}
							st.FuncOutputIx[key] = allocOutputIndex()
							st.FuncChoiceIx[key] = idx
						}
						newID, newName := tc.Get("id").String(), st.ToolIndex.canonicalName(tc.Get("function.name").String())
						oldID, oldName := st.FuncCallIDs[key], st.ToolIndex.canonicalName(st.FuncNames[key])
						// Retain conflicting nonempty IDs until the winning tool is known.
						if newID != "" && oldID != "" && newID != oldID {
							st.FuncIdentityConflicts[key] = true
						}
						if st.ToolIndex.isApplyPatch(oldName) || st.ToolIndex.isApplyPatch(newName) {
							if st.FuncIdentityConflicts[key] || (newName != "" && oldName != "" && newName != oldName) {
								failPatch(key, fmt.Errorf("conflicting apply_patch call identity"))
								return false
							}
						}
						if newCallID := tc.Get("id").String(); newCallID != "" && st.FuncCallIDs[key] == "" {
							st.FuncCallIDs[key] = newCallID
						}
						nameChunk := tc.Get("function.name").String()
						if nameChunk != "" && !st.FuncItemAdded[key] {
							st.FuncNames[key] = nameChunk
						}

						if args := tc.Get("function.arguments"); args.Exists() && args.String() != "" {
							if st.FuncArgsDone[key] {
								failPatch(key, fmt.Errorf("apply_patch arguments received after completion"))
								return false
							}
							st.FuncArgsBuf[key].WriteString(args.String())
						}
						emitToolItem(key, false)
						emitPendingFunctionArgs(key)
						return st.ToolInputError() == nil
					})
				}
			}

			if st.ToolInputError() != nil {
				return false
			}

			// finish_reason triggers item-level finalization. The terminal event is
			// deferred until [DONE] or transport finalization so late usage-only chunks
			// can still populate response.usage.
			if fr := choice.Get("finish_reason"); fr.Exists() && fr.String() != "" {
				st.recordFinishReason(idx, fr.String())
				finalizeOpenItems(idx)
				st.CompletionPending = st.canFinalizeResponse()
			}

			return st.ToolInputError() == nil
		})
	}

	return out
}

// ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream builds a
// single Responses JSON from a non-streaming OpenAI Chat Completions response.
// It retains the historical best-effort signature; callers that need to
// distinguish a malformed client tool-search call should use the error-aware
// variant below.
func ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) []byte {
	response, _ := ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStreamWithError(ctx, modelName, originalRequestRawJSON, requestRawJSON, rawJSON, param)
	return response
}

// ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStreamWithError rejects
// malformed client tool-search arguments before constructing a
// completed Responses response. Ordinary function-call arguments preserve
// their existing best-effort conversion.
func ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStreamWithError(ctx context.Context, _ string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) ([]byte, error) {
	requestForNamespace := pickRequestJSON(originalRequestRawJSON, requestRawJSON)
	if err := validateOpenAIChatCompletionsToolSearchArguments(requestForNamespace, rawJSON); err != nil {
		return nil, err
	}
	response := convertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(ctx, originalRequestRawJSON, requestRawJSON, rawJSON, param)
	if param != nil {
		if state, ok := (*param).(*oaiToResponsesState); ok && state.ToolInputError() != nil {
			return response, state.ToolInputError()
		}
	}
	return response, nil
}

func convertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(ctx context.Context, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) []byte {
	root := ojson.ParseBytes(rawJSON)
	requestForNamespace := pickRequestJSON(originalRequestRawJSON, requestRawJSON)
	toolIndex := newResponsesToolIndex(ojson.ParseBytes(requestForNamespace))
	st := &oaiToResponsesState{}
	if ctx != nil {
		st.patchHandler, _ = ctx.Value(translatorcommon.ChatApplyPatchKey{}).(translatorcommon.ChatApplyPatchHandler)
	}
	if param != nil {
		*param = st
	}

	finishReason := root.Get("choices.0.finish_reason").String()
	incompleteDetails, isIncomplete := incompleteByFinishReason(finishReason)

	respStatus := "completed"
	if isIncomplete {
		respStatus = "incomplete"
	}

	// Basic response scaffold
	resp := []byte(`{"id":"","object":"response","created_at":0,"status":"completed","background":false,"error":null,"incomplete_details":null}`)
	resp, _ = ojson.SetBytes(resp, "status", respStatus)
	if isIncomplete {
		resp, _ = ojson.SetRawBytes(resp, "incomplete_details", incompleteDetails)
	}

	// id: use provider id if present, otherwise synthesize
	id := root.Get("id").String()
	if id == "" {
		id = fmt.Sprintf("resp_%x_%d", time.Now().UnixNano(), atomic.AddUint64(&responseIDCounter, 1))
	}
	resp, _ = ojson.SetBytes(resp, "id", id)

	// created_at: map from chat.completion created
	created := root.Get("created").Int()
	if created == 0 {
		created = time.Now().Unix()
	}
	resp, _ = ojson.SetBytes(resp, "created_at", created)

	// Echo request fields when available (aligns with streaming path behavior)
	echo := responsesRequestEcho{}
	if len(requestRawJSON) > 0 {
		echo = extractResponsesRequestEcho(ojson.ParseBytes(requestRawJSON))
		// Also support max_tokens from chat completion style
		if !echo.hasMaxOutputTokens && echo.hasMaxTokens {
			echo.maxOutputTokens, echo.hasMaxOutputTokens = echo.maxTokens, true
		}
	}
	if !echo.hasModel {
		// Fallback model from response
		if v := root.Get("model"); v.Exists() {
			echo.model, echo.hasModel = v.String(), true
		}
	}
	resp = echo.apply(resp, "")

	// Build output list from choices[...]
	var outputItems [][]byte
	rid := strings.TrimPrefix(id, "resp_")

	// Use the same effective identity for duplicate detection and emitted items.
	// Providers may omit tool_call ids; synthesize one so the function_call item
	// stays usable for Codex round-trips.
	callIDFor := func(choice, tool ojson.Result, index int64) string {
		if callID := tool.Get("id").String(); callID != "" {
			return callID
		}
		return fmt.Sprintf("call_%s_%d_%d", id, choice.Get("index").Int(), index)
	}

	// Only a bare patch needs additional whole-response checks. Do not rescan
	// the envelope for each call, or for ordinary JSON arguments.
	var callCounts map[string]int
	var validEnvelope bool
	decodePatch := func(choice ojson.Result, callID, args string) (string, error) {
		if st.isBarePatch(args) {
			if callCounts == nil {
				validEnvelope = ojson.ValidBytes(rawJSON)
				callCounts = make(map[string]int)
				for _, c := range root.Get("choices").Array() {
					for index, tool := range c.Get("message.tool_calls").Array() {
						callCounts[callIDFor(c, tool, int64(index))]++
					}
				}
			}
			if callCounts[callID] > 1 {
				return "", fmt.Errorf("conflicting apply_patch call identity")
			}
			finish := choice.Get("finish_reason").String()
			wrapped, errRecover := st.recoverBarePatch(args, validEnvelope && ctx.Err() == nil && (finish == "tool_calls" || finish == "stop"))
			if errRecover != nil {
				return "", errRecover
			}
			args = wrapped
		}
		var call translatorcommon.ApplyPatchCallState
		_, input, errFinish := call.FinishArguments(args)
		return input, errFinish
	}

	if choices := root.Get("choices"); choices.Exists() && choices.IsArray() {
		choices.ForEach(func(choicePosition, choice ojson.Result) bool {
			msg := choice.Get("message")
			if msg.Exists() {
				contentReasoning, text := extractOpenAIMessageContent(msg.Get("content"))
				rcText := strings.Join(collectOpenAIObjectReasoningTexts(msg), "")
				if rcText == "" {
					rcText = contentReasoning
				}
				encryptedContent := ""
				for _, item := range msg.Get("reasoning").Array() {
					if encryptedContent = item.Get("encrypted_content").String(); encryptedContent != "" {
						break
					}
				}
				if rcText != "" || encryptedContent != "" || (choicePosition.Int() == 0 && echo.hasReasoning) {
					reasoningID := fmt.Sprintf("rs_%s", rid)
					if choicePosition.Int() > 0 {
						reasoningID = fmt.Sprintf("rs_%s_%d", rid, choice.Get("index").Int())
					}
					reasoningItem := []byte(`{"id":"","type":"reasoning","summary":[],"content":[]}`)
					reasoningItem, _ = ojson.SetBytes(reasoningItem, "id", reasoningID)
					if rcText != "" {
						reasoningItem, _ = ojson.SetBytes(reasoningItem, "summary.0.type", "summary_text")
						reasoningItem, _ = ojson.SetBytes(reasoningItem, "summary.0.text", rcText)
						reasoningItem, _ = ojson.SetBytes(reasoningItem, "content.0.type", "reasoning_text")
						reasoningItem, _ = ojson.SetBytes(reasoningItem, "content.0.text", rcText)
					}
					if encryptedContent != "" {
						reasoningItem, _ = ojson.SetBytes(reasoningItem, "encrypted_content", encryptedContent)
					}
					outputItems = append(outputItems, reasoningItem)
				}
				// Text message part
				if text != "" {
					itemStatus := "completed"
					if isIncomplete {
						itemStatus = "incomplete"
					}
					item := []byte(`{"id":"","type":"message","status":"completed","content":[{"type":"output_text","annotations":[],"logprobs":[],"text":""}],"role":"assistant"}`)
					item, _ = ojson.SetBytes(item, "id", fmt.Sprintf("msg_%s_%d", id, int(choice.Get("index").Int())))
					item, _ = ojson.SetBytes(item, "status", itemStatus)
					item, _ = ojson.SetBytes(item, "content.0.text", text)
					outputItems = append(outputItems, item)
				}

				// Function/tool calls
				if tcs := msg.Get("tool_calls"); tcs.Exists() && tcs.IsArray() {
					customToolNames := toolIndex.custom
					toolSearchNames := responsesToolSearchNames(requestForNamespace)
					tcs.ForEach(func(tcIndex, tc ojson.Result) bool {
						callID := callIDFor(choice, tc, tcIndex.Int())
						name := toolIndex.canonicalName(tc.Get("function.name").String())
						args := tc.Get("function.arguments").String()
						toolStatus := "completed"
						if isIncomplete {
							toolStatus = "incomplete"
						}
						if _, isSearchTool := toolSearchNames[name]; isSearchTool {
							argumentsJSON := responsesToolSearchArgumentsObject(args)
							if len(argumentsJSON) == 0 {
								return true
							}
							item := []byte(`{"id":"","type":"tool_search_call","status":"completed","execution":"client","arguments":{},"call_id":""}`)
							item, _ = ojson.SetBytes(item, "id", fmt.Sprintf("tsc_%s", callID))
							item, _ = ojson.SetBytes(item, "status", toolStatus)
							item, _ = ojson.SetRawBytes(item, "arguments", argumentsJSON)
							item, _ = ojson.SetBytes(item, "call_id", callID)
							outputItems = append(outputItems, item)
							return true
						}
						if toolIndex.isShell(name) {
							item, errShellCallItem := shellCallItem(callID, args, toolStatus)
							if errShellCallItem != nil {
								st.SetToolInputError(errShellCallItem)
								return false
							}
							outputItems = append(outputItems, item)
							return true
						}
						if _, isCustomTool := customToolNames[name]; isCustomTool {
							item := []byte(`{"id":"","type":"custom_tool_call","status":"completed","input":"","call_id":"","name":""}`)
							item, _ = ojson.SetBytes(item, "id", fmt.Sprintf("ctc_%s", callID))
							item, _ = ojson.SetBytes(item, "status", toolStatus)
							input := ""
							if toolIndex.isApplyPatch(name) {
								fullInput, errDecode := decodePatch(choice, callID, args)
								if errDecode != nil {
									if st.patchHandler != nil {
										st.patchHandler.Reject(errDecode, args)
									}
									st.SetToolInputError(errDecode)
									return false
								}
								input = fullInput
							} else {
								input = unwrapCustomToolInput(args)
							}
							item, _ = ojson.SetBytes(item, "input", input)
							item, _ = ojson.SetBytes(item, "call_id", callID)
							item = toolIndex.applyIdentity(item, name, "")
							outputItems = append(outputItems, item)
							return true
						}
						item := []byte(`{"id":"","type":"function_call","status":"completed","arguments":"","call_id":"","name":""}`)
						item, _ = ojson.SetBytes(item, "id", fmt.Sprintf("fc_%s", callID))
						item, _ = ojson.SetBytes(item, "status", toolStatus)
						item, _ = translatorcommon.SetStringWithoutHTMLEscape(item, "arguments", args)
						item, _ = ojson.SetBytes(item, "call_id", callID)
						item = toolIndex.applyIdentity(item, name, "")
						outputItems = append(outputItems, item)
						return true
					})
				}
			}
			return st.ToolInputError() == nil
		})
	}
	if st.ToolInputError() != nil {
		return []byte(ojson.GetBytes(responsesToolInputFailure(id, 0, st.ToolInputError()), "response").Raw)
	}
	if len(outputItems) > 0 {
		resp, _ = ojson.SetRawBytes(resp, "output", translatorcommon.JoinRawArray(outputItems))
	}

	// usage mapping
	if usage := root.Get("usage"); usage.Exists() {
		// Map common tokens
		if usage.Get("prompt_tokens").Exists() || usage.Get("completion_tokens").Exists() || usage.Get("total_tokens").Exists() {
			resp, _ = ojson.SetBytes(resp, "usage.input_tokens", usage.Get("prompt_tokens").Int())
			if d := usage.Get("prompt_tokens_details.cached_tokens"); d.Exists() {
				resp, _ = ojson.SetBytes(resp, "usage.input_tokens_details.cached_tokens", d.Int())
			}
			if d := usage.Get("cache_creation_input_tokens"); d.Exists() {
				resp, _ = ojson.SetBytes(resp, "usage.cache_creation_input_tokens", d.Int())
			}
			resp, _ = ojson.SetBytes(resp, "usage.output_tokens", usage.Get("completion_tokens").Int())
			// Chat Completions upstreams report reasoning under completion_tokens_details;
			// Responses-native upstreams report it under output_tokens_details. Accept both.
			if d := usage.Get("output_tokens_details.reasoning_tokens"); d.Exists() {
				resp, _ = ojson.SetBytes(resp, "usage.output_tokens_details.reasoning_tokens", d.Int())
			} else if d := usage.Get("completion_tokens_details.reasoning_tokens"); d.Exists() {
				resp, _ = ojson.SetBytes(resp, "usage.output_tokens_details.reasoning_tokens", d.Int())
			}
			resp, _ = ojson.SetBytes(resp, "usage.total_tokens", usage.Get("total_tokens").Int())
		} else {
			// Fallback to raw usage object if structure differs
			resp, _ = ojson.SetBytes(resp, "usage", usage.Value())
		}
	}

	return resp
}

func (st *oaiToResponsesState) recordFinishReason(choiceIdx int, reason string) {
	_, isInc := incompleteByFinishReason(reason)
	if isInc && st.IncompleteFinishReason == "" {
		st.IncompleteFinishReason = reason
	}
	if _, prevInc := incompleteByFinishReason(st.ChoiceFinishReason[choiceIdx]); !prevInc {
		st.ChoiceFinishReason[choiceIdx] = reason
	}
	if st.IncompleteFinishReason != "" {
		st.FinishReason = st.IncompleteFinishReason
	} else {
		st.FinishReason = reason
	}
}

func (st *oaiToResponsesState) hasUnfinishedToolCall() bool {
	for key := range st.FuncArgsBuf {
		if !st.FuncItemDone[key] {
			return true
		}
	}
	return false
}

func (st *oaiToResponsesState) canFinalizeResponse() bool {
	if st.ToolInputError() != nil || st.FinishReason == "" || (len(st.Messages) == 0 && len(st.FuncItemAdded) == 0 && len(st.Reasonings) == 0) {
		return false
	}
	if st.hasUnfinishedToolCall() {
		return false
	}
	return len(st.MsgItemAdded) == 0 && st.ReasoningID == ""
}

// CanFinalizeResponseStream reports whether EOF can safely synthesize the source terminator.
func (st *oaiToResponsesState) CanFinalizeResponseStream() bool {
	return st.ToolInputError() == nil && !st.CompletedEmitted && st.CompletionPending && st.canFinalizeResponse()
}

// FinalizeToolInput rejects a patch-enabled stream lacking its source terminator.
func (st *oaiToResponsesState) FinalizeToolInput() [][]byte {
	if st.ToolInputError() != nil || st.CompletedEmitted {
		return nil
	}
	if st.CanFinalizeResponseStream() {
		return nil
	}
	enabled := false
	if st.ToolIndex != nil {
		for name := range st.ToolIndex.byChat {
			if st.ToolIndex.isApplyPatch(name) {
				enabled = true
				break
			}
		}
	}
	if !enabled {
		return nil
	}
	err := fmt.Errorf("upstream apply_patch stream ended before protocol completion")
	if st.patchHandler != nil {
		var args string
		first := st.NextOutputIx
		soleName, unambiguous := st.ToolIndex.singleCustomName()
		for key, buf := range st.FuncArgsBuf {
			name := st.FuncNames[key]
			if name == "" && unambiguous {
				name = soleName
			}
			if !st.FuncItemDone[key] && st.FuncOutputIx[key] < first && st.ToolIndex.isApplyPatch(name) {
				first = st.FuncOutputIx[key]
				args = buf.String()
			}
		}
		st.patchHandler.Reject(err, args)
	}
	st.SetToolInputError(err)
	st.Seq++
	return [][]byte{emitRespEvent("response.failed", translatorcommon.ApplyPatchFailure(st.ResponseID, st.Seq))}
}

func collectOpenAIObjectReasoningTexts(obj ojson.Result) []string {
	for _, path := range []string{"reasoning_content", "reasoning", "reasoning_details"} {
		if texts := collectOpenAIReasoningTexts(obj.Get(path)); len(texts) > 0 {
			return texts
		}
	}
	return nil
}

func extractOpenAIContentPartThinkingText(part ojson.Result) string {
	for _, field := range []string{"thinking", "reasoning", "reasoning_content", "text"} {
		if texts := collectOpenAIReasoningTexts(part.Get(field)); len(texts) > 0 {
			return strings.Join(texts, "")
		}
	}
	return ""
}

func collectOpenAIReasoningTexts(node ojson.Result) []string {
	var texts []string

	if node.IsArray() {
		node.ForEach(func(_, value ojson.Result) bool {
			texts = append(texts, collectOpenAIReasoningTexts(value)...)
			return true
		})
		return texts
	}

	switch node.Type {
	case ojson.String:
		if text := node.String(); text != "" {
			texts = append(texts, text)
		}
	case ojson.JSON:
		if text := node.Get("text"); text.Type == ojson.String && text.String() != "" {
			texts = append(texts, text.String())
		} else {
			for _, part := range node.Get("content").Array() {
				if part.Get("type").String() == "reasoning_text" {
					texts = append(texts, collectOpenAIReasoningTexts(part)...)
				}
			}
		}
	}

	return texts
}

func forEachOpenAIContentSegment(content ojson.Result, emit func(isReasoning bool, text string)) {
	if content.IsArray() {
		content.ForEach(func(_, part ojson.Result) bool {
			if part.Type == ojson.String {
				emit(false, part.String())
				return true
			}
			switch part.Get("type").String() {
			case "thinking", "reasoning", "thought", "reasoning.text", "reasoning_text":
				emit(true, extractOpenAIContentPartThinkingText(part))
			case "text", "output_text":
				if text := part.Get("text"); text.Type == ojson.String {
					emit(false, text.String())
				}
			case "refusal":
				text := part.Get("refusal")
				if text.Type != ojson.String || text.String() == "" {
					text = part.Get("text")
				}
				if text.Type == ojson.String {
					emit(false, text.String())
				}
			}
			return true
		})
		return
	}
	if content.Type == ojson.String {
		emit(false, content.String())
	}
}

func extractOpenAIMessageContent(content ojson.Result) (string, string) {
	var reasoningBuilder strings.Builder
	var textBuilder strings.Builder
	forEachOpenAIContentSegment(content, func(isReasoning bool, text string) {
		if isReasoning {
			reasoningBuilder.WriteString(text)
		} else {
			textBuilder.WriteString(text)
		}
	})
	return reasoningBuilder.String(), textBuilder.String()
}
