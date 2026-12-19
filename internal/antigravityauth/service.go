package antigravityauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"ccLoad/internal/util"

	"github.com/goccy/go-yaml"
)

// Production Antigravity OAuth endpoints and public client configuration.
const (
	DefaultAuthorizationURL = "https://accounts.google.com/o/oauth2/v2/auth"
	DefaultTokenURL         = "https://oauth2.googleapis.com/token"
	DefaultUserInfoURL      = "https://www.googleapis.com/oauth2/v2/userinfo?alt=json"
	DefaultDailyAPIBaseURL  = "https://daily-cloudcode-pa.googleapis.com"
	DefaultClientID         = "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com"
	DefaultClientSecret     = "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"
	DefaultRedirectURI      = "http://localhost:51121/oauth-callback"
	DefaultManifestURL      = "https://antigravity-hub-auto-updater-974169037036.us-central1.run.app/manifest/latest-arm64-mac.yml"
	defaultRequestTimeout   = 30 * time.Second
	maxResponseBytes        = 1 << 20
	maxManifestBytes        = 4096
	maxOAuthTokenTTL        = 24 * time.Hour
	apiVersion              = "v1internal"
	antigravityHubPlatform  = "os_type=darwin; arch=arm64"
)

/**
 * @brief Verified Hub versions and their changelists, newest first.
 * @details The first entry serves as both the startup and unmapped manifest fallback.
 */
var hubReleases = [...]struct {
	version    string ///< Version published in the Hub manifest.
	changelist string ///< Changelist reported by this release's build metadata.
}{
	{"2.40.0", "1042482837"},
}

/**
 * @brief Hub User-Agent used before a manifest is fetched.
 */
var DefaultUserAgent = hubUserAgent(hubReleases[0].version)

var defaultScopes = []string{
	"https://www.googleapis.com/auth/cloud-platform",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile",
	AICodeScope,
	"https://www.googleapis.com/auth/cclog",
	"https://www.googleapis.com/auth/experimentsandconfigs",
}

var (
	errAccessTokenRejected = errors.New("antigravity access token was rejected")
	// ErrCredentialUnusable means neither the imported AT nor one RT refresh produced an accepted access token.
	ErrCredentialUnusable = errors.New("antigravity credential could not obtain a usable access token")
	// ErrProjectUnavailable prevents inference without a discovered project.
	ErrProjectUnavailable = errors.New("antigravity project is unavailable")
)

// MetadataError preserves diagnostics without implementing the token endpoint
// failure interface: a metadata 401 must never classify as a revoked refresh token.
type MetadataError struct {
	HTTPStatus int
	Code       string
	body       string
	retryAfter time.Time
}

/**
 * @brief Returns a client-safe description of a metadata failure.
 * @return HTTP status without the upstream response body.
 */
func (e *MetadataError) Error() string {
	if IsModelCapacityExhausted(e.HTTPStatus, []byte(e.body)) {
		return fmt.Sprintf("Antigravity metadata upstream returned HTTP %d: MODEL_CAPACITY_EXHAUSTED", e.HTTPStatus)
	}
	return fmt.Sprintf("Antigravity metadata upstream returned HTTP %d", e.HTTPStatus)
}

/**
 * @brief Identifies a model capacity failure from structured Cloud Code ErrorInfo.
 * @param status Upstream HTTP status or mapped RPC status.
 * @param body Original error envelope.
 * @return True for a 503 or 429 with the matching RPC status and model capacity reason.
 */
func IsModelCapacityExhausted(status int, body []byte) bool {
	var expected string
	switch status {
	case http.StatusServiceUnavailable:
		expected = "UNAVAILABLE"
	case http.StatusTooManyRequests:
		expected = "RESOURCE_EXHAUSTED"
	default:
		return false
	}
	for failure := range RPCErrorObjects(body) {
		if failure.Get("status").Str != expected {
			continue
		}
		for _, detail := range failure.Get("details").Array() {
			if detail.Get("@type").Str == "type.googleapis.com/google.rpc.ErrorInfo" &&
				detail.Get("reason").Str == "MODEL_CAPACITY_EXHAUSTED" {
				return true
			}
		}
	}
	return false
}

// UpstreamResponseBody preserves the original response for internal diagnostics.
func (e *MetadataError) UpstreamResponseBody() string { return e.body }

/**
 * @brief 返回项目或订阅元数据端点给出的恢复时间。
 * @return Retry-After 截止时间；缺失或无法解析时为零。
 */
func (e *MetadataError) RetryAfter() time.Time { return e.retryAfter }

// Is identifies access-token rejection without classifying permissions as authentication.
func (e *MetadataError) Is(target error) bool {
	return target == errAccessTokenRejected && e.HTTPStatus == http.StatusUnauthorized
}

// AccessTokenRejected reports a metadata authentication failure, excluding 403.
func AccessTokenRejected(err error) bool { return errors.Is(err, errAccessTokenRejected) }

/**
 * @brief 渠道发现列表排除的上游模型 ID，不影响手动配置的模型转发。
 */
var unavailableModelIDs = map[string]struct{}{
	"chat_20706":                  {},
	"chat_23310":                  {},
	"gemini-2.5-flash-thinking":   {},
	"gemini-2.5-pro":              {},
	"gemini-4-hydrogen-sonar":     {},
	"tab_flash_lite_preview":      {},
	"tab_jump_flash_lite_preview": {},
}

// Service implements the Google OAuth and project-discovery contract used by CLIProxyAPI.
type Service struct {
	Client              *http.Client
	AuthorizationURL    string
	TokenURL            string
	UserInfoURL         string
	DailyAPIBaseURL     string
	ClientID            string
	ClientSecret        string
	RedirectURI         string
	UserAgent           string
	ManifestURL         string
	Sleep               func(context.Context, time.Duration) error
	OnboardPollAttempts int
}

type updaterManifest struct {
	Version string `yaml:"version"`
}

type tokenEndpointError struct {
	statusCode   int
	responseBody string
	retryAfter   time.Time
}

func (e *tokenEndpointError) Error() string {
	if e == nil {
		return "token: Antigravity endpoint request failed"
	}
	return fmt.Sprintf("token: Antigravity endpoint returned HTTP %d", e.statusCode)
}

// UpstreamResponseBody returns the bounded response body for an explicitly authorized caller.
func (e *tokenEndpointError) UpstreamResponseBody() string {
	if e == nil {
		return ""
	}
	return e.responseBody
}

// StatusCode exposes the token endpoint status without exposing the private error type.
func (e *tokenEndpointError) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.statusCode
}

/**
 * @brief 返回令牌端点给出的恢复时间。
 * @return Retry-After 截止时间；缺失或无法解析时为零。
 */
func (e *tokenEndpointError) RetryAfter() time.Time { return e.retryAfter }

// NewService returns the production Antigravity OAuth service.
func NewService(client *http.Client) *Service {
	if client == nil {
		client = http.DefaultClient
	}
	return &Service{
		Client: client, AuthorizationURL: DefaultAuthorizationURL, TokenURL: DefaultTokenURL,
		UserInfoURL: DefaultUserInfoURL, DailyAPIBaseURL: DefaultDailyAPIBaseURL,
		ClientID: DefaultClientID, ClientSecret: DefaultClientSecret, RedirectURI: DefaultRedirectURI,
		UserAgent: DefaultUserAgent, ManifestURL: DefaultManifestURL, Sleep: sleepContext, OnboardPollAttempts: 5,
	}
}

/**
 * @brief Reads the Hub manifest and selects a verified User-Agent.
 * @param ctx Request context for the manifest fetch.
 * @return Error if the manifest cannot be fetched or contains an invalid version.
 * @note Call before concurrent use. On error, the existing User-Agent is retained.
 */
func (s *Service) RefreshUserAgent(ctx context.Context) error {
	manifestURL := strings.TrimSpace(s.ManifestURL)
	if manifestURL == "" {
		return errors.New("antigravity manifest URL is empty")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return fmt.Errorf("build Antigravity manifest request: %w", err)
	}
	req.Header.Set("User-Agent", "electron-builder")
	req.Header.Set("Cache-Control", "no-cache")

	resp, err := s.Client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch Antigravity manifest: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("antigravity manifest returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes))
	if err != nil {
		return fmt.Errorf("read Antigravity manifest: %w", err)
	}
	var manifest updaterManifest
	if err := yaml.Unmarshal(raw, &manifest); err != nil {
		return fmt.Errorf("decode Antigravity manifest: %w", err)
	}
	version := strings.TrimSpace(manifest.Version)
	if !validVersion(version) {
		return fmt.Errorf("antigravity manifest returned invalid version %q", version)
	}
	s.UserAgent = hubUserAgent(version)
	return nil
}

/**
 * @brief Builds a Hub User-Agent from a verified release pair.
 * @param version Manifest version used to select the release.
 * @return User-Agent for the matching release or the newest registered release.
 */
func hubUserAgent(version string) string {
	release := hubReleases[0]
	for _, candidate := range hubReleases {
		if candidate.version == version {
			release = candidate
			break
		}
	}
	return fmt.Sprintf("antigravity/hub/%s (aidev_client; %s; cl=%s)", release.version, antigravityHubPlatform, release.changelist)
}

// RequestUserAgent returns the discovered User-Agent or the production fallback.
func (s *Service) RequestUserAgent() string {
	if strings.TrimSpace(s.UserAgent) == "" {
		return DefaultUserAgent
	}
	return strings.TrimSpace(s.UserAgent)
}

func validVersion(version string) bool {
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, ch := range part {
			if ch < '0' || ch > '9' {
				return false
			}
		}
	}
	return true
}

// GenerateState returns an unguessable OAuth state value.
func GenerateState() (string, error) {
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate OAuth state: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(random), nil
}

/**
 * @brief Build the Google installed-app authorization URL.
 * @param state OAuth callback binding.
 * @param verifier Per-session S256 PKCE verifier, or empty for the legacy built-in client.
 * @return Authorization URL, or an empty string on failure.
 * @return Invalid OAuth client configuration or state.
 */
func (s *Service) AuthorizationLink(state, verifier string) (string, error) {
	if err := s.validate(); err != nil {
		return "", err
	}
	state = strings.TrimSpace(state)
	if state == "" {
		return "", errors.New("oauth state is required")
	}
	parsed, err := url.Parse(s.AuthorizationURL)
	if err != nil {
		return "", fmt.Errorf("parse authorization URL: %w", err)
	}
	query := parsed.Query()
	query.Set("access_type", "offline")
	query.Set("client_id", s.ClientID)
	query.Set("prompt", "consent")
	query.Set("redirect_uri", s.RedirectURI)
	query.Set("response_type", "code")
	query.Set("scope", strings.Join(defaultScopes, " "))
	query.Set("state", state)
	if verifier != "" {
		challenge := sha256.Sum256([]byte(verifier))
		query.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:]))
		query.Set("code_challenge_method", "S256")
	}
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

/**
 * @brief Exchange a Google authorization code and obtain the account and Cloud Code project.
 * @param ctx Caller cancellation and deadline.
 * @param code Authorization code returned to the configured callback.
 * @param verifier PKCE verifier bound to the authorization session, or empty for legacy.
 * @return Broad Google credential, nil on failure.
 * @return Code exchange or metadata discovery error.
 */
func (s *Service) ExchangeCode(ctx context.Context, code, verifier string) (*Credential, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, errors.New("authorization code is required")
	}
	values := url.Values{
		"code":          {code},
		"client_id":     {s.ClientID},
		"client_secret": {s.ClientSecret},
		"redirect_uri":  {s.RedirectURI},
		"grant_type":    {"authorization_code"},
	}
	if verifier != "" {
		values.Set("code_verifier", verifier)
	}
	credential, err := s.requestToken(ctx, values)
	if err != nil {
		return nil, err
	}
	if credential.RefreshToken == "" {
		return nil, errors.New("token: Antigravity response is missing refresh_token")
	}
	return s.CompleteCredential(ctx, credential)
}

// Refresh exchanges a refresh token for a new access token.
func (s *Service) Refresh(ctx context.Context, refreshToken string) (*Credential, error) {
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return nil, errors.New("refresh token is required")
	}
	return s.requestToken(ctx, url.Values{
		"client_id":     {s.ClientID},
		"client_secret": {s.ClientSecret},
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	})
}

// CompleteCredential refreshes a stale access token and resolves public identity metadata.
func (s *Service) CompleteCredential(ctx context.Context, credential *Credential) (*Credential, error) {
	if credential == nil {
		return nil, errors.New("credential: Antigravity data is nil")
	}
	completed := *credential
	needsRefresh, err := completed.NeedsRefresh(time.Now(), CredentialRefreshLead)
	if err != nil {
		return nil, err
	}
	refreshed := false
	if needsRefresh {
		merged, err := s.refreshCredential(ctx, &completed)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrCredentialUnusable, err)
		}
		completed = *merged
		refreshed = true
	}

	err = s.completeCredentialMetadata(ctx, &completed)
	if errors.Is(err, errAccessTokenRejected) && !refreshed {
		merged, refreshErr := s.refreshCredential(ctx, &completed)
		if refreshErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrCredentialUnusable, refreshErr)
		}
		completed = *merged
		err = s.completeCredentialMetadata(ctx, &completed)
	}
	if err != nil {
		if errors.Is(err, errAccessTokenRejected) {
			return nil, fmt.Errorf("%w: refreshed access token was rejected", ErrCredentialUnusable)
		}
		return nil, err
	}
	if err := completed.Normalize(); err != nil {
		return nil, err
	}
	return &completed, nil
}

func (s *Service) refreshCredential(ctx context.Context, credential *Credential) (*Credential, error) {
	refreshed, err := s.Refresh(ctx, credential.RefreshToken)
	if err != nil {
		return nil, fmt.Errorf("refresh Antigravity credential: %w", err)
	}
	merged, err := credential.MergeRefresh(refreshed)
	if err != nil {
		return nil, err
	}
	return merged, nil
}

func (s *Service) completeCredentialMetadata(ctx context.Context, credential *Credential) error {
	if credential == nil {
		return errors.New("credential: Antigravity data is nil")
	}
	{
		email, err := s.FetchUserInfo(ctx, credential.AccessToken)
		if err != nil {
			return err
		}
		credential.Email = email
	}
	sampledAt := time.Now().UTC()
	body, err := s.loadCodeAssist(ctx, credential.AccessToken)
	if err != nil {
		return err
	}
	projectID, err := s.projectIDFromCodeAssist(ctx, credential.AccessToken, body)
	if err != nil {
		return err
	}
	if projectID == "" {
		return errors.New("project discovery: Antigravity returned an empty project_id")
	}
	credential.ProjectID = projectID
	paidTier, credits, err := parseSubscription(body, sampledAt)
	if err != nil {
		return nil // Subscription metadata is optional; preserve the previous value.
	}
	credential.PaidTier = paidTier
	credential.Credits = credits
	return nil
}

// loadCodeAssist targets the daily endpoint for both project discovery and
// subscription metadata, matching the Hub client.
func (s *Service) loadCodeAssist(ctx context.Context, accessToken string) ([]byte, error) {
	request := map[string]any{"metadata": map[string]string{"ideType": "ANTIGRAVITY"}}
	body, err := s.doJSON(ctx, http.MethodPost, s.cloudCodeBaseURL()+"/"+apiVersion+":loadCodeAssist", accessToken, request)
	if err != nil {
		return nil, fmt.Errorf("load Antigravity Code Assist: %w", err)
	}
	return body, nil
}

/**
 * @brief Fetches the paid tier and Google One AI credit snapshot from loadCodeAssist.
 * @param ctx Request context.
 * @param accessToken Antigravity access token.
 * @return Paid tier, or nil when the account has no tier metadata.
 * @return Credit snapshot with unknown amounts when no valid Google One AI entry exists.
 * @return Error when loadCodeAssist fails or returns an invalid response.
 */
func (s *Service) FetchSubscription(ctx context.Context, accessToken string) (*PaidTier, *Credits, error) {
	sampledAt := time.Now().UTC()
	body, err := s.loadCodeAssist(ctx, accessToken)
	if err != nil {
		return nil, nil, err
	}
	return parseSubscription(body, sampledAt)
}

/**
 * @brief Decodes subscription metadata and the first valid Google One AI credit entry.
 * @param body JSON returned by loadCodeAssist.
 * @param sampledAt Time at which the sample was requested.
 * @return Paid tier, or nil when it is absent.
 * @return Credit snapshot, with a zero minimum when the source leaves it unset.
 * @return Error when the subscription response cannot be decoded.
 */
func parseSubscription(body []byte, sampledAt time.Time) (*PaidTier, *Credits, error) {
	var response struct {
		PaidTier *PaidTier `json:"paidTier"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, nil, fmt.Errorf("decode Antigravity paid tier: %w", err)
	}
	var raw struct {
		PaidTier struct {
			AvailableCredits []struct {
				Type    string          `json:"creditType"`
				Balance json.RawMessage `json:"creditAmount"`
				Minimum json.RawMessage `json:"minimumCreditAmountForUsage"`
			} `json:"availableCredits"`
		} `json:"paidTier"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, nil, fmt.Errorf("decode Antigravity credits: %w", err)
	}
	credits := &Credits{SampledAt: sampledAt}
	for _, entry := range raw.PaidTier.AvailableCredits {
		if !strings.EqualFold(entry.Type, "GOOGLE_ONE_AI") {
			continue
		}
		balance := parseCreditAmount(entry.Balance, nil)
		minimum := parseCreditAmount(entry.Minimum, new(float64))
		if balance == nil || minimum == nil {
			continue
		}
		credits.Balance = balance
		credits.Minimum = minimum
		break
	}
	if response.PaidTier == nil {
		return nil, credits, nil
	}
	response.PaidTier.ID = strings.TrimSpace(response.PaidTier.ID)
	response.PaidTier.Name = strings.TrimSpace(response.PaidTier.Name)
	if response.PaidTier.ID == "" && response.PaidTier.Name == "" {
		return nil, credits, nil
	}
	return response.PaidTier, credits, nil
}

/**
 * @brief Reads a finite non-negative credit amount from a protobuf JSON field.
 * @param raw JSON number, decimal string, null, or an omitted field.
 * @param defaultAmount Value to use when the field is omitted, null, or blank.
 * @return Parsed amount or the default for an unset field, or nil for an invalid value.
 */
func parseCreditAmount(raw json.RawMessage, defaultAmount *float64) *float64 {
	text := strings.TrimSpace(string(raw))
	if text == "null" {
		return defaultAmount
	}
	if strings.HasPrefix(text, "\"") {
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil
		}
		text = strings.TrimSpace(text)
	}
	if text == "" {
		return defaultAmount
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return nil
	}
	return &value
}

// FetchUserInfo returns the Google account email.
func (s *Service) FetchUserInfo(ctx context.Context, accessToken string) (string, error) {
	body, err := s.doJSON(ctx, http.MethodGet, s.UserInfoURL, accessToken, nil)
	if err != nil {
		return "", fmt.Errorf("fetch Antigravity user info: %w", err)
	}
	var response struct {
		Email string `json:"email"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return "", fmt.Errorf("decode Antigravity user info: %w", err)
	}
	response.Email = strings.TrimSpace(response.Email)
	if response.Email == "" {
		return "", errors.New("user info: Antigravity response is missing email")
	}
	return response.Email, nil
}

// FetchProjectID resolves the Cloud Code companion project, onboarding when required.
func (s *Service) FetchProjectID(ctx context.Context, accessToken string) (string, error) {
	body, err := s.loadCodeAssist(ctx, accessToken)
	if err != nil {
		return "", err
	}
	return s.projectIDFromCodeAssist(ctx, accessToken, body)
}

func (s *Service) projectIDFromCodeAssist(ctx context.Context, accessToken string, body []byte) (string, error) {
	var response map[string]any
	if err := json.Unmarshal(body, &response); err != nil {
		return "", fmt.Errorf("decode Antigravity Code Assist: %w", err)
	}
	if projectID := extractProjectID(response); projectID != "" {
		return projectID, nil
	}
	return s.onboardUser(ctx, accessToken, defaultTierID(response))
}

/**
 * @brief 从当前账号的 Antigravity 端点获取用于渠道配置的模型列表。
 * @param ctx 请求上下文。
 * @param baseURL 配置的上游地址。
 * @param credential 当前账号凭证。
 * @return 按名称排序的模型 ID，同组思考档优先保留 high。
 * @return 凭证、地址或模型目录不可用时返回错误，成功时为 nil。
 */
func (s *Service) FetchAvailableModels(ctx context.Context, baseURL string, credential *Credential) ([]string, error) {
	if host, err := aicodeEndpoint(baseURL); err != nil {
		return nil, err
	} else if host != "" {
		catalog, _, err := s.FetchAICodeCatalog(ctx, baseURL, credential)
		if err != nil {
			return nil, err
		}
		return filterDiscoveredModels(catalog.availableModelIDs())
	}

	if credential == nil || strings.TrimSpace(credential.AccessToken) == "" {
		return nil, errors.New("models: Antigravity credential is missing access_token")
	}
	projectID := normalizeProjectID(credential.ProjectID)
	if projectID == "" {
		return nil, errors.New("models: Antigravity credential is missing project_id")
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil, errors.New("models: Antigravity base URL is empty")
	}

	body, err := s.doJSON(ctx, http.MethodPost, baseURL+"/"+apiVersion+":fetchAvailableModels", credential.AccessToken, map[string]string{
		"project": projectID,
	})
	if err != nil {
		return nil, fmt.Errorf("fetch Antigravity models: %w", err)
	}
	var response struct {
		Models map[string]json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("decode Antigravity models: %w", err)
	}
	models := make([]string, 0, len(response.Models))
	for rawName := range response.Models {
		name := strings.TrimSpace(rawName)
		if name == "" {
			continue
		}
		models = append(models, name)
	}
	slices.Sort(models)
	return filterDiscoveredModels(models)
}

/**
 * @brief 排除黑名单和重复思考档，普通 high 优先于同一模型的 tiered-high。
 * @param models 当前账号新生成的可选模型列表，原地筛选，不修改推理使用的上游目录。
 * @return 保留原始大小写和顺序的模型列表。
 * @return 过滤后没有可选模型时返回错误，成功时为 nil。
 */
func filterDiscoveredModels(models []string) ([]string, error) {
	hasHigh := make(map[string]bool)
	for _, id := range models {
		if family, ok := strings.CutSuffix(strings.ToLower(id), "-high"); ok {
			hasHigh[family] = true
		}
	}
	models = slices.DeleteFunc(models, func(id string) bool {
		id = strings.ToLower(id)
		if _, blocked := unavailableModelIDs[id]; blocked {
			return true
		}
		if family, tiered := strings.CutSuffix(id, "-tiered-high"); tiered {
			return hasHigh[family]
		}
		sep := strings.LastIndexByte(id, '-')
		if sep <= 0 || !hasHigh[id[:sep]] {
			return false
		}
		switch id[sep+1:] {
		case "minimal", "low", "medium", "xhigh", "max":
			return true
		}
		return false
	})
	if len(models) == 0 {
		return nil, errors.New("models: Antigravity returned an empty model list")
	}
	return models, nil
}

/**
 * @brief Starts onboarding once and polls the named operation on the same Cloud Code origin.
 * @param ctx Caller cancellation and deadline.
 * @param accessToken Broad Google account bearer.
 * @param tierID Tier reported by loadCodeAssist.
 * @return Project assigned by a completed operation, or an empty string on failure.
 * @return Upstream, polling timeout, or invalid operation response error.
 */
func (s *Service) onboardUser(ctx context.Context, accessToken, tierID string) (string, error) {
	ctx, cancel := requestContext(ctx)
	defer cancel()
	request := map[string]any{
		"tierId":   tierID,
		"metadata": map[string]string{"ideType": "ANTIGRAVITY"},
	}
	base := s.cloudCodeBaseURL() + "/" + apiVersion
	body, err := s.doJSON(ctx, http.MethodPost, base+":onboardUser", accessToken, request)
	if err != nil {
		return "", fmt.Errorf("onboard Antigravity user: %w", err)
	}
	attempts := s.OnboardPollAttempts
	if attempts <= 0 {
		attempts = 5
	}
	var pollURL string
	for attempt := 0; ; attempt++ {
		var response struct {
			Done     bool           `json:"done"`
			Name     string         `json:"name"`
			Response map[string]any `json:"response"`
		}
		if err := json.Unmarshal(body, &response); err != nil {
			return "", fmt.Errorf("decode Antigravity onboarding: %w", err)
		}
		if response.Done {
			if projectID := extractProjectID(response.Response); projectID != "" {
				return projectID, nil
			}
			return "", errors.New("onboarding: Antigravity response is missing project_id")
		}
		if attempt == attempts {
			return "", errors.New("onboarding: Antigravity did not complete")
		}
		if attempt == 0 {
			name := strings.TrimPrefix(strings.TrimSpace(response.Name), "/")
			name = strings.TrimPrefix(name, apiVersion+"/")
			if len(name) > 512 || !onboardOperationName.MatchString(name) {
				return "", errors.New("onboarding: Antigravity response has invalid operation name")
			}
			for segment := range strings.SplitSeq(name, "/") {
				if segment == "." || segment == ".." {
					return "", errors.New("onboarding: Antigravity response has invalid operation name")
				}
			}
			pollURL = base + "/" + name
		}
		if err := s.Sleep(ctx, 2*time.Second); err != nil {
			return "", err
		}
		body, err = s.doJSON(ctx, http.MethodGet, pollURL, accessToken, nil)
		if err != nil {
			return "", fmt.Errorf("poll Antigravity onboarding: %w", err)
		}
	}
}

/**
 * @brief Operation names are relative identifiers and may contain nested path segments.
 */
var onboardOperationName = regexp.MustCompile(`^[A-Za-z0-9_.:~-]+(?:/[A-Za-z0-9_.:~-]+)*$`)

/**
 * @brief 标记需要协商标准 OAuth 传输协议的 token 请求。
 */
type tokenRequestContextKey struct{}

/**
 * @brief 区分 OAuth token 交换和使用 Cloud Code 传输的其他请求。
 * @param req 由 HTTP 客户端交给传输层的请求。
 * @return 由 Antigravity 服务发起的 token 端点请求返回 true。
 */
func IsTokenRequest(req *http.Request) bool {
	return req.Context().Value(tokenRequestContextKey{}) == true
}

/**
 * @brief 向 OAuth token 端点提交授权或刷新表单。
 * @param ctx 调用方的取消和截止时间。
 * @param values 已构造的 OAuth 表单。
 * @return 令牌凭证，失败时为 nil。
 * @return 配置、网络或上游响应无效时返回错误，端点拒绝返回 tokenEndpointError。
 * @note User-Agent 由标准 HTTP 传输按协商结果生成。
 */
func (s *Service) requestToken(ctx context.Context, values url.Values) (*Credential, error) {
	requestedAt := time.Now().UTC()
	body, err := s.postToken(ctx, values, maxResponseBytes)
	if err != nil {
		return nil, err
	}
	var token *struct {
		AccessToken  string          `json:"access_token"`
		RefreshToken string          `json:"refresh_token"`
		ExpiresIn    int64           `json:"expires_in"`
		Scope        string          `json:"scope"`
		Error        json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(body, &token); err != nil || token == nil || len(token.Error) > 0 && string(token.Error) != "null" {
		return nil, errors.New("token: Antigravity returned an invalid response")
	}
	token.AccessToken = strings.TrimSpace(token.AccessToken)
	if token.AccessToken == "" {
		return nil, errors.New("token: Antigravity response is missing access_token")
	}
	if token.ExpiresIn <= 0 {
		return nil, errors.New("token: Antigravity response has invalid expires_in")
	}
	token.ExpiresIn = min(token.ExpiresIn, int64(maxOAuthTokenTTL/time.Second))
	expiresAt := requestedAt.Add(time.Duration(token.ExpiresIn) * time.Second)
	if !expiresAt.After(time.Now()) {
		return nil, errors.New("token: Antigravity access token expired during exchange")
	}
	return &Credential{
		Type: ChannelType, AccessToken: token.AccessToken, RefreshToken: token.RefreshToken,
		ExpiresIn: token.ExpiresIn, Timestamp: requestedAt.UnixMilli(),
		Expired: expiresAt.Format(time.RFC3339), Scope: strings.TrimSpace(token.Scope),
	}, nil
}

/**
 * @brief 通过同一渠道的 OAuth 传输向 Google 提交表单，不跟随重定向。
 * @param ctx 请求上下文。
 * @param values OAuth grant 表单。
 * @param maxBytes 响应正文的最大字节数。
 * @return 成功交换的 JSON 正文；失败时为 nil。
 * @return 配置、传输、响应大小或上游 HTTP 状态错误。
 */
func (s *Service) postToken(ctx context.Context, values url.Values, maxBytes int64) ([]byte, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	requestCtx, cancel := requestContext(ctx)
	defer cancel()
	requestCtx = context.WithValue(requestCtx, tokenRequestContextKey{}, true)
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, s.TokenURL, strings.NewReader(values.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build Antigravity token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := *s.Client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token: Antigravity request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read Antigravity token response: %w", err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		retryAfter := antigravityRetryAfter(resp.Header, time.Now())
		if int64(len(body)) > maxBytes {
			body = body[:maxBytes]
		}
		return nil, &tokenEndpointError{statusCode: resp.StatusCode, responseBody: string(body), retryAfter: retryAfter}
	}
	if int64(len(body)) > maxBytes {
		return nil, errors.New("token: Antigravity response exceeded size limit")
	}
	return body, nil
}

/**
 * @brief 优先采用 OAuth 与控制面提供的毫秒重试提示。
 * @param headers 上游响应头。
 * @param now 相对延迟的起始时间。
 * @return 最早恢复时间，提示缺失或无效返回零值。
 */
func antigravityRetryAfter(headers http.Header, now time.Time) time.Time {
	raw := strings.TrimSpace(headers.Get("Retry-After-Ms"))
	if millis, err := strconv.ParseInt(raw, 10, 64); err == nil && millis >= 0 && millis <= math.MaxInt64/int64(time.Millisecond) {
		return now.Add(time.Duration(millis) * time.Millisecond)
	}
	until, _ := util.ParseRetryAfterHint(headers, now)
	return until
}

/**
 * @brief Recognizes explicit terminal rejection of an Antigravity Google refresh grant.
 * @param status Actual token endpoint HTTP status.
 * @param body Token endpoint response.
 * @return True when Google identifies expired or revoked credentials or an invalid OAuth client.
 */
func IsTerminalOAuthGrantError(status int, body string) bool {
	if status != http.StatusBadRequest && status != http.StatusUnauthorized && status != http.StatusForbidden {
		return false
	}
	var failure struct {
		Code        string `json:"error"`
		Subtype     string `json:"error_subtype"`
		Description string `json:"error_description"`
	}
	if json.Unmarshal([]byte(body), &failure) != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(failure.Code)) {
	case "invalid_client", "unauthorized_client", "invalid_rapt", "token_revoked", "refresh_token_revoked", "refresh_token_expired":
		return true
	case "invalid_grant":
		if strings.EqualFold(strings.TrimSpace(failure.Subtype), "invalid_rapt") {
			return true
		}
		switch strings.TrimSuffix(strings.ToLower(strings.TrimSpace(failure.Description)), ".") {
		case "token has been expired or revoked", "refresh token expired", "refresh token revoked", "refresh token has been revoked":
			return true
		}
	}
	return false
}

/**
 * @brief Sends bearer-authenticated Google metadata requests without redirects.
 * @param ctx Caller cancellation and deadline.
 * @param method HTTP method.
 * @param endpoint Metadata endpoint.
 * @param accessToken Account bearer.
 * @param payload Request JSON, or nil for no body.
 * @return Response body on success, nil on failure.
 * @return Configuration, transport, body size, HTTP or in-band Google RPC error.
 */
func (s *Service) doJSON(ctx context.Context, method, endpoint, accessToken string, payload any) ([]byte, error) {
	requestCtx, cancel := requestContext(ctx)
	defer cancel()
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = strings.NewReader(string(raw))
	}
	req, err := http.NewRequestWithContext(requestCtx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", s.RequestUserAgent())
	client := *s.Client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxResponseBytes {
		return nil, errors.New("antigravity metadata response exceeded size limit")
	}
	if failure := metadataRPCFailure(resp.StatusCode, resp.Header, raw); failure != nil {
		return nil, failure
	}
	return raw, nil
}

/**
 * @brief 保留 Antigravity 元数据的真实 HTTP 失败和内嵌的 RPC 失败。
 * @param status 元数据响应的实际 HTTP 状态。
 * @param headers 原始 HTTP 响应头。
 * @param raw 元数据响应正文。
 * @return 带原始错误详情的失败，成功时为空。
 */
func metadataRPCFailure(status int, headers http.Header, raw []byte) *MetadataError {
	rpcStatus := ""
	for failure := range RPCErrorObjects(raw) {
		rpcStatus = failure.Get("status").Str
		if status >= http.StatusOK && status < http.StatusMultipleChoices {
			rpcCode, _ := strconv.Atoi(failure.Get("code").Raw)
			status = googleRPCErrorStatus(rpcCode, rpcStatus)
		}
		break
	}
	if status >= http.StatusOK && status < http.StatusMultipleChoices {
		return nil
	}
	return &MetadataError{HTTPStatus: status, Code: rpcStatus, body: string(raw), retryAfter: antigravityRetryAfter(headers, time.Now())}
}

/**
 * @brief Maps a Google RPC error in an HTTP success response to its HTTP equivalent.
 * @param code Numeric HTTP or gRPC status.
 * @param status Canonical gRPC status name.
 * @return HTTP equivalent, or HTTP 502 for an unrecognized error.
 */
func googleRPCErrorStatus(code int, status string) int {
	if code >= 400 && code <= 599 {
		return code
	}
	for i, mapped := range [...]struct {
		name string
		http int
	}{
		{"CANCELLED", 499},
		{"UNKNOWN", http.StatusInternalServerError},
		{"INVALID_ARGUMENT", http.StatusBadRequest},
		{"DEADLINE_EXCEEDED", http.StatusGatewayTimeout},
		{"NOT_FOUND", http.StatusNotFound},
		{"ALREADY_EXISTS", http.StatusConflict},
		{"PERMISSION_DENIED", http.StatusForbidden},
		{"RESOURCE_EXHAUSTED", http.StatusTooManyRequests},
		{"FAILED_PRECONDITION", http.StatusBadRequest},
		{"ABORTED", http.StatusConflict},
		{"OUT_OF_RANGE", http.StatusBadRequest},
		{"UNIMPLEMENTED", http.StatusNotImplemented},
		{"INTERNAL", http.StatusInternalServerError},
		{"UNAVAILABLE", http.StatusServiceUnavailable},
		{"DATA_LOSS", http.StatusInternalServerError},
		{"UNAUTHENTICATED", http.StatusUnauthorized},
	} {
		if code == i+1 || code == 0 && status == mapped.name {
			return mapped.http
		}
	}
	return http.StatusBadGateway
}

func (s *Service) validate() error {
	if strings.TrimSpace(s.AuthorizationURL) == "" || strings.TrimSpace(s.TokenURL) == "" ||
		strings.TrimSpace(s.UserInfoURL) == "" || strings.TrimSpace(s.DailyAPIBaseURL) == "" ||
		strings.TrimSpace(s.ClientID) == "" || strings.TrimSpace(s.ClientSecret) == "" ||
		strings.TrimSpace(s.RedirectURI) == "" {
		return errors.New("oauth: Antigravity service configuration is incomplete")
	}
	if s.Sleep == nil {
		return errors.New("oauth: Antigravity sleep function is unavailable")
	}
	return nil
}

func requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, defaultRequestTimeout)
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

/**
 * @brief Select the first valid companion project from a Cloud Code response.
 * @param data Decoded loadCodeAssist or completed onboarding response.
 * @return Bare project ID, or empty when the response has no usable project.
 */
func extractProjectID(data map[string]any) string {
	for _, key := range []string{"cloudaicompanionProject", "projectId", "project"} {
		switch value := data[key].(type) {
		case string:
			if id := normalizeProjectID(value); id != "" {
				return id
			}
		case map[string]any:
			rawID, _ := value["id"].(string)
			if id := normalizeProjectID(rawID); id != "" {
				return id
			}
		}
	}
	return ""
}

func defaultTierID(data map[string]any) string {
	if tiers, ok := data["allowedTiers"].([]any); ok {
		for _, raw := range tiers {
			tier, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			isDefault, _ := tier["isDefault"].(bool)
			id, _ := tier["id"].(string)
			if isDefault && strings.TrimSpace(id) != "" {
				return strings.TrimSpace(id)
			}
		}
	}
	if currentTier, ok := data["currentTier"].(map[string]any); ok {
		if id, _ := currentTier["id"].(string); strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id)
		}
	}
	return "free-tier"
}
