package app

import (
	"testing"

	"ccLoad/internal/model"
)

/**
 * @brief 检测日志使用英文错误摘要，管理响应和上游文本保持原样。
 * @param t 当前测试上下文。
 */
func TestDetectionLogFromResult_ErrorMessages(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		message string
		body    string
		want    string
	}{
		{"网络请求失败: connection refused", "", "upstream request failed: connection refused"},
		{"渠道测试失败: 未找到可用URL", "", "channel test failed: no available channel URL"},
		{"渠道已达到并发限制", "", "channel concurrency limit reached"},
		{"URL 不支持当前协议 gemini", "", "URL does not support gemini"},
		{"上游返回错误", `{"error":{"message":"上游返回错误"}}`, "上游返回错误"},
	} {
		result := map[string]any{"success": false, "error": tc.message, "upstream_response_body": tc.body}
		entry := detectionLogFromResult(nil, model.LogSourceManualTest, "m", "m", channelTestKeySelection{}, "", "", result)
		if entry.Message != tc.want || result["error"] != tc.message {
			t.Errorf("source=%q log=%q, want %q", result["error"], entry.Message, tc.want)
		}
	}
}

func TestDetectionLogFromResult_AllowsNilConfig(t *testing.T) {
	t.Parallel()

	entry := detectionLogFromResult(nil, model.LogSourceManualTest, "request-model", "actual-model", channelTestKeySelection{apiKey: "sk-test"}, "127.0.0.1", "", map[string]any{
		"status_code":            200,
		"duration_ms":            int64(1500),
		"first_byte_duration_ms": int64(250),
		"client_protocol":        "openai",
		"upstream_protocol":      "anthropic",
		"cost_usd":               1.25,
		"message":                "ok",
	})

	if entry == nil {
		t.Fatal("expected non-nil log entry")
	}
	if entry.ChannelID != 0 {
		t.Fatalf("expected zero channel id for nil config, got %d", entry.ChannelID)
	}
	if entry.ActualModel != "actual-model" {
		t.Fatalf("expected actual model to be preserved, got %q", entry.ActualModel)
	}
	if entry.Message != "ok" {
		t.Fatalf("expected message to be preserved, got %q", entry.Message)
	}
	if entry.ClientProtocol != "openai" || entry.UpstreamProtocol != "anthropic" {
		t.Fatalf("protocols=%s->%s, want openai->anthropic", entry.ClientProtocol, entry.UpstreamProtocol)
	}
}

func TestDetectionLogFromResult_NormalizesOpenAIChatMixedUsage(t *testing.T) {
	t.Parallel()

	cfg := &model.Config{
		ID: 212,
	}
	entry := detectionLogFromResult(cfg, model.LogSourceManualTest, "mimo-v2.5", "", channelTestKeySelection{apiKey: "sk-test"}, "", "", map[string]any{
		"status_code": 200,
		"api_response": map[string]any{
			"usage": map[string]any{
				"prompt_tokens":     float64(1340),
				"completion_tokens": float64(357),
				"prompt_tokens_details": map[string]any{
					"cached_tokens": float64(24576),
				},
				"input_tokens":  float64(0),
				"output_tokens": float64(0),
			},
		},
		"message": "API测试成功",
	})

	if entry.InputTokens != 1340 {
		t.Fatalf("expected normalized input tokens 1340, got %d", entry.InputTokens)
	}
	if entry.OutputTokens != 357 {
		t.Fatalf("expected normalized output tokens 357, got %d", entry.OutputTokens)
	}
	if entry.CacheReadInputTokens != 24576 {
		t.Fatalf("expected cache read tokens 24576, got %d", entry.CacheReadInputTokens)
	}
}

func TestDetectionLogFromResult_UsesRequestThinkingEffort(t *testing.T) {
	t.Parallel()

	entry := detectionLogFromResult(nil, model.LogSourceManualTest, "gpt-5.5", "", channelTestKeySelection{apiKey: "sk-test"}, "", "High", map[string]any{
		"status_code": 200,
		"message":     "API测试成功",
	})

	if entry.ThinkingEffort != "high" {
		t.Fatalf("thinking_effort=%q, want high", entry.ThinkingEffort)
	}
}

func TestDetectionLogFromResult_UpstreamThinkingEffortOverridesRequest(t *testing.T) {
	t.Parallel()

	entry := detectionLogFromResult(nil, model.LogSourceManualChat, "gpt-5.5", "", channelTestKeySelection{apiKey: "sk-test"}, "", "low", map[string]any{
		"status_code": 200,
		"api_response": map[string]any{
			"response": map[string]any{
				"reasoning": map[string]any{
					"effort": "xhigh",
				},
			},
		},
		"message": "ok",
	})

	if entry.ThinkingEffort != "xhigh" {
		t.Fatalf("thinking_effort=%q, want xhigh", entry.ThinkingEffort)
	}
}
