// Package anthropicauth implements Anthropic's public Claude Code OAuth flow.
package anthropicauth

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
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"ccLoad/internal/util"
)

const (
	// ClientID is Anthropic's public Claude Code OAuth client identifier.
	ClientID = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	// AuthorizationURL starts Anthropic's hosted authorization flow.
	AuthorizationURL = "https://claude.com/cai/oauth/authorize"
	// TokenURL exchanges authorization codes and refresh tokens.
	TokenURL = "https://platform.claude.com/v1/oauth/token"
	// RedirectURI is Anthropic's hosted callback page where users copy the code.
	RedirectURI = "https://platform.claude.com/oauth/code/callback"
	// Scope is the full Claude Code OAuth permission set.
	Scope = "org:create_api_key user:profile user:inference user:sessions:claude_code user:mcp_servers user:file_upload user:plugins"
	// DefaultUpstreamURL is Anthropic's public Messages API origin.
	DefaultUpstreamURL   = "https://api.anthropic.com"
	defaultTokenTimeout  = 60 * time.Second
	maxTokenResponseSize = 1 << 20
	unsentRetryDelay     = time.Second ///< 请求未写出时重试前的等待，避开同一瞬时的握手故障
)

/**
 * @brief 令牌端点确认 Anthropic 账号受限，旧令牌也不再用于推理。
 */
var ErrAccountOnHold = errors.New("account_on_hold")

// PKCE is one S256 verifier/challenge pair.
type PKCE struct {
	Verifier  string
	Challenge string
}

// Service exchanges Anthropic authorization codes and refresh tokens.
type Service struct {
	Client           *http.Client
	AuthorizationURL string
	TokenURL         string
	ClientID         string
	RedirectURI      string
	Scope            string
	Now              func() time.Time
}

type upstreamResponseError struct {
	operation    string
	statusCode   int
	responseBody string
	retryAfter   time.Time
}

func (e *upstreamResponseError) Error() string {
	if e == nil {
		return "anthropic upstream request failed"
	}
	return fmt.Sprintf("anthropic %s returned HTTP %d", e.operation, e.statusCode)
}

// UpstreamResponseBody returns the bounded response body for an explicitly authorized caller.
func (e *upstreamResponseError) UpstreamResponseBody() string {
	if e == nil {
		return ""
	}
	return e.responseBody
}

// StatusCode exposes the upstream status without exposing the private error type.
func (e *upstreamResponseError) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.statusCode
}

/**
 * @brief 返回令牌端点给出的恢复时间。
 * @return Retry-After 截止时间；缺失或无法解析时为零。
 */
func (e *upstreamResponseError) RetryAfter() time.Time { return e.retryAfter }

// NewService returns the production Anthropic OAuth service.
func NewService(client *http.Client) *Service {
	if client == nil {
		client = http.DefaultClient
	}
	return &Service{
		Client: client, AuthorizationURL: AuthorizationURL, TokenURL: TokenURL,
		ClientID: ClientID, RedirectURI: RedirectURI, Scope: Scope, Now: time.Now,
	}
}

// GenerateState returns an unguessable OAuth state value.
func GenerateState() (string, error) {
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate Anthropic OAuth state: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(random), nil
}

// GeneratePKCE returns a high-entropy S256 verifier/challenge pair.
func GeneratePKCE() (PKCE, error) {
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return PKCE{}, fmt.Errorf("generate Anthropic PKCE verifier: %w", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(random)
	digest := sha256.Sum256([]byte(verifier))
	return PKCE{Verifier: verifier, Challenge: base64.RawURLEncoding.EncodeToString(digest[:])}, nil
}

// AuthorizationLink builds the hosted Anthropic authorization URL.
func (s *Service) AuthorizationLink(state string, pkce PKCE) (string, error) {
	if err := s.validate(); err != nil {
		return "", err
	}
	if strings.TrimSpace(state) == "" {
		return "", errors.New("anthropic OAuth state is required")
	}
	if pkce.Verifier == "" || pkce.Challenge == "" {
		return "", errors.New("anthropic PKCE verifier and challenge are required")
	}
	parsed, err := url.Parse(s.AuthorizationURL)
	if err != nil {
		return "", fmt.Errorf("parse Anthropic authorization URL: %w", err)
	}
	query := parsed.Query()
	query.Set("code", "true")
	query.Set("client_id", s.ClientID)
	query.Set("response_type", "code")
	query.Set("redirect_uri", s.RedirectURI)
	query.Set("scope", s.Scope)
	query.Set("code_challenge", pkce.Challenge)
	query.Set("code_challenge_method", "S256")
	query.Set("state", state)
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

// ExchangeCode exchanges one hosted authorization code for a credential.
func (s *Service) ExchangeCode(ctx context.Context, code, state string, pkce PKCE) (*Credential, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, errors.New("anthropic authorization code is required")
	}
	if strings.TrimSpace(state) == "" || pkce.Verifier == "" {
		return nil, errors.New("anthropic OAuth state and PKCE verifier are required")
	}
	credential, err := s.requestToken(ctx, map[string]string{
		"code": code, "grant_type": "authorization_code", "client_id": s.ClientID,
		"redirect_uri": s.RedirectURI, "code_verifier": pkce.Verifier, "state": state,
	})
	if err != nil {
		return nil, err
	}
	if credential.RefreshToken == "" {
		return nil, errors.New("anthropic token response is missing refresh_token")
	}
	if err := credential.Normalize(); err != nil {
		return nil, err
	}
	return credential, nil
}

/**
 * @brief 交换刷新令牌，获取轮换后的 OAuth 凭证。
 * @param ctx 本次刷新上下文。
 * @param refreshToken 现有刷新令牌。
 * @return 轮换凭证，失败时为 nil。
 * @return 刷新失败的原因，账号已受限时匹配 ErrAccountOnHold。
 */
func (s *Service) Refresh(ctx context.Context, refreshToken string) (*Credential, error) {
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return nil, errors.New("anthropic refresh token is required")
	}
	credential, err := s.requestToken(ctx, map[string]string{
		"grant_type": "refresh_token", "refresh_token": refreshToken, "client_id": s.ClientID,
	})
	if failure, ok := errors.AsType[*upstreamResponseError](err); ok && failure.statusCode == http.StatusBadRequest &&
		anthropicAccountOnHold(failure.responseBody) {
		return nil, fmt.Errorf("%w: %w", ErrAccountOnHold, err)
	}
	return credential, err
}

/**
 * @brief 识别 Anthropic 刷新服务明确声明的账号级限制。
 * @param body HTTP 400 响应的原始 JSON。
 * @return 结构化 invalid_grant 指向账号限制时为 true。
 */
func anthropicAccountOnHold(body string) bool {
	var payload struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
		URI         string `json:"error_uri"`
	}
	if json.Unmarshal([]byte(body), &payload) != nil || !strings.EqualFold(strings.TrimSpace(payload.Error), "invalid_grant") {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(payload.Description), "account_on_hold") {
		return true
	}
	uri, err := url.Parse(strings.TrimSpace(payload.URI))
	if err != nil || !strings.EqualFold(uri.Scheme, "https") || !strings.EqualFold(uri.Hostname(), "claude.ai") ||
		(uri.Port() != "" && uri.Port() != "443") {
		return false
	}
	path := strings.ToLower(uri.Path)
	return path == "/restricted" || strings.HasPrefix(path, "/restricted/")
}

func (s *Service) validate() error {
	if strings.TrimSpace(s.AuthorizationURL) == "" ||
		strings.TrimSpace(s.TokenURL) == "" || strings.TrimSpace(s.ClientID) == "" ||
		strings.TrimSpace(s.RedirectURI) == "" || strings.TrimSpace(s.Scope) == "" {
		return errors.New("anthropic OAuth service is unavailable")
	}
	return nil
}

/**
 * @brief 向令牌端点发送一次 JSON POST；请求未写出即失败时重试一次
 * @param ctx 请求上下文；取消时停止重试
 * @param body 已编码的令牌请求体
 * @return 令牌端点响应，调用方须关闭 Body
 * @return 传输失败时返回包装后的错误
 * @details refresh token 一次性有效：请求一旦写出，丢失响应也可能已被消费，
 * 重放会把网络抖动变成 invalid_grant，所以只重试拨号、TLS 握手等写出前的失败。
 */
func (s *Service) postToken(ctx context.Context, body []byte) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		var wrote atomic.Bool
		trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { wrote.Store(true) }}
		request, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodPost, s.TokenURL, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("build Anthropic token request: %w", err)
		}
		request.Header.Set("Accept", "application/json, text/plain, */*")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("User-Agent", "axios/1.13.6")
		response, err := s.Client.Do(request)
		if err == nil {
			return response, nil
		}
		if attempt > 0 || wrote.Load() {
			return nil, fmt.Errorf("anthropic token request: %w", err)
		}
		timer := time.NewTimer(unsentRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("anthropic token request: %w", err)
		case <-timer.C:
		}
	}
}

func (s *Service) requestToken(ctx context.Context, payload map[string]string) (*Credential, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode Anthropic token request: %w", err)
	}
	requestCtx, cancel := context.WithTimeout(ctx, defaultTokenTimeout)
	defer cancel()
	response, err := s.postToken(requestCtx, body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, maxTokenResponseSize))
	if err != nil {
		return nil, fmt.Errorf("read Anthropic token response: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		retryAfter, _ := util.ParseRetryAfter(response.Header, time.Now())
		return nil, &upstreamResponseError{
			operation:    "token endpoint",
			statusCode:   response.StatusCode,
			responseBody: string(responseBody),
			retryAfter:   retryAfter,
		}
	}
	var token struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int64  `json:"expires_in"`
		Scope        string `json:"scope"`
		Organization struct {
			UUID string `json:"uuid"`
		} `json:"organization"`
		Account struct {
			UUID         string `json:"uuid"`
			EmailAddress string `json:"email_address"`
		} `json:"account"`
	}
	if err := json.Unmarshal(responseBody, &token); err != nil {
		return nil, fmt.Errorf("decode Anthropic token response: %w", err)
	}
	if strings.TrimSpace(token.AccessToken) == "" {
		return nil, errors.New("anthropic token response is missing access_token")
	}
	if token.ExpiresIn <= 0 {
		return nil, errors.New("anthropic token response has invalid expires_in")
	}
	now := time.Now().UTC()
	if s.Now != nil {
		now = s.Now().UTC()
	}
	return &Credential{
		Type: ChannelType, AccessToken: token.AccessToken, RefreshToken: token.RefreshToken,
		TokenType: token.TokenType, ExpiresIn: token.ExpiresIn,
		Expired:     now.Add(time.Duration(token.ExpiresIn) * time.Second).Format(time.RFC3339),
		LastRefresh: now.Format(time.RFC3339), Scope: token.Scope,
		OrgUUID: token.Organization.UUID, AccountUUID: token.Account.UUID,
		EmailAddress: token.Account.EmailAddress,
	}, nil
}
