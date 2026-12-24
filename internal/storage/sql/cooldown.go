package sql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/util"
)

// ==================== 渠道级冷却方法（操作 channels 表内联字段）====================

// ConfigureCooldown 原子替换当前存储实例的冷却策略。
func (s *SQLStore) ConfigureCooldown(settings util.CooldownSettings) {
	s.cooldownPolicy.Store(util.NewCooldownPolicy(settings))
}

func (s *SQLStore) calculateBackoffDuration(
	prevMs int64,
	until time.Time,
	now time.Time,
	statusCode *int,
) time.Duration {
	if policy := s.cooldownPolicy.Load(); policy != nil {
		return policy.CalculateBackoffDuration(prevMs, until, now, statusCode)
	}
	return util.CalculateBackoffDuration(prevMs, until, now, statusCode)
}

func (s *SQLStore) cooldownSelectLockClause() string {
	if s.supportsRowLock() {
		return " FOR UPDATE"
	}
	return ""
}

/**
 * @brief 使用现有指数退避策略增加渠道冷却。
 * @param ctx 存储操作上下文。
 * @param channelID 目标渠道 ID。
 * @param now 冷却起算时间。
 * @param statusCode 退避策略使用的状态码。
 * @return 写入的冷却时长。
 * @return 渠道不存在或存储失败时返回错误。
 */
func (s *SQLStore) BumpChannelCooldown(ctx context.Context, channelID int64, now time.Time, statusCode int) (time.Duration, error) {
	return s.applyChannelCooldown(ctx, channelID, "", "", now, statusCode, 0)
}

/**
 * @brief 仅对仍启用且认证类型与凭证原文都匹配的渠道应用冷却。
 * @param ctx 存储操作上下文。
 * @param channelID 目标渠道 ID。
 * @param expectedAuthType 失败凭证的 OAuth 类型。
 * @param expectedCredential 与持久化原文匹配的凭证快照。
 * @param now 冷却起算时间。
 * @param statusCode 退避策略使用的状态码。
 * @param duration 固定冷却时长，零值使用指数退避。
 * @return 写入的冷却时长；渠道或凭证不匹配时为零。
 * @return 参数无效或存储失败时返回错误。
 */
func (s *SQLStore) CooldownChannelIfOAuthCredential(ctx context.Context, channelID int64, expectedAuthType, expectedCredential string, now time.Time, statusCode int, duration time.Duration) (time.Duration, error) {
	authType := model.NormalizeAuthType(expectedAuthType)
	if authType == "" || model.UsesAPIKeyCredentials(authType) {
		return 0, errors.New("invalid expected OAuth type")
	}
	return s.applyChannelCooldown(ctx, channelID, authType, expectedCredential, now, statusCode, duration)
}

/**
 * @brief 锁定渠道行后计算并写入冷却，OAuth 写入在同一事务核对凭证。
 * @param ctx 存储操作上下文。
 * @param channelID 目标渠道 ID。
 * @param authType 已归一的 OAuth 类型，空字符串允许普通渠道退避。
 * @param expectedCredential 条件写入时必须匹配的凭证原文。
 * @param now 冷却起算时间。
 * @param statusCode 退避策略使用的状态码。
 * @param duration 固定冷却时长，零值使用历史状态计算退避。
 * @return 写入的冷却时长；OAuth 条件不匹配时为零。
 * @return 普通渠道不存在或存储失败时返回错误。
 */
func (s *SQLStore) applyChannelCooldown(ctx context.Context, channelID int64, authType, expectedCredential string, now time.Time, statusCode int, duration time.Duration) (time.Duration, error) {
	fields := "cooldown_until, cooldown_duration_ms"
	if authType != "" {
		fields += ", enabled, auth_type, COALESCE(oauth_credential, '')"
	}
	query := "SELECT " + fields + " FROM channels WHERE id = ?" + s.cooldownSelectLockClause()
	var nextDuration time.Duration
	err := s.WithTransaction(ctx, func(tx *sql.Tx) error {
		nextDuration = 0
		var enabled bool
		var currentAuthType, currentCredential string
		var cooldownUntil, cooldownDurationMs int64
		dest := []any{&cooldownUntil, &cooldownDurationMs}
		if authType != "" {
			dest = append(dest, &enabled, &currentAuthType, &currentCredential)
		}
		err := s.queryRowTx(ctx, tx, query, channelID).Scan(dest...)

		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				if authType != "" {
					return nil
				}
				return errors.New("channel not found")
			}
			return fmt.Errorf("query channel cooldown: %w", err)
		}
		if authType != "" && (!enabled || currentAuthType != authType || currentCredential != expectedCredential) {
			return nil
		}

		nextDuration = duration
		if nextDuration == 0 {
			nextDuration = s.calculateBackoffDuration(cooldownDurationMs, unixToTime(cooldownUntil), now, &statusCode)
		}
		_, err = s.execTx(ctx, tx, `
			UPDATE channels
			SET cooldown_until = ?, cooldown_duration_ms = ?, updated_at = ?
			WHERE id = ?
		`, timeToUnix(now.Add(nextDuration)), int64(nextDuration/time.Millisecond), timeToUnix(now), channelID)

		if err != nil {
			return fmt.Errorf("update channel cooldown: %w", err)
		}

		return nil
	})

	if err != nil {
		return 0, err
	}
	return nextDuration, nil
}

/**
 * @brief 清除渠道冷却，没有冷却记录时不写入。
 * @param ctx 存储操作上下文。
 * @param channelID 目标渠道 ID。
 * @return 实际清除了冷却时为 true，本来没有冷却时为 false。
 * @return 数据库操作失败时返回错误。
 */
func (s *SQLStore) ResetChannelCooldown(ctx context.Context, channelID int64) (bool, error) {
	result, err := s.ExecContext(ctx, `
		UPDATE channels
		SET cooldown_until = 0, cooldown_duration_ms = 0, updated_at = ?
		WHERE id = ? AND cooldown_until > 0
	`, timeToUnix(time.Now()), channelID)

	if err != nil {
		return false, fmt.Errorf("reset channel cooldown: %w", err)
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// ResetAllCooldowns 原子清除指定渠道的渠道、Key 和模型冷却状态。
func (s *SQLStore) ResetAllCooldowns(ctx context.Context, channelID int64) error {
	now := timeToUnix(time.Now())

	return s.WithTransaction(ctx, func(tx *sql.Tx) error {
		if _, err := s.execTx(ctx, tx, `
			UPDATE channels
			SET cooldown_until = 0, cooldown_duration_ms = 0, updated_at = ?
			WHERE id = ? AND (cooldown_until > 0 OR cooldown_duration_ms > 0)
		`, now, channelID); err != nil {
			return fmt.Errorf("reset channel cooldown: %w", err)
		}

		if _, err := s.execTx(ctx, tx, `
			UPDATE api_keys
			SET cooldown_until = 0, cooldown_duration_ms = 0, updated_at = ?
			WHERE channel_id = ? AND (cooldown_until > 0 OR cooldown_duration_ms > 0)
		`, now, channelID); err != nil {
			return fmt.Errorf("reset key cooldowns: %w", err)
		}

		if _, err := s.execTx(ctx, tx, `
			DELETE FROM channel_model_cooldowns
			WHERE channel_id = ?
		`, channelID); err != nil {
			return fmt.Errorf("reset model cooldowns: %w", err)
		}

		return nil
	})
}

// SetChannelCooldown 设置渠道冷却（手动设置冷却时间）
func (s *SQLStore) SetChannelCooldown(ctx context.Context, channelID int64, until time.Time) error {
	now := time.Now()
	durationMs := util.CalculateCooldownDuration(until, now)

	_, err := s.ExecContext(ctx, `
		UPDATE channels
		SET cooldown_until = ?, cooldown_duration_ms = ?, updated_at = ?
		WHERE id = ?
	`, timeToUnix(until), durationMs, timeToUnix(now), channelID)

	if err != nil {
		return fmt.Errorf("set channel cooldown: %w", err)
	}

	return nil
}

// GetAllChannelCooldowns 批量查询所有渠道冷却状态（从 channels 表读取）
func (s *SQLStore) GetAllChannelCooldowns(ctx context.Context) (map[int64]time.Time, error) {
	now := timeToUnix(time.Now())
	query := `SELECT id, cooldown_until FROM channels WHERE cooldown_until > ?`

	rows, err := s.QueryContext(ctx, query, now)
	if err != nil {
		return nil, fmt.Errorf("query all channel cooldowns: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := make(map[int64]time.Time)
	for rows.Next() {
		var channelID int64
		var until int64

		if err := rows.Scan(&channelID, &until); err != nil {
			return nil, fmt.Errorf("scan channel cooldown: %w", err)
		}

		result[channelID] = unixToTime(until)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate channel cooldowns: %w", err)
	}

	return result, nil
}

// ==================== 模型级冷却机制（channel_id + 实际上游模型）====================

/**
 * @brief 模型冷却 upsert 共享的插入列及其顺序。
 */
const modelCooldownInsert = `
	INSERT INTO channel_model_cooldowns
		(channel_id, model, cooldown_until, cooldown_duration_ms, updated_at)
	VALUES `

func normalizeCooldownModel(model string) (string, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return "", errors.New("model is empty")
	}
	if strings.ContainsAny(model, "\x00\r\n") {
		return "", errors.New("model contains illegal characters")
	}
	return model, nil
}

/**
 * @brief 使用当前存储的公共策略递增模型冷却。
 * @param ctx 存储上下文。
 * @param channelID 渠道 ID。
 * @param model 非空模型键。
 * @param now 故障发生时间。
 * @param statusCode 上游状态码。
 * @return 新冷却时长；失败返回零值。
 * @return 模型非法、取消或事务失败时返回错误，否则 nil。
 */
func (s *SQLStore) BumpModelCooldown(
	ctx context.Context,
	channelID int64,
	model string,
	now time.Time,
	statusCode int,
) (time.Duration, error) {
	model, err := normalizeCooldownModel(model)
	if err != nil {
		return 0, err
	}

	var nextDuration time.Duration
	err = s.WithTransaction(ctx, func(tx *sql.Tx) error {
		var err error
		nextDuration, err = s.bumpModelCooldownTx(ctx, tx, channelID, model, now, statusCode)
		return err
	})
	return nextDuration, err
}

/**
 * @brief 在调用方事务内使用存储生效策略递增模型冷却。
 * @param ctx 数据库操作上下文。
 * @param tx 调用方持有的事务。
 * @param channelID 目标渠道 ID。
 * @param model 已归一的模型键。
 * @param now 本次错误时间。
 * @param statusCode 已归一的上游状态码。
 * @return 本次写入的持续时间，失败时为零值。
 * @return 查询或写入失败时返回错误。
 * @note 调用方负责事务提交及可选的身份校验。
 */
func (s *SQLStore) bumpModelCooldownTx(ctx context.Context, tx *sql.Tx, channelID int64, model string, now time.Time, statusCode int) (time.Duration, error) {
	var insertQuery string
	if s.supportsONConflict() {
		insertQuery = `
			INSERT INTO channel_model_cooldowns
				(channel_id, model, cooldown_until, cooldown_duration_ms, updated_at)
			VALUES (?, ?, 0, 0, ?)
			ON CONFLICT(channel_id, model) DO NOTHING
		`
	} else {
		insertQuery = `
			INSERT INTO channel_model_cooldowns
				(channel_id, model, cooldown_until, cooldown_duration_ms, updated_at)
			VALUES (?, ?, 0, 0, ?)
			ON DUPLICATE KEY UPDATE model = VALUES(model)
		`
	}
	if _, err := s.execTx(ctx, tx, insertQuery, channelID, model, timeToUnix(now)); err != nil {
		return 0, fmt.Errorf("ensure model cooldown: %w", err)
	}

	var cooldownUntil, cooldownDurationMs int64
	if err := s.queryRowTx(ctx, tx, `
		SELECT cooldown_until, cooldown_duration_ms
		FROM channel_model_cooldowns
		WHERE channel_id = ? AND model = ?
	`+s.cooldownSelectLockClause(), channelID, model).Scan(&cooldownUntil, &cooldownDurationMs); err != nil {
		return 0, fmt.Errorf("query model cooldown: %w", err)
	}

	nextDuration := s.calculateBackoffDuration(
		cooldownDurationMs,
		unixToTime(cooldownUntil),
		now,
		&statusCode,
	)
	newUntil := now.Add(nextDuration)
	if _, err := s.execTx(ctx, tx, `
		UPDATE channel_model_cooldowns
		SET cooldown_until = ?, cooldown_duration_ms = ?, updated_at = ?
		WHERE channel_id = ? AND model = ?
	`, timeToUnix(newUntil), int64(nextDuration/time.Millisecond), timeToUnix(now), channelID, model); err != nil {
		return 0, fmt.Errorf("update model cooldown: %w", err)
	}
	return nextDuration, nil
}

// GetAllModelCooldowns 批量查询未过期的模型冷却状态。
func (s *SQLStore) GetAllModelCooldowns(ctx context.Context) (map[int64]map[string]time.Time, error) {
	rows, err := s.QueryContext(ctx, `
		SELECT channel_id, model, cooldown_until
		FROM channel_model_cooldowns
		WHERE cooldown_until > ?
	`, timeToUnix(time.Now()))
	if err != nil {
		return nil, fmt.Errorf("query all model cooldowns: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := make(map[int64]map[string]time.Time)
	for rows.Next() {
		var channelID int64
		var model string
		var until int64
		if err := rows.Scan(&channelID, &model, &until); err != nil {
			return nil, fmt.Errorf("scan model cooldown: %w", err)
		}
		if result[channelID] == nil {
			result[channelID] = make(map[string]time.Time)
		}
		result[channelID][model] = unixToTime(until)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate model cooldowns: %w", err)
	}
	return result, nil
}

// SetModelCooldown 设置指定渠道的实际上游模型冷却截止时间。
func (s *SQLStore) SetModelCooldown(ctx context.Context, channelID int64, model string, until time.Time) error {
	query, args, err := s.modelCooldownUpsert(channelID, model, until)
	if err != nil {
		return err
	}
	if _, err := s.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("set model cooldown: %w", err)
	}
	return nil
}

/**
 * @brief 向同一渠道多个模型原子写入更晚的冷却截止时间。
 * @param ctx 存储操作上下文。
 * @param channelID 目标渠道 ID。
 * @param models 非空模型列表，按归一化后的名称排序并去重。
 * @param until 共用的冷却截止时间。
 * @return 模型名称无效、取消或数据库写入失败时返回错误，否则 nil。
 */
func (s *SQLStore) ExtendModelCooldowns(ctx context.Context, channelID int64, models []string, until time.Time) error {
	now := time.Now()
	untilUnix, nowUnix := timeToUnix(until), timeToUnix(now)
	durationMs := util.CalculateCooldownDuration(until, now)
	values := make([]string, len(models))
	args := make([]any, 0, 5*len(models))
	for i, model := range models {
		name, err := normalizeCooldownModel(model)
		if err != nil {
			return err
		}
		values[i] = "(?, ?, ?, ?, ?)"
		args = append(args, channelID, name, untilUnix, durationMs, nowUnix)
	}
	query := modelCooldownInsert + strings.Join(values, ", ")
	if s.supportsONConflict() {
		query += `
			ON CONFLICT(channel_id, model) DO UPDATE SET
				cooldown_until = excluded.cooldown_until,
				cooldown_duration_ms = excluded.cooldown_duration_ms,
				updated_at = excluded.updated_at
			WHERE channel_model_cooldowns.cooldown_until < excluded.cooldown_until`
	} else {
		// MySQL 从左到右更新，截止时间最后写入，确保前两个字段比较原值。
		query += `
			ON DUPLICATE KEY UPDATE
				cooldown_duration_ms = IF(cooldown_until < VALUES(cooldown_until), VALUES(cooldown_duration_ms), cooldown_duration_ms),
				updated_at = IF(cooldown_until < VALUES(cooldown_until), VALUES(updated_at), updated_at),
				cooldown_until = GREATEST(cooldown_until, VALUES(cooldown_until))`
	}
	if _, err := s.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("extend model cooldowns: %w", err)
	}
	return nil
}

/**
 * @brief 构造模型冷却 upsert，普通写入与凭证条件写入共用同一份方言 SQL。
 * @param channelID 冷却所属渠道 ID。
 * @param model 模型冷却键，会先归一化。
 * @param until 冷却截止时间。
 * @return 按当前方言选择的 upsert 语句。
 * @return 语句参数，持续时长与更新时间以调用时刻计算。
 * @return 模型键为空时返回 normalizeCooldownModel 的错误。
 */
func (s *SQLStore) modelCooldownUpsert(channelID int64, model string, until time.Time) (string, []any, error) {
	model, err := normalizeCooldownModel(model)
	if err != nil {
		return "", nil, err
	}
	now := time.Now()
	return s.modelCooldownUpsertSQL(), []any{channelID, model, timeToUnix(until), util.CalculateCooldownDuration(until, now), timeToUnix(now)}, nil
}

/**
 * @brief 构造普通模型和内部额度状态共用的冷却写入语句。
 * @return 适配当前数据库方言的 upsert 语句。
 */
func (s *SQLStore) modelCooldownUpsertSQL() string {
	query := modelCooldownInsert + `(?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE
			cooldown_until = VALUES(cooldown_until),
			cooldown_duration_ms = VALUES(cooldown_duration_ms),
			updated_at = VALUES(updated_at)
	`
	if s.supportsONConflict() {
		query = modelCooldownInsert + `(?, ?, ?, ?, ?)
			ON CONFLICT(channel_id, model) DO UPDATE SET
				cooldown_until = excluded.cooldown_until,
				cooldown_duration_ms = excluded.cooldown_duration_ms,
				updated_at = excluded.updated_at
		`
	}
	return query
}

/**
 * @brief 清除模型冷却，没有冷却记录时不写入。
 * @param ctx 存储操作上下文。
 * @param channelID 目标渠道 ID。
 * @param model 模型冷却键。
 * @return 实际清除了冷却时为 true，本来没有冷却时为 false。
 * @return 数据库操作失败时返回错误；模型名称无效时也返回错误。
 */
func (s *SQLStore) ResetModelCooldown(ctx context.Context, channelID int64, model string) (bool, error) {
	model, err := normalizeCooldownModel(model)
	if err != nil {
		return false, err
	}
	result, err := s.ExecContext(ctx, `
		DELETE FROM channel_model_cooldowns
		WHERE channel_id = ? AND model = ?
	`, channelID, model)
	if err != nil {
		return false, fmt.Errorf("reset model cooldown: %w", err)
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// ==================== Key级别冷却机制（操作 api_keys 表内联字段）====================

// GetKeyCooldownUntil 查询指定Key的冷却截止时间（从 api_keys 表读取）
func (s *SQLStore) GetKeyCooldownUntil(ctx context.Context, configID int64, keyIndex int) (time.Time, bool) {
	var cooldownUntil int64
	err := s.QueryRowContext(ctx, `
		SELECT cooldown_until
		FROM api_keys
		WHERE channel_id = ? AND key_index = ?
	`, configID, keyIndex).Scan(&cooldownUntil)

	if err != nil {
		return time.Time{}, false
	}

	if cooldownUntil == 0 {
		return time.Time{}, false
	}

	return unixToTime(cooldownUntil), true
}

// GetAllKeyCooldowns 批量查询所有Key冷却状态（从 api_keys 表读取）
// 返回: map[channelID]map[keyIndex]cooldownUntil
func (s *SQLStore) GetAllKeyCooldowns(ctx context.Context) (map[int64]map[int]time.Time, error) {
	now := timeToUnix(time.Now())
	query := `SELECT channel_id, key_index, cooldown_until FROM api_keys WHERE cooldown_until > ? AND disabled = 0`

	rows, err := s.QueryContext(ctx, query, now)
	if err != nil {
		return nil, fmt.Errorf("query all key cooldowns: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := make(map[int64]map[int]time.Time)
	for rows.Next() {
		var channelID int64
		var keyIndex int
		var until int64

		if err := rows.Scan(&channelID, &keyIndex, &until); err != nil {
			return nil, fmt.Errorf("scan key cooldown: %w", err)
		}

		// 初始化渠道级map
		if result[channelID] == nil {
			result[channelID] = make(map[int]time.Time)
		}
		result[channelID][keyIndex] = unixToTime(until)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error: %w", err)
	}

	return result, nil
}

// BumpKeyCooldown Key 级冷却：使用统一 CooldownPolicy 指数退避。
func (s *SQLStore) BumpKeyCooldown(ctx context.Context, configID int64, keyIndex int, now time.Time, statusCode int) (time.Duration, error) {
	// 使用事务保护Read-Modify-Write操作,防止并发竞态
	// 问题场景:
	//   请求A: 读取duration=1000 → 计算新值=2000
	//   请求B: 读取duration=1000 → 计算新值=2000 (应该是4000!)
	//   请求A: 写入2000
	//   请求B: 写入2000 (覆盖A的更新,指数退避失效!)
	//
	// 修复后: 整个操作在事务中原子执行,避免Lost Update问题

	var nextDuration time.Duration

	err := s.WithTransaction(ctx, func(tx *sql.Tx) error {
		// 1. 读取当前冷却状态。MySQL 必须显式 FOR UPDATE 锁行，否则两个事务可读到同一旧值。
		var cooldownUntil, cooldownDurationMs int64
		err := s.queryRowTx(ctx, tx, `
			SELECT cooldown_until, cooldown_duration_ms
			FROM api_keys
			WHERE channel_id = ? AND key_index = ?
		`+s.cooldownSelectLockClause(), configID, keyIndex).Scan(&cooldownUntil, &cooldownDurationMs)

		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errors.New("api key not found")
			}
			return fmt.Errorf("query key cooldown: %w", err)
		}

		// 2. 计算新的冷却时间(指数退避)
		until := unixToTime(cooldownUntil)
		nextDuration = s.calculateBackoffDuration(cooldownDurationMs, until, now, &statusCode)
		newUntil := now.Add(nextDuration)

		// 3. 更新 api_keys 表(事务内)
		_, err = s.execTx(ctx, tx, `
			UPDATE api_keys
			SET cooldown_until = ?, cooldown_duration_ms = ?, updated_at = ?
			WHERE channel_id = ? AND key_index = ?
		`, timeToUnix(newUntil), int64(nextDuration/time.Millisecond), timeToUnix(now), configID, keyIndex)

		if err != nil {
			return fmt.Errorf("update key cooldown: %w", err)
		}

		return nil
	})

	return nextDuration, err
}

/**
 * @brief 记录 Key 的冷却期限，并发失败时保留较晚的恢复时间。
 * @param ctx 数据库操作上下文。
 * @param configID 渠道 ID。
 * @param keyIndex 当前 Key 的索引。
 * @param until 冷却截止时间。
 * @return 数据库更新失败时返回错误。
 */
func (s *SQLStore) SetKeyCooldown(ctx context.Context, configID int64, keyIndex int, until time.Time) error {
	now := time.Now()
	durationMs := util.CalculateCooldownDuration(until, now)
	deadline := timeToUnix(until)

	_, err := s.ExecContext(ctx, `
		UPDATE api_keys
		SET cooldown_until = ?, cooldown_duration_ms = ?, updated_at = ?
		WHERE channel_id = ? AND key_index = ? AND cooldown_until < ?
	`, deadline, durationMs, timeToUnix(now), configID, keyIndex, deadline)

	return err
}

/**
 * @brief 清除 Key 冷却，没有冷却记录时不写入。
 * @param ctx 存储操作上下文。
 * @param channelID 目标渠道 ID。
 * @param keyIndex 渠道内的 Key 序号。
 * @return 实际清除了冷却时为 true，本来没有冷却时为 false。
 * @return 数据库操作失败时返回错误。
 */
func (s *SQLStore) ResetKeyCooldown(ctx context.Context, channelID int64, keyIndex int) (bool, error) {
	result, err := s.ExecContext(ctx, `
		UPDATE api_keys
		SET cooldown_until = 0, cooldown_duration_ms = 0, updated_at = ?
		WHERE channel_id = ? AND key_index = ? AND cooldown_until > 0
	`, timeToUnix(time.Now()), channelID, keyIndex)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// ClearAllKeyCooldowns 清理渠道的所有Key冷却数据（操作 api_keys 表）
func (s *SQLStore) ClearAllKeyCooldowns(ctx context.Context, configID int64) error {
	_, err := s.ExecContext(ctx, `
		UPDATE api_keys
		SET cooldown_until = 0, cooldown_duration_ms = 0, updated_at = ?
		WHERE channel_id = ?
	`, timeToUnix(time.Now()), configID)

	return err
}
