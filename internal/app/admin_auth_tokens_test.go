package app

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/storage"

	"github.com/gin-gonic/gin"
)

func TestAdminAPI_CreateAuthToken_Basic(t *testing.T) {
	server := newInMemoryServer(t)

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/auth-tokens", map[string]any{
		"description":              "Test Token",
		"allowed_channel_ids":      []int64{3, 5},
		"channel_restriction_mode": model.ChannelRestrictionModeDeny,
		"max_concurrency":          4,
	}))

	server.HandleCreateAuthToken(c)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}

	var response struct {
		Success bool `json:"success"`
		Data    struct {
			ID                     int64   `json:"id"`
			Token                  string  `json:"token"`
			AllowedChannelIDs      []int64 `json:"allowed_channel_ids"`
			ChannelRestrictionMode string  `json:"channel_restriction_mode"`
			MaxConcurrency         int     `json:"max_concurrency"`
		} `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &response)

	if !response.Success || len(response.Data.Token) == 0 {
		t.Error("Token creation failed")
	}
	if len(response.Data.AllowedChannelIDs) != 2 || response.Data.AllowedChannelIDs[0] != 3 || response.Data.AllowedChannelIDs[1] != 5 {
		t.Fatalf("allowed_channel_ids=%v, want [3 5]", response.Data.AllowedChannelIDs)
	}
	if response.Data.ChannelRestrictionMode != model.ChannelRestrictionModeDeny {
		t.Fatalf("channel_restriction_mode=%q, want deny", response.Data.ChannelRestrictionMode)
	}
	if response.Data.MaxConcurrency != 4 {
		t.Fatalf("max_concurrency=%d, want 4", response.Data.MaxConcurrency)
	}

	ctx := context.Background()
	stored, err := server.store.GetAuthToken(ctx, response.Data.ID)
	if err != nil {
		t.Fatalf("DB error: %v", err)
	}

	expectedHash := model.HashToken(response.Data.Token)
	if stored.Token != expectedHash {
		t.Error("Hash mismatch")
	}
	if len(stored.AllowedChannelIDs) != 2 || stored.AllowedChannelIDs[0] != 3 || stored.AllowedChannelIDs[1] != 5 {
		t.Fatalf("stored allowed_channel_ids=%v, want [3 5]", stored.AllowedChannelIDs)
	}
	if stored.ChannelRestrictionMode != model.ChannelRestrictionModeDeny {
		t.Fatalf("stored channel_restriction_mode=%q, want deny", stored.ChannelRestrictionMode)
	}
	if stored.MaxConcurrency != 4 {
		t.Fatalf("stored max_concurrency=%d, want 4", stored.MaxConcurrency)
	}
	if server.authService.IsChannelAllowed(expectedHash, 3) {
		t.Fatal("deny-listed channel should be rejected after ReloadAuthTokens")
	}
	if !server.authService.IsChannelAllowed(expectedHash, 7) {
		t.Fatal("channel outside deny list should be allowed after ReloadAuthTokens")
	}
}

func TestAdminAPI_CreateAuthToken_InvalidChannelRestrictionMode(t *testing.T) {
	server := newInMemoryServer(t)

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/auth-tokens", map[string]any{
		"description":              "Test Token",
		"channel_restriction_mode": "denyy",
	}))

	server.HandleCreateAuthToken(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusBadRequest, w.Body.String())
	}
}

/**
 * @brief 验证管理 API 对隐私模式的读写及已认证连接上的热更新。
 * @param t Go 测试上下文。
 */
func TestAdminAPI_AuthTokenPrivacyMode(t *testing.T) {
	server := newInMemoryServer(t)
	path := "/admin/auth-tokens"
	for _, invalid := range []any{"inherit", "ON", true, nil} {
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, path,
			map[string]any{"description": "invalid mode", "privacy_mode": invalid}))
		server.HandleCreateAuthToken(c)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("create with mode %v returned %d, want 400", invalid, w.Code)
		}
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, path, map[string]any{
		"description": "mode override", "privacy_mode": "on",
	}))
	server.HandleCreateAuthToken(c)
	if w.Code != http.StatusOK {
		t.Fatalf("create status=%d: %s", w.Code, w.Body.String())
	}
	var created struct {
		Data model.AuthToken `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &created)
	if created.Data.PrivacyMode != "on" {
		t.Fatalf("created privacy mode=%q, want on", created.Data.PrivacyMode)
	}

	router := gin.New()
	var wsContext *gin.Context
	router.GET("/v1/responses", server.authService.RequireAPIAuth(), func(c *gin.Context) {
		wsContext = c.Copy()
		c.Status(http.StatusNoContent)
	})
	handshake := newJSONRequest(t, http.MethodGet, "/v1/responses", nil)
	handshake.Header.Set("Authorization", "Bearer "+created.Data.Token)
	handshake.Header.Set("Connection", "Upgrade")
	handshake.Header.Set("Upgrade", "websocket")
	handshakeResponse := httptest.NewRecorder()
	router.ServeHTTP(handshakeResponse, handshake)
	if handshakeResponse.Code != http.StatusNoContent || wsContext == nil {
		t.Fatalf("handshake status=%d: %s", handshakeResponse.Code, handshakeResponse.Body.String())
	}
	if got := server.authService.tokenPrivacyModeFromGin(wsContext); got != "on" {
		t.Fatalf("initial authenticated mode=%q, want on", got)
	}

	id := strconv.FormatInt(created.Data.ID, 10)
	for _, update := range []struct {
		body map[string]any
		code int
		mode string
	}{
		{body: map[string]any{"description": "retain override"}, code: http.StatusOK, mode: "on"},
		{body: map[string]any{"privacy_mode": nil}, code: http.StatusBadRequest, mode: "on"},
		{body: map[string]any{"privacy_mode": "off"}, code: http.StatusOK, mode: "off"},
		{body: map[string]any{"privacy_mode": ""}, code: http.StatusOK, mode: ""},
	} {
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPut, path+"/"+id, update.body))
		c.AddParam("id", id)
		server.HandleUpdateAuthToken(c)
		if w.Code != update.code {
			t.Fatalf("update %v status=%d, want %d: %s", update.body, w.Code, update.code, w.Body.String())
		}
		if w.Code == http.StatusOK {
			var updated struct {
				Data struct {
					PrivacyMode *string `json:"privacy_mode"`
				} `json:"data"`
			}
			mustUnmarshalJSON(t, w.Body.Bytes(), &updated)
			if updated.Data.PrivacyMode == nil || *updated.Data.PrivacyMode != update.mode {
				t.Fatalf("update %v returned unexpected mode: %s", update.body, w.Body.String())
			}
		}
		if got, active := server.authService.activeTokenPrivacyMode(wsContext.GetString("token_hash")); !active || got != update.mode {
			t.Fatalf("next turn mode after update %v = %q, active=%t, want %q", update.body, got, active, update.mode)
		}
	}

	c, w = newTestContext(t, newJSONRequest(t, http.MethodGet, path, nil))
	server.HandleListAuthTokens(c)
	if w.Code != http.StatusOK {
		t.Fatalf("list status=%d: %s", w.Code, w.Body.String())
	}
	var listed struct {
		Data struct {
			Tokens []struct {
				PrivacyMode *string `json:"privacy_mode"`
			} `json:"tokens"`
		} `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &listed)
	if tokens := listed.Data.Tokens; len(tokens) != 1 || tokens[0].PrivacyMode == nil || *tokens[0].PrivacyMode != "" {
		t.Fatalf("list should include the default privacy mode: %s", w.Body.String())
	}
}

/**
 * @brief 验证令牌模型模式的管理 API、持久化与热更新契约。
 * @param t Go 测试上下文。
 */
func TestAdminAPI_AuthTokenModelRestriction(t *testing.T) {
	server := newInMemoryServer(t)
	path := "/admin/auth-tokens"
	for _, tc := range []struct {
		name string
		body map[string]any
		want string
	}{
		{name: "legacy whitelist", body: map[string]any{"description": "legacy", "allowed_models": []string{"GPT-4"}}, want: "allow"},
		{name: "blacklist", body: map[string]any{"description": "blocked", "allowed_models": []string{"GPT-4"}, "model_restriction_mode": "deny"}, want: "deny"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, path, tc.body))
			server.HandleCreateAuthToken(c)
			if w.Code != http.StatusOK {
				t.Fatalf("create status=%d, want 200: %s", w.Code, w.Body.String())
			}
			var created struct {
				Data struct {
					ID    int64  `json:"id"`
					Token string `json:"token"`
					Mode  string `json:"model_restriction_mode"`
				} `json:"data"`
			}
			mustUnmarshalJSON(t, w.Body.Bytes(), &created)
			if created.Data.Mode != tc.want {
				t.Fatalf("create mode=%q, want %q", created.Data.Mode, tc.want)
			}
			tokenHash := model.HashToken(created.Data.Token)
			if listed, unlisted := server.authService.IsModelAllowed(tokenHash, "gpt-4"), server.authService.IsModelAllowed(tokenHash, "other"); listed != (tc.want == "allow") || listed == unlisted {
				t.Fatalf("mode=%q allows listed=%v, unlisted=%v", tc.want, listed, unlisted)
			}

			id := strconv.FormatInt(created.Data.ID, 10)
			for _, update := range []struct {
				body map[string]any
				code int
				mode string
			}{
				{body: map[string]any{"description": "preserve the model scope"}, code: http.StatusOK, mode: tc.want},
				{body: map[string]any{"model_restriction_mode": "invalid"}, code: http.StatusBadRequest},
				{body: map[string]any{"allowed_models": []string{}, "model_restriction_mode": "deny"}, code: http.StatusOK, mode: "deny"},
			} {
				c, w := newTestContext(t, newJSONRequest(t, http.MethodPut, path+"/"+id, update.body))
				c.AddParam("id", id)
				server.HandleUpdateAuthToken(c)
				if w.Code != update.code {
					t.Fatalf("update %v status=%d, want %d: %s", update.body, w.Code, update.code, w.Body.String())
				}
				if update.code != http.StatusOK {
					continue
				}
				var updated struct {
					Data struct {
						Mode string `json:"model_restriction_mode"`
					} `json:"data"`
				}
				mustUnmarshalJSON(t, w.Body.Bytes(), &updated)
				if updated.Data.Mode != update.mode {
					t.Fatalf("update mode=%q, want %q", updated.Data.Mode, update.mode)
				}
			}
			if !server.authService.IsModelAllowed(tokenHash, "gpt-4") || !server.authService.IsModelAllowed(tokenHash, "other") {
				t.Fatal("empty deny list should allow all models")
			}
		})
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, path, map[string]any{"description": "invalid", "model_restriction_mode": "invalid"}))
	server.HandleCreateAuthToken(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid mode create status=%d, want 400: %s", w.Code, w.Body.String())
	}
}

func TestAdminAPI_CreateAuthToken_NegativeMaxConcurrency(t *testing.T) {
	server := newInMemoryServer(t)

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/auth-tokens", map[string]any{
		"description":     "Test Token",
		"max_concurrency": -1,
	}))

	server.HandleCreateAuthToken(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("Expected 400, got %d", w.Code)
	}
}

func TestAdminAPI_CreateAuthToken_CostLimitRequiresMaxConcurrency(t *testing.T) {
	server := newInMemoryServer(t)

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/auth-tokens", map[string]any{
		"description":    "limited token",
		"cost_limit_usd": 1.0,
	}))

	server.HandleCreateAuthToken(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusBadRequest, w.Body.String())
	}
}

func TestAdminAPI_CreateAuthToken_DailyLimitRequiresMaxConcurrency(t *testing.T) {
	server := newInMemoryServer(t)

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/auth-tokens", map[string]any{
		"description":          "daily limited token",
		"cost_daily_limit_usd": 1.0,
	}))

	server.HandleCreateAuthToken(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusBadRequest, w.Body.String())
	}
}

func TestAdminAPI_CreateAuthToken_PeriodCostLimits(t *testing.T) {
	server := newInMemoryServer(t)

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/auth-tokens", map[string]any{
		"description":            "period limited token",
		"cost_daily_limit_usd":   1.25,
		"cost_monthly_limit_usd": 8.5,
		"max_concurrency":        2,
	}))

	server.HandleCreateAuthToken(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	var response struct {
		Success bool `json:"success"`
		Data    struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &response)
	stored, err := server.store.GetAuthToken(context.Background(), response.Data.ID)
	if err != nil {
		t.Fatalf("GetAuthToken: %v", err)
	}
	if stored.CostDailyLimitMicroUSD != 1_250_000 {
		t.Fatalf("CostDailyLimitMicroUSD=%d, want 1250000", stored.CostDailyLimitMicroUSD)
	}
	if stored.CostMonthlyLimitMicroUSD != 8_500_000 {
		t.Fatalf("CostMonthlyLimitMicroUSD=%d, want 8500000", stored.CostMonthlyLimitMicroUSD)
	}
	if stored.MaxConcurrency != 2 {
		t.Fatalf("MaxConcurrency=%d, want 2", stored.MaxConcurrency)
	}
}

func TestAdminAPI_ListAuthTokens_ResponseShape(t *testing.T) {
	server := newInMemoryServer(t)

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/auth-tokens", nil))

	server.HandleListAuthTokens(c)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}

	type listResp struct {
		Tokens  []*model.AuthToken `json:"tokens"`
		IsToday bool               `json:"is_today"`
	}
	resp := mustParseAPIResponse[listResp](t, w.Body.Bytes())
	if !resp.Success {
		t.Fatalf("success=false, error=%q", resp.Error)
	}
	if resp.Data.Tokens == nil {
		t.Fatalf("tokens is null, want []")
	}
}

// --- HandleListAuthTokens 补充测试 ---

// authTokenListResponse 用于反序列化 HandleListAuthTokens 响应
type authTokenListResponse struct {
	Tokens          []*model.AuthToken `json:"tokens"`
	DurationSeconds float64            `json:"duration_seconds"`
	RPMStats        *model.RPMStats    `json:"rpm_stats"`
	IsToday         bool               `json:"is_today"`
}

// createTestToken 通过 store 直接创建测试 token 并返回
func createTestToken(t testing.TB, srv *Server, desc string) *model.AuthToken {
	t.Helper()
	ctx := context.Background()
	token := &model.AuthToken{
		Token:       model.HashToken("test-token-" + desc),
		Description: desc,
		IsActive:    true,
	}
	if err := srv.store.CreateAuthToken(ctx, token); err != nil {
		t.Fatalf("CreateAuthToken failed: %v", err)
	}
	return token
}

func TestHandleListAuthTokens_RangeToday(t *testing.T) {
	server := newInMemoryServer(t)
	token := createTestToken(t, server, "range-token")

	// 创建一条日志记录，使统计聚合有数据
	ctx := context.Background()
	now := time.Now()
	logEntry := &model.LogEntry{
		Time:         model.JSONTime{Time: now},
		Model:        "test-model",
		ChannelID:    1,
		StatusCode:   200,
		Duration:     0.5,
		AuthTokenID:  token.ID,
		InputTokens:  100,
		OutputTokens: 50,
		Cost:         0.01,
	}
	if err := server.store.AddLog(ctx, logEntry); err != nil {
		t.Fatalf("AddLog failed: %v", err)
	}

	req := newRequest(http.MethodGet, "/admin/auth-tokens?range=today", nil)
	c, w := newTestContext(t, req)
	server.HandleListAuthTokens(c)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d, body=%s", w.Code, w.Body.String())
	}

	resp := mustParseAPIResponse[authTokenListResponse](t, w.Body.Bytes())
	if !resp.Success {
		t.Fatalf("success=false, error=%q", resp.Error)
	}
	if !resp.Data.IsToday {
		t.Error("Expected IsToday=true for range=today")
	}
	if resp.Data.DurationSeconds < 1 {
		t.Errorf("Expected DurationSeconds >= 1, got %f", resp.Data.DurationSeconds)
	}
}

func TestHandleListAuthTokens_RangeWeek(t *testing.T) {
	server := newInMemoryServer(t)
	createTestToken(t, server, "week-token")

	req := newRequest(http.MethodGet, "/admin/auth-tokens?range=this_week", nil)
	c, w := newTestContext(t, req)
	server.HandleListAuthTokens(c)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}

	resp := mustParseAPIResponse[authTokenListResponse](t, w.Body.Bytes())
	if !resp.Success {
		t.Fatalf("success=false, error=%q", resp.Error)
	}
	// this_week 不是 today，所以 IsToday 应为 false
	if resp.Data.IsToday {
		t.Error("Expected IsToday=false for range=this_week")
	}
	if resp.Data.DurationSeconds < 1 {
		t.Errorf("Expected DurationSeconds >= 1, got %f", resp.Data.DurationSeconds)
	}
}

func TestHandleListAuthTokens_RangeAll_SkipsStats(t *testing.T) {
	server := newInMemoryServer(t)
	token := createTestToken(t, server, "all-token")

	if err := server.store.UpdateTokenStats(context.Background(), token.Token, model.TokenStatsSuccess, 1.0, false, 0, 10, 20, 0, 0, 0, 1.0, 0.25, time.Now()); err != nil {
		t.Fatalf("UpdateTokenStats failed: %v", err)
	}

	// range=all 应跳过统计聚合
	req := newRequest(http.MethodGet, "/admin/auth-tokens?range=all", nil)
	c, w := newTestContext(t, req)
	server.HandleListAuthTokens(c)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}

	resp := mustParseAPIResponse[authTokenListResponse](t, w.Body.Bytes())
	if !resp.Success {
		t.Fatalf("success=false, error=%q", resp.Error)
	}
	// range=all 时不执行统计分支
	if resp.Data.DurationSeconds != 0 {
		t.Errorf("Expected DurationSeconds=0 for range=all, got %f", resp.Data.DurationSeconds)
	}
	if resp.Data.IsToday {
		t.Error("Expected IsToday=false for range=all")
	}
	if len(resp.Data.Tokens) != 1 {
		t.Fatalf("Expected 1 token, got %d", len(resp.Data.Tokens))
	}
	got := resp.Data.Tokens[0]
	if math.Abs(got.TotalCostUSD-1.0) > 0.000001 {
		t.Fatalf("TotalCostUSD=%f, want 1.0", got.TotalCostUSD)
	}
	if math.Abs(got.EffectiveCostUSD-0.25) > 0.000001 {
		t.Fatalf("EffectiveCostUSD=%f, want 0.25", got.EffectiveCostUSD)
	}
}

func TestHandleListAuthTokens_StatsAggregation(t *testing.T) {
	server := newInMemoryServer(t)
	tokenA := createTestToken(t, server, "stats-a")
	tokenB := createTestToken(t, server, "stats-b")

	ctx := context.Background()
	now := time.Now()

	// 创建渠道供日志引用
	cfg := &model.Config{
		Name:         "test-ch",
		URLs:         model.ChannelURLs{{URL: "https://test.com"}},
		Priority:     100,
		ModelEntries: []model.ModelEntry{{Model: "test-model"}},
		Enabled:      true,
	}
	created, err := server.store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	// tokenA: 2 条成功日志
	for i := range 2 {
		entry := &model.LogEntry{
			Time:         model.JSONTime{Time: now.Add(-time.Duration(i) * time.Minute)},
			Model:        "test-model",
			ChannelID:    created.ID,
			StatusCode:   200,
			Duration:     0.3,
			AuthTokenID:  tokenA.ID,
			InputTokens:  100,
			OutputTokens: 50,
			Cost:         0.005,
		}
		if err := server.store.AddLog(ctx, entry); err != nil {
			t.Fatalf("AddLog failed: %v", err)
		}
	}

	// tokenB: 1 条成功 + 1 条失败
	entryOK := &model.LogEntry{
		Time:         model.JSONTime{Time: now.Add(-30 * time.Second)},
		Model:        "test-model",
		ChannelID:    created.ID,
		StatusCode:   200,
		Duration:     0.5,
		AuthTokenID:  tokenB.ID,
		InputTokens:  200,
		OutputTokens: 100,
		Cost:         0.01,
	}
	if err := server.store.AddLog(ctx, entryOK); err != nil {
		t.Fatalf("AddLog failed: %v", err)
	}
	entryFail := &model.LogEntry{
		Time:        model.JSONTime{Time: now.Add(-20 * time.Second)},
		Model:       "test-model",
		ChannelID:   created.ID,
		StatusCode:  500,
		Duration:    0.1,
		AuthTokenID: tokenB.ID,
	}
	if err := server.store.AddLog(ctx, entryFail); err != nil {
		t.Fatalf("AddLog failed: %v", err)
	}

	req := newRequest(http.MethodGet, "/admin/auth-tokens?range=today", nil)
	c, w := newTestContext(t, req)
	server.HandleListAuthTokens(c)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d, body=%s", w.Code, w.Body.String())
	}

	resp := mustParseAPIResponse[authTokenListResponse](t, w.Body.Bytes())
	if !resp.Success {
		t.Fatalf("success=false, error=%q", resp.Error)
	}

	// 验证统计数据已叠加到 token 上
	tokenMap := make(map[int64]*model.AuthToken)
	for _, t := range resp.Data.Tokens {
		tokenMap[t.ID] = t
	}

	if ta, ok := tokenMap[tokenA.ID]; ok {
		if ta.SuccessCount != 2 {
			t.Errorf("tokenA SuccessCount: expected 2, got %d", ta.SuccessCount)
		}
	} else {
		t.Error("tokenA not found in response")
	}

	if tb, ok := tokenMap[tokenB.ID]; ok {
		if tb.SuccessCount != 1 {
			t.Errorf("tokenB SuccessCount: expected 1, got %d", tb.SuccessCount)
		}
		if tb.FailureCount != 1 {
			t.Errorf("tokenB FailureCount: expected 1, got %d", tb.FailureCount)
		}
	} else {
		t.Error("tokenB not found in response")
	}
}

func TestHandleListAuthTokens_CustomFutureRangeFallsBackToCurrentDayStats(t *testing.T) {
	server := newInMemoryServer(t)
	token := createTestToken(t, server, "custom-future")

	ctx := context.Background()
	logEntry := &model.LogEntry{
		Time:         model.JSONTime{Time: time.Now()},
		Model:        "test-model",
		ChannelID:    1,
		StatusCode:   200,
		Duration:     0.5,
		AuthTokenID:  token.ID,
		InputTokens:  100,
		OutputTokens: 50,
		Cost:         0.01,
	}
	if err := server.store.AddLog(ctx, logEntry); err != nil {
		t.Fatalf("AddLog failed: %v", err)
	}

	start := time.Now().AddDate(0, 1, 0)
	end := start.Add(5 * 24 * time.Hour)
	req := newRequest(http.MethodGet, "/admin/auth-tokens?range=custom&start_time="+strconv.FormatInt(start.UnixMilli(), 10)+"&end_time="+strconv.FormatInt(end.UnixMilli(), 10), nil)
	c, w := newTestContext(t, req)
	server.HandleListAuthTokens(c)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d, body=%s", w.Code, w.Body.String())
	}

	resp := mustParseAPIResponse[authTokenListResponse](t, w.Body.Bytes())
	if !resp.Success {
		t.Fatalf("success=false, error=%q", resp.Error)
	}

	for _, tk := range resp.Data.Tokens {
		if tk.ID == token.ID {
			if tk.SuccessCount != 1 {
				t.Fatalf("SuccessCount=%d, want 1", tk.SuccessCount)
			}
			return
		}
	}
	t.Fatalf("token ID=%d not found in response", token.ID)
}

func TestHandleListAuthTokens_StatsZeroForNoData(t *testing.T) {
	server := newInMemoryServer(t)
	token := createTestToken(t, server, "zero-stats")

	// 有 range 参数但该 token 无日志，统计应清零
	req := newRequest(http.MethodGet, "/admin/auth-tokens?range=today", nil)
	c, w := newTestContext(t, req)
	server.HandleListAuthTokens(c)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200, got %d", w.Code)
	}

	resp := mustParseAPIResponse[authTokenListResponse](t, w.Body.Bytes())
	if !resp.Success {
		t.Fatalf("success=false, error=%q", resp.Error)
	}

	for _, tk := range resp.Data.Tokens {
		if tk.ID == token.ID {
			if tk.SuccessCount != 0 || tk.FailureCount != 0 {
				t.Errorf("Expected zero stats for token with no data, got success=%d failure=%d", tk.SuccessCount, tk.FailureCount)
			}
			if tk.PromptTokensTotal != 0 || tk.CompletionTokensTotal != 0 {
				t.Errorf("Expected zero token stats, got prompt=%d completion=%d", tk.PromptTokensTotal, tk.CompletionTokensTotal)
			}
			return
		}
	}
	t.Errorf("token ID=%d not found in response", token.ID)
}

type authTokenRangeStatsFailureStore struct {
	storage.Store
}

func (s *authTokenRangeStatsFailureStore) GetAuthTokenStatsInRange(context.Context, time.Time, time.Time) (map[int64]*model.AuthTokenRangeStats, error) {
	return nil, errors.New("forced range stats failure")
}

// 范围统计失败时不能返回累计统计：前端会把它当作所选范围的数据展示。
func TestHandleListAuthTokens_RangeStatsFailureReturnsError(t *testing.T) {
	server := newInMemoryServerWithCustomStore(t, func(s storage.Store) storage.Store {
		return &authTokenRangeStatsFailureStore{Store: s}
	})
	createTestToken(t, server, "range-failure")

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/auth-tokens?range=last_month", nil))
	server.HandleListAuthTokens(c)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("Expected 500, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleListAuthTokens_RollingRange(t *testing.T) {
	for _, tc := range []struct {
		rng     string
		seconds float64
		live    bool
	}{
		{"last_1h", 3600, true}, {"last_6h", 21600, true}, {"last_24h", 86400, true},
		{"last_week", 0, false}, {"last_month", 0, false},
	} {
		t.Run(tc.rng, func(t *testing.T) {
			server := newInMemoryServer(t)
			createTestToken(t, server, "rolling-token")
			req := newRequest(http.MethodGet, "/admin/auth-tokens?range="+tc.rng, nil)
			c, w := newTestContext(t, req)
			server.HandleListAuthTokens(c)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d, body=%s", w.Code, w.Body.String())
			}
			resp := mustParseAPIResponse[authTokenListResponse](t, w.Body.Bytes())
			if !resp.Success || resp.Data.IsToday != tc.live {
				t.Fatalf("unexpected response: %+v", resp)
			}
			if tc.seconds != 0 && resp.Data.DurationSeconds != tc.seconds {
				t.Fatalf("duration=%v, want %v", resp.Data.DurationSeconds, tc.seconds)
			}
		})
	}
}

func TestAdminAPI_AuthTokenRPMLimit(t *testing.T) {
	server := newInMemoryServer(t)
	for _, limit := range []int{15, -1} {
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/auth-tokens", map[string]any{
			"description": "RPM token", "rpm_limit": limit,
		}))
		server.HandleCreateAuthToken(c)
		if limit < 0 {
			if w.Code != http.StatusBadRequest {
				t.Fatalf("negative RPM create status=%d", w.Code)
			}
			continue
		}
		var response struct {
			Data struct {
				ID       int64 `json:"id"`
				RPMLimit int   `json:"rpm_limit"`
			} `json:"data"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &response)
		if w.Code != http.StatusOK || response.Data.RPMLimit != 15 {
			t.Fatalf("create status=%d body=%s", w.Code, w.Body.String())
		}
		for _, tc := range []struct {
			payload      map[string]any
			status, want int
		}{
			{map[string]any{"description": "keep RPM"}, http.StatusOK, 15},
			{map[string]any{"rpm_limit": -1}, http.StatusBadRequest, 15},
			{map[string]any{"rpm_limit": 0}, http.StatusOK, 0},
		} {
			c, w = newTestContext(t, newJSONRequest(t, http.MethodPut, "/admin/auth-tokens/1", tc.payload))
			c.Params = append(c.Params, struct{ Key, Value string }{Key: "id", Value: strconv.FormatInt(response.Data.ID, 10)})
			server.HandleUpdateAuthToken(c)
			if w.Code != tc.status {
				t.Fatalf("update status=%d body=%s", w.Code, w.Body.String())
			}
			got, err := server.store.GetAuthToken(context.Background(), response.Data.ID)
			if err != nil || got.RPMLimit != tc.want {
				t.Fatalf("stored token=%+v err=%v, want RPM %d", got, err, tc.want)
			}
		}
	}
}
