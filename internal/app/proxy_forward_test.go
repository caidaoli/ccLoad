package app

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"ccLoad/internal/anthropicauth"
	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	"ccLoad/internal/protocol/builtin"
	cliproxyregistry "ccLoad/internal/protocol/cliproxy/registry"
	"ccLoad/internal/util"

	"github.com/andybalholm/brotli"
	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
	"github.com/tidwall/gjson"
)

func runHandleSuccessResponse(t *testing.T, body string, headers http.Header, isStreaming bool, upstreamProtocol string) (*fwResult, string) {
	t.Helper()

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     headers,
	}

	reqCtx := &requestContext{
		ctx:         context.Background(),
		startTime:   time.Now(),
		isStreaming: isStreaming,
	}

	rec := newRecorder()
	s := newTestServer(&Server{})

	cfg := &model.Config{ID: 1}
	res, _, err := s.handleResponse(reqCtx, resp, rec, upstreamProtocol, cfg, "sk-test", nil)
	if err != nil {
		t.Fatalf("handleResponse returned error: %v", err)
	}

	return res, rec.Body.String()
}

func TestReadSSEPrefixThroughFirstEventReturnsTailWithoutEOF(t *testing.T) {
	data := []byte("event: response.created\ndata: {\"type\":\"response.created\"}\nevent: response.completed\ndata: {\"type\":\"response.completed\"}\n\nTAIL")
	r := &prefixBurstThenErrorReader{data: data}
	got, err := readSSEPrefixThroughFirstEvent(wrapCodexSSEBody(io.NopCloser(r)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(got, []byte("TAIL")) {
		t.Fatalf("prefix lost tail: got %q", got)
	}
	if !bytes.Contains(got, []byte("}\n\nevent: response.completed")) {
		t.Fatalf("framing repair missing from prefix: %q", got)
	}
}

func TestResponseIsSSEAcceptsHeartbeatAndBOMPrefix(t *testing.T) {
	input := "\xef\xbb\xbf : ping\nevent: response.created\ndata: {}\n\n"
	resp := &http.Response{
		Header: http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
		Body: &chunkedProbeReadCloser{chunks: [][]byte{
			[]byte("\xef"), []byte("\xbb\xbf : ping"), []byte("\nevent:"), []byte(" response.created\ndata: {}\n\n"),
		}},
	}
	if !responseIsSSE(resp, true) {
		t.Fatal("responseIsSSE() rejected BOM/heartbeat-prefixed SSE")
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read restored body: %v", err)
	}
	if string(got) != input {
		t.Fatalf("response probe changed body: got %q, want %q", got, input)
	}
}

type chunkedProbeReadCloser struct {
	chunks [][]byte
}

func (r *chunkedProbeReadCloser) Read(p []byte) (int, error) {
	if len(r.chunks) == 0 {
		return 0, io.EOF
	}
	chunk := r.chunks[0]
	r.chunks = r.chunks[1:]
	return copy(p, chunk), nil
}

func (*chunkedProbeReadCloser) Close() error { return nil }

type probeErrorReadCloser struct {
	data []byte
	err  error
	done bool
}

func (r *probeErrorReadCloser) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	r.done = true
	return copy(p, r.data), r.err
}

func (*probeErrorReadCloser) Close() error { return nil }

func TestResponseIsSSEPreservesProbeReadError(t *testing.T) {
	tests := []struct {
		name string
		data string
	}{
		{name: "data and error", data: "event: response.created\ndata: {}\n"},
		{name: "error without data"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			readErr := errors.New("upstream probe failed")
			resp := &http.Response{
				Header: http.Header{"Content-Type": []string{"text/plain"}},
				Body:   &probeErrorReadCloser{data: []byte(tc.data), err: readErr},
			}
			_ = responseIsSSE(resp, true)
			got, err := io.ReadAll(resp.Body)
			if !errors.Is(err, readErr) {
				t.Fatalf("restored body error=%v, want %v", err, readErr)
			}
			if string(got) != tc.data {
				t.Fatalf("restored body=%q, want %q", got, tc.data)
			}
		})
	}
}

var errUnexpectedPrefixRead = errors.New("readSSEPrefixThroughFirstEvent read past the first chunk")

type prefixBurstThenErrorReader struct {
	data []byte
	sent bool
}

func (r *prefixBurstThenErrorReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		return copy(p, r.data), nil
	}
	return 0, errUnexpectedPrefixRead
}

func parseCodexResponseEventTypes(t *testing.T, body string) []string {
	t.Helper()
	normalized := strings.ReplaceAll(body, "\r\n", "\n")
	trimmed := strings.TrimSuffix(normalized, "\n\n")
	if trimmed == "" {
		return nil
	}
	frames := strings.Split(trimmed, "\n\n")
	got := make([]string, 0, len(frames))
	for _, frame := range frames {
		var eventName, dataLine string
		for line := range strings.SplitSeq(frame, "\n") {
			switch {
			case strings.HasPrefix(line, ":"):
				continue
			case strings.HasPrefix(line, "event: "):
				eventName = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				dataLine = strings.TrimPrefix(line, "data: ")
			}
		}
		if eventName == "" || dataLine == "" {
			t.Fatalf("incomplete Codex SSE frame %q", frame)
		}
		var payload struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(dataLine), &payload); err != nil {
			t.Fatalf("frame %q has invalid data JSON: %v", frame, err)
		}
		if payload.Type != eventName {
			t.Fatalf("event/type mismatch: event=%q type=%q", eventName, payload.Type)
		}
		got = append(got, eventName)
	}
	return got
}

func TestResponseIsSSERejectsCommentOnlyPrefix(t *testing.T) {
	resp := &http.Response{
		Header: http.Header{"Content-Type": []string{"text/plain"}},
		Body:   io.NopCloser(strings.NewReader(": ping\n: still-comment\nnot-sse\n")),
	}
	if responseIsSSE(resp, true) {
		t.Fatal("comment-only prefix must not classify as SSE")
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read restored body: %v", err)
	}
	if string(got) != ": ping\n: still-comment\nnot-sse\n" {
		t.Fatalf("probe changed body: got %q", got)
	}
}

func TestHandleSuccessResponse_CodexMalformedFixtureEmitsIndependentEvents(t *testing.T) {
	input := readCodexMalformedSSEFixture(t)
	reqCtx := &requestContext{
		ctx:         context.Background(),
		startTime:   time.Now(),
		isStreaming: true,
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(bytes.NewReader(input)),
	}
	recorder := newRecorder()
	result, _, err := (newTestServer(&Server{})).handleSuccessResponse(
		reqCtx, resp, resp.Header.Clone(), recorder, string(protocol.Codex),
		&streamReadStats{}, nil,
	)
	if err != nil {
		t.Fatalf("handleSuccessResponse() error = %v", err)
	}
	if result == nil || !result.ResponseCommitted {
		t.Fatalf("response not committed: %#v", result)
	}
	wantTypes := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.reasoning_summary_part.added",
		"response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.done",
	}
	gotTypes := parseCodexResponseEventTypes(t, recorder.Body.String())
	if !slices.Equal(gotTypes, wantTypes) {
		t.Fatalf("emitted event sequence=%v, want %v; body=%q", gotTypes, wantTypes, recorder.Body.String())
	}
}

func TestHandleSuccessResponse_DynamicCodexMalformedSSEUsesFraming(t *testing.T) {
	reg := protocol.NewRegistry()
	builtin.Register(reg)
	s := newTestServer(&Server{protocolRegistry: reg})
	reqCtx := &requestContext{
		ctx:         context.Background(),
		startTime:   time.Now(),
		isStreaming: true,
		transformPlan: protocol.TransformPlan{
			ClientProtocol: protocol.Codex,
			OriginalModel:  "gpt-5-codex",
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(bytes.NewReader(readCodexMalformedSSEFixture(t))),
	}
	rec := newRecorder()
	res, _, err := s.handleSuccessResponse(reqCtx, resp, resp.Header.Clone(), rec, "", &streamReadStats{}, nil)
	if err != nil {
		t.Fatalf("handleSuccessResponse() error = %v", err)
	}
	if res == nil || !res.ResponseCommitted {
		t.Fatalf("response not committed: %#v", res)
	}
	wantTypes := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.reasoning_summary_part.added",
		"response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.done",
	}
	if got := parseCodexResponseEventTypes(t, rec.Body.String()); !slices.Equal(got, wantTypes) {
		t.Fatalf("dynamic response event sequence=%v, want %v; body=%q", got, wantTypes, rec.Body.String())
	}
}

/**
 * @brief 验证动态识别为原生 Responses 的流缺少终态时仍保留补发失败帧的位置。
 * @param t 测试上下文。
 */
func TestHandleSuccessResponse_DynamicCodexTruncatedStream(t *testing.T) {
	req := &requestContext{
		ctx: t.Context(), startTime: time.Now(), isStreaming: true,
		transformPlan: protocol.TransformPlan{
			ClientProtocol: protocol.Codex, UpstreamProtocol: protocol.OpenAI,
			RequestFamily: protocol.RequestFamilyResponses, NeedsTransform: true,
		},
	}
	const input = `data: {"type":"response.created","response":{"id":"resp_1"}}` + "\n\n" +
		`data: {"type":"response.output_text.delta","sequence_number":3,"delta":"partial"}` + "\n\n"
	resp := &http.Response{
		StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(input)),
		Header: http.Header{"Content-Type": {"text/event-stream"}},
	}
	stats := &streamReadStats{}
	attachFirstByteDetector(req, resp, stats, nil)
	res, _, err := (&Server{}).handleSuccessResponse(req, resp, resp.Header.Clone(), newRecorder(), util.ProtocolOpenAI, stats, nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) || !res.ResponseCommitted || res.UnterminatedStream == nil {
		t.Fatalf("expected committed stream with unexpected EOF, result=%+v err=%v", res, err)
	}
	if cursor := res.UnterminatedStream; cursor.responseID != "resp_1" || cursor.nextSequence != 4 {
		t.Fatalf("unexpected failure event position: %+v", cursor)
	}
}

func TestHandleSuccessResponse_DynamicCodexGluedSSEWithoutBlankLines(t *testing.T) {
	reg := protocol.NewRegistry()
	builtin.Register(reg)
	s := newTestServer(&Server{protocolRegistry: reg})
	input := "event: response.created\ndata: {\"type\":\"response.created\"}\nevent: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"
	reqCtx := &requestContext{
		ctx:         context.Background(),
		startTime:   time.Now(),
		isStreaming: true,
		transformPlan: protocol.TransformPlan{
			ClientProtocol: protocol.Codex,
			OriginalModel:  "gpt-5-codex",
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(input)),
	}
	rec := newRecorder()
	res, _, err := s.handleSuccessResponse(reqCtx, resp, resp.Header.Clone(), rec, "", &streamReadStats{}, nil)
	if err != nil {
		t.Fatalf("handleSuccessResponse() error = %v", err)
	}
	if res == nil || !res.ResponseCommitted {
		t.Fatalf("response not committed: %#v", res)
	}
	got := parseCodexResponseEventTypes(t, rec.Body.String())
	want := []string{"response.created", "response.completed"}
	if !slices.Equal(got, want) {
		t.Fatalf("glued dynamic events=%v, want %v; body=%q", got, want, rec.Body.String())
	}
}

func TestHandleSuccessResponse_NonCodexSSEPassesThroughUnchanged(t *testing.T) {
	input := "event: response.created\ndata: {}\nevent: response.completed\ndata: {}\n\n"
	reqCtx := &requestContext{
		ctx: context.Background(), startTime: time.Now(), isStreaming: false,
		transformPlan: protocol.TransformPlan{
			ClientProtocol: protocol.Anthropic, UpstreamProtocol: protocol.Anthropic,
			RequestFamily: protocol.RequestFamilyMessages, Streaming: false,
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(input)),
	}
	recorder := newRecorder()
	result, _, err := (newTestServer(&Server{})).handleSuccessResponse(
		reqCtx, resp, resp.Header.Clone(), recorder, string(protocol.Anthropic),
		&streamReadStats{}, nil,
	)
	if err != nil {
		t.Fatalf("handleSuccessResponse() error = %v", err)
	}
	if result == nil || !result.ResponseCommitted {
		t.Fatalf("response not committed: %#v", result)
	}
	if got := recorder.Body.String(); got != input {
		t.Fatalf("non-Codex SSE changed: got %q, want %q", got, input)
	}
}

func TestHandleSuccessResponse_AnthropicStreamingSSEPassesThroughUnchanged(t *testing.T) {
	reg := protocol.NewRegistry()
	builtin.Register(reg)
	s := newTestServer(&Server{protocolRegistry: reg})
	input := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-3\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	reqCtx := &requestContext{
		ctx:         context.Background(),
		startTime:   time.Now(),
		isStreaming: true,
		transformPlan: protocol.TransformPlan{
			ClientProtocol:   protocol.Anthropic,
			UpstreamProtocol: protocol.Anthropic,
			RequestFamily:    protocol.RequestFamilyMessages,
			Streaming:        true,
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(input)),
	}
	rec := newRecorder()
	res, _, err := s.handleSuccessResponse(reqCtx, resp, resp.Header.Clone(), rec, string(protocol.Anthropic), &streamReadStats{}, nil)
	if err != nil {
		t.Fatalf("handleSuccessResponse() error = %v", err)
	}
	if res == nil || !res.ResponseCommitted {
		t.Fatalf("response not committed: %#v", res)
	}
	if got := rec.Body.String(); got != input {
		t.Fatalf("Anthropic streaming SSE changed: got %q, want %q", got, input)
	}
}

func TestHandleTranslatedStreamSuccessResponse_CodexMalformedSSEFramesEachEvent(t *testing.T) {
	reg := protocol.NewRegistry()
	builtin.Register(reg)
	s := newTestServer(&Server{protocolRegistry: reg})
	reqCtx := &requestContext{
		ctx:         context.Background(),
		startTime:   time.Now(),
		isStreaming: true,
		transformPlan: protocol.TransformPlan{
			ClientProtocol:   protocol.OpenAI,
			UpstreamProtocol: protocol.Codex,
			OriginalModel:    "gpt-4o",
			ActualModel:      "gpt-5-codex",
			NeedsTransform:   true,
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"model\":\"gpt-5-codex\"}}\n\n")),
	}
	rec := newRecorder()
	res, _, err := s.handleSuccessResponse(reqCtx, resp, resp.Header.Clone(), rec, string(protocol.Codex), &streamReadStats{}, nil)
	if err != nil {
		t.Fatalf("translated malformed SSE error = %v", err)
	}
	if res == nil || !res.ResponseCommitted {
		t.Fatalf("translated response not committed: %#v", res)
	}
	body := strings.ReplaceAll(rec.Body.String(), "\r\n", "\n")
	if !strings.Contains(body, "data: [DONE]\n\n") {
		t.Fatalf("translated response missing terminal [DONE]: %q", body)
	}
	dataFrames := 0
	for frame := range strings.SplitSeq(strings.TrimSuffix(body, "\n\n"), "\n\n") {
		if !strings.HasPrefix(frame, "data: ") {
			t.Fatalf("translated output contains unframed chunk: %q", frame)
		}
		data := strings.TrimPrefix(frame, "data: ")
		if data == "[DONE]" {
			continue
		}
		if !json.Valid([]byte(data)) {
			t.Fatalf("translated data frame is not JSON: %q", frame)
		}
		dataFrames++
	}
	if dataFrames == 0 || strings.Count(body, "hello") != 1 {
		t.Fatalf("translated data frames=%d, hello count=%d; body=%q", dataFrames, strings.Count(body, "hello"), body)
	}
}

func TestTranslatedApplyPatchStreamRetainsFailureEventsAndErrors(t *testing.T) {
	const invalidChat = `data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"apply_patch","arguments":"{\"input\":42}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
	const partialChat = `data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"apply_patch","arguments":"{\"input\":\"partial"}}]}}]}` + "\n\n"
	const finishedChat = `data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"apply_patch","arguments":"{\"input\":\"patch\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
	const invalidGemini = `data: {"response":{"responseId":"g1","candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"apply_patch","args":{"input":42}}}]},"finishReason":"STOP"}]}}` + "\n\n"
	const partialGemini = `data: {"response":{"responseId":"g1","candidates":[{"index":0,"content":{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"apply_patch","args":{"input":"patch"}}}]}}]}}` + "\n\n"
	const textChat = `data: {"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}` + "\n\n"
	readErr := errors.New("connection reset by peer")
	for _, tt := range []struct {
		name, body           string
		upstream             protocol.Protocol
		antigravity          bool
		ordinaryFunction     bool
		readErr              error
		wantError, committed bool
	}{
		{name: "invalid arguments with source terminal", body: invalidChat, upstream: protocol.OpenAI, wantError: true, committed: true},
		{name: "truncated JSON at EOF", body: partialChat, upstream: protocol.OpenAI, wantError: true, committed: true},
		{name: "finish_reason without source DONE", body: finishedChat, upstream: protocol.OpenAI, committed: true},
		{name: "declared patch text reply without source DONE", body: textChat, upstream: protocol.OpenAI, committed: true},
		{name: "transport error keeps original error", body: partialChat, upstream: protocol.OpenAI, readErr: readErr, wantError: true, committed: true},
		{name: "empty EOF", upstream: protocol.OpenAI, wantError: true},
		{name: "successful patch", body: finishedChat + "data: [DONE]\n\n", upstream: protocol.OpenAI, committed: true},
		{name: "ordinary function retains synthesized DONE", body: finishedChat, upstream: protocol.OpenAI, ordinaryFunction: true, committed: true},
		{name: "Antigravity invalid arguments with source terminal", body: invalidGemini, upstream: protocol.Gemini, antigravity: true, wantError: true, committed: true},
		{name: "Antigravity EOF lacks finishReason", body: partialGemini, upstream: protocol.Gemini, antigravity: true, wantError: true, committed: true},
		{name: "Antigravity empty EOF", upstream: protocol.Gemini, antigravity: true, wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reg := protocol.NewRegistry()
			builtin.Register(reg)
			toolType := "custom"
			if tt.ordinaryFunction {
				toolType = "function"
			}
			original := fmt.Appendf(nil, `{"model":"test","input":"edit","tools":[{"type":%q,"name":"apply_patch"}]}`, toolType)
			translated, err := reg.TranslateRequest(protocol.Codex, tt.upstream, "test", original, true)
			if err != nil {
				t.Fatal(err)
			}
			if tt.antigravity {
				translated = append(append([]byte(`{"request":`), translated...), '}')
			}
			reqCtx := &requestContext{
				ctx: context.Background(), startTime: time.Now(), isStreaming: true, antigravityOAuth: tt.antigravity,
				transformPlan: protocol.TransformPlan{ClientProtocol: protocol.Codex, UpstreamProtocol: tt.upstream, OriginalModel: "test", ActualModel: "test", OriginalBody: original, TranslatedBody: translated, NeedsTransform: true},
			}
			var body io.Reader = strings.NewReader(tt.body)
			if tt.readErr != nil {
				body = io.MultiReader(body, iotest.ErrReader(tt.readErr))
			}
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(body)}
			stats := &streamReadStats{}
			attachFirstByteDetector(reqCtx, resp, stats, nil)
			rec := newRecorder()
			result, _, err := (newTestServer(&Server{protocolRegistry: reg})).handleTranslatedStreamSuccessResponse(reqCtx, resp, resp.Header.Clone(), rec, string(tt.upstream), stats, nil)
			if (err != nil) != tt.wantError || result == nil || result.ResponseCommitted != tt.committed {
				t.Fatalf("error=%v result=%#v, want error=%v committed=%v", err, result, tt.wantError, tt.committed)
			}
			if tt.readErr != nil {
				if !errors.Is(err, tt.readErr) || result.StreamDiagMsg == "" {
					t.Fatalf("error=%v diag=%q, want original transport error", err, result.StreamDiagMsg)
				}
				return
			}
			if tt.wantError {
				if result.StreamDiagMsg == "" || gjson.GetBytes(result.SSEErrorEvent, "response.error.code").String() != "invalid_tool_arguments" {
					t.Fatalf("failure was lost from result: %#v", result)
				}
			}
			if !tt.committed {
				if rec.Body.Len() != 0 {
					t.Fatalf("empty attempt committed data: %s", rec.Body.String())
				}
				return
			}
			failures, completions := 0, 0
			for _, event := range parseCodexResponseEventTypes(t, rec.Body.String()) {
				switch event {
				case "response.failed":
					failures++
				case "response.completed":
					completions++
				}
			}
			if tt.wantError && (failures != 1 || completions != 0) || !tt.wantError && (failures != 0 || completions != 1) {
				t.Fatalf("failures=%d completions=%d, want error=%v; response=%s", failures, completions, tt.wantError, rec.Body.String())
			}
		})
	}
}

func TestTranslatedApplyPatchNonStreamFailureRetainsUsage(t *testing.T) {
	for _, antigravity := range []bool{false, true} {
		t.Run(fmt.Sprintf("antigravity=%v", antigravity), func(t *testing.T) {
			reg := protocol.NewRegistry()
			builtin.Register(reg)
			upstream := protocol.OpenAI
			body := `{"id":"c1","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_1","function":{"name":"apply_patch","arguments":"{\"input\":42}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`
			if antigravity {
				upstream = protocol.Gemini
				body = `{"response":{"responseId":"g1","candidates":[{"content":{"parts":[{"functionCall":{"id":"call_1","name":"apply_patch","args":{"input":42}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":3,"totalTokenCount":10}}}`
			}
			original := []byte(`{"model":"test","input":"edit","tools":[{"type":"custom","name":"apply_patch"}]}`)
			translated, err := reg.TranslateRequest(protocol.Codex, upstream, "test", original, false)
			if err != nil {
				t.Fatal(err)
			}
			if antigravity {
				translated = append(append([]byte(`{"request":`), translated...), '}')
			}
			reqCtx := &requestContext{ctx: context.Background(), startTime: time.Now(), antigravityOAuth: antigravity,
				transformPlan: protocol.TransformPlan{ClientProtocol: protocol.Codex, UpstreamProtocol: upstream, OriginalModel: "test", ActualModel: "test", OriginalBody: original, TranslatedBody: translated, NeedsTransform: true}}
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
			rec := newRecorder()
			result, _, err := (newTestServer(&Server{protocolRegistry: reg})).handleTranslatedNonStreamSuccessResponse(reqCtx, resp, resp.Header.Clone(), rec, string(upstream), &streamReadStats{})
			if err == nil || result == nil || result.InputTokens != 7 || result.OutputTokens != 3 || result.ResponseCommitted || rec.Body.Len() != 0 {
				t.Fatalf("invalid upstream arguments lost usage or committed success: error=%v result=%#v body=%s", err, result, rec.Body.String())
			}
		})
	}
}

func TestTranslatedApplyPatchStreamPreservesUpstreamError(t *testing.T) {
	reg := protocol.NewRegistry()
	builtin.Register(reg)
	original := []byte(`{"model":"test","input":"edit","tools":[{"type":"custom","name":"apply_patch"}]}`)
	translated, err := reg.TranslateRequest(protocol.Codex, protocol.Anthropic, "test", original, true)
	if err != nil {
		t.Fatal(err)
	}
	body := "data: " + `{"type":"message_start","message":{"id":"msg_1","model":"test","usage":{"input_tokens":7}}}` + "\n\n" +
		"data: " + `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"data: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}` + "\n\n" +
		"data: " + `{"type":"error","error":{"type":"rate_limit_error","message":"busy"}}` + "\n\n"
	reqCtx := &requestContext{ctx: context.Background(), startTime: time.Now(), isStreaming: true,
		transformPlan: protocol.TransformPlan{ClientProtocol: protocol.Codex, UpstreamProtocol: protocol.Anthropic, OriginalModel: "test", ActualModel: "test", OriginalBody: original, TranslatedBody: translated, NeedsTransform: true}}
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
	stats := &streamReadStats{}
	attachFirstByteDetector(reqCtx, resp, stats, nil)
	rec := newRecorder()
	result, _, err := (newTestServer(&Server{protocolRegistry: reg})).handleTranslatedStreamSuccessResponse(reqCtx, resp, resp.Header.Clone(), rec, string(protocol.Anthropic), stats, nil)
	if err != nil || result == nil || !result.ResponseCommitted || gjson.GetBytes(result.SSEErrorEvent, "error.type").String() != "rate_limit_error" || result.InputTokens != 7 {
		t.Fatalf("provider error or usage was replaced: error=%v result=%#v response=%s", err, result, rec.Body.String())
	}
	failed := 0
	for _, event := range parseCodexResponseEventTypes(t, rec.Body.String()) {
		switch event {
		case "response.completed":
			t.Fatalf("provider failure completed the response: %s", rec.Body.String())
		case "response.failed":
			failed++
		}
	}
	if failed != 1 || !strings.Contains(rec.Body.String(), `"code":"rate_limit_error"`) {
		t.Fatalf("provider failure must end with one response.failed carrying the upstream error: %s", rec.Body.String())
	}
}

func TestLooksLikeSSERequiresBothEventAndData(t *testing.T) {
	tests := []struct {
		name string
		data string
		want bool
	}{
		{"both fields", "event: response.created\ndata: {}\n\n", true},
		{"data only", "data: {\"key\":\"value\"}\n\n", false},
		{"event only", "event: response.created\n\n", false},
		{"neither", "{\"hello\": \"world\"}\n", false},
		{"data in JSON value", "{\"data: event:\": true}\n", false},
		{"both with leading whitespace", "  event: x\n  data: y\n", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := looksLikeSSE([]byte(tc.data)); got != tc.want {
				t.Fatalf("looksLikeSSE(%q) = %v, want %v", tc.data, got, tc.want)
			}
		})
	}
}

func headerValueFold(headers http.Header, name string) string {
	for key, values := range headers {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}

/**
 * @brief 验证 Codex OAuth 使用渠道凭证、公共 wire 约束及最后执行的渠道规则。
 * @param t 当前测试上下文。
 */
func TestCodexOAuthRequestUsesRuntimeCredentialAndCodexWireContract(t *testing.T) {
	srv := newTestServer(&Server{})
	cfg := &model.Config{
		ID: 1, Name: "codex", AuthType: model.AuthTypeCodexOAuth,
		URLs:             model.ChannelURLs{{URL: "https://chatgpt.example.test/backend-api/codex/responses", Exact: true, Protocols: []string{"codex"}}},
		CodexAccessToken: "at-secret", CodexAccountID: "account-1", CodexAccountFedRAMP: true,
		CustomRequestRules: &model.CustomRequestRules{Headers: []model.CustomHeaderRule{
			{Action: model.RuleActionOverride, Name: "Authorization", Value: "Bearer attacker"},
			{Action: model.RuleActionOverride, Name: "User-Agent", Value: "attacker"},
			{Action: model.RuleActionOverride, Name: "X-Stainless-OS", Value: "attacker"},
			{Action: model.RuleActionOverride, Name: "X-Configured", Value: "kept"},
			{Action: model.RuleActionAppend, Name: "X-Codex-Exclude", Value: "configured"},
		}, Body: []model.CustomBodyRule{
			{Action: model.RuleActionOverride, Path: "service_tier", Value: json.RawMessage(`"ultrafast"`)},
		}},
	}
	body := []byte(`{"model":"gpt-5.4-mini","stream":false,"input":[{"role":"system","content":"rules"}],"reasoning":{"effort":"minimal"},"max_output_tokens":12,"temperature":0.2,"truncation":"auto","context_management":{"type":"compaction"},"user":"u","previous_response_id":"resp-old","generate":true,"tools":[{"type":"web_search_preview"}],"client_metadata":{"ws_request_header_x_openai_internal_codex_responses_lite":"true"}}`)
	reqCtx := &requestContext{
		ctx: context.Background(), startTime: time.Now(), isStreaming: false,
		clientProtocol: protocol.Codex, upstreamProtocol: protocol.Codex,
	}
	req, err := srv.buildProxyRequest(
		reqCtx, cfg, "must-not-be-used", http.MethodPost, body,
		http.Header{
			"Content-Type":                          []string{"application/json"},
			"OpenAI-Beta":                           []string{"http-must-drop"},
			"x-CODEX-beta-features":                 []string{"feature-1"},
			"X-Codex-Exclude":                       []string{" ", "first"},
			"x-CODEX-exclude":                       []string{" second ", ""},
			"X-Codex-Exclude-Stream-Fields":         []string{"", "response.output", "  response.usage  "},
			"Version":                               []string{"1.2.3"},
			"X-Codex-Turn-State":                    []string{"turn-state-1"},
			"X-Codex-Turn-Metadata":                 []string{`{"turn_id":"turn-1"}`},
			"X-Client-Request-Id":                   []string{"request-1"},
			"X-Forwarded-For":                       []string{"203.0.113.10"},
			"X-Arbitrary-Client":                    []string{"drop-me"},
			"X-ResponsesAPI-Include-Timing-Metrics": []string{"true"},
			"X-Codex-Routing-Hint":                  []string{"model=client-stale"},
		},
		"", "/v1/responses", cfg.GetURLs()[0],
	)
	if err != nil {
		t.Fatalf("buildProxyRequest() error = %v", err)
	}
	if got := req.Header.Get("X-Codex-Routing-Hint"); got != "model=gpt-5.4-mini;tier=ultrafast" {
		t.Fatalf("X-Codex-Routing-Hint = %q, want derived from final wire body", got)
	}
	// WebSocket 客户端的 responses-lite 信号在 client_metadata 里，HTTP 上游只认请求头。
	if got := req.Header.Get("X-OpenAI-Internal-Codex-Responses-Lite"); got != "true" {
		t.Fatalf("X-OpenAI-Internal-Codex-Responses-Lite = %q, want converted from client_metadata", got)
	}
	if got := req.Header.Values("X-Codex-Exclude"); !slices.Equal(got, []string{"first", "second", "configured"}) {
		t.Fatalf("X-Codex-Exclude = %q, want repeated input and configured values", got)
	}
	if got := req.Header.Values("X-Codex-Exclude-Stream-Fields"); !slices.Equal(got, []string{"response.output", "response.usage"}) {
		t.Fatalf("X-Codex-Exclude-Stream-Fields = %q, want both non-blank values", got)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer at-secret" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := req.Header.Get("ChatGPT-Account-ID"); got != "account-1" {
		t.Fatalf("ChatGPT-Account-ID = %q", got)
	}
	if got := req.Header.Get("X-OpenAI-FedRAMP"); got != "true" {
		t.Fatalf("X-OpenAI-FedRAMP = %q", got)
	}
	if req.Header.Get("User-Agent") != codexUserAgent ||
		req.Header.Get("Originator") != codexOriginator ||
		req.Header.Get("Version") != codexVersion {
		t.Fatalf("Codex identity headers = %v", req.Header)
	}
	if req.Header.Get("Session-Id") == "" {
		t.Fatalf("Codex Session-Id header is missing: %v", req.Header)
	}
	if req.Header.Get("Session_id") != "" || req.Header.Get("Conversation_id") != "" {
		t.Fatalf("legacy session headers were generated: %v", req.Header)
	}
	if got := req.Header.Get("Accept"); got != "text/event-stream" {
		t.Fatalf("Accept = %q, want text/event-stream", got)
	}
	if req.Header.Get("X-Api-Key") != "" || req.Header.Get("x-goog-api-key") != "" {
		t.Fatalf("static key headers leaked: %v", req.Header)
	}
	for _, name := range []string{
		"X-Codex-Beta-Features", "X-Codex-Turn-State", "X-Codex-Turn-Metadata", "X-Client-Request-Id", "X-Configured",
	} {
		if req.Header.Get(name) == "" {
			t.Fatalf("missing passthrough header %s: %v", name, req.Header)
		}
	}
	for _, name := range []string{
		"OpenAI-Beta", "X-Forwarded-For", "X-Arbitrary-Client",
		"X-ResponsesAPI-Include-Timing-Metrics",
	} {
		if got := req.Header.Get(name); got != "" {
			t.Fatalf("unexpected HTTP header %s=%q: %v", name, got, req.Header)
		}
	}
	wireBody := reqCtx.translatedBody
	if got := gjson.GetBytes(wireBody, "max_output_tokens"); got.Type != gjson.Number || got.Int() != 16 {
		t.Fatalf("output token limit was not raised to the Responses minimum: %s", wireBody)
	}
	for _, field := range []string{"temperature", "truncation", "context_management", "user"} {
		if gjson.GetBytes(wireBody, field).Exists() {
			t.Fatalf("unsupported field %s leaked: %s", field, wireBody)
		}
	}
	if !gjson.GetBytes(wireBody, "stream").Bool() || gjson.GetBytes(wireBody, "store").Bool() {
		t.Fatalf("required stream/store values missing: %s", wireBody)
	}
	if got := gjson.GetBytes(wireBody, "input.0.role").String(); got != "developer" {
		t.Fatalf("system role = %q, body=%s", got, wireBody)
	}
	if got := gjson.GetBytes(wireBody, "tools.0.type").String(); got != "web_search" {
		t.Fatalf("tool type = %q, body=%s", got, wireBody)
	}
	if got := gjson.GetBytes(wireBody, "reasoning.effort").String(); got != "minimal" {
		t.Fatalf("reasoning.effort = %q, want unknown model effort preserved; body=%s", got, wireBody)
	}
	if got := gjson.GetBytes(wireBody, "service_tier").String(); got != "ultrafast" {
		t.Fatalf("service_tier = %q, want custom rule to survive Codex normalization; body=%s", got, wireBody)
	}
	if instructions := gjson.GetBytes(wireBody, "instructions").String(); !strings.HasPrefix(instructions, "You are Codex, a coding agent based on GPT-5.") {
		t.Fatalf("Codex model instructions missing: %s", wireBody)
	}
	if gjson.GetBytes(wireBody, "include.0").String() != "reasoning.encrypted_content" {
		t.Fatalf("Codex required fields missing: %s", wireBody)
	}

	plan, err := protocol.BuildTransformPlan(
		protocol.Codex, protocol.Codex, "/v1/responses", "/v1/responses",
		body, wireBody, "gpt-5.6-sol", "gpt-5.6-sol", false,
	)
	if err != nil {
		t.Fatalf("BuildTransformPlan() error = %v", err)
	}
	httpBody := responsesBodyForHTTPTransport(cfg, plan, wireBody)
	for _, field := range []string{
		"previous_response_id", "generate", "prompt_cache_retention", "safety_identifier", "stream_options",
		"client_metadata.ws_request_header_x_openai_internal_codex_responses_lite",
	} {
		if gjson.GetBytes(httpBody, field).Exists() {
			t.Fatalf("HTTP-only unsupported field %s leaked: %s", field, httpBody)
		}
	}
}

/**
 * @brief 验证 Codex OAuth 出站请求分别收敛基线与更新等级，并保持原生 Responses 时间线。
 * @param t 当前测试上下文。
 */
func TestCodexOAuthRequestNormalizesReasoningEffort(t *testing.T) {
	srv := newTestServer(&Server{})
	nativeModels := []string{"gpt-6-sol", "gpt-6.1-sol", "gpt-6.3-astra"}
	tests := []struct {
		name   string   ///< 请求场景。
		models []string ///< 实际上游模型。
		body   string   ///< 除模型名外的输入字段。
		want   string   ///< 预期的思考字段及输入时间线；空值表示保持输入。
		apiKey bool     ///< 使用 API Key 验证普通 Responses 透传。
	}{
		{
			name: "none baseline", models: nativeModels,
			body: `"reasoning":{"effort":"none","summary":"auto","other":7},"input":[]`,
			want: `"reasoning":{"effort":"low","summary":"auto","other":7},"input":[]`,
		},
		{
			name: "Persistent baseline and update", models: []string{"gpt-6.3-astra"},
			body: `"reasoning":{"effort":"disabled","summary":"auto"},"input":[{"type":"configuration_update","reasoning":{"effort":"disabled","other":7}}]`,
		},
		{
			name: "every update preserves timeline", models: nativeModels,
			body: `"reasoning":{"effort":"xhigh","summary":"auto"},"input":[{"type":"configuration_update","reasoning":{"effort":"none","other":7}},{"role":"user","content":"first"},{"type":"configuration_update","reasoning":{"effort":"high"}},{"role":"assistant","content":"reply"},{"type":"configuration_update","reasoning":{"effort":"minimal"}}]`,
			want: `"reasoning":{"effort":"xhigh","summary":"auto"},"input":[{"type":"configuration_update","reasoning":{"effort":"low","other":7}},{"role":"user","content":"first"},{"type":"configuration_update","reasoning":{"effort":"high"}},{"role":"assistant","content":"reply"},{"type":"configuration_update","reasoning":{"effort":"low"}}]`,
		},
		{
			name: "update without baseline", models: nativeModels,
			body: `"input":[{"type":"configuration_update","reasoning":{"effort":"none"}},{"role":"user","content":"hi"}]`,
			want: `"input":[{"type":"configuration_update","reasoning":{"effort":"low"}},{"role":"user","content":"hi"}]`,
		},
		{
			name: "native auto uses upstream compatibility mapping", models: nativeModels,
			body: `"reasoning":{"effort":"auto","summary":"auto"},"input":[{"type":"configuration_update","reasoning":{"effort":"auto","other":7}}]`,
			want: `"reasoning":{"effort":"medium","summary":"auto"},"input":[{"type":"configuration_update","reasoning":{"effort":"medium","other":7}}]`,
		},
		{
			name: "auto update replaces previous effort", models: nativeModels,
			body: `"reasoning":{"effort":"xhigh"},"input":[{"type":"configuration_update","reasoning":{"effort":"high"}},{"role":"user","content":"first"},{"type":"configuration_update","reasoning":{"effort":"auto","summary":"auto"}}]`,
			want: `"reasoning":{"effort":"xhigh"},"input":[{"type":"configuration_update","reasoning":{"effort":"high"}},{"role":"user","content":"first"},{"type":"configuration_update","reasoning":{"effort":"medium","summary":"auto"}}]`,
		},
		{
			name: "supported levels", models: nativeModels,
			body: `"reasoning":{"effort":"max","summary":"auto"},"input":[{"type":"configuration_update","reasoning":{"effort":"low"}},{"type":"configuration_update","reasoning":{"effort":"medium"}},{"type":"configuration_update","reasoning":{"effort":"high"}},{"type":"configuration_update","reasoning":{"effort":"xhigh"}},{"type":"configuration_update","reasoning":{"effort":"max"}}]`,
		},
		{
			name: "missing and invalid values", models: nativeModels,
			body: `"reasoning":{"summary":"auto"},"input":[{"type":"configuration_update","tools":[]},{"type":"configuration_update","reasoning":{"effort":""}},{"type":"configuration_update","reasoning":{"effort":null}},{"type":"configuration_update","reasoning":{"effort":7}},{"type":"configuration_update","reasoning":{"effort":"invalid"}},{"role":"user","reasoning":{"effort":"none"},"content":"hi"}]`,
		},
		{
			name: "nearest supported levels", models: []string{"gpt-5.5"},
			body: `"reasoning":{"effort":"minimal"},"input":[{"type":"configuration_update","reasoning":{"effort":"max"}}]`,
			want: `"reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"xhigh"}}]`,
		},
		{
			name: "unknown model remains opaque", models: []string{"opaque-codex-route"},
			body: `"reasoning":{"effort":"minimal"},"input":[{"type":"configuration_update","reasoning":{"effort":"none"}},{"type":"configuration_update","reasoning":{"effort":"auto"}}]`,
		},
		{
			name: "API Key remains opaque", models: nativeModels, apiKey: true,
			body: `"reasoning":{"effort":"none"},"input":[{"type":"configuration_update","reasoning":{"effort":"minimal"}},{"type":"configuration_update","reasoning":{"effort":"auto"}}]`,
		},
	}
	for _, tt := range tests {
		for _, modelName := range tt.models {
			t.Run(tt.name+"/"+modelName, func(t *testing.T) {
				cfg := &model.Config{AuthType: model.AuthTypeCodexOAuth, CodexAccessToken: "at-test"}
				if tt.apiKey {
					cfg.AuthType = model.AuthTypeAPIKey
				}
				reqCtx := &requestContext{
					ctx: context.Background(), startTime: time.Now(),
					clientProtocol: protocol.Codex, upstreamProtocol: protocol.Codex,
				}
				req, err := srv.buildProxyRequest(reqCtx, cfg, "sk-test", http.MethodPost,
					fmt.Appendf(nil, `{"model":%q,%s}`, modelName, tt.body),
					http.Header{"Content-Type": []string{"application/json"}}, "", "/v1/responses", "https://codex.example.test")
				if err != nil {
					t.Fatalf("buildProxyRequest: %v", err)
				}
				wireBody, err := io.ReadAll(req.Body)
				if err != nil {
					t.Fatalf("read request: %v", err)
				}
				want := tt.want
				if want == "" {
					want = tt.body
				}
				for _, path := range []string{"reasoning", "input"} {
					gotField, wantField := gjson.GetBytes(wireBody, path), gjson.Get("{"+want+"}", path)
					if gotField.Exists() != wantField.Exists() || !reflect.DeepEqual(gotField.Value(), wantField.Value()) {
						t.Fatalf("%s = %s, want %s; body=%s", path, gotField.Raw, wantField.Raw, wireBody)
					}
				}
			})
		}
	}
}

/**
 * @brief 验证模型后缀覆盖基线后仍逐项收敛更新，渠道规则最后覆盖 OAuth 规范化。
 * @param t 当前测试上下文。
 */
func TestCodexOAuthReasoningEffortRespectsSuffixAndBodyRules(t *testing.T) {
	tests := []struct {
		name       string                 ///< 代理场景。
		suffix     string                 ///< 客户端请求的模型后缀。
		rules      []model.CustomBodyRule ///< 渠道最后执行的请求体规则。
		wantEffort string                 ///< 预期基线等级；空值表示不存在。
		wantUpdate string                 ///< 预期会话更新等级。
	}{
		{name: "suffix", suffix: "(high)", wantEffort: "high", wantUpdate: "low"},
		{name: "auto suffix", suffix: "(auto)", wantUpdate: "low"},
		{
			name: "body rules", suffix: "(high)", wantEffort: "none", wantUpdate: "none",
			rules: []model.CustomBodyRule{
				{Action: model.RuleActionOverride, Path: "reasoning.effort", Value: json.RawMessage(`"none"`)},
				{Action: model.RuleActionOverride, Path: "input.0.reasoning.effort", Value: json.RawMessage(`"none"`)},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requestBodies := make(chan []byte, 1)
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read upstream request: %v", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				requestBodies <- body
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-effort\",\"status\":\"completed\",\"output\":[]}}\n\n")
			}))
			defer upstream.Close()
			env := setupProxyTestEnv(t, []testChannel{{
				name: "codex-effort", upstreamProtocol: "codex", models: "gpt-6.1-sol",
				authType: model.AuthTypeCodexOAuth, oauthCredential: codexProxyTestCredential(t, "at-effort", "rt-effort", "account-effort"),
				customRequestRules: &model.CustomRequestRules{Body: tt.rules},
			}}, map[int]string{0: upstream.URL})
			response := doProxyRequest(t, env.engine, "/v1/responses", map[string]any{
				"model":     "gpt-6.1-sol" + tt.suffix,
				"reasoning": map[string]any{"effort": "invalid", "summary": "auto"},
				"input": []any{
					map[string]any{"type": "configuration_update", "reasoning": map[string]any{"effort": "none"}},
					map[string]any{"role": "user", "content": "hi"},
				},
			}, nil)
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d; body=%s", response.Code, response.Body.String())
			}
			body := <-requestBodies
			effort := gjson.GetBytes(body, "reasoning.effort")
			if effort.Exists() != (tt.wantEffort != "") || effort.String() != tt.wantEffort {
				t.Fatalf("baseline effort = %s, want %q; body=%s", effort.Raw, tt.wantEffort, body)
			}
			if got := gjson.GetBytes(body, "input.0.reasoning.effort").String(); got != tt.wantUpdate {
				t.Fatalf("update effort = %q, want %q; body=%s", got, tt.wantUpdate, body)
			}
			if got := gjson.GetBytes(body, "reasoning.summary").String(); got != "auto" {
				t.Fatalf("reasoning summary = %q, want auto; body=%s", got, body)
			}
		})
	}
}

func TestCodexOAuthRequestScopesClientIdentityPerAccount(t *testing.T) {
	srv := newTestServer(&Server{})
	const (
		rawSession      = "019a3c5e-7f21-7c3a-9b4d-2f6e8a1c0d11" // UUIDv7，同官方 session/thread ID
		rawInstallation = "4f1c2b7a-3d5e-4a6b-8c9d-0e1f2a3b4c5d" // UUIDv4
		rawTurn         = "019a3c5e-8a00-7d11-a222-333344445555"
		rawRequest      = "raw-request-1"
	)
	turnMetadata := `{"installation_id":"` + rawInstallation + `","session_id":"` + rawSession +
		`","thread_id":"` + rawSession + `","turn_id":"` + rawTurn + `","window_id":"` + rawSession + `:0"}`
	encodedTurnMetadata, _ := json.Marshal(turnMetadata)
	body := []byte(`{"model":"gpt-5.4","input":[],"prompt_cache_key":"` + rawSession + `","client_metadata":{` +
		`"x-codex-installation-id":"` + rawInstallation + `","session_id":"` + rawSession + `","thread_id":"` + rawSession +
		`","x-codex-window-id":"` + rawSession + `:0","x-codex-turn-metadata":` + string(encodedTurnMetadata) + `}}`)
	header := http.Header{
		"Session-Id":            []string{rawSession},
		"Thread-Id":             []string{rawSession},
		"X-Codex-Window-Id":     []string{rawSession + ":0"},
		"X-Client-Request-Id":   []string{rawRequest},
		"X-Codex-Turn-Metadata": []string{turnMetadata},
	}
	type wire struct {
		header http.Header
		body   []byte
	}
	build := func(t *testing.T, accountID string, source []byte, header http.Header, replay bool, rules []model.CustomHeaderRule) wire {
		t.Helper()
		cfg := &model.Config{
			ID: 1, Name: "codex", AuthType: model.AuthTypeCodexOAuth,
			URLs:             model.ChannelURLs{{URL: "https://chatgpt.example.test/backend-api/codex/responses", Exact: true, Protocols: []string{"codex"}}},
			CodexAccessToken: "at-" + accountID, CodexAccountID: accountID, CodexUserID: "user-1",
			CustomRequestRules: &model.CustomRequestRules{Headers: rules},
		}
		reqCtx := &requestContext{
			ctx: context.Background(), startTime: time.Now(),
			clientProtocol: protocol.Codex, upstreamProtocol: protocol.Codex,
			replayBodyRulesApplied: replay,
		}
		req, err := srv.buildProxyRequest(reqCtx, cfg, "", http.MethodPost, source, header.Clone(), "", "/v1/responses", cfg.GetURLs()[0])
		if err != nil {
			t.Fatalf("buildProxyRequest() error = %v", err)
		}
		return wire{header: req.Header, body: reqCtx.translatedBody}
	}

	first := build(t, "account-a", body, header, false, nil)
	for _, raw := range []string{rawSession, rawInstallation, rawTurn, rawRequest} {
		if bytes.Contains(first.body, []byte(raw)) {
			t.Fatalf("raw client identity %q reached upstream body: %s", raw, first.body)
		}
		for name, values := range first.header {
			if strings.Contains(strings.Join(values, ","), raw) {
				t.Fatalf("raw client identity %q reached upstream header %s: %v", raw, name, values)
			}
		}
	}
	// 客户端原本相等的字段映射后仍相等，窗口 ID 保留代数后缀。
	session := gjson.GetBytes(first.body, "prompt_cache_key").String()
	if session == "" {
		t.Fatalf("prompt_cache_key missing: %s", first.body)
	}
	bodyTurnMetadata := gjson.GetBytes(first.body, `client_metadata.x-codex-turn-metadata`).String()
	headerTurnMetadata := first.header.Get("X-Codex-Turn-Metadata")
	for name, got := range map[string]string{
		"body session_id":          gjson.GetBytes(first.body, "client_metadata.session_id").String(),
		"body thread_id":           gjson.GetBytes(first.body, "client_metadata.thread_id").String(),
		"body turn session_id":     gjson.Get(bodyTurnMetadata, "session_id").String(),
		"header Session-Id":        first.header.Get("Session-Id"),
		"header Thread-Id":         first.header.Get("Thread-Id"),
		"header turn session_id":   gjson.Get(headerTurnMetadata, "session_id").String(),
		"body window id":           strings.TrimSuffix(gjson.GetBytes(first.body, "client_metadata.x-codex-window-id").String(), ":0"),
		"body turn window_id":      strings.TrimSuffix(gjson.Get(bodyTurnMetadata, "window_id").String(), ":0"),
		"header X-Codex-Window-Id": strings.TrimSuffix(first.header.Get("X-Codex-Window-Id"), ":0"),
	} {
		if got != session {
			t.Errorf("%s = %q, want scoped session %q", name, got, session)
		}
	}
	// UUID 保留版本号；v7 还保留毫秒时间戳，只替换随机位。非 UUID 值整体映射为 v4。
	scopedSession, err := uuid.Parse(session)
	if rawSessionID := uuid.MustParse(rawSession); err != nil || scopedSession.Version() != 7 || !bytes.Equal(scopedSession[:6], rawSessionID[:6]) {
		t.Errorf("scoped session %q must be a v7 UUID keeping the raw timestamp", session)
	}
	if id, err := uuid.Parse(first.header.Get("X-Client-Request-Id")); err != nil || id.Version() != 4 {
		t.Errorf("scoped non-UUID request id = %q, want v4 UUID", first.header.Get("X-Client-Request-Id"))
	}
	installation := gjson.GetBytes(first.body, "client_metadata.x-codex-installation-id").String()
	if id, err := uuid.Parse(installation); err != nil || id.Version() != 4 {
		t.Errorf("scoped installation id = %q, want v4 UUID", installation)
	}
	if installation == "" || installation == session ||
		gjson.Get(bodyTurnMetadata, "installation_id").String() != installation ||
		gjson.Get(headerTurnMetadata, "installation_id").String() != installation {
		t.Errorf("installation ids are not consistently scoped: body=%s header=%s", first.body, headerTurnMetadata)
	}
	if turn := gjson.Get(headerTurnMetadata, "turn_id").String(); turn == "" || turn != gjson.Get(bodyTurnMetadata, "turn_id").String() {
		t.Errorf("turn ids are not consistently scoped: body=%s header=%s", bodyTurnMetadata, headerTurnMetadata)
	}

	if again := build(t, "account-a", body, header, false, nil); gjson.GetBytes(again.body, "prompt_cache_key").String() != session ||
		again.header.Get("X-Client-Request-Id") != first.header.Get("X-Client-Request-Id") {
		t.Fatalf("same account must map identities deterministically: first=%s again=%s", first.body, again.body)
	}
	other := build(t, "account-b", body, header, false, nil)
	if gjson.GetBytes(other.body, "prompt_cache_key").String() == session ||
		gjson.GetBytes(other.body, "client_metadata.x-codex-installation-id").String() == installation {
		t.Fatalf("different accounts must not share identities: a=%s b=%s", first.body, other.body)
	}

	// 同渠道重试回放已映射的 wire body，不得二次映射。
	replay := build(t, "account-a", first.body, header, true, nil)
	if gjson.GetBytes(replay.body, "prompt_cache_key").String() != session || replay.header.Get("Session-Id") != session ||
		gjson.GetBytes(replay.body, "client_metadata.x-codex-installation-id").String() != installation {
		t.Fatalf("replay re-scoped identities: first=%s replay=%s header=%v", first.body, replay.body, replay.header)
	}

	// 客户端只带 prompt_cache_key 时，执行会话跟随映射后的缓存键，逐轮稳定以复用原生 WS 连接。
	hinted := build(t, "account-a", body, http.Header{}, false, nil)
	if got := hinted.header.Get("Session-Id"); got != session || gjson.GetBytes(hinted.body, "prompt_cache_key").String() != session {
		t.Fatalf("Session-Id = %q, want scoped prompt_cache_key %q; body=%s", got, session, hinted.body)
	}

	// 内部会话（guardian 等）的 prompt_cache_key / Session-Id 为 "<source>:<parent_thread_id>"：
	// 只映射 UUID 段，映射后仍与父线程头相等。
	const rawParent = "019a3c5e-6000-7abc-8def-0123456789ab"
	guardian := build(t, "account-a", []byte(`{"model":"gpt-5.4","input":[],"prompt_cache_key":"guardian:`+rawParent+
		`","client_metadata":{"x-codex-parent-thread-id":"`+rawParent+`"}}`), http.Header{
		"Session-Id":               []string{"guardian:" + rawParent},
		"X-Codex-Parent-Thread-Id": []string{rawParent},
	}, false, nil)
	parent := guardian.header.Get("X-Codex-Parent-Thread-Id")
	if parent == "" || parent == rawParent ||
		gjson.GetBytes(guardian.body, "client_metadata.x-codex-parent-thread-id").String() != parent ||
		gjson.GetBytes(guardian.body, "prompt_cache_key").String() != "guardian:"+parent ||
		guardian.header.Get("Session-Id") != "guardian:"+parent {
		t.Fatalf("internal session identities are not consistently scoped: body=%s header=%v", guardian.body, guardian.header)
	}

	// 运维规则写入的值按配置原样发送。
	ruled := build(t, "account-a", body, header, false, []model.CustomHeaderRule{
		{Action: model.RuleActionOverride, Name: "X-Codex-Window-Id", Value: "operator-window"},
	})
	if got := ruled.header.Get("X-Codex-Window-Id"); got != "operator-window" {
		t.Fatalf("operator X-Codex-Window-Id = %q, want verbatim rule value", got)
	}
}

func TestCodexOAuthRequestInjectsModelInstructionsAndPreservesExplicitValue(t *testing.T) {
	cfg := &model.Config{AuthType: model.AuthTypeCodexOAuth}
	tests := []struct {
		name             string
		body             string
		wantPrefix       string
		wantInstructions string
	}{
		{
			name:       "gpt-5.1",
			body:       `{"model":"gpt-5.1","input":[]}`,
			wantPrefix: "You are GPT-5.1 running in the Codex CLI",
		},
		{
			name:       "gpt-5.2 blank instructions",
			body:       `{"model":"gpt-5.2","instructions":"  ","input":[]}`,
			wantPrefix: "You are GPT-5.2 running in the Codex CLI",
		},
		{
			name:       "gpt-5.6",
			body:       `{"model":"gpt-5.6-sol","input":[]}`,
			wantPrefix: "You are Codex, an agent based on GPT-5.",
		},
		{
			name:       "codex model",
			body:       `{"model":"gpt-5.3-codex","input":[]}`,
			wantPrefix: "You are Codex, based on GPT-5.",
		},
		{
			name:             "explicit instructions",
			body:             `{"model":"gpt-5.6-sol","instructions":"keep this","input":[]}`,
			wantInstructions: "keep this",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := prepareCodexOAuthResponsesBody(
				cfg, protocol.Codex, "/v1/responses", []byte(tt.body), make(http.Header),
			)
			instructions := gjson.GetBytes(body, "instructions").String()
			if tt.wantInstructions != "" {
				if instructions != tt.wantInstructions {
					t.Fatalf("instructions = %q, want %q", instructions, tt.wantInstructions)
				}
				return
			}
			if !strings.HasPrefix(instructions, tt.wantPrefix) {
				t.Fatalf("instructions prefix = %q, want %q; body=%s", instructions, tt.wantPrefix, body)
			}
			if strings.Contains(instructions, "{{ personality }}") {
				t.Fatalf("instructions retained template placeholder: %s", body)
			}
		})
	}
}

func TestCodexOAuthWebsocketInstructionsDropOnlySynthesizedDefault(t *testing.T) {
	cfg := &model.Config{AuthType: model.AuthTypeCodexOAuth}
	withoutInstructions := []byte(`{"model":"gpt-5.6-sol","input":[]}`)
	prepared := prepareCodexOAuthResponsesBody(
		cfg, protocol.Codex, "/v1/responses", withoutInstructions, make(http.Header),
	)
	stripped := stripInjectedCodexOAuthInstructionsForWebsocket(cfg, withoutInstructions, prepared)
	if gjson.GetBytes(stripped, "instructions").Exists() {
		t.Fatalf("synthesized websocket instructions were not removed: %s", stripped)
	}

	explicit := []byte(`{"model":"gpt-5.6-sol","instructions":"client instructions","input":[]}`)
	explicitPrepared := prepareCodexOAuthResponsesBody(
		cfg, protocol.Codex, "/v1/responses", explicit, make(http.Header),
	)
	explicitStripped := stripInjectedCodexOAuthInstructionsForWebsocket(cfg, explicit, explicitPrepared)
	if got := gjson.GetBytes(explicitStripped, "instructions").String(); got != "client instructions" {
		t.Fatalf("explicit websocket instructions = %q, want %q", got, "client instructions")
	}
}

func TestCodexOAuthNonStreamReassemblesMalformedSSETerminalResponse(t *testing.T) {
	body := ": ping\nevent: response.output_item.done\n" +
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg-1","content":[{"type":"output_text","text":"ok"}]}}` + "\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp-1","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}` + "\n\n"
	reqCtx := &requestContext{
		ctx: context.Background(), startTime: time.Now(), responsesSSEUpstreamNonStream: true,
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	recorder := newRecorder()
	result, _, err := (newTestServer(&Server{})).handleSuccessResponse(
		reqCtx, resp, resp.Header.Clone(), recorder, string(protocol.Codex), &streamReadStats{}, nil,
	)
	if err != nil {
		t.Fatalf("handleSuccessResponse() error = %v", err)
	}
	if !result.ResponseCommitted || result.InputTokens != 10 || result.OutputTokens != 2 {
		t.Fatalf("result = %#v", result)
	}
	if got := gjson.Get(recorder.Body.String(), "id").String(); got != "resp-1" {
		t.Fatalf("response id = %q, body=%s", got, recorder.Body.String())
	}
	if got := gjson.Get(recorder.Body.String(), "output.0.content.0.text").String(); got != "ok" {
		t.Fatalf("reassembled output = %q, body=%s", got, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "data:") || strings.Contains(recorder.Body.String(), "response.completed") {
		t.Fatalf("SSE framing leaked to non-stream client: %s", recorder.Body.String())
	}
}

/**
 * @brief 验证 Responses SSE 的输出项与终态可收集为非流式 Gemini 响应。
 * @param t 测试上下文。
 */
func TestResponsesSSENonStreamReassemblesTerminalVariants(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, header, typed, status, details, finish string
	}{
		{name: "completed header", header: "response.completed", status: "completed", finish: "STOP"},
		{name: "incomplete header", header: "response.incomplete", status: "incomplete", details: `,"incomplete_details":{"reason":"max_output_tokens"}`, finish: "MAX_TOKENS"},
		{name: "typed completed wins", header: "response.failed", typed: `"response.completed"`, status: "completed", finish: "STOP"},
		{name: "non-string type falls back to header", header: "response.incomplete", typed: "123", status: "incomplete", details: `,"incomplete_details":{"reason":"max_output_tokens"}`, finish: "MAX_TOKENS"},
		{name: "done completed", header: "response.done", status: "completed", finish: "STOP"},
		{name: "done incomplete", header: "response.done", typed: `"response.done"`, status: "incomplete", details: `,"incomplete_details":{"reason":"max_output_tokens"}`, finish: "MAX_TOKENS"},
		{name: "done cancelled", header: "response.done", status: "cancelled", finish: "OTHER"},
		{name: "detail-free failure followed by detailed error", header: "response.failed", status: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const items = "event: response.output_item.done\n" +
				`data: {"output_index":1,"item":{"id":"m2","type":"message","role":"assistant","content":[{"type":"output_text","text":"second"}]}}` + "\n\n" +
				"event: response.output_item.done\n" +
				`data: {"output_index":0,"item":{"id":"m1","type":"message","role":"assistant","content":[{"type":"output_text","text":"first"}]}}` + "\n\n"
			response := fmt.Sprintf(`"response":{"id":"r","status":%q%s,"output":[],"usage":{"input_tokens":3,"output_tokens":2}}`, tc.status, tc.details)
			if tc.typed != "" {
				response = `"type":` + tc.typed + "," + response
			}
			body := items + "event: " + tc.header + "\ndata: {" + response + "}\n\n"
			if tc.status == "failed" {
				body += `data: {"type":"error","error":{"code":"rate_limit_exceeded","message":"specific upstream reason"}}` + "\n\n"
			}
			reg := protocol.NewRegistry()
			builtin.Register(reg)
			reqCtx := &requestContext{
				ctx: t.Context(), startTime: time.Now(),
				transformPlan: protocol.TransformPlan{ClientProtocol: protocol.Gemini, UpstreamProtocol: protocol.Codex, ActualModel: "gpt-test", NeedsTransform: true},
			}
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}
			recorder := newRecorder()
			server := newTestServer(&Server{protocolRegistry: reg})
			result, _, err := server.handleSuccessResponse(reqCtx, resp, resp.Header.Clone(), recorder, string(protocol.Codex), &streamReadStats{}, nil)
			if tc.status == "failed" {
				if err != nil || result.ResponseCommitted || gjson.GetBytes(result.SSEErrorEvent, "error.message").String() != "specific upstream reason" {
					t.Fatalf("failure = %+v, err = %v", result, err)
				}
				return
			}
			if err != nil || !result.ResponseCommitted || result.StreamDiagMsg != "" || result.InputTokens != 3 || result.OutputTokens != 2 {
				t.Fatalf("result = %+v, err = %v", result, err)
			}
			got := gjson.ParseBytes(recorder.Body.Bytes())
			if got.Get("responseId").String() != "r" || got.Get("candidates.0.finishReason").String() != tc.finish ||
				got.Get("candidates.0.content.parts.0.text").String() != "first" || got.Get("candidates.0.content.parts.1.text").String() != "second" {
				t.Fatalf("unexpected collected response: %s", got.Raw)
			}
		})
	}
}

// StreamDiagMsg 非空会让 forwardAttempt 把结果判为 599 并触发模型级冷却，
// 所以只有真实上游故障才允许写入：客户端取消必须留空，交给 499 路径。
func TestCodexOAuthNonStreamDiagnosticsOnlyForUpstreamFailure(t *testing.T) {
	partial := "event: response.output_item.done\n" +
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg-1","content":[{"type":"output_text","text":"ok"}]}}` + "\n\n"

	t.Run("client cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		reqCtx := &requestContext{ctx: ctx, startTime: time.Now(), responsesSSEUpstreamNonStream: true}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(partial)),
		}
		result, _, err := (newTestServer(&Server{})).handleSuccessResponse(
			reqCtx, resp, resp.Header.Clone(), newRecorder(), string(protocol.Codex), &streamReadStats{}, nil,
		)
		if err == nil {
			t.Fatalf("expected cancellation error")
		}
		if result.StreamDiagMsg != "" {
			t.Fatalf("客户端取消不得写入流诊断（会被误判为 599）: %q", result.StreamDiagMsg)
		}
	})

	t.Run("upstream failure", func(t *testing.T) {
		reqCtx := &requestContext{ctx: context.Background(), startTime: time.Now(), responsesSSEUpstreamNonStream: true}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: io.NopCloser(io.MultiReader(
				strings.NewReader(partial),
				iotest.ErrReader(errors.New("websocket: close 1006 (abnormal closure): unexpected EOF")),
			)),
		}
		result, _, err := (newTestServer(&Server{})).handleSuccessResponse(
			reqCtx, resp, resp.Header.Clone(), newRecorder(), string(protocol.Codex), &streamReadStats{}, nil,
		)
		if err == nil {
			t.Fatalf("expected upstream read error")
		}
		if result.StreamDiagMsg == "" {
			t.Fatalf("上游中断必须写入流诊断，否则不会归类为 599")
		}
		markIncompleteStreamForwardResult(result)
		if result.Status != util.StatusStreamIncomplete {
			t.Fatalf("status = %d, want %d", result.Status, util.StatusStreamIncomplete)
		}
	})
}

// 上游给出 finish_reason 就是 OpenAI 的语义终态，[DONE] 只是可选尾巴。
// 客户端常在这一刻断开，此时数据已完整，必须记 200 并计费，而不是 499。
func TestOpenAIStreamCompleteWithoutDoneMarkerSurvivesClientCancel(t *testing.T) {
	t.Parallel()

	chunk := func(payload string) string { return "data: " + payload + "\n\n" }
	partial := chunk(`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}`)
	complete := partial +
		chunk(`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`) +
		chunk(`{"id":"c1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":84932,"completion_tokens":2347,"total_tokens":87279,"prompt_tokens_details":{"cached_tokens":83968}}}`)

	// 上游数据读完后客户端断开：读取以 context.Canceled 收尾，且始终没有 [DONE]。
	newBody := func(sse string) io.ReadCloser {
		return io.NopCloser(io.MultiReader(
			strings.NewReader(sse),
			iotest.ErrReader(context.Canceled),
		))
	}

	t.Run("finish_reason without done marker", func(t *testing.T) {
		t.Parallel()
		reqCtx := &requestContext{ctx: context.Background(), startTime: time.Now(), isStreaming: true}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       newBody(complete),
		}
		result, _, err := (newTestServer(&Server{})).handleSuccessResponse(
			reqCtx, resp, resp.Header.Clone(), newRecorder(), string(protocol.OpenAI), &streamReadStats{}, nil,
		)
		if err != nil {
			t.Fatalf("上游已给出 finish_reason，客户端取消不得判为失败: %v", err)
		}
		if result.Status != http.StatusOK {
			t.Fatalf("status = %d, want %d", result.Status, http.StatusOK)
		}
		if result.OutputTokens != 2347 {
			t.Fatalf("usage 未计入: %#v", result)
		}
		if result.StreamDiagMsg != "" {
			t.Fatalf("流已完整不得写诊断（会被判为 599）: %q", result.StreamDiagMsg)
		}
	})

	t.Run("cancel before finish_reason", func(t *testing.T) {
		t.Parallel()
		reqCtx := &requestContext{ctx: context.Background(), startTime: time.Now(), isStreaming: true}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       newBody(partial),
		}
		_, _, err := (newTestServer(&Server{})).handleSuccessResponse(
			reqCtx, resp, resp.Header.Clone(), newRecorder(), string(protocol.OpenAI), &streamReadStats{}, nil,
		)
		if err == nil {
			t.Fatal("未见终态就取消必须保留失败语义，交给 499 路径")
		}
	})
}

// Antigravity 在终态块（finishReason）之后客户端断开时，数据已完整，按成功记账。
func TestAntigravityStreamCompleteSurvivesClientCancel(t *testing.T) {
	t.Parallel()

	partial := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]}}]}}` + "\n\n"
	complete := partial + `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":7,"candidatesTokenCount":5,"totalTokenCount":12}}}` + "\n\n"
	reg := protocol.NewRegistry()
	builtin.Register(reg)
	original := []byte(`{"model":"gemini-3-flash","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	translated, err := reg.TranslateRequest(protocol.Anthropic, protocol.Gemini, "gemini-3-flash", original, true)
	if err != nil {
		t.Fatal(err)
	}
	translated = append(append([]byte(`{"request":`), translated...), '}')
	run := func(sse string) (*fwResult, error) {
		reqCtx := &requestContext{
			ctx: context.Background(), startTime: time.Now(), isStreaming: true, antigravityOAuth: true,
			clientProtocol: protocol.Anthropic, upstreamProtocol: protocol.Gemini,
			transformPlan: protocol.TransformPlan{ClientProtocol: protocol.Anthropic, UpstreamProtocol: protocol.Gemini, OriginalModel: "gemini-3-flash", ActualModel: "gemini-3-flash", OriginalBody: original, TranslatedBody: translated, NeedsTransform: true},
		}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(io.MultiReader(strings.NewReader(sse), iotest.ErrReader(context.Canceled))),
		}
		result, _, err := (newTestServer(&Server{protocolRegistry: reg})).handleSuccessResponse(
			reqCtx, resp, resp.Header.Clone(), newRecorder(), string(protocol.Gemini), &streamReadStats{}, nil,
		)
		return result, err
	}

	t.Run("cancel after finish reason", func(t *testing.T) {
		t.Parallel()
		result, err := run(complete)
		if err != nil {
			t.Fatalf("终态块之后的客户端取消不得判为失败: %v", err)
		}
		if result.Status != http.StatusOK || result.StreamDiagMsg != "" {
			t.Fatalf("status=%d diag=%q", result.Status, result.StreamDiagMsg)
		}
		if result.OutputTokens != 5 {
			t.Fatalf("usage 未计入: %#v", result)
		}
	})

	t.Run("cancel before finish reason", func(t *testing.T) {
		t.Parallel()
		if _, err := run(partial); err == nil {
			t.Fatal("未见终态就取消必须保留失败语义，交给 499 路径")
		}
	})
}

// 598 语义比 599 更精确（冷却时长不同），流诊断不得把它降级覆盖。
func TestMarkIncompleteStreamForwardResultKeepsFirstByteTimeout(t *testing.T) {
	res := &fwResult{Status: util.StatusFirstByteTimeout, StreamDiagMsg: "流传输中断"}
	markIncompleteStreamForwardResult(res)
	if res.Status != util.StatusFirstByteTimeout {
		t.Fatalf("status = %d, want %d", res.Status, util.StatusFirstByteTimeout)
	}

	committed := &fwResult{Status: http.StatusOK, StreamDiagMsg: "流传输中断"}
	markIncompleteStreamForwardResult(committed)
	if committed.Status != util.StatusStreamIncomplete {
		t.Fatalf("status = %d, want %d", committed.Status, util.StatusStreamIncomplete)
	}
}

func TestHandleSuccessResponse_ExtractsUsageFromJSON(t *testing.T) {
	body := `{"usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":5,"cache_creation_input_tokens":7}}`
	res, forwardedBody := runHandleSuccessResponse(
		t,
		body,
		http.Header{"Content-Type": []string{"application/json"}},
		false,
		"anthropic",
	)

	if res.InputTokens != 10 || res.OutputTokens != 20 || res.CacheReadInputTokens != 5 || res.CacheCreationInputTokens != 7 {
		t.Fatalf("unexpected usage extracted: %+v", res)
	}

	if forwardedBody != body {
		t.Fatalf("unexpected response body forwarded: %q", forwardedBody)
	}
}

func TestHandleSuccessResponse_ExtractsUsageFromLargeCodexJSON(t *testing.T) {
	body := `{"id":"resp_1","object":"response","status":"completed","model":"gpt-5-codex","output":[{"type":"image_generation_call","result":"` +
		strings.Repeat("a", maxUsageBodySize+1) +
		`"}],"service_tier":"flex","usage":{"input_tokens":7765,"input_tokens_details":{"cached_tokens":0},"output_tokens":379,"total_tokens":8144}}`

	res, forwardedBody := runHandleSuccessResponse(
		t,
		body,
		http.Header{"Content-Type": []string{"application/json"}},
		false,
		"codex",
	)

	if res.InputTokens != 7765 || res.OutputTokens != 379 || res.CacheReadInputTokens != 0 || res.CacheCreationInputTokens != 0 {
		t.Fatalf("unexpected usage extracted from large JSON: %+v", res)
	}
	if res.ServiceTier != "flex" {
		t.Fatalf("unexpected service tier from large JSON: %q", res.ServiceTier)
	}

	if forwardedBody != body {
		t.Fatalf("large JSON response body was not forwarded unchanged")
	}
}

func TestHandleSuccessResponse_ExtractsUsageFromTextPlainSSE(t *testing.T) {
	body := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3,\"output_tokens\":0,\"cache_read_input_tokens\":1,\"cache_creation_input_tokens\":2}}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":4}}\n\n"
	res, forwardedBody := runHandleSuccessResponse(
		t,
		body,
		http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
		true,
		"anthropic",
	)

	if res.InputTokens != 3 || res.OutputTokens != 4 || res.CacheReadInputTokens != 1 || res.CacheCreationInputTokens != 2 {
		t.Fatalf("unexpected usage extracted: %+v", res)
	}

	if forwardedBody != body {
		t.Fatalf("unexpected response body forwarded: %q", forwardedBody)
	}
}

/**
 * @brief 验证最后一把 Key 限流后直接换渠道，显式渠道规则仍允许换 URL。
 * @param t 测试上下文。
 */
func TestProxy_MultiURL429KeyCooldownSkipsOtherURL(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scope string
		calls int32
	}{
		{name: "key cooldown", calls: 1},
		{name: "explicit channel cooldown", scope: model.CooldownScopeChannel, calls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var primaryCalls atomic.Int32
			limited := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				primaryCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":{"message":"Too many requests"}}`)
			})
			first := newTestHTTPServer(t, limited)
			second := newTestHTTPServer(t, limited)
			backup := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"backup","choices":[{"message":{"content":"ok"}}]}`)
			}))
			t.Cleanup(first.Close)
			t.Cleanup(second.Close)
			t.Cleanup(backup.Close)

			primary := testChannel{name: "primary", models: "gpt-test"}
			if tc.scope != "" {
				primary.cooldownDetectionRules = &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
					Enabled: true, Name: "Shared endpoint rate limit", StatusCodes: []int{http.StatusTooManyRequests},
					Scope: tc.scope, Mode: model.CooldownModeFixed, CooldownSeconds: 90,
				}}}
			}
			env := setupProxyTestEnv(t, []testChannel{primary, {name: "backup", models: "gpt-test"}}, map[int]string{
				0: first.URL + "\n" + second.URL,
				1: backup.URL,
			})

			response := doProxyRequest(t, env.engine, "/v1/chat/completions", map[string]any{
				"model": "gpt-test", "messages": []map[string]string{{"role": "user", "content": "hello"}},
			}, nil)
			if response.Code != http.StatusOK || gjson.GetBytes(response.Body.Bytes(), "id").String() != "backup" {
				t.Fatalf("status=%d response=%s, want backup response", response.Code, response.Body.String())
			}
			if calls := primaryCalls.Load(); calls != tc.calls {
				t.Fatalf("primary URL calls=%d, want %d", calls, tc.calls)
			}
			keys, err := env.store.GetAPIKeys(t.Context(), 1)
			if err != nil {
				t.Fatal(err)
			}
			wantKeyCooldown := tc.scope == ""
			if len(keys) != 1 || keys[0].IsCoolingDown(time.Now()) != wantKeyCooldown {
				t.Fatalf("primary Key cooldown should be %v", wantKeyCooldown)
			}
			for _, endpoint := range []string{first.URL, second.URL} {
				if cooled := env.server.urlSelector.IsCooledDown(1, endpoint); cooled == wantKeyCooldown {
					t.Fatalf("URL %s cooling=%v, want %v", endpoint, cooled, !wantKeyCooldown)
				}
			}
		})
	}
}

func TestClassifySSEErrorStatus_RateLimits(t *testing.T) {
	tests := []struct {
		name string
		body []byte
	}{
		{name: "turn_capacity_code_only", body: []byte(`{"type":"error","error":{"code":"turn_rate_limit_exceeded"}}`)},
		{name: "websocket_connection_limit", body: []byte(`{"type":"error","error":{"code":"websocket_connection_limit_reached"}}`)},
		{name: "model_capacity_nested", body: []byte(`{"type":"response.failed","response":{"error":{"code":"model_at_capacity"}}}`)},
		{name: "capacity_message", body: []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Service is at capacity"}}`)},
		{
			name: "openai_tokens_rate_limit_exceeded",
			body: []byte(`{"type":"error","error":{"type":"tokens","code":"rate_limit_exceeded","message":"Rate limit reached for gpt-5.5 in organization org-test on tokens per min (TPM): Limit 40000000, Used 40000000, Requested 29693. Please try again in 44ms.","param":null},"sequence_number":2}`),
		},
		{
			name: "too_many_requests",
			body: []byte(`{"type":"error","error":{"type":"too_many_requests","code":"too_many_requests","headers":{"x-ms-fe-error":"true"},"message":"Too Many Requests","param":null},"sequence_number":2}`),
		},
		{
			name: "responses_api_response_failed_nested_rate_limit",
			body: []byte(`{"type":"response.failed","response":{"id":"resp_5ca0fb7943504d6a93576c7fb7e3a760","object":"response","model":"gpt-5.6-sol","status":"failed","output":[],"error":{"code":"rate_limit_exceeded","message":"Upstream rate limit exceeded, please retry later"}}}`),
		},
		{
			name: "google_resource_exhausted",
			body: []byte(`{"error":{"code":429,"message":"Resource has been exhausted","status":"RESOURCE_EXHAUSTED"}}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifySSEErrorStatus(tt.body); got != http.StatusTooManyRequests {
				t.Fatalf("classifySSEErrorStatus()=%d, want %d", got, http.StatusTooManyRequests)
			}
		})
	}
}

// Only Google-shaped frames (numeric code plus string status) carry an HTTP
// status; another relay's numeric code must not turn a stream error into a
// client-facing 400 that skips failover.
func TestClassifySSEErrorStatus_NumericCodeRequiresGoogleStatus(t *testing.T) {
	if got := classifySSEErrorStatus([]byte(`{"error":{"code":400,"message":"upstream overloaded"}}`)); got != util.StatusSSEError {
		t.Fatalf("relay numeric code = %d, want %d", got, util.StatusSSEError)
	}
	if got := classifySSEErrorStatus([]byte(`{"error":{"code":503,"message":"No capacity","status":"UNAVAILABLE"}}`)); got != http.StatusServiceUnavailable {
		t.Fatalf("Google frame = %d, want 503", got)
	}
}

func TestClassifySSEErrorStatus_ContextLengthExceeded(t *testing.T) {
	tests := []struct {
		name string
		body []byte
	}{
		{
			name: "error_event",
			body: []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"Your input exceeds the context window of this model."}}`),
		},
		{
			name: "response_failed",
			body: []byte(`{"type":"response.failed","response":{"error":{"code":"context_too_large","message":"Your input exceeds the context window of this model."}}}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifySSEErrorStatus(tt.body); got != http.StatusBadRequest {
				t.Fatalf("classifySSEErrorStatus()=%d, want %d", got, http.StatusBadRequest)
			}
		})
	}
}

/**
 * @brief 验证内容策略拦截与托管生图参数错误的 SSE 事件按 400 返回客户端。
 * @param t 测试上下文。
 */
func TestClassifySSEErrorStatus_RequestContentRejection(t *testing.T) {
	for name, body := range map[string]string{
		"bio_policy_error":            `{"type":"error","error":{"code":"bio_policy","type":"invalid_request","message":"blocked"},"sequence_number":3}`,
		"cyber_policy_failed":         `{"type":"response.failed","response":{"status":"failed","error":{"code":"cyber_policy","message":"blocked"}}}`,
		"typeless_top_level":          `{"code":"bio_policy","message":"blocked","sequence_number":7}`,
		"image_generation_user_error": `{"type":"error","error":{"type":"image_generation_user_error","param":"complexity","message":"Complexity 'medium' is not supported for this image model."}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if got := classifySSEErrorStatus([]byte(body)); got != http.StatusBadRequest {
				t.Fatalf("classifySSEErrorStatus()=%d, want %d", got, http.StatusBadRequest)
			}
		})
	}
}

/**
 * @brief 验证 Anthropic 拒绝文案只在 SSE 错误没有明确 HTTP 状态时用于推断 400。
 * @param t 测试上下文。
 */
func TestClassifySSEErrorStatus_AnthropicContentRejectionPreservesExplicitStatus(t *testing.T) {
	for _, tc := range []struct {
		field string ///< 错误帧使用的顶层状态字段。
		want  int    ///< 优先于拒绝文案的上游状态。
	}{
		{field: "status", want: http.StatusTooManyRequests},
		{field: "status_code", want: http.StatusServiceUnavailable},
	} {
		t.Run(tc.field, func(t *testing.T) {
			body := fmt.Appendf(nil, `{"type":"error",%q:%d,"error":{"type":"invalid_request_error","message":"claude refusal (cyber): blocked"}}`, tc.field, tc.want)
			if got := classifySSEErrorStatus(body); got != tc.want {
				t.Fatalf("classifySSEErrorStatus()=%d, want %d", got, tc.want)
			}
		})
	}
}

/**
 * @brief 验证错误帧嵌套层级的响应头按外层优先提取，且仍只转发白名单头。
 * @param t 测试上下文。
 */
func TestWebsocketErrorStatusAndHeaders_NestedHeaders(t *testing.T) {
	t.Run("issue_7600_error_headers", func(t *testing.T) {
		body := []byte(`{"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","headers":{"retry-after":"326","retry-after-ms":"326000"}},"sequence_number":3}`)
		status, headers := websocketErrorStatusAndHeaders(body)
		if status != 0 {
			t.Fatalf("status=%d, want 0 without top-level status", status)
		}
		if got := headers.Get("Retry-After"); got != "326" {
			t.Fatalf("Retry-After=%q, want 326", got)
		}
		if got := headers.Get("Retry-After-Ms"); got != "326000" {
			t.Fatalf("Retry-After-Ms=%q, want 326000", got)
		}
	})
	t.Run("outer_level_wins", func(t *testing.T) {
		body := []byte(`{
			"type":"error",
			"status":429,
			"headers":{"Retry-After":"","x-request-id":"req-outer"},
			"body":{"headers":{"x-ratelimit-remaining-requests":0},"error":{"headers":{"X-Request-Id":"req-body-error","Set-Cookie":"unsafe=1"}}},
			"error":{"headers":{"retry-after":"30","openai-request-id":"req-error"}},
			"response":{"error":{"headers":{"x-ratelimit-reset-requests":"1s","openai-request-id":"req-response"}}}
		}`)
		status, headers := websocketErrorStatusAndHeaders(body)
		if status != http.StatusTooManyRequests {
			t.Fatalf("status=%d, want 429", status)
		}
		want := http.Header{
			"X-Request-Id":                   {"req-outer"},
			"X-Ratelimit-Remaining-Requests": {"0"},
			"Openai-Request-Id":              {"req-error"},
			"X-Ratelimit-Reset-Requests":     {"1s"},
		}
		if !reflect.DeepEqual(headers, want) {
			t.Fatalf("headers=%v, want %v (blank outer Retry-After shadows nested value)", headers, want)
		}
	})
}

/**
 * @brief 验证内容拒绝的 HTTP 和未提交 SSE 错误以 400 返回客户端，不换渠道、不写冷却。
 * @param t 测试上下文。
 */
func TestProxy_RequestContentRejectionReturns400WithoutRetryOrCooldown(t *testing.T) {
	t.Parallel()
	/**
	 * @brief 模拟 Responses 错误前已收到创建事件但未提交下游响应。
	 */
	const responseCreated = "data: " + `{"type":"response.created","response":{"id":"resp-blocked","status":"in_progress"}}` + "\n\n"
	for name, tc := range map[string]struct {
		upstreamProtocol string            ///< 客户端与上游使用同一协议。
		upstreamStatus   int               ///< SSE 传输层仍为 HTTP 200。
		upstreamBody     string            ///< 原始上游正文，SSE 包含事件边界。
		wantFields       map[string]string ///< 客户端 HTTP 400 正文中应保留的错误字段。
	}{
		"bio_policy_error": {
			upstreamProtocol: "codex",
			upstreamStatus:   http.StatusOK,
			upstreamBody:     responseCreated + "data: " + `{"type":"error","error":{"code":"bio_policy","type":"invalid_request","message":"This content was flagged for possible biological risk."},"sequence_number":2}` + "\n\n",
			wantFields:       map[string]string{"error.code": "bio_policy"},
		},
		"image_generation_failed": {
			upstreamProtocol: "codex",
			upstreamStatus:   http.StatusOK,
			upstreamBody:     responseCreated + "data: " + `{"type":"response.failed","response":{"id":"resp-image","status":"failed","error":{"type":"image_generation_user_error","param":"complexity","message":"Complexity 'medium' is not supported for this image model."}},"sequence_number":4}` + "\n\n",
			wantFields:       map[string]string{"response.error.type": "image_generation_user_error"},
		},
		"typeless_policy": {
			upstreamProtocol: "codex",
			upstreamStatus:   http.StatusOK,
			upstreamBody:     responseCreated + "data: " + `{"error":{"code":"cyber_policy","message":"blocked"},"sequence_number":7}` + "\n\n",
			wantFields:       map[string]string{"error.code": "cyber_policy"},
		},
		"anthropic_http_output_filter": {
			upstreamProtocol: "anthropic",
			upstreamStatus:   http.StatusBadRequest,
			upstreamBody:     `{"type":"error","error":{"type":"invalid_request_error","message":"Output blocked by content filtering policy"}}`,
			wantFields:       map[string]string{"error.type": "invalid_request_error", "error.message": "Output blocked by content filtering policy"},
		},
		"anthropic_sse_claude_refusal": {
			upstreamProtocol: "anthropic",
			upstreamStatus:   http.StatusOK,
			upstreamBody:     "event: error\ndata: " + `{"type":"error","error":{"type":"invalid_request_error","message":"claude refusal (cyber): blocked"}}` + "\n\n",
			wantFields:       map[string]string{"error.type": "invalid_request_error", "error.message": "claude refusal (cyber): blocked"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stream := tc.upstreamStatus == http.StatusOK
			contentType := "application/json"
			if stream {
				contentType = "text/event-stream"
			}
			var firstCalls, secondCalls atomic.Int32
			upstream1 := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				firstCalls.Add(1)
				w.Header().Set("Content-Type", contentType)
				w.WriteHeader(tc.upstreamStatus)
				_, _ = io.WriteString(w, tc.upstreamBody)
			}))
			defer upstream1.Close()
			upstream2 := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				secondCalls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"resp-unexpected","status":"completed","output":[]}}`+"\n\n")
			}))
			defer upstream2.Close()

			path, modelName := "/v1/responses", "gpt-test"
			requestBody := map[string]any{"model": modelName, "stream": stream, "input": "blocked prompt"}
			if tc.upstreamProtocol == "anthropic" {
				path, modelName = "/v1/messages", "claude-test"
				requestBody = map[string]any{
					"model": modelName, "stream": stream, "max_tokens": 16,
					"messages": []map[string]string{{"role": "user", "content": "blocked prompt"}},
				}
			}
			env := setupProxyTestEnv(t, []testChannel{
				{name: "policy-blocked", upstreamProtocol: tc.upstreamProtocol, models: modelName, apiKey: "sk-first", priority: 100},
				{name: "must-not-run", upstreamProtocol: tc.upstreamProtocol, models: modelName, apiKey: "sk-second", priority: 50},
			}, map[int]string{0: upstream1.URL, 1: upstream2.URL})

			w := doProxyRequest(t, env.engine, path, requestBody, nil)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("status=%d, want 400; body=%s", w.Code, w.Body.String())
			}
			for path, want := range tc.wantFields {
				if got := gjson.GetBytes(w.Body.Bytes(), path).String(); got != want {
					t.Fatalf("%s=%q, want %q; body=%s", path, got, want, w.Body.String())
				}
			}
			if firstCalls.Load() != 1 || secondCalls.Load() != 0 {
				t.Fatalf("upstream calls first=%d second=%d, want 1/0", firstCalls.Load(), secondCalls.Load())
			}
			ctx := context.Background()
			keyCooldowns, err := env.store.GetAllKeyCooldowns(ctx)
			if err != nil || len(keyCooldowns) != 0 {
				t.Fatalf("key cooldowns=%v err=%v, want none", keyCooldowns, err)
			}
			modelCooldowns, err := env.store.GetAllModelCooldowns(ctx)
			if err != nil || len(modelCooldowns) != 0 {
				t.Fatalf("model cooldowns=%v err=%v, want none", modelCooldowns, err)
			}
			channelCooldowns, err := env.store.GetAllChannelCooldowns(ctx)
			if err != nil || len(channelCooldowns) != 0 {
				t.Fatalf("channel cooldowns=%v err=%v, want none", channelCooldowns, err)
			}
		})
	}
}

// 加密内容失效是请求语义错误：真实 SSE 事件不带 status，也必须按 400 分类，
// 才能触发同渠道修复并只冷却当前模型。
func TestClassifySSEErrorStatus_InvalidEncryptedContent(t *testing.T) {
	for name, body := range map[string]string{
		"error_event":     `{"type":"error","error":{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"Encrypted function output content could not be decrypted or decoded.","param":null},"sequence_number":1}`,
		"response_failed": `{"type":"response.failed","response":{"status":"failed","error":{"code":"invalid_encrypted_content","message":"Encrypted function output content could not be decrypted or decoded."}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if got := classifySSEErrorStatus([]byte(body)); got != http.StatusBadRequest {
				t.Fatalf("classifySSEErrorStatus()=%d, want %d", got, http.StatusBadRequest)
			}
		})
	}
}

// Anthropic 的语义终态是 message_delta.stop_reason：之后断流不算截断；
// 随后的 message_stop 仍要原样透传，不能读到 stop_reason 就停止读取。
func TestHandleSuccessResponse_AnthropicStopReasonIsTerminal(t *testing.T) {
	const (
		delta     = "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"
		nullDelta = "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":null},\"usage\":{\"output_tokens\":1}}\n\n"
		stop      = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	)
	for _, tt := range []struct {
		name     string
		body     string
		wantDiag bool
	}{
		{name: "stop_reason without message_stop", body: delta},
		{name: "stop_reason then message_stop", body: delta + stop},
		{name: "null stop_reason", body: nullDelta, wantDiag: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res, got := runHandleSuccessResponse(t, tt.body, http.Header{"Content-Type": []string{"text/event-stream"}}, true, "anthropic")
			if (res.StreamDiagMsg != "") != tt.wantDiag || got != tt.body {
				t.Fatalf("StreamDiagMsg=%q body=%q, want diag=%v and passthrough %q", res.StreamDiagMsg, got, tt.wantDiag, tt.body)
			}
		})
	}
}

// TestHandleSuccessResponse_StreamDiagMsg_NonAnthropicNoUsage 测试非anthropic渠道无usage不设置诊断
func TestHandleSuccessResponse_StreamDiagMsg_NonAnthropicNoUsage(t *testing.T) {
	// 非anthropic渠道流式响应无usage是正常的
	body := "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"
	res, _ := runHandleSuccessResponse(
		t,
		body,
		http.Header{"Content-Type": []string{"text/event-stream"}},
		true,
		"openai",
	)

	// 非anthropic渠道无usage不应该设置诊断消息
	if res.StreamDiagMsg != "" {
		t.Errorf("expected empty StreamDiagMsg for non-anthropic channel, got: %s", res.StreamDiagMsg)
	}
}

// TestBuildStreamDiagnostics_StreamComplete 验证检测到流结束标志时即使有streamErr也不触发诊断
func TestBuildStreamDiagnostics_StreamComplete(t *testing.T) {
	tests := []struct {
		name             string
		streamErr        error
		streamComplete   bool
		upstreamProtocol string
		wantDiag         bool
		reason           string
	}{
		{
			name:             "http2_closed_with_stream_complete",
			streamErr:        errors.New("http2: response body closed"),
			streamComplete:   true,
			upstreamProtocol: "anthropic",
			wantDiag:         false,
			reason:           "检测到流结束标志，http2关闭是正常结束",
		},
		{
			name:             "http2_closed_without_stream_complete",
			streamErr:        errors.New("http2: response body closed"),
			streamComplete:   false,
			upstreamProtocol: "anthropic",
			wantDiag:         true,
			reason:           "无流结束标志时http2关闭是异常中断",
		},
		{
			name:             "unexpected_eof_with_stream_complete",
			streamErr:        errors.New("unexpected EOF"),
			streamComplete:   true,
			upstreamProtocol: "anthropic",
			wantDiag:         false,
			reason:           "检测到流结束标志，EOF可能是正常关闭",
		},
		{
			name:             "stream_error_with_stream_complete",
			streamErr:        errors.New("stream error: stream ID 7; INTERNAL_ERROR"),
			streamComplete:   true,
			upstreamProtocol: "codex",
			wantDiag:         false,
			reason:           "codex渠道检测到流结束标志也不应触发诊断",
		},
		{
			name:             "anthropic_clean_eof_without_message_stop",
			streamErr:        nil,
			streamComplete:   false,
			upstreamProtocol: "anthropic",
			wantDiag:         true,
			reason:           "Anthropic 流必以 message_stop 收尾，干净 EOF 缺终止事件是断流",
		},
		{
			name:             "openai_clean_eof_without_done",
			streamErr:        nil,
			streamComplete:   false,
			upstreamProtocol: "openai",
			wantDiag:         false,
			reason:           "OpenAI 兼容上游可合法省略 [DONE]，正常EOF不触发诊断",
		},
		{
			name:             "no_error_with_stream_complete",
			streamErr:        nil,
			streamComplete:   true,
			upstreamProtocol: "openai",
			wantDiag:         false,
			reason:           "无错误且有流结束标志，无诊断",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			readStats := &streamReadStats{totalBytes: 1024, readCount: 4}
			diag := buildStreamDiagnostics(tt.streamErr, readStats, tt.streamComplete, tt.upstreamProtocol, "text/event-stream")

			hasDiag := diag != ""
			if hasDiag != tt.wantDiag {
				t.Errorf("%s: got diag=%q, wantDiag=%v", tt.reason, diag, tt.wantDiag)
			}
		})
	}
}

func TestCodexBodyWithoutThinking_RemovesReasoningControls(t *testing.T) {
	body := []byte(`{
		"model":"gpt-5-codex",
		"reasoning":{"effort":"medium","summary":"auto"},
		"include":["reasoning.encrypted_content","file_search_call.results"],
		"input":[
			{"type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"drop"}]},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"keep"}]}
		]
	}`)

	got, ok := codexBodyWithoutThinking(body)
	if !ok {
		t.Fatal("codexBodyWithoutThinking returned ok=false")
	}
	text := string(got)
	if strings.Contains(text, `"reasoning"`) {
		t.Fatalf("retry body should remove reasoning controls, got %s", text)
	}
	if strings.Contains(text, `reasoning.encrypted_content`) {
		t.Fatalf("retry body should remove reasoning include, got %s", text)
	}
	if !strings.Contains(text, `file_search_call.results`) ||
		!strings.Contains(text, `"type":"message"`) {
		t.Fatalf("retry body should preserve unrelated include and message input, got %s", text)
	}
	assertFieldOrder(t, text, `"model"`, `"include"`, `"input"`)
}

func TestIsInvalidEncryptedContentErrorRecognizesPackyMessage(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "Packy invalid argument",
			body: `{"error":{"message":"Could not decrypt the provided encrypted_content. Ensure the value is the unmodified encrypted_content from a previous response.","type":"packy_invalid-argument","code":"invalid-argument"}}`,
			want: true,
		},
		{
			name: "legacy Codex response",
			body: `{"error":{"message":"The encrypted content could not be verified. Reason: Encrypted content could not be decrypted or parsed.","type":"invalid_request_error","param":"","code":"invalid_encrypted_content"}}`,
			want: true,
		},
		{
			name: "response.failed nests the code",
			body: `{"type":"response.failed","response":{"status":"failed","error":{"code":"invalid_encrypted_content","message":"Encrypted function output content could not be decrypted or decoded."}}}`,
			want: true,
		},
		{
			name: "response.failed nests the message",
			body: `{"type":"response.failed","response":{"status":"failed","error":{"message":"The encrypted content for item fc_1 could not be verified. Reason: Encrypted content could not be decrypted or parsed."}}}`,
			want: true,
		},
		{
			name: "generic decryption failure",
			body: `{"error":{"message":"Could not decrypt the provided request token."}}`,
			want: false,
		},
		{
			name: "encrypted content without replay provenance",
			body: `{"error":{"message":"Could not decrypt encrypted_content."}}`,
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isInvalidEncryptedContentError([]byte(tc.body)); got != tc.want {
				t.Fatalf("isInvalidEncryptedContentError()=%v, want %v for %s", got, tc.want, tc.body)
			}
		})
	}
}

func TestCodexBodyWithoutEncryptedInputItemsPreservesCompactionAndToolHistory(t *testing.T) {
	t.Parallel()

	body := []byte(`{"model":"gpt-5.5","input":[
		{"type":"compaction","encrypted_content":"opaque-summary"},
		{"type":"reasoning","summary":[],"encrypted_content":"opaque-reasoning"},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]},
		{"type":"function_call","call_id":"call-1","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"call-1","output":"ok"}
	]}`)

	got, ok := codexBodyWithoutEncryptedInputItems(body)
	if !ok {
		t.Fatal("codexBodyWithoutEncryptedInputItems returned ok=false")
	}
	items := gjson.GetBytes(got, "input").Array()
	if len(items) != 4 {
		t.Fatalf("retry input items=%d, want 4: %s", len(items), got)
	}
	if compaction := gjson.GetBytes(got, "input.0"); compaction.Get("type").String() != "compaction" ||
		compaction.Get("encrypted_content").String() != "opaque-summary" {
		t.Fatalf("encrypted compaction was changed or removed: %s", got)
	}
	if gjson.GetBytes(got, "input.#(type==reasoning)").Exists() {
		t.Fatalf("encrypted reasoning should be removed: %s", got)
	}
	for index, wantType := range []string{"message", "function_call", "function_call_output"} {
		if gotType := gjson.GetBytes(got, fmt.Sprintf("input.%d.type", index+1)).String(); gotType != wantType {
			t.Fatalf("input.%d.type=%q, want %q: %s", index+1, gotType, wantType, got)
		}
	}
	if gotCallID := gjson.GetBytes(got, "input.3.call_id").String(); gotCallID != "call-1" {
		t.Fatalf("tool output call_id=%q, want call-1: %s", gotCallID, got)
	}
}

func TestCodexBodyWithoutEncryptedInputItemsOnlyRemovesEncryptedReasoning(t *testing.T) {
	t.Parallel()

	body := []byte(`{"model":"gpt-5.5","input":[
		{"type":"reasoning","summary":[{"type":"summary_text","text":"clear reasoning"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}
	]}`)

	if got, ok := codexBodyWithoutEncryptedInputItems(body); ok || got != nil {
		t.Fatalf("plain reasoning must not be stripped by encrypted-content retry: ok=%v body=%s", ok, got)
	}
}

func TestCodexBodyWithoutEncryptedInputItemsDecodesRelayAgentMessages(t *testing.T) {
	t.Parallel()

	const payload = "收到任务\n继续"
	body := []byte(`{"model":"gpt-5.5","input":[
		{"type":"agent_message","id":"amsg_relay","author":"/root/worker","recipient":"/root","content":[
			{"type":"input_text","text":"Message Type: MESSAGE\nPayload:\n"},
			{"type":"encrypted_content","encrypted_content":"c2a-msg-v1:` + base64.StdEncoding.EncodeToString([]byte(payload)) + `"}
		]},
		{"type":"agent_message","id":"amsg_genuine","content":[{"type":"encrypted_content","encrypted_content":"gAAAAABgenuine"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}
	]}`)

	got, ok := codexBodyWithoutEncryptedInputItems(body)
	if !ok {
		t.Fatal("relay-forged agent_message content should produce a retry body")
	}
	if n := len(gjson.GetBytes(got, "input").Array()); n != 3 {
		t.Fatalf("retry input items=%d, want 3: %s", n, got)
	}
	decoded := gjson.GetBytes(got, "input.0.content.1")
	if decoded.Get("type").String() != "input_text" || decoded.Get("text").String() != payload || decoded.Get("encrypted_content").Exists() {
		t.Fatalf("relay carrier should become plaintext input_text, got %s", decoded.Raw)
	}
	if header := gjson.GetBytes(got, "input.0.content.0.text").String(); header != "Message Type: MESSAGE\nPayload:\n" {
		t.Fatalf("agent_message header changed: %q", header)
	}
	if genuine := gjson.GetBytes(got, "input.1.content.0"); genuine.Get("type").String() != "encrypted_content" ||
		genuine.Get("encrypted_content").String() != "gAAAAABgenuine" {
		t.Fatalf("genuine encrypted agent_message content must stay intact, got %s", genuine.Raw)
	}

	undecodable := []byte(`{"input":[{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"c2a-msg-v1:%%%"}]}]}`)
	if got, ok := codexBodyWithoutEncryptedInputItems(undecodable); ok || got != nil {
		t.Fatalf("undecodable carrier must not produce a retry body: ok=%v body=%s", ok, got)
	}
}

func TestCodexBodyWithoutEncryptedContentPreservesCompaction(t *testing.T) {
	t.Parallel()

	body := []byte(`{"model":"gpt-5.5","input":[
		{"type":"compaction","encrypted_content":"opaque-summary"},
		{"type":"compaction_summary","encrypted_content":"opaque-summary-2"},
		{"type":"reasoning","encrypted_content":"opaque-reasoning"},
		{"type":"message","role":"user","content":"continue"}
	]}`)

	got, ok := codexBodyWithoutEncryptedContent(body)
	if !ok {
		t.Fatal("codexBodyWithoutEncryptedContent returned ok=false")
	}
	if gjson.GetBytes(got, "input.0.type").String() != "compaction" ||
		gjson.GetBytes(got, "input.0.encrypted_content").String() != "opaque-summary" {
		t.Fatalf("encrypted compaction was changed or removed: %s", got)
	}
	if gjson.GetBytes(got, "input.1.type").String() != "compaction_summary" ||
		gjson.GetBytes(got, "input.1.encrypted_content").String() != "opaque-summary-2" {
		t.Fatalf("encrypted compaction summary was changed or removed: %s", got)
	}
	if gjson.GetBytes(got, "input.2.encrypted_content").Exists() {
		t.Fatalf("reasoning encrypted_content should be removed: %s", got)
	}
}

func TestCodexBodyWithoutEncryptedContentPreservesLargeValuesAndDottedKeys(t *testing.T) {
	body := []byte(`{"input":[{"type":"compaction","encrypted_content":"keep","metadata":{"turn.id":9007199254740993123456789}},{"type":"tool_result","payload":{"encrypted_content":"drop","turn.id":9007199254740993123456789}}]}`)

	got, ok := codexBodyWithoutEncryptedContent(body)
	if !ok {
		t.Fatal("codexBodyWithoutEncryptedContent returned ok=false")
	}
	if !bytes.Contains(got, []byte(`"turn.id":9007199254740993123456789`)) {
		t.Fatalf("large dotted-key value was changed: %s", got)
	}
	if !bytes.Contains(got, []byte(`"type":"compaction","encrypted_content":"keep"`)) {
		t.Fatalf("compaction payload was changed: %s", got)
	}
	if bytes.Contains(got, []byte(`"encrypted_content":"drop"`)) {
		t.Fatalf("non-compaction encrypted content was retained: %s", got)
	}
}

func TestResponsesRetryBodyForMissingRequiredParameter_DropsInputItem(t *testing.T) {
	t.Parallel()
	body := []byte(`{
		"model":"gpt-5.6-sol",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"keep-user"}]},
			{"type":"message","id":"msg_item_empty","role":"assistant","content":[{"type":"output_text"}],"status":"completed"},
			{"type":"agent_message","content":[{"type":"input_text","text":"follow-up"}]}
		]
	}`)
	res := &fwResult{
		Status: http.StatusBadRequest,
		Body:   []byte(`{"error":{"code":"missing_required_parameter","message":"Missing required parameter: 'input[1].content[0].text'.","param":"input[1].content[0].text","type":"invalid_request_error"}}`),
	}
	plan := protocol.TransformPlan{TranslatedBody: body}

	got, strategy, ok := responsesRetryBodyForMissingRequiredParameter(plan, res)
	if !ok {
		t.Fatal("responsesRetryBodyForMissingRequiredParameter returned ok=false")
	}
	if strategy != stripMissingRequiredInputStrategy {
		t.Fatalf("strategy=%q, want %s", strategy, stripMissingRequiredInputStrategy)
	}
	items := gjson.GetBytes(got, "input").Array()
	if len(items) != 2 {
		t.Fatalf("input items=%d body=%s, want 2", len(items), got)
	}
	if items[0].Get("role").String() != "user" || items[0].Get("content.0.text").String() != "keep-user" {
		t.Fatalf("user item lost: %s", got)
	}
	if items[1].Get("type").String() != "agent_message" || items[1].Get("content.0.text").String() != "follow-up" {
		t.Fatalf("follow-up item lost: %s", got)
	}
	assertFieldOrder(t, string(got), `"model"`, `"input"`)
}

func TestResponsesRetryBodyForMissingRequiredParameter_IgnoresNonMatchingErrors(t *testing.T) {
	t.Parallel()
	body := []byte(`{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"keep"}]}]}`)
	plan := protocol.TransformPlan{TranslatedBody: body}

	cases := []struct {
		name string
		res  *fwResult
	}{
		{
			name: "not 400",
			res:  &fwResult{Status: http.StatusUnprocessableEntity, Body: []byte(`{"error":{"code":"missing_required_parameter","param":"input[0].content[0].text"}}`)},
		},
		{
			name: "other code",
			res:  &fwResult{Status: http.StatusBadRequest, Body: []byte(`{"error":{"code":"unsupported_parameter","param":"input[0].content[0].text"}}`)},
		},
		{
			name: "committed",
			res: &fwResult{
				Status: http.StatusBadRequest, ResponseCommitted: true,
				Body: []byte(`{"error":{"code":"missing_required_parameter","param":"input[0].content[0].text"}}`),
			},
		},
		{
			name: "param not input",
			res:  &fwResult{Status: http.StatusBadRequest, Body: []byte(`{"error":{"code":"missing_required_parameter","param":"reasoning.effort"}}`)},
		},
		{
			name: "index out of range",
			res:  &fwResult{Status: http.StatusBadRequest, Body: []byte(`{"error":{"code":"missing_required_parameter","param":"input[9].content[0].text"}}`)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, _, ok := responsesRetryBodyForMissingRequiredParameter(plan, tc.res); ok {
				t.Fatalf("%s: expected no retry", tc.name)
			}
		})
	}
}

func TestRetryBodyForRejectedRequest_StripsMissingRequiredInput(t *testing.T) {
	t.Parallel()
	body := []byte(`{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"keep"}]},{"type":"message","role":"assistant","content":[{"type":"output_text"}]}]}`)
	res := &fwResult{
		Status: http.StatusBadRequest,
		Body:   []byte(`{"error":{"code":"missing_required_parameter","message":"Missing required parameter: 'input[1].content[0].text'."}}`),
	}
	plan := protocol.TransformPlan{TranslatedBody: body}

	got, strategy, ok := retryBodyForRejectedRequest(protocol.OpenAI, nil, nil, plan, res)
	if !ok {
		t.Fatal("retryBodyForRejectedRequest returned ok=false")
	}
	if strategy != stripMissingRequiredInputStrategy {
		t.Fatalf("strategy=%q, want %s", strategy, stripMissingRequiredInputStrategy)
	}
	if gjson.GetBytes(got, "input.#").Int() != 1 {
		t.Fatalf("expected one remaining input item, got %s", got)
	}
}

func TestAnthropicRetryBodyFor400PreservesOrderWhileDowngradingThinking(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"claude-opus-4-6","thinking":{"type":"adaptive"},"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"keep this","cache_control":{"type":"ephemeral"}}]}],"output_config":{"effort":"high","format":{"type":"json"}},"metadata":{"keep":true}}`)
	res := &fwResult{
		Status: http.StatusBadRequest,
		Body:   []byte(`{"error":{"type":"invalid_request_error","message":"thinking blocks are not supported"}}`),
	}

	got, strategy, ok := anthropicRetryBodyFor400(protocol.Anthropic, nil, nil, protocol.TransformPlan{TranslatedBody: body}, res)
	if !ok || strategy != "downgrade_anthropic_thinking" {
		t.Fatalf("retry = (%q, %v), body=%s", strategy, ok, got)
	}
	if gjson.GetBytes(got, "thinking").Exists() || gjson.GetBytes(got, "output_config.effort").Exists() {
		t.Fatalf("thinking controls survived downgrade: %s", got)
	}
	if gotFormat := gjson.GetBytes(got, "output_config.format.type").String(); gotFormat != "json" {
		t.Fatalf("output_config.format.type = %q, body=%s", gotFormat, got)
	}
	if blockType := gjson.GetBytes(got, "messages.0.content.0.type").String(); blockType != "text" {
		t.Fatalf("thinking block type = %q, body=%s", blockType, got)
	}
	assertFieldOrder(t, string(got), `"model"`, `"messages"`, `"output_config"`, `"metadata"`)
}

/**
 * @brief 验证 API Key/OAuth 的 Messages 与计数出站保留各 advisor 基模型及渠道规则优先级。
 * @param t 测试上下文。
 */
func TestAnthropicBuildProxyRequestFallsBackRejectedToolPropertyNames(t *testing.T) {
	const (
		bracketSchema = `{"type":"object","properties":{"a[b]":{"type":"string"}}}`
		nestedSchema  = `{"type":"object","$defs":{"x":{"properties":{"bad key":{}}}}}`
		validSchema   = `{"type":"object","properties":{"path":{"type":"string","enum":["a[b]"]}}}`
		inlineSchema  = `{"type":"object","properties":{"q?":{}}}`
	)
	tools := `[
		{"name":"bracket","description":"Pick","strict":true,"input_schema":` + bracketSchema + `},
		{"name":"nested","input_schema":` + nestedSchema + `},
		{"name":"valid","strict":true,"input_schema":` + validSchema + `},
		{"type":"web_search_20250305","name":"web_search","input_schema":` + bracketSchema + `}
	]`
	messages := `[{"role":"user","content":[{"type":"text","text":"hi"},
		{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"inline","input_schema":` + inlineSchema + `}}}]}]`
	for _, mode := range []string{"messages", "count_tokens"} {
		for _, override := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/override=%t", mode, override), func(t *testing.T) {
				cfg := &model.Config{ID: 94, Name: "tool-schema", URLs: channelURLsForTest("https://api.anthropic.com")}
				if override {
					cfg.CustomRequestRules = &model.CustomRequestRules{Body: []model.CustomBodyRule{{
						Action: model.RuleActionOverride, Path: "tools.0.description", Value: json.RawMessage(`"custom"`),
					}}}
				}
				body := []byte(`{"model":"claude-sonnet-4-6","max_tokens":1024,"messages":` + messages + `,"tools":` + tools + `}`)
				requestPath := "/v1/messages"
				if mode == "count_tokens" {
					requestPath += "/count_tokens"
				}
				requestContext := &requestContext{
					ctx: context.Background(), startTime: time.Now(),
					clientProtocol: protocol.Anthropic, upstreamProtocol: protocol.Anthropic,
				}
				request, err := (newTestServer(&Server{})).buildProxyRequest(requestContext, cfg, "tool-schema-key", http.MethodPost,
					body, http.Header{"Content-Type": {"application/json"}}, "", requestPath, cfg.GetURLs()[0])
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = request.Body.Close() }()
				out, err := io.ReadAll(request.Body)
				if err != nil {
					t.Fatal(err)
				}
				wantFallback := map[string]string{
					"tools.0":                              "Pick\n\n" + anthropicToolSchemaFallbackPrefix + bracketSchema,
					"tools.1":                              anthropicToolSchemaFallbackPrefix + nestedSchema,
					"messages.0.content.1.tool.definition": anthropicToolSchemaFallbackPrefix + inlineSchema,
				}
				if override {
					wantFallback["tools.0"] = "custom"
				}
				for path, wantDescription := range wantFallback {
					tool := gjson.GetBytes(out, path)
					if got := tool.Get("description").String(); got != wantDescription {
						t.Fatalf("%s description=%q, want %q; body=%s", path, got, wantDescription, out)
					}
					if got := tool.Get("input_schema").Raw; got != `{"type":"object"}` {
						t.Fatalf("%s input_schema=%s; body=%s", path, got, out)
					}
					if tool.Get("strict").Exists() {
						t.Fatalf("%s kept strict: %s", path, out)
					}
				}
				for path, wantSchema := range map[string]string{"tools.2": validSchema, "tools.3": bracketSchema} {
					tool := gjson.GetBytes(out, path)
					if got := tool.Get("input_schema").Raw; got != wantSchema || tool.Get("description").Exists() {
						t.Fatalf("%s was rewritten: %s", path, out)
					}
				}
				if !gjson.GetBytes(out, "tools.2.strict").Bool() {
					t.Fatalf("valid tool lost strict: %s", out)
				}
			})
		}
	}
}

func TestAnthropicBuildProxyRequestNormalizesAdvisorToolModels(t *testing.T) {
	credentialJSON := anthropicProxyTestCredential(t, "advisor-access")
	const tools = `[
		{"type":"advisor_20260301","name":"advisor","model":"claude-opus-5-5(high)"},
		{"type":" ADVISOR_20260301 ","name":"budget","model":" claude-haiku-4-5-20251001(8192) "},
		{"type":"advisor_20260301","name":"disabled","model":"claude-sonnet-4-6(none)"},
		{"type":"advisor_20260301","name":"auto","model":"claude-opus-4-6(auto)"},
		{"type":"advisor_20260301","name":"custom","model":"claude-opus-5-5(custom)"},
		{"type":"advisor_20260301","name":"plain","model":"claude-haiku-4-5-20251001"},
		{"type":"custom_tool","name":"helper","model":"keep-me(high)"},
		{"name":"Read","model":"keep-me(8192)","input_schema":{"type":"object"}},
		{"type":"advisor_20260301","name":"numeric","model":42},
		{"type":"advisor_20260301","name":"null","model":null},
		{"type":"advisor_20260301","name":"missing"},
		{"type":"advisor_20260301","name":"empty","model":""},
		{"type":"advisor_20260301","name":"no-base","model":"(high)"}
	]`
	wantModels := []any{
		"claude-opus-5-5", "claude-haiku-4-5-20251001", "claude-sonnet-4-6", "claude-opus-4-6",
		"claude-opus-5-5(custom)", "claude-haiku-4-5-20251001", "keep-me(high)", "keep-me(8192)",
		float64(42), nil, nil, "", "(high)",
	}
	for _, oauth := range []bool{false, true} {
		for _, native := range []bool{false, true} {
			for _, mode := range []string{"messages", "stream", "count_tokens"} {
				for _, override := range []bool{false, true} {
					t.Run(fmt.Sprintf("oauth=%t/native=%t/%s/override=%t", oauth, native, mode, override), func(t *testing.T) {
						cfg := &model.Config{Name: "advisor", URLs: channelURLsForTest("https://api.anthropic.com")}
						if oauth {
							cfg.AuthType, cfg.OAuthCredential = model.AuthTypeAnthropicOAuth, credentialJSON
						}
						if override {
							cfg.CustomRequestRules = &model.CustomRequestRules{Body: []model.CustomBodyRule{{
								Action: model.RuleActionOverride, Path: "tools.0.model", Value: json.RawMessage(`"override-model(high)"`),
							}}}
						}
						body := []byte(`{"model":"claude-sonnet-4-6","max_tokens":1024,"messages":[{"role":"user","content":"hello"}],"tools":` + tools + `}`)
						headers := http.Header{"Content-Type": {"application/json"}}
						if native {
							body = setJSONValue(body, "metadata.user_id", `{"device_id":"advisor-device","account_uuid":"","session_id":"advisor-session"}`)
							body = setJSONRaw(body, "system", `[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.325.abc; cc_entrypoint=cli; cch=4d721;"}]`)
							headers.Set("User-Agent", "claude-cli/"+anthropicCLIVersion+" (external, cli)")
						}
						requestPath := "/v1/messages"
						if mode == "count_tokens" {
							requestPath += "/count_tokens"
						}
						body = setJSONValue(body, "stream", mode == "stream")
						requestContext := &requestContext{
							ctx: context.Background(), startTime: time.Now(), isStreaming: mode == "stream",
							clientProtocol: protocol.Anthropic, upstreamProtocol: protocol.Anthropic,
						}
						request, err := (newTestServer(&Server{})).buildProxyRequest(requestContext, cfg, "advisor-access", http.MethodPost,
							body, headers, "", requestPath, cfg.GetURLs()[0])
						if err != nil {
							t.Fatal(err)
						}
						defer func() { _ = request.Body.Close() }()
						out, err := io.ReadAll(request.Body)
						if err != nil {
							t.Fatal(err)
						}
						if got := gjson.GetBytes(out, "model").String(); got != "claude-sonnet-4-6" {
							t.Fatalf("request model=%q, body=%s", got, out)
						}
						for i, want := range wantModels {
							if i == 0 && override {
								want = "override-model(high)"
							}
							if got := gjson.GetBytes(out, fmt.Sprintf("tools.%d.model", i)).Value(); !reflect.DeepEqual(got, want) {
								t.Fatalf("tool %d model=%#v, want %#v; body=%s", i, got, want, out)
							}
						}
						if gjson.GetBytes(out, "tools.10.model").Exists() {
							t.Fatalf("missing advisor model was added: %s", out)
						}
						if native && mode != "count_tokens" {
							resigned, err := finalizeAnthropicCCH(bytes.Clone(out))
							if err != nil || !bytes.Equal(resigned, out) {
								t.Fatalf("advisor rewrite left stale CCH: err=%v body=%s", err, out)
							}
						}
					})
				}
			}
		}
	}
}

/**
 * @brief 验证 advisor 归一不会改写已应用渠道规则的重放或 ZAI 专有请求。
 * @param t 测试上下文。
 */
func TestAnthropicAdvisorToolModelsPreserveReplayAndZAI(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name   string
		cfg    *model.Config
		replay bool
		model  string
	}{
		{name: "replay", cfg: &model.Config{}, replay: true, model: "claude-sonnet-4-6"},
		{name: "ZAI", cfg: &model.Config{AuthType: model.AuthTypeZAIOAuth}, model: "GLM-5.1"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			body := []byte(`{"model":"` + testCase.model + `","max_tokens":1024,"messages":[{"role":"user","content":"hello"}],"tools":[{"type":"advisor_20260301","name":"advisor","model":"override-model(high)"}]}`)
			out, _, err := (newTestServer(&Server{})).prepareTranslatedUpstreamBody(testCase.cfg, protocol.Anthropic, "/v1/messages",
				testCase.model, body, body, "advisor-access", http.Header{}, testCase.replay,
				anthropicOfficialTestURL, testCase.replay, protocol.Anthropic)
			if err != nil {
				t.Fatal(err)
			}
			if got := gjson.GetBytes(out, "tools.0.model").String(); got != "override-model(high)" {
				t.Fatalf("advisor model=%q, want existing override; body=%s", got, out)
			}
		})
	}
}

func TestNormalizeAnthropicMessagesBodyPatchesOnlyChangedMembers(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"claude-opus-4-6","messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral"}}]}],"thinking":{"type":"adaptive","budget_tokens":4096},"metadata":{"z":1,"a":2}}`)

	got, err := normalizeAnthropicMessagesBody(body)
	if err != nil {
		t.Fatalf("normalizeAnthropicMessagesBody() error = %v", err)
	}
	if effort := gjson.GetBytes(got, "output_config.effort").String(); effort != "medium" {
		t.Fatalf("output_config.effort = %q, body=%s", effort, got)
	}
	if gjson.GetBytes(got, "thinking.budget_tokens").Exists() {
		t.Fatalf("budget_tokens survived normalization: %s", got)
	}
	assertFieldOrder(t, string(got), `"model"`, `"messages"`, `"thinking"`, `"metadata"`, `"output_config"`)
	assertFieldOrder(t, gjson.GetBytes(got, "metadata").Raw, `"z"`, `"a"`)
}
func TestNormalizeAnthropicMessagesBodySanitizesOpaqueThinkingSignatureOnCanonicalBody(t *testing.T) {
	t.Parallel()
	// body 已满足 normalizeAnthropicMessagesRequest 的全部字段条件：
	// adaptive thinking 无 budget_tokens、cache_control 已存在、无采样字段，
	// normalize 不会改写任何成员。但 assistant 的 thinking block 携带 Claude-compatible
	// 上游不接受的外来 signature（opaque-deepseek-id）——canonical body 也必须被清洗。
	body := []byte(`{"model":"claude-sonnet-4-6","max_tokens":4096,"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral"}}]},{"role":"assistant","content":[{"type":"thinking","thinking":"foreign reasoning","signature":"opaque-deepseek-id"},{"type":"text","text":"answer"}]}]}`)

	got, err := normalizeAnthropicMessagesBody(body)
	if err != nil {
		t.Fatalf("normalizeAnthropicMessagesBody() error = %v", err)
	}
	// 外来 signature 不兼容 Claude 上游，thinking block 必须整体删除，
	// 相邻的普通 text block 保持不变。
	if strings.Contains(string(got), "opaque-deepseek-id") {
		t.Fatalf("opaque-signature thinking block survived sanitization: %s", got)
	}
	blocks := gjson.GetBytes(got, "messages.1.content")
	if len(blocks.Array()) != 1 || blocks.Get("0.type").String() != "text" || blocks.Get("0.text").String() != "answer" {
		t.Fatalf("assistant content = %s, want single text block after sanitization", blocks.Raw)
	}
}

// Anthropic 改写全程用 sjson 就地写字节，而 sjson 对截断/带尾随数据的输入会静默
// 返回损坏结果且 err == nil。入口这一次语法校验是唯一防线，必须拒绝非法 body。
func TestNormalizeAnthropicMessagesBodyRejectsMalformedJSON(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`{"model":"claude-opus-4-6"} {"unexpected":true}`,
		`{"model":"claude-opus-4-6"`,
		`[{"model":"claude-opus-4-6"}]`,
		``,
	} {
		if _, err := normalizeAnthropicMessagesBody([]byte(body)); err == nil {
			t.Fatalf("normalizeAnthropicMessagesBody accepted malformed body %q", body)
		}
	}
}

func TestRectifyAnthropicThinkingBudgetRejectsFractionalTokenCounts(t *testing.T) {
	t.Parallel()
	body := []byte(`{"thinking":{"type":"enabled","budget_tokens":32000.5},"max_tokens":64000.5}`)
	if got, ok := rectifyAnthropicThinkingBudget(body); !ok || gjson.GetBytes(got, "thinking.budget_tokens").Int() != 32000 || gjson.GetBytes(got, "max_tokens").Int() != 64000 {
		t.Fatalf("fractional token counts were not repaired exactly: ok=%v body=%s", ok, got)
	}
}

func TestDowngradeAnthropicThinkingBlocksRemovesEmptyOutputConfig(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"claude-opus-4-6","output_config":{"effort":"high"},"messages":[]}`)
	got, ok := downgradeAnthropicThinkingBlocks(body)
	if !ok {
		t.Fatal("expected thinking downgrade to apply")
	}
	if gjson.GetBytes(got, "output_config").Exists() {
		t.Fatalf("empty output_config survived: %s", got)
	}
}

func TestRetryBodyForRejectedRequest_StripsUnknownInputStatus(t *testing.T) {
	t.Parallel()
	// 两个 item 都带 status：一次性剥离全部，而不是只删上游点名的单个路径。
	body := []byte(`{"input":[{"type":"function_call","id":"fc_0","call_id":"call_0","name":"exec","arguments":"{}","status":"completed"},{"type":"function_call","id":"fc_1","call_id":"call_1","name":"exec","arguments":"{}","status":"completed"}]}`)
	res := &fwResult{
		Status: http.StatusBadRequest,
		Body:   []byte(`{"error":{"message":"Unknown parameter: 'input[1].status'. (request id: 202608290103048262047936468c0eZAfBH9NY)","type":"invalid_request_error","param":"input[1].status","code":"unknown_parameter"}}`),
	}
	plan := protocol.TransformPlan{
		ClientProtocol: protocol.Codex, UpstreamProtocol: protocol.Codex,
		RequestFamily: protocol.RequestFamilyResponses, TranslatedBody: body,
	}
	got, strategy, ok := retryBodyForRejectedRequest(protocol.Codex, nil, nil, plan, res)
	if !ok {
		t.Fatal("retryBodyForRejectedRequest returned ok=false")
	}
	if strategy != stripUnknownInputParameterStrategy {
		t.Fatalf("strategy=%q, want %q", strategy, stripUnknownInputParameterStrategy)
	}
	if gjson.GetBytes(got, "input.#").Int() != 2 {
		t.Fatalf("unknown-parameter retry dropped an input item: %s", got)
	}
	if gjson.GetBytes(got, "input.0.status").Exists() || gjson.GetBytes(got, "input.1.status").Exists() {
		t.Fatalf("status survived retry body: %s", got)
	}
	if gjson.GetBytes(got, "input.0.call_id").String() != "call_0" ||
		gjson.GetBytes(got, "input.1.call_id").String() != "call_1" {
		t.Fatalf("function_call lost fields: %s", got)
	}
}

func TestResponsesRetryBodyForUnknownParameter_Guards(t *testing.T) {
	t.Parallel()
	bodyWithStatus := []byte(`{"input":[{"type":"function_call","call_id":"call_1","name":"exec","arguments":"{}","status":"completed"}]}`)
	bodyWithoutStatus := []byte(`{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"keep"}]}]}`)
	tests := []struct {
		name      string
		body      []byte
		resStatus int
		errorBody []byte
		wantOK    bool
	}{
		{
			name:      "code unknown_parameter",
			body:      bodyWithStatus,
			resStatus: http.StatusBadRequest,
			errorBody: []byte(`{"error":{"code":"unknown_parameter","param":"input[0].status"}}`),
			wantOK:    true,
		},
		{
			name:      "code unsupported_parameter",
			body:      bodyWithStatus,
			resStatus: http.StatusBadRequest,
			errorBody: []byte(`{"error":{"code":"unsupported_parameter","param":"input[0].status"}}`),
			wantOK:    true,
		},
		{
			name:      "message only fallback",
			body:      bodyWithStatus,
			resStatus: http.StatusBadRequest,
			errorBody: []byte(`{"error":{"message":"Unknown parameter: 'input[0].status'."}}`),
			wantOK:    true,
		},
		{
			name:      "no status in body is noop",
			body:      bodyWithoutStatus,
			resStatus: http.StatusBadRequest,
			errorBody: []byte(`{"error":{"code":"unknown_parameter","param":"input[0]","message":"Unknown parameter: 'input[0]'."}}`),
			wantOK:    false,
		},
		{
			name:      "different unknown parameter does not replay",
			body:      bodyWithStatus,
			resStatus: http.StatusBadRequest,
			errorBody: []byte(`{"error":{"code":"unknown_parameter","param":"input[0].metadata"}}`),
			wantOK:    false,
		},
		{
			name:      "nested status path does not replay",
			body:      bodyWithStatus,
			resStatus: http.StatusBadRequest,
			errorBody: []byte(`{"error":{"code":"unknown_parameter","param":"input[0].status.detail"}}`),
			wantOK:    false,
		},
		{
			name:      "structured status prefix does not replay",
			body:      bodyWithStatus,
			resStatus: http.StatusBadRequest,
			errorBody: []byte(`{"error":{"code":"unknown_parameter","param":"input[0].status/child"}}`),
			wantOK:    false,
		},
		{
			name:      "thinking error delegated to strip_codex_thinking",
			body:      bodyWithStatus,
			resStatus: http.StatusBadRequest,
			errorBody: []byte(`{"error":{"code":"unknown_parameter","param":"input[0].reasoning","message":"Unknown parameter: 'input[0].reasoning'."}}`),
			wantOK:    false,
		},
		{
			name:      "non bad request does not retry",
			body:      bodyWithStatus,
			resStatus: http.StatusInternalServerError,
			errorBody: []byte(`{"error":{"code":"unknown_parameter","param":"input[0].status"}}`),
			wantOK:    false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := &fwResult{Status: tt.resStatus, Body: tt.errorBody}
			plan := protocol.TransformPlan{
				ClientProtocol: protocol.Codex, UpstreamProtocol: protocol.Codex,
				RequestFamily: protocol.RequestFamilyResponses, TranslatedBody: tt.body,
			}
			got, strategy, ok := responsesRetryBodyForUnknownParameter(protocol.Codex, plan, res)
			if ok != tt.wantOK {
				t.Fatalf("ok=%v, want %v", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if strategy != stripUnknownInputParameterStrategy {
				t.Fatalf("strategy=%q", strategy)
			}
			if gjson.GetBytes(got, "input.0.status").Exists() {
				t.Fatalf("status survived retry body: %s", got)
			}
			if gjson.GetBytes(got, "input.0.call_id").String() != "call_1" {
				t.Fatalf("function_call lost fields: %s", got)
			}
		})
	}
}

func TestResponsesRetryBodyForUnknownParameter_RequiresCodexResponsesScope(t *testing.T) {
	t.Parallel()
	body := []byte(`{"input":[{"type":"function_call","status":"completed"}]}`)
	res := &fwResult{
		Status: http.StatusBadRequest,
		Body:   []byte(`{"error":{"code":"unknown_parameter","param":"input[0].status"}}`),
	}
	tests := []struct {
		name     string
		upstream protocol.Protocol
		plan     protocol.TransformPlan
	}{
		{
			name:     "non Codex upstream",
			upstream: protocol.OpenAI,
			plan: protocol.TransformPlan{
				ClientProtocol: protocol.Codex, RequestFamily: protocol.RequestFamilyResponses, TranslatedBody: body,
			},
		},
		{
			name:     "non Codex client",
			upstream: protocol.Codex,
			plan: protocol.TransformPlan{
				ClientProtocol: protocol.OpenAI, RequestFamily: protocol.RequestFamilyResponses, TranslatedBody: body,
			},
		},
		{
			name:     "non Responses request",
			upstream: protocol.Codex,
			plan: protocol.TransformPlan{
				ClientProtocol: protocol.Codex, RequestFamily: protocol.RequestFamilyChatCompletions, TranslatedBody: body,
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, _, ok := responsesRetryBodyForUnknownParameter(tc.upstream, tc.plan, res); ok {
				t.Fatal("out-of-scope request must not be replayed")
			}
		})
	}
}

func TestResponsesBodyForHTTPTransport_PreservesInputItemStatus(t *testing.T) {
	t.Parallel()
	// 官方 Codex 后端对 web_search_call/apply_patch_call 的 status 必填，发送边界不得剥离。
	body := []byte(`{"model":"gpt-5.6-sol","seed":9007199254740993,"input":[{"type":"function_call","call_id":"call_1","name":"exec","arguments":"{}","status":"completed"},{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"q"}},{"type":"apply_patch_call","call_id":"call_2","status":"completed","operation":{"type":"delete_file","path":"a.txt"}},{"type":"message","role":"user","content":[{"type":"input_text","text":"ok"}]}]}`)
	for _, upstream := range []protocol.Protocol{protocol.Codex, protocol.OpenAI} {
		plan := protocol.TransformPlan{
			ClientProtocol:   protocol.Codex,
			UpstreamProtocol: upstream,
			RequestFamily:    protocol.RequestFamilyResponses,
		}
		if got := responsesBodyForHTTPTransport(&model.Config{}, plan, body); !bytes.Equal(got, body) {
			t.Fatalf("%s upstream body changed input transcript:\n got: %s\nwant: %s", upstream, got, body)
		}
	}
}

func TestStripResponsesInputItemStatusPreservesTranscriptSerialization(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt-5.6-sol","input":[{"type":"function_call","id":"fc_0","call_id":"call_0","name":"exec","arguments":"{\"large\":9007199254740993}","status":"completed"},{"status":"completed","type":"function_call","id":"fc_1","call_id":"call_1","name":"exec","arguments":"{}"},{"type":"function_call","status":"in_progress","id":"fc_2","call_id":"call_2","name":"exec","arguments":"{}"},{"type":"message","role":"user","content":[{"type":"input_text","text":"keep"},{"type":"metadata","status":"nested-keep"}]}],"metadata":{"status":"top-level-keep"},"seed":9007199254740993}`)
	want := []byte(`{"model":"gpt-5.6-sol","input":[{"type":"function_call","id":"fc_0","call_id":"call_0","name":"exec","arguments":"{\"large\":9007199254740993}"},{"type":"function_call","id":"fc_1","call_id":"call_1","name":"exec","arguments":"{}"},{"type":"function_call","id":"fc_2","call_id":"call_2","name":"exec","arguments":"{}"},{"type":"message","role":"user","content":[{"type":"input_text","text":"keep"},{"type":"metadata","status":"nested-keep"}]}],"metadata":{"status":"top-level-keep"},"seed":9007199254740993}`)

	for range 100 {
		got := stripResponsesInputItemStatus(body)
		if !bytes.Equal(got, want) {
			t.Fatalf("status stripping changed the serialized transcript prefix:\n got: %s\nwant: %s", got, want)
		}
	}
}

func TestStripResponsesInputItemStatusLeavesInvalidJSONUntouched(t *testing.T) {
	t.Parallel()
	body := []byte(`{"input":[{"type":"function_call","status":"completed"}`)
	if got := stripResponsesInputItemStatus(body); !bytes.Equal(got, body) {
		t.Fatalf("invalid JSON changed: got %s", got)
	}
}

func TestStripResponsesInputItemStatusPreservesUnrelatedWhitespace(t *testing.T) {
	t.Parallel()
	body := []byte(`{"input":[{ "status" : "completed" , "type" : "function_call" },{"type":"function_call" , "status" : "completed" },{"status":null}]}`)
	want := []byte(`{"input":[{  "type" : "function_call" },{"type":"function_call"  },{}]}`)
	if got := stripResponsesInputItemStatus(body); !bytes.Equal(got, want) {
		t.Fatalf("status stripping changed unrelated whitespace:\n got: %s\nwant: %s", got, want)
	}
}

func BenchmarkStripResponsesInputItemStatus(b *testing.B) {
	for _, itemCount := range []int{1, 100, 1000} {
		var body strings.Builder
		body.WriteString(`{"input":[`)
		for i := range itemCount {
			if i > 0 {
				body.WriteByte(',')
			}
			fmt.Fprintf(&body, `{"type":"function_call","id":"fc_%d","call_id":"call_%d","name":"exec","arguments":"{}","status":"completed"}`, i, i)
		}
		body.WriteString(`]}`)
		payload := []byte(body.String())

		b.Run(fmt.Sprintf("items_%d", itemCount), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			for b.Loop() {
				if got := stripResponsesInputItemStatus(payload); len(got) >= len(payload) {
					b.Fatal("status fields were not removed")
				}
			}
		})
	}
}

func TestResponsesRetryBodyForMissingStoredInputItem_StripsNamedReasoning(t *testing.T) {
	t.Parallel()
	const missingID = "rs_item_813dd000e22bc4aa5ed48884"
	body := []byte(`{"store":false,"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"keep"}]},` +
		`{"type":"reasoning","id":"` + missingID + `","summary":[{"type":"summary_text","text":"think"}],"encrypted_content":null},` +
		`{"type":"message","id":"msg_item_keep","role":"assistant","content":[{"type":"output_text","text":"ok"}]}` +
		`]}`)
	errorEvent := []byte(`{"type":"error","error":{"type":"invalid_request_error","code":null,"message":"Item with id '` + missingID + `' not found. Items are not persisted when store is set to false.","param":"input"},"status":404}`)
	plan := protocol.TransformPlan{TranslatedBody: body}

	got, strategy, ok := responsesRetryBodyForMissingStoredInputItem(plan, &fwResult{
		Status:        http.StatusOK,
		SSEErrorEvent: errorEvent,
	})
	if !ok {
		t.Fatal("expected SSE 404 missing-item retry")
	}
	if strategy != stripMissingStoredInputItemStrategy+":"+missingID+":removed=1" {
		t.Fatalf("strategy=%q", strategy)
	}
	if gjson.GetBytes(got, "input.#").Int() != 2 {
		t.Fatalf("expected two remaining input items, got %s", got)
	}
	if bytes.Contains(got, []byte(missingID)) {
		t.Fatalf("missing stored item survived retry body: %s", got)
	}
	if gjson.GetBytes(got, "input.1.id").String() != "msg_item_keep" {
		t.Fatalf("unrelated item lost: %s", got)
	}

	got, strategy, ok = retryBodyForRejectedRequest(protocol.Codex, nil, nil, plan, &fwResult{
		Status: http.StatusNotFound,
		Body:   errorEvent,
	})
	if !ok {
		t.Fatal("retryBodyForRejectedRequest returned ok=false for HTTP 404")
	}
	if strategy != stripMissingStoredInputItemStrategy+":"+missingID+":removed=1" {
		t.Fatalf("strategy=%q", strategy)
	}
	if gjson.GetBytes(got, "input.#").Int() != 2 {
		t.Fatalf("HTTP 404 retry body=%s", got)
	}
}

func TestResponsesRetryBodyForMissingStoredInputItem_IgnoresNonMatchingErrors(t *testing.T) {
	t.Parallel()
	body := []byte(`{"input":[{"type":"reasoning","id":"rs_item_813dd000e22bc4aa5ed48884","summary":[]}]}`)
	plan := protocol.TransformPlan{TranslatedBody: body}
	missing := []byte(`{"error":{"message":"Item with id 'rs_item_813dd000e22bc4aa5ed48884' not found"}}`)

	cases := []struct {
		name string
		res  *fwResult
	}{
		{
			name: "committed",
			res:  &fwResult{Status: http.StatusNotFound, ResponseCommitted: true, Body: missing},
		},
		{
			name: "other status",
			res:  &fwResult{Status: http.StatusTooManyRequests, Body: missing},
		},
		{
			name: "previous_response_not_found",
			res: &fwResult{
				Status: http.StatusBadRequest,
				Body:   []byte(`{"error":{"code":"previous_response_not_found","message":"No response found for previous_response_id resp-1"}}`),
			},
		},
		{
			name: "id not in body",
			res: &fwResult{
				Status: http.StatusNotFound,
				Body:   []byte(`{"error":{"message":"Item with id 'rs_item_missing' not found"}}`),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, _, ok := responsesRetryBodyForMissingStoredInputItem(plan, tc.res); ok {
				t.Fatalf("%s: expected no retry", tc.name)
			}
		})
	}

	for _, itemType := range []string{"message", "function_call", "custom_tool_call", "reasoning"} {
		t.Run("preserve "+itemType, func(t *testing.T) {
			t.Parallel()
			const itemID = "item_must_survive"
			body := []byte(`{"input":[{"type":"` + itemType + `","id":"` + itemID + `","encrypted_content":"opaque"}]}`)
			res := &fwResult{
				Status: http.StatusNotFound,
				Body:   []byte(`{"error":{"message":"Item with id '` + itemID + `' not found"}}`),
			}
			if _, _, ok := responsesRetryBodyForMissingStoredInputItem(
				protocol.TransformPlan{TranslatedBody: body}, res,
			); ok {
				t.Fatalf("%s item must not be removed from a full replay", itemType)
			}
		})
	}
}

func TestWriteSyntheticSSEFrameRoundTripsMultilineJSON(t *testing.T) {
	t.Parallel()
	payload := []byte(`{
  "type": "error",
  "error": {
    "type": "invalid_request_error",
    "code": null,
    "message": "Item with id 'rs_item_813dd000e22bc4aa5ed48884' not found",
    "param": "input"
  },
  "status": 404
}`)
	var buf bytes.Buffer
	if err := writeSyntheticSSEFrame(&buf, payload); err != nil {
		t.Fatalf("writeSyntheticSSEFrame: %v", err)
	}
	raw, ok := nextSSEEvent(&buf)
	if !ok {
		t.Fatal("expected one SSE event")
	}
	got := sseEventData(raw)
	if !gjson.ValidBytes(got) {
		t.Fatalf("reconstructed SSE payload is not JSON: %q", got)
	}
	if gjson.GetBytes(got, "type").String() != "error" || gjson.GetBytes(got, "status").Int() != 404 {
		t.Fatalf("reconstructed payload=%s", got)
	}
	id, ok := parseMissingStoredInputItemID(gjson.GetBytes(got, "error.message").String())
	if !ok || id != "rs_item_813dd000e22bc4aa5ed48884" {
		t.Fatalf("id=%q ok=%v", id, ok)
	}
}

func TestCodexRetryBodyFor400_FallsThroughToThinkingWhenAnyrouterBodyUnchanged(t *testing.T) {
	body := []byte(`{
		"model":"gpt-5-codex",
		"reasoning":{"effort":"medium"},
		"input":[
			{"type":"reasoning","summary":[]},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"keep"}]}
		]
	}`)
	res := &fwResult{
		Status: http.StatusBadRequest,
		Body:   []byte(`{"error":{"message":"invalid_responses_request: reasoning is unsupported","code":"invalid_responses_request","param":"reasoning","type":"invalid_request_error"}}`),
	}
	plan := protocol.TransformPlan{TranslatedBody: body}
	cfg := &model.Config{Name: "anyrouter-codex"}

	got, strategy, ok := codexRetryBodyFor400(protocol.Codex, cfg, plan, res)
	if !ok {
		t.Fatal("codexRetryBodyFor400 returned ok=false")
	}
	if strategy != "strip_codex_thinking" {
		t.Fatalf("strategy=%q, want strip_codex_thinking", strategy)
	}
	text := string(got)
	if strings.Contains(text, `"reasoning"`) ||
		!strings.Contains(text, `"type":"message"`) {
		t.Fatalf("unexpected retry body: %s", text)
	}
}

func TestCodexRetryBodyFor400_UsesSSEErrorStatusForEncryptedContent(t *testing.T) {
	t.Parallel()

	body := []byte(`{
		"model":"gpt-5.5",
		"input":[
			{"type":"compaction","encrypted_content":"keep-compaction"},
			{"type":"reasoning","summary":[],"encrypted_content":"drop-reasoning"},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"keep"}]}
		]
	}`)
	res := &fwResult{
		Status:        http.StatusOK,
		SSEErrorEvent: []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"The encrypted content could not be verified."},"status":400}`),
	}
	plan := protocol.TransformPlan{TranslatedBody: body}

	got, strategy, ok := codexRetryBodyFor400(protocol.Codex, nil, plan, res)
	if !ok {
		t.Fatal("codexRetryBodyFor400 returned ok=false for an SSE 400 error")
	}
	if strategy != "strip_codex_encrypted_input" {
		t.Fatalf("strategy=%q, want strip_codex_encrypted_input", strategy)
	}
	if items := gjson.GetBytes(got, "input").Array(); len(items) != 2 ||
		items[0].Get("type").String() != "compaction" ||
		items[0].Get("encrypted_content").String() != "keep-compaction" ||
		items[1].Get("type").String() != "message" {
		t.Fatalf("retry body should preserve compaction and keep the message, got %s", got)
	}
}

// 去掉加密推理后仍报加密失效（或本就没有可删的推理）时，把工具输出和消息里的
// 加密片段换成文字占位：条目数量、call_id 配对和 compaction 都保持不变。
func TestCodexRetryBodyFor400_ReplacesEncryptedPartsWhenNoReasoningLeft(t *testing.T) {
	t.Parallel()

	body := []byte(`{"model":"gpt-5.5","input":[
		{"type":"compaction","encrypted_content":"keep-compaction"},
		{"type":"function_call","call_id":"call-1","name":"view_image","arguments":"{}"},
		{"type":"function_call_output","call_id":"call-1","output":[
			{"type":"input_text","text":"before"},
			{"type":"encrypted_content","encrypted_content":"gAAAAABfunction-output"}
		]},
		{"type":"agent_message","id":"amsg_1","content":[{"type":"encrypted_content","encrypted_content":"gAAAAABagent"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}
	]}`)
	res := &fwResult{
		Status:        http.StatusOK,
		SSEErrorEvent: []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"Encrypted function output content could not be decrypted or decoded.","param":null},"sequence_number":1}`),
	}

	got, strategy, ok := codexRetryBodyFor400(protocol.Codex, nil, protocol.TransformPlan{TranslatedBody: body}, res)
	if !ok || strategy != "replace_codex_encrypted_parts" {
		t.Fatalf("ok=%v strategy=%q, want replace_codex_encrypted_parts", ok, strategy)
	}
	if n := len(gjson.GetBytes(got, "input").Array()); n != 5 {
		t.Fatalf("retry input items=%d, want 5: %s", n, got)
	}
	if got := gjson.GetBytes(got, "input.0.encrypted_content").String(); got != "keep-compaction" {
		t.Fatalf("compaction encrypted_content changed: %q", got)
	}
	if callID := gjson.GetBytes(got, "input.2.call_id").String(); callID != "call-1" {
		t.Fatalf("function_call_output call_id=%q, want call-1", callID)
	}
	if text := gjson.GetBytes(got, "input.2.output.0.text").String(); text != "before" {
		t.Fatalf("plain tool output part changed: %q", text)
	}
	for _, path := range []string{"input.2.output.1", "input.3.content.0"} {
		part := gjson.GetBytes(got, path)
		if part.Get("type").String() != "input_text" || part.Get("text").String() == "" || part.Get("encrypted_content").Exists() {
			t.Fatalf("%s should become an input_text placeholder, got %s", path, part.Raw)
		}
	}

	if _, _, ok := codexRetryBodyFor400(protocol.Codex, nil, protocol.TransformPlan{TranslatedBody: got}, res); ok {
		t.Fatal("a body without encrypted parts must not produce another retry")
	}
}

func TestCodexRetryBodyFor400_DoesNotRetryCommittedSSEError(t *testing.T) {
	t.Parallel()

	res := &fwResult{
		Status:            http.StatusOK,
		ResponseCommitted: true,
		SSEErrorEvent:     []byte(`{"type":"error","error":{"code":"invalid_encrypted_content"},"status":400}`),
	}
	plan := protocol.TransformPlan{TranslatedBody: []byte(`{"input":[{"type":"reasoning","encrypted_content":"drop"}]}`)}
	if _, _, ok := codexRetryBodyFor400(protocol.Codex, nil, plan, res); ok {
		t.Fatal("committed SSE error must not be retried")
	}
}

func TestPrepareCodexResponsesBodyForUpstream_StripsAnyrouterUnsupportedInputBeforeForward(t *testing.T) {
	body := []byte(`{
		"model":"gpt-5.5",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"keep"}]},
			{"type":"tool_search_call","arguments":{"query":"drop"}},
			{"type":"tool_search_output","result":"drop"},
			{"type":"compaction"},
			{"type":"reasoning","summary":[]}
		]
	}`)
	cfg := &model.Config{Name: "regular-codex", URLs: model.ChannelURLs{{URL: "https://anyrouter.top"}}}

	got := prepareCodexResponsesBodyForUpstream(cfg, protocol.Codex, "/v1/responses", body)
	text := string(got)
	if strings.Contains(text, `"tool_search_call"`) ||
		strings.Contains(text, `"tool_search_output"`) {
		t.Fatalf("anyrouter codex body should drop tool search input items before forward, got %s", text)
	}
	if !strings.Contains(text, `"type":"message"`) ||
		!strings.Contains(text, `"type":"reasoning"`) ||
		!strings.Contains(text, `"compaction"`) {
		t.Fatalf("anyrouter codex body should preserve non-tool-search input items, got %s", text)
	}
}

func TestPrepareCodexResponsesBodyForUpstream_KeepsRegularCodexToolSearch(t *testing.T) {
	body := []byte(`{
		"model":"gpt-5.5",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"keep"}]},
			{"type":"tool_search_call","arguments":{"query":"keep"}}
		]
	}`)
	cfg := &model.Config{Name: "regular-codex", URLs: model.ChannelURLs{{URL: "https://api.openai.com"}}}

	got := prepareCodexResponsesBodyForUpstream(cfg, protocol.Codex, "/v1/responses", body)
	if !strings.Contains(string(got), `"tool_search_call"`) {
		t.Fatalf("regular codex body should keep tool_search input items, got %s", got)
	}
}

func TestPrepareCodexResponsesBodyForUpstream_NormalizesToolSchemas(t *testing.T) {
	constUnion := func(keyword string, n int) string {
		branches := make([]string, n)
		for i := range branches {
			branches[i] = fmt.Sprintf(`{"const":"v%d","description":"value %d"}`, i, i)
		}
		return `"` + keyword + `":[` + strings.Join(branches, ",") + `]`
	}
	body := []byte(`{"model":"gpt-5.5","input":[],"tools":[
		{"type":"function","name":"pick","parameters":{"type":"object","properties":{
			"mode":{"type":"string",` + constUnion("oneOf", 8) + `},
			"a.b":{"type":"string",` + constUnion("anyOf", 8) + `},
			"few":{"type":"string",` + constUnion("oneOf", 7) + `},
			"same":{"type":"string","enum":["v7","v6","v5","v4","v3","v2","v1","v0"],` + constUnion("oneOf", 8) + `},
			"diff":{"type":"string","enum":["other"],` + constUnion("oneOf", 8) + `},
			"name":{"type":"string","pattern":"^\\p{L}+$","default":{"pattern":"\\p{L}"}},
			"paths":{"type":"array","items":{"type":"string","pattern":"^[^\\0]*$"}},
			"plain":{"type":"string","pattern":"^[a-z]+$"}
		}}},
		{"type":"namespace","name":"mcp","tools":[
			{"type":"function","name":"inner","parameters":{"type":"object","properties":{"kind":{` + constUnion("anyOf", 8) + `}}}}
		]},
		{"type":"web_search"}
	]}`)

	got := prepareCodexResponsesBodyForUpstream(&model.Config{Name: "codex"}, protocol.Codex, "/v1/responses", body)
	props := gjson.GetBytes(got, "tools.0.parameters.properties")
	wantEnum := `["v0","v1","v2","v3","v4","v5","v6","v7"]`
	for _, path := range []string{"mode", `a\.b`} {
		prop := props.Get(path)
		if prop.Get("oneOf").Exists() || prop.Get("anyOf").Exists() || prop.Get("enum").Raw != wantEnum {
			t.Fatalf("%s should collapse to enum, got %s", path, prop.Raw)
		}
	}
	if inner := gjson.GetBytes(got, "tools.1.tools.0.parameters.properties.kind"); inner.Get("anyOf").Exists() || inner.Get("enum").Raw != wantEnum {
		t.Fatalf("namespace tool should be normalized, got %s", inner.Raw)
	}
	if !props.Get("few.oneOf").Exists() || props.Get("few.enum").Exists() {
		t.Fatalf("union below threshold must stay, got %s", props.Get("few").Raw)
	}
	if props.Get("same.oneOf").Exists() || props.Get("same.enum.#").Int() != 8 {
		t.Fatalf("union equal to existing enum should be dropped, got %s", props.Get("same").Raw)
	}
	if !props.Get("diff.oneOf").Exists() || props.Get("diff.enum").Raw != `["other"]` {
		t.Fatalf("union conflicting with existing enum must stay, got %s", props.Get("diff").Raw)
	}
	if props.Get("name.pattern").Exists() || props.Get("paths.items.pattern").Exists() {
		t.Fatalf("unsupported regex escapes should be dropped, got %s", props.Raw)
	}
	if props.Get("name.default.pattern").String() != `\p{L}` || props.Get("plain.pattern").String() != "^[a-z]+$" {
		t.Fatalf("user data and supported patterns must stay, got %s", props.Raw)
	}
	if gjson.GetBytes(got, "tools.2.type").String() != "web_search" {
		t.Fatalf("non-function tools must stay, got %s", got)
	}
}

/**
 * @brief 验证 Codex OAuth HTTP 和 compact 出站只删除工具参数的 uniqueItems 关键字。
 * @param t 当前测试上下文。
 */
func TestCodexOAuthOutboundStripsUniqueItemsFromToolSchemas(t *testing.T) {
	srv := newTestServer(&Server{})
	body := []byte(`{"model":"gpt-test","input":[],"tools":[
		{"type":"function","name":"pick","strict":true,"parameters":{"type":"object","properties":{
			"options":{"type":"array","items":{"type":"string"},"uniqueItems":true},
			"uniqueItems":{"type":"boolean","default":{"uniqueItems":true},"enum":[{"uniqueItems":false}]}
		},"$defs":{"nested":{"anyOf":[{"type":"array","items":{"type":"string"},"uniqueItems":false}]}}}},
		{"type":"namespace","name":"workspace","tools":[
			{"type":"function","name":"tag","parameters":{"type":"array","items":{"type":"string"},"\u0075niqueItems":true}}
		]}
	],"text":{"format":{"type":"json_schema","name":"result","schema":{"type":"array","items":{"type":"string"},"uniqueItems":true}}}}`)
	tests := []struct {
		name     string                 ///< 出站场景。
		authType string                 ///< 实际上游认证方式。
		path     string                 ///< 上游请求路径。
		want     []gjson.Type           ///< 各 schema 关键字的预期类型，Null 表示已移除。
		rules    []model.CustomBodyRule ///< 最后执行的 OAuth 请求体规则。
	}{
		{name: "OAuth Responses", authType: model.AuthTypeCodexOAuth, path: "/v1/responses", want: []gjson.Type{gjson.Null, gjson.Null, gjson.Null}},
		{name: "OAuth compact", authType: model.AuthTypeCodexOAuth, path: "/v1/responses/compact", want: []gjson.Type{gjson.Null, gjson.Null, gjson.Null}},
		{name: "API Key Responses", authType: model.AuthTypeAPIKey, path: "/v1/responses", want: []gjson.Type{gjson.True, gjson.False, gjson.True}},
		{
			name: "OAuth body rule override", authType: model.AuthTypeCodexOAuth, path: "/v1/responses",
			want:  []gjson.Type{gjson.False, gjson.Null, gjson.Null},
			rules: []model.CustomBodyRule{{Action: model.RuleActionOverride, Path: "tools.0.parameters.properties.options.uniqueItems", Value: json.RawMessage(`false`)}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &model.Config{AuthType: tt.authType, CodexAccessToken: "at-test", CustomRequestRules: &model.CustomRequestRules{Body: tt.rules}}
			reqCtx := &requestContext{ctx: context.Background(), clientProtocol: protocol.Codex, upstreamProtocol: protocol.Codex}
			req, err := srv.buildProxyRequest(reqCtx, cfg, "sk-test", http.MethodPost, body,
				http.Header{"Content-Type": {"application/json"}}, "", tt.path, "https://codex.example.test")
			if err != nil {
				t.Fatalf("buildProxyRequest: %v", err)
			}
			defer func() { _ = req.Body.Close() }()
			wire, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatalf("read outgoing request: %v", err)
			}
			for i, schemaPath := range []string{
				"tools.0.parameters.properties.options",
				"tools.0.parameters.$defs.nested.anyOf.0",
				"tools.1.tools.0.parameters",
			} {
				schema := gjson.GetBytes(wire, schemaPath)
				if schema.Get("type").String() != "array" || schema.Get("items.type").String() != "string" {
					t.Fatalf("%s array schema was lost: %s", schemaPath, schema.Raw)
				}
				if field := schema.Get("uniqueItems"); field.Type != tt.want[i] || field.Exists() != (tt.want[i] != gjson.Null) {
					t.Errorf("%s.uniqueItems = %s, want %v", schemaPath, field.Raw, tt.want[i])
				}
			}
			literal := gjson.GetBytes(wire, "tools.0.parameters.properties.uniqueItems")
			if literal.Get("type").String() != "boolean" || literal.Get("default.uniqueItems").Type != gjson.True || literal.Get("enum.0.uniqueItems").Type != gjson.False {
				t.Errorf("literal property or its data changed: %s", literal.Raw)
			}
			if gjson.GetBytes(wire, "text.format.schema.uniqueItems").Type != gjson.True {
				t.Errorf("output schema changed: %s", gjson.GetBytes(wire, "text.format.schema").Raw)
			}
		})
	}
}

func TestTranslatedStreamChunkCompletes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		clientProtocol protocol.Protocol
		chunk          []byte
		want           bool
	}{
		{
			name:           "anthropic message_stop event",
			clientProtocol: protocol.Anthropic,
			chunk:          []byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"),
			want:           true,
		},
		{
			name:           "anthropic content delta",
			clientProtocol: protocol.Anthropic,
			chunk:          []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n"),
			want:           false,
		},
		{
			name:           "codex response completed",
			clientProtocol: protocol.Codex,
			chunk:          []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\"}}\n\n"),
			want:           true,
		},
		{
			name:           "codex text delta",
			clientProtocol: protocol.Codex,
			chunk:          []byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n"),
			want:           false,
		},
		{
			name:           "openai finish reason stop",
			clientProtocol: protocol.OpenAI,
			chunk:          []byte("data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"),
			want:           true,
		},
		{
			name:           "openai done sentinel",
			clientProtocol: protocol.OpenAI,
			chunk:          []byte("data: [DONE]\n\n"),
			want:           true,
		},
		{
			name:           "openai intermediate chunk",
			clientProtocol: protocol.OpenAI,
			chunk:          []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"},\"finish_reason\":null}]}\n\n"),
			want:           false,
		},
		{
			name:           "gemini finish reason stop",
			clientProtocol: protocol.Gemini,
			chunk:          []byte("data: {\"candidates\":[{\"content\":{\"parts\":[]},\"finishReason\":\"STOP\"}]}\n\n"),
			want:           true,
		},
		{
			name:           "gemini intermediate chunk",
			clientProtocol: protocol.Gemini,
			chunk:          []byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hello\"}]}}]}\n\n"),
			want:           false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := translatedStreamChunkCompletes(tt.clientProtocol, tt.chunk)
			if got != tt.want {
				t.Fatalf("translatedStreamChunkCompletes(%s) = %v, want %v", tt.clientProtocol, got, tt.want)
			}
		})
	}
}

func TestParseSSEEventChunkJoinsDataLinesWithNewline(t *testing.T) {
	t.Parallel()

	eventType, data := parseSSEEventChunk([]byte("event: test\ndata: first\ndata: second\n\n"))
	if eventType != "test" {
		t.Fatalf("eventType=%q, want test", eventType)
	}
	if got, want := string(data), "first\nsecond"; got != want {
		t.Fatalf("data=%q, want %q", got, want)
	}
}

func TestDetectProtocolFromSSEPrefix_SkipsUndecisiveEvents(t *testing.T) {
	t.Parallel()

	prefix := []byte(
		": keepalive\n\n" +
			"event: message_start\n" +
			"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"content\":[]}}\n\n",
	)

	if got := detectProtocolFromSSEPrefix(prefix); got != protocol.Anthropic {
		t.Fatalf("detectProtocolFromSSEPrefix() = %s, want %s", got, protocol.Anthropic)
	}
}

func TestDetectProtocolFromSSEPrefix_AnthropicPing(t *testing.T) {
	t.Parallel()

	prefix := []byte("event: ping\ndata: {\"type\":\"ping\"}\n\n")

	if got := detectProtocolFromSSEPrefix(prefix); got != protocol.Anthropic {
		t.Fatalf("detectProtocolFromSSEPrefix() = %s, want %s", got, protocol.Anthropic)
	}
}

type partialErrReadCloser struct {
	data []byte
	err  error
	read bool
}

func (rc *partialErrReadCloser) Read(p []byte) (int, error) {
	if rc.read {
		return 0, io.EOF
	}
	rc.read = true
	n := copy(p, rc.data)
	return n, rc.err
}

func (rc *partialErrReadCloser) Close() error { return nil }

type errAfterDataReadCloser struct {
	data  []byte
	err   error
	stage int
}

func (rc *errAfterDataReadCloser) Read(p []byte) (int, error) {
	switch rc.stage {
	case 0:
		rc.stage++
		n := copy(p, rc.data)
		return n, nil
	case 1:
		rc.stage++
		return 0, rc.err
	default:
		return 0, io.EOF
	}
}

func (rc *errAfterDataReadCloser) Close() error { return nil }

func TestHandleTranslatedStreamSuccessResponse_TreatsTranslatedStopAsComplete(t *testing.T) {
	reg := protocol.NewRegistry()
	builtin.Register(reg)

	s := newTestServer(&Server{protocolRegistry: reg})
	reqCtx := &requestContext{
		ctx:         context.Background(),
		startTime:   time.Now(),
		isStreaming: true,
		transformPlan: protocol.TransformPlan{
			ClientProtocol:   protocol.Anthropic,
			UpstreamProtocol: protocol.OpenAI,
			OriginalModel:    "claude-3-5-sonnet",
			ActualModel:      "gpt-4o",
			NeedsTransform:   true,
		},
	}

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
		},
		Body: &errAfterDataReadCloser{
			data: []byte("data: {\"id\":\"chatcmpl_1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":5,\"total_tokens\":8}}\n\n"),
			err:  errors.New("http2: response body closed"),
		},
	}

	rec := newRecorder()
	readStats := &streamReadStats{}

	res, _, err := s.handleTranslatedStreamSuccessResponse(reqCtx, resp, resp.Header.Clone(), rec, "openai", readStats, nil)
	if err != nil {
		t.Fatalf("expected translated completed stream to ignore trailing close error, got %v", err)
	}
	if res.StreamDiagMsg != "" {
		t.Fatalf("expected no incomplete-stream diagnostics after translated stop, got %s", res.StreamDiagMsg)
	}

	body := rec.Body.String()
	if !strings.Contains(body, "event: message_stop") {
		t.Fatalf("expected translated output to include message_stop, got %s", body)
	}
}

// openai→anthropic 转换器只在 [DONE] 时吐终止事件。部分 OpenAI 兼容上游给完
// finish_reason 就断流，客户端会一直等不到 message_stop——上游语义已完整时
// 必须由网关补出完整终止序列，且不能在上游自带 [DONE] 时补重。
func TestHandleTranslatedStreamSuccessResponse_SynthesizesTerminatorWhenUpstreamOmitsDone(t *testing.T) {
	t.Parallel()

	const (
		finishChunk = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"},\"finish_reason\":\"tool_calls\"}]}\n\n"
		usageChunk  = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":5,\"total_tokens\":8}}\n\n"
		doneChunk   = "data: [DONE]\n\n"
	)

	cases := []struct {
		name string
		sse  string
	}{
		{name: "finish_reason only", sse: finishChunk},
		{name: "finish_reason then usage", sse: finishChunk + usageChunk},
		{name: "upstream sends done", sse: finishChunk + usageChunk + doneChunk},
	}

	clients := []struct {
		protocol protocol.Protocol
		model    string
		terminal string
	}{
		{protocol: protocol.Anthropic, model: "claude-3-5-sonnet", terminal: "event: message_stop"},
		{protocol: protocol.Codex, model: "gpt-5-codex", terminal: "event: response.completed"},
	}

	for _, client := range clients {
		for _, tc := range cases {
			t.Run(string(client.protocol)+"/"+tc.name, func(t *testing.T) {
				t.Parallel()

				reg := protocol.NewRegistry()
				builtin.Register(reg)
				s := newTestServer(&Server{protocolRegistry: reg})
				reqCtx := &requestContext{
					ctx:         context.Background(),
					startTime:   time.Now(),
					isStreaming: true,
					transformPlan: protocol.TransformPlan{
						ClientProtocol:   client.protocol,
						UpstreamProtocol: protocol.OpenAI,
						OriginalModel:    client.model,
						ActualModel:      "gpt-4o",
						NeedsTransform:   true,
					},
				}
				resp := &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(tc.sse)),
				}

				rec := newRecorder()
				res, _, err := s.handleTranslatedStreamSuccessResponse(
					reqCtx, resp, resp.Header.Clone(), rec, string(protocol.OpenAI), &streamReadStats{}, nil,
				)
				if err != nil {
					t.Fatalf("上游语义完整不得报错: %v", err)
				}
				if res.StreamDiagMsg != "" {
					t.Fatalf("流已完整不得写诊断（会被判为 599）: %q", res.StreamDiagMsg)
				}

				body := rec.Body.String()
				if got := strings.Count(body, client.terminal); got != 1 {
					t.Fatalf("%q 出现 %d 次，want 1；body=%s", client.terminal, got, body)
				}
			})
		}
	}
}

func TestHandleErrorResponse_MergesBodyReadErrorIntoResult(t *testing.T) {
	s := newTestServer(&Server{}) // 关键：logService 为 nil，若 handleErrorResponse 仍写 DB 日志会直接 panic

	reqCtx := &requestContext{
		startTime: time.Now(),
	}

	resp := &http.Response{
		StatusCode: http.StatusForbidden,
		Body: &partialErrReadCloser{
			data: []byte(`{"error":"余额不足"}`),
			err:  errors.New("stream error: stream ID 1; INTERNAL_ERROR; received from peer"),
		},
	}

	readStats := &streamReadStats{firstByteSec: 1.234}
	res, _, err := s.handleErrorResponse(reqCtx, resp, http.Header{}, readStats, nil)
	if err != nil {
		t.Fatalf("expected err=nil, got %v", err)
	}
	if res.Status != http.StatusForbidden {
		t.Fatalf("expected Status=%d, got %d", http.StatusForbidden, res.Status)
	}
	if got := string(res.Body); got != `{"error":"余额不足"}` {
		t.Fatalf("expected Body preserved, got %q", got)
	}
	if res.FirstByteTime != readStats.firstByteSec {
		t.Fatalf("expected FirstByteTime=%.3f, got %.3f", readStats.firstByteSec, res.FirstByteTime)
	}
	if res.StreamDiagMsg == "" {
		t.Fatalf("expected StreamDiagMsg not empty")
	}
	if !strings.Contains(res.StreamDiagMsg, "error reading upstream body") {
		t.Fatalf("expected StreamDiagMsg to include read error prefix, got %q", res.StreamDiagMsg)
	}
	if !strings.Contains(res.StreamDiagMsg, "INTERNAL_ERROR") {
		t.Fatalf("expected StreamDiagMsg to include upstream error, got %q", res.StreamDiagMsg)
	}
}

func TestAnthropicOAuthFinalizerBuildsClaudeCodeWireContract(t *testing.T) {
	credential := &anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: "2030-01-01T00:00:00Z", AccountUUID: "account-uuid",
	}
	credentialJSON, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &model.Config{AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: credentialJSON}
	body, err := finalizeAnthropicClaudeCodeMessagesBody([]byte(`{
		"model":"claude-sonnet-4-5","system":"answer tersely","messages":[{"role":"user","content":"hello world"}],
		"thinking":{"type":"enabled"},"tool_choice":{"type":"auto"}
	}`), cfg, "", http.Header{"User-Agent": []string{"third-party-client"}}, anthropicOfficialTestURL)
	if err != nil {
		t.Fatalf("finalizeAnthropicClaudeCodeMessagesBody(, anthropicOfficialTestURL) error = %v", err)
	}
	if got := gjson.GetBytes(body, "model").String(); got != "claude-sonnet-4-5-20250929" {
		t.Fatalf("model = %q", got)
	}
	if got := gjson.GetBytes(body, "system.0.text").String(); !strings.HasPrefix(got, "x-anthropic-billing-header:") {
		t.Fatalf("billing block = %q", got)
	} else if strings.Contains(got, " cch=") {
		t.Fatalf("OAuth mimic billing unexpectedly contains CCH = %q", got)
	}
	if got := gjson.GetBytes(body, "messages.0.content").String(); got != "[System Instructions]\nanswer tersely" {
		t.Fatalf("moved system = %q", got)
	}
	// 静态 system 前缀按官方 first-party 形态声明 global 缓存作用域，键序 type → ttl → scope。
	if got := gjson.GetBytes(body, "system.2.cache_control").Raw; got != `{"type":"ephemeral","scope":"global"}` {
		t.Fatalf("system prompt cache_control = %s", got)
	}
	// thinking 开启时官方不发 temperature；缺省 max_tokens 取模型目录默认值。
	if !gjson.GetBytes(body, "tools").IsArray() || gjson.GetBytes(body, "tool_choice").Exists() ||
		gjson.GetBytes(body, "temperature").Exists() || gjson.GetBytes(body, "max_tokens").Int() != 32000 ||
		gjson.GetBytes(body, "context_management.edits.0.type").String() != "clear_thinking_20251015" ||
		gjson.GetBytes(body, "metadata.user_id").String() == "" {
		t.Fatalf("normalized body = %s", body)
	}

	request, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer attacker")
	injectAnthropicOAuthHeadersWithFingerprint(request, cfg, "oauth-access", body, false, nil)
	if headerValueFold(request.Header, "authorization") != "Bearer oauth-access" || headerValueFold(request.Header, "x-api-key") != "" ||
		headerValueFold(request.Header, "anthropic-version") != "2023-06-01" ||
		!strings.Contains(headerValueFold(request.Header, "anthropic-beta"), "oauth-2025-04-20") ||
		headerValueFold(request.Header, "X-Claude-Code-Session-Id") != anthropicSessionIDFromBody(body) || headerValueFold(request.Header, "x-client-request-id") == "" ||
		headerValueFold(request.Header, "X-Stainless-OS") != "MacOS" ||
		headerValueFold(request.Header, "X-Stainless-Arch") != "arm64" ||
		headerValueFold(request.Header, "X-Stainless-Runtime-Version") != anthropicStainlessRuntimeVersion {
		t.Fatalf("Anthropic OAuth headers = %v", request.Header)
	}
	if got, want := headerValueFold(request.Header, "User-Agent"), "claude-cli/"+anthropicBillingVersion(body)+" (external, cli)"; got != want {
		t.Fatalf("UA/billing version mismatch: got %q, want %q", got, want)
	}
	if got := buildAnthropicClaudeCodeURL("https://api.anthropic.com", "/v1/messages", "foo=bar"); got != "https://api.anthropic.com/v1/messages?beta=true&foo=bar" {
		t.Fatalf("upstream URL = %q", got)
	}
}

func TestAnthropicOAuthMimicUsesFableSystemAndSamplingDefaults(t *testing.T) {
	t.Parallel()
	credentialJSON, err := (&anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: "2030-01-01T00:00:00Z", AccountUUID: "account-uuid",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &model.Config{AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: credentialJSON}
	// temperature 与缺省 max_tokens 按 Claude Code 模型能力表：只有 Opus 4.7 之前的
	// 模型在 thinking 关闭时发 temperature（调用方值优先，否则 1）。
	for _, test := range []struct {
		name          string
		model         string
		extra         string
		tools         string
		wantBlocks    int
		wantTemp      string
		wantMaxTokens int64
	}{
		{name: "Fable defaults", model: "claude-fable-5-1", wantBlocks: 2, wantMaxTokens: 64000,
			tools: `,"tools":[{"name":"work","input_schema":{"type":"object"}},{"name":"later","defer_loading":true,"cache_control":{"type":"ephemeral"}}]`},
		{name: "Sonnet caller sampling", model: "claude-sonnet-4-6", extra: `,"temperature":0.3`, wantBlocks: 3,
			wantTemp: "0.3", wantMaxTokens: 32000},
		{name: "Sonnet default temperature", model: "claude-sonnet-4-6", wantBlocks: 3, wantTemp: "1", wantMaxTokens: 32000},
		{name: "Sonnet thinking drops temperature", model: "claude-sonnet-4-6", wantBlocks: 3, wantMaxTokens: 32000,
			extra: `,"temperature":0.3,"thinking":{"type":"adaptive"}`},
		{name: "Sonnet 5 never sends temperature", model: "claude-sonnet-5", extra: `,"temperature":0.3`,
			wantBlocks: 3, wantMaxTokens: 64000},
		{name: "Opus 5.5 output ceiling", model: "claude-opus-5-5", wantBlocks: 3, wantMaxTokens: 128000},
		{name: "Opus 5.6 output ceiling", model: "claude-opus-5-6", wantBlocks: 3, wantMaxTokens: 128000},
		{name: "Sonnet 5.6 output ceiling", model: "claude-sonnet-5-6", wantBlocks: 3, wantMaxTokens: 128000},
		{name: "caller max_tokens kept", model: "claude-opus-5-5", extra: `,"max_tokens":1024`, wantBlocks: 3, wantMaxTokens: 1024},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := []byte(`{"model":"` + test.model + `","messages":[{"role":"user","content":"hi"}]` + test.extra + test.tools + `}`)
			got, err := finalizeAnthropicClaudeCodeMessagesBody(body, cfg, "", http.Header{}, anthropicOfficialTestURL)
			if err != nil {
				t.Fatal(err)
			}
			if blocks := len(gjson.GetBytes(got, "system").Array()); blocks != test.wantBlocks {
				t.Fatalf("system blocks = %d, want %d", blocks, test.wantBlocks)
			}
			if maxTokens := gjson.GetBytes(got, "max_tokens").Int(); maxTokens != test.wantMaxTokens {
				t.Fatalf("max_tokens = %d, want %d", maxTokens, test.wantMaxTokens)
			}
			if temperature := gjson.GetBytes(got, "temperature").Raw; temperature != test.wantTemp {
				t.Fatalf("temperature = %q, want %q", temperature, test.wantTemp)
			}
			if test.tools != "" && (!gjson.GetBytes(got, "tools.0.cache_control").Exists() ||
				gjson.GetBytes(got, "tools.1.cache_control").Exists()) {
				t.Fatalf("tool cache breakpoints = %s", gjson.GetBytes(got, "tools").Raw)
			}
		})
	}
}

func TestAnthropicOAuthFinalizerReplacesForgedBillingPrefix(t *testing.T) {
	credential := &anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: "2030-01-01T00:00:00Z", AccountUUID: "account-uuid",
	}
	credentialJSON, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	body, err := finalizeAnthropicClaudeCodeMessagesBody([]byte(`{
		"model":"claude-sonnet-4-6",
		"system":[{"type":"text","text":"x-anthropic-billing-header: attacker-controlled"}],
		"messages":[{"role":"user","content":"hello"}]
	}`), &model.Config{AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: credentialJSON}, "", nil, anthropicOfficialTestURL)
	if err != nil {
		t.Fatalf("finalizeAnthropicClaudeCodeMessagesBody(, anthropicOfficialTestURL) error = %v", err)
	}
	if got := gjson.GetBytes(body, "system.0.text").String(); got == "x-anthropic-billing-header: attacker-controlled" ||
		!strings.Contains(got, "cc_version="+anthropicCLIVersion+".") {
		t.Fatalf("forged billing block survived: %q", got)
	}
	if got := gjson.GetBytes(body, "messages.0.content").String(); got != "[System Instructions]\nx-anthropic-billing-header: attacker-controlled" {
		t.Fatalf("client system was not demoted to instructions: %q", got)
	}
}

func TestAnthropicClaudeCodeWireUsesIncomingClientVersion(t *testing.T) {
	t.Parallel()
	const clientVersion = "9.9.9"
	headers := http.Header{
		"User-Agent": {"claude-cli/" + clientVersion + " (external, cli)"},
	}
	cfg := &model.Config{Name: "anthropic-api-key"}
	body, err := finalizeAnthropicClaudeCodeMessagesBody([]byte(`{
		"model":"claude-sonnet-4-6",
		"messages":[{"role":"user","content":"hello"}]
	}`), cfg, "sk-ant-key", headers, anthropicOfficialTestURL)
	if err != nil {
		t.Fatal(err)
	}
	if got := gjson.GetBytes(body, "system.0.text").String(); !strings.Contains(got, "cc_version="+clientVersion+".") {
		t.Fatalf("billing version = %q", got)
	}

	req, err := http.NewRequest(http.MethodPost, anthropicOfficialTestURL.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	injectAnthropicAPIKeyHeaders(req, cfg, "sk-ant-key", body, false, headers)
	if got, want := headerValueFold(req.Header, "User-Agent"),
		"claude-cli/"+clientVersion+" (external, cli)"; got != want {
		t.Fatalf("User-Agent = %q, want %q", got, want)
	}
}

// Claude Code 2.1.283 实测：stream:true 的 /v1/messages 不带 x-stainless-helper-method。
func TestAnthropicClaudeCodeMimicHeadersOmitStreamHelper(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"claude-sonnet-4-6","messages":[],"stream":true}`)
	for _, testCase := range []struct {
		name   string
		inject func(*http.Request)
	}{
		{name: "api-key", inject: func(req *http.Request) {
			injectAnthropicAPIKeyHeaders(req, &model.Config{Name: "anthropic-api-key"}, "sk-ant-key", body, false)
		}},
		{name: "oauth", inject: func(req *http.Request) {
			injectAnthropicOAuthHeadersWithFingerprint(req, &model.Config{AuthType: model.AuthTypeAnthropicOAuth}, "oauth-access", body, false, nil)
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, anthropicOfficialTestURL.String(), bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			testCase.inject(req)
			if got := headerValueFold(req.Header, "x-stainless-helper-method"); got != "" {
				t.Fatalf("x-stainless-helper-method=%q, want absent", got)
			}
		})
	}
}

func TestAnthropicOAuthPreservesNativeClaudeCodeBody(t *testing.T) {
	credential := &anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: "2030-01-01T00:00:00Z", AccountUUID: "3f2b7c18-9d4e-4a6b-8c51-7e0a2d9b4f36",
	}
	credentialJSON, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	parsedCredential, err := anthropicauth.ParseCredential([]byte(credentialJSON))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &model.Config{AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: credentialJSON}
	nativeBody := fmt.Appendf(nil, `{
		"model":"claude-sonnet-4-6",
		"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.220.abc; cc_entrypoint=cli;"}],
		"metadata":{"user_id":"{\"device_id\":\"%s\",\"account_uuid\":\"3f2b7c18-9d4e-4a6b-8c51-7e0a2d9b4f36\",\"session_id\":\"e03895ad-8b34-4a84-bbf6-002e8909b17b\"}"},
		"messages":[{"role":"user","content":"hello"}],"max_tokens":1024
	}`, parsedCredential.DeviceID)
	nativeHeaders := http.Header{
		"User-Agent": {"claude-cli/" + anthropicCLIVersion + " (external, cli)"},
		"X-App":      {"cli"}, "Anthropic-Beta": {"claude-code-20250219"},
		"X-Claude-Code-Session-Id":  {"e03895ad-8b34-4a84-bbf6-002e8909b17b"},
		"X-Stainless-Helper-Method": {"stream"},
	}
	finalized, err := finalizeAnthropicClaudeCodeMessagesBody(
		nativeBody, cfg, "", nativeHeaders, anthropicOfficialTestURL,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(finalized, nativeBody) {
		t.Fatalf("native body was rewritten or CCH injected:\n got %s\nwant %s", finalized, nativeBody)
	}
	if bytes.Contains(finalized, []byte(`"cache_control"`)) || gjson.GetBytes(finalized, "temperature").Exists() {
		t.Fatalf("native body was normalized instead of preserved: %s", finalized)
	}
	req, err := http.NewRequest(http.MethodPost, anthropicOfficialTestURL.String(), bytes.NewReader(finalized))
	if err != nil {
		t.Fatal(err)
	}
	injectAnthropicOAuthHeadersWithFingerprint(req, cfg, "oauth-access", finalized, true, nil, nativeHeaders)
	if got := headerValueFold(req.Header, "x-stainless-helper-method"); got != "stream" {
		t.Fatalf("native helper header=%q, want stream", got)
	}
}

func TestValidateAnthropicClaude55Request(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name    string
		body    string
		wantErr bool
	}{
		{name: "adaptive thinking", body: `{"model":"claude-opus-5-5","thinking":{"type":"adaptive"}}`},
		{name: "disabled thinking", body: `{"model":"claude-opus-5-5","thinking":{"type":"disabled"}}`, wantErr: true},
		{name: "enabled thinking", body: `{"model":"claude-opus-5-5","thinking":{"type":"enabled"}}`, wantErr: true},
		{name: "required tool", body: `{"model":"claude-opus-5-5","tool_choice":"required"}`, wantErr: true},
		{name: "any tool", body: `{"model":"claude-opus-5-5","tool_choice":{"type":"any"}}`, wantErr: true},
		{name: "sonnet any tool", body: `{"model":"claude-sonnet-5-5","tool_choice":{"type":"any"}}`, wantErr: true},
		{name: "sonnet named tool", body: `{"model":"anthropic/claude-sonnet-5-5-20260901","tool_choice":{"type":"tool","name":"lookup"}}`, wantErr: true},
		{name: "sonnet auto tool", body: `{"model":"claude-sonnet-5-5","tool_choice":{"type":"auto"}}`},
		{name: "haiku any tool", body: `{"model":"claude-haiku-5-5","tool_choice":{"type":"any"}}`},
		{name: "other model", body: `{"model":"claude-opus-4-6","thinking":{"type":"enabled"}}`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			err := validateAnthropicClaude55Request([]byte(testCase.body), "")
			if (err != nil) != testCase.wantErr {
				t.Fatalf("validateAnthropicClaude55Request() error=%v, wantErr=%v", err, testCase.wantErr)
			}
		})
	}
}

func TestAnthropicCountTokensFinalizerFirstPartyFields(t *testing.T) {
	const body = `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}],"metadata":{"user_id":"client"},"context_management":{"edits":[]},"diagnostics":{"source":"client"},"max_tokens":64}`
	for _, testCase := range []struct {
		name       string
		target     *url.URL
		keepCaller bool
	}{
		{name: "official", target: anthropicOfficialTestURL},
		{name: "third party", target: anthropicThirdPartyTestURL, keepCaller: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := finalizeAnthropicCountTokensBody([]byte(body), nil, testCase.target, true)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"metadata", "context_management", "diagnostics"} {
				if exists := gjson.GetBytes(got, field).Exists(); exists != testCase.keepCaller {
					t.Fatalf("%s exists=%v, want %v: %s", field, exists, testCase.keepCaller, got)
				}
			}
			if gjson.GetBytes(got, "max_tokens").Exists() {
				t.Fatalf("generation field survived: %s", got)
			}
		})
	}
}

func TestAnthropicClaude55GuardUsesCallerBody(t *testing.T) {
	const tools = `"tools":[{"name":"lookup","description":"Look up","input_schema":{"type":"object"}}]`
	cfg := &model.Config{Name: "anthropic-api-key"}
	for _, testCase := range []struct {
		name              string
		model             string
		body              string
		callerIsAnthropic bool
		wantErr           bool
		wantChoice        string
	}{
		{
			name:  "converted request drops manual thinking",
			model: "claude-opus-5-5",
			body:  `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hello"}],"thinking":{"type":"disabled"}}`,
		},
		{
			name:              "native Anthropic request keeps manual thinking error",
			model:             "claude-opus-5-5",
			body:              `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hello"}],"thinking":{"type":"disabled"}}`,
			callerIsAnthropic: true,
			wantErr:           true,
		},
		{
			name:       "converted opus named tool becomes auto",
			model:      "claude-opus-5-5",
			body:       `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hello"}],` + tools + `,"tool_choice":{"type":"tool","name":"lookup","disable_parallel_tool_use":true},"thinking":{"type":"adaptive"}}`,
			wantChoice: `{"type":"auto","disable_parallel_tool_use":true}`,
		},
		{
			name:       "converted sonnet any becomes auto",
			model:      "claude-sonnet-5-5",
			body:       `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hello"}],` + tools + `,"tool_choice":{"type":"any"}}`,
			wantChoice: `{"type":"auto"}`,
		},
		{
			name:       "converted haiku keeps forced tool",
			model:      "claude-haiku-5-5",
			body:       `{"model":"claude-haiku-5-5","messages":[{"role":"user","content":"hello"}],` + tools + `,"tool_choice":{"type":"any"}}`,
			wantChoice: `{"type":"any"}`,
		},
		{
			name:              "native sonnet forced tool is rejected",
			model:             "claude-sonnet-5-5",
			body:              `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hello"}],` + tools + `,"tool_choice":{"type":"any"}}`,
			callerIsAnthropic: true,
			wantErr:           true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			body := []byte(testCase.body)
			callerProtocol := protocol.OpenAI
			if testCase.callerIsAnthropic {
				callerProtocol = protocol.Anthropic
			}
			got, _, err := (newTestServer(&Server{})).prepareTranslatedUpstreamBody(
				cfg, protocol.Anthropic, "/v1/messages", testCase.model, body, body,
				"sk-ant-key", http.Header{}, false, anthropicOfficialTestURL, false, callerProtocol,
			)
			if (err != nil) != testCase.wantErr {
				t.Fatalf("err=%v, wantErr=%v", err, testCase.wantErr)
			}
			if err != nil {
				if _, ok := errors.AsType[*requestValidationError](err); !ok {
					t.Fatalf("err=%T %v, want requestValidationError", err, err)
				}
				return
			}
			if gjson.GetBytes(got, "thinking.type").String() == "disabled" {
				t.Fatalf("converted request kept unsupported thinking: %s", got)
			}
			if testCase.wantChoice == "" {
				return
			}
			var gotChoice, wantChoice any
			if err := json.Unmarshal([]byte(gjson.GetBytes(got, "tool_choice").Raw), &gotChoice); err != nil {
				t.Fatalf("decode tool_choice: %v: %s", err, got)
			}
			if err := json.Unmarshal([]byte(testCase.wantChoice), &wantChoice); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotChoice, wantChoice) {
				t.Fatalf("tool_choice=%v, want %v: %s", gotChoice, wantChoice, got)
			}
			if gjson.GetBytes(body, "thinking.type").String() == "adaptive" && gjson.GetBytes(got, "thinking.type").String() != "adaptive" {
				t.Fatalf("relaxed tool_choice still dropped adaptive thinking: %s", got)
			}
		})
	}
}

func TestAnthropicOAuthNativeClaudeCodeRetryPreservesCallerCCH(t *testing.T) {
	credentialJSON, err := (&anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: "2030-01-01T00:00:00Z", AccountUUID: "3f2b7c18-9d4e-4a6b-8c51-7e0a2d9b4f36",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &model.Config{AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: credentialJSON}
	body := []byte(`{"model":"claude-sonnet-4-6","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.280.abc; cc_entrypoint=cli; cch=4d721;"}],"metadata":{"user_id":"native"},"messages":[{"role":"user","content":"hello"}],"max_tokens":1024}`)
	headers := http.Header{
		"User-Agent":     {"claude-cli/2.1.280 (external, cli)"},
		"X-App":          {"cli"},
		"Anthropic-Beta": {"claude-code-20250219"},
	}

	finalized, err := finalizeAnthropicClaudeCodeMessagesBody(body, cfg, "", headers, anthropicOfficialTestURL)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(finalized, body) {
		t.Fatalf("native OAuth body changed before retry:\n got %s\nwant %s", finalized, body)
	}

	replayed, _, err := (newTestServer(&Server{})).prepareTranslatedUpstreamBody(
		cfg, protocol.Anthropic, "/v1/messages", "", finalized, finalized,
		"", headers, true, anthropicOfficialTestURL, false, protocol.Anthropic,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(replayed, body) {
		t.Fatalf("native OAuth retry changed caller-owned body:\n got %s\nwant %s", replayed, body)
	}
	if got := gjson.GetBytes(replayed, "system.0.text").String(); !strings.Contains(got, " cch=4d721;") {
		t.Fatalf("native OAuth retry changed caller CCH: %q", got)
	}
}

func TestAnthropicOAuthPreservesMarkerlessHaikuHelper(t *testing.T) {
	credentialJSON, err := (&anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: "2030-01-01T00:00:00Z", AccountUUID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	credential, err := anthropicauth.ParseCredential([]byte(credentialJSON))
	if err != nil {
		t.Fatal(err)
	}
	const sessionID = "11111111-2222-4333-8444-555555555555"
	userID := fmt.Sprintf(`{"device_id":%q,"account_uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","session_id":%q}`,
		credential.DeviceID, sessionID)
	body := fmt.Appendf(nil, `{"model":"claude-haiku-4-5-20251001","max_tokens":1,"messages":[{"role":"user","content":"helper probe"}],"metadata":{"user_id":%q}}`, userID)
	betas := "oauth-2025-04-20,interleaved-thinking-2025-05-14,redact-thinking-2026-02-12,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05"
	headers := http.Header{
		"Accept": {"application/json"}, "Accept-Encoding": {"gzip"}, "Content-Type": {"application/json"},
		"User-Agent": {"claude-cli/2.1.220 (external, cli)"}, "X-App": {"cli"}, "Anthropic-Beta": {betas},
		"Anthropic-Version": {"2023-06-01"}, "Anthropic-Dangerous-Direct-Browser-Access": {"true"},
		"X-Claude-Code-Session-Id": {sessionID}, "X-Client-Request-Id": {"66666666-7777-4888-8999-aaaaaaaaaaaa"},
		"X-Stainless-Lang": {"js"}, "X-Stainless-Runtime": {"node"}, "X-Stainless-Package-Version": {"0.94.0"},
		"X-Stainless-Runtime-Version": {"v26.3.0"}, "X-Stainless-OS": {"MacOS"}, "X-Stainless-Arch": {"arm64"},
		"X-Stainless-Retry-Count": {"0"}, "X-Stainless-Timeout": {"600"},
	}
	cfg := &model.Config{AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: credentialJSON}

	finalized, err := finalizeAnthropicClaudeCodeMessagesBody(body, cfg, "", headers, anthropicOfficialTestURL)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(finalized, body) {
		t.Fatalf("markerless helper body changed:\n got %s\nwant %s", finalized, body)
	}
	req, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", bytes.NewReader(finalized))
	if err != nil {
		t.Fatal(err)
	}
	injectAnthropicOAuthHeadersWithFingerprint(req, cfg, "oauth-access", finalized, true, nil, headers)
	if got := req.Header.Get("Anthropic-Beta"); got != betas {
		t.Fatalf("helper beta profile = %q, want exact %q", got, betas)
	}
	if got := req.Header.Get("Accept-Encoding"); got != "gzip" {
		t.Fatalf("helper Accept-Encoding = %q, want gzip", got)
	}
	if strings.Contains(string(finalized), "cache_control") || gjson.GetBytes(finalized, "system").Exists() {
		t.Fatalf("helper gained synthetic native fields: %s", finalized)
	}
	otherCredentialJSON, err := (&anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "other-access", RefreshToken: "other-refresh",
		Expired: "2030-01-01T00:00:00Z", AccountUUID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	pooled, err := finalizeAnthropicClaudeCodeMessagesBody(body, &model.Config{
		AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: otherCredentialJSON,
	}, "", headers, anthropicOfficialTestURL)
	if err != nil || !bytes.Equal(pooled, body) {
		t.Fatalf("native helper was tied to the selected pool credential: err=%v body=%s", err, pooled)
	}
	reordered := fmt.Appendf(nil, `{"max_tokens":1,"model":"claude-haiku-4-5-20251001","messages":[{"role":"user","content":"helper probe"}],"metadata":{"user_id":%q}}`, userID)
	cloaked, err := finalizeAnthropicClaudeCodeMessagesBody(reordered, cfg, "", headers, anthropicOfficialTestURL)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(cloaked, reordered) {
		t.Fatalf("valid Claude Code identity must preserve caller body even when helper member order differs: %s", cloaked)
	}
}

func TestAnthropicOAuthPreservesStructuredHaikuHelper(t *testing.T) {
	credentialJSON, err := (&anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: "2030-01-01T00:00:00Z", AccountUUID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	credential, err := anthropicauth.ParseCredential([]byte(credentialJSON))
	if err != nil {
		t.Fatal(err)
	}
	const sessionID = "11111111-2222-4333-8444-555555555555"
	userID := fmt.Sprintf(`{"device_id":%q,"account_uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","session_id":%q}`,
		credential.DeviceID, sessionID)
	body := fmt.Appendf(nil, `{"model":"claude-haiku-4-5-20251001","messages":[{"role":"user","content":[{"type":"text","text":"helper probe"}]}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.220; cc_entrypoint=cli; cch=00000;"},{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."},{"type":"text","text":"Return a short title."}],"tools":[],"metadata":{"user_id":%q},"max_tokens":32000,"thinking":{"type":"disabled"},"temperature":1,"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"title":{"type":"string"}},"required":["title"],"additionalProperties":false}}},"stream":true}`, userID)
	betas := "oauth-2025-04-20,interleaved-thinking-2025-05-14,redact-thinking-2026-02-12,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05,structured-outputs-2025-12-15"
	// Claude Code 后台会话发送 X-App: cli-bg，与前台 cli 同属原生辅助请求。
	for _, xApp := range []string{"cli", "cli-bg"} {
		t.Run(xApp, func(t *testing.T) {
			headers := http.Header{
				"Accept": {"application/json"}, "Accept-Encoding": {"gzip, deflate, br, zstd"}, "Content-Type": {"application/json"},
				"User-Agent": {"claude-cli/2.1.220 (external, cli)"}, "X-App": {xApp}, "Anthropic-Beta": {betas},
				"Anthropic-Version": {"2023-06-01"}, "Anthropic-Dangerous-Direct-Browser-Access": {"true"},
				"X-Claude-Code-Session-Id": {sessionID}, "X-Client-Request-Id": {"66666666-7777-4888-8999-aaaaaaaaaaaa"},
				"X-Stainless-Async": {"async"}, "X-Stainless-Lang": {"js"}, "X-Stainless-Runtime": {"node"},
				"X-Stainless-Package-Version": {"0.94.0"}, "X-Stainless-Runtime-Version": {"v26.3.0"},
				"X-Stainless-OS": {"MacOS"}, "X-Stainless-Arch": {"arm64"}, "X-Stainless-Retry-Count": {"0"}, "X-Stainless-Timeout": {"600"},
			}
			finalized, err := finalizeAnthropicClaudeCodeMessagesBody(
				body, &model.Config{AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: credentialJSON}, "", headers, anthropicOfficialTestURL,
			)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(finalized, []byte(`"cache_control"`)) || !gjson.GetBytes(finalized, "thinking.type").Exists() ||
				gjson.GetBytes(finalized, "temperature").Num != 1 || !gjson.GetBytes(finalized, "stream").Bool() {
				t.Fatalf("structured helper shape changed: %s", finalized)
			}
			if got := gjson.GetBytes(finalized, "system.0.text").String(); strings.Contains(got, "cch=00000") || !strings.Contains(got, " cch=") {
				t.Fatalf("structured helper CCH was not refreshed: %q", got)
			}
		})
	}
}

func TestAnthropicOAuthDropsOnlyAutoContextManagementWithoutThinking(t *testing.T) {
	credentialJSON, err := (&anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: "2030-01-01T00:00:00Z", AccountUUID: "account",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &model.Config{AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: credentialJSON}
	autoBody, err := finalizeAnthropicClaudeCodeMessagesBody([]byte(`{
		"model":"claude-opus-4-6","messages":[{"role":"user","content":"run"}],
		"tools":[{"name":"run","description":"run","input_schema":{"type":"object"}}],
		"thinking":{"type":"enabled","budget_tokens":1024},"tool_choice":{"type":"any"}
	}`), cfg, "", nil, anthropicOfficialTestURL)
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(autoBody, "thinking").Exists() || gjson.GetBytes(autoBody, "context_management").Exists() {
		t.Fatalf("forced tool choice retained invalid automatic thinking state: %s", autoBody)
	}

	callerBody, err := finalizeAnthropicClaudeCodeMessagesBody([]byte(`{
		"model":"claude-opus-4-6","messages":[{"role":"user","content":"run"}],
		"context_management":{"edits":[{"type":"caller-owned"}]}
	}`), cfg, "", nil, anthropicOfficialTestURL)
	if err != nil {
		t.Fatal(err)
	}
	if got := gjson.GetBytes(callerBody, "context_management.edits.0.type").String(); got != "caller-owned" {
		t.Fatalf("caller context_management ownership was lost: %s", callerBody)
	}
}

func TestAnthropicOAuthCloakOwnsSystemAndRollingMessageCache(t *testing.T) {
	credentialJSON, err := (&anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: "2030-01-01T00:00:00Z", AccountUUID: "account",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	body, err := finalizeAnthropicClaudeCodeMessagesBody([]byte(`{
		"model":"claude-opus-4-6",
		"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"answer"},{"role":"user","content":"second"}],
		"tools":[{"name":"search","description":"search","input_schema":{"type":"object"}}]
	}`), &model.Config{AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: credentialJSON}, "", nil, anthropicOfficialTestURL)
	if err != nil {
		t.Fatal(err)
	}
	// 缓存窗口归调用方所有：请求没声明 ttl，网关只打 breakpoint，不注入 1h。
	if got := gjson.GetBytes(body, "system.2.cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("system cache_control.type = %q, want ephemeral: %s", got, body)
	}
	if gjson.GetBytes(body, "system.2.cache_control.ttl").Exists() ||
		gjson.GetBytes(body, "messages.2.content.0.cache_control.ttl").Exists() {
		t.Fatalf("gateway must not set a cache TTL the caller did not ask for: %s", body)
	}
	if got := gjson.GetBytes(body, "messages.2.content.0.cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("rolling message cache_control.type = %q, want ephemeral: %s", got, body)
	}
	if got := countAnthropicCacheControls(body); got != 3 {
		t.Fatalf("cache breakpoint count = %d, want 3: %s", got, body)
	}
	if strings.Contains(gjson.GetBytes(body, "system.0.text").String(), " cch=") {
		t.Fatalf("OAuth mimic billing unexpectedly contains CCH: %s", body)
	}
	if got := gjson.GetBytes(body, "tools.0.cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("tool cache breakpoint = %q, want ephemeral: %s", got, body)
	}
}

func TestAnthropicOAuthRejectsBillingWithoutEntrypoint(t *testing.T) {
	credentialJSON, err := (&anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: "2030-01-01T00:00:00Z", AccountUUID: "real-account",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	body, err := finalizeAnthropicClaudeCodeMessagesBody([]byte(`{
		"model":"claude-sonnet-4-6",
		"system":[{"type":"text","text":"x-anthropic-billing-header: forged; cch=00000;"}],
		"metadata":{"user_id":"x"},
		"messages":[{"role":"user","content":"hello"}]
	}`), &model.Config{AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: credentialJSON},
		"", http.Header{"User-Agent": []string{"claude-cli/fake"}}, anthropicOfficialTestURL)
	if err != nil {
		t.Fatal(err)
	}
	if got := gjson.GetBytes(body, "system.0.text").String(); strings.Contains(got, "forged") || !strings.Contains(got, "cc_version="+anthropicCLIVersion+".") {
		t.Fatalf("billing block without cc_entrypoint bypassed cloaking: %q", got)
	}
	identity := gjson.GetBytes(body, "metadata.user_id").String()
	if identity != "x" {
		t.Fatalf("existing metadata.user_id was overwritten: %q", identity)
	}
}

func TestAnthropicOAuthMimicMetadataUsesStableChannelIdentity(t *testing.T) {
	credentialJSON, err := (&anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: "2030-01-01T00:00:00Z", AccountUUID: "account-uuid", DeviceID: "login-device",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	const input = `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}]}`
	makeWire := func(channelID int64, raw string) []byte {
		t.Helper()
		body, finalizeErr := finalizeAnthropicClaudeCodeMessagesBody([]byte(raw),
			&model.Config{ID: channelID, AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: credentialJSON},
			"", http.Header{"User-Agent": {"third-party-client"}}, anthropicOfficialTestURL)
		if finalizeErr != nil {
			t.Fatal(finalizeErr)
		}
		return body
	}
	first := makeWire(1, input)
	again := makeWire(1, input)
	other := makeWire(2, input)
	firstID := gjson.GetBytes(first, "metadata.user_id").String()
	otherID := gjson.GetBytes(other, "metadata.user_id").String()
	if firstID == "" || firstID != gjson.GetBytes(again, "metadata.user_id").String() ||
		gjson.Get(firstID, "device_id").String() == "login-device" ||
		gjson.Get(firstID, "device_id").String() == gjson.Get(otherID, "device_id").String() ||
		gjson.Get(firstID, "session_id").String() == gjson.Get(otherID, "session_id").String() {
		t.Fatalf("channel identities first=%q again=%q other=%q", firstID,
			gjson.GetBytes(again, "metadata.user_id").String(), otherID)
	}

	const callerID = `{"device_id":"caller-device","session_id":"e03895ad-8b34-4a84-bbf6-002e8909b17b"}`
	withCaller := makeWire(1, `{"model":"claude-sonnet-4-6","metadata":{"user_id":`+strconv.Quote(callerID)+`},"messages":[{"role":"user","content":"hello"}]}`)
	if got := gjson.GetBytes(withCaller, "metadata.user_id").String(); got != callerID {
		t.Fatalf("caller metadata.user_id changed: %q", got)
	}
}

func TestAnthropicCCHMatchesClaudeCodeKnownVector(t *testing.T) {
	base := `{"model":"model-a","messages":[{"role":"user","content":[{"type":"text","text":"x"}]}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.220.test; cc_entrypoint=sdk-cli; cch=00000;"},{"type":"text","text":"system-x"}],"tools":[],"metadata":{"user_id":"meta-x"},"max_tokens":1,"thinking":{"type":"adaptive","display":"omitted"},"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]},"output_config":{"effort":"high"},"stream":true}`
	tests := []struct{ body, want string }{
		{body: base, want: "7ee87"},
		{
			body: strings.Replace(base, `"metadata":{"user_id":"meta-x"}`, `"metadata":{"user_id":"meta-x","max_tokens":999,"fallbacks":[{"model":"fallback-model"}]}`, 1),
			want: "4589b",
		},
	}
	for _, test := range tests {
		signed, err := finalizeAnthropicCCH([]byte(test.body))
		if err != nil {
			t.Fatal(err)
		}
		if got := gjson.GetBytes(signed, "system.0.text").String(); !strings.Contains(got, "cch="+test.want+";") {
			t.Fatalf("Claude CCH vector mismatch: got %q, want %s", got, test.want)
		}
	}
}

func TestAnthropicOAuthDecodesAdvertisedClaudeCodeResponseEncodings(t *testing.T) {
	const want = `{"type":"message","content":[{"type":"text","text":"hello"}]}`
	encoders := map[string]func(*bytes.Buffer) io.WriteCloser{
		"gzip": func(buffer *bytes.Buffer) io.WriteCloser { return gzip.NewWriter(buffer) },
		"deflate": func(buffer *bytes.Buffer) io.WriteCloser {
			writer := zlib.NewWriter(buffer)
			return writer
		},
		"br": func(buffer *bytes.Buffer) io.WriteCloser { return brotli.NewWriter(buffer) },
		"zstd": func(buffer *bytes.Buffer) io.WriteCloser {
			writer, err := zstd.NewWriter(buffer)
			if err != nil {
				t.Fatalf("create zstd writer: %v", err)
			}
			return writer
		},
	}
	for encoding, newWriter := range encoders {
		t.Run(encoding, func(t *testing.T) {
			var compressed bytes.Buffer
			writer := newWriter(&compressed)
			if _, err := io.WriteString(writer, want); err != nil {
				t.Fatalf("compress response: %v", err)
			}
			if err := writer.Close(); err != nil {
				t.Fatalf("close compressor: %v", err)
			}
			response := &http.Response{
				Header: http.Header{"Content-Encoding": []string{encoding}, "Content-Length": []string{"123"}},
				Body:   io.NopCloser(bytes.NewReader(compressed.Bytes())), ContentLength: int64(compressed.Len()),
			}
			if err := decodeAnthropicResponse(response); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			decoded, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatalf("read decoded response: %v", err)
			}
			_ = response.Body.Close()
			if string(decoded) != want || response.Header.Get("Content-Encoding") != "" ||
				response.Header.Get("Content-Length") != "" || response.ContentLength != -1 || !response.Uncompressed {
				t.Fatalf("decoded response body=%q headers=%v length=%d", decoded, response.Header, response.ContentLength)
			}
		})
	}
}

/**
 * @brief 验证第一方请求头随客户端版本和请求类型变化。
 * @param t 测试上下文。
 */
func TestAnthropicFirstPartyMessagesProfile(t *testing.T) {
	t.Parallel()
	srv := newTestServer(&Server{store: newCodexAuthTestStore(t)})
	const billingID = "d13474bd-45f5-4506-8f19-075c819d3caf"
	const nativeBetas = "claude-code-20250219,thinking-token-count-2026-05-13,advanced-tool-use-2025-11-20,effort-2025-11-24," +
		"thinking-display-updates-2026-08-18,message-threads-2026-08-12,caller-feature"
	const nativeBody = `{"model":"claude-sonnet-5","thinking":{"type":"adaptive"},"system":[{"type":"text",` +
		`"text":"x-anthropic-billing-header: cc_version=2.1.334.abc; cc_entrypoint=sdk-cli; cc_prompt_id=` + billingID + `;"}],` +
		`"metadata":{"user_id":"{\"device_id\":\"device\",\"session_id\":\"session\"}"},` +
		`"diagnostics":{"previous_message_id":"msg_1"},"thread":{"type":"create"},"messages":[{"role":"user","content":"hi"}]}`
	for _, tc := range []struct {
		name, url, body        string
		oauth                  bool
		native                 bool
		subagent               bool
		wantFirstParty         bool
		version, class, want1P string
	}{
		{name: "confirmed native OAuth thread", url: "https://api.anthropic.com", body: nativeBody, oauth: true, native: true, wantFirstParty: true, want1P: "main"},
		{name: "old API key client", url: "https://api.anthropic.com", body: nativeBody, native: true, version: "2.1.344", class: "custom", wantFirstParty: true},
		{name: "first supported client", url: "https://api.anthropic.com", body: nativeBody, native: true, version: "2.1.345", wantFirstParty: true, want1P: "main"},
		{name: "caller class", url: "https://api.anthropic.com", body: nativeBody, native: true, version: "2.1.351", class: "custom", want1P: "custom", wantFirstParty: true},
		{name: "new subagent", url: "https://api.anthropic.com", body: nativeBody, native: true, version: "2.1.351", subagent: true, wantFirstParty: true},
		{name: "confirmed subagent", url: "https://api.anthropic.com", body: nativeBody, native: true, subagent: true, wantFirstParty: true},
		{name: "third party", url: "https://relay.example", body: nativeBody, native: true},
		{name: "mimic API key", url: "https://api.anthropic.com", body: `{"model":"claude-sonnet-5","messages":[{"role":"user","content":"hi"}]}`, class: "untrusted", wantFirstParty: true, want1P: "main"},
		{name: "probe", url: "https://api.anthropic.com", body: `{"model":"claude-sonnet-5","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &model.Config{ID: 92, Name: "Anthropic", URLs: model.ChannelURLs{{URL: tc.url, Protocols: []string{"anthropic"}}}}
			if tc.oauth {
				credentialJSON, err := (&anthropicauth.Credential{
					Type: anthropicauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
					Expired: "2030-01-01T00:00:00Z", AccountUUID: "4f64ea2b-9066-4ee0-939f-2f9b9d5e049c",
				}).JSON()
				if err != nil {
					t.Fatal(err)
				}
				cfg.AuthType, cfg.OAuthCredential = model.AuthTypeAnthropicOAuth, credentialJSON
			}
			headers := http.Header{"Content-Type": {"application/json"}, "X-Claude-Code-Prompt-Id": {"untrusted"}}
			if tc.class != "" {
				headers.Set("X-Claude-1P-Request-Class", tc.class)
			}
			if tc.native {
				if tc.version == "" {
					tc.version = "2.1.334"
				}
				headers.Set("User-Agent", "claude-cli/"+tc.version+" (external, sdk-cli)")
				headers.Set("Anthropic-Beta", nativeBetas)
				headers.Del("X-Claude-Code-Prompt-Id")
			}
			if tc.subagent {
				headers.Set("X-Claude-Code-Agent-Id", "subagent-1")
			}
			reqCtx := &requestContext{ctx: t.Context(), startTime: time.Now(), clientProtocol: protocol.Anthropic, upstreamProtocol: protocol.Anthropic}
			req, err := srv.buildProxyRequest(reqCtx, cfg, "upstream-key", http.MethodPost, []byte(tc.body), headers, "", "/v1/messages", tc.url)
			if err != nil {
				t.Fatal(err)
			}
			promptID := headerValueFold(req.Header, "X-Claude-Code-Prompt-Id")
			requestClass := headerValueFold(req.Header, "X-Claude-Code-Request-Class")
			if got := headerValueFold(req.Header, "X-Claude-1P-Request-Class"); got != tc.want1P {
				t.Fatalf("1P request class = %q, want %q, UA = %q", got, tc.want1P, headerValueFold(req.Header, "User-Agent"))
			}
			sandyPlover := headerValueFold(req.Header, "X-Claude-Code-Sandy-Plover")
			betas := strings.Split(headerValueFold(req.Header, "Anthropic-Beta"), ",")
			if !tc.wantFirstParty {
				if promptID != "" || requestClass != "" || sandyPlover != "" || slices.Contains(betas, "tool-provenance-2026-10-26") {
					t.Fatalf("unexpected first-party profile: %v", req.Header)
				}
				return
			}
			wantClass := "main"
			if tc.subagent {
				wantClass = ""
			}
			if requestClass != wantClass || sandyPlover != "[]" || uuid.Validate(promptID) != nil {
				t.Fatalf("first-party request class=%q sandy-plover=%q prompt ID=%q", requestClass, sandyPlover, promptID)
			}
			if !slices.Contains(betas, "tool-provenance-2026-10-26") || !slices.Contains(betas, "thinking-binding-controls-2026-08-01") {
				t.Fatalf("missing first-party betas: %v", betas)
			}
			if !tc.native {
				return
			}
			if promptID != billingID {
				t.Fatalf("prompt ID=%q, want body ID %s", promptID, billingID)
			}
			if got := gjson.GetBytes(reqCtx.translatedBody, "diagnostics.previous_message_id").String(); got != "msg_1" {
				t.Fatalf("caller diagnostics previous_message_id=%q", got)
			}
			if tc.oauth {
				const want = "claude-code-20250219,oauth-2025-04-20,prompt-caching-scope-2026-01-05," +
					"tool-provenance-2026-10-26,thinking-token-count-2026-05-13,advanced-tool-use-2025-11-20,mid-conversation-system-clear-at-2026-08-21," +
					"effort-2025-11-24,thinking-binding-controls-2026-08-01,thinking-display-updates-2026-08-18," +
					"extended-cache-ttl-2025-04-11,cache-diagnosis-2026-04-07,message-threads-2026-08-12,caller-feature"
				if got := strings.Join(betas, ","); got != want {
					t.Fatalf("thread capabilities = %q, want %q", got, want)
				}
			}
		})
	}
}

// 指纹路径重建请求头后，渠道规则仍可设置其他头；OAuth 账号身份头最终由指纹决定。
func TestAnthropicOAuthBuildProxyRequestKeepsCustomHeaderRules(t *testing.T) {
	srv := newTestServer(&Server{store: newCodexAuthTestStore(t)})
	credentialJSON, err := (&anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: "2030-01-01T00:00:00Z", AccountUUID: "account-uuid",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &model.Config{
		ID: 91, Name: "Anthropic", AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: credentialJSON,
		URLs: model.ChannelURLs{{URL: "https://api.anthropic.com", Protocols: []string{"anthropic"}}},
		CustomRequestRules: &model.CustomRequestRules{Headers: []model.CustomHeaderRule{
			{Action: model.RuleActionOverride, Name: "Authorization", Value: "Bearer attacker"},
			{Action: model.RuleActionOverride, Name: "User-Agent", Value: "attacker"},
			{Action: model.RuleActionOverride, Name: "X-Configured", Value: "must-drop"},
		}},
	}
	reqCtx := &requestContext{
		ctx: context.Background(), startTime: time.Now(), isStreaming: true,
		clientProtocol: protocol.Anthropic, upstreamProtocol: protocol.Anthropic,
	}
	request, err := srv.buildProxyRequest(
		reqCtx, cfg, "oauth-access", http.MethodPost,
		[]byte(`{"model":"claude-sonnet-4-6","stream":true,"messages":[{"role":"user","content":"hello"}]}`),
		http.Header{"Content-Type": []string{"application/json"}, "Anthropic-Beta": []string{"attacker-beta"}},
		"client=true", "/v1/messages", cfg.GetURLs()[0],
	)
	if err != nil {
		t.Fatalf("buildProxyRequest() error = %v", err)
	}
	if request.URL.String() != "https://api.anthropic.com/v1/messages?beta=true&client=true" {
		t.Fatalf("URL = %s", request.URL)
	}
	if headerValueFold(request.Header, "Authorization") != "Bearer oauth-access" ||
		headerValueFold(request.Header, "User-Agent") != "claude-cli/"+anthropicCLIVersion+" (external, cli)" ||
		headerValueFold(request.Header, "X-Stainless-OS") != "MacOS" ||
		headerValueFold(request.Header, "X-Configured") != "must-drop" ||
		strings.Contains(headerValueFold(request.Header, "Anthropic-Beta"), "attacker-beta") ||
		!strings.Contains(headerValueFold(request.Header, "Anthropic-Beta"), "oauth-2025-04-20") ||
		!strings.Contains(headerValueFold(request.Header, "Anthropic-Beta"), "extended-cache-ttl-2025-04-11") {
		t.Fatalf("headers = %v", request.Header)
	}
	if !strings.HasPrefix(gjson.GetBytes(reqCtx.translatedBody, "system.0.text").String(), "x-anthropic-billing-header:") {
		t.Fatalf("translated body = %s", reqCtx.translatedBody)
	}

	// 渠道的 beta 覆写仍生效；最终请求体必须按覆写后的能力集合发送。
	cfg.CustomRequestRules.Headers = append(cfg.CustomRequestRules.Headers,
		model.CustomHeaderRule{Action: model.RuleActionOverride, Name: "Anthropic-Beta", Value: "oauth-2025-04-20"})
	reqCtx = &requestContext{ctx: context.Background(), startTime: time.Now(),
		clientProtocol: protocol.Anthropic, upstreamProtocol: protocol.Anthropic}
	request, err = srv.buildProxyRequest(reqCtx, cfg, "oauth-access", http.MethodPost,
		[]byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello","output_config":{"effort":"high"}}],"thinking":{"type":"adaptive","block_binding":{"type":"all"}},"context_management":{"edits":[]},"fallbacks":["claude-haiku-4-5"],"fallback_credit_token":"credit"}`),
		http.Header{"Content-Type": {"application/json"}}, "", "/v1/messages", cfg.GetURLs()[0])
	if err != nil {
		t.Fatalf("buildProxyRequest() beta override error = %v", err)
	}
	if got := headerValueFold(request.Header, "Anthropic-Beta"); got != "oauth-2025-04-20" {
		t.Fatalf("final beta = %q", got)
	}
	wireBody, err := io.ReadAll(request.Body)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"context_management", "thinking.block_binding", "fallbacks", "fallback_credit_token", "messages.0.output_config"} {
		if gjson.GetBytes(wireBody, path).Exists() || gjson.GetBytes(reqCtx.translatedBody, path).Exists() {
			t.Fatalf("beta-gated %s survived: %s", path, wireBody)
		}
	}
	replay, err := request.GetBody()
	if err != nil {
		t.Fatal(err)
	}
	replayBody, err := io.ReadAll(replay)
	if err != nil || !bytes.Equal(wireBody, replayBody) || request.ContentLength != int64(len(wireBody)) {
		t.Fatalf("request replay differs from final wire: %v", err)
	}

	// append 形成多个 Header 值时也必须读取完整的最终 beta 集合。
	cfg.CustomRequestRules.Headers = append(cfg.CustomRequestRules.Headers,
		model.CustomHeaderRule{Action: model.RuleActionAppend, Name: "Anthropic-Beta", Value: "context-management-2025-06-27"})
	reqCtx = &requestContext{ctx: context.Background(), startTime: time.Now(),
		clientProtocol: protocol.Anthropic, upstreamProtocol: protocol.Anthropic}
	request, err = srv.buildProxyRequest(reqCtx, cfg, "oauth-access", http.MethodPost,
		[]byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}],"thinking":{"type":"adaptive"},"context_management":{"edits":[]}}`),
		http.Header{"Content-Type": {"application/json"}}, "", "/v1/messages", cfg.GetURLs()[0])
	if err != nil {
		t.Fatalf("buildProxyRequest() beta append error = %v", err)
	}
	if got := normalizedAnthropicBetaHeader(request.Header); !strings.Contains(got, "context-management-2025-06-27") {
		t.Fatalf("appended beta missing from final header: %q", got)
	}
	if !gjson.GetBytes(reqCtx.translatedBody, "context_management").Exists() {
		t.Fatalf("appended beta did not preserve body capability: %s", reqCtx.translatedBody)
	}
}

// Claude Code 2.1.300+ 直连官方 API 时 gzip 请求体；门槛按 JS 字符串长度计。
func TestDoUpstreamRequestGzipsAnthropicFirstPartyBody(t *testing.T) {
	padded := func(unit string, n int) []byte { return []byte(`{"pad":"` + strings.Repeat(unit, n) + `"}`) }
	const gzipUA, oldUA = "claude-cli/2.1.300 (external, cli)", "claude-cli/2.1.299 (external, cli)"
	tests := []struct {
		name, target, userAgent, encoding string
		body                              []byte
		gzipped                           bool
	}{
		{name: "at threshold", userAgent: gzipUA, body: padded("a", 4086), gzipped: true},
		{name: "below threshold", userAgent: gzipUA, body: padded("a", 4085)},
		{name: "multibyte counts JS chars", userAgent: gzipUA, body: padded("中", 4085)},
		{name: "astral counts two units", userAgent: gzipUA, body: padded("😀", 2043), gzipped: true},
		{name: "older CLI", userAgent: oldUA, body: padded("a", 8192)},
		{name: "non CLI", userAgent: "Anthropic/Python 0.70.0", body: padded("a", 8192)},
		{name: "compatible gateway", target: "https://gateway.example/v1/messages", userAgent: gzipUA, body: padded("a", 8192)},
		{name: "caller encoded", userAgent: gzipUA, encoding: "br", body: padded("a", 8192)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var captured *http.Request
			var wire []byte
			srv := newInMemoryServer(t)
			srv.client = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				captured = req
				var err error
				if wire, err = io.ReadAll(req.Body); err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
			})}
			target := test.target
			if target == "" {
				target = "https://api.anthropic.com/v1/messages?beta=true"
			}
			req, err := http.NewRequest(http.MethodPost, target, bytes.NewReader(test.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("User-Agent", test.userAgent)
			if test.encoding != "" {
				req.Header.Set("Content-Encoding", test.encoding)
			}
			resp, err := srv.doUpstreamRequest(&model.Config{ID: 1, Name: "anthropic"}, req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()

			if !test.gzipped {
				if got := captured.Header.Get("Content-Encoding"); got != test.encoding || !bytes.Equal(wire, test.body) {
					t.Fatalf("Content-Encoding=%q wire len=%d, want %q and the original %d bytes", got, len(wire), test.encoding, len(test.body))
				}
				return
			}
			if got := captured.Header.Get("Content-Encoding"); got != "gzip" || captured.ContentLength != int64(len(wire)) {
				t.Fatalf("Content-Encoding=%q ContentLength=%d wire=%d", got, captured.ContentLength, len(wire))
			}
			// Bun fetch compress:"gzip" 的头：MTIME=0、XFL=0、OS=255。
			if wantHeader := []byte{0x1f, 0x8b, 8, 0, 0, 0, 0, 0, 0, 0xff}; !bytes.HasPrefix(wire, wantHeader) {
				t.Fatalf("gzip header = % x, want % x", wire[:min(len(wire), 10)], wantHeader)
			}
			replay, err := captured.GetBody()
			if err != nil {
				t.Fatal(err)
			}
			if replayed, _ := io.ReadAll(replay); !bytes.Equal(replayed, wire) {
				t.Fatal("GetBody must replay the compressed wire body")
			}
			reader, err := gzip.NewReader(bytes.NewReader(wire))
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			padding, ok := bytes.CutPrefix(decoded, test.body)
			if !ok || len(padding) < 1 || len(padding) > 257 || padding[0] != '\n' ||
				len(bytes.Trim(padding[1:], " \t")) != 0 {
				t.Fatalf("decoded body must be the original plus newline and 0-256 spaces/tabs, padding=%q", padding)
			}
		})
	}
}

func TestAnthropicAPIKeyAuthenticationUsesOfficialOriginBoundary(t *testing.T) {
	tests := []struct {
		name     string
		target   string
		official bool
	}{
		{name: "default HTTPS", target: "https://api.anthropic.com/v1/messages", official: true},
		{name: "HTTPS 443", target: "https://api.anthropic.com:443/v1/messages", official: true},
		{name: "HTTP", target: "http://api.anthropic.com/v1/messages"},
		{name: "custom port", target: "https://api.anthropic.com:8443/v1/messages"},
		{name: "userinfo", target: "https://caller@api.anthropic.com/v1/messages"},
		{name: "lookalike", target: "https://api.anthropic.com.example/v1/messages"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request, err := http.NewRequest(http.MethodPost, test.target, nil)
			if err != nil {
				t.Fatal(err)
			}
			injectAPIKeyHeaders(request, "sk-ant", util.ProtocolAnthropic)
			if got := request.Header.Get("x-api-key"); got != "sk-ant" {
				t.Fatalf("x-api-key=%q", got)
			}
			gotAuthorization := request.Header.Get("Authorization")
			if test.official && gotAuthorization != "" {
				t.Fatalf("official Authorization=%q, want empty", gotAuthorization)
			}
			if !test.official && gotAuthorization != "Bearer sk-ant" {
				t.Fatalf("compatible gateway Authorization=%q", gotAuthorization)
			}
		})
	}
}

// TestAnthropicMimicBillingOmitsCCH verifies the generated billing block on
// both credential types; OAuth headers follow sub2api's account mimic profile.
func TestAnthropicMimicBillingOmitsCCH(t *testing.T) {
	const requestBody = `{
		"model":"claude-sonnet-4-5","system":"answer tersely",
		"messages":[{"role":"user","content":"hello world"}],
		"thinking":{"type":"enabled"},"temperature":0.3
	}`
	credential := &anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: "2030-01-01T00:00:00Z", AccountUUID: "account-uuid", DeviceID: "device-id",
	}
	credentialJSON, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	oauthCfg := &model.Config{AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: credentialJSON}
	apiKeyCfg := &model.Config{Name: "anthropic-api-key"}
	callerHeaders := http.Header{"User-Agent": []string{"third-party-client"}}

	oauthBody, err := finalizeAnthropicClaudeCodeMessagesBody([]byte(requestBody), oauthCfg, "", callerHeaders, anthropicOfficialTestURL)
	if err != nil {
		t.Fatalf("OAuth finalize: %v", err)
	}
	apiKeyBody, err := finalizeAnthropicClaudeCodeMessagesBody([]byte(requestBody), apiKeyCfg, "sk-ant-key", callerHeaders, anthropicOfficialTestURL)
	if err != nil {
		t.Fatalf("API key finalize: %v", err)
	}

	// 身份值必然不同（两套凭证），其余 body 结构必须完全一致。
	for _, path := range []string{"system.1.text", "system.2.text", "messages.0.content", "thinking.type",
		"context_management.edits.0.type", "system.2.cache_control"} {
		oauthValue := gjson.GetBytes(oauthBody, path).String()
		if apiKeyValue := gjson.GetBytes(apiKeyBody, path).String(); oauthValue != apiKeyValue {
			t.Fatalf("%s: OAuth=%q API key=%q", path, oauthValue, apiKeyValue)
		}
	}
	if gjson.GetBytes(apiKeyBody, "temperature").Exists() ||
		!strings.HasPrefix(gjson.GetBytes(apiKeyBody, "system.0.text").String(), "x-anthropic-billing-header:") {
		t.Fatalf("API key body did not adopt the CLI wire shape: %s", apiKeyBody)
	}
	oauthBilling := gjson.GetBytes(oauthBody, "system.0.text").String()
	apiKeyBilling := gjson.GetBytes(apiKeyBody, "system.0.text").String()
	if strings.Contains(oauthBilling, " cch=") {
		t.Fatalf("OAuth mimic billing contains CCH: %q", oauthBilling)
	}
	if strings.Contains(apiKeyBilling, " cch=") {
		t.Fatalf("API-key mimic billing contains CCH: %q", apiKeyBilling)
	}
	// 同一份请求发往第三方网关时，billing 必须保持无 cch 的稳定形态。
	thirdPartyBody, err := finalizeAnthropicClaudeCodeMessagesBody(
		[]byte(requestBody), apiKeyCfg, "sk-ant-key", callerHeaders, anthropicThirdPartyTestURL)
	if err != nil {
		t.Fatalf("third-party finalize: %v", err)
	}
	if got := gjson.GetBytes(thirdPartyBody, "system.0.text").String(); strings.Contains(got, "cch=") {
		t.Fatalf("API-key billing on a third-party gateway must stay unsigned: %q", got)
	}
	oauthRequest, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(string(oauthBody)))
	if err != nil {
		t.Fatal(err)
	}
	apiKeyRequest, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(string(apiKeyBody)))
	if err != nil {
		t.Fatal(err)
	}
	injectAnthropicOAuthHeadersWithFingerprint(oauthRequest, oauthCfg, "oauth-access", oauthBody, false, nil, callerHeaders)
	injectAnthropicAPIKeyHeaders(apiKeyRequest, apiKeyCfg, "sk-ant-key", apiKeyBody, false, callerHeaders)

	if headerValueFold(apiKeyRequest.Header, "x-api-key") != "sk-ant-key" ||
		headerValueFold(apiKeyRequest.Header, "authorization") != "" {
		t.Fatalf("API key auth headers = %v", apiKeyRequest.Header)
	}
	if headerValueFold(oauthRequest.Header, "authorization") != "Bearer oauth-access" ||
		headerValueFold(oauthRequest.Header, "x-api-key") != "" {
		t.Fatalf("OAuth auth headers = %v", oauthRequest.Header)
	}
	// 两条路径共享基本协议头；OAuth 的 Stainless/beta 使用 sub2api 模拟 profile。
	for _, name := range []string{"User-Agent", "anthropic-version", "x-app",
		"X-Stainless-Package-Version", "X-Stainless-Timeout"} {
		oauthValue := headerValueFold(oauthRequest.Header, name)
		apiKeyValue := headerValueFold(apiKeyRequest.Header, name)
		if oauthValue == "" || oauthValue != apiKeyValue {
			t.Fatalf("%s: OAuth=%q API key=%q", name, oauthValue, apiKeyValue)
		}
	}
	for _, name := range []string{"X-Claude-Code-Session-Id", "x-client-request-id"} {
		if headerValueFold(apiKeyRequest.Header, name) == "" {
			t.Fatalf("API key %s is empty: %v", name, apiKeyRequest.Header)
		}
	}
	if headerValueFold(oauthRequest.Header, "X-Claude-Code-Session-Id") != anthropicSessionIDFromBody(oauthBody) ||
		headerValueFold(oauthRequest.Header, "X-Stainless-Runtime-Version") != anthropicStainlessRuntimeVersion ||
		!strings.Contains(headerValueFold(oauthRequest.Header, "Anthropic-Beta"), "extended-cache-ttl-2025-04-11") {
		t.Fatalf("OAuth mimic headers = %v", oauthRequest.Header)
	}
}

// TestAnthropicClaudeCodeCacheTTLFollowsCaller 守住缓存窗口的归属：5m 还是 1h 由
// 原始请求决定，网关不主动升级；extended-cache-ttl-2025-04-11 与 body 里实际存在的
// cache_control.ttl 双向同源——body 用了才声明，没用就不发。
func TestAnthropicClaudeCodeCacheTTLFollowsCaller(t *testing.T) {
	cfg := &model.Config{Name: "anthropic-api-key"}
	headers := http.Header{"User-Agent": []string{"third-party-client"}}

	defaultBody, err := finalizeAnthropicClaudeCodeMessagesBody([]byte(`{
		"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}]
	}`), cfg, "sk-ant-key", headers, anthropicOfficialTestURL)
	if err != nil {
		t.Fatal(err)
	}
	if hits := gjson.GetBytes(defaultBody, `@dig:ttl`).Array(); len(hits) != 0 {
		t.Fatalf("gateway injected a cache TTL the caller did not ask for: %s", defaultBody)
	}
	if betas := anthropicClaudeCodeMimicBetas(defaultBody, false); strings.Contains(betas, "extended-cache-ttl-2025-04-11") {
		t.Fatalf("extended-cache-ttl beta declared without any cache TTL in body: %q", betas)
	}

	longBody, err := finalizeAnthropicClaudeCodeMessagesBody([]byte(`{
		"model":"claude-sonnet-4-5","messages":[{"role":"user","content":[
			{"type":"text","text":"hello","cache_control":{"type":"ephemeral","ttl":"1h"}}
		]}]
	}`), cfg, "sk-ant-key", headers, anthropicOfficialTestURL)
	if err != nil {
		t.Fatal(err)
	}
	usesLongTTL := false
	for _, hit := range gjson.GetBytes(longBody, `@dig:ttl`).Array() {
		if hit.String() == "1h" {
			usesLongTTL = true
		}
	}
	if !usesLongTTL {
		t.Fatalf("caller-owned 1h cache TTL was dropped: %s", longBody)
	}
	// 网关注入的 system breakpoint 排在调用方 block 前面，按 Anthropic 的评估顺序，
	// 它保持 5m 就会把调用方的 1h 一起降级——跟随是保住调用方选择的唯一方式。
	if got := gjson.GetBytes(longBody, "system.2.cache_control.ttl").String(); got != "1h" {
		t.Fatalf("gateway system breakpoint ttl=%q, want 1h: %s", got, longBody)
	}
	if betas := anthropicClaudeCodeMimicBetas(longBody, false); !strings.Contains(betas, "extended-cache-ttl-2025-04-11") {
		t.Fatalf("1h cache TTL without extended-cache-ttl beta: %q", betas)
	}
}

func TestAnthropicMimicPreservesMovedSystemCacheControl(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cacheControl string
		wantTTL      string
	}{
		{name: "default TTL", cacheControl: `{"type":"ephemeral"}`},
		{name: "one hour TTL", cacheControl: `{"type":"ephemeral","ttl":"1h"}`, wantTTL: "1h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := fmt.Sprintf(`{"model":"claude-sonnet-4-5","system":[{"type":"text","text":"first"},{"type":"text","text":"second","cache_control":%s}],"messages":[{"role":"user","content":"hello"}]}`, tc.cacheControl)
			body, err := finalizeAnthropicClaudeCodeMessagesBody([]byte(input), &model.Config{Name: "anthropic-api-key"},
				"sk-ant-key", http.Header{"User-Agent": {"third-party-client"}}, anthropicOfficialTestURL)
			if err != nil {
				t.Fatal(err)
			}
			if got := gjson.GetBytes(body, "messages.0.content.0.text").String(); got != "[System Instructions]\nfirst\n\nsecond" {
				t.Fatalf("moved system text = %q: %s", got, body)
			}
			if got := gjson.GetBytes(body, "messages.0.content.0.cache_control.type").String(); got != "ephemeral" {
				t.Fatalf("moved system cache_control.type = %q: %s", got, body)
			}
			if got := gjson.GetBytes(body, "messages.0.content.0.cache_control.ttl").String(); got != tc.wantTTL {
				t.Fatalf("moved system cache_control.ttl = %q, want %q: %s", got, tc.wantTTL, body)
			}
		})
	}
}

func TestAnthropicMimicDoesNotRepeatClaudeCodeBanner(t *testing.T) {
	for _, banner := range []string{
		"You are Claude Code, Anthropic's official CLI for Claude.",
		"You are a Claude agent, built on Anthropic's Claude Agent SDK.",
		"You are a file search specialist for Claude Code.",
		"You are a helpful AI assistant tasked with summarizing conversations.",
	} {
		t.Run(banner, func(t *testing.T) {
			input := fmt.Sprintf(`{"model":"claude-sonnet-4-5","system":%q,"messages":[{"role":"user","content":"hello"}]}`, banner)
			body, err := finalizeAnthropicClaudeCodeMessagesBody([]byte(input), &model.Config{Name: "anthropic-api-key"},
				"sk-ant-key", http.Header{"User-Agent": {"third-party-client"}}, anthropicOfficialTestURL)
			if err != nil {
				t.Fatal(err)
			}
			messages := gjson.GetBytes(body, "messages").Array()
			if len(messages) != 1 || messages[0].Get("content.0.text").String() != "hello" {
				t.Fatalf("Claude Code banner was repeated in messages: %s", gjson.GetBytes(body, "messages").Raw)
			}
		})
	}
}

func TestAnthropicMimicKeepsCustomContentAfterClaudeCodeBanner(t *testing.T) {
	input := `{"model":"claude-sonnet-4-5","system":[` +
		`{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude.\n\nGeneric CC boilerplate."},` +
		`{"type":"text","text":"# Project Instructions\nAlways use tabs.","cache_control":{"type":"ephemeral","ttl":"1h"}}` +
		`],"messages":[{"role":"user","content":"hello"}]}`
	body, err := finalizeAnthropicClaudeCodeMessagesBody([]byte(input), &model.Config{Name: "anthropic-api-key"},
		"sk-ant-key", http.Header{"User-Agent": {"third-party-client"}}, anthropicOfficialTestURL)
	if err != nil {
		t.Fatal(err)
	}
	messages := gjson.GetBytes(body, "messages").Array()
	if len(messages) != 3 {
		t.Fatalf("banner block should be dropped but project instructions still down-sunk: %s", gjson.GetBytes(body, "messages").Raw)
	}
	if got := messages[0].Get("content.0.text").String(); got != "[System Instructions]\n# Project Instructions\nAlways use tabs." {
		t.Fatalf("moved system text = %q: %s", got, body)
	}
	if got := messages[0].Get("content.0.cache_control.ttl").String(); got != "1h" {
		t.Fatalf("moved system cache_control.ttl = %q, want 1h: %s", got, body)
	}
}

// TestAnthropicMimicBetasMatchClaudeCode 固定模拟路径的 anthropic-beta 线协议：
// OAuth sonnet-5 与 Claude Code 2.1.283 抓包逐项同序，其余模型按官方能力表裁剪。
func TestAnthropicMimicBetasMatchClaudeCode(t *testing.T) {
	const captured = "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14," +
		"thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05," +
		"mid-conversation-system-2026-04-07,advanced-tool-use-2025-11-20," +
		"mid-conversation-system-clear-at-2026-08-21,effort-2025-11-24," +
		"thinking-binding-controls-2026-08-01,extended-cache-ttl-2025-04-11,cache-diagnosis-2026-04-07"
	for _, tc := range []struct {
		name  string
		body  string
		oauth bool
		want  string
	}{
		{name: "oauth sonnet-5 capture", oauth: true, want: captured,
			body: `{"model":"claude-sonnet-5","diagnostics":{"previous_message_id":"msg_1"},"messages":[]}`},
		{name: "oauth without diagnostics", oauth: true,
			body: `{"model":"claude-sonnet-5","messages":[]}`,
			want: strings.TrimSuffix(captured, ",cache-diagnosis-2026-04-07")},
		{name: "oauth message output_config", oauth: true,
			body: `{"model":"claude-opus-5","messages":[{"role":"system","content":"x","output_config":{"effort":"low"}}]}`,
			want: "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14," +
				"thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05," +
				"mid-conversation-system-2026-04-07,per-turn-control-2026-07-01,advanced-tool-use-2025-11-20," +
				"mid-conversation-system-clear-at-2026-08-21,effort-2025-11-24," +
				"thinking-binding-controls-2026-08-01,extended-cache-ttl-2025-04-11"},
		{name: "oauth haiku-4-5", oauth: true, body: `{"model":"claude-haiku-4-5","messages":[]}`,
			want: "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14," +
				"thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05," +
				"advanced-tool-use-2025-11-20,thinking-binding-controls-2026-08-01,extended-cache-ttl-2025-04-11"},
		{name: "api key sonnet-4-5", body: `{"model":"claude-sonnet-4-5","messages":[]}`,
			want: "claude-code-20250219,interleaved-thinking-2025-05-14,thinking-token-count-2026-05-13," +
				"context-management-2025-06-27,prompt-caching-scope-2026-01-05,advanced-tool-use-2025-11-20"},
		{name: "api key haiku helper", body: `{"model":"claude-haiku-4-5","messages":[]}`,
			want: "interleaved-thinking-2025-05-14"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := anthropicClaudeCodeMimicBetas([]byte(tc.body), tc.oauth); got != tc.want {
				t.Fatalf("betas =\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

// TestSynthesizedAnthropicAPIKeyIdentityIsStable 保证 API Key 渠道的合成身份可复现：
// 同一个 Key 永远派生同一台「设备」，换 Key 才换身份。身份漂移会让上游把每次请求
// 当成新设备。
func TestSynthesizedAnthropicAPIKeyIdentityIsStable(t *testing.T) {
	first := synthesizeAnthropicAPIKeyCredential("sk-ant-stable")
	again := synthesizeAnthropicAPIKeyCredential("  sk-ant-stable  ")
	other := synthesizeAnthropicAPIKeyCredential("sk-ant-other")
	if first == nil || again == nil || other == nil {
		t.Fatal("synthesized credential is nil")
	}
	if first.DeviceID != again.DeviceID {
		t.Fatalf("identity drifted across calls: %+v vs %+v", first, again)
	}
	if first.DeviceID == other.DeviceID {
		t.Fatalf("distinct API keys share an identity: %+v vs %+v", first, other)
	}
	// 真实 CLI 只在订阅 OAuth 登录时写 account_uuid，API Key 用户发空串。
	if first.AccountUUID != "" {
		t.Fatalf("account_uuid=%q, want empty for an API key credential", first.AccountUUID)
	}
	if synthesizeAnthropicAPIKeyCredential("   ") != nil {
		t.Fatal("blank API key must not synthesize an identity")
	}
}

// TestZAICodingPlanSkipsClaudeCodeFingerprint 守住两套指纹的互斥：Z.ai Coding Plan
// 也走 anthropic 协议 + /v1/messages，但它有自己的 ZCode 设备指纹契约，叠加 Claude
// Code 指纹会互相破坏（ZCode 覆盖 metadata.user_id，1h cache TTL 又配不上 ZCode 的
// beta 头）。
func TestZAICodingPlanSkipsClaudeCodeFingerprint(t *testing.T) {
	tests := []struct {
		name string
		cfg  *model.Config
		want bool
	}{
		{name: "API key channel", cfg: &model.Config{Name: "anthropic"}, want: true},
		{name: "Anthropic OAuth channel", cfg: &model.Config{AuthType: model.AuthTypeAnthropicOAuth}, want: true},
		{name: "Z.ai Coding Plan channel", cfg: &model.Config{AuthType: model.AuthTypeZAIOAuth}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isAnthropicClaudeCodeMessagesRequest(test.cfg, protocol.Anthropic, "/v1/messages"); got != test.want {
				t.Fatalf("isAnthropicClaudeCodeMessagesRequest = %t, want %t", got, test.want)
			}
		})
	}
}

// TestAnthropicClaudeCodeRetryReplaysUnsignedMimicWire verifies that retry
// preserves a finalized billing block without generating an obsolete CCH.
func TestAnthropicClaudeCodeRetryReplaysUnsignedMimicWire(t *testing.T) {
	headers := http.Header{"User-Agent": []string{"third-party-client"}}
	cfg := &model.Config{Name: "anthropic-api-key"}
	const requestBody = `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}]}`

	server := newTestServer(&Server{})
	for _, testCase := range []struct {
		name   string
		target *url.URL
	}{
		{name: "third_party_stays_unsigned", target: anthropicThirdPartyTestURL},
		{name: "first_party_stays_unsigned", target: anthropicOfficialTestURL},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			finalized, err := finalizeAnthropicClaudeCodeMessagesBody(
				[]byte(requestBody), cfg, "sk-ant-key", headers, testCase.target)
			if err != nil {
				t.Fatal(err)
			}
			// 网关自己的产物必须通过出站身份判据，否则重放会被误判成第三方 body。
			outboundHeaders := http.Header{
				"User-Agent":               {"claude-cli/" + anthropicCLIVersion + " (external, cli)"},
				"X-App":                    {"cli"},
				"Anthropic-Beta":           {"claude-code-20250219"},
				"X-Claude-Code-Session-Id": {anthropicSessionIDFromRequest(finalized)},
			}
			if !isNativeAnthropicClaudeCodeRequest(finalized, outboundHeaders) {
				t.Fatalf("gateway-owned wire failed its own outbound identity check: %s", finalized)
			}
			replayed, _, err := server.prepareTranslatedUpstreamBody(
				cfg, protocol.Anthropic, "/v1/messages", "", finalized, finalized,
				"sk-ant-key", headers, true, testCase.target, false, protocol.Anthropic)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(replayed, finalized) {
				t.Fatalf("retry replay rewrote an already finalized body:\n got %s\nwant %s", replayed, finalized)
			}
			billing := gjson.GetBytes(replayed, "system.0.text").String()
			if strings.Contains(billing, " cch=") {
				t.Fatalf("retry added CCH: %q", billing)
			}
		})
	}
}

func TestPrepareTranslatedUpstreamBodyInjectsAnyrouterFallbackTools(t *testing.T) {
	t.Parallel()

	const body = `{"model":"claude-fable-5-1","messages":[{"role":"user","content":"title"}],"metadata":{"user_id":"{\"device_id\":\"device\",\"session_id\":\"session\"}"},"tools":[]}`
	headers := http.Header{
		"User-Agent":     {"claude-cli/" + anthropicCLIVersion + " (external, cli)"},
		"X-App":          {"cli"},
		"Anthropic-Beta": {"claude-code-20250219"},
	}

	got, _, err := (newTestServer(&Server{})).prepareTranslatedUpstreamBody(
		anyrouterAnthropicCfg(), protocol.Anthropic, "/v1/messages", "",
		[]byte(body), []byte(body), "sk-ant-key", headers, false, anthropicThirdPartyTestURL,
		false, protocol.Anthropic,
	)
	if err != nil {
		t.Fatal(err)
	}
	tools := gjson.GetBytes(got, "tools")
	if !tools.IsArray() || jsonMemberCount(tools) != 3 {
		t.Fatalf("tools = %s, want three fallback tools", tools.Raw)
	}
	for index, want := range []string{"Edit", "Read", "Write"} {
		if name := gjson.GetBytes(got, fmt.Sprintf("tools.%d.name", index)).String(); name != want {
			t.Fatalf("tools.%d.name = %q, want %q; body = %s", index, name, want, got)
		}
	}
}

/**
 * @brief Verifies Gemini visibility reaches the OpenCode Claude request body.
 * @param t Test context.
 */
func TestPrepareTranslatedUpstreamBodyOpenCodeGeminiThinkingDisplay(t *testing.T) {
	t.Parallel()
	const modelName = "claude-sonnet-4-6"
	translated := []byte(`{"model":"claude-sonnet-4-6","max_tokens":1600,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"adaptive"}}`)
	source := []byte(`{"generationConfig":{"thinking_config":{"includeThoughts":true}}}`)
	target := mustParseTestURL("https://opencode.ai/zen/go/v1/messages")
	body, _, err := (newTestServer(&Server{})).prepareTranslatedUpstreamBody(
		&model.Config{AuthType: model.AuthTypeAPIKey}, protocol.Anthropic, "/v1/messages", modelName,
		translated, source, "sk-key", http.Header{}, false, target, false, protocol.Gemini,
	)
	if err != nil {
		t.Fatal(err)
	}
	if got := gjson.GetBytes(body, "thinking.display").Str; got != "summarized" {
		t.Fatalf("thinking.display = %q, want summarized. Body: %s", got, body)
	}
}

func TestPrepareTranslatedUpstreamBodyFillsXAIAnthropicToolDescriptions(t *testing.T) {
	t.Parallel()

	const body = `{"model":"grok-4.5","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"lookup","input_schema":{"type":"object"}},{"type":"web_search_20250305","name":"web_search"},{"name":"read","description":"Read a file","input_schema":{"type":"object"}}]}`
	tests := []struct {
		target string
		filled bool
	}{
		{target: "https://cli-chat-proxy.grok.com/v1/messages", filled: true},
		{target: "https://api.x.ai/v1/messages", filled: true},
		{target: anthropicOfficialTestURL.String()},
		{target: anthropicThirdPartyTestURL.String()},
	}
	for _, test := range tests {
		t.Run(test.target, func(t *testing.T) {
			t.Parallel()
			got, _, err := (newTestServer(&Server{})).prepareTranslatedUpstreamBody(
				&model.Config{}, protocol.Anthropic, "/v1/messages", "",
				[]byte(body), []byte(body), "sk-key", http.Header{}, false, mustParseTestURL(test.target),
				false, protocol.OpenAI,
			)
			if err != nil {
				t.Fatal(err)
			}
			if got := gjson.GetBytes(got, "tools.2.description").String(); got != "Read a file" {
				t.Fatalf("existing description = %q", got)
			}
			for index, want := range []string{"lookup", "web_search"} {
				description := gjson.GetBytes(got, fmt.Sprintf("tools.%d.description", index))
				if test.filled && description.String() != want || !test.filled && description.Exists() {
					t.Fatalf("tools.%d.description = %s, filled=%v; body = %s", index, description.Raw, test.filled, got)
				}
			}
		})
	}
}

func TestPrepareTranslatedUpstreamBodyCapsAntigravityOutputUsingRequestModel(t *testing.T) {
	t.Parallel()
	const modelName = "claude-opus-4-6-thinking"
	info := cliproxyregistry.LookupModelInfo(modelName, "antigravity")
	if info == nil || info.MaxCompletionTokens <= 0 {
		t.Fatalf("antigravity catalog missing MaxCompletionTokens for %s", modelName)
	}
	want := int64(info.MaxCompletionTokens)
	body := fmt.Appendf(nil,
		`{"model":%q,"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"generationConfig":{"maxOutputTokens":%d}}}`,
		modelName, want*2,
	)
	cfg := &model.Config{AuthType: model.AuthTypeAntigravityOAuth, AntigravityProjectID: "gravity-project"}
	got, _, err := (newTestServer(&Server{})).prepareTranslatedUpstreamBody(
		cfg, protocol.Gemini, "/v1internal:generateContent", modelName,
		body, body, "", http.Header{}, false, nil, false, protocol.Gemini,
	)
	if err != nil {
		t.Fatal(err)
	}
	maxOut := gjson.GetBytes(got, "request.generationConfig.maxOutputTokens")
	if maxOut.Type != gjson.Number || maxOut.Int() != want {
		t.Fatalf("maxOutputTokens=%s, want %d (path must not be the model identity)", maxOut.Raw, want)
	}
}

// TestAnthropicNativeClaudeCodeWithoutCCHPassesThrough 守住入站判据不看 CCH。
//
// 下游 Claude Code 指向 ccLoad 时看到的是非第一方 base URL，native gate
// (`s = firstParty || vertex ? " cch=00000;" : ""`) 直接省略 cch，但 X-App/UA/beta/
// metadata.user_id 四个身份信号一个不少。把 ` cch=` 当必要条件会让**所有**真实
// Claude Code 请求落进重写路径：system 被重建成 CLI 三段式、客户端 system block 上
// 的 cache_control 随 anthropicSystemText 降级整段丢弃、剩余断点再被
// enforceAnthropicCacheControlLimit 裁剪——客户端自管的 prompt cache 就此失效。
func TestAnthropicNativeClaudeCodeWithoutCCHPassesThrough(t *testing.T) {
	const sessionID = "f2e293f7-b6ee-48f7-9258-95be092aae58"
	identity := fmt.Sprintf(`{"device_id":%q,"account_uuid":%q,"session_id":%q}`,
		"94a1bc03ba56d8895e3f6f33010c88d32fc9b3165576727d163261ada4af99d1",
		"00d2be77-53ea-52f8-8a66-bfc5c4b195e9", sessionID)
	body := fmt.Appendf(nil, `{"model":"claude-opus-5","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.220.746; cc_entrypoint=cli;"},{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude.","cache_control":{"type":"ephemeral"}}],"metadata":{"user_id":%q},"messages":[{"role":"user","content":[{"type":"text","text":"first","cache_control":{"type":"ephemeral"}}]},{"role":"assistant","content":"ok"},{"role":"user","content":"second"}],"tools":[{"name":"lookup","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}],"max_tokens":1024,"temperature":0.4}`, identity)
	headers := http.Header{
		"User-Agent":               {"claude-cli/" + anthropicCLIVersion + " (external, cli)"},
		"X-App":                    {"cli"},
		"Anthropic-Beta":           {"claude-code-20250219,oauth-2025-04-20"},
		"X-Claude-Code-Session-Id": {sessionID},
	}
	cfg := &model.Config{Name: "anthropic-third-party"}

	if !isNativeAnthropicClaudeCodeRequest(body, headers) {
		t.Fatal("a real Claude Code request without cch was rejected by the native detector")
	}
	finalized, err := finalizeAnthropicClaudeCodeMessagesBody(body, cfg, "sk-ant-key", headers, anthropicThirdPartyTestURL)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(finalized, body) {
		t.Fatalf("native body was rewritten:\n got %s\nwant %s", finalized, body)
	}
	// 逐项钉死重写路径最先破坏的那几处。
	if strings.Contains(string(finalized), "[System Instructions]") {
		t.Fatalf("caller system was demoted into messages: %s", finalized)
	}
	for _, path := range []string{
		"system.1.cache_control", "messages.0.content.0.cache_control", "tools.0.cache_control",
	} {
		if !gjson.GetBytes(finalized, path).Exists() {
			t.Fatalf("caller-owned %s was stripped: %s", path, finalized)
		}
	}
	if gjson.GetBytes(finalized, "metadata.user_id").String() != identity {
		t.Fatalf("caller identity was replaced with a synthesized one: %s", finalized)
	}
}

/**
 * @brief 验证原生身份、入口冲突及中转丢失 UA 时的恢复行为。
 * @param t 测试上下文。
 */
func TestAnthropicNativeClaudeCodeDetection(t *testing.T) {
	t.Parallel()
	headers := http.Header{
		"User-Agent":     {"claude-cli/" + anthropicCLIVersion + " (external, cli)"},
		"X-App":          {"cli"},
		"Anthropic-Beta": {"claude-code-20250219"},
	}
	cfg := &model.Config{Name: "anthropic-third-party"}
	const validBody = `{"model":"claude-opus-5","metadata":{"user_id":"{\"device_id\":\"device\",\"account_uuid\":\"\",\"session_id\":\"session\"}"},"system":[{"type":"text","text":"custom system","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hi"}],"max_tokens":1024}`
	const billingBody = `{"model":"claude-opus-5","metadata":{"user_id":"relay-user"},"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.220.746; cc_entrypoint=claude-vscode;"}],"messages":[{"role":"user","content":"hi"}],"max_tokens":1024}`
	for _, testCase := range []struct {
		name    string
		body    string
		headers http.Header
		want    bool
	}{
		{name: "direct JSON metadata", body: validBody, headers: headers, want: true},
		{name: "matching entrypoint", body: strings.Replace(validBody, `device_id`, `cc_entrypoint\":\"cli\",\"device_id`, 1), headers: headers, want: true},
		{name: "conflicting entrypoint with billing", body: strings.Replace(billingBody, "relay-user", `{\"device_id\":\"d\",\"session_id\":\"s\",\"cc_entrypoint\":\"sdk-cli\"}`, 1), headers: headers},
		{name: "missing X-App and beta", body: validBody, headers: http.Header{"User-Agent": headers.Values("User-Agent")}, want: true},
		{name: "missing metadata", body: `{"model":"claude-opus-5","messages":[{"role":"user","content":"hi"}],"max_tokens":1024}`, headers: headers},
		{name: "invalid metadata", body: `{"model":"claude-opus-5","metadata":{"user_id":"invalid"},"messages":[{"role":"user","content":"hi"}],"max_tokens":1024}`, headers: headers},
		{name: "UA lost in relay", body: billingBody, headers: http.Header{"User-Agent": {"Go-http-client/1.1"}}, want: true},
		{name: "UA lost without billing", body: validBody, headers: http.Header{"User-Agent": {"Go-http-client/1.1"}}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			body := []byte(testCase.body)
			if got := isNativeAnthropicClaudeCodeRequest(body, testCase.headers); got != testCase.want {
				t.Fatalf("native detection = %t, want %t", got, testCase.want)
			}
			finalized, err := finalizeAnthropicClaudeCodeMessagesBody(
				body, cfg, "sk-ant-key", testCase.headers, anthropicThirdPartyTestURL,
			)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(finalized, body) != testCase.want {
				t.Fatalf("passthrough = %t, want %t:\n got %s\ninput %s", bytes.Equal(finalized, body), testCase.want, finalized, body)
			}
		})
	}
}

func TestAnthropicNativeOAuthHeadersRecoverMissingClientIdentity(t *testing.T) {
	t.Parallel()
	const body = `{"model":"claude-sonnet-4-6","metadata":{"user_id":"{\"device_id\":\"device\",\"session_id\":\"session\"}"},"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.220.746; cc_entrypoint=cli;"}],"messages":[{"role":"user","content":"hi"}]}`
	const cliUserAgent = "claude-cli/" + anthropicCLIVersion + " (external, cli)"
	relayHeaders := func(extra ...string) http.Header {
		headers := http.Header{"User-Agent": {"Go-http-client/1.1"}, "Anthropic-Beta": {"claude-code-20250219"}}
		for i := 0; i+1 < len(extra); i += 2 {
			headers.Set(extra[i], extra[i+1])
		}
		return headers
	}
	for _, testCase := range []struct {
		name        string
		body        string
		headers     http.Header
		wantBeta    string
		wantHeaders map[string]string
	}{
		{
			name:     "direct without X-App or beta",
			headers:  http.Header{"User-Agent": {"claude-cli/2.1.220 (external, future-desktop)"}},
			wantBeta: "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14,fine-grained-tool-streaming-2025-05-14",
		},
		{
			// 调用方按 API Key 上游声明 beta：补回 OAuth 凭证自带的 oauth 与 1h 缓存 beta。
			name:     "relay replaced UA",
			headers:  relayHeaders(),
			wantBeta: "claude-code-20250219,oauth-2025-04-20,extended-cache-ttl-2025-04-11",
		},
		{
			name:     "caller already on OAuth keeps its betas",
			headers:  http.Header{"User-Agent": {"Go-http-client/1.1"}, "Anthropic-Beta": {"claude-code-20250219,oauth-2025-04-20"}},
			wantBeta: "claude-code-20250219,oauth-2025-04-20",
		},
		{
			name:     "subagent header without 1h ttl",
			headers:  relayHeaders("X-Claude-Code-Agent-Id", "agent-1"),
			wantBeta: "claude-code-20250219,oauth-2025-04-20",
			wantHeaders: map[string]string{
				"X-Claude-Code-Agent-Id": "agent-1",
			},
		},
		{
			name:     "subagent with 1h cache ttl",
			body:     strings.Replace(body, `"content":"hi"`, `"content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","ttl":"1h"}}]`, 1),
			headers:  relayHeaders("X-Claude-Code-Parent-Agent-Id", "parent-1"),
			wantBeta: "claude-code-20250219,oauth-2025-04-20,extended-cache-ttl-2025-04-11",
		},
		{
			name:     "subagent marker in metadata",
			body:     strings.Replace(body, `\"session_id\":\"session\"`, `\"session_id\":\"session\",\"parent_session_id\":\"parent\"`, 1),
			headers:  relayHeaders(),
			wantBeta: "claude-code-20250219,oauth-2025-04-20",
		},
		{
			name:     "max_tokens probe",
			body:     strings.Replace(body, `"model":"claude-sonnet-4-6",`, `"model":"claude-sonnet-4-6","max_tokens":1,`, 1),
			headers:  relayHeaders(),
			wantBeta: "claude-code-20250219,oauth-2025-04-20",
		},
		{
			name:     "title helper",
			body:     strings.Replace(body, `"model":"claude-sonnet-4-6",`, `"model":"claude-sonnet-4-6","output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"title":{"type":"string"}}}}},`, 1),
			headers:  relayHeaders(),
			wantBeta: "claude-code-20250219,oauth-2025-04-20",
		},
		{
			name: "claude code identity headers pass through",
			headers: relayHeaders(
				"X-Claude-Code-Request-Category", "compact",
				"X-Claude-Remote-Container-Id", "container-1",
				"X-Client-App", "vscode",
				"X-Anthropic-Additional-Protection", "true",
				"X-Client-Request-Id", "caller-request-id",
				"X-Unrelated", "drop-me",
			),
			wantBeta: "claude-code-20250219,oauth-2025-04-20,extended-cache-ttl-2025-04-11",
			wantHeaders: map[string]string{
				"X-Claude-Code-Request-Category":    "compact",
				"X-Claude-Remote-Container-Id":      "container-1",
				"X-Client-App":                      "vscode",
				"X-Anthropic-Additional-Protection": "true",
				"X-Client-Request-Id":               "caller-request-id",
				"X-Unrelated":                       "",
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			requestBody := body
			if testCase.body != "" {
				requestBody = testCase.body
			}
			req, err := http.NewRequest(http.MethodPost, anthropicOfficialTestURL.String(), strings.NewReader(requestBody))
			if err != nil {
				t.Fatal(err)
			}
			if !isNativeAnthropicClaudeCodeRequest([]byte(requestBody), testCase.headers) {
				t.Fatal("caller wire was not recognized")
			}
			injectAnthropicOAuthHeadersWithFingerprint(req, &model.Config{AuthType: model.AuthTypeAnthropicOAuth},
				"oauth-access", []byte(requestBody), true, nil, testCase.headers)
			if got := headerValueFold(req.Header, "User-Agent"); got != cliUserAgent {
				t.Fatalf("User-Agent=%q, want %q", got, cliUserAgent)
			}
			if got := headerValueFold(req.Header, "X-App"); got != "cli" {
				t.Fatalf("X-App=%q, want cli", got)
			}
			if got := headerValueFold(req.Header, "Anthropic-Beta"); got != testCase.wantBeta {
				t.Fatalf("Anthropic-Beta=%q, want %q", got, testCase.wantBeta)
			}
			if got := headerValueFold(req.Header, "Authorization"); got != "Bearer oauth-access" {
				t.Fatalf("Authorization=%q", got)
			}
			// 第一方 base URL 上 Claude Code 自己会生成请求 ID 并保持长连接。
			if got := headerValueFold(req.Header, "X-Client-Request-Id"); got == "" {
				t.Fatal("X-Client-Request-Id missing on first-party upstream")
			}
			if got := headerValueFold(req.Header, "Connection"); got != "keep-alive" {
				t.Fatalf("Connection=%q, want keep-alive", got)
			}
			for name, want := range testCase.wantHeaders {
				if got := headerValueFold(req.Header, name); got != want {
					t.Fatalf("%s=%q, want %q", name, got, want)
				}
			}
		})
	}
}

// TestValidAnthropicClaudeCLIUserAgent 对齐 sub2api 的 claude-cli/X.Y.Z 前缀判定。
func TestValidAnthropicClaudeCLIUserAgent(t *testing.T) {
	t.Parallel()
	version := anthropicCLIVersion
	for _, testCase := range []struct {
		name      string
		userAgent string
		want      bool
	}{
		{"cli", "claude-cli/" + version + " (external, cli)", true},
		{"cli with agent sdk", "claude-cli/" + version + " (external, cli, agent-sdk/0.1.5)", true},
		{"sdk-cli", "claude-cli/" + version + " (external, sdk-cli)", true},
		{"claude-vscode", "claude-cli/" + version + " (external, claude-vscode)", true},
		{"surrounding whitespace", "  claude-cli/" + version + " (external, cli)  ", true},
		// 版本号刻意不参与判定：锁死它等于给客户端每次升级埋一颗静默降级地雷。
		{"newer version", "claude-cli/9.9.9 (external, cli)", true},
		{"older version", "claude-cli/1.0.0 (external, cli)", true},
		{"unknown entrypoint", "claude-cli/" + version + " (external, sdk-ts)", true},
		{"non-numeric version", "claude-cli/latest (external, cli)", false},
		{"missing external marker", "claude-cli/" + version + " (cli)", true},
		{"trailing junk", "claude-cli/" + version + " (external, cli) extra", true},
		{"malformed agent sdk", "claude-cli/" + version + " (external, cli, agent-sdk/x)", true},
		{"empty", "", false},
		{"unrelated client", "python-httpx/0.27.0", false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			if got := validAnthropicClaudeCLIUserAgent(testCase.userAgent); got != testCase.want {
				t.Fatalf("validAnthropicClaudeCLIUserAgent(%q) = %v, want %v",
					testCase.userAgent, got, testCase.want)
			}
		})
	}
}

func anthropicTestCLIVersion(t testing.TB, majorDelta, minorDelta, patchDelta int) string {
	t.Helper()
	var major, minor, patch int
	if _, err := fmt.Sscanf(anthropicCLIVersion, "%d.%d.%d", &major, &minor, &patch); err != nil {
		t.Fatalf("parse baseline CLI version %q: %v", anthropicCLIVersion, err)
	}
	major, minor, patch = major+majorDelta, minor+minorDelta, patch+patchDelta
	if patch < 0 {
		minor--
		patch = 999
	}
	if minor < 0 {
		major--
		minor = 999
	}
	if major < 0 {
		t.Fatal("baseline CLI version has no older version")
	}
	return fmt.Sprintf("%d.%d.%d", major, minor, patch)
}

func TestAnthropicClientVersionFloorsOldCLI(t *testing.T) {
	t.Parallel()
	older := anthropicTestCLIVersion(t, 0, 0, -1)
	old := http.Header{"User-Agent": {"claude-cli/" + older + " (external, cli)"}}
	if got := anthropicClientVersion(old); got != anthropicCLIVersion {
		t.Fatalf("old client version=%q, want pin %q", got, anthropicCLIVersion)
	}
	newer := anthropicTestCLIVersion(t, 0, 0, 1)
	fresh := http.Header{"User-Agent": {"claude-cli/" + newer + " (external, cli)"}}
	if got := anthropicClientVersion(fresh); got != newer {
		t.Fatalf("newer client version=%q, want %q", got, newer)
	}
	nativeOK := http.Header{
		"User-Agent":     {"claude-cli/" + anthropicCLIVersion + " (external, cli)"},
		"X-App":          {"cli"},
		"Anthropic-Beta": {"claude-code-20250219"},
	}
	if !isNativeAnthropicClaudeCodeRequest([]byte(`{"metadata":{"user_id":"{\"device_id\":\"d\",\"session_id\":\"s\"}"}}`), nativeOK) {
		t.Fatal("current pin must still be native")
	}
	nativeOld := nativeOK.Clone()
	nativeOld.Set("User-Agent", "claude-cli/"+older+" (external, cli)")
	if !isNativeAnthropicClaudeCodeRequest([]byte(`{"metadata":{"user_id":"{\"device_id\":\"d\",\"session_id\":\"s\"}"}}`), nativeOld) {
		t.Fatal("a valid older Claude CLI must still passthrough without body rewriting")
	}
}

func TestCodexPurchasedCreditsReachProxyLog(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		for _, tc := range []struct {
			hasCredits bool
			used       int
			want       bool
		}{{false, 100, false}, {true, 100, true}, {true, 22, false}} {
			t.Run(fmt.Sprintf("stream=%t/credits=%t/used=%d", streaming, tc.hasCredits, tc.used), func(t *testing.T) {
				body := fmt.Sprintf("data: {\"type\":\"codex.rate_limits\",\"plan_type\":\"team\",\"rate_limits\":{\"allowed\":%t,\"limit_reached\":%t,\"primary\":{\"used_percent\":%d,\"window_minutes\":300,\"reset_after_seconds\":13419,\"reset_at\":1789995625},\"secondary\":{\"used_percent\":19,\"window_minutes\":10080,\"reset_after_seconds\":600219,\"reset_at\":1790582425}},\"credits\":{\"has_credits\":%t,\"unlimited\":false,\"balance\":null}}\n\n", tc.used < 100, tc.used >= 100, tc.used, tc.hasCredits) +
					"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-credits\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":100,\"output_tokens\":20}}}\n\n"
				reqCtx := &requestContext{ctx: context.Background(), startTime: time.Now(), isStreaming: streaming, responsesSSEUpstreamNonStream: !streaming}
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
				result, _, err := (newTestServer(&Server{})).handleSuccessResponse(reqCtx, resp, resp.Header.Clone(), newRecorder(), string(protocol.Codex), &streamReadStats{}, nil)
				if err != nil {
					t.Fatal(err)
				}
				entry := buildLogEntry(logEntryParams{RequestModel: "gpt-5.5", StatusCode: http.StatusOK, Result: result, CostMultiplier: 1})
				if entry.CodexHasCredits != tc.want || entry.InputTokens != 100 || entry.OutputTokens != 20 || entry.Cost <= 0 {
					t.Fatalf("proxy log lost credit attribution or usage: %+v", entry)
				}
			})
		}
	}
}

/**
 * @brief 原生后台请求仅在官方 OAuth Messages 出站时补齐归因，保留原提示词及缓存策略。
 * @param t 测试上下文。
 */
func TestAnthropicNativeBackgroundBilling(t *testing.T) {
	t.Parallel()
	const official = "https://api.anthropic.com"
	const body = `{"model":"claude-opus-5-5","max_tokens":3072,
		"system":[{"type":"text","text":"Classify the task.","cache_control":{"type":"ephemeral"}}],
		"messages":[{"role":"user","content":"<tools-used-before-summary>Read</tools-used-before-summary>"}],
		"metadata":{"user_id":"{\"device_id\":\"device\",\"session_id\":\"session\"}"}}`
	headers := http.Header{
		"Content-Type": {"application/json"},
		"X-App":        {"cli-bg"},
		"User-Agent":   {"claude-cli/" + anthropicCLIVersion + " (external, cli)"},
	}
	for _, tc := range []struct {
		name, origin, path string
		oauth, wantBilling bool
	}{
		{"official OAuth", official, "/v1/messages", true, true},
		{"API key", official, "/v1/messages", false, false},
		{"relay", "https://relay.example", "/v1/messages", true, false},
		{"count tokens", official, "/v1/messages/count_tokens", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(&Server{})
			cfg := anthropicGoldenConfig(t, anthropicGoldenCase{oauth: tc.oauth})
			ctx := &requestContext{ctx: t.Context(), clientProtocol: protocol.Anthropic, upstreamProtocol: protocol.Anthropic}
			req, err := srv.buildProxyRequest(ctx, cfg, "test-token", http.MethodPost, []byte(body), headers, "", tc.path, tc.origin)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = req.Body.Close() }()
			got, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatal(err)
			}
			want := gjson.Get(body, "system").Value().([]any)
			if tc.wantBilling {
				billing := anthropicBillingHeader(gjson.Get(body, "messages.0.content").String(), anthropicCLIVersion)
				want = append([]any{map[string]any{"type": "text", "text": billing}}, want...)
			}
			if system := gjson.GetBytes(got, "system"); !reflect.DeepEqual(system.Value(), want) {
				t.Fatalf("system = %s, want %#v", system.Raw, want)
			}
		})
	}
}

func TestAnthropicNativeTitleHelperPreservesStructuredOutput(t *testing.T) {
	t.Parallel()
	// Synthetic fixture matching name.txt's title helper shape; no captured identity or prompt.
	const body = `{
		"model":"claude-opus-5-5",
		"messages":[{"role":"user","content":[{"type":"text","text":"Synthetic conversation summary"}]}],
		"system":[
			{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."},
			{"type":"text","text":"Generate a short title for this synthetic conversation."}
		],
		"tools":[],
		"metadata":{"user_id":"{\"device_id\":\"synthetic-device\",\"account_uuid\":\"\",\"session_id\":\"synthetic-session\"}"},
		"max_tokens":128000,
		"output_config":{"effort":"medium","format":{"type":"json_schema","schema":{"type":"object","properties":{"title":{"type":"string"}},"required":["title"],"additionalProperties":false}}},
		"stream":true
	}`
	const apiKeyBetas = "claude-code-20250219,interleaved-thinking-2025-05-14,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05,mid-conversation-system-2026-04-07,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,effort-2025-11-24,structured-outputs-2025-12-15"
	const oauthBetas = "claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05,mid-conversation-system-2026-04-07,per-turn-control-2026-07-01,mid-conversation-tool-changes-2026-07-01,effort-2025-11-24,structured-outputs-2025-12-15"
	credentialJSON, err := (&anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh",
		Expired: "2030-01-01T00:00:00Z", AccountUUID: "synthetic-account",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &model.Config{AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: credentialJSON}
	for _, test := range []struct {
		name  string
		betas string
	}{
		{name: "OAuth caller", betas: oauthBetas},
		{name: "API key caller using OAuth channel", betas: apiKeyBetas},
	} {
		t.Run(test.name, func(t *testing.T) {
			headers := http.Header{
				"User-Agent":                  {"claude-cli/" + anthropicCLIVersion + " (external, cli)"},
				"X-App":                       {"cli"},
				"Anthropic-Beta":              {test.betas},
				"X-Stainless-Package-Version": {anthropicStainlessPackageVersion},
				"X-Stainless-Runtime-Version": {anthropicStainlessRuntimeVersion},
				"X-Stainless-Runtime":         {"node"},
				"X-Stainless-Lang":            {"js"},
				"X-Stainless-OS":              {"MacOS"},
				"X-Stainless-Arch":            {"arm64"},
			}
			reqCtx := &requestContext{
				ctx: context.Background(), startTime: time.Now(), isStreaming: true,
				clientProtocol: protocol.Anthropic, upstreamProtocol: protocol.Anthropic,
			}
			request, err := (newTestServer(&Server{})).buildProxyRequest(reqCtx, cfg, "synthetic-access", http.MethodPost,
				[]byte(body), headers, "", "/v1/messages", "https://api.anthropic.com")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = request.Body.Close() }()
			finalized, err := io.ReadAll(request.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !gjson.ValidBytes(finalized) {
				t.Fatal("final request body is invalid JSON")
			}
			for _, path := range []string{"model", "messages", "system", "tools", "max_tokens", "output_config", "stream"} {
				if got, want := gjson.GetBytes(finalized, path).Value(), gjson.Get(body, path).Value(); !reflect.DeepEqual(got, want) {
					t.Fatalf("caller field %s changed: got %#v, want %#v", path, got, want)
				}
			}
			for _, path := range []string{"thinking", "context_management", "diagnostics", "cache_control", "temperature"} {
				if gjson.GetBytes(finalized, path).Exists() {
					t.Fatalf("title helper gained unexpected %s", path)
				}
			}
			if got := headerValueFold(request.Header, "X-Claude-Code-Request-Class"); got != "" {
				t.Fatalf("title helper gained request class %q", got)
			}
			if got := headerValueFold(request.Header, "Anthropic-Beta"); got != oauthBetas {
				t.Fatalf("title helper beta = %q, want %q", got, oauthBetas)
			}
			for _, name := range []string{"User-Agent", "X-Stainless-Package-Version", "X-Stainless-Runtime-Version"} {
				if got, want := headerValueFold(request.Header, name), headers.Get(name); got != want {
					t.Fatalf("native header %s = %q, want %q", name, got, want)
				}
			}
		})
	}
}

func TestAnthropicOAuthSoftwareProfileSurvivesReplayAndAccountSwitch(t *testing.T) {
	newer := anthropicTestCLIVersion(t, 0, 0, 1)
	server := newTestServer(&Server{})
	body := []byte(`{"model":"claude-sonnet-4-6","max_tokens":64,"metadata":{"user_id":"{\"device_id\":\"d\",\"session_id\":\"s\"}"},"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=` + newer + `.abc; cc_entrypoint=cli;"}],"messages":[{"role":"user","content":"hello"}]}`)
	headers := http.Header{
		"User-Agent": {"claude-cli/" + newer + " (external, cli)"}, "X-Stainless-Lang": {"js"},
		"X-Stainless-Package-Version": {"0.129.0"}, "X-Stainless-Runtime": {"node"},
		"X-Stainless-Runtime-Version": {"v26.13.0"},
	}
	requestContext := &requestContext{ctx: context.Background(), startTime: time.Now(),
		clientProtocol: protocol.Anthropic, upstreamProtocol: protocol.Anthropic,
		transformPlan: protocol.TransformPlan{OriginalBody: body},
	}
	for _, target := range []struct{ account, os, arch string }{
		{"one", "Linux", "x64"}, {"one", "Linux", "x64"}, {"two", "MacOS", "arm64"},
	} {
		credential := &anthropicauth.Credential{Type: anthropicauth.ChannelType, AccessToken: "test-token", RefreshToken: "test-refresh",
			Expired: "2030-01-01T00:00:00Z", AccountUUID: target.account, Fingerprint: &anthropicauth.Fingerprint{StainlessOS: target.os, StainlessArch: target.arch}}
		payload, err := credential.JSON()
		if err != nil {
			t.Fatal(err)
		}
		cfg := &model.Config{Name: target.account, AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: payload,
			CustomRequestRules: &model.CustomRequestRules{Headers: []model.CustomHeaderRule{
				{Action: model.RuleActionOverride, Name: "User-Agent", Value: "fake-client"},
				{Action: model.RuleActionOverride, Name: "X-Stainless-Runtime-Version", Value: "v1.0.0"},
				{Action: model.RuleActionOverride, Name: "X-Stainless-Package-Version", Value: "0.1.0"},
				{Action: model.RuleActionOverride, Name: "X-Stainless-OS", Value: "Windows"},
			}},
		}
		request, err := server.buildProxyRequest(requestContext, cfg, "test-token", http.MethodPost,
			body, headers, "", "/v1/messages", "https://api.anthropic.com")
		if err != nil {
			t.Fatal(err)
		}
		body, err = io.ReadAll(request.Body)
		_ = request.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]string{
			"User-Agent": "claude-cli/" + newer + " (external, cli)", "X-Stainless-Package-Version": "0.129.0",
			"X-Stainless-Runtime-Version": "v26.13.0", "X-Stainless-OS": target.os, "X-Stainless-Arch": target.arch,
		} {
			if got := headerValueFold(request.Header, name); got != want {
				t.Errorf("account %s: %s=%q, want %q", target.account, name, got, want)
			}
		}
		if got := anthropicBillingVersion(body); got != newer {
			t.Fatalf("billing version=%q, want %q", got, newer)
		}
	}
}

func BenchmarkResponsesForeignResourceRetry(b *testing.B) {
	for _, count := range []int{1000, 2000} {
		payload := []byte(`{"input":[` + strings.TrimSuffix(strings.Repeat(`{"id":"msg_history","type":"message","role":"user","content":"`+strings.Repeat("x", 1024)+`"},`, count), ",") + `]}`)
		plan := protocol.TransformPlan{TranslatedBody: payload}
		res := &fwResult{Status: http.StatusBadRequest, Body: []byte(`{"error":{"message":"The requested item was created under a different Azure OpenAI resource."}}`)}
		b.Run(fmt.Sprintf("items_%d", count), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			for b.Loop() {
				if _, _, ok := responsesRetryBodyForForeignResource(protocol.Codex, plan, res); !ok {
					b.Fatal("resource IDs were not removed")
				}
			}
		})
	}
}
