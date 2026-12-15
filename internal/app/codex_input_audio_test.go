package app

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"ccLoad/internal/model"

	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

/**
 * @brief 验证 HTTP 代理仅为 Codex OAuth 上游转换内嵌音频，并保留渠道规则的优先级。
 * @param t 测试上下文。
 */
func TestProxyCodexInputAudioHTTP(t *testing.T) {
	t.Parallel()
	const (
		chat      = `{"model":"gpt-test","messages":[{"role":"user","content":[{"type":"text","text":"listen"},{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]}]}`
		responses = `{"model":"gpt-test","input":[{"type":"message","role":"user","content":[{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]}]}`
	)
	for _, tc := range []struct {
		name      string
		path      string
		body      string
		authType  string
		override  string
		wantParts string
	}{
		{
			name: "Chat translated to OAuth Responses", path: "/v1/chat/completions",
			body: chat, authType: model.AuthTypeCodexOAuth,
			wantParts: `[{"type":"input_text","text":"listen"},{"type":"input_audio","audio_url":"data:audio/wav;base64,UklGRg=="}]`,
		},
		{
			name: "native OAuth compact", path: "/v1/responses/compact",
			body: responses, authType: model.AuthTypeCodexOAuth,
			wantParts: `[{"type":"input_audio","audio_url":"data:audio/wav;base64,UklGRg=="}]`,
		},
		{
			name: "native compact with channel override", path: "/v1/responses/compact",
			body: responses, authType: model.AuthTypeCodexOAuth, override: "https://media.example.test/audio.wav",
			wantParts: `[{"type":"input_audio","audio_url":"https://media.example.test/audio.wav"}]`,
		},
		{
			name: "ordinary API key Responses", path: "/v1/responses",
			body: responses, authType: model.AuthTypeAPIKey,
			wantParts: `[{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			channel := testChannel{
				name: "codex-audio", upstreamProtocol: "codex", models: "gpt-test", authType: tc.authType,
			}
			if tc.authType == model.AuthTypeCodexOAuth {
				channel.oauthCredential = codexProxyTestCredential(t, "at-audio", "rt-audio", "account-audio", true)
			}
			if tc.override != "" {
				channel.customRequestRules = &model.CustomRequestRules{Body: []model.CustomBodyRule{
					{Action: model.RuleActionOverride, Path: "input.0.content.0.audio_url", Value: json.RawMessage(`"` + tc.override + `"`)},
				}}
			}
			requestBody := make(chan []byte, 1)
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read Codex request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				requestBody <- body
				if tc.path == "/v1/responses/compact" {
					if got := r.URL.Path; got != tc.path {
						t.Errorf("compact upstream path = %q, want %q", got, tc.path)
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"cmp-audio","object":"response.compaction","output":[{"type":"compaction","encrypted_content":"opaque"}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: "+`{"type":"response.completed","response":{"id":"resp-audio","model":"gpt-test","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
			}))
			env := setupProxyTestEnv(t, []testChannel{channel}, map[int]string{0: upstream.URL})
			res := doProxyRequest(t, env.engine, tc.path, json.RawMessage(tc.body), nil)
			if res.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", res.Code, res.Body.String())
			}
			select {
			case body := <-requestBody:
				assertCodexAudioParts(t, body, tc.wantParts)
			default:
				t.Fatal("upstream received no request")
			}
		})
	}
}

/**
 * @brief 验证原生 Codex OAuth WebSocket 的出站帧保留媒体顺序和已有音频 URL。
 * @param t 测试上下文。
 */
func TestProxyCodexInputAudioWebsocket(t *testing.T) {
	t.Parallel()
	requestBody := make(chan []byte, 1)
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade upstream websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, body, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("read upstream frame: %v", err)
			return
		}
		requestBody <- body
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-audio-ws","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`))
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "codex-audio-ws", upstreamProtocol: "codex", models: "gpt-test", websockets: true,
		authType: model.AuthTypeCodexOAuth, oauthCredential: codexProxyTestCredential(t, "at-audio-ws", "rt-audio-ws", "account-audio-ws", true),
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	request := `{"type":"response.create","model":"gpt-test","input":[{"type":"message","role":"user","content":[
		{"type":"input_text","text":"listen"},
		{"type":"input_audio","data":"SUQzBA==","format":" MP3 "},
		{"type":"input_image","image_url":"data:image/png;base64,AAAA"},
		{"type":"input_audio","input_audio":{"data":"DATA:audio/ogg;base64,T2dnUw=="}},
		{"type":"input_audio","audio_url":"https://media.example.test/source.wav","input_audio":{"data":"AAAA"}},
		{"type":"input_audio","input_audio":{"format":"wav"}}
	]}]}`
	if err := conn.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
		t.Fatalf("write downstream frame: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")
	assertCodexAudioParts(t, <-requestBody, `[
		{"type":"input_text","text":"listen"},
		{"type":"input_audio","audio_url":"data:audio/mpeg;base64,SUQzBA=="},
		{"type":"input_image","image_url":"data:image/png;base64,AAAA"},
		{"type":"input_audio","audio_url":"DATA:audio/ogg;base64,T2dnUw=="},
		{"type":"input_audio","audio_url":"https://media.example.test/source.wav","input_audio":{"data":"AAAA"}},
		{"type":"input_audio","input_audio":{"format":"wav"}}
	]`)
}

/**
 * @brief 核对出站请求中的第一条消息内容，包含媒体顺序及每个片段的完整结构。
 * @param t 测试上下文。
 * @param wire 上游收到的 JSON 请求。
 * @param wantJSON 期望的 content 数组。
 */
func assertCodexAudioParts(t *testing.T, wire []byte, wantJSON string) {
	t.Helper()
	content := gjson.GetBytes(wire, "input.0.content")
	var got, want []map[string]any
	if err := json.Unmarshal([]byte(content.Raw), &got); err != nil {
		t.Fatalf("decode upstream content: %v (wire = %s)", err, wire)
	}
	if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
		t.Fatalf("decode expected content: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("upstream content = %s, want %s", content.Raw, wantJSON)
	}
}
