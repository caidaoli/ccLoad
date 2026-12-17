package app

import (
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"testing"

	"ccLoad/internal/util"

	"github.com/tidwall/gjson"
)

func TestNativeImagesUsageAndCompletion(t *testing.T) {
	usage := `{"input_tokens":100,"input_tokens_details":{"text_tokens":40,"image_tokens":60,"cached_tokens":30,"cached_tokens_details":{"text_tokens":10,"image_tokens":20}},"output_tokens":50}`
	for _, kind := range []string{"json", "image_generation", "image_edit"} {
		t.Run(kind, func(t *testing.T) {
			var parser usageParser
			var body string
			if kind == "json" {
				parser = newJSONUsageParser("openai")
				body = `{"data":[{"b64_json":"aW1hZ2U="}],"usage":` + usage + `}`
			} else {
				parser = newSSEUsageParser("openai")
				body = "event: " + kind + ".completed\ndata: {\"type\":\"" + kind + ".completed\",\"b64_json\":\"aW1hZ2U=\",\"usage\":" + usage + "}\n\n"
			}
			if err := parser.Feed([]byte(body)); err != nil {
				t.Fatal(err)
			}
			input, output, cached, _ := parser.GetUsage()
			if input != 70 || output != 50 || cached != 30 {
				t.Fatalf("usage=%d/%d/%d", input, output, cached)
			}
			if kind != "json" && !parser.IsStreamComplete() {
				t.Fatal("image completion not recognized")
			}
			imageUsage := parser.GetImageUsage()
			res := &fwResult{InputTokens: input, OutputTokens: output, CacheReadInputTokens: cached, ImageUsage: &imageUsage}
			// 30 text + 10 cached text + 40 image + 20 cached image + 50 output.
			if cost := computeRequestCostWithPrice("gpt-image-2.5-flare", "", nil, res); !floatEquals(cost, 0.0020225) {
				t.Fatalf("image cost=%g, want 0.0020225", cost)
			}
		})
	}
}

func TestSSEUsageParserDuplicateKeysFirstWins(t *testing.T) {
	t.Parallel()
	parser := &sseUsageParser{upstreamProtocol: "codex"}
	if err := parser.parseEvent(
		"response.completed",
		`{"type":"response.completed","usage":{"input_tokens":3},"usage":{"input_tokens":999}}`,
	); err != nil {
		t.Fatalf("parseEvent() error = %v", err)
	}
	if !parser.IsStreamComplete() {
		t.Fatal("duplicate keys must still mark stream complete")
	}
	input, _, _, _ := parser.GetUsage()
	if input != 3 {
		t.Fatalf("InputTokens = %d, want first-wins 3", input)
	}
}

func TestSSEUsageParserDuplicateResponseKeysFirstWins(t *testing.T) {
	t.Parallel()
	parser := &sseUsageParser{upstreamProtocol: "codex"}
	if err := parser.parseEvent(
		"response.completed",
		`{"type":"response.completed","response":{"id":"first","output":[{"type":"function_call","call_id":"call_first","name":"lookup","arguments":"{}"}],"usage":{"input_tokens":3}},"response":{"id":"second","output":[{"type":"function_call","call_id":"call_second","name":"lookup","arguments":"{}"}],"usage":{"input_tokens":999}}}`,
	); err != nil {
		t.Fatalf("parseEvent() error = %v", err)
	}
	input, _, _, _ := parser.GetUsage()
	if input != 3 {
		t.Fatalf("InputTokens = %d, want first-wins 3", input)
	}
	result, ok := parser.GetResponsesTurnResult()
	if !ok {
		t.Fatal("expected response turn result")
	}
	if result.completedResponseID != "first" {
		t.Fatalf("response ID = %q, want first", result.completedResponseID)
	}
	if got := string(result.completedOutput); got != `[{"type":"function_call","call_id":"call_first","name":"lookup","arguments":"{}"}]` {
		t.Fatalf("completed output = %s, want first response output", got)
	}
	if len(result.pendingToolCallIDs) != 1 || result.pendingToolCallIDs[0] != "call_first" {
		t.Fatalf("pending tool calls = %#v, want [call_first]", result.pendingToolCallIDs)
	}
}

func TestSSEUsageParserMarksCompleteOnTrailingJSON(t *testing.T) {
	t.Parallel()
	parser := &sseUsageParser{upstreamProtocol: "codex"}
	err := parser.parseEvent(
		"response.completed",
		`{"type":"response.completed","response":{"id":"r","output":[]}} []`,
	)
	if err == nil {
		t.Fatal("trailing JSON must fail usage parse")
	}
	if !parser.IsStreamComplete() {
		t.Fatal("terminal event must mark stream complete even when JSON unmarshal fails")
	}
}

func TestSSEUsageParserMarksCompleteOnFinishReasonWithDuplicateKeys(t *testing.T) {
	t.Parallel()
	parser := &sseUsageParser{upstreamProtocol: "openai"}
	if err := parser.parseEvent(
		"",
		`{"choices":[{"finish_reason":"stop"}],"usage":{"input_tokens":1},"usage":{"input_tokens":9}}`,
	); err != nil {
		t.Fatalf("parseEvent() error = %v", err)
	}
	if !parser.IsStreamComplete() {
		t.Fatal("non-empty finish_reason must still mark the stream complete")
	}
	input, _, _, _ := parser.GetUsage()
	if input != 1 {
		t.Fatalf("InputTokens = %d, want first-wins 1", input)
	}
}

func TestMarkSSEErrorForwardResultPreservesWebsocketStatusAndHeaders(t *testing.T) {
	res := &fwResult{SSEErrorEvent: []byte(`{
		"type":"error",
		"status_code":429,
		"headers":{"Retry-After":"17","X-Request-Id":"req-ws-error","Set-Cookie":"unsafe=1"},
		"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"slow down"}
	}`)}

	markSSEErrorForwardResult(res)

	if res.Status != http.StatusTooManyRequests || res.UpstreamStatus != http.StatusTooManyRequests {
		t.Fatalf("status=%d upstream=%d, want 429/429", res.Status, res.UpstreamStatus)
	}
	if got := res.Header.Get("Retry-After"); got != "17" {
		t.Fatalf("Retry-After=%q, want 17", got)
	}
	if got := res.Header.Get("X-Request-Id"); got != "req-ws-error" {
		t.Fatalf("X-Request-Id=%q, want req-ws-error", got)
	}
	if got := res.Header.Get("Set-Cookie"); got != "" {
		t.Fatalf("Set-Cookie=%q, want embedded unsafe header to be ignored", got)
	}
}

func TestMarkSSEErrorForwardResultClassifiesInterruptedStream(t *testing.T) {
	res := &fwResult{SSEErrorEvent: []byte(`{
		"type":"error",
		"status":502,
		"headers":{"X-Request-Id":"req-interrupted"},
		"error":{
			"type":"server_error",
			"code":"upstream_stream_interrupted",
			"message":"upstream response was interrupted; reconnect and replay the full conversation state"
		}
	}`)}

	markSSEErrorForwardResult(res)

	if res.Status != util.StatusStreamIncomplete {
		t.Fatalf("status=%d, want internal stream incomplete status %d", res.Status, util.StatusStreamIncomplete)
	}
	if res.UpstreamStatus != http.StatusBadGateway {
		t.Fatalf("upstream status=%d, want original status %d", res.UpstreamStatus, http.StatusBadGateway)
	}
	if got := res.Header.Get("X-Request-Id"); got != "req-interrupted" {
		t.Fatalf("X-Request-Id=%q, want req-interrupted", got)
	}
}

func TestMarkSSEErrorForwardResultRejectsNonErrorWebsocketStatus(t *testing.T) {
	res := &fwResult{SSEErrorEvent: []byte(`{
		"type":"error",
		"status":200,
		"error":{"type":"server_error","message":"failed despite bogus status"}
	}`)}

	markSSEErrorForwardResult(res)

	if res.Status != util.StatusSSEError {
		t.Fatalf("status=%d, want internal SSE error status %d", res.Status, util.StatusSSEError)
	}
	if res.UpstreamStatus != 0 {
		t.Fatalf("upstream status=%d, want invalid non-error status ignored", res.UpstreamStatus)
	}
}

func TestClassifySSEErrorStatusTreatsWebsocketConnectionLimitAsRateLimit(t *testing.T) {
	body := []byte(`{"type":"error","error":{"code":"websocket_connection_limit_reached"}}`)
	if got := classifySSEErrorStatus(body); got != http.StatusTooManyRequests {
		t.Fatalf("status=%d, want 429", got)
	}
}

/**
 * @brief 验证缺少 type 的错误帧被识别为错误，显式类型的正常事件不被误判。
 * @param t 测试上下文。
 */
func TestIsErrorPayloadRecognizesUntypedErrorFrames(t *testing.T) {
	for _, tc := range []struct {
		payload string
		want    bool
	}{
		{`{"error":{"code":"bio_policy","message":"blocked"},"sequence_number":7}`, true},
		{`{"type":"error","body":{"error":{"code":"bio_policy","message":" "}},"sequence_number":7}`, true},
		{`{"body":{"error":{"code":"bio_policy"}},"sequence_number":7}`, true},
		{`{"status":400,"body":{"error":{"code":"bio_policy"}},"sequence_number":7}`, true},
		{`{"type":"response.failed","body":{"error":{"code":"bio_policy"}},"sequence_number":7}`, true},
		{`{"response":{"error":{"code":"bio_policy"}},"sequence_number":7}`, true},
		{`{"code":"bio_policy","message":"blocked","sequence_number":7}`, true},
		{`{"status":400,"code":"bio_policy","message":"blocked","sequence_number":7}`, true},
		{`{"body":{"error":"blocked"}}`, true},
		{`{"error":null}`, false},
		{`{"id":"chatcmpl-1","choices":[{"delta":{"content":"hi"}}],"error":{}}`, false},
		{`{"body":{"error":{}}}`, false},
		{`{"error":" "}`, false},
		{`{"body":{"error":null}}`, false},
		{`{"response":{"error":null,"status":"completed"}}`, false},
		{`{"message":"This content was flagged for possible biological risk."}`, false},
		{`{"code":"bio_policy"}`, false},
		{`{"type":"response.metadata","body":{"error":{"code":"bio_policy"}}}`, false},
		{`{"type":"response.created","response":{"id":"resp-1","status":"in_progress","error":null}}`, false},
		{`{"type":"response.output_text.delta","delta":"code and message","item_id":"msg-1"}`, false},
		{`{"error":{"code":"bio_policy"}}trailing data`, false},
	} {
		t.Run(tc.payload, func(t *testing.T) {
			if got := isErrorPayload(tc.payload, true); got != tc.want {
				t.Fatalf("isErrorPayload()=%v, want %v", got, tc.want)
			}
		})
	}
	// code+message 兜底仅在 Codex 上游启用，非 Codex 流的每 chunk 成功帧不能被误判。
	for _, payload := range []string{
		`{"code":"bio_policy","message":"blocked","sequence_number":7}`,
		`{"status":400,"code":"bio_policy","message":"blocked","sequence_number":7}`,
		`{"code":0,"message":"success"}`,
	} {
		t.Run(payload, func(t *testing.T) {
			if isErrorPayload(payload, false) {
				t.Fatalf("isErrorPayload(%q, false)=true", payload)
			}
		})
	}
}

/**
 * @brief 验证解析器把只在 body.error 携带详情的无 type 帧记为带详情的错误。
 * @param t 测试上下文。
 */
func TestSSEUsageParserRecordsUntypedBodyError(t *testing.T) {
	parser := newSSEUsageParser("codex")
	frame := `{"body":{"error":{"code":"bio_policy","message":"blocked"}},"sequence_number":7}`
	if err := parser.Feed([]byte("data: " + frame + "\n\n")); err != nil {
		t.Fatal(err)
	}
	lastErr := parser.GetLastError()
	if got := gjson.GetBytes(lastErr, "body.error.code").String(); got != "bio_policy" {
		t.Fatalf("last error=%s, want body.error.code=bio_policy", lastErr)
	}
	if !sseErrorHasDetail(lastErr) {
		t.Fatalf("last error=%s, want classifiable detail", lastErr)
	}
	if got := classifySSEErrorStatus(lastErr); got != http.StatusBadRequest {
		t.Fatalf("status=%d, want 400", got)
	}
}

/**
 * @brief 验证 Gemini 音频转录 part 计入可见输出，空白或非字符串文本不计。
 * @param t 测试上下文。
 */
func TestGeminiPayloadOutputCountsAudioTranscription(t *testing.T) {
	for _, tc := range []struct {
		payload     string
		wantVisible bool
		wantThought bool
	}{
		{`{"candidates":[{"content":{"parts":[{"audioTranscription":{"text":"hello world"}}]},"finishReason":"STOP"}]}`, true, false},
		{`{"candidates":[{"content":{"parts":[{"audio_transcription":{"text":"hello world"}}]},"finishReason":"STOP"}]}`, true, false},
		{`{"candidates":[{"content":{"parts":[{"text":""},{"audioTranscription":{"text":"hello world"}}]}}]}`, true, false},
		{`{"candidates":[{"content":{"parts":[{"audioTranscription":{"text":"   "}}]}}]}`, false, false},
		{`{"candidates":[{"content":{"parts":[{"audio_transcription":{}}]}}]}`, false, false},
		{`{"candidates":[{"content":{"parts":[{"audioTranscription":{"text":{}}}]}}]}`, false, false},
		{`{"candidates":[{"content":{"parts":[{"audioTranscription":"hello"}]}}]}`, false, false},
		{`{"candidates":[{"content":{"parts":[{"thought":true,"audioTranscription":{"text":"thinking"}}]}}]}`, false, true},
	} {
		t.Run(tc.payload, func(t *testing.T) {
			var payload map[string]any
			if err := json.Unmarshal([]byte(tc.payload), &payload); err != nil {
				t.Fatal(err)
			}
			visible, thought := geminiPayloadOutput(payload)
			if visible != tc.wantVisible || thought != tc.wantThought {
				t.Fatalf("visible=%v thought=%v, want %v/%v", visible, thought, tc.wantVisible, tc.wantThought)
			}
		})
	}
}

func feedAndAssertUsage(t *testing.T, parser usageParser, data string, wantInput, wantOutput, wantCacheRead, wantCacheCreation int) {
	t.Helper()

	if err := parser.Feed([]byte(data)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	input, output, cacheRead, cacheCreation := parser.GetUsage()
	if input != wantInput {
		t.Errorf("InputTokens = %d, 期望 %d", input, wantInput)
	}
	if output != wantOutput {
		t.Errorf("OutputTokens = %d, 期望 %d", output, wantOutput)
	}
	if cacheRead != wantCacheRead {
		t.Errorf("CacheReadInputTokens = %d, 期望 %d", cacheRead, wantCacheRead)
	}
	if cacheCreation != wantCacheCreation {
		t.Errorf("CacheCreationInputTokens = %d, 期望 %d", cacheCreation, wantCacheCreation)
	}
}

func TestUsageParsersExtractResponseModel(t *testing.T) {
	tests := []struct {
		name      string
		parser    usageParser
		payload   string
		wantModel string
	}{
		{
			name:      "OpenAI SSE 顶层 model",
			parser:    newSSEUsageParser("openai"),
			payload:   "data: {\"model\":\"gpt-5.4-2026-08-27\",\"choices\":[]}\n\n",
			wantModel: "gpt-5.4-2026-08-27",
		},
		{
			name:      "Anthropic SSE message.model",
			parser:    newSSEUsageParser("anthropic"),
			payload:   "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-sonnet-5-20260827\"}}\n\n",
			wantModel: "claude-sonnet-5-20260827",
		},
		{
			name:      "Gemini SSE modelVersion",
			parser:    newSSEUsageParser("gemini"),
			payload:   "data: {\"modelVersion\":\"gemini-3.1-pro-002\",\"candidates\":[]}\n\n",
			wantModel: "gemini-3.1-pro-002",
		},
		{
			name:      "Codex SSE response.model",
			parser:    newSSEUsageParser("codex"),
			payload:   "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-5.4-codex-served\",\"output\":[]}}\n\n",
			wantModel: "gpt-5.4-codex-served",
		},
		{
			name:      "OpenAI JSON 顶层 model",
			parser:    newJSONUsageParser("openai"),
			payload:   `{"model":"gpt-5.4-served","choices":[]}`,
			wantModel: "gpt-5.4-served",
		},
		{
			name:      "Anthropic JSON 顶层 model",
			parser:    newJSONUsageParser("anthropic"),
			payload:   `{"type":"message","model":"claude-opus-5-served","content":[]}`,
			wantModel: "claude-opus-5-served",
		},
		{
			name:   "Anthropic SSE fallback 块切换服务模型",
			parser: newSSEUsageParser("anthropic"),
			payload: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-opus-5-5\"}}\n\n" +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"fallback\",\"from\":{\"model\":\"claude-opus-5-5\"},\"to\":{\"model\":\"claude-opus-4-8\"}}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n",
			wantModel: "claude-opus-4-8",
		},
		{
			name:      "Anthropic JSON fallback iterations 优先于顶层 model",
			parser:    newJSONUsageParser("anthropic"),
			payload:   `{"type":"message","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":1,"output_tokens":1,"iterations":[{"type":"message","model":"claude-opus-5-5"},{"type":"fallback_message","model":"claude-opus-4-8"}]}}`,
			wantModel: "claude-opus-4-8",
		},
		{
			name:      "Gemini JSON modelVersion",
			parser:    newJSONUsageParser("gemini"),
			payload:   `{"modelVersion":"gemini-3.1-flash-003","candidates":[]}`,
			wantModel: "gemini-3.1-flash-003",
		},
		{
			name:      "Codex JSON 顶层 model",
			parser:    newJSONUsageParser("codex"),
			payload:   `{"id":"resp_1","model":"gpt-5.4-codex-actual","output":[]}`,
			wantModel: "gpt-5.4-codex-actual",
		},
		{
			name:      "不读取任意嵌套 model",
			parser:    newJSONUsageParser("openai"),
			payload:   `{"output":[{"type":"tool_call","model":"image-tool-model"}]}`,
			wantModel: "",
		},
		{
			name:      "拒绝控制字符",
			parser:    newJSONUsageParser("openai"),
			payload:   `{"model":"gpt-5.4\nforged-log"}`,
			wantModel: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.parser.Feed([]byte(tt.payload)); err != nil {
				t.Fatalf("Feed() error = %v", err)
			}
			// JSON 解析器在完整响应结束后统一解析正文；SSE 解析器调用无副作用。
			tt.parser.GetUsage()
			if got := tt.parser.GetResponseModel(); got != tt.wantModel {
				t.Fatalf("GetResponseModel() = %q, want %q", got, tt.wantModel)
			}
		})
	}
}

func TestHasGeminiUsageFields(t *testing.T) {
	t.Parallel()

	if !hasGeminiUsageFields(map[string]any{
		"usageMetadata": map[string]any{"promptTokenCount": float64(1)},
	}) {
		t.Fatal("expected usageMetadata wrapper to be detected")
	}

	if !hasGeminiUsageFields(map[string]any{"promptTokenCount": float64(1)}) {
		t.Fatal("expected promptTokenCount to be detected")
	}

	if !hasGeminiUsageFields(map[string]any{"candidatesTokenCount": float64(1)}) {
		t.Fatal("expected candidatesTokenCount to be detected")
	}

	if hasGeminiUsageFields(map[string]any{}) {
		t.Fatal("expected empty map to not be detected as gemini usage")
	}
}

func TestSSEUsageParser_ParseMessageStart(t *testing.T) {
	// 模拟Claude API的message_start事件
	sseData := `event: message_start
data: {"type":"message_start","message":{"id":"msg_01K9hwVdcx7dF7Cq17pZ8HLD","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-5-20250929","usage":{"cache_creation_input_tokens":278,"cache_read_input_tokens":17558,"input_tokens":12,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0}

	`

	feedAndAssertUsage(t, newSSEUsageParser("anthropic"), sseData, 12, 1, 17558, 278)
}

func TestSSEUsageParser_ParseMessageDelta(t *testing.T) {
	// 模拟message_delta事件（最终usage统计）
	sseData := `event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"cache_creation_input_tokens":278,"cache_read_input_tokens":17558,"input_tokens":12,"output_tokens":73}}

event: message_stop
data: {"type":"message_stop"}

	`

	feedAndAssertUsage(t, newSSEUsageParser("anthropic"), sseData, 12, 73, 17558, 278)
}

func TestSSEUsageParser_NoUsageData(t *testing.T) {
	// 测试没有usage数据的SSE流
	sseData := `event: ping
data: {"type":"ping"}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}

`

	parser := newSSEUsageParser("anthropic") // 测试使用默认平台
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	// 验证usage数据为0
	input, output, cacheRead, cacheCreation := parser.GetUsage()

	if input != 0 || output != 0 || cacheRead != 0 || cacheCreation != 0 {
		t.Errorf("期望所有token统计为0，实际: input=%d, output=%d, cacheRead=%d, cacheCreation=%d",
			input, output, cacheRead, cacheCreation)
	}
}

func TestSSEUsageParser_StreamOutputIgnoresHeartbeat(t *testing.T) {
	parser := newSSEUsageParser("anthropic")
	if err := parser.Feed([]byte("event: ping\ndata: {\"type\":\"ping\"}\n\n")); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	if parser.HasStreamOutput() {
		t.Fatalf("ping heartbeat must not count as stream output")
	}

	if err := parser.Feed([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello\"}}\n\n")); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	if !parser.HasStreamOutput() {
		t.Fatalf("content delta must count as stream output")
	}
}

// [PATCH] TestSSEUsageParser_JSONOnlyErrorFrame 复现不规范上游 bug：
// 上游只发 `data: {"type":"error",...}` 而不带 `event: error` 行（如 sub2api）。
// 修复前：errorType 为空 → 漏判 → hasStreamOutput=true、lastError=nil → 200/0token 假成功不重试。
// 修复后：isErrorPayload 兜底识别 → lastError 被设置、不计为流输出 → 触发现有重试逻辑。
func TestSSEUsageParser_JSONOnlyErrorFrame(t *testing.T) {
	parser := newSSEUsageParser("anthropic")
	// 先来几个 ping，再来一个无 event 行的 JSON error 帧
	stream := "data: {\"type\": \"ping\"}\n\n" +
		"data: {\"type\": \"ping\"}\n\n" +
		"data: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"Concurrency limit exceeded for account, please retry later\"}}\n\n"
	if err := parser.Feed([]byte(stream)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	if parser.HasStreamOutput() {
		t.Fatalf("JSON-only error frame must not count as stream output")
	}
	if parser.GetLastError() == nil {
		t.Fatalf("JSON-only error frame must be captured as lastError for retry")
	}
}

// [PATCH] TestSSEUsageParser_JSONOnlyErrorFrameNestedOnly 覆盖只有 error 对象、无顶层 type 的格式。
func TestSSEUsageParser_JSONOnlyErrorFrameNestedOnly(t *testing.T) {
	parser := newSSEUsageParser("openai")
	if err := parser.Feed([]byte("data: {\"error\":{\"message\":\"upstream boom\",\"type\":\"server_error\"}}\n\n")); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	if parser.GetLastError() == nil {
		t.Fatalf("nested error object must be captured as lastError")
	}
}

// [PATCH] TestSSEUsageParser_NormalContentNotMisflaggedAsError 确保正常内容不被误判为 error。
func TestSSEUsageParser_NormalContentNotMisflaggedAsError(t *testing.T) {
	parser := newSSEUsageParser("anthropic")
	// 正常文本增量 + 一个 error 字段为 null 的帧，都不应被判成 error
	stream := "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
		"data: {\"type\":\"message_delta\",\"error\":null,\"usage\":{\"output_tokens\":5}}\n\n"
	if err := parser.Feed([]byte(stream)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	if parser.GetLastError() != nil {
		t.Fatalf("normal content must not be flagged as error, got: %s", parser.GetLastError())
	}
	if !parser.HasStreamOutput() {
		t.Fatalf("normal content delta must count as stream output")
	}
}

// [PATCH] OpenAI Responses API 的失败终态：event/type 都是 response.failed，
// error 嵌在 response.error 下。漏判会把限流当 HTTP 200 成功。
func TestSSEUsageParser_ResponseFailedEvent(t *testing.T) {
	parser := newSSEUsageParser("codex")
	stream := "event: response.failed\n" +
		`data: {"type":"response.failed","response":{"id":"resp_5ca0fb7943504d6a93576c7fb7e3a760","object":"response","model":"gpt-5.6-sol","status":"failed","output":[],"error":{"code":"rate_limit_exceeded","message":"Upstream rate limit exceeded, please retry later"}}}` +
		"\n\n"
	if err := parser.Feed([]byte(stream)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	if parser.HasStreamOutput() {
		t.Fatalf("response.failed must not count as stream output")
	}
	lastErr := parser.GetLastError()
	if lastErr == nil {
		t.Fatalf("response.failed must be captured as lastError")
	}
	if !strings.Contains(string(lastErr), "rate_limit_exceeded") {
		t.Fatalf("lastError should preserve nested rate_limit payload, got: %s", lastErr)
	}
}

// 中转站会在带错误码的 error 事件前后补发不带 error 的 response.failed（字段按字母序、
// null 被省略）。无论顺序如何，记录的错误都必须保留错误码。
func TestSSEUsageParser_DetailLessResponseFailedKeepsErrorDetail(t *testing.T) {
	const (
		failed   = "event: response.failed\n" + `data: {"response":{"id":"resp_relay","model":"gpt-5.5","object":"response","output":[],"status":"failed"},"type":"response.failed"}` + "\n\n"
		detailed = "event: error\n" + `data: {"type":"error","error":{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"Encrypted function output content could not be decrypted or decoded.","param":null},"sequence_number":1}` + "\n\n"
	)
	for name, stream := range map[string]string{
		"failed_before_error": failed + detailed,
		"failed_after_error":  detailed + failed,
	} {
		t.Run(name, func(t *testing.T) {
			parser := newSSEUsageParser("codex")
			if err := parser.Feed([]byte(stream)); err != nil {
				t.Fatalf("Feed失败: %v", err)
			}
			if got := gjson.GetBytes(parser.GetLastError(), "error.code").String(); got != "invalid_encrypted_content" {
				t.Fatalf("lastError lost the error code: %s", parser.GetLastError())
			}
		})
	}
}

// [PATCH] 仅 data 行、无 event 行的 response.failed（与 JSON-only error 对称）。
func TestSSEUsageParser_ResponseFailedJSONOnly(t *testing.T) {
	parser := newSSEUsageParser("openai")
	stream := `data: {"type":"response.failed","response":{"status":"failed","error":{"code":"rate_limit_exceeded","message":"Upstream rate limit exceeded, please retry later"}}}` + "\n\n"
	if err := parser.Feed([]byte(stream)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	if parser.GetLastError() == nil {
		t.Fatalf("JSON-only response.failed must be captured as lastError")
	}
	if parser.HasStreamOutput() {
		t.Fatalf("JSON-only response.failed must not count as stream output")
	}
}

// ============================================================================
// 边界测试：分块读取（真实SSE流场景）
// ============================================================================

func TestSSEUsageParser_ChunkedReading(t *testing.T) {
	// 真实场景：SSE流分多次到达，可能在任意位置切割
	chunks := []string{
		"event: mess",                                // 第1块：事件名被切割
		"age_start\ndata: {\"message\":{\"usa",       // 第2块：JSON被切割
		"ge\":{\"input_tokens\":100,\"output_tok",    // 第3块：JSON继续
		"ens\":50}}}\n\n",                            // 第4块：事件结束
		"event: ping\ndata: {\"type\":\"ping\"}\n\n", // 第5块：完整事件
	}

	parser := newSSEUsageParser("anthropic") // 测试使用默认平台
	for i, chunk := range chunks {
		if err := parser.Feed([]byte(chunk)); err != nil {
			t.Fatalf("Feed第%d块失败: %v", i+1, err)
		}
	}

	input, output, _, _ := parser.GetUsage()
	if input != 100 {
		t.Errorf("InputTokens = %d, 期望 100", input)
	}
	if output != 50 {
		t.Errorf("OutputTokens = %d, 期望 50", output)
	}
}

func TestSSEUsageParser_JSONBoundaryCut(t *testing.T) {
	// 极端场景：JSON在引号、冒号、花括号等位置被切割
	chunks := []string{
		"event: message_start\ndata: {\"", // 在引号后切割
		"message",                         // 键名
		"\":{\"usage\"",                   // 在引号和冒号处切割
		":{\"input_tokens\":",             // 冒号后切割
		"999}}}\n\n",                      // 数字和结束
	}

	parser := newSSEUsageParser("anthropic") // 测试使用默认平台
	for _, chunk := range chunks {
		if err := parser.Feed([]byte(chunk)); err != nil {
			t.Fatalf("Feed失败: %v (chunk: %s)", err, chunk)
		}
	}

	input, _, _, _ := parser.GetUsage()
	if input != 999 {
		t.Errorf("InputTokens = %d, 期望 999", input)
	}
}

func TestSSEUsageParser_MultipleEvents(t *testing.T) {
	// 测试多个usage事件的累积更新（message_delta会覆盖output_tokens）
	events := []string{
		"event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n",
		"event: message_delta\ndata: {\"usage\":{\"output_tokens\":20}}\n\n",
		"event: message_delta\ndata: {\"usage\":{\"output_tokens\":30}}\n\n", // 最终值
	}

	parser := newSSEUsageParser("anthropic") // 测试使用默认平台
	for _, event := range events {
		if err := parser.Feed([]byte(event)); err != nil {
			t.Fatalf("Feed失败: %v", err)
		}
	}

	input, output, _, _ := parser.GetUsage()
	if input != 10 {
		t.Errorf("InputTokens = %d, 期望 10", input)
	}
	if output != 30 { // 被最后一次message_delta覆盖
		t.Errorf("OutputTokens = %d, 期望 30", output)
	}
}

func TestSSEUsageParser_MessageDeltaWithZeroInputTokens(t *testing.T) {
	// 测试某些中间代理（如anyrouter）在message_delta中添加input_tokens:0的场景
	// 期望：input_tokens应保留message_start中的值，不被0覆盖
	events := []string{
		"event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":2011,\"output_tokens\":1}}}\n\n",
		"event: message_delta\ndata: {\"usage\":{\"input_tokens\":0,\"output_tokens\":144}}\n\n",
	}

	parser := newSSEUsageParser("anthropic")
	for _, event := range events {
		if err := parser.Feed([]byte(event)); err != nil {
			t.Fatalf("Feed失败: %v", err)
		}
	}

	input, output, _, _ := parser.GetUsage()
	if input != 2011 {
		t.Errorf("InputTokens = %d, 期望 2011（不应被message_delta中的0覆盖）", input)
	}
	if output != 144 {
		t.Errorf("OutputTokens = %d, 期望 144", output)
	}
}

func TestSSEUsageParser_AnthropicPlaceholderZerosPreserveProductionUsage(t *testing.T) {
	sseData := `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":2,"output_tokens":0,"cache_read_input_tokens":169296,"cache_creation_input_tokens":2613,"cache_creation":{"ephemeral_5m_input_tokens":2613,"ephemeral_1h_input_tokens":0}}}}

event: message_delta
data: {"type":"message_delta","usage":{"input_tokens":0,"output_tokens":1378,"cache_read_input_tokens":169296,"cache_creation_input_tokens":2613,"cache_creation":{"ephemeral_5m_input_tokens":2613,"ephemeral_1h_input_tokens":0}}}

event: message_stop
data: {"type":"message_stop","usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0}}}

`

	parser := newSSEUsageParser("anthropic")
	feedAndAssertUsage(t, parser, sseData, 2, 1378, 169296, 2613)
	if parser.Cache5mInputTokens != 2613 || parser.Cache1hInputTokens != 0 {
		t.Fatalf("cache breakdown = %d/%d, want 2613/0", parser.Cache5mInputTokens, parser.Cache1hInputTokens)
	}
	if parser.CacheCreationInputTokens != parser.Cache5mInputTokens+parser.Cache1hInputTokens {
		t.Fatalf("cache aggregate=%d, breakdown sum=%d", parser.CacheCreationInputTokens, parser.Cache5mInputTokens+parser.Cache1hInputTokens)
	}
	if !parser.IsStreamComplete() {
		t.Fatal("message_stop 仍应标记流完成")
	}
}

// web_search 按 $10/1K 次计费；server_tool_use 是累计快照，message_stop 的 0 占位不能抹掉它。
func TestUsageParser_AnthropicWebSearchRequestsBilledPerCall(t *testing.T) {
	const sseData = `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":0,"server_tool_use":{"web_search_requests":0}}}}

event: message_delta
data: {"type":"message_delta","usage":{"output_tokens":42,"server_tool_use":{"web_search_requests":2}}}

event: message_stop
data: {"type":"message_stop","usage":{"input_tokens":0,"output_tokens":0,"server_tool_use":{"web_search_requests":0}}}

`
	tests := []struct {
		name   string
		parser usageParser
		body   string
		want   float64
	}{
		{name: "stream", parser: newSSEUsageParser("anthropic"), body: sseData, want: 0.02},
		{
			name:   "non-stream",
			parser: newJSONUsageParser("anthropic"),
			body:   `{"type":"message","usage":{"input_tokens":10,"output_tokens":42,"server_tool_use":{"web_search_requests":3}}}`,
			want:   0.03,
		},
		// text/plain 回退：JSON 解析器自身扫描与 SSE 回退各见到一次同一快照，只能计一次。
		{name: "text/plain SSE fallback", parser: newJSONUsageParser("anthropic"), body: sseData, want: 0.02},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.parser.Feed([]byte(tt.body)); err != nil {
				t.Fatalf("Feed: %v", err)
			}
			if in, out, _, _ := tt.parser.GetUsage(); in != 10 || out != 42 {
				t.Fatalf("usage=%d/%d, want 10/42", in, out)
			}
			if got := tt.parser.GetToolCostUSD(); math.Abs(got-tt.want) > 1e-9 {
				t.Fatalf("tool cost=%v, want %v", got, tt.want)
			}
		})
	}
}

func TestSSEUsageParser_AnthropicOutputZeroThenPositive(t *testing.T) {
	sseData := `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":0}}}

event: message_delta
data: {"type":"message_delta","usage":{"output_tokens":73}}

`

	feedAndAssertUsage(t, newSSEUsageParser("anthropic"), sseData, 10, 73, 0, 0)
}

func TestSSEUsageParser_AnthropicLaterPositiveSnapshotCanDecrease(t *testing.T) {
	sseData := `event: message_delta
data: {"type":"message_delta","usage":{"output_tokens":100,"cache_read_input_tokens":900}}

event: message_delta
data: {"type":"message_delta","usage":{"output_tokens":80,"cache_read_input_tokens":700}}

`

	feedAndAssertUsage(t, newSSEUsageParser("anthropic"), sseData, 0, 80, 700, 0)
}

func TestSSEUsageParser_AnthropicUsageOnlyInMessageStop(t *testing.T) {
	sseData := `event: message_stop
data: {"type":"message_stop","usage":{"input_tokens":12,"output_tokens":73,"cache_read_input_tokens":17558,"cache_creation_input_tokens":278}}

`

	parser := newSSEUsageParser("anthropic")
	feedAndAssertUsage(t, parser, sseData, 12, 73, 17558, 278)
	if parser.Cache5mInputTokens != 278 || parser.Cache1hInputTokens != 0 {
		t.Fatalf("aggregate-only cache breakdown = %d/%d, want 278/0", parser.Cache5mInputTokens, parser.Cache1hInputTokens)
	}
	if !parser.IsStreamComplete() {
		t.Fatal("message_stop-only usage 应保留终止语义")
	}
}

func TestSSEUsageParser_AnthropicCacheCreationSnapshots(t *testing.T) {
	tests := []struct {
		name          string
		sseData       string
		wantAggregate int
		want5m        int
		want1h        int
	}{
		{
			name: "1h-only snapshot clears previous 5m",
			sseData: `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":1,"cache_creation_input_tokens":500,"cache_creation":{"ephemeral_5m_input_tokens":300,"ephemeral_1h_input_tokens":200}}}}

event: message_delta
data: {"type":"message_delta","usage":{"cache_creation_input_tokens":500,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":500}}}

`,
			wantAggregate: 500,
			want5m:        0,
			want1h:        500,
		},
		{
			name: "mixed 5m and 1h snapshot",
			sseData: `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":1,"cache_creation_input_tokens":999,"cache_creation":{"ephemeral_5m_input_tokens":300,"ephemeral_1h_input_tokens":200}}}}

`,
			wantAggregate: 500,
			want5m:        300,
			want1h:        200,
		},
		{
			name: "all zero usage remains zero",
			sseData: `event: message_stop
data: {"type":"message_stop","usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0}}}

`,
			wantAggregate: 0,
			want5m:        0,
			want1h:        0,
		},
		{
			// 真实 Anthropic 帧形状：message_delta 只重发 aggregate，不带 cache_creation
			name: "aggregate-only delta matching known split keeps 1h",
			sseData: `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":4,"cache_creation_input_tokens":10117,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":10117}}}}

event: message_delta
data: {"type":"message_delta","usage":{"input_tokens":4,"cache_creation_input_tokens":10117,"cache_read_input_tokens":0,"output_tokens":4}}

`,
			wantAggregate: 10117,
			want5m:        0,
			want1h:        10117,
		},
		{
			name: "aggregate-only falls back to 5m and clears 1h",
			sseData: `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":1,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":500}}}}

event: message_delta
data: {"type":"message_delta","usage":{"cache_creation_input_tokens":80}}

`,
			wantAggregate: 80,
			want5m:        80,
			want1h:        0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parser := newSSEUsageParser("anthropic")
			if err := parser.Feed([]byte(tt.sseData)); err != nil {
				t.Fatalf("Feed失败: %v", err)
			}
			if parser.CacheCreationInputTokens != tt.wantAggregate || parser.Cache5mInputTokens != tt.want5m || parser.Cache1hInputTokens != tt.want1h {
				t.Fatalf("cache aggregate/5m/1h = %d/%d/%d, want %d/%d/%d",
					parser.CacheCreationInputTokens, parser.Cache5mInputTokens, parser.Cache1hInputTokens,
					tt.wantAggregate, tt.want5m, tt.want1h)
			}
			if parser.CacheCreationInputTokens != parser.Cache5mInputTokens+parser.Cache1hInputTokens {
				t.Fatalf("cache aggregate=%d, breakdown sum=%d", parser.CacheCreationInputTokens, parser.Cache5mInputTokens+parser.Cache1hInputTokens)
			}
		})
	}
}

func TestUsageParser_AnthropicCacheCreationIterations(t *testing.T) {
	tests := []struct {
		name       string
		fields     string
		iterations string
		want5m     int
		want1h     int
	}{
		{
			name:       "recover mixed lifetimes",
			fields:     `"cache_creation_input_tokens":8846`,
			iterations: `[{"type":"message","cache_creation_input_tokens":3036,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":3036}},{"type":"message","cache_creation_input_tokens":5810,"cache_creation":{"ephemeral_5m_input_tokens":5810,"ephemeral_1h_input_tokens":0}}]`,
			want5m:     5810, want1h: 3036,
		},
		{name: "explicit zero iteration needs no split", iterations: `[{"cache_creation_input_tokens":0},{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_1h_input_tokens":80}}]`, want1h: 80},
		{name: "complete split needs no iteration aggregate", iterations: `[{"cache_creation":{"ephemeral_5m_input_tokens":20,"ephemeral_1h_input_tokens":60}}]`, want5m: 20, want1h: 60},
		{name: "non-message iterations excluded", iterations: `[{"type":"compaction","cache_creation_input_tokens":999},{"type":"message","cache_creation_input_tokens":80,"cache_creation":{"ephemeral_1h_input_tokens":80}}]`, want1h: 80},
		{name: "missing iteration count is not zero", iterations: `[{}, {"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_1h_input_tokens":80}}]`, want5m: 80},
		{name: "positive iteration missing split", iterations: `[{"cache_creation_input_tokens":1},{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_1h_input_tokens":80}}]`, want5m: 80},
		{name: "partial split without iteration aggregate", iterations: `[{"cache_creation":{"ephemeral_1h_input_tokens":80}}]`, want5m: 80},
		{name: "iteration sum differs from aggregate", iterations: `[{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_1h_input_tokens":79}}]`, want5m: 80},
		{name: "global sum differs from aggregate", iterations: `[{"cache_creation_input_tokens":79,"cache_creation":{"ephemeral_1h_input_tokens":79}}]`, want5m: 80},
		{name: "negative bucket is invalid", iterations: `[{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_5m_input_tokens":-1,"ephemeral_1h_input_tokens":80}}]`, want5m: 80},
		{name: "negative iteration aggregate is invalid", iterations: `[{"cache_creation_input_tokens":-1,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":80}}]`, want5m: 80},
		{name: "fractional bucket is invalid", iterations: `[{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_5m_input_tokens":0.5,"ephemeral_1h_input_tokens":80}}]`, want5m: 80},
		{name: "overflow bucket is invalid", iterations: `[{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_5m_input_tokens":1e30,"ephemeral_1h_input_tokens":80}}]`, want5m: 80},
		{name: "sum cannot overflow", iterations: `[{"cache_creation":{"ephemeral_5m_input_tokens":8e18,"ephemeral_1h_input_tokens":8e18}}]`, want5m: 80},
		{name: "unknown ttl is not a known bucket", iterations: `[{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_1h_input_tokens":80,"ephemeral_12h_input_tokens":10}}]`, want5m: 80},
		{name: "string count is invalid", iterations: `[{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_5m_input_tokens":"0","ephemeral_1h_input_tokens":80}}]`, want5m: 80},
		{name: "malformed iteration is invalid", iterations: `[null,{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_1h_input_tokens":80}}]`, want5m: 80},
		{name: "malformed zero split is invalid", iterations: `[{"cache_creation_input_tokens":0,"cache_creation":null},{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_1h_input_tokens":80}}]`, want5m: 80},
		{name: "empty iterations", iterations: `[]`, want5m: 80},
		{name: "top split wins", fields: `"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_5m_input_tokens":30,"ephemeral_1h_input_tokens":50}`, iterations: `[{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_1h_input_tokens":80}}]`, want5m: 30, want1h: 50},
		{name: "top zero split is present", fields: `"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0}`, iterations: `[{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_1h_input_tokens":80}}]`, want5m: 80},
		{name: "missing aggregate prevents recovery", fields: `"output_tokens":2`, iterations: `[{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_1h_input_tokens":80}}]`},
		{name: "zero aggregate prevents recovery", fields: `"cache_creation_input_tokens":0`, iterations: `[{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_1h_input_tokens":80}}]`},
		{name: "invalid aggregate prevents recovery", fields: `"cache_creation_input_tokens":1e30`, iterations: `[{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_1h_input_tokens":80}}]`},
		{name: "fractional aggregate prevents recovery", fields: `"cache_creation_input_tokens":80.5`, iterations: `[{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_1h_input_tokens":80}}]`, want5m: 80},
	}
	for _, tt := range tests {
		for _, kind := range []string{"json", "sse"} {
			t.Run(tt.name+"/"+kind, func(t *testing.T) {
				fields := tt.fields
				if fields == "" {
					fields = `"cache_creation_input_tokens":80`
				}
				body := `{"usage":{"input_tokens":1,` + fields + `,"iterations":` + tt.iterations + `}}`
				var parser usageParser = newJSONUsageParser("anthropic")
				if kind == "sse" {
					parser = newSSEUsageParser("anthropic")
					body = "event: message_delta\ndata: " + body + "\n\n"
				}
				if err := parser.Feed([]byte(body)); err != nil {
					t.Fatal(err)
				}
				input, output, cacheRead, total := parser.GetUsage()
				cache5m, cache1h, _ := parser.GetCacheBreakdown()
				if total != tt.want5m+tt.want1h || cache5m != tt.want5m || cache1h != tt.want1h {
					t.Fatalf("cache total/5m/1h = %d/%d/%d, want %d/%d/%d", total, cache5m, cache1h, tt.want5m+tt.want1h, tt.want5m, tt.want1h)
				}
				res := &fwResult{InputTokens: input, OutputTokens: output, CacheReadInputTokens: cacheRead, Cache5mInputTokens: cache5m, Cache1hInputTokens: cache1h}
				// 自定义输入价 $1/MTok：5m 写入 1.25 倍，1h 写入 2 倍。
				priceValue := 1.0
				price := &util.CustomModelPrice{InputPrice: &priceValue, OutputPrice: &priceValue}
				wantCost := (float64(input+output) + 1.25*float64(tt.want5m) + 2*float64(tt.want1h)) / 1_000_000
				if cost := computeRequestCostWithPrice("claude-sonnet-4-6", "", price, res); !floatEquals(cost, wantCost) {
					t.Fatalf("cost = %g, want %g", cost, wantCost)
				}
			})
		}
	}
}

func TestSSEUsageParser_AnthropicCacheCreationIterationSnapshots(t *testing.T) {
	parser := newSSEUsageParser("anthropic")
	steps := []struct {
		usage  string
		want5m int
		want1h int
	}{
		{`{"cache_creation_input_tokens":3036,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":3036}}`, 0, 3036},
		{`{"cache_creation_input_tokens":8846,"iterations":[{"cache_creation_input_tokens":3036,"cache_creation":{"ephemeral_1h_input_tokens":3036}},{"cache_creation_input_tokens":5810,"cache_creation":{"ephemeral_5m_input_tokens":5810}}]}`, 5810, 3036},
		{`{"cache_creation_input_tokens":8846,"iterations":[{"cache_creation_input_tokens":3036,"cache_creation":{"ephemeral_1h_input_tokens":3036}},{"cache_creation_input_tokens":5810,"cache_creation":{"ephemeral_5m_input_tokens":5810}}]}`, 5810, 3036},
		{`{"cache_creation_input_tokens":50,"iterations":[{"cache_creation_input_tokens":50,"cache_creation":{"ephemeral_5m_input_tokens":20,"ephemeral_1h_input_tokens":30}}]}`, 20, 30},
		{`{"cache_creation_input_tokens":50,"iterations":[{"cache_creation_input_tokens":50,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":50}}]}`, 0, 50},
		{`{"cache_creation_input_tokens":0,"iterations":[{"cache_creation_input_tokens":80,"cache_creation":{"ephemeral_1h_input_tokens":80}}]}`, 0, 50},
		{`{"cache_creation_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0}}`, 0, 50},
		{`{"cache_creation_input_tokens":50}`, 0, 50},
	}
	for i, step := range steps {
		body := "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":" + step.usage + "}\n\n"
		if err := parser.Feed([]byte(body)); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		_, _, _, total := parser.GetUsage()
		cache5m, cache1h, _ := parser.GetCacheBreakdown()
		if total != step.want5m+step.want1h || cache5m != step.want5m || cache1h != step.want1h {
			t.Fatalf("step %d: total/5m/1h = %d/%d/%d, want %d/%d/%d", i, total, cache5m, cache1h, step.want5m+step.want1h, step.want5m, step.want1h)
		}
	}
}

func TestSSEUsageParser_AnthropicPlaceholderZerosInOversizedEvent(t *testing.T) {
	parser := newSSEUsageParser("anthropic")
	start := `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":2,"output_tokens":1378,"cache_read_input_tokens":169296,"cache_creation_input_tokens":2613,"cache_creation":{"ephemeral_5m_input_tokens":2613,"ephemeral_1h_input_tokens":0}}}}

`
	if err := parser.Feed([]byte(start)); err != nil {
		t.Fatalf("Feed start 失败: %v", err)
	}

	chunks := []string{
		"event: .\n",
		`data: {"type":".","padding":"`,
		strings.Repeat("a", maxSSEEventSize+1),
		`","usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0}}}` + "\n\n",
	}
	for i, chunk := range chunks {
		if err := parser.Feed([]byte(chunk)); err != nil {
			t.Fatalf("Feed第%d块失败: %v", i+1, err)
		}
	}

	feedAndAssertUsage(t, parser, "", 2, 1378, 169296, 2613)
	if parser.CacheCreationInputTokens != parser.Cache5mInputTokens+parser.Cache1hInputTokens {
		t.Fatalf("cache aggregate=%d, breakdown sum=%d", parser.CacheCreationInputTokens, parser.Cache5mInputTokens+parser.Cache1hInputTokens)
	}
}

func TestSSEUsageParser_OpenAIResponsesPlaceholderZerosPreserveUsage(t *testing.T) {
	sseData := `event: response.in_progress
data: {"type":"response.in_progress","usage":{"input_tokens":120,"input_tokens_details":{"cached_tokens":20,"cache_write_tokens":10},"output_tokens":70}}

event: response.completed
data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":0,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":0}}}

`

	parser := newSSEUsageParser("openai")
	feedAndAssertUsage(t, parser, sseData, 90, 70, 20, 10)
	if parser.Cache5mInputTokens != 10 || parser.Cache1hInputTokens != 0 {
		t.Fatalf("Responses cache breakdown = %d/%d, want 10/0", parser.Cache5mInputTokens, parser.Cache1hInputTokens)
	}
	if !parser.IsStreamComplete() {
		t.Fatal("response.completed 应保留终止语义")
	}
}

// ============================================================================
// 防御性测试：恶意输入
// ============================================================================

func TestSSEUsageParser_MalformedJSON(t *testing.T) {
	// 畸形JSON不应导致崩溃，应静默跳过并记录日志
	malformed := `event: message_start
data: {"message":{"usage":{"input_tokens":INVALID}}}

`

	parser := newSSEUsageParser("anthropic") // 测试使用默认平台
	// 不应panic
	if err := parser.Feed([]byte(malformed)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	// usage应该为0（解析失败）
	input, _, _, _ := parser.GetUsage()
	if input != 0 {
		t.Errorf("畸形JSON不应解析出token数据，实际: input=%d", input)
	}
}

func TestSSEUsageParser_OversizedEvent(t *testing.T) {
	// 超大事件应触发保护机制但不中断流传输，也不能影响后续事件解析
	parser := newSSEUsageParser("anthropic") // 测试使用默认平台

	// 构造1MB+的数据
	hugeData := "event: test\ndata: " + strings.Repeat("A", maxSSEEventSize+1) + "\n\n"

	err := parser.Feed([]byte(hugeData))
	if err != nil {
		t.Errorf("不应返回错误以保证流传输继续，实际返回: %v", err)
	}
	if parser.oversized {
		t.Error("超大事件结束后应恢复usage解析")
	}

	// 验证后续Feed继续处理
	err2 := parser.Feed([]byte("event: message_delta\ndata: {\"usage\":{\"input_tokens\":12,\"output_tokens\":73}}\n\n"))
	if err2 != nil {
		t.Errorf("oversized后的Feed应返回nil: %v", err2)
	}
	input, output, _, _ := parser.GetUsage()
	if input != 12 || output != 73 {
		t.Fatalf("oversized后应继续解析usage，实际 input=%d output=%d", input, output)
	}
}

func TestSSEUsageParser_EmptyInput(t *testing.T) {
	parser := newSSEUsageParser("anthropic") // 测试使用默认平台
	if err := parser.Feed([]byte("")); err != nil {
		t.Fatalf("空输入不应失败: %v", err)
	}
	if err := parser.Feed(nil); err != nil {
		t.Fatalf("nil输入不应失败: %v", err)
	}
}

func TestSSEUsageParser_InvalidEventType(t *testing.T) {
	// [INFO] 黑名单模式（2025-12-07）：未知事件类型也会尝试提取usage
	// 原因：anyrouter等聚合服务使用非标准事件类型（如"."），需要兼容
	sseData := `event: unknown_event
data: {"usage":{"input_tokens":999}}

`

	parser := newSSEUsageParser("anthropic")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	input, _, _, _ := parser.GetUsage()
	// 新预期：未知事件类型也会被解析
	if input != 999 {
		t.Errorf("黑名单模式下应提取usage，实际: input=%d, 期望: 999", input)
	}
}

func TestSSEUsageParser_ParseCodexResponseCompleted(t *testing.T) {
	// 模拟OpenAI Responses API (Codex)的response.completed事件
	// Codex使用input_tokens + input_tokens_details.cached_tokens格式
	// [INFO] 重构后：GetUsage()返回归一化的billable input (10309-6016=4293)
	sseData := `event: response.completed
data: {"type":"response.completed","sequence_number":28,"response":{"id":"resp_0d0d42598bd5c52c01691a963247dc81969f6ece7ebc78d882","object":"response","created_at":1763350066,"status":"completed","usage":{"input_tokens":10309,"input_tokens_details":{"cached_tokens":6016},"output_tokens":17,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":10326}}}

	`

	feedAndAssertUsage(t, newSSEUsageParser("codex"), sseData, 4293, 17, 6016, 0)
}

func TestSSEUsageParser_CodexResponseFailedRetainsUsage(t *testing.T) {
	sseData := `event: response.failed
data: {"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"failed after work"},"usage":{"input_tokens":120,"input_tokens_details":{"cached_tokens":20},"output_tokens":7,"total_tokens":127}}}

`
	parser := newSSEUsageParser("codex")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed response.failed: %v", err)
	}
	input, output, cacheRead, _ := parser.GetUsage()
	if input != 100 || output != 7 || cacheRead != 20 {
		t.Fatalf("failed response usage input=%d output=%d cache=%d, want 100/7/20", input, output, cacheRead)
	}
	if parser.GetLastError() == nil {
		t.Fatal("response.failed must still be classified as an upstream error")
	}
}

func TestSSEUsageParser_CodexCacheWriteTokens(t *testing.T) {
	// OpenAI Responses / Codex: input_tokens_details.cache_write_tokens 是缓存建立字段
	// input_tokens 包含 cached_tokens 与 cache_write_tokens，需全部扣除避免双计
	// billable = 121114 - 119936 - 640 = 538
	sseData := `event: response.completed
data: {"type":"response.completed","response":{"usage":{"input_tokens":121114,"input_tokens_details":{"cached_tokens":119936,"cache_write_tokens":640},"output_tokens":15247,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":136361}}}

`

	parser := newSSEUsageParser("codex")
	feedAndAssertUsage(t, parser, sseData, 538, 15247, 119936, 640)
	if parser.Cache5mInputTokens != 640 {
		t.Errorf("Cache5mInputTokens = %d, 期望 640（OpenAI cache write 按 5m 写价计费）", parser.Cache5mInputTokens)
	}
}

func TestJSONUsageParser_CodexCacheWriteTokens(t *testing.T) {
	jsonData := `{"id":"resp_1","object":"response","status":"completed","usage":{"input_tokens":121114,"input_tokens_details":{"cached_tokens":119936,"cache_write_tokens":640},"output_tokens":15247,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":136361}}`

	parser := newJSONUsageParser("codex")
	if err := parser.Feed([]byte(jsonData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	input, output, cacheRead, cacheCreation := parser.GetUsage()
	if input != 538 || output != 15247 || cacheRead != 119936 || cacheCreation != 640 {
		t.Fatalf("GetUsage() = (%d,%d,%d,%d), want (538,15247,119936,640)", input, output, cacheRead, cacheCreation)
	}
	if parser.Cache5mInputTokens != 640 {
		t.Errorf("Cache5mInputTokens = %d, 期望 640", parser.Cache5mInputTokens)
	}
}

func TestSSEUsageParser_CodexReasoningTokens(t *testing.T) {
	sseData := `event: response.completed
data: {"type":"response.completed","response":{"usage":{"input_tokens":10309,"input_tokens_details":{"cached_tokens":6016},"output_tokens":1234,"output_tokens_details":{"reasoning_tokens":987},"total_tokens":11543}}}

`

	parser := newSSEUsageParser("codex")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	if got := parser.GetReasoningTokens(); got != 987 {
		t.Fatalf("reasoning tokens=%d, want 987", got)
	}
}

func TestSSEUsageParser_RecoversAfterOversizedEvent(t *testing.T) {
	parser := newSSEUsageParser("codex")
	chunks := []string{
		"event: response.image_generation_call.partial_image\n",
		`data: {"type":"response.image_generation_call.partial_image","partial_image_b64":"`,
		strings.Repeat("a", maxSSEEventSize+1),
		`"}` + "\n\n",
		"event: response.completed\n",
		`data: {"type":"response.completed","response":{"usage":{"input_tokens":7765,"input_tokens_details":{"cached_tokens":0},"output_tokens":379,"total_tokens":8144}}}` + "\n\n",
	}

	for i, chunk := range chunks {
		if err := parser.Feed([]byte(chunk)); err != nil {
			t.Fatalf("Feed第%d块失败: %v", i+1, err)
		}
	}

	input, output, cacheRead, cacheCreation := parser.GetUsage()
	if input != 7765 || output != 379 || cacheRead != 0 || cacheCreation != 0 {
		t.Fatalf("oversized event后未提取最终usage: input=%d output=%d cacheRead=%d cacheCreation=%d",
			input, output, cacheRead, cacheCreation)
	}
}

/**
 * @brief 多行 SSE 中的正式用量优先于后续临时用量，分片方式不能改变计费。
 * @param t 测试上下文。
 */
func TestSSEUsageParser_GeminiMultilineUsage(t *testing.T) {
	parser := newSSEUsageParser("gemini")
	for _, frame := range []string{
		"data: {\"usageMetadata\":{\ndata: \"promptTokenCount\":12,\"candidatesTokenCount\":5}}\n\n",
		`data: {"cpaUsageMetadata":{"promptTokenCount":100,"candidatesTokenCount":2}}` + "\n\n",
		`data: {"usageMetadata":{"cachedContentTokenCount":4}}` + "\n\n",
	} {
		if err := parser.Feed([]byte(frame)); err != nil {
			t.Fatal(err)
		}
	}
	if input, output, cached, _ := parser.GetUsage(); input != 8 || output != 5 || cached != 4 {
		t.Fatalf("input/output/cache = %d/%d/%d, want 8/5/4", input, output, cached)
	}
}

/**
 * @brief 超限分片只能采信 Gemini 响应顶层用量，工具参数不能改变计费。
 * @param t 测试上下文。
 */
func TestGeminiOversizedUsage(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, key string
		parser            usageParser
	}{
		{"JSON", "", "usageMetadata", newJSONUsageParser("gemini")},
		{"SSE", "data: ", "usageMetadata", newSSEUsageParser("gemini")},
		{"filtered SSE", "data: ", "cpaUsageMetadata", newSSEUsageParser("gemini")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, chunk := range []string{
				tc.prefix + `{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"text":"`,
				strings.Repeat("a", max(maxUsageBodySize, maxSSEEventSize)+1),
				`","usage":{"candidatesTokenCount":500}}}}]}}],"` + tc.key + `":{"promptTokenCount":10,"totalTokenCount":15}}` + "\n\n",
			} {
				if err := tc.parser.Feed([]byte(chunk)); err != nil {
					t.Fatal(err)
				}
			}
			if input, output, _, _ := tc.parser.GetUsage(); input != 10 || output != 5 {
				t.Fatalf("input/output = %d/%d, want 10/5", input, output)
			}
		})
	}
}

func TestSSEUsageParser_ExtractsUsageFromOversizedCompletedEvent(t *testing.T) {
	parser := newSSEUsageParser("codex")
	chunks := []string{
		"event: response.completed\n",
		`data: {"type":"response.completed","response":{"id":"resp_1","output":[{"type":"image_generation_call","result":"`,
		strings.Repeat("a", maxSSEEventSize+1),
		`"}],"tool_usage":{"image_gen":{"input_tokens":54,"output_tokens":1372,"total_tokens":1426}},"usage":{"input_tokens":2269,"input_tokens_details":{"cached_tokens":0},"output_tokens":67,"total_tokens":2336}}}` + "\n\n",
	}

	for i, chunk := range chunks {
		if err := parser.Feed([]byte(chunk)); err != nil {
			t.Fatalf("Feed第%d块失败: %v", i+1, err)
		}
	}

	input, output, cacheRead, cacheCreation := parser.GetUsage()
	if input != 2269 || output != 67 || cacheRead != 0 || cacheCreation != 0 {
		t.Fatalf("oversized response.completed未提取usage: input=%d output=%d cacheRead=%d cacheCreation=%d",
			input, output, cacheRead, cacheCreation)
	}
}

func TestJSONUsageParser_ExtractsImageGenerationToolCost(t *testing.T) {
	body := `{"type":"response.completed","response":{"tools":[{"type":"image_generation","model":"gpt-image-2"}],"tool_usage":{"image_gen":{"input_tokens":30,"input_tokens_details":{"text_tokens":10,"image_tokens":20},"output_tokens":30,"output_tokens_details":{"image_tokens":30},"total_tokens":60}},"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":0},"output_tokens":20,"total_tokens":120}}}`

	parser := newJSONUsageParser("codex")
	if err := parser.Feed([]byte(body)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	parser.GetUsage()

	expected := (10*5.00 + 20*8.00 + 30*30.00) / 1_000_000
	if got := parser.GetToolCostUSD(); !floatEquals(got, expected) {
		t.Fatalf("image generation tool cost = %.6f, 期望 %.6f", got, expected)
	}
}

func TestSSEUsageParser_ExtractsImageGenerationToolCost(t *testing.T) {
	sseData := `event: response.completed
data: {"type":"response.completed","response":{"tools":[{"type":"image_generation","model":"gpt-image-2"}],"tool_usage":{"image_gen":{"input_tokens":54,"output_tokens":1372,"total_tokens":1426}},"usage":{"input_tokens":2269,"input_tokens_details":{"cached_tokens":0},"output_tokens":67,"total_tokens":2336}}}

`

	parser := newSSEUsageParser("codex")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	parser.GetUsage()

	expected := (54*8.00 + 1372*30.00) / 1_000_000
	if got := parser.GetToolCostUSD(); !floatEquals(got, expected) {
		t.Fatalf("image generation tool cost = %.6f, 期望 %.6f", got, expected)
	}
}

func TestSSEUsageParser_ChargesCompletedImageGenerationWithoutUsage(t *testing.T) {
	parser := newSSEUsageParser("codex")
	largeImage := strings.Repeat("a", 3*maxSSEEventSize+1)
	chunks := []string{
		"event: response.created\n",
		`data: {"type":"response.created","response":{"tools":[{"type":"image_generation","model":"gpt-image-2"}],"tool_usage":{"image_gen":{"input_tokens":0,"output_tokens":0,"total_tokens":0}},"usage":null}}` + "\n\n",
		"event: response.output_item.done\n",
		`data: {"type":"response.output_item.done","item":{"id":"ig_1","type":"image_generation_call","status":"generating","quality":"high","size":"1024x1536","result":"`,
		largeImage,
		`"},"output_index":0}` + "\n\n",
		"event: response.completed\n",
		`data: {"type":"response.completed","response":{"output":[{"id":"ig_1","type":"image_generation_call","status":"generating","quality":"high","size":"1024x1536","result":"`,
		largeImage,
		`"}],"usage":null}}` + "\n\n",
	}

	for i, chunk := range chunks {
		if err := parser.Feed([]byte(chunk)); err != nil {
			t.Fatalf("Feed第%d块失败: %v", i+1, err)
		}
	}

	const expected = 0.165
	if got := parser.GetToolCostUSD(); !floatEquals(got, expected) {
		t.Fatalf("image generation fallback cost = %.6f, 期望 %.6f", got, expected)
	}
}

func TestSSEUsageParser_PreservesImageFallbackWhenLaterUsageArrives(t *testing.T) {
	parser := newSSEUsageParser("codex")
	chunks := []string{
		"event: response.created\n",
		`data: {"type":"response.created","response":{"tools":[{"type":"image_generation","model":"gpt-image-2"}],"usage":null}}` + "\n\n",
		"event: response.output_item.done\n",
		`data: {"type":"response.output_item.done","item":{"id":"ig_1","type":"image_generation_call","quality":"high","size":"1024x1536","result":"image-data"},"output_index":0}` + "\n\n",
		"event: response.completed\n",
		`data: {"type":"response.completed","response":{"usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}}}` + "\n\n",
	}

	for i, chunk := range chunks {
		if err := parser.Feed([]byte(chunk)); err != nil {
			t.Fatalf("Feed第%d块失败: %v", i+1, err)
		}
	}

	const expected = 0.165
	if got := parser.GetToolCostUSD(); !floatEquals(got, expected) {
		t.Fatalf("later usage覆盖了图片兜底成本: got=%.6f, 期望 %.6f", got, expected)
	}
}

func TestSSEUsageParser_PrefersImageToolUsageOverFallback(t *testing.T) {
	sseData := `event: response.completed
data: {"type":"response.completed","response":{"tools":[{"type":"image_generation","model":"gpt-image-2"}],"tool_usage":{"image_gen":{"input_tokens":54,"output_tokens":1372,"total_tokens":1426}},"output":[{"id":"ig_1","type":"image_generation_call","quality":"high","size":"1024x1536","result":"image-data"}],"usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}}}

`

	parser := newSSEUsageParser("codex")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	parser.GetUsage()

	expected := (54*8.00 + 1372*30.00) / 1_000_000
	if got := parser.GetToolCostUSD(); !floatEquals(got, expected) {
		t.Fatalf("tool_usage成本未优先: got=%.6f, 期望 %.6f", got, expected)
	}
}

func TestSSEUsageParser_StreamComplete(t *testing.T) {
	// 测试各种流结束标志是否正确设置 streamComplete
	// [FIX] 2026-01: 添加 response.completed 检测，修复客户端取消时费用丢失问题
	tests := []struct {
		name             string
		upstreamProtocol string
		sseData          string
		want             bool
	}{
		{
			name:             "OpenAI Chat [DONE]",
			upstreamProtocol: "openai",
			sseData:          "data: {\"choices\":[]}\n\ndata: [DONE]\n\n",
			want:             true,
		},
		{
			name:             "Anthropic message_stop event fallback",
			upstreamProtocol: "anthropic",
			sseData:          "event: message_stop\ndata: {}\n\n",
			want:             true,
		},
		{
			name:             "Anthropic message_stop payload without event",
			upstreamProtocol: "anthropic",
			sseData:          "data: {\"type\":\"message_stop\"}\n\n",
			want:             true,
		},
		{
			name:             "Anthropic mismatched payload wins",
			upstreamProtocol: "anthropic",
			sseData:          "event: message_stop\ndata: {\"type\":\"message_delta\"}\n\n",
		},
		{
			name:             "OpenAI Responses API response.completed",
			upstreamProtocol: "codex",
			sseData:          "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n",
			want:             true,
		},
		{
			// 上游给出 finish_reason 即语义终结，[DONE] 只是可选尾巴；
			// 客户端常在此刻断开，不认终态会把完整响应记成 499。
			name:             "OpenAI Chat finish_reason without [DONE]",
			upstreamProtocol: "openai",
			sseData:          "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n",
			want:             true,
		},
		{
			name:             "OpenAI Chat finish_reason null",
			upstreamProtocol: "openai",
			sseData:          "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n",
		},
		{
			name:             "OpenAI Chat empty finish_reason",
			upstreamProtocol: "openai",
			sseData:          "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"\"}]}\n\n",
		},
		{
			name:             "Gemini finishReason",
			upstreamProtocol: "gemini",
			sseData:          "data: {\"candidates\":[{\"content\":{\"parts\":[]},\"finishReason\":\"STOP\"}]}\n\n",
			want:             true,
		},
		{
			name:             "Gemini without finishReason",
			upstreamProtocol: "gemini",
			sseData:          "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hi\"}]}}]}\n\n",
		},
		{
			name:             "Gemini placeholder finish reason",
			upstreamProtocol: "gemini",
			sseData:          "data: {\"candidates\":[{\"finishReason\":\"FINISH_REASON_UNSPECIFIED\"},{\"finish_reason\":\"CONTINUATION\"}]}\n\n",
		},
		{
			name:             "Gemini later candidate supplies terminal",
			upstreamProtocol: "gemini",
			sseData:          "data: {\"candidates\":[{\"finishReason\":\"FINISH_REASON_UNSPECIFIED\"},{\"finish_reason\":\"STOP\"}]}\n\n",
			want:             true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parser := newSSEUsageParser(tt.upstreamProtocol)
			if err := parser.Feed([]byte(tt.sseData)); err != nil {
				t.Fatalf("Feed 失败: %v", err)
			}
			if got := parser.IsStreamComplete(); got != tt.want {
				t.Fatalf("IsStreamComplete()=%v, want %v", got, tt.want)
			}
		})
	}
}

func TestSSEUsageParser_ResponseCompletedRequiresCompleteMatchingEvent(t *testing.T) {
	tests := []struct {
		name string
		data string
		want bool
	}{
		{
			name: "event line only",
			data: "event: response.completed\n",
		},
		{
			name: "missing data",
			data: "event: response.completed\n\n",
		},
		{
			name: "mismatched payload type",
			data: "event: response.completed\ndata: {\"type\":\"response.failed\"}\n\n",
		},
		{
			name: "complete matching event",
			data: "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n",
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parser := newSSEUsageParser("codex")
			if err := parser.Feed([]byte(tt.data)); err != nil {
				t.Fatalf("Feed failed: %v", err)
			}
			if got := parser.IsStreamComplete(); got != tt.want {
				t.Fatalf("IsStreamComplete()=%v, want %v", got, tt.want)
			}
		})
	}
}

func TestSSEUsageParser_OpenAIChatCompletionsSSE(t *testing.T) {
	// 测试OpenAI Chat Completions API的SSE流式响应
	// OpenAI Chat使用prompt_tokens + completion_tokens格式
	// [INFO] 重构后：GetUsage()返回归一化的billable input (200-100=100)
	sseData := `data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1694268190,"model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant","content":""},"logprobs":null,"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1694268190,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"测试"},"logprobs":null,"finish_reason":null}],"usage":null}

data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1694268190,"model":"gpt-4o","choices":[{"index":0,"delta":{},"logprobs":null,"finish_reason":"stop"}],"usage":{"prompt_tokens":200,"completion_tokens":50,"total_tokens":250,"prompt_tokens_details":{"cached_tokens":100}}}

data: [DONE]

	`

	feedAndAssertUsage(t, newSSEUsageParser("openai"), sseData, 100, 50, 100, 0)
}

func TestSSEUsageParser_GeminiFormat(t *testing.T) {
	// 测试Gemini SSE格式（无event类型，只有data行，使用usageMetadata字段）
	sseData := `data: {"candidates": [{"content": {"parts": [{"text": "测试文本"}],"role": "model"}}],"usageMetadata": {"promptTokenCount": 772,"candidatesTokenCount": 430,"totalTokenCount": 2332},"modelVersion": "gemini-2.5-pro"}

`

	parser := newSSEUsageParser("gemini") // Gemini平台测试
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	input, output, _, _ := parser.GetUsage()

	if input != 772 {
		t.Errorf("InputTokens = %d, 期望 772 (Gemini promptTokenCount)", input)
	}
	if output != 430 {
		t.Errorf("OutputTokens = %d, 期望 430 (Gemini candidatesTokenCount)", output)
	}
}

func TestSSEUsageParser_GeminiMultipleChunks(t *testing.T) {
	// 测试Gemini多个SSE消息（usageMetadata在每个chunk中递增）
	chunks := []string{
		`data: {"candidates": [{"content": {"parts": [{"text": "第一部分"}]}}],"usageMetadata": {"promptTokenCount": 100,"candidatesTokenCount": 10}}` + "\n\n",
		`data: {"candidates": [{"content": {"parts": [{"text": "第二部分"}]}}],"usageMetadata": {"promptTokenCount": 100,"candidatesTokenCount": 50}}` + "\n\n",
		`data: {"candidates": [{"content": {"parts": [{"text": "完成"}]}}],"usageMetadata": {"promptTokenCount": 100,"candidatesTokenCount": 120},"modelVersion": "gemini-2.5-pro"}` + "\n\n",
	}

	parser := newSSEUsageParser("gemini") // Gemini平台测试
	for _, chunk := range chunks {
		if err := parser.Feed([]byte(chunk)); err != nil {
			t.Fatalf("Feed失败: %v", err)
		}
	}

	input, output, _, _ := parser.GetUsage()

	// 应该使用最后一个消息的值
	if input != 100 {
		t.Errorf("InputTokens = %d, 期望 100", input)
	}
	if output != 120 {
		t.Errorf("OutputTokens = %d, 期望 120 (最终值)", output)
	}
}

func TestSSEUsageParser_OpenAIChatCompletionsFormat(t *testing.T) {
	// 测试OpenAI Chat Completions API格式（使用prompt_tokens/completion_tokens）
	// 注意：Chat Completions通常返回普通JSON而非SSE，但这里测试解析器的兼容性
	sseData := `data: {"id":"chatcmpl-123","object":"chat.completion","created":1677652288,"model":"gpt-4o","usage":{"prompt_tokens":150,"completion_tokens":80,"total_tokens":230}}

`

	parser := newSSEUsageParser("openai") // OpenAI平台测试
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	input, output, _, _ := parser.GetUsage()

	if input != 150 {
		t.Errorf("InputTokens = %d, 期望 150 (OpenAI prompt_tokens)", input)
	}
	if output != 80 {
		t.Errorf("OutputTokens = %d, 期望 80 (OpenAI completion_tokens)", output)
	}
}

func TestSSEUsageParser_OpenAIChatCompletionsWithCache(t *testing.T) {
	// 测试OpenAI Chat Completions API带缓存的格式（prompt_tokens_details.cached_tokens）
	// [INFO] 重构后：GetUsage()返回归一化的billable input (300-200=100)
	sseData := `data: {"id":"chatcmpl-456","object":"chat.completion","created":1677652288,"model":"gpt-4o","usage":{"prompt_tokens":300,"completion_tokens":120,"total_tokens":420,"prompt_tokens_details":{"cached_tokens":200,"audio_tokens":0},"completion_tokens_details":{"reasoning_tokens":0,"audio_tokens":0}}}

	`

	feedAndAssertUsage(t, newSSEUsageParser("openai"), sseData, 100, 120, 200, 0)
}

func TestJSONUsageParser_OpenAIChatCompletionsFormat(t *testing.T) {
	// 测试普通JSON格式的OpenAI Chat Completions响应
	jsonData := `{"id":"chatcmpl-789","object":"chat.completion","created":1677652288,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"测试响应"},"finish_reason":"stop"}],"usage":{"prompt_tokens":25,"completion_tokens":10,"total_tokens":35}}`

	parser := newJSONUsageParser("openai") // OpenAI平台测试
	if err := parser.Feed([]byte(jsonData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	input, output, _, _ := parser.GetUsage()

	if input != 25 {
		t.Errorf("InputTokens = %d, 期望 25 (OpenAI prompt_tokens)", input)
	}
	if output != 10 {
		t.Errorf("OutputTokens = %d, 期望 10 (OpenAI completion_tokens)", output)
	}
}

func TestJSONUsageParser_OpenAIChatCompletionsWithCacheFormat(t *testing.T) {
	// 测试带缓存的OpenAI Chat Completions JSON响应
	// [INFO] 重构后：GetUsage()返回归一化的billable input (500-350=150)
	jsonData := `{"id":"chatcmpl-abc","object":"chat.completion","created":1677652288,"model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"测试响应"},"finish_reason":"stop"}],"usage":{"prompt_tokens":500,"completion_tokens":200,"total_tokens":700,"prompt_tokens_details":{"cached_tokens":350,"audio_tokens":0},"completion_tokens_details":{"reasoning_tokens":0,"audio_tokens":0}}}`

	feedAndAssertUsage(t, newJSONUsageParser("openai"), jsonData, 150, 200, 350, 0)
}

func TestUsageParser_OpenAIChatDeepSeekCache(t *testing.T) {
	tests := []struct {
		name      string
		fields    string
		wantCache int
	}{
		{"deepseek", `"prompt_cache_hit_tokens":80,"prompt_cache_miss_tokens":20`, 80},
		{"standard wins", `"prompt_cache_hit_tokens":80,"prompt_tokens_details":{"cached_tokens":64}`, 64},
		{"standard zero wins", `"prompt_cache_hit_tokens":80,"prompt_tokens_details":{"cached_tokens":0}`, 0},
		{"missing standard", `"prompt_cache_hit_tokens":80,"prompt_tokens_details":{}`, 80},
		{"null standard", `"prompt_cache_hit_tokens":80,"prompt_tokens_details":{"cached_tokens":null}`, 80},
		{"nonnumeric standard", `"prompt_cache_hit_tokens":80,"prompt_tokens_details":{"cached_tokens":"64"}`, 80},
		{"negative standard is authoritative zero", `"prompt_cache_hit_tokens":80,"prompt_tokens_details":{"cached_tokens":-1}`, 0},
		{"overflow standard is authoritative zero", `"prompt_cache_hit_tokens":80,"prompt_tokens_details":{"cached_tokens":1e300}`, 0},
		{"zero hit", `"prompt_cache_hit_tokens":0`, 0},
		{"negative hit", `"prompt_cache_hit_tokens":-1`, 0},
		{"overflow hit", `"prompt_cache_hit_tokens":1e300`, 0},
		{"nonnumeric hit", `"prompt_cache_hit_tokens":"80"`, 0},
		{"miss is not cache read", `"prompt_cache_miss_tokens":20`, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := `{"id":"chatcmpl-deepseek","object":"chat.completion","model":"deepseek-chat","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":5,` + tt.fields + `}}`
			t.Run("JSON", func(t *testing.T) {
				feedAndAssertUsage(t, newJSONUsageParser("openai"), body, 100-tt.wantCache, 5, tt.wantCache, 0)
			})
			t.Run("SSE", func(t *testing.T) {
				feedAndAssertUsage(t, newSSEUsageParser("openai"), "data: "+body+"\n\ndata: [DONE]\n\n", 100-tt.wantCache, 5, tt.wantCache, 0)
			})
		})
	}
}

func TestJSONUsageParser_OpenAIChatMixedZeroAliases(t *testing.T) {
	jsonData := `{"id":"chatcmpl-windhub","object":"chat.completion","model":"mimo-v2.5","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1340,"completion_tokens":357,"total_tokens":1697,"prompt_tokens_details":{"cached_tokens":24576},"completion_tokens_details":{"reasoning_tokens":0},"input_tokens":0,"output_tokens":0,"input_tokens_details":null}}`

	feedAndAssertUsage(t, newJSONUsageParser("openai"), jsonData, 1340, 357, 24576, 0)
}

func TestSSEUsageParser_OpenAIChatMixedZeroAliases(t *testing.T) {
	sseData := `data: {"id":"chatcmpl-windhub","object":"chat.completion","model":"mimo-v2.5","usage":{"prompt_tokens":75,"completion_tokens":379,"total_tokens":454,"prompt_tokens_details":{"cached_tokens":192},"input_tokens":0,"output_tokens":0}}

`

	feedAndAssertUsage(t, newSSEUsageParser("openai"), sseData, 75, 379, 192, 0)
}

func TestSSEUsageParser_GeminiThoughtsTokenCount(t *testing.T) {
	// 测试Gemini思考token（thoughtsTokenCount）应计入输出token
	sseData := `data: {"candidates": [{"content": {"parts": [{"text": "回答"}]}}],"usageMetadata": {"promptTokenCount": 100,"candidatesTokenCount": 50,"totalTokenCount": 250,"thoughtsTokenCount": 100}}

`

	parser := newSSEUsageParser("gemini")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	input, output, _, _ := parser.GetUsage()

	if input != 100 {
		t.Errorf("InputTokens = %d, 期望 100 (Gemini promptTokenCount)", input)
	}
	// 输出token = candidatesTokenCount(50) + thoughtsTokenCount(100) = 150
	if output != 150 {
		t.Errorf("OutputTokens = %d, 期望 150 (candidatesTokenCount + thoughtsTokenCount)", output)
	}
	if got := parser.GetReasoningTokens(); got != 100 {
		t.Fatalf("reasoning tokens=%d, want 100", got)
	}
}

func TestSSEUsageParser_GeminiReasoningTokenAliases(t *testing.T) {
	tests := []struct {
		name       string
		payload    string
		want       int
		wantOutput int
	}{
		{
			name:       "snake case usage metadata",
			payload:    `{"usage_metadata":{"prompt_token_count":100,"candidates_token_count":20,"thoughts_token_count":333,"total_token_count":453}}`,
			want:       333,
			wantOutput: 353,
		},
		{
			name:       "total thought tokens",
			payload:    `{"usage":{"promptTokenCount":100,"candidatesTokenCount":20,"totalThoughtTokens":444,"totalTokenCount":564}}`,
			want:       444,
			wantOutput: 464,
		},
		{
			name:       "snake total thought tokens",
			payload:    `{"usage":{"prompt_token_count":100,"candidates_token_count":20,"total_thought_tokens":555,"total_token_count":675}}`,
			want:       555,
			wantOutput: 575,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parser := newSSEUsageParser("gemini")
			if err := parser.Feed([]byte("data: " + tt.payload + "\n\n")); err != nil {
				t.Fatalf("Feed失败: %v", err)
			}
			_, output, _, _ := parser.GetUsage()
			if output != tt.wantOutput {
				t.Fatalf("output tokens=%d, want %d", output, tt.wantOutput)
			}
			if got := parser.GetReasoningTokens(); got != tt.want {
				t.Fatalf("reasoning tokens=%d, want %d", got, tt.want)
			}
		})
	}
}

func TestSSEUsageParser_AnthropicThinkingTokens(t *testing.T) {
	sseData := `event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":333,"output_tokens_details":{"thinking_tokens":222}}}

`

	parser := newSSEUsageParser("anthropic")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	if got := parser.GetReasoningTokens(); got != 222 {
		t.Fatalf("reasoning tokens=%d, want 222", got)
	}
}

// NewAPI 等中间层在 message_delta.usage 里塞了一套 Claude 风格字段
// （input_tokens/output_tokens 常为 0），真正的 OpenAI 用量在
// usage.billing_usage.openai_usage.completion_tokens_details.reasoning_tokens。
func TestSSEUsageParser_AnthropicBillingUsageOpenAIReasoningTokens(t *testing.T) {
	sseData := `event: message_start
data: {"type":"message_start","message":{"type":"message","model":"grok-4.5","usage":{"input_tokens":400,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0,"claude_cache_creation_5_m_tokens":0,"claude_cache_creation_1_h_tokens":0},"role":"assistant","id":"6ff8d925-9e59-90e9-b929-adbf825b714a","content":[]}}

event: message_delta
data: {"type":"message_delta","usage":{"input_tokens":1984,"cache_creation_input_tokens":0,"cache_read_input_tokens":1536,"output_tokens":312,"claude_cache_creation_5_m_tokens":0,"claude_cache_creation_1_h_tokens":0,"billing_usage":{"source":"oai_chat","semantic":"openai","openai_usage":{"prompt_tokens":1984,"completion_tokens":312,"total_tokens":2296,"prompt_tokens_details":{"cached_tokens":1536,"text_tokens":0,"audio_tokens":0,"image_tokens":0},"completion_tokens_details":{"text_tokens":0,"audio_tokens":0,"image_tokens":0,"reasoning_tokens":289},"input_tokens":0,"output_tokens":0,"input_tokens_details":null,"claude_cache_creation_5_m_tokens":0,"claude_cache_creation_1_h_tokens":0}}},"delta":{"stop_reason":"end_turn"}}

event: message_stop
data: {"type":"message_stop"}

`

	parser := newSSEUsageParser("anthropic")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	input, output, cacheRead, cacheCreation := parser.GetUsage()
	if input != 1984 {
		t.Fatalf("input_tokens=%d, want 1984", input)
	}
	if output != 312 {
		t.Fatalf("output_tokens=%d, want 312", output)
	}
	if cacheRead != 1536 {
		t.Fatalf("cache_read_input_tokens=%d, want 1536", cacheRead)
	}
	if cacheCreation != 0 {
		t.Fatalf("cache_creation_input_tokens=%d, want 0", cacheCreation)
	}
	if got := parser.GetReasoningTokens(); got != 289 {
		t.Fatalf("reasoning_tokens=%d, want 289 (from billing_usage.openai_usage.completion_tokens_details)", got)
	}
}

func TestSSEUsageParser_GeminiCandidatesZeroFallback(t *testing.T) {
	// 测试当candidatesTokenCount为0时，从totalTokenCount推算输出token
	// 某些Gemini模型的流式响应中candidatesTokenCount始终为0
	sseData := `data: {"candidates": [{"content": {"parts": []}}],"usageMetadata": {"promptTokenCount": 100,"candidatesTokenCount": 0,"totalTokenCount": 250,"thoughtsTokenCount": 0}}

`

	parser := newSSEUsageParser("gemini")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	input, output, _, _ := parser.GetUsage()

	if input != 100 {
		t.Errorf("InputTokens = %d, 期望 100 (Gemini promptTokenCount)", input)
	}
	// 输出token = totalTokenCount(250) - promptTokenCount(100) = 150
	if output != 150 {
		t.Errorf("OutputTokens = %d, 期望 150 (totalTokenCount - promptTokenCount)", output)
	}
}

func TestSSEUsageParser_GeminiThoughtsWithZeroCandidates(t *testing.T) {
	// 测试当candidatesTokenCount为0但thoughtsTokenCount有值时
	// 应该使用thoughtsTokenCount，不触发fallback
	sseData := `data: {"candidates": [{"content": {"parts": []}}],"usageMetadata": {"promptTokenCount": 100,"candidatesTokenCount": 0,"totalTokenCount": 300,"thoughtsTokenCount": 150}}

`

	parser := newSSEUsageParser("gemini")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	input, output, _, _ := parser.GetUsage()

	if input != 100 {
		t.Errorf("InputTokens = %d, 期望 100 (Gemini promptTokenCount)", input)
	}
	// 输出token = candidatesTokenCount(0) + thoughtsTokenCount(150) = 150
	// 不应该触发fallback（因为outputTokens > 0）
	if output != 150 {
		t.Errorf("OutputTokens = %d, 期望 150 (thoughtsTokenCount)", output)
	}
}

func TestSSEUsageParser_GeminiCachedContentTokenCount(t *testing.T) {
	// 测试Gemini缓存token（cachedContentTokenCount）
	// Gemini API上下文缓存会返回此字段
	sseData := `data: {"candidates": [{"content": {"parts": [{"text": "回答"}]}}],"usageMetadata": {"promptTokenCount": 1000,"candidatesTokenCount": 50,"totalTokenCount": 1050,"cachedContentTokenCount": 800}}

`

	parser := newSSEUsageParser("gemini")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	input, output, cacheRead, _ := parser.GetUsage()

	if input != 200 {
		t.Errorf("InputTokens = %d, 期望 200 (promptTokenCount 1000 - cachedContentTokenCount 800)", input)
	}
	if output != 50 {
		t.Errorf("OutputTokens = %d, 期望 50 (candidatesTokenCount)", output)
	}
	if cacheRead != 800 {
		t.Errorf("CacheReadInputTokens = %d, 期望 800 (cachedContentTokenCount)", cacheRead)
	}
}

// TestJSONUsageParser_CacheCreationDetailed_5mOnly 验证非流式JSON响应解析5m缓存细分字段
// 新增2025-12：支持 cache_creation.ephemeral_5m_input_tokens
func TestJSONUsageParser_CacheCreationDetailed_5mOnly(t *testing.T) {
	jsonData := `{
		"usage": {
			"input_tokens": 12,
			"output_tokens": 73,
			"cache_read_input_tokens": 17558,
			"cache_creation_input_tokens": 278,
			"cache_creation": {
				"ephemeral_5m_input_tokens": 278,
				"ephemeral_1h_input_tokens": 0
			}
		}
	}`

	parser := newJSONUsageParser("anthropic")
	if err := parser.Feed([]byte(jsonData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	// 验证 GetUsage() 返回的兼容字段
	input, output, cacheRead, cacheCreation := parser.GetUsage()
	if input != 12 || output != 73 || cacheRead != 17558 || cacheCreation != 278 {
		t.Errorf("GetUsage() 返回错误: input=%d, output=%d, cacheRead=%d, cacheCreation=%d",
			input, output, cacheRead, cacheCreation)
	}

	// 验证细分字段（通过类型断言访问）
	if parser.Cache5mInputTokens != 278 {
		t.Errorf("Cache5mInputTokens = %d, 期望 278", parser.Cache5mInputTokens)
	}
	if parser.Cache1hInputTokens != 0 {
		t.Errorf("Cache1hInputTokens = %d, 期望 0", parser.Cache1hInputTokens)
	}
}

// TestJSONUsageParser_CacheCreationDetailed_Mixed 验证非流式JSON响应解析5m+1h混合缓存
func TestJSONUsageParser_CacheCreationDetailed_Mixed(t *testing.T) {
	jsonData := `{
		"usage": {
			"input_tokens": 50,
			"output_tokens": 200,
			"cache_read_input_tokens": 5000,
			"cache_creation_input_tokens": 500,
			"cache_creation": {
				"ephemeral_5m_input_tokens": 300,
				"ephemeral_1h_input_tokens": 200
			}
		}
	}`

	parser := newJSONUsageParser("anthropic")
	if err := parser.Feed([]byte(jsonData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	// 验证 GetUsage() 返回的兼容字段（应该是5m+1h总和）
	_, _, _, cacheCreation := parser.GetUsage()
	if cacheCreation != 500 {
		t.Errorf("CacheCreationInputTokens = %d, 期望 500 (300+200)", cacheCreation)
	}

	// 验证细分字段
	if parser.Cache5mInputTokens != 300 {
		t.Errorf("Cache5mInputTokens = %d, 期望 300", parser.Cache5mInputTokens)
	}
	if parser.Cache1hInputTokens != 200 {
		t.Errorf("Cache1hInputTokens = %d, 期望 200", parser.Cache1hInputTokens)
	}
}

func TestJSONUsageParser_OpenAIResponsesCacheCreationUsesWritePricing(t *testing.T) {
	jsonData := `{
		"usage": {
			"input_tokens": 100,
			"output_tokens": 20,
			"cache_creation_input_tokens": 80
		}
	}`

	parser := newJSONUsageParser("openai")
	if err := parser.Feed([]byte(jsonData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	_, _, _, cacheCreation := parser.GetUsage()
	if cacheCreation != 80 {
		t.Errorf("CacheCreationInputTokens = %d, 期望 80", cacheCreation)
	}
	if parser.Cache5mInputTokens != 80 {
		t.Errorf("Cache5mInputTokens = %d, 期望 80", parser.Cache5mInputTokens)
	}
	if parser.Cache1hInputTokens != 0 {
		t.Errorf("Cache1hInputTokens = %d, 期望 0", parser.Cache1hInputTokens)
	}
}

// TestSSEUsageParser_CacheCreationDetailed_1hOnly 验证流式SSE响应解析1h缓存
func TestSSEUsageParser_CacheCreationDetailed_1hOnly(t *testing.T) {
	sseData := `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_creation_input_tokens":500,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":500}}}}

event: message_delta
data: {"type":"message_delta","usage":{"output_tokens":100}}

`

	parser := newSSEUsageParser("anthropic")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	// 验证细分字段
	if parser.Cache5mInputTokens != 0 {
		t.Errorf("Cache5mInputTokens = %d, 期望 0", parser.Cache5mInputTokens)
	}
	if parser.Cache1hInputTokens != 500 {
		t.Errorf("Cache1hInputTokens = %d, 期望 500", parser.Cache1hInputTokens)
	}
	if parser.CacheCreationInputTokens != 500 {
		t.Errorf("CacheCreationInputTokens = %d, 期望 500 (兼容字段)", parser.CacheCreationInputTokens)
	}
}

func TestSSEUsageParser_ServiceTier(t *testing.T) {
	// 测试从SSE流中提取 service_tier（OpenAI Chat Completions 格式）
	sseData := `data: {"id":"chatcmpl-1","service_tier":"priority","choices":[]}

data: {"id":"chatcmpl-1","service_tier":"priority","usage":{"prompt_tokens":100,"completion_tokens":50}}

`
	parser := newSSEUsageParser("openai")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	if parser.ServiceTier != "priority" {
		t.Errorf("ServiceTier = %q, 期望 %q", parser.ServiceTier, "priority")
	}
}

func TestSSEUsageParser_ServiceTierFlex(t *testing.T) {
	sseData := `data: {"id":"chatcmpl-2","service_tier":"flex","usage":{"prompt_tokens":200,"completion_tokens":100}}

`
	parser := newSSEUsageParser("openai")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	if parser.ServiceTier != "flex" {
		t.Errorf("ServiceTier = %q, 期望 %q", parser.ServiceTier, "flex")
	}
}

func TestSSEUsageParser_ServiceTierDefault(t *testing.T) {
	// 没有 service_tier 字段时应为空
	sseData := `data: {"id":"chatcmpl-3","usage":{"prompt_tokens":50,"completion_tokens":25}}

`
	parser := newSSEUsageParser("openai")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	if parser.ServiceTier != "" {
		t.Errorf("ServiceTier = %q, 期望空字符串", parser.ServiceTier)
	}
}

func TestJSONUsageParser_ServiceTier(t *testing.T) {
	// 测试JSON解析器提取 service_tier（非流式响应）
	body := `{"id":"chatcmpl-4","model":"gpt-5","service_tier":"priority","usage":{"prompt_tokens":100,"completion_tokens":50}}`
	parser := newJSONUsageParser("openai")
	if err := parser.Feed([]byte(body)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	parser.GetUsage() // 触发解析
	if parser.ServiceTier != "priority" {
		t.Errorf("ServiceTier = %q, 期望 %q", parser.ServiceTier, "priority")
	}
}

func TestJSONUsageParser_ServiceTierResponsesAPI(t *testing.T) {
	// 测试 Responses API 格式: service_tier 在 response 对象内
	body := `{"type":"response.completed","response":{"id":"resp-1","service_tier":"flex","usage":{"input_tokens":100,"output_tokens":50}}}`
	parser := newJSONUsageParser("openai")
	if err := parser.Feed([]byte(body)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	parser.GetUsage()
	if parser.ServiceTier != "flex" {
		t.Errorf("ServiceTier = %q, 期望 %q", parser.ServiceTier, "flex")
	}
}

func TestSSEUsageParser_ResponsesServiceTierUsesTerminalEvent(t *testing.T) {
	t.Parallel()

	parser := newSSEUsageParser("codex")
	created := "event: response.created\n" +
		`data: {"type":"response.created","response":{"model":"gpt-5.6","service_tier":"priority"}}` + "\n\n"
	if err := parser.Feed([]byte(created)); err != nil {
		t.Fatalf("Feed response.created: %v", err)
	}
	if parser.ServiceTier != "" {
		t.Fatalf("response.created must not set ServiceTier, got %q", parser.ServiceTier)
	}

	completed := "event: response.completed\n" +
		`data: {"type":"response.completed","response":{"model":"gpt-5.6","service_tier":"default","usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n"
	if err := parser.Feed([]byte(completed)); err != nil {
		t.Fatalf("Feed response.completed: %v", err)
	}
	if parser.ServiceTier != "default" {
		t.Fatalf("ServiceTier=%q, want default", parser.ServiceTier)
	}
}

func TestSSEUsageParser_ResponsesServiceTierAuto(t *testing.T) {
	t.Parallel()

	parser := newSSEUsageParser("codex")
	completed := "event: response.completed\n" +
		`data: {"type":"response.completed","response":{"model":"gpt-5.6-sol","service_tier":"auto","usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n"
	if err := parser.Feed([]byte(completed)); err != nil {
		t.Fatalf("Feed response.completed: %v", err)
	}
	if parser.ServiceTier != "auto" {
		t.Fatalf("ServiceTier=%q, want auto", parser.ServiceTier)
	}
}

func TestJSONUsageParser_DoesNotTreatEventTextAsSSE(t *testing.T) {
	body := `{"object":"response","output":[{"type":"message","content":[{"type":"output_text","text":"jsonUsageParser.GetUsage() detects event: text in this string"}]}],"usage":{"input_tokens":20070,"input_tokens_details":{"cached_tokens":11008},"output_tokens":544,"total_tokens":20614}}`
	parser := newJSONUsageParser("codex")
	if err := parser.Feed([]byte(body)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}

	input, output, cacheRead, cacheCreation := parser.GetUsage()
	if input != 9062 || output != 544 || cacheRead != 11008 || cacheCreation != 0 {
		t.Fatalf("JSON字符串里的event:不应触发SSE解析: input=%d output=%d cacheRead=%d cacheCreation=%d",
			input, output, cacheRead, cacheCreation)
	}
}

// ============================================================================
// Anthropic Fast Mode speed 提取测试
// ============================================================================

func TestSSEUsageParser_SpeedFast(t *testing.T) {
	// Anthropic fast mode: usage 中包含 speed:"fast"
	sseData := `data: {"type":"message_delta","usage":{"input_tokens":100,"output_tokens":50,"speed":"fast"}}

`
	parser := newSSEUsageParser("anthropic")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	if parser.ServiceTier != "fast" {
		t.Errorf("ServiceTier = %q, 期望 %q", parser.ServiceTier, "fast")
	}
}

func TestSSEUsageParser_SpeedStandard(t *testing.T) {
	// speed:"standard" 是上游明确声明的实际标准档位
	sseData := `data: {"type":"message_delta","usage":{"input_tokens":100,"output_tokens":50,"speed":"standard"}}

`
	parser := newSSEUsageParser("anthropic")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	if parser.ServiceTier != "standard" {
		t.Errorf("ServiceTier = %q, 期望 standard", parser.ServiceTier)
	}
}

func TestSSEUsageParser_SpeedAbsent(t *testing.T) {
	// 没有 speed 字段时 ServiceTier 应为空
	sseData := `data: {"type":"message_delta","usage":{"input_tokens":100,"output_tokens":50}}

`
	parser := newSSEUsageParser("anthropic")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	if parser.ServiceTier != "" {
		t.Errorf("ServiceTier = %q, 期望空字符串", parser.ServiceTier)
	}
}

func TestJSONUsageParser_SpeedFast(t *testing.T) {
	// JSON 解析器也应从 usage.speed 提取 fast
	body := `{"type":"message","usage":{"input_tokens":200,"output_tokens":100,"speed":"fast"}}`
	parser := newJSONUsageParser("anthropic")
	if err := parser.Feed([]byte(body)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	parser.GetUsage()
	if parser.ServiceTier != "fast" {
		t.Errorf("ServiceTier = %q, 期望 %q", parser.ServiceTier, "fast")
	}
}

func TestSSEUsageParser_SpeedInMessageUsage(t *testing.T) {
	// Anthropic message 格式: usage 在 message 对象内
	sseData := `data: {"type":"message_start","message":{"usage":{"input_tokens":500,"output_tokens":0,"speed":"fast"}}}

`
	parser := newSSEUsageParser("anthropic")
	if err := parser.Feed([]byte(sseData)); err != nil {
		t.Fatalf("Feed失败: %v", err)
	}
	if parser.ServiceTier != "fast" {
		t.Errorf("ServiceTier = %q, 期望 %q", parser.ServiceTier, "fast")
	}
}

// TestSSEUsageParser_ResponsesMetadataDoesNotCommitStreamOutput 验证 Responses 元数据事件
// （response.created/queued/in_progress/metadata）与内容仍为空的条目/片段骨架不设
// hasStreamOutput，确保后续 error 到来时 deferredWriter 仍可阻止 commit 并允许切换渠道
// 重试。语义事件、已有内容的骨架与服务端工具条目仍正常标记。
func TestSSEUsageParser_ResponsesMetadataDoesNotCommitStreamOutput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		payloadType   string
		wantStreamOut bool
		wantMetadata  bool
		payload       string
	}{
		{"response.created", "response.created", false, true, ""},
		{"response.queued", "response.queued", false, true, ""},
		{"response.in_progress", "response.in_progress", false, true, ""},
		{"codex.rate_limits", "codex.rate_limits", false, true, ""},
		{"codex.response.metadata", "codex.response.metadata", false, true, ""},
		{"response.metadata", "response.metadata", false, true,
			`{"type":"response.metadata","response_id":"resp_1","metadata":{"openai_chatgpt_moderation_metadata":{"prompt":{}}}}`},
		{"empty reasoning item", "response.output_item.added", false, true,
			`{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[]}}`},
		{"empty message item", "response.output_item.added", false, true,
			`{"type":"response.output_item.added","item":{"type":"message","role":"assistant","content":[]}}`},
		{"empty function_call item", "response.output_item.added", false, true,
			`{"type":"response.output_item.added","item":{"type":"function_call","name":"shell","arguments":""}}`},
		{"empty custom_tool_call item", "response.output_item.added", false, true,
			`{"type":"response.output_item.added","item":{"type":"custom_tool_call","name":"apply_patch","input":""}}`},
		{"empty output_text part", "response.content_part.added", false, true,
			`{"type":"response.content_part.added","part":{"type":"output_text","text":""}}`},
		{"empty summary part", "response.reasoning_summary_part.added", false, true,
			`{"type":"response.reasoning_summary_part.added","part":{"type":"summary_text","text":""}}`},
		{"web_search_call item", "response.output_item.added", true, false,
			`{"type":"response.output_item.added","item":{"type":"web_search_call","status":"in_progress"}}`},
		{"encrypted reasoning item", "response.output_item.added", true, false,
			`{"type":"response.output_item.added","item":{"type":"reasoning","summary":[],"encrypted_content":"gAAA"}}`},
		{"message item with text", "response.output_item.added", true, false,
			`{"type":"response.output_item.added","item":{"type":"message","content":[{"type":"output_text","text":"hi"}]}}`},
		{"audio part", "response.content_part.added", true, false,
			`{"type":"response.content_part.added","part":{"type":"output_audio"}}`},
		{"response.output_item.added", "response.output_item.added", true, false, ""},
		{"response.output_text.delta", "response.output_text.delta", true, false, ""},
		{"response.content_part.added", "response.content_part.added", true, false, ""},
		{"message_start", "message_start", true, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			parser := newSSEUsageParser("codex")
			payload := tt.payload
			if payload == "" {
				payload = `{"type":"` + tt.payloadType + `"}`
			}
			data := "data: " + payload + "\n\n"
			if err := parser.Feed([]byte(data)); err != nil {
				t.Fatalf("Feed failed: %v", err)
			}
			if parser.HasStreamOutput() != tt.wantStreamOut {
				t.Errorf("HasStreamOutput() = %v after %q, want %v",
					parser.HasStreamOutput(), tt.payloadType, tt.wantStreamOut)
			}
			if parser.HasStreamMetadata() != tt.wantMetadata {
				t.Errorf("HasStreamMetadata() = %v after %q, want %v",
					parser.HasStreamMetadata(), tt.payloadType, tt.wantMetadata)
			}
		})
	}
}

// TestSSEUsageParser_ErrorAfterMetadataAllowsRetry 验证整个序列：
// 元数据事件 → error 事件 → hasStreamOutput 仍为 false，允许切换。
func TestSSEUsageParser_ErrorAfterMetadataAllowsRetry(t *testing.T) {
	t.Parallel()
	parser := newSSEUsageParser("codex")

	created := "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-1\"}}\n\n"
	if err := parser.Feed([]byte(created)); err != nil {
		t.Fatalf("Feed response.created: %v", err)
	}
	if parser.HasStreamOutput() {
		t.Fatal("HasStreamOutput() should be false after response.created")
	}
	if !parser.HasStreamMetadata() {
		t.Fatal("HasStreamMetadata() should be true after response.created")
	}

	errEvent := `data: {"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"overloaded"}}` + "\n\n"
	if err := parser.Feed([]byte(errEvent)); err != nil {
		t.Fatalf("Feed error: %v", err)
	}
	if parser.HasStreamOutput() {
		t.Fatal("HasStreamOutput() should be false after error following metadata-only events")
	}
	if parser.GetLastError() == nil {
		t.Fatal("GetLastError() should capture the error event")
	}
}

func TestSSEUsageParser_ResponsesMetadataEventLineWithoutPayloadType(t *testing.T) {
	t.Parallel()
	parser := newSSEUsageParser("codex")
	frame := "event: response.created\ndata: {\"response\":{\"id\":\"resp-1\"}}\n\n"
	if err := parser.Feed([]byte(frame)); err != nil {
		t.Fatalf("Feed failed: %v", err)
	}
	if parser.HasStreamOutput() {
		t.Fatal("HasStreamOutput() should be false when only the SSE event line names response.created")
	}
	if !parser.HasStreamMetadata() {
		t.Fatal("HasStreamMetadata() should be true when only the SSE event line names response.created")
	}

	delta := `data: {"type":"response.output_text.delta","delta":"partial"}` + "\n\n"
	if err := parser.Feed([]byte(delta)); err != nil {
		t.Fatalf("Feed delta: %v", err)
	}
	if !parser.HasStreamOutput() {
		t.Fatal("HasStreamOutput() should be true after a semantic event following metadata")
	}
}

func TestSSEUsageParserPreservesCompletedOutputObjectOrder(t *testing.T) {
	t.Parallel()

	parser := newSSEUsageParser("codex")
	frame := `data: {"type":"response.completed","response":{"id":"resp-1","output":[{"z":1,"type":"message","a":2}],"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n"
	if err := parser.Feed([]byte(frame)); err != nil {
		t.Fatalf("Feed failed: %v", err)
	}
	result, ok := parser.GetResponsesTurnResult()
	if !ok {
		t.Fatal("GetResponsesTurnResult() should return completed response metadata")
	}
	want := `[{"z":1,"type":"message","a":2}]`
	if string(result.completedOutput) != want {
		t.Fatalf("completed output was re-encoded: got %s, want %s", result.completedOutput, want)
	}
}

// SSE 帧的语法守卫必须自带嵌套深度上限。gjson.ValidBytes 没有上限，放行后
// root.Value() 的物化按 O(n²) 展开——maxSSEEventSize 以内的深嵌套帧足以烧掉
// 数十秒 CPU。这里钉的是「有上限」这个契约，不是某个具体层数。
func TestSSEJSONObjectMapDepthGuard(t *testing.T) {
	t.Parallel()

	nest := func(depth int) []byte {
		return []byte(`{"type":"response.completed","deep":` + strings.Repeat("[", depth) + "1" + strings.Repeat("]", depth) + `}`)
	}

	event, err := sseJSONObjectMap(nest(100))
	if err != nil {
		t.Fatalf("ordinary nesting rejected: %v", err)
	}
	if event["type"] != "response.completed" {
		t.Fatalf("type = %v, want response.completed", event["type"])
	}

	deep := nest(50000)
	if len(deep) > maxSSEEventSize {
		t.Fatalf("fixture is %d bytes, exceeds maxSSEEventSize %d", len(deep), maxSSEEventSize)
	}
	if _, err := sseJSONObjectMap(deep); err == nil {
		t.Fatal("deeply nested frame must be rejected by the syntax guard")
	}
}

// usage 计数最终要乘单价写进计费。上游给出无法用 int 表示的数值时，int(v) 会产出
// MaxInt——一次坏帧就能把成本、日志和限额判定一起污染。契约是把这类值当作「没给
// 这个计数」，而不是天文数字。
func TestSSEUsageParserRejectsUnrepresentableTokenCounts(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		value string
	}{
		{"positive infinity", "1e999"},
		{"negative infinity", "-1e999"},
		{"beyond int range", "1e300"},
		{"negative count", "-5"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parser := &sseUsageParser{upstreamProtocol: "codex"}
			frame := `{"type":"response.completed","usage":{"input_tokens":` + tc.value +
				`,"output_tokens":` + tc.value + `,"cache_read_input_tokens":` + tc.value + `}}`
			if err := parser.parseEvent("response.completed", frame); err != nil {
				t.Fatalf("parseEvent() error = %v", err)
			}
			input, output, cacheRead, cacheCreation := parser.GetUsage()
			if input != 0 || output != 0 || cacheRead != 0 || cacheCreation != 0 {
				t.Fatalf("usage = (%d, %d, %d, %d), want all zero", input, output, cacheRead, cacheCreation)
			}
		})
	}
}

// 合法的大计数不受收敛影响——收敛的是无法表示的值，不是「大」。
func TestSSEUsageParserKeepsLargeRepresentableTokenCounts(t *testing.T) {
	t.Parallel()
	parser := &sseUsageParser{upstreamProtocol: "codex"}
	if err := parser.parseEvent(
		"response.completed",
		`{"type":"response.completed","usage":{"input_tokens":12000000,"output_tokens":9000000}}`,
	); err != nil {
		t.Fatalf("parseEvent() error = %v", err)
	}
	input, output, _, _ := parser.GetUsage()
	if input != 12000000 || output != 9000000 {
		t.Fatalf("usage = (%d, %d), want (12000000, 9000000)", input, output)
	}
}

// 守卫失败时必须给出坏字节的位置。sonic 的错误原本带 index，换成 json.Valid 后
// 只剩布尔——排障要知道帧坏在哪里，不是只知道它坏了。
func TestSSEJSONObjectMapErrorCarriesOffset(t *testing.T) {
	t.Parallel()
	_, err := sseJSONObjectMap([]byte(`{"type":"response.completed","usage":}`))
	if err == nil {
		t.Fatal("malformed frame must be rejected")
	}
	if !strings.Contains(err.Error(), "offset 38") {
		t.Fatalf("error = %q, want it to locate the offending byte", err)
	}
}

func TestCodexCreditsUsageProtocol(t *testing.T) {
	for _, tc := range []struct {
		name, credits      string
		primary, secondary any
		allowed, want      bool
	}{
		{"purchased_with_window_available", `{"has_credits":true,"balance":null}`, 22, 19, true, false},
		{"primary_exhausted", `{"has_credits":true,"balance":null}`, 100, 19, false, true},
		{"secondary_exhausted", `{"has_credits":true}`, 22, 100, true, true},
		{"both_exhausted", `{"has_credits":true}`, 100, 100, false, true},
		{"below_boundary", `{"has_credits":true}`, 99.99, 99.99, false, false},
		{"above_boundary", `{"has_credits":true}`, 101, 19, true, true},
		{"missing_windows", `{"has_credits":true}`, nil, nil, false, false},
		{"invalid_percentage", `{"has_credits":true}`, "100", nil, false, false},
		{"no_purchased_credits", `{"has_credits":false}`, 100, 100, false, false},
		{"missing_credits", `null`, 100, 100, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]any{"type": "codex.rate_limits", "credits": json.RawMessage(tc.credits), "rate_limits": map[string]any{"allowed": tc.allowed, "limit_reached": !tc.allowed,
				"primary": map[string]any{"used_percent": tc.primary}, "secondary": map[string]any{"used_percent": tc.secondary}},
				"code_review_rate_limits": map[string]any{"primary": map[string]any{"used_percent": 100}},
				"additional_rate_limits":  map[string]any{"other": map[string]any{"primary": map[string]any{"used_percent": 100}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			body := "data: " + string(payload) + "\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":100,\"output_tokens\":20}}}\n\n"
			for _, parser := range []usageParser{newSSEUsageParser("codex"), newJSONUsageParser("codex")} {
				for i := 0; i < len(body); i += 7 {
					if err := parser.Feed([]byte(body[i:min(i+7, len(body))])); err != nil {
						t.Fatal(err)
					}
				}
				input, output, _, _ := parser.GetUsage()
				if input != 100 || output != 20 || parser.GetCodexHasCredits() != tc.want {
					t.Fatalf("usage=%d/%d credit=%t, want 100/20 credit=%t", input, output, parser.GetCodexHasCredits(), tc.want)
				}
			}
		})
	}
}

/**
 * @brief 验证 JSON/SSE 的 OpenAI 写入 TTL 完整性、普通输入归一化及独立分桶。
 * @param t 测试上下文。
 */
func TestOpenAICacheWriteTTLUsage(t *testing.T) {
	for _, tc := range []struct {
		name, details string
		short, long   int
	}{
		{"30m", `{"ttl_30m_tokens":100,"ttl_12h_tokens":0}`, 100, 0},
		{"12h", `{"ttl_30m_tokens":0,"ttl_12h_tokens":100}`, 0, 100},
		{"mixed", `{"ttl_30m_tokens":30,"ttl_12h_tokens":70}`, 30, 70},
		{"partial", `{"ttl_12h_tokens":100}`, 0, 0},
		{"inconsistent", `{"ttl_30m_tokens":30,"ttl_12h_tokens":100}`, 0, 0},
		{"negative", `{"ttl_30m_tokens":-1,"ttl_12h_tokens":101}`, 0, 0},
		{"fractional", `{"ttl_30m_tokens":0.5,"ttl_12h_tokens":99.5}`, 0, 0},
		{"overflow", `{"ttl_30m_tokens":1e30,"ttl_12h_tokens":0}`, 0, 0},
		{"string", `{"ttl_30m_tokens":"0","ttl_12h_tokens":100}`, 0, 0},
		{"null", `null`, 0, 0},
	} {
		for _, route := range []string{"responses-json", "responses-sse", "chat-json", "chat-sse"} {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				usage := `"input_tokens":130,"output_tokens":1,"input_tokens_details":{"cached_tokens":20,"cache_write_tokens":100,"cache_write_tokens_details":` + tc.details + `}`
				proto := "codex"
				if strings.HasPrefix(route, "chat") {
					usage = strings.NewReplacer("input_tokens", "prompt_tokens", "output_tokens", "completion_tokens").Replace(usage)
					proto = "openai"
				}
				body := `{"usage":{` + usage + `}}`
				var p usageParser = newJSONUsageParser(proto)
				if strings.HasSuffix(route, "sse") {
					p = newSSEUsageParser(proto)
					body = "data: " + body + "\n\n"
				}
				if err := p.Feed([]byte(body)); err != nil {
					t.Fatal(err)
				}
				input, output, read, total := p.GetUsage()
				short, long := p.GetOpenAICacheBreakdown()
				five, hour, _ := p.GetCacheBreakdown()
				wantFive := 0
				if tc.short+tc.long == 0 {
					wantFive = 100
				}
				if input != 10 || output != 1 || read != 20 || total != 100 || short != tc.short || long != tc.long || five != wantFive || hour != 0 {
					t.Fatalf("usage=%d/%d/%d/%d TTL=%d/%d fallback=%d/%d", input, output, read, total, short, long, five, hour)
				}
			})
		}
	}
}

/**
 * @brief 相同总量的无明细重发保留已知 TTL，变更或显式非法明细使其失效。
 * @param t 测试上下文。
 */
func TestOpenAICacheWriteTTLSSESnapshot(t *testing.T) {
	for _, tc := range []struct {
		name, tail               string
		short, long, five, total int
	}{
		{"aggregate-only", `"cache_write_tokens":100`, 0, 100, 0, 100},
		{"placeholder-zero", `"cache_write_tokens":0`, 0, 100, 0, 100},
		{"corrected-total", `"cache_write_tokens":80`, 0, 0, 80, 80},
		{"invalid-details", `"cache_write_tokens":100,"cache_write_tokens_details":{"ttl_12h_tokens":100}`, 0, 0, 100, 100},
		{"new-snapshot", `"cache_write_tokens":100,"cache_write_tokens_details":{"ttl_30m_tokens":100,"ttl_12h_tokens":0}`, 100, 0, 0, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newSSEUsageParser("codex")
			initial := `data: {"usage":{"input_tokens":110,"output_tokens":1,"input_tokens_details":{"cache_write_tokens":100,"cache_write_tokens_details":{"ttl_30m_tokens":0,"ttl_12h_tokens":100}}}}` + "\n\n"
			tail := `data: {"type":"response.completed","response":{"usage":{"input_tokens":110,"output_tokens":1,"input_tokens_details":{` + tc.tail + `}}}}` + "\n\n"
			for _, frame := range []string{initial, tail} {
				if err := p.Feed([]byte(frame)); err != nil {
					t.Fatal(err)
				}
			}
			short, long := p.GetOpenAICacheBreakdown()
			five, _, _ := p.GetCacheBreakdown()
			_, _, _, total := p.GetUsage()
			if short != tc.short || long != tc.long || five != tc.five || total != tc.total {
				t.Fatalf("TTL=%d/%d fallback=%d total=%d", short, long, five, total)
			}
		})
	}
}
