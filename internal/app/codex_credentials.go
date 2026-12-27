package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"ccLoad/internal/codexauth"
	"ccLoad/internal/model"
	"ccLoad/internal/oauthcost"
	"ccLoad/internal/storage"
	"ccLoad/internal/util"
	"ccLoad/internal/version"

	"golang.org/x/sync/singleflight"
)

const (
	// codexCredentialRefreshLead refreshes a day early: Codex access tokens can be
	// invalidated before their nominal expiry, and a failed early refresh still
	// leaves a usable token (CLIProxyAPI uses 24h, raised to 96h in feb63984).
	codexCredentialRefreshLead = 24 * time.Hour
	// codexCredentialRefreshRetryBackoff spaces early refresh retries after a
	// failure; without it every request inside the lead would hit the token
	// endpoint. Refreshes forced by a 401 are not limited.
	codexCredentialRefreshRetryBackoff = 5 * time.Minute
	// codexCredentialExpirySkew treats a token this close to expiry as unusable
	// when validating an import; early refresh is left to request time.
	codexCredentialExpirySkew = 5 * time.Minute
	codexVersion              = codexauth.DefaultClientVersion
	codexOriginator           = codexauth.DefaultOriginator
	codexUserAgent            = codexauth.DefaultUserAgent
)

// codexHTTPForwardHeaders are the request-scoped headers native Codex sends on
// HTTP /responses (rust-v0.157.1). Attestation and residency are omitted: they
// vouch for the client's own ChatGPT account, not the channel account.
var codexHTTPForwardHeaders = []string{
	"X-Codex-Beta-Features",
	"Version",
	"X-Codex-Turn-State",
	"X-Codex-Turn-Metadata",
	"X-Client-Request-Id",
	"X-Codex-Window-Id",
	"X-Codex-Parent-Thread-Id",
	"X-OpenAI-Subagent",
	"X-OpenAI-Memgen-Request",
	codexResponsesLiteHeader,
	"User-Agent",
	"Session-Id",
	"Thread-Id",
	"Originator",
}

type codexCredentialManager struct {
	mu               sync.RWMutex
	entries          map[int64]*codexauth.Credential
	refreshes        singleflight.Group
	refreshTracker   *oauthCredentialRefreshTracker
	service          *codexauth.Service
	store            storage.Store
	clientFor        func(*model.Config) *http.Client
	invalidateConfig func(int64)
	now              func() time.Time
	passiveLocks     [64]sync.Mutex
	passiveSamples   map[int64]map[string]time.Time
	// refreshBackoff holds, per channel, the access token whose early refresh
	// failed or returned a token still inside the lead, and when it may be
	// retried. Guarded by mu.
	refreshBackoff map[int64]codexRefreshBackoff
}

/**
 * @brief 记录提前刷新退避或已明确拒绝的 grant
 */
type codexRefreshBackoff struct {
	accessToken          string    ///< 最近提前刷新失败或寿命不足的 access token
	until                time.Time ///< 可再次提前刷新的时间
	rejectedRefreshToken string    ///< 已明确拒绝的 grant，不随 access token 到期重试
	terminalError        error     ///< 需要重新授权的原因
}

// codexCredentialRefreshError keeps the exact persisted credential snapshot
// used by a failed refresh. Runtime rejection handling can then disable that
// snapshot atomically without touching a concurrently reauthorized channel.
type codexCredentialRefreshError struct {
	cause      error
	authType   string
	credential string
}

func (e *codexCredentialRefreshError) Error() string {
	if e == nil || e.cause == nil {
		return "Codex credential refresh failed"
	}
	return e.cause.Error()
}

func (e *codexCredentialRefreshError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func newCodexCredentialRefreshError(cfg *model.Config, cause error) error {
	if cause == nil {
		return nil
	}
	if cfg == nil {
		return cause
	}
	return &codexCredentialRefreshError{
		cause: cause, authType: cfg.GetAuthType(), credential: cfg.OAuthCredential,
	}
}

type codexPassiveUsageUpdate struct {
	AccountID   string
	SourceEpoch *time.Time
	Windows     []codexauth.PassiveUsageWindow
	SampledAt   string
	// ReplaceScopes marks complete upstream groups; windows missing from one
	// such group are stale and may be removed during the merge.
	ReplaceScopes []string
}

func newCodexCredentialManager(
	service *codexauth.Service,
	store storage.Store,
	clientFor func(*model.Config) *http.Client,
	invalidate func(int64),
) *codexCredentialManager {
	return &codexCredentialManager{
		entries: make(map[int64]*codexauth.Credential), service: service,
		store: store, clientFor: clientFor, invalidateConfig: invalidate, now: time.Now,
		passiveSamples: make(map[int64]map[string]time.Time),
	}
}

func (m *codexCredentialManager) credential(ctx context.Context, cfg *model.Config, forceRefresh bool) (*codexauth.Credential, error) {
	return m.credentialForRejectedAccessToken(ctx, cfg, forceRefresh, "")
}

func (m *codexCredentialManager) credentialAfterUnauthorized(ctx context.Context, cfg *model.Config, rejectedAccessToken string) (*codexauth.Credential, error) {
	if rejectedAccessToken == "" {
		return nil, errors.New("codex rejected access token is required")
	}
	return m.credentialForRejectedAccessToken(ctx, cfg, true, rejectedAccessToken)
}

/**
 * @brief 按当前凭据加载或刷新 access token，合并并发刷新和迟到拒绝
 * @param ctx 等待上下文；取消不撤销共享刷新
 * @param cfg 已选择的渠道配置
 * @param forceRefresh 是否由管理操作或真实拒绝强制刷新
 * @param rejectedAccessToken 实际被拒绝的 access token，无拒绝时为空
 * @return 可用于实际推理验证的凭据；明确终态且已到期时返回 nil
 * @return 刷新或存储错误；不确定结果保留旧 access token 供上游验证
 * @note 刷新由服务器生命周期持有，网络交换前通过权威存储 claim 防止 grant 重放。
 */
func (m *codexCredentialManager) credentialForRejectedAccessToken(
	ctx context.Context,
	cfg *model.Config,
	forceRefresh bool,
	rejectedAccessToken string,
) (*codexauth.Credential, error) {
	if !cfg.UsesCodexOAuth() {
		return nil, errors.New("codex credential manager is unavailable")
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	credential, err := m.cachedOrParse(cfg)
	if err != nil {
		return nil, err
	}
	if credential.IsPersonalAccessToken() {
		if forceRefresh {
			return cloneCodexCredential(credential), newCodexCredentialRefreshError(
				cfg, codexauth.ErrPersonalAccessTokenCannotRefresh,
			)
		}
		return cloneCodexCredential(credential), nil
	}
	needsRefresh, err := credential.NeedsRefresh(m.now(), codexCredentialRefreshLead)
	if err != nil {
		return nil, err
	}
	if !forceRefresh && (!needsRefresh || m.earlyRefreshBackingOff(cfg.ID, credential)) {
		return cloneCodexCredential(credential), nil
	}
	forcedAccessToken := credential.AccessToken
	if rejectedAccessToken != "" {
		forcedAccessToken = rejectedAccessToken
	}
	resultCh := m.refreshes.DoChan(oauthCredentialRefreshSingleflightKey(cfg.ID, forcedAccessToken, true), func() (any, error) {
		var refreshCtx context.Context
		if m.refreshTracker != nil {
			trackedCtx, done, beginErr := m.refreshTracker.begin()
			if beginErr != nil {
				return nil, beginErr
			}
			defer done()
			refreshCtx = trackedCtx
		} else {
			refreshCtx = context.WithoutCancel(ctx)
		}
		currentCfg, getErr := m.store.GetConfig(refreshCtx, cfg.ID)
		if getErr != nil {
			return nil, fmt.Errorf("reload Codex credential before refresh: %w", getErr)
		}
		current, parseErr := codexauth.ParseCredential([]byte(currentCfg.OAuthCredential))
		if parseErr != nil {
			return nil, fmt.Errorf("parse Codex credential for channel %d: %w", currentCfg.ID, parseErr)
		}
		if current.AccessToken != forcedAccessToken || current.RefreshToken != credential.RefreshToken {
			m.cache(currentCfg.ID, current)
			return oauthCredentialRefreshRedirect{}, nil
		}
		if terminalErr := m.rejectedRefreshError(currentCfg.ID, current.RefreshToken); terminalErr != nil {
			return nil, newCodexCredentialRefreshError(currentCfg, terminalErr)
		}
		service := *m.service
		if m.clientFor != nil {
			service.Client = m.clientFor(currentCfg)
		}
		refreshed, refreshErr := service.Refresh(refreshCtx, current.RefreshToken, m.store)
		if refreshErr != nil {
			winnerCfg, winnerErr := m.store.GetConfig(refreshCtx, currentCfg.ID)
			if errors.Is(winnerErr, model.ErrChannelNotFound) {
				return nil, winnerErr
			}
			if winnerErr == nil && winnerCfg.OAuthCredential != currentCfg.OAuthCredential && winnerCfg.UsesCodexOAuth() {
				winner, parseWinnerErr := codexauth.ParseCredential([]byte(winnerCfg.OAuthCredential))
				if parseWinnerErr == nil &&
					(winner.AccessToken != current.AccessToken || winner.RefreshToken != current.RefreshToken) {
					m.cache(currentCfg.ID, winner)
					return cloneCodexCredential(winner), nil
				}
			}
			if codexauth.IsTerminalRefreshError(refreshErr) {
				m.mu.Lock()
				if m.refreshBackoff == nil {
					m.refreshBackoff = make(map[int64]codexRefreshBackoff)
				}
				m.refreshBackoff[currentCfg.ID] = codexRefreshBackoff{
					rejectedRefreshToken: current.RefreshToken, terminalError: refreshErr,
				}
				m.mu.Unlock()
				if m.invalidateConfig != nil {
					m.invalidateConfig(currentCfg.ID)
				}
			} else if !codexauth.IsRefreshOutcomeUnknown(refreshErr) {
				m.backOffEarlyRefresh(currentCfg.ID, current.AccessToken)
			}
			return nil, newCodexCredentialRefreshError(
				currentCfg,
				fmt.Errorf("refresh Codex credential for channel %d: %w", currentCfg.ID, refreshErr),
			)
		}
		persisted, persistErr := m.persistRefreshResult(refreshCtx, currentCfg, current, refreshed)
		// A token issued with less life than the lead would otherwise be
		// refreshed again on every request.
		if persistErr == nil {
			if due, dueErr := persisted.NeedsRefresh(m.now(), codexCredentialRefreshLead); dueErr == nil && due {
				m.backOffEarlyRefresh(currentCfg.ID, persisted.AccessToken)
			}
		}
		return persisted, persistErr
	})
	var result singleflight.Result
	select {
	case result = <-resultCh:
	case <-ctx.Done():
		return cloneCodexCredential(credential), ctx.Err()
	}
	if result.Err != nil {
		// Early refresh and a real 401 may share the same singleflight result.
		// Only the caller whose access token is still usable can ignore a
		// terminal renewal error; a forced refresh must retain the failure.
		if codexauth.IsTerminalRefreshError(result.Err) {
			if expiresAt, expiryErr := credential.Expiry(); expiryErr != nil || !expiresAt.After(m.now()) {
				return nil, result.Err
			}
			if !forceRefresh {
				return cloneCodexCredential(credential), nil
			}
		}
		return cloneCodexCredential(credential), result.Err
	}
	if _, redirected := result.Val.(oauthCredentialRefreshRedirect); redirected {
		winner, winnerErr := m.cachedOrParse(cfg)
		if winnerErr != nil {
			return nil, winnerErr
		}
		if rejectedAccessToken != "" {
			return cloneCodexCredential(winner), nil
		}
		return m.credentialForRejectedAccessToken(ctx, cfg, false, "")
	}
	return result.Val.(*codexauth.Credential), nil
}

func (m *codexCredentialManager) persistRefreshResult(
	ctx context.Context,
	cfg *model.Config,
	refreshedFrom *codexauth.Credential,
	refreshed *codexauth.Credential,
) (*codexauth.Credential, error) {
	currentCfg := cfg
	current := refreshedFrom
	for {
		if current.AccessToken != refreshedFrom.AccessToken || current.RefreshToken != refreshedFrom.RefreshToken {
			m.cache(currentCfg.ID, current)
			return cloneCodexCredential(current), nil
		}
		merged, err := current.MergeRefresh(refreshed, m.now())
		if err != nil {
			return nil, err
		}
		payload, err := merged.JSON()
		if err != nil {
			return nil, err
		}
		updated, err := m.store.CompareAndSwapOAuthCredential(
			ctx, currentCfg.ID, model.AuthTypeCodexOAuth, currentCfg.OAuthCredential, payload,
		)
		if err != nil {
			return nil, err
		}
		if updated {
			if m.invalidateConfig != nil {
				m.invalidateConfig(currentCfg.ID)
			}
			m.cache(currentCfg.ID, merged)
			return cloneCodexCredential(merged), nil
		}
		currentCfg, err = m.store.GetConfig(ctx, currentCfg.ID)
		if err != nil {
			return nil, fmt.Errorf("reload Codex credential after concurrent update: %w", err)
		}
		if !currentCfg.UsesCodexOAuth() {
			return nil, errors.New("codex credential changed provider during refresh persistence")
		}
		current, err = codexauth.ParseCredential([]byte(currentCfg.OAuthCredential))
		if err != nil {
			return nil, fmt.Errorf("parse Codex credential after concurrent update: %w", err)
		}
	}
}

// earlyRefreshBackingOff reports whether a still-valid access token should be
// served without retrying a recent early refresh that failed or produced a
// token still inside the lead. Expired tokens always retry.
func (m *codexCredentialManager) earlyRefreshBackingOff(channelID int64, credential *codexauth.Credential) bool {
	now := m.now()
	if expiresAt, err := credential.Expiry(); err != nil || !expiresAt.After(now) {
		return false
	}
	m.mu.RLock()
	backoff, ok := m.refreshBackoff[channelID]
	m.mu.RUnlock()
	return ok && backoff.accessToken == credential.AccessToken && now.Before(backoff.until)
}

/**
 * @brief 查询当前 grant 的不可重放错误
 * @param channelID 渠道 ID
 * @param refreshToken 当前渠道的刷新 token
 * @return 已明确拒绝的刷新错误；该 grant 未被阻止时返回 nil
 * @note 并发安全；更换 grant 后旧错误不适用。
 */
func (m *codexCredentialManager) rejectedRefreshError(channelID int64, refreshToken string) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	state := m.refreshBackoff[channelID]
	if state.rejectedRefreshToken != "" && state.rejectedRefreshToken == refreshToken {
		return state.terminalError
	}
	return nil
}

/**
 * @brief 仅为当前展示的 grant 提示恢复或重新授权
 * @param ctx 持久化刷新记录查询上下文
 * @param cfg 当前渠道配置
 * @return 当前 grant 被拒绝或结果不确定时返回 true
 * @return 凭据解析或持久化记录读取失败时返回错误
 * @note 旧 grant 的迟到错误不会标记重新授权后的凭据。
 */
func (m *codexCredentialManager) requiresReauthorization(ctx context.Context, cfg *model.Config) (bool, error) {
	if !cfg.UsesCodexOAuth() {
		return false, nil
	}
	credential, err := codexauth.ParseCredential([]byte(cfg.OAuthCredential))
	if err != nil {
		return false, err
	}
	if credential.IsPersonalAccessToken() {
		return false, nil
	}
	if m.rejectedRefreshError(cfg.ID, credential.RefreshToken) != nil {
		return true, nil
	}
	return codexauth.RefreshRecoveryRequired(ctx, m.store, codexauth.DefaultClientID, credential.RefreshToken)
}

func (m *codexCredentialManager) backOffEarlyRefresh(channelID int64, accessToken string) {
	m.mu.Lock()
	if m.refreshBackoff == nil {
		m.refreshBackoff = make(map[int64]codexRefreshBackoff)
	}
	m.refreshBackoff[channelID] = codexRefreshBackoff{
		accessToken: accessToken, until: m.now().Add(codexCredentialRefreshRetryBackoff),
	}
	m.mu.Unlock()
}

func (m *codexCredentialManager) cache(channelID int64, credential *codexauth.Credential) {
	m.mu.Lock()
	m.entries[channelID] = cloneCodexCredential(credential)
	m.mu.Unlock()
}

func (m *codexCredentialManager) cachedOrParse(cfg *model.Config) (*codexauth.Credential, error) {
	m.mu.RLock()
	credential := m.entries[cfg.ID]
	m.mu.RUnlock()
	if credential != nil {
		return cloneCodexCredential(credential), nil
	}
	parsed, err := codexauth.ParseCredential([]byte(cfg.OAuthCredential))
	if err != nil {
		return nil, fmt.Errorf("parse Codex credential for channel %d: %w", cfg.ID, err)
	}
	m.mu.Lock()
	if existing := m.entries[cfg.ID]; existing != nil {
		parsed = cloneCodexCredential(existing)
	} else {
		m.entries[cfg.ID] = cloneCodexCredential(parsed)
	}
	m.mu.Unlock()
	return parsed, nil
}

func (m *codexCredentialManager) invalidate(channelID int64) {
	m.mu.Lock()
	delete(m.entries, channelID)
	delete(m.passiveSamples, channelID)
	delete(m.refreshBackoff, channelID)
	m.mu.Unlock()
}

func (m *codexCredentialManager) invalidateCredentialCache(channelID int64) {
	m.mu.Lock()
	delete(m.entries, channelID)
	m.mu.Unlock()
}

func cloneCodexCredential(credential *codexauth.Credential) *codexauth.Credential {
	if credential == nil {
		return nil
	}
	clone := *credential
	clone.PassiveUsage = codexauth.ClonePassiveUsage(credential.PassiveUsage)
	clone.OAuthUsage = append([]byte(nil), credential.OAuthUsage...)
	clone.QuotaCostUsage = oauthcost.Clone(credential.QuotaCostUsage)
	clone.ModelManifest = credential.ModelManifest.Clone()
	return &clone
}

func (m *codexCredentialManager) updatePassiveUsage(
	ctx context.Context,
	cfg *model.Config,
	update codexPassiveUsageUpdate,
) (bool, error) {
	if !cfg.UsesCodexOAuth() {
		return false, errors.New("codex credential manager is unavailable")
	}
	if len(update.Windows) == 0 && len(update.ReplaceScopes) == 0 {
		return false, nil
	}
	updateTime, err := time.Parse(time.RFC3339, strings.TrimSpace(update.SampledAt))
	if err != nil {
		return false, errors.New("codex passive usage has invalid sample time")
	}
	usageLock := &m.passiveLocks[uint64(cfg.ID)%uint64(len(m.passiveLocks))]
	usageLock.Lock()
	defer usageLock.Unlock()
	// 完整作用域需要保留全部成员；过滤已见窗口会把它们误判为已删除。
	if len(update.ReplaceScopes) == 0 {
		update.Windows = m.observePassiveUsageWindows(cfg.ID, update.Windows, updateTime, false)
	}
	if len(update.Windows) == 0 && len(update.ReplaceScopes) == 0 {
		return false, nil
	}
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		currentCfg, err := m.store.GetConfig(ctx, cfg.ID)
		if err != nil {
			return false, fmt.Errorf("reload Codex passive usage: %w", err)
		}
		if !currentCfg.UsesCodexOAuth() {
			return false, errors.New("codex credential changed provider")
		}
		current, err := codexauth.ParseCredential([]byte(currentCfg.OAuthCredential))
		if err != nil {
			return false, fmt.Errorf("parse Codex passive usage: %w", err)
		}
		if updateTime.Before(current.QuotaCostUsage.EpochTime()) ||
			(update.SourceEpoch != nil && !update.SourceEpoch.Equal(current.QuotaCostUsage.EpochTime())) ||
			(update.AccountID != "" && update.AccountID != current.AccountID) {
			return false, nil
		}
		updatedCredential := *current
		var changed bool
		updatedCredential.PassiveUsage, changed = mergeCodexPassiveUsageWithScopes(
			current.PassiveUsage, update.Windows, updateTime, update.ReplaceScopes,
		)
		// ReplaceScopes only retires stale cost keys within the reported
		// groups. Other groups keep their last sample.
		partialCredential := updatedCredential
		partialCredential.PassiveUsage = &codexauth.PassiveUsage{
			Windows: append([]codexauth.PassiveUsageWindow(nil), update.Windows...),
		}
		nextQuotaCostUsage := oauthcost.ReconcilePartial(
			current.QuotaCostUsage, oauthQuotaSamples(codexPassiveUsageSummary(&partialCredential)), updateTime,
		)
		if len(update.ReplaceScopes) > 0 {
			nextQuotaCostUsage = pruneCodexPassiveQuotaCostUsage(
				nextQuotaCostUsage, current.PassiveUsage, update,
			)
		}
		quotaCostChanged := !reflect.DeepEqual(current.QuotaCostUsage, nextQuotaCostUsage)
		updatedCredential.QuotaCostUsage = nextQuotaCostUsage
		if !changed && !quotaCostChanged {
			// 数据库已包含本次采样，无需写入也可以记住去重水位。
			m.observePassiveUsageWindows(cfg.ID, update.Windows, updateTime, true)
			return false, nil
		}
		payload, err := updatedCredential.JSON()
		if err != nil {
			return false, err
		}
		updated, err := m.store.CompareAndSwapOAuthUsage(
			ctx, currentCfg.ID, model.AuthTypeCodexOAuth, currentCfg.OAuthCredential, payload,
		)
		if err != nil {
			return false, err
		}
		if !updated {
			if err := waitOAuthCASRetry(ctx, attempt); err != nil {
				return false, err
			}
			continue
		}
		// A concurrent token refresh may have committed and cached a newer
		// credential after this CAS. Dropping the cache is always safe; caching the
		// local snapshot here could resurrect the old access token in memory.
		m.observePassiveUsageWindows(cfg.ID, update.Windows, updateTime, true)
		m.invalidateCredentialCache(currentCfg.ID)
		return true, nil
	}
}

func (m *codexCredentialManager) observePassiveUsageWindows(
	channelID int64,
	windows []codexauth.PassiveUsageWindow,
	fallbackTime time.Time,
	remember bool,
) []codexauth.PassiveUsageWindow {
	m.mu.Lock()
	defer m.mu.Unlock()
	observed := m.passiveSamples[channelID]
	if observed == nil {
		observed = make(map[string]time.Time)
		m.passiveSamples[channelID] = observed
	}
	accepted := make([]codexauth.PassiveUsageWindow, 0, len(windows))
	for _, window := range windows {
		sampledAt, err := time.Parse(time.RFC3339, strings.TrimSpace(window.SampledAt))
		if err != nil {
			sampledAt = fallbackTime
			window.SampledAt = sampledAt.UTC().Format(time.RFC3339Nano)
		}
		key := codexPassiveUsageWindowKey(window)
		if previous, ok := observed[key]; ok && !sampledAt.After(previous) {
			continue
		}
		if remember {
			observed[key] = sampledAt
		}
		accepted = append(accepted, window)
	}
	return accepted
}

func mergeCodexPassiveUsageWithScopes(
	current *codexauth.PassiveUsage,
	windows []codexauth.PassiveUsageWindow,
	fallbackTime time.Time,
	replaceScopes []string,
) (*codexauth.PassiveUsage, bool) {
	usage := codexauth.ClonePassiveUsage(current)
	if usage == nil {
		usage = &codexauth.PassiveUsage{}
	}
	indexes := make(map[string]int, len(usage.Windows))
	for i, window := range usage.Windows {
		indexes[codexPassiveUsageWindowKey(window)] = i
	}
	changed := false
	latest := time.Time{}
	if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(usage.SampledAt)); err == nil {
		latest = parsed
	}
	incomingKeys := make(map[string]struct{}, len(windows))
	for _, window := range windows {
		incomingKeys[codexPassiveUsageWindowKey(window)] = struct{}{}
	}
	if len(replaceScopes) > 0 && len(usage.Windows) > 0 {
		scopes := make(map[string]struct{}, len(replaceScopes))
		for _, scope := range replaceScopes {
			scope = strings.ToLower(strings.TrimSpace(scope))
			if scope != "" {
				scopes[scope] = struct{}{}
			}
		}
		retained := usage.Windows[:0]
		for _, window := range usage.Windows {
			scope := strings.ToLower(strings.TrimSpace(window.Scope))
			if scope == "" {
				scope = strings.ToLower(strings.TrimSpace(window.LimitName))
			}
			_, replace := scopes[scope]
			if !replace {
				retained = append(retained, window)
				continue
			}
			windowTime, err := time.Parse(time.RFC3339, strings.TrimSpace(window.SampledAt))
			if err != nil || !fallbackTime.After(windowTime) {
				retained = append(retained, window)
				continue
			}
			if _, present := incomingKeys[codexPassiveUsageWindowKey(window)]; present {
				retained = append(retained, window)
				continue
			}
			changed = true
		}
		usage.Windows = retained
		indexes = make(map[string]int, len(usage.Windows))
		for i, window := range usage.Windows {
			indexes[codexPassiveUsageWindowKey(window)] = i
		}
		if fallbackTime.After(latest) {
			latest = fallbackTime
		}
	}
	for _, window := range windows {
		windowTime, err := time.Parse(time.RFC3339, strings.TrimSpace(window.SampledAt))
		if err != nil {
			windowTime = fallbackTime
			window.SampledAt = windowTime.UTC().Format(time.RFC3339Nano)
		}
		key := codexPassiveUsageWindowKey(window)
		if index, ok := indexes[key]; ok {
			currentWindow := usage.Windows[index]
			currentTime, currentErr := time.Parse(time.RFC3339, strings.TrimSpace(currentWindow.SampledAt))
			if currentErr == nil && !windowTime.After(currentTime) {
				continue
			}
			if codexPassiveUsageWindowValueEqual(currentWindow, window) {
				continue
			}
			usage.Windows[index] = window
		} else {
			indexes[key] = len(usage.Windows)
			usage.Windows = append(usage.Windows, window)
		}
		changed = true
		if windowTime.After(latest) {
			latest = windowTime
		}
	}
	if !changed {
		return usage, false
	}
	if latest.IsZero() {
		latest = fallbackTime
	}
	usage.SampledAt = latest.UTC().Format(time.RFC3339Nano)
	return usage, true
}

func codexPassiveUsageWindowKey(window codexauth.PassiveUsageWindow) string {
	limitName := strings.ToLower(strings.TrimSpace(window.LimitName))
	if limitName == "" {
		limitName = strings.ToLower(strings.TrimSpace(window.Scope))
	}
	return limitName + "\x00" +
		strings.ToLower(strings.TrimSpace(window.Kind))
}

func codexPassiveUsageWindowValueEqual(a, b codexauth.PassiveUsageWindow) bool {
	return strings.EqualFold(strings.TrimSpace(a.Scope), strings.TrimSpace(b.Scope)) &&
		a.LimitName == b.LimitName && a.Kind == b.Kind && a.UsedPercent == b.UsedPercent &&
		a.LimitWindowSeconds == b.LimitWindowSeconds && codexPassiveResetSamePeriod(a, b)
}

// codexPassiveResetSamePeriod 判断两次采样的 reset 时间是否指向同一个上游周期。
// 同一个周期有两种精度的表达：响应头给绝对 reset-at，SSE rate_limits 事件只给
// resets_in_seconds（换算成 sampledAt+n，每次都不同）。逐秒比较会把这种抖动当成
// 真实变化，于是几乎每个请求都要重写一次凭证。周期滚动会把 reset 整整推进一个
// 窗口时长，容差取半个窗口足以把它和秒级噪声区分开。
func codexPassiveResetSamePeriod(a, b codexauth.PassiveUsageWindow) bool {
	if a.ResetAt == b.ResetAt {
		return true
	}
	if a.ResetAt <= 0 || b.ResetAt <= 0 || a.LimitWindowSeconds <= 0 {
		return false
	}
	delta := a.ResetAt - b.ResetAt
	if delta < 0 {
		delta = -delta
	}
	return delta*2 < a.LimitWindowSeconds
}

/**
 * @brief 转发 Codex HTTP 请求头。WebSocket 复用已经应用渠道规则的 HTTP 候选头。
 * @param dst 规则执行前的出站头。
 * @param src 客户端头，可能含同名不同大小写的键。
 */
func copyCodexHTTPHeaders(dst, src http.Header) {
	if dst == nil {
		return
	}
	for _, name := range codexHTTPForwardHeaders {
		copyCodexRequestHeader(dst, src, name, false)
	}
	for _, name := range [...]string{"X-Codex-Exclude", "X-Codex-Exclude-Stream-Fields"} {
		copyCodexRequestHeader(dst, src, name, true)
	}
}

/**
 * @brief 规范化 Codex 白名单头的名称，跳过空值并保留首个有效值或每行排除项。
 * @param dst 可写的出站头。
 * @param src 客户端头。
 * @param name 白名单中的头名。
 * @param repeated 是否保留多行；同名变体按规范键优先，再按原键排序。
 */
func copyCodexRequestHeader(dst, src http.Header, name string, repeated bool) {
	var variants []string
	canonical := http.CanonicalHeaderKey(name)
	for key := range src {
		if key != canonical && strings.EqualFold(key, canonical) {
			variants = append(variants, key)
		}
	}
	slices.Sort(variants)
	for _, key := range append([]string{canonical}, variants...) {
		for _, value := range src[key] {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			if !repeated {
				dst.Set(canonical, value)
				return
			}
			dst.Add(canonical, value)
		}
	}
}

/**
 * @brief 设置 Codex 上游请求的客户端身份头
 * @param h 已复制客户端白名单头并应用渠道规则的出站头，原地修改
 * @param officialAPIKey 是否用 API Key 直连 OpenAI 官方 API
 * @details 官方 Codex 客户端保留原 User-Agent 与 Version，Originator 按 User-Agent 首段配对，与原生客户端一致。
 * 后端只按 Version 头执行模型的 minimal_client_version，缺失时不门控，因此不从 User-Agent 补写。
 * 其他客户端整体替换为内建三元组。官方 API 例外：它不要求 Codex 身份，还会按该身份拒绝福利额度的 Key，
 * 冒充只会让普通请求被误拒，所以保留客户端自己的 User-Agent 与 Version，缺少 User-Agent 时用 ccLoad 自己的；
 * 无论客户端是否为官方 Codex，都移除 Originator，避免上游按 Originator 将请求判定为 Codex 流量。
 */
func applyCodexClientIdentity(h http.Header, officialAPIKey bool) {
	userAgent := strings.TrimSpace(h.Get("User-Agent"))
	if officialAPIKey {
		deleteRawHeader(h, "Originator")
		if userAgent == "" {
			h.Set("User-Agent", "ccLoad/"+version.Version)
		}
		return
	}
	if isCodexMultiAgentClient(userAgent) {
		originator, _, _ := strings.Cut(userAgent, "/")
		h.Set("Originator", originator)
		return
	}
	h.Set("User-Agent", codexUserAgent)
	h.Set("Version", codexVersion)
	h.Set("Originator", codexOriginator)
}

func injectCodexHeaders(req *http.Request, cfg *model.Config, apiKey string, body []byte, streaming bool) {
	if req == nil || cfg == nil {
		return
	}
	token := apiKey
	if cfg.UsesCodexOAuth() {
		token = cfg.CodexAccessToken
	}
	req.Header.Del("X-Api-Key")
	req.Header.Del("x-goog-api-key")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if streaming {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	applyCodexClientIdentity(req.Header, !cfg.UsesCodexOAuth() && isOfficialOpenAIAPIURL(req.URL))
	// OAuth 缺会话头时按 CPA 跟随最终 prompt_cache_key：原生 WS 握手头参与连接复用，
	// 逐次随机会让同一会话每轮重新握手并全量回放。中转渠道不提升，见 upstream/codex.md。
	if cfg.UsesCodexOAuth() && req.Header.Get("Session-Id") == "" {
		sessionID := readCodexPromptCacheKey(body)
		if sessionID == "" {
			sessionID = util.NewUUIDv4()
		}
		req.Header.Set("Session-Id", sessionID)
	}
	if cfg.UsesCodexOAuth() && cfg.CodexAccountID != "" {
		req.Header.Set("ChatGPT-Account-ID", cfg.CodexAccountID)
	} else {
		req.Header.Del("ChatGPT-Account-ID")
	}
	if cfg.UsesCodexOAuth() && cfg.CodexAccountFedRAMP {
		req.Header.Set("X-OpenAI-FedRAMP", "true")
	} else {
		req.Header.Del("X-OpenAI-FedRAMP")
	}
}
