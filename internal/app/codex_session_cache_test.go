package app

import (
	"cmp"
	"context"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	"ccLoad/internal/version"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func assertFieldOrder(t *testing.T, body string, fields ...string) {
	t.Helper()
	prev := -1
	for _, field := range fields {
		idx := strings.Index(body, field)
		if idx < 0 {
			t.Fatalf("field %s missing in %s", field, body)
		}
		if idx <= prev {
			t.Fatalf("field order broken at %s in %s", field, body)
		}
		prev = idx
	}
}

func resetCodexSessionCache() {
	codexSessionMu.Lock()
	codexSessionMap = make(map[string]codexSessionEntry)
	codexSessionMu.Unlock()
}

func TestResolveCodexSessionHint_AnthropicWithUserID(t *testing.T) {
	resetCodexSessionCache()

	rc := &requestContext{
		clientProtocol:   protocol.Anthropic,
		upstreamProtocol: protocol.Codex,
		originalModel:    "gpt-5-codex",
		originalBody:     []byte(`{"metadata":{"user_id":"abc123"}}`),
	}
	id1 := resolveCodexSessionHint(rc, nil, "", nil)
	if !uuidPattern.MatchString(id1) {
		t.Fatalf("expected UUID, got %q", id1)
	}
	// 相同 user_id 再次调用应返回同一 UUID（命中缓存）
	id2 := resolveCodexSessionHint(rc, nil, "", nil)
	if id1 != id2 {
		t.Fatalf("expected cached session id, got %q vs %q", id1, id2)
	}
}

func TestResolveCodexSessionHint_AnthropicDifferentModelsOrUsers(t *testing.T) {
	resetCodexSessionCache()

	mkCtx := func(model, userID string) *requestContext {
		return &requestContext{
			clientProtocol:   protocol.Anthropic,
			upstreamProtocol: protocol.Codex,
			originalModel:    model,
			originalBody:     []byte(`{"metadata":{"user_id":"` + userID + `"}}`),
		}
	}
	idA := resolveCodexSessionHint(mkCtx("m1", "u1"), nil, "", nil)
	idB := resolveCodexSessionHint(mkCtx("m1", "u2"), nil, "", nil)
	idC := resolveCodexSessionHint(mkCtx("m2", "u1"), nil, "", nil)
	if idA == idB || idA == idC || idB == idC {
		t.Fatalf("expected distinct UUIDs for distinct buckets; got %s %s %s", idA, idB, idC)
	}
}

func TestResolveCodexSessionHint_AnthropicMissingUserID(t *testing.T) {
	resetCodexSessionCache()

	rc := &requestContext{
		clientProtocol:   protocol.Anthropic,
		upstreamProtocol: protocol.Codex,
		originalBody:     []byte(`{}`),
	}
	if got := resolveCodexSessionHint(rc, nil, "", nil); got != "" {
		t.Fatalf("expected empty when metadata.user_id, session header and apiKey all missing, got %q", got)
	}

	// 头 X-Claude-Code-Session-Id 存在时优先于 apiKey
	h := http.Header{}
	h.Set("X-Claude-Code-Session-Id", "sid-1")
	s1 := resolveCodexSessionHint(rc, nil, "sk-abc", h)
	s2 := resolveCodexSessionHint(rc, nil, "sk-xyz", h)
	s3 := resolveCodexSessionHint(rc, nil, "sk-abc", nil)
	if !uuidPattern.MatchString(s1) {
		t.Fatalf("expected UUID from session header, got %q", s1)
	}
	if s1 != s2 {
		t.Fatalf("expected session-id to dominate apiKey, got %q vs %q", s1, s2)
	}
	if s1 == s3 {
		t.Fatalf("session-id UUID should differ from apiKey UUID")
	}

	// Claude Code 客户端无 user_id 且无 session 头时 fallback 到 apiKey 稳定 UUID
	a1 := resolveCodexSessionHint(rc, nil, "sk-abc", nil)
	a2 := resolveCodexSessionHint(rc, nil, "sk-abc", nil)
	b := resolveCodexSessionHint(rc, nil, "sk-xyz", nil)
	if !uuidPattern.MatchString(a1) {
		t.Fatalf("expected UUID fallback, got %q", a1)
	}
	if a1 != a2 {
		t.Fatalf("expected deterministic fallback UUID, got %q vs %q", a1, a2)
	}
	if a1 == b {
		t.Fatalf("expected different UUIDs for different apiKeys")
	}
}

func TestResolveCodexSessionHint_CodexPassthrough(t *testing.T) {
	rc := &requestContext{
		clientProtocol:   protocol.Codex,
		upstreamProtocol: protocol.Codex,
	}
	body := []byte(`{"prompt_cache_key":"existing-uuid","model":"gpt-5-codex"}`)
	if got := resolveCodexSessionHint(rc, body, "", nil); got != "existing-uuid" {
		t.Fatalf("expected passthrough prompt_cache_key, got %q", got)
	}

	if got := resolveCodexSessionHint(rc, []byte(`{"model":"x"}`), "", nil); got != "" {
		t.Fatalf("expected empty when codex body has no prompt_cache_key, got %q", got)
	}
}

func TestResolveCodexSessionHint_OpenAIDeterministic(t *testing.T) {
	rc := &requestContext{
		clientProtocol:   protocol.OpenAI,
		upstreamProtocol: protocol.Codex,
	}
	a1 := resolveCodexSessionHint(rc, nil, "sk-abc", nil)
	a2 := resolveCodexSessionHint(rc, nil, "sk-abc", nil)
	b := resolveCodexSessionHint(rc, nil, "sk-xyz", nil)
	if a1 == "" || !uuidPattern.MatchString(a1) {
		t.Fatalf("expected UUID for openai key, got %q", a1)
	}
	if a1 != a2 {
		t.Fatalf("expected deterministic UUID for same key, got %q vs %q", a1, a2)
	}
	if a1 == b {
		t.Fatalf("expected different UUIDs for different keys")
	}
	if got := resolveCodexSessionHint(rc, nil, "", nil); got != "" {
		t.Fatalf("expected empty for empty apiKey, got %q", got)
	}
}

func TestResolveCodexSessionHint_GenericSessionHeadersScopedToCaller(t *testing.T) {
	resetCodexSessionCache()
	mkCtx := func(client protocol.Protocol, tokenHash string, body string) *requestContext {
		return &requestContext{
			ctx:              withChannelRestrictionToken(context.Background(), tokenHash),
			clientProtocol:   client,
			upstreamProtocol: protocol.Codex,
			originalBody:     []byte(body),
		}
	}
	session := http.Header{}
	session.Set("X-Session-Id", "ses-1")
	affinity := http.Header{}
	affinity.Set("X-Session-Affinity", "ses-1")

	for _, client := range []protocol.Protocol{protocol.OpenAI, protocol.Anthropic} {
		rc := mkCtx(client, "token-a", `{}`)
		s1 := resolveCodexSessionHint(rc, nil, "sk-abc", session)
		s2 := resolveCodexSessionHint(rc, nil, "sk-xyz", session)
		if !uuidPattern.MatchString(s1) || s1 != s2 {
			t.Fatalf("%s: session header should dominate apiKey, got %q vs %q", client, s1, s2)
		}
		if s1 == resolveCodexSessionHint(rc, nil, "sk-abc", nil) {
			t.Fatalf("%s: session header UUID must differ from apiKey UUID", client)
		}
		if s1 == resolveCodexSessionHint(mkCtx(client, "token-b", `{}`), nil, "sk-abc", session) {
			t.Fatalf("%s: same session from another caller must not share a cache bucket", client)
		}
		if s1 == resolveCodexSessionHint(rc, nil, "sk-abc", affinity) {
			t.Fatalf("%s: X-Session-Id and X-Session-Affinity must not collide", client)
		}
	}

	claudeSession := session.Clone()
	claudeSession.Set("X-Claude-Code-Session-Id", "cc-1")
	rc := mkCtx(protocol.Anthropic, "token-a", `{}`)
	onlyClaude := http.Header{}
	onlyClaude.Set("X-Claude-Code-Session-Id", "cc-1")
	if got, want := resolveCodexSessionHint(rc, nil, "sk-abc", claudeSession), resolveCodexSessionHint(rc, nil, "sk-abc", onlyClaude); got != want {
		t.Fatalf("X-Claude-Code-Session-Id must take precedence, got %q want %q", got, want)
	}
	withUser := mkCtx(protocol.Anthropic, "token-a", `{"metadata":{"user_id":"u1"}}`)
	if got, want := resolveCodexSessionHint(withUser, nil, "", session), resolveCodexSessionHint(withUser, nil, "", nil); got != want {
		t.Fatalf("metadata.user_id must take precedence, got %q want %q", got, want)
	}
	if got := resolveCodexSessionHint(mkCtx(protocol.Codex, "token-a", `{}`), []byte(`{}`), "sk-abc", session); got != "" {
		t.Fatalf("Codex clients keep their own prompt_cache_key, got %q", got)
	}
}

func TestResolveCodexSessionHint_NonCodexUpstream(t *testing.T) {
	rc := &requestContext{
		clientProtocol:   protocol.Anthropic,
		upstreamProtocol: protocol.Anthropic,
		originalBody:     []byte(`{"metadata":{"user_id":"abc"}}`),
	}
	if got := resolveCodexSessionHint(rc, nil, "", nil); got != "" {
		t.Fatalf("expected empty when upstream is not Codex, got %q", got)
	}
}

func TestInjectCodexPromptCacheKey(t *testing.T) {
	body := []byte(`{"model":"gpt-5-codex","input":[]}`)
	out := injectCodexPromptCacheKey(body, "deadbeef")
	if readCodexPromptCacheKey(out) != "deadbeef" {
		t.Fatalf("expected prompt_cache_key injected, got %s", out)
	}

	// 已存在非空值时不覆盖
	preset := []byte(`{"prompt_cache_key":"kept","model":"x"}`)
	out2 := injectCodexPromptCacheKey(preset, "new")
	if readCodexPromptCacheKey(out2) != "kept" {
		t.Fatalf("expected existing prompt_cache_key preserved, got %s", out2)
	}

	// 空 body / 空 id / 非 JSON 原样返回
	if got := injectCodexPromptCacheKey(nil, "x"); got != nil {
		t.Fatalf("expected nil body preserved, got %s", got)
	}
	if got := injectCodexPromptCacheKey(body, ""); string(got) != string(body) {
		t.Fatalf("expected body unchanged for empty id")
	}
	raw := []byte(`not json`)
	if got := injectCodexPromptCacheKey(raw, "x"); string(got) != string(raw) {
		t.Fatalf("expected non-json body unchanged")
	}
}

func TestInjectCodexPromptCacheKey_PreservesExistingFieldOrder(t *testing.T) {
	body := []byte(`{"model":"gpt-5-codex","instructions":"keep this prefix","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],"stream":true}`)

	out := injectCodexPromptCacheKey(body, "stable-session")
	got := string(out)

	for _, want := range []string{`"model"`, `"instructions"`, `"input"`, `"stream"`, `"prompt_cache_key"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %s in injected body: %s", want, got)
		}
	}
	assertFieldOrder(t, got, `"model"`, `"instructions"`, `"input"`, `"stream"`, `"prompt_cache_key"`)
	if !strings.HasPrefix(got, `{"model":"gpt-5-codex","instructions":"keep this prefix","input":`) {
		t.Fatalf("prompt_cache_key injection reordered cache-sensitive prefix: %s", got)
	}
}

func TestExtractAnthropicUserID(t *testing.T) {
	cases := []struct {
		name string
		body []byte
		want string
	}{
		{"happy", []byte(`{"metadata":{"user_id":"  abc123  "}}`), "abc123"},
		{"missing metadata", []byte(`{"model":"x"}`), ""},
		{"missing user_id", []byte(`{"metadata":{}}`), ""},
		{"empty body", nil, ""},
		{"invalid json", []byte(`not json`), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractAnthropicUserID(tc.body); got != tc.want {
				t.Fatalf("want %q, got %q", tc.want, got)
			}
		})
	}
}

func TestBuildProxyRequest_CodexSessionInjection_Anthropic(t *testing.T) {
	resetCodexSessionCache()
	srv := newTestServer(&Server{})

	cfg := &model.Config{
		ID:   1,
		Name: "codex-ch",
		URLs: model.ChannelURLs{{URL: "https://api.example.com"}},
	}

	originalBody := []byte(`{"metadata":{"user_id":"claude-code-user-42"}}`)
	translatedBody := []byte(`{"model":"gpt-5-codex","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)

	reqCtx := &requestContext{
		ctx:              context.Background(),
		startTime:        time.Now(),
		clientProtocol:   protocol.Anthropic,
		upstreamProtocol: protocol.Codex,
		originalModel:    "gpt-5-codex",
		originalBody:     originalBody,
		translatedBody:   translatedBody,
	}

	req, err := srv.buildProxyRequest(
		reqCtx,
		cfg,
		"sk-test",
		http.MethodPost,
		translatedBody,
		http.Header{"Content-Type": []string{"application/json"}},
		"",
		"/v1/responses",
		cfg.GetURLs()[0],
	)
	if err != nil {
		t.Fatalf("buildProxyRequest failed: %v", err)
	}

	if sid := req.Header.Get("Session-Id"); sid != "" {
		t.Fatalf("cache hint became an execution session: %q", sid)
	}
	if req.Header.Get("Session_id") != "" || req.Header.Get("Conversation_id") != "" {
		t.Fatalf("legacy session headers were generated: %v", req.Header)
	}

	bodyReader, _ := req.GetBody()
	defer func() { _ = bodyReader.Close() }()
	buf := make([]byte, 4096)
	n, _ := bodyReader.Read(buf)
	if key := readCodexPromptCacheKey(buf[:n]); !uuidPattern.MatchString(key) {
		t.Fatalf("expected body prompt_cache_key, got %q", key)
	}
}

func TestBuildProxyRequest_CodexSessionInjection_NonCodexUpstreamSkipped(t *testing.T) {
	resetCodexSessionCache()
	srv := newTestServer(&Server{})

	cfg := &model.Config{
		ID:   1,
		Name: "anthropic-ch",
		URLs: model.ChannelURLs{{URL: "https://api.example.com"}},
	}

	reqCtx := &requestContext{
		ctx:              context.Background(),
		startTime:        time.Now(),
		clientProtocol:   protocol.Anthropic,
		upstreamProtocol: protocol.Anthropic,
		originalModel:    "claude-3",
		originalBody:     []byte(`{"metadata":{"user_id":"u1"}}`),
	}

	req, err := srv.buildProxyRequest(
		reqCtx,
		cfg,
		"sk-test",
		http.MethodPost,
		[]byte(`{"model":"claude-3"}`),
		http.Header{"Content-Type": []string{"application/json"}},
		"",
		"/v1/messages",
		cfg.GetURLs()[0],
	)
	if err != nil {
		t.Fatalf("buildProxyRequest failed: %v", err)
	}

	if got := req.Header.Get("Session_id"); got != "" {
		t.Fatalf("expected no Session_id for non-Codex upstream, got %q", got)
	}
}

func TestBuildProxyRequest_CodexSessionInjection_ClientHeaderNotOverwritten(t *testing.T) {
	resetCodexSessionCache()
	srv := newTestServer(&Server{})

	cfg := &model.Config{
		ID:   1,
		Name: "codex-ch",
		URLs: model.ChannelURLs{{URL: "https://api.example.com"}},
	}

	reqCtx := &requestContext{
		ctx:              context.Background(),
		startTime:        time.Now(),
		clientProtocol:   protocol.Codex,
		upstreamProtocol: protocol.Codex,
		originalModel:    "gpt-5-codex",
		originalBody:     []byte(`{"prompt_cache_key":"client-supplied","model":"gpt-5-codex"}`),
	}

	req, err := srv.buildProxyRequest(
		reqCtx,
		cfg,
		"sk-test",
		http.MethodPost,
		[]byte(`{"prompt_cache_key":"client-supplied","model":"gpt-5-codex"}`),
		http.Header{
			"Content-Type": []string{"application/json"},
			"Session-Id":   []string{"client-session"},
			"Session_id":   []string{"legacy-session"},
		},
		"",
		"/v1/responses",
		cfg.GetURLs()[0],
	)
	if err != nil {
		t.Fatalf("buildProxyRequest failed: %v", err)
	}

	if got := req.Header.Get("Session-Id"); got != "client-session" {
		t.Fatalf("expected client Session-Id preserved, got %q", got)
	}
	// 官方 Codex 只发 session-id/thread-id；下划线旧头不转发。
	if got := req.Header.Get("Session_id"); got != "" {
		t.Fatalf("legacy Session_id forwarded: %q", got)
	}
}

/**
 * @brief 验证 Codex HTTP 请求与原生 WebSocket 握手使用一致的身份和回合状态。
 * @param t 测试上下文。
 */
func TestBuildProxyRequest_CodexIdentityHeadersAndTurnState(t *testing.T) {
	cases := []struct {
		name     string
		url      string ///< 上游地址，空值为第三方中转
		authType string
		client   http.Header
		want     map[string]string
	}{
		{
			name: "official tui keeps identity",
			client: http.Header{
				"User-Agent": []string{"codex-tui/9.9.9"},
				"Originator": []string{"other-client"},
				"Version":    []string{"9.9.9"},
			},
			want: map[string]string{"User-Agent": "codex-tui/9.9.9", "Originator": "codex-tui", "Version": "9.9.9"},
		},
		{
			name: "codex exec preserves explicit version and pairs originator",
			client: http.Header{
				"User-Agent": []string{"codex_exec/0.177.1"},
				"Version":    []string{"0.177.1"},
			},
			want: map[string]string{"User-Agent": "codex_exec/0.177.1", "Originator": "codex_exec", "Version": "0.177.1"},
		},
		{
			name: "cli originator pairs with user agent and missing version stays absent",
			client: http.Header{
				"User-Agent": []string{"codex_cli_rs/0.150.0 (Ubuntu 22.4.0; x86_64) xterm-256color"},
				"Originator": []string{"other-client"},
			},
			want: map[string]string{
				"User-Agent": "codex_cli_rs/0.150.0 (Ubuntu 22.4.0; x86_64) xterm-256color",
				"Originator": "codex_cli_rs",
				"Version":    "",
			},
		},
		{
			name: "desktop originator pairs with user agent",
			client: http.Header{
				"User-Agent": []string{"Codex Desktop/0.150.0 (Mac OS 26.0.0; arm64)"},
				"Originator": []string{"Codex Desktop"},
				"Version":    []string{"0.150.0"},
			},
			want: map[string]string{
				"User-Agent": "Codex Desktop/0.150.0 (Mac OS 26.0.0; arm64)",
				"Originator": "Codex Desktop",
				"Version":    "0.150.0",
			},
		},
		{
			name: "older official version is not raised",
			client: http.Header{
				"User-Agent": []string{"codex_cli_rs/0.120.0"},
				"Originator": []string{"codex_cli_rs"},
				"Version":    []string{"0.120.0"},
			},
			want: map[string]string{"User-Agent": "codex_cli_rs/0.120.0", "Originator": "codex_cli_rs", "Version": "0.120.0"},
		},
		{
			name:   "third party client uses canonical identity",
			client: http.Header{"User-Agent": []string{"curl/8.0"}, "Originator": []string{"codex_cli_rs"}},
			want:   map[string]string{"User-Agent": codexUserAgent, "Originator": codexOriginator, "Version": codexVersion},
		},
		{
			name:   "official API keeps third party identity",
			url:    "https://api.openai.com",
			client: http.Header{"User-Agent": []string{"curl/8.0"}, "Originator": []string{"codex_cli_rs"}},
			want:   map[string]string{"User-Agent": "curl/8.0", "Originator": "", "Version": ""},
		},
		{
			name:   "official API without client identity uses ccLoad",
			url:    "https://api.openai.com",
			client: http.Header{},
			want:   map[string]string{"User-Agent": "ccLoad/" + version.Version, "Originator": "", "Version": ""},
		},
		{
			name: "official API strips Originator from real Codex client",
			url:  "https://api.openai.com",
			client: http.Header{
				"User-Agent": []string{"codex_exec/0.177.1"},
				"Originator": []string{"codex_exec"},
				"Version":    []string{"0.177.1"},
			},
			want: map[string]string{"User-Agent": "codex_exec/0.177.1", "Originator": "", "Version": "0.177.1"},
		},
		{
			name:     "OAuth pairs originator with official client",
			url:      "https://chatgpt.com/backend-api/codex",
			authType: model.AuthTypeCodexOAuth,
			client: http.Header{
				"User-Agent": []string{"codex_exec/0.177.1"},
				"Originator": []string{"other-client"},
			},
			want: map[string]string{"User-Agent": "codex_exec/0.177.1", "Originator": "codex_exec", "Version": ""},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetCodexSessionCache()
			srv := newTestServer(&Server{})

			cfg := &model.Config{
				ID:       1,
				Name:     "codex-ch",
				AuthType: tc.authType,
				URLs:     model.ChannelURLs{{URL: cmp.Or(tc.url, "https://api.example.com")}},
			}
			reqCtx := &requestContext{
				ctx:              context.Background(),
				startTime:        time.Now(),
				clientProtocol:   protocol.Codex,
				upstreamProtocol: protocol.Codex,
				originalModel:    "gpt-5-codex",
				originalBody:     []byte(`{"model":"gpt-5-codex","input":[]}`),
			}
			client := tc.client.Clone()
			client.Set("X-Codex-Turn-State", "turn-state-token")

			req, err := srv.buildProxyRequest(
				reqCtx,
				cfg,
				"sk-test",
				http.MethodPost,
				reqCtx.originalBody,
				client,
				"",
				"/v1/responses",
				cfg.GetURLs()[0],
			)
			if err != nil {
				t.Fatalf("buildProxyRequest failed: %v", err)
			}

			want := maps.Clone(tc.want)
			want["X-Codex-Turn-State"] = "turn-state-token"
			wsHeaders := req.Header.Clone()
			prepareCodexWebsocketInputHeaders(wsHeaders, client, cfg.HeaderRules())
			for transport, headers := range map[string]http.Header{
				"HTTP":      req.Header,
				"WebSocket": codexWebsocketHeaders(wsHeaders),
			} {
				for name, value := range want {
					if got := headers.Get(name); got != value {
						t.Errorf("%s %s = %q, want %q", transport, name, got, value)
					}
				}
			}
		})
	}
}
