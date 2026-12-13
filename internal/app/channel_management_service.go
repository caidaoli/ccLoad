package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/storage"
)

const (
	channelManagementOperationTimeout = 30 * time.Second
	managementResponseBodyLimit       = 64 * 1024
	managementErrorMessageLimit       = 1024
)

var (
	errChannelManagementNotConfigured       = errors.New("channel_management_not_configured")
	errChannelManagementProviderUnavailable = errors.New("channel_management_provider_unavailable")
	errInvalidManagementRequest             = errors.New("invalid_request")
	errManagementRequestFailed              = errors.New("management_request_failed")
	errInvalidManagementResponse            = errors.New("invalid_response")
	errManagementTwoFactorRequired          = errors.New("totp_required")
	// 请求体已写出后拒绝重放，避免 uTLS 回退造成重复提交。
	errManagementRequestAlreadySent = errors.New("management_request_already_sent")
)

type channelManagementInput struct {
	Profile             string     `json:"profile"`
	BaseURL             string     `json:"base_url"`
	AccessToken         string     `json:"access_token,omitempty"`
	RefreshToken        string     `json:"refresh_token,omitempty"`
	ExpiresAt           *time.Time `json:"expires_at,omitempty"`
	AccountID           *int64     `json:"account_id,omitempty"`
	Email               string     `json:"email,omitempty"`
	Password            string     `json:"password,omitempty"`
	TOTPCode            string     `json:"totp_code,omitempty"`
	UserID              *int64     `json:"user_id,omitempty"`
	DailyCheckinEnabled bool       `json:"daily_checkin_enabled,omitempty"`
	DailyCheckinTime    string     `json:"daily_checkin_time,omitempty"`

	sub2APISession *sub2APIManagementSession
}

type channelManagementBalanceView struct {
	Remaining        float64                                       `json:"remaining"`
	Unit             string                                        `json:"unit"`
	Used             *float64                                      `json:"used,omitempty"`
	Total            *float64                                      `json:"total,omitempty"`
	AvailablePercent *float64                                      `json:"available_percent,omitempty"`
	Subscriptions    []model.ChannelManagementSubscriptionSnapshot `json:"subscriptions,omitempty"`
	SampledAt        time.Time                                     `json:"sampled_at"`
}

type channelManagementView struct {
	Profile              string                        `json:"profile"`
	BaseURL              string                        `json:"base_url"`
	UserIDConfigured     bool                          `json:"user_id_configured"`
	DailyCheckinEnabled  bool                          `json:"daily_checkin_enabled"`
	DailyCheckinTime     string                        `json:"daily_checkin_time,omitempty"`
	CredentialConfigured bool                          `json:"credential_configured"`
	CredentialExpiresAt  *time.Time                    `json:"credential_expires_at,omitempty"`
	LastCheckinStatus    string                        `json:"last_checkin_status,omitempty"`
	LastCheckinAt        *time.Time                    `json:"last_checkin_at,omitempty"`
	Balance              *channelManagementBalanceView `json:"balance,omitempty"`
}

type channelCheckinResult struct {
	Status      string                        `json:"status"`
	StatusCode  int                           `json:"status_code"`
	Reward      *float64                      `json:"reward,omitempty"`
	Balance     *channelManagementBalanceView `json:"balance,omitempty"`
	CheckedInAt *time.Time                    `json:"checked_in_at,omitempty"`
}

type managementHTTPResult struct {
	StatusCode   int
	Body         []byte
	WroteRequest bool
}

// managementErrorWithDetail keeps the stable internal error identity while
// carrying a bounded, non-sensitive message for the admin response.
type managementErrorWithDetail struct {
	cause  error
	detail string
}

func (e *managementErrorWithDetail) Error() string {
	if e == nil || e.cause == nil {
		return "management_request_failed"
	}
	return e.cause.Error()
}

func (e *managementErrorWithDetail) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func managementErrorDetail(err error) string {
	var detailed *managementErrorWithDetail
	if !errors.As(err, &detailed) || detailed == nil {
		return ""
	}
	return detailed.detail
}

func withManagementErrorDetail(cause error, result *managementHTTPResult, sensitiveValues ...string) error {
	if cause == nil {
		return nil
	}
	detail := extractManagementErrorDetail(result, sensitiveValues...)
	if detail == "" {
		return cause
	}
	return &managementErrorWithDetail{cause: cause, detail: detail}
}

// extractManagementErrorDetail returns only a short message field (or safe
// plain text). The complete upstream body is intentionally never reflected to
// an admin client because it may contain credentials or request headers.
func extractManagementErrorDetail(result *managementHTTPResult, sensitiveValues ...string) string {
	if result == nil || len(result.Body) == 0 {
		return ""
	}
	body := bytes.TrimSpace(result.Body)
	if len(body) == 0 {
		return ""
	}

	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) == nil {
		for _, key := range []string{"message", "error_description", "error", "reason", "detail"} {
			if detail := managementJSONMessage(fields[key]); detail != "" {
				if sanitized := sanitizeManagementErrorDetail(detail, sensitiveValues...); sanitized != "" {
					return sanitized
				}
			}
		}
		return ""
	}
	if body[0] == '{' || body[0] == '[' || body[0] == '"' {
		return ""
	}

	return sanitizeManagementErrorDetail(string(body), sensitiveValues...)
}

func managementJSONMessage(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var nested map[string]json.RawMessage
	if json.Unmarshal(raw, &nested) != nil {
		return ""
	}
	for _, key := range []string{"message", "detail", "error", "reason"} {
		if value := managementJSONMessage(nested[key]); value != "" {
			return value
		}
	}
	return ""
}

func sanitizeManagementErrorDetail(value string, sensitiveValues ...string) string {
	raw := strings.TrimSpace(value)
	// Check secrets before whitespace normalization: passwords are opaque and
	// may legitimately contain leading/trailing or repeated spaces.
	for _, value := range sensitiveValues {
		if value != "" && strings.Contains(raw, value) {
			return ""
		}
	}
	detail := strings.Join(strings.Fields(raw), " ")
	if detail == "" {
		return ""
	}
	if len(detail) > managementErrorMessageLimit {
		detail = detail[:managementErrorMessageLimit]
	}
	lower := strings.ToLower(detail)
	for _, marker := range []string{"authorization", "bearer ", "access_token", "refresh_token", "api_key"} {
		if strings.Contains(lower, marker) {
			return ""
		}
	}
	for _, value := range sensitiveValues {
		if secret := strings.TrimSpace(value); secret != "" && strings.Contains(detail, secret) {
			return ""
		}
	}
	return detail
}

type channelManagementService struct {
	store            storage.Store
	clientForChannel func(*model.Config) *http.Client
	now              func() time.Time
	operationTimeout time.Duration
	gates            sync.Map
}

func newChannelManagementService(
	store storage.Store,
	clientForChannel func(*model.Config) *http.Client,
) *channelManagementService {
	return &channelManagementService{
		store:            store,
		clientForChannel: clientForChannel,
		now:              time.Now,
		operationTimeout: channelManagementOperationTimeout,
	}
}

// Official OpenCode endpoints have no management account. A stored envelope is
// kept untouched but ignored, so moving the URL back restores it.
func supportsChannelManagement(cfg *model.Config) bool {
	return cfg != nil && cfg.AuthType == model.AuthTypeAPIKey && !hasOpenCodeURL(cfg.URLs)
}

func hasOpenCodeURL(urls model.ChannelURLs) bool {
	for _, endpoint := range urls {
		if isOpenCodeOfficialEndpoint(endpoint.URL) {
			return true
		}
	}
	return false
}

func (s *channelManagementService) View(cfg *model.Config) (*channelManagementView, error) {
	if cfg == nil {
		return nil, errChannelManagementNotConfigured
	}
	if strings.TrimSpace(cfg.OAuthCredential) == "" {
		return &channelManagementView{}, nil
	}
	envelope, err := model.ParseChannelManagementEnvelope(cfg.OAuthCredential)
	if err != nil {
		return nil, errInvalidManagementResponse
	}
	return channelManagementViewFromEnvelope(envelope), nil
}

func (s *channelManagementService) SaveSettings(
	ctx context.Context,
	cfg *model.Config,
	input *channelManagementInput,
) (*channelManagementView, error) {
	if input == nil || !supportsChannelManagement(cfg) {
		return nil, errInvalidManagementRequest
	}
	operationCtx, cancel := context.WithTimeout(ctx, s.operationTimeout)
	defer cancel()
	release, err := s.acquireChannel(operationCtx, cfg.ID)
	if err != nil {
		return nil, err
	}
	defer release()

	current := cfg.Clone()
	resolvedInput, err := s.resolveChannelManagementInput(operationCtx, current, input)
	if err != nil {
		return nil, err
	}
	for {
		nextEnvelope, nextRaw, mergeErr := mergeChannelManagementSettings(current.OAuthCredential, resolvedInput)
		if mergeErr != nil {
			return nil, mergeErr
		}
		updated, casErr := s.store.CompareAndSwapChannelManagement(
			operationCtx, current.ID, current.OAuthCredential, nextRaw,
		)
		if casErr != nil {
			return nil, casErr
		}
		if updated {
			current.OAuthCredential = nextRaw
			if nextEnvelope == nil {
				return &channelManagementView{}, nil
			}
			return channelManagementViewFromEnvelope(nextEnvelope), nil
		}
		current, err = s.store.GetConfig(operationCtx, current.ID)
		if err != nil {
			return nil, err
		}
		if !supportsChannelManagement(current) {
			return nil, errInvalidManagementRequest
		}
	}
}

/**
 * @brief 更新已配置管理账户的余额快照。
 * @param ctx 操作上下文，取消时停止查询与保存。
 * @param channelID 已保存的渠道 ID。
 * @return 不含凭据的管理账户视图，失败时为 nil。
 * @return 查找、查询或写库失败时返回错误，未配置账户时可匹配 errChannelManagementNotConfigured。
 * @note 串行执行同一渠道的管理账户操作并保存余额，必要时更新 Sub2API 会话。
 */
func (s *channelManagementService) RefreshBalance(
	ctx context.Context,
	channelID int64,
) (*channelManagementView, error) {
	operationCtx, cancel := context.WithTimeout(ctx, s.operationTimeout)
	defer cancel()
	release, err := s.acquireChannel(operationCtx, channelID)
	if err != nil {
		return nil, err
	}
	defer release()
	cfg, envelope, err := s.loadChannelManagement(operationCtx, channelID)
	if err != nil {
		return nil, err
	}
	cfg, envelope, err = s.ensureSub2APIManagementSession(operationCtx, cfg, envelope)
	if err != nil {
		return nil, err
	}
	snapshot, err := s.fetchManagementBalance(operationCtx, cfg, envelope)
	if err != nil {
		return nil, err
	}
	persisted, err := s.persistChannelManagementState(
		operationCtx,
		cfg,
		envelope,
		func(state *model.ChannelManagementState) {
			state.LastBalance = snapshot
		},
	)
	if err != nil {
		return nil, err
	}
	return channelManagementViewFromEnvelope(persisted), nil
}

/**
 * @brief 查询尚未保存的管理账户余额。
 * @param ctx 操作上下文，取消时停止上游查询。
 * @param cfg 草稿的 HTTP 传输设置，包含可选的出站代理。
 * @param input 草稿的面板与凭据，Sub2API 可用现有登录会话或邮箱、密码和可选 TOTP。
 * @return 不含凭据或上游自由文本的余额视图，失败时为 nil。
 * @return 凭据或配置无效时可匹配 errInvalidManagementRequest，上游故障透传其错误类别。
 * @note 不接触存储，也不轮换会话持有者的 refresh token。
 */
func (s *channelManagementService) PreviewBalance(ctx context.Context, cfg *model.Config, input *channelManagementInput) (*channelManagementBalanceView, error) {
	operationCtx, cancel := context.WithTimeout(ctx, s.operationTimeout)
	defer cancel()
	draft := *input
	draft.DailyCheckinEnabled = false
	draft.DailyCheckinTime = ""
	resolved, err := s.resolveChannelManagementInput(operationCtx, cfg, &draft)
	if err != nil {
		return nil, err
	}
	envelope, _, err := mergeChannelManagementSettings("", resolved)
	if err != nil {
		return nil, err
	}
	if envelope == nil || envelope.Settings.ExpiresAt != nil && !envelope.Settings.ExpiresAt.After(s.now()) {
		return nil, errInvalidManagementRequest
	}
	snapshot, err := s.fetchManagementBalance(operationCtx, cfg, envelope)
	if err != nil {
		return nil, err
	}
	view := channelManagementBalanceViewFromSnapshot(snapshot)
	view.Subscriptions = nil
	return view, nil
}

/**
 * @brief 使用已验证的账户凭据查询提供商余额。
 * @param ctx 操作上下文，取消时停止上游查询。
 * @param cfg 渠道的 HTTP 传输设置。
 * @param envelope 已验证的管理账户配置。
 * @return 提供商余额快照，失败时为 nil。
 * @return 不支持提供商时返回 errChannelManagementProviderUnavailable，其他错误来自上游查询。
 */
func (s *channelManagementService) fetchManagementBalance(ctx context.Context, cfg *model.Config, envelope *model.ChannelManagementEnvelope) (*model.ChannelManagementBalanceSnapshot, error) {
	var snapshot *model.ChannelManagementBalanceSnapshot
	var err error
	switch envelope.Profile {
	case model.ChannelManagementProfileNewAPI:
		snapshot, _, err = s.refreshNewAPIBalance(ctx, cfg, envelope)
	case model.ChannelManagementProfileSub2API, model.ChannelManagementProfileSub2APIPro:
		snapshot, _, err = s.refreshSub2APIBalance(ctx, cfg, envelope)
	default:
		return nil, errChannelManagementProviderUnavailable
	}
	return snapshot, err
}

func (s *channelManagementService) CheckIn(
	ctx context.Context,
	channelID int64,
) (*channelCheckinResult, error) {
	operationCtx, cancel := context.WithTimeout(ctx, s.operationTimeout)
	defer cancel()
	release, err := s.acquireChannel(operationCtx, channelID)
	if err != nil {
		return nil, err
	}
	defer release()
	cfg, envelope, err := s.loadChannelManagement(operationCtx, channelID)
	if err != nil {
		return nil, err
	}
	cfg, envelope, err = s.ensureSub2APIManagementSession(operationCtx, cfg, envelope)
	if err != nil {
		return nil, err
	}
	var result *channelCheckinResult
	var snapshot *model.ChannelManagementBalanceSnapshot
	switch envelope.Profile {
	case model.ChannelManagementProfileNewAPI:
		result, snapshot, err = s.checkInNewAPI(operationCtx, cfg, envelope)
	case model.ChannelManagementProfileSub2API:
		result = newAPICheckinResult(newAPICheckinUnsupported, 0, s.now())
	case model.ChannelManagementProfileSub2APIPro:
		result, snapshot, err = s.checkInSub2APIPro(operationCtx, cfg, envelope)
	default:
		return nil, errChannelManagementProviderUnavailable
	}
	if err != nil {
		return nil, err
	}
	_, err = s.persistChannelManagementState(
		operationCtx,
		cfg,
		envelope,
		func(state *model.ChannelManagementState) {
			state.LastCheckinStatus = result.Status
			state.LastCheckinAt = result.CheckedInAt
			if snapshot != nil {
				state.LastBalance = snapshot
			}
		},
	)
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *channelManagementService) loadChannelManagement(
	ctx context.Context,
	channelID int64,
) (*model.Config, *model.ChannelManagementEnvelope, error) {
	if channelID <= 0 {
		return nil, nil, errInvalidManagementRequest
	}
	cfg, err := s.store.GetConfig(ctx, channelID)
	if err != nil {
		return nil, nil, err
	}
	if !supportsChannelManagement(cfg) || strings.TrimSpace(cfg.OAuthCredential) == "" {
		return nil, nil, errChannelManagementNotConfigured
	}
	envelope, err := model.ParseChannelManagementEnvelope(cfg.OAuthCredential)
	if err != nil {
		return nil, nil, errInvalidManagementResponse
	}
	return cfg, envelope, nil
}
func (s *channelManagementService) persistChannelManagementState(
	ctx context.Context,
	cfg *model.Config,
	source *model.ChannelManagementEnvelope,
	merge func(*model.ChannelManagementState),
) (*model.ChannelManagementEnvelope, error) {
	currentCfg := cfg
	current := source
	for {
		if !sameChannelManagementIdentity(source, current) {
			return nil, errInvalidManagementRequest
		}
		merge(&current.State)
		nextRaw, err := current.Marshal()
		if err != nil {
			return nil, errInvalidManagementResponse
		}
		updated, err := s.store.CompareAndSwapChannelManagement(
			ctx,
			currentCfg.ID,
			currentCfg.OAuthCredential,
			nextRaw,
		)
		if err != nil {
			return nil, err
		}
		if updated {
			return current, nil
		}
		currentCfg, current, err = s.loadChannelManagement(ctx, currentCfg.ID)
		if err != nil {
			return nil, err
		}
	}
}

/**
 * @brief 按渠道串行化管理账户操作，避免同一渠道并发签到。
 * @param ctx 本次操作的取消与截止时间上下文。
 * @param channelID 持久化渠道 ID。
 * @return 成功返回必须调用一次的释放函数；等待取消时返回 nil 与上下文错误。
 * @note 获取后应立即 defer 释放。
 */
func (s *channelManagementService) acquireChannel(ctx context.Context, channelID int64) (func(), error) {
	if channelID <= 0 {
		return nil, errInvalidManagementRequest
	}
	return acquireKeyedGate(ctx, &s.gates, channelID)
}

func mergeChannelManagementSettings(
	currentRaw string,
	input *channelManagementInput,
) (*model.ChannelManagementEnvelope, string, error) {
	if input == nil {
		return nil, "", errInvalidManagementRequest
	}
	profile := strings.TrimSpace(input.Profile)
	if profile == "" {
		return nil, "", nil
	}

	var current *model.ChannelManagementEnvelope
	var err error
	if strings.TrimSpace(currentRaw) != "" {
		current, err = model.ParseChannelManagementEnvelope(currentRaw)
		if err != nil {
			return nil, "", errInvalidManagementResponse
		}
	}
	settings, err := mergedChannelManagementSettings(current, input, profile)
	if err != nil {
		return nil, "", err
	}

	next := &model.ChannelManagementEnvelope{
		Kind:     model.ChannelManagementKind,
		Version:  model.ChannelManagementVersion,
		Profile:  profile,
		Settings: settings,
	}
	if err = next.Validate(); err != nil {
		return nil, "", fmt.Errorf("%w: %v", errInvalidManagementRequest, err)
	}
	if input.UserID == nil && sameChannelManagementIdentityWithoutUserID(current, next) &&
		current.Settings.UserID != nil {
		userID := *current.Settings.UserID
		next.Settings.UserID = &userID
	}
	if sameChannelManagementIdentity(current, next) {
		next.State = current.State
	}
	nextRaw, err := next.Marshal()
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", errInvalidManagementRequest, err)
	}
	return next, nextRaw, nil
}

func mergedChannelManagementSettings(
	current *model.ChannelManagementEnvelope,
	input *channelManagementInput,
	profile string,
) (model.ChannelManagementSettings, error) {
	settings := model.ChannelManagementSettings{
		BaseURL:             input.BaseURL,
		AccessToken:         strings.TrimSpace(input.AccessToken),
		UserID:              input.UserID,
		DailyCheckinEnabled: input.DailyCheckinEnabled,
		DailyCheckinTime:    input.DailyCheckinTime,
	}
	if profile == model.ChannelManagementProfileSub2API || profile == model.ChannelManagementProfileSub2APIPro {
		settings.UserID = nil
		settings.Email, settings.Password = mergeSub2APILoginCredentials(current, input)
		if input.sub2APISession != nil {
			settings.AccessToken = input.sub2APISession.AccessToken
			settings.RefreshToken = input.sub2APISession.RefreshToken
			settings.ExpiresAt = timePointer(input.sub2APISession.ExpiresAt)
			settings.AccountID = int64Pointer(input.sub2APISession.AccountID)
			return settings, nil
		}
		if strings.TrimSpace(input.AccessToken) != "" {
			return settings, errInvalidManagementRequest
		}
		if current == nil || current.Profile != profile ||
			!strings.EqualFold(current.Settings.BaseURL, strings.TrimSuffix(strings.TrimSpace(input.BaseURL), "/")) {
			return settings, errInvalidManagementRequest
		}
		settings.AccessToken = current.Settings.AccessToken
		settings.RefreshToken = current.Settings.RefreshToken
		settings.ExpiresAt = cloneTimePointer(current.Settings.ExpiresAt)
		settings.AccountID = cloneInt64Pointer(current.Settings.AccountID)
		return settings, nil
	}
	if strings.TrimSpace(input.Email) != "" || strings.TrimSpace(input.Password) != "" || strings.TrimSpace(input.TOTPCode) != "" {
		return settings, errInvalidManagementRequest
	}
	if settings.AccessToken == "" {
		if current == nil || current.Profile != profile {
			return settings, errInvalidManagementRequest
		}
		settings.AccessToken = current.Settings.AccessToken
	}
	return settings, nil
}

func mergeSub2APILoginCredentials(current *model.ChannelManagementEnvelope, input *channelManagementInput) (string, string) {
	email := ""
	password := ""
	if input != nil {
		email = strings.TrimSpace(input.Email)
		password = input.Password
	}
	if current != nil {
		if email == "" {
			email = current.Settings.Email
		}
		if password == "" {
			password = current.Settings.Password
		}
	}
	return email, password
}

func timePointer(value time.Time) *time.Time {
	copy := value
	return &copy
}

func cloneTimePointer(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	return timePointer(*value)
}

func int64Pointer(value int64) *int64 {
	copy := value
	return &copy
}

func cloneInt64Pointer(value *int64) *int64 {
	if value == nil {
		return nil
	}
	return int64Pointer(*value)
}

func sameChannelManagementIdentityWithoutUserID(
	current *model.ChannelManagementEnvelope,
	next *model.ChannelManagementEnvelope,
) bool {
	if current == nil || next == nil || current.Profile != next.Profile || current.Settings.BaseURL != next.Settings.BaseURL {
		return false
	}
	if current.Profile == model.ChannelManagementProfileSub2API || current.Profile == model.ChannelManagementProfileSub2APIPro {
		return equalChannelManagementUserID(current.Settings.AccountID, next.Settings.AccountID)
	}
	return current.Settings.AccessToken == next.Settings.AccessToken
}

func sameChannelManagementIdentity(
	current *model.ChannelManagementEnvelope,
	next *model.ChannelManagementEnvelope,
) bool {
	return sameChannelManagementIdentityWithoutUserID(current, next) &&
		equalChannelManagementUserID(current.Settings.UserID, next.Settings.UserID)
}

func equalChannelManagementUserID(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func channelManagementViewFromEnvelope(envelope *model.ChannelManagementEnvelope) *channelManagementView {
	if envelope == nil {
		return &channelManagementView{}
	}
	return &channelManagementView{
		Profile:              envelope.Profile,
		BaseURL:              envelope.Settings.BaseURL,
		UserIDConfigured:     envelope.Settings.UserID != nil,
		DailyCheckinEnabled:  envelope.Settings.DailyCheckinEnabled,
		DailyCheckinTime:     envelope.Settings.DailyCheckinTime,
		CredentialConfigured: channelManagementCredentialConfigured(envelope),
		CredentialExpiresAt:  cloneTimePointer(envelope.Settings.ExpiresAt),
		LastCheckinStatus:    envelope.State.LastCheckinStatus,
		LastCheckinAt:        envelope.State.LastCheckinAt,
		Balance:              channelManagementBalanceViewFromSnapshot(envelope.State.LastBalance),
	}
}

func channelManagementCredentialConfigured(envelope *model.ChannelManagementEnvelope) bool {
	if envelope == nil || strings.TrimSpace(envelope.Settings.AccessToken) == "" {
		return false
	}
	if envelope.Profile != model.ChannelManagementProfileSub2API && envelope.Profile != model.ChannelManagementProfileSub2APIPro {
		return true
	}
	return strings.TrimSpace(envelope.Settings.RefreshToken) != "" && envelope.Settings.ExpiresAt != nil &&
		envelope.Settings.AccountID != nil && *envelope.Settings.AccountID > 0
}

func channelManagementBalanceViewFromSnapshot(
	snapshot *model.ChannelManagementBalanceSnapshot,
) *channelManagementBalanceView {
	if snapshot == nil {
		return nil
	}
	view := &channelManagementBalanceView{
		Unit:          "USD",
		Subscriptions: append([]model.ChannelManagementSubscriptionSnapshot(nil), snapshot.Subscriptions...),
		SampledAt:     snapshot.SampledAt,
	}
	if snapshot.BalanceUSD != nil {
		view.Remaining = *snapshot.BalanceUSD
		return view
	}
	if snapshot.RemainingRaw == nil || snapshot.Divisor <= 0 {
		return nil
	}
	divisor := float64(snapshot.Divisor)
	view.Remaining = float64(*snapshot.RemainingRaw) / divisor
	if snapshot.UsedRaw != nil {
		used := float64(*snapshot.UsedRaw) / divisor
		view.Used = &used
	}
	if snapshot.TotalRaw != nil {
		total := float64(*snapshot.TotalRaw) / divisor
		view.Total = &total
		if total > 0 {
			available := view.Remaining / total * 100
			view.AvailablePercent = &available
		}
	}
	return view
}

func (s *channelManagementService) doManagementRequest(
	ctx context.Context,
	cfg *model.Config,
	method string,
	target string,
	accessToken string,
	body []byte,
	extraHeaders ...http.Header,
) (*managementHTTPResult, error) {
	return s.doManagementHTTPRequest(ctx, cfg, method, target, accessToken, true, body, extraHeaders...)
}

func (s *channelManagementService) doManagementPublicRequest(
	ctx context.Context,
	cfg *model.Config,
	method string,
	target string,
	body []byte,
	extraHeaders ...http.Header,
) (*managementHTTPResult, error) {
	return s.doManagementHTTPRequest(ctx, cfg, method, target, "", false, body, extraHeaders...)
}

func (s *channelManagementService) doManagementHTTPRequest(
	ctx context.Context,
	cfg *model.Config,
	method string,
	target string,
	accessToken string,
	requireAccessToken bool,
	body []byte,
	extraHeaders ...http.Header,
) (*managementHTTPResult, error) {
	client, err := s.managementClient(cfg)
	if err != nil || requireAccessToken && strings.TrimSpace(accessToken) == "" {
		return nil, errInvalidManagementRequest
	}
	request, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, errInvalidManagementRequest
	}
	var wroteRequest atomic.Bool
	if body != nil {
		request.Body = io.NopCloser(bytes.NewReader(body))
		request.ContentLength = int64(len(body))
		// uTLS 首候选失败后会换传输重发：字节尚未写出时允许重放，
		// 一旦写出就拒绝重放，避免重复签到（设计文档要求记为 uncertain）。
		request.GetBody = func() (io.ReadCloser, error) {
			if wroteRequest.Load() {
				return nil, errManagementRequestAlreadySent
			}
			return io.NopCloser(bytes.NewReader(body)), nil
		}
	}
	if token := strings.TrimSpace(accessToken); token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	for _, headers := range extraHeaders {
		for name, values := range headers {
			request.Header[name] = append([]string(nil), values...)
		}
	}
	if strings.EqualFold(request.URL.Scheme, "https") {
		request = withChromeUTLS(request)
	}

	// 条件必须与上面 GetBody 的设置条件一致：任何带请求体的方法都要跟踪写出，
	// 否则重放守卫会静默失效。
	if body != nil {
		trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) {
			wroteRequest.Store(true)
		}}
		request = request.WithContext(httptrace.WithClientTrace(request.Context(), trace))
	}

	response, requestErr := client.Do(request)
	result := &managementHTTPResult{WroteRequest: wroteRequest.Load()}
	if requestErr != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		return result, errManagementRequestFailed
	}
	defer func() {
		_ = response.Body.Close()
	}()
	result.StatusCode = response.StatusCode
	limitedBody, readErr := io.ReadAll(io.LimitReader(response.Body, managementResponseBodyLimit+1))
	result.WroteRequest = wroteRequest.Load()
	if readErr != nil || len(limitedBody) > managementResponseBodyLimit {
		return result, errInvalidManagementResponse
	}
	result.Body = limitedBody
	return result, nil
}

func (s *channelManagementService) managementClient(cfg *model.Config) (*http.Client, error) {
	base := s.clientForChannel(cfg)
	if base == nil {
		return nil, errInvalidManagementRequest
	}
	client := *base
	client.Timeout = 0
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &client, nil
}
