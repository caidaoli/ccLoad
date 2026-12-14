package storage

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"sync"

	"modernc.org/sqlite"
)

/**
 * @brief 测试内存库复用的驱动连接池
 * @details race 插桩下，SQLite 新连接首次执行 SQL 要解析整套表结构，每条 SQL 还要逐条预编译，
 *          二者是测试的主要数据库开销。测试库关闭时连接恢复成迁移后的模板状态再回池，
 *          下一个测试库直接复用已解析的表结构和已预编译的语句。
 *          每个测试库仍是独立的 *sql.DB，关闭后旧句柄上的迟到操作照常失败，不会写进下一个测试库。
 */
var sqliteMemoryPool struct {
	mu   sync.Mutex          ///< 保护 idle
	idle []*pooledSQLiteConn ///< 已复位、可交给下一个测试库的连接
}

/**
 * @brief 测试内存库共用的 modernc 连接器
 */
var sqliteMemoryBaseConnector = sync.OnceValues(func() (driver.Connector, error) {
	return sqlite.NewConnector(buildSQLiteDSN(":memory:"))
})

/**
 * @brief 复位后表结构与模板不一致，连接不能再复用
 */
var errSQLiteSchemaChanged = errors.New("测试库表结构已被修改")

/**
 * @brief 连接池依赖的 modernc 连接能力
 */
type sqliteDriverConn interface {
	driver.Conn
	driver.ConnPrepareContext
	driver.ConnBeginTx
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
	Deserialize(data []byte) error
}

/**
 * @brief 连接池依赖的 modernc 预编译语句能力
 */
type sqliteDriverStmt interface {
	driver.Stmt
	driver.StmtExecContext
	driver.StmtQueryContext
}

/**
 * @brief 测试内存库连接器：优先复用池中已复位的连接，否则从模板快照新建
 */
type sqliteMemoryConnector struct {
	base driver.Connector ///< 新建连接用的 modernc 连接器
}

/**
 * @brief 取出池中连接或新建连接
 * @param ctx 新建连接时的上下文
 * @return 处于模板状态的驱动连接
 * @return 新建连接、恢复模板或建立快照失败时返回错误
 * @note 并发安全
 */
func (c sqliteMemoryConnector) Connect(ctx context.Context) (driver.Conn, error) {
	sqliteMemoryPool.mu.Lock()
	if n := len(sqliteMemoryPool.idle); n > 0 {
		conn := sqliteMemoryPool.idle[n-1]
		sqliteMemoryPool.idle = sqliteMemoryPool.idle[:n-1]
		sqliteMemoryPool.mu.Unlock()
		return conn, nil
	}
	sqliteMemoryPool.mu.Unlock()
	return newPooledSQLiteConn(ctx, c.base)
}

/**
 * @brief 返回底层 modernc 驱动
 * @return modernc 驱动
 */
func (c sqliteMemoryConnector) Driver() driver.Driver {
	return c.base.Driver()
}

/**
 * @brief 可回池复用的测试内存库驱动连接
 * @note database/sql 保证同一连接不被并发使用；跨测试库交接经由 sqliteMemoryPool.mu
 */
type pooledSQLiteConn struct {
	sqliteDriverConn                                ///< modernc 驱动连接
	idleStmts        map[string][]*pooledSQLiteStmt ///< 已预编译且无人持有的语句，按 SQL 文本分组
	resetSQL         []string                       ///< 恢复模板数据的语句，在同一事务内依次执行
	schemaVersion    int64                          ///< 模板的 schema_version，复位时用于发现被修改的表结构
}

/**
 * @brief 新建连接，恢复迁移后的模板并快照种子数据
 * @param ctx 建连与快照上下文
 * @param base modernc 连接器
 * @return 处于模板状态的连接
 * @return 模板生成、建连、恢复或快照失败时返回错误
 * @details 迁移会写入 system_settings、schema_migrations 等种子行，复位时需从 temp 快照回填，
 *          sqlite_stat* 是查询规划统计，保持模板原样。
 */
func newPooledSQLiteConn(ctx context.Context, base driver.Connector) (*pooledSQLiteConn, error) {
	data, err := sqliteTestTemplate()
	if err != nil {
		return nil, err
	}
	raw, err := base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	conn, ok := raw.(sqliteDriverConn)
	if !ok {
		_ = raw.Close()
		return nil, fmt.Errorf("SQLite 驱动连接 %T 不支持测试连接池", raw)
	}
	if err := conn.Deserialize(data); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("恢复 SQLite 测试库: %w", err)
	}
	c := &pooledSQLiteConn{sqliteDriverConn: conn, idleStmts: make(map[string][]*pooledSQLiteStmt)}
	if err := c.snapshotTemplate(ctx); err != nil {
		_ = c.discard()
		return nil, fmt.Errorf("快照 SQLite 测试库: %w", err)
	}
	return c, nil
}

/**
 * @brief 记录模板表结构版本，并为有种子行的表建立 temp 快照与复位语句
 * @param ctx 查询上下文
 * @return 查询或建快照失败时返回错误
 */
func (c *pooledSQLiteConn) snapshotTemplate(ctx context.Context) error {
	version, err := c.queryColumn(ctx, "PRAGMA main.schema_version")
	if err != nil {
		return err
	}
	c.schemaVersion = version[0].(int64)
	tables, err := c.queryColumn(ctx, `SELECT name FROM main.sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite\_stat%' ESCAPE '\'`)
	if err != nil {
		return err
	}
	for _, table := range tables {
		name := `"` + table.(string) + `"`
		c.resetSQL = append(c.resetSQL, "DELETE FROM main."+name)
		seeded, err := c.queryColumn(ctx, "SELECT EXISTS (SELECT 1 FROM main."+name+")")
		if err != nil {
			return err
		}
		if seeded[0].(int64) == 0 {
			continue
		}
		snapshot := `temp."seed_` + table.(string) + `"`
		if err := c.exec(ctx, "CREATE TABLE "+snapshot+" AS SELECT * FROM main."+name); err != nil {
			return err
		}
		c.resetSQL = append(c.resetSQL, "INSERT INTO main."+name+" SELECT * FROM "+snapshot)
	}
	return nil
}

/**
 * @brief 复用空闲的同文本语句，否则预编译新语句
 * @param ctx 预编译上下文
 * @param query SQL 文本
 * @return 由调用方独占、Close 后回到空闲列表的语句
 * @return 预编译失败时返回驱动错误
 * @details 每条语句同一时刻只交给一个持有者，嵌套执行同一 SQL 时会另行预编译，不共享游标。
 */
func (c *pooledSQLiteConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if idle := c.idleStmts[query]; len(idle) > 0 {
		c.idleStmts[query] = idle[:len(idle)-1]
		return idle[len(idle)-1], nil
	}
	raw, err := c.sqliteDriverConn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	stmt, ok := raw.(sqliteDriverStmt)
	if !ok {
		_ = raw.Close()
		return nil, fmt.Errorf("SQLite 驱动语句 %T 不支持测试连接池", raw)
	}
	return &pooledSQLiteStmt{sqliteDriverStmt: stmt, conn: c, query: query}, nil
}

/**
 * @brief 无上下文的预编译入口
 * @param query SQL 文本
 * @return 同 PrepareContext
 * @return 同 PrepareContext
 */
func (c *pooledSQLiteConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

/**
 * @brief 测试库关闭时把连接恢复成模板状态并放回池中
 * @return 复位失败时真正关闭连接的错误；复位成功返回 nil
 * @details 测试改过表结构或留下未结束的事务时复位失败，连接直接丢弃。
 */
func (c *pooledSQLiteConn) Close() error {
	if err := c.reset(context.Background()); err != nil {
		return c.discard()
	}
	sqliteMemoryPool.mu.Lock()
	sqliteMemoryPool.idle = append(sqliteMemoryPool.idle, c)
	sqliteMemoryPool.mu.Unlock()
	return nil
}

/**
 * @brief 校验表结构未变，并在一个事务内清空数据、回填种子行
 * @param ctx 执行上下文
 * @return 表结构被修改时返回 errSQLiteSchemaChanged；开启、执行或提交事务失败时返回驱动错误
 */
func (c *pooledSQLiteConn) reset(ctx context.Context) error {
	version, err := c.queryColumn(ctx, "PRAGMA main.schema_version")
	if err != nil {
		return err
	}
	if version[0].(int64) != c.schemaVersion {
		return errSQLiteSchemaChanged
	}
	tx, err := c.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		return err
	}
	for _, query := range c.resetSQL {
		if err := c.exec(ctx, query); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

/**
 * @brief 关闭空闲语句与底层连接，不再回池
 * @return 底层连接关闭失败时的驱动错误
 */
func (c *pooledSQLiteConn) discard() error {
	for _, stmts := range c.idleStmts {
		for _, stmt := range stmts {
			_ = stmt.sqliteDriverStmt.Close()
		}
	}
	return c.sqliteDriverConn.Close()
}

/**
 * @brief 用池化语句执行无参数 SQL
 * @param ctx 执行上下文
 * @param query SQL 文本
 * @return 预编译或执行失败时的驱动错误
 */
func (c *pooledSQLiteConn) exec(ctx context.Context, query string) error {
	stmt, err := c.PrepareContext(ctx, query)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	_, err = stmt.(sqliteDriverStmt).ExecContext(ctx, nil)
	return err
}

/**
 * @brief 用池化语句读取无参数查询的第一列
 * @param ctx 查询上下文
 * @param query SQL 文本
 * @return 各行第一列的值
 * @return 预编译、执行或读取失败时的驱动错误
 */
func (c *pooledSQLiteConn) queryColumn(ctx context.Context, query string) ([]driver.Value, error) {
	stmt, err := c.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close() }()
	rows, err := stmt.(sqliteDriverStmt).QueryContext(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var values []driver.Value
	dest := make([]driver.Value, len(rows.Columns()))
	for {
		if err := rows.Next(dest); err != nil {
			if errors.Is(err, io.EOF) {
				return values, nil
			}
			return nil, err
		}
		values = append(values, dest[0])
	}
}

/**
 * @brief 归属某个池化连接、可跨测试库复用的预编译语句
 */
type pooledSQLiteStmt struct {
	sqliteDriverStmt                   ///< modernc 预编译语句
	conn             *pooledSQLiteConn ///< 所属连接
	query            string            ///< SQL 文本，回收时的分组键
}

/**
 * @brief 把语句放回所属连接的空闲列表，不释放 SQLite 句柄
 * @return 总是 nil
 * @note database/sql 在结果集关闭后才回收语句，此时 modernc 已复位游标
 */
func (s *pooledSQLiteStmt) Close() error {
	s.conn.idleStmts[s.query] = append(s.conn.idleStmts[s.query], s)
	return nil
}
