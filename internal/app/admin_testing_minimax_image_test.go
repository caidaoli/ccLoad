package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/model"

	"github.com/gin-gonic/gin"
)

func TestMiniMaxImageEndpoint(t *testing.T) {
	for _, entry := range []model.ChannelURL{
		{URL: "https://api.minimax.io/v1", Exact: true},
		{URL: "https://example.test/v1/image_generation", Exact: true},
		{URL: "https://api.minimax.io/v1/image_generation", Protocols: []string{"other"}},
		{URL: "https://api.minimax.io/chat"},
	} {
		if endpoint := miniMaxImageEndpoint(entry); endpoint != "" {
			t.Errorf("unexpected endpoint %q for %+v", endpoint, entry)
		}
	}
	for _, entry := range []model.ChannelURL{
		{URL: "https://api.minimaxi.com"},
		{URL: "https://api.minimaxi.com/v1/"},
		{URL: "https://api.minimaxi.com/v1/image_generation", Exact: true},
	} {
		if endpoint := miniMaxImageEndpoint(entry); endpoint != "https://api.minimaxi.com/v1/image_generation" {
			t.Errorf("incorrect endpoint %q for %+v", endpoint, entry)
		}
	}
}

/**
 * @brief 验证中国站点的 MiniMax 生图请求及成功检测日志。
 * @param t 测试上下文。
 */
func TestHandleChannelImageGeneration_MiniMax(t *testing.T) {
	srv := newInMemoryServer(t)
	ctx := t.Context()
	cfg, err := srv.store.CreateConfig(ctx, &model.Config{
		Name: "image generation", Enabled: true, Priority: 1,
		URLs:         model.ChannelURLs{{URL: "https://unrelated.test"}, {URL: "https://api.minimax.cn/v1"}},
		ModelEntries: []model.ModelEntry{{Model: "image-alias", RedirectModel: "image-01"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: cfg.ID, APIKey: "image-test"}}); err != nil {
		t.Fatal(err)
	}
	srv.client = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.String() != "https://api.minimax.cn/v1/image_generation" || req.Header.Get("Authorization") != "Bearer image-test" {
			t.Fatalf("unexpected upstream request to %s", req.URL)
		}
		var payload map[string]string
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if len(payload) != 3 || payload["model"] != "image-01" || payload["prompt"] != "A cat" || payload["response_format"] != "url" {
			t.Fatalf("unexpected payload: %v", payload)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"base_resp":{"status_code":0},"data":{"image_urls":["https://example.test/cat.png"]}}`)),
		}, nil
	})}
	req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", cfg.ID), map[string]any{
		"generation_api": imageGenerationAPIMiniMax,
		"model":          "image-alias",
		"prompt":         "A cat",
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(cfg.ID)}}
	srv.HandleChannelImageGeneration(c)
	response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if w.Code != http.StatusOK || response.Data["success"] != true {
		t.Fatalf("unexpected result: %s", w.Body.String())
	}
	images := response.Data["images"].([]any)
	if len(images) != 1 || images[0].(map[string]any)["url"] != "https://example.test/cat.png" {
		t.Fatalf("unexpected images: %v", images)
	}
	logs, err := srv.store.ListLogs(ctx, time.Time{}, 10, 0, &model.LogFilter{ChannelID: &cfg.ID, LogSource: model.LogSourceManualTest})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 {
		t.Fatalf("detection logs = %d, want 1", len(logs))
	}
	if logs[0].StatusCode != http.StatusOK || logs[0].Message != "图片生成成功" {
		t.Fatalf("detection log status = %d, message = %q", logs[0].StatusCode, logs[0].Message)
	}
}

/**
 * @brief 验证 MiniMax 业务错误的状态、URL 选路和 Key 冷却。
 * @param t 测试上下文。
 */
func TestHandleChannelImageGeneration_MiniMaxBusinessError(t *testing.T) {
	for _, tc := range []struct {
		name        string
		code        int
		message     string
		wireStatus  int
		wantStatus  int
		wantAction  string
		rulePattern string
	}{
		{"invalid params", 2013, "invalid params", http.StatusOK, http.StatusBadRequest, "client_error_no_cooldown", ""},
		{"invalid params with custom rule", 2013, "invalid params", http.StatusOK, http.StatusBadRequest, "key_cooldown_applied", "^invalid params$"},
		{"rejected input", 1026, "input rejected", http.StatusOK, http.StatusBadRequest, "client_error_no_cooldown", ""},
		{"invalid API key", 1004, "invalid api key", http.StatusOK, http.StatusUnauthorized, "key_cooldown_applied", ""},
		{"invalid API key encoding", 2049, "invalid api key encoding", http.StatusOK, http.StatusUnauthorized, "key_cooldown_applied", ""},
		{"request rate limit", 1002, "rate limit exceeded", http.StatusOK, http.StatusTooManyRequests, "key_cooldown_applied", ""},
		{"insufficient balance", 1008, "insufficient balance", http.StatusOK, http.StatusPaymentRequired, "key_cooldown_applied", ""},
		{"upstream HTTP status takes precedence", 2013, "invalid params", http.StatusUnauthorized, http.StatusUnauthorized, "key_cooldown_applied", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const primary = "https://api.minimax.io/v1"
			const backup = "https://api.minimaxi.com/v1"
			ctx := t.Context()
			srv := newInMemoryServer(t)
			channel := &model.Config{
				Name: "image business error", Enabled: true, Priority: 1,
				URLs:         model.ChannelURLs{{URL: primary}, {URL: backup}},
				ModelEntries: []model.ModelEntry{{Model: "image-01"}},
			}
			if tc.rulePattern != "" {
				channel.CooldownDetectionRules = &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
					Enabled: true, Name: "MiniMax parameter error", StatusCodes: []int{http.StatusOK}, MessagePattern: tc.rulePattern,
					Scope: model.CooldownScopeKey, Mode: model.CooldownModeFixed, CooldownSeconds: 60,
				}}}
			}
			cfg, err := srv.store.CreateConfig(ctx, channel)
			if err != nil {
				t.Fatal(err)
			}
			if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
				{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "image-test"},
				{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "image-spare"},
			}); err != nil {
				t.Fatal(err)
			}
			// 已探索的备用 URL 排在未探索的主 URL 之后。
			srv.urlSelector.RecordLatency(cfg.ID, backup, time.Millisecond)
			var attempts []string
			srv.client = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				attempts = append(attempts, req.URL.String())
				body := fmt.Sprintf(`{"base_resp":{"status_code":%d,"status_msg":%q}}`, tc.code, tc.message)
				return &http.Response{
					StatusCode: tc.wireStatus,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			})}
			req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", cfg.ID), map[string]any{
				"generation_api": imageGenerationAPIMiniMax,
				"key_index":      0,
				"model":          "image-01",
				"prompt":         "A cat",
			})
			c, w := newTestContext(t, req)
			c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(cfg.ID)}}
			srv.HandleChannelImageGeneration(c)

			response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
			if w.Code != http.StatusOK || response.Data["success"] != false || response.Data["error"] != tc.message ||
				response.Data["status_code"] != float64(tc.wantStatus) || response.Data["cooldown_action"] != tc.wantAction {
				t.Errorf("unexpected result: %s", w.Body.String())
			}
			if tc.wireStatus != tc.wantStatus && response.Data["upstream_status_code"] != float64(tc.wireStatus) {
				t.Errorf("upstream_status_code = %v, want %d", response.Data["upstream_status_code"], tc.wireStatus)
			}
			if len(attempts) != 1 || attempts[0] != primary+"/image_generation" {
				t.Errorf("unexpected upstream requests: %v", attempts)
			}
			if srv.urlSelector.IsCooledDown(cfg.ID, primary) || srv.urlSelector.IsCooledDown(cfg.ID, backup) {
				t.Error("MiniMax business error put a URL into cooldown")
			}
			stored, err := srv.store.GetConfig(ctx, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.IsCoolingDown(time.Now()) {
				t.Error("MiniMax business error put the channel into cooldown")
			}
			keys, err := srv.store.GetAPIKeys(ctx, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantKeyCooldown := tc.wantAction == "key_cooldown_applied"
			if len(keys) != 2 || keys[0].IsCoolingDown(time.Now()) != wantKeyCooldown || keys[1].IsCoolingDown(time.Now()) {
				t.Errorf("unexpected Key cooldowns, want tested Key cooling = %v and spare Key available", wantKeyCooldown)
			}
		})
	}
}

func TestMiniMaxImageError(t *testing.T) {
	result := map[string]any{}
	parseMiniMaxImageResponse(result, &http.Response{StatusCode: 200}, []byte(`{"base_resp":{"status_code":1001,"status_msg":"generation failed"},"data":{"image_urls":["unused"]}}`))
	if result["error"] != "generation failed" || result["images"] != nil {
		t.Fatalf("unexpected result: %v", result)
	}
}
