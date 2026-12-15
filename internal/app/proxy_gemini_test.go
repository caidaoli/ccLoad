package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/codexauth"
	"ccLoad/internal/model"
	"ccLoad/internal/util"

	"github.com/gin-gonic/gin"
)

/**
 * @brief 验证 Codex 模型清单的能力、令牌可见性及条件缓存契约
 * @param t 测试生命周期
 */
func TestProxyGemini_CodexModelsManifest(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	allowed, err := store.CreateConfig(context.Background(), &model.Config{
		Name: "codex-manifest-allowed", URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true,
		ModelEntries: []model.ModelEntry{{Model: "gpt-5.5"}, {Model: "gpt-6-sol"}, {Model: "gpt-6.3-astra"}, {Model: "gpt-6-chat-thinking"}, {Model: "gpt-4o"}, {Model: "claude-opus-5"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.CreateConfig(context.Background(), &model.Config{
		Name: "codex-manifest-denied", URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true,
		ModelEntries: []model.ModelEntry{{Model: "gpt-secret"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	server.authService = newTestAuthService(t)
	tokenHash := model.HashToken("codex-manifest-token")
	otherTokenHash := model.HashToken("other-codex-manifest-token")
	restriction := mustChannelRestriction(t, model.ChannelRestrictionModeAllow, allowed.ID)
	server.authService.authTokensMux.Lock()
	server.authService.authTokenModels[tokenHash] = mustModelRestriction(t, model.ModelRestrictionModeDeny, "GPT-4O")
	server.authService.authTokenChannels[tokenHash] = restriction
	server.authService.authTokenModels[otherTokenHash] = mustModelRestriction(t, model.ModelRestrictionModeAllow, "gpt-4o")
	server.authService.authTokensMux.Unlock()

	requestModels := func(hash, ifNoneMatch string) *httptest.ResponseRecorder {
		req := newRequest(http.MethodGet, "/v1/models?client_version=0.155.0", nil)
		req.Header.Set("User-Agent", "codex-cli/0.155.0")
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}
		client, response := newTestContext(t, req)
		client.Set("token_hash", hash)
		server.handleListOpenAIModels(client)
		return response
	}

	response := requestModels(tokenHash, "")
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d, body=%s", response.Code, response.Body.String())
	}
	var payload struct {
		Models []struct {
			Slug                  string   `json:"slug"`
			DefaultReasoningLevel string   `json:"default_reasoning_level"`
			Visibility            string   `json:"visibility"`
			SupportedInAPI        bool     `json:"supported_in_api"`
			ContextWindow         int64    `json:"context_window"`
			MaxContextWindow      *int64   `json:"max_context_window"`
			MultiAgentVersion     string   `json:"multi_agent_version"`
			InputModalities       []string `json:"input_modalities"`
			ModelMessages         struct {
				InstructionsTemplate string `json:"instructions_template"`
			} `json:"model_messages"`
			SupportedReasoningLevels []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
		} `json:"models"`
		Data json.RawMessage `json:"data"`
	}
	mustUnmarshalJSON(t, response.Body.Bytes(), &payload)
	if len(payload.Models) != 5 || len(payload.Data) != 0 {
		t.Fatalf("unexpected manifest: %+v", payload)
	}
	for index, expected := range []struct {
		slug          string
		contextWindow int64
		defaultEffort string
		efforts       []string
	}{
		{slug: "claude-opus-5", contextWindow: 1000000, defaultEffort: "none", efforts: []string{"none"}},
		{slug: "gpt-5.5", contextWindow: 272000, defaultEffort: "medium", efforts: []string{"low", "medium", "high", "xhigh"}},
		{slug: "gpt-6-chat-thinking", contextWindow: 272000, defaultEffort: "medium", efforts: []string{"low", "medium", "high", "xhigh", "max"}},
		{slug: "gpt-6-sol", contextWindow: 272000, defaultEffort: "medium", efforts: []string{"low", "medium", "high", "xhigh", "max"}},
		{slug: "gpt-6.3-astra", contextWindow: 272000, defaultEffort: "medium", efforts: []string{"low", "medium", "high", "xhigh", "max"}},
	} {
		entry := payload.Models[index]
		if entry.Slug != expected.slug || entry.Visibility != "list" || !entry.SupportedInAPI || entry.ContextWindow != expected.contextWindow || entry.MaxContextWindow != nil || entry.ModelMessages.InstructionsTemplate == "" || entry.MultiAgentVersion != "v2" || !slices.Contains(entry.InputModalities, "image") {
			t.Fatalf("incomplete Codex model: %+v", entry)
		}
		efforts := make([]string, 0, len(entry.SupportedReasoningLevels))
		for _, level := range entry.SupportedReasoningLevels {
			efforts = append(efforts, level.Effort)
		}
		if entry.DefaultReasoningLevel != expected.defaultEffort || !slices.Equal(efforts, expected.efforts) {
			t.Fatalf("incorrect reasoning metadata: %+v", entry)
		}
	}

	etag := response.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing manifest ETag")
	}
	if cached := requestModels(tokenHash, etag); cached.Code != http.StatusNotModified || cached.Body.Len() != 0 {
		t.Fatalf("conditional request: status=%d, body=%s", cached.Code, cached.Body.String())
	}
	if cached := requestModels(tokenHash, `"old", W/`+etag); cached.Code != http.StatusNotModified {
		t.Fatalf("weak conditional request: status=%d, body=%s", cached.Code, cached.Body.String())
	}
	if other := requestModels(otherTokenHash, etag); other.Code != http.StatusOK {
		t.Fatalf("different visible models reused ETag: status=%d, body=%s", other.Code, other.Body.String())
	} else {
		var visible struct {
			Models []struct {
				Slug                  string   `json:"slug"`
				InputModalities       []string `json:"input_modalities"`
				DefaultReasoningLevel string   `json:"default_reasoning_level"`
			} `json:"models"`
		}
		mustUnmarshalJSON(t, other.Body.Bytes(), &visible)
		if len(visible.Models) != 1 || visible.Models[0].Slug != "gpt-4o" || visible.Models[0].DefaultReasoningLevel != "none" || !slices.Contains(visible.Models[0].InputModalities, "image") {
			t.Fatalf("other token models=%+v", visible.Models)
		}
	}

	client, ordinary := newTestContext(t, newRequest(http.MethodGet, "/v1/models?client_version=", nil))
	client.Set("token_hash", tokenHash)
	server.handleListOpenAIModels(client)
	var ordinaryList struct {
		Object string `json:"object"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	mustUnmarshalJSON(t, ordinary.Body.Bytes(), &ordinaryList)
	if ordinary.Code != http.StatusOK || ordinaryList.Object != "list" || len(ordinaryList.Data) != 5 {
		t.Fatalf("empty client_version changed ordinary list: status=%d, body=%s", ordinary.Code, ordinary.Body.String())
	}
}

/**
 * @brief 验证原生 Codex 路由共同支持的模式、客户端版本门槛和目录缓存。
 * @param t 测试生命周期。
 */
func TestProxyGemini_CodexModelsReasoningModes(t *testing.T) {
	server := newInMemoryServer(t)
	ctx := context.Background()
	credential := func(plan string) string {
		t.Helper()
		raw, err := (&codexauth.Credential{
			Type: codexauth.ChannelType, AccountID: plan + "-account", PlanType: plan,
			AccessToken: "access", RefreshToken: "refresh", Expired: time.Now().Add(time.Hour).Format(time.RFC3339),
		}).JSON()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for _, channel := range []*model.Config{
		{
			Name: "native", Enabled: true,
			URLs: model.ChannelURLs{{URL: "https://relay.example.com", Protocols: []string{"codex"}}},
			ModelEntries: []model.ModelEntry{
				{Model: "gpt-6.3-astra"}, {Model: "gpt-6.2-astra"}, {Model: "gpt-5.6-terra"}, {Model: "gpt-4o"},
				{Model: "native-alias", RedirectModel: "gpt-6.3-astra"},
				{Model: "mixed-target-alias", RedirectModel: "gpt-6.3-astra"},
				{Model: "mixed-protocol-alias", RedirectModel: "gpt-6.3-astra"},
			},
		},
		{
			Name: "native-fallback", Enabled: true,
			URLs:         model.ChannelURLs{{URL: "https://fallback.example.com", Protocols: []string{"codex"}}},
			ModelEntries: []model.ModelEntry{{Model: "mixed-target-alias", RedirectModel: "gpt-6.2-astra"}},
		},
		{
			Name: "translated", Enabled: true,
			URLs:         model.ChannelURLs{{URL: "https://chat.example.com", Protocols: []string{"openai"}}},
			ModelEntries: []model.ModelEntry{{Model: "mixed-protocol-alias", RedirectModel: "gpt-6.3-astra"}},
		},
		{
			Name: "undeclared", Enabled: true,
			URLs:         model.ChannelURLs{{URL: "https://auto.example.com"}},
			ModelEntries: []model.ModelEntry{{Model: "undeclared-alias", RedirectModel: "gpt-6.3-astra"}},
		},
		{
			Name: "public-api", Enabled: true,
			URLs:         model.ChannelURLs{{URL: "https://api.openai.com", Protocols: []string{"codex"}}},
			ModelEntries: []model.ModelEntry{{Model: "public-api-alias", RedirectModel: "gpt-6.3-astra"}},
		},
		{
			Name: "pro-oauth", Enabled: true, AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credential("pro"),
			URLs:         model.ChannelURLs{{URL: codexUpstreamURL, Exact: true, Protocols: []string{"codex"}}},
			ModelEntries: []model.ModelEntry{{Model: "pro-astra-alias", RedirectModel: "gpt-6.3-astra"}},
		},
		{
			Name: "free-oauth", Enabled: true, AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credential("free"),
			URLs:         model.ChannelURLs{{URL: codexUpstreamURL, Exact: true, Protocols: []string{"codex"}}},
			ModelEntries: []model.ModelEntry{{Model: "free-terra-alias", RedirectModel: "gpt-5.6-terra"}},
		},
	} {
		if _, err := server.store.CreateConfig(ctx, channel); err != nil {
			t.Fatalf("create channel %q: %v", channel.Name, err)
		}
	}
	const token = "codex-reasoning-modes"
	if err := server.store.CreateAuthToken(ctx, &model.AuthToken{Token: model.HashToken(token), Description: token, IsActive: true}); err != nil {
		t.Fatal(err)
	}
	if err := server.authService.ReloadAuthTokens(); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	server.SetupRoutes(router)
	request := func(t *testing.T, version, etag string) *httptest.ResponseRecorder {
		t.Helper()
		req := newRequest(http.MethodGet, "/v1/models?client_version="+version, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("User-Agent", "codex-cli/0.177.3")
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		return serveHTTP(t, router, req)
	}
	t.Run("input capabilities across routes", func(t *testing.T) {
		for _, version := range []string{"pi", "0.177.0"} {
			response := request(t, version, "")
			var catalog struct {
				Models []struct {
					Slug    string   `json:"slug"`
					Grammar *bool    `json:"supports_openai_grammar_tools"`
					Input   []string `json:"input_modalities"`
				} `json:"models"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &catalog); err != nil || len(catalog.Models) == 0 {
				t.Fatalf("catalog: %s, err=%v", response.Body, err)
			}
			for _, entry := range catalog.Models {
				audio := slices.Contains([]string{"gpt-6.3-astra", "native-alias", "pro-astra-alias", "public-api-alias"}, entry.Slug)
				grammar := entry.Slug != "mixed-protocol-alias" && entry.Slug != "undeclared-alias" && entry.Slug != "gpt-4o"
				if slices.Contains(entry.Input, "audio") != audio || (entry.Grammar != nil) != (version == "pi") || (entry.Grammar != nil && *entry.Grammar != grammar) {
					t.Errorf("version=%s model=%+v, want audio=%v grammar=%v", version, entry, audio, grammar)
				}
			}
		}
	})
	t.Run("ETag", func(t *testing.T) {
		before := request(t, "0.176.9", "")
		etag := before.Header().Get("ETag")
		if before.Code != http.StatusOK || etag == "" {
			t.Fatalf("status=%d, ETag=%q, body=%s", before.Code, etag, before.Body.String())
		}
		after := request(t, "0.177.0", etag)
		if nextETag := after.Header().Get("ETag"); after.Code != http.StatusOK || nextETag == "" || nextETag == etag {
			t.Fatalf("conditional request: status=%d, ETag=%q, previous ETag=%q", after.Code, nextETag, etag)
		}
	})

	expected := map[string]struct {
		ultra, persistent bool
		multiAgentEffort  string
	}{
		"gpt-6.3-astra":        {ultra: true, persistent: true, multiAgentEffort: "xhigh"},
		"gpt-6.2-astra":        {ultra: true, multiAgentEffort: "xhigh"},
		"gpt-5.6-terra":        {ultra: true},
		"gpt-4o":               {},
		"native-alias":         {ultra: true, persistent: true, multiAgentEffort: "xhigh"},
		"mixed-target-alias":   {ultra: true, multiAgentEffort: "xhigh"},
		"mixed-protocol-alias": {},
		"undeclared-alias":     {},
		"public-api-alias":     {ultra: true, multiAgentEffort: "xhigh"},
		"pro-astra-alias":      {ultra: true, persistent: true, multiAgentEffort: "xhigh"},
		"free-terra-alias":     {},
	}
	for _, version := range []struct {
		name                 string
		extended, persistent bool
	}{
		{name: "0.143.9"},
		{name: "0.144.0", extended: true},
		{name: "0.176.9", extended: true},
		{name: "0.177.0", extended: true, persistent: true},
	} {
		t.Run(version.name, func(t *testing.T) {
			response := request(t, version.name, "")
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d, body=%s", response.Code, response.Body.String())
			}

			var payload struct {
				Models []struct {
					Slug                           string `json:"slug"`
					DefaultReasoningLevel          string `json:"default_reasoning_level"`
					MultiAgentReasoningEffort      string `json:"multi_agent_reasoning_effort"`
					SupportsReasoningEffortUpdates bool   `json:"supports_reasoning_effort_updates"`
					SupportedReasoningLevels       []struct {
						Effort string `json:"effort"`
					} `json:"supported_reasoning_levels"`
					ModelMessages struct {
						PersistentInstructions string `json:"persistent_instructions"`
						PersistentTurnBudget   *struct {
							Instructions           string `json:"instructions"`
							DeadlineTemplate       string `json:"deadline_template"`
							BudgetSeconds          int    `json:"budget_seconds"`
							RefreshIntervalSeconds int    `json:"refresh_interval_seconds"`
						} `json:"persistent_turn_budget"`
					} `json:"model_messages"`
				} `json:"models"`
			}
			mustUnmarshalJSON(t, response.Body.Bytes(), &payload)
			seen := make(map[string]bool, len(payload.Models))
			for _, entry := range payload.Models {
				want, ok := expected[entry.Slug]
				if !ok || seen[entry.Slug] {
					t.Fatalf("unexpected or duplicate model slug %q", entry.Slug)
				}
				seen[entry.Slug] = true
				efforts := make([]string, 0, len(entry.SupportedReasoningLevels))
				for _, level := range entry.SupportedReasoningLevels {
					efforts = append(efforts, level.Effort)
				}
				if slices.Contains(efforts, "ultra") != (want.ultra && version.extended) || slices.Contains(efforts, "persistent") != (want.persistent && version.persistent) {
					t.Errorf("%s supported reasoning levels = %v", entry.Slug, efforts)
				}
				if version.extended && entry.MultiAgentReasoningEffort != want.multiAgentEffort {
					t.Errorf("%s multi_agent_reasoning_effort = %q, want %q", entry.Slug, entry.MultiAgentReasoningEffort, want.multiAgentEffort)
				}
				if entry.Slug == "gpt-6.3-astra" {
					wantEfforts := []string{"low", "medium", "high", "xhigh"}
					if version.extended {
						wantEfforts = append(wantEfforts, "max", "ultra")
					}
					if version.persistent {
						wantEfforts = append(wantEfforts, "persistent")
					}
					if entry.DefaultReasoningLevel != "medium" || !slices.Equal(efforts, wantEfforts) {
						t.Errorf("%s default reasoning level = %q, efforts = %v, want medium and %v", entry.Slug, entry.DefaultReasoningLevel, efforts, wantEfforts)
					}
				}
				if want.persistent && version.persistent {
					if !entry.SupportsReasoningEffortUpdates {
						t.Errorf("%s persistent mode requires supports_reasoning_effort_updates", entry.Slug)
					}
					budget := entry.ModelMessages.PersistentTurnBudget
					if strings.TrimSpace(entry.ModelMessages.PersistentInstructions) == "" || budget == nil || strings.TrimSpace(budget.Instructions) == "" ||
						!strings.Contains(budget.DeadlineTemplate, "{{ deadline }}") || budget.BudgetSeconds != 86400 || budget.RefreshIntervalSeconds != 43200 {
						t.Errorf("%s incomplete persistent mode instructions or budget: %+v", entry.Slug, budget)
					}
				}
			}
			for slug := range expected {
				if !seen[slug] {
					t.Errorf("missing model %s", slug)
				}
			}
		})
	}
}

func TestProxyGemini_CodexModelsAstraServiceTiers(t *testing.T) {
	const declared = `[{"id":"ultrafast","name":"Ultrafast","description":"Lowest latency; 6x Standard token pricing."}]`
	for _, scenario := range []struct {
		name         string
		url          string
		protocols    []string
		mode         string
		modelID      string
		target       string
		extraTarget  string
		extraURL     string
		denyExtra    bool
		disableExtra bool
		oauth        bool
		manifest     string
		oldSource    bool
		oldAccount   bool
		want         string
	}{
		{name: "official API", want: "priority,ultrafast"},
		{name: "official 6.3 Astra", modelID: "gpt-6.3-astra", want: "priority"},
		{name: "6.3 Astra OAuth follows account", modelID: "gpt-6.3-astra", oauth: true, manifest: declared, want: "ultrafast"},
		{name: "official dated snapshot", modelID: "gpt-6-astra-2026-09-24", want: "priority,ultrafast"},
		{name: "API alias", modelID: "coding-alias", target: "gpt-6-astra", want: "priority,ultrafast"},
		{name: "different alias targets", modelID: "coding-alias", target: "gpt-6-astra", extraTarget: "gpt-6-sol", want: "unknown"},
		{name: "multiple identical routes", extraURL: "https://api.openai.com", want: "priority,ultrafast"},
		{name: "official Chat route", protocols: []string{"openai"}, want: "unknown"},
		{name: "official Chat local fallback", protocols: []string{"codex", "openai"}, mode: model.ProtocolTransformModeLocal, want: "unknown"},
		{name: "official Chat auto fallback unused", protocols: []string{"codex", "openai"}, want: "priority,ultrafast"},
		{name: "proxy route", url: "https://relay.example.com", want: "unknown"},
		{name: "proxy fallback", extraURL: "https://relay.example.com", want: "unknown"},
		{name: "denied proxy route", extraURL: "https://relay.example.com", denyExtra: true, want: "priority,ultrafast"},
		{name: "disabled proxy route", extraURL: "https://relay.example.com", disableExtra: true, want: "priority,ultrafast"},
		{name: "HTTP official host", url: "http://api.openai.com", want: "unknown"},
		{name: "unofficial port", url: "https://api.openai.com:444", want: "unknown"},
		{name: "host suffix", url: "https://api.openai.com.example.com", want: "unknown"},
		{name: "unsupported Astra variant", modelID: "gpt-6-astra-pro", want: "unknown"},
		{name: "OAuth manifest", oauth: true, manifest: declared, want: "ultrafast"},
		{name: "OAuth alias manifest", oauth: true, modelID: "coding-alias", target: "gpt-6-astra", manifest: declared, want: "ultrafast"},
		{name: "OAuth without manifest even promax", oauth: true, want: "unknown"},
		{name: "OAuth unknown tiers", oauth: true, manifest: "null", want: "unknown"},
		{name: "OAuth explicit no tiers", oauth: true, manifest: "[]", want: ""},
		{name: "OAuth changed endpoint", oauth: true, manifest: declared, oldSource: true, want: "unknown"},
		{name: "OAuth changed account", oauth: true, manifest: declared, oldAccount: true, want: "unknown"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			server.urlSelector = NewURLSelector()
			modelID := scenario.modelID
			if modelID == "" {
				modelID = "gpt-6-astra"
			}
			target := scenario.target
			if target == "" {
				target = modelID
			}
			baseURL := scenario.url
			if baseURL == "" {
				baseURL = "https://api.openai.com"
			}
			protocols := scenario.protocols
			if protocols == nil {
				protocols = []string{"codex"}
			}
			cfg := &model.Config{
				Name: "primary", Enabled: true,
				URLs:                  model.ChannelURLs{{URL: baseURL, Protocols: protocols}},
				ProtocolTransformMode: scenario.mode,
				ModelEntries:          []model.ModelEntry{{Model: modelID, RedirectModel: target}},
			}
			if scenario.extraTarget != "" {
				cfg.ModelEntries = append(cfg.ModelEntries, model.ModelEntry{Model: modelID, RedirectModel: scenario.extraTarget})
			}
			if scenario.oauth {
				cfg.AuthType = model.AuthTypeCodexOAuth
				cfg.URLs[0] = model.ChannelURL{URL: codexUpstreamURL, Exact: true, Protocols: []string{"codex"}}
				credential := &codexauth.Credential{AccessToken: "access", RefreshToken: "refresh", Type: codexauth.ChannelType,
					AccountID: "account", ChatGPTUserID: "user", PlanType: "promax", Expired: time.Now().Add(time.Hour).Format(time.RFC3339)}
				if scenario.manifest != "" {
					endpoint, err := codexauth.ModelsEndpoint(cfg.URLs[0].URL)
					if err != nil {
						t.Fatal(err)
					}
					if scenario.oldSource {
						endpoint = "https://relay.example.com/models"
					}
					credential.ModelManifest = &codexauth.ModelManifest{AccountID: "account", UserID: "user", PlanType: "promax", Endpoint: endpoint,
						SampledAt: time.Now().UnixNano(), Models: []codexauth.ManifestModel{{Slug: target, ServiceTiers: json.RawMessage(scenario.manifest)}}}
					if scenario.oldAccount {
						credential.ModelManifest.AccountID = "old-account"
					}
				}
				var err error
				cfg.OAuthCredential, err = credential.JSON()
				if err != nil {
					t.Fatal(err)
				}
			}
			primary, err := store.CreateConfig(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if scenario.extraURL != "" {
				extraModel := modelID
				extra, err := store.CreateConfig(context.Background(), &model.Config{Name: "extra", Enabled: true,
					URLs: model.ChannelURLs{{URL: scenario.extraURL, Protocols: []string{"codex"}}}, ModelEntries: []model.ModelEntry{{Model: extraModel}}})
				if err != nil {
					t.Fatal(err)
				}
				if scenario.disableExtra {
					server.urlSelector.DisableURL(extra.ID, extra.URLs[0].RuntimeURL())
				}
			}
			server.authService = newTestAuthService(t)
			tokenHash := model.HashToken("astra-models")
			server.authService.authTokensMux.Lock()
			server.authService.authTokenModels[tokenHash] = mustModelRestriction(t, model.ModelRestrictionModeAllow, modelID)
			if scenario.denyExtra {
				server.authService.authTokenChannels[tokenHash] = mustChannelRestriction(t, model.ChannelRestrictionModeAllow, primary.ID)
			}
			server.authService.authTokensMux.Unlock()
			request := newRequest(http.MethodGet, "/v1/models?client_version=0.159.2", nil)
			request.Header.Set("User-Agent", "codex-cli/0.159.2")
			client, response := newTestContext(t, request)
			client.Set("token_hash", tokenHash)
			server.handleListOpenAIModels(client)
			var payload struct {
				Models []struct {
					Slug         string          `json:"slug"`
					ServiceTiers json.RawMessage `json:"service_tiers"`
				} `json:"models"`
			}
			mustUnmarshalJSON(t, response.Body.Bytes(), &payload)
			if response.Code != http.StatusOK || len(payload.Models) != 1 || payload.Models[0].Slug != modelID {
				t.Fatalf("status=%d, payload=%s", response.Code, response.Body.String())
			}
			if scenario.want == "unknown" {
				if payload.Models[0].ServiceTiers != nil {
					t.Fatalf("service_tiers=%s, want omitted for an unknown list", payload.Models[0].ServiceTiers)
				}
				return
			}
			var tiers []codexauth.ServiceTier
			mustUnmarshalJSON(t, payload.Models[0].ServiceTiers, &tiers)
			ids := make([]string, len(tiers))
			for i, tier := range tiers {
				ids[i] = tier.ID
			}
			if strings.Join(ids, ",") != scenario.want || string(payload.Models[0].ServiceTiers) == "null" {
				t.Fatalf("service_tiers=%s, want IDs %q", payload.Models[0].ServiceTiers, scenario.want)
			}
		})
	}
}

func TestProxyGemini_CodexModelsOnlyResponsesCapable(t *testing.T) {
	util.RestoreEmbeddedModelCatalog()
	t.Cleanup(util.RestoreEmbeddedModelCatalog)
	if err := util.InstallModelCatalog(&util.ModelCatalogSnapshot{
		Version: util.ModelCatalogSchemaVersion,
		Models: []util.ModelCatalogEntry{
			{ID: "gpt-5.5", Provider: "openai", OutputModalities: []string{"text"}},
			{ID: "text-embedding-3-large", Provider: "openai", Family: "text-embedding", OutputModalities: []string{"text"}},
		},
	}, "models.dev"); err != nil {
		t.Fatal(err)
	}

	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.urlSelector = NewURLSelector()
	ctx := context.Background()
	compatible, err := store.CreateConfig(ctx, &model.Config{
		Name: "codex-responses-compatible", Enabled: true,
		ProtocolTransformMode: model.ProtocolTransformModeLocal,
		URLs:                  model.ChannelURLs{{URL: "https://example.com", Protocols: []string{"anthropic"}}},
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-5.5"},
			{Model: "claude-opus-5"},
			{Model: "coding-alias", RedirectModel: "claude-opus-5"},
			{Model: "gpt-image-2.5"},
			{Model: "image-alias", RedirectModel: "gpt-image-2.5"},
			{Model: "text-embedding-3-large"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	incompatible, err := store.CreateConfig(ctx, &model.Config{
		Name: "codex-responses-incompatible", Enabled: true,
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		URLs:                  model.ChannelURLs{{URL: "https://example.com", Protocols: []string{"openai"}}},
		ModelEntries:          []model.ModelEntry{{Model: "gpt-unroutable"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	disabled, err := store.CreateConfig(ctx, &model.Config{
		Name: "codex-responses-disabled-url", Enabled: true,
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		URLs: model.ChannelURLs{
			{URL: "https://codex.example.com", Protocols: []string{"codex"}},
			{URL: "https://openai.example.com", Protocols: []string{"openai"}},
		},
		ModelEntries: []model.ModelEntry{{Model: "gpt-disabled-route"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	server.urlSelector.DisableURL(disabled.ID, disabled.URLs[0].RuntimeURL())
	_, err = store.CreateConfig(ctx, &model.Config{
		Name: "codex-responses-denied", Enabled: true,
		ProtocolTransformMode: model.ProtocolTransformModeLocal,
		URLs:                  model.ChannelURLs{{URL: "https://example.com", Protocols: []string{"anthropic"}}},
		ModelEntries:          []model.ModelEntry{{Model: "gpt-unroutable"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	server.authService = newTestAuthService(t)
	tokenHash := model.HashToken("codex-responses-model-token")
	server.authService.authTokensMux.Lock()
	server.authService.authTokenChannels[tokenHash] = mustChannelRestriction(t, model.ChannelRestrictionModeAllow, compatible.ID, incompatible.ID, disabled.ID)
	server.authService.authTokensMux.Unlock()

	req := newRequest(http.MethodGet, "/v1/models?client_version=0.155.0", nil)
	req.Header.Set("User-Agent", "codex-cli/0.155.0")
	client, response := newTestContext(t, req)
	client.Set("token_hash", tokenHash)
	server.handleListOpenAIModels(client)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d, body=%s", response.Code, response.Body.String())
	}
	var payload struct {
		Models []struct {
			Slug string `json:"slug"`
		} `json:"models"`
	}
	mustUnmarshalJSON(t, response.Body.Bytes(), &payload)
	slugs := make([]string, 0, len(payload.Models))
	for _, entry := range payload.Models {
		slugs = append(slugs, entry.Slug)
	}
	if want := []string{"claude-opus-5", "coding-alias", "gpt-5.5"}; !slices.Equal(slugs, want) {
		t.Fatalf("Codex Responses models = %v, want %v", slugs, want)
	}
}

/**
 * @brief 验证 OpenAI 和 Gemini 模型列表的响应与模型可见性。
 * @param t 测试上下文。
 */
func TestProxyGemini_ListModelsHandlers(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.concurrencySem = make(chan struct{}, 1)

	ctx := context.Background()

	createModelConfig := func(t testing.TB, name, _ string, _ []string, priority int, modelName string) {
		t.Helper()
		_, err := store.CreateConfig(ctx, &model.Config{
			Name:     name,
			URLs:     model.ChannelURLs{{URL: "https://example.com"}},
			Priority: priority,
			Enabled:  true,
			ModelEntries: []model.ModelEntry{
				{Model: modelName},
			},
		})
		if err != nil {
			t.Fatalf("CreateConfig %s failed: %v", name, err)
		}
	}

	assertOpenAIModelListed := func(t testing.TB, req *http.Request, wantID, failurePrefix string) {
		t.Helper()
		c, w := newTestContext(t, req)

		server.handleListOpenAIModels(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		var resp struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		for _, item := range resp.Data {
			if item.ID == wantID {
				return
			}
		}
		t.Fatalf("%s, got %+v", failurePrefix, resp.Data)
	}

	assertGeminiModelListed := func(t testing.TB, wantName, failurePrefix string) {
		t.Helper()
		c, w := newTestContext(t, newRequest(http.MethodGet, "/v1beta/models", nil))

		server.handleListGeminiModels(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		var resp struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		for _, item := range resp.Models {
			if item.Name == wantName {
				return
			}
		}
		t.Fatalf("%s, got %+v", failurePrefix, resp.Models)
	}

	_, err := store.CreateConfig(ctx, &model.Config{
		Name:     "g1",
		URLs:     model.ChannelURLs{{URL: "https://example.com"}},
		Priority: 1,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "gemini-2.5-flash-20250101"},
			{Model: "gemini-1.5-pro"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig gemini failed: %v", err)
	}
	_, err = store.CreateConfig(ctx, &model.Config{
		Name:     "o1",
		URLs:     model.ChannelURLs{{URL: "https://example.com"}},
		Priority: 1,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-4o"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig openai failed: %v", err)
	}

	t.Run("handleListGeminiModels", func(t *testing.T) {
		c, w := newTestContext(t, newRequest(http.MethodGet, "/v1beta/models", nil))

		server.HandleProxyRequest(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		var resp struct {
			Models []struct {
				Name        string `json:"name"`
				DisplayName string `json:"displayName"`
			} `json:"models"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		if len(resp.Models) != 3 {
			t.Fatalf("models len=%d, want all 3 enabled models", len(resp.Models))
		}
		seen := make(map[string]bool, len(resp.Models))
		for _, m := range resp.Models {
			if m.Name == "" || m.DisplayName == "" {
				t.Fatalf("bad model entry: %+v", m)
			}
			if m.Name[:7] != "models/" {
				t.Fatalf("expected gemini name prefix models/, got %q", m.Name)
			}
			seen[m.Name] = true
		}
		for _, want := range []string{"models/gemini-1.5-pro", "models/gemini-2.5-flash-20250101", "models/gpt-4o"} {
			if !seen[want] {
				t.Fatalf("missing model %q: %+v", want, resp.Models)
			}
		}
	})

	t.Run("handleListOpenAIModels", func(t *testing.T) {
		c, w := newTestContext(t, newRequest(http.MethodGet, "/v1/models", nil))

		server.HandleProxyRequest(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		var resp struct {
			Object string `json:"object"`
			Data   []struct {
				ID     string `json:"id"`
				Object string `json:"object"`
			} `json:"data"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		if resp.Object != "list" || len(resp.Data) != 3 {
			t.Fatalf("unexpected resp: %+v", resp)
		}
		seen := make(map[string]bool, len(resp.Data))
		for _, item := range resp.Data {
			seen[item.ID] = true
		}
		for _, want := range []string{"gemini-1.5-pro", "gemini-2.5-flash-20250101", "gpt-4o"} {
			if !seen[want] {
				t.Fatalf("missing model %q: %+v", want, resp)
			}
		}
	})

	t.Run("handleListOpenAIModels filters by token allowed models", func(t *testing.T) {
		server.authService = newTestAuthService(t)
		tokenHash := model.HashToken("restricted-openai-token")
		server.authService.authTokensMux.Lock()
		server.authService.authTokenModels[tokenHash] = mustModelRestriction(t, model.ModelRestrictionModeAllow, "gpt-4o")
		server.authService.authTokensMux.Unlock()

		_, err := store.CreateConfig(ctx, &model.Config{
			Name:     "o2",
			URLs:     model.ChannelURLs{{URL: "https://example.com"}},
			Priority: 2,
			Enabled:  true,
			ModelEntries: []model.ModelEntry{
				{Model: "gpt-5"},
			},
		})
		if err != nil {
			t.Fatalf("CreateConfig openai extra failed: %v", err)
		}

		c, w := newTestContext(t, newRequest(http.MethodGet, "/v1/models", nil))
		c.Set("token_hash", tokenHash)

		server.handleListOpenAIModels(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		var resp struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		if len(resp.Data) != 1 || resp.Data[0].ID != "gpt-4o" {
			t.Fatalf("unexpected filtered resp: %+v", resp)
		}
	})

	t.Run("handleListOpenAIModels hides models only provided by denied channels", func(t *testing.T) {
		server.authService = newTestAuthService(t)

		_, err := store.CreateConfig(ctx, &model.Config{
			Name:     "allowed-model-list-channel",
			URLs:     model.ChannelURLs{{URL: "https://example.com"}},
			Priority: 3,
			Enabled:  true,
			ModelEntries: []model.ModelEntry{
				{Model: "gpt-allowed-channel"},
			},
		})
		if err != nil {
			t.Fatalf("CreateConfig allowed channel failed: %v", err)
		}
		denied, err := store.CreateConfig(ctx, &model.Config{
			Name:     "disallowed-model-list-channel",
			URLs:     model.ChannelURLs{{URL: "https://example.com"}},
			Priority: 4,
			Enabled:  true,
			ModelEntries: []model.ModelEntry{
				{Model: "gpt-disallowed-channel"},
			},
		})
		if err != nil {
			t.Fatalf("CreateConfig disallowed channel failed: %v", err)
		}

		tokenHash := model.HashToken("channel-restricted-openai-token")
		server.authService.authTokensMux.Lock()
		server.authService.authTokenChannels[tokenHash] = mustChannelRestriction(t, model.ChannelRestrictionModeDeny, denied.ID)
		server.authService.authTokensMux.Unlock()

		c, w := newTestContext(t, newRequest(http.MethodGet, "/v1/models", nil))
		c.Set("token_hash", tokenHash)

		server.handleListOpenAIModels(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		var resp struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		visible := make(map[string]bool, len(resp.Data))
		for _, item := range resp.Data {
			visible[item.ID] = true
		}
		if visible["gpt-disallowed-channel"] {
			t.Fatalf("model provided only by denied channel is visible: %+v", resp)
		}
		if !visible["gpt-allowed-channel"] {
			t.Fatalf("model provided by allowed channel is missing: %+v", resp)
		}
	})

	t.Run("handleListOpenAIModels includes transformed gemini channel", func(t *testing.T) {
		createModelConfig(t, "g2-oai", "gemini", []string{"openai"}, 3, "gemini-2.5-pro")
		assertOpenAIModelListed(t, newRequest(http.MethodGet, "/v1/models", nil), "gemini-2.5-pro", "expected transformed gemini model in openai model list")
	})

	t.Run("handleListOpenAIModels returns codex view for openai upstream with codex transform", func(t *testing.T) {
		_, err := store.CreateConfig(ctx, &model.Config{
			Name:     "o2-codex",
			URLs:     model.ChannelURLs{{URL: "https://example.com"}},
			Priority: 3,
			Enabled:  true,
			ModelEntries: []model.ModelEntry{
				{Model: "gpt-5-codex"},
			},
		})
		if err != nil {
			t.Fatalf("CreateConfig openai->codex failed: %v", err)
		}

		req := newRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("User-Agent", "codex-cli/1.0")
		c, w := newTestContext(t, req)

		server.handleListOpenAIModels(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		var resp struct {
			Data []struct {
				ID                string `json:"id"`
				MultiAgentVersion string `json:"multi_agent_version"`
			} `json:"data"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		found := false
		for _, item := range resp.Data {
			if item.ID == "gpt-5-codex" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected codex-exposed openai model in list, got %+v", resp.Data)
		}
		for _, item := range resp.Data {
			if item.ID == "gpt-5-codex" && item.MultiAgentVersion != "v2" {
				t.Fatalf("multi_agent_version = %q, want v2", item.MultiAgentVersion)
			}
		}
	})

	t.Run("handleListOpenAIModels returns openai view for codex upstream with openai transform", func(t *testing.T) {
		createModelConfig(t, "c2-openai", "codex", []string{"openai"}, 3, "gpt-4o")
		assertOpenAIModelListed(t, newRequest(http.MethodGet, "/v1/models", nil), "gpt-4o", "expected openai-exposed codex model in list")
	})

	t.Run("handleListGeminiModels exposes openai channels that declare gemini transform", func(t *testing.T) {
		createModelConfig(t, "o2-gemini", "openai", []string{"gemini"}, 4, "gpt-4.1")
		assertGeminiModelListed(t, "models/gpt-4.1", "expected transformed openai gemini model in list")
	})

	t.Run("handleListOpenAIModels returns anthropic style for anthropic view", func(t *testing.T) {
		_, err := store.CreateConfig(ctx, &model.Config{
			Name:     "g3-anthropic",
			URLs:     model.ChannelURLs{{URL: "https://example.com"}},
			Priority: 5,
			Enabled:  true,
			ModelEntries: []model.ModelEntry{
				{Model: "claude-3-5-sonnet"},
			},
		})
		if err != nil {
			t.Fatalf("CreateConfig transformed anthropic failed: %v", err)
		}

		req := newRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("anthropic-version", "2023-06-01")
		c, w := newTestContext(t, req)

		server.handleListOpenAIModels(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		var resp struct {
			Data []struct {
				ID          string `json:"id"`
				DisplayName string `json:"display_name"`
				Type        string `json:"type"`
				CreatedAt   string `json:"created_at"`
			} `json:"data"`
			HasMore bool   `json:"has_more"`
			FirstID string `json:"first_id"`
			LastID  string `json:"last_id"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		if resp.HasMore {
			t.Fatalf("expected has_more=false, got true")
		}
		if len(resp.Data) == 0 {
			t.Fatalf("expected anthropic models, got empty response")
		}
		found := false
		for _, item := range resp.Data {
			if item.ID == "claude-3-5-sonnet" {
				found = true
				if item.Type != "model" {
					t.Fatalf("expected anthropic type=model, got %q", item.Type)
				}
				if item.DisplayName == "" || item.CreatedAt == "" {
					t.Fatalf("expected anthropic display_name/created_at, got %+v", item)
				}
				break
			}
		}
		if !found {
			t.Fatalf("expected transformed anthropic model in anthropic view, got %+v", resp.Data)
		}
		if resp.FirstID == "" || resp.LastID == "" {
			t.Fatalf("expected anthropic pagination ids, got first=%q last=%q", resp.FirstID, resp.LastID)
		}
	})

	t.Run("handleListOpenAIModels keeps openai shape for codex view", func(t *testing.T) {
		_, err := store.CreateConfig(ctx, &model.Config{
			Name:     "c1",
			URLs:     model.ChannelURLs{{URL: "https://example.com"}},
			Priority: 6,
			Enabled:  true,
			ModelEntries: []model.ModelEntry{
				{Model: "gpt-5-codex"},
			},
		})
		if err != nil {
			t.Fatalf("CreateConfig codex failed: %v", err)
		}

		req := newRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("User-Agent", "codex-cli/1.0")
		c, w := newTestContext(t, req)

		server.handleListOpenAIModels(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		var resp struct {
			Object string `json:"object"`
			Data   []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		if resp.Object != "list" {
			t.Fatalf("expected openai-style list object for codex view, got %+v", resp)
		}
		found := false
		for _, item := range resp.Data {
			if item.ID == "gpt-5-codex" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected codex model in openai-shaped view, got %+v", resp.Data)
		}
	})

	t.Run("handleListGeminiModels filters by token allowed models", func(t *testing.T) {
		server.authService = newTestAuthService(t)
		tokenHash := model.HashToken("restricted-gemini-token")
		server.authService.authTokensMux.Lock()
		server.authService.authTokenModels[tokenHash] = mustModelRestriction(t, model.ModelRestrictionModeAllow, "gemini-1.5-pro")
		server.authService.authTokensMux.Unlock()

		c, w := newTestContext(t, newRequest(http.MethodGet, "/v1beta/models", nil))
		c.Set("token_hash", tokenHash)

		server.handleListGeminiModels(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		var resp struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		if len(resp.Models) != 1 || resp.Models[0].Name != "models/gemini-1.5-pro" {
			t.Fatalf("unexpected filtered resp: %+v", resp)
		}
	})
}

/**
 * @brief Gemini 模型列表按静态能力返回限制，新型号只声明当前执行支持的单段输出。
 * @param t 测试上下文。
 */
func TestProxyGemini_ListModelsTokenLimits(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	// gemini-2.5-pro 在目录里用 inputTokenLimit/outputTokenLimit，claude-sonnet-4-6
	// 用 context_length/max_completion_tokens，两种来源都必须映射成 Gemini 字段。
	if _, err := store.CreateConfig(context.Background(), &model.Config{
		Name:     "limits",
		URLs:     model.ChannelURLs{{URL: "https://example.com"}},
		Priority: 1,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "gemini-2.5-pro"},
			{Model: "claude-sonnet-4-6"},
			{Model: "gemini-4-argon"},
			{Model: "gemini-4-carbon"},
			{Model: "gemini-4-hydrogen"},
			{Model: "gemini-4-neon"},
			{Model: "gemini-4-argon-high"},
			{Model: "gemini-4-carbon-high"},
			{Model: "gemini-4-hydrogen-xhigh"},
			{Model: "gemini-4-neon-xhigh"},
			{Model: "gemini-3.8-flash-tiered"},
			{Model: "local-unlisted-model"},
		},
	}); err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	c, w := newTestContext(t, newRequest(http.MethodGet, "/v1beta/models", nil))
	server.handleListGeminiModels(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	var resp struct {
		Models []map[string]json.RawMessage `json:"models"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
	byName := make(map[string]map[string]json.RawMessage, len(resp.Models))
	for _, entry := range resp.Models {
		var name string
		mustUnmarshalJSON(t, entry["name"], &name)
		byName[name] = entry
		var methods []string
		mustUnmarshalJSON(t, entry["supportedGenerationMethods"], &methods)
		if !slices.Contains(methods, "generateContent") {
			t.Fatalf("%s supportedGenerationMethods=%v, want generateContent", name, methods)
		}
	}

	for _, name := range []string{"models/gemini-2.5-pro", "models/claude-sonnet-4-6"} {
		entry, ok := byName[name]
		if !ok {
			t.Fatalf("missing %s in %s", name, w.Body.String())
		}
		for _, field := range []string{"inputTokenLimit", "outputTokenLimit"} {
			var limit int
			mustUnmarshalJSON(t, entry[field], &limit)
			if limit <= 0 {
				t.Fatalf("%s %s=%d, want positive catalog limit", name, field, limit)
			}
		}
	}
	for _, model := range []struct {
		name       string
		inputLimit int
	}{
		{"gemini-4-argon", 1048576},
		{"gemini-4-carbon", 1048576},
		{"gemini-4-hydrogen", 1048576},
		{"gemini-4-neon", 1048576},
		{"gemini-4-argon-high", 1048576},
		{"gemini-4-carbon-high", 1048576},
		{"gemini-4-hydrogen-xhigh", 1048576},
		{"gemini-4-neon-xhigh", 524288},
		{"gemini-3.8-flash-tiered", 1048576},
	} {
		entry := byName["models/"+model.name]
		for field, want := range map[string]int{"inputTokenLimit": model.inputLimit, "outputTokenLimit": 65536} {
			var limit int
			mustUnmarshalJSON(t, entry[field], &limit)
			if limit != want {
				t.Fatalf("%s %s=%d, want %d", model.name, field, limit, want)
			}
		}
	}
	unlisted, ok := byName["models/local-unlisted-model"]
	if !ok {
		t.Fatalf("missing unlisted model in %s", w.Body.String())
	}
	for _, field := range []string{"inputTokenLimit", "outputTokenLimit"} {
		if _, present := unlisted[field]; present {
			t.Fatalf("unlisted model exposes %s without a catalog limit: %s", field, w.Body.String())
		}
	}
}

/**
 * @brief 验证 Codex 和 Gemini 根据令牌可用的 Cursor 目标返回窗口和 Codex 思考档位。
 * @param t 测试上下文。
 */
func TestProxyGemini_CursorCatalogContextWindows(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	t.Cleanup(cleanup)
	server.authService = newTestAuthService(t)
	const (
		variant    = "claude-haiku-5-5@300k"
		alias      = "cursor-haiku-alias"
		unknown    = "cursor-manual@900k"
		override   = "cursor-rule-target"
		credential = `{"type":"cursor","access_token":"access-session","api_key":"cursor-key",
			"default_efforts":{"claude-haiku-5-5@300k":"high"},
			"context_windows":{"CLAUDE-HAIKU-5-5@300K":300000,"claude-haiku-5-5@1m":1000000},
			"effort_levels":{"Claude-Haiku-5-5@300k":["none","minimal","low","high"],"claude-haiku-5-5@1m":["medium","max"]}}`
		otherAccount = `{"type":"cursor","access_token":"other-session","api_key":"other-key",
			"context_windows":{"claude-haiku-5-5@500k":500000},"effort_levels":{"claude-haiku-5-5@500k":["high","max"]}}`
	)
	createChannel := func(config *model.Config) int64 {
		t.Helper()
		saved, err := store.CreateConfig(t.Context(), config)
		if err != nil {
			t.Fatalf("create channel %s: %v", config.Name, err)
		}
		return saved.ID
	}
	primary := newCursorOAuthChannel("cursor primary", credential, []string{variant, unknown})
	primary.ModelEntries = append(primary.ModelEntries,
		model.ModelEntry{Model: alias, RedirectModel: variant},
		model.ModelEntry{Model: alias, RedirectModel: "claude-haiku-5-5@1m", Disabled: true},
		model.ModelEntry{Model: "cursor-disabled", RedirectModel: variant, Disabled: true},
	)
	primaryID := createChannel(primary)
	other := newCursorOAuthChannel("cursor other account", otherAccount, []string{variant})
	other.ModelEntries[0].RedirectModel = "claude-haiku-5-5@500k"
	otherID := createChannel(other)
	withRule := newCursorOAuthChannel("cursor override", credential, []string{override})
	withRule.ModelEntries[0].RedirectModel = variant
	withRule.CustomRequestRules = &model.CustomRequestRules{Body: []model.CustomBodyRule{
		{Action: model.RuleActionOverride, Path: "model", Value: json.RawMessage(`"claude-haiku-5-5@1m"`)},
	}}
	withRuleID := createChannel(withRule)
	ordinaryID := createChannel(&model.Config{
		Name: "ordinary", Enabled: true, URLs: model.ChannelURLs{{URL: "https://example.com", Protocols: []string{"openai"}}},
		ModelEntries: []model.ModelEntry{
			{Model: variant, RedirectModel: "gpt-5.6-sol"},
			{Model: "new-model"},
			{Model: "limited-alias", RedirectModel: "gpt-5.5"},
			{Model: "mixed-alias", RedirectModel: "gpt-5.5"},
			{Model: "mixed-alias", RedirectModel: "new-model"},
		},
	})

	type metadata struct {
		codex, gemini int
		defaultLevel  string
		levels        []string
	}
	primaryMetadata := metadata{300000, 300000, "high", []string{"none", "minimal", "low", "high"}}
	unknownMetadata := metadata{200000, 0, "medium", []string{"low", "medium", "high", "xhigh", "max"}}
	var cursorETag string
	for _, tc := range []struct {
		name       string
		mode       string
		channelIDs []int64
		want       map[string]metadata
	}{
		{"cursor only", model.ChannelRestrictionModeDeny, []int64{otherID, withRuleID, ordinaryID}, map[string]metadata{
			variant: primaryMetadata, alias: primaryMetadata, unknown: unknownMetadata,
		}},
		{"ordinary only", model.ChannelRestrictionModeAllow, []int64{ordinaryID}, map[string]metadata{
			variant: unknownMetadata, "new-model": unknownMetadata,
			"limited-alias": {200000, 0, "medium", []string{"low", "medium", "high", "xhigh"}},
			"mixed-alias":   {200000, 0, "none", []string{"none"}},
		}},
		{"mixed providers", model.ChannelRestrictionModeAllow, []int64{primaryID, ordinaryID}, map[string]metadata{
			variant: {200000, 0, "low", []string{"low", "high"}}, alias: primaryMetadata, unknown: unknownMetadata,
			"new-model":     unknownMetadata,
			"limited-alias": {200000, 0, "medium", []string{"low", "medium", "high", "xhigh"}},
			"mixed-alias":   {200000, 0, "none", []string{"none"}},
		}},
		{"different cursor accounts", model.ChannelRestrictionModeAllow, []int64{primaryID, otherID}, map[string]metadata{
			variant: {200000, 0, "high", []string{"high"}}, alias: primaryMetadata, unknown: unknownMetadata,
		}},
		{"request body override", model.ChannelRestrictionModeAllow, []int64{withRuleID}, map[string]metadata{
			override: {1000000, 300000, "medium", []string{"medium", "max"}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tokenHash := model.HashToken(tc.name)
			restriction := mustChannelRestriction(t, tc.mode, tc.channelIDs...)
			server.authService.authTokensMux.Lock()
			server.authService.authTokenChannels[tokenHash] = restriction
			server.authService.authTokensMux.Unlock()

			requestCodex := func(etag string) *httptest.ResponseRecorder {
				req := newRequest(http.MethodGet, "/v1/models?client_version=0.155.0", nil)
				req.Header.Set("User-Agent", "codex-cli/0.155.0")
				req.Header.Set("If-None-Match", etag)
				client, response := newTestContext(t, req)
				client.Set("token_hash", tokenHash)
				server.handleListOpenAIModels(client)
				return response
			}
			codex := requestCodex("")
			if codex.Code != http.StatusOK {
				t.Fatalf("Codex status=%d, body=%s", codex.Code, codex.Body.String())
			}
			var manifest struct {
				Models []struct {
					Slug          string   `json:"slug"`
					ContextWindow int      `json:"context_window"`
					DefaultLevel  string   `json:"default_reasoning_level"`
					Modalities    []string `json:"input_modalities"`
					Levels        []struct {
						Effort string `json:"effort"`
					} `json:"supported_reasoning_levels"`
				} `json:"models"`
			}
			mustUnmarshalJSON(t, codex.Body.Bytes(), &manifest)
			if len(manifest.Models) != len(tc.want) {
				t.Fatalf("unexpected Codex manifest: %s", codex.Body.String())
			}
			for _, entry := range manifest.Models {
				want, ok := tc.want[entry.Slug]
				if entry.Slug == alias && !slices.Contains(entry.Modalities, "image") {
					t.Errorf("Cursor alias %s modalities = %v, want image", alias, entry.Modalities)
				}
				if !ok || entry.ContextWindow != want.codex {
					t.Errorf("Codex model %q: context_window=%d, expected %d (listed=%t)", entry.Slug, entry.ContextWindow, want.codex, ok)
				}
				var levels []string
				for _, level := range entry.Levels {
					levels = append(levels, level.Effort)
				}
				if !slices.Equal(levels, want.levels) || entry.DefaultLevel != want.defaultLevel {
					t.Errorf("Codex model %q: levels=%v, default=%q; expected %v, %q", entry.Slug, levels, entry.DefaultLevel, want.levels, want.defaultLevel)
				}
			}
			if tc.name == "cursor only" {
				cursorETag = codex.Header().Get("ETag")
				if cursorETag == "" {
					t.Fatal("missing Cursor catalog ETag")
				}
				if cached := requestCodex(cursorETag); cached.Code != http.StatusNotModified || cached.Body.Len() != 0 {
					t.Fatalf("unchanged Cursor catalog: status=%d, body=%s", cached.Code, cached.Body.String())
				}
			}
			if tc.name == "mixed providers" {
				changed := requestCodex(cursorETag)
				if changed.Code != http.StatusOK || changed.Header().Get("ETag") == cursorETag {
					t.Fatalf("same visible slugs with different windows reused Cursor ETag: status=%d", changed.Code)
				}
			}

			client, gemini := newTestContext(t, newRequest(http.MethodGet, "/v1beta/models", nil))
			client.Set("token_hash", tokenHash)
			server.handleListGeminiModels(client)
			if gemini.Code != http.StatusOK {
				t.Fatalf("Gemini status=%d, body=%s", gemini.Code, gemini.Body.String())
			}
			var catalog struct {
				Models []struct {
					Name             string          `json:"name"`
					InputTokenLimit  json.RawMessage `json:"inputTokenLimit"`
					OutputTokenLimit json.RawMessage `json:"outputTokenLimit"`
				} `json:"models"`
			}
			mustUnmarshalJSON(t, gemini.Body.Bytes(), &catalog)
			if len(catalog.Models) != len(tc.want) {
				t.Fatalf("unexpected Gemini catalog: %s", gemini.Body.String())
			}
			for _, entry := range catalog.Models {
				id, prefixed := strings.CutPrefix(entry.Name, "models/")
				want, ok := tc.want[id]
				if !prefixed || !ok {
					t.Errorf("unexpected Gemini model %q", entry.Name)
				}
				if entry.OutputTokenLimit != nil {
					t.Errorf("Gemini model %q: unexpected outputTokenLimit=%s", entry.Name, entry.OutputTokenLimit)
				}
				if want.gemini == 0 {
					if entry.InputTokenLimit != nil {
						t.Errorf("Gemini model %q: unexpected inputTokenLimit=%s", entry.Name, entry.InputTokenLimit)
					}
					continue
				}
				var input int
				mustUnmarshalJSON(t, entry.InputTokenLimit, &input)
				if input != want.gemini {
					t.Errorf("Gemini model %q: inputTokenLimit=%d, want %d", entry.Name, input, want.gemini)
				}
			}
		})
	}
}
