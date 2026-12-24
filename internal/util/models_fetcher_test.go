package util

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newTestModelsFetcherClient(fn roundTripFunc) *http.Client {
	return &http.Client{Transport: fn}
}

func newJSONResponse(status int, body string) *http.Response {
	resp := &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	resp.Header.Set("Content-Type", "application/json")
	return resp
}

// ============================================================
// 模型获取器工厂测试
// ============================================================

// ============================================================
// Anthropic 模型获取器测试
// ============================================================

/**
 * @brief 验证 Anthropic 模型目录请求与响应解析。
 * @param t 测试上下文
 */
func TestAnthropicModelsFetcher(t *testing.T) {
	responseBody, err := json.Marshal(map[string]any{
		"data": []map[string]any{
			{
				"id":           "claude-3-5-sonnet-20241022",
				"display_name": "Claude 3.5 Sonnet",
				"type":         "model",
				"created_at":   "2024-10-22T00:00:00Z",
			},
			{
				"id":           "claude-3-opus-20240229",
				"display_name": "Claude 3 Opus",
				"type":         "model",
				"created_at":   "2024-02-29T00:00:00Z",
			},
			{
				"id":           "claude-3-sonnet-20240229",
				"display_name": "Claude 3 Sonnet",
				"type":         "model",
				"created_at":   "2024-02-29T00:00:00Z",
			},
		},
		"has_more": false,
		"first_id": "claude-3-5-sonnet-20241022",
		"last_id":  "claude-3-sonnet-20240229",
	})
	if err != nil {
		t.Fatalf("marshal 响应失败: %v", err)
	}

	fetcher := &AnthropicModelsFetcher{
		client: newTestModelsFetcherClient(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/v1/models" {
				t.Fatalf("期望路径 /v1/models, 实际 %s", r.URL.Path)
			}
			if r.Header.Get("x-api-key") == "" {
				return newJSONResponse(http.StatusUnauthorized, `{"error":"missing x-api-key"}`), nil
			}
			if r.Header.Get("anthropic-version") == "" {
				return newJSONResponse(http.StatusBadRequest, `{"error":"missing anthropic-version"}`), nil
			}
			return newJSONResponse(http.StatusOK, string(responseBody)), nil
		}),
	}
	ctx := context.Background()

	models, err := fetcher.FetchModels(ctx, "https://anthropic.test", "test-api-key", nil)
	if err != nil {
		t.Fatalf("获取失败: %v", err)
	}

	if len(models) == 0 {
		t.Fatal("Anthropic应返回模型列表")
	}

	// 验证包含核心模型
	expectedModels := []string{
		"claude-3-5-sonnet-20241022",
		"claude-3-opus-20240229",
		"claude-3-sonnet-20240229",
	}

	if len(models) != len(expectedModels) {
		t.Errorf("期望 %d 个模型, 实际获取 %d 个", len(expectedModels), len(models))
	}

	for _, expected := range expectedModels {
		found := slices.Contains(models, expected)
		if !found {
			t.Errorf("未找到期望的模型: %s", expected)
		}
	}
}

/**
 * @brief 验证 Anthropic 模型目录按 last_id 游标读完全部分页。
 * @param t 测试上下文
 */
func TestAnthropicModelsFetcherFollowsPagination(t *testing.T) {
	var cursors []string
	fetcher := &AnthropicModelsFetcher{
		client: newTestModelsFetcherClient(func(r *http.Request) (*http.Response, error) {
			cursor := r.URL.Query().Get("after_id")
			cursors = append(cursors, cursor)
			switch cursor {
			case "":
				return newJSONResponse(http.StatusOK, `{"data":[{"id":"claude-a"},{"id":"claude-b"}],"has_more":true,"last_id":"claude-b"}`), nil
			case "claude-b":
				return newJSONResponse(http.StatusOK, `{"data":[{"id":"claude-c"}],"has_more":false,"last_id":"claude-c"}`), nil
			default:
				t.Fatalf("unexpected after_id %q", cursor)
				return nil, nil
			}
		}),
	}

	models, err := fetcher.FetchModels(context.Background(), "https://anthropic.test", "test-api-key", nil)
	if err != nil {
		t.Fatalf("获取失败: %v", err)
	}
	if want := []string{"claude-a", "claude-b", "claude-c"}; !slices.Equal(models, want) {
		t.Fatalf("models=%v, want %v (requests with after_id=%q)", models, want, cursors)
	}
}

/**
 * @brief 验证 Anthropic 分页游标缺失或重复时保留已读取的模型，不死循环。
 * @param t 测试上下文
 */
func TestAnthropicModelsFetcherStopsOnBadCursor(t *testing.T) {
	for name, body := range map[string]string{
		"missing last_id":  `{"data":[{"id":"claude-a"}],"has_more":true}`,
		"repeated last_id": `{"data":[{"id":"claude-a"}],"has_more":true,"last_id":"claude-a"}`,
	} {
		t.Run(name, func(t *testing.T) {
			requests := 0
			fetcher := &AnthropicModelsFetcher{
				client: newTestModelsFetcherClient(func(r *http.Request) (*http.Response, error) {
					requests++
					if requests > 5 {
						t.Fatal("pagination did not stop")
					}
					return newJSONResponse(http.StatusOK, body), nil
				}),
			}
			models, err := fetcher.FetchModels(context.Background(), "https://anthropic.test", "test-api-key", nil)
			if err != nil {
				t.Fatalf("获取失败: %v", err)
			}
			if !slices.Contains(models, "claude-a") {
				t.Fatalf("models=%v, want claude-a kept", models)
			}
		})
	}
}

// ============================================================
// OpenAI 模型获取器测试
// ============================================================

/**
 * @brief 验证 OpenAI 模型目录请求与响应解析。
 * @param t 测试上下文
 */
func TestOpenAIModelsFetcher(t *testing.T) {
	fetcher := &OpenAIModelsFetcher{
		client: newTestModelsFetcherClient(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/v1/models" {
				t.Fatalf("期望路径 /v1/models, 实际 %s", r.URL.Path)
			}
			if auth := r.Header.Get("Authorization"); auth != "Bearer test-key" {
				t.Fatalf("期望Authorization: Bearer test-key, 实际: %s", auth)
			}
			return newJSONResponse(http.StatusOK, `{
				"data": [
					{"id": "gpt-4o"},
					{"id": "gpt-4-turbo"},
					{"id": "gpt-3.5-turbo"}
				]
			}`), nil
		}),
	}
	ctx := context.Background()

	models, err := fetcher.FetchModels(ctx, "https://openai.test", "test-key", nil)
	if err != nil {
		t.Fatalf("获取失败: %v", err)
	}

	expectedCount := 3
	if len(models) != expectedCount {
		t.Errorf("期望 %d 个模型, 实际 %d 个", expectedCount, len(models))
	}

	// 验证模型ID
	expectedModels := map[string]bool{
		"gpt-4o":        true,
		"gpt-4-turbo":   true,
		"gpt-3.5-turbo": true,
	}

	for _, model := range models {
		if !expectedModels[model] {
			t.Errorf("意外的模型: %s", model)
		}
	}
}

/**
 * @brief 验证 System One 模型目录地址与响应解析。
 * @param t 测试上下文
 */
func TestSystemOneModelsFetcher(t *testing.T) {
	for _, tc := range []struct{ baseURL, wantPath string }{
		{"https://api.typesafe.test", "/v1/models"},
		{"https://api.typesafe.test/v1/", "/v1/models"},
		{"https://api.typesafe.test/proxy/v1", "/proxy/v1/models"},
	} {
		fetcher := NewModelsFetcher(ProtocolSystemOne, newTestModelsFetcherClient(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != tc.wantPath || r.Header.Get("Authorization") != "Bearer ts-key" {
				t.Fatalf("request = %s auth=%q, want %s", r.URL.Path, r.Header.Get("Authorization"), tc.wantPath)
			}
			return newJSONResponse(http.StatusOK, `{"models":[{"name":"jev-latest","description":"stable","release_date":"2026-01-01"},{"name":""},{"name":"jev-preview"}]}`), nil
		}))
		models, err := fetcher.FetchModels(context.Background(), tc.baseURL, "ts-key", nil)
		if err != nil || !reflect.DeepEqual(models, []string{"jev-latest", "jev-preview"}) {
			t.Fatalf("FetchModels(%s) = (%v, %v)", tc.baseURL, models, err)
		}
	}
}

/**
 * @brief 验证模型目录上游 HTTP 错误传播。
 * @param t 测试上下文
 */
func TestOpenAIModelsFetcher_APIError(t *testing.T) {
	fetcher := &OpenAIModelsFetcher{
		client: newTestModelsFetcherClient(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/v1/models" {
				t.Fatalf("期望路径 /v1/models, 实际 %s", r.URL.Path)
			}
			return newJSONResponse(http.StatusUnauthorized, `{"error": {"message": "Invalid API key"}}`), nil
		}),
	}
	ctx := context.Background()

	_, err := fetcher.FetchModels(ctx, "https://openai.test", "invalid-key", nil)
	if err == nil {
		t.Fatal("期望返回错误，但成功了")
	}

	// 验证错误信息包含状态码
	if !containsString(err.Error(), "401") {
		t.Errorf("错误信息应包含HTTP 401: %v", err)
	}
}

// ============================================================
// Gemini 模型获取器测试
// ============================================================

/**
 * @brief 验证 Gemini 模型目录请求与模型名称归一。
 * @param t 测试上下文
 */
func TestGeminiModelsFetcher(t *testing.T) {
	apiKey := "test+key&scope=models"
	fetcher := &GeminiModelsFetcher{
		client: newTestModelsFetcherClient(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/v1beta/models" {
				t.Fatalf("期望路径 /v1beta/models, 实际 %s", r.URL.Path)
			}
			if r.URL.RawQuery != "" {
				t.Fatalf("URL不应包含API key, 实际 query=%s", r.URL.RawQuery)
			}
			if got := r.Header.Get("X-Goog-Api-Key"); got != apiKey {
				t.Fatalf("X-Goog-Api-Key=%q, want %q", got, apiKey)
			}
			return newJSONResponse(http.StatusOK, `{
				"models": [
					{"name": "models/gemini-1.5-flash"},
					{"name": "models/gemini-1.5-pro"},
					{"name": "models/gemini-1.0-pro"}
				]
			}`), nil
		}),
	}
	ctx := context.Background()

	models, err := fetcher.FetchModels(ctx, "https://gemini.test", apiKey, nil)
	if err != nil {
		t.Fatalf("获取失败: %v", err)
	}

	expectedCount := 3
	if len(models) != expectedCount {
		t.Errorf("期望 %d 个模型, 实际 %d 个", expectedCount, len(models))
	}

	// 验证模型名称已去除"models/"前缀
	expectedModels := map[string]bool{
		"gemini-1.5-flash": true,
		"gemini-1.5-pro":   true,
		"gemini-1.0-pro":   true,
	}

	for _, model := range models {
		if !expectedModels[model] {
			t.Errorf("意外的模型: %s", model)
		}
		// 确保没有"models/"前缀
		if containsString(model, "models/") {
			t.Errorf("模型名称不应包含'models/'前缀: %s", model)
		}
	}
}

/**
 * @brief 验证 Gemini 模型目录按 nextPageToken 读完全部分页。
 * @param t 测试上下文
 */
func TestGeminiModelsFetcherFollowsPagination(t *testing.T) {
	var tokens []string
	fetcher := &GeminiModelsFetcher{
		client: newTestModelsFetcherClient(func(r *http.Request) (*http.Response, error) {
			token := r.URL.Query().Get("pageToken")
			tokens = append(tokens, token)
			if got := r.Header.Get("X-Goog-Api-Key"); got != "test-key" {
				t.Fatalf("X-Goog-Api-Key=%q", got)
			}
			switch token {
			case "":
				return newJSONResponse(http.StatusOK, `{"models":[{"name":"models/gemini-a"}],"nextPageToken":"page 2&x"}`), nil
			case "page 2&x":
				return newJSONResponse(http.StatusOK, `{"models":[{"name":"models/gemini-b"}]}`), nil
			default:
				t.Fatalf("unexpected pageToken %q", token)
				return nil, nil
			}
		}),
	}

	models, err := fetcher.FetchModels(context.Background(), "https://gemini.test", "test-key", nil)
	if err != nil {
		t.Fatalf("获取失败: %v", err)
	}
	if want := []string{"gemini-a", "gemini-b"}; !slices.Equal(models, want) {
		t.Fatalf("models=%v, want %v (requests with pageToken=%q)", models, want, tokens)
	}
}

/**
 * @brief 验证 Gemini 重复的 nextPageToken 不会死循环。
 * @param t 测试上下文
 */
func TestGeminiModelsFetcherStopsOnRepeatedToken(t *testing.T) {
	requests := 0
	fetcher := &GeminiModelsFetcher{
		client: newTestModelsFetcherClient(func(r *http.Request) (*http.Response, error) {
			requests++
			if requests > 5 {
				t.Fatal("pagination did not stop")
			}
			return newJSONResponse(http.StatusOK, `{"models":[{"name":"models/gemini-a"}],"nextPageToken":"same"}`), nil
		}),
	}
	models, err := fetcher.FetchModels(context.Background(), "https://gemini.test", "test-key", nil)
	if err != nil {
		t.Fatalf("获取失败: %v", err)
	}
	if !slices.Contains(models, "gemini-a") {
		t.Fatalf("models=%v, want gemini-a kept", models)
	}
}

/**
 * @brief 验证 Gemini 网络错误不泄露认证凭据。
 * @param t 测试上下文
 */
func TestGeminiModelsFetcherTransportErrorDoesNotLeakAPIKey(t *testing.T) {
	const apiKey = "gemini-secret-that-must-not-leak"
	fetcher := &GeminiModelsFetcher{
		client: newTestModelsFetcherClient(func(r *http.Request) (*http.Response, error) {
			return nil, context.DeadlineExceeded
		}),
	}

	_, err := fetcher.FetchModels(context.Background(), "https://gemini.test", apiKey, nil)
	if err == nil {
		t.Fatal("expected transport error")
	}
	if strings.Contains(err.Error(), apiKey) {
		t.Fatalf("错误信息泄漏 API key: %v", err)
	}
}

// 辅助函数
// ============================================================

func containsString(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(substr) == 0 ||
		(len(s) > 0 && len(substr) > 0 && findSubstring(s, substr)))
}

func findSubstring(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
