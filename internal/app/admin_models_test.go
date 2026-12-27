package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"ccLoad/internal/anthropicauth"
	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/codebuddyauth"
	"ccLoad/internal/codexauth"
	"ccLoad/internal/config"
	"ccLoad/internal/model"
	"ccLoad/internal/storage"
	sqlstore "ccLoad/internal/storage/sql"
	"ccLoad/internal/util"
	"ccLoad/internal/version"

	"github.com/gin-gonic/gin"
)

func TestAdminModels_CodeBuddyLiveCatalog(t *testing.T) {
	for _, scenario := range []string{"live", "refresh", "unavailable"} {
		t.Run(scenario, func(t *testing.T) {
			srv := newInMemoryServer(t)
			var requests, refreshes atomic.Int32
			srv.client = &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v2/plugin/auth/token/refresh" {
					refreshes.Add(1)
					return jsonResponse(r, `{"code":0,"data":{"accessToken":"new","refreshToken":"new-refresh","expiresIn":3600}}`)
				}
				if r.URL.Path != "/v3/config" {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				requests.Add(1)
				if scenario == "unavailable" {
					return jsonResponseStatus(r, 503, `{"error":"down"}`)
				}
				if scenario == "refresh" && r.Header.Get("Authorization") == "Bearer old" {
					return jsonResponseStatus(r, 401, `{}`)
				}
				return jsonResponse(r, `{"code":0,"data":{"agents":[{"name":"cli","models":["z-new-release","a-new-release"]}],"models":[{"id":"z-new-release"},{"id":"glm-4.6"},{"id":"glm-4.6v"},{"id":"glm-4.7"},{"id":"glm-5.0"},{"id":"hunyuan-image-v3.0-art"},{"id":"hy4-preview-x"},{"id":"kimi-k2-thinking"},{"id":"minimax-m2.5"},{"id":"a-new-release"}]}}`)
			})}
			raw, _ := (&codebuddyauth.Credential{AccessToken: "old", RefreshToken: "refresh"}).JSON()
			cfg, err := srv.store.CreateConfig(context.Background(), newCodeBuddyChannel("CodeBuddy", raw))
			if err != nil {
				t.Fatal(err)
			}
			c, w := newTestContext(t, newRequest(http.MethodGet, "/models/fetch", nil))
			c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(cfg.ID)}}
			srv.HandleFetchModels(c)
			result := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
			if scenario == "unavailable" {
				if result.Success {
					t.Fatal("upstream failure fell back to static models")
				}
				return
			}
			if !result.Success || result.Data.Source != "api" || len(result.Data.Models) != 2 || result.Data.Models[0].Model != "a-new-release" {
				t.Fatalf("response %s", w.Body.String())
			}
			if scenario == "refresh" {
				if requests.Load() != 2 || refreshes.Load() != 1 {
					t.Fatalf("requests=%d refreshes=%d", requests.Load(), refreshes.Load())
				}
				stored, err := srv.store.GetConfig(context.Background(), cfg.ID)
				if err != nil {
					t.Fatal(err)
				}
				credential, err := codebuddyauth.ParseCredential([]byte(stored.OAuthCredential))
				if err != nil || credential.AccessToken != "new" {
					t.Fatal("refreshed credential not persisted")
				}
			}
		})
	}
}

/**
 * @brief OpenCode 官方目录按渠道类型区分普通模型和决策模型。
 * @param t 测试上下文。
 */
func TestAdminModels_OpenCodeOfficialDiscoveryCatalog(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	t.Cleanup(cleanup)
	server.channelCache = storage.NewChannelCache(store, time.Minute)
	for _, tc := range []struct {
		name, endpoint, upstream, key, authType string
		wantModels                              []string
	}{
		{
			name: "zen", endpoint: "https://opencode.ai/zen", upstream: "https://opencode.ai/zen/v1/models", key: "personal-key",
			wantModels: []string{"big-pickle", "gpt-5.4", "kimi-k2.5-free"},
		},
		{
			name: "zen system one", endpoint: "https://opencode.ai/zen", upstream: "https://opencode.ai/zen/v1/models", key: "personal-key", authType: model.AuthTypeSystemOne,
			wantModels: []string{"jev-1.13", "jev-1.13-free"},
		},
		{
			name: "other host", endpoint: "https://gateway.example/inference", upstream: "https://gateway.example/inference/v1/models", key: "personal-key",
			wantModels: []string{"big-pickle", "gpt-5.4", "jev-1.13", "jev-1.13-free", "kimi-k2.5-free"},
		},
	} {
		authType, wantProtocol := model.AuthTypeAPIKey, "openai"
		var protocols []string
		if tc.authType == model.AuthTypeSystemOne {
			authType, wantProtocol = tc.authType, util.ProtocolSystemOne
		} else {
			protocols = []string{"openai"}
		}
		for _, saved := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/saved=%v", tc.name, saved), func(t *testing.T) {
				requests := 0
				server.client = &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
					requests++
					if r.URL.String() != tc.upstream || r.Header.Get("Authorization") != "Bearer "+tc.key {
						t.Errorf("catalog request=%s authorization=%q, want %s with Bearer %s", r.URL, r.Header.Get("Authorization"), tc.upstream, tc.key)
					}
					return jsonResponse(r, `{"data":[{"id":"gpt-5.4"},{"id":"jev-1.13"},{"id":"kimi-k2.5-free"},{"id":"jev-1.13-free"},{"id":"big-pickle"}]}`)
				})}
				util.SetModelsFetcherHTTPClientForTesting(server.client)
				t.Cleanup(func() { util.SetModelsFetcherHTTPClientForTesting(sharedTestHTTPClient) })
				var response *httptest.ResponseRecorder
				if saved {
					ctx := context.Background()
					cfg, err := server.store.CreateConfig(ctx, &model.Config{
						Name: tc.name, AuthType: authType, Enabled: true,
						URLs:         model.ChannelURLs{{URL: tc.endpoint, Protocols: protocols}},
						ModelEntries: []model.ModelEntry{{Model: "big-pickle"}},
					})
					if err != nil {
						t.Fatal(err)
					}
					if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "personal-key"}}); err != nil {
						t.Fatal(err)
					}
					c, w := newTestContext(t, newRequest(http.MethodGet, fmt.Sprintf("/admin/channels/%d/models/fetch", cfg.ID), nil))
					c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(cfg.ID)}}
					server.HandleFetchModels(c)
					response = w
				} else {
					c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/fetch", map[string]any{
						"auth_type": authType, "protocol": wantProtocol, "api_keys": []string{"personal-key"},
						"urls": []map[string]any{{"url": tc.endpoint, "protocols": protocols}},
					}))
					server.HandleFetchModelsPreview(c)
					response = w
				}
				result := mustParseAPIResponse[FetchModelsResponse](t, response.Body.Bytes())
				if response.Code != http.StatusOK || !result.Success || result.Data.Source != "api" || result.Data.Protocol != wantProtocol || requests != 1 {
					t.Fatalf("catalog status=%d requests=%d response=%s", response.Code, requests, response.Body.String())
				}
				names := make([]string, 0, len(result.Data.Models))
				for _, entry := range result.Data.Models {
					names = append(names, entry.Model)
					if entry.RedirectModel != entry.Model {
						t.Errorf("model redirect=%q, want %q", entry.RedirectModel, entry.Model)
					}
				}
				slices.Sort(names)
				if !slices.Equal(names, tc.wantModels) {
					t.Fatalf("catalog models=%v, want %v", names, tc.wantModels)
				}
			})
		}
	}
}

/**
 * @brief 决策渠道按官方域名读取原生目录，仅暴露目录内已支持的决策模型。
 * @param t 测试上下文
 */
func TestAdminModels_SystemOneNativeDiscoveryCatalog(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	t.Cleanup(cleanup)
	server.channelCache = storage.NewChannelCache(store, time.Minute)
	for _, tc := range []struct {
		name, endpoint, upstream, authHeader, authValue, catalog string
		wantModels                                               []string
	}{
		{
			name: "gemini root", endpoint: "https://generativelanguage.googleapis.com", upstream: "https://generativelanguage.googleapis.com/v1beta/models",
			authHeader: "X-Goog-Api-Key", authValue: "catalog-key",
			catalog:    `{"models":[{"name":"models/gemini-3-flash-preview"},{"name":"models/gemini-decision-1","supportedGenerationMethods":["createDecision"]}]}`,
			wantModels: []string{"gemini-decision-1"},
		},
		{
			name: "gemini version", endpoint: "https://generativelanguage.googleapis.com/v1beta/", upstream: "https://generativelanguage.googleapis.com/v1beta/models",
			authHeader: "X-Goog-Api-Key", authValue: "catalog-key",
			catalog: `{"models":[{"name":"models/gemini-decision-1"}]}`, wantModels: []string{"gemini-decision-1"},
		},
		{
			name: "gemini endpoint", endpoint: "https://generativelanguage.googleapis.com/v1beta/decisions", upstream: "https://generativelanguage.googleapis.com/v1beta/models",
			authHeader: "X-Goog-Api-Key", authValue: "catalog-key",
			catalog: `{"models":[{"name":"models/gemini-decision-1"}]}`, wantModels: []string{"gemini-decision-1"},
		},
		{
			name: "gemini unavailable", endpoint: "https://generativelanguage.googleapis.com", upstream: "https://generativelanguage.googleapis.com/v1beta/models",
			authHeader: "X-Goog-Api-Key", authValue: "catalog-key",
			catalog: `{"models":[{"name":"models/gemini-3-flash-preview"}]}`,
		},
		{
			name: "openai root", endpoint: "https://api.openai.com", upstream: "https://api.openai.com/v1/models",
			authHeader: "Authorization", authValue: "Bearer catalog-key",
			catalog: `{"data":[{"id":"gpt-5.6-luna"},{"id":"gpt-6-luna"},{"id":"gpt-6"}]}`, wantModels: []string{"gpt-6-luna"},
		},
		{
			name: "openai version", endpoint: "https://api.openai.com/v1/", upstream: "https://api.openai.com/v1/models",
			authHeader: "Authorization", authValue: "Bearer catalog-key",
			catalog: `{"data":[{"id":"gpt-6-luna"}]}`, wantModels: []string{"gpt-6-luna"},
		},
		{
			name: "openai endpoint", endpoint: "https://api.openai.com/v1/decisions", upstream: "https://api.openai.com/v1/models",
			authHeader: "Authorization", authValue: "Bearer catalog-key",
			catalog: `{"data":[{"id":"gpt-6-luna"}]}`, wantModels: []string{"gpt-6-luna"},
		},
		{
			name: "openai unavailable", endpoint: "https://api.openai.com", upstream: "https://api.openai.com/v1/models",
			authHeader: "Authorization", authValue: "Bearer catalog-key",
			catalog: `{"data":[{"id":"gpt-5.6-luna"}]}`,
		},
		{
			name: "aliyun", endpoint: "https://deployment.cn-beijing.maas.aliyuncs.com/compatible-mode/v1", upstream: "https://deployment.cn-beijing.maas.aliyuncs.com/compatible-mode/v1/models",
			authHeader: "Authorization", authValue: "Bearer catalog-key",
			catalog: `{"object":"list","data":[{"id":"qwen-max"}],"has_more":false}`,
		},
		{
			name: "relay", endpoint: "https://generativelanguage.googleapis.com.example/v1", upstream: "https://generativelanguage.googleapis.com.example/v1/models",
			authHeader: "Authorization", authValue: "Bearer catalog-key",
			catalog: `{"models":[{"name":"jev-latest"},{"name":"gemini-decision-1"}]}`, wantModels: []string{"jev-latest", "gemini-decision-1"},
		},
		{
			name: "jev endpoint", endpoint: "https://api.typesafe.ai/v1/systemone", upstream: "https://api.typesafe.ai/v1/models",
			authHeader: "Authorization", authValue: "Bearer catalog-key",
			catalog: `{"models":[{"name":"jev-latest"}]}`, wantModels: []string{"jev-latest"},
		},
		{
			name: "opencode version", endpoint: "https://opencode.ai/zen/v1", upstream: "https://opencode.ai/zen/v1/models",
			authHeader: "Authorization", authValue: "Bearer catalog-key",
			catalog: `{"data":[{"id":"jev-latest"},{"id":"gpt-6"}]}`, wantModels: []string{"jev-latest"},
		},
		{
			name: "opencode endpoint", endpoint: "https://opencode.ai/zen/v1/systemone", upstream: "https://opencode.ai/zen/v1/models",
			authHeader: "Authorization", authValue: "Bearer catalog-key",
			catalog: `{"data":[{"id":"jev-latest"},{"id":"gpt-6"}]}`, wantModels: []string{"jev-latest"},
		},
	} {
		for _, saved := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/saved=%v", tc.name, saved), func(t *testing.T) {
				requests := 0
				client := &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
					requests++
					if r.Method != http.MethodGet || r.URL.String() != tc.upstream || r.Header.Get(tc.authHeader) != tc.authValue {
						t.Errorf("unexpected catalog request: %s %s, headers=%v", r.Method, r.URL, r.Header)
					}
					if tc.authHeader != "Authorization" && r.Header.Get("Authorization") != "" {
						t.Error("Gemini catalog received Bearer authentication")
					}
					return jsonResponse(r, tc.catalog)
				})}
				util.SetModelsFetcherHTTPClientForTesting(client)
				t.Cleanup(func() { util.SetModelsFetcherHTTPClientForTesting(sharedTestHTTPClient) })
				var response *httptest.ResponseRecorder
				if saved {
					ctx := context.Background()
					cfg, err := server.store.CreateConfig(ctx, &model.Config{
						Name: tc.name, AuthType: model.AuthTypeSystemOne, Enabled: true,
						URLs: model.ChannelURLs{{URL: tc.endpoint}}, ModelEntries: []model.ModelEntry{{Model: "old-decision-model"}},
					})
					if err != nil {
						t.Fatal(err)
					}
					if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "catalog-key"}}); err != nil {
						t.Fatal(err)
					}
					c, w := newTestContext(t, newRequest(http.MethodGet, fmt.Sprintf("/admin/channels/%d/models/fetch?protocol=openai&per_key=true", cfg.ID), nil))
					c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(cfg.ID)}}
					server.HandleFetchModels(c)
					response = w
				} else {
					c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/fetch", map[string]any{
						"auth_type": model.AuthTypeSystemOne, "protocol": "openai", "api_keys": []string{"catalog-key"}, "per_key": true,
						"urls": []map[string]any{{"url": tc.endpoint}},
					}))
					server.HandleFetchModelsPreview(c)
					response = w
				}
				result := mustParseAPIResponse[FetchModelsResponse](t, response.Body.Bytes())
				if len(tc.wantModels) == 0 {
					if response.Code != http.StatusOK || result.Success || !strings.Contains(result.Error, "上游未返回任何模型") || requests != 1 {
						t.Fatalf("unavailable decision model: status=%d requests=%d response=%s", response.Code, requests, response.Body.String())
					}
					return
				}
				if response.Code != http.StatusOK || !result.Success || result.Data.Source != "api" || result.Data.Protocol != util.ProtocolSystemOne || requests != 1 {
					t.Fatalf("catalog status=%d requests=%d response=%s", response.Code, requests, response.Body.String())
				}
				names := make([]string, 0, len(result.Data.Models))
				for _, entry := range result.Data.Models {
					names = append(names, entry.Model)
					if entry.RedirectModel != entry.Model {
						t.Errorf("model redirect=%q, want %q", entry.RedirectModel, entry.Model)
					}
				}
				if !slices.Equal(names, tc.wantModels) || len(result.Data.KeyModels) != 1 || !slices.Equal(result.Data.KeyModels[0].Models, result.Data.Models) {
					t.Fatalf("catalog models=%v per-key=%+v, want %v", names, result.Data.KeyModels, tc.wantModels)
				}
			})
		}
	}
}

func TestAdminModels_FetchModelsPreview(t *testing.T) {
	var gotAuth string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o"},{"id":"gpt-4o-mini"}]}`))
	}))
	t.Cleanup(upstream.Close)

	server, _, cleanup := setupAdminTestServer(t)
	defer cleanup()

	t.Run("invalid request", func(t *testing.T) {
		c, w := newTestContext(t, newJSONRequestBytes(http.MethodPost, "/admin/channels/models/fetch", []byte(`{}`)))

		server.HandleFetchModelsPreview(c)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status=%d, want %d", w.Code, http.StatusBadRequest)
		}
	})

	t.Run("success", func(t *testing.T) {
		payload := map[string]any{
			"protocol": " openai ",
			"urls":     []map[string]any{{"url": upstream.URL}},
			"api_keys": []string{"sk-test"},
		}
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/fetch", payload))

		server.HandleFetchModelsPreview(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		var resp struct {
			Success bool                `json:"success"`
			Data    FetchModelsResponse `json:"data"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		if !resp.Success || resp.Data.Source != "api" || len(resp.Data.Models) != 2 {
			t.Fatalf("unexpected resp: %+v", resp)
		}
		if resp.Data.Models[0].RedirectModel != resp.Data.Models[0].Model {
			t.Fatalf("expected redirect_model filled, got %+v", resp.Data.Models[0])
		}
		if gotAuth != "Bearer sk-test" {
			t.Fatalf("Authorization=%q, want %q", gotAuth, "Bearer sk-test")
		}
	})

	t.Run("system one discovery uses decision models API", func(t *testing.T) {
		systemOneUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer ts-key" {
				http.Error(w, "unexpected request", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"models":[{"name":"jev-latest"},{"name":"jev-preview"}]}`))
		}))
		t.Cleanup(systemOneUpstream.Close)

		payload := map[string]any{
			"auth_type": model.AuthTypeSystemOne,
			"urls":      []map[string]any{{"url": systemOneUpstream.URL}},
			"api_keys":  []string{"ts-key"},
			"per_key":   true,
		}
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/fetch", payload))
		server.HandleFetchModelsPreview(c)
		resp := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
		if w.Code != http.StatusOK || !resp.Success || resp.Data.Protocol != "system_one" || len(resp.Data.Models) != 2 || resp.Data.Models[0].Model != "jev-latest" {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}

		payload["urls"] = []map[string]any{{"url": systemOneUpstream.URL, "protocols": []string{"openai"}}}
		c, w = newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/fetch", payload))
		server.HandleFetchModelsPreview(c)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("System One URL protocols status=%d body=%s", w.Code, w.Body.String())
		}

		cfg, err := server.store.CreateConfig(context.Background(), &model.Config{Name: "jev", Enabled: true, AuthType: model.AuthTypeSystemOne,
			URLs: model.ChannelURLs{{URL: systemOneUpstream.URL}}, ModelEntries: []model.ModelEntry{{Model: "jev-latest"}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := server.store.CreateAPIKeysBatch(context.Background(), []*model.APIKey{{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "ts-key"}}); err != nil {
			t.Fatal(err)
		}
		fetched, err := server.fetchModelsForChannel(context.Background(), cfg, "openai", modelFetchFirstAvailableKey)
		if err != nil || fetched.Protocol != "system_one" || len(fetched.Models) != 2 {
			t.Fatalf("saved System One discovery = (%+v, %v)", fetched, err)
		}
	})

	t.Run("multiple keys fall back after key error", func(t *testing.T) {
		var authSequence []string
		multiKeyUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			authSequence = append(authSequence, auth)
			if auth == "Bearer sk-bad" {
				http.Error(w, "rate limit", http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5.4"}]}`))
		}))
		t.Cleanup(multiKeyUpstream.Close)

		payload := map[string]any{
			"protocol": "openai",
			"urls":     []map[string]any{{"url": multiKeyUpstream.URL, "protocols": []string{"openai"}}},
			"api_keys": []string{"sk-bad", "sk-good"},
		}
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/fetch", payload))
		server.HandleFetchModelsPreview(c)

		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
		}
		resp := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
		if !resp.Success || len(resp.Data.Models) != 1 || resp.Data.Models[0].Model != "gpt-5.4" {
			t.Fatalf("unexpected response: %s", w.Body.String())
		}
		wantAuth := []string{"Bearer sk-bad", "Bearer sk-good"}
		if !reflect.DeepEqual(authSequence, wantAuth) {
			t.Fatalf("Authorization sequence=%v, want %v", authSequence, wantAuth)
		}
	})

	t.Run("per-key discovery returns union and scoped results without secrets", func(t *testing.T) {
		perKeyUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.Header.Get("Authorization") {
			case "Bearer sk-a":
				_, _ = w.Write([]byte(`{"data":[{"id":"model-a"},{"id":"common"}]}`))
			case "Bearer sk-b":
				_, _ = w.Write([]byte(`{"data":[{"id":"model-b"},{"id":"common"}]}`))
			default:
				http.Error(w, "invalid api key sk-bad", http.StatusUnauthorized)
			}
		}))
		t.Cleanup(perKeyUpstream.Close)

		payload := map[string]any{
			"protocol": "openai",
			"urls":     []map[string]any{{"url": perKeyUpstream.URL, "protocols": []string{"openai"}}},
			"api_keys": []string{"sk-a", "sk-bad", "sk-b"},
			"per_key":  true,
		}
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/fetch", payload))
		server.HandleFetchModelsPreview(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want 200 body=%s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "sk-a") || strings.Contains(w.Body.String(), "sk-b") {
			t.Fatalf("response leaked API key: %s", w.Body.String())
		}
		resp := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
		if !resp.Success || len(resp.Data.Models) != 3 || len(resp.Data.KeyModels) != 3 {
			t.Fatalf("unexpected per-key response: %s", w.Body.String())
		}
		if resp.Data.KeyModels[0].KeyIndex != 0 || len(resp.Data.KeyModels[0].Models) != 2 {
			t.Fatalf("key 0 result=%+v", resp.Data.KeyModels[0])
		}
		if resp.Data.KeyModels[1].KeyIndex != 1 || resp.Data.KeyModels[1].Error == "" {
			t.Fatalf("key 1 failure=%+v", resp.Data.KeyModels[1])
		}
		if resp.Data.KeyModels[2].KeyIndex != 2 || len(resp.Data.KeyModels[2].Models) != 2 {
			t.Fatalf("key 2 result=%+v", resp.Data.KeyModels[2])
		}
	})

	t.Run("per-key discovery probes keys concurrently and keeps key order", func(t *testing.T) {
		var inFlight atomic.Int32
		bothInFlight := make(chan struct{})
		concurrentUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if inFlight.Add(1) == 2 {
				close(bothInFlight)
			}
			select {
			case <-bothInFlight:
			case <-time.After(2 * time.Second):
				http.Error(w, "keys were probed sequentially", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.Header.Get("Authorization") == "Bearer sk-slow" {
				time.Sleep(50 * time.Millisecond)
				_, _ = w.Write([]byte(`{"data":[{"id":"model-slow"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"model-fast"}]}`))
		}))
		t.Cleanup(concurrentUpstream.Close)

		payload := map[string]any{
			"protocol": "openai",
			"urls":     []map[string]any{{"url": concurrentUpstream.URL, "protocols": []string{"openai"}}},
			"api_keys": []string{"sk-slow", "sk-fast"},
			"per_key":  true,
		}
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/fetch", payload))
		server.HandleFetchModelsPreview(c)
		resp := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
		if !resp.Success || len(resp.Data.KeyModels) != 2 {
			t.Fatalf("unexpected response: %s", w.Body.String())
		}
		for i, want := range []string{"model-slow", "model-fast"} {
			got := resp.Data.KeyModels[i]
			if got.KeyIndex != i || got.Error != "" || len(got.Models) != 1 || got.Models[0].Model != want {
				t.Fatalf("key_models[%d]=%+v, want key %d with %s", i, got, i, want)
			}
			if resp.Data.Models[i].Model != want {
				t.Fatalf("models[%d]=%q, want %q", i, resp.Data.Models[i].Model, want)
			}
		}
	})

	t.Run("per-key discovery fails when every key fails", func(t *testing.T) {
		failedUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "invalid api key sk-secret", http.StatusUnauthorized)
		}))
		t.Cleanup(failedUpstream.Close)

		payload := map[string]any{
			"protocol": "openai",
			"urls":     []map[string]any{{"url": failedUpstream.URL, "protocols": []string{"openai"}}},
			"api_keys": []string{"sk-bad-a", "sk-bad-b"},
			"per_key":  true,
		}
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/fetch", payload))
		server.HandleFetchModelsPreview(c)

		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want 200 body=%s", w.Code, w.Body.String())
		}
		resp := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
		if resp.Success || !strings.Contains(resp.Error, "所有 API Key 模型探测均失败") {
			t.Fatalf("unexpected response: %s", w.Body.String())
		}
		if strings.Contains(w.Body.String(), "sk-secret") {
			t.Fatalf("response leaked upstream error body: %s", w.Body.String())
		}
	})

	t.Run("normalization options preserve upstream model names", func(t *testing.T) {
		normalizationUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"source/OpenAI/GPT-4O"},{"id":"vendor/Claude-SONNET"}]}`))
		}))
		t.Cleanup(normalizationUpstream.Close)

		payload := map[string]any{
			"protocol":                  "openai",
			"urls":                      []map[string]any{{"url": normalizationUpstream.URL}},
			"api_keys":                  []string{"sk-test"},
			"lowercase_models":          true,
			"strip_model_source_prefix": true,
		}
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/fetch", payload))

		server.HandleFetchModelsPreview(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		var resp struct {
			Success bool                `json:"success"`
			Data    FetchModelsResponse `json:"data"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		want := []model.ModelEntry{
			{Model: "gpt-4o", RedirectModel: "source/OpenAI/GPT-4O"},
			{Model: "claude-sonnet", RedirectModel: "vendor/Claude-SONNET"},
		}
		if !resp.Success || !reflect.DeepEqual(resp.Data.Models, want) {
			t.Fatalf("models=%#v, want %#v, body=%s", resp.Data.Models, want, w.Body.String())
		}
	})

}

/**
 * @brief 模型预览、已保存渠道与批量刷新共用默认 UA 和渠道请求头规则，并保留协议认证头。
 * @param t 测试上下文。
 */
func TestAdminModels_DiscoveryRequestHeaders(t *testing.T) {
	defaultUA := "ccLoad/" + version.Version
	for _, tc := range []struct {
		name, mode, protocol, action, wantUA string
		perKey                               bool
	}{
		{name: "preview default", mode: "preview", protocol: "openai", wantUA: defaultUA},
		{name: "preview override", mode: "preview", protocol: "anthropic", action: model.RuleActionOverride, wantUA: "catalog-client/1.0"},
		{name: "preview remove", mode: "preview", protocol: "openai", action: model.RuleActionRemove},
		{name: "preview per key", mode: "preview", protocol: "gemini", action: model.RuleActionOverride, wantUA: "catalog-client/1.0", perKey: true},
		{name: "saved default", mode: "saved", protocol: "codex", wantUA: defaultUA},
		{name: "saved override", mode: "saved", protocol: "anthropic", action: model.RuleActionOverride, wantUA: "catalog-client/1.0"},
		{name: "saved per key remove", mode: "saved", protocol: "openai", action: model.RuleActionRemove, perKey: true},
		{name: "batch override", mode: "batch", protocol: "openai", action: model.RuleActionOverride, wantUA: "catalog-client/1.0", perKey: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys := []string{"sk-first"}
			if tc.perKey {
				keys = append(keys, "sk-second")
			}
			headers := make(chan http.Header, len(keys))
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				headers <- r.Header.Clone()
				w.Header().Set("Content-Type", "application/json")
				if tc.protocol == "gemini" {
					_, _ = io.WriteString(w, `{"models":[{"name":"models/discovered-model"}]}`)
					return
				}
				_, _ = io.WriteString(w, `{"data":[{"id":"discovered-model"}]}`)
			}))
			t.Cleanup(upstream.Close)
			util.SetModelsFetcherHTTPClientForTesting(upstream.Client())
			t.Cleanup(func() { util.SetModelsFetcherHTTPClientForTesting(sharedTestHTTPClient) })
			server, store, cleanup := setupAdminTestServer(t)
			t.Cleanup(cleanup)
			rules := &model.CustomRequestRules{Headers: []model.CustomHeaderRule{
				{Action: model.RuleActionOverride, Name: "Authorization", Value: "Bearer injected"},
				{Action: model.RuleActionOverride, Name: "x-api-key", Value: "injected"},
				{Action: model.RuleActionOverride, Name: "x-goog-api-key", Value: "injected"},
				{Action: model.RuleActionAppend, Name: "X-Refresh-Token", Value: "injected"},
			}}
			if tc.action != "" {
				rules.Headers = append(rules.Headers, model.CustomHeaderRule{Action: tc.action, Name: "User-Agent", Value: tc.wantUA},
					model.CustomHeaderRule{Action: model.RuleActionOverride, Name: "X-Catalog", Value: "first"},
					model.CustomHeaderRule{Action: model.RuleActionAppend, Name: "X-Catalog", Value: "second"})
			}
			urls := model.ChannelURLs{{URL: upstream.URL, Protocols: []string{tc.protocol}}}
			var response *httptest.ResponseRecorder
			if tc.mode == "preview" {
				c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/fetch", map[string]any{
					"urls": urls, "protocol": tc.protocol, "api_keys": keys, "per_key": tc.perKey, "custom_request_rules": rules,
				}))
				server.HandleFetchModelsPreview(c)
				response = w
			} else {
				ctx := context.Background()
				cfg, err := store.CreateConfig(ctx, &model.Config{
					Name: tc.name, Enabled: true, URLs: urls, CustomRequestRules: rules,
					ModelEntries: []model.ModelEntry{{Model: "old-model"}},
				})
				if err != nil {
					t.Fatal(err)
				}
				apiKeys := make([]*model.APIKey, len(keys))
				for i, key := range keys {
					apiKeys[i] = &model.APIKey{ChannelID: cfg.ID, KeyIndex: i, APIKey: key}
				}
				if err := store.CreateAPIKeysBatch(ctx, apiKeys); err != nil {
					t.Fatal(err)
				}
				if tc.mode == "batch" {
					c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/refresh-batch", BatchRefreshModelsRequest{
						ChannelIDs: []int64{cfg.ID}, Mode: "replace",
					}))
					server.HandleBatchRefreshModels(c)
					result := mustParseAPIResponse[struct {
						Results []BatchRefreshModelsItem `json:"results"`
					}](t, w.Body.Bytes())
					if w.Code != http.StatusOK || !result.Success || len(result.Data.Results) != 1 || result.Data.Results[0].Status != "updated" {
						t.Fatalf("batch status=%d body=%s", w.Code, w.Body.String())
					}
					stored, err := store.GetConfig(ctx, cfg.ID)
					if err != nil || len(stored.ModelEntries) != 1 || stored.ModelEntries[0].Model != "discovered-model" {
						t.Fatalf("batch persisted models=%+v error=%v", stored, err)
					}
				} else {
					server.channelCache = storage.NewChannelCache(store, time.Minute)
					c, w := newTestContext(t, newRequest(http.MethodGet, fmt.Sprintf("/admin/channels/%d/models/fetch?per_key=%t", cfg.ID, tc.perKey), nil))
					c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(cfg.ID)}}
					server.HandleFetchModels(c)
					response = w
				}
			}
			if response != nil {
				result := mustParseAPIResponse[FetchModelsResponse](t, response.Body.Bytes())
				if response.Code != http.StatusOK || !result.Success || result.Data.Source != "api" || len(result.Data.Models) != 1 || result.Data.Models[0].Model != "discovered-model" {
					t.Fatalf("fetch status=%d body=%s", response.Code, response.Body.String())
				}
				if tc.perKey && len(result.Data.KeyModels) != len(keys) {
					t.Fatalf("key models=%+v, want %d keys", result.Data.KeyModels, len(keys))
				}
			}
			if len(headers) != len(keys) {
				t.Fatalf("upstream requests=%d, want %d", len(headers), len(keys))
			}
			seenKeys := make([]string, 0, len(keys))
			for range keys {
				header := <-headers
				if got := header.Get("User-Agent"); got != tc.wantUA {
					t.Errorf("User-Agent=%q, want %q", got, tc.wantUA)
				}
				if tc.action == model.RuleActionRemove {
					if _, present := header["User-Agent"]; present {
						t.Errorf("removed User-Agent was sent: %v", header.Values("User-Agent"))
					}
				}
				if tc.action != "" && !slices.Equal(header.Values("X-Catalog"), []string{"first", "second"}) {
					t.Errorf("X-Catalog=%v, want ordered override and append values", header.Values("X-Catalog"))
				}
				key := strings.TrimPrefix(header.Get("Authorization"), "Bearer ")
				if tc.protocol == "gemini" {
					key = header.Get("X-Goog-Api-Key")
				}
				seenKeys = append(seenKeys, key)
				for _, name := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key", "X-Refresh-Token"} {
					want := ""
					if name == "Authorization" && tc.protocol != "gemini" {
						want = "Bearer " + key
					}
					if name == "X-Api-Key" && tc.protocol == "anthropic" || name == "X-Goog-Api-Key" && tc.protocol == "gemini" {
						want = key
					}
					if got := header.Get(name); got != want {
						t.Errorf("%s=%q, want %q", name, got, want)
					}
				}
			}
			slices.Sort(seenKeys)
			if !slices.Equal(seenKeys, keys) {
				t.Fatalf("upstream credentials=%v, want %v", seenKeys, keys)
			}
		})
	}
}

/**
 * @brief 未保存渠道的模型预览在发起上游请求前拒绝非法请求头规则。
 * @param t 测试上下文。
 */
func TestAdminModels_DiscoveryRejectsInvalidHeaderRules(t *testing.T) {
	var requests atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"unexpected-model"}]}`)
	}))
	t.Cleanup(upstream.Close)
	server, _, cleanup := setupAdminTestServer(t)
	t.Cleanup(cleanup)
	for _, rule := range []model.CustomHeaderRule{
		{Action: model.RuleActionOverride, Name: "X-Test\r\nInjected", Value: "value"},
		{Action: model.RuleActionOverride, Name: "User-Agent", Value: "client\r\nX-Injected: value"},
	} {
		t.Run(rule.Name, func(t *testing.T) {
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/fetch", map[string]any{
				"urls": model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}}, "api_keys": []string{"sk-test"},
				"custom_request_rules": &model.CustomRequestRules{Headers: []model.CustomHeaderRule{rule}},
			}))
			server.HandleFetchModelsPreview(c)
			result := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
			if w.Code != http.StatusBadRequest || result.Success || !strings.Contains(result.Error, "custom_request_rules.headers[0]") {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("invalid rules reached upstream %d times", got)
	}
}

/**
 * @brief 模型发现最终错误保留 Cloudflare 验证和 HTTP 状态，不向管理端回显验证页。
 * @param t 测试上下文。
 */
func TestAdminModels_DiscoveryCloudflareChallenge(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		challenge  bool
		perKey     bool
	}{
		{name: "preview", mode: "preview", challenge: true},
		{name: "preview per key", mode: "preview", challenge: true, perKey: true},
		{name: "saved", mode: "saved", challenge: true},
		{name: "saved per key", mode: "saved", challenge: true, perKey: true},
		{name: "batch", mode: "batch", challenge: true},
		{name: "ordinary forbidden", mode: "preview"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.challenge {
					w.Header().Set("cf-mitigated", "challenge")
				}
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `<html>challenge-page-private-marker</html>`)
			}))
			t.Cleanup(upstream.Close)
			server, store, cleanup := setupAdminTestServer(t)
			t.Cleanup(cleanup)
			urls := model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}}
			var response *httptest.ResponseRecorder
			var message string
			if tc.mode == "preview" {
				c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/fetch", map[string]any{
					"urls": urls, "api_keys": []string{"sk-first", "sk-second"}, "per_key": tc.perKey,
				}))
				server.HandleFetchModelsPreview(c)
				response = w
			} else {
				ctx := context.Background()
				cfg, err := store.CreateConfig(ctx, &model.Config{Name: tc.name, Enabled: true, URLs: urls, ModelEntries: []model.ModelEntry{{Model: "old-model"}}})
				if err != nil {
					t.Fatal(err)
				}
				if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "sk-first"}, {ChannelID: cfg.ID, KeyIndex: 1, APIKey: "sk-second"}}); err != nil {
					t.Fatal(err)
				}
				if tc.mode == "batch" {
					c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/refresh-batch", BatchRefreshModelsRequest{ChannelIDs: []int64{cfg.ID}}))
					server.HandleBatchRefreshModels(c)
					result := mustParseAPIResponse[struct {
						Results []BatchRefreshModelsItem `json:"results"`
					}](t, w.Body.Bytes())
					if w.Code != http.StatusOK || !result.Success || len(result.Data.Results) != 1 || result.Data.Results[0].Status != "failed" {
						t.Fatalf("batch status=%d body=%s", w.Code, w.Body.String())
					}
					message = result.Data.Results[0].Error
				} else {
					server.channelCache = storage.NewChannelCache(store, time.Minute)
					c, w := newTestContext(t, newRequest(http.MethodGet, fmt.Sprintf("/admin/channels/%d/models/fetch?per_key=%t", cfg.ID, tc.perKey), nil))
					c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(cfg.ID)}}
					server.HandleFetchModels(c)
					response = w
				}
			}
			if response != nil {
				result := mustParseAPIResponse[FetchModelsResponse](t, response.Body.Bytes())
				if response.Code != http.StatusOK || result.Success {
					t.Fatalf("fetch status=%d body=%s", response.Code, response.Body.String())
				}
				message = result.Error
			}
			if !strings.Contains(message, "HTTP 403") {
				t.Fatalf("upstream status lost: %q", message)
			}
			if tc.challenge && (strings.Contains(message, "challenge-page-private-marker") || strings.Contains(message, "<html>")) {
				t.Fatalf("challenge response leaked: %q", message)
			}
			if got := strings.Contains(message, "Cloudflare"); got != tc.challenge {
				t.Fatalf("Cloudflare classification=%t, want %t: %q", got, tc.challenge, message)
			}
			if tc.challenge && !strings.Contains(message, "验证") {
				t.Fatalf("challenge error lacks actionable explanation: %q", message)
			}
		})
	}
}

func TestAdminModels_FetchModelsUsesChannelProxy(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk-proxy" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"proxied-model"}]}`))
	}))
	t.Cleanup(upstream.Close)

	var proxyHits atomic.Int32
	direct := &http.Transport{Proxy: nil}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if r.URL == nil || !r.URL.IsAbs() {
			http.Error(w, "expected absolute-form proxy request", http.StatusBadGateway)
			return
		}
		out, err := http.NewRequestWithContext(r.Context(), r.Method, r.URL.String(), r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		out.Header = r.Header.Clone()
		out.Header.Del("Proxy-Connection")
		resp, err := direct.RoundTrip(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		for key, values := range resp.Header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(proxy.Close)

	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	t.Cleanup(func() {
		if server.credentialTransports != nil {
			server.credentialTransports.closeAll()
		}
	})

	t.Run("preview", func(t *testing.T) {
		before := proxyHits.Load()
		payload := map[string]any{
			"protocol":  "openai",
			"urls":      []map[string]any{{"url": upstream.URL, "protocols": []string{"openai"}}},
			"api_keys":  []string{"sk-proxy"},
			"proxy_url": proxy.URL,
		}
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/fetch", payload))
		server.HandleFetchModelsPreview(c)
		resp := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
		if w.Code != http.StatusOK || !resp.Success || len(resp.Data.Models) != 1 || resp.Data.Models[0].Model != "proxied-model" {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if proxyHits.Load() <= before {
			t.Fatal("model discovery did not use the channel proxy")
		}
	})

	t.Run("saved channel", func(t *testing.T) {
		server.channelCache = storage.NewChannelCache(store, time.Minute)
		cfg, err := store.CreateConfig(context.Background(), &model.Config{
			Name:     "proxied",
			URLs:     model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
			ProxyURL: proxy.URL,
			Enabled:  true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateAPIKeysBatch(context.Background(), []*model.APIKey{
			{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "sk-proxy"},
		}); err != nil {
			t.Fatal(err)
		}
		before := proxyHits.Load()
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/1/models/fetch", nil))
		c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(cfg.ID)}}
		server.HandleFetchModels(c)
		resp := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
		if w.Code != http.StatusOK || !resp.Success || len(resp.Data.Models) != 1 || resp.Data.Models[0].Model != "proxied-model" {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if proxyHits.Load() <= before {
			t.Fatal("saved channel model discovery did not use proxy_url")
		}
	})

	t.Run("invalid preview proxy", func(t *testing.T) {
		payload := map[string]any{
			"protocol":  "openai",
			"urls":      []map[string]any{{"url": upstream.URL}},
			"api_keys":  []string{"sk-proxy"},
			"proxy_url": "ftp://127.0.0.1:9",
		}
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/fetch", payload))
		server.HandleFetchModelsPreview(c)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid proxy_url") {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("malformed preview proxy with credentials", func(t *testing.T) {
		const username = "preview-fixture-user"
		const password = "preview-fixture-pass"
		payload := map[string]any{
			"protocol":  "openai",
			"urls":      []map[string]any{{"url": upstream.URL}},
			"api_keys":  []string{"sk-proxy"},
			"proxy_url": "socks5://" + username + ":" + password + "%ZZ@proxy.example:1080",
		}
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/fetch", payload))
		server.HandleFetchModelsPreview(c)
		body := w.Body.String()
		if w.Code != http.StatusBadRequest || !strings.Contains(body, "invalid proxy_url") ||
			strings.Contains(body, username) || strings.Contains(body, password) {
			t.Fatalf("status=%d body=%s", w.Code, body)
		}
	})
}

func TestAdminModels_FetchSub2APIBillingPreview(t *testing.T) {
	var gotAuth string
	var gotAccept string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/sub2api/billing" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"object":"sub2api.key_billing",
			"schema_version":1,
			"billing_scope":"token",
			"group_rate_multiplier":1.2,
			"user_rate_multiplier":0.8,
			"resolved_rate_multiplier":0.8,
			"peak_rate_enabled":true,
			"effective_rate_multiplier":1.2,
			"observed_at":"2026-08-02T10:00:00Z"
		}`))
	}))
	t.Cleanup(upstream.Close)

	server, _, cleanup := setupAdminTestServer(t)
	defer cleanup()

	for _, baseURL := range []string{upstream.URL, upstream.URL + "/v1/"} {
		payload := map[string]any{
			"profile":  model.ChannelManagementProfileSub2API,
			"base_url": baseURL,
			"api_key":  "sk-billing-test",
		}
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/billing/fetch", payload))

		server.HandleFetchKeyRate(c)
		if w.Code != http.StatusOK {
			t.Fatalf("baseURL=%q status=%d, want %d, body=%s", baseURL, w.Code, http.StatusOK, w.Body.String())
		}

		var resp struct {
			Success bool                 `json:"success"`
			Data    fetchKeyRateResponse `json:"data"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		if !resp.Success || resp.Data.EffectiveRateMultiplier != 1.2 {
			t.Fatalf("baseURL=%q unexpected resp: %+v", baseURL, resp)
		}
	}

	if gotAuth != "Bearer sk-billing-test" {
		t.Fatalf("Authorization=%q, want %q", gotAuth, "Bearer sk-billing-test")
	}
	if gotAccept != "application/json" {
		t.Fatalf("Accept=%q, want application/json", gotAccept)
	}
}

func TestAdminModels_FetchNewAPIKeyRatePreview(t *testing.T) {
	var calls []string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		if got := r.Header.Get("Authorization"); got != "Bearer management-pat" {
			t.Errorf("Authorization=%q, want management PAT", got)
		}
		if got := r.Header.Get("New-API-User"); got != "42" {
			t.Errorf("New-API-User=%q, want 42", got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/token/search":
			if got := r.URL.Query().Get("token"); got != "new" {
				t.Errorf("token query=%q, want New API relay token prefix", got)
			}
			_, _ = w.Write([]byte(`{
				"success":true,
				"message":"",
				"data":{"items":[{"key":"abcd**********wxyz","group":"vip"}],"total":1}
			}`))
		case "/api/user/self/groups":
			_, _ = w.Write([]byte(`{
				"success":true,
				"message":"",
				"data":{"default":{"ratio":1,"desc":"Default"},"vip":{"ratio":0.75,"desc":"VIP"}}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	server, _, cleanup := setupAdminTestServer(t)
	defer cleanup()
	userID := int64(42)
	payload := map[string]any{
		"profile":      model.ChannelManagementProfileNewAPI,
		"base_url":     upstream.URL,
		"api_key":      "sk-new-api-key",
		"access_token": "management-pat",
		"user_id":      userID,
	}
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/billing/fetch", payload))

	server.HandleFetchKeyRate(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	var resp struct {
		Success bool                 `json:"success"`
		Data    fetchKeyRateResponse `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
	if !resp.Success || resp.Data.EffectiveRateMultiplier != 0.75 {
		t.Fatalf("unexpected resp: %+v, body=%s", resp, w.Body.String())
	}
	wantCalls := []string{"/api/token/search", "/api/user/self/groups"}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("upstream calls=%v, want %v", calls, wantCalls)
	}
	if strings.Contains(w.Body.String(), "management-pat") || strings.Contains(w.Body.String(), "sk-new-api-key") {
		t.Fatalf("response leaked a secret: %s", w.Body.String())
	}
}

func TestAdminModels_FetchNewAPIKeyRateRejectsAutoGroup(t *testing.T) {
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/token/search" {
			t.Errorf("unexpected upstream path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{
			"success":true,
			"message":"",
			"data":{"items":[{"group":"auto"}],"total":1}
		}`))
	}))
	t.Cleanup(upstream.Close)

	server, _, cleanup := setupAdminTestServer(t)
	defer cleanup()
	payload := map[string]any{
		"profile":      model.ChannelManagementProfileNewAPI,
		"base_url":     upstream.URL,
		"api_key":      "sk-auto-key",
		"access_token": "management-pat",
	}
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/billing/fetch", payload))

	server.HandleFetchKeyRate(c)
	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			Code string `json:"code"`
		} `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
	if resp.Success || resp.Data.Code != sub2APIBillingErrorUnsupported {
		t.Fatalf("unexpected resp: %+v, body=%s", resp, w.Body.String())
	}
}

func TestAdminModels_FetchNewAPIKeyRateUsesOwnerGroupForLegacyKey(t *testing.T) {
	var calls []string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/token/search":
			_, _ = w.Write([]byte(`{
				"success":true,
				"message":"",
				"data":{"items":[{"group":""}],"total":1}
			}`))
		case "/api/user/self":
			_, _ = w.Write([]byte(`{
				"success":true,
				"message":"",
				"data":{"group":"default"}
			}`))
		case "/api/user/self/groups":
			_, _ = w.Write([]byte(`{
				"success":true,
				"message":"",
				"data":{"default":{"ratio":1.25,"desc":"Default"}}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	server, _, cleanup := setupAdminTestServer(t)
	defer cleanup()
	payload := map[string]any{
		"profile":      model.ChannelManagementProfileNewAPI,
		"base_url":     upstream.URL,
		"api_key":      "sk-legacy-key",
		"access_token": "management-pat",
	}
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/billing/fetch", payload))

	server.HandleFetchKeyRate(c)
	var resp struct {
		Success bool                 `json:"success"`
		Data    fetchKeyRateResponse `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
	if !resp.Success || resp.Data.EffectiveRateMultiplier != 1.25 {
		t.Fatalf("unexpected resp: %+v, body=%s", resp, w.Body.String())
	}
	wantCalls := []string{"/api/token/search", "/api/user/self", "/api/user/self/groups"}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("upstream calls=%v, want %v", calls, wantCalls)
	}
}

func TestAdminModels_FetchNewAPIKeyRateRejectsNullRatio(t *testing.T) {
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/token/search":
			_, _ = w.Write([]byte(`{
				"success":true,
				"message":"",
				"data":{"items":[{"group":"vip"}],"total":1}
			}`))
		case "/api/user/self/groups":
			_, _ = w.Write([]byte(`{
				"success":true,
				"message":"",
				"data":{"vip":{"ratio":null,"desc":"VIP"}}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	server, _, cleanup := setupAdminTestServer(t)
	defer cleanup()
	payload := map[string]any{
		"profile":      model.ChannelManagementProfileNewAPI,
		"base_url":     upstream.URL,
		"api_key":      "sk-null-ratio",
		"access_token": "management-pat",
	}
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/billing/fetch", payload))

	server.HandleFetchKeyRate(c)
	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			Code string `json:"code"`
		} `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
	if resp.Success || resp.Data.Code != sub2APIBillingErrorInvalid {
		t.Fatalf("unexpected resp: %+v, body=%s", resp, w.Body.String())
	}
}

func TestAdminModels_FetchSub2APIBillingRejectsUntrustedResponses(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		wantCode string
	}{
		{
			name:     "invalid key",
			status:   http.StatusUnauthorized,
			body:     `{"error":{"message":"sk-upstream-secret"}}`,
			wantCode: sub2APIBillingErrorAuthentication,
		},
		{
			name:     "unsupported upstream",
			status:   http.StatusNotFound,
			body:     `not a Sub2API server`,
			wantCode: sub2APIBillingErrorUnsupported,
		},
		{
			name:     "key without billing group",
			status:   http.StatusForbidden,
			body:     `{"error":{"type":"permission_error"}}`,
			wantCode: sub2APIBillingErrorPermission,
		},
		{
			name:     "method unsupported",
			status:   http.StatusMethodNotAllowed,
			body:     `method not allowed`,
			wantCode: sub2APIBillingErrorUnsupported,
		},
		{
			name:   "inconsistent resolved rate",
			status: http.StatusOK,
			body: `{
				"object":"sub2api.key_billing",
				"schema_version":1,
				"billing_scope":"token",
				"group_rate_multiplier":0.5,
				"resolved_rate_multiplier":0.8,
				"effective_rate_multiplier":0.8,
				"observed_at":"2026-08-02T10:00:00Z"
			}`,
			wantCode: sub2APIBillingErrorInvalid,
		},
		{
			name:   "negative effective rate",
			status: http.StatusOK,
			body: `{
				"object":"sub2api.key_billing",
				"schema_version":1,
				"billing_scope":"token",
				"group_rate_multiplier":0.5,
				"resolved_rate_multiplier":0.5,
				"effective_rate_multiplier":-1,
				"observed_at":"2026-08-02T10:00:00Z"
			}`,
			wantCode: sub2APIBillingErrorInvalid,
		},
		{
			name:   "invalid observation time",
			status: http.StatusOK,
			body: `{
				"object":"sub2api.key_billing",
				"schema_version":1,
				"billing_scope":"token",
				"group_rate_multiplier":0.5,
				"resolved_rate_multiplier":0.5,
				"effective_rate_multiplier":0.5,
				"observed_at":"yesterday"
			}`,
			wantCode: sub2APIBillingErrorInvalid,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			t.Cleanup(upstream.Close)

			server, _, cleanup := setupAdminTestServer(t)
			defer cleanup()
			payload := map[string]any{
				"profile":  model.ChannelManagementProfileSub2API,
				"base_url": upstream.URL,
				"api_key":  "sk-request-secret",
			}
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/billing/fetch", payload))

			server.HandleFetchKeyRate(c)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
			}
			var resp struct {
				Success bool `json:"success"`
				Data    struct {
					Code string `json:"code"`
				} `json:"data"`
			}
			mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
			if resp.Success || resp.Data.Code != tt.wantCode {
				t.Fatalf("unexpected resp: %+v, body=%s", resp, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "sk-upstream-secret") || strings.Contains(w.Body.String(), "sk-request-secret") {
				t.Fatalf("response leaked a secret: %s", w.Body.String())
			}
		})
	}
}

func TestAdminModels_FetchSub2APIBillingDoesNotFollowRedirects(t *testing.T) {
	redirectTargetCalled := false
	redirectTarget := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectTargetCalled = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"object":"sub2api.key_billing",
			"schema_version":1,
			"billing_scope":"token",
			"group_rate_multiplier":0.5,
			"resolved_rate_multiplier":0.5,
			"effective_rate_multiplier":0.5,
			"observed_at":"2026-08-02T10:00:00Z"
		}`))
	}))
	t.Cleanup(redirectTarget.Close)

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTarget.URL+"/v1/sub2api/billing", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(upstream.Close)

	server, _, cleanup := setupAdminTestServer(t)
	defer cleanup()
	payload := map[string]any{
		"profile":  model.ChannelManagementProfileSub2API,
		"base_url": upstream.URL,
		"api_key":  "sk-redirect-secret",
	}
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/billing/fetch", payload))

	server.HandleFetchKeyRate(c)
	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			Code string `json:"code"`
		} `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
	if resp.Success || resp.Data.Code != sub2APIBillingErrorAPI {
		t.Fatalf("unexpected resp: %+v, body=%s", resp, w.Body.String())
	}
	if redirectTargetCalled {
		t.Fatal("billing probe followed an upstream redirect")
	}
}

func TestAdminModels_HandleFetchModels(t *testing.T) {
	// upstream: 先返回成功，再返回错误
	var call int
	var gotAuth string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		call++
		gotAuth = r.Header.Get("Authorization")
		if call == 1 {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o"}]}`))
			return
		}
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	t.Cleanup(upstream.Close)

	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	// 需要 channelCache
	server.channelCache = storage.NewChannelCache(store, time.Minute)

	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "c1",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "m1"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "sk-disabled", KeyStrategy: model.KeyStrategySequential, Disabled: true},
		{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "sk-test", KeyStrategy: model.KeyStrategySequential},
	}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	t.Run("success", func(t *testing.T) {
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/1/models/fetch", nil))
		c.Params = gin.Params{{Key: "id", Value: "1"}}

		server.HandleFetchModels(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}
		var resp struct {
			Success bool                `json:"success"`
			Data    FetchModelsResponse `json:"data"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		if !resp.Success || len(resp.Data.Models) != 1 || resp.Data.Models[0].Model != "gpt-4o" {
			t.Fatalf("unexpected resp: %+v", resp)
		}
		if gotAuth != "Bearer sk-test" {
			t.Fatalf("Authorization=%q, want %q", gotAuth, "Bearer sk-test")
		}
	})

	t.Run("upstream error returns 200 with success=false", func(t *testing.T) {
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/1/models/fetch", nil))
		c.Params = gin.Params{{Key: "id", Value: "1"}}

		server.HandleFetchModels(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d", w.Code, http.StatusOK)
		}
		var resp struct {
			Success bool   `json:"success"`
			Error   string `json:"error"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		if resp.Success || resp.Error == "" {
			t.Fatalf("expected success=false with error, got %+v", resp)
		}
	})
}

/**
 * @brief 验证手动获取和批量刷新只合并同组有 high 的思考档，保留上游名称和独立变体。
 * @param t 测试上下文。
 */
func TestAdminModels_HandleFetchModels_AntigravityOAuth(t *testing.T) {
	const accessToken = "antigravity-access-token-that-must-not-leak"
	var primaryUnavailable atomic.Bool
	var primaryCalls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1internal:fetchAvailableModels" {
			t.Fatalf("request = %s %s", r.Method, r.URL.String())
		}
		if r.URL.RawQuery != "" || strings.Contains(r.URL.String(), accessToken) {
			t.Fatalf("模型发现 URL 泄漏凭证: %s", r.URL.String())
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+accessToken {
			t.Fatalf("Authorization = %q", got)
		}
		var request struct {
			Project string `json:"project"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if request.Project != "project-models" {
			t.Fatalf("project = %q", request.Project)
		}
		if primaryUnavailable.Load() {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"models":{
			"CLAUDE-SONNET-5-5-HIGH":{},
			"claude-sonnet-5-5-low":{},
			"claude-sonnet-5-5-medium":{},
			"chat_20706":{},
			"chat_23310":{},
			"gemini-2.5-flash-thinking":{},
			"gemini-2.5-pro":{},
			"gemini-3-flash":{},
			"gemini-3.8-flash-medium":{},
			"gemini-4-hydrogen":{},
			"gemini-4-hydrogen-minimal":{},
			"gemini-4-hydrogen-high":{},
			"gemini-4-hydrogen-max":{},
			"gemini-4-hydrogen-sonar":{},
			"gemini-4-hydrogen-tiered":{},
			"gemini-4-hydrogen-tiered-high":{},
			"gemini-4-hydrogen-tiered-xhigh":{},
			"gemini-helium-high":{},
			"gemini-helium-tiered-high":{},
			"gemini-helium-tiered-xhigh":{},
			"tab_flash_lite_preview":{},
			"tab_jump_flash_lite_preview":{},
			"upstream-only-model":{}
		}}`))
	}))
	t.Cleanup(upstream.Close)
	var fallbackCalls atomic.Int32
	fallback := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1internal:fetchAvailableModels" {
			t.Errorf("fallback request = %s %s", r.Method, r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"models":{"gemini-3.8-flash-high":{}}}`)
	}))
	t.Cleanup(fallback.Close)

	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.channelCache = storage.NewChannelCache(store, time.Minute)
	server.urlSelector = NewURLSelector()
	server.antigravityService = antigravityauth.NewService(upstream.Client())
	server.antigravityCredentials = newAntigravityCredentialManager(server.antigravityService, store, nil, nil)

	credential := &antigravityauth.Credential{
		Type: antigravityauth.ChannelType, AccessToken: accessToken, RefreshToken: "refresh-token",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Email: "models@example.com", ProjectID: "project-models",
	}
	payload, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := store.CreateConfig(context.Background(), &model.Config{
		Name: "Antigravity models", AuthType: model.AuthTypeAntigravityOAuth, OAuthCredential: payload,
		URLs: model.ChannelURLs{
			{URL: upstream.URL, Protocols: []string{"gemini"}},
			{URL: fallback.URL, Protocols: []string{"gemini"}},
		},
		ModelEntries: []model.ModelEntry{{Model: "existing-model"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// An unexplored fallback must not replace the primary's newer model catalog.
	server.urlSelector.RecordLatency(cfg.ID, upstream.URL, time.Second)

	c, w := newTestContext(t, newRequest(http.MethodGet, fmt.Sprintf("/admin/channels/%d/models/fetch", cfg.ID), nil))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", cfg.ID)}}
	server.HandleFetchModels(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), accessToken) {
		t.Fatalf("response leaked OAuth token: %s", w.Body.String())
	}
	resp := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
	want := []model.ModelEntry{
		{Model: "CLAUDE-SONNET-5-5-HIGH", RedirectModel: "CLAUDE-SONNET-5-5-HIGH"},
		{Model: "gemini-3-flash", RedirectModel: "gemini-3-flash"},
		{Model: "gemini-3.8-flash-medium", RedirectModel: "gemini-3.8-flash-medium"},
		{Model: "gemini-4-hydrogen", RedirectModel: "gemini-4-hydrogen"},
		{Model: "gemini-4-hydrogen-high", RedirectModel: "gemini-4-hydrogen-high"},
		{Model: "gemini-4-hydrogen-tiered", RedirectModel: "gemini-4-hydrogen-tiered"},
		{Model: "gemini-helium-high", RedirectModel: "gemini-helium-high"},
		{Model: "upstream-only-model", RedirectModel: "upstream-only-model"},
	}
	if !resp.Success || !reflect.DeepEqual(resp.Data.Models, want) || resp.Data.Protocol != "gemini" {
		t.Fatalf("unexpected response: %s", w.Body.String())
	}

	batchRequest := map[string]any{"channel_ids": []int64{cfg.ID}, "mode": "replace"}
	batchContext, batchResponse := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/refresh-batch", batchRequest))
	server.HandleBatchRefreshModels(batchContext)
	var batchResult struct {
		Success bool `json:"success"`
		Data    struct {
			Updated int `json:"updated"`
			Failed  int `json:"failed"`
		} `json:"data"`
	}
	mustUnmarshalJSON(t, batchResponse.Body.Bytes(), &batchResult)
	if batchResponse.Code != http.StatusOK || !batchResult.Success || batchResult.Data.Updated != 1 || batchResult.Data.Failed != 0 {
		t.Fatalf("unexpected batch response: %s", batchResponse.Body.String())
	}
	persisted, err := store.GetConfig(context.Background(), cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantPersisted := make([]string, len(resp.Data.Models))
	for i, entry := range resp.Data.Models {
		if entry.RedirectModel != entry.Model {
			t.Fatalf("model[%d]=%+v, want identity redirect", i, entry)
		}
		wantPersisted[i] = entry.Model
	}
	if !reflect.DeepEqual(persisted.GetModels(), wantPersisted) {
		t.Fatalf("persisted models = %#v, want %#v", persisted.GetModels(), wantPersisted)
	}
	if got := fallbackCalls.Load(); got != 0 {
		t.Fatalf("fallback calls = %d, want 0 while the primary succeeds", got)
	}

	for _, tt := range []struct {
		name             string
		unavailable      bool
		disabled         bool
		wantPrimaryCalls int32
	}{
		{name: "primary error falls back", unavailable: true, wantPrimaryCalls: 1},
		{name: "disabled primary is skipped", disabled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			primaryUnavailable.Store(tt.unavailable)
			if tt.disabled {
				server.urlSelector.DisableURL(cfg.ID, upstream.URL)
				defer server.urlSelector.EnableURL(cfg.ID, upstream.URL)
			}
			beforePrimary, beforeFallback := primaryCalls.Load(), fallbackCalls.Load()
			c, w := newTestContext(t, newRequest(http.MethodGet, fmt.Sprintf("/admin/channels/%d/models/fetch", cfg.ID), nil))
			c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", cfg.ID)}}
			server.HandleFetchModels(c)
			resp := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
			wantFallback := []model.ModelEntry{{Model: "gemini-3.8-flash-high", RedirectModel: "gemini-3.8-flash-high"}}
			if w.Code != http.StatusOK || !resp.Success || !reflect.DeepEqual(resp.Data.Models, wantFallback) {
				t.Fatalf("unexpected fallback response: %s", w.Body.String())
			}
			if primaryCalls.Load()-beforePrimary != tt.wantPrimaryCalls || fallbackCalls.Load()-beforeFallback != 1 {
				t.Fatalf("request counts: primary=%d fallback=%d", primaryCalls.Load()-beforePrimary, fallbackCalls.Load()-beforeFallback)
			}
		})
	}
}

/**
 * @brief 验证模型发现保留 daily 的失败，并允许显式覆盖上游地址。
 * @param t 测试上下文。
 */
func TestAdminModels_HandleFetchModels_AntigravityDefaultEndpoints(t *testing.T) {
	for _, tt := range []struct {
		name          string
		configuredURL string
		overrideURL   string
		dailyFails    bool
		wantURL       string
	}{
		{
			name: "legacy production URL uses daily", configuredURL: antigravityProdBaseURL,
			wantURL: antigravityDailyBaseURL,
		},
		{
			name: "daily failure is preserved", configuredURL: antigravityDailyBaseURL, dailyFails: true,
			wantURL: antigravityDailyBaseURL,
		},
		{
			name: "explicit global URL overrides provider defaults", configuredURL: antigravityDailyBaseURL,
			overrideURL: antigravityProdBaseURL, wantURL: antigravityProdBaseURL,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := newInMemoryServerWithSettings(t, map[string]string{config.AntigravityURLSettingKey: tt.overrideURL})
			var gotURLs []string
			server.antigravityClient = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodPost || req.URL.Path != "/v1internal:fetchAvailableModels" {
					t.Errorf("model discovery request = %s %s", req.Method, req.URL.Path)
				}
				baseURL := req.URL.Scheme + "://" + req.URL.Host
				gotURLs = append(gotURLs, baseURL)
				status := http.StatusOK
				body := `{"models":{"upstream-only-model":{}}}`
				if tt.dailyFails && baseURL == antigravityDailyBaseURL {
					status = http.StatusServiceUnavailable
					body = `{"error":{"message":"temporarily unavailable"}}`
				} else if tt.dailyFails {
					status = http.StatusForbidden
					body = `{"error":{"message":"Sandbox Service Lockdown"}}`
				}
				return &http.Response{
					StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(body)), Request: req,
				}, nil
			})}
			cfg := createAntigravityOAuthChannelForAdminTest(t, server, tt.configuredURL)
			channelID := fmt.Sprintf("%d", cfg.ID)
			c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/"+channelID+"/models/fetch", nil))
			c.Params = gin.Params{{Key: "id", Value: channelID}}
			server.HandleFetchModels(c)

			resp := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
			wantModels := []model.ModelEntry{{Model: "upstream-only-model", RedirectModel: "upstream-only-model"}}
			if w.Code != http.StatusOK {
				t.Fatalf("unexpected HTTP status %d: %s", w.Code, w.Body.String())
			}
			if tt.dailyFails {
				if resp.Success || !strings.Contains(resp.Error, "Antigravity metadata upstream returned HTTP 503") {
					t.Errorf("daily error was not preserved: %s", w.Body.String())
				}
			} else if !resp.Success || !reflect.DeepEqual(resp.Data.Models, wantModels) {
				t.Fatalf("unexpected model response: %s", w.Body.String())
			}
			if wantURLs := []string{tt.wantURL}; !reflect.DeepEqual(gotURLs, wantURLs) {
				t.Fatalf("model discovery URLs = %v, want %v", gotURLs, wantURLs)
			}
			persisted, err := server.store.GetConfig(context.Background(), cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(persisted.URLs, cfg.URLs) {
				t.Fatalf("model discovery changed persisted URLs: %v", persisted.URLs)
			}
		})
	}
}

/**
 * @brief 验证渠道 URL 与全局 URL 均能选择账号授权的 AICode 模型目录。
 * @param t 测试上下文。
 */
func TestAdminModels_HandleFetchModels_AntigravityAICodeCatalog(t *testing.T) {
	const catalog = `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["agent"]}},"availableExperiences":[{"name":"agent","model":{"modelId":"account-specific-model"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M660"}}]}`
	for _, tc := range []struct {
		name, configuredURL, overrideURL string
		catalogDenied                    bool
	}{
		{name: "channel URL", configuredURL: antigravityauth.AICodeAPIBaseURL},
		{name: "global override", configuredURL: antigravityDailyBaseURL, overrideURL: antigravityauth.AICodeAPIBaseURL},
		{name: "denied catalog", configuredURL: antigravityauth.AICodeAPIBaseURL, catalogDenied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newInMemoryServerWithSettings(t, map[string]string{config.AntigravityURLSettingKey: tc.overrideURL})
			server.antigravityService.ClientID = "configured-client"
			server.antigravityService.ClientSecret = "configured-secret"
			var paths []string
			server.antigravityClient = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				paths = append(paths, req.URL.Path)
				switch req.URL.Path {
				case "/token":
					return jsonResponse(req, `{"scope":"`+antigravityauth.AICodeScope+`","access_token":"scoped-token","expires_in":3600}`)
				case "/v1alpha:fetchLicenses", "/v1alpha:fetchConfig":
					if req.URL.Host != "aicode.googleapis.com" || req.Header.Get("Authorization") != "Bearer scoped-token" {
						t.Fatalf("unexpected catalog request: %s %v", req.URL, req.Header)
					}
					if req.URL.Path == "/v1alpha:fetchLicenses" {
						return jsonResponse(req, `{"licenses":[{"userTier":"paid-tier"}]}`)
					}
					if tc.catalogDenied {
						return jsonResponseStatus(req, http.StatusForbidden, `{"error":{"code":403,"status":"PERMISSION_DENIED"}}`)
					}
					return jsonResponse(req, catalog)
				default:
					t.Fatalf("unexpected upstream request: %s", req.URL)
					return nil, nil
				}
			})}
			cfg := createAntigravityOAuthChannelForAdminTest(t, server, tc.configuredURL)
			channelID := fmt.Sprint(cfg.ID)
			c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/"+channelID+"/models/fetch", nil))
			c.Params = gin.Params{{Key: "id", Value: channelID}}
			server.HandleFetchModels(c)
			resp := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
			if tc.catalogDenied {
				if resp.Success || !strings.Contains(w.Body.String(), "HTTP 403") {
					t.Fatalf("denied catalog response: %s", w.Body.String())
				}
			} else if w.Code != http.StatusOK || !resp.Success || !slices.Equal(resp.Data.Models, []model.ModelEntry{{Model: "account-specific-model", RedirectModel: "account-specific-model"}}) {
				t.Fatalf("unexpected catalog response: %s", w.Body.String())
			}
			if !slices.Equal(paths, []string{"/token", "/v1alpha:fetchLicenses", "/v1alpha:fetchConfig"}) {
				t.Fatalf("upstream requests = %v", paths)
			}
		})
	}
}

/**
 * @brief 验证管理接口使用账号凭证发现全部分页模型，并在认证失效时刷新。
 * @param t 测试上下文
 */
func TestAdminModels_HandleFetchModels_AnthropicOAuthIncludesCurrentModels(t *testing.T) {
	for _, refresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("refresh=%t", refresh), func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			server.channelCache = storage.NewChannelCache(store, time.Minute)
			var requests, refreshes int
			server.client = &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/oauth/token" {
					refreshes++
					return jsonResponse(r, `{"access_token":"new-token","refresh_token":"new-refresh","expires_in":3600,"token_type":"Bearer"}`)
				}
				if r.URL.String() != "https://anthropic-models.test/v1/models" && r.URL.String() != "https://anthropic-models.test/v1/models?after_id=claude-haiku-5-5" {
					t.Errorf("unexpected URL %s", r.URL)
				}
				if r.Method != http.MethodGet || r.Header.Get("anthropic-version") != "2023-06-01" || r.Header.Get("anthropic-beta") != "oauth-2025-04-20" {
					t.Errorf("unexpected model request: method=%s headers=%v", r.Method, r.Header)
				}
				if r.Header.Get("x-api-key") != "" {
					t.Error("OAuth request must use Bearer authentication")
				}
				requests++
				if refresh && r.Header.Get("Authorization") == "Bearer old-token" {
					return jsonResponseStatus(r, http.StatusUnauthorized, `{}`)
				}
				wantToken := "Bearer old-token"
				if refresh {
					wantToken = "Bearer new-token"
				}
				if r.Header.Get("Authorization") != wantToken {
					t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
				}
				if r.URL.Query().Get("after_id") == "" {
					return jsonResponse(r, `{"data":[{"id":"claude-haiku-5-5"}],"has_more":true,"last_id":"claude-haiku-5-5"}`)
				}
				return jsonResponse(r, `{"data":[{"id":"claude-fable-5-2"}],"has_more":false,"last_id":"claude-fable-5-2"}`)
			})}
			service := anthropicauth.NewService(server.client)
			service.TokenURL = "https://anthropic-models.test/v1/oauth/token"
			server.anthropicCredentials = newAnthropicCredentialManager(service, store, server.getClientForChannel, nil)
			raw, err := (&anthropicauth.Credential{
				Type: anthropicauth.ChannelType, AccessToken: "old-token", RefreshToken: "old-refresh",
				Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			}).JSON()
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := store.CreateConfig(context.Background(), &model.Config{
				Name: "Anthropic models", AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: string(raw),
				URLs:         model.ChannelURLs{{URL: "https://anthropic-models.test", Protocols: []string{"anthropic"}}},
				ModelEntries: []model.ModelEntry{{Model: "existing-model"}}, Enabled: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			c, w := newTestContext(t, newRequest(http.MethodGet, fmt.Sprintf("/admin/channels/%d/models/fetch", cfg.ID), nil))
			c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(cfg.ID)}}
			server.HandleFetchModels(c)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			resp := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
			want := []model.ModelEntry{{Model: "claude-fable-5-2", RedirectModel: "claude-fable-5-2"}, {Model: "claude-haiku-5-5", RedirectModel: "claude-haiku-5-5"}}
			if !resp.Success || resp.Data.Protocol != "anthropic" || resp.Data.Source != "api" || !reflect.DeepEqual(resp.Data.Models, want) {
				t.Fatalf("unexpected response: %s", w.Body.String())
			}
			wantRequests, wantRefreshes := 2, 0
			if refresh {
				wantRequests, wantRefreshes = 3, 1
			}
			if requests != wantRequests || refreshes != wantRefreshes {
				t.Fatalf("requests=%d refreshes=%d", requests, refreshes)
			}
			persisted, err := store.GetConfig(context.Background(), cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(persisted.ModelEntries, cfg.ModelEntries) {
				t.Fatal("fetching models changed channel model configuration")
			}
		})
	}
}

/**
 * @brief 验证上游目录失败和无效分页直接报错，不以预设模型掩盖错误。
 * @param t 测试上下文
 */
func TestAdminModels_AnthropicOAuthCatalogErrors(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "unavailable", status: http.StatusServiceUnavailable, body: `{}`},
		{name: "malformed JSON", status: http.StatusOK, body: `{`},
		{name: "missing cursor", status: http.StatusOK, body: `{"data":[{"id":"claude-fable-5-2"}],"has_more":true}`},
		{name: "repeated cursor", status: http.StatusOK, body: `{"data":[{"id":"claude-fable-5-2"}],"has_more":true,"last_id":"same-cursor"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			calls := 0
			server.client = &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
				calls++
				return jsonResponseStatus(r, test.status, test.body)
			})}
			server.anthropicCredentials = newAnthropicCredentialManager(anthropicauth.NewService(server.client), store, server.getClientForChannel, nil)
			raw, err := (&anthropicauth.Credential{Type: anthropicauth.ChannelType, AccessToken: "token", RefreshToken: "refresh", Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339)}).JSON()
			if err != nil {
				t.Fatal(err)
			}
			cfg := &model.Config{AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: string(raw), URLs: model.ChannelURLs{{URL: "https://anthropic-models.test", Protocols: []string{"anthropic"}}}}
			resp, err := server.fetchModelsForChannel(context.Background(), cfg, "", modelFetchFirstAvailableKey)
			if err == nil || resp != nil {
				t.Fatalf("response=%+v error=%v", resp, err)
			}
			wantCalls := 1
			if test.name == "repeated cursor" {
				wantCalls = 2
			}
			if calls != wantCalls {
				t.Fatalf("calls=%d want=%d", calls, wantCalls)
			}
		})
	}
}

func TestAdminModels_HandleFetchModels_AntigravityCapacityDoesNotCooldownURLs(t *testing.T) {
	const capacityBody = `{"error":{"code":503,"message":"No capacity available for model claude-sonnet-4-6 on the server","status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED","domain":"cloudcode-pa.googleapis.com","metadata":{"error_number":"2010","model":"claude-sonnet-4-6"}}]}}`
	var calls atomic.Int32
	newCapacityUpstream := func() *testHTTPServer {
		return newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.URL.Path != "/v1internal:fetchAvailableModels" {
				t.Fatalf("request path = %s", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, capacityBody)
		}))
	}
	first := newCapacityUpstream()
	second := newCapacityUpstream()
	t.Cleanup(first.Close)
	t.Cleanup(second.Close)

	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.channelCache = storage.NewChannelCache(store, time.Minute)
	server.urlSelector = NewURLSelector()
	server.antigravityService = antigravityauth.NewService(first.Client())
	server.antigravityCredentials = newAntigravityCredentialManager(server.antigravityService, store, nil, nil)

	credential := &antigravityauth.Credential{
		Type: antigravityauth.ChannelType, AccessToken: "at-capacity", RefreshToken: "rt-capacity",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Email: "capacity@example.com", ProjectID: "project-capacity",
	}
	payload, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := store.CreateConfig(context.Background(), &model.Config{
		Name: "Antigravity capacity models", AuthType: model.AuthTypeAntigravityOAuth, OAuthCredential: payload,
		URLs: model.ChannelURLs{
			{URL: first.URL, Protocols: []string{"gemini"}},
			{URL: second.URL, Protocols: []string{"gemini"}},
		},
		ModelEntries: []model.ModelEntry{{Model: "claude-sonnet-4-6"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	c, w := newTestContext(t, newRequest(http.MethodGet, fmt.Sprintf("/admin/channels/%d/models/fetch", cfg.ID), nil))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", cfg.ID)}}
	server.HandleFetchModels(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200, body=%s", w.Code, w.Body.String())
	}
	var response struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &response)
	if response.Success || !strings.Contains(response.Error, "MODEL_CAPACITY_EXHAUSTED") {
		t.Fatalf("capacity response was not preserved: %+v", response)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("model fetch calls=%d, want 2", got)
	}
	for _, rawURL := range []string{first.URL, second.URL} {
		if server.urlSelector.IsCooledDown(cfg.ID, rawURL) {
			t.Fatalf("model capacity exhaustion must not cool URL %s", rawURL)
		}
	}
}

/**
 * @brief 验证模型发现与批量刷新合并套餐允许的图片模型，去重并保留原始能力快照和自定义价格
 * @param t 测试上下文
 */
func TestAdminModels_HandleFetchModels_CodexOAuth(t *testing.T) {
	for _, plan := range []string{"free", "pro", "unknown"} {
		t.Run(plan, func(t *testing.T) {
			const accessToken = "codex-access-token-that-must-not-leak"
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			server.channelCache = storage.NewChannelCache(store, time.Minute)
			var manifestRequests atomic.Int32
			server.client = &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
				manifestRequests.Add(1)
				if r.URL.Path != "/backend-api/codex/models" || r.URL.Query().Get("client_version") != codexauth.DefaultClientVersion ||
					r.Header.Get("Authorization") != "Bearer "+accessToken || r.Header.Get("ChatGPT-Account-Id") != "account-models" {
					t.Fatalf("unexpected Codex manifest request: %s, headers=%v", r.URL, r.Header)
				}
				return jsonResponse(r, `{"models":[{"slug":"gpt-6-astra","service_tiers":[{"id":"ultrafast","name":"Ultrafast","description":"Lowest latency; 6x Standard token pricing."}]},{"slug":"unknown-tier"},{"slug":"no-tiers","service_tiers":[]},{"slug":"gpt-image-2.6"}]}`)
			})}
			server.codexCredentials = newCodexCredentialManager(codexauth.NewService(server.client), store, nil, nil)

			credential := &codexauth.Credential{
				Type: codexauth.ChannelType, AccessToken: accessToken, RefreshToken: "refresh-token",
				Expired: time.Now().UTC().Add(30 * 24 * time.Hour).Format(time.RFC3339), AccountID: "account-models", PlanType: plan,
			}
			payload, err := credential.JSON()
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := store.CreateConfig(context.Background(), &model.Config{
				Name: "Codex models", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: payload,
				URLs:         model.ChannelURLs{{URL: codexUpstreamURL, Exact: true, Protocols: []string{"codex"}}},
				ModelEntries: []model.ModelEntry{{Model: "gpt-6-astra", RedirectModel: "gpt-6-astra", Pricing: &util.CustomModelPrice{InputPrice: new(3.0), OutputPrice: new(5.0)}}}, Enabled: true,
			})
			if err != nil {
				t.Fatal(err)
			}

			c, w := newTestContext(t, newRequest(http.MethodGet, fmt.Sprintf("/admin/channels/%d/models/fetch", cfg.ID), nil))
			c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", cfg.ID)}}
			server.HandleFetchModels(c)

			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), accessToken) {
				t.Fatalf("response leaked OAuth token: %s", w.Body.String())
			}
			wantModels := []string{"gpt-6-astra", "unknown-tier", "no-tiers", "gpt-image-2.6"}
			if plan != "free" {
				wantModels = append(wantModels, "gpt-image-1.5", "gpt-image-2", "gpt-image-2.5", "gpt-image-2.5-flare", "gpt-image-2.5-sunburst", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst")
			}
			resp := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
			if !resp.Success || len(resp.Data.Models) != len(wantModels) || resp.Data.Protocol != "codex" || resp.Data.Source != "api" {
				t.Fatalf("unexpected response: %s", w.Body.String())
			}

			for _, name := range wantModels {
				count := 0
				for _, entry := range resp.Data.Models {
					if entry.Model == name {
						count++
					}
				}
				if count != 1 {
					t.Fatalf("model %q occurs %d times, want exactly once", name, count)
				}
			}

			batchRequest := map[string]any{"channel_ids": []int64{cfg.ID}, "mode": "replace"}
			batchContext, batchResponse := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/refresh-batch", batchRequest))
			server.HandleBatchRefreshModels(batchContext)
			var batchResult struct {
				Success bool `json:"success"`
				Data    struct {
					Updated int `json:"updated"`
					Failed  int `json:"failed"`
				} `json:"data"`
			}
			mustUnmarshalJSON(t, batchResponse.Body.Bytes(), &batchResult)
			if batchResponse.Code != http.StatusOK || !batchResult.Success || batchResult.Data.Updated != 1 || batchResult.Data.Failed != 0 {
				t.Fatalf("unexpected batch response: %s", batchResponse.Body.String())
			}
			persisted, err := store.GetConfig(context.Background(), cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantPersisted := make([]string, len(resp.Data.Models))
			for i, entry := range resp.Data.Models {
				if entry.RedirectModel != entry.Model {
					t.Fatalf("model[%d]=%+v, want identity redirect", i, entry)
				}
				wantPersisted[i] = entry.Model
			}
			if !reflect.DeepEqual(persisted.GetModels(), wantPersisted) {
				t.Fatalf("persisted models = %#v, want %#v", persisted.GetModels(), wantPersisted)
			}
			if manifestRequests.Load() != 2 || persisted.ModelEntries[0].Pricing == nil {
				t.Fatalf("manifest requests=%d, model pricing=%+v", manifestRequests.Load(), persisted.ModelEntries)
			}
			storedCredential, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
			if err != nil || storedCredential.ModelManifest == nil || len(storedCredential.ModelManifest.Models) != 4 {
				t.Fatalf("manifest not persisted: credential=%+v, error=%v", storedCredential, err)
			}
		})
	}
}

func TestAdminModels_CodexManifestRefreshBoundaries(t *testing.T) {
	for _, scenario := range []string{"refresh401", "unavailable", "invalid", "redirect", "expandedCredential", "oldEpoch", "baseURLOverride", "multipleURLs", "manualQuotaReset"} {
		t.Run(scenario, func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			ctx := context.Background()
			credential := &codexauth.Credential{Type: codexauth.ChannelType, AccessToken: "old-access", RefreshToken: "refresh", AccountID: "account",
				PlanType: "pro", Expired: time.Now().Add(7 * 24 * time.Hour).Format(time.RFC3339)}
			payload, err := credential.JSON()
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := store.CreateConfig(ctx, &model.Config{Name: "Codex manifest boundaries", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: payload,
				Enabled: true, URLs: model.ChannelURLs{{URL: codexUpstreamURL, Exact: true, Protocols: []string{"codex"}}}, ModelEntries: []model.ModelEntry{{Model: "gpt-6-astra"}}})
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "baseURLOverride" {
				server.configService = newStubConfigService(map[string]string{config.CodexBaseURLSettingKey: "https://custom.example/backend-api/codex/responses"})
			}
			if scenario == "multipleURLs" {
				cfg.URLs = append(cfg.URLs, model.ChannelURL{URL: "https://other.example/v1", Protocols: []string{"openai"}})
			}
			var requests, tokenRefreshes int
			server.client = &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/oauth/token" {
					tokenRefreshes++
					return jsonResponse(r, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`)
				}
				requests++
				if scenario == "baseURLOverride" && r.URL.Hostname() != "custom.example" {
					t.Fatalf("ignored base URL override: %s", r.URL)
				}
				body := `{"models":[{"slug":"gpt-6-astra","service_tiers":[{"id":"ultrafast","name":"Ultrafast","description":"6x"}]}]}`
				status := http.StatusOK
				switch scenario {
				case "refresh401":
					if r.Header.Get("Authorization") == "Bearer old-access" {
						status = http.StatusUnauthorized
					}
				case "unavailable":
					status = http.StatusServiceUnavailable
				case "invalid":
					body = `{"models":[{"slug":"gpt-6-astra","service_tiers":{"id":"ultrafast"}}]}`
				case "redirect":
					status = http.StatusFound
				case "expandedCredential":
					body = `{"models":[{"slug":"gpt-6-astra","service_tiers":[{"id":"ultrafast","description":"` + strings.Repeat("<", 200000) + `"}]}]}`
				case "oldEpoch":
					credential.RestartQuotaEpochFromPoll(time.Now())
					next, err := credential.JSON()
					if err != nil {
						t.Fatal(err)
					}
					changed, err := store.CompareAndSwapOAuthCredential(ctx, cfg.ID, model.AuthTypeCodexOAuth, payload, next)
					if err != nil || !changed {
						t.Fatalf("change poll epoch: changed=%v error=%v", changed, err)
					}
				}
				response, err := jsonResponse(r, body)
				response.StatusCode = status
				if status == http.StatusFound {
					response.Header.Set("Location", "https://unrelated.example/leak")
				}
				return response, err
			})}
			server.codexCredentials = newCodexCredentialManager(codexauth.NewService(server.client), store, nil, nil)
			response, err := server.fetchModelsForChannel(ctx, cfg, "", modelFetchFirstAvailableKey)
			shouldSucceed := scenario == "refresh401" || scenario == "baseURLOverride" || scenario == "multipleURLs" || scenario == "manualQuotaReset"
			if shouldSucceed != (err == nil) {
				t.Fatalf("response=%+v error=%v", response, err)
			}
			if scenario == "manualQuotaReset" {
				// A quota reset moves the ledger epoch but not the account's capabilities.
				if err := server.resetOAuthQuotaCostUsage(ctx, cfg.ID, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			stored, loadErr := store.GetConfig(ctx, cfg.ID)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			parsed, parseErr := codexauth.ParseCredential([]byte(stored.OAuthCredential))
			if parseErr != nil {
				t.Fatalf("model refresh damaged credentials: %v", parseErr)
			}
			if shouldSucceed {
				if parsed.ModelManifest == nil {
					t.Fatal("successful refresh did not save capabilities")
				}
				if strings.Contains(parsed.ModelManifest.Endpoint, "client_version") {
					t.Fatalf("client version became part of the snapshot identity: %s", parsed.ModelManifest.Endpoint)
				}
				if scenario == "refresh401" && (requests != 2 || tokenRefreshes != 1 || parsed.AccessToken != "new-access") {
					t.Fatalf("requests=%d tokenRefreshes=%d accessToken=%q", requests, tokenRefreshes, parsed.AccessToken)
				}
			} else if parsed.ModelManifest != nil || parsed.AccessToken != "old-access" || (scenario != "oldEpoch" && stored.OAuthCredential != payload) {
				t.Fatalf("failed discovery changed credentials: %s", stored.OAuthCredential)
			}
			if scenario == "redirect" && requests != 1 {
				t.Fatalf("followed an untrusted redirect: %d requests", requests)
			}
			if scenario == "baseURLOverride" || scenario == "manualQuotaReset" {
				server.authService = newTestAuthService(t)
				client, result := newTestContext(t, newRequest(http.MethodGet, "/v1/models?client_version=0.159.2", nil))
				server.handleListOpenAIModels(client)
				var models struct {
					Models []struct {
						ServiceTiers []codexauth.ServiceTier `json:"service_tiers"`
					} `json:"models"`
				}
				mustUnmarshalJSON(t, result.Body.Bytes(), &models)
				if len(models.Models) != 1 || len(models.Models[0].ServiceTiers) != 1 || requests != 1 {
					t.Fatalf("public directory did not reuse actual endpoint snapshot: %s, requests=%d", result.Body.String(), requests)
				}
			}
		})
	}
}

/**
 * @brief 验证同一时钟刻度内跨纪元的模型结果被拒绝，同纪元的合法结果仍可保存。
 * @param t 当前测试上下文。
 */
func TestAdminModels_CodexManifestEpochAtSameTimestamp(t *testing.T) {
	for _, scenario := range []string{"epoch changed", "unchanged epoch", "sample at epoch"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, store, cleanup := setupAdminTestServer(t)
				defer cleanup()
				ctx := context.Background()
				now := time.Now()
				credential := &codexauth.Credential{
					Type: codexauth.ChannelType, AccessToken: "manifest-access", RefreshToken: "manifest-refresh", AccountID: "account",
					PlanType: "pro", Expired: now.Add(7 * 24 * time.Hour).Format(time.RFC3339),
				}
				if scenario == "sample at epoch" {
					credential.RestartQuotaEpochFromPoll(now)
				}
				payload, err := credential.JSON()
				if err != nil {
					t.Fatal(err)
				}
				cfg, err := store.CreateConfig(ctx, &model.Config{
					Name: "Codex same-tick epoch", Enabled: true, AuthType: model.AuthTypeCodexOAuth, OAuthCredential: payload,
					URLs: model.ChannelURLs{{URL: codexUpstreamURL, Exact: true, Protocols: []string{"codex"}}},
				})
				if err != nil {
					t.Fatal(err)
				}
				server.client = &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
					if scenario == "epoch changed" {
						// 事件先后由同步调用保证，故意让请求与纪元重启拥有相同时间戳。
						credential.RestartQuotaEpochFromPoll(now)
						next, err := credential.JSON()
						if err != nil {
							t.Fatal(err)
						}
						updated, err := store.CompareAndSwapOAuthCredential(ctx, cfg.ID, model.AuthTypeCodexOAuth, payload, next)
						if err != nil || !updated {
							t.Fatalf("restart epoch: updated=%v err=%v", updated, err)
						}
					}
					return jsonResponse(r, `{"models":[{"slug":"gpt-6-astra","service_tiers":[]}]}`)
				})}
				server.codexCredentials = newCodexCredentialManager(codexauth.NewService(server.client), store, nil, nil)
				_, err = server.fetchModelsForChannel(ctx, cfg, "", modelFetchFirstAvailableKey)
				wantSuccess := scenario != "epoch changed"
				if (err == nil) != wantSuccess {
					t.Fatalf("model refresh error=%v, want success=%v", err, wantSuccess)
				}
				stored, err := store.GetConfig(ctx, cfg.ID)
				if err != nil {
					t.Fatal(err)
				}
				parsed, err := codexauth.ParseCredential([]byte(stored.OAuthCredential))
				if err != nil {
					t.Fatal(err)
				}
				if (parsed.ModelManifest != nil) != wantSuccess || !parsed.QuotaCostUsage.EpochTime().Equal(credential.QuotaCostUsage.EpochTime()) {
					t.Fatal("model refresh persisted an invalid manifest or overwrote the current epoch")
				}
				if parsed.ModelManifest != nil && parsed.ModelManifest.SampledAt != now.UnixNano() {
					t.Fatalf("sample time=%d, want fixed time=%d", parsed.ModelManifest.SampledAt, now.UnixNano())
				}
			})
		})
	}
}

type codexManifestAfterSwapStore struct {
	storage.Store
	afterSwap func(context.Context, int64, string) error
}

func (s *codexManifestAfterSwapStore) CompareAndSwapOAuthCredential(ctx context.Context, channelID int64, authType, expected, next string) (bool, error) {
	updated, err := s.Store.CompareAndSwapOAuthCredential(ctx, channelID, authType, expected, next)
	if err == nil && updated {
		err = s.afterSwap(ctx, channelID, next)
	}
	return updated, err
}

func TestAdminModels_CodexManifestPreservesConcurrentReauthorization(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	ctx := context.Background()
	credential := &codexauth.Credential{Type: codexauth.ChannelType, AccessToken: "old-access", RefreshToken: "old-refresh", AccountID: "account",
		PlanType: "pro", Expired: time.Now().Add(7 * 24 * time.Hour).Format(time.RFC3339)}
	payload, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := store.CreateConfig(ctx, &model.Config{Name: "Codex concurrent manifest", Enabled: true, AuthType: model.AuthTypeCodexOAuth, OAuthCredential: payload,
		URLs: model.ChannelURLs{{URL: codexUpstreamURL, Exact: true, Protocols: []string{"codex"}}}, ModelEntries: []model.ModelEntry{{Model: "gpt-6-astra"}}})
	if err != nil {
		t.Fatal(err)
	}
	server.client = &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
		return jsonResponse(r, `{"models":[{"slug":"gpt-6-astra","service_tiers":[{"id":"ultrafast","name":"Ultrafast","description":"6x"}]}]}`)
	})}
	wrapped := &codexManifestAfterSwapStore{Store: store}
	server.codexCredentials = newCodexCredentialManager(codexauth.NewService(server.client), wrapped, nil, nil)
	wrapped.afterSwap = func(ctx context.Context, channelID int64, saved string) error {
		winner := *credential
		winner.AccessToken, winner.RefreshToken = "winner-access", "winner-refresh"
		winnerJSON, err := winner.JSON()
		if err != nil {
			return err
		}
		updated, err := store.CompareAndSwapOAuthCredential(ctx, channelID, model.AuthTypeCodexOAuth, saved, winnerJSON)
		if err != nil {
			return err
		}
		if !updated {
			return fmt.Errorf("could not commit concurrent reauthorization")
		}
		server.codexCredentials.cache(channelID, &winner)
		return nil
	}
	if _, err := server.fetchCodexOAuthModels(ctx, cfg, ""); err != nil {
		t.Fatal(err)
	}
	latest, err := store.GetConfig(ctx, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := server.codexCredentials.credential(ctx, latest, false)
	if err != nil || resolved.AccessToken != "winner-access" || resolved.RefreshToken != "winner-refresh" || resolved.ModelManifest != nil {
		t.Fatalf("manifest refresh resurrected stale credentials: %+v, error=%v", resolved, err)
	}
}

func TestAdminModels_HandleFetchModels_XAIOAuthUsesFixedCatalog(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.channelCache = storage.NewChannelCache(store, time.Minute)

	cfg, err := store.CreateConfig(context.Background(), &model.Config{
		Name: "xAI models", AuthType: model.AuthTypeXAIOAuth, OAuthCredential: "deliberately-not-json",
		URLs:         model.ChannelURLs{{URL: "https://unreachable.invalid", Protocols: []string{"codex"}}},
		ModelEntries: []model.ModelEntry{{Model: "old-model"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	c, w := newTestContext(t, newRequest(http.MethodGet, fmt.Sprintf("/admin/channels/%d/models/fetch?protocol=codex", cfg.ID), nil))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", cfg.ID)}}
	server.HandleFetchModels(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	response := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
	if !response.Success || len(response.Data.Models) == 0 || response.Data.Protocol != "codex" || response.Data.Source != "predefined" {
		t.Fatalf("unexpected response: %s", w.Body.String())
	}
	for i, entry := range response.Data.Models {
		if entry.RedirectModel != entry.Model {
			t.Fatalf("model[%d]=%+v, want identity redirect", i, entry)
		}
	}
}

/**
 * @brief 验证模型发现跳过冷却中的 Key，并在 Key 能力限制、鉴权失败或限流后继续探测。
 * @param t 测试上下文
 */
func TestAdminModels_HandleFetchModels_MultiKeyFallback(t *testing.T) {
	var gotAuth []string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		gotAuth = append(gotAuth, auth)
		if auth == "Bearer sk-promo" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"codex_byok_restricted_by_api_credit_promo"}}`))
			return
		}
		if auth == "Bearer sk-bad" {
			http.Error(w, "invalid api key", http.StatusUnauthorized)
			return
		}
		if auth == "Bearer sk-limited" {
			w.Header().Set("Retry-After", "3600")
			http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}
		if auth != "Bearer sk-good" {
			http.Error(w, "unexpected api key", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5.4"}]}`))
	}))
	t.Cleanup(upstream.Close)

	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.channelCache = storage.NewChannelCache(store, time.Minute)

	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "multi-key-channel",
		URLs:         model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "existing-model"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "sk-cooling", KeyStrategy: model.KeyStrategySequential},
		{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "sk-promo", KeyStrategy: model.KeyStrategySequential},
		{ChannelID: cfg.ID, KeyIndex: 2, APIKey: "sk-bad", KeyStrategy: model.KeyStrategySequential},
		{ChannelID: cfg.ID, KeyIndex: 3, APIKey: "sk-limited", KeyStrategy: model.KeyStrategySequential},
		{ChannelID: cfg.ID, KeyIndex: 4, APIKey: "sk-good", KeyStrategy: model.KeyStrategySequential},
	}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}
	if err := store.SetKeyCooldown(ctx, cfg.ID, 0, time.Now().Add(10*time.Minute)); err != nil {
		t.Fatalf("SetKeyCooldown failed: %v", err)
	}

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/1/models/fetch", nil))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", cfg.ID)}}
	server.HandleFetchModels(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	resp := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
	if !resp.Success || len(resp.Data.Models) != 1 || resp.Data.Models[0].Model != "gpt-5.4" {
		t.Fatalf("unexpected response: %s", w.Body.String())
	}
	wantAuth := []string{"Bearer sk-promo", "Bearer sk-bad", "Bearer sk-limited", "Bearer sk-good"}
	if !reflect.DeepEqual(gotAuth, wantAuth) {
		t.Fatalf("Authorization sequence=%v, want %v", gotAuth, wantAuth)
	}
}

func TestAdminModels_HandleFetchModels_AllKeysCoolingUsesEarliestRecovery(t *testing.T) {
	var gotAuth []string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		gotAuth = append(gotAuth, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5.4"}]}`))
	}))
	t.Cleanup(upstream.Close)

	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.channelCache = storage.NewChannelCache(store, time.Minute)

	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "all-keys-cooling-channel",
		URLs:         model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "existing-model"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "sk-late", KeyStrategy: model.KeyStrategySequential},
		{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "sk-soon", KeyStrategy: model.KeyStrategySequential},
		{ChannelID: cfg.ID, KeyIndex: 2, APIKey: "sk-soon-higher-index", KeyStrategy: model.KeyStrategySequential},
	}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}
	lateRecovery := time.Now().Add(10 * time.Minute).Truncate(time.Second)
	soonRecovery := time.Now().Add(2 * time.Minute).Truncate(time.Second)
	if err := store.SetKeyCooldown(ctx, cfg.ID, 0, lateRecovery); err != nil {
		t.Fatalf("SetKeyCooldown(0) failed: %v", err)
	}
	if err := store.SetKeyCooldown(ctx, cfg.ID, 1, soonRecovery); err != nil {
		t.Fatalf("SetKeyCooldown(1) failed: %v", err)
	}
	if err := store.SetKeyCooldown(ctx, cfg.ID, 2, soonRecovery); err != nil {
		t.Fatalf("SetKeyCooldown(2) failed: %v", err)
	}
	before, err := store.GetAPIKeys(ctx, cfg.ID)
	if err != nil {
		t.Fatalf("GetAPIKeys before fetch failed: %v", err)
	}

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/1/models/fetch", nil))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", cfg.ID)}}
	server.HandleFetchModels(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	resp := mustParseAPIResponse[FetchModelsResponse](t, w.Body.Bytes())
	if !resp.Success || len(resp.Data.Models) != 1 || resp.Data.Models[0].Model != "gpt-5.4" {
		t.Fatalf("unexpected response: %s", w.Body.String())
	}
	wantAuth := []string{"Bearer sk-soon"}
	if !reflect.DeepEqual(gotAuth, wantAuth) {
		t.Fatalf("Authorization sequence=%v, want %v", gotAuth, wantAuth)
	}

	after, err := store.GetAPIKeys(ctx, cfg.ID)
	if err != nil {
		t.Fatalf("GetAPIKeys after fetch failed: %v", err)
	}
	if len(before) != len(after) {
		t.Fatalf("key count changed after model fetch: before=%d after=%d", len(before), len(after))
	}
	for i := range before {
		if after[i].CooldownUntil != before[i].CooldownUntil {
			t.Fatalf("key %d cooldown changed after model fetch: before=%d after=%d", before[i].KeyIndex, before[i].CooldownUntil, after[i].CooldownUntil)
		}
	}
}

func TestAdminModels_HandleFetchModels_MultiURL(t *testing.T) {
	failCalls := 0
	failUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failCalls++
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	t.Cleanup(failUpstream.Close)

	okCalls := 0
	okUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		okCalls++
		time.Sleep(15 * time.Millisecond)
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4.1"}]}`))
	}))
	t.Cleanup(okUpstream.Close)

	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.channelCache = storage.NewChannelCache(store, time.Minute)
	server.urlSelector = NewURLSelector()

	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "multi-url-channel",
		URLs:         channelURLsForTest(failUpstream.URL, okUpstream.URL),
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "m1"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "sk-test", KeyStrategy: model.KeyStrategySequential},
	}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}
	// 强制第一跳命中失败URL，确保触发fallback与反馈逻辑
	server.urlSelector.CooldownURL(cfg.ID, okUpstream.URL)

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/1/models/fetch", nil))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", cfg.ID)}}

	server.HandleFetchModels(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	var resp struct {
		Success bool                `json:"success"`
		Data    FetchModelsResponse `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
	if !resp.Success {
		t.Fatalf("expected success=true, body=%s", w.Body.String())
	}
	if len(resp.Data.Models) != 1 || resp.Data.Models[0].Model != "gpt-4.1" {
		t.Fatalf("unexpected models: %+v", resp.Data.Models)
	}
	if failCalls < 1 || okCalls < 1 {
		t.Fatalf("expected both URLs attempted, failCalls=%d okCalls=%d", failCalls, okCalls)
	}
	if !server.urlSelector.IsCooledDown(cfg.ID, failUpstream.URL) {
		t.Fatalf("expected failed URL cooled down, url=%s", failUpstream.URL)
	}
	latency, exists := server.urlSelector.latencies[urlKey{channelID: cfg.ID, url: okUpstream.URL}]
	if !exists || latency == nil || latency.value <= 0 {
		t.Fatalf("expected success URL latency recorded, got=%v", latency)
	}
}

func TestAdminModels_HandleFetchModels_MultiURL_KeyErrorDoesNotCooldownURL(t *testing.T) {
	keyErrCalls := 0
	keyErrUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keyErrCalls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"type":"authentication_error","message":"invalid api key"}}`))
	}))
	t.Cleanup(keyErrUpstream.Close)

	okCalls := 0
	okUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		okCalls++
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4.1"}]}`))
	}))
	t.Cleanup(okUpstream.Close)

	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.channelCache = storage.NewChannelCache(store, time.Minute)
	server.urlSelector = NewURLSelector()

	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "multi-url-key-error",
		URLs:         channelURLsForTest(keyErrUpstream.URL, okUpstream.URL),
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "m1"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "sk-test", KeyStrategy: model.KeyStrategySequential},
	}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}
	// 强制首跳优先命中 keyErrUpstream，覆盖“先401再fallback”的路径。
	server.urlSelector.CooldownURL(cfg.ID, okUpstream.URL)

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/1/models/fetch", nil))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", cfg.ID)}}

	server.HandleFetchModels(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	var resp struct {
		Success bool                `json:"success"`
		Data    FetchModelsResponse `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
	if !resp.Success {
		t.Fatalf("expected success=true, body=%s", w.Body.String())
	}
	if keyErrCalls < 1 || okCalls < 1 {
		t.Fatalf("expected both URLs attempted, keyErrCalls=%d okCalls=%d", keyErrCalls, okCalls)
	}
	if server.urlSelector.IsCooledDown(cfg.ID, keyErrUpstream.URL) {
		t.Fatalf("expected key-error URL not cooled down, url=%s", keyErrUpstream.URL)
	}
}

/**
 * @brief 验证模型批量刷新在不同模式下保留配置和凭据授权，并刷新真实选路候选
 * @param t 测试上下文
 */
func TestAdminModels_HandleBatchRefreshModels(t *testing.T) {
	type batchRefreshData struct {
		Mode      string                   `json:"mode"`
		Total     int                      `json:"total"`
		Updated   int                      `json:"updated"`
		Unchanged int                      `json:"unchanged"`
		Failed    int                      `json:"failed"`
		Results   []BatchRefreshModelsItem `json:"results"`
	}
	newFixture := func(t *testing.T) (*Server, storage.Store) {
		t.Helper()
		server, store, cleanup := setupAdminTestServer(t)
		t.Cleanup(cleanup)
		return server, store
	}
	refresh := func(t *testing.T, server *Server, ctx context.Context, req BatchRefreshModelsRequest, wantStatuses ...string) APIResponse[batchRefreshData] {
		t.Helper()
		if len(wantStatuses) != len(req.ChannelIDs) {
			t.Fatalf("expected status count=%d, channel count=%d", len(wantStatuses), len(req.ChannelIDs))
		}
		request := newJSONRequest(t, http.MethodPost, "/admin/channels/models/refresh-batch", req).WithContext(ctx)
		c, w := newTestContext(t, request)
		server.HandleBatchRefreshModels(c)
		response := mustParseAPIResponse[batchRefreshData](t, w.Body.Bytes())
		if w.Code != http.StatusOK || !response.Success {
			t.Fatalf("refresh status=%d body=%s", w.Code, w.Body.String())
		}
		wantMode := req.Mode
		if wantMode == "" {
			wantMode = "merge"
		}
		var updated, unchanged, failed int
		for _, status := range wantStatuses {
			switch status {
			case "updated":
				updated++
			case "unchanged":
				unchanged++
			case "failed":
				failed++
			default:
				t.Fatalf("invalid expected status %q", status)
			}
		}
		data := response.Data
		if data.Mode != wantMode || data.Total != len(req.ChannelIDs) ||
			data.Updated != updated || data.Unchanged != unchanged || data.Failed != failed ||
			len(data.Results) != len(wantStatuses) {
			t.Fatalf("unexpected refresh summary: %+v", data)
		}
		for i, status := range wantStatuses {
			if item := data.Results[i]; item.ChannelID != req.ChannelIDs[i] || item.Status != status {
				t.Fatalf("refresh result[%d]=%+v, want channel=%d status=%s", i, item, req.ChannelIDs[i], status)
			}
		}
		return response
	}
	for _, tc := range []struct {
		name      string
		mode      string
		catalog   string
		oldModels []model.ModelEntry
		want      []model.ModelEntry
	}{
		{
			name: "merge normalization keeps a single row joining an existing variant group",
			mode: "merge", catalog: `{"data":[{"id":"new-model"}]}`,
			oldModels: []model.ModelEntry{
				{Model: "foo", RedirectModel: "target-a"},
				{Model: "foo", RedirectModel: "target-b"},
				{Model: "provider/foo", Pricing: channelPrice(3, 4)},
			},
			want: []model.ModelEntry{
				{Model: "foo", RedirectModel: "target-a"},
				{Model: "foo", RedirectModel: "target-b"},
				{Model: "foo", RedirectModel: "provider/foo", Pricing: channelPrice(3, 4)},
				{Model: "new-model"},
			},
		},
		{
			name: "normalization preserves distinct targets and prices",
			mode: "merge", catalog: `{"data":[{"id":"new-model"}]}`,
			oldModels: []model.ModelEntry{
				{Model: "provider-a/Foo", Pricing: channelPrice(1, 2)},
				{Model: "provider-b/foo", Pricing: channelPrice(3, 4)},
			},
			want: []model.ModelEntry{
				{Model: "Foo", RedirectModel: "provider-a/Foo", Pricing: channelPrice(1, 2)},
				{Model: "Foo", RedirectModel: "provider-b/foo", Pricing: channelPrice(3, 4)},
				{Model: "new-model"},
			},
		},
		{
			name: "replace preserves each normalized target state",
			mode: "replace", catalog: `{"data":[{"id":"provider-a/foo"},{"id":"provider-b/foo"}]}`,
			oldModels: []model.ModelEntry{
				{Model: "provider-a/foo", Disabled: true, Pricing: channelPrice(1, 2)},
				{Model: "provider-b/foo", Pricing: channelPrice(3, 4)},
			},
			want: []model.ModelEntry{
				{Model: "foo", RedirectModel: "provider-a/foo", Disabled: true, Pricing: channelPrice(1, 2)},
				{Model: "foo", RedirectModel: "provider-b/foo", Pricing: channelPrice(3, 4)},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.catalog)
			}))
			server, store := newFixture(t)
			ctx := context.Background()
			cfg, err := store.CreateConfig(ctx, &model.Config{
				Name: tc.name, URLs: model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
				Enabled: true, ModelEntries: tc.oldModels,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: cfg.ID, APIKey: "sk-test", KeyIndex: 0}}); err != nil {
				t.Fatal(err)
			}
			refresh(t, server, ctx, BatchRefreshModelsRequest{
				ChannelIDs: []int64{cfg.ID}, Mode: tc.mode, StripModelSourcePrefix: true,
			}, "updated")
			got, err := store.GetConfig(ctx, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.ModelEntries, tc.want) {
				t.Fatalf("normalized models=%+v, want %+v", got.ModelEntries, tc.want)
			}
		})
	}
	t.Run("refresh keeps edits committed during upstream fetch", func(t *testing.T) {
		t.Parallel()
		server, store := newFixture(t)
		ctx := context.Background()
		var channelID int64
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			current, err := store.GetConfig(ctx, channelID)
			if err != nil {
				t.Error(err)
				http.Error(w, "load failed", http.StatusInternalServerError)
				return
			}
			current.ModelEntries = append(current.ModelEntries, model.ModelEntry{Model: "auto", RedirectModel: "target-b", Pricing: channelPrice(3, 4)})
			if _, err := store.UpdateConfig(ctx, channelID, current); err != nil {
				t.Error(err)
				http.Error(w, "save failed", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"new-model"}]}`)
		}))

		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name: "concurrent-refresh", URLs: model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
			Enabled: true, ModelEntries: []model.ModelEntry{{Model: "auto", RedirectModel: "target-a", Pricing: channelPrice(1, 2)}},
		})
		if err != nil {
			t.Fatal(err)
		}
		channelID = cfg.ID
		if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: channelID, APIKey: "sk-test", KeyIndex: 0}}); err != nil {
			t.Fatal(err)
		}
		refresh(t, server, ctx, BatchRefreshModelsRequest{
			ChannelIDs: []int64{channelID}, Mode: "merge",
		}, "updated")

		got, err := store.GetConfig(ctx, channelID)
		if err != nil {
			t.Fatal(err)
		}
		want := []model.ModelEntry{
			{Model: "auto", RedirectModel: "target-a", Pricing: channelPrice(1, 2)},
			{Model: "auto", RedirectModel: "target-b", Pricing: channelPrice(3, 4)},
			{Model: "new-model"},
		}
		if !reflect.DeepEqual(got.ModelEntries, want) {
			t.Fatalf("refresh lost concurrent model edit: got %+v, want %+v", got.ModelEntries, want)
		}
	})
	t.Run("refresh retries an edit at model commit", func(t *testing.T) {
		t.Parallel()
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"new-model"}]}`)
		}))

		server, store := newFixture(t)
		ctx := context.Background()
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name: "commit-race", URLs: model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
			Enabled: true, ModelEntries: []model.ModelEntry{{Model: "auto", RedirectModel: "target-a"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: cfg.ID, APIKey: "sk-test", KeyIndex: 0}}); err != nil {
			t.Fatal(err)
		}
		interleaved := &modelScopeEditStore{Store: store}
		interleaved.edit = func(ctx context.Context) error {
			current, err := store.GetConfig(ctx, cfg.ID)
			if err != nil {
				return err
			}
			current.ModelEntries = append(current.ModelEntries, model.ModelEntry{Model: "auto", RedirectModel: "target-b", Pricing: channelPrice(3, 4)})
			_, err = store.UpdateConfig(ctx, cfg.ID, current)
			return err
		}
		server.store = interleaved
		refresh(t, server, ctx, BatchRefreshModelsRequest{
			ChannelIDs: []int64{cfg.ID}, Mode: "merge",
		}, "updated")

		got, err := store.GetConfig(ctx, cfg.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.ModelEntries) != 3 || got.ModelEntries[1].RedirectModel != "target-b" ||
			!got.ModelEntries[1].Pricing.Equal(channelPrice(3, 4)) || !got.SupportsModel("new-model") {
			t.Fatalf("refresh lost edit at commit: %+v", got.ModelEntries)
		}
	})
	for _, mode := range []string{"merge", "replace"} {
		t.Run(mode+" preserves configured variants", func(t *testing.T) {
			t.Parallel()
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/models" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"AUTO"},{"id":"new-model"}]}`))
			}))

			server, store := newFixture(t)
			ctx := context.Background()
			variants := []model.ModelEntry{
				{Model: "auto", RedirectModel: "target-b", Disabled: true, Pricing: channelPrice(1, 2)},
				{Model: "auto", RedirectModel: "target-a", Pricing: channelPrice(3, 4)},
			}
			cfg, err := store.CreateConfig(ctx, &model.Config{
				Name: "variant-refresh", URLs: model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
				Enabled: true, ModelEntries: append(model.CloneModelEntries(variants), model.ModelEntry{Model: "old-only"}),
				ScheduledCheckModel: "auto",
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "sk-refresh"}}); err != nil {
				t.Fatal(err)
			}
			refresh(t, server, ctx, BatchRefreshModelsRequest{
				ChannelIDs: []int64{cfg.ID}, Mode: mode, LowercaseModels: true,
			}, "updated")

			got, err := store.GetConfig(ctx, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			var gotVariants []model.ModelEntry
			for _, entry := range got.ModelEntries {
				if entry.Model == "auto" {
					gotVariants = append(gotVariants, entry)
				}
			}
			if !reflect.DeepEqual(gotVariants, variants) || !got.SupportsModel("new-model") || got.ScheduledCheckModel != "auto" ||
				got.SupportsModel("old-only") != (mode == "merge") {
				t.Fatalf("mode=%s models=%+v scheduled=%q", mode, got.ModelEntries, got.ScheduledCheckModel)
			}
		})
	}
	for _, catalog := range []struct {
		name string
		body string
	}{
		{name: "bridge absent from catalog", body: `{"data":[{"id":"c"},{"id":"d"}]}`},
		{name: "catalog lists bridge as direct model", body: `{"data":[{"id":"b"},{"id":"c"},{"id":"d"}]}`},
	} {
		t.Run("replace preserves second redirect when "+catalog.name, func(t *testing.T) {
			t.Parallel()
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/models" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, catalog.body)
			}))

			server, store := newFixture(t)
			ctx := context.Background()
			bridge := model.ModelEntry{Model: "b", RedirectModel: "c", Pricing: channelPrice(3, 4)}
			cfg, err := store.CreateConfig(ctx, &model.Config{
				Name: "chained-variant-refresh", URLs: model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
				Enabled: true, ModelEntries: []model.ModelEntry{
					{Model: "a", RedirectModel: "b"},
					{Model: "a", RedirectModel: "d"},
					bridge,
					{Model: "old-only"},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "sk-refresh"}}); err != nil {
				t.Fatal(err)
			}
			refresh(t, server, ctx, BatchRefreshModelsRequest{
				ChannelIDs: []int64{cfg.ID}, Mode: "replace",
			}, "updated")

			got, err := store.GetConfig(ctx, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			if actual, ok := got.GetRedirectModel("b"); !ok || actual != "c" || got.SupportsModel("old-only") {
				t.Fatalf("refresh broke chain or retained unrelated alias: %+v", got.ModelEntries)
			}
			var bridges []model.ModelEntry
			for _, entry := range got.ModelEntries {
				if entry.Model == "b" {
					bridges = append(bridges, entry)
				}
			}
			if !reflect.DeepEqual(bridges, []model.ModelEntry{bridge}) {
				t.Fatalf("bridge=%+v, want %+v", bridges, bridge)
			}
		})
	}
	t.Run("merge refreshes stale key scopes without changing the model table", func(t *testing.T) {
		t.Parallel()
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "Bearer broken" {
				http.Error(w, "rate limited", http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.Header.Get("Authorization") == "Bearer other" {
				_, _ = io.WriteString(w, `{"data":[{"id":"other"}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"data":[{"id":"new-upstream"}]}`)
		}))
		server, store := newFixture(t)
		server.channelCache = storage.NewChannelCache(store, time.Hour)
		ctx := context.Background()
		entries := []model.ModelEntry{{Model: "old"}, {Model: "new", RedirectModel: "new-upstream"}, {Model: "other"}}
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name: "stale-key-scopes", Enabled: true, ModelEntries: entries,
			URLs: model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		originalKeys := []*model.APIKey{
			{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "healthy", AllowedModels: []string{"old"}, DetectedModels: []string{"old"}, ModelScopeAuto: true},
			{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "broken", AllowedModels: []string{"old"}, DetectedModels: []string{"old"}, ModelScopeAuto: true},
			{ChannelID: cfg.ID, KeyIndex: 2, APIKey: "cooling", AllowedModels: []string{"old"}, DetectedModels: []string{"old"}, ModelScopeAuto: true, CooldownUntil: time.Now().Add(time.Hour).Unix()},
			{ChannelID: cfg.ID, KeyIndex: 3, APIKey: "disabled", AllowedModels: []string{"old"}, DetectedModels: []string{"old"}, ModelScopeAuto: true, Disabled: true},
			{ChannelID: cfg.ID, KeyIndex: 4, APIKey: "other", AllowedModels: []string{"other"}, DetectedModels: []string{"other"}, ModelScopeAuto: true},
		}
		if err := store.CreateAPIKeysBatch(ctx, originalKeys); err != nil {
			t.Fatal(err)
		}
		if before, err := server.selectCandidatesByModelAndClientProtocol(ctx, "new", "openai"); err != nil || len(before) != 0 {
			t.Fatalf("stale scope unexpectedly allowed new model: candidates=%+v err=%v", before, err)
		}
		request := BatchRefreshModelsRequest{ChannelIDs: []int64{cfg.ID}, Mode: "merge"}
		refresh(t, server, ctx, request, "updated")
		stored, err := store.GetConfig(ctx, cfg.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(stored.ModelEntries, entries) {
			t.Fatalf("merge changed existing models: %+v", stored.ModelEntries)
		}
		keys, err := store.GetAPIKeys(ctx, cfg.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(keys[0].AllowedModels, []string{"new"}) ||
			!reflect.DeepEqual(keys[0].DetectedModels, []string{"new-upstream"}) {
			t.Fatalf("successful probe did not refresh both scopes: %+v", keys[0])
		}
		for i := 1; i < len(keys); i++ {
			if !reflect.DeepEqual(keys[i].AllowedModels, originalKeys[i].AllowedModels) ||
				!reflect.DeepEqual(keys[i].DetectedModels, originalKeys[i].DetectedModels) ||
				keys[i].Disabled != originalKeys[i].Disabled || keys[i].ModelScopeAuto != originalKeys[i].ModelScopeAuto || keys[i].ModelScopeEmpty != originalKeys[i].ModelScopeEmpty {
				t.Fatalf("key %d scope changed unexpectedly: %+v", i, keys[i])
			}
		}
		if after, err := server.selectCandidatesByModelAndClientProtocol(ctx, "new", "openai"); err != nil || len(after) != 1 || after[0].ID != cfg.ID {
			t.Fatalf("new model is not routable with its refreshed key scope: candidates=%+v err=%v", after, err)
		}
		refresh(t, server, ctx, request, "unchanged")
	})
	for _, tc := range []struct {
		protocol string
		target   string
		catalog  string
	}{
		{protocol: "openai", target: "forced", catalog: `{"data":[{"id":"forced"}]}`},
		{protocol: "gemini", target: "base", catalog: `{"models":[{"name":"models/base"}]}`},
	} {
		t.Run("merge scope respects final model for "+tc.protocol, func(t *testing.T) {
			t.Parallel()
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.catalog)
			}))
			server, store := newFixture(t)
			ctx := context.Background()
			cfg, err := store.CreateConfig(ctx, &model.Config{
				Name: "final-model-scope", Enabled: true,
				URLs:         model.ChannelURLs{{URL: upstream.URL, Protocols: []string{tc.protocol}}},
				ModelEntries: []model.ModelEntry{{Model: "logical", RedirectModel: "base"}},
				CustomRequestRules: &model.CustomRequestRules{Body: []model.CustomBodyRule{
					{Action: model.RuleActionOverride, Path: "model", Value: []byte(`"forced"`)},
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
				ChannelID: cfg.ID, KeyIndex: 0, APIKey: "healthy",
				AllowedModels: []string{"logical"}, DetectedModels: []string{tc.target, "stale"}, ModelScopeAuto: true,
			}}); err != nil {
				t.Fatal(err)
			}
			if before, err := server.selectCandidatesByModelAndClientProtocol(ctx, "logical", tc.protocol); err != nil || len(before) != 1 || before[0].ID != cfg.ID {
				t.Fatalf("logical model was not routable before refresh: candidates=%+v err=%v", before, err)
			}
			refresh(t, server, ctx, BatchRefreshModelsRequest{ChannelIDs: []int64{cfg.ID}, Mode: "merge"}, "updated")
			keys, err := store.GetAPIKeys(ctx, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !keys[0].AllowsModel("logical") || !reflect.DeepEqual(keys[0].DetectedModels, []string{tc.target}) {
				t.Fatalf("successful probe lost final upstream capability: %+v", keys[0])
			}
			if after, err := server.selectCandidatesByModelAndClientProtocol(ctx, "logical", tc.protocol); err != nil || len(after) != 1 || after[0].ID != cfg.ID {
				t.Fatalf("logical model lost its confirmed upstream route after refresh: candidates=%+v err=%v", after, err)
			}
		})
	}

	t.Run("merge mode partial success", func(t *testing.T) {
		t.Parallel()
		// channel1: 返回 m1,m2（新增1个）
		var (
			upstream1AuthMu sync.Mutex
			upstream1Auth   []string
		)
		upstream1 := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" {
				http.NotFound(w, r)
				return
			}
			auth := r.Header.Get("Authorization")
			upstream1AuthMu.Lock()
			upstream1Auth = append(upstream1Auth, auth)
			upstream1AuthMu.Unlock()
			if auth == "Bearer bad-k1" {
				http.Error(w, "invalid api key", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if auth == "Bearer other-k1" {
				_, _ = w.Write([]byte(`{"data":[{"id":"m3"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"m1"},{"id":"m2"}]}`))
		}))

		// channel2: 返回 x1（无变化）
		upstream2 := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"x1"}]}`))
		}))

		server, store := newFixture(t)

		ctx := context.Background()
		c1, err := store.CreateConfig(ctx, &model.Config{
			Name:         "c1",
			URLs:         model.ChannelURLs{{URL: upstream1.URL, Protocols: []string{"openai"}}},
			Priority:     1,
			ModelEntries: []model.ModelEntry{{Model: "m1"}},
			Enabled:      true,
		})
		if err != nil {
			t.Fatalf("CreateConfig c1 failed: %v", err)
		}
		c2, err := store.CreateConfig(ctx, &model.Config{
			Name:         "c2",
			URLs:         model.ChannelURLs{{URL: upstream2.URL}},
			Priority:     1,
			ModelEntries: []model.ModelEntry{{Model: "x1"}},
			Enabled:      true,
		})
		if err != nil {
			t.Fatalf("CreateConfig c2 failed: %v", err)
		}
		c3, err := store.CreateConfig(ctx, &model.Config{
			Name:         "c3-no-key",
			URLs:         model.ChannelURLs{{URL: upstream2.URL}},
			Priority:     1,
			ModelEntries: []model.ModelEntry{{Model: "y1"}},
			Enabled:      true,
		})
		if err != nil {
			t.Fatalf("CreateConfig c3 failed: %v", err)
		}

		if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
			{ChannelID: c1.ID, KeyIndex: 0, APIKey: "disabled-k1", KeyStrategy: model.KeyStrategySequential, Disabled: true},
			{ChannelID: c1.ID, KeyIndex: 1, APIKey: "bad-k1", KeyStrategy: model.KeyStrategySequential},
			{ChannelID: c1.ID, KeyIndex: 2, APIKey: "k1", KeyStrategy: model.KeyStrategySequential},
			{ChannelID: c1.ID, KeyIndex: 3, APIKey: "other-k1", KeyStrategy: model.KeyStrategySequential},
			{ChannelID: c2.ID, KeyIndex: 0, APIKey: "k2", KeyStrategy: model.KeyStrategySequential},
		}); err != nil {
			t.Fatalf("CreateAPIKeysBatch failed: %v", err)
		}

		refresh(t, server, ctx, BatchRefreshModelsRequest{
			ChannelIDs: []int64{c1.ID, c2.ID, c3.ID},
			Mode:       "merge",
		}, "updated", "unchanged", "failed")

		// Keys are probed concurrently; only the probed set is stable.
		slices.Sort(upstream1Auth)
		wantAuth := []string{"Bearer bad-k1", "Bearer k1", "Bearer other-k1"}
		if !reflect.DeepEqual(upstream1Auth, wantAuth) {
			t.Fatalf("Authorization set=%v, want %v", upstream1Auth, wantAuth)
		}

		got1, err := store.GetConfig(ctx, c1.ID)
		if err != nil {
			t.Fatalf("GetConfig c1 failed: %v", err)
		}
		got2, err := store.GetConfig(ctx, c2.ID)
		if err != nil {
			t.Fatalf("GetConfig c2 failed: %v", err)
		}
		if !reflect.DeepEqual(got1.ModelEntries, []model.ModelEntry{{Model: "m1"}, {Model: "m2"}, {Model: "m3"}}) {
			t.Fatalf("c1 models=%#v, want m1, m2, m3", got1.ModelEntries)
		}
		if len(got2.ModelEntries) != 1 {
			t.Fatalf("c2 model count=%d, want 1", len(got2.ModelEntries))
		}
		keys2, err := store.GetAPIKeys(ctx, c2.ID)
		if err != nil {
			t.Fatalf("GetAPIKeys c2 failed: %v", err)
		}
		if len(keys2) != 1 || len(keys2[0].AllowedModels) != 0 || len(keys2[0].DetectedModels) != 0 || keys2[0].Disabled {
			t.Fatalf("merge restricted an unrestricted key: %+v", keys2)
		}
	})

	t.Run("merge mode skips cooling keys and refreshes later channels", func(t *testing.T) {
		t.Parallel()
		var coolingCalls atomic.Int32
		upstream1 := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" {
				http.NotFound(w, r)
				return
			}
			if r.Header.Get("Authorization") == "Bearer cooling" {
				coolingCalls.Add(1)
				<-r.Context().Done()
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"first-new"}]}`))
		}))

		upstream2 := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"second-new"}]}`))
		}))

		server, store := newFixture(t)
		ctx := context.Background()
		first, err := store.CreateConfig(ctx, &model.Config{
			Name: "first", URLs: model.ChannelURLs{{URL: upstream1.URL, Protocols: []string{"openai"}}},
			ModelEntries: []model.ModelEntry{{Model: "first-old"}}, Enabled: true,
		})
		if err != nil {
			t.Fatalf("CreateConfig first failed: %v", err)
		}
		second, err := store.CreateConfig(ctx, &model.Config{
			Name: "second", URLs: model.ChannelURLs{{URL: upstream2.URL, Protocols: []string{"openai"}}},
			ModelEntries: []model.ModelEntry{{Model: "second-old"}}, Enabled: true,
		})
		if err != nil {
			t.Fatalf("CreateConfig second failed: %v", err)
		}
		if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
			{ChannelID: first.ID, KeyIndex: 0, APIKey: "ready"},
			{ChannelID: first.ID, KeyIndex: 1, APIKey: "cooling", CooldownUntil: time.Now().Add(time.Hour).Unix()},
			{ChannelID: second.ID, KeyIndex: 0, APIKey: "ready"},
		}); err != nil {
			t.Fatalf("CreateAPIKeysBatch failed: %v", err)
		}

		requestCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		refresh(t, server, requestCtx, BatchRefreshModelsRequest{
			ChannelIDs: []int64{first.ID, second.ID}, Mode: "merge",
		}, "updated", "updated")

		if got := coolingCalls.Load(); got != 0 {
			t.Fatalf("merge probed cooling key %d times", got)
		}
		stored, err := store.GetConfig(ctx, second.ID)
		if err != nil {
			t.Fatalf("GetConfig second failed: %v", err)
		}
		if !reflect.DeepEqual(stored.ModelEntries, []model.ModelEntry{{Model: "second-old"}, {Model: "second-new"}}) {
			t.Fatalf("second models=%#v", stored.ModelEntries)
		}
	})

	t.Run("merge mode skips models already used as redirect targets", func(t *testing.T) {
		t.Parallel()
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"UPSTREAM-MODEL"}]}`))
		}))

		server, store := newFixture(t)

		ctx := context.Background()
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name:         "redirect-dedup-channel",
			URLs:         model.ChannelURLs{{URL: upstream.URL}},
			Priority:     1,
			ModelEntries: []model.ModelEntry{{Model: "client-alias", RedirectModel: "upstream-model"}},
			Enabled:      true,
		})
		if err != nil {
			t.Fatalf("CreateConfig failed: %v", err)
		}
		if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
			{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "k", KeyStrategy: model.KeyStrategySequential},
		}); err != nil {
			t.Fatalf("CreateAPIKeysBatch failed: %v", err)
		}

		refresh(t, server, ctx, BatchRefreshModelsRequest{
			ChannelIDs: []int64{cfg.ID},
			Mode:       "merge",
		}, "unchanged")

		got, err := store.GetConfig(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetConfig failed: %v", err)
		}
		want := []model.ModelEntry{{Model: "client-alias", RedirectModel: "upstream-model"}}
		if !reflect.DeepEqual(got.ModelEntries, want) {
			t.Fatalf("models=%#v, want %#v", got.ModelEntries, want)
		}
	})

	t.Run("replace mode", func(t *testing.T) {
		t.Parallel()
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/chat/completions" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"chat-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
				return
			}
			if r.URL.Path != "/v1/models" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"new-1"}]}`))
		}))

		server, store := newFixture(t)

		ctx := context.Background()
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name:     "replace-channel",
			URLs:     model.ChannelURLs{{URL: upstream.URL}},
			Priority: 1,
			ModelEntries: []model.ModelEntry{
				{Model: "new-1", Disabled: true},
				{Model: "old-2"},
			},
			Enabled: true,
		})
		if err != nil {
			t.Fatalf("CreateConfig failed: %v", err)
		}
		if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
			{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "k", KeyStrategy: model.KeyStrategySequential},
		}); err != nil {
			t.Fatalf("CreateAPIKeysBatch failed: %v", err)
		}

		refresh(t, server, ctx, BatchRefreshModelsRequest{
			ChannelIDs: []int64{cfg.ID},
			Mode:       "replace",
		}, "updated")

		got, err := store.GetConfig(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetConfig failed: %v", err)
		}
		if len(got.ModelEntries) != 1 || got.ModelEntries[0].Model != "new-1" || !got.ModelEntries[0].Disabled {
			t.Fatalf("unexpected models after replace: %#v", got.ModelEntries)
		}
		keys, err := store.GetAPIKeys(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetAPIKeys failed: %v", err)
		}
		if len(keys) != 1 || keys[0].Disabled || keys[0].ModelScopeEmpty ||
			!reflect.DeepEqual(keys[0].AllowedModels, []string{"new-1"}) ||
			!reflect.DeepEqual(keys[0].DetectedModels, []string{"new-1"}) {
			t.Fatalf("disabled model must preserve discovered Key capability: %+v", keys)
		}

		server.configService = NewConfigService(store)
		server.keySelector = NewKeySelector()
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/test", cfg.ID), map[string]any{
			"model": "new-1", "client_protocol": "openai",
		}))
		c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(cfg.ID)}}
		server.HandleChannelTest(c)
		response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
		if w.Code != http.StatusOK || !response.Success || response.Data["success"] != true {
			t.Fatalf("disabled model admin test status=%d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("replace mode preserves disabled state by routing model name", func(t *testing.T) {
		t.Parallel()
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5.6-luna"}]}`))
		}))

		server, store := newFixture(t)

		ctx := context.Background()
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name:         "routing-identity-channel",
			URLs:         model.ChannelURLs{{URL: upstream.URL}},
			ModelEntries: []model.ModelEntry{{Model: "gpt-5.6-luna(max)", Disabled: true}},
			Enabled:      true,
		})
		if err != nil {
			t.Fatalf("CreateConfig failed: %v", err)
		}
		if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
			ChannelID: cfg.ID, KeyIndex: 0, APIKey: "k", KeyStrategy: model.KeyStrategySequential,
		}}); err != nil {
			t.Fatalf("CreateAPIKeysBatch failed: %v", err)
		}

		refresh(t, server, ctx, BatchRefreshModelsRequest{
			ChannelIDs: []int64{cfg.ID},
			Mode:       "replace",
		}, "updated")

		got, err := store.GetConfig(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetConfig failed: %v", err)
		}
		if len(got.ModelEntries) != 1 || got.ModelEntries[0].Model != "gpt-5.6-luna" || !got.ModelEntries[0].Disabled {
			t.Fatalf("disabled routing identity was lost after replace: %#v", got.ModelEntries)
		}
	})

	t.Run("replace mode lowercases aliases and preserves upstream model names", func(t *testing.T) {
		t.Parallel()
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"CamelCase-Model"},{"id":"already-lower"}]}`))
		}))

		server, store := newFixture(t)

		ctx := context.Background()
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name:                  "lowercase-channel",
			URLs:                  model.ChannelURLs{{URL: upstream.URL}},
			Priority:              1,
			ModelEntries:          []model.ModelEntry{{Model: "CamelCase-Model"}},
			ScheduledCheckEnabled: true,
			ScheduledCheckModel:   "CamelCase-Model",
			Enabled:               true,
		})
		if err != nil {
			t.Fatalf("CreateConfig failed: %v", err)
		}
		if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
			{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "k", KeyStrategy: model.KeyStrategySequential},
		}); err != nil {
			t.Fatalf("CreateAPIKeysBatch failed: %v", err)
		}

		refresh(t, server, ctx, BatchRefreshModelsRequest{
			ChannelIDs:      []int64{cfg.ID},
			Mode:            "replace",
			LowercaseModels: true,
		}, "updated")

		got, err := store.GetConfig(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetConfig failed: %v", err)
		}
		wantModels := []model.ModelEntry{
			{Model: "camelcase-model", RedirectModel: "CamelCase-Model"},
			{Model: "already-lower"},
		}
		if !reflect.DeepEqual(got.ModelEntries, wantModels) {
			t.Fatalf("models=%#v, want %#v", got.ModelEntries, wantModels)
		}
		if got.ScheduledCheckModel != "camelcase-model" {
			t.Fatalf("ScheduledCheckModel=%q, want %q", got.ScheduledCheckModel, "camelcase-model")
		}
	})

	t.Run("replace mode keeps distinct targets after stripping source prefixes", func(t *testing.T) {
		t.Parallel()
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"cloudcompile/Grok-4.5"},{"id":"z-source/Other-Model"},{"id":"x-ai/grok-4.5"},{"id":"a-source/Other-Model"},{"id":"grok-4.5"}]}`))
		}))

		server, store := newFixture(t)

		ctx := context.Background()
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name:                  "strip-prefix-channel",
			URLs:                  model.ChannelURLs{{URL: upstream.URL}},
			Priority:              1,
			ModelEntries:          []model.ModelEntry{{Model: "cloudcompile/Grok-4.5", Disabled: true}},
			ScheduledCheckEnabled: true,
			ScheduledCheckModel:   "cloudcompile/Grok-4.5",
			Enabled:               true,
		})
		if err != nil {
			t.Fatalf("CreateConfig failed: %v", err)
		}
		if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
			{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "k", KeyStrategy: model.KeyStrategySequential},
		}); err != nil {
			t.Fatalf("CreateAPIKeysBatch failed: %v", err)
		}

		refresh(t, server, ctx, BatchRefreshModelsRequest{
			ChannelIDs:             []int64{cfg.ID},
			Mode:                   "replace",
			LowercaseModels:        true,
			StripModelSourcePrefix: true,
		}, "updated")

		got, err := store.GetConfig(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetConfig failed: %v", err)
		}
		wantModels := []model.ModelEntry{
			{Model: "grok-4.5", RedirectModel: "cloudcompile/Grok-4.5", Disabled: true},
			{Model: "grok-4.5", RedirectModel: "x-ai/grok-4.5"},
			{Model: "grok-4.5"},
			{Model: "other-model", RedirectModel: "z-source/Other-Model"},
			{Model: "other-model", RedirectModel: "a-source/Other-Model"},
		}
		if !reflect.DeepEqual(got.ModelEntries, wantModels) {
			t.Fatalf("models=%#v, want %#v", got.ModelEntries, wantModels)
		}
		if got.ScheduledCheckModel != "grok-4.5" {
			t.Fatalf("ScheduledCheckModel=%q, want %q", got.ScheduledCheckModel, "grok-4.5")
		}
	})

	t.Run("merge mode normalizes existing aliases and preserves their mappings", func(t *testing.T) {
		t.Parallel()
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"source/ExistingModel"},{"id":"source/NewModel"}]}`))
		}))

		server, store := newFixture(t)

		ctx := context.Background()
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name:                  "lowercase-merge-channel",
			URLs:                  model.ChannelURLs{{URL: upstream.URL}},
			Priority:              1,
			ModelEntries:          []model.ModelEntry{{Model: "legacy/ExistingModel"}},
			ScheduledCheckEnabled: true,
			ScheduledCheckModel:   "legacy/ExistingModel",
			Enabled:               true,
		})
		if err != nil {
			t.Fatalf("CreateConfig failed: %v", err)
		}
		if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
			{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "k", AllowedModels: []string{"legacy/ExistingModel"}, KeyStrategy: model.KeyStrategySequential},
		}); err != nil {
			t.Fatalf("CreateAPIKeysBatch failed: %v", err)
		}

		refresh(t, server, ctx, BatchRefreshModelsRequest{
			ChannelIDs:             []int64{cfg.ID},
			Mode:                   "merge",
			LowercaseModels:        true,
			StripModelSourcePrefix: true,
		}, "updated")

		got, err := store.GetConfig(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetConfig failed: %v", err)
		}
		wantModels := []model.ModelEntry{
			{Model: "existingmodel", RedirectModel: "legacy/ExistingModel"},
			{Model: "newmodel", RedirectModel: "source/NewModel"},
		}
		if !reflect.DeepEqual(got.ModelEntries, wantModels) {
			t.Fatalf("models=%#v, want %#v", got.ModelEntries, wantModels)
		}
		if got.ScheduledCheckModel != "existingmodel" {
			t.Fatalf("ScheduledCheckModel=%q, want %q", got.ScheduledCheckModel, "existingmodel")
		}
		keys, err := store.GetAPIKeys(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetAPIKeys failed: %v", err)
		}
		if len(keys) != 1 || !reflect.DeepEqual(keys[0].AllowedModels, []string{"existingmodel"}) || !keys[0].AllowsModel("existingmodel") || keys[0].Disabled {
			t.Fatalf("normalized merge model lost its restricted key: %+v", keys)
		}
	})

	t.Run("empty upstream model list leaves channel unchanged", func(t *testing.T) {
		t.Parallel()
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))
		}))

		server, store := newFixture(t)

		ctx := context.Background()
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name:         "empty-list-channel",
			URLs:         model.ChannelURLs{{URL: upstream.URL}},
			Priority:     1,
			ModelEntries: []model.ModelEntry{{Model: "keep-me"}},
			Enabled:      true,
		})
		if err != nil {
			t.Fatalf("CreateConfig failed: %v", err)
		}
		if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
			{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "k", KeyStrategy: model.KeyStrategySequential},
		}); err != nil {
			t.Fatalf("CreateAPIKeysBatch failed: %v", err)
		}

		refresh(t, server, ctx, BatchRefreshModelsRequest{
			ChannelIDs: []int64{cfg.ID},
			Mode:       "replace",
		}, "failed")

		got, err := store.GetConfig(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetConfig failed: %v", err)
		}
		if !reflect.DeepEqual(got.ModelEntries, []model.ModelEntry{{Model: "keep-me"}}) {
			t.Fatalf("models changed after empty refresh: %#v", got.ModelEntries)
		}
	})

	t.Run("replace mode unions per-key models across groups", func(t *testing.T) {
		t.Parallel()
		var (
			upstreamAuthMu sync.Mutex
			upstreamAuth   []string
		)
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" {
				http.NotFound(w, r)
				return
			}
			auth := r.Header.Get("Authorization")
			upstreamAuthMu.Lock()
			upstreamAuth = append(upstreamAuth, auth)
			upstreamAuthMu.Unlock()
			switch auth {
			case "Bearer group-a":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"ma-1"}]}`))
			case "Bearer group-b":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"mb-1"}]}`))
			default:
				http.Error(w, "invalid api key", http.StatusUnauthorized)
			}
		}))

		server, store := newFixture(t)

		ctx := context.Background()
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name:         "multi-group-channel",
			URLs:         model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
			Priority:     1,
			ModelEntries: []model.ModelEntry{{Model: "stale-only"}},
			Enabled:      true,
		})
		if err != nil {
			t.Fatalf("CreateConfig failed: %v", err)
		}
		// group-a 正常可用；group-b 作用域被裁剪空而自动禁用（凭据仍有效）；
		// manual-off 手动禁用，不得参与探测。
		if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
			{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "group-a", KeyStrategy: model.KeyStrategySequential},
			{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "group-b", KeyStrategy: model.KeyStrategySequential, Disabled: true, ModelScopeEmpty: true},
			{ChannelID: cfg.ID, KeyIndex: 2, APIKey: "manual-off", KeyStrategy: model.KeyStrategySequential, Disabled: true},
		}); err != nil {
			t.Fatalf("CreateAPIKeysBatch failed: %v", err)
		}

		refresh(t, server, ctx, BatchRefreshModelsRequest{
			ChannelIDs: []int64{cfg.ID},
			Mode:       "replace",
		}, "updated")

		got, err := store.GetConfig(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetConfig failed: %v", err)
		}
		wantModels := []model.ModelEntry{{Model: "ma-1"}, {Model: "mb-1"}}
		if !reflect.DeepEqual(got.ModelEntries, wantModels) {
			t.Fatalf("models=%#v, want %#v", got.ModelEntries, wantModels)
		}

		slices.Sort(upstreamAuth)
		wantAuth := []string{"Bearer group-a", "Bearer group-b"}
		if !reflect.DeepEqual(upstreamAuth, wantAuth) {
			t.Fatalf("Authorization set=%v, want %v", upstreamAuth, wantAuth)
		}

		keys, err := store.GetAPIKeys(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetAPIKeys failed: %v", err)
		}
		if len(keys) != 3 {
			t.Fatalf("key count=%d, want 3", len(keys))
		}
		if !reflect.DeepEqual(keys[0].AllowedModels, []string{"ma-1"}) || keys[0].Disabled || keys[0].ModelScopeEmpty {
			t.Fatalf("successful group-a key scope=%+v, want ma-1 and enabled", keys[0])
		}
		if !reflect.DeepEqual(keys[1].AllowedModels, []string{"mb-1"}) || keys[1].Disabled || keys[1].ModelScopeEmpty {
			t.Fatalf("successful scope-auto-disabled key must recover its scope: %+v", keys[1])
		}
		if !keys[2].Disabled {
			t.Fatalf("manually disabled key must stay disabled: %+v", keys[2])
		}
	})

	t.Run("replace mode continues with successful keys when one key probe fails", func(t *testing.T) {
		t.Parallel()
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" {
				http.NotFound(w, r)
				return
			}
			switch r.Header.Get("Authorization") {
			case "Bearer healthy":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"model-a"}]}`))
			case "Bearer broken":
				http.Error(w, "temporary upstream failure", http.StatusInternalServerError)
			default:
				http.Error(w, "invalid api key", http.StatusUnauthorized)
			}
		}))

		server, store := newFixture(t)

		ctx := context.Background()
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name:         "partial-probe-channel",
			URLs:         model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
			Priority:     1,
			ModelEntries: []model.ModelEntry{{Model: "model-a"}, {Model: "model-b"}, {Model: "stale-model"}},
			Enabled:      true,
		})
		if err != nil {
			t.Fatalf("CreateConfig failed: %v", err)
		}
		if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
			{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "healthy", AllowedModels: []string{"model-a"}, KeyStrategy: model.KeyStrategySequential},
			{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "broken", AllowedModels: []string{"model-b"}, KeyStrategy: model.KeyStrategySequential},
		}); err != nil {
			t.Fatalf("CreateAPIKeysBatch failed: %v", err)
		}

		response := refresh(t, server, ctx, BatchRefreshModelsRequest{
			ChannelIDs: []int64{cfg.ID},
			Mode:       "replace",
		}, "updated")

		if response.Data.Results[0].Warning == "" {
			t.Fatalf("expected partial-key warning: %+v", response.Data.Results[0])
		}

		got, err := store.GetConfig(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetConfig failed: %v", err)
		}
		want := []model.ModelEntry{{Model: "model-a"}, {Model: "model-b"}}
		if !reflect.DeepEqual(got.ModelEntries, want) {
			t.Fatalf("models=%#v, want %#v (failed key keeps the models it already serves; stale models still drop)", got.ModelEntries, want)
		}
		keys, err := store.GetAPIKeys(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetAPIKeys failed: %v", err)
		}
		if len(keys) != 2 {
			t.Fatalf("key count=%d, want 2", len(keys))
		}
		if !reflect.DeepEqual(keys[0].AllowedModels, []string{"model-a"}) || keys[0].ModelScopeEmpty || keys[0].Disabled {
			t.Fatalf("healthy key scope=%+v, want model-a and enabled", keys[0])
		}
		if !reflect.DeepEqual(keys[1].AllowedModels, []string{"model-b"}) || keys[1].ModelScopeEmpty || keys[1].Disabled {
			t.Fatalf("failed key must keep its previous scope: %+v", keys[1])
		}
	})

	t.Run("replace mode keeps failed key models routable", func(t *testing.T) {
		cases := []struct {
			name         string
			oldModels    []model.ModelEntry
			allowed      []string
			detected     []string
			wantRetained []model.ModelEntry
			wantAllowed  []string
			routingModel string
			stripPrefix  bool
		}{
			{
				name: "source prefix normalization with another alias",
				oldModels: []model.ModelEntry{
					{Model: "vendor/Foo"}, {Model: "alias", RedirectModel: "vendor/Foo"},
				},
				allowed: []string{"vendor/Foo", "alias"}, detected: []string{"vendor/Foo"},
				wantRetained: []model.ModelEntry{
					{Model: "Foo", RedirectModel: "vendor/Foo"}, {Model: "alias", RedirectModel: "vendor/Foo"},
				},
				wantAllowed: []string{"Foo", "alias"}, routingModel: "Foo", stripPrefix: true,
			},
			{
				name: "source prefix normalization with thinking suffix",
				oldModels: []model.ModelEntry{
					{Model: "vendor/Foo"}, {Model: "vendor/Foo(max)"},
				},
				allowed: []string{"vendor/Foo"},
				wantRetained: []model.ModelEntry{
					{Model: "Foo", RedirectModel: "vendor/Foo"},
					{Model: "Foo(max)", RedirectModel: "vendor/Foo(max)"},
				},
				wantAllowed: []string{"Foo"}, routingModel: "Foo", stripPrefix: true,
			},
			{
				name: "explicit base takes precedence over thinking alias",
				oldModels: []model.ModelEntry{
					{Model: "foo", RedirectModel: "up-a"}, {Model: "foo(max)", RedirectModel: "up-b"},
				},
				allowed: []string{"foo"},
				wantRetained: []model.ModelEntry{
					{Model: "foo", RedirectModel: "up-a"}, {Model: "foo(max)", RedirectModel: "up-b"},
				},
				wantAllowed: []string{"foo"}, routingModel: "foo",
			},
			{
				name:      "failed key retains all configured targets",
				oldModels: []model.ModelEntry{{Model: "foo", RedirectModel: "up-a"}, {Model: "foo", RedirectModel: "up-b"}},
				allowed:   []string{"foo"}, detected: []string{"up-a"},
				wantRetained: []model.ModelEntry{{Model: "foo", RedirectModel: "up-a"}, {Model: "foo", RedirectModel: "up-b"}},
				wantAllowed:  []string{"foo"}, routingModel: "foo",
			},
			{
				name:      "normalization preserves group with disabled target",
				oldModels: []model.ModelEntry{{Model: "vendor/Foo", RedirectModel: "up-a"}, {Model: "vendor/Foo", RedirectModel: "up-b", Disabled: true}},
				allowed:   []string{"vendor/Foo"}, detected: []string{"up-a"},
				wantRetained: []model.ModelEntry{{Model: "vendor/Foo", RedirectModel: "up-a"}, {Model: "vendor/Foo", RedirectModel: "up-b", Disabled: true}},
				wantAllowed:  []string{"vendor/Foo"}, routingModel: "vendor/Foo", stripPrefix: true,
			},
			{
				name: "thinking suffix identity", oldModels: []model.ModelEntry{{Model: "foo(max)"}},
				allowed: []string{"foo"}, wantRetained: []model.ModelEntry{{Model: "foo(max)"}},
				wantAllowed: []string{"foo"}, routingModel: "foo",
			},
			{
				name: "thinking suffix scope", oldModels: []model.ModelEntry{{Model: "foo(max)"}},
				allowed: []string{"foo(max)"}, wantRetained: []model.ModelEntry{{Model: "foo(max)"}},
				wantAllowed: []string{"foo(max)"}, routingModel: "foo",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/v1/models" {
						http.NotFound(w, r)
						return
					}
					if r.Header.Get("Authorization") == "Bearer broken" {
						http.Error(w, "rate limited", http.StatusTooManyRequests)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":[{"id":"other"}]}`))
				}))

				server, store := newFixture(t)
				ctx := context.Background()
				oldModels := append(append([]model.ModelEntry{}, tc.oldModels...), model.ModelEntry{Model: "stale"})
				cfg, err := store.CreateConfig(ctx, &model.Config{
					Name: "failed-key-routing", URLs: model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
					ModelEntries: oldModels, Enabled: true,
				})
				if err != nil {
					t.Fatalf("CreateConfig failed: %v", err)
				}
				if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
					{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "healthy", AllowedModels: []string{"other"}},
					{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "broken", AllowedModels: tc.allowed, DetectedModels: tc.detected},
				}); err != nil {
					t.Fatalf("CreateAPIKeysBatch failed: %v", err)
				}
				refresh(t, server, ctx, BatchRefreshModelsRequest{
					ChannelIDs: []int64{cfg.ID}, Mode: "replace", StripModelSourcePrefix: tc.stripPrefix,
				}, "updated")

				stored, err := store.GetConfig(ctx, cfg.ID)
				if err != nil {
					t.Fatalf("GetConfig failed: %v", err)
				}
				wantModels := append([]model.ModelEntry{{Model: "other"}}, tc.wantRetained...)
				if !reflect.DeepEqual(stored.ModelEntries, wantModels) {
					t.Fatalf("models=%#v, want %#v", stored.ModelEntries, wantModels)
				}
				keys, err := store.GetAPIKeys(ctx, cfg.ID)
				if err != nil {
					t.Fatalf("GetAPIKeys failed: %v", err)
				}
				if len(keys) != 2 {
					t.Fatalf("key count=%d, want 2", len(keys))
				}
				if !reflect.DeepEqual(keys[1].DetectedModels, tc.detected) {
					t.Fatalf("failed key detected models changed: got %v, want %v", keys[1].DetectedModels, tc.detected)
				}
				if !reflect.DeepEqual(keys[1].AllowedModels, tc.wantAllowed) || !keys[1].AllowsModel(tc.routingModel) || keys[1].Disabled || keys[1].ModelScopeEmpty {
					t.Fatalf("failed key cannot serve %q after replace: %+v", tc.routingModel, keys[1])
				}
			})
		}
	})

	t.Run("replace mode rejects conflicting models from failed keys", func(t *testing.T) {
		cases := []struct {
			name        string
			oldModel    model.ModelEntry
			allowed     string
			fetched     string
			stripPrefix bool
		}{
			{
				name: "normalized alias collision", oldModel: model.ModelEntry{Model: "vendor/Foo"},
				allowed: "vendor/Foo", fetched: "Foo", stripPrefix: true,
			},
			{
				name: "fetched base shadows retained thinking alias", oldModel: model.ModelEntry{Model: "foo(max)", RedirectModel: "vendor/model"},
				allowed: "foo", fetched: "foo",
			},
			{
				name: "redirect collision", oldModel: model.ModelEntry{Model: "alias", RedirectModel: "vendor/model"},
				allowed: "alias", fetched: "alias",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/v1/models" {
						http.NotFound(w, r)
						return
					}
					if r.Header.Get("Authorization") == "Bearer broken" {
						http.Error(w, "rate limited", http.StatusTooManyRequests)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"data":[{"id":%q}]}`, tc.fetched)
				}))

				server, store := newFixture(t)
				ctx := context.Background()
				cfg, err := store.CreateConfig(ctx, &model.Config{
					Name: "conflicting-failed-key", URLs: model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
					ModelEntries: []model.ModelEntry{tc.oldModel}, Enabled: true,
				})
				if err != nil {
					t.Fatalf("CreateConfig failed: %v", err)
				}
				if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
					{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "healthy"},
					{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "broken", AllowedModels: []string{tc.allowed}},
				}); err != nil {
					t.Fatalf("CreateAPIKeysBatch failed: %v", err)
				}

				refresh(t, server, ctx, BatchRefreshModelsRequest{
					ChannelIDs: []int64{cfg.ID}, Mode: "replace", StripModelSourcePrefix: tc.stripPrefix,
				}, "failed")

				stored, err := store.GetConfig(ctx, cfg.ID)
				if err != nil {
					t.Fatalf("GetConfig failed: %v", err)
				}
				if !reflect.DeepEqual(stored.ModelEntries, []model.ModelEntry{tc.oldModel}) {
					t.Fatalf("channel models changed after rejected refresh: %#v", stored.ModelEntries)
				}
				keys, err := store.GetAPIKeys(ctx, cfg.ID)
				if err != nil {
					t.Fatalf("GetAPIKeys failed: %v", err)
				}
				if len(keys) != 2 {
					t.Fatalf("key count=%d, want 2", len(keys))
				}
				if !reflect.DeepEqual(keys[1].AllowedModels, []string{tc.allowed}) || keys[1].Disabled || keys[1].ModelScopeEmpty {
					t.Fatalf("failed key scope changed after rejected refresh: %+v", keys[1])
				}
			})
		}
	})

	t.Run("replace mode keeps all models when an unrestricted key probe fails", func(t *testing.T) {
		t.Parallel()
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "Bearer healthy" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"glm-5.2"}]}`))
				return
			}
			http.Error(w, "rate limited", http.StatusTooManyRequests)
		}))

		server, store := newFixture(t)

		ctx := context.Background()
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name:         "unrestricted-probe-channel",
			URLs:         model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
			Priority:     1,
			ModelEntries: []model.ModelEntry{{Model: "glm-5.2"}, {Model: "vendor/Only-B"}},
			Enabled:      true,
		})
		if err != nil {
			t.Fatalf("CreateConfig failed: %v", err)
		}
		if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
			{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "healthy", KeyStrategy: model.KeyStrategySequential},
			{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "cooling", KeyStrategy: model.KeyStrategySequential},
		}); err != nil {
			t.Fatalf("CreateAPIKeysBatch failed: %v", err)
		}

		refresh(t, server, ctx, BatchRefreshModelsRequest{
			ChannelIDs:             []int64{cfg.ID},
			Mode:                   "replace",
			LowercaseModels:        true,
			StripModelSourcePrefix: true,
		}, "updated")

		got, err := store.GetConfig(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetConfig failed: %v", err)
		}
		// 保留的条目走同一归一化：别名去前缀并小写，上游名保留为重定向。
		want := []model.ModelEntry{{Model: "glm-5.2"}, {Model: "only-b", RedirectModel: "vendor/Only-B"}}
		if !reflect.DeepEqual(got.ModelEntries, want) {
			t.Fatalf("models=%#v, want %#v", got.ModelEntries, want)
		}
		keys, err := store.GetAPIKeys(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetAPIKeys failed: %v", err)
		}
		if len(keys) != 2 {
			t.Fatalf("key count=%d, want 2", len(keys))
		}
		if len(keys[1].AllowedModels) != 0 || keys[1].ModelScopeEmpty || keys[1].Disabled {
			t.Fatalf("failed unrestricted key must stay unrestricted: %+v", keys[1])
		}
	})

	t.Run("replace mode probes cooling keys and skips manually disabled keys", func(t *testing.T) {
		t.Parallel()
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch r.Header.Get("Authorization") {
			case "Bearer ready", "Bearer cooling-empty":
				_, _ = w.Write([]byte(`{"data":[{"id":"glm-5.2"}]}`))
			case "Bearer cooling":
				_, _ = w.Write([]byte(`{"data":[{"id":"glm-5.2"},{"id":"glm-5.2-air"}]}`))
			case "Bearer manual-off":
				_, _ = w.Write([]byte(`{"data":[{"id":"glm-hidden"}]}`))
			default:
				http.Error(w, "invalid api key", http.StatusUnauthorized)
			}
		}))

		server, store := newFixture(t)

		ctx := context.Background()
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name:         "cooling-key-channel",
			URLs:         model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
			Priority:     1,
			ModelEntries: []model.ModelEntry{{Model: "glm-5.2"}},
			Enabled:      true,
		})
		if err != nil {
			t.Fatalf("CreateConfig failed: %v", err)
		}
		cooldownUntil := time.Now().Add(time.Hour).Unix()
		if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
			{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "ready", KeyStrategy: model.KeyStrategySequential},
			{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "cooling", KeyStrategy: model.KeyStrategySequential,
				CooldownUntil: cooldownUntil, CooldownDurationMs: time.Hour.Milliseconds()},
			{ChannelID: cfg.ID, KeyIndex: 2, APIKey: "cooling-empty", KeyStrategy: model.KeyStrategySequential,
				Disabled: true, ModelScopeEmpty: true, CooldownUntil: cooldownUntil, CooldownDurationMs: time.Hour.Milliseconds()},
			{ChannelID: cfg.ID, KeyIndex: 3, APIKey: "manual-off", KeyStrategy: model.KeyStrategySequential,
				Disabled: true, AllowedModels: []string{"glm-5.2"}},
		}); err != nil {
			t.Fatalf("CreateAPIKeysBatch failed: %v", err)
		}

		refresh(t, server, ctx, BatchRefreshModelsRequest{
			ChannelIDs: []int64{cfg.ID},
			Mode:       "replace",
		}, "updated")

		got, err := store.GetConfig(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetConfig failed: %v", err)
		}
		wantModels := []model.ModelEntry{{Model: "glm-5.2"}, {Model: "glm-5.2-air"}}
		if !reflect.DeepEqual(got.ModelEntries, wantModels) {
			t.Fatalf("models=%#v, want %#v (cooling keys stay in the union, manually disabled keys stay out)", got.ModelEntries, wantModels)
		}
		keys, err := store.GetAPIKeys(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetAPIKeys failed: %v", err)
		}
		if len(keys) != 4 {
			t.Fatalf("key count=%d, want 4", len(keys))
		}
		if !reflect.DeepEqual(keys[0].AllowedModels, []string{"glm-5.2"}) || keys[0].ModelScopeEmpty || keys[0].Disabled {
			t.Fatalf("ready key scope=%+v, want [glm-5.2]", keys[0])
		}
		if !reflect.DeepEqual(keys[1].AllowedModels, []string{"glm-5.2", "glm-5.2-air"}) || keys[1].ModelScopeEmpty || keys[1].Disabled {
			t.Fatalf("cooling key scope must be refreshed, got %+v", keys[1])
		}
		if keys[1].CooldownUntil != cooldownUntil || keys[1].CooldownDurationMs != time.Hour.Milliseconds() {
			t.Fatalf("scope refresh changed key cooldown: %+v", keys[1])
		}
		if keys[2].CooldownUntil != cooldownUntil || keys[2].CooldownDurationMs != time.Hour.Milliseconds() {
			t.Fatalf("scope recovery changed key cooldown: %+v", keys[2])
		}
		if !reflect.DeepEqual(keys[2].AllowedModels, []string{"glm-5.2"}) || keys[2].ModelScopeEmpty || keys[2].Disabled {
			t.Fatalf("cooling scope-empty key must recover, got %+v", keys[2])
		}
		if !reflect.DeepEqual(keys[3].AllowedModels, []string{"glm-5.2"}) || keys[3].ModelScopeEmpty || !keys[3].Disabled {
			t.Fatalf("manually disabled key must stay untouched, got %+v", keys[3])
		}
	})

	t.Run("replace mode keeps cooling key scope when probe fails", func(t *testing.T) {
		t.Parallel()
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" {
				http.NotFound(w, r)
				return
			}
			switch r.Header.Get("Authorization") {
			case "Bearer ready":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"glm-5.2"}]}`))
			case "Bearer cooling":
				http.Error(w, "rate limited", http.StatusTooManyRequests)
			default:
				http.Error(w, "invalid api key", http.StatusUnauthorized)
			}
		}))

		server, store := newFixture(t)

		ctx := context.Background()
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name:     "cooling-probe-failure",
			URLs:     model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
			Priority: 1,
			ModelEntries: []model.ModelEntry{
				{Model: "glm-5.2"},
				{Model: "glm-5.2-air"},
				{Model: "stale-model"},
			},
			Enabled: true,
		})
		if err != nil {
			t.Fatalf("CreateConfig failed: %v", err)
		}
		cooldownUntil := time.Now().Add(time.Hour).Unix()
		if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
			{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "ready", KeyStrategy: model.KeyStrategySequential, AllowedModels: []string{"glm-5.2"}},
			{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "cooling", KeyStrategy: model.KeyStrategySequential,
				AllowedModels: []string{"glm-5.2", "glm-5.2-air"}, CooldownUntil: cooldownUntil, CooldownDurationMs: time.Hour.Milliseconds()},
		}); err != nil {
			t.Fatalf("CreateAPIKeysBatch failed: %v", err)
		}

		refresh(t, server, ctx, BatchRefreshModelsRequest{
			ChannelIDs: []int64{cfg.ID},
			Mode:       "replace",
		}, "updated")

		got, err := store.GetConfig(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetConfig failed: %v", err)
		}
		wantModels := []model.ModelEntry{{Model: "glm-5.2"}, {Model: "glm-5.2-air"}}
		if !reflect.DeepEqual(got.ModelEntries, wantModels) {
			t.Fatalf("models=%#v, want %#v", got.ModelEntries, wantModels)
		}
		keys, err := store.GetAPIKeys(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("GetAPIKeys failed: %v", err)
		}
		if len(keys) != 2 {
			t.Fatalf("key count=%d, want 2", len(keys))
		}
		if !reflect.DeepEqual(keys[1].AllowedModels, []string{"glm-5.2", "glm-5.2-air"}) || keys[1].ModelScopeEmpty || keys[1].Disabled {
			t.Fatalf("failed cooling key scope must stay unchanged, got %+v", keys[1])
		}
		if keys[1].CooldownUntil != cooldownUntil {
			t.Fatalf("cooldown=%d, want %d", keys[1].CooldownUntil, cooldownUntil)
		}
	})

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "invalid mode", body: `{"channel_ids":[1],"mode":"xxx"}`},
		{name: "invalid JSON", body: `{"channel_ids":`},
		{name: "empty channel IDs", body: `{"channel_ids":[],"mode":"merge"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w := newTestContext(t, newJSONRequestBytes(http.MethodPost, "/admin/channels/models/refresh-batch", []byte(tc.body)))
			(newTestServer(&Server{})).HandleBatchRefreshModels(c)
			response := mustParseAPIResponse[batchRefreshData](t, w.Body.Bytes())
			if w.Code != http.StatusBadRequest || response.Success || response.Error == "" {
				t.Fatalf("invalid request status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
}

func TestAvailableModelFetchAPIKeysScopeEmptyFallback(t *testing.T) {
	now := time.Now()
	keys := []*model.APIKey{
		{KeyIndex: 0, APIKey: "manual-off", Disabled: true},
		{KeyIndex: 1, APIKey: "scope-empty", Disabled: true, ModelScopeEmpty: true},
		{KeyIndex: 2, APIKey: "cooling-normal", CooldownUntil: now.Add(5 * time.Minute).Unix()},
		{KeyIndex: 3, APIKey: "normal"},
		{KeyIndex: 4, APIKey: "scope-empty-cooling", Disabled: true, ModelScopeEmpty: true, CooldownUntil: now.Add(5 * time.Minute).Unix()},
	}
	got := availableModelFetchAPIKeys(keys, now)
	gotNames := make([]string, 0, len(got))
	for _, key := range got {
		gotNames = append(gotNames, key.APIKey)
	}
	want := []string{"normal", "scope-empty"}
	if !reflect.DeepEqual(gotNames, want) {
		t.Fatalf("keys=%v, want %v", gotNames, want)
	}

	allCooling := []*model.APIKey{
		{KeyIndex: 0, APIKey: "cool-late", CooldownUntil: now.Add(10 * time.Minute).Unix()},
		{KeyIndex: 1, APIKey: "cool-soon", CooldownUntil: now.Add(3 * time.Minute).Unix()},
		{KeyIndex: 2, APIKey: "scope-empty", Disabled: true, ModelScopeEmpty: true},
	}
	got = availableModelFetchAPIKeys(allCooling, now)
	gotNames = gotNames[:0]
	for _, key := range got {
		gotNames = append(gotNames, key.APIKey)
	}
	want = []string{"cool-soon", "scope-empty"}
	if !reflect.DeepEqual(gotNames, want) {
		t.Fatalf("all-cooling keys=%v, want %v", gotNames, want)
	}
}

func TestBatchRefreshNormalizedAliasDoesNotGrantUpstreamCapability(t *testing.T) {
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := "foo"
		if r.Header.Get("Authorization") == "Bearer vendor-key" {
			id = "vendor/foo"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":[{"id":%q}]}`, id)
	}))
	defer upstream.Close()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{Name: "normalized", Enabled: true, URLs: model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}}, ModelEntries: []model.ModelEntry{{Model: "old"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "vendor-key"}, {ChannelID: cfg.ID, KeyIndex: 1, APIKey: "plain-key"}}); err != nil {
		t.Fatal(err)
	}
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/refresh-batch", map[string]any{"channel_ids": []int64{cfg.ID}, "mode": "replace", "strip_model_source_prefix": true}))
	server.HandleBatchRefreshModels(c)
	var summary struct {
		Updated int `json:"updated"`
	}
	mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &summary)
	if summary.Updated != 1 {
		t.Fatalf("refresh failed: %s", w.Body.String())
	}
	got, err := store.GetConfig(ctx, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := store.GetAPIKeys(ctx, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("response=%s models=%+v vendor allowed=%v detected=%v", w.Body.String(), got.ModelEntries, keys[0].AllowedModels, keys[0].DetectedModels)
	if !reflect.DeepEqual(keys[0].DetectedModels, []string{"vendor/foo"}) {
		t.Fatal("normalized logical alias was incorrectly persisted as an upstream capability")
	}
}

func TestBatchRefreshMergeNormalizationKeepsOriginalTargetScope(t *testing.T) {
	for _, override := range []bool{false, true} {
		t.Run(fmt.Sprintf("body_override=%v", override), func(t *testing.T) {
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id := "other"
				if r.Header.Get("Authorization") == "Bearer vendor-key" {
					id = "vendor/foo"
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"data":[{"id":%q}]}`, id)
			}))
			defer upstream.Close()
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			ctx := context.Background()
			cfg, err := store.CreateConfig(ctx, &model.Config{Name: "normalized", Enabled: true, URLs: model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}}, ModelEntries: []model.ModelEntry{{Model: "vendor/foo"}, {Model: "foo", RedirectModel: "other"}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "vendor-key", AllowedModels: []string{"vendor/foo"}, CooldownUntil: time.Now().Add(time.Hour).Unix()}, {ChannelID: cfg.ID, KeyIndex: 1, APIKey: "plain-key"}, {ChannelID: cfg.ID, KeyIndex: 2, APIKey: "other-key", AllowedModels: []string{"foo"}, CooldownUntil: time.Now().Add(time.Hour).Unix()}}); err != nil {
				t.Fatal(err)
			}
			if override {
				cfg.CustomRequestRules = &model.CustomRequestRules{Body: []model.CustomBodyRule{{Action: model.RuleActionOverride, Path: "model", Value: []byte(`"forced"`)}}}
				if _, err := store.UpdateConfig(ctx, cfg.ID, cfg); err != nil {
					t.Fatal(err)
				}
				if err := store.UpdateAPIKeyModelScopes(ctx, cfg.ID, map[int]model.APIKeyModelScope{
					0: {AllowedModels: []string{"vendor/foo"}, DetectedModels: []string{"forced"}},
					2: {AllowedModels: []string{"foo"}, DetectedModels: []string{"forced"}},
				}); err != nil {
					t.Fatal(err)
				}
			}

			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/refresh-batch", map[string]any{"channel_ids": []int64{cfg.ID}, "mode": "merge", "strip_model_source_prefix": true}))
			server.HandleBatchRefreshModels(c)
			var summary struct {
				Updated int `json:"updated"`
			}
			mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &summary)
			if summary.Updated != 1 {
				t.Fatalf("refresh failed: %s", w.Body.String())
			}
			got, err := store.GetConfig(ctx, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			keys, err := store.GetAPIKeys(ctx, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("response=%s models=%+v vendor allowed=%v detected=%v", w.Body.String(), got.ModelEntries, keys[0].AllowedModels, keys[0].DetectedModels)
			if override {
				for _, index := range []int{0, 2} {
					if keys[index].Disabled || !keys[index].AllowsModel("foo") || !reflect.DeepEqual(keys[index].DetectedModels, []string{"forced"}) {
						t.Fatalf("custom model rule lost scope: %+v", keys[index])
					}
				}
				return
			}

			if !keys[0].AllowsModel("foo") || !keys[0].AllowsUpstreamModel("vendor/foo") || keys[0].AllowsUpstreamModel("other") {
				t.Fatal("merge broadened a cooling key from vendor/foo to another upstream")
			}
			if !keys[2].AllowsModel("foo") || !keys[2].AllowsUpstreamModel("other") || keys[2].AllowsUpstreamModel("vendor/foo") {
				t.Fatal("merge broadened the unchanged group scope")
			}

		})
	}
}

func TestBatchRefreshMergePreservesManualScopeAfterNormalization(t *testing.T) {
	var second atomic.Bool
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") == "Bearer manual" {
			if second.Load() {
				_, _ = io.WriteString(w, `{"data":[{"id":"vendor/foo"},{"id":"other"}]}`)
			} else {
				_, _ = io.WriteString(w, `{"data":[{"id":"vendor/foo"}]}`)
			}
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"other"}]}`)
	}))
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name: "manual-policy", Enabled: true,
		URLs:         model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
		ModelEntries: []model.ModelEntry{{Model: "vendor/foo"}, {Model: "foo", RedirectModel: "other"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "manual", AllowedModels: []string{"vendor/foo"}},
		{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "unrestricted"},
	}); err != nil {
		t.Fatal(err)
	}
	refresh := func(mode string) {
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/refresh-batch", map[string]any{
			"channel_ids": []int64{cfg.ID}, "mode": mode, "strip_model_source_prefix": true,
		}))
		server.HandleBatchRefreshModels(c)
		var summary struct {
			Failed int `json:"failed"`
		}
		mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &summary)
		if summary.Failed != 0 {
			t.Fatalf("refresh failed: %s", w.Body.String())
		}
	}
	refresh("merge")
	keys, err := store.GetAPIKeys(ctx, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("first refresh: allowed=%v detected=%v", keys[0].AllowedModels, keys[0].DetectedModels)
	if !keys[0].AllowsModel("foo") || !keys[0].AllowsUpstreamModel("vendor/foo") || keys[0].AllowsUpstreamModel("other") {
		t.Fatalf("first refresh lost manual scope: %+v", keys[0])
	}
	second.Store(true)
	refresh("merge")
	keys, err = store.GetAPIKeys(ctx, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("second refresh: allowed=%v detected=%v", keys[0].AllowedModels, keys[0].DetectedModels)
	if keys[0].AllowsUpstreamModel("other") || keys[0].ModelScopeAuto {
		t.Fatalf("second merge broadened manual policy to other: %+v", keys[0])
	}
	// An explicit replacement opts the same Key into discovery updates.
	refresh("replace")
	keys, err = store.GetAPIKeys(ctx, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !keys[0].ModelScopeAuto || !keys[0].AllowsUpstreamModel("other") {
		t.Fatalf("replacement did not adopt discovery: %+v", keys[0])
	}
	second.Store(false)
	refresh("merge")
	keys, err = store.GetAPIKeys(ctx, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !keys[0].ModelScopeAuto || keys[0].AllowsUpstreamModel("other") || !keys[0].AllowsUpstreamModel("vendor/foo") {
		t.Fatalf("automatic scope did not follow the next probe: %+v", keys[0])
	}

}

func TestBatchRefreshAppliesProbeToProbedKeyAfterReindex(t *testing.T) {
	for _, mode := range []string{"merge", "replace"} {
		t.Run(mode, func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			ctx := context.Background()
			var channelID atomic.Int64
			var deleted atomic.Bool
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Header.Get("Authorization") == "Bearer first" {
					// The admin deletes the first Key while its probe is in flight,
					// shifting the second Key down to index 0.
					if deleted.CompareAndSwap(false, true) {
						if err := store.DeleteAPIKey(ctx, channelID.Load(), 0); err != nil {
							t.Error(err)
						}
						if err := store.CompactKeyIndices(ctx, channelID.Load(), 0); err != nil {
							t.Error(err)
						}
					}
					_, _ = io.WriteString(w, `{"data":[{"id":"first-model"}]}`)
					return
				}
				_, _ = io.WriteString(w, `{"data":[{"id":"second-model"}]}`)
			}))
			cfg, err := store.CreateConfig(ctx, &model.Config{
				Name: "reindexed", Enabled: true,
				URLs:         model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
				ModelEntries: []model.ModelEntry{{Model: "first-model"}, {Model: "second-model"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			channelID.Store(cfg.ID)
			if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
				{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "first", AllowedModels: []string{"first-model"}, DetectedModels: []string{"first-model"}, ModelScopeAuto: true},
				{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "second", AllowedModels: []string{"second-model"}, DetectedModels: []string{"second-model"}, ModelScopeAuto: true},
			}); err != nil {
				t.Fatal(err)
			}

			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/refresh-batch", map[string]any{
				"channel_ids": []int64{cfg.ID}, "mode": mode,
			}))
			server.HandleBatchRefreshModels(c)
			var summary struct {
				Failed int `json:"failed"`
			}
			mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &summary)
			if summary.Failed != 0 || !deleted.Load() {
				t.Fatalf("refresh failed or skipped the delete: %s", w.Body.String())
			}
			keys, err := store.GetAPIKeys(ctx, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(keys) != 1 || keys[0].APIKey != "second" {
				t.Fatalf("unexpected keys after delete: %d", len(keys))
			}
			if !keys[0].AllowsUpstreamModel("second-model") || keys[0].AllowsUpstreamModel("first-model") {
				t.Fatalf("applied the deleted Key's probe: %+v", keys[0])
			}
		})
	}
}

func TestBatchRefreshKeepsDuplicateCredentialRowsIndependent(t *testing.T) {
	for _, tc := range []struct {
		name, mode     string
		secondDisabled bool
		rateLimitLater bool
	}{
		{name: "merge skips disabled row", mode: "merge", secondDisabled: true},
		{name: "replace keeps failed row", mode: "replace", rateLimitLater: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probes atomic.Int32
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if probes.Add(1) > 1 && tc.rateLimitLater {
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":[{"id":"fresh-model"}]}`)
			}))
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			ctx := context.Background()
			cfg, err := store.CreateConfig(ctx, &model.Config{
				Name: "duplicate-credential", Enabled: true,
				URLs:         model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}},
				ModelEntries: []model.ModelEntry{{Model: "old-model"}, {Model: "fresh-model"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
				{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "shared", AllowedModels: []string{"old-model"}, DetectedModels: []string{"old-model"}, ModelScopeAuto: true},
				{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "shared", AllowedModels: []string{"old-model"}, DetectedModels: []string{"old-model"}, ModelScopeAuto: true, Disabled: tc.secondDisabled},
			}); err != nil {
				t.Fatal(err)
			}

			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/refresh-batch", map[string]any{
				"channel_ids": []int64{cfg.ID}, "mode": tc.mode,
			}))
			server.HandleBatchRefreshModels(c)
			var summary struct {
				Failed int `json:"failed"`
			}
			mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &summary)
			if summary.Failed != 0 {
				t.Fatalf("refresh failed: %s", w.Body.String())
			}
			keys, err := store.GetAPIKeys(ctx, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(keys) != 2 {
				t.Fatalf("unexpected key count: %d", len(keys))
			}
			// Rows are probed concurrently, so which row gets the successful probe is unordered;
			// each row must still adopt only its own result.
			adopted, kept := 0, 0
			for _, key := range keys {
				fresh, old := key.AllowsUpstreamModel("fresh-model"), key.AllowsUpstreamModel("old-model")
				switch {
				case fresh && !old:
					adopted++
				case old && !fresh:
					kept++
				}
			}
			if adopted != 1 || kept != 1 {
				t.Fatalf("rows did not keep independent probe results: %+v, %+v", keys[0], keys[1])
			}
		})
	}
}

type modelScopeEditStore struct {
	storage.Store
	edit func(context.Context) error
}

func (s *modelScopeEditStore) UpdateModelStateAndAPIKeyScopesIfSnapshotMatches(ctx context.Context, expected *model.Config, entries []model.ModelEntry, scheduled string, keys []*model.APIKey, scopes map[int]model.APIKeyModelScope) (bool, error) {
	if s.edit != nil {
		edit := s.edit
		s.edit = nil
		if err := edit(ctx); err != nil {
			return false, err
		}
	}
	return s.Store.UpdateModelStateAndAPIKeyScopesIfSnapshotMatches(ctx, expected, entries, scheduled, keys, scopes)
}

func TestBatchRefreshModelsRechecksConcurrentKeyPolicyAndIdentity(t *testing.T) {
	for _, change := range []string{"disable", "reindex", "credential", "manual scope"} {
		t.Run(change, func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			ctx := context.Background()
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				body := `{"data":[{"id":"a"},{"id":"b"}]}`
				if r.Header.Get("Authorization") == "Bearer second" {
					body = `{"data":[{"id":"c"}]}`
				}
				_, _ = io.WriteString(w, body)
			}))
			cfg, err := store.CreateConfig(ctx, &model.Config{Name: "concurrent-policy", URLs: model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}}, Enabled: true, ModelEntries: []model.ModelEntry{{Model: "a"}, {Model: "c"}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
				{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "first", AllowedModels: []string{"a"}, DetectedModels: []string{"a"}, ModelScopeAuto: true},
				{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "second", AllowedModels: []string{"c"}, DetectedModels: []string{"c"}, ModelScopeAuto: true},
			}); err != nil {
				t.Fatal(err)
			}
			server.store = &modelScopeEditStore{Store: store, edit: func(ctx context.Context) error {
				switch change {
				case "disable":
					c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/1/key-disable", map[string]any{"key_index": 0}))
					c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(cfg.ID)}}
					(newTestServer(&Server{store: store})).HandleAPIKeyDisable(c)
					if w.Code != http.StatusOK {
						return fmt.Errorf("disable status=%d body=%s", w.Code, w.Body.String())
					}
				case "reindex":
					if err := store.DeleteAPIKey(ctx, cfg.ID, 0); err != nil {
						return err
					}
					return store.CompactKeyIndices(ctx, cfg.ID, 0)
				case "credential":
					_, err := store.(*sqlstore.SQLStore).ExecContext(ctx, `UPDATE api_keys SET api_key = ? WHERE channel_id = ? AND key_index = 0`, "replacement", cfg.ID)
					return err
				case "manual scope":
					return store.UpdateAPIKeyModelScopes(ctx, cfg.ID, map[int]model.APIKeyModelScope{0: {AllowedModels: []string{"a"}, DetectedModels: []string{"a"}}})
				}
				return nil
			}}
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/refresh-batch", map[string]any{"channel_ids": []int64{cfg.ID}, "mode": "merge"}))
			server.HandleBatchRefreshModels(c)
			response := mustParseAPIResponse[struct {
				Results []BatchRefreshModelsItem `json:"results"`
			}](t, w.Body.Bytes())
			if w.Code != http.StatusOK || !response.Success || len(response.Data.Results) != 1 || response.Data.Results[0].Status != "updated" || response.Data.Results[0].Added != 1 {
				t.Fatalf("refresh response=%s", w.Body.String())
			}
			keys, err := store.GetAPIKeys(ctx, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "disable":
				if !keys[0].Disabled || !slices.Equal(keys[0].AllowedModels, []string{"a", "b"}) {
					t.Fatalf("lost manual disable or refreshed scope: %+v", keys[0])
				}
			case "reindex":
				if len(keys) != 1 || keys[0].APIKey != "second" || !slices.Equal(keys[0].AllowedModels, []string{"c"}) {
					t.Fatalf("probe applied to reindexed row: %+v", keys)
				}
			case "credential":
				if keys[0].APIKey != "replacement" || !slices.Equal(keys[0].AllowedModels, []string{"a"}) {
					t.Fatalf("stale probe applied to replacement credential: %+v", keys[0])
				}
			case "manual scope":
				if keys[0].ModelScopeAuto || !slices.Equal(keys[0].AllowedModels, []string{"a"}) {
					t.Fatalf("manual policy overwritten: %+v", keys[0])
				}
			}
		})
	}
}

func TestBatchRefreshModelsWriteFailureRollsBackModelAndKeyScopes(t *testing.T) {
	for _, failure := range []string{"scope", "model"} {
		t.Run(failure, func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			ctx := context.Background()
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":[{"id":"a"},{"id":"b"}]}`)
			}))
			cfg, err := store.CreateConfig(ctx, &model.Config{Name: "atomic-discovery", URLs: model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"openai"}}}, Enabled: true, ModelEntries: []model.ModelEntry{{Model: "a"}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "first", AllowedModels: []string{"a"}, DetectedModels: []string{"a"}, ModelScopeAuto: true}}); err != nil {
				t.Fatal(err)
			}
			trigger := `CREATE TRIGGER reject_scope BEFORE UPDATE OF allowed_models ON api_keys BEGIN SELECT RAISE(FAIL, 'injected scope failure'); END`
			if failure == "model" {
				trigger = `CREATE TRIGGER reject_model BEFORE INSERT ON channel_models WHEN NEW.model = 'b' BEGIN SELECT RAISE(FAIL, 'injected model failure'); END`
			}
			if _, err := store.(*sqlstore.SQLStore).ExecContext(ctx, trigger); err != nil {
				t.Fatal(err)
			}
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/models/refresh-batch", map[string]any{"channel_ids": []int64{cfg.ID}, "mode": "merge"}))
			server.HandleBatchRefreshModels(c)
			response := mustParseAPIResponse[struct {
				Results []BatchRefreshModelsItem `json:"results"`
			}](t, w.Body.Bytes())
			if w.Code != http.StatusOK || len(response.Data.Results) != 1 || response.Data.Results[0].Status != "failed" || response.Data.Results[0].Error == "" {
				t.Fatalf("refresh response=%s", w.Body.String())
			}
			got, err := store.GetConfig(ctx, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.ModelEntries) != 1 || got.ModelEntries[0].Model != "a" {
				t.Fatalf("failed refresh changed channel models: %+v", got.ModelEntries)
			}
			key, err := store.GetAPIKey(ctx, cfg.ID, 0)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(key.AllowedModels, []string{"a"}) || !slices.Equal(key.DetectedModels, []string{"a"}) || !key.ModelScopeAuto || key.Disabled {
				t.Fatalf("failed refresh changed key scope: %+v", key)
			}
		})
	}
}
