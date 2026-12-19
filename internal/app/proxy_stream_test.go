package app

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tidwall/gjson"

	"ccLoad/internal/protocol"
	"ccLoad/internal/protocol/builtin"
	"ccLoad/internal/util"
)

func TestXAIResponsesReasoningStreamContract(t *testing.T) {
	input := `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_xai","model":"grok","created_at":1,"output":[]}}

event: response.content_part.added
data: {"type":"response.content_part.added","sequence_number":1,"item_id":"r1","output_index":0,"content_index":0,"part":{"type":"reasoning_text","text":""}}

event: response.reasoning_text.delta
data: {"type":"response.reasoning_text.delta","sequence_number":2,"item_id":"r1","output_index":0,"content_index":0,"delta":"Consider carefully"}

event: response.reasoning_text.done
data: {"type":"response.reasoning_text.done","sequence_number":3,"item_id":"r1","output_index":0,"content_index":0,"text":"Consider carefully"}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":4,"output_index":0,"item":{"id":"r1","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"Consider carefully"}],"encrypted_content":"cipher"}}

event: response.completed
data: {"type":"response.completed","sequence_number":5,"response":{"id":"resp_xai","model":"grok","status":"completed","output":[{"id":"r1","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"Consider carefully"}],"encrypted_content":"cipher"}],"usage":{"input_tokens":1,"output_tokens":2}}}

`
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(input))}
	prepareXAIResponsesResponse(resp, true, false)
	defer func() { _ = resp.Body.Close() }()
	normalized, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	registry := protocol.NewRegistry()
	builtin.Register(registry)
	var state any
	var translated bytes.Buffer
	counts := make(map[string]int)
	var nextSequence int64
	for frame := range strings.SplitSeq(string(normalized), "\n\n") {
		if frame == "" {
			continue
		}
		event, data := parseSSEEventChunk([]byte(frame))
		payload := gjson.ParseBytes(data)
		if event != payload.Get("type").String() {
			t.Fatalf("event=%q type=%q", event, payload.Get("type").String())
		}
		counts[event]++
		if payload.Get("sequence_number").Int() != nextSequence {
			t.Fatalf("out-of-order event: %s, want sequence %d", data, nextSequence)
		}
		nextSequence++
		if strings.HasPrefix(event, "response.reasoning_summary_") {
			if payload.Get("summary_index").Int() != 0 || payload.Get("content_index").Exists() {
				t.Fatalf("invalid reasoning indexes: %s", data)
			}
		}
		if event == "response.completed" {
			item := payload.Get("response.output.0")
			if item.Get("summary.0.type").String() != "summary_text" || item.Get("summary.0.text").String() != "Consider carefully" || item.Get("encrypted_content").String() != "cipher" {
				t.Fatalf("invalid terminal reasoning: %s", data)
			}
		}
		chunks, err := registry.TranslateResponseStream(context.Background(), protocol.Codex, protocol.Anthropic, "grok", []byte(`{"model":"grok"}`), nil, []byte(frame+"\n\n"), &state)
		if err != nil {
			t.Fatal(err)
		}
		for _, chunk := range chunks {
			translated.Write(chunk)
		}
	}
	if counts["response.reasoning_summary_text.done"] != 1 || counts["response.reasoning_summary_part.done"] != 1 {
		t.Fatalf("done events=%v", counts)
	}
	var thinking strings.Builder
	var stopped bool
	for _, payload := range parseSSEJSONPayloads(translated.String()) {
		if payload["type"] == "message_stop" {
			stopped = true
		}
		if delta, ok := payload["delta"].(map[string]any); ok && delta["type"] == "thinking_delta" {
			thinking.WriteString(delta["thinking"].(string))
		}
	}
	if thinking.String() != "Consider carefully" || !stopped {
		t.Fatalf("thinking=%q stopped=%v translated=%s", thinking.String(), stopped, translated.String())
	}
}

func TestXAIResponsesJSONReasoningContract(t *testing.T) {
	for _, summary := range []string{`[]`, `[{"type":"summary_text","text":"existing"}]`, `[{"type":"reasoning_text","text":"existing"}]`} {
		t.Run(summary, func(t *testing.T) {
			input := `{"object":"response","output":[{"type":"reasoning","summary":` + summary + `,"content":[{"type":"reasoning_text","text":"fallback"}],"encrypted_content":"cipher"}]}`
			resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(input))}
			prepareXAIResponsesResponse(resp, false, false)
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			item := gjson.GetBytes(body, "output.0")
			want := "existing"
			if summary == `[]` {
				want = "fallback"
			}
			if len(item.Get("summary").Array()) != 1 || item.Get("summary.0.type").String() != "summary_text" || item.Get("summary.0.text").String() != want || item.Get("encrypted_content").String() != "cipher" {
				t.Fatalf("normalized reasoning=%s", body)
			}
		})
	}
}

func TestXAIResponsesXSearchMapsToWebSearchUnlessDeclared(t *testing.T) {
	t.Parallel()
	const stream = `event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"id":"xs_1","type":"x_search_call","status":"in_progress"}}

event: response.x_search_call.completed
data: {"type":"response.x_search_call.completed","output_index":0,"item_id":"xs_1"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_1","delta":"x_search_call"}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_xai","status":"completed","tools":[{"type":"x_search","allowed_x_handles":["xai"]}],"output":[{"id":"xs_1","type":"x_search_call","status":"completed"}]}}

`
	const jsonBody = `{"object":"response","tools":[{"type":"x_search","allowed_x_handles":["xai"]}],"output":[{"id":"xs_1","type":"x_search_call","status":"completed"},{"type":"message","content":[{"type":"output_text","text":"x_search_call"}]}]}`
	tests := []struct {
		name    string
		request string
		mapped  bool
	}{
		{name: "web search client", request: `{"tools":[{"type":"web_search"}]}`, mapped: true},
		{name: "top-level x_search", request: `{"tools":[{"type":"x_search"}]}`},
		{name: "additional x_search", request: `{"input":[{"type":"additional_tools","tools":[{"type":"x_search"}]}]}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, plan, err := prepareXAIResponsesToolsRequest([]byte(test.request), nil)
			if err != nil {
				t.Fatal(err)
			}
			read := func(body string, streaming bool) string {
				resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
				prepareXAIResponsesResponse(resp, streaming, plan.declaresXSearch())
				defer func() { _ = resp.Body.Close() }()
				got, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				return string(got)
			}

			gotStream := read(stream, true)
			if !test.mapped {
				if gotStream != stream {
					t.Fatalf("declared x_search stream changed:\n%s", gotStream)
				}
				if got := read(jsonBody, false); got != jsonBody {
					t.Fatalf("declared x_search JSON changed: %s", got)
				}
				return
			}
			var events []string
			var payloads []gjson.Result
			for frame := range strings.SplitSeq(gotStream, "\n\n") {
				if frame == "" {
					continue
				}
				event, data := parseSSEEventChunk([]byte(frame))
				payload := gjson.ParseBytes(data)
				if event != payload.Get("type").String() {
					t.Fatalf("event=%q type=%q", event, payload.Get("type").String())
				}
				events = append(events, event)
				payloads = append(payloads, payload)
			}
			wantEvents := []string{"response.output_item.added", "response.web_search_call.completed", "response.output_text.delta", "response.completed"}
			if strings.Join(events, ",") != strings.Join(wantEvents, ",") {
				t.Fatalf("events=%v, want %v", events, wantEvents)
			}
			terminal := payloads[3].Get("response")
			if payloads[0].Get("item.type").String() != "web_search_call" ||
				payloads[2].Get("delta").String() != "x_search_call" ||
				terminal.Get("output.0.type").String() != "web_search_call" ||
				terminal.Get("tools.0").Raw != `{"type":"web_search"}` {
				t.Fatalf("x_search stream not mapped:\n%s", gotStream)
			}

			gotJSON := gjson.Parse(read(jsonBody, false))
			if gotJSON.Get("output.0.type").String() != "web_search_call" ||
				gotJSON.Get("output.1.content.0.text").String() != "x_search_call" ||
				gotJSON.Get("tools.0").Raw != `{"type":"web_search"}` {
				t.Fatalf("x_search JSON not mapped: %s", gotJSON.Raw)
			}
		})
	}
}

func readCodexMalformedSSEFixture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/codex_responses_malformed_sse.txt")
	if err != nil {
		t.Fatalf("read malformed SSE fixture: %v", err)
	}
	return data
}

func TestCodexSSEFramingReaderEOFDoesNotAddBoundary(t *testing.T) {
	for _, raw := range [][]byte{
		[]byte("event: response.completed\ndata: {\"type\":\"response.completed\"}"),
		[]byte("event: response.completed\ndata: {\"type\":\"response.completed\"}\n"),
	} {
		got, err := io.ReadAll(newCodexSSEFramingReader(bytes.NewReader(raw)))
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("got=%q err=%v", got, err)
		}
	}
}

func TestCodexSSEFramingReaderWireContracts(t *testing.T) {
	tests := []struct{ name, input, want string }{
		{"leading blanks", "\n\nevent: response.created\ndata: {\"type\":\"response.created\"}\n\n", "\n\nevent: response.created\ndata: {\"type\":\"response.created\"}\n\n"},
		{"BOM and leading heartbeat", "\xef\xbb\xbf \t: ping\nevent: response.created\ndata: {\"type\":\"response.created\"}\nevent: response.completed\ndata: {\"type\":\"response.completed\"}\n\n", "\xef\xbb\xbf \t: ping\nevent: response.created\ndata: {\"type\":\"response.created\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"},
		{"json field names", "event: response.created\ndata: {\"type\":\"response.created\",\"text\":\"event: data:\"}\nevent: response.completed\ndata: {\"type\":\"response.completed\"}\n\n", "event: response.created\ndata: {\"type\":\"response.created\",\"text\":\"event: data:\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"},
		{"adjacent response fields", "event: response.first\ndata: x\nevent: response.second\ndata: y\n\n", "event: response.first\ndata: x\n\nevent: response.second\ndata: y\n\n"},
		{"data before event", "data: {\"type\":\"response.created\"}\nevent: response.created\nevent: response.completed\n", "data: {\"type\":\"response.created\"}\nevent: response.created\nevent: response.completed\n"},
		{"multiline data", "event: response.created\ndata: {\"type\":\"response.created\"}\ndata: {}\nevent: response.completed\n", "event: response.created\ndata: {\"type\":\"response.created\"}\ndata: {}\nevent: response.completed\n"},
		{"crlf", "event: response.created\r\ndata: {\"type\":\"response.created\"}\r\nevent: response.completed\r\n", "event: response.created\r\ndata: {\"type\":\"response.created\"}\r\n\r\nevent: response.completed\r\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newCodexSSEFramingReader(&oneByteReader{data: []byte(tc.input)})
			var got bytes.Buffer
			p := make([]byte, 3)
			for {
				n, err := r.Read(p)
				got.Write(p[:n])
				if err != nil {
					if err != io.EOF {
						t.Fatal(err)
					}
					break
				}
			}
			if got.String() != tc.want {
				t.Fatalf("got %q want %q", got.String(), tc.want)
			}
		})
	}
}

func TestCodexSSEFramingReaderPreservesCRLFAfterLongLine(t *testing.T) {
	longData := `{"type":"response.created","padding":"` + strings.Repeat("x", 64) + `"}`
	input := "event: response.created\r\ndata: " + longData + "\r\nevent: response.completed\r\ndata: {\"type\":\"response.completed\"}\r\n\r\n"
	got, err := io.ReadAll(newCodexSSEFramingReader(strings.NewReader(input)))
	if err != nil {
		t.Fatal(err)
	}
	wantBoundary := "\r\n\r\nevent: response.completed"
	if !bytes.Contains(got, []byte(wantBoundary)) {
		t.Fatalf("long CRLF line lost CRLF repair boundary: got %q", got)
	}
	if bytes.Contains(got, []byte("\n\nevent: response.completed")) {
		t.Fatalf("long CRLF line used LF-only repair boundary: got %q", got)
	}
}

func TestCodexSSEFramingReaderDoesNotGuessAcrossFields(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{
			name:  "comment after data",
			input: "event: response.created\ndata: {}\n: id\nevent: response.completed\ndata: {}\n\n",
		},
		{
			name:  "id after data",
			input: "event: response.created\ndata: {}\nid: 1\nevent: response.completed\ndata: {}\n\n",
		},
		{
			name:  "retry after data",
			input: "event: response.created\ndata: {}\nretry: 1000\nevent: response.completed\ndata: {}\n\n",
		},
		{
			name:  "multiple data lines",
			input: "event: response.created\ndata: {}\ndata: {}\nevent: response.completed\ndata: {}\n\n",
		},
		{
			name:  "non response event",
			input: "event: message\ndata: {}\nevent: response.completed\ndata: {}\n\n",
		},
		{
			name:  "lone carriage return",
			input: "event: response.created\rdata: {}\revent: response.completed\rdata: {}\r",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := io.ReadAll(newCodexSSEFramingReader(strings.NewReader(tc.input)))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.input {
				t.Fatalf("got %q want unchanged input %q", got, tc.input)
			}
		})
	}
}

func BenchmarkCodexSSEFramingReader(b *testing.B) {
	const event = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n"
	input := []byte(strings.Repeat(event, 128))
	b.SetBytes(int64(len(input)))
	b.ReportAllocs()
	for b.Loop() {
		reader := newCodexSSEFramingReader(bytes.NewReader(input))
		if _, err := io.Copy(io.Discard, reader); err != nil {
			b.Fatal(err)
		}
	}
}

type oneByteReader struct{ data []byte }

func (r *oneByteReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	p[0] = r.data[0]
	r.data = r.data[1:]
	return 1, nil
}

type countingReadCloser struct{ closes int }

func (*countingReadCloser) Read([]byte) (int, error) { return 0, io.EOF }
func (r *countingReadCloser) Close() error           { r.closes++; return nil }

func TestCodexSSEFramingReaderCloseIsIdempotent(t *testing.T) {
	src := &countingReadCloser{}
	r := newCodexSSEFramingReader(src)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if src.closes != 1 {
		t.Fatalf("close count=%d", src.closes)
	}
}

var errFramingSource = errors.New("framing source failed")

type dataThenErrorReader struct {
	data []byte
	done bool
}

func (r *dataThenErrorReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, errFramingSource
	}
	r.done = true
	n := copy(p, r.data)
	return n, errFramingSource
}

func TestCodexSSEFramingReaderDeliversDataBeforeSourceError(t *testing.T) {
	raw := []byte("event: response.created\ndata: {\"type\":\"response.created\"}\n")
	r := newCodexSSEFramingReader(&dataThenErrorReader{data: raw})
	got, err := io.ReadAll(r)
	if !errors.Is(err, errFramingSource) {
		t.Fatalf("err=%v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatalf("got=%q", got)
	}
}

func TestCodexSSEFramingReaderRejectsOversizedLine(t *testing.T) {
	r := newCodexSSEFramingReader(&repeatedByteReader{remaining: maxSSEEventBytes + 1})
	_, err := io.ReadAll(r)
	if err == nil || !strings.Contains(err.Error(), "SSE event exceeds") {
		t.Fatalf("err=%v", err)
	}
}

type zeroNilReader struct{}

func (*zeroNilReader) Read([]byte) (int, error) { return 0, nil }

func TestCodexSSEFramingReaderZeroByteReadIsEOF(t *testing.T) {
	got, err := io.ReadAll(newCodexSSEFramingReader(&zeroNilReader{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("got %q", got)
	}
}

// errorReader 模拟返回特定错误的 Reader
type errorReader struct {
	err error
}

type streamStatsResponseWriter struct {
	header        http.Header
	status        int
	body          bytes.Buffer
	writeCalls    int
	flushCalls    int
	writeErr      error
	writeBytes    int
	flushObserved chan struct{}
}

func (w *streamStatsResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *streamStatsResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *streamStatsResponseWriter) Write(p []byte) (int, error) {
	w.writeCalls++
	if w.writeErr != nil {
		n := min(w.writeBytes, len(p))
		return n, w.writeErr
	}
	return w.body.Write(p)
}

func (w *streamStatsResponseWriter) Flush() {
	w.flushCalls++
	if w.flushObserved != nil {
		select {
		case <-w.flushObserved:
		default:
			close(w.flushObserved)
		}
	}
}

type repeatedByteReader struct {
	remaining int
}

func (r *repeatedByteReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.remaining)
	for i := range n {
		p[i] = 'x'
	}
	r.remaining -= n
	return n, nil
}

func (r *errorReader) Read(_ []byte) (int, error) {
	return 0, r.err
}

type blockingReadCloser struct {
	closeOnce sync.Once
	readOnce  sync.Once
	entered   chan struct{}
	closed    chan struct{}
}

func newBlockingReadCloser() *blockingReadCloser {
	return &blockingReadCloser{
		entered: make(chan struct{}),
		closed:  make(chan struct{}),
	}
}

func (r *blockingReadCloser) Read(_ []byte) (int, error) {
	r.readOnce.Do(func() {
		close(r.entered)
	})
	<-r.closed
	return 0, errors.New("read closed")
}

func (r *blockingReadCloser) Close() error {
	r.closeOnce.Do(func() {
		close(r.closed)
	})
	return nil
}

func TestStreamResponseWriterTracksSuccessfulOutput(t *testing.T) {
	start := time.Now().Add(-10 * time.Millisecond)
	stats := &streamReadStats{}
	target := &streamStatsResponseWriter{}
	writer := newStreamResponseWriter(target, stats, start)

	if n, err := writer.Write([]byte("hello")); err != nil || n != 5 {
		t.Fatalf("Write() = (%d, %v), want (5, nil)", n, err)
	}
	writer.Flush()

	if got, want := stats.downstreamBytes, int64(5); got != want {
		t.Fatalf("downstreamBytes = %d, want %d", got, want)
	}
	if got, want := stats.downstreamWrites, 1; got != want {
		t.Fatalf("downstreamWrites = %d, want %d", got, want)
	}
	if got, want := stats.downstreamFlushes, 1; got != want {
		t.Fatalf("downstreamFlushes = %d, want %d", got, want)
	}
	if stats.lastWriteSec <= 0 || stats.lastFlushSec <= 0 {
		t.Fatalf("output timings = write %.6f flush %.6f, want positive values", stats.lastWriteSec, stats.lastFlushSec)
	}
	if target.body.String() != "hello" {
		t.Fatalf("forwarded body = %q, want %q", target.body.String(), "hello")
	}
}

func TestStreamResponseWriterTracksPartialWriteWithError(t *testing.T) {
	stats := &streamReadStats{}
	target := &streamStatsResponseWriter{writeErr: io.ErrClosedPipe, writeBytes: 2}
	writer := newStreamResponseWriter(target, stats, time.Now().Add(-10*time.Millisecond))

	n, err := writer.Write([]byte("hello"))
	if n != 2 || !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Write() = (%d, %v), want (2, io.ErrClosedPipe)", n, err)
	}
	if stats.downstreamBytes != 2 || stats.downstreamWrites != 1 || stats.lastWriteSec <= 0 {
		t.Fatalf("partial write stats = %#v, want n>0 to be recorded", *stats)
	}
}

func TestDeferredResponseWriterTracksCommittedOutput(t *testing.T) {
	start := time.Now().Add(-10 * time.Millisecond)
	stats := &streamReadStats{}
	target := &streamStatsResponseWriter{}
	writer := newDeferredResponseWriter(newStreamResponseWriter(target, stats, start))

	if _, err := writer.Write([]byte("buffered")); err != nil {
		t.Fatalf("buffered Write() error = %v", err)
	}
	if stats.downstreamBytes != 0 || stats.downstreamWrites != 0 {
		t.Fatalf("uncommitted output was counted: bytes=%d writes=%d", stats.downstreamBytes, stats.downstreamWrites)
	}
	if err := writer.Commit(); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	if _, err := writer.Write([]byte("visible")); err != nil {
		t.Fatalf("committed Write() error = %v", err)
	}
	writer.Flush()

	if got, want := stats.downstreamBytes, int64(len("buffered")+len("visible")); got != want {
		t.Fatalf("downstreamBytes = %d, want %d", got, want)
	}
	if got, want := stats.downstreamWrites, 2; got != want {
		t.Fatalf("downstreamWrites = %d, want %d", got, want)
	}
	if got, want := stats.downstreamFlushes, 1; got != want {
		t.Fatalf("downstreamFlushes = %d, want %d", got, want)
	}
	if target.body.String() != "bufferedvisible" {
		t.Fatalf("forwarded body = %q, want %q", target.body.String(), "bufferedvisible")
	}
}

/**
 * @brief 验证上游沉默、仅有元数据、以及正文后的注释均不会阻断 Responses 保活。
 * @param t 测试上下文。
 */
func TestResponsesHTTPIdleKeepalive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, upstream := io.Pipe()
		defer func() { _ = upstream.Close() }()
		req := &requestContext{
			ctx: t.Context(), startTime: time.Now(), isStreaming: true,
			transformPlan: protocol.TransformPlan{
				ClientProtocol: protocol.Codex, UpstreamProtocol: protocol.Codex,
				RequestFamily: protocol.RequestFamilyResponses,
			},
		}
		resp := &http.Response{
			StatusCode: http.StatusOK, Body: reader,
			Header: http.Header{"Content-Type": {"text/event-stream"}},
		}
		w := httptest.NewRecorder()
		stats := &streamReadStats{}
		attachFirstByteDetector(req, resp, stats, nil)
		finished := make(chan error, 1)
		var result *fwResult
		go func() {
			var err error
			result, _, err = (&Server{}).handleSuccessResponse(req, resp, resp.Header.Clone(), w, util.ProtocolCodex, stats, nil)
			finished <- err
		}()
		send := func(data string) {
			t.Helper()
			if _, err := io.WriteString(upstream, data+"\n\n"); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		time.Sleep(16 * time.Second)
		send(`data: {"type":"response.created","response":{"id":"resp_1"}}`)
		time.Sleep(6 * time.Second)
		send(`data: {"type":"response.output_text.delta","delta":"ok"}`)
		time.Sleep(8 * time.Second)
		send(": ping")
		time.Sleep(3 * time.Second)
		send(`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed"}}`)
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
		if result.FirstByteTime != 22 {
			t.Fatalf("first output = %v seconds, want 22", result.FirstByteTime)
		}
		time.Sleep(15 * time.Second)
		synctest.Wait()
		for _, typ := range []string{"keepalive", "keepalive", "response.created", "response.output_text.delta", "", "keepalive", "response.completed"} {
			frame, ok := nextSSEEvent(w.Body)
			_, data := parseSSEEventChunk(frame)
			if !ok || gjson.GetBytes(data, "type").String() != typ {
				t.Fatalf("expected %q, got %q", typ, frame)
			}
		}
		if w.Body.Len() != 0 {
			t.Fatalf("unexpected SSE output after completion: %s", w.Body)
		}
	})
}

/**
 * @brief 上游首帧迟迟未到且下游心跳写失败时，中断读取并保留下游错误，不触发上游冷却。
 * @param t 测试上下文。
 */
func TestResponsesHTTPKeepaliveWriteFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, upstream := io.Pipe()
		defer func() { _ = upstream.Close() }()
		req := &requestContext{
			ctx: t.Context(), startTime: time.Now(), isStreaming: true,
			transformPlan: protocol.TransformPlan{
				ClientProtocol: protocol.Codex, UpstreamProtocol: protocol.Codex,
				RequestFamily: protocol.RequestFamilyResponses,
			},
		}
		resp := &http.Response{
			StatusCode: http.StatusOK, Body: reader,
			Header: http.Header{"Content-Type": {"text/event-stream"}},
		}
		w := &streamStatsResponseWriter{writeErr: io.ErrClosedPipe}
		result, _, err := (&Server{}).handleSuccessResponse(req, resp, resp.Header.Clone(), w, util.ProtocolCodex, &streamReadStats{}, nil)
		if !errors.Is(err, io.ErrClosedPipe) || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected downstream cancellation with original write error, got %v", err)
		}
		if w.writeCalls != 1 || result.ResponseCommitted || result.StreamDiagMsg != "" || result.FirstByteTime != 0 {
			t.Fatalf("writes=%d, result=%+v", w.writeCalls, result)
		}
	})
}

func TestHandleSuccessResponseTracksRawStreamAndClientCancel(t *testing.T) {
	const body = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n"
	reqCtx := &requestContext{
		ctx:         context.Background(),
		startTime:   time.Now().Add(-10 * time.Millisecond),
		isStreaming: true,
	}
	readStats := &streamReadStats{}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: io.NopCloser(io.MultiReader(
			strings.NewReader(body),
			&errorReader{err: context.Canceled},
		)),
	}
	attachFirstByteDetector(reqCtx, resp, readStats, nil)
	target := &streamStatsResponseWriter{}
	result, _, err := (newTestServer(&Server{})).handleSuccessResponse(
		reqCtx, resp, resp.Header.Clone(), target, "openai", readStats, nil,
	)
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("handleSuccessResponse() error = %v, want wrapped context.Canceled", err)
	}
	if result == nil || result.StreamDiagMsg != "" {
		t.Fatalf("client cancellation should keep StreamDiagMsg empty, result=%#v", result)
	}
	if !strings.Contains(err.Error(), "last read=") || !strings.Contains(err.Error(), "write=") {
		t.Fatalf("client cancellation error lacks timing diagnostics: %v", err)
	}
	if readStats.lastReadSec <= 0 || readStats.downstreamBytes != int64(len(body)) ||
		readStats.downstreamWrites == 0 || readStats.downstreamFlushes == 0 {
		t.Fatalf("stream stats = %#v, want read/write/flush observations", *readStats)
	}
	if target.body.String() != body {
		t.Fatalf("forwarded body = %q, want original SSE body", target.body.String())
	}
}

func TestHandleSuccessResponseTracksTranslatedStream(t *testing.T) {
	const body = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}\n\n"
	start := time.Now().Add(-10 * time.Millisecond)
	reqCtx := &requestContext{
		ctx:         context.Background(),
		startTime:   start,
		isStreaming: true,
		transformPlan: protocol.TransformPlan{
			ClientProtocol:   protocol.Anthropic,
			UpstreamProtocol: protocol.OpenAI,
			OriginalModel:    "claude-3-5-sonnet",
			ActualModel:      "gpt-4o",
			NeedsTransform:   true,
		},
	}
	readStats := &streamReadStats{}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	attachFirstByteDetector(reqCtx, resp, readStats, nil)
	target := &streamStatsResponseWriter{}
	registry := protocol.NewRegistry()
	builtin.Register(registry)
	result, _, err := (newTestServer(&Server{protocolRegistry: registry})).handleSuccessResponse(
		reqCtx, resp, resp.Header.Clone(), target, "openai", readStats, nil,
	)
	if err != nil {
		t.Fatalf("handleSuccessResponse() error = %v", err)
	}
	if result == nil || !result.ResponseCommitted {
		t.Fatalf("translated stream result = %#v, want committed response", result)
	}
	if readStats.lastReadSec <= 0 || readStats.downstreamBytes == 0 ||
		readStats.downstreamWrites == 0 || readStats.downstreamFlushes == 0 {
		t.Fatalf("translated stream stats = %#v, want read/write/flush observations", *readStats)
	}
	if !strings.Contains(target.body.String(), "message_stop") {
		t.Fatalf("translated response lacks message_stop: %s", target.body.String())
	}
}

// TestStreamCopySSE_ContextCanceledDuringRead 测试在 Read 期间 context 被取消的场景
// 场景：客户端取消请求 → HTTP/2 流关闭 → Read 返回 "http2: response body closed"
// 期望：返回 context.Canceled 而非原始错误，让上层正确识别为客户端断开（499）
func TestStreamCopySSE_ContextCanceledDuringRead(t *testing.T) {
	tests := []struct {
		name        string
		readErr     error
		ctxCanceled bool
		wantErr     error
		reason      string
	}{
		{
			name:        "http2_closed_with_ctx_canceled",
			readErr:     errors.New("http2: response body closed"),
			ctxCanceled: true,
			wantErr:     context.Canceled,
			reason:      "context 已取消时，应返回 context.Canceled 而非 http2 错误",
		},
		{
			name:        "http2_closed_without_ctx_canceled",
			readErr:     errors.New("http2: response body closed"),
			ctxCanceled: false,
			wantErr:     errors.New("http2: response body closed"),
			reason:      "context 未取消时，应返回原始错误",
		},
		{
			name:        "stream_error_with_ctx_canceled",
			readErr:     errors.New("stream error: stream ID 7; INTERNAL_ERROR"),
			ctxCanceled: true,
			wantErr:     context.Canceled,
			reason:      "context 已取消时，stream error 也应转换为 context.Canceled",
		},
		{
			name:        "network_error_with_ctx_canceled",
			readErr:     errors.New("connection reset by peer"),
			ctxCanceled: true,
			wantErr:     context.Canceled,
			reason:      "context 已取消时，网络错误应转换为 context.Canceled",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			if tt.ctxCanceled {
				cancel() // 模拟客户端取消
			} else {
				defer cancel()
			}

			// 创建模拟 Reader 返回指定错误
			reader := &errorReader{err: tt.readErr}
			recorder := newRecorder()

			// 调用 streamCopySSE
			err := streamCopySSE(ctx, reader, recorder, nil)

			if tt.ctxCanceled {
				if !errors.Is(err, context.Canceled) {
					t.Errorf("%s: got err=%v, want context.Canceled", tt.reason, err)
				}
			} else {
				if err == nil || err.Error() != tt.readErr.Error() {
					t.Errorf("%s: got err=%v, want %v", tt.reason, err, tt.readErr)
				}
			}
		})
	}
}

// TestStreamCopy_ContextCanceledDuringRead 测试非 SSE 流复制在 Read 期间 context 被取消的场景
func TestStreamCopy_ContextCanceledDuringRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 模拟客户端取消

	reader := &errorReader{err: errors.New("http2: response body closed")}
	recorder := newRecorder()

	err := streamCopy(ctx, reader, recorder, nil)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("streamCopy should return context.Canceled when ctx is canceled, got: %v", err)
	}
}

func TestStreamCopy_ClosesReadCloserOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	reader := newBlockingReadCloser()
	done := make(chan error, 1)

	go func() {
		done <- streamCopy(ctx, reader, newRecorder(), nil)
	}()

	select {
	case <-reader.entered:
	case <-time.After(200 * time.Millisecond):
		_ = reader.Close()
		t.Fatal("streamCopy did not enter Read")
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("streamCopy err=%v, want context.Canceled", err)
		}
	case <-time.After(200 * time.Millisecond):
		_ = reader.Close()
		t.Fatal("streamCopy did not unblock Read after context cancellation")
	}
}

func TestStreamCopy_ClosesWrappedUnderlyingCloserOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	underlying := newBlockingReadCloser()
	reader := bufio.NewReader(underlying)
	wrapped := readerWithCloser{Reader: reader, Closer: underlying}
	done := make(chan error, 1)

	go func() {
		done <- streamCopy(ctx, wrapped, newRecorder(), nil)
	}()

	select {
	case <-underlying.entered:
	case <-time.After(200 * time.Millisecond):
		_ = underlying.Close()
		t.Fatal("streamCopy did not enter wrapped Read")
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("streamCopy err=%v, want context.Canceled", err)
		}
	case <-time.After(200 * time.Millisecond):
		_ = underlying.Close()
		t.Fatal("streamCopy did not close wrapped underlying reader after context cancellation")
	}
}

func TestStreamTransformSSEEventsUntil_ReassemblesLongLinesAndMultipleEvents(t *testing.T) {
	longValue := strings.Repeat("x", SSEBufferSize*2)
	input := "data: " + longValue + "\n\ndata: second\n\n"
	var events [][]byte
	recorder := newRecorder()

	err := streamTransformSSEEventsUntil(
		context.Background(),
		strings.NewReader(input),
		recorder,
		func(rawEvent []byte) error {
			events = append(events, bytes.Clone(rawEvent))
			return nil
		},
		func(rawEvent []byte) ([][]byte, error) {
			return [][]byte{bytes.ToUpper(rawEvent)}, nil
		},
		nil,
	)
	if err != nil {
		t.Fatalf("streamTransformSSEEventsUntil() error = %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("reassembled event count=%d, want 2", len(events))
	}
	if string(events[0]) != "data: "+longValue+"\n\n" || string(events[1]) != "data: second\n\n" {
		t.Fatalf("reassembled events mismatch: first=%d bytes second=%q", len(events[0]), events[1])
	}
	if got, want := recorder.Body.String(), strings.ToUpper(input); got != want {
		t.Fatalf("translated output length=%d, want %d", len(got), len(want))
	}
}

/**
 * @brief 验证畸形 Codex 流修复后以独立事件转发，并保留 LF 或 CRLF 的线上分隔。
 * @param t 测试上下文。
 */
func TestCodexFramingReaderFeedsSSETransformDistinctEvents(t *testing.T) {
	// 样例可能被 Git 转成 CRLF；显式构造两种合法换行，避免测试依赖检出配置。
	fixture := bytes.ReplaceAll(readCodexMalformedSSEFixture(t), []byte("\r\n"), []byte("\n"))
	wantTypes := []string{
		"response.created", "response.in_progress", "response.output_item.added",
		"response.reasoning_summary_part.added", "response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.done",
	}
	for _, newline := range []struct{ name, value string }{{"LF", "\n"}, {"CRLF", "\r\n"}} {
		t.Run(newline.name, func(t *testing.T) {
			input := bytes.ReplaceAll(fixture, []byte("\n"), []byte(newline.value))
			var events [][]byte
			recorder := newRecorder()
			err := streamTransformSSEEventsUntil(
				context.Background(),
				newCodexSSEFramingReader(bytes.NewReader(input)),
				recorder,
				func(rawEvent []byte) error {
					events = append(events, bytes.Clone(rawEvent))
					return nil
				},
				func(rawEvent []byte) ([][]byte, error) { return [][]byte{rawEvent}, nil },
				nil,
			)
			if err != nil {
				t.Fatalf("streamTransformSSEEventsUntil() error = %v", err)
			}
			if len(events) != len(wantTypes) {
				t.Fatalf("event count=%d, want %d", len(events), len(wantTypes))
			}
			for i, event := range events {
				if !bytes.HasSuffix(event, []byte(newline.value+newline.value)) || firstSSEEventEnd(event) != len(event) {
					t.Fatalf("event %d is not independently framed: %q", i, event)
				}
				eventType, data := parseSSEEventChunk(event)
				if eventType != wantTypes[i] || !gjson.ValidBytes(data) || gjson.GetBytes(data, "type").String() != wantTypes[i] {
					t.Fatalf("event %d type=%q data=%s, want %q", i, eventType, data, wantTypes[i])
				}
			}
			if !bytes.Equal(recorder.Body.Bytes(), bytes.Join(events, nil)) {
				t.Fatalf("forwarded stream differs from the independently framed events: %q", recorder.Body.Bytes())
			}
		})
	}
}

func TestStreamTransformSSEEventsUntil_DoesNotCommitEOFBlock(t *testing.T) {
	input := []byte("event: response.completed\ndata: {\"type\":\"response.completed\"}\n")
	var events [][]byte
	err := streamTransformSSEEventsUntil(
		context.Background(), bytes.NewReader(input), newRecorder(),
		func(rawEvent []byte) error {
			events = append(events, bytes.Clone(rawEvent))
			return nil
		},
		func(rawEvent []byte) ([][]byte, error) { return [][]byte{rawEvent}, nil },
		nil,
	)
	if err != nil {
		t.Fatalf("streamTransformSSEEventsUntil() error = %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("EOF-terminated SSE block committed as %q", events)
	}
}

func TestStreamTransformSSEEventsUntil_PreservesValidSSEBytes(t *testing.T) {
	input := []byte("event: response.created\ndata: {\"type\":\"response.created\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\"}\n\n")
	recorder := newRecorder()
	err := streamTransformSSEEventsUntil(
		context.Background(), bytes.NewReader(input), recorder, nil,
		func(rawEvent []byte) ([][]byte, error) { return [][]byte{rawEvent}, nil },
		nil,
	)
	if err != nil {
		t.Fatalf("streamTransformSSEEventsUntil() error = %v", err)
	}
	if got := recorder.Body.Bytes(); !bytes.Equal(got, input) {
		t.Fatalf("valid SSE bytes changed: got %q, want %q", got, input)
	}
}

func TestStreamTransformSSEEventsUntil_RejectsOversizedEvent(t *testing.T) {
	reader := io.MultiReader(
		&repeatedByteReader{remaining: maxSSEEventBytes},
		strings.NewReader("\n\n"),
	)
	err := streamTransformSSEEventsUntil(
		context.Background(), reader, newRecorder(), nil,
		func([]byte) ([][]byte, error) { return nil, nil }, nil,
	)
	if err == nil || !strings.Contains(err.Error(), "SSE event exceeds") {
		t.Fatalf("oversized event error = %v", err)
	}
}

func TestStreamTransformSSEEventsUntil_ClosesReaderOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	reader := newBlockingReadCloser()
	done := make(chan error, 1)
	go func() {
		done <- streamTransformSSEEventsUntil(
			ctx, reader, newRecorder(), nil,
			func([]byte) ([][]byte, error) { return nil, nil }, nil,
		)
	}()

	select {
	case <-reader.entered:
	case <-time.After(200 * time.Millisecond):
		_ = reader.Close()
		t.Fatal("stream transform did not enter Read")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stream transform err=%v, want context.Canceled", err)
		}
	case <-time.After(200 * time.Millisecond):
		_ = reader.Close()
		t.Fatal("stream transform did not unblock Read after context cancellation")
	}
}

/**
 * @brief 记录每次上游请求是否复用了已有物理连接的 RoundTripper。
 */
type connReuseRecorder struct {
	base   http.RoundTripper ///< 实际发送请求的 transport
	mu     sync.Mutex        ///< 保护 reused
	reused []bool            ///< 按请求顺序记录 GotConnInfo.Reused
}

/**
 * @brief 附加 httptrace 后转发请求。
 * @param req 上游请求
 * @return 上游响应
 * @return 底层 transport 错误
 */
func (r *connReuseRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		r.mu.Lock()
		r.reused = append(r.reused, info.Reused)
		r.mu.Unlock()
	}}
	return r.base.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
}

func TestProxy_TerminatedAnthropicStreamReusesUpstreamConnection(t *testing.T) {
	t.Parallel()
	const sse = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-reuse\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	// 终止事件先 flush，HTTP/1.1 chunked 结尾稍后才到，网关停止读取时连接上仍有未读正文。
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
		w.(http.Flusher).Flush()
		time.Sleep(20 * time.Millisecond)
	}))
	t.Cleanup(upstream.Close)
	for _, tc := range []struct {
		path string
		body map[string]any
	}{
		{path: "/v1/messages", body: map[string]any{"max_tokens": 16, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}},
		{path: "/v1/chat/completions", body: map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			env := setupProxyTestEnv(t, []testChannel{{
				name: "reuse", upstreamProtocol: util.ProtocolAnthropic, models: "claude-reuse", apiKey: "sk-reuse",
			}}, map[int]string{0: upstream.URL})
			// 单连接上限让第二个请求等待第一条连接归还或关闭，结果与后台排空的调度时机无关。
			transport := &http.Transport{MaxConnsPerHost: 1}
			t.Cleanup(transport.CloseIdleConnections)
			recorder := &connReuseRecorder{base: transport}
			env.server.client = &http.Client{Transport: recorder}
			tc.body["model"], tc.body["stream"] = "claude-reuse", true
			for range 2 {
				if response := doProxyRequest(t, env.engine, tc.path, tc.body, nil); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "hi") {
					t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
				}
			}
			recorder.mu.Lock()
			defer recorder.mu.Unlock()
			if len(recorder.reused) != 2 || !recorder.reused[1] {
				t.Fatalf("second upstream request reused=%v, want the terminated stream's connection", recorder.reused)
			}
		})
	}
}
