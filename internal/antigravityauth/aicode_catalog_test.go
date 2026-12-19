package antigravityauth

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

/**
 * @brief 同时包含多档思考模型、禁用项和内部模型的 AICode 账号目录。
 */
const testAICodeCatalog = `{
	"agySurfaceConfig":{"agentExperiences":{"experienceNames":["agent"],"defaultExperience":"agent"}},
	"availableExperiences":[
		{"name":"agent","model":{"modelId":"gemini-4-carbon-high"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M660"}},
		{"name":"disabled","model":{"model_id":"blocked-model"},"surface_config":{"disabled":true}}
	],
	"available_models":[
		{"modelName":"models/gemini-4-carbon-high"},
		{"modelName":"models/gemini-4-carbon-low"},
		{"modelId":"gemini-4-hydrogen-sonar"},
		{"modelId":"gemini-4-hydrogen-tiered-high"},
		{"modelId":"gemini-4-hydrogen-tiered-xhigh"},
		{"modelId":"blocked-model"},
		{"model_id":"flash-extra"},
		{"model_id":"internal-model","visibility":"INTERNAL"}
	]
}`

/**
 * @brief Runs catalog HTTP requests against a controlled transport.
 */
type aicodeCatalogTransport func(*http.Request) (*http.Response, error)

/**
 * @brief Intercepts a catalog HTTP request.
 * @param req Outbound API or OAuth request.
 * @return Mocked provider response.
 * @return Transport error when provided by the test.
 */
func (f aicodeCatalogTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

/**
 * @brief Stub the scoped OAuth exchange while exercising a catalog transport.
 * @param catalog Catalog endpoint transport.
 * @return Service with a synthetic scoped grant.
 */
func newTestAICodeCatalogService(catalog aicodeCatalogTransport) *Service {
	return NewService(&http.Client{Transport: aicodeCatalogTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/token" {
			body := `{"scope":"` + AICodeScope + `","access_token":"scoped-token","expires_in":3600}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		return catalog(req)
	})})
}

/**
 * @brief Retry a rejected consumer license probe once and return the grant accepted by the catalog.
 * @param t Test context.
 */
func TestServiceFetchAICodeCatalogRefreshesRejectedLicenseToken(t *testing.T) {
	for _, tc := range []struct {
		name                string
		secondLicenseStatus int
	}{
		{"rotated grant accepted", http.StatusOK},
		{"rotated grant rejected", http.StatusUnauthorized},
		{"rotated grant rate limited", http.StatusTooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var grants, licenses, configs int
			service := NewService(&http.Client{Transport: aicodeCatalogTransport(func(req *http.Request) (*http.Response, error) {
				status, body := http.StatusOK, "{}"
				switch req.URL.Path {
				case "/token":
					grants++
					if err := req.ParseForm(); err != nil || req.Form.Get("refresh_token") != "account-grant" || req.Form.Get("scope") != AICodeScope {
						t.Fatalf("unexpected OAuth form %v: %v", req.Form, err)
					}
					bearer := "first-token"
					if grants == 2 {
						bearer = "second-token"
					}
					body = `{"scope":"` + AICodeScope + `","access_token":"` + bearer + `","expires_in":3600}`
				case "/v1alpha:fetchLicenses":
					licenses++
					want := "Bearer first-token"
					status = http.StatusUnauthorized
					if licenses == 2 {
						want = "Bearer second-token"
						status, body = tc.secondLicenseStatus, `{"licenses":[{"userTier":"paid-tier"}]}`
					}
					if got := req.Header.Get("Authorization"); got != want || req.URL.Host != "preprod-aicode.sandbox.googleapis.com" {
						t.Fatalf("license request = %s %q, want %q", req.URL, got, want)
					}
				case "/v1alpha:fetchConfig":
					configs++
					if got := req.Header.Get("Authorization"); got != "Bearer second-token" || req.URL.Host != "preprod-aicode.sandbox.googleapis.com" {
						t.Fatalf("config request = %s %q", req.URL, got)
					}
					body = testAICodeCatalog
				default:
					t.Fatalf("unexpected endpoint: %s", req.URL)
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})})
			catalog, token, err := service.FetchAICodeCatalog(t.Context(), AICodePreprodAPIBaseURL, &Credential{RefreshToken: "account-grant"})
			if grants != 2 || licenses != 2 {
				t.Fatalf("exchanges = %d, license probes = %d", grants, licenses)
			}
			if tc.secondLicenseStatus == http.StatusOK {
				if err != nil || configs != 1 || catalog.UserTier != "paid-tier" || token.AccessToken != "second-token" {
					t.Fatalf("tier = %q, refreshed bearer = %t, config probes = %d, err = %v", catalog.UserTier, token.AccessToken == "second-token", configs, err)
				}
			} else {
				status, ok := errors.AsType[*MetadataError](err)
				if !ok || status.HTTPStatus != tc.secondLicenseStatus || configs != 0 || len(catalog.Models) != 0 || token.AccessToken != "" {
					t.Fatalf("err = %v, config probes = %d, models = %v", err, configs, catalog.Models)
				}
			}
		})
	}
}

/**
 * @brief Ensure OAuth discovery uses distinct grants on the token, AICode, and Cloud Code endpoints.
 * @param t Test context.
 */
func TestServiceFetchAvailableModelsUsesScopedAICodeGrant(t *testing.T) {
	var paths []string
	service := NewService(&http.Client{Transport: aicodeCatalogTransport(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.String())
		var response string
		switch req.URL.Path {
		case "/token":
			if err := req.ParseForm(); err != nil || req.Form.Get("scope") != AICodeScope || req.Form.Get("refresh_token") != "account-grant" {
				t.Fatalf("invalid scoped token request: %v, %s", err, req.Form)
			}
			response = `{"scope":"` + AICodeScope + `","access_token":"scoped-token","expires_in":3600}`
		case "/v1alpha:fetchLicenses", "/v1alpha:fetchConfig":
			if req.Method != http.MethodGet || req.URL.Host != "aicode.googleapis.com" || req.Header.Get("Authorization") != "Bearer scoped-token" {
				t.Fatalf("invalid AICode metadata request: %s %s %v", req.Method, req.URL, req.Header)
			}
			if req.URL.Path == "/v1alpha:fetchLicenses" {
				response = `{"licenses":[{"user_tier":"paid-tier"}]}`
			} else {
				response = strings.ReplaceAll(testAICodeCatalog, "MODEL_PLACEHOLDER_M660", "MODEL_GEMINI_NEW_VARIANT")
			}
		case "/v1internal:loadCodeAssist":
			if req.URL.Host != "daily-cloudcode-pa.googleapis.com" || req.Header.Get("Authorization") != "Bearer broad-token" {
				t.Fatalf("invalid Cloud Code metadata request: %s %v", req.URL, req.Header)
			}
			response = `{"cloudaicompanionProject":"legacy-project"}`
		default:
			t.Fatalf("unexpected upstream request to %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response))}, nil
	})})
	service.ClientID, service.ClientSecret = "project-client", "synthetic-pass"
	service.DailyAPIBaseURL = AICodeAPIBaseURL
	account := &Credential{AccessToken: "broad-token", RefreshToken: "account-grant"}
	models, err := service.FetchAvailableModels(t.Context(), service.DailyAPIBaseURL, account)
	if err != nil || !slices.Equal(models, []string{"flash-extra", "gemini-4-carbon", "gemini-4-carbon-high", "gemini-4-hydrogen-tiered-high"}) {
		t.Fatalf("catalog = %v, err = %v", models, err)
	}
	project, err := service.FetchProjectID(t.Context(), account.AccessToken)
	if err != nil || project != "legacy-project" {
		t.Fatalf("project = %q, err = %v", project, err)
	}
	if len(paths) != 4 {
		t.Fatalf("requests = %v", paths)
	}
}

/**
 * @brief Resolve only authorized Gemini families and preserve explicitly selected variants.
 * @param t Test context.
 */
func TestAICodeCatalogResolveModel(t *testing.T) {
	catalog := AICodeCatalog{
		Models:      []string{"gemini-a-low", "Gemini-A-High", "gemini-b", "gemini-b-high", "gemini-c-tiered", "gemini-d-high", "other-high"},
		unavailable: map[string]struct{}{"gemini-d": {}},
	}
	for _, tc := range []struct{ model, level, want, suffix string }{
		{"gemini-a", "LOW", "gemini-a-low", "low"},
		{"gemini-a", "MEDIUM", "Gemini-A-High", "high"},
		{"GEMINI-A", "", "Gemini-A-High", "high"},
		{"gemini-a-low", "HIGH", "gemini-a-low", ""},
		{"gemini-a-max", "", "", ""},
		{"gemini-b", "HIGH", "gemini-b", ""},
		{"gemini-c", "LOW", "gemini-c-tiered", "tiered"},
		{"gemini-d", "HIGH", "", ""},
		{"other", "HIGH", "", ""},
	} {
		if got, suffix := catalog.ResolveModel(tc.model, tc.level); got != tc.want || suffix != tc.suffix {
			t.Errorf("ResolveModel(%q, %q) = %q, %q, want %q, %q", tc.model, tc.level, got, suffix, tc.want, tc.suffix)
		}
	}
}

/**
 * @brief Verify consumer license, official origin, and business billing boundaries.
 * @param t Test context.
 */
func TestServiceFetchAICodeCatalogAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name, base, mode, project, license, wantHeader string
		wantCalls                                      int
		wantError                                      string
		topLevelLicense                                bool
	}{
		{name: "consumer", base: AICodeAPIBaseURL, license: "paid-tier", wantCalls: 2},
		{name: "consumer top-level tier", base: AICodeAPIBaseURL, license: "paid-tier", wantCalls: 2, topLevelLicense: true},
		{name: "free consumer", base: AICodeAPIBaseURL, license: "free-tier", wantCalls: 1, wantError: "no verified paid license"},
		{name: "unknown endpoint", base: "https://aicode.googleapis.com.example.org", wantError: "not an official"},
		{name: "plaintext endpoint", base: "http://aicode.googleapis.com", wantError: "require HTTPS"},
		{name: "account lacking enterprise grant", base: BusinessAICodeAPIBaseURL, wantError: "requires a configured business"},
		{name: "enterprise lacking billing project", base: BusinessAICodeAPIBaseURL, mode: AICodeAuthModeBusinessLicensedEnterprise, wantError: "requires a configured business"},
		{name: "enterprise licensed", base: BusinessAICodeAPIBaseURL, mode: AICodeAuthModeBusinessLicensedEnterprise, project: "billing-project", wantHeader: "billing-project", wantCalls: 1},
		{name: "enterprise paygo", base: BusinessAICodeAPIBaseURL, mode: AICodeAuthModeBusinessAgentPlatformPaygo, project: "billing-project", wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			service := newTestAICodeCatalogService(func(req *http.Request) (*http.Response, error) {
				calls++
				if got := req.Header.Get("X-Goog-User-Project"); got != tc.wantHeader {
					t.Fatalf("user project = %q, want %q", got, tc.wantHeader)
				}
				body := testAICodeCatalog
				if req.URL.Path == "/v1alpha:fetchLicenses" {
					body = `{"licenses":[{"userTier":"` + tc.license + `"}]}`
					if tc.topLevelLicense {
						body = `{"userTier":"` + tc.license + `"}`
					}
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			credential := &Credential{AuthMode: tc.mode, QuotaProject: tc.project, ProjectID: "legacy-project", RefreshToken: "account-grant"}
			catalog, _, err := service.FetchAICodeCatalog(t.Context(), tc.base, credential)
			if tc.wantError == "" {
				if err != nil || catalog.UserTier != tc.license || catalog.Experiences["gemini-4-carbon-high"] != "agent" {
					t.Fatalf("catalog = %v, err = %v", catalog, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("error = %v, want %q", err, tc.wantError)
			}
			if calls != tc.wantCalls {
				t.Fatalf("requests = %d, want %d", calls, tc.wantCalls)
			}
		})
	}
}

/**
 * @brief Ensure that a redirect from an official endpoint never receives the scoped bearer.
 * @param t Test context.
 */
func TestServiceFetchAICodeCatalogDoesNotFollowRedirect(t *testing.T) {
	var calls int
	service := newTestAICodeCatalogService(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Host != "aicode.googleapis.com" {
			t.Fatalf("followed credential-bearing redirect: %s", req.URL)
		}
		return &http.Response{
			StatusCode: http.StatusTemporaryRedirect,
			Header:     http.Header{"Location": {"https://aicode.googleapis.com.example.org/catalog"}},
			Body:       http.NoBody,
		}, nil
	})
	_, _, err := service.FetchAICodeCatalog(t.Context(), AICodeAPIBaseURL, &Credential{RefreshToken: "account-grant"})
	var status *MetadataError
	if !errors.As(err, &status) || status.HTTPStatus != http.StatusTemporaryRedirect || calls != 1 {
		t.Fatalf("requests = %d, error = %v", calls, err)
	}
}

/**
 * @brief Verify the catalog requires an authorized agent experience with a valid model enum.
 * @param t Test context.
 */
func TestServiceFetchAICodeCatalogRejectsMissingAgentExperience(t *testing.T) {
	for _, body := range []string{
		`{}`,
		strings.ReplaceAll(testAICodeCatalog, "MODEL_PLACEHOLDER_M660", "MODEL_UNSPECIFIED"),
		strings.ReplaceAll(testAICodeCatalog, "MODEL_PLACEHOLDER_M660", "MODEL_LOWERCASE_invalid"),
		strings.ReplaceAll(testAICodeCatalog, "MODEL_PLACEHOLDER_M660", "MODEL_"+strings.Repeat("X", 256)),
		strings.ReplaceAll(testAICodeCatalog, `"modelId":"gemini-4-carbon-high"`, `"modelId":"gemini-4-carbon-high","authorized":false`),
	} {
		service := newTestAICodeCatalogService(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		account := &Credential{AuthMode: AICodeAuthModeBusinessLicensedEnterprise, QuotaProject: "billing-project", RefreshToken: "account-grant"}
		catalog, _, err := service.FetchAICodeCatalog(t.Context(), BusinessAICodeAPIBaseURL, account)
		if err == nil || len(catalog.Models) != 0 {
			t.Fatalf("invalid catalog published: %+v, err = %v; payload = %s", catalog, err, body)
		}
	}
}

/**
 * @brief Reject HTTP 200 catalog payloads with an RPC error even when they also list models.
 * @param t Test context.
 */
func TestServiceFetchAICodeCatalogRejectsInBandFailure(t *testing.T) {
	for _, failure := range []string{
		`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"private details"},`,
		`{"response":{"error":{"code":403,"status":"PERMISSION_DENIED","message":"private details"}},`,
		`{"code":403,"status":"PERMISSION_DENIED","details":[],"message":"private details",`,
	} {
		service := newTestAICodeCatalogService(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(failure + testAICodeCatalog[1:]))}, nil
		})
		credential := &Credential{AuthMode: AICodeAuthModeBusinessLicensedEnterprise, QuotaProject: "billing-project", RefreshToken: "account-grant"}
		catalog, _, err := service.FetchAICodeCatalog(t.Context(), BusinessAICodeAPIBaseURL, credential)
		status, ok := errors.AsType[*MetadataError](err)
		if !ok || status.HTTPStatus != http.StatusForbidden || len(catalog.Models) != 0 ||
			strings.Contains(err.Error(), "private details") || !strings.Contains(status.UpstreamResponseBody(), "private details") {
			t.Fatalf("catalog = %+v, err = %v", catalog, err)
		}
	}
}
