package app

import (
	"net/http"
	"strings"
	"testing"

	"ccLoad/internal/protocol"

	"github.com/tidwall/gjson"
)

func TestSanitizeAnthropicEmptyTextBlocksDropsToolUsePlaceholders(t *testing.T) {
	t.Parallel()
	in := []byte(`{"model":"claude-opus-5","max_tokens":64000,"output_config":{"effort":"xhigh"},"messages":[{"role":"user","content":[{"type":"text","text":"run it"}]},{"role":"assistant","content":[{"type":"text","text":""},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":""},{"type":"text","text":"ok"}]}]}],"thinking":{"type":"adaptive"}}`)
	out := sanitizeAnthropicEmptyTextBlocks(in)
	if gjson.GetBytes(out, "messages.1.content.#").Int() != 1 {
		t.Fatalf("assistant content = %s", gjson.GetBytes(out, "messages.1.content").Raw)
	}
	if gjson.GetBytes(out, "messages.1.content.0.type").String() != "tool_use" {
		t.Fatalf("expected tool_use to remain, got %s", gjson.GetBytes(out, "messages.1.content").Raw)
	}
	if gjson.GetBytes(out, "messages.2.content.0.content.#").Int() != 1 || gjson.GetBytes(out, "messages.2.content.0.content.0.text").String() != "ok" {
		t.Fatalf("tool_result = %s", gjson.GetBytes(out, "messages.2.content").Raw)
	}
	if gjson.GetBytes(out, "output_config.effort").String() != "xhigh" || gjson.GetBytes(out, "thinking.type").String() != "adaptive" {
		t.Fatal("non-message fields must stay")
	}
}

func TestSanitizeAnthropicEmptyTextBlocksNoopsWhenClean(t *testing.T) {
	t.Parallel()
	in := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral"}}]}]}`)
	out := sanitizeAnthropicEmptyTextBlocks(in)
	if string(out) != string(in) {
		t.Fatalf("clean body rewritten:\n%s\n%s", in, out)
	}
}

func TestSanitizeAnthropicEmptyTextBlocksKeepsThinkingAndNonEmptyText(t *testing.T) {
	t.Parallel()
	in := []byte(`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"plan"},{"type":"text","text":"  "},{"type":"text","text":"done"}]}]}`)
	out := sanitizeAnthropicEmptyTextBlocks(in)
	if gjson.GetBytes(out, "messages.0.content.#").Int() != 2 {
		t.Fatalf("content = %s", gjson.GetBytes(out, "messages.0.content").Raw)
	}
	if gjson.GetBytes(out, "messages.0.content.0.type").String() != "thinking" {
		t.Fatal("thinking block dropped")
	}
	if gjson.GetBytes(out, "messages.0.content.1.text").String() != "done" {
		t.Fatal("non-empty text dropped")
	}
}

func TestSanitizeAnthropicEmptyTextBlocksDecodesEscapedWhitespace(t *testing.T) {
	t.Parallel()
	in := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"\n\u00a0\t"},{"type":"text","text":"\n\tdone"},{"type":"text","text":"　"},{"type":"text","text":"\"text\":\"\""}]}]}`)
	content := gjson.GetBytes(sanitizeAnthropicEmptyTextBlocks(in), "messages.0.content")
	if content.Get("#").Int() != 2 || content.Get("0.text").String() != "\n\tdone" || content.Get("1.text").String() != `"text":""` {
		t.Fatalf("content = %s", content.Raw)
	}
}

func TestSanitizeAnthropicEmptyTextBlocksDoesNotEmptyAMessage(t *testing.T) {
	t.Parallel()
	in := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":""}]},{"role":"assistant","content":[{"type":"text","text":"ok"}]}]}`)
	out := sanitizeAnthropicEmptyTextBlocks(in)
	if gjson.GetBytes(out, "messages.#").Int() != 2 {
		t.Fatalf("message count changed: %s", out)
	}
	if gjson.GetBytes(out, "messages.0.content.0.text").String() != "" {
		t.Fatal("sole empty user text should stay rather than become []")
	}
}

func TestSanitizeAnthropicEmptyTextBlocksDropsEmptiedAssistantTurns(t *testing.T) {
	t.Parallel()
	in := []byte(`{"messages":[{"role":"user","content":"Say hello."},{"role":"assistant","content":[{"type":"text","text":""}]},{"role":"user","content":"Try again."},{"role":"assistant","content":[{"type":"text","text":" "},{"type":"text","text":""}]},{"role":"user","content":[{"type":"text","text":"x"},{"type":"text","text":""}]}]}`)
	out := sanitizeAnthropicEmptyTextBlocks(in)
	messages := gjson.GetBytes(out, "messages").Array()
	if len(messages) != 3 {
		t.Fatalf("want emptied assistant turns removed, got %s", gjson.GetBytes(out, "messages").Raw)
	}
	for i, want := range []string{"Say hello.", "Try again."} {
		if got := messages[i].Get("content").String(); messages[i].Get("role").String() != "user" || got != want {
			t.Fatalf("messages.%d = %s", i, messages[i].Raw)
		}
	}
	if last := messages[2].Get("content"); last.Get("#").Int() != 1 || last.Get("0.text").String() != "x" {
		t.Fatalf("trailing user content = %s", last.Raw)
	}
}

func TestNativeClaudeCodeFinalizeStripsEmptyTextOnly(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"claude-opus-5","max_tokens":64000,"temperature":0.7,"messages":[{"role":"assistant","content":[{"type":"text","text":""},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"pwd"}}]}],"system":[{"type":"text","text":"keep me"}],"metadata":{"user_id":"{\"device_id\":\"device\",\"session_id\":\"session\"}"}}`)
	out, err := finalizeAnthropicClaudeCodeMessagesBody(body, anthropicGoldenConfig(t, anthropicGoldenCase{oauth: true}), "", anthropicGoldenNativeHeaders(), anthropicOfficialTestURL)
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(out, "messages.0.content.#").Int() != 1 || gjson.GetBytes(out, "messages.0.content.0.name").String() != "Bash" {
		t.Fatalf("native empty text not stripped: %s", out)
	}
	if gjson.GetBytes(out, "temperature").Float() != 0.7 {
		t.Fatal("native sampling must not be rewritten")
	}
	if gjson.GetBytes(out, "system.0.text").String() != "keep me" {
		t.Fatal("native system rewritten")
	}
	if !strings.Contains(string(out), `"name":"Bash"`) {
		t.Fatal("tool_use lost")
	}
}

func TestNativeClaudeCodeFinalizeLeavesCleanBodyBytes(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"claude-opus-5","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}],"metadata":{"user_id":"{\"device_id\":\"device\",\"session_id\":\"session\"}"}}`)
	out, err := finalizeAnthropicClaudeCodeMessagesBody(body, anthropicGoldenConfig(t, anthropicGoldenCase{oauth: true}), "", anthropicGoldenNativeHeaders(), anthropicOfficialTestURL)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != string(body) {
		t.Fatalf("clean native body changed:\n%s\n%s", body, out)
	}
}

/**
 * @brief 验证原生 Claude Code 请求会清除非法断点与越界的全局作用域。
 * @param t 测试上下文。
 */
func TestNativeClaudeCodeFinalizeDropsRejectedCacheControls(t *testing.T) {
	t.Parallel()
	const identity = `"metadata":{"user_id":"{\"device_id\":\"device\",\"session_id\":\"session\"}"}`
	cache := `{"type":"ephemeral"}`
	cfg := anthropicGoldenConfig(t, anthropicGoldenCase{oauth: true})

	t.Run("global scope ends at the first local breakpoint", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-5","max_tokens":64,` + identity + `,
			"cache_control":{"type":"ephemeral","scope":"global"},
			"tools":[{"name":"read","cache_control":{"type":"ephemeral","scope":"global"}}],
			"system":[{"type":"text","text":"local","cache_control":{"type":"ephemeral"}}],
			"messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral","ttl":"5m","scope":"global"}}]}]}`)
		out, err := finalizeAnthropicClaudeCodeMessagesBody(body, cfg, "", anthropicGoldenNativeHeaders(), anthropicOfficialTestURL)
		if err != nil {
			t.Fatal(err)
		}
		root := gjson.ParseBytes(out)
		if root.Get("tools.0.cache_control.scope").Str != "global" ||
			root.Get("messages.0.content.0.cache_control.scope").Exists() || root.Get("cache_control.scope").Exists() ||
			root.Get("messages.0.content.0.cache_control.ttl").Str != "5m" || root.Get("cache_control.type").Str != "ephemeral" {
			t.Fatalf("unexpected cache scopes: %s", out)
		}
	})

	t.Run("deferred tools and thinking blocks", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-5","max_tokens":64,` + identity + `,"tools":[` +
			`{"name":"deferred","defer_loading":true,"cache_control":` + cache + `},` +
			`{"name":"custom_deferred","custom":{"defer_loading":true},"cache_control":` + cache + `},` +
			`{"name":"string_flag","defer_loading":"true","cache_control":` + cache + `}],` +
			`"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[` +
			`{"type":"thinking","thinking":"plan","signature":"sig","cache_control":` + cache + `},` +
			`{"type":"redacted_thinking","data":"opaque","cache_control":` + cache + `},` +
			`{"type":"text","text":"done","cache_control":` + cache + `}]}]}`)
		out, err := finalizeAnthropicClaudeCodeMessagesBody(body, cfg, "", anthropicGoldenNativeHeaders(), anthropicOfficialTestURL)
		if err != nil {
			t.Fatal(err)
		}
		for path, want := range map[string]bool{
			"tools.0.cache_control":              false,
			"tools.1.cache_control":              false,
			"tools.2.cache_control":              true,
			"messages.1.content.0.cache_control": false,
			"messages.1.content.1.cache_control": false,
			"messages.1.content.2.cache_control": true,
		} {
			if got := gjson.GetBytes(out, path).Exists(); got != want {
				t.Fatalf("%s exists=%v, want %v: %s", path, got, want, out)
			}
		}
	})

	t.Run("more than four breakpoints", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-5","max_tokens":64,` + identity + `,` +
			`"system":[{"type":"text","text":"a","cache_control":` + cache + `},{"type":"text","text":"b","cache_control":` + cache + `}],` +
			`"messages":[{"role":"user","content":[{"type":"text","text":"1","cache_control":` + cache + `}]},` +
			`{"role":"assistant","content":[{"type":"text","text":"2","cache_control":` + cache + `}]},` +
			`{"role":"user","content":[{"type":"text","text":"3","cache_control":` + cache + `}]}]}`)
		out, err := finalizeAnthropicClaudeCodeMessagesBody(body, cfg, "", anthropicGoldenNativeHeaders(), anthropicOfficialTestURL)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(anthropicCacheBlocks(out)); got != anthropicMaxCacheControls {
			t.Fatalf("breakpoints=%d, want %d: %s", got, anthropicMaxCacheControls, out)
		}
		if !gjson.GetBytes(out, "messages.2.content.0.cache_control").Exists() {
			t.Fatalf("latest message breakpoint dropped: %s", out)
		}
	})

	t.Run("count_tokens", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-5",` +
			`"tools":[{"name":"deferred","defer_loading":true,"cache_control":` + cache + `}],` +
			`"system":[{"type":"text","text":"a","cache_control":` + cache + `},{"type":"text","text":"b","cache_control":` + cache + `}],` +
			`"messages":[{"role":"user","content":[{"type":"text","text":"1","cache_control":` + cache + `}]},` +
			`{"role":"assistant","content":[{"type":"text","text":"2","cache_control":` + cache + `}]},` +
			`{"role":"user","content":[{"type":"text","text":"3","cache_control":` + cache + `}]}]}`)
		out, err := finalizeAnthropicCountTokensBody(body, cfg, anthropicOfficialTestURL, true)
		if err != nil {
			t.Fatal(err)
		}
		if gjson.GetBytes(out, "tools.0.cache_control").Exists() {
			t.Fatalf("deferred tool breakpoint kept: %s", out)
		}
		if got := len(anthropicCacheBlocks(out)); got != anthropicMaxCacheControls {
			t.Fatalf("breakpoints=%d, want %d: %s", got, anthropicMaxCacheControls, out)
		}
	})

	t.Run("tool input is user data", func(t *testing.T) {
		const input = `{"cache_control":1,"content":[{"cache_control":2},{"cache_control":3},{"cache_control":4},{"cache_control":5}]}`
		body := []byte(`{"model":"claude-opus-5","max_tokens":64,` + identity + `,` +
			`"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":` + cache + `}]},` +
			`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Edit","input":` + input + `}]},` +
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}]}`)
		out, err := finalizeAnthropicClaudeCodeMessagesBody(body, cfg, "", anthropicGoldenNativeHeaders(), anthropicOfficialTestURL)
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != string(body) {
			t.Fatalf("tool input counted as breakpoints:\n%s\n%s", body, out)
		}
	})

	t.Run("valid breakpoints keep bytes", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-5","max_tokens":64,` + identity + `,` +
			`"tools":[{"name":"Bash","input_schema":{"type":"object"},"cache_control":` + cache + `}],` +
			`"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`)
		out, err := finalizeAnthropicClaudeCodeMessagesBody(body, cfg, "", anthropicGoldenNativeHeaders(), anthropicOfficialTestURL)
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != string(body) {
			t.Fatalf("valid native breakpoints rewritten:\n%s\n%s", body, out)
		}
	})
}

// 滚动缓存断点不能落在空白 text 块上：Anthropic 拒收这种 cache_control，出站清理又会把块
// 连同断点一起删掉。断点要落到最后一个非空白块，整条消息都空白时退到更早的消息。
func TestAnthropicCloakRollingCacheSkipsBlankTextBlocks(t *testing.T) {
	t.Parallel()
	cfg := anthropicGoldenConfig(t, anthropicGoldenCase{oauth: true})
	tests := []struct {
		name     string
		lastTurn string
		want     string
		absent   string
	}{
		{
			name:     "trailing blank block",
			lastTurn: `[{"type":"text","text":"second"},{"type":"text","text":"  "}]`,
			want:     "messages.2.content.0.cache_control",
		},
		{
			name:     "blank-only turn",
			lastTurn: `[{"type":"text","text":" "}]`,
			want:     "messages.1.content.0.cache_control",
			absent:   "messages.2.content.0.cache_control",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			body := []byte(`{"model":"claude-opus-4-6","messages":[{"role":"user","content":"first"},` +
				`{"role":"assistant","content":"answer"},{"role":"user","content":` + test.lastTurn + `}]}`)
			out, err := finalizeAnthropicClaudeCodeMessagesBody(body, cfg, "", nil, anthropicOfficialTestURL)
			if err != nil {
				t.Fatal(err)
			}
			if got := gjson.GetBytes(out, test.want+".type").String(); got != "ephemeral" {
				t.Fatalf("%s.type = %q, want ephemeral: %s", test.want, got, out)
			}
			if test.absent != "" && gjson.GetBytes(out, test.absent).Exists() {
				t.Fatalf("breakpoint landed on a blank text block: %s", out)
			}
		})
	}
}

/**
 * @brief 仅对上游明确拒绝的空 system 消息生成修复请求，保留其他消息与请求参数。
 * @param t 测试上下文。
 */
func TestAnthropicRetryBodyFor400EmptySystemMessage(t *testing.T) {
	t.Parallel()
	const emptySystem = `{"role":"system","content":[],"output_config":{}}`
	const errorMessage = "messages.1: system content must contain at least one block"
	for _, tc := range []struct {
		name      string            ///< 场景名称。
		message   string            ///< 上游错误定位与原因。
		rejected  string            ///< 报错索引对应的消息。
		errorType string            ///< 上游错误类型。
		status    int               ///< 上游 HTTP 状态。
		committed bool              ///< 响应是否已向客户端提交。
		upstream  protocol.Protocol ///< 出站协议。
		wantRetry bool              ///< 是否允许生成修复请求。
	}{
		{name: "empty system", message: errorMessage, rejected: emptySystem, wantRetry: true},
		{name: "nonempty system", message: errorMessage, rejected: `{"role":"system","content":[{"type":"text","text":"keep"}]}`},
		{name: "empty user", message: errorMessage, rejected: `{"role":"user","content":[]}`},
		{name: "null content", message: errorMessage, rejected: `{"role":"system","content":null}`},
		{name: "empty string", message: errorMessage, rejected: `{"role":"system","content":""}`},
		{name: "missing content", message: errorMessage, rejected: `{"role":"system"}`},
		{name: "out of range", message: "messages.99: system content must contain at least one block", rejected: emptySystem},
		{name: "invalid path", message: "messages.1.content: system content must contain at least one block", rejected: emptySystem},
		{name: "other error", message: "messages.1: invalid content", rejected: emptySystem},
		{name: "wrong error type", message: errorMessage, rejected: emptySystem, errorType: "authentication_error"},
		{name: "wrong status", message: errorMessage, rejected: emptySystem, status: http.StatusTooManyRequests},
		{name: "committed", message: errorMessage, rejected: emptySystem, committed: true},
		{name: "other protocol", message: errorMessage, rejected: emptySystem, upstream: protocol.OpenAI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"claude-sonnet-4-6","system":[{"type":"text","text":"top-level"}],"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hello"},` + tc.rejected + `,{"role":"assistant","content":"ok"},{"role":"system","content":"keep system"},` + emptySystem + `]}`)
			if tc.status == 0 {
				tc.status = http.StatusBadRequest
			}
			if tc.errorType == "" {
				tc.errorType = "invalid_request_error"
			}
			if tc.upstream == "" {
				tc.upstream = protocol.Anthropic
			}
			res := &fwResult{Status: tc.status, ResponseCommitted: tc.committed, Body: []byte(`{"error":{"type":"` + tc.errorType + `","message":"` + tc.message + `"}}`)}
			got, strategy, ok := anthropicRetryBodyFor400(tc.upstream, nil, nil, protocol.TransformPlan{TranslatedBody: body}, res)
			if ok != tc.wantRetry {
				t.Fatalf("retry=%v want=%v strategy=%s body=%s", ok, tc.wantRetry, strategy, got)
			}
			if !ok {
				return
			}
			if strategy != "strip_anthropic_empty_system_message" {
				t.Fatalf("strategy=%s", strategy)
			}
			messages := gjson.GetBytes(got, "messages").Array()
			original := gjson.GetBytes(body, "messages").Array()
			if len(messages) != 4 {
				t.Fatalf("messages=%s", got)
			}
			for i, source := range []int{0, 2, 3, 4} {
				if messages[i].Raw != original[source].Raw {
					t.Fatalf("message %d changed: %s", i, got)
				}
			}
			for _, key := range []string{"model", "system", "thinking"} {
				if gjson.GetBytes(got, key).Raw != gjson.GetBytes(body, key).Raw {
					t.Fatalf("%s changed: %s", key, got)
				}
			}
		})
	}
}
