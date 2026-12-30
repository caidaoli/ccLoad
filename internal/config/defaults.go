// Package config 定义应用配置常量和默认值
package config

import "time"

/**
 * @brief 仅供管理 API 鉴权使用的内部摘要，空值表示未启用。
 */
const AdminAPIKeyHashSettingKey = "admin_api_key_hash"

/**
 * @brief 管理密钥的展示掩码，非空时该行更新时间即生成时间。
 */
const AdminAPIKeyMaskSettingKey = "admin_api_key_mask"

/**
 * @brief 仅供管理员验证使用的内部设置，空值表示未绑定。
 */
const AdminTOTPSettingKey = "admin_totp"

/**
 * @brief 启动时检测管理员密码变更的内部 bcrypt 校验值。
 */
const AdminPasswordHashSettingKey = "admin_password_hash"

// OAuth 上游地址设置键。键名是用户可见配置契约，保持既有大小写。
const (
	APITokenLoginEnabledSettingKey = "api_token_login_enabled"
	APITokenShowChannelsSettingKey = "api_token_show_channels"
	ShowTrafficSettingKey          = "show_traffic" ///< 管理界面是否显示流量；只影响显示，不影响计量
	CodexBaseURLSettingKey         = "CODEX_BASE_URL"
	XAIBaseURLSettingKey           = "XAI_BASE_URL"
	AntigravityURLSettingKey       = "ANTIGRAVITY_URL"
	AnthropicBaseURLSettingKey     = "ANTHROPIC_BASE_URL"
	// HTTPReadTimeoutSettingKey 控制下游请求读取超时（0 = 内建默认值）。
	HTTPReadTimeoutSettingKey  = "http_read_timeout_seconds"
	CodexMap429To503SettingKey = "codex_map_429_to_503"
)

/**
 * @brief 脱敏占位符密钥的系统设置键，值为 32 字节随机密钥的十六进制
 * @note 首次建库时生成，之后不变；管理接口不展示也不可写，更换会改写历史占位符并击穿 prompt cache
 */
const PrivacyPlaceholderKeySettingKey = "privacy_placeholder_key"

/**
 * @brief HTTP 代理请求正文共享内存预算的配置键与默认值
 */
const (
	RequestBodyMemoryBudgetSettingKey   = "request_body_memory_budget_bytes" ///< 系统设置键，值为正整数字节数
	DefaultRequestBodyMemoryBudgetBytes = 512 * 1024 * 1024                  ///< 默认 512 MiB，覆盖正文缓冲及解码工作区
)

// HTTP服务器配置常量
const (
	// DefaultMaxConcurrency 默认最大并发请求数
	DefaultMaxConcurrency = 1000

	// DefaultMaxKeyRetries 单个渠道内最大Key重试次数
	DefaultMaxKeyRetries = 3

	// DefaultHTTPReadTimeout 默认下游请求读取超时（HTTP Server ReadTimeout）。
	// 覆盖请求头与请求体的整段读取：上传慢或客户端中途停顿超过它，读取即失败。
	DefaultHTTPReadTimeout = 120 * time.Second

	// DefaultMaxBodyBytes 默认最大请求体字节数（用于代理入口的解析）
	// 与 Anthropic Messages API 上限一致：Claude Code 截图多的长会话与 /compact 请求体经常超过 10MB。
	DefaultMaxBodyBytes = 32 * 1024 * 1024 // 32MB

	// DefaultNonStreamTimeout 非流式请求整体超时。Claude Code 流式失败后会改发非流式请求，
	// 长输出生成常超过 2 分钟，与其客户端约 600s 超时对齐。
	DefaultNonStreamTimeout = 600 * time.Second

	// DefaultMaxImageBodyBytes Images API 默认最大请求体字节数（支持图片上传）
	DefaultMaxImageBodyBytes = 20 * 1024 * 1024 // 20MB

	// DefaultCooldownAuthSeconds 认证错误（401/402/403）初始冷却秒数
	DefaultCooldownAuthSeconds = 300

	// DefaultCooldownServerSeconds 服务器错误（5xx）初始冷却秒数
	DefaultCooldownServerSeconds = 120

	// DefaultCooldownTimeoutSeconds 超时错误（597/598）初始冷却秒数
	DefaultCooldownTimeoutSeconds = 60

	// DefaultCooldownRateLimitSeconds 限流错误（429）初始冷却秒数
	DefaultCooldownRateLimitSeconds = 60

	// DefaultCooldownMaxSeconds 指数退避冷却上限秒数
	DefaultCooldownMaxSeconds = 1800

	// DefaultCooldownMinSeconds 指数退避冷却下限秒数
	DefaultCooldownMinSeconds = 10

	// DefaultDebugLogRetentionMinutes Debug 日志默认保留时长。
	DefaultDebugLogRetentionMinutes = 2

	// DefaultChannelTestContent 渠道测试与定时检测使用的默认内容。
	DefaultChannelTestContent = "sonnet 4.0的发布日期是什么"

	// DefaultAntigravitySensitiveWordsJSON Antigravity、CodeBuddy、Qoder 和 Accio 系统指令默认敏感词。
	DefaultAntigravitySensitiveWordsJSON = `["API","proxy","Claude","Anthropic"]`
)

// Responses WebSocket 资源默认值。连接与会话默认按 ~500 并发客户端留量：
// 连接数对应挂着的物理 socket（Codex 客户端一人可开多条），会话数对应
// Thread 身份并含 TTL 尾驻留，两者都只约束真实存在的资源，不预分配。
const (
	DefaultResponsesWebsocketMaxConnections         = 1024
	DefaultResponsesWebsocketMaxConnectionsPerToken = 64
	DefaultResponsesWebsocketMaxSessions            = 1024
	DefaultResponsesWebsocketSessionTTLMinutes      = 15
	DefaultResponsesWebsocketMaxTranscriptBytes     = 256 * 1024 * 1024 // 256 MiB
)

// HTTP客户端配置常量
const (
	// HTTPDialTimeout DNS解析+TCP连接建立超时
	// 10秒：更快失败，减少请求卡住时间（代价：慢网络更容易超时）
	HTTPDialTimeout = 10 * time.Second

	// HTTPKeepAliveInterval TCP keepalive间隔
	// 15秒：快速检测僵死连接（上游进程崩溃、网络中断）
	// 配合Linux默认重试(9次×3s)，总检测时间42秒
	HTTPKeepAliveInterval = 15 * time.Second

	// HTTP2SendPingTimeout 在连接未收到帧时启动健康探测，不限制生成内容的等待时间。
	HTTP2SendPingTimeout = 30 * time.Second
	// HTTP2PingTimeout 为代理抖动预留应答时间；超时关闭整条 HTTP/2 连接。
	HTTP2PingTimeout = 15 * time.Second

	// HTTPTLSHandshakeTimeout TLS握手超时
	// 10秒：更快失败，上游TLS异常时尽快返回/切换（代价：握手慢时更容易超时）
	HTTPTLSHandshakeTimeout = 10 * time.Second

	// HTTPIdleConnsPerChannel 按启动时渠道数为每个 Transport 预留的空闲连接数
	HTTPIdleConnsPerChannel = 2

	// HTTPMaxIdleConnsLimit 单个 Transport 的全局空闲连接池上限
	HTTPMaxIdleConnsLimit = 1024

	// HTTPMaxIdleConnsPerHost 单host空闲连接数
	// 20：允许更多连接复用，减少连接建立延迟
	HTTPMaxIdleConnsPerHost = 20

	// HTTPMaxConnsPerHost 单host最大连接数
	HTTPMaxConnsPerHost = 50

	// TLSSessionCacheSize TLS会话缓存大小
	TLSSessionCacheSize = 1024
)

// 日志系统配置常量
const (
	// DefaultLogBufferSize 默认日志缓冲区大小（条数）
	DefaultLogBufferSize = 1000

	// DefaultLogWorkers 默认日志Worker协程数
	// 改为1以保证日志写入顺序(FIFO)
	// 多worker会导致竞争消费logChan,打乱日志顺序
	// 性能影响: 单worker仍支持批量写入,性能足够(1000条/秒+)
	DefaultLogWorkers = 1

	// LogBatchSize 批量写入日志的大小（条数）
	LogBatchSize = 100

	// LogBatchTimeout 批量写入超时时间
	LogBatchTimeout = 1 * time.Second

	// LogFlushTimeoutMs 单次日志刷盘的超时时间（毫秒）
	// 纯 MySQL 场景下 300ms 过于激进，轻微网络抖动会导致日志写入失败。
	// SQLite 场景下该超时通常不会触发（本地写入<10ms），但会影响最坏情况的关停耗时。
	LogFlushTimeoutMs = 3000

	// LogFlushMaxRetries 单批日志写入最大重试次数（含首次尝试）
	LogFlushMaxRetries = 2

	// LogFlushRetryBackoff 重试退避基准时间
	LogFlushRetryBackoff = 100 * time.Millisecond
)

// Token认证配置常量
const (
	// TokenRandomBytes Token随机字节数（生成64字符十六进制）
	TokenRandomBytes = 32

	// TokenExpiry Token有效期
	TokenExpiry = 24 * time.Hour

	// TokenCleanupInterval Token清理间隔
	TokenCleanupInterval = 1 * time.Hour
)

// Token统计配置常量
const (
	// DefaultTokenStatsBufferSize 默认Token统计更新队列大小（条数）
	// 设计原则：有界队列，避免每请求起goroutine导致资源失控
	DefaultTokenStatsBufferSize = 1000
)

// SQLite连接池配置常量
const (
	// SQLiteMaxOpenConnsFile 文件模式最大连接数（WAL写并发瓶颈）
	// 保持5：1写 + 4读 = 充分利用WAL模式并发能力
	SQLiteMaxOpenConnsFile = 5

	// SQLiteMaxIdleConnsFile 文件模式最大空闲连接数
	// [INFO] 从2提升到5：避免高并发时频繁创建/销毁连接
	// 设计原则：空闲连接数 = 最大连接数，减少连接重建开销
	SQLiteMaxIdleConnsFile = 5

	SQLiteAnalyticsReadConns = 4 ///< WAL 文件库日志分析读的只读连接数，与唯一写连接并发

	// SQLiteConnMaxLifetime 连接最大生命周期
	// [INFO] 从1分钟提升到5分钟：降低连接过期频率
	// 权衡：更长的生命周期 vs 更低的连接重建开销
	SQLiteConnMaxLifetime = 5 * time.Minute
)

// 性能优化配置常量
const (
	// LogCleanupInterval 日志清理间隔
	LogCleanupInterval = 1 * time.Hour
	// DebugLogCleanupInterval 调试日志固定清理间隔
	DebugLogCleanupInterval = 2 * time.Minute
)

// 启动超时配置（Fail-Fast：启动阶段网络问题应快速失败，避免卡死）
const (
	// StartupDBPingTimeout 数据库连接测试超时
	// 远端数据库冷启动、DNS 和 TLS 建连可能超过 10 秒；30 秒仍能在不可达时快速失败。
	StartupDBPingTimeout = 30 * time.Second
	// StartupMigrationTimeout 数据库迁移超时
	// 5min 选取理由：跨版本升级时，多次 ALTER TABLE ADD COLUMN（每次远程 RTT 可达数秒）
	// 加上 CREATE INDEX 会轻易耗尽 60s。正常重启路径因 loadAllExistingIndexes 跳过
	// 已存在索引仍 < 1s，5min 只是安全上限，覆盖首次部署 + 跨版本升级 + 网络抖动。
	StartupMigrationTimeout = 5 * time.Minute
)
