package storage

import (
	"context"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/oauthcost"
	"ccLoad/internal/util"
)

/**
 * @brief 版本化编辑的前置条件未满足。
 */
var ErrChannelEditConflict = model.ErrChannelEditConflict

/**
 * @brief 网关配置、鉴权与运行数据的持久化接口
 */
type Store interface {
	// === Channel Management ===
	ListConfigs(ctx context.Context) ([]*model.Config, error)
	GetConfig(ctx context.Context, id int64) (*model.Config, error)
	/**
	 * @brief 读取同一数据库快照中的渠道、Key 和编辑版本。
	 * @param ctx 数据库操作上下文。
	 * @param id 渠道 ID。
	 * @return 渠道快照。
	 * @return 按索引排序的 Key 快照。
	 * @return 不带引号的版本摘要，不包含冷却等运行状态。
	 * @return 渠道不存在或读取失败时的错误。
	 */
	GetChannelEditSnapshot(ctx context.Context, id int64) (*model.Config, []*model.APIKey, string, error)
	/**
	 * @brief 在同一事务内比较编辑版本并保存表单内容。
	 * @param ctx 数据库操作上下文。
	 * @param id 渠道 ID。
	 * @param upd 渠道表单配置。
	 * @param keys 要原位更新或完整替换的 Key，原位更新时 nil 表示不写 Key。
	 * @param replaceKeys 为 true 时完整替换 Key 集合。
	 * @param expectedVersion 编辑器读到的版本，空字符串允许无条件保存。
	 * @param mergeManagement 根据锁定的当前封套纯计算新管理配置，nil 时保留；可能在事务重试时再次调用。
	 * @return 保存后的渠道配置。
	 * @return 版本不符返回 ErrChannelEditConflict；不存在或写入失败时返回相应错误。
	 */
	UpdateChannelIfEditVersion(ctx context.Context, id int64, upd *model.Config, keys []*model.APIKey, replaceKeys bool, expectedVersion string, mergeManagement func(string) (string, error)) (*model.Config, error)
	CreateConfig(ctx context.Context, c *model.Config) (*model.Config, error)
	CreateConfigWithAPIKeys(ctx context.Context, c *model.Config, keys []*model.APIKey) (*model.Config, error)
	UpdateModelStateAndAPIKeyScopesIfSnapshotMatches(ctx context.Context, expected *model.Config, modelEntries []model.ModelEntry, scheduledCheckModel string, keys []*model.APIKey, scopes map[int]model.APIKeyModelScope) (bool, error)
	UpdateConfig(ctx context.Context, id int64, upd *model.Config) (*model.Config, error)
	CompareAndSwapOAuthCredential(ctx context.Context, channelID int64, expectedAuthType, expectedCredential, nextCredential string) (bool, error)
	/**
	 * @brief 在发送刷新请求前申领授权，阻止同一授权重放
	 * @param ctx 数据库操作上下文
	 * @param key 客户端身份与刷新令牌的 SHA-256 十六进制摘要
	 * @param owner 本次申领独有的随机标识
	 * @return 仅首次申领返回 true；已申领或已完成返回 false
	 * @return 数据库执行、读取影响行数或上下文取消时返回错误
	 * @note 并发安全；仅原 owner 确证未发送时可释放，不随渠道删除或凭据重导入清理
	 */
	RefreshClaim(ctx context.Context, key, owner string) (bool, error)
	/**
	 * @brief 释放确证未发送且属于当前 owner 的未完成刷新授权
	 * @param ctx 数据库操作上下文
	 * @param key 已申领授权的 SHA-256 十六进制摘要
	 * @param owner 本次成功申领时提供的随机标识
	 * @return 数据库失败、记录不存在、已完成或 owner 不匹配时返回错误
	 * @note 并发安全；旧版无 owner 记录不可释放
	 */
	RefreshRelease(ctx context.Context, key, owner string) error
	/**
	 * @brief 读取 Codex 刷新最终回执
	 * @param ctx 数据库操作上下文
	 * @param key 已申领授权的 SHA-256 十六进制摘要
	 * @return 原始回执；未申领或结果未知时为 nil
	 * @return 记录存在时为 true；未申领时为 false
	 * @return 数据库查询或上下文取消时返回错误
	 */
	RefreshRead(ctx context.Context, key string) ([]byte, bool, error)
	/**
	 * @brief 为已申领且未完成的 Codex 刷新授权保存唯一最终回执
	 * @param ctx 数据库操作上下文
	 * @param key 已申领授权的 SHA-256 十六进制摘要
	 * @param receipt 刷新交换结果序列化的私密回执
	 * @return 数据库执行、上下文取消、未申领或已完成时返回错误
	 * @note 并发安全；已有回执不可覆盖
	 */
	RefreshComplete(ctx context.Context, key string, receipt []byte) error
	// CompareAndSwapOAuthUsage persists a validated quota sample; costs come from OAuthQuotaCostViews.
	CompareAndSwapOAuthUsage(ctx context.Context, channelID int64, expectedAuthType, expectedCredential, nextCredential string) (bool, error)
	OAuthQuotaCostViews(ctx context.Context, usages map[int64]*oauthcost.Usage, at time.Time) (map[int64]*oauthcost.CostView, error)
	CompareAndSwapChannelManagement(ctx context.Context, channelID int64, expectedEnvelope, nextEnvelope string) (bool, error)
	ResetOAuthQuotaCostUsage(ctx context.Context, channelID int64, resetAt time.Time) error
	DisableOAuthChannelIfCredentialMatches(ctx context.Context, channelID int64, expectedAuthType, expectedCredential string) (bool, error)
	DisableConfigIfOAuthSnapshotMatches(ctx context.Context, expected *model.Config) (bool, error)
	DeleteConfigIfOAuthSnapshotMatches(ctx context.Context, expected *model.Config) (bool, error)
	UpdateModelStateIfSnapshotMatches(ctx context.Context, expected *model.Config, modelEntries []model.ModelEntry, scheduledCheckModel string, maxConcurrency *int) (bool, error)
	UpdateChannelEnabled(ctx context.Context, id int64, enabled bool) (*model.Config, error)
	BatchPatchConfigs(ctx context.Context, channelIDs []int64, patch model.BatchConfigPatch) (model.BatchConfigPatchResult, error)
	BatchDeleteModels(ctx context.Context, operations []model.BatchModelDeleteOperation) (model.BatchModelDeleteResult, error)
	DeleteConfig(ctx context.Context, id int64) error
	GetEnabledChannelsByModel(ctx context.Context, modelName string) ([]*model.Config, error)
	// GetEnabledSystemOneChannelsByModel 只返回 System One 渠道；聊天路由查询永不包含它们。
	GetEnabledSystemOneChannelsByModel(ctx context.Context, modelName string) ([]*model.Config, error)
	BatchUpdatePriority(ctx context.Context, updates []struct {
		ID       int64
		Priority int
	}) (int64, error)

	// === Channel URL Runtime State ===
	// 持久化URL级运行态（当前仅记录手动禁用），重启后由URLSelector回填
	LoadDisabledURLs(ctx context.Context) (map[int64][]string, error)
	SetURLDisabled(ctx context.Context, channelID int64, url string, disabled bool) error
	CleanupOrphanedURLStates(ctx context.Context, channelID int64, keepURLs []string) error

	// === API Key Management ===
	GetAPIKeys(ctx context.Context, channelID int64) ([]*model.APIKey, error)
	GetAPIKey(ctx context.Context, channelID int64, keyIndex int) (*model.APIKey, error)
	GetAllAPIKeys(ctx context.Context) (map[int64][]*model.APIKey, error)
	CreateAPIKeysBatch(ctx context.Context, keys []*model.APIKey) error
	UpdateAPIKeyModelScopes(ctx context.Context, channelID int64, scopesByIndex map[int]model.APIKeyModelScope) error
	SetAPIKeyDisabled(ctx context.Context, channelID int64, keyIndex int, disabled bool) error
	DeleteAPIKey(ctx context.Context, channelID int64, keyIndex int) error
	CompactKeyIndices(ctx context.Context, channelID int64, removedIndex int) error
	DeleteAllAPIKeys(ctx context.Context, channelID int64) error

	// === Cooldown Management ===
	ConfigureCooldown(settings util.CooldownSettings)
	// Channel-level cooldown
	GetAllChannelCooldowns(ctx context.Context) (map[int64]time.Time, error)
	// 渠道基础信息批量查询（名称+优先级+倍率区间，统计与渠道列表角标共用）
	FetchChannelInfoBatch(ctx context.Context, channelIDs map[int64]bool) (map[int64]model.ChannelInfo, error)
	BumpChannelCooldown(ctx context.Context, channelID int64, now time.Time, statusCode int) (time.Duration, error)
	/**
	 * @brief 清除渠道冷却，没有冷却记录时不写入。
	 * @param ctx 存储操作上下文。
	 * @param channelID 目标渠道 ID。
	 * @return 实际清除了冷却时为 true，本来没有冷却时为 false。
	 * @return 数据库操作失败时返回错误。
	 */
	ResetChannelCooldown(ctx context.Context, channelID int64) (bool, error)
	ResetAllCooldowns(ctx context.Context, channelID int64) error
	SetChannelCooldown(ctx context.Context, channelID int64, until time.Time) error
	/**
	 * @brief 仅在渠道启用且 OAuth 凭证仍匹配时原子写入渠道冷却。
	 * @param ctx 存储操作上下文。
	 * @param channelID 目标渠道 ID。
	 * @param expectedAuthType 失败凭证的 OAuth 类型。
	 * @param expectedCredential 预期的完整凭证 JSON，按原文比较。
	 * @param now 冷却起算时间。
	 * @param statusCode 指数退避使用的状态码。
	 * @param duration 固定冷却时长，零值使用指数退避。
	 * @return 写入的冷却时长；渠道或凭证不匹配时为零。
	 * @return 参数无效或存储失败时返回错误。
	 */
	CooldownChannelIfOAuthCredential(ctx context.Context, channelID int64, expectedAuthType, expectedCredential string, now time.Time, statusCode int, duration time.Duration) (time.Duration, error)
	// Key-level cooldown
	GetAllKeyCooldowns(ctx context.Context) (map[int64]map[int]time.Time, error)
	BumpKeyCooldown(ctx context.Context, channelID int64, keyIndex int, now time.Time, statusCode int) (time.Duration, error)
	/**
	 * @brief 清除 Key 冷却，没有冷却记录时不写入。
	 * @param ctx 存储操作上下文。
	 * @param channelID 目标渠道 ID。
	 * @param keyIndex 渠道内的 Key 序号。
	 * @return 实际清除了冷却时为 true，本来没有冷却时为 false。
	 * @return 数据库操作失败时返回错误。
	 */
	ResetKeyCooldown(ctx context.Context, channelID int64, keyIndex int) (bool, error)
	SetKeyCooldown(ctx context.Context, channelID int64, keyIndex int, until time.Time) error
	// Model-level cooldown
	GetAllModelCooldowns(ctx context.Context) (map[int64]map[string]time.Time, error)
	BumpModelCooldown(ctx context.Context, channelID int64, model string, now time.Time, statusCode int) (time.Duration, error)
	SetModelCooldown(ctx context.Context, channelID int64, model string, until time.Time) error
	/**
	 * @brief 原子延长同一渠道多个实际上游模型的冷却，保留较晚或相同的已有截止时间。
	 * @param ctx 存储操作上下文。
	 * @param channelID 目标渠道 ID。
	 * @param models 非空模型列表，按归一化后的名称排序并去重。
	 * @param until 共用的冷却截止时间。
	 * @return 模型名称无效、取消或存储失败时返回错误，否则 nil。
	 */
	ExtendModelCooldowns(ctx context.Context, channelID int64, models []string, until time.Time) error
	/**
	 * @brief 仅在事务内确认 OAuth 凭证未改变时设置模型冷却。
	 * @param ctx 存储操作上下文，取消时终止操作。
	 * @param channelID 目标渠道 ID。
	 * @param expectedAuthType 预期的 OAuth 认证类型，不接受 API Key 类型。
	 * @param expectedCredential 预期的完整凭证 JSON，按原文精确比较且不得为空。
	 * @param model 冷却模型名称，不得为空。
	 * @param until 冷却截止时间。
	 * @return 写入成功返回 true；false 且 error 为 nil 表示渠道不存在或身份不匹配，未写入冷却。
	 * @return 参数无效、上下文取消或存储操作失败时返回错误，否则 nil。
	 * @note 身份核对与冷却写入具有原子性；Hybrid 存储仅在写入成功后安排副本同步。
	 */
	SetModelCooldownIfOAuthCredential(ctx context.Context, channelID int64, expectedAuthType, expectedCredential, model string, until time.Time) (bool, error)
	/**
	 * @brief 暂停发生额度错误的 Accio 模型，同轮只授权一个调用方查询账号额度。
	 * @param ctx 存储操作上下文。
	 * @param channelID 目标渠道 ID。
	 * @param expectedCredential 预期的完整凭证原文。
	 * @param actualModel 发生额度错误的上游模型。
	 * @param now 本轮错误的时间基准。
	 * @return 临时窗口截止时间，含轮次精度；未登记临时冷却时为零值。
	 * @return 创建新窗口并应查询额度时为 true。
	 * @return 模型非法、取消或存储失败时返回错误。
	 */
	BeginAccioQuotaCooldown(ctx context.Context, channelID int64, expectedCredential, actualModel string, now time.Time) (time.Time, bool, error)
	/**
	 * @brief 只对身份与轮次仍匹配的临时窗口确认 Accio 账号额度冷却。
	 * @param ctx 存储操作上下文。
	 * @param channelID 目标渠道 ID。
	 * @param expectedCredential 预期的完整凭证原文。
	 * @param actualModel 发起本轮额度查询的上游模型。
	 * @param provisionalUntil BeginAccioQuotaCooldown 返回的原始时间，不得舍入。
	 * @param resetAt 已确认的额度恢复时间。
	 * @return 确认成功为 true；凭证或轮次已变化时为 false。
	 * @return 模型非法、取消或存储失败时返回错误。
	 */
	ConfirmAccioQuotaWindow(ctx context.Context, channelID int64, expectedCredential, actualModel string, provisionalUntil, resetAt time.Time) (bool, error)
	/**
	 * @brief 仅在旧凭证仍匹配时重授权 Accio，并清除该账号的额度及渠道冷却。
	 * @param ctx 存储操作上下文。
	 * @param channelID 目标渠道 ID。
	 * @param expectedCredential 预期的完整凭证原文。
	 * @param nextCredential 用户重新授权后的完整凭证原文。
	 * @return 成功重授权时为 true；凭证已变化时为 false。
	 * @return 凭证非法、取消或存储失败时返回错误。
	 */
	ReauthorizeAccioCredential(ctx context.Context, channelID int64, expectedCredential, nextCredential string) (bool, error)
	/**
	 * @brief 身份仍匹配时按当前存储策略原子递增模型冷却。
	 * @param ctx 存储操作上下文。
	 * @param channelID 目标渠道 ID。
	 * @param expectedAuthType 预期 OAuth 认证类型。
	 * @param expectedCredential 完整凭证快照。
	 * @param model 模型冷却键。
	 * @param now 本次错误的时间基准。
	 * @param statusCode 已归一的上游错误状态。
	 * @return 成功写入的截止时间；身份不匹配时为零值。
	 * @return 写入成功为 true，身份变化或渠道不存在为 false。
	 * @return 输入非法、取消或数据库失败时返回错误。
	 */
	BumpModelCooldownIfOAuthCredential(ctx context.Context, channelID int64, expectedAuthType, expectedCredential, model string, now time.Time, statusCode int) (time.Time, bool, error)
	/**
	 * @brief 查询指定 OAuth 类型和模型在截止时刻已过期的退避历史所属渠道。
	 * @param ctx 存储上下文，取消时终止查询。
	 * @param authType OAuth 认证类型，不接受 API Key 类型。
	 * @param name 模型冷却键，不得为空。
	 * @param cutoff 历史截止时间，不得为零。
	 * @return 仅填充 ID、AuthType、OAuthCredential 的身份快照，无历史时为空。
	 * @return 输入非法、取消或数据库失败时返回错误，否则 nil。
	 * @note 包含停用渠道；查询不清理历史，删除仍须校验凭证与截止时间。
	 */
	ListExpiredOAuthModelCooldowns(ctx context.Context, authType, name string, cutoff time.Time) ([]*model.Config, error)
	/**
	 * @brief 身份仍匹配时仅清除指定时刻以前已过期的模型退避历史。
	 * @param ctx 存储上下文。
	 * @param channelID 渠道 ID。
	 * @param expectedAuthType 预期 OAuth 类型。
	 * @param expectedCredential 完整凭证快照。
	 * @param model 模型冷却键。
	 * @param cutoff 成功请求发送时间，晚于该时刻的窗口保留。
	 * @return 实际清除返回 true；无历史或身份变化返回 false。
	 * @return 输入非法、取消或数据库失败返回错误，否则 nil。
	 */
	ResetExpiredModelCooldownIfOAuthCredential(ctx context.Context, channelID int64, expectedAuthType, expectedCredential, model string, cutoff time.Time) (bool, error)
	/**
	 * @brief 清除模型冷却，没有冷却记录时不写入。
	 * @param ctx 存储操作上下文。
	 * @param channelID 目标渠道 ID。
	 * @param model 模型冷却键。
	 * @return 实际清除了冷却时为 true，本来没有冷却时为 false。
	 * @return 数据库操作失败时返回错误；模型名称无效时也返回错误。
	 */
	ResetModelCooldown(ctx context.Context, channelID int64, model string) (bool, error)

	// === Log Management ===
	AddLog(ctx context.Context, e *model.LogEntry) error
	BatchAddLogs(ctx context.Context, logs []*model.LogEntry) error
	ListLogs(ctx context.Context, since time.Time, limit, offset int, filter *model.LogFilter) ([]*model.LogEntry, error)
	ListLogsRange(ctx context.Context, since, until time.Time, limit, offset int, filter *model.LogFilter) ([]*model.LogEntry, error)
	ListLogsRangeWithCount(ctx context.Context, since, until time.Time, limit, offset int, filter *model.LogFilter) ([]*model.LogEntry, int, error)
	GetTodayChannelURLStats(ctx context.Context, dayStart time.Time) ([]model.ChannelURLLogStat, error)
	CleanupLogsBefore(ctx context.Context, cutoff time.Time) error
	CleanupOAuthQuotaLedgerBefore(ctx context.Context, cutoff time.Time) error

	// === Debug Log Management ===
	AddDebugLog(ctx context.Context, e *model.DebugLogEntry) error
	GetDebugLogByLogID(ctx context.Context, logID int64) (*model.DebugLogEntry, error)
	CleanupDebugLogsBatch(ctx context.Context, cutoff time.Time, limit int) (int64, error)
	TruncateDebugLogs(ctx context.Context) error

	// === Metrics & Statistics ===
	AggregateRangeWithFilter(ctx context.Context, since, until time.Time, bucket time.Duration, filter *model.LogFilter) ([]model.MetricPoint, error)
	GetDistinctModels(ctx context.Context, since, until time.Time, filter *model.LogFilter) ([]string, error)
	GetDistinctStatusCodes(ctx context.Context, since, until time.Time, filter *model.LogFilter) ([]int, error)
	GetDistinctChannels(ctx context.Context, since, until time.Time, filter *model.LogFilter) ([]model.ChannelNameID, error)
	GetStats(ctx context.Context, startTime, endTime time.Time, filter *model.LogFilter, isToday bool) ([]model.StatsEntry, error)
	GetStatsLite(ctx context.Context, startTime, endTime time.Time, filter *model.LogFilter) ([]model.StatsEntry, error) // 轻量版：跳过RPM计算和渠道名填充
	GetUsageBreakdown(ctx context.Context, startTime, endTime time.Time, filter *model.LogFilter) ([]model.UsageBreakdownRow, error)
	GetRPMStats(ctx context.Context, startTime, endTime time.Time, filter *model.LogFilter, isToday bool) (*model.RPMStats, error)
	GetChannelSuccessRates(ctx context.Context, since time.Time) (map[int64]model.ChannelHealthStats, error)
	GetHealthTimeline(ctx context.Context, params model.HealthTimelineParams) ([]model.HealthTimelineRow, error)
	GetTodayChannelCosts(ctx context.Context, todayStart time.Time) (map[int64]float64, error) // 获取今日各渠道成本（启动时加载）

	// === Auth Token Management ===
	CreateAuthToken(ctx context.Context, token *model.AuthToken) error
	EnsureAuthToken(ctx context.Context, token *model.AuthToken) (bool, error)
	GetAuthToken(ctx context.Context, id int64) (*model.AuthToken, error)
	GetAuthTokenByValue(ctx context.Context, tokenHash string) (*model.AuthToken, error)
	ListAuthTokens(ctx context.Context) ([]*model.AuthToken, error)
	ListActiveAuthTokens(ctx context.Context) ([]*model.AuthToken, error)
	UpdateAuthToken(ctx context.Context, token *model.AuthToken) error
	DeleteAuthToken(ctx context.Context, id int64) error
	UpdateTokenLastUsed(ctx context.Context, tokenHash string, now time.Time) error
	UpdateTokenStats(ctx context.Context, tokenHash string, outcome model.TokenStatsOutcome, duration float64, isStreaming bool, firstByteTime float64, promptTokens int64, completionTokens int64, reasoningTokens int64, cacheReadTokens int64, cacheCreationTokens int64, costUSD float64, effectiveCostUSD float64, completedAt time.Time) error
	GetAuthTokenStatsInRange(ctx context.Context, startTime, endTime time.Time) (map[int64]*model.AuthTokenRangeStats, error)
	FillAuthTokenRPMStats(ctx context.Context, stats map[int64]*model.AuthTokenRangeStats, startTime, endTime time.Time, isToday bool) error

	// === Web Session Management ===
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
	RotateAdminSession(ctx context.Context, previous, access, refresh string, accessUntil, refreshUntil time.Time, client model.SessionClient) (model.WebSession, error)
	/**
	 * @brief 列出未到期的管理员会话族，最近续期的在前
	 * @param ctx 数据库操作上下文
	 * @return 有效会话族，没有时为空切片
	 * @return 查询失败时返回数据库错误
	 */
	ListAdminSessions(ctx context.Context) ([]model.AdminSession, error)
	/**
	 * @brief 删除管理员访问、刷新和已消费记录
	 * @param ctx 数据库操作上下文
	 * @param family 会话族，空值表示全部管理员会话
	 * @return 已吊销的管理员会话族，供授权流程取消在途操作
	 * @return 删除失败时返回数据库错误
	 */
	RevokeAdminSessions(ctx context.Context, family string) ([]string, error)
	CreateWebSession(ctx context.Context, token string, session model.WebSession) error
	GetWebSession(ctx context.Context, token string) (model.WebSession, bool, error)
	DeleteWebSession(ctx context.Context, token string) error
	DeleteWebSessionsByAuthTokenID(ctx context.Context, authTokenID int64) error
	CleanExpiredWebSessions(ctx context.Context) error
	LoadWebSessions(ctx context.Context) (map[string]model.WebSession, error)

	// === System Settings ===
	GetSetting(ctx context.Context, key string) (*model.SystemSetting, error)
	ListAllSettings(ctx context.Context) ([]*model.SystemSetting, error)
	/**
	 * @brief 仅当设置仍为读到的旧值时更新，防止恢复码并发重复消费。
	 * @param ctx 数据库操作上下文
	 * @param key 内部设置名
	 * @param old 预期旧值
	 * @param value 新值
	 * @return 更新成功为真，设置已变化或不存在为假
	 * @return 更新或读取影响行数失败时返回数据库错误
	 */
	CompareAndSwapSetting(ctx context.Context, key, old, value string) (bool, error)
	UpdateSetting(ctx context.Context, key, value string) error
	BatchUpdateSettings(ctx context.Context, updates map[string]string) error

	// === Traffic Statistics ===
	/**
	 * @brief 在单个事务内把一批流量计入分钟与日汇总。
	 * @param ctx 数据库操作上下文
	 * @param batch 量按键累加、峰值取最大值、名称覆盖；批内重复键先合并
	 * @return 写入或提交失败时返回数据库错误，整批不生效
	 * @note 模型名和实体名按列长以字符截断，并移除无法入库的字节
	 */
	AddTrafficBatch(ctx context.Context, batch model.TrafficBatch) error
	/**
	 * @brief 汇总时段内符合筛选条件的流量。
	 * @param ctx 数据库操作上下文
	 * @param filter 时段与维度条件；完整的本地日读日汇总，首尾不足一日且分钟量仍留存时读分钟汇总，否则计整日
	 * @return 四个方向的字节数，无数据时为零值
	 * @return 查询失败时返回数据库错误
	 */
	TrafficTotals(ctx context.Context, filter model.TrafficFilter) (model.TrafficBytes, error)
	/**
	 * @brief 查询单个统计范围在时段内的秒级峰值。
	 * @param ctx 数据库操作上下文
	 * @param scope 统计范围
	 * @param since 时段起点（含）
	 * @param until 时段终点（不含）
	 * @return 两个方向各自的峰值，数据源选择同 TrafficTotals，无数据时为零值
	 * @return 查询失败时返回数据库错误
	 */
	TrafficPeak(ctx context.Context, scope model.TrafficScope, since, until time.Time) (model.TrafficPeak, error)

	/**
	 * @brief 清理过期的分钟量与分钟峰值，日汇总永久保留。
	 * @param ctx 数据库操作上下文
	 * @param cutoff 早于它所在本地日零点的分钟数据被删除，使每个本地日的分钟量要么完整要么全无
	 * @return 删除失败时返回数据库错误
	 */
	CleanupTrafficMinutesBefore(ctx context.Context, cutoff time.Time) error

	/**
	 * @brief 按本地日或本地小时查询趋势。
	 * @param ctx 数据库操作上下文
	 * @param filter 时段与维度条件
	 * @param granularity 按天时数据源选择同 TrafficTotals；按小时时只读分钟汇总，超出分钟留存期的时段没有数据
	 * @return 按时间升序的时间桶，不含没有流量记录的桶
	 * @return 查询失败时返回数据库错误
	 */
	TrafficSeries(ctx context.Context, filter model.TrafficFilter, granularity model.TrafficGranularity) ([]model.TrafficSeriesPoint, error)
	/**
	 * @brief 按单个维度汇总时段内流量并排行。
	 * @param ctx 数据库操作上下文
	 * @param filter 时段与维度条件
	 * @param groupBy 分组维度
	 * @return 按总流量降序、键升序的行；该维度为空（含客户端侧的渠道 ID 0）的流量不入列
	 * @return 分组维度未知或查询失败时返回错误
	 */
	TrafficRank(ctx context.Context, filter model.TrafficFilter, groupBy model.TrafficGroupBy) ([]model.TrafficRankRow, error)
	/**
	 * @brief 列出筛选范围内出现过的渠道、令牌、模型、协议和来源。
	 * @param ctx 数据库操作上下文
	 * @param filter 时段与维度条件，所有非空条件都限制各项取值
	 * @return 各维度取值，没有时为 nil 切片
	 * @return 查询失败时返回数据库错误
	 */
	TrafficFilterOptions(ctx context.Context, filter model.TrafficFilter) (model.TrafficFilterOptions, error)
	/**
	 * @brief 首次调用时登记流量采集起点，之后只读取。
	 * @param ctx 数据库操作上下文
	 * @param now 首次登记使用的时刻，保留到秒
	 * @return 已登记的采集起点
	 * @return 写入或读取失败时返回数据库错误
	 */
	EnsureTrafficCollectionStart(ctx context.Context, now time.Time) (time.Time, error)

	// === Batch Operations ===
	ImportChannelBatch(ctx context.Context, channels []*model.ChannelWithKeys) (created, updated int, err error)

	// === Infrastructure ===
	Ping(ctx context.Context) error
	Close() error
}
