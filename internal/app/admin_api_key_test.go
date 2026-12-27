package app

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/config"
	"ccLoad/internal/model"

	"github.com/gin-gonic/gin"
)

/**
 * @brief 验证轮换即时失效、仅保存摘要与掩码、管理会话隔离及设置接口不可绕过。
 * @param t 测试上下文
 */
func TestAdminAPIKeyLifecycle(t *testing.T) {
	s, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	if err := s.configService.LoadDefaults(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.authService = &AuthService{store: store, validTokens: map[string]model.WebSession{
		model.HashToken("web"): {Role: model.WebRoleAdmin, ExpiresAt: time.Now().Add(time.Hour)},
	}}
	r := gin.New()
	s.setupWebRoutes(r)
	request := func(method, path, key string, status int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(`{"admin_api_key_hash":"override"}`))
		if key == "web" {
			req.Header.Set("Authorization", "Bearer web")
		} else {
			req.Header.Set("X-Admin-API-Key", key)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s: got %d want %d", method, path, w.Code, status)
		}
		return w.Body.String()
	}
	const path = "/admin/api-key"
	status := func(method string) map[string]any {
		t.Helper()
		var out struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal([]byte(request(method, path, "web", 200)), &out); err != nil {
			t.Fatal(err)
		}
		return out.Data
	}
	rotate := func() string {
		t.Helper()
		before := time.Now().Unix()
		out := status("POST")
		key, _ := out["key"].(string)
		setting, err := store.GetSetting(t.Context(), config.AdminAPIKeyHashSettingKey)
		if err != nil || len(key) < 7 || setting.Value != model.HashToken(key) {
			t.Fatal("missing key or incorrect stored digest")
		}
		want := key[:3] + "***" + key[len(key)-3:]
		mask, err := store.GetSetting(t.Context(), config.AdminAPIKeyMaskSettingKey)
		if err != nil || mask.Value != want || mask.UpdatedAt < before || mask.UpdatedAt != setting.UpdatedAt {
			t.Fatal("incorrect stored mask or generation time")
		}
		generated, _ := out["generated_at"].(float64)
		if out["mask"] != want || int64(generated) < before || int64(generated) > mask.UpdatedAt {
			t.Fatal("incorrect rotation metadata")
		}
		got := status("GET")
		if got["enabled"] != true || got["mask"] != want || got["generated_at"] != float64(mask.UpdatedAt) || got["key"] != nil {
			t.Fatal("incorrect key status")
		}
		return key
	}
	first := rotate()
	if strings.Contains(request("GET", "/admin/settings", first, 200), "admin_api_key_") {
		t.Fatal("credential exposed")
	}
	request("GET", "/admin/settings/admin_api_key_hash", first, 404)
	request("GET", "/admin/settings/admin_api_key_mask", first, 404)
	request("POST", "/admin/settings/batch", first, 400)
	if w := batchUpdateSetting(t, s, config.AdminAPIKeyMaskSettingKey, "override"); w.Code != 400 {
		t.Fatal("internal mask setting accepted")
	}
	// 模拟大小写不敏感的存储按别名命中内部设置。
	s.configService.cache["ADMIN_API_KEY_HASH"] = s.configService.cache[config.AdminAPIKeyHashSettingKey]
	if w := batchUpdateSetting(t, s, "ADMIN_API_KEY_HASH", "override"); w.Code != 400 {
		t.Fatalf("internal setting alias accepted: %d", w.Code)
	}
	request("GET", path, first, 401)
	request("POST", path, first, 401)
	request("DELETE", path, first, 401)
	request("GET", "/admin/totp", first, 401)
	request("DELETE", "/admin/sessions", first, 401)
	request("GET", "/dashboard/session", first, 401)
	request("GET", "/dashboard/stats", first, 200)
	// 模拟升级前仅有摘要的密钥，不能把空掩码行的初始化时间当成生成时间。
	if err := store.UpdateSetting(t.Context(), config.AdminAPIKeyMaskSettingKey, ""); err != nil {
		t.Fatal(err)
	}
	if got := status("GET"); got["enabled"] != true || got["mask"] != nil || got["generated_at"] != nil {
		t.Fatal("incorrect legacy key status")
	}
	second := rotate()
	request("GET", "/admin/channels", first, 401)
	request("GET", "/admin/channels", second, 200)
	request("DELETE", path, "web", 200)
	request("GET", "/admin/channels", second, 401)
	if mask, err := store.GetSetting(t.Context(), config.AdminAPIKeyMaskSettingKey); err != nil || mask.Value != "" {
		t.Fatal("revoked mask still stored")
	}
	if got := status("GET"); got["enabled"] != false || got["mask"] != nil || got["generated_at"] != nil {
		t.Fatal("revoked key still enabled")
	}
}
