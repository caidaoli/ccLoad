//go:build sonic

package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/codexauth"
	"ccLoad/internal/config"
	"ccLoad/internal/model"
	"ccLoad/internal/oauthcost"
	"ccLoad/internal/privacy"
	"ccLoad/internal/storage/schema"
	sqlstore "ccLoad/internal/storage/sql"
	"ccLoad/internal/util"

	"github.com/tidwall/sjson"
	_ "modernc.org/sqlite"
)

// openTestDB 创建一个干净的 SQLite 内存数据库用于迁移测试
func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestMigrate_SQLite_BackfillsOAuthQuotaLedgerWithLegacyBaseline 走真实的重开库迁移路径。
func TestMigrate_SQLite_BackfillsOAuthQuotaLedgerWithLegacyBaseline(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	store, err := createSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	credentialJSON, err := (&codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: now.Add(time.Hour).Format(time.RFC3339),
		QuotaCostUsage: &oauthcost.Usage{Windows: []*oauthcost.Window{
			{Key: "codex|primary", WindowSeconds: 5 * 60 * 60,
				StartedAt: now.Add(-time.Hour).Unix(), ResetAt: now.Add(4 * time.Hour).Unix()},
			{Key: "codex|secondary", WindowSeconds: 7 * 24 * 60 * 60,
				StartedAt: now.Add(-3 * 24 * time.Hour).Unix(), ResetAt: now.Add(4 * 24 * time.Hour).Unix()},
			{Key: "gpt-reserve|secondary", Family: oauthcost.FamilyCodexReserve, WindowSeconds: 7 * 24 * 60 * 60,
				StartedAt: now.Add(-7*24*time.Hour - time.Hour).Unix(), ResetAt: now.Add(-time.Hour).Unix()},
		}},
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	for i, legacy := range []int64{100_000, 5_000_000, 9_000_000} {
		credentialJSON, err = sjson.Set(credentialJSON, fmt.Sprintf("quota_cost_usage.windows.%d.standard_cost_microusd", i), legacy)
		if err != nil {
			t.Fatal(err)
		}
	}
	created, err := store.CreateConfig(ctx, &model.Config{
		Name: "ledger-backfill", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credentialJSON,
		URLs: model.ChannelURLs{{URL: "https://example.com", Protocols: []string{"codex"}}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	corrupt, err := store.CreateConfig(ctx, &model.Config{
		Name: "corrupt-ledger-backfill", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credentialJSON,
		URLs: model.ChannelURLs{{URL: "https://example.com", Protocols: []string{"codex"}}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ExecContext(ctx, "UPDATE channels SET oauth_credential = ? WHERE id = ?", "{broken", corrupt.ID); err != nil {
		t.Fatal(err)
	}
	oversized, err := store.CreateConfig(ctx, &model.Config{
		Name: "oversized-ledger-backfill", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credentialJSON,
		URLs: model.ChannelURLs{{URL: "https://example.com", Protocols: []string{"codex"}}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	oversizedJSON := credentialJSON
	for path, value := range map[string]int64{
		"quota_cost_usage.windows.0.window_seconds": 1 << 55,
		"quota_cost_usage.windows.0.started_at":     1,
		"quota_cost_usage.windows.0.reset_at":       2,
	} {
		oversizedJSON, err = sjson.Set(oversizedJSON, path, value)
		if err != nil {
			t.Fatal(err)
		}
	}
	if !json.Valid([]byte(oversizedJSON)) {
		t.Fatal("oversized fixture is not valid JSON")
	}
	if _, err := store.ExecContext(ctx, "UPDATE channels SET oauth_credential = ? WHERE id = ?", oversizedJSON, oversized.ID); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []struct {
		at   time.Time
		cost float64
	}{
		{now.Add(-2 * 24 * time.Hour), 1.5},
		{now.Add(-30 * time.Minute), 0.5},
	} {
		if err := store.AddLog(ctx, &model.LogEntry{
			Time: model.JSONTime{Time: entry.at}, ChannelID: created.ID, Model: "gpt-5.6-sol",
			StatusCode: 200, Cost: entry.cost, CostMultiplier: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CleanupLogsBefore(ctx, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = ?", oauthQuotaCostLedgerMigrationVersion); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopen := func() *sqlstore.SQLStore {
		t.Helper()
		reopened, openErr := createSQLiteStore(path)
		if openErr != nil {
			t.Fatal(openErr)
		}
		t.Cleanup(func() { _ = reopened.Close() })
		return reopened
	}
	assertCosts := func(s *sqlstore.SQLStore) {
		t.Helper()
		cfg, getErr := s.GetConfig(ctx, created.ID)
		if getErr != nil {
			t.Fatal(getErr)
		}
		credential, parseErr := codexauth.ParseCredential([]byte(cfg.OAuthCredential))
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		views, viewErr := s.OAuthQuotaCostViews(ctx, map[int64]*oauthcost.Usage{
			created.ID: oauthcost.EffectiveUsage(credential.QuotaCostUsage, credential.OAuthUsage),
		}, now.Add(time.Second))
		if viewErr != nil {
			t.Fatal(viewErr)
		}
		view := views[created.ID]
		for key, want := range map[string]int64{
			"codex|primary":         500_000,
			"codex|secondary":       5_000_000,
			"gpt-reserve|secondary": 0,
		} {
			window := view.FindWindow(key)
			if window == nil || window.StandardCostMicroUSD != want {
				t.Fatalf("%s cost = %#v, want %d (view %#v)", key, window, want, view)
			}
		}
	}

	// 旧窗口时长若溢出 Duration，启动迁移曾在推进窗口时无限循环。
	type openResult struct {
		store *sqlstore.SQLStore
		err   error
	}
	opened := make(chan openResult, 1)
	go func() {
		s, openErr := createSQLiteStore(path)
		opened <- openResult{store: s, err: openErr}
	}()
	var migrated *sqlstore.SQLStore
	select {
	case result := <-opened:
		if result.err != nil {
			t.Fatal(result.err)
		}
		migrated = result.store
		t.Cleanup(func() { _ = migrated.Close() })
	case <-time.After(10 * time.Second):
		t.Fatal("SQLite migration hung on an oversized legacy window")
	}
	assertCosts(migrated)
	if err := migrated.Close(); err != nil {
		t.Fatal(err)
	}
	assertCosts(reopen())
}

func TestMigrateDailyChannelChecks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		hours            string
		minutes, enabled int
	}{
		{"5", 300, 1}, {"0.5", 30, 1}, {"0.01", 1, 1},
		{"0.51", 31, 1}, {"48", 1440, 1}, {"0", 300, 0},
	} {
		t.Run(tc.hours, func(t *testing.T) {
			t.Parallel()
			db, ctx := openTestDB(t), context.Background()
			// Start with an actual legacy table, before the new columns exist.
			_, err := db.ExecContext(ctx, `CREATE TABLE channels (
				id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, url TEXT NOT NULL,
				priority INTEGER NOT NULL DEFAULT 0, enabled INTEGER NOT NULL DEFAULT 1,
				scheduled_check_enabled INTEGER NOT NULL DEFAULT 0,
				cooldown_until INTEGER NOT NULL DEFAULT 0, cooldown_duration_ms INTEGER NOT NULL DEFAULT 0,
				created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
				INSERT INTO channels(id,name,url,scheduled_check_enabled,created_at,updated_at)
				VALUES(1,'legacy','https://example.com',1,1,1);
				CREATE TABLE system_settings (key TEXT PRIMARY KEY, value TEXT NOT NULL, value_type TEXT NOT NULL,
				description TEXT NOT NULL, default_value TEXT NOT NULL, updated_at INTEGER NOT NULL);`)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO system_settings VALUES('channel_check_interval_hours',?,'float','','5',1)`, tc.hours); err != nil {
				t.Fatal(err)
			}
			if err := migrate(ctx, db, DialectSQLite); err != nil {
				t.Fatal(err)
			}
			var minutes, enabled, remaining int
			var start string
			if err := db.QueryRowContext(ctx, `SELECT scheduled_check_interval_minutes,scheduled_check_start_time,scheduled_check_enabled FROM channels WHERE id=1`).Scan(&minutes, &start, &enabled); err != nil {
				t.Fatal(err)
			}
			if minutes != tc.minutes || start != "00:00" || enabled != tc.enabled {
				t.Fatalf("schedule=%d/%s/%d", minutes, start, enabled)
			}
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM system_settings WHERE key='channel_check_interval_hours'`).Scan(&remaining); err != nil || remaining != 0 {
				t.Fatalf("legacy setting remains: %d, %v", remaining, err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE channels SET scheduled_check_interval_minutes=17,scheduled_check_start_time='08:30' WHERE id=1`); err != nil {
				t.Fatal(err)
			}
			if err := migrate(ctx, db, DialectSQLite); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRowContext(ctx, `SELECT scheduled_check_interval_minutes,scheduled_check_start_time FROM channels WHERE id=1`).Scan(&minutes, &start); err != nil {
				t.Fatal(err)
			}
			if minutes != 17 || start != "08:30" {
				t.Fatalf("repeat migration overwrote schedule: %d/%s", minutes, start)
			}
		})
	}
}

/**
 * @brief 验证旧库迁移保留令牌白名单语义，为缺列渠道补齐默认探活配置，并保留已有探活设置。
 * @param t 测试上下文。
 */
func TestMigrateSQLiteReachabilityAndModelRestrictionDefaults(t *testing.T) {
	t.Parallel()
	db, ctx := openTestDB(t), context.Background()
	_, err := db.ExecContext(ctx, `CREATE TABLE channels (
		id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, url TEXT NOT NULL,
		priority INTEGER NOT NULL DEFAULT 0, enabled INTEGER NOT NULL DEFAULT 1,
		cooldown_until INTEGER NOT NULL DEFAULT 0, cooldown_duration_ms INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
		INSERT INTO channels (id,name,url,created_at,updated_at) VALUES(1,'legacy','https://example.com',1,1);
		CREATE TABLE auth_tokens (id INTEGER PRIMARY KEY, token TEXT NOT NULL UNIQUE,
		created_at INTEGER NOT NULL, expires_at INTEGER, is_active INTEGER NOT NULL DEFAULT 1,
		allowed_models TEXT NOT NULL DEFAULT '');
		INSERT INTO auth_tokens (id,token,created_at,allowed_models) VALUES(1,'legacy-token',1,'["model-1"]');`)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatal(err)
	}
	var enabled, interval int
	if err := db.QueryRowContext(ctx, `SELECT reachability_enabled, reachability_interval_minutes FROM channels WHERE id = 1`).Scan(&enabled, &interval); err != nil {
		t.Fatal(err)
	}
	if enabled != 0 || interval != 15 {
		t.Fatalf("legacy reachability = %d/%d, want 0/15", enabled, interval)
	}
	var mode, models string
	if err := db.QueryRowContext(ctx, `SELECT model_restriction_mode, allowed_models FROM auth_tokens WHERE id = 1`).Scan(&mode, &models); err != nil {
		t.Fatal(err)
	}
	if mode != "allow" || models != `["model-1"]` {
		t.Fatalf("legacy model restriction = %q/%q, want allow/[model-1]", mode, models)
	}
	if _, err := db.ExecContext(ctx, `UPDATE channels SET reachability_enabled = 1, reachability_interval_minutes = 300 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT reachability_enabled, reachability_interval_minutes FROM channels WHERE id = 1`).Scan(&enabled, &interval); err != nil {
		t.Fatal(err)
	}
	if enabled != 1 || interval != 300 {
		t.Fatalf("existing reachability after migration = %d/%d, want 1/300", enabled, interval)
	}
}

func TestMigrate_SQLite_AddsProtocolTransformModeWithAutoDefault(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE channels (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE,
			url TEXT NOT NULL,
			priority INTEGER NOT NULL DEFAULT 0,
			channel_type TEXT NOT NULL DEFAULT 'anthropic',
			enabled INTEGER NOT NULL DEFAULT 1,
			cooldown_until INTEGER NOT NULL DEFAULT 0,
			cooldown_duration_ms INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		);
		INSERT INTO channels(name, url, channel_type, created_at, updated_at)
		VALUES('legacy', 'https://example.com
https://example.com/v1/messages#', 'codex', 1, 1)
	`); err != nil {
		t.Fatalf("create legacy channels: %v", err)
	}

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate legacy channels: %v", err)
	}
	columns, err := sqliteExistingColumns(ctx, db, "channels")
	if err != nil {
		t.Fatalf("list channels columns: %v", err)
	}
	if !columns["protocol_transform_mode"] {
		t.Fatalf("channels missing protocol_transform_mode: %v", columns)
	}
	if !columns["auth_type"] || !columns["oauth_credential"] {
		t.Fatalf("channels missing Codex auth columns: %v", columns)
	}
	var mode string
	if err := db.QueryRowContext(ctx, "SELECT protocol_transform_mode FROM channels WHERE name='legacy'").Scan(&mode); err != nil {
		t.Fatalf("read migrated mode: %v", err)
	}
	if mode != "auto" {
		t.Fatalf("migrated mode=%q, want auto", mode)
	}
	var channelID int64
	var legacyChannelType, authType string
	var credential sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT id, channel_type, auth_type, oauth_credential FROM channels WHERE name='legacy'").Scan(&channelID, &legacyChannelType, &authType, &credential); err != nil {
		t.Fatalf("read migrated auth fields: %v", err)
	}
	if legacyChannelType != "codex" {
		t.Fatalf("migration changed historical channel_type=%q, want codex", legacyChannelType)
	}
	if authType != model.AuthTypeAPIKey || credential.Valid {
		t.Fatalf("migrated auth fields=(%q, %v), want (%q, NULL)", authType, credential, model.AuthTypeAPIKey)
	}
	store := sqlstore.NewSQLStore(db, "sqlite")
	loaded, err := store.GetConfig(ctx, channelID)
	if err != nil {
		t.Fatalf("load migrated channel through store: %v", err)
	}
	if loaded.OAuthCredential != "" {
		t.Fatalf("store OAuthCredential=%q, want empty", loaded.OAuthCredential)
	}
	var rawURLs string
	if err := db.QueryRowContext(ctx, "SELECT url FROM channels WHERE name='legacy'").Scan(&rawURLs); err != nil {
		t.Fatalf("read migrated URLs: %v", err)
	}
	var urls model.ChannelURLs
	if err := json.Unmarshal([]byte(rawURLs), &urls); err != nil {
		t.Fatalf("migrated URLs are not structured JSON: %v (%q)", err, rawURLs)
	}
	if len(urls) != 2 || urls[0].URL != "https://example.com" || urls[0].Exact ||
		urls[1].URL != "https://example.com/v1/messages" || !urls[1].Exact {
		t.Fatalf("migrated URLs=%+v", urls)
	}
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("second migrate must be idempotent: %v", err)
	}
}

func TestMigrate_SQLite_RenamesLegacyCodexCredentialToOAuthCredential(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE channels (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE,
			url TEXT NOT NULL,
			priority INTEGER NOT NULL DEFAULT 0,
			channel_type TEXT NOT NULL DEFAULT 'anthropic',
			auth_type TEXT NOT NULL DEFAULT 'api_key',
			codex_credential TEXT NOT NULL DEFAULT '',
			enabled INTEGER NOT NULL DEFAULT 1,
			cooldown_until INTEGER NOT NULL DEFAULT 0,
			cooldown_duration_ms INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		);
		INSERT INTO channels(name, url, auth_type, codex_credential, created_at, updated_at)
		VALUES('codex-user', 'https://example.com', 'codex_oauth', '{"access_token":"at-secret"}', 1, 1)
	`); err != nil {
		t.Fatalf("create legacy Codex channel: %v", err)
	}

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate legacy Codex channel: %v", err)
	}
	var authType, credential string
	if err := db.QueryRowContext(ctx,
		"SELECT auth_type, oauth_credential FROM channels WHERE name='codex-user'",
	).Scan(&authType, &credential); err != nil {
		t.Fatalf("read migrated OAuth credential: %v", err)
	}
	if authType != model.AuthTypeCodexOAuth || credential != `{"access_token":"at-secret"}` {
		t.Fatalf("migrated auth=(%q, %q)", authType, credential)
	}
	columns, err := sqliteExistingColumns(ctx, db, "channels")
	if err != nil {
		t.Fatalf("list migrated channel columns: %v", err)
	}
	if columns["codex_credential"] || !columns["oauth_credential"] {
		t.Fatalf("credential column was not renamed: %v", columns)
	}

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
}

func TestMigrate_SQLite_FullFlow(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	// 首次迁移
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}

	// 验证核心表存在
	tables := []string{"channels", "api_keys", "channel_models", "auth_tokens",
		"system_settings", "web_sessions", "logs", "schema_migrations"}
	for _, tbl := range tables {
		var name string
		err := db.QueryRowContext(ctx,
			"SELECT name FROM sqlite_master WHERE type='table' AND name=?", tbl,
		).Scan(&name)
		if err != nil {
			t.Errorf("table %s not found: %v", tbl, err)
		}
	}

	// 验证 system_settings 已初始化默认值
	var count int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM system_settings").Scan(&count); err != nil {
		t.Fatalf("count settings: %v", err)
	}
	if count == 0 {
		t.Fatal("expected default settings to be initialized")
	}

	// 验证特定默认设置
	var val string
	if err := db.QueryRowContext(ctx,
		"SELECT value FROM system_settings WHERE key='log_retention_days'",
	).Scan(&val); err != nil {
		t.Fatalf("get log_retention_days: %v", err)
	}
	if val != "7" {
		t.Errorf("log_retention_days=%q, want %q", val, "7")
	}

	var valueType, defaultValue string
	if err := db.QueryRowContext(ctx, `
		SELECT value, value_type, default_value
		FROM system_settings
		WHERE key = 'global_cooldown_detection_rules'
	`).Scan(&val, &valueType, &defaultValue); err != nil {
		t.Fatalf("get global_cooldown_detection_rules: %v", err)
	}
	if val != "{}" || valueType != "json" || defaultValue != "{}" {
		t.Fatalf("global_cooldown_detection_rules=%q/%q/%q, want {}/json/{}", val, valueType, defaultValue)
	}
}

func TestMigrate_SQLite_AntigravitySensitiveWordsDefault(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()
	const wantDefault = `["API","proxy","Claude","Anthropic"]`

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate new database: %v", err)
	}

	assertSetting := func(wantValue, wantDefaultValue string) {
		t.Helper()
		var value, defaultValue string
		if err := db.QueryRowContext(ctx, `
			SELECT value, default_value
			FROM system_settings
			WHERE key = 'antigravity_sensitive_words'
		`).Scan(&value, &defaultValue); err != nil {
			t.Fatalf("query antigravity_sensitive_words: %v", err)
		}
		if value != wantValue || defaultValue != wantDefaultValue {
			t.Fatalf("antigravity_sensitive_words value/default=%q/%q, want %q/%q", value, defaultValue, wantValue, wantDefaultValue)
		}
	}

	assertSetting(wantDefault, wantDefault)

	if _, err := db.ExecContext(ctx, `
		UPDATE system_settings
		SET value = '[]', default_value = '[]'
		WHERE key = 'antigravity_sensitive_words'
	`); err != nil {
		t.Fatalf("restore legacy default: %v", err)
	}
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate legacy default: %v", err)
	}
	assertSetting(wantDefault, wantDefault)

	const previousDefault = `["API","proxy"]`
	if _, err := db.ExecContext(ctx, `
		UPDATE system_settings
		SET value = ?, default_value = ?
		WHERE key = 'antigravity_sensitive_words'
	`, previousDefault, previousDefault); err != nil {
		t.Fatalf("restore previous default: %v", err)
	}
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate previous default: %v", err)
	}
	assertSetting(wantDefault, wantDefault)

	const customValue = `["custom"]`
	if _, err := db.ExecContext(ctx, `
		UPDATE system_settings
		SET value = ?, default_value = ?
		WHERE key = 'antigravity_sensitive_words'
	`, customValue, previousDefault); err != nil {
		t.Fatalf("set custom value: %v", err)
	}
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("refresh custom value metadata: %v", err)
	}
	assertSetting(customValue, wantDefault)
}

func TestMigrate_SQLite_RaisedDefaultsMigrateUntouchedValues(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate new database: %v", err)
	}
	legacy := func(key, value, defaultValue string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE system_settings SET value = ?, default_value = ? WHERE key = ?`,
			value, defaultValue, key); err != nil {
			t.Fatalf("restore legacy %s: %v", key, err)
		}
	}
	assertSetting := func(key, wantValue, wantDefault string) {
		t.Helper()
		var value, defaultValue string
		if err := db.QueryRowContext(ctx, `SELECT value, default_value FROM system_settings WHERE key = ?`, key).
			Scan(&value, &defaultValue); err != nil {
			t.Fatalf("query %s: %v", key, err)
		}
		if value != wantValue || defaultValue != wantDefault {
			t.Fatalf("%s value/default=%q/%q, want %q/%q", key, value, defaultValue, wantValue, wantDefault)
		}
	}

	assertSetting("max_body_bytes", "33554432", "33554432")
	assertSetting("non_stream_timeout", "600", "600")

	legacy("max_body_bytes", "10485760", "10485760")
	legacy("non_stream_timeout", "300", "120")
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate legacy defaults: %v", err)
	}
	assertSetting("max_body_bytes", "33554432", "33554432")
	assertSetting("non_stream_timeout", "300", "600")
}

func TestMigrateSQLite_BackfillsClientProtocolFromHistoricalModels(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}
	verifyClientProtocolBackfill(t, ctx, db, DialectSQLite, func(ctx context.Context, db *sql.DB) error {
		return migrate(ctx, db, DialectSQLite)
	})
}

func TestBackfillLogsClientProtocolBatches_ProcessesAllRowsAcrossBatches(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}

	const rowCount = 5
	for i := 1; i <= rowCount; i++ {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO logs (time, model, log_source, status_code, message)
			VALUES (?, 'claude-sonnet-5', 'proxy', 200, 'ok')
		`, i); err != nil {
			t.Fatalf("insert log %d: %v", i, err)
		}
	}

	// batchSize=2 强制多批循环，验证批间推进直到清零
	if err := backfillLogsClientProtocolBatches(ctx, db, DialectSQLite, 2); err != nil {
		t.Fatalf("backfill batches: %v", err)
	}

	var filled int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM logs WHERE log_source = 'proxy' AND client_protocol = 'anthropic'",
	).Scan(&filled); err != nil {
		t.Fatalf("count filled rows: %v", err)
	}
	if filled != rowCount {
		t.Fatalf("filled rows = %d, want %d", filled, rowCount)
	}
}

func verifyClientProtocolBackfill(
	t *testing.T,
	ctx context.Context,
	db *sql.DB,
	dialect Dialect,
	migrateDB func(context.Context, *sql.DB) error,
) {
	t.Helper()
	testCases := []struct {
		time           int64
		model          string
		logSource      string
		clientProtocol string
		wantProtocol   string
	}{
		{1, "gpt-5.6-sol", "proxy", "", "codex"},
		{2, "OpenAI/GPT-5.4", "proxy", "", "codex"},
		{3, "codex-mini-latest", "proxy", "", "codex"},
		{4, "claude-sonnet-5", "proxy", "", "anthropic"},
		{5, "anthropic/opus-4-8", "proxy", "", "anthropic"},
		{6, "google/gemini-3.6-flash", "proxy", "", "gemini"},
		{7, "grok-4.5", "proxy", "", "openai"},
		{8, "", "proxy", "", "openai"},
		{9, "gpt-5.6-sol", "scheduled_check", "", ""},
		{10, "gpt-5.6-sol", "proxy", "gemini", "gemini"},
	}
	for _, tc := range testCases {
		if _, err := db.ExecContext(ctx, rebindIfPostgres(dialect, `
			INSERT INTO logs (time, model, log_source, client_protocol, status_code, message)
			VALUES (?, ?, ?, ?, 200, 'ok')
		`), tc.time, tc.model, tc.logSource, tc.clientProtocol); err != nil {
			t.Fatalf("insert log time=%d: %v", tc.time, err)
		}
	}
	if _, err := db.ExecContext(ctx, rebindIfPostgres(dialect, "DELETE FROM schema_migrations WHERE version = ?"), clientProtocolBackfillMigrationVersion); err != nil {
		t.Fatalf("reset client protocol migration: %v", err)
	}

	if err := migrateDB(ctx, db); err != nil {
		t.Fatalf("backfill client protocol: %v", err)
	}
	for _, tc := range testCases {
		var got string
		if err := db.QueryRowContext(ctx, rebindIfPostgres(dialect, "SELECT client_protocol FROM logs WHERE time = ?"), tc.time).Scan(&got); err != nil {
			t.Fatalf("query log time=%d: %v", tc.time, err)
		}
		if got != tc.wantProtocol {
			t.Errorf("model=%q source=%q protocol=%q, want %q", tc.model, tc.logSource, got, tc.wantProtocol)
		}
	}
	if _, err := db.ExecContext(ctx, rebindIfPostgres(dialect, `
		INSERT INTO logs (time, model, log_source, status_code, message)
		VALUES (11, 'gpt-5.6-terra', 'proxy', 200, 'after migration')
	`)); err != nil {
		t.Fatalf("insert post-migration log: %v", err)
	}
	if err := migrateDB(ctx, db); err != nil {
		t.Fatalf("idempotent migrate: %v", err)
	}
	var postMigrationProtocol string
	if err := db.QueryRowContext(ctx, "SELECT client_protocol FROM logs WHERE time = 11").Scan(&postMigrationProtocol); err != nil {
		t.Fatalf("query post-migration log: %v", err)
	}
	if postMigrationProtocol != "" {
		t.Fatalf("post-migration protocol=%q, want empty", postMigrationProtocol)
	}
}

func TestMigrate_SQLite_AddsModelCooldownDuration(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}

	if _, err := db.ExecContext(ctx, "DROP TABLE channel_model_cooldowns"); err != nil {
		t.Fatalf("drop current model cooldown table: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE channel_model_cooldowns (
			channel_id INTEGER NOT NULL,
			model TEXT NOT NULL,
			cooldown_until INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (channel_id, model),
			FOREIGN KEY (channel_id) REFERENCES channels(id) ON DELETE CASCADE
		)
	`); err != nil {
		t.Fatalf("create legacy model cooldown table: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO channels (name, url, oauth_credential, created_at, updated_at)
		VALUES ('legacy-model-cooldown', 'https://api.example.com', '', 700, 700)
	`); err != nil {
		t.Fatalf("create legacy cooldown channel: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO channel_model_cooldowns (channel_id, model, cooldown_until, updated_at)
		VALUES (1, 'legacy-model', 1000, 700)
	`); err != nil {
		t.Fatalf("insert legacy model cooldown: %v", err)
	}

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("upgrade migrate: %v", err)
	}

	columns, err := sqliteExistingColumns(ctx, db, "channel_model_cooldowns")
	if err != nil {
		t.Fatalf("read model cooldown columns: %v", err)
	}
	if !columns["cooldown_duration_ms"] {
		t.Fatal("channel_model_cooldowns.cooldown_duration_ms was not migrated")
	}

	var durationMs int64
	if err := db.QueryRowContext(ctx, `
		SELECT cooldown_duration_ms
		FROM channel_model_cooldowns
		WHERE channel_id = 1 AND model = 'legacy-model'
	`).Scan(&durationMs); err != nil {
		t.Fatalf("read migrated model cooldown duration: %v", err)
	}
	if durationMs != int64(5*time.Minute/time.Millisecond) {
		t.Fatalf("migrated model cooldown duration=%dms, want %dms", durationMs, 5*time.Minute/time.Millisecond)
	}
}

func TestMigrate_SQLite_RebuildsOnlyDebugLogsForProtocolPayloads(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}

	result, err := db.ExecContext(ctx, "INSERT INTO logs (time, status_code, message) VALUES (1, 200, 'keep me')")
	if err != nil {
		t.Fatalf("insert ordinary log: %v", err)
	}
	logID, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("ordinary log id: %v", err)
	}

	if _, err := db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = ?", debugLogsProtocolPayloadsVersion); err != nil {
		t.Fatalf("reset protocol payload migration: %v", err)
	}
	if _, err := db.ExecContext(ctx, "DROP TABLE debug_logs"); err != nil {
		t.Fatalf("drop current debug_logs: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE debug_logs (
			log_id INTEGER PRIMARY KEY,
			created_at INTEGER NOT NULL,
			req_method TEXT NOT NULL DEFAULT '',
			req_url TEXT NOT NULL,
			req_headers TEXT NOT NULL,
			req_body BLOB NOT NULL,
			resp_status INTEGER NOT NULL DEFAULT 0,
			resp_headers TEXT NOT NULL,
			resp_body BLOB
		)`); err != nil {
		t.Fatalf("create pre-protocol debug_logs: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO debug_logs (log_id, created_at, req_method, req_url, req_headers, req_body, resp_status, resp_headers, resp_body)
		VALUES (?, 1, 'POST', '/v1/messages', '{}', '{}', 200, '{}', '{}')`, logID); err != nil {
		t.Fatalf("insert old debug log: %v", err)
	}

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("upgrade migrate: %v", err)
	}

	var ordinaryLogCount int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM logs WHERE id = ?", logID).Scan(&ordinaryLogCount); err != nil {
		t.Fatalf("count ordinary logs: %v", err)
	}
	if ordinaryLogCount != 1 {
		t.Fatalf("ordinary logs changed during debug migration: count=%d", ordinaryLogCount)
	}
	var debugLogCount int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM debug_logs").Scan(&debugLogCount); err != nil {
		t.Fatalf("count rebuilt debug logs: %v", err)
	}
	if debugLogCount != 0 {
		t.Fatalf("rebuilt debug_logs should discard short-lived rows, count=%d", debugLogCount)
	}
	columns, err := sqliteExistingColumns(ctx, db, "debug_logs")
	if err != nil {
		t.Fatalf("list rebuilt debug columns: %v", err)
	}
	for _, column := range []string{
		"upstream_error",
		"protocol_transformed", "original_req_url", "original_req_headers", "original_req_body",
		"translated_resp_status", "translated_resp_headers", "translated_resp_body",
	} {
		if !columns[column] {
			t.Fatalf("rebuilt debug_logs missing column %q: %v", column, columns)
		}
	}
}

func TestMigrate_SQLite_AddsDebugProtocolMetadataWithoutDroppingRows(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}

	if _, err := db.ExecContext(ctx, "DROP TABLE debug_logs"); err != nil {
		t.Fatalf("drop current debug_logs: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE debug_logs (
			log_id INTEGER PRIMARY KEY,
			created_at INTEGER NOT NULL,
			req_method TEXT NOT NULL DEFAULT '',
			req_url TEXT NOT NULL,
			req_headers TEXT NOT NULL,
			req_body BLOB NOT NULL,
			resp_status INTEGER NOT NULL DEFAULT 0,
			resp_headers TEXT NOT NULL,
			resp_body BLOB,
			protocol_transformed INTEGER NOT NULL DEFAULT 0,
			original_req_body BLOB,
			translated_resp_body BLOB
		)`); err != nil {
		t.Fatalf("create v3 debug_logs: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO debug_logs (
			log_id, created_at, req_method, req_url, req_headers, req_body,
			resp_status, resp_headers, resp_body, protocol_transformed,
			original_req_body, translated_resp_body
		) VALUES (42, 1, 'POST', '/upstream', '{}', '{}', 200, '{}', '{}', 1, '{}', '{}')`); err != nil {
		t.Fatalf("insert v3 debug log: %v", err)
	}

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("upgrade migrate: %v", err)
	}

	var count int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM debug_logs WHERE log_id = 42").Scan(&count); err != nil {
		t.Fatalf("count preserved debug row: %v", err)
	}
	if count != 1 {
		t.Fatalf("debug row count=%d, want 1", count)
	}
	columns, err := sqliteExistingColumns(ctx, db, "debug_logs")
	if err != nil {
		t.Fatalf("list debug columns: %v", err)
	}
	for _, column := range []string{"upstream_error", "original_req_url", "original_req_headers", "translated_resp_status", "translated_resp_headers"} {
		if !columns[column] {
			t.Fatalf("debug_logs missing column %q: %v", column, columns)
		}
	}
}

func TestMigrateSQLite_SeedsModelCatalogSyncIntervalSetting(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}

	var value, valueType, defaultValue string
	if err := db.QueryRowContext(ctx, `
		SELECT value, value_type, default_value
		FROM system_settings
		WHERE "key" = ?
	`, "model_catalog_sync_interval_hours").Scan(&value, &valueType, &defaultValue); err != nil {
		t.Fatalf("get model_catalog_sync_interval_hours: %v", err)
	}
	if value != "6" || valueType != "float" || defaultValue != "6" {
		t.Fatalf("setting = value:%q type:%q default:%q, want value:6 type:float default:6", value, valueType, defaultValue)
	}
}

func TestMigrateSQLiteLeavesRemovedFingerprintTablesAlone(t *testing.T) {
	t.Parallel()
	t.Run("fresh database", func(t *testing.T) {
		db := openTestDB(t)
		ctx := context.Background()
		if err := migrate(ctx, db, DialectSQLite); err != nil {
			t.Fatalf("migrate fresh database: %v", err)
		}

		for _, table := range []string{"model_fingerprints", "fingerprint_test_results"} {
			var count int
			if err := db.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", table,
			).Scan(&count); err != nil {
				t.Fatalf("check fresh table %s: %v", table, err)
			}
			if count != 0 {
				t.Fatalf("fresh migration created removed table %s", table)
			}
		}
	})

	t.Run("legacy database", func(t *testing.T) {
		db := openTestDB(t)
		ctx := context.Background()
		if _, err := db.ExecContext(ctx, `
			CREATE TABLE model_fingerprints (id INTEGER PRIMARY KEY, payload TEXT NOT NULL);
			CREATE UNIQUE INDEX legacy_model_fingerprints_payload ON model_fingerprints(payload);
			CREATE TRIGGER preserve_model_fingerprints
				BEFORE UPDATE ON model_fingerprints
				BEGIN SELECT RAISE(ABORT, 'model_fingerprints must not be modified'); END;
			CREATE TABLE fingerprint_test_results (id INTEGER PRIMARY KEY, payload TEXT NOT NULL);
			CREATE UNIQUE INDEX legacy_fingerprint_test_results_payload ON fingerprint_test_results(payload);
			CREATE TRIGGER preserve_fingerprint_test_results
				BEFORE UPDATE ON fingerprint_test_results
				BEGIN SELECT RAISE(ABORT, 'fingerprint_test_results must not be modified'); END;
			INSERT INTO model_fingerprints (id, payload) VALUES (1, 'baseline');
			INSERT INTO fingerprint_test_results (id, payload) VALUES (1, 'result');
		`); err != nil {
			t.Fatalf("create legacy fingerprint tables: %v", err)
		}
		if err := migrate(ctx, db, DialectSQLite); err != nil {
			t.Fatalf("first migration of legacy database: %v", err)
		}

		for table, want := range map[string]string{
			"model_fingerprints":       "baseline",
			"fingerprint_test_results": "result",
		} {
			var columnCount int
			if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info(?)", table).Scan(&columnCount); err != nil {
				t.Fatalf("inspect preserved table %s: %v", table, err)
			}
			if columnCount != 2 {
				t.Fatalf("preserved table %s columns=%d, want 2", table, columnCount)
			}
			var objectCount int
			if err := db.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM sqlite_master WHERE tbl_name = ? AND type IN ('table', 'index', 'trigger')", table,
			).Scan(&objectCount); err != nil {
				t.Fatalf("inspect preserved objects for %s: %v", table, err)
			}
			if objectCount != 3 {
				t.Fatalf("preserved table %s objects=%d, want table, index and trigger", table, objectCount)
			}
			var payload string
			if err := db.QueryRowContext(ctx, "SELECT payload FROM "+table+" WHERE id = 1").Scan(&payload); err != nil {
				t.Fatalf("read preserved table %s: %v", table, err)
			}
			if payload != want {
				t.Fatalf("preserved table %s payload=%q, want %q", table, payload, want)
			}
		}
	})
}

func TestMigrate_SQLite_FailsOnInvalidAllowedModelsJSON(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// 插入脏数据：allowed_models 非法 JSON
	_, err := db.ExecContext(ctx,
		"INSERT INTO auth_tokens (token, description, created_at, is_active, allowed_models) VALUES (?, ?, ?, ?, ?)",
		"bad-json-token", "Bad JSON", int64(1), 1, "{not-json",
	)
	if err != nil {
		t.Fatalf("insert auth_tokens: %v", err)
	}

	// 再次启动迁移应直接失败（Fail-fast）
	if err := migrate(ctx, db, DialectSQLite); err == nil {
		t.Fatal("expected migrate to fail due to invalid allowed_models json")
	}
}

func TestMigrateSQLite_LegacyCostLimitedAuthTokenGetsDefaultMaxConcurrency(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	_, err := db.ExecContext(ctx, `
		CREATE TABLE auth_tokens (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			token TEXT NOT NULL UNIQUE,
			description TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL DEFAULT 0,
			last_used_at INTEGER NOT NULL DEFAULT 0,
			is_active INTEGER NOT NULL DEFAULT 1,
			success_count INTEGER NOT NULL DEFAULT 0,
			failure_count INTEGER NOT NULL DEFAULT 0,
			stream_avg_ttfb REAL NOT NULL DEFAULT 0.0,
			non_stream_avg_rt REAL NOT NULL DEFAULT 0.0,
			stream_count INTEGER NOT NULL DEFAULT 0,
			non_stream_count INTEGER NOT NULL DEFAULT 0,
			prompt_tokens_total INTEGER NOT NULL DEFAULT 0,
			completion_tokens_total INTEGER NOT NULL DEFAULT 0,
			cache_read_tokens_total INTEGER NOT NULL DEFAULT 0,
			cache_creation_tokens_total INTEGER NOT NULL DEFAULT 0,
			total_cost_usd REAL NOT NULL DEFAULT 0.0,
			cost_used_microusd INTEGER NOT NULL DEFAULT 0,
			cost_limit_microusd INTEGER NOT NULL DEFAULT 0,
			allowed_models TEXT NOT NULL DEFAULT '',
			allowed_channel_ids TEXT NOT NULL DEFAULT ''
		)
	`)
	if err != nil {
		t.Fatalf("create legacy auth_tokens: %v", err)
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO auth_tokens (token, description, created_at, cost_limit_microusd)
		VALUES ('limited-legacy', 'limited legacy token', 1, 1000),
		       ('unlimited-legacy', 'unlimited legacy token', 1, 0)
	`)
	if err != nil {
		t.Fatalf("insert legacy auth_tokens: %v", err)
	}

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate legacy auth_tokens: %v", err)
	}

	var rpmLimit int
	if err := db.QueryRowContext(ctx, `SELECT rpm_limit FROM auth_tokens WHERE token = 'limited-legacy'`).Scan(&rpmLimit); err != nil || rpmLimit != 0 {
		t.Fatalf("legacy rpm_limit=%d err=%v, want 0", rpmLimit, err)
	}
	var limitedMaxConcurrency int
	if err := db.QueryRowContext(ctx, `
		SELECT max_concurrency FROM auth_tokens WHERE token = 'limited-legacy'
	`).Scan(&limitedMaxConcurrency); err != nil {
		t.Fatalf("query limited max_concurrency: %v", err)
	}
	if limitedMaxConcurrency != authTokenCostLimitDefaultMaxConcurrency {
		t.Fatalf("limited max_concurrency=%d, want %d", limitedMaxConcurrency, authTokenCostLimitDefaultMaxConcurrency)
	}

	var unlimitedMaxConcurrency int
	if err := db.QueryRowContext(ctx, `
		SELECT max_concurrency FROM auth_tokens WHERE token = 'unlimited-legacy'
	`).Scan(&unlimitedMaxConcurrency); err != nil {
		t.Fatalf("query unlimited max_concurrency: %v", err)
	}
	if unlimitedMaxConcurrency != 0 {
		t.Fatalf("unlimited max_concurrency=%d, want 0", unlimitedMaxConcurrency)
	}

	cols, err := sqliteExistingColumns(ctx, db, "auth_tokens")
	if err != nil {
		t.Fatalf("sqliteExistingColumns: %v", err)
	}
	for _, col := range []string{
		"cost_daily_used_microusd", "cost_daily_limit_microusd", "cost_daily_period_start",
		"cost_monthly_used_microusd", "cost_monthly_limit_microusd", "cost_monthly_period_start", "rpm_limit",
	} {
		if !cols[col] {
			t.Errorf("legacy migrate missing column %s", col)
		}
	}
}

func TestMigrateSQLite_BackfillsAuthTokenEffectiveCostFromLegacyLogs(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `
		CREATE TABLE schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at INTEGER NOT NULL
		)
	`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE auth_tokens (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			token TEXT NOT NULL UNIQUE,
			description TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL DEFAULT 0,
			last_used_at INTEGER NOT NULL DEFAULT 0,
			is_active INTEGER NOT NULL DEFAULT 1,
			success_count INTEGER NOT NULL DEFAULT 0,
			failure_count INTEGER NOT NULL DEFAULT 0,
			stream_avg_ttfb REAL NOT NULL DEFAULT 0.0,
			non_stream_avg_rt REAL NOT NULL DEFAULT 0.0,
			stream_count INTEGER NOT NULL DEFAULT 0,
			non_stream_count INTEGER NOT NULL DEFAULT 0,
			prompt_tokens_total INTEGER NOT NULL DEFAULT 0,
			completion_tokens_total INTEGER NOT NULL DEFAULT 0,
			cache_read_tokens_total INTEGER NOT NULL DEFAULT 0,
			cache_creation_tokens_total INTEGER NOT NULL DEFAULT 0,
			total_cost_usd REAL NOT NULL DEFAULT 3.0,
			cost_used_microusd INTEGER NOT NULL DEFAULT 0,
			cost_limit_microusd INTEGER NOT NULL DEFAULT 0,
			allowed_models TEXT NOT NULL DEFAULT '',
			allowed_channel_ids TEXT NOT NULL DEFAULT '',
			max_concurrency INTEGER NOT NULL DEFAULT 0
		)
	`); err != nil {
		t.Fatalf("create legacy auth_tokens: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			time INTEGER NOT NULL,
			minute_bucket INTEGER NOT NULL DEFAULT 0,
			model TEXT NOT NULL DEFAULT '',
			actual_model TEXT NOT NULL DEFAULT '',
			log_source TEXT NOT NULL DEFAULT 'proxy',
			channel_id INTEGER NOT NULL DEFAULT 0,
			status_code INTEGER NOT NULL,
			message TEXT NOT NULL,
			duration REAL NOT NULL DEFAULT 0.0,
			is_streaming INTEGER NOT NULL DEFAULT 0,
			first_byte_time REAL NOT NULL DEFAULT 0.0,
			api_key_used TEXT NOT NULL DEFAULT '',
			api_key_hash TEXT NOT NULL DEFAULT '',
			auth_token_id INTEGER NOT NULL DEFAULT 0,
			client_ip TEXT NOT NULL DEFAULT '',
			base_url TEXT NOT NULL DEFAULT '',
			service_tier TEXT NOT NULL DEFAULT '',
			thinking_effort TEXT NOT NULL DEFAULT '',
			input_tokens INTEGER NOT NULL DEFAULT 0,
			output_tokens INTEGER NOT NULL DEFAULT 0,
			reasoning_tokens INTEGER NOT NULL DEFAULT 0,
			cache_read_input_tokens INTEGER NOT NULL DEFAULT 0,
			cache_creation_input_tokens INTEGER NOT NULL DEFAULT 0,
			cache_5m_input_tokens INTEGER NOT NULL DEFAULT 0,
			cache_1h_input_tokens INTEGER NOT NULL DEFAULT 0,
			cost REAL NOT NULL DEFAULT 0.0
		)
	`); err != nil {
		t.Fatalf("create legacy logs: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO auth_tokens (id, token, description, created_at)
		VALUES (1, 'legacy-token', 'legacy token', 1)
	`); err != nil {
		t.Fatalf("insert auth token: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO logs (time, status_code, message, auth_token_id, cost)
		VALUES (60000, 200, 'ok', 1, 1.5),
		       (120000, 500, 'fail', 1, 9.0)
	`); err != nil {
		t.Fatalf("insert legacy logs: %v", err)
	}

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate legacy auth token effective cost: %v", err)
	}

	cols, err := sqliteExistingColumns(ctx, db, "logs")
	if err != nil {
		t.Fatalf("sqliteExistingColumns logs: %v", err)
	}
	if !cols["cost_multiplier"] {
		t.Fatal("cost_multiplier column not found in logs")
	}
	if !cols["upstream_websocket"] {
		t.Fatal("upstream_websocket column not found in logs")
	}
	if !cols["client_protocol"] {
		t.Fatal("client_protocol column not found in logs")
	}
	var upstreamWebsocket int
	var clientProtocol string
	if err := db.QueryRowContext(ctx, `SELECT upstream_websocket, client_protocol FROM logs WHERE time = 60000`).Scan(&upstreamWebsocket, &clientProtocol); err != nil {
		t.Fatalf("query legacy upstream_websocket: %v", err)
	}
	if upstreamWebsocket != 0 {
		t.Fatalf("legacy upstream_websocket=%d, want 0", upstreamWebsocket)
	}
	if clientProtocol != "openai" {
		t.Fatalf("legacy client_protocol=%q, want openai", clientProtocol)
	}

	var effectiveCost float64
	if err := db.QueryRowContext(ctx, `
		SELECT effective_cost_usd FROM auth_tokens WHERE id = 1
	`).Scan(&effectiveCost); err != nil {
		t.Fatalf("query effective_cost_usd: %v", err)
	}
	if effectiveCost != 1.5 {
		t.Fatalf("effective_cost_usd=%f, want 1.5", effectiveCost)
	}
}

func TestMigrateSQLite_BackfillsAPIKeyCostMultiplierFromChannels(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `
		CREATE TABLE schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at INTEGER NOT NULL
		)
	`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	// channels 建完整新版结构（含 cost_multiplier），模拟已升级过渠道倍率的存量库。
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE channels (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name VARCHAR(191) NOT NULL UNIQUE,
			url TEXT NOT NULL,
			priority INT NOT NULL DEFAULT 0,
			rpm_limit INT NOT NULL DEFAULT 0,
			max_concurrency INT NOT NULL DEFAULT 0,
			channel_type VARCHAR(64) NOT NULL DEFAULT 'anthropic',
			auth_type VARCHAR(32) NOT NULL DEFAULT 'api_key',
			oauth_credential TEXT,
			websockets TINYINT NOT NULL DEFAULT 0,
			protocol_transform_mode VARCHAR(32) NOT NULL DEFAULT 'auto',
			enabled TINYINT NOT NULL DEFAULT 1,
			scheduled_check_enabled TINYINT NOT NULL DEFAULT 0,
			scheduled_check_model VARCHAR(191) NOT NULL DEFAULT '',
			cooldown_until BIGINT NOT NULL DEFAULT 0,
			cooldown_duration_ms BIGINT NOT NULL DEFAULT 0,
			daily_cost_limit DOUBLE NOT NULL DEFAULT 0,
			cost_multiplier DOUBLE NOT NULL DEFAULT 1,
			custom_request_rules TEXT,
			cooldown_detection_rules TEXT,
			proxy_url VARCHAR(255) NOT NULL DEFAULT '',
			available_time_start VARCHAR(5) NOT NULL DEFAULT '',
			available_time_end VARCHAR(5) NOT NULL DEFAULT '',
			retry_other_keys_on_failure TINYINT NOT NULL DEFAULT 0,
			created_at BIGINT NOT NULL,
			updated_at BIGINT NOT NULL
		)
	`); err != nil {
		t.Fatalf("create channels: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO channels (id, name, url, auth_type, cost_multiplier, created_at, updated_at)
		VALUES (1, 'api-key-channel', 'https://up.example/v1', 'api_key', 2.5, 1, 1),
		       (2, 'oauth-channel', 'https://oauth.example/v1', 'codex_oauth', 3.0, 1, 1)
	`); err != nil {
		t.Fatalf("insert channels: %v", err)
	}
	// api_keys 建旧版结构（无 cost_multiplier 列）。
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE api_keys (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			channel_id INT NOT NULL,
			key_index INT NOT NULL,
			api_key VARCHAR(255) NOT NULL,
			note VARCHAR(512) NOT NULL DEFAULT '',
			allowed_models VARCHAR(2000) NOT NULL DEFAULT '',
			model_scope_empty TINYINT NOT NULL DEFAULT 0,
			key_strategy VARCHAR(32) NOT NULL DEFAULT 'sequential',
			cooldown_until BIGINT NOT NULL DEFAULT 0,
			cooldown_duration_ms BIGINT NOT NULL DEFAULT 0,
			disabled TINYINT NOT NULL DEFAULT 0,
			created_at BIGINT NOT NULL,
			updated_at BIGINT NOT NULL,
			UNIQUE (channel_id, key_index)
		)
	`); err != nil {
		t.Fatalf("create legacy api_keys: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO api_keys (channel_id, key_index, api_key, created_at, updated_at)
		VALUES (1, 0, 'sk-old-a', 1, 1),
		       (1, 1, 'sk-old-b', 1, 1)
	`); err != nil {
		t.Fatalf("insert legacy api keys: %v", err)
	}

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate legacy api_keys: %v", err)
	}

	cols, err := sqliteExistingColumns(ctx, db, "api_keys")
	if err != nil {
		t.Fatalf("sqliteExistingColumns api_keys: %v", err)
	}
	if !cols["cost_multiplier"] {
		t.Fatal("cost_multiplier column not found in api_keys")
	}

	// api_key 渠道的 Key 下沉渠道倍率 2.5。
	for _, keyIndex := range []int{0, 1} {
		var multiplier float64
		var priority int
		if err := db.QueryRowContext(ctx, `
			SELECT cost_multiplier, priority FROM api_keys WHERE channel_id = 1 AND key_index = ?
		`, keyIndex).Scan(&multiplier, &priority); err != nil {
			t.Fatalf("query api key %d multiplier: %v", keyIndex, err)
		}
		if priority != 1-keyIndex {
			t.Fatalf("legacy priority=%d, want %d", priority, 1-keyIndex)
		}
		if multiplier != 2.5 {
			t.Fatalf("api key %d multiplier=%v, want 2.5", keyIndex, multiplier)
		}
	}
	// OAuth 渠道无 Key 行，channels.cost_multiplier 保持权威值不动。
	var oauthMultiplier float64
	if err := db.QueryRowContext(ctx, `
		SELECT cost_multiplier FROM channels WHERE id = 2
	`).Scan(&oauthMultiplier); err != nil {
		t.Fatalf("query oauth channel multiplier: %v", err)
	}
	if oauthMultiplier != 3.0 {
		t.Fatalf("oauth channel multiplier=%v, want 3.0", oauthMultiplier)
	}

	// 幂等迁移保留已经设置的 Key 优先级。
	if _, err := db.ExecContext(ctx, `UPDATE api_keys SET priority = -7 WHERE channel_id = 1`); err != nil {
		t.Fatal(err)
	}
	// 幂等：回填有一次性标记，渠道列后续变化不会再次下沉。
	if _, err := db.ExecContext(ctx, `UPDATE channels SET cost_multiplier = 9.9 WHERE id = 1`); err != nil {
		t.Fatalf("update channel multiplier: %v", err)
	}
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	var multiplier float64
	var priority int
	if err := db.QueryRowContext(ctx, `
		SELECT cost_multiplier, priority FROM api_keys WHERE channel_id = 1 AND key_index = 0
	`).Scan(&multiplier, &priority); err != nil {
		t.Fatalf("query api key multiplier after second migrate: %v", err)
	}
	if priority != -7 {
		t.Fatalf("second migrate priority=%d", priority)
	}
	if multiplier != 2.5 {
		t.Fatalf("api key multiplier after second migrate=%v, want 2.5 (backfill must not rerun)", multiplier)
	}
}

func TestEnsureAPIKeysAllowedModels_SQLite(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `
		CREATE TABLE api_keys (
			id INTEGER PRIMARY KEY,
			api_key TEXT NOT NULL,
			detected_models TEXT
		);
		INSERT INTO api_keys (id, api_key, detected_models) VALUES (1, 'legacy-key', '["legacy-model"]')
	`); err != nil {
		t.Fatalf("create legacy api_keys: %v", err)
	}

	if err := ensureAPIKeysAllowedModels(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("ensureAPIKeysAllowedModels: %v", err)
	}
	if err := ensureAPIKeysModelScopeEmpty(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("ensureAPIKeysModelScopeEmpty: %v", err)
	}
	if err := ensureAPIKeysModelScopeAuto(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("ensureAPIKeysModelScopeAuto: %v", err)
	}

	var allowedModels string
	var modelScopeEmpty, modelScopeAuto int
	if err := db.QueryRowContext(ctx, `SELECT allowed_models, model_scope_empty, model_scope_auto FROM api_keys WHERE id = 1`).Scan(&allowedModels, &modelScopeEmpty, &modelScopeAuto); err != nil {
		t.Fatalf("query migrated allowed_models: %v", err)
	}
	if allowedModels != "" {
		t.Fatalf("legacy allowed_models=%q, want unrestricted", allowedModels)
	}
	if modelScopeEmpty != 0 {
		t.Fatalf("legacy model_scope_empty=%d, want unrestricted", modelScopeEmpty)
	}
	if modelScopeAuto != 0 {
		t.Fatalf("legacy model_scope_auto=%d, want unknown source preserved", modelScopeAuto)
	}
}

func TestMigrateSQLite_AddsChannelModelsDisabled(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if _, err := db.ExecContext(ctx, `
		CREATE TABLE channel_models (
			channel_id INTEGER NOT NULL,
			model TEXT NOT NULL,
			redirect_model TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (channel_id, model)
		)
	`); err != nil {
		t.Fatalf("create legacy channel_models: %v", err)
	}

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate legacy channel_models: %v", err)
	}

	cols, err := sqliteExistingColumns(ctx, db, "channel_models")
	if err != nil {
		t.Fatalf("sqliteExistingColumns: %v", err)
	}
	if !cols["disabled"] {
		t.Fatal("disabled column not added to legacy channel_models")
	}

	if _, err := db.ExecContext(ctx, `
		INSERT INTO channel_models (channel_id, model, redirect_model, created_at)
		VALUES (1, 'legacy-model', '', 1)
	`); err != nil {
		t.Fatalf("insert legacy-shaped model: %v", err)
	}
	var disabled int
	if err := db.QueryRowContext(ctx, `SELECT disabled FROM channel_models WHERE model = 'legacy-model'`).Scan(&disabled); err != nil {
		t.Fatalf("query migrated disabled default: %v", err)
	}
	if disabled != 0 {
		t.Fatalf("legacy model disabled=%d, want 0", disabled)
	}
}

func TestMigrateSQLite_AddsChannelModelsPricing(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE channel_models (
			channel_id INTEGER NOT NULL, model TEXT NOT NULL, redirect_model TEXT NOT NULL DEFAULT '',
			disabled INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (channel_id, model)
		);
		INSERT INTO channel_models (channel_id, model) VALUES (1, 'legacy-model');
	`); err != nil {
		t.Fatalf("create legacy channel_models: %v", err)
	}
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate legacy channel_models: %v", err)
	}
	var pricing sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT pricing FROM channel_models WHERE model = 'legacy-model'`).Scan(&pricing); err != nil || pricing.Valid {
		t.Fatalf("legacy pricing = (%v, %v), want NULL", pricing, err)
	}
}

func TestNeedChannelModelsMigration_SQLite(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	// 迁移前：表不存在，应返回 false
	need, err := needChannelModelsMigration(ctx, db, DialectSQLite)
	if err != nil {
		t.Fatalf("needChannelModelsMigration (pre-migrate): %v", err)
	}
	if need {
		t.Fatal("expected no migration needed before tables exist")
	}

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// 新建库：channels 表没有旧的 models 字段，不需要迁移
	need, err = needChannelModelsMigration(ctx, db, DialectSQLite)
	if err != nil {
		t.Fatalf("needChannelModelsMigration (post-migrate): %v", err)
	}
	// 新建数据库的 channels 表不包含废弃的 models 列
	if need {
		t.Fatal("expected no migration needed for fresh database")
	}
}

func TestMigrateModelRedirectsData_WithLegacyData(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// 模拟旧数据库结构：给 channels 添加 models 和 model_redirects 列
	_, err := db.ExecContext(ctx, "ALTER TABLE channels ADD COLUMN models TEXT NOT NULL DEFAULT '[]'")
	if err != nil {
		t.Fatalf("add models column: %v", err)
	}
	_, err = db.ExecContext(ctx, "ALTER TABLE channels ADD COLUMN model_redirects TEXT NOT NULL DEFAULT '{}'")
	if err != nil {
		t.Fatalf("add model_redirects column: %v", err)
	}

	// 插入带旧格式数据的渠道
	_, err = db.ExecContext(ctx, `
		INSERT INTO channels (name, url, priority, enabled, oauth_credential, models, model_redirects, created_at, updated_at)
		VALUES ('test-ch', 'https://api.example.com', 10, 1, '', '["gpt-4o","gpt-3.5-turbo"]', '{"gpt-3.5-turbo":"gpt-4o-mini"}', unixepoch(), unixepoch())
	`)
	if err != nil {
		t.Fatalf("insert channel: %v", err)
	}

	// needChannelModelsMigration 应该返回 true
	need, err := needChannelModelsMigration(ctx, db, DialectSQLite)
	if err != nil {
		t.Fatalf("needChannelModelsMigration: %v", err)
	}
	if !need {
		t.Fatal("expected migration needed with legacy models column")
	}

	// 执行数据迁移
	if err := migrateModelRedirectsData(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrateModelRedirectsData: %v", err)
	}

	// 验证 channel_models 表有正确数据
	var cnt int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM channel_models").Scan(&cnt); err != nil {
		t.Fatalf("count channel_models: %v", err)
	}
	if cnt != 2 {
		t.Fatalf("channel_models count=%d, want 2", cnt)
	}

	// 验证 redirect 数据正确
	var redirect string
	if err := db.QueryRowContext(ctx,
		"SELECT redirect_model FROM channel_models WHERE model='gpt-3.5-turbo'",
	).Scan(&redirect); err != nil {
		t.Fatalf("get redirect: %v", err)
	}
	if redirect != "gpt-4o-mini" {
		t.Errorf("redirect=%q, want %q", redirect, "gpt-4o-mini")
	}

	// gpt-4o 不应该有重定向
	if err := db.QueryRowContext(ctx,
		"SELECT redirect_model FROM channel_models WHERE model='gpt-4o'",
	).Scan(&redirect); err != nil {
		t.Fatalf("get redirect for gpt-4o: %v", err)
	}
	if redirect != "" {
		t.Errorf("gpt-4o redirect=%q, want empty", redirect)
	}

	rows, err := db.QueryContext(ctx, `
		SELECT model FROM channel_models
		ORDER BY created_at ASC, model ASC
	`)
	if err != nil {
		t.Fatalf("query migrated model order: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var orderedModels []string
	for rows.Next() {
		var modelName string
		if err := rows.Scan(&modelName); err != nil {
			t.Fatalf("scan migrated model order: %v", err)
		}
		orderedModels = append(orderedModels, modelName)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate migrated model order: %v", err)
	}

	expectedOrder := []string{"gpt-4o", "gpt-3.5-turbo"}
	if len(orderedModels) != len(expectedOrder) {
		t.Fatalf("migrated model order len=%d, want %d", len(orderedModels), len(expectedOrder))
	}
	for i, expected := range expectedOrder {
		if orderedModels[i] != expected {
			t.Fatalf("migrated model order[%d]=%s, want %s", i, orderedModels[i], expected)
		}
	}
}

func TestRepairLegacyChannelModelOrder_SQLite(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	_, err := db.ExecContext(ctx, "ALTER TABLE channels ADD COLUMN models TEXT NOT NULL DEFAULT '[]'")
	if err != nil {
		t.Fatalf("add models column: %v", err)
	}
	_, err = db.ExecContext(ctx, "ALTER TABLE channels ADD COLUMN model_redirects TEXT NOT NULL DEFAULT '{}'")
	if err != nil {
		t.Fatalf("add model_redirects column: %v", err)
	}

	_, err = db.ExecContext(ctx, `
		INSERT INTO channels (id, name, url, priority, enabled, oauth_credential, models, model_redirects, created_at, updated_at)
		VALUES (1, 'repair-order', 'https://api.example.com', 10, 1, '', '["z-model","a-model"]', '{}', 100, 100)
	`)
	if err != nil {
		t.Fatalf("insert legacy channel: %v", err)
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO channel_models (channel_id, model, redirect_model, created_at)
		VALUES (1, 'z-model', '', 1), (1, 'a-model', '', 1)
	`)
	if err != nil {
		t.Fatalf("insert legacy channel_models: %v", err)
	}
	if err := recordMigration(ctx, db, channelModelsRedirectMigrationVersion, DialectSQLite); err != nil {
		t.Fatalf("record legacy migration: %v", err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = ?", channelModelsOrderRepairVersion); err != nil {
		t.Fatalf("clear repair migration marker: %v", err)
	}

	if err := repairLegacyChannelModelOrder(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("repairLegacyChannelModelOrder: %v", err)
	}

	rows, err := db.QueryContext(ctx, `
		SELECT model FROM channel_models
		WHERE channel_id = 1
		ORDER BY created_at ASC, model ASC
	`)
	if err != nil {
		t.Fatalf("query repaired model order: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var orderedModels []string
	for rows.Next() {
		var modelName string
		if err := rows.Scan(&modelName); err != nil {
			t.Fatalf("scan repaired model order: %v", err)
		}
		orderedModels = append(orderedModels, modelName)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate repaired model order: %v", err)
	}

	expectedOrder := []string{"z-model", "a-model"}
	if len(orderedModels) != len(expectedOrder) {
		t.Fatalf("repaired model order len=%d, want %d", len(orderedModels), len(expectedOrder))
	}
	for i, expected := range expectedOrder {
		if orderedModels[i] != expected {
			t.Fatalf("repaired model order[%d]=%s, want %s", i, orderedModels[i], expected)
		}
	}

	if !hasMigration(ctx, db, channelModelsOrderRepairVersion, DialectSQLite) {
		t.Fatal("expected repair migration to be recorded")
	}
}

func TestMigrateChannelModelsSchema_SQLite(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// 再次调用应该跳过（迁移已记录）
	if err := migrateChannelModelsSchema(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrateChannelModelsSchema: %v", err)
	}

	// 验证迁移记录存在
	if !hasMigration(ctx, db, "v1_channel_models_redirect", DialectSQLite) {
		t.Fatal("expected migration to be recorded")
	}
}

/**
 * @brief 验证新库设置默认值及重复初始化时用户值的保留
 * @param t 测试上下文
 */
func TestInitDefaultSettings_SQLite(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// 验证所有预期的设置项
	expectedKeys := []string{
		"CODEX_BASE_URL",
		"XAI_BASE_URL",
		"ANTIGRAVITY_URL",
		"ANTHROPIC_BASE_URL",
		"log_retention_days",
		"max_key_retries",
		config.RequestBodyMemoryBudgetSettingKey,
		"upstream_first_byte_timeout",
		"upstream_connection_reuse_limit_seconds",
		"stream_timeout",
		"non_stream_timeout",
		"anthropic_first_byte_timeout",
		"anthropic_non_stream_timeout",
		"codex_first_byte_timeout",
		"codex_non_stream_timeout",
		"openai_first_byte_timeout",
		"openai_non_stream_timeout",
		"gemini_first_byte_timeout",
		"gemini_non_stream_timeout",
		"model_fuzzy_match",
		"channel_test_content",
		"auto_update_interval_hours",
		"auto_update_channel",
		"channel_stats_range",
		"enable_health_score",
		"success_rate_penalty_weight",
		"health_score_window_minutes",
		"health_score_update_interval",
		"health_min_confident_sample",
		"cooldown_fallback_enabled",
		"responses_ws_max_sessions",
		"responses_ws_session_ttl_minutes",
		"responses_ws_max_transcript_bytes",
		"responses_ws_max_connections",
		"responses_ws_max_connections_per_token",
	}

	for _, key := range expectedKeys {
		var val, defaultValue string
		err := db.QueryRowContext(ctx,
			"SELECT value, default_value FROM system_settings WHERE key=?", key,
		).Scan(&val, &defaultValue)
		if err != nil {
			t.Errorf("setting %q not found: %v", key, err)
		}
		if key == "auto_update_interval_hours" && val != "12" {
			t.Errorf("setting %q default = %q, want 12", key, val)
		}
		if key == "auto_update_channel" && val != "stable" {
			t.Errorf("setting %q default = %q, want stable", key, val)
		}
		if key == "stream_timeout" && val != "0" {
			t.Errorf("setting %q default = %q, want 0", key, val)
		}
		if key == "upstream_connection_reuse_limit_seconds" && val != "0" {
			t.Errorf("setting %q default = %q, want 0", key, val)
		}
		if strings.HasPrefix(key, "responses_ws_") && (val != "0" || defaultValue != "0") {
			t.Errorf("setting %q initial/default value = %q/%q, want 0/0", key, val, defaultValue)
		}
		if key == config.RequestBodyMemoryBudgetSettingKey && (val != "536870912" || defaultValue != "536870912") {
			t.Errorf("setting %q initial/default value = %q/%q, want 536870912/536870912", key, val, defaultValue)
		}
		if (key == "CODEX_BASE_URL" || key == "XAI_BASE_URL" || key == "ANTIGRAVITY_URL" || key == "ANTHROPIC_BASE_URL") && val != "" {
			t.Errorf("setting %q default = %q, want empty", key, val)
		}
	}
	var valueType string
	if err := db.QueryRowContext(ctx,
		"SELECT value_type FROM system_settings WHERE key='auto_update_interval_hours'",
	).Scan(&valueType); err != nil {
		t.Fatalf("query auto_update_interval_hours value_type: %v", err)
	}
	if valueType != "int" {
		t.Fatalf("auto_update_interval_hours value_type = %q, want int", valueType)
	}
	if err := db.QueryRowContext(ctx,
		"SELECT value_type FROM system_settings WHERE key='auto_update_channel'",
	).Scan(&valueType); err != nil {
		t.Fatalf("query auto_update_channel value_type: %v", err)
	}
	if valueType != "string" {
		t.Fatalf("auto_update_channel value_type = %q, want string", valueType)
	}
	if err := db.QueryRowContext(ctx,
		"SELECT value_type FROM system_settings WHERE key=?", config.RequestBodyMemoryBudgetSettingKey,
	).Scan(&valueType); err != nil {
		t.Fatalf("query request body memory budget value_type: %v", err)
	}
	if valueType != "int" {
		t.Fatalf("request body memory budget value_type = %q, want int", valueType)
	}
	if _, err := db.ExecContext(ctx,
		"UPDATE system_settings SET value='1073741824' WHERE key=?", config.RequestBodyMemoryBudgetSettingKey,
	); err != nil {
		t.Fatalf("customize request body memory budget: %v", err)
	}

	// 验证 idempotent：再次 init 不应报错
	if err := initDefaultSettings(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("initDefaultSettings (second call): %v", err)
	}
	var budget, defaultBudget string
	if err := db.QueryRowContext(ctx,
		"SELECT value, default_value FROM system_settings WHERE key=?", config.RequestBodyMemoryBudgetSettingKey,
	).Scan(&budget, &defaultBudget); err != nil {
		t.Fatalf("query customized request body memory budget: %v", err)
	}
	if budget != "1073741824" || defaultBudget != "536870912" {
		t.Fatalf("request body memory budget initial/default value = %q/%q, want 1073741824/536870912", budget, defaultBudget)
	}
}

func TestInitDefaultSettings_PreservesExistingResponsesSessionTTLValue(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	if _, err := db.ExecContext(ctx, `
		UPDATE system_settings
		SET value = '60', default_value = '60', description = 'old default'
		WHERE key = 'responses_ws_session_ttl_minutes'
	`); err != nil {
		t.Fatalf("restore old default: %v", err)
	}
	if err := initDefaultSettings(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate old default: %v", err)
	}

	var value, defaultValue, valueType, description string
	if err := db.QueryRowContext(ctx, `
		SELECT value, default_value, value_type, description
		FROM system_settings
		WHERE key = 'responses_ws_session_ttl_minutes'
	`).Scan(&value, &defaultValue, &valueType, &description); err != nil {
		t.Fatalf("query migrated TTL: %v", err)
	}
	if value != "60" || defaultValue != "0" {
		t.Fatalf("existing TTL value/default=%q/%q, want 60/0", value, defaultValue)
	}
	if valueType != "int" || description == "" || description == "old default" {
		t.Fatalf("existing TTL metadata type/description=%q/%q was not refreshed", valueType, description)
	}

	if _, err := db.ExecContext(ctx, `
		UPDATE system_settings
		SET value = '10', default_value = '60'
		WHERE key = 'responses_ws_session_ttl_minutes'
	`); err != nil {
		t.Fatalf("set custom TTL: %v", err)
	}
	if err := initDefaultSettings(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("refresh custom TTL metadata: %v", err)
	}
	if err := db.QueryRowContext(ctx, `
		SELECT value, default_value, value_type, description
		FROM system_settings
		WHERE key = 'responses_ws_session_ttl_minutes'
	`).Scan(&value, &defaultValue, &valueType, &description); err != nil {
		t.Fatalf("query custom TTL: %v", err)
	}
	if value != "10" || defaultValue != "0" {
		t.Fatalf("custom TTL value/default=%q/%q, want 10/0", value, defaultValue)
	}
}

func TestInitDefaultSettings_PreservesExistingResponsesWebsocketValues(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	oldDefaults := map[string]string{
		"responses_ws_max_sessions":              "32",
		"responses_ws_max_transcript_bytes":      "134217728",
		"responses_ws_max_connections":           "64",
		"responses_ws_max_connections_per_token": "16",
	}
	for key, value := range oldDefaults {
		if _, err := db.ExecContext(ctx, `
			UPDATE system_settings
			SET value = ?, default_value = ?, value_type = 'string', description = 'legacy'
			WHERE key = ?
		`, value, value, key); err != nil {
			t.Fatalf("restore old default %s: %v", key, err)
		}
	}

	if err := initDefaultSettings(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("reinitialize defaults: %v", err)
	}
	for key, want := range oldDefaults {
		var value, defaultValue, valueType, description string
		if err := db.QueryRowContext(ctx, `
			SELECT value, default_value, value_type, description
			FROM system_settings
			WHERE key = ?
		`, key).Scan(&value, &defaultValue, &valueType, &description); err != nil {
			t.Fatalf("query preserved setting %s: %v", key, err)
		}
		if value != want || defaultValue != "0" {
			t.Errorf("existing setting %s value/default=%q/%q, want %q/0", key, value, defaultValue, want)
		}
		if valueType != "int" || description == "" || description == "legacy" {
			t.Errorf("existing setting %s metadata type/description=%q/%q was not refreshed", key, valueType, description)
		}
	}
}

func TestInitDefaultSettings_MigratesOldCooldownThreshold(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	// 手动创建表，但不调用完整的 migrate 来避免默认值插入
	_, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at INTEGER NOT NULL
		)
	`)
	if err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}

	_, err = db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS system_settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			value_type TEXT NOT NULL DEFAULT 'string',
			description TEXT,
			default_value TEXT,
			updated_at INTEGER NOT NULL
		)
	`)
	if err != nil {
		t.Fatalf("create system_settings: %v", err)
	}

	// 插入旧版数据：cooldown_fallback_threshold 值为 '5'（非0，应转为 'true'）
	_, err = db.ExecContext(ctx,
		"INSERT INTO system_settings (key, value, value_type, description, default_value, updated_at) VALUES ('cooldown_fallback_threshold', '5', 'int', 'old', '3', unixepoch())")
	if err != nil {
		t.Fatalf("insert old setting: %v", err)
	}

	// 执行 initDefaultSettings
	// 注意：INSERT OR IGNORE 会先插入新键（如果不存在），然后迁移逻辑检查旧键是否存在
	// 因为新键已存在（INSERT OR IGNORE 成功），迁移逻辑会删除旧键
	if err := initDefaultSettings(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("initDefaultSettings: %v", err)
	}

	// 验证新键存在
	var val string
	err = db.QueryRowContext(ctx,
		"SELECT value FROM system_settings WHERE key='cooldown_fallback_enabled'",
	).Scan(&val)
	if err != nil {
		t.Fatalf("get cooldown_fallback_enabled: %v", err)
	}
	// 新键的值来自 INSERT OR IGNORE（默认值 'true'），不是旧键迁移
	if val != "true" {
		t.Errorf("cooldown_fallback_enabled value=%q, want 'true'", val)
	}

	// 旧键应该被删除
	var cnt int
	_ = db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM system_settings WHERE key='cooldown_fallback_threshold'",
	).Scan(&cnt)
	if cnt != 0 {
		t.Fatal("expected cooldown_fallback_threshold to be removed")
	}
}

func TestInitDefaultSettings_MigratesOldCooldownThreshold_RenameCase(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	// 创建表
	_, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at INTEGER NOT NULL
		)
	`)
	if err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}

	_, err = db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS system_settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			value_type TEXT NOT NULL DEFAULT 'string',
			description TEXT,
			default_value TEXT,
			updated_at INTEGER NOT NULL
		)
	`)
	if err != nil {
		t.Fatalf("create system_settings: %v", err)
	}

	// 先插入新键（模拟代码中 INSERT OR IGNORE 的效果）
	_, err = db.ExecContext(ctx,
		"INSERT INTO system_settings (key, value, value_type, description, default_value, updated_at) VALUES ('cooldown_fallback_enabled', 'true', 'bool', 'desc', 'true', unixepoch())")
	if err != nil {
		t.Fatalf("insert new setting: %v", err)
	}

	// 然后插入旧键（模拟升级场景）
	_, err = db.ExecContext(ctx,
		"INSERT INTO system_settings (key, value, value_type, description, default_value, updated_at) VALUES ('cooldown_fallback_threshold', '0', 'int', 'old', '3', unixepoch())")
	if err != nil {
		t.Fatalf("insert old setting: %v", err)
	}

	// 当新键和旧键都存在时，应该删除旧键
	if err := initDefaultSettings(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("initDefaultSettings: %v", err)
	}

	// 旧键应该被删除
	var cnt int
	_ = db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM system_settings WHERE key='cooldown_fallback_threshold'",
	).Scan(&cnt)
	if cnt != 0 {
		t.Fatal("expected cooldown_fallback_threshold to be removed when new key exists")
	}
}

func TestSqliteExistingColumns_InvalidTable(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	_, err := sqliteExistingColumns(ctx, db, "nonexistent_table")
	if err == nil {
		t.Fatal("expected error for invalid table name")
	}
}

func TestCreateIndex_SQLite(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// 创建索引应该是幂等的（IF NOT EXISTS）
	for _, tb := range []func() *schema.TableBuilder{
		schema.DefineLogsTable,
	} {
		for _, idx := range buildIndexes(tb(), DialectSQLite) {
			if err := createIndex(ctx, db, idx, DialectSQLite); err != nil {
				t.Errorf("createIndex %s: %v", idx.SQL, err)
			}
		}
	}
}

func TestCleanupRemovedSettings_SQLite(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	removedKeys := []string{
		"skip_tls_verify",
		"model_lookup_strip_date_suffix",
		"active_request_title_enabled",
		"antigravity_connection_reuse_enabled",
		"antigravity_max_idle_conns_per_host",
		"antigravity_idle_conn_timeout_seconds",
	}
	for _, key := range removedKeys {
		_, err := db.ExecContext(ctx,
			"INSERT OR REPLACE INTO system_settings (key, value, value_type, description, default_value, updated_at) VALUES (?, 'true', 'bool', 'old', 'true', unixepoch())",
			key,
		)
		if err != nil {
			t.Fatalf("insert old setting %s: %v", key, err)
		}
	}

	if err := cleanupRemovedSettings(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("cleanupRemovedSettings: %v", err)
	}

	for _, key := range removedKeys {
		var count int
		if err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM system_settings WHERE key=?", key,
		).Scan(&count); err != nil {
			t.Fatalf("count removed setting %s: %v", key, err)
		}
		if count != 0 {
			t.Fatalf("expected %s to be removed", key)
		}
	}
}

// TestLoadAllExistingIndexes_SQLite 验证 loadAllExistingIndexes 在 SQLite 下能正确返回索引集合
//
// 防御目标：迁移热路径优化（启动时跳过已存在索引）依赖此函数返回正确结果。
// 若返回为空或漏掉索引，会退化为重复执行 CREATE INDEX —— 此时旧的容错路径仍兜底，
// 但远程数据库的网络往返成本会重新出现，违背优化初衷。
func TestLoadAllExistingIndexes_SQLite(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	// 首次迁移前：所有索引尚不存在
	emptyBefore, err := loadAllExistingIndexes(ctx, db, DialectSQLite)
	if err != nil {
		t.Fatalf("loadAllExistingIndexes(empty): %v", err)
	}
	if len(emptyBefore) != 0 {
		t.Fatalf("expected no indexes before migrate, got %v", emptyBefore)
	}

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// 迁移后应能查到所有表的索引
	afterMigrate, err := loadAllExistingIndexes(ctx, db, DialectSQLite)
	if err != nil {
		t.Fatalf("loadAllExistingIndexes(after): %v", err)
	}

	logsIdx := afterMigrate["logs"]
	if logsIdx == nil {
		t.Fatal("logs table missing from index map")
	}
	mustHaveLogs := []string{
		"idx_logs_time_model",
		"idx_logs_time_status",
		"idx_logs_time_channel_model",
		"idx_logs_minute_channel_model",
		"idx_logs_minute_auth_token_status",
		"idx_logs_channel_time_id",
		"idx_logs_channel_model_time_id",
		"idx_logs_time_auth_token",
		"idx_logs_time_actual_model",
		"idx_logs_source_time",
		"idx_logs_source_minute",
	}
	for _, name := range mustHaveLogs {
		if !logsIdx[name] {
			t.Errorf("logs index %s missing after migrate", name)
		}
	}

	// debug_logs 表的索引也应该被包含
	if !afterMigrate["debug_logs"]["idx_debug_logs_created_at"] {
		t.Errorf("debug_logs index idx_debug_logs_created_at missing after migrate")
	}

	// 不存在的表读取得到 nil map（map[nil][key] 安全返回零值）
	if afterMigrate["no_such_table_xyz"] != nil {
		t.Errorf("expected nil for missing table, got %v", afterMigrate["no_such_table_xyz"])
	}
}

// TestMigrate_SQLite_IdempotentSkipsCreateIndex 验证幂等迁移路径不会再次执行 CREATE INDEX
//
// 实现原理：第二次迁移前，预先 DROP 一个索引；如果 migrate 真的跳过了"已存在"的索引而仅
// 重建缺失项，那被 DROP 的索引会被重建，其它索引集合保持不变。
// 这是性能优化的功能等价性证明。
func TestMigrate_SQLite_IdempotentSkipsCreateIndex(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("first migrate: %v", err)
	}

	// 故意删除一个索引，模拟"部分缺失"场景
	if _, err := db.ExecContext(ctx, "DROP INDEX idx_logs_time_model"); err != nil {
		t.Fatalf("drop index: %v", err)
	}
	before, err := loadAllExistingIndexes(ctx, db, DialectSQLite)
	if err != nil {
		t.Fatalf("loadAllExistingIndexes(before): %v", err)
	}
	if before["logs"]["idx_logs_time_model"] {
		t.Fatalf("idx_logs_time_model should be dropped before second migrate")
	}

	// 第二次迁移：应当只重建缺失的索引
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	after, err := loadAllExistingIndexes(ctx, db, DialectSQLite)
	if err != nil {
		t.Fatalf("loadAllExistingIndexes(after): %v", err)
	}
	if !after["logs"]["idx_logs_time_model"] {
		t.Errorf("dropped index idx_logs_time_model should be recreated by second migrate")
	}
}

func TestDeleteSystemSetting_NotExists(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// 删除不存在的设置应该成功（幂等）
	if err := deleteSystemSetting(ctx, db, DialectSQLite, "nonexistent_key"); err != nil {
		t.Fatalf("deleteSystemSetting: %v", err)
	}
}

func TestHasSystemSetting(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// 存在的设置
	exists := hasSystemSetting(ctx, db, DialectSQLite, "log_retention_days")
	if !exists {
		t.Fatal("log_retention_days should exist")
	}

	// 不存在的设置
	exists = hasSystemSetting(ctx, db, DialectSQLite, "nonexistent_key")
	if exists {
		t.Fatal("nonexistent_key should not exist")
	}
}

func TestRecordMigration_Idempotent(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// 记录同一个迁移两次应该不报错（INSERT OR IGNORE）
	if err := recordMigration(ctx, db, "test_migration", DialectSQLite); err != nil {
		t.Fatalf("first recordMigration: %v", err)
	}
	if err := recordMigration(ctx, db, "test_migration", DialectSQLite); err != nil {
		t.Fatalf("second recordMigration: %v", err)
	}

	// 验证迁移已记录
	if !hasMigration(ctx, db, "test_migration", DialectSQLite) {
		t.Fatal("test_migration should be applied")
	}
}

func TestHasMigration_NotApplied(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()

	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	if hasMigration(ctx, db, "never_applied_migration", DialectSQLite) {
		t.Fatal("never_applied_migration should not be applied")
	}
}

func TestMigrateSQLite_SequentialKeyPriorities(t *testing.T) {
	t.Parallel()
	testSequentialKeyPrioritiesMigration(t, openTestDB(t), DialectSQLite)
}

// Shared by SQLite, MySQL and PostgreSQL startup migration tests.
func testSequentialKeyPrioritiesMigration(t *testing.T, db *sql.DB, dialect Dialect) {
	t.Helper()
	ctx := context.Background()
	if err := migrate(ctx, db, dialect); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, auth, strategy string
		priorities, want     []int
	}{
		{"sequential", "api_key", "sequential", []int{0, 0, 0}, []int{2, 1, 0}},
		{"round-robin", "api_key", "round_robin", []int{0, 0, 0}, []int{0, 0, 0}},
		{"custom-sequential", "api_key", "sequential", []int{0, -3, 8}, []int{0, -3, 8}},
		{"custom-round-robin", "api_key", "round_robin", []int{9, 0, -2}, []int{9, 0, -2}},
		{"oauth", "codex_oauth", "sequential", []int{0, 0, 0}, []int{0, 0, 0}},
	}
	for i, tc := range cases {
		id := i + 1
		if _, err := db.ExecContext(ctx, rebindIfPostgres(dialect,
			"INSERT INTO channels (id,name,url,auth_type,created_at,updated_at) VALUES (?,?,'[]',?,1,1)"), id, tc.name, tc.auth); err != nil {
			t.Fatal(err)
		}
		// Insert out of order with non-contiguous indices; include disabled/cooling keys.
		for _, j := range []int{2, 0, 1} {
			if _, err := db.ExecContext(ctx, rebindIfPostgres(dialect, `INSERT INTO api_keys
    (channel_id,key_index,api_key,key_strategy,priority,disabled,cooldown_until,cooldown_duration_ms,created_at,updated_at)
    VALUES (?,?,'sk-test',?,?,1,1234567,456,1,2)`), id, []int{2, 7, 21}[j], tc.strategy, tc.priorities[j]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.ExecContext(ctx, rebindIfPostgres(dialect, "DELETE FROM schema_migrations WHERE version = ?"), sequentialKeyPrioritiesMigrationVersion); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, dialect); err != nil {
		t.Fatal(err)
	}
	for i, tc := range cases {
		for j, want := range tc.want {
			var priority, disabled, until, duration, updated int
			var strategy string
			if err := db.QueryRowContext(ctx, rebindIfPostgres(dialect, `SELECT priority,key_strategy,disabled,cooldown_until,cooldown_duration_ms,updated_at
    FROM api_keys WHERE channel_id = ? AND key_index = ?`), i+1, []int{2, 7, 21}[j]).Scan(&priority, &strategy, &disabled, &until, &duration, &updated); err != nil {
				t.Fatal(err)
			}
			if priority != want || strategy != tc.strategy || disabled != 1 || until != 1234567 || duration != 456 || updated != 2 {
				t.Fatalf("%s key %d: priority=%d want=%d strategy=%s disabled=%d cooldown=%d/%d updated=%d", tc.name, j, priority, want, strategy, disabled, until, duration, updated)
			}
		}
	}
	// Clearing all priorities after the migration must survive later restarts.
	if _, err := db.ExecContext(ctx, "UPDATE api_keys SET priority = 0 WHERE channel_id = 1"); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, dialect); err != nil {
		t.Fatal(err)
	}
	var total int
	if err := db.QueryRowContext(ctx, "SELECT SUM(priority) FROM api_keys WHERE channel_id = 1").Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 0 {
		t.Fatalf("migration reapplied: priority sum=%d", total)
	}
}

func TestInitDefaultSettings_RefreshesTokenVisibilityDescription(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ctx := context.Background()
	if err := migrate(ctx, db, DialectSQLite); err != nil {
		t.Fatal(err)
	}
	var value, defaultValue, description string
	readSetting := func() {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT value, default_value, description FROM system_settings WHERE key = 'api_token_show_channels'`).Scan(&value, &defaultValue, &description); err != nil {
			t.Fatal(err)
		}
	}
	readSetting()
	if value != "false" || defaultValue != "false" || !strings.Contains(description, "实际模型名") {
		t.Fatalf("unexpected initial setting: %q %q %q", value, defaultValue, description)
	}
	if _, err := db.ExecContext(ctx, `UPDATE system_settings SET value = 'true', description = 'old description' WHERE key = 'api_token_show_channels'`); err != nil {
		t.Fatal(err)
	}
	if err := initDefaultSettings(ctx, db, DialectSQLite); err != nil {
		t.Fatal(err)
	}
	readSetting()
	if value != "true" || defaultValue != "false" || !strings.Contains(description, "实际模型名") {
		t.Fatalf("saved value changed or description not refreshed: %q %q %q", value, defaultValue, description)
	}
}

func TestMigrateSQLiteOAuthQuotaPassthroughDefault(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "quota.db")
	store, err := createSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := store.CreateConfig(ctx, &model.Config{Name: "legacy", URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ExecContext(ctx, "ALTER TABLE channels DROP COLUMN oauth_quota_passthrough"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = createSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	got, err := store.GetConfig(ctx, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.OAuthQuotaPassthrough {
		t.Fatal("legacy channel must migrate with false default")
	}
}

func TestReasoningDecisionMigrationAndRoundTripSQLite(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	if err := migrate(context.Background(), db, DialectSQLite); err != nil {
		t.Fatal(err)
	}
	verifyReasoningDecisionMigrationAndRoundTrip(t, db, sqlstore.NewSQLStore(db, "sqlite"), DialectSQLite)
}

func TestPrivacyMaskedMigrationAndRoundTripSQLite(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	if err := migrate(context.Background(), db, DialectSQLite); err != nil {
		t.Fatal(err)
	}
	verifyPrivacyMaskedMigrationAndRoundTrip(t, db, sqlstore.NewSQLStore(db, "sqlite"), DialectSQLite)
}

/**
 * @brief 验证 SQLite 的令牌隐私模式迁移及写入。
 * @param t 测试上下文。
 */
func TestAuthTokenPrivacyModeMigrationAndRoundTripSQLite(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	if err := migrate(context.Background(), db, DialectSQLite); err != nil {
		t.Fatal(err)
	}
	verifyAuthTokenPrivacyModeMigrationAndRoundTrip(t, db, sqlstore.NewSQLStore(db, "sqlite"), DialectSQLite)
}

/**
 * @brief 验证旧令牌跟随全局且正常编辑、混合存储写入可覆盖模式。
 * @param t 测试上下文。
 * @param db 测试数据库。
 * @param store 测试存储。
 * @param dialect 数据库方言。
 */
func verifyAuthTokenPrivacyModeMigrationAndRoundTrip(t *testing.T, db *sql.DB, store *sqlstore.SQLStore, dialect Dialect) {
	t.Helper()
	ctx := context.Background()
	token := &model.AuthToken{Token: model.HashToken("legacy-privacy-mode"), IsActive: true}
	if err := store.CreateAuthToken(ctx, token); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "ALTER TABLE auth_tokens DROP COLUMN privacy_mode"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := migrate(ctx, db, dialect); err != nil {
			t.Fatal(err)
		}
	}

	check := func(want string) {
		t.Helper()
		got, err := store.GetAuthToken(ctx, token.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.PrivacyMode != want {
			t.Fatalf("privacy_mode = %q, want %q", got.PrivacyMode, want)
		}
	}
	check(model.TokenPrivacyModeInherit)
	token.PrivacyMode = model.TokenPrivacyModeOn
	if err := store.UpdateAuthToken(ctx, token); err != nil {
		t.Fatal(err)
	}
	check(model.TokenPrivacyModeOn)
	token.PrivacyMode = model.TokenPrivacyModeOff
	if err := store.UpsertAuthTokenAllFields(ctx, token); err != nil {
		t.Fatal(err)
	}
	check(model.TokenPrivacyModeOff)
}

/**
 * @brief 验证 SQLite 旧日志迁移及估算用量独立存储
 * @param t 测试上下文
 */
func TestUsageEstimateMigrationAndRoundTripSQLite(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	if err := migrate(context.Background(), db, DialectSQLite); err != nil {
		t.Fatal(err)
	}
	verifyUsageEstimateMigrationAndRoundTrip(t, db, sqlstore.NewSQLStore(db, "sqlite"), DialectSQLite)
}

/**
 * @brief 验证 SQLite 旧日志迁移及计费明细快照持久化。
 * @param t 测试上下文。
 */
func TestCostBreakdownMigrationAndRoundTripSQLite(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	if err := migrate(context.Background(), db, DialectSQLite); err != nil {
		t.Fatal(err)
	}
	verifyCostBreakdownMigrationAndRoundTrip(t, db, sqlstore.NewSQLStore(db, "sqlite"), DialectSQLite)
}

/**
 * @brief 验证旧日志为空及单条、批量、调试日志写入路径均保留计费明细快照。
 * @param t 测试上下文。
 * @param db 隔离测试数据库。
 * @param store 目标方言存储。
 * @param dialect 目标 SQL 方言。
 */
func verifyCostBreakdownMigrationAndRoundTrip(t *testing.T, db *sql.DB, store Store, dialect Dialect) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	legacy := &model.LogEntry{Time: model.JSONTime{Time: now}, Model: "legacy", StatusCode: 200, Cost: 0.3}
	if err := store.AddLog(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "ALTER TABLE logs DROP COLUMN cost_breakdown"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := migrate(ctx, db, dialect); err != nil {
			t.Fatal(err)
		}
	}
	breakdown := &util.StandardCostBreakdown{
		Input: util.CostComponent{PricePerMillion: 3, Quantity: 100_000, Cost: 0.3},
		Total: 0.3,
	}
	single := &model.LogEntry{Time: legacy.Time, Model: "single", StatusCode: 200, Cost: breakdown.Total, InputTokens: 100_000, CostBreakdown: breakdown}
	if err := store.AddLog(ctx, single); err != nil {
		t.Fatal(err)
	}
	batch, debug, plain := *single, *single, *single
	batch.Model = "batch"
	debug.Model = "debug"
	debug.DebugData = &model.DebugLogEntry{CreatedAt: now.Unix(), ReqBody: []byte(`{}`)}
	plain.Model = "plain"
	plain.CostBreakdown = nil
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{&batch, &debug, &plain}); err != nil {
		t.Fatal(err)
	}
	logs, err := store.ListLogsRange(ctx, now.Add(-time.Minute), now.Add(time.Minute), 10, 0, nil)
	if err != nil || len(logs) != 5 {
		t.Fatalf("logs: %v, error: %v", logs, err)
	}
	for _, entry := range logs {
		if entry.Cost != breakdown.Total {
			t.Errorf("%s cost = %g, want %g", entry.Model, entry.Cost, breakdown.Total)
		}
		switch entry.Model {
		case "legacy", "plain":
			if entry.CostBreakdown != nil {
				t.Errorf("%s breakdown = %+v, want nil", entry.Model, entry.CostBreakdown)
			}
		case "single", "batch", "debug":
			if entry.CostBreakdown == nil || *entry.CostBreakdown != *breakdown {
				t.Errorf("%s breakdown = %+v, want %+v", entry.Model, entry.CostBreakdown, breakdown)
			}
		default:
			t.Errorf("unexpected log model %q", entry.Model)
		}
	}
	if _, err := db.ExecContext(ctx, "UPDATE logs SET cost_breakdown = '{' WHERE model = 'single'"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ListLogs(ctx, now.Add(-time.Minute), 10, 0, &model.LogFilter{Model: "single"}); err == nil || !strings.Contains(err.Error(), "cost_breakdown") {
		t.Fatalf("invalid breakdown JSON error = %v", err)
	}
}

/**
 * @brief 验证各方言的估算用量迁移、单条及批量往返和统计隔离
 * @param t 测试上下文
 * @param db 隔离测试数据库
 * @param store 目标方言存储
 * @param dialect 目标 SQL 方言
 */
func verifyUsageEstimateMigrationAndRoundTrip(t *testing.T, db *sql.DB, store Store, dialect Dialect) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	if err := store.AddLog(ctx, &model.LogEntry{Time: model.JSONTime{Time: now}, Model: "legacy", StatusCode: 200, Message: "legacy"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "ALTER TABLE logs DROP COLUMN usage_estimate"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := migrate(ctx, db, dialect); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := store.CreateConfig(ctx, &model.Config{Name: "usage-estimate", URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	estimate := &model.TokenUsageEstimate{InputTokens: 120, OutputTokens: 15}
	if err := store.AddLog(ctx, &model.LogEntry{
		Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "estimated", StatusCode: 200, Message: "estimated", UsageEstimate: estimate,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "estimated-batch", StatusCode: 200, Message: "estimated", UsageEstimate: estimate},
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "estimated-debug", StatusCode: 200, Message: "estimated", UsageEstimate: estimate,
			DebugData: &model.DebugLogEntry{CreatedAt: now.Unix(), ReqBody: []byte(`{}`)}},
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "plain", StatusCode: 200, Message: "plain"},
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "actual", StatusCode: 200, Message: "actual", InputTokens: 17, OutputTokens: 11, Cost: 0.5, CostMultiplier: 1},
	}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]*model.TokenUsageEstimate{
		"legacy": nil, "estimated": estimate, "estimated-batch": estimate, "estimated-debug": estimate, "plain": nil, "actual": nil,
	} {
		logs, err := store.ListLogsRange(ctx, now.Add(-time.Minute), now.Add(time.Minute), 10, 0, &model.LogFilter{Model: name})
		if err != nil || len(logs) != 1 {
			t.Fatalf("%s logs: %+v, error = %v", name, logs, err)
		}
		got := logs[0]
		if (got.UsageEstimate == nil) != (want == nil) || got.UsageEstimate != nil && *got.UsageEstimate != *want {
			t.Fatalf("%s usage_estimate = %+v, want %+v", name, got.UsageEstimate, want)
		}
		if name != "actual" && (got.InputTokens != 0 || got.OutputTokens != 0 || got.ReasoningTokens != 0 ||
			got.CacheReadInputTokens != 0 || got.CacheCreationInputTokens != 0 || got.Cache5mInputTokens != 0 || got.Cache1hInputTokens != 0 || got.Cost != 0) {
			t.Fatalf("%s estimate changed actual usage or cost: %+v", name, got)
		}
	}
	var raw sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT usage_estimate FROM logs WHERE model = 'plain'").Scan(&raw); err != nil || raw.Valid {
		t.Fatalf("plain usage_estimate = %+v, error = %v", raw, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT usage_estimate FROM logs WHERE model = 'estimated'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var stored map[string]int
	if err := json.Unmarshal([]byte(raw.String), &stored); err != nil || len(stored) != 2 || stored["input_tokens"] != 120 || stored["output_tokens"] != 15 {
		t.Fatalf("stored usage_estimate = %+v, error = %v", stored, err)
	}
	stats, err := store.GetStatsLite(ctx, now.Add(-time.Minute), now.Add(time.Minute), &model.LogFilter{ChannelID: &cfg.ID})
	if err != nil || len(stats) != 5 {
		t.Fatalf("usage stats = %+v, error = %v", stats, err)
	}
	var input, output int64
	var cost float64
	for _, stat := range stats {
		if stat.TotalInputTokens != nil {
			input += *stat.TotalInputTokens
		}
		if stat.TotalOutputTokens != nil {
			output += *stat.TotalOutputTokens
		}
		if stat.TotalCost != nil {
			cost += *stat.TotalCost
		}
	}
	if input != 17 || output != 11 || cost != 0.5 {
		t.Fatalf("estimates changed aggregate input/output/cost: %d/%d/%g", input, output, cost)
	}
	if _, err := db.ExecContext(ctx, "UPDATE logs SET usage_estimate = '{' WHERE model = 'estimated'"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ListLogs(ctx, now.Add(-time.Minute), 10, 0, &model.LogFilter{Model: "estimated"}); err == nil || !strings.Contains(err.Error(), "usage_estimate") {
		t.Fatalf("invalid estimate JSON error = %v", err)
	}
}

/**
 * @brief 验证旧库迁移及单条和批量写入保留脱敏计数和扫描耗时。
 * @param t 测试上下文。
 * @param db 测试数据库。
 * @param store 测试存储。
 * @param dialect 数据库方言。
 */
func verifyPrivacyMaskedMigrationAndRoundTrip(t *testing.T, db *sql.DB, store Store, dialect Dialect) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	if err := store.AddLog(ctx, &model.LogEntry{Time: model.JSONTime{Time: now}, Model: "legacy", StatusCode: 200, Message: "legacy"}); err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"privacy_masked", "privacy_mask_ns"} {
		if _, err := db.ExecContext(ctx, "ALTER TABLE logs DROP COLUMN "+column); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := migrate(ctx, db, dialect); err != nil {
			t.Fatal(err)
		}
	}
	counts := &privacy.Counts{Secret: 2, Personal: 1}
	if err := store.AddLog(ctx, &model.LogEntry{
		Time: model.JSONTime{Time: now}, Model: "scanned", StatusCode: 200, Message: "scanned", PrivacyMaskNS: 789,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{Time: model.JSONTime{Time: now}, Model: "masked", StatusCode: 200, Message: "masked", PrivacyMasked: counts, PrivacyMaskNS: 12345},
		{Time: model.JSONTime{Time: now}, Model: "plain", StatusCode: 200, Message: "plain"},
	}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]struct {
		counts *privacy.Counts
		ns     int64
	}{"legacy": {}, "masked": {counts: counts, ns: 12345}, "scanned": {ns: 789}, "plain": {}} {
		logs, err := store.ListLogs(ctx, now.Add(-time.Minute), 10, 0, &model.LogFilter{Model: name})
		if err != nil || len(logs) != 1 {
			t.Fatalf("%s logs: %+v, error = %v", name, logs, err)
		}
		if got := logs[0].PrivacyMasked; (got == nil) != (want.counts == nil) || got != nil && *got != *want.counts {
			t.Fatalf("%s privacy_masked = %+v, want %+v", name, got, want.counts)
		}
		if got := logs[0].PrivacyMaskNS; got != want.ns {
			t.Fatalf("%s privacy_mask_ns = %d, want %d", name, got, want.ns)
		}
	}
	var raw sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT privacy_masked FROM logs WHERE model = 'plain'").Scan(&raw); err != nil || raw.Valid {
		t.Fatalf("plain privacy_masked = %+v, error = %v", raw, err)
	}
}

func verifyReasoningDecisionMigrationAndRoundTrip(t *testing.T, db *sql.DB, store Store, dialect Dialect) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	legacy := &model.LogEntry{Time: model.JSONTime{Time: now}, Model: "legacy", StatusCode: 200, Message: "legacy"}
	if err := store.AddLog(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "ALTER TABLE logs DROP COLUMN reasoning_decision"); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, dialect); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, dialect); err != nil {
		t.Fatal(err)
	}
	logs, err := store.ListLogs(ctx, now.Add(-time.Minute), 10, 0, nil)
	if err != nil || len(logs) != 1 || logs[0].ReasoningDecision != nil {
		t.Fatalf("legacy log after migration: %+v, error = %v", logs, err)
	}
	metadata := &model.ReasoningDecision{Status: "applied", SuggestedEffort: "high", ClientEffort: "xhigh", CostUnknown: true}
	decision := &model.LogEntry{Time: model.JSONTime{Time: now}, Model: "jev-latest", ClientProtocol: "system_one",
		StatusCode: 200, Message: "decision", ReasoningDecision: metadata, InputTokens: 25, Cost: 0.5}
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{decision}); err != nil {
		t.Fatal(err)
	}
	logs, err = store.ListLogs(ctx, now.Add(-time.Minute), 10, 0, &model.LogFilter{ClientProtocol: "system_one"})
	if err != nil || len(logs) != 1 {
		t.Fatalf("decision logs: %+v, error = %v", logs, err)
	}
	if got := logs[0]; got.ReasoningDecision == nil || *got.ReasoningDecision != *metadata || got.InputTokens != 25 || got.Cost != 0.5 {
		t.Fatalf("decision metadata = %+v", got)
	}
}

/**
 * @brief 验证旧库新增 OpenAI 写入分桶后单条、批量与 debug 日志往返。
 * @param t 测试上下文。
 */
func TestOpenAICacheWriteTTLMigrationAndRoundTripSQLite(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	if err := migrate(context.Background(), db, DialectSQLite); err != nil {
		t.Fatal(err)
	}
	verifyOpenAICacheWriteTTLMigrationAndRoundTrip(t, db, sqlstore.NewSQLStore(db, "sqlite"), DialectSQLite)
}

/**
 * @brief 验证各方言旧库新增 TTL 列时不猜测历史分桶，且全部日志写入路径保留明细。
 * @param t 测试上下文。
 * @param db 隔离数据库。
 * @param store 当前数据库的存储实例。
 * @param dialect SQL 方言。
 */
func verifyOpenAICacheWriteTTLMigrationAndRoundTrip(t *testing.T, db *sql.DB, store Store, dialect Dialect) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	if err := store.AddLog(ctx, &model.LogEntry{Time: model.JSONTime{Time: now}, Model: "ttl-legacy", StatusCode: 200, CacheCreationInputTokens: 100, Cache5mInputTokens: 100}); err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"cache_30m_input_tokens", "cache_12h_input_tokens"} {
		if _, err := db.ExecContext(ctx, "ALTER TABLE logs DROP COLUMN "+column); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := migrate(ctx, db, dialect); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := store.CreateConfig(ctx, &model.Config{Name: "ttl", URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	makeLog := func(name string) *model.LogEntry {
		return &model.LogEntry{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: name, StatusCode: 200, InputTokens: 10, OutputTokens: 1, CacheCreationInputTokens: 100, Cache30mInputTokens: 30, Cache12hInputTokens: 70, Cost: 0.0003, CostMultiplier: 1}
	}
	if err := store.AddLog(ctx, makeLog("ttl-single")); err != nil {
		t.Fatal(err)
	}
	debug := makeLog("ttl-debug")
	debug.DebugData = &model.DebugLogEntry{CreatedAt: now.Unix(), ReqBody: []byte(`{}`)}
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{makeLog("ttl-batch"), debug}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ttl-legacy", "ttl-single", "ttl-batch", "ttl-debug"} {
		entries, err := store.ListLogsRange(ctx, now.Add(-time.Minute), now.Add(time.Minute), 10, 0, &model.LogFilter{Model: name})
		if err != nil || len(entries) != 1 {
			t.Fatalf("%s entries=%+v err=%v", name, entries, err)
		}
		entry := entries[0]
		if name == "ttl-legacy" {
			if entry.Cache30mInputTokens != 0 || entry.Cache12hInputTokens != 0 || entry.Cache5mInputTokens != 100 {
				t.Fatalf("legacy TTL guessed: %+v", entry)
			}
			continue
		}
		if entry.Cache30mInputTokens != 30 || entry.Cache12hInputTokens != 70 || entry.Cache5mInputTokens != 0 || entry.Cache1hInputTokens != 0 || entry.CacheCreationInputTokens != 100 || entry.InputTokens != 10 || entry.Cost != 0.0003 {
			t.Fatalf("%s entry=%+v", name, entry)
		}
	}
}

/**
 * @brief 验证旧刷新 journal 增补 owner 不会解除未知 grant 或改写已有回执
 * @param t 测试上下文
 */
func TestMigrate_SQLite_RefreshJournalOwnerPreservesLegacyRecords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTestDB(t)
	if _, err := db.ExecContext(ctx, `CREATE TABLE codex_refresh_journal (grant_key VARCHAR(64) PRIMARY KEY, receipt TEXT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO codex_refresh_journal (grant_key, receipt) VALUES ('legacy-pending', NULL), ('legacy-complete', '{"access_token":"saved"}')`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := migrate(ctx, db, DialectSQLite); err != nil {
			t.Fatal(err)
		}
	}
	store := sqlstore.NewSQLStore(db, "sqlite")
	if claimed, err := store.RefreshClaim(ctx, "legacy-pending", "new-owner"); err != nil || claimed {
		t.Fatalf("legacy grant reclaimed: claimed=%v err=%v", claimed, err)
	}
	for _, key := range []string{"legacy-pending", "legacy-complete"} {
		if err := store.RefreshRelease(ctx, key, "new-owner"); err == nil {
			t.Fatalf("legacy grant %s released", key)
		}
		var owner sql.NullString
		if err := db.QueryRowContext(ctx, `SELECT claim_owner FROM codex_refresh_journal WHERE grant_key = ?`, key).Scan(&owner); err != nil || owner.Valid {
			t.Fatalf("legacy owner=%+v err=%v", owner, err)
		}
	}
	if receipt, exists, err := store.RefreshRead(ctx, "legacy-pending"); err != nil || !exists || receipt != nil {
		t.Fatalf("legacy pending=(%q, %v, %v)", receipt, exists, err)
	}
	if receipt, exists, err := store.RefreshRead(ctx, "legacy-complete"); err != nil || !exists || string(receipt) != `{"access_token":"saved"}` {
		t.Fatalf("legacy receipt=(%q, %v, %v)", receipt, exists, err)
	}
	if claimed, err := store.RefreshClaim(ctx, "new-grant", "new-owner"); err != nil || !claimed {
		t.Fatalf("new grant claimed=%v err=%v", claimed, err)
	}
	if err := store.RefreshRelease(ctx, "new-grant", "new-owner"); err != nil {
		t.Fatal(err)
	}
}
