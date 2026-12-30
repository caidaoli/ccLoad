package app

import (
	"context"
	"net/http"
	"testing"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	"ccLoad/internal/version"
)

func TestAdminStats_PublicAndCooldownEndpoints(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()

	anth, err := store.CreateConfig(ctx, &model.Config{
		Name:         "anth",
		URLs:         model.ChannelURLs{{URL: "https://example.com"}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "m1"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig anthropic failed: %v", err)
	}
	oai, err := store.CreateConfig(ctx, &model.Config{
		Name:         "oai",
		URLs:         model.ChannelURLs{{URL: "https://example.com"}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "m1"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig openai failed: %v", err)
	}

	now := time.Now()
	logs := []*model.LogEntry{
		{
			Time:                     model.JSONTime{Time: now},
			Model:                    "m1",
			ChannelID:                anth.ID,
			ClientProtocol:           "anthropic",
			LogSource:                model.LogSourceProxy,
			StatusCode:               200,
			Message:                  "ok",
			Duration:                 0.1,
			IsStreaming:              true,
			FirstByteTime:            0.01,
			InputTokens:              10,
			OutputTokens:             20,
			CacheReadInputTokens:     3,
			Cache5mInputTokens:       1,
			Cache1hInputTokens:       2,
			CacheCreationInputTokens: 3, // 兼容字段：确保统计链路覆盖
			TrafficIn:                new(int64(1600)),
			TrafficOut:               new(int64(2120)),
			Cost:                     0.01,
		},
		{
			Time:                 model.JSONTime{Time: now},
			Model:                "m1",
			ChannelID:            oai.ID,
			ClientProtocol:       "openai",
			LogSource:            model.LogSourceProxy,
			StatusCode:           500,
			Message:              "fail",
			Duration:             0.2,
			IsStreaming:          false,
			InputTokens:          7,
			OutputTokens:         8,
			CacheReadInputTokens: 99, // openai 类型不应计入缓存统计
			Cost:                 0.02,
		},
		{
			Time:           model.JSONTime{Time: now},
			Model:          "m1",
			ChannelID:      anth.ID,
			ClientProtocol: "codex",
			LogSource:      model.LogSourceScheduledCheck,
			StatusCode:     200,
			Message:        "scheduled ok",
			Duration:       0.05,
			InputTokens:    50,
			OutputTokens:   60,
			Cost:           0.5,
		},
		{
			Time:           model.JSONTime{Time: now},
			Model:          "m1",
			ChannelID:      anth.ID,
			LogSource:      model.LogSourceProxy,
			ClientProtocol: "",
			StatusCode:     201,
			Message:        "legacy protocol unknown",
			Duration:       0.05,
			InputTokens:    5,
			OutputTokens:   6,
			Cost:           0.005,
		},
		{
			Time:           model.JSONTime{Time: now},
			Model:          "jev-latest",
			ChannelID:      anth.ID,
			LogSource:      model.LogSourceProxy,
			ClientProtocol: "system_one",
			StatusCode:     200,
			Duration:       0.05,
			InputTokens:    4,
			OutputTokens:   1,
		},
	}
	if err := store.BatchAddLogs(ctx, logs); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	t.Run("HandlePublicSummary", func(t *testing.T) {
		c, w := newTestContext(t, newRequest(http.MethodGet, "/public/summary?range=today", nil))

		server.HandlePublicSummary(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		var resp struct {
			Success bool `json:"success"`
			Data    struct {
				TotalRequests    int                                  `json:"total_requests"`
				SuccessRequests  int                                  `json:"success_requests"`
				ErrorRequests    int                                  `json:"error_requests"`
				ByClientProtocol map[string]model.ClientProtocolStats `json:"by_client_protocol"`
				ByAuthType       map[string]model.AuthTypeStats       `json:"by_auth_type"`
			} `json:"data"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		if !resp.Success {
			t.Fatalf("expected success=true, body=%s", w.Body.String())
		}
		if resp.Data.TotalRequests != 4 || resp.Data.SuccessRequests != 3 || resp.Data.ErrorRequests != 1 {
			t.Fatalf("unexpected totals: %+v", resp.Data)
		}
		if systemOne := resp.Data.ByClientProtocol["system_one"]; systemOne.TotalRequests != 1 || systemOne.TotalInputTokens != 4 {
			t.Fatalf("unexpected system_one summary: %+v", systemOne)
		}

		anthTS, ok := resp.Data.ByClientProtocol["anthropic"]
		if !ok {
			t.Fatalf("expected anthropic in by_client_protocol: %#v", resp.Data.ByClientProtocol)
		}
		if anthTS.TotalRequests != 1 || anthTS.SuccessRequests != 1 || anthTS.ErrorRequests != 0 {
			t.Fatalf("unexpected anthropic summary: %+v", anthTS)
		}
		if anthTS.TotalInputTokens != 10 || anthTS.TotalOutputTokens != 20 {
			t.Fatalf("unexpected anthropic tokens: %+v", anthTS)
		}
		if anthTS.TotalCacheReadTokens != 3 || anthTS.TotalCacheCreationTokens == 0 {
			t.Fatalf("unexpected anthropic cache: %+v", anthTS)
		}
		if anthTS.TrafficIn != nil || anthTS.TrafficOut != nil {
			t.Fatalf("public summary must not expose traffic: %+v", anthTS)
		}

		oaiTS, ok := resp.Data.ByClientProtocol["openai"]
		if !ok {
			t.Fatalf("expected openai in by_client_protocol: %#v", resp.Data.ByClientProtocol)
		}
		if oaiTS.TotalRequests != 1 || oaiTS.SuccessRequests != 0 || oaiTS.ErrorRequests != 1 {
			t.Fatalf("unexpected openai summary: %+v", oaiTS)
		}
		if oaiTS.TotalInputTokens != 7 || oaiTS.TotalOutputTokens != 8 {
			t.Fatalf("unexpected openai tokens: %+v", oaiTS)
		}
		if oaiTS.TotalCacheReadTokens != 99 {
			t.Fatalf("expected normalized openai cache tokens, got %+v", oaiTS)
		}
		if _, ok := resp.Data.ByClientProtocol[""]; ok {
			t.Fatalf("historical unknown protocol must not be exposed as a card: %#v", resp.Data.ByClientProtocol)
		}
		if _, ok := resp.Data.ByClientProtocol["codex"]; ok {
			t.Fatalf("scheduled checks must not enter client protocol cards: %#v", resp.Data.ByClientProtocol)
		}
		apiKeyTS, ok := resp.Data.ByAuthType[model.AuthTypeAPIKey]
		if !ok {
			t.Fatalf("expected api_key in by_auth_type: %#v", resp.Data.ByAuthType)
		}
		if apiKeyTS.TotalRequests != 4 || apiKeyTS.SuccessRequests != 3 || apiKeyTS.ErrorRequests != 1 {
			t.Fatalf("unexpected api_key summary: %+v", apiKeyTS)
		}
		if apiKeyTS.TrafficIn != nil || apiKeyTS.TrafficOut != nil {
			t.Fatalf("public summary must not expose traffic: %+v", apiKeyTS)
		}
	})

	t.Run("HandleDashboardSummary", func(t *testing.T) {
		c, w := newTestContext(t, newRequest(http.MethodGet, "/dashboard/summary?range=today", nil))
		c.Set(webIdentityContextKey, WebIdentity{Role: model.WebRoleAdmin})

		server.HandleDashboardSummary(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		var data struct {
			TotalRequests int                       `json:"total_requests"`
			ByModel       []model.ModelUsageStats   `json:"by_model"`
			ByChannel     []model.ChannelUsageStats `json:"by_channel"`
			RPMStats      *model.RPMStats           `json:"rpm_stats"`

			ByClientProtocol map[string]model.ClientProtocolStats `json:"by_client_protocol"`
			ByAuthType       map[string]model.AuthTypeStats       `json:"by_auth_type"`
		}
		mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &data)
		if data.TotalRequests != 4 || data.RPMStats != nil {
			t.Fatalf("unexpected dashboard summary: %+v", data)
		}
		// 模型与渠道汇总跨入口协议合并（含未知协议），定时检测不计入
		if len(data.ByModel) != 2 || data.ByModel[0].Model != "jev-latest" || data.ByModel[1].Model != "m1" {
			t.Fatalf("unexpected by_model: %+v", data.ByModel)
		}
		if m1 := data.ByModel[1]; m1.TotalRequests != 3 || m1.SuccessRequests != 2 || m1.ErrorRequests != 1 ||
			m1.TotalInputTokens != 22 || m1.TotalOutputTokens != 34 {
			t.Fatalf("unexpected m1 usage: %+v", m1)
		}
		if len(data.ByChannel) != 2 {
			t.Fatalf("unexpected by_channel: %+v", data.ByChannel)
		}
		anthUsage, oaiUsage := data.ByChannel[0], data.ByChannel[1]
		if anthUsage.ChannelID != anth.ID || anthUsage.ChannelName != "anth" || anthUsage.AuthType != model.AuthTypeAPIKey ||
			anthUsage.TotalRequests != 3 || anthUsage.TotalInputTokens != 19 {
			t.Fatalf("unexpected anth channel usage: %+v", anthUsage)
		}
		if oaiUsage.ChannelID != oai.ID || oaiUsage.TotalRequests != 1 || oaiUsage.ErrorRequests != 1 || oaiUsage.TotalCost != 0.02 {
			t.Fatalf("unexpected oai channel usage: %+v", oaiUsage)
		}
		for name, usage := range map[string]model.UsageTotals{
			"model":     data.ByModel[1].UsageTotals,
			"channel":   anthUsage.UsageTotals,
			"protocol":  data.ByClientProtocol["anthropic"].UsageTotals,
			"auth type": data.ByAuthType[model.AuthTypeAPIKey].UsageTotals,
		} {
			if usage.TrafficIn == nil || *usage.TrafficIn != 1600 || usage.TrafficOut == nil || *usage.TrafficOut != 2120 {
				t.Fatalf("unexpected %s traffic: in=%v out=%v", name, usage.TrafficIn, usage.TrafficOut)
			}
		}
		if oaiUsage.TrafficIn != nil || oaiUsage.TrafficOut != nil {
			t.Fatalf("unmetered channel must not report traffic: %+v", oaiUsage)
		}
	})

	t.Run("HandleGetProtocols", func(t *testing.T) {
		c, w := newTestContext(t, newRequest(http.MethodGet, "/public/protocols", nil))

		server.HandleGetProtocols(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d", w.Code, http.StatusOK)
		}

		// 验证缓存头（编译时常量，缓存24小时）
		if cc := w.Header().Get("Cache-Control"); cc != "public, max-age=86400" {
			t.Fatalf("Cache-Control=%q, want %q", cc, "public, max-age=86400")
		}

		var resp struct {
			Success bool                `json:"success"`
			Data    []protocol.Protocol `json:"data"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		if !resp.Success {
			t.Fatalf("unexpected protocols resp: %+v", resp)
		}
		want := protocol.AllProtocols()
		if len(resp.Data) != len(want) {
			t.Fatalf("protocols=%v, want %v", resp.Data, want)
		}
		for i, p := range want {
			if resp.Data[i] != p {
				t.Fatalf("protocols[%d]=%q, want %q", i, resp.Data[i], p)
			}
		}
	})

	t.Run("HandlePublicVersion", func(t *testing.T) {
		origVersion := version.Version
		t.Cleanup(func() { version.Version = origVersion })
		version.Version = "test-ver"

		c, w := newTestContext(t, newRequest(http.MethodGet, "/public/version", nil))

		server.HandlePublicVersion(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}

		// 验证缓存头（版本信息缓存5分钟）
		if cc := w.Header().Get("Cache-Control"); cc != "public, max-age=300" {
			t.Fatalf("Cache-Control=%q, want %q", cc, "public, max-age=300")
		}

		var resp struct {
			Success bool `json:"success"`
			Data    struct {
				Version string `json:"version"`
			} `json:"data"`
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
		if !resp.Success {
			t.Fatalf("expected success=true, body=%s", w.Body.String())
		}
		if resp.Data.Version != "test-ver" {
			t.Fatalf("version=%v, want %q", resp.Data.Version, "test-ver")
		}
	})
}

func TestHandlePublicSummary_AuthTypeCards(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	zai, err := store.CreateConfig(ctx, &model.Config{
		Name:            "zai-plan",
		URLs:            model.ChannelURLs{{URL: "https://zcode.z.ai/api/v1/ultra-zai/anthropic"}},
		Priority:        1,
		ModelEntries:    []model.ModelEntry{{Model: "glm-4.6"}},
		Enabled:         true,
		AuthType:        model.AuthTypeZAIOAuth,
		OAuthCredential: `{"type":"zai","api_key":"id.secret"}`,
	})
	if err != nil {
		t.Fatalf("CreateConfig zai failed: %v", err)
	}
	xai, err := store.CreateConfig(ctx, &model.Config{
		Name:            "grok-oauth",
		URLs:            model.ChannelURLs{{URL: "https://api.x.ai/v1"}},
		Priority:        1,
		ModelEntries:    []model.ModelEntry{{Model: "grok-4"}},
		Enabled:         true,
		AuthType:        model.AuthTypeXAIOAuth,
		OAuthCredential: `{"type":"xai","access_token":"at"}`,
	})
	if err != nil {
		t.Fatalf("CreateConfig xai failed: %v", err)
	}
	anthOAuth, err := store.CreateConfig(ctx, &model.Config{
		Name:            "claude-oauth",
		URLs:            model.ChannelURLs{{URL: "https://api.anthropic.com"}},
		Priority:        1,
		ModelEntries:    []model.ModelEntry{{Model: "claude-sonnet-4"}},
		Enabled:         true,
		AuthType:        model.AuthTypeAnthropicOAuth,
		OAuthCredential: `{"type":"anthropic","access_token":"at"}`,
	})
	if err != nil {
		t.Fatalf("CreateConfig anthropic oauth failed: %v", err)
	}

	now := time.Now()
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{
			Time:                     model.JSONTime{Time: now},
			Model:                    "glm-4.6",
			ChannelID:                zai.ID,
			ClientProtocol:           "anthropic",
			LogSource:                model.LogSourceProxy,
			StatusCode:               200,
			InputTokens:              11,
			OutputTokens:             22,
			CacheReadInputTokens:     4,
			CacheCreationInputTokens: 5,
			Cost:                     0.04,
			CostMultiplier:           2,
		},
		{
			Time:           model.JSONTime{Time: now},
			Model:          "glm-4.6",
			ChannelID:      zai.ID,
			ClientProtocol: "anthropic",
			LogSource:      model.LogSourceProxy,
			StatusCode:     500,
			InputTokens:    1,
			OutputTokens:   1,
			Cost:           0.01,
			CostMultiplier: 2,
		},
		{
			Time:                     model.JSONTime{Time: now},
			Model:                    "grok-4",
			ChannelID:                xai.ID,
			ClientProtocol:           "openai",
			LogSource:                model.LogSourceProxy,
			StatusCode:               200,
			InputTokens:              8,
			OutputTokens:             9,
			CacheReadInputTokens:     2,
			CacheCreationInputTokens: 3,
			Cost:                     0.02,
			CostMultiplier:           1,
		},
		{
			Time:           model.JSONTime{Time: now},
			Model:          "grok-4",
			ChannelID:      xai.ID,
			ClientProtocol: "openai",
			LogSource:      model.LogSourceScheduledCheck,
			StatusCode:     200,
			InputTokens:    100,
			Cost:           1,
			CostMultiplier: 1,
		},
		{
			Time:           model.JSONTime{Time: now},
			Model:          "claude-sonnet-4",
			ChannelID:      anthOAuth.ID,
			ClientProtocol: "anthropic",
			LogSource:      model.LogSourceProxy,
			StatusCode:     200,
			InputTokens:    7,
			OutputTokens:   7,
			Cost:           0.07,
			CostMultiplier: 1,
		},
	}); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	c, w := newTestContext(t, newRequest(http.MethodGet, "/public/summary?range=today", nil))
	server.HandlePublicSummary(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			ByClientProtocol map[string]model.ClientProtocolStats `json:"by_client_protocol"`
			ByAuthType       map[string]model.AuthTypeStats       `json:"by_auth_type"`
		} `json:"data"`
	}
	mustUnmarshalJSON(t, w.Body.Bytes(), &resp)
	if !resp.Success {
		t.Fatalf("expected success=true, body=%s", w.Body.String())
	}

	zaiTS, ok := resp.Data.ByAuthType[model.AuthTypeZAIOAuth]
	if !ok {
		t.Fatalf("expected zai_oauth in by_auth_type: %#v", resp.Data.ByAuthType)
	}
	if zaiTS.TotalRequests != 2 || zaiTS.SuccessRequests != 1 || zaiTS.ErrorRequests != 1 {
		t.Fatalf("unexpected zai summary: %+v", zaiTS)
	}
	if zaiTS.TotalInputTokens != 12 || zaiTS.TotalOutputTokens != 23 {
		t.Fatalf("unexpected zai tokens: %+v", zaiTS)
	}
	if zaiTS.TotalCacheReadTokens != 4 || zaiTS.TotalCacheCreationTokens != 5 {
		t.Fatalf("unexpected zai cache: %+v", zaiTS)
	}
	if zaiTS.TotalCost != 0.05 || zaiTS.EffectiveCost != 0.10 {
		t.Fatalf("unexpected zai cost: %+v", zaiTS)
	}

	grokTS, ok := resp.Data.ByAuthType[model.AuthTypeXAIOAuth]
	if !ok {
		t.Fatalf("expected xai_oauth in by_auth_type: %#v", resp.Data.ByAuthType)
	}
	if grokTS.TotalRequests != 1 || grokTS.SuccessRequests != 1 || grokTS.ErrorRequests != 0 {
		t.Fatalf("scheduled checks must not enter grok card: %+v", grokTS)
	}
	if grokTS.TotalInputTokens != 8 || grokTS.TotalCacheCreationTokens != 3 {
		t.Fatalf("unexpected grok tokens: %+v", grokTS)
	}

	anthOAuthTS, ok := resp.Data.ByAuthType[model.AuthTypeAnthropicOAuth]
	if !ok {
		t.Fatalf("expected anthropic_oauth in by_auth_type: %#v", resp.Data.ByAuthType)
	}
	if anthOAuthTS.TotalRequests != 1 || anthOAuthTS.SuccessRequests != 1 {
		t.Fatalf("unexpected anthropic oauth summary: %+v", anthOAuthTS)
	}
	if _, ok := resp.Data.ByAuthType[model.AuthTypeCursorOAuth]; ok {
		t.Fatalf("empty cursor_oauth must not appear as a card: %#v", resp.Data.ByAuthType)
	}
	if anthTS := resp.Data.ByClientProtocol["anthropic"]; anthTS.TotalRequests != 3 {
		t.Fatalf("zai + anthropic oauth client traffic should remain on the Claude Code card: %+v", anthTS)
	}
}
