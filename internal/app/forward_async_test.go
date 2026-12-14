package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	"ccLoad/internal/util"

	"github.com/bytedance/sonic"
	"github.com/tidwall/gjson"
)

func mustBuildTestTransformPlan(t testing.TB, _ *model.Config, body []byte) protocol.TransformPlan {
	t.Helper()

	const requestPath = "/v1/messages"
	modelName := extractModelFromPath(requestPath)
	if modelName == "" {
		var reqModel struct {
			Model string `json:"model"`
		}
		_ = sonic.Unmarshal(body, &reqModel)
		modelName = reqModel.Model
	}

	plan, err := protocol.BuildTransformPlan(
		detectClientProtocolFromPath(requestPath),
		detectClientProtocolFromPath(requestPath),
		requestPath,
		requestPath,
		body,
		body,
		modelName,
		modelName,
		isStreamingRequest(requestPath, body),
	)
	if err != nil {
		t.Fatalf("BuildTransformPlan failed: %v", err)
	}
	return plan
}

// forwardOnceAsync 走 HTTP 路径（非原生 Codex WebSocket、无回放覆盖）的单次转发。
func (s *Server) forwardOnceAsync(ctx context.Context, cfg *model.Config, apiKey string, method string, plan protocol.TransformPlan, hdr http.Header, rawQuery string, baseURL string, w http.ResponseWriter, observer *ForwardObserver) (*fwResult, float64, error) {
	return s.forwardOnceAsyncWithNativeCodexWebsocket(
		ctx, cfg, apiKey, method, plan, hdr, rawQuery, baseURL, w, observer, nil, "", nil,
		false, upstreamWireAliases{}, false,
	)
}

// TestIsStreamingRequest 测试流式请求识别（body stream 字段与 Gemini 流式路径）
func TestIsStreamingRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		requestPath   string
		body          []byte
		wantStreaming bool
	}{
		{
			name:          "body-stream-true",
			requestPath:   "/v1/messages",
			body:          []byte(`{"stream":true}`),
			wantStreaming: true,
		},
		{
			name:          "body-stream-false",
			requestPath:   "/v1/messages",
			body:          []byte(`{"stream":false}`),
			wantStreaming: false,
		},
		{
			name:          "Gemini流式-路径识别",
			requestPath:   "/v1beta/models/gemini:streamGenerateContent",
			body:          []byte(`{}`),
			wantStreaming: true,
		},
	}

	for _, tt := range tests {
		if got := isStreamingRequest(tt.requestPath, tt.body); got != tt.wantStreaming {
			t.Errorf("%s: isStreamingRequest = %v, want %v", tt.name, got, tt.wantStreaming)
		}
	}
}

// TestBuildProxyRequest 测试请求构建
func TestBuildProxyRequest(t *testing.T) {
	t.Parallel()
	srv := newTestServer(&Server{})

	cfg := &model.Config{
		ID:   1,
		Name: "test",
		URLs: model.ChannelURLs{{URL: "https://api.example.com"}},
	}

	reqCtx := &requestContext{
		ctx:       context.Background(),
		startTime: time.Now(),
	}

	req, err := srv.buildProxyRequest(
		reqCtx,
		cfg,
		"sk-test-key",
		http.MethodPost,
		[]byte(`{"model":"claude-3"}`),
		http.Header{"User-Agent": []string{"test"}},
		"",
		"/v1/messages",
		cfg.GetURLs()[0],
	)

	if err != nil {
		t.Fatalf("buildProxyRequest failed: %v", err)
	}

	// 验证 URL
	if req.URL.String() != "https://api.example.com/v1/messages" {
		t.Errorf("URL = %s, want https://api.example.com/v1/messages", req.URL.String())
	}

	// 验证认证头
	if req.Header.Get("x-api-key") != "sk-test-key" {
		t.Errorf("x-api-key = %s, want sk-test-key", req.Header.Get("x-api-key"))
	}

	// 验证请求头复制
	if req.Header.Get("User-Agent") != "test" {
		t.Errorf("User-Agent not copied")
	}
}

func TestBuildProxyRequest_ExactURLMarkerSkipsEndpointPath(t *testing.T) {
	t.Parallel()
	srv := newTestServer(&Server{})

	cfg := &model.Config{
		ID:   1,
		Name: "test",
		URLs: channelURLsForTest("https://api.example.com/custom/messages#"),
	}

	reqCtx := &requestContext{
		ctx:       context.Background(),
		startTime: time.Now(),
	}

	req, err := srv.buildProxyRequest(
		reqCtx,
		cfg,
		"sk-test-key",
		http.MethodPost,
		[]byte(`{"model":"claude-3"}`),
		http.Header{"User-Agent": []string{"test"}},
		"beta=true&key=should-not-leak",
		"/v1/messages",
		cfg.GetURLs()[0],
	)
	if err != nil {
		t.Fatalf("buildProxyRequest failed: %v", err)
	}

	if req.URL.String() != "https://api.example.com/custom/messages?beta=true" {
		t.Fatalf("URL = %s, want https://api.example.com/custom/messages?beta=true", req.URL.String())
	}
}

// TestBuildProxyRequest_RebuildsClaudeCodeWireForAnthropicMessagesUpstream 守住
// Claude Code CLI 指纹路径的 header 契约：Anthropic Messages 上游的请求头由网关
// 整体重建，调用方声明的 anthropic-beta 不透传——否则 body 已按 CLI 形态重写，
// header 却还是调用方的旧能力集，两边必然对不上。
func TestBuildProxyRequest_RebuildsClaudeCodeWireForAnthropicMessagesUpstream(t *testing.T) {
	t.Parallel()
	srv := newTestServer(&Server{})

	cfg := &model.Config{
		ID:   1,
		Name: "openai-compatible-anthropic",
		URLs: model.ChannelURLs{{URL: "https://api.example.com"}},
	}

	reqCtx := &requestContext{
		ctx:              context.Background(),
		startTime:        time.Now(),
		clientProtocol:   protocol.Anthropic,
		upstreamProtocol: protocol.Anthropic,
		transformPlan: protocol.TransformPlan{
			ClientProtocol:   protocol.Anthropic,
			UpstreamProtocol: protocol.Anthropic,
			UpstreamPath:     "/v1/messages",
		},
	}

	req, err := srv.buildProxyRequest(
		reqCtx,
		cfg,
		"sk-test-key",
		http.MethodPost,
		[]byte(`{"model":"claude-3"}`),
		http.Header{
			"anthropic-version": []string{"2023-06-01"},
			"anthropic-beta":    []string{"messages-2023-12-15"},
		},
		"",
		"/v1/messages",
		cfg.GetURLs()[0],
	)
	if err != nil {
		t.Fatalf("buildProxyRequest failed: %v", err)
	}

	if got := headerValueFold(req.Header, "anthropic-version"); got != "2023-06-01" {
		t.Fatalf("anthropic-version = %q, want rebuilt Claude Code wire header", got)
	}
	betas := headerValueFold(req.Header, "anthropic-beta")
	if strings.Contains(betas, "messages-2023-12-15") || !strings.Contains(betas, "claude-code-20250219") {
		t.Fatalf("anthropic-beta = %q, want rebuilt Claude Code beta set", betas)
	}
	if got := headerValueFold(req.Header, "User-Agent"); got != "claude-cli/"+anthropicCLIVersion+" (external, cli)" {
		t.Fatalf("User-Agent = %q, want Claude Code CLI fingerprint", got)
	}
	if got := req.URL.Query().Get("beta"); got != "true" {
		t.Fatalf("upstream URL = %q, want ?beta=true (real Claude Code 2.1.220+ always sends it, API Key channel included)", req.URL.String())
	}
}

func TestBuildProxyRequest_KeepsCustomHeaderRulesOnClaudeCodeWire(t *testing.T) {
	t.Parallel()
	srv := newTestServer(&Server{})

	cfg := &model.Config{
		ID:   1,
		Name: "anthropic-with-header-rules",
		URLs: model.ChannelURLs{{URL: "https://api.example.com"}},
		CustomRequestRules: &model.CustomRequestRules{Headers: []model.CustomHeaderRule{
			{Action: model.RuleActionOverride, Name: "X-Gateway-Tag", Value: "ccload"},
			{Action: model.RuleActionOverride, Name: "User-Agent", Value: "custom-agent"},
			{Action: model.RuleActionAppend, Name: "Anthropic-Beta", Value: "context-1m-2025-08-07"},
			{Action: model.RuleActionRemove, Name: "Anthropic-Beta", Value: "claude-code-20250219"},
			{Action: model.RuleActionOverride, Name: "X-Api-Key", Value: "hijack"},
		}},
	}

	reqCtx := &requestContext{
		ctx:              context.Background(),
		startTime:        time.Now(),
		clientProtocol:   protocol.Anthropic,
		upstreamProtocol: protocol.Anthropic,
		transformPlan: protocol.TransformPlan{
			ClientProtocol:   protocol.Anthropic,
			UpstreamProtocol: protocol.Anthropic,
			UpstreamPath:     "/v1/messages",
		},
	}

	req, err := srv.buildProxyRequest(
		reqCtx, cfg, "sk-test-key", http.MethodPost,
		[]byte(`{"model":"claude-3","messages":[{"role":"user","content":"hi"}]}`),
		http.Header{"anthropic-version": []string{"2023-06-01"}},
		"", "/v1/messages", cfg.GetURLs()[0],
	)
	if err != nil {
		t.Fatalf("buildProxyRequest failed: %v", err)
	}

	// 指纹路径清空并重建了整个请求头，规则必须在重建之后仍然生效。
	if got := headerValueFold(req.Header, "X-Gateway-Tag"); got != "ccload" {
		t.Fatalf("X-Gateway-Tag = %q, want the custom rule to survive the wire rebuild", got)
	}
	if got := headerValueFold(req.Header, "User-Agent"); got != "custom-agent" {
		t.Fatalf("User-Agent = %q, want the custom rule to override the CLI fingerprint", got)
	}
	// append 产生独立的一条头值（applyHeaderRules 既有语义），断言要看全部值。
	var betaValues []string
	for name, values := range req.Header {
		if strings.EqualFold(name, "anthropic-beta") {
			betaValues = append(betaValues, values...)
		}
	}
	betas := strings.Join(betaValues, ", ")
	if strings.Contains(betas, "claude-code-20250219") || !strings.Contains(betas, "context-1m-2025-08-07") {
		t.Fatalf("anthropic-beta = %q, want the remove/append rules applied", betas)
	}
	if strings.Count(betas, "context-1m-2025-08-07") != 1 {
		t.Fatalf("anthropic-beta = %q, append rule must not run twice", betas)
	}
	// 认证头黑名单在该路径上同样不可被规则改写。
	if got := headerValueFold(req.Header, "x-api-key"); got != "sk-test-key" {
		t.Fatalf("x-api-key = %q, want the auth header protected from custom rules", got)
	}
}

func TestBuildProxyRequest_AnyrouterMergesContext1mIntoClaudeCodeBeta(t *testing.T) {
	t.Parallel()
	srv := newTestServer(&Server{})
	cfg := anyrouterAnthropicCfg()
	reqCtx := &requestContext{
		ctx:              context.Background(),
		startTime:        time.Now(),
		clientProtocol:   protocol.Anthropic,
		upstreamProtocol: protocol.Anthropic,
		transformPlan: protocol.TransformPlan{
			ClientProtocol:   protocol.Anthropic,
			UpstreamProtocol: protocol.Anthropic,
			UpstreamPath:     "/v1/messages",
		},
	}

	req, err := srv.buildProxyRequest(
		reqCtx, cfg, "sk-test-key", http.MethodPost,
		[]byte(`{"model":"claude-3","messages":[{"role":"user","content":"hi"}]}`),
		http.Header{"anthropic-version": []string{"2023-06-01"}},
		"", "/v1/messages", cfg.GetURLs()[0],
	)
	if err != nil {
		t.Fatalf("buildProxyRequest failed: %v", err)
	}

	var keys []string
	var values []string
	for name, vs := range req.Header {
		if strings.EqualFold(name, "anthropic-beta") {
			keys = append(keys, name)
			values = append(values, vs...)
		}
	}
	if len(keys) != 1 {
		t.Fatalf("anthropic-beta keys = %v, want exactly one map key", keys)
	}
	betas := strings.Join(values, ",")
	if !strings.Contains(betas, "claude-code-20250219") || !strings.Contains(betas, "context-1m-2025-08-07") {
		t.Fatalf("anthropic-beta = %q, want CLI betas plus context-1m", betas)
	}
}

func TestBuildProxyRequest_KeepsCustomHeaderRulesOnAntigravityWire(t *testing.T) {
	t.Parallel()
	srv := newTestServer(&Server{})
	cfg := &model.Config{
		ID:                     1,
		Name:                   "antigravity",
		AuthType:               model.AuthTypeAntigravityOAuth,
		AntigravityAccessToken: "at-gravity",
		AntigravityProjectID:   "gravity-project",
		URLs:                   model.ChannelURLs{{URL: "https://daily-cloudcode-pa.googleapis.com"}},
		CustomRequestRules: &model.CustomRequestRules{Headers: []model.CustomHeaderRule{
			{Action: model.RuleActionOverride, Name: "X-Configured", Value: "kept"},
			{Action: model.RuleActionOverride, Name: "Authorization", Value: "Bearer hijack"},
		}},
	}
	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	reqCtx := &requestContext{
		ctx:              context.Background(),
		startTime:        time.Now(),
		clientProtocol:   protocol.Gemini,
		upstreamProtocol: protocol.Gemini,
		transformPlan: protocol.TransformPlan{
			ClientProtocol:   protocol.Gemini,
			UpstreamProtocol: protocol.Gemini,
			UpstreamPath:     "/v1beta/models/gemini-3-flash:generateContent",
			OriginalBody:     body,
		},
	}

	req, err := srv.buildProxyRequest(
		reqCtx, cfg, "unused", http.MethodPost, body,
		http.Header{"Content-Type": []string{"application/json"}},
		"", "/v1beta/models/gemini-3-flash:generateContent", cfg.GetURLs()[0],
	)
	if err != nil {
		t.Fatalf("buildProxyRequest failed: %v", err)
	}
	if got := headerValueFold(req.Header, "X-Configured"); got != "kept" {
		t.Fatalf("X-Configured = %q, want the custom rule to survive the Antigravity header rebuild", got)
	}
	if got := headerValueFold(req.Header, "Authorization"); got != "Bearer at-gravity" {
		t.Fatalf("Authorization = %q, want the auth header protected from custom rules", got)
	}
}

func TestBuildProxyRequest_AuthHeadersUseRuntimeUpstreamProtocol(t *testing.T) {
	t.Parallel()
	srv := newTestServer(&Server{})

	cfg := &model.Config{
		ID:   1,
		Name: "anthropic-channel-openai-upstream",
		URLs: model.ChannelURLs{{URL: "https://api.example.com"}},
	}

	reqCtx := &requestContext{
		ctx:              context.Background(),
		startTime:        time.Now(),
		clientProtocol:   protocol.OpenAI,
		upstreamProtocol: protocol.OpenAI,
		transformPlan: protocol.TransformPlan{
			ClientProtocol:   protocol.OpenAI,
			UpstreamProtocol: protocol.OpenAI,
			UpstreamPath:     "/custom/responses",
		},
	}

	req, err := srv.buildProxyRequest(
		reqCtx,
		cfg,
		"sk-test-key",
		http.MethodPost,
		[]byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`),
		http.Header{"Content-Type": []string{"application/json"}},
		"",
		"/custom/responses",
		cfg.GetURLs()[0],
	)
	if err != nil {
		t.Fatalf("buildProxyRequest failed: %v", err)
	}

	if got := req.Header.Get("Authorization"); got != "Bearer sk-test-key" {
		t.Fatalf("Authorization = %q, want OpenAI bearer auth", got)
	}
	if got := req.Header.Get("x-api-key"); got != "sk-test-key" {
		t.Fatalf("x-api-key = %q, want OpenAI upstream API key header", got)
	}
	if got := req.Header.Get("x-goog-api-key"); got != "" {
		t.Fatalf("x-goog-api-key = %q, want absent for runtime OpenAI upstream", got)
	}
}

func TestBuildProxyRequest_AddsAnthropicVersionForRuntimeAnthropicUpstream(t *testing.T) {
	t.Parallel()
	srv := newTestServer(&Server{})

	cfg := &model.Config{
		ID:   1,
		Name: "openai-to-anthropic",
		URLs: model.ChannelURLs{{URL: "https://api.example.com"}},
	}

	reqCtx := &requestContext{
		ctx:              context.Background(),
		startTime:        time.Now(),
		clientProtocol:   protocol.OpenAI,
		upstreamProtocol: protocol.Anthropic,
		transformPlan: protocol.TransformPlan{
			ClientProtocol:   protocol.OpenAI,
			UpstreamProtocol: protocol.Anthropic,
			UpstreamPath:     "/v1/messages",
		},
	}

	req, err := srv.buildProxyRequest(
		reqCtx,
		cfg,
		"sk-test-key",
		http.MethodPost,
		[]byte(`{"model":"claude-3","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`),
		http.Header{
			"Accept":       []string{"*/*"},
			"Content-Type": []string{"application/json"},
			"User-Agent":   []string{"Bun/1.3.14"},
		},
		"",
		"/v1/messages",
		cfg.GetURLs()[0],
	)
	if err != nil {
		t.Fatalf("buildProxyRequest failed: %v", err)
	}

	if got := headerValueFold(req.Header, "anthropic-version"); got != "2023-06-01" {
		t.Fatalf("anthropic-version = %q, want %q", got, "2023-06-01")
	}
}

// TestHandleRequestError 测试错误处理
func TestHandleRequestError(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)

	cfg := &model.Config{ID: 1}

	tests := []struct {
		name         string
		err          error
		isStreaming  bool
		wantContains string
	}{
		{
			name:         "超时错误-流式请求",
			err:          context.DeadlineExceeded,
			isStreaming:  true,
			wantContains: "upstream timeout",
		},
		{
			name:         "超时错误-非流式请求",
			err:          context.DeadlineExceeded,
			isStreaming:  false,
			wantContains: "context deadline exceeded",
		},
		{
			name:         "其他网络错误",
			err:          &net.OpError{Op: "dial", Err: &net.DNSError{}},
			isStreaming:  false,
			wantContains: "dial",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reqCtx := &requestContext{
				startTime:   time.Now(),
				isStreaming: tt.isStreaming,
			}

			result, duration, err := srv.handleRequestError(reqCtx, cfg, tt.err)

			if err == nil {
				t.Error("expected error, got nil")
			}

			if !strings.Contains(err.Error(), tt.wantContains) {
				t.Errorf("error = %v, should contain %s", err, tt.wantContains)
			}

			// status 必须是合法的HTTP语义值（或内部状态码596-599），不应出现负值。
			if result.Status <= 0 {
				t.Errorf("unexpected non-positive status code: %d", result.Status)
			}
			if result.Status < 100 || result.Status > 999 {
				t.Errorf("unexpected status code range: %d", result.Status)
			}

			if duration < 0 {
				t.Error("duration should be >= 0")
			}
		})
	}
}

/**
 * @brief 验证异步转发成功及认证失败，成功请求必须记录首字节且总耗时非负
 * @param t 测试上下文
 */
func TestForwardOnceAsync_Integration(t *testing.T) {
	t.Parallel()
	// 创建测试服务器
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 验证认证头
		// Claude Code CLI 指纹路径写的是原样小写头名，进程内测试传输不做 canonical 化。
		if headerValueFold(r.Header, "x-api-key") != "sk-test" {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}

		// 成功响应
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"id":"test","model":"claude-3"}`))
	}))
	defer upstream.Close()

	// 创建代理服务器
	srv := newInMemoryServer(t)

	cfg := &model.Config{
		ID:   1,
		Name: "test",
		URLs: model.ChannelURLs{{URL: upstream.URL}},
	}

	// 测试成功请求
	t.Run("成功请求", func(t *testing.T) {
		recorder := newRecorder()
		result, duration, err := srv.forwardOnceAsync(
			context.Background(),
			cfg,
			"sk-test", // 正确的key
			http.MethodPost,
			mustBuildTestTransformPlan(t, cfg, []byte(`{"model":"claude-3"}`)),
			http.Header{},
			"",
			cfg.GetURLs()[0],
			recorder,
			nil, // observer
		)

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if result.Status != 200 {
			t.Errorf("status = %d, want 200", result.Status)
		}

		// 总耗时是实际测量值，同一时钟刻度内完成时允许为零。
		if duration < 0 {
			t.Error("duration should be >= 0")
		}

		if result.FirstByteTime <= 0 {
			t.Error("firstByteTime should be > 0")
		}
	})

	// 测试认证失败
	t.Run("认证失败", func(t *testing.T) {
		recorder := newRecorder()
		result, _, err := srv.forwardOnceAsync(
			context.Background(),
			cfg,
			"sk-wrong", // 错误的key
			http.MethodPost,
			mustBuildTestTransformPlan(t, cfg, []byte(`{"model":"claude-3"}`)),
			http.Header{},
			"",
			cfg.GetURLs()[0],
			recorder,
			nil, // observer
		)

		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if result.Status != 401 {
			t.Errorf("status = %d, want 401", result.Status)
		}

		if !strings.Contains(string(result.Body), "unauthorized") {
			t.Error("response should contain 'unauthorized'")
		}
	})
}

func TestForwardOnceAsync_UsesTransformPlanUpstreamPathAndBody(t *testing.T) {
	t.Parallel()
	var gotPath string
	var gotBody string
	originalBody := []byte(`{"model":"alias-model","messages":[{"role":"user","content":"hi"}]}`)
	rawResponseBody := `{"candidates":[{"content":{"parts":[{"text":"ok"}]}}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2},"modelVersion":"gemini-2.5-pro"}`

	srv := newInMemoryServer(t)
	srv.configService.mu.Lock()
	srv.configService.cache["debug_log_enabled"] = &model.SystemSetting{Key: "debug_log_enabled", Value: "true"}
	srv.configService.mu.Unlock()
	srv.client = &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			rawBody, _ := io.ReadAll(r.Body)
			gotPath = r.URL.Path
			gotBody = string(rawBody)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type":     []string{"application/x-gemini+json"},
					"X-Upstream-Trace": []string{"raw-response"},
				},
				Body: io.NopCloser(strings.NewReader(rawResponseBody)),
			}, nil
		}),
	}
	cfg := &model.Config{
		ID:   1,
		Name: "gemini",
		URLs: model.ChannelURLs{{URL: "https://gemini-upstream.example.com"}},
	}

	plan, err := protocol.BuildTransformPlan(
		protocol.OpenAI,
		protocol.Gemini,
		"/v1/chat/completions",
		"/v1/chat/completions",
		originalBody,
		[]byte(`{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"}]}`),
		"alias-model",
		"gemini-2.5-pro",
		false,
	)
	if err != nil {
		t.Fatalf("BuildTransformPlan failed: %v", err)
	}

	clientHeaders := http.Header{
		"Content-Type":   []string{"application/json"},
		"X-Client-Trace": []string{"original-request"},
	}
	recorder := newRecorder()
	result, _, err := srv.forwardOnceAsync(
		context.Background(),
		cfg,
		"sk-test",
		http.MethodPost,
		plan,
		clientHeaders,
		"",
		cfg.GetURLs()[0],
		recorder,
		nil,
	)
	if err != nil {
		t.Fatalf("forwardOnceAsync error = %v", err)
	}
	if result.Status != http.StatusOK {
		t.Fatalf("expected 200, got %d", result.Status)
	}
	if gotPath != "/v1beta/models/gemini-2.5-pro:generateContent" {
		t.Fatalf("expected transformed path from plan, got %s", gotPath)
	}
	if !strings.Contains(gotBody, `"contents"`) {
		t.Fatalf("expected transformed request body from plan, got %s", gotBody)
	}
	if result.DebugData == nil {
		t.Fatal("expected debug data")
	}
	if !result.DebugData.ProtocolTransformed {
		t.Fatal("debug data should mark local protocol transform")
	}
	if string(result.DebugData.OriginalReqBody) != string(originalBody) {
		t.Fatalf("original request body=%s, want %s", result.DebugData.OriginalReqBody, originalBody)
	}
	if result.DebugData.OriginalReqURL != "/v1/chat/completions" {
		t.Fatalf("original request URL=%q, want /v1/chat/completions", result.DebugData.OriginalReqURL)
	}
	if got := gjson.Get(result.DebugData.OriginalReqHeaders, "X-Client-Trace").String(); got != "original-request" {
		t.Fatalf("original request header=%q, want original-request; headers=%s", got, result.DebugData.OriginalReqHeaders)
	}
	if string(result.DebugData.ReqBody) != gotBody {
		t.Fatalf("translated request body=%s, want emitted body %s", result.DebugData.ReqBody, gotBody)
	}
	if string(result.DebugData.RespBody) != rawResponseBody {
		t.Fatalf("original response body=%s, want %s", result.DebugData.RespBody, rawResponseBody)
	}
	if got := gjson.GetBytes(result.DebugData.TranslatedRespBody, "choices.0.message.content").String(); got != "ok" {
		t.Fatalf("translated response content=%q, want ok; body=%s", got, result.DebugData.TranslatedRespBody)
	}
	if result.DebugData.TranslatedRespStatus != http.StatusOK {
		t.Fatalf("translated response status=%d, want 200", result.DebugData.TranslatedRespStatus)
	}
	if got := gjson.Get(result.DebugData.TranslatedRespHeaders, "Content-Type").String(); got != "application/json" {
		t.Fatalf("translated response content type=%q, want application/json; headers=%s", got, result.DebugData.TranslatedRespHeaders)
	}
	if got := gjson.Get(result.DebugData.RespHeaders, "Content-Type").String(); got != "application/x-gemini+json" {
		t.Fatalf("raw response content type=%q, want application/x-gemini+json; headers=%s", got, result.DebugData.RespHeaders)
	}
}

func TestForwardOnceAsync_CodexSessionInjectionUsesFinalBodyForDebug(t *testing.T) {
	t.Parallel()
	resetCodexSessionCache()

	var gotSessionID string
	var gotBody []byte

	srv := newInMemoryServer(t)
	srv.configService.mu.Lock()
	srv.configService.cache["debug_log_enabled"] = &model.SystemSetting{Key: "debug_log_enabled", Value: "true"}
	srv.configService.mu.Unlock()
	srv.client = &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			gotSessionID = r.Header.Get("Session-Id")
			gotBody, _ = io.ReadAll(r.Body)
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":"boom"}`)),
			}, nil
		}),
	}

	cfg := &model.Config{
		ID:   1,
		Name: "codex-upstream",
		URLs: model.ChannelURLs{{URL: "https://codex-upstream.example.com"}},
	}
	originalBody := []byte(`{"model":"claude-3-5-sonnet","metadata":{"user_id":"claude-code-user-42"},"system":[{"type":"text","text":"be careful"}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`)
	plan, err := protocol.BuildTransformPlan(
		protocol.Anthropic,
		protocol.Codex,
		"/v1/messages",
		"/v1/messages",
		originalBody,
		originalBody,
		"claude-3-5-sonnet",
		"gpt-5-codex",
		false,
	)
	if err != nil {
		t.Fatalf("BuildTransformPlan failed: %v", err)
	}

	recorder := newRecorder()
	result, _, err := srv.forwardOnceAsync(
		context.Background(),
		cfg,
		"sk-test",
		http.MethodPost,
		plan,
		http.Header{"Content-Type": []string{"application/json"}},
		"",
		cfg.GetURLs()[0],
		recorder,
		nil,
	)
	if err != nil {
		t.Fatalf("forwardOnceAsync error = %v", err)
	}
	if gotSessionID != "" {
		t.Fatalf("cache hint became an execution session: %q", gotSessionID)
	}
	if key := readCodexPromptCacheKey(gotBody); !uuidPattern.MatchString(key) {
		t.Fatalf("prompt_cache_key missing or invalid: %q; body=%s", key, gotBody)
	}
	assertFieldOrder(t, string(gotBody), `"model"`, `"instructions"`, `"input"`, `"prompt_cache_key"`)
	if result.DebugData == nil {
		t.Fatal("expected debug data")
	}
	if string(result.DebugData.ReqBody) != string(gotBody) {
		t.Fatalf("debug body does not match final upstream body:\ndebug=%s\nsent=%s", result.DebugData.ReqBody, gotBody)
	}
	if !result.DebugData.ProtocolTransformed || string(result.DebugData.OriginalReqBody) != string(originalBody) {
		t.Fatalf("debug data lost local transform request bodies: %+v", result.DebugData)
	}
	if got := gjson.GetBytes(result.DebugData.RespBody, "error").String(); got != "boom" {
		t.Fatalf("original error response=%q, want boom; body=%s", got, result.DebugData.RespBody)
	}
	if len(result.DebugData.TranslatedRespBody) != 0 {
		t.Fatalf("failed upstream response was not translated, got translated body=%s", result.DebugData.TranslatedRespBody)
	}
}

func TestForwardOnceAsync_CodexStaticKeyUsesDedicatedHeaderContract(t *testing.T) {
	t.Parallel()
	var gotHeaders http.Header
	srv := newInMemoryServer(t)
	srv.client = &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			gotHeaders = r.Header.Clone()
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":"boom"}`)),
			}, nil
		}),
	}

	cfg := &model.Config{
		ID:   1,
		Name: "codex-static",
		URLs: model.ChannelURLs{{URL: "https://codex-upstream.example.com"}},
		CustomRequestRules: &model.CustomRequestRules{Headers: []model.CustomHeaderRule{
			{Action: model.RuleActionOverride, Name: "Authorization", Value: "Bearer configured-attacker"},
			{Action: model.RuleActionOverride, Name: "User-Agent", Value: "configured-attacker"},
			{Action: model.RuleActionOverride, Name: "X-Configured", Value: "kept"},
		}},
	}
	body := []byte(`{"model":"gpt-5.4","stream":false,"prompt_cache_key":"session-1","input":[]}`)
	plan, err := protocol.BuildTransformPlan(
		protocol.Codex,
		protocol.Codex,
		"/v1/responses",
		"/v1/responses",
		body,
		body,
		"gpt-5.4",
		"gpt-5.4",
		false,
	)
	if err != nil {
		t.Fatalf("BuildTransformPlan failed: %v", err)
	}

	_, _, err = srv.forwardOnceAsync(
		context.Background(),
		cfg,
		"sk-static",
		http.MethodPost,
		plan,
		http.Header{
			"Accept":                                 []string{"application/problem+json"},
			"Authorization":                          []string{"Bearer client-attacker"},
			"Content-Type":                           []string{"text/plain"},
			"Originator":                             []string{"client-attacker"},
			"User-Agent":                             []string{"client-attacker"},
			"Version":                                []string{"1.2.3"},
			"X-Api-Key":                              []string{"client-attacker"},
			"X-Arbitrary-Client":                     []string{"drop-me"},
			"X-Client-Request-Id":                    []string{"request-1"},
			"X-Codex-Beta-Features":                  []string{"feature-1"},
			"X-Codex-Turn-Metadata":                  []string{`{"turn_id":"turn-1"}`},
			"X-Codex-Turn-State":                     []string{"turn-state-1"},
			"X-Codex-Parent-Thread-Id":               []string{"parent-thread-1"},
			"X-Forwarded-For":                        []string{"203.0.113.10"},
			"X-Oai-Attestation":                      []string{"client-device-proof"},
			"X-Openai-Internal-Codex-Residency":      []string{"us"},
			"X-Openai-Internal-Codex-Responses-Lite": []string{"true"},
			"X-Openai-Memgen-Request":                []string{"true"},
			"X-Openai-Subagent":                      []string{"review"},
			"X-ResponsesAPI-Include-Timing-Metrics":  []string{"http-must-drop"},
		},
		"",
		cfg.GetURLs()[0],
		newRecorder(),
		nil,
	)
	if err != nil {
		t.Fatalf("forwardOnceAsync failed: %v", err)
	}
	if gotHeaders == nil {
		t.Fatal("upstream request was not captured")
	}

	wantHeaders := map[string]string{
		"Accept":                "application/json",
		"Authorization":         "Bearer sk-static",
		"Connection":            "",
		"Content-Type":          "application/json",
		"Originator":            "codex-tui",
		"Session-Id":            "",
		"Session_id":            "",
		"Conversation_id":       "",
		"User-Agent":            codexUserAgent,
		"Version":               codexVersion,
		"X-Client-Request-Id":   "request-1",
		"X-Codex-Beta-Features": "feature-1",
		"X-Codex-Turn-State":    "turn-state-1",
		"X-Codex-Turn-Metadata": `{"turn_id":"turn-1"}`,
		"X-Configured":          "kept",
		// 官方 Codex 按请求发送的子代理、父线程、记忆整理与 responses-lite 头。
		"X-Codex-Parent-Thread-Id":               "parent-thread-1",
		"X-OpenAI-Internal-Codex-Responses-Lite": "true",
		"X-OpenAI-Memgen-Request":                "true",
		"X-OpenAI-Subagent":                      "review",
	}
	for name, want := range wantHeaders {
		if got := gotHeaders.Get(name); got != want {
			t.Errorf("%s = %q, want %q; headers=%v", name, got, want, gotHeaders)
		}
	}
	for _, name := range []string{
		"ChatGPT-Account-ID",
		"X-Api-Key",
		"x-goog-api-key",
		"X-Arbitrary-Client",
		"X-Forwarded-For",
		"X-ResponsesAPI-Include-Timing-Metrics",
		// 设备证明与数据驻留声明属于客户端自己的 ChatGPT 账号，不能挂到渠道账号上。
		"X-Oai-Attestation",
		"X-OpenAI-Internal-Codex-Residency",
	} {
		if got := gotHeaders.Get(name); got != "" {
			t.Errorf("%s leaked upstream with value %q; headers=%v", name, got, gotHeaders)
		}
	}
}

// TestClientCancelClosesUpstream 测试客户端取消时上游连接立即关闭（方案1验证）
// 验证：客户端499取消 → resp.Body.Close() → 上游Read被中断
func TestClientCancelClosesUpstream(t *testing.T) {
	t.Parallel()
	// 通道：用于同步上游服务器的状态
	upstreamStarted := make(chan struct{})
	upstreamClosed := make(chan struct{})

	// 创建模拟上游服务器：缓慢发送流式数据
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)

		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("ResponseWriter不支持Flush")
			return
		}

		// 发送第一块数据，通知测试客户端已开始接收
		_, _ = w.Write([]byte("data: chunk1\n\n"))
		flusher.Flush()
		close(upstreamStarted)

		// 尝试继续发送数据（模拟长时间流式响应）
		// 如果连接被关闭，Write会失败
		for i := 2; i <= 100; i++ {
			time.Sleep(50 * time.Millisecond)
			data := fmt.Appendf(nil, "data: chunk%d\n\n", i)
			_, err := w.Write(data)
			if err != nil {
				// 连接已关闭！这是我们期望的结果
				close(upstreamClosed)
				return
			}
			flusher.Flush()
		}

		// 如果循环结束，说明连接没有被关闭（测试失败）
		t.Error("上游服务器完成了所有发送，连接未被关闭")
	}))
	defer upstream.Close()

	// 创建代理服务器
	srv := newInMemoryServer(t)

	cfg := &model.Config{
		ID:   1,
		Name: "test",
		URLs: model.ChannelURLs{{URL: upstream.URL}},
	}

	// 创建可取消的context
	ctx, cancel := context.WithCancel(context.Background())

	// 启动代理请求（goroutine中执行，因为会阻塞到取消）
	resultChan := make(chan struct {
		result   *fwResult
		duration float64
		err      error
	}, 1)

	go func() {
		recorder := newRecorder()
		result, duration, err := srv.forwardOnceAsync(
			ctx,
			cfg,
			"sk-test",
			http.MethodPost,
			mustBuildTestTransformPlan(t, cfg, []byte(`{"stream":true}`)),
			http.Header{},
			"",
			cfg.GetURLs()[0],
			recorder,
			nil, // observer
		)
		resultChan <- struct {
			result   *fwResult
			duration float64
			err      error
		}{result, duration, err}
	}()

	// 等待上游开始发送数据
	select {
	case <-upstreamStarted:
		// 上游已开始发送
	case <-time.After(2 * time.Second):
		t.Fatal("超时：上游未开始发送数据")
	}

	// 模拟客户端取消（499场景）
	cancel()

	// 验证上游连接在短时间内被关闭
	select {
	case <-upstreamClosed:
		// [INFO] 成功！上游检测到连接关闭
		t.Log("[INFO] 客户端取消后，上游连接立即关闭（预期行为）")
	case <-time.After(500 * time.Millisecond):
		t.Error("客户端取消后500ms，上游仍在发送数据（连接未关闭）")
	}

	// 验证forwardOnceAsync返回context.Canceled错误
	select {
	case res := <-resultChan:
		if res.err == nil {
			t.Error("期望返回错误（context.Canceled）")
		}
		if !errors.Is(res.err, context.Canceled) && res.result != nil && res.result.Status != 499 {
			t.Errorf("期望context.Canceled或499，实际: err=%v, status=%d", res.err, res.result.Status)
		}
		t.Logf("forwardOnceAsync返回: err=%v, status=%d", res.err, res.result.Status)
	case <-time.After(2 * time.Second):
		t.Error("超时：forwardOnceAsync未返回")
	}
}

// TestNoGoroutineLeak 验证无 goroutine 泄漏（Go 1.21+ context.AfterFunc）
// 测试场景：
// 1. 正常请求完成 - 定时器/context 应被清理
// 2. 客户端取消（499） - AfterFunc 触发，但无泄漏
// 3. 首字节超时 - 定时器触发，context 取消
func TestNoGoroutineLeak(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)

	const maxDelta = 20
	const waitTimeout = 2 * time.Second

	// 等待 Server 后台 goroutine 起齐后再取基线，避免把“启动过程”当成“泄漏”
	before := waitForGoroutineBaselineStable(t, 500*time.Millisecond, waitTimeout)
	t.Logf("测试开始前 goroutine 数量(稳定基线): %d", before)

	// 场景1：正常请求（30次循环，足够检测泄漏）
	t.Run("正常请求无泄漏", func(t *testing.T) {
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"result":"ok"}`))
		}))
		defer upstream.Close()

		cfg := &model.Config{ID: 1, URLs: model.ChannelURLs{{URL: upstream.URL}}}

		for range 30 {
			recorder := newRecorder()
			_, _, _ = srv.forwardOnceAsync(
				context.Background(),
				cfg,
				"sk-test",
				http.MethodPost,
				mustBuildTestTransformPlan(t, cfg, []byte(`{}`)),
				http.Header{},
				"",
				cfg.GetURLs()[0],
				recorder,
				nil, // observer
			)
		}

		after := waitForGoroutineDeltaLE(t, before, maxDelta, waitTimeout)
		t.Logf("30次正常请求后 goroutine 数量: %d (增加: %d)", after, after-before)

		// 只关心“明显泄漏”，允许环境噪音
		if after > before+maxDelta {
			t.Errorf("Goroutine 泄漏: %d -> %d (增加 %d)", before, after, after-before)
		}
	})

	// 场景2：客户端取消（20次循环）
	t.Run("客户端取消无泄漏", func(t *testing.T) {
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(30 * time.Millisecond) // 缩短慢响应时间
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"result":"ok"}`))
		}))
		defer upstream.Close()

		cfg := &model.Config{ID: 1, URLs: model.ChannelURLs{{URL: upstream.URL}}}

		for range 20 {
			ctx, cancel := context.WithCancel(context.Background())
			recorder := newRecorder()

			// 15ms 后取消请求，模拟客户端主动取消（context.Canceled 而非 DeadlineExceeded）
			go func() {
				time.Sleep(15 * time.Millisecond)
				cancel()
			}()

			_, _, _ = srv.forwardOnceAsync(ctx, cfg, "sk-test", http.MethodPost, mustBuildTestTransformPlan(t, cfg, []byte(`{}`)), http.Header{}, "", cfg.GetURLs()[0], recorder, nil)
		}

		after := waitForGoroutineDeltaLE(t, before, maxDelta, waitTimeout)
		t.Logf("20次取消请求后 goroutine 数量: %d (增加: %d)", after, after-before)

		if after > before+maxDelta {
			t.Errorf("Goroutine 泄漏: %d -> %d (增加 %d)", before, after, after-before)
		}
	})

	// 场景3：首字节超时（10次循环）
	t.Run("首字节超时无泄漏", func(t *testing.T) {
		const testTimeout = 20 * time.Millisecond
		const upstreamDelay = testTimeout * 3 // 明确3倍超时

		srv.firstByteTimeout = testTimeout

		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(upstreamDelay)
			w.WriteHeader(200)
		}))
		defer upstream.Close()

		cfg := &model.Config{ID: 1, URLs: model.ChannelURLs{{URL: upstream.URL}}}

		for range 10 {
			recorder := newRecorder()
			_, _, _ = srv.forwardOnceAsync(
				context.Background(),
				cfg,
				"sk-test",
				http.MethodPost,
				mustBuildTestTransformPlan(t, cfg, []byte(`{"stream":true}`)), // 流式请求
				http.Header{},
				"",
				cfg.GetURLs()[0],
				recorder,
				nil, // observer
			)
		}

		srv.firstByteTimeout = 0 // 恢复默认
		after := waitForGoroutineDeltaLE(t, before, maxDelta, waitTimeout)
		t.Logf("10次超时请求后 goroutine 数量: %d (增加: %d)", after, after-before)

		if after > before+maxDelta {
			t.Errorf("Goroutine 泄漏: %d -> %d (增加 %d)", before, after, after-before)
		}
	})
}

// TestFirstByteTimeout_StreamingResponse 测试在首字节超时场景
// 场景：请求发出后，响应头还未收到时超时定时器触发
// 期望：返回 598 状态码和 ErrUpstreamFirstByteTimeout 错误
func TestFirstByteTimeout_StreamingResponse(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)

	// 定义超时与延迟的明确倍数关系，避免魔法数字
	const testTimeout = 10 * time.Millisecond
	const upstreamDelay = testTimeout * 10 // 明确10倍超时

	srv.firstByteTimeout = testTimeout

	// 上游服务器：延迟发送响应头，模拟慢响应导致首字节超时
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(upstreamDelay)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"content\":\"hello\"}\n\n"))
	}))
	defer upstream.Close()

	cfg := &model.Config{
		ID:   1,
		URLs: model.ChannelURLs{{URL: upstream.URL}},
		Name: "test-timeout",
	}

	recorder := newRecorder()
	res, duration, err := srv.forwardOnceAsync(
		context.Background(),
		cfg,
		"sk-test",
		http.MethodPost,
		mustBuildTestTransformPlan(t, cfg, []byte(`{"stream":true}`)),
		http.Header{},
		"",
		cfg.GetURLs()[0],
		recorder,
		nil, // observer
	)

	// 验证返回结果
	if err == nil {
		t.Logf("res.Status=%d, duration=%.3fs", res.Status, duration)
		t.Fatal("期望返回错误，但 err 为 nil")
	}

	// 验证错误是 ErrUpstreamFirstByteTimeout
	if !errors.Is(err, util.ErrUpstreamFirstByteTimeout) {
		t.Errorf("期望错误为 ErrUpstreamFirstByteTimeout，实际: %v", err)
	}

	// 验证错误消息包含 "first byte timeout"
	if !strings.Contains(err.Error(), "first byte timeout") {
		t.Errorf("期望错误消息包含 'first byte timeout'，实际: %s", err.Error())
	}

	// 验证状态码为 598
	if res.Status != util.StatusFirstByteTimeout {
		t.Errorf("期望状态码 %d，实际: %d", util.StatusFirstByteTimeout, res.Status)
	}

}

func TestStreamTimeout_ClosesLongRunningStreamingResponse(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)

	const testTimeout = 50 * time.Millisecond
	srv.streamTimeout = testTimeout

	upstreamCanceled := make(chan struct{})
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	defer upstream.Close()

	cfg := &model.Config{ID: 1, URLs: model.ChannelURLs{{URL: upstream.URL}}, Name: "test-stream-timeout"}
	recorder := newRecorder()
	started := time.Now()
	res, _, err := srv.forwardOnceAsync(
		context.Background(),
		cfg,
		"sk-test",
		http.MethodPost,
		mustBuildTestTransformPlan(t, cfg, []byte(`{"stream":true}`)),
		http.Header{},
		"",
		cfg.GetURLs()[0],
		recorder,
		nil,
	)

	if err == nil || !strings.Contains(err.Error(), "stream timeout") {
		t.Fatalf("error=%v, want stream timeout", err)
	}
	if !errors.Is(err, util.ErrUpstreamStreamTimeout) || errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v, want upstream timeout sentinel without client cancellation", err)
	}
	if res == nil || res.Status != util.StatusStreamIncomplete {
		t.Fatalf("result=%+v, want status %d", res, util.StatusStreamIncomplete)
	}
	if elapsed := time.Since(started); elapsed > 10*testTimeout {
		t.Fatalf("stream closed after %v, want no later than %v", elapsed, 10*testTimeout)
	}
	select {
	case <-upstreamCanceled:
	case <-time.After(10 * testTimeout):
		t.Fatal("upstream request context was not canceled")
	}
}

// TestFirstByteTimeout_StreamingResponseBodyDelayed 测试响应头已到但响应体迟迟不来时的首字节超时
// 场景：上游先发送响应头并 flush，但延迟发送 SSE body
// 期望：返回 598 状态码和 ErrUpstreamFirstByteTimeout 错误
func TestFirstByteTimeout_StreamingResponseBodyDelayed(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)

	const testTimeout = 10 * time.Millisecond
	const upstreamBodyDelay = testTimeout * 20 // 明确20倍超时

	srv.firstByteTimeout = testTimeout

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(upstreamBodyDelay)
		_, _ = w.Write([]byte("data: {\"content\":\"hello\"}\n\n"))
	}))
	defer upstream.Close()

	cfg := &model.Config{
		ID:   1,
		URLs: model.ChannelURLs{{URL: upstream.URL}},
		Name: "test-timeout-body-delayed",
	}

	recorder := newRecorder()
	res, _, err := srv.forwardOnceAsync(
		context.Background(),
		cfg,
		"sk-test",
		http.MethodPost,
		mustBuildTestTransformPlan(t, cfg, []byte(`{"stream":true}`)),
		http.Header{},
		"",
		cfg.GetURLs()[0],
		recorder,
		nil, // observer
	)

	if err == nil {
		t.Fatalf("期望返回错误，但 err 为 nil（res.Status=%d）", res.Status)
	}
	if !errors.Is(err, util.ErrUpstreamFirstByteTimeout) {
		t.Fatalf("期望错误为 ErrUpstreamFirstByteTimeout，实际: %v", err)
	}
	if res.Status != util.StatusFirstByteTimeout {
		t.Fatalf("期望状态码 %d，实际: %d", util.StatusFirstByteTimeout, res.Status)
	}
}

// TestFirstByteTimeout_StreamingHeartbeatBeforeContent 测试上游只发送心跳/注释但没有有效流内容时仍触发首块超时。
// 场景：上游响应头已到，并持续发送 SSE 注释保活，真正 data 内容超过阈值才到。
// 期望：心跳不能解除首块响应体超时，应返回 598 和 ErrUpstreamFirstByteTimeout。
func TestFirstByteTimeout_StreamingHeartbeatBeforeContent(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)

	const testTimeout = 20 * time.Millisecond
	const heartbeatInterval = 5 * time.Millisecond
	const contentDelay = testTimeout * 6

	srv.firstByteTimeout = testTimeout

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		if flusher != nil {
			flusher.Flush()
		}

		deadline := time.Now().Add(contentDelay)
		for time.Now().Before(deadline) {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(heartbeatInterval):
				_, _ = w.Write([]byte(": keep-alive\n\n"))
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"late\"}}]}\n\n"))
	}))
	defer upstream.Close()

	cfg := &model.Config{
		ID:   1,
		URLs: model.ChannelURLs{{URL: upstream.URL}},
		Name: "test-timeout-heartbeat-before-content",
	}

	recorder := newRecorder()
	res, _, err := srv.forwardOnceAsync(
		context.Background(),
		cfg,
		"sk-test",
		http.MethodPost,
		mustBuildTestTransformPlan(t, cfg, []byte(`{"stream":true}`)),
		http.Header{},
		"",
		cfg.GetURLs()[0],
		recorder,
		nil,
	)

	if err == nil {
		t.Fatalf("期望返回错误，但 err 为 nil（res.Status=%d, body=%q）", res.Status, recorder.Body.String())
	}
	if !errors.Is(err, util.ErrUpstreamFirstByteTimeout) {
		t.Fatalf("期望错误为 ErrUpstreamFirstByteTimeout，实际: %v", err)
	}
	if res.Status != util.StatusFirstByteTimeout {
		t.Fatalf("期望状态码 %d，实际: %d", util.StatusFirstByteTimeout, res.Status)
	}
}
