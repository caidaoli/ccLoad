package util

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"
)

func assertClassifyError(t *testing.T, err error, wantStatus int, wantLevel ErrorLevel, wantRetry bool, reason string) {
	t.Helper()

	statusCode, errorLevel, shouldRetry := ClassifyError(err)
	if statusCode != wantStatus {
		t.Errorf("状态码错误: 期望 %d, 实际 %d (%s)", wantStatus, statusCode, reason)
	}
	if errorLevel != wantLevel {
		t.Errorf("错误级别错误: 期望 %v, 实际 %v (%s)", wantLevel, errorLevel, reason)
	}
	if shouldRetry != wantRetry {
		t.Errorf("重试标志错误: 期望 %v, 实际 %v (%s)", wantRetry, shouldRetry, reason)
	}

}

func TestClassifyXAIFreeUsageScope(t *testing.T) {
	t.Parallel()
	for _, status := range []int{429, 403, StatusSSEError} {
		for _, tc := range []struct {
			name  string
			body  string
			model string
		}{
			{"account", `{"code":"subscription:free-usage-exhausted","error":"You've used all the included free usage for now."}`, ""},
			{"named model", `{"code":"subscription:free-usage-exhausted","error":"You've used all the included free usage for model grok-4.6 for now."}`, "grok-4.6"},
			{"structured model", `{"error":{"code":"subscription:free-usage-exhausted","message":"Included free usage exhausted","model":"grok-4.7","reset_seconds":3600}}`, "grok-4.7"},
		} {
			t.Run(fmt.Sprintf("%d/%s", status, tc.name), func(t *testing.T) {
				before := time.Now()
				got := ClassifyHTTPResponseWithMeta(status, nil, []byte(tc.body))
				if tc.model == "" {
					if got.ModelScoped || !got.CredentialScoped || got.Level != ErrorLevelKey || !got.HasKeyCooldownUntil {
						t.Fatalf("account quota classification=%+v", got)
					}
				} else {
					if !got.ModelScoped || got.CredentialScoped || got.Model != tc.model || !got.HasModelCooldownUntil {
						t.Fatalf("model quota classification=%+v", got)
					}
					if tc.name == "structured model" && (got.ModelCooldownUntil.Before(before.Add(time.Hour-time.Second)) || got.ModelCooldownUntil.After(before.Add(time.Hour+time.Second))) {
						t.Fatalf("exact reset lost: %v", got.ModelCooldownUntil)
					}
				}
			})
		}
	}
}

func TestClassifyHTTPResponse(t *testing.T) {
	tests := []struct {
		name         string
		statusCode   int
		responseBody []byte
		expected     ErrorLevel
		reason       string
	}{
		// 401错误 - Key级场景（新设计：额度用尽先尝试其他Key）
		{
			name:         "401_quota_exhausted_chinese",
			statusCode:   401,
			responseBody: []byte(`{"error":{"message":"该令牌额度已用尽"}}`),
			expected:     ErrorLevelKey,
			reason:       "额度用尽可能只是单个Key问题，应先尝试其他Key",
		},
		{
			name:         "401_insufficient_quota",
			statusCode:   401,
			responseBody: []byte(`{"error":"insufficient_quota"}`),
			expected:     ErrorLevelKey,
			reason:       "insufficient_quota可能只是单个Key问题，应先尝试其他Key",
		},
		{
			name:         "401_balance_insufficient",
			statusCode:   401,
			responseBody: []byte(`{"error":"balance insufficient"}`),
			expected:     ErrorLevelKey,
			reason:       "余额不足可能只是单个Key问题，应先尝试其他Key",
		},

		// 401错误 - 渠道级场景（仅限账户级不可逆错误）
		{
			name:         "401_account_suspended",
			statusCode:   401,
			responseBody: []byte(`{"error":"account suspended"}`),
			expected:     ErrorLevelChannel,
			reason:       "账户暂停是账户级不可逆错误，应冷却整个渠道",
		},
		{
			name:         "401_account_disabled",
			statusCode:   401,
			responseBody: []byte(`{"error":"account disabled"}`),
			expected:     ErrorLevelChannel,
			reason:       "账户禁用是账户级不可逆错误，应冷却整个渠道",
		},

		// 401错误 - Key级场景
		{
			name:         "401_invalid_authentication",
			statusCode:   401,
			responseBody: []byte(`{"error":"invalid_authentication"}`),
			expected:     ErrorLevelKey,
			reason:       "认证失败应该仅冷却当前Key",
		},
		{
			name:         "401_token_expired",
			statusCode:   401,
			responseBody: []byte(`{"error":"token expired"}`),
			expected:     ErrorLevelKey,
			reason:       "Token过期应该仅冷却当前Key（与account expired区分）",
		},
		{
			name:         "401_unauthorized",
			statusCode:   401,
			responseBody: []byte(`{"error":"unauthorized"}`),
			expected:     ErrorLevelKey,
			reason:       "未授权应该仅冷却当前Key",
		},
		{
			name:         "401_empty_body",
			statusCode:   401,
			responseBody: []byte{},
			expected:     ErrorLevelKey,
			reason:       "无响应体默认为Key级错误",
		},

		// 403错误 - Key级场景（新设计：额度/限额类错误先尝试其他Key）
		{
			name:         "403_quota_exceeded_openai_style",
			statusCode:   403,
			responseBody: []byte(`{"error":{"type":"quota_exceeded","message":"Daily cost limit reached ($1)"},"details":{"dailyLimit":1,"currentUsage":1.09655195,"remaining":0}}`),
			expected:     ErrorLevelKey,
			reason:       "quota_exceeded可能只是单个Key问题，应先尝试其他Key",
		},
		{
			name:         "403_daily_limit_reached",
			statusCode:   403,
			responseBody: []byte(`{"error":"Daily cost limit reached ($10)"}`),
			expected:     ErrorLevelKey,
			reason:       "Daily limit可能只是单个Key问题，应先尝试其他Key",
		},
		{
			name:         "403_remaining_zero",
			statusCode:   403,
			responseBody: []byte(`{"details":{"remaining":0}}`),
			expected:     ErrorLevelKey,
			reason:       "remaining:0可能只是单个Key问题，应先尝试其他Key",
		},
		{
			name:         "403_quota_chinese",
			statusCode:   403,
			responseBody: []byte(`{"error":"余额不足，请充值"}`),
			expected:     ErrorLevelKey,
			reason:       "余额不足可能只是单个Key问题，应先尝试其他Key",
		},

		// 403错误 - 渠道级场景（仅限账户级不可逆错误）
		{
			name:         "403_service_disabled",
			statusCode:   403,
			responseBody: []byte(`{"error":"service disabled"}`),
			expected:     ErrorLevelChannel,
			reason:       "服务禁用是账户级不可逆错误，应冷却整个渠道",
		},

		// 403错误 - Key级场景
		{
			name:         "403_permission_denied",
			statusCode:   403,
			responseBody: []byte(`{"error":"permission denied"}`),
			expected:     ErrorLevelKey,
			reason:       "403 + permission denied应该仅冷却当前Key",
		},
		{
			name:         "403_forbidden",
			statusCode:   403,
			responseBody: []byte(`{"error":"forbidden"}`),
			expected:     ErrorLevelKey,
			reason:       "403 + forbidden应该仅冷却当前Key",
		},
		{
			name:         "403_empty_body",
			statusCode:   403,
			responseBody: []byte{},
			expected:     ErrorLevelKey,
			reason:       "403无响应体默认为Key级错误",
		},

		// 其他状态码（确保不影响现有逻辑）
		{
			name:         "404_not_found",
			statusCode:   404,
			responseBody: []byte(`{"error":"not found"}`),
			expected:     ErrorLevelChannel,
			reason:       "404非model_not_found应返回渠道级错误以触发切换",
		},
		{
			name:         "404_deployment_not_found",
			statusCode:   404,
			responseBody: []byte("404: Not Found (DEPLOYMENT_NOT_FOUND)\n\nThe requested deployment does not exist."),
			expected:     ErrorLevelChannel,
			reason:       "已下线部署不是模型错误，应切换URL或渠道",
		},
		{
			name:         "500_internal_error",
			statusCode:   500,
			responseBody: []byte(`{"error":"internal server error"}`),
			expected:     ErrorLevelChannel,
			reason:       "500应该冷却渠道",
		},
		{
			name:         "429_rate_limit",
			statusCode:   429,
			responseBody: []byte(`{"error":"rate limit exceeded"}`),
			expected:     ErrorLevelKey,
			reason:       "429应该冷却Key",
		},

		// 边界情况
		{
			name:         "401_case_insensitive",
			statusCode:   401,
			responseBody: []byte(`{"error":"Account SUSPENDED"}`),
			expected:     ErrorLevelChannel,
			reason:       "大小写不敏感匹配（account suspended）",
		},
		{
			name:         "401_mixed_case",
			statusCode:   401,
			responseBody: []byte(`{"error":"Account Disabled"}`),
			expected:     ErrorLevelChannel,
			reason:       "混合大小写应该正确识别（account disabled）",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ClassifyHTTPResponseWithMeta(tt.statusCode, nil, tt.responseBody).Level
			if result != tt.expected {
				t.Errorf("%s\n  期望: %v\n  实际: %v\n  原因: %s\n  响应体: %s",
					tt.name, tt.expected, result, tt.reason, string(tt.responseBody))
			}
		})
	}
}

/**
 * @brief 验证 Cloudflare 质询和浏览器签名拒绝的不同故障作用域。
 * @param t 测试上下文。
 */
func TestClassifyHTTPResponseCloudflare(t *testing.T) {
	const justAMoment = `<!DOCTYPE html><html><head><title>Just a moment...</title></head><body>Verifying you are human</body></html>`

	tests := []struct {
		name                  string
		status                int
		headers               map[string][]string
		body                  string
		expected              ErrorLevel
		expectedChannelReason string
		reason                string
	}{
		{
			name:                  "cf_mitigated_challenge_header",
			status:                http.StatusForbidden,
			headers:               map[string][]string{"cf-mitigated": {"challenge"}},
			body:                  "error code: 1010",
			expected:              ErrorLevelChannel,
			expectedChannelReason: "cloudflare_challenge",
			reason:                "显式质询头优先于正文的 1010 标识",
		},
		{
			name:                  "cf_mitigated_case_and_space_insensitive",
			status:                http.StatusForbidden,
			headers:               map[string][]string{"CF-Mitigated": {" Challenge "}},
			body:                  "",
			expected:              ErrorLevelChannel,
			expectedChannelReason: "cloudflare_challenge",
			reason:                "header 键名大小写与首尾空格不应影响判定（管理测试路径来自 JSON 反序列化）",
		},
		{
			name:                  "cf_mitigated_challenge_on_service_unavailable",
			status:                http.StatusServiceUnavailable,
			headers:               map[string][]string{"cf-mitigated": {"challenge"}},
			body:                  "<html>...</html>",
			expected:              ErrorLevelChannel,
			expectedChannelReason: "cloudflare_challenge",
			reason:                "503 质询同样与出口 IP/TLS 指纹相关，应按渠道级处理",
		},
		{
			name:                  "just_a_moment_body_without_header",
			status:                http.StatusForbidden,
			body:                  justAMoment,
			expected:              ErrorLevelChannel,
			expectedChannelReason: "cloudflare_challenge",
			reason:                "缺少响应头时应回退到正文关键字",
		},
		{
			name:                  "block_page_still_channel_level",
			status:                http.StatusForbidden,
			body:                  `<!DOCTYPE html><html><head><title>Attention Required! | Cloudflare</title></head><body><h1>Sorry, you have been blocked</h1><p>error code: 1010</p></body></html>`,
			expected:              ErrorLevelChannel,
			expectedChannelReason: "cloudflare_challenge",
			reason:                "封锁页共用同一判定函数，行为不应回归",
		},
		{
			name:     "cloudflare_1010_plain_text",
			status:   http.StatusForbidden,
			body:     "  Error Code: 1010\r\n",
			expected: ErrorLevelClient,
			reason:   "完整 1010 文本只终止当前请求",
		},
		{
			name:     "cloudflare_1010_structured_json",
			status:   http.StatusForbidden,
			body:     `{"title":"Error 1010: Access denied","status":403,"error_code":1010,"error_name":"browser_signature_banned","cloudflare_error":true,"retryable":false}`,
			expected: ErrorLevelClient,
			reason:   "Cloudflare 结构化 JSON 错误同样是边缘拦截",
		},
		{
			name:     "cloudflare_1010_nested_string_code",
			status:   http.StatusForbidden,
			body:     `{"errors":[{"cloudflare_error":true,"code":"1010"}]}`,
			expected: ErrorLevelClient,
			reason:   "中转包装后的 Cloudflare 错误仍应识别",
		},
		{
			name:     "browser_signature_banned_name_only",
			status:   http.StatusForbidden,
			body:     `{"error_name":"browser_signature_banned","detail":"blocked by Cloudflare"}`,
			expected: ErrorLevelClient,
			reason:   "error_name 是 1010 的权威标识",
		},
		{
			name:     "unrelated_json_code_1010_keeps_key_level",
			status:   http.StatusForbidden,
			body:     `{"error":{"code":1010,"message":"forbidden"}}`,
			expected: ErrorLevelKey,
			reason:   "非 Cloudflare 的业务错误码 1010 按普通 403 处理",
		},
		{
			name:     "plain_text_mentioning_1010_keeps_key_level",
			status:   http.StatusForbidden,
			body:     "permission denied: error code: 1010",
			expected: ErrorLevelKey,
			reason:   "普通文本中的局部匹配不算浏览器签名封禁",
		},
		{
			name:     "different_plain_text_error_code_keeps_key_level",
			status:   http.StatusForbidden,
			body:     "error code: 10100",
			expected: ErrorLevelKey,
			reason:   "只有完整的 1010 错误码才生效",
		},
		{
			name:     "cloudflare_1010_on_service_unavailable",
			status:   http.StatusServiceUnavailable,
			body:     "error code: 1010",
			expected: ErrorLevelChannel,
			reason:   "1010 文本只在 403 时归为请求级",
		},
		{
			name:     "json_message_mentioning_1010_keeps_key_level",
			status:   http.StatusForbidden,
			body:     `{"message":"error code: 1010"}`,
			expected: ErrorLevelKey,
			reason:   "JSON 正文只是提到 1010 不算边缘拦截",
		},
		{
			name:     "non_challenge_mitigated_value_keeps_key_level",
			status:   http.StatusForbidden,
			headers:  map[string][]string{"cf-mitigated": {"managed"}},
			body:     `{"error":"permission denied"}`,
			expected: ErrorLevelKey,
			reason:   "cf-mitigated 非 challenge 值不应升级为渠道级",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			classification := ClassifyHTTPResponseWithMeta(tt.status, tt.headers, []byte(tt.body))
			got := classification.Level
			if got != tt.expected {
				t.Errorf("%s\n  期望: %v\n  实际: %v\n  原因: %s",
					tt.name, tt.expected, got, tt.reason)
			}
			if classification.ChannelCooldownReason != tt.expectedChannelReason {
				t.Errorf("ChannelCooldownReason=%q, want %q", classification.ChannelCooldownReason, tt.expectedChannelReason)
			}
		})
	}
}

func TestClassifyHTTPStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		status int
		want   ErrorLevel
	}{
		{200, ErrorLevelNone},
		{201, ErrorLevelNone},
		{401, ErrorLevelKey},
		{402, ErrorLevelKey},
		{403, ErrorLevelKey},
		{405, ErrorLevelChannel},
		{406, ErrorLevelClient},
		{408, ErrorLevelChannel},
		{413, ErrorLevelKey},
		{418, ErrorLevelKey},
		{429, ErrorLevelKey},
		{444, ErrorLevelChannel},
		{451, ErrorLevelKey},
		{499, ErrorLevelChannel},
		{500, ErrorLevelChannel},
		{502, ErrorLevelChannel},
		{503, ErrorLevelChannel},
		{504, ErrorLevelChannel},
		{511, ErrorLevelChannel},
		{520, ErrorLevelChannel},
		{521, ErrorLevelChannel},
		{524, ErrorLevelChannel},
		{StatusQuotaExceeded, ErrorLevelKey},
		{StatusSSEError, ErrorLevelKey},
		{StatusFirstByteTimeout, ErrorLevelChannel},
		{StatusStreamIncomplete, ErrorLevelChannel},
	}
	for _, tt := range tests {
		t.Run(strconv.Itoa(tt.status), func(t *testing.T) {
			if got := ClassifyHTTPStatus(tt.status); got != tt.want {
				t.Errorf("ClassifyHTTPStatus(%d) = %v, want %v", tt.status, got, tt.want)
			}
		})
	}
}

func TestClassifyHTTPResponse_Upstream499IsModelScoped(t *testing.T) {
	classification := ClassifyHTTPResponseWithMeta(499, nil, []byte(`{"error":"client closed request"}`))
	if classification.Level != ErrorLevelChannel {
		t.Fatalf("Level=%v, want ErrorLevelChannel", classification.Level)
	}
	if !classification.ModelScoped {
		t.Fatal("upstream HTTP 499 must be model-scoped")
	}
}

func TestClassifyHTTPResponse_HTTP410ModelEOLIsModelScoped(t *testing.T) {
	classification := ClassifyHTTPResponseWithMeta(http.StatusGone, nil, []byte(`{
		"error": {
			"type": "bad_response_status_code",
			"message": "The model 'deepseek-ai/deepseek-v4-flash' has reached its end of life and is no longer available."
		}
	}`))
	if classification.Level != ErrorLevelChannel {
		t.Fatalf("Level=%v, want ErrorLevelChannel", classification.Level)
	}
	if !classification.ModelScoped {
		t.Fatal("HTTP 410 model EOL must be model-scoped")
	}

	generic := ClassifyHTTPResponseWithMeta(http.StatusGone, nil, []byte(`{"error":"resource is gone"}`))
	if generic.Level != ErrorLevelClient || generic.ModelScoped {
		t.Fatalf("generic HTTP 410 classification=%+v, want client-scoped", generic)
	}
}

// 测试context.Canceled与HTTP 499的区分
func TestClassifyError_ContextCanceled(t *testing.T) {
	tests := []struct {
		name           string
		err            error
		expectedStatus int
		expectedLevel  ErrorLevel
		expectedRetry  bool
		reason         string
	}{
		{
			name:           "context_canceled_from_client",
			err:            context.Canceled,
			expectedStatus: 499,
			expectedLevel:  ErrorLevelClient,
			expectedRetry:  false,
			reason:         "下游客户端取消请求（context.Canceled）应返回499+ErrorLevelClient，不重试",
		},
		{
			name:           "context_deadline_exceeded",
			err:            context.DeadlineExceeded,
			expectedStatus: 504,
			expectedLevel:  ErrorLevelChannel,
			expectedRetry:  true,
			reason:         "上游超时（context.DeadlineExceeded）应返回504+ErrorLevelChannel，可重试其他渠道",
		},
		{
			name:           "upstream_stream_timeout",
			err:            fmt.Errorf("stream canceled: %w", ErrUpstreamStreamTimeout),
			expectedStatus: StatusStreamIncomplete,
			expectedLevel:  ErrorLevelChannel,
			expectedRetry:  true,
			reason:         "上游流式总超时应记为599并允许切换渠道，不能误判为客户端取消",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertClassifyError(t, tt.err, tt.expectedStatus, tt.expectedLevel, tt.expectedRetry, tt.reason)
		})
	}
}

// 测试空响应错误分类
func TestClassifyError_EmptyResponse(t *testing.T) {
	tests := []struct {
		name           string
		err            error
		expectedStatus int
		expectedLevel  ErrorLevel
		expectedRetry  bool
		reason         string
	}{
		{
			name:           "empty_response_200_with_content_length_0",
			err:            errors.New("upstream returned empty response (200 OK with Content-Length: 0)"),
			expectedStatus: 502,
			expectedLevel:  ErrorLevelChannel,
			expectedRetry:  true,
			reason:         "200状态码但Content-Length=0应视为上游故障，触发渠道级重试",
		},
		{
			name:           "empty_response_uppercase",
			err:            errors.New("Upstream Returned Empty Response (200 OK with Content-Length: 0)"),
			expectedStatus: 502,
			expectedLevel:  ErrorLevelChannel,
			expectedRetry:  true,
			reason:         "大小写不敏感匹配",
		},
		{
			name:           "empty_response_sentinel_without_content_length",
			err:            fmt.Errorf("response probe failed: %w", ErrUpstreamEmptyResponse),
			expectedStatus: 502,
			expectedLevel:  ErrorLevelChannel,
			expectedRetry:  true,
			reason:         "无Content-Length的200空体也应视为上游故障，不能依赖错误文案",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertClassifyError(t, tt.err, tt.expectedStatus, tt.expectedLevel, tt.expectedRetry, tt.reason)
		})
	}
}

func TestClassifyError_InvalidUpstreamResponse(t *testing.T) {
	t.Parallel()

	assertClassifyError(
		t,
		fmt.Errorf("response validation failed: %w", ErrUpstreamInvalidResponse),
		http.StatusBadGateway,
		ErrorLevelChannel,
		true,
		"HTTP 2xx HTML 响应不是 API 成功，应按渠道故障重试",
	)
}

// 测试HTTP/2流错误分类
func TestClassifyError_HTTP2StreamErrors(t *testing.T) {
	tests := []struct {
		name           string
		err            error
		expectedStatus int
		expectedLevel  ErrorLevel
		expectedRetry  bool
		reason         string
	}{
		{
			name:           "http2_response_body_closed",
			err:            fmt.Errorf("http2: response body closed"),
			expectedStatus: 502, // Bad Gateway
			expectedLevel:  ErrorLevelChannel,
			expectedRetry:  true,
			reason:         "上游服务器主动关闭HTTP/2流，应触发渠道级重试",
		},
		{
			name:           "http2_stream_error_internal",
			err:            fmt.Errorf("stream error: stream ID 7; INTERNAL_ERROR"),
			expectedStatus: 502, // Bad Gateway
			expectedLevel:  ErrorLevelChannel,
			expectedRetry:  true,
			reason:         "HTTP/2 RST_STREAM INTERNAL_ERROR，上游服务异常",
		},
		{
			name:           "http2_stream_error_protocol",
			err:            fmt.Errorf("stream error: stream ID 3; PROTOCOL_ERROR"),
			expectedStatus: 502, // Bad Gateway
			expectedLevel:  ErrorLevelChannel,
			expectedRetry:  true,
			reason:         "HTTP/2协议错误，应切换渠道重试",
		},
		{
			name:           "http2_error_wrapped",
			err:            fmt.Errorf("failed to read response: http2: response body closed"),
			expectedStatus: 502, // Bad Gateway
			expectedLevel:  ErrorLevelChannel,
			expectedRetry:  true,
			reason:         "包装后的HTTP/2错误也应正确识别",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertClassifyError(t, tt.err, tt.expectedStatus, tt.expectedLevel, tt.expectedRetry, tt.reason)
		})
	}
}

func TestClassifyError_ConnectionResetAndBrokenPipe(t *testing.T) {
	tests := []struct {
		name           string
		err            error
		expectedStatus int
		expectedLevel  ErrorLevel
		expectedRetry  bool
		reason         string
	}{
		{
			name:           "broken_pipe_client_closed",
			err:            errors.New("write: broken pipe"),
			expectedStatus: 499,
			expectedLevel:  ErrorLevelClient,
			expectedRetry:  false,
			reason:         "下游写入断开不应重试",
		},
		{
			name:           "broken_pipe_upstream_closed",
			err:            &url.Error{Op: "Post", URL: "https://upstream.example", Err: errors.New("write: broken pipe")},
			expectedStatus: http.StatusBadGateway,
			expectedLevel:  ErrorLevelChannel,
			expectedRetry:  true,
			reason:         "出站传输断开应允许切换渠道",
		},
		{
			name:           "connection_reset_by_peer_upstream",
			err:            errors.New("read: connection reset by peer"),
			expectedStatus: 502,
			expectedLevel:  ErrorLevelChannel,
			expectedRetry:  true,
			reason:         "connection reset by peer 通常是上游断开，应按 502 进入健康度统计并允许切换渠道重试",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertClassifyError(t, tt.err, tt.expectedStatus, tt.expectedLevel, tt.expectedRetry, tt.reason)
		})
	}
}

func TestIsModelScopedNetworkError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "first byte timeout", err: ErrUpstreamFirstByteTimeout, want: true},
		{name: "stream timeout", err: ErrUpstreamStreamTimeout, want: true},
		{name: "empty response", err: ErrUpstreamEmptyResponse, want: true},
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: true},
		{name: "connection reset", err: errors.New("read: connection reset by peer"), want: true},
		{name: "http2 body closed", err: errors.New("http2: response body closed"), want: true},
		{name: "http2 stream error", err: errors.New("stream error: stream ID 7; INTERNAL_ERROR"), want: true},
		{name: "connection timeout", err: errors.New("upstream connection timeout"), want: true},
		{name: "connection refused", err: errors.New("connect: connection refused"), want: false},
		{name: "dns failure", err: errors.New("dial: no such host"), want: false},
		{name: "client canceled", err: context.Canceled, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsModelScopedNetworkError(tt.err); got != tt.want {
				t.Fatalf("IsModelScopedNetworkError(%v)=%v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// 测试429错误的智能分类
func TestClassifyRateLimitError(t *testing.T) {
	tests := []struct {
		name         string
		headers      map[string][]string
		responseBody []byte
		expected     ErrorLevel
		reason       string
	}{
		// Retry-After头测试
		{
			name: "retry_after_120_seconds",
			headers: map[string][]string{
				"Retry-After": {"120"},
			},
			responseBody: []byte(`{"error":"rate limit exceeded"}`),
			expected:     ErrorLevelChannel,
			reason:       "Retry-After > 60秒表示账户级或IP级限流，应冷却渠道",
		},
		{
			name: "retry_after_30_seconds",
			headers: map[string][]string{
				"Retry-After": {"30"},
			},
			responseBody: []byte(`{"error":"rate limit exceeded"}`),
			expected:     ErrorLevelKey,
			reason:       "Retry-After ≤ 60秒表示Key级限流，应冷却Key",
		},
		{
			name: "retry_after_60_seconds_boundary",
			headers: map[string][]string{
				"Retry-After": {"60"},
			},
			responseBody: []byte(`{"error":"rate limit exceeded"}`),
			expected:     ErrorLevelKey,
			reason:       "Retry-After = 60秒边界值，保守策略为Key级",
		},
		{
			name: "retry_after_http_date",
			headers: map[string][]string{
				"Retry-After": {"Wed, 29 Oct 2025 12:00:00 GMT"},
			},
			responseBody: []byte(`{"error":"rate limit exceeded"}`),
			expected:     ErrorLevelChannel,
			reason:       "HTTP日期格式通常表示长时间限流，应冷却渠道",
		},
		{
			name: "retry_after_invalid_format",
			headers: map[string][]string{
				"Retry-After": {"invalid"},
			},
			responseBody: []byte(`{"error":"rate limit exceeded"}`),
			expected:     ErrorLevelKey,
			reason:       "无效的Retry-After格式应默认为Key级",
		},

		// X-RateLimit-Scope头测试
		{
			name: "scope_global",
			headers: map[string][]string{
				"X-Ratelimit-Scope": {"global"},
			},
			responseBody: []byte(`{"error":"rate limit exceeded"}`),
			expected:     ErrorLevelChannel,
			reason:       "global scope表示全局限流，应冷却渠道",
		},
		{
			name: "scope_ip",
			headers: map[string][]string{
				"X-Ratelimit-Scope": {"ip"},
			},
			responseBody: []byte(`{"error":"rate limit exceeded"}`),
			expected:     ErrorLevelChannel,
			reason:       "IP scope表示IP级限流，应冷却渠道",
		},
		{
			name: "scope_account",
			headers: map[string][]string{
				"X-Ratelimit-Scope": {"account"},
			},
			responseBody: []byte(`{"error":"rate limit exceeded"}`),
			expected:     ErrorLevelChannel,
			reason:       "account scope表示账户级限流，应冷却渠道",
		},
		{
			name: "scope_user",
			headers: map[string][]string{
				"X-Ratelimit-Scope": {"user"},
			},
			responseBody: []byte(`{"error":"rate limit exceeded"}`),
			expected:     ErrorLevelKey,
			reason:       "user scope（非global/ip/account）应默认为Key级",
		},
		{
			name: "scope_case_insensitive",
			headers: map[string][]string{
				"X-Ratelimit-Scope": {"GLOBAL"},
			},
			responseBody: []byte(`{"error":"rate limit exceeded"}`),
			expected:     ErrorLevelChannel,
			reason:       "scope匹配应不区分大小写",
		},

		// 响应体错误描述测试
		{
			name:    "body_ip_rate_limit",
			headers: map[string][]string{},
			responseBody: []byte(`{
				"error": {
					"message": "IP rate limit exceeded",
					"type": "rate_limit_error"
				}
			}`),
			expected: ErrorLevelChannel,
			reason:   "响应体包含'ip rate limit'应冷却渠道",
		},
		{
			name:    "body_account_rate_limit",
			headers: map[string][]string{},
			responseBody: []byte(`{
				"error": {
					"message": "Account rate limit exceeded for organization"
				}
			}`),
			expected: ErrorLevelChannel,
			reason:   "响应体包含'account rate limit'应冷却渠道",
		},
		{
			name:    "body_global_rate_limit",
			headers: map[string][]string{},
			responseBody: []byte(`{
				"error": "Global rate limit has been exceeded"
			}`),
			expected: ErrorLevelChannel,
			reason:   "响应体包含'global rate limit'应冷却渠道",
		},
		{
			name:    "body_organization_limit",
			headers: map[string][]string{},
			responseBody: []byte(`{
				"error": "Organization limit reached"
			}`),
			expected: ErrorLevelChannel,
			reason:   "响应体包含'organization limit'应冷却渠道",
		},
		{
			name:    "body_case_insensitive",
			headers: map[string][]string{},
			responseBody: []byte(`{
				"error": "IP Rate Limit Exceeded"
			}`),
			expected: ErrorLevelChannel,
			reason:   "响应体匹配应不区分大小写",
		},

		// 默认Key级限流测试
		{
			name:    "default_key_level_no_special_indicators",
			headers: map[string][]string{},
			responseBody: []byte(`{
				"error": "Too many requests"
			}`),
			expected: ErrorLevelKey,
			reason:   "无特殊指示器时应默认为Key级",
		},
		{
			name:         "nil_headers",
			headers:      nil,
			responseBody: []byte(`{"error":"rate limit"}`),
			expected:     ErrorLevelKey,
			reason:       "nil headers应默认为Key级",
		},
		{
			name:         "empty_headers",
			headers:      map[string][]string{},
			responseBody: []byte(`{"error":"rate limit"}`),
			expected:     ErrorLevelKey,
			reason:       "空headers应默认为Key级",
		},
		{
			name:         "empty_response_body",
			headers:      map[string][]string{},
			responseBody: []byte{},
			expected:     ErrorLevelKey,
			reason:       "空响应体应默认为Key级",
		},
		{
			name:         "nil_response_body",
			headers:      map[string][]string{},
			responseBody: nil,
			expected:     ErrorLevelKey,
			reason:       "nil响应体应默认为Key级",
		},

		// 组合场景测试
		{
			name: "combined_retry_after_and_scope",
			headers: map[string][]string{
				"Retry-After":       {"30"}, // Key级指示器
				"X-Ratelimit-Scope": {"ip"}, // 渠道级指示器
			},
			responseBody: []byte(`{"error":"rate limit"}`),
			expected:     ErrorLevelChannel,
			reason:       "Retry-After检查优先于Scope，但>60秒判断优先",
		},
		{
			name: "combined_scope_and_body",
			headers: map[string][]string{
				"X-Ratelimit-Scope": {"user"}, // Key级指示器
			},
			responseBody: []byte(`{"error":"IP rate limit exceeded"}`), // 渠道级指示器
			expected:     ErrorLevelChannel,
			reason:       "响应体中的渠道级指示器应被识别",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			classification := ClassifyHTTPResponseWithMeta(429, tt.headers, tt.responseBody)
			if classification.Level != tt.expected {
				t.Errorf("%s\n  期望: %v\n  实际: %v\n  原因: %s",
					tt.name, tt.expected, classification.Level, tt.reason)
			}
			if !classification.ModelScoped {
				t.Errorf("%s: 429 must be model-scoped, classification=%+v", tt.name, classification)
			}
		})
	}
}

// TestClassifySSEError 测试SSE error事件分类
func TestParseRetryAfterSecondsCooldownUntil(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name            string
		message         string
		wantOK          bool
		wantDurationSec int
	}{
		{
			name:            "codex_rolling_spend_limit",
			message:         "Codex rolling spend limit exceeded. Used $20.03 in the last 3 hours, limit is $20.00. Please retry after 2196 seconds.",
			wantOK:          true,
			wantDurationSec: 2196,
		},
		{
			name:            "retry_after_60",
			message:         "Rate limited. Please retry after 60 seconds.",
			wantOK:          true,
			wantDurationSec: 60,
		},
		{
			name:            "retry_after_singular",
			message:         "Please retry after 1 second",
			wantOK:          true,
			wantDurationSec: 1,
		},
		{
			name:    "retry_in_not_matched",
			message: "Please retry in 59.4s",
			wantOK:  false,
		},
		{
			name:    "no_retry_keyword",
			message: "Rate limit exceeded",
			wantOK:  false,
		},
		{
			name:    "retry_after_zero",
			message: "Please retry after 0 seconds",
			wantOK:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			until, ok := parseRetryAfterSecondsCooldownUntil(tt.message, now)
			if ok != tt.wantOK {
				t.Fatalf("ok: 期望 %v, 实际 %v", tt.wantOK, ok)
			}
			if !ok {
				return
			}
			gotSec := int(until.Sub(now).Seconds())
			if gotSec != tt.wantDurationSec {
				t.Errorf("冷却秒数: 期望 %d, 实际 %d", tt.wantDurationSec, gotSec)
			}
		})
	}
}

func TestInferenceCapErrorCooldown(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name            string
		body            string
		wantLevel       ErrorLevel
		wantHasCooldown bool
		wantDurationMin int // 允许 ±1 分钟误差
		wantReason      string
	}{
		{
			name:            "deepseek_daily_limit_2h18m",
			body:            `{"error":{"code":"INFERENCE_CAP_ERROR","message":"Error 429: Daily free limit reached on model deepseek/deepseek-v4.1-flash. Try again in 2h 18m"}}`,
			wantLevel:       ErrorLevelKey,
			wantHasCooldown: true,
			wantDurationMin: 138,
			wantReason:      "INFERENCE_CAP_ERROR",
		},
		{
			name:            "try_again_hours_only",
			body:            `{"error":{"code":"INFERENCE_CAP_ERROR","message":"Limit reached. Try again in 3h"}}`,
			wantLevel:       ErrorLevelKey,
			wantHasCooldown: true,
			wantDurationMin: 180,
			wantReason:      "INFERENCE_CAP_ERROR",
		},
		{
			name:            "try_again_minutes_only",
			body:            `{"error":{"code":"INFERENCE_CAP_ERROR","message":"Try again in 45m"}}`,
			wantLevel:       ErrorLevelKey,
			wantHasCooldown: true,
			wantDurationMin: 45,
			wantReason:      "INFERENCE_CAP_ERROR",
		},
		{
			name:            "try_again_fractional_hours",
			body:            `{"error":{"code":"INFERENCE_CAP_ERROR","message":"Try again in 1.5h"}}`,
			wantLevel:       ErrorLevelKey,
			wantHasCooldown: true,
			wantDurationMin: 90,
			wantReason:      "INFERENCE_CAP_ERROR",
		},
		{
			name:            "try_again_unit_words",
			body:            `{"error":{"code":"INFERENCE_CAP_ERROR","message":"Try again in 2 hours and 5 minutes."}}`,
			wantLevel:       ErrorLevelKey,
			wantHasCooldown: true,
			wantDurationMin: 125,
			wantReason:      "INFERENCE_CAP_ERROR",
		},
		{
			name:            "no_parseable_time",
			body:            `{"error":{"code":"INFERENCE_CAP_ERROR","message":"Daily limit reached"}}`,
			wantLevel:       ErrorLevelKey,
			wantHasCooldown: false,
		},
		{
			name:            "milliseconds_are_not_minutes",
			body:            `{"error":{"code":"INFERENCE_CAP_ERROR","message":"Try again in 5ms"}}`,
			wantLevel:       ErrorLevelKey,
			wantHasCooldown: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := classifyHTTPResponseWithMetaAt(429, nil, []byte(tt.body), now)
			if result.Level != tt.wantLevel {
				t.Fatalf("level=%d, want %d", result.Level, tt.wantLevel)
			}
			if result.HasKeyCooldownUntil {
				t.Fatalf("inference cap must not cool the whole key: %+v", result)
			}
			if result.HasModelCooldownUntil != tt.wantHasCooldown {
				t.Fatalf("hasModelCooldown=%v, want %v", result.HasModelCooldownUntil, tt.wantHasCooldown)
			}
			if !tt.wantHasCooldown {
				return
			}
			if !result.ModelScoped {
				t.Fatal("inference cap must be model scoped")
			}
			gotMin := int(result.ModelCooldownUntil.Sub(now).Minutes())
			if gotMin < tt.wantDurationMin-1 || gotMin > tt.wantDurationMin+1 {
				t.Fatalf("cooldown duration=%dm, want ~%dm", gotMin, tt.wantDurationMin)
			}
			if result.ModelCooldownReason != tt.wantReason {
				t.Fatalf("reason=%q, want %q", result.ModelCooldownReason, tt.wantReason)
			}
		})
	}
}

func TestClassifyHTTPResponseWithMeta_CodexRollingSpendLimit(t *testing.T) {
	body := []byte(`{"error":{"message":"Codex rolling spend limit exceeded. Used $20.03 in the last 3 hours, limit is $20.00. Please retry after 2196 seconds.","type":"rate_limit_error","param":null,"code":"rate_limit_exceeded"}}`)

	result := ClassifyHTTPResponseWithMeta(429, nil, body)

	if result.Level != ErrorLevelKey {
		t.Errorf("错误级别: 期望 Key, 实际 %v", result.Level)
	}
	if !result.HasKeyCooldownUntil {
		t.Fatal("应该包含精确冷却截止时间")
	}
	if result.KeyCooldownReason != "RATE_LIMIT_RETRY_AFTER" {
		t.Errorf("冷却原因: 期望 RATE_LIMIT_RETRY_AFTER, 实际 %s", result.KeyCooldownReason)
	}
}

func TestClassifyHTTPResponseWithMeta_TokenHarborRollingFreeAllowance(t *testing.T) {
	now := time.Date(2026, time.September, 11, 14, 0, 0, 0, time.UTC)
	resetAt := time.Date(2026, time.September, 15, 21, 20, 38, 475253000, time.UTC)
	body := []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"You've used this period's free allowance. Your next rolling 7-day period starts at 2026-09-15T21:20:38.475253+00:00. Use the paid model 'deepseek-v4.1-flash' to keep going, or subscribe to a Token Harbor Pass for a recurring included allowance across more models. https://tokenharbor.ai/pricing"}}`)

	result := classifyHTTPResponseWithMetaAt(http.StatusTooManyRequests, nil, body, now)

	if result.Level != ErrorLevelKey || result.ModelScoped {
		t.Fatalf("classification=%+v, want credential-scoped key cooldown", result)
	}
	if !result.HasKeyCooldownUntil || !result.KeyCooldownUntil.Equal(resetAt) {
		t.Fatalf("KeyCooldownUntil=%v present=%v, want %v", result.KeyCooldownUntil, result.HasKeyCooldownUntil, resetAt)
	}
	if result.KeyCooldownReason != "ROLLING_FREE_ALLOWANCE_RESET" {
		t.Fatalf("KeyCooldownReason=%q, want ROLLING_FREE_ALLOWANCE_RESET", result.KeyCooldownReason)
	}
}

func TestClassifyHTTPResponseWithMeta_429NoRetryAfterInBody(t *testing.T) {
	body := []byte(`{"error":{"message":"Rate limit exceeded","type":"rate_limit_error","code":"rate_limit_exceeded"}}`)

	result := ClassifyHTTPResponseWithMeta(429, nil, body)

	if result.HasKeyCooldownUntil {
		t.Error("无 retry after 文案时不应返回精确冷却时间")
	}
	if result.Level != ErrorLevelKey {
		t.Errorf("错误级别: 期望 Key, 实际 %v", result.Level)
	}
}

func TestClassifySSEError(t *testing.T) {
	tests := []struct {
		name         string
		responseBody []byte
		expected     ErrorLevel
		reason       string
	}{
		{
			name:         "api_error_500",
			responseBody: []byte(`{"type":"error","error":{"type":"api_error","message":"上游API返回错误: 500"}}`),
			expected:     ErrorLevelChannel,
			reason:       "api_error表示上游服务错误，应触发渠道级冷却",
		},
		{
			name:         "overloaded_error",
			responseBody: []byte(`{"type":"error","error":{"type":"overloaded_error","message":"服务过载"}}`),
			expected:     ErrorLevelChannel,
			reason:       "overloaded_error表示上游过载，应触发渠道级冷却",
		},
		{
			name:         "service_unavailable_error_server_is_overloaded",
			responseBody: []byte(`{"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later.","param":null},"sequence_number":2}`),
			expected:     ErrorLevelChannel,
			reason:       "service_unavailable_error/server_is_overloaded 表示上游服务过载，应触发渠道级冷却",
		},
		{
			name:         "rate_limit_error",
			responseBody: []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"请求过于频繁"}}`),
			expected:     ErrorLevelKey,
			reason:       "rate_limit_error可能只是单个Key限流，应触发Key级冷却",
		},
		{
			name:         "authentication_error",
			responseBody: []byte(`{"type":"error","error":{"type":"authentication_error","message":"认证失败"}}`),
			expected:     ErrorLevelKey,
			reason:       "authentication_error是Key级问题，应触发Key级冷却",
		},
		{
			name:         "invalid_request_error",
			responseBody: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"请求无效"}}`),
			expected:     ErrorLevelKey,
			reason:       "invalid_request_error是Key级问题，应触发Key级冷却",
		},
		{
			name:         "1308_error",
			responseBody: []byte(`{"type":"error","error":{"type":"1308","message":"已达到使用上限"}}`),
			expected:     ErrorLevelKey,
			reason:       "1308错误是Key配额问题，应触发Key级冷却",
		},
		{
			name:         "1308_error_with_code_field",
			responseBody: []byte(`{"error":{"code":"1308","message":"已达到 5 小时的使用上限。您的限额将在 2025-12-21 15:00:05 重置。"},"request_id":"202512211335142b05cc4f9bbb4e6c"}`),
			expected:     ErrorLevelKey,
			reason:       "使用code字段的1308错误（非Anthropic格式）应触发Key级冷却",
		},
		{
			name:         "1305_overloaded",
			responseBody: []byte(`{"error":{"code":"1305","message":"The service may be temporarily overloaded"},"request_id":"..."}`),
			expected:     ErrorLevelChannel,
			reason:       "1305错误表示上游过载，应触发渠道级冷却",
		},
		{
			name:         "1310_limit_exhausted",
			responseBody: []byte(`{"error":{"code":"1310","message":"Weekly/Monthly Limit Exhausted. Your limit will reset at 2026-04-20 15:24:20"},"request_id":"..."}`),
			expected:     ErrorLevelKey,
			reason:       "1310错误是Key配额问题，应触发Key级冷却",
		},
		{
			name:         "unknown_error_type",
			responseBody: []byte(`{"type":"error","error":{"type":"unknown_type","message":"未知错误"}}`),
			expected:     ErrorLevelKey,
			reason:       "未知错误类型应保守处理为Key级",
		},
		{
			name:         "empty_body",
			responseBody: []byte{},
			expected:     ErrorLevelKey,
			reason:       "空响应体应保守处理为Key级",
		},
		{
			name:         "invalid_json",
			responseBody: []byte(`not valid json`),
			expected:     ErrorLevelKey,
			reason:       "无效JSON应保守处理为Key级",
		},
		{
			name:         "nil_body",
			responseBody: nil,
			expected:     ErrorLevelKey,
			reason:       "nil响应体应保守处理为Key级",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 使用 ClassifyHTTPResponseWithMeta 测试 597 状态码
			classification := ClassifyHTTPResponseWithMeta(StatusSSEError, nil, tt.responseBody)
			if classification.Level != tt.expected {
				t.Errorf("%s\n  期望: %v\n  实际: %v\n  原因: %s",
					tt.name, tt.expected, classification.Level, tt.reason)
			}
			wantModelScoped := tt.expected == ErrorLevelChannel
			if classification.ModelScoped != wantModelScoped {
				t.Errorf("%s: ModelScoped=%v, want %v", tt.name, classification.ModelScoped, wantModelScoped)
			}
		})
	}
}

// Codex WS 错误事件经 597 分类时，模型不可用只冷却当前模型；OAuth 渠道无独立 Key，
// 若按普通 Key 级处理会冷却整个渠道。
func TestClassifySSEErrorModelUnavailableIsModelScoped(t *testing.T) {
	body := []byte(`{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"The 'gpt-6.1-sol' model is not supported when using Codex with a ChatGPT account."}}`)
	classification := ClassifyHTTPResponseWithMeta(StatusSSEError, nil, body)
	if classification.Level != ErrorLevelKey || !classification.ModelScoped {
		t.Fatalf("classification=%+v, want Key level and model scoped", classification)
	}
}

func TestClassifyHTTPResponse400IsModelScoped(t *testing.T) {
	tests := []struct {
		name         string
		responseBody []byte
	}{
		{
			name:         "empty_body",
			responseBody: []byte{},
		},
		{
			name:         "nil_body",
			responseBody: nil,
		},
		{
			name:         "invalid_api_key",
			responseBody: []byte(`{"error": {"message": "Invalid API Key provided"}}`),
		},
		{
			name:         "api_key_error",
			responseBody: []byte(`{"error": {"message": "The API key you provided is malformed"}}`),
		},
		{
			name:         "gemini_api_key_not_valid",
			responseBody: []byte(`{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT"}}`),
		},
		{
			name:         "generic_message_mentions_api_key",
			responseBody: []byte(`{"error": {"message": "Gateway rejected request; check API key configuration in dashboard"}}`),
		},
		{
			name:         "bad_request_params",
			responseBody: []byte(`{"error": {"message": "Missing required parameter: 'model'"}}`),
		},
		{
			name:         "invalid_json_format",
			responseBody: []byte(`{"error": {"message": "Invalid JSON format in request body"}}`),
		},
		{
			name:         "validation_error",
			responseBody: []byte(`{"error": {"message": "Validation failed: max_tokens must be positive"}}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			classification := ClassifyHTTPResponseWithMeta(400, nil, tt.responseBody)
			if !classification.ModelScoped {
				t.Fatalf("400 must be model-scoped, classification=%+v, body=%s", classification, tt.responseBody)
			}
		})
	}
}

func TestClassifyHTTPResponse413(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		body        string
		clientError bool
	}{
		{"request_too_large", `{"code":"RequestTooLarge","message":"Request body size exceeds maximum allowed size"}`, false},
		{"websocket_close_1009", `{"type":"error","status":413,"error":{"type":"invalid_request_error","code":"message_too_big","message":"upstream websocket message too big"}}`, true},
		{"context_length", `{"error":{"code":"context_length_exceeded","message":"Your input exceeds the context window of this model."}}`, true},
		{"message_is_not_error_code", `{"error":{"code":"RequestTooLarge","message":"message_too_big"}}`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			classification := ClassifyHTTPResponseWithMeta(http.StatusRequestEntityTooLarge, nil, []byte(tt.body))
			wantLevel := ErrorLevelKey
			if tt.clientError {
				wantLevel = ErrorLevelClient
			}
			if classification.Level != wantLevel || classification.ModelScoped != !tt.clientError {
				t.Fatalf("classification=%+v, want level=%v modelScoped=%v", classification, wantLevel, !tt.clientError)
			}
		})
	}
}

/**
 * @brief Verifies recognized context overflows are returned to the caller without model cooldown.
 * @param t Test context.
 */
func TestClassifyHTTPResponseContextLengthExceededIsClientError(t *testing.T) {
	tests := []struct {
		name string
		body []byte
	}{
		{
			name: "error_code_context_length_exceeded",
			body: []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"Your input exceeds the context window of this model."}}`),
		},
		{
			name: "response_failed_code_context_too_large",
			body: []byte(`{"type":"response.failed","response":{"error":{"code":"context_too_large","message":"Your input exceeds the context window of this model."}}}`),
		},
		{
			name: "invalid_request_message_fallback",
			body: []byte(`{"error":{"type":"invalid_request_error","message":"Maximum context length exceeded."}}`),
		},
		{
			name: "anthropic_prompt_too_long",
			body: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 215000 tokens > 200000 maximum"}}`),
		},
		{
			name: "google_input_token_count",
			body: []byte(`{"error":{"code":400,"message":"The input token count exceeds the maximum number of tokens allowed (1048576); input token count: 1050377.","status":"INVALID_ARGUMENT"}}`),
		},
		{
			name: "google_input_token_count_with_parentheses",
			body: []byte(`{"error":{"code":400,"message":"The input token count (1050377) exceeds the maximum number of tokens allowed (1048576).","status":"INVALID_ARGUMENT"}}`),
		},
		{
			name: "xai_flat_string_error",
			body: []byte(`{"code":"invalid-argument","error":"Failed to start sampling: [input_too_large] The prompt is too long for this model’s context window (612345 tokens > 500000 tokens)"}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			classification := ClassifyHTTPResponseWithMeta(http.StatusBadRequest, nil, tt.body)
			if classification.Level != ErrorLevelClient || classification.ModelScoped {
				t.Fatalf("classification=%+v, want client-level without model scope", classification)
			}
		})
	}
}

/**
 * @brief Keeps unrelated failures that mention context or token counts on their existing cooldown paths.
 * @param t Test context.
 */
func TestClassifyHTTPResponseContextLengthMessageDoesNotHideServerError(t *testing.T) {
	tests := []struct {
		name string
		body []byte
	}{
		{
			name: "nested_server_error",
			body: []byte(`{"error":{"type":"server_error","code":"billing_config_error","message":"Documentation mentions too many tokens, but billing configuration failed."}}`),
		},
		{
			name: "top_level_explicit_non_context_code",
			body: []byte(`{"type":"error","code":"billing_config_error","message":"Documentation mentions too many tokens, but billing configuration failed."}`),
		},
		{
			name: "flat_string_error_unrelated",
			body: []byte(`{"code":"invalid-argument","error":"Failed to start sampling: model is unavailable"}`),
		},
		{
			name: "google_output_token_count",
			body: []byte(`{"error":{"code":400,"message":"Requested output token count exceeds the maximum; input token count: 100.","status":"INVALID_ARGUMENT"}}`),
		},
		{
			name: "google_rate_limit",
			body: []byte(`{"error":{"code":429,"message":"The input token count exceeds the maximum rate.","status":"RESOURCE_EXHAUSTED"}}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			classification := ClassifyHTTPResponseWithMeta(http.StatusBadRequest, nil, tt.body)
			if classification.Level == ErrorLevelClient || !classification.ModelScoped {
				t.Fatalf("classification=%+v, want existing model-scoped handling", classification)
			}
		})
	}
}

/**
 * @brief 验证内容策略拦截与托管生图参数错误在 SSE 与 HTTP 400 下都直接返回客户端。
 * @param t 测试上下文。
 */
func TestClassifyHTTPResponseRequestContentRejectionIsClientError(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"bio_policy_error_event", `{"type":"error","error":{"code":"bio_policy","type":"invalid_request","message":"This content was flagged for possible biological risk."},"sequence_number":3}`},
		{"bio_policy_response_failed", `{"type":"response.failed","response":{"status":"failed","error":{"code":"bio_policy","message":"blocked"}}}`},
		{"cyber_policy_http", `{"error":{"code":"cyber_policy","type":"invalid_request_error","message":"blocked"}}`},
		{"typeless_body_error", `{"body":{"error":{"code":"misalignment_policy_violation"}},"sequence_number":7}`},
		{"typeless_top_level", `{"code":"content_policy_violation","message":"blocked","sequence_number":7}`},
		{"image_content_policy", `{"type":"error","error":{"code":"image_content_policy_violation","message":"blocked"}}`},
		{"message_prefix_only", `{"error":{"message":"This content was flagged for possible biological risk. Learn more."}}`},
		{"string_error_prefix", `{"type":"error","error":"  this request has been flagged for possible cybersecurity risk."}`},
		{"invalid_prompt_prefix", `{"error":{"code":"invalid_prompt","type":"invalid_request_error","message":"Invalid prompt: we've limited access to this content for safety reasons."}}`},
		{"anthropic_output_filter", `{"type":"error","error":{"type":"invalid_request_error","message":"Output blocked by content filtering policy"}}`},
		{"claude_refusal", `{"error":{"type":"invalid_request_error","message":"  Claude Refusal  "}}`},
		{"claude_refusal_category", `{"error":{"type":"invalid_request_error","message":"claude refusal (cyber): blocked"}}`},
		{"claude_refusal_explanation", `{"error":{"type":"invalid_request_error","message":"claude refusal: blocked"}}`},
		{"image_generation_response_failed", `{"type":"response.failed","response":{"status":"failed","error":{"type":"image_generation_user_error","code":"invalid_value","param":"complexity","message":"Complexity 'medium' is not supported for this image model."}}}`},
		{"image_generation_error_event", `{"type":"error","error":{"type":"image_generation_user_error","param":"complexity","message":"Complexity 'medium' is not supported for this image model."},"sequence_number":9}`},
	}
	for _, tt := range tests {
		for _, status := range []int{StatusSSEError, http.StatusBadRequest} {
			t.Run(fmt.Sprintf("%s/%d", tt.name, status), func(t *testing.T) {
				classification := ClassifyHTTPResponseWithMeta(status, nil, []byte(tt.body))
				if classification.Level != ErrorLevelClient || classification.ModelScoped {
					t.Fatalf("classification=%+v, want client-level without model scope", classification)
				}
			})
		}
	}
}

/**
 * @brief 验证只是提到拦截文案或带其他错误码的失败保持原有冷却分类。
 * @param t 测试上下文。
 */
func TestClassifyHTTPResponseRequestContentRejectionKeepsOtherFailures(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"server_error_with_prefix", StatusSSEError, `{"type":"error","error":{"type":"server_error","message":"This content was flagged for possible biological risk."}}`},
		{"message_contains_phrase", http.StatusBadRequest, `{"error":{"message":"upstream failed: This content was flagged for possible biological risk."}}`},
		{"generic_invalid_request", http.StatusBadRequest, `{"error":{"type":"invalid_request_error","message":"Unsupported parameter: foo"}}`},
		{"anthropic_url_echo", http.StatusBadRequest, `{"error":{"type":"invalid_request_error","message":"Invalid URL: https://www.anthropic.com/legal/aup"}}`},
		{"claude_refusal_echo", http.StatusBadRequest, `{"error":{"type":"invalid_request_error","message":"Invalid value: claude refusal (cyber)"}}`},
		{"claude_refusal_wrong_type", http.StatusBadRequest, `{"error":{"type":"invalid_request","message":"claude refusal"}}`},
		{"claude_refusal_with_code", http.StatusBadRequest, `{"error":{"type":"invalid_request_error","code":"invalid_value","message":"claude refusal: blocked"}}`},
		{"claude_refusal_outer_code", http.StatusBadRequest, `{"code":"model_not_found","error":{"type":"invalid_request_error","message":"claude refusal (cyber)"}}`},
		{"anthropic_filter_suffix", http.StatusBadRequest, `{"error":{"type":"invalid_request_error","message":"Output blocked by content filtering policy is not a valid value"}}`},
		{"generic_invalid_request_sse", StatusSSEError, `{"type":"error","error":{"type":"invalid_request_error","message":"Unsupported parameter: foo"}}`},
		{"policy_code_on_server_status", http.StatusInternalServerError, `{"error":{"code":"bio_policy"}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			classification := ClassifyHTTPResponseWithMeta(tt.status, nil, []byte(tt.body))
			if classification.Level == ErrorLevelClient {
				t.Fatalf("classification=%+v, want cooldown path", classification)
			}
		})
	}
}

func TestClassifyHTTPResponseUnprocessableImageIsClientError(t *testing.T) {
	tests := []struct {
		name string
		body []byte
	}{
		{
			name: "anthropic",
			body: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"Could not process image"},"request_id":"req_011CgS2teyVeuy1GdTJkaVLr"}`),
		},
		{
			name: "antigravity_wrapped",
			body: []byte(`{"error":{"code":400,"message":"{\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"Could not process image\"},\"request_id\":\"req_vrtx_011CgS2teyVeuy1GdTJkaVLr\"}","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"INVALID_MEDIA","domain":"cloudcode-pa.googleapis.com","metadata":{"error_number":"2011"}}]}}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			classification := ClassifyHTTPResponseWithMeta(http.StatusBadRequest, nil, tt.body)
			if classification.Level != ErrorLevelClient || classification.ModelScoped {
				t.Fatalf("classification=%+v, want client-level without model scope", classification)
			}
		})
	}
}

func TestClassifyHTTPResponseStreamFailuresAreModelScoped(t *testing.T) {
	for _, status := range []int{StatusFirstByteTimeout, StatusStreamIncomplete} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			classification := ClassifyHTTPResponseWithMeta(status, nil, nil)
			if classification.Level != ErrorLevelChannel {
				t.Fatalf("status %d level=%v, want ErrorLevelChannel", status, classification.Level)
			}
			if !classification.ModelScoped {
				t.Fatalf("status %d must be model-scoped", status)
			}
		})
	}
}

func TestShouldFallbackProtocol(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		want       bool
	}{
		{
			name:       "protocol conversion not implemented",
			statusCode: http.StatusInternalServerError,
			body:       `{"error":{"message":"not implemented (request id: req_test)","type":"new_api_error","param":"","code":"convert_request_failed"}}`,
			want:       true,
		},
		{
			name:       "ordinary server error",
			statusCode: http.StatusInternalServerError,
			body:       `{"error":{"message":"upstream failed"}}`,
		},
		{
			name:       "conversion code without unsupported message",
			statusCode: http.StatusInternalServerError,
			body:       `{"error":{"message":"conversion failed","code":"convert_request_failed"}}`,
		},
		{
			name:       "unsupported message without conversion code",
			statusCode: http.StatusInternalServerError,
			body:       `{"error":{"message":"not implemented","code":"server_error"}}`,
		},
		{
			name:       "malformed server error",
			statusCode: http.StatusInternalServerError,
			body:       `{"error":`,
		},
		{
			name:       "non-model endpoint 404",
			statusCode: http.StatusNotFound,
			body:       `{"error":{"message":"endpoint not found"}}`,
			want:       true,
		},
		{
			name:       "model 404",
			statusCode: http.StatusNotFound,
			body:       `{"error":{"message":"model gpt-test not found","code":"model_not_found"}}`,
		},
		{
			name:       "method not allowed",
			statusCode: http.StatusMethodNotAllowed,
			want:       true,
		},
		{
			name:       "cloudflare block page before origin",
			statusCode: http.StatusForbidden,
			body:       `<!DOCTYPE html><html><head><title>Attention Required! | Cloudflare</title></head><body><h1>Sorry, you have been blocked</h1><p>Cloudflare Ray ID: test</p></body></html>`,
			want:       true,
		},
		{
			name:       "ordinary api forbidden",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"message":"forbidden"}}`,
		},
		{
			name:       "unsupported anthropic beta",
			statusCode: http.StatusBadRequest,
			body:       `{"type":"error","error":{"type":"invalid_request_error","message":"尚未验证或不支持的 anthropic-beta：claude-code-20250219"}}`,
			want:       true,
		},
		{
			name:       "responses model not supported",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"message":"当前模型不支持 Responses API：deepseek-v4-flash","type":"invalid_request_error","param":null,"code":"RESPONSES_MODEL_NOT_SUPPORTED"}}`,
			want:       true,
		},
		{
			name:       "ordinary responses validation error",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"message":"input is required","type":"invalid_request_error","code":"invalid_request_error"}}`,
			want:       false,
		},
		{
			name:       "ordinary anthropic beta validation error",
			statusCode: http.StatusBadRequest,
			body:       `{"type":"error","error":{"type":"invalid_request_error","message":"anthropic-beta must be a string"}}`,
			want:       false,
		},
		{
			name:       "malformed bad request",
			statusCode: http.StatusBadRequest,
			body:       `{"error":`,
			want:       false,
		},
		{
			name:       "invalid tool arguments are not a protocol capability failure",
			statusCode: http.StatusBadRequest,
			body:       "{\"model\":\"muse-spark-1.3-contributor\",\"error\":{\"param\":\"arguments\",\"type\":\"invalid_request_error\",\"message\":\"Upstream request failed: [invalid_request_error] `arguments` must be valid JSON\"}}",
		},
		{
			name:       "empty bad request",
			statusCode: http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ShouldFallbackProtocol(tt.statusCode, []byte(tt.body)); got != tt.want {
				t.Fatalf("ShouldFallbackProtocol(%d, %q)=%v, want %v", tt.statusCode, tt.body, got, tt.want)
			}
		})
	}
}

func TestClassify404Error(t *testing.T) {
	tests := []struct {
		name         string
		responseBody []byte
		expected     ErrorLevel
		reason       string
	}{
		{
			name:         "empty_body",
			responseBody: []byte{},
			expected:     ErrorLevelChannel,
			reason:       "空响应体应判定为渠道配置错误（路径不存在）",
		},
		{
			name:         "nil_body",
			responseBody: nil,
			expected:     ErrorLevelChannel,
			reason:       "nil响应体应判定为渠道配置错误（路径不存在）",
		},
		{
			name:         "model_not_found",
			responseBody: []byte(`{"error": {"message": "The model 'gpt-5' could not be found", "type": "model_not_found"}}`),
			expected:     ErrorLevelClient,
			reason:       "模型不存在应判定为客户端级错误",
		},
		{
			name:         "resource_not_exist",
			responseBody: []byte(`{"error": {"message": "The requested resource does not exist"}}`),
			expected:     ErrorLevelChannel,
			reason:       "未明确指向模型的资源404应判定为渠道级错误",
		},
		{
			name: "html_error_page",
			responseBody: []byte(`<!DOCTYPE html>
<html>
<head><title>404 Not Found</title></head>
<body><h1>404 Not Found</h1></body>
</html>`),
			expected: ErrorLevelChannel,
			reason:   "HTML错误页面应判定为渠道级错误（BaseURL配置错误）",
		},
		{
			name:         "html_lowercase",
			responseBody: []byte(`<html><head><title>Not Found</title></head><body>404</body></html>`),
			expected:     ErrorLevelChannel,
			reason:       "HTML错误页面（小写）应判定为渠道级错误",
		},
		{
			name:         "endpoint_not_found",
			responseBody: []byte(`{"error": {"message": "Endpoint /v1/completions not found"}}`),
			expected:     ErrorLevelChannel,
			reason:       "端点不存在应判定为渠道级错误（标准路径返回404更可能是渠道配置问题）",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := classify404Error(tt.responseBody)
			if result != tt.expected {
				t.Errorf("%s\n  期望: %v\n  实际: %v\n  原因: %s\n  响应体: %s",
					tt.name, tt.expected, result, tt.reason, string(tt.responseBody))
			}
		})
	}
}

func TestIsModelScopedHTTPStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		status int
		want   bool
	}{
		{http.StatusRequestTimeout, true},
		{500, true},
		{520, true},
		{524, true},
		{595, true},
		{StatusQuotaExceeded, false},
		{StatusSSEError, false},
		{StatusFirstByteTimeout, false},
		{StatusStreamIncomplete, false},
		{499, false},
	}

	for _, tt := range tests {
		t.Run(strconv.Itoa(tt.status), func(t *testing.T) {
			if got := IsModelScopedHTTPStatus(tt.status); got != tt.want {
				t.Fatalf("IsModelScopedHTTPStatus(%d)=%v, want %v", tt.status, got, tt.want)
			}
		})
	}
}

func TestClientStatusFor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		status   int
		expected int
		desc     string
	}{
		{-1, 502, "负值 -> 502"},
		{0, 502, "零值 -> 502"},
		{StatusQuotaExceeded, 429, "596 -> 429"},
		{StatusSSEError, 502, "597 -> 502"},
		{StatusFirstByteTimeout, 504, "598 -> 504"},
		{StatusStreamIncomplete, 502, "599 -> 502"},
		{429, 429, "429 -> 透传"},
		{401, 401, "401 -> 401 (透明代理)"},
		{405, 405, "405 -> 405 (透明代理)"},
		{404, 404, "404 -> 404 (透明代理)"},
		{499, 499, "499 -> 499（语义由上层决定）"},
		{502, 502, "502 -> 502"},
	}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			if got := ClientStatusFor(tt.status); got != tt.expected {
				t.Fatalf("ClientStatusFor(%d)=%d, expected %d", tt.status, got, tt.expected)
			}
		})
	}
}

// IsRetryableStatus 已移除：重试决策不应依赖静态状态码表，而应依赖 errorLevel/shouldRetry 等语义信息。

func TestClassifyHTTPResponseWithMeta_UsageLimitReached(t *testing.T) {
	t.Parallel()

	t.Run("resets_in_seconds in error object", func(t *testing.T) {
		body := []byte(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":7260}}`)
		result := ClassifyHTTPResponseWithMeta(429, nil, body)
		if result.Level != ErrorLevelKey {
			t.Fatalf("Level: got %v, want ErrorLevelKey", result.Level)
		}
		if !result.HasKeyCooldownUntil {
			t.Fatal("expected HasKeyCooldownUntil")
		}
		if result.KeyCooldownReason != "USAGE_LIMIT_REACHED" {
			t.Fatalf("reason: got %q, want USAGE_LIMIT_REACHED", result.KeyCooldownReason)
		}
		duration := time.Until(result.KeyCooldownUntil)
		if duration < 7250*time.Second || duration > 7270*time.Second {
			t.Fatalf("cooldown duration=%v, want about 7260s", duration)
		}
	})

	t.Run("resets_at unix timestamp in error object", func(t *testing.T) {
		resetsAt := time.Now().Add(2 * time.Hour).Unix()
		body := []byte(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_at":` +
			fmt.Sprintf("%d", resetsAt) + `}}`)
		result := ClassifyHTTPResponseWithMeta(429, nil, body)
		if result.Level != ErrorLevelKey {
			t.Fatalf("Level: got %v, want ErrorLevelKey", result.Level)
		}
		if !result.HasKeyCooldownUntil {
			t.Fatal("expected HasKeyCooldownUntil")
		}
		cooldownDiff := result.KeyCooldownUntil.Unix() - resetsAt
		if cooldownDiff < -2 || cooldownDiff > 2 {
			t.Fatalf("cooldownUntil=%d, want resets_at=%d", result.KeyCooldownUntil.Unix(), resetsAt)
		}
	})

	t.Run("resets_in_seconds takes priority over resets_at", func(t *testing.T) {
		body := []byte(`{"error":{"type":"usage_limit_reached","message":"limit","resets_in_seconds":600,"resets_at":9999999999}}`)
		result := ClassifyHTTPResponseWithMeta(429, nil, body)
		if !result.HasKeyCooldownUntil {
			t.Fatal("expected HasKeyCooldownUntil")
		}
		duration := time.Until(result.KeyCooldownUntil)
		if duration < 590*time.Second || duration > 610*time.Second {
			t.Fatalf("cooldown duration=%v, want about 600s (resets_in_seconds should win)", duration)
		}
	})

	t.Run("no reset info falls back to 30 minutes", func(t *testing.T) {
		body := []byte(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`)
		before := time.Now()
		result := ClassifyHTTPResponseWithMeta(429, nil, body)
		if !result.HasKeyCooldownUntil {
			t.Fatal("expected HasKeyCooldownUntil")
		}
		duration := result.KeyCooldownUntil.Sub(before)
		if duration < 29*time.Minute+55*time.Second || duration > 30*time.Minute+5*time.Second {
			t.Fatalf("cooldown duration=%v, want about 30m", duration)
		}
	})
}

/**
 * @brief response.failed 把错误放在 response.error 时，冷却范围与重置时间同顶层 error 一致
 * @param t 测试上下文
 */
func TestClassifyHTTPResponseWithMeta_ResponseFailedCarriesReset(t *testing.T) {
	t.Parallel()

	quota := ClassifyHTTPResponseWithMeta(StatusSSEError, nil, []byte(`{"type":"response.failed","response":{"status":"failed","error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":7260}}}`))
	if quota.Level != ErrorLevelKey || !quota.HasKeyCooldownUntil || quota.KeyCooldownReason != UsageLimitReachedReason {
		t.Fatalf("quota classification=%+v, want key cooldown", quota)
	}
	if duration := time.Until(quota.KeyCooldownUntil); duration < 7250*time.Second || duration > 7270*time.Second {
		t.Fatalf("quota cooldown=%v, want about 7260s", duration)
	}

	cooling := ClassifyHTTPResponseWithMeta(StatusSSEError, nil, []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"model_cooldown","message":"model is cooling down","model":"gpt-5.5","reset_seconds":600}}}`))
	if !cooling.ModelScoped || cooling.Model != "gpt-5.5" || !cooling.HasModelCooldownUntil {
		t.Fatalf("model cooldown classification=%+v, want gpt-5.5 model cooldown", cooling)
	}
	if duration := time.Until(cooling.ModelCooldownUntil); duration < 590*time.Second || duration > 610*time.Second {
		t.Fatalf("model cooldown=%v, want about 600s", duration)
	}
}

// 上游 WebSocket 连接寿命到期不是凭证或模型故障：必须切渠道，但不能让健康的 Key
// 或整个模型背上指数退避冷却。
func TestClassifyWebsocketConnectionLimitIsShortChannelCooldown(t *testing.T) {
	now := time.Date(2026, 7, 25, 6, 30, 0, 0, time.UTC)

	tests := []struct {
		name         string
		statusCode   int
		responseBody []byte
	}{
		{
			name:         "error type",
			statusCode:   429,
			responseBody: []byte(`{"type":"error","error":{"type":"websocket_connection_limit_reached","message":"too many concurrent connections"}}`),
		},
		{
			name:         "error code",
			statusCode:   429,
			responseBody: []byte(`{"error":{"code":"websocket_connection_limit_reached"}}`),
		},
		{
			name:         "top level code",
			statusCode:   StatusSSEError,
			responseBody: []byte(`{"code":"websocket_connection_limit_reached"}`),
		},
		{
			name:         "error as string",
			statusCode:   StatusSSEError,
			responseBody: []byte(`{"error":"websocket_connection_limit_reached"}`),
		},
		{
			name:         "upstream 503 wrapper",
			statusCode:   503,
			responseBody: []byte(`{"status":503,"error":{"type":"WEBSOCKET_CONNECTION_LIMIT_REACHED"}}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyHTTPResponseWithMetaAt(tt.statusCode, nil, tt.responseBody, now)

			if got.Level != ErrorLevelChannel {
				t.Errorf("Level=%v, want ErrorLevelChannel", got.Level)
			}
			if !got.HasChannelCooldownUntil {
				t.Fatal("expected HasChannelCooldownUntil")
			}
			if want := now.Add(WebsocketConnectionLimitCooldown); !got.ChannelCooldownUntil.Equal(want) {
				t.Errorf("ChannelCooldownUntil=%v, want %v", got.ChannelCooldownUntil, want)
			}
			if got.ChannelCooldownReason != "websocket_connection_limit" {
				t.Errorf("ChannelCooldownReason=%q, want websocket_connection_limit", got.ChannelCooldownReason)
			}
			if got.ModelScoped {
				t.Error("connection lifetime limit must not cool down the model")
			}
			if got.HasKeyCooldownUntil {
				t.Error("connection lifetime limit must not cool down the key")
			}
		})
	}
}

// 回归保护：普通限流仍然只冷却当前模型，不被连接寿命分支吞掉。
func TestClassifyOrdinaryRateLimitStillModelScoped(t *testing.T) {
	now := time.Date(2026, 7, 25, 6, 30, 0, 0, time.UTC)
	body := []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)

	got := classifyHTTPResponseWithMetaAt(429, nil, body, now)

	if got.HasChannelCooldownUntil {
		t.Fatal("ordinary rate limit must not take the websocket connection limit path")
	}
	if !got.ModelScoped {
		t.Error("ordinary 429 should stay model scoped")
	}
	if got.PreventKeyFallback {
		t.Error("ordinary 429 should preserve independent-key fallback")
	}
}

/**
 * @brief 验证独立 API Key 的有效 429 优先采用不超过最长窗口的明确恢复时间，否则冷却一分钟。
 * @param t 当前测试上下文。
 */
func TestAPIKeyRateLimitUntil(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	windowReset := now.Add(2 * time.Hour)
	for _, tt := range []struct {
		name    string
		headers map[string][]string
		body    string
		want    time.Time
	}{
		{name: "ordinary 429", want: now.Add(time.Minute)},
		{name: "unknown reset for daily quota", body: `{"error":{"code":"daily_limit_exceeded"}}`, want: now.Add(time.Minute)},
		{name: "unknown reset for API key quota", body: `{"error":{"code":"api_key_quota_exhausted"}}`, want: now.Add(time.Minute)},
		{name: "unknown reset for free tier", body: `{"error":{"code":"free_tier_budget_exceeded"}}`, want: now.Add(time.Minute)},
		{name: "unknown reset for usage limit", body: `{"error":{"type":"usage_limit_reached"}}`, want: now.Add(time.Minute)},
		{name: "unknown reset for xAI", body: `{"code":"subscription:free-usage-exhausted"}`, want: now.Add(time.Minute)},
		{name: "seconds header", headers: map[string][]string{"retry-after": {"13"}}, want: now.Add(13 * time.Second)},
		{name: "immediate header", headers: map[string][]string{"Retry-After": {"0"}}, want: now},
		{name: "date header", headers: map[string][]string{"Retry-After": {windowReset.Format(http.TimeFormat)}}, want: windowReset},
		{name: "oversized seconds header", headers: map[string][]string{"Retry-After": {"99999999"}}, want: now.Add(time.Minute)},
		{name: "millisecond structured reset", body: `{"error":{"type":"usage_limit_reached","resets_at":` + strconv.FormatInt(windowReset.UnixMilli(), 10) + `}}`, want: now.Add(time.Minute)},
		{name: "expired date header", headers: map[string][]string{"Retry-After": {now.Add(-time.Second).Format(http.TimeFormat)}}, want: now.Add(time.Minute)},
		{name: "structured reset without error code", body: `{"error":{"reset_seconds":120}}`, want: now.Add(2 * time.Minute)},
		{name: "structured reset with quota code", body: `{"error":{"code":"daily_limit_exceeded","resets_in_seconds":120}}`, want: now.Add(2 * time.Minute)},
		{name: "Responses event reset", body: `{"type":"response.failed","response":{"error":{"code":"rate_limit_exceeded","resets_in_seconds":17}}}`, want: now.Add(17 * time.Second)},
		{name: "overflowing structured reset", body: `{"error":{"reset_seconds":18446744075}}`, want: now.Add(time.Minute)},
		{name: "retry info", body: `{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"37s"}]}}`, want: now.Add(37 * time.Second)},
		{name: "retry in text", body: `{"error":{"message":"Please retry in 2.5s."}}`, want: now.Add(2500 * time.Millisecond)},
		{name: "retry in plain text", body: `Please retry in 2m0s.`, want: now.Add(2 * time.Minute)},
		{name: "unrelated JSON text", body: `{"debug":{"message":"Please retry in 2m0s."}}`, want: now.Add(time.Minute)},
		{name: "retry after text", body: `{"error":{"message":"Please retry after 42 seconds."}}`, want: now.Add(42 * time.Second)},
		{name: "provider reset text", body: `{"error":{"type":"1308","message":"您的限额将在 ` + windowReset.In(time.Local).Format("2006-01-02 15:04:05") + ` 重置。"}}`, want: windowReset},
		{
			name: "Anthropic rejected window",
			headers: map[string][]string{
				"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"},
				"Anthropic-Ratelimit-Unified-5h-Reset":  {strconv.FormatInt(windowReset.Unix(), 10)},
				"Retry-After":                           {"30"},
			},
			want: windowReset,
		},
		{
			name: "Anthropic per-minute limit",
			headers: map[string][]string{
				"Anthropic-Ratelimit-Unified-Reset": {strconv.FormatInt(windowReset.Unix(), 10)},
				"Retry-After":                       {"30"},
			},
			body: `{"error":{"type":"rate_limit_error","message":"This request would exceed the requests per minute rate limit. Please try again later."}}`,
			want: now.Add(30 * time.Second),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := APIKeyRateLimitUntil(tt.headers, []byte(tt.body), now)
			if !got.Equal(tt.want) {
				t.Fatalf("APIKeyRateLimitUntil=%s, want %s", got, tt.want)
			}
		})
	}
}

func TestClassifyAnthropicRateLimitUsesUnifiedReset(t *testing.T) {
	now := time.Date(2026, 8, 11, 12, 43, 49, 0, time.UTC)
	want := time.Unix(1786462800, 0)
	body := []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
	headers := map[string][]string{
		"anthropic-ratelimit-unified-reset":     {strconv.FormatInt(want.Unix(), 10)},
		"Anthropic-Ratelimit-Unified-5h-Reset":  {strconv.FormatInt(want.Unix(), 10)},
		"Anthropic-Ratelimit-Unified-7d-Reset":  {strconv.FormatInt(want.Add(72*time.Hour).Unix(), 10)},
		"Anthropic-Ratelimit-Unified-7d-Status": {"allowed"},
		"Retry-After":                           {"30"},
	}

	got := classifyHTTPResponseWithMetaAt(http.StatusTooManyRequests, headers, body, now)

	if !got.ModelScoped || !got.HasModelCooldownUntil {
		t.Fatalf("classification=%+v, want fixed model cooldown", got)
	}
	if !got.PreventKeyFallback {
		t.Fatal("Anthropic unified rate limit must not rotate independent keys")
	}
	if !got.ModelCooldownUntil.Equal(want) {
		t.Fatalf("ModelCooldownUntil=%s, want %s", got.ModelCooldownUntil, want)
	}
	if got.ModelCooldownReason != "anthropic_unified_reset" {
		t.Fatalf("ModelCooldownReason=%q, want anthropic_unified_reset", got.ModelCooldownReason)
	}
}

// 明确的每分钟限流不受统一 reset 拉长；措辞不完整或任一窗口被拒时仍按窗口冷却。
func TestClassifyAnthropicPerMinuteRateLimitIgnoresUnifiedReset(t *testing.T) {
	now := time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC)
	unifiedReset := now.Add(4 * time.Hour)
	body := func(errorType, message string) []byte {
		raw, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": errorType, "message": message}})
		return raw
	}
	const rpm = "This request would exceed the requests per minute rate limit. Please try again later."
	headers := func(extra map[string]string) map[string][]string {
		h := map[string][]string{
			"Anthropic-Ratelimit-Unified-Reset": {strconv.FormatInt(unifiedReset.Unix(), 10)},
			"Retry-After":                       {"30"},
		}
		for k, v := range extra {
			h[k] = []string{v}
		}
		return h
	}

	tests := []struct {
		name           string
		headers        map[string][]string
		body           []byte
		wantUnified    bool
		wantCredential bool
	}{
		{name: "requests per minute", headers: headers(nil), body: body("rate_limit_error", rpm)},
		{name: "input tokens per minute with allowed status", headers: headers(map[string]string{"Anthropic-Ratelimit-Unified-Status": "allowed"}),
			body: body("rate_limit_error", "  THIS REQUEST WOULD EXCEED THE INPUT TOKENS PER MINUTE RATE LIMIT. PLEASE TRY AGAIN LATER. ")},
		{name: "output tokens per minute with allowed windows", headers: headers(map[string]string{"Anthropic-Ratelimit-Unified-7d_oi-Status": "allowed_warning"}),
			body: body("rate_limit_error", "This request would exceed the output tokens per minute rate limit. Please try again later.")},
		{name: "unknown wording", headers: headers(nil), body: body("rate_limit_error", "rate limit exceeded"), wantUnified: true},
		{name: "per-minute mixed with quota exhaustion", headers: headers(nil),
			body: body("rate_limit_error", rpm+" Your weekly usage limit has also been reached."), wantUnified: true},
		{name: "other error type", headers: headers(nil), body: body("overloaded_error", rpm), wantUnified: true},
		{name: "overage window rejected", headers: headers(map[string]string{"Anthropic-Ratelimit-Unified-Overage-Status": "rejected"}),
			body: body("rate_limit_error", rpm), wantUnified: true},
		{name: "shared window rejected", headers: headers(map[string]string{"Anthropic-Ratelimit-Unified-Status": "rejected"}),
			body: body("rate_limit_error", rpm), wantCredential: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyHTTPResponseWithMetaAt(http.StatusTooManyRequests, tt.headers, tt.body, now)
			switch {
			case tt.wantCredential:
				if !got.CredentialScoped || !got.KeyCooldownUntil.Equal(unifiedReset) {
					t.Fatalf("classification=%+v, want credential cooldown until %s", got, unifiedReset)
				}
			case tt.wantUnified:
				if !got.HasModelCooldownUntil || !got.ModelCooldownUntil.Equal(unifiedReset) || !got.PreventKeyFallback {
					t.Fatalf("classification=%+v, want unified reset cooldown until %s", got, unifiedReset)
				}
			default:
				if !got.ModelScoped || got.HasModelCooldownUntil || got.PreventKeyFallback || got.CredentialScoped {
					t.Fatalf("classification=%+v, want ordinary model-scoped 429 backoff", got)
				}
			}
		})
	}
}

func TestIsWebsocketConnectionLimitErrorRejectsUnrelatedBodies(t *testing.T) {
	bodies := []string{
		``,
		`not json`,
		`{"error":{"type":"rate_limit_error"}}`,
		`{"error":{"code":1308}}`,
		`{"code":"websocket_connection_limit"}`,
		`{"message":"websocket_connection_limit_reached"}`,
	}

	for _, body := range bodies {
		if IsWebsocketConnectionLimitError([]byte(body)) {
			t.Errorf("body %q must not be treated as websocket connection limit", body)
		}
	}
}

func TestClassifyAnthropicUnifiedWindowRejectionIsCredentialScoped(t *testing.T) {
	now := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	reset5h := now.Add(2 * time.Hour)
	body := []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"rate limited"}}`)
	headers := map[string][]string{
		"anthropic-ratelimit-unified-status":    {"rejected"},
		"anthropic-ratelimit-unified-5h-status": {"rejected"},
		"anthropic-ratelimit-unified-5h-reset":  {strconv.FormatInt(reset5h.Unix(), 10)},
		"anthropic-ratelimit-unified-7d-status": {"allowed"},
	}

	got := classifyHTTPResponseWithMetaAt(http.StatusTooManyRequests, headers, body, now)

	if got.ModelScoped || !got.CredentialScoped || got.Level != ErrorLevelKey {
		t.Fatalf("classification=%+v, want credential-scoped key level", got)
	}
	if !got.HasKeyCooldownUntil || !got.KeyCooldownUntil.Equal(reset5h) {
		t.Fatalf("KeyCooldownUntil=%s, want 5h reset %s", got.KeyCooldownUntil, reset5h)
	}
}

func TestClassifyAnthropicOverageOnlyRejectionStaysModelScoped(t *testing.T) {
	now := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	headers := map[string][]string{
		"anthropic-ratelimit-unified-status":         {"rejected"},
		"anthropic-ratelimit-unified-5h-status":      {"allowed"},
		"anthropic-ratelimit-unified-7d-status":      {"allowed"},
		"anthropic-ratelimit-unified-overage-status": {"rejected"},
		"anthropic-ratelimit-unified-reset":          {strconv.FormatInt(now.Add(time.Hour).Unix(), 10)},
	}

	got := classifyHTTPResponseWithMetaAt(http.StatusTooManyRequests, headers, nil, now)

	if got.CredentialScoped || !got.ModelScoped {
		t.Fatalf("classification=%+v, want model-scoped overage rejection", got)
	}
}

func TestClassifyAnthropicFableRejectionWithOmitted5hHeaders(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	reset := strconv.FormatInt(now.Add(6*24*time.Hour).Unix(), 10)
	for _, tc := range []struct {
		name           string
		setUtilization bool
		utilization    string
		wantCredential bool
	}{
		{name: "omitted"},
		{name: "zero", setUtilization: true, utilization: "0.00"},
		{name: "healthy", setUtilization: true, utilization: "0.50"},
		{name: "empty", setUtilization: true, wantCredential: true},
		{name: "whitespace", setUtilization: true, utilization: " \t ", wantCredential: true},
		{name: "invalid", setUtilization: true, utilization: "invalid", wantCredential: true},
		{name: "NaN", setUtilization: true, utilization: "NaN", wantCredential: true},
		{name: "positive infinity", setUtilization: true, utilization: "+Inf", wantCredential: true},
		{name: "negative infinity", setUtilization: true, utilization: "-Inf", wantCredential: true},
		{name: "negative", setUtilization: true, utilization: "-0.1", wantCredential: true},
		{name: "exhausted", setUtilization: true, utilization: "1.0", wantCredential: true},
		{name: "exceeded", setUtilization: true, utilization: "1.05", wantCredential: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string][]string{
				"Retry-After":                                         {"518400"},
				"Anthropic-Ratelimit-Unified-Status":                  {"rejected"},
				"Anthropic-Ratelimit-Unified-Representative-Claim":    {"seven_day_overage_included"},
				"Anthropic-Ratelimit-Unified-7d-Status":               {"allowed"},
				"Anthropic-Ratelimit-Unified-7d-Utilization":          {"0.62"},
				"Anthropic-Ratelimit-Unified-7d-Reset":                {reset},
				"Anthropic-Ratelimit-Unified-7d_oi-Status":            {"rejected"},
				"Anthropic-Ratelimit-Unified-7d_oi-Utilization":       {"1.0"},
				"Anthropic-Ratelimit-Unified-7d_oi-Reset":             {reset},
				"Anthropic-Ratelimit-Unified-Overage-Status":          {"rejected"},
				"Anthropic-Ratelimit-Unified-Overage-Disabled-Reason": {"out_of_credits"},
				"Anthropic-Ratelimit-Unified-Reset":                   {reset},
			}
			if tc.setUtilization {
				headers["aNtHrOpIc-RaTeLiMiT-uNiFiEd-5h-UtIlIzAtIoN"] = []string{tc.utilization}
			}
			got := classifyHTTPResponseWithMetaAt(http.StatusTooManyRequests, headers, nil, now)
			if got.CredentialScoped != tc.wantCredential || got.ModelScoped == tc.wantCredential {
				t.Fatalf("classification=%+v, want credential scoped=%v", got, tc.wantCredential)
			}
		})
	}
}

func TestClassifyAnthropicRateLimitIgnoresBillingBoundaryResets(t *testing.T) {
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	unix := func(d time.Duration) string { return strconv.FormatInt(now.Add(d).Unix(), 10) }
	monthEnd := unix(23 * 24 * time.Hour)

	tests := []struct {
		name           string
		headers        map[string][]string
		wantCredential bool
		wantUntil      time.Duration // 0 表示不应设置固定截止时间
	}{
		{
			name: "overage claim reset equals overage billing boundary",
			headers: map[string][]string{
				"anthropic-ratelimit-unified-status":               {"rejected"},
				"anthropic-ratelimit-unified-5h-status":            {"allowed"},
				"anthropic-ratelimit-unified-7d-status":            {"allowed"},
				"anthropic-ratelimit-unified-representative-claim": {"overage"},
				"anthropic-ratelimit-unified-overage-reset":        {unix(2 * 24 * time.Hour)},
				"anthropic-ratelimit-unified-reset":                {unix(2 * 24 * time.Hour)},
			},
		},
		{
			name: "overage claim keeps distinct unified reset",
			headers: map[string][]string{
				"anthropic-ratelimit-unified-status":               {"rejected"},
				"anthropic-ratelimit-unified-5h-status":            {"allowed"},
				"anthropic-ratelimit-unified-7d-status":            {"allowed"},
				"anthropic-ratelimit-unified-representative-claim": {"overage"},
				"anthropic-ratelimit-unified-overage-reset":        {monthEnd},
				"anthropic-ratelimit-unified-reset":                {unix(3 * time.Hour)},
			},
			wantUntil: 3 * time.Hour,
		},
		{
			name:    "unified reset beyond longest window",
			headers: map[string][]string{"anthropic-ratelimit-unified-reset": {monthEnd}},
		},
		{
			name: "rejected shared window ignores billing boundary unified reset",
			headers: map[string][]string{
				"anthropic-ratelimit-unified-status":    {"rejected"},
				"anthropic-ratelimit-unified-5h-status": {"rejected"},
				"anthropic-ratelimit-unified-5h-reset":  {unix(2 * time.Hour)},
				"anthropic-ratelimit-unified-reset":     {monthEnd},
			},
			wantCredential: true,
			wantUntil:      2 * time.Hour,
		},
		{
			name: "unevaluated shared windows with overage claim stay model scoped",
			headers: map[string][]string{
				"anthropic-ratelimit-unified-status":               {"rejected"},
				"anthropic-ratelimit-unified-representative-claim": {"overage"},
				"anthropic-ratelimit-unified-5h-utilization":       {"0.40"},
				"anthropic-ratelimit-unified-reset":                {unix(time.Hour)},
			},
			wantUntil: time.Hour,
		},
		{
			name: "unevaluated shared windows with exhausted utilization",
			headers: map[string][]string{
				"anthropic-ratelimit-unified-status":               {"rejected"},
				"anthropic-ratelimit-unified-representative-claim": {"overage"},
				"anthropic-ratelimit-unified-7d-utilization":       {"1.0"},
				"anthropic-ratelimit-unified-reset":                {unix(time.Hour)},
			},
			wantCredential: true,
			wantUntil:      time.Hour,
		},
		{
			name: "unevaluated shared windows without overage claim",
			headers: map[string][]string{
				"anthropic-ratelimit-unified-status":         {"rejected"},
				"anthropic-ratelimit-unified-overage-status": {"rejected"},
				"anthropic-ratelimit-unified-reset":          {unix(time.Hour)},
			},
			wantCredential: true,
			wantUntil:      time.Hour,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyHTTPResponseWithMetaAt(http.StatusTooManyRequests, tt.headers, nil, now)

			if got.CredentialScoped != tt.wantCredential || got.ModelScoped == tt.wantCredential {
				t.Fatalf("classification=%+v, want credential scoped=%v", got, tt.wantCredential)
			}
			hasUntil, until := got.HasModelCooldownUntil, got.ModelCooldownUntil
			if tt.wantCredential {
				hasUntil, until = got.HasKeyCooldownUntil, got.KeyCooldownUntil
			}
			if tt.wantUntil == 0 {
				if hasUntil {
					t.Fatalf("cooldown until=%s, want exponential backoff without fixed deadline", until)
				}
				return
			}
			if want := now.Add(tt.wantUntil); !hasUntil || !until.Equal(want) {
				t.Fatalf("cooldown until=%s (set=%v), want %s", until, hasUntil, want)
			}
		})
	}
}

/**
 * @brief Fast 模式缺少积分时，仅当前渠道无法满足该请求。
 * @param t 测试上下文。
 */
func TestClassifyAnthropicFastModeCreditsIsCapabilityError(t *testing.T) {
	body := []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Usage credits are required for fast mode."}}`)
	headers := map[string][]string{"anthropic-ratelimit-unified-reset": {strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)}}

	got := ClassifyHTTPResponseWithMeta(http.StatusTooManyRequests, headers, body)

	if got.Level != ErrorLevelCapability || got.ModelScoped || got.HasModelCooldownUntil {
		t.Fatalf("classification=%+v, want capability error without cooldown", got)
	}
}

func TestClassifyHTTPResponse_CapacityRetryAfter(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tt := range []struct {
		name, body, retryAfter string
		wantUntil              time.Time
	}{
		{"turn code only", `{"error":{"code":"turn_rate_limit_exceeded"}}`, "17", now.Add(17 * time.Second)},
		{"nested model code", `{"response":{"error":{"code":"model_at_capacity"}}}`, now.Add(23 * time.Second).Format(http.TimeFormat), now.Add(23 * time.Second)},
		{"capacity message", `{"error":{"type":"rate_limit_error","message":"Service is at capacity"}}`, "5", now.Add(5 * time.Second)},
		{"generic 429 keeps exponential backoff", `{"error":{"code":"rate_limit_exceeded"}}`, "11", time.Time{}},
		{"generic 429 ignores long hint", `{"error":{"code":"rate_limit_exceeded"}}`, "86400", time.Time{}},
		{"invalid hint", `{"error":{"code":"turn_rate_limit_exceeded"}}`, "later", time.Time{}},
		{"zero hint", `{"error":{"code":"turn_rate_limit_exceeded"}}`, "0", time.Time{}},
		{"negative hint", `{"error":{"code":"turn_rate_limit_exceeded"}}`, "-3", time.Time{}},
		{"past date", `{"error":{"code":"turn_rate_limit_exceeded"}}`, now.Add(-time.Second).Format(http.TimeFormat), time.Time{}},
		{"overflow hint", `{"error":{"code":"turn_rate_limit_exceeded"}}`, "9223372036854775807", time.Time{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyHTTPResponseWithMetaAt(http.StatusTooManyRequests, map[string][]string{"retry-after": {tt.retryAfter}}, []byte(tt.body), now)
			if !got.ModelScoped || got.CredentialScoped || got.HasKeyCooldownUntil || got.HasChannelCooldownUntil || got.PreventKeyFallback {
				t.Fatalf("capacity scope=%+v", got)
			}
			if got.HasModelCooldownUntil != !tt.wantUntil.IsZero() || !got.ModelCooldownUntil.Equal(tt.wantUntil) {
				t.Fatalf("deadline=%v has=%v want=%v", got.ModelCooldownUntil, got.HasModelCooldownUntil, tt.wantUntil)
			}
		})
	}
	got := classifyHTTPResponseWithMetaAt(StatusSSEError, map[string][]string{"Retry-After": {"7"}}, []byte(`{"error":{"code":"turn_rate_limit_exceeded"}}`), now)
	if !got.ModelScoped || !got.ModelCooldownUntil.Equal(now.Add(7*time.Second)) {
		t.Fatalf("code-only SSE classification=%+v", got)
	}
}

func TestIsTransientCapacityError(t *testing.T) {
	for _, tt := range []struct {
		body string
		want bool
	}{
		{`{"error":{"code":"turn_rate_limit_exceeded"}}`, true},
		{`{"code":"model_is_at_capacity"}`, true},
		{`{"body":{"error":{"code":"model_at_capacity"}}}`, true},
		{`{"error":{"type":"rate_limit_error","message":"Service is at capacity"}}`, true},
		{`{"error":{"message":"The model is at capacity"}}`, true},
		{`{"error":{"code":"rate_limit_exceeded","type":"rate_limit_error","message":"Service is at capacity"}}`, false},
		{`{"error":{"code":"usage_limit_reached","message":"model is at capacity"}}`, false},
		{`{"error":{"message":"Service is at capacity"}}`, false},
		{`{"error":{"code":"turn_rate_limit_exceeded_extra"}}`, false},
	} {
		if got := IsTransientCapacityError([]byte(tt.body)); got != tt.want {
			t.Errorf("IsTransientCapacityError(%s)=%v want=%v", tt.body, got, tt.want)
		}
	}
}
