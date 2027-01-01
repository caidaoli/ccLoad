package app

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"ccLoad/internal/anthropicauth"
	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/codebuddyauth"
	"ccLoad/internal/codexauth"
	"ccLoad/internal/config"
	"ccLoad/internal/cooldown"
	"ccLoad/internal/cursorauth"
	"ccLoad/internal/model"
	"ccLoad/internal/oauthcost"
	cliproxyregistry "ccLoad/internal/protocol/cliproxy/registry"
	"ccLoad/internal/storage"
	sqlstore "ccLoad/internal/storage/sql"
	"ccLoad/internal/util"
	"ccLoad/internal/xaiauth"
	"ccLoad/internal/zaiauth"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	codexTestSubscriptionActiveStart = "2030-01-03T04:05:06Z"
	codexTestSubscriptionActiveUntil = "2030-02-03T04:05:06Z"
)

type oauthUsageRoundTripper func(*http.Request) (*http.Response, error)

func (f oauthUsageRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type concurrentOAuthWinnerStore struct {
	storage.Store
	once       sync.Once
	authType   string
	winnerJSON string
	winnerErr  error
}

type snapshotBarrierStore struct {
	storage.Store
	calls   atomic.Int32
	ready   chan struct{}
	release chan struct{}
}

type codexUsageReadCountingStore struct {
	storage.Store
	reads atomic.Int32
}

func (s *codexUsageReadCountingStore) GetConfig(ctx context.Context, id int64) (*model.Config, error) {
	s.reads.Add(1)
	return s.Store.GetConfig(ctx, id)
}

type anthropicMetadataChurnStore struct {
	storage.Store
	remaining atomic.Int32
	sequence  atomic.Int32
}

func (s *anthropicMetadataChurnStore) CompareAndSwapOAuthCredential(
	ctx context.Context,
	channelID int64,
	expectedAuthType, expectedCredential, nextCredential string,
) (bool, error) {
	if s.remaining.Add(-1) >= 0 {
		winner, err := anthropicauth.ParseCredential([]byte(expectedCredential))
		if err != nil {
			return false, err
		}
		winner.PlanType = fmt.Sprintf("Concurrent %d", s.sequence.Add(1))
		winnerJSON, err := winner.JSON()
		if err != nil {
			return false, err
		}
		updated, err := s.Store.CompareAndSwapOAuthCredential(
			ctx, channelID, expectedAuthType, expectedCredential, winnerJSON,
		)
		if err != nil {
			return false, err
		}
		if !updated {
			return false, errors.New("inject Anthropic metadata winner: compare and swap missed")
		}
		return false, nil
	}
	return s.Store.CompareAndSwapOAuthCredential(
		ctx, channelID, expectedAuthType, expectedCredential, nextCredential,
	)
}

func (s *snapshotBarrierStore) ListConfigs(ctx context.Context) ([]*model.Config, error) {
	configs, err := s.Store.ListConfigs(ctx)
	if err != nil {
		return nil, err
	}
	call := s.calls.Add(1)
	if call <= 2 {
		if call == 2 {
			close(s.ready)
		}
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return configs, nil
}

func (s *concurrentOAuthWinnerStore) CompareAndSwapOAuthCredential(
	ctx context.Context,
	channelID int64,
	expectedAuthType, expectedCredential, nextCredential string,
) (bool, error) {
	if injected, err := s.injectWinner(ctx, channelID, expectedCredential); injected || err != nil {
		return false, err
	}
	return s.Store.CompareAndSwapOAuthCredential(ctx, channelID, expectedAuthType, expectedCredential, nextCredential)
}

func (s *concurrentOAuthWinnerStore) CompareAndSwapOAuthUsage(
	ctx context.Context, channelID int64, expectedAuthType, expectedCredential, nextCredential string,
) (bool, error) {
	if injected, err := s.injectWinner(ctx, channelID, expectedCredential); injected || err != nil {
		return false, err
	}
	return s.Store.CompareAndSwapOAuthUsage(ctx, channelID, expectedAuthType, expectedCredential, nextCredential)
}

func (s *concurrentOAuthWinnerStore) injectWinner(ctx context.Context, channelID int64, expectedCredential string) (bool, error) {
	injected := false
	s.once.Do(func() {
		injected = true
		updated, err := s.Store.CompareAndSwapOAuthCredential(
			ctx, channelID, s.authType, expectedCredential, s.winnerJSON,
		)
		if err != nil {
			s.winnerErr = err
		} else if !updated {
			s.winnerErr = fmt.Errorf("inject concurrent OAuth winner: compare and swap missed")
		}
	})
	return injected, s.winnerErr
}

// parseTokenRequestForm fills request.Form from either grant encoding: native
// Codex refreshes with a JSON body, authorization-code exchanges use a form.
func parseTokenRequestForm(request *http.Request) error {
	if !strings.HasPrefix(request.Header.Get("Content-Type"), "application/json") {
		return request.ParseForm()
	}
	var grant map[string]string
	if err := json.NewDecoder(request.Body).Decode(&grant); err != nil {
		return err
	}
	request.Form = url.Values{}
	for key, value := range grant {
		request.Form.Set(key, value)
	}
	return nil
}

func codexTestIDToken(t *testing.T, email, accountID string) string {
	return codexTestIDTokenForPlan(t, email, accountID, "plus")
}

func codexTestIDTokenForPlan(t *testing.T, email, accountID, planType string) string {
	t.Helper()
	claims, err := json.Marshal(map[string]any{
		"email": email,
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_user_id":                   "user-" + email,
			"chatgpt_account_id":                accountID,
			"chatgpt_plan_type":                 planType,
			"chatgpt_subscription_active_start": codexTestSubscriptionActiveStart,
			"chatgpt_subscription_active_until": codexTestSubscriptionActiveUntil,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return "x." + base64.RawURLEncoding.EncodeToString(claims) + ".y"
}

const anthropicResetTestOrganization = "11111111-2222-4333-8444-555555555555"
const anthropicResetTestGrant = `{"cedar_ember":{"eligible":true,"at_limit":true,"next_grant_id":"private_grant","grants":[{"id":"private_grant","label":"Native reset","resets_left":2,"clears":["five_hour","seven_day"],"usable_now":true}]}}`

func createAnthropicResetTestChannel(t *testing.T, store storage.Store, account string, usage *oauthcost.Usage) *model.Config {
	t.Helper()
	credential := &anthropicauth.Credential{Type: anthropicauth.ChannelType, AccessToken: "access-" + account, RefreshToken: "refresh-" + account,
		Scope: "user:inference user:profile", Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), AccountUUID: account,
		OrgUUID: "untrusted-cached-organization", QuotaCostUsage: usage}
	raw, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := store.CreateConfig(context.Background(), &model.Config{Name: "reset-" + account, AuthType: model.AuthTypeAnthropicOAuth,
		OAuthCredential: raw, URLs: model.ChannelURLs{{URL: anthropicauth.DefaultUpstreamURL, Protocols: []string{"anthropic"}}}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func anthropicResetTestResponse(request *http.Request, status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: request}, nil
}

func configureAnthropicResetTestClient(server *Server, store storage.Store, transport oauthUsageRoundTripper) {
	server.client = &http.Client{Transport: transport}
	server.cooldownManager = cooldown.NewManager(store)
	server.anthropicCredentials = newAnthropicCredentialManager(anthropicauth.NewService(server.client), store,
		func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil)
}

func requestAnthropicResetRedeemHTTP(t *testing.T, server *Server, id int64) (*httptest.ResponseRecorder, APIResponse[anthropicResetOutcome]) {
	t.Helper()
	router := gin.New()
	router.POST("/admin/channels/:id/anthropic-reset-credits/redeem", server.HandleRedeemAnthropicResetCredits)
	request := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/admin/channels/%d/anthropic-reset-credits/redeem", id), nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	var response APIResponse[anthropicResetOutcome]
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode HTTP result: %v: %s", err, recorder.Body.String())
	}
	return recorder, response
}

func TestHandleAnthropicResetRedeemSuccess(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	now := time.Now().UTC()
	usage := &oauthcost.Usage{Windows: []*oauthcost.Window{
		{Key: oauthcost.Key("", "five_hour"), Family: oauthcost.FamilyAll, WindowSeconds: 5 * 3600, StartedAt: now.Add(-time.Hour).Unix(), ResetAt: now.Add(4 * time.Hour).Unix()},
		{Key: oauthcost.Key("", "seven_day"), Family: oauthcost.FamilyAll, WindowSeconds: 7 * 24 * 3600, StartedAt: now.Add(-24 * time.Hour).Unix(), ResetAt: now.Add(6 * 24 * time.Hour).Unix()},
		{Key: oauthcost.Key("Claude Sonnet", "seven_day_sonnet"), Family: oauthcost.FamilySonnet, WindowSeconds: 7 * 24 * 3600, StartedAt: now.Add(-24 * time.Hour).Unix(), ResetAt: now.Add(6 * 24 * time.Hour).Unix()},
		{Key: oauthcost.Key("Claude Fable", "seven_day_fable"), Family: oauthcost.FamilyFable, WindowSeconds: 7 * 24 * 3600, StartedAt: now.Add(-24 * time.Hour).Unix(), ResetAt: now.Add(6 * 24 * time.Hour).Unix()},
	}}
	cfg := createAnthropicResetTestChannel(t, store, "success-account", usage)
	ctx := context.Background()
	for _, entry := range []struct {
		model string
		cost  float64
	}{{"claude-sonnet-4-5", 1}, {"claude-fable-5", 2}} {
		if err := store.AddLog(ctx, &model.LogEntry{ChannelID: cfg.ID, Time: model.JSONTime{Time: now.Add(-time.Minute)}, Model: entry.model, StatusCode: 200, Cost: entry.cost}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetChannelCooldown(ctx, cfg.ID, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	posts := 0
	transport := oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodPost {
			posts++
			if request.URL.Path != "/api/organizations/"+anthropicResetTestOrganization+"/reset_rate_limits" || request.GetBody != nil || request.Header.Get("Idempotency-Key") != "" {
				t.Errorf("unsafe claim request: %s %v", request.URL, request.Header)
			}
			var payload map[string]string
			if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			requestID, err := uuid.Parse(payload["request_id"])
			if payload["program"] != "cedar_ember" || payload["grant_id"] != "private_grant" || err != nil || requestID == uuid.Nil {
				t.Errorf("claim payload = %v", payload)
			}
			return anthropicResetTestResponse(request, 200, `{"result":"reset","cleared":["five_hour","private_identifier"],"reason":"private_grant"}`)
		}
		if request.URL.Path == "/api/oauth/profile" {
			return anthropicResetTestResponse(request, 200, `{"organization":{"uuid":"`+anthropicResetTestOrganization+`"},"account":{"subscription_type":"max"}}`)
		}
		if request.URL.Query().Get("skip_spend") == "1" {
			return anthropicResetTestResponse(request, 200, anthropicResetTestGrant)
		}
		return anthropicResetTestResponse(request, 200, fmt.Sprintf(`{"five_hour":{"utilization":0,"resets_at":%q},"seven_day":{"utilization":40,"resets_at":%q},"seven_day_sonnet":{"utilization":50,"resets_at":%q},"seven_day_overage_included":{"utilization":60,"resets_at":%q}}`, now.Add(4*time.Hour).Format(time.RFC3339), now.Add(6*24*time.Hour).Format(time.RFC3339), now.Add(6*24*time.Hour).Format(time.RFC3339), now.Add(6*24*time.Hour).Format(time.RFC3339)))
	})
	configureAnthropicResetTestClient(server, store, transport)
	w, response := requestAnthropicResetRedeemHTTP(t, server, cfg.ID)
	if w.Code != 200 || !response.Success || response.Data.Outcome != "reset" || posts != 1 || !reflect.DeepEqual(response.Data.Cleared, []string{"five_hour"}) {
		t.Fatalf("first result = %d %+v posts=%d", w.Code, response, posts)
	}
	for _, secret := range []string{"private_grant", "private_identifier", anthropicResetTestOrganization, "access-success-account"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatalf("private value leaked: %s", w.Body.String())
		}
	}
	fresh, err := store.GetConfig(ctx, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	credential, err := anthropicauth.ParseCredential([]byte(fresh.OAuthCredential))
	if err != nil {
		t.Fatal(err)
	}
	if credential.QuotaCostUsage.EpochAt != 0 {
		t.Fatal("partial reset changed the global quota epoch")
	}
	views, err := store.OAuthQuotaCostViews(ctx, map[int64]*oauthcost.Usage{cfg.ID: credential.QuotaCostUsage}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]int64{"|five_hour": 0, "|seven_day": 3_000_000, "claude sonnet|seven_day_sonnet": 1_000_000, "claude fable|seven_day_fable": 2_000_000} {
		window := views[cfg.ID].FindWindow(key)
		if window == nil || window.StandardCostMicroUSD != want {
			t.Fatalf("window %s = %+v want %d", key, window, want)
		}
	}
	cooldowns, err := store.GetAllChannelCooldowns(ctx)
	if err != nil || cooldowns[cfg.ID].After(time.Now()) {
		t.Fatalf("cooldown remained: %v %v", cooldowns, err)
	}
}

func TestHandleAnthropicResetRedeemUnknownAllowsLaterExplicitAttempt(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name           string
		status         int
		body           string
		transportError bool
	}{
		{"network", 0, "", true}, {"malformed", 200, "{", false}, {"server-error", 500, "{}", false},
		{"redirect", 302, "", false}, {"unconfirmed", 200, `{"result":"reset","reason":"reset_unconfirmed"}`, false},
		{"unavailable", 200, `{"result":"unavailable"}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			first := createAnthropicResetTestChannel(t, store, "unknown-first", nil)
			second := createAnthropicResetTestChannel(t, store, "unknown-second", nil)
			before, _ := store.GetConfig(context.Background(), first.ID)
			posts, queries := 0, 0
			requestIDs := make(map[string]bool)
			transport := oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
				if request.Method == http.MethodPost {
					posts++
					var payload map[string]string
					if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
						t.Fatal(err)
					}
					requestID, err := uuid.Parse(payload["request_id"])
					if err != nil || requestID == uuid.Nil || requestIDs[payload["request_id"]] {
						t.Fatalf("request ID must be a fresh UUID: %v", payload)
					}
					requestIDs[payload["request_id"]] = true
					if test.transportError {
						return nil, errors.New("connection lost")
					}
					return anthropicResetTestResponse(request, test.status, test.body)
				}
				if request.URL.Path == "/api/oauth/profile" {
					return anthropicResetTestResponse(request, 200, `{"organization":{"uuid":"`+anthropicResetTestOrganization+`"}}`)
				}
				queries++
				return anthropicResetTestResponse(request, 200, anthropicResetTestGrant)
			})
			configureAnthropicResetTestClient(server, store, transport)
			w, result := requestAnthropicResetRedeemHTTP(t, server, first.ID)
			if w.Code != 200 || result.Data.Outcome != "unknown" || result.Data.Reason == "" || posts != 1 || queries != 1 {
				t.Fatalf("unknown = %d %+v posts=%d", w.Code, result, posts)
			}
			after, _ := store.GetConfig(context.Background(), first.ID)
			if after.OAuthCredential != before.OAuthCredential {
				t.Fatal("unknown reset changed local quota")
			}
			for _, id := range []int64{first.ID, second.ID} {
				w, next := requestAnthropicResetRedeemHTTP(t, server, id)
				if w.Code != 200 || next.Data.Outcome != "unknown" || posts != queries {
					t.Fatalf("later explicit attempt = %d %+v posts=%d queries=%d", w.Code, next, posts, queries)
				}
			}
			if posts != 3 {
				t.Fatalf("explicit attempts = %d, want 3", posts)
			}
		})
	}
}

func TestHandleAnthropicResetRedeemConcurrentChannelAndOrganization(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	first := createAnthropicResetTestChannel(t, store, "concurrent-first", nil)
	second := createAnthropicResetTestChannel(t, store, "concurrent-second", nil)
	claimStarted, releaseClaim := make(chan struct{}), make(chan struct{})
	var posts atomic.Int32
	configureAnthropicResetTestClient(server, store, oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodPost {
			if posts.Add(1) == 1 {
				close(claimStarted)
				<-releaseClaim
			}
			return anthropicResetTestResponse(request, 200, `{"result":"not_limited"}`)
		}
		if request.URL.Path == "/api/oauth/profile" {
			return anthropicResetTestResponse(request, 200, `{"organization":{"uuid":"`+anthropicResetTestOrganization+`"}}`)
		}
		return anthropicResetTestResponse(request, 200, anthropicResetTestGrant)
	}))
	finished := make(chan int, 1)
	go func() {
		w, _ := requestAnthropicResetRedeemHTTP(t, server, first.ID)
		finished <- w.Code
	}()
	select {
	case <-claimStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("claim never started")
	}
	for _, id := range []int64{first.ID, second.ID} {
		w, _ := requestAnthropicResetRedeemHTTP(t, server, id)
		if w.Code != 409 || posts.Load() != 1 {
			t.Errorf("concurrent channel %d = %d posts=%d", id, w.Code, posts.Load())
		}
	}
	close(releaseClaim)
	if status := <-finished; status != 200 {
		t.Fatalf("first claim status = %d", status)
	}
	w, result := requestAnthropicResetRedeemHTTP(t, server, second.ID)
	if w.Code != 200 || result.Data.Outcome != "not_limited" || posts.Load() != 2 {
		t.Fatalf("later claim = %d %+v posts=%d", w.Code, result, posts.Load())
	}
}

/**
 * @brief 管理员兑换只验证持有券，资格和限制决定由实际 HTTP 上游响应返回
 * @param t Go 测试上下文
 */
func TestHandleAnthropicResetRedeemDefersAvailabilityToUpstream(t *testing.T) {
	grant := `{"id":"first","label":"First","resets_left":2,"clears":["five_hour"]}`
	second := `{"id":"second","label":"Second","resets_left":1,"clears":["seven_day"]}`
	rejected := `{"eligible":false,"at_limit":false,"cooldown_until":"2100-01-01T00:00:00Z","next_grant_id":"first","grants":[{"id":"first","resets_left":2,"clears":["five_hour"],"usable_now":false,"use_requires_limit":true,"blocking":["five_hour"]}]}`
	for _, test := range []struct {
		name, block, grantID, reply, outcome, reason string
	}{
		{"missing flags", `{"grants":[` + grant + `]}`, "first", `{"result":"not_limited"}`, "not_limited", ""},
		{"rejected flags", rejected, "first", `{"result":"ineligible","reason":"tenure"}`, "ineligible", "tenure"},
		{"upstream cooldown", rejected, "first", `{"result":"cooldown","cooldown_until":"2100-01-01T00:00:00Z"}`, "cooldown", ""},
		{"next grant preferred", `{"next_grant_id":"second","grants":[` + grant + `,` + second + `]}`, "second", `{"result":"not_limited"}`, "not_limited", ""},
		{"unknown next grant", `{"next_grant_id":"missing","grants":[` + grant + `,` + second + `]}`, "first", `{"result":"ineligible","reason":"not_next_grant"}`, "ineligible", "not_next_grant"},
		{"expired next grant", `{"next_grant_id":"second","grants":[` + grant + `,{"id":"second","resets_left":1,"clears":["seven_day"],"ends_at":"2000-01-01T00:00:00Z"}]}`, "first", `{"result":"already_used"}`, "already_used", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			cfg := createAnthropicResetTestChannel(t, store, "availability-account", nil)
			var posts atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if request.Method == http.MethodPost {
					posts.Add(1)
					var payload map[string]string
					if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
						t.Error(err)
					}
					if payload["grant_id"] != test.grantID || payload["program"] != "cedar_ember" || request.URL.Path != "/api/organizations/"+anthropicResetTestOrganization+"/reset_rate_limits" {
						t.Errorf("claim = %s %+v", request.URL, payload)
					}
					_, _ = io.WriteString(w, test.reply)
					return
				}
				if request.URL.Path == "/api/oauth/profile" {
					_, _ = io.WriteString(w, `{"organization":{"uuid":"`+anthropicResetTestOrganization+`"}}`)
					return
				}
				_, _ = io.WriteString(w, `{"cedar_ember":`+test.block+`}`)
			}))
			defer upstream.Close()
			server.configService = newStubConfigService(map[string]string{config.AnthropicBaseURLSettingKey: upstream.URL})
			configureAnthropicResetTestClient(server, store, oauthUsageRoundTripper(http.DefaultTransport.RoundTrip))
			w, response := requestAnthropicResetRedeemHTTP(t, server, cfg.ID)
			if w.Code != http.StatusOK || !response.Success || response.Data.Outcome != test.outcome || response.Data.Reason != test.reason || posts.Load() != 1 {
				t.Fatalf("upstream availability = %d %+v posts=%d", w.Code, response, posts.Load())
			}
			if test.outcome == "cooldown" && (response.Data.CooldownUntil == nil || response.Data.CooldownUntil.Year() != 2100) {
				t.Fatalf("upstream cooldown = %+v", response.Data)
			}
		})
	}
}

/**
 * @brief 无持有券时兑换接口返回未执行错误且不发送兑换 POST
 * @param t Go 测试上下文
 */
func TestHandleAnthropicResetRedeemRequiresHeldCredit(t *testing.T) {
	for _, test := range []struct {
		name, body string
	}{
		{"absent", `{}`},
		{"null", `{"cedar_ember":null}`},
		{"empty", `{"cedar_ember":{"grants":[]}}`},
		{"used", `{"cedar_ember":{"grants":[{"id":"first","resets_left":0,"clears":["five_hour"]}]}}`},
		{"paused", `{"cedar_ember":{"grants":[{"id":"first","resets_left":1,"clears":["five_hour"],"paused":true}]}}`},
		{"future", `{"cedar_ember":{"grants":[{"id":"first","resets_left":1,"clears":["five_hour"],"starts_at":"2100-01-01T00:00:00Z"}]}}`},
		{"expired", `{"cedar_ember":{"grants":[{"id":"first","resets_left":1,"clears":["five_hour"],"ends_at":"2000-01-01T00:00:00Z"}]}}`},
		{"invalid ID", `{"cedar_ember":{"grants":[{"id":"INVALID","resets_left":1,"clears":["five_hour"]}]}}`},
		{"no windows", `{"cedar_ember":{"grants":[{"id":"first","resets_left":1}]}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			cfg := createAnthropicResetTestChannel(t, store, "no-credit-account", nil)
			posts := 0
			configureAnthropicResetTestClient(server, store, oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
				if request.Method == http.MethodPost {
					posts++
					return anthropicResetTestResponse(request, 200, `{"result":"reset"}`)
				}
				if request.URL.Path == "/api/oauth/profile" {
					return anthropicResetTestResponse(request, 200, `{"organization":{"uuid":"`+anthropicResetTestOrganization+`"}}`)
				}
				return anthropicResetTestResponse(request, 200, test.body)
			}))
			w, _ := requestAnthropicResetRedeemHTTP(t, server, cfg.ID)
			var response APIResponse[struct {
				Code string `json:"code"`
			}]
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusConflict || response.Data.Code != "reset_not_available" || posts != 0 {
				t.Fatalf("missing credit = %d %s posts=%d", w.Code, w.Body.String(), posts)
			}
		})
	}
}

func TestHandleAnthropicResetRedeemExhaustedPreparationSkipsClaim(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	cfg := createAnthropicResetTestChannel(t, store, "exhausted-account", nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	posts := 0
	configureAnthropicResetTestClient(server, store, oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodPost {
			posts++
			return anthropicResetTestResponse(request, 200, `{"result":"reset"}`)
		}
		if request.URL.Path == "/api/oauth/profile" {
			return anthropicResetTestResponse(request, 200, `{"organization":{"uuid":"`+anthropicResetTestOrganization+`"}}`)
		}
		cancel() // the eligibility answer arrives as the request budget runs out
		return anthropicResetTestResponse(request, 200, anthropicResetTestGrant)
	}))
	router := gin.New()
	router.POST("/admin/channels/:id/anthropic-reset-credits/redeem", server.HandleRedeemAnthropicResetCredits)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("/admin/channels/%d/anthropic-reset-credits/redeem", cfg.ID), nil))
	var response APIResponse[struct {
		Code string `json:"code"`
	}]
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusGatewayTimeout || response.Data.Code != "reset_prepare_timeout" || posts != 0 {
		t.Fatalf("exhausted preparation = %d %s posts=%d", recorder.Code, recorder.Body.String(), posts)
	}
}

func TestHandleAnthropicResetRedeemMissingWindowSurvivesFailedRefresh(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	cfg := createAnthropicResetTestChannel(t, store, "missing-window-account", nil)
	now := time.Now().UTC()
	if err := store.AddLog(context.Background(), &model.LogEntry{ChannelID: cfg.ID, Time: model.JSONTime{Time: now.Add(-time.Hour)}, Model: "claude-sonnet-4-5", StatusCode: 200, Cost: 5}); err != nil {
		t.Fatal(err)
	}
	refreshFails := true
	configureAnthropicResetTestClient(server, store, oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodPost {
			return anthropicResetTestResponse(request, 200, `{"result":"reset","cleared":["seven_day"]}`)
		}
		if request.URL.Path == "/api/oauth/profile" {
			return anthropicResetTestResponse(request, 200, `{"organization":{"uuid":"`+anthropicResetTestOrganization+`"}}`)
		}
		if request.URL.Query().Get("skip_spend") == "1" {
			return anthropicResetTestResponse(request, 200, anthropicResetTestGrant)
		}
		if refreshFails {
			return anthropicResetTestResponse(request, 503, `{}`)
		}
		return anthropicResetTestResponse(request, 200, fmt.Sprintf(`{"five_hour":{"utilization":20,"resets_at":%q},"seven_day":{"utilization":0,"resets_at":%q}}`, now.Add(4*time.Hour).Format(time.RFC3339), now.Add(6*24*time.Hour).Format(time.RFC3339)))
	}))
	w, result := requestAnthropicResetRedeemHTTP(t, server, cfg.ID)
	if w.Code != 200 || result.Data.Outcome != "reset" || len(result.Data.Warnings) == 0 {
		t.Fatalf("reset with failed refresh = %d %+v", w.Code, result)
	}
	refreshFails = false
	c, w := newTestContext(t, newRequest(http.MethodPost, fmt.Sprintf("/admin/channels/%d/oauth-usage", cfg.ID), nil))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(cfg.ID, 10)}}
	server.HandleOAuthUsage(c)
	var usageResponse APIResponse[oauthUsageSummary]
	if err := json.Unmarshal(w.Body.Bytes(), &usageResponse); err != nil || w.Code != 200 {
		t.Fatalf("later usage = %d %v %s", w.Code, err, w.Body.String())
	}
	for _, window := range usageResponse.Data.Windows {
		want := int64(5_000_000)
		if window.Kind == "seven_day" {
			want = 0
		}
		if window.StandardCostMicroUSD == nil || *window.StandardCostMicroUSD != want {
			t.Fatalf("later %s cost = %v want %d", window.Kind, window.StandardCostMicroUSD, want)
		}
	}
}

func TestHandleAnthropicResetRedeemMetadataRefreshesButClaimDoesNotRetry(t *testing.T) {
	t.Parallel()
	for _, rejected := range []string{"profile", "usage", "claim"} {
		t.Run(rejected, func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			cfg := createAnthropicResetTestChannel(t, store, "refresh-account", nil)
			posts, refreshes := 0, 0
			configureAnthropicResetTestClient(server, store, oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
				if request.URL.Path == "/token" {
					refreshes++
					return anthropicResetTestResponse(request, 200, `{"access_token":"rotated-access","refresh_token":"rotated-refresh","expires_in":3600,"scope":"user:inference user:profile","token_type":"Bearer"}`)
				}
				if request.Method == http.MethodPost {
					posts++
					if rejected == "claim" {
						return anthropicResetTestResponse(request, 401, `{}`)
					}
					if request.Header.Get("Authorization") != "Bearer rotated-access" {
						t.Errorf("claim used rejected token: %q", request.Header.Get("Authorization"))
					}
					return anthropicResetTestResponse(request, 200, `{"result":"not_limited"}`)
				}
				oldToken := request.Header.Get("Authorization") == "Bearer access-refresh-account"
				if request.URL.Path == "/api/oauth/profile" {
					if rejected == "profile" && oldToken {
						return anthropicResetTestResponse(request, 401, `{}`)
					}
					return anthropicResetTestResponse(request, 200, `{"organization":{"uuid":"`+anthropicResetTestOrganization+`"}}`)
				}
				if rejected == "usage" && oldToken {
					return anthropicResetTestResponse(request, 401, `{}`)
				}
				return anthropicResetTestResponse(request, 200, anthropicResetTestGrant)
			}))
			server.anthropicCredentials.service.TokenURL = "https://oauth.example.test/token"
			w, response := requestAnthropicResetRedeemHTTP(t, server, cfg.ID)
			wantOutcome, wantRefreshes := "not_limited", 1
			if rejected == "claim" {
				wantOutcome, wantRefreshes = "ineligible", 0
			}
			if w.Code != 200 || response.Data.Outcome != wantOutcome || posts != 1 || refreshes != wantRefreshes {
				t.Fatalf("401 at %s = %d %+v claims=%d refreshes=%d", rejected, w.Code, response, posts, refreshes)
			}
		})
	}
}

func TestHandleAnthropicResetRedeemChangedIdentitySkipsLocalRepair(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	cfg := createAnthropicResetTestChannel(t, store, "original-account", nil)
	ctx := context.Background()
	configureAnthropicResetTestClient(server, store, oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodPost {
			fresh, err := store.GetConfig(ctx, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			credential, err := anthropicauth.ParseCredential([]byte(fresh.OAuthCredential))
			if err != nil {
				t.Fatal(err)
			}
			credential.AccountUUID = "new-account"
			raw, err := credential.JSON()
			if err != nil {
				t.Fatal(err)
			}
			if changed, err := store.CompareAndSwapOAuthCredential(ctx, cfg.ID, model.AuthTypeAnthropicOAuth, fresh.OAuthCredential, raw); err != nil || !changed {
				t.Fatal(err)
			}
			if err = store.SetChannelCooldown(ctx, cfg.ID, time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			return anthropicResetTestResponse(request, 200, `{"result":"reset","cleared":["seven_day"]}`)
		}
		if request.URL.Path == "/api/oauth/profile" {
			return anthropicResetTestResponse(request, 200, `{"organization":{"uuid":"`+anthropicResetTestOrganization+`"}}`)
		}
		if request.URL.Query().Get("skip_spend") != "1" {
			t.Error("refreshed the replacement identity after the original reset")
		}
		return anthropicResetTestResponse(request, 200, anthropicResetTestGrant)
	}))
	w, response := requestAnthropicResetRedeemHTTP(t, server, cfg.ID)
	if w.Code != 200 || response.Data.Outcome != "reset" || response.Data.Usage != nil || len(response.Data.Warnings) == 0 {
		t.Fatalf("changed identity result = %d %+v", w.Code, response)
	}
	cooldowns, _ := store.GetAllChannelCooldowns(ctx)
	if !cooldowns[cfg.ID].After(time.Now()) {
		t.Fatal("reset cleared the replacement account's cooldown")
	}
	fresh, _ := store.GetConfig(ctx, cfg.ID)
	credential, err := anthropicauth.ParseCredential([]byte(fresh.OAuthCredential))
	if err != nil || credential.AccountUUID != "new-account" || credential.QuotaCostUsage != nil {
		t.Fatalf("reset changed replacement quota: %+v %v", credential, err)
	}
}

func newCodexAuthTestStore(t *testing.T) storage.Store {
	t.Helper()
	store, err := storage.CreateSQLiteStore(":memory:")
	if err != nil {
		t.Fatalf("CreateSQLiteStore() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func newAntigravityPaidTierTestService(t *testing.T) *antigravityauth.Service {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/userinfo":
			emails := map[string]string{"Bearer at-refreshed-secret": "new@example.com", "Bearer at-gravity-explicit": "gravity-explicit@example.com", "Bearer at-gravity-inferred": "gravity-inferred@example.com"}
			email := emails[r.Header.Get("Authorization")]
			if email == "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"email": email})
		case "/token":
			if err := r.ParseForm(); err != nil {
				t.Fatalf("ParseForm: %v", err)
			}
			if r.Form.Get("grant_type") != "refresh_token" {
				t.Fatalf("token grant = %q", r.Form.Get("grant_type"))
			}
			if r.Form.Get("refresh_token") == "rt-unusable-secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"access_token":"at-refreshed-secret","refresh_token":"rt-rotated-secret","expires_in":3600}`)
		case "/v1internal:loadCodeAssist":
			if r.Header.Get("Authorization") == "Bearer at-must-not-overwrite" {
				http.Error(w, "duplicate credentials must not be validated", http.StatusInternalServerError)
				return
			}
			if r.Header.Get("Authorization") == "Bearer at-unusable-secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"cloudaicompanionProject":"project-new","paidTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	service := antigravityauth.NewService(server.Client())
	service.TokenURL = server.URL + "/token"
	service.UserInfoURL = server.URL + "/userinfo"
	service.DailyAPIBaseURL = server.URL
	return service
}

func newAcceptedCodexImportClient() *http.Client {
	return &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		switch {
		case request.Method == http.MethodGet && request.URL.String() == codexUsageURL &&
			request.Header.Get("Authorization") == "Bearer at-must-not-overwrite":
			return nil, fmt.Errorf("duplicate credentials must not be validated")
		case request.Method == http.MethodGet && request.URL.String() == codexUsageURL:
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{}`)),
				Request:    request,
			}, nil
		case request.Method == http.MethodPost && request.URL.String() == codexauth.DefaultTokenURL:
			if err := parseTokenRequestForm(request); err != nil {
				return nil, fmt.Errorf("parse Codex refresh request: %w", err)
			}
			if request.Form.Get("grant_type") != "refresh_token" || request.Form.Get("refresh_token") == "" {
				return nil, fmt.Errorf("invalid Codex refresh request")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"at-refreshed-import-test","expires_in":604800}`)),
				Request:    request,
			}, nil
		default:
			return nil, fmt.Errorf("unexpected Codex import validation request: %s %s", request.Method, request.URL.Host)
		}
	})}
}

func xaiTestCredential(accessToken, refreshToken string, expiresAt time.Time) *xaiauth.Credential {
	return &xaiauth.Credential{
		Type: xaiauth.ChannelType, AuthKind: "oauth", AccessToken: accessToken, RefreshToken: refreshToken,
		Expired: expiresAt.UTC().Format(time.RFC3339), ClientID: xaiauth.ClientID, TokenEndpoint: xaiauth.TokenURL,
	}
}

func TestCompleteXAICredentialProbesBillingWithoutRefreshingFreshToken(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		requests.Add(1)
		if request.Method != http.MethodGet || request.URL.String() != xaiauth.CLIBaseURL+"/billing" {
			return nil, fmt.Errorf("unexpected request: %s %s", request.Method, request.URL)
		}
		if request.Header.Get("Authorization") != "Bearer fresh-access" {
			return nil, fmt.Errorf("unexpected authorization")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"subscription_tier":"pro","entitlement_status":"active"}`)), Request: request}, nil
	})}

	got, err := completeXAICredential(context.Background(), xaiauth.NewService(client), client, xaiTestCredential("fresh-access", "refresh-secret", time.Now().Add(time.Hour)), xaiauth.CLIBaseURL)
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "fresh-access" || got.SubscriptionTier != "pro" || got.EntitlementStatus != "active" || requests.Load() != 1 {
		t.Fatalf("completion = %s, requests=%d", got, requests.Load())
	}
}

func TestCompleteXAICredentialRefreshesBadCredentialOnlyOnce(t *testing.T) {
	t.Parallel()
	var probes atomic.Int32
	var refreshes atomic.Int32
	client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		switch request.Method {
		case http.MethodGet:
			probe := probes.Add(1)
			status := http.StatusUnauthorized
			body := `{}`
			if probe == 2 && request.Header.Get("Authorization") == "Bearer rotated-access" {
				status = http.StatusOK
				body = `{"subscription_tier":"premium"}`
			}
			return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
		case http.MethodPost:
			refreshes.Add(1)
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"access_token":"rotated-access","refresh_token":"rotated-refresh","expires_in":3600}`)), Request: request}, nil
		default:
			return nil, fmt.Errorf("unexpected method %s", request.Method)
		}
	})}

	got, err := completeXAICredential(context.Background(), xaiauth.NewService(client), client, xaiTestCredential("rejected-access", "refresh-secret", time.Now().Add(time.Hour)), xaiauth.CLIBaseURL)
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "rotated-access" || got.RefreshToken != "rotated-refresh" || probes.Load() != 2 || refreshes.Load() != 1 {
		t.Fatalf("completion = %s, probes=%d refreshes=%d", got, probes.Load(), refreshes.Load())
	}
}

func TestCompleteXAICredentialRejectsIndeterminateBillingWithoutRefresh(t *testing.T) {
	t.Parallel()
	secret := "body-must-not-leak"
	var refreshes atomic.Int32
	client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodPost {
			refreshes.Add(1)
		}
		return &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"` + secret + `"}`)), Request: request}, nil
	})}

	_, err := completeXAICredential(context.Background(), xaiauth.NewService(client), client, xaiTestCredential("fresh-access", "refresh-secret", time.Now().Add(time.Hour)), xaiauth.CLIBaseURL)
	if err == nil || strings.Contains(err.Error(), secret) || refreshes.Load() != 0 {
		t.Fatalf("unsafe completion error=%v refreshes=%d", err, refreshes.Load())
	}
}

func codeBuddyModelCatalogTestClient() *http.Client {
	return &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != "/v3/config" {
			return nil, fmt.Errorf("unexpected model request: %s %s", r.Method, r.URL.Path)
		}
		return jsonResponse(r, `{"code":0,"data":{"agents":[{"name":"cli","models":["live-model","disabled-model"]}],"models":[{"id":"live-model"},{"id":"disabled-model","disabled":true},{"id":"not-cli"}]}}`)
	})}
}

/**
 * @brief 验证凭证导入使用实时目录且不接受外部签到记录。
 * @param t 测试上下文。
 */
func TestCodeBuddyCredentialImportUsesLiveModels(t *testing.T) {
	t.Parallel()
	for _, edition := range []struct {
		name          string
		international bool
		baseURL       string
		storedBaseURL string
	}{
		{name: "domestic", baseURL: codebuddyauth.BaseURL},
		{name: "international", international: true, baseURL: codebuddyauth.InternationalBaseURL},
		{name: "legacy-workbuddy", international: true, baseURL: codebuddyauth.InternationalBaseURL, storedBaseURL: codebuddyauth.WorkBuddyBaseURL},
	} {
		for _, unavailable := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/unavailable=%v", edition.name, unavailable), func(t *testing.T) {
				srv := newInMemoryServer(t)
				catalog := codeBuddyModelCatalogTestClient()
				srv.client = &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
					if r.URL.String() != edition.baseURL+"/v3/config" {
						return nil, fmt.Errorf("unexpected model URL: %s", r.URL)
					}
					if unavailable {
						return nil, errors.New("catalog unavailable")
					}
					return catalog.Transport.RoundTrip(r)
				})}
				raw := fmt.Sprintf(`{"base_url":%q,"auth":{"accessToken":"access"},"account":{"uid":"uid"},"pending_claim_day":"2027-01-01"}`, edition.storedBaseURL)
				c, w := newTestContext(t, httptest.NewRequest(http.MethodPost, "/import", strings.NewReader(raw)))
				if edition.international {
					srv.HandleImportCodeBuddyInternationalCredential(c)
				} else {
					srv.HandleImportCodeBuddyCredential(c)
				}
				configs, err := srv.store.ListConfigs(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if unavailable {
					if w.Code == http.StatusOK || len(configs) != 0 {
						t.Fatalf("failed discovery persisted channel: status=%d count=%d", w.Code, len(configs))
					}
					return
				}
				if w.Code != http.StatusOK || len(configs) != 1 {
					t.Fatalf("import: %d %s", w.Code, w.Body.String())
				}
				credential, err := codebuddyauth.ParseCredential([]byte(configs[0].OAuthCredential))
				wantEndpoint := edition.baseURL
				if edition.storedBaseURL != "" {
					wantEndpoint = edition.storedBaseURL
				}
				if err != nil || credential.Endpoint() != wantEndpoint || credential.PendingClaimDay != "" {
					t.Fatalf("saved credential endpoint: %+v, error=%v", credential, err)
				}
				if len(configs[0].URLs) != 1 || !configs[0].URLs[0].Exact || configs[0].URLs[0].URL != edition.baseURL+"/v2/chat/completions" {
					t.Fatalf("saved completion URL: %+v", configs[0].URLs)
				}
				response, err := sortOAuthFetchModels(srv.fetchCodeBuddyOAuthModels(context.Background(), configs[0], ""))
				if err != nil {
					t.Fatal(err)
				}
				if len(response.Models) != 1 || response.Models[0].Model != "live-model" || !reflect.DeepEqual(configs[0].ModelEntries, response.Models) {
					t.Fatalf("saved=%+v fetched=%+v", configs[0].ModelEntries, response.Models)
				}
			})
		}
	}
}

/**
 * @brief 批量识别 WorkBuddy 凭证时不得从文件导入签到记录。
 * @param t 测试上下文。
 */
func TestCodeBuddyBatchImportWorkbuddyJSON(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)
	srv.client = codeBuddyModelCatalogTestClient()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("files", "workbuddy.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, `{"auth":{"accessToken":"import-access","refreshToken":"import-refresh"},"account":{"uid":"uid"},"checkin_day":"2027-01-01"}`); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("provider", "auto"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	w := importOAuthCredentialsViaJob(t, srv, req)
	if w.Code != 200 {
		t.Fatalf("import: %d %s", w.Code, w.Body.String())
	}
	result := mustParseAPIResponse[oauthCredentialImportSummary](t, w.Body.Bytes())
	if result.Data.Created != 1 || result.Data.Failed != 0 {
		t.Fatalf("summary: %+v", result.Data)
	}
	configs, err := srv.store.ListConfigs(context.Background())
	if err != nil || len(configs) != 1 {
		t.Fatalf("channels=%d err=%v", len(configs), err)
	}
	if !configs[0].UsesCodeBuddyOAuth() || !configs[0].URLs[0].Exact || configs[0].URLs[0].URL != codebuddyauth.CompletionsURL {
		t.Fatal("invalid imported provider endpoint")
	}
	credential, err := codebuddyauth.ParseCredential([]byte(configs[0].OAuthCredential))
	if err != nil || credential.CheckinDay != "" {
		t.Fatal("batch import accepted external check-in state")
	}
	if got := configs[0].ModelEntries; len(got) != 1 || got[0].Model != "live-model" {
		t.Fatalf("imported models = %+v", got)
	}
	if strings.Contains(w.Body.String(), "import-access") || strings.Contains(w.Body.String(), "import-refresh") {
		t.Fatal("import response leaked credentials")
	}
}

/**
 * @brief 验证刷新期间完成的重新授权优先于旧请求的成功或失败结果。
 * @param t 测试上下文。
 */
func TestCodeBuddyImportRefreshAndReauthorization(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		reauthorize   bool
		refreshFailed bool
	}{
		{name: "refresh"},
		{name: "reauthorize during refresh", reauthorize: true},
		{name: "reauthorize with same access token during rejected refresh", reauthorize: true, refreshFailed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newInMemoryServer(t)
			srv.client = codeBuddyModelCatalogTestClient()
			importCredential := func(raw string) int64 {
				t.Helper()
				c, w := newTestContext(t, httptest.NewRequest(http.MethodPost, "/admin/codebuddy/credential/import", strings.NewReader(raw)))
				srv.HandleImportCodeBuddyCredential(c)
				if w.Code != 200 {
					t.Fatalf("import: %d %s", w.Code, w.Body.String())
				}
				result := mustParseAPIResponse[struct {
					ChannelID int64 `json:"channel_id"`
				}](t, w.Body.Bytes())
				return result.Data.ChannelID
			}
			id := importCredential(`{"auth":{"accessToken":"old","refreshToken":"old-refresh"},"account":{"uid":"uid","enterpriseId":"org"}}`)
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			srv.client = &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/v2/plugin/auth/token/refresh" || r.Header.Get("X-Refresh-Token") != "old-refresh" {
					t.Errorf("unexpected refresh request %s", r.URL.Path)
				}
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				if tc.refreshFailed {
					return jsonResponse(r, `{"code":12153}`)
				}
				return jsonResponse(r, `{"code":0,"data":{"accessToken":"rotated","refreshToken":"rotated-refresh","expiresIn":3600}}`)
			})}
			c, w := newTestContext(t, httptest.NewRequest(http.MethodPost, "/refresh", nil))
			c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(id, 10)}}
			done := make(chan struct{})
			go func() { defer close(done); srv.HandleRefreshCodeBuddyCredential(c) }()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("refresh did not start")
			}
			wantToken, wantRefresh := "rotated", "rotated-refresh"
			if tc.reauthorize {
				wantToken, wantRefresh = "new-login", "new-refresh"
				if tc.refreshFailed {
					wantToken = "old"
				}
				raw := fmt.Sprintf(`{"type":"codebuddy","access_token":%q,"refresh_token":%q,"uid":"uid","enterprise_id":"org"}`, wantToken, wantRefresh)
				if updatedID := importCredential(raw); updatedID != id {
					t.Fatalf("duplicate account channel %d != %d", updatedID, id)
				}
			}
			unblock()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("refresh did not finish")
			}
			if w.Code != 200 {
				t.Fatalf("refresh: %d %s", w.Code, w.Body.String())
			}
			cfg, err := srv.store.GetConfig(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			credential, err := codebuddyauth.ParseCredential([]byte(cfg.OAuthCredential))
			if err != nil || credential.AccessToken != wantToken || credential.RefreshToken != wantRefresh || credential.UID != "uid" {
				t.Fatalf("unexpected persisted credential: err=%v", err)
			}
			result := mustParseAPIResponse[struct {
				Credential codebuddyauth.Credential `json:"oauth_credential"`
			}](t, w.Body.Bytes())
			if !result.Success || result.Data.Credential != *credential {
				t.Fatal("refresh did not return the stored credential")
			}
			configs, err := srv.store.ListConfigs(context.Background())
			if err != nil || len(configs) != 1 {
				t.Fatalf("configs=%d err=%v", len(configs), err)
			}
		})
	}
}

/**
 * @brief 验证刷新与额度写入并发时保留最新额度，并报告真实的刷新失败。
 * @param t 测试上下文。
 */
func TestCodeBuddyCredentialRefreshWithConcurrentUsage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		casConflict   bool
		refreshFailed bool
	}{
		{name: "usage updates legacy credential during refresh"},
		{name: "usage wins first refresh CAS", casConflict: true},
		{name: "usage updates credential during rejected refresh", refreshFailed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const raw = `{"auth":{"accessToken":"old-access","refreshToken":"old-refresh","domain":"old-domain"},"account":{"uid":"uid"}}`
			var winner *concurrentOAuthWinnerStore
			srv := newInMemoryServerWithCustomStore(t, func(store storage.Store) storage.Store {
				if !tc.casConflict {
					return store
				}
				winner = &concurrentOAuthWinnerStore{Store: store, authType: model.AuthTypeCodeBuddyOAuth}
				return winner
			})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			cfg, err := srv.store.CreateConfig(ctx, newCodeBuddyChannel("codebuddy-refresh", raw))
			if err != nil {
				t.Fatal(err)
			}
			if winner != nil {
				usage := `{"requested_at":"2026-01-01T00:00:00Z","sampled_at":"2026-01-01T00:00:00Z","summary":{"provider":"codebuddy","codebuddy_credits":{"remain":42}}}`
				winner.winnerJSON = fmt.Sprintf(`{"type":"codebuddy","access_token":"old-access","refresh_token":"old-refresh","domain":"old-domain","uid":"uid","oauth_usage":%q}`, usage)
			}

			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var refreshes atomic.Int32
			srv.client = &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/v2/plugin/auth/token/refresh":
					if refreshes.Add(1) != 1 || r.Header.Get("X-Refresh-Token") != "old-refresh" {
						return nil, errors.New("unexpected refresh grant")
					}
					close(started)
					select {
					case <-release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					if tc.refreshFailed {
						return jsonResponse(r, `{"code":12153}`)
					}
					return jsonResponse(r, `{"code":0,"data":{"accessToken":"rotated","refreshToken":"rotated-refresh","domain":"rotated-domain","expiresIn":3600}}`)
				case "/v2/billing/meter/get-user-resource":
					if r.Header.Get("Authorization") != "Bearer old-access" {
						return nil, errors.New("unexpected token for usage request")
					}
					return jsonResponse(r, `{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CapacityRemain":42}]}}}}`)
				default:
					return nil, fmt.Errorf("unexpected request %s", r.URL.Path)
				}
			})}
			c, w := newTestContext(t, httptest.NewRequest(http.MethodPost, "/refresh", nil).WithContext(ctx))
			c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(cfg.ID, 10)}}
			done := make(chan struct{})
			go func() { defer close(done); srv.HandleRefreshCodeBuddyCredential(c) }()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("refresh did not start")
			}
			if !tc.casConflict {
				summary, err := srv.refreshOAuthUsage(ctx, cfg.ID)
				if err != nil || summary.CodeBuddyCredits == nil || summary.CodeBuddyCredits.Remain != 42 {
					t.Fatalf("refresh usage: %+v, error=%v", summary, err)
				}
			}
			unblock()
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("refresh did not finish")
			}
			latest, err := srv.store.GetConfig(ctx, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			credential, err := codebuddyauth.ParseCredential([]byte(latest.OAuthCredential))
			if err != nil {
				t.Fatal(err)
			}
			usage, _, _ := persistedOAuthUsage([]byte(credential.OAuthUsage), codebuddyauth.ChannelType)
			if usage == nil || usage.CodeBuddyCredits == nil || usage.CodeBuddyCredits.Remain != 42 {
				t.Fatalf("persisted usage: %+v, want remaining credits 42", usage)
			}
			result := mustParseAPIResponse[struct {
				Credential codebuddyauth.Credential `json:"oauth_credential"`
			}](t, w.Body.Bytes())
			if tc.refreshFailed {
				if w.Code != http.StatusBadGateway || result.Success || !strings.Contains(result.Error, "code 12153") {
					t.Fatalf("refresh: %d %s", w.Code, w.Body.String())
				}
				if credential.AccessToken != "old-access" || credential.RefreshToken != "old-refresh" {
					t.Fatal("rejected refresh changed stored tokens")
				}
				return
			}
			if w.Code != http.StatusOK || !result.Success {
				t.Fatalf("refresh: %d %s", w.Code, w.Body.String())
			}
			if result.Data.Credential != *credential || credential.AccessToken != "rotated" ||
				credential.RefreshToken != "rotated-refresh" || credential.Domain != "rotated-domain" ||
				credential.UID != "uid" || credential.ExpiresAt <= time.Now().Unix() || refreshes.Load() != 1 {
				t.Fatal("refresh did not return and persist the rotated credential with the latest usage")
			}
		})
	}
}

func TestCodeBuddyOAuthSessionOwnershipAndCancellation(t *testing.T) {
	t.Parallel()
	for _, edition := range []struct {
		name          string
		international bool
		baseURL       string
	}{
		{name: "domestic", baseURL: codebuddyauth.BaseURL},
		{name: "international", international: true, baseURL: codebuddyauth.InternationalBaseURL},
	} {
		t.Run(edition.name, func(t *testing.T) {
			srv := newInMemoryServer(t)
			srv.codeBuddyService.Client = &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
				if r.URL.Scheme+"://"+r.URL.Host != edition.baseURL {
					return nil, fmt.Errorf("unexpected authorization URL: %s", r.URL)
				}
				if r.URL.Path == "/v2/plugin/auth/state" {
					return jsonResponse(r, fmt.Sprintf(`{"code":0,"data":{"state":"upstream-state","authUrl":%q}}`, edition.baseURL+"/auth"))
				}
				return jsonResponse(r, `{"code":11217}`)
			})}
			call := func(owner, method, path, body string, handler gin.HandlerFunc) *httptest.ResponseRecorder {
				c, w := newTestContext(t, httptest.NewRequest(method, path, strings.NewReader(body)))
				c.Request.Header.Set("Content-Type", "application/json")
				c.Set(webIdentityContextKey, WebIdentity{Role: model.WebRoleAdmin, SessionHash: owner})
				handler(c)
				return w
			}
			start := func() string {
				t.Helper()
				handler := srv.HandleStartCodeBuddyOAuth
				if edition.international {
					handler = srv.HandleStartCodeBuddyInternationalOAuth
				}
				w := call("owner", "POST", "/start", "", handler)
				if w.Code != 200 {
					t.Fatalf("start: %d %s", w.Code, w.Body.String())
				}
				result := mustParseAPIResponse[struct {
					State string `json:"state"`
					URL   string `json:"url"`
				}](t, w.Body.Bytes())
				if result.Data.URL != edition.baseURL+"/auth" {
					t.Fatalf("authorization URL: %s", result.Data.URL)
				}
				if result.Data.State == "" || result.Data.State == "upstream-state" {
					t.Fatal("public state not isolated")
				}
				return result.Data.State
			}
			oldState := start()
			state := start()
			w := call("owner", "GET", "/status?state="+oldState, "", srv.HandleCodeBuddyOAuthStatus)
			if result := mustParseAPIResponse[codeBuddyLoginStatus](t, w.Body.Bytes()); result.Data.Status != "cancelled" {
				t.Fatalf("old login status %s", result.Data.Status)
			}
			for _, method := range []string{"GET", "POST"} {
				handler, path, body := srv.HandleCodeBuddyOAuthStatus, "/status?state="+state, ""
				if method == "POST" {
					handler, path, body = srv.HandleCancelCodeBuddyOAuth, "/cancel", fmt.Sprintf(`{"state":%q}`, state)
				}
				if response := call("other", method, path, body, handler); response.Code != 404 {
					t.Fatalf("other owner got %d", response.Code)
				}
			}
			w = call("owner", "POST", "/cancel", fmt.Sprintf(`{"state":%q}`, state), srv.HandleCancelCodeBuddyOAuth)
			if w.Code != 200 {
				t.Fatalf("cancel: %d", w.Code)
			}
			srv.codeBuddyOAuth.close()
			w = call("owner", "GET", "/status?state="+state, "", srv.HandleCodeBuddyOAuthStatus)
			if result := mustParseAPIResponse[codeBuddyLoginStatus](t, w.Body.Bytes()); result.Data.Status != "cancelled" {
				t.Fatalf("cancel overwritten: %s", result.Data.Status)
			}
			configs, err := srv.store.ListConfigs(context.Background())
			if err != nil || len(configs) != 0 {
				t.Fatalf("cancel created channels=%d err=%v", len(configs), err)
			}
		})
	}
}

/**
 * @brief Verify a scoped-only enterprise credential can provision an AICode channel through the import job.
 * @param t Test context.
 */
func TestHandleImportOAuthCredentialsAntigravityAICode(t *testing.T) {
	server := newInMemoryServerWithSettings(t, map[string]string{config.AntigravityURLSettingKey: antigravityauth.BusinessAICodeAPIBaseURL})
	server.antigravityService.ClientID = "configured-project-client"
	server.antigravityService.ClientSecret = "synthetic-key"
	var oauthCalls, catalogCalls atomic.Int32
	server.antigravityClient = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/token":
			oauthCalls.Add(1)
			if err := req.ParseForm(); err != nil || req.Form.Get("scope") != antigravityauth.AICodeScope {
				return nil, errors.New("unexpected broad token request")
			}
			return jsonResponse(req, `{"scope":"`+antigravityauth.AICodeScope+`","access_token":"import-scoped-token","expires_in":3600}`)
		case "/v1alpha:fetchConfig":
			catalogCalls.Add(1)
			if req.URL.Host != "businessaicode.googleapis.com" || req.Header.Get("Authorization") != "Bearer import-scoped-token" ||
				req.Header.Get("X-Goog-User-Project") != "billing-project" {
				return nil, errors.New("invalid catalog authorization")
			}
			return jsonResponse(req, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["enterprise-agent"]}},"availableExperiences":[{"name":"enterprise-agent","model":{"modelId":"enterprise-model"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M660"}}]}`)
		default:
			return nil, fmt.Errorf("unexpected metadata request %s", req.URL)
		}
	})}
	input := `{"type":"antigravity","auth_mode":"business_licensed_enterprise","quota_project":"projects/billing-project","access_token":"expired-cloud-token","refresh_token":"import-business-grant","expired":"2026-01-01T00:00:00Z"}`
	legacy := &antigravityauth.Credential{AccessToken: "legacy-cloud-token", RefreshToken: "legacy-cloud-grant", ProjectID: "billing-project", Expired: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
	legacyJSON, err := legacy.JSON()
	if err != nil {
		t.Fatal(err)
	}
	legacyChannel, err := server.store.CreateConfig(t.Context(), newAntigravityOAuthChannel(antigravityChannelBaseName(legacy), legacyJSON, []string{"legacy-model"}))
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for i, raw := range []string{input, string(setJSONValue([]byte(input), "refresh_token", "different-user-on-shared-project")), input} {
		part, err := writer.CreateFormFile("files", fmt.Sprintf("enterprise-%d.json", i))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := importOAuthCredentialsViaJob(t, server, request)
	result := mustParseAPIResponse[oauthCredentialImportSummary](t, response.Body.Bytes())
	if response.Code != http.StatusOK || !result.Success || result.Data.Created != 2 || result.Data.Skipped != 1 || result.Data.Failed != 0 {
		t.Fatalf("unexpected import result: %d %s", response.Code, response.Body)
	}
	channels, err := server.store.ListConfigs(t.Context())
	if err != nil || len(channels) != 3 {
		t.Fatalf("list imported channels: %v; count=%d", err, len(channels))
	}
	grants := map[string]bool{}
	for _, channel := range channels {
		if channel.ID == legacyChannel.ID {
			if channel.OAuthCredential != legacyJSON || !slices.Equal(channel.GetModels(), []string{"legacy-model"}) {
				t.Fatal("import overwrote the legacy account sharing the billing project name")
			}
			continue
		}
		credential, err := antigravityauth.ParseCredential([]byte(channel.OAuthCredential))
		if err != nil || credential.QuotaProject != "billing-project" || credential.AuthMode != antigravityauth.AICodeAuthModeBusinessLicensedEnterprise ||
			credential.ProjectID != "" || credential.AccessToken != "expired-cloud-token" {
			t.Fatalf("import did not preserve account billing metadata: %v", err)
		}
		if !channel.UsesAntigravityOAuth() || !slices.Equal(channel.GetURLs(), []string{antigravityauth.BusinessAICodeAPIBaseURL}) ||
			!slices.Equal(channel.GetModels(), []string{"enterprise-model"}) {
			t.Fatalf("unexpected imported URL or models: URLs=%v models=%v", channel.GetURLs(), channel.GetModels())
		}
		grants[credential.RefreshToken] = true
	}
	if !grants["import-business-grant"] || !grants["different-user-on-shared-project"] || oauthCalls.Load() != 3 || catalogCalls.Load() != 3 {
		t.Fatalf("distinct grant count=%d; OAuth requests=%d catalog requests=%d", len(grants), oauthCalls.Load(), catalogCalls.Load())
	}
}

func TestHandleImportOAuthCredentialsDetectsXAIAndExpandsCredentialsMap(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet || request.URL.String() != xaiauth.CLIBaseURL+"/billing" {
			return nil, fmt.Errorf("unexpected request: %s %s", request.Method, request.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"entitlement_status":"active"}`)), Request: request}, nil
	})}
	server := newTestServer(&Server{store: store, client: client})
	expiresAt := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	container := fmt.Sprintf(`{"credentials":{"map-key-secret-b":{"type":"xai","access_token":"access-secret-b","refresh_token":"refresh-secret-b","email":"b@example.com","expired":%q},"map-key-secret-a":{"client_id":%q,"access_token":"access-secret-a","refresh_token":"refresh-secret-a","email":"a@example.com","expired":%q}}}`, expiresAt, xaiauth.ClientID, expiresAt)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("files", "xai.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, container); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("provider", "auto"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("priority_increment", "10"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := importOAuthCredentialsViaJob(t, server, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	result := mustParseAPIResponse[oauthCredentialImportSummary](t, response.Body.Bytes())
	if result.Data.Created != 2 || result.Data.Skipped != 0 || result.Data.Failed != 0 {
		t.Fatalf("import summary = %#v", result.Data)
	}
	for _, secret := range []string{"map-key-secret", "access-secret", "refresh-secret"} {
		if strings.Contains(response.Body.String(), secret) {
			t.Fatalf("response leaked %q: %s", secret, response.Body.String())
		}
	}
	channels, err := store.ListConfigs(context.Background())
	if err != nil || len(channels) != 2 {
		t.Fatalf("channels=%d error=%v", len(channels), err)
	}
	wantPriority := map[string]int{"xAI-a@example.com": 10, "xAI-b@example.com": 20}
	for _, channel := range channels {
		if !channel.UsesXAIOAuth() || channel.Priority != wantPriority[channel.Name] ||
			len(channel.ModelEntries) != len(xaiOAuthDefaultModels) || !channel.SupportsModel("grok-4.7") {
			t.Fatalf("unexpected xAI channel: %#v", channel)
		}
	}
}

func TestHandleImportOAuthCredentialsCarriesCLIProxyAPIProxyURL(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet || request.URL.String() != xaiauth.CLIBaseURL+"/billing" {
			return nil, fmt.Errorf("unexpected request: %s %s", request.Method, request.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"entitlement_status":"active"}`)), Request: request}, nil
	})}
	server := newTestServer(&Server{store: store, client: client})
	expiresAt := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	account := func(email, proxyURL string) string {
		return fmt.Sprintf(`{"type":"xai","access_token":"at-%s","refresh_token":"rt-%s","email":%q,"expired":%q,"proxy_url":%q}`,
			email, email, email, expiresAt, proxyURL)
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("provider", "auto"); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{
		"proxied.json": account("proxied@example.com", " socks5h://user:pass@127.0.0.1:1080 "),
		"direct.json":  account("direct@example.com", "direct"),
		"invalid.json": account("invalid@example.com", "ftp://127.0.0.1:21"),
	} {
		part, err := writer.CreateFormFile("files", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := importOAuthCredentialsViaJob(t, server, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	result := mustParseAPIResponse[oauthCredentialImportSummary](t, response.Body.Bytes())
	if result.Data.Created != 2 || result.Data.Failed != 1 {
		t.Fatalf("import summary = %#v", result.Data)
	}
	for _, item := range result.Data.Results {
		if item.FileName == "invalid.json" && (item.Status != "failed" || !strings.Contains(item.Error, "proxy_url")) {
			t.Fatalf("invalid proxy result = %#v", item)
		}
	}
	channels, err := store.ListConfigs(context.Background())
	if err != nil || len(channels) != 2 {
		t.Fatalf("channels=%d error=%v", len(channels), err)
	}
	wantProxy := map[string]string{
		"xAI-proxied@example.com": "socks5h://user:pass@127.0.0.1:1080",
		"xAI-direct@example.com":  "",
	}
	for _, channel := range channels {
		want, ok := wantProxy[channel.Name]
		if !ok || channel.ProxyURL != want {
			t.Fatalf("channel %q proxy_url=%q, want %q", channel.Name, channel.ProxyURL, want)
		}
		if strings.Contains(channel.OAuthCredential, "proxy_url") {
			t.Fatalf("channel %q kept proxy_url inside the credential: %s", channel.Name, channel.OAuthCredential)
		}
	}
}

func TestXAIOAuthHandlersGenerateLocallyAndExchangeManualCallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	adminA, adminB := "admin-a-bearer", "admin-b-bearer"
	auth := newTestAuthService(t)
	injectAdminToken(auth, adminA, time.Now().Add(time.Hour))
	injectAdminToken(auth, adminB, time.Now().Add(time.Hour))
	var requests atomic.Int32
	client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		requests.Add(1)
		if request.URL.String() != xaiauth.TokenURL {
			return nil, fmt.Errorf("unexpected request during xAI OAuth: %s", request.URL)
		}
		if err := request.ParseForm(); err != nil {
			return nil, err
		}
		if request.Form.Get("grant_type") != "authorization_code" ||
			request.Form.Get("code") != "manual-code" || request.Form.Get("code_verifier") == "" ||
			request.Form.Get("redirect_uri") != xaiauth.RedirectURI {
			return nil, fmt.Errorf("unexpected token form: %s", request.Form.Encode())
		}
		body := `{"access_token":"access","refresh_token":"refresh","expires_in":3600}`
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(body)), Request: request,
		}, nil
	})}
	manager := newXAIOAuthManager(context.Background(), xaiauth.NewService(client),
		func(_ context.Context, _ oauthLoginOptions, credential *xaiauth.Credential) (*xaiauth.Credential, error) {
			return credential, nil
		},
		func(context.Context, oauthLoginOptions, *xaiauth.Credential) (int64, error) { return 99, nil },
	)
	t.Cleanup(manager.close)
	server := newTestServer(&Server{xaiOAuth: manager})
	engine := gin.New()
	engine.POST("/admin/xai/oauth/start", auth.RequireAdminAuth(), server.HandleStartXAIOAuth)
	engine.GET("/admin/xai/oauth/status", auth.RequireAdminAuth(), server.HandleXAIOAuthStatus)
	engine.POST("/admin/xai/oauth/cancel", auth.RequireAdminAuth(), server.HandleCancelXAIOAuth)
	engine.POST("/admin/xai/oauth/callback", auth.RequireAdminAuth(), server.HandleSubmitXAIOAuthCallback)
	do := func(method, target, bearer string, body any) *httptest.ResponseRecorder {
		t.Helper()
		request := newJSONRequest(t, method, target, body)
		request.Header.Set("Authorization", "Bearer "+bearer)
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		return response
	}

	startResponse := do(http.MethodPost, "/admin/xai/oauth/start", adminA, nil)
	if startResponse.Code != http.StatusOK || requests.Load() != 0 {
		t.Fatalf("start status=%d requests=%d body=%s", startResponse.Code, requests.Load(), startResponse.Body.String())
	}
	started := mustParseAPIResponse[xaiOAuthStartResponse](t, startResponse.Body.Bytes()).Data
	parsed, err := url.Parse(started.URL)
	if err != nil || started.State == "" || parsed.Query().Get("state") != started.State ||
		parsed.Query().Get("code_challenge") == "" || parsed.Query().Get("redirect_uri") != xaiauth.RedirectURI {
		t.Fatalf("invalid local authorization response: %#v", started)
	}
	if crossAdmin := do(http.MethodGet, "/admin/xai/oauth/status?state="+url.QueryEscape(started.State), adminB, nil); crossAdmin.Code != http.StatusNotFound {
		t.Fatalf("cross-admin status=%d body=%s", crossAdmin.Code, crossAdmin.Body.String())
	}
	callbackURL := xaiauth.RedirectURI + "?code=manual-code&state=" + url.QueryEscape(started.State)
	if crossAdmin := do(http.MethodPost, "/admin/xai/oauth/callback", adminB, map[string]string{"callback_url": callbackURL}); crossAdmin.Code != http.StatusBadRequest {
		t.Fatalf("cross-admin callback=%d body=%s", crossAdmin.Code, crossAdmin.Body.String())
	}
	callback := do(http.MethodPost, "/admin/xai/oauth/callback", adminA, map[string]string{"callback_url": callbackURL})
	if callback.Code != http.StatusOK {
		t.Fatalf("callback status=%d body=%s", callback.Code, callback.Body.String())
	}
	completed := mustParseAPIResponse[xaiOAuthStatusResponse](t, callback.Body.Bytes()).Data
	if completed.Status != "complete" || completed.ChannelID != 99 || completed.State != started.State || requests.Load() != 1 {
		t.Fatalf("callback result=%#v requests=%d", completed, requests.Load())
	}
	statusResponse := do(http.MethodGet, "/admin/xai/oauth/status?state="+url.QueryEscape(started.State), adminA, nil)
	status := mustParseAPIResponse[xaiOAuthStatusResponse](t, statusResponse.Body.Bytes()).Data
	if statusResponse.Code != http.StatusOK || status.Status != "complete" || status.ChannelID != 99 {
		t.Fatalf("status=%d %#v", statusResponse.Code, status)
	}
}

func TestXAIOAuthAcceptsBareCodeForCurrentAdminSession(t *testing.T) {
	t.Parallel()
	client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		if err := request.ParseForm(); err != nil || request.Form.Get("code") != "bare-code" {
			return nil, fmt.Errorf("unexpected bare-code request: %v %s", err, request.Form.Encode())
		}
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header),
			Body:    io.NopCloser(strings.NewReader(`{"access_token":"access","refresh_token":"refresh","expires_in":3600}`)),
			Request: request,
		}, nil
	})}
	manager := newXAIOAuthManager(context.Background(), xaiauth.NewService(client),
		func(_ context.Context, _ oauthLoginOptions, credential *xaiauth.Credential) (*xaiauth.Credential, error) {
			return credential, nil
		},
		func(context.Context, oauthLoginOptions, *xaiauth.Credential) (int64, error) { return 7, nil },
	)
	t.Cleanup(manager.close)
	started, err := manager.start("admin-session", oauthLoginOptions{})
	if err != nil {
		t.Fatal(err)
	}
	status, err := manager.submitCallback("admin-session", " bare-code ")
	if err != nil || status.State != started.State || status.Status != "complete" || status.ChannelID != 7 {
		t.Fatalf("bare callback = (%#v, %v)", status, err)
	}
}

func TestXAIOAuthCancellationRespectsCommitBoundary(t *testing.T) {
	t.Parallel()
	newService := func() *xaiauth.Service {
		return xaiauth.NewService(&http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header),
				Body:    io.NopCloser(strings.NewReader(`{"access_token":"access","refresh_token":"refresh","expires_in":3600}`)),
				Request: request,
			}, nil
		})})
	}

	t.Run("cancel while completing prevents commit", func(t *testing.T) {
		completeStarted := make(chan struct{})
		var commits atomic.Int32
		manager := newXAIOAuthManager(context.Background(), newService(),
			func(ctx context.Context, _ oauthLoginOptions, _ *xaiauth.Credential) (*xaiauth.Credential, error) {
				close(completeStarted)
				<-ctx.Done()
				return nil, ctx.Err()
			},
			func(context.Context, oauthLoginOptions, *xaiauth.Credential) (int64, error) {
				commits.Add(1)
				return 0, nil
			},
		)
		defer manager.close()
		started, err := manager.start("admin-session", oauthLoginOptions{})
		if err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() {
			_, callbackErr := manager.submitCallback("admin-session", "code=manual-code&state="+url.QueryEscape(started.State))
			result <- callbackErr
		}()
		<-completeStarted
		if err := manager.cancel("admin-session", started.State); err != nil {
			t.Fatalf("cancel() error = %v", err)
		}
		if err := <-result; err == nil {
			t.Fatal("submitCallback() error = nil, want cancellation")
		}
		status, ok := manager.status("admin-session", started.State)
		if !ok || status.Status != "cancelled" || commits.Load() != 0 {
			t.Fatalf("status = (%#v, %v), commits = %d", status, ok, commits.Load())
		}
	})

	t.Run("cancel cannot interrupt commit", func(t *testing.T) {
		commitStarted := make(chan struct{})
		releaseCommit := make(chan struct{})
		now := time.Now()
		manager := newXAIOAuthManager(context.Background(), newService(),
			func(_ context.Context, _ oauthLoginOptions, credential *xaiauth.Credential) (*xaiauth.Credential, error) {
				return credential, nil
			},
			func(context.Context, oauthLoginOptions, *xaiauth.Credential) (int64, error) {
				close(commitStarted)
				<-releaseCommit
				return 42, nil
			},
		)
		defer manager.close()
		manager.now = func() time.Time { return now }
		started, err := manager.start("admin-session", oauthLoginOptions{})
		if err != nil {
			t.Fatal(err)
		}
		type callbackResult struct {
			status xaiOAuthStatusResponse
			err    error
		}
		result := make(chan callbackResult, 1)
		go func() {
			status, callbackErr := manager.submitCallback("admin-session", "code=manual-code&state="+url.QueryEscape(started.State))
			result <- callbackResult{status: status, err: callbackErr}
		}()
		<-commitStarted
		now = now.Add(xaiOAuthSessionTTL + time.Second)
		status, ok := manager.status("admin-session", started.State)
		if !ok || status.Status != "committing" {
			t.Fatalf("expired commit status = (%#v, %v), want committing", status, ok)
		}
		if err := manager.cancel("admin-session", started.State); err == nil || !strings.Contains(err.Error(), "committing") {
			t.Fatalf("cancel() error = %v, want committing rejection", err)
		}
		close(releaseCommit)
		completed := <-result
		if completed.err != nil || completed.status.Status != "complete" || completed.status.ChannelID != 42 {
			t.Fatalf("submitCallback() = (%#v, %v)", completed.status, completed.err)
		}
	})
}

func xaiTestJWT(email, subject string) string {
	payload, _ := json.Marshal(map[string]string{"email": email, "sub": subject})
	return "x." + base64.RawURLEncoding.EncodeToString(payload) + ".y"
}

// importOAuthCredentialsViaJob 走前端使用的 jobs 接口：上传后轮询到结束，
// 再把最终结果折叠成导入汇总响应，供断言复用。上传失败时原样返回该响应。
func importOAuthCredentialsViaJob(t *testing.T, server *Server, request *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	startContext, startResponse := newTestContext(t, request)
	server.HandleStartOAuthCredentialImportJob(startContext)
	if startResponse.Code != http.StatusAccepted {
		return startResponse
	}
	started := mustParseAPIResponse[oauthCredentialImportJobStart](t, startResponse.Body.Bytes()).Data
	deadline := time.Now().Add(10 * time.Second)
	for {
		statusContext, statusResponse := newTestContext(t, httptest.NewRequest(http.MethodGet, "/admin/oauth/credentials/import/jobs/"+started.JobID+"?after=0", nil))
		statusContext.Params = gin.Params{{Key: "id", Value: started.JobID}}
		server.HandleOAuthCredentialImportJob(statusContext)
		if statusResponse.Code != http.StatusOK {
			t.Fatalf("import job status=%d body=%s", statusResponse.Code, statusResponse.Body.String())
		}
		view := mustParseAPIResponse[oauthCredentialImportJobView](t, statusResponse.Body.Bytes()).Data
		if view.Status != oauthCredentialImportJobRunning {
			summaryContext, summaryResponse := newTestContext(t, httptest.NewRequest(http.MethodGet, "/", nil))
			RespondJSON(summaryContext, http.StatusOK, oauthCredentialImportSummary{
				Created: view.Created, Skipped: view.Skipped, Failed: view.Failed, Results: view.Results,
			})
			return summaryResponse
		}
		if time.Now().After(deadline) {
			t.Fatalf("import job did not complete: %#v", view)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func startXAICredentialImportTestJob(
	t *testing.T,
	server *Server,
	method string,
	values []string,
	priorityIncrement int,
) (oauthCredentialImportJobStart, string) {
	t.Helper()
	request := newJSONRequest(t, http.MethodPost, "/admin/xai/credentials/import/stream", map[string]any{
		"method": method, "values": strings.Join(values, "\n"), "priority_increment": priorityIncrement,
	})
	requestContext, response := newTestContext(t, request)
	server.HandleImportXAICredentialsStream(requestContext)
	if response.Code != http.StatusOK {
		t.Fatalf("start xAI import status=%d body=%s", response.Code, response.Body.String())
	}
	var started oauthCredentialImportJobStart
	eventTypes := make([]string, 0, 2*len(values)+2)
	for line := range strings.SplitSeq(response.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event oauthCredentialImportEvent
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
			t.Fatal(err)
		}
		if event.Event == "start" {
			started = oauthCredentialImportJobStart{JobID: event.JobID, Total: event.Total}
		}
		eventTypes = append(eventTypes, event.Event)
	}
	if started.JobID == "" || started.Total != len(values) {
		t.Fatalf("start xAI import=%#v", started)
	}
	// 前端依赖的 SSE 契约：start，逐条 processing/progress，最后 complete。
	wantTypes := []string{"start"}
	for range values {
		wantTypes = append(wantTypes, "processing", "progress")
	}
	wantTypes = append(wantTypes, "complete")
	if !slices.Equal(eventTypes, wantTypes) {
		t.Fatalf("xAI import events=%v, want %v", eventTypes, wantTypes)
	}
	return started, response.Body.String()
}

func waitXAICredentialImportTestJob(
	t *testing.T,
	server *Server,
	jobID string,
) (oauthCredentialImportJobView, string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		request := httptest.NewRequest(http.MethodGet, "/admin/oauth/credentials/import/jobs/"+jobID+"?after=0", nil)
		requestContext, response := newTestContext(t, request)
		requestContext.Params = gin.Params{{Key: "id", Value: jobID}}
		server.HandleOAuthCredentialImportJob(requestContext)
		if response.Code != http.StatusOK {
			t.Fatalf("xAI import job status=%d body=%s", response.Code, response.Body.String())
		}
		view := mustParseAPIResponse[oauthCredentialImportJobView](t, response.Body.Bytes()).Data
		if view.Status == oauthCredentialImportJobSucceeded {
			return view, response.Body.String()
		}
		if view.Status != oauthCredentialImportJobRunning {
			t.Fatalf("xAI import job stopped: %#v", view)
		}
		if time.Now().After(deadline) {
			t.Fatalf("xAI import job did not complete: %#v", view)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

/**
 * @brief 为大批量导入保留已落库的渠道，避免每次判重都从 SQLite 重读整批凭证。
 * @note 仅用于空库开始、单个导入任务按顺序创建渠道的测试。
 */
type xaiImportTestStore struct {
	storage.Store
	created []*model.Config ///< 按创建顺序记录成功写入的渠道。
}

/**
 * @brief 提供此批次已创建的渠道供导入去重。
 * @param ctx 导入上下文。
 * @return 当前导入已写入的渠道。
 * @return 上下文取消或超时错误。
 */
func (s *xaiImportTestStore) ListConfigs(ctx context.Context) ([]*model.Config, error) {
	return s.created, ctx.Err()
}

/**
 * @brief 将新渠道写入 SQLite，成功后纳入后续去重。
 * @param ctx 导入上下文。
 * @param cfg 新渠道。
 * @return 持久化后的渠道。
 * @return 创建失败时返回存储错误。
 */
func (s *xaiImportTestStore) CreateConfig(ctx context.Context, cfg *model.Config) (*model.Config, error) {
	created, err := s.Store.CreateConfig(ctx, cfg)
	if err == nil {
		s.created = append(s.created, created)
	}
	return created, err
}

func TestXAIRefreshTokenImportAcceptsMoreThanHundredWithBoundedConcurrencyAndRedactsSecrets(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := newCodexAuthTestStore(t)
		var active atomic.Int32
		var maximum atomic.Int32
		client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
			switch request.Method {
			case http.MethodPost:
				current := active.Add(1)
				defer active.Add(-1)
				for previous := maximum.Load(); current > previous && !maximum.CompareAndSwap(previous, current); previous = maximum.Load() {
				}
				if err := request.ParseForm(); err != nil {
					return nil, err
				}
				refreshToken := request.Form.Get("refresh_token")
				time.Sleep(25 * time.Millisecond)
				index := strings.TrimPrefix(refreshToken, "refresh-secret-")
				body := fmt.Sprintf(`{"access_token":"access-%s","refresh_token":"rotated-%s","id_token":%q,"expires_in":3600}`, index, index, xaiTestJWT("user-"+index+"@example.com", "subject-"+index))
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
			case http.MethodGet:
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"entitlement_status":"active"}`)), Request: request}, nil
			default:
				return nil, fmt.Errorf("unexpected method: %s", request.Method)
			}
		})}
		server := newTestServer(&Server{store: &xaiImportTestStore{Store: store}, client: client})
		values := make([]string, 101)
		for i := range values {
			values[i] = fmt.Sprintf("refresh-secret-%d", i+1)
		}
		started, startBody := startXAICredentialImportTestJob(t, server, "refresh_token", values, 10)
		view, statusBody := waitXAICredentialImportTestJob(t, server, started.JobID)
		if view.Created != len(values) || view.Processed != len(values) || view.Failed != 0 {
			t.Fatalf("completed refresh import=%#v", view)
		}
		if maximum.Load() < 2 || maximum.Load() > 5 {
			t.Fatalf("maximum refresh concurrency = %d, want 2..5", maximum.Load())
		}
		for _, secret := range values {
			if strings.Contains(startBody, secret) || strings.Contains(statusBody, secret) {
				t.Fatalf("job response leaked refresh token %q", secret)
			}
		}
		channels, err := store.ListConfigs(context.Background())
		if err != nil || len(channels) != len(values) {
			t.Fatalf("created channels=%d error=%v", len(channels), err)
		}
		for _, channel := range channels {
			var index int
			if _, err := fmt.Sscanf(channel.Name, "xAI-user-%d@example.com", &index); err != nil || channel.Priority != index*10 {
				t.Fatalf("channel %q priority=%d", channel.Name, channel.Priority)
			}
		}
	})
}

func TestXAIOAuthInteractivePersistenceUpdatesStableIdentity(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	first := xaiTestCredential("access-first", "refresh-first", time.Now().Add(time.Hour))
	first.IDToken = xaiTestJWT("first@example.com", "stable-subject")
	first.QuotaCostUsage = testQuotaCostUsage(8500)
	if err := first.Normalize(); err != nil {
		t.Fatal(err)
	}
	created, wasCreated, err := createOrUpdateXAIChannel(context.Background(), store, first, "")
	if err != nil || !wasCreated {
		t.Fatalf("first persistence = (%#v, %v, %v)", created, wasCreated, err)
	}

	rotated := xaiTestCredential("access-rotated", "refresh-rotated", time.Now().Add(2*time.Hour))
	rotated.IDToken = xaiTestJWT("renamed@example.com", "stable-subject")
	if err := rotated.Normalize(); err != nil {
		t.Fatal(err)
	}
	updated, wasCreated, err := createOrUpdateXAIChannel(context.Background(), store, rotated, "")
	if err != nil || wasCreated || updated.ID != created.ID {
		t.Fatalf("second persistence = (%#v, %v, %v)", updated, wasCreated, err)
	}
	persisted, err := xaiauth.ParseCredential([]byte(updated.OAuthCredential))
	if err != nil || persisted.AccessToken != "access-rotated" || persisted.RefreshToken != "refresh-rotated" ||
		oauthcost.Find(persisted.QuotaCostUsage, "codex|secondary") == nil ||
		quotaCostMarker(persisted.QuotaCostUsage, "codex|secondary") != 8500 {
		t.Fatalf("persisted credential = %s, error=%v", persisted, err)
	}
}

func TestXAIOAuthConcurrentInteractivePersistenceCreatesOneStableIdentity(t *testing.T) {
	t.Parallel()
	baseStore := newCodexAuthTestStore(t)
	store := &snapshotBarrierStore{Store: baseStore, ready: make(chan struct{}), release: make(chan struct{})}
	credential := xaiTestCredential("access", "refresh", time.Now().Add(time.Hour))
	credential.IDToken = xaiTestJWT("same@example.com", "same-subject")
	if err := credential.Normalize(); err != nil {
		t.Fatal(err)
	}
	type persistenceResult struct {
		channel *model.Config
		err     error
	}
	results := make(chan persistenceResult, 2)
	for range 2 {
		go func() {
			channel, _, err := createOrUpdateXAIChannel(context.Background(), store, credential, "")
			results <- persistenceResult{channel: channel, err: err}
		}()
	}
	select {
	case <-store.ready:
	case <-time.After(time.Second):
		t.Fatal("concurrent persistence did not reach shared snapshot")
	}
	close(store.release)
	for range 2 {
		result := <-results
		if result.err != nil || result.channel == nil {
			t.Fatalf("persistence result = %#v", result)
		}
	}
	configs, err := baseStore.ListConfigs(context.Background())
	if err != nil || len(configs) != 1 {
		t.Fatalf("stable identity channels=%d error=%v", len(configs), err)
	}
}

func TestCodexPersonalAccessTokenConcurrentPersistenceCreatesOneStableIdentity(t *testing.T) {
	t.Parallel()
	baseStore := newCodexAuthTestStore(t)
	store := &snapshotBarrierStore{Store: baseStore, ready: make(chan struct{}), release: make(chan struct{})}
	credential := &codexauth.Credential{
		Type:          codexauth.ChannelType,
		AuthMode:      codexauth.AuthModePersonalAccessToken,
		AccessToken:   "at-concurrent-pat",
		ChatGPTUserID: "concurrent-pat-user",
		AccountID:     "concurrent-pat-account",
		Email:         "concurrent-pat@example.com",
		PlanType:      "plus",
	}
	type persistenceResult struct {
		channel *model.Config
		created bool
		err     error
	}
	results := make(chan persistenceResult, 2)
	for range 2 {
		candidate := cloneCodexCredential(credential)
		go func() {
			channel, created, err := createOrUpdateCodexChannel(context.Background(), store, candidate, "")
			results <- persistenceResult{channel: channel, created: created, err: err}
		}()
	}
	select {
	case <-store.ready:
	case <-time.After(time.Second):
		t.Fatal("concurrent PAT persistence did not reach shared snapshot")
	}
	close(store.release)
	createdCount := 0
	var channelID int64
	for range 2 {
		result := <-results
		if result.err != nil || result.channel == nil {
			t.Fatalf("PAT persistence result = %#v", result)
		}
		if result.created {
			createdCount++
		}
		if channelID == 0 {
			channelID = result.channel.ID
		} else if result.channel.ID != channelID {
			t.Fatalf("concurrent PAT persistence returned channel IDs %d and %d", channelID, result.channel.ID)
		}
	}
	configs, err := baseStore.ListConfigs(context.Background())
	if err != nil || len(configs) != 1 || createdCount != 1 {
		t.Fatalf("concurrent PAT channels=%d created=%d error=%v", len(configs), createdCount, err)
	}
}

func TestXAIFilePersistenceIsCreateOnlyAndCaseInsensitive(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	first := xaiTestCredential("access-first", "refresh-first", time.Now().Add(time.Hour))
	first.Email = "User@Example.com"
	if err := first.Normalize(); err != nil {
		t.Fatal(err)
	}
	name, created, err := createImportedXAIChannel(context.Background(), store, first, 10, "")
	if err != nil || !created || name != "xAI-User@Example.com" {
		t.Fatalf("first import = (%q, %v, %v)", name, created, err)
	}
	second := xaiTestCredential("access-second", "refresh-second", time.Now().Add(time.Hour))
	second.Email = "user@example.com"
	if err := second.Normalize(); err != nil {
		t.Fatal(err)
	}
	name, created, err = createImportedXAIChannel(context.Background(), store, second, 20, "")
	if err != nil || created || name != "xAI-User@Example.com" {
		t.Fatalf("duplicate import = (%q, %v, %v)", name, created, err)
	}
	configs, err := store.ListConfigs(context.Background())
	if err != nil || len(configs) != 1 || strings.Contains(configs[0].OAuthCredential, "access-second") {
		t.Fatalf("create-only configs=%#v error=%v", configs, err)
	}
}

func TestXAIRefreshTokenImportJobSurvivesStartRequestCancellation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	started := make(chan struct{})
	var startedOnce sync.Once
	release := make(chan struct{})
	client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		switch request.Method {
		case http.MethodPost:
			startedOnce.Do(func() { close(started) })
			select {
			case <-release:
			case <-request.Context().Done():
				return nil, request.Context().Err()
			}
			if err := request.ParseForm(); err != nil {
				return nil, err
			}
			index := strings.TrimPrefix(request.Form.Get("refresh_token"), "refresh-secret-")
			body := fmt.Sprintf(
				`{"access_token":"access-%s","refresh_token":"rotated-%s","id_token":%q,"expires_in":3600}`,
				index, index, xaiTestJWT("survivor-"+index+"@example.com", "subject-"+index),
			)
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
		case http.MethodGet:
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"entitlement_status":"active"}`)), Request: request}, nil
		default:
			return nil, fmt.Errorf("unexpected method: %s", request.Method)
		}
	})}
	server := newTestServer(&Server{store: store, client: client})
	values := []string{"refresh-secret-1", "refresh-secret-2", "refresh-secret-3"}
	requestCtx, cancel := context.WithCancel(context.Background())
	request := newJSONRequest(t, http.MethodPost, "/admin/xai/credentials/import/stream", map[string]any{
		"method": "refresh_token", "values": strings.Join(values, "\n"),
	}).WithContext(requestCtx)
	requestContext, response := newTestContext(t, request)
	handlerDone := make(chan struct{})
	go func() {
		server.HandleImportXAICredentialsStream(requestContext)
		close(handlerDone)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("refresh import did not start")
	}
	cancel()
	select {
	case <-handlerDone:
	case <-time.After(time.Second):
		t.Fatal("SSE observer did not stop after request cancellation")
	}
	var startEvent oauthCredentialImportEvent
	for line := range strings.SplitSeq(response.Body.String(), "\n") {
		if after, ok := strings.CutPrefix(line, "data: "); ok {
			if err := json.Unmarshal([]byte(after), &startEvent); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if startEvent.JobID == "" || startEvent.Total != len(values) {
		t.Fatalf("SSE start event=%#v body=%s", startEvent, response.Body.String())
	}
	close(release)
	view, statusBody := waitXAICredentialImportTestJob(t, server, startEvent.JobID)
	if view.Created != len(values) || view.Processed != len(values) || view.Failed != 0 {
		t.Fatalf("completed import after request cancellation=%#v", view)
	}
	configs, err := store.ListConfigs(context.Background())
	if err != nil || len(configs) != len(values) || strings.Contains(response.Body.String()+statusBody, "refresh-secret") {
		t.Fatalf("SSE cancellation stopped or leaked import: configs=%d error=%v stream=%s status=%s", len(configs), err, response.Body.String(), statusBody)
	}
}

func TestXAISSOImportAcceptsMoreThanTenItems(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	var upstreamCalls atomic.Int32
	server := newTestServer(&Server{store: store, client: &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{}`)),
			Request:    request,
		}, nil
	})}})
	values := make([]string, 11)
	for i := range values {
		values[i] = fmt.Sprintf("sso-secret-%d", i)
	}
	started, _ := startXAICredentialImportTestJob(t, server, "sso", values, 0)
	view, _ := waitXAICredentialImportTestJob(t, server, started.JobID)
	if view.Failed != len(values) || upstreamCalls.Load() != int32(len(values)) {
		t.Fatalf("completed import=%#v upstream=%d", view, upstreamCalls.Load())
	}
}

func TestXAISSOImportReportsErrorsWithBoundedConcurrencyAndRedactsSecrets(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	var active atomic.Int32
	var maximum atomic.Int32
	client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() != xaiauth.SSOAccountsURL {
			return nil, fmt.Errorf("unexpected SSO URL: %s", request.URL)
		}
		current := active.Add(1)
		defer active.Add(-1)
		for previous := maximum.Load(); current > previous && !maximum.CompareAndSwap(previous, current); previous = maximum.Load() {
		}
		time.Sleep(25 * time.Millisecond)
		return &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: request}, nil
	})}
	server := newTestServer(&Server{store: store, client: client})
	values := []string{"sso-secret-1", "sso-secret-2", "sso-secret-3", "sso-secret-4"}
	started, startBody := startXAICredentialImportTestJob(t, server, "sso", values, 0)
	view, statusBody := waitXAICredentialImportTestJob(t, server, started.JobID)
	if view.Failed != len(values) || maximum.Load() < 2 || maximum.Load() > 3 {
		t.Fatalf("completed import=%#v maximum concurrency=%d", view, maximum.Load())
	}
	if !strings.Contains(statusBody, xaiauth.ErrSSOUnauthorized.Error()) {
		t.Fatalf("job response omitted SSO failure detail: %s", statusBody)
	}
	for _, secret := range values {
		if strings.Contains(startBody, secret) || strings.Contains(statusBody, secret) {
			t.Fatalf("job response leaked SSO cookie %q", secret)
		}
	}
	configs, err := store.ListConfigs(context.Background())
	if err != nil || len(configs) != 0 {
		t.Fatalf("failed SSO import persisted channels=%d error=%v", len(configs), err)
	}
}

func TestCodexOAuthCreatesDatabaseChannel(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	idToken := codexTestIDToken(t, "user@example.com", "account-1")
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm() error = %v", err)
		}
		if r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("code") != "code-1" || r.Form.Get("code_verifier") == "" {
			t.Errorf("token form = %v", r.Form)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"at-1","refresh_token":"rt-1","id_token":%q,"expires_in":3600}`, idToken)
	}))
	defer tokenServer.Close()

	service := codexauth.NewService(tokenServer.Client())
	service.AuthorizationURL = "https://auth.example.test/authorize"
	service.TokenURL = tokenServer.URL
	manager := newCodexOAuthManager(service, store, nil)
	manager.listenAddr = "127.0.0.1:0"
	manager.timeout = 2 * time.Second
	defer manager.close()

	authURL, state, err := manager.start(oauthLoginOptions{})
	if err != nil {
		t.Fatalf("start() error = %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse auth URL: %v", err)
	}
	redirectURI := parsed.Query().Get("redirect_uri")
	if parsed.Query().Get("state") != state || redirectURI == "" {
		t.Fatalf("auth URL query = %v", parsed.Query())
	}
	callbackURL := redirectURI + "?code=code-1&state=" + url.QueryEscape(state)
	response, err := http.Get(callbackURL) //nolint:gosec // local test callback listener
	if err != nil {
		t.Fatalf("OAuth callback error = %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("callback status = %d", response.StatusCode)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		status, ok := manager.status(state)
		if ok && status.Status == "complete" {
			break
		}
		if ok && status.Status == "error" {
			t.Fatalf("OAuth status error = %s", status.Error)
		}
		if time.Now().After(deadline) {
			t.Fatal("OAuth channel creation timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}

	channels, err := store.ListConfigs(context.Background())
	if err != nil || len(channels) != 1 {
		t.Fatalf("ListConfigs() = (%d, %v), want one channel", len(channels), err)
	}
	channel := channels[0]
	if channel.Name != "Codex-user@example.com" || !channel.UsesCodexOAuth() || !channel.Websockets || channel.KeyCount != 0 ||
		!channel.SupportsModel("gpt-6-luna") || !channel.SupportsModel("gpt-image-1.5") || !channel.SupportsModel("gpt-image-2") {
		t.Fatalf("created channel = %#v", channel)
	}
	if len(channel.URLs) != 1 || channel.URLs[0].URL != codexUpstreamURL || !channel.URLs[0].Exact || strings.Contains(channel.OAuthCredential, "code-1") {
		t.Fatalf("created channel URL/credential = %#v", channel)
	}
}

func antigravityCatalogModels() []string {
	return cliproxyregistry.CatalogModelIDs(antigravityauth.ChannelType)
}

/**
 * @brief 验证 Antigravity 授权新建渠道时使用精简后的上游模型列表。
 * @param t 测试上下文。
 */
func TestAntigravityOAuthCreatesDatabaseChannel(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	oauthServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err != nil {
				t.Fatalf("ParseForm: %v", err)
			}
			if r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("code") != "gravity-code" || r.Form.Get("code_verifier") != "" {
				t.Errorf("token form = %v", r.Form)
			}
			_, _ = io.WriteString(w, `{"access_token":"gravity-at","refresh_token":"gravity-rt","expires_in":3600}`)
		case "/userinfo":
			_, _ = io.WriteString(w, `{"email":"gravity@example.com"}`)
		case "/v1internal:loadCodeAssist":
			_, _ = io.WriteString(w, `{"cloudaicompanionProject":"gravity-project","paidTier":{"id":"g1-pro-tier","name":"Google AI Pro"}}`)
		case "/v1internal:fetchAvailableModels":
			_, _ = io.WriteString(w, `{"models":{"claude-opus-5-5-low":{},"claude-opus-5-5-high":{},"gemini-3-flash":{},"gemini-3.8-flash-medium":{},"chat_20706":{}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer oauthServer.Close()

	service := antigravityauth.NewService(oauthServer.Client())
	service.AuthorizationURL = "https://accounts.example.test/authorize"
	service.TokenURL = oauthServer.URL + "/token"
	service.UserInfoURL = oauthServer.URL + "/userinfo"
	service.DailyAPIBaseURL = oauthServer.URL
	manager := newAntigravityOAuthManager(service, store, nil)
	manager.listenAddr = "127.0.0.1:0"
	manager.timeout = 2 * time.Second
	defer manager.close()

	authURL, state, err := manager.start(oauthLoginOptions{})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	redirectURI := parsed.Query().Get("redirect_uri")
	if parsed.Query().Get("state") != state || !strings.HasSuffix(redirectURI, "/oauth-callback") || parsed.Query().Get("code_challenge") != "" {
		t.Fatalf("Antigravity auth URL query = %v", parsed.Query())
	}
	response, err := http.Get(redirectURI + "?code=gravity-code&state=" + url.QueryEscape(state)) //nolint:gosec // local callback listener
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("callback status = %d", response.StatusCode)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		status, ok := manager.status(state)
		if ok && status.Status == "complete" {
			break
		}
		if ok && status.Status == "error" {
			t.Fatalf("OAuth status error = %s", status.Error)
		}
		if time.Now().After(deadline) {
			t.Fatal("Antigravity OAuth channel creation timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}

	channels, err := store.ListConfigs(context.Background())
	if err != nil || len(channels) != 1 {
		t.Fatalf("ListConfigs = (%d, %v)", len(channels), err)
	}
	channel := channels[0]
	if channel.Name != "Antigravity-gravity@example.com" || !channel.UsesAntigravityOAuth() || channel.KeyCount != 0 ||
		channel.Websockets || channel.GetProtocolTransformMode() != model.ProtocolTransformModeLocal ||
		channel.MaxConcurrency != antigravityOAuthMaxConcurrency {
		t.Fatalf("created Antigravity channel = %#v", channel)
	}
	wantModels := []model.ModelEntry{
		{Model: "claude-opus-5-5-high"},
		{Model: "gemini-3-flash"}, {Model: "gemini-3.8-flash-medium"},
	}
	wantURLs := []string{antigravityDailyBaseURL}
	if len(channel.URLs) != len(wantURLs) || !reflect.DeepEqual(channel.ModelEntries, wantModels) ||
		!strings.Contains(channel.OAuthCredential, `"project_id":"gravity-project"`) ||
		!strings.Contains(channel.OAuthCredential, `"paid_tier":{"id":"g1-pro-tier","name":"Google AI Pro"}`) {
		t.Fatalf("created Antigravity channel contract = %#v", channel)
	}
	for i, wantURL := range wantURLs {
		if channel.URLs[i].URL != wantURL || !channel.URLs[i].SupportsProtocol(util.ProtocolGemini) {
			t.Fatalf("Antigravity URL[%d] = %#v, want Gemini %s", i, channel.URLs[i], wantURL)
		}
	}
}

func TestCreateAntigravityChannelUpdatesExistingConcurrency(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	existingCredential := &antigravityauth.Credential{
		Type: antigravityauth.ChannelType, AccessToken: "old-at", RefreshToken: "old-rt",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Email: "existing@example.com", ProjectID: "old-project",
		QuotaCostUsage: testQuotaCostUsage(9500),
	}
	existingPayload, err := existingCredential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	existingConfig := newAntigravityOAuthChannel("Antigravity-existing@example.com", existingPayload, antigravityCatalogModels())
	existingConfig.MaxConcurrency = 0
	variants := []model.ModelEntry{
		{Model: "auto", RedirectModel: "claude-sonnet-4-6", Disabled: true, Pricing: channelPrice(1, 2)},
		{Model: "auto", RedirectModel: "claude-opus-4-6", Pricing: channelPrice(3, 4)},
	}
	existingConfig.ModelEntries = append(existingConfig.ModelEntries, variants...)
	existing, err := store.CreateConfig(context.Background(), existingConfig)
	if err != nil {
		t.Fatal(err)
	}

	updatedCredential := &antigravityauth.Credential{
		Type: antigravityauth.ChannelType, AccessToken: "new-at", RefreshToken: "new-rt",
		Expired: time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339), Email: "existing@example.com", ProjectID: "new-project",
	}
	updated, err := createAntigravityChannel(context.Background(), store, updatedCredential, antigravityCatalogModels(), "")
	if err != nil {
		t.Fatal(err)
	}
	if updated.ID != existing.ID || updated.MaxConcurrency != antigravityOAuthMaxConcurrency {
		t.Fatalf("updated Antigravity channel = %#v", updated)
	}
	persisted, err := store.GetConfig(context.Background(), existing.ID)
	if err != nil {
		t.Fatal(err)
	}
	persistedCredential, parseErr := antigravityauth.ParseCredential([]byte(persisted.OAuthCredential))
	if persisted.MaxConcurrency != antigravityOAuthMaxConcurrency || parseErr != nil ||
		persistedCredential.AccessToken != "new-at" || persistedCredential.QuotaCostUsage == nil ||
		oauthcost.Find(persistedCredential.QuotaCostUsage, "codex|secondary") == nil ||
		quotaCostMarker(persistedCredential.QuotaCostUsage, "codex|secondary") != 9500 {
		t.Fatalf("persisted Antigravity channel = %#v", persisted)
	}
	var preserved []model.ModelEntry
	for _, entry := range persisted.ModelEntries {
		if entry.Model == "auto" {
			preserved = append(preserved, entry)
		}
	}
	if !reflect.DeepEqual(preserved, variants) {
		t.Fatalf("reauthorization changed Antigravity model variants: got=%+v want=%+v", preserved, variants)
	}
}

func TestCreateAntigravityChannelPreservesModelEditAtCommit(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	ctx := context.Background()
	oldCredential := &antigravityauth.Credential{
		Type: antigravityauth.ChannelType, AccessToken: "old-at", RefreshToken: "old-rt",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Email: "existing@example.com", ProjectID: "old-project",
	}
	oldPayload, err := oldCredential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	initial := newAntigravityOAuthChannel("original", oldPayload, antigravityCatalogModels())
	initial.ModelEntries = append(initial.ModelEntries, model.ModelEntry{Model: "auto", RedirectModel: "target-a"})
	created, err := store.CreateConfig(ctx, initial)
	if err != nil {
		t.Fatal(err)
	}
	interleaved := &modelStateEditStore{Store: store}
	interleaved.edit = func(ctx context.Context) error {
		current, err := store.GetConfig(ctx, created.ID)
		if err != nil {
			return err
		}
		current.Name = "admin-edited"
		current.ModelEntries = append(current.ModelEntries, model.ModelEntry{
			Model: "auto", RedirectModel: "target-b", Disabled: true, Pricing: channelPrice(3, 4),
		})
		current.ScheduledCheckModel = "auto"
		_, err = store.UpdateConfig(ctx, created.ID, current)
		return err
	}
	newCredential := &antigravityauth.Credential{
		Type: antigravityauth.ChannelType, AccessToken: "new-at", RefreshToken: "new-rt",
		Expired: time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339), Email: "existing@example.com", ProjectID: "new-project",
	}
	updated, err := createAntigravityChannel(ctx, interleaved, newCredential, antigravityCatalogModels(), "")
	if err != nil {
		t.Fatal(err)
	}
	var variants []model.ModelEntry
	for _, entry := range updated.ModelEntries {
		if entry.Model == "auto" {
			variants = append(variants, entry)
		}
	}
	if updated.Name != "admin-edited" || updated.MaxConcurrency != antigravityOAuthMaxConcurrency ||
		updated.ScheduledCheckModel != "auto" || !reflect.DeepEqual(variants, []model.ModelEntry{
		{Model: "auto", RedirectModel: "target-a"},
		{Model: "auto", RedirectModel: "target-b", Disabled: true, Pricing: channelPrice(3, 4)},
	}) {
		t.Fatalf("reauthorization lost concurrent edit: %+v", updated)
	}
}

func TestCreateAntigravityChannelPreservesQuotaCostUpdateAtModelCommit(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	ctx := context.Background()
	oldCredential := &antigravityauth.Credential{
		Type: antigravityauth.ChannelType, AccessToken: "old-at", RefreshToken: "old-rt",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Email: "existing@example.com", ProjectID: "project",
	}
	oldPayload, err := oldCredential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	created, err := store.CreateConfig(ctx, newAntigravityOAuthChannel("original", oldPayload, antigravityCatalogModels()))
	if err != nil {
		t.Fatal(err)
	}
	interleaved := &modelStateEditStore{Store: store}
	interleaved.edit = func(ctx context.Context) error {
		current, err := store.GetConfig(ctx, created.ID)
		if err != nil {
			return err
		}
		credential, err := antigravityauth.ParseCredential([]byte(current.OAuthCredential))
		if err != nil {
			return err
		}
		credential.QuotaCostUsage = testQuotaCostUsage(4250)
		updatedJSON, err := credential.JSON()
		if err != nil {
			return err
		}
		updated, err := store.CompareAndSwapOAuthCredential(ctx, created.ID, model.AuthTypeAntigravityOAuth, current.OAuthCredential, updatedJSON)
		if err != nil {
			return err
		}
		if !updated {
			return errors.New("concurrent quota cost update lost credential race")
		}
		return nil
	}
	newCredential := &antigravityauth.Credential{
		Type: antigravityauth.ChannelType, AccessToken: "new-at", RefreshToken: "new-rt",
		Expired: time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339), Email: "existing@example.com", ProjectID: "project",
	}
	updated, err := createAntigravityChannel(ctx, interleaved, newCredential, antigravityCatalogModels(), "")
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := antigravityauth.ParseCredential([]byte(updated.OAuthCredential))
	if err != nil || persisted.AccessToken != "new-at" || persisted.RefreshToken != "new-rt" ||
		oauthcost.Find(persisted.QuotaCostUsage, "codex|secondary") == nil ||
		quotaCostMarker(persisted.QuotaCostUsage, "codex|secondary") != 4250 {
		t.Fatalf("reauthorization lost concurrent quota cost update: (%+v, %v)", persisted, err)
	}
}

func TestOAuthReauthorizationRetriesConcurrentQuotaCostUpdate(t *testing.T) {
	t.Parallel()
	t.Run("Anthropic", func(t *testing.T) {
		baseStore := newCodexAuthTestStore(t)
		expired := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
		current := &anthropicauth.Credential{
			Type: anthropicauth.ChannelType, AccessToken: "old-at", RefreshToken: "old-rt",
			Expired: expired, AccountUUID: "account", EmailAddress: "same@example.com",
		}
		payload, err := current.JSON()
		if err != nil {
			t.Fatal(err)
		}
		cfg := newAnthropicOAuthChannel("Anthropic same", payload)
		cfg.ModelEntries = []model.ModelEntry{{Model: "custom-model", RedirectModel: "claude-fable-5-2"}}
		channel, err := baseStore.CreateConfig(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		winner := *current
		winner.QuotaCostUsage = testQuotaCostUsage(1250)
		winnerJSON, err := winner.JSON()
		if err != nil {
			t.Fatal(err)
		}
		store := &concurrentOAuthWinnerStore{Store: baseStore, authType: model.AuthTypeAnthropicOAuth, winnerJSON: winnerJSON}
		incoming := *current
		incoming.AccessToken, incoming.RefreshToken = "new-at", "new-rt"
		updated, created, err := createOrUpdateAnthropicChannel(context.Background(), store, nil, anthropicauth.DefaultUpstreamURL, &incoming, "")
		if err != nil || created || updated.ID != channel.ID {
			t.Fatalf("reauthorization = (%#v, %t, %v)", updated, created, err)
		}
		if !reflect.DeepEqual(updated.ModelEntries, cfg.ModelEntries) {
			t.Fatalf("reauthorization replaced models: %+v", updated.ModelEntries)
		}
		persisted, err := anthropicauth.ParseCredential([]byte(updated.OAuthCredential))
		if err != nil || persisted.AccessToken != "new-at" || persisted.RefreshToken != "new-rt" ||
			oauthcost.Find(persisted.QuotaCostUsage, "codex|secondary") == nil ||
			quotaCostMarker(persisted.QuotaCostUsage, "codex|secondary") != 1250 {
			t.Fatalf("persisted Anthropic credential = (%#v, %v)", persisted, err)
		}
	})

	t.Run("Antigravity", func(t *testing.T) {
		baseStore := newCodexAuthTestStore(t)
		expired := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
		current := &antigravityauth.Credential{
			Type: antigravityauth.ChannelType, AccessToken: "old-at", RefreshToken: "old-rt",
			Expired: expired, Email: "same@example.com", ProjectID: "project",
		}
		payload, err := current.JSON()
		if err != nil {
			t.Fatal(err)
		}
		channel, err := baseStore.CreateConfig(context.Background(), newAntigravityOAuthChannel("Antigravity same", payload, antigravityCatalogModels()))
		if err != nil {
			t.Fatal(err)
		}
		winner := *current
		winner.QuotaCostUsage = testQuotaCostUsage(2250)
		winnerJSON, err := winner.JSON()
		if err != nil {
			t.Fatal(err)
		}
		store := &concurrentOAuthWinnerStore{Store: baseStore, authType: model.AuthTypeAntigravityOAuth, winnerJSON: winnerJSON}
		incoming := *current
		incoming.AccessToken, incoming.RefreshToken = "new-at", "new-rt"
		updated, err := createAntigravityChannel(context.Background(), store, &incoming, antigravityCatalogModels(), "")
		if err != nil || updated.ID != channel.ID {
			t.Fatalf("reauthorization = (%#v, %v)", updated, err)
		}
		persisted, err := antigravityauth.ParseCredential([]byte(updated.OAuthCredential))
		if err != nil || persisted.AccessToken != "new-at" || persisted.RefreshToken != "new-rt" ||
			oauthcost.Find(persisted.QuotaCostUsage, "codex|secondary") == nil ||
			quotaCostMarker(persisted.QuotaCostUsage, "codex|secondary") != 2250 {
			t.Fatalf("persisted Antigravity credential = (%#v, %v)", persisted, err)
		}
	})

	t.Run("xAI", func(t *testing.T) {
		baseStore := newCodexAuthTestStore(t)
		current := xaiTestCredential("old-at", "old-rt", time.Now().Add(time.Hour))
		current.IDToken = xaiTestJWT("same@example.com", "stable-subject")
		if err := current.Normalize(); err != nil {
			t.Fatal(err)
		}
		payload, err := current.JSON()
		if err != nil {
			t.Fatal(err)
		}
		channel, err := baseStore.CreateConfig(context.Background(), newXAIOAuthChannel("xAI same", payload))
		if err != nil {
			t.Fatal(err)
		}
		winner := *current
		winner.QuotaCostUsage = testQuotaCostUsage(3250)
		winnerJSON, err := winner.JSON()
		if err != nil {
			t.Fatal(err)
		}
		store := &concurrentOAuthWinnerStore{Store: baseStore, authType: model.AuthTypeXAIOAuth, winnerJSON: winnerJSON}
		incoming := xaiTestCredential("new-at", "new-rt", time.Now().Add(2*time.Hour))
		incoming.IDToken = xaiTestJWT("renamed@example.com", "stable-subject")
		if err := incoming.Normalize(); err != nil {
			t.Fatal(err)
		}
		updated, created, err := createOrUpdateXAIChannel(context.Background(), store, incoming, "")
		if err != nil || created || updated.ID != channel.ID {
			t.Fatalf("reauthorization = (%#v, %t, %v)", updated, created, err)
		}
		persisted, err := xaiauth.ParseCredential([]byte(updated.OAuthCredential))
		if err != nil || persisted.AccessToken != "new-at" || persisted.RefreshToken != "new-rt" ||
			oauthcost.Find(persisted.QuotaCostUsage, "codex|secondary") == nil ||
			quotaCostMarker(persisted.QuotaCostUsage, "codex|secondary") != 3250 {
			t.Fatalf("persisted xAI credential = (%#v, %v)", persisted, err)
		}
	})
}

// A rejected credential disables or cools down its channel. Logging in again as
// the same account must return it to rotation and keep upstream model cooldowns.
func TestOAuthReauthorizationReactivatesChannel(t *testing.T) {
	t.Parallel()
	expired := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	cases := []struct {
		name  string
		login func(context.Context, storage.Store, string) (*model.Config, error)
	}{
		{name: "Anthropic", login: func(ctx context.Context, store storage.Store, token string) (*model.Config, error) {
			channel, _, err := createOrUpdateAnthropicChannel(ctx, store, anthropicCatalogTestClient(t), anthropicauth.DefaultUpstreamURL, &anthropicauth.Credential{
				Type: anthropicauth.ChannelType, AccessToken: token, RefreshToken: "rt",
				Expired: expired, AccountUUID: "account", EmailAddress: "same@example.com",
			}, "")
			return channel, err
		}},
		{name: "Antigravity", login: func(ctx context.Context, store storage.Store, token string) (*model.Config, error) {
			return createAntigravityChannel(ctx, store, &antigravityauth.Credential{
				Type: antigravityauth.ChannelType, AccessToken: token, RefreshToken: "rt",
				Expired: expired, Email: "same@example.com", ProjectID: "project",
			}, antigravityCatalogModels(), "")
		}},
		{name: "xAI", login: func(ctx context.Context, store storage.Store, token string) (*model.Config, error) {
			credential := xaiTestCredential(token, "rt", time.Now().Add(time.Hour))
			credential.IDToken = xaiTestJWT("same@example.com", "stable-subject")
			if err := credential.Normalize(); err != nil {
				return nil, err
			}
			channel, _, err := createOrUpdateXAIChannel(ctx, store, credential, "")
			return channel, err
		}},
		{name: "Z.ai", login: func(ctx context.Context, store storage.Store, token string) (*model.Config, error) {
			channel, _, err := createOrUpdateZAIChannel(ctx, store, &zaiauth.Credential{
				APIKey: token + ".secret", AccessToken: "access", Email: "same@example.com", UserID: "user",
			}, nil, "", nil)
			return channel, err
		}},
		{name: "Cursor", login: func(ctx context.Context, store storage.Store, token string) (*model.Config, error) {
			channel, _, err := createOrUpdateCursorChannel(ctx, store, &cursorauth.Credential{
				AccessToken: token, RefreshToken: "rt", Email: "same@example.com", UserID: "user",
			}, nil, "")
			return channel, err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			store := newCodexAuthTestStore(t)
			channel, err := tc.login(ctx, store, "old-at")
			if err != nil {
				t.Fatalf("initial login: %v", err)
			}
			if err := store.SetChannelCooldown(ctx, channel.ID, time.Now().Add(24*time.Hour)); err != nil {
				t.Fatal(err)
			}
			if _, err := store.UpdateChannelEnabled(ctx, channel.ID, false); err != nil {
				t.Fatal(err)
			}
			const preservedModel = "preserved-cooldown-model"
			if err := store.SetModelCooldown(ctx, channel.ID, preservedModel, time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}

			reauthorized, err := tc.login(ctx, store, "new-at")
			if err != nil || reauthorized.ID != channel.ID {
				t.Fatalf("reauthorization = (%#v, %v), want channel %d", reauthorized, err, channel.ID)
			}
			persisted, err := store.GetConfig(ctx, channel.ID)
			if err != nil || !persisted.Enabled || persisted.CooldownUntil != 0 {
				t.Fatalf("reauthorization did not reactivate channel: channel=%+v err=%v", persisted, err)
			}
			modelCooldowns, err := store.GetAllModelCooldowns(ctx)
			if err != nil || modelCooldowns[channel.ID][preservedModel].IsZero() {
				t.Fatalf("reauthorization cleared model cooldown: cooldowns=%+v err=%v", modelCooldowns, err)
			}
		})
	}
}

func testQuotaCostUsage(markerSeconds int64) *oauthcost.Usage {
	now := time.Now().UTC()
	startedAt := now.Add(-24 * time.Hour).Unix()
	return &oauthcost.Usage{Windows: []*oauthcost.Window{{
		Key: "codex|secondary", WindowSeconds: 7 * 24 * 60 * 60,
		StartedAt: startedAt, ResetAt: now.Add(6 * 24 * time.Hour).Unix(),
		CountFromAt: startedAt + markerSeconds,
	}}}
}

func quotaCostMarker(usage *oauthcost.Usage, key string) int64 {
	w := oauthcost.Find(usage, key)
	if w == nil || w.CountFromAt == 0 {
		return -1
	}
	return w.CountFromAt - w.StartedAt
}

func seedQuotaLedger(t testing.TB, store storage.Store, channelID int64, at time.Time, modelName string, costMicroUSD int64) {
	t.Helper()
	if err := store.AddLog(context.Background(), &model.LogEntry{
		Time: model.JSONTime{Time: at}, ChannelID: channelID, Model: modelName,
		StatusCode: http.StatusOK, Cost: float64(costMicroUSD) / 1e6,
	}); err != nil {
		t.Fatal(err)
	}
}

func quotaCostViewAt(t testing.TB, store storage.Store, channelID int64, at time.Time) *oauthcost.CostView {
	t.Helper()
	ctx := context.Background()
	cfg, err := store.GetConfig(ctx, channelID)
	if err != nil {
		t.Fatal(err)
	}
	state, err := parseOAuthUsageCredentialState(cfg)
	if err != nil {
		t.Fatal(err)
	}
	usage := oauthcost.EffectiveUsage(state.quotaCostUsage, state.oauthUsage)
	views, err := store.OAuthQuotaCostViews(ctx, map[int64]*oauthcost.Usage{channelID: usage}, at)
	if err != nil {
		t.Fatal(err)
	}
	return views[channelID]
}

func TestAntigravityChannelEditorExposesCredentialOnlyInEditor(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	credential := &antigravityauth.Credential{
		Type: antigravityauth.ChannelType, AccessToken: "gravity-editor-at", RefreshToken: "gravity-editor-rt",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Email: "editor@example.com", ProjectID: "editor-project",
		PaidTier: &antigravityauth.PaidTier{ID: "free-tier", Name: "Antigravity Starter Quota"},
	}
	payload, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	channel, err := store.CreateConfig(context.Background(), newAntigravityOAuthChannel("Antigravity editor", payload, antigravityCatalogModels()))
	if err != nil {
		t.Fatal(err)
	}

	requestContext, response := newTestContext(t, newRequest(http.MethodGet, fmt.Sprintf("/admin/channels/%d/editor", channel.ID), nil))
	requestContext.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", channel.ID)}}
	server.HandleChannelEditor(requestContext)
	if response.Code != http.StatusOK {
		t.Fatalf("editor status=%d body=%s", response.Code, response.Body.String())
	}
	editor := mustParseAPIResponse[struct {
		Keys            []*model.APIKey `json:"keys"`
		OAuthCredential json.RawMessage `json:"oauth_credential"`
	}](t, response.Body.Bytes())
	if len(editor.Data.Keys) != 1 || editor.Data.Keys[0].APIKey != util.MaskAPIKey("gravity-editor-at") || editor.Data.Keys[0].CostMultiplier != channel.CostMultiplier || !strings.Contains(string(editor.Data.OAuthCredential), `"project_id":"editor-project"`) {
		t.Fatalf("editor data=%#v", editor.Data)
	}

	listContext, listResponse := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
	server.HandleChannels(listContext)
	list := mustParseAPIResponse[[]ChannelWithCooldown](t, listResponse.Body.Bytes())
	if len(list.Data) != 1 || list.Data[0].AntigravityPaidTier != "Antigravity Free" {
		t.Fatalf("channel list paid tier = %#v", list.Data)
	}
	if strings.Contains(listResponse.Body.String(), "gravity-editor-at") || strings.Contains(listResponse.Body.String(), "gravity-editor-rt") {
		t.Fatalf("channel list leaked Antigravity credential: %s", listResponse.Body.String())
	}
}

func TestHandleImportAntigravityCredentialCreatesSkipsAndDoesNotLeakTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	server := newTestServer(&Server{store: store, antigravityService: newAntigravityPaidTierTestService(t)})
	existingCredential := &antigravityauth.Credential{
		Type: antigravityauth.ChannelType, AccessToken: "at-existing", RefreshToken: "rt-existing",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Email: "duplicate@example.com", ProjectID: "project-existing",
	}
	existingPayload, err := existingCredential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	existing, err := store.CreateConfig(context.Background(), newAntigravityOAuthChannel("Antigravity-duplicate@example.com", existingPayload, antigravityCatalogModels()))
	if err != nil {
		t.Fatal(err)
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	expiredAt := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	files := []struct {
		name string
		body string
	}{
		{name: "duplicate.json", body: fmt.Sprintf(`{"type":"antigravity","access_token":"at-must-not-overwrite","refresh_token":"rt-must-not-overwrite","expired":%q,"email":"duplicate@example.com","project_id":"project-other"}`, expiresAt)},
		{name: "new.json", body: fmt.Sprintf(`{"type":"antigravity","access_token":"at-import-secret","refresh_token":"rt-import-secret","expired":%q,"email":"new@example.com","project_id":"project-new"}`, expiredAt)},
		{name: "unusable.json", body: fmt.Sprintf(`{"type":"antigravity","access_token":"at-unusable-secret","refresh_token":"rt-unusable-secret","expired":%q,"email":"unusable@example.com","project_id":"project-unusable"}`, expiresAt)},
		{name: "broken.json", body: `{"type":"antigravity"`},
	}
	for _, file := range files {
		part, createErr := writer.CreateFormFile("files", file.name)
		if createErr != nil {
			t.Fatalf("CreateFormFile(%q): %v", file.name, createErr)
		}
		if _, writeErr := part.Write([]byte(file.body)); writeErr != nil {
			t.Fatalf("write %q: %v", file.name, writeErr)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodPost, "/admin/antigravity/credentials/import", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := importOAuthCredentialsViaJob(t, server, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	for _, secret := range []string{"at-import-secret", "rt-import-secret", "at-refreshed-secret", "rt-rotated-secret", "at-must-not-overwrite", "rt-must-not-overwrite", "at-unusable-secret", "rt-unusable-secret"} {
		if strings.Contains(response.Body.String(), secret) {
			t.Fatalf("import response leaked %q: %s", secret, response.Body.String())
		}
	}
	result := mustParseAPIResponse[oauthCredentialImportSummary](t, response.Body.Bytes())
	if result.Data.Created != 1 || result.Data.Skipped != 1 || result.Data.Failed != 2 || len(result.Data.Results) != 4 {
		t.Fatalf("import summary = %#v", result.Data)
	}
	channels, err := store.ListConfigs(context.Background())
	if err != nil || len(channels) != 2 {
		t.Fatalf("channels = (%#v, %v)", channels, err)
	}
	var imported *model.Config
	for _, channel := range channels {
		if channel.Name == "Antigravity-new@example.com" {
			imported = channel
			break
		}
	}
	if imported == nil || !imported.UsesAntigravityOAuth() || imported.MaxConcurrency != antigravityOAuthMaxConcurrency ||
		len(imported.URLs) != 1 || imported.URLs[0].URL != antigravityDailyBaseURL ||
		!imported.URLs[0].SupportsProtocol(util.ProtocolGemini) {
		t.Fatalf("new Antigravity channel was not created with canonical name: %#v", channels)
	}
	if len(imported.ModelEntries) != 0 {
		t.Fatalf("models after failed Antigravity discovery = %v, want none", imported.ModelEntries)
	}
	importedCredential, err := antigravityauth.ParseCredential([]byte(imported.OAuthCredential))
	if err != nil || importedCredential.AccessToken != "at-refreshed-secret" || importedCredential.RefreshToken != "rt-rotated-secret" ||
		importedCredential.PaidTier == nil || importedCredential.PaidTier.DisplayName() != "Google AI Pro" {
		t.Fatalf("imported paid tier = (%#v, %v)", importedCredential, err)
	}
	persisted, err := store.GetConfig(context.Background(), existing.ID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.OAuthCredential != existingPayload {
		t.Fatalf("same-name import overwrote existing credential")
	}
}

func TestHandleImportAnthropicClaudeCredentialUsesEmailIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	server := newTestServer(&Server{store: store, client: anthropicCatalogTestClient(t)})

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("files", "claude-user@example.com.json")
	if err != nil {
		t.Fatal(err)
	}
	credentialBody := fmt.Sprintf(
		`{"type":"claude","access_token":"anthropic-import-access","refresh_token":"anthropic-import-refresh","email":"user@example.com","expired":%q,"priority":1,"disabled":false}`,
		time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	)
	if _, err := part.Write([]byte(credentialBody)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := importOAuthCredentialsViaJob(t, server, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "anthropic-import-access") ||
		strings.Contains(response.Body.String(), "anthropic-import-refresh") {
		t.Fatalf("import response leaked credential material: %s", response.Body.String())
	}
	result := mustParseAPIResponse[oauthCredentialImportSummary](t, response.Body.Bytes())
	if result.Data.Created != 1 || result.Data.Failed != 0 {
		t.Fatalf("import summary = %#v", result.Data)
	}
	channels, err := store.ListConfigs(context.Background())
	if err != nil || len(channels) != 1 {
		t.Fatalf("channels = (%#v, %v)", channels, err)
	}
	channel := channels[0]
	if !channel.SupportsModel("claude-fable-5-2") {
		t.Fatal("imported channel is missing the discovered model")
	}
	if channel.Name != "Anthropic-user@example.com" {
		t.Fatalf("channel name = %q", channel.Name)
	}
	credential, err := anthropicauth.ParseCredential([]byte(channel.OAuthCredential))
	if err != nil {
		t.Fatal(err)
	}
	if credential.EmailAddress != "user@example.com" || credential.DeviceID == "" {
		t.Fatalf("persisted Anthropic identity = email %q, device empty %t",
			credential.EmailAddress, credential.DeviceID == "")
	}

	finalized, err := finalizeAnthropicClaudeCodeMessagesBody([]byte(`{
		"model":"claude-haiku-4-5-20251001",
		"messages":[{"role":"user","content":"hello"}]
	}`), channel, "", nil, anthropicOfficialTestURL)
	if err != nil {
		t.Fatalf("finalize imported Anthropic credential: %v", err)
	}
	var payload struct {
		Metadata struct {
			UserID string `json:"user_id"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(finalized, &payload); err != nil {
		t.Fatal(err)
	}
	var identity struct {
		DeviceID    string `json:"device_id"`
		AccountUUID string `json:"account_uuid"`
		SessionID   string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(payload.Metadata.UserID), &identity); err != nil {
		t.Fatal(err)
	}
	if identity.DeviceID == "" || identity.SessionID == "" || identity.AccountUUID != "" {
		t.Fatalf("wire identity = %#v", identity)
	}
}

/**
 * @brief 验证新导入 Anthropic 账号的目录不可用时不保存半成品渠道。
 * @param t 测试上下文
 */
func TestHandleImportAnthropicRejectsUnavailableModelCatalog(t *testing.T) {
	for _, catalog := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "unavailable", status: http.StatusServiceUnavailable, body: `{}`},
		{name: "empty", status: http.StatusOK, body: `{"data":[],"has_more":false}`},
	} {
		t.Run(catalog.name, func(t *testing.T) {
			store := newCodexAuthTestStore(t)
			server := newTestServer(&Server{store: store, client: &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
				return jsonResponseStatus(request, catalog.status, catalog.body)
			})}})
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			part, err := writer.CreateFormFile("files", "claude.json")
			if err != nil {
				t.Fatal(err)
			}
			_, err = fmt.Fprintf(part, `{"type":"claude","access_token":"at-catalog-failed","refresh_token":"rt-catalog-failed","email":"catalog-failed@example.com","expired":%q}`, time.Now().UTC().Add(time.Hour).Format(time.RFC3339))
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import", &body)
			request.Header.Set("Content-Type", writer.FormDataContentType())
			response := importOAuthCredentialsViaJob(t, server, request)
			result := mustParseAPIResponse[oauthCredentialImportSummary](t, response.Body.Bytes())
			if result.Data.Created != 0 || result.Data.Failed != 1 {
				t.Fatalf("import summary = %#v", result.Data)
			}
			channels, err := store.ListConfigs(context.Background())
			if err != nil || len(channels) != 0 {
				t.Fatalf("failed import saved channels: %v, %v", channels, err)
			}
		})
	}
}

/**
 * @brief 验证导入凭证刷新回执的恢复、未决提交封锁及过期回执继续轮换。
 * @param t 测试上下文
 */
func TestHandleImportAnthropicRetainsRefreshedCredentialAfterCatalogFailure(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"catalog retry", "pending refresh claim", "expired refresh receipt"} {
		t.Run(scenario, func(t *testing.T) {
			store := newCodexAuthTestStore(t)
			var refreshes, modelRequests atomic.Int32
			var modelsAvailable atomic.Bool
			modelsAvailable.Store(scenario != "catalog retry")
			wantRefreshToken := "rt-original-file"
			if scenario == "expired refresh receipt" {
				wantRefreshToken = "rt-expired-receipt"
			}
			client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
				switch request.URL.Path {
				case "/token":
					if refreshes.Add(1) > 1 {
						return jsonResponseStatus(request, http.StatusBadRequest, `{"error":"invalid_grant"}`)
					}
					var payload map[string]string
					if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
						t.Errorf("decode refresh request: %v", err)
					}
					if payload["refresh_token"] != wantRefreshToken {
						t.Errorf("refresh token = %q, want %q", payload["refresh_token"], wantRefreshToken)
					}
					return jsonResponse(request, `{"access_token":"at-rotated-file","refresh_token":"rt-rotated-file","expires_in":3600,"scope":"user:inference","account":{"uuid":"catalog-retry","email_address":"catalog-retry@example.com"}}`)
				case "/v1/models":
					modelRequests.Add(1)
					if request.Header.Get("Authorization") != "Bearer at-rotated-file" {
						t.Errorf("model Authorization = %q", request.Header.Get("Authorization"))
					}
					if !modelsAvailable.Load() {
						return jsonResponseStatus(request, http.StatusServiceUnavailable, `{}`)
					}
					return jsonResponse(request, `{"data":[{"id":"claude-fable-5-2"}],"has_more":false}`)
				default:
					t.Errorf("unexpected URL %s", request.URL)
					return jsonResponseStatus(request, http.StatusNotFound, `{}`)
				}
			})}
			service := anthropicauth.NewService(client)
			service.TokenURL = "https://anthropic-refresh.test/token"
			server := newTestServer(&Server{store: store, client: client, anthropicService: service})
			original := &anthropicauth.Credential{
				Type: anthropicauth.ChannelType, AccessToken: "at-original-file", RefreshToken: "rt-original-file",
				EmailAddress: "catalog-retry@example.com", AccountUUID: "catalog-retry", Expired: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
			}
			if scenario != "catalog retry" {
				key := codexauth.RefreshGrantKey(service.ClientID, original.RefreshToken)
				claimed, err := store.RefreshClaim(context.Background(), key, "test-owner")
				if err != nil || !claimed {
					t.Fatalf("prepare refresh claim: %t, %v", claimed, err)
				}
				if scenario == "expired refresh receipt" {
					recovered := *original
					recovered.AccessToken, recovered.RefreshToken = "at-expired-receipt", "rt-expired-receipt"
					raw, err := recovered.JSON()
					if err != nil {
						t.Fatal(err)
					}
					if err := store.RefreshComplete(context.Background(), key, []byte(raw)); err != nil {
						t.Fatal(err)
					}
				}
			}
			originalFile, err := original.JSON()
			if err != nil {
				t.Fatal(err)
			}
			importFile := func() oauthCredentialImportSummary {
				t.Helper()
				var body bytes.Buffer
				writer := multipart.NewWriter(&body)
				part, err := writer.CreateFormFile("files", "claude.json")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := io.WriteString(part, originalFile); err != nil {
					t.Fatal(err)
				}
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
				request := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import", &body)
				request.Header.Set("Content-Type", writer.FormDataContentType())
				response := importOAuthCredentialsViaJob(t, server, request)
				if response.Code != http.StatusOK {
					t.Fatalf("import status=%d body=%s", response.Code, response.Body.String())
				}
				return mustParseAPIResponse[oauthCredentialImportSummary](t, response.Body.Bytes()).Data
			}
			result := importFile()
			if scenario != "expired refresh receipt" {
				if result.Created != 0 || result.Failed != 1 {
					t.Fatalf("first import = %+v", result)
				}
				channels, err := store.ListConfigs(context.Background())
				if err != nil || len(channels) != 0 {
					t.Fatalf("failed import created channels: %+v, %v", channels, err)
				}
				if scenario == "pending refresh claim" {
					if refreshes.Load() != 0 || modelRequests.Load() != 0 {
						t.Fatalf("pending grant replayed: refreshes=%d model requests=%d", refreshes.Load(), modelRequests.Load())
					}
					return
				}
				modelsAvailable.Store(true)
				result = importFile()
			}
			wantModelRequests := int32(1)
			if scenario == "catalog retry" {
				wantModelRequests = 2
			}
			if result.Created != 1 || result.Failed != 0 || refreshes.Load() != 1 || modelRequests.Load() != wantModelRequests {
				t.Fatalf("import = %+v refreshes=%d model requests=%d", result, refreshes.Load(), modelRequests.Load())
			}
			channels, err := store.ListConfigs(context.Background())
			if err != nil || len(channels) != 1 {
				t.Fatalf("import channels: %+v, %v", channels, err)
			}
			credential, err := anthropicauth.ParseCredential([]byte(channels[0].OAuthCredential))
			if err != nil || credential.AccessToken != "at-rotated-file" || credential.RefreshToken != "rt-rotated-file" || !channels[0].SupportsModel("claude-fable-5-2") {
				t.Fatalf("import did not persist rotated credential and discovered model: %+v, %v", credential, err)
			}
		})
	}
}

func TestHandleImportCodexCredentialUsesAcceptedAccessTokenAndFailsUnusableCredential(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	var transientProbeAttempts atomic.Int32
	client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		switch {
		case request.Method == http.MethodGet && request.URL.String() == codexauth.DefaultWhoAmIURL:
			if request.Header.Get("Authorization") != "Bearer at-personal-import" {
				return nil, fmt.Errorf("unexpected PAT whoami authorization")
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{
				"email":"verified-pat@example.com",
				"chatgpt_user_id":"verified-pat-user",
				"chatgpt_account_id":"verified-pat-account",
				"chatgpt_plan_type":"plus",
				"chatgpt_account_is_fedramp":true
			}`)), Request: request}, nil
		case request.Method == http.MethodGet && request.URL.String() == codexUsageURL:
			status := http.StatusUnauthorized
			authorization := request.Header.Get("Authorization")
			switch authorization {
			case "Bearer at-refreshed", "Bearer at-short-lived":
				status = http.StatusOK
			case "Bearer at-transient":
				if transientProbeAttempts.Add(1) == 1 {
					status = http.StatusServiceUnavailable
				} else {
					status = http.StatusOK
				}
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{}`)), Request: request}, nil
		case request.Method == http.MethodPost && request.URL.String() == codexauth.DefaultTokenURL:
			if err := parseTokenRequestForm(request); err != nil {
				return nil, err
			}
			if request.Form.Get("refresh_token") == "rt-refreshable" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"at-refreshed","refresh_token":"rt-rotated","expires_in":3600}`)),
					Request:    request,
				}, nil
			}
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader(`{}`)), Request: request}, nil
		default:
			return nil, fmt.Errorf("unexpected OAuth import request: %s %s", request.Method, request.URL.Host)
		}
	})}
	server := newTestServer(&Server{store: store, client: client})
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	idToken := codexTestIDToken(t, "refreshable@example.com", "account-refreshable")
	existingCredential := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-existing", RefreshToken: "rt-existing",
		Expired: expiresAt, ChatGPTUserID: "existing-user", AccountID: "existing-account",
	}
	existingCredentialJSON, err := existingCredential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateConfig(context.Background(), newCodexOAuthChannel(
		"Codex-forged@example.com", existingCredentialJSON, "",
	)); err != nil {
		t.Fatal(err)
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	files := []struct {
		name         string
		accessToken  string
		refreshToken string
		accountID    string
		idToken      string
		personal     bool
	}{
		{name: "refreshable.json", accessToken: "at-stale", refreshToken: "rt-refreshable", accountID: "account-refreshable", idToken: idToken},
		{name: "short-lived.json", accessToken: "at-short-lived", refreshToken: "rt-short-lived-invalid", accountID: "account-short-lived", idToken: codexTestIDToken(t, "short-lived@example.com", "account-short-lived")},
		{name: "transient.json", accessToken: "at-transient", refreshToken: "rt-transient", accountID: "account-transient", idToken: codexTestIDToken(t, "transient@example.com", "account-transient")},
		{name: "unusable.json", accessToken: "at-unusable", refreshToken: "rt-unusable", accountID: "account-unusable", idToken: codexTestIDToken(t, "unusable@example.com", "account-unusable")},
		{name: "personal.json", accessToken: "at-personal-import", accountID: "forged-account", personal: true},
	}
	for _, file := range files {
		part, err := writer.CreateFormFile("files", file.name)
		if err != nil {
			t.Fatal(err)
		}
		credential := fmt.Sprintf(
			`{"type":"codex","access_token":%q,"refresh_token":%q,"id_token":%q,"account_id":%q,"expired":%q}`,
			file.accessToken, file.refreshToken, file.idToken, file.accountID, expiresAt,
		)
		if file.personal {
			credential = fmt.Sprintf(
				`{"type":"codex","auth_mode":"personalAccessToken","access_token":%q,"chatgpt_user_id":"forged-user","account_id":%q,"email":"forged@example.com","plan_type":"free","quota_cost_usage":{"windows":[{"key":"codex|secondary","window_seconds":604800,"started_at":1893456000,"reset_at":1894060800,"count_from_at":1893462500}]}}`,
				file.accessToken, file.accountID,
			)
		}
		if _, err := part.Write([]byte(credential)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodPost, "/admin/codex/credentials/import", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := importOAuthCredentialsViaJob(t, server, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	result := mustParseAPIResponse[oauthCredentialImportSummary](t, response.Body.Bytes())
	if result.Data.Created != 4 || result.Data.Skipped != 0 || result.Data.Failed != 1 {
		t.Fatalf("import summary = %#v", result.Data)
	}
	if attempts := transientProbeAttempts.Load(); attempts != 2 {
		t.Fatalf("transient probe attempts = %d, want 2", attempts)
	}
	var unusableResult *oauthCredentialImportResult
	for i := range result.Data.Results {
		if result.Data.Results[i].FileName == "unusable.json" {
			unusableResult = &result.Data.Results[i]
			break
		}
	}
	if unusableResult == nil || unusableResult.Status != "failed" || !strings.Contains(unusableResult.Error, "HTTP 401") {
		t.Fatalf("unusable result = %#v, want failed result with upstream status", unusableResult)
	}
	channels, err := store.ListConfigs(context.Background())
	if err != nil || len(channels) != 5 {
		t.Fatalf("persisted channel count = %d, error = %v", len(channels), err)
	}
	persisted := make(map[string]*codexauth.Credential, len(channels))
	for _, channel := range channels {
		credential, parseErr := codexauth.ParseCredential([]byte(channel.OAuthCredential))
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		persisted[credential.AccountID] = credential
	}
	refreshable := persisted["account-refreshable"]
	if refreshable == nil || refreshable.AccessToken != "at-refreshed" || refreshable.RefreshToken != "rt-rotated" {
		t.Fatal("persisted Codex credential did not use the refreshed tokens")
	}
	shortLived := persisted["account-short-lived"]
	if shortLived == nil || shortLived.AccessToken != "at-short-lived" || shortLived.RefreshToken != "rt-short-lived-invalid" {
		t.Fatal("persisted Codex credential did not keep the accepted access token")
	}
	transient := persisted["account-transient"]
	if transient == nil || transient.AccessToken != "at-transient" || transient.RefreshToken != "rt-transient" {
		t.Fatal("persisted Codex credential did not survive a transient validation failure")
	}
	personal := persisted["verified-pat-account"]
	if personal == nil || !personal.IsPersonalAccessToken() || personal.ChatGPTUserID != "verified-pat-user" ||
		personal.Email != "verified-pat@example.com" || personal.PlanType != "plus" || !personal.AccountFedRAMP ||
		personal.QuotaCostUsage == nil ||
		oauthcost.Find(personal.QuotaCostUsage, "codex|secondary") == nil ||
		oauthcost.Find(personal.QuotaCostUsage, "codex|secondary").CountFromAt != 1893462500 {
		t.Fatalf("persisted PAT did not use whoami identity and local quota state: %#v", personal)
	}
	for _, secret := range []string{"at-stale", "rt-refreshable", "at-short-lived", "rt-short-lived-invalid", "at-transient", "rt-transient", "at-unusable", "rt-unusable", "at-refreshed", "rt-rotated", "at-personal-import"} {
		if strings.Contains(response.Body.String(), secret) {
			t.Fatal("import response leaked credential material")
		}
	}
}

func TestHandleImportOAuthCredentialsImportsTextAndAggregateFormats(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	codexClient := newAcceptedCodexImportClient()
	client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host == "api.anthropic.com" && request.URL.Path == "/v1/models" {
			return jsonResponse(request, `{"data":[{"id":"claude-fable-5-2"}],"has_more":false}`)
		}
		if request.Method == http.MethodGet && request.URL.String() == xaiauth.CLIBaseURL+"/billing" {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"entitlement_status":"active"}`)),
				Request:    request,
			}, nil
		}
		return codexClient.Transport.RoundTrip(request)
	})}
	server := newTestServer(&Server{store: store, client: client})
	expiresAt := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	expiresMillis := expiresAt.UnixMilli()

	bundle := fmt.Sprintf(`{
		"type":"cliproxyapi-auth-bundle",
		"version":1,
		"accounts":[
			{"type":"anthropic","access_token":"at-bundle","refresh_token":"rt-bundle","expired":%q,"email_address":"bundle@example.com","account_uuid":"account-bundle"},
			{"type":"codex","access_token":"at-bundle-invalid","refresh_token":"rt-bundle-invalid","expired":%q}
		]
	}`, expiresAt.Format(time.RFC3339), expiresAt.Format(time.RFC3339))
	sub2API := fmt.Sprintf(`{
		"exported_at":%q,
		"proxies":[],
		"accounts":[
			{"platform":"openai","type":"oauth","name":"sub2-codex@example.com","priority":20,"credentials":{"accessToken":"at-sub2-codex","refreshToken":"rt-sub2-codex","accountId":"account-sub2-codex","expires_at":"","expiresAt":%d}},
			{"platform":"anthropic","credentials":{"access_token":"at-sub2-anthropic","refresh_token":"rt-sub2-anthropic","email_address":"sub2-anthropic@example.com","account_uuid":"account-sub2-anthropic","expires_at":%d}},
			{"platform":"grok","type":"oauth","name":"sub2-xai@example.com","credentials":{"access_token":"at-sub2-xai","refresh_token":"rt-sub2-xai","id_token":"id-sub2-xai","email":"sub2-xai@example.com","sub":"subject-sub2-xai","expires_at":%d,"client_id":"client-sub2-xai","base_url":"https://api.x.ai/v1","team_id":"team-sub2-xai"}},
			{"platform":"openai","credentials":{"access_token":"at-sub2-codex","refresh_token":"rt-sub2-duplicate","account_id":"account-sub2-codex","email":"duplicate@example.com","expires_at":%d}},
			{"platform":"google","credentials":{"access_token":"at-sub2-unsupported","refresh_token":"rt-sub2-unsupported","expires_at":%d}}
		]
	}`, expiresAt.Add(-time.Hour).Format(time.RFC3339), expiresMillis, expiresAt.Unix(), expiresMillis, expiresMillis, expiresMillis)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("provider", "auto"); err != nil {
		t.Fatal(err)
	}
	files := []archiveCredentialTestEntry{
		{
			name: "direct.txt",
			body: fmt.Sprintf(
				`{"type":"codex","access_token":"at-direct","refresh_token":"rt-direct","account_id":"account-direct","email":"direct@example.com","expired":%q}`,
				expiresAt.Format(time.RFC3339),
			),
		},
		{name: "bundle.json", body: bundle},
		{name: "sub2api.json", body: sub2API},
		{name: "bad-bundle.json", body: `{"type":"cliproxyapi-auth-bundle","version":2,"accounts":[{}]}`},
	}
	for _, file := range files {
		part, err := writer.CreateFormFile("files", file.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, file.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := importOAuthCredentialsViaJob(t, server, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	for _, secret := range []string{
		"at-direct", "rt-direct", "at-bundle", "rt-bundle", "at-bundle-invalid", "rt-bundle-invalid",
		"at-sub2-codex", "rt-sub2-codex", "at-sub2-anthropic", "rt-sub2-anthropic",
		"at-sub2-xai", "rt-sub2-xai", "id-sub2-xai",
		"rt-sub2-duplicate", "at-sub2-unsupported", "rt-sub2-unsupported",
	} {
		if strings.Contains(response.Body.String(), secret) {
			t.Fatalf("import response leaked %q: %s", secret, response.Body.String())
		}
	}

	result := mustParseAPIResponse[oauthCredentialImportSummary](t, response.Body.Bytes()).Data
	if result.Created != 5 || result.Skipped != 0 || result.Failed != 4 || len(result.Results) != 9 {
		t.Fatalf("import summary = %#v", result)
	}
	results := make(map[string]oauthCredentialImportResult, len(result.Results))
	for _, item := range result.Results {
		results[item.FileName] = item
	}
	if results["direct.txt"].Status != "created" ||
		results["bundle.json#1"].Status != "created" ||
		results["sub2api.json#1"].Status != "created" ||
		results["sub2api.json#2"].Status != "created" ||
		results["sub2api.json#3"].Status != "created" {
		t.Fatalf("valid aggregate results = %#v", results)
	}
	for fileName, errorPart := range map[string]string{
		"bad-bundle.json": "unsupported CLIProxyAPI auth bundle version",
		"bundle.json#2":   "account has no usable",
		"sub2api.json#4":  "duplicate credential record",
		"sub2api.json#5":  "unsupported account platform/type",
	} {
		item := results[fileName]
		if item.Status != "failed" || !strings.Contains(item.Error, errorPart) {
			t.Fatalf("result %q = %#v", fileName, item)
		}
	}

	channels, err := store.ListConfigs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wantChannels := map[string]string{
		"Codex-direct@example.com":             model.AuthTypeCodexOAuth,
		"Anthropic-bundle@example.com":         model.AuthTypeAnthropicOAuth,
		"Codex-sub2-codex@example.com":         model.AuthTypeCodexOAuth,
		"Anthropic-sub2-anthropic@example.com": model.AuthTypeAnthropicOAuth,
		"xAI-sub2-xai@example.com":             model.AuthTypeXAIOAuth,
	}
	if len(channels) != len(wantChannels) {
		t.Fatalf("channels = %#v", channels)
	}
	for _, channel := range channels {
		if wantType, ok := wantChannels[channel.Name]; !ok || channel.GetAuthType() != wantType {
			t.Fatalf("unexpected imported channel %#v", channel)
		}
		if channel.Name == "Codex-sub2-codex@example.com" {
			credential, parseErr := codexauth.ParseCredential([]byte(channel.OAuthCredential))
			if parseErr != nil {
				t.Fatalf("converted Codex credential = (%#v, %v)", credential, parseErr)
			}
			expiry, expiryErr := credential.Expiry()
			if credential.AccountID != "account-sub2-codex" || expiryErr != nil || !expiry.Equal(expiresAt) {
				t.Fatalf("converted Codex credential = (%#v, %v)", credential, expiryErr)
			}
		}
		if channel.Name == "Anthropic-sub2-anthropic@example.com" {
			credential, parseErr := anthropicauth.ParseCredential([]byte(channel.OAuthCredential))
			if parseErr != nil {
				t.Fatalf("converted Anthropic credential = (%#v, %v)", credential, parseErr)
			}
			expiry, expiryErr := credential.Expiry()
			if credential.AccountUUID != "account-sub2-anthropic" || expiryErr != nil || !expiry.Equal(expiresAt) {
				t.Fatalf("converted Anthropic credential = (%#v, %v)", credential, expiryErr)
			}
		}
		if channel.Name == "xAI-sub2-xai@example.com" {
			credential, parseErr := xaiauth.ParseCredential([]byte(channel.OAuthCredential))
			if parseErr != nil {
				t.Fatalf("converted xAI credential = (%#v, %v)", credential, parseErr)
			}
			expiry, expiryErr := credential.Expiry()
			if credential.Subject != "subject-sub2-xai" || credential.ClientID != "client-sub2-xai" ||
				credential.TeamID != "team-sub2-xai" || credential.BaseURL != "https://api.x.ai/v1" ||
				expiryErr != nil || !expiry.Equal(expiresAt) {
				t.Fatalf("converted xAI credential = (%#v, %v)", credential, expiryErr)
			}
		}
	}
}

func TestHandleImportOAuthCredentialsRejectsAggregateExpansionOverEntryLimit(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	server := newTestServer(&Server{store: store, client: newAcceptedCodexImportClient()})
	accounts := make([]map[string]any, maxOAuthCredentialImportEntries+1)
	for index := range accounts {
		accounts[index] = map[string]any{
			"type":  "codex",
			"email": fmt.Sprintf("account-%05d@example.com", index),
		}
	}
	bundle, err := json.Marshal(map[string]any{
		"type": cliProxyAPIAuthBundleType, "version": cliProxyAPIAuthBundleVersion, "accounts": accounts,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(bundle) > maxOAuthCredentialImportBytes {
		t.Fatalf("test bundle size = %d, must exercise expanded entry limit", len(bundle))
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("files", "bundle.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(bundle); err != nil {
		t.Fatal(err)
	}
	direct, err := writer.CreateFormFile("files", "direct.txt")
	if err != nil {
		t.Fatal(err)
	}
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	if _, err := fmt.Fprintf(direct,
		`{"type":"codex","access_token":"at-direct-limit","refresh_token":"rt-direct-limit","account_id":"account-direct-limit","email":"direct-limit@example.com","expired":%q}`,
		expiresAt,
	); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := importOAuthCredentialsViaJob(t, server, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "exceeds 10000 entries") {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	result := mustParseAPIResponse[oauthCredentialImportSummary](t, response.Body.Bytes()).Data
	if result.Created != 1 || result.Failed != 1 || result.Skipped != 0 {
		t.Fatalf("import summary = %#v", result)
	}
	channels, err := store.ListConfigs(context.Background())
	if err != nil || len(channels) != 1 || channels[0].Name != "Codex-direct-limit@example.com" {
		t.Fatalf("channels = (%#v, %v)", channels, err)
	}
}

func TestHandleImportOAuthCredentialsSortsPriorityByCredentialFileName(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	server := newTestServer(&Server{
		store: store, client: newAcceptedCodexImportClient(),
		antigravityService: newAntigravityPaidTierTestService(t),
	})
	existingAntigravity := newAntigravityOAuthChannel("Antigravity-existing", `{}`, antigravityCatalogModels())
	existingAntigravity.Priority = 40
	existingCodex := newCodexOAuthChannel("Codex-existing", `{}`, "plus")
	existingCodex.Priority = 100
	for _, channel := range []*model.Config{existingAntigravity, existingCodex} {
		if _, err := store.CreateConfig(context.Background(), channel); err != nil {
			t.Fatal(err)
		}
	}
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("provider", "auto"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("priority_increment", "10"); err != nil {
		t.Fatal(err)
	}
	files := []struct {
		name string
		body string
	}{
		{
			name: "codex-explicit.json",
			body: fmt.Sprintf(
				`{"type":"codex","access_token":"at-codex-explicit","refresh_token":"rt-codex-explicit","account_id":"account-explicit","email":"codex-explicit@example.com","expired":%q}`,
				expiresAt,
			),
		},
		{
			name: "antigravity-explicit.json",
			body: fmt.Sprintf(
				`{"type":"antigravity","access_token":"at-gravity-explicit","refresh_token":"rt-gravity-explicit","email":"gravity-explicit@example.com","project_id":"project-explicit","expired":%q}`,
				expiresAt,
			),
		},
		{
			name: "codex-inferred.json",
			body: fmt.Sprintf(
				`{"access_token":"at-codex-inferred","refresh_token":"rt-codex-inferred","account_id":"account-inferred","email":"codex-inferred@example.com","expired":%q}`,
				expiresAt,
			),
		},
		{
			name: "antigravity-inferred.json",
			body: fmt.Sprintf(
				`{"access_token":"at-gravity-inferred","refresh_token":"rt-gravity-inferred","email":"gravity-inferred@example.com","project_id":"project-inferred","expired":%q}`,
				expiresAt,
			),
		},
		{
			name: "ambiguous.json",
			body: fmt.Sprintf(
				`{"access_token":"at-ambiguous","refresh_token":"rt-ambiguous","email":"ambiguous@example.com","expired":%q}`,
				expiresAt,
			),
		},
		{
			name: "unsupported.json",
			body: fmt.Sprintf(
				`{"type":"other","access_token":"at-unsupported","refresh_token":"rt-unsupported","account_id":"account-unsupported","expired":%q}`,
				expiresAt,
			),
		},
	}
	for _, file := range files {
		part, err := writer.CreateFormFile("files", file.name)
		if err != nil {
			t.Fatalf("CreateFormFile(%q): %v", file.name, err)
		}
		if _, err := part.Write([]byte(file.body)); err != nil {
			t.Fatalf("write %q: %v", file.name, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := importOAuthCredentialsViaJob(t, server, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	for _, secret := range []string{
		"at-codex-explicit", "rt-codex-explicit", "at-gravity-explicit", "rt-gravity-explicit",
		"at-codex-inferred", "rt-codex-inferred", "at-gravity-inferred", "rt-gravity-inferred",
		"at-ambiguous", "rt-ambiguous", "at-unsupported", "rt-unsupported",
	} {
		if strings.Contains(response.Body.String(), secret) {
			t.Fatalf("import response leaked %q: %s", secret, response.Body.String())
		}
	}

	result := mustParseAPIResponse[oauthCredentialImportSummary](t, response.Body.Bytes())
	if result.Data.Created != 4 || result.Data.Skipped != 2 || result.Data.Failed != 0 || len(result.Data.Results) != len(files) {
		t.Fatalf("import summary = %#v", result.Data)
	}
	resultStatusByFile := make(map[string]string, len(result.Data.Results))
	for _, importResult := range result.Data.Results {
		resultStatusByFile[importResult.FileName] = importResult.Status
	}
	if resultStatusByFile["ambiguous.json"] != "skipped" || resultStatusByFile["unsupported.json"] != "skipped" {
		t.Fatalf("unrecognized credentials were not skipped: %#v", result.Data.Results)
	}

	channels, err := store.ListConfigs(context.Background())
	if err != nil || len(channels) != 6 {
		t.Fatalf("channels = (%#v, %v)", channels, err)
	}
	want := map[string]struct {
		authType string
		priority int
	}{
		"Antigravity-existing":                     {authType: model.AuthTypeAntigravityOAuth, priority: 40},
		"Antigravity-gravity-explicit@example.com": {authType: model.AuthTypeAntigravityOAuth, priority: 50},
		"Antigravity-gravity-inferred@example.com": {authType: model.AuthTypeAntigravityOAuth, priority: 60},
		"Codex-existing":                           {authType: model.AuthTypeCodexOAuth, priority: 100},
		"Codex-codex-explicit@example.com":         {authType: model.AuthTypeCodexOAuth, priority: 110},
		"Codex-codex-inferred@example.com":         {authType: model.AuthTypeCodexOAuth, priority: 120},
	}
	for _, channel := range channels {
		expected, ok := want[channel.Name]
		if !ok {
			t.Fatalf("unexpected channel %#v", channel)
		}
		if channel.GetAuthType() != expected.authType || channel.Priority != expected.priority {
			t.Fatalf("channel %q auth_type=%q priority=%d, want %q/%d", channel.Name, channel.GetAuthType(), channel.Priority, expected.authType, expected.priority)
		}
	}
}

func TestHandleImportOAuthCredentialsValidatesConcurrentlyAndContinuesAfterNetworkFailure(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	var active, maxActive atomic.Int32
	concurrent := make(chan struct{})
	var concurrentOnce sync.Once
	client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		authorization := request.Header.Get("Authorization")
		if authorization == "Bearer at-a-network" {
			return nil, errors.New("simulated network failure")
		}
		current := active.Add(1)
		defer active.Add(-1)
		for observed := maxActive.Load(); current > observed && !maxActive.CompareAndSwap(observed, current); observed = maxActive.Load() {
		}
		if current >= 2 {
			concurrentOnce.Do(func() { close(concurrent) })
		}
		select {
		case <-concurrent:
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
		switch authorization {
		case "Bearer at-b-valid":
			time.Sleep(30 * time.Millisecond)
		case "Bearer at-c-valid":
			time.Sleep(10 * time.Millisecond)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{}`)),
			Request:    request,
		}, nil
	})}
	server := newTestServer(&Server{store: store, client: client})
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("provider", "codex"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("priority_increment", "10"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"d-valid", "a-network", "c-valid", "b-valid"} {
		part, err := writer.CreateFormFile("files", name+".json")
		if err != nil {
			t.Fatal(err)
		}
		credential := fmt.Sprintf(
			`{"type":"codex","access_token":"at-%s","refresh_token":"rt-%s","account_id":"account-%s","email":"%s@example.com","expired":%q}`,
			name, name, name, name, expiresAt,
		)
		if _, err := io.WriteString(part, credential); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	requestCtx, cancelRequest := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRequest()
	request := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import", &body).WithContext(requestCtx)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := importOAuthCredentialsViaJob(t, server, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	result := mustParseAPIResponse[oauthCredentialImportSummary](t, response.Body.Bytes()).Data
	if result.Created != 3 || result.Failed != 1 || result.Skipped != 0 || len(result.Results) != 4 {
		t.Fatalf("import summary = %#v", result)
	}
	if maxActive.Load() < 2 {
		t.Fatalf("max concurrent validations = %d, want at least 2", maxActive.Load())
	}
	wantFiles := []string{"a-network.json", "b-valid.json", "c-valid.json", "d-valid.json"}
	gotFiles := make([]string, 0, len(result.Results))
	for _, importResult := range result.Results {
		gotFiles = append(gotFiles, importResult.FileName)
	}
	if !slices.Equal(gotFiles, wantFiles) {
		t.Fatalf("result order = %v, want %v", gotFiles, wantFiles)
	}
	if failed := result.Results[0]; failed.Status != "failed" || !strings.Contains(failed.Error, "Codex request failed") {
		t.Fatalf("network failure result = %#v", failed)
	}

	channels, err := store.ListConfigs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wantPriority := map[string]int{
		"Codex-b-valid@example.com": 10,
		"Codex-c-valid@example.com": 20,
		"Codex-d-valid@example.com": 30,
	}
	if len(channels) != len(wantPriority) {
		t.Fatalf("channels = %#v", channels)
	}
	for _, channel := range channels {
		if want, ok := wantPriority[channel.Name]; !ok || channel.Priority != want {
			t.Fatalf("channel %q priority=%d, want %d", channel.Name, channel.Priority, want)
		}
	}
}

func TestHandleImportOAuthCredentialsImportsArchivesByCredentialPriorityThenFileName(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	server := newTestServer(&Server{store: store, client: newAcceptedCodexImportClient()})
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	credential := func(account, fileName string, priority any) archiveCredentialTestEntry {
		priorityJSON, err := json.Marshal(priority)
		if err != nil {
			t.Fatal(err)
		}
		return archiveCredentialTestEntry{
			name: fileName,
			body: fmt.Sprintf(
				`{"type":"codex","access_token":"at-%s","refresh_token":"rt-%s","account_id":%q,"email":%q,"expired":%q,"priority":%s}`,
				account, account, account, account+"@example.com", expiresAt, priorityJSON,
			),
		}
	}

	zipBody := makeCredentialZIP(t, []archiveCredentialTestEntry{
		credential("high", "a-high.json", 30),
		credential("low-z", "z-low.json", 10),
		credential("middle-b", "b-middle.txt", 20),
		{name: "README.md", body: "not a credential"},
	})
	tarGzBody := makeCredentialTarGz(t, []archiveCredentialTestEntry{
		credential("low-a", "a-low.json", 10),
		credential("middle-a", "middle.txt", 20),
	})
	direct := credential("middle-z", "z-middle.json", "20")

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("provider", "codex"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("priority_increment", "10"); err != nil {
		t.Fatal(err)
	}
	for _, file := range []archiveCredentialTestEntry{
		{name: "credentials.zip", body: zipBody.String()},
		{name: "credentials.tar.gz", body: tarGzBody.String()},
		direct,
	} {
		part, err := writer.CreateFormFile("files", file.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, file.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := importOAuthCredentialsViaJob(t, server, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	result := mustParseAPIResponse[oauthCredentialImportSummary](t, response.Body.Bytes())
	if result.Data.Created != 6 || result.Data.Skipped != 0 || result.Data.Failed != 0 {
		t.Fatalf("import summary = %#v", result.Data)
	}
	wantFiles := []string{
		"credentials.tar.gz/a-low.json",
		"credentials.zip/z-low.json",
		"credentials.zip/b-middle.txt",
		"credentials.tar.gz/middle.txt",
		"z-middle.json",
		"credentials.zip/a-high.json",
	}
	gotFiles := make([]string, 0, len(result.Data.Results))
	for _, importResult := range result.Data.Results {
		gotFiles = append(gotFiles, importResult.FileName)
	}
	if !slices.Equal(gotFiles, wantFiles) {
		t.Fatalf("import order = %v, want %v", gotFiles, wantFiles)
	}

	channels, err := store.ListConfigs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wantPriorityByName := map[string]int{
		"Codex-low-a@example.com":    10,
		"Codex-low-z@example.com":    20,
		"Codex-middle-b@example.com": 30,
		"Codex-middle-a@example.com": 40,
		"Codex-middle-z@example.com": 50,
		"Codex-high@example.com":     60,
	}
	if len(channels) != len(wantPriorityByName) {
		t.Fatalf("channels = %#v", channels)
	}
	for _, channel := range channels {
		if want, ok := wantPriorityByName[channel.Name]; !ok || channel.Priority != want {
			t.Fatalf("channel %q priority=%d, want %d", channel.Name, channel.Priority, want)
		}
	}
}

func TestOAuthCredentialImportJobSurvivesUploadRequestCancellation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	probeStarted := make(chan struct{}, 1)
	releaseProbe := make(chan struct{})
	client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet || request.URL.String() != codexUsageURL {
			return nil, fmt.Errorf("unexpected OAuth import request: %s %s", request.Method, request.URL.String())
		}
		select {
		case probeStarted <- struct{}{}:
		default:
		}
		select {
		case <-releaseProbe:
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`)), Request: request}, nil
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
	})}
	manager := newOAuthCredentialImportJobManager(context.Background(), 2)
	server := newTestServer(&Server{store: store, client: client, oauthCredentialImportJobs: manager})
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := manager.Close(closeCtx); err != nil {
			t.Fatalf("close OAuth credential import jobs: %v", err)
		}
	})

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("files", "one.json")
	if err != nil {
		t.Fatal(err)
	}
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	credential := fmt.Sprintf(
		`{"type":"codex","access_token":"at-job","refresh_token":"rt-job","account_id":"account-job","email":"job@example.com","expired":%q}`,
		expiresAt,
	)
	if _, err := io.WriteString(part, credential); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	request := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import/jobs", &body).WithContext(requestCtx)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	ginContext, response := newTestContext(t, request)
	server.HandleStartOAuthCredentialImportJob(ginContext)
	if response.Code != http.StatusAccepted {
		t.Fatalf("start status=%d body=%s", response.Code, response.Body.String())
	}
	started := mustParseAPIResponse[oauthCredentialImportJobStart](t, response.Body.Bytes())
	if started.Data.JobID == "" || started.Data.Total != 1 {
		t.Fatalf("start response = %#v", started.Data)
	}
	cancelRequest()

	select {
	case <-probeStarted:
	case <-time.After(time.Second):
		t.Fatal("background import did not start after upload request cancellation")
	}
	close(releaseProbe)

	deadline := time.Now().Add(2 * time.Second)
	for {
		statusRequest := httptest.NewRequest(http.MethodGet, "/admin/oauth/credentials/import/jobs/"+started.Data.JobID+"?after=0", nil)
		statusContext, statusResponse := newTestContext(t, statusRequest)
		statusContext.Params = gin.Params{{Key: "id", Value: started.Data.JobID}}
		server.HandleOAuthCredentialImportJob(statusContext)
		if statusResponse.Code != http.StatusOK {
			t.Fatalf("job status=%d body=%s", statusResponse.Code, statusResponse.Body.String())
		}
		if cacheControl := statusResponse.Header().Get("Cache-Control"); cacheControl != "no-store" {
			t.Fatalf("job Cache-Control = %q, want no-store", cacheControl)
		}
		if strings.Contains(statusResponse.Body.String(), "at-job") || strings.Contains(statusResponse.Body.String(), "rt-job") {
			t.Fatalf("job response leaked credential material: %s", statusResponse.Body.String())
		}
		view := mustParseAPIResponse[oauthCredentialImportJobView](t, statusResponse.Body.Bytes()).Data
		if view.Status == oauthCredentialImportJobSucceeded {
			if view.Processed != 1 || view.Created != 1 || view.Failed != 0 || len(view.Results) != 1 || view.Next != 1 {
				t.Fatalf("completed job = %#v", view)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not complete: %#v", view)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHandleImportOAuthCredentialsAcceptsMoreThanDefaultMultipartLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	server := newTestServer(&Server{store: store, client: newAcceptedCodexImportClient()})

	const fileCount = 1506
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for i := range fileCount {
		part, err := writer.CreateFormFile("files", fmt.Sprintf("credential-%04d.json", i))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, `{}`); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import/jobs", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := importOAuthCredentialsViaJob(t, server, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	summary := mustParseAPIResponse[oauthCredentialImportSummary](t, response.Body.Bytes()).Data
	if summary.Skipped != fileCount || len(summary.Results) != fileCount {
		t.Fatalf("summary skipped=%d results=%d, want %d", summary.Skipped, len(summary.Results), fileCount)
	}
}

func TestHandleImportOAuthCredentialsRejectsUnsafeOrOversizedArchives(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name      string
		fileName  string
		archive   func(*testing.T) bytes.Buffer
		wantError string
	}{
		{
			name:     "ZIP path escape",
			fileName: "credentials.zip",
			archive: func(t *testing.T) bytes.Buffer {
				return makeCredentialZIP(t, []archiveCredentialTestEntry{{
					name: "../credential.json",
					body: `{ "type": "codex" }`,
				}})
			},
			wantError: "entry path",
		},
		{
			name:     "expanded size",
			fileName: "credentials.zip",
			archive: func(t *testing.T) bytes.Buffer {
				return makeCredentialZIP(t, []archiveCredentialTestEntry{{
					name: "ignored.bin",
					body: strings.Repeat("0", maxOAuthCredentialExpandedBytes+1),
				}})
			},
			wantError: "expanded bytes",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := newCodexAuthTestStore(t)
			server := newTestServer(&Server{store: store, client: newAcceptedCodexImportClient()})
			archive := tt.archive(t)
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			part, err := writer.CreateFormFile("files", tt.fileName)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := part.Write(archive.Bytes()); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}

			request := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import", &body)
			request.Header.Set("Content-Type", writer.FormDataContentType())
			response := importOAuthCredentialsViaJob(t, server, request)
			if response.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			result := mustParseAPIResponse[oauthCredentialImportSummary](t, response.Body.Bytes())
			if result.Data.Created != 0 || result.Data.Failed != 1 || len(result.Data.Results) != 1 {
				t.Fatalf("import summary = %#v", result.Data)
			}
			if !strings.Contains(result.Data.Results[0].Error, tt.wantError) {
				t.Fatalf("error = %q, want %q", result.Data.Results[0].Error, tt.wantError)
			}
			channels, err := store.ListConfigs(context.Background())
			if err != nil || len(channels) != 0 {
				t.Fatalf("channels = (%#v, %v), want none", channels, err)
			}
		})
	}
}

type archiveCredentialTestEntry struct {
	name string
	body string
}

func makeCredentialZIP(t *testing.T, entries []archiveCredentialTestEntry) bytes.Buffer {
	t.Helper()
	var body bytes.Buffer
	writer := zip.NewWriter(&body)
	for _, entry := range entries {
		part, err := writer.Create(entry.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, entry.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return body
}

func makeCredentialTarGz(t *testing.T, entries []archiveCredentialTestEntry) bytes.Buffer {
	t.Helper()
	var body bytes.Buffer
	gzipWriter := gzip.NewWriter(&body)
	tarWriter := tar.NewWriter(gzipWriter)
	for _, entry := range entries {
		if err := tarWriter.WriteHeader(&tar.Header{
			Name: entry.name,
			Mode: 0o600,
			Size: int64(len(entry.body)),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tarWriter, entry.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestHandleImportOAuthCredentialsRejectsInvalidOptions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	server := newTestServer(&Server{store: store})
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	tests := []struct {
		name              string
		provider          string
		priorityIncrement string
	}{
		{name: "provider", provider: "unknown", priorityIncrement: "0"},
		{name: "priority increment", provider: "auto", priorityIncrement: "30"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			if err := writer.WriteField("provider", tt.provider); err != nil {
				t.Fatal(err)
			}
			if err := writer.WriteField("priority_increment", tt.priorityIncrement); err != nil {
				t.Fatal(err)
			}
			part, err := writer.CreateFormFile("files", "credential.json")
			if err != nil {
				t.Fatal(err)
			}
			credential := fmt.Sprintf(
				`{"type":"codex","access_token":"at","refresh_token":"rt","account_id":"account","expired":%q}`,
				expiresAt,
			)
			if _, err := part.Write([]byte(credential)); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}

			request := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import", &body)
			request.Header.Set("Content-Type", writer.FormDataContentType())
			response := importOAuthCredentialsViaJob(t, server, request)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
	channels, err := store.ListConfigs(context.Background())
	if err != nil || len(channels) != 0 {
		t.Fatalf("invalid import persisted channels: (%#v, %v)", channels, err)
	}
}

func TestCodexOAuthManualCallbackCreatesDatabaseChannel(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	idToken := codexTestIDToken(t, "manual@example.com", "account-manual")
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm() error = %v", err)
		}
		if r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("code") != "manual-code" || r.Form.Get("code_verifier") == "" {
			t.Errorf("token form = %v", r.Form)
		}
		_, _ = fmt.Fprintf(w, `{"access_token":"at-manual","refresh_token":"rt-manual","id_token":%q,"expires_in":3600}`, idToken)
	}))
	defer tokenServer.Close()

	service := codexauth.NewService(tokenServer.Client())
	service.AuthorizationURL = "https://auth.example.test/authorize"
	service.TokenURL = tokenServer.URL
	manager := newCodexOAuthManager(service, store, nil)
	manager.listenAddr = "127.0.0.1:0"
	manager.timeout = 2 * time.Second
	defer manager.close()

	authURL, state, err := manager.start(oauthLoginOptions{})
	if err != nil {
		t.Fatalf("start() error = %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse auth URL: %v", err)
	}
	redirectURI := parsed.Query().Get("redirect_uri")
	server := newTestServer(&Server{codexOAuth: manager})

	invalidRequest := newJSONRequest(t, http.MethodPost, "/admin/codex/oauth/callback", map[string]any{
		"callback_url": "https://attacker.example/auth/callback?code=stolen&state=" + url.QueryEscape(state),
	})
	invalidContext, invalidResponse := newTestContext(t, invalidRequest)
	server.HandleSubmitCodexOAuthCallback(invalidContext)
	if invalidResponse.Code != http.StatusBadRequest {
		t.Fatalf("invalid callback status = %d, body=%s", invalidResponse.Code, invalidResponse.Body.String())
	}
	if status, ok := manager.status(state); !ok || status.Status != "pending" {
		t.Fatalf("invalid callback changed OAuth status = (%#v, %v)", status, ok)
	}

	callbackURL := redirectURI + "?code=manual-code&state=" + url.QueryEscape(state)
	request := newJSONRequest(t, http.MethodPost, "/admin/codex/oauth/callback", map[string]any{
		"callback_url": callbackURL,
	})
	callbackContext, response := newTestContext(t, request)
	server.HandleSubmitCodexOAuthCallback(callbackContext)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"status":"accepted"`) {
		t.Fatalf("manual callback response = %d, body=%s", response.Code, response.Body.String())
	}

	duplicateRequest := newJSONRequest(t, http.MethodPost, "/admin/codex/oauth/callback", map[string]any{
		"callback_url": callbackURL,
	})
	duplicateContext, duplicateResponse := newTestContext(t, duplicateRequest)
	server.HandleSubmitCodexOAuthCallback(duplicateContext)
	if duplicateResponse.Code == http.StatusOK {
		t.Fatalf("duplicate callback unexpectedly accepted: %s", duplicateResponse.Body.String())
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		status, ok := manager.status(state)
		if ok && status.Status == "complete" {
			break
		}
		if ok && status.Status == "error" {
			t.Fatalf("OAuth status error = %s", status.Error)
		}
		if time.Now().After(deadline) {
			t.Fatal("manual OAuth channel creation timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}

	channels, err := store.ListConfigs(context.Background())
	if err != nil || len(channels) != 1 || !channels[0].UsesCodexOAuth() {
		t.Fatalf("manual callback channels = (%#v, %v)", channels, err)
	}
}

func TestCodexOAuthCancelStopsPendingSessionAndAllowsRestart(t *testing.T) {
	store := newCodexAuthTestStore(t)
	service := codexauth.NewService(http.DefaultClient)
	service.AuthorizationURL = "https://auth.example.test/authorize"
	service.TokenURL = "https://auth.example.test/token"
	manager := newCodexOAuthManager(service, store, nil)
	manager.listenAddr = "127.0.0.1:0"
	manager.timeout = 2 * time.Second
	defer manager.close()

	authURL, state, err := manager.start(oauthLoginOptions{})
	if err != nil {
		t.Fatalf("start() error = %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse auth URL: %v", err)
	}
	callbackURL := parsed.Query().Get("redirect_uri") + "?code=cancelled-code&state=" + url.QueryEscape(state)
	server := newTestServer(&Server{codexOAuth: manager})

	request := newJSONRequest(t, http.MethodPost, "/admin/codex/oauth/cancel", map[string]any{"state": state})
	cancelContext, response := newTestContext(t, request)
	server.HandleCancelCodexOAuth(cancelContext)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"status":"cancelled"`) {
		t.Fatalf("cancel response = %d, body=%s", response.Code, response.Body.String())
	}
	status, ok := manager.status(state)
	if !ok || status.Status != "cancelled" {
		t.Fatalf("cancelled OAuth status = (%#v, %v)", status, ok)
	}
	if _, err := manager.submitCallbackURL(callbackURL); err == nil {
		t.Fatal("cancelled OAuth callback unexpectedly accepted")
	}

	_, restartedState, err := manager.start(oauthLoginOptions{})
	if err != nil {
		t.Fatalf("restart after cancel error = %v", err)
	}
	if restartedState == state {
		t.Fatalf("restarted OAuth state = %q, want a new state", restartedState)
	}
}

func TestCodexOAuthStartReplacesExistingPendingSession(t *testing.T) {
	store := newCodexAuthTestStore(t)
	service := codexauth.NewService(http.DefaultClient)
	service.AuthorizationURL = "https://auth.example.test/authorize"
	service.TokenURL = "https://auth.example.test/token"
	manager := newCodexOAuthManager(service, store, nil)
	manager.listenAddr = "127.0.0.1:0"
	manager.timeout = 2 * time.Second
	defer manager.close()

	_, firstState, err := manager.start(oauthLoginOptions{})
	if err != nil {
		t.Fatalf("first start() error = %v", err)
	}
	_, secondState, err := manager.start(oauthLoginOptions{})
	if err != nil {
		t.Fatalf("second start() error = %v", err)
	}
	if secondState == firstState {
		t.Fatalf("replacement state = %q, want a new state", secondState)
	}
	firstStatus, ok := manager.status(firstState)
	if !ok || firstStatus.Status != "cancelled" {
		t.Fatalf("replaced OAuth status = (%#v, %v)", firstStatus, ok)
	}
	secondStatus, ok := manager.status(secondState)
	if !ok || secondStatus.Status != "pending" {
		t.Fatalf("replacement OAuth status = (%#v, %v)", secondStatus, ok)
	}
}

func TestCodexOAuthCancelInterruptsTokenExchangeWithoutCreatingChannel(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	tokenStarted := make(chan struct{})
	tokenCancelled := make(chan struct{})
	releaseTokenServer := make(chan struct{})
	defer close(releaseTokenServer)
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm() error = %v", err)
		}
		close(tokenStarted)
		select {
		case <-r.Context().Done():
			close(tokenCancelled)
		case <-releaseTokenServer:
		}
	}))
	defer tokenServer.Close()

	service := codexauth.NewService(tokenServer.Client())
	service.AuthorizationURL = "https://auth.example.test/authorize"
	service.TokenURL = tokenServer.URL
	manager := newCodexOAuthManager(service, store, nil)
	manager.listenAddr = "127.0.0.1:0"
	manager.timeout = 2 * time.Second
	defer manager.close()

	authURL, state, err := manager.start(oauthLoginOptions{})
	if err != nil {
		t.Fatalf("start() error = %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse auth URL: %v", err)
	}
	callbackURL := parsed.Query().Get("redirect_uri") + "?code=in-flight-code&state=" + url.QueryEscape(state)
	if _, err := manager.submitCallbackURL(callbackURL); err != nil {
		t.Fatalf("submitCallbackURL() error = %v", err)
	}

	select {
	case <-tokenStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("token exchange did not start")
	}
	if err := manager.cancel(state); err != nil {
		t.Fatalf("cancel() error = %v", err)
	}
	select {
	case <-tokenCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("token exchange context was not cancelled")
	}

	status, ok := manager.status(state)
	if !ok || status.Status != "cancelled" {
		t.Fatalf("cancelled OAuth status = (%#v, %v)", status, ok)
	}
	channels, err := store.ListConfigs(context.Background())
	if err != nil || len(channels) != 0 {
		t.Fatalf("channels after cancellation = (%#v, %v), want none", channels, err)
	}
}

func TestImportedOAuthCredentialUpsertsSameEmail(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	now := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	first := &codexauth.Credential{
		Type: "codex", AccessToken: "at-1", RefreshToken: "rt-1", Expired: now,
		ChatGPTUserID: "user-1", AccountID: "account-1", Email: "user@example.com",
	}
	created, wasCreated, err := createOrUpdateCodexChannel(context.Background(), store, first, "")
	if err != nil || !wasCreated {
		t.Fatalf("first import = (%#v, %v, %v)", created, wasCreated, err)
	}
	legacy := created.Clone()
	legacy.ModelEntries = []model.ModelEntry{{Model: "gpt-5"}}
	if _, err := store.UpdateConfig(context.Background(), created.ID, legacy); err != nil {
		t.Fatalf("prepare legacy wildcard channel: %v", err)
	}
	second := &codexauth.Credential{
		Type: "codex", AccessToken: "at-2", RefreshToken: "rt-2", Expired: now,
		ChatGPTUserID: first.ChatGPTUserID, AccountID: "renamed-account", Email: "user@example.com",
	}
	updated, wasCreated, err := createOrUpdateCodexChannel(context.Background(), store, second, "")
	if err != nil || wasCreated {
		t.Fatalf("second import = (%#v, %v, %v)", updated, wasCreated, err)
	}
	if updated.ID != created.ID || !strings.Contains(updated.OAuthCredential, `"access_token":"at-2"`) {
		t.Fatalf("updated channel = %#v", updated)
	}
	if got := updated.GetModels(); !slices.Equal(got, []string{"gpt-5"}) {
		t.Fatalf("reimported channel models = %v, want gpt-5 preserved", got)
	}
	channels, err := store.ListConfigs(context.Background())
	if err != nil || len(channels) != 1 {
		t.Fatalf("ListConfigs() = (%d, %v), want one channel", len(channels), err)
	}
}

func TestCodexReauthorizationMigratesLegacyEmailIdentity(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	create := func(name, email, accountID, accessToken string) *model.Config {
		t.Helper()
		credential := &codexauth.Credential{
			Type: codexauth.ChannelType, AccessToken: accessToken, RefreshToken: "rt-" + accessToken,
			Expired: expiresAt, AccountID: accountID, Email: email, PlanType: "plus",
		}
		payload, err := credential.JSON()
		if err != nil {
			t.Fatal(err)
		}
		channel, err := store.CreateConfig(context.Background(), newCodexOAuthChannel(name, payload, credential.PlanType))
		if err != nil {
			t.Fatal(err)
		}
		return channel
	}
	accountFallback := create("Codex-legacy", "", "shared-workspace", "at-legacy-old")
	emailMatch := create("Codex-caidaoli+2@gmail.com", "caidaoli+2@gmail.com", "old-plus-2-account", "at-plus-2-old")
	reauthorized := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-plus-2-new", RefreshToken: "rt-plus-2-new",
		Expired: expiresAt, ChatGPTUserID: "user-plus-2", AccountID: "shared-workspace",
		Email: "caidaoli+2@gmail.com", PlanType: "plus",
	}

	updated, wasCreated, err := createOrUpdateCodexChannel(context.Background(), store, reauthorized, "")
	if err != nil || wasCreated || updated.ID != emailMatch.ID {
		t.Fatalf("reauthorization = (%#v, %v, %v), want channel %d", updated, wasCreated, err, emailMatch.ID)
	}
	updatedCredential, err := codexauth.ParseCredential([]byte(updated.OAuthCredential))
	if err != nil || updatedCredential.ChatGPTUserID != reauthorized.ChatGPTUserID {
		t.Fatalf("migrated credential = (%#v, %v)", updatedCredential, err)
	}
	persistedFallback, err := store.GetConfig(context.Background(), accountFallback.ID)
	if err != nil {
		t.Fatal(err)
	}
	fallbackCredential, err := codexauth.ParseCredential([]byte(persistedFallback.OAuthCredential))
	if err != nil || fallbackCredential.AccessToken != "at-legacy-old" {
		t.Fatalf("account fallback was overwritten = (%#v, %v)", fallbackCredential, err)
	}
}

func TestCodexOAuthCreatesChannelForDifferentUserInSameAccount(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	existing := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-plus-2", RefreshToken: "rt-plus-2",
		Expired: expiresAt, ChatGPTUserID: "user-plus-2", AccountID: "shared-workspace",
		Email: "caidaoli+2@gmail.com", PlanType: "plus",
	}
	existingJSON, err := existing.JSON()
	if err != nil {
		t.Fatal(err)
	}
	plusTwo, err := store.CreateConfig(
		context.Background(),
		newCodexOAuthChannel("Codex-caidaoli+2@gmail.com", existingJSON, existing.PlanType),
	)
	if err != nil {
		t.Fatal(err)
	}
	plusFour := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-plus-4", RefreshToken: "rt-plus-4",
		Expired: expiresAt, ChatGPTUserID: "user-plus-4", AccountID: existing.AccountID,
		Email: "caidaoli+4@gmail.com", PlanType: "team",
	}

	created, wasCreated, err := createOrUpdateCodexChannel(context.Background(), store, plusFour, "")
	if err != nil || !wasCreated || created.ID == plusTwo.ID || created.Name != "Codex-caidaoli+4@gmail.com" {
		t.Fatalf("shared-account authorization = (%#v, %v, %v)", created, wasCreated, err)
	}
	persistedPlusTwo, err := store.GetConfig(context.Background(), plusTwo.ID)
	if err != nil {
		t.Fatal(err)
	}
	plusTwoCredential, err := codexauth.ParseCredential([]byte(persistedPlusTwo.OAuthCredential))
	if err != nil || plusTwoCredential.Email != "caidaoli+2@gmail.com" || plusTwoCredential.AccessToken != "at-plus-2" {
		t.Fatalf("existing +2 channel was overwritten = (%#v, %v)", plusTwoCredential, err)
	}
	configs, err := store.ListConfigs(context.Background())
	if err != nil || len(configs) != 2 {
		t.Fatalf("channels after shared-account authorization = (%d, %v), want 2", len(configs), err)
	}
}

func TestCodexOAuthDoesNotOverwriteDifferentUserWithSameEmail(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	first := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-first", RefreshToken: "rt-first",
		Expired: expiresAt, ChatGPTUserID: "user-first", AccountID: "shared-workspace",
		Email: "shared@example.com", PlanType: "team",
	}
	firstChannel, wasCreated, err := createOrUpdateCodexChannel(context.Background(), store, first, "")
	if err != nil || !wasCreated {
		t.Fatalf("first authorization = (%#v, %v, %v)", firstChannel, wasCreated, err)
	}
	second := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-second", RefreshToken: "rt-second",
		Expired: expiresAt, ChatGPTUserID: "user-second", AccountID: first.AccountID,
		Email: first.Email, PlanType: first.PlanType,
	}
	secondChannel, wasCreated, err := createOrUpdateCodexChannel(context.Background(), store, second, "")
	if err != nil || !wasCreated || secondChannel.ID == firstChannel.ID {
		t.Fatalf("second authorization = (%#v, %v, %v)", secondChannel, wasCreated, err)
	}
	persistedFirst, err := store.GetConfig(context.Background(), firstChannel.ID)
	if err != nil {
		t.Fatal(err)
	}
	firstCredential, err := codexauth.ParseCredential([]byte(persistedFirst.OAuthCredential))
	if err != nil || firstCredential.AccessToken != first.AccessToken {
		t.Fatalf("first user credential was overwritten = (%#v, %v)", firstCredential, err)
	}
}

func TestCodexOAuthDoesNotOverwriteUserWhenIncomingUserIDIsMissing(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	existing := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-existing", RefreshToken: "rt-existing",
		Expired: expiresAt, ChatGPTUserID: "user-existing", AccountID: "shared-workspace",
		Email: "shared@example.com", PlanType: "team",
	}
	existingChannel, wasCreated, err := createOrUpdateCodexChannel(context.Background(), store, existing, "")
	if err != nil || !wasCreated {
		t.Fatalf("existing authorization = (%#v, %v, %v)", existingChannel, wasCreated, err)
	}
	incoming := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-incoming", RefreshToken: "rt-incoming",
		Expired: expiresAt, AccountID: existing.AccountID, Email: existing.Email, PlanType: existing.PlanType,
	}
	incomingChannel, wasCreated, err := createOrUpdateCodexChannel(context.Background(), store, incoming, "")
	if err != nil || !wasCreated || incomingChannel.ID == existingChannel.ID {
		t.Fatalf("missing-user-id authorization = (%#v, %v, %v)", incomingChannel, wasCreated, err)
	}
	persistedExisting, err := store.GetConfig(context.Background(), existingChannel.ID)
	if err != nil {
		t.Fatal(err)
	}
	existingCredential, err := codexauth.ParseCredential([]byte(persistedExisting.OAuthCredential))
	if err != nil || existingCredential.AccessToken != existing.AccessToken ||
		existingCredential.ChatGPTUserID != existing.ChatGPTUserID {
		t.Fatalf("existing credential was overwritten = (%#v, %v)", existingCredential, err)
	}
}

func TestCodexOAuthDoesNotUseAccountIDAsUserIdentity(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	initial := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-initial", RefreshToken: "rt-initial",
		Expired: expiresAt, ChatGPTUserID: "user-initial", AccountID: "shared-workspace",
		Email: "initial@example.com", PlanType: "plus",
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, initial, "")
	if err != nil {
		t.Fatal(err)
	}
	withoutUserIdentity := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-without-identity", RefreshToken: "rt-without-identity",
		Expired: expiresAt, AccountID: initial.AccountID, PlanType: initial.PlanType,
	}
	created, wasCreated, err := createOrUpdateCodexChannel(context.Background(), store, withoutUserIdentity, "")
	if err != nil || !wasCreated || created.ID == channel.ID {
		t.Fatalf("shared account authorization = (%#v, %v, %v)", created, wasCreated, err)
	}
	persistedChannel, err := store.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := codexauth.ParseCredential([]byte(persistedChannel.OAuthCredential))
	if err != nil || persisted.AccessToken != initial.AccessToken {
		t.Fatalf("existing credential was overwritten = (%#v, %v)", persisted, err)
	}
	configs, err := store.ListConfigs(context.Background())
	if err != nil || len(configs) != 2 {
		t.Fatalf("channels after shared account authorization = (%d, %v), want 2", len(configs), err)
	}
}

func TestCodexReauthorizationMatchesUserIDAfterEmailChanges(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	create := func(name, userID, email, accountID, accessToken string) *model.Config {
		t.Helper()
		credential := &codexauth.Credential{
			Type: codexauth.ChannelType, AccessToken: accessToken, RefreshToken: "rt-" + accessToken,
			Expired: expiresAt, ChatGPTUserID: userID, AccountID: accountID, Email: email, PlanType: "plus",
		}
		payload, err := credential.JSON()
		if err != nil {
			t.Fatal(err)
		}
		channel, err := store.CreateConfig(context.Background(), newCodexOAuthChannel(name, payload, credential.PlanType))
		if err != nil {
			t.Fatal(err)
		}
		return channel
	}
	plusFour := create("Codex-caidaoli+4@gmail.com", "user-plus-4", "caidaoli+4@gmail.com", "shared-workspace", "at-plus-4-old")
	plusTwo := create("Codex-caidaoli+2@gmail.com", "user-plus-2", "caidaoli+2@gmail.com", "old-plus-2-account", "at-plus-2-old")
	reauthorized := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-plus-2-new", RefreshToken: "rt-plus-2-new",
		Expired: expiresAt, ChatGPTUserID: "user-plus-2", AccountID: "shared-workspace",
		Email: "renamed-plus-2@example.com", PlanType: "plus",
	}

	updated, wasCreated, err := createOrUpdateCodexChannel(context.Background(), store, reauthorized, "")
	if err != nil || wasCreated || updated.ID != plusTwo.ID {
		t.Fatalf("reauthorization = (%#v, %v, %v), want channel %d", updated, wasCreated, err, plusTwo.ID)
	}
	persistedPlusTwo, err := codexauth.ParseCredential([]byte(updated.OAuthCredential))
	if err != nil || persistedPlusTwo.AccessToken != "at-plus-2-new" {
		t.Fatalf("+2 credential = (%#v, %v)", persistedPlusTwo, err)
	}
	persistedPlusFour, err := store.GetConfig(context.Background(), plusFour.ID)
	if err != nil {
		t.Fatal(err)
	}
	plusFourCredential, err := codexauth.ParseCredential([]byte(persistedPlusFour.OAuthCredential))
	if err != nil || plusFourCredential.AccessToken != "at-plus-4-old" {
		t.Fatalf("+4 credential was overwritten = (%#v, %v)", plusFourCredential, err)
	}
}

func TestCodexReauthorizationRetriesConcurrentRuntimeMetadataUpdate(t *testing.T) {
	t.Parallel()
	baseStore := newCodexAuthTestStore(t)
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	initial := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-old", RefreshToken: "rt-old", Expired: expiresAt,
		ChatGPTUserID: "user-reauthorize", AccountID: "account-reauthorize",
		Email: "reauthorize@example.com", PlanType: "plus",
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), baseStore, initial, "")
	if err != nil {
		t.Fatal(err)
	}
	sampledAt := time.Now().UTC().Format(time.RFC3339Nano)
	winner := cloneCodexCredential(initial)
	winner.PassiveUsage = &codexauth.PassiveUsage{
		SampledAt: sampledAt,
		Windows: []codexauth.PassiveUsageWindow{{
			Scope: "codex", LimitName: "codex", Kind: "primary", UsedPercent: 25,
			LimitWindowSeconds: 604800, ResetAt: time.Now().Add(7 * 24 * time.Hour).Unix(), SampledAt: sampledAt,
		}},
	}
	winner.OAuthUsage = json.RawMessage(`{"provider":"codex","windows":[]}`)
	winner.QuotaCostUsage = testQuotaCostUsage(7500)
	winnerJSON, err := winner.JSON()
	if err != nil {
		t.Fatal(err)
	}
	store := &concurrentOAuthWinnerStore{
		Store: baseStore, authType: model.AuthTypeCodexOAuth, winnerJSON: winnerJSON,
	}
	reauthorized := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-new", RefreshToken: "rt-new", Expired: expiresAt,
		ChatGPTUserID: initial.ChatGPTUserID, AccountID: initial.AccountID,
		Email: initial.Email, PlanType: initial.PlanType,
	}

	updated, wasCreated, err := createOrUpdateCodexChannel(context.Background(), store, reauthorized, "")
	if err != nil || wasCreated || updated.ID != channel.ID {
		t.Fatalf("reauthorization = (%#v, %v, %v)", updated, wasCreated, err)
	}
	persisted, err := codexauth.ParseCredential([]byte(updated.OAuthCredential))
	if err != nil {
		t.Fatal(err)
	}
	if persisted.AccessToken != "at-new" || persisted.RefreshToken != "rt-new" {
		t.Fatalf("reauthorization kept stale secrets: %#v", persisted)
	}
	if persisted.PassiveUsage == nil || len(persisted.PassiveUsage.Windows) != 1 ||
		persisted.PassiveUsage.Windows[0].UsedPercent != 25 ||
		!bytes.Equal(persisted.OAuthUsage, winner.OAuthUsage) ||
		oauthcost.Find(persisted.QuotaCostUsage, "codex|secondary") == nil ||
		quotaCostMarker(persisted.QuotaCostUsage, "codex|secondary") != 7500 {
		t.Fatalf("reauthorization lost runtime metadata: %#v", persisted)
	}
}

func TestImportedOAuthCredentialPreservesModelsOnPlanChange(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	plus := &codexauth.Credential{
		Type: "codex", AccessToken: "at-plus", RefreshToken: "rt-plus", Expired: expiresAt,
		ChatGPTUserID: "user-plan", AccountID: "account-plan", Email: "plan@example.com", PlanType: "plus",
	}
	created, wasCreated, err := createOrUpdateCodexChannel(context.Background(), store, plus, "")
	if err != nil || !wasCreated {
		t.Fatalf("plus import = (%#v, %v, %v)", created, wasCreated, err)
	}

	free := &codexauth.Credential{
		Type: "codex", AccessToken: "at-free", RefreshToken: "rt-free", Expired: expiresAt,
		ChatGPTUserID: plus.ChatGPTUserID, AccountID: "account-plan", Email: "plan@example.com", PlanType: "free",
	}
	updated, wasCreated, err := createOrUpdateCodexChannel(context.Background(), store, free, "")
	if err != nil || wasCreated {
		t.Fatalf("free reimport = (%#v, %v, %v)", updated, wasCreated, err)
	}
	want := append([]string(nil), created.GetModels()...)
	if got := updated.GetModels(); !slices.Equal(got, want) {
		t.Fatalf("free channel models = %v, want %v", got, want)
	}
}

func TestReauthorizationStartsQuotaEpochOnIdentityChange(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	ctx := context.Background()
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	window := func(marker int64) *oauthcost.Usage {
		startedAt := time.Now().Add(-7 * 24 * time.Hour).Unix()
		return &oauthcost.Usage{Windows: []*oauthcost.Window{{
			Key: "codex|primary", Family: oauthcost.FamilyCodex, WindowSeconds: 2592000,
			StartedAt:   startedAt,
			ResetAt:     time.Now().Add(23 * 24 * time.Hour).Unix(),
			CountFromAt: startedAt + marker,
		}}}
	}
	credential := func(suffix, accountID, planType string) *codexauth.Credential {
		return &codexauth.Credential{
			Type: "codex", AccessToken: "at-" + suffix, RefreshToken: "rt-" + suffix, Expired: expiresAt,
			ChatGPTUserID: "user-plan-change", AccountID: accountID,
			Email: "plan-change@example.com", PlanType: planType,
		}
	}
	reauthorize := func(next *codexauth.Credential) (*codexauth.Credential, int64, int64) {
		t.Helper()
		before := time.Now().Unix()
		updated, wasCreated, err := createOrUpdateCodexChannel(ctx, store, next, "")
		after := time.Now().Unix()
		if err != nil || wasCreated {
			t.Fatalf("reauthorization = (%#v, %v, %v)", updated, wasCreated, err)
		}
		parsed, err := codexauth.ParseCredential([]byte(updated.OAuthCredential))
		if err != nil {
			t.Fatalf("parse updated credential: %v", err)
		}
		return parsed, before, after
	}
	assertNewEpoch := func(got *codexauth.Credential, wantIdentity string, before, after int64) {
		t.Helper()
		usage := got.QuotaCostUsage
		if usage == nil || usage.Identity != wantIdentity || usage.EpochAt < before || usage.EpochAt > after || len(usage.Windows) != 0 {
			t.Fatalf("quota cost usage = %#v, want fresh epoch for %q within [%d, %d]", usage, wantIdentity, before, after)
		}
		if got.PassiveUsage != nil || len(got.OAuthUsage) != 0 {
			t.Fatalf("old quota snapshots survived the new epoch: passive=%#v oauth_usage=%s", got.PassiveUsage, got.OAuthUsage)
		}
	}
	injectCost := func(channelID int64, cost int64) {
		t.Helper()
		channel, err := store.GetConfig(ctx, channelID)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := codexauth.ParseCredential([]byte(channel.OAuthCredential))
		if err != nil {
			t.Fatal(err)
		}
		stored.QuotaCostUsage = window(cost)
		storedJSON, err := stored.JSON()
		if err != nil {
			t.Fatal(err)
		}
		swapped, err := store.CompareAndSwapOAuthCredential(ctx, channelID, model.AuthTypeCodexOAuth, channel.OAuthCredential, storedJSON)
		if err != nil || !swapped {
			t.Fatalf("inject quota cost = (%v, %v)", swapped, err)
		}
	}

	team := credential("team", "account-plan-change", "team")
	team.QuotaCostUsage = window(351)
	created, wasCreated, err := createOrUpdateCodexChannel(ctx, store, team, "")
	if err != nil || !wasCreated {
		t.Fatalf("team import = (%#v, %v, %v)", created, wasCreated, err)
	}

	// team→free：套餐变了，旧成本对着另一份上游额度，开新纪元。
	free := credential("free", "account-plan-change", "free")
	got, before, after := reauthorize(free)
	if got.AccessToken != free.AccessToken || got.RefreshToken != free.RefreshToken || got.PlanType != free.PlanType {
		t.Fatalf("free reauthorization did not persist the new credential: %#v", got)
	}
	assertNewEpoch(got, "account-plan-change|free", before, after)

	// 同一身份重新授权：原样继承累计成本（注入的旧格式状态由 Normalize 补记身份）。
	injectCost(created.ID, 5000)
	got, _, _ = reauthorize(credential("free2", "account-plan-change", "free"))
	if got.QuotaCostUsage == nil || got.QuotaCostUsage.Identity != "account-plan-change|free" ||
		len(got.QuotaCostUsage.Windows) != 1 || quotaCostMarker(got.QuotaCostUsage, "codex|primary") != 5000 {
		t.Fatalf("same-identity reauthorization changed quota cost: %#v", got.QuotaCostUsage)
	}

	// free→business：再次开新纪元。
	got, before, after = reauthorize(credential("business", "account-plan-change", "business"))
	assertNewEpoch(got, "account-plan-change|business", before, after)

	// 同一用户换 account_id（例如换团队席位）：账号变了，同样开新纪元。
	injectCost(created.ID, 7000)
	got, before, after = reauthorize(credential("seat", "account-plan-change-2", "business"))
	assertNewEpoch(got, "account-plan-change-2|business", before, after)
}

/**
 * @brief 验证 Codex 凭证导入按订阅计划暴露可用模型
 * @param t 测试上下文
 */
func TestImportedOAuthCredentialModelsFollowPlanType(t *testing.T) {
	t.Parallel()
	tests := []struct {
		plan              string
		paidModelsAllowed bool
	}{
		{plan: "free", paidModelsAllowed: false},
		{plan: "team", paidModelsAllowed: true},
		{plan: "business", paidModelsAllowed: true},
		{plan: "go", paidModelsAllowed: true},
		{plan: "plus", paidModelsAllowed: true},
		{plan: "pro", paidModelsAllowed: true},
		{plan: "enterprise", paidModelsAllowed: true},
		{plan: "", paidModelsAllowed: true},
	}
	for _, tt := range tests {
		t.Run(tt.plan, func(t *testing.T) {
			store := newCodexAuthTestStore(t)
			credential := &codexauth.Credential{
				Type: "codex", AccessToken: "at", RefreshToken: "rt", PlanType: tt.plan,
				Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), AccountID: "account-" + tt.plan,
			}
			channel, created, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
			if err != nil || !created {
				t.Fatalf("create channel = (%#v, %v, %v)", channel, created, err)
			}
			if channel.SupportsModel("gpt-5.5") {
				t.Fatalf("plan %q includes retired model gpt-5.5", tt.plan)
			}
			for _, name := range []string{"gpt-6.3-astra", "gpt-6-astra", "gpt-6-sol", "gpt-5.6-sol", "gpt-image-2", "gpt-image-2.5", "gpt-image-2.6", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst"} {
				if channel.SupportsModel(name) != tt.paidModelsAllowed {
					t.Fatalf("plan %q allows %q = %v, want %v", tt.plan, name, channel.SupportsModel(name), tt.paidModelsAllowed)
				}
			}
			if !channel.SupportsModel("gpt-6-luna") {
				t.Fatalf("plan %q does not allow gpt-6-luna", tt.plan)
			}
		})
	}
}

func TestHandleImportCodexCredentialCreatesSkipsAndReportsFilesWithoutLeakingTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	server := newTestServer(&Server{store: store, client: newAcceptedCodexImportClient()})
	expiresAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	existing, _, err := createOrUpdateCodexChannel(context.Background(), store, &codexauth.Credential{
		Type: "codex", AccessToken: "at-existing", RefreshToken: "rt-existing", Expired: expiresAt,
		AccountID: "account-existing", Email: "duplicate@example.com",
	}, "")
	if err != nil {
		t.Fatalf("create existing Codex channel: %v", err)
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	files := []struct {
		name string
		body string
	}{
		{
			name: "duplicate.json",
			body: fmt.Sprintf(
				`{"type":"codex","access_token":"at-must-not-overwrite","refresh_token":"rt-must-not-overwrite","account_id":"account-existing","email":"duplicate@example.com","expired":%q}`,
				expiresAt,
			),
		},
		{
			name: "new.json",
			body: fmt.Sprintf(
				`{"type":"codex","access_token":"at-import-secret","refresh_token":"rt-import-secret","account_id":"account-import","email":"new@example.com","expired":%q}`,
				expiresAt,
			),
		},
		{name: "broken.json", body: `{"type":"codex"`},
	}
	for _, file := range files {
		part, partErr := writer.CreateFormFile("files", file.name)
		if partErr != nil {
			t.Fatalf("CreateFormFile(%q) error = %v", file.name, partErr)
		}
		if _, writeErr := part.Write([]byte(file.body)); writeErr != nil {
			t.Fatalf("write multipart credential %q: %v", file.name, writeErr)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	request := httptest.NewRequest(http.MethodPost, "/admin/oauth/credentials/import/jobs", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := importOAuthCredentialsViaJob(t, server, request)
	if response.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), "at-import-secret") || strings.Contains(response.Body.String(), "rt-import-secret") ||
		strings.Contains(response.Body.String(), "at-must-not-overwrite") || strings.Contains(response.Body.String(), "rt-must-not-overwrite") {
		t.Fatalf("import response leaked credential: %s", response.Body.String())
	}
	var payload struct {
		Success bool `json:"success"`
		Data    struct {
			Created int `json:"created"`
			Skipped int `json:"skipped"`
			Failed  int `json:"failed"`
			Results []struct {
				FileName    string `json:"file_name"`
				ChannelName string `json:"channel_name,omitempty"`
				Status      string `json:"status"`
				Error       string `json:"error,omitempty"`
			} `json:"results"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode import response: %v", err)
	}
	if !payload.Success || payload.Data.Created != 1 || payload.Data.Skipped != 1 || payload.Data.Failed != 1 || len(payload.Data.Results) != 3 {
		t.Fatalf("import response = %#v", payload)
	}
	channels, err := store.ListConfigs(context.Background())
	if err != nil || len(channels) != 2 {
		t.Fatalf("persisted channels = (%#v, %v)", channels, err)
	}
	persistedExisting, err := store.GetConfig(context.Background(), existing.ID)
	if err != nil {
		t.Fatalf("get existing channel: %v", err)
	}
	if !strings.Contains(persistedExisting.OAuthCredential, `"access_token":"at-existing"`) ||
		strings.Contains(persistedExisting.OAuthCredential, "must-not-overwrite") {
		t.Fatalf("duplicate import overwrote existing channel")
	}
	var created *model.Config
	for _, channel := range channels {
		if channel.Name == "Codex-new@example.com" {
			created = channel
			break
		}
	}
	if created == nil || !created.UsesCodexOAuth() {
		t.Fatalf("new Codex channel was not created: %#v", channels)
	}
}

func TestHandleChannelEditorExposesOAuthCredentialOnlyInEditorData(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	credential := &codexauth.Credential{
		Type:         "codex",
		IDToken:      codexTestIDTokenForPlan(t, "editor@example.com", "account-editor", "plus"),
		AccessToken:  "at-editor-secret",
		RefreshToken: "rt-editor-secret",
		Expired:      time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		AccountID:    "account-editor",
		Email:        "editor@example.com",
		PlanType:     "plus",
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatalf("createOrUpdateCodexChannel() error = %v", err)
	}
	path := fmt.Sprintf("/admin/channels/%d/editor", channel.ID)
	c, w := newTestContext(t, newRequest(http.MethodGet, path, nil))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", channel.ID)}}

	server.HandleChannelEditor(c)

	if w.Code != http.StatusOK {
		t.Fatalf("editor status=%d body=%s", w.Code, w.Body.String())
	}
	resp := mustParseAPIResponse[struct {
		Keys                []*model.APIKey        `json:"keys"`
		OAuthCredential     json.RawMessage        `json:"oauth_credential"`
		OAuthCredentialInfo *codexauth.IDTokenInfo `json:"oauth_credential_info"`
		Channel             struct {
			CodexPlanType                string     `json:"codex_plan_type"`
			CodexSubscriptionActiveUntil *time.Time `json:"codex_subscription_active_until"`
		} `json:"channel"`
	}](t, w.Body.Bytes())
	if len(resp.Data.Keys) != 1 || resp.Data.Keys[0].APIKey != util.MaskAPIKey("at-editor-secret") || resp.Data.Keys[0].CostMultiplier != channel.CostMultiplier {
		t.Fatalf("editor keys = %#v, want masked AT and current multiplier", resp.Data.Keys)
	}
	var exposed codexauth.Credential
	if err := json.Unmarshal(resp.Data.OAuthCredential, &exposed); err != nil {
		t.Fatalf("decode editor credential: %v; raw=%s", err, resp.Data.OAuthCredential)
	}
	if exposed.AccessToken != credential.AccessToken || exposed.RefreshToken != credential.RefreshToken || exposed.AccountID != credential.AccountID {
		t.Fatalf("editor credential = %#v", exposed)
	}
	if resp.Data.OAuthCredentialInfo == nil || resp.Data.OAuthCredentialInfo.ChatGPTAccountID != "account-editor" ||
		resp.Data.OAuthCredentialInfo.ChatGPTSubscriptionActiveStart != codexTestSubscriptionActiveStart ||
		resp.Data.OAuthCredentialInfo.ChatGPTSubscriptionActiveUntil != codexTestSubscriptionActiveUntil ||
		resp.Data.OAuthCredentialInfo.PlanType != "plus" {
		t.Fatalf("editor decoded credential info = %#v", resp.Data.OAuthCredentialInfo)
	}
	if resp.Data.Channel.CodexPlanType != "plus" {
		t.Fatalf("editor channel plan type = %q, want plus", resp.Data.Channel.CodexPlanType)
	}
	wantUntil, err := time.Parse(time.RFC3339, codexTestSubscriptionActiveUntil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Data.Channel.CodexSubscriptionActiveUntil == nil ||
		!resp.Data.Channel.CodexSubscriptionActiveUntil.Equal(wantUntil) {
		t.Fatalf("editor subscription until = %v, want %v", resp.Data.Channel.CodexSubscriptionActiveUntil, wantUntil)
	}

	listContext, listResponse := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
	server.HandleChannels(listContext)
	list := mustParseAPIResponse[[]ChannelWithCooldown](t, listResponse.Body.Bytes())
	if len(list.Data) != 1 || list.Data[0].CodexPlanType != "plus" {
		t.Fatalf("channel list plan type = %#v, want plus", list.Data)
	}
	if list.Data[0].CodexSubscriptionActiveUntil == nil ||
		!list.Data[0].CodexSubscriptionActiveUntil.Equal(wantUntil) {
		t.Fatalf("channel list subscription until = %v, want %v", list.Data[0].CodexSubscriptionActiveUntil, wantUntil)
	}
	if strings.Contains(listResponse.Body.String(), "at-editor-secret") || strings.Contains(listResponse.Body.String(), "rt-editor-secret") {
		t.Fatalf("channel list leaked Codex credential: %s", listResponse.Body.String())
	}

	detailPath := fmt.Sprintf("/admin/channels/%d", channel.ID)
	detailContext, detailResponse := newTestContext(t, newRequest(http.MethodGet, detailPath, nil))
	detailContext.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", channel.ID)}}
	server.HandleChannelByID(detailContext)
	if strings.Contains(detailResponse.Body.String(), "at-editor-secret") || strings.Contains(detailResponse.Body.String(), "rt-editor-secret") {
		t.Fatalf("ordinary channel response leaked Codex credential: %s", detailResponse.Body.String())
	}
}

func TestCodexChannelKeyMutationEndpointsAreReadOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newCodexAuthTestStore(t)
	credential := &codexauth.Credential{
		Type: "codex", AccessToken: "at", RefreshToken: "rt",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), AccountID: "account-read-only", PlanType: "free",
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatalf("createOrUpdateCodexChannel() error = %v", err)
	}
	server := newTestServer(&Server{store: store})
	engine := gin.New()
	engine.PUT("/channels/:id", server.HandleChannelByID)
	engine.DELETE("/channels/:id/keys/:keyIndex", server.HandleDeleteAPIKey)

	update := fmt.Sprintf(`{"name":%q,"auth_type":"codex_oauth","urls":[{"url":%q,"exact":true,"protocols":["codex"]}],"api_key":"forbidden","models":[{"model":"gpt-5"}],"enabled":true,"websockets":true}`, channel.Name, codexUpstreamURL)
	updateRequest := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/channels/%d", channel.ID), strings.NewReader(update))
	updateRequest.Header.Set("Content-Type", "application/json")
	updateResponse := httptest.NewRecorder()
	engine.ServeHTTP(updateResponse, updateRequest)
	if updateResponse.Code != http.StatusConflict {
		t.Fatalf("key update status=%d body=%s", updateResponse.Code, updateResponse.Body.String())
	}

	deleteResponse := httptest.NewRecorder()
	engine.ServeHTTP(deleteResponse, httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/channels/%d/keys/0", channel.ID), nil))
	if deleteResponse.Code != http.StatusConflict {
		t.Fatalf("key delete status=%d body=%s", deleteResponse.Code, deleteResponse.Body.String())
	}

	submittedModels := append([]model.ModelEntry(nil), channel.ModelEntries...)
	submittedModels = append(submittedModels, model.ModelEntry{Model: "gpt-5.4"})
	allowedUpdate, err := json.Marshal(map[string]any{
		"name":                    "codex-renamed",
		"auth_type":               model.AuthTypeCodexOAuth,
		"urls":                    channel.URLs,
		"api_key":                 "",
		"api_keys":                []ChannelAPIKeyRequest{},
		"models":                  submittedModels,
		"enabled":                 true,
		"websockets":              true,
		"protocol_transform_mode": model.ProtocolTransformModeAuto,
	})
	if err != nil {
		t.Fatalf("marshal allowed update: %v", err)
	}
	allowedRequest := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/channels/%d", channel.ID), bytes.NewReader(allowedUpdate))
	allowedRequest.Header.Set("Content-Type", "application/json")
	allowedResponse := httptest.NewRecorder()
	engine.ServeHTTP(allowedResponse, allowedRequest)
	if allowedResponse.Code != http.StatusOK {
		t.Fatalf("allowed update status=%d body=%s", allowedResponse.Code, allowedResponse.Body.String())
	}
	persisted, err := store.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatalf("GetConfig() after allowed update error = %v", err)
	}
	if persisted.Name != "codex-renamed" || persisted.OAuthCredential != channel.OAuthCredential {
		t.Fatalf("allowed update changed credential or missed name: %#v", persisted)
	}
	if !persisted.SupportsModel("gpt-5.4") {
		t.Fatalf("manual model was removed: %v", persisted.GetModels())
	}
	keys, err := store.GetAPIKeys(context.Background(), channel.ID)
	if err != nil || len(keys) != 0 {
		t.Fatalf("Codex API keys after allowed update = (%#v, %v)", keys, err)
	}
}

func TestOAuthCredentialRefreshIsSingleflightAndPersistsToDatabase(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	credential := &codexauth.Credential{
		Type: "codex", AccessToken: "at-old", RefreshToken: "rt-old",
		Expired: time.Now().UTC().Add(time.Minute).Format(time.RFC3339), AccountID: "account-refresh", PlanType: "plus",
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatalf("createOrUpdateCodexChannel() error = %v", err)
	}

	var refreshCount atomic.Int32
	freeIDToken := codexTestIDTokenForPlan(t, "refresh@example.com", "account-refresh", "free")
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCount.Add(1)
		if err := parseTokenRequestForm(r); err != nil {
			t.Errorf("ParseForm() error = %v", err)
		}
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "rt-old" {
			t.Errorf("refresh form = %v", r.Form)
		}
		_, _ = fmt.Fprintf(w, `{"access_token":"at-new","refresh_token":"rt-new","id_token":%q,"expires_in":604800}`, freeIDToken)
	}))
	defer tokenServer.Close()

	service := codexauth.NewService(tokenServer.Client())
	service.TokenURL = tokenServer.URL
	manager := newCodexCredentialManager(service, store, nil, nil)
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan *codexauth.Credential, 16)
	errs := make(chan error, 16)
	for range 16 {
		wg.Go(func() {
			<-start
			got, getErr := manager.credential(context.Background(), channel, false)
			results <- got
			errs <- getErr
		})
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	for getErr := range errs {
		if getErr != nil {
			t.Fatalf("credential() error = %v", getErr)
		}
	}
	for got := range results {
		if got == nil || got.AccessToken != "at-new" || got.RefreshToken != "rt-new" {
			t.Fatalf("credential() = %#v", got)
		}
	}
	if got := refreshCount.Load(); got != 1 {
		t.Fatalf("refresh requests = %d, want 1", got)
	}
	persisted, err := store.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatalf("GetConfig() error = %v", err)
	}
	persistedCredential, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil {
		t.Fatalf("ParseCredential() persisted refresh error = %v", err)
	}
	if persistedCredential.AccessToken != "at-new" || persistedCredential.RefreshToken != "rt-new" ||
		persistedCredential.IDToken != freeIDToken {
		t.Fatalf("persisted refreshed credential = %#v", persistedCredential)
	}
	if got, want := persisted.GetModels(), channel.GetModels(); !slices.Equal(got, want) {
		t.Fatalf("refreshed channel models = %v, want %v", got, want)
	}
}

/**
 * @brief 验证不确定刷新保留 access token 供实际验证，不会在 401 或到期后重放 grant
 * @param t 测试上下文
 */
func TestCodexUnknownRefreshRetainsAccessWithoutReplayingGrant(t *testing.T) {
	t.Parallel()
	start := time.Now().UTC()
	store := newCodexAuthTestStore(t)
	credential := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-old", RefreshToken: "rt-old",
		Expired: start.Add(2 * time.Minute).Format(time.RFC3339), AccountID: "account-backoff", PlanType: "plus",
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatalf("createOrUpdateCodexChannel() error = %v", err)
	}
	var refreshCount atomic.Int32
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		refreshCount.Add(1)
		http.Error(w, `{"error":"temporarily_unavailable"}`, http.StatusServiceUnavailable)
	}))
	defer tokenServer.Close()
	service := codexauth.NewService(tokenServer.Client())
	service.TokenURL = tokenServer.URL
	manager := newCodexCredentialManager(service, store, nil, nil)
	now := start
	manager.now = func() time.Time { return now }

	got, err := manager.credential(context.Background(), channel, false)
	if !codexauth.IsRefreshOutcomeUnknown(err) || got == nil || got.AccessToken != "at-old" || refreshCount.Load() != 1 {
		t.Fatalf("first early refresh: credential=%#v err=%v refreshes=%d", got, err, refreshCount.Load())
	}
	now = start.Add(time.Minute)
	got, err = manager.credential(context.Background(), channel, false)
	if !codexauth.IsRefreshOutcomeUnknown(err) || got == nil || got.AccessToken != "at-old" || refreshCount.Load() != 1 {
		t.Fatalf("backing off: credential=%#v err=%v refreshes=%d, want old token without refresh", got, err, refreshCount.Load())
	}
	if _, err = manager.credentialAfterUnauthorized(context.Background(), channel, "at-old"); !codexauth.IsRefreshOutcomeUnknown(err) || refreshCount.Load() != 1 {
		t.Fatalf("401 refresh replayed unknown grant: err=%v refreshes=%d", err, refreshCount.Load())
	}
	now = start.Add(3 * time.Minute)
	got, err = manager.credential(context.Background(), channel, false)
	if !codexauth.IsRefreshOutcomeUnknown(err) || got == nil || got.AccessToken != "at-old" || refreshCount.Load() != 1 {
		t.Fatalf("expired access replayed unknown grant: credential=%v err=%v refreshes=%d", got, err, refreshCount.Load())
	}
}

/**
 * @brief 验证发送前故障保留可用凭据、按现有退避重试且不在管理列表提示重新授权
 * @param t 测试上下文
 */
func TestCodexPreSendRefreshRetriesWithoutReauthorization(t *testing.T) {
	t.Parallel()
	for _, forced := range []bool{false, true} {
		t.Run(fmt.Sprintf("forced=%v", forced), func(t *testing.T) {
			ctx := context.Background()
			start := time.Now().UTC()
			store := newCodexAuthTestStore(t)
			credential := &codexauth.Credential{
				Type: codexauth.ChannelType, AccessToken: "old-access", RefreshToken: "retry-grant",
				Expired: start.Add(time.Hour).Format(time.RFC3339), AccountID: "presend-account",
			}
			channel, _, err := createOrUpdateCodexChannel(ctx, store, credential, "")
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			var unavailable atomic.Bool
			unavailable.Store(true)
			client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
				calls.Add(1)
				if unavailable.Load() {
					return nil, &net.DNSError{Err: "no such host", Name: "private-host", IsNotFound: true}
				}
				return jsonResponse(request, `{"access_token":"new-access","refresh_token":"rotated-grant","expires_in":604800}`)
			})}
			service := codexauth.NewService(client)
			manager := newCodexCredentialManager(service, store, nil, nil)
			now := start
			manager.now = func() time.Time { return now }
			got, err := manager.credential(ctx, channel, false)
			if !codexauth.IsRefreshPreSendError(err) || codexauth.IsTerminalRefreshError(err) || got == nil || got.AccessToken != "old-access" || calls.Load() != 1 {
				t.Fatalf("pre-send refresh credential=%v err=%v calls=%d", got, err, calls.Load())
			}
			got, err = manager.credential(ctx, channel, false)
			if err != nil || got == nil || got.AccessToken != "old-access" || calls.Load() != 1 {
				t.Fatalf("backoff credential=%v err=%v calls=%d", got, err, calls.Load())
			}
			server, _, cleanup := setupAdminTestServer(t)
			defer cleanup()
			server.store = store
			server.codexCredentials = manager
			c, response := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
			server.HandleChannels(c)
			if response.Code != http.StatusOK {
				t.Fatalf("list status=%d body=%s", response.Code, response.Body.String())
			}
			listed := mustParseAPIResponse[[]ChannelWithCooldown](t, response.Body.Bytes())
			if len(listed.Data) != 1 || listed.Data[0].CodexRequiresReauthorization {
				t.Fatalf("pre-send recovery projection=%+v", listed.Data)
			}
			unavailable.Store(false)
			if forced {
				got, err = manager.credentialAfterUnauthorized(ctx, channel, "old-access")
			} else {
				now = start.Add(codexCredentialRefreshRetryBackoff)
				got, err = manager.credential(ctx, channel, false)
			}
			if err != nil || got == nil || got.AccessToken != "new-access" || got.RefreshToken != "rotated-grant" || calls.Load() != 2 {
				t.Fatalf("recovered refresh credential=%v err=%v calls=%d", got, err, calls.Load())
			}
			persisted, err := store.GetConfig(ctx, channel.ID)
			if err != nil || !persisted.Enabled {
				t.Fatalf("pre-send failure disabled channel: channel=%v err=%v", persisted, err)
			}
		})
	}
}

func TestCodexCredentialManagerCASMissReusesConcurrentWinner(t *testing.T) {
	t.Parallel()
	baseStore := newCodexAuthTestStore(t)
	initial := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-old", RefreshToken: "rt-old",
		Expired: time.Now().UTC().Add(time.Minute).Format(time.RFC3339), AccountID: "account-cas", PlanType: "free",
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), baseStore, initial, "")
	if err != nil {
		t.Fatal(err)
	}
	winner := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-winner", RefreshToken: "rt-winner",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), AccountID: "account-cas", PlanType: "pro",
	}
	winnerJSON, err := winner.JSON()
	if err != nil {
		t.Fatal(err)
	}
	store := &concurrentOAuthWinnerStore{
		Store: baseStore, authType: model.AuthTypeCodexOAuth, winnerJSON: winnerJSON,
	}
	var refreshCount atomic.Int32
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCount.Add(1)
		if err := parseTokenRequestForm(r); err != nil {
			t.Fatal(err)
		}
		if got := r.Form.Get("refresh_token"); got != "rt-old" {
			t.Errorf("refresh token = %q, want old token on first attempt", got)
		}
		_, _ = io.WriteString(w, `{"access_token":"at-stale","refresh_token":"rt-stale","expires_in":3600}`)
	}))
	defer tokenServer.Close()
	service := codexauth.NewService(tokenServer.Client())
	service.TokenURL = tokenServer.URL
	manager := newCodexCredentialManager(service, store, nil, nil)

	got, err := manager.credential(context.Background(), channel, false)
	if err != nil {
		t.Fatalf("credential() error = %v", err)
	}
	if got.AccessToken != "at-winner" || got.RefreshToken != "rt-winner" {
		t.Fatalf("credential() = %#v, want concurrent winner", got)
	}
	if refreshCount.Load() != 1 {
		t.Fatalf("refresh requests = %d, want no retry with stale refresh token", refreshCount.Load())
	}
	persisted, err := baseStore.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	persistedCredential, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil || persistedCredential.RefreshToken != "rt-winner" {
		t.Fatalf("persisted credential = (%#v, %v), want winner refresh token", persistedCredential, err)
	}
	if persisted.SupportsModel("gpt-5.4") || persisted.SupportsModel("gpt-5.6-sol") {
		t.Fatalf("winning pro credential overwrote manually configured models: %v", persisted.GetModels())
	}
}

func TestCodexCredentialManagerCASMissMergesPassiveUsageWithoutRefreshingTwice(t *testing.T) {
	t.Parallel()
	baseStore := newCodexAuthTestStore(t)
	initial := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-old", RefreshToken: "rt-once",
		Expired: time.Now().UTC().Add(time.Minute).Format(time.RFC3339), AccountID: "account-passive-cas", PlanType: "plus",
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), baseStore, initial, "")
	if err != nil {
		t.Fatal(err)
	}
	winner := *initial
	sampledAt := time.Now().UTC()
	winner.PassiveUsage = &codexauth.PassiveUsage{
		SampledAt: sampledAt.Format(time.RFC3339Nano),
		Windows: []codexauth.PassiveUsageWindow{{
			Scope: "codex", LimitName: "codex", Kind: "primary", UsedPercent: 25,
			LimitWindowSeconds: 7 * 24 * 60 * 60, ResetAt: time.Now().Add(7 * 24 * time.Hour).Unix(),
			SampledAt: sampledAt.Format(time.RFC3339Nano),
		}},
	}
	winnerJSON, err := winner.JSON()
	if err != nil {
		t.Fatal(err)
	}
	store := &concurrentOAuthWinnerStore{
		Store: baseStore, authType: model.AuthTypeCodexOAuth, winnerJSON: winnerJSON,
	}
	var refreshCount atomic.Int32
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if refreshCount.Add(1) != 1 {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"access_token":"at-new","refresh_token":"rt-new","expires_in":3600}`)
	}))
	defer tokenServer.Close()
	service := codexauth.NewService(tokenServer.Client())
	service.TokenURL = tokenServer.URL
	manager := newCodexCredentialManager(service, store, nil, nil)

	got, err := manager.credential(context.Background(), channel, false)
	if err != nil {
		t.Fatalf("credential() error = %v", err)
	}
	if got.AccessToken != "at-new" || got.RefreshToken != "rt-new" {
		t.Fatalf("credential() = %#v, want refreshed token", got)
	}
	if refreshCount.Load() != 1 {
		t.Fatalf("refresh requests = %d, want exactly one", refreshCount.Load())
	}
	persisted, err := baseStore.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	persistedCredential, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil || persistedCredential.PassiveUsage == nil || len(persistedCredential.PassiveUsage.Windows) != 1 ||
		persistedCredential.PassiveUsage.Windows[0].UsedPercent != 25 {
		t.Fatalf("persisted credential lost passive quota = (%#v, %v)", persistedCredential, err)
	}
}

func TestCodexPassiveUsageKeepsLatestResultPerQuotaGroup(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	credential := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at", RefreshToken: "rt",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), AccountID: "account-quota-order", PlanType: "pro",
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatal(err)
	}
	manager := newCodexCredentialManager(codexauth.NewService(nil), store, nil, nil)
	newerTime := time.Date(2030, 1, 2, 3, 4, 6, 0, time.UTC)
	olderTime := newerTime.Add(-time.Second)
	window := func(scope, name string, used float64, sampledAt time.Time) codexauth.PassiveUsageWindow {
		return codexauth.PassiveUsageWindow{
			Scope: scope, LimitName: name, Kind: "primary", UsedPercent: used,
			LimitWindowSeconds: 7 * 24 * 60 * 60, ResetAt: 1893542400,
			SampledAt: sampledAt.Format(time.RFC3339Nano),
		}
	}
	if updated, err := manager.updatePassiveUsage(context.Background(), channel, codexPassiveUsageUpdate{
		SampledAt: newerTime.Format(time.RFC3339Nano),
		Windows:   []codexauth.PassiveUsageWindow{window("codex", "codex", 20, newerTime)},
	}); err != nil || !updated {
		t.Fatalf("persist newer generic quota = (%v, %v)", updated, err)
	}
	if updated, err := manager.updatePassiveUsage(context.Background(), channel, codexPassiveUsageUpdate{
		SampledAt: olderTime.Format(time.RFC3339Nano),
		Windows: []codexauth.PassiveUsageWindow{
			window("codex", "codex", 10, olderTime),
			window("base-model-inference", "gpt-reserve", 25, olderTime),
		},
	}); err != nil || !updated {
		t.Fatalf("merge older independent quota group = (%v, %v)", updated, err)
	}

	persisted, err := store.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	persistedCredential, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil || persistedCredential.PassiveUsage == nil || len(persistedCredential.PassiveUsage.Windows) != 2 {
		t.Fatalf("persisted ordered quota = (%#v, %v)", persistedCredential, err)
	}
	if persistedCredential.PassiveUsage.Windows[0].UsedPercent != 20 ||
		persistedCredential.PassiveUsage.Windows[1].UsedPercent != 25 {
		t.Fatalf("stale response overwrote newer quota: %#v", persistedCredential.PassiveUsage.Windows)
	}

	sseTime := newerTime.Add(time.Second)
	if updated, err := manager.updatePassiveUsage(context.Background(), channel, codexPassiveUsageUpdate{
		SampledAt: sseTime.Format(time.RFC3339Nano),
		Windows: []codexauth.PassiveUsageWindow{
			window("gpt-reserve", "gpt-reserve", 30, sseTime),
		},
	}); err != nil || !updated {
		t.Fatalf("merge SSE quota with header quota = (%v, %v)", updated, err)
	}
	persisted, err = store.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	persistedCredential, err = codexauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil || persistedCredential.PassiveUsage == nil || len(persistedCredential.PassiveUsage.Windows) != 2 ||
		persistedCredential.PassiveUsage.Windows[1].Scope != "gpt-reserve" ||
		persistedCredential.PassiveUsage.Windows[1].UsedPercent != 30 {
		t.Fatalf("header and SSE quota were not merged by limit name: (%#v, %v)", persistedCredential, err)
	}
	// 新进程首次重放库中已有的采样无需写入，后续重放也不应再次读库。
	countingStore := &codexUsageReadCountingStore{Store: store}
	coldManager := newCodexCredentialManager(nil, countingStore, nil, nil)
	duplicate := codexPassiveUsageUpdate{
		SampledAt: sseTime.Format(time.RFC3339Nano),
		Windows:   []codexauth.PassiveUsageWindow{window("gpt-reserve", "gpt-reserve", 30, sseTime)},
	}
	for range 2 {
		if updated, err := coldManager.updatePassiveUsage(context.Background(), channel, duplicate); err != nil || updated {
			t.Fatalf("replayed persisted sample = (%v, %v)", updated, err)
		}
	}
	if reads := countingStore.reads.Load(); reads != 1 {
		t.Fatalf("duplicate sample caused %d reads, want 1", reads)
	}
	// 完整作用域重复携带同一窗口时，去重不能把该窗口当成缺失。
	duplicate.ReplaceScopes = []string{"gpt-reserve"}
	duplicate.SampledAt = sseTime.Add(time.Second).Format(time.RFC3339Nano)
	if _, err := coldManager.updatePassiveUsage(context.Background(), channel, duplicate); err != nil {
		t.Fatal(err)
	}
	persisted, err = store.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	persistedCredential, err = codexauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil {
		t.Fatal(err)
	}
	if len(persistedCredential.PassiveUsage.Windows) != 2 || oauthcost.Find(persistedCredential.QuotaCostUsage, oauthcost.Key("gpt-reserve", "primary")) == nil {
		t.Fatal("deduplication removed a window present in the complete scope")
	}
}

func TestCodexPassiveUsageDoesNotResetCostFromStaleMergedWindow(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	base := time.Now().UTC()
	passiveSampledAt := base
	activeSampledAt := base.Add(time.Minute)
	secondarySampledAt := base.Add(2 * time.Minute)
	resetAt := base.Add(6 * 24 * time.Hour).Unix()
	stalePrimaryResetAt := base.Add(2 * 24 * time.Hour).Unix()
	activeUsedPercent := 60.0
	credential := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at", RefreshToken: "rt",
		Expired: base.Add(time.Hour).Format(time.RFC3339), AccountID: "account-stale-passive", PlanType: "pro",
		PassiveUsage: &codexauth.PassiveUsage{
			SampledAt: passiveSampledAt.Format(time.RFC3339Nano),
			Windows: []codexauth.PassiveUsageWindow{{
				Scope: "codex", LimitName: "codex", Kind: "primary", UsedPercent: 20,
				LimitWindowSeconds: 7 * 24 * 60 * 60, ResetAt: stalePrimaryResetAt,
				SampledAt: passiveSampledAt.Format(time.RFC3339Nano),
			}},
		},
		QuotaCostUsage: &oauthcost.Usage{Windows: []*oauthcost.Window{{
			Key: "codex|primary", WindowSeconds: 7 * 24 * 60 * 60,
			StartedAt: base.Add(-24 * time.Hour).Unix(), ResetAt: resetAt,
			SampledUpstreamUsedPercent: &activeUsedPercent,
			SampledUpstreamAtUnixNano:  activeSampledAt.UnixNano(),
		}}},
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatal(err)
	}
	seedQuotaLedger(t, store, channel.ID, base, "gpt-5.6-sol", 1_000_000)
	manager := newCodexCredentialManager(codexauth.NewService(nil), store, nil, nil)
	updated, err := manager.updatePassiveUsage(context.Background(), channel, codexPassiveUsageUpdate{
		SampledAt: secondarySampledAt.Format(time.RFC3339Nano),
		Windows: []codexauth.PassiveUsageWindow{{
			Scope: "gpt-reserve", LimitName: "gpt-reserve", Kind: "primary", UsedPercent: 30,
			LimitWindowSeconds: 7 * 24 * 60 * 60, ResetAt: resetAt,
			SampledAt: secondarySampledAt.Format(time.RFC3339Nano),
		}},
	})
	if err != nil || !updated {
		t.Fatalf("persist secondary quota = (%t, %v)", updated, err)
	}

	persisted, err := store.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	persistedCredential, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
	primary := oauthcost.Find(persistedCredential.QuotaCostUsage, "codex|primary")
	primaryCost := quotaCostViewAt(t, store, channel.ID, secondarySampledAt.Add(time.Second)).FindWindow("codex|primary")
	if err != nil || primary == nil || primaryCost == nil || primaryCost.StandardCostMicroUSD != 1_000_000 ||
		primary.SampledUpstreamUsedPercent == nil || *primary.SampledUpstreamUsedPercent != activeUsedPercent ||
		primary.SampledUpstreamAtUnixNano != activeSampledAt.UnixNano() {
		t.Fatalf("stale merged primary reset quota cost: credential=%#v err=%v", persistedCredential, err)
	}
}

/**
 * @brief Reserve 额度使用率回退只截断 Reserve 周期内的成本。
 * @param t Go 测试上下文
 */
func TestCodexPassiveReserveRollbackDoesNotResetCodexWeeklyCost(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	base := time.Date(2030, time.January, 1, 12, 0, 0, 0, time.UTC)
	mainUsed := 70.0
	reserveUsed := 80.0
	mainResetAt := base.Add(6 * 24 * time.Hour)
	reserveResetAt := base.Add(4 * time.Hour)
	credential := &codexauth.Credential{
		Type: "codex", AccessToken: "at-reserve-reset", RefreshToken: "rt-reserve-reset",
		Expired: base.Add(time.Hour).Format(time.RFC3339), AccountID: "account-reserve-reset", PlanType: "pro",
		PassiveUsage: &codexauth.PassiveUsage{
			SampledAt: base.Format(time.RFC3339Nano),
			Windows: []codexauth.PassiveUsageWindow{
				{Scope: "codex", LimitName: "codex", Kind: "secondary", UsedPercent: mainUsed,
					LimitWindowSeconds: 7 * 24 * 60 * 60, ResetAt: mainResetAt.Unix(), SampledAt: base.Format(time.RFC3339Nano)},
				{Scope: "base-model-inference", LimitName: "gpt-reserve", Kind: "primary", UsedPercent: reserveUsed,
					LimitWindowSeconds: 5 * 60 * 60, ResetAt: reserveResetAt.Unix(), SampledAt: base.Format(time.RFC3339Nano)},
			},
		},
		QuotaCostUsage: &oauthcost.Usage{Windows: []*oauthcost.Window{
			{Key: "codex|secondary", Family: oauthcost.FamilyCodex, WindowSeconds: 7 * 24 * 60 * 60,
				StartedAt: base.Add(-time.Hour).Unix(), ResetAt: mainResetAt.Unix(),
				SampledUpstreamUsedPercent: &mainUsed, SampledUpstreamAtUnixNano: base.UnixNano()},
			{Key: "gpt-reserve|primary", Family: oauthcost.FamilyCodexReserve, WindowSeconds: 5 * 60 * 60,
				StartedAt: base.Add(-time.Hour).Unix(), ResetAt: reserveResetAt.Unix(),
				SampledUpstreamUsedPercent: &reserveUsed, SampledUpstreamAtUnixNano: base.UnixNano()},
		}},
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatal(err)
	}
	seedQuotaLedger(t, store, channel.ID, base.Add(-30*time.Minute), "gpt-5.6-sol", 7_000_000)
	seedQuotaLedger(t, store, channel.ID, base.Add(-30*time.Minute), "gpt-reserve", 900_000)
	manager := newCodexCredentialManager(codexauth.NewService(nil), store, nil, nil)
	sampledAt := base.Add(time.Hour)
	updated, err := manager.updatePassiveUsage(context.Background(), channel, codexPassiveUsageUpdate{
		SampledAt: sampledAt.Format(time.RFC3339Nano), ReplaceScopes: []string{"base-model-inference"},
		Windows: []codexauth.PassiveUsageWindow{{
			Scope: "base-model-inference", LimitName: "gpt-reserve", Kind: "primary", UsedPercent: 5,
			LimitWindowSeconds: 5 * 60 * 60, ResetAt: sampledAt.Add(3 * time.Hour).Unix(), SampledAt: sampledAt.Format(time.RFC3339Nano),
		}},
	})
	if err != nil || !updated {
		t.Fatalf("persist Reserve rollback = (%t, %v)", updated, err)
	}
	persisted, err := store.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	persistedCredential, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
	main := oauthcost.Find(persistedCredential.QuotaCostUsage, "codex|secondary")
	reserve := oauthcost.Find(persistedCredential.QuotaCostUsage, "gpt-reserve|primary")
	view := quotaCostViewAt(t, store, channel.ID, sampledAt.Add(time.Second))
	mainCost, reserveCost := view.FindWindow("codex|secondary"), view.FindWindow("gpt-reserve|primary")
	if err != nil || main == nil || mainCost == nil || mainCost.StandardCostMicroUSD != 7_000_000 ||
		main.SampledUpstreamUsedPercent == nil || *main.SampledUpstreamUsedPercent != mainUsed {
		t.Fatalf("Reserve rollback reset Codex weekly cost: main=%#v err=%v", main, err)
	}
	if reserve == nil || reserveCost == nil || reserveCost.StandardCostMicroUSD != 0 || reserve.CountFromAt != sampledAt.Unix() ||
		reserve.SampledUpstreamUsedPercent == nil || *reserve.SampledUpstreamUsedPercent != 5 {
		t.Fatalf("Reserve quota did not reset independently: %#v", reserve)
	}
}

func TestCodexReserveResponsePreservesMainQuotaCost(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, model, headerIdentity, eventIdentity string
	}{
		{name: "reserve_request_without_identities", model: "gpt-reserve"},
		{name: "reserve_header_with_unidentified_event", model: "gpt-5.6-luna", headerIdentity: "base_model_inference"},
		{name: "explicit_reserve_event", model: "gpt-reserve", eventIdentity: "gpt-reserve"},
		{name: "unknown_header_with_unidentified_event", model: "gpt-reserve", headerIdentity: "unknown-quota"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newCodexAuthTestStore(t)
			ctx := context.Background()
			now := time.Now().UTC().Truncate(time.Second)
			base := now.Add(-time.Minute)
			credential := &codexauth.Credential{
				Type: "codex", AccessToken: "at-reserve", RefreshToken: "rt-reserve", AccountID: "reserve-account",
				Expired: now.Add(time.Hour).Format(time.RFC3339),
				QuotaCostUsage: &oauthcost.Usage{Windows: []*oauthcost.Window{
					{Key: "codex|primary", Family: oauthcost.FamilyCodex, WindowSeconds: 18000,
						StartedAt: now.Add(-time.Hour).Unix(), ResetAt: now.Add(4 * time.Hour).Unix(),
						SampledUpstreamUsedPercent: new(99.0), SampledUpstreamAtUnixNano: base.UnixNano()},
					{Key: "codex|secondary", Family: oauthcost.FamilyCodex, WindowSeconds: 604800,
						StartedAt: now.Add(-24 * time.Hour).Unix(), ResetAt: now.Add(6 * 24 * time.Hour).Unix(),
						SampledUpstreamUsedPercent: new(31.0), SampledUpstreamAtUnixNano: base.UnixNano()},
					// Legacy credentials may still label the reserve window as codex.
					{Key: "gpt-reserve|primary", Family: oauthcost.FamilyCodex, WindowSeconds: 604800,
						StartedAt: now.Add(-time.Hour).Unix(), ResetAt: now.Add(167 * time.Hour).Unix(),
						SampledUpstreamUsedPercent: new(0.0), SampledUpstreamAtUnixNano: base.UnixNano()},
				}},
			}
			channel, _, err := createOrUpdateCodexChannel(ctx, store, credential, "")
			if err != nil {
				t.Fatal(err)
			}
			seedQuotaLedger(t, store, channel.ID, now.Add(-30*time.Minute), "gpt-5.6-sol", 15_000_000)
			seedQuotaLedger(t, store, channel.ID, now.Add(-2*time.Hour), "gpt-5.6-sol", 16_000_000)
			s := newTestServer(&Server{store: store, codexCredentials: newCodexCredentialManager(nil, store, nil, nil)})
			headers := http.Header{}
			headers.Set("X-Codex-Active-Limit", test.headerIdentity)
			headers.Set("X-Codex-Primary-Used-Percent", "2")
			headers.Set("X-Codex-Primary-Window-Minutes", "10080")
			headers.Set("X-Codex-Primary-Reset-At", strconv.FormatInt(now.Add(167*time.Hour).Unix(), 10))
			payload := fmt.Sprintf("data: {\"type\":\"codex.rate_limits\",\"metered_limit_name\":%q,\"rate_limits\":{\"primary\":{\"used_percent\":2,\"window_minutes\":10080,\"reset_at\":%d}}}\n\n", test.eventIdentity, now.Add(167*time.Hour).Unix())
			resp := &http.Response{StatusCode: http.StatusOK, Header: headers, Body: io.NopCloser(strings.NewReader(payload))}
			runtimeCfg := channel.Clone()
			runtimeCfg.CodexAccessToken = credential.AccessToken
			runtimeCfg.CodexAccountID = credential.AccountID
			runtimeCfg.CodexQuotaEpochAt = credential.QuotaCostUsage.EpochTime()
			s.persistDetectionCodexPassiveUsage(ctx, runtimeCfg, resp, test.model)
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				t.Fatal(err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatal(err)
			}
			for _, entry := range []*model.LogEntry{
				{Time: model.JSONTime{Time: now}, ChannelID: channel.ID, Model: "gpt-5.6-luna", ActualModel: "gpt-reserve", StatusCode: 200, Cost: 0.25},
				{Time: model.JSONTime{Time: now}, ChannelID: channel.ID, Model: "gpt-5.6-luna", StatusCode: 200, Cost: 0.5},
			} {
				if err := store.AddLog(ctx, entry); err != nil {
					t.Fatal(err)
				}
			}
			persisted, err := store.GetConfig(ctx, channel.ID)
			if err != nil {
				t.Fatal(err)
			}
			got, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
			if err != nil {
				t.Fatal(err)
			}
			view := quotaCostViewAt(t, store, channel.ID, now.Add(time.Second))
			for key, want := range map[string]int64{"codex|primary": 15_500_000, "codex|secondary": 31_500_000, "gpt-reserve|primary": 250_000} {
				w := oauthcost.Find(got.QuotaCostUsage, key)
				cost := view.FindWindow(key)
				if w == nil || cost == nil || cost.StandardCostMicroUSD != want || w.CountFromAt != 0 {
					t.Fatalf("%s persisted window = %#v cost = %#v, want %d without reset", key, w, cost, want)
				}
			}
			for _, key := range []string{"codex|primary", "codex|secondary"} {
				before, after := oauthcost.Find(credential.QuotaCostUsage, key), oauthcost.Find(got.QuotaCostUsage, key)
				if before.StartedAt != after.StartedAt || before.ResetAt != after.ResetAt || *before.SampledUpstreamUsedPercent != *after.SampledUpstreamUsedPercent {
					t.Fatalf("reserve response changed main window: %#v", after)
				}
			}
			if err := store.ResetOAuthQuotaCostUsage(ctx, channel.ID, base); err != nil {
				t.Fatal(err)
			}
			persisted, err = store.GetConfig(ctx, channel.ID)
			if err != nil {
				t.Fatal(err)
			}
			got, err = codexauth.ParseCredential([]byte(persisted.OAuthCredential))
			if err != nil {
				t.Fatal(err)
			}
			view = quotaCostViewAt(t, store, channel.ID, now.Add(time.Second))
			for key, want := range map[string]int64{"codex|primary": 500_000, "codex|secondary": 500_000, "gpt-reserve|primary": 250_000} {
				w := oauthcost.Find(got.QuotaCostUsage, key)
				cost := view.FindWindow(key)
				if w == nil || cost == nil || cost.StandardCostMicroUSD != want || w.CountFromAt != base.Unix() {
					t.Fatalf("%s reset window = %#v cost = %#v, want %d", key, w, cost, want)
				}
			}
		})
	}
}

func TestCodexWeeklyRoleChangePersistsCost(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		passive bool
		stale   bool
	}{
		{name: "active"},
		{name: "passive", passive: true},
		{name: "stale_active", stale: true},
		{name: "stale_passive", passive: true, stale: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newCodexAuthTestStore(t)
			ctx := context.Background()
			base := time.Date(2030, time.January, 1, 12, 0, 0, 0, time.UTC)
			latest := base.Add(2 * time.Minute)
			weeklyResetAt := base.Add(6 * 24 * time.Hour).Unix()
			credential := &codexauth.Credential{
				Type: "codex", AccessToken: "at-weekly-role", RefreshToken: "rt-weekly-role",
				Expired: base.Add(time.Hour).Format(time.RFC3339), AccountID: "account-weekly-role",
				QuotaCostUsage: &oauthcost.Usage{Windows: []*oauthcost.Window{
					{Key: "codex|primary", Family: oauthcost.FamilyCodex, WindowSeconds: 18000,
						StartedAt: base.Add(-time.Hour).Unix(), ResetAt: base.Add(4 * time.Hour).Unix(),
						SampledUpstreamUsedPercent: new(80.0), SampledUpstreamAtUnixNano: latest.UnixNano()},
					{Key: "codex|secondary", Family: oauthcost.FamilyCodex, WindowSeconds: 604800,
						StartedAt: base.Add(-24 * time.Hour).Unix(), ResetAt: weeklyResetAt, CountFromAt: base.Unix(),
						SampledUpstreamUsedPercent: new(5.0), SampledUpstreamAtUnixNano: base.UnixNano()},
					{Key: "gpt-reserve|primary", Family: oauthcost.FamilyCodexReserve, WindowSeconds: 604800,
						StartedAt: base.Add(-24 * time.Hour).Unix(), ResetAt: weeklyResetAt,
						SampledUpstreamUsedPercent: new(30.0), SampledUpstreamAtUnixNano: base.UnixNano()},
				}},
			}
			channel, _, err := createOrUpdateCodexChannel(ctx, store, credential, "")
			if err != nil {
				t.Fatal(err)
			}
			seedQuotaLedger(t, store, channel.ID, base.Add(-30*time.Minute), "gpt-5.6-sol", 100_000)
			seedQuotaLedger(t, store, channel.ID, base.Add(30*time.Second), "gpt-5.6-sol", 900_000)
			seedQuotaLedger(t, store, channel.ID, base.Add(-2*time.Hour), "gpt-reserve", 700_000)
			manager := newCodexCredentialManager(nil, store, nil, nil)
			server := newTestServer(&Server{store: store, codexCredentials: manager})
			sampledAt := base.Add(3 * time.Minute)
			if test.stale {
				sampledAt = base.Add(time.Minute)
			}
			if test.passive {
				payload := fmt.Sprintf(`{"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":5,"window_minutes":10080,"reset_at":%d},"secondary":null}}`, weeklyResetAt)
				update, ok := sampleCodexPassiveUsageEvent([]byte(payload), sampledAt, "")
				if !ok {
					t.Fatal("Codex quota event was not accepted")
				}
				if _, err := manager.updatePassiveUsage(ctx, channel, update); err != nil {
					t.Fatal(err)
				}
			} else {
				_, err := server.persistOAuthUsage(ctx, channel, &oauthUsageSummary{
					Provider: codexauth.ChannelType, Windows: []oauthUsageWindow{
						{LimitName: "codex", Kind: "primary", UsedPercent: 5, LimitWindowSeconds: 604800, ResetAt: weeklyResetAt, SampledAt: sampledAt},
						{LimitName: "gpt-reserve", Kind: "primary", UsedPercent: 40, LimitWindowSeconds: 604800, ResetAt: weeklyResetAt, SampledAt: sampledAt},
					},
				}, sampledAt, sampledAt)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := store.AddLog(ctx, &model.LogEntry{
				Time: model.JSONTime{Time: latest.Add(time.Minute)}, ChannelID: channel.ID,
				Model: "gpt-5.6-sol", StatusCode: http.StatusOK, Cost: 0.5,
			}); err != nil {
				t.Fatal(err)
			}
			persisted, err := store.GetConfig(ctx, channel.ID)
			if err != nil {
				t.Fatal(err)
			}
			actual, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
			if err != nil {
				t.Fatal(err)
			}
			weeklyKey, wantWindows := "codex|primary", 2
			if test.stale {
				weeklyKey, wantWindows = "codex|secondary", 3
			}
			weekly := oauthcost.Find(actual.QuotaCostUsage, weeklyKey)
			reserve := oauthcost.Find(actual.QuotaCostUsage, "gpt-reserve|primary")
			view := quotaCostViewAt(t, store, channel.ID, latest.Add(2*time.Minute))
			weeklyCost, reserveCost := view.FindWindow(weeklyKey), view.FindWindow("gpt-reserve|primary")
			if len(actual.QuotaCostUsage.Windows) != wantWindows || weekly == nil ||
				weeklyCost == nil || weeklyCost.StandardCostMicroUSD != 1_400_000 || weekly.CountFromAt != base.Unix() ||
				reserve == nil || reserveCost == nil || reserveCost.StandardCostMicroUSD != 700_000 {
				t.Fatalf("persisted quota cost after role change = %#v view = %#v", actual.QuotaCostUsage, view)
			}
			wantReserveUsed := 40.0
			if test.passive {
				wantReserveUsed = 30
			}
			if reserve.SampledUpstreamUsedPercent == nil || *reserve.SampledUpstreamUsedPercent != wantReserveUsed {
				t.Fatalf("Codex layout change interfered with independent Reserve sample: %#v", reserve)
			}
		})
	}
}

func TestCodexCredentialManagerReloadsPersistedCredentialBeforeRefresh(t *testing.T) {
	t.Parallel()
	t.Run("forced request reuses a newer access token", func(t *testing.T) {
		store := newCodexAuthTestStore(t)
		initial := &codexauth.Credential{
			Type: codexauth.ChannelType, AccessToken: "at-old", RefreshToken: "rt-old",
			Expired: time.Now().UTC().Add(7 * 24 * time.Hour).Format(time.RFC3339), AccountID: "account-reload", PlanType: "plus",
		}
		channel, _, err := createOrUpdateCodexChannel(context.Background(), store, initial, "")
		if err != nil {
			t.Fatal(err)
		}
		winner := *initial
		winner.AccessToken = "at-winner"
		winner.RefreshToken = "rt-winner"
		winnerJSON, err := winner.JSON()
		if err != nil {
			t.Fatal(err)
		}
		updated, err := store.CompareAndSwapOAuthCredential(
			context.Background(), channel.ID, model.AuthTypeCodexOAuth, channel.OAuthCredential, winnerJSON,
		)
		if err != nil || !updated {
			t.Fatalf("persist winner = (%v, %v)", updated, err)
		}

		var refreshCount atomic.Int32
		tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			refreshCount.Add(1)
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
		}))
		defer tokenServer.Close()
		service := codexauth.NewService(tokenServer.Client())
		service.TokenURL = tokenServer.URL
		manager := newCodexCredentialManager(service, store, nil, nil)

		got, err := manager.credential(context.Background(), channel, true)
		if err != nil {
			t.Fatalf("credential() error = %v", err)
		}
		if got.AccessToken != "at-winner" || got.RefreshToken != "rt-winner" {
			t.Fatalf("credential() = %#v, want persisted winner", got)
		}
		if refreshCount.Load() != 0 {
			t.Fatalf("refresh requests = %d, want 0", refreshCount.Load())
		}
	})

	t.Run("expired winner refreshes with the winner refresh token", func(t *testing.T) {
		store := newCodexAuthTestStore(t)
		initial := &codexauth.Credential{
			Type: codexauth.ChannelType, AccessToken: "at-old", RefreshToken: "rt-old",
			Expired: time.Now().UTC().Add(time.Minute).Format(time.RFC3339), AccountID: "account-refresh-winner", PlanType: "plus",
		}
		channel, _, err := createOrUpdateCodexChannel(context.Background(), store, initial, "")
		if err != nil {
			t.Fatal(err)
		}
		winner := *initial
		winner.AccessToken = "at-winner"
		winner.RefreshToken = "rt-winner"
		winnerJSON, err := winner.JSON()
		if err != nil {
			t.Fatal(err)
		}
		updated, err := store.CompareAndSwapOAuthCredential(
			context.Background(), channel.ID, model.AuthTypeCodexOAuth, channel.OAuthCredential, winnerJSON,
		)
		if err != nil || !updated {
			t.Fatalf("persist winner = (%v, %v)", updated, err)
		}

		var refreshCount atomic.Int32
		tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			refreshCount.Add(1)
			if err := parseTokenRequestForm(r); err != nil {
				t.Error(err)
			}
			if got := r.Form.Get("refresh_token"); got != "rt-winner" {
				http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, `{"access_token":"at-refreshed","refresh_token":"rt-refreshed","expires_in":3600}`)
		}))
		defer tokenServer.Close()
		service := codexauth.NewService(tokenServer.Client())
		service.TokenURL = tokenServer.URL
		manager := newCodexCredentialManager(service, store, nil, nil)

		got, err := manager.credential(context.Background(), channel, false)
		if err != nil {
			t.Fatalf("credential() error = %v", err)
		}
		if got.AccessToken != "at-refreshed" || got.RefreshToken != "rt-refreshed" {
			t.Fatalf("credential() = %#v, want refreshed winner", got)
		}
		if refreshCount.Load() != 1 {
			t.Fatalf("refresh requests = %d, want 1", refreshCount.Load())
		}
	})
}

func TestCodexCredentialManagerNeverRefreshesPersonalAccessToken(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	credential := &codexauth.Credential{
		Type:          codexauth.ChannelType,
		AuthMode:      codexauth.AuthModePersonalAccessToken,
		AccessToken:   "at-static-manager",
		ChatGPTUserID: "pat-manager-user",
		AccountID:     "pat-manager-account",
		Email:         "pat-manager@example.com",
		PlanType:      "plus",
	}
	credentialJSON, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	channel, err := store.CreateConfig(context.Background(), newCodexOAuthChannel("Codex-PAT", credentialJSON, "plus"))
	if err != nil {
		t.Fatal(err)
	}
	var tokenEndpointCalls atomic.Int32
	client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		tokenEndpointCalls.Add(1)
		return nil, fmt.Errorf("unexpected token endpoint request: %s", request.URL)
	})}
	service := codexauth.NewService(client)
	manager := newCodexCredentialManager(service, store, nil, nil)

	got, err := manager.credential(context.Background(), channel, false)
	if err != nil || got.AccessToken != credential.AccessToken {
		t.Fatalf("credential() = (%+v, %v)", got, err)
	}
	if _, err := manager.credentialAfterUnauthorized(context.Background(), channel, credential.AccessToken); err == nil ||
		!strings.Contains(err.Error(), "cannot be refreshed") {
		t.Fatalf("credentialAfterUnauthorized() error = %v", err)
	}
	if tokenEndpointCalls.Load() != 0 {
		t.Fatalf("PAT triggered %d token endpoint calls", tokenEndpointCalls.Load())
	}
}

func TestCodexCredentialManagerCachesSQLiteWinnerWhenPrimarySyncFails(t *testing.T) {
	t.Parallel()
	primaryStore, err := storage.CreateSQLiteStore(filepath.Join(t.TempDir(), "primary.db"))
	if err != nil {
		t.Fatal(err)
	}
	replicaStore, err := storage.CreateSQLiteStore(filepath.Join(t.TempDir(), "replica.db"))
	if err != nil {
		t.Fatal(err)
	}
	primary := primaryStore.(*sqlstore.SQLStore)
	replica := replicaStore.(*sqlstore.SQLStore)
	hybrid := storage.NewHybridStore(replica, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	initial := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-old", RefreshToken: "rt-old",
		Expired: time.Now().UTC().Add(time.Minute).Format(time.RFC3339), AccountID: "account-hybrid", PlanType: "plus",
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), hybrid, initial, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := primary.ExecContext(context.Background(), `
		CREATE TRIGGER reject_oauth_credential_update
		BEFORE UPDATE OF oauth_credential ON channels
		BEGIN
			SELECT RAISE(FAIL, 'oauth credential replica is read only');
		END
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := primary.ExecContext(context.Background(), `
		CREATE TRIGGER reject_oauth_channel_insert
		BEFORE INSERT ON channels
		BEGIN
			SELECT RAISE(FAIL, 'primary is unavailable');
		END
	`); err != nil {
		t.Fatal(err)
	}
	var refreshCount atomic.Int32
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCount.Add(1)
		_, _ = io.WriteString(w, `{"access_token":"at-new","refresh_token":"rt-new","expires_in":3600}`)
	}))
	defer tokenServer.Close()
	service := codexauth.NewService(tokenServer.Client())
	service.TokenURL = tokenServer.URL
	var invalidations atomic.Int32
	manager := newCodexCredentialManager(service, hybrid, nil, func(int64) { invalidations.Add(1) })

	first, err := manager.credential(context.Background(), channel, false)
	if err != nil {
		t.Fatalf("credential() error = %v", err)
	}
	second, err := manager.credential(context.Background(), channel, false)
	if err != nil {
		t.Fatalf("cached credential() error = %v", err)
	}
	if first.RefreshToken != "rt-new" || second.RefreshToken != "rt-new" {
		t.Fatalf("credentials = (%#v, %#v), want committed winner", first, second)
	}
	if refreshCount.Load() != 1 {
		t.Fatalf("refresh requests = %d, want one", refreshCount.Load())
	}
	if invalidations.Load() != 1 {
		t.Fatalf("invalidations = %d, want one after committed refresh", invalidations.Load())
	}
	persisted, err := replica.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	persistedCredential, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil || persistedCredential.RefreshToken != "rt-new" {
		t.Fatalf("SQLite credential = (%#v, %v)", persistedCredential, err)
	}
}

func TestAntigravityCredentialManagerCASMissReusesConcurrentWinner(t *testing.T) {
	t.Parallel()
	baseStore := newCodexAuthTestStore(t)
	initial := &antigravityauth.Credential{
		Type: antigravityauth.ChannelType, AccessToken: "at-old", RefreshToken: "rt-old",
		Expired: time.Now().UTC().Add(time.Minute).Format(time.RFC3339), Email: "cas@example.com", ProjectID: "project-cas",
	}
	initialJSON, err := initial.JSON()
	if err != nil {
		t.Fatal(err)
	}
	channel, err := baseStore.CreateConfig(context.Background(), newAntigravityOAuthChannel("Antigravity CAS", initialJSON, antigravityCatalogModels()))
	if err != nil {
		t.Fatal(err)
	}
	winner := &antigravityauth.Credential{
		Type: antigravityauth.ChannelType, AccessToken: "at-winner", RefreshToken: "rt-winner",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Email: "cas@example.com", ProjectID: "project-cas",
	}
	winnerJSON, err := winner.JSON()
	if err != nil {
		t.Fatal(err)
	}
	store := &concurrentOAuthWinnerStore{
		Store: baseStore, authType: model.AuthTypeAntigravityOAuth, winnerJSON: winnerJSON,
	}
	var refreshCount atomic.Int32
	client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		body := `{}`
		switch request.URL.Path {
		case "/token":
			refreshCount.Add(1)
			if err := request.ParseForm(); err != nil {
				return nil, err
			}
			if got := request.Form.Get("refresh_token"); got != "rt-old" {
				t.Errorf("refresh token = %q, want old token on first attempt", got)
			}
			body = `{"access_token":"at-stale","refresh_token":"rt-stale","expires_in":3600}`
		case "/v1internal:loadCodeAssist":
			body = `{"cloudaicompanionProject":"project-cas","paidTier":{"id":"tier"}}`
		default:
			return nil, fmt.Errorf("unexpected Antigravity request: %s", request.URL)
		}
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: request,
		}, nil
	})}
	service := antigravityauth.NewService(client)
	service.TokenURL = "https://oauth.test/token"
	service.DailyAPIBaseURL = "https://api.test"
	manager := newAntigravityCredentialManager(service, store, nil, nil)

	got, err := manager.credential(context.Background(), channel, false)
	if err != nil {
		t.Fatalf("credential() error = %v", err)
	}
	if got.AccessToken != "at-winner" || got.RefreshToken != "rt-winner" {
		t.Fatalf("credential() = %#v, want concurrent winner", got)
	}
	if refreshCount.Load() != 1 {
		t.Fatalf("refresh requests = %d, want no retry with stale refresh token", refreshCount.Load())
	}
	persisted, err := baseStore.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	persistedCredential, err := antigravityauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil || persistedCredential.RefreshToken != "rt-winner" {
		t.Fatalf("persisted credential = (%#v, %v), want winner refresh token", persistedCredential, err)
	}
}

func TestAntigravityMetadataFailurePreservesRefreshedCredential(t *testing.T) {
	t.Parallel()
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired=%t", expired), func(t *testing.T) {
			store := newCodexAuthTestStore(t)
			expiry := time.Now().Add(time.Hour)
			if expired {
				expiry = time.Now().Add(-time.Hour)
			}
			initial := &antigravityauth.Credential{Type: antigravityauth.ChannelType, AccessToken: "old-at", RefreshToken: "old-rt", Expired: expiry.Format(time.RFC3339), ProjectID: "project", PaidTier: &antigravityauth.PaidTier{ID: "old-tier"}}
			payload, err := initial.JSON()
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := store.CreateConfig(context.Background(), newAntigravityOAuthChannel("metadata", payload, antigravityCatalogModels()))
			if err != nil {
				t.Fatal(err)
			}
			var refreshes atomic.Int32
			client := &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
				status, body := http.StatusServiceUnavailable, `{"error":{"status":"UNAVAILABLE"}}`
				if r.URL.Path == "/token" {
					refreshes.Add(1)
					status, body = http.StatusOK, `{"access_token":"new-at","refresh_token":"new-rt","expires_in":3600}`
				} else if r.Header.Get("Authorization") == "Bearer old-at" {
					status = http.StatusUnauthorized
				} else {
					persisted, err := store.GetConfig(context.Background(), cfg.ID)
					if err != nil {
						return nil, err
					}
					c, err := antigravityauth.ParseCredential([]byte(persisted.OAuthCredential))
					if err != nil {
						return nil, err
					}
					if c.RefreshToken != "new-rt" {
						t.Error("metadata queried before rotated token was saved")
					}
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			service := antigravityauth.NewService(client)
			service.TokenURL = "https://oauth.test/token"
			manager := newAntigravityCredentialManager(service, store, nil, nil)
			got, err := manager.credentialWithMetadata(context.Background(), cfg)
			if err == nil || got == nil || got.RefreshToken != "new-rt" {
				t.Fatalf("metadata failure: credential=%v err=%v", got, err)
			}
			got, err = manager.credentialAfterUnauthorized(context.Background(), cfg, "old-at")
			if err != nil || got.AccessToken != "new-at" || refreshes.Load() != 1 {
				t.Fatalf("late 401: err=%v refreshes=%d", err, refreshes.Load())
			}
			persisted, err := store.GetConfig(context.Background(), cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			got, err = antigravityauth.ParseCredential([]byte(persisted.OAuthCredential))
			if err != nil || got.RefreshToken != "new-rt" || got.PaidTier == nil || got.PaidTier.ID != "old-tier" {
				t.Fatalf("persisted: %v %v", got, err)
			}
		})
	}
}

func TestAntigravityCredentialManagerReloadsPersistedCredentialBeforeRefresh(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		force         bool
		winnerExpires time.Duration
		wantAccess    string
		wantRefreshes int32
	}{
		{name: "forced request reuses a newer access token", force: true, winnerExpires: time.Hour, wantAccess: "at-winner"},
		{name: "expired winner refreshes with the winner refresh token", winnerExpires: time.Minute, wantAccess: "at-refreshed", wantRefreshes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newCodexAuthTestStore(t)
			initial := &antigravityauth.Credential{
				Type: antigravityauth.ChannelType, AccessToken: "at-old", RefreshToken: "rt-old",
				Expired: time.Now().UTC().Add(time.Minute).Format(time.RFC3339), Email: "reload@example.com", ProjectID: "project-reload",
			}
			initialJSON, err := initial.JSON()
			if err != nil {
				t.Fatal(err)
			}
			channel, err := store.CreateConfig(context.Background(), newAntigravityOAuthChannel("Antigravity reload", initialJSON, antigravityCatalogModels()))
			if err != nil {
				t.Fatal(err)
			}
			winner := *initial
			winner.AccessToken = "at-winner"
			winner.RefreshToken = "rt-winner"
			winner.Expired = time.Now().UTC().Add(tc.winnerExpires).Format(time.RFC3339)
			winnerJSON, err := winner.JSON()
			if err != nil {
				t.Fatal(err)
			}
			updated, err := store.CompareAndSwapOAuthCredential(
				context.Background(), channel.ID, model.AuthTypeAntigravityOAuth, channel.OAuthCredential, winnerJSON,
			)
			if err != nil || !updated {
				t.Fatalf("persist winner = (%v, %v)", updated, err)
			}

			var refreshCount atomic.Int32
			client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
				body := `{"cloudaicompanionProject":"project-reload","paidTier":{"id":"tier"}}`
				if request.URL.Path == "/token" {
					refreshCount.Add(1)
					if err := request.ParseForm(); err != nil {
						return nil, err
					}
					if got := request.Form.Get("refresh_token"); got != "rt-winner" {
						body = `{"error":"invalid_grant"}`
						return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
					}
					body = `{"access_token":"at-refreshed","refresh_token":"rt-refreshed","expires_in":3600}`
				}
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(body)), Request: request,
				}, nil
			})}
			service := antigravityauth.NewService(client)
			service.TokenURL = "https://oauth.test/token"
			service.DailyAPIBaseURL = "https://api.test"
			manager := newAntigravityCredentialManager(service, store, nil, nil)

			got, err := manager.credential(context.Background(), channel, tc.force)
			if err != nil {
				t.Fatalf("credential() error = %v", err)
			}
			if got.AccessToken != tc.wantAccess {
				t.Fatalf("credential() = %#v, want access token %q", got, tc.wantAccess)
			}
			if refreshCount.Load() != tc.wantRefreshes {
				t.Fatalf("refresh requests = %d, want %d", refreshCount.Load(), tc.wantRefreshes)
			}
		})
	}
}

func TestHandleRefreshCodexCredentialForcesDatabaseRefresh(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	credential := &codexauth.Credential{
		Type: "codex", AccessToken: "at-old", RefreshToken: "rt-old",
		Expired:   time.Now().UTC().Add(30 * 24 * time.Hour).Format(time.RFC3339),
		AccountID: "account-manual-refresh", PlanType: "plus",
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatalf("createOrUpdateCodexChannel() error = %v", err)
	}

	idToken := codexTestIDTokenForPlan(t, "manual-refresh@example.com", "account-manual-refresh", "team")
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := parseTokenRequestForm(r); err != nil {
			t.Errorf("ParseForm() error = %v", err)
		}
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "rt-old" {
			t.Errorf("refresh form = %v", r.Form)
		}
		_, _ = fmt.Fprintf(w, `{"access_token":"at-manual-new","refresh_token":"rt-manual-new","id_token":%q,"expires_in":604800}`, idToken)
	}))
	defer tokenServer.Close()
	service := codexauth.NewService(tokenServer.Client())
	service.TokenURL = tokenServer.URL
	server.codexCredentials = newCodexCredentialManager(
		service,
		store,
		func(*model.Config) *http.Client { return tokenServer.Client() },
		nil,
	)

	path := fmt.Sprintf("/admin/channels/%d/codex-credential/refresh", channel.ID)
	c, w := newTestContext(t, newRequest(http.MethodPost, path, nil))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", channel.ID)}}
	server.HandleRefreshCodexCredential(c)

	if w.Code != http.StatusOK {
		t.Fatalf("refresh status=%d body=%s", w.Code, w.Body.String())
	}
	resp := mustParseAPIResponse[struct {
		OAuthCredential     codexauth.Credential   `json:"oauth_credential"`
		OAuthCredentialInfo *codexauth.IDTokenInfo `json:"oauth_credential_info"`
		CodexPlanType       string                 `json:"codex_plan_type"`
	}](t, w.Body.Bytes())
	if resp.Data.OAuthCredential.AccessToken != "at-manual-new" ||
		resp.Data.OAuthCredential.RefreshToken != "rt-manual-new" ||
		resp.Data.OAuthCredential.IDToken != idToken || resp.Data.CodexPlanType != "team" {
		t.Fatalf("refresh response credential = %#v", resp.Data)
	}
	if resp.Data.OAuthCredentialInfo == nil || resp.Data.OAuthCredentialInfo.ChatGPTAccountID != "account-manual-refresh" ||
		resp.Data.OAuthCredentialInfo.ChatGPTSubscriptionActiveStart != codexTestSubscriptionActiveStart ||
		resp.Data.OAuthCredentialInfo.ChatGPTSubscriptionActiveUntil != codexTestSubscriptionActiveUntil ||
		resp.Data.OAuthCredentialInfo.PlanType != "team" {
		t.Fatalf("refresh response decoded info = %#v", resp.Data.OAuthCredentialInfo)
	}
	persisted, err := store.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatalf("GetConfig() error = %v", err)
	}
	persistedCredential, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil || persistedCredential.AccessToken != "at-manual-new" || persistedCredential.IDToken != idToken {
		t.Fatalf("persisted credential = (%#v, %v)", persistedCredential, err)
	}
}

func TestHandleCreateCodexPersonalAccessTokenPersistsStaticCredential(t *testing.T) {
	t.Parallel()
	const accessToken = "at-handler-secret"
	whoami := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+accessToken ||
			r.Header.Get("Originator") != "codex-tui" {
			t.Errorf("whoami request method=%s headers=%v", r.Method, r.Header)
		}
		_, _ = io.WriteString(w, `{
			"email":"pat@example.com",
			"chatgpt_user_id":"pat-user",
			"chatgpt_account_id":"pat-account",
			"chatgpt_plan_type":"plus",
			"chatgpt_account_is_fedramp":true
		}`)
	}))
	defer whoami.Close()

	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.cooldownManager = cooldown.NewManager(store)
	service := codexauth.NewService(whoami.Client())
	service.WhoAmIURL = whoami.URL
	server.codexService = service

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/codex/personal-access-token", map[string]string{
		"access_token": accessToken,
	}))
	server.HandleCreateCodexPersonalAccessToken(c)
	if w.Code != http.StatusOK {
		t.Fatalf("PAT authorization status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), accessToken) {
		t.Fatalf("PAT authorization response leaked access token: %s", w.Body.String())
	}
	response := mustParseAPIResponse[struct {
		Status    string `json:"status"`
		ChannelID int64  `json:"channel_id"`
		Created   bool   `json:"created"`
	}](t, w.Body.Bytes())
	if response.Data.Status != "complete" || !response.Data.Created || response.Data.ChannelID == 0 {
		t.Fatalf("PAT authorization response = %#v", response.Data)
	}
	channel, err := store.GetConfig(context.Background(), response.Data.ChannelID)
	if err != nil {
		t.Fatalf("get PAT channel: %v", err)
	}
	credential, err := codexauth.ParseCredential([]byte(channel.OAuthCredential))
	if err != nil {
		t.Fatalf("parse stored PAT credential: %v", err)
	}
	if !channel.UsesCodexOAuth() || !credential.IsPersonalAccessToken() || credential.AccessToken != accessToken ||
		credential.RefreshToken != "" || credential.Expired != "" || credential.ChatGPTUserID != "pat-user" ||
		credential.AccountID != "pat-account" || !credential.AccountFedRAMP {
		t.Fatalf("stored PAT channel=%+v credential=%+v", channel, credential)
	}
	if err := store.SetChannelCooldown(context.Background(), channel.ID, time.Now().Add(24*time.Hour)); err != nil {
		t.Fatalf("set stale PAT cooldown: %v", err)
	}
	if _, err := store.UpdateChannelEnabled(context.Background(), channel.ID, false); err != nil {
		t.Fatalf("disable rejected PAT channel: %v", err)
	}
	const preservedModel = "gpt-preserved-cooldown"
	if err := store.SetModelCooldown(context.Background(), channel.ID, preservedModel, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("set PAT model cooldown: %v", err)
	}
	const preservedURL = "https://preserved.example.test"
	server.urlSelector = NewURLSelector()
	server.urlSelector.CooldownURL(channel.ID, preservedURL)
	reauthorizeContext, reauthorizeResponse := newTestContext(t, newJSONRequest(
		t, http.MethodPost, "/admin/codex/personal-access-token", map[string]string{"access_token": accessToken},
	))
	server.HandleCreateCodexPersonalAccessToken(reauthorizeContext)
	if reauthorizeResponse.Code != http.StatusOK {
		t.Fatalf("PAT reauthorization status=%d body=%s", reauthorizeResponse.Code, reauthorizeResponse.Body.String())
	}
	reauthorized := mustParseAPIResponse[struct {
		ChannelID int64 `json:"channel_id"`
		Created   bool  `json:"created"`
	}](t, reauthorizeResponse.Body.Bytes())
	if reauthorized.Data.Created || reauthorized.Data.ChannelID != channel.ID {
		t.Fatalf("PAT reauthorization duplicated channel: %#v", reauthorized.Data)
	}
	refreshedChannel, err := store.GetConfig(context.Background(), channel.ID)
	if err != nil || !refreshedChannel.Enabled || refreshedChannel.CooldownUntil != 0 {
		t.Fatalf("PAT reauthorization did not reactivate channel: channel=%+v err=%v", refreshedChannel, err)
	}
	modelCooldowns, err := store.GetAllModelCooldowns(context.Background())
	if err != nil || modelCooldowns[channel.ID][preservedModel].IsZero() {
		t.Fatalf("PAT reauthorization cleared model cooldown: cooldowns=%+v err=%v", modelCooldowns, err)
	}
	if !server.urlSelector.IsCooledDown(channel.ID, preservedURL) {
		t.Fatal("PAT reauthorization cleared URL cooldown")
	}

	path := fmt.Sprintf("/admin/channels/%d/codex-credential/refresh", channel.ID)
	refreshContext, refreshResponse := newTestContext(t, newRequest(http.MethodPost, path, nil))
	refreshContext.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channel.ID, 10)}}
	server.HandleRefreshCodexCredential(refreshContext)
	if refreshResponse.Code != http.StatusConflict {
		t.Fatalf("PAT refresh status=%d body=%s", refreshResponse.Code, refreshResponse.Body.String())
	}
}

func TestHandleOAuthUsageReconcilesCostsAfterWindowChange(t *testing.T) {
	t.Parallel()
	for _, duration := range []time.Duration{5 * time.Hour, 7 * 24 * time.Hour, 30 * 24 * time.Hour} {
		t.Run(duration.String(), func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			ctx := context.Background()
			now := time.Now().UTC().Truncate(time.Second)
			resetAt := now.Add(duration - time.Hour)
			seconds := int64(duration / time.Second)
			key := "codex|primary"
			sample := oauthcost.Sample{Key: key, Family: oauthcost.FamilyCodex, WindowSeconds: seconds,
				ResetAt: resetAt, UsedPercent: new(8.89), SampledAt: now}
			start := time.Unix(oauthcost.Find(oauthcost.Reconcile(nil, []oauthcost.Sample{sample}, now), key).StartedAt, 0)
			oldSample := sample
			oldSample.ResetAt = resetAt.Add(-duration * 3 / 5)
			oldSample.UsedPercent = new(5.0)
			oldSample.SampledAt = start.Add(-time.Minute)
			credential := &codexauth.Credential{
				Type: "codex", AccessToken: "quota-window", RefreshToken: "quota-window-refresh",
				Expired: now.Add(7 * 24 * time.Hour).Format(time.RFC3339), AccountID: "quota-window-account",
				QuotaCostUsage: oauthcost.Reconcile(nil, []oauthcost.Sample{oldSample}, oldSample.SampledAt),
			}
			channel, _, err := createOrUpdateCodexChannel(ctx, store, credential, "")
			if err != nil {
				t.Fatal(err)
			}
			// Include the exact start, exclude the previous period and Reserve, and
			// round every log before summing, just as the incremental writer does.
			for _, entry := range []*model.LogEntry{
				{Time: model.JSONTime{Time: start.Add(-time.Millisecond)}, Model: "gpt-5.6-sol", Cost: 2},
				{Time: model.JSONTime{Time: start}, Model: "alias", ActualModel: "gpt-5.6-sol", Cost: 1.574479},
				{Time: model.JSONTime{Time: now.Add(-time.Minute)}, Model: "gpt-5.6-sol", Cost: 0.0000006},
				{Time: model.JSONTime{Time: now.Add(-time.Minute)}, Model: "gpt-5.6-sol", Cost: 0.0000006},
				{Time: model.JSONTime{Time: now.Add(-time.Minute)}, Model: "gpt-5.6-sol", ActualModel: "gpt-reserve", Cost: 3},
			} {
				entry.ChannelID, entry.StatusCode, entry.CostMultiplier = channel.ID, http.StatusOK, 9
				if err := store.AddLog(ctx, entry); err != nil {
					t.Fatal(err)
				}
			}
			server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
				body := `[]`
				if request.URL.String() == codexUsageURL {
					body = fmt.Sprintf(`{"rate_limit":{"primary_window":{"used_percent":8.89,"limit_window_seconds":%d,"reset_at":%d}}}`, seconds, resetAt.Unix())
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
			})}
			server.codexCredentials = newCodexCredentialManager(codexauth.NewService(server.client), store,
				func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil)
			refresh := func(want int64) {
				t.Helper()
				c, w := newTestContext(t, newRequest(http.MethodPost, "/admin/channels/quota/oauth-usage", nil))
				c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channel.ID, 10)}}
				server.HandleOAuthUsage(c)
				if w.Code != http.StatusOK {
					t.Fatalf("quota refresh status=%d body=%s", w.Code, w.Body.String())
				}
				response := mustParseAPIResponse[oauthUsageSummary](t, w.Body.Bytes())
				if len(response.Data.Windows) != 1 || response.Data.Windows[0].StandardCostMicroUSD == nil || *response.Data.Windows[0].StandardCostMicroUSD != want {
					t.Fatalf("refreshed quota cost = %+v, want %d", response.Data.QuotaCostUsage, want)
				}
				cfg, err := store.GetConfig(ctx, channel.ID)
				if err != nil {
					t.Fatal(err)
				}
				persisted, err := codexauth.ParseCredential([]byte(cfg.OAuthCredential))
				cost := quotaCostViewAt(t, store, channel.ID, time.Now()).FindWindow(key)
				if err != nil || cost == nil || cost.StandardCostMicroUSD != want {
					t.Fatalf("persisted quota cost mismatch: %v, %v", persisted, err)
				}
			}
			refresh(1_574_481)
			if err := store.AddLog(ctx, &model.LogEntry{Time: model.JSONTime{Time: now}, ChannelID: channel.ID,
				Model: "gpt-5.6-sol", StatusCode: http.StatusOK, Cost: 0.266166}); err != nil {
				t.Fatal(err)
			}
			refresh(1_840_647)
		})
	}
}

/**
 * @brief Codex 额度与旧格式重置券可查询且不暴露凭证
 * @param t 测试上下文
 */
func TestHandleOAuthUsageReturnsCodexQuotaWithoutLeakingCredential(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	credential := &codexauth.Credential{
		Type: "codex", AccessToken: "at-quota-secret", RefreshToken: "rt-quota-secret",
		Expired:        time.Now().UTC().Add(7 * 24 * time.Hour).Format(time.RFC3339),
		AccountID:      "account-quota",
		PlanType:       "plus",
		AccountFedRAMP: true,
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatalf("createOrUpdateCodexChannel() error = %v", err)
	}

	server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet {
			t.Errorf("usage request method = %s", request.Method)
		}
		if got := request.Header.Get("Authorization"); got != "Bearer at-quota-secret" {
			t.Errorf("Authorization = %q", got)
		}
		if got := request.Header.Get("Chatgpt-Account-Id"); got != "account-quota" {
			t.Errorf("Chatgpt-Account-Id = %q", got)
		}
		if got := request.Header.Get("X-OpenAI-FedRAMP"); got != "true" {
			t.Errorf("X-OpenAI-FedRAMP = %q", got)
		}
		if got := request.Header.Get("User-Agent"); got != codexUsageUserAgent {
			t.Errorf("User-Agent = %q", got)
		}
		if got := request.Header.Get("OpenAI-Beta"); got != "codex-1" {
			t.Errorf("OpenAI-Beta = %q", got)
		}
		if got := request.Header.Get("Originator"); got != codexOriginator {
			t.Errorf("Originator = %q", got)
		}
		if request.URL.String() == codexResetCreditsURL {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{
					"availableCount":"2",
					"credits":[
						{"resetType":"codex_rate_limits","status":"available","expiresAt":"2030-02-03T04:05:06Z"},
						{"reset_type":"codex_rate_limits","status":"available","expires_at":"2030-01-03T04:05:06Z"},
						{"reset_type":"codex_rate_limits","status":"redeemed","expires_at":"2030-03-03T04:05:06Z"}
					]
				}`)),
				Request: request,
			}, nil
		}
		if request.URL.String() != codexUsageURL {
			t.Fatalf("usage request URL = %s", request.URL)
		}
		body := `{
			"plan_type":"pro",
			"rate_limit_reset_credits":{"available_count":3},
			"rate_limit":{"primary_window":{"used_percent":29,"limit_window_seconds":604800,"reset_at":1786163635}},
			"additional_rate_limits":[{
				"limit_name":"gpt-reserve",
				"rate_limit":{
					"primary_window":{"used_percent":10,"limit_window_seconds":18000,"reset_at":1786000000},
					"secondary_window":{"used_percent":100,"limit_window_seconds":604800,"reset_at":1786500000}
				}
			}]
		}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    request,
		}, nil
	})}
	server.codexCredentials = newCodexCredentialManager(
		codexauth.NewService(server.client), store,
		func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil,
	)

	path := fmt.Sprintf("/admin/channels/%d/oauth-usage", channel.ID)
	c, w := newTestContext(t, newRequest(http.MethodPost, path, nil))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", channel.ID)}}
	server.HandleOAuthUsage(c)

	if w.Code != http.StatusOK {
		t.Fatalf("usage status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "at-quota-secret") || strings.Contains(w.Body.String(), "rt-quota-secret") {
		t.Fatalf("usage response leaked credential: %s", w.Body.String())
	}
	response := mustParseAPIResponse[oauthUsageSummary](t, w.Body.Bytes())
	if response.Data.Provider != codexauth.ChannelType || response.Data.PlanType != "pro" || len(response.Data.Windows) != 3 {
		t.Fatalf("usage summary = %#v", response.Data)
	}
	primaryQuotaCost := response.Data.QuotaCostUsage.FindWindow("codex|primary")
	if primaryQuotaCost == nil || primaryQuotaCost.StandardCostMicroUSD != 0 ||
		len(response.Data.QuotaCostUsage.Windows) != 3 {
		t.Fatalf("quota cost usage = %#v", response.Data.QuotaCostUsage)
	}
	if response.Data.RateLimitResetCredits == nil || response.Data.RateLimitResetCredits.AvailableCount != 2 ||
		len(response.Data.RateLimitResetCredits.Credits) != 2 ||
		response.Data.RateLimitResetCredits.Credits[1].ExpiresAt == nil ||
		!response.Data.RateLimitResetCredits.Credits[1].ExpiresAt.Equal(time.Date(2030, 1, 3, 4, 5, 6, 0, time.UTC)) {
		t.Fatalf("reset credits = %#v", response.Data.RateLimitResetCredits)
	}
	windows := response.Data.Windows
	if windows[0].LimitName != "codex" || windows[0].Kind != "primary" || windows[0].UsedPercent != 29 || windows[0].RemainingPercent != 71 {
		t.Fatalf("primary window = %#v", windows[0])
	}
	if windows[1].LimitName != "gpt-reserve" || windows[1].Kind != "primary" || windows[1].RemainingPercent != 90 {
		t.Fatalf("additional primary window = %#v", windows[1])
	}
	if windows[2].LimitName != "gpt-reserve" || windows[2].Kind != "secondary" || windows[2].RemainingPercent != 0 {
		t.Fatalf("additional secondary window = %#v", windows[2])
	}
	listContext, listResponse := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
	server.HandleChannels(listContext)
	list := mustParseAPIResponse[[]ChannelWithCooldown](t, listResponse.Body.Bytes())
	if len(list.Data) != 1 || list.Data[0].OAuthUsage == nil ||
		list.Data[0].OAuthUsage.Provider != codexauth.ChannelType || len(list.Data[0].OAuthUsage.Windows) != 3 ||
		list.Data[0].OAuthUsage.QuotaCostUsage.FindWindow("codex|primary") == nil ||
		list.Data[0].OAuthUsage.RateLimitResetCredits == nil ||
		list.Data[0].OAuthUsage.RateLimitResetCredits.AvailableCount != 2 {
		t.Fatalf("persisted Codex usage = %+v", list.Data)
	}
}

/**
 * @brief Codex SSE 同时采集主额度和附加额度窗口。
 * @param t Go 测试上下文
 */
func TestCodexPassiveUsageParsesAdditionalRateLimits(t *testing.T) {
	t.Parallel()
	sampledAt := time.Date(2026, time.August, 29, 13, 34, 37, 0, time.UTC)
	payload := []byte(`{
		"type":"codex.rate_limits",
		"plan_type":"pro",
		"rate_limits":{
			"allowed":true,
			"limit_reached":false,
			"primary":{"used_percent":16,"window_minutes":10080,"reset_after_seconds":492244,"reset_at":1788504406},
			"secondary":null
		},
		"code_review_rate_limits":null,
		"additional_rate_limits":{
			"gpt-reserve":{
				"allowed":true,
				"limit_reached":false,
				"primary":{"used_percent":3,"window_minutes":300,"reset_after_seconds":11794,"reset_at":1788023956},
				"secondary":{"used_percent":2,"window_minutes":10080,"reset_after_seconds":520633,"reset_at":1788532795}
			}
		},
		"credits":{"has_credits":false,"unlimited":false,"balance":"0"},
		"promo":null
	}`)
	update, ok := sampleCodexPassiveUsageEvent(payload, sampledAt, "")
	if !ok {
		t.Fatal("Codex rate-limit event should produce a passive usage update")
	}
	if len(update.Windows) != 3 {
		t.Fatalf("passive usage windows = %d, want 3: %#v", len(update.Windows), update.Windows)
	}
	want := map[string]struct {
		windowSeconds int64
		usedPercent   float64
	}{
		"codex|primary":         {604800, 16},
		"gpt-reserve|primary":   {18000, 3},
		"gpt-reserve|secondary": {604800, 2},
	}
	for _, window := range update.Windows {
		key := strings.ToLower(strings.TrimSpace(window.LimitName)) + "|" + strings.ToLower(strings.TrimSpace(window.Kind))
		expect, exists := want[key]
		if !exists {
			t.Fatalf("unexpected passive usage window: %#v", window)
		}
		if window.LimitWindowSeconds != expect.windowSeconds || window.UsedPercent != expect.usedPercent {
			t.Fatalf("passive usage window %q = %#v, want %d seconds and %.1f%%", key, window, expect.windowSeconds, expect.usedPercent)
		}
		delete(want, key)
	}
	if len(want) != 0 {
		t.Fatalf("passive usage windows missing identities: %#v", want)
	}
}

func TestCodexPassiveUsageActiveLimitHeaderDropsDuplicateFields(t *testing.T) {
	t.Parallel()
	sampledAt := time.Date(2026, time.August, 29, 14, 5, 25, 0, time.UTC)
	headers := http.Header{
		"X-Codex-Active-Limit":                                  []string{"base_model_inference"},
		"X-Codex-Base-Model-Inference-Limit-Name":               []string{"gpt-reserve"},
		"X-Codex-Primary-Used-Percent":                          []string{"3"},
		"X-Codex-Primary-Window-Minutes":                        []string{"300"},
		"X-Codex-Primary-Reset-At":                              []string{"1788023956"},
		"X-Codex-Secondary-Used-Percent":                        []string{"2"},
		"X-Codex-Secondary-Window-Minutes":                      []string{"10080"},
		"X-Codex-Secondary-Reset-At":                            []string{"1788532795"},
		"X-Codex-Base-Model-Inference-Primary-Used-Percent":     []string{"3"},
		"X-Codex-Base-Model-Inference-Primary-Window-Minutes":   []string{"300"},
		"X-Codex-Base-Model-Inference-Primary-Reset-At":         []string{"1788023956"},
		"X-Codex-Base-Model-Inference-Secondary-Used-Percent":   []string{"2"},
		"X-Codex-Base-Model-Inference-Secondary-Window-Minutes": []string{"10080"},
		"X-Codex-Base-Model-Inference-Secondary-Reset-At":       []string{"1788532795"},
	}
	update, ok := sampleCodexPassiveUsage(headers, sampledAt, "")
	if !ok || len(update.Windows) != 2 {
		t.Fatalf("header usage = (%#v, %t), want one Reserve primary and one secondary window", update, ok)
	}
	for _, window := range update.Windows {
		if window.LimitName != "gpt-reserve" {
			t.Fatalf("header usage created phantom limit group: %#v", window)
		}
	}
	if len(update.ReplaceScopes) != 1 || update.ReplaceScopes[0] != "base-model-inference" {
		t.Fatalf("header replacement scopes = %#v, want only base-model-inference", update.ReplaceScopes)
	}
	current := &codexauth.PassiveUsage{
		SampledAt: sampledAt.Add(-time.Minute).Format(time.RFC3339Nano),
		Windows: []codexauth.PassiveUsageWindow{{
			Scope: "codex", LimitName: "codex", Kind: "primary", UsedPercent: 21,
			LimitWindowSeconds: 604800, ResetAt: 1788504406,
			SampledAt: sampledAt.Add(-time.Minute).Format(time.RFC3339Nano),
		}},
	}
	merged, changed := mergeCodexPassiveUsageWithScopes(current, update.Windows, sampledAt, update.ReplaceScopes)
	if !changed || len(merged.Windows) != 3 {
		t.Fatalf("Reserve-only header removed main Codex window: (changed=%t, %#v)", changed, merged)
	}
	if merged.Windows[0].LimitName != "codex" || merged.Windows[0].Kind != "primary" {
		t.Fatalf("main Codex window was not retained: %#v", merged.Windows)
	}
}

func TestCodexPassiveUsagePremiumHeaderReplacesMissingSecondary(t *testing.T) {
	t.Parallel()
	sampledAt := time.Date(2026, time.August, 30, 5, 15, 28, 0, time.UTC)
	headers := http.Header{
		"X-Codex-Active-Limit":             []string{"premium"},
		"X-Codex-Primary-Used-Percent":     []string{"3"},
		"X-Codex-Primary-Window-Minutes":   []string{"10080"},
		"X-Codex-Primary-Reset-At":         []string{"1788647017"},
		"X-Codex-Secondary-Used-Percent":   []string{"0"},
		"X-Codex-Secondary-Window-Minutes": []string{"0"},
		"X-Codex-Secondary-Reset-At":       []string{""},
	}
	update, ok := sampleCodexPassiveUsage(headers, sampledAt, "")
	if !ok || len(update.Windows) != 1 || oauthcost.Key(update.Windows[0].LimitName, update.Windows[0].Kind) != "codex|primary" {
		t.Fatalf("premium Pro header usage = (%#v, %t), want only codex primary", update, ok)
	}
	if len(update.ReplaceScopes) != 1 || update.ReplaceScopes[0] != "codex" {
		t.Fatalf("premium Pro replacement scopes = %#v, want codex", update.ReplaceScopes)
	}

	oldSampledAt := sampledAt.Add(-time.Minute)
	current := &codexauth.PassiveUsage{
		SampledAt: oldSampledAt.Format(time.RFC3339Nano),
		Windows: []codexauth.PassiveUsageWindow{
			{Scope: "codex", LimitName: "codex", Kind: "primary", UsedPercent: 2, LimitWindowSeconds: 604800, ResetAt: 1788647017, SampledAt: oldSampledAt.Format(time.RFC3339Nano)},
			{Scope: "codex", LimitName: "codex", Kind: "secondary", UsedPercent: 1, LimitWindowSeconds: 604800, ResetAt: 1788646885, SampledAt: oldSampledAt.Format(time.RFC3339Nano)},
		},
	}
	merged, changed := mergeCodexPassiveUsageWithScopes(current, update.Windows, sampledAt, update.ReplaceScopes)
	if !changed || len(merged.Windows) != 1 || oauthcost.Key(merged.Windows[0].LimitName, merged.Windows[0].Kind) != "codex|primary" {
		t.Fatalf("premium Pro stale secondary merge = (changed=%t, %#v), want secondary removed", changed, merged)
	}
}

func TestCodexPassiveUsagePremiumTeamHeaderKeepsBothMainWindows(t *testing.T) {
	t.Parallel()
	sampledAt := time.Date(2026, time.August, 30, 5, 16, 43, 0, time.UTC)
	headers := http.Header{
		"X-Codex-Active-Limit":             []string{"premium"},
		"X-Codex-Plan-Type":                []string{"team"},
		"X-Codex-Primary-Used-Percent":     []string{"0"},
		"X-Codex-Primary-Window-Minutes":   []string{"300"},
		"X-Codex-Primary-Reset-At":         []string{"1788085003"},
		"X-Codex-Secondary-Used-Percent":   []string{"0"},
		"X-Codex-Secondary-Window-Minutes": []string{"10080"},
		"X-Codex-Secondary-Reset-At":       []string{"1788671803"},
	}
	update, ok := sampleCodexPassiveUsage(headers, sampledAt, "")
	if !ok || len(update.Windows) != 2 {
		t.Fatalf("premium Team header usage = (%#v, %t), want two main windows", update, ok)
	}
	if len(update.ReplaceScopes) != 1 || update.ReplaceScopes[0] != "codex" {
		t.Fatalf("premium Team replacement scopes = %#v, want codex", update.ReplaceScopes)
	}
	windows := make(map[string]codexauth.PassiveUsageWindow, len(update.Windows))
	for _, window := range update.Windows {
		windows[oauthcost.Key(window.LimitName, window.Kind)] = window
	}
	if windows["codex|primary"].LimitWindowSeconds != 18_000 || windows["codex|secondary"].LimitWindowSeconds != 604800 {
		t.Fatalf("premium Team main windows = %#v, want 5h primary and 7d secondary", windows)
	}
}

func TestCodexPassiveUsageCompleteEventRemovesMissingWindow(t *testing.T) {
	t.Parallel()
	oldSampledAt := time.Date(2026, time.August, 29, 14, 0, 0, 0, time.UTC)
	newSampledAt := oldSampledAt.Add(5 * time.Minute)
	current := &codexauth.PassiveUsage{
		SampledAt: oldSampledAt.Format(time.RFC3339Nano),
		Windows: []codexauth.PassiveUsageWindow{
			{Scope: "codex", LimitName: "codex", Kind: "primary", UsedPercent: 15, LimitWindowSeconds: 604800, ResetAt: 1788504406, SampledAt: oldSampledAt.Format(time.RFC3339Nano)},
			{Scope: "codex", LimitName: "codex", Kind: "secondary", UsedPercent: 2, LimitWindowSeconds: 604800, ResetAt: 1788532795, SampledAt: oldSampledAt.Format(time.RFC3339Nano)},
			{Scope: "gpt-reserve", LimitName: "gpt-reserve", Kind: "primary", UsedPercent: 2, LimitWindowSeconds: 18000, ResetAt: 1788023956, SampledAt: oldSampledAt.Format(time.RFC3339Nano)},
			{Scope: "gpt-reserve", LimitName: "gpt-reserve", Kind: "secondary", UsedPercent: 1, LimitWindowSeconds: 604800, ResetAt: 1788532795, SampledAt: oldSampledAt.Format(time.RFC3339Nano)},
		},
	}
	update, ok := sampleCodexPassiveUsageEvent([]byte(`{"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":16,"window_minutes":10080,"reset_at":1788504406},"secondary":null},"additional_rate_limits":{"gpt-reserve":{"primary":{"used_percent":3,"window_minutes":300,"reset_at":1788023956},"secondary":{"used_percent":2,"window_minutes":10080,"reset_at":1788532795}}}}`), newSampledAt, "")
	if !ok {
		t.Fatal("complete Codex event should produce an update")
	}
	merged, changed := mergeCodexPassiveUsageWithScopes(current, update.Windows, newSampledAt, update.ReplaceScopes)
	if !changed || len(merged.Windows) != 3 {
		t.Fatalf("merged passive usage = (changed=%t, %#v), want stale secondary removed", changed, merged)
	}
	for _, window := range merged.Windows {
		if oauthcost.Key(window.LimitName, window.Kind) == "codex|secondary" {
			t.Fatalf("stale codex secondary window survived complete event: %#v", merged.Windows)
		}
	}
}

func TestLatestCodexOAuthUsageIgnoresPassiveOnlyWindows(t *testing.T) {
	t.Parallel()
	activeSampledAt := time.Date(2026, time.August, 29, 13, 40, 0, 0, time.UTC)
	passiveSampledAt := activeSampledAt.Add(time.Minute)
	active := &oauthUsageSummary{
		Provider: codexauth.ChannelType,
		PlanType: "pro",
		Windows: []oauthUsageWindow{
			{LimitName: "codex", Kind: "primary", UsedPercent: 14, RemainingPercent: 86, LimitWindowSeconds: 604800, ResetAt: 1788504406},
			{LimitName: "gpt-reserve", Kind: "primary", UsedPercent: 0, RemainingPercent: 100, LimitWindowSeconds: 18000, ResetAt: 1788023956},
			{LimitName: "gpt-reserve", Kind: "secondary", UsedPercent: 1, RemainingPercent: 99, LimitWindowSeconds: 604800, ResetAt: 1788532795},
		},
	}
	passive := &oauthUsageSummary{
		Provider: codexauth.ChannelType,
		Windows: []oauthUsageWindow{
			{LimitName: "codex", Kind: "primary", UsedPercent: 15, RemainingPercent: 85, LimitWindowSeconds: 3600, ResetAt: 99},
			{LimitName: "gpt-reserve", Kind: "primary", UsedPercent: 3, RemainingPercent: 97, LimitWindowSeconds: 18000, ResetAt: 1788023956},
			{LimitName: "gpt-reserve", Kind: "secondary", UsedPercent: 2, RemainingPercent: 98, LimitWindowSeconds: 604800, ResetAt: 1788532795},
			{LimitName: "codex", Kind: "secondary", UsedPercent: 2, RemainingPercent: 98, LimitWindowSeconds: 604800, ResetAt: 1788532795},
		},
	}
	merged := latestOAuthUsage(active, activeSampledAt, passive, passiveSampledAt.Format(time.RFC3339Nano), nil)
	if merged == nil || len(merged.Windows) != 3 {
		t.Fatalf("merged Codex windows = %#v, want the 3 official windows only", merged)
	}
	weekly := 0
	want := map[string]float64{
		"codex|primary":         14,
		"gpt-reserve|primary":   3,
		"gpt-reserve|secondary": 2,
	}
	for _, window := range merged.Windows {
		if window.LimitWindowSeconds == 7*24*60*60 {
			weekly++
		}
		key := oauthcost.Key(window.LimitName, window.Kind)
		if used, ok := want[key]; !ok || window.UsedPercent != used {
			t.Fatalf("merged Codex window %q = %#v", key, window)
		}
		if key == "codex|primary" && (window.LimitWindowSeconds != 604800 || window.ResetAt != 1788504406) {
			t.Fatalf("passive sample changed official Codex window boundary: %#v", window)
		}
		delete(want, key)
	}
	if weekly != 2 || len(want) != 0 {
		t.Fatalf("merged Codex weekly windows=%d missing=%#v", weekly, want)
	}
}

/**
 * @brief 官方快照已移除的 Anthropic 窗口不能被更早采样的被动读数复活，更新的被动独有窗口仍追加。
 * @param t Go 测试上下文
 */
func TestLatestAnthropicOAuthUsageDropsPassiveOnlyWindowsOlderThanActive(t *testing.T) {
	t.Parallel()
	activeSampledAt := time.Date(2026, time.November, 19, 8, 47, 0, 0, time.UTC)
	active := &oauthUsageSummary{Provider: anthropicauth.ChannelType, Windows: []oauthUsageWindow{
		{Kind: "five_hour", UsedPercent: 0, RemainingPercent: 100, LimitWindowSeconds: 18000},
		{Kind: "seven_day", UsedPercent: 42, RemainingPercent: 58, LimitWindowSeconds: 604800},
	}}
	for _, tc := range []struct {
		name           string
		fableSampledAt time.Time
		wantFable      bool
	}{
		{name: "older than active snapshot", fableSampledAt: activeSampledAt.Add(-3 * 24 * time.Hour)},
		{name: "stale utilization", fableSampledAt: time.Time{}},
		{name: "newer than active snapshot", fableSampledAt: activeSampledAt.Add(time.Minute), wantFable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			passiveSampledAt := activeSampledAt.Add(time.Hour)
			passive := &oauthUsageSummary{Provider: anthropicauth.ChannelType, Windows: []oauthUsageWindow{
				{Kind: "five_hour", UsedPercent: 10, RemainingPercent: 90, LimitWindowSeconds: 18000, SampledAt: passiveSampledAt},
				{LimitName: "Claude Fable", Kind: "seven_day_fable", UsedPercent: 1, RemainingPercent: 99, LimitWindowSeconds: 604800, SampledAt: tc.fableSampledAt},
			}}
			merged := latestOAuthUsage(active, activeSampledAt, passive, passiveSampledAt.Format(time.RFC3339Nano), nil)
			got := map[string]float64{}
			for _, window := range merged.Windows {
				got[oauthcost.Key(window.LimitName, window.Kind)] = window.UsedPercent
			}
			want := map[string]float64{"|five_hour": 10, "|seven_day": 42}
			if tc.wantFable {
				want["claude fable|seven_day_fable"] = 1
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("merged Anthropic windows = %v, want %v", got, want)
			}
		})
	}
}

func TestLatestCodexOAuthUsageRequiresSameQuotaPeriod(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, time.September, 5, 0, 0, 0, 0, time.UTC)
	resetAt := base.Add(24 * time.Hour).Unix()
	for _, tc := range []struct {
		name     string
		seconds  int64
		resetAt  int64
		wantUsed float64
	}{
		{name: "same period with reset jitter", seconds: 604800, resetAt: resetAt + 60, wantUsed: 80},
		{name: "five-hour usage cannot replace weekly", seconds: 18000, resetAt: resetAt, wantUsed: 20},
		{name: "next weekly period", seconds: 604800, resetAt: resetAt + 604800, wantUsed: 20},
		{name: "unknown reset", seconds: 604800, resetAt: 0, wantUsed: 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active := &oauthUsageSummary{Provider: "codex", Windows: []oauthUsageWindow{{
				LimitName: "codex", Kind: "primary", LimitWindowSeconds: 604800,
				ResetAt: resetAt, UsedPercent: 20, RemainingPercent: 80,
			}}}
			passive := &oauthUsageSummary{Provider: "codex", Windows: []oauthUsageWindow{{
				LimitName: "codex", Kind: "primary", LimitWindowSeconds: tc.seconds,
				ResetAt: tc.resetAt, UsedPercent: 80, RemainingPercent: 20,
			}}}
			got := latestOAuthUsage(active, base, passive, base.Add(time.Minute).Format(time.RFC3339Nano), nil)
			if len(got.Windows) != 1 || got.Windows[0].UsedPercent != tc.wantUsed ||
				got.Windows[0].RemainingPercent != 100-tc.wantUsed || got.Windows[0].ResetAt != resetAt ||
				got.Windows[0].LimitWindowSeconds != 604800 {
				t.Fatalf("merged quota period = %+v", got.Windows)
			}
		})
	}
}

func TestHandleChannelsQuotaCostSurvivesLogCleanup(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	resetAt := now.Add(4 * 24 * time.Hour)
	snapshot, err := json.Marshal(persistedOAuthUsageSnapshot{
		RequestedAt: now.Format(time.RFC3339Nano), SampledAt: now.Format(time.RFC3339Nano),
		Summary: oauthUsageSummary{Provider: "codex", PlanType: "plus", Windows: []oauthUsageWindow{{
			LimitName: "codex", Kind: "secondary", LimitWindowSeconds: 604800,
			ResetAt: resetAt.Unix(), UsedPercent: 30, RemainingPercent: 70,
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cutAt := now.Add(-24 * time.Hour)
	credential := &codexauth.Credential{
		Type: "codex", AccessToken: "ledger-retention", RefreshToken: "ledger-retention-refresh", PlanType: "plus",
		Expired: now.Add(24 * time.Hour).Format(time.RFC3339), OAuthUsage: snapshot,
		QuotaCostUsage: &oauthcost.Usage{Windows: []*oauthcost.Window{{
			Key: "codex|secondary", Family: oauthcost.FamilyCodex, WindowSeconds: 604800,
			StartedAt: resetAt.Add(-7 * 24 * time.Hour).Unix(), ResetAt: resetAt.Unix(),
			CountFromAt: cutAt.Unix(),
		}}},
	}
	raw, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	channel, err := store.CreateConfig(ctx, &model.Config{
		Name: "Codex ledger retention", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: raw,
		URLs: model.ChannelURLs{{URL: "https://example.test"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	seedQuotaLedger(t, store, channel.ID, now.Add(-2*24*time.Hour), "gpt-5.6-sol", 2_000_000)
	if err := store.CleanupLogsBefore(ctx, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	listedCost := func() int64 {
		t.Helper()
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
		server.HandleChannels(c)
		list := mustParseAPIResponse[[]ChannelWithCooldown](t, w.Body.Bytes())
		if w.Code != http.StatusOK || len(list.Data) != 1 || list.Data[0].OAuthUsage == nil || len(list.Data[0].OAuthUsage.Windows) != 1 {
			t.Fatalf("channel list status=%d response=%#v", w.Code, list)
		}
		usage := list.Data[0].OAuthUsage
		window := usage.Windows[0]
		view := usage.QuotaCostUsage.FindWindow("codex|secondary")
		if window.StandardCostMicroUSD == nil || view == nil || *window.StandardCostMicroUSD != view.StandardCostMicroUSD {
			t.Fatalf("inconsistent weekly cost: window=%#v view=%#v", window, view)
		}
		return view.StandardCostMicroUSD
	}
	if got := listedCost(); got != 0 {
		t.Fatalf("cost while truncated = %d, want 0", got)
	}
	cfg, err := store.GetConfig(ctx, channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	credential.QuotaCostUsage.Windows[0].CountFromAt = 0
	restored, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	updated, err := store.CompareAndSwapOAuthUsage(ctx, channel.ID, model.AuthTypeCodexOAuth, cfg.OAuthCredential, restored)
	if err != nil || !updated {
		t.Fatalf("restore CAS = (%v, %v)", updated, err)
	}
	if got := listedCost(); got != 2_000_000 {
		t.Fatalf("weekly cost lost after log cleanup and restore = %d, want 2_000_000", got)
	}
}

func TestHandleChannelsCodexQuotaUsesCurrentPassivePeriod(t *testing.T) {
	t.Parallel()
	base := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name     string
		kind     string
		duration time.Duration
		stale    bool
		cost     int64
	}{
		{name: "five-hour rollover", kind: "primary", duration: 5 * time.Hour, cost: 5_697_691},
		{name: "weekly rollover", kind: "secondary", duration: 7 * 24 * time.Hour, cost: 53_408_956},
		{name: "new sibling cannot promote an old sample", kind: "primary", duration: 5 * time.Hour, stale: true, cost: 5_697_691},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			activeAt := base.Add(-2 * time.Hour)
			oldReset := base.Add(-40 * time.Minute)
			newReset := oldReset.Add(tc.duration + 30*time.Minute)
			passiveAt := base
			wantUsed := float64(46)
			wantReset := newReset
			if tc.stale {
				oldReset = base.Add(time.Hour)
				newReset = oldReset
				passiveAt = activeAt.Add(-time.Minute)
				wantUsed = 100
				wantReset = oldReset
			}
			seconds := int64(tc.duration / time.Second)
			snapshot, err := json.Marshal(persistedOAuthUsageSnapshot{
				RequestedAt: activeAt.Format(time.RFC3339Nano), SampledAt: activeAt.Format(time.RFC3339Nano),
				Summary: oauthUsageSummary{
					Provider: "codex", PlanType: "plus",
					Windows: []oauthUsageWindow{{
						LimitName: "codex", Kind: tc.kind, LimitWindowSeconds: seconds,
						ResetAt: oldReset.Unix(), UsedPercent: 100, RemainingPercent: 0,
					}},
					RateLimitResetCredits: &codexQuotaResetCredits{AvailableCount: 2},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			credential := &codexauth.Credential{
				Type: "codex", AccessToken: "quota-test", PlanType: "plus", OAuthUsage: snapshot,
				RefreshToken: "quota-refresh-test", Expired: base.Add(24 * time.Hour).Format(time.RFC3339),
				PassiveUsage: &codexauth.PassiveUsage{
					SampledAt: base.Format(time.RFC3339Nano),
					Windows: []codexauth.PassiveUsageWindow{
						{Scope: "codex", LimitName: "codex", Kind: tc.kind, LimitWindowSeconds: seconds,
							ResetAt: newReset.Unix(), UsedPercent: 46, SampledAt: passiveAt.Format(time.RFC3339Nano)},
						{Scope: "gpt-reserve", LimitName: "gpt-reserve", Kind: "primary", LimitWindowSeconds: 604800,
							ResetAt: base.Add(7 * 24 * time.Hour).Unix(), SampledAt: base.Format(time.RFC3339Nano)},
					},
				},
				QuotaCostUsage: &oauthcost.Usage{Windows: []*oauthcost.Window{{
					Key: oauthcost.Key("codex", tc.kind), Family: oauthcost.FamilyCodex, WindowSeconds: seconds,
					StartedAt: newReset.Add(-tc.duration - 3*time.Minute).Unix(), ResetAt: newReset.Add(-3 * time.Minute).Unix(),
				}}},
			}
			raw, err := credential.JSON()
			if err != nil {
				t.Fatal(err)
			}
			channel, err := store.CreateConfig(context.Background(), &model.Config{
				Name: "Codex quota rollover", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: raw,
				URLs: model.ChannelURLs{{URL: "https://example.test"}}, Enabled: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			seedQuotaLedger(t, store, channel.ID, newReset.Add(-tc.duration-3*time.Minute), "gpt-5.6-sol", tc.cost)
			c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
			server.HandleChannels(c)
			list := mustParseAPIResponse[[]ChannelWithCooldown](t, w.Body.Bytes())
			if w.Code != http.StatusOK || len(list.Data) != 1 || list.Data[0].OAuthUsage == nil {
				t.Fatalf("channel list status=%d response=%#v", w.Code, list)
			}
			usage := list.Data[0].OAuthUsage
			if len(usage.Windows) != 1 || usage.RateLimitResetCredits == nil || usage.RateLimitResetCredits.AvailableCount != 2 {
				t.Fatalf("official windows and reset credits changed: %#v", usage)
			}
			window := usage.Windows[0]
			if window.Kind != tc.kind || window.LimitWindowSeconds != seconds || window.UsedPercent != wantUsed ||
				window.RemainingPercent != 100-wantUsed || window.ResetAt != wantReset.Unix() ||
				window.StandardCostMicroUSD == nil || *window.StandardCostMicroUSD != tc.cost {
				t.Fatalf("wrong quota period or accumulated cost: %#v", window)
			}
			persisted, err := store.GetConfig(context.Background(), channel.ID)
			if err != nil || persisted.OAuthCredential != raw {
				t.Fatalf("listing changed persisted quota history: %v", err)
			}
		})
	}
}

// Business accounts can restart the weekly period early together with a new
// 5h period. A newer passive sample accepted by the cost ledger must replace
// the official snapshot's unfinished period, or the window loses its cost.
func TestHandleChannelsCodexQuotaFollowsEarlyWeeklyReset(t *testing.T) {
	t.Parallel()
	const week = 7 * 24 * time.Hour
	for _, tc := range []struct {
		name          string
		ledgerFollows bool
	}{
		{name: "ledger restarted the week", ledgerFollows: true},
		{name: "ledger kept the official week"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			base := time.Now().UTC().Truncate(time.Second)
			activeAt := base.Add(-3 * 24 * time.Hour)
			oldWeeklyReset := base.Add(3 * 24 * time.Hour)
			newStart := base.Add(-10 * time.Minute)
			snapshot, err := json.Marshal(persistedOAuthUsageSnapshot{
				RequestedAt: activeAt.Format(time.RFC3339Nano), SampledAt: activeAt.Format(time.RFC3339Nano),
				Summary: oauthUsageSummary{
					Provider: "codex", PlanType: "team",
					Windows: []oauthUsageWindow{
						{LimitName: "codex", Kind: "primary", LimitWindowSeconds: 18000,
							ResetAt: activeAt.Add(time.Hour).Unix(), UsedPercent: 66, RemainingPercent: 34},
						{LimitName: "codex", Kind: "secondary", LimitWindowSeconds: 604800,
							ResetAt: oldWeeklyReset.Unix(), UsedPercent: 56, RemainingPercent: 44},
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			passiveWindows := []codexauth.PassiveUsageWindow{
				{Scope: "codex", LimitName: "codex", Kind: "primary", UsedPercent: 100, LimitWindowSeconds: 18000,
					ResetAt: newStart.Add(5 * time.Hour).Unix(), SampledAt: newStart.Format(time.RFC3339Nano)},
				{Scope: "codex", LimitName: "codex", Kind: "secondary", UsedPercent: 16, LimitWindowSeconds: 604800,
					ResetAt: newStart.Add(week).Unix(), SampledAt: newStart.Format(time.RFC3339Nano)},
			}
			oldUsed := float64(56)
			credential := &codexauth.Credential{
				Type: codexauth.ChannelType, AccessToken: "at", RefreshToken: "rt", AccountID: "account-early-weekly",
				PlanType: "team", Expired: base.Add(24 * time.Hour).Format(time.RFC3339), OAuthUsage: snapshot,
				QuotaCostUsage: &oauthcost.Usage{Windows: []*oauthcost.Window{{
					Key: "codex|secondary", Family: oauthcost.FamilyCodex, WindowSeconds: 604800,
					StartedAt: oldWeeklyReset.Add(-week).Unix(), ResetAt: oldWeeklyReset.Unix(),
					SampledUpstreamUsedPercent: &oldUsed, SampledUpstreamAtUnixNano: activeAt.UnixNano(),
				}}},
			}
			if !tc.ledgerFollows {
				// The passive sample reached the display without the ledger adopting it.
				credential.PassiveUsage = &codexauth.PassiveUsage{
					SampledAt: newStart.Format(time.RFC3339Nano), Windows: passiveWindows,
				}
			}
			raw, err := credential.JSON()
			if err != nil {
				t.Fatal(err)
			}
			channel, err := store.CreateConfig(context.Background(), &model.Config{
				Name: "Codex early weekly reset", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: raw,
				URLs: model.ChannelURLs{{URL: "https://example.test"}}, Enabled: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			seedQuotaLedger(t, store, channel.ID, base.Add(-2*24*time.Hour), "gpt-5.5", 50_000_000)
			seedQuotaLedger(t, store, channel.ID, newStart.Add(time.Minute), "gpt-5.5", 11_100_000)
			if tc.ledgerFollows {
				manager := newCodexCredentialManager(codexauth.NewService(nil), store, nil, nil)
				if updated, err := manager.updatePassiveUsage(context.Background(), channel, codexPassiveUsageUpdate{
					SampledAt: newStart.Format(time.RFC3339Nano), Windows: passiveWindows,
				}); err != nil || !updated {
					t.Fatalf("persist passive quota = (%v, %v)", updated, err)
				}
			}

			c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
			server.HandleChannels(c)
			list := mustParseAPIResponse[[]ChannelWithCooldown](t, w.Body.Bytes())
			if w.Code != http.StatusOK || len(list.Data) != 1 || list.Data[0].OAuthUsage == nil {
				t.Fatalf("channel list status=%d response=%#v", w.Code, list)
			}
			var weekly *oauthUsageWindow
			for i := range list.Data[0].OAuthUsage.Windows {
				if list.Data[0].OAuthUsage.Windows[i].Kind == "secondary" {
					weekly = &list.Data[0].OAuthUsage.Windows[i]
				}
			}
			wantUsed, wantReset, wantCost := float64(56), oldWeeklyReset.Unix(), int64(61_100_000)
			if tc.ledgerFollows {
				wantUsed, wantReset, wantCost = 16, newStart.Add(week).Unix(), 11_100_000
			}
			if weekly == nil || weekly.UsedPercent != wantUsed || weekly.ResetAt != wantReset ||
				weekly.StandardCostMicroUSD == nil || *weekly.StandardCostMicroUSD != wantCost {
				t.Fatalf("weekly window = %#v, want used=%v reset=%d cost=%d", weekly, wantUsed, wantReset, wantCost)
			}
		})
	}
}

func TestHandleChannelsCodexQuotaFollowsDurationChanges(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	base := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name            string
		activeDuration  time.Duration
		passiveDuration time.Duration
		resetOffset     time.Duration
		sampleOffset    time.Duration
		siblingName     string
		wantPassive     bool
	}{
		{name: "month to week", activeDuration: 30 * day, passiveDuration: 7 * day, resetOffset: 6 * day, wantPassive: true},
		{name: "week to month", activeDuration: 7 * day, passiveDuration: 30 * day, resetOffset: 28 * day, wantPassive: true},
		{name: "week to five hours", activeDuration: 7 * day, passiveDuration: 5 * time.Hour, resetOffset: 4 * time.Hour, wantPassive: true},
		{name: "new period starts at sample", activeDuration: 30 * day, passiveDuration: 7 * day, resetOffset: 7 * day, wantPassive: true},
		{name: "older window despite newer sibling", activeDuration: 30 * day, passiveDuration: 7 * day, resetOffset: 6 * day, sampleOffset: -3 * time.Hour},
		{name: "equally old window", activeDuration: 30 * day, passiveDuration: 7 * day, resetOffset: 6 * day, sampleOffset: -2 * time.Hour},
		{name: "future period", activeDuration: 30 * day, passiveDuration: 7 * day, resetOffset: 7*day + time.Second},
		{name: "period ends at sample", activeDuration: 30 * day, passiveDuration: 7 * day},
		{name: "expired period", activeDuration: 30 * day, passiveDuration: 7 * day, resetOffset: -time.Second},
		{name: "unknown duration", activeDuration: 30 * day, resetOffset: 6 * day},
		{name: "weekly slot migration needs a complete layout", activeDuration: 5 * time.Hour, passiveDuration: 7 * day, resetOffset: 6 * day, siblingName: "codex"},
		{name: "independent Reserve week does not block main change", activeDuration: 30 * day, passiveDuration: 7 * day, resetOffset: 6 * day, siblingName: "gpt-reserve", wantPassive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			activeAt := base.Add(-2 * time.Hour)
			oldReset := base.Add(tc.activeDuration / 2)
			newReset := base.Add(tc.resetOffset)
			activeSeconds := int64(tc.activeDuration / time.Second)
			passiveSeconds := int64(tc.passiveDuration / time.Second)
			activeWindows := []oauthUsageWindow{{
				LimitName: "codex", Kind: "primary", LimitWindowSeconds: activeSeconds,
				ResetAt: oldReset.Unix(), UsedPercent: 0, RemainingPercent: 100,
			}}
			if tc.siblingName != "" {
				activeWindows = append(activeWindows, oauthUsageWindow{
					LimitName: tc.siblingName, Kind: "secondary", LimitWindowSeconds: 604800,
					ResetAt: base.Add(6 * day).Unix(), UsedPercent: 10, RemainingPercent: 90,
				})
			}
			snapshot, err := json.Marshal(persistedOAuthUsageSnapshot{
				RequestedAt: activeAt.Format(time.RFC3339Nano), SampledAt: activeAt.Format(time.RFC3339Nano),
				Summary: oauthUsageSummary{
					Provider: "codex", PlanType: "free",
					Windows:               activeWindows,
					RateLimitResetCredits: &codexQuotaResetCredits{AvailableCount: 2},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			wantSeconds, wantReset, wantUsed := activeSeconds, oldReset.Unix(), float64(0)
			if tc.wantPassive {
				wantSeconds, wantReset, wantUsed = passiveSeconds, newReset.Unix(), 2
			}
			const cost = int64(9_182_805)
			credential := &codexauth.Credential{
				Type: "codex", AccessToken: "quota-test", PlanType: "self_serve_business_prolite", OAuthUsage: snapshot,
				RefreshToken: "quota-refresh-test", Expired: base.Add(24 * time.Hour).Format(time.RFC3339),
				PassiveUsage: &codexauth.PassiveUsage{
					SampledAt: base.Format(time.RFC3339Nano),
					Windows: []codexauth.PassiveUsageWindow{
						{Scope: "codex", LimitName: "codex", Kind: "primary", LimitWindowSeconds: passiveSeconds,
							ResetAt: newReset.Unix(), UsedPercent: 2, SampledAt: base.Add(tc.sampleOffset).Format(time.RFC3339Nano)},
						{Scope: "gpt-reserve", LimitName: "gpt-reserve", Kind: "primary", LimitWindowSeconds: 604800,
							ResetAt: base.Add(7 * day).Unix(), SampledAt: base.Format(time.RFC3339Nano)},
					},
				},
				QuotaCostUsage: &oauthcost.Usage{Windows: []*oauthcost.Window{{
					Key: "codex|primary", Family: oauthcost.FamilyCodex, WindowSeconds: wantSeconds,
					StartedAt: wantReset - wantSeconds, ResetAt: wantReset,
				}}},
			}
			raw, err := credential.JSON()
			if err != nil {
				t.Fatal(err)
			}
			channel, err := store.CreateConfig(context.Background(), &model.Config{
				Name: "Codex quota duration change", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: raw,
				URLs: model.ChannelURLs{{URL: "https://example.test"}}, Enabled: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			seedQuotaLedger(t, store, channel.ID, time.Unix(wantReset-wantSeconds, 0), "gpt-5.6-sol", cost)
			c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
			server.HandleChannels(c)
			list := mustParseAPIResponse[[]ChannelWithCooldown](t, w.Body.Bytes())
			if w.Code != http.StatusOK || len(list.Data) != 1 || list.Data[0].OAuthUsage == nil {
				t.Fatalf("channel list status=%d response=%#v", w.Code, list)
			}
			usage := list.Data[0].OAuthUsage
			if len(usage.Windows) != len(activeWindows) || usage.RateLimitResetCredits == nil || usage.RateLimitResetCredits.AvailableCount != 2 {
				t.Fatalf("official window identities or reset credits changed: %#v", usage)
			}
			if tc.siblingName != "" && usage.Windows[1] != activeWindows[1] {
				t.Fatalf("independent sibling changed: %#v", usage.Windows[1])
			}
			window := usage.Windows[0]
			if window.LimitName != "codex" || window.Kind != "primary" || window.LimitWindowSeconds != wantSeconds ||
				window.ResetAt != wantReset || window.UsedPercent != wantUsed || window.RemainingPercent != 100-wantUsed ||
				window.StandardCostMicroUSD == nil || *window.StandardCostMicroUSD != cost {
				t.Fatalf("wrong quota duration, usage or cost: %#v", window)
			}
			persisted, err := store.GetConfig(context.Background(), channel.ID)
			if err != nil || persisted.OAuthCredential != raw {
				t.Fatalf("listing changed persisted quota history: %v", err)
			}
		})
	}
}

func TestAttachOAuthQuotaCostUsageMatchesResetJitter(t *testing.T) {
	t.Parallel()
	displayResetAt := time.Date(2026, time.August, 31, 13, 28, 7, 0, time.UTC).Unix()
	summary := &oauthUsageSummary{
		Provider: codexauth.ChannelType,
		Windows: []oauthUsageWindow{{
			LimitName: "codex", Kind: "primary", UsedPercent: 40, RemainingPercent: 60,
			LimitWindowSeconds: 5 * 60 * 60, ResetAt: displayResetAt,
		}},
	}
	attached := attachOAuthQuotaCostUsage(summary, &oauthcost.CostView{Windows: []oauthcost.WindowCostView{{
		Key: "codex|primary", WindowSeconds: 5 * 60 * 60,
		ResetAt: displayResetAt + 3*60, StandardCostMicroUSD: 2_000_000,
	}}})
	if attached == nil || attached.Windows[0].StandardCostMicroUSD == nil ||
		*attached.Windows[0].StandardCostMicroUSD != 2_000_000 {
		t.Fatalf("cost was hidden inside half-window jitter: %#v", attached)
	}
}

/**
 * @brief 额度采样时间在重置额度查询完成前确定，不包含后者的等待时间
 * @param t 测试上下文
 */
func TestRequestCodexUsageSamplesBeforeResetCreditLookupCompletes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		creditsStarted := make(chan struct{})
		releaseCredits := make(chan struct{})
		client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
			body := `{"rate_limit":{"primary_window":{"used_percent":25,"limit_window_seconds":604800,"reset_at":1894060800}}}`
			if request.URL.String() == codexResetCreditsURL {
				close(creditsStarted)
				<-releaseCredits
				body = `[]`
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    request,
			}, nil
		})}
		result := make(chan *oauthUsageSummary, 1)
		errors := make(chan error, 1)
		go func() {
			summary, err := requestCodexUsage(context.Background(), client, &codexauth.Credential{
				Type: codexauth.ChannelType, AccessToken: "at-sampled-before-credits",
			})
			if err != nil {
				errors <- err
				return
			}
			result <- summary
		}()
		<-creditsStarted
		// 在查询阻塞期间推进虚拟时钟，不依赖宿主机墙钟精度来区分先后。
		time.Sleep(time.Second)
		creditsStillBlockedAt := time.Now().UTC()
		close(releaseCredits)

		select {
		case err := <-errors:
			t.Fatal(err)
		case summary := <-result:
			if len(summary.Windows) != 1 || summary.Windows[0].SampledAt.IsZero() ||
				!summary.Windows[0].SampledAt.Before(creditsStillBlockedAt) {
				t.Fatalf("usage sample time includes reset credit latency: %#v", summary.Windows)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Codex usage request did not finish")
		}
	})
}

func TestHandleOAuthUsageSilentlyFallsBackWhenCodexResetCreditDetailsAreUnavailable(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	credential := &codexauth.Credential{
		Type: "codex", AccessToken: "at-reset-fallback", RefreshToken: "rt-reset-fallback",
		Expired: time.Now().UTC().Add(7 * 24 * time.Hour).Format(time.RFC3339), AccountID: "account-reset-fallback",
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatal(err)
	}
	server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		status := http.StatusOK
		body := `{
			"rate_limit":{"primary_window":{"used_percent":25,"limit_window_seconds":18000}},
			"rate_limit_reset_credits":{"available_count":1}
		}`
		if request.URL.String() == codexResetCreditsURL {
			status = http.StatusNotFound
			body = `{"error":"reset credit details unavailable"}`
		}
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    request,
		}, nil
	})}
	server.codexCredentials = newCodexCredentialManager(
		codexauth.NewService(server.client), store,
		func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil,
	)

	path := fmt.Sprintf("/admin/channels/%d/oauth-usage", channel.ID)
	c, response := newTestContext(t, newRequest(http.MethodPost, path, nil))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channel.ID, 10)}}
	server.HandleOAuthUsage(c)

	if response.Code != http.StatusOK {
		t.Fatalf("usage status=%d body=%s", response.Code, response.Body.String())
	}
	result := mustParseAPIResponse[oauthUsageSummary](t, response.Body.Bytes())
	if result.Data.RateLimitResetCredits == nil || result.Data.RateLimitResetCredits.AvailableCount != 1 ||
		len(result.Data.Warnings) != 0 {
		t.Fatalf("fallback usage = %#v", result.Data)
	}
}

/**
 * @brief 管理端兑换实际最早到期的可用券，刷新额度并清理成本和冷却，不暴露券 ID
 * @param t 测试上下文
 */
func TestHandleResetCodexQuotaConsumesOnceAndRefreshesUsage(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	credential := &codexauth.Credential{
		Type: "codex", AccessToken: "at-reset-secret", RefreshToken: "rt-reset-secret",
		Expired: time.Now().UTC().Add(7 * 24 * time.Hour).Format(time.RFC3339), AccountID: "account-reset",
		QuotaCostUsage: &oauthcost.Usage{
			Windows: []*oauthcost.Window{
				{
					Key: "codex|secondary", WindowSeconds: 7 * 24 * 60 * 60,
					StartedAt: time.Now().Add(-24 * time.Hour).Unix(), ResetAt: time.Now().Add(6 * 24 * time.Hour).Unix(),
				},
				{
					Key: "codex|monthly", WindowSeconds: 30 * 24 * 60 * 60,
					StartedAt: time.Now().Add(-24 * time.Hour).Unix(), ResetAt: time.Now().Add(29 * 24 * time.Hour).Unix(),
				},
			},
		},
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatal(err)
	}
	seedQuotaLedger(t, store, channel.ID, time.Now().Add(-time.Hour), "gpt-5.4", 12_500_000)
	if err := store.SetChannelCooldown(context.Background(), channel.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.SetModelCooldown(context.Background(), channel.ID, "gpt-5.4", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	server.cooldownManager = cooldown.NewManager(store)

	const earliestCreditID = "private-reset-credit-earliest"
	const remainingCredits = `
		{"id":"private-reset-credit-later","reset_type":"codex_rate_limits","status":"available","granted_at":"2026-06-17T00:00:00Z","expires_at":"2100-01-03T04:05:06Z"},
		{"id":"private-reset-credit-permanent","reset_type":"codex_rate_limits","status":"available","granted_at":"2026-06-18T00:00:00Z","expires_at":null},
		{"id":"private-reset-credit-used","reset_type":"codex_rate_limits","status":"redeemed","granted_at":"2026-06-19T00:00:00Z","expires_at":"2100-01-02T00:00:00Z"}
	`
	var detailRequests, consumeRequests atomic.Int32
	server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		switch request.URL.String() {
		case codexResetCreditsURL:
			if detailRequests.Add(1) == 1 {
				return jsonResponse(request, `{"available_count":3,"credits":[`+remainingCredits+`,
					{"id":"`+earliestCreditID+`","reset_type":"codex_rate_limits","status":"available","granted_at":"2026-06-20T00:00:00Z","expires_at":"2100-01-03T05:05:06+02:00"}]}`)
			}
			return jsonResponse(request, `{"available_count":2,"credits":[`+remainingCredits+`]}`)
		case codexResetCreditConsumeURL:
			consumeRequests.Add(1)
			if request.Method != http.MethodPost {
				t.Errorf("consume method = %s", request.Method)
			}
			var payload map[string]string
			if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
				t.Fatalf("decode consume request: %v", err)
			}
			requestID := payload["redeem_request_id"]
			if len(requestID) != 36 || strings.Count(requestID, "-") != 4 {
				t.Errorf("redeem_request_id = %q", requestID)
			}
			if payload["credit_id"] != earliestCreditID {
				t.Errorf("credit_id = %q, want %q", payload["credit_id"], earliestCreditID)
			}
			return jsonResponse(request, `{"code":"reset","windows_reset":2}`)
		case codexUsageURL:
			return jsonResponse(request, `{
				"plan_type":"pro",
				"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_at":1786163635}},
				"rate_limit_reset_credits":{"available_count":2}
			}`)
		default:
			t.Fatalf("unexpected Codex reset request: %s %s", request.Method, request.URL)
			return nil, nil
		}
	})}
	server.codexCredentials = newCodexCredentialManager(
		codexauth.NewService(server.client), store,
		func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil,
	)

	const adminToken = "test-admin-quota-reset"
	server.authService = newTestAuthService(t)
	injectAdminToken(server.authService, adminToken, time.Now().Add(time.Hour))
	router := gin.New()
	server.SetupRoutes(router)
	request := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/admin/channels/%d/codex-quota-reset", channel.ID), nil)
	request.Header.Set("Authorization", "Bearer "+adminToken)
	response := serveHTTP(t, router, request)

	if response.Code != http.StatusOK {
		t.Fatalf("reset status=%d body=%s", response.Code, response.Body.String())
	}
	result := mustParseAPIResponse[codexQuotaResetResponse](t, response.Body.Bytes())
	if !result.Success || !result.Data.Reset || result.Data.Usage == nil || len(result.Data.Usage.Windows) != 1 ||
		result.Data.Usage.Windows[0].RemainingPercent != 100 ||
		len(result.Data.Warnings) != 0 {
		t.Fatalf("reset response = %#v", result.Data)
	}
	remaining := result.Data.Usage.RateLimitResetCredits
	if remaining == nil || remaining.AvailableCount != 2 || len(remaining.Credits) != 2 ||
		!slices.ContainsFunc(remaining.Credits, func(credit codexQuotaResetCredit) bool { return credit.ExpiresAt == nil }) {
		t.Fatalf("remaining reset credits = %#v", remaining)
	}
	if strings.Contains(response.Body.String(), "private-reset-credit-") {
		t.Fatalf("reset response leaked a credit ID: %s", response.Body.String())
	}
	resultPrimary := result.Data.Usage.QuotaCostUsage.FindWindow("codex|primary")
	if resultPrimary == nil || len(result.Data.Usage.QuotaCostUsage.Windows) != 1 ||
		resultPrimary.StandardCostMicroUSD != 0 {
		t.Fatalf("quota cost usage after reset = %#v", result.Data.Usage.QuotaCostUsage)
	}
	if consumeRequests.Load() != 1 || detailRequests.Load() != 2 {
		t.Fatalf("reset requests: consume=%d details=%d", consumeRequests.Load(), detailRequests.Load())
	}
	persisted, err := store.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	persistedCredential, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(persistedCredential.OAuthUsage, []byte("private-reset-credit-")) {
		t.Fatalf("persisted usage leaked a credit ID: %s", persistedCredential.OAuthUsage)
	}
	persistedPrimary := oauthcost.Find(persistedCredential.QuotaCostUsage, "codex|primary")
	if persistedPrimary == nil || len(persistedCredential.QuotaCostUsage.Windows) != 1 {
		t.Fatalf("quota cost usage after reset = %#v", persistedCredential.QuotaCostUsage)
	}
	if cost := quotaCostViewAt(t, store, channel.ID, time.Now()).FindWindow("codex|primary"); cost == nil || cost.StandardCostMicroUSD != 0 {
		t.Fatalf("quota cost after reset = %#v", cost)
	}
	if persisted.CooldownUntil != 0 {
		t.Fatalf("channel cooldown was not cleared: %d", persisted.CooldownUntil)
	}
	modelCooldowns, err := store.GetAllModelCooldowns(context.Background())
	if err != nil || len(modelCooldowns[channel.ID]) != 0 {
		t.Fatalf("model cooldowns after reset = (%#v, %v)", modelCooldowns[channel.ID], err)
	}
}

/**
 * @brief 仅在能明确选择券且上游确认重置成功时清理本地状态
 * @param t 测试上下文
 */
func TestHandleResetCodexQuotaChecksCreditDetailsAndConsumeResult(t *testing.T) {
	t.Parallel()
	const creditID = "private-reset-credit-only"
	const permanentCredit = `{"available_count":1,"credits":[{"id":"` + creditID + `","reset_type":"codex_rate_limits","status":"available","granted_at":"2026-06-17T00:00:00Z","expires_at":null}]}`
	tests := []struct {
		name, credits, consumeResponse, wantID string
		wantStatus                             int
	}{
		{"permanent credit", permanentCredit, `{"code":"reset"}`, creditID, http.StatusOK},
		{"legacy count only", `{"available_count":1}`, `{"code":"success"}`, "", http.StatusOK},
		{"legacy count only with multiple credits", `{"available_count":2}`, "", "", http.StatusConflict},
		{"truncated details", `{"available_count":2,"credits":[{"id":"` + creditID + `","status":"available","expires_at":"2100-01-03T00:00:00Z"}]}`, "", "", http.StatusConflict},
		{"earliest credit missing ID", `{"available_count":2,"credits":[{"id":"` + creditID + `","status":"available","expires_at":"2100-01-03T00:00:00Z"},{"status":"available","expires_at":"2100-01-02T00:00:00Z"}]}`, "", "", http.StatusConflict},
		{"no credit", permanentCredit, `{"code":"no_credit"}`, creditID, http.StatusConflict},
		{"nothing to reset", permanentCredit, `{"code":"nothing_to_reset"}`, creditID, http.StatusConflict},
		{"already redeemed", permanentCredit, `{"code":"already_redeemed"}`, creditID, http.StatusConflict},
		{"unrecognized result", permanentCredit, `{"code":"` + creditID + `"}`, creditID, http.StatusBadGateway},
		{"missing result", permanentCredit, `{"windows_reset":2}`, creditID, http.StatusBadGateway},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			ctx := context.Background()
			now := time.Now()
			credential := &codexauth.Credential{
				Type: codexauth.ChannelType, AccessToken: "at-reset-test", RefreshToken: "rt-reset-test",
				Expired: now.Add(7 * 24 * time.Hour).Format(time.RFC3339), AccountID: "account-reset-result",
				QuotaCostUsage: &oauthcost.Usage{Windows: []*oauthcost.Window{{
					Key: "codex|primary", WindowSeconds: 5 * 3600,
					StartedAt: now.Add(-time.Hour).Unix(), ResetAt: now.Add(4 * time.Hour).Unix(),
				}}},
			}
			channel, _, err := createOrUpdateCodexChannel(ctx, store, credential, "")
			if err != nil {
				t.Fatal(err)
			}
			cooldownUntil := now.Add(time.Hour)
			if err := store.SetChannelCooldown(ctx, channel.ID, cooldownUntil); err != nil {
				t.Fatal(err)
			}
			server.cooldownManager = cooldown.NewManager(store)

			var posts, usageQueries int
			server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
				var body string
				switch request.URL.String() {
				case codexResetCreditsURL:
					body = test.credits
					if usageQueries > 0 {
						body = `{"available_count":0,"credits":[]}`
					}
				case codexResetCreditConsumeURL:
					posts++
					var payload map[string]string
					if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
						t.Fatalf("decode consume request: %v", err)
					}
					if id, present := payload["credit_id"]; id != test.wantID || present != (test.wantID != "") {
						t.Errorf("credit_id = %q, present=%t, want %q", id, present, test.wantID)
					}
					body = test.consumeResponse
				case codexUsageURL:
					usageQueries++
					body = fmt.Sprintf(`{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_at":%d}}}`,
						now.Add(4*time.Hour).Unix())
				default:
					t.Fatalf("unexpected Codex reset request: %s %s", request.Method, request.URL)
				}
				return jsonResponse(request, body)
			})}
			server.codexCredentials = newCodexCredentialManager(
				codexauth.NewService(server.client), store,
				func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil,
			)

			path := fmt.Sprintf("/admin/channels/%d/codex-quota-reset", channel.ID)
			c, response := newTestContext(t, newRequest(http.MethodPost, path, nil))
			c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channel.ID, 10)}}
			server.HandleResetCodexQuota(c)

			result := mustParseAPIResponse[codexQuotaResetResponse](t, response.Body.Bytes())
			wantSuccess := test.wantStatus == http.StatusOK
			if response.Code != test.wantStatus || result.Success != wantSuccess || result.Data.Reset != wantSuccess {
				t.Fatalf("reset status=%d body=%s, want %d", response.Code, response.Body.String(), test.wantStatus)
			}
			wantPosts, wantUsageQueries := 0, 0
			if test.consumeResponse != "" {
				wantPosts = 1
			}
			if wantSuccess {
				wantUsageQueries = 1
			}
			if posts != wantPosts || usageQueries != wantUsageQueries {
				t.Fatalf("reset requests: consume=%d usage=%d", posts, usageQueries)
			}
			if strings.Contains(response.Body.String(), creditID) {
				t.Fatalf("reset response leaked a credit ID: %s", response.Body.String())
			}
			if wantSuccess {
				return
			}
			persisted, err := store.GetConfig(ctx, channel.ID)
			if err != nil {
				t.Fatal(err)
			}
			if persisted.CooldownUntil != cooldownUntil.Unix() || persisted.OAuthCredential != channel.OAuthCredential {
				t.Fatalf("failed reset changed cooldown or quota state: cooldown=%d, credential changed=%t",
					persisted.CooldownUntil, persisted.OAuthCredential != channel.OAuthCredential)
			}
		})
	}
}

/**
 * @brief 同渠道并发兑换只发送一次上游请求，兼容不带 ID 的旧版单券
 * @param t 测试上下文
 */
func TestHandleResetCodexQuotaRejectsConcurrentConsume(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	credential := &codexauth.Credential{
		Type: "codex", AccessToken: "at-reset-concurrent", RefreshToken: "rt-reset-concurrent",
		Expired: time.Now().UTC().Add(7 * 24 * time.Hour).Format(time.RFC3339), AccountID: "account-reset-concurrent",
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatal(err)
	}
	consumeStarted := make(chan struct{})
	releaseConsume := make(chan struct{})
	var consumeRequests atomic.Int32
	server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		body := `[]`
		switch request.URL.String() {
		case codexResetCreditsURL:
			body = `[{"status":"available","expires_at":"2030-01-03T04:05:06Z"}]`
		case codexResetCreditConsumeURL:
			consumeRequests.Add(1)
			var payload map[string]string
			if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
				t.Errorf("decode legacy consume request: %v", err)
			}
			if _, hasID := payload["credit_id"]; hasID {
				t.Errorf("legacy consume request includes credit_id: %v", payload)
			}
			close(consumeStarted)
			select {
			case <-releaseConsume:
			case <-request.Context().Done():
				return nil, request.Context().Err()
			}
			body = `{"code":"success"}`
		case codexUsageURL:
			body = `{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000}}}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    request,
		}, nil
	})}
	server.codexCredentials = newCodexCredentialManager(
		codexauth.NewService(server.client), store,
		func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil,
	)
	path := fmt.Sprintf("/admin/channels/%d/codex-quota-reset", channel.ID)
	firstContext, firstResponse := newTestContext(t, newRequest(http.MethodPost, path, nil))
	firstContext.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channel.ID, 10)}}
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		server.HandleResetCodexQuota(firstContext)
	}()
	select {
	case <-consumeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first Codex quota reset did not reach consume")
	}

	secondContext, secondResponse := newTestContext(t, newRequest(http.MethodPost, path, nil))
	secondContext.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channel.ID, 10)}}
	server.HandleResetCodexQuota(secondContext)
	if secondResponse.Code != http.StatusConflict {
		t.Fatalf("concurrent reset status=%d body=%s", secondResponse.Code, secondResponse.Body.String())
	}
	close(releaseConsume)
	select {
	case <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("first Codex quota reset did not finish")
	}
	if firstResponse.Code != http.StatusOK || consumeRequests.Load() != 1 {
		t.Fatalf("first reset status=%d consumes=%d body=%s", firstResponse.Code, consumeRequests.Load(), firstResponse.Body.String())
	}
}

func TestHandleOAuthUsageBatchStreamUsesBoundedConcurrencyAndEmitsPerChannelResults(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	channelIDs := make([]int64, 0, oauthUsageBatchWorkers+2)
	for index := range oauthUsageBatchWorkers + 2 {
		credential := &codexauth.Credential{
			Type:         codexauth.ChannelType,
			AccessToken:  fmt.Sprintf("at-batch-quota-%d", index),
			RefreshToken: fmt.Sprintf("rt-batch-quota-%d", index),
			Expired:      time.Now().UTC().Add(7 * 24 * time.Hour).Format(time.RFC3339),
			AccountID:    fmt.Sprintf("account-batch-quota-%d", index),
			PlanType:     "plus",
		}
		channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
		if err != nil {
			t.Fatalf("create batch quota channel %d: %v", index, err)
		}
		channelIDs = append(channelIDs, channel.ID)
	}

	var active, maximum atomic.Int32
	started := make(chan struct{}, len(channelIDs))
	release := make(chan struct{})
	server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() == codexResetCreditsURL {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`[]`)),
				Request:    request,
			}, nil
		}
		current := active.Add(1)
		defer active.Add(-1)
		for observed := maximum.Load(); current > observed && !maximum.CompareAndSwap(observed, current); observed = maximum.Load() {
		}
		started <- struct{}{}
		select {
		case <-release:
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
		if request.Header.Get("Authorization") == fmt.Sprintf("Bearer at-batch-quota-%d", len(channelIDs)-1) {
			return nil, errors.New("simulated quota failure")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(
				`{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":25,"limit_window_seconds":604800,"reset_at":1786163635}}}`,
			)),
			Request: request,
		}, nil
	})}
	server.codexCredentials = newCodexCredentialManager(
		codexauth.NewService(server.client), store,
		func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil,
	)

	request := newJSONRequest(t, http.MethodPost, "/admin/channels/oauth-usage/batch/stream", oauthUsageBatchRequest{
		ChannelIDs: channelIDs,
	})
	c, response := newTestContext(t, request)
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.HandleOAuthUsageBatchStream(c)
	}()

	for range oauthUsageBatchWorkers {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("batch quota refresh did not start its worker pool")
		}
	}
	select {
	case <-started:
		t.Fatalf("batch quota refresh exceeded %d concurrent requests", oauthUsageBatchWorkers)
	default:
	}
	close(release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("batch quota refresh did not complete")
	}

	if maximum.Load() != oauthUsageBatchWorkers {
		t.Fatalf("maximum batch quota concurrency = %d, want %d", maximum.Load(), oauthUsageBatchWorkers)
	}
	if response.Code != http.StatusOK {
		t.Fatalf("batch quota status=%d body=%s", response.Code, response.Body.String())
	}
	if contentType := response.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/event-stream") {
		t.Fatalf("batch quota content type=%q", contentType)
	}

	events := make([]oauthUsageBatchEvent, 0, len(channelIDs)+2)
	for block := range strings.SplitSeq(response.Body.String(), "\n\n") {
		if strings.TrimSpace(block) == "" {
			continue
		}
		_, data := parseSSEEventChunk([]byte(block + "\n\n"))
		var event oauthUsageBatchEvent
		if err := json.Unmarshal(data, &event); err != nil {
			t.Fatalf("decode batch quota SSE event: %v; block=%q", err, block)
		}
		events = append(events, event)
	}
	if len(events) != len(channelIDs)+2 || events[0].Event != "start" || events[len(events)-1].Event != "complete" {
		t.Fatalf("batch quota events=%#v", events)
	}
	seen := make(map[int64]bool, len(channelIDs))
	failed := 0
	for _, event := range events[1 : len(events)-1] {
		if event.Event != "progress" || event.Result == nil {
			t.Fatalf("batch quota progress event=%#v", event)
		}
		if event.Result.Status == "failed" {
			failed++
			if event.Result.Error == "" || event.Result.Usage != nil {
				t.Fatalf("batch quota failed event=%#v", event)
			}
		} else if event.Result.Status != "succeeded" || event.Result.Usage == nil || len(event.Result.Usage.Windows) != 1 {
			t.Fatalf("batch quota succeeded event=%#v", event)
		}
		seen[event.Result.ChannelID] = true
	}
	complete := events[len(events)-1]
	if len(seen) != len(channelIDs) || complete.Processed != len(channelIDs) ||
		complete.Succeeded != len(channelIDs)-1 || complete.Failed != 1 || failed != 1 {
		t.Fatalf("batch quota complete event=%#v seen=%v", complete, seen)
	}
}

func TestHandleOAuthUsageDoesNotOverwriteNewerSnapshotAfterCASConflict(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	credential := &codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-quota-race", RefreshToken: "rt-quota-race",
		Expired: time.Now().UTC().Add(7 * 24 * time.Hour).Format(time.RFC3339), AccountID: "account-quota-race",
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatal(err)
	}
	newerSnapshot, err := json.Marshal(persistedOAuthUsageSnapshot{
		RequestedAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano),
		SampledAt:   time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano),
		Summary: oauthUsageSummary{
			Provider: codexauth.ChannelType,
			Windows: []oauthUsageWindow{{
				LimitName: "codex", Kind: "primary", UsedPercent: 90, RemainingPercent: 10,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	winner := *credential
	winner.OAuthUsage = newerSnapshot
	winnerJSON, err := winner.JSON()
	if err != nil {
		t.Fatal(err)
	}
	raceStore := &concurrentOAuthWinnerStore{
		Store: store, authType: model.AuthTypeCodexOAuth, winnerJSON: winnerJSON,
	}
	server.store = raceStore
	server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() == codexResetCreditsURL {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`[]`)),
				Request:    request,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(
				`{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":604800}}}`,
			)),
			Request: request,
		}, nil
	})}
	server.codexCredentials = newCodexCredentialManager(
		codexauth.NewService(server.client), raceStore,
		func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil,
	)
	primeContext, primeResponse := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
	server.HandleChannels(primeContext)
	prime := mustParseAPIResponse[[]ChannelWithCooldown](t, primeResponse.Body.Bytes())
	if len(prime.Data) != 1 || prime.Data[0].OAuthUsage != nil {
		t.Fatalf("unexpected usage before refresh: %+v", prime.Data)
	}

	path := fmt.Sprintf("/admin/channels/%d/oauth-usage", channel.ID)
	c, w := newTestContext(t, newRequest(http.MethodPost, path, nil))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", channel.ID)}}
	server.HandleOAuthUsage(c)

	if w.Code != http.StatusOK {
		t.Fatalf("usage status=%d body=%s", w.Code, w.Body.String())
	}
	response := mustParseAPIResponse[oauthUsageSummary](t, w.Body.Bytes())
	if len(response.Data.Windows) != 1 || response.Data.Windows[0].UsedPercent != 90 {
		t.Fatalf("usage response regressed to stale snapshot: %+v", response.Data)
	}
	listContext, listResponse := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
	server.HandleChannels(listContext)
	list := mustParseAPIResponse[[]ChannelWithCooldown](t, listResponse.Body.Bytes())
	if len(list.Data) != 1 || list.Data[0].OAuthUsage == nil || len(list.Data[0].OAuthUsage.Windows) != 1 ||
		list.Data[0].OAuthUsage.Windows[0].UsedPercent != 90 {
		t.Fatalf("persisted usage regressed to stale snapshot: %+v", list.Data)
	}
}

func TestPersistOAuthUsageKeepsNewerPassiveQuotaAfterCASConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newCodexAuthTestStore(t)
	base := time.Date(2026, time.September, 5, 0, 0, 0, 0, time.UTC)
	quotaAt, passiveAt, completedAt := base.Add(time.Minute), base.Add(2*time.Minute), base.Add(3*time.Minute)
	active := &oauthUsageSummary{Provider: "codex", Windows: []oauthUsageWindow{{
		LimitName: "codex", Kind: "primary", LimitWindowSeconds: 604800,
		ResetAt: base.Add(24 * time.Hour).Unix(), UsedPercent: 20, RemainingPercent: 80, SampledAt: quotaAt,
	}}}
	credential := &codexauth.Credential{
		Type: "codex", AccessToken: "quota-access", RefreshToken: "quota-refresh",
		Expired: base.Add(time.Hour).Format(time.RFC3339), AccountID: "quota-cas-account",
		QuotaCostUsage: reconcileOAuthQuotaCostUsage(nil, active, quotaAt),
	}
	channel, _, err := createOrUpdateCodexChannel(ctx, store, credential, "")
	if err != nil {
		t.Fatal(err)
	}
	winner := *credential
	used := 30.0
	winner.QuotaCostUsage = oauthcost.ReconcilePartial(credential.QuotaCostUsage, []oauthcost.Sample{{
		Key: "gpt-reserve|primary", Family: oauthcost.FamilyCodexReserve, WindowSeconds: 18000,
		ResetAt: base.Add(time.Hour), UsedPercent: &used, SampledAt: passiveAt,
	}}, passiveAt)
	seedQuotaLedger(t, store, channel.ID, passiveAt, "gpt-reserve", 2_000_000)
	winnerJSON, err := winner.JSON()
	if err != nil {
		t.Fatal(err)
	}
	raceStore := &concurrentOAuthWinnerStore{Store: store, authType: model.AuthTypeCodexOAuth, winnerJSON: winnerJSON}
	server := newTestServer(&Server{store: raceStore})
	if _, err := server.persistOAuthUsage(ctx, channel, active, base, completedAt); err != nil {
		t.Fatal(err)
	}
	gotCfg, err := store.GetConfig(ctx, channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := codexauth.ParseCredential([]byte(gotCfg.OAuthCredential))
	if err != nil {
		t.Fatal(err)
	}
	if reserve := oauthcost.Find(got.QuotaCostUsage, "gpt-reserve|primary"); reserve == nil ||
		quotaCostViewAt(t, store, channel.ID, passiveAt.Add(time.Second)).FindWindow("gpt-reserve|primary").StandardCostMicroUSD != 2_000_000 ||
		reserve.SampledUpstreamAtUnixNano != passiveAt.UnixNano() {
		t.Fatalf("active CAS retry deleted newer passive Reserve cost: %+v", reserve)
	}
}

/**
 * @brief 主动额度查询与持久化及被动采样合并保留脱敏持有重置券
 * @param t Go 测试上下文
 */
func TestHandleOAuthUsageReturnsAnthropicQuotaAndSubscription(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name             string
		profileBody      string
		initialPlan      string
		initialTrial     string
		wantPlan         string
		wantSubscription string
		wantTrialEndsAt  string
		wantWarning      bool
		scope            string
		resetBody        string
		wantResetCredits int
		wantResetWarning bool
	}{
		{
			name:             "pro",
			profileBody:      `{"account":{"uuid":"account-anthropic-quota","has_claude_pro":true,"has_claude_max":false},"organization":{"uuid":"org-1","organization_type":"claude_pro","rate_limit_tier":"default_claude_zero","claude_code_trial_ends_at":null}}`,
			wantPlan:         "Pro",
			wantSubscription: "default_claude_zero",
		},
		{
			name:             "max 20x",
			profileBody:      `{"account":{"has_claude_pro":false,"has_claude_max":true},"organization":{"organization_type":"claude_max","rate_limit_tier":"default_claude_max_20x","claude_code_trial_ends_at":"2026-09-01T08:30:00+08:00"}}`,
			initialPlan:      "Pro",
			wantPlan:         "Max 20x",
			wantSubscription: "default_claude_max_20x",
			wantTrialEndsAt:  "2026-09-01T00:30:00Z",
		},
		{
			name:            "missing subscription metadata keeps persisted plan",
			profileBody:     `{}`,
			initialPlan:     "Pro",
			initialTrial:    "2026-08-31T00:00:00Z",
			wantPlan:        "Pro",
			wantTrialEndsAt: "2026-08-31T00:00:00Z",
			wantWarning:     true,
		},
		{
			name:         "unknown profile clears stale paid plan and ended trial",
			profileBody:  `{"account":{"uuid":"account-anthropic-quota"},"organization":{"uuid":"org-1","organization_type":"unknown","claude_code_trial_ends_at":null}}`,
			initialPlan:  "Max 20x",
			initialTrial: "2026-08-31T00:00:00Z",
			wantWarning:  true,
		},
		{
			name:        "organization type wins over billing fallback",
			profileBody: `{"subscription_type":"stripe_subscription_contracted","account":{"uuid":"account-anthropic-quota"},"organization":{"uuid":"org-1","organization_type":"claude_team"}}`,
			initialPlan: "Pro",
			wantPlan:    "Team",
		},
		{
			name:        "reset credits share usage request",
			profileBody: `{"organization":{"organization_type":"claude_pro"}}`,
			wantPlan:    "Pro", scope: "user:inference user:profile",
			resetBody:        `,"cedar_ember":{"eligible":true,"at_limit":true,"next_grant_id":"private-grant","grants":[{"id":"private-grant","label":"Weekly","resets_left":2,"clears":["seven_day"],"usable_now":true}]}`,
			wantResetCredits: 1,
		},
		{
			name:        "missing reset block keeps quota",
			profileBody: `{"organization":{"organization_type":"claude_pro"}}`,
			wantPlan:    "Pro", scope: "user:profile",
		},
		{
			name:        "invalid optional reset block keeps quota",
			profileBody: `{"organization":{"organization_type":"claude_pro"}}`,
			wantPlan:    "Pro", scope: "user:profile",
			resetBody: `,"cedar_ember":{"grants":"invalid"}`, wantResetWarning: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			customBaseURL := "https://gateway.example/anthropic"
			expectedUsageURL := customBaseURL + "/api/oauth/usage"
			if test.scope != "" {
				expectedUsageURL += "?cedar_ember=1"
			}
			expectedProfileURL := customBaseURL + "/api/oauth/profile"
			server.configService = newStubConfigService(map[string]string{
				config.AnthropicBaseURLSettingKey: customBaseURL,
			})
			credential := &anthropicauth.Credential{
				Type: anthropicauth.ChannelType, AccessToken: "at-anthropic-quota-secret", RefreshToken: "rt-anthropic-quota-secret",
				Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), AccountUUID: "account-anthropic-quota", EmailAddress: "quota@example.com",
				PlanType: test.initialPlan, ClaudeCodeTrialEndsAt: test.initialTrial, Scope: test.scope,
			}
			channel, _, err := createOrUpdateAnthropicChannel(context.Background(), store, anthropicCatalogTestClient(t), anthropicauth.DefaultUpstreamURL, credential, "")
			if err != nil {
				t.Fatalf("createOrUpdateAnthropicChannel() error = %v", err)
			}

			requestCounts := make(map[string]int)
			server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
				requestCounts[request.URL.String()]++
				if request.Method != http.MethodGet {
					t.Errorf("usage request method = %s", request.Method)
				}
				if got := request.Header.Get("Authorization"); got != "Bearer at-anthropic-quota-secret" {
					t.Errorf("Authorization = %q", got)
				}
				wantUserAgent := anthropicUsageUserAgent
				if request.URL.String() == expectedUsageURL && test.scope != "" {
					wantUserAgent = "claude-cli/" + anthropicCLIVersion + " (external, cli)"
					if request.Header.Get("x-app") != "cli" {
						t.Error("reset usage request missing CLI header")
					}
				}
				if got := request.Header.Get("User-Agent"); got != wantUserAgent {
					t.Errorf("User-Agent = %q", got)
				}
				var responseBody string
				switch request.URL.String() {
				case expectedUsageURL:
					if got := request.Header.Get("anthropic-beta"); got != "oauth-2025-04-20" {
						t.Errorf("anthropic-beta = %q", got)
					}
					responseBody = `{
						"five_hour":{"utilization":12.5,"resets_at":"2026-08-09T10:00:00Z"},
						"seven_day":{"utilization":40,"resets_at":"2026-08-15T10:00:00Z"},
						"seven_day_sonnet":{"utilization":25,"resets_at":"2026-08-15T11:00:00Z"},
						"seven_day_overage_included":{"utilization":75,"resets_at":"2026-08-15T12:00:00Z"}
					` + test.resetBody + `}`
				case expectedProfileURL:
					if got := request.Header.Get("Cache-Control"); got != "no-cache" {
						t.Errorf("Cache-Control = %q", got)
					}
					responseBody = test.profileBody
				default:
					t.Errorf("usage request URL = %s", request.URL)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(responseBody)),
					Request:    request,
				}, nil
			})}
			server.anthropicCredentials = newAnthropicCredentialManager(
				anthropicauth.NewService(server.client), store,
				func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil,
			)

			path := fmt.Sprintf("/admin/channels/%d/oauth-usage", channel.ID)
			c, w := newTestContext(t, newRequest(http.MethodPost, path, nil))
			c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", channel.ID)}}
			server.HandleOAuthUsage(c)

			if w.Code != http.StatusOK {
				t.Fatalf("usage status=%d body=%s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "at-anthropic-quota-secret") || strings.Contains(w.Body.String(), "rt-anthropic-quota-secret") {
				t.Fatalf("usage response leaked credential: %s", w.Body.String())
			}
			response := mustParseAPIResponse[oauthUsageSummary](t, w.Body.Bytes())
			if response.Data.Provider != anthropicauth.ChannelType || response.Data.PlanType != test.wantPlan ||
				response.Data.SubscriptionTier != test.wantSubscription || len(response.Data.Windows) != 4 {
				t.Fatalf("usage summary = %#v", response.Data)
			}
			wantWarnings := []string{}
			if test.wantResetWarning {
				wantWarnings = append(wantWarnings, "Anthropic reset credits unavailable")
			}
			if test.wantWarning {
				wantWarnings = append(wantWarnings, "Anthropic subscription metadata unavailable")
			}
			if strings.Join(response.Data.Warnings, ";") != strings.Join(wantWarnings, ";") {
				t.Fatalf("usage warnings = %v", response.Data.Warnings)
			}
			credits := response.Data.AnthropicResetCredits
			wantCredits := test.scope != "" && !test.wantResetWarning
			if (credits != nil) != wantCredits || credits != nil && (len(credits.Credits) != test.wantResetCredits || credits.FetchedAt.IsZero()) {
				t.Fatalf("reset credits = %#v", credits)
			}
			if test.wantResetCredits > 0 && credits.Credits[0].ResetsLeft != 2 {
				t.Fatalf("held credit count = %+v", credits.Credits)
			}
			var responseFields map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &responseFields); err != nil {
				t.Fatal(err)
			}
			if resetFields, ok := responseFields["data"].(map[string]any)["anthropic_reset_credits"].(map[string]any); ok {
				for _, field := range []string{"next_grant_id", "available_count"} {
					if _, present := resetFields[field]; present {
						t.Fatalf("reset response contains %s", field)
					}
				}
				for _, credit := range resetFields["credits"].([]any) {
					if _, leaked := credit.(map[string]any)["id"]; leaked {
						t.Fatal("reset response leaked grant ID")
					}
				}
			}
			if requestCounts[expectedUsageURL] != 1 || requestCounts[expectedProfileURL] != 1 || len(requestCounts) != 2 {
				t.Fatalf("Anthropic request counts = %v", requestCounts)
			}
			persisted, err := store.GetConfig(context.Background(), channel.ID)
			if err != nil {
				t.Fatalf("get persisted Anthropic credential: %v", err)
			}
			persistedCredential, err := anthropicauth.ParseCredential([]byte(persisted.OAuthCredential))
			if err != nil || persistedCredential.PlanType != test.wantPlan ||
				persistedCredential.ClaudeCodeTrialEndsAt != test.wantTrialEndsAt {
				t.Fatalf("persisted Anthropic credential metadata = %+v, %v", persistedCredential, err)
			}
			listContext, listResponse := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
			server.HandleChannels(listContext)
			list := mustParseAPIResponse[[]ChannelWithCooldown](t, listResponse.Body.Bytes())
			if len(list.Data) != 1 || list.Data[0].AnthropicPlanType != test.wantPlan ||
				list.Data[0].OAuthUsage == nil || list.Data[0].OAuthUsage.Provider != anthropicauth.ChannelType ||
				len(list.Data[0].OAuthUsage.Windows) != 4 {
				t.Fatalf("Anthropic channel list metadata = %+v", list.Data)
			}
			listedCredits := list.Data[0].OAuthUsage.AnthropicResetCredits
			if !reflect.DeepEqual(listedCredits, credits) {
				t.Fatalf("persisted reset credits = %#v", listedCredits)
			}
			if wantCredits {
				passive := &oauthUsageSummary{Provider: anthropicauth.ChannelType, Windows: []oauthUsageWindow{{Kind: "five_hour", UsedPercent: 80, SampledAt: time.Now().Add(time.Minute)}}}
				merged := latestOAuthUsage(list.Data[0].OAuthUsage, time.Now(), passive, time.Now().Add(time.Minute).Format(time.RFC3339Nano), nil)
				if !reflect.DeepEqual(merged.AnthropicResetCredits, credits) || merged.Windows[0].UsedPercent != 80 {
					t.Fatalf("passive merged usage = %#v", merged)
				}
			}
			windows := response.Data.Windows
			if windows[0].Kind != "five_hour" || windows[0].UsedPercent != 12.5 || windows[0].RemainingPercent != 87.5 || windows[0].LimitWindowSeconds != 5*60*60 {
				t.Fatalf("five-hour window = %#v", windows[0])
			}
			if windows[2].LimitName != "Claude Sonnet" || windows[2].Kind != "seven_day_sonnet" || windows[2].RemainingPercent != 75 {
				t.Fatalf("Sonnet window = %#v", windows[2])
			}
			if windows[3].LimitName != "Claude Fable" || windows[3].Kind != "seven_day_fable" || windows[3].RemainingPercent != 25 {
				t.Fatalf("Fable window = %#v", windows[3])
			}
		})
	}
}

/**
 * @brief 重置券查询只返回持有券和上游元数据，不派生本地可用性结论或写入凭证
 * @param t Go 测试上下文
 */
func TestHandleAnthropicResetCreditsReadOnlyWire(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	credential := &anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "reset-access-secret", RefreshToken: "reset-refresh-secret",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Scope: "user:inference user:profile",
		AccountUUID: "reset-account", EmailAddress: "reset@example.com",
	}
	channel, _, err := createOrUpdateAnthropicChannel(context.Background(), store, anthropicCatalogTestClient(t), anthropicauth.DefaultUpstreamURL, credential, "")
	if err != nil {
		t.Fatal(err)
	}
	before, err := store.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	upstreamBody := `{"cedar_ember":{"eligible":true,"at_limit":true,"next_grant_id":"grant_1","grants":[{"id":"grant_1","label":"Weekly reset","resets_left":2,"clears":["weekly"],"usable_now":true,"percent_used":{"weekly":75}}]}}`
	server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		calls++
		if request.URL.String() != "https://api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1" ||
			request.Method != http.MethodGet || request.Header.Get("Authorization") != "Bearer reset-access-secret" ||
			request.Header.Get("anthropic-beta") != "oauth-2025-04-20" || request.Header.Get("x-app") != "cli" ||
			request.Header.Get("User-Agent") != "claude-cli/"+anthropicCLIVersion+" (external, cli)" {
			t.Errorf("reset request = %s %s %v", request.Method, request.URL, request.Header)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(upstreamBody)), Request: request}, nil
	})}
	server.anthropicCredentials = newAnthropicCredentialManager(anthropicauth.NewService(server.client), store,
		func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil)
	path := fmt.Sprintf("/admin/channels/%d/anthropic-reset-credits", channel.ID)
	c, w := newTestContext(t, newRequest(http.MethodGet, path, nil))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channel.ID, 10)}}
	server.HandleAnthropicResetCredits(c)
	if w.Code != http.StatusOK || calls != 1 {
		t.Fatalf("status=%d calls=%d body=%s", w.Code, calls, w.Body.String())
	}
	response := mustParseAPIResponse[anthropicResetCredits](t, w.Body.Bytes())
	if !response.Success || response.Data.Eligible == nil || !*response.Data.Eligible ||
		len(response.Data.Credits) != 1 || response.Data.Credits[0].ResetsLeft != 2 || response.Data.Credits[0].UseRequiresLimit != nil {
		t.Fatalf("reset response = %+v", response)
	}
	var fields APIResponse[map[string]json.RawMessage]
	if err := json.Unmarshal(w.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	if _, present := fields.Data["available_count"]; present {
		t.Fatal("query still derives an available count")
	}
	var creditFields []map[string]json.RawMessage
	if err := json.Unmarshal(fields.Data["credits"], &creditFields); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"redeemable", "use_requires_limit"} {
		if _, present := creditFields[0][field]; present {
			t.Fatalf("query derives missing %s metadata", field)
		}
	}
	if strings.Contains(w.Body.String(), "grant_1") || strings.Contains(w.Body.String(), "reset-access-secret") {
		t.Fatalf("reset response leaked private data: %s", w.Body.String())
	}
	after, err := store.GetConfig(context.Background(), channel.ID)
	if err != nil || after.OAuthCredential != before.OAuthCredential {
		t.Fatalf("read-only query changed credential: %v", err)
	}
	baseGrant := `"id":"grant_1","label":"Weekly reset","resets_left":2,"clears":["weekly"],"usable_now":true`
	requiresLimit := false
	for _, test := range []struct {
		name, blockFields, grantFields string
		wantCredits                    int
		wantRequiresLimit              *bool
	}{
		{"paused", `"eligible":true,"at_limit":true,"next_grant_id":"grant_1"`, baseGrant + `,"paused":true`, 0, nil},
		{"expired", `"eligible":true,"at_limit":true,"next_grant_id":"grant_1"`, baseGrant + `,"ends_at":"2000-01-01T00:00:00Z"`, 0, nil},
		{"future", `"eligible":true,"at_limit":true,"next_grant_id":"grant_1"`, baseGrant + `,"starts_at":"2100-01-01T00:00:00Z"`, 0, nil},
		{"cooldown", `"eligible":true,"at_limit":true,"next_grant_id":"grant_1","cooldown_until":"2100-01-01T00:00:00Z"`, baseGrant, 1, nil},
		{"requires limit", `"eligible":true,"at_limit":false,"next_grant_id":"grant_1"`, baseGrant, 1, nil},
		{"blocking", `"eligible":true,"at_limit":true,"next_grant_id":"grant_1"`, baseGrant + `,"blocking":["some_limit"]`, 1, nil},
		{"ineligible", `"eligible":false,"at_limit":true,"next_grant_id":"grant_1"`, baseGrant, 1, nil},
		{"not next", `"eligible":true,"at_limit":true,"next_grant_id":"other"`, baseGrant, 1, nil},
		{"no limit required", `"eligible":true,"at_limit":false,"next_grant_id":"grant_1"`, baseGrant + `,"use_requires_limit":false`, 1, &requiresLimit},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstreamBody = `{"cedar_ember":{` + test.blockFields + `,"grants":[{` + test.grantFields + `}]}}`
			c, response := newTestContext(t, newRequest(http.MethodGet, path, nil))
			c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channel.ID, 10)}}
			server.HandleAnthropicResetCredits(c)
			result := mustParseAPIResponse[anthropicResetCredits](t, response.Body.Bytes())
			if response.Code != http.StatusOK || !result.Success || len(result.Data.Credits) != test.wantCredits {
				t.Fatalf("status=%d result=%+v", response.Code, result)
			}
			if test.wantCredits > 0 && !reflect.DeepEqual(result.Data.Credits[0].UseRequiresLimit, test.wantRequiresLimit) {
				t.Fatalf("limit metadata = %v want %v", result.Data.Credits[0].UseRequiresLimit, test.wantRequiresLimit)
			}
		})
	}
	upstreamBody = `{"cedar_ember":{"next_grant_id":"second","grants":[{"id":"first","label":"First","resets_left":2,"clears":["weekly"]},{"id":"second","label":"Second","resets_left":1,"clears":["weekly"]},{"id":"third","label":"Third","resets_left":3,"clears":["weekly"]}]}}`
	c, orderedResponse := newTestContext(t, newRequest(http.MethodGet, path, nil))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channel.ID, 10)}}
	server.HandleAnthropicResetCredits(c)
	ordered := mustParseAPIResponse[anthropicResetCredits](t, orderedResponse.Body.Bytes())
	if ordered.Data.Eligible != nil || len(ordered.Data.Credits) != 3 || ordered.Data.Credits[0].Label != "Second" || ordered.Data.Credits[1].Label != "First" || ordered.Data.Credits[2].Label != "Third" {
		t.Fatalf("next-grant ordering or missing metadata = %+v", ordered.Data)
	}
}

/**
 * @brief 查询拒绝缺少 scope 或无效上游数据；缺失券集合返回空持有券视图
 * @param t Go 测试上下文
 */
func TestHandleAnthropicResetCreditsRejectsMissingScopeAndMalformedUpstream(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	credential := &anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "reset-access-secret", RefreshToken: "reset-refresh-secret",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Scope: "user:inference",
		AccountUUID: "reset-error-account", EmailAddress: "reset-error@example.com",
	}
	channel, _, err := createOrUpdateAnthropicChannel(context.Background(), store, anthropicCatalogTestClient(t), anthropicauth.DefaultUpstreamURL, credential, "")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	status := http.StatusOK
	body := `{"cedar_ember":{"eligible":true}}`
	server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: status, Header: http.Header{"Location": []string{"https://other.example/"}}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
	})}
	server.anthropicCredentials = newAnthropicCredentialManager(anthropicauth.NewService(server.client), store,
		func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil)
	query := func() *httptest.ResponseRecorder {
		path := fmt.Sprintf("/admin/channels/%d/anthropic-reset-credits", channel.ID)
		c, w := newTestContext(t, newRequest(http.MethodGet, path, nil))
		c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channel.ID, 10)}}
		server.HandleAnthropicResetCredits(c)
		return w
	}
	if response := query(); response.Code != http.StatusBadRequest || calls != 0 {
		t.Fatalf("missing scope status=%d calls=%d body=%s", response.Code, calls, response.Body.String())
	}
	credential.Scope = "user:profile"
	credential.AccountUUID = "reset-error-account-with-scope"
	credential.EmailAddress = "reset-error-with-scope@example.com"
	channel, _, err = createOrUpdateAnthropicChannel(context.Background(), store, anthropicCatalogTestClient(t), anthropicauth.DefaultUpstreamURL, credential, "")
	if err != nil {
		t.Fatal(err)
	}
	if response := query(); response.Code != http.StatusBadGateway || calls != 1 || !strings.Contains(response.Body.String(), "invalid Anthropic reset grants") {
		t.Fatalf("malformed upstream status=%d calls=%d body=%s", response.Code, calls, response.Body.String())
	}
	for _, upstream := range []string{`{}`, `{"cedar_ember":null}`} {
		body = upstream
		response := query()
		var result struct {
			Success bool `json:"success"`
			Data    struct {
				Eligible *bool             `json:"eligible"`
				Credits  []json.RawMessage `json:"credits"`
			} `json:"data"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != http.StatusOK || !result.Success ||
			result.Data.Eligible != nil || len(result.Data.Credits) != 0 {
			t.Fatalf("absent reset %s status=%d body=%s err=%v", upstream, response.Code, response.Body.String(), err)
		}
	}
	for _, upstream := range []string{`{"error":"denied"}`, `{"cedar_ember":{"grants":null}}`, `{"cedar_ember":42}`} {
		body = upstream
		if response := query(); response.Code != http.StatusBadGateway {
			t.Fatalf("invalid reset %s status=%d body=%s", upstream, response.Code, response.Body.String())
		}
	}
	status = http.StatusFound
	beforeRedirect := calls
	if response := query(); response.Code != http.StatusBadGateway || calls != beforeRedirect+1 {
		t.Fatalf("redirect status=%d calls=%d body=%s", response.Code, calls, response.Body.String())
	}
}

func TestHandleAnthropicResetCreditsRefreshesOnceAfterUnauthorized(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	credential := &anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "old-reset-token", RefreshToken: "old-reset-refresh",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), Scope: "user:profile",
		AccountUUID: "reset-retry-account", EmailAddress: "reset-retry@example.com",
	}
	channel, _, err := createOrUpdateAnthropicChannel(context.Background(), store, anthropicCatalogTestClient(t), anthropicauth.DefaultUpstreamURL, credential, "")
	if err != nil {
		t.Fatal(err)
	}
	usageCalls, refreshCalls := 0, 0
	server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, `{"cedar_ember":{"eligible":true,"grants":[]}}`
		switch request.URL.String() {
		case "https://api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1":
			usageCalls++
			if request.Header.Get("Authorization") == "Bearer old-reset-token" {
				status = http.StatusUnauthorized
			} else if request.Header.Get("Authorization") != "Bearer new-reset-token" {
				t.Errorf("unexpected reset Authorization = %q", request.Header.Get("Authorization"))
			}
		case anthropicauth.TokenURL:
			refreshCalls++
			body = `{"access_token":"new-reset-token","refresh_token":"new-reset-refresh","expires_in":3600,"scope":"user:profile"}`
		default:
			t.Errorf("unexpected URL = %s", request.URL)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
	})}
	server.anthropicCredentials = newAnthropicCredentialManager(anthropicauth.NewService(server.client), store,
		func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil)
	path := fmt.Sprintf("/admin/channels/%d/anthropic-reset-credits", channel.ID)
	c, response := newTestContext(t, newRequest(http.MethodGet, path, nil))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channel.ID, 10)}}
	server.HandleAnthropicResetCredits(c)
	if response.Code != http.StatusOK || usageCalls != 2 || refreshCalls != 1 {
		t.Fatalf("status=%d usage calls=%d refresh calls=%d body=%s", response.Code, usageCalls, refreshCalls, response.Body.String())
	}
	var wire struct {
		Success bool `json:"success"`
		Data    struct {
			Eligible bool `json:"eligible"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &wire); err != nil || !wire.Success || !wire.Data.Eligible {
		t.Fatalf("reset response = %+v, %v", wire, err)
	}
}

/**
 * @brief Verifies provider-specific OAuth quota refresh diagnostics.
 * @param t Test context.
 */
func TestHandleOAuthUsageCredentialRefreshResponse(t *testing.T) {
	t.Parallel()
	const upstreamBody = "  {\"error\":\"invalid_grant\",\"error_description\":\"refresh token expired\"}\n"
	tests := []struct {
		name  string
		setup func(*testing.T, *Server) *model.Config
	}{
		{
			name: "Codex",
			setup: func(t *testing.T, server *Server) *model.Config {
				credential := &codexauth.Credential{
					Type: codexauth.ChannelType, AccessToken: "expired-codex-access", RefreshToken: "expired-codex-refresh",
					Expired: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), AccountID: "expired-codex-account",
				}
				channel, _, err := createOrUpdateCodexChannel(context.Background(), server.store, credential, "")
				if err != nil {
					t.Fatalf("create Codex channel: %v", err)
				}
				server.codexCredentials = newCodexCredentialManager(
					codexauth.NewService(server.client), server.store,
					func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil,
				)
				return channel
			},
		},
		{
			name: "Anthropic",
			setup: func(t *testing.T, server *Server) *model.Config {
				credential := &anthropicauth.Credential{
					Type: anthropicauth.ChannelType, AccessToken: "expired-anthropic-access", RefreshToken: "expired-anthropic-refresh",
					Expired: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), AccountUUID: "expired-anthropic-account",
				}
				channel, _, err := createOrUpdateAnthropicChannel(context.Background(), server.store, anthropicCatalogTestClient(t), anthropicauth.DefaultUpstreamURL, credential, "")
				if err != nil {
					t.Fatalf("create Anthropic channel: %v", err)
				}
				server.anthropicCredentials = newAnthropicCredentialManager(
					anthropicauth.NewService(server.client), server.store,
					func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil,
				)
				return channel
			},
		},
		{
			name: "Antigravity",
			setup: func(t *testing.T, server *Server) *model.Config {
				credential := &antigravityauth.Credential{
					Type: antigravityauth.ChannelType, AccessToken: "expired-antigravity-access", RefreshToken: "expired-antigravity-refresh",
					Expired: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), Email: "expired@example.com", ProjectID: "expired-project",
				}
				raw, err := credential.JSON()
				if err != nil {
					t.Fatalf("encode Antigravity credential: %v", err)
				}
				channel, err := server.store.CreateConfig(
					context.Background(), newAntigravityOAuthChannel("Antigravity-expired", raw, antigravityCatalogModels()),
				)
				if err != nil {
					t.Fatalf("create Antigravity channel: %v", err)
				}
				server.antigravityCredentials = newAntigravityCredentialManager(
					antigravityauth.NewService(server.client), server.store,
					func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil,
				)
				return channel
			},
		},
		{
			name: "xAI",
			setup: func(t *testing.T, server *Server) *model.Config {
				credential := &xaiauth.Credential{
					Type: xaiauth.ChannelType, AuthKind: "oauth", AccessToken: "expired-xai-access", RefreshToken: "expired-xai-refresh",
					Expired: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
				}
				raw, err := credential.JSON()
				if err != nil {
					t.Fatalf("encode xAI credential: %v", err)
				}
				channel, err := server.store.CreateConfig(context.Background(), &model.Config{
					Name: "xAI-expired", AuthType: model.AuthTypeXAIOAuth, OAuthCredential: raw, Enabled: true,
					URLs: model.ChannelURLs{{URL: xaiauth.CLIBaseURL, Protocols: []string{"codex"}}},
				})
				if err != nil {
					t.Fatalf("create xAI channel: %v", err)
				}
				server.xaiCredentials = newXAICredentialManager(
					server.store, func(*model.Config) *http.Client { return server.client }, nil,
				)
				return channel
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server, _, cleanup := setupAdminTestServer(t)
			defer cleanup()
			body := upstreamBody
			if test.name == "Antigravity" {
				body = `{"error":"invalid_grant","error_description":"unexpected private-token-value"}`
			}
			server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
				if request.Method != http.MethodPost {
					t.Errorf("token request method = %s", request.Method)
				}
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    request,
				}, nil
			})}
			server.antigravityClient = server.client
			channel := test.setup(t, server)

			path := fmt.Sprintf("/admin/channels/%d/oauth-usage", channel.ID)
			c, w := newTestContext(t, newRequest(http.MethodPost, path, nil))
			c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", channel.ID)}}
			server.HandleOAuthUsage(c)

			if w.Code != http.StatusBadGateway {
				t.Fatalf("usage status=%d body=%s", w.Code, w.Body.String())
			}
			response := mustParseAPIResponse[any](t, w.Body.Bytes())
			if test.name == "Antigravity" {
				if strings.Contains(response.Error, "private-token-value") || !strings.Contains(response.Error, "HTTP 400") {
					t.Fatalf("unsafe or missing Antigravity refresh diagnostic: %q", response.Error)
				}
				return
			}
			if response.Error != upstreamBody {
				t.Fatalf("usage error = %q, want raw upstream body %q", response.Error, upstreamBody)
			}
		})
	}
}

func TestAnthropicModelResponsePersistsPassiveQuotaInCredentialAndChannelList(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	sonnetResetAt := time.Now().UTC().Add(7 * 24 * time.Hour).Unix()
	credential := &anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "passive-access", RefreshToken: "passive-refresh",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), AccountUUID: "passive-account", PlanType: "Max 20x",
		QuotaCostUsage: &oauthcost.Usage{Windows: []*oauthcost.Window{{
			Key: "claude sonnet|seven_day_sonnet", Family: oauthcost.FamilySonnet, WindowSeconds: 604800,
			StartedAt: sonnetResetAt - 604800, ResetAt: sonnetResetAt,
		}}},
	}
	olderTime := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	activeSnapshot, err := json.Marshal(persistedOAuthUsageSnapshot{
		RequestedAt: olderTime,
		SampledAt:   olderTime,
		Summary: oauthUsageSummary{
			Provider: anthropicauth.ChannelType,
			Windows:  []oauthUsageWindow{{Kind: "five_hour", UsedPercent: 99, RemainingPercent: 1}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	credential.OAuthUsage = activeSnapshot
	payload, err := credential.JSON()
	if err != nil {
		t.Fatalf("credential JSON: %v", err)
	}
	channel, err := store.CreateConfig(context.Background(), newAnthropicOAuthChannel("Anthropic-passive", payload))
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	seedQuotaLedger(t, store, channel.ID, time.Now(), "claude-sonnet-4-6", 2_000_000)
	server.anthropicCredentials = newAnthropicCredentialManager(
		anthropicauth.NewService(server.client), store,
		func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil,
	)
	response := &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header)}
	reset5h := time.Now().UTC().Add(-time.Minute).Unix()
	reset7d := time.Now().UTC().Add(7 * 24 * time.Hour).Unix()
	reset7dOI := time.Now().UTC().Add(7*24*time.Hour + time.Hour).Unix()
	response.Header.Set(anthropicRateLimit5hUtilization, "0.25")
	response.Header.Set(anthropicRateLimit5hReset, strconv.FormatInt(reset5h*1000, 10))
	response.Header.Set(anthropicRateLimit7dUtilization, "0.4")
	response.Header.Set(anthropicRateLimit7dReset, strconv.FormatInt(reset7d, 10))
	response.Header.Set(anthropicRateLimit7dOIUsage, "0.75")
	response.Header.Set(anthropicRateLimit7dOIReset, strconv.FormatInt(reset7dOI, 10))
	server.persistDetectionAnthropicPassiveUsage(context.Background(), channel, response)

	persisted, err := store.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatalf("get persisted channel: %v", err)
	}
	persistedCredential, err := anthropicauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil {
		t.Fatalf("parse persisted credential: %v", err)
	}
	usage := persistedCredential.PassiveUsage
	if sonnet := oauthcost.Find(persistedCredential.QuotaCostUsage, "claude sonnet|seven_day_sonnet"); sonnet == nil ||
		quotaCostViewAt(t, store, channel.ID, time.Now()).FindWindow("claude sonnet|seven_day_sonnet").StandardCostMicroUSD != 2_000_000 {
		t.Fatalf("passive headers deleted the independent Sonnet weekly counter: %+v", sonnet)
	}
	if usage == nil || usage.FiveHour == nil || usage.FiveHour.Utilization == nil || *usage.FiveHour.Utilization != 0.25 ||
		usage.FiveHour.ResetAt == nil || *usage.FiveHour.ResetAt != reset5h || usage.FiveHour.SampledAt == "" || usage.SevenDay == nil ||
		usage.SevenDay.SampledAt == "" ||
		usage.SevenDayOverageIncluded == nil || usage.SampledAt == "" {
		t.Fatalf("passive usage = %#v", usage)
	}
	newerValue := 0.99
	updated, err := server.anthropicCredentials.updatePassiveUsage(context.Background(), channel, anthropicPassiveUsageUpdate{
		FiveHour: &anthropicauth.PassiveUsageWindow{Utilization: &newerValue}, SampledAt: usage.SampledAt,
	})
	if err != nil || updated {
		t.Fatalf("equal timestamp passive update = %t, %v", updated, err)
	}
	persisted, err = store.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	persistedCredential, err = anthropicauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil || persistedCredential.PassiveUsage == nil || persistedCredential.PassiveUsage.FiveHour == nil ||
		persistedCredential.PassiveUsage.FiveHour.Utilization == nil || *persistedCredential.PassiveUsage.FiveHour.Utilization != 0.25 {
		t.Fatalf("equal timestamp overwrote passive usage: %#v, %v", persistedCredential.PassiveUsage, err)
	}

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
	server.HandleChannels(c)
	list := mustParseAPIResponse[[]ChannelWithCooldown](t, w.Body.Bytes())
	if len(list.Data) != 1 || list.Data[0].OAuthUsage == nil || len(list.Data[0].OAuthUsage.Windows) != 3 {
		t.Fatalf("channel passive usage = %+v", list.Data)
	}
	windows := list.Data[0].OAuthUsage.Windows
	if windows[0].UsedPercent != 25 || windows[0].ResetAt != reset5h ||
		windows[2].Kind != "seven_day_fable" || windows[2].RemainingPercent != 25 {
		t.Fatalf("projected passive windows = %#v", windows)
	}

	nextWindow := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}
	nextWindow.Header.Set(anthropicRateLimit5hStatus, "allowed")
	nextWindow.Header.Set(anthropicRateLimit5hUtilization, "0.1")
	nextWindow.Header.Set(anthropicRateLimit5hReset, strconv.FormatInt(time.Now().UTC().Add(5*time.Hour).Unix(), 10))
	server.persistDetectionAnthropicPassiveUsage(context.Background(), channel, nextWindow)
	if err := store.AddLog(context.Background(), &model.LogEntry{
		Time: model.JSONTime{Time: time.Now().UTC()}, ChannelID: channel.ID,
		Model: "claude-sonnet-4-6", StatusCode: http.StatusOK, Cost: 0.25,
	}); err != nil {
		t.Fatal(err)
	}
	persisted, err = store.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatalf("get reset passive usage: %v", err)
	}
	persistedCredential, err = anthropicauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil || persistedCredential.PassiveUsage == nil || persistedCredential.PassiveUsage.FiveHour == nil ||
		persistedCredential.PassiveUsage.FiveHour.Utilization == nil || *persistedCredential.PassiveUsage.FiveHour.Utilization != 0.1 ||
		persistedCredential.PassiveUsage.SevenDay == nil ||
		persistedCredential.PassiveUsage.SevenDay.SampledAt != usage.SevenDay.SampledAt ||
		persistedCredential.PassiveUsage.SevenDayOverageIncluded == nil ||
		persistedCredential.PassiveUsage.SevenDayOverageIncluded.SampledAt != usage.SevenDayOverageIncluded.SampledAt ||
		oauthcost.Find(persistedCredential.QuotaCostUsage, oauthcost.Key("", "seven_day")) == nil {
		t.Fatalf("passive usage after 5h window reset = %#v, %v", persistedCredential.PassiveUsage, err)
	}
	if sonnet := oauthcost.Find(persistedCredential.QuotaCostUsage, "claude sonnet|seven_day_sonnet"); sonnet == nil ||
		quotaCostViewAt(t, store, channel.ID, time.Now()).FindWindow("claude sonnet|seven_day_sonnet").StandardCostMicroUSD != 2_250_000 || sonnet.ResetAt != sonnetResetAt {
		t.Fatalf("Sonnet weekly cost did not continue after a five-hour-only update: %+v", sonnet)
	}
}

/**
 * @brief 超额 429 必须更新耗尽的 5h 额度，并保留独立的总周和 Fable 周读数。
 * @param t 测试上下文
 */
func TestAnthropicOverLimitResponseUpdatesChannelQuota(t *testing.T) {
	t.Parallel()
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached=%t", cached), func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			now := time.Now().UTC()
			reset5h := now.Add(3 * time.Hour).Unix()
			reset7d := now.Add(3 * 24 * time.Hour).Unix()
			credential := &anthropicauth.Credential{
				Type: anthropicauth.ChannelType, AccessToken: "overlimit-access", RefreshToken: "overlimit-refresh",
				Expired: now.Add(time.Hour).Format(time.RFC3339), AccountUUID: "overlimit-account",
			}
			if cached {
				previous := 0.22
				credential.PassiveUsage = &anthropicauth.PassiveUsage{
					FiveHour:  &anthropicauth.PassiveUsageWindow{Utilization: &previous, ResetAt: &reset5h},
					SampledAt: now.Add(-time.Minute).Format(time.RFC3339Nano),
				}
			}
			payload, err := credential.JSON()
			if err != nil {
				t.Fatal(err)
			}
			channel, err := store.CreateConfig(context.Background(), newAnthropicOAuthChannel("Anthropic-overlimit", payload))
			if err != nil {
				t.Fatal(err)
			}
			server.anthropicCredentials = newAnthropicCredentialManager(anthropicauth.NewService(server.client), store, nil, nil)
			response := &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header)}
			response.Header.Set(anthropicRateLimit5hStatus, "rejected")
			response.Header.Set(anthropicRateLimit5hUtilization, "1.05")
			response.Header.Set(anthropicRateLimit5hReset, strconv.FormatInt(reset5h, 10))
			response.Header.Set(anthropicRateLimit7dUtilization, "0.69")
			response.Header.Set(anthropicRateLimit7dReset, strconv.FormatInt(reset7d, 10))
			response.Header.Set(anthropicRateLimit7dOIUsage, "0.22")
			response.Header.Set(anthropicRateLimit7dOIReset, strconv.FormatInt(reset7d, 10))
			server.persistDetectionAnthropicPassiveUsage(context.Background(), channel, response)

			c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
			server.HandleChannels(c)
			list := mustParseAPIResponse[[]ChannelWithCooldown](t, w.Body.Bytes())
			if len(list.Data) != 1 || list.Data[0].OAuthUsage == nil {
				t.Fatalf("missing channel usage: %#v", list.Data)
			}
			windows := list.Data[0].OAuthUsage.Windows
			if len(windows) != 3 {
				t.Fatalf("expected 5h, total weekly and Fable weekly windows, got %#v", windows)
			}
			want := map[string]float64{"|five_hour": 100, "|seven_day": 69, "claude fable|seven_day_fable": 22}
			for _, window := range windows {
				key := oauthcost.Key(window.LimitName, window.Kind)
				used, ok := want[key]
				if !ok || math.Abs(window.UsedPercent-used) > 1e-9 || math.Abs(window.RemainingPercent-(100-used)) > 1e-9 {
					t.Errorf("window %s: used=%g remaining=%g, want used=%g remaining=%g", key, window.UsedPercent, window.RemainingPercent, used, 100-used)
				}
				wantReset := reset7d
				if window.Kind == "five_hour" {
					wantReset = reset5h
				}
				if window.ResetAt != wantReset {
					t.Errorf("window %s reset=%d, want %d", key, window.ResetAt, wantReset)
				}
			}
		})
	}
}

func TestHandleOAuthUsageReturnsAntigravityQuotaWithoutLeakingCredential(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	const hubUserAgent = "antigravity/hub/2.40.0 (aidev_client; os_type=darwin; arch=arm64; cl=1042482837)"
	const quotaURL = "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary"
	credential := &antigravityauth.Credential{
		Type: antigravityauth.ChannelType, AccessToken: "at-gravity-quota-secret", RefreshToken: "rt-gravity-quota-secret",
		Expired: time.Now().UTC().Add(30 * 24 * time.Hour).Format(time.RFC3339), Email: "quota@example.com", ProjectID: "forward-bonus-fjkxm",
		PaidTier: &antigravityauth.PaidTier{ID: "old-tier", Name: "Old Tier"},
	}
	payload, err := credential.JSON()
	if err != nil {
		t.Fatalf("Antigravity credential JSON: %v", err)
	}
	channel, err := store.CreateConfig(context.Background(), newAntigravityOAuthChannel("Antigravity quota", payload, antigravityCatalogModels()))
	if err != nil {
		t.Fatalf("create Antigravity channel: %v", err)
	}

	var requestURLs []string
	server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		requestURLs = append(requestURLs, request.URL.String())
		if request.Method != http.MethodPost {
			t.Errorf("usage request method = %s", request.Method)
		}
		if got := request.Header.Get("Authorization"); got != "Bearer at-gravity-quota-secret" {
			t.Errorf("Authorization = %q", got)
		}
		if got := request.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q", got)
		}
		responseBody := ""
		switch request.URL.String() {
		case antigravityauth.DefaultDailyAPIBaseURL + "/v1internal:loadCodeAssist":
			if got := request.Header.Get("User-Agent"); got != hubUserAgent {
				t.Errorf("loadCodeAssist User-Agent = %q", got)
			}
			responseBody = `{"paidTier":{"id":"g1-pro-tier","name":"Google AI Pro","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"25.5","minimumCreditAmountForUsage":"1"}]}}`
		case quotaURL:
			if got := request.Header.Get("User-Agent"); got != hubUserAgent {
				t.Errorf("quota User-Agent = %q", got)
			}
			var body struct {
				Project string `json:"project"`
			}
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				t.Fatalf("decode Antigravity usage request: %v", err)
			}
			if body.Project != "forward-bonus-fjkxm" {
				t.Errorf("project = %q", body.Project)
			}
			responseBody = `{
			"groups":[
				{"displayName":"Gemini Models","buckets":[
					{"bucketId":"gemini-weekly","displayName":"Weekly Limit Remaining","window":"weekly","resetTime":"2026-08-13T08:24:21Z","remainingFraction":1},
					{"bucketId":"gemini-5h","displayName":"Five Hour Limit Remaining","window":"5h","resetTime":"2026-08-06T17:07:55Z","remainingFraction":0.75}
				]},
				{"displayName":"Claude and GPT models","buckets":[
					{"bucketId":"3p-weekly","displayName":"Weekly Limit Remaining","window":"weekly","resetTime":"2026-08-13T08:28:21Z","remainingFraction":0.9}
				]}
			]
		}`
		default:
			t.Errorf("usage request URL = %s", request.URL)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(responseBody)),
			Request:    request,
		}, nil
	})}
	server.antigravityClient = server.client
	server.antigravityService = antigravityauth.NewService(server.client)
	server.antigravityCredentials = newAntigravityCredentialManager(
		server.antigravityService, store,
		func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil,
	)

	path := fmt.Sprintf("/admin/channels/%d/oauth-usage", channel.ID)
	c, w := newTestContext(t, newRequest(http.MethodPost, path, nil))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", channel.ID)}}
	server.HandleOAuthUsage(c)

	if w.Code != http.StatusOK {
		t.Fatalf("usage status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "at-gravity-quota-secret") || strings.Contains(w.Body.String(), "rt-gravity-quota-secret") {
		t.Fatalf("usage response leaked credential: %s", w.Body.String())
	}
	response := mustParseAPIResponse[oauthUsageSummary](t, w.Body.Bytes())
	if response.Data.Provider != antigravityauth.ChannelType || response.Data.PlanType != "" || len(response.Data.Windows) != 3 {
		t.Fatalf("usage summary = %#v", response.Data)
	}
	if credits := response.Data.Credits; !credits.Available() || *credits.Balance != 25.5 || !credits.Fresh(time.Now()) {
		t.Fatalf("missing credits snapshot: %+v", credits)
	}
	if len(requestURLs) != 2 || requestURLs[0] != antigravityauth.DefaultDailyAPIBaseURL+"/v1internal:loadCodeAssist" || requestURLs[1] != quotaURL {
		t.Fatalf("Antigravity usage request order = %v", requestURLs)
	}
	persisted, err := store.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	persistedCredential, err := antigravityauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil || persistedCredential.PaidTier == nil || persistedCredential.PaidTier.DisplayName() != "Google AI Pro" {
		t.Fatalf("persisted paid tier = (%#v, %v)", persistedCredential, err)
	}
	listContext, listResponse := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
	server.HandleChannels(listContext)
	list := mustParseAPIResponse[[]ChannelWithCooldown](t, listResponse.Body.Bytes())
	if len(list.Data) != 1 || list.Data[0].OAuthUsage == nil ||
		list.Data[0].OAuthUsage.Provider != antigravityauth.ChannelType || len(list.Data[0].OAuthUsage.Windows) != 3 {
		t.Fatalf("persisted Antigravity usage = %+v", list.Data)
	}
	windows := response.Data.Windows
	if windows[0].LimitName != "Gemini Models" || windows[0].Kind != "gemini-weekly" || windows[0].RemainingPercent != 100 || windows[0].UsedPercent != 0 || windows[0].LimitWindowSeconds != weeklyUsageWindowSeconds || windows[0].ResetAt != 1786609461 {
		t.Fatalf("Gemini weekly window = %#v", windows[0])
	}
	if windows[1].Kind != "gemini-5h" || windows[1].RemainingPercent != 75 || windows[1].UsedPercent != 25 || windows[1].LimitWindowSeconds != 5*60*60 || windows[1].ResetAt != 1786036075 {
		t.Fatalf("Gemini five-hour window = %#v", windows[1])
	}
	if windows[2].LimitName != "Claude and GPT models" || windows[2].Kind != "3p-weekly" || windows[2].RemainingPercent != 90 {
		t.Fatalf("third-party weekly window = %#v", windows[2])
	}
}

/**
 * @brief 验证 Antigravity 重置后读到旧副本时，额度快照和成本账本都沿用已确认的新窗口。
 * @param t Go 测试上下文。
 */
func TestPersistOAuthUsageKeepsAntigravityWindowAfterStaleReplica(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	credential := &antigravityauth.Credential{
		Type: antigravityauth.ChannelType, AccessToken: "test-access", RefreshToken: "test-refresh",
		Expired: "2026-12-31T00:00:00Z", ProjectID: "quota-project",
	}
	payload, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	channel, err := store.CreateConfig(ctx, newAntigravityOAuthChannel("Antigravity replica quota", payload, antigravityCatalogModels()))
	if err != nil {
		t.Fatal(err)
	}
	parseTime := func(raw string) time.Time {
		t.Helper()
		value, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	const name, kind = "Gemini Models", "gemini-weekly"
	key := oauthcost.Key(name, kind)
	oldReset := parseTime("2026-11-21T00:00:17Z")
	newReset := parseTime("2026-11-24T23:28:31Z")
	seedQuotaLedger(t, store, channel.ID, parseTime("2026-11-17T09:00:00Z"), "gemini-3.8-flash", 5_000_000)

	// 前三次刷新使用 Google 旧副本重现的读取顺序，第二个额度桶独立刷新。
	for _, step := range []struct {
		name        string
		at          string
		resetAt     time.Time
		left        float64
		wantReset   time.Time
		wantLeft    float64
		wantSibling float64
		wantCost    int64
	}{
		{"before reset", "2026-11-17T09:44:06Z", oldReset, 7.32, oldReset, 7.32, 80, 5_000_000},
		{"new window", "2026-11-17T23:28:31Z", newReset, 100, newReset, 100, 78, 0},
		{"old replica", "2026-11-17T23:30:55Z", oldReset, 5.05, newReset, 100, 76, 7_000_000},
		{"small reset correction", "2026-11-17T23:34:31Z", newReset.Add(-time.Minute), 95, newReset.Add(-time.Minute), 95, 74, 7_000_000},
		{"expired old replica", "2026-11-21T00:01:00Z", oldReset, 5.05, newReset.Add(-time.Minute), 95, 73, 7_000_000},
		{"following period", "2026-11-25T00:00:00Z", newReset.AddDate(0, 0, 7), 99, newReset.AddDate(0, 0, 7), 99, 72, 0},
	} {
		t.Run(step.name, func(t *testing.T) {
			if step.name == "old replica" {
				seedQuotaLedger(t, store, channel.ID, parseTime("2026-11-17T23:29:00Z"), "gemini-3.8-flash", 7_000_000)
			}
			at := parseTime(step.at)
			incoming := &oauthUsageSummary{
				Provider: antigravityauth.ChannelType,
				Windows: []oauthUsageWindow{
					{LimitName: name, Kind: kind, LimitWindowSeconds: weeklyUsageWindowSeconds,
						ResetAt: step.resetAt.Unix(), UsedPercent: 100 - step.left, RemainingPercent: step.left, SampledAt: at},
					{LimitName: "Claude and GPT models", Kind: kind, LimitWindowSeconds: weeklyUsageWindowSeconds,
						ResetAt: at.Add(7 * 24 * time.Hour).Unix(), UsedPercent: 100 - step.wantSibling, RemainingPercent: step.wantSibling, SampledAt: at},
				},
			}
			cfg, err := store.GetConfig(ctx, channel.ID)
			if err != nil {
				t.Fatal(err)
			}
			got, err := server.persistOAuthUsage(ctx, cfg, incoming, at.Add(-time.Second), at)
			if err != nil {
				t.Fatal(err)
			}
			assertWindows := func(windows []oauthUsageWindow) {
				t.Helper()
				if len(windows) != 2 || windows[0].ResetAt != step.wantReset.Unix() ||
					windows[0].RemainingPercent != step.wantLeft || windows[0].UsedPercent != 100-step.wantLeft ||
					windows[1].RemainingPercent != step.wantSibling {
					t.Fatalf("windows = %+v, want Gemini reset %s, Gemini remaining %g, and sibling remaining %g", windows, step.wantReset, step.wantLeft, step.wantSibling)
				}
			}
			assertWindows(got.Windows)
			if got.Windows[0].StandardCostMicroUSD == nil || *got.Windows[0].StandardCostMicroUSD != step.wantCost {
				t.Fatalf("returned Gemini cost = %+v, want %d", got.QuotaCostUsage.FindWindow(key), step.wantCost)
			}
			cfg, err = store.GetConfig(ctx, channel.ID)
			if err != nil {
				t.Fatal(err)
			}
			state, err := parseOAuthUsageCredentialState(cfg)
			if err != nil {
				t.Fatal(err)
			}
			persisted, _, _ := persistedOAuthUsage(state.oauthUsage, antigravityauth.ChannelType)
			if persisted == nil {
				t.Fatal("no persisted quota snapshot")
			}
			assertWindows(persisted.Windows)
			if window := quotaCostViewAt(t, store, channel.ID, at).FindWindow(key); window == nil ||
				window.ResetAt != step.wantReset.Unix() || window.StandardCostMicroUSD != step.wantCost {
				t.Fatalf("persisted Gemini cost window = %+v, want reset %s and cost %d", window, step.wantReset, step.wantCost)
			}
		})
	}
}

/**
 * @brief 验证 Antigravity 元数据明确返回 TOS 拒绝时仅停用实际被拒账号，并中止额度查询。
 * @param t 测试上下文。
 */
func TestHandleOAuthUsageAntigravityMetadataTOS(t *testing.T) {
	t.Parallel()
	const tosBody = `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`
	const ordinaryForbidden = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"TOS_VIOLATION"}}`
	for _, tc := range []struct {
		name         string
		project      string
		response     string
		renewAccount bool
		replacement  bool
		wantDisabled bool
		wantQuota    bool
	}{
		{name: "project discovery", response: tosBody, wantDisabled: true},
		{name: "subscription", project: "project", response: tosBody, wantDisabled: true},
		{name: "access token renewed", project: "project", response: tosBody, renewAccount: true, wantDisabled: true},
		{name: "account replaced", project: "project", response: tosBody, renewAccount: true, replacement: true},
		{name: "ordinary forbidden", project: "project", response: ordinaryForbidden, wantQuota: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := newCodexAuthTestStore(t)
			server := NewServer(store)
			t.Cleanup(func() {
				shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if err := server.Shutdown(shutdownCtx); err != nil {
					t.Errorf("shutdown: %v", err)
				}
			})
			credential := &antigravityauth.Credential{
				Type: antigravityauth.ChannelType, AccessToken: "original-at", RefreshToken: "original-rt",
				Expired: time.Now().Add(time.Hour).Format(time.RFC3339), ProjectID: tc.project,
			}
			original, err := credential.JSON()
			if err != nil {
				t.Fatal(err)
			}
			channel, err := store.CreateConfig(ctx, newAntigravityOAuthChannel("Antigravity metadata", original, antigravityCatalogModels()))
			if err != nil {
				t.Fatal(err)
			}
			expected := original
			if tc.renewAccount {
				credential.AccessToken = "new-at"
				if tc.replacement {
					credential.RefreshToken = "new-rt"
				}
				expected, err = credential.JSON()
				if err != nil {
					t.Fatal(err)
				}
			}
			var metadataCalls, quotaCalls atomic.Int32
			server.antigravityClient = &http.Client{Transport: oauthUsageRoundTripper(func(req *http.Request) (*http.Response, error) {
				status, body := http.StatusForbidden, tc.response
				switch req.URL.Path {
				case "/v1internal:loadCodeAssist":
					metadataCalls.Add(1)
					if auth := req.Header.Get("Authorization"); auth != "Bearer original-at" {
						return nil, fmt.Errorf("unexpected metadata authorization %q", auth)
					}
					if tc.renewAccount {
						ok, err := store.CompareAndSwapOAuthCredential(req.Context(), channel.ID, model.AuthTypeAntigravityOAuth, original, expected)
						if err != nil || !ok {
							return nil, fmt.Errorf("replacing credential: swapped=%v err=%w", ok, err)
						}
					}
				case antigravityUsagePath:
					quotaCalls.Add(1)
					status, body = http.StatusOK, `{"groups":[{"buckets":[{"remainingFraction":0.5}]}]}`
				default:
					return nil, fmt.Errorf("unexpected Antigravity path %s", req.URL.Path)
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}

			summary, err := server.refreshOAuthUsage(ctx, channel.ID)
			if tc.wantQuota {
				if err != nil || summary == nil || quotaCalls.Load() != 1 {
					t.Fatalf("ordinary 403: summary=%+v err=%v quota calls=%d", summary, err, quotaCalls.Load())
				}
			} else if err == nil || !strings.Contains(err.Error(), "TOS_VIOLATION") || quotaCalls.Load() != 0 {
				t.Fatalf("TOS denial: err=%v quota calls=%d", err, quotaCalls.Load())
			}
			if metadataCalls.Load() != 1 {
				t.Fatalf("metadata calls=%d, want 1", metadataCalls.Load())
			}
			persisted, err := store.GetConfig(ctx, channel.ID)
			if err != nil {
				t.Fatal(err)
			}
			if persisted.Enabled == tc.wantDisabled || (tc.renewAccount && persisted.OAuthCredential != expected) {
				t.Fatalf("channel enabled=%v, want %v, credential matches latest=%v", persisted.Enabled, !tc.wantDisabled, persisted.OAuthCredential == expected)
			}
		})
	}
}

func TestHandleOAuthUsageAntigravityQuotaFollowsChannelEndpoint(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name          string
		configuredURL string
		overrideURL   string
		wantQuotaURL  string
		wantLoadURL   string
	}{
		{
			name: "legacy production URL uses daily", configuredURL: antigravityProdBaseURL,
			wantQuotaURL: "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary",
			wantLoadURL:  "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist",
		},
		{
			name: "custom channel URL", configuredURL: "https://gravity-relay.example.test/",
			wantQuotaURL: "https://gravity-relay.example.test/v1internal:retrieveUserQuotaSummary",
			wantLoadURL:  "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist",
		},
		{
			name: "global URL overrides channel URL", configuredURL: antigravityDailyBaseURL,
			overrideURL:  "https://gravity-global.example.test",
			wantQuotaURL: "https://gravity-global.example.test/v1internal:retrieveUserQuotaSummary",
			wantLoadURL:  "https://gravity-global.example.test/v1internal:loadCodeAssist",
		},
		{
			name: "AICode keeps broad quota grant on Cloud Code", configuredURL: antigravityauth.AICodeAPIBaseURL,
			overrideURL:  antigravityauth.AICodePreprodAPIBaseURL,
			wantQuotaURL: "https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary",
			wantLoadURL:  "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := newInMemoryServerWithSettings(t, map[string]string{config.AntigravityURLSettingKey: tt.overrideURL})
			var quotaURLs, loadURLs []string
			server.antigravityClient = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				body := `{}`
				if strings.HasSuffix(req.URL.Path, ":retrieveUserQuotaSummary") {
					quotaURLs = append(quotaURLs, req.URL.String())
					body = `{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-5h","window":"5h","resetTime":"2026-08-06T17:07:55Z","remainingFraction":0.5}]}]}`
				}
				if strings.HasSuffix(req.URL.Path, ":loadCodeAssist") {
					loadURLs = append(loadURLs, req.URL.String())
				}
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(body)), Request: req,
				}, nil
			})}
			cfg := createAntigravityOAuthChannelForAdminTest(t, server, tt.configuredURL)
			channelID := fmt.Sprintf("%d", cfg.ID)
			c, w := newTestContext(t, newRequest(http.MethodPost, "/admin/channels/"+channelID+"/oauth-usage", nil))
			c.Params = gin.Params{{Key: "id", Value: channelID}}
			server.HandleOAuthUsage(c)

			if w.Code != http.StatusOK {
				t.Fatalf("usage status=%d body=%s", w.Code, w.Body.String())
			}
			if !reflect.DeepEqual(quotaURLs, []string{tt.wantQuotaURL}) {
				t.Fatalf("quota URLs = %v, want %s", quotaURLs, tt.wantQuotaURL)
			}
			if !reflect.DeepEqual(loadURLs, []string{tt.wantLoadURL}) {
				t.Fatalf("loadCodeAssist URLs = %v, want %s", loadURLs, tt.wantLoadURL)
			}
		})
	}
}

func TestHandleOAuthUsageHidesUpstreamErrorBody(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, &codexauth.Credential{
		Type: "codex", AccessToken: "at-safe", RefreshToken: "rt-safe",
		Expired: time.Now().UTC().Add(30 * 24 * time.Hour).Format(time.RFC3339), AccountID: "account-safe",
	}, "")
	if err != nil {
		t.Fatalf("createOrUpdateCodexChannel() error = %v", err)
	}
	server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Body:       io.NopCloser(strings.NewReader(`{"access_token":"upstream-secret","error":"expired"}`)),
			Request:    request,
		}, nil
	})}
	server.codexCredentials = newCodexCredentialManager(
		codexauth.NewService(server.client), store,
		func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil,
	)

	c, w := newTestContext(t, newRequest(http.MethodPost, "/admin/channels/1/oauth-usage", nil))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", channel.ID)}}
	server.HandleOAuthUsage(c)

	if w.Code != http.StatusBadGateway {
		t.Fatalf("usage status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "upstream-secret") || strings.Contains(w.Body.String(), "at-safe") {
		t.Fatalf("usage error leaked sensitive content: %s", w.Body.String())
	}
}

func TestHandleOAuthUsageRejectsUnsupportedChannel(t *testing.T) {
	t.Parallel()
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	channel, err := store.CreateConfig(context.Background(), &model.Config{
		Name: "API key channel", AuthType: model.AuthTypeAPIKey, Enabled: true,
		URLs: model.ChannelURLs{{URL: "https://api.example.test"}},
	})
	if err != nil {
		t.Fatalf("create API key channel: %v", err)
	}

	c, w := newTestContext(t, newRequest(http.MethodPost, "/admin/channels/1/oauth-usage", nil))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", channel.ID)}}
	server.HandleOAuthUsage(c)

	if w.Code != http.StatusConflict {
		t.Fatalf("usage status=%d body=%s", w.Code, w.Body.String())
	}
}

/**
 * @brief 为不涉及模型发现的账号测试提供可用的上游目录响应。
 * @param t 测试上下文
 * @return 仅接受模型目录查询的 HTTP 客户端
 */
func anthropicCatalogTestClient(t *testing.T) *http.Client {
	t.Helper()
	return &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path != "/v1/models" {
			t.Errorf("unexpected catalog URL %s", request.URL)
		}
		return jsonResponse(request, `{"data":[{"id":"claude-fable-5-2"}],"has_more":false}`)
	})}
}

func TestAnthropicOAuthManagerValidatesCombinedCodeStateAndCreatesChannel(t *testing.T) {
	t.Parallel()
	var exchangedState string
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"data":[{"id":"claude-fable-5-2"},{"id":"claude-opus-5-5"}],"has_more":false}`)
			return
		}
		var payload map[string]string
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Errorf("decode token request: %v", err)
		}
		exchangedState = payload["state"]
		_, _ = io.WriteString(w, `{"access_token":"anthropic-access","refresh_token":"anthropic-refresh","token_type":"Bearer","expires_in":3600,"scope":"user:inference","organization":{"uuid":"org-1"},"account":{"uuid":"account-1","email_address":"user@example.com"}}`)
	}))
	defer tokenServer.Close()
	service := anthropicauth.NewService(tokenServer.Client())
	service.TokenURL = tokenServer.URL
	_, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	manager := newAnthropicOAuthManager(service, store, tokenServer.URL, nil)
	defer manager.close()

	_, state, err := manager.start(oauthLoginOptions{})
	if err != nil {
		t.Fatalf("start() error = %v", err)
	}
	if _, err := manager.submitAuthorizationCode(state, "code-1#wrong-state"); err == nil {
		t.Fatal("state mismatch was accepted")
	}
	if _, err := manager.submitAuthorizationCode(state, "code-1#"+state); err != nil {
		t.Fatalf("submitAuthorizationCode() error = %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		status, ok := manager.status(state)
		if !ok {
			t.Fatal("OAuth session disappeared")
		}
		if status.Status == "complete" {
			if status.ChannelID == 0 || exchangedState != state {
				t.Fatalf("status=%+v exchanged state=%q", status, exchangedState)
			}
			channel, getErr := store.GetConfig(context.Background(), status.ChannelID)
			if getErr != nil || !channel.UsesAnthropicOAuth() || !channel.SupportsModel("claude-fable-5-2") ||
				!channel.SupportsModel("claude-opus-5-5") ||
				len(channel.ModelEntries) != 2 {
				t.Fatalf("created channel=%+v err=%v", channel, getErr)
			}
			break
		}
		if status.Status == "error" {
			t.Fatalf("OAuth failed: %s", status.Error)
		}
		if time.Now().After(deadline) {
			t.Fatalf("OAuth did not complete: %+v", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

/**
 * @brief 验证首次 OAuth 登录在实时目录失败时不创建渠道。
 * @param t 测试上下文
 */
func TestAnthropicOAuthManagerCatalogFailureDoesNotCreateChannel(t *testing.T) {
	t.Parallel()
	for _, catalog := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "unavailable", status: http.StatusServiceUnavailable, body: `{}`},
		{name: "empty", status: http.StatusOK, body: `{"data":[],"has_more":false}`},
	} {
		t.Run(catalog.name, func(t *testing.T) {
			store := newCodexAuthTestStore(t)
			service := anthropicauth.NewService(&http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
				if request.URL.Path == "/v1/models" {
					return jsonResponseStatus(request, catalog.status, catalog.body)
				}
				return jsonResponse(request, `{"access_token":"at-login","refresh_token":"rt-login","expires_in":3600,"account":{"uuid":"failed-models","email_address":"models-failed@example.com"}}`)
			})})
			manager := newAnthropicOAuthManager(service, store, anthropicauth.DefaultUpstreamURL, nil)
			defer manager.close()
			_, state, err := manager.start(oauthLoginOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := manager.submitAuthorizationCode(state, "code#"+state); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				status, ok := manager.status(state)
				if !ok {
					t.Fatal("OAuth session disappeared")
				}
				if status.Status == "error" {
					break
				}
				if status.Status == "complete" || time.Now().After(deadline) {
					t.Fatalf("expected login failure: %+v", status)
				}
				time.Sleep(10 * time.Millisecond)
			}
			channels, err := store.ListConfigs(context.Background())
			if err != nil || len(channels) != 0 {
				t.Fatalf("failed login saved channels: %v, %v", channels, err)
			}
		})
	}
}

func TestAnthropicOAuthLoginEgressesThroughSessionProxy(t *testing.T) {
	t.Parallel()
	const tokenResponse = `{"access_token":"anthropic-access","refresh_token":"anthropic-refresh","token_type":"Bearer","expires_in":3600,"scope":"user:inference","organization":{"uuid":"org-1"},"account":{"uuid":"account-1","email_address":"user@example.com"}}`
	newProxy := func(hits *atomic.Int32) *httptest.Server {
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			hits.Add(1)
			if request.Host == "anthropic-models.invalid" && request.URL.Path == "/v1/models" {
				_, _ = io.WriteString(w, `{"data":[{"id":"claude-fable-5-2"}],"has_more":false}`)
				return
			}
			if request.Host != "anthropic-token.invalid" {
				t.Errorf("proxy forwarded host %q", request.Host)
			}
			_, _ = io.WriteString(w, tokenResponse)
		}))
		t.Cleanup(proxy.Close)
		return proxy
	}
	var firstHits, secondHits, directHits atomic.Int32
	firstProxy, secondProxy := newProxy(&firstHits), newProxy(&secondHits)
	service := anthropicauth.NewService(&http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		directHits.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(tokenResponse)), Request: request,
		}, nil
	})})
	service.TokenURL = "http://anthropic-token.invalid/v1/oauth/token"
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.anthropicOAuth = newAnthropicOAuthManager(service, store, "http://anthropic-models.invalid", nil)
	defer server.anthropicOAuth.close()

	start := func(body any) *httptest.ResponseRecorder {
		t.Helper()
		request := newRequest(http.MethodPost, "/admin/anthropic/oauth/start", nil)
		if body != nil {
			request = newJSONRequest(t, http.MethodPost, "/admin/anthropic/oauth/start", body)
		}
		c, w := newTestContext(t, request)
		server.HandleStartAnthropicOAuth(c)
		return w
	}
	login := func(body any) *model.Config {
		t.Helper()
		w := start(body)
		if w.Code != http.StatusOK {
			t.Fatalf("start status=%d body=%s", w.Code, w.Body.String())
		}
		var started struct {
			State string `json:"state"`
		}
		mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &started)
		if _, err := server.anthropicOAuth.submitAuthorizationCode(started.State, "code-1#"+started.State); err != nil {
			t.Fatalf("submitAuthorizationCode() error = %v", err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for {
			status, ok := server.anthropicOAuth.status(started.State)
			if !ok {
				t.Fatal("OAuth session disappeared")
			}
			if status.Status == "complete" {
				channel, err := store.GetConfig(context.Background(), status.ChannelID)
				if err != nil {
					t.Fatalf("GetConfig() error = %v", err)
				}
				return channel
			}
			if status.Status == "error" {
				t.Fatalf("OAuth failed: %s", status.Error)
			}
			if time.Now().After(deadline) {
				t.Fatalf("OAuth did not complete: %+v", status)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	created := login(map[string]string{"proxy_url": " " + firstProxy.URL + " "})
	if created.ProxyURL != firstProxy.URL || firstHits.Load() != 2 || directHits.Load() != 0 {
		t.Fatalf("created proxy=%q proxy hits=%d direct hits=%d", created.ProxyURL, firstHits.Load(), directHits.Load())
	}
	kept := login(nil)
	if kept.ID != created.ID || kept.ProxyURL != firstProxy.URL || directHits.Load() != 1 {
		t.Fatalf("direct reauthorization channel=%d proxy=%q direct hits=%d", kept.ID, kept.ProxyURL, directHits.Load())
	}
	replaced := login(map[string]string{"proxy_url": secondProxy.URL})
	if replaced.ID != created.ID || replaced.ProxyURL != secondProxy.URL || secondHits.Load() != 1 {
		t.Fatalf("proxied reauthorization channel=%d proxy=%q proxy hits=%d", replaced.ID, replaced.ProxyURL, secondHits.Load())
	}
	if w := start(map[string]string{"proxy_url": "ftp://127.0.0.1:9"}); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid proxy status=%d body=%s", w.Code, w.Body.String())
	}
}

func TestAnthropicCookieAuthEndpointRemoved(t *testing.T) {
	server := newInMemoryServer(t)
	engine := gin.New()
	server.SetupRoutes(engine)

	request := newJSONRequest(t, http.MethodPost, "/admin/anthropic/oauth/cookie", map[string]string{
		"session_key": "removed-cookie-credential",
	})
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("removed Cookie endpoint status=%d, want 404 body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestSameAnthropicIdentityNeverUsesSharedOrganization(t *testing.T) {
	t.Parallel()
	first := &anthropicauth.Credential{OrgUUID: "shared-org"}
	second := &anthropicauth.Credential{OrgUUID: "shared-org"}
	if sameAnthropicIdentity(first, second) {
		t.Fatal("organization UUID is not an account identity")
	}
	first.AccountUUID, second.AccountUUID = "account-1", "account-1"
	if !sameAnthropicIdentity(first, second) {
		t.Fatal("matching account UUID should identify the same account")
	}
}

func TestAnthropicCredentialManagerPersistsRotatedRefreshToken(t *testing.T) {
	t.Parallel()
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		var payload map[string]string
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Errorf("decode refresh request: %v", err)
		}
		if payload["refresh_token"] != "old-refresh" {
			t.Errorf("refresh token = %q", payload["refresh_token"])
		}
		_, _ = io.WriteString(w, `{"access_token":"new-access","refresh_token":"rotated-refresh","token_type":"Bearer","expires_in":3600}`)
	}))
	defer tokenServer.Close()
	service := anthropicauth.NewService(tokenServer.Client())
	service.TokenURL = tokenServer.URL
	_, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	credential := &anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "old-access", RefreshToken: "old-refresh",
		Expired:     time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
		AccountUUID: "account-1", EmailAddress: "user@example.com",
	}
	raw, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	channel, err := store.CreateConfig(context.Background(), newAnthropicOAuthChannel("Anthropic-test", raw))
	if err != nil {
		t.Fatal(err)
	}
	manager := newAnthropicCredentialManager(service, store, nil, nil)
	refreshed, err := manager.credential(context.Background(), channel, false)
	if err != nil {
		t.Fatalf("credential() error = %v", err)
	}
	if refreshed.AccessToken != "new-access" || refreshed.RefreshToken != "rotated-refresh" {
		t.Fatalf("refreshed credential = %+v", refreshed)
	}
	persisted, err := store.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	winner, err := anthropicauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil || winner.RefreshToken != "rotated-refresh" || winner.AccountUUID != "account-1" {
		t.Fatalf("persisted credential=%+v err=%v", winner, err)
	}
}

func TestHandleRefreshAnthropicCredentialReturnsUpstreamErrorDetails(t *testing.T) {
	t.Parallel()
	const upstreamBody = `{"error":"invalid_grant","error_description":"refresh token expired"}`
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		var payload map[string]string
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Errorf("decode refresh request: %v", err)
		}
		if payload["refresh_token"] != "expired-refresh" {
			t.Errorf("refresh token = %q", payload["refresh_token"])
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, upstreamBody)
	}))
	defer tokenServer.Close()

	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	credential := &anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "old-access", RefreshToken: "expired-refresh",
		Expired: time.Now().Add(time.Hour).UTC().Format(time.RFC3339), AccountUUID: "account-1",
	}
	raw, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	channel, err := store.CreateConfig(context.Background(), newAnthropicOAuthChannel("Anthropic-expired", raw))
	if err != nil {
		t.Fatal(err)
	}
	service := anthropicauth.NewService(tokenServer.Client())
	service.TokenURL = tokenServer.URL
	server.anthropicCredentials = newAnthropicCredentialManager(service, store, nil, nil)

	request := newRequest(http.MethodPost, fmt.Sprintf("/admin/channels/%d/anthropic-credential/refresh", channel.ID), nil)
	c, recorder := newTestContext(t, request)
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channel.ID, 10)}}
	server.HandleRefreshAnthropicCredential(c)

	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("refresh status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	response := mustParseAPIResponse[any](t, recorder.Body.Bytes())
	want := fmt.Sprintf("refresh Anthropic credential for channel %d: anthropic token endpoint returned HTTP 400: %s", channel.ID, upstreamBody)
	if response.Success || response.Error != want {
		t.Fatalf("refresh response=%+v, want error %q", response, want)
	}
}

/**
 * @brief 验证显式账号冻结后，管理端刷新会禁用当时的凭证快照，并保留并发重新授权。
 * @param t 当前测试上下文。
 */
func TestHandleRefreshAnthropicCredentialAccountOnHold(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		reauthorize bool
	}{
		{name: "disable matching credential"},
		{name: "preserve concurrent reauthorization", reauthorize: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			credential := &anthropicauth.Credential{
				Type: anthropicauth.ChannelType, AccessToken: "old-access", RefreshToken: "old-refresh",
				Expired: time.Now().Add(time.Hour).UTC().Format(time.RFC3339), AccountUUID: "account-1",
			}
			raw, err := credential.JSON()
			if err != nil {
				t.Fatal(err)
			}
			channel, err := store.CreateConfig(t.Context(), newAnthropicOAuthChannel("Anthropic-account-hold", raw))
			if err != nil {
				t.Fatal(err)
			}
			credential.AccessToken, credential.RefreshToken = "new-access", "new-refresh"
			winner, err := credential.JSON()
			if err != nil {
				t.Fatal(err)
			}
			server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
				if tt.reauthorize {
					updated, err := store.CompareAndSwapOAuthCredential(request.Context(), channel.ID, model.AuthTypeAnthropicOAuth, raw, winner)
					if err != nil || !updated {
						t.Errorf("persist concurrent winner: updated=%v err=%v", updated, err)
					}
				}
				return jsonResponseStatus(request, http.StatusBadRequest, `{"error":"invalid_grant","error_description":"account_on_hold"}`)
			})}
			c, recorder := newTestContext(t, newRequest(http.MethodPost, fmt.Sprintf("/admin/channels/%d/anthropic-credential/refresh", channel.ID), nil))
			c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channel.ID, 10)}}
			server.HandleRefreshAnthropicCredential(c)

			wantStatus, wantCredential := http.StatusBadGateway, raw
			if tt.reauthorize {
				wantStatus, wantCredential = http.StatusOK, winner
			}
			if recorder.Code != wantStatus || (!tt.reauthorize && !strings.Contains(recorder.Body.String(), "account_on_hold")) {
				t.Fatalf("refresh status=%d, want %d, body=%s", recorder.Code, wantStatus, recorder.Body.String())
			}
			stored, err := store.GetConfig(t.Context(), channel.ID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.Enabled != tt.reauthorize || stored.OAuthCredential != wantCredential {
				t.Fatalf("stored enabled=%v, credential matches expected=%v", stored.Enabled, stored.OAuthCredential == wantCredential)
			}
		})
	}
}

func TestAnthropicCredentialManagerConsumesConcurrentCASWinnerAfterInvalidGrant(t *testing.T) {
	t.Parallel()
	_, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	oldCredential := &anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "old-access", RefreshToken: "old-refresh",
		Expired: time.Now().Add(time.Hour).UTC().Format(time.RFC3339), AccountUUID: "account-1",
	}
	oldRaw, err := oldCredential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	channel, err := store.CreateConfig(context.Background(), newAnthropicOAuthChannel("Anthropic-race", oldRaw))
	if err != nil {
		t.Fatal(err)
	}
	winnerCredential := &anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "winner-access", RefreshToken: "winner-refresh",
		Expired: time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339), AccountUUID: "account-1",
	}
	winnerRaw, err := winnerCredential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		updated, updateErr := store.CompareAndSwapOAuthCredential(
			context.Background(), channel.ID, model.AuthTypeAnthropicOAuth, oldRaw, winnerRaw,
		)
		if updateErr != nil || !updated {
			t.Errorf("persist concurrent winner: updated=%v err=%v", updated, updateErr)
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
	}))
	defer tokenServer.Close()
	service := anthropicauth.NewService(tokenServer.Client())
	service.TokenURL = tokenServer.URL
	manager := newAnthropicCredentialManager(service, store, nil, nil)

	winner, err := manager.credential(context.Background(), channel, true)
	if err != nil {
		t.Fatalf("credential() error = %v", err)
	}
	if winner.AccessToken != "winner-access" || winner.RefreshToken != "winner-refresh" {
		t.Fatalf("credential() winner = %+v", winner)
	}
}

func TestAnthropicCredentialManagerMergesRepeatedMetadataWinnersWithoutRefreshingTwice(t *testing.T) {
	t.Parallel()
	_, baseStore, cleanup := setupAdminTestServer(t)
	defer cleanup()
	oldCredential := &anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "old-access", RefreshToken: "old-refresh",
		Expired: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339), AccountUUID: "account-1",
	}
	oldRaw, err := oldCredential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	channel, err := baseStore.CreateConfig(context.Background(), newAnthropicOAuthChannel("Anthropic-metadata-race", oldRaw))
	if err != nil {
		t.Fatal(err)
	}
	store := &anthropicMetadataChurnStore{Store: baseStore}
	store.remaining.Store(5)
	var refreshCount atomic.Int32
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if refreshCount.Add(1) != 1 {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"access_token":"new-access","refresh_token":"rotated-refresh","expires_in":3600}`)
	}))
	defer tokenServer.Close()
	service := anthropicauth.NewService(tokenServer.Client())
	service.TokenURL = tokenServer.URL
	manager := newAnthropicCredentialManager(service, store, nil, nil)

	refreshed, err := manager.credential(context.Background(), channel, false)
	if err != nil {
		t.Fatalf("credential() error = %v", err)
	}
	if refreshCount.Load() != 1 || refreshed.AccessToken != "new-access" || refreshed.RefreshToken != "rotated-refresh" ||
		refreshed.PlanType != "Concurrent 5" {
		t.Fatalf("refreshed credential = %+v; refresh count = %d", refreshed, refreshCount.Load())
	}
	persisted, err := baseStore.GetConfig(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	winner, err := anthropicauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil || winner.RefreshToken != "rotated-refresh" || winner.PlanType != "Concurrent 5" {
		t.Fatalf("persisted credential = %+v, %v", winner, err)
	}
}

func TestMergeCodexPassiveUsageIgnoresResetJitterWithinSamePeriod(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, time.August, 18, 3, 0, 0, 0, time.UTC)
	resetAt := base.Add(6 * 24 * time.Hour).Unix()
	window := func(usedPercent float64, resetAt int64, sampledAt time.Time) codexauth.PassiveUsageWindow {
		return codexauth.PassiveUsageWindow{
			Scope: "codex", LimitName: "codex", Kind: "primary",
			UsedPercent: usedPercent, LimitWindowSeconds: 604800, ResetAt: resetAt,
			SampledAt: sampledAt.UTC().Format(time.RFC3339Nano),
		}
	}
	current, changed := mergeCodexPassiveUsageWithScopes(nil, []codexauth.PassiveUsageWindow{window(53, resetAt, base)}, base, nil)
	if !changed {
		t.Fatal("first sample must be recorded")
	}

	// SSE rate_limits 事件只给 resets_in_seconds，换算出的绝对时间每次都差几秒，
	// 但指的是同一个周期——不能因此重写一遍凭证。
	for i, jitter := range []int64{7, -3, 41} {
		at := base.Add(time.Duration(i+1) * time.Minute)
		next, changed := mergeCodexPassiveUsageWithScopes(current, []codexauth.PassiveUsageWindow{window(53, resetAt+jitter, at)}, at, nil)
		if changed {
			t.Fatalf("jitter %ds rewrote the credential", jitter)
		}
		if got := next.Windows[0].ResetAt; got != resetAt {
			t.Fatalf("jitter %ds moved the anchored reset to %d", jitter, got)
		}
	}

	// 真实变化仍然必须落库：用量前进、周期滚动。
	at := base.Add(time.Hour)
	if _, changed := mergeCodexPassiveUsageWithScopes(current, []codexauth.PassiveUsageWindow{window(54, resetAt+7, at)}, at, nil); !changed {
		t.Fatal("used percent change must be recorded")
	}
	if _, changed := mergeCodexPassiveUsageWithScopes(current, []codexauth.PassiveUsageWindow{window(53, resetAt+604800, at)}, at, nil); !changed {
		t.Fatal("period rollover must be recorded")
	}
}

func TestTrackedOAuthProvidersResetOnlyRolledBackCostWindows(t *testing.T) {
	t.Parallel()
	providers := []string{
		codexauth.ChannelType,
		anthropicauth.ChannelType,
		antigravityauth.ChannelType,
		xaiauth.ChannelType,
	}
	for _, provider := range providers {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, time.August, 24, 2, 0, 0, 0, time.UTC)
			fiveHourResetAt := now.Add(4 * time.Hour)
			weeklyResetAt := now.Add(6 * 24 * time.Hour)
			initial := &oauthUsageSummary{Provider: provider, Windows: []oauthUsageWindow{
				{LimitName: "account", Kind: "five_hour", UsedPercent: 40,
					LimitWindowSeconds: 5 * 60 * 60, ResetAt: fiveHourResetAt.Unix(), SampledAt: now},
				{LimitName: "account", Kind: "weekly", UsedPercent: 73,
					LimitWindowSeconds: 7 * 24 * 60 * 60, ResetAt: weeklyResetAt.Unix(), SampledAt: now},
			}}
			usage := reconcileOAuthQuotaCostUsage(nil, initial, now)

			resetSampledAt := now.Add(time.Hour)
			reset := &oauthUsageSummary{Provider: provider, Windows: []oauthUsageWindow{
				{LimitName: "account", Kind: "five_hour", UsedPercent: 41,
					LimitWindowSeconds: 5 * 60 * 60, ResetAt: resetSampledAt.Add(5 * time.Hour).Unix(), SampledAt: resetSampledAt},
				// reset_at 只移动一天，不足半个周周期；必须由使用率回退识别提前重置。
				{LimitName: "account", Kind: "weekly", UsedPercent: 5,
					LimitWindowSeconds: 7 * 24 * 60 * 60, ResetAt: weeklyResetAt.Add(24 * time.Hour).Unix(), SampledAt: resetSampledAt},
			}}
			usage = reconcileOAuthQuotaCostUsage(usage, reset, resetSampledAt)
			fiveHour := oauthcost.Find(usage, oauthcost.Key("account", "five_hour"))
			weekly := oauthcost.Find(usage, oauthcost.Key("account", "weekly"))
			if fiveHour == nil || fiveHour.CountFromAt != 0 {
				t.Fatalf("unrolled 5-hour window followed weekly reset: %#v", fiveHour)
			}
			if weekly == nil || weekly.CountFromAt != resetSampledAt.Unix() {
				t.Fatalf("weekly window did not reset: %#v", weekly)
			}
		})
	}
}

func TestXAIAccountingFallbackDetectsUsageRollback(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.August, 24, 2, 0, 0, 0, time.UTC)
	weeklyResetAt := now.Add(6 * 24 * time.Hour)
	monthlyResetAt := now.Add(20 * 24 * time.Hour)
	weeklyUsed := 80.0
	monthlyLimit := 100.0
	monthlyUsed := 70.0
	summary := &oauthUsageSummary{Provider: xaiauth.ChannelType, XAIBilling: &xaiBillingSummary{
		WeeklyPresent: true, WeeklyUsagePercent: &weeklyUsed, WeeklyResetAt: weeklyResetAt.Format(time.RFC3339),
		MonthlyPresent: true, MonthlyLimitCents: &monthlyLimit, IncludedUsedCents: &monthlyUsed,
		MonthlyResetAt: monthlyResetAt.Format(time.RFC3339),
	}}
	usage := reconcileOAuthQuotaCostUsage(nil, summary, now)

	weeklyUsed = 5
	summary.XAIBilling.WeeklyUsagePercent = &weeklyUsed
	resetSampledAt := now.Add(time.Hour)
	usage = reconcileOAuthQuotaCostUsage(usage, summary, resetSampledAt)
	weekly := oauthcost.Find(usage, oauthcost.Key("xai", "weekly"))
	monthly := oauthcost.Find(usage, oauthcost.Key("xai", "monthly"))
	if weekly == nil || weekly.CountFromAt != resetSampledAt.Unix() {
		t.Fatalf("xAI weekly fallback did not reset: %#v", weekly)
	}
	if monthly == nil || monthly.CountFromAt != 0 {
		t.Fatalf("xAI monthly was reset with weekly: %#v", monthly)
	}
}

func TestAnthropicPassiveUsageKeepsSiblingCostAcrossWeeklyRollback(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.August, 24, 2, 0, 0, 0, time.UTC)
	fiveHourResetAt := now.Add(4 * time.Hour).Unix()
	weeklyResetAt := now.Add(6 * 24 * time.Hour).Unix()
	window := func(utilization float64, resetAt int64, sampledAt time.Time) *anthropicauth.PassiveUsageWindow {
		return &anthropicauth.PassiveUsageWindow{
			Utilization: &utilization, ResetAt: &resetAt, SampledAt: sampledAt.Format(time.RFC3339Nano),
		}
	}
	credential := &anthropicauth.Credential{PassiveUsage: &anthropicauth.PassiveUsage{
		FiveHour: window(0.8, fiveHourResetAt, now),
		SevenDay: window(0.73, weeklyResetAt, now),
	}}
	usage := reconcileOAuthQuotaCostUsage(nil, anthropicPassiveUsageSummary(credential), now)

	weeklyRolledAt := now.Add(time.Hour)
	credential.PassiveUsage.SevenDay = window(0.05, weeklyRolledAt.Add(7*24*time.Hour).Unix(), weeklyRolledAt)
	usage = reconcileOAuthQuotaCostUsage(usage, anthropicPassiveUsageSummary(credential), weeklyRolledAt)
	fiveHour := oauthcost.Find(usage, oauthcost.Key("", "five_hour"))
	weekly := oauthcost.Find(usage, oauthcost.Key("", "seven_day"))
	if fiveHour == nil || fiveHour.CountFromAt != 0 ||
		fiveHour.SampledUpstreamUsedPercent == nil || *fiveHour.SampledUpstreamUsedPercent != 80 {
		t.Fatalf("unrolled Anthropic 5-hour window followed weekly reset: %#v", fiveHour)
	}
	if weekly == nil || weekly.CountFromAt != weeklyRolledAt.Unix() {
		t.Fatalf("Anthropic weekly rollback did not reset weekly: %#v", weekly)
	}

	credential.PassiveUsage.FiveHour = window(0.05, weeklyRolledAt.Add(5*time.Hour).Unix(), weeklyRolledAt.Add(time.Minute))
	usage = reconcileOAuthQuotaCostUsage(usage, anthropicPassiveUsageSummary(credential), weeklyRolledAt.Add(time.Minute))
	fiveHour = oauthcost.Find(usage, oauthcost.Key("", "five_hour"))
	weekly = oauthcost.Find(usage, oauthcost.Key("", "seven_day"))
	if fiveHour == nil || fiveHour.CountFromAt != weeklyRolledAt.Add(time.Minute).Unix() {
		t.Fatalf("fresh Anthropic 5-hour rollback was not isolated: %#v", fiveHour)
	}
	if weekly == nil || weekly.CountFromAt != weeklyRolledAt.Unix() {
		t.Fatalf("fresh Anthropic 5-hour sample reset weekly again: %#v", weekly)
	}
}

func TestRequestAnthropicUsageSamplesBeforeProfileLookupCompletes(t *testing.T) {
	t.Parallel()
	profileStarted := make(chan struct{})
	releaseProfile := make(chan struct{})
	client := &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
		body := `{"five_hour":{"utilization":25,"resets_at":"2030-01-02T00:00:00Z"}}`
		if strings.HasSuffix(request.URL.Path, "/api/oauth/profile") {
			close(profileStarted)
			<-releaseProfile
			body = `{}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    request,
		}, nil
	})}
	type result struct {
		summary *oauthUsageSummary
		err     error
	}
	completed := make(chan result, 1)
	go func() {
		summary, _, err := requestAnthropicUsage(context.Background(), client, &anthropicauth.Credential{
			AccessToken: "anthropic-sample-time",
		}, anthropicauth.DefaultUpstreamURL)
		completed <- result{summary: summary, err: err}
	}()
	<-profileStarted
	whileProfileBlocked := time.Now().UTC()
	close(releaseProfile)
	got := <-completed
	if got.err != nil || got.summary == nil || len(got.summary.Windows) != 1 {
		t.Fatalf("requestAnthropicUsage() = (%#v, %v)", got.summary, got.err)
	}
	sampledAt := got.summary.Windows[0].SampledAt
	if sampledAt.IsZero() || sampledAt.After(whileProfileBlocked) {
		t.Fatalf("usage sampled at %s after profile had already blocked at %s", sampledAt, whileProfileBlocked)
	}
}

/**
 * @brief 拒绝非法额度值；Anthropic 响应头中的有限超额比例由耗尽额度回归覆盖。
 * @param t 测试上下文
 */
func TestOAuthQuotaNormalizersRejectInvalidUsagePercent(t *testing.T) {
	t.Parallel()
	for _, value := range []float64{-1, 101, math.NaN(), math.Inf(1)} {
		t.Run(fmt.Sprintf("value_%v", value), func(t *testing.T) {
			if summary, err := normalizeAnthropicUsage(&anthropicUsagePayload{
				FiveHour: &anthropicUsageRawWindow{Utilization: &value, ResetsAt: "2030-01-02T00:00:00Z"},
			}); err == nil || summary != nil {
				t.Fatalf("Anthropic accepted invalid utilization %v: %#v, %v", value, summary, err)
			}

			remaining := value / 100
			if value < 0 {
				remaining = 1.01
			}
			if value > 100 {
				remaining = -0.01
			}
			if summary, err := normalizeAntigravityUsage(&antigravityUsagePayload{Groups: []antigravityUsageGroup{{
				Buckets: []antigravityUsageBucket{{
					BucketID: "gemini-weekly", Window: "weekly", ResetTime: "2030-01-02T00:00:00Z",
					RemainingFraction: &remaining,
				}},
			}}}); err == nil || summary != nil {
				t.Fatalf("Antigravity accepted invalid remaining fraction %v: %#v, %v", remaining, summary, err)
			}

			if window, ok := xaiUsageWindowFromConfig(&xaiUsageConfig{
				CreditUsagePercent: &value,
				CurrentPeriod: &xaiUsagePeriod{
					Type: "weekly", Start: "2029-12-26T00:00:00Z", End: "2030-01-02T00:00:00Z",
				},
			}, "weekly credits"); ok {
				t.Fatalf("xAI accepted invalid usage %v: %#v", value, window)
			}
		})
	}
	for _, value := range []string{"-0.01", "NaN", "+Inf", "-Inf", "invalid"} {
		headers := http.Header{}
		headers.Set(anthropicRateLimit5hUtilization, value)
		headers.Set(anthropicRateLimit5hReset, "1893542400")
		update, ok := sampleAnthropicPassiveUsage(headers, time.Now().UTC())
		if !ok || update.FiveHour == nil || update.FiveHour.Utilization != nil {
			t.Fatalf("Anthropic passive invalid utilization %q was not rejected: %#v, %t", value, update, ok)
		}
	}

	negative := -1.0
	cap := 100.0
	if window, ok := xaiUsageWindowFromConfig(&xaiUsageConfig{
		OnDemandUsed: &xaiUsageCent{Val: &negative}, OnDemandCap: &xaiUsageCent{Val: &cap},
		CurrentPeriod: &xaiUsagePeriod{
			Type: "monthly", Start: "2029-12-01T00:00:00Z", End: "2030-01-01T00:00:00Z",
		},
	}, "monthly billing"); ok {
		t.Fatalf("xAI accepted negative derived usage: %#v", window)
	}
}

func TestMergeAnthropicPassiveWindowUsesPerWindowSampleTime(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, time.August, 24, 2, 0, 0, 0, time.UTC)
	currentUtilization := 0.7
	updateUtilization := 0.2
	current := &anthropicauth.PassiveUsageWindow{
		Utilization: &currentUtilization, SampledAt: base.Format(time.RFC3339Nano),
	}
	update := &anthropicauth.PassiveUsageWindow{
		Utilization: &updateUtilization, SampledAt: base.Add(time.Minute).Format(time.RFC3339Nano),
	}
	merged, changed := mergeAnthropicPassiveWindow(current, update, base.Add(2*time.Minute).Format(time.RFC3339Nano))
	if !changed || merged == nil || merged.Utilization == nil || *merged.Utilization != updateUtilization ||
		merged.SampledAt != update.SampledAt {
		t.Fatalf("newer sibling update was rejected by account timestamp: %#v, %t", merged, changed)
	}
	if stale, changed := mergeAnthropicPassiveWindow(merged, current, base.Add(2*time.Minute).Format(time.RFC3339Nano)); changed || stale != merged {
		t.Fatalf("older window sample overwrote newer state: %#v, %t", stale, changed)
	}
}

func TestAnthropicResetOnlySampleDoesNotRefreshOldUtilization(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, time.August, 24, 2, 0, 0, 0, time.UTC)
	utilization := 0.7
	resetAt := base.Add(4 * time.Hour).Unix()
	current := &anthropicauth.PassiveUsageWindow{
		Utilization: &utilization, ResetAt: &resetAt, SampledAt: base.Format(time.RFC3339Nano),
	}
	merged, changed := mergeAnthropicPassiveWindow(current, &anthropicauth.PassiveUsageWindow{
		ResetAt: &resetAt, SampledAt: base.Add(time.Minute).Format(time.RFC3339Nano),
	}, base.Format(time.RFC3339Nano))
	if !changed || merged == nil || merged.Utilization == nil || *merged.Utilization != utilization ||
		merged.SampledAt != "" || !merged.UtilizationStale {
		t.Fatalf("reset-only sample refreshed old utilization: %#v, %t", merged, changed)
	}
	passive := &anthropicauth.PassiveUsage{
		FiveHour: merged, SampledAt: base.Add(2 * time.Minute).Format(time.RFC3339Nano),
	}
	// 下一次 sibling 更新会再次运行 legacy migration；显式 stale 标记必须存活。
	migrateAnthropicPassiveWindowSampleTimes(passive)
	if merged.SampledAt != "" || !merged.UtilizationStale {
		t.Fatalf("legacy migration revived reset-only utilization: %#v", merged)
	}
	summary := anthropicPassiveUsageSummary(&anthropicauth.Credential{PassiveUsage: passive})
	samples := oauthQuotaSamples(summary)
	if len(samples) != 1 || samples[0].UsedPercent != nil || samples[0].ResetAt.Unix() != resetAt {
		t.Fatalf("reset-only sample produced a usage signal: %#v", samples)
	}
}

func TestAnthropicLegacySampleTimeMigratesBeforePartialUpdate(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, time.August, 24, 2, 0, 0, 0, time.UTC)
	fiveHourUtilization := 0.4
	weeklyUtilization := 0.7
	usage := &anthropicauth.PassiveUsage{
		FiveHour:  &anthropicauth.PassiveUsageWindow{Utilization: &fiveHourUtilization},
		SevenDay:  &anthropicauth.PassiveUsageWindow{Utilization: &weeklyUtilization},
		SampledAt: base.Format(time.RFC3339Nano),
	}
	migrateAnthropicPassiveWindowSampleTimes(usage)
	if usage.FiveHour.SampledAt != usage.SampledAt || usage.SevenDay.SampledAt != usage.SampledAt {
		t.Fatalf("legacy window times were not migrated: %#v", usage)
	}

	newFiveHourUtilization := 0.5
	if _, changed := mergeAnthropicPassiveWindow(usage.FiveHour, &anthropicauth.PassiveUsageWindow{
		Utilization: &newFiveHourUtilization, SampledAt: base.Add(2 * time.Minute).Format(time.RFC3339Nano),
	}, usage.SampledAt); !changed {
		t.Fatal("new 5h sample was rejected")
	}
	delayedWeeklyUtilization := 0.2
	mergedWeekly, changed := mergeAnthropicPassiveWindow(usage.SevenDay, &anthropicauth.PassiveUsageWindow{
		Utilization: &delayedWeeklyUtilization, SampledAt: base.Add(time.Minute).Format(time.RFC3339Nano),
	}, base.Add(2*time.Minute).Format(time.RFC3339Nano))
	if !changed || mergedWeekly.Utilization == nil || *mergedWeekly.Utilization != delayedWeeklyUtilization {
		t.Fatalf("delayed sibling was compared against aggregate time: %#v, %t", mergedWeekly, changed)
	}
}

func TestPersistOAuthUsageRestartsQuotaEpochOnUpstreamPlanChange(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	weeklyResetAt := base.Add(6 * 24 * time.Hour).Unix()
	channel, _, err := createOrUpdateCodexChannel(ctx, store, &codexauth.Credential{
		Type: "codex", AccessToken: "at-plan-poll", RefreshToken: "rt-plan-poll",
		ChatGPTUserID: "user-plan-poll", Expired: base.Add(2 * time.Hour).Format(time.RFC3339), AccountID: "account-plan-poll", PlanType: "free",
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	manager := newCodexCredentialManager(nil, store, nil, nil)
	server := newTestServer(&Server{store: store, codexCredentials: manager})
	poll := func(at time.Time, upstreamPlan string) {
		t.Helper()
		if _, err := server.persistOAuthUsage(ctx, channel, &oauthUsageSummary{
			Provider: codexauth.ChannelType, PlanType: upstreamPlan, UpstreamPlanType: upstreamPlan,
			Windows: []oauthUsageWindow{{
				LimitName: "codex", Kind: "primary", UsedPercent: 5, LimitWindowSeconds: 604800, ResetAt: weeklyResetAt, SampledAt: at,
			}},
		}, at, at); err != nil {
			t.Fatal(err)
		}
	}
	addLog := func(at time.Time) {
		t.Helper()
		if err := store.AddLog(ctx, &model.LogEntry{
			Time: model.JSONTime{Time: at}, ChannelID: channel.ID, Model: "gpt-5.6-sol", StatusCode: http.StatusOK, Cost: 0.5,
		}); err != nil {
			t.Fatal(err)
		}
	}
	load := func() *codexauth.Credential {
		t.Helper()
		cfg, err := store.GetConfig(ctx, channel.ID)
		if err != nil {
			t.Fatal(err)
		}
		credential, err := codexauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			t.Fatal(err)
		}
		return credential
	}

	poll(base, "free")
	addLog(base.Add(time.Minute))
	poll(base.Add(2*time.Minute), "free")
	got := load()
	cost := quotaCostViewAt(t, store, channel.ID, time.Now()).FindWindow("codex|primary")
	if window := oauthcost.Find(got.QuotaCostUsage, "codex|primary"); got.QuotaCostUsage.EpochAt != 0 ||
		window == nil || cost == nil || cost.StandardCostMicroUSD != 500_000 {
		t.Fatalf("same upstream plan must keep counting: %#v", got.QuotaCostUsage)
	}

	// /wham/usage 报告的套餐变了：旧成本作废，从这次采样起重新计数；身份留空等 id_token 补记。
	changedAt := base.Add(10 * time.Minute)
	poll(changedAt, "pro")
	got = load()
	window := oauthcost.Find(got.QuotaCostUsage, "codex|primary")
	cost = quotaCostViewAt(t, store, channel.ID, time.Now()).FindWindow("codex|primary")
	if got.QuotaCostUsage.EpochAt != changedAt.Unix() || got.QuotaCostUsage.Identity != "" ||
		window == nil || oauthcost.CountFrom(window) != changedAt.Unix() || cost == nil || cost.StandardCostMicroUSD != 0 {
		t.Fatalf("upstream plan change did not start a new epoch: %#v", got.QuotaCostUsage)
	}
	if persisted, _, _ := persistedOAuthUsage(got.OAuthUsage, codexauth.ChannelType); persisted == nil || persisted.UpstreamPlanType != "pro" {
		t.Fatalf("persisted snapshot = %#v, want upstream_plan_type pro", persisted)
	}

	// 同一套餐继续采样：纪元不变，纪元后的日志正常累计。
	addLog(changedAt.Add(time.Minute))
	poll(changedAt.Add(2*time.Minute), "pro")
	got = load()
	cost = quotaCostViewAt(t, store, channel.ID, time.Now()).FindWindow("codex|primary")
	if window = oauthcost.Find(got.QuotaCostUsage, "codex|primary"); got.QuotaCostUsage.EpochAt != changedAt.Unix() ||
		window == nil || cost == nil || cost.StandardCostMicroUSD != 500_000 {
		t.Fatalf("second sample under the new plan must not restart the epoch: %#v", got.QuotaCostUsage)
	}
	// 同秒旧请求的响应晚于手动重置，不能把纪元倒退或重新计入旧日志。
	resetAt := changedAt.Add(3*time.Minute + 500*time.Millisecond)
	if err := store.ResetOAuthQuotaCostUsage(ctx, channel.ID, resetAt); err != nil {
		t.Fatal(err)
	}
	addLog(resetAt.Add(time.Second))
	if _, err := server.persistOAuthUsage(ctx, channel, &oauthUsageSummary{
		Provider: codexauth.ChannelType, UpstreamPlanType: "free",
		Windows: []oauthUsageWindow{{LimitName: "codex", Kind: "primary", UsedPercent: 5, LimitWindowSeconds: 604800, ResetAt: weeklyResetAt}},
	}, resetAt.Add(-time.Millisecond), resetAt.Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	got = load()
	cost = quotaCostViewAt(t, store, channel.ID, time.Now()).FindWindow("codex|primary")
	if !got.QuotaCostUsage.EpochTime().Equal(resetAt) || cost == nil || cost.StandardCostMicroUSD != 500_000 {
		t.Fatalf("stale poll overwrote manual reset: %#v", got.QuotaCostUsage)
	}
	persisted, _, _ := persistedOAuthUsage(got.OAuthUsage, codexauth.ChannelType)
	if persisted.UpstreamPlanType != "pro" {
		t.Fatalf("stale plan persisted: %#v", persisted)
	}

	// 外层操作早于纪元，但凭证刷新后真正发出的额度请求属于新纪元，应正常落盘。
	actualRequestAt := resetAt.Add(2 * time.Second)
	if _, err := server.persistOAuthUsage(ctx, channel, &oauthUsageSummary{
		Provider: codexauth.ChannelType, UpstreamPlanType: "pro",
		codexAccountID: "account-plan-poll", codexRequestedAt: actualRequestAt,
		Windows: []oauthUsageWindow{{LimitName: "codex", Kind: "primary", UsedPercent: 5, LimitWindowSeconds: 604800, ResetAt: weeklyResetAt}},
	}, resetAt.Add(-time.Millisecond), actualRequestAt.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	_, _, persistedRequestAt := persistedOAuthUsage(load().OAuthUsage, codexauth.ChannelType)
	if !persistedRequestAt.Equal(actualRequestAt) {
		t.Fatal("fresh request after credential refresh was discarded")
	}

	// 重新授权先收到旧声明，再收到新声明，均不得重置轮询后的累计。
	for _, plan := range []string{"free", "pro"} {
		_, _, err := createOrUpdateCodexChannel(ctx, store, &codexauth.Credential{
			Type: "codex", AccessToken: "at-plan-poll", RefreshToken: "rt-plan-poll",
			ChatGPTUserID: "user-plan-poll", AccountID: "account-plan-poll", PlanType: plan,
			Expired: time.Now().Add(time.Hour).Format(time.RFC3339),
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		got = load()
		cost = quotaCostViewAt(t, store, channel.ID, time.Now()).FindWindow("codex|primary")
		if !got.QuotaCostUsage.EpochTime().Equal(resetAt) || cost == nil || cost.StandardCostMicroUSD != 500_000 {
			t.Fatalf("claims %q reset costs after poll: %#v", plan, got.QuotaCostUsage)
		}
	}
	// 换到同套餐的另一个账号必须重新计数。
	updated, created, err := createOrUpdateCodexChannel(ctx, store, &codexauth.Credential{
		Type: "codex", AccessToken: "at-account-b", RefreshToken: "rt-account-b",
		ChatGPTUserID: "user-plan-poll", AccountID: "account-b", PlanType: "pro",
		Expired: time.Now().Add(time.Hour).Format(time.RFC3339),
	}, "")
	if err != nil || created || updated.ID != channel.ID {
		t.Fatalf("reauthorization: created=%v err=%v", created, err)
	}
	got = load()
	if got.QuotaCostUsage.AccountID != "account-b" || got.QuotaCostUsage.Identity != "account-b|pro" ||
		len(got.QuotaCostUsage.Windows) != 0 || !got.QuotaCostUsage.EpochTime().After(resetAt) {
		t.Fatalf("account change inherited old costs: %#v", got.QuotaCostUsage)
	}
	// 清空快照后也必须拒绝旧账号在途响应，不能靠快照的 requested_at 挡旧数据。
	before, err := got.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.persistOAuthUsage(ctx, channel, &oauthUsageSummary{
		Provider: codexauth.ChannelType, codexAccountID: "account-plan-poll", UpstreamPlanType: "pro",
		Windows: []oauthUsageWindow{{LimitName: "codex", Kind: "primary", UsedPercent: 5, LimitWindowSeconds: 604800, ResetAt: weeklyResetAt}},
	}, time.Now(), time.Now()); err == nil {
		t.Fatal("accepted old-account sample")
	}
	after, err := load().JSON()
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("rejected poll mutated credential")
	}
}

func TestCodexQuotaEpochRejectsSamplesAfterCASConflict(t *testing.T) {
	t.Parallel()
	for _, passive := range []bool{false, true} {
		name := "active"
		if passive {
			name = "passive"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			store := newCodexAuthTestStore(t)
			base := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
			requestAt, resetAt, sampledAt := base.Add(100*time.Millisecond), base.Add(500*time.Millisecond), base.Add(900*time.Millisecond)
			credential := &codexauth.Credential{
				Type: "codex", AccessToken: "at-epoch-cas", RefreshToken: "rt-epoch-cas",
				AccountID: "epoch-cas", PlanType: "pro", Expired: base.Add(time.Hour).Format(time.RFC3339),
			}
			channel, _, err := createOrUpdateCodexChannel(ctx, store, credential, "")
			if err != nil {
				t.Fatal(err)
			}
			winner := *credential
			winner.QuotaCostUsage = oauthcost.Reset(nil, resetAt)
			winnerJSON, err := winner.JSON()
			if err != nil {
				t.Fatal(err)
			}
			raceStore := &concurrentOAuthWinnerStore{Store: store, authType: model.AuthTypeCodexOAuth, winnerJSON: winnerJSON}
			if passive {
				manager := newCodexCredentialManager(nil, raceStore, nil, nil)
				oldEpoch := time.Time{}
				updated, err := manager.updatePassiveUsage(ctx, channel, codexPassiveUsageUpdate{
					AccountID: credential.AccountID, SourceEpoch: &oldEpoch, SampledAt: sampledAt.Format(time.RFC3339Nano),
					Windows: []codexauth.PassiveUsageWindow{{Scope: "codex", LimitName: "codex", Kind: "primary", UsedPercent: 5,
						LimitWindowSeconds: 604800, ResetAt: base.Add(24 * time.Hour).Unix(), SampledAt: sampledAt.Format(time.RFC3339Nano)}},
				})
				if err != nil || updated {
					t.Fatalf("old passive response updated=%v err=%v", updated, err)
				}
				// 被拒绝的旧样本不能占用去重水位；同时间的新纪元样本仍能入库。
				freshChannel, err := store.GetConfig(ctx, channel.ID)
				if err != nil {
					t.Fatal(err)
				}
				fresh, err := manager.updatePassiveUsage(ctx, freshChannel, codexPassiveUsageUpdate{
					AccountID: credential.AccountID, SourceEpoch: &resetAt, SampledAt: sampledAt.Format(time.RFC3339Nano),
					Windows: []codexauth.PassiveUsageWindow{{Scope: "codex", LimitName: "codex", Kind: "primary", UsedPercent: 5,
						LimitWindowSeconds: 604800, ResetAt: base.Add(24 * time.Hour).Unix(), SampledAt: sampledAt.Format(time.RFC3339Nano)}},
				})
				if err != nil || !fresh {
					t.Fatalf("fresh passive response updated=%v err=%v", fresh, err)
				}
			} else {
				server := newTestServer(&Server{store: raceStore})
				_, err := server.persistOAuthUsage(ctx, channel, &oauthUsageSummary{
					Provider: "codex", UpstreamPlanType: "free", codexAccountID: credential.AccountID,
					Windows: []oauthUsageWindow{{LimitName: "codex", Kind: "primary", UsedPercent: 5,
						LimitWindowSeconds: 604800, ResetAt: base.Add(24 * time.Hour).Unix(), SampledAt: sampledAt}},
				}, requestAt, sampledAt)
				if err == nil {
					t.Fatal("accepted stale active request after CAS retry")
				}
			}
			cfg, err := store.GetConfig(ctx, channel.ID)
			if err != nil {
				t.Fatal(err)
			}
			got, err := codexauth.ParseCredential([]byte(cfg.OAuthCredential))
			if err != nil {
				t.Fatal(err)
			}
			if !got.QuotaCostUsage.EpochTime().Equal(resetAt) || len(got.OAuthUsage) != 0 {
				t.Fatalf("stale observation overwrote epoch or snapshot: %#v", got.QuotaCostUsage)
			}
			if !passive && cfg.OAuthCredential != winnerJSON {
				t.Fatal("rejected active sample changed winner credential")
			}
		})
	}
}

func TestHandleCreateCodexPersonalAccessTokenEgressesThroughProxy(t *testing.T) {
	t.Parallel()
	const whoamiResponse = `{"email":"pat@example.com","chatgpt_user_id":"pat-user","chatgpt_account_id":"pat-account","chatgpt_plan_type":"plus","chatgpt_account_is_fedramp":false}`
	var proxyHits, directHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Host != "codex-whoami.invalid" {
			t.Errorf("proxy forwarded host %q", request.Host)
		}
		proxyHits.Add(1)
		_, _ = io.WriteString(w, whoamiResponse)
	}))
	defer proxy.Close()
	service := codexauth.NewService(&http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		directHits.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(whoamiResponse)), Request: request,
		}, nil
	})})
	service.WhoAmIURL = "http://codex-whoami.invalid/whoami"
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.codexService = service

	submit := func(body map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/codex/personal-access-token", body))
		server.HandleCreateCodexPersonalAccessToken(c)
		return w
	}
	channelOf := func(w *httptest.ResponseRecorder) *model.Config {
		t.Helper()
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		var response struct {
			ChannelID int64 `json:"channel_id"`
		}
		mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &response)
		channel, err := store.GetConfig(context.Background(), response.ChannelID)
		if err != nil {
			t.Fatalf("GetConfig() error = %v", err)
		}
		return channel
	}

	if w := submit(map[string]string{"access_token": "at-secret", "proxy_url": "ftp://proxy.invalid"}); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid proxy status=%d body=%s", w.Code, w.Body.String())
	}
	if proxyHits.Load() != 0 || directHits.Load() != 0 {
		t.Fatalf("invalid proxy reached upstream: proxy=%d direct=%d", proxyHits.Load(), directHits.Load())
	}
	created := channelOf(submit(map[string]string{"access_token": "at-secret", "proxy_url": " " + proxy.URL + " "}))
	if created.ProxyURL != proxy.URL || proxyHits.Load() != 1 || directHits.Load() != 0 {
		t.Fatalf("created proxy=%q proxy hits=%d direct hits=%d", created.ProxyURL, proxyHits.Load(), directHits.Load())
	}
	kept := channelOf(submit(map[string]string{"access_token": "at-secret"}))
	if kept.ID != created.ID || kept.ProxyURL != proxy.URL || directHits.Load() != 1 {
		t.Fatalf("reimport channel=%d proxy=%q direct hits=%d", kept.ID, kept.ProxyURL, directHits.Load())
	}
}

/**
 * @brief 验证已拒绝 grant 不再刷新，访问令牌仅在真实拒绝或到期后禁用
 * @param t 测试上下文
 */
func TestCodexTerminalRefreshRetainsAccessUntilRejectedOrExpired(t *testing.T) {
	t.Parallel()
	for _, forced := range []bool{false, true} {
		t.Run(fmt.Sprintf("unauthorized=%v", forced), func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			start := time.Now().UTC().Truncate(time.Second)
			credential := &codexauth.Credential{
				Type: codexauth.ChannelType, AccessToken: "at-terminal", RefreshToken: "rt-terminal",
				Expired: start.Add(time.Hour).Format(time.RFC3339), AccountID: "account-terminal", PlanType: "plus",
			}
			channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
			if err != nil {
				t.Fatal(err)
			}
			var refreshes atomic.Int32
			tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				refreshes.Add(1)
				http.Error(w, `{"error":{"code":"refresh_token_reused"}}`, http.StatusBadRequest)
			}))
			defer tokens.Close()
			service := codexauth.NewService(tokens.Client())
			service.TokenURL = tokens.URL
			manager := newCodexCredentialManager(service, store, nil, func(int64) { server.InvalidateChannelListCache() })
			server.codexCredentials = manager
			manager.clientFor = func(*model.Config) *http.Client { return tokens.Client() }
			now := start
			manager.now = func() time.Time { return now }
			got, err := manager.credential(context.Background(), channel, false)
			if err != nil || got == nil || got.AccessToken != credential.AccessToken || !codexRecoveryRequired(t, manager, channel) {
				t.Fatalf("first permanent failure: credential=%v err=%v", got, err)
			}
			for _, elapsed := range []time.Duration{time.Minute, 10 * time.Minute, 30 * time.Minute} {
				now = start.Add(elapsed)
				got, err = manager.credential(context.Background(), channel, false)
				if err != nil || got == nil || got.AccessToken != credential.AccessToken || refreshes.Load() != 1 {
					t.Fatalf("retained token after %v: credential=%v err=%v refreshes=%d", elapsed, got, err, refreshes.Load())
				}
			}
			detail, err := server.buildChannelDetail(context.Background(), channel.Clone(), nil)
			if err != nil || !detail.CodexRequiresReauthorization {
				t.Fatalf("admin recovery state=%v err=%v", detail.CodexRequiresReauthorization, err)
			}
			payload, err := json.Marshal(detail)
			if err != nil || bytes.Contains(payload, []byte("rt-terminal")) || bytes.Contains(payload, []byte("refresh_token_reused")) {
				t.Fatalf("unsafe admin renewal projection: %s err=%v", payload, err)
			}
			if forced {
				_, err = manager.credentialAfterUnauthorized(context.Background(), channel, credential.AccessToken)
			} else {
				now = start.Add(2 * time.Hour)
				got, err = manager.credential(context.Background(), channel, false)
				if got != nil {
					t.Fatalf("expired credential returned: %v", got)
				}
			}
			if err == nil || !server.disableTerminalOAuthCredential(context.Background(), channel, "Codex", err) || refreshes.Load() != 1 {
				t.Fatalf("terminal rejection: err=%v refreshes=%d", err, refreshes.Load())
			}
			persisted, err := store.GetConfig(context.Background(), channel.ID)
			if err != nil || persisted.Enabled {
				t.Fatalf("terminal credential was not disabled: %v %v", persisted, err)
			}
			if !codexRecoveryRequired(t, manager, persisted) {
				t.Fatal("disabled channel lost its reauthorization warning")
			}
		})
	}
}

/**
 * @brief 验证重新授权的 grant 解除旧终态并采用新凭据
 * @param t 测试上下文
 */
func TestCodexTerminalRefreshAdoptsReauthorizedGrant(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	start := time.Now().UTC()
	credential := &codexauth.Credential{Type: "codex", AccessToken: "at-unchanged", RefreshToken: "rt-rejected",
		Expired: start.Add(time.Hour).Format(time.RFC3339), AccountID: "account-reauth", ChatGPTUserID: "user-reauth", PlanType: "plus"}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatal(err)
	}
	var refreshes atomic.Int32
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshes.Add(1)
		if err := parseTokenRequestForm(r); err != nil {
			t.Error(err)
		}
		if r.Form.Get("refresh_token") == "rt-rejected" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"access_token":"at-renewed","refresh_token":"rt-renewed","expires_in":604800}`)
	}))
	defer tokens.Close()
	service := codexauth.NewService(tokens.Client())
	service.TokenURL = tokens.URL
	manager := newCodexCredentialManager(service, store, nil, nil)
	if _, err := manager.credential(context.Background(), channel, false); err != nil || !codexRecoveryRequired(t, manager, channel) {
		t.Fatalf("expected renewal warning while access remains valid: %v", err)
	}
	fresh := *credential
	fresh.RefreshToken = "rt-reauthorized"
	updated, _, err := createOrUpdateCodexChannel(context.Background(), store, &fresh, "")
	if err != nil {
		t.Fatal(err)
	}
	// Even before the reauthorization callback invalidates caches, an unchanged
	// access token with a new grant must escape the old terminal state.
	if updated.ID != channel.ID || codexRecoveryRequired(t, manager, updated) {
		t.Fatal("reauthorization duplicated the channel or old rejection marked new grant")
	}
	got, err := manager.credential(context.Background(), channel, false)
	if err != nil || got == nil || got.AccessToken != "at-renewed" || refreshes.Load() != 2 {
		t.Fatalf("reauthorized grant: credential=%v err=%v refreshes=%d", got, err, refreshes.Load())
	}
	manager.invalidate(channel.ID)
	if codexRecoveryRequired(t, manager, updated) {
		t.Fatal("reauthorization left a stale recovery warning")
	}
}

// Observe the public context cancellation boundary after a caller joins the
// refresh flight, without scheduling sleeps or reaching into singleflight.
type codexRefreshWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *codexRefreshWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

type codexRefreshReadBarrierStore struct {
	storage.Store
	entered chan struct{}
	release chan struct{}
}

func (s *codexRefreshReadBarrierStore) GetConfig(ctx context.Context, id int64) (*model.Config, error) {
	close(s.entered)
	<-s.release
	return s.Store.GetConfig(ctx, id)
}

func TestCodexTerminalRefreshConcurrentUnauthorizedRetainsError(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	credential := &codexauth.Credential{Type: "codex", AccessToken: "at-shared", RefreshToken: "rt-shared",
		Expired: time.Now().Add(time.Hour).UTC().Format(time.RFC3339), AccountID: "account-shared"}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatal(err)
	}
	var refreshes atomic.Int32
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		refreshes.Add(1)
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
	}))
	defer tokens.Close()
	service := codexauth.NewService(tokens.Client())
	service.TokenURL = tokens.URL
	manager := newCodexCredentialManager(service, store, nil, nil)
	if _, err := manager.credential(context.Background(), channel, false); err != nil {
		t.Fatal(err)
	}
	barrier := &codexRefreshReadBarrierStore{Store: store, entered: make(chan struct{}), release: make(chan struct{})}
	manager.store = barrier
	earlyResult := make(chan error, 1)
	go func() {
		got, err := manager.credential(context.Background(), channel, false)
		if got == nil || got.AccessToken != credential.AccessToken {
			err = fmt.Errorf("early request lost usable access token: %v", got)
		}
		earlyResult <- err
	}()
	<-barrier.entered
	waiting := &codexRefreshWaitContext{Context: context.Background(), waiting: make(chan struct{})}
	forcedResult := make(chan error, 1)
	go func() {
		_, err := manager.credentialAfterUnauthorized(waiting, channel, credential.AccessToken)
		forcedResult <- err
	}()
	<-waiting.waiting
	close(barrier.release)
	if err := <-earlyResult; err != nil {
		t.Fatalf("early refresh: %v", err)
	}
	if err := <-forcedResult; err == nil || !oauthRefreshTokenRejected(err) {
		t.Fatalf("real 401 lost its terminal failure: %v", err)
	}
	if refreshes.Load() != 1 {
		t.Fatalf("terminal grant retried %d times", refreshes.Load())
	}
}

/**
 * @brief 验证迟到的永久刷新失败不会污染并发重新授权结果
 * @param t 测试上下文
 */
func TestCodexTerminalRefreshFailureDoesNotPoisonConcurrentReauthorization(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	credential := &codexauth.Credential{Type: "codex", AccessToken: "at-before", RefreshToken: "rt-before",
		Expired: time.Now().Add(time.Hour).UTC().Format(time.RFC3339), AccountID: "account-concurrent-reauth", ChatGPTUserID: "user-concurrent-reauth"}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var refreshes atomic.Int32
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		refreshes.Add(1)
		close(entered)
		<-release
		http.Error(w, `{"error":"refresh_token_reused"}`, http.StatusBadRequest)
	}))
	defer tokens.Close()
	service := codexauth.NewService(tokens.Client())
	service.TokenURL = tokens.URL
	manager := newCodexCredentialManager(service, store, nil, nil)
	result := make(chan error, 1)
	go func() {
		got, err := manager.credentialAfterUnauthorized(context.Background(), channel, credential.AccessToken)
		if got == nil || got.AccessToken != "at-after" {
			err = fmt.Errorf("did not adopt concurrent reauthorization: %v", got)
		}
		result <- err
	}()
	<-entered
	fresh := *credential
	fresh.AccessToken, fresh.RefreshToken = "at-after", "rt-after"
	updated, _, err := createOrUpdateCodexChannel(context.Background(), store, &fresh, "")
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	manager.invalidate(channel.ID)
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if updated.ID != channel.ID || codexRecoveryRequired(t, manager, updated) || refreshes.Load() != 1 {
		t.Fatalf("old failure polluted reauthorization: channel=%d warning=%v refreshes=%d", updated.ID, codexRecoveryRequired(t, manager, updated), refreshes.Load())
	}
}

/**
 * @brief 读取渠道恢复提示并保留查询失败的测试证据
 * @param t 测试上下文
 * @param manager 当前凭据管理器
 * @param cfg 当前渠道快照
 * @return 是否需要恢复凭据
 */
func codexRecoveryRequired(t *testing.T, manager *codexCredentialManager, cfg *model.Config) bool {
	t.Helper()
	required, err := manager.requiresReauthorization(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return required
}

/**
 * @brief 通过管理接口执行一次显式 Codex 刷新
 * @param t 测试上下文
 * @param server 当前服务器实例
 * @param channelID 待刷新的渠道 ID
 * @return 管理接口的完整 HTTP 响应
 */
func requestCodexRefresh(t *testing.T, server *Server, channelID int64) *httptest.ResponseRecorder {
	t.Helper()
	path := fmt.Sprintf("/admin/channels/%d/codex-credential/refresh", channelID)
	c, w := newTestContext(t, newRequest(http.MethodPost, path, nil))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channelID, 10)}}
	server.HandleRefreshCodexCredential(c)
	return w
}

/**
 * @brief 验证 SQL 重开与渠道删除重导入不能绕过 pending 或丢失响应的 grant
 * @param t 测试上下文
 */
func TestCodexRefreshUnknownSurvivesRestartAndReimport(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"pending", "response_lost"} {
		t.Run(failure, func(t *testing.T) {
			ctx := context.Background()
			database := filepath.Join(t.TempDir(), "credentials.db")
			store, err := storage.CreateSQLiteStore(database)
			if err != nil {
				t.Fatal(err)
			}
			credential := &codexauth.Credential{
				Type: "codex", AccessToken: "old-access", RefreshToken: "unresolved-grant",
				AccountID: "original-account", Expired: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			}
			channel, _, err := createOrUpdateCodexChannel(ctx, store, credential, "")
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return nil, io.ErrUnexpectedEOF
			})}
			service := codexauth.NewService(client)
			if failure == "pending" {
				if claimed, err := store.RefreshClaim(ctx, codexauth.RefreshGrantKey(service.ClientID, credential.RefreshToken), "test-owner"); err != nil || !claimed {
					t.Fatalf("claim=%v err=%v", claimed, err)
				}
			} else if _, err := service.Refresh(ctx, credential.RefreshToken, store); !codexauth.IsRefreshOutcomeUnknown(err) {
				t.Fatalf("lost response=%v", err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := storage.CreateSQLiteStore(database)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reopened.Close() }()
			server, _, cleanup := setupAdminTestServer(t)
			defer cleanup()
			server.store = reopened
			server.codexCredentials = newCodexCredentialManager(service, reopened, nil, nil)
			c, response := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
			server.HandleChannels(c)
			if response.Code != http.StatusOK {
				t.Fatalf("list status=%d body=%s", response.Code, response.Body.String())
			}
			listed := mustParseAPIResponse[[]ChannelWithCooldown](t, response.Body.Bytes())
			if len(listed.Data) != 1 || !listed.Data[0].CodexRequiresReauthorization {
				t.Fatalf("restart recovery projection=%+v", listed.Data)
			}
			if response := requestCodexRefresh(t, server, channel.ID); response.Code != http.StatusBadGateway {
				t.Fatalf("unknown refresh status=%d body=%s", response.Code, response.Body.String())
			}
			persisted, err := reopened.GetConfig(ctx, channel.ID)
			if err != nil || !persisted.Enabled {
				t.Fatalf("unknown outcome disabled channel: %v %v", persisted, err)
			}
			if err := reopened.DeleteConfig(ctx, channel.ID); err != nil {
				t.Fatal(err)
			}
			credential.AccountID = "reimported-account"
			credential.Expired = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
			if _, err := completeImportedCodexCredential(ctx, service, credential, reopened); err == nil || !strings.Contains(err.Error(), "refresh outcome unknown") {
				t.Fatalf("reimport escaped journal: %v", err)
			}
			wantCalls := int32(1)
			if failure == "pending" {
				wantCalls = 0
			}
			if calls.Load() != wantCalls {
				t.Fatalf("grant replayed: calls=%d want=%d", calls.Load(), wantCalls)
			}
		})
	}
}

/**
 * @brief 在成功交换后注入渠道凭据落库失败，保留已持久化回执
 */
type codexRefreshPersistenceFailureStore struct {
	storage.Store ///< 实际权威存储
}

/**
 * @brief 模拟刷新后渠道凭据写入不可用
 * @param ctx 写入上下文
 * @param channelID 渠道 ID
 * @param expectedAuthType 期望的提供商
 * @param expectedCredential 期望的旧凭据
 * @param nextCredential 新凭据
 * @return 始终返回 false
 * @return 始终返回存储故障
 */
func (*codexRefreshPersistenceFailureStore) CompareAndSwapOAuthCredential(ctx context.Context, channelID int64, expectedAuthType, expectedCredential, nextCredential string) (bool, error) {
	return false, errors.New("credential storage unavailable")
}

/**
 * @brief 验证跨管理器 pending 调用者可在 owner 保存回执后恢复，且渠道写失败不重放 grant
 * @param t 测试上下文
 */
func TestCodexRefreshPendingCallerRecoversPersistedReceipt(t *testing.T) {
	t.Parallel()
	store := newCodexAuthTestStore(t)
	credential := &codexauth.Credential{
		Type: "codex", AccessToken: "old-access", RefreshToken: "old-grant", AccountID: "shared-account",
		Expired: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}
	channel, _, err := createOrUpdateCodexChannel(context.Background(), store, credential, "")
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var calls atomic.Int32
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		close(entered)
		<-release
		_, _ = io.WriteString(w, `{"access_token":"new-access","refresh_token":"new-grant","expires_in":604800}`)
	}))
	defer tokens.Close()
	defer once.Do(func() { close(release) })
	service := codexauth.NewService(tokens.Client())
	service.TokenURL = tokens.URL
	failing := &codexRefreshPersistenceFailureStore{Store: store}
	owner := newTestServer(&Server{store: failing, codexCredentials: newCodexCredentialManager(service, failing, nil, nil)})
	loser := newTestServer(&Server{store: store, codexCredentials: newCodexCredentialManager(service, store, nil, nil)})
	finished := make(chan *httptest.ResponseRecorder, 1)
	go func() { finished <- requestCodexRefresh(t, owner, channel.ID) }()
	<-entered
	if response := requestCodexRefresh(t, loser, channel.ID); response.Code != http.StatusBadGateway {
		t.Fatalf("pending caller status=%d body=%s", response.Code, response.Body.String())
	}
	once.Do(func() { close(release) })
	if response := <-finished; response.Code != http.StatusBadGateway {
		t.Fatalf("owner persistence status=%d body=%s", response.Code, response.Body.String())
	}
	response := requestCodexRefresh(t, loser, channel.ID)
	if response.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("receipt recovery status=%d calls=%d body=%s", response.Code, calls.Load(), response.Body.String())
	}
	result := mustParseAPIResponse[struct {
		Credential codexauth.Credential `json:"oauth_credential"`
	}](t, response.Body.Bytes())
	if result.Data.Credential.AccessToken != "new-access" || result.Data.Credential.RefreshToken != "new-grant" {
		t.Fatalf("recovered credential=%+v", result.Data.Credential)
	}
}

/**
 * @brief 管理端刷新新额度格式后展示 Fable，并在后续普通响应头采样中保留其窗口。
 * @param t 测试上下文
 */
func TestHandleOAuthUsageAnthropicLimitsRetainsFableAfterPassiveSample(t *testing.T) {
	t.Parallel()
	reset := time.Now().UTC().Add(7 * 24 * time.Hour).Truncate(time.Second)
	resetText := reset.Format(time.RFC3339)
	limits := fmt.Sprintf(`"limits":[
		{"kind":"session","percent":1,"resets_at":%q},
		{"kind":"weekly_all","percent":56,"resets_at":%q},
		{"kind":"weekly_scoped","percent":0,"resets_at":%q,"scope":{"model":{"id":null,"display_name":"Fable"}},"is_active":false},
		{"kind":"weekly_scoped","percent":20,"scope":null},
		{"kind":"weekly_scoped","percent":20,"scope":{"model":{"display_name":"Other"}}}
	]`, resetText, resetText, resetText)
	legacy := fmt.Sprintf(`"five_hour":{"utilization":1,"resets_at":%q},"seven_day":{"utilization":56,"resets_at":%q},"seven_day_overage_included":{"utilization":0,"resets_at":%q}`, resetText, resetText, resetText)
	for _, test := range []struct {
		name            string
		body            string
		oldPassiveFable bool
	}{
		{name: "limits only", body: `{` + limits + `}`},
		{name: "limits override legacy without duplicates", body: fmt.Sprintf(`{"five_hour":{"utilization":90},"seven_day":{"utilization":90},"seven_day_overage_included":{"utilization":90},%s}`, limits), oldPassiveFable: true},
		{name: "invalid modern percentages preserve valid legacy", body: `{` + legacy + `,"limits":[{"kind":"session","percent":null},{"kind":"weekly_all","percent":-1},{"kind":"weekly_scoped","percent":101,"scope":{"model":{"display_name":"Fable"}}}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			credential := &anthropicauth.Credential{
				Type: anthropicauth.ChannelType, AccessToken: "limits-access", RefreshToken: "limits-refresh",
				Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), AccountUUID: "limits-account", PlanType: "Pro",
			}
			payload, err := credential.JSON()
			if err != nil {
				t.Fatal(err)
			}
			channel, err := store.CreateConfig(context.Background(), newAnthropicOAuthChannel("Anthropic-limits", payload))
			if err != nil {
				t.Fatal(err)
			}
			server.client = &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
				body := `{}`
				if request.URL.Path == "/api/oauth/usage" {
					body = test.body
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
			})}
			server.anthropicCredentials = newAnthropicCredentialManager(
				anthropicauth.NewService(server.client), store,
				func(cfg *model.Config) *http.Client { return server.getClientForChannel(cfg) }, nil,
			)
			if test.oldPassiveFable {
				older := &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header)}
				older.Header.Set(anthropicRateLimit7dOIUsage, "0.75")
				older.Header.Set(anthropicRateLimit7dOIReset, strconv.FormatInt(reset.Unix(), 10))
				server.persistDetectionAnthropicPassiveUsage(context.Background(), channel, older)
			}
			path := fmt.Sprintf("/admin/channels/%d/oauth-usage", channel.ID)
			c, w := newTestContext(t, newRequest(http.MethodPost, path, nil))
			c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", channel.ID)}}
			server.HandleOAuthUsage(c)
			if w.Code != http.StatusOK {
				t.Fatalf("refresh status=%d body=%s", w.Code, w.Body.String())
			}
			usage := mustParseAPIResponse[oauthUsageSummary](t, w.Body.Bytes()).Data
			if len(usage.Windows) != 3 {
				t.Fatalf("expected three distinct windows, got %#v", usage.Windows)
			}
			want := map[string]float64{"|five_hour": 1, "|seven_day": 56, "claude fable|seven_day_fable": 0}
			for _, window := range usage.Windows {
				key := oauthcost.Key(window.LimitName, window.Kind)
				used, ok := want[key]
				if !ok || window.UsedPercent != used || window.RemainingPercent != 100-used || window.ResetAt != reset.Unix() {
					t.Fatalf("unexpected window %s: %#v", key, window)
				}
			}
			persisted, err := store.GetConfig(context.Background(), channel.ID)
			if err != nil {
				t.Fatal(err)
			}
			stored, err := anthropicauth.ParseCredential([]byte(persisted.OAuthCredential))
			if err != nil {
				t.Fatal(err)
			}
			fable := oauthcost.Find(stored.QuotaCostUsage, "claude fable|seven_day_fable")
			if fable == nil || fable.Family != oauthcost.FamilyFable || fable.ResetAt != reset.Unix() {
				t.Fatalf("Fable ledger identity missing: %#v", fable)
			}

			passive := &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header)}
			passive.Header.Set(anthropicRateLimit5hUtilization, "0.12")
			passive.Header.Set(anthropicRateLimit5hReset, strconv.FormatInt(reset.Unix(), 10))
			passive.Header.Set(anthropicRateLimit7dUtilization, "0.57")
			passive.Header.Set(anthropicRateLimit7dReset, strconv.FormatInt(reset.Unix(), 10))
			server.persistDetectionAnthropicPassiveUsage(context.Background(), channel, passive)
			listContext, listResponse := newTestContext(t, newRequest(http.MethodGet, "/admin/channels", nil))
			server.HandleChannels(listContext)
			list := mustParseAPIResponse[[]ChannelWithCooldown](t, listResponse.Body.Bytes())
			if len(list.Data) != 1 || list.Data[0].OAuthUsage == nil || len(list.Data[0].OAuthUsage.Windows) != 3 {
				t.Fatalf("passive sample removed Fable: %#v", list.Data)
			}
			want["|five_hour"], want["|seven_day"] = 12, 57
			for _, window := range list.Data[0].OAuthUsage.Windows {
				if math.Abs(window.UsedPercent-want[oauthcost.Key(window.LimitName, window.Kind)]) > 1e-9 {
					t.Fatalf("incorrect merged window: %#v", window)
				}
			}
		})
	}
}

/**
 * @brief 在模型状态快照提交前注入一次并发编辑的测试存储
 */
type modelStateEditStore struct {
	storage.Store
	edit func(context.Context) error ///< 首次提交前执行一次的并发编辑；执行后清空
}

/**
 * @brief 先执行一次注入的并发编辑，再委托底层存储按快照条件提交模型状态
 * @param ctx 请求上下文
 * @param expected 调用方读取时的渠道快照
 * @param entries 待写入的模型条目
 * @param scheduledCheckModel 定时检测模型
 * @param maxConcurrency 最大并发数；nil 表示不修改
 * @return 快照仍匹配并写入时为 true
 * @return 注入编辑或底层存储失败时的错误
 */
func (s *modelStateEditStore) UpdateModelStateIfSnapshotMatches(
	ctx context.Context, expected *model.Config,
	entries []model.ModelEntry, scheduledCheckModel string, maxConcurrency *int,
) (bool, error) {
	if s.edit != nil {
		edit := s.edit
		s.edit = nil
		if err := edit(ctx); err != nil {
			return false, err
		}
	}
	return s.Store.UpdateModelStateIfSnapshotMatches(ctx, expected, entries, scheduledCheckModel, maxConcurrency)
}
