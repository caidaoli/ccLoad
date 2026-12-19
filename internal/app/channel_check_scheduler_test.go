package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"ccLoad/internal/codexauth"
	"ccLoad/internal/model"
	"ccLoad/internal/oauthcost"
	"ccLoad/internal/testutil"

	"github.com/gin-gonic/gin"
)

func createScheduledCheckChannel(t *testing.T, srv *Server, cfg *model.Config, keys ...*model.APIKey) *model.Config {
	t.Helper()

	if cfg.ScheduledCheckIntervalMinutes == 0 {
		cfg.ScheduledCheckIntervalMinutes = 1
	}
	created, err := srv.store.CreateConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	if len(keys) == 0 {
		return created
	}

	prepared := make([]*model.APIKey, 0, len(keys))
	for i, key := range keys {
		prepared = append(prepared, &model.APIKey{
			ChannelID:      created.ID,
			KeyIndex:       i,
			APIKey:         key.APIKey,
			KeyStrategy:    key.KeyStrategy,
			AllowedModels:  key.AllowedModels,
			DetectedModels: key.DetectedModels,
		})
	}
	if err := srv.store.CreateAPIKeysBatch(context.Background(), prepared); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	return created
}

/**
 * @brief 管理员可逐个检查启用的接口，不泄漏认证信息，不跟随重定向或触发推理。
 * @param t 测试上下文。
 */
func TestChannelReachability(t *testing.T) {
	srv := newInMemoryServer(t)
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" || r.Header.Get("X-API-Key") != "" {
			t.Errorf("unexpected probe: %s %s, headers %v", r.Method, r.URL, r.Header)
		}
		switch r.URL.Path {
		case "/restricted":
			w.WriteHeader(http.StatusForbidden)
		case "/moved":
			http.Redirect(w, r, "/must-not-follow", http.StatusFound)
		case "/busy":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer upstream.Close()
	cfg := createScheduledCheckChannel(t, srv, &model.Config{
		Name: "probe", Enabled: true, ReachabilityEnabled: true, ReachabilityIntervalMinutes: 10,
		URLs:         model.ChannelURLs{{URL: upstream.URL + "/restricted?key=secret", Exact: true}, {URL: upstream.URL + "/moved"}, {URL: upstream.URL + "/busy"}, {URL: upstream.URL + "/disabled"}},
		ModelEntries: []model.ModelEntry{{Model: "test-model"}},
	}, &model.APIKey{APIKey: "sk-test"})
	srv.urlSelector.DisableURL(cfg.ID, cfg.URLs[3].RuntimeURL())
	id := strconv.FormatInt(cfg.ID, 10)
	c, w := newTestContext(t, newRequest(http.MethodPost, "/admin/channels/"+id+"/reachability", nil))
	c.Params = gin.Params{{Key: "id", Value: id}}
	srv.HandleChannelReachability(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	result := mustParseAPIResponse[channelReachabilityView](t, w.Body.Bytes()).Data
	if len(result.URLs) != 3 || result.URLs[0].Status != "reachable" || result.URLs[1].Status != "reachable" ||
		result.URLs[2].Status != "service_error" || result.URLs[2].Error != "503 Service Unavailable" || result.URLs[2].ConsecutiveFailures != 1 ||
		result.URLs[0].URL != upstream.URL+"/restricted" {
		t.Fatalf("unexpected results %+v", result)
	}
}

/**
 * @brief 验证三次网络失败后选路跳过渠道，恢复时仍尊重其他冷却。
 * @param t 测试上下文。
 */
func TestReachabilityCooldownRecovery(t *testing.T) {
	srv := newInMemoryServerWithSettings(t, map[string]string{"cooldown_fallback_enabled": "false"})
	ctx := t.Context()
	cfg := createScheduledCheckChannel(t, srv, &model.Config{
		Name: "offline", Enabled: true, ReachabilityEnabled: true, ReachabilityIntervalMinutes: 5,
		URLs: model.ChannelURLs{{URL: "https://api.test"}}, ModelEntries: []model.ModelEntry{{Model: "test-model"}},
	}, &model.APIKey{APIKey: "sk-test"})
	var online atomic.Bool
	srv.client = &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if !online.Load() {
			return nil, errors.New("connection failed")
		}
		return &http.Response{StatusCode: 404, Body: http.NoBody}, nil
	})}
	check := func(failures int) {
		t.Helper()
		c, w := newTestContext(t, newRequest(http.MethodPost, "/", nil))
		c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(cfg.ID, 10)}}
		srv.HandleChannelReachability(c)
		result := mustParseAPIResponse[channelReachabilityView](t, w.Body.Bytes()).Data
		if len(result.URLs) != 1 || result.URLs[0].ConsecutiveFailures != failures || (result.URLs[0].UnavailableSince != nil) != (failures != 0) {
			t.Fatalf("want %d failures, got %s", failures, w.Body)
		}
	}
	assertCandidates := func(want int) {
		t.Helper()
		got, err := srv.selectCandidatesByModelAndClientProtocol(ctx, "test-model", "openai")
		if err != nil || len(got) != want {
			t.Fatalf("want %d channels, got %v err %v", want, got, err)
		}
	}
	check(1)
	check(2)
	assertCandidates(1)
	check(3)
	assertCandidates(0)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPut, "/", map[string]any{
		"name": "renamed", "enabled": true, "urls": cfg.URLs, "models": cfg.ModelEntries, "api_key": "sk-test", "weight": 3,
	}))
	srv.handleUpdateChannel(c, cfg.ID)
	if w.Code != http.StatusOK {
		t.Fatal(w.Body)
	}
	assertCandidates(0)
	online.Store(true)
	check(0)
	assertCandidates(1)
	if err := srv.store.SetChannelCooldown(ctx, cfg.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	srv.invalidateCooldownCache()
	check(0)
	assertCandidates(0)
}

/**
 * @brief 定时探活无需启用模型检测，按独立周期运行，部分地址不可达时继续使用正常地址。
 * @param t 测试上下文。
 */
func TestScheduledReachability(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := newInMemoryServerWithSettings(t, map[string]string{"cooldown_fallback_enabled": "false"})
		var goodProbes, badProbes atomic.Int32
		srv.client = &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodHead {
				if r.URL.Host == "bad.test" {
					badProbes.Add(1)
					return &http.Response{StatusCode: http.StatusBadGateway, Body: http.NoBody}, nil
				}
				goodProbes.Add(1)
			} else if r.URL.Host != "good.test" {
				t.Errorf("inference used failed URL %s", r.URL)
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"ok","choices":[{"message":{"content":"ok"}}]}`))}, nil
		})}
		cfg := createScheduledCheckChannel(t, srv, &model.Config{
			Name: "two endpoints", Enabled: true, ReachabilityEnabled: true, ReachabilityIntervalMinutes: 5,
			URLs:         model.ChannelURLs{{URL: "https://bad.test", Protocols: []string{"codex"}}, {URL: "https://good.test", Protocols: []string{"openai"}}},
			ModelEntries: []model.ModelEntry{{Model: "test-model"}},
		}, &model.APIKey{APIKey: "sk-test"})
		time.Sleep(time.Minute)
		for second := 0; second <= 20; second++ {
			synctest.Wait()
			if goodProbes.Load() != 1 || badProbes.Load() != int32(1+second/10) {
				t.Fatalf("second %d: HEAD calls healthy=%d failing=%d", second, goodProbes.Load(), badProbes.Load())
			}
			time.Sleep(time.Second)
		}
		if candidates, err := srv.selectAlphaSearchCandidates(t.Context(), "test-model"); err != nil || len(candidates) != 0 {
			t.Fatalf("Alpha Search should skip the only Codex endpoint while it is unreachable, got %v err %v", candidates, err)
		}
		if logs, err := srv.store.ListLogs(t.Context(), time.Now().Add(-time.Minute), 10, 0, nil); err != nil || len(logs) != 0 {
			t.Fatalf("unexpected logs %v, %v", logs, err)
		}
		c, w := newTestContext(t, newJSONRequestBytes(http.MethodPost, "/v1/chat/completions", []byte(`{"model":"test-model","messages":[{"role":"user","content":"hello"}]}`)))
		srv.HandleProxyRequest(c)
		if w.Code != 200 {
			t.Fatalf("channel %d: %d %s", cfg.ID, w.Code, w.Body)
		}
	})
}

/**
 * @brief 混合网络故障与 5xx 后快速复检并退避，501 恢复正常检测间隔。
 * @param t 测试上下文。
 */
func TestScheduledReachabilityBackoff(t *testing.T) {
	srv := newInMemoryServerWithSettings(t, map[string]string{"cooldown_fallback_enabled": "false"})
	var calls atomic.Int32
	srv.client = &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		status := http.StatusServiceUnavailable
		switch calls.Add(1) {
		case 1:
			return nil, errors.New("connection refused")
		case 2:
			status = http.StatusInternalServerError
		case 3:
			status = http.StatusGatewayTimeout
		case 8:
			status = http.StatusNotImplemented
		}
		return &http.Response{StatusCode: status, Body: http.NoBody}, nil
	})}
	createScheduledCheckChannel(t, srv, &model.Config{
		Name: "hourly", Enabled: true, ReachabilityEnabled: true, ReachabilityIntervalMinutes: 60,
		URLs: model.ChannelURLs{{URL: "https://hourly.test"}}, ModelEntries: []model.ModelEntry{{Model: "test-model"}},
	}, &model.APIKey{APIKey: "sk-test"})
	start := time.Now().Truncate(time.Minute).Add(time.Minute)
	expected := []int{0, 10, 20, 5 * 60, 15 * 60, 35 * 60, 65 * 60, 95 * 60, 155 * 60}
	next := 0
	for _, second := range []int{0, 9, 10, 19, 20, 4 * 60, 5 * 60, 14 * 60, 15 * 60, 34 * 60, 35 * 60, 64 * 60, 65 * 60, 94 * 60, 95 * 60, 154 * 60, 155 * 60} {
		if err := srv.runScheduledChannelChecks(t.Context(), start.Add(time.Duration(second)*time.Second)); err != nil {
			t.Fatal(err)
		}
		if second == expected[next] {
			next++
		}
		if int(calls.Load()) != next {
			t.Fatalf("second %d: got %d checks, want %d", second, calls.Load(), next)
		}
		if second == 19 || second == 20 || second == 94*60 || second == 95*60 || second == 155*60 {
			got, err := srv.selectCandidatesByModelAndClientProtocol(t.Context(), "test-model", "openai")
			if err != nil || (len(got) == 0) != (second >= 20 && second < 95*60) {
				t.Fatalf("second %d: candidates %v, err %v", second, got, err)
			}
		}
	}
}

func TestConfiguredChannelTestContentUsesFirstPipeSeparatedValue(t *testing.T) {
	srv := newInMemoryServerWithSettings(t, map[string]string{
		"channel_test_content": " first prompt | second prompt ",
	})

	if got := configuredChannelTestContent(srv.configService); got != "first prompt" {
		t.Fatalf("configuredChannelTestContent() = %q, want %q", got, "first prompt")
	}
}

func TestScheduledCheckUsesURLProtocol(t *testing.T) {
	srv := newInMemoryServer(t)
	for _, mode := range []string{model.ProtocolTransformModeAuto, model.ProtocolTransformModeLocal, model.ProtocolTransformModeUpstream} {
		for _, tc := range []struct {
			name      string
			protocols []string
			paths     []string
			multiURL  bool
		}{
			{name: "undeclared", paths: []string{"/v1/chat/completions"}},
			{name: "declared_openai", protocols: []string{"openai"}, paths: []string{"/v1/chat/completions"}},
			{name: "declared_anthropic_first", protocols: []string{"anthropic", "openai"}, paths: []string{"/v1/messages"}},
			{name: "declared_codex_first", protocols: []string{"codex", "openai"}, paths: []string{"/v1/responses"}},
			{name: "declared_anthropic_only", protocols: []string{"anthropic"}, paths: []string{"/v1/messages"}},
			{name: "declared_codex_only", protocols: []string{"codex"}, paths: []string{"/v1/responses"}},
			{name: "declared_gemini_only", protocols: []string{"gemini"}, paths: []string{"/v1beta/models/test-model:generateContent"}},
			{name: "undeclared_fallback", paths: []string{"/v1/chat/completions", "/v1/messages"}},
			{name: "next_url_uses_own_protocol", multiURL: true, paths: []string{"/first/v1/messages", "/v1/chat/completions"}},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				var paths []string
				upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					paths = append(paths, r.URL.Path)
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode request: %v", err)
					}
					if r.URL.Path != "/v1beta/models/test-model:generateContent" && body["model"] != "test-model" {
						t.Errorf("model = %v", body["model"])
					}
					field := "messages"
					switch r.URL.Path {
					case "/v1/responses":
						field = "input"
					case "/v1beta/models/test-model:generateContent":
						field = "contents"
					}
					if _, ok := body[field]; !ok {
						t.Errorf("request missing %s: %v", field, body)
					}
					if len(paths) < len(tc.paths) {
						http.Error(w, `{"error":{"message":"endpoint not found"}}`, http.StatusNotFound)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/v1beta/models/test-model:generateContent":
						_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"ok"}]}}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`)
					case "/v1/messages":
						_, _ = io.WriteString(w, `{"id":"msg-test","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
					case "/v1/responses":
						_, _ = io.WriteString(w, `{"id":"resp-test","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`)
					default:
						_, _ = io.WriteString(w, `{"id":"test","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
					}
				}))
				defer upstream.Close()
				urls := model.ChannelURLs{{URL: upstream.URL, Protocols: tc.protocols}}
				if tc.multiURL {
					urls = append(model.ChannelURLs{{URL: upstream.URL + "/first", Protocols: []string{"anthropic"}}}, urls...)
				}
				cfg := createScheduledCheckChannel(t, srv, &model.Config{
					Name: "protocol-check", Enabled: true, ScheduledCheckEnabled: true,
					URLs:                  urls,
					ProtocolTransformMode: mode, ModelEntries: []model.ModelEntry{{Model: "test-model"}},
				}, &model.APIKey{APIKey: "sk-test", DetectedModels: []string{"test-model"}})
				t.Cleanup(func() {
					if err := srv.store.DeleteConfig(context.Background(), cfg.ID); err != nil {
						t.Fatal(err)
					}
					srv.removeDeletedChannelRuntimeState(cfg)
				})
				if tc.multiURL {
					// 已探索的 URL 排在未探索 URL 之后，失败 URL 稳定先行以覆盖回退。
					srv.urlSelector.RecordLatency(cfg.ID, cfg.URLs[1].RuntimeURL(), time.Millisecond)
				}
				ctx := context.Background()
				if err := srv.runScheduledChannelChecks(ctx, time.Now().Add(time.Minute)); err != nil {
					t.Fatal(err)
				}
				if strings.Join(paths, ",") != strings.Join(tc.paths, ",") {
					t.Fatalf("paths = %v, want %v", paths, tc.paths)
				}
				logs, err := srv.store.ListLogs(ctx, time.Now().Add(-time.Minute), 10, 0, &model.LogFilter{LogSource: model.LogSourceScheduledCheck, ChannelID: &cfg.ID})
				if err != nil || len(logs) != 1 {
					t.Fatalf("logs = %v, err = %v", logs, err)
				}
				if logs[0].StatusCode != http.StatusOK {
					t.Fatalf("detection failed: %+v", logs[0])
				}
			})
		}
	}
}

func TestDailyScheduledChecksIndependentChannelsAndChanges(t *testing.T) {
	var slowCalls, fastCalls atomic.Int32
	started := make(chan string, 10)
	release := make(chan struct{})
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/slow") {
			slowCalls.Add(1)
			started <- "slow"
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		} else {
			fastCalls.Add(1)
			started <- "fast"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"test","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer upstream.Close()
	srv := newInMemoryServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var fast *model.Config
	for _, name := range []string{"slow", "fast"} {
		cfg := createScheduledCheckChannel(t, srv, &model.Config{
			Name: name, URLs: model.ChannelURLs{{URL: upstream.URL + "/" + name}}, Enabled: true,
			ScheduledCheckEnabled: true, ScheduledCheckIntervalMinutes: 360, ScheduledCheckStartTime: "08:30",
			ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		}, &model.APIKey{APIKey: "sk-test"})
		if name == "fast" {
			fast = cfg
		}
	}
	now := time.Now().AddDate(1, 0, 0)
	now = time.Date(now.Year(), now.Month(), now.Day(), 8, 30, 0, 0, time.Local)
	done := make(chan error, 1)
	go func() { done <- srv.runScheduledChannelChecks(ctx, now) }()
	for range 2 {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("slow channel blocked another channel")
		}
	}
	// Fast detection must finish before the next simulated tick.
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		if _, running := srv.scheduledChannelChecksRunning.Load(fast.ID); !running {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("fast detection did not finish")
		case <-time.After(time.Millisecond):
		}
	}
	if err := srv.runScheduledChannelChecks(ctx, now.Add(6*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if slowCalls.Load() != 1 || fastCalls.Load() != 2 {
		t.Fatalf("overlap or blocking: slow=%d fast=%d", slowCalls.Load(), fastCalls.Load())
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := srv.runScheduledChannelChecks(ctx, now.Add(7*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if slowCalls.Load() != 1 || fastCalls.Load() != 2 {
		t.Fatal("missed schedules were replayed")
	}
	fast.ScheduledCheckStartTime, fast.ScheduledCheckIntervalMinutes = "15:30", 120
	if _, err := srv.store.UpdateConfig(ctx, fast.ID, fast); err != nil {
		t.Fatal(err)
	}
	if err := srv.runScheduledChannelChecks(ctx, now.Add(7*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if fastCalls.Load() != 3 {
		t.Fatal("updated schedule did not take effect")
	}
}

func TestExecuteChannelTest_SuccessResetsCooldowns(t *testing.T) {
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-test","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	ctx := context.Background()

	created := createScheduledCheckChannel(t, srv, &model.Config{
		Name:                  "scheduled-success",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		Enabled:               true,
		ScheduledCheckEnabled: true,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-4o-mini"}},
	}, &model.APIKey{APIKey: "sk-success", KeyStrategy: model.KeyStrategySequential})

	coolUntil := time.Now().Add(5 * time.Minute)
	if err := srv.store.SetChannelCooldown(ctx, created.ID, coolUntil); err != nil {
		t.Fatalf("SetChannelCooldown failed: %v", err)
	}
	if err := srv.store.SetKeyCooldown(ctx, created.ID, 0, coolUntil); err != nil {
		t.Fatalf("SetKeyCooldown failed: %v", err)
	}

	result := srv.executeChannelTestWithCooldown(ctx, created, 0, "sk-success", &testRequestOpenAI, true)
	if success, _ := result["success"].(bool); !success {
		t.Fatalf("expected success result, got %+v", result)
	}

	channelCooldowns, err := srv.store.GetAllChannelCooldowns(ctx)
	if err != nil {
		t.Fatalf("GetAllChannelCooldowns failed: %v", err)
	}
	if until, ok := channelCooldowns[created.ID]; ok && until.After(time.Now()) {
		t.Fatalf("expected channel cooldown cleared, got %v", until)
	}

	apiKey, err := srv.store.GetAPIKey(ctx, created.ID, 0)
	if err != nil {
		t.Fatalf("GetAPIKey failed: %v", err)
	}
	if apiKey.CooldownUntil != 0 {
		t.Fatalf("expected key cooldown cleared, got %d", apiKey.CooldownUntil)
	}
	if got, _ := result["message"].(string); got == "" {
		t.Fatalf("expected success message, got %+v", result)
	}
}

func TestExecuteChannelTest_FailureAppliesCooldown(t *testing.T) {
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"type":"server_error","message":"upstream failed"}}`))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	ctx := context.Background()

	created := createScheduledCheckChannel(t, srv, &model.Config{
		Name:                  "scheduled-failure",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Enabled:               true,
		ScheduledCheckEnabled: true,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-4o-mini"}},
	}, &model.APIKey{APIKey: "sk-failure", KeyStrategy: model.KeyStrategySequential})

	result := srv.executeChannelTestWithCooldown(ctx, created, 0, "sk-failure", &testRequestOpenAI, true)
	if success, _ := result["success"].(bool); success {
		t.Fatalf("expected failed result, got %+v", result)
	}
	if got, _ := result["cooldown_action"].(string); got != "channel_cooldown_applied" {
		t.Fatalf("expected channel cooldown action, got %+v", result)
	}

	channelCooldowns, err := srv.store.GetAllChannelCooldowns(ctx)
	if err != nil {
		t.Fatalf("GetAllChannelCooldowns failed: %v", err)
	}
	until, ok := channelCooldowns[created.ID]
	if !ok || !until.After(time.Now()) {
		t.Fatalf("expected channel cooldown applied, got %v", until)
	}
}

var testRequestOpenAI = testutil.TestChannelRequest{
	Model:          "gpt-4o-mini",
	ClientProtocol: "openai",
	Content:        "hello",
}

func TestScheduledCheckCodexSSECostUsesRedirectedModel(t *testing.T) {
	resetAt := time.Now().Add(time.Hour).Unix()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		event, err := json.Marshal(map[string]any{
			"type": "codex.rate_limits",
			"additional_rate_limits": map[string]any{
				"gpt-reserve": map[string]any{
					"primary": map[string]any{"used_percent": 42, "window_minutes": 10080, "reset_at": resetAt},
				},
			},
		})
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = io.WriteString(w, "data: "+string(event)+"\n\n")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_test\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1000,\"output_tokens\":100}}}\n\n")
	}))
	srv := newInMemoryServer(t)
	cfg := createCodexOAuthChannelForAdminTest(t, srv, upstream.URL+"/backend-api/codex/responses")
	cfg.ModelEntries = []model.ModelEntry{{Model: "test-alias", RedirectModel: "gpt-reserve", Pricing: channelPrice(1, 2)}}
	cfg.ProtocolTransformMode = model.ProtocolTransformModeLocal
	srv.runScheduledChannelCheck(context.Background(), cfg, nil, "hello")
	stored, err := srv.store.GetConfig(context.Background(), cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	credential, err := codexauth.ParseCredential([]byte(stored.OAuthCredential))
	if err != nil {
		t.Fatal(err)
	}
	if credential.PassiveUsage == nil || len(credential.PassiveUsage.Windows) != 1 || credential.PassiveUsage.Windows[0].UsedPercent != 42 {
		t.Fatalf("missing progress: %+v", credential.PassiveUsage)
	}
	if credential.QuotaCostUsage == nil || len(credential.QuotaCostUsage.Windows) != 1 {
		t.Fatalf("missing cost window: %+v", credential.QuotaCostUsage)
	}
	window := credential.QuotaCostUsage.Windows[0]
	cost := quotaCostViewAt(t, srv.store, cfg.ID, time.Now()).FindWindow(window.Key)
	if window.Family != oauthcost.FamilyCodexReserve || cost == nil || cost.StandardCostMicroUSD <= 0 {
		t.Fatalf("redirected detection must charge reserve: %+v", window)
	}
}

func TestRunScheduledChannelChecks_CodexOAuthWithoutAPIKeys(t *testing.T) {
	for _, tc := range []struct {
		name         string
		expired      bool
		invalid      bool
		refreshFails bool
		wantSkip     string
	}{
		{name: "current credential"},
		{name: "expired credential", expired: true},
		{name: "invalid credential", invalid: true, wantSkip: "Codex OAuth credential load failed"},
		{name: "refresh failure", expired: true, refreshFails: true, wantSkip: "Codex OAuth credential load failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var inferenceCalls, refreshCalls atomic.Int32
			wantToken := "at-scheduled-current"
			if tc.expired {
				wantToken = "at-scheduled-refreshed"
			}
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/oauth/token" {
					refreshCalls.Add(1)
					if err := parseTokenRequestForm(r); err != nil {
						t.Errorf("parse refresh request: %v", err)
					}
					if r.Form.Get("refresh_token") != "rt-scheduled-current" {
						t.Errorf("unexpected refresh token: %q", r.Form.Get("refresh_token"))
					}
					w.Header().Set("Content-Type", "application/json")
					if tc.refreshFails {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
						return
					}
					_, _ = io.WriteString(w, `{"access_token":"at-scheduled-refreshed","refresh_token":"rt-scheduled-rotated","expires_in":3600}`)
					return
				}
				inferenceCalls.Add(1)
				if r.URL.Path != "/backend-api/codex/responses" {
					t.Errorf("unexpected inference path: %s", r.URL.Path)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer "+wantToken {
					t.Errorf("Authorization = %q, want Bearer %s", got, wantToken)
				}
				if got := r.Header.Get("Chatgpt-Account-Id"); got != "account-scheduled" {
					t.Errorf("account ID = %q", got)
				}
				var body struct {
					Model  string `json:"model"`
					Stream bool   `json:"stream"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode inference request: %v", err)
				}
				if body.Model != "gpt-5.6-luna" || !body.Stream {
					t.Errorf("unexpected Codex request: %+v", body)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n")
				_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_scheduled\",\"status\":\"completed\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n")
			}))
			srv := newInMemoryServer(t)
			srv.codexCredentials.service.TokenURL = upstream.URL + "/oauth/token"
			ctx := context.Background()
			expires := time.Now().Add(7 * 24 * time.Hour)
			if tc.expired {
				expires = time.Now().Add(-time.Hour)
			}
			credentialJSON, err := (&codexauth.Credential{
				Type: "codex", AccessToken: "at-scheduled-current", RefreshToken: "rt-scheduled-current",
				AccountID: "account-scheduled", Expired: expires.UTC().Format(time.RFC3339),
			}).JSON()
			if err != nil {
				t.Fatal(err)
			}
			if tc.invalid {
				credentialJSON = "invalid credential"
			}
			cfg := createScheduledCheckChannel(t, srv, &model.Config{
				Name: "scheduled-codex", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credentialJSON,
				URLs:                  model.ChannelURLs{{URL: upstream.URL + "/backend-api/codex/responses", Exact: true, Protocols: []string{"codex"}}},
				ProtocolTransformMode: model.ProtocolTransformModeLocal,
				Enabled:               true, ScheduledCheckEnabled: true, ScheduledCheckModel: "gpt-5.6-luna",
				ModelEntries: []model.ModelEntry{{Model: "gpt-5.4-mini"}, {Model: "gpt-5.6-luna"}},
			})
			if err := srv.runScheduledChannelChecks(ctx, time.Now().Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			wantRefreshCalls := int32(0)
			if tc.expired {
				wantRefreshCalls = 1
			}
			if got := refreshCalls.Load(); got != wantRefreshCalls {
				t.Errorf("refresh calls = %d, want %d", got, wantRefreshCalls)
			}
			logs, err := srv.store.ListLogs(ctx, time.Now().Add(-time.Minute), 20, 0, &model.LogFilter{LogSource: model.LogSourceScheduledCheck})
			if err != nil || len(logs) != 1 {
				t.Fatalf("scheduled logs = %d, err = %v", len(logs), err)
			}
			entry := logs[0]
			if entry.ChannelID != cfg.ID || entry.Model != "gpt-5.6-luna" || entry.APIKeyUsed != "" {
				t.Fatalf("unexpected OAuth detection log: %+v", entry)
			}
			if tc.wantSkip != "" {
				if inferenceCalls.Load() != 0 || entry.StatusCode != 0 || !strings.Contains(entry.Message, tc.wantSkip) {
					t.Fatalf("expected credential skip, calls = %d, log = %+v", inferenceCalls.Load(), entry)
				}
				return
			}
			if inferenceCalls.Load() != 1 || entry.StatusCode != http.StatusOK || entry.InputTokens != 10 || entry.OutputTokens != 5 {
				t.Fatalf("expected successful OAuth detection, calls = %d, log = %+v", inferenceCalls.Load(), entry)
			}
			storedKeys, err := srv.store.GetAPIKeys(ctx, cfg.ID)
			if err != nil || len(storedKeys) != 0 {
				t.Fatalf("OAuth detection persisted API keys: %v, err = %v", storedKeys, err)
			}
			if tc.expired {
				persisted, err := srv.store.GetConfig(ctx, cfg.ID)
				if err != nil {
					t.Fatal(err)
				}
				credential, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
				if err != nil || credential.AccessToken != wantToken || credential.RefreshToken != "rt-scheduled-rotated" {
					t.Fatalf("refreshed credential was not persisted: %v", err)
				}
			}
		})
	}
}

func TestRunScheduledChannelChecks_UsesScheduledCheckModelAndAvailableKey(t *testing.T) {
	var (
		eligibleCalls int
		eligibleModel string
		eligibleAuth  string
		disabledCalls int
	)

	eligibleUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		eligibleCalls++
		eligibleAuth = r.Header.Get("Authorization")

		var payload struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		eligibleModel = payload.Model

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-test","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
	defer eligibleUpstream.Close()

	disabledUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		disabledCalls++
		w.WriteHeader(http.StatusOK)
	}))
	defer disabledUpstream.Close()

	srv := newInMemoryServer(t)
	ctx := context.Background()

	eligible := createScheduledCheckChannel(t, srv, &model.Config{
		Name:                  "eligible-channel",
		URLs:                  model.ChannelURLs{{URL: eligibleUpstream.URL}},
		Enabled:               true,
		ScheduledCheckEnabled: true,
		ScheduledCheckModel:   "gpt-4.1",
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-4o-mini"},
			{Model: "gpt-4.1"},
		},
	},
		&model.APIKey{APIKey: "sk-cooled", KeyStrategy: model.KeyStrategyRoundRobin},
		&model.APIKey{APIKey: "sk-available", KeyStrategy: model.KeyStrategyRoundRobin},
	)

	if err := srv.store.SetKeyCooldown(ctx, eligible.ID, 0, time.Now().Add(10*time.Minute)); err != nil {
		t.Fatalf("SetKeyCooldown failed: %v", err)
	}

	createScheduledCheckChannel(t, srv, &model.Config{
		Name:                  "disabled-channel",
		URLs:                  model.ChannelURLs{{URL: disabledUpstream.URL}},
		Enabled:               false,
		ScheduledCheckEnabled: true,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-4o-mini"}},
	}, &model.APIKey{APIKey: "sk-disabled", KeyStrategy: model.KeyStrategySequential})

	firstSlot := time.Now().Truncate(time.Minute).Add(time.Minute)
	coolUntil := firstSlot.Add(time.Minute)
	if err := srv.store.SetChannelCooldown(ctx, eligible.ID, coolUntil); err != nil {
		t.Fatal(err)
	}
	if err := srv.runScheduledChannelChecks(ctx, firstSlot); err != nil {
		t.Fatal(err)
	}
	if eligibleCalls != 0 {
		t.Fatalf("expected no upstream calls during channel cooldown, got %d", eligibleCalls)
	}
	if err := srv.runScheduledChannelChecks(ctx, coolUntil); err != nil {
		t.Fatalf("runScheduledChannelChecks failed: %v", err)
	}

	if eligibleCalls != 1 {
		t.Fatalf("expected eligible channel tested once, got %d", eligibleCalls)
	}
	if disabledCalls != 0 {
		t.Fatalf("expected disabled channel skipped, got %d calls", disabledCalls)
	}
	if eligibleModel != "gpt-4.1" {
		t.Fatalf("expected scheduled check model used, got %q", eligibleModel)
	}
	if eligibleAuth != "Bearer sk-available" {
		t.Fatalf("expected available key selected, got %q", eligibleAuth)
	}
}

/**
 * @brief 验证 Accio 确认额度窗口期间跳过自动检测，手动检测和窗口到期后的自动检测仍可发送。
 * @param t 测试上下文。
 */
func TestScheduledChannelCheckSkipsConfirmedAccioQuotaWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := newInMemoryServer(t)
		ctx := t.Context()
		var requests []string
		accioTestClient(srv, func(r *http.Request) (*http.Response, error) {
			requests = append(requests, r.URL.Path)
			switch r.URL.Path {
			case "/api/llm/config":
				return accioTestResponse(r, http.StatusOK, accioTestCatalog), nil
			case "/api/adk/llm/generateContent":
				return accioTestResponse(r, http.StatusOK, accioTestCompletion), nil
			default:
				t.Errorf("unexpected Accio endpoint %s", r.URL.Path)
				return accioTestResponse(r, http.StatusNotFound, "{}"), nil
			}
		})
		credential := accioTestCredential(t, "global", "scheduled-accio-token")
		cfg := createScheduledCheckChannel(t, srv, &model.Config{
			Name: "scheduled-accio", AuthType: model.AuthTypeAccioOAuth, OAuthCredential: credential,
			URLs:    model.ChannelURLs{{URL: "https://phoenix-gw.alibaba.com/v1/chat/completions", Protocols: []string{"openai"}}},
			Enabled: true, ScheduledCheckEnabled: true, ScheduledCheckModel: "accio-test",
			ModelEntries: []model.ModelEntry{{Model: "accio-test"}, {Model: "another-accio-model"}},
		})
		now := time.Now()
		const window = 30 * time.Second
		temporary, query, err := srv.store.BeginAccioQuotaCooldown(ctx, cfg.ID, credential, "another-accio-model", now)
		if err != nil || !query {
			t.Fatalf("begin quota cooldown: query=%v, err=%v", query, err)
		}
		confirmed, err := srv.store.ConfirmAccioQuotaWindow(ctx, cfg.ID, credential, "another-accio-model", temporary, now.Add(window))
		if err != nil || !confirmed {
			t.Fatalf("confirm quota window: confirmed=%v, err=%v", confirmed, err)
		}
		// The detection worker may have captured cfg before the channel cooldown changed.
		srv.runScheduledChannelCheck(ctx, cfg, nil, "hello")
		if len(requests) != 0 {
			t.Fatalf("scheduled check sent requests during quota cooldown: %v", requests)
		}

		id := strconv.FormatInt(cfg.ID, 10)
		c, response := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+id+"/test", map[string]any{
			"model": "accio-test", "client_protocol": "openai", "content": "hi",
		}))
		c.Params = gin.Params{{Key: "id", Value: id}}
		srv.HandleChannelTest(c)
		result := mustParseAPIResponse[struct {
			Success bool `json:"success"` ///< 手动检测是否成功。
		}](t, response.Body.Bytes())
		if response.Code != http.StatusOK || !result.Data.Success || len(requests) != 2 {
			t.Fatalf("explicit test during quota cooldown: requests=%v, status=%d, body=%s", requests, response.Code, response.Body.String())
		}
		srv.runScheduledChannelCheck(ctx, cfg, nil, "hello")
		logs, err := srv.store.ListLogs(ctx, now.Add(-time.Second), 10, 0, &model.LogFilter{LogSource: model.LogSourceScheduledCheck})
		if len(requests) != 2 || err != nil || len(logs) != 0 {
			t.Fatalf("scheduled check during quota cooldown: requests=%v, logs=%+v, err=%v", requests, logs, err)
		}

		time.Sleep(window)
		srv.runScheduledChannelCheck(ctx, cfg, nil, "hello")
		logs, err = srv.store.ListLogs(ctx, now, 10, 0, &model.LogFilter{LogSource: model.LogSourceScheduledCheck})
		if len(requests) != 3 || requests[2] != "/api/adk/llm/generateContent" || err != nil || len(logs) != 1 || logs[0].StatusCode != http.StatusOK {
			t.Fatalf("scheduled check after quota reset: requests=%v, logs=%+v, err=%v", requests, logs, err)
		}
	})
}

func TestScheduledCheckSkipsModelVariantWithoutCompatibleKey(t *testing.T) {
	var upstreamModels []string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode upstream request: %v", err)
		}
		upstreamModels = append(upstreamModels, body.Model+"/"+r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chat-1","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	createScheduledCheckChannel(t, srv, &model.Config{
		Name: "scoped-variants", URLs: model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		Enabled:               true, ScheduledCheckEnabled: true, ScheduledCheckModel: "A",
		ModelEntries: []model.ModelEntry{{Model: "A", RedirectModel: "x"}, {Model: "A", RedirectModel: "y"}},
	}, &model.APIKey{APIKey: "only-y", AllowedModels: []string{"A"}, DetectedModels: []string{"y"}})
	ctx := context.Background()
	if err := srv.runScheduledChannelChecks(ctx, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(upstreamModels, ","); got != "y/Bearer only-y" {
		t.Fatalf("upstream model/key pairs=%q, want y/Bearer only-y", got)
	}
	logs, err := srv.store.ListLogs(ctx, time.Now().Add(-time.Minute), 10, 0, &model.LogFilter{LogSource: model.LogSourceScheduledCheck})
	if err != nil || len(logs) != 1 || logs[0].StatusCode != http.StatusOK {
		t.Fatalf("scheduled check logs=%+v err=%v", logs, err)
	}
}

func TestScheduledCheckRotatesEnabledModelVariants(t *testing.T) {
	var upstreamModels []string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode upstream request: %v", err)
		}
		upstreamModels = append(upstreamModels, body.Model)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chat-1","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	createScheduledCheckChannel(t, srv, &model.Config{
		Name: "rotating-variants", URLs: model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		Enabled:               true, ScheduledCheckEnabled: true, ScheduledCheckModel: "A",
		ModelEntries: []model.ModelEntry{{Model: "A", RedirectModel: "x"}, {Model: "A", RedirectModel: "y"}},
	}, &model.APIKey{APIKey: "sk-both", AllowedModels: []string{"A"}})
	ctx := context.Background()
	for range 2 {
		if err := srv.runScheduledChannelChecks(ctx, time.Now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(upstreamModels, ","); got != "x,y" {
		t.Fatalf("upstream models=%q, want x,y", got)
	}
}

func TestScheduledChannelCheckDoesNotProbeDisabledModelRowsThroughWildcard(t *testing.T) {
	var calls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	srv := newInMemoryServer(t)
	cfg := createScheduledCheckChannel(t, srv, &model.Config{
		Name: "disabled-variants", URLs: model.ChannelURLs{{URL: upstream.URL}}, Enabled: true,
		ScheduledCheckEnabled: true, ScheduledCheckModel: "auto",
		ModelEntries: []model.ModelEntry{
			{Model: "auto", RedirectModel: "target-a", Disabled: true},
			{Model: "auto", RedirectModel: "target-b", Disabled: true},
		},
	}, &model.APIKey{APIKey: "sk-test"})
	keys, err := srv.store.GetAPIKeys(context.Background(), cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	srv.runScheduledChannelCheck(context.Background(), cfg, keys, "hello")
	if got := calls.Load(); got != 0 {
		t.Fatalf("scheduled check probed disabled model row %d times", got)
	}
}

func TestRunScheduledChannelChecks_WritesScheduledCheckLogsForRunAndSkip(t *testing.T) {
	called := 0
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-test","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	ctx := context.Background()
	now := time.Now().Add(-time.Minute)

	createScheduledCheckChannel(t, srv, &model.Config{
		Name:                  "scheduled-log-success",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Enabled:               true,
		ScheduledCheckEnabled: true,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-4o-mini"}},
	}, &model.APIKey{APIKey: "sk-success", KeyStrategy: model.KeyStrategySequential})

	createScheduledCheckChannel(t, srv, &model.Config{
		Name:                  "scheduled-log-skip",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Enabled:               true,
		ScheduledCheckEnabled: true,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-4o-mini"}},
	})

	if err := srv.runScheduledChannelChecks(ctx, time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("runScheduledChannelChecks failed: %v", err)
	}

	logs, err := srv.store.ListLogs(ctx, now, 20, 0, &model.LogFilter{LogSource: model.LogSourceScheduledCheck})
	if err != nil {
		t.Fatalf("ListLogs failed: %v", err)
	}
	if called != 1 {
		t.Fatalf("expected one upstream call, got %d", called)
	}
	if len(logs) != 2 {
		t.Fatalf("expected 2 scheduled check logs, got %d", len(logs))
	}

	var successLog, skipLog *model.LogEntry
	for _, entry := range logs {
		switch entry.StatusCode {
		case http.StatusOK:
			successLog = entry
		case 0:
			skipLog = entry
		}
	}
	if successLog == nil {
		t.Fatal("expected scheduled check success log")
	}
	if successLog.LogSource != model.LogSourceScheduledCheck {
		t.Fatalf("success log source = %q, want %q", successLog.LogSource, model.LogSourceScheduledCheck)
	}
	if skipLog == nil {
		t.Fatal("expected scheduled check skip log")
	}
	if skipLog.Message == "" {
		t.Fatal("expected skip log message")
	}
}

func TestRunScheduledChannelChecks_SkipsChannelsWithoutRunnableKey(t *testing.T) {
	called := 0
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	ctx := context.Background()

	created := createScheduledCheckChannel(t, srv, &model.Config{
		Name:                  "all-keys-cooldown",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Enabled:               true,
		ScheduledCheckEnabled: true,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-4o-mini"}},
	}, &model.APIKey{APIKey: "sk-only", KeyStrategy: model.KeyStrategySequential})

	if err := srv.store.SetKeyCooldown(ctx, created.ID, 0, time.Now().Add(10*time.Minute)); err != nil {
		t.Fatalf("SetKeyCooldown failed: %v", err)
	}

	if err := srv.runScheduledChannelChecks(ctx, time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("runScheduledChannelChecks failed: %v", err)
	}
	if called != 0 {
		t.Fatalf("expected no upstream call when all keys cooled down, got %d", called)
	}
}
