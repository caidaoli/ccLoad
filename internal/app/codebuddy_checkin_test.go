package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ccLoad/internal/codebuddyauth"
	"ccLoad/internal/model"

	"github.com/gin-gonic/gin"
)

/**
 * @brief 创建签到测试渠道，拦截所有上游调用。
 * @param t 测试上下文。
 * @param s 测试服务。
 * @param cred 该渠道的测试凭证。
 * @param transport 隔离的上游传输层。
 * @return 已入库的渠道。
 */
func seedCodeBuddyCheckin(t *testing.T, s *Server, cred codebuddyauth.Credential, transport roundTripperFunc) *model.Config {
	t.Helper()
	s.client = &http.Client{Transport: transport}
	raw, err := cred.JSON()
	if err != nil {
		t.Fatal(err)
	}
	cfg := newCodeBuddyChannel("checkin", raw)
	cfg.ScheduledCheckEnabled = true
	created, err := s.store.CreateConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return created
}

/**
 * @brief 验证国际个人手动领取、认证重试、结果不明或成功后的持久防重与余额审计。
 * @param t 测试上下文。
 */
func TestWorkBuddyInternationalCheckin(t *testing.T) {
	for _, mode := range []string{"success", "unknown", "refresh", "balance failure"} {
		t.Run(mode, func(t *testing.T) {
			s := newInMemoryServer(t)
			cred := codebuddyauth.Credential{AccessToken: "old", RefreshToken: "refresh", UID: "user", BaseURL: codebuddyauth.InternationalBaseURL}
			var claims, refreshes, reads int
			cfg := seedCodeBuddyCheckin(t, s, cred, func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/v2/billing/meter/checkin-activity-status":
					reads++
					return qoderIntegrationResponse(r, 200, `{"code":0,"data":{"active":true,"today_checked_in":false}}`), nil
				case "/v2/billing/meter/daily-checkin":
					claims++
					if mode == "unknown" {
						return nil, errors.New("private transport detail")
					}
					if mode == "refresh" && claims == 1 {
						return qoderIntegrationResponse(r, 401, `{"code":12153}`), nil
					}
					return qoderIntegrationResponse(r, 200, `{"code":0,"data":{"daily_credit":5,"bonus_credit":3,"continuousDays":7}}`), nil
				case "/v2/plugin/auth/token/refresh":
					refreshes++
					return qoderIntegrationResponse(r, 200, `{"code":0,"data":{"accessToken":"fresh","expiresIn":3600}}`), nil
				case "/v2/billing/meter/get-user-resource":
					if mode == "balance failure" {
						return qoderIntegrationResponse(r, 500, `{"msg":"private upstream detail"}`), nil
					}
					return qoderIntegrationResponse(r, 200, `{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CycleCapacityRemain":21}]}}}}`), nil
				default:
					t.Fatalf("unexpected request %s", r.URL.Path)
					return nil, nil
				}
			})
			call := func() codeBuddyCheckinResult {
				c, w := newTestContext(t, newRequest(http.MethodPost, "/checkin", nil))
				c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(cfg.ID)}}
				s.HandleCodeBuddyCheckin(c)
				if w.Code != 200 || strings.Contains(w.Body.String(), "private") {
					t.Fatalf("response %d %s", w.Code, w.Body.String())
				}
				return mustParseAPIResponse[codeBuddyCheckinResult](t, w.Body.Bytes()).Data
			}
			got := call()
			if mode == "unknown" {
				if got.Status != "unknown" || got.Reward != nil || got.Message == "" {
					t.Fatalf("uncertain claim: %+v", got)
				}
			} else if got.Status != "success" || got.Reward == nil || *got.Reward != 8 || got.Streak == nil || *got.Streak != 7 {
				t.Fatalf("claim: %+v", got)
			}
			if mode == "balance failure" && (got.Usage != nil || !strings.Contains(got.Message, "余额")) {
				t.Fatalf("missing independent warning: %+v", got)
			}
			logs, err := s.store.ListLogs(context.Background(), time.Now().Add(-time.Minute), 10, 0, &model.LogFilter{LogSource: model.LogSourceCheckin, ChannelID: &cfg.ID})
			var audit channelCheckinAuditMessage
			if err != nil || len(logs) != 1 || json.Unmarshal([]byte(logs[0].Message), &audit) != nil || audit.Status != got.Status || strings.Contains(logs[0].Message, "private") || got.Reward != nil && (audit.Reward == nil || *audit.Reward != 8 || audit.Streak == nil || *audit.Streak != 7) {
				t.Fatalf("bad check-in audit: %+v err=%v", audit, err)
			}
			if again := call(); again.Status != "unknown" || again.Reward != nil {
				t.Fatalf("stale status caused new reward: %+v", again)
			}
			wantRefresh := 0
			if mode == "refresh" {
				wantRefresh = 1
			}
			if refreshes != wantRefresh || claims != 1+wantRefresh || reads != 2+wantRefresh {
				t.Fatalf("refreshes=%d claims=%d reads=%d", refreshes, claims, reads)
			}
		})
	}
}

/**
 * @brief 模拟两个都已读到可领的调用，只有一个能在提交前取得当日执行权。
 * @param t 测试上下文。
 */
func TestWorkBuddyConcurrentCheckin(t *testing.T) {
	s := newInMemoryServer(t)
	cred := codebuddyauth.Credential{AccessToken: "access", UID: "uid", BaseURL: codebuddyauth.WorkBuddyBaseURL}
	var reads, claims atomic.Int32
	ready := make(chan struct{})
	cfg := seedCodeBuddyCheckin(t, s, cred, func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/checkin-activity-status") {
			if reads.Add(1) == 2 {
				close(ready)
			}
			select {
			case <-ready:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			return qoderIntegrationResponse(r, 200, `{"code":0,"data":{"active":true,"todayCheckedIn":false}}`), nil
		}
		if !strings.HasSuffix(r.URL.Path, "/daily-checkin") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		claims.Add(1)
		return qoderIntegrationResponse(r, 200, `{"code":0,"data":{"credit":1}}`), nil
	})
	var wg sync.WaitGroup
	var successes atomic.Int32
	for range 2 {
		wg.Go(func() {
			service := *s.codeBuddyService
			service.Client = s.client
			got, err := s.claimCodeBuddy(t.Context(), cfg, &service, &cred)
			if err != nil {
				t.Error(err)
			}
			if got.Status == "success" {
				successes.Add(1)
			}
		})
	}
	wg.Wait()
	if claims.Load() != 1 || successes.Load() != 1 {
		t.Fatalf("claims=%d successes=%d", claims.Load(), successes.Load())
	}
}
