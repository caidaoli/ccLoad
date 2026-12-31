package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"ccLoad/internal/accioauth"
	"ccLoad/internal/anthropicauth"
	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/codebuddyauth"
	"ccLoad/internal/codexauth"
	"ccLoad/internal/config"
	"ccLoad/internal/cooldown"
	"ccLoad/internal/cursorauth"
	sdkv1 "ccLoad/internal/cursorauth/sdkgen/sdk/v1"
	"ccLoad/internal/loomyauth"
	"ccLoad/internal/model"
	"ccLoad/internal/oauthcost"
	"ccLoad/internal/storage"
	"ccLoad/internal/testutil"
	"ccLoad/internal/util"
	"ccLoad/internal/xaiauth"
	"ccLoad/internal/zaiauth"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

const antigravityCapacityBodyForAdminTest = `{"error":{"code":503,"message":"No capacity available for model gemini-3-flash on the server","status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED","domain":"cloudcode-pa.googleapis.com","metadata":{"error_number":"2010","model":"gemini-3-flash"}}]}}`

/**
 * @brief 模拟条件禁用写库失败，验证测试结果不会谎报渠道已禁用。
 */
type failingLoomyDisableStore struct {
	storage.Store ///< 复用底层存储，仅替换条件禁用的失败行为。
}

/**
 * @brief 模拟凭证匹配后的条件禁用持久化失败。
 * @param 1 未命名的 context.Context，表示存储操作上下文。
 * @param 2 未命名的 int64，表示渠道 ID。
 * @param 3 第一个未命名 string，表示认证类型。
 * @param 4 第二个未命名 string，表示要匹配的私有凭证快照。
 * @return 始终为 false，不修改底层渠道。
 * @return 始终返回模拟存储错误。
 * @note 参数标签按无名参数的位置编号；本替身仅用于满足存储接口。
 */
func (s *failingLoomyDisableStore) DisableOAuthChannelIfCredentialMatches(context.Context, int64, string, string) (bool, error) {
	return false, errors.New("forced disable failure")
}

/**
 * @brief 验证管理测试的 Loomy 协议、会话失效与并发重新登录保护。
 * @param t 当前测试上下文。
 */
func TestLoomyManagementWireAndRejection(t *testing.T) {
	for _, tc := range []struct {
		name                 string ///< 子用例名称。
		expired              bool   ///< 是否模拟明确会话失效。
		reauthorized         bool   ///< 是否在旧请求完成前重新登录。
		disableFailure       bool   ///< 是否模拟条件禁用写库失败。
		alreadyDisabled      bool   ///< 检测前渠道已禁用。
		disableDuringRequest bool   ///< 模拟管理员在请求期间禁用渠道。
		wantAction           string ///< 期望返回的实际冷却或禁用动作。
	}{
		{name: "success"},
		{name: "expired", expired: true, wantAction: "channel_disabled"},
		{name: "reauthorized", expired: true, reauthorized: true, wantAction: "credential_changed_no_cooldown"},
		{name: "disable_failure", expired: true, disableFailure: true, wantAction: "unknown_action"},
		{name: "already_disabled", expired: true, alreadyDisabled: true, wantAction: "unknown_action"},
		{name: "disabled_during_request", expired: true, disableDuringRequest: true, wantAction: "unknown_action"},
		{name: "reauthorized_and_disabled", expired: true, reauthorized: true, disableDuringRequest: true, wantAction: "credential_changed_no_cooldown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			/**
			 * @brief 固定管理测试会话，用于验证请求认证与旧凭证禁用保护。
			 */
			const session = "private-loomy-session"
			// 在启动后台任务前注入故障存储，避免测试自己改写运行中的共享依赖。
			srv := newInMemoryServerWithCustomStore(t, func(store storage.Store) storage.Store {
				if tc.disableFailure {
					return &failingLoomyDisableStore{Store: store}
				}
				return store
			})
			var cfg *model.Config
			checkinDay := time.Now().In(loomyLocation).Format("2006-01-02")
			reauthorized, err := (&loomyauth.Credential{Session: "new-loomy-session", UserID: "user", LastCheckinDay: checkinDay}).JSON()
			if err != nil {
				t.Fatal(err)
			}
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Header.Get("Token") != session || r.Header.Get("Authorization") != "Bearer "+session {
					t.Error("missing Loomy auth")
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.reauthorized {
					// 模拟旧检测仍在途时重登成功，通过持久状态和返回动作核验竞态。
					changed, err := srv.store.CompareAndSwapOAuthCredential(r.Context(), cfg.ID, model.AuthTypeLoomySession, cfg.OAuthCredential, reauthorized)
					if err != nil || !changed {
						t.Errorf("reauthorization changed=%v err=%v", changed, err)
					}
				}
				if tc.disableDuringRequest {
					// 禁用来自另一项管理员操作，检测不能把最终状态认领为自己的动作。
					current, err := srv.store.GetConfig(r.Context(), cfg.ID)
					if err != nil {
						t.Error(err)
						return
					}
					current.Enabled = false
					if _, err := srv.store.UpdateConfig(r.Context(), current.ID, current); err != nil {
						t.Error(err)
					}
				}
				if tc.expired {
					w.WriteHeader(403)
					_, _ = io.WriteString(w, `{"code":"100002"}`)
					return
				}
				_, _ = io.WriteString(w, `{"id":"chat-1","object":"chat.completion","model":"chat","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
			}))
			raw, err := (&loomyauth.Credential{Session: session, UserID: "user", LastCheckinDay: checkinDay}).JSON()
			if err != nil {
				t.Fatal(err)
			}
			cfg, err = srv.store.CreateConfig(context.Background(), &model.Config{Name: "loomy", AuthType: model.AuthTypeLoomySession, OAuthCredential: raw, Enabled: !tc.alreadyDisabled, CostMultiplier: 1,
				URLs: model.ChannelURLs{{URL: upstream.URL + "/api/v1/chat/completions", Exact: true, Protocols: []string{"openai"}}}, ModelEntries: []model.ModelEntry{{Model: "chat"}}, ProtocolTransformMode: model.ProtocolTransformModeLocal})
			if err != nil {
				t.Fatal(err)
			}
			testReq := &testutil.TestChannelRequest{Model: "chat", ClientProtocol: "openai", Content: "hello"}
			result := srv.testChannelAPIWithCooldownTarget(context.Background(), cfg, session, testReq, cooldown.NoKeyIndex, true)
			result = srv.applyChannelTestResultCooldown(context.Background(), cfg, cooldown.NoKeyIndex, testReq, true, result)
			if result["success"] != !tc.expired || calls.Load() != 1 {
				t.Fatalf("result=%v calls=%d", result, calls.Load())
			}
			if !tc.expired {
				headers, _ := result["upstream_request_headers"].(map[string]string)
				if headers["Token"] == session || headers["Authorization"] == "Bearer "+session || headers["Token"] == "" {
					t.Fatal("session leaked from management test")
				}
			}
			stored, err := srv.store.GetConfig(context.Background(), cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantEnabled := (!tc.expired || tc.reauthorized || tc.disableFailure) && !tc.alreadyDisabled && !tc.disableDuringRequest
			if stored.Enabled != wantEnabled {
				t.Fatalf("enabled=%v, want %v", stored.Enabled, wantEnabled)
			}
			if tc.expired && result["cooldown_action"] != tc.wantAction {
				t.Fatalf("action=%v, want %s", result["cooldown_action"], tc.wantAction)
			}
			if tc.reauthorized && stored.OAuthCredential != reauthorized {
				t.Fatal("old test must preserve the reauthorized credential")
			}
		})
	}
}

func TestAdminTestAccioCapturesNativeWire(t *testing.T) {
	t.Parallel()
	for _, debugEnabled := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			for _, networkFailure := range []bool{false, true} {
				t.Run(fmt.Sprintf("debug=%v/stream=%v/networkFailure=%v", debugEnabled, stream, networkFailure), func(t *testing.T) {
					t.Parallel()
					srv := newInMemoryServerWithSettings(t, map[string]string{"debug_log_enabled": strconv.FormatBool(debugEnabled)})
					cfg := newAccioChannel("Accio", accioTestCredential(t, "global", "native-access-secret"))
					credential, err := accioauth.ParseCredential([]byte(cfg.OAuthCredential))
					if err != nil {
						t.Fatal(err)
					}
					credential.SGCookie = "native-session-cookie-value"
					cfg.OAuthCredential, err = credential.JSON()
					if err != nil {
						t.Fatal(err)
					}
					cfg.ModelEntries = []model.ModelEntry{{Model: "accio-test"}}
					cfg.CustomRequestRules = &model.CustomRequestRules{Headers: []model.CustomHeaderRule{{Action: model.RuleActionOverride, Name: "utdid", Value: "native-device-secret"}}}
					var wireURL string
					var wireHeaders http.Header
					var wireBody map[string]any
					accioTestClient(srv, func(req *http.Request) (*http.Response, error) {
						switch req.URL.Path {
						case "/api/llm/config":
							return accioTestResponse(req, http.StatusOK, accioTestCatalog), nil
						case "/api/adk/llm/generateContent":
							wireURL, wireHeaders = req.URL.String(), req.Header.Clone()
							if err := json.NewDecoder(req.Body).Decode(&wireBody); err != nil {
								t.Fatal(err)
							}
							if networkFailure {
								return nil, errors.New("connection reset by peer")
							}
							return accioTestResponse(req, http.StatusOK, accioTestCompletion), nil
						default:
							t.Fatalf("unexpected upstream path %s", req.URL.Path)
							return nil, errors.New("unexpected upstream path")
						}
					})
					result := srv.testChannelAPI(context.Background(), cfg, "native-access-secret", &testutil.TestChannelRequest{
						Model: "accio-test", ClientProtocol: "openai", Content: "hello", Stream: stream,
						Headers: map[string]string{"utDID": "client-device-secret"},
					})
					if result["success"] != !networkFailure {
						t.Fatalf("success=%v error=%v", result["success"], result["error"])
					}
					if wireURL == "" || result["upstream_request_url"] != wireURL {
						t.Fatalf("diagnostic URL=%v, want native URL=%s", result["upstream_request_url"], wireURL)
					}
					headers, _ := result["upstream_request_headers"].(map[string]string)
					wantHeaders := flattenHeader(wireHeaders)
					wantHeaders["Utdid"] = "******"
					wantHeaders["Sgcookie"] = "nati******alue"
					if !reflect.DeepEqual(headers, wantHeaders) || !strings.HasPrefix(headers["User-Agent"], "Mozilla/5.0 ") || strings.Contains(strings.ToLower(headers["User-Agent"]), "ccload") || headers["Authorization"] != "" || wireHeaders.Get("utdid") == "" || wireHeaders.Get("utdid") == "******" || wireHeaders.Get("sgcookie") != credential.SGCookie {
						t.Fatal("diagnostic headers differ from the native request beyond device redaction")
					}
					if wireBody["token"] != "native-access-secret" {
						t.Fatal("diagnostic capture changed the actual authentication token")
					}
					body, _ := result["upstream_request_body"].(string)
					var diagnosticBody map[string]any
					if err := json.Unmarshal([]byte(body), &diagnosticBody); err != nil {
						t.Fatal(err)
					}
					if diagnosticBody["token"] != "******" {
						t.Fatal("native authentication token was not redacted")
					}
					wireBody["token"] = "******"
					if !reflect.DeepEqual(diagnosticBody, wireBody) {
						t.Fatal("diagnostic body differs from the native request beyond redaction")
					}
					debug, _ := result["debug_data"].(*model.DebugLogEntry)
					if debugEnabled {
						if debug == nil || debug.ReqURL != wireURL || string(debug.ReqBody) != body || !debug.ProtocolTransformed || !gjson.GetBytes(debug.OriginalReqBody, "messages").Exists() {
							t.Fatal("debug log did not capture native wire and original client request")
						}
						var debugHeaders map[string]string
						if err := json.Unmarshal([]byte(debug.ReqHeaders), &debugHeaders); err != nil || !reflect.DeepEqual(debugHeaders, headers) {
							t.Fatal("debug log headers differ from the native request")
						}
					} else if debug != nil {
						t.Fatal("debug logging enabled unexpectedly")
					}
					encoded, err := json.Marshal(result)
					if err != nil {
						t.Fatal(err)
					}
					if strings.Contains(string(encoded), "native-access-secret") || strings.Contains(string(encoded), "refresh-secret") || strings.Contains(string(encoded), "client-device-secret") || strings.Contains(string(encoded), wireHeaders.Get("utdid")) {
						t.Fatal("credential leaked in diagnostics")
					}
					if strings.Contains(string(encoded), credential.SGCookie) {
						t.Fatal("session cookie leaked in diagnostics")
					}
				})
			}
		}
	}
}

func TestCodeBuddySystemSensitiveWordsOnWire(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%v", enabled), func(t *testing.T) {
			t.Parallel()
			messages := []map[string]any{
				{"role": "system", "content": "Claude API C\u034Flaude"},
				{"role": "developer", "content": []any{map[string]any{"type": "text", "text": "claude API"}}},
				{"role": "user", "content": "Claude API"},
				{"role": "assistant", "content": "Claude API", "tool_calls": []any{map[string]any{"id": "call-1", "type": "function", "function": map[string]any{"name": "API", "arguments": `{"text":"Claude"}`}}}},
				{"role": "tool", "tool_call_id": "call-1", "content": "Claude API"},
			}
			raw, err := json.Marshal(messages)
			if err != nil {
				t.Fatal(err)
			}
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Messages []map[string]any `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				var want []map[string]any
				if err := json.Unmarshal(raw, &want); err != nil {
					t.Error(err)
				}
				want[1]["role"] = "system"
				if enabled {
					want[0]["content"] = "C\u034Flaude A\u034FPI C\u034Flaude"
					want[1]["content"].([]any)[0].(map[string]any)["text"] = "c\u034Flaude A\u034FPI"
				}
				if !reflect.DeepEqual(request.Messages, want) {
					t.Errorf("wire messages = %+v, want %+v", request.Messages, want)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer upstream.Close()
			srv := newInMemoryServer(t)
			srv.antigravityPromptMatcher = nil
			if enabled {
				srv.antigravityPromptMatcher = buildAntigravitySensitiveWordMatcher([]string{"Claude", "API"})
			}
			credential, _ := (&codebuddyauth.Credential{AccessToken: "access"}).JSON()
			cfg := newCodeBuddyChannel("CodeBuddy", credential)
			cfg.URLs[0].URL = upstream.URL + "/v2/chat/completions"
			cfg.CustomRequestRules = &model.CustomRequestRules{Body: []model.CustomBodyRule{{Action: model.RuleActionOverride, Path: "messages", Value: raw}}}
			result := srv.testChannelAPI(context.Background(), cfg, "access", &testutil.TestChannelRequest{Model: "hy3", ClientProtocol: "openai", Content: "test"})
			if result["success"] != true {
				t.Fatalf("test failed: %+v", result)
			}
		})
	}
}

/**
 * @brief 验证管理测试的上游请求编码及 CodeBuddy 聊天模板兼容性。
 * @param t 测试上下文。
 */
func TestCodeBuddyAdminWireAndTemplateCompatibility(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string ///< 测试的出站地址类型。
		baseURL  string ///< 凭证发行地址，空串沿用国内站。
		endpoint string ///< 管理测试配置的精确 URL。
		effort   string ///< 渠道覆盖的思考档位，空串沿用默认值。
	}{
		{name: "domestic", endpoint: codebuddyauth.CompletionsURL + "?source=admin"},
		{name: "international", baseURL: codebuddyauth.InternationalBaseURL, endpoint: codebuddyauth.InternationalCompletionsURL, effort: "low"},
		{name: "custom", endpoint: "https://custom.example/v2/chat/completions", effort: "none"},
		{name: "other domestic path", endpoint: codebuddyauth.BaseURL + "/custom/chat", effort: "high"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				t.Parallel()
				upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, err := readGzipCodeBuddyTestRequest(r)
					if err != nil {
						t.Errorf("read upstream request: %v", err)
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					if !gjson.GetBytes(body, "stream").Bool() {
						t.Error("admin upstream not streaming")
					}
					actual := gjson.GetBytes(body, "reasoning_effort").String()
					want := tc.effort
					if want == "" {
						want = "high"
					}
					if actual != want {
						t.Errorf("effort=%q want=%q body=%s", actual, want, body)
					}
					messages := gjson.GetBytes(body, "messages").Array()
					if len(messages) == 0 {
						t.Error("missing messages")
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					if role := messages[0].Get("role").String(); role != "system" {
						t.Errorf("first message role = %q, want system", role)
					}
					if prompt := messages[0].Get("content").String(); prompt != codeBuddyDefaultSystemPrompt {
						t.Errorf("default system prompt = %q, want %q", prompt, codeBuddyDefaultSystemPrompt)
					}
					var texts []string
					for _, message := range messages {
						texts = append(texts, message.Get("content").String())
					}
					joined := strings.Join(texts, "\n")
					if !strings.Contains(joined, "You are CodeBuddy Code.You are an interactive CLI tool that helps users with software engineering tasks.\nDefault branch (you will usually use this for PRs)") || strings.Contains(joined, "You are Claude Code") {
						t.Errorf("template not rewritten: %s", body)
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"id\":\"c\",\"model\":\"hy3\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				}))
				defer upstream.Close()
				srv := newInMemoryServer(t)
				srv.client = codeBuddyTestUpstreamClient(upstream, tc.endpoint)
				credential, err := (&codebuddyauth.Credential{AccessToken: "access", RefreshToken: "refresh", BaseURL: tc.baseURL}).JSON()
				if err != nil {
					t.Fatal(err)
				}
				cfg := newCodeBuddyChannel("CodeBuddy", credential)
				cfg.URLs[0].URL = tc.endpoint
				if tc.effort != "" {
					cfg.CustomRequestRules = &model.CustomRequestRules{Body: []model.CustomBodyRule{{Action: model.RuleActionOverride, Path: "reasoning_effort", Value: json.RawMessage(fmt.Sprintf("%q", tc.effort))}}}
				}
				result := srv.testChannelAPI(context.Background(), cfg, "access", &testutil.TestChannelRequest{Model: "hy3", ClientProtocol: "openai", Stream: stream, Content: "You are Claude Code, Anthropic's official CLI for Claude.\nMain branch (you will usually use this for PRs)"})
				if result["success"] != true {
					t.Fatalf("test failed: %+v", result)
				}
				headers, _ := result["upstream_request_headers"].(map[string]string)
				if headers["X-Refresh-Token"] == "refresh" {
					t.Error("refresh token leaked in debug response")
				}
			})
		}
	}
}

/**
 * @brief 验证管理侧遇到 CodeBuddy 请求解码错误后重放相同正文，并将成功降级复用到普通代理。
 * @param t 测试上下文。
 */
func TestCodeBuddyAdminCompressionFallback(t *testing.T) {
	t.Parallel()
	credential, err := (&codebuddyauth.Credential{AccessToken: "access"}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	const endpoint = "https://custom.example/gateway/chat"
	env := setupProxyTestEnv(t, []testChannel{{name: "codebuddy", models: "hy3", authType: model.AuthTypeCodeBuddyOAuth, oauthCredential: credential}}, map[int]string{0: endpoint + "#"})
	configs, err := env.store.ListConfigs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var attempts []codeBuddyCompressionTestAttempt
	env.server.client = codeBuddyCompressionTestClient(&attempts, func(w http.ResponseWriter, attempt int) {
		if attempt == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"code":11101,"msg":"unmarshal chat params failed: invalid character '\u001f' looking for beginning of value"}`)
			return
		}
		writeCodeBuddyCommaRetrySuccess(w)
	})
	result := env.server.testChannelAPI(t.Context(), configs[0], "access",
		&testutil.TestChannelRequest{Model: "hy3", ClientProtocol: "openai", Content: "hello"})
	if result["success"] != true || len(attempts) != 2 {
		t.Fatalf("channel test result=%+v attempts=%d", result, len(attempts))
	}
	if attempts[0].encoding != "gzip" || attempts[1].encoding != "" || !bytes.Equal(attempts[0].body, attempts[1].body) {
		t.Fatalf("channel test did not replay the same body uncompressed: first encoding=%q body=%s; replay encoding=%q body=%s", attempts[0].encoding, attempts[0].body, attempts[1].encoding, attempts[1].body)
	}
	response := doProxyRequest(t, env.engine, "/v1/chat/completions", map[string]any{
		"model": "hy3", "messages": []map[string]string{{"role": "user", "content": "hello"}},
	}, nil)
	if response.Code != http.StatusOK || len(attempts) != 3 {
		t.Fatalf("proxy after channel-test fallback: status=%d attempts=%d body=%s", response.Code, len(attempts), response.Body.String())
	}
	if attempts[2].encoding != "" {
		t.Fatalf("proxy did not reuse channel-test fallback: encoding=%q", attempts[2].encoding)
	}
}

func createCodexOAuthChannelForAdminTest(t testing.TB, srv *Server, upstreamURL string) *model.Config {
	t.Helper()
	credential := &codexauth.Credential{
		Type:         "codex",
		AccessToken:  "at-admin-test",
		RefreshToken: "rt-admin-test",
		Expired:      time.Now().UTC().Add(7 * 24 * time.Hour).Format(time.RFC3339),
		AccountID:    "account-admin-test",
	}
	payload, err := credential.JSON()
	if err != nil {
		t.Fatalf("encode Codex credential: %v", err)
	}
	created, err := srv.store.CreateConfig(context.Background(), &model.Config{
		Name:                  "codex-oauth-admin-test",
		AuthType:              model.AuthTypeCodexOAuth,
		OAuthCredential:       payload,
		URLs:                  model.ChannelURLs{{URL: upstreamURL, Exact: true, Protocols: []string{util.ProtocolCodex}}},
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-5.6-sol"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig Codex OAuth channel: %v", err)
	}
	return created
}

/**
 * @brief 创建管理端测试使用的 Antigravity OAuth 渠道。
 * @param t 测试上下文。
 * @param srv 提供测试存储的服务。
 * @param upstreamURLs 该渠道按配置顺序尝试的上游地址。
 * @return 已存储的渠道。
 */
func createAntigravityOAuthChannelForAdminTest(t testing.TB, srv *Server, upstreamURLs ...string) *model.Config {
	t.Helper()
	credential := &antigravityauth.Credential{
		Type: antigravityauth.ChannelType, AccessToken: "at-gravity-admin", RefreshToken: "rt-gravity-admin",
		Expired: time.Now().UTC().Add(7 * 24 * time.Hour).Format(time.RFC3339),
		Email:   "gravity-admin@example.com", ProjectID: "gravity-admin-project",
	}
	payload, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	urls := make(model.ChannelURLs, len(upstreamURLs))
	for i, upstreamURL := range upstreamURLs {
		urls[i] = model.ChannelURL{URL: upstreamURL, Protocols: []string{util.ProtocolGemini}}
	}
	created, err := srv.store.CreateConfig(context.Background(), &model.Config{
		Name: "antigravity-oauth-admin-test", AuthType: model.AuthTypeAntigravityOAuth, OAuthCredential: payload,
		URLs:                  urls,
		ProtocolTransformMode: model.ProtocolTransformModeLocal,
		ModelEntries:          []model.ModelEntry{{Model: "gemini-3-flash"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func createXAIOAuthChannelForAdminTest(t testing.TB, srv *Server, upstreamURL string) *model.Config {
	t.Helper()
	credential := &xaiauth.Credential{
		Type: xaiauth.ChannelType, AuthKind: "oauth", AccessToken: "at-xai-admin", RefreshToken: "rt-xai-admin",
		TokenType: "Bearer", Expired: time.Now().UTC().Add(6 * time.Hour).Format(time.RFC3339),
		TokenEndpoint: xaiauth.TokenURL, BaseURL: xaiauth.CLIBaseURL,
	}
	payload, err := credential.JSON()
	if err != nil {
		t.Fatalf("encode xAI credential: %v", err)
	}
	created, err := srv.store.CreateConfig(context.Background(), &model.Config{
		Name: "xai-oauth-admin-test", AuthType: model.AuthTypeXAIOAuth, OAuthCredential: payload,
		URLs:                  model.ChannelURLs{{URL: upstreamURL, Protocols: []string{util.ProtocolCodex}}},
		ProtocolTransformMode: model.ProtocolTransformModeLocal,
		ModelEntries:          []model.ModelEntry{{Model: "grok-4.5"}}, Enabled: true, Websockets: true,
	})
	if err != nil {
		t.Fatalf("CreateConfig xAI OAuth channel: %v", err)
	}
	return created
}

func replaceXAIOAuthCredentialForAdminTest(
	t testing.TB,
	srv *Server,
	cfg *model.Config,
	accessToken, refreshToken string,
	expiresAt time.Time,
) *model.Config {
	t.Helper()
	credential := &xaiauth.Credential{
		Type: xaiauth.ChannelType, AuthKind: "oauth", AccessToken: accessToken, RefreshToken: refreshToken,
		TokenType: "Bearer", Expired: expiresAt.UTC().Format(time.RFC3339),
		TokenEndpoint: xaiauth.TokenURL, BaseURL: xaiauth.CLIBaseURL,
	}
	payload, err := credential.JSON()
	if err != nil {
		t.Fatalf("encode replacement xAI credential: %v", err)
	}
	updated, err := srv.store.CompareAndSwapOAuthCredential(
		context.Background(), cfg.ID, model.AuthTypeXAIOAuth, cfg.OAuthCredential, payload,
	)
	if err != nil || !updated {
		t.Fatalf("replace xAI credential: updated=%v err=%v", updated, err)
	}
	reloaded, err := srv.store.GetConfig(context.Background(), cfg.ID)
	if err != nil {
		t.Fatalf("reload replaced xAI credential: %v", err)
	}
	return reloaded
}

func createAnthropicOAuthChannelForAdminTest(t testing.TB, srv *Server, upstreamURL string) *model.Config {
	t.Helper()
	payload, err := (&anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "at-anthropic-admin", RefreshToken: "rt-anthropic-admin",
		Expired: time.Now().UTC().Add(7 * 24 * time.Hour).Format(time.RFC3339), AccountUUID: "anthropic-admin-account",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	created, err := srv.store.CreateConfig(context.Background(), &model.Config{
		Name: "anthropic-oauth-admin-test", AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: payload,
		URLs:                  model.ChannelURLs{{URL: upstreamURL, Protocols: []string{util.ProtocolAnthropic}}},
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		ModelEntries:          []model.ModelEntry{{Model: "claude-sonnet-4-5"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func createCursorOAuthChannelForAdminTest(t testing.TB, srv *Server, upstreamURL string) *model.Config {
	t.Helper()
	payload, err := (&cursorauth.Credential{
		AccessToken: "tok", APIKey: "cursor-user-key", Email: "user@example.com",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	created, err := srv.store.CreateConfig(context.Background(), &model.Config{
		Name:                  "cursor-oauth-admin-test",
		AuthType:              model.AuthTypeCursorOAuth,
		OAuthCredential:       payload,
		URLs:                  model.ChannelURLs{{URL: upstreamURL, Protocols: []string{util.ProtocolAnthropic, util.ProtocolOpenAI}}},
		ProtocolTransformMode: model.ProtocolTransformModeLocal,
		ModelEntries:          []model.ModelEntry{{Model: "grok-4.6"}, {Model: "composer-2.5"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func TestOAuthCredentialCleanupQueueUsesPriorityThenChannelName(t *testing.T) {
	t.Parallel()
	arrivals := make(chan string, 10)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseAll)

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrivals <- strings.TrimPrefix(r.URL.Path, "/")
		<-release
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-cleanup-order\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
	}))

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	type channelSpec struct {
		name     string
		priority int
	}
	// Deliberately insert in the opposite of the required queue order so this
	// test observes the public cleanup behavior instead of storage row order.
	specs := []channelSpec{
		{name: "priority-low", priority: 10},
		{name: "name-z", priority: 20},
		{name: "name-y", priority: 20},
		{name: "priority-high-z", priority: 30},
		{name: "name-x", priority: 20},
		{name: "name-w", priority: 20},
		{name: "name-v", priority: 20},
		{name: "name-b", priority: 20},
		{name: "name-a", priority: 20},
		{name: "priority-high-a", priority: 30},
	}
	for _, spec := range specs {
		credential, err := (&codexauth.Credential{
			Type: codexauth.ChannelType, AccessToken: "at-" + spec.name,
			RefreshToken: "rt-" + spec.name, Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			AccountID: "account-" + spec.name,
		}).JSON()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := srv.store.CreateConfig(context.Background(), &model.Config{
			Name: spec.name, AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credential,
			URLs: model.ChannelURLs{{
				URL: upstream.URL + "/" + spec.name, Exact: true, Protocols: []string{util.ProtocolCodex},
			}},
			ProtocolTransformMode: model.ProtocolTransformModeUpstream,
			ModelEntries:          []model.ModelEntry{{Model: "gpt-order"}},
			Priority:              spec.priority,
			Enabled:               true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	req := newRequest(http.MethodPost, "/admin/oauth/credentials/cleanup/jobs", strings.NewReader(
		`{"auth_type":"codex_oauth","model":"gpt-order"}`,
	))
	req.Header.Set("Content-Type", "application/json")
	c, w := newTestContext(t, req)
	srv.HandleStartOAuthCredentialCleanupJob(c)
	if w.Code != http.StatusAccepted {
		t.Fatalf("start cleanup status=%d body=%s", w.Code, w.Body.String())
	}
	var response struct {
		Success bool                           `json:"success"`
		Data    oauthCredentialCleanupJobStart `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if !response.Success || response.Data.Total != len(specs) {
		t.Fatalf("cleanup start=%+v", response)
	}

	firstWave := make(map[string]struct{}, oauthCredentialCleanupWorkers)
	deadline := time.After(5 * time.Second)
	for len(firstWave) < oauthCredentialCleanupWorkers {
		select {
		case name := <-arrivals:
			firstWave[name] = struct{}{}
		case <-deadline:
			t.Fatalf("first cleanup wave=%v", firstWave)
		}
	}
	wantFirstWave := map[string]struct{}{
		"priority-high-a": {},
		"priority-high-z": {},
		"name-a":          {},
		"name-b":          {},
		"name-v":          {},
		"name-w":          {},
		"name-x":          {},
		"name-y":          {},
	}
	if !reflect.DeepEqual(firstWave, wantFirstWave) {
		t.Fatalf("first cleanup wave=%v, want %v", firstWave, wantFirstWave)
	}
	select {
	case name := <-arrivals:
		t.Fatalf("channel %q started before a higher-ranked worker slot completed", name)
	case <-time.After(100 * time.Millisecond):
	}

	releaseAll()
	var view oauthCredentialCleanupJobView
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		var err error
		view, _, err = srv.oauthCredentialCleanupJobs.Get(response.Data.JobID, 0)
		if err != nil {
			t.Fatal(err)
		}
		if view.Status != oauthCredentialCleanupJobRunning {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if view.Status != oauthCredentialCleanupJobSucceeded {
		t.Fatalf("cleanup status=%q error=%q", view.Status, view.Error)
	}
}

func TestOAuthCredentialCleanupRunsConcurrentlyAndDeletesOnlyRefreshFailures(t *testing.T) {
	t.Parallel()
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var healthyArrivals atomic.Int32
	releaseHealthy := make(chan struct{})
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/reject", "/reject-empty-401", "/transient", "/refreshed-reject":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"type":"authentication_error","message":"expired"}}`)
			return
		case "/refresh-other":
			if !strings.Contains(r.Header.Get("Authorization"), "at-cleanup-refresh-other-next") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"type":"authentication_error","message":"expired"}}`)
				return
			}
			fallthrough
		case "/healthy-1", "/healthy-2", "/healthy-expired":
			current := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				seen := maxInFlight.Load()
				if current <= seen || maxInFlight.CompareAndSwap(seen, current) {
					break
				}
			}
			if healthyArrivals.Add(1) == 2 {
				close(releaseHealthy)
			}
			select {
			case <-releaseHealthy:
			case <-time.After(time.Second):
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-cleanup\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
			return
		default:
			http.NotFound(w, r)
		}
	}))

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	var refreshAttempts atomic.Int32
	refreshClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		refreshAttempts.Add(1)
		_ = parseTokenRequestForm(req)
		statusCode := http.StatusBadRequest
		responseBody := `{"error":"invalid_grant"}`
		switch req.Form.Get("refresh_token") {
		case "rt-cleanup-rejected-empty-401":
			statusCode = http.StatusUnauthorized
			responseBody = ""
		// A transient renewal outage must still verify the existing token,
		// even when its recorded expiry has passed.
		case "rt-cleanup-transient", "rt-cleanup-healthy-expired":
			statusCode = http.StatusServiceUnavailable
			responseBody = `{"error":"temporarily_unavailable"}`
		case "rt-cleanup-expired-refreshed-rejected":
			statusCode = http.StatusOK
			responseBody = `{"access_token":"at-cleanup-expired-refreshed-rejected-next","refresh_token":"rt-cleanup-rotated","expires_in":3600}`
		case "rt-cleanup-refresh-other":
			statusCode = http.StatusOK
			responseBody = `{"access_token":"at-cleanup-refresh-other-next","refresh_token":"rt-cleanup-refresh-other-next","expires_in":3600}`
		}
		return &http.Response{
			StatusCode: statusCode,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(responseBody)),
			Request:    req,
		}, nil
	})}
	refreshService := codexauth.NewService(refreshClient)
	refreshService.TokenURL = "https://oauth.test/token"
	srv.codexCredentials.service = refreshService
	srv.codexCredentials.clientFor = func(*model.Config) *http.Client { return refreshClient }

	createChannel := func(name, endpoint string, models []model.ModelEntry, scheduledModel string) *model.Config {
		t.Helper()
		expiresAt := time.Now().UTC().Add(7 * 24 * time.Hour)
		if strings.Contains(name, "expired") {
			expiresAt = time.Now().UTC().Add(-time.Hour)
		}
		credential, err := (&codexauth.Credential{
			Type: codexauth.ChannelType, AccessToken: "at-" + name, RefreshToken: "rt-" + name,
			Expired: expiresAt.Format(time.RFC3339), AccountID: "account-" + name,
		}).JSON()
		if err != nil {
			t.Fatal(err)
		}
		created, err := srv.store.CreateConfig(context.Background(), &model.Config{
			Name: name, AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credential,
			URLs:                  model.ChannelURLs{{URL: endpoint, Exact: true, Protocols: []string{util.ProtocolCodex}}},
			ProtocolTransformMode: model.ProtocolTransformModeUpstream,
			ModelEntries:          models,
			ScheduledCheckModel:   scheduledModel,
			Enabled:               true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return created
	}

	rejected := createChannel("cleanup-rejected", upstream.URL+"/reject", []model.ModelEntry{{Model: "gpt-5.4"}}, "")
	rejectedEmpty401 := createChannel("cleanup-rejected-empty-401", upstream.URL+"/reject-empty-401", []model.ModelEntry{{Model: "gpt-5.4"}}, "")
	transientRefresh := createChannel("cleanup-transient", upstream.URL+"/transient", []model.ModelEntry{{Model: "gpt-5.4"}}, "")
	healthyOne := createChannel("cleanup-healthy-1", upstream.URL+"/healthy-1", []model.ModelEntry{{Model: "gpt-5.4"}, {Model: "gpt-preferred"}}, "gpt-preferred")
	createChannel("cleanup-healthy-2", upstream.URL+"/healthy-2", []model.ModelEntry{{Model: "gpt-5.4"}}, "")
	expiredButUsable := createChannel("cleanup-healthy-expired", upstream.URL+"/healthy-expired", []model.ModelEntry{{Model: "gpt-5.4"}}, "")
	refreshedRejected := createChannel("cleanup-expired-refreshed-rejected", upstream.URL+"/refreshed-reject", []model.ModelEntry{{Model: "gpt-5.4"}}, "")
	networkFailure := createChannel("cleanup-network", "http://127.0.0.1:1/v1/responses", []model.ModelEntry{{Model: "gpt-5.4"}}, "")
	excludedModel := createChannel("cleanup-other-model", upstream.URL+"/healthy-2", []model.ModelEntry{{Model: "gpt-other"}}, "")
	refreshedOtherModel := createChannel("cleanup-refresh-other", upstream.URL+"/refresh-other", []model.ModelEntry{{Model: "gpt-other"}}, "")
	optionsRequest := newRequest(http.MethodGet, "/admin/oauth/credentials/cleanup/options?auth_type=codex_oauth", nil)
	optionsContext, optionsResponse := newTestContext(t, optionsRequest)
	srv.HandleOAuthCredentialCleanupOptions(optionsContext)
	if optionsResponse.Code != http.StatusOK {
		t.Fatalf("cleanup options status=%d body=%s", optionsResponse.Code, optionsResponse.Body.String())
	}
	var optionsPayload struct {
		Success bool                          `json:"success"`
		Data    oauthCredentialCleanupOptions `json:"data"`
	}
	if err := json.Unmarshal(optionsResponse.Body.Bytes(), &optionsPayload); err != nil {
		t.Fatalf("decode cleanup options: %v", err)
	}
	if !optionsPayload.Success || optionsPayload.Data.AuthType != model.AuthTypeCodexOAuth ||
		optionsPayload.Data.ChannelCount != 10 ||
		!reflect.DeepEqual(optionsPayload.Data.Models, []string{"gpt-5.4", "gpt-other", "gpt-preferred"}) {
		t.Fatalf("cleanup options=%+v", optionsPayload)
	}

	startCleanup := func() oauthCredentialCleanupJobStart {
		t.Helper()
		req := newRequest(http.MethodPost, "/admin/oauth/credentials/cleanup/jobs", strings.NewReader(
			`{"auth_type":"codex_oauth","model":"gpt-5.4","action":"delete"}`,
		))
		req.Header.Set("Idempotency-Key", "cleanup-test-request")
		req.Header.Set("Content-Type", "application/json")
		c, w := newTestContext(t, req)
		srv.HandleStartOAuthCredentialCleanupJob(c)
		if w.Code != http.StatusAccepted {
			t.Fatalf("start cleanup status=%d body=%s", w.Code, w.Body.String())
		}
		var response struct {
			Success bool                           `json:"success"`
			Data    oauthCredentialCleanupJobStart `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode cleanup start: %v", err)
		}
		if !response.Success || response.Data.JobID == "" {
			t.Fatalf("invalid cleanup start response: %s", w.Body.String())
		}
		return response.Data
	}
	started := startCleanup()
	if started.Total != 10 || started.AuthType != model.AuthTypeCodexOAuth || started.Model != "gpt-5.4" ||
		started.Action != oauthCredentialCleanupActionDelete {
		t.Fatalf("cleanup selection=%+v", started)
	}
	recovered := startCleanup()
	if recovered != started {
		t.Fatalf("idempotent start=%+v, want %+v", recovered, started)
	}
	actionConflictReq := newRequest(http.MethodPost, "/admin/oauth/credentials/cleanup/jobs", strings.NewReader(
		`{"auth_type":"codex_oauth","model":"gpt-5.4","action":"disable"}`,
	))
	actionConflictReq.Header.Set("Idempotency-Key", "cleanup-test-request")
	actionConflictReq.Header.Set("Content-Type", "application/json")
	actionConflictContext, actionConflictResponse := newTestContext(t, actionConflictReq)
	srv.HandleStartOAuthCredentialCleanupJob(actionConflictContext)
	if actionConflictResponse.Code != http.StatusConflict {
		t.Fatalf("idempotency action conflict status=%d body=%s", actionConflictResponse.Code, actionConflictResponse.Body.String())
	}
	conflictReq := newRequest(http.MethodPost, "/admin/oauth/credentials/cleanup/jobs", strings.NewReader(
		`{"auth_type":"codex_oauth","model":"gpt-other","action":"delete"}`,
	))
	conflictReq.Header.Set("Idempotency-Key", "cleanup-test-request")
	conflictReq.Header.Set("Content-Type", "application/json")
	conflictContext, conflictResponse := newTestContext(t, conflictReq)
	srv.HandleStartOAuthCredentialCleanupJob(conflictContext)
	if conflictResponse.Code != http.StatusConflict {
		t.Fatalf("idempotency conflict status=%d body=%s", conflictResponse.Code, conflictResponse.Body.String())
	}

	var view oauthCredentialCleanupJobView
	var err error
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		view, _, err = srv.oauthCredentialCleanupJobs.Get(started.JobID, 0)
		if err != nil {
			t.Fatal(err)
		}
		if view.Status != oauthCredentialCleanupJobRunning {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if view.Status != oauthCredentialCleanupJobSucceeded {
		t.Fatalf("cleanup status=%q error=%q events=%+v", view.Status, view.Error, view.Events)
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("healthy channel tests were not concurrent: max_in_flight=%d", maxInFlight.Load())
	}
	if refreshAttempts.Load() != 7 {
		t.Fatalf("refresh attempts=%d, want 7", refreshAttempts.Load())
	}
	if _, err := srv.store.GetConfig(context.Background(), rejected.ID); err == nil {
		t.Fatal("channel whose 401 refresh failed was not deleted")
	}
	if _, err := srv.store.GetConfig(context.Background(), rejectedEmpty401.ID); err == nil {
		t.Fatal("channel whose refresh endpoint returned an empty 401 was not deleted")
	}
	if _, err := srv.store.GetConfig(context.Background(), networkFailure.ID); err != nil {
		t.Fatalf("network failure must not delete its channel: %v", err)
	}
	if _, err := srv.store.GetConfig(context.Background(), transientRefresh.ID); err != nil {
		t.Fatalf("transient refresh failure must not delete its channel: %v", err)
	}
	if _, err := srv.store.GetConfig(context.Background(), expiredButUsable.ID); err != nil {
		t.Fatalf("an expired credential whose existing access token still works must be kept: %v", err)
	}
	if _, err := srv.store.GetConfig(context.Background(), refreshedRejected.ID); err == nil {
		t.Fatal("channel tested with an eagerly refreshed credential was not deleted after that refresh token was rejected")
	}
	if _, err := srv.store.GetConfig(context.Background(), excludedModel.ID); err != nil {
		t.Fatalf("all channels of the selected auth type must be tested: %v", err)
	}

	var complete oauthCredentialCleanupEvent
	foundPreferredModel := false
	foundNonSupportingChannel := false
	foundUnsupportedRetest := false
	for _, event := range view.Events {
		if event.Event == "testing" && event.ChannelID == healthyOne.ID {
			foundPreferredModel = event.Model == "gpt-5.4" && len(event.Models) == 2
		}
		if event.Event == "testing" && event.ChannelID == excludedModel.ID {
			foundNonSupportingChannel = event.Model == "gpt-5.4"
		}
		if event.Event == "retesting" && event.ChannelID == refreshedOtherModel.ID {
			foundUnsupportedRetest = event.Model == "gpt-5.4"
		}
		if event.Event == "complete" {
			complete = event
		}
	}
	if !foundPreferredModel {
		t.Fatal("cleanup did not list supported models and select the configured test model")
	}
	if !foundNonSupportingChannel {
		t.Fatal("cleanup did not test a same-auth-type channel lacking the selected model")
	}
	if !foundUnsupportedRetest {
		t.Fatal("cleanup did not retest the selected model after refreshing a channel that lacks it")
	}
	if complete.Deleted != 3 || complete.Healthy != 4 || complete.Refreshed != 1 || complete.Failed != 2 || complete.Processed != 10 {
		t.Fatalf("cleanup summary=%+v", complete)
	}

	resumeAfter := complete.Sequence - 1
	c, w := newTestContext(t, newRequest(http.MethodGet, fmt.Sprintf("/admin/oauth/credentials/cleanup/jobs/%s/stream?after=%d", started.JobID, resumeAfter), nil))
	c.Params = gin.Params{{Key: "id", Value: started.JobID}}
	srv.HandleOAuthCredentialCleanupStream(c)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"event":"complete"`) || strings.Contains(w.Body.String(), `"event":"start"`) {
		t.Fatalf("resumed SSE response status=%d body=%s", w.Code, w.Body.String())
	}

	staleRequest := newRequest(http.MethodPost, "/admin/oauth/credentials/cleanup/jobs", strings.NewReader(fmt.Sprintf(
		`{"auth_type":"codex_oauth","channel_id":%d,"model":"gpt-other"}`, healthyOne.ID,
	)))
	staleRequest.Header.Set("Content-Type", "application/json")
	staleContext, staleResponse := newTestContext(t, staleRequest)
	srv.HandleStartOAuthCredentialCleanupJob(staleContext)
	if staleResponse.Code != http.StatusBadRequest {
		t.Fatalf("stale channel-scoped cleanup status=%d body=%s", staleResponse.Code, staleResponse.Body.String())
	}
	unknownModelRequest := newRequest(http.MethodPost, "/admin/oauth/credentials/cleanup/jobs", strings.NewReader(
		`{"auth_type":"codex_oauth","model":"gpt-not-configured"}`,
	))
	unknownModelRequest.Header.Set("Content-Type", "application/json")
	unknownModelContext, unknownModelResponse := newTestContext(t, unknownModelRequest)
	srv.HandleStartOAuthCredentialCleanupJob(unknownModelContext)
	if unknownModelResponse.Code != http.StatusBadRequest {
		t.Fatalf("unknown cleanup model status=%d body=%s", unknownModelResponse.Code, unknownModelResponse.Body.String())
	}
	invalidActionRequest := newRequest(http.MethodPost, "/admin/oauth/credentials/cleanup/jobs", strings.NewReader(
		`{"auth_type":"codex_oauth","model":"gpt-other","action":"archive"}`,
	))
	invalidActionRequest.Header.Set("Content-Type", "application/json")
	invalidActionContext, invalidActionResponse := newTestContext(t, invalidActionRequest)
	srv.HandleStartOAuthCredentialCleanupJob(invalidActionContext)
	if invalidActionResponse.Code != http.StatusBadRequest {
		t.Fatalf("invalid cleanup action status=%d body=%s", invalidActionResponse.Code, invalidActionResponse.Body.String())
	}

	secondRequest := newRequest(http.MethodPost, "/admin/oauth/credentials/cleanup/jobs", strings.NewReader(
		`{"auth_type":"codex_oauth","model":"gpt-other"}`,
	))
	secondRequest.Header.Set("Content-Type", "application/json")
	secondRequest.Header.Set("Idempotency-Key", "cleanup-second-all-channels")
	secondContext, secondResponse := newTestContext(t, secondRequest)
	srv.HandleStartOAuthCredentialCleanupJob(secondContext)
	if secondResponse.Code != http.StatusAccepted {
		t.Fatalf("second cleanup status=%d body=%s", secondResponse.Code, secondResponse.Body.String())
	}
	var secondStart struct {
		Data oauthCredentialCleanupJobStart `json:"data"`
	}
	if err := json.Unmarshal(secondResponse.Body.Bytes(), &secondStart); err != nil {
		t.Fatal(err)
	}
	if secondStart.Data.Total != 7 || secondStart.Data.Model != "gpt-other" {
		t.Fatalf("second cleanup start=%+v", secondStart.Data)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		view, _, err = srv.oauthCredentialCleanupJobs.Get(secondStart.Data.JobID, 0)
		if err != nil {
			t.Fatal(err)
		}
		if view.Status != oauthCredentialCleanupJobRunning {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if view.Status != oauthCredentialCleanupJobSucceeded || len(view.Events) == 0 ||
		view.Events[len(view.Events)-1].Processed != 7 {
		t.Fatalf("second cleanup view=%+v", view)
	}
	createChannel("cleanup-extra", upstream.URL+"/healthy-2", []model.ModelEntry{{Model: "gpt-extra"}}, "")
	wildcardOptionsContext, wildcardOptionsResponse := newTestContext(t, newRequest(
		http.MethodGet, "/admin/oauth/credentials/cleanup/options?auth_type=codex_oauth", nil,
	))
	srv.HandleOAuthCredentialCleanupOptions(wildcardOptionsContext)
	if wildcardOptionsResponse.Code != http.StatusOK {
		t.Fatalf("wildcard cleanup options status=%d body=%s", wildcardOptionsResponse.Code, wildcardOptionsResponse.Body.String())
	}
	if err := json.Unmarshal(wildcardOptionsResponse.Body.Bytes(), &optionsPayload); err != nil {
		t.Fatal(err)
	}
	seenModels := make(map[string]struct{}, len(optionsPayload.Data.Models))
	for _, modelName := range optionsPayload.Data.Models {
		if modelName == "*" {
			t.Fatalf("wildcard model leaked into cleanup options: %+v", optionsPayload.Data)
		}
		if _, duplicate := seenModels[modelName]; duplicate {
			t.Fatalf("duplicate model leaked into cleanup options: %+v", optionsPayload.Data)
		}
		seenModels[modelName] = struct{}{}
	}
	if optionsPayload.Data.ChannelCount != 8 {
		t.Fatalf("wildcard cleanup options=%+v", optionsPayload.Data)
	}
}

func TestOAuthCredentialCleanupCancelDuringRefreshKeepsChannel(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"type":"authentication_error","message":"expired"}}`)
	}))
	srv := newInMemoryServer(t)
	srv.client = upstream.Client()

	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	refreshReturned := make(chan struct{})
	var startOnce sync.Once
	var releaseOnce sync.Once
	var returnedOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseRefresh) }) })
	refreshClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		startOnce.Do(func() { close(refreshStarted) })
		<-releaseRefresh
		returnedOnce.Do(func() { close(refreshReturned) })
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)),
			Request:    req,
		}, nil
	})}
	refreshService := codexauth.NewService(refreshClient)
	refreshService.TokenURL = "https://oauth.test/token"
	srv.codexCredentials.service = refreshService
	srv.codexCredentials.clientFor = func(*model.Config) *http.Client { return refreshClient }

	credential, err := (&codexauth.Credential{
		Type:         codexauth.ChannelType,
		AccessToken:  "at-cleanup-stop",
		RefreshToken: "rt-cleanup-stop",
		Expired:      time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		AccountID:    "account-cleanup-stop",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	created, err := srv.store.CreateConfig(context.Background(), &model.Config{
		Name:            "cleanup-stop",
		AuthType:        model.AuthTypeCodexOAuth,
		OAuthCredential: credential,
		URLs: model.ChannelURLs{{
			URL: upstream.URL, Exact: true, Protocols: []string{util.ProtocolCodex},
		}},
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-stop"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatal(err)
	}

	startRequest := newRequest(http.MethodPost, "/admin/oauth/credentials/cleanup/jobs", strings.NewReader(
		`{"auth_type":"codex_oauth","model":"gpt-stop"}`,
	))
	startRequest.Header.Set("Content-Type", "application/json")
	startContext, startResponse := newTestContext(t, startRequest)
	srv.HandleStartOAuthCredentialCleanupJob(startContext)
	if startResponse.Code != http.StatusAccepted {
		t.Fatalf("start cleanup status=%d body=%s", startResponse.Code, startResponse.Body.String())
	}
	var started struct {
		Data oauthCredentialCleanupJobStart `json:"data"`
	}
	if err := json.Unmarshal(startResponse.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	select {
	case <-refreshStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("cleanup did not reach credential refresh")
	}

	cancelContext, cancelResponse := newTestContext(t, newRequest(
		http.MethodPost,
		fmt.Sprintf("/admin/oauth/credentials/cleanup/jobs/%s/cancel", started.Data.JobID),
		nil,
	))
	cancelContext.Params = gin.Params{{Key: "id", Value: started.Data.JobID}}
	srv.HandleCancelOAuthCredentialCleanupJob(cancelContext)
	if cancelResponse.Code != http.StatusOK {
		t.Fatalf("cancel cleanup status=%d body=%s", cancelResponse.Code, cancelResponse.Body.String())
	}

	deadline := time.Now().Add(2 * time.Second)
	var view oauthCredentialCleanupJobView
	for time.Now().Before(deadline) {
		view, _, err = srv.oauthCredentialCleanupJobs.Get(started.Data.JobID, 0)
		if err != nil {
			t.Fatal(err)
		}
		if view.Status != oauthCredentialCleanupJobRunning {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if view.Status != oauthCredentialCleanupJobCancelled {
		t.Fatalf("cancelled cleanup status=%q error=%q events=%+v", view.Status, view.Error, view.Events)
	}
	if _, err := srv.store.GetConfig(context.Background(), created.ID); err != nil {
		t.Fatalf("stopped cleanup deleted its channel: %v", err)
	}

	releaseOnce.Do(func() { close(releaseRefresh) })
	select {
	case <-refreshReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("background refresh did not return")
	}
	if _, err := srv.store.GetConfig(context.Background(), created.ID); err != nil {
		t.Fatalf("late refresh failure deleted a channel after stop: %v", err)
	}

	streamContext, streamResponse := newTestContext(t, newRequest(
		http.MethodGet,
		fmt.Sprintf("/admin/oauth/credentials/cleanup/jobs/%s/stream?after=0", started.Data.JobID),
		nil,
	))
	streamContext.Params = gin.Params{{Key: "id", Value: started.Data.JobID}}
	srv.HandleOAuthCredentialCleanupStream(streamContext)
	if streamResponse.Code != http.StatusOK || !strings.Contains(streamResponse.Body.String(), `"status":"cancelled"`) {
		t.Fatalf("cancelled cleanup SSE status=%d body=%s", streamResponse.Code, streamResponse.Body.String())
	}
}

func TestOAuthCredentialCleanupVertexMintFailures(t *testing.T) {
	for _, action := range []string{oauthCredentialCleanupActionDisable, oauthCredentialCleanupActionDelete} {
		for _, tc := range []struct {
			name          string
			status        int
			body          string
			networkError  bool
			cached        bool
			rejectedToken bool
			edit          bool
			wantStatus    string
		}{
			{name: "revoked", status: http.StatusBadRequest, body: `{"error":"invalid_grant","error_description":"Invalid JWT Signature."}`},
			{name: "revoked with usable cached token", status: http.StatusBadRequest, body: `{"error":"invalid_grant"}`, cached: true},
			{name: "revoked after API unauthorized", status: http.StatusBadRequest, body: `{"error":"invalid_grant"}`, rejectedToken: true},
			{name: "network failure", networkError: true, wantStatus: "failed"},
			{name: "server failure with invalid grant", status: http.StatusServiceUnavailable, body: `{"error":"invalid_grant"}`, wantStatus: "failed"},
			{name: "temporary grant error", status: http.StatusBadRequest, body: `{"error":"temporarily_unavailable"}`, wantStatus: "failed"},
			{name: "malformed error", status: http.StatusBadRequest, body: `invalid_grant`, wantStatus: "failed"},
			{name: "concurrent credential rotation", status: http.StatusBadRequest, body: `{"error":"invalid_grant"}`, edit: true, wantStatus: "skipped"},
		} {
			t.Run(action+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				var publisherCalls atomic.Int32
				upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					publisherCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if tc.rejectedToken {
						w.WriteHeader(http.StatusUnauthorized)
						_, _ = io.WriteString(w, `{"error":{"code":401,"message":"revoked"}}`)
						return
					}
					_, _ = io.WriteString(w, vertexGeminiReply)
				}))
				srv := newInMemoryServer(t)
				srv.client = upstream.Client()
				created, err := srv.store.CreateConfig(context.Background(), &model.Config{
					Name: "vertex-cleanup", AuthType: model.AuthTypeVertexOAuth,
					OAuthCredential:       vertexTestCredential(t, "https://oauth.test/token"),
					URLs:                  model.ChannelURLs{{URL: upstream.URL + vertexTestRegionURL, Protocols: []string{util.ProtocolGemini}}},
					ProtocolTransformMode: model.ProtocolTransformModeUpstream,
					ModelEntries:          []model.ModelEntry{{Model: vertexTestModel}}, Enabled: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				var mintCalls atomic.Int32
				tokenClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					call := mintCalls.Add(1)
					status, body := tc.status, tc.body
					if call == 1 && (tc.cached || tc.rejectedToken) {
						status, body = http.StatusOK, `{"access_token":"cached-token","expires_in":60}`
					} else {
						if tc.networkError {
							return nil, errors.New("token endpoint connection failed")
						}
						if tc.edit {
							rotated := string(vertexTestServiceAccount(t, "https://oauth.test/token", 1))
							updated, updateErr := srv.store.CompareAndSwapOAuthCredential(
								context.Background(), created.ID, model.AuthTypeVertexOAuth, created.OAuthCredential, rotated)
							if updateErr != nil || !updated {
								return nil, fmt.Errorf("rotate credential: updated=%v error=%v", updated, updateErr)
							}
						}
					}
					return &http.Response{
						StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
						Body: io.NopCloser(strings.NewReader(body)), Request: req,
					}, nil
				})}
				srv.vertexCredentials = newVertexCredentialManager(func(*model.Config) *http.Client { return tokenClient })
				if tc.cached {
					request := newRequest(http.MethodPost, fmt.Sprintf("/admin/channels/%d/test", created.ID), strings.NewReader(
						fmt.Sprintf(`{"model":%q,"client_protocol":"gemini","stream":false}`, vertexTestModel)))
					requestContext, response := newTestContext(t, request)
					requestContext.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(created.ID, 10)}}
					srv.HandleChannelTest(requestContext)
					result := mustParseAPIResponse[map[string]any](t, response.Body.Bytes()).Data
					if !getResultBoolOrDefault(result, "success", false) {
						t.Fatalf("prime cached token: status=%d body=%s", response.Code, response.Body.String())
					}
				}
				request := newRequest(http.MethodPost, "/admin/oauth/credentials/cleanup/jobs", strings.NewReader(
					fmt.Sprintf(`{"auth_type":"vertex_oauth","model":%q,"action":%q}`, vertexTestModel, action)))
				requestContext, response := newTestContext(t, request)
				srv.HandleStartOAuthCredentialCleanupJob(requestContext)
				if response.Code != http.StatusAccepted {
					t.Fatalf("start cleanup: status=%d body=%s", response.Code, response.Body.String())
				}
				started := mustParseAPIResponse[oauthCredentialCleanupJobStart](t, response.Body.Bytes()).Data
				var view oauthCredentialCleanupJobView
				for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
					view, _, err = srv.oauthCredentialCleanupJobs.Get(started.JobID, 0)
					if err != nil {
						t.Fatal(err)
					}
					if view.Status != oauthCredentialCleanupJobRunning {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				if view.Status != oauthCredentialCleanupJobSucceeded {
					t.Fatalf("cleanup did not finish: %+v", view)
				}
				wantStatus := tc.wantStatus
				if wantStatus == "" {
					wantStatus = "disabled"
					if action == oauthCredentialCleanupActionDelete {
						wantStatus = "deleted"
					}
				}
				var finalEvent oauthCredentialCleanupEvent
				for _, event := range view.Events {
					if event.Event == "progress" {
						finalEvent = event
					}
				}
				if finalEvent.Status != wantStatus {
					t.Fatalf("cleanup status=%q want %q; events=%+v", finalEvent.Status, wantStatus, view.Events)
				}
				persisted, loadErr := srv.store.GetConfig(context.Background(), created.ID)
				if wantStatus == "deleted" {
					if loadErr == nil {
						t.Fatal("revoked credential channel was not deleted")
					}
				} else if loadErr != nil || persisted.Enabled != (wantStatus != "disabled") {
					t.Fatalf("unexpected persisted channel: %+v error=%v", persisted, loadErr)
				}
				if tc.edit && persisted.OAuthCredential == created.OAuthCredential {
					t.Fatalf("concurrent edit lost: %+v", persisted)
				}
				wantMintCalls, wantPublisherCalls := int32(1), int32(0)
				if tc.cached || tc.rejectedToken {
					wantMintCalls, wantPublisherCalls = 2, 1
				}
				if mintCalls.Load() != wantMintCalls || publisherCalls.Load() != wantPublisherCalls {
					t.Fatalf("calls mint=%d publisher=%d; want mint=%d publisher=%d", mintCalls.Load(), publisherCalls.Load(), wantMintCalls, wantPublisherCalls)
				}
			})
		}
	}
}

func TestOAuthCredentialCleanupDisablesRejectedPersonalAccessTokenByDefault(t *testing.T) {
	t.Parallel()
	var upstreamAttempts atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamAttempts.Add(1)
		if r.Header.Get("Authorization") != "Bearer at-cleanup-pat" {
			t.Errorf("PAT cleanup authorization = %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"type":"authentication_error","message":"revoked"}}`)
	}))
	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	credential, err := (&codexauth.Credential{
		Type:          codexauth.ChannelType,
		AuthMode:      codexauth.AuthModePersonalAccessToken,
		AccessToken:   "at-cleanup-pat",
		ChatGPTUserID: "cleanup-pat-user",
		AccountID:     "cleanup-pat-account",
		Email:         "cleanup-pat@example.com",
		PlanType:      "plus",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	created, err := srv.store.CreateConfig(context.Background(), &model.Config{
		Name: "cleanup-pat", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credential,
		URLs:                  model.ChannelURLs{{URL: upstream.URL, Exact: true, Protocols: []string{util.ProtocolCodex}}},
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-pat"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	runCleanup := func(action string) (oauthCredentialCleanupJobStart, oauthCredentialCleanupJobView) {
		t.Helper()
		body := `{"auth_type":"codex_oauth","model":"gpt-pat"}`
		if action != "" {
			body = fmt.Sprintf(`{"auth_type":"codex_oauth","model":"gpt-pat","action":%q}`, action)
		}
		request := newRequest(http.MethodPost, "/admin/oauth/credentials/cleanup/jobs", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		requestContext, response := newTestContext(t, request)
		srv.HandleStartOAuthCredentialCleanupJob(requestContext)
		if response.Code != http.StatusAccepted {
			t.Fatalf("start PAT cleanup status=%d body=%s", response.Code, response.Body.String())
		}
		var started struct {
			Data oauthCredentialCleanupJobStart `json:"data"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &started); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(3 * time.Second)
		var view oauthCredentialCleanupJobView
		for time.Now().Before(deadline) {
			var err error
			view, _, err = srv.oauthCredentialCleanupJobs.Get(started.Data.JobID, 0)
			if err != nil {
				t.Fatal(err)
			}
			if view.Status != oauthCredentialCleanupJobRunning {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		return started.Data, view
	}

	started, view := runCleanup("")
	if started.Action != oauthCredentialCleanupActionDisable {
		t.Fatalf("default cleanup action=%q, want disable", started.Action)
	}
	if view.Status != oauthCredentialCleanupJobSucceeded || len(view.Events) == 0 ||
		view.Events[len(view.Events)-1].Disabled != 1 || view.Events[len(view.Events)-1].Deleted != 0 {
		t.Fatalf("PAT cleanup view=%+v", view)
	}
	persisted, err := srv.store.GetConfig(context.Background(), created.ID)
	if err != nil || persisted.Enabled {
		t.Fatalf("default cleanup did not disable revoked personal access token: channel=%+v err=%v", persisted, err)
	}

	_, repeated := runCleanup("")
	if repeated.Status != oauthCredentialCleanupJobSucceeded || len(repeated.Events) == 0 ||
		repeated.Events[len(repeated.Events)-1].Skipped != 1 || repeated.Events[len(repeated.Events)-1].Disabled != 0 {
		t.Fatalf("repeated disable cleanup view=%+v", repeated)
	}
	if got := upstreamAttempts.Load(); got != 1 {
		t.Fatalf("repeated disable cleanup upstream attempts=%d, want 1", got)
	}

	deletedStart, deleted := runCleanup(oauthCredentialCleanupActionDelete)
	if deletedStart.Action != oauthCredentialCleanupActionDelete || deleted.Status != oauthCredentialCleanupJobSucceeded ||
		len(deleted.Events) == 0 || deleted.Events[len(deleted.Events)-1].Deleted != 1 {
		t.Fatalf("delete cleanup start=%+v view=%+v", deletedStart, deleted)
	}
	if _, err := srv.store.GetConfig(context.Background(), created.ID); err == nil {
		t.Fatal("delete cleanup kept the disabled revoked PAT channel")
	}
}

/**
 * @brief Qoder 清理使用自动刷新后的凭证快照，在新令牌和刷新令牌均失效时禁用渠道。
 * @param t 当前测试上下文。
 */
func TestOAuthCredentialCleanupQoderAdoptsRefreshedCredential(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)
	credential := qoderIntegrationCredential(t, "cn", "cleanup-expired-token")
	credential.ExpiresAt = time.Now().Add(-time.Hour).Unix()
	cfg := newQoderChannel("cleanup-qoder", qoderIntegrationJSON(t, credential))
	cfg.ModelEntries = []model.ModelEntry{{Model: "QwenTest"}}
	created, err := srv.store.CreateConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	var refreshes atomic.Int32
	qoderIntegrationClient(srv, func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/v1/deviceToken/refresh":
			if refreshes.Add(1) == 1 {
				return qoderIntegrationResponse(req, http.StatusOK, `{"device_token":"cleanup-refreshed-token","refresh_token":"cleanup-refreshed-refresh","user_id":"same-user","expires_in":3600}`), nil
			}
			return qoderIntegrationResponse(req, http.StatusUnauthorized, `{"error":"invalid_grant"}`), nil
		case "/algo/api/v2/model/list":
			return qoderIntegrationResponse(req, http.StatusOK, `{"app":[{"key":"native-key","display_name":"Qwen Test","enable":true}]}`), nil
		default:
			return qoderIntegrationResponse(req, http.StatusUnauthorized, `{"error":{"code":"unauthorized","message":"expired"}}`), nil
		}
	})
	startContext, startResponse := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/oauth/credentials/cleanup/jobs", map[string]any{
		"auth_type": model.AuthTypeQoderOAuth, "model": "QwenTest",
	}))
	srv.HandleStartOAuthCredentialCleanupJob(startContext)
	if startResponse.Code != http.StatusAccepted {
		t.Fatalf("start cleanup status=%d body=%s", startResponse.Code, startResponse.Body.String())
	}
	var started oauthCredentialCleanupJobStart
	mustUnmarshalAPIResponseData(t, startResponse.Body.Bytes(), &started)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	streamRequest := newRequest(http.MethodGet, "/admin/oauth/credentials/cleanup/jobs/"+started.JobID+"/stream", nil).WithContext(ctx)
	streamContext, streamResponse := newTestContext(t, streamRequest)
	streamContext.Params = gin.Params{{Key: "id", Value: started.JobID}}
	srv.HandleOAuthCredentialCleanupStream(streamContext)
	completed := false
	for line := range strings.SplitSeq(streamResponse.Body.String(), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var event oauthCredentialCleanupEvent
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			t.Fatal(err)
		}
		if event.Event == "complete" {
			completed = true
			if event.Disabled != 1 || event.Failed != 0 || event.Skipped != 0 {
				t.Fatalf("cleanup summary=%+v", event)
			}
		}
	}
	if !completed || refreshes.Load() != 2 {
		t.Fatalf("completed=%v refreshes=%d events=%s", completed, refreshes.Load(), streamResponse.Body.String())
	}
	persisted, err := srv.store.GetConfig(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.Enabled {
		t.Fatal("cleanup kept the channel after the refreshed credential was rejected")
	}
}

func TestOAuthCredentialCleanupConcurrentEditKeepsCurrentChannel(t *testing.T) {
	t.Parallel()
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	var startedOnce sync.Once
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseRequest) }) })
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		startedOnce.Do(func() { close(requestStarted) })
		<-releaseRequest
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"type":"authentication_error","message":"expired"}}`)
	}))

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	refreshClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)),
			Request:    req,
		}, nil
	})}
	refreshService := codexauth.NewService(refreshClient)
	refreshService.TokenURL = "https://oauth.test/token"
	srv.codexCredentials.service = refreshService
	srv.codexCredentials.clientFor = func(*model.Config) *http.Client { return refreshClient }

	credential, err := (&codexauth.Credential{
		Type: codexauth.ChannelType, AccessToken: "at-concurrent-edit", RefreshToken: "rt-concurrent-edit",
		Expired: time.Now().UTC().Add(time.Hour).Format(time.RFC3339), AccountID: "account-concurrent-edit",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	created, err := srv.store.CreateConfig(context.Background(), &model.Config{
		Name: "cleanup-concurrent-edit", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credential,
		URLs:                  model.ChannelURLs{{URL: upstream.URL + "/stale", Exact: true, Protocols: []string{util.ProtocolCodex}}},
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-edit"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	startRequest := newRequest(http.MethodPost, "/admin/oauth/credentials/cleanup/jobs", strings.NewReader(
		`{"auth_type":"codex_oauth","model":"gpt-edit"}`,
	))
	startRequest.Header.Set("Content-Type", "application/json")
	startContext, startResponse := newTestContext(t, startRequest)
	srv.HandleStartOAuthCredentialCleanupJob(startContext)
	if startResponse.Code != http.StatusAccepted {
		t.Fatalf("start cleanup status=%d body=%s", startResponse.Code, startResponse.Body.String())
	}
	var started struct {
		Data oauthCredentialCleanupJobStart `json:"data"`
	}
	if err := json.Unmarshal(startResponse.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	select {
	case <-requestStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("cleanup did not start the conversation test")
	}

	current, err := srv.store.GetConfig(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	current.URLs = model.ChannelURLs{{URL: upstream.URL + "/healthy", Exact: true, Protocols: []string{util.ProtocolCodex}}}
	if _, err := srv.store.UpdateConfig(context.Background(), created.ID, current); err != nil {
		t.Fatal(err)
	}
	releaseOnce.Do(func() { close(releaseRequest) })

	deadline := time.Now().Add(3 * time.Second)
	var view oauthCredentialCleanupJobView
	for time.Now().Before(deadline) {
		view, _, err = srv.oauthCredentialCleanupJobs.Get(started.Data.JobID, 0)
		if err != nil {
			t.Fatal(err)
		}
		if view.Status != oauthCredentialCleanupJobRunning {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if view.Status != oauthCredentialCleanupJobSucceeded {
		t.Fatalf("cleanup status=%q error=%q events=%+v", view.Status, view.Error, view.Events)
	}
	persisted, err := srv.store.GetConfig(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("cleanup deleted the concurrently edited channel: %v", err)
	}
	if got := persisted.URLs[0].URL; got != upstream.URL+"/healthy" {
		t.Fatalf("persisted URL=%q, want concurrent edit", got)
	}
	foundSkipped := false
	for _, event := range view.Events {
		if event.Event == "progress" && event.ChannelID == created.ID && event.Status == "skipped" {
			foundSkipped = true
		}
	}
	if !foundSkipped {
		t.Fatalf("cleanup did not report the snapshot mismatch: %+v", view.Events)
	}
}

func TestOAuthCredentialRefreshTrackerOwnsDetachedRefreshLifetime(t *testing.T) {
	t.Parallel()
	_, cancelParent := context.WithCancel(context.Background())
	tracker := newOAuthCredentialRefreshTracker()
	trackedCtx, done, err := tracker.begin()
	if err != nil {
		t.Fatal(err)
	}
	closeResult := make(chan error, 1)
	go func() {
		closeResult <- tracker.close(context.Background())
	}()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		tracker.mu.Lock()
		closing := tracker.closing
		tracker.mu.Unlock()
		if closing {
			break
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case err := <-closeResult:
		t.Fatalf("tracker closed before its refresh exited: %v", err)
	default:
	}
	if _, _, err := tracker.begin(); !errors.Is(err, errOAuthCredentialRefreshesClosed) {
		t.Fatalf("begin after close error=%v", err)
	}
	cancelParent()
	select {
	case <-trackedCtx.Done():
		t.Fatal("server cancellation interrupted a refresh before it persisted")
	case <-time.After(20 * time.Millisecond):
	}
	done()
	select {
	case err := <-closeResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("tracker did not finish after refresh exit")
	}
	select {
	case <-trackedCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("closed tracker did not release its owned context")
	}

	timeoutTracker := newOAuthCredentialRefreshTracker()
	timeoutCtx, timeoutDone, err := timeoutTracker.begin()
	if err != nil {
		t.Fatal(err)
	}
	shutdownCtx, cancelShutdown := context.WithCancel(context.Background())
	cancelShutdown()
	if err := timeoutTracker.close(shutdownCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("timed out tracker close error=%v", err)
	}
	select {
	case <-timeoutCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("forced tracker shutdown did not cancel the refresh context")
	}
	timeoutDone()
}

func TestOAuthDetectionPersistsUsageAndCost(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"manual", "manual-stream", "chat-stream", "scheduled"} {
		t.Run(mode, func(t *testing.T) {
			resetAt := time.Now().Add(time.Hour).Unix()
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(anthropicRateLimit5hStatus, "allowed")
				w.Header().Set(anthropicRateLimit5hUtilization, "0.42")
				w.Header().Set(anthropicRateLimit5hReset, strconv.FormatInt(resetAt, 10))
				if strings.HasSuffix(mode, "-stream") {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-test\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":1000,\"output_tokens\":0}}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":100}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"msg-test","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"model":"claude-sonnet-4-5","stop_reason":"end_turn","usage":{"input_tokens":1000,"output_tokens":100}}`)
			}))
			srv := newInMemoryServer(t)
			cfg := createAnthropicOAuthChannelForAdminTest(t, srv, upstream.URL)
			var previousCost int64
			for i := range 2 {
				if mode == "scheduled" {
					srv.runScheduledChannelCheck(context.Background(), cfg, nil, "hello")
				} else {
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(cfg.ID, 10)}}
					c.Request = httptest.NewRequest(http.MethodPost, "/admin/channels/1/test", strings.NewReader(fmt.Sprintf(`{"model":"claude-sonnet-4-5","client_protocol":"anthropic","stream":%t}`, strings.HasSuffix(mode, "-stream"))))
					c.Request.Header.Set("Content-Type", "application/json")
					if mode == "chat-stream" {
						srv.HandleChannelChat(c)
					} else {
						srv.HandleChannelTest(c)
						var response struct {
							Data struct {
								Success bool `json:"success"`
							} `json:"data"`
						}
						if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || !response.Data.Success {
							t.Fatalf("test response: %s, error: %v", recorder.Body.String(), err)
						}
					}
				}
				stored, err := srv.store.GetConfig(context.Background(), cfg.ID)
				if err != nil {
					t.Fatal(err)
				}
				credential, err := anthropicauth.ParseCredential([]byte(stored.OAuthCredential))
				if err != nil {
					t.Fatal(err)
				}
				if credential.PassiveUsage == nil || credential.PassiveUsage.FiveHour == nil || credential.PassiveUsage.FiveHour.Utilization == nil || *credential.PassiveUsage.FiveHour.Utilization != 0.42 {
					t.Fatalf("missing persisted progress: %+v", credential.PassiveUsage)
				}
				if credential.QuotaCostUsage == nil || len(credential.QuotaCostUsage.Windows) != 1 {
					t.Fatalf("missing cost window: %+v", credential.QuotaCostUsage)
				}
				cost := quotaCostViewAt(t, srv.store, cfg.ID, time.Now()).FindWindow(credential.QuotaCostUsage.Windows[0].Key).StandardCostMicroUSD
				if cost <= 0 || (i == 1 && cost != 2*previousCost) {
					t.Fatalf("cost=%d previous=%d", cost, previousCost)
				}
				previousCost = cost
			}
		})
	}
}

// Verify the final HTTP request, after provider body and header normalization.
func TestAnthropicChannelTestUsesLightweightClaudeCodeWire(t *testing.T) {
	for _, oauth := range []bool{false, true} {
		for _, tc := range []struct {
			name, model, effort string
			maxTokens           int
			search              bool
		}{
			{name: "name-sample-shape", model: "claude-opus-5-5"},
			{name: "legacy-haiku", model: "claude-haiku-4-5"},
			{name: "thinking-disabled", model: "claude-haiku-4-5", effort: "none"},
			{name: "explicit-options", model: "claude-sonnet-5", effort: "xhigh", maxTokens: 1024},
			{name: "existing-tools", model: "claude-sonnet-5", search: true},
		} {
			t.Run(fmt.Sprintf("oauth=%v/%s", oauth, tc.name), func(t *testing.T) {
				t.Parallel()
				srv := newTestServer(&Server{})
				cfg := &model.Config{Name: "anthropic-test"}
				if oauth {
					cfg.AuthType = model.AuthTypeAnthropicOAuth
					cfg.OAuthCredential = anthropicProxyTestCredential(t, "test-token")
				}
				testReq := &testutil.TestChannelRequest{
					Model: tc.model, ClientProtocol: util.ProtocolAnthropic,
					Content: "hello", Stream: true, ThinkingEffort: tc.effort, MaxTokens: tc.maxTokens,
					BuiltinSearch: tc.search, SessionID: "same-test-conversation",
				}
				built, plan, err := srv.buildTestUpstreamRequestPlan(context.Background(), cfg, "test-token",
					testReq, testReq.Model, util.ProtocolAnthropic, util.ProtocolAnthropic, "https://api.anthropic.com")
				if err != nil {
					t.Fatal(err)
				}
				req, cancel, err := srv.newTestUpstreamRequest(context.Background(), built, testReq, plan)
				if err != nil {
					t.Fatal(err)
				}
				defer cancel()
				body, err := io.ReadAll(req.Body)
				if err != nil {
					t.Fatal(err)
				}
				if !gjson.ValidBytes(body) {
					t.Fatal("invalid request JSON")
				}
				if req.URL.RequestURI() != "/v1/messages?beta=true" {
					t.Fatalf("request URI=%s", req.URL.RequestURI())
				}
				for name, want := range map[string]string{
					"User-Agent":                  "claude-cli/" + anthropicCLIVersion + " (external, cli)",
					"X-Stainless-Package-Version": anthropicStainlessPackageVersion,
					"X-Stainless-Runtime-Version": anthropicStainlessRuntimeVersion,
					"X-Stainless-Timeout":         "600",
					"Accept-Encoding":             "gzip, deflate, br, zstd",
					"x-claude-code-request-class": "",
					"x-stainless-helper-method":   "",
				} {
					if got := headerValueFold(req.Header, name); got != want {
						t.Errorf("%s=%q, want %q", name, got, want)
					}
				}
				wantMax := tc.maxTokens
				if wantMax == 0 {
					wantMax = 64000
					switch tc.model {
					case "claude-opus-5-5":
						wantMax = 128000
					case "claude-haiku-4-5":
						wantMax = 32000
					}
				}
				if got := gjson.GetBytes(body, "max_tokens").Int(); got != int64(wantMax) {
					t.Errorf("max_tokens=%d, want %d", got, wantMax)
				}
				wantEffort := tc.effort
				if wantEffort == "none" {
					wantEffort = ""
				}
				if wantEffort == "" && tc.model != "claude-haiku-4-5" {
					wantEffort = "medium"
				}
				if got := gjson.GetBytes(body, "output_config.effort").String(); got != wantEffort {
					t.Errorf("effort=%q, want %q", got, wantEffort)
				}
				if tc.effort == "none" {
					if got := gjson.GetBytes(body, "thinking.type").String(); got != "disabled" {
						t.Errorf("thinking.type=%q", got)
					}
				} else if tc.effort != "" {
					if got := gjson.GetBytes(body, "thinking.type").String(); got != "adaptive" {
						t.Errorf("thinking.type=%q", got)
					}
				} else if gjson.GetBytes(body, "thinking").Exists() {
					t.Error("default test must not add thinking")
				}
				for _, path := range []string{"context_management", "diagnostics", "output_config.format"} {
					if gjson.GetBytes(body, path).Exists() {
						t.Errorf("unexpected %s", path)
					}
				}
				if !gjson.GetBytes(body, "stream").Bool() {
					t.Error("stream flag lost")
				}
				system := gjson.GetBytes(body, "system").Array()
				if len(system) != 2 {
					t.Fatalf("system blocks=%d, want 2", len(system))
				}
				for _, block := range system {
					if block.Get("cache_control").Exists() || strings.Contains(block.Get("text").String(), "x-anthropic-billing-header") {
						t.Error("test must keep lightweight system shape")
					}
				}
				if got := gjson.GetBytes(body, "messages.0.content.0.text").String(); got != "hello" {
					t.Errorf("user message=%q", got)
				}
				tools := gjson.GetBytes(body, "tools").Array()
				wantTools := []string{"Edit", "Read", "Write"}
				if tc.search {
					wantTools = []string{"web_search"}
				}
				names := make([]string, 0, len(tools))
				for _, tool := range tools {
					names = append(names, tool.Get("name").String())
				}
				if !slices.Equal(names, wantTools) {
					t.Errorf("tools=%v, want %v", names, wantTools)
				}
				userID := gjson.Parse(gjson.GetBytes(body, "metadata.user_id").String())
				if !userID.Get("session_id").Exists() || !userID.Get("device_id").Exists() {
					t.Error("missing generated identity")
				}
				if oauth {
					if headerValueFold(req.Header, "Authorization") != "Bearer test-token" {
						t.Error("missing OAuth authentication")
					}
				} else if headerValueFold(req.Header, "x-api-key") != "test-token" || headerValueFold(req.Header, "Authorization") != "" {
					t.Error("incorrect official API Key authentication")
				}
			})
		}
	}
}

func TestAnthropicOAuthChannelTestDecodesAdvertisedCompression(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		var compressed bytes.Buffer
		writer := gzip.NewWriter(&compressed)
		_, _ = writer.Write([]byte(`{"id":"msg-test","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"model":"claude-sonnet-4-5-20250929","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
		_ = writer.Close()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(compressed.Bytes())
	}))
	srv := newInMemoryServer(t)
	cfg := createAnthropicOAuthChannelForAdminTest(t, srv, upstream.URL)
	result := srv.executeChannelTestWithCooldown(context.Background(), cfg, cooldown.NoKeyIndex, "at-anthropic-admin", &testutil.TestChannelRequest{
		Model: "claude-sonnet-4-5", ClientProtocol: util.ProtocolAnthropic, Content: "hello",
	}, true)
	if success, _ := result["success"].(bool); !success {
		t.Fatalf("compressed Anthropic channel test result=%+v", result)
	}
	if responseText, _ := result["response_text"].(string); responseText != "ok" {
		t.Fatalf("decoded response_text=%q result=%+v", responseText, result)
	}
}

// TestHandleChannelTest 测试渠道测试功能
func TestHandleChannelTest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		channelID      string
		requestBody    map[string]any
		setupData      bool
		expectedStatus int
		expectSuccess  bool
	}{
		{
			name:      "无效的渠道ID",
			channelID: "invalid",
			requestBody: map[string]any{
				"model":           "test-model",
				"client_protocol": "anthropic",
			},
			setupData:      false,
			expectedStatus: http.StatusBadRequest,
			expectSuccess:  false,
		},
		{
			name:      "渠道不存在",
			channelID: "999",
			requestBody: map[string]any{
				"model":           "test-model",
				"client_protocol": "anthropic",
			},
			setupData:      false,
			expectedStatus: http.StatusNotFound,
			expectSuccess:  false,
		},
		{
			name:      "无效的请求体",
			channelID: "1",
			requestBody: map[string]any{
				"invalid_field": "value",
			},
			setupData:      false,
			expectedStatus: http.StatusBadRequest,
			expectSuccess:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 创建测试服务器
			srv := newInMemoryServer(t)

			ctx := context.Background()

			// 设置测试数据(如果需要)
			if tt.setupData {
				cfg := &model.Config{
					ID:           1,
					Name:         "test-channel",
					URLs:         model.ChannelURLs{{URL: "http://test.example.com"}},
					Priority:     1,
					ModelEntries: []model.ModelEntry{{Model: "test-model", RedirectModel: ""}},
					Enabled:      true,
				}
				_, err := srv.store.CreateConfig(ctx, cfg)
				if err != nil {
					t.Fatalf("创建测试渠道失败: %v", err)
				}
			}

			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+tt.channelID+"/test", tt.requestBody))
			c.Params = gin.Params{{Key: "id", Value: tt.channelID}}

			// 调用处理函数
			srv.HandleChannelTest(c)

			// 验证响应状态码
			if w.Code != tt.expectedStatus {
				t.Errorf("期望状态码 %d, 实际 %d, 响应: %s", tt.expectedStatus, w.Code, w.Body.String())
			}

			resp := mustParseAPIResponse[json.RawMessage](t, w.Body.Bytes())
			if resp.Success != tt.expectSuccess {
				t.Errorf("期望 success=%v, 实际=%v, error=%q", tt.expectSuccess, resp.Success, resp.Error)
			}
		})
	}
}

func TestChannelTestCodexRepairsMalformedFramesAndStopsAfterResponseCompleted(t *testing.T) {
	t.Parallel()
	streamBody := []byte("\xef\xbb\xbf : ping\nevent: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"created_at\":1784768634,\"model\":\"gpt-5.6-sol\"}}\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"created_at\":1784768634,\"model\":\"gpt-5.6-sol\",\"status\":\"completed\",\"usage\":{\"input_tokens\":3,\"output_tokens\":1,\"total_tokens\":4}}}\n\n")

	tests := []struct {
		name           string
		clientProtocol string
		transformMode  string
	}{
		{name: "native", clientProtocol: util.ProtocolCodex, transformMode: model.ProtocolTransformModeUpstream},
		{name: "translated", clientProtocol: util.ProtocolOpenAI, transformMode: model.ProtocolTransformModeLocal},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newInMemoryServer(t)
			srv.client = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body: &errAfterDataReadCloser{
						data: streamBody,
						err:  errors.New("local error: tls: bad record MAC"),
					},
					Request: req,
				}, nil
			})}

			result := srv.testChannelAPI(context.Background(), &model.Config{
				ID:                    int64(i + 1),
				Name:                  tt.name + "-codex-semantic-completion",
				URLs:                  model.ChannelURLs{{URL: "https://upstream.invalid", Protocols: []string{util.ProtocolCodex}}},
				ProtocolTransformMode: tt.transformMode,
				ModelEntries:          []model.ModelEntry{{Model: "gpt-5.6-sol"}},
			}, "sk-test", &testutil.TestChannelRequest{
				Model:          "gpt-5.6-sol",
				ClientProtocol: tt.clientProtocol,
				Stream:         true,
				Content:        "hello",
			})

			if success, _ := result["success"].(bool); !success {
				t.Fatalf("completed Responses stream must succeed despite trailing TLS error: %+v", result)
			}
			if got, _ := result["response_text"].(string); got != "hello" {
				t.Fatalf("response_text=%q, want hello; result=%+v", got, result)
			}
			if _, hasError := result["error"]; hasError {
				t.Fatalf("completed Responses stream must not expose trailing TLS error: %+v", result)
			}
		})
	}
}

func TestChannelTestCodexUsesNativeWebsocketWhenEnabled(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			t.Fatalf("WebSocket 渠道测试错误地走了 HTTP: %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Errorf("Authorization=%q, want bearer test key", got)
		}
		if got := r.Header.Get("X-Api-Key"); got != "" {
			t.Errorf("X-Api-Key must be removed, got %q", got)
		}
		if r.Header.Get("User-Agent") != codexUserAgent || r.Header.Get("Originator") != "codex-tui" {
			t.Errorf("Codex identity headers=%v", r.Header)
		}
		if got := r.Header.Get("X-Codex-Turn-State"); got != "turn-state" {
			t.Errorf("X-Codex-Turn-State=%q, want allowed websocket header", got)
		}
		if r.Header.Get("X-Arbitrary-Client") != "" || r.Header.Get("Accept") != "" || r.Header.Get("Content-Type") != "" {
			t.Errorf("unapproved HTTP headers leaked into websocket handshake: %v", r.Header)
		}
		if r.Header.Get("Session-Id") == "" || r.Header.Get("Thread-Id") == "" {
			t.Errorf("Codex websocket session headers are incomplete: %v", r.Header)
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("升级 WebSocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		_, requestBody, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("读取 WebSocket 测试请求: %v", err)
			return
		}
		if got := gjson.GetBytes(requestBody, "type").String(); got != responsesWebsocketRequestCreate {
			t.Errorf("请求 type=%q, want %q", got, responsesWebsocketRequestCreate)
		}
		if !gjson.GetBytes(requestBody, "stream").Bool() {
			t.Error("WebSocket 请求必须强制 stream=true")
		}

		for _, event := range []map[string]any{
			{"type": "response.output_text.delta", "delta": "hello"},
			{
				"type": "response.completed",
				"response": map[string]any{
					"id":     "resp_admin_ws",
					"status": "completed",
					"usage": map[string]any{
						"input_tokens":  3,
						"output_tokens": 1,
					},
				},
			},
		} {
			if err := conn.WriteJSON(event); err != nil {
				t.Errorf("写入 WebSocket 测试响应: %v", err)
				return
			}
		}
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	result := srv.testChannelAPI(context.Background(), &model.Config{
		ID:                    97,
		Name:                  "codex-native-websocket-test",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		Websockets:            true,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-5.6-sol"}},
	}, "sk-test", &testutil.TestChannelRequest{
		Model:          "gpt-5.6-sol",
		ClientProtocol: "codex",
		Stream:         true,
		Content:        "hello",
		Headers: map[string]string{
			"X-Codex-Turn-State": "turn-state",
			"X-Arbitrary-Client": "must-not-leak",
		},
	})

	if success, _ := result["success"].(bool); !success {
		t.Fatalf("原生 WebSocket 渠道测试失败: %+v", result)
	}
	if got, _ := result["transport"].(string); got != "websocket" {
		t.Fatalf("transport=%q, want websocket; result=%+v", got, result)
	}
	if got, _ := result["response_text"].(string); got != "hello" {
		t.Fatalf("response_text=%q, want hello; result=%+v", got, result)
	}
	if got, _ := result["upstream_request_url"].(string); !strings.HasPrefix(got, "ws://") {
		t.Fatalf("upstream_request_url=%q, want ws:// URL", got)
	}
	if got, _ := result["upstream_request_body"].(string); gjson.Get(got, "type").String() != responsesWebsocketRequestCreate {
		t.Fatalf("upstream_request_body 未记录实际 WebSocket 帧: %s", got)
	}
}

func TestChannelTestCodexDoesNotHideRejectedWebsocketHandshake(t *testing.T) {
	t.Parallel()
	var httpFallbacks atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUpgradeRequired)
			_, _ = io.WriteString(w, `{"error":{"message":"websocket disabled"}}`)
			return
		}
		httpFallbacks.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_http","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	result := srv.testChannelAPI(context.Background(), &model.Config{
		ID:                    98,
		Name:                  "codex-rejected-websocket-test",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		Websockets:            true,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-5.6-sol"}},
	}, "sk-test", &testutil.TestChannelRequest{
		Model:          "gpt-5.6-sol",
		ClientProtocol: "codex",
		Stream:         true,
		Content:        "hello",
	})

	if success, _ := result["success"].(bool); success {
		t.Fatalf("被拒绝的 WebSocket 握手不得被 HTTP 成功掩盖: %+v", result)
	}
	if got, _ := getResultInt(result["status_code"]); got != http.StatusUpgradeRequired {
		t.Fatalf("status_code=%d, want %d; result=%+v", got, http.StatusUpgradeRequired, result)
	}
	if got := httpFallbacks.Load(); got != 0 {
		t.Fatalf("渠道测试在 WebSocket 握手失败后偷偷回退 HTTP: calls=%d", got)
	}
}

func TestHandleChannelWebsocketProbeDetectsSupportedUpstream(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			t.Errorf("probe used HTTP instead of WebSocket: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Path != "/v1/responses" {
			t.Errorf("probe path=%q, want Codex Responses path /v1/responses", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-probe" {
			t.Errorf("Authorization=%q, want bearer probe key", got)
		}
		if got := r.Header.Get("X-Api-Key"); got != "" {
			t.Errorf("X-Api-Key must be removed, got %q", got)
		}
		if r.Header.Get("User-Agent") != codexUserAgent || r.Header.Get("Originator") != "codex-tui" {
			t.Errorf("Codex identity headers=%v", r.Header)
		}
		if r.Header.Get("Accept") != "" || r.Header.Get("Content-Type") != "" {
			t.Errorf("HTTP-only headers leaked into websocket probe: %v", r.Header)
		}
		if r.Header.Get("Session-Id") == "" || r.Header.Get("Thread-Id") == "" {
			t.Errorf("Codex websocket session headers are incomplete: %v", r.Header)
		}
		if beta := r.Header.Get("OpenAI-Beta"); !strings.Contains(beta, "responses_websockets=") {
			t.Errorf("OpenAI-Beta=%q, want responses_websockets feature", beta)
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade probe websocket: %v", err)
			return
		}
		_ = conn.Close()
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/websocket-probe", map[string]any{
		"url":     upstream.URL,
		"api_key": "sk-probe",
	}))

	srv.HandleChannelWebsocketProbe(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	result := mustParseAPIResponse[struct {
		Supported bool `json:"supported"`
	}](t, w.Body.Bytes())
	if !result.Data.Supported {
		t.Fatalf("supported=false, want true; body=%s", w.Body.String())
	}
}

func TestHandleChannelWebsocketProbeUsesSavedCodexOAuthWithDraftURL(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	closed := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(closed)
		if got := r.URL.RequestURI(); got != "/backend-api/codex/responses" {
			t.Errorf("request URI=%q", got)
		}
		for name, want := range map[string]string{
			"Authorization":      "Bearer at-admin-test",
			"Chatgpt-Account-Id": "account-admin-test",
			"X-Codex-Turn-State": "draft-rule",
		} {
			if got := r.Header.Get(name); got != want {
				t.Errorf("%s=%q, want %q", name, got, want)
			}
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, body, err := conn.ReadMessage(); err == nil {
			t.Errorf("handshake probe sent model message: %s", body)
		}
	}))
	defer upstream.Close()
	srv := newInMemoryServer(t)
	cfg := createCodexOAuthChannelForAdminTest(t, srv, "http://127.0.0.1:1/saved-only")
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/websocket-probe", map[string]any{
		"channel_id":           cfg.ID,
		"url":                  upstream.URL + "/backend-api/codex/responses#",
		"custom_request_rules": map[string]any{"headers": []map[string]any{{"action": "override", "name": "X-Codex-Turn-State", "value": "draft-rule"}}},
	}))
	srv.HandleChannelWebsocketProbe(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	result := mustParseAPIResponse[channelWebsocketProbeResult](t, w.Body.Bytes())
	if !result.Data.Supported || result.Data.Status != http.StatusSwitchingProtocols {
		t.Fatalf("probe result=%+v", result.Data)
	}
	<-closed
}

func TestHandleChannelWebsocketProbeRejectsInvalidOAuthChannel(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)
	nonCodex := createAntigravityOAuthChannelForAdminTest(t, srv, "http://127.0.0.1:1")
	for _, tc := range []struct {
		name string
		id   int64
		url  string
	}{
		{name: "negative-id", id: -1, url: "http://127.0.0.1:1"},
		{name: "missing-channel", id: nonCodex.ID + 1000, url: "http://127.0.0.1:1"},
		{name: "non-codex", id: nonCodex.ID, url: "http://127.0.0.1:1"},
		{name: "missing-url", id: nonCodex.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/websocket-probe", map[string]any{"channel_id": tc.id, "url": tc.url}))
			srv.HandleChannelWebsocketProbe(c)
			want := http.StatusBadRequest
			if tc.name == "missing-channel" {
				want = http.StatusNotFound
			}
			if w.Code != want {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
}

func TestHandleChannelWebsocketProbeRejectsUnsupportedUpstreamWithoutHTTPFallback(t *testing.T) {
	t.Parallel()
	var httpFallbacks atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		httpFallbacks.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/websocket-probe", map[string]any{
		"url":     upstream.URL,
		"api_key": "sk-probe",
	}))

	srv.HandleChannelWebsocketProbe(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	result := mustParseAPIResponse[struct {
		Supported bool `json:"supported"`
		Status    int  `json:"status"`
	}](t, w.Body.Bytes())
	if result.Data.Supported {
		t.Fatalf("supported=true, want false; body=%s", w.Body.String())
	}
	if result.Data.Status != http.StatusUpgradeRequired {
		t.Fatalf("status=%d, want %d; body=%s", result.Data.Status, http.StatusUpgradeRequired, w.Body.String())
	}
	if got := httpFallbacks.Load(); got != 0 {
		t.Fatalf("probe fell back to HTTP: calls=%d", got)
	}
}

/**
 * @brief 直通测试与聊天跳过不兼容 URL 时保留实际请求错误，与 URL 顺序无关。
 * @param t 测试上下文。
 */
func TestChannelAdminUpstreamModePreservesAttemptError(t *testing.T) {
	for _, endpoint := range []string{"test", "chat"} {
		for _, order := range []string{"compatible_first", "compatible_last", "incompatible_only"} {
			t.Run(endpoint+"/"+order, func(t *testing.T) {
				var paths []string
				upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					paths = append(paths, r.URL.Path)
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Content-Encoding", "gzip")
					_, _ = io.WriteString(w, `{"type":"message","content":[]}`)
				}))
				compatible := model.ChannelURL{URL: upstream.URL + "/v1/messages", Exact: true, Protocols: []string{util.ProtocolAnthropic}}
				incompatible := model.ChannelURL{URL: upstream.URL + "/v1/responses", Exact: true, Protocols: []string{util.ProtocolCodex}}
				urls := model.ChannelURLs{compatible, incompatible}
				wantPaths := []string{"/v1/messages"}
				label := "测试"
				if endpoint == "chat" {
					label = "对话"
				}
				wantError := "解码 Anthropic " + label + "响应失败: decode gzip body: gzip: invalid header"
				wantURL := compatible.RuntimeURL()
				switch order {
				case "compatible_last":
					urls = model.ChannelURLs{incompatible, compatible}
				case "incompatible_only":
					urls = model.ChannelURLs{incompatible}
					wantPaths = nil
					wantError = "URL 不支持当前协议 anthropic"
					wantURL = incompatible.RuntimeURL()
				}

				srv := newInMemoryServer(t)
				ctx := context.Background()
				cfg, err := srv.store.CreateConfig(ctx, &model.Config{
					Name: "upstream-errors", URLs: urls, ProtocolTransformMode: model.ProtocolTransformModeUpstream,
					ModelEntries: []model.ModelEntry{{Model: "claude-sonnet-4-5"}}, Enabled: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "sk-test"}}); err != nil {
					t.Fatal(err)
				}
				channelID := strconv.FormatInt(cfg.ID, 10)
				c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/"+endpoint, map[string]any{
					"model": "claude-sonnet-4-5", "client_protocol": "anthropic", "content": "hello", "stream": false, "api_key": "sk-test",
				}))
				c.Params = gin.Params{{Key: "id", Value: channelID}}
				if endpoint == "test" {
					srv.HandleChannelTest(c)
					result := mustParseAPIResponse[map[string]any](t, w.Body.Bytes()).Data
					if result["success"] != false || result["error"] != wantError || result["base_url"] != wantURL {
						t.Errorf("result=%+v, want error=%q base_url=%q", result, wantError, wantURL)
					}
					if order != "incompatible_only" && result["status_code"] != float64(http.StatusOK) {
						t.Errorf("status_code=%v, want upstream status 200", result["status_code"])
					}
				} else {
					srv.HandleChannelChat(c)
					_, _, _, failures := parseChatFrontendEvents(t, w.Body.String())
					if !slices.Equal(failures, []string{wantError}) {
						t.Errorf("errors=%v, want [%s]", failures, wantError)
					}
				}
				if !slices.Equal(paths, wantPaths) {
					t.Errorf("requested paths=%v, want %v", paths, wantPaths)
				}
			})
		}
	}
}

func TestTestChannelAPI_MultiURL5xxDoesNotFallbackOrCooldownURL(t *testing.T) {
	t.Parallel()
	failCalls := 0
	okCalls := 0

	failUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failCalls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"type":"server_error","message":"upstream fail"}}`))
	}))
	defer failUpstream.Close()

	okUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		okCalls++
		time.Sleep(15 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-test","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
	defer okUpstream.Close()

	srv := newInMemoryServer(t)

	cfg := &model.Config{
		ID:           9527,
		Name:         "multi-url-test",
		URLs:         channelURLsForTest(failUpstream.URL, okUpstream.URL),
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:      true,
	}

	// 强制第一跳命中失败URL，模型级 5xx 不应改打同渠道的第二个 URL。
	srv.urlSelector.CooldownURL(cfg.ID, okUpstream.URL)

	req := &testutil.TestChannelRequest{
		Model:          "gpt-4o-mini",
		ClientProtocol: "openai",
		Content:        "hello",
	}

	result := srv.testChannelAPI(context.Background(), cfg, "sk-test", req)
	success, _ := result["success"].(bool)
	if success {
		t.Fatalf("expected first 5xx result to be returned, got result=%+v", result)
	}
	if failCalls < 1 || okCalls != 0 {
		t.Fatalf("expected only failing URL attempted, failCalls=%d okCalls=%d", failCalls, okCalls)
	}
	if srv.urlSelector.IsCooledDown(cfg.ID, failUpstream.URL) {
		t.Fatalf("model-scoped 5xx must not cool URL, url=%s", failUpstream.URL)
	}
}

func TestTestChannelAPI_MultiURLStreamFailureDoesNotFallbackOrCooldownURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name             string
		wantStatus       int
		configureTimeout func(*Server)
		serveFailure     func(http.ResponseWriter, *http.Request)
	}{
		{
			name:       "first_valid_content_timeout",
			wantStatus: util.StatusFirstByteTimeout,
			configureTimeout: func(srv *Server) {
				srv.firstByteTimeout = 25 * time.Millisecond
			},
			serveFailure: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				flusher, _ := w.(http.Flusher)
				ticker := time.NewTicker(5 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-r.Context().Done():
						return
					case <-ticker.C:
						_, _ = io.WriteString(w, ": keep-alive\n\n")
						flusher.Flush()
					}
				}
			},
		},
		{
			name:       "stream_incomplete",
			wantStatus: util.StatusStreamIncomplete,
			configureTimeout: func(srv *Server) {
				srv.firstByteTimeout = time.Second
				srv.streamTimeout = 25 * time.Millisecond
			},
			serveFailure: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				<-r.Context().Done()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var failureCalls atomic.Int32
			var fallbackCalls atomic.Int32

			failureUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				failureCalls.Add(1)
				tt.serveFailure(w, r)
			}))
			defer failureUpstream.Close()

			fallbackUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fallbackCalls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"fallback\"}}]}\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}))
			defer fallbackUpstream.Close()

			srv := newInMemoryServer(t)
			tt.configureTimeout(srv)
			cfg := &model.Config{
				ID:           9528,
				Name:         "multi-url-stream-failure-test",
				URLs:         channelURLsForTest(failureUpstream.URL, fallbackUpstream.URL),
				Priority:     1,
				ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
				Enabled:      true,
			}

			// 强制第一跳命中流故障 URL。模型级流故障不应改打同渠道的第二个 URL。
			srv.urlSelector.CooldownURL(cfg.ID, fallbackUpstream.URL)
			result := srv.testChannelAPI(context.Background(), cfg, "sk-test", &testutil.TestChannelRequest{
				Model:          "gpt-4o-mini",
				ClientProtocol: "openai",
				Content:        "hello",
				Stream:         true,
			})

			if statusCode, _ := getResultInt(result["status_code"]); statusCode != tt.wantStatus {
				t.Fatalf("status_code=%d, want %d, result=%+v", statusCode, tt.wantStatus, result)
			}
			if got := failureCalls.Load(); got != 1 {
				t.Fatalf("failure URL calls=%d, want 1", got)
			}
			if got := fallbackCalls.Load(); got != 0 {
				t.Fatalf("model-scoped stream failure retried another URL: calls=%d", got)
			}
			if srv.urlSelector.IsCooledDown(cfg.ID, failureUpstream.URL) {
				t.Fatalf("model-scoped stream failure must not cool URL, status=%d url=%s", tt.wantStatus, failureUpstream.URL)
			}
		})
	}
}

func TestExecuteChannelTestWithCooldown_RespectsRPMLimitWithoutCooldown(t *testing.T) {
	t.Parallel()
	hits := 0
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-test","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)

	cfg := &model.Config{
		ID:                    9528,
		Name:                  "rpm-limited-test",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Priority:              1,
		RPMLimit:              1,
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:               true,
	}
	req := &testutil.TestChannelRequest{
		Model:          "gpt-4o-mini",
		ClientProtocol: "openai",
		Content:        "hello",
	}

	first := srv.executeChannelTestWithCooldown(context.Background(), cfg, 0, "sk-test", req, true)
	if success, _ := first["success"].(bool); !success {
		t.Fatalf("first test should succeed, got result=%+v", first)
	}

	second := srv.executeChannelTestWithCooldown(context.Background(), cfg, 0, "sk-test", req, true)
	if success, _ := second["success"].(bool); success {
		t.Fatalf("second test should be RPM limited, got result=%+v", second)
	}
	if limited, _ := second["rpm_limited"].(bool); !limited {
		t.Fatalf("expected rpm_limited marker, got result=%+v", second)
	}
	if action, _ := second["cooldown_action"].(string); action != "rpm_limited_no_cooldown" {
		t.Fatalf("cooldown_action=%q, want rpm_limited_no_cooldown, result=%+v", action, second)
	}
	if retryAfterMs, _ := getResultInt(second["retry_after_ms"]); retryAfterMs <= 0 {
		t.Fatalf("retry_after_ms=%d, want positive value, result=%+v", retryAfterMs, second)
	}
	if hits != 1 {
		t.Fatalf("upstream hits=%d, want 1", hits)
	}
}

/**
 * @brief 验证管理探测的显式模型冷却规则使用实际上游模型。
 * @param t 测试上下文。
 */
func TestExecuteChannelTestWithCooldown_ModelCooldownUsesSentModelKey(t *testing.T) {
	t.Parallel()
	const sentModel = "model-b"

	var upstreamModel string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
		} else {
			upstreamModel, _ = body["model"].(string)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"code":"model_cooldown","message":"model temporarily unavailable","model":"model-b","reset_seconds":300}}`))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	ctx := context.Background()
	cfg, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:     "model-cooldown-sent-key-test",
		URLs:     model.ChannelURLs{{URL: upstream.URL}},
		Priority: 1,
		ModelEntries: []model.ModelEntry{
			{Model: "model-a", RedirectModel: "model-b"},
			{Model: "model-b", RedirectModel: sentModel},
			{Model: sentModel, RedirectModel: "model-d"},
		},
		CooldownDetectionRules: &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
			Enabled: true, Name: "Sent upstream model", StatusCodes: []int{http.StatusTooManyRequests},
			Scope: model.CooldownScopeModel, Mode: model.CooldownModeFixed, CooldownSeconds: 300,
		}}},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("create config: %v", err)
	}

	req := &testutil.TestChannelRequest{
		Model:          "model-a",
		ClientProtocol: "openai",
		Content:        "hello",
	}
	result := srv.executeChannelTestWithCooldown(ctx, cfg, 0, "sk-test", req, true)
	if action, _ := result["cooldown_action"].(string); action != "model_cooldown_applied" {
		t.Fatalf("cooldown_action=%q, want model_cooldown_applied; result=%+v", action, result)
	}
	if upstreamModel != sentModel {
		t.Fatalf("upstream model=%q, want %q", upstreamModel, sentModel)
	}

	cooldowns, err := srv.store.GetAllModelCooldowns(ctx)
	if err != nil {
		t.Fatalf("get model cooldowns: %v", err)
	}
	if until := cooldowns[cfg.ID][sentModel]; !until.After(time.Now()) {
		t.Fatalf("sent model cooldown=%s, want active cooldown", until.Format(time.RFC3339))
	}
	if _, exists := cooldowns[cfg.ID]["model-d"]; exists {
		t.Fatal("model cooldown must not be re-resolved after the request")
	}
}

func TestTestChannelAPI_MultiURLPlainText502DoesNotFallback(t *testing.T) {
	t.Parallel()
	failCalls := 0
	okCalls := 0

	failUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failCalls++
		w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("error code: 502"))
	}))
	defer failUpstream.Close()

	okUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		okCalls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-test","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
	defer okUpstream.Close()

	srv := newInMemoryServer(t)

	cfg := &model.Config{
		ID:           9528,
		Name:         "multi-url-plain-502-test",
		URLs:         channelURLsForTest(failUpstream.URL, okUpstream.URL),
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:      true,
	}

	// 强制第一跳命中 502 的坏 URL，text/plain 错误体也必须保持模型级语义。
	srv.urlSelector.CooldownURL(cfg.ID, okUpstream.URL)

	req := &testutil.TestChannelRequest{
		Model:          "gpt-4o-mini",
		ClientProtocol: "openai",
		Content:        "hello",
	}

	result := srv.testChannelAPI(context.Background(), cfg, "sk-test", req)
	success, _ := result["success"].(bool)
	if success {
		t.Fatalf("expected plain 502 failure, got result=%+v", result)
	}
	if failCalls < 1 || okCalls != 0 {
		t.Fatalf("expected only failing URL attempted, failCalls=%d okCalls=%d", failCalls, okCalls)
	}
	if srv.urlSelector.IsCooledDown(cfg.ID, failUpstream.URL) {
		t.Fatalf("model-scoped 502 must not cool URL, url=%s", failUpstream.URL)
	}
}

func TestTestChannelAPI_NonStreamUsesConfiguredTimeout(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(160 * time.Millisecond):
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-test","choices":[{"message":{"content":"late"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.nonStreamTimeout = 25 * time.Millisecond

	cfg := &model.Config{
		ID:           9530,
		Name:         "non-stream-timeout-test",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:      true,
	}
	req := &testutil.TestChannelRequest{
		Model:          "gpt-4o-mini",
		ClientProtocol: "openai",
		Content:        "hello",
		Stream:         false,
	}

	start := time.Now()
	result := srv.testChannelAPI(context.Background(), cfg, "sk-test", req)
	elapsed := time.Since(start)

	if success, _ := result["success"].(bool); success {
		t.Fatalf("expected timeout failure, got result=%+v", result)
	}
	if elapsed >= 120*time.Millisecond {
		t.Fatalf("expected configured timeout before delayed upstream response, elapsed=%v result=%+v", elapsed, result)
	}
	if statusCode, _ := getResultInt(result["status_code"]); statusCode != http.StatusGatewayTimeout {
		t.Fatalf("status_code=%d, want %d, result=%+v", statusCode, http.StatusGatewayTimeout, result)
	}
}

func TestTestChannelAPI_StreamFirstValidContentTimeoutIgnoresHeartbeats(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		lateContent := time.NewTimer(500 * time.Millisecond)
		defer lateContent.Stop()

		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				_, _ = w.Write([]byte(": keep-alive\n\n"))
				flusher.Flush()
			case <-lateContent.C:
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"late\"}}]}\n\n"))
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
				flusher.Flush()
				return
			}
		}
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.firstByteTimeout = 30 * time.Millisecond

	cfg := &model.Config{
		ID:           9531,
		Name:         "stream-first-content-timeout-test",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:      true,
	}
	req := &testutil.TestChannelRequest{
		Model:          "gpt-4o-mini",
		ClientProtocol: "openai",
		Content:        "hello",
		Stream:         true,
	}

	start := time.Now()
	result := srv.testChannelAPI(context.Background(), cfg, "sk-test", req)
	elapsed := time.Since(start)

	if success, _ := result["success"].(bool); success {
		t.Fatalf("expected first valid stream content timeout, got result=%+v", result)
	}
	if elapsed >= 400*time.Millisecond {
		t.Fatalf("expected timeout before late content, elapsed=%v result=%+v", elapsed, result)
	}
	if statusCode, _ := getResultInt(result["status_code"]); statusCode != util.StatusFirstByteTimeout {
		t.Fatalf("status_code=%d, want %d, result=%+v", statusCode, util.StatusFirstByteTimeout, result)
	}
	if _, ok := result["first_byte_duration_ms"]; ok {
		t.Fatalf("heartbeat must not set first_byte_duration_ms, result=%+v", result)
	}
}

func TestTestChannelAPI_ResponsesMetadataDoesNotStopFirstContentTimeout(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `data: {"type":"response.created","response":{"status":"in_progress"}}`+"\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(100 * time.Millisecond):
			_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"late"}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.firstByteTimeout = 30 * time.Millisecond
	result := srv.testChannelAPI(context.Background(), &model.Config{
		ID:           9533,
		Name:         "responses-metadata-first-content-timeout-test",
		URLs:         model.ChannelURLs{{URL: upstream.URL, Protocols: []string{"codex"}}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-5.6-sol"}},
		Enabled:      true,
	}, "sk-test", &testutil.TestChannelRequest{
		Model:          "gpt-5.6-sol",
		ClientProtocol: "codex",
		Content:        "hello",
		Stream:         true,
	})

	if success, _ := result["success"].(bool); success {
		t.Fatalf("Responses metadata must not count as valid content, result=%+v", result)
	}
	if statusCode, _ := getResultInt(result["status_code"]); statusCode != util.StatusFirstByteTimeout {
		t.Fatalf("status_code=%d, want %d, result=%+v", statusCode, util.StatusFirstByteTimeout, result)
	}
	if _, ok := result["first_byte_duration_ms"]; ok {
		t.Fatalf("Responses metadata must not set first_byte_duration_ms, result=%+v", result)
	}
}

func TestTestChannelAPI_StreamFirstValidContentTimeoutEOFReturns598(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)
	srv.firstByteTimeout = 10 * time.Millisecond
	srv.client = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       &heartbeatThenContextEOFBody{ctx: req.Context()},
			Request:    req,
		}, nil
	})}

	result := srv.testChannelAPI(context.Background(), &model.Config{
		ID:           9532,
		Name:         "stream-first-content-timeout-eof-test",
		URLs:         model.ChannelURLs{{URL: "http://test-upstream.invalid"}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:      true,
	}, "sk-test", &testutil.TestChannelRequest{
		Model:          "gpt-4o-mini",
		ClientProtocol: "openai",
		Content:        "hello",
		Stream:         true,
	})

	if statusCode, _ := getResultInt(result["status_code"]); statusCode != util.StatusFirstByteTimeout {
		t.Fatalf("status_code=%d, want %d, result=%+v", statusCode, util.StatusFirstByteTimeout, result)
	}
}

type heartbeatThenContextEOFBody struct {
	ctx       context.Context
	heartbeat bool
}

func (b *heartbeatThenContextEOFBody) Read(p []byte) (int, error) {
	if !b.heartbeat {
		b.heartbeat = true
		return copy(p, ": keep-alive\n\n"), nil
	}
	<-b.ctx.Done()
	return 0, io.EOF
}

func (b *heartbeatThenContextEOFBody) Close() error {
	return nil
}

func TestHandleChannelTest_InvalidRequestDoesNotLeakDecoderError(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)

	c, w := newTestContext(t, newJSONRequestBytes(http.MethodPost, "/admin/channels/1/test", []byte(`{"model":123,"client_protocol":"anthropic"}`)))
	c.Params = gin.Params{{Key: "id", Value: "1"}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusBadRequest, w.Body.String())
	}
	resp := mustParseAPIResponse[json.RawMessage](t, w.Body.Bytes())
	if resp.Error != "invalid request" {
		t.Fatalf("error=%q, want generic invalid request", resp.Error)
	}
	if strings.Contains(resp.Error, "unmarshal") || strings.Contains(resp.Error, "TestChannelRequest") {
		t.Fatalf("decoder detail leaked in response: %q", resp.Error)
	}
}

func TestHandleChannelTest_RejectsBaseURL(t *testing.T) {
	t.Parallel()
	failCalls := 0
	failUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failCalls++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failUpstream.Close()

	okCalls := 0
	okUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		okCalls++
		w.WriteHeader(http.StatusOK)
	}))
	defer okUpstream.Close()

	srv := newInMemoryServer(t)
	ctx := context.Background()

	cfg := &model.Config{
		Name:         "channel-test-reject-base-url",
		URLs:         channelURLsForTest(failUpstream.URL, okUpstream.URL),
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:      true,
	}
	created, err := srv.store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"}}); err != nil {
		t.Fatalf("添加 API key 失败: %v", err)
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+fmt.Sprintf("%d", created.ID)+"/test", map[string]any{
		"model":           "gpt-4o-mini",
		"client_protocol": "openai",
		"base_url":        okUpstream.URL,
	}))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}

	srv.HandleChannelTest(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusBadRequest, w.Body.String())
	}

	resp := mustParseAPIResponse[json.RawMessage](t, w.Body.Bytes())
	if resp.Success {
		t.Fatalf("expected success=false, resp=%+v", resp)
	}
	if !strings.Contains(resp.Error, "/test-url") {
		t.Fatalf("expected error to guide /test-url, got %q", resp.Error)
	}
	if failCalls != 0 || okCalls != 0 {
		t.Fatalf("expected no upstream request, failCalls=%d okCalls=%d", failCalls, okCalls)
	}
}

func TestHandleChannelURLTest_UsesForcedURL(t *testing.T) {
	t.Parallel()
	failCalls := 0
	failUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failCalls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"type":"server_error","message":"should not hit this url"}}`))
	}))
	defer failUpstream.Close()

	okCalls := 0
	okUpstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		okCalls++
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "wrong protocol path", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-test","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
	defer okUpstream.Close()

	srv := newInMemoryServer(t)
	ctx := context.Background()

	cfg := &model.Config{
		Name:         "single-url-test",
		URLs:         model.ChannelURLs{{URL: failUpstream.URL, Protocols: []string{"anthropic"}}, {URL: okUpstream.URL, Protocols: []string{"openai"}}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o-mini"}},
		Enabled:      true,
	}
	created, err := srv.store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"}}); err != nil {
		t.Fatalf("添加 API key 失败: %v", err)
	}
	// selector 和多 URL 顺序都不该影响显式单 URL 测试。
	srv.urlSelector.CooldownURL(created.ID, okUpstream.URL)

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+fmt.Sprintf("%d", created.ID)+"/test-url", map[string]any{
		"model":           "gpt-4o-mini",
		"client_protocol": "openai",
		"base_url":        okUpstream.URL,
	}))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}

	srv.HandleChannelURLTest(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	dataSuccess, _ := resp.Data["success"].(bool)
	if !dataSuccess {
		t.Fatalf("expected success=true, data=%+v", resp.Data)
	}
	if failCalls != 0 {
		t.Fatalf("expected forced base_url to skip fail url, failCalls=%d", failCalls)
	}
	if okCalls != 1 {
		t.Fatalf("expected forced base_url called once, okCalls=%d", okCalls)
	}
}

// TestHandleChannelTest_NoAPIKey 渠道存在但无 API key
func TestHandleChannelTest_NoAPIKey(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)
	ctx := context.Background()

	// 创建渠道但不添加 API key
	cfg := &model.Config{
		Name:         "no-key-channel",
		URLs:         model.ChannelURLs{{URL: "http://test.example.com"}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "test-model"}},
		Enabled:      true,
	}
	created, err := srv.store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	reqBody := map[string]any{
		"model":           "test-model",
		"client_protocol": "anthropic",
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", reqBody))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	// 状态码 200，但 data 中 success=false
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	// RespondJSON 包装 success=true (外层), data 内部有 success: false
	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if !resp.Success {
		t.Fatalf("外层 APIResponse.Success 应为 true, error=%q", resp.Error)
	}

	dataSuccess, _ := resp.Data["success"].(bool)
	if dataSuccess {
		t.Fatal("data.success 应为 false（渠道无 API key）")
	}

	dataError, _ := resp.Data["error"].(string)
	if dataError == "" {
		t.Fatal("data.error 不应为空")
	}
}

func TestHandleChannelTest_CodexOAuthWithoutAPIKey(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer at-admin-test" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("ChatGPT-Account-ID"); got != "account-admin-test" {
			t.Errorf("ChatGPT-Account-ID = %q", got)
		}
		if r.Header.Get("X-Api-Key") != "" {
			t.Errorf("X-Api-Key must be removed: %q", r.Header.Get("X-Api-Key"))
		}
		if got := r.Header.Get("Accept-Encoding"); got != "" {
			t.Errorf("Accept-Encoding = %q, want none like the official Codex client", got)
		}
		if r.Header.Get("User-Agent") != codexUserAgent || r.Header.Get("Originator") != "codex-tui" ||
			r.Header.Get("Session-Id") == "" {
			t.Errorf("incomplete Codex OAuth headers: %v", r.Header)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Codex-Primary-Used-Percent", "8")
		w.Header().Set("X-Codex-Primary-Window-Minutes", "10080")
		w.Header().Set("X-Codex-Primary-Reset-At", "1786851417")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_admin\",\"status\":\"completed\"}}\n\n")
	}))

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	created := createCodexOAuthChannelForAdminTest(t, srv, upstream.URL+"/backend-api/codex/responses")
	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model":           "gpt-5.6-sol",
		"client_protocol": "codex",
		"stream":          true,
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := resp.Data["success"].(bool); !resp.Success || !success {
		t.Fatalf("Codex OAuth channel test failed: %+v", resp)
	}
	if got, _ := resp.Data["total_keys"].(float64); got != 0 {
		t.Fatalf("total_keys=%v, want 0", resp.Data["total_keys"])
	}
	if got, _ := resp.Data["tested_key_index"].(float64); got != -1 {
		t.Fatalf("tested_key_index=%v, want -1", resp.Data["tested_key_index"])
	}
	persisted, err := srv.store.GetConfig(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	credential, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil || credential.PassiveUsage == nil || len(credential.PassiveUsage.Windows) != 1 {
		t.Fatalf("persisted Codex quota = (%#v, %v)", credential, err)
	}
	window := credential.PassiveUsage.Windows[0]
	if window.UsedPercent != 8 || window.LimitWindowSeconds != 7*24*60*60 || window.ResetAt != 1786851417 {
		t.Fatalf("persisted Codex quota window = %#v", window)
	}
}

/**
 * @brief 后台 Codex OAuth 推理测试使用服务端客户端版本，不受旧自定义版本头影响。
 * @param t Go 测试上下文。
 */
func TestHandleChannelTest_CodexOAuthUsesServerClientIdentity(t *testing.T) {
	t.Parallel()
	for _, useWebSocket := range []bool{false, true} {
		t.Run(fmt.Sprintf("websocket=%t", useWebSocket), func(t *testing.T) {
			upgrader := websocket.Upgrader{}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("Version"); got != codexauth.DefaultClientVersion {
					t.Errorf("Version=%q, want %q", got, codexauth.DefaultClientVersion)
				}
				if got := r.Header.Get("User-Agent"); got != codexauth.DefaultUserAgent {
					t.Errorf("User-Agent=%q, want %q", got, codexauth.DefaultUserAgent)
				}
				if got := websocket.IsWebSocketUpgrade(r); got != useWebSocket {
					t.Errorf("WebSocket upgrade=%t, want %t", got, useWebSocket)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				frames := []string{
					`{"type":"response.output_text.delta","delta":"hello"}`,
					`{"type":"response.completed","response":{"id":"resp_identity","status":"completed"}}`,
				}
				if useWebSocket {
					conn, err := upgrader.Upgrade(w, r, nil)
					if err != nil {
						t.Errorf("upgrade WebSocket: %v", err)
						return
					}
					defer func() { _ = conn.Close() }()
					if _, _, err := conn.ReadMessage(); err != nil {
						t.Errorf("read test request: %v", err)
						return
					}
					for _, frame := range frames {
						if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
							t.Errorf("write test response: %v", err)
							return
						}
					}
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				for _, frame := range frames {
					_, _ = fmt.Fprintf(w, "data: %s\n\n", frame)
				}
			}))
			defer upstream.Close()

			srv := newInMemoryServer(t)
			srv.client = upstream.Client()
			cfg := createCodexOAuthChannelForAdminTest(t, srv, upstream.URL+"/backend-api/codex/responses")
			cfg.Websockets = useWebSocket
			cfg.ModelEntries = []model.ModelEntry{{Model: "gpt-6.2-sol"}}
			cfg.CustomRequestRules = &model.CustomRequestRules{Headers: []model.CustomHeaderRule{
				{Action: model.RuleActionOverride, Name: "Version", Value: "0.159.2"},
			}}
			if _, err := srv.store.UpdateConfig(context.Background(), cfg.ID, cfg); err != nil {
				t.Fatalf("update channel: %v", err)
			}
			channelID := fmt.Sprint(cfg.ID)
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
				"model": "gpt-6.2-sol", "client_protocol": "codex", "stream": true,
				"headers": map[string]string{"User-Agent": "codex-tui/0.159.2", "Version": "0.159.2"},
			}))
			c.Params = gin.Params{{Key: "id", Value: channelID}}
			srv.HandleChannelTest(c)

			result := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
			if success, _ := result.Data["success"].(bool); w.Code != http.StatusOK || !result.Success || !success {
				t.Fatalf("channel test failed: status=%d result=%+v", w.Code, result)
			}
		})
	}
}

func TestHandleChannelTest_CodexOAuthWithoutQuotaHeadersLeavesUsageEmpty(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_admin\",\"status\":\"completed\"}}\n\n")
	}))

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	created := createCodexOAuthChannelForAdminTest(t, srv, upstream.URL+"/backend-api/codex/responses")
	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model": "gpt-5.6-sol", "client_protocol": "codex", "stream": true,
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	persisted, err := srv.store.GetConfig(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	credential, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil || credential.PassiveUsage != nil {
		t.Fatalf("persisted Codex quota = (%#v, %v)", credential, err)
	}
}

func TestHandleChannelTest_CodexOAuthPersistsQuotaFromSSE(t *testing.T) {
	t.Parallel()
	const rateLimitEvent = `{"type":"codex.rate_limits","plan_type":"pro","rate_limits":{"allowed":true,"limit_reached":false,"primary":{"used_percent":10,"window_minutes":10080,"reset_after_seconds":571277,"reset_at":1786851417},"secondary":null},"code_review_rate_limits":null,"additional_rate_limits":{"gpt-reserve":{"allowed":true,"limit_reached":false,"primary":{"used_percent":0,"window_minutes":10080,"reset_after_seconds":604800,"reset_at":1786884940},"secondary":null}},"credits":{"has_credits":false,"unlimited":false,"balance":"0"},"promo":null}`
	resetAt := time.Now().Add(24 * time.Hour).Unix()
	currentRateLimitEvent := strings.NewReplacer("1786851417", strconv.FormatInt(resetAt, 10), "1786884940", strconv.FormatInt(resetAt, 10)).Replace(rateLimitEvent)
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+currentRateLimitEvent+"\n\n")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_admin\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1000,\"output_tokens\":100}}}\n\n")
	}))

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	created := createCodexOAuthChannelForAdminTest(t, srv, upstream.URL+"/backend-api/codex/responses")
	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model": "gpt-5.6-sol", "client_protocol": "codex", "stream": true,
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := response.Data["success"].(bool); !response.Success || !success {
		t.Fatalf("Codex OAuth channel test failed: %+v", response)
	}
	if raw, _ := response.Data["raw_response"].(string); !strings.Contains(raw, currentRateLimitEvent) {
		t.Fatalf("raw_response lost codex.rate_limits event: %q", raw)
	}
	persisted, err := srv.store.GetConfig(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	credential, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil {
		t.Fatal(err)
	}
	if credential.PassiveUsage == nil || len(credential.PassiveUsage.Windows) != 2 {
		t.Fatalf("missing persisted Codex SSE quota: %#v", credential)
	}
	if credential.QuotaCostUsage == nil || len(credential.QuotaCostUsage.Windows) != 2 {
		t.Fatalf("missing cost windows: %+v", credential.QuotaCostUsage)
	}
	for _, window := range credential.QuotaCostUsage.Windows {
		cost := quotaCostViewAt(t, srv.store, created.ID, time.Now()).FindWindow(window.Key)
		if cost == nil {
			t.Fatalf("missing cost view for %s", window.Key)
		}
		if window.Family == oauthcost.FamilyCodex && cost.StandardCostMicroUSD <= 0 {
			t.Fatalf("first detection cost was lost: %+v", window)
		}
		if window.Family == oauthcost.FamilyCodexReserve && cost.StandardCostMicroUSD != 0 {
			t.Fatalf("main-model detection charged reserve window: %+v", window)
		}
	}
	primary := credential.PassiveUsage.Windows[0]
	if primary.Scope != "codex" || primary.LimitName != "codex" || primary.Kind != "primary" ||
		primary.UsedPercent != 10 || primary.LimitWindowSeconds != 10080*60 || primary.ResetAt != resetAt {
		t.Fatalf("persisted Codex primary SSE quota window = %#v", primary)
	}
	additional := credential.PassiveUsage.Windows[1]
	if additional.Scope != "gpt-reserve" || additional.LimitName != "gpt-reserve" ||
		additional.Kind != "primary" || additional.UsedPercent != 0 ||
		additional.LimitWindowSeconds != 10080*60 || additional.ResetAt != resetAt {
		t.Fatalf("persisted Codex additional SSE quota window = %#v", additional)
	}
}

func TestHandleChannelTest_CodexReserveAliasPreservesQuotaCost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, active, group, transport string
		weeklySecondary                bool
		// Generic reserve fields are sufficient when the active identity is known.
		noReserveBlock bool
		// genericResetSkew shifts the generic reset_at away from the named
		// block so the two are no longer byte-identical.
		genericResetSkew int64
	}{
		{name: "header direct group", active: "gpt-reserve", group: "gpt-reserve", transport: "header"},
		{name: "header prefixed group", active: "codex_reserve", group: "reserve", transport: "header"},
		{name: "header limit name", active: "gpt-reserve", group: "reserve", transport: "header"},
		{name: "header keeps main secondary", active: "gpt-reserve", group: "reserve", transport: "header", weeklySecondary: true},
		{name: "header active without group headers", active: "gpt-reserve", transport: "header", noReserveBlock: true},
		{name: "header reserve metered feature", active: "base_model_inference", transport: "header", noReserveBlock: true},
		{name: "header named reserve overrides generic alias", active: "base_model_inference", group: "reserve", transport: "header", genericResetSkew: 1},
		{name: "SSE metered limit", active: "gpt-reserve", transport: "sse"},
		{name: "SSE metered without additional block", active: "gpt-reserve", transport: "sse", noReserveBlock: true},
		{name: "SSE metered with skewed generic reset", active: "gpt-reserve", transport: "sse", genericResetSkew: 1},
		{name: "SSE metered by unknown identity with named reserve", active: "unknown_limit", transport: "sse"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := time.Now().UTC().Add(-time.Minute)
			mainReset := base.Add(6 * 24 * time.Hour).Unix()
			// reserve 刚进入新周期：reset 比主窗口晚约一天，使用率远低于主额度。
			reserveReset := mainReset + 24*3600
			mainKind := "primary"
			mainEvent := fmt.Sprintf(`{"type":"codex.rate_limits","metered_limit_name":"premium","rate_limits":{"primary":{"used_percent":50,"window_minutes":10080,"reset_at":%d}}}`, mainReset)
			if tc.weeklySecondary {
				mainKind = "secondary"
				mainEvent = fmt.Sprintf(`{"type":"codex.rate_limits","metered_limit_name":"premium","rate_limits":{"primary":{"used_percent":20,"window_minutes":300,"reset_at":%d},"secondary":{"used_percent":50,"window_minutes":10080,"reset_at":%d}}}`, base.Add(4*time.Hour).Unix(), mainReset)
			}
			reserveBlock := fmt.Sprintf(`,"additional_rate_limits":{"gpt-reserve":{"primary":{"used_percent":8,"window_minutes":10080,"reset_at":%d}}}`, reserveReset)
			if tc.noReserveBlock {
				reserveBlock = ""
			}
			reserveEvent := fmt.Sprintf(`{"type":"codex.rate_limits","plan_type":"pro","metered_limit_name":%q,"rate_limits":{"primary":{"used_percent":8,"window_minutes":10080,"reset_at":%d},"secondary":null}%s}`, tc.active, reserveReset+tc.genericResetSkew, reserveBlock)
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if tc.transport == "header" {
					w.Header().Set("X-Codex-Active-Limit", tc.active)
					w.Header().Set("X-Codex-Primary-Used-Percent", "8")
					w.Header().Set("X-Codex-Primary-Window-Minutes", "10080")
					w.Header().Set("X-Codex-Primary-Reset-At", strconv.FormatInt(reserveReset+tc.genericResetSkew, 10))
					if !tc.noReserveBlock {
						prefix := "X-Codex-" + tc.group
						w.Header().Set(prefix+"-Limit-Name", "gpt-reserve")
						w.Header().Set(prefix+"-Primary-Used-Percent", "8")
						w.Header().Set(prefix+"-Primary-Window-Minutes", "10080")
						w.Header().Set(prefix+"-Primary-Reset-At", strconv.FormatInt(reserveReset, 10))
					}
					_, _ = io.WriteString(w, "data: "+mainEvent+"\n\n")
				} else {
					_, _ = io.WriteString(w, "data: "+reserveEvent+"\n\n")
				}
				_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"quota-alias\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1000,\"output_tokens\":100}}}\n\n")
			}))
			defer upstream.Close()
			srv := newInMemoryServer(t)
			srv.client = upstream.Client()
			created := createCodexOAuthChannelForAdminTest(t, srv, upstream.URL+"/backend-api/codex/responses")
			summary := &oauthUsageSummary{Provider: "codex", Windows: []oauthUsageWindow{
				{LimitName: "codex", Kind: mainKind, UsedPercent: 50, RemainingPercent: 50, LimitWindowSeconds: 604800, ResetAt: mainReset, SampledAt: base},
				{LimitName: "gpt-reserve", Kind: "primary", UsedPercent: 6, RemainingPercent: 94, LimitWindowSeconds: 604800, ResetAt: reserveReset, SampledAt: base},
			}}
			if tc.weeklySecondary {
				summary.Windows = append(summary.Windows, oauthUsageWindow{LimitName: "codex", Kind: "primary", UsedPercent: 20, RemainingPercent: 80, LimitWindowSeconds: 18000, ResetAt: base.Add(4 * time.Hour).Unix(), SampledAt: base})
			}
			if _, err := srv.persistOAuthUsage(context.Background(), created, summary, base, base); err != nil {
				t.Fatal(err)
			}
			if err := srv.store.AddLog(context.Background(), &model.LogEntry{
				Time: model.JSONTime{Time: base}, ChannelID: created.ID, Model: "gpt-5.6-sol", StatusCode: http.StatusOK, Cost: 12,
			}); err != nil {
				t.Fatal(err)
			}
			lastCost := int64(12_000_000)
			wantReserveUsed := 8.0
			channelID := strconv.FormatInt(created.ID, 10)
			for attempt := range 2 {
				c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
					"model": "gpt-5.6-sol", "client_protocol": "codex", "stream": true,
				}))
				c.Params = gin.Params{{Key: "id", Value: channelID}}
				srv.HandleChannelTest(c)
				response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
				if success, _ := response.Data["success"].(bool); w.Code != http.StatusOK || !response.Success || !success {
					t.Fatalf("detection %d failed: status=%d response=%+v", attempt, w.Code, response)
				}
				cfg, err := srv.store.GetConfig(context.Background(), created.ID)
				if err != nil {
					t.Fatal(err)
				}
				credential, err := codexauth.ParseCredential([]byte(cfg.OAuthCredential))
				if err != nil {
					t.Fatal(err)
				}
				main := oauthcost.Find(credential.QuotaCostUsage, "codex|"+mainKind)
				view := quotaCostViewAt(t, srv.store, created.ID, time.Now())
				mainCost := view.FindWindow("codex|" + mainKind)
				if main == nil || mainCost == nil || mainCost.StandardCostMicroUSD <= lastCost || main.CountFromAt != 0 || main.ResetAt != mainReset || main.SampledUpstreamUsedPercent == nil || *main.SampledUpstreamUsedPercent != 50 {
					t.Fatalf("unexpected main quota after detection %d: %+v; previous cost=%d", attempt, main, lastCost)
				}
				lastCost = mainCost.StandardCostMicroUSD
				reserve := oauthcost.Find(credential.QuotaCostUsage, "gpt-reserve|primary")
				reserveCost := view.FindWindow("gpt-reserve|primary")
				if reserve == nil || reserveCost == nil || reserveCost.StandardCostMicroUSD != 0 || reserve.ResetAt != reserveReset || reserve.SampledUpstreamUsedPercent == nil || *reserve.SampledUpstreamUsedPercent != wantReserveUsed {
					t.Fatalf("reserve quota = %+v, want used=%g reset=%d", reserve, wantReserveUsed, reserveReset)
				}
				if tc.transport == "sse" && credential.PassiveUsage != nil {
					for _, window := range credential.PassiveUsage.Windows {
						if strings.EqualFold(window.Scope, "codex") {
							t.Fatalf("reserve-metered response wrote passive main window: %+v", window)
						}
					}
				}
			}
		})
	}
}

/**
 * @brief 管理测试使用 OAuth 凭据，并在出站前中和 Anthropic 测试模板的身份句。
 * @param t 测试上下文。
 */
func TestHandleChannelTest_AntigravityOAuthWithoutAPIKey(t *testing.T) {
	t.Parallel()
	var upstreamBody []byte
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1internal:generateContent" || r.URL.RawQuery != "" ||
			r.Header.Get("Authorization") != "Bearer at-gravity-admin" {
			t.Errorf("unexpected Antigravity request: %s %v", r.URL.String(), r.Header)
		}
		upstreamBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"gravity test answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":3,"totalTokenCount":5}}}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	created := createAntigravityOAuthChannelForAdminTest(t, srv, upstream.URL)
	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model": "gemini-3-flash", "client_protocol": "anthropic", "stream": false, "content": "hello",
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}
	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := resp.Data["success"].(bool); !resp.Success || !success {
		t.Fatalf("Antigravity OAuth channel test failed: %+v", resp)
	}
	if got, _ := resp.Data["response_text"].(string); got != "gravity test answer" {
		t.Fatalf("response_text=%q data=%+v", got, resp.Data)
	}
	if gjson.GetBytes(upstreamBody, "project").String() != "gravity-admin-project" || gjson.GetBytes(upstreamBody, "request.contents").Array() == nil {
		t.Fatalf("invalid Antigravity request envelope: %s", upstreamBody)
	}
	parts := gjson.GetBytes(upstreamBody, "request.systemInstruction.parts").Array()
	if len(parts) != 3 || parts[1].Get("text").String() != "You are an AI agent." ||
		parts[2].Get("text").String() != "Answer the user's questions clearly and help with software engineering tasks." {
		t.Fatalf("Anthropic test identity not neutralized or instructions changed: %s", upstreamBody)
	}
	if got, _ := resp.Data["total_keys"].(float64); got != 0 {
		t.Fatalf("total_keys=%v, want 0", resp.Data["total_keys"])
	}
}

/**
 * @brief 验证管理检测用实际出站凭证处理 Antigravity 账号验证错误。
 * @param t 测试上下文。
 */
func TestHandleChannelTest_AntigravityValidationCredentialReplacement(t *testing.T) {
	t.Parallel()
	const rejection = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Verify your account to continue.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`
	for _, tc := range []struct {
		name           string
		stream         bool
		inBand         bool
		replaceAccount bool
	}{
		{name: "HTTP access token rotation"},
		{name: "HTTP account replacement", replaceAccount: true},
		{name: "HTTP 200 access token rotation", inBand: true},
		{name: "HTTP 200 account replacement", inBand: true, replaceAccount: true},
		{name: "SSE access token rotation", stream: true},
		{name: "SSE account replacement", stream: true, replaceAccount: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := newInMemoryServer(t)
			var channel *model.Config
			var renewed string
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer at-gravity-admin" {
					t.Error("channel test did not use the original access token")
				}
				updated, err := srv.store.CompareAndSwapOAuthCredential(r.Context(), channel.ID, channel.GetAuthType(), channel.OAuthCredential, renewed)
				if err != nil || !updated {
					t.Errorf("concurrent credential update=%t err=%v", updated, err)
				}
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: "+rejection+"\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if !tc.inBand {
					w.WriteHeader(http.StatusForbidden)
				}
				_, _ = io.WriteString(w, rejection)
			}))
			t.Cleanup(upstream.Close)
			srv.antigravityClient = upstream.Client()
			channel = createAntigravityOAuthChannelForAdminTest(t, srv, upstream.URL)
			renewed = string(setJSONValue([]byte(channel.OAuthCredential), "access_token", "renewed-at"))
			wantAction := "channel_cooldown_applied"
			if tc.replaceAccount {
				renewed = string(setJSONValue([]byte(renewed), "refresh_token", "another-rt"))
				wantAction = "credential_changed_no_cooldown"
			}
			channelID := fmt.Sprintf("%d", channel.ID)
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
				"model": "gemini-3-flash", "client_protocol": "gemini", "stream": tc.stream, "content": "hello",
			}))
			c.Params = gin.Params{{Key: "id", Value: channelID}}
			srv.HandleChannelTest(c)

			resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
			status, _ := getResultInt(resp.Data["status_code"])
			if !resp.Success || resp.Data["success"] != false || status != http.StatusForbidden ||
				resp.Data["cooldown_action"] != wantAction || resp.Data["error"] != "Verify your account to continue." {
				t.Fatalf("channel test result=%+v, want failed validation and %q", resp.Data, wantAction)
			}
			if tc.inBand {
				upstreamStatus, _ := getResultInt(resp.Data["upstream_status_code"])
				if upstreamStatus != http.StatusOK || resp.Data["upstream_response_body"] != rejection {
					t.Fatalf("channel test lost the original HTTP status or response: %+v", resp.Data)
				}
			}
			current, err := srv.store.GetConfig(t.Context(), channel.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !current.Enabled || current.OAuthCredential != renewed || (current.CooldownUntil > time.Now().Unix()) == tc.replaceAccount {
				t.Fatalf("enabled=%t credential changed=%t cooldown=%d", current.Enabled, current.OAuthCredential != renewed, current.CooldownUntil)
			}
		})
	}
}

/**
 * @brief 验证 Antigravity 管理测试处理非流式 2xx 内嵌限流，忽略其传输响应头中的 Retry-After。
 * @param t 测试上下文。
 */
func TestHandleChannelTest_AntigravityInBandRateLimit(t *testing.T) {
	t.Parallel()
	const rejection = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Capacity temporarily unavailable"}}`
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1200")
		_, _ = io.WriteString(w, rejection)
	}))
	srv := newInMemoryServer(t)
	srv.antigravityClient = upstream.Client()
	channel := createAntigravityOAuthChannelForAdminTest(t, srv, upstream.URL)
	channelID := fmt.Sprintf("%d", channel.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model": "gemini-3-flash", "client_protocol": "gemini", "stream": false, "content": "hello",
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}
	start := time.Now()
	srv.HandleChannelTest(c)
	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	status, _ := getResultInt(resp.Data["status_code"])
	upstreamStatus, _ := getResultInt(resp.Data["upstream_status_code"])
	if !resp.Success || resp.Data["success"] != false || status != http.StatusTooManyRequests || upstreamStatus != http.StatusOK ||
		resp.Data["error"] != "Capacity temporarily unavailable" || resp.Data["upstream_response_body"] != rejection {
		t.Fatalf("channel test result=%+v", resp.Data)
	}
	cooldowns, err := srv.store.GetAllModelCooldowns(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	until := cooldowns[channel.ID]["gemini-3-flash"]
	if until.Before(start) || until.After(start.Add(10*time.Minute)) {
		t.Fatalf("model cooldown=%v, want normal initial cooldown", until)
	}
}

/**
 * @brief 管理测试按代理语义拒绝 Gemini 零输出异常，保留原生及转换后的部分正文。
 * @param t 测试上下文。
 */
func TestHandleChannelTest_GeminiNonStreamZeroOutput(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{"gemini", "antigravity"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			srv := newInMemoryServer(t)
			reasons := []string{"MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL", "MALFORMED_RESPONSE"}
			if provider == "antigravity" {
				reasons = append(reasons, "empty-response")
			}
			for _, clientProtocol := range []string{"openai", "anthropic", "codex", "gemini"} {
				for _, reason := range reasons {
					for _, text := range []string{"", "partial"} {
						if reason == "empty-response" && text != "" {
							continue
						}
						t.Run(clientProtocol+"/"+reason+"/"+text, func(t *testing.T) {
							upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
								w.Header().Set("Content-Type", "application/json")
								payload := fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"text":%q}]},"finishReason":%q}],"usageMetadata":{"promptTokenCount":9,"candidatesTokenCount":5,"totalTokenCount":14}}`, text, reason)
								if reason == "empty-response" {
									payload = "{ \t\r\n }"
								}
								if provider == "antigravity" {
									payload = `{"response":` + payload + `}`
								}
								_, _ = io.WriteString(w, payload)
							}))
							ctx := t.Context()
							var created *model.Config
							if provider == "antigravity" {
								created = createAntigravityOAuthChannelForAdminTest(t, srv, upstream.URL)
							} else {
								var err error
								created, err = srv.store.CreateConfigWithAPIKeys(ctx, &model.Config{
									Name: "gemini-admin-test", URLs: model.ChannelURLs{{URL: upstream.URL, Protocols: []string{util.ProtocolGemini}}},
									ProtocolTransformMode: model.ProtocolTransformModeLocal, ModelEntries: []model.ModelEntry{{Model: "gemini-3-flash"}}, Enabled: true,
								}, []*model.APIKey{{APIKey: "sk-test-key"}})
								if err != nil {
									t.Fatal(err)
								}
							}
							t.Cleanup(func() {
								if err := srv.store.DeleteConfig(context.Background(), created.ID); err != nil {
									t.Fatalf("delete channel %d: %v", created.ID, err)
								}
								srv.removeDeletedChannelRuntimeState(created)
							})
							created.ModelEntries = append(created.ModelEntries, model.ModelEntry{Model: "gemini-other"})
							if _, err := srv.store.UpdateConfig(ctx, created.ID, created); err != nil {
								t.Fatal(err)
							}
							channelID := fmt.Sprintf("%d", created.ID)
							c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
								"model": "gemini-3-flash", "client_protocol": clientProtocol, "stream": false, "content": "hello",
							}))
							c.Params = gin.Params{{Key: "id", Value: channelID}}
							srv.HandleChannelTest(c)
							if w.Code != http.StatusOK {
								t.Fatalf("admin status=%d body=%s", w.Code, w.Body.String())
							}
							resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
							success, _ := resp.Data["success"].(bool)
							cooldowns, err := srv.store.GetAllModelCooldowns(ctx)
							if err != nil {
								t.Fatal(err)
							}
							if text != "" {
								incomplete := clientProtocol == "codex" && reason != "UNEXPECTED_TOOL_CALL"
								if success == incomplete || resp.Data["response_text"] != text || resp.Data["status_code"] != float64(http.StatusOK) {
									t.Fatalf("partial answer lost: %+v", resp.Data)
								}
								if incomplete {
									apiResponse, _ := resp.Data["api_response"].(map[string]any)
									if apiResponse["status"] != "incomplete" {
										t.Fatalf("partial response status changed: %+v", apiResponse)
									}
								} else if len(cooldowns[created.ID]) != 0 {
									t.Fatalf("partial answer caused cooldown: %v", cooldowns[created.ID])
								}
								return
							}
							if success || resp.Data["status_code"] != float64(http.StatusBadGateway) || resp.Data["upstream_status_code"] != float64(http.StatusOK) {
								t.Fatalf("zero output reported as success: %+v", resp.Data)
							}
							wantError := "Gemini response finished with " + reason
							if reason == "empty-response" {
								wantError = "Antigravity returned an empty response object"
							}
							if resp.Data["cooldown_action"] != "model_cooldown_applied" || resp.Data["error"] != wantError {
								t.Fatalf("failure classification=%+v", resp.Data)
							}
							if gjson.Get(fmt.Sprint(resp.Data["raw_response"]), "error.code").String() != "gemini_zero_output" {
								t.Fatalf("missing structured error: %+v", resp.Data)
							}
							if cost, _ := resp.Data["cost_usd"].(float64); cost != 0 {
								t.Fatalf("failed generation charged %v", cost)
							}
							if until := cooldowns[created.ID]["gemini-3-flash"]; !until.After(time.Now()) || len(cooldowns[created.ID]) != 1 {
								t.Fatalf("model cooldowns=%v", cooldowns[created.ID])
							}
							stored, err := srv.store.GetConfig(ctx, created.ID)
							if err != nil {
								t.Fatal(err)
							}
							if time.Unix(stored.CooldownUntil, 0).After(time.Now()) {
								t.Fatalf("channel unexpectedly cooled until %d", stored.CooldownUntil)
							}
						})
					}
				}
			}
		})
	}
}

/**
 * @brief 模拟已显式配置的 Antigravity 主备地址。
 */
const (
	antigravityAdminPrimaryURL  = "https://antigravity-primary.example"  ///< 容量错误的首选地址。
	antigravityAdminFallbackURL = "https://antigravity-fallback.example" ///< 管理端可重试的备用地址。
)

/**
 * @brief 验证管理测试在自定义上游遇到容量错误时切换到已配置的备用地址。
 * @param t 测试上下文。
 */
func TestHandleChannelTest_AntigravityCapacityUsesCustomFallback(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var baseURLs []string
	var requestTimes []time.Time
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		baseURL := req.URL.Scheme + "://" + req.URL.Host
		mu.Lock()
		baseURLs = append(baseURLs, baseURL)
		requestTimes = append(requestTimes, time.Now())
		mu.Unlock()

		status := http.StatusOK
		contentType := "application/json"
		body := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"fallback test answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":3,"totalTokenCount":5}}}`
		if baseURL == antigravityAdminPrimaryURL {
			status = http.StatusServiceUnavailable
			body = antigravityCapacityBodyForAdminTest
		} else if baseURL != antigravityAdminFallbackURL {
			t.Fatalf("unexpected Antigravity fallback URL: %s", baseURL)
		}
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{contentType}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}

	srv := newInMemoryServer(t)
	srv.antigravityClient = client
	created := createAntigravityOAuthChannelForAdminTest(t, srv, antigravityAdminPrimaryURL, antigravityAdminFallbackURL)
	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model": "gemini-3-flash", "client_protocol": "gemini", "stream": false, "content": "hello",
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}
	srv.HandleChannelTest(c)

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := resp.Data["success"].(bool); !resp.Success || !success {
		t.Fatalf("Antigravity fallback test failed: %+v", resp)
	}
	if got, _ := resp.Data["response_text"].(string); got != "fallback test answer" {
		t.Fatalf("response_text=%q data=%+v", got, resp.Data)
	}
	if got, _ := resp.Data["retry_strategy"].(string); got != "model_capacity_retry_1" {
		t.Fatalf("retry_strategy=%q data=%+v", got, resp.Data)
	}

	mu.Lock()
	gotURLs := append([]string(nil), baseURLs...)
	gotTimes := append([]time.Time(nil), requestTimes...)
	mu.Unlock()
	wantURLs := []string{antigravityAdminPrimaryURL, antigravityAdminFallbackURL}
	if !slices.Equal(gotURLs, wantURLs) {
		t.Fatalf("Antigravity test URLs=%v, want %v", gotURLs, wantURLs)
	}
	if delay := gotTimes[1].Sub(gotTimes[0]); delay < antigravityBaseURLFallbackDelay {
		t.Fatalf("fallback delay=%v, want >= %v", delay, antigravityBaseURLFallbackDelay)
	}
}

/**
 * @brief 验证默认地址的容量错误仅冷却模型一次，并保留真实 HTTP 状态。
 * @param t 测试上下文。
 */
func TestHandleChannelTest_AntigravityCapacityExhaustionAppliesCooldownOnce(t *testing.T) {
	t.Parallel()
	t.Run("HTTP 503", func(t *testing.T) {
		testHandleChannelAntigravityCapacityExhausted(t, http.StatusServiceUnavailable, "", util.ServerErrorInitialCooldown)
	})
	t.Run("HTTP 503 with Retry-After date", func(t *testing.T) {
		const delay = 45 * time.Second
		retryAfter := time.Now().UTC().Add(delay).Format(http.TimeFormat)
		testHandleChannelAntigravityCapacityExhausted(t, http.StatusServiceUnavailable, retryAfter, delay)
	})
	t.Run("HTTP 200 with error ignores Retry-After", func(t *testing.T) {
		testHandleChannelAntigravityCapacityExhausted(t, http.StatusOK, "300", util.ServerErrorInitialCooldown)
	})
}

/**
 * @brief 通过管理测试入口检查 daily 容量失败后的响应状态与模型冷却。
 * @param t 测试上下文。
 * @param status 上游 HTTP 状态。
 * @param retryAfter 上游响应头；为空不发送。
 * @param wantCooldown 预期冷却时长。
 */
func testHandleChannelAntigravityCapacityExhausted(t *testing.T, status int, retryAfter string, wantCooldown time.Duration) {
	t.Helper()
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		baseURL := req.URL.Scheme + "://" + req.URL.Host
		if baseURL != antigravityDailyBaseURL {
			t.Errorf("unexpected Antigravity default URL: %s", baseURL)
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"Sandbox Service Lockdown"}}`)),
				Request:    req,
			}, nil
		}
		headers := http.Header{"Content-Type": []string{"application/json"}}
		if retryAfter != "" {
			headers.Set("Retry-After", retryAfter)
		}
		return &http.Response{
			StatusCode: status,
			Header:     headers,
			Body:       io.NopCloser(strings.NewReader(antigravityCapacityBodyForAdminTest)),
			Request:    req,
		}, nil
	})}

	srv := newInMemoryServer(t)
	srv.antigravityClient = client
	created := createAntigravityOAuthChannelForAdminTest(t, srv, antigravityDailyBaseURL)
	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model": "gemini-3-flash", "client_protocol": "gemini", "stream": false, "content": "hello",
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}
	srv.HandleChannelTest(c)

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if got, _ := resp.Data["status_code"].(float64); got != http.StatusTooManyRequests {
		t.Fatalf("status_code=%v data=%+v", resp.Data["status_code"], resp.Data)
	}
	if got, _ := getResultInt(resp.Data["upstream_status_code"]); got != status {
		t.Fatalf("upstream_status_code=%d, want %d, data=%+v", got, status, resp.Data)
	}
	if got, ok := resp.Data["retry_strategy"]; ok {
		t.Fatalf("retry_strategy=%q data=%+v", got, resp.Data)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("capacity calls=%d, want 1", got)
	}
	cooldowns, err := srv.store.GetAllModelCooldowns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	remaining := time.Until(cooldowns[created.ID]["gemini-3-flash"])
	if remaining < wantCooldown-10*time.Second || remaining > wantCooldown+2*time.Second {
		t.Fatalf("capacity cooldown remaining=%v, want one %v cooldown", remaining, wantCooldown)
	}
}

/**
 * @brief 反重力模型不存在时仅冷却模型，明确 model_not_found 也不能直接返回而跳过冷却。
 * @param t 测试上下文。
 */
func TestHandleChannelTest_AntigravityNotFoundCoolsModelNotChannel(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{model.ProtocolTransformModeLocal, model.ProtocolTransformModeAuto, model.ProtocolTransformModeUpstream} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusNotFound)
				if mode == model.ProtocolTransformModeAuto {
					_, _ = io.WriteString(w, `{"error":{"code":"model_not_found","message":"model not found"}}`)
					return
				}
				_, _ = io.WriteString(w, `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`)
			}))
			t.Cleanup(upstream.Close)

			srv := newInMemoryServer(t)
			srv.antigravityClient = upstream.Client()
			created := createAntigravityOAuthChannelForAdminTest(t, srv, upstream.URL)
			created.ProtocolTransformMode = mode
			created.ModelEntries = append(created.ModelEntries, model.ModelEntry{Model: "gemini-other"})
			ctx := context.Background()
			if _, err := srv.store.UpdateConfig(ctx, created.ID, created); err != nil {
				t.Fatal(err)
			}
			channelID := fmt.Sprintf("%d", created.ID)
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
				"model": "gemini-3-flash", "client_protocol": "gemini", "stream": false, "content": "hello",
			}))
			c.Params = gin.Params{{Key: "id", Value: channelID}}
			srv.HandleChannelTest(c)

			resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
			if got, _ := resp.Data["cooldown_action"].(string); got != "model_cooldown_applied" {
				t.Fatalf("cooldown_action=%q data=%+v", got, resp.Data)
			}
			cooldowns, err := srv.store.GetAllModelCooldowns(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if until, ok := cooldowns[created.ID]["gemini-3-flash"]; !ok || !until.After(time.Now()) || len(cooldowns[created.ID]) != 1 {
				t.Fatalf("model cooldowns=%v, want only gemini-3-flash", cooldowns[created.ID])
			}
			stored, err := srv.store.GetConfig(ctx, created.ID)
			if err != nil {
				t.Fatal(err)
			}
			if time.Unix(stored.CooldownUntil, 0).After(time.Now()) {
				t.Fatalf("channel cooled until %d, want model-only cooldown", stored.CooldownUntil)
			}
		})
	}
}

func TestHandleChannelTest_AntigravityCustomURLDoesNotExpandCapacityFallback(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, antigravityCapacityBodyForAdminTest)
	}))
	t.Cleanup(upstream.Close)

	srv := newInMemoryServer(t)
	srv.antigravityClient = upstream.Client()
	created := createAntigravityOAuthChannelForAdminTest(t, srv, upstream.URL)
	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model": "gemini-3-flash", "client_protocol": "gemini", "stream": false, "content": "hello",
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}
	srv.HandleChannelTest(c)

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if got, _ := resp.Data["status_code"].(float64); got != http.StatusTooManyRequests {
		t.Fatalf("status_code=%v data=%+v", resp.Data["status_code"], resp.Data)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("custom Antigravity URL calls=%d, want 1", got)
	}
	cooldowns, err := srv.store.GetAllModelCooldowns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	until := cooldowns[created.ID]["gemini-3-flash"]
	remaining := time.Until(until)
	if remaining < util.ServerErrorInitialCooldown-10*time.Second || remaining > util.ServerErrorInitialCooldown+2*time.Second {
		t.Fatalf("capacity cooldown remaining=%v, want about %v", remaining, util.ServerErrorInitialCooldown)
	}
}

func TestHandleChannelTest_AntigravityGlobalOverrideDoesNotExpandCapacityFallback(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, antigravityCapacityBodyForAdminTest)
	}))
	t.Cleanup(upstream.Close)

	srv := newInMemoryServerWithSettings(t, map[string]string{
		config.AntigravityURLSettingKey: upstream.URL,
	})
	srv.antigravityClient = upstream.Client()
	created := createAntigravityOAuthChannelForAdminTest(t, srv, antigravityDailyBaseURL)
	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model": "gemini-3-flash", "client_protocol": "gemini", "stream": false, "content": "hello",
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}
	srv.HandleChannelTest(c)

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if got, _ := resp.Data["status_code"].(float64); got != http.StatusTooManyRequests {
		t.Fatalf("status_code=%v data=%+v", resp.Data["status_code"], resp.Data)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("Antigravity global override calls=%d, want 1", got)
	}
}

func TestHandleChannelTest_XAIOAuthWithoutAPIKeyUsesProviderWire(t *testing.T) {
	t.Parallel()
	var upstreamBody []byte
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("upstream path = %q, want /v1/responses", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer at-xai-admin" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get(xaiauth.CLITokenAuthHeader); got != xaiauth.CLITokenAuthValue {
			t.Errorf("%s = %q", xaiauth.CLITokenAuthHeader, got)
		}
		if r.Header.Get("X-Api-Key") != "" || r.Header.Get("ChatGPT-Account-ID") != "" ||
			r.Header.Get("Session-Id") != "" || r.Header.Get("Session_id") != "" {
			t.Errorf("conflicting authentication headers were not removed: %v", r.Header)
		}
		if got := r.Header.Get("Accept"); got != "application/json, text/event-stream" {
			t.Errorf("Accept = %q", got)
		}
		if got := r.Header.Get(xaiauth.CLIClientModeHeader); got != xaiauth.CLIClientMode {
			t.Errorf("%s = %q", xaiauth.CLIClientModeHeader, got)
		}
		upstreamBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"xai test answer\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_xai_admin\",\"status\":\"completed\"}}\n\n")
	}))

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	created := createXAIOAuthChannelForAdminTest(t, srv, upstream.URL+"/v1")
	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model": "grok-4.5", "client_protocol": "codex", "stream": false, "content": "hello",
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := resp.Data["success"].(bool); !resp.Success || !success {
		t.Fatalf("xAI OAuth channel test failed: %+v", resp)
	}
	if got, _ := resp.Data["response_text"].(string); got != "xai test answer" {
		t.Fatalf("response_text=%q data=%+v", got, resp.Data)
	}
	if got, _ := resp.Data["total_keys"].(float64); got != 0 {
		t.Fatalf("total_keys=%v, want 0", resp.Data["total_keys"])
	}
	if got, _ := resp.Data["tested_key_index"].(float64); got != -1 {
		t.Fatalf("tested_key_index=%v, want -1", resp.Data["tested_key_index"])
	}
	if !gjson.GetBytes(upstreamBody, "stream").Bool() || gjson.GetBytes(upstreamBody, "model").String() != "grok-4.5" ||
		gjson.GetBytes(upstreamBody, "prompt_cache_key").String() == "" {
		t.Fatalf("xAI request was not finalized: %s", upstreamBody)
	}
}

func TestHandleChannelURLTest_XAIOAuthAllowsVersionedBaseURL(t *testing.T) {
	t.Parallel()
	requests := 0
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/v1/responses" {
			t.Errorf("upstream path = %q, want /v1/responses", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_xai_url_test\",\"status\":\"completed\"}}\n\n")
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	created := createXAIOAuthChannelForAdminTest(t, srv, "https://unused.example.com/v1")
	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test-url", map[string]any{
		"model": "grok-4.5", "client_protocol": "codex", "stream": false, "content": "hello",
		"base_url": upstream.URL + "/v1",
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelURLTest(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := resp.Data["success"].(bool); !resp.Success || !success {
		t.Fatalf("xAI OAuth URL test failed: %+v", resp)
	}
	if requests != 1 {
		t.Fatalf("upstream requests=%d, want 1", requests)
	}
}

func TestHandleChannelTest_XAIOAuthUsesCurrentAccessTokenBeforeRefreshing(t *testing.T) {
	t.Parallel()
	callTest := func(t *testing.T, srv *Server, channelID int64) APIResponse[map[string]any] {
		t.Helper()
		id := fmt.Sprintf("%d", channelID)
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+id+"/test", map[string]any{
			"model": "grok-4.5", "client_protocol": "codex", "stream": false, "content": "hello",
		}))
		c.Params = gin.Params{{Key: "id", Value: id}}
		srv.HandleChannelTest(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		return mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	}

	t.Run("expired metadata does not refresh a working access token", func(t *testing.T) {
		var upstreamRequests atomic.Int32
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamRequests.Add(1)
			if got := r.Header.Get("Authorization"); got != "Bearer at-current" {
				t.Errorf("Authorization=%q, want current access token", got)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"current token works\"}\n\n")
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_current\",\"status\":\"completed\"}}\n\n")
		}))

		srv := newInMemoryServer(t)
		srv.client = upstream.Client()
		created := createXAIOAuthChannelForAdminTest(t, srv, upstream.URL+"/v1")
		created = replaceXAIOAuthCredentialForAdminTest(
			t, srv, created, "at-current", "rt-current", time.Now().Add(-24*time.Hour),
		)
		var refreshRequests atomic.Int32
		srv.xaiCredentials.clientFor = func(*model.Config) *http.Client {
			return &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				refreshRequests.Add(1)
				return &http.Response{
					StatusCode: http.StatusInternalServerError, Header: make(http.Header),
					Body: io.NopCloser(strings.NewReader(`{"error":"unexpected_refresh"}`)), Request: req,
				}, nil
			})}
		}

		response := callTest(t, srv, created.ID)
		if success, _ := response.Data["success"].(bool); !response.Success || !success {
			t.Fatalf("channel test failed: %+v", response)
		}
		if upstreamRequests.Load() != 1 || refreshRequests.Load() != 0 {
			t.Fatalf("upstream=%d refresh=%d, want 1/0", upstreamRequests.Load(), refreshRequests.Load())
		}
	})

	t.Run("unauthorized access token refreshes once then retries", func(t *testing.T) {
		var orderMu sync.Mutex
		order := make([]string, 0, 3)
		record := func(stage string) {
			orderMu.Lock()
			order = append(order, stage)
			orderMu.Unlock()
		}
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Header.Get("Authorization") {
			case "Bearer at-rejected":
				record("test-current")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"type":"authentication_error","message":"expired"}}`)
			case "Bearer at-refreshed":
				record("test-refreshed")
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"refreshed token works\"}\n\n")
				_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_refreshed\",\"status\":\"completed\"}}\n\n")
			default:
				t.Errorf("unexpected Authorization=%q", r.Header.Get("Authorization"))
				w.WriteHeader(http.StatusUnauthorized)
			}
		}))

		srv := newInMemoryServer(t)
		srv.client = upstream.Client()
		created := createXAIOAuthChannelForAdminTest(t, srv, upstream.URL+"/v1")
		cached, err := srv.xaiCredentials.credential(context.Background(), created, false)
		if err != nil || cached.AccessToken != "at-xai-admin" {
			t.Fatalf("prime credential cache=%v err=%v", cached, err)
		}
		created = replaceXAIOAuthCredentialForAdminTest(
			t, srv, created, "at-rejected", "rt-current", time.Now().Add(-24*time.Hour),
		)
		var refreshRequests atomic.Int32
		refreshClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			refreshRequests.Add(1)
			record("refresh")
			if req.URL.String() != xaiauth.TokenURL {
				t.Errorf("refresh URL=%s", req.URL)
			}
			if err := req.ParseForm(); err != nil || req.Form.Get("refresh_token") != "rt-current" {
				t.Errorf("refresh form=%v err=%v", req.Form, err)
			}
			return &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
				Body:    io.NopCloser(strings.NewReader(`{"access_token":"at-refreshed","refresh_token":"rt-refreshed","expires_in":3600}`)),
				Request: req,
			}, nil
		})}
		srv.xaiCredentials.clientFor = func(*model.Config) *http.Client { return refreshClient }

		response := callTest(t, srv, created.ID)
		if success, _ := response.Data["success"].(bool); !response.Success || !success {
			t.Fatalf("channel test failed after refresh: %+v", response)
		}
		if refreshRequests.Load() != 1 || !reflect.DeepEqual(order, []string{"test-current", "refresh", "test-refreshed"}) {
			t.Fatalf("refreshes=%d order=%v", refreshRequests.Load(), order)
		}
		persisted, err := srv.store.GetConfig(context.Background(), created.ID)
		if err != nil {
			t.Fatal(err)
		}
		credential, err := xaiauth.ParseCredential([]byte(persisted.OAuthCredential))
		if err != nil || credential.AccessToken != "at-refreshed" || credential.RefreshToken != "rt-refreshed" {
			t.Fatalf("persisted refreshed credential=%v err=%v", credential, err)
		}
	})
}

func TestHandleChannelTest_CodexOAuthUsageLimitCoolsModel(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"plus","resets_in_seconds":7260}}`)
	}))

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	created := createCodexOAuthChannelForAdminTest(t, srv, upstream.URL+"/backend-api/codex/responses")
	updated := created.Clone()
	updated.ModelEntries = append(updated.ModelEntries, model.ModelEntry{Model: "gpt-5.4"})
	created, err := srv.store.UpdateConfig(context.Background(), created.ID, updated)
	if err != nil {
		t.Fatalf("add unaffected Codex model: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model":           "gpt-5.6-sol",
		"client_protocol": "codex",
		"stream":          true,
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if got, _ := resp.Data["cooldown_action"].(string); got != "model_cooldown_applied" {
		t.Fatalf("cooldown_action=%q, want model_cooldown_applied, data=%+v", got, resp.Data)
	}
	cooldowns, err := srv.store.GetAllModelCooldowns(context.Background())
	if err != nil {
		t.Fatalf("get model cooldowns: %v", err)
	}
	until := cooldowns[created.ID]["gpt-5.6-sol"]
	if remaining := time.Until(until); remaining < 7250*time.Second || remaining > 7270*time.Second {
		t.Fatalf("model cooldown remaining=%v, want about 7260s", remaining)
	}
	if _, exists := cooldowns[created.ID]["gpt-5.4"]; exists {
		t.Fatal("unaffected Codex model must not be cooled")
	}
}

func TestHandleChannelTest_CodexOAuthTransformsOpenAIWithoutSSEContentType(t *testing.T) {
	t.Parallel()
	var upstreamBody []byte
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/backend-api/codex/responses" {
			t.Errorf("upstream path = %q", r.URL.Path)
		}
		var err error
		upstreamBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream body: %v", err)
		}
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"status\":\"in_progress\"}}\n")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"translated answer\"}\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	}))

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	created := createCodexOAuthChannelForAdminTest(t, srv, upstream.URL+"/backend-api/codex/responses")
	updated := created.Clone()
	updated.ProtocolTransformMode = model.ProtocolTransformModeLocal
	created, err := srv.store.UpdateConfig(context.Background(), created.ID, updated)
	if err != nil {
		t.Fatalf("enable local protocol transform: %v", err)
	}
	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model":           "gpt-5.6-sol",
		"client_protocol": "openai",
		"stream":          true,
		"content":         "which header carries the API key?",
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := resp.Data["success"].(bool); !resp.Success || !success {
		t.Fatalf("OpenAI -> Codex OAuth channel test failed: %+v", resp)
	}
	if got, _ := resp.Data["response_text"].(string); got != "translated answer" {
		t.Fatalf("response_text=%q, want translated answer; data=%+v", got, resp.Data)
	}
	if len(upstreamBody) == 0 || strings.Contains(string(upstreamBody), `"messages"`) || !strings.Contains(string(upstreamBody), `"input"`) {
		t.Fatalf("request was not converted to Codex Responses: %s", upstreamBody)
	}
	if got := gjson.GetBytes(upstreamBody, "reasoning.effort").String(); got != "medium" {
		t.Fatalf("default Codex reasoning.effort=%q, want medium; body=%s", got, upstreamBody)
	}
}

func TestHandleChannelTest_CodexOAuthForcesStreamingUpstreamForNonStreamTest(t *testing.T) {
	t.Parallel()
	var upstreamBody []byte
	var upstreamAccept string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		upstreamBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream body: %v", err)
		}
		upstreamAccept = r.Header.Get("Accept")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"forced stream answer\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_forced\",\"status\":\"completed\"}}\n\n")
	}))

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	created := createCodexOAuthChannelForAdminTest(t, srv, upstream.URL+"/backend-api/codex/responses")
	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model":           "gpt-5.6-sol",
		"client_protocol": "codex",
		"stream":          false,
		"content":         "hello",
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := resp.Data["success"].(bool); !resp.Success || !success {
		t.Fatalf("Codex OAuth non-stream channel test failed: %+v", resp)
	}
	if !gjson.GetBytes(upstreamBody, "stream").Bool() {
		t.Fatalf("upstream stream must be true: %s", upstreamBody)
	}
	if upstreamAccept != "text/event-stream" {
		t.Fatalf("upstream Accept=%q, want text/event-stream", upstreamAccept)
	}
	if got, _ := resp.Data["response_text"].(string); got != "forced stream answer" {
		t.Fatalf("response_text=%q, want forced stream answer; data=%+v", got, resp.Data)
	}
}

// TestHandleChannelTest_UnsupportedModel 渠道存在、有 Key，但模型不支持
func TestHandleChannelTest_UnsupportedModel(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)
	ctx := context.Background()

	cfg := &model.Config{
		Name:         "limited-model-channel",
		URLs:         model.ChannelURLs{{URL: "http://test.example.com"}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "claude-3-5-sonnet"}},
		Enabled:      true,
	}
	created, err := srv.store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	// 添加 API key
	err = srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "test-key-001"},
	})
	if err != nil {
		t.Fatalf("添加 API key 失败: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	reqBody := map[string]any{
		"model":           "gpt-4-not-supported",
		"client_protocol": "anthropic",
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", reqBody))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	dataSuccess, _ := resp.Data["success"].(bool)
	if dataSuccess {
		t.Fatal("data.success 应为 false（模型不支持）")
	}
}

func TestHandleChannelTest_AllowsDisabledConfiguredModel(t *testing.T) {
	t.Parallel()
	var gotPath string
	var gotModel string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode upstream body: %v", err)
		} else {
			gotModel, _ = body["model"].(string)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-disabled-test","object":"chat.completion","model":"disabled-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	srv.modelFuzzyMatch = true
	ctx := context.Background()
	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name: "disabled-model-test-channel", URLs: model.ChannelURLs{{URL: upstream.URL}}, Priority: 1,
		ModelEntries: []model.ModelEntry{
			{Model: "disabled-model", Disabled: true},
			{Model: "disabled-model-backup"},
		}, Enabled: true,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-disabled-test",
	}}); err != nil {
		t.Fatalf("添加 API key 失败: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model": "disabled-model", "client_protocol": "openai",
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}
	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}
	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if !resp.Success {
		t.Fatalf("外层 APIResponse.Success 应为 true, error=%q data=%+v", resp.Error, resp.Data)
	}
	if success, _ := resp.Data["success"].(bool); !success {
		t.Fatalf("禁用模型测试应继续执行并成功, data=%+v", resp.Data)
	}
	if gotPath != "/v1/chat/completions" || gotModel != "disabled-model" {
		t.Fatalf("上游请求 path=%q model=%q, want /v1/chat/completions disabled-model", gotPath, gotModel)
	}
	persisted, err := srv.store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatalf("读取测试渠道失败: %v", err)
	}
	foundDisabled := false
	for _, entry := range persisted.ModelEntries {
		if entry.Model == "disabled-model" {
			foundDisabled = entry.Disabled
			break
		}
	}
	if !foundDisabled {
		t.Fatalf("测试不应持久化启用禁用模型: %+v", persisted.ModelEntries)
	}
}

/**
 * @brief 验证客户端协议缺失或未知时渠道检测返回 400 且不请求上游
 * @param t 测试上下文
 */
func TestHandleChannelTest_RejectsInvalidClientProtocol(t *testing.T) {
	t.Parallel()
	for name, payload := range map[string]map[string]any{
		"missing": {"model": "gpt-4.1"},
		"unknown": {"model": "gpt-4.1", "client_protocol": "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var upstreamCalls atomic.Int32
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				upstreamCalls.Add(1)
				_, _ = w.Write([]byte(`{"id":"chatcmpl-test","choices":[{"message":{"content":"ok"}}]}`))
			}))

			srv := newInMemoryServer(t)
			srv.client = upstream.Client()
			ctx := context.Background()

			created, err := srv.store.CreateConfig(ctx, &model.Config{
				Name:         "invalid-client-protocol",
				URLs:         model.ChannelURLs{{URL: upstream.URL}},
				Priority:     1,
				ModelEntries: []model.ModelEntry{{Model: "gpt-4.1"}},
				Enabled:      true,
			})
			if err != nil {
				t.Fatalf("CreateConfig failed: %v", err)
			}
			if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"}}); err != nil {
				t.Fatalf("CreateAPIKeysBatch failed: %v", err)
			}

			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/test", created.ID), payload))
			c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}

			srv.HandleChannelTest(c)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusBadRequest, w.Body.String())
			}
			if got := upstreamCalls.Load(); got != 0 {
				t.Fatalf("invalid client protocol must not reach upstream, calls=%d", got)
			}
		})
	}
}

func TestHandleChannelTest_UsesSelectedOpenAIProtocol(t *testing.T) {
	t.Parallel()
	var gotPath string
	var gotBody string

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("ReadAll failed: %v", err)
		}
		gotPath = r.URL.Path
		gotBody = string(body)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"id": "chatcmpl_test",
			"object": "chat.completion",
			"choices": [{"message": {"role": "assistant", "content": "native openai ok"}}],
			"model": "claude-3-5-sonnet",
			"usage": {"prompt_tokens": 10, "completion_tokens": 5}
		}`))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:                  "anthropic-with-runtime-openai-transform",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		ModelEntries:          []model.ModelEntry{{Model: "claude-3-5-sonnet"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/test", created.ID), map[string]any{
		"model":           "claude-3-5-sonnet",
		"client_protocol": "openai",
		"content":         "hello",
	}))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	dataSuccess, _ := resp.Data["success"].(bool)
	if !dataSuccess {
		t.Fatalf("expected data.success=true, data=%+v", resp.Data)
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("path=%q, want %q", gotPath, "/v1/chat/completions")
	}
	if !strings.Contains(gotBody, `"messages"`) {
		t.Fatalf("expected openai request body, body=%s", gotBody)
	}

	apiResp, ok := resp.Data["api_response"].(map[string]any)
	if !ok {
		t.Fatalf("expected translated api_response map, data=%+v", resp.Data)
	}
	if _, ok := apiResp["choices"]; !ok {
		t.Fatalf("expected openai-compatible api_response, got=%+v", apiResp)
	}
}

func TestHandleChannelTest_UsesSelectedCodexProtocolWithBasePathPrefix(t *testing.T) {
	t.Parallel()
	var gotPath string
	var gotBody string
	var gotHeaders http.Header

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("ReadAll failed: %v", err)
		}
		gotPath = r.URL.Path
		gotBody = string(body)
		gotHeaders = r.Header.Clone()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"id": "resp_test",
			"object": "response",
			"status": "completed",
			"output": [{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "native codex ok"}]}],
			"model": "claude-3-5-sonnet",
			"usage": {"input_tokens": 10, "output_tokens": 5}
		}`))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:                  "anthropic-with-prefixed-base-path",
		URLs:                  model.ChannelURLs{{URL: upstream.URL + "/anthropic"}},
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		ModelEntries:          []model.ModelEntry{{Model: "claude-3-5-sonnet"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/test", created.ID), map[string]any{
		"model":           "claude-3-5-sonnet",
		"client_protocol": "codex",
		"content":         "hello",
		"headers": map[string]string{
			"X-Client-Request-Id": "admin-test-request",
			"X-Codex-Turn-State":  "turn-state",
			"X-Arbitrary-Client":  "must-not-leak",
		},
	}))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	dataSuccess, _ := resp.Data["success"].(bool)
	if !dataSuccess {
		t.Fatalf("expected data.success=true, data=%+v", resp.Data)
	}
	if gotPath != "/anthropic/v1/responses" {
		t.Fatalf("path=%q, want %q", gotPath, "/anthropic/v1/responses")
	}
	if got := gotHeaders.Get("Authorization"); got != "Bearer sk-test-key" {
		t.Fatalf("Authorization=%q, want bearer channel key", got)
	}
	if gotHeaders.Get("X-Api-Key") != "" || gotHeaders.Get("X-Arbitrary-Client") != "" {
		t.Fatalf("unapproved Codex HTTP headers leaked upstream: %v", gotHeaders)
	}
	if gotHeaders.Get("User-Agent") != codexUserAgent ||
		gotHeaders.Get("Originator") != codexOriginator ||
		gotHeaders.Get("Version") != codexVersion {
		t.Fatalf("Codex identity headers=%v", gotHeaders)
	}
	if got := gotHeaders.Get("X-Codex-Turn-State"); got != "turn-state" {
		t.Fatalf("X-Codex-Turn-State=%q, want allowed downstream value", got)
	}
	if got := gotHeaders.Get("X-Client-Request-Id"); got != "admin-test-request" {
		t.Fatalf("X-Client-Request-Id=%q, want allowed downstream value", got)
	}
	if gotHeaders.Get("Content-Type") != "application/json" || gotHeaders.Get("Accept") != "application/json" || gotHeaders.Get("Connection") != "" {
		t.Fatalf("Codex HTTP transport headers=%v", gotHeaders)
	}
	if !strings.Contains(gotBody, `"input"`) {
		t.Fatalf("expected codex request body, body=%s", gotBody)
	}

	apiResp, ok := resp.Data["api_response"].(map[string]any)
	if !ok {
		t.Fatalf("expected translated api_response map, data=%+v", resp.Data)
	}
	if _, ok := apiResp["object"]; !ok {
		t.Fatalf("expected codex-compatible api_response, got=%+v", apiResp)
	}
}

func TestHandleChannelTest_UsesSelectedProtocolEndpoint(t *testing.T) {
	t.Parallel()
	var gotPaths []string
	var gotBodies [][]byte

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("ReadAll failed: %v", err)
		}
		gotPaths = append(gotPaths, r.URL.Path)
		gotBodies = append(gotBodies, body)

		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v1/responses" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"endpoint not found"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"resp_test","object":"response","status":"completed","model":"claude-3-5-sonnet","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],"usage":{"input_tokens":10,"output_tokens":5}}`))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:                  "codex-upstream",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeAuto,
		ModelEntries:          []model.ModelEntry{{Model: "claude-3-5-sonnet"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/test", created.ID), map[string]any{
		"model":           "claude-3-5-sonnet",
		"client_protocol": "anthropic",
		"content":         "hello",
		"stream":          true,
	}))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	dataSuccess, _ := resp.Data["success"].(bool)
	if !dataSuccess {
		t.Fatalf("expected data.success=true, data=%+v", resp.Data)
	}
	if !reflect.DeepEqual(gotPaths, []string{"/v1/messages", "/v1/chat/completions", "/v1/responses"}) {
		t.Fatalf("paths=%v, want Anthropic, OpenAI, then Codex", gotPaths)
	}
	var nativeRequest map[string]any
	if err := json.Unmarshal(gotBodies[0], &nativeRequest); err != nil {
		t.Fatalf("decode native request: %v", err)
	}
	if _, ok := nativeRequest["messages"].([]any); !ok {
		t.Fatalf("expected anthropic messages array, body=%s", gotBodies[0])
	}
	if stream, _ := nativeRequest["stream"].(bool); !stream {
		t.Fatalf("expected stream=true, body=%s", gotBodies[0])
	}
	if _, ok := nativeRequest["max_tokens"]; !ok {
		t.Fatalf("expected anthropic max_tokens, body=%s", gotBodies[0])
	}
	var openAIRequest map[string]any
	if err := json.Unmarshal(gotBodies[1], &openAIRequest); err != nil {
		t.Fatalf("decode OpenAI request: %v", err)
	}
	if _, ok := openAIRequest["messages"].([]any); !ok {
		t.Fatalf("expected OpenAI messages array, body=%s", gotBodies[1])
	}
	var codexRequest map[string]any
	if err := json.Unmarshal(gotBodies[2], &codexRequest); err != nil {
		t.Fatalf("decode Codex request: %v", err)
	}
	if _, ok := codexRequest["input"].([]any); !ok {
		t.Fatalf("expected Codex input array, body=%s", gotBodies[2])
	}

	apiResp, ok := resp.Data["api_response"].(map[string]any)
	if !ok {
		t.Fatalf("expected translated api_response map, data=%+v", resp.Data)
	}
	if apiResp["type"] != "message" {
		t.Fatalf("expected anthropic api_response, got=%+v", apiResp)
	}
}

func TestHandleChannelTest_AutoModePrioritizesAutomaticURLBeforeDeclaredConversion(t *testing.T) {
	t.Parallel()
	var automaticHits atomic.Int64
	automatic := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		automaticHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v1/responses" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"endpoint not found"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"resp_auto","object":"response","status":"completed","model":"shared-model","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"direct"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
	}))
	defer automatic.Close()

	var declaredHits atomic.Int64
	declared := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		declaredHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"converted"}],"model":"shared-model","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer declared.Close()

	srv := newInMemoryServer(t)
	srv.client = automatic.Client()
	ctx := context.Background()
	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name: "channel-test-auto-original-first",
		URLs: model.ChannelURLs{
			{URL: declared.URL, Protocols: []string{"anthropic"}},
			{URL: automatic.URL},
		},
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeAuto,
		ModelEntries:          []model.ModelEntry{{Model: "shared-model"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key",
	}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/test", created.ID), map[string]any{
		"model":           "shared-model",
		"client_protocol": "codex",
		"content":         "hello",
	}))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}
	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := resp.Data["success"].(bool); !success {
		t.Fatalf("expected data.success=true, data=%+v", resp.Data)
	}
	if got := automaticHits.Load(); got != 1 {
		t.Fatalf("automatic URL hits=%d, want one native Codex request", got)
	}
	if got := declaredHits.Load(); got != 0 {
		t.Fatalf("declared conversion URL hits=%d, want 0 when automatic URL accepts Codex", got)
	}
}

func TestHandleChannelTest_AutoFallsBackOnNonModelDeployment404(t *testing.T) {
	t.Parallel()
	var gotPaths []string
	var gotBodies [][]byte

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("ReadAll failed: %v", err)
		}
		gotPaths = append(gotPaths, r.URL.Path)
		gotBodies = append(gotBodies, body)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("404: Not Found (DEPLOYMENT_NOT_FOUND)\n\nThe requested deployment does not exist."))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()
	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:                  "openai-auto",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeAuto,
		ModelEntries:          []model.ModelEntry{{Model: "claude-4.5-haiku"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/test", created.ID), map[string]any{
		"model":           "claude-4.5-haiku",
		"client_protocol": "codex",
		"content":         "hello",
		"stream":          true,
	}))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	if !reflect.DeepEqual(gotPaths, []string{
		"/v1/responses",
		"/v1/chat/completions",
		"/v1/messages",
		"/v1beta/models/claude-4.5-haiku:streamGenerateContent",
	}) {
		t.Fatalf("paths=%v, want native Codex then OpenAI, Anthropic, Gemini", gotPaths)
	}
	if len(gotBodies) != 4 {
		t.Fatalf("request count=%d, want 4", len(gotBodies))
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if got, _ := resp.Data["upstream_protocol"].(string); got != "gemini" {
		t.Fatalf("upstream_protocol=%q, want gemini, data=%+v", got, resp.Data)
	}
	if got, _ := resp.Data["cooldown_action"].(string); got != "channel_cooldown_applied" {
		t.Fatalf("cooldown_action=%q, want channel_cooldown_applied, data=%+v", got, resp.Data)
	}
}

func TestHandleChannelTest_AutoFallsBackOnCloudflareBlockPage(t *testing.T) {
	t.Parallel()
	var gotPaths []string
	var gotBodies [][]byte

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("ReadAll failed: %v", err)
		}
		gotPaths = append(gotPaths, r.URL.Path)
		gotBodies = append(gotBodies, body)

		switch {
		case strings.Contains(r.URL.Path, ":streamGenerateContent"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"endpoint not found"}}`)
			return
		case r.URL.Path == "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"endpoint not found"}}`)
			return
		case r.URL.Path == "/v1/messages":
			w.Header().Set("Content-Type", "text/html; charset=UTF-8")
			w.Header().Set("Server", "cloudflare")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<!DOCTYPE html><html><head><title>Attention Required! | Cloudflare</title></head><body><h1>Sorry, you have been blocked</h1><p>Cloudflare Ray ID: test</p></body></html>`)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_test","object":"response","status":"completed","model":"test-model","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()
	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:                  "openai-auto-cloudflare-block",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeAuto,
		ModelEntries:          []model.ModelEntry{{Model: "test-model"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/test", created.ID), map[string]any{
		"model":           "test-model",
		"client_protocol": "gemini",
		"content":         "hello",
		"stream":          true,
	}))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	if !reflect.DeepEqual(gotPaths, []string{
		"/v1beta/models/test-model:streamGenerateContent",
		"/v1/chat/completions",
		"/v1/messages",
		"/v1/responses",
	}) {
		t.Fatalf("paths=%v, want native Gemini then OpenAI, Anthropic, Codex", gotPaths)
	}
	if !gjson.GetBytes(gotBodies[0], "contents").IsArray() {
		t.Fatalf("native Gemini request must use contents: %s", gotBodies[0])
	}
	if !gjson.GetBytes(gotBodies[1], "messages").IsArray() {
		t.Fatalf("OpenAI request must use messages: %s", gotBodies[1])
	}
	if !gjson.GetBytes(gotBodies[2], "messages").IsArray() {
		t.Fatalf("Anthropic request must use messages: %s", gotBodies[2])
	}
	if got := gjson.GetBytes(gotBodies[2], "messages.0.role").String(); got != "user" {
		t.Fatalf("Anthropic request role=%q, want user: %s", got, gotBodies[2])
	}
	if !gjson.GetBytes(gotBodies[3], "input").IsArray() {
		t.Fatalf("Codex request must use input: %s", gotBodies[3])
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := resp.Data["success"].(bool); !success {
		t.Fatalf("expected data.success=true, data=%+v", resp.Data)
	}
	if got, _ := resp.Data["upstream_protocol"].(string); got != "codex" {
		t.Fatalf("upstream_protocol=%q, want codex, data=%+v", got, resp.Data)
	}
}

func TestHandleChannelTest_AutoFallsBackOnUnsupportedAnthropicBeta(t *testing.T) {
	t.Parallel()
	var gotPaths []string

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/messages" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"尚未验证或不支持的 anthropic-beta：claude-code-20250219"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"chatcmpl_1","object":"chat.completion","model":"deepseek-v4-flash","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()
	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:                  "auto-unsupported-anthropic-beta",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeAuto,
		ModelEntries:          []model.ModelEntry{{Model: "deepseek-v4-flash"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/test", created.ID), map[string]any{
		"model":           "deepseek-v4-flash",
		"client_protocol": "anthropic",
		"content":         "hello",
	}))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	if !reflect.DeepEqual(gotPaths, []string{"/v1/messages", "/v1/chat/completions"}) {
		t.Fatalf("paths=%v, want native Anthropic then OpenAI", gotPaths)
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := resp.Data["success"].(bool); !success {
		t.Fatalf("expected data.success=true, data=%+v", resp.Data)
	}
	if got, _ := resp.Data["upstream_protocol"].(string); got != "openai" {
		t.Fatalf("upstream_protocol=%q, want openai, data=%+v", got, resp.Data)
	}
	if _, exists := resp.Data["cooldown_action"]; exists {
		t.Fatalf("capability fallback must not apply cooldown, data=%+v", resp.Data)
	}
}

func TestHandleChannelTest_AutoFallsBackOnResponsesModelNotSupported(t *testing.T) {
	t.Parallel()
	var gotPaths []string

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/responses" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"当前模型不支持 Responses API：deepseek-v4-flash","type":"invalid_request_error","param":null,"code":"RESPONSES_MODEL_NOT_SUPPORTED"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"chatcmpl_1","object":"chat.completion","model":"deepseek-v4-flash","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()
	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:                  "auto-responses-model-not-supported",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeAuto,
		ModelEntries:          []model.ModelEntry{{Model: "deepseek-v4-flash"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/test", created.ID), map[string]any{
		"model":           "deepseek-v4-flash",
		"client_protocol": "codex",
		"content":         "hello",
		"stream":          true,
	}))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	if !reflect.DeepEqual(gotPaths, []string{"/v1/responses", "/v1/chat/completions"}) {
		t.Fatalf("paths=%v, want client Codex then OpenAI", gotPaths)
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := resp.Data["success"].(bool); !success {
		t.Fatalf("expected data.success=true, data=%+v", resp.Data)
	}
	if got, _ := resp.Data["upstream_protocol"].(string); got != "openai" {
		t.Fatalf("upstream_protocol=%q, want openai, data=%+v", got, resp.Data)
	}
	if _, exists := resp.Data["cooldown_action"]; exists {
		t.Fatalf("capability fallback must not apply cooldown, data=%+v", resp.Data)
	}
}

func TestHandleChannelTest_AutoTriesClientThenFallbackProtocols(t *testing.T) {
	t.Parallel()
	var gotPaths []string
	var gotBodies [][]byte

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("ReadAll failed: %v", err)
		}
		gotPaths = append(gotPaths, r.URL.Path)
		gotBodies = append(gotBodies, body)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v1/responses" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"endpoint not found"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"resp_test","object":"response","status":"completed","model":"test-model","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()
	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:                  "auto-native-then-fallback",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeAuto,
		ModelEntries:          []model.ModelEntry{{Model: "test-model"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/test", created.ID), map[string]any{
		"model":           "test-model",
		"client_protocol": "gemini",
		"content":         "hello",
	}))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	if !reflect.DeepEqual(gotPaths, []string{
		"/v1beta/models/test-model:generateContent",
		"/v1/chat/completions",
		"/v1/messages",
		"/v1/responses",
	}) {
		t.Fatalf("paths=%v, want client Gemini then OpenAI, Anthropic, Codex", gotPaths)
	}
	if !gjson.GetBytes(gotBodies[0], "contents").IsArray() {
		t.Fatalf("native Gemini request must contain contents: %s", gotBodies[0])
	}
	if !gjson.GetBytes(gotBodies[1], "messages").IsArray() {
		t.Fatalf("OpenAI request must contain messages: %s", gotBodies[1])
	}
	if !gjson.GetBytes(gotBodies[2], "messages").IsArray() {
		t.Fatalf("Anthropic request must contain messages: %s", gotBodies[2])
	}
	if !gjson.GetBytes(gotBodies[3], "input").IsArray() {
		t.Fatalf("Codex request must contain input: %s", gotBodies[3])
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := resp.Data["success"].(bool); !success {
		t.Fatalf("expected data.success=true, data=%+v", resp.Data)
	}
	if got, _ := resp.Data["upstream_protocol"].(string); got != "codex" {
		t.Fatalf("upstream_protocol=%q, want codex, data=%+v", got, resp.Data)
	}
}

func TestHandleChannelTest_AutoFallsBackOnConvertRequestNotImplemented(t *testing.T) {
	t.Parallel()
	var gotPaths []string
	var gotBodies [][]byte

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("ReadAll failed: %v", err)
		}
		gotPaths = append(gotPaths, r.URL.Path)
		gotBodies = append(gotBodies, body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"endpoint not found"}}`)
			return
		case "/v1/messages":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"not implemented (request id: req_test)","type":"new_api_error","param":"","code":"convert_request_failed"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"resp_test","object":"response","status":"completed","model":"claude-4.5-haiku","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()
	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:                  "openai-auto-convert-not-implemented",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeAuto,
		ModelEntries:          []model.ModelEntry{{Model: "claude-4.5-haiku"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/test", created.ID), map[string]any{
		"model":           "claude-4.5-haiku",
		"client_protocol": "openai",
		"content":         "hello",
		"stream":          true,
	}))
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := resp.Data["success"].(bool); !success {
		t.Fatalf("expected data.success=true, data=%+v", resp.Data)
	}
	if !reflect.DeepEqual(gotPaths, []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"}) {
		t.Fatalf("paths=%v, want client OpenAI then Anthropic and Codex", gotPaths)
	}
	if len(gotBodies) != 3 {
		t.Fatalf("request count=%d, want 3", len(gotBodies))
	}
	if !gjson.GetBytes(gotBodies[0], "messages").IsArray() {
		t.Fatalf("client OpenAI request must use messages: %s", gotBodies[0])
	}
	if !gjson.GetBytes(gotBodies[1], "messages").IsArray() {
		t.Fatalf("Anthropic request must use messages: %s", gotBodies[1])
	}
	if !gjson.GetBytes(gotBodies[2], "input").IsArray() {
		t.Fatalf("Codex fallback request must use input: %s", gotBodies[2])
	}
	if got, _ := resp.Data["upstream_protocol"].(string); got != "codex" {
		t.Fatalf("upstream_protocol=%q, want codex, data=%+v", got, resp.Data)
	}
}

func TestChannelTest_StrictProtocolTransformModes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		mode        string
		wantPath    string
		wantSuccess bool
	}{
		{name: "upstream", mode: model.ProtocolTransformModeUpstream, wantPath: "/v1/messages"},
		{name: "local", mode: model.ProtocolTransformModeLocal, wantPath: "/v1/responses", wantSuccess: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var paths []string
			var bodies [][]byte
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatalf("ReadAll: %v", err)
				}
				paths = append(paths, r.URL.Path)
				bodies = append(bodies, body)
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/v1/messages" {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":{"message":"endpoint not found"}}`))
					return
				}
				_, _ = w.Write([]byte(`{"id":"resp_test","object":"response","status":"completed","model":"test-model","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`))
			}))
			defer upstream.Close()

			srv := newInMemoryServer(t)
			srv.client = upstream.Client()
			urlEntry := model.ChannelURL{URL: upstream.URL}
			if tt.mode == model.ProtocolTransformModeLocal {
				urlEntry.Protocols = []string{util.ProtocolCodex}
			}
			result := srv.testChannelAPI(context.Background(), &model.Config{
				ID: 1, Name: "strict", URLs: model.ChannelURLs{urlEntry}, ProtocolTransformMode: tt.mode,
				ModelEntries: []model.ModelEntry{{Model: "test-model"}},
			}, "sk-test", &testutil.TestChannelRequest{
				Model: "test-model", ClientProtocol: "anthropic", Content: "hello",
			})

			if success, _ := result["success"].(bool); success != tt.wantSuccess {
				t.Fatalf("success=%v, want %v, result=%+v", success, tt.wantSuccess, result)
			}
			if !reflect.DeepEqual(paths, []string{tt.wantPath}) {
				t.Fatalf("paths=%v, want [%s]", paths, tt.wantPath)
			}
			var requestBody map[string]any
			if err := json.Unmarshal(bodies[0], &requestBody); err != nil {
				t.Fatalf("decode request body: %v", err)
			}
			if tt.mode == model.ProtocolTransformModeLocal {
				if _, ok := requestBody["input"].([]any); !ok {
					t.Fatalf("local request must use Codex input: %+v", requestBody)
				}
			} else if _, ok := requestBody["messages"].([]any); !ok {
				t.Fatalf("upstream request must use Anthropic messages: %+v", requestBody)
			}
		})
	}
}

func TestChannelTest_LocalModeUsesDeclaredProtocolForAutomaticBackupURL(t *testing.T) {
	t.Parallel()
	var declaredPaths []string
	declared := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		declaredPaths = append(declaredPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"message":"endpoint not found"}}`)
	}))
	defer declared.Close()

	var backupPaths []string
	backup := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupPaths = append(backupPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v1/responses" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"endpoint not found"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"resp_test","object":"response","status":"completed","model":"test-model","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer backup.Close()

	srv := newInMemoryServer(t)
	result := srv.testChannelAPI(context.Background(), &model.Config{
		ID:   1,
		Name: "local-declared-protocol-backup",
		URLs: model.ChannelURLs{
			{URL: backup.URL},
			{URL: declared.URL, Protocols: []string{util.ProtocolCodex}},
		},
		ProtocolTransformMode: model.ProtocolTransformModeLocal,
		ModelEntries:          []model.ModelEntry{{Model: "test-model"}},
	}, "sk-test", &testutil.TestChannelRequest{
		Model: "test-model", ClientProtocol: util.ProtocolOpenAI, Content: "hello",
	})

	if success, _ := result["success"].(bool); !success {
		t.Fatalf("expected backup success, result=%+v", result)
	}
	if !reflect.DeepEqual(declaredPaths, []string{"/v1/responses"}) {
		t.Fatalf("declared paths=%v, want codex first", declaredPaths)
	}
	if !reflect.DeepEqual(backupPaths, []string{"/v1/responses"}) {
		t.Fatalf("backup paths=%v, want declared codex protocol", backupPaths)
	}
	if got, _ := result["upstream_protocol"].(string); got != util.ProtocolCodex {
		t.Fatalf("upstream_protocol=%q, want codex; result=%+v", got, result)
	}
}

// TestHandleChannelTest_SuccessfulAPI 使用 mock server 模拟成功的 API 调用
func TestHandleChannelTest_SuccessfulAPI(t *testing.T) {
	t.Parallel()
	// 创建 mock 上游服务器，返回成功的 Anthropic 响应
	mockResp := `{
		"id": "msg_test",
		"type": "message",
		"role": "assistant",
		"content": [{"type": "text", "text": "Hello"}],
		"model": "claude-3-5-sonnet",
		"usage": {"input_tokens": 10, "output_tokens": 5}
	}`
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(mockResp))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	// 替换 HTTP client 以使用 mock server
	srv.client = upstream.Client()

	ctx := context.Background()

	cfg := &model.Config{
		Name:         "test-success-channel",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "claude-3-5-sonnet"}},
		Enabled:      true,
	}
	created, err := srv.store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	err = srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"},
	})
	if err != nil {
		t.Fatalf("添加 API key 失败: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	reqBody := map[string]any{
		"model":           "claude-3-5-sonnet",
		"client_protocol": "anthropic",
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", reqBody))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if !resp.Success {
		t.Fatalf("外层 APIResponse.Success 应为 true, error=%q", resp.Error)
	}

	dataSuccess, _ := resp.Data["success"].(bool)
	if !dataSuccess {
		t.Fatalf("data.success 应为 true（API 调用成功）, data=%+v", resp.Data)
	}

	stats := srv.urlSelector.GetURLStats(created.ID, created.GetURLs())
	if len(stats) != 1 || stats[0].Requests != 1 || stats[0].Failures != 0 {
		t.Fatalf("模型测试成功应计入 URL 调用统计: %+v", stats)
	}
}

func TestHandleChannelTest_OpenAIRequestIncludesSessionID(t *testing.T) {
	t.Parallel()
	var gotSessionID string
	var gotBody []byte

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSessionID = r.Header.Get("Session_id")
		if got := r.Header.Get("Session-Id"); got != "" {
			t.Fatalf("Session-Id header should be omitted, got %q", got)
		}
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"id": "chatcmpl_test",
			"object": "chat.completion",
			"model": "gpt-test",
			"choices": [{"index": 0, "message": {"role": "assistant", "content": "ok"}, "finish_reason": "stop"}],
			"usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}
		}`))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:                  "openai-test-session-id",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-test"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"}}); err != nil {
		t.Fatalf("添加 API key 失败: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model":           "gpt-test",
		"client_protocol": "openai",
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}
	if !uuidPattern.MatchString(gotSessionID) {
		t.Fatalf("Session_id header missing or invalid: %q", gotSessionID)
	}
	var upstreamBody map[string]any
	if err := json.Unmarshal(gotBody, &upstreamBody); err != nil {
		t.Fatalf("unmarshal upstream body failed: %v; body=%s", err, gotBody)
	}
	if got, _ := upstreamBody["user"].(string); got != gotSessionID {
		t.Fatalf("body user = %q, want session id %q; body=%s", got, gotSessionID, gotBody)
	}
	if got, _ := upstreamBody["prompt_cache_key"].(string); got != gotSessionID {
		t.Fatalf("body prompt_cache_key = %q, want session id %q; body=%s", got, gotSessionID, gotBody)
	}
	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	dataSuccess, _ := resp.Data["success"].(bool)
	if !dataSuccess {
		t.Fatalf("data.success 应为 true, data=%+v", resp.Data)
	}
}

// TestHandleChannelTest_FailedAPI 使用 mock server 模拟失败的 API 调用
func TestHandleChannelTest_FailedAPI(t *testing.T) {
	t.Parallel()
	// 创建 mock 上游服务器，返回 401 错误
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"type":"authentication_error","message":"invalid api key"}}`))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()

	ctx := context.Background()

	cfg := &model.Config{
		Name:         "test-fail-channel",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "claude-3-5-sonnet"}},
		Enabled:      true,
	}
	created, err := srv.store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	err = srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-invalid-key"},
	})
	if err != nil {
		t.Fatalf("添加 API key 失败: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	reqBody := map[string]any{
		"model":           "claude-3-5-sonnet",
		"client_protocol": "anthropic",
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", reqBody))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	dataSuccess, _ := resp.Data["success"].(bool)
	if dataSuccess {
		t.Fatal("data.success 应为 false（API 调用失败 401）")
	}

	// 验证冷却决策被记录
	if action, ok := resp.Data["cooldown_action"].(string); ok {
		if action == "" {
			t.Fatal("失败时应有冷却决策记录")
		}
		t.Logf("冷却决策: %s", action)
	}

	stats := srv.urlSelector.GetURLStats(created.ID, created.GetURLs())
	if len(stats) != 1 || stats[0].Requests != 0 || stats[0].Failures != 1 {
		t.Fatalf("模型测试失败应计入 URL 调用统计: %+v", stats)
	}
}

/**
 * @brief 显式索引可测试已冷却或禁用的 Key，成功后不会解除禁用。
 * @param t 测试上下文。
 */
func TestHandleChannelTest_HonorsRequestedKeyIndexEvenIfCooledOrDisabled(t *testing.T) {
	t.Parallel()
	mockResp := `{
		"id": "msg_test",
		"type": "message",
		"role": "assistant",
		"content": [{"type": "text", "text": "Hello"}],
		"model": "claude-3-5-sonnet",
		"usage": {"input_tokens": 10, "output_tokens": 5}
	}`
	var gotAuth string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(mockResp))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:         "test-honor-cooled-key-channel",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "claude-3-5-sonnet"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-cooled"},
		{ChannelID: created.ID, KeyIndex: 1, APIKey: "sk-fresh"},
	}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}
	if err := srv.store.SetKeyCooldown(ctx, created.ID, 0, time.Now().Add(10*time.Minute)); err != nil {
		t.Fatalf("SetKeyCooldown failed: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	request := map[string]any{
		"model":           "claude-3-5-sonnet",
		"client_protocol": "anthropic",
		"key_index":       0,
	}
	testRequestedKey := func(t *testing.T) {
		t.Helper()
		gotAuth = ""
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", request))
		c.Params = gin.Params{{Key: "id", Value: channelID}}
		srv.HandleChannelTest(c)

		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}
		resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
		if resp.Data["success"] != true {
			t.Fatalf("data.success=false, data=%+v", resp.Data)
		}
		if gotAuth != "Bearer sk-cooled" {
			t.Fatalf("Authorization=%q, want Bearer sk-cooled", gotAuth)
		}
		if resp.Data["tested_key_index"] != float64(0) {
			t.Fatalf("tested_key_index=%v, want 0", resp.Data["tested_key_index"])
		}
	}
	t.Run("cooled", testRequestedKey)
	if err := srv.store.SetAPIKeyDisabled(ctx, created.ID, 0, true); err != nil {
		t.Fatalf("SetAPIKeyDisabled failed: %v", err)
	}
	t.Run("disabled", testRequestedKey)
	request["api_key"] = "sk-cooled"
	t.Run("disabled_with_request_key", testRequestedKey)

	keys, err := srv.store.GetAPIKeys(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetAPIKeys failed: %v", err)
	}
	if len(keys) != 2 || keys[0].KeyIndex != 0 || !keys[0].Disabled {
		t.Fatal("manual test changed the persisted disabled Key")
	}
}

/**
 * @brief 自动选 Key 时跳过禁用项和不匹配测试模型的 Key。
 * @param t 测试上下文。
 */
func TestHandleChannelTest_OmittedKeyIndexSelectsModelCompatibleKey(t *testing.T) {
	t.Parallel()
	mockResp := `{
		"id":"msg_test","type":"message","role":"assistant",
		"content":[{"type":"text","text":"Hello"}],
		"model":"claude-haiku-4-5-20251001",
		"usage":{"input_tokens":10,"output_tokens":5}
	}`
	var gotAuth string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(mockResp))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()
	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name: "test-auto-model-key", URLs: model.ChannelURLs{{URL: upstream.URL}}, Priority: 1, Enabled: true,
		ModelEntries: []model.ModelEntry{{Model: "gpt-5"}, {Model: "claude-haiku-4-5-20251001"}},
	})
	if err != nil {
		t.Fatalf("CreateConfig: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-gpt", AllowedModels: []string{"gpt-5"}, Priority: 1},
		{ChannelID: created.ID, KeyIndex: 1, APIKey: "sk-claude", AllowedModels: []string{"claude-haiku-4-5-20251001"}},
		{ChannelID: created.ID, KeyIndex: 2, APIKey: "sk-disabled", AllowedModels: []string{"claude-haiku-4-5-20251001"}, Priority: 1, Disabled: true},
	}); err != nil {
		t.Fatalf("CreateAPIKeysBatch: %v", err)
	}

	channelID := strconv.FormatInt(created.ID, 10)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model":           "claude-haiku-4-5-20251001",
		"client_protocol": "anthropic",
		"content":         "hello",
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}
	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := resp.Data["success"].(bool); !success {
		t.Fatalf("test failed: %+v", resp.Data)
	}
	if gotAuth != "Bearer sk-claude" {
		t.Fatalf("Authorization=%q, want model-compatible key", gotAuth)
	}
	if gotIndex, _ := resp.Data["tested_key_index"].(float64); gotIndex != 1 {
		t.Fatalf("tested_key_index=%v, want 1", resp.Data["tested_key_index"])
	}
}

/**
 * @brief 指定不存在的 key_index 时返回失败，禁止改测其他 Key。
 * @param t 测试上下文。
 */
func TestHandleChannelTest_RejectsUnknownKeyIndex(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:         "test-reject-unknown-key-channel",
		URLs:         model.ChannelURLs{{URL: "http://test.example.com"}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "claude-3-5-sonnet"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-only"},
	}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model":           "claude-3-5-sonnet",
		"client_protocol": "anthropic",
		"key_index":       99, // 不存在
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	dataSuccess, _ := resp.Data["success"].(bool)
	if dataSuccess {
		t.Fatalf("data.success=true, want false; data=%+v", resp.Data)
	}
	dataError, _ := resp.Data["error"].(string)
	if !strings.Contains(dataError, "Key #99") {
		t.Fatalf("data.error=%q, want mention of Key #99", dataError)
	}
}

func TestHandleChannelTest_UsesRequestAPIKeyWithoutTouchingSavedCooldown(t *testing.T) {
	t.Parallel()
	mockResp := `{
		"id": "msg_test",
		"type": "message",
		"role": "assistant",
		"content": [{"type": "text", "text": "Hello"}],
		"model": "claude-3-5-sonnet",
		"usage": {"input_tokens": 10, "output_tokens": 5}
	}`
	var gotAuth string
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(mockResp))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:         "test-request-key-channel",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "claude-3-5-sonnet"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-saved-key"},
	}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}
	coolUntil := time.Now().Add(10 * time.Minute)
	if err := srv.store.SetKeyCooldown(ctx, created.ID, 0, coolUntil); err != nil {
		t.Fatalf("SetKeyCooldown failed: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model":           "claude-3-5-sonnet",
		"client_protocol": "anthropic",
		"key_index":       1,
		"api_key":         "sk-unsaved-key",
	}))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if dataSuccess, _ := resp.Data["success"].(bool); !dataSuccess {
		t.Fatalf("data.success=false, data=%+v", resp.Data)
	}
	if gotAuth != "Bearer sk-unsaved-key" {
		t.Fatalf("Authorization=%q, want request api key", gotAuth)
	}

	keys, err := srv.store.GetAPIKeys(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetAPIKeys failed: %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("keys len=%d, want 1", len(keys))
	}
	if keys[0].CooldownUntil == 0 {
		t.Fatalf("saved key cooldown was reset for an unsaved request key")
	}
}

func TestHandleChannelTest_WritesManualTestLog(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"type":"authentication_error","message":"invalid api key"}}`))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()
	now := time.Now().Add(-time.Minute)

	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:         "manual-test-log-channel",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "claude-3-5-sonnet"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-invalid-key", CostMultiplier: 0.5}}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", map[string]any{
		"model":           "claude-3-5-sonnet",
		"client_protocol": "anthropic",
	}))
	c.Request.RemoteAddr = "198.51.100.10:12345"
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	logs, err := srv.store.ListLogs(ctx, now, 10, 0, &model.LogFilter{LogSource: model.LogSourceManualTest})
	if err != nil {
		t.Fatalf("ListLogs failed: %v", err)
	}
	if len(logs) != 1 {
		t.Fatalf("expected 1 manual test log, got %d", len(logs))
	}
	entry := logs[0]
	if entry.LogSource != model.LogSourceManualTest {
		t.Fatalf("LogSource=%q, want %q", entry.LogSource, model.LogSourceManualTest)
	}
	if entry.StatusCode != http.StatusUnauthorized {
		t.Fatalf("StatusCode=%d, want %d", entry.StatusCode, http.StatusUnauthorized)
	}
	if entry.ClientIP != "198.51.100.10" {
		t.Fatalf("ClientIP=%q, want %q", entry.ClientIP, "198.51.100.10")
	}
	if entry.AuthTokenID != 0 {
		t.Fatalf("AuthTokenID=%d, want 0", entry.AuthTokenID)
	}
	if entry.BaseURL != upstream.URL {
		t.Fatalf("BaseURL=%q, want %q", entry.BaseURL, upstream.URL)
	}
	// api_key 渠道的检测日志按所选 Key 快照倍率，与代理日志一致。
	if entry.CostMultiplier != 0.5 {
		t.Fatalf("CostMultiplier=%v, want key multiplier 0.5", entry.CostMultiplier)
	}
}

func TestHandleChannelTest_SSESoftErrorTriggersCooldown(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "event: \n")
		_, _ = fmt.Fprint(w, "data: {\"error\":{\"code\":\"1113\",\"message\":\"Insufficient balance or no resource package. Please recharge.\"},\"request_id\":\"req_1113\"}\n\n")
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()

	ctx := context.Background()
	cfg := &model.Config{
		Name:         "test-sse-soft-error",
		URLs:         model.ChannelURLs{{URL: upstream.URL}},
		Priority:     1,
		ModelEntries: []model.ModelEntry{{Model: "claude-3-5-sonnet"}},
		Enabled:      true,
		CooldownDetectionRules: &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
			Enabled: true, Name: "HTTP 200 soft error", Priority: 0, StatusCodes: []int{http.StatusOK},
			MessagePattern: "Insufficient balance", Scope: model.CooldownScopeChannel,
			Mode: model.CooldownModeFixed, CooldownSeconds: 90,
		}}},
	}
	created, err := srv.store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	err = srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-soft-error"},
	})
	if err != nil {
		t.Fatalf("添加 API key 失败: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	reqBody := map[string]any{
		"model":           "claude-3-5-sonnet",
		"client_protocol": "anthropic",
		"stream":          true,
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", reqBody))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if !resp.Success {
		t.Fatalf("外层 APIResponse.Success 应为 true, error=%q", resp.Error)
	}

	dataSuccess, _ := resp.Data["success"].(bool)
	if dataSuccess {
		t.Fatalf("data.success 应为 false, data=%+v", resp.Data)
	}

	if got, _ := resp.Data["error"].(string); got != "Insufficient balance or no resource package. Please recharge." {
		t.Fatalf("错误信息不对，got=%q data=%+v", got, resp.Data)
	}

	if got, _ := resp.Data["cooldown_action"].(string); got != "channel_cooldown_applied" {
		t.Fatalf("1113 软错误在单 Key 渠道应升级为渠道冷却，got=%q data=%+v", got, resp.Data)
	}

	cooldowns, err := srv.store.GetAllChannelCooldowns(ctx)
	if err != nil {
		t.Fatalf("GetAllChannelCooldowns: %v", err)
	}
	until, exists := cooldowns[created.ID]
	if !exists {
		t.Fatalf("HTTP 200 自定义规则未写入渠道冷却")
	}
	if remaining := time.Until(until); remaining < 85*time.Second || remaining > 95*time.Second {
		t.Fatalf("渠道冷却剩余时间=%v，期望约 90 秒", remaining)
	}
}

func TestHandleChannelTest_EventStreamHeaderWithJSONBodyFallback(t *testing.T) {
	t.Parallel()
	// 模拟“Content-Type=event-stream，但实际返回完整JSON”场景
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"id":"resp_test",
			"status":"completed",
			"output":[
				{
					"type":"message",
					"content":[{"type":"output_text","text":"fallback text"}]
				}
			],
			"usage":{"input_tokens":12,"output_tokens":8}
		}`))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()

	ctx := context.Background()
	cfg := &model.Config{
		Name:                  "test-codex-json-fallback",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Priority:              1,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-5.2"}},
		Enabled:               true,
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
	}
	created, err := srv.store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	err = srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"},
	})
	if err != nil {
		t.Fatalf("添加 API key 失败: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	reqBody := map[string]any{
		"model":           "gpt-5.2",
		"client_protocol": "codex",
		"stream":          false,
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", reqBody))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	dataSuccess, _ := resp.Data["success"].(bool)
	if !dataSuccess {
		t.Fatalf("data.success 应为 true, data=%+v", resp.Data)
	}

	responseText, _ := resp.Data["response_text"].(string)
	if responseText == "" {
		t.Fatalf("应解析出 response_text, data=%+v", resp.Data)
	}
	if responseText != "fallback text" {
		t.Fatalf("response_text 解析错误: %q", responseText)
	}

	message, _ := resp.Data["message"].(string)
	if message != "API测试成功" {
		t.Fatalf("应按非流式成功文案返回，实际: %q", message)
	}
}

func TestHandleChannelTest_CodexJSONFailedResponseShouldBeFailure(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"id":"resp_failed",
			"object":"response",
			"status":"failed",
			"error":{
				"code":"server_error",
				"message":"upstream failed"
			},
			"output":[]
		}`))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()

	ctx := context.Background()
	cfg := &model.Config{
		Name:                  "test-codex-json-failed",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Priority:              1,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-5.4"}},
		Enabled:               true,
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
	}
	created, err := srv.store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	err = srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"},
	})
	if err != nil {
		t.Fatalf("添加 API key 失败: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	reqBody := map[string]any{
		"model":           "gpt-5.4",
		"client_protocol": "codex",
		"stream":          false,
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", reqBody))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	dataSuccess, _ := resp.Data["success"].(bool)
	if dataSuccess {
		t.Fatalf("data.success 应为 false, data=%+v", resp.Data)
	}

	errorMsg, _ := resp.Data["error"].(string)
	if errorMsg != "upstream failed" {
		t.Fatalf("应返回上游错误信息，实际: %q, data=%+v", errorMsg, resp.Data)
	}

	if message, _ := resp.Data["message"].(string); message != "" {
		t.Fatalf("失败响应不应返回成功文案，实际: %q", message)
	}
}

/**
 * @brief 验证普通渠道管理探测保留上游限流状态和正文，并仅冷却被测 Key。
 * @param t 测试上下文。
 */
func TestHandleChannelTest_RateLimitPreservesUpstreamMessageAndCoolsKey(t *testing.T) {
	t.Parallel()
	const stringError = "由于负载过高，为了尽量保证用户体验，本站已开启限流，当前用户本周无法使用，请下周重试"
	for _, tc := range []struct {
		name, body, message string
		status              int
	}{
		{name: "HTTP 429 string error", status: http.StatusTooManyRequests,
			body: `{"error":"` + stringError + `","type":"error"}`, message: stringError},
		{name: "HTTP 200 with embedded 429", status: http.StatusOK,
			body: `{"error":{"status":429,"type":"rate_limit_error","message":"Too many requests"}}`, message: "Too many requests"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			srv := newInMemoryServer(t)
			srv.client = upstream.Client()
			ctx := t.Context()
			cfg, err := srv.store.CreateConfig(ctx, &model.Config{
				Name: "test-rate-limit", URLs: model.ChannelURLs{{URL: upstream.URL}}, Enabled: true,
				ModelEntries: []model.ModelEntry{{Model: "gpt-5.4"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
				{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "sk-tested-key"},
				{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "sk-spare-key"},
			}); err != nil {
				t.Fatal(err)
			}
			id := fmt.Sprint(cfg.ID)
			c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+id+"/test", map[string]any{
				"model": "gpt-5.4", "client_protocol": "openai", "key_index": 0,
			}))
			c.Params = gin.Params{{Key: "id", Value: id}}
			srv.HandleChannelTest(c)

			resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
			status, _ := getResultInt(resp.Data["status_code"])
			if w.Code != http.StatusOK || !resp.Success || resp.Data["success"] != false || status != tc.status ||
				resp.Data["error"] != tc.message || resp.Data["cooldown_action"] != "key_cooldown_applied" {
				t.Fatalf("channel test status=%d data=%+v", w.Code, resp.Data)
			}
			keyCooldowns, err := srv.store.GetAllKeyCooldowns(ctx)
			if err != nil {
				t.Fatal(err)
			}
			keys := keyCooldowns[cfg.ID]
			if remaining := time.Until(keys[0]); len(keys) != 1 || remaining < 58*time.Second || remaining > 61*time.Second {
				t.Fatalf("key cooldowns=%v, want only first Key cooled for one minute", keys)
			}
		})
	}
}

func TestHandleChannelTest_HTMLBlockPageShouldBeFailure(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
	<meta charset="UTF-8">
	<title>您的IP已被封锁</title>
</head>
<body>
	<div class="container">
		<h1>当前 IP 已被封锁</h1>
		<p>暂时无法访问本站内容。</p>
	</div>
</body>
</html>`))
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()

	ctx := context.Background()
	cfg := &model.Config{
		Name:                  "test-html-block-page",
		URLs:                  model.ChannelURLs{{URL: upstream.URL}},
		Priority:              1,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-5.4"}},
		Enabled:               true,
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
	}
	created, err := srv.store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("创建测试渠道失败: %v", err)
	}

	err = srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-test-key"},
	})
	if err != nil {
		t.Fatalf("添加 API key 失败: %v", err)
	}

	channelID := fmt.Sprintf("%d", created.ID)
	reqBody := map[string]any{
		"model":           "gpt-5.4",
		"client_protocol": "openai",
		"stream":          false,
	}

	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/"+channelID+"/test", reqBody))
	c.Params = gin.Params{{Key: "id", Value: channelID}}

	srv.HandleChannelTest(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	resp := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	dataSuccess, _ := resp.Data["success"].(bool)
	if dataSuccess {
		t.Fatalf("HTML 封禁页必须判定为失败, data=%+v", resp.Data)
	}

	errorMsg, _ := resp.Data["error"].(string)
	if !strings.Contains(errorMsg, "IP") || !strings.Contains(errorMsg, "封锁") {
		t.Fatalf("应提炼出上游封禁信息，实际: %q, data=%+v", errorMsg, resp.Data)
	}

	rawResp, _ := resp.Data["raw_response"].(string)
	if !strings.Contains(rawResp, "<title>您的IP已被封锁</title>") {
		t.Fatalf("应保留原始 HTML 响应，实际: %q", rawResp)
	}

	if message, _ := resp.Data["message"].(string); message != "" {
		t.Fatalf("失败响应不应返回成功文案，实际: %q", message)
	}
}

func TestShouldFallbackToNextURL_StructuredSoftErrors(t *testing.T) {
	t.Parallel()
	t.Run("API key rate limit keeps URL available", func(t *testing.T) {
		result := map[string]any{
			"status_code":      http.StatusTooManyRequests,
			"response_headers": map[string]string{"Retry-After": "3600"},
		}
		if retry, cool := shouldFallbackToNextURL(&model.Config{}, result); retry || cool {
			t.Fatalf("retry URL=%v, cool URL=%v after Key rate limit", retry, cool)
		}
	})
	t.Run("key_level_soft_error_should_not_fallback_or_cooldown_url", func(t *testing.T) {
		result := map[string]any{
			"success":     false,
			"status_code": http.StatusOK,
			"api_error": map[string]any{
				"error": map[string]any{
					"code":    "1113",
					"message": "Insufficient balance or no resource package. Please recharge.",
				},
			},
			"response_headers": map[string]string{
				"Content-Type": "text/event-stream",
			},
		}

		continueFallback, shouldCooldown := shouldFallbackToNextURL(&model.Config{}, result)
		if continueFallback || shouldCooldown {
			t.Fatalf("Key级软错误不应继续切URL或冷却URL，got fallback=%v cooldown=%v", continueFallback, shouldCooldown)
		}
	})

	t.Run("channel_level_soft_error_should_fallback_and_cooldown_url", func(t *testing.T) {
		result := map[string]any{
			"success":     false,
			"status_code": http.StatusOK,
			"api_error": map[string]any{
				"type": "error",
				"error": map[string]any{
					"type":    "api_error",
					"message": "upstream overloaded",
				},
			},
		}

		continueFallback, shouldCooldown := shouldFallbackToNextURL(&model.Config{}, result)
		if !continueFallback || !shouldCooldown {
			t.Fatalf("渠道级软错误应继续切URL并冷却当前URL，got fallback=%v cooldown=%v", continueFallback, shouldCooldown)
		}
	})
}

func TestExtractSSEErrorMessage_ResponseFailedNestedError(t *testing.T) {
	t.Parallel()
	obj := map[string]any{
		"type": "response.failed",
		"response": map[string]any{
			"id":     "resp_5ca0fb7943504d6a93576c7fb7e3a760",
			"object": "response",
			"model":  "gpt-5.6-sol",
			"status": "failed",
			"output": []any{},
			"error": map[string]any{
				"code":    "rate_limit_exceeded",
				"message": "Upstream rate limit exceeded, please retry later",
			},
		},
	}
	msg, raw, matched := extractSSEErrorMessage(obj)
	if !matched {
		t.Fatal("response.failed nested error must match")
	}
	if msg != "Upstream rate limit exceeded, please retry later" {
		t.Fatalf("msg=%q, want nested error message", msg)
	}
	if raw == nil {
		t.Fatal("raw payload must be returned")
	}
}

func TestHandleChannelImageGeneration_ForwardsImagesWireContract(t *testing.T) {
	t.Parallel()
	var gotMethod string
	var gotPath string
	var gotAuthorization string
	var gotAPIKeyHeader string
	var gotBody map[string]any

	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuthorization = r.Header.Get("Authorization")
		gotAPIKeyHeader = r.Header.Get("x-api-key")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode image request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"created": 1720000000,
			"background": "transparent",
			"output_format": "webp",
			"quality": "high",
			"size": "1024x1024",
			"data": [
				{"b64_json": "aW1hZ2U=", "revised_prompt": "A white cat"},
				{"url": "https://example.com/generated.webp"}
			],
			"usage": {"input_tokens": 4, "output_tokens": 7}
		}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()
	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name:                  "openai-images-admin-test",
		URLs:                  model.ChannelURLs{{URL: upstream.URL, Protocols: []string{util.ProtocolOpenAI}}},
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		ModelEntries: []model.ModelEntry{{
			Model:         "image-alias",
			RedirectModel: "gpt-image-2",
		}},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-unused"},
		{ChannelID: created.ID, KeyIndex: 3, APIKey: "sk-image-test"},
	}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}

	req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", created.ID), map[string]any{
		"generation_api": imageGenerationAPIImages,
		"model":          "image-alias",
		"prompt":         "A white cat",
		"size":           "auto",
		"quality":        "high",
		"background":     "transparent",
		"output_format":  "webp",
		"key_index":      3,
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}
	srv.HandleChannelImageGeneration(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/images/generations" {
		t.Fatalf("upstream request=%s %s", gotMethod, gotPath)
	}
	if gotAuthorization != "Bearer sk-image-test" {
		t.Fatalf("Authorization=%q", gotAuthorization)
	}
	if gotAPIKeyHeader != "sk-image-test" {
		t.Fatalf("x-api-key=%q", gotAPIKeyHeader)
	}
	if gotBody["model"] != "gpt-image-2" || gotBody["prompt"] != "A white cat" {
		t.Fatalf("upstream body=%v", gotBody)
	}
	if _, exists := gotBody["size"]; exists {
		t.Fatalf("automatic size must be omitted, body=%v", gotBody)
	}
	if gotBody["quality"] != "high" || gotBody["background"] != "transparent" || gotBody["output_format"] != "webp" {
		t.Fatalf("upstream image options=%v", gotBody)
	}
	if _, exists := gotBody["n"]; exists {
		t.Fatalf("image test must use the upstream single-image default, body=%v", gotBody)
	}

	response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := response.Data["success"].(bool); !success {
		t.Fatalf("image generation failed: %v", response.Data)
	}
	if response.Data["actual_model"] != "gpt-image-2" || response.Data["tested_key_index"] != float64(3) {
		t.Fatalf("response routing metadata=%v", response.Data)
	}
	images, ok := response.Data["images"].([]any)
	if !ok || len(images) != 2 {
		t.Fatalf("response images=%v", response.Data["images"])
	}
	if _, exists := response.Data["upstream_response_body"]; exists {
		t.Fatal("successful base64 response must not be duplicated in upstream_response_body")
	}
	updated, err := srv.store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	updated.ModelEntries = append(updated.ModelEntries, model.ModelEntry{Model: "image-alias", RedirectModel: "gpt-image-3"})
	if _, err := srv.store.UpdateConfig(ctx, created.ID, updated); err != nil {
		t.Fatal(err)
	}
	req = newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", created.ID), map[string]any{
		"generation_api": imageGenerationAPIImages,
		"model":          "image-alias", "redirect_model": "gpt-image-3", "prompt": "A white cat", "size": "auto",
	})
	c, w = newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}
	srv.HandleChannelImageGeneration(c)
	if gotBody["model"] != "gpt-image-3" || w.Code != http.StatusOK {
		t.Fatalf("selected image target=%v status=%d body=%s", gotBody["model"], w.Code, w.Body.String())
	}
}

/**
 * @brief 验证图片测试结果采用实际格式且格式不符不重复生成
 * @param t 测试生命周期
 */
func TestHandleChannelImageGeneration_ReportsActualFormat(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, image, reported, want string
	}{
		{"detected", `{"b64_json":"iVBORw0KGgoAAAANSUhEUg=="}`, "", "png"},
		{"detected_over_reported", `{"b64_json":"iVBORw0KGgoAAAANSUhEUg==","output_format":"jpeg"}`, "jpeg", "png"},
		{"per_image", `{"url":"https://example.com/image","output_format":"webp"}`, "", "webp"},
		{"top_level", `{"url":"https://example.com/image"}`, "png", "png"},
		{"unknown", `{"url":"https://example.com/image"}`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var request map[string]any
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				if request["output_format"] != "jpeg" {
					t.Errorf("requested format=%v, want jpeg", request["output_format"])
				}
				response := map[string]any{
					"data":  []json.RawMessage{json.RawMessage(tc.image)},
					"usage": map[string]int{"input_tokens": 4, "output_tokens": 7},
				}
				if tc.reported != "" {
					response["output_format"] = tc.reported
				}
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(response); err != nil {
					t.Error(err)
				}
			}))
			defer upstream.Close()
			srv := newInMemoryServer(t)
			srv.client = upstream.Client()
			created, err := srv.store.CreateConfig(context.Background(), &model.Config{
				Name: "actual-image-format", Enabled: true,
				URLs:                  model.ChannelURLs{{URL: upstream.URL, Protocols: []string{util.ProtocolOpenAI}}},
				ProtocolTransformMode: model.ProtocolTransformModeUpstream,
				ModelEntries:          []model.ModelEntry{{Model: "gpt-image-2"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := srv.store.CreateAPIKeysBatch(context.Background(), []*model.APIKey{{ChannelID: created.ID, APIKey: "sk-image-test"}}); err != nil {
				t.Fatal(err)
			}
			req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", created.ID), map[string]any{
				"generation_api": imageGenerationAPIImages, "model": "gpt-image-2",
				"prompt": "A white cat", "output_format": "jpeg",
			})
			c, w := newTestContext(t, req)
			c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}
			srv.HandleChannelImageGeneration(c)
			response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes()).Data
			if w.Code != http.StatusOK || response["success"] != true || calls.Load() != 1 {
				t.Fatalf("status=%d calls=%d result=%v", w.Code, calls.Load(), response)
			}
			if got, _ := response["output_format"].(string); got != tc.want {
				t.Errorf("output_format=%q, want %q", got, tc.want)
			}
			if tc.want == "" {
				if _, exists := response["output_format"]; exists {
					t.Error("unknown format must not be inferred from the requested format")
				}
			}
			usage, _ := response["usage"].(map[string]any)
			if usage["input_tokens"] != float64(4) || usage["output_tokens"] != float64(7) {
				t.Errorf("usage=%v", usage)
			}
		})
	}
}

func TestHandleChannelImageGeneration_RejectsUnsupportedOAuthChannel(t *testing.T) {
	t.Parallel()
	var upstreamCalls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	created := createAntigravityOAuthChannelForAdminTest(t, srv, upstream.URL)
	req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", created.ID), map[string]any{
		"generation_api": imageGenerationAPIImages,
		"model":          "gemini-3-flash",
		"prompt":         "A white cat",
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}
	srv.HandleChannelImageGeneration(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := response.Data["success"].(bool); success {
		t.Fatalf("OAuth Images request unexpectedly succeeded: %v", response.Data)
	}
	if message, _ := response.Data["error"].(string); !strings.Contains(message, "Chat Completions") {
		t.Fatalf("error=%q, want Chat Completions guidance", message)
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("OAuth Images request reached upstream %d times", upstreamCalls.Load())
	}
}

func TestHandleChannelImageGeneration_CodexOAuthUsesDirectImagesAPI(t *testing.T) {
	t.Parallel()
	var gotMethod string
	var gotPath string
	var gotAuthorization string
	var gotAccountID string
	var gotOriginator string
	var gotVersion string
	var gotUserAgent string
	var gotSessionID string
	var gotAcceptEncoding string
	var gotBody map[string]any
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuthorization = r.Header.Get("Authorization")
		gotAccountID = r.Header.Get("ChatGPT-Account-ID")
		gotOriginator = r.Header.Get("Originator")
		gotVersion = r.Header.Get("Version")
		gotUserAgent = r.Header.Get("User-Agent")
		gotSessionID = r.Header.Get("Session-Id")
		if r.Header.Get("Session_id") != "" || r.Header.Get("Conversation_id") != "" {
			t.Errorf("legacy session headers were generated: %v", r.Header)
		}
		gotAcceptEncoding = r.Header.Get("Accept-Encoding")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode Codex Images request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"aW1hZ2U="}],"output_format":"png","size":"1024x1024"}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	created := createCodexOAuthChannelForAdminTest(t, srv, upstream.URL+"/backend-api/codex/responses")
	updated := created.Clone()
	updated.ModelEntries = []model.ModelEntry{{Model: "gpt-image-2"}}
	if _, err := srv.store.UpdateConfig(context.Background(), created.ID, updated); err != nil {
		t.Fatalf("enable Codex image model: %v", err)
	}

	req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", created.ID), map[string]any{
		"generation_api": imageGenerationAPIImages,
		"model":          "codex/gpt-image-2",
		"prompt":         "A white cat",
		"size":           "1024x1024",
		"quality":        "high",
		"background":     "transparent",
		"output_format":  "png",
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}
	srv.HandleChannelImageGeneration(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	if gotMethod != http.MethodPost || gotPath != "/backend-api/codex/images/generations" {
		t.Fatalf("Codex upstream request=%s %s", gotMethod, gotPath)
	}
	if gotAuthorization != "Bearer at-admin-test" || gotAccountID != "account-admin-test" {
		t.Fatalf("Codex auth headers: Authorization=%q Account-ID=%q", gotAuthorization, gotAccountID)
	}
	if gotOriginator != codexOriginator || gotVersion != codexVersion || gotUserAgent != codexUserAgent || gotSessionID == "" {
		t.Fatalf("Codex identity headers: Originator=%q Version=%q User-Agent=%q Session-Id=%q", gotOriginator, gotVersion, gotUserAgent, gotSessionID)
	}
	// 与官方 Codex 一致：Codex OAuth 不发 Accept-Encoding，管理测试也不例外。
	if gotAcceptEncoding != "" {
		t.Fatalf("Accept-Encoding=%q, want none", gotAcceptEncoding)
	}
	if gotBody["model"] != "gpt-image-2" || gotBody["prompt"] != "A white cat" || gotBody["size"] != "1024x1024" {
		t.Fatalf("Codex Images body=%v", gotBody)
	}
	if gotBody["quality"] != "high" || gotBody["background"] != "transparent" || gotBody["output_format"] != "png" {
		t.Fatalf("Codex Images options=%v", gotBody)
	}

	response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := response.Data["success"].(bool); !success {
		t.Fatalf("Codex image generation failed: %v", response.Data)
	}
	if response.Data["actual_model"] != "gpt-image-2" || response.Data["tested_key_index"] != float64(cooldown.NoKeyIndex) {
		t.Fatalf("Codex response routing metadata=%v", response.Data)
	}
}

/**
 * @brief 验证 Codex 图像模型的原生 Images 路由和上游错误回传
 * @param t 测试上下文
 */
func TestHandleChannelImageGeneration_CodexImage25And26(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		model  string
		failed bool
	}{
		{model: "gpt-image-2.5"},
		{model: "gpt-image-2.5-flare"},
		{model: "gpt-image-2.5-sunburst"},
		{model: "gpt-image-2.6"},
		{model: "gpt-image-2.6-flare"},
		{model: "gpt-image-2.6-sunburst"},
		{model: "gpt-image-2.5-flare", failed: true},
		{model: "gpt-image-2.6-flare", failed: true},
	} {
		imageModel := tc.model
		t.Run(fmt.Sprintf("%s/failed=%t", imageModel, tc.failed), func(t *testing.T) {
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				if r.URL.Path != "/backend-api/codex/images/generations" || r.Header.Get("Authorization") != "Bearer at-admin-test" {
					t.Errorf("upstream request: %s %v", r.URL.Path, r.Header)
				}
				if gjson.GetBytes(body, "model").String() != imageModel ||
					gjson.GetBytes(body, "quality").String() != "xhigh" ||
					gjson.GetBytes(body, "stream").Bool() {
					t.Errorf("image request: %s", body)
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.failed {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":{"code":"invalid_request_error","message":"image generation rejected"}}`)
					return
				}
				_, _ = io.WriteString(w, `{"data":[{"b64_json":"aW1hZ2U="}],"output_format":"png"}`)
			}))
			defer upstream.Close()
			srv := newInMemoryServer(t)
			srv.client = upstream.Client()
			created := createCodexOAuthChannelForAdminTest(t, srv, upstream.URL+"/backend-api/codex/responses")
			updated := created.Clone()
			updated.ModelEntries = []model.ModelEntry{{Model: imageModel}}
			if _, err := srv.store.UpdateConfig(context.Background(), created.ID, updated); err != nil {
				t.Fatal(err)
			}
			req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", created.ID), map[string]any{
				"generation_api": "images", "model": "codex/" + imageModel, "prompt": "draw a cat", "quality": "xhigh",
			})
			c, w := newTestContext(t, req)
			c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(created.ID)}}
			srv.HandleChannelImageGeneration(c)
			response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
			if tc.failed {
				if response.Data["success"] != false || response.Data["error"] != "image generation rejected" {
					t.Fatalf("upstream error lost: %s", w.Body.String())
				}
				return
			}
			if w.Code != http.StatusOK || response.Data["success"] != true || response.Data["actual_model"] != imageModel {
				t.Fatalf("image result: %s", w.Body.String())
			}
		})
	}
}

func TestHandleChannelImageGeneration_AntigravityUsesChatCompletions(t *testing.T) {
	t.Parallel()
	var gotPath string
	var gotAuthorization string
	var gotAcceptEncoding string
	var gotBody []byte
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuthorization = r.Header.Get("Authorization")
		gotAcceptEncoding = r.Header.Get("Accept-Encoding")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = io.WriteString(w, `{
			"response": {
				"modelVersion": "gemini-3.1-flash-image",
				"candidates": [{
					"index": 0,
					"content": {"role": "model", "parts": [{
						"inlineData": {"mimeType": "image/webp", "data": "aW1hZ2U="}
					}]},
					"finishReason": "STOP"
				}],
				"usageMetadata": {"promptTokenCount": 2, "candidatesTokenCount": 3, "totalTokenCount": 5}
			}
		}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	created := createAntigravityOAuthChannelForAdminTest(t, srv, upstream.URL)
	created.ModelEntries = []model.ModelEntry{{Model: "gemini-3.1-flash-image"}}
	updated, err := srv.store.UpdateConfig(context.Background(), created.ID, created)
	if err != nil {
		t.Fatalf("UpdateConfig failed: %v", err)
	}
	created = updated

	req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", created.ID), map[string]any{
		"generation_api": imageGenerationAPIChatCompletions,
		"model":          "gemini-3.1-flash-image",
		"prompt":         "A white cat",
		"size":           "3:2@2k",
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}
	srv.HandleChannelImageGeneration(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	if gotPath != "/v1internal:generateContent" {
		t.Fatalf("Antigravity path=%q, want /v1internal:generateContent", gotPath)
	}
	if gotAuthorization != "Bearer at-gravity-admin" {
		t.Fatalf("Authorization=%q", gotAuthorization)
	}
	if gotAcceptEncoding != "identity" {
		t.Fatalf("Accept-Encoding=%q, want identity", gotAcceptEncoding)
	}
	if got := gjson.GetBytes(gotBody, "model").String(); got != "gemini-3.1-flash-image" {
		t.Fatalf("upstream model=%q body=%s", got, gotBody)
	}
	if got := gjson.GetBytes(gotBody, "requestType").String(); got != "image_gen" {
		t.Fatalf("requestType=%q body=%s", got, gotBody)
	}
	if got := gjson.GetBytes(gotBody, "request.generationConfig.responseModalities.0").String(); got != "IMAGE" {
		t.Fatalf("response modality=%q body=%s", got, gotBody)
	}
	if got := gjson.GetBytes(gotBody, "request.generationConfig.imageConfig.aspectRatio").String(); got != "3:2" {
		t.Fatalf("aspectRatio=%q body=%s", got, gotBody)
	}
	if got := gjson.GetBytes(gotBody, "request.generationConfig.imageConfig.imageSize").String(); got != "2K" {
		t.Fatalf("imageSize=%q body=%s", got, gotBody)
	}

	response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := response.Data["success"].(bool); !success {
		t.Fatalf("Antigravity image generation failed: %v", response.Data)
	}
	if response.Data["generation_api"] != imageGenerationAPIChatCompletions || response.Data["upstream_protocol"] != util.ProtocolGemini {
		t.Fatalf("response routing metadata=%v", response.Data)
	}
	images, ok := response.Data["images"].([]any)
	if !ok || len(images) != 1 {
		t.Fatalf("response images=%v", response.Data["images"])
	}
	image, _ := images[0].(map[string]any)
	if image["b64_json"] != "aW1hZ2U=" || image["mime_type"] != "image/webp" || response.Data["output_format"] != "webp" {
		t.Fatalf("normalized image=%v response=%v", image, response.Data)
	}
	for _, duplicatedField := range []string{"api_response", "upstream_response_body", "cost_usd"} {
		if _, exists := response.Data[duplicatedField]; exists {
			t.Fatalf("image response must omit %s: %v", duplicatedField, response.Data)
		}
	}
}

func TestHandleChannelImageGeneration_AntigravityNoImagePersistsDebugBody(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"response": {
				"modelVersion": "gemini-3.1-flash-image",
				"candidates": [{
					"content": {"role": "model", "parts": [{"text": "No image produced"}]},
					"finishReason": "STOP"
				}]
			}
		}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServerWithSettings(t, map[string]string{"debug_log_enabled": "true"})
	srv.client = upstream.Client()
	created := createAntigravityOAuthChannelForAdminTest(t, srv, upstream.URL)
	created.ModelEntries = []model.ModelEntry{{Model: "gemini-3.1-flash-image"}}
	created.CostMultiplier = 1.5
	updated, err := srv.store.UpdateConfig(context.Background(), created.ID, created)
	if err != nil {
		t.Fatalf("UpdateConfig failed: %v", err)
	}
	created = updated

	started := time.Now()
	req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", created.ID), map[string]any{
		"generation_api": imageGenerationAPIChatCompletions,
		"model":          "gemini-3.1-flash-image",
		"prompt":         "A white cat",
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}
	srv.HandleChannelImageGeneration(c)

	response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := response.Data["success"].(bool); w.Code != http.StatusOK || success {
		t.Fatalf("status=%d response=%v, want failed upstream result", w.Code, response.Data)
	}
	logs, err := srv.store.ListLogsRange(
		context.Background(), started.Add(-time.Second), time.Now().Add(time.Second), 10, 0,
		&model.LogFilter{LogSource: model.LogSourceDetection},
	)
	if err != nil || len(logs) != 1 {
		t.Fatalf("ListLogsRange logs=%v err=%v", logs, err)
	}
	// OAuth 渠道的检测日志按渠道级倍率快照，而不是零值。
	if logs[0].CostMultiplier != 1.5 {
		t.Fatalf("CostMultiplier=%v, want channel multiplier 1.5", logs[0].CostMultiplier)
	}
	debugLog, err := srv.store.GetDebugLogByLogID(context.Background(), logs[0].ID)
	if err != nil || debugLog == nil {
		t.Fatalf("GetDebugLogByLogID debug=%v err=%v", debugLog, err)
	}
	if !strings.Contains(string(debugLog.RespBody), "No image produced") {
		t.Fatalf("debug response body=%q", debugLog.RespBody)
	}
	if !strings.Contains(string(debugLog.TranslatedRespBody), "No image produced") {
		t.Fatalf("translated debug response body=%q", debugLog.TranslatedRespBody)
	}
}

func TestHandleChannelImageGeneration_RejectsUnsupportedInterfaceOptions(t *testing.T) {
	t.Parallel()
	t.Run("chat completions", func(t *testing.T) {
		srv := newInMemoryServer(t)
		req := newJSONRequest(t, http.MethodPost, "/admin/channels/1/images/generations", map[string]any{
			"generation_api": imageGenerationAPIChatCompletions,
			"model":          "gemini-3.1-flash-image",
			"prompt":         "A white cat",
			"quality":        "high",
		})
		c, w := newTestContext(t, req)
		c.Params = gin.Params{{Key: "id", Value: "1"}}
		srv.HandleChannelImageGeneration(c)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status=%d, want 400; body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("xAI Images", func(t *testing.T) {
		srv := newInMemoryServer(t)
		created := createXAIOAuthChannelForAdminTest(t, srv, "https://unused.example.com/v1")
		req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", created.ID), map[string]any{
			"generation_api": imageGenerationAPIImages,
			"model":          "grok-imagine-image",
			"prompt":         "A white cat",
			"output_format":  "webp",
		})
		c, w := newTestContext(t, req)
		c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}
		srv.HandleChannelImageGeneration(c)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status=%d, want 400; body=%s", w.Code, w.Body.String())
		}
	})
}

/**
 * @brief 验证 xAI OAuth 原生 Images 请求及尺寸映射
 * @param t 测试上下文
 */
func TestHandleChannelImageGeneration_XAIOAuthUsesNativeImagesAPI(t *testing.T) {
	t.Parallel()
	var gotMethod string
	var gotPath string
	var gotAuthorization string
	var gotContentType string
	var gotAccept string
	var gotAcceptEncoding string
	var gotProhibitedHeaders map[string]string
	var gotBody map[string]any
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuthorization = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		gotAccept = r.Header.Get("Accept")
		gotAcceptEncoding = r.Header.Get("Accept-Encoding")
		gotProhibitedHeaders = make(map[string]string)
		for _, name := range []string{
			"x-api-key", xaiauth.CLITokenAuthHeader, xaiauth.CLIClientVersionHeader,
			"x-grok-client-identifier", "x-authenticateresponse", "x-grok-conv-id",
		} {
			gotProhibitedHeaders[name] = r.Header.Get(name)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode xAI Images request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		// Reproduce gateways that already decompressed JSON but forgot to remove
		// the upstream gzip marker. The client must not try to decompress it again.
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"iVBORw0KGgo="}]}`)
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.x.ai" {
			t.Errorf("xAI Images host=%q, want api.x.ai", req.URL.Host)
		}
		clone := req.Clone(req.Context())
		clone.URL.Scheme = "http"
		clone.URL.Host = upstream.host
		return dispatchTestHTTPRequest(clone)
	})}
	credential := mustXAICredentialJSON(t, &xaiauth.Credential{
		Type: xaiauth.ChannelType, AuthKind: "oauth", AccessToken: "xai-image-token", RefreshToken: "refresh",
		TokenType: "Bearer", Expired: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		TokenEndpoint: xaiauth.TokenURL, BaseURL: xaiauth.CLIBaseURL,
	})
	created, err := srv.store.CreateConfig(context.Background(), &model.Config{
		Name: "xai-images-admin-test", AuthType: model.AuthTypeXAIOAuth, OAuthCredential: credential,
		URLs: model.ChannelURLs{{
			URL: "https://cli-chat-proxy.grok.com/v1", Protocols: []string{util.ProtocolCodex},
		}},
		ProtocolTransformMode: model.ProtocolTransformModeLocal,
		ModelEntries:          []model.ModelEntry{{Model: "grok-imagine-image-quality"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	requestImage := func(t *testing.T, size string) *httptest.ResponseRecorder {
		t.Helper()
		gotBody = nil
		req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", created.ID), map[string]any{
			"generation_api": imageGenerationAPIImages,
			"model":          "XAI/Grok-Imagine-Image-Quality",
			"prompt":         "A white cat",
			"size":           size,
		})
		c, w := newTestContext(t, req)
		c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}
		srv.HandleChannelImageGeneration(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}
		return w
	}

	w := requestImage(t, "3:2@1k")
	if gotMethod != http.MethodPost || gotPath != "/v1/images/generations" {
		t.Fatalf("upstream request=%s %s", gotMethod, gotPath)
	}
	if gotAuthorization != "Bearer xai-image-token" {
		t.Fatalf("Authorization=%q", gotAuthorization)
	}
	if gotContentType != "application/json" || gotAccept != "application/json" {
		t.Fatalf("content negotiation: Content-Type=%q Accept=%q", gotContentType, gotAccept)
	}
	if gotAcceptEncoding != "identity" {
		t.Fatalf("Accept-Encoding=%q, want identity", gotAcceptEncoding)
	}
	for name, value := range gotProhibitedHeaders {
		if value != "" {
			t.Fatalf("unexpected xAI Images header %s=%q", name, value)
		}
	}
	if gotBody["model"] != "grok-imagine-image-quality" || gotBody["prompt"] != "A white cat" {
		t.Fatalf("xAI Images body=%v", gotBody)
	}
	if gotBody["response_format"] != "b64_json" || gotBody["aspect_ratio"] != "3:2" || gotBody["resolution"] != "1k" {
		t.Fatalf("xAI Images native options=%v", gotBody)
	}
	for _, unsupported := range []string{"size", "quality", "background", "output_format"} {
		if _, exists := gotBody[unsupported]; exists {
			t.Fatalf("xAI Images body contains unsupported %q: %v", unsupported, gotBody)
		}
	}

	response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := response.Data["success"].(bool); !success {
		t.Fatalf("xAI image generation failed: %v", response.Data)
	}
	if response.Data["actual_model"] != "grok-imagine-image-quality" || response.Data["tested_key_index"] != float64(cooldown.NoKeyIndex) {
		t.Fatalf("response routing metadata=%v", response.Data)
	}
	if response.Data["output_format"] != "png" {
		t.Fatalf("xAI response must report the detected output format: %v", response.Data)
	}
	images, _ := response.Data["images"].([]any)
	image, _ := images[0].(map[string]any)
	if image["mime_type"] != "image/png" {
		t.Fatalf("xAI response must report the detected MIME type: %v", response.Data)
	}

	for _, tc := range []struct {
		size, aspectRatio string
	}{
		{size: "1920x1080", aspectRatio: "16:9"},
		{size: "1080x1920", aspectRatio: "9:16"},
	} {
		t.Run(tc.size, func(t *testing.T) {
			requestImage(t, tc.size)
			if gotBody["aspect_ratio"] != tc.aspectRatio || gotBody["resolution"] != "2k" {
				t.Fatalf("xAI Images body=%v, want %s at 2k", gotBody, tc.aspectRatio)
			}
		})
	}
}

func TestHandleChannelImageGeneration_XAIOAuthGrok46UsesResponsesImageTool(t *testing.T) {
	t.Parallel()
	var gotPath string
	var gotBody map[string]any
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode xAI Responses request: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `event: response.completed`+"\n"+`data: {"type":"response.completed","response":{"created_at":1770000000,"output":[],"tool_usage":{"image_gen":{"total_tokens":9}}}}`+"\n")
		_, _ = io.WriteString(w, `event: response.output_item.done`+"\n"+`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"image_generation_call","result":"aW1hZ2U=","output_format":"png"}}`+"\n\n")
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.x.ai" {
			t.Errorf("xAI Responses host=%q, want api.x.ai", req.URL.Host)
		}
		clone := req.Clone(req.Context())
		clone.URL.Scheme = "http"
		clone.URL.Host = upstream.host
		return dispatchTestHTTPRequest(clone)
	})}
	credential := mustXAICredentialJSON(t, &xaiauth.Credential{
		Type: xaiauth.ChannelType, AuthKind: "oauth", AccessToken: "xai-grok-access", RefreshToken: "refresh",
		TokenType: "Bearer", Expired: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		TokenEndpoint: xaiauth.TokenURL, BaseURL: xaiauth.CLIBaseURL,
	})
	created, err := srv.store.CreateConfig(context.Background(), &model.Config{
		Name: "xai-grok46-admin-test", AuthType: model.AuthTypeXAIOAuth, OAuthCredential: credential,
		URLs:                  model.ChannelURLs{{URL: xaiauth.CLIBaseURL, Protocols: []string{util.ProtocolCodex}}},
		ProtocolTransformMode: model.ProtocolTransformModeLocal,
		ModelEntries:          []model.ModelEntry{{Model: "grok-4.6"}}, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", created.ID), map[string]any{
		"generation_api": imageGenerationAPIImages, "model": "grok-4.6", "prompt": "画一个可爱的小狗", "key_index": 0,
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}
	srv.HandleChannelImageGeneration(c)

	if w.Code != http.StatusOK || gotPath != "/v1/responses" {
		t.Fatalf("status=%d path=%q body=%s", w.Code, gotPath, w.Body.String())
	}
	input, _ := gotBody["input"].([]any)
	if len(input) != 1 {
		t.Fatalf("Responses input=%v", gotBody["input"])
	}
	message, _ := input[0].(map[string]any)
	content, _ := message["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("Responses content=%v", message["content"])
	}
	inputText, _ := content[0].(map[string]any)
	if gotBody["model"] != "grok-4.6" || gotBody["stream"] != true || inputText["text"] != "画一个可爱的小狗" {
		t.Fatalf("Responses body=%v", gotBody)
	}
	tools, _ := gotBody["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["type"] != "image_generation" {
		t.Fatalf("Responses tools=%v", gotBody["tools"])
	}
	if gotBody["tool_choice"] != "required" {
		t.Fatalf("xAI Responses image tool_choice=%v, want required", gotBody["tool_choice"])
	}
	response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := response.Data["success"].(bool); !success {
		t.Fatalf("grok-4.6 image generation failed: %v", response.Data)
	}
	images, _ := response.Data["images"].([]any)
	if len(images) != 1 || images[0].(map[string]any)["b64_json"] != "aW1hZ2U=" {
		t.Fatalf("normalized images=%v", response.Data["images"])
	}
}

func TestHandleChannelImageGeneration_XAIOAuthRefreshesRejectedTokenOnce(t *testing.T) {
	t.Parallel()
	var orderMu sync.Mutex
	order := make([]string, 0, 3)
	record := func(stage string) {
		orderMu.Lock()
		order = append(order, stage)
		orderMu.Unlock()
	}
	var upstreamRequests atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer rejected-image-token":
			record("test-current")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"type":"authentication_error","message":"expired"}}`)
		case "Bearer refreshed-image-token":
			record("test-refreshed")
			_, _ = io.WriteString(w, `{"data":[{"b64_json":"aW1hZ2U="}]}`)
		default:
			t.Errorf("unexpected Authorization=%q", r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer upstream.Close()

	srv := newInMemoryServer(t)
	srv.client = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.x.ai" {
			t.Errorf("xAI Images host=%q, want api.x.ai", req.URL.Host)
		}
		clone := req.Clone(req.Context())
		clone.URL.Scheme = "http"
		clone.URL.Host = upstream.host
		return dispatchTestHTTPRequest(clone)
	})}
	credential := mustXAICredentialJSON(t, &xaiauth.Credential{
		Type: xaiauth.ChannelType, AuthKind: "oauth", AccessToken: "rejected-image-token", RefreshToken: "refresh-image-token",
		TokenType: "Bearer", Expired: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		TokenEndpoint: xaiauth.TokenURL, BaseURL: xaiauth.CLIBaseURL,
	})
	created, err := srv.store.CreateConfig(context.Background(), &model.Config{
		Name: "xai-images-refresh-admin-test", AuthType: model.AuthTypeXAIOAuth, OAuthCredential: credential,
		URLs:                  model.ChannelURLs{{URL: xaiauth.CLIBaseURL, Protocols: []string{util.ProtocolCodex}}},
		ProtocolTransformMode: model.ProtocolTransformModeLocal,
		ModelEntries:          []model.ModelEntry{{Model: "grok-imagine-image"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	var refreshRequests atomic.Int32
	refreshClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		refreshRequests.Add(1)
		record("refresh")
		if req.URL.String() != xaiauth.TokenURL {
			t.Errorf("refresh URL=%s", req.URL)
		}
		if err := req.ParseForm(); err != nil || req.Form.Get("refresh_token") != "refresh-image-token" {
			t.Errorf("refresh form=%v err=%v", req.Form, err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(
				`{"access_token":"refreshed-image-token","refresh_token":"refreshed-image-refresh","expires_in":3600}`,
			)),
			Request: req,
		}, nil
	})}
	srv.xaiCredentials.clientFor = func(*model.Config) *http.Client { return refreshClient }

	req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", created.ID), map[string]any{
		"generation_api": imageGenerationAPIImages,
		"model":          "grok-imagine-image", "prompt": "A white cat",
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}
	srv.HandleChannelImageGeneration(c)

	response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := response.Data["success"].(bool); w.Code != http.StatusOK || !success {
		t.Fatalf("image generation after refresh failed: status=%d response=%v", w.Code, response.Data)
	}
	if upstreamRequests.Load() != 2 || refreshRequests.Load() != 1 {
		t.Fatalf("upstream=%d refresh=%d, want 2/1", upstreamRequests.Load(), refreshRequests.Load())
	}
	if !reflect.DeepEqual(order, []string{"test-current", "refresh", "test-refreshed"}) {
		t.Fatalf("request order=%v", order)
	}
	persisted, err := srv.store.GetConfig(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	refreshed, err := xaiauth.ParseCredential([]byte(persisted.OAuthCredential))
	if err != nil || refreshed.AccessToken != "refreshed-image-token" || refreshed.RefreshToken != "refreshed-image-refresh" {
		t.Fatalf("persisted refreshed credential=%v err=%v", refreshed, err)
	}
}

func TestHandleChannelImageGeneration_ClientCancellationDoesNotCooldown(t *testing.T) {
	t.Parallel()
	requestStarted := make(chan struct{})
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(requestStarted)
		<-r.Context().Done()
	}))
	defer upstream.Close()
	var fallbackCalls atomic.Int32
	fallback := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbackCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"aW1hZ2U="}]}`)
	}))
	defer fallback.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()
	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name: "cancelled-openai-images-admin-test",
		URLs: model.ChannelURLs{
			{URL: upstream.URL, Protocols: []string{util.ProtocolOpenAI}},
			{URL: fallback.URL, Protocols: []string{util.ProtocolOpenAI}},
		},
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-image-1"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-image-test"},
		{ChannelID: created.ID, KeyIndex: 1, APIKey: "sk-image-spare"},
	}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}
	// 已探索的备用 URL 排在未探索的主 URL 之后，保证首跳命中主 URL。
	srv.urlSelector.RecordLatency(created.ID, fallback.URL, time.Millisecond)

	requestContext, cancel := context.WithCancel(context.Background())
	req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", created.ID), map[string]any{
		"generation_api": imageGenerationAPIImages,
		"model":          "gpt-image-1",
		"prompt":         "A white cat",
	}).WithContext(requestContext)
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}
	done := make(chan struct{})
	go func() {
		srv.HandleChannelImageGeneration(c)
		close(done)
	}()

	select {
	case <-requestStarted:
		cancel()
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("image request did not reach upstream")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled image request did not finish")
	}

	response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if response.Data["status_code"] != float64(util.StatusClientClosedRequest) {
		t.Fatalf("status_code=%v, want %d", response.Data["status_code"], util.StatusClientClosedRequest)
	}
	if response.Data["cooldown_action"] != "client_error_no_cooldown" {
		t.Fatalf("cooldown_action=%v", response.Data["cooldown_action"])
	}
	if fallbackCalls.Load() != 0 {
		t.Fatalf("cancelled request fell back to another URL %d times", fallbackCalls.Load())
	}
}

func TestHandleChannelImageGeneration_ClassifiesHTTP200StructuredError(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"error":{"type":"1308","message":"已达到 5 小时的使用上限。您的限额将在 2099-12-09 18:08:11 重置。"}}`)
	}))
	defer upstream.Close()
	var fallbackCalls atomic.Int32
	fallback := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbackCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"b64_json":"aW1hZ2U="}]}`)
	}))
	defer fallback.Close()

	srv := newInMemoryServer(t)
	srv.client = upstream.Client()
	ctx := context.Background()
	created, err := srv.store.CreateConfig(ctx, &model.Config{
		Name: "soft-error-openai-images-admin-test",
		URLs: model.ChannelURLs{
			{URL: upstream.URL, Protocols: []string{util.ProtocolOpenAI}},
			{URL: fallback.URL, Protocols: []string{util.ProtocolOpenAI}},
		},
		Priority:              1,
		ProtocolTransformMode: model.ProtocolTransformModeUpstream,
		ModelEntries:          []model.ModelEntry{{Model: "gpt-image-1"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}
	if err := srv.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-image-test"},
		{ChannelID: created.ID, KeyIndex: 1, APIKey: "sk-image-spare"},
	}); err != nil {
		t.Fatalf("CreateAPIKeysBatch failed: %v", err)
	}
	// 已探索的备用 URL 排在未探索的主 URL 之后，保证首跳命中主 URL。
	srv.urlSelector.RecordLatency(created.ID, fallback.URL, time.Millisecond)

	req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", created.ID), map[string]any{
		"generation_api": imageGenerationAPIImages,
		"model":          "gpt-image-1",
		"prompt":         "A white cat",
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", created.ID)}}
	srv.HandleChannelImageGeneration(c)

	response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if success, _ := response.Data["success"].(bool); success {
		t.Fatalf("structured error unexpectedly succeeded: %v", response.Data)
	}
	if _, ok := response.Data["api_error"].(map[string]any); !ok {
		t.Fatalf("structured error missing api_error: %v", response.Data)
	}
	if response.Data["cooldown_action"] != "key_cooldown_applied" {
		t.Fatalf("cooldown_action=%v, want key_cooldown_applied", response.Data["cooldown_action"])
	}
	if fallbackCalls.Load() != 0 {
		t.Fatalf("key-scoped structured error fell back to another URL %d times", fallbackCalls.Load())
	}
}

// TestDownstreamEndpointPath 锁住渠道基础 URL 带子路径时的端点还原：协议族谓词
// 判定的是下游端点，拿上游完整路径去判定会让 ZCode 这类渠道的指纹路径整体失效。
func TestDownstreamEndpointPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		fullURL string
		baseURL string
		want    string
	}{
		{
			name:    "zcode base url carries a sub path",
			fullURL: "https://zcode.z.ai/api/v1/ultra-zai/anthropic/v1/messages?beta=true",
			baseURL: "https://zcode.z.ai/api/v1/ultra-zai/anthropic",
			want:    "/v1/messages",
		},
		{
			name:    "plain base url",
			fullURL: "https://api.anthropic.com/v1/messages?beta=true",
			baseURL: "https://api.anthropic.com",
			want:    "/v1/messages",
		},
		{
			name:    "base url with trailing slash",
			fullURL: "https://gw.example.test/claude/v1/messages",
			baseURL: "https://gw.example.test/claude/",
			want:    "/v1/messages",
		},
		{
			name:    "xai base url already ends with /v1",
			fullURL: "https://cli-chat-proxy.grok.com/v1/v1/responses",
			baseURL: "https://cli-chat-proxy.grok.com/v1",
			want:    "/v1/responses",
		},
		{
			name:    "exact url is the endpoint itself",
			fullURL: "https://chatgpt.com/backend-api/codex/responses",
			baseURL: "https://chatgpt.com/backend-api/codex/responses#",
			want:    "/backend-api/codex/responses",
		},
		{
			name:    "base url path is not a prefix",
			fullURL: "https://api.example.test/v1/messages",
			baseURL: "https://other.example.test/mismatch",
			want:    "/v1/messages",
		},
		{
			name:    "base path /v1 does not steal /v1beta",
			fullURL: "https://host.example.test/v1beta/models/x:generateContent",
			baseURL: "https://host.example.test/v1",
			want:    "/v1beta/models/x:generateContent",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := downstreamEndpointPath(test.fullURL, test.baseURL); got != test.want {
				t.Fatalf("downstreamEndpointPath(%q, %q) = %q, want %q",
					test.fullURL, test.baseURL, got, test.want)
			}
		})
	}
}

// 管理测试与代理链路必须发出同一套上游契约，思考后缀在两边都要落进请求体。
func TestBuildTestUpstreamRequestPlanAppliesThinkingSuffix(t *testing.T) {
	t.Parallel()
	srv := newTestServer(&Server{})
	cfg := &model.Config{
		ID: 11, Name: "codex-test", AuthType: model.AuthTypeAPIKey,
		URLs:         model.ChannelURLs{{URL: "https://upstream.example.com", Protocols: []string{util.ProtocolCodex}}},
		ModelEntries: []model.ModelEntry{{Model: "gpt-5.6-luna"}},
	}
	testReq := &testutil.TestChannelRequest{
		Model: "gpt-5.6-luna", Content: "hello", ClientProtocol: util.ProtocolCodex,
	}

	_, plan, err := srv.buildTestUpstreamRequestPlan(
		context.Background(), cfg, "sk-test", testReq, "gpt-5.6-luna(max)",
		util.ProtocolCodex, util.ProtocolCodex, "https://upstream.example.com",
	)
	if err != nil {
		t.Fatalf("buildTestUpstreamRequestPlan: %v", err)
	}
	if effort := gjson.GetBytes(plan.requestBody, "reasoning.effort").String(); effort != "max" {
		t.Fatalf("reasoning.effort=%q, want max. body=%s", effort, plan.requestBody)
	}
}

/**
 * @brief 验证管理测试的关闭选项经过模板、协议转换和提供商处理后仍在出站请求中生效。
 * @param t 测试上下文。
 */
func TestChannelTestThinkingOffOnWire(t *testing.T) {
	srv := newTestServer(&Server{})
	cfg := &model.Config{AuthType: model.AuthTypeAPIKey}
	for _, tc := range []struct {
		upstream, target, path, want string
	}{
		{"openai", "gpt-5.6-sol", "reasoning_effort", "none"},
		{"openai", "Qwen/Qwen3.6-Plus", "enable_thinking", "false"},
		{"openai", "deepseek-ai/DeepSeek-V4-Pro", "thinking.type", "disabled"},
		{"openai", "glm-5.2", "thinking.type", "disabled"},
		{"openai", "kimi-k2.6", "thinking.type", "disabled"},
		{"openai", "doubao-seed-2-0-pro-260215", "thinking.type", "disabled"},
		{"openai", "MiniMax-M3", "thinking.type", "disabled"},
		{"openai", "mimo-v2.6-pro", "thinking.type", "disabled"},
		{"openai", "hy4-flash", "thinking.type", "disabled"},
		{"openai", "glm-5.3-flash", "reasoning_effort", "low"},
		{"openai", "kimi-k3", "reasoning_effort", "low"},
		{"openai", "MiniMax-M4", "reasoning_effort", "low"},
		{"openai", "qwen30-custom", "reasoning_effort", "none"},
		{"openai", "qwen3-235b-a22b-thinking-2507", "reasoning_effort", "none"},
		{"codex", "qwen3.6-plus", "reasoning.effort", "none"},
		{"codex", "gpt-5.6-sol", "reasoning.effort", "none"},
		{"anthropic", "claude-opus-5", "thinking.type", "disabled"},
		{"anthropic", "claude-haiku-5-5", "thinking.type", "disabled"},
		{"gemini", "gemini-2.5-flash", geminiThinkingBudgetPath, "0"},
		{"gemini", "gemini-2.5-pro", geminiThinkingBudgetPath, "128"},
		{"gemini", "gemini-3-flash-preview", geminiThinkingLevelPath, "minimal"},
	} {
		for _, client := range []string{"anthropic", "openai", "codex", "gemini"} {
			t.Run(client+"/"+tc.upstream+"/"+tc.target, func(t *testing.T) {
				testReq := &testutil.TestChannelRequest{
					Model: tc.target, ClientProtocol: client, Content: "hello", ThinkingEffort: "none",
				}
				req, _, cancel, err := srv.buildTestUpstreamRequestForProtocol(t.Context(), cfg, "sk-test",
					testReq, "alias", client, tc.upstream, "https://upstream.example.com")
				if err != nil {
					t.Fatal(err)
				}
				defer cancel()
				body, err := readTestUpstreamRequestBody(req)
				_ = req.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				wire := gjson.ParseBytes(body)
				if got := wire.Get(tc.path); got.String() != tc.want {
					t.Fatalf("%s=%s, want %s: %s", tc.path, got.Raw, tc.want, body)
				}
				if tc.upstream == "openai" {
					if wire.Get("reasoning_effort").Exists() != (tc.path == "reasoning_effort") ||
						wire.Get("thinking").Exists() != (tc.path == "thinking.type") ||
						wire.Get("enable_thinking").Exists() != (tc.path == "enable_thinking") ||
						tc.path == "enable_thinking" && wire.Get(tc.path).Type != gjson.False {
						t.Fatalf("unexpected Chat thinking parameters: %s", body)
					}
				}
				if tc.upstream == "gemini" {
					level, budget := wire.Get(geminiThinkingLevelPath), wire.Get(geminiThinkingBudgetPath)
					if level.Exists() == budget.Exists() || budget.Exists() && budget.Type != gjson.Number ||
						wire.Get("generationConfig.thinkingConfig.includeThoughts").Bool() {
						t.Fatalf("unexpected Gemini thinking settings: %s", body)
					}
				}
			})
		}
	}
}

/**
 * @brief 验证模型重定向、服务商开关、显式后缀及渠道改写的优先级。
 * @param t 测试上下文。
 */
func TestChannelTestChatThinkingOverrides(t *testing.T) {
	srv := newTestServer(&Server{})
	for _, tc := range []struct {
		host, target, requested, effort string
		rules                           []model.CustomBodyRule
		want                            map[string]any
	}{
		{"dashscope.aliyuncs.com", "deepseek-v4-pro", "alias", "none", nil, map[string]any{"enable_thinking": false}},
		{"ws.cn-beijing.maas.aliyuncs.com", "glm-5.2", "alias", "none", nil, map[string]any{"enable_thinking": false}},
		{"dashscope-intl.aliyuncs.com", "kimi-k3.1-pro", "alias", "none", nil, map[string]any{"enable_thinking": false}},
		{"dashscope.aliyuncs.com", "kimi-k3", "alias", "none", nil, map[string]any{"enable_thinking": false}},
		{"dashscope.aliyuncs.com", "kimi/kimi-k3", "alias", "none", nil, map[string]any{"reasoning_effort": "low"}},
		{"dashscope.aliyuncs.com", "kimi/kimi-k3.1-pro", "alias", "none", nil, map[string]any{"reasoning_effort": "low"}},
		{"dashscope.aliyuncs.com", "qwen3.7-max-preview", "alias", "none", nil, map[string]any{}},
		{"dashscope.aliyuncs.com", "qwen3.8-2.4t-a95b", "alias", "none", nil, map[string]any{}},
		{"api.moonshot.cn", "kimi-k3.1-pro", "alias", "none", nil, map[string]any{"reasoning_effort": "low"}},
		{"api.siliconflow.cn", "Pro/deepseek-ai/DeepSeek-V4-Flash", "alias", "none", nil, map[string]any{"enable_thinking": false}},
		{"openrouter.ai", "qwen/qwen3.6-plus", "alias", "none", nil, map[string]any{"reasoning": map[string]any{"effort": "none"}}},
		{"openrouter.ai", "moonshotai/kimi-k3", "alias", "none", nil, map[string]any{"reasoning": map[string]any{"effort": "low"}}},
		{"example.com", "qwen-plus", "alias(high)", "none", nil, map[string]any{"reasoning_effort": "high"}},
		{"example.com", "qwen-plus", "alias(none)", "high", nil, map[string]any{"enable_thinking": false}},
		{"example.com", "deepseek-flash", "alias(0)", "high", nil, map[string]any{"thinking": map[string]any{"type": "disabled"}}},
		{"example.com", "kimi-k2.7-code", "alias", "none", nil, map[string]any{}},
		{"example.com", "qwen-plus", "alias", "", nil, map[string]any{}},
		{"example.com", "qwen-plus", "alias", "none", []model.CustomBodyRule{
			{Action: model.RuleActionRemove, Path: "enable_thinking"},
			{Action: model.RuleActionOverride, Path: "chat_template_kwargs.enable_thinking", Value: json.RawMessage("false")},
		}, map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}}},
	} {
		t.Run(tc.host+"/"+tc.target+"/"+tc.requested, func(t *testing.T) {
			cfg := &model.Config{AuthType: model.AuthTypeAPIKey, CustomRequestRules: &model.CustomRequestRules{Body: tc.rules}}
			testReq := &testutil.TestChannelRequest{Model: tc.target, Content: "hello", ThinkingEffort: tc.effort}
			req, plan, cancel, err := srv.buildTestUpstreamRequestForProtocol(t.Context(), cfg, "sk-test",
				testReq, tc.requested, "openai", "openai", "https://"+tc.host)
			if err != nil {
				t.Fatal(err)
			}
			defer cancel()
			defer func() { _ = req.Body.Close() }()
			var payload map[string]any
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			got := map[string]any{}
			for _, key := range []string{"reasoning_effort", "reasoning", "thinking", "enable_thinking", "chat_template_kwargs"} {
				if value, ok := payload[key]; ok {
					got[key] = value
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("thinking fields = %v, want %v", got, tc.want)
			}
			if tc.effort == "high" && testRequestThinkingEffort(testReq, plan) != "none" {
				t.Fatal("explicit off suffix lost from test result")
			}
		})
	}
}

/**
 * @brief 管理测试的内置搜索切到 Gemini 后，应按搜索模型能力处理关闭选项。
 * @param t 测试上下文。
 */
func TestChannelTestAntigravitySearchThinkingOff(t *testing.T) {
	srv := newTestServer(&Server{})
	cfg := &model.Config{AuthType: model.AuthTypeAntigravityOAuth, AntigravityProjectID: "test-project"}
	for _, client := range []string{"codex", "gemini"} {
		t.Run(client, func(t *testing.T) {
			testReq := &testutil.TestChannelRequest{
				Model: "claude-sonnet-4-6", ClientProtocol: client, Content: "hello", ThinkingEffort: "none", BuiltinSearch: true,
			}
			_, aicode, err := srv.buildTestUpstreamRequestPlan(t.Context(), cfg, "test-token", testReq, testReq.Model,
				client, util.ProtocolGemini, antigravityauth.AICodeAPIBaseURL)
			if err != nil {
				t.Fatal(err)
			}
			if sent := gjson.GetBytes(aicode.requestBody, "model").Str; sent != antigravityWebSearchFallbackModel || aicode.actualModel != sent {
				t.Fatalf("AICode search sent %q, recorded %q", sent, aicode.actualModel)
			}
			_, plan, err := srv.buildTestUpstreamRequestPlan(t.Context(), cfg, "test-token", testReq, testReq.Model,
				client, util.ProtocolGemini, antigravityAdminPrimaryURL)
			if err != nil {
				t.Fatal(err)
			}
			wire := gjson.ParseBytes(plan.requestBody)
			thinking := wire.Get("request.generationConfig.thinkingConfig")
			if wire.Get("model").Str != antigravityWebSearchFallbackModel || thinking.Get("thinkingLevel").Str != "LOW" || thinking.Get("thinkingBudget").Exists() {
				t.Fatalf("unexpected search request: %s", plan.requestBody)
			}
		})
	}
}

/**
 * @brief 验证跨协议转到 Codex 时显式模型后缀优先于测试表单的关闭选项。
 * @param t 测试上下文。
 */
func TestBuildTestUpstreamRequestPlanKeepsThinkingSuffixAcrossCodexTransform(t *testing.T) {
	t.Parallel()
	srv := newTestServer(&Server{})
	cfg := &model.Config{
		ID: 12, Name: "codex-transform-test", AuthType: model.AuthTypeAPIKey,
		URLs:         model.ChannelURLs{{URL: "https://upstream.example.com", Protocols: []string{util.ProtocolCodex}}},
		ModelEntries: []model.ModelEntry{{Model: "claude-opus-4-6"}},
	}
	testReq := &testutil.TestChannelRequest{
		Model: "claude-opus-4-6", Content: "hello", ClientProtocol: util.ProtocolAnthropic, ThinkingEffort: "none",
	}

	_, plan, err := srv.buildTestUpstreamRequestPlan(
		context.Background(), cfg, "sk-test", testReq, "claude-opus-4-6(high)",
		util.ProtocolAnthropic, util.ProtocolCodex, "https://upstream.example.com",
	)
	if err != nil {
		t.Fatalf("buildTestUpstreamRequestPlan: %v", err)
	}
	if effort := gjson.GetBytes(plan.requestBody, "reasoning.effort").String(); effort != "high" {
		t.Fatalf("reasoning.effort=%q, want high. body=%s", effort, plan.requestBody)
	}
}

/**
 * @brief 验证管理测试与普通代理一致，按实际 Claude 模型选择手动或自适应思考。
 * @param t 测试上下文。
 */
func TestBuildTestUpstreamRequestPlanUsesClaudeThinkingCapabilities(t *testing.T) {
	srv := newTestServer(&Server{})
	for _, tc := range []struct {
		client, model, suffix, option, mode, effort string
		budget                                      int64
	}{
		{client: util.ProtocolAnthropic, model: "claude-sonnet-4-5", suffix: "high", mode: "enabled", budget: 4095},
		{client: util.ProtocolAnthropic, model: "claude-sonnet-4-5", option: "high", mode: "enabled", budget: 4095},
		{client: util.ProtocolAnthropic, model: "claude-sonnet-4-5", suffix: "auto"},
		{client: util.ProtocolAnthropic, model: "claude-opus-4-7", suffix: "xhigh", mode: "adaptive", effort: "xhigh"},
		{client: util.ProtocolAnthropic, model: "claude-opus-4-7", option: "xhigh", mode: "adaptive", effort: "xhigh"},
		{client: util.ProtocolGemini, model: "claude-opus-4-7", suffix: "xhigh", mode: "adaptive", effort: "xhigh"},
		{client: util.ProtocolGemini, model: "claude-opus-4-7", option: "xhigh", mode: "adaptive", effort: "xhigh"},
	} {
		t.Run(tc.client+"/"+tc.model+"/suffix="+tc.suffix+"/option="+tc.option, func(t *testing.T) {
			cfg := &model.Config{Name: "claude", AuthType: model.AuthTypeAPIKey}
			testReq := &testutil.TestChannelRequest{
				Model: tc.model, ClientProtocol: tc.client, Content: "hello", MaxTokens: 4096, ThinkingEffort: tc.option,
			}
			requestedModel := "latest"
			if tc.suffix != "" {
				requestedModel += "(" + tc.suffix + ")"
			}
			built, plan, err := srv.buildTestUpstreamRequestPlan(context.Background(), cfg, "sk-test", testReq,
				requestedModel, tc.client, util.ProtocolAnthropic, "https://api.anthropic.com")
			if err != nil {
				t.Fatal(err)
			}
			req, cancel, err := srv.newTestUpstreamRequest(context.Background(), built, testReq, plan)
			if err != nil {
				t.Fatal(err)
			}
			defer cancel()
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatal(err)
			}
			wire := gjson.ParseBytes(body)
			if wire.Get("thinking.type").Str != tc.mode || wire.Get("thinking.budget_tokens").Int() != tc.budget ||
				wire.Get("output_config.effort").Str != tc.effort {
				t.Fatalf("wrong Claude thinking mode or effort: %s", body)
			}
		})
	}
}

/**
 * @brief 验证管理检测在跨协议转换后保留按实际 5.2/5.6 模型应用的 xhigh/max 后缀。
 * @param t 当前测试上下文。
 */
func TestBuildTestUpstreamRequestPlanAdaptiveOnlyPreservesThinkingSuffix(t *testing.T) {
	srv := newTestServer(&Server{})
	for _, modelName := range []string{"claude-fable-5-2", "claude-mythos-5-2", "claude-opus-5-6", "claude-sonnet-5-6"} {
		for _, client := range []string{util.ProtocolOpenAI, util.ProtocolCodex} {
			for _, effort := range []string{"xhigh", "max"} {
				t.Run(modelName+"/"+client+"/"+effort, func(t *testing.T) {
					cfg := &model.Config{ID: 12, Name: "claude52", AuthType: model.AuthTypeAPIKey,
						URLs:         model.ChannelURLs{{URL: "https://upstream.example.com", Protocols: []string{util.ProtocolAnthropic}}},
						ModelEntries: []model.ModelEntry{{Model: "gpt-5.5", RedirectModel: modelName}}}
					testReq := &testutil.TestChannelRequest{Model: modelName, Content: "hello", ClientProtocol: client}
					_, plan, err := srv.buildTestUpstreamRequestPlan(context.Background(), cfg, "sk-test", testReq,
						"gpt-5.5("+effort+")", client, util.ProtocolAnthropic, "https://upstream.example.com")
					if err != nil {
						t.Fatal(err)
					}
					if got := gjson.GetBytes(plan.requestBody, "output_config.effort").String(); got != effort {
						t.Fatalf("effort=%q, want %q: %s", got, effort, plan.requestBody)
					}
					if gjson.GetBytes(plan.requestBody, "thinking.type").String() != "adaptive" || gjson.GetBytes(plan.requestBody, "thinking.budget_tokens").Exists() {
						t.Fatalf("unsupported manual thinking survived: %s", plan.requestBody)
					}
				})
			}
		}
	}
}

/**
 * @brief 验证管理测试转到 Sonnet/Haiku 5.5 后保留 none 后缀的最低思考模式。
 * @param t 当前测试上下文。
 */
func TestBuildTestUpstreamRequestPlanClaude55MinimumThinking(t *testing.T) {
	srv := newTestServer(&Server{})
	for _, modelName := range []string{"claude-sonnet-5-5", "claude-haiku-5-5"} {
		for _, client := range []string{util.ProtocolAnthropic, util.ProtocolOpenAI, util.ProtocolCodex} {
			t.Run(modelName+"/"+client, func(t *testing.T) {
				cfg := &model.Config{ID: 12, Name: "claude55", AuthType: model.AuthTypeAPIKey,
					URLs:         model.ChannelURLs{{URL: "https://upstream.example.com", Protocols: []string{util.ProtocolAnthropic}}},
					ModelEntries: []model.ModelEntry{{Model: "gpt-5.5", RedirectModel: modelName}}}
				testReq := &testutil.TestChannelRequest{Model: modelName, Content: "hello", ClientProtocol: client}
				_, plan, err := srv.buildTestUpstreamRequestPlan(context.Background(), cfg, "sk-test", testReq,
					"gpt-5.5(none)", client, util.ProtocolAnthropic, "https://upstream.example.com")
				if err != nil {
					t.Fatal(err)
				}
				wantMode := "disabled"
				if modelName == "claude-sonnet-5-5" {
					wantMode = "between_tools"
				}
				if gjson.GetBytes(plan.requestBody, "thinking.type").String() != wantMode || gjson.GetBytes(plan.requestBody, "thinking.budget_tokens").Exists() {
					t.Fatalf("minimum thinking mode lost: %s", plan.requestBody)
				}
			})
		}
	}
}

func TestChannelTestLogIdentityStripsThinkingSuffix(t *testing.T) {
	t.Parallel()

	logModel, effort := channelTestLogIdentity("gpt-5.6-luna(max)", "low")
	if logModel != "gpt-5.6-luna" {
		t.Fatalf("log model=%q, want gpt-5.6-luna", logModel)
	}
	if effort != "max" {
		t.Fatalf("thinking effort=%q, want max from suffix not fallback", effort)
	}
}

/**
 * @brief 管理检测的本地体验拒绝不占 RPM，后台等待容量时后续付费检测仍可立即发送。
 * @param t 测试上下文。
 */
func TestAdminZAIPlanRPMBoundary(t *testing.T) {
	for _, exact := range []bool{false, true} {
		for _, wait := range []bool{false, true} {
			t.Run(fmt.Sprintf("wait=%v/exact=%t", wait, exact), func(t *testing.T) {
				srv := newInMemoryServer(t)
				var clockOffset atomic.Int64
				srv.channelRPMLimiter = newRPMLimiter(func() time.Time {
					return time.Now().Add(time.Duration(clockOffset.Load()))
				})
				var inference atomic.Int32
				srv.client = &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
					var body string
					switch r.URL.Path {
					case "/api/biz/subscription/list":
						body = `{"code":0,"data":[{"status":"VALID"}]}`
					case "/api/v1/zcode-plan/billing/balance":
						body = `{"code":0,"data":{"plans":[],"balances":[]}}`
					case "/v1/messages", "/relay/messages":
						inference.Add(1)
						body = `{"id":"paid","type":"message","role":"assistant","model":"GLM-5.3","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
					default:
						t.Errorf("unexpected endpoint: %s", r.URL.Path)
						return nil, fmt.Errorf("unexpected endpoint: %s", r.URL.Path)
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})}
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				target := "https://paid.test"
				if exact {
					target += "/relay/messages"
				}
				cfg, err := srv.store.CreateConfig(ctx, &model.Config{
					Name: "trial rpm", AuthType: model.AuthTypeZAIOAuth,
					OAuthCredential: `{"api_key":"key.secret","jwt_token":"jwt"}`, Enabled: true,
					RPMLimit: 1, MaxConcurrency: 1,
					URLs:         model.ChannelURLs{{URL: target, Exact: exact, Protocols: []string{"anthropic"}}},
					ModelEntries: []model.ModelEntry{{Model: "GLM-5.3"}, {Model: "GLM-5.3-Trial"}},
				})
				if err != nil {
					t.Fatal(err)
				}
				request := &testutil.TestChannelRequest{Model: "GLM-5.3-Trial", Content: "hello", ClientProtocol: "anthropic", WaitForCapacity: wait}
				first := srv.executeChannelTestWithCooldown(ctx, cfg, cooldown.NoKeyIndex, "key.secret", request, true)
				status, _ := getResultInt(first["status_code"])
				if first["success"] != false || status != http.StatusBadRequest || inference.Load() != 0 {
					t.Fatalf("local trial rejection: result=%+v calls=%d", first, inference.Load())
				}
				request.Model = "GLM-5.3"
				second := srv.executeChannelTestWithCooldown(ctx, cfg, cooldown.NoKeyIndex, "key.secret", request, true)
				if second["success"] != true || inference.Load() != 1 {
					t.Fatalf("local rejection blocked paid test: result=%+v calls=%d", second, inference.Load())
				}
				if wait {
					// 排队约 150ms 后 RPM 窗口到期，超过 50ms 的协议超时仍应能成功发送。
					clockOffset.Store(int64(time.Minute - 150*time.Millisecond))
					srv.protocolTimeouts = map[string]protocolTimeoutConfig{"anthropic": {NonStreamTimeout: 50 * time.Millisecond}}
					third := srv.executeChannelTestWithCooldown(ctx, cfg, cooldown.NoKeyIndex, "key.secret", request, true)
					if third["success"] != true || inference.Load() != 2 {
						t.Fatalf("capacity wait consumed upstream timeout: result=%+v calls=%d", third, inference.Load())
					}
				}
			})
		}
	}
}

/**
 * @brief 后台体验检测在响应头后超时时停止回放，付费请求仍可使用已释放的并发槽。
 * @param t 测试上下文。
 */
func TestAdminZAIPlanResponseTimeoutDoesNotReplayPaid(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusTooManyRequests} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var trialCalls, paidCalls atomic.Int32
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/biz/subscription/list":
					_, _ = io.WriteString(w, `{"code":0,"data":[{"status":"VALID"}]}`)
				case "/api/v1/zcode-plan/billing/balance":
					_, _ = io.WriteString(w, `{"code":0,"data":{"plans":[{"plan_id":"trial","status":"active"}],"balances":[{"plan_id":"trial","show_name":"GLM-5.3","remaining_units":10}]}}`)
				case "/api/v1/zcode-plan/anthropic/v1/messages":
					trialCalls.Add(1)
					w.WriteHeader(status)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				case "/v1/messages":
					paidCalls.Add(1)
					_, _ = io.WriteString(w, `{"id":"paid","type":"message","role":"assistant","model":"GLM-5.3","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
				default:
					t.Errorf("unexpected endpoint: %s", r.URL.Path)
				}
			}))
			env := setupProxyTestEnv(t, []testChannel{{name: "response timeout", upstreamProtocol: "anthropic", models: "GLM-5.3", authType: model.AuthTypeZAIOAuth, oauthCredential: `{"api_key":"key.secret","jwt_token":"jwt"}`}}, map[int]string{0: upstream.URL})
			env.server.zaiService.OAuthBaseURL = upstream.URL + "/api/v1"
			env.server.zaiService.BizBaseURL = upstream.URL
			env.server.protocolTimeouts = map[string]protocolTimeoutConfig{"anthropic": {NonStreamTimeout: 50 * time.Millisecond}}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			configs, err := env.store.ListConfigs(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cfg := configs[0]
			cfg.MaxConcurrency = 1
			request := &testutil.TestChannelRequest{Model: "GLM-5.3", Content: "hello", ClientProtocol: "anthropic", WaitForCapacity: true}
			first := env.server.executeChannelTestWithCooldown(ctx, cfg, cooldown.NoKeyIndex, "key.secret", request, false)
			gotStatus, _ := getResultInt(first["status_code"])
			if first["success"] != false || gotStatus != http.StatusGatewayTimeout || trialCalls.Load() != 1 || paidCalls.Load() != 0 {
				t.Fatalf("timed-out trial replayed: result=%+v trial=%d paid=%d", first, trialCalls.Load(), paidCalls.Load())
			}
			cfg.OAuthCredential = `{"api_key":"key.secret"}`
			second := env.server.executeChannelTestWithCooldown(ctx, cfg, cooldown.NoKeyIndex, "key.secret", request, false)
			if second["success"] != true || paidCalls.Load() != 1 {
				t.Fatalf("timed-out response leaked capacity: result=%+v paid=%d", second, paidCalls.Load())
			}
		})
	}
}

/**
 * @brief 普通检测共享原预算，容量等待批任务在取得容量后发送，各次尝试使用独立预算。
 * @param t 测试上下文。
 */
func TestAdminZAIBusyTimeoutOwnership(t *testing.T) {
	for _, wait := range []bool{false, true} {
		t.Run(fmt.Sprintf("wait=%t", wait), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env, configs := newZAIStartHarness(t)
				cfg := configs[0]
				cfg.MaxConcurrency = 1
				env.server.protocolTimeouts = map[string]protocolTimeoutConfig{"anthropic": {NonStreamTimeout: 250 * time.Millisecond}}
				control := env.server.client
				var calls atomic.Int32
				var capacityReleased atomic.Bool
				env.server.client = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if !strings.HasSuffix(req.URL.Path, "/messages") {
						return control.Do(req)
					}
					n := calls.Add(1)
					// 从真实发送边界验证容量等待，不依赖内部计时 context 的表示。
					if wait && !capacityReleased.Load() {
						t.Error("request sent before capacity was released")
					}
					if n == 1 {
						return zaiStartTestResponse(req, 429, `{"code":3009,"msg":"busy"}`), nil
					}
					return zaiStartTestResponse(req, 200, `{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`), nil
				})}
				if wait {
					release, err := env.server.reserveUpstreamRequest(cfg)
					if err != nil {
						t.Fatal(err)
					}
					defer release()
					timer := time.AfterFunc(80*time.Millisecond, func() { capacityReleased.Store(true); release() })
					defer timer.Stop()
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				request := &testutil.TestChannelRequest{Model: "GLM-5.3-Flash-Trial", Content: "hello", ClientProtocol: "anthropic", WaitForCapacity: wait}
				result := env.server.executeChannelTestWithCooldown(ctx, cfg, cooldown.NoKeyIndex, "key-a.secret", request, false)
				if wait {
					if result["success"] != true || calls.Load() != 2 {
						t.Fatalf("independent timer success=%v calls=%d error=%v", result["success"], calls.Load(), result["error"])
					}
				} else if result["success"] != false || calls.Load() != 1 {
					t.Fatalf("shared budget success=%v calls=%d", result["success"], calls.Load())
				}
			})
		})
	}
}

/**
 * @brief 付费管理入口在最终化后仍请求明文响应，并返回脱敏的实际出站头。
 * @param t 测试上下文。
 */
func TestAdminZAIPaidFinalHeaders(t *testing.T) {
	for _, entry := range []string{"test", "wait", "chat"} {
		t.Run(entry, func(t *testing.T) {
			srv := newInMemoryServer(t)
			cfg, err := srv.store.CreateConfig(context.Background(), &model.Config{
				Name: "paid headers", AuthType: model.AuthTypeZAIOAuth, OAuthCredential: `{"api_key":"key.secret"}`, Enabled: true,
				URLs:               model.ChannelURLs{{URL: "https://paid.invalid", Protocols: []string{"anthropic"}}},
				ModelEntries:       []model.ModelEntry{{Model: "GLM-5.3"}},
				CustomRequestRules: &model.CustomRequestRules{Headers: []model.CustomHeaderRule{{Action: model.RuleActionOverride, Name: "Accept-Encoding", Value: "gzip"}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			var actual http.Header
			srv.client = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				actual = req.Header.Clone()
				body := []byte(`{"id":"m","type":"message","role":"assistant","model":"GLM-5.3","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
				headers := http.Header{"Content-Type": {"application/json"}}
				// 按协商结果返回合法压缩响应，复现旧请求头被覆盖后的解析失败。
				if strings.Contains(anthropicHeaderValue(actual, "Accept-Encoding"), "gzip") {
					var compressed bytes.Buffer
					writer := gzip.NewWriter(&compressed)
					if _, err := writer.Write(body); err != nil {
						t.Fatal(err)
					}
					if err := writer.Close(); err != nil {
						t.Fatal(err)
					}
					body = compressed.Bytes()
					headers.Set("Content-Encoding", "gzip")
				}
				return &http.Response{StatusCode: 200, Header: headers, Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
			})}
			if entry == "chat" {
				req := newRequest(http.MethodPost, "/admin/channels/"+strconv.FormatInt(cfg.ID, 10)+"/chat", strings.NewReader(`{"model":"GLM-5.3","content":"hello","client_protocol":"anthropic"}`))
				req.Header.Set("Content-Type", "application/json")
				c, response := newTestContext(t, req)
				c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(cfg.ID, 10)}}
				srv.HandleChannelChat(c)
				var content strings.Builder
				for body := response.Body.Bytes(); len(body) > 0; {
					end := firstSSEEventEnd(body)
					if end < 0 {
						t.Fatalf("incomplete chat event: %s", body)
					}
					_, data := parseSSEEventChunk(body[:end])
					if message := gjson.GetBytes(data, "error"); message.Exists() {
						t.Fatalf("chat error: %s", data)
					}
					content.WriteString(gjson.GetBytes(data, "delta").String())
					body = body[end:]
				}
				if content.String() != "ok" {
					t.Fatalf("chat content=%q response=%s", content.String(), response.Body.String())
				}
			} else {
				result := srv.executeChannelTestWithCooldown(context.Background(), cfg, cooldown.NoKeyIndex, "key.secret", &testutil.TestChannelRequest{
					Model: "GLM-5.3", Content: "hello", ClientProtocol: "anthropic", WaitForCapacity: entry == "wait",
				}, false)
				if result["success"] != true {
					t.Fatalf("paid detection failed: %v", result)
				}
				if want := maskSensitiveHeaderMap(flattenHeader(actual)); !reflect.DeepEqual(result["upstream_request_headers"], want) {
					t.Fatalf("reported headers=%v want=%v", result["upstream_request_headers"], want)
				}
			}
			if got := anthropicHeaderValue(actual, "Accept-Encoding"); got != "identity" {
				t.Fatalf("paid admin encoding=%q", got)
			}
		})
	}
}

/**
 * @brief 体验检测同样返回最终套餐的实际请求头，包含生成的请求与会话标识。
 * @param t 测试上下文。
 */
func TestAdminZAITrialFinalHeaders(t *testing.T) {
	for _, wait := range []bool{false, true} {
		t.Run(fmt.Sprintf("wait=%t", wait), func(t *testing.T) {
			env, configs := newZAIStartHarness(t)
			control := env.server.client
			var actual http.Header
			env.server.client = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(req.URL.Path, "/messages") {
					return control.Do(req)
				}
				actual = req.Header.Clone()
				return zaiStartTestResponse(req, 200, `{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`), nil
			})}
			result := env.server.executeChannelTestWithCooldown(context.Background(), configs[0], cooldown.NoKeyIndex, "key-a.secret", &testutil.TestChannelRequest{
				Model: "GLM-5.3-Flash-Trial", Content: "hello", ClientProtocol: "anthropic", WaitForCapacity: wait,
			}, false)
			if result["success"] != true || actual == nil {
				t.Fatalf("trial detection failed: %v", result)
			}
			if want := maskSensitiveHeaderMap(flattenHeader(actual)); !reflect.DeepEqual(result["upstream_request_headers"], want) {
				t.Fatalf("reported headers=%v want=%v", result["upstream_request_headers"], want)
			}
		})
	}
}

/**
 * @brief 管理检测与聊天按故障范围冷却 Trial，不重派生付费 Key 或重试付费 URL。
 * @param t 测试上下文。
 */
func TestAdminZAITrialFailureIsolation(t *testing.T) {
	t.Parallel()
	for _, chat := range []bool{false, true} {
		for _, outcome := range []string{"unauthorized", "forbidden", "server", "busy", "soft_quota", "network", "read", "read_probe", "read_quota", "cancel", "method", "notfound", "pending", "upstream_plan_error", "long_prompt", "bad_image"} {
			run := func(t *testing.T) {
				srv := newInMemoryServer(t)
				// 明确 busy 最多三次；付费 Key 与 URL 不参与 Trial 重试。
				if outcome == "long_prompt" || outcome == "bad_image" {
					srv.globalCooldownDetectionRules = &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
						Enabled: true, Name: "broad client error", StatusCodes: []int{400},
						Scope: model.CooldownScopeModel, Mode: model.CooldownModeFixed, CooldownSeconds: 120,
					}}}
				}
				var trialCalls, unexpected atomic.Int32
				srv.client = &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
					body := `{"code":0,"data":{"plans":[{"plan_id":"trial","status":"active"}],"balances":[{"plan_id":"trial","show_name":"GLM-5.3","remaining_units":10}]}}`
					status := 200
					switch r.URL.Path {
					case "/api/v1/zcode-plan/billing/balance":
						if outcome == "pending" {
							body = `{"code":0,"data":{"plans":[{"plan_id":"trial","status":"active","starts_at":4102444800,"entitlements":[{"show_name":"GLM-5.3","effective_at":4102444800}]}],"balances":[]}}`
						}
					case "/api/v1/zcode-plan/anthropic/v1/messages":
						trialCalls.Add(1)
						if outcome == "network" {
							return nil, errors.New("connection refused")
						}
						if outcome == "read" || outcome == "read_probe" || outcome == "read_quota" || outcome == "cancel" {
							readErr := io.ErrUnexpectedEOF
							prefix := strings.Repeat(" ", 8192)
							if outcome == "read_probe" || outcome == "read_quota" {
								// 在探测窗口内截断额度错误，验证网络错误优先于额度分类。
								prefix = `{"code":1113`
								if outcome == "read_quota" {
									status = http.StatusTooManyRequests
								}
							}
							if outcome == "cancel" {
								readErr = context.Canceled
							}
							return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(io.MultiReader(strings.NewReader(prefix), iotest.ErrReader(readErr))), Request: r}, nil
						}
						status, body = 401, `{"type":"error","error":{"type":"authentication_error","message":"invalid trial JWT"}}`
						switch outcome {
						case "forbidden":
							status = http.StatusForbidden
						case "server":
							status = http.StatusInternalServerError
						case "busy":
							status, body = 429, `{"code":3008,"msg":"concurrency limit exceeded"}`
						case "soft_quota":
							status, body = 200, `{"code":1113,"msg":"no resource package"}`
						case "method":
							status = http.StatusMethodNotAllowed
						case "notfound":
							status = http.StatusNotFound
						case "upstream_plan_error":
							status, body = 429, `{"type":"error","error":{"type":"zcode_trial_error","message":"quota exhausted"}}`
						case "long_prompt":
							status, body = 400, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long"}}`
						case "bad_image":
							status, body = 400, `{"type":"error","error":{"type":"invalid_request_error","param":"messages.1.content.0","message":"messages.1.content.0: Could not process image"}}`
						}
					default:
						unexpected.Add(1)
						status, body = 500, `{"error":"unexpected paid request"}`
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})}
				cfg, err := srv.store.CreateConfig(context.Background(), &model.Config{Name: "trial admin", AuthType: model.AuthTypeZAIOAuth, OAuthCredential: `{"jwt_token":"jwt"}`, Enabled: true, URLs: model.ChannelURLs{{URL: "https://paid-one.test", Protocols: []string{"anthropic"}}, {URL: "https://paid-two.test", Protocols: []string{"anthropic"}}}, ModelEntries: []model.ModelEntry{{Model: "GLM-5.3"}, {Model: "GLM-5.3-Trial"}}})
				if err != nil {
					t.Fatal(err)
				}
				path := "/admin/channels/" + strconv.FormatInt(cfg.ID, 10) + "/test"
				if chat {
					path = "/admin/channels/" + strconv.FormatInt(cfg.ID, 10) + "/chat"
				}
				req := newRequest(http.MethodPost, path, strings.NewReader(`{"model":"GLM-5.3","content":"hello","client_protocol":"anthropic"}`))
				req.Header.Set("Content-Type", "application/json")
				c, response := newTestContext(t, req)
				c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(cfg.ID, 10)}}
				if chat {
					srv.HandleChannelChat(c)
				} else {
					srv.HandleChannelTest(c)
				}
				wantCalls := int32(1)
				switch outcome {
				case "pending":
					wantCalls = 0
				case "busy":
					wantCalls = 3
				}
				if trialCalls.Load() != wantCalls || unexpected.Load() != 0 {
					t.Fatalf("trial=%d unexpected=%d response=%s", trialCalls.Load(), unexpected.Load(), response.Body.String())
				}
				if outcome == "bad_image" {
					var message string
					if chat {
						body := response.Body.Bytes()
						for len(body) > 0 {
							end := firstSSEEventEnd(body)
							if end < 0 {
								t.Fatalf("incomplete chat event: %s", body)
							}
							_, data := parseSSEEventChunk(body[:end])
							if value := gjson.GetBytes(data, "error"); value.Type == gjson.String {
								message = value.String()
							}
							body = body[end:]
						}
					} else {
						result := mustParseAPIResponse[map[string]any](t, response.Body.Bytes()).Data
						message, _ = result["error"].(string)
					}
					if message != "messages.0.content.0: Could not process image" {
						t.Fatalf("admin error position not restored: %q", message)
					}
				}
				cooldowns, err := srv.store.GetAllModelCooldowns(context.Background())
				if err != nil || cooldowns[cfg.ID]["GLM-5.3-Trial"].After(time.Now()) != (outcome != "unauthorized" && outcome != "forbidden" && outcome != "method" && outcome != "notfound" && outcome != "cancel" && outcome != "pending" && outcome != "long_prompt" && outcome != "bad_image") || cooldowns[cfg.ID]["GLM-5.3"].After(time.Now()) {
					t.Fatalf("wrong model cooldowns: %+v err=%v response=%s", cooldowns, err, response.Body.String())
				}
				current, err := srv.store.GetConfig(context.Background(), cfg.ID)
				if err != nil || current.CooldownUntil != 0 || !current.Enabled {
					t.Fatalf("trial failure affected account: %+v %v", current, err)
				}
			}
			t.Run(fmt.Sprintf("chat=%v/%s", chat, outcome), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, run)
			})
		}
	}
}

/**
 * @brief 管理检测和聊天的终态失败不重放已输出的流，备用账号可在排空后接替。
 * @param t 测试上下文。
 */
func TestAdminZAIStartFinalFailureRetiresAccount(t *testing.T) {
	t.Parallel()
	const success = `{"id":"m","type":"message","role":"assistant","model":"GLM-5.3-Flash","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	const prefix = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"GLM-5.3-Flash\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n"
	for _, endpoint := range []string{"test", "chat"} {
		for _, tc := range []struct {
			name    string ///< 终态故障或例外场景。
			body    string ///< 首个业务事件之后的完整流。
			readErr error  ///< 业务输出后的读取故障；nil 表示正常 EOF。
			cooling bool   ///< 是否应产生当前体验模型冷却。
		}{
			{"late-sse-error", prefix + "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"backend failed after output\"}}\n\n", nil, true},
			{"read-error", prefix, io.ErrUnexpectedEOF, true},
			{"late-concurrency-error", prefix + "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"3008\",\"message\":\"concurrency limit exceeded\"}}\n\n", nil, true},
			{"client-canceled", prefix, context.Canceled, false},
		} {
			t.Run(endpoint+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				env, configs := newZAIStartHarness(t)
				controlClient := env.server.client
				var fail atomic.Bool
				var calls [3]atomic.Int32
				env.server.client = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if !strings.HasSuffix(req.URL.Path, "/messages") {
						return controlClient.Do(req)
					}
					account := anthropicHeaderValue(req.Header, "Authorization")
					index := slices.Index([]string{"Bearer jwt-a", "Bearer jwt-b", "Bearer jwt-c"}, account)
					if index < 0 {
						return nil, fmt.Errorf("unexpected inference account: %s", account)
					}
					calls[index].Add(1)
					if fail.Load() && index < 2 {
						resp := zaiStartTestResponse(req, http.StatusOK, tc.body)
						resp.Header.Set("Content-Type", "text/event-stream")
						if tc.readErr != nil {
							resp.Body = io.NopCloser(io.MultiReader(strings.NewReader(tc.body), iotest.ErrReader(tc.readErr)))
						}
						return resp, nil
					}
					return zaiStartTestResponse(req, http.StatusOK, success), nil
				})}
				router := gin.New()
				router.POST("/admin/channels/:id/test", env.server.HandleChannelTest)
				router.POST("/admin/channels/:id/chat", env.server.HandleChannelChat)
				request := func(index int, stream bool) *httptest.ResponseRecorder {
					req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/%s", configs[index].ID, endpoint), map[string]any{
						"model": "GLM-5.3-Flash-Trial", "stream": stream, "content": "hello", "client_protocol": "anthropic",
					})
					response := httptest.NewRecorder()
					router.ServeHTTP(response, req)
					return response
				}
				for _, index := range []int{0, 1} {
					if response := request(index, false); response.Code != http.StatusOK || calls[index].Load() != 1 {
						t.Fatalf("warm account %d: calls=%d status=%d body=%s", index, calls[index].Load(), response.Code, response.Body.String())
					}
				}
				fail.Store(true)
				for _, index := range []int{0, 1} {
					response := request(index, true)
					if calls[index].Load() != 2 {
						t.Fatalf("failure did not reach account %d: calls=%d body=%s", index, calls[index].Load(), response.Body.String())
					}
					if endpoint == "test" {
						result := mustParseAPIResponse[map[string]any](t, response.Body.Bytes()).Data
						if result["success"] != false {
							t.Fatalf("failed stream reported success: %v", result)
						}
					} else {
						var text string
						for event := range strings.SplitSeq(response.Body.String(), "\n\n") {
							_, data := parseSSEEventChunk([]byte(event + "\n\n"))
							text += gjson.GetBytes(data, "delta").String()
						}
						if text != "partial" {
							t.Fatalf("chat did not deliver text before failure: %q", text)
						}
					}
				}
				response := request(2, false)
				wantCalls := int32(1)
				if calls[2].Load() != wantCalls {
					t.Fatalf("reserve calls=%d want=%d status=%d body=%s", calls[2].Load(), wantCalls, response.Code, response.Body.String())
				}
				cooldowns, err := env.store.GetAllModelCooldowns(context.Background())
				if err != nil || cooldowns[configs[0].ID]["GLM-5.3-Flash-Trial"].After(time.Now()) != tc.cooling || cooldowns[configs[0].ID]["GLM-5.3-Flash"].After(time.Now()) {
					t.Fatalf("wrong Trial failure scope: %v %v", cooldowns, err)
				}
				channelCooldowns, err := env.store.GetAllChannelCooldowns(context.Background())
				if err != nil || len(channelCooldowns) != 0 {
					t.Fatalf("Trial failure changed paid channel cooldowns: %v %v", channelCooldowns, err)
				}
			})
		}
	}
}

/**
 * @brief 管理测试和聊天按 ZAI 实际出站模型计费，Trial 别名价格不覆盖实际模型，渠道价格仍优先。
 * @param t 测试上下文。
 */
func TestAdminZAIWireModelBilling(t *testing.T) {
	for _, chat := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			for _, customPrice := range []bool{false, true} {
				t.Run(fmt.Sprintf("chat=%v/stream=%v/channel_price=%v", chat, stream, customPrice), func(t *testing.T) {
					srv := newInMemoryServer(t)
					// 刻意给选路别名不同价格，避免模糊价格匹配掩盖实际模型丢失。
					if err := util.InstallCustomModelPricingJSON(`{"glm-4.7":{"input_price":1,"output_price":2},"glm-4.7-Trial":{"input_price":99,"output_price":99}}`); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = util.InstallCustomModelPricing(nil) })
					var sent atomic.Int32
					srv.client = &http.Client{Transport: oauthUsageRoundTripper(func(r *http.Request) (*http.Response, error) {
						contentType := "application/json"
						body := `{"code":0,"data":{"plans":[{"plan_id":"trial","status":"active"}],"balances":[{"plan_id":"trial","show_name":"glm-4.7","remaining_units":10}]}}`
						switch r.URL.Path {
						case "/api/v1/zcode-plan/billing/balance":
						case "/api/v1/zcode-plan/anthropic/v1/messages":
							sent.Add(1)
							var request struct {
								Model string `json:"model"` ///< 实际出站模型，不能含 Trial 选路后缀。
							}
							if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Model != "GLM-4.7" {
								t.Errorf("wire model=%q err=%v", request.Model, err)
							}
							body = `{"id":"m","type":"message","role":"assistant","model":"glm-4.7","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1000,"output_tokens":200}}`
							if stream {
								contentType = "text/event-stream"
								body = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"glm-4.7\",\"content\":[],\"usage\":{\"input_tokens\":1000,\"output_tokens\":0}}}\n\n" +
									"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
									"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":200}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
							}
						default:
							return nil, fmt.Errorf("unexpected request: %s", r.URL.Path)
						}
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
					})}
					entry := model.ModelEntry{Model: "glm-4.7-Trial"}
					wantCost := float64(1000+200*2) / 1e6
					if customPrice {
						entry.Pricing = channelPrice(3, 4)
						wantCost = float64(1000*3+200*4) / 1e6
					}
					cfg, err := srv.store.CreateConfig(context.Background(), &model.Config{
						Name: "trial billing", AuthType: model.AuthTypeZAIOAuth, OAuthCredential: `{"jwt_token":"jwt"}`, Enabled: true,
						URLs: model.ChannelURLs{{URL: "https://paid.test", Protocols: []string{"anthropic"}}}, ModelEntries: []model.ModelEntry{entry},
					})
					if err != nil {
						t.Fatal(err)
					}
					endpoint := "test"
					if chat {
						endpoint = "chat"
					}
					req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/%s", cfg.ID, endpoint), map[string]any{
						"model": entry.Model, "content": "hello", "client_protocol": "anthropic", "stream": stream,
					})
					c, response := newTestContext(t, req)
					c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(cfg.ID, 10)}}
					if chat {
						srv.HandleChannelChat(c)
					} else {
						srv.HandleChannelTest(c)
					}
					if response.Code != http.StatusOK || sent.Load() != 1 {
						t.Fatalf("status=%d sent=%d body=%s", response.Code, sent.Load(), response.Body.String())
					}
					logs, err := srv.store.ListLogs(context.Background(), time.Time{}, 10, 0, &model.LogFilter{LogSource: model.LogSourceAll})
					if err != nil || len(logs) != 1 {
						t.Fatalf("logs=%+v err=%v", logs, err)
					}
					if logs[0].InputTokens != 1000 || logs[0].OutputTokens != 200 || math.Abs(logs[0].Cost-wantCost) > 1e-12 {
						t.Fatalf("log=%+v, want tokens=1000/200 cost=%v", logs[0], wantCost)
					}
				})
			}
		}
	}
}

func TestAdminTestZAICodingPlanEmitsZCodeWireContract(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)
	cfg := newZAITestChannel()
	cfg.ModelEntries = []model.ModelEntry{{Model: "glm-4.7"}}
	testReq := &testutil.TestChannelRequest{
		Model: "glm-4.7", Content: "hello", ClientProtocol: util.ProtocolAnthropic,
	}

	cfgForBuild, plan, err := srv.buildTestUpstreamRequestPlan(
		context.Background(), cfg, "key-id.secret", testReq, testReq.Model, util.ProtocolAnthropic, util.ProtocolAnthropic, zaiauth.CodingPlanAPIBaseURL,
	)
	if err != nil {
		t.Fatalf("buildTestUpstreamRequestPlan: %v", err)
	}
	if plan.endpointPath != "/v1/messages" {
		t.Fatalf("endpointPath = %q, want /v1/messages after stripping the ZCode base path", plan.endpointPath)
	}
	req, cancel, err := srv.newTestUpstreamRequest(context.Background(), cfgForBuild, testReq, plan)
	if err != nil {
		t.Fatalf("newTestUpstreamRequest: %v", err)
	}
	defer cancel()
	// 验证真正发送的 wire，套餐选择前的候选不承诺付费身份。
	resp, err := srv.doUpstreamRequestWithSender(cfgForBuild, req, func(outbound *http.Request) (*http.Response, error) {
		req = outbound
		body, readErr := zaiRequestBody(outbound)
		if readErr != nil {
			t.Fatal(readErr)
		}
		identity := decodeZAIRequestIdentity(t, body)
		if identity.DeviceID != cfg.ZAIDeviceID {
			t.Fatalf("device = %q", identity.DeviceID)
		}
		return zaiStartTestResponse(outbound, 200, `{}`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	if got := headerValueFold(req.Header, "x-api-key"); got != "key-id.secret" {
		t.Fatalf("x-api-key = %q", got)
	}
	if got := headerValueFold(req.Header, "User-Agent"); got != "ZCode/"+zaiauth.AppVersion {
		t.Fatalf("User-Agent = %q, want ZCode identity", got)
	}
	if got := headerValueFold(req.Header, "x-session-id"); got == "" {
		t.Fatal("x-session-id missing")
	}
	if got := headerValueFold(req.Header, "Authorization"); got != "Bearer key-id.secret" {
		t.Fatalf("Authorization = %q, want the channel's paid Key", got)
	}
}

func TestAdminTestNativeAnthropicDoesNotDoubleAppendHeaderRules(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)
	credentialJSON, err := (&anthropicauth.Credential{
		Type: anthropicauth.ChannelType, AccessToken: "access", RefreshToken: "refresh",
		Expired: "2030-01-01T00:00:00Z", AccountUUID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
	}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	credential, err := anthropicauth.ParseCredential([]byte(credentialJSON))
	if err != nil {
		t.Fatal(err)
	}
	const sessionID = "11111111-2222-4333-8444-555555555555"
	userID := fmt.Sprintf(`{"device_id":%q,"account_uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","session_id":%q}`,
		credential.DeviceID, sessionID)
	const helperBetas = "oauth-2025-04-20,interleaved-thinking-2025-05-14,redact-thinking-2026-02-12,thinking-token-count-2026-05-13,context-management-2025-06-27,prompt-caching-scope-2026-01-05"
	cfg := &model.Config{
		AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: credentialJSON,
		URLs: model.ChannelURLs{{URL: "https://api.anthropic.com"}},
		CustomRequestRules: &model.CustomRequestRules{Headers: []model.CustomHeaderRule{
			{Action: model.RuleActionAppend, Name: "Anthropic-Beta", Value: "context-1m-2025-08-07"},
		}},
	}
	plan := &channelTestRequestPlan{
		upstreamProtocol: util.ProtocolAnthropic,
		apiKey:           "oauth-access",
		fullURL:          "https://api.anthropic.com/v1/messages",
		endpointPath:     "/v1/messages",
		requestBody: fmt.Appendf(nil,
			`{"model":"claude-haiku-4-5-20251001","max_tokens":1,"messages":[{"role":"user","content":"helper probe"}],"metadata":{"user_id":%q}}`,
			userID,
		),
		headers: http.Header{
			"Accept": {"application/json"}, "Accept-Encoding": {"gzip"}, "Content-Type": {"application/json"},
			"User-Agent": {"claude-cli/2.1.220 (external, cli)"}, "X-App": {"cli"}, "Anthropic-Beta": {helperBetas},
			"Anthropic-Version": {"2023-06-01"}, "Anthropic-Dangerous-Direct-Browser-Access": {"true"},
			"X-Claude-Code-Session-Id": {sessionID}, "X-Client-Request-Id": {"66666666-7777-4888-8999-aaaaaaaaaaaa"},
			"X-Stainless-Lang": {"js"}, "X-Stainless-Runtime": {"node"}, "X-Stainless-Package-Version": {"0.94.0"},
			"X-Stainless-Runtime-Version": {"v26.3.0"}, "X-Stainless-OS": {"MacOS"}, "X-Stainless-Arch": {"arm64"},
			"X-Stainless-Retry-Count": {"0"}, "X-Stainless-Timeout": {"600"},
		},
	}

	req, cancel, err := srv.newTestUpstreamRequest(context.Background(), cfg, &testutil.TestChannelRequest{Model: "claude-haiku-4-5-20251001"}, plan)
	if err != nil {
		t.Fatalf("newTestUpstreamRequest: %v", err)
	}
	defer cancel()

	var betaValues []string
	for name, values := range req.Header {
		if strings.EqualFold(name, "anthropic-beta") {
			betaValues = append(betaValues, values...)
		}
	}
	betas := strings.Join(betaValues, ", ")
	if !strings.Contains(betas, helperBetas) {
		t.Fatalf("anthropic-beta = %q, want the native helper profile preserved", betas)
	}
	if strings.Contains(betas, "claude-code-20250219") {
		t.Fatalf("anthropic-beta = %q, helper request was rebuilt as a cloaked CLI fingerprint", betas)
	}
	if strings.Count(betas, "context-1m-2025-08-07") != 1 {
		t.Fatalf("anthropic-beta = %q, append rule must not run twice on the native admin-test path", betas)
	}
}

func TestAdminTestAnthropicFinalBetaMatchesRequestBody(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)
	credentialJSON := anthropicProxyTestCredential(t, "oauth-admin-beta")
	const sessionID = "11111111-2222-4333-8444-555555555555"
	userID := `{"device_id":"native-device","account_uuid":"` + anthropicProxyTestAccountUUID + `","session_id":"` + sessionID + `"}`
	cfg := &model.Config{
		AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: credentialJSON,
		CustomRequestRules: &model.CustomRequestRules{Headers: []model.CustomHeaderRule{{
			Action: model.RuleActionOverride, Name: "Anthropic-Beta", Value: "oauth-2025-04-20",
		}}},
	}
	body := fmt.Appendf(nil,
		`{"model":"claude-sonnet-4-6","max_tokens":64,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.280.abc; cc_entrypoint=cli; cch=00000;"}],"messages":[{"role":"user","content":"hello"}],"metadata":{"user_id":%q},"context_management":{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]}}`,
		userID,
	)
	plan := &channelTestRequestPlan{
		upstreamProtocol: util.ProtocolAnthropic,
		apiKey:           "oauth-admin-beta",
		fullURL:          "https://api.anthropic.com/v1/messages",
		endpointPath:     "/v1/messages",
		requestBody:      body,
		clientBody:       body,
		headers: http.Header{
			"User-Agent":     {"claude-cli/2.1.280 (external, cli)"},
			"X-App":          {"cli"},
			"Anthropic-Beta": {"claude-code-20250219,oauth-2025-04-20,context-management-2025-06-27"},
		},
	}
	req, cancel, err := srv.newTestUpstreamRequest(context.Background(), cfg,
		&testutil.TestChannelRequest{Model: "claude-sonnet-4-6"}, plan)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	wireBody, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(wireBody, "context_management").Exists() ||
		!bytes.Equal(wireBody, plan.requestBody) || req.ContentLength != int64(len(wireBody)) {
		t.Fatalf("admin final body=%s plan=%s length=%d", wireBody, plan.requestBody, req.ContentLength)
	}
	copyBody, err := req.GetBody()
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := io.ReadAll(copyBody)
	closeErr := copyBody.Close()
	if err != nil || closeErr != nil || !bytes.Equal(replayed, wireBody) {
		t.Fatalf("GetBody=%s readErr=%v closeErr=%v, want %s", replayed, err, closeErr, wireBody)
	}
	resigned, err := finalizeAnthropicCCH(wireBody)
	if err != nil || !bytes.Equal(resigned, wireBody) {
		t.Fatalf("CCH mismatch: err=%v body=%s", err, wireBody)
	}
}

func TestAdminTestCursorOAuthUsesSDKBridgeInsteadOfHTTP(t *testing.T) {
	t.Parallel()
	upstreamHits := 0
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"Not Found","message":"Route POST:`+r.URL.Path+` not found","statusCode":404}`)
	}))
	srv := newInMemoryServer(t)
	cfg := createCursorOAuthChannelForAdminTest(t, srv, upstream.URL)
	runner := &fakeCursorRunner{text: "ok from sdk bridge"}
	srv.cursorRunner = runner

	result := srv.executeChannelTestWithCooldown(context.Background(), cfg, cooldown.NoKeyIndex, "tok", &testutil.TestChannelRequest{
		Model: "grok-4.6", ClientProtocol: util.ProtocolAnthropic, Content: "2025 年 1 月 20 日发生了什么大事？",
	}, true)
	if success, _ := result["success"].(bool); !success {
		t.Fatalf("cursor admin test result=%+v", result)
	}
	if upstreamHits != 0 {
		t.Fatalf("Cursor OAuth admin test must not HTTP-forward, hits=%d", upstreamHits)
	}
	if got, _ := result["upstream_protocol"].(string); got != "cursor-sdk-bridge" {
		t.Fatalf("upstream_protocol=%q", got)
	}
	if got, _ := result["response_text"].(string); got != "ok from sdk bridge" {
		t.Fatalf("response_text=%q result=%+v", got, result)
	}
	if runner.model != "grok-4.6" {
		t.Fatalf("SDK model=%q, want exact catalog ID", runner.model)
	}
	if runner.request.SessionScope != (cursorauth.SessionScope{ChannelID: cfg.ID}) {
		t.Fatal("Cursor admin test must run without a caller token identity")
	}
	if !strings.Contains(runner.prompt, "2025 年 1 月 20 日发生了什么大事？") {
		t.Fatalf("prompt=%q", runner.prompt)
	}
	if body, _ := result["upstream_request_body"].(string); !strings.Contains(body, `"messages"`) || strings.Contains(body, "chat/completions") {
		t.Fatalf("client body must stay Anthropic messages, got %s", body)
	}
}

func TestAdminTestCursorOAuthTranslatesGeminiClient(t *testing.T) {
	t.Parallel()
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			t.Parallel()
			srv := newInMemoryServer(t)
			cfg := createCursorOAuthChannelForAdminTest(t, srv, "https://unused.example.com")
			runner := &fakeCursorRunner{
				text:  "ok from sdk bridge",
				usage: &cursorauth.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
			}
			srv.cursorRunner = runner

			result := srv.executeChannelTestWithCooldown(context.Background(), cfg, cooldown.NoKeyIndex, "tok", &testutil.TestChannelRequest{
				Model: "composer-2.5", ClientProtocol: util.ProtocolGemini, Content: "告诉我最新模型", Stream: stream,
			}, true)
			if success, _ := result["success"].(bool); !success {
				t.Fatalf("cursor admin test result=%+v", result)
			}
			if runner.model != "composer-2.5" || !strings.Contains(runner.prompt, "告诉我最新模型") {
				t.Fatalf("SDK model=%q prompt=%q", runner.model, runner.prompt)
			}
			if got, _ := result["response_text"].(string); got != "ok from sdk bridge" {
				t.Fatalf("response_text=%q result=%+v", got, result)
			}
		})
	}
}

func TestAdminTestCursorOAuthBillsChannelModelPricing(t *testing.T) {
	t.Parallel()
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			srv := newInMemoryServer(t)
			cfg := createCursorOAuthChannelForAdminTest(t, srv, "https://unused.example.com")
			cfg.ModelEntries[0].Pricing = channelPrice(1, 2)
			srv.cursorRunner = &fakeCursorRunner{
				text:  "ok from sdk bridge",
				usage: &cursorauth.Usage{InputTokens: 1000, OutputTokens: 2000, TotalTokens: 3000},
			}

			result := srv.executeChannelTestWithCooldown(context.Background(), cfg, cooldown.NoKeyIndex, "tok", &testutil.TestChannelRequest{
				Model: "grok-4.6", ClientProtocol: util.ProtocolAnthropic, Content: "hello", Stream: stream,
			}, true)
			if success, _ := result["success"].(bool); !success {
				t.Fatalf("cursor admin test result=%+v", result)
			}
			want := 1000*1.0/1e6 + 2000*2.0/1e6
			if cost, _ := result["cost_usd"].(float64); math.Abs(cost-want) > 1e-12 {
				t.Fatalf("stream=%v cost_usd=%v, want %v; result=%+v", stream, result["cost_usd"], want, result)
			}
		})
	}
}

/**
 * @brief 管理测试保留 Cursor 流的终态错误，只在允许持久化时按 SDK 指定期限冷却。
 * @param t 测试上下文。
 */
func TestCursorAdminStreamFailure(t *testing.T) {
	t.Parallel()
	const wait = 30 * time.Second
	for _, tc := range []struct {
		name           string
		code           sdkv1.SdkErrorCode
		message        string
		status         int
		kind           string
		persist        bool
		cooldownAction string
	}{
		{"rate limited", sdkv1.SdkErrorCode_SDK_ERROR_CODE_RATE_LIMIT_EXCEEDED, "SDK rejected request", 429, "rate_limit_error", true, "model_cooldown_applied"},
		{"transient test", sdkv1.SdkErrorCode_SDK_ERROR_CODE_RATE_LIMIT_EXCEEDED, "SDK rejected request", 429, "rate_limit_error", false, "request_key_no_cooldown"},
		{"invalid model", sdkv1.SdkErrorCode_SDK_ERROR_CODE_INVALID_MODEL, "SDK rejected request", 400, "invalid_request_error", true, "client_error_no_cooldown"},
		{"account plan", sdkv1.SdkErrorCode_SDK_ERROR_CODE_PLAN_REQUIRED, "plan required", 403, "permission_error", true, "protocol_capability_missing_no_cooldown"},
		{"context overflow", sdkv1.SdkErrorCode_SDK_ERROR_CODE_VALIDATION_ERROR, "Maximum context length exceeded", 400, "invalid_request_error", true, "client_error_no_cooldown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newInMemoryServer(t)
			cfg := createCursorOAuthChannelForAdminTest(t, srv, "https://unused.example.com")
			srv.cursorRunner = cursorUsageEventsRunner{{Delta: "partial"}, {Done: true, Err: &cursorauth.BridgeError{SDKCode: tc.code, RetryAfter: wait, Message: tc.message}}}
			start := time.Now()
			result := srv.executeChannelTestWithCooldown(t.Context(), cfg, cooldown.NoKeyIndex, "", &testutil.TestChannelRequest{Model: "grok-4.6", ClientProtocol: util.ProtocolAnthropic, Content: "hello", Stream: true}, tc.persist)
			if result["success"] != false || result["status_code"] != tc.status || result["response_committed"] != true ||
				result["cooldown_action"] != tc.cooldownAction {
				t.Fatalf("result=%v", result)
			}
			raw, _ := result["raw_response"].(string)
			var got string
			for block := range strings.SplitSeq(raw, "\n\n") {
				event, data := parseSSEEventChunk([]byte(block))
				if event == "error" && gjson.GetBytes(data, "type").String() == "error" {
					got = gjson.GetBytes(data, "error.type").String()
				}
			}
			if got != tc.kind {
				t.Fatalf("error type=%q, stream=%q", got, raw)
			}
			stored, err := srv.store.GetAllModelCooldowns(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			until := stored[cfg.ID]["grok-4.6"]
			if tc.persist && tc.status == 429 {
				if until.Before(start.Add(wait)) || until.After(time.Now().Add(wait+time.Second)) {
					t.Fatalf("unexpected cooldown %v, result=%v", until, result)
				}
			} else if !until.IsZero() {
				t.Fatalf("unexpected cooldown %v", until)
			}
			channels, err := srv.store.GetAllChannelCooldowns(t.Context())
			if err != nil || len(channels) != 0 {
				t.Fatalf("unexpected channel cooldowns=%v err=%v", channels, err)
			}
		})
	}
}

/**
 * @brief Cursor 管理 HTTP 入口只按真实消费计费，响应上下文和估算独立展示。
 * @param t 测试上下文。
 */
func TestCursorAdminEndpointsOnlyBillActualUsage(t *testing.T) {
	t.Parallel()
	for _, endpoint := range []struct {
		name   string
		chat   bool
		stream bool
	}{
		{name: "json"},
		{name: "stream", stream: true},
		{name: "chat", chat: true, stream: true},
	} {
		for _, tc := range []struct {
			name          string
			events        cursorUsageEventsRunner
			startErr      error
			wantInput     int
			wantOutput    int
			wantEstimated bool
			wantContext   bool
		}{
			{
				name: "estimate is display only", wantEstimated: true,
				events: cursorUsageEventsRunner{{Text: "estimated answer", Done: true}},
			},
			{
				name: "terminal residual is billed without replacing context", wantInput: 1100, wantOutput: 220, wantContext: true,
				events: cursorUsageEventsRunner{
					{Usage: &cursorauth.Usage{InputTokens: 1000, OutputTokens: 200}},
					{Text: "actual answer", Done: true, Usage: &cursorauth.Usage{InputTokens: 100, OutputTokens: 20}},
				},
			},
			{
				name: "distinct low-tier increments stay below the context threshold", wantInput: 300_000, wantOutput: 2_000,
				events: cursorUsageEventsRunner{
					{Usage: &cursorauth.Usage{InputTokens: 150_000, OutputTokens: 1_000}},
					{Text: "actual answer", Done: true, Usage: &cursorauth.Usage{InputTokens: 150_000, OutputTokens: 1_000}},
				},
			},
			{
				name: "interrupted stream retains real consumption", wantInput: 1000, wantOutput: 200,
				events: cursorUsageEventsRunner{
					{Delta: "partial", Text: "partial"},
					{Usage: &cursorauth.Usage{InputTokens: 1000, OutputTokens: 200}},
					{Done: true, Err: errors.New("Cursor stream interrupted")},
				},
			},
			{name: "send failure has no estimate or charge", startErr: cursorauth.ErrAgentMissing},
		} {
			t.Run(endpoint.name+"/"+tc.name, func(t *testing.T) {
				srv := newInMemoryServer(t)
				cfg := createCursorOAuthChannelForAdminTest(t, srv, "https://unused.example.com")
				cfg.ModelEntries[0].Pricing = channelPrice(1, 2)
				cfg.ModelEntries[0].Pricing.InputPriceHigh = new(3.0)
				cfg.ModelEntries[0].Pricing.OutputPriceHigh = new(4.0)
				if _, err := srv.store.UpdateConfig(context.Background(), cfg.ID, cfg); err != nil {
					t.Fatal(err)
				}
				srv.cursorRunner = tc.events
				if tc.startErr != nil {
					srv.cursorRunner = &fakeCursorRunner{err: tc.startErr}
				}
				request := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/test", cfg.ID), map[string]any{
					"model": "grok-4.6", "client_protocol": "anthropic", "content": "hello", "stream": endpoint.stream,
				})
				c, recorder := newTestContext(t, request)
				c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", cfg.ID)}}
				if endpoint.chat {
					srv.HandleChannelChat(c)
				} else {
					srv.HandleChannelTest(c)
				}
				if recorder.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
				}
				var display map[string]any
				if endpoint.chat {
					for block := range strings.SplitSeq(recorder.Body.String(), "\n\n") {
						payload := strings.TrimSpace(strings.TrimPrefix(block, "data:"))
						if payload == "" || payload == "[DONE]" {
							continue
						}
						var event map[string]any
						if err := json.Unmarshal([]byte(payload), &event); err != nil {
							t.Fatal(err)
						}
						if summary, ok := event["summary"].(map[string]any); ok {
							display = summary
						}
					}
				} else {
					display = mustParseAPIResponse[map[string]any](t, recorder.Body.Bytes()).Data
				}
				wantCost := float64(tc.wantInput+2*tc.wantOutput) / 1e6
				if cost := getResultFloat64OrDefault(display, "cost_usd", 0); math.Abs(cost-wantCost) > 1e-12 {
					t.Fatalf("display cost=%v, want %v; display=%v", cost, wantCost, display)
				}
				if tc.wantContext {
					if endpoint.chat {
						if getResultIntOrDefault(display, "input_tokens", 0) != 1000 || getResultIntOrDefault(display, "output_tokens", 0) != 200 {
							t.Fatalf("chat context=%v, want current turn 1000/200", display)
						}
					} else if !endpoint.stream {
						contextUsage, ok := getNestedMap(display, "api_response", "usage")
						if !ok || getMapIntOrDefault(contextUsage, "input_tokens", 0) != 1000 || getMapIntOrDefault(contextUsage, "output_tokens", 0) != 200 {
							t.Fatalf("client response context=%v, want current turn 1000/200", display)
						}
					}
				}
				logs, err := srv.store.ListLogs(context.Background(), time.Time{}, 10, 0, &model.LogFilter{LogSource: model.LogSourceAll})
				if err != nil || len(logs) != 1 {
					t.Fatalf("logs=%+v err=%v, want one manual log", logs, err)
				}
				entry := logs[0]
				if entry.InputTokens != tc.wantInput || entry.OutputTokens != tc.wantOutput || math.Abs(entry.Cost-wantCost) > 1e-12 {
					t.Fatalf("log=%+v, want actual tokens=%d/%d cost=%v", entry, tc.wantInput, tc.wantOutput, wantCost)
				}
				if (entry.CostBreakdown != nil) != (wantCost > 0) ||
					(entry.CostBreakdown != nil && math.Abs(entry.CostBreakdown.Total-wantCost) > 1e-12) {
					t.Fatalf("cost breakdown=%+v, want snapshot=%v cost=%v", entry.CostBreakdown, wantCost > 0, wantCost)
				}
				if (entry.UsageEstimate != nil) != tc.wantEstimated {
					t.Fatalf("usage_estimate=%+v, want present=%v", entry.UsageEstimate, tc.wantEstimated)
				}
				if tc.wantEstimated && (entry.UsageEstimate.InputTokens <= 0 || entry.UsageEstimate.OutputTokens <= 0) {
					t.Fatalf("usage_estimate=%+v, want input/output display estimates", entry.UsageEstimate)
				}
			})
		}
	}
}

func TestHandleChannelTestCursorWritesOneManualLogWithDebug(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServerWithSettings(t, map[string]string{"debug_log_enabled": "true"})
	cfg := createCursorOAuthChannelForAdminTest(t, srv, "https://unused.example.com")
	srv.cursorRunner = &fakeCursorRunner{text: "ok from sdk bridge"}
	request := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/test", cfg.ID), map[string]any{
		"model":           "grok-4.6",
		"client_protocol": "anthropic",
		"content":         "hello",
	})
	c, recorder := newTestContext(t, request)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprintf("%d", cfg.ID)}}
	srv.HandleChannelTest(c)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	response := mustParseAPIResponse[map[string]any](t, recorder.Body.Bytes())
	if success, _ := response.Data["success"].(bool); !success {
		t.Fatalf("response=%v", response.Data)
	}
	// 等待异步代理日志的完整刷新周期，确保没有迟到的重复记录。
	time.Sleep(srv.logService.batchTimeout + 250*time.Millisecond)
	logs, err := srv.store.ListLogs(context.Background(), time.Time{}, 10, 0, &model.LogFilter{LogSource: model.LogSourceAll})
	if err != nil {
		t.Fatalf("ListLogs() error = %v", err)
	}
	if len(logs) != 1 || logs[0].LogSource != model.LogSourceManualTest {
		t.Fatalf("logs=%+v, want one manual-test log", logs)
	}
	debug, err := srv.store.GetDebugLogByLogID(context.Background(), logs[0].ID)
	if err != nil || debug == nil {
		t.Fatalf("debug=%+v err=%v", debug, err)
	}
	if !strings.Contains(debug.ReqURL, "SdkAgentService/CreateAgent+Send") ||
		!strings.Contains(string(debug.ReqBody), `"id":"grok-4.6"`) ||
		strings.Contains(string(debug.ReqBody), "cursor-user-key") ||
		!strings.Contains(string(debug.RespBody), "ok from sdk bridge") ||
		!strings.Contains(string(debug.TranslatedRespBody), "ok from sdk bridge") {
		t.Fatalf("debug=%+v", debug)
	}
}

func TestAdminTestCursorOAuthReportsMissingBridge(t *testing.T) {
	t.Parallel()
	upstreamHits := 0
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits++
		w.WriteHeader(http.StatusTeapot)
	}))
	srv := newInMemoryServer(t)
	cfg := createCursorOAuthChannelForAdminTest(t, srv, upstream.URL)
	srv.cursorRunner = &fakeCursorRunner{err: cursorauth.ErrAgentMissing}

	result := srv.executeChannelTestWithCooldown(context.Background(), cfg, cooldown.NoKeyIndex, "tok", &testutil.TestChannelRequest{
		Model: "grok-4.6", ClientProtocol: util.ProtocolAnthropic, Content: "hello",
	}, true)
	if success, _ := result["success"].(bool); success {
		t.Fatalf("missing bridge must fail, result=%+v", result)
	}
	if upstreamHits != 0 {
		t.Fatalf("missing bridge must not HTTP-forward, hits=%d", upstreamHits)
	}
	if status, _ := result["status_code"].(int); status != http.StatusServiceUnavailable {
		t.Fatalf("status_code=%v result=%+v", result["status_code"], result)
	}
	if action, _ := result["cooldown_action"].(string); action != "client_error_no_cooldown" {
		t.Fatalf("cooldown_action=%q result=%+v", action, result)
	}
	if errMsg, _ := result["error"].(string); !strings.Contains(errMsg, "cursor-sdk-bridge is not installed") {
		t.Fatalf("error=%q", errMsg)
	}
}

func TestAdminTestCursorRequiresUserAPIKey(t *testing.T) {
	t.Parallel()
	srv := newInMemoryServer(t)
	cfg := createCursorOAuthChannelForAdminTest(t, srv, "https://example.invalid")
	payload, err := (&cursorauth.Credential{AccessToken: "tok", Email: "user@example.com"}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	cfg.OAuthCredential = payload
	result := srv.executeChannelTestWithCooldown(context.Background(), cfg, cooldown.NoKeyIndex, "tok", &testutil.TestChannelRequest{
		Model: "grok-4.6", ClientProtocol: util.ProtocolAnthropic, Content: "hello",
	}, true)
	if status, _ := result["status_code"].(int); status != http.StatusUnauthorized {
		t.Fatalf("status_code=%v result=%+v", result["status_code"], result)
	}
	if errMsg, _ := result["error"].(string); !strings.Contains(errMsg, "User API Key") {
		t.Fatalf("error=%q data=%+v", errMsg, result)
	}
}

/**
 * @brief 手动测试已保存的 Key 仍须遵守模型范围，即使该 Key 已禁用。
 * @param t 测试上下文。
 */
func TestPrepareChannelTestAuthEnforcesPersistedKeyModelScope(t *testing.T) {
	t.Parallel()

	srv := newInMemoryServer(t)
	cfg := &model.Config{
		ID: 1, URLs: model.ChannelURLs{{URL: "https://api.example.com"}},
		ModelEntries: []model.ModelEntry{{Model: "gpt-5"}, {Model: "qwen3"}},
	}
	keys := []*model.APIKey{
		{KeyIndex: 0, APIKey: "sk-gpt", AllowedModels: []string{"gpt-5"}, Disabled: true},
		{KeyIndex: 1, APIKey: "sk-qwen", AllowedModels: []string{"qwen3"}},
	}
	key0 := 0
	key1 := 1

	for _, requestKey := range []string{"", "sk-gpt"} {
		if _, _, err := srv.prepareChannelTestAuth(
			context.Background(), cfg, keys, "qwen3", "openai", &key0, requestKey, oauthCredentialUseCurrent,
		); err == nil || !strings.Contains(err.Error(), "不允许模型") {
			t.Fatalf("explicit incompatible key (request key=%q) error=%v", requestKey, err)
		}
	}

	_, selected, err := srv.prepareChannelTestAuth(
		context.Background(), cfg, keys, "qwen3", "openai", &key1, "", oauthCredentialUseCurrent,
	)
	if err != nil {
		t.Fatalf("prepare compatible key: %v", err)
	}
	if selected.keyIndex != 1 || selected.apiKey != "sk-qwen" {
		t.Fatalf("selected=%+v, want qwen-scoped key", selected)
	}
}

func TestHandleChannelTestSystemOneNative(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/systemone" || r.Header.Get("Authorization") != "Bearer decision-key" {
			t.Errorf("native request method=%s path=%s authorization=%s", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		var request map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		var modelName string
		if err := json.Unmarshal(request["model"], &modelName); err != nil {
			t.Error(err)
		}
		if modelName != "jev-latest" || request["state"] == nil || request["questions"] == nil || request["messages"] != nil {
			t.Errorf("native body = %s", request)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"effort":{"type":"choice","choice":"medium"}}}`))
	}))
	server := newInMemoryServer(t)
	ctx := context.Background()
	channel, err := server.store.CreateConfig(ctx, &model.Config{Name: "system-one-test", Enabled: true,
		AuthType: model.AuthTypeSystemOne, URLs: model.ChannelURLs{{URL: upstream.URL + "/v1"}}, ModelEntries: []model.ModelEntry{{Model: "jev-latest"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: channel.ID, KeyIndex: 0, APIKey: "decision-key"}}); err != nil {
		t.Fatal(err)
	}
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/1/test", map[string]any{"model": "jev-latest", "content": "simple task", "stream": true}))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channel.ID, 10)}}
	server.HandleChannelTest(c)
	response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if w.Code != http.StatusOK || response.Data["success"] != true || response.Data["effort"] != "medium" || response.Data["cost_unknown"] != true || calls.Load() != 1 {
		t.Fatalf("native test = %s, calls=%d", w.Body.String(), calls.Load())
	}
	logs, err := server.store.ListLogs(ctx, time.Time{}, 10, 0, &model.LogFilter{LogSource: model.LogSourceManualTest})
	if err != nil || len(logs) != 1 || logs[0].UpstreamProtocol != "system_one" || logs[0].ReasoningDecision == nil || !logs[0].ReasoningDecision.CostUnknown {
		t.Fatalf("native test log = %+v, error = %v", logs, err)
	}

	// 决策渠道不模拟客户端协议；普通渠道仍必须声明。
	chatChannel, err := server.store.CreateConfig(ctx, &model.Config{Name: "chat-test", Enabled: true,
		URLs: model.ChannelURLs{{URL: upstream.URL}}, ModelEntries: []model.ModelEntry{{Model: "chat-model"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		channelID int64
		body      map[string]any
		wantError string
	}{
		{channel.ID, map[string]any{"model": "jev-latest", "client_protocol": "openai"}, "client_protocol is not supported for System One channels"},
		{chatChannel.ID, map[string]any{"model": "chat-model"}, "client_protocol cannot be empty"},
	} {
		c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/1/test", tc.body))
		c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(tc.channelID, 10)}}
		server.HandleChannelTest(c)
		response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
		if w.Code != http.StatusBadRequest || response.Error != tc.wantError {
			t.Fatalf("channel %d body %v = %d %s", tc.channelID, tc.body, w.Code, w.Body.String())
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("rejected requests reached upstream, calls=%d", calls.Load())
	}
}

func TestHandleChannelTestSystemOneRecordsUsageAndCost(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"effort":{"type":"choice","choice":"high"}},"usage":{"input_tokens":1000,"output_tokens":500}}`))
	}))
	server := newInMemoryServer(t)
	ctx := context.Background()
	channel, err := server.store.CreateConfig(ctx, &model.Config{Name: "system-one-priced", Enabled: true,
		AuthType: model.AuthTypeSystemOne, URLs: model.ChannelURLs{{URL: upstream.URL + "/v1"}},
		ModelEntries: []model.ModelEntry{{Model: "jev-priced", Pricing: channelPrice(1, 2)}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: channel.ID, KeyIndex: 0, APIKey: "decision-key"}}); err != nil {
		t.Fatal(err)
	}
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/1/test", map[string]any{"model": "jev-priced", "content": "simple task"}))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channel.ID, 10)}}
	server.HandleChannelTest(c)
	response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	cost, _ := response.Data["cost_usd"].(float64)
	if response.Data["success"] != true || response.Data["cost_unknown"] != false || cost <= 0 {
		t.Fatalf("priced native test = %s", w.Body.String())
	}
	logs, err := server.store.ListLogs(ctx, time.Time{}, 10, 0, &model.LogFilter{LogSource: model.LogSourceManualTest})
	if err != nil || len(logs) != 1 {
		t.Fatalf("priced native test logs = %+v, error = %v", logs, err)
	}
	entry := logs[0]
	if entry.InputTokens != 1000 || entry.OutputTokens != 500 || math.Abs(entry.Cost-cost) > 1e-12 || entry.ReasoningDecision != nil {
		t.Fatalf("priced native test log = %+v", entry)
	}
}

func TestHandleChannelTestSystemOneChallengeKeepsClassification(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("cf-mitigated", "challenge")
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(403)
		_, _ = io.WriteString(w, "<html>Just a moment...</html>")
	}))
	server := newInMemoryServer(t)
	ctx := context.Background()
	cfg, err := server.store.CreateConfig(ctx, &model.Config{Name: "judge", Enabled: true, AuthType: model.AuthTypeSystemOne, URLs: model.ChannelURLs{{URL: upstream.URL}}, ModelEntries: []model.ModelEntry{{Model: "judge"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "sk-one"}, {ChannelID: cfg.ID, KeyIndex: 1, APIKey: "sk-two"}}); err != nil {
		t.Fatal(err)
	}
	c, w := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/1/test", map[string]any{"model": "judge", "content": "task", "key_index": 0}))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(cfg.ID, 10)}}
	server.HandleChannelTest(c)
	response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if response.Data["cooldown_action"] != "channel_cooldown_applied" {
		t.Fatalf("Cloudflare challenge misclassified by native test: %s", w.Body.String())
	}
	if response.Data["raw_response"] != "<html>Just a moment...</html>" {
		t.Fatalf("native error response lost: %s", w.Body.String())
	}
	headers, ok := response.Data["response_headers"].(map[string]any)
	if !ok || headers["Cf-Mitigated"] != "challenge" {
		t.Fatalf("native error headers lost: %s", w.Body.String())
	}
	stored, err := server.store.GetConfig(ctx, cfg.ID)
	if err != nil || !stored.IsCoolingDown(time.Now()) {
		t.Fatalf("channel cooldown missing: config=%+v error=%v", stored, err)
	}
	keys, err := server.store.GetAPIKeys(ctx, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if key.IsCoolingDown(time.Now()) {
			t.Fatalf("challenge incorrectly cooled key: %+v", key)
		}
	}
}

/**
 * @brief 验证原生判定管理测试区分有效失败状态、上游 HTTP 状态及实际冷却。
 * @param t 测试上下文。
 */
func TestHandleChannelTestSystemOneEffectiveFailureStatus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, contentType, action string
		retryAfter                      string
		upstreamStatus, status          int
		wantChannelCooldown             bool
		wantKeyCooldown                 bool
		wantKeyDuration                 time.Duration
	}{
		{
			name: "invalid answer", body: `{"answers":{"effort":{"type":"choice","choice":"unknown"}},"usage":{"input_tokens":10,"output_tokens":2}}`,
			upstreamStatus: http.StatusOK, status: http.StatusBadGateway, action: "invalid_response_no_cooldown",
		},
		{
			name: "recognised rate limit", body: `{"error":{"type":"rate_limit_error","message":"Too many requests"}}`,
			upstreamStatus: http.StatusOK, status: http.StatusTooManyRequests, action: "key_cooldown_applied",
			wantKeyCooldown: true, wantKeyDuration: time.Minute,
		},
		{
			name: "HTTP rate limit with Retry-After", body: `{"error":{"type":"rate_limit_error","message":"Too many requests"}}`,
			retryAfter: "77", upstreamStatus: http.StatusTooManyRequests, status: http.StatusTooManyRequests,
			action: "key_cooldown_applied", wantKeyCooldown: true, wantKeyDuration: 77 * time.Second,
		},
		{
			name: "configured JSON response", body: `{"message":"Service temporarily unavailable"}`,
			upstreamStatus: http.StatusOK, status: util.StatusSSEError, action: "channel_cooldown_applied", wantChannelCooldown: true,
		},
		{
			name: "configured plaintext response", body: "Service temporarily unavailable", contentType: "text/plain",
			upstreamStatus: http.StatusOK, status: util.StatusSSEError, action: "channel_cooldown_applied", wantChannelCooldown: true,
		},
		{
			name: "raw payment failure", body: `{"error":"Unrecognised payment failure"}`,
			upstreamStatus: http.StatusPaymentRequired, status: http.StatusPaymentRequired, action: "key_cooldown_applied", wantKeyCooldown: true,
		},
		{
			name: "raw authentication failure", body: `{"error":"Unrecognised authentication failure"}`,
			upstreamStatus: http.StatusUnauthorized, status: http.StatusUnauthorized, action: "key_cooldown_applied", wantKeyCooldown: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				contentType := tc.contentType
				if contentType == "" {
					contentType = "application/json"
				}
				w.Header().Set("Content-Type", contentType)
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.upstreamStatus)
				_, _ = io.WriteString(w, tc.body)
			}))
			server := newInMemoryServer(t)
			ctx := context.Background()
			cfg, err := server.store.CreateConfig(ctx, &model.Config{
				Name: "judge", Enabled: true, AuthType: model.AuthTypeSystemOne,
				URLs: model.ChannelURLs{{URL: upstream.URL}}, ModelEntries: []model.ModelEntry{{Model: "judge"}, {Model: "other-judge"}},
				CooldownDetectionRules: &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
					Enabled: true, Name: "Unavailable", StatusCodes: []int{http.StatusOK}, MessagePattern: "Service temporarily unavailable",
					Scope: model.CooldownScopeChannel, Mode: model.CooldownModeFixed, CooldownSeconds: 90,
				}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
				{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "sk-first"}, {ChannelID: cfg.ID, KeyIndex: 1, APIKey: "sk-second"},
			}); err != nil {
				t.Fatal(err)
			}
			result := server.executeChannelTestWithCooldown(ctx, cfg, 0, "sk-first", &testutil.TestChannelRequest{Model: "judge", Content: "task"}, true)
			if result["status_code"] != tc.status || result["success"] != false || result["cooldown_action"] != tc.action ||
				result["raw_response"] != tc.body {
				t.Fatalf("native failure: %+v", result)
			}
			if tc.status != tc.upstreamStatus && result["upstream_status_code"] != tc.upstreamStatus {
				t.Fatalf("native upstream status lost: %+v", result)
			}
			stored, err := server.store.GetConfig(ctx, cfg.ID)
			if err != nil || stored.IsCoolingDown(time.Now()) != tc.wantChannelCooldown {
				t.Fatalf("channel cooldown differs: config=%+v err=%v", stored, err)
			}
			keys, err := server.store.GetAPIKeys(ctx, cfg.ID)
			if err != nil || len(keys) != 2 || keys[0].IsCoolingDown(time.Now()) != tc.wantKeyCooldown || keys[1].IsCoolingDown(time.Now()) {
				t.Fatalf("key cooldown differs: keys=%+v err=%v", keys, err)
			}
			if remaining := time.Until(time.Unix(keys[0].CooldownUntil, 0)); tc.wantKeyDuration > 0 &&
				(remaining < tc.wantKeyDuration-2*time.Second || remaining > tc.wantKeyDuration+time.Second) {
				t.Fatalf("key cooldown remaining=%s, want about %s", remaining, tc.wantKeyDuration)
			}
			cooldowns, err := server.store.GetAllModelCooldowns(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(cooldowns[cfg.ID]) != 0 {
				t.Fatalf("model cooldowns=%v, want none", cooldowns[cfg.ID])
			}
		})
	}
}

/**
 * @brief 验证明文补发被本地限制时仍可诊断前一次已发出的压缩请求。
 * @param t 测试上下文。
 */
func TestSystemOneChannelTestCompressionFallbackLocalLimitPreservesResponse(t *testing.T) {
	t.Parallel()
	const rejection = `{"error":"unsupported content encoding"}`
	var calls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if got := r.Header.Get("Content-Encoding"); got != "zstd" {
			t.Errorf("Content-Encoding=%q, want zstd", got)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", "compression-rejected")
		w.WriteHeader(http.StatusUnsupportedMediaType)
		_, _ = io.WriteString(w, rejection)
	}))
	server := newInMemoryServer(t)
	ctx := context.Background()
	cfg, err := server.store.CreateConfig(ctx, &model.Config{
		Name: "judge", Enabled: true, AuthType: model.AuthTypeSystemOne, RPMLimit: 1,
		URLs: model.ChannelURLs{{URL: upstream.URL}}, ModelEntries: []model.ModelEntry{{Model: "judge"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	result := server.executeChannelTestWithCooldown(ctx, cfg, 0, "sk-first", &testutil.TestChannelRequest{
		Model: "judge", Content: strings.Repeat("task data ", 1000),
	}, true)
	headers, _ := result["response_headers"].(map[string]string)
	if calls.Load() != 1 || result["status_code"] != http.StatusTooManyRequests ||
		result["cooldown_action"] != "rpm_limited_no_cooldown" || result["upstream_status_code"] != http.StatusUnsupportedMediaType ||
		result["raw_response"] != rejection || headers["X-Request-Id"] != "compression-rejected" {
		t.Fatalf("native local limit lost upstream response: calls=%d result=%+v", calls.Load(), result)
	}
}

func TestSystemOneChannelTestLocalLimitsDoNotCooldown(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"rpm", "concurrency"} {
		t.Run(kind, func(t *testing.T) {
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"answers":{"effort":{"type":"choice","choice":"medium"}}}`)
			}))
			server := newInMemoryServer(t)
			ctx := context.Background()
			cfg := &model.Config{Name: "native-local-limit", Enabled: true, AuthType: model.AuthTypeSystemOne, URLs: model.ChannelURLs{{URL: upstream.URL}}, ModelEntries: []model.ModelEntry{{Model: "judge"}}}
			if kind == "rpm" {
				cfg.RPMLimit = 1
			} else {
				cfg.MaxConcurrency = 1
			}
			cfg, err := server.store.CreateConfig(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			// A live upstream response consumes RPM and holds its concurrency slot until Close.
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstream.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := server.doUpstreamRequest(cfg, req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = response.Body.Close() }()
			result := server.executeChannelTestWithCooldown(ctx, cfg, 0, "test-key", &testutil.TestChannelRequest{Model: "judge", Content: "task"}, true)
			if result["success"] != false || result[kind+"_limited"] != true || result["cooldown_action"] != kind+"_limited_no_cooldown" {
				t.Fatalf("native %s limit result = %+v", kind, result)
			}
			if status, _ := getResultInt(result["status_code"]); status != http.StatusTooManyRequests {
				t.Fatalf("local limit status = %d", status)
			}
		})
	}
}

func TestAnthropicOAuthChannelTestUsesAccountPlatformAndBaselineSoftware(t *testing.T) {
	srv := newTestServer(&Server{})
	credential, err := anthropicauth.ParseCredential([]byte(anthropicProxyTestCredential(t, "test-token")))
	if err != nil {
		t.Fatal(err)
	}
	credential.Fingerprint = &anthropicauth.Fingerprint{
		UserAgent: "claude-cli/2.9.999 (external, cli)", StainlessPackageVersion: "0.01.0",
		StainlessRuntimeVersion: "v18.0.0", StainlessOS: "Linux", StainlessArch: "x64",
	}
	payload, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &model.Config{Name: "admin-platform", AuthType: model.AuthTypeAnthropicOAuth, OAuthCredential: payload,
		CustomRequestRules: &model.CustomRequestRules{Headers: []model.CustomHeaderRule{
			{Action: model.RuleActionOverride, Name: "User-Agent", Value: "claude-cli/2.1.900 (external, cli)"},
			{Action: model.RuleActionOverride, Name: "X-Stainless-Package-Version", Value: "0.900.0"},
			{Action: model.RuleActionOverride, Name: "X-Stainless-OS", Value: "Windows"},
		}},
	}
	testReq := &testutil.TestChannelRequest{Model: "claude-sonnet-4-6", ClientProtocol: util.ProtocolAnthropic, Content: "hello",
		Headers: map[string]string{
			"User-Agent": "claude-cli/2.1.901 (external, cli)", "X-Stainless-Package-Version": "0.901.0",
			"X-Stainless-Runtime-Version": "v28.0.0", "X-Stainless-Runtime": "node", "X-Stainless-Lang": "js",
		},
	}
	built, plan, err := srv.buildTestUpstreamRequestPlan(context.Background(), cfg, "test-token", testReq,
		testReq.Model, util.ProtocolAnthropic, util.ProtocolAnthropic, "https://api.anthropic.com")
	if err != nil {
		t.Fatal(err)
	}
	request, cancel, err := srv.newTestUpstreamRequest(context.Background(), built, testReq, plan)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	defer func() { _ = request.Body.Close() }()
	for name, want := range map[string]string{
		"User-Agent": "claude-cli/" + anthropicCLIVersion + " (external, cli)", "X-Stainless-Package-Version": anthropicStainlessPackageVersion,
		"X-Stainless-Runtime-Version": anthropicStainlessRuntimeVersion, "X-Stainless-Runtime": "node", "X-Stainless-Lang": "js",
		"X-Stainless-OS": "Linux", "X-Stainless-Arch": "x64",
	} {
		if got := headerValueFold(request.Header, name); got != want {
			t.Errorf("%s=%q, want %q", name, got, want)
		}
	}
}
