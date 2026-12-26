package sql

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"ccLoad/internal/model"
)

// GetSetting 获取单个配置项
func (s *SQLStore) GetSetting(ctx context.Context, key string) (*model.SystemSetting, error) {
	k, v := s.quoteIdent("key"), s.quoteIdent("value")
	row := s.QueryRowContext(ctx, `
		SELECT `+k+`, `+v+`, value_type, description, default_value, updated_at
		FROM system_settings
		WHERE `+k+` = ?
	`, key)

	var setting model.SystemSetting
	if err := row.Scan(&setting.Key, &setting.Value, &setting.ValueType, &setting.Description, &setting.DefaultValue, &setting.UpdatedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, model.ErrSettingNotFound
		}
		return nil, fmt.Errorf("query setting: %w", err)
	}

	return &setting, nil
}

// ListAllSettings 获取所有配置项
func (s *SQLStore) ListAllSettings(ctx context.Context) ([]*model.SystemSetting, error) {
	k, v := s.quoteIdent("key"), s.quoteIdent("value")
	rows, err := s.QueryContext(ctx, `
		SELECT `+k+`, `+v+`, value_type, description, default_value, updated_at
		FROM system_settings
		ORDER BY `+k+` ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("query all settings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var settings []*model.SystemSetting
	for rows.Next() {
		var setting model.SystemSetting
		if err := rows.Scan(&setting.Key, &setting.Value, &setting.ValueType, &setting.Description, &setting.DefaultValue, &setting.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan setting: %w", err)
		}
		settings = append(settings, &setting)
	}

	return settings, rows.Err()
}

// UpdateSetting 更新配置项(仅更新value和updated_at)
func (s *SQLStore) UpdateSetting(ctx context.Context, key, value string) error {
	now := timeToUnix(time.Now())
	k, v := s.quoteIdent("key"), s.quoteIdent("value")

	result, err := s.ExecContext(ctx, `
		UPDATE system_settings
		SET `+v+` = ?, updated_at = ?
		WHERE `+k+` = ?
	`, value, now, key)
	if err != nil {
		return fmt.Errorf("update setting: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check rows affected: %w", err)
	}
	if rows == 0 {
		return model.ErrSettingNotFound
	}

	return nil
}

// BatchUpdateSettings 批量更新配置项(事务保护)
func (s *SQLStore) BatchUpdateSettings(ctx context.Context, updates map[string]string) error {
	return s.WithTransaction(ctx, func(tx *sql.Tx) error {
		now := timeToUnix(time.Now())
		k, v := s.quoteIdent("key"), s.quoteIdent("value")

		stmt, err := s.prepareTx(ctx, tx, `
			UPDATE system_settings
			SET `+v+` = ?, updated_at = ?
			WHERE `+k+` = ?
		`)
		if err != nil {
			return fmt.Errorf("prepare statement: %w", err)
		}
		defer func() { _ = stmt.Close() }()

		for key, value := range updates {
			result, err := stmt.ExecContext(ctx, value, now, key)
			if err != nil {
				return fmt.Errorf("update setting %s: %w", key, err)
			}

			rows, err := result.RowsAffected()
			if err != nil {
				return fmt.Errorf("check rows affected for %s: %w", key, err)
			}
			if rows == 0 {
				return model.ErrSettingNotFound
			}
		}

		return nil
	})
}

/**
 * @brief 仅当设置仍为读到的旧值时更新，防止恢复码并发重复消费。
 * @param ctx 数据库操作上下文
 * @param key 内部设置名
 * @param old 预期旧值
 * @param value 新值
 * @return 更新成功为真，设置已变化或不存在为假
 * @return 更新或读取影响行数失败时返回数据库错误
 */
func (s *SQLStore) CompareAndSwapSetting(ctx context.Context, key, old, value string) (bool, error) {
	k, v := s.quoteIdent("key"), s.quoteIdent("value")
	result, err := s.ExecContext(ctx, `UPDATE system_settings SET `+v+`=?,updated_at=? WHERE `+k+`=? AND `+v+`=?`, value, timeToUnix(time.Now()), key, old)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}
