package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"ccLoad/internal/codebuddyauth"
	"ccLoad/internal/model"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

var codeBuddyChannelCreateMu sync.Mutex

func codeBuddyChannelBaseName(credential *codebuddyauth.Credential) string {
	identity := credential.Endpoint() + "/" + credential.UID + "/" + credential.EnterpriseID
	if credential.UID == "" {
		identity = credential.Endpoint() + "/" + credential.AccessToken
	}
	digest := sha256.Sum256([]byte(identity))
	label := "CodeBuddy"
	if credential.IsInternational() {
		label = "CodeBuddy-International"
	}
	if credential.Nickname != "" {
		label += "-" + credential.Nickname
	}
	return fmt.Sprintf("%s-%x", label, digest[:4])
}

func newCodeBuddyChannel(name, credential string) *model.Config {
	completionURL := codebuddyauth.CompletionsURL
	if parsed, err := codebuddyauth.ParseCredential([]byte(credential)); err == nil {
		completionURL = codebuddyauth.CompletionsURLForBaseURL(parsed.Endpoint())
	}
	return &model.Config{Name: name, AuthType: model.AuthTypeCodeBuddyOAuth, OAuthCredential: credential,
		URLs:                  model.ChannelURLs{{URL: completionURL, Exact: true, Protocols: []string{"openai"}}},
		ProtocolTransformMode: model.ProtocolTransformModeLocal, Enabled: true, CostMultiplier: 1}
}

func (s *Server) prepareCodeBuddyChannel(ctx context.Context, name, credential, proxyURL string) (*model.Config, error) {
	cfg := newCodeBuddyChannel(name, credential)
	cfg.ProxyURL = proxyURL
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	response, err := sortOAuthFetchModels(s.fetchCodeBuddyOAuthModels(ctx, cfg, ""))
	if err != nil {
		return nil, err
	}
	cfg.ModelEntries = response.Models
	return cfg, nil
}

/**
 * @brief 校验重新授权和签到记录写入属于同一站点、租户和账号。
 * @param a 原凭证。
 * @param b 当前凭证。
 * @return 有 UID 时比较账号，否则仅认可相同的访问令牌。
 */
func codeBuddyIdentityMatches(a, b *codebuddyauth.Credential) bool {
	if a.EnterpriseID != b.EnterpriseID || a.IsInternational() != b.IsInternational() || !codebuddyauth.SameProductSite(a.Endpoint(), b.Endpoint()) {
		return false
	}
	if a.UID != "" && b.UID != "" {
		return a.UID == b.UID
	}
	return a.AccessToken == b.AccessToken
}

/**
 * @brief 保存扫码登录或导入的 CodeBuddy 账号，同账号重新授权保留本地签到记录。
 * @param ctx 管理请求或登录任务上下文。
 * @param credential 待保存凭证，不接受外部文件内的领奖记录。
 * @param proxyURL 新建或恢复渠道使用的代理。
 * @return 成功保存的渠道，失败时为 nil。
 * @return 新建渠道时为 true。
 * @return 凭证编码、模型查询、并发更新或存储失败时返回错误。
 * @note 写入并失效渠道缓存，就地更新凭证内的调度信息。
 */
func (s *Server) commitCodeBuddyCredential(
	ctx context.Context,
	credential *codebuddyauth.Credential,
	proxyURL string,
) (*model.Config, bool, error) {
	copyCodeBuddySchedule(credential, &codebuddyauth.Credential{})
	codeBuddyChannelCreateMu.Lock()
	defer codeBuddyChannelCreateMu.Unlock()
	configs, err := s.store.ListConfigs(ctx)
	if err != nil {
		return nil, false, err
	}
	var cfg *model.Config
	for _, existing := range configs {
		if !existing.UsesCodeBuddyOAuth() {
			continue
		}
		stored, parseErr := codebuddyauth.ParseCredential([]byte(existing.OAuthCredential))
		if parseErr != nil || !codeBuddyIdentityMatches(stored, credential) {
			continue
		}
		copyCodeBuddySchedule(credential, stored)
		payload, err := credential.JSON()
		if err != nil {
			return nil, false, err
		}
		updated, updateErr := s.store.CompareAndSwapOAuthCredential(ctx, existing.ID, model.AuthTypeCodeBuddyOAuth, existing.OAuthCredential, payload)
		if updateErr != nil {
			return nil, false, updateErr
		}
		if !updated {
			return nil, false, errors.New("CodeBuddy credential changed concurrently; retry authorization")
		}
		cfg, err = reactivateReauthorizedChannel(ctx, s.store, existing.ID, proxyURL)
		if err != nil {
			return nil, false, err
		}
		break
	}
	created := cfg == nil
	if created {
		payload, err := credential.JSON()
		if err != nil {
			return nil, false, err
		}
		name := codeBuddyChannelBaseName(credential)
		cfg, err = s.prepareCodeBuddyChannel(ctx, uniqueChannelName(configs, name), payload, proxyURL)
		if err != nil {
			return nil, false, err
		}
		cfg, err = s.store.CreateConfig(ctx, cfg)
		if err != nil {
			return nil, false, err
		}
	}
	s.invalidateChannelRelatedCache(cfg.ID)
	s.InvalidateChannelListCache()
	return cfg, created, nil
}

func (s *Server) handleImportCodeBuddyCredential(c *gin.Context, baseURL string) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	raw, err := io.ReadAll(c.Request.Body)
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid CodeBuddy credential body")
		return
	}
	credential, err := codebuddyauth.ParseCredential(raw)
	if err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}
	proxyURL, err := normalizeChannelProxyURL(c.Query("proxy_url"))
	if err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(baseURL) != "" {
		if strings.TrimSpace(credential.BaseURL) == "" {
			credential.BaseURL = baseURL
			if err := credential.Normalize(); err != nil {
				RespondError(c, http.StatusBadRequest, err)
				return
			}
		} else if !codebuddyauth.SameProductSite(credential.Endpoint(), baseURL) {
			RespondErrorMsg(c, http.StatusBadRequest, "CodeBuddy credential belongs to a different edition")
			return
		}
	}
	cfg, created, err := s.commitCodeBuddyCredential(c.Request.Context(), credential, proxyURL)
	if err != nil {
		RespondError(c, http.StatusInternalServerError, err)
		return
	}
	RespondJSON(c, http.StatusOK, gin.H{"channel_id": cfg.ID, "channel_name": cfg.Name, "created": created})
}

// HandleImportCodeBuddyCredential imports a canonical or workbuddy credential.
func (s *Server) HandleImportCodeBuddyCredential(c *gin.Context) {
	s.handleImportCodeBuddyCredential(c, "")
}

// HandleImportCodeBuddyInternationalCredential imports an international CLI credential.
func (s *Server) HandleImportCodeBuddyInternationalCredential(c *gin.Context) {
	s.handleImportCodeBuddyCredential(c, codebuddyauth.InternationalBaseURL)
}

// HandleRefreshCodeBuddyCredential refreshes and persists a channel credential.
func (s *Server) HandleRefreshCodeBuddyCredential(c *gin.Context) {
	id, err := ParseInt64Param(c, "id")
	if err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}
	cfg, err := s.store.GetConfig(c.Request.Context(), id)
	if err != nil {
		RespondErrorMsg(c, http.StatusNotFound, "channel not found")
		return
	}
	if !cfg.UsesCodeBuddyOAuth() {
		RespondErrorMsg(c, http.StatusConflict, "channel does not use CodeBuddy OAuth")
		return
	}
	credential, err := s.codeBuddyCredentials.credential(c.Request.Context(), cfg, true, "")
	if err != nil {
		RespondError(c, http.StatusBadGateway, err)
		return
	}
	RespondJSON(c, http.StatusOK, gin.H{"oauth_credential": credential})
}

/**
 * @brief 仅为支持签到的 CodeBuddy 个人渠道返回凭证。
 * @param cfg 管理接口或调度器读取的渠道。
 * @return 两个地区的个人凭证；其他渠道或无效凭证返回 nil。
 */
func codeBuddyCheckinCredential(cfg *model.Config) *codebuddyauth.Credential {
	if !cfg.UsesCodeBuddyOAuth() {
		return nil
	}
	cred, err := codebuddyauth.ParseCredential([]byte(cfg.OAuthCredential))
	if err != nil || cred.EnterpriseID != "" {
		return nil
	}
	return cred
}

/**
 * @brief 只为个人渠道开放手动签到，拒绝时不刷新余额、不写签到日志。
 * @param c 包含渠道 ID 的管理请求。
 */
func (s *Server) HandleCodeBuddyCheckin(c *gin.Context) {
	id, err := ParseInt64Param(c, "id")
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid channel id")
		return
	}
	cfg, err := s.store.GetConfig(c.Request.Context(), id)
	if err != nil {
		RespondError(c, http.StatusNotFound, errOAuthUsageChannelNotFound)
		return
	}
	if codeBuddyCheckinCredential(cfg) == nil {
		RespondErrorMsg(c, http.StatusConflict, "unsupported")
		return
	}
	day := time.Now().In(providerCheckinLocation).Format(time.DateOnly)
	result, err := s.checkInCodeBuddy(c.Request.Context(), cfg, day)
	if err != nil {
		RespondErrorMsg(c, oauthUsageHTTPStatus(err), codeBuddyFailure(err))
		return
	}
	RespondJSON(c, http.StatusOK, result)
}

type codeBuddyLoginStatus struct {
	State       string `json:"state"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
	ChannelID   int64  `json:"channel_id,omitempty"`
	ChannelName string `json:"channel_name,omitempty"`
}
type codeBuddyLoginSession struct {
	owner    string
	status   codeBuddyLoginStatus
	cancel   context.CancelFunc
	finished time.Time
}
type codeBuddyOAuthManager struct {
	mu       sync.Mutex
	sessions map[string]*codeBuddyLoginSession
	server   *Server
	closed   bool
	wg       sync.WaitGroup
}

func (m *codeBuddyOAuthManager) close() {
	m.mu.Lock()
	m.closed = true
	for _, session := range m.sessions {
		session.cancel()
	}
	m.mu.Unlock()
	m.wg.Wait()
}

func (s *Server) handleStartCodeBuddyOAuth(c *gin.Context, baseURL string) {
	owner, ok := xaiAdminSessionHash(c)
	if !ok {
		RespondErrorMsg(c, http.StatusUnauthorized, "administrator session required")
		return
	}
	var request oauthLoginStartRequest
	if !bindOAuthLoginStart(c, &request) {
		return
	}
	options, err := s.oauthLoginOptions(request, false)
	if err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}
	service := *s.codeBuddyService
	service.Client = options.clientOr(service.Client)
	login, err := service.StartAt(c.Request.Context(), baseURL)
	if err != nil {
		RespondError(c, http.StatusBadGateway, err)
		return
	}
	m := s.codeBuddyOAuth
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		RespondErrorMsg(c, http.StatusServiceUnavailable, "CodeBuddy OAuth closed")
		return
	}
	for state, old := range m.sessions {
		if old.owner == owner && old.status.Status == "pending" {
			old.status.Status = "cancelled"
			old.finished = time.Now()
			old.cancel()
		}
		if !old.finished.IsZero() && time.Since(old.finished) > 2*time.Minute {
			delete(m.sessions, state)
		}
	}
	ctx, cancel := context.WithTimeout(s.baseCtx, codebuddyauth.LoginTTL)
	// The public state is independent of the upstream state and never leaks cookies.
	state := uuid.NewString()
	session := &codeBuddyLoginSession{owner: owner, status: codeBuddyLoginStatus{State: state, Status: "pending"}, cancel: cancel}
	m.sessions[state] = session
	m.wg.Add(1)
	m.mu.Unlock()
	go m.run(ctx, session, &service, login, options.proxyURL)
	RespondJSON(c, http.StatusOK, gin.H{"state": state, "url": login.URL, "status": "pending"})
}

// HandleStartCodeBuddyOAuth starts authorization owned by the current admin session.
func (s *Server) HandleStartCodeBuddyOAuth(c *gin.Context) {
	s.handleStartCodeBuddyOAuth(c, codebuddyauth.BaseURL)
}

// HandleStartCodeBuddyInternationalOAuth starts the international authorization flow.
func (s *Server) HandleStartCodeBuddyInternationalOAuth(c *gin.Context) {
	s.handleStartCodeBuddyOAuth(c, codebuddyauth.InternationalBaseURL)
}

func (m *codeBuddyOAuthManager) run(
	ctx context.Context,
	session *codeBuddyLoginSession,
	service *codebuddyauth.Service,
	login *codebuddyauth.Login,
	proxyURL string,
) {
	defer m.wg.Done()
	defer session.cancel()
	var credential *codebuddyauth.Credential
	var err error
	for ctx.Err() == nil {
		credential, err = service.Poll(ctx, login)
		if credential != nil || err != nil {
			break
		}
		sleepWithContext(ctx, 2*time.Second)
	}
	m.mu.Lock()
	if session.status.Status != "pending" {
		m.mu.Unlock()
		return
	}
	if ctx.Err() != nil {
		session.status.Status = "error"
		session.status.Error = "CodeBuddy authorization expired; start a new login"
		session.finished = time.Now()
		m.mu.Unlock()
		return
	}
	if err != nil {
		session.status.Status = "error"
		session.status.Error = err.Error()
		session.finished = time.Now()
		m.mu.Unlock()
		return
	}
	// Once committing, cancellation cannot report success while a channel is created.
	session.status.Status = "exchanging"
	m.mu.Unlock()
	cfg, _, err := m.server.commitCodeBuddyCredential(ctx, credential, proxyURL)
	m.mu.Lock()
	defer m.mu.Unlock()
	session.finished = time.Now()
	if err != nil {
		session.status.Status = "error"
		session.status.Error = err.Error()
		return
	}
	session.status.Status, session.status.ChannelID, session.status.ChannelName = "complete", cfg.ID, cfg.Name
}

// HandleCodeBuddyOAuthStatus returns the current admin's authorization status.
func (s *Server) HandleCodeBuddyOAuthStatus(c *gin.Context) {
	owner, ok := xaiAdminSessionHash(c)
	m := s.codeBuddyOAuth
	m.mu.Lock()
	defer m.mu.Unlock()
	session := m.sessions[c.Query("state")]
	if !ok || session == nil || session.owner != owner {
		RespondErrorMsg(c, http.StatusNotFound, "CodeBuddy OAuth session not found")
		return
	}
	RespondJSON(c, http.StatusOK, session.status)
}

// HandleCancelCodeBuddyOAuth cancels a pending authorization owned by this admin.
func (s *Server) HandleCancelCodeBuddyOAuth(c *gin.Context) {
	owner, ok := xaiAdminSessionHash(c)
	var request struct {
		State string `json:"state"`
	}
	if c.ShouldBindJSON(&request) != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "state is required")
		return
	}
	m := s.codeBuddyOAuth
	m.mu.Lock()
	defer m.mu.Unlock()
	session := m.sessions[strings.TrimSpace(request.State)]
	if !ok || session == nil || session.owner != owner {
		RespondErrorMsg(c, http.StatusNotFound, "CodeBuddy OAuth session not found")
		return
	}
	if session.status.Status != "pending" {
		RespondErrorMsg(c, http.StatusConflict, "CodeBuddy OAuth is no longer pending")
		return
	}
	session.status.Status, session.finished = "cancelled", time.Now()
	session.cancel()
	RespondJSON(c, http.StatusOK, session.status)
}
