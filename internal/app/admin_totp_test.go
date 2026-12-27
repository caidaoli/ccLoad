package app

import (
	"fmt"
	"net/http/httptest"
	"slices"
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
 * @brief 覆盖扫码确认、登录挑战与失败预算、恢复码单次消费和停用校验。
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
	clientAddr := "127.0.0.1:1234"
	request := func(method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := newJSONRequestBytes(method, path, []byte(body))
		req.RemoteAddr = clientAddr
		if token != "" && path != "/login" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d, body %s", method, path, w.Code, want, w.Body)
		}
		return w
	}
	type loginData struct {
		Token        string `json:"token"`
		TOTPRequired bool   `json:"totpRequired"`
	}
	login := func(password, code string, status int) loginData {
		t.Helper()
		w := request("POST", "/login", fmt.Sprintf(`{"mode":"admin","password":%q,"code":%q}`, password, code), status)
		if status != 200 {
			return loginData{}
		}
		data := mustParseAPIResponse[loginData](t, w.Body.Bytes()).Data
		if data.TOTPRequired && w.Header().Get("Set-Cookie") != "" {
			t.Fatal("challenge issued a cookie")
		}
		return data
	}
	const path = "/admin/totp"
	checkStatus := func(want bool) {
		t.Helper()
		status := mustParseAPIResponse[map[string]bool](t, request("GET", path, "", 200).Body.Bytes()).Data
		if enabled, exists := status["enabled"]; len(status) != 1 || !exists || enabled != want {
			t.Fatalf("unexpected TOTP status fields: %v", status)
		}
	}
	request("POST", path+"/setup", "", 401)
	auth := login("pass", "", 200)
	token = auth.Token
	var setup struct{ URI, QR string }
	mustUnmarshalAPIResponseData(t, request("POST", path+"/setup", "", 200).Body.Bytes(), &setup)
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
	checkStatus(false)
	other := login("pass", "", 200)
	if other.Token == "" || other.TOTPRequired {
		t.Fatal("unconfirmed setup active")
	}
	token = other.Token
	request("POST", path, body, 400)
	token = auth.Token
	var enabled struct{ RecoveryCodes []string }
	mustUnmarshalAPIResponseData(t, request("POST", path, body, 200).Body.Bytes(), &enabled)
	if len(enabled.RecoveryCodes) != 8 {
		t.Fatal("missing recovery codes")
	}
	recovery := enabled.RecoveryCodes[0]
	stored, err := store.GetSetting(t.Context(), config.AdminTOTPSettingKey)
	if err != nil || stored == nil {
		t.Fatalf("cannot read TOTP setting: %v", err)
	}
	var persisted adminTOTP
	mustUnmarshalJSON(t, []byte(stored.Value), &persisted)
	if slices.Contains(persisted.Recovery, recovery) || !slices.Contains(persisted.Recovery, model.HashToken(recovery)) {
		t.Fatal("recovery code not hashed")
	}
	checkStatus(true)
	request("GET", "/admin/settings/admin_totp", "", 404)
	request("POST", "/admin/settings/batch", `{"admin_totp":""}`, 400)
	request("POST", path+"/setup", "", 409)
	request("POST", path, body, 400)
	checkChallenge := func() {
		t.Helper()
		challenge := login("pass", "", 200)
		if !challenge.TOTPRequired || challenge.Token != "" {
			t.Fatal("password bypassed TOTP")
		}
	}
	for range 4 {
		login("bad", "", 401)
	}
	if err := store.UpdateSetting(t.Context(), config.AdminTOTPSettingKey, "{"); err != nil {
		t.Fatal(err)
	}
	login("pass", "", 503)
	if err := store.UpdateSetting(t.Context(), config.AdminTOTPSettingKey, stored.Value); err != nil {
		t.Fatal(err)
	}
	checkChallenge()
	for _, value := range []string{code, recovery} {
		if result := login("pass", value, 200); result.Token == "" || result.TOTPRequired {
			t.Fatal("second factor rejected")
		}
	}
	login("pass", recovery, 401)
	for range 3 {
		login("bad", "", 401)
	}
	checkChallenge()
	login("pass", "invalid", 401)
	login("pass", code, 429)
	request("DELETE", path, `{"code":"bad"}`, 400)
	request("DELETE", path, body, 200)
	clientAddr = "127.0.0.2:1234"
	if result := login("pass", "", 200); result.Token == "" || result.TOTPRequired {
		t.Fatal("disable did not restore password login")
	}
}
