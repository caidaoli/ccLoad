package app

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/util"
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
			t.Fatalf("invalid pair: %s", w.Body.String())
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
	second, current := pair(refresh(old, 200))
	if svc.isValidToken(first) || old.Value == current.Value {
		t.Fatal("rotation did not replace both credentials")
	}
	svc = NewAuthService("pass", limiter, store)
	t.Cleanup(svc.Close)
	if !svc.isValidToken(second) || svc.isValidToken(current.Value) {
		t.Fatal("invalid restored identity")
	}
	refresh(old, 401)
	refresh(current, 401)
	if svc.isValidToken(second) || !svc.isValidToken(other) {
		t.Fatal("replay did not revoke exactly one family")
	}
	c, w := newTestContext(t, httptest.NewRequest("DELETE", "/admin/sessions", nil))
	svc.revokeAllAdminSessions(c)
	if w.Code != 200 || svc.isValidToken(other) {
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
