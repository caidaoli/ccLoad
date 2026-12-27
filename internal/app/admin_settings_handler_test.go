package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ccLoad/internal/config"
	"ccLoad/internal/model"
	"ccLoad/internal/privacy"
	"ccLoad/internal/storage"
	sqlstore "ccLoad/internal/storage/sql"
	"ccLoad/internal/util"

	"github.com/gin-gonic/gin"
)

func TestServerRestartFuncIsConcurrentAndInstanceScoped(t *testing.T) {
	first := newTestServer(&Server{})
	second := newTestServer(&Server{})
	var firstCalls atomic.Int64
	var secondCalls atomic.Int64

	var firstRestart func()
	firstRestart = func() {
		firstCalls.Add(1)
		first.SetRestartFunc(firstRestart)
	}
	var secondRestart func()
	secondRestart = func() {
		secondCalls.Add(1)
		second.SetRestartFunc(secondRestart)
	}
	first.SetRestartFunc(firstRestart)
	second.SetRestartFunc(secondRestart)

	const triggersPerServer = 64
	var wg sync.WaitGroup
	wg.Add(triggersPerServer * 2)
	for range triggersPerServer {
		go func() {
			defer wg.Done()
			first.triggerRestart()
		}()
		go func() {
			defer wg.Done()
			second.triggerRestart()
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("restart callbacks deadlocked while replacing themselves")
	}

	if got := firstCalls.Load(); got != triggersPerServer {
		t.Fatalf("first restart calls=%d, want %d", got, triggersPerServer)
	}
	if got := secondCalls.Load(); got != triggersPerServer {
		t.Fatalf("second restart calls=%d, want %d", got, triggersPerServer)
	}
}

func TestAdminContainerUpdateSettingsHidden(t *testing.T) {
	t.Setenv("CCLOAD_CONTAINER", "1")

	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.configService = NewConfigService(store)
	if err := server.configService.LoadDefaults(context.Background()); err != nil {
		t.Fatalf("LoadDefaults failed: %v", err)
	}

	updateKeys := []string{autoUpdateIntervalSettingKey, autoUpdateChannelSettingKey}

	t.Run("list and get hide container-managed settings", func(t *testing.T) {
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/settings", nil))
		server.AdminListSettings(c)

		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		resp := mustParseAPIResponse[[]map[string]any](t, w.Body.Bytes())
		for _, setting := range resp.Data {
			if slices.Contains(updateKeys, setting["key"].(string)) {
				t.Fatalf("list exposes container-managed setting %v", setting["key"])
			}
		}

		for _, key := range updateKeys {
			c, w = newTestContext(t, newRequest(http.MethodGet, "/admin/settings/"+key, nil))
			c.Params = gin.Params{{Key: "key", Value: key}}
			server.AdminGetSetting(c)
			if w.Code != http.StatusNotFound {
				t.Fatalf("get %q status=%d, want %d body=%s", key, w.Code, http.StatusNotFound, w.Body.String())
			}
		}
	})

	restarted := make(chan struct{}, 1)
	server.SetRestartFunc(func() { restarted <- struct{}{} })

	t.Run("all write paths reject container-managed settings", func(t *testing.T) {
		for _, key := range updateKeys {
			before, err := store.GetSetting(context.Background(), key)
			if err != nil {
				t.Fatalf("GetSetting %q before write: %v", key, err)
			}

			w := batchUpdateSetting(t, server, key, before.DefaultValue)
			if w.Code != http.StatusConflict {
				t.Fatalf("update %q status=%d, want %d body=%s", key, w.Code, http.StatusConflict, w.Body.String())
			}

			after, err := store.GetSetting(context.Background(), key)
			if err != nil {
				t.Fatalf("GetSetting %q after writes: %v", key, err)
			}
			if after.Value != before.Value {
				t.Fatalf("setting %q changed from %q to %q", key, before.Value, after.Value)
			}
		}

		beforeLogRetention, err := store.GetSetting(context.Background(), "log_retention_days")
		if err != nil {
			t.Fatalf("GetSetting log_retention_days before batch: %v", err)
		}
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/settings/batch", map[string]string{
			"log_retention_days":        "30",
			autoUpdateChannelSettingKey: "preview",
		}))
		server.AdminBatchUpdateSettings(c)
		if w.Code != http.StatusConflict {
			t.Fatalf("batch status=%d, want %d body=%s", w.Code, http.StatusConflict, w.Body.String())
		}
		afterLogRetention, err := store.GetSetting(context.Background(), "log_retention_days")
		if err != nil {
			t.Fatalf("GetSetting log_retention_days after batch: %v", err)
		}
		if afterLogRetention.Value != beforeLogRetention.Value {
			t.Fatalf("batch partially changed log_retention_days from %q to %q", beforeLogRetention.Value, afterLogRetention.Value)
		}

		select {
		case <-restarted:
			t.Fatal("rejected container setting write triggered restart")
		default:
		}
	})
}

func TestAdminUpdateModelCatalogSyncIntervalSetting(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.configService = NewConfigService(store)
	if err := server.configService.LoadDefaults(context.Background()); err != nil {
		t.Fatalf("LoadDefaults failed: %v", err)
	}

	restartCh := make(chan struct{}, 3)
	server.SetRestartFunc(func() { restartCh <- struct{}{} })

	const key = "model_catalog_sync_interval_hours"
	tests := []struct {
		name     string
		value    string
		wantCode int
	}{
		{name: "disabled", value: "0", wantCode: http.StatusOK},
		{name: "fractional interval", value: "0.5", wantCode: http.StatusOK},
		{name: "default interval", value: "6", wantCode: http.StatusOK},
		{name: "negative interval", value: "-0.1", wantCode: http.StatusBadRequest},
		{name: "not a number", value: "NaN", wantCode: http.StatusBadRequest},
		{name: "positive infinity", value: "+Inf", wantCode: http.StatusBadRequest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before, err := store.GetSetting(context.Background(), key)
			if err != nil {
				t.Fatalf("GetSetting before update failed: %v", err)
			}

			w := batchUpdateSetting(t, server, key, tt.value)

			if w.Code != tt.wantCode {
				t.Fatalf("status=%d, want %d, body=%s", w.Code, tt.wantCode, w.Body.String())
			}

			after, err := store.GetSetting(context.Background(), key)
			if err != nil {
				t.Fatalf("GetSetting after update failed: %v", err)
			}
			if tt.wantCode == http.StatusOK {
				if after.Value != tt.value {
					t.Fatalf("persisted value=%q, want %q", after.Value, tt.value)
				}
				select {
				case <-restartCh:
				case <-time.After(time.Second):
					t.Fatal("expected restart triggered")
				}
				return
			}
			if after.Value != before.Value {
				t.Fatalf("persisted value=%q, want unchanged %q", after.Value, before.Value)
			}
		})
	}
}

/**
 * @brief 验证设置 API 拒绝非法值并仅在合法值持久化后触发重启
 * @param t 测试上下文
 */
func TestAdminSettingContractValidation(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.configService = NewConfigService(store)
	if err := server.configService.LoadDefaults(context.Background()); err != nil {
		t.Fatalf("LoadDefaults failed: %v", err)
	}

	restarted := make(chan struct{}, 32)
	server.SetRestartFunc(func() { restarted <- struct{}{} })

	tests := []struct {
		name     string
		key      string
		value    string
		wantCode int
	}{
		{name: "body memory budget default", key: config.RequestBodyMemoryBudgetSettingKey, value: "536870912", wantCode: http.StatusOK},
		{name: "body memory budget below body size limit", key: config.RequestBodyMemoryBudgetSettingKey, value: "1", wantCode: http.StatusOK},
		{name: "body memory budget above duration limit", key: config.RequestBodyMemoryBudgetSettingKey, value: "10737418240", wantCode: http.StatusOK},
		{name: "body memory budget zero", key: config.RequestBodyMemoryBudgetSettingKey, value: "0", wantCode: http.StatusBadRequest},
		{name: "body memory budget negative", key: config.RequestBodyMemoryBudgetSettingKey, value: "-1", wantCode: http.StatusBadRequest},
		{name: "body memory budget fractional bytes", key: config.RequestBodyMemoryBudgetSettingKey, value: "1.5", wantCode: http.StatusBadRequest},
		{name: "antigravity empty array", key: "antigravity_sensitive_words", value: `[]`, wantCode: http.StatusOK},
		{name: "antigravity null", key: "antigravity_sensitive_words", value: `null`, wantCode: http.StatusBadRequest},
		{name: "antigravity non-string array", key: "antigravity_sensitive_words", value: `[1]`, wantCode: http.StatusBadRequest},
		{name: "success penalty zero", key: "success_rate_penalty_weight", value: "0", wantCode: http.StatusOK},
		{name: "success penalty negative", key: "success_rate_penalty_weight", value: "-1", wantCode: http.StatusBadRequest},
		{name: "health window zero", key: "health_score_window_minutes", value: "0", wantCode: http.StatusBadRequest},
		{name: "health update zero", key: "health_score_update_interval", value: "0", wantCode: http.StatusBadRequest},
		{name: "health sample zero", key: "health_min_confident_sample", value: "0", wantCode: http.StatusBadRequest},
		{name: "ttfb penalty zero", key: "ttfb_penalty_weight", value: "0", wantCode: http.StatusOK},
		{name: "ttfb penalty negative", key: "ttfb_penalty_weight", value: "-0.1", wantCode: http.StatusBadRequest},
		{name: "ttfb slow ratio negative", key: "ttfb_max_slow_ratio", value: "-0.1", wantCode: http.StatusBadRequest},
		{name: "ttfb sample zero", key: "ttfb_min_confident_sample", value: "0", wantCode: http.StatusBadRequest},
		{name: "debug retention maximum", key: "debug_log_retention_minutes", value: "1440", wantCode: http.StatusOK},
		{name: "debug retention zero", key: "debug_log_retention_minutes", value: "0", wantCode: http.StatusBadRequest},
		{name: "debug retention too large", key: "debug_log_retention_minutes", value: "1441", wantCode: http.StatusBadRequest},
		{name: "auto refresh disabled", key: "auto_refresh_interval_seconds", value: "0", wantCode: http.StatusOK},
		{name: "auto refresh negative", key: "auto_refresh_interval_seconds", value: "-1", wantCode: http.StatusBadRequest},
		{name: "channel test content", key: "channel_test_content", value: "ping", wantCode: http.StatusOK},
		{name: "channel test blank", key: "channel_test_content", value: "  ", wantCode: http.StatusBadRequest},
		{name: "channel stats listed", key: "channel_stats_range", value: "last_month", wantCode: http.StatusOK},
		{name: "channel stats unknown", key: "channel_stats_range", value: "forever", wantCode: http.StatusBadRequest},
		{name: "duration maximum", key: "stream_timeout", value: strconv.FormatInt(maxSettingDurationSeconds, 10), wantCode: http.StatusOK},
		{name: "duration overflow", key: "stream_timeout", value: strconv.FormatInt(maxSettingDurationSeconds+1, 10), wantCode: http.StatusBadRequest},
		{name: "channel interval overflow", key: "model_catalog_sync_interval_hours", value: strconv.FormatInt(maxSettingDurationHours+1, 10), wantCode: http.StatusBadRequest},
		{name: "auto update overflow", key: autoUpdateIntervalSettingKey, value: strconv.FormatInt(maxSettingDurationHours+1, 10), wantCode: http.StatusBadRequest},
		{name: "websocket ttl default", key: responsesWebsocketSessionTTLSetting, value: "0", wantCode: http.StatusOK},
		{name: "websocket ttl overflow", key: responsesWebsocketSessionTTLSetting, value: strconv.FormatInt(maxSettingDurationMinutes+1, 10), wantCode: http.StatusBadRequest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before, err := store.GetSetting(context.Background(), tt.key)
			if err != nil {
				t.Fatalf("GetSetting before update: %v", err)
			}
			w := batchUpdateSetting(t, server, tt.key, tt.value)

			if w.Code != tt.wantCode {
				t.Fatalf("status=%d, want %d body=%s", w.Code, tt.wantCode, w.Body.String())
			}
			after, err := store.GetSetting(context.Background(), tt.key)
			if err != nil {
				t.Fatalf("GetSetting after update: %v", err)
			}
			if tt.wantCode == http.StatusOK {
				if after.Value != tt.value {
					t.Fatalf("persisted value=%q, want %q", after.Value, tt.value)
				}
				select {
				case <-restarted:
				case <-time.After(time.Second):
					t.Fatal("expected restart triggered")
				}
				return
			}
			if after.Value != before.Value {
				t.Fatalf("persisted value=%q, want unchanged %q", after.Value, before.Value)
			}
			select {
			case <-restarted:
				t.Fatal("rejected update triggered restart")
			default:
			}
		})
	}
}

func TestAdminCustomPricingSettingHotReloadsAndResets(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	t.Cleanup(func() { _ = util.InstallCustomModelPricing(nil) })
	server.configService = NewConfigService(store)
	if err := server.configService.LoadDefaults(context.Background()); err != nil {
		t.Fatalf("LoadDefaults failed: %v", err)
	}
	restarted := make(chan struct{}, 1)
	server.SetRestartFunc(func() { restarted <- struct{}{} })

	value := `{"custom-admin-model":{"input_price":2,"output_price":4}}`
	w := batchUpdateSetting(t, server, modelCustomPricingSettingKey, value)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "重启") {
		t.Fatalf("hot pricing update status=%d body=%s", w.Code, w.Body.String())
	}
	if got := util.CalculateCostDetailed("custom-admin-model", 1_000_000, 0, 0, 0, 0); got != 2 {
		t.Fatalf("hot pricing cost=%v, want 2", got)
	}
	persisted, err := store.GetSetting(context.Background(), modelCustomPricingSettingKey)
	if err != nil || persisted.Value != value {
		t.Fatalf("persisted custom pricing=%#v err=%v", persisted, err)
	}
	select {
	case <-restarted:
		t.Fatal("custom pricing update unexpectedly triggered restart")
	default:
	}

	invalid := `{"custom-admin-model":{"unknown":1}}`
	w = batchUpdateSetting(t, server, modelCustomPricingSettingKey, invalid)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid pricing status=%d body=%s", w.Code, w.Body.String())
	}
	if got := util.CalculateCostDetailed("custom-admin-model", 1_000_000, 0, 0, 0, 0); got != 2 {
		t.Fatalf("invalid update changed runtime price=%v, want 2", got)
	}

	// 前端“恢复默认值”就是把默认值写回去
	w = batchUpdateSetting(t, server, modelCustomPricingSettingKey, "{}")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "重启") {
		t.Fatalf("pricing reset status=%d body=%s", w.Code, w.Body.String())
	}
	if got := util.CalculateCostDetailed("custom-admin-model", 1_000_000, 0, 0, 0, 0); got != 0 {
		t.Fatalf("reset custom pricing cost=%v, want 0", got)
	}
}

func TestAdminCooldownBoundsUseFreshAtomicSnapshot(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	server.configService = NewConfigService(store)
	if err := server.configService.LoadDefaults(context.Background()); err != nil {
		t.Fatalf("LoadDefaults failed: %v", err)
	}
	if err := store.BatchUpdateSettings(context.Background(), map[string]string{
		cooldownMinSecondsSettingKey: "200",
		cooldownMaxSecondsSettingKey: "300",
	}); err != nil {
		t.Fatalf("seed cooldown bounds: %v", err)
	}

	restarted := make(chan struct{}, 2)
	server.SetRestartFunc(func() { restarted <- struct{}{} })

	w := batchUpdateSetting(t, server, cooldownMaxSecondsSettingKey, "199")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("single update status=%d, want %d body=%s", w.Code, http.StatusBadRequest, w.Body.String())
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/settings/batch", map[string]string{
		cooldownMinSecondsSettingKey: "250",
		cooldownMaxSecondsSettingKey: "250",
	}))
	server.AdminBatchUpdateSettings(c)
	if w.Code != http.StatusOK {
		t.Fatalf("batch update status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	for _, key := range []string{cooldownMinSecondsSettingKey, cooldownMaxSecondsSettingKey} {
		setting, err := store.GetSetting(context.Background(), key)
		if err != nil {
			t.Fatalf("GetSetting %s: %v", key, err)
		}
		if setting.Value != "250" {
			t.Fatalf("%s=%q, want 250", key, setting.Value)
		}
	}
}

func batchUpdateSetting(t *testing.T, server *Server, key, value string) *httptest.ResponseRecorder {
	t.Helper()
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/settings/batch", map[string]string{key: value}))
	server.AdminBatchUpdateSettings(c)
	return w
}

// newAdminSettingsTestServer 为每个子测试提供独立的 Store、配置缓存和重启信号，使子测试可并行。
func newAdminSettingsTestServer(t *testing.T) (*Server, storage.Store, <-chan struct{}) {
	t.Helper()
	server, store, cleanup := setupAdminTestServer(t)
	t.Cleanup(cleanup)

	server.configService = NewConfigService(store)
	if err := server.configService.LoadDefaults(context.Background()); err != nil {
		t.Fatalf("LoadDefaults failed: %v", err)
	}
	restartCh := make(chan struct{}, 10)
	server.SetRestartFunc(func() { restartCh <- struct{}{} })
	return server, store, restartCh
}

func assertNoRestart(t *testing.T, restartCh <-chan struct{}) {
	t.Helper()
	select {
	case <-restartCh:
		t.Fatal("unexpected restart triggered")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestAdminSettingsHandlers(t *testing.T) {
	t.Parallel()

	t.Run("AdminGetSetting_missing_key", func(t *testing.T) {
		t.Parallel()
		server, _, _ := newAdminSettingsTestServer(t)
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/settings/", nil))

		server.AdminGetSetting(c)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status=%d, want %d", w.Code, http.StatusBadRequest)
		}
	})

	t.Run("AdminGetSetting_not_found", func(t *testing.T) {
		t.Parallel()
		server, _, _ := newAdminSettingsTestServer(t)
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/settings/no_such_key", nil))
		c.Params = gin.Params{{Key: "key", Value: "no_such_key"}}

		server.AdminGetSetting(c)

		if w.Code != http.StatusNotFound {
			t.Fatalf("status=%d, want %d", w.Code, http.StatusNotFound)
		}
	})

	t.Run("AdminGetSetting_ok", func(t *testing.T) {
		t.Parallel()
		server, _, _ := newAdminSettingsTestServer(t)
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/settings/log_retention_days", nil))
		c.Params = gin.Params{{Key: "key", Value: "log_retention_days"}}

		server.AdminGetSetting(c)

		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d", w.Code, http.StatusOK)
		}

		resp := mustParseAPIResponse[*model.SystemSetting](t, w.Body.Bytes())
		if !resp.Success {
			t.Fatalf("success=false, error=%q", resp.Error)
		}
		if resp.Data == nil {
			t.Fatalf("data is nil, want SystemSetting")
		}
		if resp.Data.Key != "log_retention_days" {
			t.Fatalf("data.key=%v, want log_retention_days", resp.Data.Key)
		}
	})

	t.Run("AdminBatchUpdateSettings_rejects_duplicated_oauth_url_scheme", func(t *testing.T) {
		t.Parallel()
		server, store, _ := newAdminSettingsTestServer(t)
		w := batchUpdateSetting(t, server, "ANTIGRAVITY_URL", "https://https://antigravity.hz-dao.deno.net")

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusBadRequest, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "use https://antigravity.hz-dao.deno.net") {
			t.Fatalf("body=%s, want corrected URL", w.Body.String())
		}
		setting, err := store.GetSetting(context.Background(), "ANTIGRAVITY_URL")
		if err != nil {
			t.Fatalf("GetSetting() error = %v", err)
		}
		if setting.Value != "" {
			t.Fatalf("ANTIGRAVITY_URL=%q, want unchanged empty default", setting.Value)
		}
	})

	t.Run("AdminGetSetting_returns_latest_db_value_before_restart", func(t *testing.T) {
		t.Parallel()
		server, store, restartCh := newAdminSettingsTestServer(t)
		if err := store.UpdateSetting(context.Background(), "model_catalog_sync_interval_hours", "1"); err != nil {
			t.Fatalf("failed to seed setting in db: %v", err)
		}

		seed, err := store.GetSetting(context.Background(), "model_catalog_sync_interval_hours")
		if err != nil {
			t.Fatalf("failed to read seeded setting: %v", err)
		}
		seed.Value = "1"

		server.configService.mu.Lock()
		server.configService.cache["model_catalog_sync_interval_hours"] = seed
		server.configService.mu.Unlock()

		updateW := batchUpdateSetting(t, server, "model_catalog_sync_interval_hours", "0")

		if updateW.Code != http.StatusOK {
			t.Fatalf("update status=%d, want %d body=%s", updateW.Code, http.StatusOK, updateW.Body.String())
		}

		select {
		case <-restartCh:
		case <-time.After(1 * time.Second):
			t.Fatal("expected restart triggered")
		}

		getCtx, getW := newTestContext(t, newRequest(http.MethodGet, "/admin/settings/model_catalog_sync_interval_hours", nil))
		getCtx.Params = gin.Params{{Key: "key", Value: "model_catalog_sync_interval_hours"}}

		server.AdminGetSetting(getCtx)

		if getW.Code != http.StatusOK {
			t.Fatalf("get status=%d, want %d body=%s", getW.Code, http.StatusOK, getW.Body.String())
		}

		resp := mustParseAPIResponse[*model.SystemSetting](t, getW.Body.Bytes())
		if !resp.Success {
			t.Fatalf("success=false, error=%q", resp.Error)
		}
		if resp.Data == nil {
			t.Fatal("data is nil, want SystemSetting")
		}
		if resp.Data.Value != "0" {
			t.Fatalf("data.value=%q, want 0", resp.Data.Value)
		}
	})

	t.Run("AdminBatchUpdateSettings_multimodal_fallback_default_hot_clears_without_restart", func(t *testing.T) {
		t.Parallel()
		server, store, restartCh := newAdminSettingsTestServer(t)
		mapping := `{"gpt-text":"gpt-vision-reset"}`
		if err := store.UpdateSetting(context.Background(), modelMultimodalFallbackSettingKey, mapping); err != nil {
			t.Fatalf("seed multimodal fallback: %v", err)
		}
		server.setMultimodalFallbackModels(map[string]string{"gpt-text": "gpt-vision-reset"})

		w := batchUpdateSetting(t, server, modelMultimodalFallbackSettingKey, "{}")

		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "重启") {
			t.Fatalf("hot reset response must not claim restart: %s", w.Body.String())
		}
		if got := server.multimodalFallbackModel("gpt-text", true); got != "" {
			t.Fatalf("runtime fallback after reset=%q, want empty", got)
		}
		persisted, err := store.GetSetting(context.Background(), modelMultimodalFallbackSettingKey)
		if err != nil {
			t.Fatalf("GetSetting failed: %v", err)
		}
		if persisted.Value != "{}" {
			t.Fatalf("persisted mapping after reset=%q, want {}", persisted.Value)
		}
		assertNoRestart(t, restartCh)
	})

	t.Run("AdminBatchUpdateSettings_restarts_only_when_batch_has_restart_setting", func(t *testing.T) {
		t.Parallel()
		server, _, restartCh := newAdminSettingsTestServer(t)
		save := func(updates map[string]string) string {
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/settings/batch", updates))
			server.AdminBatchUpdateSettings(c)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			return w.Body.String()
		}

		hot := save(map[string]string{
			modelMultimodalFallbackSettingKey: `{"gpt-text":"gpt-vision"}`,
			reasoningAutoSettingKey:           `{"enabled":false}`,
		})
		if strings.Contains(hot, "重启") {
			t.Fatalf("hot-only batch claimed restart: %s", hot)
		}
		if got := server.multimodalFallbackModel("gpt-text", true); got != "gpt-vision" {
			t.Fatalf("runtime fallback=%q, want gpt-vision", got)
		}
		assertNoRestart(t, restartCh)

		mixed := save(map[string]string{reasoningAutoSettingKey: `{"enabled":false}`, "max_concurrency": "20"})
		if !strings.Contains(mixed, "重启") {
			t.Fatalf("mixed batch must announce restart: %s", mixed)
		}
		select {
		case <-restartCh:
		case <-time.After(time.Second):
			t.Fatal("mixed batch must restart")
		}
	})

	t.Run("AdminBatchUpdateSettings_empty_body_reject", func(t *testing.T) {
		t.Parallel()
		server, _, _ := newAdminSettingsTestServer(t)
		c, w := newTestContext(t, newJSONRequestBytes(http.MethodPost, "/admin/settings/batch", []byte(`{}`)))

		server.AdminBatchUpdateSettings(c)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status=%d, want %d", w.Code, http.StatusBadRequest)
		}
	})

	t.Run("AdminBatchUpdateSettings_unknown_key_reject", func(t *testing.T) {
		t.Parallel()
		server, _, _ := newAdminSettingsTestServer(t)
		c, w := newTestContext(t, newJSONRequestBytes(http.MethodPost, "/admin/settings/batch", []byte(`{"no_such_key":"1"}`)))

		server.AdminBatchUpdateSettings(c)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status=%d, want %d", w.Code, http.StatusBadRequest)
		}
	})

	t.Run("AdminBatchUpdateSettings_invalid_value_reject", func(t *testing.T) {
		t.Parallel()
		server, _, _ := newAdminSettingsTestServer(t)
		c, w := newTestContext(t, newJSONRequestBytes(http.MethodPost, "/admin/settings/batch", []byte(`{"log_retention_days":"0"}`)))

		server.AdminBatchUpdateSettings(c)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status=%d, want %d", w.Code, http.StatusBadRequest)
		}
	})

	t.Run("AdminBatchUpdateSettings_invalid_global_cooldown_rules_reject", func(t *testing.T) {
		t.Parallel()
		server, store, _ := newAdminSettingsTestServer(t)
		before, err := store.GetSetting(context.Background(), globalCooldownDetectionRulesSettingKey)
		if err != nil {
			t.Fatalf("GetSetting before update failed: %v", err)
		}
		invalidRules := `{"rules":[{"enabled":true,"name":"Broken","priority":0,"status_codes":[429],"scope":"channel","mode":"fixed","cooldown_seconds":0}]}`
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/settings/batch", map[string]string{
			globalCooldownDetectionRulesSettingKey: invalidRules,
		}))

		server.AdminBatchUpdateSettings(c)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusBadRequest, w.Body.String())
		}
		after, err := store.GetSetting(context.Background(), globalCooldownDetectionRulesSettingKey)
		if err != nil {
			t.Fatalf("GetSetting after update failed: %v", err)
		}
		if after.Value != before.Value {
			t.Fatalf("persisted value=%q, want unchanged %q", after.Value, before.Value)
		}
	})

	t.Run("AdminBatchUpdateSettings_invalid_multimodal_fallback_reject", func(t *testing.T) {
		t.Parallel()
		server, store, restartCh := newAdminSettingsTestServer(t)
		before, err := store.GetSetting(context.Background(), modelMultimodalFallbackSettingKey)
		if err != nil {
			t.Fatalf("GetSetting before update failed: %v", err)
		}
		server.setMultimodalFallbackModels(map[string]string{"existing-text": "existing-vision"})

		invalidMapping := `{"gpt-5.6-luna":"gpt-5.6-luna"}`
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/settings/batch", map[string]string{
			modelMultimodalFallbackSettingKey: invalidMapping,
		}))

		server.AdminBatchUpdateSettings(c)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusBadRequest, w.Body.String())
		}
		after, err := store.GetSetting(context.Background(), modelMultimodalFallbackSettingKey)
		if err != nil {
			t.Fatalf("GetSetting after update failed: %v", err)
		}
		if after.Value != before.Value {
			t.Fatalf("persisted value=%q, want unchanged %q", after.Value, before.Value)
		}
		if got := server.multimodalFallbackModel("existing-text", true); got != "existing-vision" {
			t.Fatalf("runtime fallback=%q, want unchanged existing-vision", got)
		}
		assertNoRestart(t, restartCh)
	})

	t.Run("AdminBatchUpdateSettings_multimodal_fallback_hot_reloads_without_restart", func(t *testing.T) {
		t.Parallel()
		server, store, restartCh := newAdminSettingsTestServer(t)
		mapping := `{"gpt-text":"gpt-vision-batch"}`
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/settings/batch", map[string]string{
			modelMultimodalFallbackSettingKey: mapping,
		}))

		server.AdminBatchUpdateSettings(c)

		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "重启") {
			t.Fatalf("hot batch response must not claim restart: %s", w.Body.String())
		}
		if got := server.multimodalFallbackModel("gpt-text", true); got != "gpt-vision-batch" {
			t.Fatalf("runtime fallback=%q, want gpt-vision-batch", got)
		}
		persisted, err := store.GetSetting(context.Background(), modelMultimodalFallbackSettingKey)
		if err != nil {
			t.Fatalf("GetSetting failed: %v", err)
		}
		if persisted.Value != mapping {
			t.Fatalf("persisted mapping=%q, want %q", persisted.Value, mapping)
		}
		assertNoRestart(t, restartCh)
	})

	t.Run("AdminBatchUpdateSettings_mixed_multimodal_update_still_restarts", func(t *testing.T) {
		t.Parallel()
		server, _, restartCh := newAdminSettingsTestServer(t)
		mapping := `{"gpt-text":"gpt-vision-mixed"}`
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/settings/batch", map[string]string{
			modelMultimodalFallbackSettingKey: mapping,
			"log_retention_days":              "21",
		}))

		server.AdminBatchUpdateSettings(c)

		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
		}
		if got := server.multimodalFallbackModel("gpt-text", true); got != "gpt-vision-mixed" {
			t.Fatalf("runtime fallback=%q, want gpt-vision-mixed", got)
		}
		select {
		case <-restartCh:
		case <-time.After(time.Second):
			t.Fatal("mixed settings update must trigger restart")
		}
	})

	t.Run("AdminBatchUpdateSettings_responses_websocket_zero_uses_defaults", func(t *testing.T) {
		t.Parallel()
		server, store, restartCh := newAdminSettingsTestServer(t)
		updates := map[string]string{
			responsesWebsocketMaxSessionsSetting:            "0",
			responsesWebsocketSessionTTLSetting:             "0",
			responsesWebsocketMaxTranscriptBytesSetting:     "0",
			responsesWebsocketMaxConnectionsSetting:         "0",
			responsesWebsocketMaxConnectionsPerTokenSetting: "0",
		}
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/settings/batch", updates))

		server.AdminBatchUpdateSettings(c)

		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
		}
		for key := range updates {
			setting, err := store.GetSetting(context.Background(), key)
			if err != nil {
				t.Fatalf("GetSetting %q: %v", key, err)
			}
			if setting.Value != "0" {
				t.Fatalf("setting %q value=%q, want 0", key, setting.Value)
			}
		}
		select {
		case <-restartCh:
		case <-time.After(time.Second):
			t.Fatal("expected restart triggered")
		}
	})

	t.Run("AdminBatchUpdateSettings_ok_triggers_restart", func(t *testing.T) {
		t.Parallel()
		server, _, restartCh := newAdminSettingsTestServer(t)
		c, w := newTestContext(t, newJSONRequestBytes(http.MethodPost, "/admin/settings/batch", []byte(`{"log_retention_days":"14","max_key_retries":"5"}`)))

		server.AdminBatchUpdateSettings(c)

		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		select {
		case <-restartCh:
		case <-time.After(1 * time.Second):
			t.Fatal("expected restart triggered")
		}
	})
}

func TestAdminInternalSettingsHiddenButPreserved(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()
	db := store.(*sqlstore.SQLStore)
	for key, value := range map[string]string{"TypeSafe_enabled": "true", "TypeSafe_api_key": "legacy-secret"} {
		if _, err := db.ExecContext(context.Background(),
			"INSERT INTO system_settings (key, value, value_type, description, default_value, updated_at) VALUES (?, ?, 'string', '', '', 1)",
			key, value); err != nil {
			t.Fatal(err)
		}
	}
	server.configService = NewConfigService(store)
	if err := server.configService.LoadDefaults(context.Background()); err != nil {
		t.Fatal(err)
	}
	privacyKey, err := store.GetSetting(context.Background(), config.PrivacyPlaceholderKeySettingKey)
	if err != nil {
		t.Fatal(err)
	}
	restartCh := make(chan struct{}, 1)
	server.SetRestartFunc(func() { restartCh <- struct{}{} })

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/settings", nil))
	server.AdminListSettings(c)
	if body := w.Body.String(); w.Code != http.StatusOK || strings.Contains(body, "TypeSafe") ||
		strings.Contains(body, privacyKey.Key) || strings.Contains(body, privacyKey.Value) {
		t.Fatalf("list exposes internal settings: status=%d body=%s", w.Code, body)
	}
	for _, key := range []string{"TypeSafe_enabled", "TypeSafe_api_key", privacyKey.Key} {
		c, w = newTestContext(t, newRequest(http.MethodGet, "/admin/settings/"+key, nil))
		c.Params = gin.Params{{Key: "key", Value: key}}
		server.AdminGetSetting(c)
		if w.Code != http.StatusNotFound {
			t.Fatalf("get %q status=%d body=%s", key, w.Code, w.Body.String())
		}
		if w := batchUpdateSetting(t, server, key, "false"); w.Code != http.StatusBadRequest {
			t.Fatalf("update %q status=%d body=%s", key, w.Code, w.Body.String())
		}
	}
	assertNoRestart(t, restartCh)

	enabled, err := store.GetSetting(context.Background(), "TypeSafe_enabled")
	if err != nil || enabled.Value != "true" {
		t.Fatalf("retired enabled row changed: %+v %v", enabled, err)
	}
	apiKey, err := store.GetSetting(context.Background(), "TypeSafe_api_key")
	if err != nil || apiKey.Value != "legacy-secret" {
		t.Fatalf("retired key row changed: %+v %v", apiKey, err)
	}
	if after, err := store.GetSetting(context.Background(), privacyKey.Key); err != nil || after.Value != privacyKey.Value {
		t.Fatalf("placeholder key changed: %+v %v", after, err)
	}
}

/**
 * @brief 判断配置按模型校验可用 System One 渠道，无渠道 ID 也能保存并热生效
 * @param t 测试上下文
 */
func TestReasoningAutoSettingsValidateModelAndPersist(t *testing.T) {
	t.Parallel()
	server := newInMemoryServer(t)
	ctx := context.Background()
	channel, err := server.store.CreateConfig(ctx, &model.Config{Name: "decision", Enabled: true, AuthType: model.AuthTypeSystemOne,
		URLs: model.ChannelURLs{{URL: "https://one.example"}}, ModelEntries: []model.ModelEntry{{Model: "jev-latest"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.store.CreateConfig(ctx, &model.Config{Name: "business", Enabled: true,
		URLs: model.ChannelURLs{{URL: "https://chat.example", Protocols: []string{"openai"}}}, ModelEntries: []model.ModelEntry{{Model: "gpt-5.5"}, {Model: "private-chat"}}}); err != nil {
		t.Fatal(err)
	}
	policy := `{"enabled":true,"decision_model":"jev-latest","business_models":["gpt-5.5"],"timeout_ms":2000}`
	w := batchUpdateSetting(t, server, reasoningAutoSettingKey, policy)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing credentials status=%d body=%s", w.Code, w.Body.String())
	}
	if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: channel.ID, KeyIndex: 0, APIKey: "decision-key"}}); err != nil {
		t.Fatal(err)
	}
	restarted := make(chan struct{}, 1)
	server.SetRestartFunc(func() { restarted <- struct{}{} })
	w = batchUpdateSetting(t, server, reasoningAutoSettingKey, policy)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "重启") {
		t.Fatalf("valid policy status=%d body=%s", w.Code, w.Body.String())
	}
	setting, err := server.store.GetSetting(ctx, reasoningAutoSettingKey)
	if err != nil || setting.Value != policy {
		t.Fatalf("persisted policy = %+v, error = %v", setting, err)
	}
	w = batchUpdateSetting(t, server, reasoningAutoSettingKey, strings.Replace(policy, `"gpt-5.5"`, `"gpt-6.2-sol"`, 1))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "no enabled chat channel") {
		t.Fatalf("missing business model status=%d body=%s", w.Code, w.Body.String())
	}
	// 渠道存在但等级目录未收录的模型无从判断，不能保存。
	w = batchUpdateSetting(t, server, reasoningAutoSettingKey, strings.Replace(policy, `"gpt-5.5"`, `"private-chat"`, 1))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "no known reasoning levels") {
		t.Fatalf("unknown reasoning levels status=%d body=%s", w.Code, w.Body.String())
	}
	for _, field := range []string{"enabled", "decision_model", "business_models", "timeout_ms"} {
		w = batchUpdateSetting(t, server, reasoningAutoSettingKey, fmt.Sprintf(`{"enabled":false,%q:null}`, field))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("null %s status=%d body=%s", field, w.Code, w.Body.String())
		}
		setting, err = server.store.GetSetting(ctx, reasoningAutoSettingKey)
		if err != nil || setting.Value != policy {
			t.Fatalf("null %s changed persisted policy: %+v, error=%v", field, setting, err)
		}
	}
	assertNoRestart(t, restarted)
	// 普通聊天渠道即使声明协议并配置 Key，也不能作为判断渠道。
	chat, err := server.store.CreateConfig(ctx, &model.Config{Name: "chat decision", Enabled: true,
		URLs: model.ChannelURLs{{URL: "https://chat.example", Protocols: []string{"openai"}}}, ModelEntries: []model.ModelEntry{{Model: "jev-latest"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: chat.ID, KeyIndex: 0, APIKey: "chat-key"}}); err != nil {
		t.Fatal(err)
	}
	channel.Enabled = false
	if _, err := server.store.UpdateConfig(ctx, channel.ID, channel); err != nil {
		t.Fatal(err)
	}
	w = batchUpdateSetting(t, server, reasoningAutoSettingKey, policy)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "System One") {
		t.Fatalf("chat decision status=%d body=%s", w.Code, w.Body.String())
	}
	// 原配置中的固定渠道失效时，同模型的其他决策渠道仍允许保存。
	backup, err := server.store.CreateConfig(ctx, &model.Config{Name: "backup decision", Enabled: true, AuthType: model.AuthTypeSystemOne,
		URLs: model.ChannelURLs{{URL: "https://backup.example"}}, ModelEntries: []model.ModelEntry{{Model: "jev-latest", RedirectModel: "jev-v2"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: backup.ID, KeyIndex: 0, APIKey: "backup-key", AllowedModels: []string{"other-model"}}}); err != nil {
		t.Fatal(err)
	}
	legacyPolicy := strings.Replace(policy, `"enabled":true`, fmt.Sprintf(`"enabled":true,"decision_channel_id":%d`, channel.ID), 1)
	w = batchUpdateSetting(t, server, reasoningAutoSettingKey, legacyPolicy)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unauthorized decision key status=%d body=%s", w.Code, w.Body.String())
	}
	if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: backup.ID, KeyIndex: 1, APIKey: "allowed-key"}}); err != nil {
		t.Fatal(err)
	}
	w = batchUpdateSetting(t, server, reasoningAutoSettingKey, legacyPolicy)
	if w.Code != http.StatusOK || server.reasoningAuto.Load().DecisionModel != "jev-latest" {
		t.Fatalf("legacy model policy status=%d body=%s", w.Code, w.Body.String())
	}

	cursor := newCursorOAuthChannel("cursor business", `{"type":"cursor","access_token":"session","api_key":"key",
		"effort_levels":{"native-cursor@1m":["low","xhigh"],"native-cursor-without-effort":[]}}`, []string{"cursor-alias", "gpt-5.6-sol"})
	cursor.ModelEntries[0].RedirectModel = "native-cursor@1m"
	cursor.ModelEntries[1].RedirectModel = "native-cursor-without-effort"
	if _, err := server.store.CreateConfig(ctx, cursor); err != nil {
		t.Fatal(err)
	}
	cursorPolicy := strings.Replace(policy, `"gpt-5.5"`, `"cursor-alias"`, 1)
	w = batchUpdateSetting(t, server, reasoningAutoSettingKey, cursorPolicy)
	if w.Code != http.StatusOK || !slices.Equal(server.reasoningAuto.Load().BusinessModels, []string{"cursor-alias"}) {
		t.Fatalf("Cursor alias policy status=%d body=%s", w.Code, w.Body.String())
	}
	w = batchUpdateSetting(t, server, reasoningAutoSettingKey, strings.Replace(policy, `"gpt-5.5"`, `"gpt-5.6-sol"`, 1))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "no known reasoning levels") {
		t.Fatalf("Cursor unsupported model policy status=%d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/admin/reasoning-auto/prompts", nil)
	server.HandleReasoningPrompts(c)
	var options struct {
		Data struct {
			BusinessModels []string `json:"business_models"`
		} `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &options)
	if w.Code != http.StatusOK || !slices.Equal(options.Data.BusinessModels, []string{"cursor-alias", "gpt-5.5"}) {
		t.Fatalf("Cursor business options status=%d body=%s", w.Code, w.Body.String())
	}
}

/**
 * @brief 管理端模板可固定选择或作为完整自定义快照保存并热更新，非法修改不覆盖原设置
 * @param t 测试上下文
 */
func TestReasoningPromptTemplatesAndSettings(t *testing.T) {
	t.Parallel()
	server := newInMemoryServer(t)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/admin/reasoning-auto/prompts", nil)
	server.HandleReasoningPrompts(c)
	var response struct {
		Success bool `json:"success"`
		Data    struct {
			Templates []struct {
				ID            string                `json:"id"`
				Name          string                `json:"name"`
				ModelPrefixes []string              `json:"model_prefixes"`
				Prompt        model.ReasoningPrompt `json:"prompt"`
			} `json:"templates"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || !response.Success || len(response.Data.Templates) != 6 {
		t.Fatalf("templates response=%s", w.Body.String())
	}
	restarted := make(chan struct{}, 1)
	server.SetRestartFunc(func() { restarted <- struct{}{} })
	foundVLLM := false
	for _, template := range response.Data.Templates {
		if len(template.ModelPrefixes) == 0 {
			t.Fatalf("missing matching rules for %s", template.ID)
		}
		isVLLM := template.ID == "vllm-sr"
		if isVLLM {
			foundVLLM = true
			if template.Name != "vllm-sr" || !slices.Equal(template.ModelPrefixes, []string{"vllm-sr/d3"}) {
				t.Fatalf("vllm-sr template display name=%q prefixes=%v", template.Name, template.ModelPrefixes)
			}
		}
		if template.ID == "subq" && (template.Name != "SubQ" || !slices.Equal(template.ModelPrefixes, []string{"subq-snap-1.3"})) {
			t.Fatalf("SubQ template display name=%q prefixes=%v", template.Name, template.ModelPrefixes)
		}
		if (template.Prompt.Depth != nil) != (template.ID == "jev" || isVLLM || template.ID == "subq" || template.ID == "openai") {
			t.Fatalf("unexpected question strategy for %s", template.ID)
		}
		template.Prompt.Instructions += "\nAdditional custom instruction."
		cfg := model.ReasoningAutoConfig{BusinessModels: []string{}, TimeoutMS: 2000, PromptTemplate: "custom", CustomPrompt: &template.Prompt}
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		w = batchUpdateSetting(t, server, reasoningAutoSettingKey, string(raw))
		if w.Code != http.StatusOK {
			t.Fatalf("save %s: %s", template.ID, w.Body.String())
		}
		setting, err := server.store.GetSetting(context.Background(), reasoningAutoSettingKey)
		if err != nil || setting.Value != string(raw) {
			t.Fatalf("custom prompt not persisted: %v", err)
		}
		if got := server.reasoningAuto.Load(); got.PromptTemplate != "custom" || got.CustomPrompt.Instructions != template.Prompt.Instructions {
			t.Fatal("custom prompt not hot reloaded")
		}
		cfg.CustomPrompt.Instructions = ""
		invalid, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		w = batchUpdateSetting(t, server, reasoningAutoSettingKey, string(invalid))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("invalid prompt accepted: %s", w.Body.String())
		}
		setting, err = server.store.GetSetting(context.Background(), reasoningAutoSettingKey)
		if err != nil || setting.Value != string(raw) {
			t.Fatal("invalid prompt overwrote persisted config")
		}
	}
	if !foundVLLM {
		t.Fatal("missing vllm-sr template")
	}
	for _, id := range []string{"vllm-sr", "subq"} {
		fixed := fmt.Sprintf(`{"enabled":false,"prompt_template":%q}`, id)
		w = batchUpdateSetting(t, server, reasoningAutoSettingKey, fixed)
		if w.Code != http.StatusOK || server.reasoningAuto.Load().PromptTemplate != id || server.reasoningAuto.Load().CustomPrompt != nil {
			t.Fatalf("fixed %s prompt not hot reloaded: %s", id, w.Body.String())
		}
		setting, err := server.store.GetSetting(context.Background(), reasoningAutoSettingKey)
		if err != nil || setting.Value != fixed {
			t.Fatalf("fixed %s prompt not persisted: %v", id, err)
		}
	}
	w = batchUpdateSetting(t, server, reasoningAutoSettingKey, `{"enabled":false}`)
	if w.Code != http.StatusOK || server.reasoningAuto.Load().CustomPrompt != nil {
		t.Fatal("restore automatic defaults failed")
	}
	assertNoRestart(t, restarted)
}

/**
 * @brief 自动模板预览与实际重定向和请求体模型规则一致，并保留跨渠道歧义；可选业务模型按等级目录过滤
 * @param t 测试上下文
 */
func TestReasoningPromptResolvedModelTemplates(t *testing.T) {
	t.Parallel()
	server := newInMemoryServer(t)
	for _, cfg := range []*model.Config{
		{Name: "redirect", Enabled: true, AuthType: model.AuthTypeSystemOne, ModelEntries: []model.ModelEntry{
			{Model: "judge", RedirectModel: "alias"}, {Model: "alias", RedirectModel: "gpt-6-luna"},
			{Model: "subq-alias", RedirectModel: "subq-snap-1.3"},
			{Model: "mixed", RedirectModel: "jev-latest"}, {Model: "disabled", RedirectModel: "jev-latest", Disabled: true},
		}},
		{Name: "override", Enabled: true, AuthType: model.AuthTypeSystemOne, ModelEntries: []model.ModelEntry{{Model: "override", RedirectModel: "jev-latest"}},
			CustomRequestRules: &model.CustomRequestRules{Body: []model.CustomBodyRule{{Action: "override", Path: "model", Value: json.RawMessage(`"gemini-decision-1"`)}}}},
		{Name: "other", Enabled: true, AuthType: model.AuthTypeSystemOne, ModelEntries: []model.ModelEntry{{Model: "mixed", RedirectModel: "decision-model"}, {Model: "gpt-6-luna"}}},
		{Name: "vllm", Enabled: true, AuthType: model.AuthTypeSystemOne, ModelEntries: []model.ModelEntry{
			{Model: "mixed", RedirectModel: "vllm-sr/d3"}, {Model: "vllm-alias", RedirectModel: "vllm-hop"}, {Model: "vllm-hop", RedirectModel: "vllm-sr/d3"},
		}},
		{Name: "disabled", Enabled: false, AuthType: model.AuthTypeSystemOne, ModelEntries: []model.ModelEntry{{Model: "judge", RedirectModel: "jev-latest"}}},
		{Name: "chat", Enabled: true, ModelEntries: []model.ModelEntry{{Model: "judge", RedirectModel: "gemini-decision-1"},
			{Model: "Moonshotai/Kimi-K3"}, {Model: "private-chat"}, {Model: "gpt-6.2-sol", Disabled: true}}},
		{Name: "chat copy", Enabled: true, ModelEntries: []model.ModelEntry{{Model: "gpt-5.5"}, {Model: "Moonshotai/Kimi-K3"}}},
		{Name: "chat disabled", Enabled: false, ModelEntries: []model.ModelEntry{{Model: "gpt-6.1-sol"}}},
	} {
		cfg.URLs = model.ChannelURLs{{URL: "https://decision.example"}}
		if _, err := server.store.CreateConfig(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/admin/reasoning-auto/prompts", nil)
	server.HandleReasoningPrompts(c)
	var response struct {
		Data struct {
			Models   map[string][]string `json:"model_templates"`
			Decision []string            `json:"decision_models"`
			Business []string            `json:"business_models"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	// 判断模型只来自启用决策渠道的启用行，跨渠道去重；聊天渠道同名模型不算。
	if wantDecision := []string{"alias", "gpt-6-luna", "judge", "mixed", "override", "subq-alias", "vllm-alias", "vllm-hop"}; !slices.Equal(response.Data.Decision, wantDecision) {
		t.Fatalf("decision models=%v, want %v", response.Data.Decision, wantDecision)
	}
	// 只列启用聊天渠道中等级目录可判断的模型；决策渠道、停用行与停用渠道不参与。
	if wantBusiness := []string{"Moonshotai/Kimi-K3", "gpt-5.5"}; !slices.Equal(response.Data.Business, wantBusiness) {
		t.Fatalf("business models=%v, want %v", response.Data.Business, wantBusiness)
	}
	want := map[string][]string{
		"judge": {"openai"}, "alias": {"openai"}, "override": {"gemini"}, "mixed": {"aliyun", "jev", "vllm-sr"}, "gpt-6-luna": {"openai"},
		"subq-alias": {"subq"}, "vllm-alias": {"vllm-sr"}, "vllm-hop": {"vllm-sr"},
	}
	if w.Code != http.StatusOK || len(response.Data.Models) != len(want) {
		t.Fatalf("model templates: %s", w.Body.String())
	}
	for name, templates := range want {
		if !slices.Equal(response.Data.Models[name], templates) {
			t.Fatalf("%s templates=%v, want %v", name, response.Data.Models[name], templates)
		}
	}
}

func TestPrivacySettingsHotReloadAndValidation(t *testing.T) {
	t.Parallel()
	server := newInMemoryServer(t)
	if server.privacyPolicy.Load().Enabled() {
		t.Fatal("privacy must default off")
	}
	restarted := make(chan struct{}, 1)
	server.SetRestartFunc(func() { restarted <- struct{}{} })
	const policy = `{"enabled":true,"personal":true,"words":["private-project"]}`
	w := batchUpdateSetting(t, server, privacySettingKey, policy)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "重启") {
		t.Fatalf("save: status=%d body=%s", w.Code, w.Body.String())
	}
	masked, err := privacy.NewEngine().Session("", server.privacyPolicy.Load()).MaskText("private-project mail alice@company.com")
	if err != nil || strings.Contains(masked, "private-project") || strings.Contains(masked, "alice@company.com") {
		t.Fatalf("policy not applied: %q, %v", masked, err)
	}
	for _, invalid := range []string{`null`, `{"enabled":null}`, `{"rules":[{"kind":"CUSTOM","regex":"("}]}`, `{"kinds":{"unknown":true}}`} {
		w = batchUpdateSetting(t, server, privacySettingKey, invalid)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("invalid policy accepted: status=%d body=%s", w.Code, w.Body.String())
		}
		setting, err := server.store.GetSetting(t.Context(), privacySettingKey)
		if err != nil || setting.Value != policy || !server.privacyPolicy.Load().Enabled() {
			t.Fatalf("rejected update changed policy: %+v err=%v", setting, err)
		}
	}
	w = batchUpdateSetting(t, server, privacySettingKey, "{}")
	if w.Code != http.StatusOK || server.privacyPolicy.Load().Enabled() {
		t.Fatalf("reset failed: status=%d body=%s", w.Code, w.Body.String())
	}
	assertNoRestart(t, restarted)
}

func TestPrivacyRedactionPreview(t *testing.T) {
	t.Parallel()
	server := newInMemoryServer(t)
	preview := func(body any) *httptest.ResponseRecorder {
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/privacy-redaction/preview", body))
		server.HandlePrivacyRedactionPreview(c)
		return w
	}

	// An unsaved, disabled draft still previews; the live setting stays off.
	draft := `{"enabled":false,"secrets":false,"rules":[{"kind":"RELAY","prefix":"relay_"}]}`
	w := preview(map[string]string{"config": draft, "text": "token relay_ABCDEF123456 here"})
	if w.Code != http.StatusOK {
		t.Fatalf("preview status=%d body=%s", w.Code, w.Body.String())
	}
	resp := mustParseAPIResponse[privacy.PreviewResult](t, w.Body.Bytes())
	if len(resp.Data.Hits) != 1 || resp.Data.Hits[0].Kind != "RELAY" || resp.Data.Hits[0].Value != "relay_ABCDEF123456" {
		t.Fatalf("unexpected hits: %+v", resp.Data.Hits)
	}
	if want := "token " + resp.Data.Hits[0].Placeholder + " here"; resp.Data.Masked != want {
		t.Fatalf("masked = %q, want %q", resp.Data.Masked, want)
	}
	if server.privacyPolicy.Load().Enabled() {
		t.Fatal("preview changed the live policy")
	}
	if hit := resp.Data.Hits[0]; hit.Source != "custom" || hit.RuleIndex == nil || *hit.RuleIndex != 0 {
		t.Fatalf("custom rule source missing: %+v", hit)
	}
	if resp.Data.Warnings == nil || len(resp.Data.Warnings) != 0 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("preview warnings/cache contract: %+v %v", resp.Data.Warnings, w.Header())
	}

	// Advisory warnings are available during empty-sample validation too. They
	// never reject a valid draft and refer to zero-based custom rule positions.
	w = preview(map[string]string{"config": `{"secrets":false,"rules":[{"prefix":"relay_"},{"regex":".+"},{"regex":"(?s).*(123).*"}]}`, "text": ""})
	if w.Code != http.StatusOK {
		t.Fatalf("broad rule was rejected: %s", w.Body.String())
	}
	warnings := mustParseAPIResponse[privacy.PreviewResult](t, w.Body.Bytes()).Data.Warnings
	if len(warnings) != 1 || warnings[0].RuleIndex != 1 || warnings[0].Code != "broad_pattern" {
		t.Fatalf("unexpected broad warnings: %+v", warnings)
	}

	// Provenance follows the same longest/first selection as production masking,
	// including capture groups, duplicate custom rules, words and allow entries.
	w = preview(map[string]string{
		"config": `{"enabled":false,"secrets":true,"words":["Project Falcon","relay_token123"],"allow":["relay_ALLOWED123"],"rules":[{"kind":"LABEL","regex":"label=(ABC[0-9]+)"},{"kind":"RELAY","prefix":"relay_"},{"kind":"LATER","prefix":"relay_"}]}`,
		"text":   "sk-proj-ABcDef012345678901234567890123456 Project Falcon label=ABC123 relay_token123 relay_ALLOWED123",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("source preview failed: %s", w.Body.String())
	}
	hits := mustParseAPIResponse[privacy.PreviewResult](t, w.Body.Bytes()).Data.Hits
	if len(hits) != 4 {
		t.Fatalf("unexpected source hits: %+v", hits)
	}
	for i, want := range []struct {
		source string
		index  int
	}{{"builtin", -1}, {"word", 0}, {"custom", 0}, {"custom", 1}} {
		hit := hits[i]
		if hit.Source != want.source || want.index < 0 && hit.RuleIndex != nil || want.index >= 0 && (hit.RuleIndex == nil || *hit.RuleIndex != want.index) {
			t.Fatalf("hit %d source: %+v, want %+v", i, hit, want)
		}
	}
	if hits[2].Value != "ABC123" || hits[3].Kind != "RELAY" {
		t.Fatalf("capture/priority mismatch: %+v", hits)
	}

	const secretRegex = "relay_[A-Z(" // invalid RE2; the error must not echo it
	for name, body := range map[string]any{
		"invalid config": map[string]string{"config": `{"rules":[{"kind":"RELAY","regex":"` + secretRegex + `"}]}`, "text": "x"},
		"oversized text": map[string]string{"config": "{}", "text": strings.Repeat("a", maxPrivacyPreviewTextBytes+1)},
		"malformed body": "not an object",
	} {
		w = preview(body)
		if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), secretRegex) {
			t.Fatalf("%s: status=%d body=%s", name, w.Code, w.Body.String())
		}
	}
}
