package app

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"ccLoad/internal/cursorauth"
	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	"ccLoad/internal/testutil"
	"ccLoad/internal/util"

	"github.com/bytedance/sonic"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type asyncResponseRecorder struct {
	header  http.Header
	writes  chan []byte
	flushes chan struct{}
	body    bytes.Buffer
	code    int
	mu      sync.Mutex
}

func newAsyncResponseRecorder() *asyncResponseRecorder {
	return &asyncResponseRecorder{
		header:  make(http.Header),
		writes:  make(chan []byte, 16),
		flushes: make(chan struct{}, 16),
	}
}

func (w *asyncResponseRecorder) Header() http.Header {
	return w.header
}

func (w *asyncResponseRecorder) WriteHeader(statusCode int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.code != 0 {
		return
	}
	w.code = statusCode
}

func (w *asyncResponseRecorder) Write(p []byte) (int, error) {
	chunk := append([]byte(nil), p...)

	w.mu.Lock()
	if w.code == 0 {
		w.code = http.StatusOK
	}
	_, _ = w.body.Write(p)
	w.mu.Unlock()

	select {
	case w.writes <- chunk:
	default:
	}
	return len(p), nil
}

func (w *asyncResponseRecorder) Flush() {
	select {
	case w.flushes <- struct{}{}:
	default:
	}
}

func (w *asyncResponseRecorder) BodyString() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.String()
}

type sseBlockResult struct {
	block string
	err   error
}

func readSSEBlock(reader *bufio.Reader) (string, error) {
	var block strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return block.String(), err
		}
		block.WriteString(line)
		if strings.TrimRight(line, "\r\n") == "" {
			return block.String(), nil
		}
	}
}

func readSSEBlockAsync(reader *bufio.Reader) <-chan sseBlockResult {
	ch := make(chan sseBlockResult, 1)
	go func() {
		block, err := readSSEBlock(reader)
		ch <- sseBlockResult{block: block, err: err}
	}()
	return ch
}

func TestStreamChatNativeEmitsOnlyFrontendDeltaEvents(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	c, w := newTestContext(t, req)
	upstream := strings.NewReader(strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"content":[]}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"I'm ready"}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n"))

	_ = streamChatNativeWithFirstContent(c, upstream, nil, nil)

	body := w.Body.String()
	if !strings.Contains(body, `"delta":"I'm ready"`) {
		t.Fatalf("expected frontend delta event, got:\n%s", body)
	}
	if strings.Contains(body, "event: content_block_delta") || strings.Contains(body, `"type":"content_block_delta"`) {
		t.Fatalf("raw upstream event leaked into frontend chat stream:\n%s", body)
	}
}

/**
 * @brief 原生 SSE 入口将各协议的结构化思考和完整标签统一为思考事件。
 * @param t 测试上下文。
 */
func TestStreamChatNativeEmitsThinkingDelta(t *testing.T) {
	tests := []struct {
		name     string
		rawEvent string
		want     string
	}{
		{
			name: "anthropic thinking_delta",
			rawEvent: strings.Join([]string{
				"event: content_block_delta",
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step one"}}`,
				"",
			}, "\n"),
			want: `"thinking_delta":"step one"`,
		},
		{
			name: "openai reasoning_content",
			rawEvent: strings.Join([]string{
				`data: {"choices":[{"index":0,"delta":{"reasoning_content":"reasoning"}}]}`,
				"",
			}, "\n"),
			want: `"thinking_delta":"reasoning"`,
		},
		{
			name: "gemini thought part",
			rawEvent: strings.Join([]string{
				`data: {"candidates":[{"content":{"parts":[{"text":"gemini thought","thought":true}]}}]}`,
				"",
			}, "\n"),
			want: `"thinking_delta":"gemini thought"`,
		},
		{
			name: "think tag",
			rawEvent: strings.Join([]string{
				`data: {"choices":[{"index":0,"delta":{"content":"<think>tagged thought</think>"}}]}`,
				"",
			}, "\n"),
			want: `"thinking_delta":"tagged thought"`,
		},
		{
			name: "codex reasoning summary delta",
			rawEvent: strings.Join([]string{
				"event: response.reasoning_summary_text.delta",
				`data: {"type":"response.reasoning_summary_text.delta","delta":"codex thought"}`,
				"",
			}, "\n"),
			want: `"thinking_delta":"codex thought"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, w := newTestContext(t, httptest.NewRequest(http.MethodGet, "/", nil))
			if err := streamChatNativeWithFirstContent(c, strings.NewReader(tt.rawEvent+"\n"), nil, nil); err != nil {
				t.Fatal(err)
			}
			body := w.Body.String()
			if !strings.Contains(body, tt.want) {
				t.Fatalf("expected %s in chunks, got:\n%s", tt.want, body)
			}
			if strings.Contains(body, `"delta":"`) {
				t.Fatalf("thinking chunk must not be emitted as answer delta:\n%s", body)
			}
		})
	}
}

/**
 * @brief 解析前端 SSE 契约并验证可见增量在成功终态之前输出。
 * @param t 测试上下文。
 * @param body 管理聊天返回的 SSE 响应。
 * @return 合并后的正文。
 * @return 合并后的思考。
 * @return 成功终态数量；无成功终态时为零。
 * @return 上游错误消息；无错误时为空。
 */
func parseChatFrontendEvents(t *testing.T, body string) (text, thinking string, done int, errorMessages []string) {
	t.Helper()
	for block := range strings.SplitSeq(body, "\n\n") {
		payload := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(block), "data:"))
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			done++
			continue
		}
		var event struct {
			Delta    string `json:"delta"`
			Thinking string `json:"thinking_delta"`
			Error    string `json:"error"`
		}
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			t.Fatalf("decode frontend SSE %q: %v", payload, err)
		}
		if done > 0 && (event.Delta != "" || event.Thinking != "") {
			t.Fatalf("visible content after DONE: %s", body)
		}
		text += event.Delta
		thinking += event.Thinking
		if event.Error != "" {
			errorMessages = append(errorMessages, event.Error)
		}
	}
	return
}

/**
 * @brief 原生 SSE 入口跨字符分片解析思考标签，并在终态、EOF、错误和取消时保留残片。
 * @param t 测试上下文。
 */
func TestStreamChatNativeParsesSplitThinkTags(t *testing.T) {
	cases := []struct {
		name, content, reasoning, text, terminator string
		fragmented, cancel                         bool
		readErr                                    error
		wantErrors                                 int
		payload                                    string
	}{
		{name: "complete", content: "before <think> thought </think> after", reasoning: " thought ", text: "before  after", terminator: "[DONE]"},
		{name: "think characters", content: "<think>thought</think>answer", fragmented: true, reasoning: "thought", text: "answer", terminator: "[DONE]"},
		{name: "thinking characters", content: "<thinking>thought</thinking>answer", fragmented: true, reasoning: "thought", text: "answer", terminator: "[DONE]"},
		{name: "ordinary tags", content: "plain <b>text</b> <thing>", fragmented: true, text: "plain <b>text</b> <thing>"},
		{name: "open suffix done", content: "answer<thi", text: "answer<thi", terminator: "[DONE]"},
		{name: "open suffix eof", content: "answer<thi", text: "answer<thi"},
		{name: "only pending eof", content: "<", text: "<"},
		{name: "close suffix done", content: "<think>thought</thi", reasoning: "thought</thi", terminator: "[DONE]"},
		{name: "close suffix eof", content: "<think>thought</thi", reasoning: "thought</thi"},
		{name: "message stop", content: "answer<thi", text: "answer<thi", terminator: `{"type":"message_stop"}`},
		{name: "response completed", content: "answer<thi", text: "answer<thi", terminator: `{"type":"response.completed"}`},
		{name: "error", content: "answer<thi", text: "answer<thi", terminator: `{"error":{"message":"upstream failed"}}`, wantErrors: 1},
		{name: "read error", content: "answer<thi", text: "answer<thi", readErr: io.ErrUnexpectedEOF},
		{name: "canceled", content: "answer<thi", text: "answer<thi", cancel: true},
		{name: "structured and tagged", payload: `{"choices":[{"delta":{"reasoning_content":"structured ","content":"<think>tagged</think>answer"}}]}`, reasoning: "structured tagged", text: "answer", terminator: "[DONE]"},
		{name: "gemini thought and tagged", payload: `{"candidates":[{"content":{"parts":[{"text":"structured ","thought":true},{"text":"<think>tagged</think>answer"}]}}]}`, reasoning: "structured tagged", text: "answer", terminator: "[DONE]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c, w := newTestContext(t, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))
			var wire strings.Builder
			if tc.payload != "" {
				fmt.Fprintf(&wire, "data: %s\n\n", tc.payload)
			} else {
				fragments := []string{tc.content}
				if tc.fragmented {
					fragments = strings.Split(tc.content, "")
				}
				for _, fragment := range fragments {
					payload, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": fragment}}}})
					if err != nil {
						t.Fatal(err)
					}
					fmt.Fprintf(&wire, "data: %s\n\n", payload)
				}
			}
			if tc.terminator != "" {
				fmt.Fprintf(&wire, "data: %s\n\n", tc.terminator)
			}
			var source io.Reader = strings.NewReader(wire.String())
			if tc.readErr != nil {
				source = io.MultiReader(source, iotest.ErrReader(tc.readErr))
			}
			contentNotifications := 0
			onFirstContent := func() {
				contentNotifications++
				if tc.cancel {
					cancel()
				}
			}
			wantErr := tc.readErr
			if tc.cancel {
				wantErr = context.Canceled
			}
			if err := streamChatNativeWithFirstContent(c, source, onFirstContent, nil); !errors.Is(err, wantErr) {
				t.Fatalf("stream error=%v, want %v", err, wantErr)
			}
			if contentNotifications == 0 {
				t.Fatal("visible text did not notify first content")
			}
			text, reasoning, done, failures := parseChatFrontendEvents(t, w.Body.String())
			wantDone := 0
			if tc.terminator != "" && tc.wantErrors == 0 {
				wantDone = 1
			}
			if text != tc.text || reasoning != tc.reasoning || done != wantDone || len(failures) != tc.wantErrors {
				t.Fatalf("text=%q reasoning=%q done=%d errors=%v; want text=%q reasoning=%q done=%d errors=%d", text, reasoning, done, failures, tc.text, tc.reasoning, wantDone, tc.wantErrors)
			}
		})
	}
}

func TestHandleChannelChatDecodesAnthropicCompressedResponses(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			t.Parallel()
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Accept-Encoding") != "gzip, deflate, br, zstd" {
					t.Errorf("unexpected compression negotiation: %s", r.Header.Get("Accept-Encoding"))
				}
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				if !gjson.ValidBytes(raw) {
					t.Error("invalid upstream JSON")
					return
				}
				if gjson.GetBytes(raw, "system.#").Int() != 2 || gjson.GetBytes(raw, "tools.#").Int() != 3 || gjson.GetBytes(raw, "output_config.format").Exists() {
					t.Error("chat did not use lightweight Anthropic test request")
				}
				payload := `{"id":"msg-test","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"decoded answer"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":2}}`
				contentType := "application/json"
				if stream {
					contentType = "text/event-stream"
					payload = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-test\",\"type\":\"message\",\"model\":\"claude-sonnet-4-5\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
						"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"decoded answer\"}}\n\n" +
						"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n" +
						"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
				}
				w.Header().Set("Content-Type", contentType)
				w.Header().Set("Content-Encoding", "gzip")
				writer := gzip.NewWriter(w)
				if _, err := io.WriteString(writer, payload); err != nil {
					t.Error(err)
				}
				if err := writer.Close(); err != nil {
					t.Error(err)
				}
			}))
			srv := newInMemoryServer(t)
			cfg := createAnthropicOAuthChannelForAdminTest(t, srv, upstream.URL)
			channelID := strconv.FormatInt(cfg.ID, 10)
			req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
				"model": "claude-sonnet-4-5", "client_protocol": "anthropic", "stream": stream,
				"messages": []map[string]string{{"role": "user", "content": "hello"}},
			})
			c, w := newTestContext(t, req)
			c.Params = gin.Params{{Key: "id", Value: channelID}}
			srv.HandleChannelChat(c)
			var answer strings.Builder
			done := false
			scanner := bufio.NewScanner(w.Body)
			for scanner.Scan() {
				line := scanner.Text()
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				data := strings.TrimPrefix(line, "data: ")
				if data == "[DONE]" {
					done = true
					continue
				}
				var event struct {
					Delta string `json:"delta"`
					Error string `json:"error"`
				}
				if err := json.Unmarshal([]byte(data), &event); err != nil {
					t.Fatal(err)
				}
				if event.Error != "" {
					t.Errorf("chat error: %s", event.Error)
				}
				answer.WriteString(event.Delta)
			}
			if err := scanner.Err(); err != nil {
				t.Fatal(err)
			}
			if answer.String() != "decoded answer" || !done {
				t.Fatalf("answer=%q, done=%v", answer.String(), done)
			}
		})
	}
}

func TestHandleChannelChatWritesOnlyUpstreamEvents(t *testing.T) {
	upstreamHeaders := make(chan struct{})
	releaseBody := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseBody) })
	}
	defer release()

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		if err := sonic.Unmarshal(body, &payload); err != nil {
			t.Fatalf("unmarshal upstream request failed: %v; body=%s", err, body)
		}
		searchOptions, ok := payload["web_search_options"].(map[string]any)
		if !ok {
			t.Fatalf("OpenAI chat request missing web_search_options: %s", body)
		}
		if len(searchOptions) != 0 {
			t.Fatalf("OpenAI chat web_search_options = %#v, want empty object: %s", searchOptions, body)
		}
		if _, ok := payload["tools"]; ok {
			t.Fatalf("OpenAI chat search must use web_search_options, not tools: %s", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		close(upstreamHeaders)
		<-releaseBody
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"late answer"}}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:         "chat-handler-stream-upstream-only",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
		"model":           "gpt-4o-mini",
		"client_protocol": "openai",
		"stream":          true,
		"builtin_search":  true,
		"messages": []map[string]string{
			{"role": "user", "content": "hi"},
		},
	})
	w := newAsyncResponseRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	done := make(chan struct{})
	go func() {
		srv.HandleChannelChat(c)
		close(done)
	}()

	select {
	case <-upstreamHeaders:
	case <-time.After(time.Second):
		t.Fatal("upstream did not receive chat request")
	}

	select {
	case chunk := <-w.writes:
		t.Fatalf("chat handler wrote before upstream body: %q", string(chunk))
	case <-time.After(100 * time.Millisecond):
	}

	release()
	select {
	case chunk := <-w.writes:
		if got := string(chunk); !strings.Contains(got, `"delta":"late answer"`) {
			t.Fatalf("first client write after upstream body = %q, want upstream delta", got)
		}
	case <-time.After(time.Second):
		t.Fatal("chat handler did not forward upstream delta")
	}

	select {
	case <-w.flushes:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("chat handler forwarded upstream delta without flushing it")
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("chat handler did not finish after upstream body was released")
	}

	body := w.BodyString()
	if !strings.Contains(body, `"delta":"late answer"`) || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("expected upstream answer, got:\n%s", body)
	}
}

func TestHandleChannelChatPersistsDetectionLogWithStreamStatusAndDebugData(t *testing.T) {
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"logged answer"}}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer upstream.Close()

	srv := newInMemoryServerWithSettings(t, map[string]string{"debug_log_enabled": "true"})
	srv.client = upstream.Client()

	ctx := context.Background()
	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:         "chat-log-stream-debug",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	started := time.Now()
	channelID := fmt.Sprintf("%d", created.ID)
	req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
		"model":           "gpt-4o-mini",
		"client_protocol": "openai",
		"stream":          true,
		"messages": []map[string]string{
			{"role": "user", "content": "hi"},
		},
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelChat(c)

	if got := w.Body.String(); !strings.Contains(got, `"delta":"logged answer"`) {
		t.Fatalf("expected frontend answer, got:\n%s", got)
	}

	logs, err := srv.store.ListLogsRange(
		ctx,
		started.Add(-time.Second),
		time.Now().Add(time.Second),
		10,
		0,
		&model.LogFilter{LogSource: model.LogSourceDetection},
	)
	if err != nil {
		t.Fatalf("ListLogsRange failed: %v", err)
	}
	if len(logs) != 1 {
		t.Fatalf("len(logs)=%d, want 1; logs=%+v", len(logs), logs)
	}
	entry := logs[0]
	if entry.LogSource != model.LogSourceManualChat {
		t.Fatalf("log_source=%q, want %q", entry.LogSource, model.LogSourceManualChat)
	}
	if entry.StatusCode != http.StatusOK {
		t.Fatalf("status_code=%d, want 200; entry=%+v", entry.StatusCode, entry)
	}
	if !entry.IsStreaming {
		t.Fatalf("is_streaming=false, want true; entry=%+v", entry)
	}
	if entry.Message != "ok" {
		t.Fatalf("message=%q, want ok", entry.Message)
	}

	debugLog, err := srv.store.GetDebugLogByLogID(ctx, entry.ID)
	if err != nil {
		t.Fatalf("GetDebugLogByLogID failed: %v", err)
	}
	if debugLog == nil {
		t.Fatal("debug log should be persisted for chat detection log")
	}
	if debugLog.RespStatus != http.StatusOK {
		t.Fatalf("debug resp status=%d, want 200", debugLog.RespStatus)
	}
	if !strings.Contains(string(debugLog.RespBody), "logged answer") {
		t.Fatalf("debug response body missing upstream stream: %q", string(debugLog.RespBody))
	}
}

func TestHandleChannelChatCursorUsesSDKBridgeAndPersistsUsage(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"Not Found"}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServerWithSettings(t, map[string]string{"debug_log_enabled": "true"})
	created := createCursorOAuthChannelForAdminTest(t, srv, upstream.URL)
	runner := &fakeCursorRunner{
		text: "sdk answer",
		usage: &cursorauth.Usage{
			InputTokens: 11, OutputTokens: 7, CacheReadTokens: 5, CacheWriteTokens: 3,
			TotalTokens: 26, ReasoningTokens: 2,
		},
	}
	srv.cursorRunner = runner

	started := time.Now()
	request := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/chat", created.ID), map[string]any{
		"model":           "grok-4.6",
		"client_protocol": "anthropic",
		"key_index":       0,
		"session_id":      "89222d35-6a26-4266-b0e6-35ad747ea30d",
		"stream":          true,
		"thinking_effort": "",
		"builtin_search":  false,
		"messages": []map[string]string{{
			"role": "user", "content": "一个冷白皮的绝美日本女人在池塘边玩水",
		}},
	})
	c, response := newTestContext(t, request)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}

	srv.HandleChannelChat(c)

	if upstreamHits.Load() != 0 {
		t.Fatalf("Cursor admin chat HTTP-forwarded %d requests", upstreamHits.Load())
	}
	if runner.model != "grok-4.6" || !strings.Contains(runner.prompt, "在池塘边玩水") {
		t.Fatalf("SDK request model=%q prompt=%q", runner.model, runner.prompt)
	}

	var gotDelta string
	var summary map[string]any
	done := false
	for block := range strings.SplitSeq(response.Body.String(), "\n\n") {
		payload := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(block), "data:"))
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			done = true
			continue
		}
		var event map[string]any
		if err := sonic.UnmarshalString(payload, &event); err != nil {
			t.Fatalf("decode frontend SSE event %q: %v", payload, err)
		}
		if delta, _ := event["delta"].(string); delta != "" {
			gotDelta += delta
		}
		if value, ok := event["summary"].(map[string]any); ok {
			summary = value
		}
		if errMessage, _ := event["error"].(string); errMessage != "" {
			t.Fatalf("unexpected chat error %q; body=%s", errMessage, response.Body.String())
		}
	}
	if gotDelta != "sdk answer" || !done {
		t.Fatalf("frontend stream delta=%q done=%v body=%s", gotDelta, done, response.Body.String())
	}
	for field, want := range map[string]int{
		"input_tokens": 11, "output_tokens": 7, "reasoning_tokens": 2,
		"cache_read": 5, "cache_create": 3,
	} {
		got, ok := getResultInt(summary[field])
		if !ok || got != want {
			t.Fatalf("summary[%q]=%v, want %d; summary=%v", field, summary[field], want, summary)
		}
	}

	logs, err := srv.store.ListLogsRange(
		context.Background(), started.Add(-time.Second), time.Now().Add(time.Second), 10, 0,
		&model.LogFilter{LogSource: model.LogSourceDetection},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 {
		t.Fatalf("logs=%+v, want one manual chat log", logs)
	}
	entry := logs[0]
	if entry.LogSource != model.LogSourceManualChat || entry.StatusCode != http.StatusOK ||
		entry.UpstreamProtocol != "cursor-sdk-bridge" || entry.InputTokens != 11 ||
		entry.OutputTokens != 7 || entry.ReasoningTokens != 2 || entry.CacheReadInputTokens != 5 ||
		entry.CacheCreationInputTokens != 3 || entry.Cache5mInputTokens != 3 {
		t.Fatalf("manual chat log=%+v", entry)
	}
	debugLog, err := srv.store.GetDebugLogByLogID(context.Background(), entry.ID)
	if err != nil || debugLog == nil {
		t.Fatalf("debug log=%+v err=%v", debugLog, err)
	}
	if !strings.Contains(debugLog.ReqURL, "SdkAgentService/CreateAgent+Send") ||
		!strings.Contains(string(debugLog.ReqBody), `"id":"grok-4.6"`) ||
		!strings.Contains(string(debugLog.RespBody), "sdk answer") ||
		!strings.Contains(string(debugLog.TranslatedRespBody), "sdk answer") {
		t.Fatalf("debug log=%+v", debugLog)
	}
}

func TestHandleChannelChatLogsThinkingEffortFromUpstreamRequestBody(t *testing.T) {
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"output_config":{"effort":"high"}`) {
			t.Fatalf("upstream request missing output_config.effort high: %s", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"answer"}}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:     "chat-thinking-from-upstream-request",
		URLs:     model.ChannelURLs{{URL: upstream.URL}},
		Priority: 1,
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-4o-mini"},
		},
		Enabled: true,
		CustomRequestRules: &model.CustomRequestRules{
			Body: []model.CustomBodyRule{
				{Action: model.RuleActionOverride, Path: "output_config.effort", Value: json.RawMessage(`"high"`)},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	started := time.Now()
	channelID := fmt.Sprintf("%d", created.ID)
	req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
		"model":           "gpt-4o-mini",
		"client_protocol": "openai",
		"stream":          true,
		"messages": []map[string]string{
			{"role": "user", "content": "hi"},
		},
	})
	c, _ := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelChat(c)

	logs, err := srv.store.ListLogsRange(
		ctx,
		started.Add(-time.Second),
		time.Now().Add(time.Second),
		10,
		0,
		&model.LogFilter{LogSource: model.LogSourceDetection},
	)
	if err != nil {
		t.Fatalf("ListLogsRange failed: %v", err)
	}
	if len(logs) != 1 {
		t.Fatalf("len(logs)=%d, want 1; logs=%+v", len(logs), logs)
	}
	if got := logs[0].ThinkingEffort; got != "high" {
		t.Fatalf("thinking_effort=%q, want high", got)
	}
}

/**
 * @brief 验证请求改写指定强制思考模型时，流式聊天日志反映实际发送的模式。
 * @param t 测试上下文。
 */
func TestHandleChannelChatThinkingOffWithModelOverride(t *testing.T) {
	for _, tc := range []struct{ target, effort, logged string }{
		{"kimi-k3", "low", "low"},
		{"kimi-k2.7-code", "", "enabled"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := readTestUpstreamRequestBody(r)
				if err != nil {
					t.Error(err)
					return
				}
				wire := gjson.ParseBytes(body)
				if wire.Get("model").Str != tc.target || wire.Get("reasoning_effort").Str != tc.effort ||
					wire.Get("enable_thinking").Exists() || wire.Get("thinking").Exists() {
					t.Errorf("unexpected Chat request: %s", body)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"ok"}}]}`+"\n\ndata: [DONE]\n\n")
			}))
			srv := newInMemoryServer(t)
			srv.client = upstream.Client()
			created, err := srv.store.CreateConfig(t.Context(), &model.Config{
				Name: "chat-thinking", URLs: model.ChannelURLs{{URL: upstream.URL}}, Enabled: true,
				ModelEntries: []model.ModelEntry{{Model: "qwen-plus(none)"}},
				CustomRequestRules: &model.CustomRequestRules{Body: []model.CustomBodyRule{
					{Action: model.RuleActionOverride, Path: "model", Value: json.RawMessage(strconv.Quote(tc.target))},
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := srv.store.CreateAPIKeysBatch(t.Context(), []*model.APIKey{{ChannelID: created.ID, APIKey: "sk-test"}}); err != nil {
				t.Fatal(err)
			}
			channelID := strconv.FormatInt(created.ID, 10)
			req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
				"model": "qwen-plus(none)", "client_protocol": "openai", "stream": true, "thinking_effort": "high",
				"messages": []map[string]string{{"role": "user", "content": "hi"}},
			})
			c, response := newTestContext(t, req)
			c.Params = gin.Params{{Key: "id", Value: channelID}}
			srv.HandleChannelChat(c)
			logs, err := srv.store.ListLogsRange(t.Context(), time.Now().Add(-time.Minute), time.Now().Add(time.Second), 10, 0,
				&model.LogFilter{LogSource: model.LogSourceDetection})
			if err != nil || len(logs) != 1 || logs[0].ThinkingEffort != tc.logged {
				t.Fatalf("want logged effort %s, logs=%+v err=%v response=%s", tc.logged, logs, err, response.Body)
			}
		})
	}
}

func TestHandleChannelChatStreamsUpstreamDeltaThroughZstdMiddleware(t *testing.T) {
	releaseSecond := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseSecond) })
	}
	defer release()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"first"}}]}`+"\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-releaseSecond
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":" second"}}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:         "chat-handler-zstd-stream",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	router := gin.New()
	admin := router.Group("/admin", ZstdMiddleware())
	admin.POST("/channels/:id/chat", srv.HandleChannelChat)
	app := httptest.NewServer(router)
	defer app.Close()

	payload, err := sonic.Marshal(map[string]any{
		"model":           "gpt-4o-mini",
		"client_protocol": "openai",
		"stream":          true,
		"messages": []map[string]string{
			{"role": "user", "content": "hi"},
		},
	})
	if err != nil {
		t.Fatalf("marshal request failed: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, app.URL+"/admin/channels/"+fmt.Sprintf("%d", created.ID)+"/chat", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("NewRequest failed: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "zstd")

	resp, err := app.Client().Do(req)
	if err != nil {
		t.Fatalf("chat request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if got := resp.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding=%q, want empty for chat SSE", got)
	}

	reader := bufio.NewReader(resp.Body)
	first := readSSEBlockAsync(reader)
	select {
	case result := <-first:
		if result.err != nil {
			t.Fatalf("read first SSE block failed: %v", result.err)
		}
		if !strings.Contains(result.block, `"delta":"first"`) {
			t.Fatalf("first SSE block = %q, want first upstream delta", result.block)
		}
	case <-time.After(time.Second):
		t.Fatal("first upstream delta was not forwarded before stream completion")
	}

	second := readSSEBlockAsync(reader)
	select {
	case result := <-second:
		t.Fatalf("received second SSE block before upstream released it: %#v", result)
	case <-time.After(100 * time.Millisecond):
	}

	release()
	select {
	case result := <-second:
		if result.err != nil {
			t.Fatalf("read second SSE block failed: %v", result.err)
		}
		if !strings.Contains(result.block, `"delta":" second"`) {
			t.Fatalf("second SSE block = %q, want second upstream delta", result.block)
		}
	case <-time.After(time.Second):
		t.Fatal("second upstream delta was not forwarded after release")
	}
}

func TestStreamChatWithURLHandlesJSONResponseAsFrontendSSE(t *testing.T) {
	var upstreamBody string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		upstreamBody = string(body)
		if got := r.Header.Get("Accept"); strings.Contains(upstreamBody, `"stream":true`) && got != "text/event-stream" {
			t.Errorf("stream chat request Accept=%q, want text/event-stream", got)
		} else if strings.Contains(upstreamBody, `"stream":false`) && got != "" {
			t.Errorf("non-stream chat request must not ask for SSE, Accept=%q", got)
		}

		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"plain answer"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	defer upstream.Close()

	store, cleanup := testutil.SetupTestStore(t)
	defer cleanup()
	srv := newTestServer(&Server{store: store, client: upstream.Client()})
	cfg := &model.Config{
		ID:           1,
		Name:         "openai-non-stream",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:      true,
	}
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			testReq := &testutil.TestChannelRequest{
				Model:          "gpt-4o-mini",
				ClientProtocol: "openai",
				Stream:         stream,
				Messages: []testutil.ChatMessage{
					{Role: "user", Content: "hi"},
				},
			}

			c, w := newTestContext(t, httptest.NewRequest(http.MethodPost, "/admin/channels/1/chat", nil))
			attempt := srv.streamChatWithURLForProtocol(c, cfg, channelTestKeySelection{apiKey: "sk-test", requestCredential: "sk-test"}, testReq, "openai", "openai", upstream.URL, testReq.Model)
			if !attempt.handled {
				t.Fatal("expected JSON chat response to be handled without URL fallback")
			}

			wantStreamField := fmt.Sprintf(`"stream":%t`, stream)
			if !strings.Contains(upstreamBody, wantStreamField) {
				t.Fatalf("expected upstream request %s, got:\n%s", wantStreamField, upstreamBody)
			}
			body := w.Body.String()
			if !strings.Contains(body, `"delta":"plain answer"`) || !strings.Contains(body, "data: [DONE]") {
				t.Fatalf("expected frontend delta and DONE events, got:\n%s", body)
			}
			if strings.Contains(body, `"error"`) {
				t.Fatalf("JSON success must not be emitted as error, got:\n%s", body)
			}
		})
	}
}

func TestHandleChannelChatWritesErrorWhenAllURLsFailBeforeResponse(t *testing.T) {
	srv := newInMemoryServer(t)
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:         "chat-network-error",
		URLs:         model.ChannelURLs{{URL: "http://missing-chat-upstream.invalid"}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
		"model":           "gpt-4o-mini",
		"client_protocol": "openai",
		"stream":          true,
		"messages": []map[string]string{
			{"role": "user", "content": "hi"},
		},
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelChat(c)

	body := w.Body.String()
	if !strings.Contains(body, `"error"`) {
		t.Fatalf("expected chat error event when upstream request fails, got:\n%s", body)
	}
	if !strings.Contains(body, "网络请求失败") {
		t.Fatalf("expected network failure message, got:\n%s", body)
	}
}

func TestHandleChannelChatPersistsLogOnHTTPError(t *testing.T) {
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"type":"permission_error","message":"forbidden"}}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:         "chat-http-error-log",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	started := time.Now()
	channelID := fmt.Sprintf("%d", created.ID)
	req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
		"model":           "gpt-4o-mini",
		"client_protocol": "openai",
		"stream":          true,
		"messages": []map[string]string{
			{"role": "user", "content": "hi"},
		},
	})
	c, _ := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelChat(c)

	logs, err := srv.store.ListLogsRange(
		ctx,
		started.Add(-time.Second),
		time.Now().Add(time.Second),
		10,
		0,
		&model.LogFilter{LogSource: model.LogSourceDetection},
	)
	if err != nil {
		t.Fatalf("ListLogsRange failed: %v", err)
	}
	if len(logs) != 1 {
		t.Fatalf("len(logs)=%d, want 1", len(logs))
	}
	entry := logs[0]
	if entry.StatusCode != http.StatusForbidden {
		t.Fatalf("status_code=%d, want 403", entry.StatusCode)
	}
	if entry.LogSource != model.LogSourceManualChat {
		t.Fatalf("log_source=%q, want %q", entry.LogSource, model.LogSourceManualChat)
	}
}

/**
 * @brief 验证管理检测和聊天从 Gemini 原生及转换流提取相同的内嵌业务状态。
 * @param t 测试上下文。
 */
func TestAdminGeminiInBandSSEError(t *testing.T) {
	t.Parallel()
	for _, protocolName := range []string{util.ProtocolGemini, util.ProtocolAnthropic} {
		t.Run(protocolName, func(t *testing.T) {
			t.Parallel()
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Retry-After", "999")
				_, _ = io.WriteString(w, "data: [\ndata: {\"response\":{\"error\":{\"code\":14,\"message\":\"model temporarily offline\"}}}\ndata: ]")
			}))
			const modelName = "gemini-3-flash"
			env := setupProxyTestEnv(t, []testChannel{{name: "gemini-admin", upstreamProtocol: "gemini", models: modelName, protocolTransformMode: "local"}}, map[int]string{0: upstream.URL})
			channels, err := env.store.ListConfigs(t.Context())
			if err != nil || len(channels) != 1 {
				t.Fatalf("channels=%v err=%v", channels, err)
			}
			channel := channels[0]
			result := env.server.testChannelAPI(t.Context(), channel, "sk-test", &testutil.TestChannelRequest{
				Model: modelName, ClientProtocol: protocolName, Content: "hello", Stream: true,
			})
			if result["success"] != false || result["status_code"] != http.StatusServiceUnavailable ||
				result["upstream_status_code"] != http.StatusOK || result["error"] != "model temporarily offline" {
				t.Fatalf("detection result=%+v", result)
			}
			if headers, ok := result["response_headers"].(map[string]string); !ok || headers["Retry-After"] != "" {
				t.Fatalf("unexpected detection headers=%+v", headers)
			}
			channelID := strconv.FormatInt(channel.ID, 10)
			req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
				"model": modelName, "client_protocol": protocolName, "stream": true,
				"messages": []map[string]string{{"role": "user", "content": "hello"}},
			})
			c, recorder := newTestContext(t, req)
			c.Params = gin.Params{{Key: "id", Value: channelID}}
			env.server.HandleChannelChat(c)
			errors := 0
			for frame := range strings.SplitSeq(recorder.Body.String(), "\n\n") {
				_, payload := parseSSEEventChunk([]byte(frame))
				if gjson.GetBytes(payload, "error").Str == "model temporarily offline" {
					errors++
				}
			}
			logs, err := env.store.ListLogs(t.Context(), time.Now().Add(-time.Minute), 10, 0, &model.LogFilter{LogSource: model.LogSourceManualChat})
			if recorder.Code != http.StatusOK || errors != 1 || err != nil || len(logs) != 1 || logs[0].StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("chat status=%d body=%s logs=%+v err=%v", recorder.Code, recorder.Body, logs, err)
			}
		})
	}
}

func TestHandleChannelChatDoesNotFallbackAfterModelScopedHTTPError(t *testing.T) {
	failCalls := 0
	failUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failCalls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":{"type":"server_error","message":"bad gateway"}}`)
	}))
	defer failUpstream.Close()

	okCalls := 0
	okUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		okCalls++
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"fallback answer"}}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer okUpstream.Close()

	srv := newInMemoryServer(t)
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:         "chat-http-fallback",
		URLs:         channelURLsForTest(failUpstream.URL, okUpstream.URL),
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}
	srv.urlSelector.RecordLatency(created.ID, failUpstream.URL, 10*time.Millisecond)
	srv.urlSelector.RecordLatency(created.ID, okUpstream.URL, 100*time.Millisecond)
	srv.urlSelector.CooldownURL(created.ID, okUpstream.URL)

	channelID := fmt.Sprintf("%d", created.ID)
	req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
		"model":           "gpt-4o-mini",
		"client_protocol": "openai",
		"stream":          true,
		"messages": []map[string]string{
			{"role": "user", "content": "hi"},
		},
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelChat(c)

	if failCalls != 1 || okCalls != 0 {
		t.Fatalf("expected only the model-scoped failure call, failCalls=%d okCalls=%d", failCalls, okCalls)
	}
	body := w.Body.String()
	if strings.Contains(body, `"delta":"fallback answer"`) {
		t.Fatalf("model-scoped failure must not retry another URL, got:\n%s", body)
	}
	if !strings.Contains(body, `"error"`) {
		t.Fatalf("expected SSE error event, got:\n%s", body)
	}
}

func TestHandleChannelChatAutoFallsBackToChannelProtocolOnMissingEndpoint(t *testing.T) {
	var paths []string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v1/responses" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"endpoint not found"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","status":"completed","model":"test-model","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"fallback answer"}]}],"usage":{"input_tokens":1,"output_tokens":2}}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	ctx := context.Background()
	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name: "chat-auto", URLs: model.ChannelURLs{{URL: upstream.URL}}, ProtocolTransformMode: model.ProtocolTransformModeAuto,
		ModelEntries: []model.ModelEntry{{Model: "test-model"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
		"model": "test-model", "client_protocol": "anthropic", "stream": false,
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelChat(c)

	if !slices.Equal(paths, []string{"/v1/messages", "/v1/chat/completions", "/v1/responses"}) {
		t.Fatalf("paths=%v, want Anthropic, OpenAI, then Codex", paths)
	}
	if !strings.Contains(w.Body.String(), `"delta":"fallback answer"`) || !strings.Contains(w.Body.String(), "data: [DONE]") {
		t.Fatalf("unexpected frontend SSE: %s", w.Body.String())
	}
}

func TestHandleChannelChatDisablesServerWriteTimeoutForDelayedStreamBody(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		time.Sleep(80 * time.Millisecond)
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"after wait"}}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:                  "chat-write-timeout",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	router := gin.New()
	router.POST("/admin/channels/:id/chat", srv.HandleChannelChat)
	app := httptest.NewUnstartedServer(router)
	app.Config.WriteTimeout = 30 * time.Millisecond
	app.Start()
	defer app.Close()

	payload, err := sonic.Marshal(map[string]any{
		"model":           "gpt-4o-mini",
		"client_protocol": "openai",
		"stream":          true,
		"messages": []map[string]string{
			{"role": "user", "content": "hi"},
		},
	})
	if err != nil {
		t.Fatalf("marshal request failed: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, app.URL+"/admin/channels/"+fmt.Sprintf("%d", created.ID)+"/chat", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("NewRequest failed: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := app.Client()
	client.Timeout = 2 * time.Second
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("chat request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read chat response failed: %v", err)
	}
	if !strings.Contains(string(body), `"delta":"after wait"`) {
		t.Fatalf("expected delayed stream body to survive WriteTimeout, got:\n%s", string(body))
	}
}

func TestStreamChatWithURLKeepsFirstContentTimeoutUntilValidSSEEvent(t *testing.T) {
	releaseBody := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseBody) })
	}
	defer release()

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-releaseBody
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"too late"}}]}`+"\n\n")
	}))
	defer upstream.Close()

	srv := newTestServer(&Server{client: upstream.Client(), firstByteTimeout: 25 * time.Millisecond})
	cfg := &model.Config{
		ID:           77,
		Name:         "chat-first-content-timeout",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:      true,
	}
	testReq := &testutil.TestChannelRequest{
		Model:          "gpt-4o-mini",
		ClientProtocol: "openai",
		Stream:         true,
		Messages: []testutil.ChatMessage{
			{Role: "user", Content: "hi"},
		},
	}

	reqCtx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	c, w := newTestContext(t, httptest.NewRequest(http.MethodPost, "/admin/channels/77/chat", nil).WithContext(reqCtx))

	done := make(chan chatURLAttemptResult, 1)
	go func() {
		done <- srv.streamChatWithURLForProtocol(c, cfg, channelTestKeySelection{apiKey: "sk-test", requestCredential: "sk-test"}, testReq, "openai", "openai", upstream.URL, testReq.Model)
	}()

	select {
	case attempt := <-done:
		if !attempt.handled {
			t.Fatal("expected timeout to be handled as final chat error")
		}
	case <-time.After(120 * time.Millisecond):
		t.Fatal("streamChatWithURL did not stop at first content timeout")
	}

	body := w.Body.String()
	if !strings.Contains(body, `"error"`) {
		t.Fatalf("expected first content timeout error event, got:\n%s", body)
	}
}

func TestStreamChatWithURLDoesNotTreatDoneEventAsFirstContent(t *testing.T) {
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer upstream.Close()

	srv := newTestServer(&Server{client: upstream.Client()})
	cfg := &model.Config{
		ID:           78,
		Name:         "chat-done-is-not-content",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:      true,
	}
	testReq := &testutil.TestChannelRequest{
		Model:          "gpt-4o-mini",
		ClientProtocol: "openai",
		Stream:         true,
		Messages: []testutil.ChatMessage{
			{Role: "user", Content: "hi"},
		},
	}

	c, w := newTestContext(t, httptest.NewRequest(http.MethodPost, "/admin/channels/78/chat", nil))
	attempt := srv.streamChatWithURLForProtocol(c, cfg, channelTestKeySelection{apiKey: "sk-test", requestCredential: "sk-test"}, testReq, "openai", "openai", upstream.URL, testReq.Model)
	if !attempt.handled {
		t.Fatal("expected stream attempt to be handled")
	}
	body := w.Body.String()
	if !strings.Contains(body, `"duration_ms"`) {
		t.Fatalf("expected summary duration, got:\n%s", body)
	}
	if strings.Contains(body, `"first_byte_ms"`) {
		t.Fatalf("DONE control event must not produce first_byte_ms, got:\n%s", body)
	}
}

func TestHandleChannelChatDoesNotWriteSyntheticOneMillisecondURLLatency(t *testing.T) {
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"ok"}}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer upstream.Close()

	unusedUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("unused upstream should not be called")
	}))
	defer unusedUpstream.Close()

	srv := newInMemoryServer(t)
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:                  "chat-selector-latency",
		URLs:                  channelURLsForTest(upstream.URL, unusedUpstream.URL),
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}
	srv.urlSelector.RecordLatency(created.ID, upstream.URL, 80*time.Millisecond)
	srv.urlSelector.RecordLatency(created.ID, unusedUpstream.URL, 800*time.Millisecond)
	srv.urlSelector.CooldownURL(created.ID, unusedUpstream.URL)

	channelID := fmt.Sprintf("%d", created.ID)
	req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
		"model":           "gpt-4o-mini",
		"client_protocol": "openai",
		"stream":          true,
		"messages": []map[string]string{
			{"role": "user", "content": "hi"},
		},
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelChat(c)

	if !strings.Contains(w.Body.String(), `"delta":"ok"`) {
		t.Fatalf("expected successful chat response, got:\n%s", w.Body.String())
	}
	stats := srv.urlSelector.GetURLStats(created.ID, []string{upstream.URL})
	if len(stats) != 1 {
		t.Fatalf("expected one URL stat, got %d", len(stats))
	}
	if stats[0].LatencyMs < 70 {
		t.Fatalf("chat handler must not overwrite URL latency with synthetic 1ms, got %.3fms", stats[0].LatencyMs)
	}
}

func TestChatRequestErrorResultClassifiesLimitAndNetworkFailures(t *testing.T) {
	start := time.Now()
	req := &testutil.TestChannelRequest{Stream: true}
	timeout := &channelTestTimeout{}

	tests := []struct {
		name        string
		err         error
		wantStatus  int
		wantMessage string
		wantKey     string
	}{
		{
			name:        "network",
			err:         errors.New("dial tcp refused"),
			wantStatus:  0,
			wantMessage: "网络请求失败",
		},
		{
			name:        "rpm",
			err:         ErrChannelRPMExceeded,
			wantStatus:  http.StatusTooManyRequests,
			wantMessage: "渠道已达到RPM限制",
			wantKey:     "rpm_limited",
		},
		{
			name:        "concurrency",
			err:         &channelConcurrencyExceededError{active: 1, limit: 1},
			wantStatus:  http.StatusTooManyRequests,
			wantMessage: "渠道已达到并发限制",
			wantKey:     "concurrency_limited",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := chatRequestErrorResult(start, req, timeout, tt.err)
			if tt.wantStatus > 0 {
				if statusCode, _ := getResultInt(result["status_code"]); statusCode != tt.wantStatus {
					t.Fatalf("status_code=%d, want %d, result=%+v", statusCode, tt.wantStatus, result)
				}
			} else if _, ok := result["status_code"]; ok {
				t.Fatalf("network error should not invent status_code, result=%+v", result)
			}
			if errMsg, _ := result["error"].(string); !strings.Contains(errMsg, tt.wantMessage) {
				t.Fatalf("error=%q, want containing %q", errMsg, tt.wantMessage)
			}
			if tt.wantKey != "" {
				if got, _ := result[tt.wantKey].(bool); !got {
					t.Fatalf("expected %s=true, result=%+v", tt.wantKey, result)
				}
			}
		})
	}

	timeout.firstStreamContentTimedOut.Store(true)
	result := chatRequestErrorResult(start, req, timeout, context.Canceled)
	if statusCode, _ := getResultInt(result["status_code"]); statusCode != util.StatusFirstByteTimeout {
		t.Fatalf("status_code=%d, want %d, result=%+v", statusCode, util.StatusFirstByteTimeout, result)
	}

	timeout.firstStreamContentTimedOut.Store(false)
	timeout.streamTimedOut.Store(true)
	result = chatRequestErrorResult(start, req, timeout, context.Canceled)
	if statusCode, _ := getResultInt(result["status_code"]); statusCode != util.StatusStreamIncomplete {
		t.Fatalf("status_code=%d, want %d, result=%+v", statusCode, util.StatusStreamIncomplete, result)
	}
}

func TestHandleChannelChatDisabledModel(t *testing.T) {
	for _, tc := range []struct {
		name, requested, redirect string
		stream, rejected          bool
	}{
		{name: "non-stream", requested: "disabled-model"},
		{name: "stream", requested: "disabled-model", stream: true},
		{name: "suffix-and-redirect", requested: "disabled-model(high)", redirect: "gpt-4o-mini"},
		{name: "unconfigured", requested: "missing-model", rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotModel string
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload struct {
					Model string `json:"model"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("decode upstream request: %v", err)
				}
				gotModel = payload.Model
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
				} else {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
				}
			}))
			defer upstream.Close()
			srv := newInMemoryServer(t)
			srv.client = upstream.Client()
			srv.modelFuzzyMatch = true
			ctx := context.Background()
			created, err := srv.store.CreateConfig(ctx, &model.Config{
				Name: "disabled-chat", URLs: model.ChannelURLs{{URL: upstream.URL}}, Enabled: true,
				ModelEntries: []model.ModelEntry{
					{Model: "disabled-model", Disabled: true, RedirectModel: tc.redirect},
					{Model: "disabled-model-backup"},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test"}}); err != nil {
				t.Fatal(err)
			}
			channelID := fmt.Sprint(created.ID)
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
				"model": tc.requested, "client_protocol": "openai", "content": "hi", "stream": tc.stream,
			}))
			c.Params = gin.Params{{Key: "id", Value: channelID}}
			srv.HandleChannelChat(c)
			var answer, chatError string
			scanner := bufio.NewScanner(w.Body)
			for scanner.Scan() {
				data, ok := strings.CutPrefix(scanner.Text(), "data: ")
				if !ok || data == "[DONE]" {
					continue
				}
				var event struct {
					Delta string `json:"delta"`
					Error string `json:"error"`
				}
				if err := json.Unmarshal([]byte(data), &event); err != nil {
					t.Fatal(err)
				}
				answer += event.Delta
				chatError += event.Error
			}
			if err := scanner.Err(); err != nil {
				t.Fatal(err)
			}
			if tc.rejected {
				if chatError != "模型 "+tc.requested+" 不在此渠道的支持列表中" || gotModel != "" {
					t.Fatalf("unconfigured model: error=%q upstream model=%q", chatError, gotModel)
				}
			} else {
				wantModel := "disabled-model"
				if tc.redirect != "" {
					wantModel = tc.redirect
				}
				if answer != "ok" || chatError != "" || gotModel != wantModel {
					t.Fatalf("answer=%q error=%q upstream model=%q, want %q", answer, chatError, gotModel, wantModel)
				}
			}
			persisted, err := srv.store.GetConfig(ctx, created.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !persisted.ModelEntries[0].Disabled || persisted.SupportsModel("disabled-model") {
				t.Fatal("chat must preserve disabled state and exclude the model from normal routing")
			}
		})
	}
}

func TestHandleChannelChatRespectsNonStreamFlag(t *testing.T) {
	var upstreamBody string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		upstreamBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"handler answer"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:                  "chat-handler-non-stream",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
		"model":           "gpt-4o-mini",
		"client_protocol": "openai",
		"stream":          false,
		"messages": []map[string]string{
			{"role": "user", "content": "hi"},
		},
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelChat(c)

	if !strings.Contains(upstreamBody, `"stream":false`) {
		t.Fatalf("handler must preserve stream=false, upstream body:\n%s", upstreamBody)
	}
	body := w.Body.String()
	if !strings.Contains(body, `"delta":"handler answer"`) {
		t.Fatalf("expected frontend delta event, got:\n%s", body)
	}
}

func TestHandleChannelChatPreservesCodexMessages(t *testing.T) {
	var upstreamBody []byte
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			http.NotFound(w, r)
			return
		}
		upstreamBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "\xef\xbb\xbf : ping\n"+
			"event: response.output_text.delta\n"+
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"real answer\"}\n"+
			"event: response.completed\n"+
			"data: {\"type\":\"response.completed\"}\n\n")
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:         "chat-handler-codex",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-5.5"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
		"model":           "gpt-5.5",
		"client_protocol": "codex",
		"stream":          true,
		"messages": []map[string]string{
			{"role": "user", "content": "macbook m5有几款"},
			{"role": "assistant", "content": "Test received. How can I help?"},
			{"role": "user", "content": "联网搜索一下"},
		},
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelChat(c)

	var payload map[string]any
	if err := sonic.Unmarshal(upstreamBody, &payload); err != nil {
		t.Fatalf("unmarshal upstream body failed: %v; body=%s", err, upstreamBody)
	}
	input, ok := payload["input"].([]any)
	if !ok || len(input) != 3 {
		t.Fatalf("codex chat input length = %d, want 3; body=%s", len(input), upstreamBody)
	}
	bodyText := string(upstreamBody)
	for _, want := range []string{
		`"text":"macbook m5有几款"`,
		`"type":"output_text"`,
		`"text":"Test received. How can I help?"`,
		`"text":"联网搜索一下"`,
	} {
		if !strings.Contains(bodyText, want) {
			t.Fatalf("codex upstream body missing %s:\n%s", want, bodyText)
		}
	}
	if strings.Contains(bodyText, `"text":"test"`) {
		t.Fatalf("codex chat must not fall back to default test prompt:\n%s", bodyText)
	}
	if got := w.Body.String(); !strings.Contains(got, `"delta":"real answer"`) || !strings.Contains(got, "data: [DONE]") {
		t.Fatalf("expected frontend SSE answer and DONE, got:\n%s", got)
	}
}

func TestHandleChannelChat_CodexOAuthWithoutAPIKeyOrSSEContentType(t *testing.T) {
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer at-admin-test" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("ChatGPT-Account-ID"); got != "account-admin-test" {
			t.Errorf("ChatGPT-Account-ID = %q", got)
		}
		if r.Header.Get("X-Api-Key") != "" || r.Header.Get("Originator") != "codex-tui" ||
			r.Header.Get("Session-Id") == "" {
			t.Errorf("incomplete Codex OAuth stream headers: %v", r.Header)
		}
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"status\":\"in_progress\"}}\n\n")
		_, _ = io.WriteString(w, "event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"status\":\"in_progress\"}}\n\n")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"oauth answer\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	}))

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	created := createCodexOAuthChannelForAdminTest(t, srv, upstream.URL+"/backend-api/codex/responses")
	channelID := fmt.Sprintf("%d", created.ID)
	req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
		"model":           "gpt-5.6-sol",
		"client_protocol": "codex",
		"stream":          true,
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelChat(c)

	if got := w.Body.String(); !strings.Contains(got, `"delta":"oauth answer"`) || !strings.Contains(got, "data: [DONE]") || strings.Contains(got, `"error"`) {
		t.Fatalf("Codex OAuth chat failed: %s", got)
	}
}

/**
 * @brief 验证流式聊天在自定义上游遇到容量错误时切换到已配置的备用地址。
 * @param t 测试上下文。
 */
func TestHandleChannelChat_AntigravityCapacityUsesCustomFallback(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var baseURLs []string
	var requestTimes []time.Time
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		baseURL := req.URL.Scheme + "://" + req.URL.Host
		mu.Lock()
		baseURLs = append(baseURLs, baseURL)
		requestTimes = append(requestTimes, time.Now())
		mu.Unlock()

		status := http.StatusOK
		contentType := "text/event-stream"
		body := `data: {"response":{"responseId":"gravity-chat","candidates":[{"content":{"role":"model","parts":[{"text":"fallback chat answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":3,"totalTokenCount":5},"modelVersion":"gemini-3-flash"}}` + "\n\n"
		switch baseURL {
		case antigravityAdminPrimaryURL:
			status = http.StatusServiceUnavailable
			contentType = "application/json"
			body = antigravityCapacityBodyForAdminTest
		case antigravityAdminFallbackURL:
		default:
			t.Fatalf("unexpected Antigravity fallback URL: %s", baseURL)
		}
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{contentType}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}

	srv := newInMemoryServer(t)
	srv.antigravityClient = client
	created := createAntigravityOAuthChannelForAdminTest(t, srv, antigravityAdminPrimaryURL, antigravityAdminFallbackURL)
	started := time.Now()
	channelID := fmt.Sprintf("%d", created.ID)
	req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
		"model": "gemini-3-flash", "client_protocol": "gemini", "stream": true,
		"messages": []map[string]string{{"role": "user", "content": "hello"}},
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: channelID}}
	srv.HandleChannelChat(c)

	body := w.Body.String()
	if !strings.Contains(body, `"delta":"fallback chat answer"`) || strings.Contains(body, `"error"`) {
		t.Fatalf("unexpected chat SSE: %s", body)
	}
	mu.Lock()
	gotURLs := append([]string(nil), baseURLs...)
	gotTimes := append([]time.Time(nil), requestTimes...)
	mu.Unlock()
	wantURLs := []string{antigravityAdminPrimaryURL, antigravityAdminFallbackURL}
	if !slices.Equal(gotURLs, wantURLs) {
		t.Fatalf("Antigravity chat URLs=%v, want %v", gotURLs, wantURLs)
	}
	for i := 1; i < len(gotTimes); i++ {
		if delay := gotTimes[i].Sub(gotTimes[i-1]); delay < antigravityBaseURLFallbackDelay {
			t.Fatalf("fallback delay[%d]=%v, want >= %v", i, delay, antigravityBaseURLFallbackDelay)
		}
	}

	logs, err := srv.store.ListLogsRange(
		context.Background(), started.Add(-time.Second), time.Now().Add(time.Second), 10, 0,
		&model.LogFilter{LogSource: model.LogSourceDetection},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 || logs[0].LogSource != model.LogSourceManualChat || logs[0].StatusCode != http.StatusOK {
		t.Fatalf("manual chat logs=%+v", logs)
	}
	cooldowns, err := srv.store.GetAllModelCooldowns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if until := cooldowns[created.ID]["gemini-3-flash"]; until.After(time.Now()) {
		t.Fatalf("successful fallback must clear model cooldown, until=%v", until)
	}
}

/**
 * @brief 验证在自定义地址切换前取消聊天时保留模型冷却。
 * @param t 测试上下文。
 */
func TestHandleChannelChat_AntigravityCapacityCancellationKeepsModelCooldown(t *testing.T) {
	var calls atomic.Int32
	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) != 1 {
			t.Fatalf("unexpected request after cancellation: %s", req.URL)
		}
		time.AfterFunc(20*time.Millisecond, cancel)
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(antigravityCapacityBodyForAdminTest)),
			Request:    req,
		}, nil
	})}

	srv := newInMemoryServer(t)
	srv.antigravityClient = client
	created := createAntigravityOAuthChannelForAdminTest(t, srv, antigravityAdminPrimaryURL, antigravityAdminFallbackURL)
	channelID := fmt.Sprintf("%d", created.ID)
	req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
		"model": "gemini-3-flash", "client_protocol": "gemini", "stream": true, "content": "hello",
	}).WithContext(reqCtx)
	c, _ := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: channelID}}
	srv.HandleChannelChat(c)

	if got := calls.Load(); got != 1 {
		t.Fatalf("calls=%d, want 1", got)
	}
	cooldowns, err := srv.store.GetAllModelCooldowns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	remaining := time.Until(cooldowns[created.ID]["gemini-3-flash"])
	if remaining < util.ServerErrorInitialCooldown-10*time.Second || remaining > util.ServerErrorInitialCooldown+2*time.Second {
		t.Fatalf("capacity cooldown remaining=%v, want about %v", remaining, util.ServerErrorInitialCooldown)
	}
}

/**
 * @brief 验证自定义备用地址返回业务失败时保留模型冷却。
 * @param t 测试上下文。
 */
func TestHandleChannelChat_AntigravityFallbackBusinessFailureKeepsModelCooldown(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var baseURLs []string
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		baseURL := req.URL.Scheme + "://" + req.URL.Host
		mu.Lock()
		baseURLs = append(baseURLs, baseURL)
		mu.Unlock()

		status := http.StatusServiceUnavailable
		body := antigravityCapacityBodyForAdminTest
		switch baseURL {
		case antigravityAdminPrimaryURL:
		case antigravityAdminFallbackURL:
			status = http.StatusOK
			body = `{"error":{"message":"upstream overloaded"}}`
		default:
			t.Fatalf("unexpected Antigravity fallback URL: %s", baseURL)
		}
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}

	srv := newInMemoryServer(t)
	srv.antigravityClient = client
	created := createAntigravityOAuthChannelForAdminTest(t, srv, antigravityAdminPrimaryURL, antigravityAdminFallbackURL)
	channelID := fmt.Sprintf("%d", created.ID)
	req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
		"model": "gemini-3-flash", "client_protocol": "gemini", "stream": false, "content": "hello",
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: channelID}}
	srv.HandleChannelChat(c)

	if body := w.Body.String(); !strings.Contains(body, `"error"`) || strings.Contains(body, `"delta"`) {
		t.Fatalf("business failure must remain a chat error: %s", body)
	}
	mu.Lock()
	gotURLs := append([]string(nil), baseURLs...)
	mu.Unlock()
	wantURLs := []string{antigravityAdminPrimaryURL, antigravityAdminFallbackURL}
	if !slices.Equal(gotURLs, wantURLs) {
		t.Fatalf("Antigravity chat URLs=%v, want %v", gotURLs, wantURLs)
	}
	cooldowns, err := srv.store.GetAllModelCooldowns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	remaining := time.Until(cooldowns[created.ID]["gemini-3-flash"])
	if remaining < util.ServerErrorInitialCooldown-10*time.Second || remaining > util.ServerErrorInitialCooldown+2*time.Second {
		t.Fatalf("capacity cooldown remaining=%v, want about %v", remaining, util.ServerErrorInitialCooldown)
	}
}

func TestHandleChannelChat_XAIOAuthWithoutAPIKeyUsesProviderWire(t *testing.T) {
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("upstream path = %q, want /v1/responses", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer at-xai-admin" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("X-XAI-Token-Auth"); got != "xai-grok-cli" {
			t.Errorf("X-XAI-Token-Auth = %q", got)
		}
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"status\":\"in_progress\"}}\n\n")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"xai chat answer\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	}))

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	created := createXAIOAuthChannelForAdminTest(t, srv, upstream.URL+"/v1")
	channelID := fmt.Sprintf("%d", created.ID)
	req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
		"model": "grok-4.5", "client_protocol": "codex", "stream": true, "content": "hello",
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelChat(c)

	if got := w.Body.String(); !strings.Contains(got, `"delta":"xai chat answer"`) ||
		!strings.Contains(got, "data: [DONE]") || strings.Contains(got, `"error"`) {
		t.Fatalf("xAI OAuth chat failed: %s", got)
	}
}

/**
 * @brief 验证渠道对话转换为 Codex 请求时保留认证、工具，并按模型能力处理关闭思考。
 * @param t 测试上下文
 */
func TestHandleChannelChat_CodexOAuthTransformsOpenAIClientProtocol(t *testing.T) {
	var upstreamBody []byte
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/backend-api/codex/responses" {
			t.Errorf("upstream path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer at-admin-test" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("ChatGPT-Account-ID"); got != "account-admin-test" {
			t.Errorf("ChatGPT-Account-ID = %q", got)
		}
		upstreamBody, _ = io.ReadAll(r.Body)
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"status\":\"in_progress\"}}\n")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"openai to codex answer\"}\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	}))

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	created := createCodexOAuthChannelForAdminTest(t, srv, upstream.URL+"/backend-api/codex/responses")
	updated := created.Clone()
	updated.ProtocolTransformMode = model.ProtocolTransformModeLocal
	created, err := srv.store.UpdateConfig(context.Background(), created.ID, updated)
	if err != nil {
		t.Fatalf("enable local protocol transform: %v", err)
	}
	channelID := fmt.Sprintf("%d", created.ID)
	req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
		"model":           "gpt-5.6-sol",
		"client_protocol": "openai",
		"stream":          true,
		"thinking_effort": "none",
		"builtin_search":  true,
		"messages": []map[string]string{
			{"role": "user", "content": "which header carries the API key?"},
		},
	})
	c, response := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelChat(c)

	if len(upstreamBody) == 0 {
		t.Fatalf("OpenAI client request did not reach Codex upstream: %s", response.Body.String())
	}
	var payload map[string]any
	if err := sonic.Unmarshal(upstreamBody, &payload); err != nil {
		t.Fatalf("decode Codex upstream body: %v; body=%s", err, upstreamBody)
	}
	if _, exists := payload["messages"]; exists {
		t.Fatalf("OpenAI messages leaked to Codex upstream: %s", upstreamBody)
	}
	if input, ok := payload["input"].([]any); !ok || len(input) != 1 {
		t.Fatalf("Codex input = %#v; body=%s", payload["input"], upstreamBody)
	}
	if stream, ok := payload["stream"].(bool); !ok || !stream {
		t.Fatalf("Codex stream = %#v; body=%s", payload["stream"], upstreamBody)
	}
	if store, ok := payload["store"].(bool); !ok || store {
		t.Fatalf("Codex store = %#v; body=%s", payload["store"], upstreamBody)
	}
	reasoning, ok := payload["reasoning"].(map[string]any)
	if !ok || len(reasoning) != 1 || reasoning["effort"] != "low" {
		t.Fatalf(`Codex reasoning = %#v, want {"effort":"low"} for gpt-5.6-sol; body=%s`, payload["reasoning"], upstreamBody)
	}
	if include, ok := payload["include"].([]any); !ok || len(include) != 1 || include[0] != "reasoning.encrypted_content" {
		t.Fatalf(`Codex include = %#v, want ["reasoning.encrypted_content"]; body=%s`, payload["include"], upstreamBody)
	}
	textConfig, _ := payload["text"].(map[string]any)
	if got, _ := textConfig["verbosity"].(string); got != "medium" {
		t.Fatalf("Codex text.verbosity = %q, want medium; body=%s", got, upstreamBody)
	}
	if got, _ := payload["prompt_cache_key"].(string); got == "" {
		t.Fatalf("Codex prompt_cache_key is missing; body=%s", upstreamBody)
	}
	if got, _ := payload["tool_choice"].(string); got != "auto" {
		t.Fatalf("Codex tool_choice = %q, want auto; body=%s", got, upstreamBody)
	}
	clientMetadata, _ := payload["client_metadata"].(map[string]any)
	if got, _ := clientMetadata["x-codex-installation-id"].(string); got == "" {
		t.Fatalf("Codex installation id is missing; body=%s", upstreamBody)
	}
	tools, _ := payload["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("Codex tools = %#v; want web_search; body=%s", tools, upstreamBody)
	}
	tool, _ := tools[0].(map[string]any)
	if tool["type"] != "web_search" {
		t.Fatalf("Codex tool = %#v; want web_search; body=%s", tool, upstreamBody)
	}
	got := response.Body.String()
	if !strings.Contains(got, `"delta":"openai to codex answer"`) || !strings.Contains(got, "data: [DONE]") || strings.Contains(got, `"error"`) {
		t.Fatalf("OpenAI to Codex chat response failed: %s", got)
	}
}

func TestHandleChannelChat_CodexOAuthKeepsConversationCacheIdentity(t *testing.T) {
	type capturedRequest struct {
		body      []byte
		sessionID string
	}
	var captured []capturedRequest
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream body: %v", err)
		}
		captured = append(captured, capturedRequest{
			body:      body,
			sessionID: r.Header.Get("Session-Id"),
		})
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"status\":\"in_progress\"}}\n\n")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"answer\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	}))

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	created := createCodexOAuthChannelForAdminTest(t, srv, upstream.URL+"/backend-api/codex/responses")
	updated := created.Clone()
	updated.ProtocolTransformMode = model.ProtocolTransformModeLocal
	created, err := srv.store.UpdateConfig(context.Background(), created.ID, updated)
	if err != nil {
		t.Fatalf("enable local protocol transform: %v", err)
	}
	channelID := fmt.Sprintf("%d", created.ID)

	send := func(sessionID string, messages []map[string]string) {
		t.Helper()
		req := newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/chat", map[string]any{
			"model":           "gpt-5.6-sol",
			"client_protocol": "openai",
			"stream":          true,
			"session_id":      sessionID,
			"messages":        messages,
		})
		c, response := newTestContext(t, req)
		c.Params = gin.Params{{Key: "id", Value: channelID}}
		srv.HandleChannelChat(c)
		if got := response.Body.String(); !strings.Contains(got, `"delta":"answer"`) || strings.Contains(got, `"error"`) {
			t.Fatalf("chat response failed: %s", got)
		}
	}

	send("browser-conversation", []map[string]string{
		{"role": "user", "content": "first question"},
	})
	send("browser-conversation", []map[string]string{
		{"role": "user", "content": "first question"},
		{"role": "assistant", "content": "first answer"},
		{"role": "user", "content": "second question"},
	})
	send("different-conversation", []map[string]string{
		{"role": "user", "content": "first question"},
	})

	if len(captured) != 3 {
		t.Fatalf("captured requests = %d, want 3", len(captured))
	}
	firstKey := gjson.GetBytes(captured[0].body, "prompt_cache_key").String()
	secondKey := gjson.GetBytes(captured[1].body, "prompt_cache_key").String()
	thirdKey := gjson.GetBytes(captured[2].body, "prompt_cache_key").String()
	if firstKey == "" || firstKey != secondKey {
		t.Fatalf("same conversation prompt_cache_key = %q, %q", firstKey, secondKey)
	}
	if thirdKey == "" || thirdKey == firstKey {
		t.Fatalf("different conversation prompt_cache_key = %q, want different from %q", thirdKey, firstKey)
	}
	if captured[0].sessionID == "" || captured[0].sessionID != captured[1].sessionID {
		t.Fatalf("same conversation headers changed: first=%+v second=%+v", captured[0], captured[1])
	}
	if captured[2].sessionID == captured[0].sessionID {
		t.Fatalf("different conversation reused headers: first=%+v third=%+v", captured[0], captured[2])
	}
	firstInstallationID := gjson.GetBytes(captured[0].body, "client_metadata.x-codex-installation-id").String()
	secondInstallationID := gjson.GetBytes(captured[1].body, "client_metadata.x-codex-installation-id").String()
	thirdInstallationID := gjson.GetBytes(captured[2].body, "client_metadata.x-codex-installation-id").String()
	if firstInstallationID == "" || firstInstallationID != secondInstallationID {
		t.Fatalf("same conversation installation id = %q, %q", firstInstallationID, secondInstallationID)
	}
	if thirdInstallationID == "" || thirdInstallationID == firstInstallationID {
		t.Fatalf("different conversation installation id = %q, want different from %q", thirdInstallationID, firstInstallationID)
	}
	firstInput := gjson.GetBytes(captured[0].body, "input.0").Raw
	secondInput := gjson.GetBytes(captured[1].body, "input.0").Raw
	if firstInput == "" || firstInput != secondInput {
		t.Fatalf("existing message JSON prefix changed:\nfirst:  %s\nsecond: %s", firstInput, secondInput)
	}
}

func TestTestChannelAPI_OpenCodeFreeNonStreamPreservesToolsAndUsage(t *testing.T) {
	protocols := []struct {
		name, path, stream, toolPath, argumentsPath string
	}{
		{
			name: "openai", path: "/v1/chat/completions",
			stream: "data: " + `{"id":"chat-test","object":"chat.completion.chunk","model":"big-pickle","choices":[{"index":0,"delta":{"role":"assistant","content":"answer"}}]}` + "\n\n" +
				"data: " + `{"id":"chat-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-weather","type":"function","function":{"name":"weather","arguments":"{\"city\":"}}]}}]}` + "\n\n" +
				"data: " + `{"id":"chat-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" +
				"data: " + `{"id":"chat-test","choices":[],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}` + "\n\ndata: [DONE]\n\n",
			toolPath: "choices.0.message.tool_calls.0.function.name", argumentsPath: "choices.0.message.tool_calls.0.function.arguments",
		},
		{
			name: "codex", path: "/v1/responses",
			stream:   "event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"resp-test","object":"response","status":"completed","model":"big-pickle","output":[{"id":"msg-test","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"answer","annotations":[]}]},{"id":"fc-weather","type":"function_call","call_id":"call-weather","name":"weather","arguments":"{\"city\":\"Paris\"}","status":"completed"}],"usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}}}` + "\n\n",
			toolPath: "output.1.name", argumentsPath: "output.1.arguments",
		},
		{
			name: "anthropic", path: "/v1/messages",
			stream: "event: message_start\ndata: " + `{"type":"message_start","message":{"id":"msg-test","type":"message","role":"assistant","model":"big-pickle","content":[],"usage":{"input_tokens":11,"output_tokens":0}}}` + "\n\n" +
				"event: content_block_start\ndata: " + `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
				"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"answer"}}` + "\n\n" +
				"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":0}` + "\n\n" +
				"event: content_block_start\ndata: " + `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call-weather","name":"weather","input":{}}}` + "\n\n" +
				"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\":"}}` + "\n\n" +
				"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"Paris\"}"}}` + "\n\n" +
				"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":1}` + "\n\n" +
				"event: message_delta\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"input_tokens":0,"output_tokens":7}}` + "\n\n" +
				"event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n",
			toolPath: "content.1.name", argumentsPath: "content.1.input",
		},
	}
	for _, endpoint := range []string{"https://opencode.ai/zen", "https://opencode.ai/zen/go"} {
		for _, tc := range protocols {
			t.Run(endpoint+"/"+tc.name, func(t *testing.T) {
				requests := 0
				client := &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
					requests++
					if r.URL.String() != endpoint+tc.path {
						t.Errorf("upstream URL=%s, want %s", r.URL, endpoint+tc.path)
					}
					body, err := io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}
					if !gjson.GetBytes(body, "stream").Bool() {
						t.Errorf("OpenCode free request must stream upstream: %s", body)
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(tc.stream)), Request: r}, nil
				})}
				srv := newTestServer(&Server{client: client})
				cfg := &model.Config{
					ID: 1, Name: "OpenCode", AuthType: model.AuthTypeAPIKey, Enabled: true,
					URLs:         model.ChannelURLs{{URL: endpoint, Protocols: []string{tc.name}}},
					ModelEntries: []model.ModelEntry{{Model: "big-pickle"}},
				}
				result := srv.testChannelAPI(context.Background(), cfg, "personal-key", &testutil.TestChannelRequest{
					Model: "big-pickle", ClientProtocol: tc.name, Content: "hello", Stream: false,
				})
				if result["success"] != true || result["is_streaming"] != false || result["response_text"] != "answer" || requests != 1 {
					t.Fatalf("non-stream test result=%#v, requests=%d", result, requests)
				}
				body, err := json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				if gjson.GetBytes(body, "usage.input_tokens").Int() != 11 || gjson.GetBytes(body, "usage.output_tokens").Int() != 7 {
					t.Fatalf("aggregated usage=%s", gjson.GetBytes(body, "usage"))
				}
				if gjson.GetBytes(body, "api_response."+tc.toolPath).String() != "weather" {
					t.Fatalf("aggregated tool call=%s", gjson.GetBytes(body, "api_response"))
				}
				arguments := gjson.GetBytes(body, "api_response."+tc.argumentsPath)
				if arguments.Type == gjson.String {
					arguments = gjson.Parse(arguments.String())
				}
				if arguments.Get("city").String() != "Paris" {
					t.Fatalf("aggregated tool arguments=%s", arguments)
				}
			})
		}
	}
}

func TestTestChannelAPI_OpenCodeFreeNonStreamClassifiesFailedSSELikeProxy(t *testing.T) {
	for _, upstream := range []protocol.Protocol{protocol.OpenAI, protocol.Codex, protocol.Anthropic} {
		for _, failure := range []string{"truncated", "rate-limit"} {
			t.Run(string(upstream)+"/"+failure, func(t *testing.T) {
				prefix, _ := openCodeFreeToolStreamFixture(upstream)
				wire := prefix
				wantStatus := util.StatusStreamIncomplete
				if failure == "rate-limit" {
					wire += "event: error\ndata: " + `{"type":"error","error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"model quota exceeded"}}` + "\n\n"
					wantStatus = http.StatusTooManyRequests
				}
				client := &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire)), Request: r}, nil
				})}
				srv := newTestServer(&Server{client: client})
				cfg := &model.Config{
					ID: 1, Name: "OpenCode", AuthType: model.AuthTypeAPIKey, Enabled: true,
					URLs:         model.ChannelURLs{{URL: "https://opencode.ai/zen", Protocols: []string{string(upstream)}}},
					ModelEntries: []model.ModelEntry{{Model: "big-pickle"}},
				}
				result := srv.testChannelAPI(context.Background(), cfg, "personal-key", &testutil.TestChannelRequest{
					Model: "big-pickle", ClientProtocol: string(upstream), Content: "hello", Stream: false,
				})
				if result["success"] != false || result["status_code"] != wantStatus {
					t.Fatalf("collection failure status=%v want=%d result=%#v", result["status_code"], wantStatus, result)
				}
			})
		}
	}
}

func TestTestChannelAPI_StreamIncludesUsageAndCost(t *testing.T) {
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		time.Sleep(20 * time.Millisecond)

		// 模拟Claude风格SSE：usage在message_start/message_delta给出，内容在content_block_delta给出
		_, _ = io.WriteString(w, "event: message_start\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":0,\"cache_read_input_tokens\":5,\"cache_creation\":{\"ephemeral_5m_input_tokens\":3,\"ephemeral_1h_input_tokens\":2}}}}\n\n")

		_, _ = io.WriteString(w, "event: content_block_delta\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"hi\"}}\n\n")

		_, _ = io.WriteString(w, "event: message_delta\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":10,\"output_tokens\":20,\"cache_read_input_tokens\":5,\"cache_creation_input_tokens\":5,\"cache_creation\":{\"ephemeral_5m_input_tokens\":3,\"ephemeral_1h_input_tokens\":2}}}\n\n")
		time.Sleep(20 * time.Millisecond)

		_, _ = io.WriteString(w, "event: message_stop\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"message_stop\"}\n\n")
	}))
	defer upstream.Close()

	srv := newTestServer(&Server{client: upstream.Client()})

	cfg := &model.Config{
		ID:           1,
		Name:         "test-channel",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "claude-3-haiku", RedirectModel: ""}},
		Enabled:      true,
	}

	req := &testutil.TestChannelRequest{
		Model:          "claude-3-haiku",
		ClientProtocol: "anthropic",
		Stream:         true,
		Content:        "hi",
	}

	result := srv.testChannelAPI(context.Background(), cfg, "sk-test", req)

	if success, _ := result["success"].(bool); !success {
		t.Fatalf("expected success, got: %#v", result)
	}

	if result["response_text"] != "hi" {
		t.Fatalf("expected response_text=hi, got: %#v", result["response_text"])
	}

	apiResp, ok := result["api_response"].(map[string]any)
	if !ok || apiResp == nil {
		t.Fatalf("expected api_response, got: %#v", result["api_response"])
	}

	usage, ok := apiResp["usage"].(map[string]any)
	if !ok || usage == nil {
		t.Fatalf("expected api_response.usage, got: %#v", apiResp["usage"])
	}

	if usage["input_tokens"] == nil || usage["output_tokens"] == nil {
		t.Fatalf("expected usage tokens, got: %#v", usage)
	}

	cost, ok := result["cost_usd"].(float64)
	if !ok {
		t.Fatalf("expected cost_usd(float64), got: %#v", result["cost_usd"])
	}
	if cost <= 0 {
		t.Fatalf("expected cost_usd > 0, got: %v", cost)
	}

	firstByteDurationMs, ok := result["first_byte_duration_ms"].(int64)
	if !ok || firstByteDurationMs <= 0 {
		t.Fatalf("expected first_byte_duration_ms(int64)>0, got: %#v", result["first_byte_duration_ms"])
	}

	totalDurationMs, ok := result["duration_ms"].(int64)
	if !ok || totalDurationMs <= 0 {
		t.Fatalf("expected duration_ms(int64)>0, got: %#v", result["duration_ms"])
	}
	if totalDurationMs < firstByteDurationMs {
		t.Fatalf("expected duration_ms>=first_byte_duration_ms, got %d < %d", totalDurationMs, firstByteDurationMs)
	}
}

func TestTestChannelAPI_GeminiStreamIncludesTTFBAndText(t *testing.T) {
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Gemini 流式端点: /v1beta/models/{model}:streamGenerateContent
		if r.URL.Path != "/v1beta/models/gemini-2.5-flash-lite:streamGenerateContent" {
			http.NotFound(w, r)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		time.Sleep(20 * time.Millisecond)

		// Gemini SSE: candidates[0].content.parts[0].text, usage在usageMetadata中
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"Hello\"}],\"role\":\"model\"}}],\"modelVersion\":\"gemini-2.5-flash-lite\"}\n\n")
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\" world\"}],\"role\":\"model\"},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":20,\"totalTokenCount\":30},\"modelVersion\":\"gemini-2.5-flash-lite\"}\n\n")
	}))
	defer upstream.Close()

	srv := newTestServer(&Server{client: upstream.Client()})

	cfg := &model.Config{
		ID:           1,
		Name:         "gemini-channel",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gemini-2.5-flash-lite"}},
		Enabled:      true,
	}

	req := &testutil.TestChannelRequest{
		Model:          "gemini-2.5-flash-lite",
		ClientProtocol: "gemini",
		Stream:         true,
		Content:        "hi",
	}

	result := srv.testChannelAPI(context.Background(), cfg, "test-key", req)

	if success, _ := result["success"].(bool); !success {
		t.Fatalf("expected success, got: %#v", result)
	}

	// 验证文本提取
	if result["response_text"] != "Hello world" {
		t.Fatalf("expected response_text='Hello world', got: %#v", result["response_text"])
	}

	// 验证 TTFB
	firstByteDurationMs, ok := result["first_byte_duration_ms"].(int64)
	if !ok || firstByteDurationMs <= 0 {
		t.Fatalf("expected first_byte_duration_ms(int64)>0, got: %#v", result["first_byte_duration_ms"])
	}

	// 验证总耗时
	totalDurationMs, ok := result["duration_ms"].(int64)
	if !ok || totalDurationMs <= 0 {
		t.Fatalf("expected duration_ms(int64)>0, got: %#v", result["duration_ms"])
	}
}

/**
 * @brief JSON 上游响应经管理聊天 SSE 入口输出时保留普通文本与末尾未完成标签。
 * @param t 测试上下文。
 */
func TestStreamChatWithURLParsesJSONThinkTags(t *testing.T) {
	store, cleanup := testutil.SetupTestStore(t)
	defer cleanup()
	srv := newTestServer(&Server{store: store, client: newTestHTTPClient()})
	for _, tc := range []struct{ name, content, text, reasoning string }{
		{name: "complete", content: "before<think>thought</think>after", text: "beforeafter", reasoning: "thought"},
		{name: "thinking", content: "<thinking>thought</thinking>answer", text: "answer", reasoning: "thought"},
		{name: "open suffix", content: "answer<thi", text: "answer<thi"},
		{name: "close suffix", content: "<think>thought</thi", reasoning: "thought</thi"},
		{name: "ordinary tags", content: "plain <b>text</b>", text: "plain <b>text</b>"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if err := json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": tc.content}}}}); err != nil {
						t.Error(err)
					}
				}))
				defer upstream.Close()
				cfg := &model.Config{ID: 1, Name: "json-think-tags", URLs: model.ChannelURLs{{URL: upstream.URL}}, ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}}, Enabled: true}
				req := &testutil.TestChannelRequest{Model: "gpt-4o-mini", ClientProtocol: "openai", Stream: stream, Content: "hi"}
				c, w := newTestContext(t, httptest.NewRequest(http.MethodPost, "/admin/channels/1/chat", nil))
				attempt := srv.streamChatWithURLForProtocol(c, cfg, channelTestKeySelection{apiKey: "sk-test", requestCredential: "sk-test"}, req, "openai", "openai", upstream.URL, req.Model)
				text, reasoning, done, failures := parseChatFrontendEvents(t, w.Body.String())
				if !attempt.succeeded || text != tc.text || reasoning != tc.reasoning || done != 1 || len(failures) != 0 {
					t.Fatalf("success=%v text=%q reasoning=%q done=%d errors=%v, want text=%q reasoning=%q", attempt.succeeded, text, reasoning, done, failures, tc.text, tc.reasoning)
				}
			})
		}
	}
}

/**
 * @brief 经协议转换的管理聊天保留跨字符思考标签与 EOF 尾缀，并正确记录首内容时间。
 * @param t 测试上下文。
 */
func TestStreamChatWithURLTranslatesFragmentedThinkTags(t *testing.T) {
	srv := newTestServer(&Server{client: newTestHTTPClient()})
	for _, tc := range []struct{ name, content, text, reasoning string }{
		{name: "complete", content: "before<think>thought</think>after", text: "beforeafter", reasoning: "thought"},
		{name: "pending eof", content: "<", text: "<"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, char := range tc.content {
					payload, err := json.Marshal(map[string]any{"id": "chat-test", "object": "chat.completion.chunk", "model": "gpt-4o-mini", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": string(char)}}}})
					if err != nil {
						t.Error(err)
						return
					}
					_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
				}
			}))
			defer upstream.Close()
			cfg := &model.Config{ID: 1, Name: "translated-think-tags", URLs: model.ChannelURLs{{URL: upstream.URL}}, ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}}, Enabled: true}
			req := &testutil.TestChannelRequest{Model: "gpt-4o-mini", ClientProtocol: "anthropic", Stream: true, Content: "hi"}
			c, w := newTestContext(t, httptest.NewRequest(http.MethodPost, "/admin/channels/1/chat", nil))
			attempt := srv.streamChatWithURLForProtocol(c, cfg, channelTestKeySelection{apiKey: "sk-test", requestCredential: "sk-test"}, req, "anthropic", "openai", upstream.URL, req.Model)
			text, reasoning, done, failures := parseChatFrontendEvents(t, w.Body.String())
			if !attempt.succeeded || text != tc.text || reasoning != tc.reasoning || done != 0 || len(failures) != 0 {
				t.Fatalf("success=%v text=%q reasoning=%q done=%d errors=%v, want text=%q reasoning=%q", attempt.succeeded, text, reasoning, done, failures, tc.text, tc.reasoning)
			}
			if attempt.streamResult == nil || attempt.streamResult.firstContentTime.IsZero() {
				t.Fatal("visible text did not record first content time")
			}
		})
	}
}

/**
 * @brief 管理 SSE 在结构化思考和各协议工具边界排空正文残片，禁止跨语义段重组标签。
 * @param t 测试上下文。
 */
func TestStreamChatNativeFlushesTextAtSemanticBoundaries(t *testing.T) {
	for _, tc := range []struct{ name, prefix, boundary, suffix, thinking string }{
		{name: "chat tool", prefix: `{"choices":[{"delta":{"content":"before<thi"}}]}`, boundary: `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call","type":"function","function":{"name":"lookup","arguments":"{}"}}]}}]}`, suffix: `{"choices":[{"delta":{"content":"nk>after"}}]}`},
		{name: "chat reasoning", prefix: `{"choices":[{"delta":{"content":"before<thi"}}]}`, boundary: `{"choices":[{"delta":{"reasoning_content":"structured"}}]}`, suffix: `{"choices":[{"delta":{"content":"nk>after"}}]}`, thinking: "structured"},
		{name: "gemini tool", prefix: `{"candidates":[{"content":{"parts":[{"text":"before<thi"}]}}]}`, boundary: `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{}}}]}}]}`, suffix: `{"candidates":[{"content":{"parts":[{"text":"nk>after"}]}}]}`},
		{name: "gemini thought", prefix: `{"candidates":[{"content":{"parts":[{"text":"before<thi"}]}}]}`, boundary: `{"candidates":[{"content":{"parts":[{"text":"structured","thought":true}]}}]}`, suffix: `{"candidates":[{"content":{"parts":[{"text":"nk>after"}]}}]}`, thinking: "structured"},
		{name: "anthropic tool", prefix: `{"type":"content_block_delta","delta":{"type":"text_delta","text":"before<thi"}}`, boundary: `{"type":"content_block_start","content_block":{"type":"tool_use","id":"call","name":"lookup","input":{}}}`, suffix: `{"type":"content_block_delta","delta":{"type":"text_delta","text":"nk>after"}}`},
		{name: "responses tool", prefix: `{"type":"response.output_text.delta","delta":"before<thi"}`, boundary: `{"type":"response.output_item.added","item":{"type":"function_call","id":"call","name":"lookup","arguments":"{}"}}`, suffix: `{"type":"response.output_text.delta","delta":"nk>after"}`},
		{name: "anthropic block end", prefix: `{"type":"content_block_delta","delta":{"type":"text_delta","text":"before<thi"}}`, boundary: `{"type":"content_block_stop","index":0}`, suffix: `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"nk>after"}}`},
		{name: "responses message end", prefix: `{"type":"response.output_text.delta","delta":"before<thi"}`, boundary: `{"type":"response.output_item.done","item":{"id":"a","type":"message","role":"assistant","content":[]}}`, suffix: `{"type":"response.output_text.delta","delta":"nk>after"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := "data: " + tc.prefix + "\n\ndata: " + tc.boundary + "\n\ndata: " + tc.suffix + "\n\n"
			c, w := newTestContext(t, httptest.NewRequest(http.MethodGet, "/", nil))
			if err := streamChatNativeWithFirstContent(c, strings.NewReader(wire), nil, nil); err != nil {
				t.Fatal(err)
			}
			text, thinking, done, failures := parseChatFrontendEvents(t, w.Body.String())
			if text != "before<think>after" || thinking != tc.thinking || done != 0 || len(failures) != 0 {
				t.Fatalf("text=%q thinking=%q done=%d errors=%v", text, thinking, done, failures)
			}
			if tc.thinking != "" {
				events := parseSSEJSONPayloads(w.Body.String())
				if len(events) < 3 || events[1]["delta"] != "<thi" || events[2]["thinking_delta"] != tc.thinking {
					t.Fatalf("pending text must precede structured thinking: %v", events)
				}
			}
		})
	}
}
