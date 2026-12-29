package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	"ccLoad/internal/util"

	"github.com/tidwall/gjson"
)

/**
 * @brief Gemini 原生请求中思考控制字段的完整路径。
 */
const (
	geminiThinkingLevelPath  = "generationConfig.thinkingConfig." + geminiThinkingLevelKey  ///< 等级路径。
	geminiThinkingBudgetPath = "generationConfig.thinkingConfig." + geminiThinkingBudgetKey ///< 预算路径。
)

func TestWriteResponseWithHeaders_PreservesContentType(t *testing.T) {
	t.Parallel()

	w := &deadlineRecorderResponseWriter{}
	hdr := http.Header{}
	hdr.Set("Content-Type", "text/plain; charset=utf-8")
	hdr.Set("Connection", "keep-alive") // hop-by-hop should be stripped

	writeResponseWithHeaders(w, http.StatusBadGateway, hdr, []byte("oops"))

	if got := w.statusCode; got != http.StatusBadGateway {
		t.Fatalf("expected status %d, got %d", http.StatusBadGateway, got)
	}
	if got := w.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Fatalf("expected Content-Type preserved, got %q", got)
	}
	if got := w.Header().Get("Connection"); got != "" {
		t.Fatalf("expected hop-by-hop header stripped, got %q", got)
	}
	if got := w.body.String(); got != "oops" {
		t.Fatalf("expected body preserved, got %q", got)
	}
}

func TestShouldValidateStrictJSONBodyHonorsDeclaredJSONAndMultipart(t *testing.T) {
	if !shouldValidateStrictJSONBody("application/json", []byte("true")) {
		t.Fatal("declared JSON scalar must be validated")
	}
	if !shouldValidateStrictJSONBody("application/vnd.example+json; charset=utf-8", []byte("null")) {
		t.Fatal("+json media type must be validated")
	}
	if shouldValidateStrictJSONBody("multipart/form-data; boundary=abc", []byte(`{"looks":"json"}`)) {
		t.Fatal("multipart body must not be treated as JSON")
	}
}

func TestWriteResponseWithHeaders_DefaultsToJSONContentTypeWhenBodyLooksJSON(t *testing.T) {
	t.Parallel()

	w := &deadlineRecorderResponseWriter{}
	writeResponseWithHeaders(w, http.StatusBadGateway, nil, []byte(`{"error":"x"}`))

	if got := w.statusCode; got != http.StatusBadGateway {
		t.Fatalf("expected status %d, got %d", http.StatusBadGateway, got)
	}
	if got := w.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("expected Content-Type json, got %q", got)
	}
}

func TestWriteResponseWithHeaders_DisablesWriteTimeoutBeforeWriting(t *testing.T) {
	t.Parallel()

	w := &deadlineRecorderResponseWriter{}
	writeResponseWithHeaders(w, http.StatusBadGateway, nil, []byte(`{"error":"x"}`))

	if !w.deadlineCalled {
		t.Fatal("SetWriteDeadline was not called")
	}
	if !w.writeDeadline.IsZero() {
		t.Fatalf("writeDeadline=%v, want zero time", w.writeDeadline)
	}
}

func TestBuildLogEntry_StreamDiagMsg(t *testing.T) {
	channelID := int64(1)

	t.Run("上游错误按 UTF-8 字符边界截断", func(t *testing.T) {
		const prefix = "upstream status 503: "
		for _, last := range []string{"x", "中"} {
			body := strings.Repeat("x", 2047-len(prefix)) + last + "tail"
			entry := buildLogEntry(logEntryParams{
				StatusCode: http.StatusServiceUnavailable,
				Result:     &fwResult{UpstreamStatus: http.StatusServiceUnavailable, Body: []byte(body)},
			})
			want := prefix + strings.Repeat("x", 2047-len(prefix))
			if last == "x" {
				want += last
			}
			if entry.Message != want {
				t.Fatalf("truncation at %q: got %d bytes, want %d", last, len(entry.Message), len(want))
			}
		}
	})

	t.Run("正常成功响应", func(t *testing.T) {
		res := &fwResult{
			Status:       200,
			InputTokens:  10,
			OutputTokens: 20,
		}
		entry := buildLogEntry(logEntryParams{
			RequestModel: "claude-3",
			ChannelID:    channelID,
			StatusCode:   200,
			Duration:     1.5,
			IsStreaming:  true,
			APIKeyUsed:   "sk-test",
			Result:       res,
		})
		if entry.Message != "ok" {
			t.Errorf("expected Message='ok', got %q", entry.Message)
		}
	})

	t.Run("成本包含工具调用费用", func(t *testing.T) {
		res := &fwResult{
			Status:       200,
			InputTokens:  100,
			OutputTokens: 10,
			ToolCostUSD:  0.041592,
		}
		entry := buildLogEntry(logEntryParams{
			RequestModel: "gpt-5.4",
			ChannelID:    channelID,
			StatusCode:   200,
			Duration:     1.5,
			Result:       res,
		})

		expected := (100*2.50+10*15.00)/1_000_000 + 0.041592
		if !floatEquals(entry.Cost, expected) {
			t.Fatalf("entry cost = %.6f, 期望 %.6f", entry.Cost, expected)
		}
	})

	t.Run("流传输中断诊断", func(t *testing.T) {
		res := &fwResult{
			Status:        200,
			StreamDiagMsg: "[WARN] 流传输中断: 错误=unexpected EOF | 已读取=1024字节(分5次)",
		}
		entry := buildLogEntry(logEntryParams{
			RequestModel: "claude-3",
			ChannelID:    channelID,
			StatusCode:   200,
			Duration:     1.5,
			IsStreaming:  true,
			APIKeyUsed:   "sk-test",
			Result:       res,
		})
		if entry.Message != res.StreamDiagMsg {
			t.Errorf("expected Message=%q, got %q", res.StreamDiagMsg, entry.Message)
		}
	})

	t.Run("流响应不完整诊断", func(t *testing.T) {
		res := &fwResult{
			Status:        200,
			StreamDiagMsg: "[WARN] 流响应不完整: 正常EOF但无usage | 已读取=512字节(分3次)",
		}
		entry := buildLogEntry(logEntryParams{
			RequestModel: "claude-3",
			ChannelID:    channelID,
			StatusCode:   200,
			Duration:     1.5,
			IsStreaming:  true,
			APIKeyUsed:   "sk-test",
			Result:       res,
		})
		if entry.Message != res.StreamDiagMsg {
			t.Errorf("expected Message=%q, got %q", res.StreamDiagMsg, entry.Message)
		}
	})

	t.Run("errMsg优先于StreamDiagMsg", func(t *testing.T) {
		res := &fwResult{
			Status:        200,
			StreamDiagMsg: "[WARN] 流传输中断",
		}
		errMsg := "network error"
		entry := buildLogEntry(logEntryParams{
			RequestModel: "claude-3",
			ChannelID:    channelID,
			StatusCode:   200,
			Duration:     1.5,
			IsStreaming:  true,
			APIKeyUsed:   "sk-test",
			Result:       res,
			ErrMsg:       errMsg,
		})
		if entry.Message != errMsg {
			t.Errorf("expected Message=%q, got %q", errMsg, entry.Message)
		}
	})

	t.Run("响应头前传输错误明确没有上游响应体", func(t *testing.T) {
		res := &fwResult{
			Status: http.StatusBadGateway,
			Body:   []byte("unexpected EOF"),
		}
		entry := buildLogEntry(logEntryParams{
			RequestModel: "claude-sonnet-5",
			ChannelID:    channelID,
			StatusCode:   http.StatusBadGateway,
			Duration:     1.5,
			Result:       res,
			ErrMsg:       "unexpected EOF",
		})
		if !strings.HasPrefix(entry.Message, "upstream connection failed before HTTP response") ||
			!strings.Contains(entry.Message, "unexpected EOF") {
			t.Fatalf("transport error message=%q", entry.Message)
		}
	})

	t.Run("处理错误时普通日志保留上游响应体", func(t *testing.T) {
		res := &fwResult{
			Status:         http.StatusBadGateway,
			UpstreamStatus: http.StatusBadRequest,
			Body:           []byte(`{"error":{"message":"invalid thinking level"}}`),
		}
		entry := buildLogEntry(logEntryParams{
			RequestModel: "claude-sonnet-5",
			ChannelID:    channelID,
			StatusCode:   http.StatusBadGateway,
			Duration:     1.5,
			Result:       res,
			ErrMsg:       "decode upstream response",
		})
		if !strings.Contains(entry.Message, "decode upstream response") ||
			!strings.Contains(entry.Message, "invalid thinking level") {
			t.Fatalf("upstream error message=%q", entry.Message)
		}
	})

	t.Run("错误响应附带诊断", func(t *testing.T) {
		res := &fwResult{
			Status:        403,
			Body:          []byte(`{"error":"余额不足"}`),
			StreamDiagMsg: "error reading upstream body: stream error: INTERNAL_ERROR",
		}
		entry := buildLogEntry(logEntryParams{
			RequestModel: "gpt-5.2",
			ChannelID:    channelID,
			StatusCode:   403,
			Duration:     0.1,
			IsStreaming:  false,
			APIKeyUsed:   "sk-test",
			Result:       res,
		})
		if entry.Message == "" {
			t.Fatalf("expected Message not empty")
		}
		if !bytes.Contains([]byte(entry.Message), []byte("upstream status 403")) {
			t.Errorf("expected Message to include upstream status, got %q", entry.Message)
		}
		if !bytes.Contains([]byte(entry.Message), []byte("余额不足")) {
			t.Errorf("expected Message to include body excerpt, got %q", entry.Message)
		}
		if !bytes.Contains([]byte(entry.Message), []byte("error reading upstream body")) {
			t.Errorf("expected Message to include diag, got %q", entry.Message)
		}
	})
}

func TestExtractThinkingEffortPrefersOutputConfigEffortOverThinkingType(t *testing.T) {
	t.Parallel()

	got := extractThinkingEffortFromJSON([]byte(`{
		"thinking": {"type": "disabled"},
		"output_config": {"effort": "high"},
		"stream": true
	}`))
	if got != "high" {
		t.Fatalf("thinking_effort=%q, want high", got)
	}
}

func TestExtractThinkingEffortReadsCodexReasoningEffort(t *testing.T) {
	t.Parallel()

	got := extractThinkingEffortFromJSON([]byte(`{
		"reasoning": {"effort": "xhigh"},
		"stream": true
	}`))
	if got != "xhigh" {
		t.Fatalf("thinking_effort=%q, want xhigh", got)
	}
}

/**
 * @brief 读取 Gemini SDK 请求中的蛇形思考等级。
 * @param t 测试上下文。
 */
func TestExtractThinkingEffortReadsGeminiSDKConfig(t *testing.T) {
	t.Parallel()

	for _, body := range []string{
		`{"generation_config":{"thinking_config":{"thinking_level":" HIGH "}}}`,
		`{"generationConfig":{"thinking_config":{"thinkingLevel":"high"}}}`,
		`{"generationConfig":null,"generation_config":{"thinkingConfig":{"thinking_level":"high"}}}`,
		`{"generationConfig":{"thinkingConfig":{"thinkingLevel":null},"thinking_config":{"thinking_level":"high"}}}`,
		`{"request":{"generationConfig":{"thinkingConfig":{"includeThoughts":true}},"generation_config":{"thinkingConfig":{"thinkingLevel":"high"}}}}`,
		`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"high"},"thinking_config":{"thinking_level":"low"}},"generation_config":{"thinking_config":{"thinking_level":"medium"}}}`,
	} {
		if got := extractThinkingEffortFromJSON([]byte(body)); got != "high" {
			t.Errorf("thinking_effort=%q, want high. body=%s", got, body)
		}
	}
}

func TestThinkingEffortFromRequestPrefersModelSuffix(t *testing.T) {
	t.Parallel()

	got := thinkingEffortFromRequest("gpt-5.6-luna(max)", []byte(`{
		"model": "gpt-5.6-luna",
		"reasoning": {"effort": "low"}
	}`))
	if got != "max" {
		t.Fatalf("thinking_effort=%q, want max", got)
	}

	for requested, want := range map[string]string{
		"gpt-5.6-sol(50000)":  "max",
		"gpt-5.5(50000)":      "xhigh",
		"custom-model(50000)": "xhigh",
	} {
		if got := thinkingEffortFromRequest(requested, nil); got != want {
			t.Errorf("thinking effort for %s = %q, want %q", requested, got, want)
		}
	}

	// (none)/(auto) 在部分协议上以删除字段表达，只能从后缀读回来。
	got = thinkingEffortFromRequest("gpt-5.6-luna(none)", []byte(`{"model":"gpt-5.6-luna"}`))
	if got != "none" {
		t.Fatalf("thinking_effort=%q, want none", got)
	}

	got = thinkingEffortFromRequest("gpt-5.6-luna", []byte(`{
		"model": "gpt-5.6-luna",
		"reasoning": {"effort": "low"}
	}`))
	if got != "low" {
		t.Fatalf("thinking_effort=%q, want low", got)
	}
}

/**
 * @brief 验证思考后缀写入客户端协议允许的字段和档位。
 * @param t 测试上下文。
 */
func TestApplyThinkingSuffixWritesClientProtocolFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		clientProtocol protocol.Protocol
		requestedModel string
		body           string
		wantStrings    map[string]string
		wantInts       map[string]int64
		wantAbsent     []string
	}{
		{
			name:           "openai sol max 按 catalog 保留 max",
			clientProtocol: protocol.OpenAI,
			requestedModel: "gpt-5.6-sol(max)",
			body:           `{"model":"gpt-5.6-sol","reasoning_effort":"low"}`,
			wantStrings:    map[string]string{"reasoning_effort": "max"},
		},
		{
			name:           "numeric budget above xhigh uses max on capable model",
			clientProtocol: protocol.Codex,
			requestedModel: "gpt-5.6-sol(32769)",
			body:           `{"model":"gpt-5.6-sol"}`,
			wantStrings:    map[string]string{"reasoning.effort": "max"},
		},
		{
			name:           "unknown model keeps compatible numeric budget tier",
			clientProtocol: protocol.OpenAI,
			requestedModel: "custom-model(50000)",
			body:           `{"model":"custom-model"}`,
			wantStrings:    map[string]string{"reasoning_effort": "xhigh"},
		},
		{
			name:           "openai 无 max 的模型夹到 xhigh",
			clientProtocol: protocol.OpenAI,
			requestedModel: "gpt-5.5(max)",
			body:           `{"model":"gpt-5.5","reasoning_effort":"low"}`,
			wantStrings:    map[string]string{"reasoning_effort": "xhigh"},
		},
		{
			name:           "openai auto 删除字段而不是发非法枚举",
			clientProtocol: protocol.OpenAI,
			requestedModel: "gpt-5.6-luna(auto)",
			body:           `{"model":"gpt-5.6-luna","reasoning_effort":"low"}`,
			wantAbsent:     []string{"reasoning_effort"},
		},
		{
			name:           "codex 等级写在 reasoning.effort",
			clientProtocol: protocol.Codex,
			requestedModel: "gpt-5.6-luna(medium)",
			body:           `{"model":"gpt-5.6-luna","reasoning":{"effort":"low"}}`,
			wantStrings:    map[string]string{"reasoning.effort": "medium"},
		},
		{
			name:           "codex sol max 按 catalog 保留 max",
			clientProtocol: protocol.Codex,
			requestedModel: "gpt-5.6-sol(max)",
			body:           `{"model":"gpt-5.6-sol","reasoning":{"effort":"low"}}`,
			wantStrings:    map[string]string{"reasoning.effort": "max"},
		},
		{
			name:           "codex luna max 按 catalog 保留 max",
			clientProtocol: protocol.Codex,
			requestedModel: "gpt-5.6-luna(max)",
			body:           `{"model":"gpt-5.6-luna","reasoning":{"effort":"low"}}`,
			wantStrings:    map[string]string{"reasoning.effort": "max"},
		},
		{
			name:           "codex 无 max 的模型夹到 xhigh",
			clientProtocol: protocol.Codex,
			requestedModel: "gpt-5.5(max)",
			body:           `{"model":"gpt-5.5","reasoning":{"effort":"low"}}`,
			wantStrings:    map[string]string{"reasoning.effort": "xhigh"},
		},
		{
			name:           "anthropic minimal 收敛到 low",
			clientProtocol: protocol.Anthropic,
			requestedModel: "claude-opus-4-6(minimal)",
			body:           `{"model":"claude-opus-4-6","messages":[]}`,
			wantStrings: map[string]string{
				"thinking.type":        "adaptive",
				"output_config.effort": "low",
			},
		},
		{
			name:           "anthropic xhigh 收敛到 max",
			clientProtocol: protocol.Anthropic,
			requestedModel: "claude-opus-4-6(xhigh)",
			body:           `{"model":"claude-opus-4-6","messages":[]}`,
			wantStrings: map[string]string{
				"thinking.type":        "adaptive",
				"output_config.effort": "max",
			},
		},
		{
			name:           "anthropic none 归零为无 thinking 字段",
			clientProtocol: protocol.Anthropic,
			requestedModel: "claude-opus-4-6(none)",
			body:           `{"model":"claude-opus-4-6","thinking":{"type":"adaptive"},"output_config":{"effort":"high"}}`,
			wantAbsent:     []string{"thinking", "output_config"},
		},
		{
			name:           "anthropic auto 写 adaptive 不写 effort",
			clientProtocol: protocol.Anthropic,
			requestedModel: "claude-opus-4-6(auto)",
			body:           `{"model":"claude-opus-4-6","messages":[]}`,
			wantStrings:    map[string]string{"thinking.type": "adaptive"},
			wantAbsent:     []string{"output_config", "thinking.budget_tokens"},
		},
		{
			name:           "anthropic 预算走 enabled",
			clientProtocol: protocol.Anthropic,
			requestedModel: "claude-opus-4-6(8192)",
			body:           `{"model":"claude-opus-4-6","messages":[]}`,
			wantStrings:    map[string]string{"thinking.type": "enabled"},
			wantInts:       map[string]int64{"thinking.budget_tokens": 8192},
		},
		{
			name:           "anthropic 日期 ID 使用手动预算",
			clientProtocol: protocol.Anthropic,
			requestedModel: "claude-sonnet-4-5-20250929(high)",
			body:           `{"model":"claude-sonnet-4-5-20250929","messages":[]}`,
			wantStrings:    map[string]string{"thinking.type": "enabled"},
			wantInts:       map[string]int64{"thinking.budget_tokens": 24576},
			wantAbsent:     []string{"output_config.effort"},
		},
		{
			name:           "gemini xhigh 收敛到 high",
			clientProtocol: protocol.Gemini,
			requestedModel: "gemini-2.5-pro(xhigh)",
			body:           `{"contents":[]}`,
			wantStrings:    map[string]string{geminiThinkingLevelPath: "high"},
		},
		{
			name:           "gemini none 使用模型最低预算",
			clientProtocol: protocol.Gemini,
			requestedModel: "gemini-2.5-pro(none)",
			body:           `{"contents":[],"generationConfig":{"thinkingConfig":{"thinkingLevel":"high"}}}`,
			wantInts:       map[string]int64{geminiThinkingBudgetPath: 128},
			wantAbsent:     []string{geminiThinkingLevelPath},
		},
		{
			name:           "Gemini 协议下的 Claude 目标保留零预算供 Antigravity 清理",
			clientProtocol: protocol.Gemini,
			requestedModel: "claude-opus-5-5-high(none)",
			body:           `{"contents":[]}`,
			wantInts:       map[string]int64{geminiThinkingBudgetPath: 0},
			wantAbsent:     []string{geminiThinkingLevelPath},
		},
		{
			name:           "Gemini 关闭后缀使用最低等级并清理原预算",
			clientProtocol: protocol.Gemini,
			requestedModel: "gemini-3-flash-preview(0)",
			body:           `{"contents":[],"generation_config":{"thinking_config":{"thinking_budget":512}}}`,
			wantStrings:    map[string]string{"generation_config.thinking_config.thinking_level": "minimal"},
			wantAbsent:     []string{"generation_config.thinking_config.thinking_budget"},
		},
		{
			name:           "Gemini SDK 限额和摘要开关与显式等级并存",
			clientProtocol: protocol.Gemini,
			requestedModel: "gemini-3-pro(high)",
			body:           `{"contents":[],"generation_config":{"max_output_tokens":370,"thinking_config":{"thinking_budget":300,"include_thoughts":true}}}`,
			wantStrings:    map[string]string{"generation_config.thinking_config.thinking_level": "high", "generation_config.thinking_config.include_thoughts": "true"},
			wantInts:       map[string]int64{"generation_config.max_output_tokens": 370},
			wantAbsent:     []string{"generationConfig", "generation_config.thinking_config.thinking_budget"},
		},
		{
			name:           "Gemini 显式预算覆盖混合命名的等级",
			clientProtocol: protocol.Gemini,
			requestedModel: "gemini-2.5-pro(512)",
			body:           `{"contents":[],"generation_config":{"maxOutputTokens":1000,"thinkingConfig":{"thinking_level":"high","includeThoughts":true}}}`,
			wantStrings:    map[string]string{"generation_config.thinkingConfig.includeThoughts": "true"},
			wantInts:       map[string]int64{"generation_config.maxOutputTokens": 1000, "generation_config.thinkingConfig.thinkingBudget": 512},
			wantAbsent:     []string{"generationConfig", "generation_config.thinkingConfig.thinking_level"},
		},
		{
			name:           "Gemini 显式 auto 覆盖所有别名容器中的等级与预算",
			clientProtocol: protocol.Gemini,
			requestedModel: "gemini-2.5-pro(auto)",
			body: `{"contents":[],
				"generationConfig":{"maxOutputTokens":128,"thinkingLevel":"low",
					"thinkingConfig":{"thinkingLevel":"low","includeThoughts":true},
					"thinking_config":{"thinking_budget":123,"thinking_level":"low","include_thoughts":false}},
				"generation_config":{"max_output_tokens":999,"top_p":0.9,"thinking_level":"high",
					"thinkingConfig":{"thinkingBudget":456},"thinking_config":{"thinking_level":"high","include_thoughts":true}}}`,
			wantStrings: map[string]string{
				"generationConfig.thinkingConfig.includeThoughts": "true",
				"generationConfig.top_p":                          "0.9",
			},
			wantInts: map[string]int64{geminiThinkingBudgetPath: -1, "generationConfig.maxOutputTokens": 128},
			wantAbsent: []string{
				"generationConfig.thinkingLevel", "generationConfig.max_output_tokens",
				geminiThinkingLevelPath, "generationConfig.thinking_config", "generation_config",
			},
		},
		{
			name:           "codex 后缀清除会话更新中的等级",
			clientProtocol: protocol.Codex,
			requestedModel: "gpt-6.3-astra(low)",
			body:           `{"input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"xhigh"}},{"type":"configuration_update","reasoning":{"effort":"high"},"text":{"format":{"type":"text"}}}]}`,
			wantStrings:    map[string]string{"reasoning.effort": "low", "input.0.content": "hi", "input.1.text.format.type": "text"},
			wantAbsent:     []string{"input.1.reasoning", "input.2"},
		},
		{
			name:           "codex auto 后缀同时清除基线和会话更新",
			clientProtocol: protocol.Codex,
			requestedModel: "gpt-6.3-astra(auto)",
			body:           `{"reasoning":{"effort":"low"},"input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"xhigh"}}]}`,
			wantAbsent:     []string{"reasoning.effort", "input.1"},
		},
		{
			name:           "未识别后缀不改写",
			clientProtocol: protocol.OpenAI,
			requestedModel: "gpt-5.6-luna(foo)",
			body:           `{"model":"gpt-5.6-luna(foo)"}`,
			wantAbsent:     []string{"reasoning_effort"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := applyThinkingSuffix([]byte(tt.body), tt.clientProtocol, tt.requestedModel)
			for path, want := range tt.wantStrings {
				if actual := gjson.GetBytes(got, path).String(); actual != want {
					t.Fatalf("%s=%q, want %q. body=%s", path, actual, want, got)
				}
			}
			for path, want := range tt.wantInts {
				value := gjson.GetBytes(got, path)
				if !value.Exists() || value.Int() != want {
					t.Fatalf("%s=%s, want %d. body=%s", path, value.Raw, want, got)
				}
			}
			for _, path := range tt.wantAbsent {
				if gjson.GetBytes(got, path).Exists() {
					t.Fatalf("%s should be absent. body=%s", path, got)
				}
			}
		})
	}
}

// Antigravity 把请求包进 {"project","request":{...}} 信封。后缀写在客户端 body 上，
// 转换器负责放进信封；写在信封外层会被 prepareAntigravityRequestBody 整段丢弃。
func TestApplyThinkingSuffixSurvivesAntigravityEnvelope(t *testing.T) {
	t.Parallel()

	body := applyThinkingSuffix(
		[]byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		protocol.Gemini,
		"gemini-3-pro(high)",
	)
	envelope, err := translateAntigravityRequest(protocol.Gemini, "gemini-3-pro", body, false)
	if err != nil {
		t.Fatalf("translateAntigravityRequest() error = %v", err)
	}
	got := gjson.GetBytes(envelope, "request."+geminiThinkingLevelPath).String()
	if got != "high" {
		t.Fatalf("request.%s=%q, want high. envelope=%s", geminiThinkingLevelPath, got, envelope)
	}
}

func TestBuildLogEntry_CopiesReasoningTokens(t *testing.T) {
	t.Parallel()

	entry := buildLogEntry(logEntryParams{
		RequestModel: "gpt-5-codex",
		StatusCode:   http.StatusOK,
		Result: &fwResult{
			InputTokens:     10,
			OutputTokens:    20,
			ReasoningTokens: 1234,
		},
	})

	if entry.ReasoningTokens != 1234 {
		t.Fatalf("reasoning_tokens=%d, want 1234", entry.ReasoningTokens)
	}
}

func TestBuildLogEntry_ResponseModelDoesNotChangeBillingModel(t *testing.T) {
	t.Parallel()

	result := &fwResult{InputTokens: 1_000_000}
	entry := buildLogEntry(logEntryParams{
		RequestModel:  "client-model-alias",
		ActualModel:   "gpt-5.4",
		ResponseModel: "provider-reported-variant",
		StatusCode:    http.StatusOK,
		Result:        result,
	})

	wantCost := computeRequestCostWithPrice("gpt-5.4", "", nil, result)
	if !floatEquals(entry.Cost, wantCost) {
		t.Fatalf("cost=%.6f, want billing model cost %.6f", entry.Cost, wantCost)
	}
	if entry.ActualModel != "gpt-5.4" || entry.ResponseModel != "provider-reported-variant" {
		t.Fatalf("actual_model=%q response_model=%q, want gpt-5.4 / provider-reported-variant",
			entry.ActualModel, entry.ResponseModel)
	}
}

func TestComputeRequestCost_ServiceTierAppliesOnlyAsOpenAIPriceMultiplier(t *testing.T) {
	t.Parallel()

	gpt54LongContext := &fwResult{InputTokens: 300_000, OutputTokens: 1_000}
	got := computeRequestCostWithPrice("gpt-5.4", "priority", nil, gpt54LongContext)
	want := util.CalculateCostDetailed("gpt-5.4", 300_000, 1_000, 0, 0, 0) * 2
	if !floatEquals(got, want) {
		t.Fatalf("gpt-5.4 priority cost=%.6f, want %.6f", got, want)
	}

	qwenLongContext := &fwResult{InputTokens: 300_000, OutputTokens: 1_000_000}
	got = computeRequestCostWithPrice("qwen3.5-plus", "priority", nil, qwenLongContext)
	want = util.CalculateCostDetailed("qwen3.5-plus", 300_000, 1_000_000, 0, 0, 0)
	if !floatEquals(got, want) {
		t.Fatalf("qwen priority cost=%.6f, want service_tier ignored cost %.6f", got, want)
	}
}

func TestResolveBillingServiceTier(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		requested string
		observed  string
		want      string
	}{
		{name: "priority request is billing floor", requested: "priority", observed: "default", want: "priority"},
		{name: "priority request ignores standard response", requested: "priority", observed: "standard", want: "priority"},
		{name: "priority request ignores flex response", requested: "priority", observed: "flex", want: "priority"},
		{name: "anthropic downgrade", requested: "fast", observed: "standard", want: "standard"},
		{name: "codex auto is explicit fast tier", requested: "priority", observed: "auto", want: "auto"},
		{name: "codex auto is retained without request tier", requested: "", observed: "auto", want: "auto"},
		{name: "ultrafast is retained when served", requested: "ultrafast", observed: "ultrafast", want: "ultrafast"},
		{name: "ultrafast downgrade", requested: "ultrafast", observed: "priority", want: "priority"},
		{name: "ultrafast response is billed at actual tier", requested: "priority", observed: "ultrafast", want: "ultrafast"},
		{name: "ultrafast response is billed without request tier", requested: "", observed: "ultrafast", want: "ultrafast"},
		{name: "missing response uses request", requested: "priority", observed: "", want: "priority"},
		{name: "case and whitespace normalize", requested: " Priority ", observed: " DEFAULT ", want: "priority"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveBillingServiceTier(tt.requested, tt.observed); got != tt.want {
				t.Fatalf("resolveBillingServiceTier(%q, %q)=%q, want %q", tt.requested, tt.observed, got, tt.want)
			}
		})
	}
}

func TestBuildUpstreamURL_RewritesExactCodexResponsesForAlphaSearch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		baseURL     string
		requestPath string
		rawQuery    string
		want        string
	}{
		{
			name:        "official oauth responses",
			baseURL:     codexUpstreamURL + "#",
			requestPath: "/v1/alpha/search",
			want:        "https://chatgpt.com/backend-api/codex/alpha/search",
		},
		{
			name:        "v1 responses",
			baseURL:     "https://proxy.example/v1/responses#",
			requestPath: "/v1/alpha/search",
			want:        "https://proxy.example/v1/alpha/search",
		},
		{
			name:        "v1 codex responses",
			baseURL:     "https://proxy.example/v1/codex/responses#",
			requestPath: "/v1/alpha/search",
			want:        "https://proxy.example/v1/codex/alpha/search",
		},
		{
			name:        "already search exact",
			baseURL:     "https://proxy.example/v1/alpha/search#",
			requestPath: "/v1/alpha/search",
			want:        "https://proxy.example/v1/alpha/search",
		},
		{
			name:        "exact responses merges configured and request queries",
			baseURL:     "https://proxy.example/v1/responses?api-version=1#",
			requestPath: "/v1/alpha/search",
			rawQuery:    "limit=10&tag=a%2Bb&tag=c&key=downstream-secret",
			want:        "https://proxy.example/v1/alpha/search?api-version=1&limit=10&tag=a%2Bb&tag=c",
		},
		{
			name:        "malformed downstream key cannot bypass filtering",
			baseURL:     "https://proxy.example/v1/responses?api-version=1#",
			requestPath: "/v1/alpha/search",
			rawQuery:    "key=downstream-secret%ZZ&limit=10",
			want:        "https://proxy.example/v1/alpha/search?api-version=1&limit=10",
		},
		{
			name:        "responses request keeps exact responses",
			baseURL:     codexUpstreamURL + "#",
			requestPath: "/v1/responses",
			want:        codexUpstreamURL,
		},
		{
			name:        "non-exact appends path",
			baseURL:     "https://proxy.example",
			requestPath: "/v1/alpha/search",
			want:        "https://proxy.example/v1/alpha/search",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := buildUpstreamURL(tt.baseURL, tt.requestPath, tt.rawQuery); got != tt.want {
				t.Fatalf("buildUpstreamURL = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReplaceModelInPathOnlyRewritesGeminiModelsSegment(t *testing.T) {
	t.Parallel()

	got := replaceModelInPath(
		"/v1beta/projects/gemini-2.5-pro/models/gemini-2.5-pro:generateContent",
		"gemini-2.5-pro",
		"gemini-2.5-flash",
	)
	want := "/v1beta/projects/gemini-2.5-pro/models/gemini-2.5-flash:generateContent"
	if got != want {
		t.Fatalf("replaceModelInPath()=%q, want %q", got, want)
	}
}

func TestCopyRequestHeaders_StripsHopByHopAndAuth(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://example.com", nil)
	if err != nil {
		t.Fatal(err)
	}

	src := http.Header{}
	src.Set("Connection", "Upgrade, X-Hop")
	src.Set("Upgrade", "websocket")
	src.Set("X-Hop", "1")
	src.Set("Keep-Alive", "timeout=5")
	src.Set("TE", "trailers")
	src.Set("Trailer", "X-Trailer")
	src.Set("Proxy-Authorization", "secret")
	src.Set("Authorization", "Bearer client-token")
	src.Set("X-API-Key", "client-token2")
	src.Set("x-goog-api-key", "client-goog")
	src.Set("Accept-Encoding", "br")
	src.Set("X-Pass", "ok")

	copyRequestHeaders(req, src)

	if got := req.Header.Get("X-Pass"); got != "ok" {
		t.Fatalf("expected X-Pass=ok, got %q", got)
	}
	if got := req.Header.Get("Accept"); got != "application/json" {
		t.Fatalf("expected default Accept=application/json, got %q", got)
	}

	for _, k := range []string{
		"Connection",
		"Upgrade",
		"X-Hop",
		"Keep-Alive",
		"TE",
		"Trailer",
		"Proxy-Authorization",
		"Authorization",
		"X-API-Key",
		"x-goog-api-key",
		"Accept-Encoding",
	} {
		if v := req.Header.Get(k); v != "" {
			t.Fatalf("expected header %q stripped, got %q", k, v)
		}
	}
}

func TestFilterAndWriteResponseHeaders_StripsHopByHop(t *testing.T) {
	w := newRecorder()

	hdr := http.Header{}
	hdr.Set("Connection", "Upgrade, X-Hop")
	hdr.Set("Upgrade", "websocket")
	hdr.Set("X-Hop", "1")
	hdr.Set("Transfer-Encoding", "chunked")
	hdr.Set("Trailer", "X-Trailer")
	hdr.Set("Content-Length", "123")
	hdr.Set("Content-Encoding", "br")
	hdr.Set("X-Pass", "ok")

	filterAndWriteResponseHeaders(w, hdr)

	if got := w.Header().Get("X-Pass"); got != "ok" {
		t.Fatalf("expected X-Pass=ok, got %q", got)
	}
	if got := w.Header().Get("Content-Encoding"); got != "br" {
		t.Fatalf("expected Content-Encoding=br, got %q", got)
	}

	for _, k := range []string{
		"Connection",
		"Upgrade",
		"X-Hop",
		"Transfer-Encoding",
		"Trailer",
		"Content-Length",
	} {
		if v := w.Header().Get(k); v != "" {
			t.Fatalf("expected header %q stripped, got %q", k, v)
		}
	}
}

func TestSafeBodyToString(t *testing.T) {
	t.Parallel()

	if got := safeBodyToString(nil); got != "" {
		t.Fatalf("expected empty string for nil, got %q", got)
	}
	if got := safeBodyToString([]byte("hello\nworld")); got != "hello\nworld" {
		t.Fatalf("expected plain string passthrough, got %q", got)
	}

	bin := make([]byte, 200) // 全0：显然不是文本
	if got := safeBodyToString(bin); got != "[binary/compressed response]" {
		t.Fatalf("expected binary placeholder, got %q", got)
	}
}

func TestIsLikelyText(t *testing.T) {
	t.Parallel()

	if !isLikelyText([]byte("abc\tdef\n")) {
		t.Fatal("expected ascii text to be likely text")
	}

	// 高字节（UTF-8/非ASCII）不应被当作“不可打印字符”
	if !isLikelyText([]byte{0xe4, 0xbd, 0xa0, 0xe5, 0xa5, 0xbd}) { // "你好" 的 UTF-8
		t.Fatal("expected utf-8 bytes to be likely text")
	}

	notText := make([]byte, 100)
	for i := range notText {
		notText[i] = 0x00
	}
	if isLikelyText(notText) {
		t.Fatal("expected binary data to be not likely text")
	}
}

func TestParseTimeout(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		query  map[string][]string
		header http.Header
		want   time.Duration
	}{
		{
			name:   "query_timeout_ms",
			query:  map[string][]string{"timeout_ms": {"500"}},
			header: nil,
			want:   500 * time.Millisecond,
		},
		{
			name:   "query_timeout_s",
			query:  map[string][]string{"timeout_s": {"10"}},
			header: nil,
			want:   10 * time.Second,
		},
		{
			name:   "query_timeout_ms_priority",
			query:  map[string][]string{"timeout_ms": {"1000"}, "timeout_s": {"5"}},
			header: nil,
			want:   1 * time.Second, // timeout_ms 优先
		},
		{
			name:  "header_timeout_ms",
			query: nil,
			header: http.Header{
				"X-Timeout-Ms": []string{"2000"},
			},
			want: 2 * time.Second,
		},
		{
			name:  "header_timeout_s",
			query: nil,
			header: http.Header{
				"X-Timeout-S": []string{"30"},
			},
			want: 30 * time.Second,
		},
		{
			name:   "query_priority_over_header",
			query:  map[string][]string{"timeout_ms": {"100"}},
			header: http.Header{"X-Timeout-Ms": []string{"9999"}},
			want:   100 * time.Millisecond, // query 优先
		},
		{
			name:   "invalid_value_returns_zero",
			query:  map[string][]string{"timeout_ms": {"invalid"}},
			header: nil,
			want:   0,
		},
		{
			name:   "negative_value_returns_zero",
			query:  map[string][]string{"timeout_ms": {"-100"}},
			header: nil,
			want:   0,
		},
		{
			name:   "empty_returns_zero",
			query:  nil,
			header: nil,
			want:   0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseTimeout(tc.query, tc.header)
			if got != tc.want {
				t.Errorf("parseTimeout()=%v, want %v", got, tc.want)
			}
		})
	}
}

// TestPrepareRequestBody_FuzzyMatch 测试模糊匹配模型名替换
// 确保 model_fuzzy_match 启用时，请求体中的模型名会被替换为匹配到的实际模型名
func TestPrepareRequestBody_FuzzyMatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		modelFuzzyMatch bool
		configModels    []model.ModelEntry
		originalModel   string
		requestBody     string
		wantModel       string
		wantBodyModel   string // 期望请求体中的模型名
	}{
		{
			name:            "精确匹配_不修改模型名",
			modelFuzzyMatch: true,
			configModels:    []model.ModelEntry{{Model: "gpt-4"}},
			originalModel:   "gpt-4",
			requestBody:     `{"model":"gpt-4","messages":[]}`,
			wantModel:       "gpt-4",
			wantBodyModel:   "gpt-4",
		},
		{
			name:            "思考后缀-body 模型名剥离后按基名转发",
			modelFuzzyMatch: false,
			configModels:    []model.ModelEntry{{Model: "gpt-5.6-luna"}},
			originalModel:   "gpt-5.6-luna",
			requestBody:     `{"model":"gpt-5.6-luna(max)","messages":[]}`,
			wantModel:       "gpt-5.6-luna",
			wantBodyModel:   "gpt-5.6-luna",
		},
		{
			name:            "模糊匹配_替换为实际模型名",
			modelFuzzyMatch: true,
			configModels:    []model.ModelEntry{{Model: "gemini-2.5-flash"}},
			originalModel:   "flash", // 用户请求的模糊名称
			requestBody:     `{"model":"flash","messages":[]}`,
			wantModel:       "gemini-2.5-flash",
			wantBodyModel:   "gemini-2.5-flash",
		},
		{
			name:            "模糊匹配关闭_不替换模型名",
			modelFuzzyMatch: false,
			configModels:    []model.ModelEntry{{Model: "gemini-2.5-flash"}},
			originalModel:   "flash",
			requestBody:     `{"model":"flash","messages":[]}`,
			wantModel:       "flash", // 不替换
			wantBodyModel:   "flash",
		},
		{
			name:            "模糊匹配_多个候选选最新版本",
			modelFuzzyMatch: true,
			configModels: []model.ModelEntry{
				{Model: "claude-sonnet-4-5-20250514"},
				{Model: "claude-sonnet-4-5-20250929"},
			},
			originalModel: "sonnet",
			requestBody:   `{"model":"sonnet","messages":[]}`,
			wantModel:     "claude-sonnet-4-5-20250929", // 最新版本
			wantBodyModel: "claude-sonnet-4-5-20250929",
		},
		{
			name:            "重定向优先于模糊匹配",
			modelFuzzyMatch: true,
			configModels: []model.ModelEntry{
				{Model: "gpt-4", RedirectModel: "gpt-4-turbo"},
				{Model: "gpt-4-turbo"},
			},
			originalModel: "gpt-4",
			requestBody:   `{"model":"gpt-4","messages":[]}`,
			wantModel:     "gpt-4-turbo", // 重定向优先
			wantBodyModel: "gpt-4-turbo",
		},
		{
			name:            "模糊匹配_无匹配时保持原样",
			modelFuzzyMatch: true,
			configModels:    []model.ModelEntry{{Model: "gpt-4"}},
			originalModel:   "claude",
			requestBody:     `{"model":"claude","messages":[]}`,
			wantModel:       "claude", // 无匹配，保持原样
			wantBodyModel:   "claude",
		},
		{
			// 注意：gemini-3-flash 不包含于 gemini-2.5-flash，因此不会匹配
			// 模糊匹配是子串包含，不是相似度匹配
			name:            "模糊匹配_不同版本号不匹配",
			modelFuzzyMatch: true,
			configModels:    []model.ModelEntry{{Model: "gemini-2.5-flash"}},
			originalModel:   "gemini-3-flash", // 不存在的模型
			requestBody:     `{"model":"gemini-3-flash","messages":[]}`,
			wantModel:       "gemini-3-flash", // 不匹配，保持原样
			wantBodyModel:   "gemini-3-flash",
		},
		{
			// 子串匹配：flash 包含于 gemini-2.5-flash
			name:            "模糊匹配_子串匹配成功",
			modelFuzzyMatch: true,
			configModels:    []model.ModelEntry{{Model: "gemini-2.5-flash"}},
			originalModel:   "2.5-flash", // 子串
			requestBody:     `{"model":"2.5-flash","messages":[]}`,
			wantModel:       "gemini-2.5-flash",
			wantBodyModel:   "gemini-2.5-flash",
		},
		{
			// 核心场景：gemini-3-flash → gemini-3-flash-preview
			// gemini-3-flash 是 gemini-3-flash-preview 的子串
			name:            "模糊匹配_gemini-3-flash到preview版本",
			modelFuzzyMatch: true,
			configModels:    []model.ModelEntry{{Model: "gemini-3-flash-preview"}},
			originalModel:   "gemini-3-flash",
			requestBody:     `{"model":"gemini-3-flash","messages":[]}`,
			wantModel:       "gemini-3-flash-preview",
			wantBodyModel:   "gemini-3-flash-preview",
		},
		{
			// [FIX] 2026-01: 链式解析场景
			// gemini-3-flash → 模糊匹配 gemini-3-flash-preview → 重定向 gemini-3-flash-preview-0719
			name:            "链式解析_模糊匹配后再重定向",
			modelFuzzyMatch: true,
			configModels: []model.ModelEntry{
				{Model: "gemini-3-flash-preview", RedirectModel: "gemini-3-flash-preview-0719"},
				{Model: "gemini-3-flash-preview-0719"},
			},
			originalModel: "gemini-3-flash",
			requestBody:   `{"model":"gemini-3-flash","messages":[]}`,
			wantModel:     "gemini-3-flash-preview-0719", // 模糊匹配后再重定向
			wantBodyModel: "gemini-3-flash-preview-0719",
		},
		{
			name:            "模糊匹配后不多跟随一层重定向",
			modelFuzzyMatch: true,
			configModels: []model.ModelEntry{
				{Model: "provider-alias", RedirectModel: "middle"},
				{Model: "middle", RedirectModel: "final"},
			},
			originalModel: "alias",
			requestBody:   `{"model":"alias","messages":[]}`,
			wantModel:     "middle",
			wantBodyModel: "middle",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// 构造 Server（只设置 modelFuzzyMatch）
			s := newTestServer(&Server{
				modelFuzzyMatch: tt.modelFuzzyMatch,
			})

			// 构造 Config
			cfg := &model.Config{
				ModelEntries: tt.configModels,
			}

			// 构造请求上下文
			reqCtx := &proxyRequestContext{
				originalModel: tt.originalModel,
				body:          []byte(tt.requestBody),
			}

			// 调用被测函数
			actualModel, bodyToSend := s.prepareRequestBody(cfg, reqCtx, protocol.OpenAI)

			// 验证返回的模型名
			if actualModel != tt.wantModel {
				t.Errorf("actualModel = %q, want %q", actualModel, tt.wantModel)
			}

			// 验证请求体中的模型名
			var reqData map[string]any
			if err := json.Unmarshal(bodyToSend, &reqData); err != nil {
				t.Fatalf("failed to unmarshal body: %v", err)
			}
			if gotModel, _ := reqData["model"].(string); gotModel != tt.wantBodyModel {
				t.Errorf("body model = %q, want %q", gotModel, tt.wantBodyModel)
			}
		})
	}
}

func TestAPIKeyModelScopeUsesLogicalModelBeforeRedirect(t *testing.T) {
	t.Parallel()

	s := newTestServer(&Server{modelFuzzyMatch: true})
	cfg := &model.Config{
		URLs: model.ChannelURLs{{URL: "https://api.example.com"}},
		ModelEntries: []model.ModelEntry{
			{Model: "gemini-3-flash-preview", RedirectModel: "alias"},
			{Model: "alias", RedirectModel: "upstream"},
		},
	}
	keys := []*model.APIKey{
		{APIKey: "sk-logical", AllowedModels: []string{"gemini-3-flash-preview"}},
		{APIKey: "sk-upstream", AllowedModels: []string{"alias"}},
	}

	rows := s.enumerateModelRows(cfg, "gemini-3-flash")
	if len(rows) == 0 || rows[0].logicalModel != "gemini-3-flash-preview" {
		t.Fatalf("model rows=%+v, want logical model gemini-3-flash-preview", rows)
	}
	filtered, scoped := s.filterAPIKeysForModelRow(cfg, keys, rows[0], "anthropic")
	if !scoped || len(filtered) != 1 || filtered[0].APIKey != "sk-logical" {
		t.Fatalf("filtered keys=%v scoped=%v, want only logical-model key", filtered, scoped)
	}
}

func TestPrepareRequestBody_PreservesLargeIntegersOnModelRewrite(t *testing.T) {
	t.Parallel()

	s := newTestServer(&Server{
		modelFuzzyMatch: true,
	})
	cfg := &model.Config{
		ModelEntries: []model.ModelEntry{
			{Model: "gemini-3-flash-preview"},
		},
	}
	reqCtx := &proxyRequestContext{
		originalModel: "gemini-3-flash",
		body:          []byte(`{"model":"gemini-3-flash","id":9223372036854775807,"messages":[]}`),
	}

	actualModel, bodyToSend := s.prepareRequestBody(cfg, reqCtx, protocol.OpenAI)
	if actualModel != "gemini-3-flash-preview" {
		t.Fatalf("actualModel = %q, want %q", actualModel, "gemini-3-flash-preview")
	}
	if !bytes.Contains(bodyToSend, []byte(`"id":9223372036854775807`)) {
		t.Fatalf("expected large integer preserved, got %s", bodyToSend)
	}

	var reqData map[string]any
	if err := json.Unmarshal(bodyToSend, &reqData); err != nil {
		t.Fatalf("failed to unmarshal body: %v", err)
	}
	if gotModel, _ := reqData["model"].(string); gotModel != "gemini-3-flash-preview" {
		t.Fatalf("body model = %q, want %q", gotModel, "gemini-3-flash-preview")
	}
}

func TestStripAnthropicBillingHeaders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		input         string
		wantHasSystem bool
		wantSystem    any
		extraAssert   func(t *testing.T, result []byte)
	}{
		{
			name:          "无system字段_不修改",
			input:         `{"model":"claude-3","messages":[]}`,
			wantHasSystem: false,
		},
		{
			name:          "system为字符串_不修改",
			input:         `{"model":"claude-3","system":"you are helpful","messages":[]}`,
			wantHasSystem: true,
			wantSystem:    "you are helpful",
		},
		{
			name:          "过滤billing_header条目",
			input:         `{"model":"claude-3","system":[{"type":"text","text":"you are helpful"},{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.42.603; cc_entrypoint=cli; cch=00000;"}],"messages":[]}`,
			wantHasSystem: true,
			wantSystem: []any{
				map[string]any{"type": "text", "text": "you are helpful"},
			},
		},
		{
			name:          "全部为billing_header_移除system",
			input:         `{"model":"claude-3","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.42.603; cc_entrypoint=cli; cch=00000;"}],"messages":[]}`,
			wantHasSystem: false, // system 被完全移除
		},
		{
			name:          "无billing_header_不修改",
			input:         `{"model":"claude-3","system":[{"type":"text","text":"prompt1"},{"type":"text","text":"prompt2"}],"messages":[]}`,
			wantHasSystem: true,
			wantSystem: []any{
				map[string]any{"type": "text", "text": "prompt1"},
				map[string]any{"type": "text", "text": "prompt2"},
			},
		},
		{
			name:          "混合多条_只过滤billing",
			input:         `{"model":"claude-3","system":[{"type":"text","text":"system prompt"},{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.42.603; cc_entrypoint=cli; cch=00000;"},{"type":"text","text":"another prompt"}],"messages":[]}`,
			wantHasSystem: true,
			wantSystem: []any{
				map[string]any{"type": "text", "text": "system prompt"},
				map[string]any{"type": "text", "text": "another prompt"},
			},
		},
		{
			name:          "包含子串但非注入格式_不删除",
			input:         `{"model":"claude-3","system":[{"type":"text","text":"请解释 x-anthropic-billing-header 的含义"}],"messages":[]}`,
			wantHasSystem: true,
			wantSystem: []any{
				map[string]any{"type": "text", "text": "请解释 x-anthropic-billing-header 的含义"},
			},
		},
		{
			name:          "billing前缀但无键值对_不删除",
			input:         `{"model":"claude-3","system":[{"type":"text","text":"x-anthropic-billing-header: this is plain text"}],"messages":[]}`,
			wantHasSystem: true,
			wantSystem: []any{
				map[string]any{"type": "text", "text": "x-anthropic-billing-header: this is plain text"},
			},
		},
		{
			name:          "过滤时保持大整数精度",
			input:         `{"model":"claude-3","id":9223372036854775807,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.42.603; cc_entrypoint=cli; cch=00000;"},{"type":"text","text":"keep me"}],"messages":[]}`,
			wantHasSystem: true,
			wantSystem: []any{
				map[string]any{"type": "text", "text": "keep me"},
			},
			extraAssert: func(t *testing.T, result []byte) {
				t.Helper()
				if !bytes.Contains(result, []byte(`"id":9223372036854775807`)) {
					t.Fatalf("expected large integer preserved, got %s", result)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result := stripAnthropicBillingHeaders([]byte(tt.input))
			if tt.extraAssert != nil {
				tt.extraAssert(t, result)
			}

			var got map[string]any
			if err := json.Unmarshal(result, &got); err != nil {
				t.Fatalf("failed to unmarshal result: %v", err)
			}

			systemVal, hasSystem := got["system"]
			if hasSystem != tt.wantHasSystem {
				t.Fatalf("has system = %v, want %v (value=%v)", hasSystem, tt.wantHasSystem, systemVal)
			}
			if !tt.wantHasSystem {
				return
			}

			// 验证 system 内容
			wantJSON, _ := json.Marshal(tt.wantSystem)
			gotJSON, _ := json.Marshal(systemVal)
			if string(gotJSON) != string(wantJSON) {
				t.Errorf("system = %s, want %s", gotJSON, wantJSON)
			}
		})
	}
}

// [FIX] 2026-01: 验证模糊匹配后 URL 路径中的模型名也被正确替换
func TestReplaceModelInPath_GeminiAPI(t *testing.T) {
	tests := []struct {
		name          string
		originalPath  string
		originalModel string
		actualModel   string
		wantPath      string
	}{
		{
			name:          "Gemini streamGenerateContent 模型名替换",
			originalPath:  "/v1beta/models/gemini-3-flash:streamGenerateContent",
			originalModel: "gemini-3-flash",
			actualModel:   "gemini-3-flash-preview",
			wantPath:      "/v1beta/models/gemini-3-flash-preview:streamGenerateContent",
		},
		{
			name:          "Gemini generateContent 模型名替换",
			originalPath:  "/v1beta/models/gemini-pro:generateContent",
			originalModel: "gemini-pro",
			actualModel:   "gemini-1.5-pro",
			wantPath:      "/v1beta/models/gemini-1.5-pro:generateContent",
		},
		{
			name:          "模型名未变更不替换",
			originalPath:  "/v1beta/models/gemini-2.0-flash:streamGenerateContent",
			originalModel: "gemini-2.0-flash",
			actualModel:   "gemini-2.0-flash",
			wantPath:      "/v1beta/models/gemini-2.0-flash:streamGenerateContent",
		},
		{
			name:          "OpenAI 路径无模型名",
			originalPath:  "/v1/chat/completions",
			originalModel: "gpt-4",
			actualModel:   "gpt-4-turbo",
			wantPath:      "/v1/chat/completions",
		},
		{
			name:          "思考后缀-路径模型段替换为基名",
			originalPath:  "/v1beta/models/gemini-2.5-pro(high):generateContent",
			originalModel: "gemini-2.5-pro(high)",
			actualModel:   "gemini-2.5-pro",
			wantPath:      "/v1beta/models/gemini-2.5-pro:generateContent",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requestPath := replaceModelInPath(tt.originalPath, tt.originalModel, tt.actualModel)

			if requestPath != tt.wantPath {
				t.Errorf("requestPath = %q, want %q", requestPath, tt.wantPath)
			}
		})
	}
}

// Gemini 请求体没有 model 字段，模型在 URL 路径里。改写模型名不能顺手注入一个 model 键。
func TestReplaceJSONRequestModel_LeavesBodyWithoutModelUntouched(t *testing.T) {
	t.Parallel()

	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	got := replaceJSONRequestModel(body, "gemini-2.5-flash")
	if gjson.GetBytes(got, "model").Exists() {
		t.Fatalf("model must not be injected into a Gemini body: %s", got)
	}
}

/**
 * @brief 验证 Gemini 路径按最后一个冒号拆分模型与动作，含冒号的模型 ID 保持完整。
 * @param t 测试上下文。
 */
func TestExtractModelFromPath_ModelIDWithColons(t *testing.T) {
	t.Parallel()

	for path, want := range map[string]string{
		"/v1beta/models/qwen3:32b:streamGenerateContent": "qwen3:32b",
		"/v1beta/models/org:model:v1:generateContent":    "org:model:v1",
		"/v1beta/models/gemini-2.5-pro:generateContent":  "gemini-2.5-pro",
		"/v1beta/models/gemini-2.5-pro":                  "gemini-2.5-pro",
		"/v1beta/models/qwen3:32b:countTokens/extra":     "qwen3:32b",
		"/v1/chat/completions":                           "",
	} {
		if got := extractModelFromPath(path); got != want {
			t.Errorf("extractModelFromPath(%q)=%q, want %q", path, got, want)
		}
	}
	got := rewriteUpstreamRequestPath("/v1beta/models/qwen3:32b:streamGenerateContent", "qwen3:72b")
	if want := "/v1beta/models/qwen3:72b:streamGenerateContent"; got != want {
		t.Fatalf("rewriteUpstreamRequestPath()=%q, want %q", got, want)
	}
}

func TestInjectAnthropicBetaFlag_MergesIntoRawLowercaseKey(t *testing.T) {
	t.Parallel()

	req, err := http.NewRequest(http.MethodPost, "https://anyrouter.top/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	setRawHeader(req.Header, "anthropic-beta", "claude-code-20250219,oauth-2025-04-20")

	injectAnthropicBetaFlag(req, "context-1m-2025-08-07")

	var keys []string
	var values []string
	for name, vs := range req.Header {
		if strings.EqualFold(name, "anthropic-beta") {
			keys = append(keys, name)
			values = append(values, vs...)
		}
	}
	if len(keys) != 1 || keys[0] != "anthropic-beta" {
		t.Fatalf("anthropic-beta keys = %v, want a single raw key", keys)
	}
	joined := strings.Join(values, ",")
	if !strings.Contains(joined, "claude-code-20250219") || !strings.Contains(joined, "context-1m-2025-08-07") {
		t.Fatalf("anthropic-beta = %v, want CLI betas plus context-1m", values)
	}
	if strings.Count(joined, "context-1m-2025-08-07") != 1 {
		t.Fatalf("context-1m duplicated: %v", values)
	}

	injectAnthropicBetaFlag(req, "context-1m-2025-08-07")
	if strings.Count(joinedHeaderValuesFold(req.Header, "anthropic-beta"), "context-1m-2025-08-07") != 1 {
		t.Fatalf("second inject duplicated the flag: %v", req.Header)
	}
}

func TestInjectAnthropicBetaFlagUsesExactTokensAndDropsEmptyValues(t *testing.T) {
	t.Parallel()

	const flag = "context-1m-2025-08-07"
	req, err := http.NewRequest(http.MethodPost, "https://anyrouter.top/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	setRawHeader(req.Header, "anthropic-beta", "  foo-"+flag+"-bar, , oauth-2025-04-20  ")

	injectAnthropicBetaFlag(req, flag)

	got := joinedHeaderValuesFold(req.Header, "anthropic-beta")
	if got != "foo-"+flag+"-bar,oauth-2025-04-20,"+flag {
		t.Fatalf("anthropic-beta = %q, want exact token append without empty values", got)
	}
	if slices.Contains(strings.Split(got, ","), flag) {
		return
	}
	t.Fatalf("anthropic-beta = %q, exact flag token missing", got)
}

func TestInjectAnthropicBetaFlagHandlesEmptyExistingHeader(t *testing.T) {
	t.Parallel()

	const flag = "context-1m-2025-08-07"
	req, err := http.NewRequest(http.MethodPost, "https://anyrouter.top/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	setRawHeader(req.Header, "anthropic-beta", "")

	injectAnthropicBetaFlag(req, flag)

	if got := joinedHeaderValuesFold(req.Header, "anthropic-beta"); got != flag {
		t.Fatalf("anthropic-beta = %q, want %q without a leading comma", got, flag)
	}
}

func joinedHeaderValuesFold(h http.Header, name string) string {
	var values []string
	for key, vs := range h {
		if strings.EqualFold(key, name) {
			values = append(values, vs...)
		}
	}
	return strings.Join(values, ",")
}

func TestStripAnthropicProtocolHeaders(t *testing.T) {
	t.Parallel()

	anthropicHeaders := []string{"anthropic-version", "anthropic-beta", "anthropic-dangerous-direct-browser-access"}

	tests := []struct {
		name             string
		upstreamProtocol string
		shouldStrip      bool
	}{
		{"anthropic upstream keeps headers", "anthropic", false},
		{"openai upstream strips headers", "openai", true},
		{"gemini upstream strips headers", "gemini", true},
		{"codex upstream strips headers", "codex", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req, _ := http.NewRequest("POST", "http://example.com/v1/chat/completions", nil)
			req.Header.Set("anthropic-version", "2023-06-01")
			req.Header.Set("anthropic-beta", "context-1m-2025-08-07")
			req.Header.Set("anthropic-dangerous-direct-browser-access", "true")
			req.Header.Set("Content-Type", "application/json") // 非 Anthropic 头应保留

			stripAnthropicProtocolHeaders(req, tt.upstreamProtocol)

			for _, h := range anthropicHeaders {
				got := req.Header.Get(h)
				if tt.shouldStrip && got != "" {
					t.Errorf("header %q should be stripped for %s upstream, got %q", h, tt.upstreamProtocol, got)
				}
				if !tt.shouldStrip && got == "" {
					t.Errorf("header %q should be kept for %s upstream", h, tt.upstreamProtocol)
				}
			}
			// 非 Anthropic 头始终保留
			if req.Header.Get("Content-Type") != "application/json" {
				t.Error("non-anthropic header Content-Type was incorrectly removed")
			}
		})
	}

	t.Run("openai upstream strips raw lowercase fingerprint keys", func(t *testing.T) {
		t.Parallel()
		req, _ := http.NewRequest("POST", "http://example.com/v1/chat/completions", nil)
		setRawHeader(req.Header, "anthropic-version", "2023-06-01")
		setRawHeader(req.Header, "anthropic-beta", "claude-code-20250219")
		setRawHeader(req.Header, "anthropic-dangerous-direct-browser-access", "true")
		setRawHeader(req.Header, "Content-Type", "application/json")
		stripAnthropicProtocolHeaders(req, "openai")
		for name := range req.Header {
			if strings.EqualFold(name, "anthropic-version") ||
				strings.EqualFold(name, "anthropic-beta") ||
				strings.EqualFold(name, "anthropic-dangerous-direct-browser-access") {
				t.Fatalf("raw Anthropic header %q survived strip: %v", name, req.Header)
			}
		}
		if rawHeaderValues(req.Header, "Content-Type")[0] != "application/json" {
			t.Fatalf("Content-Type should be kept: %v", req.Header)
		}
	})
}

func anyrouterAnthropicCfg() *model.Config {
	return &model.Config{Name: "anyrouter-claude", URLs: model.ChannelURLs{{URL: "https://anyrouter.top"}}}
}

func TestNormalizeAnyrouterAdaptiveThinking(t *testing.T) {
	t.Parallel()

	decode := func(body []byte) map[string]any {
		var obj map[string]any
		if err := json.Unmarshal(body, &obj); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return obj
	}
	thinkingType := func(obj map[string]any) string {
		tm, _ := obj["thinking"].(map[string]any)
		if tm == nil {
			return ""
		}
		s, _ := tm["type"].(string)
		return s
	}
	outputEffort := func(obj map[string]any) string {
		oc, _ := obj["output_config"].(map[string]any)
		if oc == nil {
			return ""
		}
		s, _ := oc["effort"].(string)
		return s
	}

	t.Run("anyrouter without thinking → inject adaptive", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-4-8","messages":[]}`)
		got := decode(normalizeAnyrouterAdaptiveThinking(anyrouterAnthropicCfg(), string(protocol.Anthropic), "/v1/messages", body))
		if thinkingType(got) != "adaptive" {
			t.Fatalf("thinking.type want adaptive, got %q", thinkingType(got))
		}
		if outputEffort(got) != "high" {
			t.Fatalf("output_config.effort want high, got %q", outputEffort(got))
		}
	})

	t.Run("anyrouter thinking.type=enabled → patch to adaptive + output_config.effort", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-4-8","thinking":{"type":"enabled","budget_tokens":4096}}`)
		got := decode(normalizeAnyrouterAdaptiveThinking(anyrouterAnthropicCfg(), string(protocol.Anthropic), "/v1/messages", body))
		if thinkingType(got) != "adaptive" {
			t.Fatalf("thinking.type want adaptive, got %q", thinkingType(got))
		}
		if outputEffort(got) != "medium" {
			t.Fatalf("output_config.effort want medium, got %q", outputEffort(got))
		}
	})

	t.Run("budget_tokens=16384 → high effort", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-4-8","thinking":{"type":"enabled","budget_tokens":16384}}`)
		got := decode(normalizeAnyrouterAdaptiveThinking(anyrouterAnthropicCfg(), string(protocol.Anthropic), "/v1/messages", body))
		if outputEffort(got) != "high" {
			t.Fatalf("want high, got %q", outputEffort(got))
		}
	})

	t.Run("missing budget_tokens → high effort", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-4-8","thinking":{"type":"enabled"}}`)
		got := decode(normalizeAnyrouterAdaptiveThinking(anyrouterAnthropicCfg(), string(protocol.Anthropic), "/v1/messages", body))
		if outputEffort(got) != "high" {
			t.Fatalf("want high, got %q", outputEffort(got))
		}
	})

	t.Run("thinking.type=adaptive → unchanged", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-4-8","thinking":{"type":"adaptive"}}`)
		got := decode(normalizeAnyrouterAdaptiveThinking(anyrouterAnthropicCfg(), string(protocol.Anthropic), "/v1/messages", body))
		if thinkingType(got) != "adaptive" {
			t.Fatalf("want adaptive unchanged, got %q", thinkingType(got))
		}
		if outputEffort(got) != "" {
			t.Fatalf("output_config should not be added when already adaptive, got %q", outputEffort(got))
		}
	})

	t.Run("anyrouter URL is enough even when channel name does not contain anyrouter", func(t *testing.T) {
		cfg := &model.Config{Name: "regular-channel", URLs: model.ChannelURLs{{URL: "https://anyrouter.top"}}}
		body := []byte(`{"model":"claude-opus-4-8","thinking":{"type":"enabled","budget_tokens":1024}}`)
		got := decode(normalizeAnyrouterAdaptiveThinking(cfg, string(protocol.Anthropic), "/v1/messages", body))
		if thinkingType(got) != "adaptive" {
			t.Fatalf("thinking.type want adaptive, got %q", thinkingType(got))
		}
		if outputEffort(got) != "low" {
			t.Fatalf("output_config.effort want low, got %q", outputEffort(got))
		}
	})

	t.Run("regular anthropic channel → no fallback normalization", func(t *testing.T) {
		cfg := &model.Config{Name: "regular-channel", URLs: model.ChannelURLs{{URL: "https://api.anthropic.com"}}}
		body := []byte(`{"model":"claude-opus-4-8","thinking":{"type":"enabled","budget_tokens":1024}}`)
		got := decode(normalizeAnyrouterAdaptiveThinking(cfg, string(protocol.Anthropic), "/v1/messages", body))
		if thinkingType(got) != "enabled" {
			t.Fatalf("regular anthropic channel should keep existing thinking.type, got %q", thinkingType(got))
		}
	})

	t.Run("non-anthropic channel → no injection", func(t *testing.T) {
		cfg := &model.Config{Name: "anyrouter"}
		body := []byte(`{"model":"gpt-4o","messages":[]}`)
		got := decode(normalizeAnyrouterAdaptiveThinking(cfg, string(protocol.OpenAI), "/v1/messages", body))
		if thinkingType(got) != "" {
			t.Fatalf("non-anthropic should not inject thinking, got %q", thinkingType(got))
		}
	})
}

func TestInjectAnyrouterClaudeCodeFallbackTools(t *testing.T) {
	t.Parallel()

	cfg := anyrouterAnthropicCfg()
	nativeHeaders := http.Header{
		"User-Agent":     {"claude-cli/" + anthropicCLIVersion + " (external, cli)"},
		"X-App":          {"cli"},
		"Anthropic-Beta": {"claude-code-20250219"},
	}
	nativeCallerBody := []byte(`{"metadata":{"user_id":"{\"device_id\":\"device\",\"session_id\":\"session\"}"}}`)
	toolNames := func(body []byte) []string {
		tools := gjson.GetBytes(body, "tools")
		if !tools.IsArray() {
			return nil
		}
		names := make([]string, 0, jsonMemberCount(tools))
		tools.ForEach(func(_, tool gjson.Result) bool {
			names = append(names, tool.Get("name").String())
			return true
		})
		return names
	}

	tests := []struct {
		name    string
		body    string
		headers http.Header
		cfg     *model.Config
		proto   protocol.Protocol
		path    string
		want    []string
	}{
		{
			name: "empty tools",
			body: `{"model":"claude-fable-5-1","tools":[]}`,
			want: []string{"Edit", "Read", "Write"},
		},
		{
			name: "missing tools",
			body: `{"model":"claude-fable-5-1"}`,
			want: []string{"Edit", "Read", "Write"},
		},
		{
			name: "existing tools preserved",
			body: `{"model":"claude-fable-5-1","tools":[{"name":"custom"}]}`,
			want: []string{"custom"},
		},
		{
			name: "null tools preserved",
			body: `{"model":"claude-fable-5-1","tools":null}`,
			want: nil,
		},
		{
			name:    "non-native headers unchanged",
			body:    `{"model":"claude-fable-5-1","tools":[]}`,
			headers: http.Header{"User-Agent": {"curl/8.0"}},
			want:    []string{},
		},
		{
			name: "regular channel unchanged",
			body: `{"model":"claude-fable-5-1","tools":[]}`,
			cfg:  &model.Config{Name: "regular", URLs: model.ChannelURLs{{URL: "https://example.com"}}},
			want: []string{},
		},
		{
			name:  "non-anthropic unchanged",
			body:  `{"model":"claude-fable-5-1","tools":[]}`,
			proto: protocol.OpenAI,
			want:  []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			headers := tt.headers
			if headers == nil {
				headers = nativeHeaders
			}
			testCfg := tt.cfg
			if testCfg == nil {
				testCfg = cfg
			}
			proto := tt.proto
			if proto == "" {
				proto = protocol.Anthropic
			}
			path := tt.path
			if path == "" {
				path = "/v1/messages"
			}
			got := injectAnyrouterClaudeCodeFallbackTools(testCfg, proto, path, headers, nativeCallerBody, []byte(tt.body))
			if names := toolNames(got); !slices.Equal(names, tt.want) {
				t.Fatalf("tool names = %v, want %v; body = %s", names, tt.want, got)
			}
		})
	}

	first := injectAnyrouterClaudeCodeFallbackTools(cfg, protocol.Anthropic, "/v1/messages", nativeHeaders, nativeCallerBody, []byte(`{"model":"claude-fable-5-1","tools":[]}`))
	tools := gjson.GetBytes(first, "tools")
	expectedRequired := map[string][]string{
		"Edit":  {"file_path", "old_string", "new_string"},
		"Read":  {"file_path"},
		"Write": {"file_path", "content"},
	}
	for _, tool := range tools.Array() {
		name := tool.Get("name").String()
		if tool.Get("input_schema.type").String() != "object" {
			t.Fatalf("%s input_schema.type = %q, want object", name, tool.Get("input_schema.type").String())
		}
		required := make([]string, 0, jsonMemberCount(tool.Get("input_schema.required")))
		tool.Get("input_schema.required").ForEach(func(_, value gjson.Result) bool {
			required = append(required, value.String())
			return true
		})
		if !slices.Equal(required, expectedRequired[name]) {
			t.Fatalf("%s required = %v, want %v", name, required, expectedRequired[name])
		}
	}
	second := injectAnyrouterClaudeCodeFallbackTools(cfg, protocol.Anthropic, "/v1/messages", nativeHeaders, nativeCallerBody, first)
	if string(second) != string(first) {
		t.Fatalf("fallback injection is not idempotent:\nfirst:  %s\nsecond: %s", first, second)
	}
}
