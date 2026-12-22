package storage

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/config"
	"ccLoad/internal/model"
	sqlstore "ccLoad/internal/storage/sql"
)

func TestIsDirWritable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if !isDirWritable(dir) {
		t.Fatalf("expected dir writable: %s", dir)
	}

	filePath := filepath.Join(dir, "f")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file failed: %v", err)
	}
	if isDirWritable(filePath) {
		t.Fatalf("expected file path not writable as dir: %s", filePath)
	}

	if isDirWritable(filepath.Join(dir, "no_such_dir")) {
		t.Fatal("expected non-existent dir not writable")
	}
}

func TestResolveSQLitePath_DefaultAndFallback(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd failed: %v", err)
	}

	tmp := t.TempDir()
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("Chdir failed: %v", err)
	}
	defer func() { _ = os.Chdir(wd) }()

	// 默认：data 目录可创建/可写
	got := resolveSQLitePath()
	if got != filepath.Join("data", "ccload.db") {
		t.Fatalf("resolveSQLitePath()=%q, want %q", got, filepath.Join("data", "ccload.db"))
	}

	// fallback：用同名文件阻止 data 目录创建
	if err := os.RemoveAll("data"); err != nil {
		t.Fatalf("RemoveAll(data) failed: %v", err)
	}
	if err := os.WriteFile("data", []byte("not a dir"), 0o600); err != nil {
		t.Fatalf("write data file failed: %v", err)
	}

	got2 := resolveSQLitePath()
	if !strings.Contains(got2, filepath.Join(os.TempDir(), "ccload")) {
		t.Fatalf("expected fallback path under temp dir, got %q", got2)
	}
}

func TestGetLogSyncDays(t *testing.T) {
	t.Setenv("CCLOAD_SQLITE_LOG_DAYS", "")
	if got := getLogSyncDays(); got != 7 {
		t.Fatalf("default getLogSyncDays=%d, want 7", got)
	}

	t.Setenv("CCLOAD_SQLITE_LOG_DAYS", "0")
	if got := getLogSyncDays(); got != 0 {
		t.Fatalf("getLogSyncDays=%d, want 0", got)
	}

	t.Setenv("CCLOAD_SQLITE_LOG_DAYS", "-1")
	if got := getLogSyncDays(); got != -1 {
		t.Fatalf("getLogSyncDays=%d, want -1", got)
	}

	t.Setenv("CCLOAD_SQLITE_LOG_DAYS", "-2")
	if got := getLogSyncDays(); got != 7 {
		t.Fatalf("invalid getLogSyncDays=%d, want 7", got)
	}

	t.Setenv("CCLOAD_SQLITE_LOG_DAYS", "not-an-int")
	if got := getLogSyncDays(); got != 7 {
		t.Fatalf("invalid getLogSyncDays=%d, want 7", got)
	}
}

func TestNewStore_SQLiteMode_UsesTempCWDDefaultPath(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd failed: %v", err)
	}
	tmp := t.TempDir()
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("Chdir failed: %v", err)
	}
	defer func() { _ = os.Chdir(wd) }()

	t.Setenv("CCLOAD_MYSQL", "")
	t.Setenv("SQLITE_PATH", "")

	s, err := NewStore()
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	defer func() { _ = s.Close() }()

	if err := s.Ping(context.Background()); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}
}

func TestValidateJournalMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input    string
		expected string
	}{
		{"", "WAL"},
		{"WAL", "WAL"},
		{"wal", "WAL"},
		{"DELETE", "DELETE"},
		{"delete", "DELETE"},
		{"TRUNCATE", "TRUNCATE"},
		{"PERSIST", "PERSIST"},
		{"MEMORY", "MEMORY"},
		{"OFF", "OFF"},
	}

	for _, tc := range tests {
		t.Run("mode_"+tc.input, func(t *testing.T) {
			result := validateJournalMode(tc.input)
			if result != tc.expected {
				t.Errorf("validateJournalMode(%q) = %q, want %q", tc.input, result, tc.expected)
			}
		})
	}
}

func TestBuildSQLiteDSN(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	dsn := buildSQLiteDSN(dbPath)
	if !strings.Contains(dsn, dbPath) {
		t.Errorf("DSN should contain db path, got %q", dsn)
	}
	if !strings.Contains(dsn, "journal_mode") {
		t.Errorf("DSN should contain journal_mode pragma, got %q", dsn)
	}
	if !strings.Contains(dsn, "busy_timeout") {
		t.Errorf("DSN should contain busy_timeout pragma, got %q", dsn)
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open SQLite: %v", err)
	}
	defer func() { _ = db.Close() }()

	var foreignKeys int
	if err := db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatalf("query foreign_keys pragma: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys=%d, want 1", foreignKeys)
	}
}

func TestNewStore_WithExplicitSQLitePath(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "explicit.db")

	t.Setenv("CCLOAD_MYSQL", "")
	t.Setenv("SQLITE_PATH", dbPath)

	s, err := NewStore()
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	defer func() { _ = s.Close() }()

	// 验证文件存在
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		t.Fatalf("database file not created at %s", dbPath)
	}

	if err := s.Ping(context.Background()); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}
}

func TestCreateSQLiteStore_CreatesParentDir(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "nested", "deep", "test.db")

	store, err := CreateSQLiteStore(dbPath)
	if err != nil {
		t.Fatalf("CreateSQLiteStore failed: %v", err)
	}
	defer func() { _ = store.Close() }()

	// 验证父目录被创建
	if _, err := os.Stat(filepath.Dir(dbPath)); os.IsNotExist(err) {
		t.Fatalf("parent directory not created")
	}
}

/**
 * @brief 验证 SQLite 内存实例保留默认设置和外键约束，并且读写与关闭相互独立
 * @param t 测试上下文
 */
func TestCreateSQLiteStore_MemoryInstancesAreIsolated(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	openStore := func(path string) Store {
		t.Helper()
		store, err := CreateSQLiteStore(path)
		if err != nil {
			t.Fatalf("CreateSQLiteStore(%q): %v", path, err)
		}
		t.Cleanup(func() { _ = store.Close() })
		return store
	}

	fileStore := openStore(filepath.Join(t.TempDir(), "defaults.db"))
	defaults, err := fileStore.ListAllSettings(ctx)
	if err != nil {
		t.Fatalf("list file store defaults: %v", err)
	}
	assertDefaults := func(store Store) {
		t.Helper()
		settings, err := store.ListAllSettings(ctx)
		if err != nil {
			t.Fatalf("list memory store defaults: %v", err)
		}
		if len(settings) != len(defaults) {
			t.Fatalf("memory store has %d settings, want %d", len(settings), len(defaults))
		}
		for i, setting := range settings {
			got, want := *setting, *defaults[i]
			got.UpdatedAt, want.UpdatedAt = 0, 0
			if got.Key == config.PrivacyPlaceholderKeySettingKey {
				got.Value, want.Value = "", "" // 每个新库各自随机生成
			}
			if got != want {
				t.Errorf("memory store setting = %+v, want %+v", got, want)
			}
		}
	}

	first := openStore(":memory:")
	assertDefaults(first)
	if err := first.UpdateSetting(ctx, "log_retention_days", "30"); err != nil {
		t.Fatalf("update first memory store: %v", err)
	}
	second := openStore(":memory:")
	setting, err := first.GetSetting(ctx, "log_retention_days")
	if err != nil || setting.Value != "30" {
		t.Fatalf("first store after opening second: setting = %+v, err = %v", setting, err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close first memory store: %v", err)
	}
	assertDefaults(second)

	var foreignKeys int
	if err := second.(*sqlstore.SQLStore).QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		t.Fatalf("second store foreign_keys = %d, err = %v, want 1", foreignKeys, err)
	}
}

/**
 * @brief 验证内存库关闭后新开的库仍从模板状态开始：数据、种子设置与自增序列复位，改过的表结构不遗留
 * @param t 测试上下文
 */
func TestCreateSQLiteStore_MemoryStoreAfterCloseStartsFromTemplate(t *testing.T) {
	ctx := t.Context()
	openStore := func() *sqlstore.SQLStore {
		t.Helper()
		store, err := CreateSQLiteStore(":memory:")
		if err != nil {
			t.Fatalf("CreateSQLiteStore: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		return store.(*sqlstore.SQLStore)
	}
	createChannel := func(store *sqlstore.SQLStore) int64 {
		t.Helper()
		created, err := store.CreateConfig(ctx, &model.Config{
			Name:     "pooled",
			AuthType: model.AuthTypeAPIKey,
			URLs:     model.ChannelURLs{{URL: "https://example.com"}},
			Enabled:  true,
		})
		if err != nil {
			t.Fatalf("create channel: %v", err)
		}
		return created.ID
	}

	dirty := openStore()
	defaultRetention, err := dirty.GetSetting(ctx, "log_retention_days")
	if err != nil {
		t.Fatalf("get default setting: %v", err)
	}
	firstID := createChannel(dirty)
	if err := dirty.UpdateSetting(ctx, "log_retention_days", "30"); err != nil {
		t.Fatalf("update setting: %v", err)
	}
	if err := dirty.Close(); err != nil {
		t.Fatalf("close dirty store: %v", err)
	}

	clean := openStore()
	configs, err := clean.ListConfigs(ctx)
	if err != nil || len(configs) != 0 {
		t.Fatalf("channels after reopen = %d, err = %v, want 0", len(configs), err)
	}
	retention, err := clean.GetSetting(ctx, "log_retention_days")
	if err != nil || retention.Value != defaultRetention.Value {
		t.Fatalf("log_retention_days after reopen = %+v, err = %v, want %q", retention, err, defaultRetention.Value)
	}
	if id := createChannel(clean); id != firstID {
		t.Fatalf("channel id after reopen = %d, want %d", id, firstID)
	}
	if _, err := clean.ExecContext(ctx, "CREATE TRIGGER pool_probe BEFORE INSERT ON channels BEGIN SELECT 1; END"); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	if err := clean.Close(); err != nil {
		t.Fatalf("close schema-changed store: %v", err)
	}

	fresh := openStore()
	var triggers int
	if err := fresh.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type = 'trigger'").Scan(&triggers); err != nil || triggers != 0 {
		t.Fatalf("triggers after reopen = %d, err = %v, want 0", triggers, err)
	}
}

func TestHybridBootstrapRetriesPendingImportAndPreservesExistingDatabase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fresh.db")
	store, err := createSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	needsImport, err := prepareHybridBootstrap(ctx, store, false)
	if err != nil || !needsImport {
		t.Fatalf("fresh prepare = (%v, %v), want import", needsImport, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = createSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	needsImport, err = prepareHybridBootstrap(ctx, store, true)
	if err != nil || !needsImport {
		t.Fatalf("pending prepare = (%v, %v), want retry", needsImport, err)
	}
	if err := completeHybridBootstrap(ctx, store); err != nil {
		t.Fatal(err)
	}
	needsImport, err = prepareHybridBootstrap(ctx, store, true)
	if err != nil || needsImport {
		t.Fatalf("complete prepare = (%v, %v), want skip", needsImport, err)
	}

	legacyPath := filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := createSQLiteStore(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = legacy.Close() }()
	needsImport, err = prepareHybridBootstrap(ctx, legacy, true)
	if err != nil || needsImport {
		t.Fatalf("existing unmarked prepare = (%v, %v), want preserve", needsImport, err)
	}

	interruptedPath := filepath.Join(t.TempDir(), "interrupted.db")
	interrupted, err := createSQLiteStore(interruptedPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = interrupted.Close() }()
	if _, err := interrupted.ExecContext(ctx, `
		CREATE TABLE hybrid_bootstrap_state (
			id INTEGER PRIMARY KEY,
			status VARCHAR(16) NOT NULL,
			updated_at BIGINT NOT NULL
		)
	`); err != nil {
		t.Fatal(err)
	}
	needsImport, err = prepareHybridBootstrap(ctx, interrupted, true)
	if err != nil || !needsImport {
		t.Fatalf("empty marker prepare = (%v, %v), want retry", needsImport, err)
	}
}

/**
 * @brief 验证保留下来的本地库改用主库的占位符密钥，重新打开后不变
 * @param t 测试上下文
 */
func TestHybridExistingSQLiteAdoptsPrimaryPrivacyKey(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	open := func(path string) *sqlstore.SQLStore {
		t.Helper()
		store, err := createSQLiteStore(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	keyOf := func(store *sqlstore.SQLStore) string {
		t.Helper()
		setting, err := store.GetSetting(ctx, config.PrivacyPlaceholderKeySettingKey)
		if err != nil {
			t.Fatal(err)
		}
		return setting.Value
	}
	localPath := filepath.Join(t.TempDir(), "local.db")
	primary, local := open(filepath.Join(t.TempDir(), "primary.db")), open(localPath)
	want := keyOf(primary)
	if keyOf(local) == want {
		t.Fatal("independent databases share a placeholder key")
	}
	if err := adoptPrimaryPrivacyKey(ctx, primary, local); err != nil {
		t.Fatal(err)
	}
	if err := local.Close(); err != nil {
		t.Fatal(err)
	}
	if got := keyOf(open(localPath)); got != want {
		t.Fatalf("local key after reopen = %q, want primary key %q", got, want)
	}
}

func TestNewStore_HybridCompleteSQLiteRequiresPrimaryForLogRestore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authoritative.db")
	store, err := createSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := prepareHybridBootstrap(ctx, store, true); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CCLOAD_MYSQL", "user:pass@tcp(127.0.0.1:1)/offline?parseTime=true")
	t.Setenv("CCLOAD_POSTGRES", "")
	t.Setenv("CCLOAD_ENABLE_SQLITE_REPLICA", "1")
	t.Setenv("SQLITE_PATH", path)
	started := time.Now()
	_, err = NewStore()
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("NewStore with offline primary succeeded, want startup failure")
	}
	if !strings.Contains(err.Error(), "MySQL 初始化失败") {
		t.Fatalf("NewStore error=%q, want MySQL initialization failure", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("connection-refused primary took too long to fail: %v", elapsed)
	}
}

func TestSQLiteFileStoreAnalyticsReadsDoNotWaitForWriteConnection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := createSQLiteStore(filepath.Join(t.TempDir(), "analytics.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	now := time.Now()
	if err := store.AddLog(ctx, &model.LogEntry{
		Time: model.JSONTime{Time: now}, Model: "m", ChannelID: 1, StatusCode: 200, LogSource: model.LogSourceProxy,
	}); err != nil {
		t.Fatal(err)
	}

	// Occupy the only write connection, as a long write transaction would.
	tx, err := store.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	logs, total, err := store.ListLogsRangeWithCount(readCtx, now.Add(-time.Minute), now.Add(time.Minute), 10, 0, nil)
	if err != nil || total != 1 || len(logs) != 1 {
		t.Fatalf("analytics read while writer busy = (%d logs, total %d, %v), want the committed log", len(logs), total, err)
	}
}
