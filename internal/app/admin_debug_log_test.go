package app

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"ccLoad/internal/model"

	"github.com/gin-gonic/gin"
)

func TestHandleGetDebugLog_NotFoundIncludesRelevantSettings(t *testing.T) {
	srv := newInMemoryServer(t)

	if err := srv.store.UpdateSetting(t.Context(), "debug_log_enabled", "false"); err != nil {
		t.Fatalf("update debug_log_enabled: %v", err)
	}
	if err := srv.store.UpdateSetting(t.Context(), "debug_log_retention_minutes", "15"); err != nil {
		t.Fatalf("update debug_log_retention_minutes: %v", err)
	}

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/debug-logs/123", nil))
	c.Params = gin.Params{{Key: "log_id", Value: "123"}}

	srv.HandleGetDebugLog(c)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d, want %d", w.Code, http.StatusNotFound)
	}

	type unavailableData struct {
		Reason                   string               `json:"reason"`
		DebugLogEnabled          *model.SystemSetting `json:"debug_log_enabled"`
		DebugLogRetentionMinutes *model.SystemSetting `json:"debug_log_retention_minutes"`
	}

	resp := mustParseAPIResponse[unavailableData](t, w.Body.Bytes())
	if resp.Success {
		t.Fatalf("success=%v, want false", resp.Success)
	}
	if resp.Error != "debug log unavailable" {
		t.Fatalf("error=%q, want %q", resp.Error, "debug log unavailable")
	}
	if resp.Data.Reason != "debug_log_not_found" {
		t.Fatalf("reason=%q, want %q", resp.Data.Reason, "debug_log_not_found")
	}
	if resp.Data.DebugLogEnabled == nil {
		t.Fatal("debug_log_enabled should be returned")
	}
	if resp.Data.DebugLogEnabled.Key != "debug_log_enabled" || resp.Data.DebugLogEnabled.Value != "false" {
		t.Fatalf("debug_log_enabled=%+v, want key/value debug_log_enabled/false", resp.Data.DebugLogEnabled)
	}
	if resp.Data.DebugLogRetentionMinutes == nil {
		t.Fatal("debug_log_retention_minutes should be returned")
	}
	if resp.Data.DebugLogRetentionMinutes.Key != "debug_log_retention_minutes" || resp.Data.DebugLogRetentionMinutes.Value != "15" {
		t.Fatalf("debug_log_retention_minutes=%+v, want key/value debug_log_retention_minutes/15", resp.Data.DebugLogRetentionMinutes)
	}
}

func TestDebugLogResponse_IncludesProtocolTransformBodiesOnlyForLocalTransform(t *testing.T) {
	t.Parallel()

	transformed := debugLogResponse(&model.DebugLogEntry{
		ProtocolTransformed:   true,
		OriginalReqURL:        "/v1/chat/completions",
		OriginalReqHeaders:    `{"Content-Type":"application/json","Authorization":"Bearer secret"}`,
		OriginalReqBody:       []byte(`{"messages":[{"content":"hello"}]}`),
		ReqBody:               []byte(`{"contents":[{"parts":[{"text":"hello"}]}]}`),
		RespBody:              []byte(`{"candidates":[{"content":"world"}]}`),
		UpstreamError:         "unexpected EOF",
		TranslatedRespStatus:  http.StatusOK,
		TranslatedRespHeaders: `{"Content-Type":"application/json"}`,
		TranslatedRespBody:    []byte(`{"choices":[{"message":{"content":"world"}}]}`),
	})
	if got, ok := transformed["protocol_transformed"].(bool); !ok || !got {
		t.Fatalf("protocol_transformed=%v, want true", transformed["protocol_transformed"])
	}
	if got := transformed["original_req_body"]; got != `{"messages":[{"content":"hello"}]}` {
		t.Fatalf("original_req_body=%v", got)
	}
	if got := transformed["translated_resp_body"]; got != `{"choices":[{"message":{"content":"world"}}]}` {
		t.Fatalf("translated_resp_body=%v", got)
	}
	if got := transformed["original_req_url"]; got != "/v1/chat/completions" {
		t.Fatalf("original_req_url=%v", got)
	}
	if got, want := transformed["original_req_headers"].(string), `{"Content-Type":"application/json","Authorization":"Bear******cret"}`; got != want {
		t.Fatalf("original_req_headers=%s, want order-preserving masked headers %s", got, want)
	}
	if got := transformed["translated_resp_status"]; got != http.StatusOK {
		t.Fatalf("translated_resp_status=%v", got)
	}
	if got := transformed["translated_resp_headers"]; got != `{"Content-Type":"application/json"}` {
		t.Fatalf("translated_resp_headers=%v", got)
	}
	if got := transformed["upstream_error"]; got != "unexpected EOF" {
		t.Fatalf("upstream_error=%v", got)
	}

	native := debugLogResponse(&model.DebugLogEntry{ReqBody: []byte(`{"model":"gpt-4"}`)})
	if _, ok := native["protocol_transformed"]; ok {
		t.Fatalf("native debug response should not expose protocol transform fields: %v", native)
	}
}

func TestHandleMergeDebugResponse_AcceptsGzipBody(t *testing.T) {
	t.Parallel()

	srv := &Server{}
	payload, err := json.Marshal(map[string]any{
		"resp_body": "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := gz.Write(payload); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}

	req := newJSONRequestBytes(http.MethodPost, "/admin/debug-logs/merged-response", compressed.Bytes())
	req.Header.Set("Content-Encoding", "gzip")
	c, w := newTestContext(t, req)

	srv.HandleMergeDebugResponse(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d; body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	resp := mustParseAPIResponse[mergedResponseParts](t, w.Body.Bytes())
	if !resp.Success {
		t.Fatalf("success=%v, want true", resp.Success)
	}
	if resp.Data.Content != "hello" {
		t.Fatalf("content=%q, want hello", resp.Data.Content)
	}
}

func TestHandleMergeDebugResponse_UnwrapsAntigravityGeminiStream(t *testing.T) {
	t.Parallel()

	srv := &Server{}
	raw := strings.Join([]string{
		"HTTP 200",
		"Content-Type: text/event-stream",
		"",
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello "}]}}]},"traceId":"trace-1"}`,
		"",
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"world"}]}}]},"traceId":"trace-1"}`,
		"",
	}, "\n")
	payload, err := json.Marshal(map[string]string{"resp_body": raw})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	c, w := newTestContext(t, newJSONRequestBytes(http.MethodPost, "/admin/debug-logs/merged-response", payload))
	srv.HandleMergeDebugResponse(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d; body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	resp := mustParseAPIResponse[mergedResponseParts](t, w.Body.Bytes())
	if !resp.Success {
		t.Fatalf("success=%v, want true", resp.Success)
	}
	if resp.Data.Content != "hello world" {
		t.Fatalf("content=%q, want hello world", resp.Data.Content)
	}
}

func TestMergeResponseBody_FormatsConcatenatedCommandToolsAsBash(t *testing.T) {
	t.Parallel()

	raw := strings.Join([]string{
		`data: {"type":"response.function_call_arguments.delta","delta":"{\"cmd\":\"echo one\"}\n\n{\"cmd\":\"echo two\"}"}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	parts := mergeResponseBody(raw)
	if !strings.Contains(parts.Tools, "```bash\necho one\n```") {
		t.Fatalf("tools should render first command as bash, got:\n%s", parts.Tools)
	}
	if !strings.Contains(parts.Tools, "```bash\necho two\n```") {
		t.Fatalf("tools should render second command as bash, got:\n%s", parts.Tools)
	}
	if strings.Contains(parts.Tools, "```swift") || strings.Contains(parts.Tools, `"cmd"`) {
		t.Fatalf("tools leaked raw command JSON or wrong language, got:\n%s", parts.Tools)
	}
}

func TestMergeResponseBody_SeparatesCodexMessageItems(t *testing.T) {
	t.Parallel()

	raw := strings.Join([]string{
		`data: {"type":"response.output_text.delta","item_id":"msg_1","delta":"first"}`,
		``,
		`data: {"type":"response.output_text.delta","item_id":"msg_1","delta":" message"}`,
		``,
		`data: {"type":"response.output_text.done","item_id":"msg_1","text":"first message"}`,
		``,
		`data: {"type":"response.output_text.delta","item_id":"msg_2","delta":"second message"}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	parts := mergeResponseBody(raw)
	if parts.Content != "first message\n\n---\n\nsecond message" {
		t.Fatalf("content=%q", parts.Content)
	}
}

func TestMergeResponseBody_FormatsApplyPatchToolInputAsDiff(t *testing.T) {
	t.Parallel()

	raw := strings.Join([]string{
		`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"custom_tool_call","name":"apply_patch","input":""}}`,
		``,
		`data: {"type":"response.custom_tool_call_input.delta","output_index":1,"delta":"*** Begin Patch\n*** Add File: demo.go\n+package main\n*** End Patch"}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	parts := mergeResponseBody(raw)
	want := "### apply_patch\n\n```diff\n*** Begin Patch\n*** Add File: demo.go\n+package main\n*** End Patch\n```"
	if parts.Tools != want {
		t.Fatalf("tools=%q, want %q", parts.Tools, want)
	}
}

func TestMergeResponseBody_DeduplicatesCodexToolCallLifecycle(t *testing.T) {
	t.Parallel()

	arguments := `{"cmd":"git status --short"}`
	raw := strings.Join([]string{
		`data: {"type":"response.output_item.added","output_index":2,"item":{"id":"fc_1","type":"function_call","status":"in_progress","arguments":"","call_id":"call_1","name":"exec_command"}}`,
		``,
		`data: {"type":"response.function_call_arguments.delta","output_index":2,"item_id":"fc_1","delta":"` + strings.ReplaceAll(arguments, `"`, `\"`) + `"}`,
		``,
		`data: {"type":"response.function_call_arguments.done","output_index":2,"item_id":"fc_1","arguments":"` + strings.ReplaceAll(arguments, `"`, `\"`) + `"}`,
		``,
		`data: {"type":"response.output_item.done","output_index":2,"item":{"id":"fc_1","type":"function_call","status":"completed","arguments":"` + strings.ReplaceAll(arguments, `"`, `\"`) + `","call_id":"call_1","name":"exec_command"}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	parts := mergeResponseBody(raw)
	wantBlock := "```bash\ngit status --short\n```"
	if strings.Count(parts.Tools, wantBlock) != 1 {
		t.Fatalf("tool call should render once, got:\n%s", parts.Tools)
	}
	if strings.Count(parts.Tools, "### exec_command") != 1 {
		t.Fatalf("tool heading should render once, got:\n%s", parts.Tools)
	}
}

func TestMergeResponseBody_DeduplicatesCodexToolCallWhenOutputIndexChanges(t *testing.T) {
	t.Parallel()

	arguments := `{"projectPath":"/Users/caidaoli/Share/Source/go/ccLoad","query":"models endpoint","maxFiles":12}`
	escapedArguments := strings.ReplaceAll(arguments, `"`, `\"`)
	raw := strings.Join([]string{
		`data: {"type":"response.output_item.added","output_index":8,"item":{"id":"fc_1","type":"function_call","status":"in_progress","arguments":"","call_id":"call_1","name":"codegraph_explore"}}`,
		``,
		`data: {"type":"response.function_call_arguments.delta","output_index":8,"item_id":"fc_1","delta":"` + escapedArguments + `"}`,
		``,
		`data: {"type":"response.function_call_arguments.done","output_index":11,"item_id":"fc_1","arguments":"` + escapedArguments + `"}`,
		``,
		`data: {"type":"response.output_item.done","output_index":11,"item":{"id":"fc_1","type":"function_call","status":"completed","arguments":"` + escapedArguments + `","call_id":"call_1","name":"codegraph_explore"}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	parts := mergeResponseBody(raw)
	if strings.Count(parts.Tools, "### codegraph_explore") != 1 {
		t.Fatalf("tool heading should render once, got:\n%s", parts.Tools)
	}
	if strings.Count(parts.Tools, `"projectPath": "/Users/caidaoli/Share/Source/go/ccLoad"`) != 1 {
		t.Fatalf("tool arguments should render once, got:\n%s", parts.Tools)
	}
}

func TestMergeResponseBody_MergesOpenAIStreamingToolCallIDWithIndexDeltas(t *testing.T) {
	t.Parallel()

	raw := strings.Join([]string{
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":"}}]}}]}`,
		``,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"go\"}"}}]}}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	parts := mergeResponseBody(raw)
	if strings.Count(parts.Tools, "### lookup") != 1 {
		t.Fatalf("tool heading should render once, got:\n%s", parts.Tools)
	}
	if !strings.Contains(parts.Tools, `"q": "go"`) {
		t.Fatalf("tool arguments should be merged as one JSON object, got:\n%s", parts.Tools)
	}
	if strings.Contains(parts.Tools, "### tool_call") {
		t.Fatalf("tool call should not be split into an anonymous second block, got:\n%s", parts.Tools)
	}
}

/**
 * @brief Claude 流式工具调用显示各自的真实名称，参数保留 shell 符号原文
 * @param t 测试上下文
 */
func TestMergeResponseBody_NamesClaudeStreamingToolsAndKeepsShellSymbols(t *testing.T) {
	t.Parallel()

	raw := strings.Join([]string{
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}}`,
		``,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"cat <in"}}`,
		``,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":" && ls >out\"}"}}`,
		``,
		`data: {"type":"content_block_stop","index":1}`,
		``,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_2","name":"Read","input":{}}}`,
		``,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"file_path\":\"a.go\"}"}}`,
		``,
		`data: {"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_3","name":"TaskList","input":{}}}`,
		``,
		`data: {"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":""}}`,
		``,
	}, "\n")

	parts := mergeResponseBody(raw)
	want := "### Bash\n\n```json\n{\n  \"command\": \"cat <in && ls >out\"\n}\n```\n\n" +
		"### Read\n\n```json\n{\n  \"file_path\": \"a.go\"\n}\n```\n\n" +
		"### TaskList\n\n```json\n{}\n```"
	if parts.Tools != want {
		t.Fatalf("tools=%q, want %q", parts.Tools, want)
	}
}

/**
 * @brief Claude 非流式响应同时包含正文与工具时，两者都出现在合并结果中
 * @param t 测试上下文
 */
func TestMergeResponseBody_KeepsClaudeNonStreamingTools(t *testing.T) {
	t.Parallel()

	parts := mergeResponseBody(`{"type":"message","role":"assistant","content":[` +
		`{"type":"text","text":"Checking."},` +
		`{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}},` +
		`{"type":"tool_use","id":"toolu_2","name":"Read","input":{"file_path":"a.go"}}]}`)
	if parts.Content != "Checking." {
		t.Fatalf("content=%q, want %q", parts.Content, "Checking.")
	}
	want := "### Bash\n\n```json\n{\n  \"command\": \"ls\"\n}\n```\n\n" +
		"### Read\n\n```json\n{\n  \"file_path\": \"a.go\"\n}\n```"
	if parts.Tools != want {
		t.Fatalf("tools=%q, want %q", parts.Tools, want)
	}
}

/**
 * @brief 调试响应聚合 API 跨 SSE 字符分片解析思考标签并排空尾部标签残片。
 * @param t 测试上下文。
 */
func TestHandleMergeDebugResponse_ParsesFragmentedThinkTags(t *testing.T) {
	for _, tc := range []struct{ name, content, text, reasoning string }{
		{name: "think", content: "before<think>thought</think>after", text: "beforeafter", reasoning: "thought"},
		{name: "thinking", content: "<thinking>thought</thinking>answer", text: "answer", reasoning: "thought"},
		{name: "open suffix", content: "answer<thi", text: "answer<thi"},
		{name: "close suffix", content: "<think>thought</thi", reasoning: "thought</thi"},
		{name: "ordinary tags", content: "plain <b>text</b>", text: "plain <b>text</b>"},
		{
			name:    "literal tags in JSON",
			content: `{"summary":"<chrono> and <think>/<thinking>","tail":true}`,
			text:    "```json\n{\n  \"summary\": \"<chrono> and <think>/<thinking>\",\n  \"tail\": true\n}\n```",
		},
		{
			name:    "literal tags in condensed payload",
			content: `<condensed_payload>{"stdout":"<think>literal</think>"}</condensed_payload>`,
			text:    `<condensed_payload>{"stdout":"<think>literal</think>"}</condensed_payload>`,
		},
		{
			name:      "thinking after condensed payload",
			content:   `<condensed_payload>{}</condensed_payload><think>plan</think>answer`,
			text:      `<condensed_payload>{}</condensed_payload>answer`,
			reasoning: "plan",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{}
			var wire strings.Builder
			for _, char := range tc.content {
				payload, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": string(char)}}}})
				if err != nil {
					t.Fatal(err)
				}
				wire.WriteString("data: " + string(payload) + "\n\n")
			}
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/debug-logs/merged-response", map[string]string{"resp_body": wire.String()}))
			srv.HandleMergeDebugResponse(c)
			resp := mustParseAPIResponse[mergedResponseParts](t, w.Body.Bytes())
			if w.Code != http.StatusOK || !resp.Success || resp.Data.Content != tc.text || resp.Data.Reasoning != tc.reasoning {
				t.Fatalf("status=%d success=%v parts=%+v, want text=%q reasoning=%q", w.Code, resp.Success, resp.Data, tc.text, tc.reasoning)
			}
		})
	}
}

/**
 * @brief 聚合 Responses 消息时先输出前一条目的标签残片，再插入消息分隔。
 * @param t 测试上下文。
 */
func TestHandleMergeDebugResponse_SeparatesPendingCodexTextItems(t *testing.T) {
	for _, first := range []string{"first<", "<"} {
		t.Run(first, func(t *testing.T) {
			srv := &Server{}
			var wire strings.Builder
			for _, item := range []struct{ id, text string }{{"a", first}, {"b", "second"}} {
				payload, err := json.Marshal(map[string]any{"type": "response.output_text.delta", "item_id": item.id, "delta": item.text})
				if err != nil {
					t.Fatal(err)
				}
				wire.WriteString("data: " + string(payload) + "\n\n")
			}
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/debug-logs/merged-response", map[string]string{"resp_body": wire.String()}))
			srv.HandleMergeDebugResponse(c)
			resp := mustParseAPIResponse[mergedResponseParts](t, w.Body.Bytes())
			if want := first + "\n\n---\n\nsecond"; w.Code != http.StatusOK || !resp.Success || resp.Data.Content != want {
				t.Fatalf("status=%d success=%v content=%q, want %q", w.Code, resp.Success, resp.Data.Content, want)
			}
		})
	}
}

/**
 * @brief 调试响应聚合在 Chat 工具调用之前结束文本段，避免将两侧残片重组为标签。
 * @param t 测试上下文。
 */
func TestHandleMergeDebugResponse_FlushesTextBeforeToolCalls(t *testing.T) {
	srv := &Server{}
	wire := "data: " + `{"choices":[{"delta":{"content":"before<thi"}}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call","type":"function","function":{"name":"lookup","arguments":"{}"}}]}}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{"content":"nk>after"}}]}` + "\n\n"
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/debug-logs/merged-response", map[string]string{"resp_body": wire}))
	srv.HandleMergeDebugResponse(c)
	resp := mustParseAPIResponse[mergedResponseParts](t, w.Body.Bytes())
	if w.Code != http.StatusOK || !resp.Success || resp.Data.Content != "before<think>after" || resp.Data.Reasoning != "" || !strings.Contains(resp.Data.Tools, "lookup") {
		t.Fatalf("status=%d success=%v parts=%+v", w.Code, resp.Success, resp.Data)
	}
}

func TestHandleGetDebugLogMergedResponse_ReadsStoredBody(t *testing.T) {
	t.Parallel()

	srv := newInMemoryServerWithSettings(t, debugLogEnabledSettings)
	if err := srv.store.AddDebugLog(t.Context(), &model.DebugLogEntry{
		LogID:               42,
		ReqBody:             []byte(`{}`),
		RespBody:            []byte("data: {\"choices\":[{\"delta\":{\"content\":\"upstream\"}}]}\n\n"),
		ProtocolTransformed: true,
		TranslatedRespBody:  []byte("data: {\"choices\":[{\"delta\":{\"content\":\"translated\"}}]}\n\n"),
	}); err != nil {
		t.Fatalf("add debug log: %v", err)
	}

	for query, want := range map[string]string{"": "upstream", "?translated=1": "translated"} {
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/debug-logs/42/merged-response"+query, nil))
		c.Params = gin.Params{{Key: "log_id", Value: "42"}}
		srv.HandleGetDebugLogMergedResponse(c)

		if w.Code != http.StatusOK {
			t.Fatalf("query=%q status=%d; body=%s", query, w.Code, w.Body.String())
		}
		resp := mustParseAPIResponse[mergedResponseParts](t, w.Body.Bytes())
		if resp.Data.Content != want {
			t.Fatalf("query=%q content=%q, want %q", query, resp.Data.Content, want)
		}
	}
}
