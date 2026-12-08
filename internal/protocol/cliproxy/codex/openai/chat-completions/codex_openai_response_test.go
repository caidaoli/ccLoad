package chat_completions

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func assertOpenAITerminalChunks(t *testing.T, chunks [][]byte) []byte {
	t.Helper()
	if len(chunks) != 2 {
		t.Fatalf("expected terminal payload and [DONE], got %d chunks", len(chunks))
	}
	if got := string(chunks[1]); got != "[DONE]" {
		t.Fatalf("terminal chunk = %q, want [DONE]", got)
	}
	return chunks[0]
}

func TestConvertCodexResponseToOpenAI_StreamIncludesCachedTokens(t *testing.T) {
	ctx := context.Background()
	var param any

	created := []byte(`data: {"type":"response.created","response":{"id":"resp_1","created_at":1700000000,"model":"gpt-5.2-codex"}}`)
	if out := ConvertCodexResponseToOpenAI(ctx, "gpt-5.2-codex", nil, nil, created, &param); len(out) != 0 {
		t.Fatalf("response.created should not emit chunks, got %d", len(out))
	}

	completed := []byte(`data: {"type":"response.completed","response":{"id":"resp_1","created_at":1700000000,"model":"gpt-5.2-codex","status":"completed","usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120,"input_tokens_details":{"cached_tokens":64},"output_tokens_details":{"reasoning_tokens":7}}}}`)
	out := ConvertCodexResponseToOpenAI(ctx, "gpt-5.2-codex", nil, nil, completed, &param)
	chunk := ojson.ParseBytes(assertOpenAITerminalChunks(t, out))
	if got := chunk.Get("usage.prompt_tokens_details.cached_tokens").Int(); got != 64 {
		t.Fatalf("cached_tokens mismatch: got %d, want %d", got, 64)
	}
	if got := chunk.Get("usage.completion_tokens_details.reasoning_tokens").Int(); got != 7 {
		t.Fatalf("reasoning_tokens mismatch: got %d, want %d", got, 7)
	}
}

func TestConvertCodexResponseToOpenAINonStreamIncludesCachedTokens(t *testing.T) {
	raw := []byte(`{"type":"response.completed","response":{"id":"resp_2","created_at":1700000001,"model":"gpt-5.2-codex","status":"completed","usage":{"input_tokens":88,"output_tokens":12,"total_tokens":100,"input_tokens_details":{"cached_tokens":33}},"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}}`)

	out := ConvertCodexResponseToOpenAINonStream(context.Background(), "gpt-5.2-codex", nil, nil, raw, nil)
	if len(out) == 0 {
		t.Fatalf("expected non-empty response")
	}

	resp := ojson.ParseBytes(out)
	if got := resp.Get("usage.prompt_tokens_details.cached_tokens").Int(); got != 33 {
		t.Fatalf("cached_tokens mismatch: got %d, want %d", got, 33)
	}
}

func TestConvertCodexResponseToOpenAI_IncompleteTerminal(t *testing.T) {
	ctx := context.Background()
	terminal := []byte(`{"type":"response.incomplete","response":{"id":"resp_1","model":"gpt-5.5","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`)

	var param any
	streamOut := ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, append([]byte("data: "), terminal...), &param)
	streamPayload := assertOpenAITerminalChunks(t, streamOut)
	if got := ojson.GetBytes(streamPayload, "choices.0.finish_reason").String(); got != "length" {
		t.Fatalf("stream finish_reason = %q, want length; payload=%s", got, streamPayload)
	}
	if got := ojson.GetBytes(streamPayload, "choices.0.native_finish_reason").String(); got != "max_output_tokens" {
		t.Fatalf("stream native_finish_reason = %q, want max_output_tokens; payload=%s", got, streamPayload)
	}

	var toolParam any
	_ = ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, []byte(`data: {"type":"response.output_item.added","item":{"type":"function_call","call_id":"call_1","name":"lookup"}}`), &toolParam)
	toolStreamOut := ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, append([]byte("data: "), terminal...), &toolParam)
	toolStreamPayload := assertOpenAITerminalChunks(t, toolStreamOut)
	if got := ojson.GetBytes(toolStreamPayload, "choices.0.finish_reason").String(); got != "length" {
		t.Fatalf("tool stream finish_reason = %q, want length; payload=%s", got, toolStreamPayload)
	}

	nonStreamOut := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.5", nil, nil, terminal, nil)
	if got := ojson.GetBytes(nonStreamOut, "choices.0.finish_reason").String(); got != "length" {
		t.Fatalf("non-stream finish_reason = %q, want length; payload=%s", got, nonStreamOut)
	}
}

func TestConvertCodexResponseToOpenAI_StreamSetsModelFromResponseCreated(t *testing.T) {
	ctx := context.Background()
	var param any

	modelName := "gpt-5.3-codex"

	out := ConvertCodexResponseToOpenAI(ctx, modelName, nil, nil, []byte(`data: {"type":"response.created","response":{"id":"resp_123","created_at":1700000000,"model":"gpt-5.3-codex"}}`), &param)
	if len(out) != 0 {
		t.Fatalf("expected no output for response.created, got %d chunks", len(out))
	}

	out = ConvertCodexResponseToOpenAI(ctx, modelName, nil, nil, []byte(`data: {"type":"response.output_text.delta","delta":"hello"}`), &param)
	if len(out) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(out))
	}

	gotModel := ojson.GetBytes(out[0], "model").String()
	if gotModel != modelName {
		t.Fatalf("expected model %q, got %q", modelName, gotModel)
	}
}

func TestConvertCodexResponseToOpenAI_FirstChunkUsesRequestModelName(t *testing.T) {
	ctx := context.Background()
	var param any

	modelName := "gpt-5.3-codex"

	out := ConvertCodexResponseToOpenAI(ctx, modelName, nil, nil, []byte(`data: {"type":"response.output_text.delta","delta":"hello"}`), &param)
	if len(out) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(out))
	}

	gotModel := ojson.GetBytes(out[0], "model").String()
	if gotModel != modelName {
		t.Fatalf("expected model %q, got %q", modelName, gotModel)
	}
}

func TestConvertCodexResponseToOpenAI_PreservesURLCitations(t *testing.T) {
	t.Run("non-stream", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_citation","model":"gpt-5.5","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"前🙂"},{"type":"output_text","text":"引用","annotations":[{"type":"url_citation","url":"https://example.com","title":"Example","start_index":0,"end_index":2},{"type":"file_citation","file_id":"file_1","index":0}]}]}]}}`)
		out := ConvertCodexResponseToOpenAINonStream(t.Context(), "gpt-5.5", nil, nil, raw, nil)

		if got := ojson.GetBytes(out, "choices.0.message.content").String(); got != "前🙂引用" {
			t.Fatalf("content = %q, want %q; response=%s", got, "前🙂引用", out)
		}
		annotation := ojson.GetBytes(out, "choices.0.message.annotations.0")
		if !annotation.Exists() {
			t.Fatalf("expected message annotation, response=%s", out)
		}
		if got := ojson.GetBytes(out, "choices.0.message.annotations.#").Int(); got != 1 {
			t.Fatalf("annotation count = %d, want 1 after filtering unsupported types; response=%s", got, out)
		}
		if got := annotation.Get("type").String(); got != "url_citation" {
			t.Fatalf("annotation type = %q, want url_citation; response=%s", got, out)
		}
		if got := annotation.Get("url").String(); got != "https://example.com" {
			t.Fatalf("annotation url = %q, want https://example.com; response=%s", got, out)
		}
		if got := annotation.Get("title").String(); got != "Example" {
			t.Fatalf("annotation title = %q, want Example; response=%s", got, out)
		}
		if got := annotation.Get("start_index").Int(); got != 2 {
			t.Fatalf("annotation start_index = %d, want 2; response=%s", got, out)
		}
		if got := annotation.Get("end_index").Int(); got != 4 {
			t.Fatalf("annotation end_index = %d, want 4; response=%s", got, out)
		}
	})

	t.Run("stream", func(t *testing.T) {
		var param any
		if out := ConvertCodexResponseToOpenAI(t.Context(), "gpt-5.5", nil, nil, []byte(`data: {"type":"response.output_text.delta","delta":"前🙂"}`), &param); len(out) != 1 {
			t.Fatalf("expected text delta chunk, got %d", len(out))
		}

		annotationEvent := []byte(`data: {"type":"response.output_text.annotation.added","annotation_index":0,"annotation":{"type":"url_citation","url":"https://example.com","title":"Example","start_index":0,"end_index":1}}`)
		out := ConvertCodexResponseToOpenAI(t.Context(), "gpt-5.5", nil, nil, annotationEvent, &param)
		if len(out) != 1 {
			t.Fatalf("expected citation chunk, got %d", len(out))
		}
		annotation := ojson.GetBytes(out[0], "choices.0.delta.annotations.0")
		if !annotation.Exists() {
			t.Fatalf("expected delta annotation, chunk=%s", out[0])
		}
		if got := annotation.Get("type").String(); got != "url_citation" {
			t.Fatalf("annotation type = %q, want url_citation; chunk=%s", got, out[0])
		}
		if got := annotation.Get("start_index").Int(); got != 2 {
			t.Fatalf("annotation start_index = %d, want 2; chunk=%s", got, out[0])
		}
		if got := annotation.Get("end_index").Int(); got != 3 {
			t.Fatalf("annotation end_index = %d, want 3; chunk=%s", got, out[0])
		}

		if out = ConvertCodexResponseToOpenAI(t.Context(), "gpt-5.5", nil, nil, []byte(`data: {"type":"response.output_text.delta","delta":"引用"}`), &param); len(out) != 1 {
			t.Fatalf("expected second text delta chunk, got %d", len(out))
		}
		updatedAnnotationEvent := []byte(`data: {"type":"response.output_text.annotation.added","annotation_index":0,"annotation":{"type":"url_citation","url":"https://example.com","title":"Example","start_index":0,"end_index":2}}`)
		if out = ConvertCodexResponseToOpenAI(t.Context(), "gpt-5.5", nil, nil, updatedAnnotationEvent, &param); len(out) != 0 {
			t.Fatalf("expected duplicate citation to be suppressed after more text, got %d chunks", len(out))
		}
	})

	t.Run("stream completion annotation", func(t *testing.T) {
		var param any
		for _, delta := range []string{"前🙂", "引用"} {
			if out := ConvertCodexResponseToOpenAI(t.Context(), "gpt-5.5", nil, nil, []byte(`data: {"type":"response.output_text.delta","delta":`+string(mustJSONMarshal(t, delta))+`}`), &param); len(out) != 1 {
				t.Fatalf("expected text delta chunk, got %d", len(out))
			}
		}

		doneEvent := []byte(`data: {"type":"response.output_text.done","text":"前🙂引用","annotations":[{"type":"url_citation","url":"https://example.com","title":"Example","start_index":0,"end_index":2}]}`)
		out := ConvertCodexResponseToOpenAI(t.Context(), "gpt-5.5", nil, nil, doneEvent, &param)
		if len(out) != 1 {
			t.Fatalf("expected citation completion chunk, got %d", len(out))
		}
		annotation := ojson.GetBytes(out[0], "choices.0.delta.annotations.0")
		if got := annotation.Get("start_index").Int(); got != 4 {
			t.Fatalf("annotation start_index = %d, want 4; chunk=%s", got, out[0])
		}
		if got := annotation.Get("end_index").Int(); got != 6 {
			t.Fatalf("annotation end_index = %d, want 6; chunk=%s", got, out[0])
		}

		contentPartDoneEvent := []byte(`data: {"type":"response.content_part.done","part":{"type":"output_text","text":"前🙂引用","annotations":[{"type":"url_citation","url":"https://other.example","title":"Other","start_index":0,"end_index":1}]}}`)
		out = ConvertCodexResponseToOpenAI(t.Context(), "gpt-5.5", nil, nil, contentPartDoneEvent, &param)
		if len(out) != 1 || ojson.GetBytes(out[0], "choices.0.delta.annotations.0.url").String() != "https://other.example" {
			t.Fatalf("expected content-part citation chunk, got %d: %s", len(out), out)
		}
		if got := ojson.GetBytes(out[0], "choices.0.delta.annotations.0.start_index").Int(); got != 4 {
			t.Fatalf("content-part annotation start_index = %d, want 4; chunk=%s", got, out[0])
		}

		itemDoneEvent := []byte(`data: {"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":"前🙂引用","annotations":[{"type":"url_citation","url":"https://example.com","title":"Example","start_index":0,"end_index":2}]}]}}`)
		if out = ConvertCodexResponseToOpenAI(t.Context(), "gpt-5.5", nil, nil, itemDoneEvent, &param); len(out) != 0 {
			t.Fatalf("expected duplicate completion citation to be suppressed, got %d chunks", len(out))
		}
	})
}

func TestConvertCodexResponseToOpenAI_ToolCallChunkOmitsNullContentFields(t *testing.T) {
	ctx := context.Background()
	var param any

	out := ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, []byte(`data: {"type":"response.output_item.added","item":{"type":"function_call","call_id":"call_123","name":"websearch"}}`), &param)
	if len(out) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(out))
	}

	if ojson.GetBytes(out[0], "choices.0.delta.content").Exists() {
		t.Fatalf("expected content to be omitted, got %s", string(out[0]))
	}
	if ojson.GetBytes(out[0], "choices.0.delta.reasoning_content").Exists() {
		t.Fatalf("expected reasoning_content to be omitted, got %s", string(out[0]))
	}
	if !ojson.GetBytes(out[0], "choices.0.delta.tool_calls").Exists() {
		t.Fatalf("expected tool_calls to exist, got %s", string(out[0]))
	}
}

func TestConvertCodexResponseToOpenAI_ToolCallArgumentsDeltaOmitsNullContentFields(t *testing.T) {
	ctx := context.Background()
	var param any

	out := ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, []byte(`data: {"type":"response.output_item.added","item":{"type":"function_call","call_id":"call_123","name":"websearch"}}`), &param)
	if len(out) != 1 {
		t.Fatalf("expected tool call announcement chunk, got %d", len(out))
	}

	out = ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, []byte(`data: {"type":"response.function_call_arguments.delta","delta":"{\"query\":\"OpenAI\"}"}`), &param)
	if len(out) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(out))
	}

	if ojson.GetBytes(out[0], "choices.0.delta.content").Exists() {
		t.Fatalf("expected content to be omitted, got %s", string(out[0]))
	}
	if ojson.GetBytes(out[0], "choices.0.delta.reasoning_content").Exists() {
		t.Fatalf("expected reasoning_content to be omitted, got %s", string(out[0]))
	}
	if !ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0.function.arguments").Exists() {
		t.Fatalf("expected tool call arguments delta to exist, got %s", string(out[0]))
	}
}

func TestConvertCodexResponseToOpenAI_CustomToolCallStreamDeltas(t *testing.T) {
	ctx := context.Background()
	var param any
	send := func(event string) [][]byte {
		return ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, []byte("data: "+event), &param)
	}

	out := send(`{"type":"response.output_item.added","item":{"type":"custom_tool_call","call_id":"call_apply","name":"ApplyPatch","input":"unexpected input"}}`)
	if len(out) != 1 {
		t.Fatalf("expected 1 announcement chunk, got %d", len(out))
	}
	toolCall := ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0")
	if got := toolCall.Get("index").Int(); got != 0 {
		t.Fatalf("expected tool index 0, got %d; chunk=%s", got, out[0])
	}
	if got := toolCall.Get("id").String(); got != "call_apply" {
		t.Fatalf("expected call id call_apply, got %q; chunk=%s", got, out[0])
	}
	if got := toolCall.Get("function.name").String(); got != "ApplyPatch" {
		t.Fatalf("expected tool name ApplyPatch, got %q; chunk=%s", got, out[0])
	}
	if args := toolCall.Get("function.arguments"); !args.Exists() || args.String() != "" {
		t.Fatalf("expected empty announced arguments, got %s; chunk=%s", args.Raw, out[0])
	}

	for _, delta := range []string{"*** Begin Patch\n", "*** End Patch"} {
		out = send(`{"type":"response.custom_tool_call_input.delta","delta":` + string(mustJSONMarshal(t, delta)) + `}`)
		if len(out) != 1 {
			t.Fatalf("expected 1 arguments delta chunk, got %d", len(out))
		}
		if got := ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0.function.arguments").String(); got != delta {
			t.Fatalf("expected arguments delta %q, got %q; chunk=%s", delta, got, out[0])
		}
	}

	fullInput := "*** Begin Patch\n*** End Patch"
	out = send(`{"type":"response.custom_tool_call_input.done","input":` + string(mustJSONMarshal(t, fullInput)) + `}`)
	if len(out) != 0 {
		t.Fatalf("expected custom input done to be suppressed after deltas, got %d chunks", len(out))
	}
	out = send(`{"type":"response.output_item.done","item":{"type":"custom_tool_call","call_id":"call_apply","name":"ApplyPatch","input":` + string(mustJSONMarshal(t, fullInput)) + `}}`)
	if len(out) != 0 {
		t.Fatalf("expected output item done to be suppressed after deltas, got %d chunks", len(out))
	}

	out = send(`{"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
	completion := assertOpenAITerminalChunks(t, out)
	if got := ojson.GetBytes(completion, "choices.0.finish_reason").String(); got != "tool_calls" {
		t.Fatalf("expected finish reason tool_calls, got %q; chunk=%s", got, completion)
	}
}

func TestConvertCodexResponseToOpenAI_EmptyCustomToolDeltaUsesDoneFallback(t *testing.T) {
	ctx := context.Background()
	var param any

	_ = ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, []byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"ctc_1","type":"custom_tool_call","call_id":"call_apply","name":"ApplyPatch","input":""}}`), &param)
	out := ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, []byte(`data: {"type":"response.custom_tool_call_input.delta","item_id":"ctc_1","output_index":0,"delta":""}`), &param)
	if len(out) != 0 {
		t.Fatalf("expected empty delta to be suppressed, got %d chunks", len(out))
	}

	out = ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, []byte(`data: {"type":"response.custom_tool_call_input.done","item_id":"ctc_1","output_index":0,"input":"full patch"}`), &param)
	if len(out) != 1 {
		t.Fatalf("expected 1 done fallback chunk, got %d", len(out))
	}
	if got := ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0.function.arguments").String(); got != "full patch" {
		t.Fatalf("expected full patch arguments, got %q; chunk=%s", got, out[0])
	}
}

func TestConvertCodexResponseToOpenAI_InterleavedToolCallsKeepStateByItem(t *testing.T) {
	ctx := context.Background()
	var param any
	send := func(event string) [][]byte {
		return ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, []byte("data: "+event), &param)
	}

	out := send(`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_lookup","name":"lookup","arguments":""}}`)
	if got := ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0.index").Int(); got != 0 {
		t.Fatalf("expected function call index 0, got %d; chunk=%s", got, out[0])
	}
	out = send(`{"type":"response.output_item.added","output_index":1,"item":{"id":"ctc_2","type":"custom_tool_call","call_id":"call_apply","name":"ApplyPatch","input":""}}`)
	if got := ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0.index").Int(); got != 1 {
		t.Fatalf("expected custom call index 1, got %d; chunk=%s", got, out[0])
	}

	out = send(`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"query\":"}`)
	if got := ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0.index").Int(); got != 0 {
		t.Fatalf("expected interleaved function delta index 0, got %d; chunk=%s", got, out[0])
	}
	out = send(`{"type":"response.custom_tool_call_input.delta","output_index":1,"delta":""}`)
	if len(out) != 0 {
		t.Fatalf("expected empty custom delta to be suppressed, got %d chunks", len(out))
	}
	out = send(`{"type":"response.custom_tool_call_input.done","output_index":1,"input":"patch"}`)
	if len(out) != 1 {
		t.Fatalf("expected custom done fallback, got %d chunks", len(out))
	}
	if got := ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0.index").Int(); got != 1 {
		t.Fatalf("expected output-index-routed custom fallback index 1, got %d; chunk=%s", got, out[0])
	}
	if got := ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0.function.arguments").String(); got != "patch" {
		t.Fatalf("expected custom fallback arguments patch, got %q; chunk=%s", got, out[0])
	}

	for _, event := range []string{
		`{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":0,"arguments":"{\"query\":\"test\"}"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_lookup","name":"lookup","arguments":"{\"query\":\"test\"}"}}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"id":"ctc_2","type":"custom_tool_call","call_id":"call_apply","name":"ApplyPatch","input":"patch"}}`,
	} {
		if out = send(event); len(out) != 0 {
			t.Fatalf("expected terminal tool event to avoid duplicate output, got %d chunks for %s", len(out), event)
		}
	}
}

func TestConvertCodexResponseToOpenAI_CustomToolCallInputDoneFallback(t *testing.T) {
	ctx := context.Background()
	var param any

	_ = ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, []byte(`data: {"type":"response.output_item.added","item":{"type":"custom_tool_call","call_id":"call_apply","name":"ApplyPatch","input":""}}`), &param)
	out := ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, []byte(`data: {"type":"response.custom_tool_call_input.done","input":"full patch"}`), &param)
	if len(out) != 1 {
		t.Fatalf("expected 1 fallback arguments chunk, got %d", len(out))
	}
	if got := ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0.function.arguments").String(); got != "full patch" {
		t.Fatalf("expected full patch arguments, got %q; chunk=%s", got, out[0])
	}

	out = ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, []byte(`data: {"type":"response.output_item.done","item":{"type":"custom_tool_call","call_id":"call_apply","name":"ApplyPatch","input":"full patch"}}`), &param)
	if len(out) != 0 {
		t.Fatalf("expected output item done to be suppressed after input done fallback, got %d chunks", len(out))
	}
}

func TestConvertCodexResponseToOpenAI_ToolCallOutputItemDoneFallbacks(t *testing.T) {
	t.Run("announced custom call emits arguments only", func(t *testing.T) {
		ctx := context.Background()
		var param any

		_ = ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, []byte(`data: {"type":"response.output_item.added","item":{"type":"custom_tool_call","call_id":"call_first","name":"ApplyPatch","input":""}}`), &param)
		out := ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, []byte(`data: {"type":"response.output_item.done","item":{"type":"custom_tool_call","call_id":"call_first","name":"ApplyPatch","input":"first patch"}}`), &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 fallback arguments chunk, got %d", len(out))
		}
		toolCall := ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0")
		if got := toolCall.Get("index").Int(); got != 0 {
			t.Fatalf("expected tool index 0, got %d; chunk=%s", got, out[0])
		}
		if toolCall.Get("id").Exists() || toolCall.Get("function.name").Exists() {
			t.Fatalf("expected arguments-only fallback, got %s", toolCall.Raw)
		}
		if got := toolCall.Get("function.arguments").String(); got != "first patch" {
			t.Fatalf("expected first patch arguments, got %q; chunk=%s", got, out[0])
		}

		_ = ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, []byte(`data: {"type":"response.output_item.added","item":{"type":"custom_tool_call","call_id":"call_second","name":"ApplyPatch","input":""}}`), &param)
		out = ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, []byte(`data: {"type":"response.output_item.done","item":{"type":"custom_tool_call","call_id":"call_second","name":"ApplyPatch","input":"second patch"}}`), &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 second fallback arguments chunk, got %d", len(out))
		}
		if got := ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0.index").Int(); got != 1 {
			t.Fatalf("expected second tool index 1, got %d; chunk=%s", got, out[0])
		}
	})

	t.Run("unannounced custom call emits complete call", func(t *testing.T) {
		ctx := context.Background()
		var param any
		out := ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, []byte(`data: {"type":"response.output_item.done","item":{"type":"custom_tool_call","call_id":"call_apply","name":"ApplyPatch","input":"full patch"}}`), &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 complete fallback chunk, got %d", len(out))
		}
		toolCall := ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0")
		if got := toolCall.Get("id").String(); got != "call_apply" {
			t.Fatalf("expected call id call_apply, got %q; chunk=%s", got, out[0])
		}
		if got := toolCall.Get("function.name").String(); got != "ApplyPatch" {
			t.Fatalf("expected tool name ApplyPatch, got %q; chunk=%s", got, out[0])
		}
		if got := toolCall.Get("function.arguments").String(); got != "full patch" {
			t.Fatalf("expected full patch arguments, got %q; chunk=%s", got, out[0])
		}
	})

	t.Run("announced function call still falls back", func(t *testing.T) {
		ctx := context.Background()
		var param any

		_ = ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, []byte(`data: {"type":"response.output_item.added","item":{"type":"function_call","call_id":"call_lookup","name":"lookup","arguments":""}}`), &param)
		out := ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", nil, nil, []byte(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_lookup","name":"lookup","arguments":"{\"query\":\"test\"}"}}`), &param)
		if len(out) != 1 {
			t.Fatalf("expected 1 function arguments fallback chunk, got %d", len(out))
		}
		if got := ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0.function.arguments").String(); got != `{"query":"test"}` {
			t.Fatalf("expected function arguments fallback, got %q; chunk=%s", got, out[0])
		}
	})
}

func TestConvertCodexResponseToOpenAI_ToolCallStateFallsBackFromUnknownItemID(t *testing.T) {
	ctx := context.Background()
	var param any

	added := ConvertCodexResponseToOpenAI(
		ctx,
		"gpt-5.6-terra",
		nil,
		nil,
		[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"TaskCreate","arguments":""}}`),
		&param,
	)
	if len(added) != 1 {
		t.Fatalf("added chunks = %d, want 1", len(added))
	}

	done := ConvertCodexResponseToOpenAI(
		ctx,
		"gpt-5.6-terra",
		nil,
		nil,
		[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"TaskCreate","arguments":"{\"subject\":\"test\"}"}}`),
		&param,
	)
	if len(done) != 1 {
		t.Fatalf("done chunks = %d, want 1", len(done))
	}

	addedName := ojson.GetBytes(added[0], "choices.0.delta.tool_calls.0.function.name").String()
	doneName := ojson.GetBytes(done[0], "choices.0.delta.tool_calls.0.function.name").String()
	if got := addedName + doneName; got != "TaskCreate" {
		t.Fatalf("assembled tool name = %q, want %q", got, "TaskCreate")
	}

	toolCall := ojson.GetBytes(done[0], "choices.0.delta.tool_calls.0")
	if toolCall.Get("id").Exists() || toolCall.Get("function.name").Exists() {
		t.Fatalf("done chunk repeated tool identity: %s", toolCall.Raw)
	}
	if got := toolCall.Get("index").Int(); got != 0 {
		t.Fatalf("done tool index = %d, want 0", got)
	}
	if got := toolCall.Get("function.arguments").String(); got != `{"subject":"test"}` {
		t.Fatalf("done arguments = %q", got)
	}
}

func TestConvertCodexResponseToOpenAINonStream_CustomToolCall(t *testing.T) {
	ctx := context.Background()
	raw := []byte(`{"type":"response.completed","response":{"id":"resp_123","created_at":1700000000,"model":"gpt-5.5","status":"completed","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2},"output":[{"type":"custom_tool_call","call_id":"call_apply","name":"ApplyPatch","input":"full patch"}]}}`)

	out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.5", nil, nil, raw, nil)
	toolCall := ojson.GetBytes(out, "choices.0.message.tool_calls.0")
	if got := toolCall.Get("id").String(); got != "call_apply" {
		t.Fatalf("expected call id call_apply, got %q; response=%s", got, out)
	}
	if got := toolCall.Get("function.name").String(); got != "ApplyPatch" {
		t.Fatalf("expected tool name ApplyPatch, got %q; response=%s", got, out)
	}
	if got := toolCall.Get("function.arguments").String(); got != "full patch" {
		t.Fatalf("expected full patch arguments, got %q; response=%s", got, out)
	}
	if got := ojson.GetBytes(out, "choices.0.finish_reason").String(); got != "tool_calls" {
		t.Fatalf("expected finish reason tool_calls, got %q; response=%s", got, out)
	}
}

func TestConvertCodexResponseToOpenAI_StreamPartialImageEmitsDeltaImages(t *testing.T) {
	ctx := context.Background()
	var param any

	chunk := []byte(`data: {"type":"response.image_generation_call.partial_image","item_id":"ig_123","output_format":"png","partial_image_b64":"aGVsbG8=","partial_image_index":0}`)

	out := ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, chunk, &param)
	if len(out) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(out))
	}

	gotURL := ojson.GetBytes(out[0], "choices.0.delta.images.0.image_url.url").String()
	if gotURL != "data:image/png;base64,aGVsbG8=" {
		t.Fatalf("expected image url %q, got %q; chunk=%s", "data:image/png;base64,aGVsbG8=", gotURL, string(out[0]))
	}

	out = ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, chunk, &param)
	if len(out) != 0 {
		t.Fatalf("expected duplicate image chunk to be suppressed, got %d", len(out))
	}
}

func TestConvertCodexResponseToOpenAI_StreamImageGenerationCallDoneEmitsDeltaImages(t *testing.T) {
	ctx := context.Background()
	var param any

	out := ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, []byte(`data: {"type":"response.image_generation_call.partial_image","item_id":"ig_123","output_format":"png","partial_image_b64":"aGVsbG8=","partial_image_index":0}`), &param)
	if len(out) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(out))
	}

	out = ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, []byte(`data: {"type":"response.output_item.done","item":{"id":"ig_123","type":"image_generation_call","output_format":"png","result":"aGVsbG8="}}`), &param)
	if len(out) != 0 {
		t.Fatalf("expected output_item.done to be suppressed when identical to last partial image, got %d", len(out))
	}

	out = ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, []byte(`data: {"type":"response.output_item.done","item":{"id":"ig_123","type":"image_generation_call","output_format":"jpeg","result":"Ymll"}}`), &param)
	if len(out) != 1 {
		t.Fatalf("expected 1 chunk, got %d", len(out))
	}

	gotURL := ojson.GetBytes(out[0], "choices.0.delta.images.0.image_url.url").String()
	if gotURL != "data:image/jpeg;base64,Ymll" {
		t.Fatalf("expected image url %q, got %q; chunk=%s", "data:image/jpeg;base64,Ymll", gotURL, string(out[0]))
	}
}

func TestConvertCodexResponseToOpenAI_NonStreamImageGenerationCallAddsMessageImages(t *testing.T) {
	ctx := context.Background()

	raw := []byte(`{"type":"response.completed","response":{"id":"resp_123","created_at":1700000000,"model":"gpt-5.4","status":"completed","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2},"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]},{"type":"image_generation_call","output_format":"png","result":"aGVsbG8="}]}}`)
	out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, raw, nil)

	gotURL := ojson.GetBytes(out, "choices.0.message.images.0.image_url.url").String()
	if gotURL != "data:image/png;base64,aGVsbG8=" {
		t.Fatalf("expected image url %q, got %q; chunk=%s", "data:image/png;base64,aGVsbG8=", gotURL, string(out))
	}
}

func TestConvertCodexResponseToOpenAI_StreamForwardsCacheWriteTokens(t *testing.T) {
	ctx := context.Background()
	var param any

	// Seed response.created so response.completed can reuse response metadata.
	_ = ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, []byte(`data: {"type":"response.created","response":{"id":"resp_123","created_at":1700000000,"model":"gpt-5.4"}}`), &param)

	chunk := []byte(`data: {"type":"response.completed","response":{"id":"resp_123","created_at":1700000000,"model":"gpt-5.4","usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120,"input_tokens_details":{"cached_tokens":30,"cache_write_tokens":40},"output_tokens_details":{"reasoning_tokens":5}}}}`)
	out := ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, chunk, &param)
	assertUsageMapping(t, assertOpenAITerminalChunks(t, out), 40, true)
}

func TestConvertCodexResponseToOpenAI_StreamOmitsMissingCacheWriteTokens(t *testing.T) {
	ctx := context.Background()
	var param any

	_ = ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, []byte(`data: {"type":"response.created","response":{"id":"resp_123","created_at":1700000000,"model":"gpt-5.4"}}`), &param)

	chunk := []byte(`data: {"type":"response.completed","response":{"id":"resp_123","created_at":1700000000,"model":"gpt-5.4","usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120,"input_tokens_details":{"cached_tokens":30},"output_tokens_details":{"reasoning_tokens":5}}}}`)
	out := ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, chunk, &param)
	assertUsageMapping(t, assertOpenAITerminalChunks(t, out), 0, false)
}

func TestConvertCodexResponseToOpenAI_StreamPreservesExplicitZeroCacheWriteTokens(t *testing.T) {
	ctx := context.Background()
	var param any

	_ = ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, []byte(`data: {"type":"response.created","response":{"id":"resp_123","created_at":1700000000,"model":"gpt-5.4"}}`), &param)

	chunk := []byte(`data: {"type":"response.completed","response":{"id":"resp_123","created_at":1700000000,"model":"gpt-5.4","usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120,"input_tokens_details":{"cached_tokens":30,"cache_write_tokens":0},"output_tokens_details":{"reasoning_tokens":5}}}}`)
	out := ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, chunk, &param)
	assertUsageMapping(t, assertOpenAITerminalChunks(t, out), 0, true)
}

func TestConvertCodexResponseToOpenAI_NonStreamForwardsCacheWriteTokens(t *testing.T) {
	ctx := context.Background()
	raw := []byte(`{"type":"response.completed","response":{"id":"resp_123","created_at":1700000000,"model":"gpt-5.4","status":"completed","usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120,"input_tokens_details":{"cached_tokens":30,"cache_write_tokens":40},"output_tokens_details":{"reasoning_tokens":5}},"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}}`)
	out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, raw, nil)
	assertUsageMapping(t, out, 40, true)
}

func TestConvertCodexResponseToOpenAI_NonStreamOmitsMissingCacheWriteTokens(t *testing.T) {
	ctx := context.Background()
	raw := []byte(`{"type":"response.completed","response":{"id":"resp_123","created_at":1700000000,"model":"gpt-5.4","status":"completed","usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120,"input_tokens_details":{"cached_tokens":30},"output_tokens_details":{"reasoning_tokens":5}},"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}}`)
	out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, raw, nil)
	assertUsageMapping(t, out, 0, false)
}

func TestConvertCodexResponseToOpenAI_NonStreamPreservesExplicitZeroCacheWriteTokens(t *testing.T) {
	ctx := context.Background()
	raw := []byte(`{"type":"response.completed","response":{"id":"resp_123","created_at":1700000000,"model":"gpt-5.4","status":"completed","usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120,"input_tokens_details":{"cached_tokens":30,"cache_write_tokens":0},"output_tokens_details":{"reasoning_tokens":5}},"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}}`)
	out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, raw, nil)
	assertUsageMapping(t, out, 0, true)
}

func mustJSONMarshal(t *testing.T, value any) []byte {
	t.Helper()
	data, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		t.Fatalf("failed to marshal test JSON: %v", errMarshal)
	}
	return data
}

func assertUsageMapping(t *testing.T, payload []byte, wantCachedCreation int64, expectCachedCreation bool) {
	t.Helper()

	if got := ojson.GetBytes(payload, "usage.prompt_tokens").Int(); got != 100 {
		t.Fatalf("expected prompt_tokens=100, got %d; payload=%s", got, string(payload))
	}
	if got := ojson.GetBytes(payload, "usage.completion_tokens").Int(); got != 20 {
		t.Fatalf("expected completion_tokens=20, got %d; payload=%s", got, string(payload))
	}
	if got := ojson.GetBytes(payload, "usage.total_tokens").Int(); got != 120 {
		t.Fatalf("expected total_tokens=120, got %d; payload=%s", got, string(payload))
	}
	if got := ojson.GetBytes(payload, "usage.prompt_tokens_details.cached_tokens").Int(); got != 30 {
		t.Fatalf("expected cached_tokens=30, got %d; payload=%s", got, string(payload))
	}
	if got := ojson.GetBytes(payload, "usage.completion_tokens_details.reasoning_tokens").Int(); got != 5 {
		t.Fatalf("expected reasoning_tokens=5, got %d; payload=%s", got, string(payload))
	}

	gotCachedCreation := ojson.GetBytes(payload, "usage.prompt_tokens_details.cached_creation_tokens")
	gotCacheWrite := ojson.GetBytes(payload, "usage.prompt_tokens_details.cache_write_tokens")
	if expectCachedCreation {
		if !gotCachedCreation.Exists() {
			t.Fatalf("expected cached_creation_tokens to exist, payload=%s", string(payload))
		}
		if gotCachedCreation.Int() != wantCachedCreation {
			t.Fatalf("expected cached_creation_tokens=%d, got %d; payload=%s", wantCachedCreation, gotCachedCreation.Int(), string(payload))
		}
		if !gotCacheWrite.Exists() {
			t.Fatalf("expected cache_write_tokens to exist, payload=%s", string(payload))
		}
		if gotCacheWrite.Int() != wantCachedCreation {
			t.Fatalf("expected cache_write_tokens=%d, got %d; payload=%s", wantCachedCreation, gotCacheWrite.Int(), string(payload))
		}
	} else if gotCachedCreation.Exists() || gotCacheWrite.Exists() {
		t.Fatalf("expected cache creation/write tokens to be omitted, payload=%s", string(payload))
	}
	if legacy := ojson.GetBytes(payload, "usage.cache_creation_input_tokens"); legacy.Exists() {
		t.Fatalf("expected legacy cache_creation_input_tokens to be omitted, payload=%s", string(payload))
	}
}

func TestConvertCodexResponseToOpenAI_NonStreamMultiMessageEmptyTrailingKeepsContent(t *testing.T) {
	ctx := context.Background()
	raw := []byte(`{"type":"response.completed","response":{"id":"resp_1","created_at":1700000000,"model":"gpt-5.5","status":"completed","usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15},"output":[` +
		`{"type":"reasoning","summary":[{"type":"summary_text","text":"thinking"}]},` +
		`{"type":"message","content":[{"type":"output_text","text":"the real answer"}]},` +
		`{"type":"reasoning","summary":[{"type":"summary_text","text":"thinking again"}]},` +
		`{"type":"message","content":[{"type":"output_text","text":""}]}` +
		`]}}`)
	out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.5", nil, nil, raw, nil)

	got := ojson.GetBytes(out, "choices.0.message.content")
	if !got.Exists() || got.Type == ojson.Null {
		t.Fatalf("content was dropped to null by trailing empty message; resp=%s", string(out))
	}
	if got.String() != "the real answer" {
		t.Fatalf("expected content %q, got %q; resp=%s", "the real answer", got.String(), string(out))
	}
}

func TestConvertCodexResponseToOpenAI_StreamReasoningTextDeltaAndDone(t *testing.T) {
	ctx := context.Background()
	var param any

	deltaRaw := []byte(`data: {"type":"response.reasoning_text.delta","delta":"Thinking step 1"}`)
	streamOut := ConvertCodexResponseToOpenAI(ctx, "MiniMax-M3", nil, nil, deltaRaw, &param)
	if len(streamOut) != 1 {
		t.Fatalf("expected 1 streaming chunk for reasoning_text.delta, got %d", len(streamOut))
	}
	if got := ojson.GetBytes(streamOut[0], "choices.0.delta.reasoning_content").String(); got != "Thinking step 1" {
		t.Fatalf("expected reasoning_content %q, got %q; payload=%s", "Thinking step 1", got, streamOut[0])
	}
	if got := ojson.GetBytes(streamOut[0], "choices.0.delta.role").String(); got != "assistant" {
		t.Fatalf("expected role assistant, got %q; payload=%s", got, streamOut[0])
	}

	doneRaw := []byte(`data: {"type":"response.reasoning_text.done","text":"Thinking step 1"}`)
	doneOut := ConvertCodexResponseToOpenAI(ctx, "MiniMax-M3", nil, nil, doneRaw, &param)
	if len(doneOut) != 1 {
		t.Fatalf("expected 1 streaming chunk for reasoning_text.done, got %d", len(doneOut))
	}
	if got := ojson.GetBytes(doneOut[0], "choices.0.delta.reasoning_content").String(); got != "\n\n" {
		t.Fatalf("expected reasoning_content %q, got %q; payload=%s", "\n\n", got, doneOut[0])
	}
}

func TestConvertCodexResponseToOpenAI_NonStreamReasoningTextContent(t *testing.T) {
	ctx := context.Background()
	raw := []byte(`{"type":"response.completed","response":{"id":"resp_1","created_at":1700000000,"model":"MiniMax-M3","status":"completed","usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"output_tokens_details":{"reasoning_tokens":15}},"output":[` +
		`{"type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"Full reasoning from MiniMax"}]},` +
		`{"type":"message","content":[{"type":"output_text","text":"Answer"}]}` +
		`]}}`)
	out := ConvertCodexResponseToOpenAINonStream(ctx, "MiniMax-M3", nil, nil, raw, nil)

	got := ojson.GetBytes(out, "choices.0.message.reasoning_content")
	if !got.Exists() || got.Type == ojson.Null {
		t.Fatalf("expected reasoning_content to exist, got null/missing; payload=%s", string(out))
	}
	if got.String() != "Full reasoning from MiniMax" {
		t.Fatalf("expected reasoning_content %q, got %q; payload=%s", "Full reasoning from MiniMax", got.String(), string(out))
	}
}

func TestConvertCodexResponseToOpenAI_NonStreamReasoningSummaryAndContent(t *testing.T) {
	ctx := context.Background()
	raw := []byte(`{"type":"response.completed","response":{"id":"resp_1","created_at":1700000000,"model":"MiniMax-M3","status":"completed","usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30,"output_tokens_details":{"reasoning_tokens":15}},"output":[` +
		`{"type":"reasoning","summary":[{"type":"summary_text","text":"Summary part"}],"content":[{"type":"reasoning_text","text":" and Content part"}]},` +
		`{"type":"message","content":[{"type":"output_text","text":"Answer"}]}` +
		`]}}`)
	out := ConvertCodexResponseToOpenAINonStream(ctx, "MiniMax-M3", nil, nil, raw, nil)

	got := ojson.GetBytes(out, "choices.0.message.reasoning_content")
	if !got.Exists() || got.Type == ojson.Null {
		t.Fatalf("expected reasoning_content to exist, got null/missing; payload=%s", string(out))
	}
	// ccLoad uses full reasoning when supplied and falls back to summaries otherwise.
	if got.String() != " and Content part" {
		t.Fatalf("expected reasoning_content %q, got %q; payload=%s", " and Content part", got.String(), string(out))
	}
}

func TestConvertCodexResponseToOpenAI_Issue5543_CacheWriteTokensAndServiceTier(t *testing.T) {
	ctx := context.Background()
	raw := []byte(`{"type":"response.completed","response":{"id":"resp_example","model":"example-model","service_tier":"default","output":[],"usage":{"input_tokens":7378,"output_tokens":6,"total_tokens":7384,"input_tokens_details":{"cached_tokens":7168,"cache_write_tokens":128}}}}`)
	out := ConvertCodexResponseToOpenAINonStream(ctx, "example-model", nil, nil, raw, nil)
	if got := ojson.GetBytes(out, "service_tier").String(); got != "default" {
		t.Fatalf("service_tier=%q, want default; payload=%s", got, out)
	}
	if got := ojson.GetBytes(out, "usage.prompt_tokens_details.cache_write_tokens").Int(); got != 128 {
		t.Fatalf("cache_write_tokens=%d, want 128; payload=%s", got, out)
	}
	var state any
	created := ConvertCodexResponseToOpenAI(ctx, "example-model", nil, nil, []byte(`data: {"type":"response.created","response":{"id":"resp_stream","model":"example-model","service_tier":"priority"}}`), &state)
	if len(created) != 0 {
		t.Fatalf("response.created emitted %d chunks", len(created))
	}
	delta := ConvertCodexResponseToOpenAI(ctx, "example-model", nil, nil, []byte(`data: {"type":"response.output_text.delta","delta":"hello"}`), &state)
	if len(delta) != 1 || ojson.GetBytes(delta[0], "service_tier").String() != "priority" {
		t.Fatalf("service tier was not carried to delta: %s", delta)
	}
}

func TestConvertCodexResponseToOpenAI_RestoresNormalizedToolNames(t *testing.T) {
	ctx := context.Background()
	originalName := "mcp.server:search tool"
	normalizedName := "mcp_server_search_tool"
	originalRequest := []byte(`{
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "` + originalName + `"
				}
			}
		]
	}`)

	// Test non-stream response
	rawNonStream := []byte(`{"type":"response.completed","response":{"id":"resp_1","created_at":1700000000,"model":"gpt-5.6-sol","status":"completed","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2},"output":[{"type":"function_call","call_id":"call_1","name":"` + normalizedName + `","arguments":"{}"}]}}`)
	outNonStream := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.6-sol", originalRequest, nil, rawNonStream, nil)
	gotNameNonStream := ojson.GetBytes(outNonStream, "choices.0.message.tool_calls.0.function.name").String()
	if gotNameNonStream != originalName {
		t.Fatalf("non-stream expected restored name %q, got %q", originalName, gotNameNonStream)
	}

	// Test stream response
	var param any
	rawStreamAdded := []byte(`data: {"type":"response.output_item.added","item":{"type":"function_call","call_id":"call_1","name":"` + normalizedName + `"}}`)
	streamChunks := ConvertCodexResponseToOpenAI(ctx, "gpt-5.6-sol", originalRequest, nil, rawStreamAdded, &param)
	if len(streamChunks) != 1 {
		t.Fatalf("expected 1 stream chunk, got %d", len(streamChunks))
	}
	gotNameStream := ojson.GetBytes(streamChunks[0], "choices.0.delta.tool_calls.0.function.name").String()
	if gotNameStream != originalName {
		t.Fatalf("stream expected restored name %q, got %q", originalName, gotNameStream)
	}
}

// Only the original winning custom patch declaration allows the JSON wrapper.
func TestApplyPatchCustomChatCompletionsWrapper(t *testing.T) {
	for _, toolType := range []string{"custom", "function"} {
		t.Run(toolType, func(t *testing.T) {
			request := []byte(`{"tools":[{"type":"` + toolType + `","name":"apply_patch"}]}`)
			var param any
			var arguments strings.Builder
			send := func(event string) {
				for _, out := range ConvertCodexResponseToOpenAI(t.Context(), "model", request, request, []byte("data: "+event), &param) {
					arguments.WriteString(ojson.GetBytes(out, "choices.0.delta.tool_calls.0.function.arguments").String())
				}
			}
			send(`{"type":"response.output_item.added","output_index":0,"item":{"type":"custom_tool_call","id":"a","call_id":"c","name":"apply_patch","input":""}}`)
			for _, delta := range []string{"*** Begin Patch\n", "+中文😀 \"\n", "*** End Patch\n"} {
				send(`{"type":"response.custom_tool_call_input.delta","item_id":"a","output_index":0,"delta":` + string(mustJSONMarshal(t, delta)) + `}`)
			}
			patch := "*** Begin Patch\n+中文😀 \"\n*** End Patch\n"
			send(`{"type":"response.custom_tool_call_input.done","item_id":"a","output_index":0,"input":` + string(mustJSONMarshal(t, patch)) + `}`)
			send(`{"type":"response.output_item.done","output_index":0,"item":{"type":"custom_tool_call","id":"a","call_id":"c","name":"apply_patch","input":` + string(mustJSONMarshal(t, patch)) + `}}`)
			want := patch
			if toolType == "custom" {
				want = `{"input":` + string(mustJSONMarshal(t, patch)) + `}`
			}
			if arguments.String() != want {
				t.Fatalf("arguments=%q want=%q", arguments.String(), want)
			}
			var nonStream any
			out := ConvertCodexResponseToOpenAINonStream(t.Context(), "model", request, request, []byte(`{"type":"response.completed","response":{"output":[{"type":"custom_tool_call","name":"apply_patch","call_id":"c","input":`+string(mustJSONMarshal(t, patch))+`}]}}`), &nonStream)
			if got := ojson.GetBytes(out, "choices.0.message.tool_calls.0.function.arguments").String(); got != want {
				t.Fatalf("nonstream arguments=%q want=%q", got, want)
			}
		})
	}
}

func TestApplyPatchCustomChatCompletionsDoneFallback(t *testing.T) {
	request := []byte(`{"tools":[{"type":"custom","name":"apply_patch"}]}`)
	for _, added := range []bool{false, true} {
		var param any
		if added {
			_ = ConvertCodexResponseToOpenAI(t.Context(), "m", request, request, []byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"custom_tool_call","id":"a","call_id":"c","name":"apply_patch","input":""}}`), &param)
		}
		out := ConvertCodexResponseToOpenAI(t.Context(), "m", request, request, []byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"custom_tool_call","id":"a","call_id":"c","name":"apply_patch","input":"p"}}`), &param)
		if len(out) != 1 || ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0.function.arguments").String() != `{"input":"p"}` {
			t.Fatalf("fallback: %s", out)
		}
	}
}

// This round trip requires the request converter to unwrap only a winning custom
// patch's normalized function envelope, while explicit custom inputs remain raw.
func TestApplyPatchChatCompletionNativeHistoryRoundTrip(t *testing.T) {
	original := []byte(`{"messages":[{"role":"user","content":"patch"}],"tools":[{"type":"custom","name":"apply_patch"}]}`)
	response := []byte(`{"type":"response.completed","response":{"output":[{"type":"custom_tool_call","call_id":"c","name":"apply_patch","input":"p"}]}}`)
	out := ConvertCodexResponseToOpenAINonStream(t.Context(), "m", original, original, response, nil)
	message := ojson.GetBytes(out, "choices.0.message")
	followup := []byte(`{"messages":[` + message.Raw + `,{"role":"tool","tool_call_id":"c","content":"ok"}],"tools":[{"type":"custom","name":"apply_patch"}]}`)
	request, _ := ConvertOpenAIRequestToCodex("m", followup, true)
	if got := ojson.GetBytes(request, "input.0.input").String(); got != "p" {
		t.Fatalf("normalized function history must restore raw patch before native Codex: got %q, request=%s", got, request)
	}
}

func TestApplyPatchChatResponseOrdinaryFunctionPreference(t *testing.T) {
	original := []byte(`{"tools":[{"type":"custom","name":"apply_patch"},{"type":"function","function":{"name":"apply_patch","parameters":{}}}]}`)
	out := ConvertCodexResponseToOpenAINonStream(t.Context(), "m", original, nil, []byte(`{"type":"response.completed","response":{"output":[{"type":"custom_tool_call","call_id":"c","name":"apply_patch","input":"raw"}]}}`), nil)
	if ojson.GetBytes(out, "choices.0.message.tool_calls.0.function.arguments").String() != "raw" {
		t.Fatalf("ordinary preference stolen: %s", out)
	}
}

func TestApplyPatchCustomChatSnapshotsCompleteStreamedPrefix(t *testing.T) {
	request := []byte(`{"tools":[{"type":"custom","name":"apply_patch"}]}`)
	prefix, input := "prefix\n\"", "prefix\n\"suffix中文😀"
	for _, terminal := range []string{"input.done", "item.done", "response.completed"} {
		t.Run(terminal, func(t *testing.T) {
			var state any
			var arguments strings.Builder
			completions := 0
			send := func(raw string) {
				for _, chunk := range ConvertCodexResponseToOpenAI(t.Context(), "model", request, request, []byte("data: "+raw), &state) {
					if string(chunk) == "[DONE]" {
						continue
					}
					if !ojson.ValidBytes(chunk) {
						t.Fatalf("invalid Chat chunk: %s", chunk)
					}
					arguments.WriteString(ojson.GetBytes(chunk, "choices.0.delta.tool_calls.0.function.arguments").String())
					if ojson.GetBytes(chunk, "choices.0.finish_reason").String() == "tool_calls" {
						completions++
					}
				}
			}
			send(`{"type":"response.output_item.added","output_index":0,"item":{"type":"custom_tool_call","id":"a","call_id":"c","name":"apply_patch","input":""}}`)
			send(`{"type":"response.custom_tool_call_input.delta","item_id":"a","output_index":0,"delta":` + string(mustJSONMarshal(t, prefix)) + `}`)
			item := `{"type":"custom_tool_call","id":"a","call_id":"c","name":"apply_patch","input":` + string(mustJSONMarshal(t, input)) + `}`
			if terminal == "input.done" {
				send(`{"type":"response.custom_tool_call_input.done","item_id":"a","output_index":0,"input":` + string(mustJSONMarshal(t, input)) + `}`)
			}
			if terminal != "response.completed" {
				send(`{"type":"response.output_item.done","output_index":0,"item":` + item + `}`)
			}
			send(`{"type":"response.completed","response":{"id":"r","status":"completed","output":[` + item + `]}}`)
			if !ojson.Valid(arguments.String()) || ojson.Get(arguments.String(), "input").String() != input || completions != 1 {
				t.Fatalf("snapshot lost input suffix or completion: arguments=%q completed=%d", arguments.String(), completions)
			}
			if errInput := state.(interface{ ToolInputError() error }).ToolInputError(); errInput != nil {
				t.Fatal(errInput)
			}
			if late := ConvertCodexResponseToOpenAI(t.Context(), "model", request, nil, []byte(`data: {"type":"response.custom_tool_call_input.done","item_id":"a","input":"different"}`), &state); len(late) != 0 {
				t.Fatalf("sealed stream emitted late data: %q", late)
			}
		})
	}
}

func TestApplyPatchCustomChatRejectsConflictingSnapshotsAndEOF(t *testing.T) {
	request := []byte(`{"tools":[{"type":"custom","name":"apply_patch"}]}`)
	for _, conflict := range []string{"input.done", "item.done", "late input.done", "late item.done", "response.completed", "EOF"} {
		t.Run(conflict, func(t *testing.T) {
			var state any
			send := func(raw string) [][]byte {
				return ConvertCodexResponseToOpenAI(t.Context(), "model", request, request, []byte("data: "+raw), &state)
			}
			send(`{"type":"response.output_item.added","output_index":0,"item":{"type":"custom_tool_call","id":"a","call_id":"c","name":"apply_patch","input":""}}`)
			send(`{"type":"response.custom_tool_call_input.delta","item_id":"a","output_index":0,"delta":"prefix"}`)
			if strings.HasPrefix(conflict, "late ") || conflict == "response.completed" || conflict == "EOF" {
				send(`{"type":"response.custom_tool_call_input.done","item_id":"a","output_index":0,"input":"prefix suffix"}`)
			}
			var rejected [][]byte
			switch conflict {
			case "input.done", "late input.done":
				rejected = send(`{"type":"response.custom_tool_call_input.done","item_id":"a","output_index":0,"input":"different"}`)
			case "item.done", "late item.done":
				rejected = send(`{"type":"response.output_item.done","output_index":0,"item":{"type":"custom_tool_call","id":"a","call_id":"c","name":"apply_patch","input":"different"}}`)
			case "response.completed":
				rejected = send(`{"type":"response.completed","response":{"status":"completed","output":[{"type":"custom_tool_call","id":"a","call_id":"c","name":"apply_patch","input":"different"}]}}`)
			case "EOF":
				rejected = state.(interface{ FinalizeToolInput() [][]byte }).FinalizeToolInput()
			}
			if errInput := state.(interface{ ToolInputError() error }).ToolInputError(); errInput == nil || len(rejected) != 0 {
				t.Fatalf("conflicting or truncated input succeeded: error=%v chunks=%q", errInput, rejected)
			}
			if late := send(`{"type":"response.completed","response":{"status":"completed"}}`); len(late) != 0 {
				t.Fatalf("failed patch emitted successful terminal: %q", late)
			}
		})
	}
}

func TestOpenAIChatNestedCustomToolResponse(t *testing.T) {
	ctx := context.Background()
	original := []byte(`{"tools":[{"type":"custom","custom":{"name":"apply_patch","format":{"type":"text"}}}]}`)
	patch := "*** Begin Patch\n*** End Patch"

	t.Run("stream", func(t *testing.T) {
		var param any
		send := func(event string) [][]byte {
			return ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", original, nil, []byte("data: "+event), &param)
		}
		out := send(`{"type":"response.output_item.added","output_index":0,"item":{"id":"ctc_1","type":"custom_tool_call","call_id":"call_patch","name":"apply_patch","input":""}}`)
		call := ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0")
		if call.Get("type").String() != "custom" || call.Get("id").String() != "call_patch" || call.Get("custom.name").String() != "apply_patch" || call.Get("function").Exists() {
			t.Fatalf("expected native custom tool call announcement, got %s", call.Raw)
		}
		var input strings.Builder
		for _, delta := range []string{"*** Begin Patch\n", "*** End Patch"} {
			out = send(`{"type":"response.custom_tool_call_input.delta","item_id":"ctc_1","output_index":0,"delta":` + string(mustJSONMarshal(t, delta)) + `}`)
			input.WriteString(ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0.custom.input").String())
		}
		if input.String() != patch {
			t.Fatalf("expected raw custom input %q, got %q", patch, input.String())
		}
		send(`{"type":"response.custom_tool_call_input.done","item_id":"ctc_1","output_index":0,"input":` + string(mustJSONMarshal(t, patch)) + `}`)
		send(`{"type":"response.output_item.done","output_index":0,"item":{"id":"ctc_1","type":"custom_tool_call","call_id":"call_patch","name":"apply_patch","input":` + string(mustJSONMarshal(t, patch)) + `}}`)
		out = send(`{"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
		if got := ojson.GetBytes(assertOpenAITerminalChunks(t, out), "choices.0.finish_reason").String(); got != "tool_calls" {
			t.Fatalf("expected finish reason tool_calls, got %q", got)
		}
	})

	t.Run("stream without added", func(t *testing.T) {
		var param any
		out := ConvertCodexResponseToOpenAI(ctx, "gpt-5.5", original, nil, []byte(`data: {"type":"response.output_item.done","item":{"type":"custom_tool_call","call_id":"call_patch","name":"apply_patch","input":`+string(mustJSONMarshal(t, patch))+`}}`), &param)
		call := ojson.GetBytes(out[0], "choices.0.delta.tool_calls.0")
		if call.Get("type").String() != "custom" || call.Get("custom.input").String() != patch {
			t.Fatalf("expected complete native custom tool call, got %s", call.Raw)
		}
	})

	t.Run("non-stream", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"status":"completed","output":[{"type":"custom_tool_call","call_id":"call_patch","name":"apply_patch","input":` + string(mustJSONMarshal(t, patch)) + `}]}}`)
		out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.5", original, nil, raw, nil)
		call := ojson.GetBytes(out, "choices.0.message.tool_calls.0")
		if call.Get("type").String() != "custom" || call.Get("id").String() != "call_patch" || call.Get("custom.name").String() != "apply_patch" || call.Get("custom.input").String() != patch || call.Get("index").Exists() {
			t.Fatalf("expected native custom tool call, got %s", call.Raw)
		}
	})
}

func TestConvertCodexResponseToOpenAI_RefusalStreamAndNonStream(t *testing.T) {
	const refusalText = "I'm sorry, but I can't help with that request."
	ctx := context.Background()

	t.Run("streamed_refusal_delta_no_duplicate_on_done", func(t *testing.T) {
		var param any
		var contents []string
		chunks := [][]byte{
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.refusal.delta","output_index":0,"item_id":"msg_1","delta":"I'm sorry, but I can't help with that request."}`),
			[]byte(`data: {"type":"response.refusal.done","output_index":0,"item_id":"msg_1","refusal":"I'm sorry, but I can't help with that request."}`),
			[]byte(`data: {"type":"response.content_part.done","output_index":0,"item_id":"msg_1","part":{"type":"refusal","refusal":"I'm sorry, but I can't help with that request."}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I'm sorry, but I can't help with that request."}]}}`),
			[]byte(`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`),
		}
		for _, c := range chunks {
			for _, out := range ConvertCodexResponseToOpenAI(ctx, "muse-ember-1.0", nil, nil, c, &param) {
				if v := ojson.GetBytesNoCopy(out, "choices.0.delta.content"); v.Exists() {
					contents = append(contents, v.String())
				}
			}
		}
		if got := strings.Join(contents, ""); got != refusalText {
			t.Fatalf("stream content = %q, want %q", got, refusalText)
		}
	})

	t.Run("done_only_refusal_fallback", func(t *testing.T) {
		var param any
		var contents []string
		chunks := [][]byte{
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I'm sorry, but I can't help with that request."}]}}`),
			[]byte(`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`),
		}
		for _, c := range chunks {
			for _, out := range ConvertCodexResponseToOpenAI(ctx, "muse-ember-1.0", nil, nil, c, &param) {
				if v := ojson.GetBytesNoCopy(out, "choices.0.delta.content"); v.Exists() {
					contents = append(contents, v.String())
				}
			}
		}
		if got := strings.Join(contents, ""); got != refusalText {
			t.Fatalf("done-only stream content = %q, want %q", got, refusalText)
		}
	})

	t.Run("empty_refusal_delta_does_not_suppress_done_fallback", func(t *testing.T) {
		var param any
		var contents []string
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"muse-ember-1.0"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.refusal.delta","output_index":0,"item_id":"msg_1","delta":""}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I'm sorry, but I can't help with that request."}]}}`),
			[]byte(`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`),
		}
		for _, c := range chunks {
			for _, out := range ConvertCodexResponseToOpenAI(ctx, "muse-ember-1.0", nil, nil, c, &param) {
				if v := ojson.GetBytesNoCopy(out, "choices.0.delta.content"); v.Exists() {
					contents = append(contents, v.String())
				}
			}
		}
		if got := strings.Join(contents, ""); got != refusalText {
			t.Fatalf("empty-delta fallback content = %q, want %q", got, refusalText)
		}
	})

	t.Run("response_created_resets_message_delta_state", func(t *testing.T) {
		var param any
		_ = ConvertCodexResponseToOpenAI(ctx, "muse-ember-1.0", nil, nil, []byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"muse-ember-1.0"}}`), &param)
		_ = ConvertCodexResponseToOpenAI(ctx, "muse-ember-1.0", nil, nil, []byte(`data: {"type":"response.output_text.delta","delta":"earlier"}`), &param)

		var contents []string
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_2","model":"muse-ember-1.0"}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_2","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I'm sorry, but I can't help with that request."}]}}`),
			[]byte(`data: {"type":"response.completed","response":{"id":"resp_2","status":"completed"}}`),
		}
		for _, c := range chunks {
			for _, out := range ConvertCodexResponseToOpenAI(ctx, "muse-ember-1.0", nil, nil, c, &param) {
				if v := ojson.GetBytesNoCopy(out, "choices.0.delta.content"); v.Exists() {
					contents = append(contents, v.String())
				}
			}
		}
		if got := strings.Join(contents, ""); got != refusalText {
			t.Fatalf("reused param second response content = %q, want %q", got, refusalText)
		}
	})

	t.Run("nonstream_refusal", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_1","model":"muse-ember-1.0","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I'm sorry, but I can't help with that request."}]}]}}`)
		out := ConvertCodexResponseToOpenAINonStream(ctx, "muse-ember-1.0", nil, nil, raw, nil)
		if got := ojson.GetBytesNoCopy(out, "choices.0.message.content").String(); got != refusalText {
			t.Fatalf("nonstream content = %q, want %q; raw=%s", got, refusalText, out)
		}
	})

	t.Run("nonstream_empty_refusal_falls_back_to_text", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_1","model":"muse-ember-1.0","status":"completed","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"","text":"I'm sorry, but I can't help with that request."}]}]}}`)
		out := ConvertCodexResponseToOpenAINonStream(ctx, "muse-ember-1.0", nil, nil, raw, nil)
		if got := ojson.GetBytesNoCopy(out, "choices.0.message.content").String(); got != refusalText {
			t.Fatalf("nonstream fallback content = %q, want %q; raw=%s", got, refusalText, out)
		}
	})
}

func TestConvertCodexResponseToOpenAI_OverlappingMessageOutputItems(t *testing.T) {
	ctx := context.Background()

	collectContent := func(chunks [][]byte) string {
		var param any
		var sb strings.Builder
		for _, chunk := range chunks {
			for _, out := range ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, chunk, &param) {
				if v := ojson.GetBytesNoCopy(out, "choices.0.delta.content"); v.Exists() {
					sb.WriteString(v.String())
				}
			}
		}
		return sb.String()
	}

	t.Run("overlapping_items_by_id_do_not_duplicate_first_item", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_a","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_a","delta":"Alpha"}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_b","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_a","type":"message","role":"assistant","content":[{"type":"output_text","text":"Alpha"}]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_b","delta":"Beta"}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_b","type":"message","role":"assistant","content":[{"type":"output_text","text":"Beta"}]}}`),
		}
		if got := collectContent(chunks); got != "Alpha\n\nBeta" {
			t.Fatalf("stream content = %q, want %q", got, "Alpha\n\nBeta")
		}
	})

	t.Run("overlapping_items_preserve_unstreamed_fallback_without_duplicating_streamed_item", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_a","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_b","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_b","delta":"Beta"}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_a","type":"message","role":"assistant","content":[{"type":"output_text","text":"Alpha"}]}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_b","type":"message","role":"assistant","content":[{"type":"output_text","text":"Beta"}]}}`),
		}
		if got := collectContent(chunks); got != "Beta\n\nAlpha" {
			t.Fatalf("stream content = %q, want %q", got, "Beta\n\nAlpha")
		}
	})

	t.Run("overlapping_items_by_id_without_output_index_do_not_duplicate", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","item":{"id":"msg_a","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","item_id":"msg_a","delta":"Alpha"}`),
			[]byte(`data: {"type":"response.output_item.added","item":{"id":"msg_b","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.output_item.done","item":{"id":"msg_a","type":"message","role":"assistant","content":[{"type":"output_text","text":"Alpha"}]}}`),
			[]byte(`data: {"type":"response.output_text.delta","item_id":"msg_b","delta":"Beta"}`),
			[]byte(`data: {"type":"response.output_item.done","item":{"id":"msg_b","type":"message","role":"assistant","content":[{"type":"output_text","text":"Beta"}]}}`),
		}
		if got := collectContent(chunks); got != "Alpha\n\nBeta" {
			t.Fatalf("stream content = %q, want %q", got, "Alpha\n\nBeta")
		}
	})

	t.Run("overlapping_items_by_output_index_only_do_not_duplicate", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"delta":"Alpha"}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Alpha"}]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":1,"delta":"Beta"}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Beta"}]}}`),
		}
		if got := collectContent(chunks); got != "Alpha\n\nBeta" {
			t.Fatalf("stream content = %q, want %q", got, "Alpha\n\nBeta")
		}
	})

	t.Run("added_links_id_and_output_index_across_partial_delta_and_done", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_a","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"delta":"Alpha"}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_b","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.output_item.done","item":{"id":"msg_a","type":"message","role":"assistant","content":[{"type":"output_text","text":"Alpha"}]}}`),
			[]byte(`data: {"type":"response.output_text.delta","item_id":"msg_b","delta":"Beta"}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Beta"}]}}`),
		}
		if got := collectContent(chunks); got != "Alpha\n\nBeta" {
			t.Fatalf("stream content = %q, want %q", got, "Alpha\n\nBeta")
		}
	})

	t.Run("unkeyed_delta_attributes_to_sole_open_message_item", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_a","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","delta":"Alpha"}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_b","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_b","type":"message","role":"assistant","content":[{"type":"output_text","text":"Beta"}]}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_a","type":"message","role":"assistant","content":[{"type":"output_text","text":"Alpha"}]}}`),
		}
		if got := collectContent(chunks); got != "Alpha\n\nBeta" {
			t.Fatalf("stream content = %q, want %q", got, "Alpha\n\nBeta")
		}
	})

}

func TestConvertCodexResponseToOpenAINonStream_MultipleSummaryTextItems(t *testing.T) {
	ctx := context.Background()

	t.Run("concatenates all summary_text items", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_sum_multi","created_at":1700000000,"model":"gpt-5.4","status":"completed","output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"Step 1."},{"type":"summary_text","text":"Step 2."}]},{"type":"message","content":[{"type":"output_text","text":"Done"}]}]}}`)
		out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, raw, nil)
		got := ojson.GetBytesNoCopy(out, "choices.0.message.reasoning_content").String()
		if got != "Step 1.Step 2." {
			t.Fatalf("reasoning_content = %q, want %q; payload=%s", got, "Step 1.Step 2.", string(out))
		}
	})

	t.Run("leading empty summary_text does not drop subsequent items", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_sum_empty","created_at":1700000000,"model":"gpt-5.4","status":"completed","output":[{"type":"reasoning","summary":[{"type":"summary_text","text":""},{"type":"summary_text","text":"Step 2."}]},{"type":"message","content":[{"type":"output_text","text":"Done"}]}]}}`)
		out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, raw, nil)
		got := ojson.GetBytesNoCopy(out, "choices.0.message.reasoning_content").String()
		if got != "Step 2." {
			t.Fatalf("reasoning_content = %q, want %q; payload=%s", got, "Step 2.", string(out))
		}
	})
}

func TestConvertCodexResponseToOpenAI_ResponseFailedAndError(t *testing.T) {
	ctx := context.Background()

	failedJSON := []byte(`{"type":"response.failed","response":{"error":{"message":"rate limit exceeded","type":"rate_limit_error","code":"rate_limit"}}}`)

	t.Run("streaming response.failed emits OpenAI error payload", func(t *testing.T) {
		var param any
		chunks := ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, append([]byte("data: "), failedJSON...), &param)
		if len(chunks) != 1 {
			t.Fatalf("expected 1 chunk for response.failed, got %d", len(chunks))
		}
		if got := ojson.GetBytesNoCopy(chunks[0], "error.message").String(); got != "rate limit exceeded" {
			t.Fatalf("error.message = %q, want %q; payload=%s", got, "rate limit exceeded", string(chunks[0]))
		}
		if got := ojson.GetBytesNoCopy(chunks[0], "error.type").String(); got != "rate_limit_error" {
			t.Fatalf("error.type = %q, want %q; payload=%s", got, "rate_limit_error", string(chunks[0]))
		}
		if got := ojson.GetBytesNoCopy(chunks[0], "error.code").String(); got != "rate_limit" {
			t.Fatalf("error.code = %q, want %q; payload=%s", got, "rate_limit", string(chunks[0]))
		}
	})

	t.Run("non-stream response.failed emits OpenAI error payload", func(t *testing.T) {
		out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, failedJSON, nil)
		if len(out) == 0 {
			t.Fatalf("expected non-empty error payload for response.failed")
		}
		if got := ojson.GetBytesNoCopy(out, "error.message").String(); got != "rate limit exceeded" {
			t.Fatalf("error.message = %q, want %q; payload=%s", got, "rate limit exceeded", string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "error.type").String(); got != "rate_limit_error" {
			t.Fatalf("error.type = %q, want %q; payload=%s", got, "rate_limit_error", string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "error.code").String(); got != "rate_limit" {
			t.Fatalf("error.code = %q, want %q; payload=%s", got, "rate_limit", string(out))
		}
	})

	t.Run("top-level error event and missing fields use safe defaults", func(t *testing.T) {
		topLevelErr := []byte(`{"type":"error","error":{"message":"backend boom","code":null}}`)
		var param any
		chunks := ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, append([]byte("data: "), topLevelErr...), &param)
		if len(chunks) != 1 {
			t.Fatalf("expected 1 chunk for error event, got %d", len(chunks))
		}
		if got := ojson.GetBytesNoCopy(chunks[0], "error.message").String(); got != "backend boom" {
			t.Fatalf("error.message = %q, want %q; payload=%s", got, "backend boom", string(chunks[0]))
		}
		if got := ojson.GetBytesNoCopy(chunks[0], "error.type").String(); got != "server_error" {
			t.Fatalf("error.type = %q, want %q; payload=%s", got, "server_error", string(chunks[0]))
		}
		if ojson.GetBytesNoCopy(chunks[0], "error.code").Exists() {
			t.Fatalf("expected null error.code to be omitted; payload=%s", string(chunks[0]))
		}

		emptyFailed := []byte(`{"type":"response.failed","response":{}}`)
		out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, emptyFailed, nil)
		if got := ojson.GetBytesNoCopy(out, "error.message").String(); got != "upstream response failed" {
			t.Fatalf("error.message = %q, want %q; payload=%s", got, "upstream response failed", string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "error.type").String(); got != "server_error" {
			t.Fatalf("error.type = %q, want %q; payload=%s", got, "server_error", string(out))
		}
	})
}

func TestConvertCodexResponseToOpenAI_MessagePhaseAndSeparators(t *testing.T) {
	ctx := context.Background()

	collectStream := func(chunks [][]byte) (content string, reasoning string, annotations []ojson.Result) {
		var param any
		var contentSB strings.Builder
		var reasoningSB strings.Builder
		for _, chunk := range chunks {
			for _, out := range ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, chunk, &param) {
				if v := ojson.GetBytesNoCopy(out, "choices.0.delta.content"); v.Exists() {
					contentSB.WriteString(v.String())
				}
				if v := ojson.GetBytesNoCopy(out, "choices.0.delta.reasoning_content"); v.Exists() {
					reasoningSB.WriteString(v.String())
				}
				if anns := ojson.GetBytesNoCopy(out, "choices.0.delta.annotations"); anns.IsArray() {
					annotations = append(annotations, anns.Array()...)
				}
			}
		}
		return contentSB.String(), reasoningSB.String(), annotations
	}

	t.Run("nonstream_commentary_and_final_answer", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","model":"gpt-5.4","output":[` +
			`{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking the gate first."}]},` +
			`{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"The merge was refused by the gate."}]}` +
			`]}}`)
		out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, raw, nil)

		if got := ojson.GetBytesNoCopy(out, "choices.0.message.content").String(); got != "The merge was refused by the gate." {
			t.Fatalf("content = %q, want %q; payload=%s", got, "The merge was refused by the gate.", string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "choices.0.message.reasoning_content").String(); got != "Checking the gate first." {
			t.Fatalf("reasoning_content = %q, want %q; payload=%s", got, "Checking the gate first.", string(out))
		}
	})

	t.Run("stream_commentary_and_final_answer_deltas", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","phase":"commentary","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":"Checking the "}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":"gate first."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking the gate first."}]}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","phase":"final_answer","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_2","delta":"The merge was refused by the gate."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"The merge was refused by the gate."}]}}`),
			[]byte(`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`),
		}
		content, reasoning, _ := collectStream(chunks)
		if content != "The merge was refused by the gate." {
			t.Fatalf("stream content = %q, want %q", content, "The merge was refused by the gate.")
		}
		if reasoning != "Checking the gate first." {
			t.Fatalf("stream reasoning_content = %q, want %q", reasoning, "Checking the gate first.")
		}
	})

	t.Run("stream_unkeyed_commentary_and_final_answer", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_unkeyed","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","item":{"type":"message","role":"assistant","phase":"commentary"}}`),
			[]byte(`data: {"type":"response.output_text.delta","delta":"Checking "}`),
			[]byte(`data: {"type":"response.output_text.delta","delta":"now."}`),
			[]byte(`data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking now."}]}}`),
			[]byte(`data: {"type":"response.output_item.added","item":{"type":"message","role":"assistant","phase":"final_answer"}}`),
			[]byte(`data: {"type":"response.output_text.delta","delta":"Final answer."}`),
			[]byte(`data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Final answer."}]}}`),
		}
		content, reasoning, _ := collectStream(chunks)
		if content != "Final answer." {
			t.Fatalf("stream content = %q, want %q", content, "Final answer.")
		}
		if reasoning != "Checking now." {
			t.Fatalf("stream reasoning_content = %q, want %q", reasoning, "Checking now.")
		}
	})

	t.Run("stream_commentary_and_final_answer_done_only", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_done","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"On it."}]}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Done."}]}}`),
		}
		content, reasoning, _ := collectStream(chunks)
		if content != "Done." {
			t.Fatalf("stream content = %q, want %q", content, "Done.")
		}
		if reasoning != "On it." {
			t.Fatalf("stream reasoning_content = %q, want %q", reasoning, "On it.")
		}
	})

	t.Run("nonstream_multiple_visible_messages_separated_with_blank_line", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_multi","model":"gpt-5.4","status":"completed","output":[` +
			`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"First "},{"type":"output_text","text":"paragraph."}]},` +
			`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Second paragraph."}]},` +
			`{"type":"message","role":"assistant","content":[{"type":"output_text","text":""}]}` +
			`]}}`)
		out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, raw, nil)
		want := "First paragraph.\n\nSecond paragraph."
		if got := ojson.GetBytesNoCopy(out, "choices.0.message.content").String(); got != want {
			t.Fatalf("content = %q, want %q; payload=%s", got, want, string(out))
		}
	})

	t.Run("stream_multiple_visible_messages_separated_with_blank_line", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_multi_s","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":"First "}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":"paragraph."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"First paragraph."}]}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_2","delta":"Second paragraph."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","content":[{"type":"output_text","text":"Second paragraph."}]}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":2,"item":{"id":"msg_3","type":"message","role":"assistant","content":[{"type":"output_text","text":""}]}}`),
		}
		content, reasoning, _ := collectStream(chunks)
		want := "First paragraph.\n\nSecond paragraph."
		if content != want {
			t.Fatalf("stream content = %q, want %q", content, want)
		}
		if reasoning != "" {
			t.Fatalf("stream reasoning_content = %q, want empty", reasoning)
		}
	})

	t.Run("reasoning_and_commentary_separated_in_stream_and_nonstream", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_rc","model":"gpt-5.4","status":"completed","output":[` +
			`{"type":"reasoning","summary":[{"type":"summary_text","text":"Internal plan."}]},` +
			`{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking files."}]},` +
			`{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Running tests."}]},` +
			`{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"All green."}]}` +
			`]}}`)
		out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, raw, nil)
		wantReasoning := "Internal plan.\n\nChecking files.\n\nRunning tests."
		if got := ojson.GetBytesNoCopy(out, "choices.0.message.reasoning_content").String(); got != wantReasoning {
			t.Fatalf("nonstream reasoning_content = %q, want %q; payload=%s", got, wantReasoning, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "choices.0.message.content").String(); got != "All green." {
			t.Fatalf("nonstream content = %q, want %q; payload=%s", got, "All green.", string(out))
		}

		streamChunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_rc_s","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.reasoning_summary_text.delta","delta":"Internal plan."}`),
			[]byte(`data: {"type":"response.reasoning_summary_text.done","text":"Internal plan."}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_c1","type":"message","role":"assistant","phase":"commentary","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_c1","delta":"Checking files."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_c1","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking files."}]}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":2,"item":{"id":"msg_c2","type":"message","role":"assistant","phase":"commentary","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":2,"item_id":"msg_c2","delta":"Running tests."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":2,"item":{"id":"msg_c2","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Running tests."}]}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":3,"item":{"id":"msg_f","type":"message","role":"assistant","phase":"final_answer","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":3,"item_id":"msg_f","delta":"All green."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":3,"item":{"id":"msg_f","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"All green."}]}}`),
		}
		streamContent, streamReasoning, _ := collectStream(streamChunks)
		if streamReasoning != wantReasoning {
			t.Fatalf("stream reasoning_content = %q, want %q", streamReasoning, wantReasoning)
		}
		if streamContent != "All green." {
			t.Fatalf("stream content = %q, want %q", streamContent, "All green.")
		}
	})

	t.Run("citations_align_with_commentary_and_visible_message_separator", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_cit","model":"gpt-5.4","status":"completed","output":[` +
			`{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking ref","annotations":[{"type":"url_citation","url":"https://commentary.example","title":"Commentary","start_index":0,"end_index":8}]}]},` +
			`{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"One."}]},` +
			`{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"See link","annotations":[{"type":"url_citation","url":"https://final.example","title":"Final","start_index":4,"end_index":8}]}]}` +
			`]}}`)
		out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, raw, nil)
		if got := ojson.GetBytesNoCopy(out, "choices.0.message.content").String(); got != "One.\n\nSee link" {
			t.Fatalf("nonstream content = %q, want %q", got, "One.\n\nSee link")
		}
		if got := ojson.GetBytesNoCopy(out, "choices.0.message.annotations.#").Int(); got != 1 {
			t.Fatalf("nonstream annotation count = %d, want 1; payload=%s", got, string(out))
		}
		ann := ojson.GetBytesNoCopy(out, "choices.0.message.annotations.0")
		if ann.Get("url").String() != "https://final.example" || ann.Get("start_index").Int() != 10 || ann.Get("end_index").Int() != 14 {
			t.Fatalf("nonstream annotation = %s, want url=https://final.example start=10 end=14", ann.Raw)
		}

		streamChunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_cit_s","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_c","type":"message","role":"assistant","phase":"commentary","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_c","delta":"Checking ref"}`),
			[]byte(`data: {"type":"response.output_text.annotation.added","output_index":0,"item_id":"msg_c","annotation":{"type":"url_citation","url":"https://commentary.example","title":"Commentary","start_index":0,"end_index":8}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_c","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking ref","annotations":[{"type":"url_citation","url":"https://commentary.example","title":"Commentary","start_index":0,"end_index":8}]}]}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_1","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"One."}]}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":2,"item":{"id":"msg_2","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"See link","annotations":[{"type":"url_citation","url":"https://final.example","title":"Final","start_index":4,"end_index":8}]}]}}`),
		}
		streamContent, streamReasoning, streamAnns := collectStream(streamChunks)
		if streamContent != "One.\n\nSee link" {
			t.Fatalf("stream content = %q, want %q", streamContent, "One.\n\nSee link")
		}
		if streamReasoning != "Checking ref" {
			t.Fatalf("stream reasoning_content = %q, want %q", streamReasoning, "Checking ref")
		}
		if len(streamAnns) != 1 {
			t.Fatalf("stream annotation count = %d, want 1: %v", len(streamAnns), streamAnns)
		}
		if streamAnns[0].Get("url").String() != "https://final.example" || streamAnns[0].Get("start_index").Int() != 10 || streamAnns[0].Get("end_index").Int() != 14 {
			t.Fatalf("stream annotation = %s, want url=https://final.example start=10 end=14", streamAnns[0].Raw)
		}
	})

	t.Run("commentary_with_tool_call_keeps_content_null", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_tool","model":"gpt-5.4","status":"completed","output":[` +
			`{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Looking it up."}]},` +
			`{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{}"}` +
			`]}}`)
		out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, raw, nil)
		if c := ojson.GetBytesNoCopy(out, "choices.0.message.content"); c.Type != ojson.Null {
			t.Fatalf("nonstream content = %s, want null; payload=%s", c.Raw, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "choices.0.message.reasoning_content").String(); got != "Looking it up." {
			t.Fatalf("nonstream reasoning_content = %q, want %q", got, "Looking it up.")
		}
		if got := ojson.GetBytesNoCopy(out, "choices.0.finish_reason").String(); got != "tool_calls" {
			t.Fatalf("nonstream finish_reason = %q, want tool_calls", got)
		}
	})

	t.Run("commentary_followed_by_reasoning_separated", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_cr","model":"gpt-5.4","status":"completed","output":[` +
			`{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking."}]},` +
			`{"type":"reasoning","summary":[{"type":"summary_text","text":"Deeper thought."}]},` +
			`{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Answer."}]}` +
			`]}}`)
		out := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, raw, nil)
		if got := ojson.GetBytesNoCopy(out, "choices.0.message.reasoning_content").String(); got != "Checking.\n\nDeeper thought." {
			t.Fatalf("nonstream reasoning_content = %q, want %q", got, "Checking.\n\nDeeper thought.")
		}

		streamChunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_cr_s","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_c","type":"message","role":"assistant","phase":"commentary","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_c","delta":"Checking."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_c","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking."}]}}`),
			[]byte(`data: {"type":"response.reasoning_summary_text.delta","delta":"Deeper thought."}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":2,"item":{"id":"msg_f","type":"message","role":"assistant","phase":"final_answer","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":2,"item_id":"msg_f","delta":"Answer."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":2,"item":{"id":"msg_f","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Answer."}]}}`),
		}
		streamContent, streamReasoning, _ := collectStream(streamChunks)
		if streamReasoning != "Checking.\n\nDeeper thought." {
			t.Fatalf("stream reasoning_content = %q, want %q", streamReasoning, "Checking.\n\nDeeper thought.")
		}
		if streamContent != "Answer." {
			t.Fatalf("stream content = %q, want %q", streamContent, "Answer.")
		}
	})

	t.Run("empty_delta_on_commentary_preserves_done_fallback_without_content_leak", func(t *testing.T) {
		var param any
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_ec","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_c","type":"message","role":"assistant","phase":"commentary","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_c","delta":""}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_c","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Preamble."}]}}`),
		}
		var reasoningSB strings.Builder
		for _, chunk := range chunks {
			for _, out := range ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, chunk, &param) {
				if ojson.GetBytesNoCopy(out, "choices.0.delta.content").Exists() {
					t.Fatalf("unexpected content delta on commentary message: %s", string(out))
				}
				if v := ojson.GetBytesNoCopy(out, "choices.0.delta.reasoning_content"); v.Exists() {
					reasoningSB.WriteString(v.String())
				}
			}
		}
		if got := reasoningSB.String(); got != "Preamble." {
			t.Fatalf("stream reasoning_content = %q, want %q", got, "Preamble.")
		}
	})

	t.Run("overlapping_commentary_and_final_answer_items", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_ov","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_c","type":"message","role":"assistant","phase":"commentary","content":[]}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_f","type":"message","role":"assistant","phase":"final_answer","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_c","delta":"Working."}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_f","delta":"Result."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_c","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Working."}]}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_f","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Result."}]}}`),
		}
		streamContent, streamReasoning, _ := collectStream(chunks)
		if streamReasoning != "Working." {
			t.Fatalf("stream reasoning_content = %q, want %q", streamReasoning, "Working.")
		}
		if streamContent != "Result." {
			t.Fatalf("stream content = %q, want %q", streamContent, "Result.")
		}
	})

	t.Run("bare_unkeyed_delta_then_keyed_done_does_not_duplicate", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_bare","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_text.delta","delta":"Hello"}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}}`),
		}
		streamContent, _, _ := collectStream(chunks)
		if streamContent != "Hello" {
			t.Fatalf("stream content = %q, want %q", streamContent, "Hello")
		}
	})

	t.Run("keyed_delta_before_done_commentary_phase_does_not_leak_to_content", func(t *testing.T) {
		var param any
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_late_phase","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_c","delta":"Check "}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_c","delta":"files."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_c","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Check files."}]}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_f","type":"message","role":"assistant","phase":"final_answer","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_f","delta":"Answer."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_f","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Answer."}]}}`),
		}
		var contentSB, reasoningSB strings.Builder
		for i, chunk := range chunks {
			outs := ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, chunk, &param)
			if (i == 1 || i == 2) && len(outs) != 0 {
				t.Fatalf("expected unknown-phase keyed delta %d to buffer, got %d chunks: %s", i, len(outs), string(outs[0]))
			}
			for _, out := range outs {
				if v := ojson.GetBytesNoCopy(out, "choices.0.delta.content"); v.Exists() {
					contentSB.WriteString(v.String())
				}
				if v := ojson.GetBytesNoCopy(out, "choices.0.delta.reasoning_content"); v.Exists() {
					reasoningSB.WriteString(v.String())
				}
			}
		}
		if reasoningSB.String() != "Check files." {
			t.Fatalf("stream reasoning_content = %q, want %q", reasoningSB.String(), "Check files.")
		}
		if contentSB.String() != "Answer." {
			t.Fatalf("stream content = %q, want %q", contentSB.String(), "Answer.")
		}
	})

	t.Run("keyed_delta_without_added_or_done_flushes_on_completed", func(t *testing.T) {
		var param any
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_orphan","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":"Orphan."}`),
			[]byte(`data: {"type":"response.completed","response":{"id":"resp_orphan","model":"gpt-5.4","status":"completed"}}`),
		}
		var emitted [][]byte
		for _, chunk := range chunks {
			emitted = append(emitted, ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, chunk, &param)...)
		}
		if len(emitted) != 3 || string(emitted[2]) != "[DONE]" {
			t.Fatalf("expected flushed content, finish, and [DONE], got %q", emitted)
		}
		if got := ojson.GetBytesNoCopy(emitted[0], "choices.0.delta.content").String(); got != "Orphan." {
			t.Fatalf("first chunk content = %q, want %q", got, "Orphan.")
		}
		if got := ojson.GetBytesNoCopy(emitted[1], "choices.0.finish_reason").String(); got != "stop" {
			t.Fatalf("terminal chunk finish_reason = %q, want stop", got)
		}
	})

	t.Run("keyed_delta_omitted_done_uses_completed_output_commentary_phase", func(t *testing.T) {
		var param any
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_comp_phase","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_c","delta":"Checking."}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_f","delta":"Final."}`),
			[]byte(`data: {"type":"response.completed","response":{"id":"resp_comp_phase","model":"gpt-5.4","status":"completed","output":[{"id":"msg_c","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking."}]},{"id":"msg_f","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Final."}]}]}}`),
		}
		var contentSB, reasoningSB strings.Builder
		var finishReason string
		for _, chunk := range chunks {
			for _, out := range ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, chunk, &param) {
				if v := ojson.GetBytesNoCopy(out, "choices.0.delta.content"); v.Exists() {
					contentSB.WriteString(v.String())
				}
				if v := ojson.GetBytesNoCopy(out, "choices.0.delta.reasoning_content"); v.Exists() {
					reasoningSB.WriteString(v.String())
				}
				if fr := ojson.GetBytesNoCopy(out, "choices.0.finish_reason"); fr.Exists() && fr.Type != ojson.Null {
					finishReason = fr.String()
				}
			}
		}
		if reasoningSB.String() != "Checking." {
			t.Fatalf("stream reasoning_content = %q, want %q", reasoningSB.String(), "Checking.")
		}
		if contentSB.String() != "Final." {
			t.Fatalf("stream content = %q, want %q", contentSB.String(), "Final.")
		}
		if finishReason != "stop" {
			t.Fatalf("finish_reason = %q, want stop", finishReason)
		}
	})

	t.Run("terminal_recovers_commentary_at_shifted_stream_index", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1"}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":1,"content_index":0,"delta":"Check."}`),
			[]byte(`data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","phase":"commentary","content":[{"type":"output_text","text":"Check."}]},{"type":"message","phase":"final_answer","content":[{"type":"output_text","text":"Answer."}]}]}}`),
		}
		content, reasoning, _ := collectStream(chunks)
		if content != "Answer." || reasoning != "Check." {
			t.Fatalf("content = %q and reasoning_content = %q, want Answer. and Check.", content, reasoning)
		}
	})

	t.Run("terminal_flushes_buffered_text_before_following_snapshot", func(t *testing.T) {
		chunks := [][]byte{
			[]byte(`data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"First."}`),
			[]byte(`data: {"type":"response.completed","response":{"status":"completed","output":[{"id":"msg_1","type":"message","content":[{"type":"output_text","text":"First."}]},{"id":"msg_2","type":"message","content":[{"type":"output_text","text":"Second."}]}]}}`),
		}
		content, reasoning, _ := collectStream(chunks)
		if content != "First.\n\nSecond." || reasoning != "" {
			t.Fatalf("content = %q and reasoning_content = %q, want %q and empty", content, reasoning, "First.\n\nSecond.")
		}
	})

	t.Run("unkeyed_added_commentary_then_keyed_delta_preserves_phase", func(t *testing.T) {
		var param any
		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_uk_added","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","item":{"type":"message","role":"assistant","phase":"commentary","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_c","delta":"Checking."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_c","type":"message","role":"assistant","content":[{"type":"output_text","text":"Checking."}]}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_f","type":"message","role":"assistant","phase":"final_answer","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_f","delta":"Done."}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_f","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Done."}]}}`),
		}
		var contentSB, reasoningSB strings.Builder
		for i, chunk := range chunks {
			for _, out := range ConvertCodexResponseToOpenAI(ctx, "gpt-5.4", nil, nil, chunk, &param) {
				if i <= 3 && ojson.GetBytesNoCopy(out, "choices.0.delta.content").Exists() {
					t.Fatalf("commentary leaked into content at step %d: %s", i, string(out))
				}
				if v := ojson.GetBytesNoCopy(out, "choices.0.delta.content"); v.Exists() {
					contentSB.WriteString(v.String())
				}
				if v := ojson.GetBytesNoCopy(out, "choices.0.delta.reasoning_content"); v.Exists() {
					reasoningSB.WriteString(v.String())
				}
			}
		}
		if reasoningSB.String() != "Checking." {
			t.Fatalf("stream reasoning_content = %q, want %q", reasoningSB.String(), "Checking.")
		}
		if contentSB.String() != "Done." {
			t.Fatalf("stream content = %q, want %q", contentSB.String(), "Done.")
		}
	})

	t.Run("interleaved_visible_message_deltas_group_by_message", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_interleave","model":"gpt-5.4","status":"completed","output":[` +
			`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"A1A2"}]},` +
			`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"B"}]}` +
			`]}}`)
		nonStreamOut := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, raw, nil)
		nonStreamContent := ojson.GetBytesNoCopy(nonStreamOut, "choices.0.message.content").String()
		if nonStreamContent != "A1A2\n\nB" {
			t.Fatalf("nonstream content = %q, want %q", nonStreamContent, "A1A2\n\nB")
		}

		chunks := [][]byte{
			[]byte(`data: {"type":"response.created","response":{"id":"resp_interleave_s","model":"gpt-5.4"}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_a","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_b","type":"message","role":"assistant","content":[]}}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_a","delta":"A1"}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_b","delta":"B"}`),
			[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_a","delta":"A2"}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_a","type":"message","role":"assistant","content":[{"type":"output_text","text":"A1A2"}]}}`),
			[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_b","type":"message","role":"assistant","content":[{"type":"output_text","text":"B"}]}}`),
		}
		streamContent, _, _ := collectStream(chunks)
		if streamContent != nonStreamContent {
			t.Fatalf("stream content = %q, want %q", streamContent, nonStreamContent)
		}
	})

	t.Run("annotation_before_second_message_text_aligns_after_separator", func(t *testing.T) {
		cases := []struct {
			name   string
			chunks [][]byte
		}{
			{
				name: "added_then_annotation_then_done_fallback",
				chunks: [][]byte{
					[]byte(`data: {"type":"response.created","response":{"id":"resp_ann_1","model":"gpt-5.4"}}`),
					[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`),
					[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":"A"}`),
					[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"A"}]}}`),
					[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","content":[]}}`),
					[]byte(`data: {"type":"response.output_text.annotation.added","output_index":1,"item_id":"msg_2","annotation":{"type":"url_citation","url":"https://b.example","title":"B","start_index":0,"end_index":1}}`),
					[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","content":[{"type":"output_text","text":"B","annotations":[{"type":"url_citation","url":"https://b.example","title":"B","start_index":0,"end_index":1}]}]}}`),
				},
			},
			{
				name: "annotation_without_added_then_done_fallback",
				chunks: [][]byte{
					[]byte(`data: {"type":"response.created","response":{"id":"resp_ann_2","model":"gpt-5.4"}}`),
					[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`),
					[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":"A"}`),
					[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"A"}]}}`),
					[]byte(`data: {"type":"response.output_text.annotation.added","output_index":1,"item_id":"msg_2","annotation":{"type":"url_citation","url":"https://b.example","title":"B","start_index":0,"end_index":1}}`),
					[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","content":[{"type":"output_text","text":"B"}]}}`),
				},
			},
			{
				name: "added_then_annotation_then_text_delta",
				chunks: [][]byte{
					[]byte(`data: {"type":"response.created","response":{"id":"resp_ann_3","model":"gpt-5.4"}}`),
					[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`),
					[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":"A"}`),
					[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"A"}]}}`),
					[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","content":[]}}`),
					[]byte(`data: {"type":"response.output_text.annotation.added","output_index":1,"item_id":"msg_2","annotation":{"type":"url_citation","url":"https://b.example","title":"B","start_index":0,"end_index":1}}`),
					[]byte(`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_2","delta":"B"}`),
					[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","content":[{"type":"output_text","text":"B"}]}}`),
				},
			},
			{
				name: "unkeyed_annotation_before_second_message_done_fallback",
				chunks: [][]byte{
					[]byte(`data: {"type":"response.created","response":{"id":"resp_ann_4","model":"gpt-5.4"}}`),
					[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`),
					[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":"A"}`),
					[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"A"}]}}`),
					[]byte(`data: {"type":"response.output_text.annotation.added","annotation":{"type":"url_citation","url":"https://b.example","title":"B","start_index":0,"end_index":1}}`),
					[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","content":[{"type":"output_text","text":"B"}]}}`),
				},
			},
			{
				name: "unkeyed_annotation_before_second_message_added_and_delta",
				chunks: [][]byte{
					[]byte(`data: {"type":"response.created","response":{"id":"resp_ann_5","model":"gpt-5.4"}}`),
					[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`),
					[]byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":"A"}`),
					[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"A"}]}}`),
					[]byte(`data: {"type":"response.output_text.annotation.added","annotation":{"type":"url_citation","url":"https://b.example","title":"B","start_index":0,"end_index":1}}`),
					[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","content":[]}}`),
					[]byte(`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_2","delta":"B"}`),
					[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","content":[{"type":"output_text","text":"B"}]}}`),
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				streamContent, _, streamAnns := collectStream(tc.chunks)
				if streamContent != "A\n\nB" {
					t.Fatalf("stream content = %q, want %q", streamContent, "A\n\nB")
				}
				if len(streamAnns) != 1 {
					t.Fatalf("stream annotation count = %d, want 1: %v", len(streamAnns), streamAnns)
				}
				if streamAnns[0].Get("start_index").Int() != 3 || streamAnns[0].Get("end_index").Int() != 4 {
					t.Fatalf("stream annotation = %s, want start_index=3 end_index=4", streamAnns[0].Raw)
				}
			})
		}
	})

	t.Run("chunk_split_trailing_newlines_in_commentary_reasoning_match_unsplit", func(t *testing.T) {
		raw := []byte(`{"type":"response.completed","response":{"id":"resp_nl","model":"gpt-5.4","status":"completed","output":[` +
			`{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Note\n\n"}]},` +
			`{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Next"}]}` +
			`]}}`)
		nonStreamOut := ConvertCodexResponseToOpenAINonStream(ctx, "gpt-5.4", nil, nil, raw, nil)
		want := ojson.GetBytesNoCopy(nonStreamOut, "choices.0.message.reasoning_content").String()
		if want != "Note\n\nNext" {
			t.Fatalf("nonstream reasoning_content = %q, want %q", want, "Note\n\nNext")
		}

		splits := [][]string{
			{"Note\n\n"},
			{"Note\n", "\n"},
			{"Note", "\n", "\n"},
		}
		for idx, parts := range splits {
			chunks := [][]byte{
				[]byte(`data: {"type":"response.created","response":{"id":"resp_nl_s","model":"gpt-5.4"}}`),
				[]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","phase":"commentary","content":[]}}`),
			}
			for _, part := range parts {
				chunks = append(chunks, []byte(`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_1","delta":`+string(mustJSONMarshal(t, part))+`}`))
			}
			chunks = append(chunks,
				[]byte(`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Note\n\n"}]}}`),
				[]byte(`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","phase":"commentary","content":[]}}`),
				[]byte(`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_2","delta":"Next"}`),
				[]byte(`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_2","type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Next"}]}}`),
			)
			_, got, _ := collectStream(chunks)
			if got != want {
				t.Fatalf("split[%d]=%v reasoning_content = %q, want %q", idx, parts, got, want)
			}
		}
	})
}
