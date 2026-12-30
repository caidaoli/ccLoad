package schema

/**
 * @brief 定义不随渠道生命周期清理的 Codex 刷新申领与最终回执表
 * @return 使用 SHA-256 授权摘要主键、可空 owner 和回执的永久表定义
 */
func DefineCodexRefreshJournalTable() *TableBuilder {
	return NewTable("codex_refresh_journal").
		Column("grant_key VARCHAR(64) PRIMARY KEY").
		Column("claim_owner VARCHAR(32) NULL").
		Column("receipt TEXT NULL")
}

// DefineOAuthQuotaCostLedgerTable 定义独立于日志保留期的 OAuth 周期额度成本账本。
func DefineOAuthQuotaCostLedgerTable() *TableBuilder {
	return NewTable("oauth_quota_cost_ledger").
		Column("channel_id INT NOT NULL").
		Column("bucket_at BIGINT NOT NULL").
		Column("model VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL").
		Column("window_key VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT ''").
		Column("cost_microusd BIGINT NOT NULL").
		Column("PRIMARY KEY (channel_id, bucket_at, model, window_key)").
		Index("idx_oauth_quota_cost_ledger_bucket", "bucket_at")
}

/**
 * @brief 定义渠道表及检测配置默认值。
 * @return 供各存储方言生成 DDL 的渠道表定义。
 */
func DefineChannelsTable() *TableBuilder {
	return NewTable("channels").
		Column("id INT PRIMARY KEY AUTO_INCREMENT").
		Column("name VARCHAR(191) NOT NULL UNIQUE").
		Column("url TEXT NOT NULL").
		Column("priority INT NOT NULL DEFAULT 0").
		Column("rpm_limit INT NOT NULL DEFAULT 0").
		Column("max_concurrency INT NOT NULL DEFAULT 0").
		Column("channel_type VARCHAR(64) NOT NULL DEFAULT 'anthropic'").
		Column("auth_type VARCHAR(32) NOT NULL DEFAULT 'api_key'").
		Column("oauth_credential TEXT").
		Column("websockets TINYINT NOT NULL DEFAULT 0").
		Column("oauth_quota_passthrough TINYINT NOT NULL DEFAULT 0").
		Column("protocol_transform_mode VARCHAR(32) NOT NULL DEFAULT 'auto'").
		Column("enabled TINYINT NOT NULL DEFAULT 1").
		Column("scheduled_check_enabled TINYINT NOT NULL DEFAULT 0").
		Column("scheduled_check_model VARCHAR(191) NOT NULL DEFAULT ''").
		Column("scheduled_check_interval_minutes INT NOT NULL DEFAULT 300").
		Column("scheduled_check_start_time VARCHAR(5) NOT NULL DEFAULT '00:00'").
		Column("reachability_enabled TINYINT NOT NULL DEFAULT 0").
		Column("reachability_interval_minutes INT NOT NULL DEFAULT 15").
		Column("cooldown_until BIGINT NOT NULL DEFAULT 0").
		Column("cooldown_duration_ms BIGINT NOT NULL DEFAULT 0").
		Column("daily_cost_limit DOUBLE NOT NULL DEFAULT 0").
		Column("cost_multiplier DOUBLE NOT NULL DEFAULT 1").
		Column("custom_request_rules TEXT").
		Column("cooldown_detection_rules TEXT").
		Column("proxy_url VARCHAR(255) NOT NULL DEFAULT ''").
		Column("available_time_start VARCHAR(5) NOT NULL DEFAULT ''").
		Column("available_time_end VARCHAR(5) NOT NULL DEFAULT ''").
		Column("retry_other_keys_on_failure TINYINT NOT NULL DEFAULT 0").
		Column("same_channel_retries INT NOT NULL DEFAULT 0").
		Column("weight INT NOT NULL DEFAULT 0").
		Column("created_at BIGINT NOT NULL").
		Column("updated_at BIGINT NOT NULL").
		Index("idx_channels_enabled", "enabled").
		Index("idx_channels_priority", "priority DESC").
		Index("idx_channels_cooldown", "cooldown_until")
}

// DefineAPIKeysTable 定义api_keys表结构
func DefineAPIKeysTable() *TableBuilder {
	return NewTable("api_keys").
		Column("id INT PRIMARY KEY AUTO_INCREMENT").
		Column("channel_id INT NOT NULL").
		Column("key_index INT NOT NULL").
		Column("priority INT NOT NULL DEFAULT 0").
		Column("weight INT NOT NULL DEFAULT 0").
		Column("api_key VARCHAR(255) NOT NULL").
		Column("note VARCHAR(512) NOT NULL DEFAULT ''").
		Column("allowed_models VARCHAR(2000) NOT NULL DEFAULT ''").
		Column("detected_models TEXT"). // 可空 TEXT：MySQL utf8mb4 下两个 VARCHAR(8000) 会超过 65535 行长上限
		Column("model_scope_empty TINYINT NOT NULL DEFAULT 0").
		Column("model_scope_auto TINYINT NOT NULL DEFAULT 0").
		Column("key_strategy VARCHAR(32) NOT NULL DEFAULT 'sequential'").
		Column("cooldown_until BIGINT NOT NULL DEFAULT 0").
		Column("cooldown_duration_ms BIGINT NOT NULL DEFAULT 0").
		Column("disabled TINYINT NOT NULL DEFAULT 0").
		Column("cost_multiplier DOUBLE NOT NULL DEFAULT 1").
		Column("created_at BIGINT NOT NULL").
		Column("updated_at BIGINT NOT NULL").
		Column("UNIQUE KEY uk_channel_key (channel_id, key_index)").
		Column("FOREIGN KEY (channel_id) REFERENCES channels(id) ON DELETE CASCADE").
		Index("idx_api_keys_cooldown", "cooldown_until").
		Index("idx_api_keys_channel_cooldown", "channel_id, cooldown_until")
}

// DefineChannelModelsTable 定义channel_models表结构
func DefineChannelModelsTable() *TableBuilder {
	return NewTable("channel_models").
		Column("channel_id INT NOT NULL").
		Column("model VARCHAR(191) NOT NULL").
		Column("redirect_model VARCHAR(191) NOT NULL DEFAULT ''"). // 重定向目标模型（空表示不重定向）
		Column("disabled TINYINT NOT NULL DEFAULT 0").
		Column("pricing TEXT").        // 渠道模型价格 JSON（NULL 表示沿用全局价格）
		Column("model_variants TEXT"). // 同名模型的完整有序配置；NULL 表示单行
		Column("created_at BIGINT NOT NULL DEFAULT 0").
		Column("PRIMARY KEY (channel_id, model)").
		Column("FOREIGN KEY (channel_id) REFERENCES channels(id) ON DELETE CASCADE").
		Index("idx_channel_models_model", "model")
}

// DefineChannelModelCooldownsTable 定义渠道模型运行时冷却状态。
// 独立于 channel_models：冷却键是实际上游模型，可能是 redirect_model，不一定是对外暴露的模型名。
func DefineChannelModelCooldownsTable() *TableBuilder {
	return NewTable("channel_model_cooldowns").
		Column("channel_id INT NOT NULL").
		Column("model VARCHAR(191) NOT NULL").
		Column("cooldown_until BIGINT NOT NULL").
		Column("cooldown_duration_ms BIGINT NOT NULL DEFAULT 0").
		Column("updated_at BIGINT NOT NULL").
		Column("PRIMARY KEY (channel_id, model)").
		Column("FOREIGN KEY (channel_id) REFERENCES channels(id) ON DELETE CASCADE").
		Index("idx_channel_model_cooldowns_until", "cooldown_until")
}

// DefineChannelURLStatesTable 定义渠道URL运行状态持久化表（当前仅记录手动禁用URL）
// 注意：url_hash 为 url 的 SHA-256 十六进制摘要（CHAR(64)），用作主键以规避 MySQL utf8mb4
// InnoDB 索引列 767 字节上限（VARCHAR(500) × 4 = 2000 字节 > 767）。
func DefineChannelURLStatesTable() *TableBuilder {
	return NewTable("channel_url_states").
		Column("channel_id INT NOT NULL").
		Column("url_hash CHAR(64) NOT NULL").
		Column("url VARCHAR(500) NOT NULL").
		Column("disabled TINYINT NOT NULL DEFAULT 0").
		Column("updated_at BIGINT NOT NULL").
		Column("PRIMARY KEY (channel_id, url_hash)").
		Column("FOREIGN KEY (channel_id) REFERENCES channels(id) ON DELETE CASCADE")
}

/**
 * @brief 定义 API 令牌表及渠道、模型限制配置。
 * @return 供各存储方言生成 DDL 的令牌表定义。
 */
func DefineAuthTokensTable() *TableBuilder {
	return NewTable("auth_tokens").
		Column("id INT PRIMARY KEY AUTO_INCREMENT").
		Column("token VARCHAR(100) NOT NULL UNIQUE").
		Column("description VARCHAR(512) NOT NULL").
		Column("created_at BIGINT NOT NULL").
		Column("expires_at BIGINT NOT NULL DEFAULT 0").
		Column("last_used_at BIGINT NOT NULL DEFAULT 0").
		Column("is_active TINYINT NOT NULL DEFAULT 1").
		Column("success_count INT NOT NULL DEFAULT 0").
		Column("failure_count INT NOT NULL DEFAULT 0").
		Column("stream_avg_ttfb DOUBLE NOT NULL DEFAULT 0.0").
		Column("non_stream_avg_rt DOUBLE NOT NULL DEFAULT 0.0"). // 已废弃：不再写入，保留供旧版本回滚读取
		Column("stream_count INT NOT NULL DEFAULT 0").
		Column("non_stream_count INT NOT NULL DEFAULT 0"). // 已废弃：同 non_stream_avg_rt
		Column("avg_duration DOUBLE NOT NULL DEFAULT 0.0").
		Column("duration_count INT NOT NULL DEFAULT 0").
		Column("speed_output_tokens BIGINT NOT NULL DEFAULT 0").
		Column("speed_duration DOUBLE NOT NULL DEFAULT 0.0").
		Column("prompt_tokens_total BIGINT NOT NULL DEFAULT 0").
		Column("completion_tokens_total BIGINT NOT NULL DEFAULT 0").
		Column("cache_read_tokens_total BIGINT NOT NULL DEFAULT 0").
		Column("cache_creation_tokens_total BIGINT NOT NULL DEFAULT 0").
		Column("total_cost_usd DOUBLE NOT NULL DEFAULT 0.0").
		Column("effective_cost_usd DOUBLE NOT NULL DEFAULT 0.0").
		Column("cost_used_microusd BIGINT NOT NULL DEFAULT 0").
		Column("cost_limit_microusd BIGINT NOT NULL DEFAULT 0").
		Column("cost_daily_used_microusd BIGINT NOT NULL DEFAULT 0").
		Column("cost_daily_limit_microusd BIGINT NOT NULL DEFAULT 0").
		Column("cost_daily_period_start BIGINT NOT NULL DEFAULT 0").
		Column("cost_monthly_used_microusd BIGINT NOT NULL DEFAULT 0").
		Column("cost_monthly_limit_microusd BIGINT NOT NULL DEFAULT 0").
		Column("cost_monthly_period_start BIGINT NOT NULL DEFAULT 0").
		Column("allowed_models VARCHAR(2000) NOT NULL DEFAULT ''").
		Column("allowed_channel_ids VARCHAR(2000) NOT NULL DEFAULT ''").
		Column("model_restriction_mode VARCHAR(10) NOT NULL DEFAULT 'allow'").
		Column("channel_restriction_mode VARCHAR(16) NOT NULL DEFAULT 'allow'").
		Column("max_concurrency INT NOT NULL DEFAULT 0").
		Column("rpm_limit INT NOT NULL DEFAULT 0").
		Column("privacy_mode VARCHAR(3) NOT NULL DEFAULT ''").
		Index("idx_auth_tokens_active", "is_active").
		Index("idx_auth_tokens_expires", "expires_at")
}

// DefineSystemSettingsTable 定义system_settings表结构
func DefineSystemSettingsTable() *TableBuilder {
	return NewTable("system_settings").
		Column("`key` VARCHAR(128) PRIMARY KEY").
		Column("value TEXT NOT NULL").
		Column("value_type VARCHAR(32) NOT NULL").
		Column("description VARCHAR(512) NOT NULL").
		Column("default_value VARCHAR(512) NOT NULL").
		Column("updated_at BIGINT NOT NULL")
}

// DefineWebSessionsTable defines role-aware browser sessions.
func DefineWebSessionsTable() *TableBuilder {
	return NewTable("web_sessions").
		Column("token_hash VARCHAR(64) PRIMARY KEY").
		Column("role VARCHAR(16) NOT NULL").
		Column("family_id VARCHAR(64) NOT NULL DEFAULT ''").
		Index("idx_web_sessions_family", "family_id").
		Column("client_ip VARCHAR(45) NOT NULL DEFAULT ''").
		Column("user_agent VARCHAR(512) NOT NULL DEFAULT ''").
		Column("auth_token_id BIGINT NOT NULL DEFAULT 0").
		Column("expires_at BIGINT NOT NULL").
		Column("created_at BIGINT NOT NULL").
		Index("idx_web_sessions_expires", "expires_at")
}

// DefineSchemaMigrationsTable 定义schema_migrations表结构（迁移版本控制）
func DefineSchemaMigrationsTable() *TableBuilder {
	return NewTable("schema_migrations").
		Column("version VARCHAR(64) PRIMARY KEY"). // 迁移版本标识
		Column("applied_at BIGINT NOT NULL")       // 应用时间（Unix秒）
}

/**
 * @brief 定义日志表，估算用量及计费明细快照使用独立可空 JSON 文本列，四向流量使用可空整数列
 * @return 支持各 SQL 方言的日志表定义
 */
func DefineLogsTable() *TableBuilder {
	return NewTable("logs").
		Column("id INT PRIMARY KEY AUTO_INCREMENT").
		Column("time BIGINT NOT NULL").
		Column("minute_bucket BIGINT NOT NULL DEFAULT 0"). // time/60000，用于RPM类聚合避免运行时FLOOR
		Column("model VARCHAR(191) NOT NULL DEFAULT ''").
		Column("actual_model VARCHAR(191) NOT NULL DEFAULT ''").   // 实际发给上游的模型（空表示未重定向）
		Column("response_model VARCHAR(191) NOT NULL DEFAULT ''"). // 上游成功响应声明的模型
		Column("log_source VARCHAR(32) NOT NULL DEFAULT 'proxy'").
		Column("channel_id INT NOT NULL DEFAULT 0").
		Column("status_code INT NOT NULL").
		Column("message TEXT NOT NULL").
		Column("duration DOUBLE NOT NULL DEFAULT 0.0").
		Column("is_streaming TINYINT NOT NULL DEFAULT 0").
		Column("upstream_websocket TINYINT NOT NULL DEFAULT 0").
		Column("codex_has_credits TINYINT NOT NULL DEFAULT 0").
		Column("first_byte_time DOUBLE NOT NULL DEFAULT 0.0").
		Column("api_key_used VARCHAR(191) NOT NULL DEFAULT ''").
		Column("api_key_hash VARCHAR(64) NOT NULL DEFAULT ''"). // API Key SHA256（用于精确定位 key_index）
		Column("auth_token_id BIGINT NOT NULL DEFAULT 0").      // 客户端使用的API令牌ID（新增2025-12）
		Column("client_protocol VARCHAR(32) NOT NULL DEFAULT ''").
		Column("upstream_protocol VARCHAR(32) NOT NULL DEFAULT ''").
		Column("client_ip VARCHAR(45) NOT NULL DEFAULT ''").    // 客户端IP地址（新增2025-12）
		Column("base_url VARCHAR(500) NOT NULL DEFAULT ''").    // 请求使用的上游URL（多URL场景）
		Column("service_tier VARCHAR(20) NOT NULL DEFAULT ''"). // OpenAI service_tier: priority/flex
		Column("thinking_effort VARCHAR(32) NOT NULL DEFAULT ''").
		Column("reasoning_decision TEXT NULL").
		Column("privacy_masked TEXT NULL").
		Column("privacy_mask_ns BIGINT NOT NULL DEFAULT 0").
		Column("usage_estimate TEXT NULL").
		Column("cost_breakdown TEXT NULL").
		Column("client_in BIGINT NULL"). // 四向流量字节数，NULL 表示未采集或计入同一请求的最后一条日志
		Column("client_out BIGINT NULL").
		Column("upstream_in BIGINT NULL").
		Column("upstream_out BIGINT NULL").
		Column("input_tokens INT NOT NULL DEFAULT 0").
		Column("output_tokens INT NOT NULL DEFAULT 0").
		Column("reasoning_tokens INT NOT NULL DEFAULT 0").
		Column("cache_read_input_tokens INT NOT NULL DEFAULT 0").
		Column("cache_creation_input_tokens INT NOT NULL DEFAULT 0"). // 5m+1h缓存总和（兼容字段）
		Column("cache_5m_input_tokens INT NOT NULL DEFAULT 0").       // 5分钟缓存写入Token数（新增2025-12）
		Column("cache_30m_input_tokens INT NOT NULL DEFAULT 0").
		Column("cache_12h_input_tokens INT NOT NULL DEFAULT 0").
		Column("cache_1h_input_tokens INT NOT NULL DEFAULT 0"). // 1小时缓存写入Token数（新增2025-12）
		Column("cost DOUBLE NOT NULL DEFAULT 0.0").
		Column("cost_multiplier DOUBLE NOT NULL DEFAULT 1").
		Index("idx_logs_time_model", "time, model").
		Index("idx_logs_time_status", "time, status_code").
		Index("idx_logs_time_channel_model", "time, channel_id, model").
		Index("idx_logs_minute_channel_model", "minute_bucket, channel_id, model").
		Index("idx_logs_minute_auth_token_status", "minute_bucket, auth_token_id, status_code").
		Index("idx_logs_channel_time_id", "channel_id, time, id").
		Index("idx_logs_channel_model_time_id", "channel_id, model, time, id").
		Index("idx_logs_time_auth_token", "time, auth_token_id").  // 按时间+令牌查询
		Index("idx_logs_time_actual_model", "time, actual_model"). // 按时间+实际模型查询
		Index("idx_logs_source_time", "log_source, time").
		Index("idx_logs_source_minute", "log_source, minute_bucket")
}

// DefineDebugLogsTable 定义debug_logs表结构
// log_id 与 logs.id 1:1 对应，直接作为主键，无需独立自增ID
func DefineDebugLogsTable() *TableBuilder {
	return NewTable("debug_logs").
		Column("log_id BIGINT PRIMARY KEY").
		Column("created_at BIGINT NOT NULL").
		Column("req_method VARCHAR(10) NOT NULL DEFAULT ''").
		Column("req_url TEXT NOT NULL").
		Column("req_headers TEXT NOT NULL").
		Column("req_body LONGBLOB NOT NULL").
		Column("resp_status INT NOT NULL DEFAULT 0").
		Column("resp_headers TEXT NOT NULL").
		Column("resp_body LONGBLOB").
		Column("upstream_error TEXT").
		Column("protocol_transformed TINYINT NOT NULL DEFAULT 0").
		Column("original_req_url TEXT").
		Column("original_req_headers TEXT").
		Column("original_req_body LONGBLOB").
		Column("translated_resp_status INT NOT NULL DEFAULT 0").
		Column("translated_resp_headers TEXT").
		Column("translated_resp_body LONGBLOB").
		Column("session_req_body LONGBLOB").
		Index("idx_debug_logs_created_at", "created_at")
}

/**
 * @brief 定义按分钟汇总的代理流量表。
 * @return 以分钟起点和归属维度为主键的表定义
 */
func DefineTrafficMinutesTable() *TableBuilder {
	return defineTrafficAmounts("traffic_minutes", "minute_at", "minute_at BIGINT NOT NULL")
}

/**
 * @brief 定义按本地日历日汇总的代理流量表，永久保留。
 * @return 以 YYYYMMDD 日期键和归属维度为主键的表定义
 */
func DefineTrafficDaysTable() *TableBuilder {
	return defineTrafficAmounts("traffic_days", "day_key", "day_key INT NOT NULL")
}

/**
 * @brief 构造分钟与日流量表共用的列和主键。
 * @param table 表名
 * @param timeColumn 时间桶列名
 * @param timeDefinition 时间桶列定义
 * @return 主键以时间桶开头的表定义
 * @details 模型名大小写敏感；主键总长低于 InnoDB 的 3072 字节上限。
 */
func defineTrafficAmounts(table, timeColumn, timeDefinition string) *TableBuilder {
	return NewTable(table).
		Column(timeDefinition).
		Column("channel_id BIGINT NOT NULL").
		Column("auth_token_id BIGINT NOT NULL").
		Column("request_model VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL").
		Column("forward_model VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL").
		Column("protocol VARCHAR(32) NOT NULL").
		Column("source VARCHAR(32) NOT NULL").
		Column("client_in BIGINT NOT NULL").
		Column("client_out BIGINT NOT NULL").
		Column("upstream_in BIGINT NOT NULL").
		Column("upstream_out BIGINT NOT NULL").
		Column("PRIMARY KEY (" + timeColumn + ", channel_id, auth_token_id, request_model, forward_model, protocol, source)")
}

/**
 * @brief 定义各统计范围的分钟内秒级峰值表。
 * @return 按范围和时间查询、按时间清理的表定义
 */
func DefineTrafficMinutePeaksTable() *TableBuilder {
	return defineTrafficPeaks("traffic_minute_peaks", "minute_at", "minute_at BIGINT NOT NULL").
		Index("idx_traffic_minute_peaks_minute", "minute_at")
}

/**
 * @brief 定义各统计范围的每日秒级峰值表，永久保留。
 * @return 以范围和日期键为主键的表定义
 */
func DefineTrafficDayPeaksTable() *TableBuilder {
	return defineTrafficPeaks("traffic_day_peaks", "day_key", "day_key INT NOT NULL")
}

/**
 * @brief 构造分钟与日峰值表共用的列和主键。
 * @param table 表名
 * @param timeColumn 时间桶列名
 * @param timeDefinition 时间桶列定义
 * @return 主键以统计范围开头的表定义
 */
func defineTrafficPeaks(table, timeColumn, timeDefinition string) *TableBuilder {
	return NewTable(table).
		Column(timeDefinition).
		Column("scope_kind VARCHAR(16) NOT NULL").
		Column("scope_id VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL").
		Column("peak_in BIGINT NOT NULL").
		Column("peak_out BIGINT NOT NULL").
		Column("PRIMARY KEY (scope_kind, scope_id, " + timeColumn + ")")
}

/**
 * @brief 定义渠道与令牌最后显示名称表，实体删除后仍保留。
 * @return 以实体类别和 ID 为主键的表定义
 */
func DefineTrafficEntityNamesTable() *TableBuilder {
	return NewTable("traffic_entity_names").
		Column("kind VARCHAR(16) NOT NULL").
		Column("entity_id BIGINT NOT NULL").
		Column("name VARCHAR(512) NOT NULL").
		Column("PRIMARY KEY (kind, entity_id)")
}

/**
 * @brief 定义只有一行的流量采集起点表。
 * @return 采集起点表定义
 */
func DefineTrafficCollectionTable() *TableBuilder {
	return NewTable("traffic_collection").
		Column("id INT PRIMARY KEY").
		Column("started_at BIGINT NOT NULL")
}
