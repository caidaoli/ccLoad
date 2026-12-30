package app

import (
	"container/list"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"ccLoad/internal/accioauth"
	"ccLoad/internal/anthropicauth"
	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/codebuddyauth"
	"ccLoad/internal/codexauth"
	"ccLoad/internal/config"
	"ccLoad/internal/cooldown"
	"ccLoad/internal/cursorauth"
	"ccLoad/internal/loomyauth"
	"ccLoad/internal/model"
	"ccLoad/internal/privacy"
	"ccLoad/internal/protocol"
	protocolbuiltin "ccLoad/internal/protocol/builtin"
	"ccLoad/internal/qoderauth"
	"ccLoad/internal/qoderumid"
	"ccLoad/internal/storage"
	"ccLoad/internal/traffic"
	"ccLoad/internal/util"
	"ccLoad/internal/version"
	"ccLoad/internal/xaiauth"
	"ccLoad/internal/zaiauth"

	"github.com/gin-gonic/gin"
)

/**
 * @brief 持有代理、管理 API 及后台任务共享的服务依赖与生命周期。
 * @note Loomy 的协议客户端与进程内挑战、账号锁分离，持久业务状态仍保存在渠道凭证。
 */
type Server struct {
	// ============================================================================
	// 服务层
	// ============================================================================
	authService       *AuthService   // 认证授权服务
	logService        *LogService    // 日志管理服务
	configService     *ConfigService // 配置管理服务
	channelManagement *channelManagementService

	// ============================================================================
	// 核心字段
	// ============================================================================
	startedAt                     time.Time
	cpuUsage                      cpuUsageTracker // 运行状态查询间的 CPU 占用率采样(零值可用)
	cpuUserSecondsAtStart         float64         ///< 启动时进程已累计的用户态 CPU 秒数（含 exec 自重启前的历史）
	cpuSystemSecondsAtStart       float64         ///< 启动时进程已累计的内核态 CPU 秒数（含 exec 自重启前的历史）
	store                         storage.Store
	channelCache                  *storage.ChannelCache      // 高性能渠道缓存层
	keySelector                   *KeySelector               // Key选择器（多Key支持）
	cooldownManager               *cooldown.Manager          // 统一冷却管理器
	healthCache                   *HealthCache               // 渠道健康度缓存
	costCache                     *CostCache                 // 渠道每日成本缓存
	channelRPMLimiter             *rpmLimiter                // 渠道RPM限制器（内存滑动窗口）
	sessionAffinity               *sessionAffinityStore      // Anthropic/Codex 会话 → 渠道/Key 绑定
	sameChannelFailures           sameChannelFailureCounter  // same_channel_retries 跨请求连续失败计数(零值可用)
	channelConcurrencyLimiter     *channelConcurrencyLimiter // 渠道并发限制器（内存计数）
	statsCache                    *StatsCache                // 统计结果缓存层
	updateManager                 *version.UpdateManager     // 版本检查与可选自动应用的唯一状态源
	channelBalancer               *SmoothWeightedRR          // 渠道负载均衡器（平滑加权轮询）
	urlSelector                   *URLSelector               // URL选择器（多URL场景的延迟追踪与冷却）
	disabledURLSyncMu             sync.Mutex
	protocolRegistry              *protocol.Registry
	client                        *http.Client // HTTP客户端（全局默认）
	antigravityClient             *http.Client // Antigravity Cloud Code 和 OAuth 客户端
	xaiSSOClient                  *http.Client // xAI Web SSO 专用 HTTP/1.1 客户端
	credentialTransports          *credentialHTTPClientCache
	protocolCapabilities          protocolCapabilityCache
	skipTLSVerify                 bool                  // 透传给渠道级 Transport
	activeRequests                *activeRequestManager // 进行中请求（内存状态，不持久化）
	traffic                       *traffic.Recorder     ///< 代理流量内存记账器。
	httpRuntime                   httpProxyRuntimeMetrics
	restartMu                     sync.RWMutex
	restartFunc                   func()
	responsesExecutionSessions    *responsesExecutionSessionStore
	responsesWebsocketConnections *responsesWebsocketConnectionLimiter
	codexOAuth                    *codexOAuthManager
	codexService                  *codexauth.Service
	codexCredentials              *codexCredentialManager
	codexQuotaResetInFlight       sync.Map
	anthropicQuotaResetInFlight   sync.Map
	antigravityOAuth              *codexOAuthManager
	antigravityCredentials        *antigravityCredentialManager
	antigravityService            *antigravityauth.Service
	antigravityReplay             antigravityReplayCache
	xaiService                    *xaiauth.Service
	xaiCredentials                *xaiCredentialManager
	xaiOAuth                      *xaiOAuthManager
	anthropicService              *anthropicauth.Service
	anthropicCredentials          *anthropicCredentialManager
	anthropicOAuth                *codexOAuthManager
	zaiService                    *zaiauth.Service
	zaiPlans                      zaiPlanCache  ///< ZCode 套餐短期缓存，不持久化。
	zaiStart                      zaiStartGuard ///< 仅 Trial 使用的活动账号、并发和风控暂停。
	zaiCredentials                *zaiCredentialManager
	zaiOAuth                      *zaiOAuthManager
	accioService                  *accioauth.Service
	accioOAuth                    *codexOAuthManager
	accioCredentials              *accioCredentialManager
	accioModels                   sync.Map
	qoderService                  *qoderauth.Service
	qoderCredentials              *qoderCredentialManager
	qoderOAuth                    *qoderOAuthManager
	qoderUMID                     *qoderumid.Manager
	qoderModels                   sync.Map
	qoderCheckins                 sync.Map
	qoderUnavailableWindows       sync.Map ///< 渠道 ID → 上游确认无每日活动的签到窗口起点（Unix 秒），调度器同窗口不再复查。
	codeBuddyService              *codebuddyauth.Service
	loomyService                  *loomyauth.Service ///< 共享 Loomy 协议端点配置；渠道请求复制后应用自己的 HTTP 客户端。
	loomyState                    loomyRuntimeState  ///< 服务实例内的挑战、限流、账号锁及自动尝试保护。
	codeBuddyCredentials          *codeBuddyCredentialManager
	codeBuddyOAuth                *codeBuddyOAuthManager
	anthropicAdvisors             anthropicAdvisorOwners ///< 按调用方记录 advisor 历史所属的凭证。
	codeBuddyCommas               codeBuddyCommaCache    ///< 已成功的 CodeBuddy 身份句修复，仅保留有界内存摘要。
	cursorService                 *cursorauth.Service
	cursorCredentials             *cursorCredentialManager
	vertexCredentials             *vertexCredentialManager
	cursorRunnerMu                sync.RWMutex
	cursorRunner                  cursorauth.Runner
	cursorBridgeRequired          atomic.Bool
	cursorBridgeStartOnce         sync.Once
	ensureCursorBridge            func(context.Context) (string, error)
	startCursorBridge             func(context.Context, string) (cursorauth.Runner, error)
	antigravityPromptMatcher      *regexp.Regexp
	scheduledChannelChecksRunning sync.Map // channel ID -> in-flight detection
	plainRequestTargets           sync.Map ///< requestCompressionTarget -> bool：true 为已确认使用明文，false 为等待下一次 RPM 准入来验证明文。
	compressionFallbackPaused     sync.Map ///< requestCompressionTarget -> time.Time：明文也遭同样拒绝后暂停回退的截止时刻。

	// 异步统计（有界队列，避免每请求起goroutine）
	tokenStatsCh                   chan tokenStatsUpdate
	tokenStatsDropCount            atomic.Int64
	codexPassiveUsageCh            chan codexPassiveUsageTask
	codexPassiveUsageDropCount     atomic.Int64
	anthropicPassiveUsageCh        chan anthropicPassiveUsageTask
	anthropicPassiveUsageDropCount atomic.Int64

	// 运行时配置（启动时从数据库加载，修改后重启生效）
	maxKeyRetries     int // 单个渠道内最大Key重试次数
	bodyLimits        requestBodyLimits
	requestBodyMemory requestBodyMemoryBudget ///< 所有 HTTP 代理请求共享的正文缓冲预算。
	firstByteTimeout  time.Duration           // 上游首字节超时（流式请求）
	httpReadTimeout   time.Duration           // 下游请求读取超时（HTTP Server ReadTimeout）
	streamTimeout     time.Duration           // 流式请求总超时
	// 流式请求上游连续无数据超时（可按协议覆盖）
	streamIdleTimeout time.Duration
	nonStreamTimeout  time.Duration // 非流式请求超时
	// 上游 HTTP/1.1、HTTP/2 和 WebSocket 物理连接最长复用时间；0 表示不限制。
	upstreamConnectionMaxAge time.Duration
	upstreamChannelCount     int // 启动时持久化渠道数，用于后续隔离 Transport 的连接池容量
	// 仅供测试注入（缩短下游与上游 WebSocket 的 idle/ping 间隔以覆盖保活路径）；
	// 生产始终为零值，实际取值回退到各自的默认常量。
	responsesWebsocketIdleTimeoutOverride  time.Duration
	responsesWebsocketPingIntervalOverride time.Duration
	protocolTimeouts                       map[string]protocolTimeoutConfig // 按运行时上游协议覆盖超时，0=回退全局
	// 模型匹配配置（启动时从数据库加载，修改后重启生效）
	modelFuzzyMatch  bool // 未命中时启用模糊匹配（子串匹配+版本排序）
	codexMap429To503 bool
	// 渠道未配置专属规则时使用的进程级默认规则。
	globalCooldownDetectionRules *model.CooldownDetectionRules
	// anthropicOAuthFingerprints caches only durable account platforms; software is request-scoped.
	anthropicOAuthFingerprintMu      sync.Mutex
	anthropicOAuthFingerprints       map[string]anthropicOAuthPlatform
	anthropicOAuthFingerprintDirty   map[string]bool
	anthropicOAuthFingerprintSaving  map[string]bool
	anthropicOAuthFingerprintRetryAt map[string]time.Time
	// 多模态回退映射使用不可变快照热更新；更新锁保证持久化顺序与运行态发布顺序一致。
	multimodalFallbackModels   atomic.Pointer[multimodalFallbackSnapshot]
	multimodalFallbackUpdateMu sync.Mutex
	modelPricingUpdateMu       sync.Mutex
	settingsUpdateMu           sync.Mutex
	// 动态思考等级与隐私配置整份替换发布，代理路径每次读取当前快照。
	privacyPolicy          atomic.Pointer[privacy.Policy]
	privacyEngine          *privacy.Engine
	privacyStats           privacyStats
	reasoningAuto          atomic.Pointer[model.ReasoningAutoConfig]
	reasoningStates        reasoningStateStore
	reasoningDecisionSlots chan struct{}
	reasoningShared        reasoningDecisionShare

	// 登录速率限制器（用于传递给AuthService）
	loginRateLimiter *util.LoginRateLimiter

	// 并发控制
	concurrencySem chan struct{} // 信号量：限制最大并发请求数（防止goroutine爆炸）
	maxConcurrency int           // 最大并发数（默认1000）

	// 优雅关闭机制
	baseCtx                 context.Context    // server生命周期context，Shutdown时取消
	baseCancel              context.CancelFunc // 取消baseCtx
	shutdownCh              chan struct{}      // 关闭信号channel
	shutdownDone            chan struct{}      // Shutdown完成信号（幂等）
	isShuttingDown          atomic.Bool        // shutdown标志，防止向已关闭channel写入
	modelCatalogSyncMu      sync.Mutex         // 串行化模型目录启动和关闭，保护 WaitGroup
	modelCatalogSyncStarted atomic.Bool
	wg                      sync.WaitGroup // 等待所有后台goroutine结束

	oauthCredentialImportRunMu   sync.Mutex
	oauthCredentialImportJobsMu  sync.Mutex
	oauthCredentialImportJobs    *oauthCredentialImportJobManager
	oauthCredentialCleanupJobsMu sync.Mutex
	oauthCredentialCleanupJobs   *oauthCredentialCleanupJobManager
	oauthCredentialRefreshes     *oauthCredentialRefreshTracker

	trafficInflight sync.WaitGroup ///< 尚未结束的流量计量请求，关闭时等其排空后做最后一次写库
}

// NewServer 创建并初始化一个新的 Server 实例
func NewServer(store storage.Store) *Server {
	return newServer(NewConfigService(store), config.LogBatchTimeout)
}

/**
 * @brief 从持久配置构建服务并启动共享后台工作流程。
 * @param configService 绑定服务存储的启动配置。
 * @param logBatchTimeout 日志批量写入的最大等待时长，单位为 time.Duration。
 * @return 返回完成初始化并已启动后台任务的服务实例。
 * @note 调用方负责关闭服务；关键配置初始化失败会终止进程。
 */
func newServer(configService *ConfigService, logBatchTimeout time.Duration) *Server {
	startedAt := time.Now()
	loadStartupSettings(configService)
	store := configService.store
	log.Print("[INFO] ConfigService已加载系统配置（支持Web界面管理）")

	// 管理员密码：仅从环境变量读取（安全考虑：密码不应存储在数据库中）
	password := os.Getenv("CCLOAD_PASS")
	if password == "" {
		log.Print("[FATAL] 未设置 CCLOAD_PASS，出于安全原因程序将退出。请设置强管理员密码后重试。")
		os.Exit(1)
	}

	log.Printf("[INFO] 管理员密码已从环境变量加载（长度: %d 字符）", len(password))
	provisionCtx, provisionCancel := context.WithTimeout(context.Background(), authTokenProvisionTimeout)
	provisionResult, err := ProvisionAuthTokensFromEnv(provisionCtx, store)
	provisionCancel()
	if err != nil {
		log.Fatalf("[FATAL] API令牌预置失败: %v", err)
	}
	if provisionResult.Configured > 0 {
		log.Printf("[INFO] API令牌预置完成（配置: %d, 新增: %d）", provisionResult.Configured, provisionResult.Created)
	}
	log.Print("[INFO] API访问令牌将从数据库动态加载（支持Web界面管理与环境变量预置）")

	// 从ConfigService读取运行时配置（启动时加载一次，修改后重启生效）
	runtimeCfg := loadServerRuntimeConfig(configService)
	warnMigratedEnvSettings()

	// TLS证书验证配置（仅环境变量）
	// 这是一个危险开关：一旦关闭证书校验，上游 HTTPS 等同明文 + 任意中间人。
	skipTLSVerify := os.Getenv("CCLOAD_ALLOW_INSECURE_TLS") == "1"
	if skipTLSVerify {
		log.Print("[WARN] 已禁用上游 TLS 证书校验（InsecureSkipVerify=true）：仅用于临时排障/受控内网环境")
	}

	channelLoadCtx, channelLoadCancel := context.WithTimeout(context.Background(), 5*time.Second)
	channels, err := store.ListConfigs(channelLoadCtx)
	channelLoadCancel()
	if err != nil {
		log.Fatalf("[FATAL] 加载渠道配置失败: %v", err)
	}
	log.Printf("[INFO] 已加载渠道配置（%d项）", len(channels))

	// 所有上游 Transport 使用同一连接池策略；按启动时渠道数为每个池预留容量。
	transport := buildHTTPTransport(skipTLSVerify, len(channels))
	log.Printf("[INFO] HTTP/2已启用（HTTPS自动协商）；Antigravity Cloud Code 固定使用 HTTP/1.1；单 Transport 空闲连接上限=%d", transport.MaxIdleConns)
	logHostOverrides(getHostOverrides())

	client := newUpstreamHTTPClient(transport, runtimeCfg.UpstreamConnectionMaxAge)
	antigravityClient := newAntigravityHTTPClient(transport, runtimeCfg.UpstreamConnectionMaxAge)
	s := newProxyServer(configService, runtimeCfg, client, antigravityClient, logBatchTimeout)
	s.startedAt = startedAt
	s.cpuUserSecondsAtStart, s.cpuSystemSecondsAtStart, _ = readProcessCPUSeconds()
	s.skipTLSVerify = skipTLSVerify
	s.upstreamChannelCount = len(channels)
	s.protocolRegistry = newProtocolRegistry()
	s.xaiSSOClient = newXAISSOHTTPClient(transport)
	s.channelManagement = newChannelManagementService(store, s.getClientForChannel)
	s.cursorBridgeRequired.Store(hasCursorChannel(channels))
	s.initOAuthLogin()
	bootstrapCostAndURLStats(store, s.costCache, s.urlSelector)

	// 初始化统计缓存层（减少重复聚合查询）
	s.statsCache = NewStatsCache(store)
	log.Print("[INFO] 统计缓存已启用（智能 TTL，减少数据库聚合查询）")

	s.loginRateLimiter = util.NewLoginRateLimiter()
	s.authService = NewAuthService(
		password,
		s.loginRateLimiter,
		store, // 传入store用于热更新令牌
		s.configService,
	)
	s.authService.RegisterWebSessionRevokeHook(s.xaiOAuth.cancelByAdmin)

	s.startProxyWorkers()
	s.startBackgroundWorkers(channels)
	s.startScheduledChannelCheckLoop()

	s.oauthCredentialImportJobs = newOAuthCredentialImportJobManager(s.baseCtx, oauthCredentialImportMaxRunningJobs)
	s.oauthCredentialCleanupJobs = newOAuthCredentialCleanupJobManager(s.baseCtx)

	s.logService.StartCleanupLoop()
	return s
}

/**
 * @brief 读取启动配置并发布自定义模型定价。
 * @param configService 绑定当前存储的配置服务。
 * @note 读取失败时终止进程，非法价格按未配置处理。
 */
func loadStartupSettings(configService *ConfigService) {
	loadCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := configService.LoadDefaults(loadCtx); err != nil {
		log.Fatalf("[FATAL] ConfigService初始化失败: %v", err)
	}
	if err := util.InstallCustomModelPricingJSON(configService.GetString(modelCustomPricingSettingKey, "{}")); err != nil {
		// 数据库中的历史非法值不得以部分结果污染运行态；设置接口会继续拒绝该值。
		log.Printf("[WARN] 无效的 %s，已回退为未配置: %v", modelCustomPricingSettingKey, err)
		_ = util.InstallCustomModelPricing(nil)
	}
}

/**
 * @brief 创建包含全部内置转换器的独立协议注册表。
 * @return 可在处理请求之前注册自定义转换器的注册表。
 */
func newProtocolRegistry() *protocol.Registry {
	reg := protocol.NewRegistry()
	protocolbuiltin.Register(reg)
	return reg
}

/**
 * @brief 装配代理请求的运行时状态及上游凭证服务。
 * @param configService 已加载启动配置的配置服务。
 * @param runtimeCfg 当前实例的运行时参数。
 * @param client 默认上游客户端。
 * @param antigravityClient Antigravity 专用客户端。
 * @param logBatchTimeout 日志批量写入的最大等待时间。
 * @return 尚未启动请求后台任务的服务。
 * @note 调用方在启动前配置认证服务和协议注册表，使用后调用 Shutdown。
 */
func newProxyServer(configService *ConfigService, runtimeCfg serverRuntimeConfig, client, antigravityClient *http.Client, logBatchTimeout time.Duration) *Server {
	store := configService.store
	// 运行时配置必须归属具体 Server/存储实例，构造函数不修改进程级状态。
	bodyLimits := newRequestBodyLimits(runtimeCfg.MaxBodyBytes, runtimeCfg.MaxImageBodyBytes)
	store.ConfigureCooldown(runtimeCfg.Cooldown)

	maxConcurrency := runtimeCfg.MaxConcurrency
	baseCtx, baseCancel := context.WithCancel(context.Background())

	s := &Server{
		store:                  store,
		configService:          configService,
		reasoningDecisionSlots: make(chan struct{}, 16),

		// 运行时配置（启动时加载，修改后重启生效）
		maxKeyRetries:            runtimeCfg.MaxKeyRetries,
		bodyLimits:               bodyLimits,
		requestBodyMemory:        requestBodyMemoryBudget{limit: int64(runtimeCfg.RequestBodyMemoryBudgetBytes)},
		firstByteTimeout:         runtimeCfg.FirstByteTimeout,
		httpReadTimeout:          runtimeCfg.HTTPReadTimeout,
		streamTimeout:            runtimeCfg.StreamTimeout,
		streamIdleTimeout:        runtimeCfg.StreamIdleTimeout,
		nonStreamTimeout:         runtimeCfg.NonStreamTimeout,
		upstreamConnectionMaxAge: runtimeCfg.UpstreamConnectionMaxAge,
		protocolTimeouts:         runtimeCfg.ProtocolTimeouts,
		// 模型匹配配置（启动时加载，修改后重启生效）
		modelFuzzyMatch:              runtimeCfg.ModelFuzzyMatch,
		codexMap429To503:             runtimeCfg.CodexMap429To503,
		globalCooldownDetectionRules: runtimeCfg.GlobalCooldownDetectionRules,

		// HTTP客户端：不设置请求总超时，连接复用时限只轮换连接池，不中断在途请求。
		client:               client,
		antigravityClient:    antigravityClient,
		credentialTransports: newCredentialHTTPClientCache(credentialHTTPClientCacheCapacity),

		// 并发控制：使用信号量限制最大并发请求数
		concurrencySem: make(chan struct{}, maxConcurrency),
		maxConcurrency: maxConcurrency,

		// 初始化优雅关闭机制
		baseCtx:                  baseCtx,
		baseCancel:               baseCancel,
		shutdownCh:               make(chan struct{}),
		shutdownDone:             make(chan struct{}),
		oauthCredentialRefreshes: newOAuthCredentialRefreshTracker(),
		ensureCursorBridge:       cursorauth.EnsureBridge,
		startCursorBridge:        startCursorSDKRunner,

		// Token统计队列（避免每请求起goroutine）
		tokenStatsCh:            make(chan tokenStatsUpdate, config.DefaultTokenStatsBufferSize),
		codexPassiveUsageCh:     make(chan codexPassiveUsageTask, codexPassiveUsageQueueSize),
		anthropicPassiveUsageCh: make(chan anthropicPassiveUsageTask, anthropicPassiveUsageQueueSize),

		activeRequests: newActiveRequestManager(),
		traffic:        traffic.NewRecorder(time.Now),
		responsesExecutionSessions: newResponsesExecutionSessionStore(
			configService,
			bodyLimits.maxForPath("/v1/responses"),
			runtimeCfg.UpstreamConnectionMaxAge,
		),
		responsesWebsocketConnections: newResponsesWebsocketConnectionLimiter(
			configService.GetInt(responsesWebsocketMaxConnectionsSetting, defaultResponsesWebsocketConnectionLimit),
			configService.GetInt(
				responsesWebsocketMaxConnectionsPerTokenSetting,
				defaultResponsesWebsocketConnectionPerSubjectLimit,
			),
		),
		channelRPMLimiter:         newRPMLimiter(time.Now),
		channelConcurrencyLimiter: newChannelConcurrencyLimiter(),
		sessionAffinity:           newSessionAffinityStore(),
	}
	s.setMultimodalFallbackModels(runtimeCfg.MultimodalFallbackModels)
	// Trial 暂停复用存储使用的同一份启动配置，不读取默认全局策略。
	s.zaiStart.policy = util.NewCooldownPolicy(runtimeCfg.Cooldown)
	s.reasoningAuto.Store(runtimeCfg.ReasoningAuto)
	s.privacyPolicy.Store(runtimeCfg.PrivacyPolicy)
	privacyEngine, err := privacy.NewEngineWithKey(configService.GetString(config.PrivacyPlaceholderKeySettingKey, ""))
	if err != nil {
		log.Fatalf("[FATAL] 无效的 %s: %v", config.PrivacyPlaceholderKeySettingKey, err)
	}
	s.privacyEngine = privacyEngine

	// 初始化高性能缓存层（60秒TTL，避免数据库性能杀手查询）
	s.channelCache = storage.NewChannelCache(store, 60*time.Second)

	s.codexService = codexauth.NewService(s.client)
	s.codexCredentials = newCodexCredentialManager(s.codexService, store, s.getClientForChannel, func(int64) {
		s.InvalidateChannelListCache()
	})
	s.codexCredentials.refreshTracker = s.oauthCredentialRefreshes
	s.antigravityService = antigravityauth.NewService(s.antigravityClient)
	clientID := strings.TrimSpace(os.Getenv("ANTIGRAVITY_OAUTH_CLIENT_ID"))
	clientSecret := strings.TrimSpace(os.Getenv("ANTIGRAVITY_OAUTH_CLIENT_SECRET"))
	if (clientID == "") != (clientSecret == "") {
		log.Fatal("[FATAL] ANTIGRAVITY_OAUTH_CLIENT_ID 和 ANTIGRAVITY_OAUTH_CLIENT_SECRET 必须同时设置")
	}
	if clientID != "" {
		s.antigravityService.ClientID, s.antigravityService.ClientSecret = clientID, clientSecret
	}
	// ANTIGRAVITY_URL 重启生效。选择 AICode 时，Cloud Code 的项目、额度和续接仍使用 Cloud Code 端点。
	if baseURL := strings.TrimSpace(configService.GetString(config.AntigravityURLSettingKey, "")); baseURL != "" {
		s.antigravityService.DailyAPIBaseURL = baseURL
	}
	s.antigravityPromptMatcher = loadAntigravityPromptMatcher(configService)
	s.antigravityCredentials = newAntigravityCredentialManager(s.antigravityService, store, s.getClientForChannel, func(int64) {
		s.InvalidateChannelListCache()
	})
	s.antigravityCredentials.refreshTracker = s.oauthCredentialRefreshes
	s.antigravityCredentials.disableTOSAccount = s.disableAntigravityAccount
	s.xaiService = xaiauth.NewService(s.client)
	s.xaiCredentials = newXAICredentialManager(store, s.getClientForChannel, func(int64) {
		s.InvalidateChannelListCache()
	})
	s.xaiCredentials.refreshTracker = s.oauthCredentialRefreshes
	s.anthropicService = anthropicauth.NewService(s.client)
	s.anthropicCredentials = newAnthropicCredentialManager(
		s.anthropicService, store, s.getClientForChannel, func(int64) { s.InvalidateChannelListCache() },
	)
	s.anthropicCredentials.refreshTracker = s.oauthCredentialRefreshes
	s.anthropicCredentials.advisorOwners = &s.anthropicAdvisors
	s.anthropicCredentials.disableAccountOnHold = s.disableTerminalOAuthCredential
	s.zaiService = zaiauth.NewService(s.client)
	s.qoderUMID = qoderumid.NewManager(s.baseCtx, "data", s.client)
	s.accioService = accioauth.NewService(s.client)
	s.accioCredentials = &accioCredentialManager{server: s}
	s.qoderService = qoderauth.NewService(s.client)
	s.qoderService.RiskHeaders = func(ctx context.Context, credential *qoderauth.Credential) (http.Header, error) {
		return s.qoderUMID.Headers(ctx, credential.Region, credential.UserID)
	}
	s.qoderCredentials = &qoderCredentialManager{server: s}
	s.codeBuddyService = codebuddyauth.NewService(s.client)
	s.loomyService = loomyauth.NewService(s.client)
	s.codeBuddyCredentials = &codeBuddyCredentialManager{server: s}
	s.zaiCredentials = newZAICredentialManager(store, s.getClientForChannel, func(int64) {
		s.InvalidateChannelListCache()
	})
	s.zaiCredentials.refreshTracker = s.oauthCredentialRefreshes
	s.cursorService = cursorauth.NewService(s.client)
	s.cursorCredentials = newCursorCredentialManager(store, s.getClientForChannel, func(int64) {
		s.InvalidateChannelListCache()
	})
	s.cursorCredentials.refreshTracker = s.oauthCredentialRefreshes
	s.vertexCredentials = newVertexCredentialManager(s.getClientForChannel)

	// 初始化冷却管理器（统一管理渠道级和Key级冷却）
	s.cooldownManager = cooldown.NewManager(store)

	// 初始化Key选择器（移除store依赖，避免重复查询）
	s.keySelector = NewKeySelector()

	// 初始化渠道负载均衡器（平滑加权轮询，确定性分流）
	s.channelBalancer = NewSmoothWeightedRR()

	// 初始化URL选择器（多URL场景：EWMA延迟追踪+URL级冷却）
	s.urlSelector = NewURLSelector()

	// 初始化健康度缓存（启动时读取配置，修改后重启生效）
	healthConfig := loadHealthScoreConfig(configService)
	s.healthCache = NewHealthCache(store, healthConfig, s.shutdownCh, &s.isShuttingDown, &s.wg)
	if healthConfig.Enabled {
		log.Print("[INFO] 健康度排序已启用（基于成功率动态调整渠道优先级；冷却仍按原规则过滤）")
	}

	s.costCache = NewCostCache()
	s.logService = NewLogService(
		store,
		config.DefaultLogBufferSize,
		config.DefaultLogWorkers,
		runtimeCfg.LogRetentionDays, // 启动时读取，修改后重启生效
		s.shutdownCh,
		&s.isShuttingDown,
		&s.wg,
	)
	s.logService.batchTimeout = logBatchTimeout
	return s
}

/**
 * @brief 为管理端创建 OAuth 登录会话与凭证导入回调。
 * @note 使用代理侧已装配的上游服务，仅在启动时调用。
 */
func (s *Server) initOAuthLogin() {
	store := s.store
	s.codexOAuth = newCodexOAuthManager(s.codexService, store, func(channelID int64) {
		s.codexCredentials.invalidate(channelID)
		s.invalidateCooldownCache()
		s.InvalidateChannelListCache()
	})
	s.antigravityOAuth = newAntigravityOAuthManager(s.antigravityService, store, func(channelID int64) {
		s.antigravityCredentials.invalidate(channelID)
		s.invalidateCooldownCache()
		s.InvalidateChannelListCache()
	})
	s.xaiOAuth = newXAIOAuthManager(
		s.baseCtx,
		s.xaiService,
		func(ctx context.Context, options oauthLoginOptions, credential *xaiauth.Credential) (*xaiauth.Credential, error) {
			service := s.xaiService
			if options.client != nil {
				service = nil
			}
			return completeXAICredential(ctx, service, options.clientOr(s.client), credential, xaiauth.CLIBaseURL)
		},
		func(ctx context.Context, options oauthLoginOptions, credential *xaiauth.Credential) (int64, error) {
			cfg, _, err := createOrUpdateXAIChannel(ctx, store, credential, options.proxyURL)
			if err != nil {
				return 0, err
			}
			s.xaiCredentials.invalidate(cfg.ID)
			s.invalidateCooldownCache()
			s.InvalidateChannelListCache()
			return cfg.ID, nil
		},
	)
	anthropicModelBaseURL := s.withOAuthBaseURLOverride(newAnthropicOAuthChannel("", "")).URLs[0].RuntimeURL()
	s.anthropicOAuth = newAnthropicOAuthManager(s.anthropicService, store, anthropicModelBaseURL, func(channelID int64) {
		s.anthropicCredentials.invalidate(channelID)
		s.invalidateCooldownCache()
		s.InvalidateChannelListCache()
	})
	s.accioOAuth = newAccioOAuthManager(s)
	s.qoderOAuth = &qoderOAuthManager{server: s, sessions: make(map[string]*qoderLoginSession)}
	s.codeBuddyOAuth = &codeBuddyOAuthManager{server: s, sessions: make(map[string]*codeBuddyLoginSession)}
	s.zaiOAuth = newZAIOAuthManager(
		s.baseCtx,
		s.zaiService,
		func(ctx context.Context, options zaiOAuthOptions, accessToken string) (*zaiauth.Credential, error) {
			return s.buildZAICredential(ctx, zaiCredentialImportRequest{AccessToken: accessToken, Site: options.site}, options.oauthLoginOptions)
		},
		func(ctx context.Context, options zaiOAuthOptions, credential *zaiauth.Credential) (int64, string, error) {
			cfg, _, err := s.commitZAICredential(ctx, credential, options.oauthLoginOptions)
			if err != nil {
				return 0, "", err
			}
			return cfg.ID, cfg.Name, nil
		},
	)
}

func hasCursorChannel(channels []*model.Config) bool {
	for _, channel := range channels {
		if channel != nil && channel.UsesCursorOAuth() {
			return true
		}
	}
	return false
}

const cursorBridgeInitializationTimeout = 5 * time.Minute

// StartCursorSDKBridge initializes the pinned companion in the background.
// Non-Cursor deployments never perform installation or process startup work.
func (s *Server) StartCursorSDKBridge() {
	if !s.cursorBridgeRequired.Load() || s.isShuttingDown.Load() {
		return
	}
	s.cursorBridgeStartOnce.Do(func() {
		if s.ensureCursorBridge == nil || s.startCursorBridge == nil {
			log.Print("[WARN] Cursor SDK Bridge 后台初始化不可用")
			return
		}
		s.wg.Go(func() {
			ctx, cancel := context.WithTimeout(s.baseCtx, cursorBridgeInitializationTimeout)
			defer cancel()
			if err := s.initializeCursorSDKBridge(ctx); err != nil {
				if !errors.Is(err, context.Canceled) {
					log.Printf("[WARN] Cursor SDK Bridge 后台初始化失败: %v", err)
				}
			}
		})
	})
}

func (s *Server) initializeCursorSDKBridge(ctx context.Context) error {
	path, err := s.ensureCursorBridge(ctx)
	if err != nil {
		return fmt.Errorf("ensure cursor-sdk-bridge: %w", err)
	}
	runner, err := s.startCursorBridge(ctx, path)
	if err != nil {
		return fmt.Errorf("start cursor-sdk-bridge: %w", err)
	}
	if s.isShuttingDown.Load() {
		closeCursorRunner(runner)
		return context.Canceled
	}
	previous := s.swapCursorRunner(runner)
	closeCursorRunner(previous)
	log.Printf("[INFO] Cursor SDK Bridge 已就绪: %s", path)
	return nil
}

func startCursorSDKRunner(ctx context.Context, path string) (cursorauth.Runner, error) {
	runner := cursorauth.NewSDKRunner(path)
	if err := runner.Start(ctx); err != nil {
		closeCursorRunner(runner)
		return nil, err
	}
	return runner, nil
}

func (s *Server) cursorRunnerSnapshot() cursorauth.Runner {
	s.cursorRunnerMu.RLock()
	defer s.cursorRunnerMu.RUnlock()
	return s.cursorRunner
}

func (s *Server) swapCursorRunner(next cursorauth.Runner) cursorauth.Runner {
	s.cursorRunnerMu.Lock()
	previous := s.cursorRunner
	s.cursorRunner = next
	s.cursorRunnerMu.Unlock()
	return previous
}

func closeCursorRunner(runner cursorauth.Runner) {
	closer, ok := runner.(interface{ Close(context.Context) error })
	if !ok || closer == nil {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 2*cursorauth.BridgeShutdownGrace)
	if err := closer.Close(closeCtx); err != nil {
		log.Printf("[WARN] 关闭 Cursor SDK Bridge Runner 失败: %v", err)
	}
	cancel()
}

func loadAntigravityPromptMatcher(configService *ConfigService) *regexp.Regexp {
	var words []string
	if err := json.Unmarshal([]byte(configService.GetString("antigravity_sensitive_words", config.DefaultAntigravitySensitiveWordsJSON)), &words); err != nil {
		log.Printf("[WARN] 无效的 antigravity_sensitive_words，已禁用提示词替换: %v", err)
		return nil
	}
	return buildAntigravitySensitiveWordMatcher(words)
}

// StartModelCatalogSync 加载本地快照，并在启用时同步官方模型目录。
func (s *Server) StartModelCatalogSync() {
	s.modelCatalogSyncMu.Lock()
	defer s.modelCatalogSyncMu.Unlock()
	if s.isShuttingDown.Load() || !s.modelCatalogSyncStarted.CompareAndSwap(false, true) {
		return
	}

	intervalHours := normalizeModelCatalogSyncIntervalHours(
		s.configService.GetFloat("model_catalog_sync_interval_hours", defaultModelCatalogSyncHours),
	)
	syncer := NewModelCatalogSyncer(
		&http.Client{Timeout: modelCatalogRequestTimeout},
		modelsDevCatalogURL,
		modelCatalogCachePath(),
	)
	if err := syncer.LoadCache(); err != nil {
		log.Printf("[WARN] 模型目录缓存加载失败: %v", err)
	}
	if intervalHours == 0 {
		return
	}

	interval, valid := settingDurationFromFloat64(intervalHours, time.Hour)
	if !valid || interval <= 0 {
		log.Printf("[WARN] 无效的模型目录同步间隔: %v 小时", intervalHours)
		return
	}
	s.wg.Add(1)
	go s.runModelCatalogSyncLoop(syncer, interval)
}

type protocolTimeoutConfig struct {
	FirstByteTimeout  time.Duration
	StreamTimeout     time.Duration
	StreamIdleTimeout time.Duration
	NonStreamTimeout  time.Duration
}

/**
 * @brief 从系统设置解析的实例启动配置，包括可在运行期替换的策略初值。
 */
type serverRuntimeConfig struct {
	MaxKeyRetries                int
	MaxConcurrency               int
	MaxBodyBytes                 int
	MaxImageBodyBytes            int
	RequestBodyMemoryBudgetBytes int ///< HTTP 代理正文缓冲的实例级预算，单位字节。
	HTTPReadTimeout              time.Duration
	FirstByteTimeout             time.Duration
	StreamTimeout                time.Duration
	StreamIdleTimeout            time.Duration
	NonStreamTimeout             time.Duration
	UpstreamConnectionMaxAge     time.Duration
	ProtocolTimeouts             map[string]protocolTimeoutConfig
	LogRetentionDays             int
	ModelFuzzyMatch              bool
	CodexMap429To503             bool
	GlobalCooldownDetectionRules *model.CooldownDetectionRules
	MultimodalFallbackModels     map[string]string
	Cooldown                     util.CooldownSettings
	ReasoningAuto                *model.ReasoningAutoConfig ///< 初始动态思考策略。
	PrivacyPolicy                *privacy.Policy            ///< 当前实例独立的脱敏策略与检测缓存。
}

func loadGlobalCooldownDetectionRules(cs *ConfigService) *model.CooldownDetectionRules {
	rules, err := parseGlobalCooldownDetectionRules(cs.GetString(globalCooldownDetectionRulesSettingKey, "{}"))
	if err != nil {
		log.Printf("[WARN] 无效的 %s，已回退为空规则: %v", globalCooldownDetectionRulesSettingKey, err)
		return nil
	}
	return rules
}

// loadMultimodalFallbackModels 读取多模态回退映射。解析失败只 WARN 回退 nil
// （等于未配置），不让一条写坏的管理员配置挡住整个进程启动。
func loadMultimodalFallbackModels(cs *ConfigService) map[string]string {
	mappings, err := parseMultimodalFallbackModels(cs.GetString(modelMultimodalFallbackSettingKey, "{}"))
	if err != nil {
		log.Printf("[WARN] 无效的 %s，已回退为未配置: %v", modelMultimodalFallbackSettingKey, err)
		return nil
	}
	return mappings
}

// loadPositiveInt 读取必须为正数的配置项，非法值回退默认并告警。
// loadHTTPReadTimeout 读取下游请求读取超时。0 表示使用内建默认值，负数非法。
func loadHTTPReadTimeout(cs *ConfigService) time.Duration {
	value := cs.GetDuration(config.HTTPReadTimeoutSettingKey, 0)
	if value < 0 {
		log.Printf("[WARN] 无效的 %s=%v（必须 >= 0），已使用默认值 %v",
			config.HTTPReadTimeoutSettingKey, value, config.DefaultHTTPReadTimeout)
		return config.DefaultHTTPReadTimeout
	}
	if value == 0 {
		return config.DefaultHTTPReadTimeout
	}
	return value
}

func loadPositiveInt(cs *ConfigService, key string, defaultValue int) int {
	value := cs.GetInt(key, defaultValue)
	if value <= 0 {
		log.Printf("[WARN] 无效的 %s=%d（必须 > 0），已使用默认值 %d", key, value, defaultValue)
		return defaultValue
	}
	return value
}

// loadPositiveDurationSeconds 读取必须为正数且可安全转换为 time.Duration 的秒数。
func loadPositiveDurationSeconds(cs *ConfigService, key string, defaultValue int) int {
	value := loadPositiveInt(cs, key, defaultValue)
	if _, valid := settingDurationFromInt64(int64(value), time.Second); !valid {
		log.Printf("[WARN] 无效的 %s=%d（超出可表示的时长），已使用默认值 %d", key, value, defaultValue)
		return defaultValue
	}
	return value
}

// loadCooldownSettings 从系统设置读取冷却时长（秒），非法值回退默认。
func loadCooldownSettings(cs *ConfigService) util.CooldownSettings {
	settings := util.CooldownSettings{
		AuthSec:      loadPositiveDurationSeconds(cs, "cooldown_auth_seconds", config.DefaultCooldownAuthSeconds),
		ServerSec:    loadPositiveDurationSeconds(cs, "cooldown_server_seconds", config.DefaultCooldownServerSeconds),
		TimeoutSec:   loadPositiveDurationSeconds(cs, "cooldown_timeout_seconds", config.DefaultCooldownTimeoutSeconds),
		RateLimitSec: loadPositiveDurationSeconds(cs, "cooldown_rate_limit_seconds", config.DefaultCooldownRateLimitSeconds),
		MaxSec:       loadPositiveDurationSeconds(cs, "cooldown_max_seconds", config.DefaultCooldownMaxSeconds),
		MinSec:       loadPositiveDurationSeconds(cs, "cooldown_min_seconds", config.DefaultCooldownMinSeconds),
	}
	// 上下限倒挂会让指数退避直接被 max 钳死在下限之下，语义不可用，回退默认对。
	if settings.MinSec > settings.MaxSec {
		log.Printf("[WARN] cooldown_min_seconds=%d 大于 cooldown_max_seconds=%d，已回退默认值 %d/%d",
			settings.MinSec, settings.MaxSec, config.DefaultCooldownMinSeconds, config.DefaultCooldownMaxSeconds)
		settings.MinSec = config.DefaultCooldownMinSeconds
		settings.MaxSec = config.DefaultCooldownMaxSeconds
	}
	return settings
}

/**
 * @brief 在读取渠道和建立上游连接池前解析运行时配置。
 * @param cs 已加载系统设置的配置服务。
 * @return 当前实例的启动配置。
 * @note 动态思考或隐私策略无效时终止进程。
 */
func loadServerRuntimeConfig(cs *ConfigService) serverRuntimeConfig {
	maxKeyRetries := cs.GetInt("max_key_retries", config.DefaultMaxKeyRetries)
	if maxKeyRetries < 1 {
		log.Printf("[WARN] 无效的 max_key_retries=%d（必须 >= 1），已使用默认值 %d", maxKeyRetries, config.DefaultMaxKeyRetries)
		maxKeyRetries = config.DefaultMaxKeyRetries
	}

	firstByteTimeout := cs.GetDuration("upstream_first_byte_timeout", 0)
	if firstByteTimeout < 0 {
		log.Printf("[WARN] 无效的 upstream_first_byte_timeout=%v（必须 >= 0），已设为 0（禁用首字节超时，仅流式生效）", firstByteTimeout)
		firstByteTimeout = 0
	}

	streamTimeout := cs.GetDuration("stream_timeout", 0)
	if streamTimeout < 0 {
		log.Printf("[WARN] 无效的 stream_timeout=%v（必须 >= 0，0=禁用），已设为 0", streamTimeout)
		streamTimeout = 0
	}

	streamIdleTimeout := cs.GetDuration("stream_idle_timeout", 0)
	if streamIdleTimeout < 0 {
		log.Printf("[WARN] 无效的 stream_idle_timeout=%v（必须 >= 0，0=禁用），已设为 0", streamIdleTimeout)
		streamIdleTimeout = 0
	}

	nonStreamTimeout := cs.GetDuration("non_stream_timeout", config.DefaultNonStreamTimeout)
	if nonStreamTimeout < 0 {
		log.Printf("[WARN] 无效的 non_stream_timeout=%v（必须 >= 0，0=禁用），已使用默认值 %v", nonStreamTimeout, config.DefaultNonStreamTimeout)
		nonStreamTimeout = config.DefaultNonStreamTimeout
	}

	upstreamConnectionMaxAge := cs.GetDuration("upstream_connection_reuse_limit_seconds", 0)
	if upstreamConnectionMaxAge < 0 {
		log.Printf("[WARN] 无效的 upstream_connection_reuse_limit_seconds=%v（必须 >= 0，0=不限制），已设为 0", upstreamConnectionMaxAge)
		upstreamConnectionMaxAge = 0
	}

	protocolTimeouts := loadProtocolTimeouts(cs)

	logRetentionDays := cs.GetInt("log_retention_days", 7)

	modelFuzzyMatch := cs.GetBool("model_fuzzy_match", false)
	if modelFuzzyMatch {
		log.Print("[INFO] 已启用模型模糊匹配：未命中时进行子串匹配并按版本排序选择最新模型")
	}

	reasoningAuto, err := ParseReasoningAutoConfig(cs.GetString(reasoningAutoSettingKey, "{}"))
	if err != nil {
		log.Fatalf("[FATAL] 无效的 reasoning_auto: %v", err)
	}
	privacyPolicy, err := parsePrivacyPolicy(cs.GetString(privacySettingKey, "{}"))
	if err != nil {
		log.Fatalf("[FATAL] 无效的 privacy_redaction: %v", err)
	}
	return serverRuntimeConfig{
		MaxKeyRetries:                maxKeyRetries,
		MaxConcurrency:               loadPositiveInt(cs, "max_concurrency", config.DefaultMaxConcurrency),
		MaxBodyBytes:                 loadPositiveInt(cs, "max_body_bytes", config.DefaultMaxBodyBytes),
		MaxImageBodyBytes:            loadPositiveInt(cs, "max_image_body_bytes", config.DefaultMaxImageBodyBytes),
		RequestBodyMemoryBudgetBytes: loadPositiveInt(cs, config.RequestBodyMemoryBudgetSettingKey, config.DefaultRequestBodyMemoryBudgetBytes),
		HTTPReadTimeout:              loadHTTPReadTimeout(cs),
		FirstByteTimeout:             firstByteTimeout,
		StreamTimeout:                streamTimeout,
		StreamIdleTimeout:            streamIdleTimeout,
		NonStreamTimeout:             nonStreamTimeout,
		UpstreamConnectionMaxAge:     upstreamConnectionMaxAge,
		ProtocolTimeouts:             protocolTimeouts,
		LogRetentionDays:             logRetentionDays,
		ModelFuzzyMatch:              modelFuzzyMatch,
		CodexMap429To503:             cs.GetBool(config.CodexMap429To503SettingKey, false),
		GlobalCooldownDetectionRules: loadGlobalCooldownDetectionRules(cs),
		MultimodalFallbackModels:     loadMultimodalFallbackModels(cs),
		Cooldown:                     loadCooldownSettings(cs),
		ReasoningAuto:                &reasoningAuto,
		PrivacyPolicy:                privacyPolicy,
	}
}

func loadProtocolTimeouts(cs *ConfigService) map[string]protocolTimeoutConfig {
	supported := protocol.AllProtocols()
	timeouts := make(map[string]protocolTimeoutConfig, len(supported))
	for _, supportedProtocol := range supported {
		name := string(supportedProtocol)
		firstByteTimeout := cs.GetDuration(protocolFirstByteTimeoutSettingKey(name), 0)
		if firstByteTimeout < 0 {
			log.Printf("[WARN] 无效的 %s=%v（必须 >= 0），已设为 0（回退全局首字超时）",
				protocolFirstByteTimeoutSettingKey(name), firstByteTimeout)
			firstByteTimeout = 0
		}

		nonStreamTimeout := cs.GetDuration(protocolNonStreamTimeoutSettingKey(name), 0)
		if nonStreamTimeout < 0 {
			log.Printf("[WARN] 无效的 %s=%v（必须 >= 0），已设为 0（回退全局非流超时）",
				protocolNonStreamTimeoutSettingKey(name), nonStreamTimeout)
			nonStreamTimeout = 0
		}

		streamIdleTimeout := cs.GetDuration(protocolStreamIdleTimeoutSettingKey(name), 0)
		if streamIdleTimeout < 0 {
			log.Printf("[WARN] 无效的 %s=%v（必须 >= 0），已设为 0（回退全局流空闲超时）",
				protocolStreamIdleTimeoutSettingKey(name), streamIdleTimeout)
			streamIdleTimeout = 0
		}

		timeouts[name] = protocolTimeoutConfig{
			FirstByteTimeout:  firstByteTimeout,
			StreamIdleTimeout: streamIdleTimeout,
			NonStreamTimeout:  nonStreamTimeout,
		}
	}
	return timeouts
}

// migratedEnvSettings 已迁移到系统设置的旧环境变量 → 新配置项。
// 保留告警而非静默忽略：老部署仍在 .env 里设着这些值，不提示会让人以为限额还生效。
var migratedEnvSettings = map[string]string{
	"CCLOAD_MAX_CONCURRENCY":         "max_concurrency",
	"CCLOAD_MAX_BODY_BYTES":          "max_body_bytes / max_image_body_bytes",
	"CCLOAD_COOLDOWN_AUTH_SEC":       "cooldown_auth_seconds",
	"CCLOAD_COOLDOWN_SERVER_SEC":     "cooldown_server_seconds",
	"CCLOAD_COOLDOWN_TIMEOUT_SEC":    "cooldown_timeout_seconds",
	"CCLOAD_COOLDOWN_RATE_LIMIT_SEC": "cooldown_rate_limit_seconds",
	"CCLOAD_COOLDOWN_MAX_SEC":        "cooldown_max_seconds",
	"CCLOAD_COOLDOWN_MIN_SEC":        "cooldown_min_seconds",
}

func warnMigratedEnvSettings() {
	keys := make([]string, 0, len(migratedEnvSettings))
	for key := range migratedEnvSettings {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if os.Getenv(key) != "" {
			log.Printf("[WARN] 环境变量 %s 已废弃且不再生效，请改用系统设置项 %s", key, migratedEnvSettings[key])
		}
	}
}

func protocolFirstByteTimeoutSettingKey(upstreamProtocol string) string {
	return util.NormalizeProtocol(upstreamProtocol) + "_first_byte_timeout"
}

func protocolNonStreamTimeoutSettingKey(upstreamProtocol string) string {
	return util.NormalizeProtocol(upstreamProtocol) + "_non_stream_timeout"
}

func protocolStreamIdleTimeoutSettingKey(upstreamProtocol string) string {
	return util.NormalizeProtocol(upstreamProtocol) + "_stream_idle_timeout"
}

// loadHealthScoreConfig 从 ConfigService 加载健康度配置，无效值兜底为默认值
func loadHealthScoreConfig(cs *ConfigService) model.HealthScoreConfig {
	defaultHealthCfg := model.DefaultHealthScoreConfig()
	successRatePenaltyWeight := cs.GetInt("success_rate_penalty_weight", defaultHealthCfg.SuccessRatePenaltyWeight)
	if successRatePenaltyWeight < 0 {
		log.Printf("[WARN] 无效的 success_rate_penalty_weight=%d（必须 >= 0），已使用默认值 %d", successRatePenaltyWeight, defaultHealthCfg.SuccessRatePenaltyWeight)
		successRatePenaltyWeight = defaultHealthCfg.SuccessRatePenaltyWeight
	}
	windowMinutes := cs.GetInt("health_score_window_minutes", defaultHealthCfg.WindowMinutes)
	if _, valid := settingDurationFromInt64(int64(windowMinutes), time.Minute); windowMinutes < 1 || !valid {
		log.Printf("[WARN] 无效的 health_score_window_minutes=%d（必须 >= 1），已使用默认值 %d", windowMinutes, defaultHealthCfg.WindowMinutes)
		windowMinutes = defaultHealthCfg.WindowMinutes
	}
	updateInterval := cs.GetInt("health_score_update_interval", defaultHealthCfg.UpdateIntervalSeconds)
	if _, valid := settingDurationFromInt64(int64(updateInterval), time.Second); updateInterval < 1 || !valid {
		log.Printf("[WARN] 无效的 health_score_update_interval=%d（必须 >= 1），已使用默认值 %d", updateInterval, defaultHealthCfg.UpdateIntervalSeconds)
		updateInterval = defaultHealthCfg.UpdateIntervalSeconds
	}
	minConfidentSample := cs.GetInt("health_min_confident_sample", defaultHealthCfg.MinConfidentSample)
	if minConfidentSample < 1 {
		log.Printf("[WARN] 无效的 health_min_confident_sample=%d（必须 >= 1），已使用默认值 %d", minConfidentSample, defaultHealthCfg.MinConfidentSample)
		minConfidentSample = defaultHealthCfg.MinConfidentSample
	}
	ttfbPenaltyWeight := cs.GetFloat("ttfb_penalty_weight", defaultHealthCfg.TTFBPenaltyWeight)
	if ttfbPenaltyWeight < 0 {
		log.Printf("[WARN] 无效的 ttfb_penalty_weight=%v（必须 >= 0），已使用默认值 %v", ttfbPenaltyWeight, defaultHealthCfg.TTFBPenaltyWeight)
		ttfbPenaltyWeight = defaultHealthCfg.TTFBPenaltyWeight
	}
	ttfbMaxSlowRatio := cs.GetFloat("ttfb_max_slow_ratio", defaultHealthCfg.TTFBMaxSlowRatio)
	if ttfbMaxSlowRatio < 0 {
		log.Printf("[WARN] 无效的 ttfb_max_slow_ratio=%v（必须 >= 0），已使用默认值 %v", ttfbMaxSlowRatio, defaultHealthCfg.TTFBMaxSlowRatio)
		ttfbMaxSlowRatio = defaultHealthCfg.TTFBMaxSlowRatio
	}
	ttfbMinConfidentSample := cs.GetInt("ttfb_min_confident_sample", defaultHealthCfg.TTFBMinConfidentSample)
	if ttfbMinConfidentSample < 1 {
		log.Printf("[WARN] 无效的 ttfb_min_confident_sample=%d（必须 >= 1），已使用默认值 %d", ttfbMinConfidentSample, defaultHealthCfg.TTFBMinConfidentSample)
		ttfbMinConfidentSample = defaultHealthCfg.TTFBMinConfidentSample
	}
	return model.HealthScoreConfig{
		Enabled:                  cs.GetBool("enable_health_score", defaultHealthCfg.Enabled),
		SuccessRatePenaltyWeight: successRatePenaltyWeight,
		WindowMinutes:            windowMinutes,
		UpdateIntervalSeconds:    updateInterval,
		MinConfidentSample:       minConfidentSample,
		EnableTTFBScore:          cs.GetBool("enable_ttfb_score", defaultHealthCfg.EnableTTFBScore),
		TTFBPenaltyWeight:        ttfbPenaltyWeight,
		TTFBMaxSlowRatio:         ttfbMaxSlowRatio,
		TTFBMinConfidentSample:   ttfbMinConfidentSample,
	}
}

// bootstrapCostAndURLStats 启动时从数据库恢复当日渠道成本与多URL运行状态。
// 失败仅记录 WARN（不影响启动），保留两段独立 10s 超时 context（defer cancel 无条件调用）。
func bootstrapCostAndURLStats(store storage.Store, costCache *CostCache, urlSelector *URLSelector) {
	costLoadCtx, costCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer costCancel()
	todayCosts, err := store.GetTodayChannelCosts(costLoadCtx, costCache.DayStart())
	if err != nil {
		log.Printf("[WARN] 加载今日渠道成本失败: %v（成本限额功能可能不准确）", err)
	} else {
		costCache.Load(todayCosts)
		log.Printf("[INFO] 已加载今日渠道成本缓存（%d个渠道有消耗）", len(todayCosts))
	}

	urlStatsLoadCtx, urlStatsCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer urlStatsCancel()
	todayURLStats, err := store.GetTodayChannelURLStats(urlStatsLoadCtx, costCache.DayStart())
	if err != nil {
		log.Printf("[WARN] 加载今日 URL 运行状态失败: %v（多URL状态展示可能为空）", err)
	} else {
		urlSelector.LoadPersistedStats(todayURLStats)
		if len(todayURLStats) > 0 {
			log.Printf("[INFO] 已从日志恢复今日 URL 运行状态（%d条URL）", len(todayURLStats))
		}
	}

	disabledLoadCtx, disabledCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer disabledCancel()
	disabledURLs, err := store.LoadDisabledURLs(disabledLoadCtx)
	if err != nil {
		log.Printf("[WARN] 加载手动禁用URL状态失败: %v（重启后禁用状态可能丢失）", err)
	} else {
		urlSelector.LoadDisabled(disabledURLs)
		count := 0
		for _, urls := range disabledURLs {
			count += len(urls)
		}
		if count > 0 {
			log.Printf("[INFO] 已恢复手动禁用URL状态（%d条）", count)
		}
	}
}

/**
 * @brief 启动代理请求依赖的日志、统计和额度持久化任务。
 * @note 认证和渠道初始化完成后调用一次，由 Shutdown 通知退出并等待写入完成。
 */
func (s *Server) startProxyWorkers() {
	s.logService.StartWorkers()
	s.healthCache.Start()

	// 启动Token统计Worker（有界队列：性能可控，Shutdown可等待）
	s.wg.Add(1)
	go s.tokenStatsWorker()

	// Codex SSE 额度是旁路元数据，异步落库不得阻塞流式响应。
	s.wg.Add(1)
	go s.codexPassiveUsageWorker()

	// Anthropic 额度响应头同理：CAS 退避与成本对账不得计入客户端 TTFB。
	s.wg.Add(1)
	go s.anthropicPassiveUsageWorker()

	ctx, cancel := context.WithTimeout(context.Background(), trafficStoreTimeout)
	defer cancel()
	if _, err := s.store.EnsureTrafficCollectionStart(ctx, time.Now()); err != nil {
		log.Printf("[WARN] 登记流量采集起点失败: %v", err)
	}
	s.wg.Add(1)
	go s.trafficFlushLoop()
}

/**
 * @brief 启动定时维护与签到任务。
 * @param channels 启动时已加载的只读渠道快照，供两个签到循环首次补偿。
 * @note 仅在服务初始化完成后调用一次；Shutdown 通过服务上下文与关闭信号终止任务，并等待全部任务退出。
 * @details Loomy 签到使用独立循环，慢批次不会占用管理账户和 CodeBuddy 的调度循环。
 */
func (s *Server) startBackgroundWorkers(channels []*model.Config) {
	// 启动后台清理协程（Token 认证）
	s.wg.Add(1)
	go s.tokenCleanupLoop() // 定期清理过期Token

	// [FIX] P1: 启动后台状态清理协程（防止内存泄漏）
	s.wg.Add(1)
	go s.stateCleanupLoop()

	s.wg.Add(1)
	go s.disabledURLReloadLoop()

	s.wg.Add(1)
	go s.responsesExecutionSessionCleanupLoop()
	s.wg.Add(1)
	go s.managementCheckinLoop(channels)
	s.wg.Add(1)
	go s.loomyCheckinLoop(channels)
}

func (s *Server) disabledURLReloadLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.shutdownCh:
			return
		case <-ticker.C:
			s.disabledURLSyncMu.Lock()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			disabled, err := s.store.LoadDisabledURLs(ctx)
			cancel()
			if err != nil {
				s.disabledURLSyncMu.Unlock()
				log.Printf("[WARN] 刷新手动禁用URL状态失败: %v", err)
				continue
			}
			s.urlSelector.LoadDisabled(disabled)
			s.disabledURLSyncMu.Unlock()
		}
	}
}

// ================== 缓存辅助函数 ==================

func (s *Server) getChannelCache() *storage.ChannelCache {
	return s.channelCache
}

/**
 * @brief 经渠道缓存读取，未装配缓存时直接读存储
 * @tparam T 读取结果类型
 * @param s 服务实例
 * @param readCache 缓存读取；缓存内部已在刷新失败时降级查库
 * @param readStore 未装配缓存时的存储读取
 * @return 读取结果
 * @return 缓存或存储的读取错误，不再重复查库
 */
func readThroughChannelCache[T any](
	s *Server,
	readCache func(*storage.ChannelCache) (T, error),
	readStore func() (T, error),
) (T, error) {
	if cache := s.getChannelCache(); cache != nil {
		return readCache(cache)
	}
	return readStore()
}

// getHostOverrides 延迟解析域名→IP覆盖表（CCLOAD_HOST_OVERRIDES）。
// 必须延迟到首次调用时求值：包级变量初始化早于 main() 中的 godotenv.Load()，
// 此时 .env 尚未加载，os.Getenv 读到空值。sync.OnceValue 保证只解析一次且并发安全。
var getHostOverrides = sync.OnceValue(func() map[string]string {
	overrides, err := parseHostOverrides(os.Getenv("CCLOAD_HOST_OVERRIDES"))
	if err != nil {
		log.Fatalf("[FATAL] CCLOAD_HOST_OVERRIDES 配置错误: %v", err)
	}
	return overrides
})

// buildHTTPTransport 构建统一连接池策略的 HTTP Transport。
func buildHTTPTransport(skipTLSVerify bool, channelCount int) *http.Transport {
	overrides := getHostOverrides()
	if channelCount < 1 {
		channelCount = 1
	}
	maxIdleConns := config.HTTPMaxIdleConnsLimit
	if channelCount <= config.HTTPMaxIdleConnsLimit/config.HTTPIdleConnsPerChannel {
		maxIdleConns = channelCount * config.HTTPIdleConnsPerChannel
	}
	dialer := &net.Dialer{
		Timeout:   config.HTTPDialTimeout,
		KeepAlive: config.HTTPKeepAliveInterval,
		Control: func(_, _ string, c syscall.RawConn) error {
			return c.Control(func(fd uintptr) {
				_ = setTCPNoDelay(fd)
			})
		},
	}

	// DNS覆盖：在拨号层替换域名为指定IP，保留TLS SNI/证书/Host头不受影响。
	// 走代理（HTTP/SOCKS5）时 DNS 在代理端解析，此包装不影响。
	dialCtx := wrapDialerWithHostOverrides(dialer.DialContext, overrides)

	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment, // 支持 HTTPS_PROXY/HTTP_PROXY/NO_PROXY
		MaxIdleConns:        maxIdleConns,
		MaxIdleConnsPerHost: config.HTTPMaxIdleConnsPerHost,
		IdleConnTimeout:     90 * time.Second, // 空闲连接90秒后关闭，避免僵尸连接
		MaxConnsPerHost:     config.HTTPMaxConnsPerHost,
		DialContext:         dialCtx,
		TLSHandshakeTimeout: config.HTTPTLSHandshakeTimeout,
		DisableCompression:  false,
		DisableKeepAlives:   false,
		ForceAttemptHTTP2:   true, // 启用标准库 HTTP/2（HTTPS 自动协商）
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: config.HTTP2SendPingTimeout,
			PingTimeout:     config.HTTP2PingTimeout,
		},
		TLSClientConfig: &tls.Config{
			ClientSessionCache: tls.NewLRUClientSessionCache(config.TLSSessionCacheSize),
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: skipTLSVerify, //nolint:gosec // G402: 由环境变量CCLOAD_SKIP_TLS_VERIFY控制，用于开发测试
		},
	}

	return transport // HTTP/2 已通过 ForceAttemptHTTP2 启用
}

const credentialHTTPClientCacheCapacity = 8192

var errCredentialHTTPClientCacheClosed = errors.New("credential HTTP client cache is closed")

type credentialCacheClosedTransport struct{}

func (credentialCacheClosedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, errCredentialHTTPClientCacheClosed
}

var closedCredentialHTTPClient = &http.Client{Transport: credentialCacheClosedTransport{}}

// credentialHTTPClientCache is a bounded LRU of OAuth and shared proxy clients. A client
// owns a transport and therefore a physical connection pool; evicting it must
// close idle connections or credential/proxy churn would retain sockets forever.
type credentialHTTPClientCache struct {
	mu       sync.Mutex
	capacity int
	entries  map[upstreamHTTPClientCacheKey]*list.Element
	order    *list.List
	closed   bool
}

type credentialHTTPClientCacheEntry struct {
	key    upstreamHTTPClientCacheKey
	client *http.Client
}

func newCredentialHTTPClientCache(capacity int) *credentialHTTPClientCache {
	if capacity < 1 {
		capacity = 1
	}
	return &credentialHTTPClientCache{
		capacity: capacity,
		entries:  make(map[upstreamHTTPClientCacheKey]*list.Element),
		order:    list.New(),
	}
}

func (c *credentialHTTPClientCache) getOrCreate(
	key upstreamHTTPClientCacheKey,
	create func() (*http.Client, error),
) (*http.Client, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errCredentialHTTPClientCacheClosed
	}
	if element := c.entries[key]; element != nil {
		c.order.MoveToFront(element)
		client := element.Value.(credentialHTTPClientCacheEntry).client
		c.mu.Unlock()
		return client, nil
	}
	c.mu.Unlock()

	client, err := create()
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		closeUpstreamHTTPClient(client)
		return nil, errCredentialHTTPClientCacheClosed
	}
	// Another goroutine may have populated the same key while the transport
	// was being built. Keep one client and immediately discard the duplicate.
	if element := c.entries[key]; element != nil {
		c.order.MoveToFront(element)
		actual := element.Value.(credentialHTTPClientCacheEntry).client
		c.mu.Unlock()
		closeUpstreamHTTPClient(client)
		return actual, nil
	}
	element := c.order.PushFront(credentialHTTPClientCacheEntry{key: key, client: client})
	c.entries[key] = element
	var evicted *http.Client
	if c.order.Len() > c.capacity {
		oldest := c.order.Back()
		if oldest != nil {
			entry := oldest.Value.(credentialHTTPClientCacheEntry)
			delete(c.entries, entry.key)
			c.order.Remove(oldest)
			evicted = entry.client
		}
	}
	c.mu.Unlock()
	if evicted != nil {
		closeUpstreamHTTPClient(evicted)
	}
	return client, nil
}

func (c *credentialHTTPClientCache) closeAll() {
	c.mu.Lock()
	c.closed = true
	clients := make([]*http.Client, 0, len(c.entries))
	for _, element := range c.entries {
		clients = append(clients, element.Value.(credentialHTTPClientCacheEntry).client)
	}
	c.entries = nil
	c.order.Init()
	c.mu.Unlock()
	for _, client := range clients {
		closeUpstreamHTTPClient(client)
	}
}

/**
 * @brief 按代理、传输契约和凭证作用域隔离上游连接池。
 */
type upstreamHTTPClientCacheKey struct {
	proxyURL        string ///< 请求使用的出站代理，空字符串表示直连配置。
	antigravity     bool   ///< 使用 Antigravity 专用传输契约。
	credentialScope string ///< 共享连接池的账号标识，无账号隔离时为空。
}

// antigravityCredentialPoolScope deliberately uses the refresh token rather
// than the access token. Access tokens rotate; the refresh token identifies the
// OAuth identity whose HTTP/1.1 connection pool must remain isolated.
func antigravityCredentialPoolScope(cfg *model.Config) string {
	if cfg == nil || !cfg.UsesAntigravityOAuth() {
		return ""
	}
	if credential, err := antigravityauth.ParseCredential([]byte(cfg.OAuthCredential)); err == nil && credential.RefreshToken != "" {
		digest := sha256.Sum256([]byte(credential.RefreshToken))
		return "refresh:" + hex.EncodeToString(digest[:])
	}
	// Incomplete credentials cannot provide a stable account identity. Include
	// their payload so replacing the account on the same channel splits the pool.
	digest := sha256.Sum256([]byte(cfg.OAuthCredential))
	return fmt.Sprintf("antigravity:channel:%d:credential:%x", cfg.ID, digest)
}

/**
 * @brief 隔离不同渠道与账号的 Claude Code 连接池，已知账号轮换令牌时保留连接。
 * @param cfg 当前渠道及其出站凭证。
 * @return 渠道和账号作用域；非 Anthropic OAuth 或空配置返回空字符串。
 */
func anthropicCredentialPoolScope(cfg *model.Config) string {
	if cfg == nil || !cfg.UsesAnthropicOAuth() {
		return ""
	}
	return fmt.Sprintf("anthropic:channel:%d:%x", cfg.ID, anthropicCredentialDigest(cfg.OAuthCredential))
}

/**
 * @brief 生成 Anthropic 凭证身份摘要，供连接池隔离使用。
 * @param raw 本次实际使用的序列化 OAuth 凭证。
 * @return 优先按账号 UUID、邮箱计算的摘要；缺少账号资料时依据认证材料。
 */
func anthropicCredentialDigest(raw string) [32]byte {
	identity := strings.TrimSpace(raw)
	credential, err := anthropicauth.ParseCredential([]byte(identity))
	if err == nil {
		switch account := anthropicAccountIdentity(credential); {
		case account != "":
			identity = account
		case credential.RefreshToken != "":
			identity = "refresh:" + credential.RefreshToken
		case credential.AccessToken != "":
			identity = "access:" + credential.AccessToken
		}
	}
	return sha256.Sum256([]byte(identity))
}

/**
 * @brief 解析 Anthropic OAuth 凭证中的已知账号身份。
 * @param credential 已验证并归一的凭证。
 * @return 账号 UUID 或邮箱的标识；无资料时为空。
 */
func anthropicAccountIdentity(credential *anthropicauth.Credential) string {
	switch {
	case credential.AccountUUID != "":
		return "uuid:" + credential.AccountUUID
	case credential.EmailAddress != "":
		return "email:" + strings.ToLower(credential.EmailAddress)
	}
	return ""
}

/**
 * @brief 按渠道与账号身份隔离 OAuth 连接池，避免重新授权后跨账号复用。
 * @param cfg 本次操作使用的渠道配置及私有凭证快照。
 * @return 返回不含明文认证材料的哈希作用域；nil 或非 OAuth 配置返回空字符串。
 * @details 优先使用稳定账号标识，避免访问令牌轮换造成不必要的连接池切换。
 */
func otherOAuthCredentialPoolScope(cfg *model.Config) string {
	if cfg == nil || !cfg.UsesOAuth() {
		return ""
	}
	var credential struct {
		AccountID     string `json:"account_id"`
		ChatGPTUserID string `json:"chatgpt_user_id"`
		Email         string `json:"email"`
		Subject       string `json:"sub"`
		TeamID        string `json:"team_id"`
		UserID        string `json:"user_id"`
		Region        string `json:"region"`
		MachineID     string `json:"machine_id"`
		UID           string `json:"uid"`
		EnterpriseID  string `json:"enterprise_id"`
		Domain        string `json:"domain"`
		BaseURL       string `json:"base_url"`
		APIKey        string `json:"api_key"`
		RefreshToken  string `json:"refresh_token"`
		AccessToken   string `json:"access_token"`
	}
	identity := "raw:" + cfg.OAuthCredential
	if json.Unmarshal([]byte(cfg.OAuthCredential), &credential) == nil {
		first := func(options ...[2]string) string {
			for _, option := range options {
				if value := strings.TrimSpace(option[1]); value != "" {
					return option[0] + ":" + value
				}
			}
			return ""
		}
		switch cfg.GetAuthType() {
		case model.AuthTypeCodexOAuth:
			if credential.ChatGPTUserID != "" || credential.Email != "" {
				identity = fmt.Sprintf("account:%q:user:%q:email:%q", credential.AccountID,
					credential.ChatGPTUserID, strings.ToLower(credential.Email))
			} else if credential.AccountID != "" {
				// An account ID alone may identify a workspace shared by users.
				// Keep the credential as a discriminator until user identity is known.
				identity = fmt.Sprintf("account:%q:%s", credential.AccountID, first(
					[2]string{"refresh", credential.RefreshToken},
					[2]string{"access", credential.AccessToken},
				))
			} else if value := first(
				[2]string{"email", strings.ToLower(credential.Email)},
				[2]string{"refresh", credential.RefreshToken},
				[2]string{"access", credential.AccessToken},
			); value != "" {
				identity = value
			}
		case model.AuthTypeXAIOAuth:
			if value := first(
				[2]string{"subject", credential.Subject},
				[2]string{"email", strings.ToLower(credential.Email)},
				[2]string{"refresh", credential.RefreshToken},
			); value != "" {
				identity = fmt.Sprintf("%s:team:%q", value, credential.TeamID)
			}
		case model.AuthTypeZAIOAuth, model.AuthTypeCursorOAuth:
			if value := first(
				[2]string{"user", credential.UserID},
				[2]string{"email", strings.ToLower(credential.Email)},
				[2]string{"api-key", credential.APIKey},
				[2]string{"refresh", credential.RefreshToken},
			); value != "" {
				identity = value
			}
		case model.AuthTypeAccioOAuth:
			if credential.UserID != "" {
				identity = fmt.Sprintf("region:%q:user:%q", credential.Region, credential.UserID)
			}
		case model.AuthTypeQoderOAuth:
			if credential.UserID != "" {
				identity = fmt.Sprintf("region:%q:user:%q:machine:%q", credential.Region, credential.UserID, credential.MachineID)
			}
		case model.AuthTypeCodeBuddyOAuth:
			if credential.UID != "" {
				identity = fmt.Sprintf("uid:%q:enterprise:%q:domain:%q:base:%q",
					credential.UID, credential.EnterpriseID, credential.Domain, credential.BaseURL)
			} else if credential.RefreshToken != "" {
				identity = "refresh:" + credential.RefreshToken
			}
		case model.AuthTypeLoomySession:
			if credential.UserID != "" {
				identity = "user:" + credential.UserID
			}
		}
	}
	digest := sha256.Sum256([]byte(identity))
	return fmt.Sprintf("oauth:%s:channel:%d:%x", cfg.GetAuthType(), cfg.ID, digest)
}

/**
 * @brief 按渠道代理与 OAuth 账号作用域获取可复用的 HTTP 客户端。
 * @param cfg 渠道配置，为 nil 时使用共享客户端。
 * @return 渠道可用的客户端；代理配置无效时使用对应的默认客户端。
 */
func (s *Server) getClientForChannel(cfg *model.Config) *http.Client {
	if cfg == nil {
		return s.client
	}
	defaultClient := s.client
	clientFactory := newUpstreamHTTPClient
	antigravity := cfg.UsesAntigravityOAuth()
	credentialScope := ""
	if antigravity {
		defaultClient = s.antigravityClient
		clientFactory = newAntigravityHTTPClient
		credentialScope = antigravityCredentialPoolScope(cfg)
	} else if cfg.UsesAnthropicOAuth() {
		credentialScope = anthropicCredentialPoolScope(cfg)
	} else if cfg.UsesOAuth() {
		credentialScope = otherOAuthCredentialPoolScope(cfg)
	}
	if credentialScope != "" {
		// Tests and embedders may inject a semantic RoundTripper. It already is
		// the transport boundary; replacing it with a network transport would
		// silently bypass the injected behavior.
		if defaultClient != nil {
			transport := defaultClient.Transport
			if metered, ok := transport.(interface{ Unwrap() http.RoundTripper }); ok {
				transport = metered.Unwrap()
			}
			switch transport.(type) {
			case *http.Transport, *codexUTLSRoundTripper, *upstreamConnectionAgeTransport:
			default:
				return defaultClient
			}
		}
		proxyURL := strings.TrimSpace(cfg.ProxyURL)
		key := upstreamHTTPClientCacheKey{
			proxyURL:        proxyURL,
			antigravity:     antigravity,
			credentialScope: credentialScope,
		}
		// Codex OAuth 的 Cloudflare Cookie 跟随账号与出口代理：换代理即换出口 IP，
		// 旧 Cookie 随旧连接池一起淘汰。WebSocket 握手经 codexWebsocketDialer 共用同一 jar。
		// 官方 reqwest 未编入任何解压 feature，不发 Accept-Encoding；Go 默认会补 gzip，
		// 这里关掉，uTLS 的 H2/H1 与代际轮换都从该 Transport 继承。
		newCredentialClient := func(transport *http.Transport) *http.Client {
			codexOAuth := cfg.UsesCodexOAuth()
			if codexOAuth {
				transport.DisableCompression = true
			}
			client := clientFactory(transport, s.upstreamConnectionMaxAge)
			if codexOAuth {
				client.Jar = newCodexCloudflareCookieJar()
			}
			return client
		}
		cache := s.credentialTransports
		client, err := cache.getOrCreate(key, func() (*http.Client, error) {
			var transport *http.Transport
			var err error
			if proxyURL == "" {
				transport = buildHTTPTransport(s.skipTLSVerify, s.upstreamChannelCount)
			} else {
				transport, err = buildChannelProxyTransport(proxyURL, s.skipTLSVerify, s.upstreamChannelCount)
			}
			if err != nil {
				return nil, err
			}
			return newCredentialClient(transport), nil
		})
		if err == nil {
			return client
		}
		if errors.Is(err, errCredentialHTTPClientCacheClosed) {
			return closedCredentialHTTPClient
		}
		log.Printf("[WARN] 渠道 %d 代理 %q 无效，回退凭证隔离的直连池: %v", cfg.ID, channelProxyURLForLog(cfg.ProxyURL), err)
		fallbackKey := key
		fallbackKey.proxyURL = ""
		fallback, fallbackErr := cache.getOrCreate(fallbackKey, func() (*http.Client, error) {
			return newCredentialClient(buildHTTPTransport(s.skipTLSVerify, s.upstreamChannelCount)), nil
		})
		if fallbackErr == nil {
			return fallback
		}
		return closedCredentialHTTPClient
	}
	if cfg.ProxyURL == "" {
		return defaultClient
	}
	client, err := s.proxyHTTPClient(cfg.ProxyURL, antigravity)
	if err != nil {
		if errors.Is(err, errCredentialHTTPClientCacheClosed) {
			return closedCredentialHTTPClient
		}
		log.Printf("[WARN] 渠道 %d 代理 %q 无效，回退全局: %v", cfg.ID, channelProxyURLForLog(cfg.ProxyURL), err)
		return defaultClient
	}
	return client
}

/**
 * @brief 获取使用指定出站代理及传输契约的共享客户端。
 * @param proxyURL 发出请求的代理 URL。
 * @param antigravity 是否采用 Antigravity 的传输契约。
 * @return 可用客户端，出错时为 nil。
 * @return 代理配置无效或客户端池关闭时返回错误。
 */
func (s *Server) proxyHTTPClient(proxyURL string, antigravity bool) (*http.Client, error) {
	cacheKey := upstreamHTTPClientCacheKey{
		proxyURL:    proxyURL,
		antigravity: antigravity,
	}
	return s.credentialTransports.getOrCreate(cacheKey, func() (*http.Client, error) {
		t, err := buildChannelProxyTransport(proxyURL, s.skipTLSVerify, s.upstreamChannelCount)
		if err != nil {
			return nil, err
		}
		clientFactory := newUpstreamHTTPClient
		if antigravity {
			clientFactory = newAntigravityHTTPClient
		}
		log.Printf("[INFO] 使用独立代理: %s", channelProxyURLForLog(proxyURL))
		return clientFactory(t, s.upstreamConnectionMaxAge), nil
	})
}

/**
 * @brief 为渠道建立使用显式 HTTP、HTTPS 或 SOCKS5 代理的连接池。
 * @param rawProxyURL 已配置的代理连接地址及可选凭据。
 * @param skipTLSVerify 是否按网关配置跳过 TLS 验证。
 * @param channelCount 网关渠道数，用于计算连接池上限。
 * @return 应用代理后的 Transport，配置错误时为 nil。
 * @return URL 解析或代理拨号器初始化出错时的诊断。
 */
func buildChannelProxyTransport(rawProxyURL string, skipTLSVerify bool, channelCount int) (*http.Transport, error) {
	u, err := parseChannelProxyURL(rawProxyURL)
	if err != nil {
		return nil, err
	}

	base := buildHTTPTransport(skipTLSVerify, channelCount)

	switch u.Scheme {
	case "http", "https":
		base.Proxy = http.ProxyURL(u)
	case "socks5", "socks5h":
		dialer, err := newSOCKS5Dialer(u)
		if err != nil {
			return nil, err
		}
		base.Proxy = nil
		base.DialContext = dialer
		base.ForceAttemptHTTP2 = false // SOCKS5 自定义 Dialer 与 HTTP/2 TLS 协商不兼容
	}

	return base, nil
}

/**
 * @brief 获取渠道配置，优先走渠道缓存
 * @param ctx 请求上下文
 * @param channelID 渠道 ID
 * @return 渠道配置
 * @return 渠道不存在或读取失败时的存储错误
 */
func (s *Server) GetConfig(ctx context.Context, channelID int64) (*model.Config, error) {
	if cache := s.getChannelCache(); cache != nil {
		return cache.GetConfig(ctx, channelID)
	}
	return s.store.GetConfig(ctx, channelID)
}

// GetEnabledChannelsByModel 根据模型名称获取所有启用的渠道配置
func (s *Server) GetEnabledChannelsByModel(ctx context.Context, modelName string) ([]*model.Config, error) {
	return readThroughChannelCache(
		s,
		func(cache *storage.ChannelCache) ([]*model.Config, error) {
			return cache.GetEnabledChannelsByModel(ctx, modelName)
		},
		func() ([]*model.Config, error) {
			return s.store.GetEnabledChannelsByModel(ctx, modelName)
		},
	)
}

// getEnabledChannelsSnapshotByModel 返回路由热路径使用的只读渠道快照。
// Config 指针由 ChannelCache 持有，调用方只能过滤或重排外层 slice，不能修改 Config。
func (s *Server) getEnabledChannelsSnapshotByModel(ctx context.Context, modelName string) ([]*model.Config, error) {
	return readThroughChannelCache(
		s,
		func(cache *storage.ChannelCache) ([]*model.Config, error) {
			return cache.GetEnabledChannelsSnapshotByModel(ctx, modelName)
		},
		func() ([]*model.Config, error) {
			return s.store.GetEnabledChannelsByModel(ctx, modelName)
		},
	)
}

func (s *Server) getAPIKeysSnapshot(ctx context.Context, channelID int64) ([]*model.APIKey, error) {
	return readThroughChannelCache(
		s,
		func(cache *storage.ChannelCache) ([]*model.APIKey, error) {
			return cache.GetAPIKeysSnapshot(ctx, channelID)
		},
		func() ([]*model.APIKey, error) {
			return s.store.GetAPIKeys(ctx, channelID)
		},
	)
}

func (s *Server) getAPIKeys(ctx context.Context, channelID int64) ([]*model.APIKey, error) {
	return readThroughChannelCache(
		s,
		func(cache *storage.ChannelCache) ([]*model.APIKey, error) {
			return cache.GetAPIKeys(ctx, channelID)
		},
		func() ([]*model.APIKey, error) {
			return s.store.GetAPIKeys(ctx, channelID)
		},
	)
}

func (s *Server) getAllChannelCooldowns(ctx context.Context) (map[int64]time.Time, error) {
	return readThroughChannelCache(
		s,
		func(cache *storage.ChannelCache) (map[int64]time.Time, error) {
			return cache.GetAllChannelCooldowns(ctx)
		},
		func() (map[int64]time.Time, error) {
			return s.store.GetAllChannelCooldowns(ctx)
		},
	)
}

func (s *Server) getAllKeyCooldowns(ctx context.Context) (map[int64]map[int]time.Time, error) {
	return readThroughChannelCache(
		s,
		func(cache *storage.ChannelCache) (map[int64]map[int]time.Time, error) {
			return cache.GetAllKeyCooldowns(ctx)
		},
		func() (map[int64]map[int]time.Time, error) {
			return s.store.GetAllKeyCooldowns(ctx)
		},
	)
}

func (s *Server) getAllModelCooldowns(ctx context.Context) (map[int64]map[string]time.Time, error) {
	return readThroughChannelCache(
		s,
		func(cache *storage.ChannelCache) (map[int64]map[string]time.Time, error) {
			return cache.GetAllModelCooldowns(ctx)
		},
		func() (map[int64]map[string]time.Time, error) {
			return s.store.GetAllModelCooldowns(ctx)
		},
	)
}

// InvalidateChannelListCache 使渠道列表缓存失效
// 在渠道CRUD操作后调用，确保缓存一致性。
// 不清协议能力学习结果：OAuth 刷新、额度元数据等运行时写库也走这里，全局清空会让
// 所有渠道反复重新探测；URL/协议相关配置变更须用 protocolCapabilities.clearChannels
// 只清受影响渠道。
// 也不重置渠道轮询：轮询组按渠道 ID 集合区分、权重每次选路重算，配置变更自然生效；
// 而高频运行时写库若清零状态，同档渠道会反复从零起步并偏向最小 ID。
func (s *Server) InvalidateChannelListCache() {
	if cache := s.getChannelCache(); cache != nil {
		cache.InvalidateCache()
	}
}

// InvalidateAPIKeysCache 使指定渠道的 API Keys 缓存失效
// 在渠道Key更新后调用，确保缓存一致性
func (s *Server) InvalidateAPIKeysCache(channelID int64) {
	if cache := s.getChannelCache(); cache != nil {
		cache.InvalidateAPIKeysCache(channelID)
	}
}

// InvalidateAllAPIKeysCache 使所有 API Keys 缓存失效
// 在批量导入操作后调用，确保缓存一致性
func (s *Server) InvalidateAllAPIKeysCache() {
	if cache := s.getChannelCache(); cache != nil {
		cache.InvalidateAllAPIKeysCache()
	}
}

func (s *Server) invalidateCooldownCache() {
	if cache := s.getChannelCache(); cache != nil {
		cache.InvalidateCooldownCache()
	}
}

// invalidateChannelRelatedCache 失效渠道相关的冷却/Key缓存
// 注意：此函数仅失效冷却和Key缓存，不重置轮询状态
// 在冷却状态变更后调用（成功请求清除冷却、错误重试等场景）
func (s *Server) invalidateChannelRelatedCache(channelID int64) {
	// 仅失效冷却缓存，不调用 InvalidateChannelListCache
	// 因为渠道列表本身未变更，只是冷却状态变更
	s.InvalidateAPIKeysCache(channelID)
	s.invalidateCooldownCache()
}

// GetReadTimeout 返回 HTTP ReadTimeout：读取请求头与请求体的整段上限。
// 它决定慢速上传何时被传输层切断，与请求体大小上限是两件事。
func (s *Server) GetReadTimeout() time.Duration {
	if s.httpReadTimeout <= 0 {
		return config.DefaultHTTPReadTimeout
	}
	return s.httpReadTimeout
}

// GetWriteTimeout 返回建议的 HTTP WriteTimeout
// 基于请求总超时动态计算，确保传输层不会早于业务层截断响应
func (s *Server) GetWriteTimeout() time.Duration {
	const minWriteTimeout = 120 * time.Second
	maxTimeout := max(s.streamTimeout, s.nonStreamTimeout)
	for _, timeouts := range s.protocolTimeouts {
		if timeouts.NonStreamTimeout > maxTimeout {
			maxTimeout = timeouts.NonStreamTimeout
		}
	}
	if maxTimeout > minWriteTimeout {
		return maxTimeout
	}
	return minWriteTimeout
}

func (s *Server) resolveProtocolTimeouts(plan protocol.TransformPlan) protocolTimeoutConfig {
	timeouts := protocolTimeoutConfig{
		FirstByteTimeout:  s.firstByteTimeout,
		StreamTimeout:     s.streamTimeout,
		StreamIdleTimeout: s.streamIdleTimeout,
		NonStreamTimeout:  s.nonStreamTimeout,
	}

	protocolKey := string(plan.UpstreamProtocol)
	if protocolKey == "" {
		return timeouts
	}

	override, ok := s.protocolTimeouts[util.NormalizeProtocol(protocolKey)]
	if !ok {
		return timeouts
	}
	if override.FirstByteTimeout > 0 {
		timeouts.FirstByteTimeout = override.FirstByteTimeout
	}
	if override.StreamIdleTimeout > 0 {
		timeouts.StreamIdleTimeout = override.StreamIdleTimeout
	}
	if override.NonStreamTimeout > 0 {
		timeouts.NonStreamTimeout = override.NonStreamTimeout
	}
	return timeouts
}

/**
 * @brief 注册 API 代理入口及其鉴权中间件，并为后续路由设置通用安全响应头。
 * @param r 尚未开始处理请求的 Gin 路由引擎。
 * @note 向传入引擎添加中间件和路由，应在开始服务请求之前调用。
 */
func (s *Server) setupProxyRoutes(r *gin.Engine) {
	// 安全响应头（管理界面防护）
	r.Use(func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("X-Frame-Options", "DENY")
		c.Header("Referrer-Policy", "strict-origin-when-cross-origin")
		c.Next()
	})

	// 公开访问的API（代理服务）- 需要 API 认证
	// 透明代理：统一处理所有 /v1/* 端点，支持所有HTTP方法
	apiV1 := r.Group("/v1")
	apiV1.Use(s.authService.RequireAPIAuth())
	apiV1.Use(captureClientRequestMetadata())
	{
		apiV1.Any("/*path", s.HandleProxyRequest)
	}
	apiV1Beta := r.Group("/v1beta")
	apiV1Beta.Use(s.authService.RequireAPIAuth())
	apiV1Beta.Use(captureClientRequestMetadata())
	{
		apiV1Beta.Any("/*path", s.HandleProxyRequest)
	}

	// Codex CLI 直连路由别名（chatgpt_base_url 兼容），对齐 CLIProxyAPI 的
	// codexDirect 路由组。GET 是 Responses WebSocket 升级；POST 是 SSE
	// fallback，两者都由 DetectRequestFamily 识别为 RequestFamilyResponses。
	// /alpha/search 是 Codex 独立搜索端点，转发时把 Exact /responses URL
	// 改写成 sibling /alpha/search。
	codexDirect := r.Group("/backend-api/codex")
	codexDirect.Use(s.authService.RequireAPIAuth())
	codexDirect.Use(captureClientRequestMetadata())
	{
		codexDirect.GET("/responses", s.HandleProxyRequest)
		codexDirect.POST("/responses", s.HandleProxyRequest)
		codexDirect.POST("/alpha/search", s.HandleProxyRequest)
	}
}

/**
 * @brief 注册代理、管理和静态页面路由及对应权限边界。
 * @param r 尚未开始处理请求的 Gin 路由引擎。
 * @note 向传入引擎添加中间件和路由，应在开始服务请求之前调用。
 */
func (s *Server) SetupRoutes(r *gin.Engine) {
	s.setupProxyRoutes(r)
	s.setupWebRoutes(r)
}

/**
 * @brief 注册健康检查、网页、仪表盘及管理 API。
 * @param r 已经由代理入口安装通用中间件的 Gin 路由引擎。
 */
func (s *Server) setupWebRoutes(r *gin.Engine) {
	// 健康检查（公开访问，无需认证，K8s liveness/readiness probe）
	r.GET("/health", s.HandleHealth)

	// 公开访问的API（首页仪表盘数据）
	// [SECURITY NOTE] /public/* 端点故意不做认证，用于首页展示。
	// 认证仪表盘使用 /dashboard/summary；该公开端点保留给未登录首页集成。
	public := r.Group("/public", ZstdMiddleware())
	{
		public.GET("/summary", s.HandlePublicSummary)
		public.GET("/protocols", s.HandleGetProtocols)
		public.GET("/version", s.HandlePublicVersion)
	}

	// 登录相关（公开访问）
	r.POST("/login", s.authService.HandleLogin)
	r.POST("/refresh", s.authService.handleRefresh)
	r.POST("/refresh/logout", s.authService.HandleLogout)
	r.POST("/logout", s.authService.HandleLogout)

	// 需要身份验证的admin APIs（使用Token认证）
	admin := r.Group("/admin", ZstdMiddleware())
	// 凭据和会话管理仅允许管理员网页会话访问。
	webAdmin := admin.Group("", s.authService.RequireAdminAuth())
	webAdmin.GET("/api-key", s.handleAdminAPIKey)
	webAdmin.POST("/api-key", s.handleAdminAPIKey)
	webAdmin.DELETE("/api-key", s.handleAdminAPIKey)
	webAdmin.GET("/totp", s.authService.handleAdminTOTP)
	webAdmin.POST("/totp/setup", s.authService.startAdminTOTP)
	webAdmin.POST("/totp", s.authService.handleAdminTOTP)
	webAdmin.DELETE("/totp", s.authService.handleAdminTOTP)
	webAdmin.GET("/sessions", s.authService.listAdminSessions)
	webAdmin.DELETE("/sessions", s.authService.revokeAllAdminSessions)
	webAdmin.DELETE("/sessions/:id", s.authService.revokeAdminSession)
	admin.Use(s.authService.withAdminAPIKey(s.authService.RequireAdminAuth()))
	{
		// 渠道管理
		admin.GET("/channels", s.HandleChannels)
		admin.POST("/channels", s.HandleChannels)
		admin.GET("/channels/filter-options", s.HandleChannelsFilterOptions)
		admin.GET("/channels/export", s.HandleExportChannelsCSV)
		admin.POST("/channels/import", s.HandleImportChannelsCSV)
		admin.POST("/oauth/credentials/import/jobs", s.HandleStartOAuthCredentialImportJob)
		admin.GET("/oauth/credentials/import/jobs/:id", s.HandleOAuthCredentialImportJob)
		admin.GET("/oauth/credentials/cleanup/options", s.HandleOAuthCredentialCleanupOptions)
		admin.POST("/oauth/credentials/cleanup/jobs", s.HandleStartOAuthCredentialCleanupJob)
		admin.GET("/oauth/credentials/cleanup/jobs/:id/stream", s.HandleOAuthCredentialCleanupStream)
		admin.POST("/oauth/credentials/cleanup/jobs/:id/cancel", s.HandleCancelOAuthCredentialCleanupJob)
		admin.POST("/codex/oauth/start", s.HandleStartCodexOAuth)
		admin.GET("/codex/oauth/status", s.HandleCodexOAuthStatus)
		admin.POST("/codex/oauth/cancel", s.HandleCancelCodexOAuth)
		admin.POST("/codex/oauth/callback", s.HandleSubmitCodexOAuthCallback)
		admin.POST("/codex/personal-access-token", s.HandleCreateCodexPersonalAccessToken)
		admin.POST("/channels/:id/codex-credential/refresh", s.HandleRefreshCodexCredential)
		admin.POST("/channels/:id/oauth-usage", s.HandleOAuthUsage)
		admin.GET("/channels/:id/anthropic-reset-credits", s.HandleAnthropicResetCredits)
		admin.POST("/channels/:id/anthropic-reset-credits/redeem", s.HandleRedeemAnthropicResetCredits)
		admin.POST("/channels/:id/codex-quota-reset", s.HandleResetCodexQuota)
		admin.POST("/channels/oauth-usage/batch/stream", s.HandleOAuthUsageBatchStream)
		admin.POST("/channels/usage/active/batch/stream", s.HandleActiveChannelUsageBatchStream)
		admin.POST("/antigravity/oauth/start", s.HandleStartAntigravityOAuth)
		admin.GET("/antigravity/oauth/status", s.HandleAntigravityOAuthStatus)
		admin.POST("/antigravity/oauth/cancel", s.HandleCancelAntigravityOAuth)
		admin.POST("/antigravity/oauth/callback", s.HandleSubmitAntigravityOAuthCallback)
		admin.POST("/channels/:id/antigravity-credential/refresh", s.HandleRefreshAntigravityCredential)
		admin.POST("/xai/oauth/start", s.HandleStartXAIOAuth)
		admin.GET("/xai/oauth/status", s.HandleXAIOAuthStatus)
		admin.POST("/xai/oauth/cancel", s.HandleCancelXAIOAuth)
		admin.POST("/xai/oauth/callback", s.HandleSubmitXAIOAuthCallback)
		admin.POST("/xai/credentials/import/stream", s.HandleImportXAICredentialsStream)
		admin.POST("/channels/:id/xai-credential/refresh", s.HandleRefreshXAICredential)
		admin.POST("/anthropic/oauth/start", s.HandleStartAnthropicOAuth)
		admin.GET("/anthropic/oauth/status", s.HandleAnthropicOAuthStatus)
		admin.POST("/anthropic/oauth/cancel", s.HandleCancelAnthropicOAuth)
		admin.POST("/anthropic/oauth/callback", s.HandleSubmitAnthropicOAuthCode)
		admin.POST("/channels/:id/anthropic-credential/refresh", s.HandleRefreshAnthropicCredential)
		admin.POST("/zai/oauth/start", s.HandleStartZAIOAuth)
		admin.POST("/qoder/oauth/start", s.HandleStartQoderOAuth)
		admin.GET("/qoder/oauth/status", s.HandleQoderOAuthStatus)
		admin.POST("/qoder/oauth/cancel", s.HandleCancelQoderOAuth)
		admin.POST("/accio/credentials/import", s.HandleImportAccioCredential)
		admin.POST("/accio/oauth/start", s.HandleStartAccioOAuth)
		admin.GET("/accio/oauth/status", s.HandleAccioOAuthStatus)
		admin.POST("/accio/oauth/cancel", s.HandleCancelAccioOAuth)
		admin.POST("/accio/oauth/callback", s.HandleSubmitAccioOAuthCallback)
		admin.POST("/channels/:id/accio-credential/refresh", s.HandleRefreshAccioCredential)
		admin.POST("/qoder/credentials/import", s.HandleImportQoderCredential)
		admin.POST("/channels/:id/qoder-credential/refresh", s.HandleRefreshQoderCredential)
		admin.POST("/channels/:id/qoder-checkin", s.HandleQoderCheckin)
		admin.GET("/qoder/umid", s.HandleQoderUMIDStatus)
		admin.POST("/qoder/umid/install", s.HandleInstallQoderUMID)
		admin.POST("/codebuddy/oauth/start", s.HandleStartCodeBuddyOAuth)
		admin.POST("/loomy/login/send-code", s.HandleLoomySendCode)
		admin.POST("/loomy/login/verify", s.HandleLoomyLogin)
		admin.POST("/channels/:id/loomy-checkin", s.HandleLoomyCheckin)
		admin.POST("/channels/:id/loomy-copy", s.HandleCopyLoomyChannel)
		admin.GET("/codebuddy/oauth/status", s.HandleCodeBuddyOAuthStatus)
		admin.POST("/codebuddy/oauth/cancel", s.HandleCancelCodeBuddyOAuth)
		admin.POST("/codebuddy/credentials/import", s.HandleImportCodeBuddyCredential)
		admin.POST("/codebuddy-international/oauth/start", s.HandleStartCodeBuddyInternationalOAuth)
		admin.GET("/codebuddy-international/oauth/status", s.HandleCodeBuddyOAuthStatus)
		admin.POST("/codebuddy-international/oauth/cancel", s.HandleCancelCodeBuddyOAuth)
		admin.POST("/codebuddy-international/credentials/import", s.HandleImportCodeBuddyInternationalCredential)
		admin.POST("/channels/:id/codebuddy-credential/refresh", s.HandleRefreshCodeBuddyCredential)
		admin.POST("/channels/:id/codebuddy-checkin", s.HandleCodeBuddyCheckin)
		admin.GET("/zai/oauth/status", s.HandleZAIOAuthStatus)
		admin.POST("/zai/oauth/cancel", s.HandleCancelZAIOAuth)
		admin.POST("/zai/credentials/import", s.HandleImportZAICredential)
		admin.POST("/channels/:id/zai-credential/refresh", s.HandleRefreshZAICredential)
		admin.PATCH("/channels/:id/zai-options", s.HandleZAIOptions)
		admin.POST("/cursor/credentials/import", s.HandleImportCursorCredential)
		admin.POST("/vertex/credentials/import", s.HandleImportVertexCredential)
		admin.POST("/channels/:id/cursor-credential/refresh", s.HandleRefreshCursorCredential)
		admin.POST("/channels/check-duplicate", s.HandleCheckDuplicateChannel)
		admin.POST("/channels/batch-priority", s.HandleBatchUpdatePriority) // 批量更新渠道优先级
		admin.POST("/channels/batch-enabled", s.HandleBatchSetEnabled)      // 批量启用/禁用渠道
		admin.POST("/channels/batch-clear-cooldowns", s.HandleBatchClearCooldowns)
		admin.POST("/channels/batch-advanced", s.HandleBatchPatchChannels)
		admin.POST("/channels/batch-delete", s.HandleBatchDeleteChannels) // 批量删除渠道
		admin.POST("/channels/cooldown-detection/test", s.HandleCooldownDetectionTest)
		admin.GET("/channels/:id", s.HandleChannelByID)
		admin.PUT("/channels/:id", s.HandleChannelByID)
		admin.DELETE("/channels/:id", s.HandleChannelByID)
		admin.GET("/channels/:id/editor", s.HandleChannelEditor)
		admin.GET("/channels/:id/keys", s.HandleChannelKeys)
		admin.POST("/channel-management/sub2api-login", s.HandleChannelManagementSub2APILogin)
		admin.POST("/channel-management/balance-preview", s.HandleChannelManagementBalancePreview)
		admin.POST("/channels/:id/reachability", s.HandleChannelReachability)
		admin.POST("/channels/:id/management-account/balance", s.HandleChannelManagementBalance)
		admin.POST("/channels/:id/management-account/checkin", s.HandleChannelManagementCheckin)
		admin.POST("/channels/:id/url-disable", s.HandleURLDisable)
		admin.POST("/channels/:id/url-enable", s.HandleURLEnable)
		admin.POST("/channels/:id/key-disable", s.HandleAPIKeyDisable)
		admin.POST("/channels/:id/key-enable", s.HandleAPIKeyEnable)
		admin.POST("/channels/models/fetch", s.HandleFetchModelsPreview) // 临时渠道配置获取模型列表
		admin.POST("/channels/billing/fetch", s.HandleFetchKeyRate)
		admin.POST("/channels/websocket-probe", s.HandleChannelWebsocketProbe)
		admin.POST("/channels/models/refresh-batch", s.HandleBatchRefreshModels)
		admin.POST("/channels/models/batch-delete", s.HandleBatchDeleteModels)
		admin.GET("/channels/:id/models/fetch", s.HandleFetchModels) // 获取渠道可用模型列表(新增)
		admin.POST("/channels/:id/models", s.HandleAddModels)        // 添加渠道模型
		admin.DELETE("/channels/:id/models", s.HandleDeleteModels)   // 删除渠道模型
		admin.POST("/channels/:id/test", s.HandleChannelTest)
		admin.POST("/channels/:id/test-url", s.HandleChannelURLTest)
		admin.POST("/channels/:id/chat", s.HandleChannelChat)
		admin.POST("/channels/:id/images/generations", s.HandleChannelImageGeneration)
		admin.DELETE("/channels/:id/keys/:keyIndex", s.HandleDeleteAPIKey)

		// 日志与运行态
		admin.POST("/debug-logs/merged-response", s.HandleMergeDebugResponse)
		admin.GET("/debug-logs/:log_id", s.HandleGetDebugLog)
		admin.GET("/debug-logs/:log_id/merged-response", s.HandleGetDebugLogMergedResponse)
		admin.GET("/active-requests", s.HandleActiveRequests) // 进行中请求（内存状态）
		admin.GET("/runtime-metrics", s.HandleRuntimeMetrics)
		admin.GET("/active-requests/:request_id/debug-log", s.HandleGetActiveRequestDebugLog)
		admin.GET("/active-requests/:request_id/debug-log/merged-response", s.HandleGetActiveRequestDebugLogMergedResponse)
		admin.POST("/active-requests/:request_id/abort", s.HandleAbortActiveRequest) // 手动中断当前上游尝试（按上游断链处理）

		// API访问令牌管理
		admin.GET("/auth-tokens", s.HandleListAuthTokens)
		admin.POST("/auth-tokens", s.HandleCreateAuthToken)
		admin.PUT("/auth-tokens/:id", s.HandleUpdateAuthToken)
		admin.DELETE("/auth-tokens/:id", s.HandleDeleteAuthToken)

		// 系统配置管理
		admin.GET("/model-pricing", s.HandleGetModelPricing)
		admin.GET("/settings", s.AdminListSettings)
		admin.GET("/settings/:key", s.AdminGetSetting)
		admin.POST("/settings/batch", s.AdminBatchUpdateSettings)
		admin.POST("/privacy-redaction/preview", s.HandlePrivacyRedactionPreview)
		admin.GET("/reasoning-auto/prompts", s.HandleReasoningPrompts)

		// 手动触发完整更新流程（检查、下载、校验、替换、空闲后重启）
		admin.POST("/update/check", s.HandleManualUpdate)
	}

	// Web 仪表盘只读 API。API Token 会话由服务端强制绑定 auth_token_id。
	dashboard := r.Group("/dashboard", ZstdMiddleware())
	reports := dashboard.Group("", s.authService.withAdminAPIKey(s.authService.RequireWebAuth()))
	reports.GET("/logs", s.HandleErrors)
	reports.GET("/stats", s.HandleStats)
	reports.GET("/traffic/realtime", s.HandleTrafficRealtime)
	reports.GET("/traffic/history", s.HandleTrafficHistory)
	reports.GET("/traffic/ranking", s.HandleTrafficRanking)
	reports.GET("/traffic/filter-options", s.HandleTrafficFilterOptions)
	dashboard.Use(s.authService.RequireWebAuth())
	{
		dashboard.GET("/session", s.authService.HandleWebSession)
		dashboard.GET("/summary", s.HandleDashboardSummary)
		dashboard.GET("/logs/bootstrap", s.HandleLogsBootstrap)
		dashboard.GET("/metrics", s.HandleMetrics)
		dashboard.GET("/stats/filter-options", s.HandleStatsFilterOptions)
		dashboard.GET("/models", s.HandleGetModels)
		dashboard.GET("/channels", s.HandleDashboardChannels)
		dashboard.GET("/channels/filter-options", s.HandleDashboardChannelFilterOptions)
	}
	dashboardProxy := r.Group("/dashboard")
	dashboardProxy.Use(s.authService.RequireWebAuth(), s.authService.RequireWebAPITokenProxyAuth(), captureDashboardProxyMetadata())
	dashboardProxy.Any("/v1/*path", s.HandleProxyRequest)
	dashboardProxy.Any("/v1beta/*path", s.HandleProxyRequest)

	// 静态文件服务（带版本号和缓存控制）
	// - HTML：不缓存，动态替换 __VERSION__ 占位符
	// - CSS/JS：长缓存（1年），通过版本号查询参数刷新
	setupStaticFiles(r)

	// 默认首页重定向
	r.GET("/", func(c *gin.Context) {
		c.Redirect(http.StatusFound, "/web/index.html")
	})
}

// Token清理循环（定期清理过期Token）
// 支持优雅关闭
func (s *Server) tokenCleanupLoop() {
	defer s.wg.Done()

	ticker := time.NewTicker(config.TokenCleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.shutdownCh:
			// 优先检查shutdown信号,快速响应关闭
			// 移除shutdown时的额外清理,避免潜在的死锁或延迟
			// Token清理不是关键路径,可以在下次启动时清理过期Token
			return
		case <-ticker.C:
			s.authService.CleanExpiredTokens()
		}
	}
}

// stateCleanupLoop 后台状态清理循环（防止内存泄漏）
// [FIX] P1: 清理 SmoothWeightedRR 和 KeySelector 的过期状态
func (s *Server) stateCleanupLoop() {
	defer s.wg.Done()

	// 每小时清理一次过期状态
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	log.Print("[INFO] 后台状态清理循环已启动（每小时清理过期的轮询、计数器和 RPM 状态）")

	for {
		select {
		case <-s.shutdownCh:
			log.Print("[INFO] 后台状态清理循环已停止")
			return
		case <-ticker.C:
			// 清理SmoothWeightedRR的过期轮询状态（24小时未访问视为过期）
			if s.channelBalancer != nil {
				s.channelBalancer.Cleanup(24 * time.Hour)
			}

			// [FIX] P1: 清理KeySelector的过期轮询计数器（24小时未使用视为过期）
			// 避免渠道删除后计数器累积导致内存泄漏
			s.keySelector.CleanupInactiveCounters(24 * time.Hour)
			s.channelRPMLimiter.CleanupExpired()
			s.authService.tokenRPMLimiter.CleanupExpired()
			s.sessionAffinity.cleanupExpired(time.Now())
		}
	}
}

/**
 * @brief 异步写入一条代理日志，并即时更新渠道成本缓存与 URL 结果统计
 * @param request 日志所属请求的流量句柄，nil 表示未计量
 * @param entry 待写入的日志，移交后不得再修改
 * @note 有句柄时日志经 traffic.Request.Log 补齐流量后才入队，时机见该方法
 */
func (s *Server) AddLogAsync(request *traffic.Request, entry *model.LogEntry) {
	if entry != nil && entry.LogSource == "" {
		entry.LogSource = model.LogSourceProxy
	}

	// 更新成本缓存（用于每日成本限额功能）
	// 语义：缓存累加倍率后成本（effective），与 daily_cost_limit 直接比较
	if entry.ChannelID > 0 && entry.Cost > 0 && entry.LogSource == model.LogSourceProxy {
		multiplier := entry.CostMultiplier
		if multiplier < 0 {
			multiplier = 1
		}
		// multiplier == 0 时成本为 0（免费渠道）
		s.costCache.Add(entry.ChannelID, entry.Cost*multiplier)
	}

	request.Log(entry, s.logService.AddLogAsync)
	s.recordURLRequestFromLog(entry)
}

func (s *Server) recordURLRequestFromLog(entry *model.LogEntry) {
	if entry.LogSource == model.LogSourceCountTokens {
		return
	}
	s.urlSelector.RecordRequestResult(entry.ChannelID, entry.BaseURL, entry.StatusCode)
}

// getAllEnabledModels 获取所有启用渠道的去重模型列表。
func (s *Server) getAllEnabledModels(ctx context.Context) ([]string, error) {
	channels, err := s.GetEnabledChannelsByModel(ctx, "*")
	if err != nil {
		return nil, err
	}
	return modelNamesFromChannels(channels), nil
}

func modelNamesFromChannels(channels []*model.Config) []string {
	modelSet := make(map[string]struct{})
	for _, cfg := range channels {
		for _, modelName := range cfg.GetModels() {
			modelSet[modelName] = struct{}{}
		}
	}
	models := make([]string, 0, len(modelSet))
	for name := range modelSet {
		models = append(models, name)
	}
	return models
}

// HandleChannelKeys 获取渠道的所有API Keys
// GET /admin/channels/:id/keys
func (s *Server) HandleChannelKeys(c *gin.Context) {
	id, err := ParseInt64Param(c, "id")
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid channel id")
		return
	}
	s.handleGetChannelKeys(c, id)
}

/**
 * @brief 优雅关闭服务：停止后台任务，写入剩余日志与流量后关闭存储。
 * @param ctx 限定等待时间；到期后不再等待未结束的任务与请求。
 * @return nil 表示关闭完成。
 * @return 等待超时返回 ctx.Err()，后台任务管理器或 Cursor Bridge 关闭失败返回其错误。
 * @note 并发及重复调用安全；后续调用只等待首次关闭结束。超时返回时仍会写入已计量部分并关闭数据库连接。
 */
func (s *Server) Shutdown(ctx context.Context) error {
	s.modelCatalogSyncMu.Lock()
	if s.isShuttingDown.Swap(true) {
		s.modelCatalogSyncMu.Unlock()
		select {
		case <-s.shutdownDone:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.modelCatalogSyncMu.Unlock()
	defer close(s.shutdownDone)

	log.Print("🛑 正在关闭Server，等待后台任务完成...")

	// 取消server级context，通知所有派生的后台任务退出
	s.baseCancel()
	if s.codexOAuth != nil {
		s.codexOAuth.close()
	}
	if s.antigravityOAuth != nil {
		s.antigravityOAuth.close()
	}
	if s.xaiOAuth != nil {
		s.xaiOAuth.close()
	}
	if s.anthropicOAuth != nil {
		s.anthropicOAuth.close()
	}
	if s.zaiOAuth != nil {
		s.zaiOAuth.close()
	}
	if s.qoderOAuth != nil {
		s.qoderOAuth.close()
	}
	if s.codeBuddyOAuth != nil {
		s.codeBuddyOAuth.close()
	}
	if s.accioOAuth != nil {
		s.accioOAuth.close()
	}
	if s.responsesExecutionSessions != nil {
		s.responsesExecutionSessions.close()
	}

	// 关闭shutdownCh，通知所有goroutine退出（幂等：由isShuttingDown守护）
	close(s.shutdownCh)

	// 停止LoginRateLimiter的cleanupLoop
	if s.loginRateLimiter != nil {
		s.loginRateLimiter.Stop()
	}

	// 关闭AuthService的后台worker
	if s.authService != nil {
		s.authService.Close()
	}

	// 关闭StatsCache的后台清理worker
	if s.statsCache != nil {
		s.statsCache.Close()
	}

	var oauthCredentialImportShutdownErr error
	if manager := s.currentOAuthCredentialImportJobs(); manager != nil {
		oauthCredentialImportShutdownErr = manager.Close(ctx)
	}
	var oauthCredentialCleanupShutdownErr error
	if manager := s.currentOAuthCredentialCleanupJobs(); manager != nil {
		oauthCredentialCleanupShutdownErr = manager.Close(ctx)
	}
	var oauthCredentialRefreshShutdownErr error
	if s.oauthCredentialRefreshes != nil {
		oauthCredentialRefreshShutdownErr = s.oauthCredentialRefreshes.close(ctx)
	}

	// 使用channel等待所有goroutine完成
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	// 等待完成或超时
	var err error
	if oauthCredentialImportShutdownErr != nil {
		err = oauthCredentialImportShutdownErr
	}
	if oauthCredentialCleanupShutdownErr != nil && err == nil {
		err = oauthCredentialCleanupShutdownErr
	}
	if oauthCredentialRefreshShutdownErr != nil && err == nil {
		err = oauthCredentialRefreshShutdownErr
	}
	select {
	case <-done:
		log.Print("[INFO] Server优雅关闭完成")
	case <-ctx.Done():
		log.Print("[WARN]  Server关闭超时，部分后台任务可能未完成")
		if err == nil {
			err = ctx.Err()
		}
	}
	if closer, ok := s.cursorRunnerSnapshot().(interface{ Close(context.Context) error }); ok {
		if closeErr := closer.Close(ctx); closeErr != nil && err == nil {
			err = closeErr
		}
	}

	// 停止连接池老化计时器并关闭全局及渠道代理 Transport 的空闲连接。
	closeUpstreamHTTPClient(s.client)
	closeUpstreamHTTPClient(s.antigravityClient)
	closeUpstreamHTTPClient(s.xaiSSOClient)
	s.credentialTransports.closeAll()

	// 强制关闭 HTTP 连接后处理器可能仍在收尾，等它们结束后写入剩余流量。
	trafficDrained := make(chan struct{})
	go func() {
		s.trafficInflight.Wait()
		close(trafficDrained)
	}()
	select {
	case <-trafficDrained:
	case <-ctx.Done():
		log.Print("[WARN] 等待流量计量请求结束超时，仅写入已计量部分")
		if err == nil {
			err = ctx.Err()
		}
	}
	// 日志 Worker 早于这些请求退出，它们结束时放行的日志在此写入。
	s.logService.drain(nil)
	s.flushTraffic()

	// 无论成功还是超时，都要关闭数据库连接
	if closer, ok := s.store.(interface{ Close() error }); ok {
		if closeErr := closer.Close(); closeErr != nil {
			log.Printf("[ERROR] 关闭数据库连接失败: %v", closeErr)
		}
	}

	return err
}
