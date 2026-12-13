package sql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/util"
)

// ==================== Config CRUD 实现 ====================

/**
 * @brief 读取所有渠道的完整配置，按优先级降序排列，同优先级按 ID 升序排列。
 * @param ctx 查询上下文。
 * @return 渠道配置列表，无渠道时为空。
 * @return 查询或解码失败时返回错误。
 */
func (s *SQLStore) ListConfigs(ctx context.Context) ([]*model.Config, error) {
	// 添加 key_count 字段，避免 N+1 查询
	// 使用 LEFT JOIN 支持查询有或无API Key的渠道
	// 注意：不再从 channels 表读取 models 和 model_redirects
	query := `
			SELECT c.id, c.name, c.url, c.priority, c.rpm_limit, c.max_concurrency, c.auth_type, COALESCE(c.oauth_credential, ''), c.websockets, c.oauth_quota_passthrough, c.protocol_transform_mode, c.enabled,
			       c.scheduled_check_enabled, c.scheduled_check_interval_minutes, c.scheduled_check_start_time, c.scheduled_check_model, c.reachability_enabled, c.reachability_interval_minutes,
			       c.cooldown_until, c.cooldown_duration_ms, c.daily_cost_limit, c.cost_multiplier, c.custom_request_rules, c.cooldown_detection_rules, c.proxy_url, c.available_time_start, c.available_time_end, c.retry_other_keys_on_failure, c.same_channel_retries, c.weight,
			       SUM(CASE WHEN k.id IS NOT NULL AND k.disabled = 0 THEN 1 ELSE 0 END) as key_count,
			       c.created_at, c.updated_at
			FROM channels c
			LEFT JOIN api_keys k ON c.id = k.channel_id
			GROUP BY c.id
			ORDER BY c.priority DESC, c.id ASC
	`
	rows, err := s.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	// 使用统一的扫描器
	scanner := NewConfigScanner()
	configs, err := scanner.ScanConfigs(rows)
	if err != nil {
		return nil, err
	}

	if err := s.loadConfigsAuxConcurrent(ctx, configs); err != nil {
		return nil, err
	}

	return configs, nil
}

/**
 * @brief 按 ID 读取渠道配置和可用 Key 数量。
 * @param ctx 查询上下文。
 * @param id 渠道 ID。
 * @return 完整渠道配置；失败时返回 nil。
 * @return 渠道不存在时返回 model.ErrChannelNotFound，查询或解码失败时返回错误。
 */
func (s *SQLStore) GetConfig(ctx context.Context, id int64) (*model.Config, error) {
	// 使用 LEFT JOIN 以支持创建渠道时（尚无API Key）仍能获取配置
	// 注意：不再从 channels 表读取 models 和 model_redirects
	query := `
			SELECT c.id, c.name, c.url, c.priority, c.rpm_limit, c.max_concurrency, c.auth_type, COALESCE(c.oauth_credential, ''), c.websockets, c.oauth_quota_passthrough, c.protocol_transform_mode, c.enabled,
			       c.scheduled_check_enabled, c.scheduled_check_interval_minutes, c.scheduled_check_start_time, c.scheduled_check_model, c.reachability_enabled, c.reachability_interval_minutes,
			       c.cooldown_until, c.cooldown_duration_ms, c.daily_cost_limit, c.cost_multiplier, c.custom_request_rules, c.cooldown_detection_rules, c.proxy_url, c.available_time_start, c.available_time_end, c.retry_other_keys_on_failure, c.same_channel_retries, c.weight,
			       SUM(CASE WHEN k.id IS NOT NULL AND k.disabled = 0 THEN 1 ELSE 0 END) as key_count,
			       c.created_at, c.updated_at
			FROM channels c
			LEFT JOIN api_keys k ON c.id = k.channel_id
			WHERE c.id = ?
			GROUP BY c.id
	`
	row := s.QueryRowContext(ctx, query, id)

	// 使用统一的扫描器
	scanner := NewConfigScanner()
	config, err := scanner.ScanConfig(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.ErrChannelNotFound
		}
		return nil, err
	}

	if err := s.loadConfigsAuxConcurrent(ctx, []*model.Config{config}); err != nil {
		return nil, err
	}

	return config, nil
}

// GetEnabledChannelsByModel 查询支持指定模型的启用聊天渠道（按优先级排序）
func (s *SQLStore) GetEnabledChannelsByModel(ctx context.Context, modelName string) ([]*model.Config, error) {
	return s.enabledChannelsByModel(ctx, modelName, false)
}

// GetEnabledSystemOneChannelsByModel 查询支持指定模型的启用 System One 渠道（按优先级排序）
func (s *SQLStore) GetEnabledSystemOneChannelsByModel(ctx context.Context, modelName string) ([]*model.Config, error) {
	return s.enabledChannelsByModel(ctx, modelName, true)
}

/**
 * @brief 查询支持指定模型的启用渠道。
 * @param ctx 查询上下文。
 * @param modelName 请求模型名，可带推理档位后缀；星号表示不限制模型名。
 * @param systemOne 为 true 时只选 System One 渠道，为 false 时只选聊天渠道。
 * @return 按渠道优先级降序排列的候选，无匹配时为空。
 * @return 查询或解码失败时返回错误。
 */
func (s *SQLStore) enabledChannelsByModel(ctx context.Context, modelName string, systemOne bool) ([]*model.Config, error) {
	var query string
	var args []any
	routingModel := model.RoutingModelName(modelName)

	if routingModel == "*" {
		// 通配符：返回所有启用的渠道
		// 注意：不再从 channels 表读取 models 和 model_redirects
		query = `
	            SELECT c.id, c.name, c.url, c.priority, c.rpm_limit, c.max_concurrency,
		                   c.auth_type, COALESCE(c.oauth_credential, ''), c.websockets, c.oauth_quota_passthrough, c.protocol_transform_mode, c.enabled, c.scheduled_check_enabled, c.scheduled_check_interval_minutes, c.scheduled_check_start_time, c.scheduled_check_model, c.reachability_enabled, c.reachability_interval_minutes,
	                   c.cooldown_until, c.cooldown_duration_ms, c.daily_cost_limit, c.cost_multiplier, c.custom_request_rules, c.cooldown_detection_rules, c.proxy_url, c.available_time_start, c.available_time_end, c.retry_other_keys_on_failure, c.same_channel_retries, c.weight,
	                   SUM(CASE WHEN k.id IS NOT NULL AND k.disabled = 0 THEN 1 ELSE 0 END) as key_count,
	                   c.created_at, c.updated_at
	            FROM channels c
	            LEFT JOIN api_keys k ON c.id = k.channel_id
	            WHERE c.enabled = 1
            GROUP BY c.id
            ORDER BY c.priority DESC, c.id ASC
        `
	} else {
		// 先用基名前缀缩小候选，加载完整条目后再按 RoutingModelName 精确过滤。
		// 数据库不应复制思考后缀语法，否则迟早会和内存路由规则分叉。
		query = `
	            SELECT c.id, c.name, c.url, c.priority, c.rpm_limit, c.max_concurrency,
		                   c.auth_type, COALESCE(c.oauth_credential, ''), c.websockets, c.oauth_quota_passthrough, c.protocol_transform_mode, c.enabled, c.scheduled_check_enabled, c.scheduled_check_interval_minutes, c.scheduled_check_start_time, c.scheduled_check_model, c.reachability_enabled, c.reachability_interval_minutes,
	                   c.cooldown_until, c.cooldown_duration_ms, c.daily_cost_limit, c.cost_multiplier, c.custom_request_rules, c.cooldown_detection_rules, c.proxy_url, c.available_time_start, c.available_time_end, c.retry_other_keys_on_failure, c.same_channel_retries, c.weight,
	                   SUM(CASE WHEN k.id IS NOT NULL AND k.disabled = 0 THEN 1 ELSE 0 END) as key_count,
	                   c.created_at, c.updated_at
	            FROM channels c
	            INNER JOIN channel_models cm ON c.id = cm.channel_id
	            LEFT JOIN api_keys k ON c.id = k.channel_id
	            WHERE c.enabled = 1
	              AND (cm.model = ? OR cm.model LIKE ?)
	              AND cm.disabled = 0
	            GROUP BY c.id
            ORDER BY c.priority DESC, c.id ASC
        `
		args = []any{routingModel, routingModel + "%"}
	}

	rows, err := s.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	scanner := NewConfigScanner()
	configs, err := scanner.ScanConfigs(rows)
	if err != nil {
		return nil, err
	}

	// 批量加载所有渠道的模型数据
	if err := s.loadConfigsAuxConcurrent(ctx, configs); err != nil {
		return nil, err
	}
	configs = slices.DeleteFunc(configs, func(cfg *model.Config) bool { return cfg.IsSystemOne() != systemOne })
	if routingModel != "*" {
		matched := configs[:0]
		for _, cfg := range configs {
			if cfg.SupportsModel(routingModel) {
				matched = append(matched, cfg)
			}
		}
		configs = matched
	}

	return configs, nil
}

// CreateConfig 创建新的渠道配置
func (s *SQLStore) CreateConfig(ctx context.Context, c *model.Config) (*model.Config, error) {
	return s.createConfig(ctx, c, nil)
}

// CreateConfigWithAPIKeys commits a channel and its credentials together.
func (s *SQLStore) CreateConfigWithAPIKeys(ctx context.Context, c *model.Config, keys []*model.APIKey) (*model.Config, error) {
	if !model.UsesAPIKeyCredentials(c.GetAuthType()) {
		return nil, errors.New("API key channel is required")
	}
	return s.createConfig(ctx, c, keys)
}

/**
 * @brief 在同一事务写入渠道、模型和随渠道提交的 API Key。
 * @param ctx 数据库操作上下文。
 * @param c 渠道配置，ID 为零时由数据库分配。
 * @param keys 随渠道创建的 Key，nil 表示仅写渠道和模型。
 * @return 持久化后的渠道配置。
 * @return 校验或持久化失败时返回错误。
 * @note 为接收的配置填充默认调度参数。
 */
func (s *SQLStore) createConfig(ctx context.Context, c *model.Config, keys []*model.APIKey) (*model.Config, error) {
	if err := c.NormalizeAvailableTime(); err != nil {
		return nil, err
	}
	if err := c.NormalizeScheduledCheckSchedule(); err != nil {
		return nil, err
	}
	nowUnix := timeToUnix(time.Now())
	authType := model.NormalizeAuthType(c.AuthType)
	if authType == "" {
		return nil, fmt.Errorf("invalid auth_type %q", c.AuthType)
	}
	if err := c.NormalizeReachabilitySettings(authType); err != nil {
		return nil, err
	}
	if err := c.URLs.ValidateForAuthType(authType); err != nil {
		return nil, err
	}
	if !model.UsesAPIKeyCredentials(authType) && strings.TrimSpace(c.OAuthCredential) == "" {
		return nil, fmt.Errorf("%s channel requires a credential", authType)
	}
	if model.UsesAPIKeyCredentials(authType) && strings.TrimSpace(c.OAuthCredential) != "" {
		return nil, fmt.Errorf("%s channel cannot contain an OAuth credential", authType)
	}

	protocolTransformMode := c.GetProtocolTransformMode()
	customRules, err := marshalCustomRequestRules(c.CustomRequestRules)
	if err != nil {
		return nil, err
	}
	cooldownDetectionRules, err := marshalCooldownDetectionRules(c.CooldownDetectionRules)
	if err != nil {
		return nil, err
	}

	id := c.ID
	err = s.WithTransaction(ctx, func(tx *sql.Tx) error {
		if id != 0 {
			if err := s.lockPostgresExplicitIDTable(ctx, tx, "channels"); err != nil {
				return err
			}
			existingAuthType, _, loadErr := s.loadOAuthCredentialForUpdate(ctx, tx, id)
			if loadErr == nil && (!model.UsesAPIKeyCredentials(existingAuthType) || !model.UsesAPIKeyCredentials(authType)) {
				return errors.New("OAuth channel cannot replace or be replaced through CreateConfig")
			}
			if loadErr != nil && !errors.Is(loadErr, sql.ErrNoRows) {
				return loadErr
			}
		}
		if id == 0 {
			// 插入渠道记录（数据库生成自增 id）
			if s.IsPostgres() {
				err := s.queryRowTx(ctx, tx, `
					INSERT INTO channels(name, url, priority, rpm_limit, max_concurrency, auth_type, oauth_credential, websockets, oauth_quota_passthrough, protocol_transform_mode, enabled, scheduled_check_enabled, scheduled_check_interval_minutes, scheduled_check_start_time, scheduled_check_model, reachability_enabled, reachability_interval_minutes, daily_cost_limit, cost_multiplier, custom_request_rules, cooldown_detection_rules, proxy_url, available_time_start, available_time_end, retry_other_keys_on_failure, same_channel_retries, weight, created_at, updated_at)
					VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
					RETURNING id
					`, c.Name, c.URLs, c.Priority, c.RPMLimit, c.MaxConcurrency, authType, c.OAuthCredential, c.Websockets, c.OAuthQuotaPassthrough,
					protocolTransformMode, c.Enabled, c.ScheduledCheckEnabled, c.ScheduledCheckIntervalMinutes, c.ScheduledCheckStartTime, c.ScheduledCheckModel, c.ReachabilityEnabled, c.ReachabilityIntervalMinutes, c.DailyCostLimit, normalizeCostMultiplier(c.CostMultiplier), customRules, cooldownDetectionRules, c.ProxyURL, c.AvailableTimeStart, c.AvailableTimeEnd, c.RetryOtherKeysOnFailure, c.SameChannelRetries, c.Weight, nowUnix, nowUnix).Scan(&id)
				if err != nil {
					return err
				}
			} else {
				res, err := s.execTx(ctx, tx, `
					INSERT INTO channels(name, url, priority, rpm_limit, max_concurrency, auth_type, oauth_credential, websockets, oauth_quota_passthrough, protocol_transform_mode, enabled, scheduled_check_enabled, scheduled_check_interval_minutes, scheduled_check_start_time, scheduled_check_model, reachability_enabled, reachability_interval_minutes, daily_cost_limit, cost_multiplier, custom_request_rules, cooldown_detection_rules, proxy_url, available_time_start, available_time_end, retry_other_keys_on_failure, same_channel_retries, weight, created_at, updated_at)
					VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
					`, c.Name, c.URLs, c.Priority, c.RPMLimit, c.MaxConcurrency, authType, c.OAuthCredential, c.Websockets, c.OAuthQuotaPassthrough,
					protocolTransformMode, c.Enabled, c.ScheduledCheckEnabled, c.ScheduledCheckIntervalMinutes, c.ScheduledCheckStartTime, c.ScheduledCheckModel, c.ReachabilityEnabled, c.ReachabilityIntervalMinutes, c.DailyCostLimit, normalizeCostMultiplier(c.CostMultiplier), customRules, cooldownDetectionRules, c.ProxyURL, c.AvailableTimeStart, c.AvailableTimeEnd, c.RetryOtherKeysOnFailure, c.SameChannelRetries, c.Weight, nowUnix, nowUnix)
				if err != nil {
					return err
				}
				id, err = res.LastInsertId()
				if err != nil {
					return fmt.Errorf("get last insert id: %w", err)
				}
			}
		} else {
			// 显式主键：用于混合存储同步/恢复，保证两端主键一致
			if s.supportsONConflict() {
				_, err := s.execTx(ctx, tx, `
					INSERT INTO channels(id, name, url, priority, rpm_limit, max_concurrency, auth_type, oauth_credential, websockets, oauth_quota_passthrough, protocol_transform_mode, enabled, scheduled_check_enabled, scheduled_check_interval_minutes, scheduled_check_start_time, scheduled_check_model, reachability_enabled, reachability_interval_minutes, daily_cost_limit, cost_multiplier, custom_request_rules, cooldown_detection_rules, proxy_url, available_time_start, available_time_end, retry_other_keys_on_failure, same_channel_retries, weight, created_at, updated_at)
					VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
					`, id, c.Name, c.URLs, c.Priority, c.RPMLimit, c.MaxConcurrency, authType, c.OAuthCredential, c.Websockets, c.OAuthQuotaPassthrough,
					protocolTransformMode, c.Enabled, c.ScheduledCheckEnabled, c.ScheduledCheckIntervalMinutes, c.ScheduledCheckStartTime, c.ScheduledCheckModel, c.ReachabilityEnabled, c.ReachabilityIntervalMinutes, c.DailyCostLimit, normalizeCostMultiplier(c.CostMultiplier), customRules, cooldownDetectionRules, c.ProxyURL, c.AvailableTimeStart, c.AvailableTimeEnd, c.RetryOtherKeysOnFailure, c.SameChannelRetries, c.Weight, nowUnix, nowUnix)
				if err != nil {
					return err
				}
			} else {
				_, err := s.execTx(ctx, tx, `
					INSERT INTO channels(id, name, url, priority, rpm_limit, max_concurrency, auth_type, oauth_credential, websockets, oauth_quota_passthrough, protocol_transform_mode, enabled, scheduled_check_enabled, scheduled_check_interval_minutes, scheduled_check_start_time, scheduled_check_model, reachability_enabled, reachability_interval_minutes, daily_cost_limit, cost_multiplier, custom_request_rules, cooldown_detection_rules, proxy_url, available_time_start, available_time_end, retry_other_keys_on_failure, same_channel_retries, weight, created_at, updated_at)
					VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
					ON DUPLICATE KEY UPDATE
						name = VALUES(name),
						url = VALUES(url),
						priority = VALUES(priority),
						rpm_limit = VALUES(rpm_limit),
						max_concurrency = VALUES(max_concurrency),
						auth_type = VALUES(auth_type),
						oauth_credential = VALUES(oauth_credential),
						websockets = VALUES(websockets),
						oauth_quota_passthrough = VALUES(oauth_quota_passthrough),
						protocol_transform_mode = VALUES(protocol_transform_mode),
						enabled = VALUES(enabled),
						scheduled_check_enabled = VALUES(scheduled_check_enabled),
						scheduled_check_interval_minutes = VALUES(scheduled_check_interval_minutes),
						scheduled_check_start_time = VALUES(scheduled_check_start_time),
						scheduled_check_model = VALUES(scheduled_check_model),
						reachability_enabled = VALUES(reachability_enabled),
						reachability_interval_minutes = VALUES(reachability_interval_minutes),
						daily_cost_limit = VALUES(daily_cost_limit),
						cost_multiplier = VALUES(cost_multiplier),
						custom_request_rules = VALUES(custom_request_rules),
						cooldown_detection_rules = VALUES(cooldown_detection_rules),
						proxy_url = VALUES(proxy_url),
						retry_other_keys_on_failure = VALUES(retry_other_keys_on_failure),
						same_channel_retries = VALUES(same_channel_retries),
						weight = VALUES(weight),
						updated_at = VALUES(updated_at)
					`, id, c.Name, c.URLs, c.Priority, c.RPMLimit, c.MaxConcurrency, authType, c.OAuthCredential, c.Websockets, c.OAuthQuotaPassthrough,
					protocolTransformMode, c.Enabled, c.ScheduledCheckEnabled, c.ScheduledCheckIntervalMinutes, c.ScheduledCheckStartTime, c.ScheduledCheckModel, c.ReachabilityEnabled, c.ReachabilityIntervalMinutes, c.DailyCostLimit, normalizeCostMultiplier(c.CostMultiplier), customRules, cooldownDetectionRules, c.ProxyURL, c.AvailableTimeStart, c.AvailableTimeEnd, c.RetryOtherKeysOnFailure, c.SameChannelRetries, c.Weight, nowUnix, nowUnix)
				if err != nil {
					return err
				}
			}
		}

		// 保存模型数据到 channel_models 表
		if err := s.saveModelEntriesTx(ctx, tx, id, c.ModelEntries); err != nil {
			return fmt.Errorf("save model entries: %w", err)
		}
		if id != 0 {
			if err := s.syncPostgresIDSequence(ctx, tx, "channels"); err != nil {
				return err
			}
		}

		for _, key := range keys {
			if key == nil {
				return errors.New("api key cannot be nil")
			}
			key.ChannelID = id
		}
		if err := s.createAPIKeysBatchTx(ctx, tx, keys); err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	s.unmarkChannelDeleted(id)

	// 获取完整的配置信息
	config, err := s.GetConfig(ctx, id)
	if err != nil {
		return nil, err
	}

	return config, nil
}

// UpdateConfig 更新渠道配置
func (s *SQLStore) UpdateConfig(ctx context.Context, id int64, upd *model.Config) (*model.Config, error) {
	return s.updateConfig(ctx, id, upd, nil, false, nil)
}

/**
 * @brief 在一个事务中校验并写入渠道表单可编辑状态。
 * @param ctx 数据库操作上下文。
 * @param id 渠道 ID。
 * @param upd 待保存的配置。
 * @param keys Key 编辑值；原位更新时 nil 表示保留。
 * @param replaceKeys 是否整体替换 Key。
 * @param edit 表单编辑的前置条件及管理设置合并，普通存储调用传 nil。
 * @return 提交后的渠道数据。
 * @return 版本不匹配、参数非法、渠道不存在或持久化失败时返回错误。
 */
func (s *SQLStore) updateConfig(ctx context.Context, id int64, upd *model.Config, keys []*model.APIKey, replaceKeys bool, edit *channelEditUpdate) (*model.Config, error) {
	if upd == nil {
		return nil, errors.New("update payload cannot be nil")
	}

	// 确认目标存在，并禁止普通配置更新改变认证机制或私有凭证。
	existing, err := s.GetConfig(ctx, id)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(upd.AuthType) != "" {
		authType := model.NormalizeAuthType(upd.AuthType)
		if authType == "" {
			return nil, fmt.Errorf("invalid auth_type %q", upd.AuthType)
		}
		if authType != existing.GetAuthType() {
			return nil, errors.New("auth_type cannot be changed")
		}
	}

	if replaceKeys || keys != nil {
		if !model.UsesAPIKeyCredentials(existing.GetAuthType()) {
			return nil, errors.New("OAuth channel API keys are read-only")
		}
		for _, key := range keys {
			if key == nil || key.ChannelID != id {
				return nil, errors.New("replacement api key must belong to channel")
			}
		}
	}

	name := strings.TrimSpace(upd.Name)
	urls := upd.URLs.Clone()
	if err := urls.Normalize(); err != nil {
		return nil, err
	}
	if err := urls.ValidateForAuthType(existing.GetAuthType()); err != nil {
		return nil, err
	}
	if err := upd.NormalizeAvailableTime(); err != nil {
		return nil, err
	}
	if err := upd.NormalizeScheduledCheckSchedule(); err != nil {
		return nil, err
	}
	if err := upd.NormalizeReachabilitySettings(existing.GetAuthType()); err != nil {
		return nil, err
	}

	protocolTransformMode := upd.GetProtocolTransformMode()
	customRules, err := marshalCustomRequestRules(upd.CustomRequestRules)
	if err != nil {
		return nil, err
	}
	cooldownDetectionRules, err := marshalCooldownDetectionRules(upd.CooldownDetectionRules)
	if err != nil {
		return nil, err
	}
	updatedAtUnix := timeToUnix(time.Now())

	err = s.WithTransaction(ctx, func(tx *sql.Tx) error {
		var currentKeys []*model.APIKey
		if edit != nil {
			var err error
			currentKeys, err = s.checkChannelEditTx(ctx, tx, id, edit)
			if err != nil {
				return err
			}
		}
		// 更新渠道记录
		_, err := s.execTx(ctx, tx, `
			UPDATE channels
			SET name=?, url=?, priority=?, rpm_limit=?, max_concurrency=?, websockets=?, oauth_quota_passthrough=?, protocol_transform_mode=?, enabled=?, scheduled_check_enabled = ?, scheduled_check_interval_minutes = ?, scheduled_check_start_time = ?, scheduled_check_model=?, reachability_enabled=?, reachability_interval_minutes=?, daily_cost_limit=?, cost_multiplier=?, custom_request_rules=?, cooldown_detection_rules=?, proxy_url=?, available_time_start=?, available_time_end=?, retry_other_keys_on_failure=?, same_channel_retries=?, weight=?, updated_at=?
			WHERE id=?
			`, name, urls, upd.Priority, upd.RPMLimit, upd.MaxConcurrency, upd.Websockets, upd.OAuthQuotaPassthrough,
			protocolTransformMode, upd.Enabled, upd.ScheduledCheckEnabled, upd.ScheduledCheckIntervalMinutes, upd.ScheduledCheckStartTime, upd.ScheduledCheckModel, upd.ReachabilityEnabled, upd.ReachabilityIntervalMinutes, upd.DailyCostLimit, normalizeCostMultiplier(upd.CostMultiplier), customRules, cooldownDetectionRules, upd.ProxyURL, upd.AvailableTimeStart, upd.AvailableTimeEnd, upd.RetryOtherKeysOnFailure, upd.SameChannelRetries, upd.Weight, updatedAtUnix, id)
		if err != nil {
			return err
		}

		// 更新 channel_models 表（先删后插）
		if err := s.saveModelEntriesTx(ctx, tx, id, upd.ModelEntries); err != nil {
			return fmt.Errorf("save model entries: %w", err)
		}
		if !replaceKeys && keys != nil {
			if err := s.updateChannelEditKeysTx(ctx, tx, currentKeys, keys, updatedAtUnix); err != nil {
				return err
			}
		}
		if err := s.pruneAPIKeyAllowedModelsTx(ctx, tx, id, upd.ModelEntries, updatedAtUnix); err != nil {
			return fmt.Errorf("prune API key model scopes: %w", err)
		}
		if replaceKeys {
			replacement := keys
			if edit != nil {
				replacement = channelEditReplacementKeys(currentKeys, keys)
			}
			if _, err := s.execTx(ctx, tx, `DELETE FROM api_keys WHERE channel_id = ?`, id); err != nil {
				return err
			}
			if err := s.createAPIKeysBatchTx(ctx, tx, replacement); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	// 获取更新后的配置
	config, err := s.GetConfig(ctx, id)
	if err != nil {
		return nil, err
	}

	return config, nil
}

/**
 * @brief 仅在认证类型与旧凭证匹配时替换完整 OAuth 凭证。
 * @param ctx 存储操作上下文。
 * @param channelID 目标渠道 ID。
 * @param expectedAuthType 预期的 OAuth 认证类型。
 * @param expectedCredential 预期的旧凭证原文。
 * @param nextCredential 待写入的新凭证原文。
 * @return 成功替换时为 true；渠道不存在或身份已变化时为 false。
 * @return 凭证非法、取消或数据库失败时返回错误。
 */
func (s *SQLStore) CompareAndSwapOAuthCredential(
	ctx context.Context,
	channelID int64,
	expectedAuthType, expectedCredential, nextCredential string,
) (bool, error) {
	return s.compareAndSwapOAuthCredential(ctx, channelID, expectedAuthType, expectedCredential, nextCredential, false)
}

/**
 * @brief 在同一事务中替换 Accio 授权凭证并清理旧账号的额度和渠道冷却。
 * @param ctx 存储操作上下文。
 * @param channelID 目标渠道 ID。
 * @param expectedCredential 预期的旧凭证原文。
 * @param nextCredential 重授权后的完整凭证原文。
 * @return 成功重授权时为 true；渠道不存在或身份已变化时为 false。
 * @return 凭证非法、取消或数据库失败时返回错误。
 */
func (s *SQLStore) ReauthorizeAccioCredential(ctx context.Context, channelID int64, expectedCredential, nextCredential string) (bool, error) {
	return s.compareAndSwapOAuthCredential(ctx, channelID, model.AuthTypeAccioOAuth, expectedCredential, nextCredential, true)
}

/**
 * @brief 锁定渠道后比较并替换凭证，同时处理明确重授权要求的冷却清理。
 * @param ctx 存储操作上下文。
 * @param channelID 目标渠道 ID。
 * @param expectedAuthType 预期的 OAuth 认证类型。
 * @param expectedCredential 预期的旧凭证原文。
 * @param nextCredential 待写入的新凭证原文。
 * @param reauthorizeAccio true 时清理 Accio 账号及渠道冷却，普通令牌刷新保留冷却。
 * @return 成功替换时为 true；渠道不存在或身份已变化时为 false。
 * @return 凭证非法、取消或数据库失败时返回错误。
 */
func (s *SQLStore) compareAndSwapOAuthCredential(ctx context.Context, channelID int64, expectedAuthType, expectedCredential, nextCredential string, reauthorizeAccio bool) (bool, error) {
	authType := model.NormalizeAuthType(expectedAuthType)
	if authType == "" || model.UsesAPIKeyCredentials(authType) {
		return false, errors.New("OAuth auth type is invalid")
	}
	if strings.TrimSpace(expectedCredential) == "" {
		return false, errors.New("expected OAuth credential cannot be empty")
	}
	if strings.TrimSpace(nextCredential) == "" {
		return false, errors.New("next OAuth credential cannot be empty")
	}
	matched := false
	err := s.WithTransaction(ctx, func(tx *sql.Tx) error {
		matched = false
		currentAuthType, currentCredential, loadErr := s.loadOAuthCredentialForUpdate(ctx, tx, channelID)
		if errors.Is(loadErr, sql.ErrNoRows) {
			return nil
		}
		if loadErr != nil {
			return loadErr
		}
		if currentAuthType != authType || currentCredential != expectedCredential {
			return nil
		}
		query := `UPDATE channels SET oauth_credential = ?, updated_at = ?`
		if reauthorizeAccio {
			query += `, cooldown_until = 0, cooldown_duration_ms = 0`
		}
		if _, updateErr := s.execTx(ctx, tx, query+` WHERE id = ?`, nextCredential, timeToUnix(time.Now()), channelID); updateErr != nil {
			return updateErr
		}
		if reauthorizeAccio {
			if _, err := s.execTx(ctx, tx, `DELETE FROM channel_model_cooldowns WHERE channel_id = ? AND cooldown_duration_ms < 0`, channelID); err != nil {
				return fmt.Errorf("clear Accio quota cooldowns: %w", err)
			}
		}
		matched = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("compare and swap OAuth credential: %w", err)
	}
	return matched, nil
}

// CompareAndSwapOAuthUsage persists a validated quota sample. Costs are summed
// by readers, never inside this write transaction.
func (s *SQLStore) CompareAndSwapOAuthUsage(
	ctx context.Context,
	channelID int64,
	expectedAuthType, expectedCredential, nextCredential string,
) (bool, error) {
	if model.TracksQuotaCost(model.NormalizeAuthType(expectedAuthType)) {
		if err := validateOAuthQuotaCostCredential(channelID, nextCredential); err != nil {
			return false, err
		}
	}
	return s.CompareAndSwapOAuthCredential(ctx, channelID, expectedAuthType, expectedCredential, nextCredential)
}

// CompareAndSwapChannelManagement replaces the private management envelope of
// an API-key channel while the complete previously persisted payload matches.
func (s *SQLStore) CompareAndSwapChannelManagement(
	ctx context.Context,
	channelID int64,
	expectedEnvelope, nextEnvelope string,
) (bool, error) {
	if nextEnvelope != "" {
		envelope, err := model.ParseChannelManagementEnvelope(nextEnvelope)
		if err != nil {
			return false, fmt.Errorf("invalid next channel management envelope: %w", err)
		}
		nextEnvelope, err = envelope.Marshal()
		if err != nil {
			return false, fmt.Errorf("marshal next channel management envelope: %w", err)
		}
	}

	matched := false
	err := s.WithTransaction(ctx, func(tx *sql.Tx) error {
		currentAuthType, currentEnvelope, loadErr := s.loadOAuthCredentialForUpdate(ctx, tx, channelID)
		if errors.Is(loadErr, sql.ErrNoRows) {
			return nil
		}
		if loadErr != nil {
			return loadErr
		}
		if currentAuthType != model.AuthTypeAPIKey || currentEnvelope != expectedEnvelope {
			return nil
		}
		if _, updateErr := s.execTx(ctx, tx, `
			UPDATE channels SET oauth_credential = ?, updated_at = ? WHERE id = ?
		`, nextEnvelope, timeToUnix(time.Now()), channelID); updateErr != nil {
			return updateErr
		}
		matched = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("compare and swap channel management envelope: %w", err)
	}
	return matched, nil
}

// DisableOAuthChannelIfCredentialMatches disables an OAuth channel only while
// the persisted provider and complete credential still match the rejected
// snapshot. A stale proxy request must never disable a concurrently
// reauthorized channel.
func (s *SQLStore) DisableOAuthChannelIfCredentialMatches(
	ctx context.Context,
	channelID int64,
	expectedAuthType, expectedCredential string,
) (bool, error) {
	authType := model.NormalizeAuthType(expectedAuthType)
	if authType == "" || model.UsesAPIKeyCredentials(authType) {
		return false, errors.New("OAuth auth type is invalid")
	}
	if strings.TrimSpace(expectedCredential) == "" {
		return false, errors.New("expected OAuth credential cannot be empty")
	}

	result, err := s.ExecContext(ctx, `
		UPDATE channels
		SET enabled = 0, cooldown_until = 0, cooldown_duration_ms = 0, updated_at = ?
		WHERE id = ? AND enabled = 1 AND auth_type = ? AND oauth_credential = ?
	`, timeToUnix(time.Now()), channelID, authType, expectedCredential)
	if err != nil {
		return false, fmt.Errorf("disable rejected OAuth channel: %w", err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read disabled OAuth channel result: %w", err)
	}
	return rowsAffected > 0, nil
}

func (s *SQLStore) loadOAuthCredentialForUpdate(ctx context.Context, tx *sql.Tx, channelID int64) (string, string, error) {
	query := `SELECT auth_type, COALESCE(oauth_credential, '') FROM channels WHERE id = ?`
	if s.supportsRowLock() {
		query += ` FOR UPDATE`
	}
	var authType, credential string
	err := s.queryRowTx(ctx, tx, query, channelID).Scan(&authType, &credential)
	return authType, credential, err
}

// SyncConfigReplica idempotently mirrors a complete channel snapshot while
// preserving the SQLite-assigned ID. It is intentionally absent from Store.
func (s *SQLStore) SyncConfigReplica(ctx context.Context, cfg *model.Config) error {
	err := s.WithTransaction(ctx, func(tx *sql.Tx) error {
		return s.syncConfigReplicaTx(ctx, tx, cfg)
	})
	if err != nil {
		return fmt.Errorf("sync config replica: %w", err)
	}
	s.unmarkChannelDeleted(cfg.ID)
	return nil
}

/**
 * @brief 在副本中按原 ID 保存渠道配置及模型状态。
 * @param ctx 数据库操作上下文。
 * @param tx 副本写事务。
 * @param cfg 源库的完整渠道快照。
 * @return 快照校验或写入失败时返回错误。
 */
func (s *SQLStore) syncConfigReplicaTx(ctx context.Context, tx *sql.Tx, cfg *model.Config) error {
	if cfg == nil || cfg.ID <= 0 {
		return errors.New("replica config is invalid")
	}
	cfg = cfg.Clone()
	if err := cfg.NormalizeScheduledCheckSchedule(); err != nil {
		return err
	}
	authType := cfg.GetAuthType()
	if err := cfg.NormalizeReachabilitySettings(authType); err != nil {
		return err
	}
	if !model.UsesAPIKeyCredentials(authType) && strings.TrimSpace(cfg.OAuthCredential) == "" {
		return errors.New("replica OAuth config is invalid")
	}
	name := cfg.Name
	urls := cfg.URLs.Clone()
	protocolTransformMode := cfg.ProtocolTransformMode
	customRules, err := marshalCustomRequestRules(cfg.CustomRequestRules)
	if err != nil {
		return err
	}
	cooldownDetectionRules, err := marshalCooldownDetectionRules(cfg.CooldownDetectionRules)
	if err != nil {
		return err
	}
	nowUnix := timeToUnix(time.Now())
	var conflictingID int64
	conflictErr := s.queryRowTx(ctx, tx, `SELECT id FROM channels WHERE name = ? AND id <> ?`, name, cfg.ID).Scan(&conflictingID)
	if conflictErr == nil {
		if err := s.deleteChannelReplicaTx(ctx, tx, conflictingID); err != nil {
			return err
		}
	} else if !errors.Is(conflictErr, sql.ErrNoRows) {
		return conflictErr
	}

	currentAuthType, _, loadErr := s.loadOAuthCredentialForUpdate(ctx, tx, cfg.ID)
	switch {
	case errors.Is(loadErr, sql.ErrNoRows):
		if _, insertErr := s.execTx(ctx, tx, `
					INSERT INTO channels(id, name, url, priority, rpm_limit, max_concurrency, auth_type, oauth_credential, websockets, oauth_quota_passthrough, protocol_transform_mode, enabled, scheduled_check_enabled, scheduled_check_interval_minutes, scheduled_check_start_time, scheduled_check_model, reachability_enabled, reachability_interval_minutes, cooldown_until, cooldown_duration_ms, daily_cost_limit, cost_multiplier, custom_request_rules, cooldown_detection_rules, proxy_url, available_time_start, available_time_end, retry_other_keys_on_failure, same_channel_retries, weight, created_at, updated_at)
					VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				`, cfg.ID, name, urls, cfg.Priority, cfg.RPMLimit, cfg.MaxConcurrency, authType, cfg.OAuthCredential,
			cfg.Websockets, cfg.OAuthQuotaPassthrough, protocolTransformMode, cfg.Enabled, cfg.ScheduledCheckEnabled, cfg.ScheduledCheckIntervalMinutes, cfg.ScheduledCheckStartTime, cfg.ScheduledCheckModel, cfg.ReachabilityEnabled, cfg.ReachabilityIntervalMinutes,
			cfg.CooldownUntil, cfg.CooldownDurationMs, cfg.DailyCostLimit, normalizeCostMultiplier(cfg.CostMultiplier),
			customRules, cooldownDetectionRules, cfg.ProxyURL, cfg.AvailableTimeStart, cfg.AvailableTimeEnd, cfg.RetryOtherKeysOnFailure, cfg.SameChannelRetries, cfg.Weight, nowUnix, nowUnix); insertErr != nil {
			return insertErr
		}
	case loadErr != nil:
		return loadErr
	case model.NormalizeAuthType(currentAuthType) != authType:
		if err := s.replaceChannelSchedulingReplicaTx(ctx, tx, cfg.ID); err != nil {
			return err
		}
		if _, insertErr := s.execTx(ctx, tx, `
					INSERT INTO channels(id, name, url, priority, rpm_limit, max_concurrency, auth_type, oauth_credential, websockets, oauth_quota_passthrough, protocol_transform_mode, enabled, scheduled_check_enabled, scheduled_check_interval_minutes, scheduled_check_start_time, scheduled_check_model, reachability_enabled, reachability_interval_minutes, cooldown_until, cooldown_duration_ms, daily_cost_limit, cost_multiplier, custom_request_rules, cooldown_detection_rules, proxy_url, available_time_start, available_time_end, retry_other_keys_on_failure, same_channel_retries, weight, created_at, updated_at)
					VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				`, cfg.ID, name, urls, cfg.Priority, cfg.RPMLimit, cfg.MaxConcurrency, authType, cfg.OAuthCredential,
			cfg.Websockets, cfg.OAuthQuotaPassthrough, protocolTransformMode, cfg.Enabled, cfg.ScheduledCheckEnabled, cfg.ScheduledCheckIntervalMinutes, cfg.ScheduledCheckStartTime, cfg.ScheduledCheckModel, cfg.ReachabilityEnabled, cfg.ReachabilityIntervalMinutes,
			cfg.CooldownUntil, cfg.CooldownDurationMs, cfg.DailyCostLimit, normalizeCostMultiplier(cfg.CostMultiplier),
			customRules, cooldownDetectionRules, cfg.ProxyURL, cfg.AvailableTimeStart, cfg.AvailableTimeEnd, cfg.RetryOtherKeysOnFailure, cfg.SameChannelRetries, cfg.Weight, nowUnix, nowUnix); insertErr != nil {
			return insertErr
		}
	default:
		if _, updateErr := s.execTx(ctx, tx, `
					UPDATE channels SET
					name = ?, url = ?, priority = ?, rpm_limit = ?, max_concurrency = ?, oauth_credential = ?,
					websockets = ?, oauth_quota_passthrough = ?, protocol_transform_mode = ?, enabled = ?, scheduled_check_enabled = ?, scheduled_check_interval_minutes = ?, scheduled_check_start_time = ?,
					scheduled_check_model = ?, reachability_enabled = ?, reachability_interval_minutes = ?, cooldown_until = ?, cooldown_duration_ms = ?, daily_cost_limit = ?,
					cost_multiplier = ?, custom_request_rules = ?, cooldown_detection_rules = ?, proxy_url = ?, available_time_start = ?, available_time_end = ?,
					retry_other_keys_on_failure = ?, same_channel_retries = ?, weight = ?, updated_at = ?
				WHERE id = ?
			`, name, urls, cfg.Priority, cfg.RPMLimit, cfg.MaxConcurrency, cfg.OAuthCredential,
			cfg.Websockets, cfg.OAuthQuotaPassthrough, protocolTransformMode, cfg.Enabled, cfg.ScheduledCheckEnabled, cfg.ScheduledCheckIntervalMinutes, cfg.ScheduledCheckStartTime,
			cfg.ScheduledCheckModel, cfg.ReachabilityEnabled, cfg.ReachabilityIntervalMinutes, cfg.CooldownUntil, cfg.CooldownDurationMs, cfg.DailyCostLimit,
			normalizeCostMultiplier(cfg.CostMultiplier), customRules, cooldownDetectionRules, cfg.ProxyURL, cfg.AvailableTimeStart, cfg.AvailableTimeEnd,
			cfg.RetryOtherKeysOnFailure, cfg.SameChannelRetries, cfg.Weight, nowUnix, cfg.ID); updateErr != nil {
			return updateErr
		}
	}
	if err := s.saveModelEntriesTx(ctx, tx, cfg.ID, cfg.ModelEntries); err != nil {
		return fmt.Errorf("sync replica models: %w", err)
	}
	return s.syncPostgresIDSequence(ctx, tx, "channels")
}

// SyncOAuthConfigReplica keeps the stricter OAuth-only contract used by
// startup restore and older callers.
func (s *SQLStore) SyncOAuthConfigReplica(ctx context.Context, cfg *model.Config) error {
	if cfg == nil || !cfg.UsesOAuth() {
		return errors.New("OAuth replica config is invalid")
	}
	err := s.WithTransaction(ctx, func(tx *sql.Tx) error {
		currentAuthType, _, loadErr := s.loadOAuthCredentialForUpdate(ctx, tx, cfg.ID)
		if loadErr == nil && model.NormalizeAuthType(currentAuthType) != cfg.GetAuthType() {
			return errors.New("OAuth replica provider does not match existing channel")
		}
		if loadErr != nil && !errors.Is(loadErr, sql.ErrNoRows) {
			return loadErr
		}
		return s.syncConfigReplicaTx(ctx, tx, cfg)
	})
	if err != nil {
		return fmt.Errorf("sync OAuth config replica: %w", err)
	}
	s.unmarkChannelDeleted(cfg.ID)
	return nil
}

// UpdateModelStateIfSnapshotMatches commits only model state, after checking
// the credential and the complete model snapshot in one transaction.
func (s *SQLStore) UpdateModelStateIfSnapshotMatches(
	ctx context.Context,
	expected *model.Config,
	modelEntries []model.ModelEntry,
	scheduledCheckModel string,
	maxConcurrency *int,
) (bool, error) {
	return s.updateModelStateIfSnapshotMatches(ctx, expected, modelEntries, scheduledCheckModel, maxConcurrency, nil, nil, false)
}

// UpdateModelStateAndAPIKeyScopesIfSnapshotMatches commits discovery only while
// both channel model state and the bound key identities and policies still match.
func (s *SQLStore) UpdateModelStateAndAPIKeyScopesIfSnapshotMatches(ctx context.Context, expected *model.Config, modelEntries []model.ModelEntry, scheduledCheckModel string, keys []*model.APIKey, scopes map[int]model.APIKeyModelScope) (bool, error) {
	return s.updateModelStateIfSnapshotMatches(ctx, expected, modelEntries, scheduledCheckModel, nil, keys, scopes, true)
}

func (s *SQLStore) updateModelStateIfSnapshotMatches(ctx context.Context, expected *model.Config, modelEntries []model.ModelEntry, scheduledCheckModel string, maxConcurrency *int, keys []*model.APIKey, scopes map[int]model.APIKeyModelScope, checkKeys bool) (bool, error) {
	if expected == nil || expected.ID <= 0 {
		return false, errors.New("expected model state is required")
	}
	authType := expected.GetAuthType()
	if !model.UsesAPIKeyCredentials(authType) && strings.TrimSpace(expected.OAuthCredential) == "" {
		return false, errors.New("expected OAuth credential cannot be empty")
	}
	matched := false
	err := s.WithTransaction(ctx, func(tx *sql.Tx) error {
		matched = false
		currentAuthType, currentCredential, loadErr := s.loadOAuthCredentialForUpdate(ctx, tx, expected.ID)
		if errors.Is(loadErr, sql.ErrNoRows) {
			return nil
		}
		if loadErr != nil {
			return loadErr
		}
		if model.NormalizeAuthType(currentAuthType) != authType || currentCredential != expected.OAuthCredential {
			return nil
		}
		var currentScheduledCheckModel string
		if err := s.queryRowTx(ctx, tx, `SELECT scheduled_check_model FROM channels WHERE id = ?`, expected.ID).Scan(&currentScheduledCheckModel); err != nil {
			return err
		}
		if currentScheduledCheckModel != expected.ScheduledCheckModel {
			return nil
		}
		rows, err := s.queryTx(ctx, tx, `
			SELECT model, redirect_model, disabled, pricing, model_variants
			FROM channel_models WHERE channel_id = ? ORDER BY created_at ASC, model ASC
		`, expected.ID)
		if err != nil {
			return fmt.Errorf("load current OAuth models: %w", err)
		}
		var currentEntries []model.ModelEntry
		for rows.Next() {
			entries, scanErr := scanModelEntry(rows, nil)
			if scanErr != nil {
				_ = rows.Close()
				return fmt.Errorf("scan current OAuth models: %w", scanErr)
			}
			currentEntries = append(currentEntries, entries...)
		}
		readErr := rows.Err()
		_ = rows.Close()
		if readErr != nil {
			return fmt.Errorf("read current OAuth models: %w", readErr)
		}
		if !modelEntrySlicesEqual(currentEntries, expected.ModelEntries) {
			return nil
		}
		if checkKeys && !expected.UsesOAuth() {
			keysMatch, err := s.apiKeyScopesMatchTx(ctx, tx, expected.ID, keys)
			if err != nil {
				return err
			}
			if !keysMatch {
				return nil
			}
			if len(scopes) > 0 {
				if err := s.updateAPIKeyModelScopesTx(ctx, tx, expected.ID, scopes); err != nil {
					return err
				}
			}
		}

		if err := s.saveModelEntriesTx(ctx, tx, expected.ID, modelEntries); err != nil {
			return fmt.Errorf("save model state: %w", err)
		}
		updatedAt := timeToUnix(time.Now())
		if err := s.pruneAPIKeyAllowedModelsTx(ctx, tx, expected.ID, modelEntries, updatedAt); err != nil {
			return fmt.Errorf("prune API key model scopes: %w", err)
		}
		var updateErr error
		if maxConcurrency == nil {
			_, updateErr = s.execTx(ctx, tx, `
				UPDATE channels SET scheduled_check_model = ?, updated_at = ? WHERE id = ?
			`, scheduledCheckModel, updatedAt, expected.ID)
		} else {
			_, updateErr = s.execTx(ctx, tx, `
				UPDATE channels SET scheduled_check_model = ?, max_concurrency = ?, updated_at = ? WHERE id = ?
			`, scheduledCheckModel, *maxConcurrency, updatedAt, expected.ID)
		}
		if updateErr != nil {
			return updateErr
		}
		matched = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("update model state: %w", err)
	}
	return matched, nil
}

// UpdateChannelEnabled updates only the enabled flag.
// The full UpdateConfig path rewrites models and reloads the
// config before writing. A switch click must not pay that cost.
func (s *SQLStore) UpdateChannelEnabled(ctx context.Context, id int64, enabled bool) (*model.Config, error) {
	updatedAtUnix := timeToUnix(time.Now())
	result, err := s.ExecContext(ctx, `
		UPDATE channels
		SET enabled = ?, updated_at = ?
		WHERE id = ?
	`, enabled, updatedAtUnix, id)
	if err != nil {
		return nil, fmt.Errorf("update channel enabled: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err == nil && rowsAffected == 0 {
		cfg, getErr := s.GetConfig(ctx, id)
		if getErr != nil {
			return nil, getErr
		}
		return cfg, nil
	}

	config, err := s.GetConfig(ctx, id)
	if err != nil {
		return nil, err
	}
	return config, nil
}

// BatchPatchConfigs atomically changes only the explicitly requested channel fields.
func (s *SQLStore) BatchPatchConfigs(ctx context.Context, channelIDs []int64, patch model.BatchConfigPatch) (model.BatchConfigPatchResult, error) {
	channelIDs = normalizeBatchPatchChannelIDs(channelIDs)
	if len(channelIDs) == 0 {
		return model.BatchConfigPatchResult{}, nil
	}

	patch, err := patch.Normalize()
	if err != nil {
		return model.BatchConfigPatchResult{}, err
	}

	result := model.BatchConfigPatchResult{}
	err = s.WithTransaction(ctx, func(tx *sql.Tx) error {
		states, err := s.loadBatchConfigPatchStates(ctx, tx, channelIDs, patch.ModelImportMode != "", patch.CostMultiplier != nil)
		if err != nil {
			return err
		}

		for _, channelID := range channelIDs {
			state, ok := states[channelID]
			if !ok {
				result.NotFound = append(result.NotFound, channelID)
				continue
			}
			// Resolve the full next state so omitted fields remain untouched.
			nextPriority := state.priority
			if patch.Priority != nil {
				nextPriority = *patch.Priority
			}
			nextWeight := state.weight
			if patch.Weight != nil {
				nextWeight = *patch.Weight
			}
			// 倍率属于凭证：api_key 渠道批量设置落到该渠道全部 Key，OAuth 渠道维持渠道级列。
			nextCostMultiplier := state.costMultiplier
			keyMultiplierChanged := false
			if patch.CostMultiplier != nil {
				if model.UsesAPIKeyCredentials(state.authType) {
					targetMultiplier := normalizeCostMultiplier(*patch.CostMultiplier)
					for _, currentMultiplier := range state.keyCostMultipliers {
						if currentMultiplier != targetMultiplier {
							keyMultiplierChanged = true
							break
						}
					}
				} else {
					nextCostMultiplier = *patch.CostMultiplier
				}
			}
			nextDailyCostLimit := state.dailyCostLimit
			if patch.DailyCostLimit != nil {
				nextDailyCostLimit = *patch.DailyCostLimit
			}
			nextRPMLimit := state.rpmLimit
			if patch.RPMLimit != nil {
				nextRPMLimit = *patch.RPMLimit
			}
			nextMaxConcurrency := state.maxConcurrency
			if patch.MaxConcurrency != nil {
				nextMaxConcurrency = *patch.MaxConcurrency
			}
			nextProtocolMode := state.protocolTransformMode
			if patch.ProtocolTransformMode != nil {
				nextProtocolMode = *patch.ProtocolTransformMode
			}
			nextProxyURL := state.proxyURL
			if patch.ProxyURL != nil {
				nextProxyURL = *patch.ProxyURL
			}
			nextScheduledCheckModel := state.scheduledCheckModel
			nextModels := state.modelEntries
			modelsChanged := false
			if patch.ModelImportMode != "" {
				// Model imports are independent of the channel authentication type.
				var importErr error
				nextModels, importErr = importedModelEntries(state.modelEntries, patch.ModelEntries, patch.ModelImportMode)
				if importErr != nil {
					return fmt.Errorf("channel %d: %w", channelID, importErr)
				}
				modelsChanged = !modelEntrySlicesEqual(state.modelEntries, nextModels)
				nextScheduledCheckModel = reconciledScheduledCheckModel(nextScheduledCheckModel, nextModels)
			}

			channelChanged := state.priority != nextPriority ||
				state.weight != nextWeight ||
				state.costMultiplier != nextCostMultiplier ||
				state.dailyCostLimit != nextDailyCostLimit ||
				state.rpmLimit != nextRPMLimit ||
				state.maxConcurrency != nextMaxConcurrency ||
				state.protocolTransformMode != nextProtocolMode ||
				state.proxyURL != nextProxyURL ||
				state.scheduledCheckModel != nextScheduledCheckModel
			changed := channelChanged || keyMultiplierChanged || modelsChanged
			if !changed {
				result.Unchanged++
				continue
			}

			updatedAtUnix := timeToUnix(time.Now())
			if channelChanged || modelsChanged {
				if _, err := s.execTx(ctx, tx, `
					UPDATE channels
					SET priority = ?, weight = ?, cost_multiplier = ?, daily_cost_limit = ?, rpm_limit = ?, max_concurrency = ?,
						protocol_transform_mode = ?, proxy_url = ?, scheduled_check_model = ?, updated_at = ?
					WHERE id = ?
				`, nextPriority, nextWeight, nextCostMultiplier, nextDailyCostLimit, nextRPMLimit, nextMaxConcurrency,
					nextProtocolMode, nextProxyURL, nextScheduledCheckModel, updatedAtUnix, channelID); err != nil {
					return fmt.Errorf("patch channel %d: %w", channelID, err)
				}
			}
			if keyMultiplierChanged {
				if _, err := s.execTx(ctx, tx, `
					UPDATE api_keys SET cost_multiplier = ?, updated_at = ? WHERE channel_id = ?
				`, normalizeCostMultiplier(*patch.CostMultiplier), updatedAtUnix, channelID); err != nil {
					return fmt.Errorf("patch channel %d api key cost multipliers: %w", channelID, err)
				}
			}
			if modelsChanged {
				if err := s.saveModelEntriesTx(ctx, tx, channelID, nextModels); err != nil {
					return fmt.Errorf("patch channel %d models: %w", channelID, err)
				}
				if err := s.pruneAPIKeyAllowedModelsTx(ctx, tx, channelID, nextModels, updatedAtUnix); err != nil {
					return fmt.Errorf("patch channel %d API key model scopes: %w", channelID, err)
				}
			}
			result.Updated++
		}
		return nil
	})
	if err != nil {
		return model.BatchConfigPatchResult{}, err
	}
	return result, nil
}

// BatchDeleteModels atomically removes selected models from multiple channels.
func (s *SQLStore) BatchDeleteModels(ctx context.Context, operations []model.BatchModelDeleteOperation) (model.BatchModelDeleteResult, error) {
	operations = normalizeBatchModelDeleteOperations(operations)
	if len(operations) == 0 {
		return model.BatchModelDeleteResult{}, nil
	}

	channelIDs := make([]int64, len(operations))
	for i, operation := range operations {
		channelIDs[i] = operation.ChannelID
	}

	result := model.BatchModelDeleteResult{}
	err := s.WithTransaction(ctx, func(tx *sql.Tx) error {
		states, err := s.loadBatchConfigPatchStates(ctx, tx, channelIDs, true, false)
		if err != nil {
			return err
		}

		for _, operation := range operations {
			state, ok := states[operation.ChannelID]
			if !ok {
				result.NotFound = append(result.NotFound, operation.ChannelID)
				continue
			}

			toDelete := make(map[string]struct{}, len(operation.Models))
			for _, name := range operation.Models {
				toDelete[strings.ToLower(name)] = struct{}{}
			}
			remaining := make([]model.ModelEntry, 0, len(state.modelEntries))
			for _, entry := range state.modelEntries {
				if _, remove := toDelete[strings.ToLower(entry.Model)]; !remove {
					remaining = append(remaining, entry)
				}
			}
			if len(remaining) == len(state.modelEntries) {
				result.Unchanged++
				continue
			}

			updatedAtUnix := timeToUnix(time.Now())
			scheduledCheckModel := reconciledScheduledCheckModel(state.scheduledCheckModel, remaining)
			if _, err := s.execTx(ctx, tx, `
				UPDATE channels
				SET scheduled_check_model = ?, updated_at = ?
				WHERE id = ?
			`, scheduledCheckModel, updatedAtUnix, operation.ChannelID); err != nil {
				return fmt.Errorf("delete models from channel %d: %w", operation.ChannelID, err)
			}
			if err := s.saveModelEntriesTx(ctx, tx, operation.ChannelID, remaining); err != nil {
				return fmt.Errorf("save models after deleting from channel %d: %w", operation.ChannelID, err)
			}
			if err := s.pruneAPIKeyAllowedModelsTx(ctx, tx, operation.ChannelID, remaining, updatedAtUnix); err != nil {
				return fmt.Errorf("prune API key model scopes for channel %d: %w", operation.ChannelID, err)
			}
			result.Updated++
		}
		return nil
	})
	if err != nil {
		return model.BatchModelDeleteResult{}, err
	}
	return result, nil
}

type batchConfigPatchState struct {
	priority              int
	weight                int
	costMultiplier        float64
	dailyCostLimit        float64
	rpmLimit              int
	maxConcurrency        int
	protocolTransformMode string
	proxyURL              string
	scheduledCheckModel   string
	authType              string
	modelEntries          []model.ModelEntry
	keyCostMultipliers    []float64
}

func normalizeBatchPatchChannelIDs(channelIDs []int64) []int64 {
	seen := make(map[int64]struct{}, len(channelIDs))
	result := make([]int64, 0, len(channelIDs))
	for _, channelID := range channelIDs {
		if channelID <= 0 {
			continue
		}
		if _, ok := seen[channelID]; ok {
			continue
		}
		seen[channelID] = struct{}{}
		result = append(result, channelID)
	}
	return result
}

func normalizeBatchModelDeleteOperations(operations []model.BatchModelDeleteOperation) []model.BatchModelDeleteOperation {
	positions := make(map[int64]int, len(operations))
	result := make([]model.BatchModelDeleteOperation, 0, len(operations))
	for _, operation := range operations {
		if operation.ChannelID <= 0 {
			continue
		}
		if index, ok := positions[operation.ChannelID]; ok {
			result[index].Models = append(result[index].Models, operation.Models...)
			continue
		}
		positions[operation.ChannelID] = len(result)
		result = append(result, model.BatchModelDeleteOperation{
			ChannelID: operation.ChannelID,
			Models:    append([]string(nil), operation.Models...),
		})
	}
	return result
}

func (s *SQLStore) loadBatchConfigPatchStates(ctx context.Context, tx *sql.Tx, channelIDs []int64, withModels, withKeyMultipliers bool) (map[int64]*batchConfigPatchState, error) {
	placeholders := make([]string, len(channelIDs))
	args := make([]any, len(channelIDs))
	for i, channelID := range channelIDs {
		placeholders[i] = "?"
		args[i] = channelID
	}

	//nolint:gosec // placeholders are generated internally and contain only "?".
	query := `SELECT id, priority, weight, cost_multiplier, daily_cost_limit, rpm_limit, max_concurrency,
		protocol_transform_mode, proxy_url, scheduled_check_model, auth_type
		FROM channels WHERE id IN (` + strings.Join(placeholders, ",") + `) ORDER BY id`
	if s.supportsRowLock() {
		query += ` FOR UPDATE`
	}
	rows, err := tx.QueryContext(ctx, s.q(query), normalizeSQLArgs(args)...)
	if err != nil {
		return nil, fmt.Errorf("query channels for batch patch: %w", err)
	}
	states := make(map[int64]*batchConfigPatchState, len(channelIDs))
	for rows.Next() {
		var channelID int64
		state := &batchConfigPatchState{}
		if err := rows.Scan(
			&channelID, &state.priority, &state.weight, &state.costMultiplier, &state.dailyCostLimit, &state.rpmLimit, &state.maxConcurrency,
			&state.protocolTransformMode, &state.proxyURL, &state.scheduledCheckModel, &state.authType,
		); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan channel for batch patch: %w", err)
		}
		states[channelID] = state
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate channels for batch patch: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close channels for batch patch: %w", err)
	}
	if len(states) == 0 {
		return states, nil
	}

	if withModels {
		modelRows, err := tx.QueryContext(ctx, s.q(`SELECT channel_id, model, redirect_model, disabled, pricing, model_variants
			FROM channel_models WHERE channel_id IN (`+strings.Join(placeholders, ",")+`)
			ORDER BY channel_id, created_at ASC, model ASC`), normalizeSQLArgs(args)...)
		if err != nil {
			return nil, fmt.Errorf("query models for batch patch: %w", err)
		}
		for modelRows.Next() {
			var channelID int64
			entries, err := scanModelEntry(modelRows, &channelID)
			if err != nil {
				_ = modelRows.Close()
				return nil, fmt.Errorf("scan model for batch patch: %w", err)
			}
			if state := states[channelID]; state != nil {
				state.modelEntries = append(state.modelEntries, entries...)
			}
		}
		if err := modelRows.Err(); err != nil {
			_ = modelRows.Close()
			return nil, fmt.Errorf("iterate models for batch patch: %w", err)
		}
		if err := modelRows.Close(); err != nil {
			return nil, fmt.Errorf("close models for batch patch: %w", err)
		}
	}
	if !withKeyMultipliers {
		return states, nil
	}

	keyRows, err := tx.QueryContext(ctx, s.q(`SELECT channel_id, cost_multiplier
		FROM api_keys WHERE channel_id IN (`+strings.Join(placeholders, ",")+`)
		ORDER BY channel_id, key_index ASC`), normalizeSQLArgs(args)...)
	if err != nil {
		return nil, fmt.Errorf("query API key multipliers for batch patch: %w", err)
	}
	for keyRows.Next() {
		var channelID int64
		var multiplier float64
		if err := keyRows.Scan(&channelID, &multiplier); err != nil {
			_ = keyRows.Close()
			return nil, fmt.Errorf("scan API key multiplier for batch patch: %w", err)
		}
		if state := states[channelID]; state != nil {
			state.keyCostMultipliers = append(state.keyCostMultipliers, multiplier)
		}
	}
	if err := keyRows.Err(); err != nil {
		_ = keyRows.Close()
		return nil, fmt.Errorf("iterate API key multipliers for batch patch: %w", err)
	}
	if err := keyRows.Close(); err != nil {
		return nil, fmt.Errorf("close API key multipliers for batch patch: %w", err)
	}
	return states, nil
}

func importedModelEntries(existing, imported []model.ModelEntry, mode string) ([]model.ModelEntry, error) {
	if mode == model.ModelImportModeReplace {
		// 替换只重建模型列表：导入格式不表达价格，保留模型的渠道价格沿用原值。
		return model.CarryModelPricing(existing, imported), nil
	}
	merged := append([]model.ModelEntry(nil), existing...)
	seen := make(map[model.ModelEntryIdentity]struct{}, len(existing)+len(imported))
	for _, entry := range existing {
		seen[entry.Identity()] = struct{}{}
	}
	for _, entry := range imported {
		key := entry.Identity()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		merged = append(merged, entry)
	}
	// 大小写、多行、思考后缀全部交给同一条规则，与单渠道 HandleAddModels 一致。
	return model.ValidateModelEntries(merged)
}

func modelEntrySlicesEqual(left, right []model.ModelEntry) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if !left[i].Equal(right[i]) {
			return false
		}
	}
	return true
}

type modelEntryScanner interface {
	Scan(dest ...any) error
}

// scanModelEntry expands one channel_models record into its ordered model rows.
// channelID 非 nil 时先读取前置的 channel_id 列。
func scanModelEntry(row modelEntryScanner, channelID *int64) ([]model.ModelEntry, error) {
	var entry model.ModelEntry
	var pricing, variants sql.NullString
	dest := []any{&entry.Model, &entry.RedirectModel, &entry.Disabled, &pricing, &variants}
	if channelID != nil {
		dest = append([]any{channelID}, dest...)
	}
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	if variants.Valid {
		decoder := json.NewDecoder(strings.NewReader(variants.String))
		decoder.DisallowUnknownFields()
		var entries []model.ModelEntry
		if err := decoder.Decode(&entries); err != nil {
			return nil, fmt.Errorf("model %q: decode model_variants: %w", entry.Model, err)
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			return nil, fmt.Errorf("model %q: trailing model_variants data", entry.Model)
		}
		if len(entries) < 2 {
			return nil, fmt.Errorf("model %q: model_variants must contain multiple rows", entry.Model)
		}
		normalized, err := model.ValidateModelEntries(entries)
		if err != nil {
			return nil, fmt.Errorf("model %q: invalid model_variants: %w", entry.Model, err)
		}
		for _, variant := range normalized {
			if variant.Model != entry.Model {
				return nil, fmt.Errorf("model %q: model_variants contains model %q", entry.Model, variant.Model)
			}
		}
		return normalized, nil
	}
	decoded, err := decodeModelEntryPricing(pricing)
	if err != nil {
		return nil, fmt.Errorf("model %q: %w", entry.Model, err)
	}
	entry.Pricing = decoded
	return []model.ModelEntry{entry}, nil
}

// modelEntryPricingValue 编码 channel_models.pricing；未配置价格写 NULL。
func modelEntryPricingValue(pricing *util.CustomModelPrice) (any, error) {
	if pricing.IsEmpty() {
		return nil, nil
	}
	if _, err := pricing.ModelPricing(); err != nil {
		return nil, fmt.Errorf("invalid pricing: %w", err)
	}
	encoded, err := json.Marshal(pricing)
	if err != nil {
		return nil, fmt.Errorf("marshal pricing: %w", err)
	}
	return string(encoded), nil
}

// decodeModelEntryPricing 解析 channel_models.pricing。损坏的价格直接报错，
// 不能静默回退全局价格——那样渠道会在无人察觉时按另一套价格计费。
func decodeModelEntryPricing(raw sql.NullString) (*util.CustomModelPrice, error) {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil, nil
	}
	decoder := json.NewDecoder(strings.NewReader(raw.String))
	decoder.DisallowUnknownFields()
	var pricing util.CustomModelPrice
	if err := decoder.Decode(&pricing); err != nil {
		return nil, fmt.Errorf("decode pricing: %w", err)
	}
	if pricing.IsEmpty() {
		return nil, nil
	}
	if _, err := pricing.ModelPricing(); err != nil {
		return nil, fmt.Errorf("invalid pricing: %w", err)
	}
	return &pricing, nil
}

func reconciledScheduledCheckModel(current string, entries []model.ModelEntry) string {
	if current == "" {
		return ""
	}
	for _, entry := range entries {
		if strings.EqualFold(entry.Model, current) || strings.EqualFold(entry.RedirectModel, current) {
			return entry.Model
		}
	}
	return ""
}

func (s *SQLStore) pruneAPIKeyAllowedModelsTx(
	ctx context.Context,
	tx *sql.Tx,
	channelID int64,
	entries []model.ModelEntry,
	updatedAtUnix int64,
) error {
	configured := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		name := strings.ToLower(strings.TrimSpace(model.RoutingModelName(entry.Model)))
		if name != "" {
			configured[name] = struct{}{}
		}
	}

	type scopeUpdate struct {
		keyIndex        int
		value           string
		modelScopeEmpty bool
		disabled        bool
	}
	query := `
		SELECT key_index, allowed_models, model_scope_empty, disabled
		FROM api_keys
		WHERE channel_id = ?
		ORDER BY key_index ASC
	`
	if s.supportsRowLock() {
		query += " FOR UPDATE"
	}
	rows, err := s.queryTx(ctx, tx, query, channelID)
	if err != nil {
		return fmt.Errorf("query API key model scopes: %w", err)
	}

	updates := make([]scopeUpdate, 0)
	for rows.Next() {
		var keyIndex int
		var raw string
		var modelScopeEmpty, disabled int
		if err := rows.Scan(&keyIndex, &raw, &modelScopeEmpty, &disabled); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan API key model scope: %w", err)
		}
		if raw == "" {
			continue
		}

		var allowedModels []string
		if err := json.Unmarshal([]byte(raw), &allowedModels); err != nil {
			_ = rows.Close()
			return fmt.Errorf("decode API key index %d allowed_models: %w", keyIndex, err)
		}
		kept := make([]string, 0, len(allowedModels))
		for _, allowedModel := range allowedModels {
			name := strings.ToLower(strings.TrimSpace(model.RoutingModelName(allowedModel)))
			if _, ok := configured[name]; ok {
				kept = append(kept, allowedModel)
			}
		}
		if len(kept) == len(allowedModels) {
			continue
		}
		value, err := marshalAllowedModels(kept)
		if err != nil {
			_ = rows.Close()
			return fmt.Errorf("encode API key index %d allowed_models: %w", keyIndex, err)
		}
		updates = append(updates, scopeUpdate{
			keyIndex:        keyIndex,
			value:           value,
			modelScopeEmpty: len(kept) == 0,
			disabled:        disabled != 0 || len(kept) == 0,
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate API key model scopes: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close API key model scopes: %w", err)
	}

	for _, update := range updates {
		if _, err := s.execTx(ctx, tx, `
			UPDATE api_keys
			SET allowed_models = ?, model_scope_empty = ?, disabled = ?, updated_at = ?
			WHERE channel_id = ? AND key_index = ?
		`, update.value, update.modelScopeEmpty, update.disabled, updatedAtUnix, channelID, update.keyIndex); err != nil {
			return fmt.Errorf("update API key index %d model scope: %w", update.keyIndex, err)
		}
	}
	return nil
}

// DeleteConfig 删除渠道配置
func (s *SQLStore) DeleteConfig(ctx context.Context, id int64) error {
	_, err := s.deleteConfig(ctx, id, nil)
	return err
}

// DeleteConfigIfOAuthSnapshotMatches atomically deletes a channel only when
// the complete persisted configuration still matches the configuration that
// produced the failed conversation test.
func (s *SQLStore) DeleteConfigIfOAuthSnapshotMatches(
	ctx context.Context,
	expected *model.Config,
) (bool, error) {
	if err := validateOAuthChannelSnapshot(expected); err != nil {
		return false, err
	}
	return s.deleteConfig(ctx, expected.ID, expected.Clone())
}

// DisableConfigIfOAuthSnapshotMatches atomically disables a channel only when
// the complete persisted configuration still matches the failed test input.
func (s *SQLStore) DisableConfigIfOAuthSnapshotMatches(
	ctx context.Context,
	expected *model.Config,
) (bool, error) {
	if err := validateOAuthChannelSnapshot(expected); err != nil {
		return false, err
	}
	matched := false
	err := s.WithTransaction(ctx, func(tx *sql.Tx) error {
		current, err := s.loadConfigSnapshotForUpdate(ctx, tx, expected.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(oauthDeletionSnapshot(current), oauthDeletionSnapshot(expected)) {
			return nil
		}
		matched = true
		_, err = s.execTx(ctx, tx, `
			UPDATE channels
			SET enabled = 0, cooldown_until = 0, cooldown_duration_ms = 0, updated_at = ?
			WHERE id = ?
		`, timeToUnix(time.Now()), expected.ID)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("disable OAuth channel snapshot: %w", err)
	}
	return matched, nil
}

func validateOAuthChannelSnapshot(expected *model.Config) error {
	if expected == nil || expected.ID <= 0 {
		return errors.New("expected OAuth channel snapshot is invalid")
	}
	authType := expected.GetAuthType()
	if authType == "" || model.UsesAPIKeyCredentials(authType) {
		return errors.New("OAuth auth type is invalid")
	}
	if strings.TrimSpace(expected.OAuthCredential) == "" {
		return errors.New("expected OAuth credential cannot be empty")
	}
	return nil
}

func (s *SQLStore) deleteConfig(
	ctx context.Context,
	id int64,
	expected *model.Config,
) (bool, error) {
	// 检查记录是否存在，但不存在也继续清理残留子数据。
	if expected == nil {
		if _, err := s.GetConfig(ctx, id); err != nil {
			if !strings.Contains(err.Error(), "not found") {
				return false, err
			}
		}
	}

	matched := expected == nil
	markedDeleted := false
	err := s.WithTransaction(ctx, func(tx *sql.Tx) error {
		if markedDeleted {
			s.unmarkChannelDeleted(id)
		}
		matched = expected == nil
		markedDeleted = false
		if expected != nil {
			current, loadErr := s.loadConfigSnapshotForUpdate(ctx, tx, id)
			if errors.Is(loadErr, sql.ErrNoRows) {
				return nil
			}
			if loadErr != nil {
				return loadErr
			}
			if !reflect.DeepEqual(oauthDeletionSnapshot(current), oauthDeletionSnapshot(expected)) {
				return nil
			}
			matched = true
		}
		if !matched {
			return nil
		}

		s.markChannelDeleted(id)
		markedDeleted = true
		return s.deleteConfigRowsTx(ctx, tx, id)
	})
	if err != nil {
		if markedDeleted {
			s.unmarkChannelDeleted(id)
		}
		return false, err
	}
	if !matched {
		return false, nil
	}

	return true, nil
}

type oauthChannelDeletionSnapshot struct {
	ID                            int64
	Name                          string
	AuthType                      string
	OAuthCredential               string
	URLs                          model.ChannelURLs
	Priority                      int
	RPMLimit                      int
	MaxConcurrency                int
	Websockets                    bool
	OAuthQuotaPassthrough         bool
	ProtocolTransformMode         string
	Enabled                       bool
	ScheduledCheckEnabled         bool
	ScheduledCheckIntervalMinutes int
	ScheduledCheckStartTime       string
	ScheduledCheckModel           string
	ModelEntries                  []model.ModelEntry
	CooldownUntil                 int64
	CooldownDurationMs            int64
	DailyCostLimit                float64
	CostMultiplier                float64
	CustomRequestRules            *model.CustomRequestRules
	CooldownDetectionRules        *model.CooldownDetectionRules
	ProxyURL                      string
	AvailableTimeStart            string
	AvailableTimeEnd              string
	RetryOtherKeysOnFailure       bool
	SameChannelRetries            int
	Weight                        int
	CreatedAtUnix                 int64
	UpdatedAtUnix                 int64
}

func oauthDeletionSnapshot(cfg *model.Config) oauthChannelDeletionSnapshot {
	return oauthChannelDeletionSnapshot{
		ID:                            cfg.ID,
		Name:                          cfg.Name,
		AuthType:                      cfg.GetAuthType(),
		OAuthCredential:               cfg.OAuthCredential,
		URLs:                          cfg.URLs.Clone(),
		Priority:                      cfg.Priority,
		RPMLimit:                      cfg.RPMLimit,
		MaxConcurrency:                cfg.MaxConcurrency,
		Websockets:                    cfg.Websockets,
		OAuthQuotaPassthrough:         cfg.OAuthQuotaPassthrough,
		ProtocolTransformMode:         cfg.GetProtocolTransformMode(),
		Enabled:                       cfg.Enabled,
		ScheduledCheckEnabled:         cfg.ScheduledCheckEnabled,
		ScheduledCheckIntervalMinutes: cfg.ScheduledCheckIntervalMinutes,
		ScheduledCheckStartTime:       cfg.ScheduledCheckStartTime,
		ScheduledCheckModel:           cfg.ScheduledCheckModel,
		ModelEntries:                  append([]model.ModelEntry(nil), cfg.ModelEntries...),
		CooldownUntil:                 cfg.CooldownUntil,
		CooldownDurationMs:            cfg.CooldownDurationMs,
		DailyCostLimit:                cfg.DailyCostLimit,
		CostMultiplier:                cfg.CostMultiplier,
		CustomRequestRules:            cfg.CustomRequestRules.Clone(),
		CooldownDetectionRules:        cfg.CooldownDetectionRules.Clone(),
		ProxyURL:                      cfg.ProxyURL,
		AvailableTimeStart:            cfg.AvailableTimeStart,
		AvailableTimeEnd:              cfg.AvailableTimeEnd,
		RetryOtherKeysOnFailure:       cfg.RetryOtherKeysOnFailure,
		SameChannelRetries:            cfg.SameChannelRetries,
		Weight:                        cfg.Weight,
		CreatedAtUnix:                 cfg.CreatedAt.Unix(),
		UpdatedAtUnix:                 cfg.UpdatedAt.Unix(),
	}
}

/**
 * @brief 在写事务内读取渠道的配置及模型快照。
 * @param ctx 数据库操作上下文。
 * @param tx 管理更新使用的事务。
 * @param id 渠道 ID。
 * @return 加锁的渠道快照，不含 Key 数量；渠道不存在时返回 nil。
 * @return 渠道不存在时返回 sql.ErrNoRows，查询或解码失败时返回错误。
 */
func (s *SQLStore) loadConfigSnapshotForUpdate(
	ctx context.Context,
	tx *sql.Tx,
	id int64,
) (*model.Config, error) {
	query := `
		SELECT c.id, c.name, c.url, c.priority, c.rpm_limit, c.max_concurrency,
		       c.auth_type, COALESCE(c.oauth_credential, ''), c.websockets, c.oauth_quota_passthrough,
		       c.protocol_transform_mode, c.enabled, c.scheduled_check_enabled, c.scheduled_check_interval_minutes, c.scheduled_check_start_time,
		       c.scheduled_check_model, c.reachability_enabled, c.reachability_interval_minutes, c.cooldown_until, c.cooldown_duration_ms,
		       c.daily_cost_limit, c.cost_multiplier, c.custom_request_rules,
		       c.cooldown_detection_rules, c.proxy_url, c.available_time_start, c.available_time_end, c.retry_other_keys_on_failure, c.same_channel_retries, c.weight,
		       0 AS key_count, c.created_at, c.updated_at
		FROM channels c WHERE c.id = ?`
	if s.supportsRowLock() {
		query += ` FOR UPDATE`
	}
	cfg, err := NewConfigScanner().ScanConfig(s.queryRowTx(ctx, tx, query, id))
	if err != nil {
		return nil, err
	}
	modelQuery := `
		SELECT model, redirect_model, disabled, pricing, model_variants
		FROM channel_models
		WHERE channel_id = ?
		ORDER BY created_at ASC, model ASC
	`
	if s.supportsRowLock() {
		modelQuery += ` FOR UPDATE`
	}
	rows, err := s.queryTx(ctx, tx, modelQuery, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		entries, err := scanModelEntry(rows, nil)
		if err != nil {
			return nil, err
		}
		cfg.ModelEntries = append(cfg.ModelEntries, entries...)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (s *SQLStore) deleteConfigRowsTx(
	ctx context.Context,
	tx *sql.Tx,
	id int64,
) error {
	if err := s.removeChannelFromAuthTokenRestrictions(ctx, tx, id); err != nil {
		return err
	}
	if _, err := s.execTx(ctx, tx, `DELETE FROM api_keys WHERE channel_id = ?`, id); err != nil {
		return fmt.Errorf("delete channel api keys: %w", err)
	}
	if _, err := s.execTx(ctx, tx, `DELETE FROM channel_models WHERE channel_id = ?`, id); err != nil {
		return fmt.Errorf("delete channel models: %w", err)
	}
	if _, err := s.execTx(ctx, tx, `DELETE FROM channel_model_cooldowns WHERE channel_id = ?`, id); err != nil {
		return fmt.Errorf("delete channel model cooldowns: %w", err)
	}
	if _, err := s.execTx(ctx, tx, `DELETE FROM channel_url_states WHERE channel_id = ?`, id); err != nil {
		return fmt.Errorf("delete channel url states: %w", err)
	}
	if _, err := s.execTx(ctx, tx, `DELETE FROM debug_logs WHERE log_id IN (SELECT id FROM logs WHERE channel_id = ?)`, id); err != nil {
		return fmt.Errorf("delete channel debug logs: %w", err)
	}
	if _, err := s.execTx(ctx, tx, `DELETE FROM logs WHERE channel_id = ?`, id); err != nil {
		return fmt.Errorf("delete channel logs: %w", err)
	}
	if _, err := s.execTx(ctx, tx, `DELETE FROM oauth_quota_cost_ledger WHERE channel_id = ?`, id); err != nil {
		return fmt.Errorf("delete channel OAuth quota ledger: %w", err)
	}
	if _, err := s.execTx(ctx, tx, `DELETE FROM channels WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete channel: %w", err)
	}
	return nil
}

func (s *SQLStore) removeChannelFromAuthTokenRestrictions(ctx context.Context, tx *sql.Tx, channelID int64) error {
	query := `
		SELECT id, COALESCE(allowed_channel_ids, ''), channel_restriction_mode
		FROM auth_tokens
		WHERE allowed_channel_ids IS NOT NULL AND allowed_channel_ids <> ''
	`
	if s.supportsRowLock() {
		query += ` FOR UPDATE`
	}
	rows, err := tx.QueryContext(ctx, s.q(query))
	if err != nil {
		return fmt.Errorf("query auth token channel restrictions: %w", err)
	}

	type restrictionUpdate struct {
		tokenID int64
		value   string
		disable bool
	}
	updates := make([]restrictionUpdate, 0)
	for rows.Next() {
		var tokenID int64
		var raw string
		var mode string
		if err := rows.Scan(&tokenID, &raw, &mode); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan auth token channel restriction: %w", err)
		}
		normalizedMode, err := model.NormalizeChannelRestrictionMode(mode)
		if err != nil {
			_ = rows.Close()
			return fmt.Errorf("normalize auth token %d channel restriction mode: %w", tokenID, err)
		}

		var channelIDs []int64
		if err := json.Unmarshal([]byte(raw), &channelIDs); err != nil {
			_ = rows.Close()
			return fmt.Errorf("decode auth token %d allowed_channel_ids: %w", tokenID, err)
		}

		kept := channelIDs[:0]
		removed := false
		for _, id := range channelIDs {
			if id == channelID {
				removed = true
				continue
			}
			kept = append(kept, id)
		}
		if !removed {
			continue
		}

		value, err := marshalAllowedChannelIDs(kept)
		if err != nil {
			_ = rows.Close()
			return fmt.Errorf("encode auth token %d allowed_channel_ids: %w", tokenID, err)
		}
		updates = append(updates, restrictionUpdate{
			tokenID: tokenID,
			value:   value,
			disable: normalizedMode == model.ChannelRestrictionModeAllow && len(kept) == 0,
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate auth token channel restrictions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close auth token channel restrictions: %w", err)
	}

	for _, update := range updates {
		if update.disable {
			if _, err := s.execTx(ctx, tx, `UPDATE auth_tokens SET allowed_channel_ids = ?, is_active = ? WHERE id = ?`, update.value, false, update.tokenID); err != nil {
				return fmt.Errorf("disable auth token %d after removing its last allowed channel: %w", update.tokenID, err)
			}
			continue
		}
		if _, err := s.execTx(ctx, tx, `UPDATE auth_tokens SET allowed_channel_ids = ? WHERE id = ?`, update.value, update.tokenID); err != nil {
			return fmt.Errorf("update auth token %d channel restriction: %w", update.tokenID, err)
		}
	}
	return nil
}

// BatchUpdatePriority 批量更新渠道优先级
// 使用单条批量 UPDATE + CASE WHEN 语句更新优先级（全参数化）
func (s *SQLStore) BatchUpdatePriority(ctx context.Context, updates []struct {
	ID       int64
	Priority int
}) (int64, error) {
	if len(updates) == 0 {
		return 0, nil
	}

	updatedAtUnix := timeToUnix(time.Now())

	// 构建批量UPDATE语句（CASE WHEN 使用参数化占位符）
	var caseBuilder strings.Builder
	// args 顺序：CASE WHEN 的 (id, priority) 对 + updated_at + WHERE IN 的 ids
	args := make([]any, 0, len(updates)*2+1+len(updates))

	caseBuilder.WriteString("UPDATE channels SET priority = CASE id ")
	priorityPlaceholder := "?"
	if s.IsPostgres() {
		priorityPlaceholder = "CAST(? AS INTEGER)"
	}
	for _, update := range updates {
		caseBuilder.WriteString("WHEN ? THEN ")
		caseBuilder.WriteString(priorityPlaceholder)
		caseBuilder.WriteByte(' ')
		args = append(args, update.ID, update.Priority)
	}
	caseBuilder.WriteString("END, updated_at = ? WHERE id IN (")
	args = append(args, updatedAtUnix)

	for i, update := range updates {
		if i > 0 {
			caseBuilder.WriteString(",")
		}
		caseBuilder.WriteString("?")
		args = append(args, update.ID)
	}
	caseBuilder.WriteString(")")

	// 执行批量更新
	result, err := s.ExecContext(ctx, caseBuilder.String(), args...)
	if err != nil {
		return 0, fmt.Errorf("batch update priority: %w", err)
	}

	rowsAffected, _ := result.RowsAffected()

	return rowsAffected, nil
}

// ==================== ModelEntries 辅助方法 ====================

// loadModelEntriesForConfigs 批量加载多个渠道的模型数据
// 设计说明：使用 IN 子句批量查询而非 JOIN，原因：
// 1. JOIN 会导致结果集膨胀（每个渠道有 N 个模型时重复 N 次渠道数据）
// 2. 当前方案：2 次查询，但总数据传输量更小
// 3. 热路径已由 ChannelCache 缓存，首次加载后不再查询数据库
func (s *SQLStore) loadModelEntriesForConfigs(ctx context.Context, configs []*model.Config) error {
	if len(configs) == 0 {
		return nil
	}

	// 构建 channel_id IN (...) 查询
	channelIDs := make([]any, len(configs))
	placeholders := make([]string, len(configs))
	idToConfig := make(map[int64]*model.Config)
	for i, cfg := range configs {
		channelIDs[i] = cfg.ID
		placeholders[i] = "?"
		idToConfig[cfg.ID] = cfg
		cfg.ModelEntries = nil // 初始化为空
	}

	//nolint:gosec // G201: placeholders 由内部构建的 "?" 占位符组成，安全可控
	query := fmt.Sprintf(
		`SELECT channel_id, model, redirect_model, disabled, pricing, model_variants FROM channel_models WHERE channel_id IN (%s) ORDER BY channel_id, created_at ASC, model ASC`,
		strings.Join(placeholders, ","),
	)

	rows, err := s.QueryContext(ctx, query, channelIDs...)
	if err != nil {
		return fmt.Errorf("query model entries: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var channelID int64
		entries, err := scanModelEntry(rows, &channelID)
		if err != nil {
			return fmt.Errorf("scan model entry: %w", err)
		}
		if cfg, ok := idToConfig[channelID]; ok {
			cfg.ModelEntries = append(cfg.ModelEntries, entries...)
		}
	}

	return rows.Err()
}

// loadConfigsAuxConcurrent 加载渠道模型附属数据。
func (s *SQLStore) loadConfigsAuxConcurrent(ctx context.Context, configs []*model.Config) error {
	return s.loadModelEntriesForConfigs(ctx, configs)
}

// saveModelEntriesTx 保存渠道的模型数据（事务版本，用于 Create/Update/Replace）
func (s *SQLStore) saveModelEntriesTx(ctx context.Context, tx *sql.Tx, channelID int64, entries []model.ModelEntry) error {
	return s.saveModelEntriesImpl(ctx, tx, channelID, entries)
}

// saveModelEntriesImpl 保存渠道模型数据的统一实现
func (s *SQLStore) saveModelEntriesImpl(ctx context.Context, exec sqlExecutor, channelID int64, entries []model.ModelEntry) error {
	normalized, err := model.ValidateModelEntries(entries)
	if err != nil {
		return err
	}
	groups := make(map[string][]model.ModelEntry, len(normalized))
	order := make([]string, 0, len(normalized))
	for _, entry := range normalized {
		if _, ok := groups[entry.Model]; !ok {
			order = append(order, entry.Model)
		}
		groups[entry.Model] = append(groups[entry.Model], entry)
	}
	// 先删除旧的记录（Postgres 需 rebind 占位符）
	if _, err := s.execWith(ctx, exec, `DELETE FROM channel_models WHERE channel_id = ?`, channelID); err != nil {
		return fmt.Errorf("delete old model entries: %w", err)
	}

	if len(order) == 0 {
		return nil
	}

	// 多值 INSERT 分块提交：单批最多 200 行（1200 占位符），兼容 SQLite 默认上限。
	// created_at 使用递增值保留用户输入顺序，避免同秒写入时被 model 字典序打乱。
	const batchSize = 200
	baseCreatedAt := time.Now().UnixMilli()

	for offset := 0; offset < len(order); offset += batchSize {
		end := min(offset+batchSize, len(order))
		chunk := order[offset:end]

		var b strings.Builder
		b.WriteString(`INSERT INTO channel_models (channel_id, model, redirect_model, disabled, pricing, model_variants, created_at) VALUES `)
		args := make([]any, 0, len(chunk)*7)
		for i, name := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			group := groups[name]
			entry := group[0]
			for _, candidate := range group {
				if !candidate.Disabled {
					entry = candidate
					break
				}
			}
			pricing, err := modelEntryPricingValue(entry.Pricing)
			if err != nil {
				return fmt.Errorf("model %q: %w", entry.Model, err)
			}
			var variants any
			if len(group) > 1 {
				encoded, err := json.Marshal(group)
				if err != nil {
					return fmt.Errorf("model %q: encode model_variants: %w", name, err)
				}
				variants = string(encoded)
			}
			b.WriteString("(?, ?, ?, ?, ?, ?, ?)")
			args = append(args, channelID, name, entry.RedirectModel, entry.Disabled, pricing, variants, baseCreatedAt+int64(offset+i))
		}
		if _, err := s.execWith(ctx, exec, b.String(), args...); err != nil {
			return fmt.Errorf("save model entries (offset %d): %w", offset, err)
		}
	}

	return nil
}
