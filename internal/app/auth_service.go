package app

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ccLoad/internal/config"
	"ccLoad/internal/model"
	"ccLoad/internal/storage"
	"ccLoad/internal/util"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

/**
 * @brief 管理 Web 会话和 API 令牌的认证、访问策略与使用限额。
 */
type AuthService struct {
	pendingTOTP          totpSetup  ///< 待确认绑定，仅驻留内存，由 totpMu 保护
	totpMu               sync.Mutex ///< 串行化绑定变更与管理员登录签发
	apiTokenLoginEnabled bool
	apiTokenShowChannels bool
	// Token 认证（管理界面使用的动态 Token）
	// [INFO] 安全修复：存储SHA256哈希而非明文(2025-12)
	passwordHash []byte                      // 管理员密码bcrypt哈希
	validTokens  map[string]model.WebSession // WebSessionTokenHash → 会话身份
	tokensMux    sync.RWMutex                // 并发保护

	sessionRevokeHooksMux sync.RWMutex
	sessionRevokeHooks    []func(string)

	// API 认证（代理 API 使用的数据库令牌）
	// [FIX] 2025-12: 存储过期时间而非bool，支持懒惰过期校验
	authTokens          map[string]int64                    // Token哈希 → 过期时间(Unix毫秒，0=永不过期)
	authTokenIDs        map[string]int64                    // Token哈希 → Token ID 映射（用于日志记录，2025-12新增）
	authTokenHashes     map[int64]string                    // Token ID → Token哈希（Web会话绑定代理身份）
	authTokenNames      map[int64]string                    ///< Token ID → 描述，流量统计的实体名称。
	authTokenModels     map[string]model.ModelRestriction   ///< 按令牌哈希保存模型访问策略，仅记录有限制的令牌。
	authTokenChannels   map[string]model.ChannelRestriction // Token哈希 → 已校验的渠道限制策略
	authTokenCostLimits map[string]tokenCostLimit           // Token哈希 → 费用限额状态（仅限额>0的令牌）
	authTokenMaxConns   map[string]int                      // Token哈希 → 最大并发请求数（0=无限制）
	authTokenRPMLimits  map[int64]int                       // Token ID → RPM上限
	authTokenPrivacy    map[string]string                   ///< 按认证令牌哈希保存显式隐私模式。
	tokenRPMLimiter     *rpmLimiter                         // HTTP、WS和网页代理共享
	authTokenActiveReqs map[string]int                      // Token哈希 → 当前进行中请求数
	authTokensMux       sync.RWMutex                        // 并发保护（支持热更新）
	authTokensRefreshMu sync.Mutex
	authTokensReloadAt  atomic.Int64
	authTokensNextRetry time.Time
	authTokensReloadErr error

	// 数据库依赖（用于热更新令牌）
	store storage.Store

	// 速率限制（防暴力破解）
	loginRateLimiter       *util.LoginRateLimiter
	apiTokenSessionLimiter *apiTokenSessionLimiter

	// 异步更新 last_used_at（受控 worker，避免 goroutine 泄漏）
	lastUsedCh chan string    // tokenHash 更新队列
	done       chan struct{}  // 关闭信号
	wg         sync.WaitGroup // 优雅关闭
	// [FIX] 2025-12：保证 Close 幂等性，防止重复关闭 channel 导致 panic
	closeOnce sync.Once
}

type tokenCostLimit struct {
	usedMicroUSD         int64
	limitMicroUSD        int64
	dailyUsedMicroUSD    int64
	dailyLimitMicroUSD   int64
	dailyPeriodStart     int64
	monthlyUsedMicroUSD  int64
	monthlyLimitMicroUSD int64
	monthlyPeriodStart   int64
}

func (v tokenCostLimit) applyPeriod(now time.Time) tokenCostLimit {
	dayStart, monthStart := model.AuthTokenCostPeriodStarts(now)
	if v.dailyPeriodStart != dayStart {
		v.dailyUsedMicroUSD = 0
		v.dailyPeriodStart = dayStart
	}
	if v.monthlyPeriodStart != monthStart {
		v.monthlyUsedMicroUSD = 0
		v.monthlyPeriodStart = monthStart
	}
	return v
}

func (v tokenCostLimit) addCost(deltaMicroUSD int64, completedAt time.Time) tokenCostLimit {
	v.usedMicroUSD += deltaMicroUSD
	dayStart, monthStart := model.AuthTokenCostPeriodStarts(completedAt)
	if v.dailyPeriodStart <= dayStart {
		if v.dailyPeriodStart < dayStart {
			v.dailyUsedMicroUSD = 0
			v.dailyPeriodStart = dayStart
		}
		v.dailyUsedMicroUSD += deltaMicroUSD
	}
	if v.monthlyPeriodStart <= monthStart {
		if v.monthlyPeriodStart < monthStart {
			v.monthlyUsedMicroUSD = 0
			v.monthlyPeriodStart = monthStart
		}
		v.monthlyUsedMicroUSD += deltaMicroUSD
	}
	return v
}

func (v tokenCostLimit) exceededWindow() (usedMicroUSD, limitMicroUSD int64, window string, exceeded bool) {
	type costWindow struct {
		used, limit int64
		name        string
	}
	windows := []costWindow{
		{v.dailyUsedMicroUSD, v.dailyLimitMicroUSD, "daily"},
		{v.monthlyUsedMicroUSD, v.monthlyLimitMicroUSD, "monthly"},
		{v.usedMicroUSD, v.limitMicroUSD, "total"},
	}
	var first costWindow
	for _, w := range windows {
		if w.limit <= 0 {
			continue
		}
		if first.name == "" {
			first = w
		}
		if w.used >= w.limit {
			return w.used, w.limit, w.name, true
		}
	}
	if first.name == "" {
		return 0, 0, "", false
	}
	return first.used, first.limit, first.name, false
}

/**
 * @brief 生成管理员密码哈希。测试进程可在启动前替换生成器。
 */
var hashAdminPassword = func(password string) ([]byte, error) {
	return bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
}

const authTokenReloadInterval = 30 * time.Second

/**
 * @brief 创建认证服务并从存储加载 API 令牌和 Web 会话。
 * @param password 管理员密码，初始化后以哈希保存。
 * @param loginRateLimiter 管理员登录速率限制器。
 * @param store 持久化 API 令牌与 Web 会话的存储。
 * @param webConfig 可选的 Web 登录与展示设置。
 * @return 已初始化的认证服务。
 * @note 密码哈希失败时退出进程。
 */
func NewAuthService(
	password string,
	loginRateLimiter *util.LoginRateLimiter,
	store storage.Store,
	webConfig ...*ConfigService,
) *AuthService {
	passwordHash, err := hashAdminPassword(password)
	if err != nil {
		log.Fatalf("[FATAL] 密码哈希失败: %v", err)
	}

	s := &AuthService{
		passwordHash:           passwordHash,
		validTokens:            make(map[string]model.WebSession),
		authTokens:             make(map[string]int64),
		authTokenIDs:           make(map[string]int64),
		authTokenHashes:        make(map[int64]string),
		authTokenModels:        make(map[string]model.ModelRestriction),
		authTokenChannels:      make(map[string]model.ChannelRestriction),
		authTokenCostLimits:    make(map[string]tokenCostLimit),
		authTokenMaxConns:      make(map[string]int),
		authTokenRPMLimits:     make(map[int64]int),
		tokenRPMLimiter:        newRPMLimiter(time.Now),
		authTokenActiveReqs:    make(map[string]int),
		loginRateLimiter:       loginRateLimiter,
		apiTokenSessionLimiter: newAPITokenSessionLimiter(nil),
		store:                  store,
		lastUsedCh:             make(chan string, 256), // 带缓冲，避免阻塞请求
		done:                   make(chan struct{}),
	}

	if len(webConfig) > 0 && webConfig[0] != nil {
		s.apiTokenLoginEnabled = webConfig[0].GetBool(config.APITokenLoginEnabledSettingKey, false)
		s.apiTokenShowChannels = webConfig[0].GetBool(config.APITokenShowChannelsSettingKey, false)
	}

	if err := s.checkAdminPassword(password); err != nil {
		log.Fatalf("[FATAL] 初始化管理员会话失败: %v", err)
	}
	// 启动 last_used_at 更新 worker
	s.wg.Add(1)
	go s.lastUsedWorker()

	// 从数据库加载API访问令牌
	if err := s.ReloadAuthTokens(); err != nil {
		log.Printf("[WARN]  初始化时加载API令牌失败: %v", err)
	}

	// 从数据库加载 Web 会话（支持重启后保持登录）
	if err := s.loadSessionsFromDB(); err != nil {
		log.Printf("[WARN]  初始化时加载管理员会话失败: %v", err)
	}

	return s
}

// loadSessionsFromDB 从数据库加载角色化 Web 会话。
func (s *AuthService) loadSessionsFromDB() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sessions, err := s.store.LoadWebSessions(ctx)
	if err != nil {
		return err
	}
	for hash, session := range sessions {
		if session.FamilyID != "" {
			delete(sessions, hash)
		} else if session.Role == model.WebRoleAPIToken && !s.apiTokenLoginEnabled {
			if err := s.store.DeleteWebSessionsByAuthTokenID(ctx, session.AuthTokenID); err != nil {
				return err
			}
			delete(sessions, hash)
		}
	}

	s.tokensMux.Lock()
	maps.Copy(s.validTokens, sessions)
	s.tokensMux.Unlock()

	if len(sessions) > 0 {
		log.Printf("[INFO] 已恢复 %d 个 Web 会话（重启后保持登录）", len(sessions))
	}
	return nil
}

// lastUsedWorker 处理 last_used_at 更新的后台 worker
func (s *AuthService) lastUsedWorker() {
	defer s.wg.Done()
	for {
		select {
		case <-s.done:
			return
		case tokenHash := <-s.lastUsedCh:
			// [FIX] P0-4: WithTimeout 的 cancel 必须在每次循环内执行，不能在循环里 defer 到 goroutine 退出。
			func() {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()

				_ = s.store.UpdateTokenLastUsed(ctx, tokenHash, time.Now())
			}()
		}
	}
}

// Close 优雅关闭 AuthService（幂等，可安全多次调用）
func (s *AuthService) Close() {
	s.closeOnce.Do(func() {
		close(s.done)
		s.wg.Wait()
	})
}

// RegisterWebSessionRevokeHook registers a callback for deleted Web sessions.
// Callbacks receive only the irreversible session hash and run without service locks held.
func (s *AuthService) RegisterWebSessionRevokeHook(hook func(sessionHash string)) {
	s.sessionRevokeHooksMux.Lock()
	s.sessionRevokeHooks = append(s.sessionRevokeHooks, hook)
	s.sessionRevokeHooksMux.Unlock()
}

func (s *AuthService) notifyWebSessionRevoked(sessionHashes []string) {
	if len(sessionHashes) == 0 {
		return
	}
	s.sessionRevokeHooksMux.RLock()
	hooks := append([]func(string){}, s.sessionRevokeHooks...)
	s.sessionRevokeHooksMux.RUnlock()
	for _, sessionHash := range sessionHashes {
		if strings.TrimSpace(sessionHash) == "" {
			continue
		}
		for _, hook := range hooks {
			hook(sessionHash)
		}
	}
}

func (s *AuthService) deleteWebSession(tokenHash string) bool {
	s.tokensMux.Lock()
	_, exists := s.validTokens[tokenHash]
	if exists {
		delete(s.validTokens, tokenHash)
	}
	s.tokensMux.Unlock()
	if exists {
		s.notifyWebSessionRevoked([]string{tokenHash})
	}
	return exists
}

// ============================================================================
// Token 生成和验证（内部方法）
// ============================================================================

// generateToken 生成安全Token（64字符十六进制）
func (s *AuthService) generateToken() (string, error) {
	b := make([]byte, config.TokenRandomBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("crypto/rand failed: %w", err)
	}
	return hex.EncodeToString(b), nil
}

/**
 * @brief 校验浏览器会话。管理员访问令牌可由其他实例轮换，始终以共享存储为准。
 * @param ctx 当前请求上下文，取消时停止查询
 * @param token 浏览器提交的访问令牌
 * @return 通过校验的会话，无效时为空
 * @return 会话有效时为真
 * @return 存储查询或身份刷新失败时返回相应错误
 */
func (s *AuthService) webSession(ctx context.Context, token string) (model.WebSession, bool, error) {
	tokenHash := model.HashToken(token)

	s.tokensMux.RLock()
	session, exists := s.validTokens[tokenHash]
	s.tokensMux.RUnlock()

	if !exists {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		stored, ok, err := s.store.GetWebSession(ctx, token)
		if err != nil || !ok || stored.Role != model.WebRoleAdmin || stored.FamilyID == "" || stored.AuthTokenID != 0 || !time.Now().Before(stored.ExpiresAt) {
			return model.WebSession{}, false, err
		}
		return stored, true, nil
	}

	if time.Now().After(session.ExpiresAt) {
		// 同步删除过期Token（避免goroutine泄漏）
		// 原因：map删除操作非常快（O(1)），无需异步，异步反而导致goroutine泄漏
		s.deleteWebSession(tokenHash)
		return model.WebSession{}, false, nil
	}

	validIdentity := session.Role == model.WebRoleAdmin && session.AuthTokenID == 0
	if session.Role == model.WebRoleAPIToken {
		if !s.apiTokenLoginEnabled {
			return model.WebSession{}, false, nil
		}
		var err error
		validIdentity, err = s.isActiveAuthTokenID(session.AuthTokenID)
		if err != nil {
			return model.WebSession{}, false, err
		}
	}
	if !validIdentity {
		if session.AuthTokenID > 0 {
			_ = s.revokeWebSessions([]int64{session.AuthTokenID})
		} else {
			s.deleteWebSession(tokenHash)
		}
		return model.WebSession{}, false, nil
	}

	return session, true, nil
}

func (s *AuthService) isActiveAuthTokenID(tokenID int64) (bool, error) {
	if tokenID <= 0 {
		return false, nil
	}
	if err := s.refreshAuthTokensIfStale(); err != nil {
		return false, err
	}
	s.authTokensMux.RLock()
	tokenHash, ok := s.authTokenHashes[tokenID]
	if !ok {
		s.authTokensMux.RUnlock()
		return false, nil
	}
	expiresAt, ok := s.authTokens[tokenHash]
	s.authTokensMux.RUnlock()
	return ok && (expiresAt <= 0 || time.Now().UnixMilli() <= expiresAt), nil
}

// CleanExpiredTokens 清理过期Token（定期任务）
// 公开方法，供 Server 的后台协程调用
func (s *AuthService) CleanExpiredTokens() {
	now := time.Now()
	s.apiTokenSessionLimiter.cleanup()

	// 使用快照模式避免长时间持锁
	s.tokensMux.RLock()
	toDelete := make([]string, 0, len(s.validTokens)/10)
	for tokenHash, session := range s.validTokens {
		if now.After(session.ExpiresAt) {
			toDelete = append(toDelete, tokenHash)
		}
	}
	s.tokensMux.RUnlock()

	// 批量删除内存中的过期Token
	if len(toDelete) > 0 {
		deleted := make([]string, 0, len(toDelete))
		s.tokensMux.Lock()
		for _, tokenHash := range toDelete {
			if session, exists := s.validTokens[tokenHash]; exists && now.After(session.ExpiresAt) {
				delete(s.validTokens, tokenHash)
				deleted = append(deleted, tokenHash)
			}
		}
		s.tokensMux.Unlock()
		s.notifyWebSessionRevoked(deleted)
	}

	// 同时清理数据库中的过期会话
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.store.CleanExpiredWebSessions(ctx); err != nil {
		log.Printf("[WARN]  清理数据库过期会话失败: %v", err)
	}
}

// ============================================================================
// 认证中间件
// ============================================================================

// RequireWebAuth accepts administrator and API-token web sessions.
func (s *AuthService) RequireWebAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		// 从 Authorization 头获取Token
		authHeader := c.GetHeader("Authorization")
		if authHeader != "" {
			const prefix = "Bearer "
			if after, ok := strings.CutPrefix(authHeader, prefix); ok {
				token := after

				session, ok, err := s.webSession(c.Request.Context(), token)
				if err != nil {
					RespondErrorMsg(c, http.StatusServiceUnavailable, "authorization backend unavailable")
					c.Abort()
					return
				}
				if ok {
					c.Set(webIdentityContextKey, WebIdentity{Role: session.Role, AuthTokenID: session.AuthTokenID, SessionHash: cmp.Or(session.FamilyID, session.TokenHash), HideChannels: session.Role == model.WebRoleAPIToken && !s.apiTokenShowChannels})
					c.Next()
					return
				}
			}
		}

		// 未授权
		RespondErrorMsg(c, http.StatusUnauthorized, "未授权访问，请先登录")
		c.Abort()
	}
}

// RequireAdminAuth accepts only administrator web sessions.
func (s *AuthService) RequireAdminAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		authHeader := c.GetHeader("Authorization")
		token, ok := strings.CutPrefix(authHeader, "Bearer ")
		if !ok {
			RespondErrorMsg(c, http.StatusUnauthorized, "未授权访问，请先登录")
			c.Abort()
			return
		}
		session, ok, err := s.webSession(c.Request.Context(), token)
		if err != nil {
			RespondErrorMsg(c, http.StatusServiceUnavailable, "authorization backend unavailable")
			c.Abort()
			return
		}
		if !ok {
			RespondErrorMsg(c, http.StatusUnauthorized, "未授权访问，请先登录")
			c.Abort()
			return
		}
		if session.Role != model.WebRoleAdmin {
			RespondErrorMsg(c, http.StatusForbidden, "管理员权限不足")
			c.Abort()
			return
		}
		c.Set(webIdentityContextKey, WebIdentity{Role: session.Role, SessionHash: cmp.Or(session.FamilyID, session.TokenHash)})
		c.Next()
	}
}

// RequireWebAPITokenProxyAuth attaches the backing API-token identity to a
// token-scoped web request before it enters the normal proxy handler.
func (s *AuthService) RequireWebAPITokenProxyAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		identity, ok := WebIdentityFromContext(c)
		if !ok || identity.Role != model.WebRoleAPIToken || identity.AuthTokenID <= 0 {
			RespondErrorMsg(c, http.StatusForbidden, "API Token 会话权限不足")
			c.Abort()
			return
		}
		if err := s.refreshAuthTokensIfStale(); err != nil {
			RespondErrorMsg(c, http.StatusServiceUnavailable, "authorization backend unavailable")
			c.Abort()
			return
		}

		s.authTokensMux.RLock()
		tokenHash, exists := s.authTokenHashes[identity.AuthTokenID]
		expiresAt := s.authTokens[tokenHash]
		privacyMode := s.authTokenPrivacy[tokenHash]
		s.authTokensMux.RUnlock()
		if !exists || (expiresAt > 0 && time.Now().UnixMilli() > expiresAt) {
			RespondErrorMsg(c, http.StatusUnauthorized, "API Token 已失效")
			c.Abort()
			return
		}

		releaseTokenSlot, activeConns, maxConns, acquired := s.prepareAPIIdentity(c, tokenHash, identity.AuthTokenID, privacyMode)
		if !acquired {
			RespondErrorWithData(c, http.StatusTooManyRequests, "Token concurrency limit exceeded", gin.H{
				"message": fmt.Sprintf("Token concurrency limit exceeded: %d active of %d limit", activeConns, maxConns),
				"type":    "rate_limit_error",
				"code":    "token_concurrency_exceeded",
			})
			c.Abort()
			return
		}
		defer releaseTokenSlot()

		c.Next()
	}
}

/**
 * @brief 取得令牌并发槽并绑定本次 HTTP 请求的认证身份。
 * @param c 请求上下文。
 * @param tokenHash 已验证的令牌哈希。
 * @param tokenID 已验证的令牌 ID。
 * @param privacyMode 同次验证读出的令牌隐私模式。
 * @return 释放并发槽的函数，获取失败时为 nil。
 * @return 当前请求数。
 * @return 配置的并发上限，零表示不限。
 * @return 取得并发槽时为 true。
 */
func (s *AuthService) prepareAPIIdentity(c *gin.Context, tokenHash string, tokenID int64, privacyMode string) (func(), int, int, bool) {
	release, activeConns, maxConns, ok := s.acquireTokenConcurrencySlot(tokenHash)
	if !ok {
		return nil, activeConns, maxConns, false
	}
	s.attachAPIIdentity(c, tokenHash, tokenID, privacyMode)
	return release, activeConns, maxConns, true
}

/**
 * @brief 将已通过认证的身份和隐私策略固定到本次请求。
 * @param c 请求上下文。
 * @param tokenHash 已验证的令牌哈希。
 * @param tokenID 已验证的令牌 ID。
 * @param privacyMode 同次验证读出的令牌隐私模式。
 * @note 异步登记最近使用时间。
 */
func (s *AuthService) attachAPIIdentity(c *gin.Context, tokenHash string, tokenID int64, privacyMode string) {
	c.Set("token_hash", tokenHash)
	c.Set(tokenPrivacyModeContextKey, privacyMode)
	if tokenID > 0 {
		c.Set("token_id", tokenID)
	}
	select {
	case s.lastUsedCh <- tokenHash:
	default:
	}
}

/**
 * @brief 认证身份绑定的令牌隐私模式快照。
 */
const tokenPrivacyModeContextKey = "token_privacy_mode"

/**
 * @brief 获取请求通过认证时固定的令牌隐私模式。
 * @param c 请求上下文。
 * @return 认证时的覆盖值，未绑定覆盖时为空。
 */
func (*AuthService) tokenPrivacyModeFromGin(c *gin.Context) string {
	return c.GetString(tokenPrivacyModeContextKey)
}

/**
 * @brief 在同一缓存快照中解析令牌身份、过期时间和隐私策略。
 * @param token 客户端提交的令牌明文或哈希。
 * @return 令牌哈希。
 * @return 过期 Unix 毫秒，零表示不过期。
 * @return 令牌 ID，查无令牌时为零。
 * @return 令牌隐私模式，空值遵循全局设置。
 * @return 找到令牌时为 true，调用方仍需验证过期时间。
 */
func (s *AuthService) resolveAuthToken(token string) (tokenHash string, expiresAt, tokenID int64, privacyMode string, exists bool) {
	s.authTokensMux.RLock()
	defer s.authTokensMux.RUnlock()

	tokenHash = token
	expiresAt, exists = s.authTokens[tokenHash]
	if !exists {
		tokenHash = model.HashToken(token)
		expiresAt, exists = s.authTokens[tokenHash]
	}
	if exists {
		tokenID = s.authTokenIDs[tokenHash]
		privacyMode = s.authTokenPrivacy[tokenHash]
	}
	return tokenHash, expiresAt, tokenID, privacyMode, exists
}

/**
 * @brief 复核长连接绑定的令牌是否仍可用。
 * @param tokenHash 连接持有的令牌哈希。
 * @return 令牌存在且未过期时为 true，查不到或刷新失败时返回 false。
 */
func (s *AuthService) IsTokenActive(tokenHash string) bool {
	_, active := s.activeTokenPrivacyMode(tokenHash)
	return active
}

/**
 * @brief 复核长连接绑定的令牌并读取同一认证快照中的隐私模式。
 * @param tokenHash 连接持有的令牌哈希。
 * @return 有效令牌的隐私模式，查不到或无覆盖时为空。
 * @return 令牌存在且未过期时为 true，查不到或刷新失败时返回 false。
 */
func (s *AuthService) activeTokenPrivacyMode(tokenHash string) (string, bool) {
	if strings.TrimSpace(tokenHash) == "" {
		return "", false
	}
	if err := s.refreshAuthTokensIfStale(); err != nil {
		return "", false
	}
	s.authTokensMux.RLock()
	expiresAt, exists := s.authTokens[tokenHash]
	mode := s.authTokenPrivacy[tokenHash]
	s.authTokensMux.RUnlock()
	if !exists || (expiresAt > 0 && time.Now().UnixMilli() > expiresAt) {
		return "", false
	}
	return mode, true
}

// RequireAPIAuth API 认证中间件（代理 API 使用）
// [FIX] 2025-12: 添加过期时间校验，支持懒惰剔除过期令牌
func (s *AuthService) RequireAPIAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := s.refreshAuthTokensIfStale(); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "authorization backend unavailable"})
			c.Abort()
			return
		}
		// 未配置认证令牌时，默认全部返回 401（不允许公开访问）
		s.authTokensMux.RLock()
		tokenCount := len(s.authTokens)
		s.authTokensMux.RUnlock()

		if tokenCount == 0 {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid or missing authorization"})
			c.Abort()
			return
		}

		var token string
		var tokenFound bool

		// 检查 Authorization 头（Bearer token）
		authHeader := c.GetHeader("Authorization")
		if authHeader != "" {
			const prefix = "Bearer "
			if after, ok := strings.CutPrefix(authHeader, prefix); ok {
				token = after
				tokenFound = true
			}
		}

		// 检查 X-API-Key 头
		if !tokenFound {
			apiKey := c.GetHeader("X-API-Key")
			if apiKey != "" {
				token = apiKey
				tokenFound = true
			}
		}

		// 检查 x-goog-api-key 头（Google API格式）
		if !tokenFound {
			googAPIKey := c.GetHeader("x-goog-api-key")
			if googAPIKey != "" {
				token = googAPIKey
				tokenFound = true
			}
		}

		// 检查 URL 查询参数 key（Gemini API格式：?key=xxx）
		if !tokenFound {
			queryKey := c.Query("key")
			if queryKey != "" {
				token = queryKey
				tokenFound = true
			}
		}

		if !tokenFound {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid or missing authorization"})
			c.Abort()
			return
		}

		// 双路径验证：先尝试直接匹配（客户端发送的是hash值），再尝试SHA256匹配（客户端发送的是明文）
		tokenHash, expiresAt, tokenID, privacyMode, exists := s.resolveAuthToken(token)

		if !exists {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid or missing authorization"})
			c.Abort()
			return
		}

		// [FIX] 过期校验：expiresAt > 0 表示有过期时间，检查是否已过期
		if expiresAt > 0 && time.Now().UnixMilli() > expiresAt {
			// 懒惰剔除：过期时从内存中移除（避免下次还要检查）
			s.authTokensMux.Lock()
			delete(s.authTokens, tokenHash)
			delete(s.authTokenIDs, tokenHash)
			delete(s.authTokenHashes, tokenID)
			delete(s.authTokenModels, tokenHash)
			delete(s.authTokenChannels, tokenHash)
			delete(s.authTokenCostLimits, tokenHash)
			delete(s.authTokenMaxConns, tokenHash)
			delete(s.authTokenRPMLimits, tokenID)
			delete(s.authTokenPrivacy, tokenHash)
			s.authTokensMux.Unlock()
			if tokenID > 0 {
				if err := s.revokeWebSessions([]int64{tokenID}); err != nil {
					log.Printf("[WARN] 撤销过期 API Token 的 Web 会话失败: %v", err)
				}
			}

			c.JSON(http.StatusUnauthorized, gin.H{"error": "token expired"})
			c.Abort()
			return
		}

		if isResponsesWebsocketUpgradeRequest(c.Request) {
			s.attachAPIIdentity(c, tokenHash, tokenID, privacyMode)
			c.Next()
			return
		}

		releaseTokenSlot, activeConns, maxConns, acquired := s.prepareAPIIdentity(c, tokenHash, tokenID, privacyMode)
		if !acquired {
			c.JSON(http.StatusTooManyRequests, gin.H{
				"error": gin.H{
					"message": fmt.Sprintf("Token concurrency limit exceeded: %d active of %d limit", activeConns, maxConns),
					"type":    "rate_limit_error",
					"code":    "token_concurrency_exceeded",
				},
			})
			c.Abort()
			return
		}
		defer releaseTokenSlot()

		c.Next()
	}
}

// ============================================================================
// 登录/登出处理
// ============================================================================

// adminLoginRateKey shares the login budget within an IPv6 /64 while keeping
// IPv4 clients separate. Logging continues to use the original client IP.
func adminLoginRateKey(clientIP string) string {
	if addr, err := netip.ParseAddr(clientIP); err == nil {
		addr = addr.Unmap()
		if addr.Is6() {
			clientIP = netip.PrefixFrom(addr.WithZone(""), 64).Masked().String()
		} else {
			clientIP = addr.String()
		}
	}
	return "admin:" + clientIP
}

/**
 * @brief 校验登录凭据，管理员启用两步验证时须通过验码才能签发会话。
 * @param c 管理员或 API Token 登录请求
 */
func (s *AuthService) HandleLogin(c *gin.Context) {
	clientIP := c.ClientIP()

	var req struct {
		Mode     model.WebRole `json:"mode" binding:"required"`
		Password string        `json:"password"`
		Code     string        `json:"code"`
		Token    string        `json:"token"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "Invalid request format")
		return
	}

	var session model.WebSession
	switch req.Mode {
	case model.WebRoleAdmin:
		adminRateKey := adminLoginRateKey(clientIP)
		finish := s.loginRateLimiter.ReserveAttempt(adminRateKey)
		if finish == nil {
			lockoutTime := s.loginRateLimiter.GetLockoutTime(adminRateKey)
			if lockoutTime == 0 {
				RespondErrorMsg(c, http.StatusTooManyRequests, "Too many concurrent login attempts")
				return
			}
			RespondErrorWithData(c, http.StatusTooManyRequests, "Too many failed login attempts", gin.H{
				"message":         fmt.Sprintf("Account locked for %d seconds. Please try again later.", lockoutTime),
				"lockout_seconds": lockoutTime,
			})
			return
		}
		if err := bcrypt.CompareHashAndPassword(s.passwordHash, []byte(req.Password)); err != nil {
			finish(true)
			attemptCount := s.loginRateLimiter.GetAttemptCount(adminRateKey)
			log.Printf("[WARN] 登录失败: IP=%s, 尝试次数=%d/5", clientIP, attemptCount)
			RespondErrorMsg(c, http.StatusUnauthorized, "Invalid credentials")
			return
		}
		s.totpMu.Lock()
		defer s.totpMu.Unlock()
		verified, invalidCode := s.verifyAdminTOTP(c, strings.TrimSpace(req.Code))
		if !verified {
			finish(invalidCode)
			return
		}
		s.loginRateLimiter.RecordSuccess(adminRateKey)
		finish(false)
		s.issueAdminSession(c, "")
		return
	case model.WebRoleAPIToken:
		if !s.apiTokenLoginEnabled {
			RespondErrorMsg(c, http.StatusForbidden, "未开启API Token登陆，请联系管理员")
			return
		}
		if err := s.refreshAuthTokensIfStale(); err != nil {
			RespondErrorMsg(c, http.StatusServiceUnavailable, "authorization backend unavailable")
			return
		}
		_, expiresAt, tokenID, _, exists := s.resolveAuthToken(strings.TrimSpace(req.Token))
		if !exists || tokenID <= 0 || (expiresAt > 0 && time.Now().UnixMilli() > expiresAt) {
			RespondErrorMsg(c, http.StatusUnauthorized, "Invalid credentials")
			return
		}
		allowed, retryAfter := s.apiTokenSessionLimiter.allow(tokenID)
		if !allowed {
			retryAfterSeconds := int((retryAfter + time.Second - 1) / time.Second)
			c.Header("Retry-After", fmt.Sprintf("%d", retryAfterSeconds))
			RespondErrorWithData(c, http.StatusTooManyRequests, "Too many API Token web sessions", gin.H{
				"message":             fmt.Sprintf("API Token web session limit exceeded. Please retry in %d seconds.", retryAfterSeconds),
				"retry_after_seconds": retryAfterSeconds,
			})
			return
		}
		session.Role = model.WebRoleAPIToken
		session.AuthTokenID = tokenID
	default:
		RespondErrorMsg(c, http.StatusBadRequest, "Invalid request format")
		return
	}

	// 切换为只读身份时，浏览器不再保留管理员刷新凭据。
	c.SetCookie(refreshCookie, "", -1, "/refresh", "", false, true)
	token, err := s.generateToken()
	if err != nil {
		log.Printf("[ERROR] 令牌生成失败: %v", err)
		RespondErrorMsg(c, http.StatusInternalServerError, "internal error")
		return
	}
	expiry := time.Now().Add(config.TokenExpiry)
	session.ExpiresAt = expiry

	// [INFO] 安全修复：存储tokenHash而非明文(2025-12)
	tokenHash := model.HashToken(token)

	// 存储TokenHash到内存
	s.tokensMux.Lock()
	session.TokenHash = tokenHash
	s.validTokens[tokenHash] = session
	s.tokensMux.Unlock()

	// [INFO] 修复：同步写入数据库（SQLite本地写入极快，微秒级，无需异步）
	// 原因：异步goroutine未受控，关机时可能写入已关闭的连接
	// [FIX] P0-4: 使用 defer cancel() 防止 context 泄漏
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := s.store.CreateWebSession(ctx, token, session); err != nil {
		log.Printf("[WARN] 保存 Web 会话到数据库失败: %v", err)
		// 注意：内存中的token仍然有效，下次重启会丢失此会话
	}

	log.Printf("[INFO] 登录成功: IP=%s", clientIP)

	// 返回明文Token给客户端（前端存储到localStorage）
	RespondJSON(c, http.StatusOK, gin.H{
		"token":     token,                             // 明文token返回给客户端
		"expiresIn": int(config.TokenExpiry.Seconds()), // 秒数
		"role":      session.Role,
	})
}

/**
 * @brief 退出当前浏览器；即使访问凭据已过期也可用刷新凭据吊销整族。
 * @param c 携带访问凭据或刷新 Cookie 的请求
 */
func (s *AuthService) HandleLogout(c *gin.Context) {
	token, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
	if !ok {
		token = ""
	}
	raw, _ := c.Cookie(refreshCookie)
	useRefresh := raw != "" && c.GetHeader("X-CCLoad-Refresh") == "1"
	if useRefresh {
		token = raw
	}
	if token != "" {
		ctx := c.Request.Context()
		session, ok, err := s.store.GetWebSession(ctx, token)
		if err == nil && ok && session.FamilyID != "" {
			err = s.revokeAdminSessions(ctx, session.FamilyID)
		} else if err == nil {
			err = s.store.DeleteWebSession(ctx, token)
			if err == nil {
				s.deleteWebSession(model.HashToken(token))
			}
		}
		if err != nil {
			RespondErrorMsg(c, 503, "authorization backend unavailable")
			return
		}
	}
	if useRefresh {
		c.SetCookie(refreshCookie, "", -1, "/refresh", "", false, true)
	}
	RespondJSON(c, http.StatusOK, gin.H{"message": "已登出"})
}

// ============================================================================
// API令牌热更新
// ============================================================================

// ReloadAuthTokens 从数据库重新加载API访问令牌
// 用于CRUD操作后立即生效，无需重启服务
// [FIX] 2025-12: 同时加载过期时间，支持懒惰过期校验
func (s *AuthService) ReloadAuthTokens() error {
	s.authTokensRefreshMu.Lock()
	defer s.authTokensRefreshMu.Unlock()
	return s.reloadAuthTokensAndRecordStateLocked()
}

func (s *AuthService) reloadAuthTokensAndRecordStateLocked() error {
	err := s.reloadAuthTokensLocked()
	if err != nil {
		// 数据库中的权限可能已经变化。旧快照即使刚加载过也不能继续被信任。
		s.authTokensReloadAt.Store(0)
		s.authTokensReloadErr = err
		s.authTokensNextRetry = time.Now().Add(time.Second)
		return err
	}
	s.authTokensReloadErr = nil
	s.authTokensNextRetry = time.Time{}
	return nil
}

/**
 * @brief 读取令牌描述，作为流量统计中的令牌名称
 * @param tokenID 认证令牌 ID
 * @return 令牌描述；未知令牌返回空串
 * @note 并发安全；返回值不含令牌明文或哈希
 */
func (s *AuthService) TokenName(tokenID int64) string {
	s.authTokensMux.RLock()
	defer s.authTokensMux.RUnlock()
	return s.authTokenNames[tokenID]
}

/**
 * @brief 读取活动令牌并原子替换访问策略和使用限额快照。
 * @return 读取、校验或撤销会话失败时返回错误，否则为 nil。
 * @note 调用方持有 authTokensRefreshMu。
 */
func (s *AuthService) reloadAuthTokensLocked() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tokens, err := s.store.ListActiveAuthTokens(ctx)
	if err != nil {
		return fmt.Errorf("reload auth tokens: %w", err)
	}
	periodNow := time.Now()

	// 构建新的令牌映射（存储过期时间而非bool）
	newTokens := make(map[string]int64, len(tokens))
	newTokenIDs := make(map[string]int64, len(tokens))
	newTokenHashes := make(map[int64]string, len(tokens))
	newTokenNames := make(map[int64]string, len(tokens))
	newTokenModels := make(map[string]model.ModelRestriction, len(tokens))
	newTokenChannels := make(map[string]model.ChannelRestriction, len(tokens))
	newTokenCostLimits := make(map[string]tokenCostLimit, len(tokens))
	newTokenMaxConns := make(map[string]int, len(tokens))
	newTokenRPMLimits := make(map[int64]int, len(tokens))
	newTokenPrivacy := make(map[string]string)
	for _, t := range tokens {
		if err := t.ValidateUsageLimits(); err != nil {
			return fmt.Errorf("invalid auth token %d: %w", t.ID, err)
		}
		// ExpiresAt: nil → 0 (永不过期), *int64 → Unix毫秒
		var expiresAt int64
		if t.ExpiresAt != nil {
			expiresAt = *t.ExpiresAt
		}
		newTokens[t.Token] = expiresAt
		newTokenIDs[t.Token] = t.ID
		newTokenHashes[t.ID] = t.Token
		newTokenNames[t.ID] = t.Description
		if t.PrivacyMode != model.TokenPrivacyModeInherit {
			newTokenPrivacy[t.Token] = t.PrivacyMode
		}
		modelRestriction, err := model.NewModelRestriction(t.ModelRestrictionMode, t.AllowedModels)
		if err != nil {
			return fmt.Errorf("invalid auth token %d: %w", t.ID, err)
		}
		if modelRestriction.Restricted() {
			newTokenModels[t.Token] = modelRestriction
		}
		channelRestriction, err := t.ChannelRestriction()
		if err != nil {
			return fmt.Errorf("invalid auth token %d: %w", t.ID, err)
		}
		if channelRestriction.Restricted() {
			newTokenChannels[t.Token] = channelRestriction
		}
		// 费用限额：只为“有限额”的令牌维护状态（避免无谓内存占用）
		if t.HasCostLimit() {
			dailyUsed, monthlyUsed := t.CurrentPeriodCostUsed(periodNow)
			dayStart, monthStart := model.AuthTokenCostPeriodStarts(periodNow)
			newTokenCostLimits[t.Token] = tokenCostLimit{
				usedMicroUSD:         t.CostUsedMicroUSD,
				limitMicroUSD:        t.CostLimitMicroUSD,
				dailyUsedMicroUSD:    dailyUsed,
				dailyLimitMicroUSD:   t.CostDailyLimitMicroUSD,
				dailyPeriodStart:     dayStart,
				monthlyUsedMicroUSD:  monthlyUsed,
				monthlyLimitMicroUSD: t.CostMonthlyLimitMicroUSD,
				monthlyPeriodStart:   monthStart,
			}
		}
		if t.RPMLimit > 0 {
			newTokenRPMLimits[t.ID] = t.RPMLimit
		}
		if t.MaxConcurrency > 0 {
			newTokenMaxConns[t.Token] = t.MaxConcurrency
		}
	}

	// 原子替换（避免读写竞争）
	s.authTokensMux.Lock()
	revokedTokenIDs := make([]int64, 0)
	now := time.Now().UnixMilli()
	for tokenID, oldHash := range s.authTokenHashes {
		newHash, active := newTokenHashes[tokenID]
		oldExpiresAt := s.authTokens[oldHash]
		if !active || newHash != oldHash || (oldExpiresAt > 0 && now > oldExpiresAt) {
			revokedTokenIDs = append(revokedTokenIDs, tokenID)
		}
	}
	// [FIX] P0-1: 防止 DB 滞后值覆盖内存实时累加。
	// AddCostToCache 只更新内存，DB 由 UpdateTokenStats 异步落盘；reload 读到的 DB used
	// 可能落后于内存累加。内存累加恒 ≥ 已落盘值，故取 max 保留未落盘的记账，避免限额被绕过。
	// （管理员清零额度应走专门接口同步清内存，不依赖 reload 路径。）
	for tok, lim := range newTokenCostLimits {
		old, ok := s.authTokenCostLimits[tok]
		if !ok {
			continue
		}
		if old.usedMicroUSD > lim.usedMicroUSD {
			lim.usedMicroUSD = old.usedMicroUSD
		}
		if old.dailyPeriodStart == lim.dailyPeriodStart && old.dailyUsedMicroUSD > lim.dailyUsedMicroUSD {
			lim.dailyUsedMicroUSD = old.dailyUsedMicroUSD
		}
		if old.monthlyPeriodStart == lim.monthlyPeriodStart && old.monthlyUsedMicroUSD > lim.monthlyUsedMicroUSD {
			lim.monthlyUsedMicroUSD = old.monthlyUsedMicroUSD
		}
		newTokenCostLimits[tok] = lim
	}
	s.authTokens = newTokens
	s.authTokenIDs = newTokenIDs
	s.authTokenHashes = newTokenHashes
	s.authTokenNames = newTokenNames
	s.authTokenModels = newTokenModels
	s.authTokenChannels = newTokenChannels
	s.authTokenCostLimits = newTokenCostLimits
	s.authTokenMaxConns = newTokenMaxConns
	s.authTokenRPMLimits = newTokenRPMLimits
	s.authTokenPrivacy = newTokenPrivacy
	s.authTokensMux.Unlock()
	s.authTokensReloadAt.Store(time.Now().UnixMilli())
	if err := s.revokeWebSessions(revokedTokenIDs); err != nil {
		return fmt.Errorf("revoke web sessions: %w", err)
	}

	return nil
}

func (s *AuthService) refreshAuthTokensIfStale() error {
	lastReload := s.authTokensReloadAt.Load()
	if lastReload > 0 && time.Since(time.UnixMilli(lastReload)) < authTokenReloadInterval {
		return nil
	}

	s.authTokensRefreshMu.Lock()
	defer s.authTokensRefreshMu.Unlock()
	lastReload = s.authTokensReloadAt.Load()
	if lastReload > 0 && time.Since(time.UnixMilli(lastReload)) < authTokenReloadInterval {
		return nil
	}
	if time.Now().Before(s.authTokensNextRetry) {
		return s.authTokensReloadErr
	}
	return s.reloadAuthTokensAndRecordStateLocked()
}

func (s *AuthService) revokeWebSessions(tokenIDs []int64) error {
	if len(tokenIDs) == 0 {
		return nil
	}
	revoked := make(map[int64]struct{}, len(tokenIDs))
	for _, tokenID := range tokenIDs {
		revoked[tokenID] = struct{}{}
	}

	s.tokensMux.Lock()
	revokedSessionHashes := make([]string, 0)
	for tokenHash, session := range s.validTokens {
		if _, ok := revoked[session.AuthTokenID]; ok {
			delete(s.validTokens, tokenHash)
			revokedSessionHashes = append(revokedSessionHashes, tokenHash)
		}
	}
	s.tokensMux.Unlock()
	s.notifyWebSessionRevoked(revokedSessionHashes)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, tokenID := range tokenIDs {
		if err := s.store.DeleteWebSessionsByAuthTokenID(ctx, tokenID); err != nil {
			return err
		}
	}
	return nil
}

/**
 * @brief 取得当前令牌的模型限制快照。
 * @param tokenHash 认证令牌哈希。
 * @return 可并发读取的不可变策略，令牌未配置列表时返回零值。
 */
func (s *AuthService) getModelRestriction(tokenHash string) model.ModelRestriction {
	s.authTokensMux.RLock()
	restriction := s.authTokenModels[tokenHash]
	s.authTokensMux.RUnlock()
	return restriction
}

/**
 * @brief 以令牌模型访问策略过滤目录，保留候选模型顺序。
 * @param tokenHash 认证令牌哈希。
 * @param models 候选公开模型名。
 * @return 允许访问的模型，无限制时原样返回 models。
 */
func (s *AuthService) FilterAllowedModels(tokenHash string, models []string) []string {
	restriction := s.getModelRestriction(tokenHash)
	if !restriction.Restricted() || len(models) == 0 {
		return models
	}

	filtered := make([]string, 0, len(models))
	for _, name := range models {
		if restriction.Allows(name) {
			filtered = append(filtered, name)
		}
	}
	return filtered
}

/**
 * @brief 按照令牌的模型访问策略检查实际请求。
 * @param tokenHash 认证令牌哈希。
 * @param name 已解析的公开模型名。
 * @return 模型符合策略或令牌未配置限制时为 true。
 */
func (s *AuthService) IsModelAllowed(tokenHash, name string) bool {
	return s.getModelRestriction(tokenHash).Allows(name)
}

func (s *AuthService) getChannelRestriction(tokenHash string) (model.ChannelRestriction, bool) {
	s.authTokensMux.RLock()
	restriction, hasRestriction := s.authTokenChannels[tokenHash]
	s.authTokensMux.RUnlock()
	return restriction, hasRestriction
}

// FilterAllowedChannels 按 token 的渠道限制过滤候选渠道。
// 返回值 restricted 表示该 token 是否启用了渠道限制。
func (s *AuthService) FilterAllowedChannels(tokenHash string, channels []*model.Config) ([]*model.Config, bool) {
	restriction, hasRestriction := s.getChannelRestriction(tokenHash)
	if !hasRestriction || len(channels) == 0 {
		return channels, hasRestriction
	}

	filtered := make([]*model.Config, 0, len(channels))
	for _, cfg := range channels {
		if cfg == nil {
			continue
		}
		if restriction.Allows(cfg.ID) {
			filtered = append(filtered, cfg)
		}
	}
	return filtered, true
}

// IsChannelAllowed 检查令牌是否允许访问指定渠道
// 如果令牌没有渠道限制，返回 true
func (s *AuthService) IsChannelAllowed(tokenHash string, channelID int64) bool {
	restriction, hasRestriction := s.getChannelRestriction(tokenHash)
	if !hasRestriction {
		return true
	}
	return restriction.Allows(channelID)
}

func (s *AuthService) acquireTokenConcurrencySlot(tokenHash string) (release func(), active, limit int, ok bool) {
	if tokenHash == "" {
		return func() {}, 0, 0, true
	}

	s.authTokensMux.Lock()
	if s.authTokenActiveReqs == nil {
		s.authTokenActiveReqs = make(map[string]int)
	}

	current := s.authTokenActiveReqs[tokenHash]
	active = current + 1
	s.authTokenActiveReqs[tokenHash] = active
	limit = s.authTokenMaxConns[tokenHash]
	if limit > 0 && active > limit {
		if current <= 0 {
			delete(s.authTokenActiveReqs, tokenHash)
		} else {
			s.authTokenActiveReqs[tokenHash] = current
		}
		s.authTokensMux.Unlock()
		return nil, current, limit, false
	}
	s.authTokensMux.Unlock()

	return func() {
		s.authTokensMux.Lock()
		current := s.authTokenActiveReqs[tokenHash]
		if current <= 1 {
			delete(s.authTokenActiveReqs, tokenHash)
		} else {
			s.authTokenActiveReqs[tokenHash] = current - 1
		}
		s.authTokensMux.Unlock()
	}, active, limit, true
}

// IsCostLimitExceeded 检查令牌是否超过费用限额（微美元，整数比较）
// 若令牌无限额/未启用限额：exceeded=false 且 used/limit=0
func (s *AuthService) IsCostLimitExceeded(tokenHash string) (usedMicroUSD, limitMicroUSD int64, exceeded bool) {
	usedMicroUSD, limitMicroUSD, _, exceeded = s.costLimitState(tokenHash)
	return usedMicroUSD, limitMicroUSD, exceeded
}

func (s *AuthService) costLimitState(tokenHash string) (usedMicroUSD, limitMicroUSD int64, window string, exceeded bool) {
	s.authTokensMux.RLock()
	v, ok := s.authTokenCostLimits[tokenHash]
	s.authTokensMux.RUnlock()

	if !ok {
		return 0, 0, "", false
	}
	return v.applyPeriod(time.Now()).exceededWindow()
}

// AddCostToCache 原子更新令牌的已消耗费用缓存。
// completedAt 决定日/月周期归属，数据库更新由 UpdateTokenStats 异步处理。
func (s *AuthService) AddCostToCache(tokenHash string, deltaMicroUSD int64, completedAt time.Time) {
	if deltaMicroUSD <= 0 {
		return
	}

	s.authTokensMux.Lock()
	v, ok := s.authTokenCostLimits[tokenHash]
	if ok {
		s.authTokenCostLimits[tokenHash] = v.addCost(deltaMicroUSD, completedAt)
	}
	s.authTokensMux.Unlock()
}
