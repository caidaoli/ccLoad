package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
)

/**
 * @brief 限定允许通过 SQLite PRAGMA 检查并增量迁移的内部表名，阻止动态标识符注入
 */
var sqliteMigratableTables = map[string]bool{
	"logs":                    true,
	"auth_tokens":             true,
	"channel_models":          true,
	"channel_model_cooldowns": true,
	"api_keys":                true,
	"channels":                true,
	"debug_logs":              true,
	"schema_migrations":       true,
	"codex_refresh_journal":   true,
	"web_sessions":            true,
}

type sqliteColumnDef struct {
	name       string
	definition string
}

func ensureSQLiteColumns(ctx context.Context, db *sql.DB, table string, cols []sqliteColumnDef) error {
	existingCols, err := sqliteExistingColumns(ctx, db, table)
	if err != nil {
		return err
	}

	for _, col := range cols {
		if existingCols[col.name] {
			continue
		}
		if _, err := db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, col.name, col.definition)); err != nil {
			return fmt.Errorf("add %s: %w", col.name, err)
		}
	}

	return nil
}

// mysqlColumnDef MySQL列定义
type mysqlColumnDef struct {
	name       string
	definition string
}

// ensureMySQLColumns 通用MySQL添加列函数（幂等操作）
func ensureMySQLColumns(ctx context.Context, db *sql.DB, table string, cols []mysqlColumnDef) error {
	added := false
	for _, col := range cols {
		var count int
		if err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=? AND COLUMN_NAME=?",
			table, col.name,
		).Scan(&count); err != nil {
			return fmt.Errorf("check %s field: %w", col.name, err)
		}
		if count == 0 {
			if _, err := db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, col.name, col.definition)); err != nil {
				return fmt.Errorf("add %s column: %w", col.name, err)
			}
			added = true
		}
	}
	if added {
		log.Printf("[MIGRATE] 已向 %s 添加列", table)
	}
	return nil
}

// ensurePostgresColumns 通用 PostgreSQL 添加列（幂等）
func ensurePostgresColumns(ctx context.Context, db *sql.DB, table string, cols []mysqlColumnDef) error {
	added := false
	for _, col := range cols {
		def := stripMySQLColumnDecorators(col.definition)
		def = mysqlColDefToPostgres(def)
		var count int
		if err := db.QueryRowContext(ctx,
			rebindIfPostgres(DialectPostgres, "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name=? AND column_name=?"),
			table, col.name,
		).Scan(&count); err != nil {
			return fmt.Errorf("check %s field: %w", col.name, err)
		}
		if count == 0 {
			if _, err := db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, col.name, def)); err != nil {
				return fmt.Errorf("add %s column: %w", col.name, err)
			}
			added = true
		}
	}
	if added {
		log.Printf("[MIGRATE] 已向 %s 添加列 (postgres)", table)
	}
	return nil
}

func stripMySQLColumnDecorators(def string) string {
	// 去掉 COMMENT '...'
	for {
		i := strings.Index(strings.ToUpper(def), " COMMENT ")
		if i < 0 {
			break
		}
		def = strings.TrimSpace(def[:i])
	}
	return def
}

func mysqlColDefToPostgres(def string) string {
	def = strings.ReplaceAll(def, "TINYINT", "SMALLINT")
	def = strings.ReplaceAll(def, "DOUBLE", "DOUBLE PRECISION")
	def = strings.ReplaceAll(def, "LONGBLOB", "BYTEA")
	return def
}

// ensureColumn 跨方言单列幂等添加。
// MySQL 走 INFORMATION_SCHEMA 探测 + ALTER ADD；SQLite 走 PRAGMA table_info + ALTER ADD。
// 调用方各自传入 MySQL/SQLite 列定义子句（不含 ADD COLUMN 关键字）。
func ensureColumn(ctx context.Context, db *sql.DB, dialect Dialect, table, col, mysqlDef, sqliteDef string) error {
	switch dialect {
	case DialectMySQL:
		return ensureMySQLColumns(ctx, db, table, []mysqlColumnDef{{name: col, definition: mysqlDef}})
	case DialectPostgres:
		return ensurePostgresColumns(ctx, db, table, []mysqlColumnDef{{name: col, definition: mysqlDef}})
	default:
		return ensureSQLiteColumns(ctx, db, table, []sqliteColumnDef{{name: col, definition: sqliteDef}})
	}
}

func ensureModelCooldownDuration(ctx context.Context, db *sql.DB, dialect Dialect) error {
	if err := ensureColumn(
		ctx,
		db,
		dialect,
		"channel_model_cooldowns",
		"cooldown_duration_ms",
		"BIGINT NOT NULL DEFAULT 0",
		"INTEGER NOT NULL DEFAULT 0",
	); err != nil {
		return err
	}

	if _, err := db.ExecContext(ctx, `
		UPDATE channel_model_cooldowns
		SET cooldown_duration_ms = (cooldown_until - updated_at) * 1000
		WHERE cooldown_duration_ms = 0 AND cooldown_until > updated_at
	`); err != nil {
		return fmt.Errorf("backfill model cooldown duration: %w", err)
	}
	return nil
}

func sqliteExistingColumns(ctx context.Context, db *sql.DB, table string) (map[string]bool, error) {
	if !sqliteMigratableTables[table] {
		return nil, fmt.Errorf("invalid table name: %s", table)
	}

	rows, err := db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return nil, fmt.Errorf("get table info: %w", err)
	}
	defer func() { _ = rows.Close() }()

	existingCols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dfltValue any
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return nil, fmt.Errorf("scan column info: %w", err)
		}
		existingCols[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate columns: %w", err)
	}

	return existingCols, nil
}

/**
 * @brief 幂等补齐日志表字段，旧日志的展示元数据、计费明细快照和流量保持 NULL
 * @param ctx 迁移上下文
 * @param db 迁移目标数据库
 * @param dialect 目标 SQL 方言
 * @return 列检查或迁移失败时返回数据库错误，否则返回 nil
 * @note 修改目标数据库的日志表结构
 */
func ensureLogsNewColumns(ctx context.Context, db *sql.DB, dialect Dialect) error {
	for _, column := range []string{"reasoning_decision", "privacy_masked", "usage_estimate", "cost_breakdown"} {
		if err := ensureColumn(ctx, db, dialect, "logs", column, "TEXT NULL", "TEXT NULL"); err != nil {
			return err
		}
	}
	for _, column := range []string{"cache_30m_input_tokens", "cache_12h_input_tokens", "privacy_mask_ns"} {
		if err := ensureColumn(ctx, db, dialect, "logs", column, "BIGINT NOT NULL DEFAULT 0", "INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	for _, column := range []string{"client_in", "client_out", "upstream_in", "upstream_out"} {
		if err := ensureColumn(ctx, db, dialect, "logs", column, "BIGINT NULL", "INTEGER NULL"); err != nil {
			return err
		}
	}
	switch dialect {
	case DialectMySQL:
		if err := ensureLogsMinuteBucketMySQL(ctx, db); err != nil {
			return err
		}
		if err := ensureLogsAuthTokenIDMySQL(ctx, db); err != nil {
			return err
		}
		if err := ensureLogsClientIPMySQL(ctx, db); err != nil {
			return err
		}
		if err := ensureLogsCacheFieldsMySQL(ctx, db); err != nil {
			return err
		}
		if err := ensureLogsAPIKeyHashMySQL(ctx, db); err != nil {
			return err
		}
		if err := ensureLogsActualModelMySQL(ctx, db); err != nil {
			return err
		}
		if err := ensureLogsResponseModelMySQL(ctx, db); err != nil {
			return err
		}
		if err := ensureLogsBaseURLMySQL(ctx, db); err != nil {
			return err
		}
		if err := ensureLogsServiceTierMySQL(ctx, db); err != nil {
			return err
		}
		if err := ensureLogsThinkingEffortMySQL(ctx, db); err != nil {
			return err
		}
		return ensureLogsLogSourceMySQL(ctx, db)
	case DialectPostgres:
		return ensureLogsColumnsPostgres(ctx, db)
	default:
		return ensureLogsColumnsSQLite(ctx, db)
	}
}

// ensureLogsColumnsPostgres PostgreSQL 增量迁移 logs 新字段（新库 DDL 已含全列；此路径服务旧库）
func ensureLogsColumnsPostgres(ctx context.Context, db *sql.DB) error {
	if err := ensurePostgresColumns(ctx, db, "logs", []mysqlColumnDef{
		{name: "minute_bucket", definition: "BIGINT NOT NULL DEFAULT 0"},
		{name: "auth_token_id", definition: "BIGINT NOT NULL DEFAULT 0"},
		{name: "client_ip", definition: "VARCHAR(64) NOT NULL DEFAULT ''"},
		{name: "cache_5m_input_tokens", definition: "BIGINT NOT NULL DEFAULT 0"},
		{name: "cache_1h_input_tokens", definition: "BIGINT NOT NULL DEFAULT 0"},
		{name: "actual_model", definition: "VARCHAR(191) NOT NULL DEFAULT ''"},
		{name: "response_model", definition: "VARCHAR(191) NOT NULL DEFAULT ''"},
		{name: "log_source", definition: "VARCHAR(32) NOT NULL DEFAULT 'proxy'"},
		{name: "api_key_hash", definition: "VARCHAR(64) NOT NULL DEFAULT ''"},
		{name: "base_url", definition: "VARCHAR(500) NOT NULL DEFAULT ''"},
		{name: "service_tier", definition: "VARCHAR(32) NOT NULL DEFAULT ''"},
		{name: "thinking_effort", definition: "VARCHAR(32) NOT NULL DEFAULT ''"},
		{name: "reasoning_tokens", definition: "INT NOT NULL DEFAULT 0"},
	}); err != nil {
		return err
	}
	// 历史回填与 MySQL 同语义，标记记到 schema_migrations
	const cache5mBackfillMarker = "cache_5m_backfill_done"
	if !hasMigration(ctx, db, cache5mBackfillMarker, DialectPostgres) {
		if _, err := db.ExecContext(ctx,
			"UPDATE logs SET cache_5m_input_tokens = cache_creation_input_tokens WHERE cache_5m_input_tokens = 0 AND cache_1h_input_tokens = 0 AND cache_creation_input_tokens > 0",
		); err != nil {
			return fmt.Errorf("migrate cache_5m data: %w", err)
		}
		if _, err := db.ExecContext(ctx,
			"UPDATE logs SET cache_5m_input_tokens = cache_creation_input_tokens - cache_1h_input_tokens WHERE cache_1h_input_tokens > 0 AND cache_5m_input_tokens = cache_creation_input_tokens",
		); err != nil {
			return fmt.Errorf("repair cache_5m data: %w", err)
		}
		if err := recordMigration(ctx, db, cache5mBackfillMarker, DialectPostgres); err != nil {
			return fmt.Errorf("record cache_5m migration marker: %w", err)
		}
	}
	const backfillMarker = "minute_bucket_backfill_done"
	if !hasMigration(ctx, db, backfillMarker, DialectPostgres) {
		if _, err := db.ExecContext(ctx, "UPDATE logs SET minute_bucket = (time / 60000) WHERE minute_bucket = 0 AND time > 0"); err != nil {
			return fmt.Errorf("backfill minute_bucket: %w", err)
		}
		if err := recordMigration(ctx, db, backfillMarker, DialectPostgres); err != nil {
			return fmt.Errorf("record migration marker: %w", err)
		}
	}
	return nil
}

// ensureLogsColumnsSQLite SQLite增量迁移logs表新字段
func ensureLogsColumnsSQLite(ctx context.Context, db *sql.DB) error {
	// 第一步：添加基础字段（幂等操作）
	if err := ensureSQLiteColumns(ctx, db, "logs", []sqliteColumnDef{
		{name: "minute_bucket", definition: "INTEGER NOT NULL DEFAULT 0"}, // time/60000，用于RPM类聚合
		{name: "auth_token_id", definition: "INTEGER NOT NULL DEFAULT 0"},
		{name: "client_ip", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "cache_5m_input_tokens", definition: "INTEGER NOT NULL DEFAULT 0"},
		{name: "cache_1h_input_tokens", definition: "INTEGER NOT NULL DEFAULT 0"},
		{name: "actual_model", definition: "TEXT NOT NULL DEFAULT ''"},   // 实际发给上游的模型
		{name: "response_model", definition: "TEXT NOT NULL DEFAULT ''"}, // 上游成功响应声明的模型
		{name: "log_source", definition: "TEXT NOT NULL DEFAULT 'proxy'"},
		{name: "api_key_hash", definition: "TEXT NOT NULL DEFAULT ''"}, // API Key SHA256（用于精确定位 key_index）
		{name: "base_url", definition: "TEXT NOT NULL DEFAULT ''"},     // 请求使用的上游URL（多URL场景）
		{name: "service_tier", definition: "TEXT NOT NULL DEFAULT ''"}, // OpenAI service_tier: priority/flex
		{name: "thinking_effort", definition: "TEXT NOT NULL DEFAULT ''"},
		{name: "reasoning_tokens", definition: "INTEGER NOT NULL DEFAULT 0"},
	}); err != nil {
		return err
	}

	// 第二步：迁移历史数据，将cache_creation_input_tokens复制到cache_5m_input_tokens（一次性）
	const cache5mBackfillMarker = "cache_5m_backfill_done"
	if !hasMigration(ctx, db, cache5mBackfillMarker, DialectSQLite) {
		_, err := db.ExecContext(ctx,
			"UPDATE logs SET cache_5m_input_tokens = cache_creation_input_tokens WHERE cache_5m_input_tokens = 0 AND cache_1h_input_tokens = 0 AND cache_creation_input_tokens > 0",
		)
		if err != nil {
			return fmt.Errorf("migrate cache_5m data: %w", err)
		}
		// 修复已损坏的数据：之前的迁移对1h缓存行错误地设置了cache_5m
		_, err = db.ExecContext(ctx,
			"UPDATE logs SET cache_5m_input_tokens = cache_creation_input_tokens - cache_1h_input_tokens WHERE cache_1h_input_tokens > 0 AND cache_5m_input_tokens = cache_creation_input_tokens",
		)
		if err != nil {
			return fmt.Errorf("repair cache_5m data: %w", err)
		}
		if err := recordMigration(ctx, db, cache5mBackfillMarker, DialectSQLite); err != nil {
			return fmt.Errorf("record cache_5m migration marker: %w", err)
		}
	}

	// 第三步：回填 minute_bucket（基于标记机制，支持崩溃恢复）
	const backfillMarker = "minute_bucket_backfill_done"
	if !hasMigration(ctx, db, backfillMarker, DialectSQLite) {
		log.Println("[migrate] 正在为 SQLite 回填 minute_bucket...")
		if err := backfillLogsMinuteBucketSQLite(ctx, db, 5_000); err != nil {
			return fmt.Errorf("backfill minute_bucket: %w", err)
		}
		if err := recordMigration(ctx, db, backfillMarker, DialectSQLite); err != nil {
			return fmt.Errorf("record migration marker: %w", err)
		}
		log.Println("[migrate] minute_bucket 回填完成")
	}

	return nil
}

// ensureLogsAuthTokenIDMySQL 确保logs表有auth_token_id字段(MySQL增量迁移,2025-12新增)
func ensureLogsAuthTokenIDMySQL(ctx context.Context, db *sql.DB) error {
	return ensureMySQLColumns(ctx, db, "logs", []mysqlColumnDef{
		{name: "auth_token_id", definition: "BIGINT NOT NULL DEFAULT 0 COMMENT '客户端使用的API令牌ID(新增2025-12)'"},
	})
}

// ensureLogsClientIPMySQL 确保logs表有client_ip字段(MySQL增量迁移,2025-12新增)
func ensureLogsClientIPMySQL(ctx context.Context, db *sql.DB) error {
	return ensureMySQLColumns(ctx, db, "logs", []mysqlColumnDef{
		{name: "client_ip", definition: "VARCHAR(45) NOT NULL DEFAULT '' COMMENT '客户端IP地址(新增2025-12)'"},
	})
}

func ensureLogsAPIKeyHashMySQL(ctx context.Context, db *sql.DB) error {
	return ensureMySQLColumns(ctx, db, "logs", []mysqlColumnDef{
		{name: "api_key_hash", definition: "VARCHAR(64) NOT NULL DEFAULT '' COMMENT 'API Key SHA256(新增2026-02)'"},
	})
}

func ensureLogsBaseURLMySQL(ctx context.Context, db *sql.DB) error {
	return ensureMySQLColumns(ctx, db, "logs", []mysqlColumnDef{
		{name: "base_url", definition: "VARCHAR(500) NOT NULL DEFAULT '' COMMENT '请求使用的上游URL(新增2026-03)'"},
	})
}

func ensureLogsServiceTierMySQL(ctx context.Context, db *sql.DB) error {
	return ensureMySQLColumns(ctx, db, "logs", []mysqlColumnDef{
		{name: "service_tier", definition: "VARCHAR(20) NOT NULL DEFAULT '' COMMENT 'OpenAI service_tier: priority/flex(新增2026-03)'"},
	})
}

func ensureLogsLogSourceMySQL(ctx context.Context, db *sql.DB) error {
	return ensureMySQLColumns(ctx, db, "logs", []mysqlColumnDef{{name: "log_source", definition: "VARCHAR(32) NOT NULL DEFAULT 'proxy'"}})
}

// ensureLogsCacheFieldsMySQL 确保logs表有缓存细分字段(MySQL增量迁移,2025-12新增)
func ensureLogsCacheFieldsMySQL(ctx context.Context, db *sql.DB) error {
	// 历史数据回填判断：5m 字段是否已存在决定是否需要回填
	var hasCache5m int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='logs' AND COLUMN_NAME='cache_5m_input_tokens'",
	).Scan(&hasCache5m); err != nil {
		return fmt.Errorf("check cache_5m_input_tokens existence: %w", err)
	}
	if hasCache5m > 0 {
		return nil
	}

	if err := ensureMySQLColumns(ctx, db, "logs", []mysqlColumnDef{
		{name: "cache_5m_input_tokens", definition: "INT NOT NULL DEFAULT 0 COMMENT '5分钟缓存写入Token数(新增2025-12)'"},
		{name: "cache_1h_input_tokens", definition: "INT NOT NULL DEFAULT 0 COMMENT '1小时缓存写入Token数(新增2025-12)'"},
	}); err != nil {
		return err
	}

	// 迁移历史数据，将cache_creation_input_tokens复制到cache_5m_input_tokens
	if _, err := db.ExecContext(ctx,
		"UPDATE logs SET cache_5m_input_tokens = cache_creation_input_tokens WHERE cache_5m_input_tokens = 0 AND cache_creation_input_tokens > 0",
	); err != nil {
		return fmt.Errorf("migrate cache_5m data: %w", err)
	}

	return nil
}

func ensureLogsMinuteBucketMySQL(ctx context.Context, db *sql.DB) error {
	// 第一步：添加列（幂等操作）
	if err := ensureMySQLColumns(ctx, db, "logs", []mysqlColumnDef{
		{name: "minute_bucket", definition: "BIGINT NOT NULL DEFAULT 0 COMMENT 'time/60000，用于RPM类聚合(新增2026-01)'"},
	}); err != nil {
		return err
	}

	// 第二步：回填历史数据（基于标记机制，支持崩溃恢复）
	const backfillMarker = "minute_bucket_backfill_done"
	if !hasMigration(ctx, db, backfillMarker, DialectMySQL) {
		log.Println("[migrate] 正在为 MySQL 回填 minute_bucket...")
		if err := backfillLogsMinuteBucketMySQL(ctx, db, 10_000); err != nil {
			return err
		}
		if err := recordMigration(ctx, db, backfillMarker, DialectMySQL); err != nil {
			return fmt.Errorf("record migration marker: %w", err)
		}
		log.Println("[migrate] minute_bucket 回填完成")
	}
	return nil
}

// ensureLogsActualModelMySQL 确保logs表有actual_model字段(MySQL增量迁移)
func ensureLogsActualModelMySQL(ctx context.Context, db *sql.DB) error {
	return ensureMySQLColumns(ctx, db, "logs", []mysqlColumnDef{
		{name: "actual_model", definition: "VARCHAR(191) NOT NULL DEFAULT '' COMMENT '实际发给上游的模型(空表示未重定向)'"},
	})
}

func ensureLogsResponseModelMySQL(ctx context.Context, db *sql.DB) error {
	return ensureMySQLColumns(ctx, db, "logs", []mysqlColumnDef{
		{name: "response_model", definition: "VARCHAR(191) NOT NULL DEFAULT '' COMMENT '上游成功响应声明的模型'"},
	})
}

func ensureLogsThinkingEffortMySQL(ctx context.Context, db *sql.DB) error {
	return ensureMySQLColumns(ctx, db, "logs", []mysqlColumnDef{
		{name: "thinking_effort", definition: "VARCHAR(32) NOT NULL DEFAULT '' COMMENT '请求或上游返回的思考等级'"},
		{name: "reasoning_tokens", definition: "INT NOT NULL DEFAULT 0 COMMENT '思考/推理Token数'"},
	})
}

// ensureLogsCostMultiplier 确保logs表有cost_multiplier字段（2026-04新增，写日志时快照渠道倍率）
func ensureLogsCostMultiplier(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "logs", "cost_multiplier",
		"DOUBLE NOT NULL DEFAULT 1",
		"REAL NOT NULL DEFAULT 1")
}

// ensureLogsUpstreamWebsocket ensures logs record the transport actually used for the upstream request.
func ensureLogsUpstreamWebsocket(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "logs", "upstream_websocket",
		"TINYINT NOT NULL DEFAULT 0",
		"INTEGER NOT NULL DEFAULT 0")
}

// ensureLogsClientProtocol ensures protocol statistics use the immutable client request protocol.
func ensureLogsClientProtocol(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "logs", "client_protocol",
		"VARCHAR(32) NOT NULL DEFAULT ''",
		"TEXT NOT NULL DEFAULT ''")
}

func ensureLogsUpstreamProtocol(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "logs", "upstream_protocol",
		"VARCHAR(32) NOT NULL DEFAULT ''",
		"TEXT NOT NULL DEFAULT ''")
}

// ensureAuthTokensCacheFields 确保auth_tokens表有缓存token字段(2025-12新增,支持MySQL和SQLite)
func ensureAuthTokensCacheFields(ctx context.Context, db *sql.DB, dialect Dialect) error {
	switch dialect {
	case DialectMySQL:
		return ensureAuthTokensCacheFieldsMySQL(ctx, db)
	case DialectPostgres:
		return ensurePostgresColumns(ctx, db, "auth_tokens", []mysqlColumnDef{
			{name: "cache_read_tokens_total", definition: "BIGINT NOT NULL DEFAULT 0"},
			{name: "cache_creation_tokens_total", definition: "BIGINT NOT NULL DEFAULT 0"},
		})
	default:
		return ensureAuthTokensCacheFieldsSQLite(ctx, db)
	}
}

// ensureAuthTokensCacheFieldsSQLite SQLite增量迁移auth_tokens缓存字段
func ensureAuthTokensCacheFieldsSQLite(ctx context.Context, db *sql.DB) error {
	return ensureSQLiteColumns(ctx, db, "auth_tokens", []sqliteColumnDef{
		{name: "cache_read_tokens_total", definition: "INTEGER NOT NULL DEFAULT 0"},
		{name: "cache_creation_tokens_total", definition: "INTEGER NOT NULL DEFAULT 0"},
	})
}

// ensureAuthTokensCacheFieldsMySQL MySQL增量迁移auth_tokens缓存字段
func ensureAuthTokensCacheFieldsMySQL(ctx context.Context, db *sql.DB) error {
	return ensureMySQLColumns(ctx, db, "auth_tokens", []mysqlColumnDef{
		{name: "cache_read_tokens_total", definition: "BIGINT NOT NULL DEFAULT 0 COMMENT '累计缓存读Token数'"},
		{name: "cache_creation_tokens_total", definition: "BIGINT NOT NULL DEFAULT 0 COMMENT '累计缓存写Token数'"},
	})
}

// ensureAuthTokensAllowedModels 确保auth_tokens表有allowed_models字段
func ensureAuthTokensAllowedModels(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureAuthTokenRestrictionColumn(ctx, db, dialect, "allowed_models")
}

// ensureAuthTokensAllowedChannelIDs 确保auth_tokens表有allowed_channel_ids字段
func ensureAuthTokensAllowedChannelIDs(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureAuthTokenRestrictionColumn(ctx, db, dialect, "allowed_channel_ids")
}

func ensureAuthTokenRestrictionColumn(ctx context.Context, db *sql.DB, dialect Dialect, column string) error {
	if dialect != DialectPostgres {
		return ensureColumn(ctx, db, dialect, "auth_tokens", column,
			"VARCHAR(2000) NOT NULL DEFAULT ''",
			"TEXT NOT NULL DEFAULT ''")
	}

	if err := ensurePostgresColumns(ctx, db, "auth_tokens", []mysqlColumnDef{{
		name:       column,
		definition: "TEXT NOT NULL DEFAULT ''",
	}}); err != nil {
		return err
	}

	var dataType string
	if err := db.QueryRowContext(ctx, `
		SELECT data_type
		FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'auth_tokens' AND column_name = $1
	`, column).Scan(&dataType); err != nil {
		return fmt.Errorf("inspect auth_tokens.%s type: %w", column, err)
	}
	if dataType == "text" {
		return nil
	}
	if dataType != "character varying" {
		return fmt.Errorf("auth_tokens.%s has unsupported type %q", column, dataType)
	}

	// column 只来自上面两个固定调用点，不接受外部输入。
	if _, err := db.ExecContext(ctx, fmt.Sprintf(
		"ALTER TABLE auth_tokens ALTER COLUMN %s TYPE TEXT", column,
	)); err != nil {
		return fmt.Errorf("migrate auth_tokens.%s to TEXT: %w", column, err)
	}
	log.Printf("[MIGRATE] 已将 auth_tokens.%s 扩展为 TEXT (postgres)", column)
	return nil
}

// ensureAuthTokensChannelRestrictionMode 确保auth_tokens表有channel_restriction_mode字段
func ensureAuthTokensChannelRestrictionMode(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "auth_tokens", "channel_restriction_mode",
		"VARCHAR(16) NOT NULL DEFAULT 'allow'",
		"TEXT NOT NULL DEFAULT 'allow'")
}

/**
 * @brief 为旧库补齐模型限制模式，保留现有令牌的白名单语义。
 * @param ctx 迁移上下文。
 * @param db 待迁移的数据库。
 * @param dialect 数据库方言。
 * @return 检查或添加列失败时返回错误。
 */
func ensureAuthTokensModelRestrictionMode(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "auth_tokens", "model_restriction_mode",
		"VARCHAR(10) NOT NULL DEFAULT 'allow'",
		"TEXT NOT NULL DEFAULT 'allow'")
}

// ensureAuthTokensCostLimit 确保auth_tokens表有费用限额字段（2026-01新增）
func ensureAuthTokensCostLimit(ctx context.Context, db *sql.DB, dialect Dialect) error {
	switch dialect {
	case DialectMySQL:
		return ensureMySQLColumns(ctx, db, "auth_tokens", []mysqlColumnDef{
			{name: "cost_used_microusd", definition: "BIGINT NOT NULL DEFAULT 0"},
			{name: "cost_limit_microusd", definition: "BIGINT NOT NULL DEFAULT 0"},
		})
	case DialectPostgres:
		return ensurePostgresColumns(ctx, db, "auth_tokens", []mysqlColumnDef{
			{name: "cost_used_microusd", definition: "BIGINT NOT NULL DEFAULT 0"},
			{name: "cost_limit_microusd", definition: "BIGINT NOT NULL DEFAULT 0"},
		})
	default:
		return ensureSQLiteColumns(ctx, db, "auth_tokens", []sqliteColumnDef{
			{name: "cost_used_microusd", definition: "INTEGER NOT NULL DEFAULT 0"},
			{name: "cost_limit_microusd", definition: "INTEGER NOT NULL DEFAULT 0"},
		})
	}
}

// ensureAuthTokensPeriodCostLimits 确保auth_tokens表有日/月限额字段（2026-08新增）
func ensureAuthTokensPeriodCostLimits(ctx context.Context, db *sql.DB, dialect Dialect) error {
	switch dialect {
	case DialectMySQL:
		return ensureMySQLColumns(ctx, db, "auth_tokens", []mysqlColumnDef{
			{name: "cost_daily_used_microusd", definition: "BIGINT NOT NULL DEFAULT 0"},
			{name: "cost_daily_limit_microusd", definition: "BIGINT NOT NULL DEFAULT 0"},
			{name: "cost_daily_period_start", definition: "BIGINT NOT NULL DEFAULT 0"},
			{name: "cost_monthly_used_microusd", definition: "BIGINT NOT NULL DEFAULT 0"},
			{name: "cost_monthly_limit_microusd", definition: "BIGINT NOT NULL DEFAULT 0"},
			{name: "cost_monthly_period_start", definition: "BIGINT NOT NULL DEFAULT 0"},
		})
	case DialectPostgres:
		return ensurePostgresColumns(ctx, db, "auth_tokens", []mysqlColumnDef{
			{name: "cost_daily_used_microusd", definition: "BIGINT NOT NULL DEFAULT 0"},
			{name: "cost_daily_limit_microusd", definition: "BIGINT NOT NULL DEFAULT 0"},
			{name: "cost_daily_period_start", definition: "BIGINT NOT NULL DEFAULT 0"},
			{name: "cost_monthly_used_microusd", definition: "BIGINT NOT NULL DEFAULT 0"},
			{name: "cost_monthly_limit_microusd", definition: "BIGINT NOT NULL DEFAULT 0"},
			{name: "cost_monthly_period_start", definition: "BIGINT NOT NULL DEFAULT 0"},
		})
	default:
		return ensureSQLiteColumns(ctx, db, "auth_tokens", []sqliteColumnDef{
			{name: "cost_daily_used_microusd", definition: "INTEGER NOT NULL DEFAULT 0"},
			{name: "cost_daily_limit_microusd", definition: "INTEGER NOT NULL DEFAULT 0"},
			{name: "cost_daily_period_start", definition: "INTEGER NOT NULL DEFAULT 0"},
			{name: "cost_monthly_used_microusd", definition: "INTEGER NOT NULL DEFAULT 0"},
			{name: "cost_monthly_limit_microusd", definition: "INTEGER NOT NULL DEFAULT 0"},
			{name: "cost_monthly_period_start", definition: "INTEGER NOT NULL DEFAULT 0"},
		})
	}
}

// ensureAuthTokensMaxConcurrency 确保auth_tokens表有令牌并发限制字段（2026-04新增）
func ensureAuthTokensMaxConcurrency(ctx context.Context, db *sql.DB, dialect Dialect) error {
	switch dialect {
	case DialectMySQL:
		return ensureMySQLColumns(ctx, db, "auth_tokens", []mysqlColumnDef{
			{name: "max_concurrency", definition: "INT NOT NULL DEFAULT 0"},
		})
	case DialectPostgres:
		return ensurePostgresColumns(ctx, db, "auth_tokens", []mysqlColumnDef{
			{name: "max_concurrency", definition: "INT NOT NULL DEFAULT 0"},
		})
	default:
		return ensureSQLiteColumns(ctx, db, "auth_tokens", []sqliteColumnDef{
			{name: "max_concurrency", definition: "INTEGER NOT NULL DEFAULT 0"},
		})
	}
}

// ensureAuthTokensPerformanceStats 添加成功请求平均耗时（2026-10 起替代 non_stream_* 字段）与输出速度累计字段。
// 新字段从零开始累计，不回填：logs 表无 auth_token_id 前导索引，按令牌回填会在启动时扫描全表。
func ensureAuthTokensPerformanceStats(ctx context.Context, db *sql.DB, dialect Dialect) error {
	switch dialect {
	case DialectMySQL:
		return ensureMySQLColumns(ctx, db, "auth_tokens", []mysqlColumnDef{
			{name: "avg_duration", definition: "DOUBLE NOT NULL DEFAULT 0.0"},
			{name: "duration_count", definition: "INT NOT NULL DEFAULT 0"},
			{name: "speed_output_tokens", definition: "BIGINT NOT NULL DEFAULT 0"},
			{name: "speed_duration", definition: "DOUBLE NOT NULL DEFAULT 0.0"},
		})
	case DialectPostgres:
		return ensurePostgresColumns(ctx, db, "auth_tokens", []mysqlColumnDef{
			{name: "avg_duration", definition: "DOUBLE NOT NULL DEFAULT 0.0"},
			{name: "duration_count", definition: "INT NOT NULL DEFAULT 0"},
			{name: "speed_output_tokens", definition: "BIGINT NOT NULL DEFAULT 0"},
			{name: "speed_duration", definition: "DOUBLE NOT NULL DEFAULT 0.0"},
		})
	default:
		return ensureSQLiteColumns(ctx, db, "auth_tokens", []sqliteColumnDef{
			{name: "avg_duration", definition: "REAL NOT NULL DEFAULT 0.0"},
			{name: "duration_count", definition: "INTEGER NOT NULL DEFAULT 0"},
			{name: "speed_output_tokens", definition: "INTEGER NOT NULL DEFAULT 0"},
			{name: "speed_duration", definition: "REAL NOT NULL DEFAULT 0.0"},
		})
	}
}

// ensureAuthTokensRPMLimit adds the token rolling-minute limit.
func ensureAuthTokensRPMLimit(ctx context.Context, db *sql.DB, dialect Dialect) error {
	switch dialect {
	case DialectMySQL:
		return ensureMySQLColumns(ctx, db, "auth_tokens", []mysqlColumnDef{
			{name: "rpm_limit", definition: "INT NOT NULL DEFAULT 0"},
		})
	case DialectPostgres:
		return ensurePostgresColumns(ctx, db, "auth_tokens", []mysqlColumnDef{
			{name: "rpm_limit", definition: "INT NOT NULL DEFAULT 0"},
		})
	default:
		return ensureSQLiteColumns(ctx, db, "auth_tokens", []sqliteColumnDef{
			{name: "rpm_limit", definition: "INTEGER NOT NULL DEFAULT 0"},
		})
	}
}

// ensureChannelsDailyCostLimit 确保channels表有daily_cost_limit字段
func ensureChannelsDailyCostLimit(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channels", "daily_cost_limit",
		"DOUBLE NOT NULL DEFAULT 0",
		"REAL NOT NULL DEFAULT 0")
}

// ensureChannelsRPMLimit 确保channels表有rpm_limit字段（0=无限制）。
func ensureChannelsRPMLimit(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channels", "rpm_limit",
		"INT NOT NULL DEFAULT 0",
		"INTEGER NOT NULL DEFAULT 0")
}

// ensureChannelsMaxConcurrency 确保channels表有max_concurrency字段（0=无限制）。
func ensureChannelsMaxConcurrency(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channels", "max_concurrency",
		"INT NOT NULL DEFAULT 0",
		"INTEGER NOT NULL DEFAULT 0")
}

// ensureChannelsCostMultiplier 确保channels表有cost_multiplier字段（2026-04新增，渠道成本倍率）
func ensureChannelsCostMultiplier(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channels", "cost_multiplier",
		"DOUBLE NOT NULL DEFAULT 1",
		"REAL NOT NULL DEFAULT 1")
}

// ensureChannelsScheduledCheckEnabled 确保channels表有scheduled_check_enabled字段
func ensureChannelsScheduledCheckEnabled(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channels", "scheduled_check_enabled",
		"TINYINT NOT NULL DEFAULT 0",
		"INTEGER NOT NULL DEFAULT 0")
}

func ensureChannelsScheduledCheckSchedule(ctx context.Context, db *sql.DB, dialect Dialect) error {
	if err := ensureColumn(ctx, db, dialect, "channels", "scheduled_check_interval_minutes",
		"INT NOT NULL DEFAULT 300", "INTEGER NOT NULL DEFAULT 300"); err != nil {
		return err
	}
	return ensureColumn(ctx, db, dialect, "channels", "scheduled_check_start_time",
		"VARCHAR(5) NOT NULL DEFAULT '00:00'", "TEXT NOT NULL DEFAULT '00:00'")
}

func ensureChannelsScheduledCheckModel(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channels", "scheduled_check_model",
		"VARCHAR(191) NOT NULL DEFAULT ''",
		"TEXT NOT NULL DEFAULT ''")
}

/**
 * @brief 为旧渠道补齐默认关闭的连通性检测配置。
 * @param ctx 迁移上下文。
 * @param db 待迁移的数据库。
 * @param dialect 数据库方言。
 * @return 检查或添加任一列失败时返回错误。
 */
func ensureChannelsReachabilitySettings(ctx context.Context, db *sql.DB, dialect Dialect) error {
	if err := ensureColumn(ctx, db, dialect, "channels", "reachability_enabled",
		"TINYINT NOT NULL DEFAULT 0", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	return ensureColumn(ctx, db, dialect, "channels", "reachability_interval_minutes",
		"INT NOT NULL DEFAULT 15", "INTEGER NOT NULL DEFAULT 15")
}

func ensureChannelsCustomRequestRules(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channels", "custom_request_rules", "TEXT", "TEXT")
}

func ensureChannelsCooldownDetectionRules(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channels", "cooldown_detection_rules", "TEXT", "TEXT")
}

func ensureChannelsProxyURL(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channels", "proxy_url",
		"VARCHAR(255) NOT NULL DEFAULT ''",
		"TEXT NOT NULL DEFAULT ''")
}

func ensureChannelsAvailableTime(ctx context.Context, db *sql.DB, dialect Dialect) error {
	if err := ensureColumn(ctx, db, dialect, "channels", "available_time_start",
		"VARCHAR(5) NOT NULL DEFAULT ''", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	return ensureColumn(ctx, db, dialect, "channels", "available_time_end",
		"VARCHAR(5) NOT NULL DEFAULT ''", "TEXT NOT NULL DEFAULT ''")
}

func ensureChannelsRetryOtherKeysOnFailure(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channels", "retry_other_keys_on_failure",
		"TINYINT NOT NULL DEFAULT 0",
		"INTEGER NOT NULL DEFAULT 0")
}

func ensureChannelsSameChannelRetries(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channels", "same_channel_retries",
		"INT NOT NULL DEFAULT 0",
		"INTEGER NOT NULL DEFAULT 0")
}

func ensureChannelsWebsockets(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channels", "websockets",
		"TINYINT NOT NULL DEFAULT 0",
		"INTEGER NOT NULL DEFAULT 0")
}

func ensureChannelsOAuthQuotaPassthrough(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channels", "oauth_quota_passthrough",
		"TINYINT NOT NULL DEFAULT 0",
		"INTEGER NOT NULL DEFAULT 0")
}

func ensureChannelsProtocolTransformMode(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channels", "protocol_transform_mode",
		"VARCHAR(32) NOT NULL DEFAULT 'auto'",
		"TEXT NOT NULL DEFAULT 'auto'")
}

// ensureChannelsAuthType adds an authentication-specific discriminator. It is
// deliberately independent from the retained historical channel_type column.
func ensureChannelsAuthType(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channels", "auth_type",
		"VARCHAR(32) NOT NULL DEFAULT 'api_key'",
		"TEXT NOT NULL DEFAULT 'api_key'")
}

func ensureChannelsOAuthCredential(ctx context.Context, db *sql.DB, dialect Dialect) error {
	legacyExists, err := migrationColumnExists(ctx, db, dialect, "channels", "codex_credential")
	if err != nil {
		return err
	}
	oauthExists, err := migrationColumnExists(ctx, db, dialect, "channels", "oauth_credential")
	if err != nil {
		return err
	}
	if oauthExists {
		if legacyExists {
			return errors.New("channels contains both codex_credential and oauth_credential")
		}
		return nil
	}
	if !legacyExists {
		return ensureColumn(ctx, db, dialect, "channels", "oauth_credential", "TEXT", "TEXT")
	}

	statement := "ALTER TABLE channels RENAME COLUMN codex_credential TO oauth_credential"
	if dialect == DialectMySQL {
		statement = "ALTER TABLE channels CHANGE COLUMN codex_credential oauth_credential TEXT NULL"
	}
	if _, err := db.ExecContext(ctx, statement); err != nil {
		return fmt.Errorf("rename channels codex_credential to oauth_credential: %w", err)
	}
	return nil
}

func migrationColumnExists(ctx context.Context, db *sql.DB, dialect Dialect, table, column string) (bool, error) {
	switch dialect {
	case DialectMySQL:
		var count int
		err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=? AND COLUMN_NAME=?",
			table, column,
		).Scan(&count)
		return count > 0, err
	case DialectPostgres:
		var count int
		err := db.QueryRowContext(ctx,
			rebindIfPostgres(DialectPostgres, "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name=? AND column_name=?"),
			table, column,
		).Scan(&count)
		return count > 0, err
	default:
		columns, err := sqliteExistingColumns(ctx, db, table)
		if err != nil {
			return false, err
		}
		return columns[column], nil
	}
}

// migrateChannelsURLToText 将channels.url从VARCHAR(191)扩展为TEXT
// 支持多URL存储（换行分隔）
func migrateChannelsURLToText(ctx context.Context, db *sql.DB, dialect Dialect) error {
	if dialect != DialectMySQL {
		// SQLite: VARCHAR(191) 本质上就是 TEXT，无需变更
		return nil
	}

	// MySQL: 检查当前列类型
	var dataType string
	err := db.QueryRowContext(ctx,
		"SELECT DATA_TYPE FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='channels' AND COLUMN_NAME='url'",
	).Scan(&dataType)
	if err != nil {
		return fmt.Errorf("check url column type: %w", err)
	}

	if strings.EqualFold(dataType, "text") {
		return nil // 已经是 TEXT
	}

	if _, err := db.ExecContext(ctx,
		"ALTER TABLE channels MODIFY COLUMN url TEXT NOT NULL"); err != nil {
		return fmt.Errorf("modify url column to TEXT: %w", err)
	}
	log.Printf("[MIGRATE] 已修改 channels.url: VARCHAR → TEXT")
	return nil
}

// ensureAPIKeysAPIKeyLength 修复 api_keys.api_key 列定义漂移（MySQL）
func ensureAPIKeysAPIKeyLength(ctx context.Context, db *sql.DB, dialect Dialect) error {
	if dialect != DialectMySQL {
		return nil
	}

	var (
		dataType   string
		charMaxLen sql.NullInt64
		isNullable string
	)
	err := db.QueryRowContext(ctx, `
		SELECT DATA_TYPE, CHARACTER_MAXIMUM_LENGTH, IS_NULLABLE
		FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='api_keys' AND COLUMN_NAME='api_key'
	`).Scan(&dataType, &charMaxLen, &isNullable)
	if err != nil {
		return fmt.Errorf("query api_keys.api_key column info: %w", err)
	}

	const targetLen = 255

	needModify := !strings.EqualFold(dataType, "varchar") ||
		!charMaxLen.Valid ||
		charMaxLen.Int64 < targetLen ||
		!strings.EqualFold(isNullable, "NO")
	if !needModify {
		return nil
	}

	if _, err := db.ExecContext(ctx, "ALTER TABLE api_keys MODIFY COLUMN api_key VARCHAR(255) NOT NULL"); err != nil {
		return fmt.Errorf("modify api_keys.api_key column: %w", err)
	}

	currentLen := int64(0)
	if charMaxLen.Valid {
		currentLen = charMaxLen.Int64
	}
	log.Printf(
		"[MIGRATE] Modified api_keys.api_key column: type=%s len=%d nullable=%s -> VARCHAR(255) NOT NULL",
		dataType,
		currentLen,
		isNullable,
	)

	return nil
}

// ensureChannelModelsRedirectField 确保channel_models表有redirect_model字段
func ensureChannelModelsRedirectField(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channel_models", "redirect_model",
		"VARCHAR(191) NOT NULL DEFAULT '' COMMENT '重定向目标模型(空表示不重定向)'",
		"TEXT NOT NULL DEFAULT ''")
}

func ensureChannelModelsDisabled(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channel_models", "disabled",
		"TINYINT NOT NULL DEFAULT 0",
		"INTEGER NOT NULL DEFAULT 0")
}

func ensureChannelModelsPricing(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channel_models", "pricing", "TEXT", "TEXT")
}

func ensureChannelModelsVariants(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "channel_models", "model_variants", "TEXT", "TEXT")
}

func ensureAPIKeysDisabled(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "api_keys", "disabled",
		"TINYINT NOT NULL DEFAULT 0",
		"INTEGER NOT NULL DEFAULT 0")
}

func ensureAPIKeysNote(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "api_keys", "note",
		"VARCHAR(512) NOT NULL DEFAULT ''",
		"TEXT NOT NULL DEFAULT ''")
}

func ensureAPIKeysAllowedModels(ctx context.Context, db *sql.DB, dialect Dialect) error {
	if err := ensureColumn(ctx, db, dialect, "api_keys", "allowed_models",
		"VARCHAR(8000) NOT NULL DEFAULT ''",
		"TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	// 历史列是 VARCHAR(2000)，放大到 VARCHAR(8000)。
	return widenAPIKeysAllowedModels(ctx, db, dialect)
}

func widenAPIKeysAllowedModels(ctx context.Context, db *sql.DB, dialect Dialect) error {
	switch dialect {
	case DialectMySQL:
		var charMaxLen sql.NullInt64
		err := db.QueryRowContext(ctx, `
			SELECT CHARACTER_MAXIMUM_LENGTH
			FROM INFORMATION_SCHEMA.COLUMNS
			WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='api_keys' AND COLUMN_NAME='allowed_models'
		`).Scan(&charMaxLen)
		if err != nil {
			return fmt.Errorf("query api_keys.allowed_models column info: %w", err)
		}
		if charMaxLen.Valid && charMaxLen.Int64 >= 8000 {
			return nil
		}
		if _, err := db.ExecContext(ctx,
			"ALTER TABLE api_keys MODIFY COLUMN allowed_models VARCHAR(8000) NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("widen allowed_models column: %w", err)
		}
		log.Printf("[MIGRATE] 已修改 api_keys.allowed_models: VARCHAR(%d) → VARCHAR(8000)", charMaxLen.Int64)
	case DialectPostgres:
		var charMaxLen sql.NullInt64
		err := db.QueryRowContext(ctx, `
			SELECT character_maximum_length
			FROM information_schema.columns
			WHERE table_name='api_keys' AND column_name='allowed_models'
		`).Scan(&charMaxLen)
		if err != nil {
			return fmt.Errorf("query api_keys.allowed_models column info: %w", err)
		}
		if !charMaxLen.Valid || charMaxLen.Int64 >= 8000 {
			return nil // TEXT (null length) 或已足够大
		}
		if _, err := db.ExecContext(ctx,
			"ALTER TABLE api_keys ALTER COLUMN allowed_models TYPE VARCHAR(8000)"); err != nil {
			return fmt.Errorf("widen allowed_models column: %w", err)
		}
		log.Printf("[MIGRATE] 已修改 api_keys.allowed_models: VARCHAR(%d) → VARCHAR(8000)", charMaxLen.Int64)
	}
	return nil
}

func ensureAPIKeysModelScopeEmpty(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "api_keys", "model_scope_empty",
		"TINYINT NOT NULL DEFAULT 0",
		"INTEGER NOT NULL DEFAULT 0")
}

func ensureAPIKeysModelScopeAuto(ctx context.Context, db *sql.DB, dialect Dialect) error {
	// Historical scopes may come from discovery or manual normalization.
	// Without provenance, preserve them until a probe is explicitly applied.
	return ensureColumn(ctx, db, dialect, "api_keys", "model_scope_auto",
		"TINYINT NOT NULL DEFAULT 0",
		"INTEGER NOT NULL DEFAULT 0")
}

func deleteWildcardChannelModels(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `DELETE FROM channel_models WHERE model = '*'`); err != nil {
		return fmt.Errorf("delete wildcard channel models: %w", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE channels SET scheduled_check_model = '' WHERE scheduled_check_model = '*'`); err != nil {
		return fmt.Errorf("clear wildcard scheduled_check_model: %w", err)
	}
	return nil
}

func ensureAPIKeysDetectedModels(ctx context.Context, db *sql.DB, dialect Dialect) error {
	// TEXT 不占满 65535 的行长上限。MySQL 的 TEXT 不能带字面默认值，读取时 COALESCE。
	if err := ensureColumn(ctx, db, dialect, "api_keys", "detected_models",
		"TEXT",
		"TEXT"); err != nil {
		return err
	}
	if dialect != DialectMySQL {
		return nil
	}
	var dataType string
	err := db.QueryRowContext(ctx, `
		SELECT DATA_TYPE FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='api_keys' AND COLUMN_NAME='detected_models'
	`).Scan(&dataType)
	if err != nil {
		return fmt.Errorf("query api_keys.detected_models column info: %w", err)
	}
	if strings.EqualFold(dataType, "text") {
		return nil
	}
	if _, err := db.ExecContext(ctx, "ALTER TABLE api_keys MODIFY COLUMN detected_models TEXT"); err != nil {
		return fmt.Errorf("convert detected_models to TEXT: %w", err)
	}
	return nil
}

// ensureAPIKeysCostMultiplier 确保api_keys表有cost_multiplier字段（Key级成本倍率，api_key渠道的权威存储）
func ensureAPIKeysCostMultiplier(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "api_keys", "cost_multiplier",
		"DOUBLE NOT NULL DEFAULT 1",
		"REAL NOT NULL DEFAULT 1")
}

// ensureAuthTokensEffectiveCost 确保auth_tokens表有effective_cost_usd字段（2026-07新增）
func ensureAuthTokensEffectiveCost(ctx context.Context, db *sql.DB, dialect Dialect) error {
	if err := ensureColumn(ctx, db, dialect, "auth_tokens", "effective_cost_usd",
		"DOUBLE NOT NULL DEFAULT 0.0",
		"REAL NOT NULL DEFAULT 0.0"); err != nil {
		return err
	}

	// 从 logs 回填历史数据（一次性）
	const marker = "auth_tokens_effective_cost_backfill"
	if hasMigration(ctx, db, marker, dialect) {
		return nil
	}

	// 用 logs 表的 SUM(cost * cost_multiplier) 回填，按 token 聚合
	// 防御性检查：logs 表可能尚未创建（迁移顺序依赖）
	hasLogs := false
	switch dialect {
	case DialectMySQL:
		var count int
		if err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='logs'",
		).Scan(&count); err == nil && count > 0 {
			hasLogs = true
		}
	case DialectPostgres:
		var count int
		if err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=current_schema() AND table_name='logs'",
		).Scan(&count); err == nil && count > 0 {
			hasLogs = true
		}
	default:
		var name string
		if err := db.QueryRowContext(ctx,
			"SELECT name FROM sqlite_master WHERE type='table' AND name='logs'",
		).Scan(&name); err == nil {
			hasLogs = true
		}
	}

	if hasLogs {
		_, err := db.ExecContext(ctx, `
			UPDATE auth_tokens SET effective_cost_usd = COALESCE((
				SELECT SUM(COALESCE(l.cost, 0.0) * COALESCE(l.cost_multiplier, 1))
				FROM logs l
				WHERE l.auth_token_id = auth_tokens.id
				  AND l.status_code >= 200 AND l.status_code < 300
			), 0.0)
		`)
		if err != nil {
			return fmt.Errorf("backfill effective_cost_usd: %w", err)
		}
	}

	return recordMigration(ctx, db, marker, dialect)
}

func ensureAPIKeysPriority(ctx context.Context, db *sql.DB, dialect Dialect) error {
	return ensureColumn(ctx, db, dialect, "api_keys", "priority",
		"INT NOT NULL DEFAULT 0", "INTEGER NOT NULL DEFAULT 0")
}

/**
 * @brief 为渠道或 API Key 表补充分流权重列
 * @param ctx 迁移上下文
 * @param db 目标数据库
 * @param dialect 数据库方言
 * @param table channels 或 api_keys
 * @return 补列失败时返回错误
 * @details 存量行为 0，即自动权重，保持升级前的分流结果。
 */
func ensureWeightColumn(ctx context.Context, db *sql.DB, dialect Dialect, table string) error {
	return ensureColumn(ctx, db, dialect, table, "weight",
		"INT NOT NULL DEFAULT 0", "INTEGER NOT NULL DEFAULT 0")
}
