package antigravityauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

/**
 * @brief Google AICode scope and trusted provider endpoints.
 */
const (
	AICodeScope              = "https://www.googleapis.com/auth/aicode"        ///< Scope of the downscoped bearer.
	AICodeAPIBaseURL         = "https://aicode.googleapis.com"                 ///< Consumer service.
	AICodePreprodAPIBaseURL  = "https://preprod-aicode.sandbox.googleapis.com" ///< Consumer preproduction service.
	BusinessAICodeAPIBaseURL = "https://businessaicode.googleapis.com"         ///< Business service.
	aicodeTokenResponseLimit = 64 << 10                                        ///< Maximum successful token response bytes.
)

/**
 * @brief AICode scope was explicitly denied or absent from a successful grant.
 */
var ErrAICodeScopeMissing = errors.New("antigravity: credential missing auth/aicode scope")

/**
 * @brief Ephemeral bearer for the AICode v1alpha API.
 */
type AICodeAccessToken struct {
	AccessToken string    ///< Bearer with only the auth/aicode scope.
	ExpiresAt   time.Time ///< Upper bound of its usable lifetime based on when the exchange started.
}

/**
 * @brief Reports whether Google OAuth uses an operator-provided client.
 * @return True when both custom OAuth client fields are configured.
 */
func (s *Service) UsesCustomOAuthClient() bool {
	return s.ClientID != "" && s.ClientID != DefaultClientID && s.ClientSecret != ""
}

/**
 * @brief Exchange an existing Google refresh grant for a single-scope AICode bearer.
 * @param ctx Caller cancellation and deadline.
 * @param refreshToken Refresh grant for the selected account.
 * @return Scoped bearer, zero value on failure.
 * @return ErrAICodeScopeMissing for explicit scope denial or mismatch, or an exchange error.
 * @note The account's broad token and refresh grant are unchanged.
 */
func (s *Service) ExchangeAICodeAccessToken(ctx context.Context, refreshToken string) (AICodeAccessToken, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return AICodeAccessToken{}, errors.New("aicode: refresh token is required")
	}
	requestedAt := time.Now()
	body, err := s.postToken(ctx, url.Values{
		"client_id":     {s.ClientID},
		"client_secret": {s.ClientSecret},
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"scope":         {AICodeScope},
	}, aicodeTokenResponseLimit)
	if err != nil {
		if endpointErr, ok := errors.AsType[*tokenEndpointError](err); ok &&
			IsAICodeScopeError(endpointErr.statusCode, []byte(endpointErr.responseBody)) {
			return AICodeAccessToken{}, ErrAICodeScopeMissing
		}
		return AICodeAccessToken{}, err
	}
	if IsAICodeScopeError(http.StatusOK, body) {
		return AICodeAccessToken{}, ErrAICodeScopeMissing
	}
	var grant *struct {
		AccessToken string          `json:"access_token"`
		Scope       string          `json:"scope"`
		ExpiresIn   int64           `json:"expires_in"`
		Error       json.RawMessage `json:"error"`
		Response    struct {
			Error json.RawMessage `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal(body, &grant); err != nil || grant == nil ||
		len(grant.Error) > 0 && string(grant.Error) != "null" ||
		len(grant.Response.Error) > 0 && string(grant.Response.Error) != "null" {
		return AICodeAccessToken{}, errors.New("aicode: token exchange returned an invalid grant")
	}
	token := strings.TrimSpace(grant.AccessToken)
	if token == "" || grant.ExpiresIn <= 0 {
		return AICodeAccessToken{}, errors.New("aicode: token exchange returned an invalid token or lifetime")
	}
	scopes := strings.Fields(grant.Scope)
	if len(scopes) != 1 || scopes[0] != AICodeScope {
		return AICodeAccessToken{}, ErrAICodeScopeMissing
	}
	expiresAt := requestedAt.Add(time.Duration(min(grant.ExpiresIn, int64(maxOAuthTokenTTL/time.Second))) * time.Second)
	if !expiresAt.After(time.Now()) {
		return AICodeAccessToken{}, errors.New("aicode: access token expired during exchange")
	}
	return AICodeAccessToken{AccessToken: token, ExpiresAt: expiresAt}, nil
}

/**
 * @brief Distinguish a structured scope denial from other Google permissions failures.
 * @param status Actual HTTP status, which can be 200 for an in-band Google RPC error.
 * @param body JSON OAuth or RPC error payload.
 * @return True when the response explicitly failed for insufficient scope alone.
 */
func IsAICodeScopeError(status int, body []byte) bool {
	if status != http.StatusBadRequest && status != http.StatusForbidden && status != http.StatusOK || !json.Valid(body) {
		return false
	}
	errNode := gjson.GetBytes(body, "error")
	if status == http.StatusBadRequest && errNode.Type == gjson.String {
		return errNode.String() == "invalid_scope"
	}
	if !errNode.IsObject() {
		errNode = gjson.GetBytes(body, "response.error")
	}
	if !errNode.IsObject() {
		return false
	}
	found := false
	for _, detail := range errNode.Get("details").Array() {
		if detail.Get("@type").String() != "type.googleapis.com/google.rpc.ErrorInfo" {
			continue
		}
		switch detail.Get("reason").String() {
		case "ACCESS_TOKEN_SCOPE_INSUFFICIENT", "INVALID_SCOPE":
			found = true
		default:
			return false
		}
	}
	return found
}

/**
 * @brief Return the Go API client tag used by AICode control-plane requests.
 * @return Value for X-Goog-Api-Client.
 */
func AICodeGoogAPIClientHeader() string {
	return "gl-go/" + strings.TrimPrefix(runtime.Version(), "go")
}
