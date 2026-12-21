package sql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/util"
)

// SQLStore 通用SQL存储实现
// 支持 SQLite / MySQL / PostgreSQL（时间/布尔值存储格式完全一致，SQL语法按驱动分支）
type SQLStore struct {
	db         *sql.DB
	driverName string    // "sqlite" | "mysql" | "postgres"
	analytics  *SQLStore ///< 日志分析读所用存储；SQLite WAL 文件库指向只读连接池，否则为自身

	// [FIX] 2025-12：保证 Close 幂等性，防止重复关闭导致 panic
	closeOnce sync.Once

	// 删除渠道后，异步日志队列里可能还有旧渠道日志等待刷盘。
	// tombstone 让迟到日志在存储层被丢弃，避免删除后又被插回。
	deletedChannels sync.Map // map[int64]struct{}

	// 冷却策略归属存储实例，避免多个 Server 并行构造时互相覆盖。
	cooldownPolicy atomic.Pointer[util.CooldownPolicy]

	sqliteStmts     sync.Map     ///< SQLite 预编译语句缓存：SQL 文本 → *sql.Stmt
	sqliteStmtCount atomic.Int32 ///< 已缓存语句数，只增不减，上限 maxCachedSQLiteStmts
}

func (s *SQLStore) markChannelDeleted(id int64) {
	if id > 0 {
		s.deletedChannels.Store(id, struct{}{})
	}
}

func (s *SQLStore) unmarkChannelDeleted(id int64) {
	if id > 0 {
		s.deletedChannels.Delete(id)
	}
}

func (s *SQLStore) isChannelDeleted(id int64) bool {
	if id <= 0 {
		return false
	}
	_, ok := s.deletedChannels.Load(id)
	return ok
}

/**
 * @brief 从查询窗口起点向后按毫秒桶宽聚合健康时间线
 * @param ctx 查询上下文
 * @param params 查询窗口、正数桶宽及日志筛选条件
 * @return 有请求的桶，按毫秒起点排序
 * @return 渠道筛选或 SQL 查询失败时返回错误
 * @details 内部边界归入下一桶，恰好位于结束边界的请求归入最后一桶。
 */
func (s *SQLStore) GetHealthTimeline(ctx context.Context, params model.HealthTimelineParams) ([]model.HealthTimelineRow, error) {
	s = s.analytics
	baseQuery := `
		SELECT
			CASE WHEN time = ? THEN ? ELSE time - (time - ?) % ? END AS bucket_ts,
			channel_id,
			COALESCE(model, '') AS model,
			SUM(CASE WHEN status_code >= 200 AND status_code < 300 THEN 1 ELSE 0 END) AS success,
			SUM(CASE WHEN (status_code < 200 OR status_code >= 300) AND status_code != 499 THEN 1 ELSE 0 END) AS error,
			SUM(CASE WHEN status_code = 429 THEN 1 ELSE 0 END) AS rate_limited,
			COALESCE(AVG(CASE WHEN first_byte_time > 0 AND status_code >= 200 AND status_code < 300 THEN first_byte_time ELSE NULL END), 0) AS avg_first_byte_time,
			COALESCE(AVG(CASE WHEN duration > 0 AND status_code >= 200 AND status_code < 300 THEN duration ELSE NULL END), 0) AS avg_duration,
			SUM(COALESCE(input_tokens, 0)) AS input_tokens,
			SUM(COALESCE(output_tokens, 0)) AS output_tokens,
			SUM(COALESCE(cache_read_input_tokens, 0)) AS cache_read_tokens,
			SUM(COALESCE(cache_creation_input_tokens, 0)) AS cache_creation_tokens,
			SUM(COALESCE(cost, 0.0)) AS total_cost,
			SUM(COALESCE(cost, 0.0) * COALESCE(cost_multiplier, 1)) AS effective_cost
		FROM logs` + s.logsRangeIndexHint(logsTimeRangeIndex, params.Filter) + `
	`

	qb := NewQueryBuilder(baseQuery).
		Where("time >= ?", params.SinceMs).
		Where("time <= ?", params.UntilMs).
		Where("status_code != 499").
		Where("channel_id > 0")

	isEmpty, err := s.applyChannelFilter(ctx, qb, params.Filter)
	if err != nil {
		return nil, fmt.Errorf("resolve health timeline channel filter: %w", err)
	}
	if isEmpty {
		return []model.HealthTimelineRow{}, nil
	}
	qb.ApplyFilter(params.Filter)

	query, args := qb.BuildWithSuffix("GROUP BY bucket_ts, channel_id, model ORDER BY bucket_ts ASC")
	lastBucketTs := params.SinceMs + max(params.UntilMs-params.SinceMs-1, 0)/params.BucketMs*params.BucketMs
	args = append([]any{params.UntilMs, lastBucketTs, params.SinceMs, params.BucketMs}, args...)

	rows, err := s.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query health timeline: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var result []model.HealthTimelineRow
	for rows.Next() {
		var r model.HealthTimelineRow
		if err := rows.Scan(&r.BucketTs, &r.ChannelID, &r.Model, &r.Success, &r.ErrorCount, &r.RateLimitedCount,
			&r.AvgFirstByteTime, &r.AvgDuration, &r.InputTokens, &r.OutputTokens,
			&r.CacheReadTokens, &r.CacheCreationTokens, &r.TotalCost, &r.EffectiveCost); err != nil {
			return nil, fmt.Errorf("scan health timeline: %w", err)
		}
		result = append(result, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate health timeline rows: %w", err)
	}
	return result, nil
}

// NewSQLStore 创建通用SQL存储实例
// db: 数据库连接（由调用方初始化）
// driverName: "sqlite" | "mysql" | "postgres"
func NewSQLStore(db *sql.DB, driverName string) *SQLStore {
	store := &SQLStore{
		db:         db,
		driverName: driverName,
	}
	store.analytics = store
	store.ConfigureCooldown(util.CooldownSettings{})
	return store
}

/**
 * @brief 让日志分析读改用独立的只读连接池。
 * @param readDB 同一 SQLite WAL 库的只读连接池；随本存储 Close 一并关闭。
 * @details SQLite 写连接只有一条，跨数周的统计扫描会占用它数秒，使冷却清理、
 *          OAuth 用量写入等短超时操作排队超时；WAL 下读连接不阻塞写连接。
 * @note 须在存储投入使用前调用，非并发安全。
 */
func (s *SQLStore) UseAnalyticsReadDB(readDB *sql.DB) {
	s.analytics = NewSQLStore(readDB, s.driverName)
}

// DriverName 返回底层驱动名
func (s *SQLStore) DriverName() string {
	return s.driverName
}

// IsSQLite 检查是否为SQLite驱动
func (s *SQLStore) IsSQLite() bool {
	return s.driverName == "sqlite"
}

// IsMySQL 检查是否为MySQL驱动
func (s *SQLStore) IsMySQL() bool {
	return s.driverName == "mysql"
}

// IsPostgres 检查是否为PostgreSQL驱动
func (s *SQLStore) IsPostgres() bool {
	return s.driverName == "postgres"
}

// supportsONConflict SQLite/Postgres 使用标准 UPSERT 语法
func (s *SQLStore) supportsONConflict() bool {
	return s.IsSQLite() || s.IsPostgres()
}

// supportsRowLock MySQL/Postgres 支持 SELECT ... FOR UPDATE
func (s *SQLStore) supportsRowLock() bool {
	return s.IsMySQL() || s.IsPostgres()
}

// q 按驱动 rebind 占位符（Postgres: ? → $n）
func (s *SQLStore) q(query string) string {
	if !s.IsPostgres() {
		return query
	}
	return RebindPostgres(query)
}

// quoteIdent 引用保留字列名（key/value 等）
// MySQL/SQLite DDL 用反引号；Postgres 用双引号。
func (s *SQLStore) quoteIdent(name string) string {
	if s.IsPostgres() {
		return `"` + name + `"`
	}
	return "`" + name + "`"
}

// Ping 检查数据库连接是否活跃（用于健康检查）
func (s *SQLStore) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// Close 关闭存储（优雅关闭）
func (s *SQLStore) Close() error {
	var err error
	s.closeOnce.Do(func() {
		if s.analytics != s {
			err = s.analytics.Close()
		}
		if s.db != nil {
			err = errors.Join(err, s.db.Close())
		}
	})
	return err
}

// CleanupLogsBefore 清理指定时间之前的日志
func (s *SQLStore) CleanupLogsBefore(ctx context.Context, cutoff time.Time) error {
	// time 字段是 BIGINT 毫秒时间戳
	// 分批删除避免长时间锁表（P2优化）
	cutoffMs := cutoff.UnixMilli()
	const batchSize = 5000

	for {
		var query string
		if s.IsMySQL() {
			// MySQL: 直接使用 LIMIT
			query = `DELETE FROM logs WHERE time < ? LIMIT ?`
		} else {
			// SQLite / Postgres: 子查询 LIMIT（Postgres 无 DELETE ... LIMIT）
			query = `DELETE FROM logs WHERE id IN (SELECT id FROM logs WHERE time < ? LIMIT ?)`
		}

		result, err := s.ExecContext(ctx, query, cutoffMs, batchSize)
		if err != nil {
			return err
		}
		affected, _ := result.RowsAffected()
		if affected < batchSize {
			break // 已删完
		}
	}
	return nil
}

// ============================================================================
// 底层数据库访问方法（供 SyncManager 等组件使用）
// ============================================================================

/**
 * @brief 单个 SQLite store 最多缓存的预编译语句数
 * @details 全量测试共约 250 条不同 SQL；上限阻止按参数个数变化的动态 IN 列表无界增长，
 *          超出后新语句退回逐次预编译。
 */
const maxCachedSQLiteStmts = 256

/**
 * @brief 取得 SQLite 连接池级预编译语句，首次使用时预编译并缓存
 * @param ctx 预编译上下文
 * @param query SQLite 方言 SQL
 * @return 可并发复用的预编译语句；非 SQLite、缓存已满或预编译失败时返回 nil，
 *         调用方改为直接执行并由直接执行返回同样的错误
 * @details modernc SQLite 预编译开销高（race 插桩下尤甚），而同一 store 内约一半 SQL 是重复执行。
 *          语句不单独关闭：db.Close 或连接过期时由 database/sql 随连接一并释放。
 * @note 禁止在事务内调用：SQLite 连接池只有一个连接，预编译需要取连接，会被持有该连接的事务阻塞而死锁。
 */
func (s *SQLStore) sqliteStmt(ctx context.Context, query string) *sql.Stmt {
	if !s.IsSQLite() {
		return nil
	}
	if stmt := s.cachedSQLiteStmt(query); stmt != nil {
		return stmt
	}
	if s.sqliteStmtCount.Load() >= maxCachedSQLiteStmts {
		return nil
	}
	stmt, err := s.db.PrepareContext(ctx, query)
	if err != nil {
		return nil
	}
	if cached, loaded := s.sqliteStmts.LoadOrStore(query, stmt); loaded {
		_ = stmt.Close()
		return cached.(*sql.Stmt)
	}
	s.sqliteStmtCount.Add(1)
	return stmt
}

/**
 * @brief 查找已缓存的 SQLite 预编译语句，不触发预编译
 * @param query SQLite 方言 SQL
 * @return 已缓存语句；尚未缓存时返回 nil（非 SQLite store 从不缓存）
 * @note 事务内只用于 Exec/QueryRow：同一连接上的同一驱动语句只有一个游标，
 *       多行结果未关闭时再次执行会互相覆盖。
 */
func (s *SQLStore) cachedSQLiteStmt(query string) *sql.Stmt {
	if cached, ok := s.sqliteStmts.Load(query); ok {
		return cached.(*sql.Stmt)
	}
	return nil
}

/**
 * @brief 执行查询语句
 * @param ctx 查询上下文
 * @param query 使用 ? 占位符的 SQL，Postgres 自动 rebind
 * @param args 查询参数
 * @return 结果集，调用方须 Close
 * @return 查询失败时的驱动错误
 * @note SQLite 复用缓存的预编译语句
 */
func (s *SQLStore) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if stmt := s.sqliteStmt(ctx, query); stmt != nil {
		return stmt.QueryContext(ctx, normalizeSQLArgs(args)...)
	}
	return s.db.QueryContext(ctx, s.q(query), normalizeSQLArgs(args)...)
}

/**
 * @brief 执行单行查询
 * @param ctx 查询上下文
 * @param query 使用 ? 占位符的 SQL，Postgres 自动 rebind
 * @param args 查询参数
 * @return 单行结果，错误延迟到 Scan 返回
 * @note SQLite 复用缓存的预编译语句
 */
func (s *SQLStore) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if stmt := s.sqliteStmt(ctx, query); stmt != nil {
		return stmt.QueryRowContext(ctx, normalizeSQLArgs(args)...)
	}
	return s.db.QueryRowContext(ctx, s.q(query), normalizeSQLArgs(args)...)
}

/**
 * @brief 执行非查询语句
 * @param ctx 执行上下文
 * @param query 使用 ? 占位符的 SQL，Postgres 自动 rebind
 * @param args 语句参数
 * @return 执行结果
 * @return 执行失败时的驱动错误
 * @note SQLite 复用缓存的预编译语句
 */
func (s *SQLStore) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if stmt := s.sqliteStmt(ctx, query); stmt != nil {
		return stmt.ExecContext(ctx, normalizeSQLArgs(args)...)
	}
	return s.db.ExecContext(ctx, s.q(query), normalizeSQLArgs(args)...)
}

// BeginTx 开启事务
func (s *SQLStore) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	return s.db.BeginTx(ctx, opts)
}

/**
 * @brief 在事务中执行非查询语句
 * @param ctx 执行上下文
 * @param tx 所在事务
 * @param query 使用 ? 占位符的 SQL，Postgres 自动 rebind
 * @param args 语句参数
 * @return 执行结果
 * @return 执行失败或事务已结束时的错误
 * @note SQLite 复用已缓存的预编译语句，事务结束时释放事务级句柄
 */
func (s *SQLStore) execTx(ctx context.Context, tx *sql.Tx, query string, args ...any) (sql.Result, error) {
	if stmt := s.cachedSQLiteStmt(query); stmt != nil {
		return tx.StmtContext(ctx, stmt).ExecContext(ctx, normalizeSQLArgs(args)...)
	}
	return tx.ExecContext(ctx, s.q(query), normalizeSQLArgs(args)...)
}

/**
 * @brief 在事务中查询单行
 * @param ctx 查询上下文
 * @param tx 所在事务
 * @param query 使用 ? 占位符的 SQL，Postgres 自动 rebind
 * @param args 查询参数
 * @return 单行结果，错误延迟到 Scan 返回
 * @note SQLite 复用已缓存的预编译语句，事务结束时释放事务级句柄
 */
func (s *SQLStore) queryRowTx(ctx context.Context, tx *sql.Tx, query string, args ...any) *sql.Row {
	if stmt := s.cachedSQLiteStmt(query); stmt != nil {
		return tx.StmtContext(ctx, stmt).QueryRowContext(ctx, normalizeSQLArgs(args)...)
	}
	return tx.QueryRowContext(ctx, s.q(query), normalizeSQLArgs(args)...)
}

// queryTx 在事务中查多行（自动 rebind）
func (s *SQLStore) queryTx(ctx context.Context, tx *sql.Tx, query string, args ...any) (*sql.Rows, error) {
	return tx.QueryContext(ctx, s.q(query), normalizeSQLArgs(args)...)
}

// sqlQueryer allows the same ledger query to run inside or outside a transaction.
type sqlQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (s *SQLStore) queryWith(ctx context.Context, queryer sqlQueryer, query string, args ...any) (*sql.Rows, error) {
	return queryer.QueryContext(ctx, s.q(query), normalizeSQLArgs(args)...)
}

// prepareTx 在事务中预处理（自动 rebind）
func (s *SQLStore) prepareTx(ctx context.Context, tx *sql.Tx, query string) (*normalizedStmt, error) {
	stmt, err := tx.PrepareContext(ctx, s.q(query))
	if err != nil {
		return nil, err
	}
	return &normalizedStmt{Stmt: stmt}, nil
}

// normalizedStmt keeps prepared statements on the same argument boundary as
// direct and transactional SQL execution.
type normalizedStmt struct {
	*sql.Stmt
}

func (s *normalizedStmt) ExecContext(ctx context.Context, args ...any) (sql.Result, error) {
	return s.Stmt.ExecContext(ctx, normalizeSQLArgs(args)...)
}

func (s *normalizedStmt) QueryContext(ctx context.Context, args ...any) (*sql.Rows, error) {
	return s.Stmt.QueryContext(ctx, normalizeSQLArgs(args)...)
}

func (s *normalizedStmt) QueryRowContext(ctx context.Context, args ...any) *sql.Row {
	return s.Stmt.QueryRowContext(ctx, normalizeSQLArgs(args)...)
}

type sqlExecutor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *SQLStore) execWith(ctx context.Context, exec sqlExecutor, query string, args ...any) (sql.Result, error) {
	return exec.ExecContext(ctx, s.q(query), normalizeSQLArgs(args)...)
}

// lockPostgresExplicitIDTable serializes explicit-ID writes with normal INSERTs.
// PostgreSQL sequences are independent from table rows, so inserting an id does
// not advance the sequence. The table lock closes the race between the explicit
// write, sequence synchronization, and concurrent auto-ID inserts.
func (s *SQLStore) lockPostgresExplicitIDTable(ctx context.Context, tx *sql.Tx, table string) error {
	if !s.IsPostgres() {
		return nil
	}

	var query string
	switch table {
	case "channels":
		query = "LOCK TABLE channels IN SHARE ROW EXCLUSIVE MODE"
	case "auth_tokens":
		query = "LOCK TABLE auth_tokens IN SHARE ROW EXCLUSIVE MODE"
	default:
		return fmt.Errorf("unsupported explicit-id table: %s", table)
	}

	if _, err := tx.ExecContext(ctx, query); err != nil {
		return fmt.Errorf("lock %s for explicit id: %w", table, err)
	}
	return nil
}

// syncPostgresIDSequence advances an explicit-ID table's sequence without ever
// moving it backward. The caller must hold lockPostgresExplicitIDTable's lock.
func (s *SQLStore) syncPostgresIDSequence(ctx context.Context, tx *sql.Tx, table string) error {
	if !s.IsPostgres() {
		return nil
	}

	var query string
	switch table {
	case "channels":
		query = `
			SELECT setval(
				pg_get_serial_sequence('channels', 'id'),
				GREATEST(COALESCE(MAX(id), 1), nextval(pg_get_serial_sequence('channels', 'id'))),
				true
			)
			FROM channels`
	case "auth_tokens":
		query = `
			SELECT setval(
				pg_get_serial_sequence('auth_tokens', 'id'),
				GREATEST(COALESCE(MAX(id), 1), nextval(pg_get_serial_sequence('auth_tokens', 'id'))),
				true
			)
			FROM auth_tokens`
	default:
		return fmt.Errorf("unsupported explicit-id table: %s", table)
	}

	var sequenceValue int64
	if err := tx.QueryRowContext(ctx, query).Scan(&sequenceValue); err != nil {
		return fmt.Errorf("sync %s id sequence: %w", table, err)
	}
	return nil
}

func (s *SQLStore) withPostgresExplicitIDTx(ctx context.Context, table string, fn func(*sql.Tx) error) error {
	return s.WithTransaction(ctx, func(tx *sql.Tx) error {
		if err := s.lockPostgresExplicitIDTable(ctx, tx, table); err != nil {
			return err
		}
		if err := fn(tx); err != nil {
			return err
		}
		return s.syncPostgresIDSequence(ctx, tx, table)
	})
}
