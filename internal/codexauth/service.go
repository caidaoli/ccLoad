// Package codexauth implements the refreshable OAuth and static access-token
// credential lifecycles used by Codex channels.
package codexauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"ccLoad/internal/util"
)

// Production Codex OAuth endpoints and public client configuration.
const (
	DefaultAuthorizationURL = "https://auth.openai.com/oauth/authorize"
	DefaultTokenURL         = "https://auth.openai.com/oauth/token"
	DefaultWhoAmIURL        = "https://auth.openai.com/api/accounts/v1/user-auth-credential/whoami"
	DefaultClientID         = "app_EMoamEEZ73f0CkXaXp7hrann"
	DefaultRedirectURI      = "http://localhost:1455/auth/callback"
	DefaultClientVersion    = "0.172.0"
	DefaultOriginator       = "codex-tui"
	DefaultUserAgent        = DefaultOriginator + "/" + DefaultClientVersion + " (Mac OS 27.2.1; arm64) iTerm.app/3.7.8beta2 (" + DefaultOriginator + "; " + DefaultClientVersion + ")"
	defaultTokenTimeout     = 30 * time.Second
	maxTokenResponseBytes   = 1 << 20
)

// PKCE is one RFC 7636 verifier/challenge pair.
type PKCE struct {
	Verifier  string
	Challenge string
}

// Service exchanges OAuth tokens and validates static Codex access tokens.
type Service struct {
	Client           *http.Client
	AuthorizationURL string
	TokenURL         string
	WhoAmIURL        string
	ClientID         string
	RedirectURI      string
}

type tokenEndpointError struct {
	statusCode   int
	responseBody string
	retryAfter   time.Time
}

type personalAccessTokenEndpointError struct {
	statusCode   int
	responseBody string
}

func (e *personalAccessTokenEndpointError) Error() string {
	if e == nil {
		return "Codex personal access token validation failed"
	}
	if e.statusCode == http.StatusUnauthorized || e.statusCode == http.StatusForbidden {
		return "Codex personal access token is invalid or expired"
	}
	return fmt.Sprintf("Codex personal access token validation returned HTTP %d", e.statusCode)
}

func (e *personalAccessTokenEndpointError) UpstreamResponseBody() string {
	if e == nil {
		return ""
	}
	return e.responseBody
}

func (e *personalAccessTokenEndpointError) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.statusCode
}

func (e *tokenEndpointError) Error() string {
	if e == nil {
		return "codex token endpoint request failed"
	}
	return fmt.Sprintf("codex token endpoint returned HTTP %d", e.statusCode)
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
 * @return 有效的 Retry-After 截止时间；缺失或无效时为零。
 */
func (e *tokenEndpointError) RetryAfter() time.Time { return e.retryAfter }

/**
 * @brief 判断上游或持久化回执是否明确拒绝了 Codex 刷新 grant
 * @param err 刷新错误
 * @return 明确拒绝时返回 true；不确定结果或客户端配置错误不视为个人凭据失效
 */
func IsTerminalRefreshError(err error) bool {
	if IsRefreshOutcomeUnknown(err) {
		return false
	}
	if _, rejected := errors.AsType[*refreshGrantRejectedError](err); rejected {
		return true
	}
	var endpoint *tokenEndpointError
	if !errors.As(err, &endpoint) || endpoint == nil {
		return false
	}
	if endpoint.statusCode != http.StatusBadRequest && endpoint.statusCode != http.StatusForbidden && endpoint.statusCode != http.StatusUnauthorized {
		return false
	}
	var payload struct {
		Error json.RawMessage `json:"error"`
		Code  string          `json:"code"`
	}
	if json.Unmarshal([]byte(endpoint.responseBody), &payload) != nil {
		return endpoint.statusCode == http.StatusUnauthorized
	}
	code := payload.Code
	var errorCode string
	if json.Unmarshal(payload.Error, &errorCode) == nil {
		code = errorCode
	} else {
		var detail struct {
			Code string `json:"code"`
			Type string `json:"type"`
		}
		if json.Unmarshal(payload.Error, &detail) == nil {
			if detail.Code != "" {
				code = detail.Code
			} else if code == "" {
				code = detail.Type
			}
		}
	}
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "invalid_client" {
		return false
	}
	if endpoint.statusCode == http.StatusUnauthorized {
		return true
	}
	switch code {
	case "invalid_grant", "invalid_token", "invalid_refresh_token", "refresh_token_expired",
		"refresh_token_revoked", "expired_token", "refresh_token_reused", "refresh_token_invalidated", "token_revoked":
		return true
	default:
		return false
	}
}

// NewService returns the production Codex OAuth service.
func NewService(client *http.Client) *Service {
	if client == nil {
		client = http.DefaultClient
	}
	return &Service{
		Client:           client,
		AuthorizationURL: DefaultAuthorizationURL,
		TokenURL:         DefaultTokenURL,
		WhoAmIURL:        DefaultWhoAmIURL,
		ClientID:         DefaultClientID,
		RedirectURI:      DefaultRedirectURI,
	}
}

// ValidatePersonalAccessToken resolves the immutable account identity attached
// to an at-* Codex token. PAT credentials intentionally contain no OAuth
// refresh token or expiry metadata.
func (s *Service) ValidatePersonalAccessToken(ctx context.Context, accessToken string) (*Credential, error) {
	if strings.TrimSpace(s.WhoAmIURL) == "" {
		return nil, errors.New("codex personal access token validation is unavailable")
	}
	accessToken = strings.TrimSpace(accessToken)
	if !strings.HasPrefix(accessToken, personalAccessTokenPrefix) {
		return nil, errors.New("codex personal access token must start with at-")
	}
	requestCtx, cancel := context.WithTimeout(ctx, defaultTokenTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, s.WhoAmIURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build Codex personal access token validation request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Originator", DefaultOriginator)
	req.Header.Set("User-Agent", DefaultUserAgent)

	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("validate Codex personal access token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read Codex personal access token validation response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &personalAccessTokenEndpointError{statusCode: resp.StatusCode, responseBody: string(body)}
	}

	var whoami struct {
		Email                   string `json:"email"`
		ChatGPTUserID           string `json:"chatgpt_user_id"`
		ChatGPTAccountID        string `json:"chatgpt_account_id"`
		ChatGPTPlanType         string `json:"chatgpt_plan_type"`
		ChatGPTAccountIsFedRAMP *bool  `json:"chatgpt_account_is_fedramp"`
	}
	if err := json.Unmarshal(body, &whoami); err != nil {
		return nil, fmt.Errorf("decode Codex personal access token validation response: %w", err)
	}
	required := map[string]string{
		"email":              whoami.Email,
		"chatgpt_user_id":    whoami.ChatGPTUserID,
		"chatgpt_account_id": whoami.ChatGPTAccountID,
		"chatgpt_plan_type":  whoami.ChatGPTPlanType,
	}
	for name, value := range required {
		if strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("codex personal access token validation response is missing %s", name)
		}
	}
	if whoami.ChatGPTAccountIsFedRAMP == nil {
		return nil, errors.New("codex personal access token validation response is missing chatgpt_account_is_fedramp")
	}
	credential := &Credential{
		Type:           ChannelType,
		AuthMode:       AuthModePersonalAccessToken,
		AccessToken:    accessToken,
		Email:          whoami.Email,
		ChatGPTUserID:  whoami.ChatGPTUserID,
		AccountID:      whoami.ChatGPTAccountID,
		PlanType:       whoami.ChatGPTPlanType,
		AccountFedRAMP: *whoami.ChatGPTAccountIsFedRAMP,
	}
	if err := credential.Normalize(); err != nil {
		return nil, err
	}
	return credential, nil
}

// GeneratePKCE returns a high-entropy S256 verifier/challenge pair.
func GeneratePKCE() (PKCE, error) {
	random := make([]byte, 96)
	if _, err := rand.Read(random); err != nil {
		return PKCE{}, fmt.Errorf("generate PKCE verifier: %w", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(random)
	digest := sha256.Sum256([]byte(verifier))
	return PKCE{
		Verifier:  verifier,
		Challenge: base64.RawURLEncoding.EncodeToString(digest[:]),
	}, nil
}

// GenerateState returns an unguessable OAuth state value.
func GenerateState() (string, error) {
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate OAuth state: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(random), nil
}

// AuthorizationLink builds the Codex authorization URL for a PKCE session.
func (s *Service) AuthorizationLink(state string, pkce PKCE) (string, error) {
	if err := s.validate(); err != nil {
		return "", err
	}
	if strings.TrimSpace(state) == "" {
		return "", errors.New("oauth state is required")
	}
	if pkce.Verifier == "" || pkce.Challenge == "" {
		return "", errors.New("PKCE verifier and challenge are required")
	}

	parsed, err := url.Parse(s.AuthorizationURL)
	if err != nil {
		return "", fmt.Errorf("parse authorization URL: %w", err)
	}
	query := parsed.Query()
	query.Set("client_id", s.ClientID)
	query.Set("response_type", "code")
	query.Set("redirect_uri", s.RedirectURI)
	query.Set("scope", "openid email profile offline_access")
	query.Set("state", state)
	query.Set("code_challenge", pkce.Challenge)
	query.Set("code_challenge_method", "S256")
	query.Set("prompt", "login")
	query.Set("id_token_add_organizations", "true")
	query.Set("codex_cli_simplified_flow", "true")
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

/**
 * @brief 将授权码交换为可持久化的 Codex 凭据
 * @param ctx 交换上下文
 * @param code OAuth 授权码
 * @param pkce 授权会话对应的 PKCE 验证信息
 * @return 交换成功的凭据；失败时返回 nil
 * @return 配置、授权输入或上游交换错误
 */
func (s *Service) ExchangeCode(ctx context.Context, code string, pkce PKCE) (*Credential, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(code) == "" {
		return nil, errors.New("authorization code is required")
	}
	if pkce.Verifier == "" {
		return nil, errors.New("PKCE verifier is required")
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {s.ClientID},
		"code":          {strings.TrimSpace(code)},
		"redirect_uri":  {s.RedirectURI},
		"code_verifier": {pkce.Verifier},
	}
	return s.requestToken(ctx, "application/x-www-form-urlencoded", []byte(form.Encode()), false)
}

/**
 * @brief 在持久化提交权与回执保护下交换 Codex 刷新 token
 * @param ctx 请求上下文；取消后仍保存回执或释放确证未发送的提交权
 * @param refreshToken 已规范化的刷新 token
 * @param journal 权威凭据存储，与凭据一同备份和恢复
 * @return 新凭据或已记录的未过期轮换结果；失败时返回 nil
 * @return 确证未发送且已释放时返回 RefreshPreSendError；明确拒绝返回永久错误，结果无法确认时返回 RefreshOutcomeUnknownError
 * @note 同一 grant 只能提交一次；仅原 owner 确证未发送可释放；无回执或回执过期时必须恢复结果或重新授权。
 * @details 与原生 Codex 一致，刷新使用不含 scope 的 JSON 请求，授权码交换继续使用表单。
 */
func (s *Service) Refresh(ctx context.Context, refreshToken string, journal RefreshJournal) (*Credential, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(refreshToken) == "" {
		return nil, errors.New("refresh token is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(map[string]string{
		"client_id":     s.ClientID,
		"grant_type":    "refresh_token",
		"refresh_token": refreshToken,
	})
	if err != nil {
		return nil, fmt.Errorf("encode Codex refresh request: %w", err)
	}
	key := RefreshGrantKey(s.ClientID, refreshToken)
	owner := rand.Text()
	claimed, err := journal.RefreshClaim(ctx, key, owner)
	if err != nil {
		return nil, &RefreshOutcomeUnknownError{stage: "claim", cause: err}
	}
	if !claimed {
		credential, exists, err := readRefreshReceipt(ctx, journal, key, s.ClientID)
		if !exists && err == nil {
			return nil, &RefreshPreSendError{stage: "claim_released"}
		}
		return credential, err
	}
	credential, refreshErr := s.requestToken(ctx, "application/json", payload, true)
	receiptCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultTokenTimeout)
	defer cancel()
	if IsRefreshPreSendError(refreshErr) {
		if err := journal.RefreshRelease(receiptCtx, key, owner); err != nil {
			return nil, errors.Join(refreshErr, &RefreshOutcomeUnknownError{stage: "claim_release", cause: err})
		}
		return nil, refreshErr
	}
	receipt := refreshReceipt{Credential: credential}
	if refreshErr != nil {
		if unknown, ok := errors.AsType[*RefreshOutcomeUnknownError](refreshErr); ok {
			receipt.Stage = unknown.stage
		} else {
			receipt.Rejected = true
		}
	} else if credential.RefreshToken == "" {
		credential.RefreshToken = refreshToken
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return nil, &RefreshOutcomeUnknownError{stage: "receipt_encode", cause: err}
	}
	if err := journal.RefreshComplete(receiptCtx, key, raw); err != nil {
		return nil, &RefreshOutcomeUnknownError{stage: "receipt_write", cause: err}
	}
	return credential, refreshErr
}

func (s *Service) validate() error {
	if strings.TrimSpace(s.AuthorizationURL) == "" || strings.TrimSpace(s.TokenURL) == "" ||
		strings.TrimSpace(s.ClientID) == "" || strings.TrimSpace(s.RedirectURI) == "" {
		return errors.New("codex OAuth service configuration is incomplete")
	}
	return nil
}

/**
 * @brief 执行授权码或刷新交换，区分确证未发送和不可重放的失败阶段
 * @param ctx 交换上下文
 * @param contentType OAuth 请求的内容类型
 * @param payload 已编码的授权请求
 * @param refreshing 是否执行已 claim 的 refresh grant
 * @return 上游颁发的凭据，失败时返回 nil
 * @return 请求、响应或校验错误；刷新时返回 RefreshPreSendError、RefreshOutcomeUnknownError 或明确拒绝错误
 */
func (s *Service) requestToken(ctx context.Context, contentType string, payload []byte, refreshing bool) (*Credential, error) {
	tokenCtx, cancel := context.WithTimeout(ctx, defaultTokenTimeout)
	defer cancel()
	tokenError := func(stage string, cause error) error {
		if refreshing {
			return &RefreshOutcomeUnknownError{stage: stage, cause: cause}
		}
		return cause
	}

	req, err := http.NewRequestWithContext(tokenCtx, http.MethodPost, s.TokenURL, bytes.NewReader(payload))
	if err != nil {
		if refreshing {
			return nil, &RefreshPreSendError{stage: "request_create", cause: err}
		}
		return nil, tokenError("request_create", fmt.Errorf("build Codex token request: %w", err))
	}
	// Native Codex sends token requests through its default client: reqwest's
	// Accept plus the originator and User-Agent it sends everywhere.
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Originator", DefaultOriginator)
	req.Header.Set("User-Agent", DefaultUserAgent)

	client := s.Client
	var sawPreConn, sawConnReady, sawBodyRead atomic.Bool
	var wireConn atomic.Pointer[refreshWireConn]
	var startBytes atomic.Int64
	if refreshing {
		if err := tokenCtx.Err(); err != nil {
			return nil, &RefreshPreSendError{stage: "request_context", cause: err}
		}
		req.GetBody = nil
		req.Body = &refreshBodyReadTracker{body: req.Body, readSeen: &sawBodyRead}
		traceCtx := context.WithValue(req.Context(), refreshTransportContextKey{}, true)
		req = req.WithContext(httptrace.WithClientTrace(traceCtx, &httptrace.ClientTrace{
			GetConn:           func(string) { sawPreConn.Store(true) },
			DNSStart:          func(httptrace.DNSStartInfo) { sawPreConn.Store(true) },
			ConnectStart:      func(string, string) { sawPreConn.Store(true) },
			TLSHandshakeStart: func() { sawPreConn.Store(true) },
			GotConn: func(info httptrace.GotConnInfo) {
				sawConnReady.Store(true)
				if conn := trackedRefreshWireConn(info.Conn); conn != nil && !info.Reused {
					startBytes.Store(conn.written.Load())
					wireConn.Store(conn)
				}
			},
			WroteHeaderField: func(string, []string) { sawConnReady.Store(true) },
			WroteHeaders:     func() { sawConnReady.Store(true) },
			WroteRequest: func(info httptrace.WroteRequestInfo) {
				if info.Err == nil {
					sawConnReady.Store(true)
				}
			},
		}))
		isolated := *client
		isolated.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		base := client.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		if transport, ok := base.(*http.Transport); ok {
			isolated.Transport = refreshRoundTripper{transport}
		}
		client = &isolated
	}
	resp, err := client.Do(req)
	if err != nil {
		if refreshing {
			if !sawConnReady.Load() && !sawBodyRead.Load() {
				_, dnsError := errors.AsType[*net.DNSError](err)
				opError, networkError := errors.AsType[*net.OpError](err)
				if sawPreConn.Load() || dnsError || (networkError && opError.Op == "dial") {
					return nil, &RefreshPreSendError{stage: "connect", cause: err}
				}
			}
			if conn := wireConn.Load(); conn != nil && conn.proveUnsent(startBytes.Load()) {
				return nil, &RefreshPreSendError{stage: "write-zero", cause: err}
			}
		}
		return nil, tokenError("transport", fmt.Errorf("codex token request: %w", err))
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponseBytes))
	if err != nil {
		return nil, tokenError("response_read", fmt.Errorf("read Codex token response: %w", err))
	}
	if resp.StatusCode != http.StatusOK {
		retryAfter, _ := util.ParseRetryAfter(resp.Header, time.Now())
		endpointErr := &tokenEndpointError{statusCode: resp.StatusCode, responseBody: string(body), retryAfter: retryAfter}
		if refreshing && !IsTerminalRefreshError(endpointErr) {
			return nil, tokenError("response_status", endpointErr)
		}
		return nil, endpointErr
	}

	var token struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &token); err != nil {
		return nil, tokenError("response_decode", fmt.Errorf("decode Codex token response: %w", err))
	}
	if strings.TrimSpace(token.AccessToken) == "" {
		return nil, tokenError("response_validate", errors.New("codex token response is missing access_token"))
	}
	if token.ExpiresIn <= 0 {
		return nil, tokenError("response_validate", errors.New("codex token response has invalid expires_in"))
	}

	credential := &Credential{
		Type:         ChannelType,
		IDToken:      token.IDToken,
		AccessToken:  token.AccessToken,
		RefreshToken: token.RefreshToken,
		Expired:      time.Now().UTC().Add(time.Duration(token.ExpiresIn) * time.Second).Format(time.RFC3339),
		LastRefresh:  time.Now().UTC().Format(time.RFC3339),
	}
	if claims, parseErr := parseIDToken(token.IDToken); parseErr == nil {
		credential.ChatGPTUserID = claims.Auth.ChatGPTUserID
		credential.AccountID = claims.Auth.ChatGPTAccountID
		credential.Email = claims.Email
		credential.PlanType = claims.Auth.ChatGPTPlanType
	}
	return credential, nil
}

/**
 * @brief 跟踪刷新正文是否已交给传输层，防止缺少 trace 的传输错误被误判为未发送
 */
type refreshBodyReadTracker struct {
	body     io.ReadCloser ///< 原始请求正文
	readSeen *atomic.Bool  ///< 传输层开始读取正文时置为 true
}

/**
 * @brief 在交付正文前记录刷新 grant 已可能发送
 * @param p 接收正文的缓冲区
 * @return 实际读取的字节数，EOF 时可为零
 * @return 原始正文读取错误，包括 io.EOF
 * @note 并发安全地发布已读取状态。
 */
func (r *refreshBodyReadTracker) Read(p []byte) (int, error) {
	r.readSeen.Store(true)
	return r.body.Read(p)
}

/**
 * @brief 关闭原始刷新正文
 * @return 原始正文关闭错误，成功时为 nil
 */
func (r *refreshBodyReadTracker) Close() error { return r.body.Close() }

type idTokenClaims struct {
	Email string `json:"email"`
	Auth  struct {
		ChatGPTUserID                  string `json:"chatgpt_user_id"`
		ChatGPTAccountID               string `json:"chatgpt_account_id"`
		ChatGPTPlanType                string `json:"chatgpt_plan_type"`
		ChatGPTSubscriptionActiveStart any    `json:"chatgpt_subscription_active_start"`
		ChatGPTSubscriptionActiveUntil any    `json:"chatgpt_subscription_active_until"`
	} `json:"https://api.openai.com/auth"`
}

func parseIDToken(token string) (idTokenClaims, error) {
	var claims idTokenClaims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return claims, errors.New("invalid ID token format")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return claims, fmt.Errorf("decode ID token claims: %w", err)
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return claims, fmt.Errorf("decode ID token JSON: %w", err)
	}
	return claims, nil
}
