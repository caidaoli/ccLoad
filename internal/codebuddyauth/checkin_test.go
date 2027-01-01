package codebuddyauth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

/**
 * @brief Cover direct domestic claims, including the overloaded legacy code and ambiguous confirmations.
 * @param t Test context.
 */
func TestDomesticDailyCheckinOutcomes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, want string
		http, code       int
		reward           *float64
		streak           *int
	}{
		{name: "credited", http: 200, body: `{"code":0,"data":{"rewardPoints":"12.5","continuous_checkin_days":4}}`, want: "success", reward: new(12.5), streak: new(4)},
		{name: "no amount reported", http: 200, body: `{"code":0,"data":{}}`, want: "success"},
		{name: "duplicate code", http: 409, body: `{"code":1001,"data":{"streak":8}}`, want: "already_checked", streak: new(8)},
		{name: "duplicate legacy wording", http: 400, body: `{"code":10001,"msg":"今天已签到，请明天再来"}`, want: "already_checked"},
		{name: "duplicate wording on HTTP success", http: 200, body: `{"code":"10001","message":"今日已签到"}`, want: "already_checked"},
		{name: "negated legacy wording", http: 400, body: `{"code":10001,"msg":"可能已签到，请核对"}`, want: "failed", code: 10001},
		{name: "legacy code without known reason", http: 400, body: `{"code":10001,"msg":"private-access and private-refresh"}`, want: "failed", code: 10001},
		{name: "closed legacy campaign", http: 400, body: `{"code":10001,"msg":"签到活动未开启或已过期"}`, want: "inactive"},
		{name: "closed campaign code", http: 200, body: `{"code":1003}`, want: "inactive"},
		{name: "enterprise legacy wording", http: 400, body: `{"code":10001,"msg":"企业账号不支持该操作"}`, want: "ineligible"},
		{name: "enterprise code", http: 403, body: `{"code":1002}`, want: "ineligible"},
		{name: "credentials rejected", http: 200, body: `{"code":0,"data":{"code":"12153","msg":"private-access"}}`, want: "failed", code: 12153},
		{name: "misleading server error", http: 503, body: `{"code":1001,"msg":"今日已签到"}`, want: "unknown", code: 1001},
		{name: "missing confirmation data", http: 200, body: `{"code":0,"data":null}`, want: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			service := NewService(&http.Client{Transport: codeBuddyRoundTripper(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Host != "www.codebuddy.cn" || r.URL.Path != "/v2/billing/meter/daily-checkin" || r.Method != http.MethodPost {
					t.Fatalf("domestic check-in did not claim directly: %s %s", r.Method, r.URL)
				}
				return checkinTestResponse(tc.http, tc.body), nil
			})})
			result, err := service.DailyCheckin(context.Background(), &Credential{AccessToken: "private-access", RefreshToken: "private-refresh", BaseURL: BaseURL})
			if calls != 1 || result.Status != tc.want || !sameCheckinValue(result.Reward, tc.reward) || !sameCheckinValue(result.Streak, tc.streak) {
				t.Fatalf("result=%+v err=%v calls=%d, want %s", result, err, calls, tc.want)
			}
			if tc.want == "failed" || tc.want == "unknown" {
				var upstream *APIError
				if !errors.As(err, &upstream) || upstream.Code != tc.code {
					t.Fatalf("err=%v, want APIError code %d", err, tc.code)
				}
				if tc.code == 12153 && upstream.StatusCode() != http.StatusUnauthorized {
					t.Fatalf("HTTP %d, want credential rejection", upstream.StatusCode())
				}
				if strings.Contains(err.Error(), "private-") || strings.Contains(result.Message, "private-") || result.Message == "" {
					t.Fatal("check-in result did not provide a safe reason")
				}
			} else if err != nil {
				t.Fatalf("check-in outcome %s: %v", tc.want, err)
			}
		})
	}
}

/**
 * @brief Verify domestic status aliases and that the read-only query does not claim or predict a reward.
 * @param t Test context.
 */
func TestDomesticCheckinStatusDoesNotClaim(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		body string
		want string
	}{
		{`{"code":0,"data":{"activity_online_status":1,"isCheckedIn":"0","daily_points":30}}`, "available"},
		{`{"code":0,"data":{"online":true,"checked_in":true}}`, "already_checked"},
		{`{"code":0,"data":{"activityOnlineStatus":"0"}}`, "inactive"},
		{`{"code":0,"data":{"online":true}}`, "unknown"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			service := NewService(&http.Client{Transport: codeBuddyRoundTripper(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/v2/billing/meter/checkin-activity-status" || r.Method != http.MethodPost {
					t.Fatalf("expected status request, got %s %s", r.Method, r.URL)
				}
				return checkinTestResponse(http.StatusOK, tc.body), nil
			})})
			result, err := service.CheckinStatus(context.Background(), &Credential{AccessToken: "access"})
			if err != nil || result.Status != tc.want || result.Reward != nil {
				t.Fatalf("result=%+v err=%v, want %s without a credited reward", result, err, tc.want)
			}
		})
	}
}

/**
 * @brief Verify the international headers, legacy HTTP 404 fallback, and claim preparation order.
 * @param t Test context.
 */
func TestInternationalCheckinLegacyStatusAndClaim(t *testing.T) {
	t.Parallel()
	for _, base := range []string{InternationalBaseURL, WorkBuddyBaseURL} {
		t.Run(base, func(t *testing.T) {
			var calls int
			var lastID string
			var prepared bool
			service := NewService(&http.Client{Transport: codeBuddyRoundTripper(func(r *http.Request) (*http.Response, error) {
				calls++
				raw, err := io.ReadAll(r.Body)
				if err != nil || string(raw) != "{}" || r.URL.Scheme != "https" || r.URL.Host != "www.workbuddy.ai" || r.Method != http.MethodPost {
					t.Fatalf("invalid international check-in request: %s %s body=%s, %v", r.Method, r.URL, raw, err)
				}
				for name, want := range map[string]string{
					"Authorization": "Bearer " + "access", "Content-Type": "application/json", "Accept": "application/json, text/plain, */*",
					"X-Requested-With": "XMLHttpRequest", "X-Product": "SaaS", "X-User-Id": "uid", "X-Domain": "www.workbuddy.ai",
					"Origin": "", "Referer": "", "X-Refresh-Token": "", "X-CodeBuddy-Request": "", "X-IDE-Type": "",
					"User-Agent": "workbuddy-ai/5.12.5 WorkBuddy/5.12.5 CLI/2.181.0",
				} {
					if got := r.Header.Get(name); got != want {
						t.Errorf("%s=%q, want %q", name, got, want)
					}
				}
				requestID := r.Header.Get("X-Request-ID")
				if parsed, err := uuid.Parse(requestID); err != nil || parsed.Version() != 7 || lastID == requestID {
					t.Errorf("invalid or reused request ID: %q", requestID)
				}
				lastID = requestID
				switch calls {
				case 1:
					if r.URL.Path == "/v2/billing/meter/checkin-activity-status" && !prepared {
						return checkinTestResponse(http.StatusNotFound, `<html>missing</html>`), nil
					}
				case 2:
					if r.URL.Path == "/billing/meter/checkin-activity-status" && !prepared {
						return checkinTestResponse(http.StatusOK, `{"code":0,"data":{"active":true,"todayCheckedIn":false,"daily_credit":999}}`), nil
					}
				case 3:
					if r.URL.Path == "/v2/billing/meter/daily-checkin" && prepared {
						return checkinTestResponse(http.StatusOK, `{"code":0,"data":{"credit":0,"daily_credit":25,"bonusCredit":"50.5","cumulative_days":7}}`), nil
					}
				}
				t.Fatalf("request %d went to %s (claim prepared=%v)", calls, r.URL, prepared)
				return nil, nil
			})})
			service.BeforeInternationalClaim = func(context.Context) error {
				if calls != 2 || prepared {
					t.Fatalf("claim preparation ran at the wrong time: calls=%d prepared=%v", calls, prepared)
				}
				prepared = true
				return nil
			}
			result, err := service.DailyCheckin(context.Background(), &Credential{AccessToken: "access", RefreshToken: "never-sent", UID: "uid", Domain: "www.workbuddy.ai", BaseURL: base})
			if err != nil || calls != 3 || result.Status != "success" || !sameCheckinValue(result.Reward, new(75.5)) || !sameCheckinValue(result.Streak, new(7)) {
				t.Fatalf("result=%+v err=%v calls=%d, want a successful 75.5 point claim with streak 7", result, err, calls)
			}
		})
	}
}

/**
 * @brief Verify an international claim never follows unknown, inactive, checked or rejected status.
 * @param t Test context.
 */
func TestInternationalDailyCheckinRequiresExplicitAvailability(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, want string
		http             int
		wantError        bool
	}{
		{name: "inactive", http: 200, body: `{"code":0,"data":{"active":false}}`, want: "inactive"},
		{name: "inactive business result", http: 200, body: `{"code":12302}`, want: "inactive"},
		{name: "already checked", http: 200, body: `{"code":0,"data":{"active":true,"today_checked_in":true,"dailyCredit":30}}`, want: "already_checked"},
		{name: "missing active", http: 200, body: `{"code":0,"data":{"today_checked_in":false}}`, want: "unknown"},
		{name: "missing checked", http: 200, body: `{"code":0,"data":{"active":true}}`, want: "unknown"},
		{name: "wrong flag type", http: 200, body: `{"code":0,"data":{"active":"true","today_checked_in":false}}`, want: "unknown"},
		{name: "missing code", http: 200, body: `{"data":{"active":true,"today_checked_in":false}}`, want: "unknown"},
		{name: "server error does not fall back", http: 503, body: `{"code":0,"data":{"active":true,"today_checked_in":false}}`, want: "unknown", wantError: true},
		{name: "business 404 does not fall back", http: 200, body: `{"code":404}`, want: "unknown", wantError: true},
		{name: "HTTP authorization rejection", http: 401, body: "unauthorized private-access", want: "failed", wantError: true},
		{name: "business authorization rejection", http: 200, body: `{"error":{"code":12153,"message":"private-access"}}`, want: "failed", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			service := NewService(&http.Client{Transport: codeBuddyRoundTripper(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls > 1 || r.URL.Path != "/v2/billing/meter/checkin-activity-status" {
					t.Fatalf("unexpected request %d: %s", calls, r.URL)
				}
				return checkinTestResponse(tc.http, tc.body), nil
			})})
			service.BeforeInternationalClaim = func(context.Context) error {
				t.Fatal("prepared a claim without explicit availability")
				return nil
			}
			result, err := service.DailyCheckin(context.Background(), &Credential{AccessToken: "private-access", BaseURL: InternationalBaseURL})
			if calls != 1 || result.Status != tc.want || (err != nil) != tc.wantError || result.Reward != nil {
				t.Fatalf("result=%+v err=%v calls=%d, want %s without a claim", result, err, calls, tc.want)
			}
			if strings.Contains(result.Message, "private-access") || err != nil && strings.Contains(err.Error(), "private-access") {
				t.Fatal("upstream text escaped into the check-in outcome")
			}
		})
	}
}

/**
 * @brief Separate uncertain claims from definite outcomes and ensure a failure to record pending state prevents dispatch.
 * @param t Test context.
 */
func TestInternationalClaimCertainty(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, want string
		http             int
		prepareErr       error
		reward           *float64
	}{
		{name: "transport loss", want: "unknown"},
		{name: "claim timeout response", http: 408, body: `{"code":1001}`, want: "unknown"},
		{name: "unparseable claim response", http: 200, body: `{"code":0`, want: "unknown"},
		{name: "redirect not replayed", http: 307, want: "unknown"},
		{name: "explicit rejection", http: 200, body: `{"code":10001,"msg":"private-access"}`, want: "failed"},
		{name: "recording failure prevents claim", prepareErr: errors.New("pending record not saved"), want: "failed"},
		{name: "concurrent claim already received", http: 409, body: `{"code":1001,"data":{"credit":25}}`, want: "already_checked"},
		{name: "explicit zero reward", http: 200, body: `{"code":0,"data":{"credit":0}}`, want: "success", reward: new(0.0)},
		{name: "direct reward takes priority", http: 200, body: `{"code":0,"data":{"credit":25,"dailyCredit":25,"bonusCredit":50}}`, want: "success", reward: new(25.0)},
		{name: "status estimate is not a credited reward", http: 200, body: `{"code":0,"data":{}}`, want: "success"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var statusCalls, claimCalls int
			service := NewService(&http.Client{Transport: codeBuddyRoundTripper(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/v2/billing/meter/checkin-activity-status":
					statusCalls++
					return checkinTestResponse(http.StatusOK, `{"code":0,"data":{"active":true,"today_checked_in":false,"daily_credit":30}}`), nil
				case "/v2/billing/meter/daily-checkin":
					claimCalls++
					if tc.http == 0 {
						return nil, errors.New("connection closed with private-access")
					}
					resp := checkinTestResponse(tc.http, tc.body)
					if tc.http == 307 {
						resp.Header.Set("Location", "https://unexpected.example/claim")
					}
					return resp, nil
				default:
					t.Fatalf("unexpected or replayed request %s", r.URL)
					return nil, nil
				}
			})})
			service.BeforeInternationalClaim = func(context.Context) error { return tc.prepareErr }
			result, err := service.DailyCheckin(context.Background(), &Credential{AccessToken: "private-access", BaseURL: InternationalBaseURL})
			wantCalls := 1
			if tc.prepareErr != nil {
				wantCalls = 0
				if !errors.Is(err, tc.prepareErr) {
					t.Fatalf("preparation error=%v, want %v", err, tc.prepareErr)
				}
			}
			if statusCalls != 1 || claimCalls != wantCalls || result.Status != tc.want || !sameCheckinValue(result.Reward, tc.reward) {
				t.Fatalf("status calls=%d, claim calls=%d, result=%+v, err=%v, want %s", statusCalls, claimCalls, result, err, tc.want)
			}
			if (err != nil) != (tc.want == "unknown" || tc.want == "failed") || err != nil && strings.Contains(err.Error(), "private-access") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

/**
 * @brief Verify enterprise credentials cannot trigger a personal status request or claim in either region.
 * @param t Test context.
 */
func TestEnterpriseCheckinDoesNotCallUpstream(t *testing.T) {
	t.Parallel()
	service := NewService(&http.Client{Transport: codeBuddyRoundTripper(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("enterprise check-in sent a request to %s", r.URL)
		return nil, nil
	})})
	for _, base := range []string{BaseURL, InternationalBaseURL} {
		credential := &Credential{AccessToken: "access", EnterpriseID: "enterprise", BaseURL: base}
		for _, operation := range []func(context.Context, *Credential) (CheckinResult, error){service.DailyCheckin, service.CheckinStatus} {
			result, err := operation(context.Background(), credential)
			if err != nil || result.Status != "ineligible" {
				t.Fatalf("enterprise check-in result=%+v err=%v", result, err)
			}
		}
	}
}

/**
 * @brief Make a billing response for a simulated HTTP exchange.
 * @param status HTTP status code.
 * @param body Raw provider fixture, possibly malformed.
 * @return Response with a readable body and mutable headers.
 */
func checkinTestResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

/**
 * @brief Compare optional response values without conflating absence with zero.
 * @tparam T Reward or streak value type.
 * @param got Actual reply field.
 * @param want Expected field value.
 * @return True when both are absent or both hold the same value.
 */
func sameCheckinValue[T comparable](got, want *T) bool {
	if got == nil || want == nil {
		return got == want
	}
	return *got == *want
}
