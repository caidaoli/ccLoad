package sqlite_test

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/storage"
	"ccLoad/internal/util"
)

/**
 * @brief 验证渠道与独立多 Key 渠道的冷却时长、持久化截止时间及退避上限一致。
 * @param t 测试上下文
 */
func TestChannelAndKeyCooldown(t *testing.T) {
	store, err := storage.CreateSQLiteStore(t.TempDir() + "/cooldown.db")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	for _, tc := range []struct {
		status    int
		durations []time.Duration
	}{
		{401, []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute, 30 * time.Minute}},
		{403, []time.Duration{5 * time.Minute}},
		{429, []time.Duration{time.Minute}},
		{500, []time.Duration{2 * time.Minute}},
		{502, []time.Duration{2 * time.Minute}},
	} {
		status := strconv.Itoa(tc.status)
		t.Run(status, func(t *testing.T) {
			ctx := t.Context()
			createChannel := func(name string) int64 {
				t.Helper()
				cfg, err := store.CreateConfig(ctx, &model.Config{
					Name:    name + "-" + status,
					URLs:    model.ChannelURLs{{URL: "https://api.example.com"}},
					Enabled: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				return cfg.ID
			}
			channelID := createChannel("channel")
			keyChannelID := createChannel("key")
			if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
				{ChannelID: keyChannelID, KeyIndex: 0, APIKey: "first", KeyStrategy: model.KeyStrategySequential},
				{ChannelID: keyChannelID, KeyIndex: 1, APIKey: "second", KeyStrategy: model.KeyStrategySequential},
			}); err != nil {
				t.Fatal(err)
			}

			now := time.Now().Truncate(time.Second)
			for i, want := range tc.durations {
				channelDuration, err := store.BumpChannelCooldown(ctx, channelID, now, tc.status)
				if err != nil {
					t.Fatal(err)
				}
				keyDuration, err := store.BumpKeyCooldown(ctx, keyChannelID, 0, now, tc.status)
				if err != nil {
					t.Fatal(err)
				}
				if channelDuration != want || keyDuration != want {
					t.Fatalf("第%d次冷却时长，渠道=%v，Key=%v，期望=%v", i+1, channelDuration, keyDuration, want)
				}
				until := now.Add(want)
				if got, ok := getChannelCooldownUntil(ctx, store, channelID); !ok || !got.Equal(until) {
					t.Fatalf("第%d次渠道冷却截止时间=%v，期望=%v", i+1, got, until)
				}
				if got, ok := getKeyCooldownUntil(ctx, store, keyChannelID, 0); !ok || !got.Equal(until) {
					t.Fatalf("第%d次 Key 冷却截止时间=%v，期望=%v", i+1, got, until)
				}
				now = until.Add(time.Second)
			}
		})
	}
}

// TestMixedErrorCodesCooldown 验证不同错误码混合场景的冷却行为
func TestMixedErrorCodesCooldown(t *testing.T) {
	store, cleanup := setupSQLiteTestStore(t)
	defer cleanup()

	ctx := context.Background()
	now := time.Now()

	// 创建测试渠道
	cfg := &model.Config{
		Name:    "mixed-errors-channel",
		URLs:    model.ChannelURLs{{URL: "https://api.example.com"}},
		Enabled: true,
	}
	created, err := store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	// 场景：先遇到500错误（2分钟起），然后遇到401错误（应该还是5分钟）
	duration1, err := store.BumpChannelCooldown(ctx, created.ID, now, 500)
	if err != nil {
		t.Fatalf("首次500错误失败: %v", err)
	}

	if duration1 != 2*time.Minute {
		t.Errorf("500错误初始冷却时间错误: 期望2分钟，实际%v", duration1)
	}

	// 模拟时间推移后遇到401错误
	now2 := now.Add(3 * time.Minute)
	duration2, err := store.BumpChannelCooldown(ctx, created.ID, now2, 401)
	if err != nil {
		t.Fatalf("后续401错误失败: %v", err)
	}

	// 因为之前有2分钟的冷却记录，新的401错误应该基于历史记录进行指数退避
	// 预期: 2min * 2 = 4min（但401首次应该是5分钟）
	// 实际逻辑：有历史记录则基于历史翻倍，无历史则按状态码初始化
	// 这里因为有历史duration_ms，所以是翻倍逻辑：2min * 2 = 4min
	expectedDuration := 4 * time.Minute
	tolerance := 100 * time.Millisecond

	if duration2 < expectedDuration-tolerance || duration2 > expectedDuration+tolerance {
		t.Errorf("混合错误场景冷却时间错误: 期望%v，实际%v",
			expectedDuration, duration2)
	}

	t.Logf("[INFO] 500错误(2min) → 401错误(%v) - 使用指数退避而非重置", duration2)
}

// TestConcurrentCooldownUpdates 验证并发场景下冷却机制的数据一致性
func TestConcurrentCooldownUpdates(t *testing.T) {
	if testing.Short() {
		t.Skip("跳过并发测试（使用 -short 标志）")
	}

	store, cleanup := setupSQLiteTestStore(t)
	defer cleanup()

	ctx := context.Background()

	// 创建测试渠道
	cfg := &model.Config{
		Name:    "concurrent-test",
		URLs:    model.ChannelURLs{{URL: "https://api.example.com"}},
		Enabled: true,
	}
	created, err := store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	// 并发触发10次401错误（足以验证并发安全性）
	const concurrency = 10
	var wg sync.WaitGroup
	for range concurrency {
		wg.Go(func() {
			_, _ = store.BumpChannelCooldown(ctx, created.ID, time.Now(), 401)
		})
	}
	wg.Wait()

	// 验证数据一致性
	until, exists := getChannelCooldownUntil(ctx, store, created.ID)
	if !exists {
		t.Fatal("冷却记录不存在")
	}

	duration := time.Until(until)
	minDuration := util.AuthErrorInitialCooldown - 1*time.Second
	maxDuration := util.MaxCooldownDuration + 1*time.Second

	if duration < minDuration || duration > maxDuration {
		t.Errorf("并发场景冷却时间异常: %v (期望范围: %v - %v)",
			duration, minDuration, maxDuration)
	}

	t.Logf("[INFO] 并发测试通过: %d个并发更新，最终冷却时间=%v", concurrency, duration)
}

// TestConcurrentKeyCooldownUpdates 验证Key级别并发冷却的数据一致性
func TestConcurrentKeyCooldownUpdates(t *testing.T) {
	if testing.Short() {
		t.Skip("跳过并发测试（使用 -short 标志）")
	}

	store, cleanup := setupSQLiteTestStore(t)
	defer cleanup()

	ctx := context.Background()

	// 创建多Key渠道
	cfg := &model.Config{
		Name:    "concurrent-key-test",
		URLs:    model.ChannelURLs{{URL: "https://api.example.com"}},
		Enabled: true,
	}
	created, err := store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	// 创建3个API Keys
	keyNames := []string{"sk-key1", "sk-key2", "sk-key3"}
	keys := make([]*model.APIKey, len(keyNames))
	for i, key := range keyNames {
		keys[i] = &model.APIKey{
			ChannelID:   created.ID,
			KeyIndex:    i,
			APIKey:      key,
			KeyStrategy: model.KeyStrategySequential,
		}
	}
	if err = store.CreateAPIKeysBatch(ctx, keys); err != nil {
		t.Fatalf("批量创建API Keys失败: %v", err)
	}

	// 使用信号量控制并发度为2，避免过多BUSY错误
	sem := make(chan struct{}, 2)
	var wg sync.WaitGroup
	var successCount int32

	// 每个Key更新3次，共9次操作
	for keyIndex := range 3 {
		for range 3 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				_, err := store.BumpKeyCooldown(ctx, created.ID, idx, time.Now(), 401)
				if err == nil {
					atomic.AddInt32(&successCount, 1)
				}
			}(keyIndex)
		}
	}
	wg.Wait()

	t.Logf("[INFO] 并发更新完成: 成功次数=%d/9", successCount)

	// 验证每个Key的冷却状态
	for keyIndex := range 3 {
		until, exists := getKeyCooldownUntil(ctx, store, created.ID, keyIndex)
		if !exists {
			t.Errorf("Key %d 冷却记录不存在", keyIndex)
			continue
		}

		duration := time.Until(until)
		minDuration := util.AuthErrorInitialCooldown - 1*time.Second
		maxDuration := util.MaxCooldownDuration + 1*time.Second

		if duration < minDuration || duration > maxDuration {
			t.Errorf("Key %d 并发场景冷却时间异常: %v (期望范围: %v - %v)",
				keyIndex, duration, minDuration, maxDuration)
		}
	}
}

// TestRaceConditionDetection 竞态条件检测测试
// 使用 go test -race 运行此测试
func TestRaceConditionDetection(t *testing.T) {
	if testing.Short() {
		t.Skip("跳过竞态检测测试（使用 -short 标志）")
	}

	store, cleanup := setupSQLiteTestStore(t)
	defer cleanup()

	ctx := context.Background()

	cfg := &model.Config{
		Name:    "race-test",
		URLs:    model.ChannelURLs{{URL: "https://api.example.com"}},
		Enabled: true,
	}
	created, err := store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	// 创建2个API Keys
	_ = store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-key1", KeyStrategy: model.KeyStrategySequential},
		{ChannelID: created.ID, KeyIndex: 1, APIKey: "sk-key2", KeyStrategy: model.KeyStrategySequential},
	})

	// 并发场景：同时读写冷却状态（降低并发度）
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(3)

		// 写操作：更新渠道冷却
		go func() {
			defer wg.Done()
			_, _ = store.BumpChannelCooldown(ctx, created.ID, time.Now(), 401)
		}()

		// 写操作：更新Key冷却
		go func() {
			defer wg.Done()
			_, _ = store.BumpKeyCooldown(ctx, created.ID, 0, time.Now(), 401)
		}()

		// 读操作：获取渠道配置
		go func() {
			defer wg.Done()
			_, _ = store.GetConfig(ctx, created.ID)
		}()
	}

	wg.Wait()
	t.Log("[INFO] 竞态检测测试通过（使用 go test -race 运行以检测竞态条件）")
}

// getChannelCooldownUntil 获取渠道冷却截止时间（测试辅助函数）
func getChannelCooldownUntil(ctx context.Context, store storage.Store, channelID int64) (time.Time, bool) {
	cfg, err := store.GetConfig(ctx, channelID)
	if err != nil || cfg == nil {
		return time.Time{}, false
	}
	if cfg.CooldownUntil == 0 {
		return time.Time{}, false
	}
	until := time.Unix(cfg.CooldownUntil, 0)
	// 只有未过期的冷却才返回true
	return until, time.Now().Before(until)
}

// getKeyCooldownUntil 获取Key冷却截止时间（测试辅助函数）
func getKeyCooldownUntil(ctx context.Context, store storage.Store, channelID int64, keyIndex int) (time.Time, bool) {
	key, err := store.GetAPIKey(ctx, channelID, keyIndex)
	if err != nil || key == nil {
		return time.Time{}, false
	}
	if key.CooldownUntil == 0 {
		return time.Time{}, false
	}
	until := time.Unix(key.CooldownUntil, 0)
	// 只有未过期的冷却才返回true
	return until, time.Now().Before(until)
}
