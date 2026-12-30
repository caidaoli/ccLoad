package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ccLoad/internal/codexauth"
	"ccLoad/internal/model"
	"ccLoad/internal/oauthcost"
	"ccLoad/internal/privacy"
	sqlstore "ccLoad/internal/storage/sql"
	"ccLoad/internal/util"
)

/**
 * @brief 从已迁移的空库快照创建独立的 SQLite 测试库。
 * @param t 测试上下文。
 * @return 调用方负责关闭的内存库。
 */
func createTestSQLiteStore(t *testing.T) *sqlstore.SQLStore {
	t.Helper()
	store, err := CreateSQLiteStore(":memory:")
	if err != nil {
		t.Fatalf("创建测试 SQLite 失败: %v", err)
	}
	return store.(*sqlstore.SQLStore)
}

func waitForCondition(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !condition() {
		t.Fatal("等待条件超时")
	}
}

func createCodexQuotaChannel(t *testing.T, store Store, now time.Time) int64 {
	t.Helper()
	credentialJSON, err := (&codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: now.Add(time.Hour).Format(time.RFC3339),
		QuotaCostUsage: &oauthcost.Usage{Windows: []*oauthcost.Window{{
			Key: "codex|secondary", WindowSeconds: 7 * 24 * 60 * 60,
			StartedAt: now.Add(-24 * time.Hour).Unix(), ResetAt: now.Add(6 * 24 * time.Hour).Unix(),
		}}},
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	created, err := store.CreateConfig(context.Background(), &model.Config{
		Name: "oauth-ledger", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credentialJSON,
		URLs: model.ChannelURLs{{URL: "https://example.com", Protocols: []string{"codex"}}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return created.ID
}

func allLedgerRows(t *testing.T, store *sqlstore.SQLStore) []sqlstore.OAuthQuotaLedgerReplicaRow {
	t.Helper()
	rows, err := store.ListOAuthQuotaLedgerRangeReplica(context.Background(), 0, math.MaxInt64)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

/**
 * @brief 验证 SQL 存储的刷新授权原子申领、状态读取和不可覆盖回执契约
 * @param t 测试上下文
 * @param store 待验证的独立数据库存储
 */
func assertCodexRefreshJournal(t *testing.T, store Store) {
	t.Helper()
	ctx := context.Background()
	key := codexauth.RefreshGrantKey(codexauth.DefaultClientID, "journal-refresh")
	if receipt, exists, err := store.RefreshRead(ctx, key); err != nil || exists || receipt != nil {
		t.Fatalf("unknown grant = (%q, %v, %v)", receipt, exists, err)
	}
	if err := store.RefreshComplete(ctx, key, []byte(`{"access_token":"unclaimed"}`)); err == nil {
		t.Fatal("unclaimed grant accepted a receipt")
	}

	var claims atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Go(func() {
			claimed, err := store.RefreshClaim(ctx, key, "test-owner")
			if err != nil {
				errs <- err
			}
			if claimed {
				claims.Add(1)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent claim: %v", err)
	}
	if got := claims.Load(); got != 1 {
		t.Fatalf("successful claims = %d, want 1", got)
	}
	if receipt, exists, err := store.RefreshRead(ctx, key); err != nil || !exists || receipt != nil {
		t.Fatalf("pending grant = (%q, %v, %v)", receipt, exists, err)
	}
	want := `{"access_token":"next-access","refresh_token":"next-refresh"}`
	if err := store.RefreshComplete(ctx, key, []byte(want)); err != nil {
		t.Fatal(err)
	}
	if err := store.RefreshComplete(ctx, key, []byte(`{"access_token":"overwrite"}`)); err == nil {
		t.Fatal("completed grant accepted an overwrite")
	}
	if claimed, err := store.RefreshClaim(ctx, key, "test-owner"); err != nil || claimed {
		t.Fatalf("completed claim = (%v, %v), want (false, nil)", claimed, err)
	}
	if receipt, exists, err := store.RefreshRead(ctx, key); err != nil || !exists || string(receipt) != want {
		t.Fatalf("completed grant = (%q, %v, %v), want %q", receipt, exists, err, want)
	}
	otherKey := codexauth.RefreshGrantKey(codexauth.DefaultClientID, "other-refresh")
	if claimed, err := store.RefreshClaim(ctx, otherKey, "test-owner"); err != nil || !claimed {
		t.Fatalf("different grant claim = (%v, %v), want (true, nil)", claimed, err)
	}
	if err := store.RefreshRelease(ctx, otherKey, "other-owner"); err == nil {
		t.Fatal("foreign owner released a claim")
	}
	if err := store.RefreshRelease(ctx, otherKey, "test-owner"); err != nil {
		t.Fatal(err)
	}
	if receipt, exists, err := store.RefreshRead(ctx, otherKey); err != nil || exists || receipt != nil {
		t.Fatalf("released claim = (%q, %v, %v)", receipt, exists, err)
	}
	if err := store.RefreshRelease(ctx, otherKey, "test-owner"); err == nil {
		t.Fatal("duplicate release succeeded")
	}
	if claimed, err := store.RefreshClaim(ctx, otherKey, "next-owner"); err != nil || !claimed {
		t.Fatalf("reclaim = (%v, %v), want (true, nil)", claimed, err)
	}
	if err := store.RefreshRelease(ctx, otherKey, "test-owner"); err == nil {
		t.Fatal("stale owner released a later claim")
	}
	if receipt, exists, err := store.RefreshRead(ctx, otherKey); err != nil || !exists || receipt != nil {
		t.Fatalf("later claim = (%q, %v, %v)", receipt, exists, err)
	}
	if err := store.RefreshComplete(ctx, otherKey, []byte(want)); err != nil {
		t.Fatal(err)
	}
	if err := store.RefreshRelease(ctx, otherKey, "next-owner"); err == nil {
		t.Fatal("completed claim was released")
	}
}

/**
 * @brief 验证 SQLite 刷新 journal 的完整存储契约
 * @param t 测试上下文
 */
func TestCodexRefreshJournal_SQLite(t *testing.T) {
	t.Parallel()
	store := createTestSQLiteStore(t)
	t.Cleanup(func() { _ = store.Close() })
	assertCodexRefreshJournal(t, store)
}

/**
 * @brief 验证刷新 journal 在重启及渠道删除后重导入时仍然保留
 * @param t 测试上下文
 */
func TestCodexRefreshJournal_PersistsAcrossRestartAndChannelReimport(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/refresh.db"
	store, err := CreateSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	channelID := createCodexQuotaChannel(t, store, time.Now())
	cfg, err := store.GetConfig(ctx, channelID)
	if err != nil {
		t.Fatal(err)
	}
	key := codexauth.RefreshGrantKey(codexauth.DefaultClientID, "refresh")
	pendingKey := codexauth.RefreshGrantKey(codexauth.DefaultClientID, "pending-refresh")
	for _, claimKey := range []string{key, pendingKey} {
		if claimed, err := store.RefreshClaim(ctx, claimKey, "test-owner"); err != nil || !claimed {
			t.Fatalf("claim = (%v, %v)", claimed, err)
		}
	}
	want := `{"access_token":"durable-access","refresh_token":"durable-refresh"}`
	if err := store.RefreshComplete(ctx, key, []byte(want)); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteConfig(ctx, channelID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ImportChannelBatch(ctx, []*model.ChannelWithKeys{{Config: cfg}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = CreateSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if receipt, exists, err := store.RefreshRead(ctx, key); err != nil || !exists || string(receipt) != want {
		t.Fatalf("durable receipt = (%q, %v, %v), want %q", receipt, exists, err, want)
	}
	if receipt, exists, err := store.RefreshRead(ctx, pendingKey); err != nil || !exists || receipt != nil {
		t.Fatalf("durable pending grant = (%q, %v, %v)", receipt, exists, err)
	}
	for _, claimKey := range []string{key, pendingKey} {
		if claimed, err := store.RefreshClaim(ctx, claimKey, "test-owner"); err != nil || claimed {
			t.Fatalf("durable claim = (%v, %v), want (false, nil)", claimed, err)
		}
	}
}

/**
 * @brief 验证混合刷新 journal 只使用 SQLite，主库状态与故障不改变权威判断
 * @param t 测试上下文
 */
func TestHybridStore_RefreshJournalUsesSQLiteOnly(t *testing.T) {
	t.Parallel()
	primary := createTestSQLiteStore(t)
	sqlite := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	ctx := context.Background()
	key := codexauth.RefreshGrantKey(codexauth.DefaultClientID, "local-refresh")
	if claimed, err := hybrid.RefreshClaim(ctx, key, "test-owner"); err != nil || !claimed {
		t.Fatalf("local claim = (%v, %v)", claimed, err)
	}
	if receipt, exists, err := primary.RefreshRead(ctx, key); err != nil || exists || receipt != nil {
		t.Fatalf("primary received local claim = (%q, %v, %v)", receipt, exists, err)
	}
	if err := primary.Close(); err != nil {
		t.Fatal(err)
	}
	if err := hybrid.RefreshRelease(ctx, key, "test-owner"); err != nil {
		t.Fatalf("primary outage blocked local release: %v", err)
	}
	if claimed, err := hybrid.RefreshClaim(ctx, key, "test-owner"); err != nil || !claimed {
		t.Fatalf("local reclaim = (%v, %v)", claimed, err)
	}
	if err := hybrid.RefreshComplete(ctx, key, []byte(`{"access_token":"local"}`)); err != nil {
		t.Fatalf("primary outage blocked local receipt: %v", err)
	}
	if _, exists, err := hybrid.RefreshRead(ctx, key); err != nil || !exists {
		t.Fatalf("local receipt during primary outage = (%v, %v)", exists, err)
	}
	livePrimary := createTestSQLiteStore(t)
	fallbackProbe := NewHybridStore(sqlite, livePrimary)
	t.Cleanup(func() { _ = fallbackProbe.Close() })
	if claimed, err := livePrimary.RefreshClaim(ctx, key, "test-owner"); err != nil || !claimed {
		t.Fatalf("primary probe claim = (%v, %v)", claimed, err)
	}
	if err := livePrimary.RefreshComplete(ctx, key, []byte(`{"access_token":"primary"}`)); err != nil {
		t.Fatal(err)
	}
	pendingKey := codexauth.RefreshGrantKey(codexauth.DefaultClientID, "primary-pending")
	if claimed, err := livePrimary.RefreshClaim(ctx, pendingKey, "test-owner"); err != nil || !claimed {
		t.Fatalf("primary pending probe claim = (%v, %v)", claimed, err)
	}
	if err := sqlite.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fallbackProbe.RefreshRead(ctx, key); err == nil {
		t.Fatal("SQLite read failure did not surface")
	}
	if _, err := fallbackProbe.RefreshClaim(ctx, key, "test-owner"); err == nil {
		t.Fatal("SQLite claim failure did not surface")
	}
	if err := fallbackProbe.RefreshRelease(ctx, pendingKey, "test-owner"); err == nil {
		t.Fatal("SQLite release failure did not surface")
	}
	if err := fallbackProbe.RefreshComplete(ctx, pendingKey, []byte(`{"access_token":"fallback"}`)); err == nil {
		t.Fatal("SQLite completion failure did not surface")
	}
	if receipt, exists, err := livePrimary.RefreshRead(ctx, pendingKey); err != nil || !exists || receipt != nil {
		t.Fatalf("SQLite failure mutated primary grant = (%q, %v, %v)", receipt, exists, err)
	}
}

func TestHybridStore_SQLiteSuccessDoesNotWaitForPrimary(t *testing.T) {
	t.Parallel()
	primary := createTestSQLiteStore(t)
	sqlite := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	if err := primary.Close(); err != nil {
		t.Fatalf("关闭主库: %v", err)
	}

	ctx := context.Background()
	created, err := hybrid.CreateConfig(ctx, &model.Config{
		Name:     "sqlite-authority",
		AuthType: model.AuthTypeAPIKey,
		URLs:     model.ChannelURLs{{URL: "https://example.com"}},
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("主库故障不应阻塞 SQLite 写入: %v", err)
	}
	got, err := hybrid.GetConfig(ctx, created.ID)
	if err != nil || got.Name != "sqlite-authority" {
		t.Fatalf("SQLite 权威读取 = (%+v, %v)", got, err)
	}

	logEntry := &model.LogEntry{Time: model.JSONTime{Time: time.Now()}, StatusCode: 200, Message: "local"}
	if err := hybrid.AddLog(ctx, logEntry); err != nil {
		t.Fatalf("主库故障不应阻塞日志写入: %v", err)
	}
	logs, err := hybrid.ListLogs(ctx, time.Time{}, 10, 0, nil)
	if err != nil || len(logs) != 1 {
		t.Fatalf("SQLite 日志 = (%d, %v)", len(logs), err)
	}

	waitForCondition(t, time.Second, func() bool {
		metrics := hybrid.RuntimeMetrics()
		return metrics.PrimarySyncPending > 0 && metrics.PrimarySyncFailures > 0
	})
	if err := hybrid.Ping(ctx); err != nil {
		t.Fatalf("主库故障不应让混合模式离线: %v", err)
	}
}

func TestHybridStore_ChannelFinalStateConvergesToPrimary(t *testing.T) {
	t.Parallel()
	primary := createTestSQLiteStore(t)
	sqlite := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	ctx := context.Background()

	created, err := hybrid.CreateConfig(ctx, &model.Config{
		Name:     "initial",
		AuthType: model.AuthTypeAPIKey,
		URLs: model.ChannelURLs{
			{URL: "https://one.example.com"},
			{URL: "https://two.example.com"},
		},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateConfig: %v", err)
	}
	if err := hybrid.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID: created.ID,
		KeyIndex:  0,
		APIKey:    "secret",
		Priority:  -9,
	}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch: %v", err)
	}
	if err := hybrid.SetAPIKeyDisabled(ctx, created.ID, 0, true); err != nil {
		t.Fatalf("SetAPIKeyDisabled: %v", err)
	}
	if err := hybrid.SetURLDisabled(ctx, created.ID, "https://two.example.com", true); err != nil {
		t.Fatalf("SetURLDisabled: %v", err)
	}
	if _, err := hybrid.BumpModelCooldown(ctx, created.ID, "upstream-model", time.Now(), 429); err != nil {
		t.Fatalf("BumpModelCooldown: %v", err)
	}
	updated := created.Clone()
	updated.Name = "final"
	updated.OAuthQuotaPassthrough = true
	if _, err := hybrid.UpdateConfig(ctx, created.ID, updated); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	waitForCondition(t, 3*time.Second, func() bool {
		cfg, cfgErr := primary.GetConfig(ctx, created.ID)
		keys, keysErr := primary.GetAPIKeys(ctx, created.ID)
		disabled, disabledErr := primary.LoadDisabledURLs(ctx)
		// The model cooldown replicates as its own queued entity, so waiting on
		// the channel state alone can observe a queue that is still draining.
		return cfgErr == nil && cfg.Name == "final" && cfg.OAuthQuotaPassthrough &&
			keysErr == nil && len(keys) == 1 && keys[0].Disabled && keys[0].Priority == -9 &&
			disabledErr == nil && len(disabled[created.ID]) == 1 &&
			hybrid.RuntimeMetrics().PrimarySyncPending == 0
	})
	if pending := hybrid.RuntimeMetrics().PrimarySyncPending; pending != 0 {
		t.Fatalf("同步后仍有 %d 个待处理任务", pending)
	}
	var localUntil, localDuration, primaryUntil, primaryDuration int64
	if err := sqlite.QueryRowContext(ctx, `
		SELECT cooldown_until, cooldown_duration_ms FROM channel_model_cooldowns
		WHERE channel_id = ? AND model = ?
	`, created.ID, "upstream-model").Scan(&localUntil, &localDuration); err != nil {
		t.Fatal(err)
	}
	if err := primary.QueryRowContext(ctx, `
		SELECT cooldown_until, cooldown_duration_ms FROM channel_model_cooldowns
		WHERE channel_id = ? AND model = ?
	`, created.ID, "upstream-model").Scan(&primaryUntil, &primaryDuration); err != nil {
		t.Fatal(err)
	}
	if localUntil != primaryUntil || localDuration != primaryDuration {
		t.Fatalf("模型冷却终态不一致: local=(%d,%d) primary=(%d,%d)",
			localUntil, localDuration, primaryUntil, primaryDuration)
	}
	until := time.Now().Truncate(time.Second).Add(2 * time.Minute)
	if err := hybrid.ExtendModelCooldowns(ctx, created.ID, []string{"batch-model-a", "batch-model-b"}, until); err != nil {
		t.Fatalf("ExtendModelCooldowns: %v", err)
	}
	waitForCondition(t, 3*time.Second, func() bool {
		cooldowns, err := primary.GetAllModelCooldowns(ctx)
		return err == nil && cooldowns[created.ID]["batch-model-a"].Equal(until) &&
			cooldowns[created.ID]["batch-model-b"].Equal(until)
	})
}

func TestHybridStore_OAuthQuotaCostConvergesWithoutReplicaDoubleCount(t *testing.T) {
	t.Parallel()
	primary := createTestSQLiteStore(t)
	sqlite := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	credentialJSON, err := (&codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: now.Add(time.Hour).Format(time.RFC3339),
		QuotaCostUsage: &oauthcost.Usage{Windows: []*oauthcost.Window{{
			Key: "codex|secondary", WindowSeconds: 7 * 24 * 60 * 60,
			StartedAt: now.Add(-24 * time.Hour).Unix(), ResetAt: now.Add(6 * 24 * time.Hour).Unix(),
		}}},
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	created, err := hybrid.CreateConfig(ctx, &model.Config{
		Name: "oauth-cost", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credentialJSON,
		URLs: model.ChannelURLs{{URL: "https://example.com", Protocols: []string{"codex"}}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, func() bool {
		_, getErr := primary.GetConfig(ctx, created.ID)
		return getErr == nil
	})

	if err := hybrid.AddLog(ctx, &model.LogEntry{
		Time: model.JSONTime{Time: now}, ChannelID: created.ID, StatusCode: 200,
		Cost: 2.25, CostMultiplier: 9,
	}); err != nil {
		t.Fatal(err)
	}
	readCost := func(store Store) (int64, bool) {
		cfg, getErr := store.GetConfig(ctx, created.ID)
		if getErr != nil {
			return 0, false
		}
		credential, parseErr := codexauth.ParseCredential([]byte(cfg.OAuthCredential))
		if parseErr != nil {
			return 0, false
		}
		usage := oauthcost.EffectiveUsage(credential.QuotaCostUsage, credential.OAuthUsage)
		views, viewErr := store.OAuthQuotaCostViews(ctx, map[int64]*oauthcost.Usage{created.ID: usage}, now.Add(time.Minute))
		if viewErr != nil {
			return 0, false
		}
		window := views[created.ID].FindWindow("codex|secondary")
		if window == nil {
			return 0, false
		}
		return window.StandardCostMicroUSD, true
	}
	if cost, ok := readCost(sqlite); !ok || cost != 2_250_000 {
		t.Fatalf("SQLite quota cost = (%d, %t), want 2250000", cost, ok)
	}
	cfg, err := hybrid.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	credential, err := codexauth.ParseCredential([]byte(cfg.OAuthCredential))
	if err != nil {
		t.Fatal(err)
	}
	resetAt := now.Add(2 * 24 * time.Hour)
	credential.QuotaCostUsage = oauthcost.Reconcile(credential.QuotaCostUsage, []oauthcost.Sample{{
		Key: "codex|secondary", WindowSeconds: 604800, ResetAt: resetAt,
	}}, now)
	payload, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	updated, err := hybrid.CompareAndSwapOAuthUsage(ctx, created.ID, model.AuthTypeCodexOAuth, cfg.OAuthCredential, payload)
	if err != nil || !updated {
		t.Fatalf("quota window reconciliation = %t, %v", updated, err)
	}
	if cost, ok := readCost(hybrid); !ok || cost != 2_250_000 {
		t.Fatalf("hybrid quota cost = (%d, %t), want 2250000", cost, ok)
	}
	waitForCondition(t, 3*time.Second, func() bool {
		if cost, ok := readCost(primary); !ok || cost != 2_250_000 {
			return false
		}
		cfg, getErr := primary.GetConfig(ctx, created.ID)
		if getErr != nil {
			return false
		}
		credential, parseErr := codexauth.ParseCredential([]byte(cfg.OAuthCredential))
		if parseErr != nil || oauthcost.Find(credential.QuotaCostUsage, "codex|secondary").ResetAt != resetAt.Unix() {
			return false
		}
		logs, listErr := primary.ListLogs(ctx, now.Add(-time.Minute), 10, 0, nil)
		return listErr == nil && len(logs) == 1
	})
}

func TestHybridStore_FullReconcileMirrorsOAuthQuotaLedger(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sqlite := createTestSQLiteStore(t)
	primary := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	release := blockPrimarySync(t, hybrid)
	hybrid.primarySync.configureReconcile(1, hybrid.reconcilePrimary, hybrid.markPrimaryReconcileDirty)
	t.Cleanup(func() { _ = hybrid.Close() })

	now := time.Now().UTC().Truncate(time.Second)
	channelID := createCodexQuotaChannel(t, hybrid, now)
	if _, err := primary.ExecContext(ctx,
		`INSERT INTO oauth_quota_cost_ledger (channel_id, bucket_at, model, window_key, cost_microusd) VALUES (?, ?, ?, '', ?)`,
		channelID, now.Add(-30*24*time.Hour).Unix(), "gpt-5.6-sol", 3_000_000); err != nil {
		t.Fatal(err)
	}
	if err := hybrid.AddLog(ctx, &model.LogEntry{
		Time: model.JSONTime{Time: now.Add(-2 * time.Hour)}, ChannelID: channelID, Model: "gpt-5.6-sol",
		StatusCode: 200, Cost: 1.25, CostMultiplier: 1,
	}); err != nil {
		t.Fatal(err)
	}
	want := allLedgerRows(t, sqlite)
	if len(want) != 1 || want[0].CostMicroUSD != 1_250_000 {
		t.Fatalf("SQLite ledger = %#v", want)
	}
	close(release)
	waitForCondition(t, 5*time.Second, func() bool {
		return reflect.DeepEqual(allLedgerRows(t, primary), want) && hybrid.RuntimeMetrics().PrimarySyncPending == 0
	})
}

func TestHybridStore_OAuthQuotaLedgerEqualDespiteSQLCollationOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sqlite := createTestSQLiteStore(t)
	primary := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })

	// 模拟主库排序规则：两行主键仍不同，但 ORDER BY 与 SQLite 的字节序相反。
	if _, err := primary.ExecContext(ctx, `DROP TABLE oauth_quota_cost_ledger`); err != nil {
		t.Fatal(err)
	}
	if _, err := primary.ExecContext(ctx, `CREATE TABLE oauth_quota_cost_ledger (
		channel_id INTEGER NOT NULL, bucket_at INTEGER NOT NULL,
		model TEXT COLLATE NOCASE NOT NULL, window_key TEXT NOT NULL DEFAULT '', cost_microusd INTEGER NOT NULL,
		PRIMARY KEY (channel_id, bucket_at, model, window_key))`); err != nil {
		t.Fatal(err)
	}
	for _, store := range []*sqlstore.SQLStore{sqlite, primary} {
		for _, modelName := range []string{"B", "a"} {
			if _, err := store.ExecContext(ctx, `INSERT INTO oauth_quota_cost_ledger
				(channel_id, bucket_at, model, window_key, cost_microusd) VALUES (1, 100, ?, '', 1)`, modelName); err != nil {
				t.Fatal(err)
			}
		}
	}
	if reflect.DeepEqual(allLedgerRows(t, sqlite), allLedgerRows(t, primary)) {
		t.Fatal("test setup did not produce different SQL order")
	}
	if _, err := primary.ExecContext(ctx, `CREATE TRIGGER prevent_ledger_rewrite BEFORE DELETE ON oauth_quota_cost_ledger
		BEGIN SELECT RAISE(ABORT, 'unexpected ledger rewrite'); END`); err != nil {
		t.Fatal(err)
	}
	if err := hybrid.copyOAuthQuotaLedgerRange(ctx, 0, 101); err != nil {
		t.Fatalf("identical ledger rows were rewritten: %v", err)
	}
}

func TestHybridStore_CreateUpdateDeleteKeepsTombstone(t *testing.T) {
	t.Parallel()
	primary := createTestSQLiteStore(t)
	sqlite := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	ctx := context.Background()

	created, err := hybrid.CreateConfig(ctx, &model.Config{
		Name: "short-lived", AuthType: model.AuthTypeAPIKey,
		URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateConfig: %v", err)
	}
	token := &model.AuthToken{
		Token:                  "hybrid-delete-channel-token",
		Description:            "hybrid channel restriction",
		RPMLimit:               12,
		IsActive:               true,
		AllowedModels:          []string{"gpt-5"},
		ModelRestrictionMode:   model.ModelRestrictionModeDeny,
		AllowedChannelIDs:      []int64{created.ID},
		ChannelRestrictionMode: model.ChannelRestrictionModeAllow,
	}
	if err := hybrid.CreateAuthToken(ctx, token); err != nil {
		t.Fatalf("CreateAuthToken: %v", err)
	}
	waitForCondition(t, 3*time.Second, func() bool {
		primaryToken, tokenErr := primary.GetAuthToken(ctx, token.ID)
		return tokenErr == nil && primaryToken.RPMLimit == 12 && len(primaryToken.AllowedChannelIDs) == 1 &&
			primaryToken.ModelRestrictionMode == model.ModelRestrictionModeDeny && len(primaryToken.AllowedModels) == 1 && primaryToken.AllowedModels[0] == "gpt-5" &&
			hybrid.RuntimeMetrics().PrimarySyncPending == 0
	})
	if err := hybrid.DeleteConfig(ctx, created.ID); err != nil {
		t.Fatalf("DeleteConfig: %v", err)
	}
	waitForCondition(t, 3*time.Second, func() bool {
		_, getErr := primary.GetConfig(ctx, created.ID)
		primaryToken, tokenErr := primary.GetAuthToken(ctx, token.ID)
		return getErr != nil && tokenErr == nil && primaryToken.RPMLimit == 12 && !primaryToken.IsActive && len(primaryToken.AllowedChannelIDs) == 0 &&
			primaryToken.ModelRestrictionMode == model.ModelRestrictionModeDeny && len(primaryToken.AllowedModels) == 1 && primaryToken.AllowedModels[0] == "gpt-5" &&
			hybrid.RuntimeMetrics().PrimarySyncPending == 0
	})
	if _, err := hybrid.GetConfig(ctx, created.ID); err == nil {
		t.Fatal("SQLite 中被删除的渠道不应复活")
	}
	localToken, err := hybrid.GetAuthToken(ctx, token.ID)
	if err != nil {
		t.Fatalf("GetAuthToken: %v", err)
	}
	if len(localToken.AllowedChannelIDs) != 0 {
		t.Fatalf("SQLite allowed_channel_ids=%v, want empty", localToken.AllowedChannelIDs)
	}
	if localToken.IsActive {
		t.Fatal("SQLite token must be disabled after its last allowed channel is deleted")
	}
}

func TestHybridStore_ChannelReplicaUpdateIsAtomic(t *testing.T) {
	t.Parallel()
	primary := createTestSQLiteStore(t)
	sqlite := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	hybrid.primarySync.retry = 20 * time.Millisecond
	t.Cleanup(func() { _ = hybrid.Close() })
	ctx := context.Background()

	created, err := hybrid.CreateConfig(ctx, &model.Config{
		Name: "before", AuthType: model.AuthTypeAPIKey,
		URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := hybrid.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID: created.ID, KeyIndex: 0, APIKey: "key", ModelScopeAuto: true,
	}}); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, func() bool { return hybrid.RuntimeMetrics().PrimarySyncPending == 0 })

	if _, err := primary.ExecContext(ctx, `
		CREATE TRIGGER reject_replica_key_insert
		BEFORE INSERT ON api_keys
		BEGIN
			SELECT RAISE(FAIL, 'reject key replica');
		END
	`); err != nil {
		t.Fatal(err)
	}
	updated := created.Clone()
	updated.Name = "after"
	if _, err := hybrid.UpdateConfig(ctx, created.ID, updated); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, time.Second, func() bool { return hybrid.RuntimeMetrics().PrimarySyncFailures > 0 })
	primaryConfig, err := primary.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if primaryConfig.Name != "before" {
		t.Fatalf("聚合事务部分提交: primary name=%q", primaryConfig.Name)
	}
	if _, err := primary.ExecContext(ctx, `DROP TRIGGER reject_replica_key_insert`); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, func() bool {
		cfg, getErr := primary.GetConfig(ctx, created.ID)
		return getErr == nil && cfg.Name == "after" && hybrid.RuntimeMetrics().PrimarySyncPending == 0
	})
	key, err := primary.GetAPIKey(ctx, created.ID, 0)
	if err != nil || !key.ModelScopeAuto {
		t.Fatalf("replica lost scope source: key=%+v err=%v", key, err)
	}
}

func TestHybridStore_StaleNaturalKeysConvergeToSQLiteIDs(t *testing.T) {
	t.Parallel()
	primary := createTestSQLiteStore(t)
	sqlite := createTestSQLiteStore(t)
	ctx := context.Background()
	staleChannel, err := primary.CreateConfig(ctx, &model.Config{
		Name: "reused-name", AuthType: model.AuthTypeAPIKey,
		URLs: model.ChannelURLs{{URL: "https://old.example.com"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	filler, err := sqlite.CreateConfig(ctx, &model.Config{
		Name: "filler", AuthType: model.AuthTypeAPIKey,
		URLs: model.ChannelURLs{{URL: "https://filler.example.com"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = filler

	tokenHash := model.HashToken("reused-token")
	staleToken := &model.AuthToken{Token: tokenHash, Description: "old", IsActive: true, CreatedAt: time.Now()}
	if err := primary.CreateAuthToken(ctx, staleToken); err != nil {
		t.Fatal(err)
	}
	fillerToken := &model.AuthToken{Token: model.HashToken("filler"), Description: "filler", IsActive: true, CreatedAt: time.Now()}
	if err := sqlite.CreateAuthToken(ctx, fillerToken); err != nil {
		t.Fatal(err)
	}

	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	currentChannel, err := hybrid.CreateConfig(ctx, &model.Config{
		Name: "reused-name", AuthType: model.AuthTypeAPIKey,
		URLs: model.ChannelURLs{{URL: "https://new.example.com"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	currentToken := &model.AuthToken{Token: tokenHash, Description: "new", IsActive: true, CreatedAt: time.Now()}
	if err := hybrid.CreateAuthToken(ctx, currentToken); err != nil {
		t.Fatal(err)
	}
	if currentChannel.ID == staleChannel.ID || currentToken.ID == staleToken.ID {
		t.Fatal("测试前提失败：SQLite 应分配不同 ID")
	}

	waitForCondition(t, 3*time.Second, func() bool {
		cfg, cfgErr := primary.GetConfig(ctx, currentChannel.ID)
		token, tokenErr := primary.GetAuthTokenByValue(ctx, tokenHash)
		return cfgErr == nil && cfg.Name == "reused-name" &&
			tokenErr == nil && token.ID == currentToken.ID &&
			hybrid.RuntimeMetrics().PrimarySyncPending == 0
	})
	if _, err := primary.GetConfig(ctx, staleChannel.ID); err == nil {
		t.Fatal("主库旧渠道 ID 未清理")
	}
}

func TestHybridStore_OAuthCASHasSingleSQLiteWinner(t *testing.T) {
	t.Parallel()
	primary := createTestSQLiteStore(t)
	sqlite := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	ctx := context.Background()

	created, err := hybrid.CreateConfig(ctx, &model.Config{
		Name: "oauth", AuthType: model.AuthTypeCodexOAuth,
		OAuthCredential: "old", URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateConfig: %v", err)
	}

	var winners atomic.Int64
	var wg sync.WaitGroup
	for _, next := range []string{"winner-a", "winner-b"} {
		wg.Add(1)
		go func(credential string) {
			defer wg.Done()
			updated, casErr := hybrid.CompareAndSwapOAuthCredential(
				ctx, created.ID, model.AuthTypeCodexOAuth, "old", credential,
			)
			if casErr != nil {
				t.Errorf("CAS: %v", casErr)
				return
			}
			if updated {
				winners.Add(1)
			}
		}(next)
	}
	wg.Wait()
	if got := winners.Load(); got != 1 {
		t.Fatalf("CAS winners=%d, want 1", got)
	}
	got, err := hybrid.GetConfig(ctx, created.ID)
	if err != nil || (got.OAuthCredential != "winner-a" && got.OAuthCredential != "winner-b") {
		t.Fatalf("winner credential = (%q, %v)", got.OAuthCredential, err)
	}
	waitForCondition(t, 3*time.Second, func() bool {
		primaryConfig, primaryErr := primary.GetConfig(ctx, created.ID)
		return primaryErr == nil && primaryConfig.OAuthCredential == got.OAuthCredential &&
			hybrid.RuntimeMetrics().PrimarySyncPending == 0
	})
	if err := hybrid.SetChannelCooldown(ctx, created.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	snapshot, err := hybrid.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	disabled, err := hybrid.DisableConfigIfOAuthSnapshotMatches(ctx, snapshot)
	if err != nil || !disabled {
		t.Fatalf("disable OAuth winner = (%v, %v), want (true, nil)", disabled, err)
	}
	local, err := hybrid.GetConfig(ctx, created.ID)
	if err != nil || local.Enabled || local.CooldownUntil != 0 || local.CooldownDurationMs != 0 {
		t.Fatalf("SQLite rejected OAuth state = (%+v, %v)", local, err)
	}
	waitForCondition(t, 3*time.Second, func() bool {
		primaryConfig, primaryErr := primary.GetConfig(ctx, created.ID)
		return primaryErr == nil && !primaryConfig.Enabled && primaryConfig.CooldownUntil == 0 &&
			primaryConfig.CooldownDurationMs == 0 && hybrid.RuntimeMetrics().PrimarySyncPending == 0
	})
}

func TestHybridStore_ChannelAuthTypeChangeConvergesByReplacingPrimaryAggregate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sqlite := createTestSQLiteStore(t)
	primary := createTestSQLiteStore(t)
	if _, err := primary.CreateConfig(ctx, &model.Config{
		Name: "old-api-key", AuthType: model.AuthTypeAPIKey,
		URLs: model.ChannelURLs{{URL: "https://old.example"}}, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	created, err := hybrid.CreateConfig(ctx, &model.Config{
		Name: "new-oauth", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: `{"access_token":"new"}`,
		URLs: model.ChannelURLs{{URL: "https://new.example"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, time.Second, func() bool {
		cfg, getErr := primary.GetConfig(ctx, created.ID)
		return getErr == nil && cfg.Name == "new-oauth" && cfg.AuthType == model.AuthTypeCodexOAuth
	})
}

func TestHybridStore_HighCardinalityDirtyStateCollapsesToFullReconcile(t *testing.T) {
	ctx := context.Background()
	sqlite := createTestSQLiteStore(t)
	primary := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	release := blockPrimarySync(t, hybrid)
	hybrid.primarySync.configureReconcile(2, hybrid.reconcilePrimary, hybrid.markPrimaryReconcileDirty)
	t.Cleanup(func() { _ = hybrid.Close() })

	const configCount = primaryReconcilePageSize + 5
	for i := range configCount {
		if _, err := hybrid.CreateConfig(ctx, &model.Config{
			Name: fmt.Sprintf("bounded-%d", i), AuthType: model.AuthTypeAPIKey,
			URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if pending := hybrid.RuntimeMetrics().PrimarySyncPending; pending != 2 {
		t.Fatalf("pending=%d, want blocker + one full reconciliation", pending)
	}
	close(release)
	waitForCondition(t, 2*time.Second, func() bool {
		configs, listErr := primary.ListConfigs(ctx)
		return listErr == nil && len(configs) == configCount && hybrid.RuntimeMetrics().PrimarySyncPending == 0
	})
}

func TestHybridStore_AnalyticsReadFailureCanUsePrimaryHistory(t *testing.T) {
	t.Parallel()
	primary := createTestSQLiteStore(t)
	sqlite := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	ctx := context.Background()
	if err := primary.AddLog(ctx, &model.LogEntry{
		Time: model.JSONTime{Time: time.Now()}, StatusCode: 200, Message: "history",
	}); err != nil {
		t.Fatalf("seed primary log: %v", err)
	}
	if err := sqlite.Close(); err != nil {
		t.Fatalf("close sqlite: %v", err)
	}
	logs, err := hybrid.ListLogs(ctx, time.Time{}, 10, 0, nil)
	if err != nil || len(logs) != 1 || logs[0].Message != "history" {
		t.Fatalf("history fallback = (%+v, %v)", logs, err)
	}
	if !hybrid.RuntimeMetrics().AnalyticsReadsPrimary {
		t.Fatal("分析读取失败后应记录主库降级")
	}
}

func TestHybridStore_AuthoritativeSQLiteFailureIsReturned(t *testing.T) {
	t.Parallel()
	primary := createTestSQLiteStore(t)
	sqlite := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	if err := sqlite.Close(); err != nil {
		t.Fatalf("close sqlite: %v", err)
	}
	_, err := hybrid.CreateConfig(context.Background(), &model.Config{
		Name: "must-fail", AuthType: model.AuthTypeAPIKey,
		URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true,
	})
	if err == nil {
		t.Fatal("SQLite 权威写失败不能伪装成功")
	}
	if err := hybrid.Ping(context.Background()); err == nil {
		t.Fatal("SQLite 故障必须让健康检查失败")
	}
}

func TestPrimaryWriteBehindDoesNotClearNewGeneration(t *testing.T) {
	t.Parallel()
	w := newPrimaryWriteBehind(10*time.Millisecond, time.Second)
	t.Cleanup(w.close)
	started := make(chan struct{})
	release := make(chan struct{})
	var final atomic.Int64
	w.enqueue("same", "old", func(context.Context) error {
		close(started)
		<-release
		final.Store(1)
		return nil
	})
	<-started
	w.enqueue("same", "new", func(context.Context) error {
		final.Store(2)
		return nil
	})
	close(release)
	waitForCondition(t, time.Second, func() bool { return final.Load() == 2 && w.pending() == 0 })
}

func TestPrimaryWriteBehindRetriesFailedFinalState(t *testing.T) {
	t.Parallel()
	w := newPrimaryWriteBehind(10*time.Millisecond, time.Second)
	t.Cleanup(w.close)
	var attempts atomic.Int64
	w.enqueue("state", "retry", func(context.Context) error {
		if attempts.Add(1) == 1 {
			return errors.New("temporary")
		}
		return nil
	})
	waitForCondition(t, time.Second, func() bool { return attempts.Load() >= 2 && w.pending() == 0 })
	if failures := w.failures.Load(); failures != 1 {
		t.Fatalf("failures=%d, want 1", failures)
	}
}

func TestPrimaryWriteBehindDoesNotRetryBestEffortLogs(t *testing.T) {
	t.Parallel()
	w := newPrimaryWriteBehind(10*time.Millisecond, time.Second)
	t.Cleanup(w.close)
	var attempts atomic.Int64
	w.enqueueBestEffort("logs/latest", "logs", func(context.Context) error {
		attempts.Add(1)
		return errors.New("unavailable")
	})
	waitForCondition(t, time.Second, func() bool { return w.pending() == 0 })
	time.Sleep(30 * time.Millisecond)
	if attempts.Load() != 1 || w.dropped.Load() != 1 {
		t.Fatalf("best effort attempts=%d dropped=%d", attempts.Load(), w.dropped.Load())
	}
}

func TestPrimaryWriteBehindPublishesReconcileOnlyAfterDirtyMarker(t *testing.T) {
	t.Parallel()
	w := newPrimaryWriteBehind(10*time.Millisecond, time.Second)
	t.Cleanup(w.close)
	dirtyStarted := make(chan struct{})
	releaseDirty := make(chan struct{})
	var dirtyOnce sync.Once
	var reconcileRuns atomic.Int64
	w.configureReconcile(1, func(context.Context) error {
		reconcileRuns.Add(1)
		return nil
	}, func() {
		dirtyOnce.Do(func() { close(dirtyStarted) })
		<-releaseDirty
	})

	w.enqueue("first", "first", func(context.Context) error {
		return errors.New("keep pending")
	})
	enqueued := make(chan struct{})
	go func() {
		w.enqueue("second", "second", func(context.Context) error { return nil })
		close(enqueued)
	}()
	<-dirtyStarted
	time.Sleep(20 * time.Millisecond)
	if reconcileRuns.Load() != 0 {
		close(releaseDirty)
		<-enqueued
		t.Fatal("reconciliation ran before its dirty marker was committed")
	}
	close(releaseDirty)
	<-enqueued
	waitForCondition(t, time.Second, func() bool { return reconcileRuns.Load() > 0 })
}

func TestHybridStore_CloseIsIdempotent(t *testing.T) {
	t.Parallel()
	hybrid := NewHybridStore(createTestSQLiteStore(t), createTestSQLiteStore(t))
	if err := hybrid.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := hybrid.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestHybridStore_MySQLWriteBehindIntegration(t *testing.T) {
	dsn := os.Getenv("CCLOAD_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("CCLOAD_TEST_MYSQL_DSN 未设置")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("打开 MySQL 测试库: %v", err)
	}
	pingCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		t.Fatalf("连接 MySQL 测试库: %v", err)
	}
	primary := sqlstore.NewSQLStore(db, "mysql")
	sqlite := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	ctx := context.Background()
	suffix := time.Now().UnixNano()
	localWriteStarted := time.Now()

	created, err := hybrid.CreateConfig(ctx, &model.Config{
		Name:     "writebehind-integration-" + time.Unix(0, suffix).Format("150405.000000000"),
		AuthType: model.AuthTypeAPIKey,
		URLs:     model.ChannelURLs{{URL: "https://example.com"}},
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("SQLite CreateConfig: %v", err)
	}
	if err := hybrid.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID: created.ID, KeyIndex: 0, APIKey: "integration-secret",
	}}); err != nil {
		t.Fatalf("SQLite CreateAPIKeysBatch: %v", err)
	}
	localWriteElapsed := time.Since(localWriteStarted)
	t.Logf("SQLite 请求侧两次写入耗时: %v", localWriteElapsed)
	if localWriteElapsed > 2*time.Second {
		t.Fatalf("主库延迟泄漏到请求侧: 本地写入耗时 %v", localWriteElapsed)
	}

	waitForCondition(t, 20*time.Second, func() bool {
		cfg, cfgErr := primary.GetConfig(ctx, created.ID)
		keys, keyErr := primary.GetAPIKeys(ctx, created.ID)
		return cfgErr == nil && cfg.Name == created.Name && keyErr == nil && len(keys) == 1
	})
	if failures := hybrid.RuntimeMetrics().PrimarySyncFailures; failures != 0 {
		t.Fatalf("MySQL 同步失败次数=%d", failures)
	}
	if err := primary.DeleteConfig(ctx, created.ID); err != nil {
		t.Fatalf("清理 MySQL 测试渠道: %v", err)
	}
}

func TestHybridStore_ChannelManagementCASMarksDirtyOnlyOnSuccess(t *testing.T) {
	t.Parallel()
	primary := createTestSQLiteStore(t)
	sqlite := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	ctx := context.Background()

	created, err := hybrid.CreateConfig(ctx, &model.Config{
		Name: "managed-api-key", AuthType: model.AuthTypeAPIKey,
		URLs: model.ChannelURLs{{URL: "https://api.example.com"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, func() bool {
		cfg, cfgErr := primary.GetConfig(ctx, created.ID)
		return cfgErr == nil && cfg.OAuthCredential == "" && hybrid.RuntimeMetrics().PrimarySyncPending == 0
	})

	envelope := `{"kind":"channel_management","version":1,"profile":"sub2api","settings":{"base_url":"https://panel.example.com","access_token":"hybrid-private-token"},"state":{}}`
	updated, err := hybrid.CompareAndSwapChannelManagement(ctx, created.ID, "", envelope)
	if err != nil || !updated {
		t.Fatalf("successful CAS = (%v, %v), want (true, nil)", updated, err)
	}
	waitForCondition(t, 3*time.Second, func() bool {
		cfg, cfgErr := primary.GetConfig(ctx, created.ID)
		return cfgErr == nil && cfg.OAuthCredential == envelope && hybrid.RuntimeMetrics().PrimarySyncPending == 0
	})

	hybrid.primarySync.mu.Lock()
	generationBeforeStaleCAS := hybrid.primarySync.nextGen
	hybrid.primarySync.mu.Unlock()
	updated, err = hybrid.CompareAndSwapChannelManagement(ctx, created.ID, "", "")
	if err != nil || updated {
		t.Fatalf("stale CAS = (%v, %v), want (false, nil)", updated, err)
	}
	hybrid.primarySync.mu.Lock()
	generationAfterStaleCAS := hybrid.primarySync.nextGen
	hybrid.primarySync.mu.Unlock()
	if generationAfterStaleCAS != generationBeforeStaleCAS {
		t.Fatalf("stale CAS marked channel dirty: generation %d -> %d", generationBeforeStaleCAS, generationAfterStaleCAS)
	}
}

/**
 * @brief 验证成功请求反复清除冷却时，只有确实存在冷却才安排主库同步
 * @param t 测试上下文
 */
func TestHybridStore_ResetCooldownSyncsOnlyWhenCleared(t *testing.T) {
	t.Parallel()
	primary := createTestSQLiteStore(t)
	sqlite := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	ctx := context.Background()

	created, err := hybrid.CreateConfig(ctx, &model.Config{
		Name: "cooldown-reset", URLs: model.ChannelURLs{{URL: "https://api.example.com"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := hybrid.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "test-key"}}); err != nil {
		t.Fatal(err)
	}
	pending := func() int64 { return int64(hybrid.RuntimeMetrics().PrimarySyncPending) }
	until := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		name   string
		set    func() error
		reset  func() (bool, error)
		cooled func() bool ///< 主库中是否存在该冷却。
	}{
		{"channel", func() error { return hybrid.SetChannelCooldown(ctx, created.ID, until) },
			func() (bool, error) { return hybrid.ResetChannelCooldown(ctx, created.ID) },
			func() bool { all, err := primary.GetAllChannelCooldowns(ctx); return err == nil && len(all) == 1 }},
		{"key", func() error { return hybrid.SetKeyCooldown(ctx, created.ID, 0, until) },
			func() (bool, error) { return hybrid.ResetKeyCooldown(ctx, created.ID, 0) },
			func() bool { all, err := primary.GetAllKeyCooldowns(ctx); return err == nil && len(all) == 1 }},
		{"model", func() error { return hybrid.SetModelCooldown(ctx, created.ID, "gpt-4o", until) },
			func() (bool, error) { return hybrid.ResetModelCooldown(ctx, created.ID, "gpt-4o") },
			func() bool { all, err := primary.GetAllModelCooldowns(ctx); return err == nil && len(all) == 1 }},
	} {
		if err := tc.set(); err != nil {
			t.Fatalf("%s: set: %v", tc.name, err)
		}
		waitForCondition(t, 3*time.Second, func() bool { return tc.cooled() && pending() == 0 })

		if cleared, err := tc.reset(); err != nil || !cleared {
			t.Fatalf("%s: first reset = (%v, %v), want (true, nil)", tc.name, cleared, err)
		}
		waitForCondition(t, 3*time.Second, func() bool { return !tc.cooled() && pending() == 0 })

		release := blockPrimarySync(t, hybrid)
		before := pending()
		if cleared, err := tc.reset(); err != nil || cleared {
			t.Fatalf("%s: repeated reset = (%v, %v), want (false, nil)", tc.name, cleared, err)
		}
		if after := pending(); after != before {
			t.Fatalf("%s: repeated reset queued a primary sync: pending %d -> %d", tc.name, before, after)
		}
		close(release)
		waitForCondition(t, 3*time.Second, func() bool { return pending() == 0 })
	}
}

/**
 * @brief 验证日志展示元数据随真实日志独立复制到混合模式主库
 * @param t 测试上下文
 */
func TestHybridStoreDecisionMetadataReplicated(t *testing.T) {
	t.Parallel()
	primary := createTestSQLiteStore(t)
	sqlite := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	ctx := context.Background()
	metadata := &model.ReasoningDecision{Status: "applied", SuggestedEffort: "high", ClientEffort: "xhigh", CostUnknown: true}
	masked := &privacy.Counts{Word: 3}
	estimate := &model.TokenUsageEstimate{InputTokens: 200, OutputTokens: 30}
	breakdown := &util.StandardCostBreakdown{Input: util.CostComponent{Quantity: 20, PricePerMillion: 5000, Cost: 0.1}, Total: 0.1}
	entry := &model.LogEntry{Time: model.JSONTime{Time: time.Now()}, ClientProtocol: "system_one", ReasoningDecision: metadata,
		PrivacyMasked: masked, PrivacyMaskNS: 12345, UsageEstimate: estimate, Model: "jev-latest", StatusCode: 200, Cost: 0.1, InputTokens: 20, CostBreakdown: breakdown,
		ClientIn: new(int64(1)), ClientOut: new(int64(2)), UpstreamIn: new(int64(3)), UpstreamOut: new(int64(4))}
	if err := hybrid.AddLog(ctx, entry); err != nil {
		t.Fatal(err)
	}
	replicated := func(logs []*model.LogEntry) bool {
		return len(logs) == 1 && logs[0].ReasoningDecision != nil && *logs[0].ReasoningDecision == *metadata &&
			logs[0].PrivacyMasked != nil && *logs[0].PrivacyMasked == *masked && logs[0].PrivacyMaskNS == entry.PrivacyMaskNS &&
			logs[0].UsageEstimate != nil && *logs[0].UsageEstimate == *estimate &&
			logs[0].CostBreakdown != nil && *logs[0].CostBreakdown == *breakdown && logs[0].InputTokens == 20 && logs[0].Cost == 0.1 &&
			logs[0].ClientIn != nil && *logs[0].ClientIn == 1 && logs[0].ClientOut != nil && *logs[0].ClientOut == 2 &&
			logs[0].UpstreamIn != nil && *logs[0].UpstreamIn == 3 && logs[0].UpstreamOut != nil && *logs[0].UpstreamOut == 4
	}
	filter := &model.LogFilter{ClientProtocol: "system_one"}
	logs, err := hybrid.ListLogs(ctx, time.Time{}, 10, 0, filter)
	if err != nil || !replicated(logs) {
		t.Fatalf("SQLite metadata = %+v, error = %v", logs, err)
	}
	waitForCondition(t, time.Second, func() bool {
		logs, err := primary.ListLogs(ctx, time.Time{}, 10, 0, filter)
		return err == nil && replicated(logs)
	})
}

func TestHybridStore_ChannelAndKeyTransactionsConverge(t *testing.T) {
	t.Parallel()
	primary := createTestSQLiteStore(t)
	sqlite := createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	ctx := context.Background()
	cfg, err := hybrid.CreateConfigWithAPIKeys(ctx, &model.Config{
		Name: "atomic-keys", URLs: model.ChannelURLs{{URL: "https://example.com"}},
		Enabled: true, ModelEntries: []model.ModelEntry{{Model: "a"}},
	}, []*model.APIKey{{KeyIndex: 0, APIKey: "old", AllowedModels: []string{"a"}, ModelScopeAuto: true}})
	if err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, func() bool {
		keys, err := primary.GetAPIKeys(ctx, cfg.ID)
		return err == nil && len(keys) == 1 && keys[0].APIKey == "old"
	})
	cfg.Name = "replaced-keys"
	cfg, err = hybrid.UpdateChannelIfEditVersion(ctx, cfg.ID, cfg, []*model.APIKey{{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "new", AllowedModels: []string{"a"}, ModelScopeAuto: true}}, true, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 3*time.Second, func() bool {
		got, err := primary.GetConfig(ctx, cfg.ID)
		keys, keyErr := primary.GetAPIKeys(ctx, cfg.ID)
		return err == nil && keyErr == nil && got.Name == "replaced-keys" && len(keys) == 1 && keys[0].APIKey == "new"
	})
	keys, err := hybrid.GetAPIKeys(ctx, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	matched, err := hybrid.UpdateModelStateAndAPIKeyScopesIfSnapshotMatches(ctx, cfg,
		[]model.ModelEntry{{Model: "a"}, {Model: "b"}}, "", keys,
		map[int]model.APIKeyModelScope{0: {AllowedModels: []string{"a", "b"}, DetectedModels: []string{"a", "b"}, ModelScopeAuto: true}},
	)
	if err != nil || !matched {
		t.Fatalf("discovery transaction matched=%v err=%v", matched, err)
	}
	waitForCondition(t, 3*time.Second, func() bool {
		got, err := primary.GetConfig(ctx, cfg.ID)
		keys, keyErr := primary.GetAPIKeys(ctx, cfg.ID)
		return err == nil && keyErr == nil && len(got.ModelEntries) == 2 && len(keys) == 1 &&
			reflect.DeepEqual(keys[0].AllowedModels, []string{"a", "b"}) && keys[0].ModelScopeAuto
	})
}

/**
 * @brief 让主库同步 worker 停在一个 best-effort 任务上，便于观察排队状态。
 * @param t 测试上下文。
 * @param h 待阻塞的混合存储。
 * @return 关闭后放行 worker 的通道。
 */
func blockPrimarySync(t *testing.T, h *HybridStore) chan struct{} {
	t.Helper()
	release, started := make(chan struct{}), make(chan struct{})
	h.primarySync.enqueueBestEffort("test/block", "test blocker", func(ctx context.Context) error {
		close(started)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	<-started
	return release
}
