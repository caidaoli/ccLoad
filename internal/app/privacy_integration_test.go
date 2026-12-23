package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/privacy"
	"ccLoad/internal/protocol"
	"ccLoad/internal/storage"

	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

func privacyRequest(t *testing.T, env *proxyTestEnv, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer test-api-key")
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	env.engine.ServeHTTP(recorder, req)
	return recorder
}

/**
 * @brief 验证同一数据库重启后占位符不变，不同数据库的占位符不同
 * @param t 测试上下文
 */
func TestPrivacyPlaceholdersSurviveRestart(t *testing.T) {
	t.Parallel()
	policy, err := parsePrivacyPolicy(`{"enabled":true,"words":["private-project"]}`)
	if err != nil {
		t.Fatal(err)
	}
	const raw = "open private-project"
	mask := func(path string) string {
		t.Helper()
		store, err := storage.CreateSQLiteStore(path)
		if err != nil {
			t.Fatal(err)
		}
		server := newServer(NewConfigService(store), testLogBatchTimeout)
		session := server.privacyEngine.Session("caller", policy)
		masked, err := session.MaskText(raw)
		if err != nil || strings.Contains(masked, "private-project") || session.RestoreText(masked) != raw {
			t.Fatalf("mask = %q, %v", masked, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		return masked
	}
	path := filepath.Join(t.TempDir(), "ccload.db")
	first := mask(path)
	if restarted := mask(path); restarted != first {
		t.Fatalf("placeholder changed after restart: %q -> %q", first, restarted)
	}
	if other := mask(filepath.Join(t.TempDir(), "other.db")); other == first {
		t.Fatalf("independent databases share placeholder %q", other)
	}
}

/**
 * @brief 决策题名与协议字段重名时仍遮蔽指令，OpenAI 选项回映后按原值索引概率。
 * @param t 测试上下文。
 */
func TestPrivacySystemOneDecisionOptions(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		q := gjson.GetBytes(body, "questions.0")
		value := q.Get("choices.0.value").Str
		if value == "" || bytes.Contains(body, []byte("private-route")) || bytes.Contains(body, []byte("private-task")) {
			t.Errorf("decision request was not masked: %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"answers":[{"name":"effort","type":"choice","choice":%q,"probabilities":[{"value":%q,"probability":0.9},{"value":"public","probability":0.1}]}]}`, value, value)
	}))
	env := setupProxyTestEnvWithSettings(t, []testChannel{{
		name: "decision", models: "gpt-6-luna", authType: model.AuthTypeSystemOne,
	}}, map[int]string{0: upstream.URL}, map[string]string{privacySettingKey: `{"enabled":true,"words":["private-route","private-task"]}`})
	w := privacyRequest(t, env, "/v1/systemone", json.RawMessage(`{
		"model":"gpt-6-luna","state":"test",
		"questions":{"effort":{"type":"choice","instructions":{"task":"private-task"},"criteria":{"private-route":null,"public":"Other"}}}
	}`))
	answer := gjson.GetBytes(w.Body.Bytes(), "answers.effort")
	if w.Code != http.StatusOK || answer.Get("choice").Str != "private-route" || answer.Get("probabilities.private-route").Float() != 0.9 {
		t.Fatalf("decision status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestPrivacyProxyHTTPHotReloadAndProtocolConversion(t *testing.T) {
	t.Parallel()
	const secret = "sk-proj-abcdefghijklmnopqrstuvwxyz123456"
	received := make(chan []byte, 8)
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		content := gjson.GetBytes(body, "messages.0.content").String()
		received <- body
		if r.Header.Get("Authorization") != "Bearer sk-test-0" {
			t.Error("upstream authentication changed")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "chatcmpl-privacy", "object": "chat.completion", "model": "gpt-test", "choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}}, "usage": map[string]int{"prompt_tokens": 2, "completion_tokens": 3, "total_tokens": 5}})
	}))
	env := setupProxyTestEnv(t, []testChannel{{name: "privacy", upstreamProtocol: "openai", models: "gpt-test"}}, map[int]string{0: upstream.URL})
	for _, enabled := range []bool{false, true, false} {
		if w := batchUpdateSetting(t, env.server, privacySettingKey, fmt.Sprintf(`{"enabled":%t}`, enabled)); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		for _, client := range []string{"openai", "anthropic"} {
			path := "/v1/chat/completions"
			body := map[string]any{"model": "gpt-test", "messages": []any{map[string]any{"role": "user", "content": secret}}}
			if client == "anthropic" {
				path = "/v1/messages"
				body["max_tokens"] = 64
			} else {
				body["metadata"] = map[string]string{"type": "reasoning.encrypted", "note": secret}
			}
			response := privacyRequest(t, env, path, body)
			if response.Code != 200 {
				t.Fatalf("response %s: %d %s", client, response.Code, response.Body.String())
			}
			upstreamBody := <-received
			sent := gjson.GetBytes(upstreamBody, "messages.0.content").String()
			if (sent == secret) == enabled {
				t.Fatalf("enabled=%t sent=%q", enabled, sent)
			}
			if client == "openai" && gjson.GetBytes(upstreamBody, "metadata.note").String() != sent {
				t.Fatalf("enabled=%t metadata did not follow the active masking policy", enabled)
			}
			textPath := "choices.0.message.content"
			if client == "anthropic" {
				textPath = "content.0.text"
			}
			if got := gjson.GetBytes(response.Body.Bytes(), textPath).String(); got != secret {
				t.Fatalf("response content=%q want=%q: %s", got, secret, response.Body.String())
			}
		}
	}
}

/**
 * @brief 验证上游正文中的 URL 凭据和被域名规则盖住开头的令牌都会遮蔽。
 * @param t 测试上下文。
 */
func TestPrivacyProxyMasksURLCredentials(t *testing.T) {
	t.Parallel()
	const host = "redact-replay.test"
	const base = "https://" + host
	const opaque = "Z7Nm4bQ2V9dL6wH3K8xR5jC1M0fT4vY7qE2uW9nP6sA3gJ8cD5kB1hX0rL4zV7eQ"
	const short = "copperdraft46"
	const domainRule = `{"kind":"DOMAIN","regex":"redact-replay\\.test"}`
	const overlapRule = `{"kind":"LINK_TOKEN","regex":"\\btest/copperdraft46\\b"}`
	placeholder := regexp.MustCompile(`\{\{CCLOAD_[A-Z][A-Z0-9_]*_[a-f0-9]{16}\}\}`)
	for _, tc := range []struct {
		name, text, secret, primer, rules, want string
	}{
		{name: "path", text: base + "/" + opaque + "/file", secret: opaque, want: base + "/<secret>/file"},
		{name: "path in prose", text: "Open " + base + "/" + opaque + ".", secret: opaque, want: "Open " + base + "/<secret>."},
		{name: "query", text: base + "/download?sig=" + opaque + "&download=1&token=" + short + "#preview", secret: opaque + " " + short, want: base + "/download?sig=<secret>&download=1&token=<secret>#preview"},
		{name: "query in Markdown link", text: "[open](" + base + "/报告(v2)?sig=" + opaque + ")", secret: opaque, want: "[open](" + base + "/报告(v2)?sig=<secret>)"},
		{name: "encoded signature", text: base + "/download?sig=%2F9zAbc%2F12xQ%3D", secret: "%2F9zAbc%2F12xQ%3D", want: base + "/download?sig=<secret>"},
		{name: "domain", text: base + "/" + opaque, secret: opaque, rules: domainRule, want: "https://<domain>/<secret>"},
		{name: "custom overlap", text: base + "/" + short, secret: short, rules: domainRule + "," + overlapRule, want: "https://<domain>/<secret>"},
		{name: "known overlap", text: base + "/" + short, secret: short, primer: "token=test/" + short, rules: domainRule, want: "https://<domain>/<secret>"},
		{name: "ordinary links", text: base + "/release-notes?ref=abc123 " + base + "/commit/1234567890abcdef1234567890abcdef12345678 " + base + "/aB123e0F-e29b-41D4-a716-446655440000 " + base + "/Windows-Server-2022-Installation-Guide"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			received := make(chan string, 2)
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				content := gjson.GetBytes(body, "messages.0.content")
				received <- content.String()
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"id":"chat-replay","object":"chat.completion","model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":%s},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, content.Raw)
			}))
			env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "privacy-replay", upstreamProtocol: "openai", models: "gpt-test"}}, map[int]string{0: upstream.URL}, map[string]string{privacySettingKey: `{"enabled":true,"rules":[` + tc.rules + `]}`})
			send := func(text string) string {
				t.Helper()
				resp := privacyRequest(t, env, "/v1/chat/completions", map[string]any{
					"model": "gpt-test", "messages": []any{map[string]any{"role": "user", "content": text}},
				})
				if resp.Code != http.StatusOK {
					t.Fatalf("response: %d %s", resp.Code, resp.Body.String())
				}
				if got := gjson.GetBytes(resp.Body.Bytes(), "choices.0.message.content").String(); got != text {
					t.Errorf("restored content = %q, want %q", got, text)
				}
				select {
				case sent := <-received:
					return sent
				default:
					t.Fatal("no request received upstream")
					return ""
				}
			}
			if tc.primer != "" && strings.Contains(send(tc.primer), tc.secret) {
				t.Fatal("primer sent the credential in clear")
			}
			sent := send(tc.text)
			for secret := range strings.FieldsSeq(tc.secret) {
				if strings.Contains(sent, secret) {
					t.Errorf("upstream received credential in clear: %q", sent)
				}
			}
			want := tc.want
			if want == "" {
				want = tc.text
			}
			if got := placeholder.ReplaceAllStringFunc(sent, func(token string) string {
				if strings.HasPrefix(token, "{{CCLOAD_DOMAIN_") {
					return "<domain>"
				}
				return "<secret>"
			}); got != want {
				t.Errorf("upstream content shape = %q, want %q", got, want)
			}
		})
	}
}

/**
 * @brief 验证普通消息与非流式回复里的 data: 文本能完整遮蔽和还原。
 * @param t 测试上下文。
 */
func TestPrivacyProxyDataPrefixInPlainText(t *testing.T) {
	t.Parallel()
	const message = "data: private-chat-note"
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		content := gjson.GetBytes(body, "messages.0.content")
		if !strings.HasPrefix(content.Str, "data: {{CCLOAD_WORD_") || strings.Contains(content.Str, "private-chat-note") {
			t.Errorf("upstream chat content = %q, want masked data: text", content.Str)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"chat-data-prefix","object":"chat.completion","model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":%s},"finish_reason":"stop"}]}`, content.Raw)
	}))
	env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "privacy-data-text", models: "gpt-test"}}, map[int]string{0: upstream.URL}, map[string]string{privacySettingKey: `{"enabled":true,"words":["private-chat-note"]}`})
	response := privacyRequest(t, env, "/v1/chat/completions", map[string]any{
		"model": "gpt-test", "messages": []any{map[string]string{"role": "user", "content": message}},
	})
	if got := gjson.GetBytes(response.Body.Bytes(), "choices.0.message.content").Str; response.Code != http.StatusOK || got != message {
		t.Fatalf("status=%d content=%q, want %q: %s", response.Code, got, message, response.Body.String())
	}
}

/**
 * @brief 验证工具回传的 SSE 文本仍遮蔽，且可在流式回复中还原。
 * @param t 测试上下文。
 */
func TestPrivacyProxyDataPrefixInToolOutput(t *testing.T) {
	t.Parallel()
	const secret = "ghp_" + "DataPrefixTest1234567890ABCDEF01"
	const output = `data: {"result":"` + secret + `"}` + "\n\n"
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		content := gjson.GetBytes(body, "messages.2.content")
		payload, hasPrefix := strings.CutPrefix(content.Str, "data: ")
		if !hasPrefix || !gjson.Valid(payload) || !strings.HasPrefix(gjson.Get(payload, "result").Str, "{{CCLOAD_API_KEY_") || strings.Contains(content.Str, secret) {
			t.Errorf("upstream tool output = %q, want masked data: text", content.Str)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%s}}]}\n\n", content.Raw)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "privacy-data-tool", models: "gpt-test"}}, map[int]string{0: upstream.URL}, map[string]string{privacySettingKey: `{"enabled":true}`})
	response := privacyRequest(t, env, "/v1/chat/completions", map[string]any{
		"model": "gpt-test", "stream": true, "messages": []any{
			map[string]string{"role": "user", "content": "Read the log"},
			map[string]any{"role": "assistant", "tool_calls": []any{
				map[string]any{"id": "call_read", "type": "function", "function": map[string]string{"name": "read", "arguments": "{}"}},
			}},
			map[string]string{"role": "tool", "tool_call_id": "call_read", "content": output},
		},
	})
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var content strings.Builder
	for _, event := range privacyOutputTestEvents(t, response.Body.String()) {
		content.WriteString(event.Get("choices.0.delta.content").Str)
	}
	if got := content.String(); got != output {
		t.Fatalf("stream content = %q, want %q", got, output)
	}
}

/**
 * @brief 验证 HTTP 客户端重放已还原的思考时，新进程禁用脱敏也能恢复上游原文。
 * @param t 测试上下文。
 */
func TestPrivacyProxyReplaysSignedThinkingAfterRestartAndDisable(t *testing.T) {
	t.Parallel()
	const modelName, secret, signature = "claude-sonnet-4-6", "private-build-id", "cHJvdmlkZXItc2lnbmF0dXJl"
	received := make(chan []byte, 2)
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		received <- body
		w.Header().Set("Content-Type", "application/json")
		content := []any{map[string]any{"type": "text", "text": "ok"}}
		if !gjson.GetBytes(body, "messages.1").Exists() {
			masked := gjson.GetBytes(body, "messages.0.content").String()
			content = append([]any{map[string]any{"type": "thinking", "thinking": secret + " / " + masked, "signature": signature}}, content...)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "message", "id": "msg-private", "role": "assistant", "model": modelName, "content": content, "stop_reason": "end_turn", "usage": map[string]int{"input_tokens": 1, "output_tokens": 1}})
	}))
	channels := []testChannel{{name: "privacy-thinking", upstreamProtocol: "anthropic", models: modelName}}
	urls := map[int]string{0: upstream.URL}
	first := setupProxyTestEnvWithSettings(t, channels, urls, map[string]string{privacySettingKey: `{"enabled":true,"words":["private-build-id"]}`})
	request := map[string]any{
		"model": modelName, "max_tokens": 64,
		"messages": []any{map[string]any{"role": "user", "content": secret}},
		"metadata": map[string]any{"user_id": `{"device_id":"device","session_id":"session"}`},
		"system":   []any{map[string]any{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.220.abc; cc_entrypoint=cli;"}},
	}
	response := privacyRequest(t, first, "/v1/messages", request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	upstreamFirst := <-received
	token := gjson.GetBytes(upstreamFirst, "messages.0.content").String()
	if !strings.HasPrefix(token, "{{CCLOAD_") {
		t.Fatalf("first request was not masked: %s", upstreamFirst)
	}
	visible := gjson.GetBytes(response.Body.Bytes(), "content.0")
	if got := visible.Get("thinking").String(); got != secret+" / "+secret {
		t.Fatalf("client thinking=%q body=%s", got, response.Body.String())
	}

	restarted := setupProxyTestEnv(t, channels, urls)
	request["messages"] = []any{
		map[string]any{"role": "user", "content": "prior question"},
		map[string]any{"role": "assistant", "content": []json.RawMessage{json.RawMessage(visible.Raw)}},
		map[string]any{"role": "user", "content": secret},
	}
	request["system"] = []any{map[string]any{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.220.abc; cc_entrypoint=cli; cch=00000;"}}
	replayBody, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	replayBody, err = finalizeAnthropicCCH(replayBody)
	if err != nil {
		t.Fatal(err)
	}
	response = privacyRequest(t, restarted, "/v1/messages", json.RawMessage(replayBody))
	if response.Code != http.StatusOK {
		t.Fatalf("replay status=%d body=%s", response.Code, response.Body.String())
	}
	upstreamReplay := <-received
	thinking := gjson.GetBytes(upstreamReplay, "messages.1.content.0")
	if thinking.Get("thinking").String() != secret+" / "+token || thinking.Get("signature").String() != signature {
		t.Fatalf("upstream thinking changed during replay: %s", thinking.Raw)
	}
	if got := gjson.GetBytes(upstreamReplay, "messages.2.content").String(); got != secret {
		t.Fatalf("new text was masked with privacy disabled: %q", got)
	}
	resigned, err := finalizeAnthropicCCH(upstreamReplay)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(upstreamReplay, resigned) {
		t.Fatal("upstream CCH does not cover the restored replay")
	}
}

/**
 * @brief 验证非流式 Gemini 思考跨两个签名 part 时展示完整、回放边界精确
 * @param t 测试上下文
 */
func TestPrivacyProxyGeminiSignedParts(t *testing.T) {
	t.Parallel()
	const secret = "private-build-id"
	const modelName = "gemini-3-flash"
	received := make(chan []byte, 2)
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		received <- body
		w.Header().Set("Content-Type", "application/json")
		parts := []map[string]any{{"text": "ok"}}
		if !gjson.GetBytes(body, "contents.1").Exists() {
			token := gjson.GetBytes(body, "contents.0.parts.0.text").String()
			if len(token) < 8 {
				t.Errorf("missing input token: %q", token)
				return
			}
			parts = []map[string]any{
				{"text": token[:7], "thought": true, "thoughtSignature": "YQ=="},
				{"text": token[7:], "thought": true, "thoughtSignature": "Yg=="},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"candidates": []any{map[string]any{
			"content": map[string]any{"role": "model", "parts": parts}, "finishReason": "STOP",
		}}})
	}))
	env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "thoughts", upstreamProtocol: "gemini", models: modelName}},
		map[int]string{0: upstream.URL}, map[string]string{privacySettingKey: `{"enabled":true,"words":["private-build-id"]}`})
	path := "/v1beta/models/" + modelName + ":generateContent"
	user := map[string]any{"role": "user", "parts": []any{map[string]string{"text": secret}}}
	response := privacyRequest(t, env, path, map[string]any{"contents": []any{user}})
	if response.Code != http.StatusOK {
		t.Fatal(response.Code, response.Body.String())
	}
	token := gjson.GetBytes(<-received, "contents.0.parts.0.text").String()
	if !strings.HasPrefix(token, "{{CCLOAD_") {
		t.Fatalf("request was not masked: %q", token)
	}
	var modelReply struct {
		Role  string `json:"role"`
		Parts []struct {
			Text      string `json:"text,omitempty"`
			Thought   bool   `json:"thought"`
			Signature []byte `json:"thoughtSignature"`
		} `json:"parts"`
	}
	if err := json.Unmarshal([]byte(gjson.GetBytes(response.Body.Bytes(), "candidates.0.content").Raw), &modelReply); err != nil {
		t.Fatal(err)
	}
	if len(modelReply.Parts) != 2 || modelReply.Parts[0].Text+modelReply.Parts[1].Text != secret {
		t.Fatalf("displayed thought = %+v", modelReply)
	}
	response = privacyRequest(t, env, path, map[string]any{"contents": []any{user, modelReply, user}})
	if response.Code != http.StatusOK {
		t.Fatal(response.Code, response.Body.String())
	}
	parts := gjson.GetBytes(<-received, "contents.1.parts").Array()
	if len(parts) != 2 || parts[0].Get("text").String() != token[:7] || parts[1].Get("text").String() != token[7:] ||
		parts[0].Get("thoughtSignature").String() != "YQ==" || parts[1].Get("thoughtSignature").String() != "Yg==" {
		t.Fatalf("replayed signed parts = %v", parts)
	}
}

func TestPrivacyProxySSESplitPlaceholder(t *testing.T) {
	t.Parallel()
	const secret = "private\\project\"name"
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		masked := gjson.GetBytes(body, "messages.0.content").String()
		if masked == secret {
			t.Error("unmasked request reached upstream")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, delta := range []string{masked[:7], masked[7:]} {
			data, _ := json.Marshal(map[string]any{"id": "chatcmpl-private", "object": "chat.completion.chunk", "model": "gpt-test", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": delta}}}})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
			w.(http.Flusher).Flush()
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":3,\"total_tokens\":5}}\n\ndata: [DONE]\n\n")
	}))
	policy, _ := json.Marshal(map[string]any{"enabled": true, "words": []string{secret}})
	env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "privacy-stream", models: "gpt-test"}}, map[int]string{0: upstream.URL}, map[string]string{privacySettingKey: string(policy)})
	response := privacyRequest(t, env, "/v1/chat/completions", map[string]any{"model": "gpt-test", "stream": true, "messages": []any{map[string]any{"role": "user", "content": secret}}})
	if response.Code != 200 {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var text strings.Builder
	var total int64
	done := false
	for line := range strings.SplitSeq(response.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			done = true
			continue
		}
		if !json.Valid([]byte(data)) {
			t.Fatalf("invalid event: %q", data)
		}
		text.WriteString(gjson.Get(data, "choices.0.delta.content").String())
		if n := gjson.Get(data, "usage.total_tokens").Int(); n > 0 {
			total = n
		}
	}
	if text.String() != secret || !done || total != 5 {
		t.Fatalf("text=%q done=%t usage=%d", text.String(), done, total)
	}
}

func TestPrivacyProxyResponsesWebsocket(t *testing.T) {
	t.Parallel()
	const secret = "sk-proj-abcdefghijklmnopqrstuvwxyz123456"
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprint(native), func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body []byte
				var conn *websocket.Conn
				if native {
					var err error
					conn, err = (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer func() { _ = conn.Close() }()
					_, body, err = conn.ReadMessage()
					if err != nil {
						t.Error(err)
						return
					}
				} else {
					body, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
				}
				masked := gjson.GetBytes(body, "input.0.content.0.text").String()
				if masked == "" {
					masked = gjson.GetBytes(body, "input").String()
				}
				if strings.Contains(string(body), secret) || !strings.Contains(masked, "{{CCLOAD_") {
					t.Errorf("unexpected upstream body: %s", body)
				}
				events := []map[string]any{
					{"type": "response.output_text.delta", "item_id": "msg-private", "output_index": 0, "content_index": 0, "delta": masked[:min(9, len(masked))]},
					{"type": "response.output_text.delta", "item_id": "msg-private", "output_index": 0, "content_index": 0, "delta": masked[min(9, len(masked)):]},
					{"type": "response.completed", "response": map[string]any{"id": "resp-private", "status": "completed", "output": []any{map[string]any{"id": "msg-private", "type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": masked}}}}, "usage": map[string]int{"input_tokens": 2, "output_tokens": 3, "total_tokens": 5}}},
				}
				for _, event := range events {
					if native {
						if err := conn.WriteJSON(event); err != nil {
							t.Error(err)
							return
						}
					} else {
						data, _ := json.Marshal(event)
						_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
					}
				}
				if native {
					_, _, _ = conn.ReadMessage()
				}
			})
			var upstreamURL string
			if native {
				upstream := httptest.NewServer(handler)
				t.Cleanup(upstream.Close)
				upstreamURL = upstream.URL
			} else {
				upstreamURL = newTestHTTPServer(t, handler).URL
			}
			env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "privacy-ws", upstreamProtocol: "codex", websockets: native, models: "gpt-test", authType: model.AuthTypeCodexOAuth, oauthCredential: codexProxyTestCredential(t, "at-private", "rt-private", "account-private")}}, map[int]string{0: upstreamURL}, map[string]string{privacySettingKey: `{"enabled":true,"words":["unused-blocked-word"],"block_kinds":["WORD"]}`})
			conn := dialResponsesWebsocket(t, env.engine)
			if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "gpt-test", "input": secret}); err != nil {
				t.Fatal(err)
			}
			var text strings.Builder
			for {
				_, payload, err := conn.ReadMessage()
				if err != nil {
					t.Fatal(err)
				}
				switch gjson.GetBytes(payload, "type").String() {
				case "response.output_text.delta":
					text.WriteString(gjson.GetBytes(payload, "delta").String())
				case "response.completed":
					if text.String() != secret || gjson.GetBytes(payload, "response.output.0.content.0.text").String() != secret {
						t.Fatalf("unrestored reply: %q %s", text.String(), payload)
					}
					return
				case "error", "response.failed":
					t.Fatalf("unexpected failure: %s", payload)
				}
			}
		})
	}
}

func TestPrivacyProxyChannelRulesAndDisableRestore(t *testing.T) {
	t.Parallel()
	const secret = "sk-proj-channelrule1234567890abcdefgh"
	var remembered string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent := gjson.GetBytes(body, "messages.0.content").String()
		if remembered == "" {
			if sent == secret || !strings.Contains(sent, "{{CCLOAD_") {
				t.Errorf("channel rule bypassed masking: %s", body)
			}
			remembered = sent
		} else if sent != secret {
			t.Errorf("disabled masking still changed new request: %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "chatcmpl-history", "model": "gpt-test", "choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": remembered}, "finish_reason": "stop"}}})
	}))
	rules := &model.CustomRequestRules{Body: []model.CustomBodyRule{{Action: model.RuleActionOverride, Path: "messages.0.content", Value: json.RawMessage(fmt.Sprintf("%q", secret))}}}
	env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "privacy-rules", models: "gpt-test", customRequestRules: rules}}, map[int]string{0: upstream.URL}, map[string]string{privacySettingKey: `{"enabled":true}`})
	for _, enabled := range []bool{true, false} {
		if !enabled {
			if w := batchUpdateSetting(t, env.server, privacySettingKey, `{"enabled":false}`); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
		}
		response := privacyRequest(t, env, "/v1/chat/completions", map[string]any{"model": "gpt-test", "messages": []any{map[string]any{"role": "user", "content": "hello"}}})
		if response.Code != 200 || gjson.GetBytes(response.Body.Bytes(), "choices.0.message.content").String() != secret {
			t.Fatalf("enabled=%t status=%d body=%s", enabled, response.Code, response.Body.String())
		}
		// Disabling stops masking counts; restoring remembered values still counts.
		wantRestored := uint64(1)
		if !enabled {
			wantRestored = 2
		}
		if metrics := readPrivacyRuntime(t, env.server); metrics.MaskedRequests != 1 || metrics.MaskedSecret != 1 || metrics.RestoredPlaceholders != wantRestored {
			t.Fatalf("enabled=%t privacy runtime metrics=%+v", enabled, metrics)
		}
	}
	var masked int
	for _, entry := range waitForProxyLogs(t, env, 2) {
		if entry.PrivacyMasked != nil {
			masked++
		}
	}
	if masked != 1 {
		t.Fatalf("masked logs=%d, want only the enabled round", masked)
	}
}

/**
 * @brief 验证判档与业务各自记录扫描时间，运行统计累计两次扫描并合并同一敏感值。
 * @param t 测试上下文。
 */
func TestPrivacyAutomaticReasoningRequestIsMasked(t *testing.T) {
	t.Parallel()
	const secret = "sk-proj-judge1234567890abcdefghijkl"
	judge := newReasoningAutoJudge(t, "high")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{name: "private-business", models: "gpt-5.6-sol"}}, []string{business.server.URL})
	if w := batchUpdateSetting(t, env.server, privacySettingKey, `{"enabled":true,"words":["unused-blocked-word"],"block_kinds":["WORD"]}`); w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	response := privacyRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Investigate the production incident using "+secret))
	if response.Code != 200 {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	requests := judge.snapshot()
	if len(requests) != 1 || strings.Contains(requests[0].Conversation, secret) || !strings.Contains(requests[0].Conversation, "{{CCLOAD_") {
		t.Fatalf("judge request was not masked: %+v", requests)
	}
	var scanNS int64
	var hasDecisionLog bool
	for _, entry := range waitForProxyLogs(t, env, 2) {
		hasDecisionLog = hasDecisionLog || entry.ClientProtocol == string(protocol.SystemOne)
		if entry.PrivacyMasked == nil || entry.PrivacyMasked.Secret != 1 {
			t.Fatalf("%s log privacy counts=%+v, want secret 1", entry.ClientProtocol, entry.PrivacyMasked)
		}
		if entry.PrivacyMaskNS <= 0 {
			t.Errorf("%s log missing scan duration", entry.ClientProtocol)
		}
		scanNS += entry.PrivacyMaskNS
	}
	if !hasDecisionLog {
		t.Fatal("missing System One decision log")
	}
	metrics := readPrivacyRuntime(t, env.server)
	if metrics.MaskAvgNs != uint64(scanNS) {
		t.Fatalf("runtime scan duration=%d, want sum of decision and business logs %d", metrics.MaskAvgNs, scanNS)
	}
	if metrics.MaskedRequests != 1 || metrics.MaskedSecret != 1 {
		t.Fatalf("runtime metrics=%+v, want one masked request with one distinct secret", metrics)
	}
}

/**
 * @brief 判定渠道规则命中隐私拦截时，直接沿用业务请求的默认思考等级。
 * @param t 测试上下文。
 */
func TestPrivacyAutomaticReasoningBlockFallsBack(t *testing.T) {
	t.Parallel()
	const blockedWord = "blocked-decision-note"
	first := newReasoningAutoJudge(t)
	second := newReasoningAutoJudge(t, "high")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, first.server.URL, []testChannel{
		{name: "private-business", models: "gpt-5.6-sol"},
		{name: "second-judge", authType: model.AuthTypeSystemOne, models: "judge", apiKey: "sk-judge", priority: 10},
	}, []string{business.server.URL, second.server.URL})
	if w := batchUpdateSetting(t, env.server, privacySettingKey, `{"enabled":true,"words":["`+blockedWord+`"],"block_kinds":["WORD"]}`); w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	ctx := context.Background()
	cfg, err := env.store.GetConfig(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Priority = 20
	cfg.CustomRequestRules = &model.CustomRequestRules{Body: []model.CustomBodyRule{{
		Action: model.RuleActionOverride, Path: "diagnostic", Value: json.RawMessage(`"` + blockedWord + `"`),
	}}}
	if _, err = env.store.UpdateConfig(ctx, cfg.ID, cfg); err != nil {
		t.Fatal(err)
	}
	env.server.InvalidateChannelListCache()

	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Investigate the production incident."), nil)
	if firstCalls, secondCalls := len(first.snapshot()), len(second.snapshot()); firstCalls != 0 || secondCalls != 0 {
		t.Fatalf("decision requests: first=%d second=%d, want 0 each", firstCalls, secondCalls)
	}
	if requests := business.snapshot(); len(requests) != 1 || gjson.GetBytes(requests[0], "reasoning_effort").Exists() {
		t.Fatalf("expected one business request using the default reasoning effort: %q", requests)
	}
	entry := waitForProxyLogs(t, env, 1)[0]
	if decision := entry.ReasoningDecision; decision == nil || decision.Status != "fallback" || decision.Reason != "privacy_blocked" {
		t.Fatalf("business log decision=%+v, want privacy_blocked fallback", decision)
	}
	// The business request was sent, so the decision's internal block is not a blocked request.
	if metrics := readPrivacyRuntime(t, env.server); metrics.BlockedRequests != 0 {
		t.Fatalf("runtime blocked requests=%d, want 0", metrics.BlockedRequests)
	}
}

/**
 * @brief 自动推理判定收到最新工具输出时，保留诊断文本并脱敏凭据。
 * @param t 测试上下文。
 */
func TestPrivacyAutomaticReasoningLatestToolOutputIsMasked(t *testing.T) {
	t.Parallel()
	const marker = "Migration probe returned "
	const secret = "sk-proj-" + "testFixture0123456789ABCDEFG"
	judge := newReasoningAutoJudge(t, "high")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{name: "private-business", models: "gpt-5.6-sol"}}, []string{business.server.URL})
	if w := batchUpdateSetting(t, env.server, privacySettingKey, `{"enabled":true}`); w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoToolBody("Migration probe completed", marker+secret), nil)
	requests := judge.snapshot()
	if len(requests) != 1 {
		t.Fatalf("judge received %d requests, want 1", len(requests))
	}
	conversation := requests[0].Conversation
	if !strings.Contains(conversation, marker+"{{CCLOAD_API_KEY_") || strings.Contains(conversation, secret) {
		t.Fatalf("judge did not receive masked latest tool output: %q", conversation)
	}
}

/**
 * @brief 判定被本地限流时，不把判定渠道规则注入的敏感内容计入已发送指标。
 * @param t 测试上下文。
 */
func TestPrivacyLocallyLimitedReasoningDecisionCountsNothing(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t)
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{name: "private-business", models: "gpt-5.6-sol"}}, []string{business.server.URL})
	if w := batchUpdateSetting(t, env.server, privacySettingKey, `{"enabled":true}`); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	ctx := context.Background()
	cfg, err := env.store.GetConfig(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConcurrency = 1
	cfg.CustomRequestRules = &model.CustomRequestRules{Body: []model.CustomBodyRule{{
		Action: model.RuleActionOverride, Path: "diagnostic", Value: json.RawMessage(`"sk-proj-judge1234567890abcdefghijkl"`),
	}}}
	if cfg, err = env.store.UpdateConfig(ctx, cfg.ID, cfg); err != nil {
		t.Fatal(err)
	}
	env.server.InvalidateChannelListCache()
	release, err := env.server.reserveUpstreamRequest(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	response := privacyRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Investigate the production incident."))
	if response.Code != 200 {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if requests := judge.snapshot(); len(requests) != 0 {
		t.Fatalf("judge received %d requests, want 0", len(requests))
	}
	if metrics := readPrivacyRuntime(t, env.server); metrics.MaskedRequests != 0 || metrics.MaskedSecret != 0 {
		t.Fatalf("locally limited decision counted sent content: %+v", metrics)
	}
}

type privacyDiagnosticCapture chan string

func (c privacyDiagnosticCapture) Write(data []byte) (int, error) {
	if line := string(data); strings.Contains(line, "privacy response has unrestored placeholders") || strings.Contains(line, "privacy response has unrecognized markers") {
		c <- line
	}
	return len(data), nil
}

func capturePrivacyDiagnostics(t *testing.T) privacyDiagnosticCapture {
	t.Helper()
	capture := make(privacyDiagnosticCapture, 16)
	previous := log.Writer()
	log.SetOutput(capture)
	t.Cleanup(func() { log.SetOutput(previous) })
	return capture
}

/**
 * @brief 验证已结束的请求带可关联且不暴露内容的隐私 WARN。
 * @param t 测试上下文。
 * @param capture 已捕获的隐私告警。
 * @param wantCount 期望的去重占位符数。
 * @param secret 不应出现在告警中的原始测试值。
 */
func assertPrivacyDiagnostic(t *testing.T, capture privacyDiagnosticCapture, wantCount uint64, secret string) {
	t.Helper()
	select {
	case line := <-capture:
		_, fields, ok := strings.Cut(line, "[WARN] privacy response has unrestored placeholders request_id=")
		var requestID int64
		var count uint64
		if !ok {
			t.Fatalf("missing WARN or request_id: %q", line)
		}
		if n, err := fmt.Sscanf(fields, "%d count=%d", &requestID, &count); err != nil || n != 2 || requestID <= 0 || count != wantCount {
			t.Fatalf("unexpected diagnostic: %q (%v)", line, err)
		}
		if strings.Contains(strings.ToUpper(line), "{{CCLOAD_") || strings.Contains(line, "test-api-key") || strings.Contains(line, secret) {
			t.Fatalf("diagnostic exposed content: %q", line)
		}
	default:
		t.Fatal("missing privacy diagnostic")
	}
}

/**
 * @brief 验证未识别标记的诊断可关联请求、区分形式且不含标记内容。
 * @param t 测试上下文。
 * @param capture 已捕获的隐私诊断。
 * @param wantUnknown 期望报告格式完整但来源不明的占位符。
 * @param wantPrefix 期望报告残缺前缀。
 */
func assertUnrecognizedMarkerDiagnostic(t *testing.T, capture privacyDiagnosticCapture, wantUnknown, wantPrefix bool) {
	t.Helper()
	select {
	case line := <-capture:
		_, fields, _ := strings.Cut(line, "[INFO] privacy response has unrecognized markers ")
		var requestID int64
		var unknown, prefix bool
		if _, err := fmt.Sscanf(fields, "request_id=%d unknown_placeholder=%t incomplete_prefix=%t", &requestID, &unknown, &prefix); err != nil || requestID <= 0 || unknown != wantUnknown || prefix != wantPrefix {
			t.Fatalf("unexpected diagnostic: %q (%v)", line, err)
		}
		if strings.Contains(strings.ToUpper(line), "CCLOAD_") {
			t.Fatalf("diagnostic exposed content: %q", line)
		}
	default:
		t.Fatal("missing unrecognized marker diagnostic")
	}
}

/**
 * @brief 验证 JSON 和 SSE 原样保留未知标记，且每个响应只累计一次。
 * @param t 测试上下文。
 */
func TestPrivacyProxyUnrecognizedHTTPMarkers(t *testing.T) {
	const secret = "private-build-id"
	const markers = "{{CCLOAD_EMAIL_0123456789abcdef}} {{CCLOAD_EMAIL_bad!}} {{CCLOAD_EMAIL_0123 {{CCLOAD_"
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprint(streaming), func(t *testing.T) {
			capture := capturePrivacyDiagnostics(t)
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				token := gjson.GetBytes(body, "messages.0.content").String()
				if !strings.HasPrefix(token, "{{CCLOAD_") {
					t.Errorf("upstream input was not masked: %q", token)
					return
				}
				text := token + " " + token + " " + markers
				if streaming {
					w.Header().Set("Content-Type", "text/event-stream")
					for _, delta := range []string{text[:5], text[5:]} {
						data := privacyOutputTestJSON(t, map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": delta}}}})
						_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
					}
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "chatcmpl-observe", "model": "gpt-test", "choices": []any{map[string]any{"index": 0, "message": map[string]string{"role": "assistant", "content": text}, "finish_reason": "stop"}}})
			}))
			env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "privacy-observe", models: "gpt-test"}}, map[int]string{0: upstream.URL}, map[string]string{privacySettingKey: `{"enabled":true,"words":["private-build-id"]}`})
			response := privacyRequest(t, env, "/v1/chat/completions", map[string]any{"model": "gpt-test", "stream": streaming, "messages": []any{map[string]string{"role": "user", "content": secret}}})
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			got := gjson.GetBytes(response.Body.Bytes(), "choices.0.message.content").String()
			if streaming {
				got = ""
				for _, event := range privacyOutputTestEvents(t, response.Body.String()) {
					got += event.Get("choices.0.delta.content").String()
				}
			}
			if want := secret + " " + secret + " " + markers; got != want {
				t.Fatalf("visible text=%q, want %q", got, want)
			}
			if metrics := readPrivacyRuntime(t, env.server); metrics.RestoredPlaceholders != 2 || metrics.UnrestoredPlaceholders != 0 || metrics.UnrecognizedMarkerResponses != 1 {
				t.Fatalf("privacy metrics=%+v, want restored/unrestored/unrecognized 2/0/1", metrics)
			}
			assertUnrecognizedMarkerDiagnostic(t, capture, true, true)
			assertNoPrivacyDiagnostic(t, capture)
		})
	}
}

/**
 * @brief 验证 Gemini 混签分片无法还原时保留原文，同一占位符写法变体仅警告一次。
 * @param t 测试上下文。
 */
func TestPrivacyProxyGeminiMixedSignaturesUnrestoredDiagnostic(t *testing.T) {
	const secret = "private-build-id"
	const modelName = "gemini-3-flash"
	const signature = "YQ=="
	capture := capturePrivacyDiagnostics(t)
	sent := make(chan string, 1)
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		token := gjson.GetBytes(body, "contents.0.parts.0.text").String()
		if !strings.HasPrefix(token, "{{CCLOAD_") {
			t.Errorf("upstream input was not masked: %q", token)
			return
		}
		sent <- token
		variant := strings.ToLower(token)
		parts := []map[string]any{
			{"text": token[:12], "thought": true},
			{"text": token[12:] + " " + variant[:12], "thought": true, "thoughtSignature": signature},
			{"text": variant[12:] + " " + token, "thought": true},
			{"text": token},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"candidates": []any{map[string]any{
			"content": map[string]any{"role": "model", "parts": parts}, "finishReason": "STOP",
		}}})
	}))
	env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "privacy-mixed-signatures", upstreamProtocol: "gemini", models: modelName}},
		map[int]string{0: upstream.URL}, map[string]string{privacySettingKey: `{"enabled":true,"words":["private-build-id"]}`})
	response := privacyRequest(t, env, "/v1beta/models/"+modelName+":generateContent", map[string]any{
		"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]string{"text": secret}}}},
	})
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var token string
	select {
	case token = <-sent:
	default:
		t.Fatal("upstream did not receive a masked request")
	}
	variant := strings.ToLower(token)
	parts := gjson.GetBytes(response.Body.Bytes(), "candidates.0.content.parts").Array()
	want := []string{token[:12], token[12:] + " " + variant[:12], variant[12:] + " " + secret, secret}
	if len(parts) != len(want) {
		t.Fatalf("parts=%v, want %d parts", parts, len(want))
	}
	for i, text := range want {
		if got := parts[i].Get("text").String(); got != text {
			t.Fatalf("part %d text=%q, want %q", i, got, text)
		}
	}
	if got := parts[1].Get("thoughtSignature").String(); got != signature {
		t.Fatalf("original signature=%q, want %q", got, signature)
	}
	if metrics := readPrivacyRuntime(t, env.server); metrics.RestoredPlaceholders != 2 || metrics.UnrestoredPlaceholders != 1 || metrics.UnrecognizedMarkerResponses != 0 {
		t.Fatalf("privacy metrics=%+v, want restored/unrestored/unrecognized 2/1/0", metrics)
	}
	assertPrivacyDiagnostic(t, capture, 1, secret)
	assertNoPrivacyDiagnostic(t, capture)
}

/**
 * @brief 验证 Responses 原生和桥接 WS 都按回合报告未知标记，保留增量和终态原文。
 * @param t 测试上下文。
 */
func TestPrivacyProxyUnrecognizedWebsocketMarkers(t *testing.T) {
	const unknown = "{{CCLOAD_EMAIL_0123456789abcdef}}"
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprint(native), func(t *testing.T) {
			capture := capturePrivacyDiagnostics(t)
			var turn atomic.Int64
			respond := func(write func(any) error) {
				index := turn.Add(1)
				for _, delta := range []string{unknown[:5], unknown[5:]} {
					if err := write(map[string]any{"type": "response.output_text.delta", "item_id": "msg-observe", "output_index": 0, "content_index": 0, "delta": delta}); err != nil {
						t.Error(err)
						return
					}
				}
				if err := write(map[string]any{"type": "response.completed", "response": map[string]any{"id": fmt.Sprintf("resp-observe-%d", index), "status": "completed", "output": []any{map[string]any{"id": "msg-observe", "type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": unknown}}}}, "usage": map[string]int{"input_tokens": 2, "output_tokens": 3, "total_tokens": 5}}}); err != nil {
					t.Error(err)
				}
			}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if native {
					conn, err := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer func() { _ = conn.Close() }()
					for range 2 {
						if _, _, err := conn.ReadMessage(); err != nil {
							t.Error(err)
							return
						}
						respond(conn.WriteJSON)
					}
					_, _, _ = conn.ReadMessage()
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				respond(func(event any) error {
					data, err := json.Marshal(event)
					if err != nil {
						return err
					}
					_, err = fmt.Fprintf(w, "data: %s\n\n", data)
					return err
				})
			})
			var upstreamURL string
			if native {
				upstream := httptest.NewServer(handler)
				t.Cleanup(upstream.Close)
				upstreamURL = upstream.URL
			} else {
				upstreamURL = newTestHTTPServer(t, handler).URL
			}
			env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "privacy-observe-ws", upstreamProtocol: "codex", websockets: native, models: "gpt-test", authType: model.AuthTypeCodexOAuth, oauthCredential: codexProxyTestCredential(t, "at-private", "rt-private", "account-private")}}, map[int]string{0: upstreamURL}, map[string]string{privacySettingKey: `{"enabled":true}`})
			conn := dialResponsesWebsocketWithSessionID(t, env.engine, "privacy-observe")
			if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			for turnIndex := 1; turnIndex <= 2; turnIndex++ {
				request := map[string]any{"type": "response.create", "model": "gpt-test", "input": []any{map[string]any{"role": "user", "content": []any{map[string]string{"type": "input_text", "text": "hello"}}}}}
				if turnIndex == 2 {
					request["previous_response_id"] = "resp-observe-1"
				}
				if err := conn.WriteJSON(request); err != nil {
					t.Fatal(err)
				}
				var text strings.Builder
				for {
					_, payload, err := conn.ReadMessage()
					if err != nil {
						t.Fatal(err)
					}
					event := gjson.ParseBytes(payload)
					switch event.Get("type").String() {
					case "response.output_text.delta":
						text.WriteString(event.Get("delta").String())
					case "response.completed":
						if text.String() != unknown || event.Get("response.output.0.content.0.text").String() != unknown {
							t.Fatalf("unrestored content changed: %s", payload)
						}
					case "error", "response.failed":
						t.Fatalf("unexpected failure: %s", payload)
					default:
						continue
					}
					if event.Get("type").String() == "response.completed" {
						break
					}
				}
				waitForPrivacyWebsocketTurn(t, conn)
				if metrics := readPrivacyRuntime(t, env.server); metrics.UnrestoredPlaceholders != 0 || metrics.UnrecognizedMarkerResponses != uint64(turnIndex) {
					t.Fatalf("privacy metrics=%+v, want unrestored/unrecognized 0/%d", metrics, turnIndex)
				}
				assertUnrecognizedMarkerDiagnostic(t, capture, true, false)
				assertNoPrivacyDiagnostic(t, capture)
			}
		})
	}
}

/**
 * @brief 验证 HTTP 最终错误归一为 WS error 后仍保留未知占位符并累计一次。
 * @param t 测试上下文
 */
func TestPrivacyProxyUnrecognizedWebsocketFinalErrorMarkers(t *testing.T) {
	const unknown = "{{CCLOAD_EMAIL_0123456789abcdef}}"
	for _, test := range []struct {
		name, response string
	}{
		{"generic", `{"error":{"message":"` + unknown + `"}}`},
		{"terminal", `{"type":"response.failed","response":{"id":"resp-private-failed","error":{"message":"` + unknown + `"}}}`},
		{"retry", `{"type":"error","error":{"message":"` + unknown + `"}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			capture := capturePrivacyDiagnostics(t)
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, test.response)
			}))
			env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "privacy-ws-error", upstreamProtocol: "codex", models: "gpt-test"}}, map[int]string{0: upstream.URL}, map[string]string{privacySettingKey: `{"enabled":true}`})
			conn := dialResponsesWebsocket(t, env.engine)
			if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "gpt-test", "input": "hello"}); err != nil {
				t.Fatal(err)
			}
			_, payload, err := conn.ReadMessage()
			if err != nil {
				t.Fatal(err)
			}
			event := gjson.ParseBytes(payload)
			if event.Get("type").String() != "error" || event.Get("status").Int() != http.StatusBadRequest {
				t.Fatalf("expected HTTP 400 as a WS error: %s", payload)
			}
			message := event.Get("error.message").String()
			if !strings.Contains(message, unknown) {
				t.Fatalf("unrestored error content changed: %s", payload)
			}
			waitForPrivacyWebsocketTurn(t, conn)
			if metrics := readPrivacyRuntime(t, env.server); metrics.UnrestoredPlaceholders != 0 || metrics.UnrecognizedMarkerResponses != 1 {
				t.Fatalf("privacy metrics=%+v, want unrestored/unrecognized 0/1", metrics)
			}
			assertUnrecognizedMarkerDiagnostic(t, capture, true, false)
			assertNoPrivacyDiagnostic(t, capture)
		})
	}
}

/**
 * @brief 用同一 WS 连接的下一条事件确认上一回合的统计已经完成。
 * @param t 测试上下文。
 * @param conn 刚收到回合终态的下游连接。
 */
func waitForPrivacyWebsocketTurn(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	if err := conn.WriteJSON(map[string]string{"type": "privacy-test-barrier"}); err != nil {
		t.Fatal(err)
	}
	_, payload, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	event := gjson.ParseBytes(payload)
	if event.Get("type").String() != "error" || event.Get("error.code").String() != "unsupported_event" {
		t.Fatalf("unexpected WS event: %s", payload)
	}
}

/**
 * @brief 验证已结束的请求没有待处理的隐私 WARN。
 * @param t 测试上下文。
 * @param capture 已捕获的隐私告警。
 */
func assertNoPrivacyDiagnostic(t *testing.T, capture privacyDiagnosticCapture) {
	t.Helper()
	select {
	case line := <-capture:
		t.Fatalf("unexpected privacy diagnostic: %s", line)
	default:
	}
}

func waitForProxyLogs(t *testing.T, env *proxyTestEnv, want int) []*model.LogEntry {
	t.Helper()
	var logs []*model.LogEntry
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var err error
		logs, err = env.store.ListLogs(context.Background(), time.Now().Add(-time.Minute), 20, 0, &model.LogFilter{LogSource: model.LogSourceProxy})
		if err != nil {
			t.Fatal(err)
		}
		if len(logs) >= want {
			break
		}
	}
	if len(logs) != want {
		t.Fatalf("proxy logs=%d, want %d", len(logs), want)
	}
	return logs
}

func privacyCompletionServer(t *testing.T, status func() int) *testHTTPServer {
	t.Helper()
	return newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if code := status(); code != http.StatusOK {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, `{"error":{"message":"upstream failed"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"chatcmpl-privacy","object":"chat.completion","model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
	}))
}

func TestPrivacyLogRecordsMaskedCounts(t *testing.T) {
	t.Parallel()
	const secret = "sk-proj-abcdefghijklmnopqrstuvwxyz123456"
	upstream := privacyCompletionServer(t, func() int { return http.StatusOK })
	env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "privacy-log", upstreamProtocol: "openai", models: "gpt-test"}}, map[int]string{0: upstream.URL}, map[string]string{privacySettingKey: `{"enabled":true,"personal":true}`})
	for _, content := range []string{"use " + secret + " and mail alice@mycompany.com", "nothing sensitive here"} {
		if response := privacyRequest(t, env, "/v1/chat/completions", map[string]any{"model": "gpt-test", "messages": []any{map[string]any{"role": "user", "content": content}}}); response.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
	}
	var masked, plain int
	for _, entry := range waitForProxyLogs(t, env, 2) {
		if entry.PrivacyMaskNS <= 0 {
			t.Fatal("missing scan duration for completed request")
		}
		switch {
		case entry.PrivacyMasked == nil:
			plain++
		case *entry.PrivacyMasked == privacy.Counts{Secret: 1, Personal: 1}:
			masked++
		default:
			t.Fatalf("unexpected privacy counts %+v", *entry.PrivacyMasked)
		}
	}
	if masked != 1 || plain != 1 {
		t.Fatalf("masked logs=%d plain logs=%d, want 1 and 1", masked, plain)
	}
}

func TestPrivacyLogCountsEachAttemptWithoutInflation(t *testing.T) {
	t.Parallel()
	const secret = "sk-proj-abcdefghijklmnopqrstuvwxyz123456"
	var calls atomic.Int32
	upstream := privacyCompletionServer(t, func() int {
		if calls.Add(1) == 1 {
			return http.StatusInternalServerError
		}
		return http.StatusOK
	})
	env := setupProxyTestEnvWithSettings(t, []testChannel{
		{name: "privacy-retry-a", upstreamProtocol: "openai", models: "gpt-test"},
		{name: "privacy-retry-b", upstreamProtocol: "openai", models: "gpt-test"},
	}, map[int]string{0: upstream.URL, 1: upstream.URL}, map[string]string{privacySettingKey: `{"enabled":true}`})
	if response := privacyRequest(t, env, "/v1/chat/completions", map[string]any{"model": "gpt-test", "messages": []any{map[string]any{"role": "user", "content": "use " + secret}}}); response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	statuses := map[int]bool{}
	var scanNS int64
	for _, entry := range waitForProxyLogs(t, env, 2) {
		if entry.PrivacyMaskNS <= 0 {
			t.Fatalf("missing scan duration for attempt %d", entry.StatusCode)
		}
		scanNS += entry.PrivacyMaskNS
		statuses[entry.StatusCode] = true
		if entry.PrivacyMasked == nil || *entry.PrivacyMasked != (privacy.Counts{Secret: 1}) {
			t.Fatalf("status %d privacy counts=%+v, want secret 1", entry.StatusCode, entry.PrivacyMasked)
		}
	}
	if !statuses[http.StatusInternalServerError] || !statuses[http.StatusOK] {
		t.Fatalf("attempt statuses=%v, want 500 and 200", statuses)
	}
	metrics := readPrivacyRuntime(t, env.server)
	if !metrics.Enabled || metrics.MaskedRequests != 1 || metrics.MaskedSecret != 1 || metrics.BlockedRequests != 0 || metrics.MaskAvgNs != uint64(scanNS) ||
		metrics.DictionaryScopes != 1 || metrics.DictionaryEntries != 1 || metrics.DictionaryBytes <= 0 {
		t.Fatalf("privacy runtime metrics=%+v, want one masked request with one secret", metrics)
	}
}

func TestPrivacyLogNativeWebsocketCountsOnlyIncrement(t *testing.T) {
	t.Parallel()
	const secret = "sk-proj-abcdefghijklmnopqrstuvwxyz123456"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		for turn := 1; turn <= 2; turn++ {
			if _, _, err := conn.ReadMessage(); err != nil {
				t.Error(err)
				return
			}
			if err := conn.WriteJSON(map[string]any{"type": "response.completed", "response": map[string]any{"id": fmt.Sprintf("resp-private-%d", turn), "status": "completed", "output": []any{}, "usage": map[string]int{"input_tokens": 2, "output_tokens": 1, "total_tokens": 3}}}); err != nil {
				t.Error(err)
				return
			}
		}
		_, _, _ = conn.ReadMessage()
	}))
	t.Cleanup(upstream.Close)
	env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "privacy-native", upstreamProtocol: "codex", websockets: true, models: "gpt-test", apiKey: "sk-upstream"}}, map[int]string{0: upstream.URL}, map[string]string{privacySettingKey: `{"enabled":true,"personal":true}`})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, turn := range []map[string]any{
		{"type": "response.create", "model": "gpt-test", "input": []any{map[string]any{"role": "user", "content": "use " + secret}}},
		{"type": "response.create", "previous_response_id": "resp-private-1", "input": []any{map[string]any{"role": "user", "content": "mail alice@mycompany.com"}}},
	} {
		if err := conn.WriteJSON(turn); err != nil {
			t.Fatal(err)
		}
		readWebsocketUntilType(t, conn, "response.completed")
	}
	got := map[privacy.Counts]int{}
	for _, entry := range waitForProxyLogs(t, env, 2) {
		if entry.PrivacyMasked == nil {
			t.Fatalf("log without privacy counts: %+v", entry)
		}
		got[*entry.PrivacyMasked]++
	}
	if got[privacy.Counts{Secret: 1}] != 1 || got[privacy.Counts{Personal: 1}] != 1 {
		t.Fatalf("privacy counts per turn=%v, want one secret turn and one personal increment", got)
	}
}

/**
 * @brief 读取管理端隐私指标并校验 JSON 字段集合。
 * @param t 测试上下文。
 * @param srv 提供运行指标的网关。
 * @return 解码后的隐私指标。
 */
func readPrivacyRuntime(t *testing.T, srv *Server) privacyRuntimeMetrics {
	t.Helper()
	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/runtime-metrics", nil))
	srv.HandleRuntimeMetrics(c)
	raw := mustParseAPIResponse[map[string]json.RawMessage](t, w.Body.Bytes()).Data["privacy"]
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatalf("privacy runtime metrics: %v: %s", err, raw)
	}
	for _, key := range []string{"enabled", "masked_requests", "masked_secret", "masked_personal", "masked_word", "masked_custom", "restored_placeholders", "unrestored_placeholders", "unrecognized_marker_responses", "blocked_requests", "mask_avg_ns", "dictionary_scopes", "dictionary_entries", "dictionary_bytes"} {
		if _, ok := keys[key]; !ok {
			t.Fatalf("privacy runtime metrics missing %q: %s", key, raw)
		}
		delete(keys, key)
	}
	if len(keys) != 0 {
		t.Fatalf("unexpected privacy runtime metrics keys: %s", raw)
	}
	var metrics privacyRuntimeMetrics
	if err := json.Unmarshal(raw, &metrics); err != nil {
		t.Fatal(err)
	}
	return metrics
}

/**
 * @brief 全局开关热更新时验证不同令牌的有效策略，拦截不能发往上游或泄露原文。
 * @param t 测试上下文。
 */
func TestPrivacyTokenPolicyAndBlocking(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	upstream := privacyCompletionServer(t, func() int {
		calls.Add(1)
		return http.StatusOK
	})
	env := setupProxyTestEnv(t, []testChannel{{name: "token-policy", upstreamProtocol: "openai", models: "gpt-privacy"}}, map[int]string{0: upstream.URL})
	modes := []string{model.TokenPrivacyModeInherit, model.TokenPrivacyModeOn, model.TokenPrivacyModeOff}
	for _, mode := range modes {
		token := &model.AuthToken{Token: model.HashToken("privacy-client-" + mode), Description: "client-" + mode, IsActive: true, PrivacyMode: mode}
		if err := env.store.CreateAuthToken(t.Context(), token); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.server.authService.ReloadAuthTokens(); err != nil {
		t.Fatal(err)
	}
	body := json.RawMessage(`{"model":"gpt-privacy","messages":[{"role":"user","content":"private-project"}]}`)
	for _, enabled := range []bool{false, true} {
		config := fmt.Sprintf(`{"enabled":%t,"words":["private-project"],"block_kinds":["WORD"]}`, enabled)
		if w := batchUpdateSetting(t, env.server, privacySettingKey, config); w.Code != http.StatusOK {
			t.Fatal(w.Body.String())
		}
		for _, mode := range modes {
			before := calls.Load()
			w := doProxyRequest(t, env.engine, "/v1/chat/completions", body, map[string]string{"Authorization": "Bearer privacy-client-" + mode})
			if mode == model.TokenPrivacyModeOn || mode == model.TokenPrivacyModeInherit && enabled {
				message := gjson.GetBytes(w.Body.Bytes(), "error").Str
				if w.Code != http.StatusBadRequest || message != "request blocked by privacy policy: WORD" || calls.Load() != before {
					t.Fatalf("enabled=%t mode=%q, expected local block, got %d %s", enabled, mode, w.Code, w.Body)
				}
			} else if w.Code != http.StatusOK || calls.Load() != before+1 {
				t.Fatalf("enabled=%t mode=%q, expected forwarding, got %d %s", enabled, mode, w.Code, w.Body)
			}
		}
	}
	if metrics := readPrivacyRuntime(t, env.server); metrics.BlockedRequests != 3 || metrics.MaskedRequests != 0 {
		t.Fatalf("unexpected privacy metrics: %+v", metrics)
	}
}

/**
 * @brief 多类型拦截沿用 Claude 错误格式，响应和日志仅展示命中类型。
 * @param t 测试上下文。
 */
func TestPrivacyBlockReportsKinds(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	upstream := privacyCompletionServer(t, func() int {
		calls.Add(1)
		return http.StatusOK
	})
	config := `{"enabled":true,"words":["private-project"],"rules":[{"kind":"ACCOUNT","prefix":"acct_"}],"block_kinds":["ACCOUNT","WORD"]}`
	env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "privacy-block", upstreamProtocol: "anthropic", models: "claude-test"}}, map[int]string{0: upstream.URL}, map[string]string{privacySettingKey: config})
	body := json.RawMessage(`{"model":"claude-test","max_tokens":32,"messages":[{"role":"user","content":"private-project acct_12345678 private-project"}]}`)
	w := privacyRequest(t, env, "/v1/messages", body)
	const want = "request blocked by privacy policy: WORD, ACCOUNT"
	result := gjson.ParseBytes(w.Body.Bytes())
	if w.Code != http.StatusBadRequest || calls.Load() != 0 || result.Get("type").Str != "error" ||
		result.Get("error.type").Str != "invalid_request_error" || result.Get("error.message").Str != want {
		t.Fatalf("status=%d upstream calls=%d body=%s", w.Code, calls.Load(), w.Body)
	}
	if entry := waitForProxyLogs(t, env, 1)[0]; entry.Message != "local: "+want || entry.ChannelID != 0 {
		t.Fatalf("unexpected local block log: %+v", entry)
	}
}

/**
 * @brief 渠道规则注入敏感值而导致拦截时，入口遮蔽的值不留在字典。
 * @param t 测试上下文。
 */
func TestPrivacyBlocksInjectedBody(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	upstream := privacyCompletionServer(t, func() int {
		calls.Add(1)
		return http.StatusOK
	})
	rules := &model.CustomRequestRules{Body: []model.CustomBodyRule{{Action: model.RuleActionOverride, Path: "messages.0.content", Value: json.RawMessage(`"private-project"`)}}}
	env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "injected", models: "gpt-privacy", customRequestRules: rules}}, map[int]string{0: upstream.URL}, map[string]string{privacySettingKey: `{"enabled":true,"words":["private-project"],"block_kinds":["WORD"]}`})
	const secret = "sk-proj-" + "testFixture0123456789ABCDEFG"
	w := privacyRequest(t, env, "/v1/chat/completions", json.RawMessage(`{"model":"gpt-privacy","messages":[{"role":"user","content":"use `+secret+`"}]}`))
	if w.Code != http.StatusBadRequest || gjson.GetBytes(w.Body.Bytes(), "error").Str != "request blocked by privacy policy: WORD" || calls.Load() != 0 {
		t.Fatalf("status=%d upstream calls=%d body=%s", w.Code, calls.Load(), w.Body)
	}
	if metrics := readPrivacyRuntime(t, env.server); metrics.BlockedRequests != 1 || metrics.DictionaryEntries != 0 {
		t.Fatalf("expected one block and an empty dictionary, got %+v", metrics)
	}
	if entry := waitForProxyLogs(t, env, 1)[0]; entry.StatusCode != http.StatusBadRequest || entry.ChannelID != 0 || entry.PrivacyMaskNS <= 0 || entry.Model != "gpt-privacy" {
		t.Fatalf("blocked request log=%+v, want channel-free 400 with scan time", entry)
	}
}

func TestPrivacyRuntimeCountsBlockedRequests(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	upstream := privacyCompletionServer(t, func() int {
		calls.Add(1)
		return http.StatusOK
	})
	env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "privacy-blocked", upstreamProtocol: "openai", models: "gpt-test"}}, map[int]string{0: upstream.URL}, map[string]string{privacySettingKey: `{"enabled":true}`})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-test","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer test-api-key")
	req.Header.Set("Content-Type", "application/octet-stream")
	response := httptest.NewRecorder()
	env.engine.ServeHTTP(response, req)
	if response.Code != http.StatusBadRequest || calls.Load() != 0 {
		t.Fatalf("status=%d upstream calls=%d body=%s", response.Code, calls.Load(), response.Body.String())
	}
	if metrics := readPrivacyRuntime(t, env.server); metrics.BlockedRequests != 1 || metrics.MaskedRequests != 0 || metrics.MaskAvgNs != 0 {
		t.Fatalf("privacy runtime metrics=%+v, want one blocked and no masked or timed request", metrics)
	}
	if entry := waitForProxyLogs(t, env, 1)[0]; entry.StatusCode != http.StatusBadRequest || entry.ChannelID != 0 || entry.Model != "gpt-test" {
		t.Fatalf("blocked request log=%+v, want channel-free 400", entry)
	}
}
