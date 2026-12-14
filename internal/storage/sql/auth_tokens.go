package sql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	mysql "github.com/go-sql-driver/mysql"

	"ccLoad/internal/model"
	"ccLoad/internal/util"
)

const mysqlDuplicateEntryCode uint16 = 1062

/**
 * @brief 令牌完整行的读取列，顺序与 scanAuthToken 一致。
 */
//nolint:gosec // SQL列清单包含“token”字段名，并非硬编码凭据
const authTokenSelectColumns = `
	id, token, description, created_at, expires_at, last_used_at, is_active,
	success_count, failure_count, stream_avg_ttfb, avg_duration, stream_count, duration_count, speed_output_tokens, speed_duration,
	prompt_tokens_total, completion_tokens_total, cache_read_tokens_total, cache_creation_tokens_total, total_cost_usd, effective_cost_usd,
	cost_used_microusd, cost_limit_microusd,
	cost_daily_used_microusd, cost_daily_limit_microusd, cost_daily_period_start,
	cost_monthly_used_microusd, cost_monthly_limit_microusd, cost_monthly_period_start,
	allowed_models, model_restriction_mode, allowed_channel_ids, channel_restriction_mode, max_concurrency, rpm_limit, privacy_mode
`

func marshalJSONList[T any](field string, values []T) (string, error) {
	if len(values) == 0 {
		return "", nil
	}
	data, err := json.Marshal(values)
	if err != nil {
		return "", fmt.Errorf("marshal %s: %w", field, err)
	}
	return string(data), nil
}

func marshalAllowedModels(models []string) (string, error) {
	return marshalJSONList("allowed_models", models)
}

func marshalAllowedChannelIDs(channelIDs []int64) (string, error) {
	return marshalJSONList("allowed_channel_ids", channelIDs)
}

/**
 * @brief 校验令牌模型限制模式并填入其规范值。
 * @param token 读写边界上的令牌行。
 * @return 规范模式，失败时为空。
 * @return 发现无效模式时返回错误，否则为 nil。
 */
func normalizeAuthTokenModelRestrictionMode(token *model.AuthToken) (string, error) {
	mode, err := model.NormalizeModelRestrictionMode(token.ModelRestrictionMode)
	if err != nil {
		return "", err
	}
	token.ModelRestrictionMode = mode
	return mode, nil
}

func normalizeAuthTokenChannelRestrictionMode(token *model.AuthToken) (string, error) {
	mode, err := model.NormalizeChannelRestrictionMode(token.ChannelRestrictionMode)
	if err != nil {
		return "", err
	}
	token.ChannelRestrictionMode = mode
	return mode, nil
}

//nolint:gosec // SQL查询模板包含"token"字段名，并非硬编码凭据
const updateTokenStatsQuery = `
	UPDATE auth_tokens
	SET
		success_count = success_count + CASE WHEN ? = 1 THEN 1 ELSE 0 END,
		failure_count = failure_count + CASE WHEN ? = 1 THEN 1 ELSE 0 END,

		-- token 与费用按传入值累加：是否计费由调用方判定（与内存费用缓存同源），不计费时传 0
		prompt_tokens_total = prompt_tokens_total + ?,
		completion_tokens_total = completion_tokens_total + ?,
		cache_read_tokens_total = cache_read_tokens_total + ?,
		cache_creation_tokens_total = cache_creation_tokens_total + ?,
		total_cost_usd = total_cost_usd + ?,
		effective_cost_usd = effective_cost_usd + ?,
		cost_used_microusd = cost_used_microusd + ?,
		cost_daily_used_microusd = CASE
			WHEN cost_daily_period_start = ? THEN cost_daily_used_microusd + ?
			WHEN cost_daily_period_start < ? THEN ?
			ELSE cost_daily_used_microusd
		END,
		cost_daily_period_start = CASE
			WHEN cost_daily_period_start < ? THEN ?
			ELSE cost_daily_period_start
		END,
		cost_monthly_used_microusd = CASE
			WHEN cost_monthly_period_start = ? THEN cost_monthly_used_microusd + ?
			WHEN cost_monthly_period_start < ? THEN ?
			ELSE cost_monthly_used_microusd
		END,
		cost_monthly_period_start = CASE
			WHEN cost_monthly_period_start < ? THEN ?
			ELSE cost_monthly_period_start
		END,

		-- 增量更新平均值（new_avg = (old_avg*old_count + v)/(old_count+1)）
		stream_avg_ttfb = CASE
			WHEN ? = 1 THEN ((stream_avg_ttfb * stream_count) + ?) / (stream_count + 1)
			ELSE stream_avg_ttfb
		END,
		stream_count = stream_count + CASE WHEN ? = 1 THEN 1 ELSE 0 END,
		avg_duration = CASE
			WHEN ? = 1 THEN ((avg_duration * duration_count) + ?) / (duration_count + 1)
			ELSE avg_duration
		END,
		duration_count = duration_count + CASE WHEN ? = 1 THEN 1 ELSE 0 END,
		-- 输出速度累加总量，读取时按 speed_output_tokens / speed_duration 计算
		speed_output_tokens = speed_output_tokens + ?,
		speed_duration = speed_duration + ?,

		last_used_at = CASE
			WHEN last_used_at IS NULL OR last_used_at < ? THEN ?
			ELSE last_used_at
		END
	WHERE token = ?
`

/**
 * @brief 从完整令牌行恢复并校验令牌配置。
 * @param scanner 按 authTokenSelectColumns 顺序提供列值的扫描器。
 * @return 令牌，读取或校验失败时为 nil。
 * @return 读取失败、损坏的限制或限额时返回错误，否则为 nil。
 */
func scanAuthToken(scanner interface {
	Scan(...any) error
}) (*model.AuthToken, error) {
	token := &model.AuthToken{}
	var createdAtMs int64
	var expiresAt, lastUsedAt sql.NullInt64
	var isActive int
	var allowedModelsJSON string
	var allowedChannelIDsJSON string
	var channelRestrictionMode string
	var costUsedMicroUSD int64
	var costLimitMicroUSD int64

	if err := scanner.Scan(
		&token.ID,
		&token.Token,
		&token.Description,
		&createdAtMs,
		&expiresAt,
		&lastUsedAt,
		&isActive,
		&token.SuccessCount,
		&token.FailureCount,
		&token.StreamAvgTTFB,
		&token.AvgDuration,
		&token.StreamCount,
		&token.DurationCount,
		&token.SpeedOutputTokens,
		&token.SpeedDurationSeconds,
		&token.PromptTokensTotal,
		&token.CompletionTokensTotal,
		&token.CacheReadTokensTotal,
		&token.CacheCreationTokensTotal,
		&token.TotalCostUSD,
		&token.EffectiveCostUSD,
		&costUsedMicroUSD,
		&costLimitMicroUSD,
		&token.CostDailyUsedMicroUSD,
		&token.CostDailyLimitMicroUSD,
		&token.CostDailyPeriodStart,
		&token.CostMonthlyUsedMicroUSD,
		&token.CostMonthlyLimitMicroUSD,
		&token.CostMonthlyPeriodStart,
		&allowedModelsJSON,
		&token.ModelRestrictionMode,
		&allowedChannelIDsJSON,
		&channelRestrictionMode,
		&token.MaxConcurrency,
		&token.RPMLimit,
		&token.PrivacyMode,
	); err != nil {
		return nil, err
	}

	token.CreatedAt = time.UnixMilli(createdAtMs)
	if expiresAt.Valid {
		// 语义：0 表示永不过期；对外保持 nil（omitempty）更干净
		if expiresAt.Int64 > 0 {
			v := expiresAt.Int64
			token.ExpiresAt = &v
		}
	}
	if lastUsedAt.Valid {
		// 语义：0 表示从未使用过；对外保持 nil（omitempty）
		if lastUsedAt.Int64 > 0 {
			v := lastUsedAt.Int64
			token.LastUsedAt = &v
		}
	}
	token.IsActive = isActive != 0
	token.CostUsedMicroUSD = costUsedMicroUSD
	token.CostLimitMicroUSD = costLimitMicroUSD

	// 解析 allowed_models JSON
	if allowedModelsJSON != "" {
		if err := json.Unmarshal([]byte(allowedModelsJSON), &token.AllowedModels); err != nil {
			return nil, fmt.Errorf("invalid allowed_models json: %w", err)
		}
	}
	if _, err := normalizeAuthTokenModelRestrictionMode(token); err != nil {
		return nil, err
	}
	if allowedChannelIDsJSON != "" {
		if err := json.Unmarshal([]byte(allowedChannelIDsJSON), &token.AllowedChannelIDs); err != nil {
			return nil, fmt.Errorf("invalid allowed_channel_ids json: %w", err)
		}
	}
	token.ChannelRestrictionMode = channelRestrictionMode
	if _, err := normalizeAuthTokenChannelRestrictionMode(token); err != nil {
		return nil, err
	}
	if err := model.ValidateTokenPrivacyMode(token.PrivacyMode); err != nil {
		return nil, err
	}
	if err := token.ValidateUsageLimits(); err != nil {
		return nil, err
	}

	return token, nil
}

/**
 * @brief 为混合存储同步或恢复写入完整令牌行，保留已有 ID。
 * @param ctx 数据库操作上下文。
 * @param token 包含哈希凭据、访问策略和累计用量的令牌。
 * @return 校验或写入失败时返回错误，否则为 nil。
 */
func (s *SQLStore) UpsertAuthTokenAllFields(ctx context.Context, token *model.AuthToken) error {
	if token == nil {
		return errors.New("token cannot be nil")
	}
	if token.ID == 0 {
		return errors.New("token id cannot be 0")
	}
	if err := token.ValidateUsageLimits(); err != nil {
		return err
	}
	if err := model.ValidateTokenPrivacyMode(token.PrivacyMode); err != nil {
		return err
	}
	if token.CreatedAt.IsZero() {
		token.CreatedAt = time.Now()
	}

	expiresAt := int64(0)
	if token.ExpiresAt != nil {
		expiresAt = *token.ExpiresAt
	}
	lastUsedAt := int64(0)
	if token.LastUsedAt != nil {
		lastUsedAt = *token.LastUsedAt
	}

	allowedModelsJSON, err := marshalAllowedModels(token.AllowedModels)
	if err != nil {
		return err
	}
	modelRestrictionMode, err := normalizeAuthTokenModelRestrictionMode(token)
	if err != nil {
		return err
	}
	allowedChannelIDsJSON, err := marshalAllowedChannelIDs(token.AllowedChannelIDs)
	if err != nil {
		return err
	}
	channelRestrictionMode, err := normalizeAuthTokenChannelRestrictionMode(token)
	if err != nil {
		return err
	}
	if s.supportsONConflict() {
		query := `
			INSERT INTO auth_tokens (
				id, token, description, created_at, expires_at, last_used_at, is_active,
				success_count, failure_count, stream_avg_ttfb, avg_duration, stream_count, duration_count, speed_output_tokens, speed_duration,
				prompt_tokens_total, completion_tokens_total, cache_read_tokens_total, cache_creation_tokens_total, total_cost_usd, effective_cost_usd,
				cost_used_microusd, cost_limit_microusd,
				cost_daily_used_microusd, cost_daily_limit_microusd, cost_daily_period_start,
				cost_monthly_used_microusd, cost_monthly_limit_microusd, cost_monthly_period_start,
				allowed_models, model_restriction_mode, allowed_channel_ids, channel_restriction_mode, max_concurrency, rpm_limit, privacy_mode
			)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				token = excluded.token,
				description = excluded.description,
				created_at = excluded.created_at,
				expires_at = excluded.expires_at,
				last_used_at = excluded.last_used_at,
				is_active = excluded.is_active,
				success_count = excluded.success_count,
				failure_count = excluded.failure_count,
				stream_avg_ttfb = excluded.stream_avg_ttfb,
				avg_duration = excluded.avg_duration,
				stream_count = excluded.stream_count,
				duration_count = excluded.duration_count,
				speed_output_tokens = excluded.speed_output_tokens,
				speed_duration = excluded.speed_duration,
				prompt_tokens_total = excluded.prompt_tokens_total,
				completion_tokens_total = excluded.completion_tokens_total,
				cache_read_tokens_total = excluded.cache_read_tokens_total,
				cache_creation_tokens_total = excluded.cache_creation_tokens_total,
				total_cost_usd = excluded.total_cost_usd,
				effective_cost_usd = excluded.effective_cost_usd,
				cost_used_microusd = excluded.cost_used_microusd,
				cost_limit_microusd = excluded.cost_limit_microusd,
				cost_daily_used_microusd = excluded.cost_daily_used_microusd,
				cost_daily_limit_microusd = excluded.cost_daily_limit_microusd,
				cost_daily_period_start = excluded.cost_daily_period_start,
				cost_monthly_used_microusd = excluded.cost_monthly_used_microusd,
				cost_monthly_limit_microusd = excluded.cost_monthly_limit_microusd,
				cost_monthly_period_start = excluded.cost_monthly_period_start,
				allowed_models = excluded.allowed_models,
				model_restriction_mode = excluded.model_restriction_mode,
				allowed_channel_ids = excluded.allowed_channel_ids,
				channel_restriction_mode = excluded.channel_restriction_mode,
				max_concurrency = excluded.max_concurrency,
				rpm_limit = excluded.rpm_limit,
				privacy_mode = excluded.privacy_mode`
		args := []any{
			token.ID,
			token.Token,
			token.Description,
			token.CreatedAt.UnixMilli(),
			expiresAt,
			lastUsedAt,
			token.IsActive,
			token.SuccessCount,
			token.FailureCount,
			token.StreamAvgTTFB,
			token.AvgDuration,
			token.StreamCount,
			token.DurationCount,
			token.SpeedOutputTokens,
			token.SpeedDurationSeconds,
			token.PromptTokensTotal,
			token.CompletionTokensTotal,
			token.CacheReadTokensTotal,
			token.CacheCreationTokensTotal,
			token.TotalCostUSD,
			token.EffectiveCostUSD,
			token.CostUsedMicroUSD,
			token.CostLimitMicroUSD,
			token.CostDailyUsedMicroUSD,
			token.CostDailyLimitMicroUSD,
			token.CostDailyPeriodStart,
			token.CostMonthlyUsedMicroUSD,
			token.CostMonthlyLimitMicroUSD,
			token.CostMonthlyPeriodStart,
			allowedModelsJSON,
			modelRestrictionMode,
			allowedChannelIDsJSON,
			channelRestrictionMode,
			token.MaxConcurrency,
			token.RPMLimit,
			token.PrivacyMode,
		}
		if s.IsPostgres() {
			err = s.withPostgresExplicitIDTx(ctx, "auth_tokens", func(tx *sql.Tx) error {
				if _, deleteErr := s.execTx(ctx, tx, `DELETE FROM auth_tokens WHERE token = ? AND id <> ?`, token.Token, token.ID); deleteErr != nil {
					return deleteErr
				}
				_, execErr := s.execTx(ctx, tx, query, args...)
				return execErr
			})
		} else {
			err = s.WithTransaction(ctx, func(tx *sql.Tx) error {
				if _, deleteErr := s.execTx(ctx, tx, `DELETE FROM auth_tokens WHERE token = ? AND id <> ?`, token.Token, token.ID); deleteErr != nil {
					return deleteErr
				}
				_, execErr := s.execTx(ctx, tx, query, args...)
				return execErr
			})
		}
		if err != nil {
			return fmt.Errorf("upsert auth token all fields: %w", err)
		}
		return nil
	}

	err = s.WithTransaction(ctx, func(tx *sql.Tx) error {
		if _, deleteErr := s.execTx(ctx, tx, `DELETE FROM auth_tokens WHERE token = ? AND id <> ?`, token.Token, token.ID); deleteErr != nil {
			return deleteErr
		}
		_, execErr := s.execTx(ctx, tx, `
		INSERT INTO auth_tokens (
			id, token, description, created_at, expires_at, last_used_at, is_active,
			success_count, failure_count, stream_avg_ttfb, avg_duration, stream_count, duration_count, speed_output_tokens, speed_duration,
			prompt_tokens_total, completion_tokens_total, cache_read_tokens_total, cache_creation_tokens_total, total_cost_usd, effective_cost_usd,
			cost_used_microusd, cost_limit_microusd,
			cost_daily_used_microusd, cost_daily_limit_microusd, cost_daily_period_start,
			cost_monthly_used_microusd, cost_monthly_limit_microusd, cost_monthly_period_start,
			allowed_models, model_restriction_mode, allowed_channel_ids, channel_restriction_mode, max_concurrency, rpm_limit, privacy_mode
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE
			token = VALUES(token),
			description = VALUES(description),
			created_at = VALUES(created_at),
			expires_at = VALUES(expires_at),
			last_used_at = VALUES(last_used_at),
			is_active = VALUES(is_active),
			success_count = VALUES(success_count),
			failure_count = VALUES(failure_count),
			stream_avg_ttfb = VALUES(stream_avg_ttfb),
			avg_duration = VALUES(avg_duration),
			stream_count = VALUES(stream_count),
			duration_count = VALUES(duration_count),
			speed_output_tokens = VALUES(speed_output_tokens),
			speed_duration = VALUES(speed_duration),
			prompt_tokens_total = VALUES(prompt_tokens_total),
			completion_tokens_total = VALUES(completion_tokens_total),
			cache_read_tokens_total = VALUES(cache_read_tokens_total),
			cache_creation_tokens_total = VALUES(cache_creation_tokens_total),
			total_cost_usd = VALUES(total_cost_usd),
			effective_cost_usd = VALUES(effective_cost_usd),
			cost_used_microusd = VALUES(cost_used_microusd),
			cost_limit_microusd = VALUES(cost_limit_microusd),
			cost_daily_used_microusd = VALUES(cost_daily_used_microusd),
			cost_daily_limit_microusd = VALUES(cost_daily_limit_microusd),
			cost_daily_period_start = VALUES(cost_daily_period_start),
			cost_monthly_used_microusd = VALUES(cost_monthly_used_microusd),
			cost_monthly_limit_microusd = VALUES(cost_monthly_limit_microusd),
			cost_monthly_period_start = VALUES(cost_monthly_period_start),
			allowed_models = VALUES(allowed_models),
			model_restriction_mode = VALUES(model_restriction_mode),
			allowed_channel_ids = VALUES(allowed_channel_ids),
			channel_restriction_mode = VALUES(channel_restriction_mode),
			max_concurrency = VALUES(max_concurrency),
			rpm_limit = VALUES(rpm_limit),
			privacy_mode = VALUES(privacy_mode)
	`,
			token.ID,
			token.Token,
			token.Description,
			token.CreatedAt.UnixMilli(),
			expiresAt,
			lastUsedAt,
			token.IsActive,
			token.SuccessCount,
			token.FailureCount,
			token.StreamAvgTTFB,
			token.AvgDuration,
			token.StreamCount,
			token.DurationCount,
			token.SpeedOutputTokens,
			token.SpeedDurationSeconds,
			token.PromptTokensTotal,
			token.CompletionTokensTotal,
			token.CacheReadTokensTotal,
			token.CacheCreationTokensTotal,
			token.TotalCostUSD,
			token.EffectiveCostUSD,
			token.CostUsedMicroUSD,
			token.CostLimitMicroUSD,
			token.CostDailyUsedMicroUSD,
			token.CostDailyLimitMicroUSD,
			token.CostDailyPeriodStart,
			token.CostMonthlyUsedMicroUSD,
			token.CostMonthlyLimitMicroUSD,
			token.CostMonthlyPeriodStart,
			allowedModelsJSON,
			modelRestrictionMode,
			allowedChannelIDsJSON,
			channelRestrictionMode,
			token.MaxConcurrency,
			token.RPMLimit,
			token.PrivacyMode,
		)
		return execErr
	})
	if err != nil {
		return fmt.Errorf("upsert auth token all fields: %w", err)
	}
	return nil
}

// ============================================================================
// Auth Tokens Management - API访问令牌管理
// ============================================================================

/**
 * @brief 创建令牌行的公共字段与默认值，累计统计由 UpdateTokenStats 写入。
 */
const (
	authTokenInsertCommonCols = `token, description, created_at, expires_at, last_used_at, is_active,
		success_count, failure_count, stream_avg_ttfb, avg_duration, stream_count, duration_count,
		prompt_tokens_total, completion_tokens_total, total_cost_usd, effective_cost_usd, allowed_models, model_restriction_mode, allowed_channel_ids,
		channel_restriction_mode, cost_used_microusd, cost_limit_microusd,
		cost_daily_limit_microusd, cost_monthly_limit_microusd, max_concurrency, rpm_limit, privacy_mode` ///< 除自增主键外的列。

	authTokenInsertCommonValues = `?, ?, ?, ?, ?, ?, 0, 0, 0.0, 0.0, 0, 0, 0, 0, 0.0, 0.0, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?` ///< 与列顺序对应的表达式。
)

/**
 * @brief 校验新令牌并生成创建所需的 SQL 参数。
 * @param token 新建令牌，不含已累计的用量。
 * @return 参数，校验或编码失败时为 nil。
 * @return 令牌无效或编码失败时返回错误，否则为 nil。
 */
func authTokenInsertCommonArgs(token *model.AuthToken) ([]any, error) {
	if token == nil {
		return nil, errors.New("token cannot be nil")
	}
	if token.Token == "" {
		return nil, errors.New("token hash cannot be empty")
	}
	if err := token.ValidateUsageLimits(); err != nil {
		return nil, err
	}
	if err := model.ValidateTokenPrivacyMode(token.PrivacyMode); err != nil {
		return nil, err
	}
	if token.CreatedAt.IsZero() {
		token.CreatedAt = time.Now()
	}

	// 处理可空字段：SQLite NOT NULL DEFAULT 0 需要传入 0 而不是 nil
	var expiresAt int64
	if token.ExpiresAt != nil {
		expiresAt = *token.ExpiresAt
	}

	var lastUsedAt int64
	if token.LastUsedAt != nil {
		lastUsedAt = *token.LastUsedAt
	}

	allowedModelsJSON, err := marshalAllowedModels(token.AllowedModels)
	if err != nil {
		return nil, err
	}
	modelRestrictionMode, err := normalizeAuthTokenModelRestrictionMode(token)
	if err != nil {
		return nil, err
	}
	allowedChannelIDsJSON, err := marshalAllowedChannelIDs(token.AllowedChannelIDs)
	if err != nil {
		return nil, err
	}
	channelRestrictionMode, err := normalizeAuthTokenChannelRestrictionMode(token)
	if err != nil {
		return nil, err
	}

	return []any{
		token.Token, token.Description, token.CreatedAt.UnixMilli(),
		expiresAt, lastUsedAt, token.IsActive,
		allowedModelsJSON, modelRestrictionMode, allowedChannelIDsJSON,
		channelRestrictionMode,
		token.CostLimitMicroUSD, token.CostDailyLimitMicroUSD, token.CostMonthlyLimitMicroUSD, token.MaxConcurrency, token.RPMLimit,
		token.PrivacyMode,
	}, nil
}

// CreateAuthToken 创建新的API访问令牌（token字段存储SHA256哈希值）
func (s *SQLStore) CreateAuthToken(ctx context.Context, token *model.AuthToken) error {
	commonArgs, err := authTokenInsertCommonArgs(token)
	if err != nil {
		return err
	}

	if token.ID != 0 {
		query := `INSERT INTO auth_tokens (id, ` + authTokenInsertCommonCols + `)
			VALUES (?, ` + authTokenInsertCommonValues + `)`
		if s.IsMySQL() {
			query += " ON DUPLICATE KEY UPDATE id = id"
		}
		args := append([]any{token.ID}, commonArgs...)
		if s.IsPostgres() {
			err := s.withPostgresExplicitIDTx(ctx, "auth_tokens", func(tx *sql.Tx) error {
				_, execErr := s.execTx(ctx, tx, query, args...)
				return execErr
			})
			if err != nil {
				return fmt.Errorf("create auth token: %w", err)
			}
			return nil
		}
		if _, err := s.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("create auth token: %w", err)
		}
		return nil
	}

	if s.IsPostgres() {
		var id int64
		err := s.QueryRowContext(ctx,
			`INSERT INTO auth_tokens (`+authTokenInsertCommonCols+`)
			VALUES (`+authTokenInsertCommonValues+`) RETURNING id`,
			commonArgs...).Scan(&id)
		if err != nil {
			return fmt.Errorf("create auth token: %w", err)
		}
		token.ID = id
		return nil
	}

	result, err := s.ExecContext(ctx,
		`INSERT INTO auth_tokens (`+authTokenInsertCommonCols+`)
			VALUES (`+authTokenInsertCommonValues+`)`,
		commonArgs...)
	if err != nil {
		return fmt.Errorf("create auth token: %w", err)
	}

	id, err := result.LastInsertId()
	if err != nil {
		return fmt.Errorf("get last insert id: %w", err)
	}
	token.ID = id
	return nil
}

// EnsureAuthToken 幂等创建API访问令牌，已存在同一 token hash 时不修改任何字段。
func (s *SQLStore) EnsureAuthToken(ctx context.Context, token *model.AuthToken) (bool, error) {
	commonArgs, err := authTokenInsertCommonArgs(token)
	if err != nil {
		return false, err
	}

	if s.IsMySQL() {
		return s.ensureAuthTokenMySQL(ctx, token, commonArgs)
	}

	// SQLite / Postgres：ON CONFLICT DO NOTHING
	// Postgres 无可靠 LastInsertId，用 RETURNING；冲突时无行 → 再查回填
	if s.IsPostgres() {
		var id int64
		err := s.QueryRowContext(ctx,
			`INSERT INTO auth_tokens (`+authTokenInsertCommonCols+`)
			VALUES (`+authTokenInsertCommonValues+`)
			ON CONFLICT(token) DO NOTHING
			RETURNING id`,
			commonArgs...).Scan(&id)
		if err == nil {
			token.ID = id
			return true, nil
		}
		if err != sql.ErrNoRows {
			return false, fmt.Errorf("ensure auth token: %w", err)
		}
		existing, getErr := s.GetAuthTokenByValue(ctx, token.Token)
		if getErr != nil {
			return false, fmt.Errorf("get ensured auth token: %w", getErr)
		}
		*token = *existing
		return false, nil
	}

	query := `INSERT INTO auth_tokens (` + authTokenInsertCommonCols + `)
		VALUES (` + authTokenInsertCommonValues + `) ON CONFLICT(token) DO NOTHING`

	result, err := s.ExecContext(ctx, query, commonArgs...)
	if err != nil {
		return false, fmt.Errorf("ensure auth token: %w", err)
	}

	created := false
	if rows, err := result.RowsAffected(); err == nil {
		created = rows > 0
	}
	if created {
		if id, err := result.LastInsertId(); err == nil && id > 0 {
			token.ID = id
		}
	}

	if !created || token.ID == 0 {
		existing, err := s.GetAuthTokenByValue(ctx, token.Token)
		if err != nil {
			return created, fmt.Errorf("get ensured auth token: %w", err)
		}
		*token = *existing
	}

	return created, nil
}

func (s *SQLStore) ensureAuthTokenMySQL(ctx context.Context, token *model.AuthToken, commonArgs []any) (bool, error) {
	result, err := s.ExecContext(ctx,
		`INSERT INTO auth_tokens (`+authTokenInsertCommonCols+`)
			VALUES (`+authTokenInsertCommonValues+`)`,
		commonArgs...)
	if err != nil {
		if isMySQLDuplicateEntryError(err) {
			existing, getErr := s.GetAuthTokenByValue(ctx, token.Token)
			if getErr != nil {
				return false, fmt.Errorf("get ensured auth token: %w", getErr)
			}
			*token = *existing
			return false, nil
		}
		return false, fmt.Errorf("ensure auth token: %w", err)
	}

	if id, err := result.LastInsertId(); err == nil && id > 0 {
		token.ID = id
	}
	if token.ID == 0 {
		existing, err := s.GetAuthTokenByValue(ctx, token.Token)
		if err != nil {
			return true, fmt.Errorf("get ensured auth token: %w", err)
		}
		*token = *existing
	}

	return true, nil
}

func isMySQLDuplicateEntryError(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == mysqlDuplicateEntryCode
}

// GetAuthToken 根据ID获取令牌
func (s *SQLStore) GetAuthToken(ctx context.Context, id int64) (*model.AuthToken, error) {
	token, err := scanAuthToken(s.QueryRowContext(
		ctx,
		fmt.Sprintf("SELECT %s FROM auth_tokens WHERE id = ?", authTokenSelectColumns),
		id,
	))

	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.ErrAuthTokenNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get auth token: %w", err)
	}

	return token, nil
}

// GetAuthTokenByValue 根据令牌哈希值获取令牌信息
// 用于认证时快速查找令牌
func (s *SQLStore) GetAuthTokenByValue(ctx context.Context, tokenHash string) (*model.AuthToken, error) {
	token, err := scanAuthToken(s.QueryRowContext(
		ctx,
		fmt.Sprintf("SELECT %s FROM auth_tokens WHERE token = ?", authTokenSelectColumns),
		tokenHash,
	))

	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.ErrAuthTokenNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get auth token by value: %w", err)
	}

	return token, nil
}

// ListAuthTokens 列出所有令牌
func (s *SQLStore) ListAuthTokens(ctx context.Context) ([]*model.AuthToken, error) {
	rows, err := s.QueryContext(ctx, fmt.Sprintf(
		"SELECT %s FROM auth_tokens ORDER BY created_at DESC",
		authTokenSelectColumns,
	))
	if err != nil {
		return nil, fmt.Errorf("list auth tokens: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var tokens []*model.AuthToken
	for rows.Next() {
		token, err := scanAuthToken(rows)
		if err != nil {
			return nil, fmt.Errorf("scan auth token: %w", err)
		}

		tokens = append(tokens, token)
	}

	return tokens, rows.Err()
}

// ListActiveAuthTokens 列出所有有效的令牌
// 用于热更新AuthService的令牌缓存
func (s *SQLStore) ListActiveAuthTokens(ctx context.Context) ([]*model.AuthToken, error) {
	now := time.Now().UnixMilli()

	rows, err := s.QueryContext(ctx, fmt.Sprintf(
		"SELECT %s FROM auth_tokens WHERE is_active = 1 AND (expires_at = 0 OR expires_at > ?) ORDER BY created_at DESC",
		authTokenSelectColumns,
	), now)
	if err != nil {
		return nil, fmt.Errorf("list active auth tokens: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var tokens []*model.AuthToken
	for rows.Next() {
		token, err := scanAuthToken(rows)
		if err != nil {
			return nil, fmt.Errorf("scan auth token: %w", err)
		}

		tokens = append(tokens, token)
	}

	return tokens, rows.Err()
}

/**
 * @brief 更新令牌配置和访问策略，保留累计用量。
 * @param ctx 数据库操作上下文。
 * @param token 将要持久化的完整配置及其 ID。
 * @return 校验或写入失败、令牌不存在时返回错误，否则为 nil。
 */
func (s *SQLStore) UpdateAuthToken(ctx context.Context, token *model.AuthToken) error {
	if token == nil {
		return errors.New("token cannot be nil")
	}
	if err := token.ValidateUsageLimits(); err != nil {
		return err
	}
	if err := model.ValidateTokenPrivacyMode(token.PrivacyMode); err != nil {
		return err
	}

	var expiresAt any = int64(0)
	if token.ExpiresAt != nil {
		expiresAt = *token.ExpiresAt
	}

	var lastUsedAt any = int64(0)
	if token.LastUsedAt != nil {
		lastUsedAt = *token.LastUsedAt
	}

	allowedModelsJSON, err := marshalAllowedModels(token.AllowedModels)
	if err != nil {
		return err
	}
	modelRestrictionMode, err := normalizeAuthTokenModelRestrictionMode(token)
	if err != nil {
		return err
	}
	allowedChannelIDsJSON, err := marshalAllowedChannelIDs(token.AllowedChannelIDs)
	if err != nil {
		return err
	}
	channelRestrictionMode, err := normalizeAuthTokenChannelRestrictionMode(token)
	if err != nil {
		return err
	}

	result, err := s.ExecContext(ctx, `
		UPDATE auth_tokens
		SET description = ?,
		    expires_at = ?,
		    last_used_at = ?,
		    is_active = ?,
		    cost_limit_microusd = ?,
		    cost_daily_limit_microusd = ?,
		    cost_monthly_limit_microusd = ?,
		    allowed_models = ?,
		    model_restriction_mode = ?,
		    allowed_channel_ids = ?,
		    channel_restriction_mode = ?,
		    max_concurrency = ?,
		    rpm_limit = ?,
		    privacy_mode = ?
		WHERE id = ?
	`, token.Description, expiresAt, lastUsedAt, token.IsActive, token.CostLimitMicroUSD, token.CostDailyLimitMicroUSD, token.CostMonthlyLimitMicroUSD, allowedModelsJSON, modelRestrictionMode, allowedChannelIDsJSON, channelRestrictionMode, token.MaxConcurrency, token.RPMLimit, token.PrivacyMode, token.ID)

	if err != nil {
		return fmt.Errorf("update auth token: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("auth token not found")
	}

	return nil
}

// DeleteAuthToken 删除令牌
func (s *SQLStore) DeleteAuthToken(ctx context.Context, id int64) error {
	result, err := s.ExecContext(ctx, `
		DELETE FROM auth_tokens WHERE id = ?
	`, id)

	if err != nil {
		return fmt.Errorf("delete auth token: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("auth token not found")
	}

	return nil
}

// DeleteAuthTokenReplica is the idempotent tombstone form used by write-behind.
func (s *SQLStore) DeleteAuthTokenReplica(ctx context.Context, id int64) error {
	if _, err := s.ExecContext(ctx, `DELETE FROM auth_tokens WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete auth token replica: %w", err)
	}
	return nil
}

// UpdateTokenLastUsed 更新令牌最后使用时间
// 异步调用，性能优化
func (s *SQLStore) UpdateTokenLastUsed(ctx context.Context, tokenHash string, now time.Time) error {
	_, err := s.ExecContext(ctx, `
		UPDATE auth_tokens
		SET last_used_at = ?
		WHERE token = ?
	`, now.UnixMilli(), tokenHash)

	if err != nil {
		return fmt.Errorf("update token last used: %w", err)
	}

	return nil
}

// UpdateTokenStats 增量更新Token统计信息
// 使用事务保证原子性，采用增量计算公式避免扫描历史数据
// 参数:
//   - tokenHash: Token的SHA256哈希值
//   - outcome: 计入成功/失败计数器，取消（499）两者都不计；首字节、耗时均值与输出速度只累计成功请求，与 logs 聚合口径一致
//   - duration: 总响应时间(秒)
//   - isStreaming: 是否为流式请求
//   - firstByteTime: 流式请求的首字节时间(秒)，非流式时为0
//   - promptTokens: 输入token数量
//   - completionTokens: 输出token数量
//   - reasoningTokens: 输出中的推理token数量，非 0 时输出速度按总耗时计算
//   - costUSD: 本次请求费用(美元)；token 与费用按传入值累加，不计费的请求传 0
func (s *SQLStore) UpdateTokenStats(
	ctx context.Context,
	tokenHash string,
	outcome model.TokenStatsOutcome,
	duration float64,
	isStreaming bool,
	firstByteTime float64,
	promptTokens int64,
	completionTokens int64,
	reasoningTokens int64,
	cacheReadTokens int64,
	cacheCreationTokens int64,
	costUSD float64,
	effectiveCostUSD float64,
	completedAt time.Time,
) error {
	// 单条 UPDATE 保证原子性：避免每次请求都做 BEGIN+SELECT+UPDATE+COMMIT
	// 这对 SQLite（减少写锁持有时间/往返）和 MySQL（减少往返/行锁竞争）都更友好。
	successFlag := outcome == model.TokenStatsSuccess
	failureFlag := outcome == model.TokenStatsFailure
	ttfbUpdateFlag := successFlag && isStreaming && firstByteTime > 0
	durationUpdateFlag := successFlag && duration > 0
	var speedOutputTokens int64
	var speedDuration float64
	if successFlag && completionTokens > 0 && duration > 0 {
		speedOutputTokens = completionTokens
		speedDuration = speedGenerationSeconds(duration, isStreaming, firstByteTime, reasoningTokens)
	}
	costMicroUSD := util.USDToMicroUSD(effectiveCostUSD)
	dayStartMs, monthStartMs := model.AuthTokenCostPeriodStarts(completedAt)

	result, err := s.ExecContext(ctx, updateTokenStatsQuery,
		successFlag,
		failureFlag,
		promptTokens,
		completionTokens,
		cacheReadTokens,
		cacheCreationTokens,
		costUSD,
		effectiveCostUSD,
		costMicroUSD,
		dayStartMs, costMicroUSD, dayStartMs, costMicroUSD,
		dayStartMs, dayStartMs,
		monthStartMs, costMicroUSD, monthStartMs, costMicroUSD,
		monthStartMs, monthStartMs,
		ttfbUpdateFlag, firstByteTime,
		ttfbUpdateFlag,
		durationUpdateFlag, duration,
		durationUpdateFlag,
		speedOutputTokens, speedDuration,
		completedAt.UnixMilli(), completedAt.UnixMilli(),
		tokenHash,
	)
	if err != nil {
		return fmt.Errorf("update stats: %w", err)
	}

	// 兼容性：少数驱动可能不支持 RowsAffected，这里尽力检查
	if rows, err := result.RowsAffected(); err == nil && rows == 0 {
		return fmt.Errorf("token not found: %s", tokenHash)
	}

	return nil
}
