package claude

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	translatorcommon "ccLoad/internal/protocol/cliproxy/common"
	internalsignature "ccLoad/internal/protocol/cliproxy/signature"

	"github.com/MoeForge/moego/ojson"
)

const userTurnUpload = `{"type":"container_upload","file_id":"file-1"}`

func TestConvertAntigravityResponseToClaude_FinishReasons(t *testing.T) {
	request := []byte(`{"model":"claude-sonnet-4-6","tools":[{"name":"echo","input_schema":{"type":"object","properties":{"x":{"type":"string"}}}}]}`)
	const usage = `{"promptTokenCount":100,"cachedContentTokenCount":90,"candidatesTokenCount":7,"thoughtsTokenCount":3,"totalTokenCount":110}`
	for _, tt := range []struct {
		reason string
		want   string
		parts  string
	}{
		{reason: "SAFETY", want: "refusal", parts: `[]`},
		{reason: "RECITATION", want: "refusal", parts: `[]`},
		{reason: "PROHIBITED_CONTENT", want: "refusal", parts: `[]`},
		{reason: "SPII", want: "refusal", parts: `[]`},
		{reason: "BLOCKLIST", want: "refusal", parts: `[]`},
		{reason: "IMAGE_SAFETY", want: "refusal", parts: `[]`},
		{reason: "MALFORMED_RESPONSE", want: "refusal", parts: `[]`},
		{reason: "MALFORMED_FUNCTION_CALL", want: "end_turn", parts: `[{"text":"partial answer"}]`},
		{reason: " safety ", want: "refusal", parts: `[]`},
		{reason: "MAX_TOKENS", want: "max_tokens", parts: `[{"text":"partial answer"}]`},
		{reason: "STOP", want: "end_turn", parts: `[]`},
		{reason: "SAFETY", want: "tool_use", parts: `[{"functionCall":{"name":"echo","args":{"x":"1"}}}]`},
	} {
		t.Run(tt.reason+"/"+tt.want, func(t *testing.T) {
			candidate := fmt.Sprintf(`[{"content":{"role":"model","parts":%s},"finishReason":%q}]`, tt.parts, tt.reason)
			raw := []byte(fmt.Sprintf(`{"response":{"candidates":%s,"usageMetadata":%s}}`, candidate, usage))
			response := ConvertAntigravityResponseToClaudeNonStream(context.Background(), "claude-sonnet-4-6", request, request, raw, nil)
			if got := ojson.GetBytes(response, "stop_reason").String(); got != tt.want {
				t.Fatalf("non-stream stop_reason = %q, want %q: %s", got, tt.want, response)
			}
			if got := ojson.GetBytes(response, "usage"); got.Get("input_tokens").Int() != 10 || got.Get("output_tokens").Int() != 10 || got.Get("cache_read_input_tokens").Int() != 90 {
				t.Fatalf("non-stream usage changed: %s", got.Raw)
			}

			for _, trailingReason := range []string{"", " "} {
				t.Run(fmt.Sprintf("stream/trailing=%q", trailingReason), func(t *testing.T) {
					var state any
					finish := []byte(fmt.Sprintf(`{"response":{"candidates":%s}}`, candidate))
					tail := []byte(fmt.Sprintf(`{"response":{"candidates":[{"finishReason":%q}],"usageMetadata":%s}}`, trailingReason, usage))
					var output []byte
					for _, chunk := range [][]byte{finish, tail, []byte("[DONE]")} {
						output = append(output, bytes.Join(ConvertAntigravityResponseToClaude(context.Background(), "claude-sonnet-4-6", request, request, chunk, &state), nil)...)
					}
					events := antigravityClaudeStreamEvents(t, output)
					if len(events) < 2 || events[0].Get("type").String() != "message_start" || events[len(events)-2].Get("type").String() != "message_delta" || events[len(events)-1].Get("type").String() != "message_stop" {
						t.Fatalf("stream did not close in order: %s", output)
					}
					var delta ojson.Result
					deltaCount, stopCount := 0, 0
					for _, event := range events {
						switch event.Get("type").String() {
						case "message_delta":
							delta, deltaCount = event, deltaCount+1
						case "message_stop":
							stopCount++
						}
					}
					if deltaCount != 1 || stopCount != 1 {
						t.Fatalf("stream emitted %d deltas and %d stops, want one each: %s", deltaCount, stopCount, output)
					}
					if got := delta.Get("delta.stop_reason").String(); got != tt.want {
						t.Fatalf("stream stop_reason = %q, want %q: %s", got, tt.want, delta.Raw)
					}
					if got := delta.Get("usage"); got.Get("input_tokens").Int() != 10 || got.Get("output_tokens").Int() != 10 || got.Get("cache_read_input_tokens").Int() != 90 {
						t.Fatalf("stream usage changed: %s", got.Raw)
					}
				})
			}
		})
	}
}

func TestConvertAntigravityResponseToClaudeNonStream_WebSearchFinishReasons(t *testing.T) {
	request := []byte(`{"model":"gemini-3.8-flash-high","tools":[{"type":"web_search_20250305","name":"web_search"}]}`)
	translated := []byte(`{"model":"gemini-3.8-flash-high","request":{"tools":[{"googleSearch":{}}]}}`)
	for _, tt := range []struct{ reason, want string }{
		{reason: "SAFETY", want: "refusal"},
		{reason: "MAX_TOKENS", want: "max_tokens"},
		{reason: "STOP", want: "end_turn"},
	} {
		t.Run(tt.reason, func(t *testing.T) {
			raw := []byte(fmt.Sprintf(`{"response":{"candidates":[{"content":{"parts":[{"text":"Partial grounded answer."}]},"groundingMetadata":{"webSearchQueries":["query"],"groundingChunks":[{"web":{"uri":"https://example.com","title":"Example"}}]},"finishReason":%q}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"totalTokenCount":14}}}`, tt.reason))
			response := ConvertAntigravityResponseToClaudeNonStream(context.Background(), "gemini-3.8-flash-high", request, translated, raw, nil)
			if got := ojson.GetBytes(response, "stop_reason").String(); got != tt.want {
				t.Fatalf("grounded stop_reason = %q, want %q: %s", got, tt.want, response)
			}
			if got := ojson.GetBytes(response, "usage.server_tool_use.web_search_requests").Int(); got != 1 {
				t.Fatalf("web_search_requests = %d, want 1: %s", got, response)
			}
		})
	}
}

func TestConvertAntigravityResponseToClaudeStream_WaitsForNonEmptyFinishReason(t *testing.T) {
	request := []byte(`{"model":"gemini-3.8-flash-high"}`)
	for _, reason := range []string{`""`, `" "`, `null`, `123`, `"0"`, `"finish_reason_unspecified"`, `" CONTINUATION "`} {
		t.Run(reason, func(t *testing.T) {
			first := []byte(fmt.Sprintf(`{"response":{"candidates":[{"content":{"parts":[{"text":"First. "}]},"finishReason":%s}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4}}}`, reason))
			last := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Last."}]},"finishReason":"MAX_TOKENS"}]}}`)
			var state any
			output := bytes.Join(ConvertAntigravityResponseToClaude(t.Context(), "gemini-3.8-flash-high", request, request, first, &state), nil)
			for _, event := range antigravityClaudeStreamEvents(t, output) {
				switch event.Get("type").String() {
				case "content_block_stop", "message_delta", "message_stop":
					t.Fatalf("frame closed the stream prematurely: %s", event.Raw)
				}
			}
			output = append(output, bytes.Join(ConvertAntigravityResponseToClaude(t.Context(), "gemini-3.8-flash-high", request, request, last, &state), nil)...)
			var text strings.Builder
			var stopReason string
			stops := 0
			for _, event := range antigravityClaudeStreamEvents(t, output) {
				switch event.Get("type").String() {
				case "content_block_delta":
					text.WriteString(event.Get("delta.text").String())
				case "message_delta":
					stopReason = event.Get("delta.stop_reason").String()
				case "message_stop":
					stops++
				}
			}
			if text.String() != "First. Last." || stopReason != "max_tokens" || stops != 1 {
				t.Fatalf("text=%q, stop_reason=%q, stops=%d: %s", text.String(), stopReason, stops, output)
			}
			if done := ConvertAntigravityResponseToClaude(t.Context(), "gemini-3.8-flash-high", request, request, []byte("[DONE]"), &state); len(bytes.Join(done, nil)) != 0 {
				t.Fatalf("DONE emitted events after the stream stopped: %q", done)
			}
		})
	}
}

func TestAntigravityClaudeTextFinishesOnTrailingUsage(t *testing.T) {
	const model = "gemini-3.8-flash-high"
	request := []byte(`{"model":"` + model + `"}`)
	var state any
	for _, frame := range []string{
		`{"response":{"candidates":[{"content":{"parts":[{"text":"Last."}]},"finishReason":"MAX_TOKENS"}]}}`,
		`{"response":{"usageMetadata":null,"cpaUsageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":4}}}`,
		`{"response":{"usageMetadata":{"candidatesTokenCount":"0"}}}`,
	} {
		chunks := ConvertAntigravityResponseToClaude(t.Context(), model, request, request, []byte(frame), &state)
		for _, event := range antigravityClaudeStreamEvents(t, bytes.Join(chunks, nil)) {
			switch event.Get("type").String() {
			case "content_block_stop", "message_delta", "message_stop":
				t.Fatalf("stream ended before valid standard usage: %s", event.Raw)
			}
		}
	}

	usage := []byte(`{"response":{"usageMetadata":{"candidatesTokenCount":0}}}`)
	chunks := ConvertAntigravityResponseToClaude(t.Context(), model, request, request, usage, &state)
	events := antigravityClaudeStreamEvents(t, bytes.Join(chunks, nil))
	if len(events) != 3 || events[0].Get("type").String() != "content_block_stop" ||
		events[1].Get("type").String() != "message_delta" || events[2].Get("type").String() != "message_stop" {
		t.Fatalf("trailing usage did not close the text and message in order: %s", bytes.Join(chunks, nil))
	}
	delta := events[1]
	if delta.Get("delta.stop_reason").String() != "max_tokens" || delta.Get("usage.input_tokens").Int() != 6 ||
		delta.Get("usage.output_tokens").Type != ojson.Number || delta.Get("usage.output_tokens").Int() != 0 ||
		delta.Get("usage.cache_read_input_tokens").Int() != 4 {
		t.Fatalf("trailing usage did not retain the stop reason and accumulated counts: %s", delta.Raw)
	}
	if done := ConvertAntigravityResponseToClaude(t.Context(), model, request, request, []byte("[DONE]"), &state); len(bytes.Join(done, nil)) != 0 {
		t.Fatalf("DONE emitted events after the stream stopped: %q", done)
	}
}

func TestAntigravityClaudeDefersContinuationSignatureUntilToolCloses(t *testing.T) {
	signature := testGeminiEPrefixSignature(t)
	request := []byte(`{"model":"gemini-3.8-flash-high"}`)
	toolFrames := []string{
		`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{ "query":"go" }}}]}}]}}`,
		`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"page":2}},"thoughtSignature":"` + signature + `"}]}}]}}`,
		`{"response":{"candidates":[{"finishReason":"STOP"}]}}`,
		`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"args":null}},{"functionCall":{"args":{ }}},{"functionCall":{"args":{"limit":10}}}]}}]}}`,
	}
	for _, tc := range []struct {
		name     string
		followUp string
	}{
		{"follow-up text", `{"response":{"candidates":[{"content":{"parts":[{"text":"Done."}]},"finishReason":"STOP"}]}}`},
		{"follow-up thinking", `{"response":{"candidates":[{"content":{"parts":[{"text":"Next step.","thought":true}]},"finishReason":"STOP"}]}}`},
		{"finish with usage", `{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}}`},
		{"eof", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chunks := append([]string(nil), toolFrames...)
			if tc.followUp != "" {
				chunks = append(chunks, tc.followUp)
			}
			chunks = append(chunks, "[DONE]")
			var param any
			var output []byte
			for _, chunk := range chunks {
				events := ConvertAntigravityResponseToClaude(t.Context(), "gemini-3.8-flash-high", request, request, []byte(chunk), &param)
				output = append(output, bytes.Join(events, nil)...)
			}
			var input strings.Builder
			var closed bool
			var toolCount int
			var gotCarrier string
			for _, event := range antigravityClaudeStreamEvents(t, output) {
				index := event.Get("index").Int()
				switch event.Get("type").String() {
				case "content_block_start":
					if event.Get("content_block.type").String() == "tool_use" {
						toolCount++
					}
				case "content_block_stop":
					if index == 0 {
						closed = true
					}
				case "content_block_delta":
					switch event.Get("delta.type").String() {
					case "input_json_delta":
						fragment := event.Get("delta.partial_json").String()
						if index != 0 || closed || fragment == "" {
							t.Fatalf("unexpected tool input delta: %s", event.Raw)
						}
						input.WriteString(fragment)
					case "signature_delta":
						if index != 1 || !closed {
							t.Fatalf("signature must follow the tool block: %s", event.Raw)
						}
						gotCarrier = event.Get("delta.signature").String()
					}
				}
			}
			if toolCount != 1 || !closed || gotCarrier != encodeGeminiClaudeCarrierSignature(signature, geminiClaudeCarrierPrevious, geminiClaudeCarrierFunction) {
				t.Fatalf("expected one tool block followed by its signature carrier: %s", output)
			}
			args := input.String()
			if !ojson.Valid(args) || ojson.Get(args, "query").String() != "go" || ojson.Get(args, "page").Int() != 2 || ojson.Get(args, "limit").Int() != 10 {
				t.Fatalf("invalid merged tool input: %q", args)
			}
		})
	}
}

func TestAntigravityClaudeAcceptsLateToolSignatureAfterUsage(t *testing.T) {
	const signature = "EjQKMgEMOdbHO0Gd+c9Mxk4ELwPGbpCEcp2mFfYYLix2UVtBH3fL8GECc4+JITVnHF4qZDsA"
	request := []byte(`{"model":"gemini-3.8-flash-high"}`)
	chunks := []string{
		`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{"query":"go"}}}]}}],"cpaUsageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":7}}}`,
		`{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":null}}`,
		`{"response":{"usageMetadata":{"cachedContentTokenCount":null,"thoughtsTokenCount":2,"totalTokenCount":16}}}`,
		`{"response":{"candidates":[{"content":{"parts":[{"thoughtSignature":"","thought_signature":"` + signature + `"}]}}]}}`,
		"[DONE]", "[DONE]",
	}
	var param any
	var output []byte
	for _, chunk := range chunks {
		out := ConvertAntigravityResponseToClaude(t.Context(), "gemini-3.8-flash-high", request, request, []byte(chunk), &param)
		output = append(output, bytes.Join(out, nil)...)
	}
	var gotSignature string
	stopped := false
	for _, event := range antigravityClaudeStreamEvents(t, output) {
		if stopped {
			t.Fatalf("event followed message_stop: %s", event.Raw)
		}
		switch event.Get("type").String() {
		case "content_block_delta":
			if event.Get("delta.type").String() == "signature_delta" {
				gotSignature = event.Get("delta.signature").String()
			}
		case "message_delta":
			if event.Get("usage.input_tokens").Int() != 3 || event.Get("usage.output_tokens").Int() != 6 ||
				event.Get("usage.cache_read_input_tokens").Int() != 7 {
				t.Fatalf("usage-only frame was lost: %s", event.Raw)
			}
		case "message_stop":
			stopped = true
		}
	}
	if !stopped || gotSignature != encodeGeminiClaudeCarrierSignature(signature, geminiClaudeCarrierPrevious, geminiClaudeCarrierFunction) {
		t.Fatalf("expected deferred signature before message_stop: %s", output)
	}

	for _, tc := range []struct {
		usage string
		want  ojson.Type
	}{
		{`"usageMetadata":null`, ojson.Null},
		{`"usageMetadata":null,"cpaUsageMetadata":{"promptTokenCount":0}`, ojson.Number},
	} {
		raw := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{}}},{"thoughtSignature":"","thought_signature":"` + signature + `"}]},"finishReason":"STOP"}],` + tc.usage + `}}`)
		out := ConvertAntigravityResponseToClaudeNonStream(t.Context(), "gemini-3.8-flash-high", request, request, raw, nil)
		if got := ojson.GetBytes(out, "usage.input_tokens"); got.Type != tc.want || got.Int() != 0 {
			t.Errorf("usage input_tokens = %s for upstream usage %s", got.Raw, tc.usage)
		}
		if got := ojson.GetBytes(out, "content.1.signature").Str; got != gotSignature {
			t.Errorf("expected the same tool signature carrier in JSON: %s", out)
		}
	}
}

func TestAntigravityClaudeParameterlessContinuationEmitsOneInputDelta(t *testing.T) {
	request := []byte(`{"model":"gemini-3.8-flash-high","tools":[{"name":"lookup","input_schema":{"type":"object","properties":{},"additionalProperties":false}}]}`)
	chunks := []string{
		`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{"reason":"first"}}}]}}]}}`,
		`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"reason":"second"}}}]},"finishReason":"STOP"}]}}`,
		"[DONE]",
	}
	var param any
	var inputDeltas []string
	for _, chunk := range chunks {
		out := ConvertAntigravityResponseToClaude(t.Context(), "gemini-3.8-flash-high", request, request, []byte(chunk), &param)
		for _, event := range antigravityClaudeStreamEvents(t, bytes.Join(out, nil)) {
			if event.Get("delta.type").String() == "input_json_delta" {
				inputDeltas = append(inputDeltas, event.Get("delta.partial_json").String())
			}
		}
	}
	if len(inputDeltas) != 1 || inputDeltas[0] != "{}" {
		t.Fatalf("parameterless tool emitted input deltas %q, want one empty object", inputDeltas)
	}
}

func TestConvertAntigravityResponseToClaudeStream_WebSearchBufferDrainsOnDone(t *testing.T) {
	request := []byte(`{"model":"gemini-3.8-flash-high","tools":[{"type":"web_search_20250305","name":"web_search"}]}`)
	translated := []byte(`{"model":"gemini-3.8-flash-high","request":{"tools":[{"googleSearch":{}}]}}`)
	raw := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Direct answer without grounding."}]},"finishReason":""}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"totalTokenCount":14}}}`)
	var state any
	output := bytes.Join(ConvertAntigravityResponseToClaude(context.Background(), "gemini-3.8-flash-high", request, translated, raw, &state), nil)
	for _, event := range antigravityClaudeStreamEvents(t, output) {
		if event.Get("type").String() == "message_stop" || event.Get("delta.type").String() == "text_delta" {
			t.Fatalf("flushed before [DONE]: %s", event.Raw)
		}
	}
	output = append(output, bytes.Join(ConvertAntigravityResponseToClaude(context.Background(), "gemini-3.8-flash-high", request, translated, []byte("[DONE]"), &state), nil)...)
	var text strings.Builder
	var stopReason string
	for _, event := range antigravityClaudeStreamEvents(t, output) {
		if event.Get("delta.type").String() == "text_delta" {
			text.WriteString(event.Get("delta.text").String())
		}
		if event.Get("type").String() == "message_delta" {
			stopReason = event.Get("delta.stop_reason").String()
		}
	}
	if text.String() != "Direct answer without grounding." || stopReason != "end_turn" {
		t.Fatalf("buffered response lost: text=%q, stop_reason=%q: %s", text.String(), stopReason, output)
	}
}

func TestConvertAntigravityResponseToClaude_WebSearchPreservesUncitedText(t *testing.T) {
	const model = "gemini-3.8-flash-high"
	const answer = "Has source. No index. Empty URL. Tail."
	request := []byte(`{"model":"gemini-3.8-flash-high","tools":[{"type":"web_search_20250305","name":"web_search"}]}`)
	translated := []byte(`{"model":"gemini-3.8-flash-high","request":{"tools":[{"googleSearch":{}}]}}`)
	raw := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"` + answer + `"}]},"groundingMetadata":{"groundingChunks":[{"web":{"uri":"https://example.com","title":"Example"}},{"web":{"uri":" "}}],"groundingSupports":[{"segment":{"startIndex":0,"endIndex":11},"groundingChunkIndices":[0]},{"segment":{"startIndex":12,"endIndex":21},"groundingChunkIndices":[99]},{"segment":{"startIndex":22,"endIndex":32},"groundingChunkIndices":[1]}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4}}}`)

	t.Run("non-stream", func(t *testing.T) {
		output := ConvertAntigravityResponseToClaudeNonStream(t.Context(), model, request, translated, raw, nil)
		var text strings.Builder
		var citations []ojson.Result
		for _, block := range ojson.GetBytes(output, "content").Array() {
			if block.Get("type").String() == "text" {
				text.WriteString(block.Get("text").String())
				citations = append(citations, block.Get("citations").Array()...)
			}
		}
		if text.String() != answer || len(citations) != 1 || citations[0].Get("url").String() != "https://example.com" || citations[0].Get("cited_text").String() != "Has source." {
			t.Fatalf("text or citations changed: %s", output)
		}
	})
	t.Run("stream", func(t *testing.T) {
		var state any
		output := bytes.Join(ConvertAntigravityResponseToClaude(t.Context(), model, request, translated, raw, &state), nil)
		var text strings.Builder
		var citations []ojson.Result
		for _, event := range antigravityClaudeStreamEvents(t, output) {
			switch event.Get("delta.type").String() {
			case "text_delta":
				text.WriteString(event.Get("delta.text").String())
			case "citations_delta":
				citations = append(citations, event.Get("delta.citation"))
			}
		}
		if text.String() != answer || len(citations) != 1 || citations[0].Get("url").String() != "https://example.com" || citations[0].Get("cited_text").String() != "Has source." {
			t.Fatalf("text or citations changed: %s", output)
		}
	})
}

func antigravityClaudeStreamEvents(t *testing.T, output []byte) []ojson.Result {
	t.Helper()
	var events []ojson.Result
	for _, frame := range bytes.Split(output, []byte("\n\n")) {
		for _, line := range bytes.Split(frame, []byte("\n")) {
			if !bytes.HasPrefix(line, []byte("data: ")) {
				continue
			}
			payload := bytes.TrimPrefix(line, []byte("data: "))
			if !ojson.ValidBytes(payload) {
				t.Fatalf("invalid SSE JSON: %s", payload)
			}
			events = append(events, ojson.ParseBytes(payload))
		}
	}
	return events
}

func TestConvertClaudeRequestToAntigravity_RefusesAnyEmptiedUserTurn(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		wantType string
	}{
		{
			name:     "history then attachment only",
			input:    `{"model":"m","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":[{"type":"text","text":"hi"}]},{"role":"user","content":[` + userTurnUpload + `]}]}`,
			wantType: "container_upload",
		},
		{
			name:     "system prompt and system reminder",
			input:    `{"model":"m","system":"sys","messages":[{"role":"system","content":"reminder"},{"role":"user","content":[` + userTurnUpload + `]}]}`,
			wantType: "container_upload",
		},
		{
			name:     "emptied turn before a later text turn",
			input:    `{"model":"m","messages":[{"role":"user","content":[` + userTurnUpload + `]},{"role":"assistant","content":[{"type":"text","text":"ok"}]},{"role":"user","content":"next"}]}`,
			wantType: "container_upload",
		},
		{
			name:     "document without bytes",
			input:    `{"model":"m","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":[{"type":"document","source":{"type":"file","file_id":"file-1"}}]}]}`,
			wantType: "document",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := convertClaudeRequestToAntigravity("m", []byte(tc.input), false)
			var unsupported *translatorcommon.UnsupportedPartError
			if !errors.As(err, &unsupported) || unsupported.Type != tc.wantType || unsupported.StatusCode() != 400 {
				t.Fatalf("err = %v, want unsupported content part: %s; body = %s", err, tc.wantType, body)
			}
			if got, want := err.Error(), "unsupported content part: "+tc.wantType; got != want {
				t.Fatalf("error text = %q, want %q", got, want)
			}
			if !ojson.ValidBytes(body) {
				t.Fatalf("body is not JSON: %q", body)
			}
		})
	}
}

func TestConvertClaudeRequestToAntigravity_KeepsTurnWithTextBesideAttachment(t *testing.T) {
	input := []byte(`{"model":"m","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":[{"type":"text","text":"keep me"},` + userTurnUpload + `]}]}`)
	body, err := convertClaudeRequestToAntigravity("m", input, false)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if got := ojson.GetBytes(body, "request.contents.2.parts.0.text").String(); got != "keep me" {
		t.Fatalf("text was lost: %s", body)
	}
}

func TestConvertClaudeRequestToAntigravity_Base64DocumentBecomesInlineData(t *testing.T) {
	input := []byte(`{"model":"m","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}]}]}`)
	body, err := convertClaudeRequestToAntigravity("m", input, false)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	inlineData := ojson.GetBytes(body, "request.contents.2.parts.0.inlineData")
	if inlineData.Get("mimeType").String() != "application/pdf" || inlineData.Get("data").String() != "JVBERi0xLjQK" {
		t.Fatalf("inlineData = %s, body = %s", inlineData.Raw, body)
	}
}

func TestConvertClaudeRequestToAntigravity_ExportedWrapperKeepsAJSONBody(t *testing.T) {
	input := []byte(`{"model":"m","messages":[{"role":"user","content":[` + userTurnUpload + `]}]}`)
	if body, _ := ConvertClaudeRequestToAntigravity("m", input, false); !ojson.ValidBytes(body) {
		t.Fatalf("body is not JSON: %q", body)
	}
}

func TestClaudeToAntigravityRegistryCarriesTheRefusal(t *testing.T) {
	input := []byte(`{"model":"m","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":[` + userTurnUpload + `]}]}`)
	envelope := newRequestEnvelope(ConvertClaudeRequestToAntigravity("m", input, false))
	var unsupported *translatorcommon.UnsupportedPartError
	if !errors.As(envelope.Err, &unsupported) || unsupported.Type != "container_upload" {
		t.Fatalf("envelope.Err = %v, body = %s", envelope.Err, envelope.Body)
	}
}

// claudeImageTurnToAntigravity translates a conversation of two history turns followed by a final user
// turn holding the given content parts.
func claudeImageTurnToAntigravity(finalContent string) requestEnvelope {
	input := `{"model":"m","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":[` + finalContent + `]}]}`
	return newRequestEnvelope(ConvertClaudeRequestToAntigravity("m", []byte(input), false))
}

func requireImageRefusal(t *testing.T, envelope requestEnvelope) {
	t.Helper()
	var unsupported *translatorcommon.UnsupportedPartError
	if !errors.As(envelope.Err, &unsupported) || unsupported.Type != "image" || unsupported.StatusCode() != 400 {
		t.Fatalf("envelope.Err = %v, want unsupported content part: image; body = %s", envelope.Err, envelope.Body)
	}
	if got, want := envelope.Err.Error(), "unsupported content part: image"; got != want {
		t.Fatalf("error text = %q, want %q", got, want)
	}
}

func TestClaudeToAntigravityUnrepresentableImageOnlyTurnIsRefused(t *testing.T) {
	cases := map[string]string{
		"url source":   `{"type":"url","url":"https://example.test/a.png"}`,
		"file source":  `{"type":"file","file_id":"file-1"}`,
		"missing data": `{"type":"base64","media_type":"image/png"}`,
	}
	for name, source := range cases {
		t.Run(name, func(t *testing.T) {
			requireImageRefusal(t, claudeImageTurnToAntigravity(`{"type":"image","source":`+source+`}`))
		})
	}
}

func TestClaudeToAntigravityUnrepresentableImageBesideTextStillSucceeds(t *testing.T) {
	for _, source := range []string{`{"type":"url","url":"https://example.test/a.png"}`, `{"type":"file","file_id":"file-1"}`} {
		envelope := claudeImageTurnToAntigravity(`{"type":"text","text":"keep me"},{"type":"image","source":` + source + `}`)
		if envelope.Err != nil {
			t.Fatalf("envelope.Err = %v, body = %s", envelope.Err, envelope.Body)
		}
		parts := ojson.GetBytes(envelope.Body, "request.contents.2.parts").Array()
		if len(parts) != 1 || parts[0].Get("text").String() != "keep me" {
			t.Fatalf("text was lost or an image leaked: %s", envelope.Body)
		}
	}
}

func TestClaudeToAntigravityEmptyTextDoesNotHideAnUnrepresentableImage(t *testing.T) {
	requireImageRefusal(t, claudeImageTurnToAntigravity(`{"type":"text","text":""},{"type":"image","source":{"type":"url","url":"https://example.test/a.png"}}`))
}

func TestClaudeToAntigravitySkipsEmptySystemAndMessages(t *testing.T) {
	for _, tc := range []struct {
		system string
		count  int64
		text   string
	}{
		{system: `""`},
		{system: `[{"type":"text","text":""},{"type":"text","text":"rules"}]`, count: 1, text: "rules"},
	} {
		input := []byte(`{"system":` + tc.system + `,"messages":[{"role":"user","content":""},{"role":"assistant","content":""},{"role":"user","content":"keep"}]}`)
		body, err := ConvertClaudeRequestToAntigravity("m", input, false)
		if err != nil {
			t.Fatal(err)
		}
		request := ojson.GetBytes(body, "request")
		if request.Get("systemInstruction.parts.#").Int() != tc.count || request.Get("systemInstruction.parts.0.text").String() != tc.text {
			t.Fatalf("system %s produced %s", tc.system, body)
		}
		if request.Get("contents.#").Int() != 1 || request.Get("contents.0.parts.0.text").String() != "keep" {
			t.Fatalf("empty messages survived or visible text was lost: %s", body)
		}
	}
}

func TestClaudeToAntigravityBase64ImageOnlyTurnStaysInlineData(t *testing.T) {
	envelope := claudeImageTurnToAntigravity(`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}`)
	if envelope.Err != nil {
		t.Fatalf("envelope.Err = %v, body = %s", envelope.Err, envelope.Body)
	}
	inlineData := ojson.GetBytes(envelope.Body, "request.contents.2.parts.0.inlineData")
	if inlineData.Get("mimeType").String() != "image/png" || inlineData.Get("data").String() != "aGVsbG8=" {
		t.Fatalf("inlineData = %s, body = %s", inlineData.Raw, envelope.Body)
	}
}

func TestClaudeToAntigravityWhitespaceTextDoesNotHideAnUnrepresentableImage(t *testing.T) {
	for _, text := range []string{"  ", ` \n\t`, `\u00a0`} {
		requireImageRefusal(t, claudeImageTurnToAntigravity(`{"type":"text","text":"`+text+`"},{"type":"image","source":{"type":"file","file_id":"file-1"}}`))
	}
	requireImageRefusal(t, claudeImageTurnToAntigravity(`{"type":"image","source":{"type":"url","url":"https://example.test/a.png"}},{"type":"text","text":"  "}`))
}

func TestClaudeToAntigravityRealTextBesideWhitespaceAndAnImageStillSucceeds(t *testing.T) {
	envelope := claudeImageTurnToAntigravity(`{"type":"text","text":"  "},{"type":"text","text":"keep me"},{"type":"image","source":{"type":"file","file_id":"file-1"}}`)
	if envelope.Err != nil {
		t.Fatalf("envelope.Err = %v, body = %s", envelope.Err, envelope.Body)
	}
	found := false
	for _, part := range ojson.GetBytes(envelope.Body, "request.contents.2.parts").Array() {
		if part.Get("text").String() == "keep me" {
			found = true
		}
	}
	if !found {
		t.Fatalf("text was lost: %s", envelope.Body)
	}
}

// requestEnvelope pairs a converted body with its conversion error, standing in
// for the upstream SDK envelope these tests were written against.
type requestEnvelope struct {
	Body []byte
	Err  error
}

func newRequestEnvelope(body []byte, err error) requestEnvelope {
	return requestEnvelope{Body: body, Err: err}
}

func TestConvertClaudeRequestToAntigravity_PreservesParameterlessToolResultPair(t *testing.T) {
	input := []byte(`{"messages":[
		{"role":"user","content":"What time is it?"},
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"get_time"}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"12:00"}]}
	]}`)
	output, err := ConvertClaudeRequestToAntigravity("claude-sonnet-4-6", input, false)
	if err != nil {
		t.Fatal(err)
	}
	call := ojson.GetBytes(output, "request.contents.1.parts.0.functionCall")
	result := ojson.GetBytes(output, "request.contents.2.parts.0.functionResponse")
	if args := call.Get("args"); !args.IsObject() || len(args.Map()) != 0 {
		t.Fatalf("expected empty function arguments: %s", output)
	}
	if call.Get("id").String() != "toolu_1" || call.Get("name").String() != "get_time" ||
		result.Get("id").String() != "toolu_1" || result.Get("name").String() != "get_time" || result.Get("response.result").String() != "12:00" {
		t.Fatalf("expected matching call and result: %s", output)
	}
}

func TestConvertClaudeRequestToAntigravity_PreservesToolResultErrors(t *testing.T) {
	tests := []struct {
		name         string
		fields       string
		wantResponse string
		wantImage    bool
	}{
		{
			name:         "success_without_flag",
			fields:       `"content":"permission denied"`,
			wantResponse: `{"result":"permission denied"}`,
		},
		{
			name:         "explicit_success",
			fields:       `"is_error":false,"content":{"ok":true}`,
			wantResponse: `{"result":{"ok":true}}`,
		},
		{
			name:         "non_bool_is_error_string_treated_as_success",
			fields:       `"is_error":"true","content":"permission denied"`,
			wantResponse: `{"result":"permission denied"}`,
		},
		{
			name:         "non_bool_is_error_number_treated_as_success",
			fields:       `"is_error":1,"content":"permission denied"`,
			wantResponse: `{"result":"permission denied"}`,
		},
		{
			name:         "failed_string",
			fields:       `"is_error":true,"content":"permission denied"`,
			wantResponse: `{"error":"permission denied"}`,
		},
		{
			name:         "failed_structured_result",
			fields:       `"is_error":true,"content":{"code":"EACCES","retryable":false}`,
			wantResponse: `{"error":{"code":"EACCES","retryable":false}}`,
		},
		{
			name:         "failed_text_and_image",
			fields:       `"is_error":true,"content":[{"type":"text","text":"permission denied"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}]`,
			wantResponse: `{"error":{"type":"text","text":"permission denied"}}`,
			wantImage:    true,
		},
		{
			name:         "failed_image_only_array",
			fields:       `"is_error":true,"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}]`,
			wantResponse: `{"error":""}`,
			wantImage:    true,
		},
		{
			name:         "failed_single_image_object",
			fields:       `"is_error":true,"content":{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}`,
			wantResponse: `{"error":""}`,
			wantImage:    true,
		},
		{
			name:         "failed_multiple_blocks",
			fields:       `"is_error":true,"content":[{"type":"text","text":"first"},{"type":"text","text":"second"}]`,
			wantResponse: `{"error":[{"type":"text","text":"first"},{"type":"text","text":"second"}]}`,
		},
		{
			name:         "incomplete_image_object",
			fields:       `"content":{"type":"image","source":{"type":"base64","media_type":"image/png"}}`,
			wantResponse: `{"result":""}`,
		},
		{
			name:         "incomplete_image_beside_error_text",
			fields:       `"is_error":true,"content":[{"type":"image","source":{"type":"base64","media_type":"image/png"}},{"type":"text","text":"failed"}]`,
			wantResponse: `{"error":{"type":"text","text":"failed"}}`,
		},
		{
			name:         "failed_without_content",
			fields:       `"is_error":true`,
			wantResponse: `{"error":""}`,
		},
		{
			name:         "failed_schema_ref_remains_opaque",
			fields:       `"is_error":true,"content":{"$ref":"#/definitions/Error"}`,
			wantResponse: `{"error":"{\"$ref\":\"#/definitions/Error\"}"}`,
		},
	}

	for _, stream := range []bool{false, true} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("stream=%t/%s", stream, tt.name), func(t *testing.T) {
				input := []byte(fmt.Sprintf(`{"model":"claude-sonnet-4-5","messages":[
					{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"Read","input":{}}]},
					{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1",%s}]}
				]}`, tt.fields))
				output, errTranslate := ConvertClaudeRequestToAntigravity("claude-sonnet-4-5", input, stream)
				if errTranslate != nil {
					t.Fatal(errTranslate)
				}
				if !ojson.ValidBytes(output) {
					t.Fatalf("invalid translated JSON: %s", output)
				}
				response := ojson.GetBytes(output, "request.contents.1.parts.0.functionResponse")
				if response.Get("id").String() != "call_1" || response.Get("name").String() != "Read" {
					t.Fatalf("tool result lost its call identity: %s", response.Raw)
				}
				if got := response.Get("response").Raw; got != tt.wantResponse {
					t.Fatalf("functionResponse.response = %s, want %s", got, tt.wantResponse)
				}
				if tt.wantImage {
					if got := response.Get("parts.0.inlineData").Raw; got != `{"mimeType":"image/png","data":"aGVsbG8="}` {
						t.Fatalf("functionResponse.parts[0].inlineData = %s", got)
					}
				} else if response.Get("parts").Exists() {
					t.Fatalf("unexpected functionResponse.parts: %s", response.Get("parts").Raw)
				}
			})
		}
	}
}

func TestConvertAntigravityResponseToClaudeStream_MalformedFunctionCallEmitsAPIError(t *testing.T) {
	request := []byte(`{"model":"claude-sonnet-4-6"}`)
	for _, tc := range []struct{ name, part, want string }{
		{"empty", `{}`, "error"},
		{"placeholder", `{"functionCall":{}}`, "error"},
		{"empty_args", `{"functionCall":{"args":{}}}`, "error"},
		{"thinking", `{"text":"planning","thought":true}`, "error"},
		{"signature", `{"text":"","thoughtSignature":"opaque-signature"}`, "error"},
		{"whitespace", `{"text":"  "}`, "error"},
		{"text", `{"text":"partial answer"}`, "end_turn"},
		{"tool", `{"functionCall":{"name":"lookup","args":{}}}`, "tool_use"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, split := range []bool{false, true} {
				visible := []byte(`{"response":{"candidates":[{"content":{"parts":[` + tc.part + `]}}]}}`)
				terminal := []byte(`{"response":{"candidates":[{"finishReason":" malformed_function_call "}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":90,"candidatesTokenCount":7,"thoughtsTokenCount":3,"totalTokenCount":110}}}`)
				raw := []byte(`{"response":{"candidates":[{"content":{"parts":[` + tc.part + `]},"finishReason":" malformed_function_call "}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":90,"candidatesTokenCount":7,"thoughtsTokenCount":3,"totalTokenCount":110}}}`)
				response := ConvertAntigravityResponseToClaudeNonStream(context.Background(), "claude-sonnet-4-6", request, request, raw, nil)
				if tc.want == "error" {
					if ojson.GetBytes(response, "error.type").String() != "api_error" {
						t.Fatalf("expected api_error: %s", response)
					}
				} else if ojson.GetBytes(response, "stop_reason").String() != tc.want {
					t.Fatalf("unexpected response: %s", response)
				}
				var state any
				chunks := [][]byte{raw, []byte("[DONE]")}
				if split {
					chunks = [][]byte{visible, terminal, []byte("[DONE]")}
				}
				var output []byte
				for _, chunk := range chunks {
					output = append(output, bytes.Join(ConvertAntigravityResponseToClaude(context.Background(), "claude-sonnet-4-6", request, request, chunk, &state), nil)...)
				}
				errors, stops := 0, 0
				for _, event := range antigravityClaudeStreamEvents(t, output) {
					switch event.Get("type").String() {
					case "error":
						errors++
						if event.Get("error.type").String() != "api_error" {
							t.Fatalf("unexpected error: %s", event.Raw)
						}
					case "message_stop":
						stops++
					case "message_delta":
						if event.Get("delta.stop_reason").String() != tc.want {
							t.Fatalf("unexpected stop reason: %s", event.Raw)
						}
						usage := event.Get("usage")
						if usage.Get("input_tokens").Int() != 10 || usage.Get("output_tokens").Int() != 10 || usage.Get("cache_read_input_tokens").Int() != 90 {
							t.Fatalf("usage changed: %s", event.Raw)
						}
					}
				}
				if tc.want == "error" {
					if errors != 1 || stops != 0 {
						t.Fatalf("expected one error and no stop: %s", output)
					}
					if late := ConvertAntigravityResponseToClaude(context.Background(), "claude-sonnet-4-6", request, request, visible, &state); len(late) != 0 {
						t.Fatalf("unexpected events after error: %s", bytes.Join(late, nil))
					}
				} else if errors != 0 || stops != 1 {
					t.Fatalf("expected one stop and no error: %s", output)
				}
			}
		})
	}
}

func TestClaudeToAntigravityDocumentTextAndContentSources(t *testing.T) {
	envelope := claudeImageTurnToAntigravity(`{"type":"document","title":"note.txt","context":"secret note","source":{"type":"text","media_type":"text/plain","data":"Secret codeword: ORANGE-42"}},{"type":"text","text":"What is the secret codeword?"}`)
	if envelope.Err != nil {
		t.Fatalf("envelope.Err = %v, body = %s", envelope.Err, envelope.Body)
	}
	parts := ojson.GetBytes(envelope.Body, "request.contents.2.parts").Array()
	if len(parts) != 2 {
		t.Fatalf("got %d parts, want 2: %s", len(parts), envelope.Body)
	}
	docText := parts[0].Get("text").String()
	if !strings.Contains(docText, "note.txt") || !strings.Contains(docText, "secret note") || !strings.Contains(docText, "ORANGE-42") {
		t.Fatalf("document text was dropped or missing metadata: %q", docText)
	}

	contentEnv := claudeImageTurnToAntigravity(`{"type":"document","title":"bundle","context":"mixed","source":{"type":"content","content":[{"type":"text","text":"inside doc"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}]}}`)
	if contentEnv.Err != nil {
		t.Fatalf("content document err = %v, body = %s", contentEnv.Err, contentEnv.Body)
	}
	var sawText, sawImage bool
	for _, p := range ojson.GetBytes(contentEnv.Body, "request.contents.2.parts").Array() {
		if strings.Contains(p.Get("text").String(), "inside doc") {
			sawText = true
		}
		if p.Get("inlineData.mimeType").String() == "image/png" && p.Get("inlineData.data").String() == "aGVsbG8=" {
			sawImage = true
		}
	}
	if !sawText || !sawImage {
		t.Fatalf("content document lost parts (sawText=%v, sawImage=%v): %s", sawText, sawImage, contentEnv.Body)
	}

	emptyTextEnv := claudeImageTurnToAntigravity(`{"type":"document","title":"empty.txt","source":{"type":"text","media_type":"text/plain","data":"  "}}`)
	var unsupported *translatorcommon.UnsupportedPartError
	if !errors.As(emptyTextEnv.Err, &unsupported) || unsupported.Type != "document" || unsupported.StatusCode() != 400 {
		t.Fatalf("empty text document err = %v, want unsupported document; body = %s", emptyTextEnv.Err, emptyTextEnv.Body)
	}

	badContentEnv := claudeImageTurnToAntigravity(`{"type":"document","title":"bad","source":{"type":"content","content":[{"type":"image","source":{"type":"file","file_id":"f1"}}]}}`)
	if !errors.As(badContentEnv.Err, &unsupported) || unsupported.Type != "image" || unsupported.StatusCode() != 400 {
		t.Fatalf("unrepresentable content image err = %v, want unsupported image; body = %s", badContentEnv.Err, badContentEnv.Body)
	}
}

func TestConvertClaudeRequestToAntigravity_ToolResultDocumentExtractedToParts(t *testing.T) {
	tests := []struct {
		name       string
		content    string
		wantResult string
	}{
		{
			name:       "array text and pdf document",
			content:    `[{"type":"text","text":"Loaded sample.pdf"},{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}]`,
			wantResult: "Loaded sample.pdf",
		},
		{
			name:    "array pdf document only",
			content: `[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}]`,
		},
		{
			name:    "object pdf document",
			content: `{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := []byte(fmt.Sprintf(`{
				"model": "claude-sonnet-4-6",
				"messages": [
					{"role": "assistant", "content": [{"type": "tool_use", "id": "call_pdf", "name": "read_file", "input": {}}]},
					{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "call_pdf", "content": %s}]}
				]
			}`, tt.content))

			output, err := ConvertClaudeRequestToAntigravity("claude-sonnet-4-6", input, false)
			if err != nil {
				t.Fatalf("ConvertClaudeRequestToAntigravity failed: %v", err)
			}
			fr := ojson.GetBytes(output, "request.contents.1.parts.0.functionResponse")
			if !fr.Exists() {
				t.Fatalf("functionResponse missing: %s", output)
			}
			pdf := fr.Get("parts.0.inlineData")
			if pdf.Get("mimeType").String() != "application/pdf" || pdf.Get("data").String() != "JVBERi0xLjQK" {
				t.Fatalf("functionResponse.parts[0].inlineData = %s, want pdf inlineData; fr=%s", pdf.Raw, fr.Raw)
			}
			if strings.Contains(fr.Get("response.result").Raw, "JVBERi0xLjQK") {
				t.Fatalf("base64 PDF leaked into response.result: %s", fr.Get("response.result").Raw)
			}
			if tt.wantResult == "" {
				if fr.Get("response.result").String() != "" {
					t.Fatalf("response.result = %s, want empty string", fr.Get("response.result").Raw)
				}
			} else if got := fr.Get("response.result.text").String(); got != tt.wantResult {
				t.Fatalf("response.result.text = %q, want %q (raw=%s)", got, tt.wantResult, fr.Get("response.result").Raw)
			}
		})
	}
}

func TestConvertAntigravityResponseToClaudeStream_MessageStartExcludesCachedTokens(t *testing.T) {
	request := []byte(`{"model":"claude-sonnet-4-6"}`)
	for name, chunk := range map[string]string{
		"terminal usageMetadata": `{"response":{"candidates":[{"content":{"parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":90,"candidatesTokenCount":5,"totalTokenCount":105},"responseId":"r1"}}`,
		"cpaUsageMetadata":       `{"response":{"candidates":[{"content":{"parts":[{"text":"hi"}]}}],"cpaUsageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":90,"candidatesTokenCount":5,"totalTokenCount":105},"responseId":"r1"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var param any
			out := bytes.Join(ConvertAntigravityResponseToClaude(context.Background(), "claude-sonnet-4-6", request, request, []byte(chunk), &param), nil)
			start := sseEventPayloads(t, out, "message_start")
			if len(start) != 1 {
				t.Fatalf("message_start events = %d, want 1: %s", len(start), out)
			}
			usage := start[0].Get("message.usage")
			if usage.Get("input_tokens").Int() != 10 || usage.Get("cache_read_input_tokens").Int() != 90 || usage.Get("output_tokens").Int() != 5 {
				t.Fatalf("message_start usage = %s, want input 10, cache_read 90, output 5", usage.Raw)
			}
		})
	}
}

func TestConvertAntigravityResponseToClaude_ToolUseIDs(t *testing.T) {
	request := []byte(`{"model":"claude-sonnet-4-6"}`)
	response := func(id string) []byte {
		return []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{` + id + `"name":"read_file","args":{"path":"a.go"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2},"responseId":"r1"}}`)
	}
	nonStreamID := func(raw []byte) string {
		return ojson.GetBytes(ConvertAntigravityResponseToClaudeNonStream(context.Background(), "claude-sonnet-4-6", request, request, raw, nil), "content.0.id").String()
	}

	if got := nonStreamID(response(`"id":"toolu_vrtx_01AAA",`)); got != "toolu_vrtx_01AAA" {
		t.Fatalf("non-stream tool_use id = %q, want upstream id", got)
	}
	var param any
	stream := bytes.Join(ConvertAntigravityResponseToClaude(context.Background(), "claude-sonnet-4-6", request, request, response(`"id":"toolu_vrtx_01AAA",`), &param), nil)
	if starts := sseEventPayloads(t, stream, "content_block_start"); len(starts) != 1 || starts[0].Get("content_block.id").String() != "toolu_vrtx_01AAA" {
		t.Fatalf("stream tool_use start = %v, want upstream id: %s", starts, stream)
	}
	if got := nonStreamID(response(`"id":"toolu.vrtx:01/CCC",`)); !strings.HasPrefix(got, "toolu_vrtx_01_CCC-") {
		t.Fatalf("sanitized tool_use id = %q, want disambiguated toolu_vrtx_01_CCC- prefix", got)
	}
	first, second := nonStreamID(response("")), nonStreamID(response(""))
	if !strings.HasPrefix(first, "read_file-") || first == second {
		t.Fatalf("fallback tool_use ids = (%q, %q), want unique read_file- ids", first, second)
	}
}

func TestConvertAntigravityResponseToClaudeNonStream_WebSearchGroundingValidity(t *testing.T) {
	request := []byte(`{"model":"gemini-3.1-flash-lite","tools":[{"type":"web_search_20250305","name":"web_search"}]}`)
	translated := []byte(`{"model":"gemini-3.1-flash-lite","request":{"tools":[{"googleSearch":{}}]}}`)
	parts := `[{"text":"Internal reasoning.","thought":true},{"text":"Plain answer."}]`

	for name, grounding := range map[string]string{
		"empty object":           `{}`,
		"null":                   `null`,
		"blank query, empty uri": `{"webSearchQueries":[" "],"groundingChunks":[{"web":{"uri":""}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			raw := []byte(`{"response":{"candidates":[{"content":{"parts":` + parts + `},"groundingMetadata":` + grounding + `,"finishReason":"STOP"}],"responseId":"r1"}}`)
			out := ConvertAntigravityResponseToClaudeNonStream(context.Background(), "gemini-3.1-flash-lite", request, translated, raw, nil)
			if ojson.GetBytes(out, "usage.server_tool_use").Exists() || !strings.Contains(string(out), `"text":"Plain answer."`) {
				t.Fatalf("invalid grounding must fall back to normal parts: %s", out)
			}
		})
	}

	raw := []byte(`{"response":{"candidates":[{"content":{"parts":` + parts + `},"groundingMetadata":{"webSearchQueries":["go"],"groundingChunks":[{"web":{"uri":"https://go.dev","title":"Go"}}]},"finishReason":"STOP"}],"responseId":"r1"}}`)
	out := ConvertAntigravityResponseToClaudeNonStream(context.Background(), "gemini-3.1-flash-lite", request, translated, raw, nil)
	if ojson.GetBytes(out, "usage.server_tool_use.web_search_requests").Int() != 1 {
		t.Fatalf("valid grounding must synthesize web search blocks: %s", out)
	}
	if strings.Contains(string(out), "Internal reasoning.") || !strings.Contains(string(out), "Plain answer.") {
		t.Fatalf("web search text must skip thought parts: %s", out)
	}
}

func TestConvertAntigravityResponseToClaude_EmptyFunctionCallPreservesThoughtSignature(t *testing.T) {
	request := []byte(`{"model":"gemini-3.6-flash-high"}`)
	signature := testGeminiEPrefixSignature(t)
	carrier := encodeGeminiClaudeCarrierSignature(signature, geminiClaudeCarrierNext, geminiClaudeCarrierAny)
	emptyCall := []byte(`{"response":{"candidates":[{"content":{"parts":[{"thoughtSignature":"` + signature + `","functionCall":{}}]},"finishReason":"STOP"}],"responseId":"r1"}}`)

	for name, chunks := range map[string][][]byte{
		"first part":         {emptyCall},
		"after visible text": {[]byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"visible answer"}]}}],"responseId":"r1"}}`), emptyCall},
	} {
		t.Run(name, func(t *testing.T) {
			var param any
			var out []byte
			for _, chunk := range chunks {
				out = append(out, bytes.Join(ConvertAntigravityResponseToClaude(context.Background(), "gemini-3.6-flash-high", request, request, chunk, &param), nil)...)
			}
			if !strings.Contains(string(out), `"type":"signature_delta","signature":"`+carrier+`"`) {
				t.Fatalf("empty function call must keep its signature as a next/any carrier: %s", out)
			}
			if strings.Contains(string(out), `"type":"tool_use"`) {
				t.Fatalf("empty function call must not emit tool_use: %s", out)
			}
		})
	}
}

func sseEventPayloads(t *testing.T, stream []byte, event string) []ojson.Result {
	t.Helper()
	var payloads []ojson.Result
	lines := strings.Split(string(stream), "\n")
	for i, line := range lines {
		if line == "event: "+event && i+1 < len(lines) {
			payloads = append(payloads, ojson.Parse(strings.TrimPrefix(lines[i+1], "data: ")))
		}
	}
	return payloads
}

func TestConvertClaudeRequestToAntigravity_AlignsSplitOutOfOrderParallelToolResults(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gemini-4-neon",
		"messages": [
			{"role": "user", "content": "Run bash and read"},
			{"role": "assistant", "content": [
				{"type": "tool_use", "id": "call_bash_19", "name": "Bash", "input": {"cmd": "pwd"}},
				{"type": "tool_use", "id": "call_read_20", "name": "Read", "input": {"file_path": "main.go"}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "call_read_20", "content": "package main"}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "call_bash_19", "content": "/workspace"}
			]}
		]
	}`)

	for _, model := range []string{"gemini-4-neon", "claude-sonnet-4-6"} {
		t.Run(model, func(t *testing.T) {
			output, err := ConvertClaudeRequestToAntigravity(model, inputJSON, false)
			if err != nil {
				t.Fatalf("ConvertClaudeRequestToAntigravity(%s) error = %v", model, err)
			}
			respParts := ojson.GetBytesNoCopy(output, "request.contents.2.parts").Array()
			if len(respParts) != 2 {
				t.Fatalf("response parts length = %d, want 2; output=%s", len(respParts), output)
			}
			if got := respParts[0].Get("functionResponse.id").String(); got != "call_bash_19" {
				t.Fatalf("parts[0].functionResponse.id = %q, want call_bash_19; output=%s", got, output)
			}
			if got := respParts[1].Get("functionResponse.id").String(); got != "call_read_20" {
				t.Fatalf("parts[1].functionResponse.id = %q, want call_read_20; output=%s", got, output)
			}
			if errPairing := internalsignature.ValidateGeminiFunctionCallPairing(output); errPairing != nil {
				t.Fatalf("ValidateGeminiFunctionCallPairing failed: %v; output=%s", errPairing, output)
			}
		})
	}
}
