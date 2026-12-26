package app

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/config"
	"ccLoad/internal/model"
	"ccLoad/internal/util"

	"github.com/gin-gonic/gin"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

/**
 * @brief 覆盖真实路由的扫码确认、登录挑战、恢复码单次消费和停用校验。
 * @param t 测试上下文
 */
func TestAdminTOTPLifecycle(t *testing.T) {
	s, store, cleanup := setupAdminTestServer(t)
	t.Cleanup(cleanup)
	limiter := util.NewLoginRateLimiter()
	t.Cleanup(limiter.Stop)
	svc := NewAuthService("pass", limiter, store)
	t.Cleanup(svc.Close)
	s.authService = svc
	router := gin.New()
	s.setupWebRoutes(router)
	token := ""
	request := func(method, path, body string, want int) string {
		t.Helper()
		req := newJSONRequestBytes(method, path, []byte(body))
		req.RemoteAddr = "127.0.0.1:1234"
		if token != "" && path != "/login" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d", method, path, w.Code, want)
		}
		if path == "/login" && strings.Contains(w.Body.String(), "totpRequired") && w.Header().Get("Set-Cookie") != "" {
			t.Fatal("challenge issued a cookie")
		}
		return w.Body.String()
	}
	login := func(code string, status int) string {
		return request("POST", "/login", fmt.Sprintf(`{"mode":"admin","password":"pass","code":%q}`, code), status)
	}
	const path = "/admin/totp"
	request("POST", path+"/setup", "", 401)
	var auth struct{ Token string }
	mustUnmarshalAPIResponseData(t, []byte(login("", 200)), &auth)
	token = auth.Token
	var setup struct{ URI, QR string }
	mustUnmarshalAPIResponseData(t, []byte(request("POST", path+"/setup", "", 200)), &setup)
	key, err := otp.NewKeyFromURL(setup.URI)
	if err != nil || !strings.HasPrefix(setup.QR, "data:image/png;base64,") {
		t.Fatal("invalid enrollment")
	}
	code, err := totp.GenerateCode(key.Secret(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"code":%q}`, code)
	request("POST", path, `{"code":"bad"}`, 400)
	if !strings.Contains(request("GET", path, "", 200), `"enabled":false`) || !strings.Contains(login("", 200), `"token"`) {
		t.Fatal("unconfirmed setup active")
	}
	var other struct{ Token string }
	mustUnmarshalAPIResponseData(t, []byte(login("", 200)), &other)
	token = other.Token
	request("POST", path, body, 400)
	token = auth.Token
	var enabled struct{ RecoveryCodes []string }
	mustUnmarshalAPIResponseData(t, []byte(request("POST", path, body, 200)), &enabled)
	if len(enabled.RecoveryCodes) != 8 {
		t.Fatal("missing recovery codes")
	}
	recovery := enabled.RecoveryCodes[0]
	stored, err := store.GetSetting(t.Context(), config.AdminTOTPSettingKey)
	if err != nil || strings.Contains(stored.Value, recovery) || !strings.Contains(stored.Value, model.HashToken(recovery)) {
		t.Fatal("recovery code not hashed")
	}
	status := request("GET", path, "", 200)
	if strings.Contains(status, key.Secret()) || strings.Contains(status, "recovery") || !strings.Contains(status, `"enabled":true`) {
		t.Fatal("unexpected TOTP status")
	}
	request("GET", "/admin/settings/admin_totp", "", 404)
	request("POST", "/admin/settings/batch", `{"admin_totp":""}`, 400)
	request("POST", path+"/setup", "", 409)
	request("POST", path, body, 400)
	challenge := login("", 200)
	if !strings.Contains(challenge, `"totpRequired":true`) || strings.Contains(challenge, `"token"`) {
		t.Fatal("password bypassed TOTP")
	}
	login("invalid", 401)
	for _, value := range []string{code, recovery} {
		if !strings.Contains(login(value, 200), `"token"`) {
			t.Fatal("second factor rejected")
		}
	}
	login(recovery, 401)
	request("DELETE", path, `{"code":"bad"}`, 400)
	request("DELETE", path, body, 200)
	if !strings.Contains(login("", 200), `"token"`) {
		t.Fatal("disable did not restore password login")
	}
}
