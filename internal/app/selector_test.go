package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/storage"
	"ccLoad/internal/testutil"
)

func TestFilterAvailableTimeChannels_ExcludesOutsideWindow(t *testing.T) {
	t.Parallel()
	channels := []*model.Config{
		{Name: "overnight", AvailableTimeStart: "22:00", AvailableTimeEnd: "08:00"},
		{Name: "all-day"},
	}
	got := filterAvailableTimeChannels(channels, time.Date(2026, 1, 1, 12, 0, 0, 0, time.Local))
	if len(got) != 1 || got[0].Name != "all-day" {
		t.Fatalf("outside availability got %+v, want only all-day channel", got)
	}
	got = filterAvailableTimeChannels(channels, time.Date(2026, 1, 1, 23, 0, 0, 0, time.Local))
	if len(got) != 2 {
		t.Fatalf("inside overnight availability got %d channels, want 2", len(got))
	}
}

// TestSelectRouteCandidates_NormalRequest 测试普通请求的路由选择
func TestSelectRouteCandidates_NormalRequest(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()

	// 创建测试渠道，支持不同模型
	channels := []*model.Config{
		{Name: "high-priority", URLs: model.ChannelURLs{{URL: "https://api1.com"}}, Priority: 100, ModelEntries: []model.ModelEntry{{Model: "claude-3-opus", RedirectModel: ""}, {Model: "claude-3-sonnet", RedirectModel: ""}}, Enabled: true},
		{Name: "mid-priority", URLs: model.ChannelURLs{{URL: "https://api2.com"}}, Priority: 50, ModelEntries: []model.ModelEntry{{Model: "claude-3-sonnet", RedirectModel: ""}, {Model: "claude-3-haiku", RedirectModel: ""}}, Enabled: true},
		{Name: "low-priority", URLs: model.ChannelURLs{{URL: "https://api3.com"}}, Priority: 10, ModelEntries: []model.ModelEntry{{Model: "claude-3-haiku", RedirectModel: ""}}, Enabled: true},
	}

	for _, cfg := range channels {
		_, err := store.CreateConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("创建测试渠道失败: %v", err)
		}
	}

	tests := []struct {
		name          string
		model         string
		expectedCount int
		checkPriority bool
	}{
		{
			name:          "查询claude-3-opus模型",
			model:         "claude-3-opus",
			expectedCount: 1, // 只有high-priority支持
			checkPriority: false,
		},
		{
			name:          "查询claude-3-sonnet模型",
			model:         "claude-3-sonnet",
			expectedCount: 2, // high-priority和mid-priority支持
			checkPriority: true,
		},
		{
			name:          "查询claude-3-haiku模型",
			model:         "claude-3-haiku",
			expectedCount: 2, // mid-priority和low-priority支持
			checkPriority: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, tt.model, "")

			if err != nil {
				t.Errorf("selectCandidates失败: %v", err)
			}

			if len(candidates) != tt.expectedCount {
				t.Errorf("期望%d个候选渠道，实际%d个", tt.expectedCount, len(candidates))
			}

			// 验证优先级排序（降序）
			if tt.checkPriority && len(candidates) > 1 {
				for i := 0; i < len(candidates)-1; i++ {
					if candidates[i].Priority < candidates[i+1].Priority {
						t.Errorf("优先级排序错误: %s(优先级%d) 应该在 %s(优先级%d) 之前",
							candidates[i].Name, candidates[i].Priority,
							candidates[i+1].Name, candidates[i+1].Priority)
					}
				}
			}
		})
	}
}

func TestSelectRouteCandidates_ClientProtocolDoesNotFilterUpstreamProtocol(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()

	_, err := store.CreateConfig(ctx, &model.Config{
		Name:     "gemini-upstream",
		URLs:     model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority: 100,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "gemini-2.5-pro", RedirectModel: ""},
		},
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "gemini-2.5-pro", "openai")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("期望1个候选渠道，实际%d个", len(candidates))
	}
	if candidates[0].Name != "gemini-upstream" {
		t.Fatalf("期望命中 Gemini 上游渠道，实际 %s", candidates[0].Name)
	}
}

// TestSelectRouteCandidates_CooledDownChannels 测试冷却渠道过滤
func TestSelectRouteCandidates_CooledDownChannels(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()
	now := time.Now()

	// 创建3个渠道，其中2个处于冷却状态
	channels := []*model.Config{
		{Name: "active-channel", URLs: model.ChannelURLs{{URL: "https://api1.com"}}, Priority: 100, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
		{Name: "cooled-channel-1", URLs: model.ChannelURLs{{URL: "https://api2.com"}}, Priority: 90, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
		{Name: "cooled-channel-2", URLs: model.ChannelURLs{{URL: "https://api3.com"}}, Priority: 80, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
	}

	var createdIDs []int64
	for _, cfg := range channels {
		created, err := store.CreateConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("创建测试渠道失败: %v", err)
		}
		createdIDs = append(createdIDs, created.ID)
	}

	// 冷却第2和第3个渠道
	_, err := store.BumpChannelCooldown(ctx, createdIDs[1], now, 500)
	if err != nil {
		t.Fatalf("冷却渠道1失败: %v", err)
	}
	_, err = store.BumpChannelCooldown(ctx, createdIDs[2], now, 503)
	if err != nil {
		t.Fatalf("冷却渠道2失败: %v", err)
	}

	// 查询可用渠道
	candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "test-model", "")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}

	// 验证只返回未冷却的渠道
	if len(candidates) != 1 {
		t.Errorf("期望1个可用渠道（排除2个冷却渠道），实际%d个", len(candidates))
	}

	if len(candidates) > 0 && candidates[0].Name != "active-channel" {
		t.Errorf("期望返回active-channel，实际返回%s", candidates[0].Name)
	}
}

func TestSelectRouteCandidates_ModelCooldownDoesNotCoolWholeChannel(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()

	primary, err := store.CreateConfig(ctx, &model.Config{
		Name:     "model-cooldown-primary",
		URLs:     model.ChannelURLs{{URL: "https://primary.example.com"}},
		Priority: 100,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "model-a", RedirectModel: "upstream-model-a"},
			{Model: "model-b"},
		},
	})
	if err != nil {
		t.Fatalf("create primary channel: %v", err)
	}
	secondary, err := store.CreateConfig(ctx, &model.Config{
		Name:         "model-cooldown-secondary",
		URLs:         model.ChannelURLs{{URL: "https://secondary.example.com"}},
		Priority:     50,
		Enabled:      true,
		ModelEntries: []model.ModelEntry{{Model: "model-a"}},
	})
	if err != nil {
		t.Fatalf("create secondary channel: %v", err)
	}

	if err := store.SetModelCooldown(ctx, primary.ID, "upstream-model-a", time.Now().Add(10*time.Minute)); err != nil {
		t.Fatalf("set model cooldown: %v", err)
	}

	modelACandidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "model-a", "")
	if err != nil {
		t.Fatalf("select model-a candidates: %v", err)
	}
	if len(modelACandidates) != 1 || modelACandidates[0].ID != secondary.ID {
		t.Fatalf("model-a should exclude cooled primary channel, got %+v", modelACandidates)
	}

	modelBCandidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "model-b", "")
	if err != nil {
		t.Fatalf("select model-b candidates: %v", err)
	}
	if len(modelBCandidates) != 1 || modelBCandidates[0].ID != primary.ID {
		t.Fatalf("model-b should keep the same channel available, got %+v", modelBCandidates)
	}
}

/**
 * @brief 验证 Accio 仅在额度窗口得到确认后停止全冷却兜底，到期后恢复路由。
 * @param t Go 测试上下文。
 */
func TestSelectRouteCandidates_AccioQuotaWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, cleanup := setupTestStore(t)
		defer cleanup()
		ctx := t.Context()
		server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
		credential := accioTestCredential(t, "global", "selector-accio-token")
		accio, err := store.CreateConfig(ctx, &model.Config{
			Name: "accio", AuthType: model.AuthTypeAccioOAuth, OAuthCredential: credential, Priority: 100, Enabled: true,
			URLs:         model.ChannelURLs{{URL: "https://accio.example.com"}},
			ModelEntries: []model.ModelEntry{{Model: "shared"}, {Model: "accio-only"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		alternate, err := store.CreateConfig(ctx, &model.Config{
			Name: "alternate", Priority: 50, Enabled: true,
			URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
			ModelEntries: []model.ModelEntry{{Model: "shared"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		temporary, query, err := store.BeginAccioQuotaCooldown(ctx, accio.ID, credential, "shared", now)
		if err != nil || !query {
			t.Fatalf("temporary model cooldown: query=%v, err=%v", query, err)
		}
		if err := store.SetChannelCooldown(ctx, alternate.ID, now.Add(20*time.Minute)); err != nil {
			t.Fatal(err)
		}
		softFallback, err := server.selectCandidatesByModelAndClientProtocol(ctx, "shared", "openai")
		if err != nil || len(softFallback) != 1 || softFallback[0].ID != accio.ID || !softFallback[0].CooldownFallback {
			t.Fatalf("temporary model cooldown: candidates=%+v, err=%v", softFallback, err)
		}

		const resetAfter = 30 * time.Second
		if confirmed, err := store.ConfirmAccioQuotaWindow(ctx, accio.ID, credential, "shared", temporary, now.Add(resetAfter)); err != nil || !confirmed {
			t.Fatalf("account window: confirmed=%v, err=%v", confirmed, err)
		}
		candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "shared", "openai")
		if err != nil || len(candidates) != 1 || candidates[0].ID != alternate.ID || !candidates[0].CooldownFallback {
			t.Fatalf("mixed cooldowns: candidates=%+v, err=%v", candidates, err)
		}
		candidates, err = server.selectCandidatesByClientProtocol(ctx, "openai")
		if err != nil || len(candidates) != 1 || candidates[0].ID != alternate.ID || !candidates[0].CooldownFallback {
			t.Fatalf("wildcard: candidates=%+v, err=%v", candidates, err)
		}
		candidates, err = server.selectCandidatesByModelAndClientProtocol(ctx, "accio-only", "openai")
		if err != nil || len(candidates) != 0 {
			t.Fatalf("only confirmed Accio window: candidates=%+v, err=%v", candidates, err)
		}
		if _, err := server.selectChannelModelRow(ctx, softFallback[0], "shared", "openai", nil, nil, ""); !errors.Is(err, errNoAvailableModelRow) {
			t.Fatalf("stale fallback during confirmed window: %v", err)
		}

		time.Sleep(resetAfter)
		candidates, err = server.selectCandidatesByModelAndClientProtocol(ctx, "accio-only", "openai")
		if err != nil || len(candidates) != 1 || candidates[0].ID != accio.ID || candidates[0].CooldownFallback {
			t.Fatalf("expired account window: candidates=%+v, err=%v", candidates, err)
		}
	})
}

func TestSelectRouteCandidates_AllCooled_FallbackChoosesEarliestChannelCooldown(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()
	now := time.Now()

	channels := []*model.Config{
		{Name: "cooldown-long", URLs: model.ChannelURLs{{URL: "https://api1.com"}}, Priority: 100, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
		{Name: "cooldown-short", URLs: model.ChannelURLs{{URL: "https://api2.com"}}, Priority: 90, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
	}

	var ids []int64
	for _, cfg := range channels {
		created, err := store.CreateConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("创建测试渠道失败: %v", err)
		}
		ids = append(ids, created.ID)
	}

	// 手动设置不同的冷却时间，制造“全冷却”场景
	if err := store.SetChannelCooldown(ctx, ids[0], now.Add(2*time.Minute)); err != nil {
		t.Fatalf("设置渠道冷却失败: %v", err)
	}
	if err := store.SetChannelCooldown(ctx, ids[1], now.Add(30*time.Second)); err != nil {
		t.Fatalf("设置渠道冷却失败: %v", err)
	}

	candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "test-model", "")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}

	if len(candidates) != 1 {
		t.Fatalf("期望全冷却兜底返回1个候选渠道，实际%d个", len(candidates))
	}
	if candidates[0].Name != "cooldown-short" {
		t.Fatalf("期望选择最早恢复的渠道 cooldown-short，实际返回%s", candidates[0].Name)
	}
}

func TestSelectRouteCandidates_AllCooled_FallbackDisabledWhenThresholdZero(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	ctx := context.Background()
	now := time.Now()

	if err := store.UpdateSetting(ctx, "cooldown_fallback_enabled", "0"); err != nil {
		t.Fatalf("设置cooldown_fallback_enabled失败: %v", err)
	}

	cs := NewConfigService(store)
	if err := cs.LoadDefaults(ctx); err != nil {
		t.Fatalf("ConfigService加载失败: %v", err)
	}

	server := newTestServer(&Server{store: store, configService: cs})

	channels := []*model.Config{
		{Name: "cooldown-long", URLs: model.ChannelURLs{{URL: "https://api1.com"}}, Priority: 100, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
		{Name: "cooldown-short", URLs: model.ChannelURLs{{URL: "https://api2.com"}}, Priority: 90, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
	}

	var ids []int64
	for _, cfg := range channels {
		created, err := store.CreateConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("创建测试渠道失败: %v", err)
		}
		ids = append(ids, created.ID)
	}

	// 全冷却场景：兜底被禁用时应返回空，触发上层503
	if err := store.SetChannelCooldown(ctx, ids[0], now.Add(2*time.Minute)); err != nil {
		t.Fatalf("设置渠道冷却失败: %v", err)
	}
	if err := store.SetChannelCooldown(ctx, ids[1], now.Add(30*time.Second)); err != nil {
		t.Fatalf("设置渠道冷却失败: %v", err)
	}

	candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "test-model", "")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}

	if len(candidates) != 0 {
		t.Fatalf("期望兜底禁用时返回0个候选渠道，实际%d个", len(candidates))
	}
}

func TestSelectRouteCandidates_AllCooledByKeys_FallbackChoosesEarliestKeyCooldown(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()
	now := time.Now()

	channels := []*model.Config{
		{Name: "keys-long", URLs: model.ChannelURLs{{URL: "https://api1.com"}}, Priority: 100, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
		{Name: "keys-short", URLs: model.ChannelURLs{{URL: "https://api2.com"}}, Priority: 90, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
	}

	var ids []int64
	for _, cfg := range channels {
		created, err := store.CreateConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("创建测试渠道失败: %v", err)
		}
		ids = append(ids, created.ID)

		// 每个渠道创建2个Key，使 KeyCount 生效
		keys := make([]*model.APIKey, 2)
		for keyIndex := range 2 {
			keys[keyIndex] = &model.APIKey{
				ChannelID:   created.ID,
				KeyIndex:    keyIndex,
				APIKey:      "sk-test",
				KeyStrategy: model.KeyStrategySequential,
				CreatedAt:   model.JSONTime{Time: now},
				UpdatedAt:   model.JSONTime{Time: now},
			}
		}
		if err := store.CreateAPIKeysBatch(ctx, keys); err != nil {
			t.Fatalf("创建API Keys失败: %v", err)
		}
	}

	// 让两个渠道都“全Key冷却”，但解禁时间不同
	for keyIndex := range 2 {
		if err := store.SetKeyCooldown(ctx, ids[0], keyIndex, now.Add(2*time.Minute)); err != nil {
			t.Fatalf("设置Key冷却失败: %v", err)
		}
		if err := store.SetKeyCooldown(ctx, ids[1], keyIndex, now.Add(20*time.Second)); err != nil {
			t.Fatalf("设置Key冷却失败: %v", err)
		}
	}

	candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "test-model", "")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}

	if len(candidates) != 1 {
		t.Fatalf("期望全冷却(Key)兜底返回1个候选渠道，实际%d个", len(candidates))
	}
	if candidates[0].Name != "keys-short" {
		t.Fatalf("期望选择最早恢复的渠道 keys-short，实际返回%s", candidates[0].Name)
	}
}

func TestSelectRouteCandidates_AllCooled_MixedCooldown_RespectsChannelCooldown(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()
	now := time.Now()

	channels := []*model.Config{
		{Name: "channel-cooled-long", URLs: model.ChannelURLs{{URL: "https://api1.com"}}, Priority: 100, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
		{Name: "keys-cooled-short", URLs: model.ChannelURLs{{URL: "https://api2.com"}}, Priority: 90, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
	}

	var ids []int64
	for _, cfg := range channels {
		created, err := store.CreateConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("创建测试渠道失败: %v", err)
		}
		ids = append(ids, created.ID)

		keys := make([]*model.APIKey, 2)
		for keyIndex := range 2 {
			keys[keyIndex] = &model.APIKey{
				ChannelID:   created.ID,
				KeyIndex:    keyIndex,
				APIKey:      "sk-test",
				KeyStrategy: model.KeyStrategySequential,
				CreatedAt:   model.JSONTime{Time: now},
				UpdatedAt:   model.JSONTime{Time: now},
			}
		}
		if err := store.CreateAPIKeysBatch(ctx, keys); err != nil {
			t.Fatalf("创建API Keys失败: %v", err)
		}
	}

	// 渠道1：渠道级冷却很久，但Key较早解禁（真实可用时间应由渠道冷却主导）
	if err := store.SetChannelCooldown(ctx, ids[0], now.Add(2*time.Minute)); err != nil {
		t.Fatalf("设置渠道冷却失败: %v", err)
	}
	for keyIndex := range 2 {
		if err := store.SetKeyCooldown(ctx, ids[0], keyIndex, now.Add(10*time.Second)); err != nil {
			t.Fatalf("设置Key冷却失败: %v", err)
		}
	}

	// 渠道2：仅Key全冷却，较早解禁（应被选中）
	for keyIndex := range 2 {
		if err := store.SetKeyCooldown(ctx, ids[1], keyIndex, now.Add(30*time.Second)); err != nil {
			t.Fatalf("设置Key冷却失败: %v", err)
		}
	}

	candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "test-model", "")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}

	if len(candidates) != 1 {
		t.Fatalf("期望全冷却(混合)兜底返回1个候选渠道，实际%d个", len(candidates))
	}
	if candidates[0].Name != "keys-cooled-short" {
		t.Fatalf("期望选择 keys-cooled-short，实际返回%s", candidates[0].Name)
	}
}

// TestSelectRouteCandidates_DisabledChannels 测试禁用渠道过滤
func TestSelectRouteCandidates_DisabledChannels(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()

	// 创建2个渠道，1个启用，1个禁用
	enabledCfg := &model.Config{
		Name:         "enabled-channel",
		URLs:         model.ChannelURLs{{URL: "https://api1.com"}},
		Priority:     100,
		ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}},
		Enabled:      true,
	}
	disabledCfg := &model.Config{
		Name:         "disabled-channel",
		URLs:         model.ChannelURLs{{URL: "https://api2.com"}},
		Priority:     90,
		ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}},
		Enabled:      false,
	}

	_, err := store.CreateConfig(ctx, enabledCfg)
	if err != nil {
		t.Fatalf("创建启用渠道失败: %v", err)
	}
	_, err = store.CreateConfig(ctx, disabledCfg)
	if err != nil {
		t.Fatalf("创建禁用渠道失败: %v", err)
	}

	// 查询可用渠道
	candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "test-model", "")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}

	// 验证只返回启用的渠道
	if len(candidates) != 1 {
		t.Errorf("期望1个启用渠道，实际%d个", len(candidates))
	}

	if len(candidates) > 0 && candidates[0].Name != "enabled-channel" {
		t.Errorf("期望返回enabled-channel，实际返回%s", candidates[0].Name)
	}
}

// TestSelectRouteCandidates_PriorityGrouping 测试优先级分组和轮询
func TestSelectRouteCandidates_PriorityGrouping(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()

	// 创建相同优先级的多个渠道
	samePriorityChannels := []*model.Config{
		{Name: "channel-a", URLs: model.ChannelURLs{{URL: "https://api1.com"}}, Priority: 100, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
		{Name: "channel-b", URLs: model.ChannelURLs{{URL: "https://api2.com"}}, Priority: 100, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
		{Name: "channel-c", URLs: model.ChannelURLs{{URL: "https://api3.com"}}, Priority: 100, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
	}

	for _, cfg := range samePriorityChannels {
		_, err := store.CreateConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("创建测试渠道失败: %v", err)
		}
	}

	// 查询渠道
	candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "test-model", "")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}

	// 验证所有相同优先级的渠道都被返回
	if len(candidates) != 3 {
		t.Errorf("期望3个相同优先级的渠道，实际%d个", len(candidates))
	}

	// 验证所有渠道优先级相同
	for i, c := range candidates {
		if c.Priority != 100 {
			t.Errorf("渠道%d优先级错误: 期望100，实际%d", i, c.Priority)
		}
	}
}

func TestSelectCandidates_ClientProtocolDoesNotFilterUpstreamType(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()

	channels := []*model.Config{
		{Name: "anthropic-channel", URLs: model.ChannelURLs{{URL: "https://anthropic.example.com"}}, Priority: 50, ModelEntries: []model.ModelEntry{{Model: "gpt-4", RedirectModel: ""}}, Enabled: true},
		{Name: "codex-channel", URLs: model.ChannelURLs{{URL: "https://openai.example.com"}}, Priority: 100, ModelEntries: []model.ModelEntry{{Model: "gpt-4", RedirectModel: ""}}, Enabled: true},
	}

	for _, cfg := range channels {
		if _, err := store.CreateConfig(ctx, cfg); err != nil {
			t.Fatalf("创建测试渠道失败: %v", err)
		}
	}

	allCandidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "gpt-4", "")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}
	if len(allCandidates) != 2 {
		t.Fatalf("预期返回2个候选渠道，实际%d个", len(allCandidates))
	}

	filtered, err := server.selectCandidatesByModelAndClientProtocol(ctx, "gpt-4", "codex")
	if err != nil {
		t.Fatalf("selectCandidatesByModelAndClientProtocol失败: %v", err)
	}
	if len(filtered) != 2 {
		t.Fatalf("客户端协议不应过滤上游主协议，返回结果: %+v", filtered)
	}

	// 保证类型过滤支持大小写输入
	filteredUpper, err := server.selectCandidatesByModelAndClientProtocol(ctx, "gpt-4", "CODEX")
	if err != nil {
		t.Fatalf("selectCandidatesByModelAndClientProtocol(大写)失败: %v", err)
	}
	if len(filteredUpper) != 2 {
		t.Fatalf("客户端协议大小写不应改变候选集合，返回结果: %+v", filteredUpper)
	}

	// 客户端协议即使与所有上游主协议不同，也不应缩小候选集合。
	filteredNone, err := server.selectCandidatesByModelAndClientProtocol(ctx, "gpt-4", "gemini")
	if err != nil {
		t.Fatalf("selectCandidatesByModelAndClientProtocol(无匹配)失败: %v", err)
	}
	if len(filteredNone) != 2 {
		t.Fatalf("客户端协议不应过滤候选，实际返回%d个", len(filteredNone))
	}
}

func TestSelectCandidatesByClientProtocol_GeminiClientCanUseAllUpstreamProtocols(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()

	// 创建不同类型的渠道
	channels := []*model.Config{
		{Name: "gemini-channel", URLs: model.ChannelURLs{{URL: "https://gemini.com"}}, Priority: 100, ModelEntries: []model.ModelEntry{{Model: "gemini-pro", RedirectModel: ""}}, Enabled: true},
		{Name: "anthropic-channel", URLs: model.ChannelURLs{{URL: "https://api.anthropic.com"}}, Priority: 90, ModelEntries: []model.ModelEntry{{Model: "claude-3", RedirectModel: ""}}, Enabled: true},
		{Name: "codex-channel", URLs: model.ChannelURLs{{URL: "https://api.openai.com"}}, Priority: 80, ModelEntries: []model.ModelEntry{{Model: "gpt-4", RedirectModel: ""}}, Enabled: true},
	}

	for _, cfg := range channels {
		_, err := store.CreateConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("创建测试渠道失败: %v", err)
		}
	}

	// 查询Gemini类型渠道
	candidates, err := server.selectCandidatesByClientProtocol(ctx, "gemini")
	if err != nil {
		t.Fatalf("selectCandidatesByClientProtocol失败: %v", err)
	}

	if len(candidates) != 3 {
		t.Fatalf("期望全部3个上游协议渠道，实际%d个", len(candidates))
	}
}

// TestSelectRouteCandidates_WildcardModel 测试通配符模型
func TestSelectRouteCandidates_WildcardModel(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()

	// 创建多个支持不同模型的渠道
	channels := []*model.Config{
		{Name: "channel-1", URLs: model.ChannelURLs{{URL: "https://api1.com"}}, Priority: 100, ModelEntries: []model.ModelEntry{{Model: "model-a", RedirectModel: ""}}, Enabled: true},
		{Name: "channel-2", URLs: model.ChannelURLs{{URL: "https://api2.com"}}, Priority: 90, ModelEntries: []model.ModelEntry{{Model: "model-b", RedirectModel: ""}}, Enabled: true},
		{Name: "channel-3", URLs: model.ChannelURLs{{URL: "https://api3.com"}}, Priority: 80, ModelEntries: []model.ModelEntry{{Model: "model-c", RedirectModel: ""}}, Enabled: true},
	}

	for _, cfg := range channels {
		_, err := store.CreateConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("创建测试渠道失败: %v", err)
		}
	}

	// 使用通配符"*"查询所有启用渠道
	candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "*", "")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}

	// 验证返回所有启用渠道
	if len(candidates) != 3 {
		t.Errorf("期望3个渠道（通配符匹配所有），实际%d个", len(candidates))
	}

	// 验证优先级排序
	if len(candidates) >= 2 {
		if candidates[0].Priority < candidates[1].Priority {
			t.Errorf("优先级排序错误")
		}
	}
}

// TestSelectRouteCandidates_NoMatchingChannels 测试无匹配渠道场景
func TestSelectRouteCandidates_NoMatchingChannels(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()

	// 创建只支持特定模型的渠道
	cfg := &model.Config{
		Name:         "specific-channel",
		URLs:         model.ChannelURLs{{URL: "https://api.com"}},
		Priority:     100,
		ModelEntries: []model.ModelEntry{{Model: "specific-model", RedirectModel: ""}},
		Enabled:      true,
	}
	_, err := store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	// 查询不存在的模型
	candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "non-existent-model", "")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}

	// 验证返回空列表
	if len(candidates) != 0 {
		t.Errorf("期望0个匹配渠道，实际%d个", len(candidates))
	}
}

// TestSelectRouteCandidates_ModelFuzzyMatch 测试"模型模糊匹配"功能
// 场景：请求无日期后缀模型，渠道配置带日期后缀模型
func TestSelectRouteCandidates_ModelFuzzyMatch(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	ctx := context.Background()

	// 渠道配置"带日期后缀"的模型
	_, err := store.CreateConfig(ctx, &model.Config{
		Name:         "dated-model-channel",
		URLs:         model.ChannelURLs{{URL: "https://api.com"}},
		Priority:     100,
		ModelEntries: []model.ModelEntry{{Model: "claude-sonnet-4-5-20250929", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	// 1) 默认关闭：模糊匹配不生效
	serverDisabled := newTestServer(&Server{store: store, modelFuzzyMatch: false})
	candidates, err := serverDisabled.selectCandidatesByModelAndClientProtocol(ctx, "claude-sonnet-4-5", "")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}
	if len(candidates) != 0 {
		t.Fatalf("期望0个匹配渠道（模糊匹配关闭），实际%d个", len(candidates))
	}

	// 2) 开启后：无日期后缀可匹配到带日期后缀的模型
	serverEnabled := newTestServer(&Server{store: store, modelFuzzyMatch: true})
	candidates, err = serverEnabled.selectCandidatesByModelAndClientProtocol(ctx, "claude-sonnet-4-5", "")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("期望1个匹配渠道（模糊匹配开启），实际%d个", len(candidates))
	}
	if candidates[0].Name != "dated-model-channel" {
		t.Fatalf("期望命中dated-model-channel，实际命中%s", candidates[0].Name)
	}
}

// TestSelectRouteCandidates_ModelFuzzyMatch_PreferExact 测试"优先精确匹配"
func TestSelectRouteCandidates_ModelFuzzyMatch_PreferExact(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	ctx := context.Background()

	// base 渠道：配置无日期后缀
	_, err := store.CreateConfig(ctx, &model.Config{
		Name:         "base-model-channel",
		URLs:         model.ChannelURLs{{URL: "https://api-base.com"}},
		Priority:     100,
		ModelEntries: []model.ModelEntry{{Model: "claude-sonnet-4-5", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建base渠道失败: %v", err)
	}

	// dated 渠道：配置带日期后缀
	_, err = store.CreateConfig(ctx, &model.Config{
		Name:         "dated-model-channel",
		URLs:         model.ChannelURLs{{URL: "https://api-dated.com"}},
		Priority:     100,
		ModelEntries: []model.ModelEntry{{Model: "claude-sonnet-4-5-20250929", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建dated渠道失败: %v", err)
	}

	server := newTestServer(&Server{store: store, modelFuzzyMatch: true})

	// 请求无日期后缀时，应优先精确匹配
	candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "claude-sonnet-4-5", "")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("期望1个匹配渠道（精确匹配直接命中），实际%d个", len(candidates))
	}
	if candidates[0].Name != "base-model-channel" {
		t.Fatalf("期望优先命中base-model-channel，实际命中%s", candidates[0].Name)
	}
}

func TestSelectRouteCandidates_ModelFuzzyMatch_AfterCooldownFiltering(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	ctx := context.Background()
	now := time.Now()

	// 精确匹配渠道：但处于冷却中
	exactCfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "exact-cooled-channel",
		URLs:         model.ChannelURLs{{URL: "https://api-exact.com"}},
		Priority:     100,
		ModelEntries: []model.ModelEntry{{Model: "gemini-3-flash", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建exact渠道失败: %v", err)
	}
	if err := store.SetChannelCooldown(ctx, exactCfg.ID, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("设置exact渠道冷却失败: %v", err)
	}

	// 模糊匹配渠道：可用
	_, err = store.CreateConfig(ctx, &model.Config{
		Name:         "fuzzy-available-channel",
		URLs:         model.ChannelURLs{{URL: "https://api-fuzzy.com"}},
		Priority:     90,
		ModelEntries: []model.ModelEntry{{Model: "gemini-3-flash-preview", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建fuzzy渠道失败: %v", err)
	}

	server := newTestServer(&Server{
		store:           store,
		channelBalancer: NewSmoothWeightedRR(),
		modelFuzzyMatch: true,
	})

	candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "gemini-3-flash", "")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("期望1个匹配渠道，实际%d个", len(candidates))
	}
	if candidates[0].Name != "fuzzy-available-channel" {
		t.Fatalf("期望命中fuzzy-available-channel，实际命中%s", candidates[0].Name)
	}
}

func TestSelectRouteCandidates_CacheKeepsCooledEnabledChannelAfterCooldownClears(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	ctx := context.Background()

	target, err := store.CreateConfig(ctx, &model.Config{
		Name:         "target-cooled",
		URLs:         model.ChannelURLs{{URL: "https://target.example.com"}},
		Priority:     100,
		ModelEntries: []model.ModelEntry{{Model: "claude-opus-4-7"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("create target config: %v", err)
	}
	if err := store.SetChannelCooldown(ctx, target.ID, time.Now().Add(2*time.Minute)); err != nil {
		t.Fatalf("set target cooldown: %v", err)
	}

	if _, err := store.CreateConfig(ctx, &model.Config{
		Name:         "same-protocol-other-model",
		URLs:         model.ChannelURLs{{URL: "https://other.example.com"}},
		Priority:     90,
		ModelEntries: []model.ModelEntry{{Model: "claude-haiku"}},
		Enabled:      true,
	}); err != nil {
		t.Fatalf("create other config: %v", err)
	}

	server := newTestServer(&Server{
		store:           store,
		channelCache:    storage.NewChannelCache(store, time.Hour),
		channelBalancer: NewSmoothWeightedRR(),
	})
	if _, err := server.channelCache.GetEnabledChannelsByModel(ctx, "*"); err != nil {
		t.Fatalf("warm channel cache: %v", err)
	}

	if err := store.ResetChannelCooldown(ctx, target.ID); err != nil {
		t.Fatalf("reset target cooldown: %v", err)
	}
	server.invalidateChannelRelatedCache(target.ID)

	candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "claude-opus-4-7", "anthropic")
	if err != nil {
		t.Fatalf("selectCandidatesByModelAndClientProtocol: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("expected target candidate after cooldown clears, got %d: %+v", len(candidates), candidates)
	}
	if candidates[0].ID != target.ID {
		t.Fatalf("expected target channel %d, got %+v", target.ID, candidates[0])
	}
}

// TestSelectRouteCandidates_ModelFuzzyMatch_SubstringMatch 测试子串模糊匹配
// 场景：请求简短模型名如 "sonnet"，匹配到完整模型名
func TestSelectRouteCandidates_ModelFuzzyMatch_SubstringMatch(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	ctx := context.Background()

	_, err := store.CreateConfig(ctx, &model.Config{
		Name:         "claude-channel",
		URLs:         model.ChannelURLs{{URL: "https://api.com"}},
		Priority:     100,
		ModelEntries: []model.ModelEntry{{Model: "claude-sonnet-4-5-20250929", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	server := newTestServer(&Server{store: store, modelFuzzyMatch: true})

	// 请求 "sonnet" 应匹配到 "claude-sonnet-4-5-20250929"
	candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "sonnet", "")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("期望1个匹配渠道，实际%d个", len(candidates))
	}
	if candidates[0].Name != "claude-channel" {
		t.Fatalf("期望命中claude-channel，实际命中%s", candidates[0].Name)
	}
}

// TestSelectRouteCandidates_MixedPriorities 测试混合优先级排序
func TestSelectRouteCandidates_MixedPriorities(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()

	// 创建不同优先级的渠道
	channels := []*model.Config{
		{Name: "low-1", URLs: model.ChannelURLs{{URL: "https://api1.com"}}, Priority: 10, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
		{Name: "high-1", URLs: model.ChannelURLs{{URL: "https://api2.com"}}, Priority: 100, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
		{Name: "mid-1", URLs: model.ChannelURLs{{URL: "https://api3.com"}}, Priority: 50, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
		{Name: "high-2", URLs: model.ChannelURLs{{URL: "https://api4.com"}}, Priority: 100, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
		{Name: "mid-2", URLs: model.ChannelURLs{{URL: "https://api5.com"}}, Priority: 50, ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}}, Enabled: true},
	}

	for _, cfg := range channels {
		_, err := store.CreateConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("创建测试渠道失败: %v", err)
		}
	}

	// 查询渠道
	candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "test-model", "")
	if err != nil {
		t.Fatalf("selectCandidates失败: %v", err)
	}

	// 验证返回所有渠道
	if len(candidates) != 5 {
		t.Errorf("期望5个渠道，实际%d个", len(candidates))
	}

	// 验证优先级严格降序排列
	expectedOrder := []string{"high-1", "high-2", "mid-1", "mid-2", "low-1"}
	for i := range candidates {
		if i > 0 {
			if candidates[i].Priority > candidates[i-1].Priority {
				t.Errorf("优先级排序错误: 位置%d的渠道优先级(%d)大于位置%d的渠道优先级(%d)",
					i, candidates[i].Priority, i-1, candidates[i-1].Priority)
			}
		}

		// 验证名称顺序（在相同优先级内按ID升序，即创建顺序）
		expectedPrefix := expectedOrder[i]
		if candidates[i].Name != expectedPrefix {
			t.Logf("位置%d: 期望%s，实际%s（优先级%d）",
				i, expectedPrefix, candidates[i].Name, candidates[i].Priority)
		}
	}
}

// TestBalanceSamePriorityChannels 测试相同优先级渠道的负载均衡（确定性轮询）
func TestBalanceSamePriorityChannels(t *testing.T) {
	t.Parallel()
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()

	// 创建两个相同优先级的渠道（模拟渠道22和23）
	channels := []*model.Config{
		{Name: "channel-22", URLs: model.ChannelURLs{{URL: "https://api22.com"}}, Priority: 20, ModelEntries: []model.ModelEntry{{Model: "qwen-3-32b", RedirectModel: ""}}, Enabled: true},
		{Name: "channel-23", URLs: model.ChannelURLs{{URL: "https://api23.com"}}, Priority: 20, ModelEntries: []model.ModelEntry{{Model: "qwen-3-32b", RedirectModel: ""}}, Enabled: true},
	}

	for _, cfg := range channels {
		_, err := store.CreateConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("创建测试渠道失败: %v", err)
		}
	}

	// 多次查询，统计渠道22和23出现在第一位的次数
	iterations := 100
	firstPositionCount := make(map[string]int)

	for range iterations {
		candidates, err := server.selectCandidatesByModelAndClientProtocol(ctx, "qwen-3-32b", "codex")
		if err != nil {
			t.Fatalf("selectCandidatesByModelAndClientProtocol失败: %v", err)
		}

		if len(candidates) != 2 {
			t.Fatalf("期望2个渠道，实际%d个", len(candidates))
		}

		// 统计第一个渠道
		firstPositionCount[candidates[0].Name]++
	}

	t.Logf("[STATS] 负载均衡统计（%d次查询）:", iterations)
	t.Logf("  - channel-22 首位出现: %d次 (%.1f%%)",
		firstPositionCount["channel-22"],
		float64(firstPositionCount["channel-22"])/float64(iterations)*100)
	t.Logf("  - channel-23 首位出现: %d次 (%.1f%%)",
		firstPositionCount["channel-23"],
		float64(firstPositionCount["channel-23"])/float64(iterations)*100)

	// 相同权重的确定性轮询：两者应该严格接近 50/50。
	// iterations 为偶数时应精确对半；为奇数时允许相差1。
	diff := firstPositionCount["channel-22"] - firstPositionCount["channel-23"]
	if diff < 0 {
		diff = -diff
	}
	if diff > 1 {
		t.Errorf("分布异常: channel-22=%d, channel-23=%d（diff=%d，期望<=1）",
			firstPositionCount["channel-22"], firstPositionCount["channel-23"], diff)
	}
}

func TestSortChannelsByHealth_WeightedByKeyCount(t *testing.T) {
	// 期望：healthCache 开启时，同有效优先级组内也要按 KeyCount 分流（容量大的拿更多流量）
	// 这里把健康惩罚权重设为0，确保两个渠道有效优先级完全相同，只验证“组内加权打散”。

	server := newTestServer(&Server{
		healthCache: &HealthCache{
			config: model.HealthScoreConfig{
				Enabled:                  true,
				SuccessRatePenaltyWeight: 0,
				MinConfidentSample:       0,
			},
		},
		channelBalancer: NewSmoothWeightedRR(),
	})
	empty := make(map[int64]model.ChannelHealthStats)
	server.healthCache.snapshot.Store(newChannelHealthSnapshot(empty))

	iterations := 1000
	firstPositionCount := make(map[string]int)

	for range iterations {
		channels := []*model.Config{
			{ID: 1, Name: "channel-A", Priority: 10, KeyCount: 10},
			{ID: 2, Name: "channel-B", Priority: 10, KeyCount: 2},
		}

		result := server.sortChannelsByHealth(channels, nil, time.Now())
		firstPositionCount[result[0].Name]++
	}

	ratioA := float64(firstPositionCount["channel-A"]) / float64(iterations) * 100
	ratioB := float64(firstPositionCount["channel-B"]) / float64(iterations) * 100

	t.Logf("[STATS] healthCache组内加权统计（%d次）:", iterations)
	t.Logf("  - channel-A (10 Keys) 首位: %d次 (%.1f%%), 期望≈83%%", firstPositionCount["channel-A"], ratioA)
	t.Logf("  - channel-B (2 Keys)  首位: %d次 (%.1f%%), 期望≈17%%", firstPositionCount["channel-B"], ratioB)

	// 验证加权分布：A应该在70%-95%范围，B在5%-30%范围
	if ratioA < 70 || ratioA > 95 {
		t.Errorf("加权分布异常: channel-A出现%.1f%%，期望70%%-95%%", ratioA)
	}
	if ratioB < 5 || ratioB > 30 {
		t.Errorf("加权分布异常: channel-B出现%.1f%%，期望5%%-30%%", ratioB)
	}
}

func TestSortChannelsByHealth_WeightedByEffectiveKeyCount(t *testing.T) {
	// 期望：当部分Key冷却时，使用有效Key数量（排除冷却中的Key）进行加权
	// channel-A: 10 keys, 8个冷却 → 有效2个
	// channel-B: 2 keys, 0个冷却 → 有效2个
	// 结果：两者应该各占约50%

	server := newTestServer(&Server{
		healthCache: &HealthCache{
			config: model.HealthScoreConfig{
				Enabled:                  true,
				SuccessRatePenaltyWeight: 0,
				MinConfidentSample:       0,
			},
		},
		channelBalancer: NewSmoothWeightedRR(),
	})
	empty := make(map[int64]model.ChannelHealthStats)
	server.healthCache.snapshot.Store(newChannelHealthSnapshot(empty))

	now := time.Now()
	// 模拟channel-A的8个key处于冷却中
	keyCooldowns := map[int64]map[int]time.Time{
		1: { // channel-A
			0: now.Add(time.Minute), // 冷却中
			1: now.Add(time.Minute),
			2: now.Add(time.Minute),
			3: now.Add(time.Minute),
			4: now.Add(time.Minute),
			5: now.Add(time.Minute),
			6: now.Add(time.Minute),
			7: now.Add(time.Minute),
			// key 8, 9 不在冷却中
		},
	}

	iterations := 1000
	firstPositionCount := make(map[string]int)

	for range iterations {
		channels := []*model.Config{
			{ID: 1, Name: "channel-A", Priority: 10, KeyCount: 10},
			{ID: 2, Name: "channel-B", Priority: 10, KeyCount: 2},
		}

		result := server.sortChannelsByHealth(channels, keyCooldowns, now)
		firstPositionCount[result[0].Name]++
	}

	ratioA := float64(firstPositionCount["channel-A"]) / float64(iterations) * 100
	ratioB := float64(firstPositionCount["channel-B"]) / float64(iterations) * 100

	t.Logf("[STATS] 冷却感知加权统计（%d次）:", iterations)
	t.Logf("  - channel-A (10 Keys, 8冷却, 有效2) 首位: %d次 (%.1f%%), 期望≈50%%", firstPositionCount["channel-A"], ratioA)
	t.Logf("  - channel-B (2 Keys, 0冷却, 有效2)  首位: %d次 (%.1f%%), 期望≈50%%", firstPositionCount["channel-B"], ratioB)

	// 验证：两者都应在40%-60%范围（有效Key数量相同时接近均匀分布）
	if ratioA < 40 || ratioA > 60 {
		t.Errorf("冷却感知加权分布异常: channel-A出现%.1f%%，期望40%%-60%%", ratioA)
	}
	if ratioB < 40 || ratioB > 60 {
		t.Errorf("冷却感知加权分布异常: channel-B出现%.1f%%，期望40%%-60%%", ratioB)
	}
}

// ========== 辅助函数 ==========

func setupTestStore(t *testing.T) (storage.Store, func()) {
	return testutil.SetupTestStore(t)
}

// --- selectCandidatesByClientProtocol 补充测试 ---

// TestSelectCandidatesByClientProtocol_AllCooledFallback 测试候选全冷却时的兜底选择。
// GetEnabledChannels* 只表达配置态 enabled；冷却过滤和全冷却兜底由 selector 层完成。
func TestSelectCandidatesByClientProtocol_AllCooledFallback(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	ctx := context.Background()
	now := time.Now()

	// 创建 gemini 渠道，使 selector 层进入全冷却兜底
	geminiCfg := &model.Config{
		Name: "gemini-cooled", URLs: model.ChannelURLs{{URL: "https://g.com"}}, Priority: 100,
		ModelEntries: []model.ModelEntry{{Model: "gemini-pro"}}, Enabled: true,
	}
	created, err := store.CreateConfig(ctx, geminiCfg)
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	// 冷却该渠道
	if err := store.SetChannelCooldown(ctx, created.ID, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("SetChannelCooldown failed: %v", err)
	}

	anthropic, err := store.CreateConfig(ctx, &model.Config{
		Name: "anthropic-1", URLs: model.ChannelURLs{{URL: "https://a.com"}}, Priority: 100,
		ModelEntries: []model.ModelEntry{{Model: "claude"}}, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := store.SetChannelCooldown(ctx, anthropic.ID, now.Add(3*time.Minute)); err != nil {
		t.Fatalf("SetChannelCooldown failed: %v", err)
	}

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})

	// 所有协议的渠道都冷却时，兜底返回最早恢复的渠道。
	candidates, err := server.selectCandidatesByClientProtocol(ctx, "gemini")
	if err != nil {
		t.Fatalf("selectCandidatesByClientProtocol failed: %v", err)
	}

	// 全冷却兜底：应返回1个渠道（最早恢复）
	if len(candidates) != 1 {
		t.Fatalf("Expected 1 candidate (all-cooled fallback), got %d", len(candidates))
	}
	if candidates[0].Name != "gemini-cooled" {
		t.Errorf("Expected gemini-cooled, got %s", candidates[0].Name)
	}
}

// TestSelectCandidatesByClientProtocol_ProtocolNormalization 测试协议归一化（大小写）。
func TestSelectCandidatesByClientProtocol_ProtocolNormalization(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()

	_, err := store.CreateConfig(ctx, &model.Config{
		Name: "codex-ch", URLs: model.ChannelURLs{{URL: "https://codex.com"}}, Priority: 100,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4"}}, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	// 大写输入应匹配小写存储
	candidates, err := server.selectCandidatesByClientProtocol(ctx, "CODEX")
	if err != nil {
		t.Fatalf("selectCandidatesByClientProtocol failed: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("Expected 1 channel, got %d", len(candidates))
	}
	if candidates[0].Name != "codex-ch" {
		t.Errorf("Expected codex-ch, got %s", candidates[0].Name)
	}
}

// TestSelectCandidatesByClientProtocol_EmptyProtocol 测试空协议不会过滤候选。
func TestSelectCandidatesByClientProtocol_EmptyProtocol(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()

	// 创建一个普通渠道。
	_, err := store.CreateConfig(ctx, &model.Config{
		Name: "default-ch", URLs: model.ChannelURLs{{URL: "https://default.com"}}, Priority: 100,
		ModelEntries: []model.ModelEntry{{Model: "claude"}}, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	// 空客户端协议不会过滤候选。
	candidates, err := server.selectCandidatesByClientProtocol(ctx, "")
	if err != nil {
		t.Fatalf("selectCandidatesByClientProtocol failed: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("Expected 1 enabled channel, got %d", len(candidates))
	}
}

func TestSelectCandidatesByClientProtocol_WithoutNativeUpstreamStillRoutes(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()

	// 只创建 anthropic 渠道
	_, err := store.CreateConfig(ctx, &model.Config{
		Name: "anthropic-only", URLs: model.ChannelURLs{{URL: "https://a.com"}}, Priority: 100,
		ModelEntries: []model.ModelEntry{{Model: "claude"}}, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	// 没有 Gemini 主协议渠道也不影响 Gemini 客户端使用模型兼容渠道。
	candidates, err := server.selectCandidatesByClientProtocol(ctx, "gemini")
	if err != nil {
		t.Fatalf("selectCandidatesByClientProtocol failed: %v", err)
	}
	if len(candidates) != 1 || candidates[0].Name != "anthropic-only" {
		t.Errorf("Expected anthropic channel for Gemini client, got %+v", candidates)
	}
}

// TestSelectCandidatesByClientProtocol_CooldownFiltering 测试冷却渠道过滤。
func TestSelectCandidatesByClientProtocol_CooldownFiltering(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()
	now := time.Now()

	// 创建 2 个 gemini 渠道
	ch1, err := store.CreateConfig(ctx, &model.Config{
		Name: "gemini-active", URLs: model.ChannelURLs{{URL: "https://g1.com"}}, Priority: 100,
		ModelEntries: []model.ModelEntry{{Model: "gemini-pro"}}, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	ch2, err := store.CreateConfig(ctx, &model.Config{
		Name: "gemini-cooled", URLs: model.ChannelURLs{{URL: "https://g2.com"}}, Priority: 90,
		ModelEntries: []model.ModelEntry{{Model: "gemini-pro"}}, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	// 冷却 ch2
	if err := store.SetChannelCooldown(ctx, ch2.ID, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("SetChannelCooldown failed: %v", err)
	}
	// ch1 保持活跃
	_ = ch1

	candidates, err := server.selectCandidatesByClientProtocol(ctx, "gemini")
	if err != nil {
		t.Fatalf("selectCandidatesByClientProtocol failed: %v", err)
	}

	if len(candidates) != 1 {
		t.Fatalf("Expected 1 active channel, got %d", len(candidates))
	}
	if candidates[0].Name != "gemini-active" {
		t.Errorf("Expected gemini-active, got %s", candidates[0].Name)
	}
}

// TestSelectCandidatesByClientProtocol_DisabledChannelExcluded 测试禁用渠道不参与选择。
func TestSelectCandidatesByClientProtocol_DisabledChannelExcluded(t *testing.T) {
	store, cleanup := setupTestStore(t)
	defer cleanup()

	server := newTestServer(&Server{store: store, channelBalancer: NewSmoothWeightedRR()})
	ctx := context.Background()

	_, err := store.CreateConfig(ctx, &model.Config{
		Name: "enabled-gemini", URLs: model.ChannelURLs{{URL: "https://g1.com"}}, Priority: 100,
		ModelEntries: []model.ModelEntry{{Model: "gemini-pro"}}, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	_, err = store.CreateConfig(ctx, &model.Config{
		Name: "disabled-gemini", URLs: model.ChannelURLs{{URL: "https://g2.com"}}, Priority: 90,
		ModelEntries: []model.ModelEntry{{Model: "gemini-pro"}}, Enabled: false,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	candidates, err := server.selectCandidatesByClientProtocol(ctx, "gemini")
	if err != nil {
		t.Fatalf("selectCandidatesByClientProtocol failed: %v", err)
	}

	if len(candidates) != 1 {
		t.Fatalf("Expected 1 enabled channel, got %d", len(candidates))
	}
	if candidates[0].Name != "enabled-gemini" {
		t.Errorf("Expected enabled-gemini, got %s", candidates[0].Name)
	}
}

func TestAlphaSearchUpstreamURLs_KeepsExactCodexResponses(t *testing.T) {
	t.Parallel()

	server := newTestServer(&Server{})
	t.Run("oauth exact responses stays eligible", func(t *testing.T) {
		t.Parallel()
		cfg := &model.Config{
			ID:       1,
			AuthType: model.AuthTypeCodexOAuth,
			URLs: model.ChannelURLs{
				{URL: "https://chatgpt.com/backend-api/codex/responses", Exact: true, Protocols: []string{"codex"}},
				{URL: "https://api.example.com/v1/chat/completions", Exact: true},
			},
		}
		got := server.alphaSearchUpstreamURLs(cfg)
		want := []string{"https://chatgpt.com/backend-api/codex/responses#"}
		if len(got) != 1 || got[0] != want[0] {
			t.Fatalf("alphaSearchUpstreamURLs = %#v, want %#v", got, want)
		}
	})
	t.Run("api key requires declared codex protocol", func(t *testing.T) {
		t.Parallel()
		cfg := &model.Config{
			ID: 2,
			URLs: model.ChannelURLs{
				{URL: "https://ooioo.example"},
				{URL: "https://codex-compat.example", Protocols: []string{"codex"}},
			},
		}
		got := server.alphaSearchUpstreamURLs(cfg)
		want := []string{"https://codex-compat.example"}
		if len(got) != 1 || got[0] != want[0] {
			t.Fatalf("alphaSearchUpstreamURLs = %#v, want %#v", got, want)
		}
	})
}

func TestFilterCostLimitExceededChannels(t *testing.T) {
	t.Parallel()

	// 无限额渠道（DailyCostLimit <= 0）应通过
	t.Run("no_limit_channels_pass", func(t *testing.T) {
		cache := NewCostCache()
		cache.Add(1, 100) // 已使用 100 美元
		server := newTestServer(&Server{costCache: cache})

		channels := []*model.Config{
			{ID: 1, Name: "no-limit", DailyCostLimit: 0},  // 无限额
			{ID: 2, Name: "negative", DailyCostLimit: -1}, // 负值也表示无限额
		}
		result := server.filterCostLimitExceededChannels(channels)
		if len(result) != 2 {
			t.Errorf("expected 2 channels, got %d", len(result))
		}
	})

	// 超限渠道应被过滤
	t.Run("exceeded_channels_filtered", func(t *testing.T) {
		cache := NewCostCache()
		cache.Add(1, 50)  // ch1 已用 50
		cache.Add(2, 100) // ch2 已用 100（超限）
		cache.Add(3, 80)  // ch3 已用 80（未超）
		server := newTestServer(&Server{costCache: cache})

		channels := []*model.Config{
			{ID: 1, Name: "ch1", DailyCostLimit: 100}, // 50 < 100，通过
			{ID: 2, Name: "ch2", DailyCostLimit: 100}, // 100 >= 100，过滤
			{ID: 3, Name: "ch3", DailyCostLimit: 100}, // 80 < 100，通过
		}
		result := server.filterCostLimitExceededChannels(channels)
		if len(result) != 2 {
			t.Errorf("expected 2 channels, got %d", len(result))
		}
		for _, ch := range result {
			if ch.ID == 2 {
				t.Error("ch2 should be filtered out")
			}
		}
	})
}

/**
 * @brief 验证全局健康基准在渠道列表筛选、分页及 HTTP/WS 选路和冷却兜底中保持一致
 * @param t 测试上下文
 */
func TestSelectRouteCandidates_HealthPrioritiesMatchFilteredListsAndProxy(t *testing.T) {
	for _, tc := range []struct {
		name          string
		healthEnabled bool
		ttfbEnabled   bool
		validSamples  bool
		websocket     bool
		wantSlow      float64
		wantSelected  string
	}{
		{name: "health-on", healthEnabled: true, ttfbEnabled: true, validSamples: true, wantSlow: 170, wantSelected: "fresh"},
		{name: "health-on-websocket", healthEnabled: true, ttfbEnabled: true, validSamples: true, websocket: true, wantSlow: 170, wantSelected: "fresh"},
		{name: "health-off", ttfbEnabled: true, validSamples: true, wantSlow: 190, wantSelected: "slow"},
		{name: "ttfb-off", healthEnabled: true, validSamples: true, wantSlow: 190, wantSelected: "slow"},
		{name: "no-valid-ttfb", healthEnabled: true, ttfbEnabled: true, wantSlow: 190, wantSelected: "slow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clientProtocol := "openai"
			if tc.websocket {
				clientProtocol = "codex"
			}
			var slowRequests, freshRequests atomic.Int64
			upstreamHandler := func(requests *atomic.Int64) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					if tc.websocket {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-health\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\ndata: [DONE]\n\n")
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"chat-test","object":"chat.completion","model":"test-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
				})
			}
			slowUpstream := newTestHTTPServer(t, upstreamHandler(&slowRequests))
			defer slowUpstream.Close()
			freshUpstream := newTestHTTPServer(t, upstreamHandler(&freshRequests))
			defer freshUpstream.Close()
			env := setupProxyTestEnv(t, []testChannel{
				{name: "slow", upstreamProtocol: clientProtocol, models: "test-model", priority: 190},
				{name: "fresh", upstreamProtocol: clientProtocol, models: "test-model", priority: 180},
				{name: "fast-one", upstreamProtocol: clientProtocol, models: "other-model", priority: 50},
				{name: "fast-two", upstreamProtocol: clientProtocol, models: "other-model", priority: 50},
			}, map[int]string{0: slowUpstream.URL, 1: freshUpstream.URL, 2: slowUpstream.URL, 3: slowUpstream.URL})
			configs, err := env.store.ListConfigs(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			stats := make(map[int64]model.ChannelHealthStats)
			for _, cfg := range configs {
				if cfg.Name == "fresh" {
					continue // New channels have no samples and retain their configured priority.
				}
				sample := model.ChannelHealthStats{SuccessRate: 1, AvgFirstByteSeconds: 2, FirstByteSampleCount: 10}
				if cfg.Name == "slow" {
					sample.AvgFirstByteSeconds = 8
				}
				if !tc.validSamples {
					if cfg.Name == "slow" {
						sample.FirstByteSampleCount = 0
					} else {
						sample.AvgFirstByteSeconds = 0
					}
				}
				stats[cfg.ID] = sample
			}
			env.server.healthCache = &HealthCache{config: model.HealthScoreConfig{Enabled: tc.healthEnabled, EnableTTFBScore: tc.ttfbEnabled, TTFBPenaltyWeight: 10, TTFBMaxSlowRatio: 2}}
			env.server.healthCache.snapshot.Store(newChannelHealthSnapshot(stats))
			wantScores := map[string]float64{"slow": tc.wantSlow, "fresh": 180}
			for _, listCase := range []struct {
				query     string
				wantCount int
				wantFirst string
			}{
				{query: "", wantCount: 4, wantFirst: tc.wantSelected},
				{query: "model=test-model", wantCount: 2, wantFirst: tc.wantSelected},
				{query: "channel_name=slow", wantCount: 1, wantFirst: "slow"},
				{query: "model=test-model&limit=1&offset=0", wantCount: 1, wantFirst: tc.wantSelected},
			} {
				c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels?"+listCase.query, nil))
				env.server.handleListChannels(c)
				if w.Code != http.StatusOK {
					t.Fatalf("query=%s status=%d body=%s", listCase.query, w.Code, w.Body.String())
				}
				response := mustParseAPIResponse[[]ChannelWithCooldown](t, w.Body.Bytes())
				if len(response.Data) != listCase.wantCount || response.Data[0].Name != listCase.wantFirst {
					t.Fatalf("query=%s channels=%+v want count=%d first=%s", listCase.query, response.Data, listCase.wantCount, listCase.wantFirst)
				}
				for _, channel := range response.Data {
					want, relevant := wantScores[channel.Name]
					if !relevant {
						continue
					}
					if tc.healthEnabled {
						if channel.EffectivePriority == nil || *channel.EffectivePriority != want {
							t.Fatalf("query=%s channel=%s effective priority=%v want=%v", listCase.query, channel.Name, channel.EffectivePriority, want)
						}
					} else if channel.EffectivePriority != nil || float64(channel.Priority) != want {
						t.Fatalf("health disabled: query=%s channel=%+v", listCase.query, channel)
					}
				}
			}
			if slowRequests.Load()+freshRequests.Load() != 0 {
				t.Fatal("channel list called upstream")
			}
			if tc.websocket {
				conn := dialResponsesWebsocket(t, env.engine)
				if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "test-model", "input": []any{map[string]any{"role": "user", "content": "hello"}}}); err != nil {
					t.Fatal(err)
				}
				readWebsocketUntilType(t, conn, "response.completed")
			} else {
				response := doProxyRequest(t, env.engine, "/v1/chat/completions", map[string]any{"model": "test-model", "messages": []any{map[string]any{"role": "user", "content": "hello"}}}, nil)
				if response.Code != http.StatusOK {
					t.Fatalf("proxy status=%d body=%s", response.Code, response.Body.String())
				}
			}
			wantSlowRequests, wantFreshRequests := int64(1), int64(0)
			if tc.wantSelected == "fresh" {
				wantSlowRequests, wantFreshRequests = 0, 1
			}
			if slowRequests.Load() != wantSlowRequests || freshRequests.Load() != wantFreshRequests {
				t.Fatalf("upstream calls slow=%d fresh=%d want slow=%d fresh=%d", slowRequests.Load(), freshRequests.Load(), wantSlowRequests, wantFreshRequests)
			}
			if tc.name == "health-on" {
				until := time.Now().Add(time.Minute)
				for _, cfg := range configs {
					if cfg.Name != "slow" && cfg.Name != "fresh" {
						continue
					}
					if err := env.store.SetChannelCooldown(context.Background(), cfg.ID, until); err != nil {
						t.Fatal(err)
					}
				}
				env.server.InvalidateChannelListCache()
				fallback := doProxyRequest(t, env.engine, "/v1/chat/completions", map[string]any{"model": "test-model", "messages": []any{map[string]any{"role": "user", "content": "hello"}}}, nil)
				if fallback.Code != http.StatusOK || slowRequests.Load() != 0 || freshRequests.Load() != 2 {
					t.Fatalf("equal-recovery cooldown fallback status=%d body=%s calls slow=%d fresh=%d", fallback.Code, fallback.Body.String(), slowRequests.Load(), freshRequests.Load())
				}
			}
		})
	}
}
