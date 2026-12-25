package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/cooldown"
	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	"ccLoad/internal/storage"
	sqlstore "ccLoad/internal/storage/sql"

	"github.com/gin-gonic/gin"
)

type failAPIKeyAllowedModelsStore struct {
	storage.Store
}

func (s *failAPIKeyAllowedModelsStore) UpdateChannelIfEditVersion(context.Context, int64, *model.Config, []*model.APIKey, bool, string, func(string) (string, error)) (*model.Config, error) {
	return nil, errors.New("forced API key model scope update failure")
}

// setupAdminTestServer 创建测试服务器
func setupAdminTestServer(t *testing.T) (*Server, storage.Store, func()) {
	t.Helper()

	store, err := storage.CreateSQLiteStore(":memory:")
	if err != nil {
		t.Fatalf("创建测试数据库失败: %v", err)
	}

	statsCache := NewStatsCache(store)
	server := newTestServer(&Server{
		store:             store,
		statsCache:        statsCache,
		client:            newTestHTTPClient(),
		antigravityClient: newTestHTTPClient(),
	})

	cleanup := func() {
		statsCache.Close() // 关闭后台清理 goroutine
		_ = store.Close()
	}

	return server, store, cleanup
}

/**
 * @brief 验证模型摘要不影响尾部模型筛选、默认列表和重定向配置。
 * @param t 测试上下文。
 */
func TestChannelListModelPreview(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	cfg := &model.Config{Name: "router", URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true}
	for i := range 2000 {
		cfg.ModelEntries = append(cfg.ModelEntries, model.ModelEntry{Model: fmt.Sprintf("provider/chat-model-%04d", i)})
	}
	cfg.ModelEntries = append(cfg.ModelEntries, model.ModelEntry{Model: cfg.ModelEntries[0].Model, RedirectModel: "other"})
	if _, err := store.CreateConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	list := func(query string) (ChannelWithCooldown, int) {
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels?limit=20&model=provider/chat-model-1999"+query, nil))
		server.HandleChannels(c)
		var resp struct {
			Data []ChannelWithCooldown `json:"data"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		if w.Code != http.StatusOK || len(resp.Data) != 1 {
			t.Fatalf("status=%d rows=%d", w.Code, len(resp.Data))
		}
		return resp.Data[0], w.Body.Len()
	}
	preview, small := list("&models=preview")
	full, large := list("")
	t.Logf("list bytes: full=%d preview=%d", large, small)
	if len(preview.ModelEntries) != 0 || preview.ModelCount != 2000 || len(preview.ModelPreview) != 12 || preview.ModelPreview[11] != "provider/chat-model-0011" || small >= large/10 {
		t.Fatalf("invalid preview: count=%d names=%v", preview.ModelCount, preview.ModelPreview)
	}
	if len(full.ModelEntries) != 2001 || !slices.ContainsFunc(full.ModelEntries, func(entry model.ModelEntry) bool { return entry.RedirectModel == "other" }) || full.ModelCount != 0 {
		t.Fatal("default response lost model configuration")
	}
	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/1?models=names", nil))
	server.handleGetChannel(c, full.ID)
	var detail struct {
		Data []string `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &detail)
	if len(detail.Data) != 2000 || !slices.Equal(detail.Data[:12], preview.ModelPreview) || detail.Data[1999] != "provider/chat-model-1999" {
		t.Fatal("name list differs from preview or lost tail")
	}
}

// TestHandleListChannels 测试列表查询
func TestHandleListChannels(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// 创建测试数据
	for i := 1; i <= 3; i++ {
		cfg := &model.Config{
			Name:     "Test-Channel-" + string(rune('A'-1+i)),
			URLs:     model.ChannelURLs{{URL: "https://api.example.com"}},
			Priority: i * 10,
			ModelEntries: []model.ModelEntry{
				{Model: "model-1", RedirectModel: ""},
				{Model: "model-2", RedirectModel: ""},
			},
			Enabled: true,
		}
		_, err := store.CreateConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("创建测试渠道失败: %v", err)
		}
	}

	// 模拟请求
	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))

	// 调用处理函数
	server.HandleChannels(c)

	// 验证响应
	if w.Code != http.StatusOK {
		t.Errorf("期望状态码200，实际%d", w.Code)
	}

	var resp struct {
		Success bool            `json:"success"`
		Data    []*model.Config `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &resp)

	if !resp.Success {
		t.Error("期望success=true")
	}

	if len(resp.Data) != 3 {
		t.Errorf("期望3个渠道，实际%d个", len(resp.Data))
	}

	// 验证按优先级降序排序
	if len(resp.Data) >= 2 {
		if resp.Data[0].Priority < resp.Data[1].Priority {
			t.Error("渠道应该按优先级降序排序")
		}
	}
}

func TestHandleListChannelsIncludesActiveModelCooldowns(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	created, err := store.CreateConfig(ctx, &model.Config{
		Name:         "model-cooldown-list",
		URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority:     100,
		ModelEntries: []model.ModelEntry{{Model: "external-model", RedirectModel: "upstream-model"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	until := time.Now().Add(10 * time.Minute).Truncate(time.Second)
	if err := store.SetModelCooldown(ctx, created.ID, "upstream-model", until); err != nil {
		t.Fatalf("设置模型冷却失败: %v", err)
	}

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
	server.handleListChannels(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	var resp struct {
		Success bool `json:"success"`
		Data    []struct {
			ID             int64               `json:"id"`
			ModelCooldowns []ModelCooldownInfo `json:"model_cooldowns"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if !resp.Success || len(resp.Data) != 1 {
		t.Fatalf("unexpected response: %s", w.Body.String())
	}
	if resp.Data[0].ID != created.ID {
		t.Fatalf("id=%d, want %d", resp.Data[0].ID, created.ID)
	}
	if len(resp.Data[0].ModelCooldowns) != 1 {
		t.Fatalf("model_cooldowns=%v, want one active cooldown", resp.Data[0].ModelCooldowns)
	}
	got := resp.Data[0].ModelCooldowns[0]
	if got.Model != "upstream-model" {
		t.Fatalf("model=%q, want upstream-model", got.Model)
	}
	if got.CooldownUntil == nil || !got.CooldownUntil.Equal(until) {
		t.Fatalf("cooldown_until=%v, want %v", got.CooldownUntil, until)
	}
	if got.CooldownRemainingMS <= 0 {
		t.Fatalf("cooldown_remaining_ms=%d, want > 0", got.CooldownRemainingMS)
	}
}

/**
 * @brief 验证 Antigravity 标准额度按上游模型展示，并参与管理端冷却筛选。
 * @param t 测试上下文。
 */
func TestAdminChannelsAntigravityStandardQuota(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	const opus = "claude-opus-4-6-thinking"
	const opusAlias = "claude-opus-5-5"
	const sonnet = "claude-sonnet-4-6"
	const expired = "claude-expired"
	now := time.Now().UTC().Truncate(time.Second)
	opusReset := now.Add(time.Hour)
	sonnetReset := now.Add(3 * time.Hour)
	createChannel := func(name, alias string, quota map[string]time.Time) *model.Config {
		t.Helper()
		credential := &antigravityauth.Credential{
			Type: antigravityauth.ChannelType, AccessToken: "test-access", RefreshToken: "test-refresh",
			Expired: now.Add(time.Hour).Format(time.RFC3339), StandardQuota: quota,
		}
		raw, err := credential.JSON()
		if err != nil {
			t.Fatal(err)
		}
		created, err := store.CreateConfig(t.Context(), &model.Config{
			Name: name, URLs: model.ChannelURLs{{URL: "https://api.example.com"}},
			ModelEntries: []model.ModelEntry{
				{Model: opus, RedirectModel: opus},
				{Model: alias, RedirectModel: opus},
				{Model: sonnet},
				{Model: expired},
			},
			AuthType: model.AuthTypeAntigravityOAuth, OAuthCredential: raw, Enabled: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return created
	}
	channel := createChannel("standard-quota", opusAlias, map[string]time.Time{
		opus: opusReset, sonnet: now.Add(2 * time.Hour), expired: now.Add(-time.Hour),
	})
	createChannel("expired-quota", "expired-alias", map[string]time.Time{expired: now.Add(-time.Hour)})

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels?status=cooldown&limit=20", nil))
	server.HandleChannels(c)
	if w.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", w.Code, w.Body.String())
	}
	list := mustParseAPIResponse[[]ChannelWithCooldown](t, w.Body.Bytes())
	if list.Count != 1 || len(list.Data) != 1 || list.Data[0].ID != channel.ID {
		t.Fatalf("cooldown list = %s, want only channel %d", w.Body.String(), channel.ID)
	}
	if got := list.Data[0].ModelCooldowns; len(got) != 2 || got[0].Model != opus ||
		got[0].CooldownUntil == nil || !got[0].CooldownUntil.Equal(opusReset) || got[0].CooldownRemainingMS <= 0 {
		t.Fatalf("model cooldowns = %+v, want active upstream models with %s reset at %v", got, opus, opusReset)
	}

	c, w = newTestContext(t, newRequest(http.MethodGet, "/admin/channels/filter-options?status=cooldown", nil))
	server.HandleChannelsFilterOptions(c)
	if w.Code != http.StatusOK {
		t.Fatalf("options status=%d body=%s", w.Code, w.Body.String())
	}
	options := mustParseAPIResponse[channelFilterOptionsResponse](t, w.Body.Bytes()).Data
	if !slices.Equal(options.ChannelNames, []string{channel.Name}) || !slices.Contains(options.Models, opusAlias) {
		t.Fatalf("cooldown filter options = %+v, want only channel %q with its public model", options, channel.Name)
	}

	if err := store.SetModelCooldown(t.Context(), channel.ID, opus, now.Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.SetModelCooldown(t.Context(), channel.ID, sonnet, sonnetReset); err != nil {
		t.Fatal(err)
	}
	assertMergedCooldowns := func(got []ModelCooldownInfo) {
		t.Helper()
		if len(got) != 2 || got[0].Model != opus || got[0].CooldownUntil == nil || !got[0].CooldownUntil.Equal(opusReset) ||
			got[1].Model != sonnet || got[1].CooldownUntil == nil || !got[1].CooldownUntil.Equal(sonnetReset) {
			t.Fatalf("model cooldowns = %+v, want %s at %v and %s at %v", got, opus, opusReset, sonnet, sonnetReset)
		}
	}
	detailPath := fmt.Sprintf("/admin/channels/%d", channel.ID)
	params := gin.Params{{Key: "id", Value: strconv.FormatInt(channel.ID, 10)}}
	c, w = newTestContext(t, newRequest(http.MethodGet, detailPath, nil))
	c.Params = params
	server.HandleChannelByID(c)
	if w.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", w.Code, w.Body.String())
	}
	detail := mustParseAPIResponse[ChannelWithCooldown](t, w.Body.Bytes()).Data
	assertMergedCooldowns(detail.ModelCooldowns)

	c, w = newTestContext(t, newRequest(http.MethodGet, detailPath+"/editor", nil))
	c.Params = params
	server.HandleChannelEditor(c)
	if w.Code != http.StatusOK {
		t.Fatalf("editor status=%d body=%s", w.Code, w.Body.String())
	}
	editor := mustParseAPIResponse[channelEditorData](t, w.Body.Bytes()).Data.Channel
	assertMergedCooldowns(editor.ModelCooldowns)
	for _, name := range []string{opus, opusAlias} {
		if !slices.ContainsFunc(editor.ModelEntries, func(entry model.ModelEntry) bool {
			return entry.Model == name && entry.RedirectModel == opus
		}) {
			t.Fatalf("editor models = %+v, want %s redirecting to %s", editor.ModelEntries, name, opus)
		}
	}
}

/**
 * @brief 验证渠道列表和详情显示 Accio 账号窗口或更晚的独立渠道冷却。
 * @param t 测试上下文。
 */
func TestAdminChannelsAccioQuotaWindow(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	ctx := t.Context()
	const name = "accio-model"
	credential := accioTestCredential(t, "global", "access")
	channel, err := store.CreateConfig(ctx, &model.Config{
		Name: "accio-account", AuthType: model.AuthTypeAccioOAuth, OAuthCredential: credential, Enabled: true,
		URLs: model.ChannelURLs{{URL: "https://api.example.com"}}, ModelEntries: []model.ModelEntry{{Model: name}},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	provisional, probe, err := store.BeginAccioQuotaCooldown(ctx, channel.ID, credential, name, now)
	if err != nil || !probe {
		t.Fatalf("begin=(%v, %v, %v)", provisional, probe, err)
	}
	resetAt := now.Add(time.Hour)
	if confirmed, err := store.ConfirmAccioQuotaWindow(ctx, channel.ID, credential, name, provisional, resetAt); err != nil || !confirmed {
		t.Fatalf("confirm=(%v, %v)", confirmed, err)
	}
	if _, err := store.ResetChannelCooldown(ctx, channel.ID); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name string
		want time.Time
	}{
		{"only account window", resetAt},
		{"longer separate cooldown", resetAt.Add(time.Hour)},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			if scenario.want.After(resetAt) {
				if err := store.SetChannelCooldown(ctx, channel.ID, scenario.want); err != nil {
					t.Fatal(err)
				}
			}
			assertView := func(got ChannelWithCooldown) {
				t.Helper()
				if got.CooldownUntil == nil || !got.CooldownUntil.Equal(scenario.want) || got.CooldownRemainingMS <= 0 {
					t.Fatalf("channel cooldown=%v remaining=%d, want until %v", got.CooldownUntil, got.CooldownRemainingMS, scenario.want)
				}
				if len(got.ModelCooldowns) != 1 || got.ModelCooldowns[0].Model != name ||
					got.ModelCooldowns[0].CooldownUntil == nil || !got.ModelCooldowns[0].CooldownUntil.Equal(resetAt) {
					t.Fatalf("model cooldowns=%+v, want only %s until %v", got.ModelCooldowns, name, resetAt)
				}
			}
			c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels?status=cooldown", nil))
			server.HandleChannels(c)
			if w.Code != http.StatusOK {
				t.Fatalf("list: status=%d body=%s", w.Code, w.Body.String())
			}
			list := mustParseAPIResponse[[]ChannelWithCooldown](t, w.Body.Bytes())
			if len(list.Data) != 1 || list.Data[0].ID != channel.ID {
				t.Fatalf("list=%s, want channel %d", w.Body.String(), channel.ID)
			}
			assertView(list.Data[0])

			c, w = newTestContext(t, newRequest(http.MethodGet, "/admin/channels/"+strconv.FormatInt(channel.ID, 10), nil))
			server.handleGetChannel(c, channel.ID)
			if w.Code != http.StatusOK {
				t.Fatalf("detail: status=%d body=%s", w.Code, w.Body.String())
			}
			assertView(mustParseAPIResponse[ChannelWithCooldown](t, w.Body.Bytes()).Data)
		})
	}
}

func TestHandleListChannelsIncludesProtocolProbeRetry(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	created, err := store.CreateConfig(context.Background(), &model.Config{
		Name:         "protocol-probe-retry-list",
		URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority:     100,
		ModelEntries: []model.ModelEntry{{Model: "model-1"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	server.protocolCapabilities.set(protocolCapabilityKey{
		channelID:      created.ID,
		baseURL:        "https://api.example.com",
		clientProtocol: protocol.OpenAI,
		requestFamily:  protocol.RequestFamilyChatCompletions,
	}, protocolUnsupported)

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
	server.handleListChannels(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	var resp struct {
		Success bool `json:"success"`
		Data    []struct {
			ID                            int64      `json:"id"`
			ProtocolProbeRetryCount       int        `json:"protocol_probe_retry_count"`
			ProtocolProbeRetryAt          *time.Time `json:"protocol_probe_retry_at"`
			ProtocolProbeRetryRemainingMS int64      `json:"protocol_probe_retry_remaining_ms"`
		} `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
	if !resp.Success || len(resp.Data) != 1 {
		t.Fatalf("unexpected response: %s", w.Body.String())
	}
	got := resp.Data[0]
	if got.ID != created.ID || got.ProtocolProbeRetryCount != 1 {
		t.Fatalf("protocol probe retry summary=%+v, want channel %d count 1", got, created.ID)
	}
	if got.ProtocolProbeRetryAt == nil || !got.ProtocolProbeRetryAt.After(time.Now()) {
		t.Fatalf("protocol_probe_retry_at=%v, want a future time", got.ProtocolProbeRetryAt)
	}
	if got.ProtocolProbeRetryRemainingMS <= 0 || got.ProtocolProbeRetryRemainingMS > unsupportedProtocolCapabilityTTL.Milliseconds() {
		t.Fatalf("protocol_probe_retry_remaining_ms=%d, want within (0, %d]", got.ProtocolProbeRetryRemainingMS, unsupportedProtocolCapabilityTTL.Milliseconds())
	}
}

func TestHandleListChannelsExactAndFuzzyFilters(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	fixtures := []struct {
		name  string
		model string
	}{
		{name: "gpt-5.4", model: "gpt-5.4"},
		{name: "gpt-5.4-mini", model: "gpt-5.4-mini"},
		{name: "claude", model: "claude-3-7-sonnet"},
	}

	for _, fixture := range fixtures {
		_, err := store.CreateConfig(ctx, &model.Config{
			Name:     fixture.name,
			URLs:     model.ChannelURLs{{URL: "https://api.example.com"}},
			Priority: 1,
			ModelEntries: []model.ModelEntry{
				{Model: fixture.model},
			},
			Enabled: true,
		})
		if err != nil {
			t.Fatalf("CreateConfig(%s) failed: %v", fixture.name, err)
		}
	}

	tests := []struct {
		name      string
		query     string
		wantNames []string
	}{
		{
			name:      "exact channel name",
			query:     "channel_name=gpt-5.4",
			wantNames: []string{"gpt-5.4"},
		},
		{
			name:      "fuzzy channel name",
			query:     "search=gpt-5.4",
			wantNames: []string{"gpt-5.4", "gpt-5.4-mini"},
		},
		{
			name:      "exact model",
			query:     "model=gpt-5.4",
			wantNames: []string{"gpt-5.4"},
		},
		{
			name:      "fuzzy model",
			query:     "model_like=gpt-5.4",
			wantNames: []string{"gpt-5.4", "gpt-5.4-mini"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels?"+tt.query+"&limit=20&offset=0", nil))

			server.handleListChannels(c)

			if w.Code != http.StatusOK {
				t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
			}

			resp := mustParseAPIResponse[[]ChannelWithCooldown](t, w.Body.Bytes())
			if resp.Count != len(tt.wantNames) {
				t.Fatalf("count=%d, want %d body=%s", resp.Count, len(tt.wantNames), w.Body.String())
			}
			if len(resp.Data) != len(tt.wantNames) {
				t.Fatalf("len(data)=%d, want %d body=%s", len(resp.Data), len(tt.wantNames), w.Body.String())
			}

			gotNames := make([]string, 0, len(resp.Data))
			for _, item := range resp.Data {
				gotNames = append(gotNames, item.Name)
			}
			sort.Strings(gotNames)
			if !slices.Equal(gotNames, tt.wantNames) {
				t.Fatalf("names=%v, want %v", gotNames, tt.wantNames)
			}
		})
	}
}

func TestHandleListChannelsSortsBeforePagination(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	fixtures := []struct {
		name     string
		priority int
		enabled  bool
	}{
		{"charlie", 30, true},
		{"alpha", 10, false},
		{"delta", 20, true},
		{"bravo", 20, false},
	}
	for _, fixture := range fixtures {
		if _, err := store.CreateConfig(ctx, &model.Config{
			Name:         fixture.name,
			URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
			Priority:     fixture.priority,
			ModelEntries: []model.ModelEntry{{Model: "m"}},
			Enabled:      fixture.enabled,
		}); err != nil {
			t.Fatalf("CreateConfig(%s) failed: %v", fixture.name, err)
		}
	}

	listNames := func(t *testing.T, query string) []string {
		t.Helper()
		var names []string
		for offset := 0; offset < len(fixtures); offset += 2 {
			c, w := newTestContext(t, newRequest(http.MethodGet, fmt.Sprintf("/admin/channels?%s&limit=2&offset=%d", query, offset), nil))
			server.handleListChannels(c)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			for _, item := range mustParseAPIResponse[[]ChannelWithCooldown](t, w.Body.Bytes()).Data {
				names = append(names, item.Name)
			}
		}
		return names
	}

	tests := []struct {
		query string
		want  []string
	}{
		{"", []string{"charlie", "bravo", "delta", "alpha"}},
		{"sort=priority&order=asc", []string{"alpha", "bravo", "delta", "charlie"}},
		{"sort=name", []string{"alpha", "bravo", "charlie", "delta"}},
		{"sort=name&order=desc", []string{"delta", "charlie", "bravo", "alpha"}},
		{"sort=enabled", []string{"charlie", "delta", "bravo", "alpha"}},
		{"sort=enabled&order=asc", []string{"bravo", "alpha", "charlie", "delta"}},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			if got := listNames(t, tt.query); !slices.Equal(got, tt.want) {
				t.Fatalf("names=%v, want %v", got, tt.want)
			}
		})
	}

	for _, query := range []string{"sort=models", "sort=name&order=up"} {
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels?"+query, nil))
		server.handleListChannels(c)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: status=%d, want 400 body=%s", query, w.Code, w.Body.String())
		}
	}
}

func TestHandleListChannelsFiltersByAuthenticationType(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	fixtures := []*model.Config{
		{
			Name: "api-auth", URLs: model.ChannelURLs{{URL: "https://api.example.com"}},
			AuthType: model.AuthTypeAPIKey, Enabled: true,
		},
		{
			Name: "codex-auth", URLs: model.ChannelURLs{{URL: "https://chatgpt.com/backend-api/codex/responses"}},
			AuthType: model.AuthTypeCodexOAuth, OAuthCredential: `{"access_token":"codex-access","refresh_token":"codex-refresh","expired":"2099-01-01T00:00:00Z"}`, Enabled: true,
		},
		{
			Name: "antigravity-auth", URLs: model.ChannelURLs{{URL: "https://cloudcode-pa.googleapis.com"}},
			AuthType: model.AuthTypeAntigravityOAuth, OAuthCredential: `{}`, Enabled: true,
		},
	}
	for _, fixture := range fixtures {
		if _, err := store.CreateConfig(ctx, fixture); err != nil {
			t.Fatalf("CreateConfig(%s) failed: %v", fixture.Name, err)
		}
	}

	for _, tt := range []struct {
		authType string
		wantName string
	}{
		{authType: model.AuthTypeAPIKey, wantName: "api-auth"},
		{authType: model.AuthTypeCodexOAuth, wantName: "codex-auth"},
		{authType: model.AuthTypeAntigravityOAuth, wantName: "antigravity-auth"},
	} {
		t.Run(tt.authType, func(t *testing.T) {
			path := "/admin/channels?auth_type=" + tt.authType + "&limit=20&offset=0"
			c, w := newTestContext(t, newRequest(http.MethodGet, path, nil))
			server.handleListChannels(c)

			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			resp := mustParseAPIResponse[[]ChannelWithCooldown](t, w.Body.Bytes())
			if resp.Count != 1 || len(resp.Data) != 1 || resp.Data[0].Name != tt.wantName {
				t.Fatalf("response=%s, want only %q", w.Body.String(), tt.wantName)
			}
		})
	}
}

func TestChannelCooldownFilterIncludesChannelKeyAndModelCooldowns(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	channelIDs := make(map[string]int64)
	for _, fixture := range []struct {
		name  string
		model string
	}{
		{name: "channel-cooldown", model: "channel-model"},
		{name: "key-cooldown", model: "key-model"},
		{name: "model-cooldown", model: "model-target"},
		{name: "healthy", model: "healthy-model"},
	} {
		created, err := store.CreateConfig(ctx, &model.Config{
			Name:         fixture.name,
			URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
			Priority:     1,
			ModelEntries: []model.ModelEntry{{Model: fixture.model}},
			Enabled:      true,
		})
		if err != nil {
			t.Fatalf("CreateConfig(%s) failed: %v", fixture.name, err)
		}
		channelIDs[fixture.name] = created.ID
	}

	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID:   channelIDs["key-cooldown"],
		KeyIndex:    0,
		APIKey:      "sk-key-cooldown",
		KeyStrategy: model.KeyStrategySequential,
	}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	until := time.Now().Add(10 * time.Minute)
	if err := store.SetChannelCooldown(ctx, channelIDs["channel-cooldown"], until); err != nil {
		t.Fatalf("SetChannelCooldown failed: %v", err)
	}
	if err := store.SetKeyCooldown(ctx, channelIDs["key-cooldown"], 0, until); err != nil {
		t.Fatalf("SetKeyCooldown failed: %v", err)
	}
	if err := store.SetModelCooldown(ctx, channelIDs["model-cooldown"], "model-target", until); err != nil {
		t.Fatalf("SetModelCooldown failed: %v", err)
	}

	wantNames := []string{"channel-cooldown", "key-cooldown", "model-cooldown"}

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels?status=cooldown&limit=20&offset=0", nil))
	server.handleListChannels(c)
	if w.Code != http.StatusOK {
		t.Fatalf("list status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	resp := mustParseAPIResponse[[]ChannelWithCooldown](t, w.Body.Bytes())
	gotNames := make([]string, 0, len(resp.Data))
	for _, item := range resp.Data {
		gotNames = append(gotNames, item.Name)
	}
	sort.Strings(gotNames)
	if resp.Count != len(wantNames) || !slices.Equal(gotNames, wantNames) {
		t.Fatalf("cooldown list count=%d names=%v, want count=%d names=%v", resp.Count, gotNames, len(wantNames), wantNames)
	}

	optionsContext, optionsWriter := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/filter-options?status=cooldown", nil))
	server.HandleChannelsFilterOptions(optionsContext)
	if optionsWriter.Code != http.StatusOK {
		t.Fatalf("filter options status=%d, want %d body=%s", optionsWriter.Code, http.StatusOK, optionsWriter.Body.String())
	}
	var options struct {
		ChannelNames []string `json:"channel_names"`
	}
	mustUnmarshalAPIResponseData(t, optionsWriter.Body.Bytes(), &options)
	if !slices.Equal(options.ChannelNames, wantNames) {
		t.Fatalf("cooldown filter option names=%v, want %v", options.ChannelNames, wantNames)
	}
}

func TestHandleListChannelsTypeFilterUsesUpstreamProtocolOnly(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	fixtures := []*model.Config{
		{
			Name:         "native-openai",
			URLs:         model.ChannelURLs{{URL: "https://openai.example.com", Protocols: []string{"openai"}}},
			Priority:     10,
			ModelEntries: []model.ModelEntry{{Model: "native-model"}},
			Enabled:      true,
		},
		{
			Name:         "anthropic-channel",
			URLs:         model.ChannelURLs{{URL: "https://anthropic.example.com", Protocols: []string{"anthropic", "openai"}}},
			Priority:     20,
			ModelEntries: []model.ModelEntry{{Model: "bridge-model"}},
			Enabled:      true,
		},
		{
			Name:         "codex-channel",
			URLs:         model.ChannelURLs{{URL: "https://codex.example.com", Protocols: []string{"codex"}}},
			Priority:     30,
			ModelEntries: []model.ModelEntry{{Model: "skip-model"}},
			Enabled:      true,
		},
	}
	for _, fixture := range fixtures {
		if _, err := store.CreateConfig(ctx, fixture); err != nil {
			t.Fatalf("CreateConfig(%s) failed: %v", fixture.Name, err)
		}
	}

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels?protocol=openai&limit=20&offset=0", nil))

	server.handleListChannels(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	resp := mustParseAPIResponse[[]ChannelWithCooldown](t, w.Body.Bytes())
	if resp.Count != 2 {
		t.Fatalf("count=%d, want 2 body=%s", resp.Count, w.Body.String())
	}
	gotNames := make([]string, 0, len(resp.Data))
	for _, item := range resp.Data {
		gotNames = append(gotNames, item.Name)
	}
	sort.Strings(gotNames)
	wantNames := []string{"anthropic-channel", "native-openai"}
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("names=%v, want %v", gotNames, wantNames)
	}
}

func TestHandleChannelsFilterOptionsTypeFilterUsesUpstreamProtocolOnly(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	fixtures := []*model.Config{
		{
			Name:         "native-openai",
			URLs:         model.ChannelURLs{{URL: "https://openai.example.com", Protocols: []string{"openai"}}},
			Priority:     10,
			ModelEntries: []model.ModelEntry{{Model: "native-model"}},
			Enabled:      true,
		},
		{
			Name:         "anthropic-channel",
			URLs:         model.ChannelURLs{{URL: "https://anthropic.example.com", Protocols: []string{"anthropic", "openai"}}},
			Priority:     20,
			ModelEntries: []model.ModelEntry{{Model: "bridge-model"}},
			Enabled:      true,
		},
		{
			Name:         "codex-channel",
			URLs:         model.ChannelURLs{{URL: "https://codex.example.com", Protocols: []string{"codex"}}},
			Priority:     30,
			ModelEntries: []model.ModelEntry{{Model: "skip-model"}},
			Enabled:      true,
		},
	}
	for _, fixture := range fixtures {
		if _, err := store.CreateConfig(ctx, fixture); err != nil {
			t.Fatalf("CreateConfig(%s) failed: %v", fixture.Name, err)
		}
	}

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/filter-options?protocol=openai", nil))

	server.HandleChannelsFilterOptions(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	var data struct {
		ChannelNames []string `json:"channel_names"`
		Models       []string `json:"models"`
	}
	mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &data)
	wantNames := []string{"anthropic-channel", "native-openai"}
	if !slices.Equal(data.ChannelNames, wantNames) {
		t.Fatalf("channel_names=%v, want %v", data.ChannelNames, wantNames)
	}
	wantModels := []string{"bridge-model", "native-model"}
	if !slices.Equal(data.Models, wantModels) {
		t.Fatalf("models=%v, want %v", data.Models, wantModels)
	}
}

// TestHandleCreateChannel 测试创建渠道
func TestHandleCreateChannel(t *testing.T) {
	server, _, cleanup := setupAdminTestServer(t)
	defer cleanup()

	tests := []struct {
		name           string
		payload        ChannelRequest
		expectedStatus int
		checkSuccess   bool
	}{
		{
			name: "成功创建单Key渠道",
			payload: ChannelRequest{
				Name:                  "New-Channel",
				APIKey:                "sk-test-key",
				URLs:                  model.ChannelURLs{{URL: "https://api.new.com"}},
				Priority:              100,
				Models:                []model.ModelEntry{{Model: "gpt-4", RedirectModel: ""}},
				Enabled:               true,
				ScheduledCheckEnabled: true,
			},
			expectedStatus: http.StatusCreated,
			checkSuccess:   true,
		},
		{
			name: "成功创建多Key渠道",
			payload: ChannelRequest{
				Name:        "Multi-Key-Channel",
				APIKey:      "sk-key1,sk-key2,sk-key3",
				URLs:        model.ChannelURLs{{URL: "https://api.multi.com"}},
				Priority:    90,
				Models:      []model.ModelEntry{{Model: "claude-3", RedirectModel: ""}},
				KeyStrategy: model.KeyStrategyRoundRobin,
				Enabled:     true,
			},
			expectedStatus: http.StatusCreated,
			checkSuccess:   true,
		},
		{
			name: "成功创建多URL渠道",
			payload: ChannelRequest{
				Name:     "Multi-URL-Channel",
				APIKey:   "sk-test-key",
				URLs:     channelURLsForTest("https://us.api.com", "https://eu.api.com"),
				Priority: 80,
				Models:   []model.ModelEntry{{Model: "gpt-4o-mini", RedirectModel: ""}},
				Enabled:  true,
			},
			expectedStatus: http.StatusCreated,
			checkSuccess:   true,
		},
		{
			name: "缺少name字段",
			payload: ChannelRequest{
				Name:     "",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://api.com"}},
				Priority: 50,
				Models:   []model.ModelEntry{{Model: "model", RedirectModel: ""}},
			},
			expectedStatus: http.StatusBadRequest,
			checkSuccess:   false,
		},
		{
			name: "缺少api_key字段",
			payload: ChannelRequest{
				Name:     "Test",
				APIKey:   "",
				URLs:     model.ChannelURLs{{URL: "https://api.com"}},
				Priority: 50,
				Models:   []model.ModelEntry{{Model: "model", RedirectModel: ""}},
			},
			expectedStatus: http.StatusBadRequest,
			checkSuccess:   false,
		},
		{
			name: "缺少models字段",
			payload: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://api.com"}},
				Priority: 50,
				Models:   []model.ModelEntry{},
			},
			expectedStatus: http.StatusBadRequest,
			checkSuccess:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels", tt.payload))

			// 调用处理函数
			server.handleCreateChannel(c)

			// 验证状态码
			if w.Code != tt.expectedStatus {
				t.Errorf("期望状态码%d，实际%d", tt.expectedStatus, w.Code)
			}

			// 验证响应
			if tt.checkSuccess {
				var resp struct {
					Success bool          `json:"success"`
					Data    *model.Config `json:"data"`
				}
				mustUnmarshalJSON(t, w.Body.Bytes(), &resp)

				if !resp.Success {
					t.Error("期望success=true")
				}

				if resp.Data == nil {
					t.Error("期望返回创建的渠道数据")
				} else {
					if resp.Data.Name != tt.payload.Name {
						t.Errorf("期望名称%s，实际%s", tt.payload.Name, resp.Data.Name)
					}
					if resp.Data.ScheduledCheckEnabled != tt.payload.ScheduledCheckEnabled {
						t.Errorf("期望 scheduled_check_enabled=%v，实际=%v", tt.payload.ScheduledCheckEnabled, resp.Data.ScheduledCheckEnabled)
					}
				}
			}
		})
	}
}

func TestHandleCreateChannelDisablesEmptiedKeyScope(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	payload := map[string]any{
		"name": "new-emptied-key-scope",
		"urls": model.ChannelURLs{{URL: "https://api.example.com"}},
		"api_keys": []map[string]any{
			{"api_key": "sk-emptied", "allowed_models": []string{}, "model_scope_empty": true},
			{"api_key": "sk-unrestricted", "allowed_models": []string{}},
		},
		"models":  []model.ModelEntry{{Model: "model-a"}},
		"enabled": true,
	}
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels", payload))
	server.handleCreateChannel(c)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", w.Code, w.Body.String())
	}
	created := mustParseAPIResponse[*model.Config](t, w.Body.Bytes()).Data
	if created == nil {
		t.Fatal("create response missing channel")
	}
	keys, err := store.GetAPIKeys(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("GetAPIKeys: %v", err)
	}
	if len(keys) != 2 || !keys[0].Disabled || keys[1].Disabled {
		t.Fatalf("created keys=%+v, want emptied scope disabled and unrestricted scope enabled", keys)
	}
}

func TestHandleCreateChannel_RejectsIncompleteCooldownRulesWithoutPersisting(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	before, err := store.ListConfigs(ctx)
	if err != nil {
		t.Fatalf("ListConfigs() before create = %v", err)
	}

	payload := ChannelRequest{
		Name:   "incomplete-cooldown-rule",
		APIKey: "sk-test",
		URLs:   model.ChannelURLs{{URL: "https://api.example.com"}},
		Models: []model.ModelEntry{{Model: "test-model"}},
		CooldownDetectionRules: &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
			Enabled: true, Priority: 0, StatusCodes: []int{200},
			Scope: model.CooldownScopeKey, Mode: model.CooldownModeFixed, CooldownSeconds: 60,
		}}},
	}
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels", payload))
	server.handleCreateChannel(c)

	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), ".name: required") {
		t.Fatalf("status=%d body=%s, want required cooldown rule name error", w.Code, w.Body.String())
	}
	after, err := store.ListConfigs(ctx)
	if err != nil {
		t.Fatalf("ListConfigs() after create = %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("incomplete cooldown rule persisted a channel: before=%d after=%d", len(before), len(after))
	}
}

/**
 * @brief 验证创建渠道时保存协议转换模式，且响应不暴露已移除的 protocol_transforms
 * @param t 测试上下文
 */
func TestHandleCreateChannel_PersistsProtocolTransformModeAndIgnoresRemovedTransforms(t *testing.T) {
	for _, mode := range []string{model.ProtocolTransformModeLocal, model.ProtocolTransformModeUpstream} {
		t.Run(mode, func(t *testing.T) {
			server, _, cleanup := setupAdminTestServer(t)
			defer cleanup()

			payload := map[string]any{
				"name":                    "Transform-Channel",
				"api_key":                 "sk-transform",
				"urls":                    []map[string]any{{"url": "https://transform.example.com"}},
				"priority":                42,
				"protocol_transforms":     []string{"openai", "anthropic"},
				"protocol_transform_mode": mode,
				"models": []map[string]any{
					{"model": "gemini-2.5-pro"},
				},
				"enabled": true,
			}

			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels", payload))
			server.handleCreateChannel(c)
			if w.Code != http.StatusCreated {
				t.Fatalf("期望状态码 %d，实际 %d，响应体: %s", http.StatusCreated, w.Code, w.Body.String())
			}

			resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
			if resp.Data["protocol_transform_mode"] != mode {
				t.Fatalf("protocol_transform_mode=%v, want %s", resp.Data["protocol_transform_mode"], mode)
			}
			if _, exists := resp.Data["protocol_transforms"]; exists {
				t.Fatalf("response must not expose removed protocol_transforms: %+v", resp.Data)
			}
		})
	}
}

// TestHandleGetChannel 测试获取单个渠道
func TestHandleGetChannel(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// 创建测试渠道
	cfg := &model.Config{
		Name:         "Test-Get-Channel",
		URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority:     100,
		ModelEntries: []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
		Enabled:      true,
	}
	created, err := store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	err = store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key-0", KeyStrategy: model.KeyStrategyRoundRobin},
		{ChannelID: created.ID, KeyIndex: 1, APIKey: "sk-test-key-1", KeyStrategy: model.KeyStrategyRoundRobin},
	})
	if err != nil {
		t.Fatalf("创建测试 API Keys 失败: %v", err)
	}

	tests := []struct {
		name           string
		channelID      string
		expectedStatus int
		checkSuccess   bool
	}{
		{
			name:           "获取存在的渠道",
			channelID:      "1",
			expectedStatus: http.StatusOK,
			checkSuccess:   true,
		},
		{
			name:           "获取不存在的渠道",
			channelID:      "999",
			expectedStatus: http.StatusNotFound,
			checkSuccess:   false,
		},
		{
			name:           "无效的渠道ID",
			channelID:      "invalid",
			expectedStatus: http.StatusBadRequest,
			checkSuccess:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/"+tt.channelID, nil))
			c.Params = gin.Params{{Key: "id", Value: tt.channelID}}

			server.HandleChannelByID(c)

			if w.Code != tt.expectedStatus {
				t.Errorf("期望状态码%d，实际%d", tt.expectedStatus, w.Code)
			}

			if tt.checkSuccess {
				rawResp := mustParseAPIResponse[json.RawMessage](t, w.Body.Bytes())
				if !rawResp.Success {
					t.Error("期望success=true")
				}

				var detail struct {
					ID          int64   `json:"id"`
					APIKey      *string `json:"api_key"`
					KeyStrategy string  `json:"key_strategy"`
				}
				if err := json.Unmarshal(rawResp.Data, &detail); err != nil {
					t.Fatalf("unmarshal data failed: %v", err)
				}

				if detail.ID != created.ID {
					t.Errorf("期望ID=%d，实际%d", created.ID, detail.ID)
				}
				if detail.APIKey != nil {
					t.Fatalf("渠道详情不应返回 api_key 字段")
				}
				if detail.KeyStrategy != model.KeyStrategyRoundRobin {
					t.Fatalf("期望 key_strategy=%q，实际=%q", model.KeyStrategyRoundRobin, detail.KeyStrategy)
				}
			}
		})
	}
}

func TestHandleGetChannelIncludesActiveModelCooldowns(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	created, err := store.CreateConfig(ctx, &model.Config{
		Name:     "model-cooldown-detail",
		URLs:     model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority: 100,
		ModelEntries: []model.ModelEntry{
			{Model: "external-model", RedirectModel: "upstream-model"},
		},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	until := time.Now().Add(10 * time.Minute).Truncate(time.Second)
	if err := store.SetModelCooldown(ctx, created.ID, "upstream-model", until); err != nil {
		t.Fatalf("设置模型冷却失败: %v", err)
	}

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/"+strconv.FormatInt(created.ID, 10), nil))
	server.handleGetChannel(c, created.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			ModelCooldowns []struct {
				Model               string     `json:"model"`
				CooldownUntil       *time.Time `json:"cooldown_until"`
				CooldownRemainingMS int64      `json:"cooldown_remaining_ms"`
			} `json:"model_cooldowns"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if !resp.Success {
		t.Fatalf("success=false body=%s", w.Body.String())
	}
	if len(resp.Data.ModelCooldowns) != 1 {
		t.Fatalf("model_cooldowns=%v, want one active cooldown", resp.Data.ModelCooldowns)
	}
	got := resp.Data.ModelCooldowns[0]
	if got.Model != "upstream-model" {
		t.Fatalf("model=%q, want upstream-model", got.Model)
	}
	if got.CooldownUntil == nil || !got.CooldownUntil.Equal(until) {
		t.Fatalf("cooldown_until=%v, want %v", got.CooldownUntil, until)
	}
	if got.CooldownRemainingMS <= 0 {
		t.Fatalf("cooldown_remaining_ms=%d, want > 0", got.CooldownRemainingMS)
	}
}

func TestHandleChannelEditorModelStatsCoverTodayForRequestedChannel(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	server.urlSelector = NewURLSelector()
	server.configService = NewConfigService(store)
	if err := server.configService.LoadDefaults(ctx); err != nil {
		t.Fatalf("加载系统设置失败: %v", err)
	}
	created, err := store.CreateConfig(ctx, &model.Config{
		Name:         "model-stats-channel",
		URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
		ModelEntries: []model.ModelEntry{{Model: "external-model"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	other, err := store.CreateConfig(ctx, &model.Config{
		Name:         "other-model-stats-channel",
		URLs:         model.ChannelURLs{{URL: "https://other.example.com"}},
		ModelEntries: []model.ModelEntry{{Model: "external-model"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建其他渠道失败: %v", err)
	}

	today := todayStart(time.Now())
	entries := []*model.LogEntry{
		{
			Time:          model.JSONTime{Time: today},
			ChannelID:     created.ID,
			Model:         "external-model",
			StatusCode:    http.StatusOK,
			Duration:      2,
			IsStreaming:   true,
			FirstByteTime: 1,
		},
		{
			Time:          model.JSONTime{Time: today},
			ChannelID:     created.ID,
			Model:         "external-model",
			StatusCode:    http.StatusOK,
			Duration:      4,
			IsStreaming:   true,
			FirstByteTime: 3,
		},
		{
			Time:       model.JSONTime{Time: today},
			ChannelID:  created.ID,
			Model:      "external-model",
			StatusCode: http.StatusServiceUnavailable,
		},
		{
			Time:          model.JSONTime{Time: today},
			ChannelID:     other.ID,
			Model:         "external-model",
			StatusCode:    http.StatusOK,
			Duration:      100,
			IsStreaming:   true,
			FirstByteTime: 100,
		},
		{
			Time:          model.JSONTime{Time: today.AddDate(0, 0, -1)},
			ChannelID:     created.ID,
			Model:         "external-model",
			StatusCode:    http.StatusOK,
			Duration:      50,
			IsStreaming:   true,
			FirstByteTime: 50,
		},
	}
	for _, entry := range entries {
		if err := store.AddLog(ctx, entry); err != nil {
			t.Fatalf("写入测试日志失败: %v", err)
		}
	}

	path := "/admin/channels/" + strconv.FormatInt(created.ID, 10) + "/editor"
	c, w := newTestContext(t, newRequest(http.MethodGet, path, nil))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(created.ID, 10)}}
	server.HandleChannelEditor(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	resp := mustParseAPIResponse[struct {
		ModelStats struct {
			Items []ChannelModelStats `json:"items"`
		} `json:"model_stats"`
	}](t, w.Body.Bytes())
	items := resp.Data.ModelStats.Items
	if len(items) != 1 {
		t.Fatalf("stats=%v, want one model", items)
	}
	got := items[0]
	if got.Model != "external-model" || got.Success != 2 || got.Error != 1 || got.Total != 3 {
		t.Fatalf("stats=%+v, want model=external-model success=2 error=1 total=3", got)
	}
	if got.AvgFirstByteTimeSeconds == nil || math.Abs(*got.AvgFirstByteTimeSeconds-2) > 1e-9 {
		t.Fatalf("avg_first_byte_time_seconds=%v, want 2", got.AvgFirstByteTimeSeconds)
	}
	if got.AvgDurationSeconds == nil || math.Abs(*got.AvgDurationSeconds-3) > 1e-9 {
		t.Fatalf("avg_duration_seconds=%v, want 3", got.AvgDurationSeconds)
	}
}

func TestHandleChannelEditorAggregatesInitialState(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	server.urlSelector = NewURLSelector()
	server.configService = NewConfigService(store)
	if err := server.configService.LoadDefaults(ctx); err != nil {
		t.Fatalf("加载系统设置失败: %v", err)
	}

	created, err := store.CreateConfig(ctx, &model.Config{
		Name:         "channel-editor-bootstrap",
		URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
		ModelEntries: []model.ModelEntry{{Model: "external-model"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建渠道失败: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID: created.ID,
		KeyIndex:  0,
		APIKey:    "sk-editor-test",
		Note:      "primary",
	}}); err != nil {
		t.Fatalf("创建 API Key 失败: %v", err)
	}
	if err := store.AddLog(ctx, &model.LogEntry{
		Time:       model.JSONTime{Time: time.Now()},
		ChannelID:  created.ID,
		Model:      "external-model",
		StatusCode: http.StatusOK,
		BaseURL:    "https://api.example.com",
	}); err != nil {
		t.Fatalf("写入模型统计日志失败: %v", err)
	}
	server.urlSelector.RecordLatency(created.ID, "https://api.example.com", 50*time.Millisecond)
	server.urlSelector.RecordRequestResult(created.ID, "https://api.example.com", http.StatusOK)

	path := "/admin/channels/" + strconv.FormatInt(created.ID, 10) + "/editor"
	c, w := newTestContext(t, newRequest(http.MethodGet, path, nil))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(created.ID, 10)}}
	server.HandleChannelEditor(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	resp := mustParseAPIResponse[struct {
		Channel    ChannelWithCooldown `json:"channel"`
		Keys       []*model.APIKey     `json:"keys"`
		ModelStats struct {
			Available bool                `json:"available"`
			Items     []ChannelModelStats `json:"items"`
		} `json:"model_stats"`
		URLStats struct {
			Available bool      `json:"available"`
			Items     []URLStat `json:"items"`
		} `json:"url_stats"`
	}](t, w.Body.Bytes())

	if resp.Data.Channel.ID != created.ID || resp.Data.Channel.Name != created.Name {
		t.Fatalf("channel=%+v, want id=%d name=%q", resp.Data.Channel, created.ID, created.Name)
	}
	if len(resp.Data.Keys) != 1 || resp.Data.Keys[0].APIKey != "sk-editor-test" {
		t.Fatalf("keys=%+v, want configured key", resp.Data.Keys)
	}
	if !resp.Data.ModelStats.Available || len(resp.Data.ModelStats.Items) != 1 {
		t.Fatalf("model_stats=%+v, want available stats", resp.Data.ModelStats)
	}
	if len(resp.Data.URLStats.Items) != 1 || resp.Data.URLStats.Items[0].Requests != 1 {
		t.Fatalf("url_stats=%+v, want runtime stats", resp.Data.URLStats)
	}
}

/**
 * @brief 两个编辑器读取同一配置时，旧表单不能覆盖已保存的模型和 Key。
 * @param t 测试上下文。
 */
func TestChannelEditorRejectsStaleSave(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	cfg, err := store.CreateConfig(t.Context(), &model.Config{
		Name: "original", URLs: model.ChannelURLs{{URL: "https://example.com"}},
		ModelEntries: []model.ModelEntry{{Model: "first"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	id := strconv.FormatInt(cfg.ID, 10)
	params := gin.Params{{Key: "id", Value: id}}
	readTag := func() string {
		t.Helper()
		c, w := newTestContext(t, newJSONRequest(t, http.MethodGet, "/admin/channels/"+id+"/editor", nil))
		c.Params = params
		server.HandleChannelEditor(c)
		var payload struct {
			Data struct {
				Version string `json:"version"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil || w.Code != http.StatusOK || payload.Data.Version == "" {
			t.Fatalf("GET editor status=%d body=%s err=%v", w.Code, w.Body.String(), err)
		}
		return `"` + payload.Data.Version + `"`
	}
	save := func(tag, name, modelName, key string, status int) {
		t.Helper()
		body := map[string]any{"name": name, "enabled": true, "urls": cfg.URLs,
			"models": []model.ModelEntry{{Model: modelName}}, "api_keys": []map[string]string{{"api_key": key}}}
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPut, "/admin/channels/"+id, body))
		c.Params = params
		c.Request.Header.Set("If-Match", tag)
		server.HandleChannelByID(c)
		if w.Code != status {
			t.Fatalf("PUT status=%d, want %d: %s", w.Code, status, w.Body.String())
		}
	}
	first := readTag()
	save(first, "saved", "second", "key-a", http.StatusOK)
	save(first, "stale", "first", "key-b", http.StatusPreconditionFailed)
	current, keys, _, err := store.GetChannelEditSnapshot(t.Context(), cfg.ID)
	if err != nil || current.Name != "saved" || current.ModelEntries[0].Model != "second" || len(keys) != 1 || keys[0].APIKey != "key-a" {
		t.Fatalf("stale save changed config or keys: config=%+v keys=%+v err=%v", current, keys, err)
	}
	second := readTag()
	save("W/"+second, "weak", "second", "key-a", http.StatusPreconditionFailed)
	save(second, "reloaded", "second", "key-a", http.StatusOK)
}

// TestHandleUpdateChannel 测试更新渠道
func TestHandleUpdateChannel(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// 创建测试渠道
	cfg := &model.Config{
		Name:         "Original-Name",
		URLs:         model.ChannelURLs{{URL: "https://api.original.com"}},
		Priority:     50,
		ModelEntries: []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
		Enabled:      true,
	}
	created, err := store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	// 创建API Key
	err = store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID:   created.ID,
		KeyIndex:    0,
		APIKey:      "sk-original-key",
		KeyStrategy: model.KeyStrategySequential,
	}})
	if err != nil {
		t.Fatalf("创建API Key失败: %v", err)
	}

	tests := []struct {
		name           string
		channelID      string
		payload        ChannelRequest
		expectedStatus int
		checkSuccess   bool
	}{
		{
			name:      "成功更新渠道",
			channelID: "1",
			payload: ChannelRequest{
				Name:     "Updated-Name",
				APIKey:   "sk-updated-key",
				URLs:     model.ChannelURLs{{URL: "https://api.updated.com"}},
				Priority: 100,
				Models: []model.ModelEntry{
					{Model: "model-1", RedirectModel: ""},
					{Model: "model-2", RedirectModel: ""},
				},
				Enabled:               false,
				ScheduledCheckEnabled: true,
			},
			expectedStatus: http.StatusOK,
			checkSuccess:   true,
		},
		{
			name:      "同名不同目标允许轮转",
			channelID: "1",
			payload: ChannelRequest{
				Name:     "Updated-Name",
				APIKey:   "sk-updated-key",
				URLs:     model.ChannelURLs{{URL: "https://api.updated.com"}},
				Priority: 100,
				Models: []model.ModelEntry{
					{Model: "gpt-5.2", RedirectModel: "gpt-5.2"},
					{Model: "gpt-5.2", RedirectModel: "gpt-5.2-2c"},
				},
				Enabled: true,
			},
			expectedStatus: http.StatusOK,
			checkSuccess:   true,
		},
		{
			name:      "更新不存在的渠道",
			channelID: "999",
			payload: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://api.com"}},
				Priority: 50,
				Models:   []model.ModelEntry{{Model: "model", RedirectModel: ""}},
			},
			expectedStatus: http.StatusNotFound,
			checkSuccess:   false,
		},
		{
			name:      "无效的请求数据",
			channelID: "1",
			payload: ChannelRequest{
				Name:     "",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://api.com"}},
				Priority: 50,
				Models:   []model.ModelEntry{{Model: "model", RedirectModel: ""}},
			},
			expectedStatus: http.StatusBadRequest,
			checkSuccess:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPut, "/admin/channels/"+tt.channelID, tt.payload))
			c.Params = gin.Params{{Key: "id", Value: tt.channelID}}

			// 从Params中解析ID并调用
			id, _ := strconv.ParseInt(tt.channelID, 10, 64)
			server.handleUpdateChannel(c, id)

			if w.Code != tt.expectedStatus {
				t.Errorf("期望状态码%d，实际%d", tt.expectedStatus, w.Code)
			}

			if tt.checkSuccess {
				var resp struct {
					Success bool          `json:"success"`
					Data    *model.Config `json:"data"`
				}
				mustUnmarshalJSON(t, w.Body.Bytes(), &resp)

				if !resp.Success {
					t.Error("期望success=true")
				}

				if resp.Data.Name != tt.payload.Name {
					t.Errorf("期望名称%s，实际%s", tt.payload.Name, resp.Data.Name)
				}

				if resp.Data.Priority != tt.payload.Priority {
					t.Errorf("期望优先级%d，实际%d", tt.payload.Priority, resp.Data.Priority)
				}
				if resp.Data.ScheduledCheckEnabled != tt.payload.ScheduledCheckEnabled {
					t.Errorf("期望 scheduled_check_enabled=%v，实际=%v", tt.payload.ScheduledCheckEnabled, resp.Data.ScheduledCheckEnabled)
				}
			}
		})
	}
}

func TestHandleUpdateChannel_IgnoresRemovedProtocolFields(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	created, err := store.CreateConfig(ctx, &model.Config{
		Name:     "Update-Transform-Channel",
		URLs:     model.ChannelURLs{{URL: "https://update-transform.example.com"}},
		Priority: 10,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "gemini-2.5-pro", RedirectModel: ""},
		},
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-update-transform", KeyStrategy: model.KeyStrategySequential,
	}}); err != nil {
		t.Fatalf("创建测试 API Key 失败: %v", err)
	}

	payload := map[string]any{
		"name":                    "Update-Transform-Channel",
		"api_key":                 "sk-update-transform",
		"urls":                    []map[string]any{{"url": "https://update-transform.example.com"}},
		"priority":                10,
		"protocol_transforms":     []string{"codex", "anthropic"},
		"protocol_transform_mode": "upstream",
		"models": []map[string]any{
			{"model": "gemini-2.5-pro"},
		},
		"enabled": true,
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPut, "/admin/channels/"+strconv.FormatInt(created.ID, 10), payload))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(created.ID, 10)}}
	server.handleUpdateChannel(c, created.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("期望状态码 %d，实际 %d，响应体: %s", http.StatusOK, w.Code, w.Body.String())
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if resp.Data["protocol_transform_mode"] != model.ProtocolTransformModeUpstream {
		t.Fatalf("protocol_transform_mode=%v, want upstream", resp.Data["protocol_transform_mode"])
	}
	if _, exists := resp.Data["protocol_transforms"]; exists {
		t.Fatalf("response must not echo removed protocol_transforms: %+v", resp.Data)
	}
}

func TestHandleUpdateChannel_ClearAllCooldownsShouldTakeEffectImmediately(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	server.channelCache = storage.NewChannelCache(store, time.Minute)
	server.cooldownManager = cooldown.NewManager(store)

	ctx := context.Background()

	created, err := store.CreateConfig(ctx, &model.Config{
		Name:         "Cooldown-Channel",
		URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID:   created.ID,
		KeyIndex:    0,
		APIKey:      "sk-test-key",
		KeyStrategy: model.KeyStrategySequential,
	}}); err != nil {
		t.Fatalf("创建测试 API Key 失败: %v", err)
	}

	if err := store.SetChannelCooldown(ctx, created.ID, time.Now().Add(2*time.Minute)); err != nil {
		t.Fatalf("设置渠道冷却失败: %v", err)
	}
	if err := store.SetKeyCooldown(ctx, created.ID, 0, time.Now().Add(2*time.Minute)); err != nil {
		t.Fatalf("设置 Key 冷却失败: %v", err)
	}
	if err := store.SetModelCooldown(ctx, created.ID, "model-1", time.Now().Add(2*time.Minute)); err != nil {
		t.Fatalf("设置模型冷却失败: %v", err)
	}

	// 先查询一次，预热冷却缓存（复现“更新后仍显示旧冷却”问题）
	c1, w1 := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
	server.handleListChannels(c1)
	if w1.Code != http.StatusOK {
		t.Fatalf("预热列表请求失败: %d", w1.Code)
	}
	before := mustParseAPIResponse[[]ChannelWithCooldown](t, w1.Body.Bytes())
	if len(before.Data) != 1 || before.Data[0].CooldownRemainingMS <= 0 {
		t.Fatalf("预期渠道处于冷却中，实际 cooldown_remaining_ms=%d", before.Data[0].CooldownRemainingMS)
	}
	if len(before.Data[0].KeyCooldowns) != 1 || before.Data[0].KeyCooldowns[0].CooldownRemainingMS <= 0 {
		t.Fatalf("预期 Key 处于冷却中，实际 key_cooldowns=%+v", before.Data[0].KeyCooldowns)
	}

	// 预热模型冷却缓存，确保保存后返回的是最新状态。
	channelPath := "/admin/channels/" + strconv.FormatInt(created.ID, 10)
	cModelBefore, wModelBefore := newTestContext(t, newRequest(http.MethodGet, channelPath, nil))
	server.handleGetChannel(cModelBefore, created.ID)
	if wModelBefore.Code != http.StatusOK {
		t.Fatalf("预热模型冷却缓存失败: %d", wModelBefore.Code)
	}
	modelBefore := mustParseAPIResponse[ChannelWithCooldown](t, wModelBefore.Body.Bytes())
	if len(modelBefore.Data.ModelCooldowns) != 1 {
		t.Fatalf("预期模型处于冷却中，实际 model_cooldowns=%+v", modelBefore.Data.ModelCooldowns)
	}

	updatePayload := ChannelRequest{
		Name:     "Cooldown-Channel-Updated",
		APIKey:   "sk-test-key",
		URLs:     model.ChannelURLs{{URL: "https://api.updated.com"}},
		Priority: 20,
		Models: []model.ModelEntry{
			{Model: "model-1", RedirectModel: ""},
		},
		Enabled: true,
	}

	c2, w2 := newTestContext(t, newJSONRequest(t, http.MethodPut, "/admin/channels/"+strconv.FormatInt(created.ID, 10), updatePayload))
	c2.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(created.ID, 10)}}
	server.handleUpdateChannel(c2, created.ID)
	if w2.Code != http.StatusOK {
		t.Fatalf("更新渠道失败: %d body=%s", w2.Code, w2.Body.String())
	}

	// 立即再次查询，必须看不到旧冷却状态
	c3, w3 := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
	server.handleListChannels(c3)
	if w3.Code != http.StatusOK {
		t.Fatalf("更新后列表请求失败: %d", w3.Code)
	}
	after := mustParseAPIResponse[[]ChannelWithCooldown](t, w3.Body.Bytes())
	if len(after.Data) != 1 {
		t.Fatalf("预期1个渠道，实际%d个", len(after.Data))
	}
	if after.Data[0].CooldownUntil != nil || after.Data[0].CooldownRemainingMS > 0 {
		t.Fatalf("预期冷却已清除，实际 cooldown_until=%v cooldown_remaining_ms=%d", after.Data[0].CooldownUntil, after.Data[0].CooldownRemainingMS)
	}
	if len(after.Data[0].KeyCooldowns) != 1 || after.Data[0].KeyCooldowns[0].CooldownUntil != nil || after.Data[0].KeyCooldowns[0].CooldownRemainingMS > 0 {
		t.Fatalf("预期 Key 冷却已清除，实际 key_cooldowns=%+v", after.Data[0].KeyCooldowns)
	}

	cKeys, wKeys := newTestContext(t, newRequest(http.MethodGet, channelPath+"/keys", nil))
	server.handleGetChannelKeys(cKeys, created.ID)
	if wKeys.Code != http.StatusOK {
		t.Fatalf("更新后查询 Key 失败: %d", wKeys.Code)
	}
	keysAfter := mustParseAPIResponse[[]*model.APIKey](t, wKeys.Body.Bytes())
	if len(keysAfter.Data) != 1 || keysAfter.Data[0].CooldownUntil != 0 || keysAfter.Data[0].CooldownDurationMs != 0 {
		t.Fatalf("预期 Key 完整冷却状态已清除，实际 keys=%+v", keysAfter.Data)
	}

	cModelAfter, wModelAfter := newTestContext(t, newRequest(http.MethodGet, channelPath, nil))
	server.handleGetChannel(cModelAfter, created.ID)
	if wModelAfter.Code != http.StatusOK {
		t.Fatalf("更新后查询模型冷却失败: %d", wModelAfter.Code)
	}
	modelAfter := mustParseAPIResponse[ChannelWithCooldown](t, wModelAfter.Body.Bytes())
	if len(modelAfter.Data.ModelCooldowns) != 0 {
		t.Fatalf("预期模型冷却已清除，实际 model_cooldowns=%+v", modelAfter.Data.ModelCooldowns)
	}
}

func TestHandleUpdateChannel_EnableClearsAllCooldownsImmediately(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	server.channelCache = storage.NewChannelCache(store, time.Minute)
	server.cooldownManager = cooldown.NewManager(store)

	ctx := context.Background()
	created, err := store.CreateConfig(ctx, &model.Config{
		Name:         "Enable-Cooldown-Channel",
		URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
		Enabled:      false,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID:   created.ID,
		KeyIndex:    0,
		APIKey:      "sk-enable-test-key",
		KeyStrategy: model.KeyStrategySequential,
	}}); err != nil {
		t.Fatalf("创建测试 API Key 失败: %v", err)
	}

	cooldownUntil := time.Now().Add(2 * time.Minute)
	if err := store.SetChannelCooldown(ctx, created.ID, cooldownUntil); err != nil {
		t.Fatalf("设置渠道冷却失败: %v", err)
	}
	if err := store.SetKeyCooldown(ctx, created.ID, 0, cooldownUntil); err != nil {
		t.Fatalf("设置 Key 冷却失败: %v", err)
	}
	if err := store.SetModelCooldown(ctx, created.ID, "model-1", cooldownUntil); err != nil {
		t.Fatalf("设置模型冷却失败: %v", err)
	}
	storedBefore, err := store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatalf("查询启用前渠道失败: %v", err)
	}
	keysBefore, err := store.GetAPIKeys(ctx, created.ID)
	if err != nil {
		t.Fatalf("查询启用前 Key 失败: %v", err)
	}
	modelCooldownsBefore, err := store.GetAllModelCooldowns(ctx)
	if err != nil {
		t.Fatalf("查询启用前模型冷却失败: %v", err)
	}
	if storedBefore.CooldownUntil <= time.Now().Unix() || len(keysBefore) != 1 ||
		keysBefore[0].CooldownUntil <= time.Now().Unix() || len(modelCooldownsBefore[created.ID]) != 1 {
		t.Fatalf("预期启用前存在三层冷却，实际 channel=%+v keys=%+v models=%+v",
			storedBefore, keysBefore, modelCooldownsBefore[created.ID])
	}

	channelPath := "/admin/channels/" + strconv.FormatInt(created.ID, 10)
	beforeCtx, beforeWriter := newTestContext(t, newRequest(http.MethodGet, channelPath, nil))
	server.handleGetChannel(beforeCtx, created.ID)
	if beforeWriter.Code != http.StatusOK {
		t.Fatalf("预热渠道冷却缓存失败: %d body=%s", beforeWriter.Code, beforeWriter.Body.String())
	}

	updateCtx, updateWriter := newTestContext(t, newJSONRequest(t, http.MethodPut, channelPath, map[string]any{
		"enabled": true,
	}))
	updateCtx.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(created.ID, 10)}}
	server.handleUpdateChannel(updateCtx, created.ID)
	if updateWriter.Code != http.StatusOK {
		t.Fatalf("启用渠道失败: %d body=%s", updateWriter.Code, updateWriter.Body.String())
	}

	updated := mustParseAPIResponse[*model.Config](t, updateWriter.Body.Bytes())
	if updated.Data == nil || !updated.Data.Enabled {
		t.Fatalf("预期渠道已启用，实际 data=%+v", updated.Data)
	}

	afterCtx, afterWriter := newTestContext(t, newRequest(http.MethodGet, channelPath, nil))
	server.handleGetChannel(afterCtx, created.ID)
	if afterWriter.Code != http.StatusOK {
		t.Fatalf("启用后查询渠道失败: %d body=%s", afterWriter.Code, afterWriter.Body.String())
	}
	after := mustParseAPIResponse[ChannelWithCooldown](t, afterWriter.Body.Bytes())
	if after.Data.CooldownUntil != nil || after.Data.CooldownRemainingMS > 0 {
		t.Fatalf("预期渠道冷却已清除，实际 cooldown_until=%v cooldown_remaining_ms=%d", after.Data.CooldownUntil, after.Data.CooldownRemainingMS)
	}
	for _, keyCooldown := range after.Data.KeyCooldowns {
		if keyCooldown.CooldownUntil != nil || keyCooldown.CooldownRemainingMS > 0 {
			t.Fatalf("预期 Key 冷却已清除，实际 key_cooldowns=%+v", after.Data.KeyCooldowns)
		}
	}
	if len(after.Data.ModelCooldowns) != 0 {
		t.Fatalf("预期模型冷却已清除，实际 model_cooldowns=%+v", after.Data.ModelCooldowns)
	}

	stored, err := store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatalf("查询启用后渠道失败: %v", err)
	}
	if stored.CooldownUntil != 0 || stored.CooldownDurationMs != 0 {
		t.Fatalf("预期渠道完整冷却状态已清除，实际 cooldown_until=%d duration_ms=%d", stored.CooldownUntil, stored.CooldownDurationMs)
	}
	keys, err := store.GetAPIKeys(ctx, created.ID)
	if err != nil {
		t.Fatalf("查询启用后 Key 失败: %v", err)
	}
	if len(keys) != 1 || keys[0].CooldownUntil != 0 || keys[0].CooldownDurationMs != 0 {
		t.Fatalf("预期 Key 完整冷却状态已清除，实际 keys=%+v", keys)
	}
}

func TestHandleUpdateChannel_TogglesModelDisabledWithoutChangingChannel(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	created, err := store.CreateConfig(ctx, &model.Config{
		Name:     "model-toggle",
		URLs:     model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority: 10,
		ModelEntries: []model.ModelEntry{
			{Model: "keep-on", RedirectModel: "keep-on"},
			{Model: "toggle-me", RedirectModel: "toggle-me"},
		},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	channelPath := "/admin/channels/" + strconv.FormatInt(created.ID, 10)
	disableCtx, disableWriter := newTestContext(t, newJSONRequest(t, http.MethodPut, channelPath, map[string]any{
		"model":    "toggle-me",
		"disabled": true,
	}))
	server.handleUpdateChannel(disableCtx, created.ID)
	if disableWriter.Code != http.StatusOK {
		t.Fatalf("禁用模型失败: %d body=%s", disableWriter.Code, disableWriter.Body.String())
	}

	stored, err := store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatalf("查询渠道失败: %v", err)
	}
	if !stored.Enabled {
		t.Fatal("禁用模型不应关闭渠道")
	}
	disabledByName := map[string]bool{}
	for _, entry := range stored.ModelEntries {
		disabledByName[entry.Model] = entry.Disabled
	}
	if disabledByName["toggle-me"] != true || disabledByName["keep-on"] {
		t.Fatalf("模型禁用状态=%v, want toggle-me=true keep-on=false", disabledByName)
	}

	enableCtx, enableWriter := newTestContext(t, newJSONRequest(t, http.MethodPut, channelPath, map[string]any{
		"model":    "TOGGLE-ME",
		"disabled": false,
	}))
	server.handleUpdateChannel(enableCtx, created.ID)
	if enableWriter.Code != http.StatusOK {
		t.Fatalf("启用模型失败: %d body=%s", enableWriter.Code, enableWriter.Body.String())
	}
	stored, err = store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatalf("再次查询渠道失败: %v", err)
	}
	for _, entry := range stored.ModelEntries {
		if entry.Disabled {
			t.Fatalf("预期模型已全部启用，实际 %+v", stored.ModelEntries)
		}
	}

	missingCtx, missingWriter := newTestContext(t, newJSONRequest(t, http.MethodPut, channelPath, map[string]any{
		"model":    "not-on-channel",
		"disabled": true,
	}))
	server.handleUpdateChannel(missingCtx, created.ID)
	if missingWriter.Code != http.StatusNotFound {
		t.Fatalf("缺失模型期望 404，实际 %d body=%s", missingWriter.Code, missingWriter.Body.String())
	}
}

func TestHandleAPIKeyToggleRejectsMissingOrNegativeKeyIndex(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	created, err := store.CreateConfig(ctx, &model.Config{
		Name:         "toggle-validation",
		URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID:   created.ID,
		KeyIndex:    0,
		APIKey:      "sk-validation",
		KeyStrategy: model.KeyStrategySequential,
	}}); err != nil {
		t.Fatalf("创建测试 key 失败: %v", err)
	}

	tests := []struct {
		name string
		body map[string]any
	}{
		{name: "缺失 key_index", body: map[string]any{}},
		{name: "负数 key_index", body: map[string]any{"key_index": -1}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/1/key-disable", tt.body))
			c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(created.ID, 10)}}

			server.HandleAPIKeyDisable(c)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("期望状态码 %d，实际 %d，响应体: %s", http.StatusBadRequest, w.Code, w.Body.String())
			}

			key, err := store.GetAPIKey(ctx, created.ID, 0)
			if err != nil {
				t.Fatalf("查询 key 失败: %v", err)
			}
			if key.Disabled {
				t.Fatalf("非法请求不应禁用 key_index=0")
			}
		})
	}
}

func TestHandleAPIKeyToggleInvalidatesKeyCooldownCache(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.channelCache = storage.NewChannelCache(store, time.Minute)

	ctx := context.Background()
	created, err := store.CreateConfig(ctx, &model.Config{
		Name:         "toggle-cache",
		URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-cooling", KeyStrategy: model.KeyStrategySequential},
		{ChannelID: created.ID, KeyIndex: 1, APIKey: "sk-healthy", KeyStrategy: model.KeyStrategySequential},
	}); err != nil {
		t.Fatalf("创建测试 keys 失败: %v", err)
	}
	if err := store.SetKeyCooldown(ctx, created.ID, 0, time.Now().Add(2*time.Minute)); err != nil {
		t.Fatalf("设置 key 冷却失败: %v", err)
	}

	cached, err := server.getAllKeyCooldowns(ctx)
	if err != nil {
		t.Fatalf("预热 key 冷却缓存失败: %v", err)
	}
	if _, ok := cached[created.ID][0]; !ok {
		t.Fatalf("预期 key_index=0 冷却被缓存，实际: %#v", cached)
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/1/key-disable", map[string]any{"key_index": 0}))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(created.ID, 10)}}
	server.HandleAPIKeyDisable(c)
	if w.Code != http.StatusOK {
		t.Fatalf("禁用 key 失败: %d body=%s", w.Code, w.Body.String())
	}

	fresh, err := server.getAllKeyCooldowns(ctx)
	if err != nil {
		t.Fatalf("重新读取 key 冷却失败: %v", err)
	}
	if keyMap := fresh[created.ID]; keyMap != nil {
		if _, ok := keyMap[0]; ok {
			t.Fatalf("禁用 key 后冷却缓存仍包含 key_index=0: %#v", fresh)
		}
	}
}

func TestHandleAPIKeyDisableClearsAutomaticEmptyScope(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	created, err := store.CreateConfig(ctx, &model.Config{
		Name:         "manual-disable-empty-scope",
		URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "model-1"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID:       created.ID,
		KeyIndex:        0,
		APIKey:          "sk-auto-empty",
		ModelScopeEmpty: true,
		Disabled:        true,
		KeyStrategy:     model.KeyStrategySequential,
	}}); err != nil {
		t.Fatalf("创建测试 key 失败: %v", err)
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/1/key-disable", map[string]any{"key_index": 0}))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(created.ID, 10)}}
	server.HandleAPIKeyDisable(c)
	if w.Code != http.StatusOK {
		t.Fatalf("手动禁用 key 失败: %d body=%s", w.Code, w.Body.String())
	}

	key, err := store.GetAPIKey(ctx, created.ID, 0)
	if err != nil {
		t.Fatalf("查询 key 失败: %v", err)
	}
	if !key.Disabled || key.ModelScopeEmpty {
		t.Fatalf("手动禁用应清除自动空作用域标记: %+v", key)
	}
	if available := availableModelFetchAPIKeys([]*model.APIKey{key}, time.Now()); len(available) != 0 {
		t.Fatalf("手动禁用 key 不应参与模型探测: %+v", available)
	}
}

func TestHandleUpdateChannelPreservesDisabledKeysWhenRebuilding(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	created, err := store.CreateConfig(ctx, &model.Config{
		Name:         "preserve-disabled",
		URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-disabled", KeyStrategy: model.KeyStrategySequential},
		{ChannelID: created.ID, KeyIndex: 1, APIKey: "sk-live", KeyStrategy: model.KeyStrategySequential},
	}); err != nil {
		t.Fatalf("创建测试 keys 失败: %v", err)
	}
	if err := store.SetAPIKeyDisabled(ctx, created.ID, 0, true); err != nil {
		t.Fatalf("禁用测试 key 失败: %v", err)
	}

	payload := ChannelRequest{
		Name:     "preserve-disabled",
		APIKey:   "sk-live,sk-disabled,sk-new",
		URLs:     model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority: 10,
		Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
		Enabled:  true,
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPut, "/admin/channels/"+strconv.FormatInt(created.ID, 10), payload))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(created.ID, 10)}}
	server.handleUpdateChannel(c, created.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("更新渠道失败: %d body=%s", w.Code, w.Body.String())
	}

	keys, err := store.GetAPIKeys(ctx, created.ID)
	if err != nil {
		t.Fatalf("查询更新后 keys 失败: %v", err)
	}
	if len(keys) != 3 {
		t.Fatalf("期望 3 个 key，实际 %d", len(keys))
	}
	assertKey := func(pos int, value string, disabled bool) {
		t.Helper()
		if keys[pos].KeyIndex != pos || keys[pos].APIKey != value || keys[pos].Disabled != disabled {
			t.Fatalf("keys[%d] = {index:%d api_key:%q disabled:%v}, want {index:%d api_key:%q disabled:%v}",
				pos, keys[pos].KeyIndex, keys[pos].APIKey, keys[pos].Disabled, pos, value, disabled)
		}
	}
	assertKey(0, "sk-live", false)
	assertKey(1, "sk-disabled", true)
	assertKey(2, "sk-new", false)
}

func TestHandleChannelAPIKeyNotesCreateReadAndUpdate(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	createPayload := ChannelRequest{
		Name: "key-notes",
		URLs: model.ChannelURLs{{URL: "https://api.example.com"}},
		APIKeys: []ChannelAPIKeyRequest{
			{APIKey: "sk-primary", Note: "primary", AllowedModels: []string{"model-1"}, DetectedModels: []string{"model-1"}},
			{APIKey: "sk-backup", Note: "backup"},
		},
		Priority: 10,
		Models:   []model.ModelEntry{{Model: "model-1"}},
		Enabled:  true,
	}

	createCtx, createW := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels", createPayload))
	server.handleCreateChannel(createCtx)
	if createW.Code != http.StatusCreated {
		t.Fatalf("create channel status=%d body=%s", createW.Code, createW.Body.String())
	}
	createResp := mustParseAPIResponse[*model.Config](t, createW.Body.Bytes())
	if createResp.Data == nil {
		t.Fatalf("create response missing channel: %s", createW.Body.String())
	}
	channelID := createResp.Data.ID

	readCtx, readW := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/"+strconv.FormatInt(channelID, 10)+"/keys", nil))
	server.handleGetChannelKeys(readCtx, channelID)
	if readW.Code != http.StatusOK {
		t.Fatalf("get keys status=%d body=%s", readW.Code, readW.Body.String())
	}
	readResp := mustParseAPIResponse[[]*model.APIKey](t, readW.Body.Bytes())
	if len(readResp.Data) != 2 || readResp.Data[0].Note != "primary" || readResp.Data[1].Note != "backup" {
		t.Fatalf("created key notes = %#v, want primary/backup", readResp.Data)
	}
	if !slices.Equal(readResp.Data[0].AllowedModels, []string{"model-1"}) || len(readResp.Data[1].AllowedModels) != 0 {
		t.Fatalf("created key model scopes = %#v, want [model-1]/unrestricted", readResp.Data)
	}
	if !slices.Equal(readResp.Data[0].DetectedModels, []string{"model-1"}) || len(readResp.Data[1].DetectedModels) != 0 {
		t.Fatalf("created key detected targets = %#v", readResp.Data)
	}

	updatePayload := ChannelRequest{
		Name: "key-notes",
		URLs: model.ChannelURLs{{URL: "https://api.example.com"}},
		APIKeys: []ChannelAPIKeyRequest{
			{APIKey: "sk-primary", Note: "primary-renamed"},
			{APIKey: "sk-backup", Note: "backup-renamed", AllowedModels: []string{"model-1"}, DetectedModels: []string{"model-1"}},
		},
		Priority: 10,
		Models:   []model.ModelEntry{{Model: "model-1"}},
		Enabled:  true,
	}
	updateCtx, updateW := newTestContext(t, newJSONRequest(t, http.MethodPut, "/admin/channels/"+strconv.FormatInt(channelID, 10), updatePayload))
	updateCtx.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channelID, 10)}}
	server.handleUpdateChannel(updateCtx, channelID)
	if updateW.Code != http.StatusOK {
		t.Fatalf("update channel status=%d body=%s", updateW.Code, updateW.Body.String())
	}

	keys, err := store.GetAPIKeys(ctx, channelID)
	if err != nil {
		t.Fatalf("get keys after update: %v", err)
	}
	if len(keys) != 2 {
		t.Fatalf("len(keys)=%d, want 2", len(keys))
	}
	if keys[0].APIKey != "sk-primary" || keys[0].Note != "primary-renamed" {
		t.Fatalf("keys[0]=%+v, want sk-primary with updated note", keys[0])
	}
	if keys[1].APIKey != "sk-backup" || keys[1].Note != "backup-renamed" {
		t.Fatalf("keys[1]=%+v, want sk-backup with updated note", keys[1])
	}
	if !slices.Equal(keys[0].AllowedModels, []string{"model-1"}) || !slices.Equal(keys[1].AllowedModels, []string{"model-1"}) {
		t.Fatalf("key model scopes after omitted/explicit update = [%v, %v]", keys[0].AllowedModels, keys[1].AllowedModels)
	}
	if !slices.Equal(keys[0].DetectedModels, []string{"model-1"}) || !slices.Equal(keys[1].DetectedModels, []string{"model-1"}) {
		t.Fatalf("key detected targets after omitted/explicit update = [%v, %v]", keys[0].DetectedModels, keys[1].DetectedModels)
	}

	legacyUpdate := ChannelRequest{
		Name:     "key-notes",
		APIKey:   "sk-primary,sk-backup",
		URLs:     model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority: 10,
		Models:   []model.ModelEntry{{Model: "model-1"}},
		Enabled:  true,
	}
	legacyCtx, legacyW := newTestContext(t, newJSONRequest(t, http.MethodPut, "/admin/channels/"+strconv.FormatInt(channelID, 10), legacyUpdate))
	legacyCtx.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channelID, 10)}}
	server.handleUpdateChannel(legacyCtx, channelID)
	if legacyW.Code != http.StatusOK {
		t.Fatalf("legacy update status=%d body=%s", legacyW.Code, legacyW.Body.String())
	}
	keys, err = store.GetAPIKeys(ctx, channelID)
	if err != nil {
		t.Fatalf("get keys after legacy update: %v", err)
	}
	if !slices.Equal(keys[0].AllowedModels, []string{"model-1"}) || !slices.Equal(keys[1].AllowedModels, []string{"model-1"}) {
		t.Fatalf("legacy update cleared model scopes: [%v, %v]", keys[0].AllowedModels, keys[1].AllowedModels)
	}
	if !slices.Equal(keys[0].DetectedModels, []string{"model-1"}) || !slices.Equal(keys[1].DetectedModels, []string{"model-1"}) {
		t.Fatalf("legacy update cleared detected targets: [%v, %v]", keys[0].DetectedModels, keys[1].DetectedModels)
	}

	clearPayload := map[string]any{
		"name": "key-notes",
		"api_keys": []map[string]any{
			{"api_key": "sk-primary", "allowed_models": []string{}, "detected_models": []string{}},
			{"api_key": "sk-backup"},
		},
		"urls":     model.ChannelURLs{{URL: "https://api.example.com"}},
		"priority": 10,
		"models":   []model.ModelEntry{{Model: "model-1"}},
		"enabled":  true,
	}
	clearCtx, clearW := newTestContext(t, newJSONRequest(t, http.MethodPut, "/admin/channels/"+strconv.FormatInt(channelID, 10), clearPayload))
	clearCtx.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channelID, 10)}}
	server.handleUpdateChannel(clearCtx, channelID)
	if clearW.Code != http.StatusOK {
		t.Fatalf("explicit clear status=%d body=%s", clearW.Code, clearW.Body.String())
	}
	keys, err = store.GetAPIKeys(ctx, channelID)
	if err != nil {
		t.Fatalf("get keys after explicit clear: %v", err)
	}
	if len(keys[0].AllowedModels) != 0 || !slices.Equal(keys[1].AllowedModels, []string{"model-1"}) {
		t.Fatalf("explicit clear result = [%v, %v]", keys[0].AllowedModels, keys[1].AllowedModels)
	}
	if len(keys[0].DetectedModels) != 0 || !slices.Equal(keys[1].DetectedModels, []string{"model-1"}) {
		t.Fatalf("explicit clear detected targets = [%v, %v]", keys[0].DetectedModels, keys[1].DetectedModels)
	}
}

func TestHandleUpdateChannelDisablesEmptiedScopeWhenRebuildingKeys(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	created, err := store.CreateConfig(ctx, &model.Config{
		Name: "scope-rebuild", URLs: model.ChannelURLs{{URL: "https://api.example.com"}}, Enabled: true,
		ModelEntries: []model.ModelEntry{{Model: "model-a"}, {Model: "model-b"}},
	})
	if err != nil {
		t.Fatalf("CreateConfig: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-scoped", AllowedModels: []string{"model-b"},
	}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch: %v", err)
	}

	payload := map[string]any{
		"name": "scope-rebuild",
		"urls": model.ChannelURLs{{URL: "https://api.example.com"}},
		"api_keys": []map[string]any{
			// The editor is stale and still submits the deleted model. The
			// backend must prune it before rebuilding the key rows.
			{"api_key": "sk-scoped", "allowed_models": []string{"model-b"}},
			{"api_key": "sk-new", "allowed_models": []string{}},
		},
		"models":  []model.ModelEntry{{Model: "model-a"}},
		"enabled": true,
	}
	requestPath := "/admin/channels/" + strconv.FormatInt(created.ID, 10)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPut, requestPath, payload))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(created.ID, 10)}}
	server.handleUpdateChannel(c, created.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", w.Code, w.Body.String())
	}

	keys, err := store.GetAPIKeys(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetAPIKeys: %v", err)
	}
	if len(keys) != 2 || !keys[0].Disabled || keys[1].Disabled {
		t.Fatalf("rebuilt keys=%+v, want emptied existing scope disabled and new unrestricted key enabled", keys)
	}

	// An automatically disabled empty-scope key can be explicitly enabled as
	// unrestricted access without rebuilding the channel.
	enableCtx, enableW := newTestContext(t, newJSONRequest(t, http.MethodPost,
		"/admin/channels/"+strconv.FormatInt(created.ID, 10)+"/key-enable",
		map[string]any{"key_index": 0}))
	enableCtx.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(created.ID, 10)}}
	server.HandleAPIKeyEnable(enableCtx)
	if enableW.Code != http.StatusOK {
		t.Fatalf("enable empty-scope key status=%d body=%s, want 200", enableW.Code, enableW.Body.String())
	}
	keys, err = store.GetAPIKeys(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetAPIKeys after direct enable: %v", err)
	}
	if len(keys) != 2 || keys[0].Disabled || keys[0].ModelScopeEmpty || len(keys[0].AllowedModels) != 0 || !keys[0].AllowsModel("model-a") {
		t.Fatalf("direct enable result=%+v, want first key enabled and unrestricted", keys)
	}

	// Explicitly clearing the scope means unrestricted access and must restore
	// a key that was disabled only by the automatic empty-scope transition.
	allowAllPayload := map[string]any{
		"name": "scope-rebuild",
		"urls": model.ChannelURLs{{URL: "https://api.example.com"}},
		"api_keys": []map[string]any{
			{"api_key": "sk-scoped", "allowed_models": []string{}, "model_scope_empty": false},
			{"api_key": "sk-new", "allowed_models": []string{}, "model_scope_empty": false},
		},
		"models":  []model.ModelEntry{{Model: "model-a"}},
		"enabled": true,
	}
	allowAllCtx, allowAllW := newTestContext(t, newJSONRequest(t, http.MethodPut, requestPath, allowAllPayload))
	allowAllCtx.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(created.ID, 10)}}
	server.handleUpdateChannel(allowAllCtx, created.ID)
	if allowAllW.Code != http.StatusOK {
		t.Fatalf("allow-all update status=%d body=%s", allowAllW.Code, allowAllW.Body.String())
	}
	keys, err = store.GetAPIKeys(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetAPIKeys after allow-all: %v", err)
	}
	if len(keys) != 2 || keys[0].Disabled || keys[0].ModelScopeEmpty || !keys[0].AllowsModel("model-a") {
		t.Fatalf("allow-all scope result=%+v, want first key enabled and unrestricted", keys)
	}
}

func TestHandleUpdateChannel_APIKeyAllowedModelsFailureIsReturned(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	created, err := store.CreateConfig(ctx, &model.Config{
		Name:         "scope-update-failure",
		URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "model-1"}, {Model: "model-2"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("create config: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-primary", AllowedModels: []string{"model-1"},
	}}); err != nil {
		t.Fatalf("create API key: %v", err)
	}
	server.store = &failAPIKeyAllowedModelsStore{Store: store}

	payload := map[string]any{
		"name": "scope-update-failure",
		"api_keys": []map[string]any{{
			"api_key": "sk-primary", "allowed_models": []string{"model-2"},
		}},
		"urls":     model.ChannelURLs{{URL: "https://api.example.com"}},
		"priority": 10,
		"models":   []model.ModelEntry{{Model: "model-1"}, {Model: "model-2"}},
		"enabled":  true,
	}
	updateCtx, updateW := newTestContext(t, newJSONRequest(t, http.MethodPut, "/admin/channels/"+strconv.FormatInt(created.ID, 10), payload))
	updateCtx.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(created.ID, 10)}}
	server.handleUpdateChannel(updateCtx, created.ID)
	if updateW.Code != http.StatusInternalServerError {
		t.Fatalf("update status=%d body=%s, want 500", updateW.Code, updateW.Body.String())
	}
	keys, err := store.GetAPIKeys(ctx, created.ID)
	if err != nil {
		t.Fatalf("get keys: %v", err)
	}
	if len(keys) != 1 || !slices.Equal(keys[0].AllowedModels, []string{"model-1"}) {
		t.Fatalf("persisted model scope after failed update=%v, want [model-1]", keys)
	}
}

func TestHandleUpdateChannel_PrunesURLSelectorState(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.urlSelector = NewURLSelector()

	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "update-prune",
		URLs:         channelURLsForTest("https://old-1.example.com", "https://keep.example.com"),
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "m1", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID:   cfg.ID,
		KeyIndex:    0,
		APIKey:      "sk-update-prune",
		KeyStrategy: model.KeyStrategySequential,
	}}); err != nil {
		t.Fatalf("创建测试 key 失败: %v", err)
	}

	// 另一渠道状态，用于验证不会被误删
	otherCfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "other-channel",
		URLs:         model.ChannelURLs{{URL: "https://other.example.com"}},
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "m1", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建其他渠道失败: %v", err)
	}

	server.urlSelector.RecordLatency(cfg.ID, "https://old-1.example.com", 20*time.Millisecond)
	server.urlSelector.RecordLatency(cfg.ID, "https://keep.example.com", 30*time.Millisecond)
	server.urlSelector.CooldownURL(cfg.ID, "https://old-1.example.com")
	server.urlSelector.RecordLatency(otherCfg.ID, "https://other.example.com", 40*time.Millisecond)

	payload := ChannelRequest{
		Name:     "update-prune",
		APIKey:   "sk-update-prune",
		URLs:     channelURLsForTest("https://keep.example.com", "https://new.example.com"),
		Priority: 11,
		Models:   []model.ModelEntry{{Model: "m1", RedirectModel: ""}},
		Enabled:  true,
	}
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPut, "/admin/channels/"+strconv.FormatInt(cfg.ID, 10), payload))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(cfg.ID, 10)}}
	server.handleUpdateChannel(c, cfg.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	if _, ok := server.urlSelector.latencies[urlKey{channelID: cfg.ID, url: "https://old-1.example.com"}]; ok {
		t.Fatalf("expected old url latency state removed after update")
	}
	if _, ok := server.urlSelector.cooldowns[urlKey{channelID: cfg.ID, url: "https://old-1.example.com"}]; ok {
		t.Fatalf("expected old url cooldown state removed after update")
	}
	if _, ok := server.urlSelector.latencies[urlKey{channelID: cfg.ID, url: "https://keep.example.com"}]; !ok {
		t.Fatalf("expected kept url latency state preserved after update")
	}
	if _, ok := server.urlSelector.latencies[urlKey{channelID: otherCfg.ID, url: "https://other.example.com"}]; !ok {
		t.Fatalf("expected other channel state preserved")
	}
}

func TestHandleUpdateChannel_CleansOrphanedURLDisabledState(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.urlSelector = NewURLSelector()

	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "update-url-state",
		URLs:         channelURLsForTest("https://old-state.example.com", "https://keep-state.example.com"),
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "m1", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID:   cfg.ID,
		KeyIndex:    0,
		APIKey:      "sk-update-url-state",
		KeyStrategy: model.KeyStrategySequential,
	}}); err != nil {
		t.Fatalf("创建测试 key 失败: %v", err)
	}

	otherCfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "other-url-state",
		URLs:         model.ChannelURLs{{URL: "https://other-state.example.com"}},
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "m1", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建其他渠道失败: %v", err)
	}

	if err := store.SetURLDisabled(ctx, cfg.ID, "https://old-state.example.com", true); err != nil {
		t.Fatalf("禁用旧 URL 失败: %v", err)
	}
	if err := store.SetURLDisabled(ctx, cfg.ID, "https://keep-state.example.com", true); err != nil {
		t.Fatalf("禁用保留 URL 失败: %v", err)
	}
	if err := store.SetURLDisabled(ctx, otherCfg.ID, "https://other-state.example.com", true); err != nil {
		t.Fatalf("禁用其他渠道 URL 失败: %v", err)
	}

	payload := ChannelRequest{
		Name:     "update-url-state",
		APIKey:   "sk-update-url-state",
		URLs:     channelURLsForTest("https://keep-state.example.com", "https://new-state.example.com"),
		Priority: 11,
		Models:   []model.ModelEntry{{Model: "m1", RedirectModel: ""}},
		Enabled:  true,
	}
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPut, "/admin/channels/"+strconv.FormatInt(cfg.ID, 10), payload))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(cfg.ID, 10)}}
	server.handleUpdateChannel(c, cfg.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	disabledURLs, err := store.LoadDisabledURLs(ctx)
	if err != nil {
		t.Fatalf("加载禁用 URL 状态失败: %v", err)
	}
	if slices.Contains(disabledURLs[cfg.ID], "https://old-state.example.com") {
		t.Fatalf("期望渠道更新后旧 URL 禁用状态被清理")
	}
	if !slices.Contains(disabledURLs[cfg.ID], "https://keep-state.example.com") {
		t.Fatalf("期望保留 URL 的禁用状态仍存在")
	}
	if !slices.Contains(disabledURLs[otherCfg.ID], "https://other-state.example.com") {
		t.Fatalf("期望其他渠道禁用状态不受影响")
	}
}

// TestHandleDeleteChannel 测试删除渠道
func TestHandleDeleteChannel(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// 创建测试渠道
	cfg := &model.Config{
		Name:         "To-Be-Deleted",
		URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority:     50,
		ModelEntries: []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
		Enabled:      true,
	}
	created, err := store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	other, err := store.CreateConfig(ctx, &model.Config{
		Name:    "Still-Available",
		URLs:    model.ChannelURLs{{URL: "https://other.example.com"}},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("创建其他渠道失败: %v", err)
	}
	const tokenHash = "delete-channel-token-hash"
	authToken := &model.AuthToken{
		Token:                  tokenHash,
		Description:            "delete channel restriction reload",
		IsActive:               true,
		AllowedChannelIDs:      []int64{created.ID},
		ChannelRestrictionMode: model.ChannelRestrictionModeAllow,
	}
	if err := store.CreateAuthToken(ctx, authToken); err != nil {
		t.Fatalf("创建 API 令牌失败: %v", err)
	}
	server.authService = newTestAuthService(t)
	server.authService.store = store
	if err := server.authService.ReloadAuthTokens(); err != nil {
		t.Fatalf("加载 API 令牌失败: %v", err)
	}
	if server.authService.IsChannelAllowed(tokenHash, other.ID) {
		t.Fatal("删除前令牌不应允许其他渠道")
	}

	tests := []struct {
		name           string
		channelID      string
		expectedStatus int
		checkSuccess   bool
	}{
		{
			name:           "成功删除渠道",
			channelID:      strconv.FormatInt(created.ID, 10),
			expectedStatus: http.StatusOK, // Gin测试: c.Status()未写入响应时默认200
			checkSuccess:   true,
		},
		{
			name:           "删除不存在的渠道",
			channelID:      "999",
			expectedStatus: http.StatusNotFound,
			checkSuccess:   false,
		},
		{
			name:           "无效的渠道ID",
			channelID:      "invalid",
			expectedStatus: http.StatusNotFound,
			checkSuccess:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, w := newTestContext(t, newRequest(http.MethodDelete, "/admin/channels/"+tt.channelID, nil))
			c.Params = gin.Params{{Key: "id", Value: tt.channelID}}

			// 从Params中解析ID并调用
			id, _ := strconv.ParseInt(tt.channelID, 10, 64)
			server.handleDeleteChannel(c, id)

			if w.Code != tt.expectedStatus {
				t.Errorf("期望状态码%d，实际%d，响应体: %s", tt.expectedStatus, w.Code, w.Body.String())
			}

			if tt.checkSuccess {
				_, err := store.GetConfig(ctx, created.ID)
				if err == nil {
					t.Error("渠道应该已被删除")
				}
				storedToken, err := store.GetAuthToken(ctx, authToken.ID)
				if err != nil {
					t.Fatalf("读取 API 令牌失败: %v", err)
				}
				if len(storedToken.AllowedChannelIDs) != 0 {
					t.Fatalf("删除后 allowed_channel_ids=%v，期望为空", storedToken.AllowedChannelIDs)
				}
				if storedToken.IsActive {
					t.Fatal("删除唯一白名单渠道后令牌应被禁用")
				}
				if server.authService.IsTokenActive(tokenHash) {
					t.Fatal("删除后热更新未生效：被禁用令牌仍在鉴权缓存中")
				}
			}
		})
	}
}

func TestHandleDeleteChannel_RemovesURLSelectorState(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.urlSelector = NewURLSelector()

	ctx := context.Background()
	targetCfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "delete-prune-target",
		URLs:         channelURLsForTest("https://target-1.example.com", "https://target-2.example.com"),
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "m1", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建目标渠道失败: %v", err)
	}
	otherCfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "delete-prune-other",
		URLs:         model.ChannelURLs{{URL: "https://other.example.com"}},
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "m1", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建其他渠道失败: %v", err)
	}

	server.urlSelector.RecordLatency(targetCfg.ID, "https://target-1.example.com", 10*time.Millisecond)
	server.urlSelector.RecordLatency(targetCfg.ID, "https://target-2.example.com", 20*time.Millisecond)
	server.urlSelector.CooldownURL(targetCfg.ID, "https://target-1.example.com")
	server.urlSelector.RecordLatency(otherCfg.ID, "https://other.example.com", 30*time.Millisecond)

	c, w := newTestContext(t, newRequest(http.MethodDelete, "/admin/channels/"+strconv.FormatInt(targetCfg.ID, 10), nil))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(targetCfg.ID, 10)}}
	server.handleDeleteChannel(c, targetCfg.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	for key := range server.urlSelector.latencies {
		if key.channelID == targetCfg.ID {
			t.Fatalf("expected deleted channel latency state removed, found key=%+v", key)
		}
	}
	for key := range server.urlSelector.cooldowns {
		if key.channelID == targetCfg.ID {
			t.Fatalf("expected deleted channel cooldown state removed, found key=%+v", key)
		}
	}
	if _, ok := server.urlSelector.latencies[urlKey{channelID: otherCfg.ID, url: "https://other.example.com"}]; !ok {
		t.Fatalf("expected other channel state preserved")
	}
}

// TestHandleGetChannelKeys 测试获取渠道的API Keys
func TestHandleGetChannelKeys(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// 创建测试渠道
	cfg := &model.Config{
		Name:         "Test-Keys-Channel",
		URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority:     100,
		ModelEntries: []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
		Enabled:      true,
	}
	created, err := store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	// 创建多个API Keys
	keys := make([]*model.APIKey, 3)
	for i := range 3 {
		keys[i] = &model.APIKey{
			ChannelID:   created.ID,
			KeyIndex:    i,
			APIKey:      "sk-test-key-" + string(rune('0'+i)),
			KeyStrategy: model.KeyStrategySequential,
		}
	}
	if err = store.CreateAPIKeysBatch(ctx, keys); err != nil {
		t.Fatalf("批量创建API Keys失败: %v", err)
	}

	// 测试获取Keys
	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/1/keys", nil))
	c.Params = gin.Params{{Key: "id", Value: "1"}}

	// 从Params中解析ID并调用
	id, _ := strconv.ParseInt("1", 10, 64)
	server.handleGetChannelKeys(c, id)

	if w.Code != http.StatusOK {
		t.Errorf("期望状态码200，实际%d", w.Code)
	}

	var resp struct {
		Success bool            `json:"success"`
		Data    []*model.APIKey `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &resp)

	if !resp.Success {
		t.Error("期望success=true")
	}

	if len(resp.Data) != 3 {
		t.Errorf("期望3个API Keys，实际%d个", len(resp.Data))
	}

	// 验证Keys按KeyIndex排序
	for i, key := range resp.Data {
		if key.KeyIndex != i {
			t.Errorf("Keys应该按KeyIndex排序，位置%d期望KeyIndex=%d，实际%d", i, i, key.KeyIndex)
		}
	}
}

// TestChannelRequestValidate 测试ChannelRequest验证
func TestChannelRequestValidate(t *testing.T) {
	tests := []struct {
		name            string
		req             ChannelRequest
		wantError       bool
		errorMsg        string
		expectNormalize string // URL 标准化后的期望值
	}{
		{
			name: "有效请求",
			req: ChannelRequest{
				Name:     "Valid-Channel",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://api.com"}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError: false,
		},
		{
			name: "URL为空",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "  "}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError: true,
			errorMsg:  "urls[0].url cannot be empty",
		},
		{
			name: "URL缺少scheme",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "api.com"}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError: true,
			errorMsg:  "urls[0]: invalid url: \"api.com\"",
		},
		{
			name: "URL scheme非法",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "ftp://api.com"}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError: true,
			errorMsg:  "urls[0]: invalid url scheme: \"ftp\" (allowed: http, https)",
		},
		{
			name: "URL包含userinfo",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://user:pass@api.com"}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError: true,
			errorMsg:  "urls[0]: url must not contain user info",
		},
		{
			name: "URL包含query",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://api.com?x=1"}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError: true,
			errorMsg:  "urls[0]: url must not contain query or fragment",
		},
		{
			name: "URL包含fragment",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://api.com#x"}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError: true,
			errorMsg:  "urls[0]: url must not contain query or fragment",
		},
		{
			name: "URL以#结尾保留完整地址标记",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://api.com", Exact: true}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError:       false,
			expectNormalize: "https://api.com#",
		},
		{
			name: "URL包含/v1路径（禁止）",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://api.com/v1"}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError: true,
			errorMsg:  "urls[0]: url should not contain API endpoint path like /v1 (current path: \"/v1\")",
		},
		{
			name: "URL包含/v1/messages路径（禁止）",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://api.com/v1/messages"}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError: true,
			errorMsg:  "urls[0]: url should not contain API endpoint path like /v1 (current path: \"/v1/messages\")",
		},
		{
			name: "URL以#结尾允许显式/v1完整地址",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://api.com/v1/messages", Exact: true}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError:       false,
			expectNormalize: "https://api.com/v1/messages#",
		},
		{
			name: "URL包含/api路径（允许）",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://example.com/api"}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError:       false,
			expectNormalize: "https://example.com/api",
		},
		{
			name: "URL包含/openai路径（允许）",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://example.com/openai/"}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError:       false,
			expectNormalize: "https://example.com/openai",
		},
		{
			name: "URL标准化：去掉trailing slash",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://api.com/"}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError:       false,
			expectNormalize: "https://api.com",
		},
		{
			name: "URL标准化：保留端口号",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://api.com:8080/"}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError:       false,
			expectNormalize: "https://api.com:8080",
		},
		{
			name: "URL标准化：HTTP协议也支持",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "http://api.example.com:8080/"}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError:       false,
			expectNormalize: "http://api.example.com:8080",
		},
		{
			name: "缺少name",
			req: ChannelRequest{
				Name:     "",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://api.com"}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError: true,
			errorMsg:  "name cannot be empty",
		},
		{
			name: "缺少api_key",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "",
				URLs:     model.ChannelURLs{{URL: "https://api.com"}},
				Priority: 100,
				Models:   []model.ModelEntry{{Model: "model-1", RedirectModel: ""}},
			},
			wantError: true,
			errorMsg:  "api_key cannot be empty",
		},
		{
			name: "缺少models",
			req: ChannelRequest{
				Name:     "Test",
				APIKey:   "sk-test",
				URLs:     model.ChannelURLs{{URL: "https://api.com"}},
				Priority: 100,
				Models:   []model.ModelEntry{},
			},
			wantError: true,
			errorMsg:  "models cannot be empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.req.Validate()

			if tt.wantError {
				if err == nil {
					t.Error("期望返回错误，但成功了")
				} else if err.Error() != tt.errorMsg {
					t.Errorf("期望错误消息'%s'，实际'%s'", tt.errorMsg, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("期望成功，但返回错误: %v", err)
				} else {
					// 验证 URL 标准化
					if tt.expectNormalize != "" && tt.req.URLs[0].RuntimeURL() != tt.expectNormalize {
						t.Errorf("URL标准化失败：期望 %q，实际 %q", tt.expectNormalize, tt.req.URLs[0].RuntimeURL())
					}
				}
			}
		})
	}
}

func TestHandleChannelAPIKeyPriorities(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.cooldownManager = cooldown.NewManager(store)
	server.channelManagement = newChannelManagementService(store, func(*model.Config) *http.Client { return server.client })
	server.channelCache = storage.NewChannelCache(store, time.Minute)
	ctx := context.Background()
	priority := -9
	payload := ChannelRequest{
		Name: "key-priorities", URLs: model.ChannelURLs{{URL: "https://api.example.com"}},
		Models: []model.ModelEntry{{Model: "model-1"}}, Enabled: true,
		KeyStrategy: model.KeyStrategyRoundRobin,
		APIKeys:     []ChannelAPIKeyRequest{{APIKey: "sk-default"}, {APIKey: "sk-priority", Priority: &priority}},
	}
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels", payload))
	server.handleCreateChannel(c)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	created := mustParseAPIResponse[*model.Config](t, w.Body.Bytes()).Data
	readKeys := func() []*model.APIKey {
		t.Helper()
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/keys", nil))
		server.handleGetChannelKeys(c, created.ID)
		if w.Code != http.StatusOK {
			t.Fatalf("read: %d %s", w.Code, w.Body.String())
		}
		return mustParseAPIResponse[[]*model.APIKey](t, w.Body.Bytes()).Data
	}
	keys := readKeys()
	if len(keys) != 2 || keys[0].Priority != 0 || keys[1].Priority != -9 {
		t.Fatalf("created priorities: %+v", keys)
	}
	created.CostMultiplier = 2.5 // Legacy channel-level value is no longer authoritative for API keys.
	if _, err := store.UpdateConfig(ctx, created.ID, created); err != nil {
		t.Fatal(err)
	}
	if err := store.SetAPIKeyDisabled(ctx, created.ID, 0, true); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Hour).Truncate(time.Second)
	if err := store.SetKeyCooldown(ctx, created.ID, 1, until); err != nil {
		t.Fatal(err)
	}
	server.InvalidateAPIKeysCache(created.ID)
	_ = readKeys() // Warm the cache before updating priority.
	update := func() {
		t.Helper()
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPut, "/admin/channels", payload))
		server.handleUpdateChannel(c, created.ID)
		if w.Code != http.StatusOK {
			t.Fatalf("update: %d %s", w.Code, w.Body.String())
		}
	}
	payload.KeyStrategy = ""                              // The editor no longer submits the historical field.
	payload.ManagementAccount = &channelManagementInput{} // Browser submits the unchanged management settings.
	priority = 17
	payload.APIKeys[0].Priority = &priority
	payload.APIKeys[1].Priority = nil
	update()
	keys = readKeys()
	if keys[0].KeyStrategy != model.KeyStrategyRoundRobin || keys[1].KeyStrategy != model.KeyStrategyRoundRobin || keys[0].Priority != 17 || keys[1].Priority != -9 || !keys[0].Disabled || keys[1].CooldownUntil != until.Unix() {
		t.Fatalf("priority update lost state or retained stale cache: %+v %+v", keys[0], keys[1])
	}
	priority = 0
	update()
	keys = readKeys()
	if keys[0].Priority != 0 || keys[1].Priority != -9 || keys[1].CooldownUntil != until.Unix() {
		t.Fatalf("explicit zero lost state: %+v %+v", keys[0], keys[1])
	}
	payload.APIKeys = []ChannelAPIKeyRequest{{APIKey: "sk-priority"}, {APIKey: "sk-default"}, {APIKey: "sk-new"}}
	update()
	keys = readKeys()
	if keys[0].Priority != -9 || keys[1].Priority != 0 || keys[2].Priority != 0 || !keys[1].Disabled {
		t.Fatalf("rebuild lost priority/state: %+v", keys)
	}
}

func TestHandleCreateChannelRejectsInvalidKeyPriority(t *testing.T) {
	server, _, cleanup := setupAdminTestServer(t)
	defer cleanup()
	for _, priority := range []any{-100000, 10000000, 1.5, "2"} {
		payload := map[string]any{
			"name": "bad-priority", "urls": []map[string]string{{"url": "https://api.example.com"}},
			"models":   []map[string]string{{"model": "model-1"}},
			"api_keys": []map[string]any{{"api_key": "sk-test", "priority": priority}},
		}
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels", payload))
		server.handleCreateChannel(c)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("priority=%v: status=%d body=%s", priority, w.Code, w.Body.String())
		}
	}
}

func TestHandleChannelWeights(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.cooldownManager = cooldown.NewManager(store)
	server.channelManagement = newChannelManagementService(store, func(*model.Config) *http.Client { return server.client })
	server.channelCache = storage.NewChannelCache(store, time.Minute)
	ctx := context.Background()
	channelWeight, keyWeight := 5, 3
	payload := ChannelRequest{
		Name: "weights", URLs: model.ChannelURLs{{URL: "https://api.example.com"}},
		Models: []model.ModelEntry{{Model: "model-1"}}, Enabled: true, Weight: &channelWeight,
		APIKeys: []ChannelAPIKeyRequest{{APIKey: "sk-a", Weight: &keyWeight}, {APIKey: "sk-b"}},
	}
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels", payload))
	server.handleCreateChannel(c)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	created := mustParseAPIResponse[*model.Config](t, w.Body.Bytes()).Data
	read := func() (*model.Config, []*model.APIKey) {
		t.Helper()
		cfg, err := store.GetConfig(ctx, created.ID)
		if err != nil {
			t.Fatal(err)
		}
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/keys", nil))
		server.handleGetChannelKeys(c, created.ID)
		if w.Code != http.StatusOK {
			t.Fatalf("read keys: %d %s", w.Code, w.Body.String())
		}
		return cfg, mustParseAPIResponse[[]*model.APIKey](t, w.Body.Bytes()).Data
	}
	cfg, keys := read()
	if cfg.Weight != 5 || keys[0].Weight != 3 || keys[1].Weight != 0 {
		t.Fatalf("created weights: channel=%d keys=%+v", cfg.Weight, keys)
	}

	update := func(want int) string {
		t.Helper()
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPut, "/admin/channels", payload))
		server.handleUpdateChannel(c, created.ID)
		if w.Code != want {
			t.Fatalf("update: %d %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}

	// 省略权重保留现值。
	payload.ManagementAccount = &channelManagementInput{} // Browser submits the unchanged management settings.
	payload.Weight = nil
	payload.APIKeys = []ChannelAPIKeyRequest{{APIKey: "sk-a"}, {APIKey: "sk-b"}}
	update(http.StatusOK)
	cfg, keys = read()
	if cfg.Weight != 5 || keys[0].Weight != 3 {
		t.Fatalf("omitted weights not kept: channel=%d keys=%+v", cfg.Weight, keys)
	}

	// 仅改权重不清冷却；显式 0 回到自动。
	until := time.Now().Add(time.Hour).Truncate(time.Second)
	if err := store.SetKeyCooldown(ctx, created.ID, 1, until); err != nil {
		t.Fatal(err)
	}
	if err := store.SetChannelCooldown(ctx, created.ID, until); err != nil {
		t.Fatal(err)
	}
	server.InvalidateAPIKeysCache(created.ID)
	zero, newKeyWeight := 0, 8
	payload.Weight = &zero
	payload.APIKeys = []ChannelAPIKeyRequest{{APIKey: "sk-a", Weight: &zero}, {APIKey: "sk-b", Weight: &newKeyWeight}}
	update(http.StatusOK)
	cfg, keys = read()
	if cfg.Weight != 0 || keys[0].Weight != 0 || keys[1].Weight != 8 || keys[1].CooldownUntil != until.Unix() {
		t.Fatalf("weight-only update: channel=%d keys=%+v %+v", cfg.Weight, keys[0], keys[1])
	}
	channelCooldowns, err := store.GetAllChannelCooldowns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if channelCooldowns[created.ID].Unix() != until.Unix() {
		t.Fatalf("weight-only update cleared channel cooldown: %v", channelCooldowns[created.ID])
	}

	for _, tc := range []struct {
		channel, key *int
	}{{channel: new(-1)}, {channel: new(model.MaxRoutingWeight + 1)}, {key: new(-1)}, {key: new(model.MaxRoutingWeight + 1)}} {
		payload.Weight = tc.channel
		payload.APIKeys = []ChannelAPIKeyRequest{{APIKey: "sk-a", Weight: tc.key}, {APIKey: "sk-b"}}
		if body := update(http.StatusBadRequest); !strings.Contains(body, "weight") {
			t.Fatalf("out-of-range error does not mention weight: %s", body)
		}
	}
}

func TestHandleUpdateChannelOAuthQuotaPassthrough(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{Name: "quota", URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true, OAuthQuotaPassthrough: true, ModelEntries: []model.ModelEntry{{Model: "gpt-5"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		field string
		want  bool
	}{{"", true}, {`,"oauth_quota_passthrough":false`, false}, {`,"oauth_quota_passthrough":true`, true}} {
		body := fmt.Sprintf(`{"name":"quota","api_key":"sk-quota","urls":[{"url":"https://example.com"}],"enabled":true,"models":[{"model":"gpt-5"}]%s}`, tc.field)
		c, w := newTestContext(t, newRequest(http.MethodPut, fmt.Sprintf("/admin/channels/%d", cfg.ID), strings.NewReader(body)))
		c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(cfg.ID, 10)}}
		server.handleUpdateChannel(c, cfg.ID)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		updated, err := store.GetConfig(ctx, cfg.ID)
		if err != nil {
			t.Fatal(err)
		}
		if updated.OAuthQuotaPassthrough != tc.want {
			t.Fatalf("passthrough=%v want %v", updated.OAuthQuotaPassthrough, tc.want)
		}
		editorC, editorW := newTestContext(t, newRequest(http.MethodGet, fmt.Sprintf("/admin/channels/%d/editor", cfg.ID), nil))
		editorC.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(cfg.ID, 10)}}
		server.HandleChannelEditor(editorC)
		editor := mustParseAPIResponse[channelEditorData](t, editorW.Body.Bytes())
		if editor.Data.Channel.OAuthQuotaPassthrough != tc.want {
			t.Fatalf("editor returned wrong quota passthrough: %s", editorW.Body.String())
		}
		listC, listW := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
		server.handleListChannels(listC)
		list := mustParseAPIResponse[[]ChannelWithCooldown](t, listW.Body.Bytes())
		if len(list.Data) != 1 || list.Data[0].OAuthQuotaPassthrough != tc.want {
			t.Fatalf("list did not return actual value: %s", listW.Body.String())
		}
	}
}

func TestHandleChannelModelScopeSource(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	ctx := context.Background()
	models := []model.ModelEntry{{Model: "a"}, {Model: "b"}}
	payload := map[string]any{
		"name": "scope-source", "enabled": true,
		"urls": model.ChannelURLs{{URL: "https://example.com"}}, "models": models,
		"api_keys": []map[string]any{{"api_key": "k", "allowed_models": []string{"a"}, "detected_models": []string{"a"}, "model_scope_auto": true}},
	}
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels", payload))
	server.HandleChannels(c)
	if w.Code != http.StatusOK && w.Code != http.StatusCreated {
		t.Fatalf("create failed: %d %s", w.Code, w.Body.String())
	}
	var created model.Config
	mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &created)
	assertSource := func(want bool) {
		t.Helper()
		keys, err := store.GetAPIKeys(ctx, created.ID)
		if err != nil || len(keys) == 0 {
			t.Fatalf("read keys: %v", err)
		}
		if keys[0].ModelScopeAuto != want {
			t.Fatalf("model_scope_auto=%v, want %v", keys[0].ModelScopeAuto, want)
		}
	}
	assertSource(true)
	for _, tc := range []struct {
		name      string
		key       map[string]any
		appendKey bool
		want      bool
	}{
		{"old client note edit", map[string]any{"api_key": "k", "note": "edited"}, false, true},
		{"old client unchanged scope", map[string]any{"api_key": "k", "allowed_models": []string{"a"}, "detected_models": []string{"a"}}, false, true},
		{"old client manual allowlist", map[string]any{"api_key": "k", "allowed_models": []string{"b"}}, false, false},
		{"explicit discovery", map[string]any{"api_key": "k", "allowed_models": []string{"a"}, "detected_models": []string{"a"}, "model_scope_auto": true}, false, true},
		{"old client rebuild", map[string]any{"api_key": "k"}, true, true},
		{"explicit manual with same range", map[string]any{"api_key": "k", "model_scope_auto": false}, true, false},
		{"discovery with same range", map[string]any{"api_key": "k", "model_scope_auto": true}, true, true},
		{"old client upstream range edit", map[string]any{"api_key": "k", "detected_models": []string{"b"}}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys := []map[string]any{tc.key}
			if tc.appendKey {
				keys = append(keys, map[string]any{"api_key": "new"})
			}
			payload["api_keys"] = keys
			path := "/admin/channels/" + strconv.FormatInt(created.ID, 10)
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPut, path, payload))
			c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(created.ID, 10)}}
			server.HandleChannelByID(c)
			if w.Code != http.StatusOK {
				t.Fatalf("update failed: %d %s", w.Code, w.Body.String())
			}
			assertSource(tc.want)
		})
	}
}

func TestChannelKeyWriteFailureRollsBackChannelAndKeys(t *testing.T) {
	for _, update := range []bool{false, true} {
		t.Run(fmt.Sprintf("update=%v", update), func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			ctx := context.Background()
			var original *model.Config
			var originalKey *model.APIKey
			if update {
				var err error
				original, err = store.CreateConfig(ctx, &model.Config{Name: "original", URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true, ModelEntries: []model.ModelEntry{{Model: "a"}}})
				if err != nil {
					t.Fatal(err)
				}
				if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: original.ID, KeyIndex: 0, APIKey: "old-key", Disabled: true, CooldownUntil: 12345}}); err != nil {
					t.Fatal(err)
				}
				originalKey, err = store.GetAPIKey(ctx, original.ID, 0)
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.(*sqlstore.SQLStore).ExecContext(ctx, `CREATE TRIGGER reject_key BEFORE INSERT ON api_keys WHEN NEW.api_key = 'reject-key' BEGIN SELECT RAISE(FAIL, 'injected key insert failure'); END`); err != nil {
				t.Fatal(err)
			}
			// Force failure in the second insert batch, after the first batch wrote rows.
			keys := make([]map[string]any, 101)
			for i := range keys {
				keys[i] = map[string]any{"api_key": fmt.Sprintf("new-key-%d", i)}
			}
			keys[100]["api_key"] = "reject-key"
			payload := map[string]any{"name": "changed", "urls": []map[string]any{{"url": "https://example.com"}}, "models": []map[string]any{{"model": "b"}}, "api_keys": keys, "enabled": true}
			method, path := http.MethodPost, "/admin/channels"
			if update {
				method, path = http.MethodPut, fmt.Sprintf("/admin/channels/%d", original.ID)
			}
			c, w := newTestContext(t, newJSONRequest(t, method, path, payload))
			if update {
				c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(original.ID)}}
				server.HandleChannelByID(c)
			} else {
				server.HandleChannels(c)
			}
			response := mustParseAPIResponse[json.RawMessage](t, w.Body.Bytes())
			if w.Code != http.StatusInternalServerError || response.Success {
				t.Fatalf("status=%d response=%s", w.Code, w.Body.String())
			}
			configs, err := store.ListConfigs(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !update {
				if len(configs) != 0 {
					t.Fatalf("failed creation persisted channels: %+v", configs)
				}
				allKeys, err := store.GetAllAPIKeys(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if len(allKeys) != 0 {
					t.Fatalf("failed creation persisted keys: %+v", allKeys)
				}
				return
			}
			if len(configs) != 1 || configs[0].Name != original.Name || !slices.EqualFunc(configs[0].ModelEntries, original.ModelEntries, func(a, b model.ModelEntry) bool { return a.Model == b.Model }) {
				t.Fatalf("failed update changed channel: %+v", configs)
			}
			got, err := store.GetAPIKeys(ctx, original.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0].ID != originalKey.ID || got[0].APIKey != originalKey.APIKey || !got[0].Disabled || got[0].CooldownUntil != originalKey.CooldownUntil {
				t.Fatalf("failed update changed existing key: %+v", got)
			}
		})
	}
}
