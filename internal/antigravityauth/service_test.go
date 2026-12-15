package antigravityauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

/**
 * @brief Verifies that Hub manifests select matching version and changelist pairs.
 * @param t Test context.
 */
func TestServiceRefreshUserAgentFromHubManifest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/latest-arm64-mac.yml" {
			t.Errorf("manifest request = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("User-Agent"); got != "electron-builder" {
			t.Errorf("manifest User-Agent = %q", got)
		}
		if got := r.Header.Get("Cache-Control"); got != "no-cache" {
			t.Errorf("manifest Cache-Control = %q", got)
		}
		_, _ = fmt.Fprintf(w, "version: %s\nfiles: []\n", r.URL.Query().Get("version"))
	}))
	defer server.Close()

	const fallbackUserAgent = "antigravity/hub/2.40.0 (aidev_client; os_type=darwin; arch=arm64; cl=1042482837)"
	service := NewService(server.Client())
	if got := service.RequestUserAgent(); got != fallbackUserAgent {
		t.Fatalf("fallback User-Agent = %q, want %q", got, fallbackUserAgent)
	}
	for _, version := range []string{"2.37.0", "2.38.0", "2.39.0", "2.40.0", "2.41.0"} {
		t.Run(version, func(t *testing.T) {
			service.ManifestURL = server.URL + "/latest-arm64-mac.yml?version=" + version
			if err := service.RefreshUserAgent(t.Context()); err != nil {
				t.Fatalf("RefreshUserAgent: %v", err)
			}
			if got := service.RequestUserAgent(); got != fallbackUserAgent {
				t.Fatalf("refreshed User-Agent = %q, want %q", got, fallbackUserAgent)
			}
		})
	}
	t.Run("invalid manifest", func(t *testing.T) {
		service.ManifestURL = server.URL + "/latest-arm64-mac.yml?version=invalid"
		if err := service.RefreshUserAgent(t.Context()); err == nil {
			t.Fatal("RefreshUserAgent accepted an invalid manifest version")
		}
		if got := service.RequestUserAgent(); got != fallbackUserAgent {
			t.Fatalf("User-Agent after manifest failure = %q, want %q", got, fallbackUserAgent)
		}
	})
}

/**
 * @brief Verifies loadCodeAssist credit decoding and spending eligibility.
 * @param t Test context.
 */
func TestFetchSubscriptionCredits(t *testing.T) {
	for _, tc := range []struct {
		name, amount, minimum string
		balance, threshold    float64
		known, available      bool
	}{
		{"numbers", "4.5", "1", 4.5, 1, true, true},
		{"protobuf strings", `" 4.5 "`, `" 1 "`, 4.5, 1, true, true},
		{"equal to minimum", "4.5", "4.5", 4.5, 4.5, true, true},
		{"insufficient", "0.5", "1", 0.5, 1, true, false},
		{"omitted minimum", "1", "", 1, 0, true, true},
		{"null minimum", "1", "null", 1, 0, true, true},
		{"empty minimum", "1", `""`, 1, 0, true, true},
		{"blank minimum", "1", `" \t "`, 1, 0, true, true},
		{"zero balance with omitted minimum", "0", "", 0, 0, true, false},
		{"zero balance with explicit zero minimum", "0", "0", 0, 0, true, false},
		{"missing balance", "null", "1", 0, 0, false, false},
		{"invalid balance", `"NaN"`, "1", 0, 0, false, false},
		{"infinite balance", `"Inf"`, "1", 0, 0, false, false},
		{"negative balance", "-1", "1", 0, 0, false, false},
		{"invalid minimum", "1", `"null"`, 0, 0, false, false},
		{"nonfinite minimum", "1", `"NaN"`, 0, 0, false, false},
		{"infinite minimum", "1", `"Inf"`, 0, 0, false, false},
		{"negative minimum", "1", "-1", 0, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			minimumField := ""
			if tc.minimum != "" {
				minimumField = `,"minimumCreditAmountForUsage":` + tc.minimum
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1internal:loadCodeAssist" || r.Header.Get("Authorization") != "Bearer token" {
					t.Errorf("unexpected subscription request: %s", r.URL.Path)
				}
				_, _ = fmt.Fprintf(w, `{"paidTier":{"id":"paid","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"NaN"},{"creditType":"GOOGLE_ONE_AI","creditAmount":%s%s}]}}`, tc.amount, minimumField)
			}))
			defer server.Close()
			service := NewService(server.Client())
			service.DailyAPIBaseURL = server.URL
			tier, credits, err := service.FetchSubscription(context.Background(), "token")
			if err != nil {
				t.Fatal(err)
			}
			if tier.ID != "paid" || credits.SampledAt.IsZero() {
				t.Fatalf("tier=%+v credits=%+v", tier, credits)
			}
			if (credits.Balance != nil) != tc.known || (credits.Minimum != nil) != tc.known {
				t.Fatalf("credits=%+v, want both amounts known=%t", credits, tc.known)
			}
			if tc.known && (*credits.Balance != tc.balance || *credits.Minimum != tc.threshold) {
				t.Errorf("balance=%v minimum=%v, want %v and %v", *credits.Balance, *credits.Minimum, tc.balance, tc.threshold)
			}
			if got := credits.Available(); got != tc.available {
				t.Errorf("Available()=%t, want %t", got, tc.available)
			}
		})
	}
}

func TestServiceRefreshUserAgentKeepsFallbackAfterInvalidManifest(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "upstream error", status: http.StatusServiceUnavailable, body: "unavailable"},
		{name: "missing version", status: http.StatusOK, body: "files: []\n"},
		{name: "invalid version", status: http.StatusOK, body: "version: 2.8.1-beta\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			service := NewService(server.Client())
			service.ManifestURL = server.URL
			if err := service.RefreshUserAgent(context.Background()); err == nil {
				t.Fatal("RefreshUserAgent succeeded for an invalid manifest")
			}
			if got := service.RequestUserAgent(); got != DefaultUserAgent {
				t.Fatalf("User-Agent changed after refresh failure: %q", got)
			}
		})
	}
}

func TestServiceAuthorizationExchangeAndRefreshContracts(t *testing.T) {
	var grants []url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if r.Proto != "HTTP/1.1" || r.UserAgent() != "Go-http-client/1.1" {
				t.Errorf("token request protocol=%q User-Agent=%q", r.Proto, r.UserAgent())
			}
			if err := r.ParseForm(); err != nil {
				t.Fatalf("ParseForm: %v", err)
			}
			grants = append(grants, r.PostForm)
			_, _ = fmt.Fprintf(w, `{"access_token":"at-%d","refresh_token":"rt-%d","expires_in":3600,"scope":%q}`, len(grants), len(grants), " "+strings.Join(defaultScopes, " ")+" ")
		case "/userinfo":
			assertBearer(t, r, "at-1")
			if r.Header.Get("Accept") != "" || r.Header.Get("Content-Type") != "" {
				t.Errorf("userinfo headers = %v", r.Header)
			}
			_, _ = w.Write([]byte(`{"email":"user@example.com"}`))
		case "/v1internal:loadCodeAssist":
			assertBearer(t, r, "at-1")
			if r.Header.Get("Accept") != "" || r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("loadCodeAssist headers = %v", r.Header)
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode loadCodeAssist: %v", err)
			}
			_, _ = w.Write([]byte(`{"cloudaicompanionProject":"project-1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	service := testService(server)
	const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	link, err := service.AuthorizationLink("state-1", verifier)
	if err != nil {
		t.Fatalf("AuthorizationLink: %v", err)
	}
	parsed, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	if query.Get("access_type") != "offline" || query.Get("prompt") != "consent" || query.Get("state") != "state-1" ||
		query.Get("client_id") != "client-test" || query.Get("redirect_uri") != service.RedirectURI ||
		query.Get("scope") != "https://www.googleapis.com/auth/cloud-platform https://www.googleapis.com/auth/userinfo.email "+
			"https://www.googleapis.com/auth/userinfo.profile https://www.googleapis.com/auth/aicode "+
			"https://www.googleapis.com/auth/cclog https://www.googleapis.com/auth/experimentsandconfigs" {
		t.Fatalf("authorization query = %v", query)
	}

	if query.Get("code_challenge_method") != "S256" ||
		query.Get("code_challenge") != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Fatalf("PKCE challenge = %v", query)
	}
	credential, err := service.ExchangeCode(context.Background(), "code-1", verifier)
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	if credential.AccessToken != "at-1" || credential.RefreshToken != "rt-1" || credential.Email != "user@example.com" || credential.ProjectID != "project-1" {
		t.Fatalf("credential = %#v", credential)
	}
	if credential.Scope != strings.Join(defaultScopes, " ") {
		t.Fatalf("credential scope = %q", credential.Scope)
	}
	refreshed, err := service.Refresh(context.Background(), "rt-1")
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if refreshed.AccessToken != "at-2" || refreshed.RefreshToken != "rt-2" {
		t.Fatalf("refreshed = %#v", refreshed)
	}
	if grants[0].Get("code_verifier") != verifier || grants[1].Has("code_verifier") {
		t.Fatal("PKCE verifier must only be sent during authorization-code exchange")
	}
	if grants[0].Get("grant_type") != "authorization_code" || grants[0].Get("client_secret") != "secret-test" ||
		grants[1].Get("grant_type") != "refresh_token" || grants[1].Get("refresh_token") != "rt-1" {
		t.Fatalf("grants = %#v", grants)
	}
}

func TestServiceOnboardsWhenProjectIsMissing(t *testing.T) {
	var onboardCalls, pollCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1internal:loadCodeAssist":
			_, _ = w.Write([]byte(`{"currentTier":{"id":"current-tier"},"cloudaicompanionProject":{"id":"Projects/DEFAULT-CLI-PROJECT"}}`))
		case "/v1internal:onboardUser":
			onboardCalls++
			var request struct {
				TierID   string            `json:"tierId"`
				Metadata map[string]string `json:"metadata"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatalf("decode onboardUser request: %v", err)
			}
			if r.Method != http.MethodPost || request.TierID != "current-tier" || request.Metadata["ideType"] != "ANTIGRAVITY" ||
				r.Header.Get("X-Goog-Api-Client") != "" || r.Header.Get("User-Agent") != DefaultUserAgent {
				t.Errorf("onboardUser contract: request=%+v headers=%v", request, r.Header)
			}
			_, _ = w.Write([]byte(`{"name":"operations/onboard-test","done":false}`))
		case "/v1internal/operations/onboard-test":
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer at" {
				t.Errorf("unexpected poll request: %s %s", r.Method, r.URL)
			}
			pollCalls++
			if pollCalls == 1 {
				_, _ = w.Write([]byte(`{"done":false}`))
				return
			}
			_, _ = w.Write([]byte(`{"done":true,"response":{"project":{"id":"projects/project-onboard"}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	service := testService(server)
	service.Sleep = func(context.Context, time.Duration) error { return nil }
	projectID, err := service.FetchProjectID(context.Background(), "at")
	if err != nil || projectID != "project-onboard" || onboardCalls != 1 || pollCalls != 2 {
		t.Fatalf("FetchProjectID = (%q, %v), posts=%d polls=%d", projectID, err, onboardCalls, pollCalls)
	}
}

/**
 * @brief Verifies a scoped exchange refuses broader and malformed grants and does not follow token redirects.
 * @param t Test context.
 */
func TestServiceExchangeAICodeAccessToken(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		wantToken bool
		wantScope bool
	}{
		{"single scope", 200, `{"access_token":"scoped","expires_in":3600,"scope":"` + AICodeScope + `"}`, true, false},
		{"caps life", 200, `{"access_token":"scoped","expires_in":9999999,"scope":"` + AICodeScope + `"}`, true, false},
		{"broader scope", 200, `{"access_token":"scoped","expires_in":3600,"scope":"` + AICodeScope + ` https://www.googleapis.com/auth/cloud-platform"}`, false, true},
		{"missing scope", 200, `{"access_token":"scoped","expires_in":3600}`, false, true},
		{"missing token", 200, `{"scope":"` + AICodeScope + `","expires_in":3600}`, false, false},
		{"empty grant", 200, `{}`, false, false},
		{"invalid lifetime without scope", 200, `{"access_token":"scoped","expires_in":0}`, false, false},
		{"string lifetime", 200, `{"access_token":"scoped","expires_in":"3600","scope":"` + AICodeScope + `"}`, false, false},
		{"truncated successful body", 200, `{"access_token":"scoped","expires_in":3600,"scope":"` + AICodeScope + `"}` + strings.Repeat(" ", 1<<16), false, false},
		{"denied scope", 400, `{"error":"invalid_scope"}`, false, true},
		{"denied policy", 403, `{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`, false, false},
		{"in-band scope", 200, `{"error":{"code":7,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`, false, true},
		{"in-band policy", 200, `{"response":{"error":{"code":7,"message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}}`, false, false},
		{"redirect", 307, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/token" {
					t.Error("token request followed a redirect")
					http.NotFound(w, r)
					return
				}
				posts++
				if err := r.ParseForm(); err != nil || r.Form.Get("scope") != AICodeScope ||
					r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "refresh-grant" ||
					r.Form.Get("client_secret") == "" {
					t.Error("unexpected token form")
				}
				w.Header().Set("Location", "/redirect")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			service := testService(server)
			start := time.Now()
			token, err := service.ExchangeAICodeAccessToken(t.Context(), "refresh-grant")
			if tc.wantToken {
				if err != nil || token.AccessToken != "scoped" || !token.ExpiresAt.After(start) || token.ExpiresAt.After(time.Now().Add(24*time.Hour)) {
					t.Fatalf("unexpected scoped token result: expiresAt=%s err=%v", token.ExpiresAt, err)
				}
			} else if err == nil || errors.Is(err, ErrAICodeScopeMissing) != tc.wantScope || token.AccessToken != "" || !token.ExpiresAt.IsZero() {
				t.Fatalf("unexpected token refusal: %v", err)
			}
			if posts != 1 {
				t.Fatalf("token posts = %d, want one", posts)
			}
		})
	}
}

/**
 * @brief Confirms the scoped exchange uses the same OAuth client as consent and refresh.
 * @param t Test context.
 */
func TestAICodeSharesOAuthClient(t *testing.T) {
	t.Parallel()
	for _, override := range []bool{false, true} {
		var clients []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseForm(); err != nil {
				t.Error(err)
				http.Error(w, "invalid form", http.StatusBadRequest)
				return
			}
			clients = append(clients, r.Form.Get("client_id"))
			_, _ = fmt.Fprintf(w, `{"access_token":"mock-token","expires_in":3600,"scope":%q}`, r.Form.Get("scope"))
		}))
		service := NewService(server.Client())
		service.TokenURL = server.URL
		if override {
			service.ClientID, service.ClientSecret = "custom-client-test", "custom-secret-test"
		}
		link, err := service.AuthorizationLink("state", "")
		if err != nil {
			server.Close()
			t.Fatal(err)
		}
		linkURL, err := url.Parse(link)
		if err != nil {
			server.Close()
			t.Fatal(err)
		}
		_, refreshErr := service.Refresh(t.Context(), "existing-grant")
		_, exchangeErr := service.ExchangeAICodeAccessToken(t.Context(), "existing-grant")
		server.Close()
		if refreshErr != nil || exchangeErr != nil || len(clients) != 2 ||
			clients[0] != linkURL.Query().Get("client_id") || clients[1] != clients[0] {
			t.Fatalf("OAuth client changed between consent and exchange: refresh=%v exchange=%v", refreshErr, exchangeErr)
		}
	}
}

/**
 * @brief Confirms a successful HTTP envelope containing a quota error fails project discovery without onboarding.
 * @param t Test context.
 */
func TestServiceProjectDiscoveryInBandRPCError(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1internal:loadCodeAssist" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Retry-After", "1")
		w.Header().Set("Retry-After-Ms", "5000")
		_, _ = io.WriteString(w, `[{"response":{}},{"response":{"error":{"code":8,"status":"RESOURCE_EXHAUSTED"}}}]`)
	}))
	defer server.Close()
	start := time.Now()
	_, err := testService(server).FetchProjectID(t.Context(), "at")
	metadata, ok := errors.AsType[*MetadataError](err)
	if !ok || metadata.HTTPStatus != http.StatusTooManyRequests ||
		metadata.RetryAfter().Before(start.Add(5*time.Second)) || metadata.RetryAfter().After(time.Now().Add(5*time.Second)) {
		t.Fatalf("unexpected project discovery error: %v", err)
	}
}

/**
 * @brief Verifies that ambiguous and transient token failures never become terminal grant denials.
 * @param t Test context.
 */
func TestIsTerminalOAuthGrantError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"unqualified grant refusal", 400, `{"error":"invalid_grant"}`, false},
		{"invalid client grant", 401, `{"error":"invalid_client"}`, true},
		{"revoked grant", 403, `{"error":"refresh_token_revoked"}`, true},
		{"expired grant description", 400, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`, true},
		{"reauth policy", 400, `{"error":"invalid_grant","error_subtype":"invalid_rapt"}`, true},
		{"transient status", 503, `{"error":"invalid_grant","error_subtype":"invalid_rapt"}`, false},
		{"malformed response", 400, `{"error":"invalid_client"`, false},
		{"quoted ad hoc diagnostic", 401, `{"error":"invalid_grant","error_description":"request includes the phrase refresh token expired"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTerminalOAuthGrantError(tc.status, tc.body); got != tc.want {
				t.Fatalf("terminal grant classification = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestServiceCompleteCredentialRefreshesPaidTierFromDailyAPI(t *testing.T) {
	var refreshCalls, loadCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/userinfo":
			_, _ = io.WriteString(w, `{"email":"user@example.com"}`)
		case "/token":
			refreshCalls++
			if err := r.ParseForm(); err != nil {
				t.Fatalf("ParseForm: %v", err)
			}
			if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "rt-expired" {
				t.Fatalf("refresh form = %v", r.Form)
			}
			_, _ = w.Write([]byte(`{"access_token":"at-refreshed","refresh_token":"rt-rotated","expires_in":3600}`))
		case "/daily/v1internal:loadCodeAssist":
			loadCalls++
			assertBearer(t, r, "at-refreshed")
			if got := r.Header.Get("User-Agent"); got != DefaultUserAgent {
				t.Errorf("User-Agent = %q", got)
			}
			var body map[string]map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode loadCodeAssist: %v", err)
			}
			if body["metadata"]["ideType"] != "ANTIGRAVITY" {
				t.Fatalf("loadCodeAssist body = %#v", body)
			}
			_, _ = w.Write([]byte(`{"cloudaicompanionProject":"project-1","paidTier":{"id":"g1-pro-tier","name":"Google AI Pro","description":"not persisted"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	service := testService(server)
	service.DailyAPIBaseURL = server.URL + "/daily"
	credential, err := service.CompleteCredential(context.Background(), &Credential{
		Type: ChannelType, AccessToken: "at-expired", RefreshToken: "rt-expired",
		Expired: "2000-01-01T00:00:00Z", Email: "user@example.com", ProjectID: "project-1",
	})
	if err != nil {
		t.Fatalf("CompleteCredential: %v", err)
	}
	if refreshCalls != 1 || credential.AccessToken != "at-refreshed" || credential.RefreshToken != "rt-rotated" {
		t.Fatalf("refreshed credential = %#v, refresh calls = %d", credential, refreshCalls)
	}
	// Project discovery and subscription metadata share one daily loadCodeAssist.
	if loadCalls != 1 || credential.ProjectID != "project-1" {
		t.Fatalf("project = %q, loadCodeAssist calls = %d", credential.ProjectID, loadCalls)
	}
	if credential.PaidTier == nil || credential.PaidTier.ID != "g1-pro-tier" ||
		credential.PaidTier.DisplayName() != "Google AI Pro" {
		t.Fatalf("paid tier = %#v", credential.PaidTier)
	}
}

func TestServiceCompleteCredentialRefreshesRejectedAccessToken(t *testing.T) {
	var refreshCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/userinfo":
			_, _ = io.WriteString(w, `{"email":"user@example.com"}`)
		case "/token":
			refreshCalls++
			_, _ = w.Write([]byte(`{"access_token":"at-refreshed","refresh_token":"rt-rotated","expires_in":3600}`))
		case "/daily/v1internal:loadCodeAssist":
			if r.Header.Get("Authorization") == "Bearer at-stale" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			assertBearer(t, r, "at-refreshed")
			_, _ = w.Write([]byte(`{"cloudaicompanionProject":"project-1","paidTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	service := testService(server)
	service.DailyAPIBaseURL = server.URL + "/daily"
	credential, err := service.CompleteCredential(context.Background(), &Credential{
		Type: ChannelType, AccessToken: "at-stale", RefreshToken: "rt-current",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Email: "user@example.com", ProjectID: "project-1",
	})
	if err != nil {
		t.Fatalf("CompleteCredential: %v", err)
	}
	if refreshCalls != 1 || credential.AccessToken != "at-refreshed" || credential.RefreshToken != "rt-rotated" {
		t.Fatal("rejected access token was not replaced by one refresh")
	}
}

func TestServiceFetchAvailableModels(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1internal:fetchAvailableModels" {
			t.Fatalf("request = %s %s", r.Method, r.URL.String())
		}
		if r.URL.RawQuery != "" {
			t.Fatalf("模型发现 URL 不应包含凭证或查询参数: %s", r.URL.String())
		}
		assertBearer(t, r, "at-models-secret")
		if got := r.Header.Get("User-Agent"); got != DefaultUserAgent {
			t.Fatalf("User-Agent = %q", got)
		}
		var request struct {
			Project string `json:"project"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if request.Project != "project-1" {
			t.Fatalf("project = %q", request.Project)
		}
		_, _ = w.Write([]byte(`{"models":{
			"gemini-3.1-pro-low":{},
			"gemini-3.6-flash-high":{},
			"chat_20706":{}
		}}`))
	}))
	defer server.Close()

	service := testService(server)
	models, err := service.FetchAvailableModels(context.Background(), server.URL, &Credential{
		AccessToken: "at-models-secret",
		ProjectID:   "project-1",
	})
	if err != nil {
		t.Fatalf("FetchAvailableModels: %v", err)
	}
	want := []string{"gemini-3.1-pro-low", "gemini-3.6-flash-high"}
	if fmt.Sprint(models) != fmt.Sprint(want) {
		t.Fatalf("models = %v, want %v", models, want)
	}
}

func testService(server *httptest.Server) *Service {
	service := NewService(server.Client())
	service.AuthorizationURL = "https://accounts.example.test/authorize"
	service.TokenURL = server.URL + "/token"
	service.UserInfoURL = server.URL + "/userinfo"
	service.DailyAPIBaseURL = server.URL
	service.ClientID = "client-test"
	service.ClientSecret = "secret-test"
	service.RedirectURI = "http://localhost:51121/oauth-callback"
	return service
}

func assertBearer(t *testing.T, request *http.Request, wantToken string) {
	t.Helper()
	if got := request.Header.Get("Authorization"); got != "Bearer "+wantToken {
		t.Fatalf("Authorization = %q", got)
	}
}
