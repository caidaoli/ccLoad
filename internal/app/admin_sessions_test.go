package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/util"
	"ccLoad/internal/xaiauth"

	"github.com/gin-gonic/gin"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

/**
 * @brief 验证轮转、跨重启复用检测、族隔离、到期、主动吊销及环境密码更改。
 * @param t 测试上下文
 */
func TestAdminSessionFamilies(t *testing.T) {
	_, store, cleanup := setupAdminTestServer(t)
	t.Cleanup(cleanup)
	limiter := util.NewLoginRateLimiter()
	t.Cleanup(limiter.Stop)
	svc := NewAuthService("pass", limiter, store)
	t.Cleanup(svc.Close)
	pair := func(w *httptest.ResponseRecorder) (string, *http.Cookie) {
		t.Helper()
		var data struct {
			Token     string
			ExpiresIn int
		}
		mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &data)
		resp := w.Result()
		defer func() { _ = resp.Body.Close() }()
		cookies := resp.Cookies()
		if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode || cookies[0].MaxAge != 2592000 || data.ExpiresIn != 3600 || !svc.isValidToken(data.Token) || svc.isValidToken(cookies[0].Value) {
			t.Fatal("invalid administrator session")
		}
		return data.Token, cookies[0]
	}
	login := func() (string, *http.Cookie) {
		return pair(runLoginHandler(t, svc, `{"mode":"admin","password":"pass"}`, "127.0.0.1:123"))
	}
	refresh := func(cookie *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("POST", "/refresh", nil)
		req.AddCookie(cookie)
		req.Header.Set("X-CCLoad-Refresh", "1")
		c, w := newTestContext(t, req)
		svc.handleRefresh(c)
		if w.Code != want {
			t.Fatalf("refresh %d, want %d", w.Code, want)
		}
		return w
	}
	first, old := login()
	other, otherCookie := login()
	peer := NewAuthService("pass", limiter, store)
	t.Cleanup(peer.Close)
	if !peer.isValidToken(first) {
		t.Fatal("peer could not restore original session")
	}
	second, current := pair(refresh(old, 200))
	if svc.isValidToken(first) || old.Value == current.Value {
		t.Fatal("rotation did not replace both credentials")
	}
	if peer.isValidToken(first) || !peer.isValidToken(second) || peer.isValidToken(current.Value) {
		t.Fatal("peer did not observe the rotated access session")
	}
	svc = NewAuthService("pass", limiter, store)
	t.Cleanup(svc.Close)
	if !svc.isValidToken(second) || svc.isValidToken(current.Value) {
		t.Fatal("invalid restored identity")
	}
	refresh(old, 401)
	refresh(current, 401)
	if svc.isValidToken(second) || peer.isValidToken(second) || !svc.isValidToken(other) {
		t.Fatal("replay did not revoke exactly one family")
	}
	c, w := newTestContext(t, httptest.NewRequest("DELETE", "/admin/sessions", nil))
	svc.revokeAllAdminSessions(c)
	if w.Code != 200 || svc.isValidToken(other) || peer.isValidToken(other) {
		t.Fatal("revoke all failed")
	}
	refresh(otherCookie, 401)
	_, err := store.RotateAdminSession(t.Context(), "", model.HashToken("expired-access"), model.HashToken("expired-refresh"), time.Now(), time.Now().Add(-time.Hour), model.SessionClient{})
	if err != nil {
		t.Fatal(err)
	}
	refresh(&http.Cookie{Name: refreshCookie, Value: "expired-refresh"}, 401)
	access, cookie := login()
	svc = NewAuthService("changed", limiter, store)
	t.Cleanup(svc.Close)
	if svc.isValidToken(access) {
		t.Fatal("password change restored old session")
	}
	refresh(cookie, 401)
}

/**
 * @brief 续期保留正在进行的授权和两步验证绑定，只有实际注销才取消授权。
 * @param t 测试上下文
 */
func TestAdminRenewalKeepsPendingFlows(t *testing.T) {
	s, store, cleanup := setupAdminTestServer(t)
	t.Cleanup(cleanup)
	limiter := util.NewLoginRateLimiter()
	t.Cleanup(limiter.Stop)
	s.authService = NewAuthService("pass", limiter, store)
	t.Cleanup(s.authService.Close)
	s.xaiOAuth = newXAIOAuthManager(t.Context(), xaiauth.NewService(nil), nil, nil)
	t.Cleanup(s.xaiOAuth.close)
	s.authService.RegisterWebSessionRevokeHook(s.xaiOAuth.cancelByAdmin)
	router := gin.New()
	s.setupWebRoutes(router)

	var token string
	var cookie *http.Cookie
	request := func(ctx context.Context, method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := newJSONRequestBytes(method, path, []byte(body)).WithContext(ctx)
		req.RemoteAddr = "127.0.0.1:1234"
		if path == "/refresh" || path == "/refresh/logout" {
			req.AddCookie(cookie)
			req.Header.Set("X-CCLoad-Refresh", "1")
		} else if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d", method, path, w.Code, want)
		}
		return w
	}
	ctx := t.Context()
	signIn := func(path, body string) {
		t.Helper()
		w := request(ctx, http.MethodPost, path, body, http.StatusOK)
		token = mustParseAPIResponse[struct{ Token string }](t, w.Body.Bytes()).Data.Token
		res := w.Result()
		defer func() { _ = res.Body.Close() }()
		cookie = res.Cookies()[0]
	}
	signIn("/login", `{"mode":"admin","password":"pass"}`)
	owner := model.HashToken(token)
	start := request(ctx, http.MethodPost, "/admin/xai/oauth/start", "", 200)
	state := mustParseAPIResponse[xaiOAuthStartResponse](t, start.Body.Bytes()).Data.State
	setup := request(ctx, http.MethodPost, "/admin/totp/setup", "", 200)
	key, err := otp.NewKeyFromURL(mustParseAPIResponse[struct{ URI string }](t, setup.Body.Bytes()).Data.URI)
	if err != nil {
		t.Fatal(err)
	}
	signIn("/refresh", "")
	status := request(ctx, http.MethodGet, "/admin/xai/oauth/status?state="+url.QueryEscape(state), "", 200)
	if mustParseAPIResponse[xaiOAuthStatusResponse](t, status.Body.Bytes()).Data.Status != "pending" {
		t.Fatal("renewal cancelled pending OAuth")
	}
	code, err := totp.GenerateCode(key.Secret(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	request(ctx, http.MethodPost, "/admin/totp", `{"code":"`+code+`"}`, 200)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	failed := request(cancelled, http.MethodPost, "/refresh/logout", "", 503)
	if failed.Header().Get("Set-Cookie") != "" || !s.authService.isValidToken(token) {
		t.Fatal("failed logout discarded session")
	}
	request(ctx, http.MethodPost, "/refresh/logout", "", 200)
	if result, ok := s.xaiOAuth.status(owner, state); !ok || result.Status != "cancelled" || s.authService.isValidToken(token) {
		t.Fatal("logout did not revoke the renewed session and cancel pending OAuth")
	}
}

/**
 * @brief 会话列表标记当前会话并随续期更新客户端，单独吊销不影响其他会话
 * @param t 测试上下文
 */
func TestAdminSessionListAndRevokeOne(t *testing.T) {
	s, store, cleanup := setupAdminTestServer(t)
	t.Cleanup(cleanup)
	limiter := util.NewLoginRateLimiter()
	t.Cleanup(limiter.Stop)
	s.authService = NewAuthService("pass", limiter, store)
	t.Cleanup(s.authService.Close)
	router := gin.New()
	s.setupWebRoutes(router)

	request := func(method, path, body, token, ip, userAgent string, cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		req := newJSONRequestBytes(method, path, []byte(body))
		req.RemoteAddr = ip + ":1234"
		req.Header.Set("User-Agent", userAgent)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if cookie != nil {
			req.AddCookie(cookie)
			req.Header.Set("X-CCLoad-Refresh", "1")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: got %d: %s", method, path, w.Code, w.Body.String())
		}
		return w
	}
	credentials := func(w *httptest.ResponseRecorder) (string, *http.Cookie) {
		t.Helper()
		res := w.Result()
		defer func() { _ = res.Body.Close() }()
		return mustParseAPIResponse[struct{ Token string }](t, w.Body.Bytes()).Data.Token, res.Cookies()[0]
	}
	list := func(token string) map[bool]adminSessionResponse {
		t.Helper()
		sessions := mustParseAPIResponse[[]adminSessionResponse](t, request(http.MethodGet, "/admin/sessions", "", token, "10.0.0.1", "", nil).Body.Bytes()).Data
		byCurrent := make(map[bool]adminSessionResponse, len(sessions))
		for _, session := range sessions {
			byCurrent[session.Current] = session
		}
		if len(byCurrent) != len(sessions) {
			t.Fatalf("ambiguous current session: %+v", sessions)
		}
		return byCurrent
	}
	const login = `{"mode":"admin","password":"pass"}`
	before := time.Now().Unix()
	mine, _ := credentials(request(http.MethodPost, "/login", login, "", "10.0.0.1", "mine", nil))
	_, otherCookie := credentials(request(http.MethodPost, "/login", login, "", "10.0.0.2", "other", nil))

	original := list(mine)[false]
	// 截断点落在多字节字符中间，入库值仍须为合法 UTF-8。
	renewedUA := strings.Repeat("a", 511) + "中"
	other, _ := credentials(request(http.MethodPost, "/refresh", "", "", "10.0.0.3", renewedUA, otherCookie))
	sessions := list(mine)
	current, renewed := sessions[true], sessions[false]
	if len(sessions) != 2 || current.ClientIP != "10.0.0.1" || current.UserAgent != "mine" {
		t.Fatalf("unexpected sessions: %+v", sessions)
	}
	if renewed.ID != original.ID || renewed.LoginAt != original.LoginAt || renewed.ExpiresAt != original.ExpiresAt ||
		renewed.ClientIP != "10.0.0.3" || renewed.UserAgent != strings.Repeat("a", 511) {
		t.Fatalf("renewal: got %+v, original %+v", renewed, original)
	}
	if now := time.Now().Unix(); renewed.LoginAt < before || renewed.LoginAt > now || renewed.RenewedAt < renewed.LoginAt || renewed.RenewedAt > now {
		t.Fatalf("unexpected session times: %+v", renewed)
	}

	request(http.MethodDelete, "/admin/sessions/"+renewed.ID, "", mine, "10.0.0.1", "", nil)
	if s.authService.isValidToken(other) || !s.authService.isValidToken(mine) || len(list(mine)) != 1 {
		t.Fatal("single revocation must affect only the selected session")
	}
}
