package storage

import (
	"testing"
	"time"

	"ccLoad/internal/model"
	sqlstore "ccLoad/internal/storage/sql"
)

/**
 * @brief 验证批量冷却在当前存储方言下同时更新多个模型，并保留已有的较长退避。
 * @param t 测试上下文。
 * @param store 待验证的 SQL 存储实例。
 */
func assertExtendModelCooldowns(t *testing.T, store *sqlstore.SQLStore) {
	t.Helper()
	ctx := t.Context()
	channel, err := store.CreateConfig(ctx, &model.Config{
		Name: "batch-model-cooldown", URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	until := now.Add(time.Minute)
	if _, err := store.BumpModelCooldown(ctx, channel.ID, "longer-model", now, 502); err != nil {
		t.Fatal(err)
	}
	if err := store.SetModelCooldown(ctx, channel.ID, "earlier-model", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	if err := store.ExtendModelCooldowns(ctx, channel.ID, []string{"earlier-model", "longer-model", " new' model "}, until); err != nil {
		t.Fatal(err)
	}
	state, err := store.GetModelCooldownReplicaState(ctx, channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(state) != 3 {
		t.Fatalf("cooldown state = %+v, want three models", state)
	}
	if got := state["longer-model"]; got.Until != now.Add(2*time.Minute).Unix() || got.DurationMs != 120000 {
		t.Fatalf("longer cooldown = %+v, want existing two-minute backoff", got)
	}
	if got := state["new' model"]; got.Until != until.Unix() || got.DurationMs <= 0 || got.DurationMs > 60000 || got != state["earlier-model"] {
		t.Fatalf("inserted cooldown = %+v, extended cooldown = %+v, want matching one-minute cooldowns", got, state["earlier-model"])
	}
	if err := store.ExtendModelCooldowns(ctx, channel.ID, []string{"uncommitted-model", " "}, until); err == nil {
		t.Fatal("expected batch with an empty model to fail")
	}
	cooldowns, err := store.GetAllModelCooldowns(ctx)
	if err != nil || len(cooldowns[channel.ID]) != 3 {
		t.Fatalf("active cooldowns after rejected batch = %+v, err = %v", cooldowns[channel.ID], err)
	}
}

/**
 * @brief 验证 SQLite 的模型冷却批量更新。
 * @param t 测试上下文。
 */
func TestExtendModelCooldowns_SQLite(t *testing.T) {
	t.Parallel()
	store := createTestSQLiteStore(t)
	t.Cleanup(func() { _ = store.Close() })
	assertExtendModelCooldowns(t, store)
}
