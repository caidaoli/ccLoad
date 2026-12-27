package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	_, err := store.RotateAdminSession(t.Context(), "", model.HashToken("expired-access"), model.HashToken("expired-refresh"), time.Now(), time.Now().Add(-time.Hour))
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
