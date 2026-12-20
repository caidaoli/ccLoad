package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"ccLoad/internal/model"
)

// logsClientProtocolBackfillCase 按模型名把历史日志分类到四种客户端协议。
const logsClientProtocolBackfillCase = `CASE
		WHEN LOWER(TRIM(model)) LIKE 'gpt-5%'
			OR LOWER(TRIM(model)) LIKE '%/gpt-5%'
			OR LOWER(TRIM(model)) LIKE 'codex-%'
			OR LOWER(TRIM(model)) LIKE '%/codex-%'
			THEN 'codex'
		WHEN LOWER(TRIM(model)) LIKE 'claude-%'
			OR LOWER(TRIM(model)) LIKE '%/claude-%'
			OR LOWER(TRIM(model)) LIKE 'opus-%'
			OR LOWER(TRIM(model)) LIKE '%/opus-%'
			OR LOWER(TRIM(model)) LIKE 'sonnet-%'
			OR LOWER(TRIM(model)) LIKE '%/sonnet-%'
			OR LOWER(TRIM(model)) LIKE 'haiku-%'
			OR LOWER(TRIM(model)) LIKE '%/haiku-%'
			THEN 'anthropic'
		WHEN LOWER(TRIM(model)) LIKE 'gemini-%'
			OR LOWER(TRIM(model)) LIKE '%/gemini-%'
			THEN 'gemini'
		ELSE 'openai'
	END`

// backfillLogsClientProtocol 按模型名推断历史日志的 client_protocol。
//
// 模型名推断是 best-effort 启发式：client_protocol 的语义是客户端入口协议，与模型名
// 没有必然对应（经 OpenAI 兼容端点调用 Claude 模型的历史日志会被误标为 anthropic）。
// 历史数据仅用于统计展示，新日志由代理链路准确写入，误差可接受。
//
// 幂等标记在全部步骤完成后写入：中途失败重跑时从剩余未回填行继续。
func backfillLogsClientProtocol(ctx context.Context, db *sql.DB, dialect Dialect) error {
	if hasMigration(ctx, db, clientProtocolBackfillMigrationVersion, dialect) {
		return nil
	}

	if err := backfillLogsClientProtocolBatches(ctx, db, dialect, 0); err != nil {
		return err
	}

	return recordMigration(ctx, db, clientProtocolBackfillMigrationVersion, dialect)
}

// backfillLogsClientProtocolBatches 分批更新 logs.client_protocol，每批独立提交，
// 避免单事务全表 UPDATE 在 SQLite 长持写锁、在 MySQL/PG 膨胀 undo/dead tuple。
func backfillLogsClientProtocolBatches(ctx context.Context, db *sql.DB, dialect Dialect, batchSize int) error {
	var query string
	switch dialect {
	case DialectMySQL:
		if batchSize <= 0 {
			batchSize = 10_000
		}
		query = "UPDATE logs SET client_protocol = " + logsClientProtocolBackfillCase +
			" WHERE log_source = 'proxy' AND client_protocol = '' LIMIT ?"
	default:
		// SQLite/PostgreSQL 的 UPDATE 不支持 LIMIT，用子查询圈定批次
		if batchSize <= 0 {
			batchSize = 5_000
		}
		query = "UPDATE logs SET client_protocol = " + logsClientProtocolBackfillCase +
			" WHERE id IN (SELECT id FROM logs WHERE log_source = 'proxy' AND client_protocol = '' LIMIT ?)"
	}
	query = rebindIfPostgres(dialect, query)

	for {
		res, err := db.ExecContext(ctx, query, batchSize)
		if err != nil {
			return fmt.Errorf("classify historical proxy logs: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return nil
		}
	}
}

func migrateChannelURLsToStructuredJSON(ctx context.Context, db *sql.DB, dialect Dialect) error {
	if hasMigration(ctx, db, structuredChannelURLsMigrationVersion, dialect) {
		return nil
	}

	rows, err := db.QueryContext(ctx, "SELECT id, url FROM channels ORDER BY id")
	if err != nil {
		return fmt.Errorf("query channel URLs: %w", err)
	}
	type candidate struct {
		id      int64
		encoded string
	}
	candidates := make([]candidate, 0)
	for rows.Next() {
		var channelID int64
		var raw string
		if err := rows.Scan(&channelID, &raw); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan channel URL: %w", err)
		}

		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			_ = rows.Close()
			return fmt.Errorf("channel %d has empty URL configuration", channelID)
		}

		var urls model.ChannelURLs
		jsonErr := json.Unmarshal([]byte(trimmed), &urls)
		if jsonErr != nil {
			if strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{") {
				_ = rows.Close()
				return fmt.Errorf("channel %d has invalid structured URL JSON: %w", channelID, jsonErr)
			}
			for line := range strings.SplitSeq(raw, "\n") {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}
				exact := model.HasExactUpstreamURLMarker(line)
				urls = append(urls, model.ChannelURL{
					URL:   model.StripExactUpstreamURLMarker(line),
					Exact: exact,
				})
			}
		}
		if len(urls) == 0 {
			_ = rows.Close()
			return fmt.Errorf("channel %d has no valid URLs", channelID)
		}
		if err := urls.Normalize(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("channel %d: %w", channelID, err)
		}
		encoded, err := json.Marshal(urls)
		if err != nil {
			_ = rows.Close()
			return fmt.Errorf("marshal channel %d URLs: %w", channelID, err)
		}
		candidates = append(candidates, candidate{id: channelID, encoded: string(encoded)})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate channel URLs: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close channel URL rows: %w", err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin structured URL migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	updateSQL := rebindIfPostgres(dialect, "UPDATE channels SET url = ? WHERE id = ?")
	for _, item := range candidates {
		if _, err := tx.ExecContext(ctx, updateSQL, item.encoded, item.id); err != nil {
			return fmt.Errorf("update channel %d structured URLs: %w", item.id, err)
		}
	}
	if err := recordMigrationTx(ctx, tx, structuredChannelURLsMigrationVersion, dialect); err != nil {
		return fmt.Errorf("record structured URL migration: %w", err)
	}
	return tx.Commit()
}

// backfillLogsMinuteBucketSQLite 分批回填 logs.minute_bucket（SQLite）
func backfillLogsMinuteBucketSQLite(ctx context.Context, db *sql.DB, batchSize int) error {
	if batchSize <= 0 {
		batchSize = 5_000
	}

	for {
		res, err := db.ExecContext(ctx,
			"UPDATE logs SET minute_bucket = (time / 60000) WHERE id IN (SELECT id FROM logs WHERE minute_bucket = 0 AND time > 0 LIMIT ?)",
			batchSize,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return nil
		}
	}
}

// backfillLogsMinuteBucketMySQL 分批回填 logs.minute_bucket（MySQL）
func backfillLogsMinuteBucketMySQL(ctx context.Context, db *sql.DB, batchSize int) error {
	if batchSize <= 0 {
		batchSize = 10_000
	}

	for {
		res, err := db.ExecContext(ctx,
			"UPDATE logs SET minute_bucket = FLOOR(time / 60000) WHERE minute_bucket = 0 AND time > 0 LIMIT ?",
			batchSize,
		)
		if err != nil {
			return fmt.Errorf("backfill minute_bucket: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return nil
		}
	}
}

// migrateChannelModelsSchema 迁移channel_models表结构
// 版本控制：使用 schema_migrations 表记录已执行的迁移，确保幂等性
// 1. 添加redirect_model字段
// 2. 从channels.models和model_redirects迁移数据到channel_models
// 3. 放宽channels表废弃字段约束(NOT NULL → NULL)，保留兼容性以支持版本回滚
func migrateChannelModelsSchema(ctx context.Context, db *sql.DB, dialect Dialect) error {
	// 检查迁移是否已执行（幂等性保证）
	if hasMigration(ctx, db, channelModelsRedirectMigrationVersion, dialect) {
		return nil // 已执行，跳过
	}

	// 第一步：添加redirect_model字段
	if err := ensureChannelModelsRedirectField(ctx, db, dialect); err != nil {
		return err
	}

	// 第二步：从channels.model_redirects迁移数据到channel_models
	if err := migrateModelRedirectsData(ctx, db, dialect); err != nil {
		return err
	}

	// 第三步：放宽channels表废弃字段约束（NOT NULL → NULL）
	if err := relaxDeprecatedChannelFields(ctx, db, dialect); err != nil {
		return err
	}

	// 记录迁移完成
	if err := recordMigration(ctx, db, channelModelsRedirectMigrationVersion, dialect); err != nil {
		log.Printf("[WARN] 记录迁移 %s 失败: %v", channelModelsRedirectMigrationVersion, err)
		// 不阻塞，迁移本身已成功
	}

	return nil
}

// migrateModelRedirectsData 从channels.models和model_redirects迁移数据到channel_models
func migrateModelRedirectsData(ctx context.Context, db *sql.DB, dialect Dialect) error {
	// 检查是否需要迁移
	needMigration, err := needChannelModelsMigration(ctx, db, dialect)
	if err != nil {
		return err
	}
	if !needMigration {
		return nil
	}

	// 查询所有需要迁移的渠道（有models数据）
	// 注意：必须同时查询 models 和 model_redirects
	rows, err := db.QueryContext(ctx,
		"SELECT id, created_at, models, model_redirects FROM channels WHERE models != '' AND models != '[]'")
	if err != nil {
		return fmt.Errorf("query channels for migration: %w", err)
	}
	defer func() { _ = rows.Close() }()

	// 收集所有待迁移的数据
	type modelEntry struct {
		channelID     int64
		model         string
		redirectModel string
		createdAt     int64
	}
	var entries []modelEntry
	var channelIDs []int64

	for rows.Next() {
		var channelID int64
		var channelCreatedAt int64
		var modelsJSON, redirectsJSON string
		if err := rows.Scan(&channelID, &channelCreatedAt, &modelsJSON, &redirectsJSON); err != nil {
			return fmt.Errorf("scan channel data: %w", err)
		}

		// [FIX] P2: 解析 models JSON 数组，失败时中断迁移（Fail-Fast）
		models, err := parseModelsForMigration(modelsJSON)
		if err != nil {
			return fmt.Errorf("channel %d: %w", channelID, err)
		}
		if len(models) == 0 {
			continue
		}

		// 只有解析成功才记录 channelID（避免解析失败的渠道被重命名字段后丢失数据）
		channelIDs = append(channelIDs, channelID)

		// 解析 model_redirects JSON 对象
		redirects, _ := parseModelRedirectsForMigration(redirectsJSON)
		if redirects == nil {
			redirects = make(map[string]string)
		}

		baseCreatedAt := channelCreatedAt * 1000
		if baseCreatedAt <= 0 {
			baseCreatedAt = time.Now().UnixMilli()
		}

		// 构建条目：每个模型一条记录
		for i, model := range models {
			entries = append(entries, modelEntry{
				channelID:     channelID,
				model:         model,
				redirectModel: redirects[model], // 如果没有重定向则为空
				createdAt:     baseCreatedAt + int64(i),
			})
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	// 无数据需要迁移
	if len(channelIDs) == 0 {
		return nil
	}

	// 使用事务批量执行
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 插入或更新 channel_models
	for _, e := range entries {
		var upsertSQL string
		if dialect == DialectMySQL {
			upsertSQL = `INSERT INTO channel_models (channel_id, model, redirect_model, created_at)
				VALUES (?, ?, ?, ?)
				ON DUPLICATE KEY UPDATE redirect_model = VALUES(redirect_model), created_at = VALUES(created_at)`
		} else {
			upsertSQL = `INSERT INTO channel_models (channel_id, model, redirect_model, created_at)
				VALUES (?, ?, ?, ?)
				ON CONFLICT(channel_id, model) DO UPDATE SET redirect_model = excluded.redirect_model, created_at = excluded.created_at`
		}
		if _, err := tx.ExecContext(ctx, rebindIfPostgres(dialect, upsertSQL), e.channelID, e.model, e.redirectModel, e.createdAt); err != nil {
			return fmt.Errorf("upsert channel_model: %w", err)
		}
	}

	// 数据迁移完成，字段约束放宽在 relaxDeprecatedChannelFields 中处理
	return tx.Commit()
}

func repairLegacyChannelModelOrder(ctx context.Context, db *sql.DB, dialect Dialect) error {
	if hasMigration(ctx, db, channelModelsOrderRepairVersion, dialect) {
		return nil
	}

	appliedAt, ok, err := migrationAppliedAt(ctx, db, channelModelsRedirectMigrationVersion, dialect)
	if err != nil {
		return err
	}
	if !ok {
		return recordMigration(ctx, db, channelModelsOrderRepairVersion, dialect)
	}

	needRepair, err := needChannelModelsMigration(ctx, db, dialect)
	if err != nil {
		return err
	}
	if !needRepair {
		return recordMigration(ctx, db, channelModelsOrderRepairVersion, dialect)
	}

	rows, err := db.QueryContext(ctx, rebindIfPostgres(dialect, `
		SELECT id, created_at, models, model_redirects
		FROM channels
		WHERE models IS NOT NULL AND models != '' AND models != '[]' AND updated_at <= ?
	`), appliedAt)
	if err != nil {
		return fmt.Errorf("query legacy channel order candidates: %w", err)
	}

	type legacyOrderCandidate struct {
		channelID        int64
		channelCreatedAt int64
		modelsJSON       string
		redirectsJSON    string
	}
	candidates := make([]legacyOrderCandidate, 0)
	for rows.Next() {
		var candidate legacyOrderCandidate
		if err := rows.Scan(&candidate.channelID, &candidate.channelCreatedAt, &candidate.modelsJSON, &candidate.redirectsJSON); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan legacy channel order candidate: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate legacy channel order candidates: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close legacy channel order candidates: %w", err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin legacy order repair tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	updateStmt, err := tx.PrepareContext(ctx, rebindIfPostgres(dialect, `UPDATE channel_models SET created_at = ? WHERE channel_id = ? AND model = ?`))
	if err != nil {
		return fmt.Errorf("prepare legacy order repair update: %w", err)
	}
	defer func() { _ = updateStmt.Close() }()

	for _, candidate := range candidates {
		desiredOrder, err := parseModelsForMigration(candidate.modelsJSON)
		if err != nil {
			return fmt.Errorf("channel %d: %w", candidate.channelID, err)
		}
		if len(desiredOrder) == 0 {
			continue
		}

		desiredRedirects, err := parseModelRedirectsForMigration(candidate.redirectsJSON)
		if err != nil {
			return fmt.Errorf("channel %d parse model_redirects JSON: %w", candidate.channelID, err)
		}
		if !legacyChannelModelsNeedOrderRepair(ctx, tx, dialect, candidate.channelID, desiredOrder, desiredRedirects) {
			continue
		}

		baseCreatedAt := candidate.channelCreatedAt * 1000
		if baseCreatedAt <= 0 {
			baseCreatedAt = appliedAt * 1000
		}
		for i, modelName := range desiredOrder {
			if _, err := updateStmt.ExecContext(ctx, baseCreatedAt+int64(i), candidate.channelID, modelName); err != nil {
				return fmt.Errorf("repair channel %d model order for %s: %w", candidate.channelID, modelName, err)
			}
		}
	}

	if err := recordMigrationTx(ctx, tx, channelModelsOrderRepairVersion, dialect); err != nil {
		return err
	}
	return tx.Commit()
}

func legacyChannelModelsNeedOrderRepair(ctx context.Context, tx *sql.Tx, dialect Dialect, channelID int64, desiredOrder []string, desiredRedirects map[string]string) bool {
	rows, err := tx.QueryContext(ctx, rebindIfPostgres(dialect, `
		SELECT model, redirect_model
		FROM channel_models
		WHERE channel_id = ?
		ORDER BY created_at ASC, model ASC
	`), channelID)
	if err != nil {
		return false
	}
	defer func() { _ = rows.Close() }()

	currentOrder := make([]string, 0, len(desiredOrder))
	currentRedirects := make(map[string]string, len(desiredOrder))
	for rows.Next() {
		var modelName, redirectModel string
		if err := rows.Scan(&modelName, &redirectModel); err != nil {
			return false
		}
		currentOrder = append(currentOrder, modelName)
		currentRedirects[modelName] = redirectModel
	}
	if err := rows.Err(); err != nil || len(currentOrder) != len(desiredOrder) {
		return false
	}

	for i, modelName := range desiredOrder {
		currentRedirect, ok := currentRedirects[modelName]
		if !ok {
			return false
		}
		if currentRedirect != desiredRedirects[modelName] {
			return false
		}
		if currentOrder[i] != modelName {
			return true
		}
	}

	return false
}

// needChannelModelsMigration 检查是否需要迁移
// 检查 channels.models 字段是否存在（未被重命名为 _deprecated_models）
func needChannelModelsMigration(ctx context.Context, db *sql.DB, dialect Dialect) (bool, error) {
	switch dialect {
	case DialectMySQL:
		var count int
		err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='channels' AND COLUMN_NAME='models'",
		).Scan(&count)
		if err != nil {
			return false, fmt.Errorf("check models column: %w", err)
		}
		return count > 0, nil
	case DialectPostgres:
		var count int
		err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='channels' AND column_name='models'",
		).Scan(&count)
		if err != nil {
			return false, fmt.Errorf("check models column: %w", err)
		}
		return count > 0, nil
	default:
		// SQLite: 检查 models 字段是否存在
		existingCols, err := sqliteExistingColumns(ctx, db, "channels")
		if err != nil {
			return false, nil // 表不存在或其他错误，视为无需迁移
		}
		return existingCols["models"], nil
	}
}

// parseModelsForMigration 解析 models JSON 数组用于迁移
// [FIX] P2: 解析失败返回错误而非静默忽略，避免数据丢失
func parseModelsForMigration(jsonStr string) ([]string, error) {
	if jsonStr == "" || jsonStr == "[]" {
		return nil, nil
	}
	var models []string
	if err := json.Unmarshal([]byte(jsonStr), &models); err != nil {
		return nil, fmt.Errorf("parse models JSON %q: %w", jsonStr, err)
	}
	return models, nil
}

// parseModelRedirectsForMigration 解析model_redirects JSON用于迁移
func parseModelRedirectsForMigration(jsonStr string) (map[string]string, error) {
	if jsonStr == "" || jsonStr == "{}" {
		return nil, nil
	}
	var redirects map[string]string
	if err := json.Unmarshal([]byte(jsonStr), &redirects); err != nil {
		return nil, fmt.Errorf("parse model_redirects JSON: %w", err)
	}
	return redirects, nil
}

// relaxDeprecatedChannelFields 放宽channels表废弃字段的约束
// 将 models 和 model_redirects 从 NOT NULL 改为允许 NULL
// 这样新版程序 INSERT 时不提供这些字段也不会报错，同时保留字段名以支持版本回滚
func relaxDeprecatedChannelFields(ctx context.Context, db *sql.DB, dialect Dialect) error {
	switch dialect {
	case DialectMySQL:
		// MySQL: 使用 MODIFY COLUMN 去除 NOT NULL
		var count int
		err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='channels' AND COLUMN_NAME='models'",
		).Scan(&count)
		if err != nil {
			return fmt.Errorf("check models field: %w", err)
		}
		if count > 0 {
			if _, err := db.ExecContext(ctx,
				"ALTER TABLE channels MODIFY COLUMN models TEXT NULL"); err != nil {
				return fmt.Errorf("modify models column: %w", err)
			}
			log.Printf("[MIGRATE] 已修改 channels.models: NOT NULL → NULL")
		}

		err = db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='channels' AND COLUMN_NAME='model_redirects'",
		).Scan(&count)
		if err != nil {
			return fmt.Errorf("check model_redirects field: %w", err)
		}
		if count > 0 {
			if _, err := db.ExecContext(ctx,
				"ALTER TABLE channels MODIFY COLUMN model_redirects TEXT NULL"); err != nil {
				return fmt.Errorf("modify model_redirects column: %w", err)
			}
			log.Printf("[MIGRATE] 已修改 channels.model_redirects: NOT NULL → NULL")
		}
		return nil
	case DialectPostgres:
		for _, column := range []string{"models", "model_redirects"} {
			var isNullable string
			err := db.QueryRowContext(ctx, `
				SELECT is_nullable
				FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = 'channels' AND column_name = $1
			`, column).Scan(&isNullable)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return fmt.Errorf("check channels.%s nullability: %w", column, err)
			}
			if isNullable == "YES" {
				continue
			}

			var alterSQL string
			switch column {
			case "models":
				alterSQL = "ALTER TABLE channels ALTER COLUMN models DROP NOT NULL"
			case "model_redirects":
				alterSQL = "ALTER TABLE channels ALTER COLUMN model_redirects DROP NOT NULL"
			}
			if _, err := db.ExecContext(ctx, alterSQL); err != nil {
				return fmt.Errorf("relax channels.%s nullability: %w", column, err)
			}
			log.Printf("[MIGRATE] 已修改 channels.%s: NOT NULL → NULL", column)
		}
		return nil
	default:
		// SQLite: 不支持直接修改列约束，但 TEXT 类型天然允许 NULL。
		// 新版程序 INSERT 不包含旧列，历史 schema 的默认值继续生效。
		return nil
	}
}

func validateAuthTokensAllowedModelsJSON(ctx context.Context, db *sql.DB) error {
	return validateJSONColumn(ctx, db, "auth_tokens", "allowed_models", func(raw string) error {
		var models []string
		return json.Unmarshal([]byte(raw), &models)
	})
}

func validateAuthTokensAllowedChannelIDsJSON(ctx context.Context, db *sql.DB) error {
	return validateJSONColumn(ctx, db, "auth_tokens", "allowed_channel_ids", func(raw string) error {
		var channelIDs []int64
		return json.Unmarshal([]byte(raw), &channelIDs)
	})
}

// validateJSONColumn 校验给定字符串列的非空行均为合法 JSON。
// parser 由调用方提供（决定预期 JSON 类型，例如 []string 或 []int64）。
// 任一行解析失败即返回错误，错误信息包含修复 SQL 提示，禁止脏数据静默放权。
//
// 安全注意：table/col 仅来自内部代码硬编码字面量，不接受外部输入；fmt.Sprintf 拼接是安全的。
func validateJSONColumn(ctx context.Context, db *sql.DB, table, col string, parser func(raw string) error) error {
	//nolint:gosec // G201: table/col 由内部代码控制，非用户输入
	query := fmt.Sprintf("SELECT id, %s FROM %s WHERE %s <> ''", col, table, col)
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("query %s.%s: %w", table, col, err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return fmt.Errorf("scan %s.%s: %w", table, col, err)
		}
		// SQLite BLOB 类型亲和性可能导致 WHERE <> '' 过滤失效，显式跳过空字符串
		if raw == "" {
			continue
		}
		if err := parser(raw); err != nil {
			return fmt.Errorf(
				"%s.%s invalid json: id=%d %s=%q: %w (fix: UPDATE %s SET %s='' WHERE id=%d)",
				table, col, id, col, raw, err, table, col, id,
			)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate %s.%s: %w", table, col, err)
	}
	return nil
}

/**
 * @brief 确保数据库中的令牌渠道限制和模型限制可解释为白名单或黑名单。
 * @param ctx 迁移上下文。
 * @param db 待迁移的数据库。
 * @return 读取失败或遇到无效限制模式时返回错误，并标明无效令牌和列。
 */
func validateAuthTokensRestrictionModes(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT id, channel_restriction_mode, model_restriction_mode FROM auth_tokens`)
	if err != nil {
		return fmt.Errorf("query auth token restriction modes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var id int64
		var channelMode, modelMode string
		if err := rows.Scan(&id, &channelMode, &modelMode); err != nil {
			return fmt.Errorf("scan auth token restriction modes: %w", err)
		}
		if _, err := model.NormalizeChannelRestrictionMode(channelMode); err != nil {
			return fmt.Errorf(
				"auth_tokens.channel_restriction_mode invalid: id=%d value=%q: %w (fix: set channel_restriction_mode to 'allow' or 'deny')",
				id,
				channelMode,
				err,
			)
		}
		if _, err := model.NormalizeModelRestrictionMode(modelMode); err != nil {
			return fmt.Errorf(
				"auth_tokens.model_restriction_mode invalid: id=%d value=%q: %w (fix: set model_restriction_mode to 'allow' or 'deny')",
				id, modelMode, err,
			)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate auth token restriction modes: %w", err)
	}
	return nil
}

func validateAuthTokensMaxConcurrency(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `
		SELECT id, cost_limit_microusd, max_concurrency
		FROM auth_tokens
		WHERE max_concurrency < 0
		   OR ((cost_limit_microusd > 0 OR cost_daily_limit_microusd > 0 OR cost_monthly_limit_microusd > 0)
		       AND max_concurrency <= 0)
	`)
	if err != nil {
		return fmt.Errorf("query auth_tokens.max_concurrency: %w", err)
	}
	defer func() { _ = rows.Close() }()

	if rows.Next() {
		var id int64
		var costLimitMicroUSD int64
		var maxConcurrency int64
		if err := rows.Scan(&id, &costLimitMicroUSD, &maxConcurrency); err != nil {
			return fmt.Errorf("scan auth_tokens.max_concurrency: %w", err)
		}
		if maxConcurrency < 0 {
			return fmt.Errorf(
				"auth_tokens.max_concurrency must be >= 0: id=%d max_concurrency=%d (fix: UPDATE auth_tokens SET max_concurrency=0 WHERE id=%d)",
				id, maxConcurrency, id,
			)
		}
		return fmt.Errorf(
			"cost-limited auth token requires max_concurrency > 0: id=%d cost_limit_microusd=%d max_concurrency=%d (fix: set max_concurrency > 0 or clear cost_limit_microusd)",
			id, costLimitMicroUSD, maxConcurrency,
		)
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate auth_tokens.max_concurrency: %w", err)
	}
	return nil
}

const authTokenCostLimitDefaultMaxConcurrency = 100

func backfillAuthTokensCostLimitMaxConcurrency(ctx context.Context, db *sql.DB, dialect Dialect) error {
	res, err := db.ExecContext(ctx, rebindIfPostgres(dialect, `
		UPDATE auth_tokens
		SET max_concurrency = ?
		WHERE (cost_limit_microusd > 0 OR cost_daily_limit_microusd > 0 OR cost_monthly_limit_microusd > 0)
		  AND max_concurrency = 0
	`), authTokenCostLimitDefaultMaxConcurrency)
	if err != nil {
		return fmt.Errorf("backfill auth_tokens max_concurrency for cost limits: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("backfill auth_tokens max_concurrency rows affected: %w", err)
	}
	if rows > 0 {
		log.Printf("[MIGRATE] 已为 %d 个有限额 auth_token 设置默认 max_concurrency=%d", rows, authTokenCostLimitDefaultMaxConcurrency)
	}
	return nil
}

// apiKeysCostMultiplierBackfillVersion 标记 api_keys.cost_multiplier 的渠道倍率下沉已执行。
const apiKeysCostMultiplierBackfillVersion = "v1_api_keys_cost_multiplier_backfill"

// backfillAPIKeysCostMultiplier 把 api_key 渠道的 channels.cost_multiplier 一次性下沉到其全部 Key。
// OAuth 渠道的权威倍率仍留在 channels.cost_multiplier（api_keys 表无对应记录），只回填 api_key 渠道。
// 回填后不清空 channels.cost_multiplier：它对 api_key 渠道只是被忽略的死值，保留以支持版本回退。
func backfillAPIKeysCostMultiplier(ctx context.Context, db *sql.DB, dialect Dialect) error {
	if hasMigration(ctx, db, apiKeysCostMultiplierBackfillVersion, dialect) {
		return nil
	}

	res, err := db.ExecContext(ctx, rebindIfPostgres(dialect, `
		UPDATE api_keys
		SET cost_multiplier = (SELECT channels.cost_multiplier FROM channels WHERE channels.id = api_keys.channel_id)
		WHERE channel_id IN (SELECT id FROM channels WHERE auth_type = 'api_key')
	`))
	if err != nil {
		return fmt.Errorf("backfill api_keys cost_multiplier from channels: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("backfill api_keys cost_multiplier rows affected: %w", err)
	}
	if affected > 0 {
		log.Printf("[MIGRATE] 已将 %d 个 api_key 渠道的 Key 倍率下沉到 api_keys.cost_multiplier", affected)
	}
	return recordMigration(ctx, db, apiKeysCostMultiplierBackfillVersion, dialect)
}

// rebuildDebugLogsPrimaryKey 将 debug_logs 旧结构（id 自增主键 + log_id 列）
// 迁移为新结构（log_id 作为主键）。因调试日志保留期极短（默认5分钟），
// 直接 DROP 旧表由后续 CREATE TABLE IF NOT EXISTS 重建即可
const debugLogsPKRebuildVersion = "v1_debug_logs_pk_log_id"

func rebuildDebugLogsPrimaryKey(ctx context.Context, db *sql.DB, dialect Dialect) error {
	if hasMigration(ctx, db, debugLogsPKRebuildVersion, dialect) {
		return nil
	}

	// 检查旧表是否存在且包含 id 列（新部署首次创建时跳过 DROP）
	hasLegacy, err := debugLogsHasLegacyIDColumn(ctx, db, dialect)
	if err != nil {
		return err
	}
	if hasLegacy {
		if _, err := db.ExecContext(ctx, "DROP TABLE debug_logs"); err != nil {
			return fmt.Errorf("drop legacy debug_logs: %w", err)
		}
		log.Printf("[MIGRATE] 已删除旧版 debug_logs 表（id 主键），等待重建")
	}

	return recordMigration(ctx, db, debugLogsPKRebuildVersion, dialect)
}

// relaxDebugLogsRespBodyNullable 将 debug_logs.resp_body 从 NOT NULL 放宽为可空
// （部分请求尚未拿到响应体就写入，NOT NULL 约束会导致批量写入失败）。
// 调试日志保留期极短，直接 DROP 重建，不迁移旧数据。
const debugLogsRespBodyNullableVersion = "v2_debug_logs_resp_body_nullable"

func relaxDebugLogsRespBodyNullable(ctx context.Context, db *sql.DB, dialect Dialect) error {
	if hasMigration(ctx, db, debugLogsRespBodyNullableVersion, dialect) {
		return nil
	}
	if _, err := db.ExecContext(ctx, "DROP TABLE IF EXISTS debug_logs"); err != nil {
		return fmt.Errorf("drop debug_logs for resp_body relax: %w", err)
	}
	log.Printf("[MIGRATE] 已删除 debug_logs 表以放宽 resp_body NOT NULL 约束")
	return recordMigration(ctx, db, debugLogsRespBodyNullableVersion, dialect)
}

// debug_logs 只保存短期调试数据。新增本地协议转换的原始请求与转换后响应字段时，
// 直接重建表，避免为三种数据库维护无价值的临时数据搬迁逻辑。
const debugLogsProtocolPayloadsVersion = "v3_debug_logs_protocol_payloads"

func rebuildDebugLogsForProtocolPayloads(ctx context.Context, db *sql.DB, dialect Dialect) error {
	if hasMigration(ctx, db, debugLogsProtocolPayloadsVersion, dialect) {
		return nil
	}
	if _, err := db.ExecContext(ctx, "DROP TABLE IF EXISTS debug_logs"); err != nil {
		return fmt.Errorf("drop debug_logs for protocol payloads: %w", err)
	}
	log.Printf("[MIGRATE] 已删除 debug_logs 表以增加协议转换调试字段")
	return recordMigration(ctx, db, debugLogsProtocolPayloadsVersion, dialect)
}

func ensureDebugLogsProtocolMetadata(ctx context.Context, db *sql.DB, dialect Dialect) error {
	columns := []mysqlColumnDef{
		{name: "upstream_error", definition: "TEXT"},
		{name: "original_req_url", definition: "TEXT"},
		{name: "original_req_headers", definition: "TEXT"},
		{name: "translated_resp_status", definition: "INT NOT NULL DEFAULT 0"},
		{name: "translated_resp_headers", definition: "TEXT"},
		{name: "session_req_body", definition: "LONGBLOB"},
	}
	switch dialect {
	case DialectSQLite:
		sqliteColumns := make([]sqliteColumnDef, 0, len(columns))
		for _, column := range columns {
			sqliteColumns = append(sqliteColumns, sqliteColumnDef(column))
		}
		return ensureSQLiteColumns(ctx, db, "debug_logs", sqliteColumns)
	case DialectPostgres:
		return ensurePostgresColumns(ctx, db, "debug_logs", columns)
	default:
		return ensureMySQLColumns(ctx, db, "debug_logs", columns)
	}
}

func debugLogsHasLegacyIDColumn(ctx context.Context, db *sql.DB, dialect Dialect) (bool, error) {
	switch dialect {
	case DialectMySQL:
		var count int
		err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='debug_logs' AND COLUMN_NAME='id'",
		).Scan(&count)
		if err != nil {
			return false, fmt.Errorf("check debug_logs.id existence: %w", err)
		}
		return count > 0, nil
	case DialectPostgres:
		var count int
		err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='debug_logs' AND column_name='id'",
		).Scan(&count)
		if err != nil {
			return false, fmt.Errorf("check debug_logs.id existence: %w", err)
		}
		return count > 0, nil
	default:
		existing, err := sqliteExistingColumns(ctx, db, "debug_logs")
		if err != nil {
			return false, nil
		}
		return existing["id"], nil
	}
}

// rebuildChannelURLStatesPrimaryKey 将 channel_url_states 旧结构
// （PRIMARY KEY (channel_id, url) — 在 MySQL utf8mb4 下因 url VARCHAR(500)*4=2000 字节
// 超过 InnoDB 索引列 767 字节上限会建表失败；SQLite 已建出的旧结构需重建为新主键
// (channel_id, url_hash)）替换为新结构。该表仅记录用户手动禁用的 URL，重启后由
// URLSelector.LoadDisabled 回填，丢失即视为全部启用，可由用户重新禁用。
const channelURLStatesPKRebuildVersion = "v1_channel_url_states_pk_url_hash"

func rebuildChannelURLStatesPrimaryKey(ctx context.Context, db *sql.DB, dialect Dialect) error {
	if hasMigration(ctx, db, channelURLStatesPKRebuildVersion, dialect) {
		return nil
	}

	hasLegacy, err := channelURLStatesHasLegacySchema(ctx, db, dialect)
	if err != nil {
		return err
	}
	if hasLegacy {
		if _, err := db.ExecContext(ctx, "DROP TABLE channel_url_states"); err != nil {
			return fmt.Errorf("drop legacy channel_url_states: %w", err)
		}
		log.Printf("[MIGRATE] 已删除旧版 channel_url_states 表（PK 为原始 url），等待重建")
	}

	return recordMigration(ctx, db, channelURLStatesPKRebuildVersion, dialect)
}

// channelURLStatesHasLegacySchema 判定旧表是否存在：
// 表已存在 AND 没有 url_hash 列（说明是 v2.7.0 早期 SQLite 部署的旧 schema）。
func channelURLStatesHasLegacySchema(ctx context.Context, db *sql.DB, dialect Dialect) (bool, error) {
	if dialect == DialectMySQL || dialect == DialectPostgres {
		var tableSQL, hashSQL string
		if dialect == DialectMySQL {
			tableSQL = "SELECT COUNT(*) FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='channel_url_states'"
			hashSQL = "SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='channel_url_states' AND COLUMN_NAME='url_hash'"
		} else {
			tableSQL = "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=current_schema() AND table_name='channel_url_states'"
			hashSQL = "SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='channel_url_states' AND column_name='url_hash'"
		}
		var tableCount int
		if err := db.QueryRowContext(ctx, tableSQL).Scan(&tableCount); err != nil {
			return false, fmt.Errorf("check channel_url_states existence: %w", err)
		}
		if tableCount == 0 {
			return false, nil
		}
		var hashCount int
		if err := db.QueryRowContext(ctx, hashSQL).Scan(&hashCount); err != nil {
			return false, fmt.Errorf("check channel_url_states.url_hash: %w", err)
		}
		return hashCount == 0, nil
	}

	existing, err := sqliteExistingColumns(ctx, db, "channel_url_states")
	if err != nil {
		return false, nil
	}
	if len(existing) == 0 {
		return false, nil // 表不存在
	}
	return !existing["url_hash"], nil
}

const sequentialKeyPrioritiesMigrationVersion = "v6_sequential_key_priorities"

// migrateSequentialKeyPriorities preserves legacy sequential order using explicit
// priorities. User-configured priorities and round-robin channels remain unchanged.
func migrateSequentialKeyPriorities(ctx context.Context, db *sql.DB, dialect Dialect) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var applied int
	if err := tx.QueryRowContext(ctx, rebindIfPostgres(dialect,
		"SELECT COUNT(*) FROM schema_migrations WHERE version = ?"), sequentialKeyPrioritiesMigrationVersion).Scan(&applied); err != nil {
		return err
	}
	if applied > 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT k.channel_id, k.key_index FROM api_keys k
 JOIN channels c ON c.id = k.channel_id
 WHERE c.auth_type = 'api_key' AND k.channel_id IN (
  SELECT channel_id FROM api_keys GROUP BY channel_id
  HAVING MIN(priority) = 0 AND MAX(priority) = 0
   AND MIN(key_strategy) = 'sequential' AND MAX(key_strategy) = 'sequential'
 ) ORDER BY k.channel_id, k.key_index`)
	if err != nil {
		return err
	}
	byChannel := make(map[int64][]int)
	for rows.Next() {
		var channelID int64
		var keyIndex int
		if err := rows.Scan(&channelID, &keyIndex); err != nil {
			_ = rows.Close()
			return err
		}
		byChannel[channelID] = append(byChannel[channelID], keyIndex)
	}
	readErr := rows.Err()
	closeErr := rows.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil {
		return closeErr
	}
	for channelID, indices := range byChannel {
		if len(indices) > 10000000 {
			return fmt.Errorf("channel %d has too many keys to assign priorities", channelID)
		}
		for i, keyIndex := range indices {
			priority := len(indices) - 1 - i
			if priority == 0 {
				continue
			}
			if _, err := tx.ExecContext(ctx, rebindIfPostgres(dialect,
				"UPDATE api_keys SET priority = ? WHERE channel_id = ? AND key_index = ?"), priority, channelID, keyIndex); err != nil {
				return err
			}
		}
	}
	if err := recordMigrationTx(ctx, tx, sequentialKeyPrioritiesMigrationVersion, dialect); err != nil {
		return err
	}
	return tx.Commit()
}
