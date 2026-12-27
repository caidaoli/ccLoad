package sql

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"ccLoad/internal/config"
	"ccLoad/internal/model"
)

// CreateWebSession persists a hashed role-aware browser session.
func (s *SQLStore) CreateWebSession(ctx context.Context, token string, session model.WebSession) error {
	tokenHash := model.HashToken(token)
	query := `
		REPLACE INTO web_sessions (token_hash, role, auth_token_id, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?)`
	if s.supportsONConflict() {
		query = `
			INSERT INTO web_sessions (token_hash, role, auth_token_id, expires_at, created_at)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(token_hash) DO UPDATE SET
				role = excluded.role,
				auth_token_id = excluded.auth_token_id,
				expires_at = excluded.expires_at,
				created_at = excluded.created_at`
	}
	_, err := s.ExecContext(ctx, query,
		tokenHash, session.Role, session.AuthTokenID, timeToUnix(session.ExpiresAt), timeToUnix(time.Now()))
	return err
}

// GetWebSession retrieves a browser session by its plaintext bearer value.
func (s *SQLStore) GetWebSession(ctx context.Context, token string) (model.WebSession, bool, error) {
	tokenHash := model.HashToken(token)
	var session model.WebSession
	var expiresUnix int64
	err := s.QueryRowContext(ctx, `
		SELECT token_hash, role, auth_token_id, expires_at, family_id
		FROM web_sessions
		WHERE token_hash = ?
	`, tokenHash).Scan(&session.TokenHash, &session.Role, &session.AuthTokenID, &expiresUnix, &session.FamilyID)
	if errors.Is(err, sql.ErrNoRows) {
		return model.WebSession{}, false, nil
	}
	if err != nil {
		return model.WebSession{}, false, err
	}
	session.ExpiresAt = unixToTime(expiresUnix)
	return session, true, nil
}

// DeleteWebSession deletes a browser session by its plaintext bearer value.
func (s *SQLStore) DeleteWebSession(ctx context.Context, token string) error {
	_, err := s.ExecContext(ctx, `DELETE FROM web_sessions WHERE token_hash = ?`, model.HashToken(token))
	return err
}

// DeleteWebSessionsByAuthTokenID irreversibly revokes browser sessions for an API token.
func (s *SQLStore) DeleteWebSessionsByAuthTokenID(ctx context.Context, authTokenID int64) error {
	_, err := s.ExecContext(ctx, `DELETE FROM web_sessions WHERE auth_token_id = ?`, authTokenID)
	return err
}

// CleanExpiredWebSessions deletes expired browser sessions.
func (s *SQLStore) CleanExpiredWebSessions(ctx context.Context) error {
	_, err := s.ExecContext(ctx, `DELETE FROM web_sessions WHERE expires_at < ?`, timeToUnix(time.Now()))
	return err
}

// LoadWebSessions loads all unexpired browser sessions keyed by token hash.
func (s *SQLStore) LoadWebSessions(ctx context.Context) (map[string]model.WebSession, error) {
	rows, err := s.QueryContext(ctx, `
		SELECT token_hash, role, auth_token_id, expires_at, family_id
		FROM web_sessions
		WHERE expires_at > ? AND role IN ('admin','api_token')
	`, timeToUnix(time.Now()))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	sessions := make(map[string]model.WebSession)
	for rows.Next() {
		var session model.WebSession
		var expiresUnix int64
		if err := rows.Scan(&session.TokenHash, &session.Role, &session.AuthTokenID, &expiresUnix, &session.FamilyID); err != nil {
			return nil, err
		}
		session.ExpiresAt = unixToTime(expiresUnix)
		sessions[session.TokenHash] = session
	}
	return sessions, rows.Err()
}

/**
 * @brief 串行提交管理员会话的签发、轮换和吊销，避免吊销语句的快照漏掉并发轮换的新记录。
 * @param ctx 数据库操作上下文
 * @param fn 在事务内执行的会话操作
 * @return 加锁、执行或提交失败时返回数据库错误
 * @note MySQL 和 PostgreSQL 锁定迁移预置的管理员设置行，SQLite 由写事务串行化。
 */
func (s *SQLStore) withAdminSessionTx(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.WithTransaction(ctx, func(tx *sql.Tx) error {
		if s.supportsRowLock() {
			var one int
			query := `SELECT 1 FROM system_settings WHERE ` + s.quoteIdent("key") + ` = ? FOR UPDATE`
			if err := s.queryRowTx(ctx, tx, query, config.AdminPasswordHashSettingKey).Scan(&one); err != nil {
				return err
			}
		}
		return fn(tx)
	})
}

/**
 * @brief 首次签发或原子轮换管理员会话；复用时提交整族删除
 * @param ctx 数据库操作上下文
 * @param previous 旧刷新摘要，首次签发为空
 * @param access 新访问摘要
 * @param refresh 新刷新摘要
 * @param accessUntil 访问期限
 * @param refreshUntil 首次签发时的整族期限
 * @param client 本次登录或续期的客户端
 * @return 新会话，拒绝时仅复用场景返回族标识
 * @return 事务失败时返回数据库错误
 */
func (s *SQLStore) RotateAdminSession(ctx context.Context, previous, access, refresh string, accessUntil, refreshUntil time.Time, client model.SessionClient) (model.WebSession, error) {
	var session model.WebSession
	err := s.withAdminSessionTx(ctx, func(tx *sql.Tx) error {
		session = model.WebSession{}
		now := time.Now().Unix()
		family, deadline := access, refreshUntil.Unix()
		if previous != "" {
			result, err := s.execTx(ctx, tx, `UPDATE web_sessions SET role='used' WHERE token_hash=? AND role='refresh' AND expires_at>?`, previous, now)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			err = s.queryRowTx(ctx, tx, `SELECT family_id, expires_at FROM web_sessions WHERE token_hash=? AND role='used'`, previous).Scan(&family, &deadline)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			session.FamilyID = family
			if n == 0 {
				_, err = s.execTx(ctx, tx, `DELETE FROM web_sessions WHERE family_id=?`, family)
				return err
			}
			if _, err = s.execTx(ctx, tx, `DELETE FROM web_sessions WHERE family_id=? AND role='admin'`, family); err != nil {
				return err
			}
		}
		expiry := min(accessUntil.Unix(), deadline)
		_, err := s.execTx(ctx, tx, `INSERT INTO web_sessions (token_hash,role,family_id,expires_at,created_at,client_ip,user_agent) VALUES (?,'admin',?,?,?,'',''),(?,'refresh',?,?,?,?,?)`, access, family, expiry, now, refresh, family, deadline, now, client.IP, client.UserAgent)
		session = model.WebSession{Role: model.WebRoleAdmin, TokenHash: access, FamilyID: family, ExpiresAt: unixToTime(expiry)}
		return err
	})
	return session, err
}

/**
 * @brief 列出未到期的管理员会话族，最近续期的在前
 * @param ctx 数据库操作上下文
 * @return 有效会话族，没有时为空切片
 * @return 查询失败时返回数据库错误
 * @details 每个有效会话族恰有一条 refresh 记录，其创建时间即最近续期时刻。
 */
func (s *SQLStore) ListAdminSessions(ctx context.Context) ([]model.AdminSession, error) {
	rows, err := s.QueryContext(ctx, `
		SELECT family_id, client_ip, user_agent, created_at, expires_at
		FROM web_sessions
		WHERE role = 'refresh' AND expires_at > ?
		ORDER BY created_at DESC, family_id
	`, timeToUnix(time.Now()))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	sessions := []model.AdminSession{}
	for rows.Next() {
		var session model.AdminSession
		var renewedUnix, expiresUnix int64
		if err := rows.Scan(&session.FamilyID, &session.Client.IP, &session.Client.UserAgent, &renewedUnix, &expiresUnix); err != nil {
			return nil, err
		}
		session.RenewedAt = unixToTime(renewedUnix)
		session.ExpiresAt = unixToTime(expiresUnix)
		sessions = append(sessions, session)
	}
	return sessions, rows.Err()
}

/**
 * @brief 删除管理员访问、刷新和已消费记录
 * @param ctx 数据库操作上下文
 * @param family 会话族，空值表示全部管理员会话
 * @return 已吊销的管理员会话族，供授权流程取消在途操作
 * @return 删除失败时返回数据库错误
 */
func (s *SQLStore) RevokeAdminSessions(ctx context.Context, family string) ([]string, error) {
	const query = `DELETE FROM web_sessions WHERE role IN ('admin','refresh','used')`
	var revoked []string
	err := s.withAdminSessionTx(ctx, func(tx *sql.Tx) error {
		revoked = nil
		if family != "" {
			result, err := s.execTx(ctx, tx, query+` AND family_id=?`, family)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if n > 0 {
				revoked = []string{family}
			}
			return err
		}
		rows, err := s.queryTx(ctx, tx, `SELECT family_id FROM web_sessions WHERE role='refresh'`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			revoked = append(revoked, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		_, err = s.execTx(ctx, tx, query)
		return err
	})
	return revoked, err
}
