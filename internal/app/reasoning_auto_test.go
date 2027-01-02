package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"ccLoad/internal/cursorauth"
	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	"ccLoad/internal/util"

	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

/**
 * @brief 判档服务收到的会话和原生图片附件。
 */
type reasoningAutoJudgeRequest struct {
	Conversation string                    `json:"conversation"` ///< 判档会话正文
	Levels       []string                  `json:"-"`            ///< 按请求顺序排列的档位
	Images       []reasoningAutoJudgeImage `json:"-"`            ///< state 之外的图片附件
}

/**
 * @brief System One 判档请求中的原生图片附件。
 */
type reasoningAutoJudgeImage struct {
	MediaType string `json:"mediaType"` ///< 图片 MIME 类型
	Base64    string `json:"base64"`    ///< 不含数据 URL 前缀的图片正文
}

type reasoningAutoJudgeFixture struct {
	server   *testHTTPServer
	mu       sync.Mutex
	requests []reasoningAutoJudgeRequest
	respond  func(http.ResponseWriter, *http.Request, int)
}

/**
 * @brief 启动默认模型的 System One 模拟服务。
 * @param t 测试生命周期
 * @param efforts 按请求顺序返回的档位，可带置信度
 * @return 模拟服务及其已接收的请求
 */
func newReasoningAutoJudge(t testing.TB, efforts ...string) *reasoningAutoJudgeFixture {
	return newReasoningAutoJudgeForModel(t, "judge", efforts...)
}

/**
 * @brief 启动指定实际判档模型的 System One 模拟服务。
 * @param t 测试生命周期
 * @param decisionModel 上游应收到的实际模型
 * @param efforts 按请求顺序返回的档位，可带置信度
 * @return 模拟服务及其已接收的请求
 */
func newReasoningAutoJudgeForModel(t testing.TB, decisionModel string, efforts ...string) *reasoningAutoJudgeFixture {
	t.Helper()
	judge := &reasoningAutoJudgeFixture{}
	judge.respond = func(w http.ResponseWriter, _ *http.Request, index int) {
		if index >= len(efforts) {
			t.Errorf("unexpected decision request %d; expected %d", index+1, len(efforts))
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		// "effort:confidence" adds the model's confidence score to the answer.
		choice, confidence, scored := strings.Cut(efforts[index], ":")
		answer := map[string]any{"type": "choice", "choice": choice}
		if scored {
			answer["confidence"] = json.RawMessage(confidence)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": decisionModel, "answers": map[string]any{"effort": answer},
			"usage": map[string]any{"input_tokens": 1000, "output_tokens": 100},
		})
	}
	judge.server = newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/systemone" || r.Header.Get("Authorization") != "Bearer sk-judge" {
			t.Errorf("unexpected decision request: %s %s, authorization=%q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var body struct {
			Model     string                    `json:"model"`
			State     string                    `json:"state"`
			Images    []reasoningAutoJudgeImage `json:"images"`
			Questions struct {
				Effort struct {
					Criteria json.RawMessage `json:"criteria"`
				} `json:"effort"`
			} `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode decision request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// The state carries only the conversation; the effective level stays local.
		var request reasoningAutoJudgeRequest
		state := json.NewDecoder(strings.NewReader(body.State))
		state.DisallowUnknownFields()
		if err := state.Decode(&request); err != nil {
			t.Errorf("decode decision state: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if body.Model != decisionModel || !utf8.ValidString(request.Conversation) {
			t.Errorf("invalid decision state: model=%q, valid UTF-8=%v", body.Model, utf8.ValidString(request.Conversation))
		}
		request.Images = body.Images
		gjson.ParseBytes(body.Questions.Effort.Criteria).ForEach(func(level, _ gjson.Result) bool {
			request.Levels = append(request.Levels, level.String())
			return true
		})
		judge.mu.Lock()
		index := len(judge.requests)
		judge.requests = append(judge.requests, request)
		judge.mu.Unlock()
		judge.respond(w, r, index)
	}))
	t.Cleanup(judge.server.Close)
	return judge
}

func (j *reasoningAutoJudgeFixture) snapshot() []reasoningAutoJudgeRequest {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.requests)
}

// reasoningAutoJudgedPreviousEfforts returns the effective level each judged
// business turn started from, in request order.
func reasoningAutoJudgedPreviousEfforts(t testing.TB, env *proxyTestEnv, want int) []string {
	t.Helper()
	var judged []*model.LogEntry
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		logs, err := env.store.ListLogs(context.Background(), time.Now().Add(-time.Minute), want*4+100, 0, &model.LogFilter{LogSource: model.LogSourceProxy})
		if err != nil {
			t.Fatal(err)
		}
		judged = judged[:0]
		for _, entry := range logs {
			if entry.ClientProtocol != util.ProtocolSystemOne && entry.ReasoningDecision != nil && entry.ReasoningDecision.SuggestedEffort != "" {
				judged = append(judged, entry)
			}
		}
		if len(judged) >= want {
			break
		}
	}
	if len(judged) != want {
		t.Fatalf("judged business logs=%d, want %d", len(judged), want)
	}
	slices.SortFunc(judged, func(a, b *model.LogEntry) int { return cmp.Compare(a.ID, b.ID) })
	previous := make([]string, len(judged))
	for i, entry := range judged {
		previous[i] = entry.ReasoningDecision.PreviousEffort
	}
	return previous
}

type reasoningAutoBusinessFixture struct {
	server   *testHTTPServer
	mu       sync.Mutex
	requests [][]byte
}

func newReasoningAutoBusiness(t testing.TB) *reasoningAutoBusinessFixture {
	t.Helper()
	business := &reasoningAutoBusinessFixture{}
	business.server = newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !json.Valid(body) {
			t.Errorf("invalid business request: body=%s err=%v", body, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		business.mu.Lock()
		business.requests = append(business.requests, body)
		index := len(business.requests)
		business.mu.Unlock()
		if r.URL.Path == "/v1/responses" {
			w.Header().Set("Content-Type", "text/event-stream")
			event := reasoningAutoCompletedEvent(fmt.Sprintf("resp-auto-%d", index), "business answer")
			encoded, _ := json.Marshal(event)
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", encoded)
			return
		}
		if r.URL.Path == "/v1/messages" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"msg-auto","type":"message","role":"assistant","model":"gpt-5.6-sol","content":[{"type":"text","text":"business answer"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`)
			return
		}
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected business path=%q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chat-auto","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"business answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
	}))
	t.Cleanup(business.server.Close)
	return business
}

func (b *reasoningAutoBusinessFixture) snapshot() [][]byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.requests)
}

func reasoningAutoCompletedEvent(id, text string) map[string]any {
	return map[string]any{
		"type": "response.completed", "response": map[string]any{
			"id": id, "status": "completed", "output": []any{map[string]any{
				"type": "message", "role": "assistant", "content": []any{map[string]any{
					"type": "output_text", "text": text,
				}},
			}}, "usage": map[string]any{"input_tokens": 3, "output_tokens": 2, "total_tokens": 5},
		},
	}
}

/**
 * @brief 建立按判断模型路由的代理测试环境
 * @param t 测试生命周期
 * @param judgeURL System One 判断服务地址
 * @param channels 业务渠道配置
 * @param urls 与业务渠道一一对应的上游地址
 * @return 已启用动态思考并关闭全冷却兜底的测试环境
 */
func setupReasoningAutoTestEnv(t testing.TB, judgeURL string, channels []testChannel, urls []string) *proxyTestEnv {
	t.Helper()
	if len(channels) != len(urls) {
		t.Fatal("business channel and URL counts differ")
	}
	allChannels := append([]testChannel{{
		name: "reasoning-judge", authType: model.AuthTypeSystemOne, models: "judge", apiKey: "sk-judge",
	}}, channels...)
	upstreamURLs := map[int]string{0: judgeURL}
	for i, url := range urls {
		upstreamURLs[i+1] = url
	}
	policy, err := json.Marshal(model.ReasoningAutoConfig{
		Enabled: true, DecisionModel: "judge",
		BusinessModels: []string{"gpt-5.6-sol", "gpt-5.6-luna", "gpt-6-chat-thinking", "gpt-6.3-astra", "kimi-k3", "grok-4.7", "Moonshotai/Kimi-K3", "private-chat", "claude-opus-5-6"}, TimeoutMS: 2000,
	})
	if err != nil {
		t.Fatal(err)
	}
	return setupProxyTestEnvWithSettings(t, allChannels, upstreamURLs, map[string]string{
		"reasoning_auto": string(policy), "cooldown_fallback_enabled": "false",
	})
}

func reasoningAutoChatBody(content string) map[string]any {
	return map[string]any{"model": "gpt-5.6-sol", "messages": []any{
		map[string]any{"role": "user", "content": content},
	}}
}

func reasoningAutoToolBody(outputs ...string) map[string]any {
	messages := []any{map[string]any{"role": "user", "content": "Complete the original migration without losing concurrent writes."}}
	calls := make([]any, len(outputs))
	for i := range outputs {
		calls[i] = map[string]any{"id": fmt.Sprintf("call-%d", i), "type": "function", "function": map[string]any{"name": "migration_step", "arguments": "{}"}}
	}
	messages = append(messages, map[string]any{"role": "assistant", "tool_calls": calls})
	for i, output := range outputs {
		messages = append(messages, map[string]any{"role": "tool", "tool_call_id": fmt.Sprintf("call-%d", i), "content": output})
	}
	return map[string]any{"model": "gpt-5.6-sol", "messages": messages}
}

func reasoningAutoRequest(t testing.TB, env *proxyTestEnv, path string, body any, headers map[string]string) {
	t.Helper()
	response := doProxyRequest(t, env.engine, path, body, headers)
	if response.Code != http.StatusOK {
		t.Fatalf("business request status=%d body=%s", response.Code, response.Body.String())
	}
}

func assertReasoningAutoEfforts(t testing.TB, requests [][]byte, want ...string) {
	t.Helper()
	got := make([]string, len(requests))
	for i, request := range requests {
		for _, path := range []string{"reasoning_effort", "reasoning.effort", "output_config.effort"} {
			if got[i] == "" {
				got[i] = gjson.GetBytes(request, path).String()
			}
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("upstream reasoning efforts=%v, want %v", got, want)
	}
}

func TestReasoningAutoUpgradeAndConfirmedDowngrade(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "low", "xhigh", "low:0.4", "medium:0.4")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "business", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	headers := map[string]string{"Session-Id": "changing-task"}
	messages := []any{map[string]any{"role": "user", "content": "What is 2+2?"}}
	for _, next := range []string{"", "Design a lock-free migration with rollback and concurrent writers.", "继续", "The design is settled; finish the mechanical work and report the result."} {
		if next != "" {
			messages = append(messages, map[string]any{"role": "user", "content": next})
		}
		reasoningAutoRequest(t, env, "/v1/chat/completions", map[string]any{"model": "gpt-5.6-sol", "messages": messages}, headers)
	}
	assertReasoningAutoEfforts(t, business.snapshot(), "low", "xhigh", "xhigh", "medium")
	decisions := judge.snapshot()
	if len(decisions) != 4 {
		t.Fatalf("decision calls=%d, want 4", len(decisions))
	}
	if previous := reasoningAutoJudgedPreviousEfforts(t, env, 4); !slices.Equal(previous, []string{"", "low", "xhigh", "xhigh"}) {
		t.Fatalf("previous efforts=%v", previous)
	}
	if !strings.Contains(decisions[2].Conversation, "lock-free migration") || !strings.Contains(decisions[2].Conversation, "继续") || !strings.Contains(decisions[3].Conversation, "finish the mechanical work") {
		t.Fatalf("decision lost the original task or latest instruction: %q", decisions[3].Conversation)
	}
}

/**
 * @brief 只有报了低于门槛置信度的降级需要确认；达到门槛或不报置信度的降级立即生效
 * @param t 测试上下文
 */
func TestReasoningAutoDowngradeConfirmsOnlyUnsureScores(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "xhigh", "medium:0.45", "low:0.6", "xhigh", "medium")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "business", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	headers := map[string]string{"Session-Id": "confident-downgrade"}
	messages := []any{map[string]any{"role": "user", "content": "Design a lock-free migration with rollback and concurrent writers."}}
	for _, next := range []string{"", "The design is settled; apply it.", "Now just report the test result.",
		"A concurrent writer corrupted the ledger; find out why.", "Found it; rename the variable."} {
		if next != "" {
			messages = append(messages, map[string]any{"role": "user", "content": next})
		}
		reasoningAutoRequest(t, env, "/v1/chat/completions", map[string]any{"model": "gpt-5.6-sol", "messages": messages}, headers)
	}
	assertReasoningAutoEfforts(t, business.snapshot(), "xhigh", "xhigh", "low", "xhigh", "medium")
}

/**
 * @brief 保存按模型判断的配置后立即更新后续请求，不重启服务
 * @param t 测试上下文
 */
func TestReasoningAutoSettingAppliesWithoutRestart(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "high")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "business", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	restarted := make(chan struct{}, 2)
	env.server.SetRestartFunc(func() { restarted <- struct{}{} })
	save := func(cfg model.ReasoningAutoConfig) {
		t.Helper()
		policy, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		w := batchUpdateSetting(t, env.server, reasoningAutoSettingKey, string(policy))
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "重启") {
			t.Fatalf("save status=%d body=%s", w.Code, w.Body.String())
		}
	}
	policy := model.ReasoningAutoConfig{Enabled: false, DecisionModel: "judge",
		BusinessModels: []string{"gpt-5.6-sol"}, TimeoutMS: 2000}
	headers := map[string]string{"Session-Id": "hot-reload"}

	save(policy)
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Prove the scheduler never deadlocks."), headers)
	policy.Enabled = true
	save(policy)
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Prove the scheduler never deadlocks."), headers)

	assertReasoningAutoEfforts(t, business.snapshot(), "", "high")
	if calls := len(judge.snapshot()); calls != 1 {
		t.Fatalf("decision calls=%d, want 1", calls)
	}
	assertNoRestart(t, restarted)
}

/**
 * @brief 验证动态判断使用模型目录等级，low/high/max 模型按五档判断后换算发送
 * @param t 测试生命周期
 */
func TestReasoningAutoDecisionOffersCatalogLevels(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		model, choice, sent string
		levels              []string
	}{
		{"gpt-5.6-sol", "max", "max", []string{"low", "medium", "high", "xhigh", "max"}},
		{"gpt-6-chat-thinking", "max", "max", []string{"low", "medium", "high", "xhigh", "max"}},
		{"kimi-k3", "low", "low", []string{"low", "medium", "high", "xhigh", "max"}},
		{"kimi-k3", "medium", "high", []string{"low", "medium", "high", "xhigh", "max"}},
		{"kimi-k3", "high", "high", []string{"low", "medium", "high", "xhigh", "max"}},
		{"kimi-k3", "xhigh", "max", []string{"low", "medium", "high", "xhigh", "max"}},
		{"grok-4.7", "xhigh", "xhigh", []string{"low", "medium", "high", "xhigh"}},
		// Vendor prefix and case do not hide the catalog entry.
		{"Moonshotai/Kimi-K3", "max", "max", []string{"low", "medium", "high", "xhigh", "max"}},
	} {
		t.Run(tc.model+"/"+tc.choice, func(t *testing.T) {
			t.Parallel()
			judge := newReasoningAutoJudge(t, tc.choice)
			business := newReasoningAutoBusiness(t)
			env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
				name: "business", upstreamProtocol: "openai", models: tc.model,
			}}, []string{business.server.URL})
			body := reasoningAutoChatBody("Prove the scheduler never deadlocks under any interleaving.")
			body["model"] = tc.model
			reasoningAutoRequest(t, env, "/v1/chat/completions", body, nil)
			assertReasoningAutoEfforts(t, business.snapshot(), tc.sent)
			decisions := judge.snapshot()
			if len(decisions) != 1 || !slices.Equal(decisions[0].Levels, tc.levels) {
				t.Fatalf("decision levels=%v, want %v for %s", decisions, tc.levels, tc.model)
			}
		})
	}
}

/**
 * @brief 等级目录未收录的业务模型不调用判断模型，请求体保持客户端原值
 * @param t 测试生命周期
 */
func TestReasoningAutoSkipsModelWithoutKnownLevels(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "low")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "business", upstreamProtocol: "openai", models: "private-chat",
	}}, []string{business.server.URL})
	headers := map[string]string{"Session-Id": "unknown-levels"}
	for range 2 {
		body := reasoningAutoChatBody("Prove the scheduler never deadlocks under any interleaving.")
		body["model"], body["reasoning_effort"] = "private-chat", "high"
		reasoningAutoRequest(t, env, "/v1/chat/completions", body, headers)
	}
	assertReasoningAutoEfforts(t, business.snapshot(), "high", "high")
	if got := len(judge.snapshot()); got != 0 {
		t.Fatalf("decision calls=%d, want none for a model without known levels", got)
	}
	entry := waitForProxyLogMatching(t, env, func(entry *model.LogEntry) bool {
		return entry.ClientProtocol != util.ProtocolSystemOne && entry.ReasoningDecision != nil
	})
	if decision := entry.ReasoningDecision; decision.Status != "skipped" || decision.Reason != "unknown_model_capability" {
		t.Fatalf("reasoning decision=%+v, want skipped unknown_model_capability", decision)
	}
}

/**
 * @brief 验证动态思考使用可见 Cursor 目标的等级，并按账号能力写入 SDK 请求。
 * @param t 测试生命周期。
 */
func TestReasoningAutoCursorCatalogUsesVisibleRedirects(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "xhigh")
	const target = "cursor-reasoning@1m-fast"
	credential, err := (&cursorauth.Credential{AccessToken: "session", APIKey: "cursor-key", EffortLevels: map[string][]string{
		target: {"low", "xhigh"}, "cursor-disabled-row": {"low"}, "cursor-without-effort": {},
	}}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{
		{name: "cursor", authType: model.AuthTypeCursorOAuth, oauthCredential: credential, upstreamProtocol: "openai", priority: 100,
			modelEntries: []model.ModelEntry{
				{Model: "private-chat", RedirectModel: target},
				{Model: "private-chat", RedirectModel: "cursor-disabled-row", Disabled: true},
				{Model: "gpt-5.6-sol", RedirectModel: "cursor-without-effort"},
			}},
		{name: "static", upstreamProtocol: "openai", models: "private-chat"},
	}, []string{"https://unused.invalid", "https://unused.invalid"})
	runner := &fakeCursorRunner{text: "answer"}
	env.server.cursorRunner = runner

	body := map[string]any{"model": "private-chat", "thinking": map[string]any{"type": "adaptive"}, "output_config": map[string]any{"effort": "low"},
		"messages": []map[string]string{{"role": "user", "content": "Prove that all interleavings are safe."}}}
	headers := map[string]string{"anthropic-version": "2023-06-01"}
	reasoningAutoRequest(t, env, "/v1/messages", body, headers)
	if len(judge.snapshot()) != 0 || runner.model != target || runner.request.Effort != "low" {
		t.Fatalf("mixed routes sent model=%q effort=%q and %d judgments", runner.model, runner.request.Effort, len(judge.snapshot()))
	}
	headers["X-Ccload-Channel"] = "cursor"
	reasoningAutoRequest(t, env, "/v1/messages", body, headers)
	if decisions := judge.snapshot(); len(decisions) != 1 || !slices.Equal(decisions[0].Levels, []string{"low", "xhigh"}) {
		t.Fatalf("decision request = %+v, want low and xhigh", decisions)
	}
	if runner.model != target || runner.request.Effort != "xhigh" {
		t.Fatalf("SDK received model=%q effort=%q, want %q xhigh", runner.model, runner.request.Effort, target)
	}
	body["model"] = "gpt-5.6-sol"
	reasoningAutoRequest(t, env, "/v1/messages", body, headers)
	if len(judge.snapshot()) != 1 || runner.model != "cursor-without-effort" || runner.request.Effort != "low" {
		t.Fatalf("model without effort sent model=%q effort=%q and %d judgments", runner.model, runner.request.Effort, len(judge.snapshot()))
	}
}

/**
 * @brief 会话换用较窄的 Cursor 候选集合时，复用等级也受共同档位限制。
 * @param t 测试生命周期。
 */
func TestReasoningAutoCursorCatalogClampsReusedEffort(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "xhigh")
	const wide = `{"type":"cursor","access_token":"session-wide","api_key":"key-wide","effort_levels":{"gpt-5.6-sol":["low","high","xhigh"]}}`
	const narrow = `{"type":"cursor","access_token":"session-narrow","api_key":"key-narrow","effort_levels":{"gpt-5.6-sol":["low","high"]}}`
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{
		{name: "wide", authType: model.AuthTypeCursorOAuth, oauthCredential: wide, upstreamProtocol: "openai", models: "gpt-5.6-sol", priority: 100},
		{name: "narrow", authType: model.AuthTypeCursorOAuth, oauthCredential: narrow, upstreamProtocol: "openai", models: "gpt-5.6-sol"},
	}, []string{"https://unused.invalid", "https://unused.invalid"})
	var efforts []string
	env.server.cursorRunner = cursorRunnerFunc(func(_ context.Context, credential *cursorauth.Credential, request cursorauth.Request) (<-chan cursorauth.Event, error) {
		if credential.APIKey != "key-wide" {
			t.Fatalf("selected Cursor credential %q, want wide channel", credential.APIKey)
		}
		efforts = append(efforts, request.Effort)
		return cursorUsageEventsRunner{{SentEffort: &request.Effort}, {Text: "answer", Done: true}}.Run(t.Context(), credential, request)
	})
	headers := map[string]string{"Session-Id": "cursor-limits-reused", "X-Ccload-Channel": "wide"}
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Check every writer."), headers)
	delete(headers, "X-Ccload-Channel")
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoToolBody("All writers enumerated."), headers)
	if len(judge.snapshot()) != 1 || !slices.Equal(efforts, []string{"xhigh", "high"}) {
		t.Fatalf("received efforts %v and %d judgment requests; want xhigh then reused high", efforts, len(judge.snapshot()))
	}
}

// The live request list shows the level actually sent, with the client's own
// level alongside only when the automatic decision changed it.
func TestReasoningAutoActiveRequestShowsSentEffort(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "xhigh")
	var envRef atomic.Pointer[proxyTestEnv]
	var seen []*ActiveRequest
	business := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		seen = envRef.Load().server.activeRequests.List()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chat-auto","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
	}))
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "business", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.URL})
	envRef.Store(env)
	body := reasoningAutoChatBody("Prove the scheduler never deadlocks under any interleaving.")
	body["reasoning_effort"] = "low"
	reasoningAutoRequest(t, env, "/v1/chat/completions", body, nil)
	if len(seen) != 1 || seen[0].ThinkingEffort != "xhigh" || seen[0].ClientEffort != "low" {
		t.Fatalf("active requests=%+v, want sent xhigh with client low", seen)
	}
}

// An unsure answer is recorded but decides nothing: the client's own level or
// the session's established level stands, and the next turn asks again.
func TestReasoningAutoLowConfidenceKeepsLevel(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "medium:0.1", "high:0.9", "low:0.2", "low:0.4")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "business", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	headers := map[string]string{"Session-Id": "low-confidence"}
	messages := []any{map[string]any{"role": "user", "content": "Explain this error."}}
	reasoningAutoRequest(t, env, "/v1/chat/completions", map[string]any{"model": "gpt-5.6-sol", "messages": messages, "reasoning_effort": "xhigh"}, headers)
	entry := waitForProxyLogMatching(t, env, func(entry *model.LogEntry) bool {
		return entry.ClientProtocol != util.ProtocolSystemOne && entry.ReasoningDecision != nil && entry.ReasoningDecision.Reason == "low_confidence"
	})
	if decision := entry.ReasoningDecision; decision.Status != "fallback" || decision.SuggestedEffort != "medium" ||
		decision.Confidence == nil || *decision.Confidence != 0.1 || decision.AppliedEffort != "" {
		t.Fatalf("low confidence decision=%+v", decision)
	}
	for _, next := range []string{"Redesign the storage engine for concurrent writers.", "继续"} {
		messages = append(messages, map[string]any{"role": "user", "content": next})
		reasoningAutoRequest(t, env, "/v1/chat/completions", map[string]any{"model": "gpt-5.6-sol", "messages": messages}, headers)
	}
	// A tool continuation would reuse the level; the unsure turn forces a new decision.
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoToolBody("completed"), headers)
	assertReasoningAutoEfforts(t, business.snapshot(), "xhigh", "high", "high", "high")
	decisions := judge.snapshot()
	if len(decisions) != 4 {
		t.Fatalf("decisions=%d, want 4", len(decisions))
	}
	if previous := reasoningAutoJudgedPreviousEfforts(t, env, 4); previous[3] != "high" {
		t.Fatalf("previous efforts=%v", previous)
	}
}

/**
 * @brief SubQ 各档使用同一置信度门槛，复用判定时沿用原模型的门槛
 * @param t 测试上下文
 */
func TestReasoningAutoSubQConfidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		modelName, effort, want string
		confidence              float64
	}{
		{"subq-snap-1.3", "high", "high", 0.275},
		{"subq-snap-1.3", "high", "low", 0.274},
		{"subq-snap-1.3", "medium", "medium", 0.29},
		{"subq-snap-1.3", "xhigh", "xhigh", 0.29},
		{"jev-latest", "high", "low", 0.29},
		{"vllm-sr/d3-ultra", "high", "low", 0.29},
	} {
		t.Run(fmt.Sprintf("%s/%s/%g", tc.modelName, tc.effort, tc.confidence), func(t *testing.T) {
			var calls atomic.Int32
			judge := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = fmt.Fprintf(w, `{"answers":{"effort":{"type":"choice","choice":%q,"confidence":%g}}}`, tc.effort, tc.confidence)
			}))
			t.Cleanup(judge.Close)
			business := newReasoningAutoBusiness(t)
			env := setupReasoningAutoTestEnv(t, judge.URL, []testChannel{{name: "business", upstreamProtocol: "openai", models: "gpt-5.6-sol"}}, []string{business.server.URL})
			updateReasoningTestChannel(t, env, 1, func(cfg *model.Config) {
				cfg.ModelEntries[0].RedirectModel = tc.modelName
			})
			body := reasoningAutoChatBody("Review the proposed migration.")
			body["reasoning_effort"] = "low"
			for range 2 {
				reasoningAutoRequest(t, env, "/v1/chat/completions", body, nil)
			}
			assertReasoningAutoEfforts(t, business.snapshot(), tc.want, tc.want)
			if calls.Load() != 1 {
				t.Fatalf("decision calls=%d, want 1", calls.Load())
			}
		})
	}
}

func TestReasoningAutoToolContinuationAndParallelFailure(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "high", "xhigh", "high:0.4", "xhigh")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "tools", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	headers := map[string]string{"Session-Id": "tool-chain"}
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Plan a migration with concurrent writes."), headers)
	for turn := range 3 {
		reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoToolBody(fmt.Sprintf("completed mechanical step %d", turn)), headers)
		want := 1
		if turn == 2 {
			want = 2
		}
		if got := len(judge.snapshot()); got != want {
			t.Fatalf("after tool continuation %d decision calls=%d, want %d", turn+1, got, want)
		}
	}
	// The failing result is earlier in the same parallel batch, before a successful result.
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoToolBody("write failed: conflicting concurrent migration", "read completed successfully"), headers)
	assertReasoningAutoEfforts(t, business.snapshot(), "high", "high", "high", "xhigh", "xhigh")
	if got := len(judge.snapshot()); got != 3 {
		t.Fatalf("parallel tool failure did not trigger early reevaluation: calls=%d", got)
	}
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoToolBody("new requirement: preserve availability during rollback"), headers)
	assertReasoningAutoEfforts(t, business.snapshot(), "high", "high", "high", "xhigh", "xhigh", "xhigh")
	if got := len(judge.snapshot()); got != 4 {
		t.Fatalf("new tool constraint did not trigger early reevaluation: calls=%d", got)
	}
}

func TestReasoningAutoNullToolContentKeepsReevaluation(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "low", "high", "xhigh")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "null-tool-content", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	headers := map[string]string{"Session-Id": "null-tool-content"}
	body := reasoningAutoToolBody("completed")
	messages := body["messages"].([]any)
	messages[1].(map[string]any)["content"] = nil
	reasoningAutoRequest(t, env, "/v1/chat/completions", body, headers)
	messages[2].(map[string]any)["content"] = "migration failed: conflicting writes"
	reasoningAutoRequest(t, env, "/v1/chat/completions", body, headers)
	body["messages"] = append(messages, map[string]any{"role": "user", "content": "Redesign the migration to preserve all concurrent writes."})
	reasoningAutoRequest(t, env, "/v1/chat/completions", body, headers)
	assertReasoningAutoEfforts(t, business.snapshot(), "low", "high", "xhigh")
	decisions := judge.snapshot()
	if len(decisions) != 3 {
		t.Fatalf("decision requests=%d, want 3", len(decisions))
	}
	if !strings.Contains(decisions[1].Conversation, "migration_step") || !strings.Contains(decisions[1].Conversation, "conflicting writes") {
		t.Fatalf("decision lost tool call or failure context: %s", decisions[1].Conversation)
	}
}

// Tool content is judged by its first text line, array or string: a
// marker deep in a dump is not a failure, a failing status line is.
func TestReasoningAutoArrayToolContentUsesFirstLine(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "low", "high", "xhigh")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "array-tool-content", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	headers := map[string]string{"Session-Id": "array-tool-content"}
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Run the migration."), headers)
	body := reasoningAutoToolBody("")
	messages := body["messages"].([]any)
	tool := messages[2].(map[string]any)
	tool["content"] = []any{map[string]any{"type": "text", "text": "read migrate.log\n2026-10-10 step 3 failed: retried"}}
	reasoningAutoRequest(t, env, "/v1/chat/completions", body, headers)
	tool["content"] = []any{map[string]any{"type": "text", "text": "migration failed: conflicting writes\nstack trace"}}
	reasoningAutoRequest(t, env, "/v1/chat/completions", body, headers)
	// Coded compiler diagnostics (rustc error[E0382]:) are a failing status line too.
	tool["content"] = "error[E0382]: borrow of moved value: `snapshot`\n --> src/raft.rs:12:5"
	reasoningAutoRequest(t, env, "/v1/chat/completions", body, headers)
	assertReasoningAutoEfforts(t, business.snapshot(), "low", "low", "high", "xhigh")
}

/**
 * @brief Identify the real task even when injected context precedes it in the retained conversation.
 * @param t Test case.
 */
func TestReasoningAutoCodexOriginalTaskSkipsInjectedContext(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "high")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "codex-injected", upstreamProtocol: "codex", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	message := func(role, kind, text string) map[string]any {
		return map[string]any{"type": "message", "role": role, "content": []any{map[string]any{"type": kind, "text": text}}}
	}
	reasoningAutoRequest(t, env, "/v1/responses", map[string]any{"model": "gpt-5.6-sol", "stream": true, "input": []any{
		message("user", "input_text", "# AGENTS.md instructions for /repo\n\nUse gofmt."),
		message("user", "input_text", "<environment_context>\n  <cwd>/repo</cwd>\n</environment_context>"),
		message("user", "input_text", "Migrate the billing ledger without downtime."),
		message("assistant", "output_text", strings.Repeat("progress ", 4*1024)),
		message("user", "input_text", "continue"),
	}}, map[string]string{"Session-Id": "codex-injected"})
	decisions := judge.snapshot()
	if len(decisions) != 1 || !strings.Contains(decisions[0].Conversation, "original task: Migrate the billing ledger") {
		t.Fatalf("truncated decision lost the real original task: %+v", decisions)
	}
}

// Codex CLI leads with additional_tools and may end a turn with
// configuration_update; neither makes the context incomplete or hides user input.
func TestReasoningAutoCodexMetadataItems(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "low", "xhigh")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "codex-metadata", upstreamProtocol: "codex", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	message := func(role, kind, text string) map[string]any {
		return map[string]any{"type": "message", "role": role, "content": []any{map[string]any{"type": kind, "text": text}}}
	}
	input := []any{
		map[string]any{"type": "additional_tools", "role": "developer", "tools": []any{map[string]any{
			"type": "custom", "name": "exec", "description": "Run JavaScript code to orchestrate tool calls"}}},
		message("user", "input_text", "Review the uncommitted changes."),
		map[string]any{"type": "configuration_update", "reasoning": map[string]any{"effort": "high"}},
	}
	headers := map[string]string{"Session-Id": "codex-metadata"}
	reasoningAutoRequest(t, env, "/v1/responses", map[string]any{"model": "gpt-5.6-sol", "stream": true, "input": input}, headers)
	input = append(input,
		message("assistant", "output_text", "The changes look fine."),
		message("user", "input_text", "Now redesign the ledger migration for zero downtime."),
		map[string]any{"type": "configuration_update", "reasoning": map[string]any{"effort": "high"}},
	)
	reasoningAutoRequest(t, env, "/v1/responses", map[string]any{"model": "gpt-5.6-sol", "stream": true, "input": input}, headers)
	assertReasoningAutoEfforts(t, business.snapshot(), "low", "xhigh")
	decisions := judge.snapshot()
	if len(decisions) != 2 {
		t.Fatalf("decision requests=%d, want 2", len(decisions))
	}
	if strings.Contains(decisions[0].Conversation, "orchestrate tool calls") || !strings.Contains(decisions[0].Conversation, "Review the uncommitted changes.") {
		t.Fatalf("decision context mishandled Codex metadata items: %s", decisions[0].Conversation)
	}
}

/**
 * @brief 验证 HTTP Responses 识别实际模型支持的 Persistent、续接配置更新及主动切回普通档位。
 * @param t 测试生命周期。
 */
func TestReasoningAutoCodexPersistentHTTP(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "xhigh", "high", "low")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "codex", upstreamProtocol: "codex", modelEntries: []model.ModelEntry{
			{Model: "gpt-6.3-astra"}, {Model: "gpt-5.6-sol", RedirectModel: "gpt-6.3-astra"}, {Model: "gpt-5.6-luna"},
		},
	}}, []string{business.server.URL})
	const disabled = `{"effort":"disabled"}`
	const persistent = `{"experimental":{"persistent":{"deadline":"24h"}}}`
	const enable = `{"type":"configuration_update","reasoning":{"effort":"disabled"}}`
	const invalid = `{"type":"configuration_update","reasoning":{"effort":42}}`
	const ordinary = `{"type":"configuration_update","reasoning":{"effort":"medium"}}`
	const withFormat = `{"type":"configuration_update","reasoning":{"effort":"medium"},"text":{"format":{"type":"text"}}}`
	steps := []struct {
		name, model, reasoning, previousID string
		updates                            []string
		wantEffort                         string
		wantCalls                          int
	}{
		{name: "baseline", model: "gpt-6.3-astra", reasoning: disabled, wantEffort: "disabled"},
		{name: "experimental", model: "gpt-6.3-astra", reasoning: persistent},
		{name: "alias update", model: "gpt-5.6-sol", updates: []string{enable, invalid}},
		{name: "inherits update", model: "gpt-5.6-sol", previousID: "resp-auto-3"},
		{name: "ordinary update cancels Persistent", model: "gpt-5.6-sol", previousID: "resp-auto-4", updates: []string{ordinary, withFormat}, wantEffort: "xhigh", wantCalls: 1},
		{name: "unsupported model", model: "gpt-5.6-luna", reasoning: disabled, wantEffort: "high", wantCalls: 2},
		{name: "auto suffix clears baseline", model: "gpt-6.3-astra(auto)", reasoning: disabled, wantEffort: "low", wantCalls: 3},
	}
	for i, step := range steps {
		input := []any{map[string]any{"type": "message", "role": "user", "content": fmt.Sprintf("Continue the migration, step %d.", i+1)}}
		for _, update := range step.updates {
			input = append(input, json.RawMessage(update))
		}
		body := map[string]any{"model": step.model, "stream": true, "input": input}
		if step.reasoning != "" {
			body["reasoning"] = json.RawMessage(step.reasoning)
		}
		if step.reasoning == persistent {
			body["tools"] = []any{map[string]any{"type": "clock"}}
		}
		if step.previousID != "" {
			body["previous_response_id"] = step.previousID
		}
		reasoningAutoRequest(t, env, "/v1/responses", body, map[string]string{"Session-Id": "persistent-http"})
		if got := len(judge.snapshot()); got != step.wantCalls {
			t.Fatalf("%s: decisions=%d, want %d", step.name, got, step.wantCalls)
		}
		sent := business.snapshot()
		if len(sent) != i+1 {
			t.Fatalf("%s: business requests=%d, want %d", step.name, len(sent), i+1)
		}
		actual := gjson.ParseBytes(sent[i])
		if got := actual.Get("reasoning.effort").Str; got != step.wantEffort {
			t.Fatalf("%s: sent effort=%q, want %q; body=%s", step.name, got, step.wantEffort, sent[i])
		}
		if step.reasoning == persistent && (actual.Get("reasoning.experimental.persistent.deadline").Str != "24h" || actual.Get("tools.0.type").Str != "clock") {
			t.Fatalf("experimental Persistent object or clock tool changed: %s", sent[i])
		}
		if step.model == "gpt-5.6-sol" && actual.Get("model").Str != "gpt-6.3-astra" {
			t.Fatalf("alias did not route to the Persistent-capable model: %s", sent[i])
		}
		if step.wantCalls > 0 && len(step.updates) > 0 {
			// The judged level replaces every client effort update, replayed ones included.
			updates := actual.Get(`input.#(type=="configuration_update")#`).Raw
			if want := `[{"type":"configuration_update","text":{"format":{"type":"text"}}}]`; updates != want {
				t.Fatalf("%s: updates=%s, want %s", step.name, updates, want)
			}
		} else {
			for j, update := range step.updates {
				field := fmt.Sprintf("input.%d.reasoning.effort", j+1)
				if got, want := actual.Get(field).Value(), gjson.Get(update, "reasoning.effort").Value(); got != want {
					t.Fatalf("%s: %s=%v, want %v; body=%s", step.name, field, got, want, sent[i])
				}
			}
		}
	}
	entry := waitForProxyLogMatching(t, env, func(entry *model.LogEntry) bool {
		return entry.ClientProtocol != util.ProtocolSystemOne && entry.ReasoningDecision != nil && entry.ReasoningDecision.SuggestedEffort == "xhigh"
	})
	if entry == nil || entry.ThinkingEffort != "xhigh" || entry.ReasoningDecision.AppliedEffort != "xhigh" || entry.ReasoningDecision.Reason != "" {
		t.Fatalf("automatic level did not replace the ordinary update: %+v", entry)
	}
}

/**
 * @brief 手动禁用原生 URL 后，仅剩的 Chat 路由应继续正常判档。
 * @param t 测试生命周期。
 */
func TestReasoningAutoCodexPersistentDisabledURL(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "high")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "mixed", upstreamProtocol: "openai", models: "gpt-6.3-astra",
	}}, []string{business.server.URL})
	ctx := context.Background()
	cfg, err := env.store.GetConfig(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	const native = "https://disabled.example.com"
	cfg.URLs = append(cfg.URLs, model.ChannelURL{URL: native, Protocols: []string{"codex"}})
	env.server.urlSelector.DisableURL(cfg.ID, native)
	if _, err := env.store.UpdateConfig(ctx, cfg.ID, cfg); err != nil {
		t.Fatal(err)
	}
	reasoningAutoRequest(t, env, "/v1/responses", map[string]any{
		"model": "gpt-6.3-astra", "input": "Review the migration.", "reasoning": map[string]string{"effort": "disabled"},
	}, nil)
	assertReasoningAutoEfforts(t, business.snapshot(), "high")
}

// Codex multi-agent v2 delivers tasks and reports as agent_message items whose
// payload may be encrypted; they are conversation, not unknown items.
func TestReasoningAutoCodexAgentMessages(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "high", "xhigh")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "codex-agents", upstreamProtocol: "codex", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	part := func(kind, value string) map[string]any { return map[string]any{"type": kind, "text": value} }
	agentMessage := func(author, recipient string, content ...any) map[string]any {
		return map[string]any{"type": "agent_message", "author": author, "recipient": recipient, "content": content}
	}
	input := []any{
		map[string]any{"type": "message", "role": "user", "content": []any{part("input_text", "Review the uncommitted changes.")}},
		agentMessage("/root", "/root/storage_review", part("input_text", "Message Type: NEW_TASK\nTask name: /root/storage_review\nSender: /root\nPayload:\n"),
			map[string]any{"type": "encrypted_content", "encrypted_content": "gAAAAABqy1lo" + strings.Repeat("Ab0-", 120) + "=="}),
	}
	headers := map[string]string{"Session-Id": "codex-root", "Thread-Id": "storage-review"}
	reasoningAutoRequest(t, env, "/v1/responses", map[string]any{"model": "gpt-5.6-sol", "stream": true, "input": input}, headers)
	input = append(input,
		agentMessage("/root/web_review", "/root/storage_review", part("input_text", "Message Type: FINAL_ANSWER\nTask name: /root/storage_review\nSender: /root/web_review\nPayload:\nNo frontend findings.")),
		map[string]any{"type": "function_call", "call_id": "call_1", "name": "shell", "arguments": `{"command":"go test ./internal/storage"}`},
		map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "Exit code: 1\nFAIL hybrid_store_test.go"},
	)
	reasoningAutoRequest(t, env, "/v1/responses", map[string]any{"model": "gpt-5.6-sol", "stream": true, "input": input}, headers)
	assertReasoningAutoEfforts(t, business.snapshot(), "high", "xhigh")
	decisions := judge.snapshot()
	if len(decisions) != 2 {
		t.Fatalf("decision requests=%d, want 2 (agent messages must not mark context incomplete)", len(decisions))
	}
	first, second := decisions[0].Conversation, decisions[1].Conversation
	if !strings.Contains(first, "Task name: /root/storage_review") || !strings.Contains(first, "[encrypted]") || strings.Contains(first, "gAAAAA") ||
		!strings.Contains(second, "No frontend findings.") {
		t.Fatalf("agent messages mishandled: first=%s\nsecond=%s", first, second)
	}
}

/**
 * @brief Defer judgment of an encrypted subagent task until readable evidence arrives.
 * @param t Test case.
 */
func TestReasoningAutoCodexEncryptedSubagentTask(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "high", "medium", "low")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "codex-subagent", upstreamProtocol: "codex", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	text := func(value string) map[string]any { return map[string]any{"type": "input_text", "text": value} }
	input := []any{
		map[string]any{"type": "message", "role": "user", "content": []any{text("# AGENTS.md instructions for /repo\n\nUse gofmt.")}},
		map[string]any{"type": "agent_message", "author": "/root", "recipient": "/root/storage_review", "content": []any{
			text("Message Type: NEW_TASK\nTask name: /root/storage_review\nSender: /root\nPayload:\n"),
			map[string]any{"type": "encrypted_content", "encrypted_content": "gAAAAABqy1lo" + strings.Repeat("Ab0-", 120) + "=="},
		}},
	}
	request := func(thread string, input []any) {
		reasoningAutoRequest(t, env, "/v1/responses", map[string]any{
			"model": "gpt-5.6-sol", "stream": true, "input": input, "reasoning": map[string]string{"effort": "xhigh"},
		}, map[string]string{"Session-Id": "codex-root", "Thread-Id": thread})
	}
	request("encrypted", input)
	if got := len(judge.snapshot()); got != 0 {
		t.Fatalf("encrypted task without readable evidence made %d decision requests, want 0", got)
	}
	assertReasoningAutoEfforts(t, business.snapshot(), "xhigh")
	entry := waitForProxyLogMatching(t, env, func(e *model.LogEntry) bool { return e.ReasoningDecision != nil })
	if d := entry.ReasoningDecision; d.Status != "skipped" || d.Reason != "encrypted_task" || d.ContextIncomplete || d.ClientEffort != "xhigh" {
		t.Fatalf("encrypted task log metadata=%+v", d)
	}
	for i, output := range []string{"Found the migration test.", "The migration test passed."} {
		callID := fmt.Sprintf("call-%d", i)
		input = append(input,
			map[string]any{"type": "function_call", "call_id": callID, "name": "shell", "arguments": "{}"},
			map[string]any{"type": "function_call_output", "call_id": callID, "output": output},
		)
		request("encrypted", input)
	}
	assertReasoningAutoEfforts(t, business.snapshot(), "xhigh", "high", "high")
	decisions := judge.snapshot()
	if len(decisions) != 1 || !strings.Contains(decisions[0].Conversation, "Found the migration test.") {
		t.Fatalf("expected one decision on the first readable tool result, got %+v", decisions)
	}
	request("plaintext", []any{input[0], map[string]any{
		"type": "agent_message", "author": "/root", "recipient": "/root/storage_review", "content": []any{
			text("Message Type: NEW_TASK\nTask name: /root/storage_review\nSender: /root\nPayload:\nReview the storage migration."),
		},
	}})
	assertReasoningAutoEfforts(t, business.snapshot(), "xhigh", "high", "high", "medium")
	decisions = judge.snapshot()
	if len(decisions) != 2 || !strings.Contains(decisions[1].Conversation, "Review the storage migration.") {
		t.Fatalf("expected judgment of the plaintext task, got %+v", decisions)
	}
	// An encrypted follow-up adds no evidence. A readable one can replace the missing task.
	followup := func(payload string) map[string]any {
		return map[string]any{"type": "agent_message", "author": "/root", "recipient": "/root/storage_review", "content": []any{
			text("Message Type: MESSAGE\nTask name: /root/storage_review\nSender: /root\nPayload:\n" + payload),
			map[string]any{"type": "encrypted_content", "encrypted_content": "opaque"},
		}}
	}
	request("followup", []any{input[1], followup("")})
	request("followup", []any{input[1], followup("Only list the migration files.")})
	assertReasoningAutoEfforts(t, business.snapshot()[4:], "xhigh", "low")
}

/**
 * @brief Preserve a parent task when the subagent has only injected user messages.
 * @param t Test case.
 */
func TestReasoningAutoCodexSubagentTaskSurvivesTruncation(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "high")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "codex-subagent", upstreamProtocol: "codex", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	text := func(value string) map[string]any { return map[string]any{"type": "input_text", "text": value} }
	encrypted := map[string]any{"type": "encrypted_content", "encrypted_content": "gAAAAABqy1lo" + strings.Repeat("Ab0-", 120) + "=="}
	agentMessage := func(author, header string) map[string]any {
		return map[string]any{"type": "agent_message", "author": author, "recipient": "/root/storage_review",
			"content": []any{text(header + "Task name: /root/storage_review\nSender: " + author + "\nPayload:\n"), encrypted}}
	}
	input := []any{
		map[string]any{"type": "message", "role": "user", "content": []any{text("# AGENTS.md instructions for /repo\n\nUse gofmt.")}},
		agentMessage("/root", "Message Type: NEW_TASK\n"),
		map[string]any{"type": "function_call", "call_id": "call_1", "name": "shell", "arguments": `{"command":"rg -n state"}`},
		map[string]any{"type": "function_call_output", "call_id": "call_1", "output": strings.Repeat("internal/app/reasoning_state.go: match\n", 1200)},
		agentMessage("/root/web_review", "Message Type: MESSAGE\n"),
		agentMessage("/root", "Message Type: MESSAGE\n"),
	}
	headers := map[string]string{"Session-Id": "codex-root", "Thread-Id": "storage-review"}
	reasoningAutoRequest(t, env, "/v1/responses", map[string]any{"model": "gpt-5.6-sol", "stream": true, "input": input}, headers)
	decisions := judge.snapshot()
	if len(decisions) != 1 {
		t.Fatalf("decision requests=%d, want 1", len(decisions))
	}
	conversation := decisions[0].Conversation
	if !strings.Contains(conversation, "original task: Message Type: NEW_TASK\nTask name: /root/storage_review") ||
		!strings.Contains(conversation, "latest user request: Message Type: MESSAGE\nTask name: /root/storage_review\nSender: /root\n") ||
		strings.Count(conversation, "Message Type: NEW_TASK") != 1 {
		t.Fatal("subagent context lost or duplicated the parent task or mislabeled the follow-up")
	}
}

// Codex prewarms a session with generate:false and no user input. It is not a
// turn: no decision, the client's level is sent, and session state is untouched.
func TestReasoningAutoPrewarmLeavesStateUntouched(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "high")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "codex-prewarm", upstreamProtocol: "codex", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	headers := map[string]string{"Session-Id": "codex-prewarm"}
	input := []any{map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "Fix the flaky migration test."}}}}
	request := func(body map[string]any) {
		body["model"], body["stream"] = "gpt-5.6-sol", true
		reasoningAutoRequest(t, env, "/v1/responses", body, headers)
	}
	request(map[string]any{"input": input})
	for i := range 2 {
		input = append(input,
			map[string]any{"type": "function_call", "call_id": fmt.Sprintf("call-%d", i), "name": "shell", "arguments": "{}"},
			map[string]any{"type": "function_call_output", "call_id": fmt.Sprintf("call-%d", i), "output": "ok"})
		if i == 1 {
			request(map[string]any{"generate": false, "reasoning": map[string]any{"effort": "low"}, "input": []any{
				map[string]any{"type": "message", "role": "developer", "content": []any{map[string]any{"type": "input_text", "text": "You are Codex."}}}}})
		}
		request(map[string]any{"input": input})
	}
	assertReasoningAutoEfforts(t, business.snapshot(), "high", "high", "low", "high")
	if got := len(judge.snapshot()); got != 1 {
		t.Fatalf("decision calls=%d, want 1: prewarm must neither call nor force a re-decision", got)
	}
	entry := waitForProxyLogMatching(t, env, func(e *model.LogEntry) bool {
		return e.ReasoningDecision != nil && e.ReasoningDecision.Reason == "prewarm"
	})
	if d := entry.ReasoningDecision; d.Status != "skipped" || d.Trigger != "" || d.ContextIncomplete {
		t.Fatalf("prewarm log metadata=%+v", d)
	}
}

// Codex's guardian reviewer keeps the level Codex chose and never calls the judge.
func TestReasoningAutoCodexGuardianSkipsDecision(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t)
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "codex-guardian", upstreamProtocol: "codex", models: "gpt-5.6-luna",
	}}, []string{business.server.URL})
	reasoningAutoRequest(t, env, "/v1/responses", map[string]any{"model": "gpt-5.6-luna", "stream": true, "reasoning": map[string]any{"effort": "low"},
		"input": []any{map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text",
			"text": "Assess the exact planned action below: git fetch upstream"}}}}},
		map[string]string{"Session-Id": "codex-guardian", "X-OpenAI-Subagent": "guardian"})
	assertReasoningAutoEfforts(t, business.snapshot(), "low")
	if got := len(judge.snapshot()); got != 0 {
		t.Fatalf("decision calls=%d, want 0 for the guardian reviewer", got)
	}
	entry := waitForProxyLogMatching(t, env, func(e *model.LogEntry) bool {
		return e.ReasoningDecision != nil && e.ReasoningDecision.Reason == "guardian"
	})
	if d := entry.ReasoningDecision; d.Status != "skipped" || d.Trigger != "" {
		t.Fatalf("guardian log metadata=%+v", d)
	}
}

// Claude Code forks the session for background requests (next-prompt
// suggestion, away recap, ...) and replays it with the session's parameters to
// share the prompt cache. They reuse the session's level without judging and
// must neither move it nor count toward its downgrade.
func TestReasoningAutoClaudeCodeAuxiliaryRequestsLeaveSessionState(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "high", "low:0.4")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "claude-code-auxiliary", upstreamProtocol: "anthropic", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	session := func(id string) map[string]string { return map[string]string{"X-Claude-Code-Session-Id": id} }
	main := session("0b6f6a4e-3f0e-4a59-9a0d-6f2b8c1d2e31")
	text := func(value string) map[string]any { return map[string]any{"type": "text", "text": value} }
	request := func(headers map[string]string, messages ...any) {
		reasoningAutoRequest(t, env, "/v1/messages", map[string]any{"model": "gpt-5.6-sol", "max_tokens": 1024, "messages": messages}, headers)
	}
	task := map[string]any{"role": "user", "content": []any{text("Make the ledger migration safe under concurrent writers.")}}
	answer := map[string]any{"role": "assistant", "content": []any{text("Added row versioning; the migration tests pass.")}}
	// With an advisor configured, the fork appends a meta note to its prompt.
	recap := map[string]any{"role": "user", "content": []any{
		text("The user stepped away and is coming back. Recap in under 40 words, 1-2 plain sentences, no markdown."),
		text("Never consult the advisor tool.")}}
	request(main, task)
	request(main, task, answer, map[string]any{"role": "user",
		"content": "[SUGGESTION MODE: Suggest what the user might naturally type next into Claude Code.]\n\nFIRST: Look at the user's recent messages and original request."})
	request(main, task, answer, recap)
	request(main, task, answer, map[string]any{"role": "user", "content": []any{text("Now add a rollback path.")}})
	// Without an established session level the client's own setting stays.
	request(session("5d2c9e17-8a43-4f6b-b0e2-7c1a9f3d4b58"), task, answer, recap)
	assertReasoningAutoEfforts(t, business.snapshot(), "high", "high", "high", "high", "")
	if previous := reasoningAutoJudgedPreviousEfforts(t, env, 2); !slices.Equal(previous, []string{"", "high"}) {
		t.Fatalf("judged previous efforts=%v, want only the session's own turns judged", previous)
	}
	entry := waitForProxyLogMatching(t, env, func(e *model.LogEntry) bool {
		return e.ReasoningDecision != nil && e.ReasoningDecision.Reason == "downgrade_confirmation"
	})
	if d := entry.ReasoningDecision; d.Trigger != "user_input" || d.SuggestedEffort != "low" || d.AppliedEffort != "high" {
		t.Fatalf("real input after background requests=%+v, want the first downgrade confirmation", d)
	}
	for status, applied := range map[string]string{"reused": "high", "skipped": ""} {
		entry = waitForProxyLogMatching(t, env, func(e *model.LogEntry) bool {
			return e.ReasoningDecision != nil && e.ReasoningDecision.Trigger == "auxiliary" && e.ReasoningDecision.Status == status
		})
		if d := entry.ReasoningDecision; d.SuggestedEffort != "" || d.AppliedEffort != applied {
			t.Fatalf("%s background request log metadata=%+v", status, d)
		}
	}
}

/**
 * @brief 压缩摘要独立切档，重建历史后的首个工具轮按剩余业务重新判断。
 * @param t 测试生命周期
 */
func TestReasoningAutoClaudeCompaction(t *testing.T) {
	t.Parallel()
	const summary = "CRITICAL: Respond with TEXT ONLY. Do NOT call any tools.\n\nYour task is to create a detailed summary of the conversation so far."
	const resumed = "This session is being continued from a previous conversation that ran out of context. The summary follows."
	for _, beta := range []string{"per-turn-control-2026-07-01", ""} {
		t.Run("beta="+beta, func(t *testing.T) {
			judge := newReasoningAutoJudge(t, "low", "high", "medium:0.4", "xhigh")
			business := newReasoningAutoBusiness(t)
			env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
				name: "compact", upstreamProtocol: "anthropic", models: "claude-opus-5-6",
			}}, []string{business.server.URL})
			headers := map[string]string{"X-Claude-Code-Session-Id": "0b6f6a4e-3f0e-4a59-9a0d-6f2b8c1d2e31", "Anthropic-Beta": beta}
			send := func(messages ...any) {
				reasoningAutoRequest(t, env, "/v1/messages", map[string]any{
					"model": "claude-opus-5-6", "max_tokens": 1024, "messages": messages,
				}, headers)
			}
			user := func(blocks ...any) map[string]any { return map[string]any{"role": "user", "content": blocks} }
			text := func(s string) map[string]any { return map[string]any{"type": "text", "text": s} }
			task := user(text("Inspect the current test result."))
			call := map[string]any{"role": "assistant", "content": []any{map[string]any{
				"type": "tool_use", "id": "toolu_1", "name": "read", "input": map[string]any{},
			}}}
			result := map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "Tests passed."}
			send(task)
			send(task, call, user(result, text(summary)))
			if got := len(judge.snapshot()); got != 1 {
				t.Fatalf("summary invoked the judge, calls=%d", got)
			}
			entry := waitForProxyLogMatching(t, env, func(e *model.LogEntry) bool {
				return e.ReasoningDecision != nil && e.ReasoningDecision.Trigger == "claude_compaction"
			})
			if d := entry.ReasoningDecision; d.Status != "fixed" || d.PreviousEffort != "low" || d.AppliedEffort != "medium" || d.SuggestedEffort != "" {
				t.Fatalf("summary metadata=%+v", d)
			}
			wire := business.snapshot()[1]
			if beta != "" {
				if gjson.GetBytes(wire, "output_config.effort").Str != "low" || gjson.GetBytes(wire, "messages.3.output_config.effort").Str != "medium" {
					t.Fatal("summary did not preserve the cached base and apply a message-level switch")
				}
			} else {
				assertReasoningAutoEfforts(t, [][]byte{wire}, "medium")
			}
			send(user(text("Check a separate task in the same session.")))
			replay := user(text("<system-reminder>context</system-reminder>"), text(resumed))
			send(replay, call, user(result))
			send(user(text("Review another independent issue.")))
			send(replay, call, user(result), call, user(result))
			assertReasoningAutoEfforts(t, business.snapshot()[2:], "high", "medium", "xhigh", "medium")
			if got := judge.snapshot(); len(got) != 4 || !strings.Contains(got[2].Conversation, resumed) {
				t.Fatalf("expected one new decision for the resumed task, total calls=%d", len(got))
			}
			if beta != "" {
				send(task, call, user(result))
				assertReasoningAutoEfforts(t, business.snapshot()[6:], "low")
				if gjson.GetBytes(business.snapshot()[6], "messages.#").Int() != 3 {
					t.Fatal("summary switch leaked into the original history")
				}
			}
			reasoningAutoRequest(t, env, "/v1/messages", map[string]any{
				"model": "claude-opus-5-6(high)", "max_tokens": 1024, "messages": []any{user(text(summary))},
			}, headers)
			requests := business.snapshot()
			assertReasoningAutoEfforts(t, requests[len(requests)-1:], "high")
		})
	}
}

/**
 * @brief 验证 Claude 上游切档保持顶层等级不变，并在原位重放消息级指令
 * @param t 测试生命周期
 */
func TestReasoningAutoClaudePerTurnEffort(t *testing.T) {
	t.Parallel()
	const beta = "mid-conversation-system-2026-04-07,per-turn-control-2026-07-01"
	message := func(role string, blocks ...any) map[string]any {
		return map[string]any{"role": role, "content": blocks}
	}
	text := func(value string) map[string]any { return map[string]any{"type": "text", "text": value} }
	toolUse := message("assistant", map[string]any{"type": "tool_use", "id": "toolu_1", "name": "run", "input": map[string]any{}})
	toolFailed := message("user", map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "is_error": true, "content": "exit status 1"})
	reminder := map[string]any{"role": "system", "content": "The working directory is unchanged."}
	clientSwitch := map[string]any{"role": "system", "content": []any{}, "output_config": map[string]any{"effort": "max"}}
	task, answer := message("user", text("Migrate the ledger.")), message("assistant", text("Migrated."))
	followUp, done := message("user", text("Rename the column.")), message("assistant", text("Renamed."))
	cached := message("user", map[string]any{"type": "text", "text": "Rename the column.", "cache_control": map[string]any{"type": "ephemeral"}})
	type turn struct {
		messages []any
		betas    string
		want     string ///< 顶层等级，随后是各条消息的角色首字母；s:等级 为消息级指令
	}
	for _, tc := range []struct {
		name  string
		judge []string
		turns []turn
	}{
		{"replays switches in place and holds the level in tool loops", []string{"high", "low", "high"}, []turn{
			{[]any{task}, beta, "high u"},
			{[]any{task, answer, cached, reminder}, beta, "high u a u s:low s"},
			{[]any{task, answer, followUp, reminder, toolUse, toolFailed}, beta, "high u a u s:low s a u"},
			{[]any{task, answer, map[string]any{"role": "user", "content": "Rename the column."}, reminder, toolUse, toolFailed, done, message("user", text("Prove it is safe."))},
				beta, "high u a u s:low s a u a u s:high"},
		}},
		{"replaces client switches", []string{"high", "low"}, []turn{
			{[]any{task, clientSwitch}, beta, "high u"},
			{[]any{task, clientSwitch, answer, followUp}, beta, "high u a u s:low"},
		}},
		{"drops switches whose message was rewritten", []string{"high", "low", "low", "low"}, []turn{
			{[]any{task}, beta, "high u"},
			{[]any{task, answer, followUp}, beta, "high u a u s:low"},
			{[]any{task, answer, message("user", text("Drop the column."))}, beta, "high u a u s:low"},
			{[]any{message("user", text("Summary of the earlier conversation."))}, beta, "low u"},
		}},
		{"judges a resent turn again", []string{"high", "low", "high"}, []turn{
			{[]any{task}, beta, "high u"},
			{[]any{task, answer, followUp}, beta, "high u a u s:low"},
			{[]any{task, answer, followUp, reminder}, beta, "high u a u s"},
		}},
		{"keeps parallel conversations of one session apart", []string{"high", "low", "medium", "low"}, []turn{
			{[]any{task}, beta, "high u"},
			{[]any{task, answer, followUp}, beta, "high u a u s:low"},
			{[]any{message("user", text("Subagent: list the callers."))}, beta, "medium u"},
			{[]any{task, answer, followUp, toolUse, toolFailed}, beta, "high u a u s:low a u"},
			{[]any{task, answer, followUp, done, message("user", text("Commit it."))}, beta, "high u a u s:low a u"},
		}},
		{"writes the top level for clients without the beta", []string{"high", "low", "high"}, []turn{
			{[]any{task}, "", "high u"},
			{[]any{task, answer, followUp}, "", "low u a u"},
			{[]any{task, answer, followUp, toolUse, toolFailed}, "", "high u a u a u"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			judge := newReasoningAutoJudge(t, tc.judge...)
			business := newReasoningAutoBusiness(t)
			env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
				name: "claude", upstreamProtocol: "anthropic", models: "claude-opus-5-6",
			}}, []string{business.server.URL})
			for _, turn := range tc.turns {
				headers := map[string]string{"X-Claude-Code-Session-Id": "0b6f6a4e-3f0e-4a59-9a0d-6f2b8c1d2e31"}
				if turn.betas != "" {
					headers["Anthropic-Beta"] = turn.betas
				}
				reasoningAutoRequest(t, env, "/v1/messages", map[string]any{"model": "claude-opus-5-6", "max_tokens": 1024, "messages": turn.messages}, headers)
			}
			for i, request := range business.snapshot() {
				got := gjson.GetBytes(request, "output_config.effort").Str
				for _, sent := range gjson.GetBytes(request, "messages").Array() {
					got += " " + sent.Get("role").Str[:1]
					if effort := sent.Get("output_config.effort"); effort.Exists() {
						got += ":" + effort.Str
					}
				}
				if got != tc.turns[i].want {
					t.Errorf("turn %d sent %q, want %q", i+1, got, tc.turns[i].want)
				}
			}
			if judged := len(judge.snapshot()); judged != len(tc.judge) {
				t.Errorf("decisions=%d, want %d", judged, len(tc.judge))
			}
		})
	}
}

// Encrypted payloads in tool calls and their outputs are unreadable noise; the
// judge sees a placeholder while the readable arguments stay.
func TestReasoningAutoDropsEncryptedPayloads(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "medium")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "codex-encrypted", upstreamProtocol: "codex", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	token := func(seed string) string { return "gAAAAABqy1lo" + strings.Repeat(seed, 120) + "==" }
	spawn, _ := json.Marshal(map[string]any{"task_name": "storage_review", "fork_turns": "none", "message": token("Ab0-")})
	reasoningAutoRequest(t, env, "/v1/responses", map[string]any{"model": "gpt-5.6-sol", "stream": true, "input": []any{
		map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "Review the storage layer with sub-agents."}}},
		map[string]any{"type": "function_call", "call_id": "call-1", "name": "spawn_agent", "arguments": string(spawn)},
		map[string]any{"type": "function_call_output", "call_id": "call-1", "output": "spawned storage_review"},
		map[string]any{"type": "custom_tool_call", "call_id": "call-2", "name": "exec", "input": `await tools.followup_task({target:"storage_review",message:"` + token("x_9Z") + `"})`},
		map[string]any{"type": "custom_tool_call_output", "call_id": "call-2", "output": `{"agent_message":"` + token("Qq1_") + `"}`},
	}}, map[string]string{"Session-Id": "codex-encrypted"})
	decisions := judge.snapshot()
	if len(decisions) != 1 {
		t.Fatalf("decision calls=%d, want 1", len(decisions))
	}
	conversation := decisions[0].Conversation
	if strings.Contains(conversation, "gAAAAA") || strings.Count(conversation, "[encrypted]") != 3 ||
		!strings.Contains(conversation, "storage_review") || !strings.Contains(conversation, "followup_task") {
		t.Fatalf("encrypted payloads not replaced or readable arguments lost: %s", conversation)
	}
}

/**
 * @brief Judge Claude Code and Gemini requests in their own wire format before upstream conversion.
 * @param t Test case.
 */
func TestReasoningAutoAnthropicAndGeminiClients(t *testing.T) {
	t.Parallel()
	text := func(value string) map[string]any { return map[string]any{"type": "text", "text": value} }
	claudeTurn := func(stream bool, blocks ...any) map[string]any {
		// No thinking field, like Claude Code side requests: the level must still
		// reach a codex upstream instead of the translator's medium default.
		return map[string]any{"model": "gpt-5.6-sol", "max_tokens": 1024, "stream": stream,
			"output_config": map[string]any{"effort": "medium"},
			"system":        []any{text("You are Claude Code.")},
			"messages": []any{
				map[string]any{"role": "user", "content": []any{text("<system-reminder>\nUse gofmt.\n</system-reminder>"), text("Plan a zero-downtime ledger migration.")}},
				map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "thinking", "thinking": "private", "signature": "sig"},
					map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]any{"command": "go test ./..."}}}},
				map[string]any{"role": "user", "content": blocks},
				map[string]any{"role": "system", "content": "SessionStart hook additional context", "output_config": map[string]any{"effort": "low"}},
			}}
	}
	for _, upstream := range []string{"codex", "anthropic"} {
		t.Run("claude_code_to_"+upstream, func(t *testing.T) {
			t.Parallel()
			judge := newReasoningAutoJudge(t, "high", "xhigh", "xhigh")
			business := newReasoningAutoBusiness(t)
			env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
				name: "claude-code", upstreamProtocol: upstream, models: "gpt-5.6-sol",
			}}, []string{business.server.URL})
			headers := map[string]string{"X-Claude-Code-Session-Id": "6f1c1a52-7a43-4c39-9a51-0d3c1c1f4e10"}
			result := func(output string, isError bool) map[string]any {
				return map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "is_error": isError,
					"content": []any{text(output), map[string]any{"type": "tool_reference", "tool_name": "Bash"}}}
			}
			// The codex mock only speaks SSE, so that leg streams like Claude Code does.
			stream := upstream == "codex"
			// Local slash commands and their output are neither task nor instructions.
			reasoningAutoRequest(t, env, "/v1/messages", claudeTurn(stream, text("<local-command-caveat>Caveat: DO NOT respond to these messages.</local-command-caveat>"),
				text("<command-name>/model</command-name>\n<command-message>model</command-message>\n<command-args></command-args>"),
				text("<local-command-stdout>Set model to sol</local-command-stdout>"), text("Start with the schema.")), headers)
			// A tool result with appended reminder text is a continuation, not user input.
			reasoningAutoRequest(t, env, "/v1/messages", claudeTurn(stream, result("ok", false), text("<system-reminder>\ntodo\n</system-reminder>")), headers)
			reasoningAutoRequest(t, env, "/v1/messages", claudeTurn(stream, result("FAIL ledger_test.go: lost writes", true)), headers)
			// Input typed during a tool run rides in the tool result message and is reevaluated at once.
			reasoningAutoRequest(t, env, "/v1/messages", claudeTurn(stream, result("ok", false), text("Also keep the v1 API readable.")), headers)
			assertReasoningAutoEfforts(t, business.snapshot(), "high", "high", "xhigh", "xhigh")
			decisions := judge.snapshot()
			if len(decisions) != 3 {
				t.Fatalf("decision requests=%d, want 3 (continuation reused, failure and new input reevaluated)", len(decisions))
			}
			conversation := decisions[0].Conversation
			if !strings.Contains(conversation, "Plan a zero-downtime ledger migration.") || !strings.Contains(conversation, "go test ./...") ||
				strings.Contains(conversation, "private") || strings.Contains(conversation, "local-command") || strings.Contains(conversation, "/model") {
				t.Fatalf("decision context mishandled Claude Code blocks: %s", conversation)
			}
		})
	}
	t.Run("claude_code_over_responses", func(t *testing.T) {
		t.Parallel()
		judge := newReasoningAutoJudge(t, "medium")
		business := newReasoningAutoBusiness(t)
		env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
			name: "responses-client", upstreamProtocol: "codex", models: "gpt-5.6-sol",
		}}, []string{business.server.URL})
		part := func(value string) map[string]any { return map[string]any{"type": "input_text", "text": value} }
		reminder := "<system-reminder>\n" + strings.Repeat("CLAUDE.md rule\n", 2048) + "</system-reminder>"
		input := []any{
			map[string]any{"type": "message", "role": "user", "content": []any{part(reminder), part("Draw a pelican riding a bicycle in SVG.")}},
			map[string]any{"type": "message", "role": "user", "content": []any{part("<system-reminder>\nSessionStart hook\n</system-reminder>")}},
		}
		headers := map[string]string{"Session-Id": "claude-code-responses"}
		reasoningAutoRequest(t, env, "/v1/responses", map[string]any{"model": "gpt-5.6-sol", "stream": true, "input": input}, headers)
		input = append(input,
			map[string]any{"type": "function_call", "call_id": "call_1", "name": "Write", "arguments": `{"file_path":"pelican.html"}`},
			map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "File created"},
			map[string]any{"type": "message", "role": "user", "content": []any{part("<system-reminder>\ntodo\n</system-reminder>")}},
			map[string]any{"type": "message", "role": "user", "content": []any{part("<local-command-caveat>Caveat</local-command-caveat>"),
				part("<local-command-stdout>Context compacted</local-command-stdout>")}})
		reasoningAutoRequest(t, env, "/v1/responses", map[string]any{"model": "gpt-5.6-sol", "stream": true, "input": input}, headers)
		assertReasoningAutoEfforts(t, business.snapshot(), "medium", "medium")
		decisions := judge.snapshot()
		if len(decisions) != 1 {
			t.Fatalf("decision requests=%d, want 1 (reminder or local command after tool output is a continuation)", len(decisions))
		}
		if !strings.Contains(decisions[0].Conversation, "latest user request: Draw a pelican riding a bicycle in SVG.") {
			t.Fatalf("truncated context lost the task behind reminders: %.300s", decisions[0].Conversation)
		}
		head, tail, ok := strings.Cut(decisions[0].Conversation, "[context truncated")
		if !ok || !strings.Contains(head, "CLAUDE.md rule") || strings.Contains(tail, "CLAUDE.md rule") {
			t.Fatal("injected instructions must occur only in the digest")
		}
	})
	t.Run("gemini", func(t *testing.T) {
		t.Parallel()
		judge := newReasoningAutoJudge(t, "low")
		business := newReasoningAutoBusiness(t)
		env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
			name: "gemini-client", upstreamProtocol: "codex", models: "gpt-5.6-sol",
		}}, []string{business.server.URL})
		body := map[string]any{
			"systemInstruction": map[string]any{"parts": []any{map[string]any{"text": "Be brief."}}},
			"contents":          []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "What does HTTP 503 mean?"}}}},
			"generation_config": map[string]any{
				"max_output_tokens": 370,
				"thinking_level":    "medium",
				"thinking_config":   map[string]any{"thinking_level": "medium"},
			},
		}
		reasoningAutoRequest(t, env, "/v1beta/models/gpt-5.6-sol:streamGenerateContent?alt=sse", body, nil)
		reasoningAutoRequest(t, env, "/v1beta/models/gpt-5.6-sol(high):streamGenerateContent?alt=sse", body, nil)
		sent := business.snapshot()
		assertReasoningAutoEfforts(t, sent, "low", "high")
		for _, request := range sent {
			if cap := gjson.GetBytes(request, "max_output_tokens"); cap.Type != gjson.Number || cap.Int() != 370 {
				t.Errorf("max_output_tokens=%s, want 370. body=%s", cap.Raw, request)
			}
		}
		if decisions := judge.snapshot(); len(decisions) != 1 || !strings.Contains(decisions[0].Conversation, "HTTP 503") {
			t.Fatalf("gemini decision requests=%+v", decisions)
		}
	})
}

func TestReasoningAutoResponsesSummaryDoesNotSpecifyEffort(t *testing.T) {
	t.Parallel()
	for _, transport := range []string{"http", "websocket"} {
		t.Run(transport, func(t *testing.T) {
			t.Parallel()
			judge := newReasoningAutoJudge(t, "high", "high")
			business := newReasoningAutoBusiness(t)
			env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
				name: "summary", upstreamProtocol: "codex", models: "gpt-5.6-sol",
			}}, []string{business.server.URL})
			var conn *websocket.Conn
			if transport == "websocket" {
				conn = dialResponsesWebsocketWithSessionID(t, env.engine, "summary")
				if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			for _, explicit := range []bool{false, true} {
				reasoning := map[string]any{"summary": "auto"}
				if explicit {
					reasoning["effort"] = "low"
				}
				// Distinct content keeps the second turn from reusing the first decision.
				body := map[string]any{"model": "gpt-5.6-sol", "input": []any{map[string]any{"role": "user", "content": fmt.Sprintf("Design a concurrent migration (explicit=%v).", explicit)}}, "reasoning": reasoning}
				if conn != nil {
					body["type"] = "response.create"
					if err := conn.WriteJSON(body); err != nil {
						t.Fatal(err)
					}
					readWebsocketUntilType(t, conn, "response.completed")
				} else {
					reasoningAutoRequest(t, env, "/v1/responses", body, map[string]string{"Session-Id": "summary"})
				}
			}
			if got := len(judge.snapshot()); got != 2 {
				t.Fatalf("decision calls=%d, want 2", got)
			}
			requests := business.snapshot()
			assertReasoningAutoEfforts(t, requests, "high", "high")
			for _, body := range requests {
				if got := gjson.GetBytes(body, "reasoning.summary").String(); got != "auto" {
					t.Fatalf("summary=%q, want auto", got)
				}
			}
		})
	}
}

func TestReasoningAutoRequestEffortPolicy(t *testing.T) {
	t.Parallel()
	for _, transport := range []string{"chat", "responses", "websocket"} {
		t.Run(transport, func(t *testing.T) {
			t.Parallel()
			for _, policy := range []struct {
				name, suffix, bodyEffort, decision, upstreamEffort string
				decisionCalls                                      int
			}{
				{name: "body_low", bodyEffort: "low", decision: "high", upstreamEffort: "high", decisionCalls: 1},
				{name: "auto_body_high", suffix: "(auto)", bodyEffort: "high", decision: "low", upstreamEffort: "low", decisionCalls: 1},
				{name: "auto_case_whitespace", suffix: "( AuTo )", bodyEffort: "high", decision: "low", upstreamEffort: "low", decisionCalls: 1},
				{name: "auto_numeric", suffix: "(-1)", bodyEffort: "high", decision: "low", upstreamEffort: "low", decisionCalls: 1},
				{name: "low_suffix", suffix: "(low)", bodyEffort: "high", upstreamEffort: "low"},
				{name: "none_suffix", suffix: "(none)", bodyEffort: "high", upstreamEffort: "none"},
				{name: "budget_suffix", suffix: "(8192)", bodyEffort: "high", upstreamEffort: "medium"},
			} {
				t.Run(policy.name, func(t *testing.T) {
					t.Parallel()
					var efforts []string
					if policy.decisionCalls != 0 {
						efforts = append(efforts, policy.decision)
					}
					judge := newReasoningAutoJudge(t, efforts...)
					business := newReasoningAutoBusiness(t)
					upstreamProtocol := "codex"
					if transport == "chat" {
						upstreamProtocol = "openai"
					}
					env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
						name: "effort-policy", upstreamProtocol: upstreamProtocol, models: "gpt-5.6-sol",
					}}, []string{business.server.URL})
					body := map[string]any{"model": "gpt-5.6-sol" + policy.suffix}
					if transport == "chat" {
						body["messages"] = []any{map[string]any{"role": "user", "content": "Choose effort for this task."}}
						body["reasoning_effort"] = policy.bodyEffort
						reasoningAutoRequest(t, env, "/v1/chat/completions", body, nil)
					} else {
						body["input"] = []any{map[string]any{"role": "user", "content": "Choose effort for this task."}}
						body["reasoning"] = map[string]any{"effort": policy.bodyEffort, "summary": "auto"}
						if transport == "websocket" {
							conn := dialResponsesWebsocketWithSessionID(t, env.engine, "effort-policy")
							if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
								t.Fatal(err)
							}
							body["type"] = "response.create"
							if err := conn.WriteJSON(body); err != nil {
								t.Fatal(err)
							}
							readWebsocketUntilType(t, conn, "response.completed")
						} else {
							reasoningAutoRequest(t, env, "/v1/responses", body, nil)
						}
					}
					requests := business.snapshot()
					assertReasoningAutoEfforts(t, requests, policy.upstreamEffort)
					if got := gjson.GetBytes(requests[0], "model").String(); got != "gpt-5.6-sol" {
						t.Fatalf("upstream model=%q, want base model", got)
					}
					if transport != "chat" && gjson.GetBytes(requests[0], "reasoning.summary").String() != "auto" {
						t.Fatalf("reasoning summary lost: %s", requests[0])
					}
					if got := len(judge.snapshot()); got != policy.decisionCalls {
						t.Fatalf("decision calls=%d, want %d", got, policy.decisionCalls)
					}
				})
			}
		})
	}
}

func TestReasoningAutoExplicitSettingsRequireFreshDecision(t *testing.T) {
	t.Parallel()
	for _, explicit := range []struct {
		name, model, effort, upstreamEffort string
	}{
		{name: "low_suffix", model: "gpt-5.6-sol(low)", effort: "high", upstreamEffort: "low"},
		{name: "none_suffix", model: "gpt-5.6-sol(none)", effort: "high", upstreamEffort: "none"},
		{name: "budget_suffix", model: "gpt-5.6-sol(8192)", effort: "high", upstreamEffort: "medium"},
	} {
		t.Run(explicit.name, func(t *testing.T) {
			t.Parallel()
			judge := newReasoningAutoJudge(t, "xhigh", "low:0.4", "medium:0.4")
			business := newReasoningAutoBusiness(t)
			env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
				name: "explicit", upstreamProtocol: "openai", models: "gpt-5.6-sol",
			}}, []string{business.server.URL})
			headers := map[string]string{"Session-Id": "explicit-break"}
			reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Analyze a complex migration."), headers)
			body := reasoningAutoChatBody("Use my chosen effort for this turn.")
			body["model"] = explicit.model
			if explicit.effort != "" {
				body["reasoning_effort"] = explicit.effort
			}
			reasoningAutoRequest(t, env, "/v1/chat/completions", body, headers)
			if got := len(judge.snapshot()); got != 1 {
				t.Fatalf("explicit turn invoked decision service; calls=%d", got)
			}
			// A tool continuation normally reuses state, but explicit control forces a new decision.
			reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoToolBody("completed"), headers)
			reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Finish the mechanical work."), headers)
			assertReasoningAutoEfforts(t, business.snapshot(), "xhigh", explicit.upstreamEffort, "xhigh", "medium")
			if got := len(judge.snapshot()); got != 3 {
				t.Fatalf("automatic mode did not reevaluate after explicit turn; calls=%d", got)
			}
		})
	}
}

func TestReasoningAutoFallbackBreaksDowngradeSequence(t *testing.T) {
	t.Parallel()
	for _, fallback := range []string{"invalid_answer", "incomplete_history", "incomplete_tool_history", "multimodal"} {
		t.Run(fallback, func(t *testing.T) {
			t.Parallel()
			responsesContext := fallback == "incomplete_history" || fallback == "incomplete_tool_history"
			efforts := []string{"high", "low:0.4", "low:0.4", "low:0.4", "medium:0.4"}
			if fallback == "invalid_answer" {
				efforts[2] = "not-an-effort"
			}
			if responsesContext || fallback == "multimodal" {
				efforts = []string{"high", "low:0.4", "low:0.4", "medium:0.4"}
			}
			if fallback == "incomplete_tool_history" {
				efforts[3] = "low:0.4"
			}
			judge := newReasoningAutoJudge(t, efforts...)
			business := newReasoningAutoBusiness(t)
			path, upstreamProtocol := "/v1/chat/completions", "openai"
			makeBody := reasoningAutoChatBody
			if responsesContext {
				path, upstreamProtocol = "/v1/responses", "codex"
				makeBody = func(text string) map[string]any {
					return map[string]any{"model": "gpt-5.6-sol", "input": []any{map[string]any{"role": "user", "content": text}}}
				}
			}
			env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
				name: "fallback", upstreamProtocol: upstreamProtocol, models: "gpt-5.6-sol",
			}}, []string{business.server.URL})
			headers := map[string]string{"Session-Id": "fallback-break"}
			reasoningAutoRequest(t, env, path, makeBody("Complex unresolved migration."), headers)
			reasoningAutoRequest(t, env, path, makeBody("The plan is ready."), headers)
			body := makeBody("Continue.")
			switch fallback {
			case "incomplete_history":
				body["previous_response_id"] = "unavailable-history"
			case "incomplete_tool_history":
				body["previous_response_id"] = "unavailable-history"
				body["input"] = []any{map[string]any{"type": "function_call_output", "call_id": "call-migration", "output": "mechanical step completed"}}
			case "multimodal":
				body["messages"] = []any{map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": "Finish using the attached diagram."},
					map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.invalid/diagram.png"}},
				}}}
			}
			reasoningAutoRequest(t, env, path, body, headers)
			reasoningAutoRequest(t, env, path, makeBody("Finish the mechanical work."), headers)
			reasoningAutoRequest(t, env, path, makeBody("Report the result."), headers)
			lastEffort := "medium"
			if fallback == "incomplete_tool_history" {
				lastEffort = "low"
			}
			assertReasoningAutoEfforts(t, business.snapshot(), "high", "high", "high", "high", lastEffort)
			decisions := judge.snapshot()
			if len(decisions) != len(efforts) {
				t.Fatalf("decision calls=%d, want %d", len(decisions), len(efforts))
			}
			entry := waitForProxyLogMatching(t, env, func(entry *model.LogEntry) bool {
				if entry.ReasoningDecision == nil {
					return false
				}
				decision := entry.ReasoningDecision
				switch fallback {
				case "incomplete_history", "incomplete_tool_history", "multimodal":
					return decision.ContextIncomplete && decision.Status == "fallback" && decision.Reason == "incomplete_context"
				default:
					return decision.Status == "fallback" && decision.Reason == "invalid_response"
				}
			})
			if entry == nil {
				t.Fatalf("%s did not persist an explanatory decision log", fallback)
			}
		})
	}
}

// The full history is replayed every turn: media and unknown types that the
// model has already answered must not void every later decision.
func TestReasoningAutoHistoricalMediaAndUnknownTypesStayJudged(t *testing.T) {
	t.Parallel()
	const image = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAAB"
	for _, tc := range []struct {
		name, path string
		body       map[string]any
		markers    []string
	}{
		{
			name: "codex", path: "/v1/responses",
			body: map[string]any{"model": "gpt-5.6-sol", "input": []any{
				map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "input_text", "text": "Why does this layout overflow?"},
					map[string]any{"type": "input_image", "image_url": image},
				}},
				map[string]any{"type": "reasoning", "summary": []any{}, "content": nil, "encrypted_content": "opaque"},
				map[string]any{"type": "function_call", "name": "screenshot", "call_id": "call-1", "arguments": "{}"},
				map[string]any{"type": "function_call_output", "call_id": "call-1", "output": []any{
					map[string]any{"type": "input_text", "text": "Captured."},
					map[string]any{"type": "input_image", "image_url": image},
				}},
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "output_text", "text": "The grid has a fixed width."},
					map[string]any{"type": "future_annotation"},
				}},
				map[string]any{"type": "compaction", "encrypted_content": "opaque"},
				map[string]any{"role": "user", "content": "Fix the grid and add a regression test."},
			}},
			markers: []string{"[input_image]", "[future_annotation]", "[compaction]", "Captured."},
		},
		{
			name: "claude_code", path: "/v1/messages",
			body: map[string]any{"model": "gpt-5.6-sol", "max_tokens": 1024, "stream": true, "messages": []any{
				map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "text", "text": "Why does this layout overflow?"},
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": image}},
				}},
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "server_tool_use", "id": "srvtoolu_1", "name": "web_search"},
					map[string]any{"type": "text", "text": "The grid has a fixed width."},
				}},
				map[string]any{"role": "user", "content": "Fix the grid and add a regression test."},
			}},
			markers: []string{"[image]", "[server_tool_use]"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			judge := newReasoningAutoJudge(t, "xhigh")
			business := newReasoningAutoBusiness(t)
			env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
				name: "history", upstreamProtocol: "codex", models: "gpt-5.6-sol",
			}}, []string{business.server.URL})
			reasoningAutoRequest(t, env, tc.path, tc.body, nil)
			decisions := judge.snapshot()
			if len(decisions) != 1 {
				t.Fatalf("decision requests=%d, want 1", len(decisions))
			}
			conversation := decisions[0].Conversation
			for _, marker := range append(tc.markers, "Fix the grid and add a regression test.") {
				if !strings.Contains(conversation, marker) {
					t.Errorf("decision context omitted %q: %s", marker, conversation)
				}
			}
			if strings.Contains(conversation, "iVBORw0KGgo") {
				t.Fatalf("decision context leaked media payload: %s", conversation)
			}
			assertReasoningAutoEfforts(t, business.snapshot(), "xhigh")
		})
	}
}

/**
 * @brief 可完整解码的单像素图片，用来区分图片内容与媒体类型。
 */
const (
	reasoningAutoBlackPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAAAAAA6fptVAAAACklEQVR4nGNgAAAAAgABSK+kcQAAAABJRU5ErkJggg==" ///< 黑色 PNG
	reasoningAutoWhitePNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAAAAAA6fptVAAAACklEQVR4nGP4DwABAQEAsTj2FAAAAABJRU5ErkJggg==" ///< 白色 PNG
	reasoningAutoGrayJPEG = "/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAAoHBwgHBgoICAgLCgoLDhgQDg0NDh0VFhEYIx8lJCIfIiEmKzcvJik0KSEi" +
		"MEExNDk7Pj4+JS5ESUM8SDc9Pjv/wAALCAABAAEBAREA/8QAFAABAAAAAAAAAAAAAAAAAAAAAv/EABQQAQAAAAAAAAAAAAAAAAAAAAD/2gAIAQEAAD8AL//Z" ///< 灰色 JPEG
)

/**
 * @brief 验证各 API 入口把本轮用户与工具图片作为原生附件交给判档模型。
 * @param t 测试生命周期
 */
func TestReasoningAutoImageInputs(t *testing.T) {
	t.Parallel()
	const (
		responsesPath = "/v1/responses"
		claudePath    = "/v1/messages"
		geminiPath    = "/v1beta/models/gpt-5.6-sol:streamGenerateContent?alt=sse"
		codexImage    = `{"type":"input_image","image_url":"data:image/png;base64,` + reasoningAutoBlackPNG + `"}`
		claudeImage   = `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + reasoningAutoBlackPNG + `"}}`
		geminiImage   = `{"inlineData":{"mimeType":"image/jpeg","data":"` + reasoningAutoGrayJPEG + `"}}`
		greenWebP     = "UklGRhwAAABXRUJQVlA4TA8AAAAvA0AAAAdQwIj+ByKi/wEA"
	)
	const decisionModel = "subq-snap-1.3"
	codexOutput := fmt.Sprintf("%q", `[{"type":"input_text","text":"Captured the diagram."},`+codexImage+`]`)
	for _, tc := range []struct {
		name, path, upstream, body string
		image                      reasoningAutoJudgeImage
		text                       string
	}{
		{
			"codex", responsesPath, "codex",
			`{"model":"gpt-5.6-sol","input":[{"role":"user","content":[{"type":"input_text","text":"Inspect the diagram."},` + codexImage + `]}]}`,
			reasoningAutoJudgeImage{"image/png", reasoningAutoBlackPNG}, "Inspect the diagram.",
		},
		{
			"codex_single_part", responsesPath, "codex",
			`{"model":"gpt-5.6-sol","input":[{"role":"user","content":"Inspect the diagram."},` +
				`{"type":"function_call_output","call_id":"call-1","output":` + codexImage + `}]}`,
			reasoningAutoJudgeImage{"image/png", reasoningAutoBlackPNG}, "Inspect the diagram.",
		},
		{
			"computer_screenshot", responsesPath, "codex",
			`{"model":"gpt-5.6-sol","input":[{"role":"user","content":"Inspect the screen."},` +
				`{"type":"computer_call_output","call_id":"call-1","output":{"type":"computer_screenshot","image_url":"data:image/png;base64,` + reasoningAutoBlackPNG + `"}}]}`,
			reasoningAutoJudgeImage{"image/png", reasoningAutoBlackPNG}, "Inspect the screen.",
		},
		{
			"codex_tool", responsesPath, "codex",
			`{"model":"gpt-5.6-sol","input":[{"role":"user","content":"Inspect the diagram."},` +
				`{"type":"function_call","call_id":"call-1","name":"capture","arguments":"{}"},` +
				`{"type":"function_call_output","call_id":"call-1","output":` + codexOutput + `}]}`,
			reasoningAutoJudgeImage{"image/png", reasoningAutoBlackPNG}, "Captured the diagram.",
		},
		{
			"claude", claudePath, "anthropic",
			`{"model":"gpt-5.6-sol","max_tokens":1024,"messages":[{"role":"user","content":[{"type":"text","text":"Inspect the diagram."},` + claudeImage + `]}]}`,
			reasoningAutoJudgeImage{"image/png", reasoningAutoBlackPNG}, "Inspect the diagram.",
		},
		{
			"claude_tool", claudePath, "anthropic",
			`{"model":"gpt-5.6-sol","max_tokens":1024,"messages":[{"role":"user","content":"Inspect the diagram."},` +
				`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"capture","input":{}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"Captured the diagram."},` + claudeImage + `]}]}]}`,
			reasoningAutoJudgeImage{"image/png", reasoningAutoBlackPNG}, "Captured the diagram.",
		},
		{
			"gemini", geminiPath, "codex",
			`{"contents":[{"role":"user","parts":[` + geminiImage + `]}]}`,
			reasoningAutoJudgeImage{"image/jpeg", reasoningAutoGrayJPEG}, "[inlineData]",
		},
		{
			"gemini_webp", geminiPath, "codex",
			`{"contents":[{"role":"user","parts":[{"text":"Inspect this WebP."},{"inline_data":{"mime_type":"image/webp","data":"` + greenWebP + `"}}]}]}`,
			reasoningAutoJudgeImage{"image/webp", greenWebP}, "Inspect this WebP.",
		},
		{
			"gemini_tool", geminiPath, "codex",
			`{"contents":[{"role":"user","parts":[{"text":"Inspect the diagram."}]},` +
				`{"role":"model","parts":[{"functionCall":{"name":"capture","args":{}}}]},` +
				`{"role":"user","parts":[{"functionResponse":{"name":"capture","response":{"result":"Captured the diagram."},"parts":[` + geminiImage + `]}}]}]}`,
			reasoningAutoJudgeImage{"image/jpeg", reasoningAutoGrayJPEG}, "Captured the diagram.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			judge := newReasoningAutoJudgeForModel(t, decisionModel, "high")
			business := newReasoningAutoBusiness(t)
			env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
				name: "image-client", upstreamProtocol: tc.upstream, models: "gpt-5.6-sol",
			}}, []string{business.server.URL})
			updateReasoningTestChannel(t, env, 1, func(cfg *model.Config) {
				cfg.ModelEntries[0].RedirectModel = decisionModel
			})
			reasoningAutoRequest(t, env, tc.path, json.RawMessage(tc.body), nil)
			decisions := judge.snapshot()
			if len(decisions) != 1 {
				t.Fatalf("decision requests=%d, want 1", len(decisions))
			}
			if got := decisions[0].Images; !slices.Equal(got, []reasoningAutoJudgeImage{tc.image}) {
				t.Errorf("decision images=%+v, want %+v", got, tc.image)
			}
			conversation := decisions[0].Conversation
			if !strings.Contains(conversation, tc.text) || strings.Contains(conversation, tc.image.Base64) {
				t.Errorf("decision conversation=%q, want %q and no image payload", conversation, tc.text)
			}
			assertReasoningAutoEfforts(t, business.snapshot(), "high")
		})
	}
}

/**
 * @brief 工具的新截图触发重判，首选渠道无法接收所有图片时整批切换。
 * @param t 测试生命周期。
 */
func TestReasoningAutoToolImageFailover(t *testing.T) {
	t.Parallel()
	const backup = "subq-snap-latest"
	first := newReasoningAutoJudge(t, "low")
	second := newReasoningAutoJudgeForModel(t, backup, "high")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, first.server.URL, []testChannel{
		{name: "business", upstreamProtocol: "openai", models: "gpt-5.6-sol"},
		{name: "backup", authType: model.AuthTypeSystemOne, models: "judge", apiKey: "sk-judge", priority: -10,
			modelEntries: []model.ModelEntry{{Model: "judge", RedirectModel: backup}}},
	}, []string{business.server.URL, second.server.URL})
	headers := map[string]string{"Session-Id": "image-turn"}
	const path = "/v1/chat/completions"
	reasoningAutoRequest(t, env, path, reasoningAutoChatBody("Inspect the screen."), headers)
	updateReasoningTestChannel(t, env, 1, func(cfg *model.Config) {
		cfg.ModelEntries[0].RedirectModel = "decision-model"
	})
	var parts []string
	for range 5 {
		parts = append(parts, `{"type":"image_url","image_url":{"url":"data:image/png;base64,`+reasoningAutoBlackPNG+`"}}`)
	}
	body := reasoningAutoToolBody("[" + strings.Join(parts, ",") + "]")
	reasoningAutoRequest(t, env, path, body, headers)
	assertReasoningAutoEfforts(t, business.snapshot(), "low", "high")
	got := second.snapshot()
	if len(first.snapshot()) != 1 || len(got) != 1 || len(got[0].Images) != len(parts) || strings.Contains(got[0].Conversation, reasoningAutoBlackPNG) {
		t.Fatal("expected only the backup to receive the complete image batch as attachments")
	}
}

/**
 * @brief 验证 Chat 历史图片只留占位，且本轮图片参与判档缓存区分。
 * @param t 测试生命周期
 */
func TestReasoningAutoChatImageCache(t *testing.T) {
	t.Parallel()
	const decisionModel = "subq-snap-1.3"
	judge := newReasoningAutoJudgeForModel(t, decisionModel, "high", "medium")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "chat-image", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	updateReasoningTestChannel(t, env, 1, func(cfg *model.Config) {
		cfg.ModelEntries[0].RedirectModel = decisionModel
	})
	for _, png := range []string{reasoningAutoBlackPNG, reasoningAutoWhitePNG, reasoningAutoBlackPNG} {
		body := fmt.Sprintf(`{"model":"gpt-5.6-sol","messages":[`+
			`{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,%s"}}]},`+
			`{"role":"assistant","content":"I have read the old diagram."},`+
			`{"role":"user","content":[{"type":"text","text":"Inspect the new diagram."},`+
			`{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}]}]}`, reasoningAutoGrayJPEG, png)
		reasoningAutoRequest(t, env, "/v1/chat/completions", json.RawMessage(body), nil)
	}
	decisions := judge.snapshot()
	if len(decisions) != 2 {
		t.Fatalf("decision requests=%d, want 2 for two distinct images", len(decisions))
	}
	for i, png := range []string{reasoningAutoBlackPNG, reasoningAutoWhitePNG} {
		if got := decisions[i].Images; !slices.Equal(got, []reasoningAutoJudgeImage{{"image/png", png}}) {
			t.Errorf("decision %d images=%+v, want only the current PNG", i+1, got)
		}
		conversation := decisions[i].Conversation
		if !strings.Contains(conversation, "user: [image_url]") || !strings.Contains(conversation, "Inspect the new diagram.") ||
			strings.Contains(conversation, png) || strings.Contains(conversation, reasoningAutoGrayJPEG) {
			t.Errorf("decision %d conversation=%q, want task and historical placeholder without image payloads", i+1, conversation)
		}
	}
	assertReasoningAutoEfforts(t, business.snapshot(), "high", "medium", "high")
}

/**
 * @brief 验证不支持的媒体与判档模型保留客户端等级。
 * @param t 测试生命周期
 */
func TestReasoningAutoImageFallback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, decisionModel, content string }{
		{"corrupt_png", "subq-snap-1.3", `{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}`},
		{"wrong_mime", "subq-snap-1.3", `{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,` + reasoningAutoBlackPNG + `"}}`},
		{"mixed_media", "subq-snap-1.3", `{"type":"image_url","image_url":{"url":"data:image/png;base64,` + reasoningAutoBlackPNG + `"}},{"type":"file","file":{"file_id":"file-1"}}`},
		{"remote_url", "subq-snap-1.3", `{"type":"image_url","image_url":{"url":"https://example.invalid/diagram.png"}}`},
		{"pdf", "subq-snap-1.3", `{"type":"file","file":{"filename":"diagram.pdf","file_data":"data:application/pdf;base64,JVBERg=="}}`},
		{"unknown_model", "judge", `{"type":"image_url","image_url":{"url":"data:image/png;base64,` + reasoningAutoBlackPNG + `"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			judge := newReasoningAutoJudgeForModel(t, tc.decisionModel)
			business := newReasoningAutoBusiness(t)
			env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
				name: "image-fallback", upstreamProtocol: "openai", models: "gpt-5.6-sol",
			}}, []string{business.server.URL})
			updateReasoningTestChannel(t, env, 1, func(cfg *model.Config) {
				cfg.ModelEntries[0].RedirectModel = tc.decisionModel
			})
			body := `{"model":"gpt-5.6-sol","reasoning_effort":"low","messages":[{"role":"user","content":[{"type":"text","text":"Inspect the diagram."},` + tc.content + `]}]}`
			reasoningAutoRequest(t, env, "/v1/chat/completions", json.RawMessage(body), nil)
			if got := len(judge.snapshot()); got != 0 {
				t.Errorf("decision requests=%d, want 0", got)
			}
			assertReasoningAutoEfforts(t, business.snapshot(), "low")
			if entry := waitForProxyLogMatching(t, env, func(entry *model.LogEntry) bool {
				d := entry.ReasoningDecision
				return d != nil && d.ContextIncomplete && d.Status == "fallback" && d.Reason == "incomplete_context"
			}); entry == nil {
				t.Fatal("missing decision fallback in business log")
			}
		})
	}
}

func TestReasoningAutoTruncatedContextKeepsInstructions(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"chat", "codex_agents", "codex_user_instructions"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			judge := newReasoningAutoJudge(t, "low")
			business := newReasoningAutoBusiness(t)
			upstream, endpoint, field := "openai", "/v1/chat/completions", "messages"
			markers := []string{"System rule: preserve historical state transitions.", "Developer rule: preserve concurrent writes."}
			items := []any{
				map[string]any{"role": "system", "content": markers[0] + strings.Repeat("规则。", 5000)},
				map[string]any{"role": "developer", "content": markers[1] + strings.Repeat("约束。", 5000)},
			}
			body := map[string]any{"model": "gpt-5.6-sol"}
			if kind != "chat" {
				upstream, endpoint, field = "codex", "/v1/responses", "input"
				prefix := "# AGENTS.md instructions\n"
				if kind == "codex_user_instructions" {
					prefix = "<user_instructions>\n"
				}
				markers = []string{"Top-level rule: preserve historical state transitions.", prefix + "Repository rule: preserve concurrent writes."}
				body["instructions"] = markers[0] + strings.Repeat("规则。", 5000)
				items = []any{map[string]any{"role": "user", "content": markers[1] + strings.Repeat("约束。", 5000)}}
			}
			items = append(items,
				map[string]any{"role": "user", "content": "Perform the migration."},
				map[string]any{"role": "assistant", "content": strings.Repeat("中间步骤已完成。", 5000)},
				map[string]any{"role": "user", "content": "Continue with verification."},
				map[string]any{"role": "assistant", "content": "Recent tail: verification is still pending."},
			)
			body[field] = items
			env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
				name: "instructions", upstreamProtocol: upstream, models: "gpt-5.6-sol",
			}}, []string{business.server.URL})
			reasoningAutoRequest(t, env, endpoint, body, nil)
			decisions := judge.snapshot()
			if len(decisions) != 1 {
				t.Fatalf("decision requests=%d, want 1", len(decisions))
			}
			conversation := decisions[0].Conversation
			if len(conversation) > 24*1024 || !utf8.ValidString(conversation) {
				t.Fatalf("invalid truncated context: bytes=%d UTF-8=%v", len(conversation), utf8.ValidString(conversation))
			}
			for _, required := range append(markers, "original task: Perform the migration.", "latest user request: Continue with verification.", "Recent tail: verification is still pending.") {
				if !strings.Contains(conversation, required) {
					t.Errorf("truncated decision omitted %q", required)
				}
			}
			assertReasoningAutoEfforts(t, business.snapshot(), "low")
		})
	}
}

/**
 * @brief Capture one decision at the System One boundary and check its byte budget.
 * @param t Test case.
 * @param upstream Business protocol.
 * @param endpoint Client request path.
 * @param body Business request.
 * @return Decoded conversation received by the decision service.
 */
func reasoningAutoDecisionText(t *testing.T, upstream, endpoint string, body map[string]any) string {
	t.Helper()
	judge := newReasoningAutoJudge(t, "high")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "budget", upstreamProtocol: upstream, models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	reasoningAutoRequest(t, env, endpoint, body, nil)
	decisions := judge.snapshot()
	if len(decisions) != 1 {
		t.Fatalf("decision requests=%d, want 1", len(decisions))
	}
	got := decisions[0].Conversation
	if len(got) > 24*1024 {
		t.Fatalf("oversized decision (%d bytes)", len(got))
	}
	return got
}

/**
 * @brief Preserve parallel call identities, failure facts and the latest user input.
 * @param t Test case.
 */
func TestReasoningAutoTruncatedToolBatch(t *testing.T) {
	t.Parallel()
	outputs := []string{"Exit code: 1\n" + strings.Repeat("失败🧪", 6000) + "conflict in ledger"}
	for i := 1; i <= 5; i++ {
		outputs = append(outputs, "verified "+strings.Repeat("日志", 1000))
	}
	body := reasoningAutoToolBody(outputs...)
	body["messages"] = append(body["messages"].([]any), map[string]any{"role": "user", "content": "Continue."})
	got := reasoningAutoDecisionText(t, "openai", "/v1/chat/completions", body)
	_, tail, ok := strings.Cut(got, "conversation tail follows]\n")
	if !ok || !strings.HasSuffix(tail, "latest user request: Continue.") || strings.Count(got, "Continue.") != 1 {
		t.Fatal("decision lost tool batch boundary or follow-up")
	}
	for _, want := range []string{"migration_step", "[error]", "tool: Exit code: 1", "[... omitted ...]", "conflict in ledger", "tool: verified"} {
		if !strings.Contains(tail, want) {
			t.Errorf("decision omitted %q", want)
		}
	}
	for i := range outputs {
		id := fmt.Sprintf("call-%d", i)
		if strings.Count(tail, id) != 2 {
			t.Errorf("missing call or result for %s", id)
		}
	}
}

/**
 * @brief Build a conversation with all calls in one message and all results in the next.
 * @param t Test case.
 * @param client Incoming protocol.
 * @param outputs Tool result text in call order.
 * @param failed Reports which calls failed.
 * @return Encoded request.
 */
func reasoningAutoGroupedToolBody(t *testing.T, client protocol.Protocol, outputs []string, failed func(int) bool) []byte {
	t.Helper()
	calls := make([]any, 0, len(outputs))
	results := make([]any, 0, len(outputs))
	for i, output := range outputs {
		id := fmt.Sprintf("tool-id-%04d", i)
		if client == protocol.Anthropic {
			calls = append(calls, map[string]any{"type": "tool_use", "id": id, "name": "check", "input": map[string]any{}})
			results = append(results, map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": failed(i), "content": output})
			continue
		}
		calls = append(calls, map[string]any{"functionCall": map[string]any{"id": id, "name": "check", "args": map[string]any{}}})
		field := "output"
		if failed(i) {
			field = "error"
		}
		results = append(results, map[string]any{"functionResponse": map[string]any{"id": id, "name": "check", "response": map[string]string{field: output}}})
	}
	body := map[string]any{"messages": []any{
		map[string]any{"role": "user", "content": "Check the ledger."},
		map[string]any{"role": "assistant", "content": calls},
		map[string]any{"role": "user", "content": results},
	}}
	if client == protocol.Gemini {
		body = map[string]any{"contents": []any{
			map[string]any{"role": "user", "parts": []any{map[string]string{"text": "Check the ledger."}}},
			map[string]any{"role": "model", "parts": calls},
			map[string]any{"role": "user", "parts": results},
		}}
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

/**
 * @brief Keep complete tool batches byte-for-byte compatible and retain each small batch member on truncation.
 * @param t Test case.
 */
func TestReasoningAutoGroupedToolProjection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		client protocol.Protocol
		want   string
	}{
		{protocol.Anthropic, "user: Check the ledger.\n\nassistant: tool_use: check {}\ntool_use: check {}\ntool_use: check {}\n\n\ntool: first success\nis_error: true\nledger conflict\nlast success\n"},
		{protocol.Gemini, "user: Check the ledger.\n\n\nassistant: function_call: check {}\nfunction_call: check {}\nfunction_call: check {}\n\n\ntool: check: {\"output\":\"first success\"}\ncheck: {\"error\":\"ledger conflict\"}\ncheck: {\"output\":\"last success\"}\n"},
	} {
		t.Run(string(tc.client), func(t *testing.T) {
			t.Parallel()
			outputs := []string{"first success", "ledger conflict", "last success"}
			failed := func(i int) bool { return i == 1 }
			body := reasoningAutoGroupedToolBody(t, tc.client, outputs, failed)
			got := projectReasoningContext(body, tc.client, true).text
			if got != tc.want {
				t.Errorf("short projection = %q, want %q", got, tc.want)
			}

			large := strings.Repeat("记录🧪", 4000)
			outputs[0] += large
			outputs[2] = large + outputs[2]
			body = reasoningAutoGroupedToolBody(t, tc.client, outputs, failed)
			got = projectReasoningContext(body, tc.client, true).text
			if len(got) > 24*1024 || !utf8.ValidString(got) {
				t.Fatalf("invalid truncated context: bytes=%d UTF-8=%v", len(got), utf8.ValidString(got))
			}
			for i := range outputs {
				id := fmt.Sprintf("tool-id-%04d", i)
				if count := strings.Count(got, id); count != 2 {
					t.Errorf("%q occurred %d times, want a call and a result", id, count)
				}
			}
			for _, want := range []string{"first success", "error", "ledger conflict", "last success"} {
				if !strings.Contains(got, want) {
					t.Errorf("truncated projection omitted %q", want)
				}
			}
		})
	}
}

/**
 * @brief Count omitted entries and failures when all tool IDs cannot fit.
 * @param t Test case.
 */
func TestReasoningAutoGroupedToolOmission(t *testing.T) {
	t.Parallel()
	for _, client := range []protocol.Protocol{protocol.Anthropic, protocol.Gemini} {
		t.Run(string(client), func(t *testing.T) {
			t.Parallel()
			outputs := make([]string, 1000)
			for i := range len(outputs) - 1 {
				outputs[i] = "ledger conflict"
			}
			outputs[len(outputs)-1] = "last success"
			body := reasoningAutoGroupedToolBody(t, client, outputs, func(i int) bool { return i < len(outputs)-1 })
			got := projectReasoningContext(body, client, true).text
			if len(got) > 24*1024 || !strings.Contains(got, "last success") {
				t.Errorf("oversized tool batch lost the latest result or exceeded the budget (%d bytes)", len(got))
			}
			_, summary, ok := strings.Cut(got, "[omitted ")
			if !ok {
				t.Fatal("oversized tool batch omitted its summary")
			}
			var omitted, failed int
			if _, err := fmt.Sscanf(summary, "%d entries, %d failed]", &omitted, &failed); err != nil {
				t.Fatal(err)
			}
			if omitted != len(outputs)*2-strings.Count(got, "tool-id-") || failed != len(outputs)-1-strings.Count(got, "ledger conflict") {
				t.Errorf("invalid omission counts: omitted=%d failed=%d", omitted, failed)
			}
		})
	}
}

/**
 * @brief Keep the newest exchange separate from the preceding batch of parallel tools.
 * @param t Test case.
 */
func TestReasoningAutoConsecutiveToolBatches(t *testing.T) {
	t.Parallel()
	large := strings.Repeat("x", 30000)
	body := fmt.Sprintf(`{"messages":[
		{"role":"user","content":"Review the change."},
		{"role":"assistant","content":[{"type":"tool_use","id":"early-a"},{"type":"tool_use","id":"early-b"}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"early-a","content":"%s"},{"type":"tool_result","tool_use_id":"early-b","content":"%s"}]},
		{"role":"assistant","content":[{"type":"tool_use","id":"recent"}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"recent","content":"new requirement: keep compatibility\n%s"}]}
	]}`, large, large, large)
	got := projectReasoningContext([]byte(body), protocol.Anthropic, true).text
	if strings.Contains(got, "early-") || strings.Count(got, "recent") != 2 {
		t.Error("the preceding batch displaced part of the latest exchange")
	}
	if strings.Contains(got, "[error]") || !strings.Contains(got, "new requirement") {
		t.Error("a new requirement triggers reevaluation without reporting failure")
	}
}

/**
 * @brief Keep a single copy of both ends of a long task alongside the latest tool exchange.
 * @param t Test case.
 */
func TestReasoningAutoTruncatedLongTask(t *testing.T) {
	t.Parallel()
	body := map[string]any{"model": "gpt-5.6-sol", "stream": true, "input": []any{
		map[string]any{"role": "user", "content": "Migrate ledger." + strings.Repeat("细节🧪", 4000) + "Never delete rows."},
		map[string]any{"type": "function_call", "call_id": "check", "name": "verify", "arguments": "{}"},
		map[string]any{"type": "function_call_output", "call_id": "check", "output": "begin report" + strings.Repeat("记录", 6000) + "end report"},
	}}
	got := reasoningAutoDecisionText(t, "codex", "/v1/responses", body)
	_, tail, ok := strings.Cut(got, "[context truncated")
	if !ok || !strings.Contains(got, "latest user request: Migrate ledger.") || strings.Count(got, "Migrate ledger.") != 1 || strings.Count(got, "Never delete rows.") != 1 {
		t.Fatal("decision lost task constraints")
	}
	if !strings.Contains(tail, "name: verify") || !strings.Contains(tail, "output: begin report") || !strings.HasSuffix(tail, "end report") {
		t.Fatal("decision lost call, output header or final status")
	}
}

/**
 * @brief Keep the exact limit unchanged and reclaim the space reserved for duplicate anchors.
 * @param t Test case.
 */
func TestReasoningAutoDecisionTextBudget(t *testing.T) {
	t.Parallel()
	exact := strings.Repeat("a", 24*1024-len("user: "))
	got := reasoningAutoDecisionText(t, "openai", "/v1/chat/completions", reasoningAutoChatBody(exact))
	if got != "user: "+exact {
		t.Fatal("decision at the exact byte limit was changed")
	}
	for _, role := range []string{"user", "system"} {
		overhead := len(role + ": BEGINEND\n\nassistant: OK\n\nuser: Q")
		task := "BEGIN" + strings.Repeat("a", 24577-overhead) + "END"
		body := fmt.Sprintf(`{"messages":[{"role":"%s","content":"%s"},{"role":"assistant","content":"OK"},{"role":"user","content":"Q"}]}`, role, task)
		got := projectReasoningContext([]byte(body), protocol.OpenAI, true).text
		if len(got) != 24576 || strings.Count(got, "BEGIN") != 1 || !strings.Contains(got, "latest user request: Q") {
			t.Errorf("%s one byte over budget: length=%d task copies=%d", role, len(got), strings.Count(got, "BEGIN"))
		}
	}
	outputs := make([]string, 1000)
	for i := range outputs {
		outputs[i] = fmt.Sprintf("result-%d %s", i, strings.Repeat("消息", 20))
	}
	outputs[0] = "Exit code: 1"
	batch := reasoningAutoToolBody(outputs...)
	followup := map[string]string{"role": "user"}
	batch["messages"] = append(batch["messages"].([]any), followup)
	for _, prompt := range []string{"Continue.", "Continue." + strings.Repeat("Details.", 4000)} {
		followup["content"] = prompt
		got = reasoningAutoDecisionText(t, "openai", "/v1/chat/completions", batch)
		if !strings.Contains(got, "tool: result-999") || !strings.Contains(got, "entries, 1 failed]") || !strings.Contains(got, "latest user request: Continue.") {
			t.Errorf("oversized parallel batch lost the failure, latest result or %d-byte follow-up", len(prompt))
		}
	}
}

/**
 * @brief Protect a recent rule during tool execution without allowing repeated updates to crowd out the task.
 * @param t Test case.
 */
func TestReasoningAutoMidTurnInstructions(t *testing.T) {
	t.Parallel()
	id := "verify-" + strings.Repeat("标识", 60)
	items := []any{
		map[string]string{"role": "user", "content": "Reconcile."},
		map[string]string{"type": "function_call", "name": "check", "arguments": "{}", "call_id": id},
	}
	for i := range 100 {
		items = append(items, map[string]string{"role": "developer", "content": fmt.Sprintf("Earlier reminder %d", i)})
	}
	rule := strings.Repeat("a", 120) + "NO-WRITE"
	items = append(items,
		map[string]string{"role": "developer", "content": rule + strings.Repeat("更新", 1000)},
		map[string]string{"type": "function_call_output", "call_id": id, "output": "Exit code: 1\n" + strings.Repeat("错误", 5000) + "verify failed"},
	)
	body := map[string]any{"model": "gpt-5.6-sol", "stream": true, "instructions": strings.Repeat("P", 30000), "input": items}
	got := reasoningAutoDecisionText(t, "codex", "/v1/responses", body)
	if !strings.Contains(got, rule) || !strings.Contains(got, strings.Repeat("P", 3800)) || strings.Contains(got, "Earlier reminder") {
		t.Fatal("late updates lost the latest rule or crowded out the preamble")
	}
	if strings.Count(got, "verify-") != 2 || !strings.Contains(got, "[error]") || !strings.HasSuffix(got, "verify failed") || !utf8.ValidString(got) {
		t.Fatal("interleaved instructions broke the tool exchange or hid its failure")
	}
	delete(body, "instructions")
	body["input"] = []any{items[0], items[1], items[len(items)-2], items[len(items)-1]}
	got = reasoningAutoDecisionText(t, "codex", "/v1/responses", body)
	if !strings.Contains(got, strings.Repeat("更新", 600)) {
		t.Fatal("unused preamble allowance was lost to the latest tool result")
	}
}

/**
 * @brief Preserve a readable preamble and distinguish identical user text from separate turns.
 * @param t Test case.
 */
func TestReasoningAutoManyInstructions(t *testing.T) {
	t.Parallel()
	var messages []map[string]string
	for i := range 33 {
		messages = append(messages, map[string]string{"role": "system", "content": fmt.Sprintf("rule-%02d %s", i, strings.Repeat("规则", 1000))})
	}
	messages = append(messages,
		map[string]string{"role": "user", "content": "Continue."},
		map[string]string{"role": "assistant", "content": strings.Repeat("progress ", 4000)},
		map[string]string{"role": "user", "content": "Continue."},
	)
	got := reasoningAutoDecisionText(t, "openai", "/v1/chat/completions", map[string]any{"model": "gpt-5.6-sol", "messages": messages})
	if !strings.Contains(got, "rule-00 "+strings.Repeat("规则", 20)) || strings.Contains(got, "rule-32") {
		t.Fatal("too many long rules should retain a readable prefix of the preamble")
	}
	if strings.Count(got, "Continue.") != 2 || !strings.Contains(got, "original task: Continue.") || !strings.HasSuffix(got, "latest user request: Continue.") {
		t.Fatal("two identical requests from separate turns must retain their distinct roles")
	}

	messages = messages[:0]
	for i := range 100 {
		size := 236
		if i == 99 {
			size = 206 // All roles and separators bring this projection to 24,577 bytes.
		}
		messages = append(messages, map[string]string{"role": "system", "content": fmt.Sprintf("rule-%02d %s", i, strings.Repeat("x", size-8))})
	}
	messages = append(messages, map[string]string{"role": "user", "content": "Q"})
	got = reasoningAutoDecisionText(t, "openai", "/v1/chat/completions", map[string]any{"model": "gpt-5.6-sol", "messages": messages})
	if !strings.Contains(got, "rule-99") || len(got) < 24*1024-100 {
		t.Errorf("unused budget did not restore the remaining rules (%d bytes)", len(got))
	}
}

func TestReasoningAutoToolMultimodalOutputBreaksDowngrade(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"function_call_output", "custom_tool_call_output"} {
		for _, contentType := range []string{"input_image", "image_url", "input_file"} {
			for _, encoded := range []bool{false, true} {
				for _, reuse := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/encoded=%v/reuse=%v", kind, contentType, encoded, reuse), func(t *testing.T) {
						t.Parallel()
						judge := newReasoningAutoJudge(t, "high", "low:0.4", "low:0.4", "low:0.4")
						business := newReasoningAutoBusiness(t)
						env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
							name: "tool-output", upstreamProtocol: "codex", models: "gpt-5.6-sol",
						}}, []string{business.server.URL})
						headers := map[string]string{"Session-Id": "multimodal-output"}
						makeBody := func(text string) map[string]any {
							return map[string]any{"model": "gpt-5.6-sol", "input": []any{map[string]any{"role": "user", "content": text}}}
						}
						reasoningAutoRequest(t, env, "/v1/responses", makeBody("Inspect the visual failure in this UI."), headers)
						reasoningAutoRequest(t, env, "/v1/responses", makeBody("The plan is ready."), headers)
						part := map[string]any{"type": contentType}
						switch contentType {
						case "input_image":
							part["image_url"], part["detail"] = "data:image/png;base64,AA==", "original"
						case "image_url":
							part["image_url"] = map[string]any{"url": "https://example.invalid/screenshot.png"}
						case "input_file":
							part["file_data"], part["filename"] = "data:application/pdf;base64,AA==", "diagram.pdf"
						}
						var output any = []any{map[string]any{"type": "input_text", "text": "Captured evidence."}, part}
						if encoded {
							data, err := json.Marshal(output)
							if err != nil {
								t.Fatal(err)
							}
							output = string(data)
						}
						body := makeBody("Inspect the visual failure in this UI.")
						call := map[string]any{"type": strings.TrimSuffix(kind, "_output"), "name": "capture", "call_id": "call-evidence"}
						if kind == "function_call_output" {
							call["arguments"] = "{}"
						} else {
							call["input"] = "{}"
						}
						items := append(body["input"].([]any), call, map[string]any{"type": kind, "call_id": "call-evidence", "output": output})
						if !reuse {
							items = append(items, map[string]any{"role": "user", "content": "Continue using the captured evidence."})
						}
						body["input"] = items
						reasoningAutoRequest(t, env, "/v1/responses", body, headers)
						reasoningAutoRequest(t, env, "/v1/responses", makeBody("Finish the mechanical work."), headers)
						reasoningAutoRequest(t, env, "/v1/responses", makeBody("Report the result."), headers)
						assertReasoningAutoEfforts(t, business.snapshot(), "high", "high", "high", "high", "low")
						if got := len(judge.snapshot()); got != 4 {
							t.Fatalf("decision calls=%d, want 4; multimodal evidence must skip judgment", got)
						}
						entry := waitForProxyLogMatching(t, env, func(entry *model.LogEntry) bool {
							d := entry.ReasoningDecision
							return d != nil && d.ContextIncomplete && d.Status == "fallback" && d.Reason == "incomplete_context"
						})
						if entry == nil {
							t.Fatal("multimodal tool output did not record incomplete context")
						}
						if reuse && entry.ReasoningDecision.Trigger != "tool_continuation" {
							t.Fatalf("expected reuse turn, got trigger %q", entry.ReasoningDecision.Trigger)
						}
					})
				}
			}
		}
	}
}

func TestReasoningAutoTextToolOutputRemainsComplete(t *testing.T) {
	t.Parallel()
	const listing = `[{"type":"file","name":"a.go"}]`
	if text := reasoningAutoDecisionText(t, "openai", "/v1/chat/completions", reasoningAutoToolBody(listing)); !strings.Contains(text, listing) {
		t.Fatal("a file listing is ordinary tool text")
	}
	const records = `[{"error":"database offline"},{"type":"record","details":"rollback failed"}]`
	for _, kind := range []string{"function_call_output", "custom_tool_call_output"} {
		for _, output := range []any{
			records,
			`{"metadata":{"exit_code":0},"text":"completed"}`,
			`[{"file":"a.go","size":12}]`,
			`[1,2,3]`,
			`[{"type":"input_text","text":"completed"}]`,
			[]any{map[string]any{"type": "input_text", "text": "completed"}},
		} {
			t.Run(fmt.Sprintf("%s/%T/%v", kind, output, output), func(t *testing.T) {
				t.Parallel()
				judge := newReasoningAutoJudge(t, "high")
				business := newReasoningAutoBusiness(t)
				env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
					name: "text-output", upstreamProtocol: "codex", models: "gpt-5.6-sol",
				}}, []string{business.server.URL})
				body := map[string]any{"model": "gpt-5.6-sol", "input": []any{
					map[string]any{"role": "user", "content": "Complete the migration."},
					map[string]any{"type": kind, "call_id": "call-text", "output": output},
					map[string]any{"role": "user", "content": "Verify the result."},
				}}
				reasoningAutoRequest(t, env, "/v1/responses", body, nil)
				if got := len(judge.snapshot()); got != 1 {
					t.Fatalf("pure text output skipped judgment: requests=%d", got)
				}
				if output == records && !strings.Contains(judge.snapshot()[0].Conversation, records) {
					t.Fatal("the original tool records were not preserved")
				}
				assertReasoningAutoEfforts(t, business.snapshot(), "high")
			})
		}
	}
}

func TestReasoningAutoTruncatedContextCountsTowardDowngrade(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "high", "low:0.4", "low:0.4")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "truncated", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	headers := map[string]string{"Session-Id": "truncated-downgrade"}
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Complex unresolved migration."), headers)
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("The plan is ready."), headers)
	body := reasoningAutoToolBody(strings.Repeat("并发写入已处理。", 5000))
	body["messages"] = append(body["messages"].([]any), map[string]any{"role": "user", "content": "Finish."})
	reasoningAutoRequest(t, env, "/v1/chat/completions", body, headers)
	assertReasoningAutoEfforts(t, business.snapshot(), "high", "high", "low")
	decisions := judge.snapshot()
	if len(decisions) != 3 {
		t.Fatalf("decision calls=%d, want 3", len(decisions))
	}
	if got := decisions[2].Conversation; len(got) > 24*1024 || !strings.Contains(got, "latest user request: Finish.") {
		t.Fatalf("truncated decision context len=%d lacks latest user request", len(got))
	}
	entry := waitForProxyLogMatching(t, env, func(entry *model.LogEntry) bool {
		decision := entry.ReasoningDecision
		return decision != nil && decision.Status == "decided" && decision.AppliedEffort == "low"
	})
	if entry == nil {
		t.Fatal("truncated downgrade did not persist its decision log")
	}
}

func TestReasoningAutoFirstFailureUsesModelDefault(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "invalid", "high")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "first-fallback", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	headers := map[string]string{"Session-Id": "first-failure"}
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Business should succeed when the first decision is invalid."), headers)
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Try the next automatic turn."), headers)
	assertReasoningAutoEfforts(t, business.snapshot(), "", "high")
	if got := len(judge.snapshot()); got != 2 {
		t.Fatalf("next turn did not recover from decision failure: calls=%d", got)
	}
}

func TestReasoningAutoChannelRulesOverrideAppliedEffort(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "xhigh", "medium")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "rule-override", upstreamProtocol: "openai", models: "gpt-5.6-sol",
		customRequestRules: &model.CustomRequestRules{Body: []model.CustomBodyRule{{
			Action: model.RuleActionOverride, Path: "reasoning_effort", Value: json.RawMessage(`"low"`),
		}}},
	}}, []string{business.server.URL})
	headers := map[string]string{"Session-Id": "rules"}
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Complex task."), headers)
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoToolBody("completed"), headers)
	assertReasoningAutoEfforts(t, business.snapshot(), "low", "low")
	decisions := judge.snapshot()
	if len(decisions) != 2 || reasoningAutoJudgedPreviousEfforts(t, env, 2)[1] != "" {
		t.Fatalf("unapplied suggestion became effective state: decisions=%+v", decisions)
	}
	entry := waitForProxyLogMatching(t, env, func(entry *model.LogEntry) bool {
		return entry.ClientProtocol != util.ProtocolSystemOne && entry.ReasoningDecision != nil && entry.ReasoningDecision.SuggestedEffort == "xhigh"
	})
	if entry == nil || entry.ThinkingEffort != "low" || entry.ReasoningDecision.AppliedEffort != "low" || entry.ReasoningDecision.Reason != "channel_rules_override" {
		t.Fatalf("channel override was not explained in the business log: %+v", entry)
	}
}

func TestReasoningAutoIgnoresResponsesSubresources(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "high")
	requests := make(chan []byte, 1)
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"cmp-1","object":"response.compaction","output":[{"type":"compaction","encrypted_content":"opaque"}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
	}))
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "compact", upstreamProtocol: "codex", models: "gpt-5.6-sol",
	}}, []string{upstream.URL})
	reasoningAutoRequest(t, env, "/v1/responses/compact", map[string]any{"model": "gpt-5.6-sol", "input": []any{
		map[string]any{"role": "user", "content": "long history"},
	}}, map[string]string{"Session-Id": "compact"})
	assertReasoningAutoEfforts(t, [][]byte{<-requests}, "")
	reasoningAutoRequest(t, env, "/v1/responses", map[string]any{"model": "gpt-5.6-sol", "input": []any{
		map[string]any{"role": "user", "content": "long history"},
		map[string]any{"type": "compaction_trigger"},
	}}, map[string]string{"Session-Id": "compact"})
	assertReasoningAutoEfforts(t, [][]byte{<-requests}, "")
	if got := len(judge.snapshot()); got != 0 {
		t.Fatalf("compaction called the decision model: calls=%d", got)
	}
}

func TestReasoningAutoIdentityIsolation(t *testing.T) {
	t.Parallel()
	for _, dimension := range []string{"no_session", "token", "thread", "model", "protocol"} {
		t.Run(dimension, func(t *testing.T) {
			t.Parallel()
			judge := newReasoningAutoJudge(t, "high", "low")
			business := newReasoningAutoBusiness(t)
			env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
				name: "isolated", upstreamProtocol: "openai", models: "gpt-5.6-sol,gpt-5.6-luna",
			}}, []string{business.server.URL})
			headers := map[string]string{"Session-Id": "shared-session", "Thread-Id": "thread-a"}
			if dimension == "no_session" {
				headers = nil
			}
			reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Complex task."), headers)
			body := reasoningAutoChatBody("Mechanical task.")
			path := "/v1/chat/completions"
			switch dimension {
			case "token":
				injectAPIToken(env.server.authService, "second-token", 0, 2)
				headers["Authorization"] = "Bearer second-token"
			case "thread":
				headers["Thread-Id"] = "thread-b"
			case "model":
				body["model"] = "gpt-5.6-luna"
			case "protocol":
				path = "/v1/responses"
				body = map[string]any{"model": "gpt-5.6-sol", "input": []any{map[string]any{"role": "user", "content": "Mechanical task."}}}
			}
			reasoningAutoRequest(t, env, path, body, headers)
			assertReasoningAutoEfforts(t, business.snapshot(), "high", "low")
			decisions := judge.snapshot()
			if len(decisions) != 2 || reasoningAutoJudgedPreviousEfforts(t, env, 2)[1] != "" {
				t.Fatalf("reasoning state leaked across %s: %+v", dimension, decisions)
			}
		})
	}
}

func TestReasoningAutoStateExpiresWithExecutionSessionTTL(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "high", "low")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "state-expiration", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	const ttl = 50 * time.Millisecond
	env.server.responsesExecutionSessions.ttlOverride = ttl
	headers := map[string]string{"Session-Id": "expired-session"}
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Complex migration."), headers)
	time.Sleep(2 * ttl)
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Independent mechanical work after expiry."), headers)
	assertReasoningAutoEfforts(t, business.snapshot(), "high", "low")
	decisions := judge.snapshot()
	if len(decisions) != 2 || reasoningAutoJudgedPreviousEfforts(t, env, 2)[1] != "" {
		t.Fatalf("expired state remained available to the decision service: %+v", decisions)
	}
}

/**
 * @brief 验证第 1024 个会话仍可续用，超出容量的同一身份每次独立判档。
 * @param t 测试上下文。
 */
func TestReasoningAutoStateCapacityKeepsExistingSessionsAndIndependentOverflow(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "medium", "high", "low")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "bounded-state", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})

	const retainedSessions = 1024
	now, ttl := time.Now(), env.server.responsesExecutionSessions.sessionTTL()
	for session := range retainedSessions - 1 {
		env.server.reasoningStates.get(fmt.Sprintf("prefill-%d", session), now, ttl)
	}

	retainedHeaders := map[string]string{"Session-Id": "last-retained-session"}
	overflowHeaders := map[string]string{"Session-Id": "overflow-session"}
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Retained task."), retainedHeaders)
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("New complex task."), overflowHeaders)
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("New mechanical task."), overflowHeaders)
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoToolBody("completed"), retainedHeaders)

	if got := len(judge.snapshot()); got != 3 {
		t.Fatalf("decision count=%d, want 3", got)
	}
	if previous := reasoningAutoJudgedPreviousEfforts(t, env, 3); !slices.Equal(previous, []string{"", "", ""}) {
		t.Fatalf("expected independent decisions, previous efforts=%v", previous)
	}
	assertReasoningAutoEfforts(t, business.snapshot(), "medium", "high", "low", "medium")
}

func TestReasoningAutoFailoverReusesSuggestionAndCommitsSupportedTarget(t *testing.T) {
	t.Parallel()
	for _, target := range []struct{ name, model, effort string }{
		// An uncatalogued redirect target still serves the logical model, so the
		// suggestion is clamped to the logical model's levels.
		{name: "unknown", model: "private-unknown-model", effort: "xhigh"},
		// A catalogued budget-only target rejects effort levels, so nothing is injected.
		{name: "budget only", model: "gemini-2.5-pro", effort: ""},
		{name: "supported", model: "gpt-5.5", effort: "xhigh"},
		// low/high/max targets serve hard work with max; the session keeps xhigh.
		{name: "coarse", model: "kimi-k3", effort: "max"},
	} {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()
			judge := newReasoningAutoJudge(t, "xhigh")
			firstRequests := make(chan []byte, 1)
			first := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				firstRequests <- body
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":{"type":"server_error","message":"temporary outage"}}`)
			}))
			t.Cleanup(first.Close)
			business := newReasoningAutoBusiness(t)
			env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{
				{name: "first", upstreamProtocol: "openai", priority: 100, modelEntries: []model.ModelEntry{{Model: "gpt-5.6-sol", RedirectModel: target.model}}},
				{name: "supported", upstreamProtocol: "openai", priority: 90, models: "gpt-5.6-sol"},
			}, []string{first.URL, business.server.URL})
			headers := map[string]string{"Session-Id": "retry-turn"}
			reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Complex migration."), headers)
			assertReasoningAutoEfforts(t, [][]byte{<-firstRequests}, target.effort)
			// The failed first attempt must not consume the successful target's commit.
			reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoToolBody("mechanical step completed"), headers)
			assertReasoningAutoEfforts(t, business.snapshot(), "xhigh", "xhigh")
			if got := len(judge.snapshot()); got != 1 {
				t.Fatalf("route retry or tool continuation repeated decision: calls=%d", got)
			}
		})
	}
	t.Run("keys", func(t *testing.T) {
		t.Parallel()
		judge := newReasoningAutoJudge(t, "xhigh")
		requests := make(chan []byte, 2)
		upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil || !json.Valid(body) {
				t.Errorf("invalid key retry request: body=%s error=%v", body, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			requests <- body
			w.Header().Set("Content-Type", "application/json")
			if r.Header.Get("Authorization") == "Bearer sk-first" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"error":{"type":"server_error","message":"first key unavailable"}}`)
				return
			}
			if r.Header.Get("Authorization") != "Bearer sk-second" {
				t.Errorf("unexpected retry key: %q", r.Header.Get("Authorization"))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"id":"chat-key-retry","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
		}))
		env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
			name: "retry-keys", upstreamProtocol: "openai", models: "gpt-5.6-sol", apiKey: "sk-first", retryOtherKeysOnFailure: true,
		}}, []string{upstream.URL})
		if err := env.store.CreateAPIKeysBatch(context.Background(), []*model.APIKey{{
			ChannelID: 2, KeyIndex: 1, APIKey: "sk-second", Priority: -1, KeyStrategy: model.KeyStrategySequential,
		}}); err != nil {
			t.Fatal(err)
		}
		reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Complex task requiring a second key."), map[string]string{"Session-Id": "key-retry"})
		if len(requests) != 2 {
			t.Fatalf("same-channel key retry sent %d attempts, want 2", len(requests))
		}
		assertReasoningAutoEfforts(t, [][]byte{<-requests, <-requests}, "xhigh", "xhigh")
		if got := len(judge.snapshot()); got != 1 {
			t.Fatalf("same-channel key retry repeated decision: calls=%d", got)
		}
	})
}

/**
 * @brief 验证 Gemini 动态建议在重定向到 Claude 后服从实际模型能力。
 * @param t 测试上下文。
 */
func TestReasoningAutoGeminiRedirectUsesClaudeCapabilities(t *testing.T) {
	const logicalModel = "gpt-5.6-sol"
	for _, target := range []struct {
		model, mode, effort string
		budget              int64
	}{
		{model: "claude-sonnet-4-5", mode: "enabled", budget: 2048},
		{model: "claude-opus-4-7", mode: "adaptive", effort: "xhigh"},
	} {
		t.Run(target.model, func(t *testing.T) {
			judge := newReasoningAutoJudge(t, "xhigh")
			requests := make(chan []byte, 1)
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				requests <- body
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"message","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`)
			}))
			env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
				name: "business", upstreamProtocol: "anthropic",
				modelEntries: []model.ModelEntry{{Model: logicalModel, RedirectModel: target.model}},
			}}, []string{upstream.URL})
			request := json.RawMessage(`{"contents":[{"role":"user","parts":[{"text":"Plan a complex migration."}]}],"generationConfig":{"thinkingConfig":{"thinkingBudget":2048}}}`)
			reasoningAutoRequest(t, env, "/v1beta/models/"+logicalModel+":generateContent", request, nil)
			wire := gjson.ParseBytes(<-requests)
			if len(judge.snapshot()) != 1 || wire.Get("thinking.type").Str != target.mode ||
				wire.Get("output_config.effort").Str != target.effort || wire.Get("thinking.budget_tokens").Int() != target.budget {
				t.Fatalf("wrong target thinking configuration: %s", wire.Raw)
			}
		})
	}
}

/**
 * @brief 验证只有价格信息的重定向目标仍沿用逻辑模型的思考等级。
 * @param t 测试上下文。
 */
func TestReasoningAutoRedirectKeepsEffortForPriceOnlyTarget(t *testing.T) {
	const target = "private-priced-model"
	judge := newReasoningAutoJudge(t, "xhigh")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "priced", upstreamProtocol: "openai", modelEntries: []model.ModelEntry{{Model: "gpt-5.6-sol", RedirectModel: target}},
	}}, []string{business.server.URL})
	if err := util.InstallCustomModelPricing(map[string]util.ModelPricing{target: {InputPrice: 1, OutputPrice: 2}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = util.InstallCustomModelPricing(nil) })
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Complex migration."), nil)
	requests := business.snapshot()
	assertReasoningAutoEfforts(t, requests, "xhigh")
	if modelName := gjson.GetBytes(requests[0], "model").String(); modelName != target {
		t.Fatalf("upstream model = %q, want %q", modelName, target)
	}
}

func TestReasoningAutoOverriddenRetryKeepsCommittedState(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "xhigh", "low")
	firstRequests := make(chan []byte, 2)
	first := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		firstRequests <- body
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"type":"server_error","message":"temporary outage"}}`)
	}))
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{
		{name: "first", upstreamProtocol: "openai", priority: 100, models: "gpt-5.6-sol"},
		{name: "override", upstreamProtocol: "openai", priority: 90, models: "gpt-5.6-sol",
			customRequestRules: &model.CustomRequestRules{Body: []model.CustomBodyRule{{
				Action: model.RuleActionOverride, Path: "reasoning_effort", Value: json.RawMessage(`"low"`),
			}}}},
	}, []string{first.URL, business.server.URL})
	headers := map[string]string{"Session-Id": "committed-retry"}
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Complex migration."), headers)
	assertReasoningAutoEfforts(t, [][]byte{<-firstRequests}, "xhigh")
	// The first attempt committed xhigh; the overridden retry must not force a new decision.
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoToolBody("mechanical step completed"), headers)
	if got := len(judge.snapshot()); got != 1 {
		t.Fatalf("overridden retry discarded committed state: decision calls=%d", got)
	}
}

func TestReasoningAutoOlderHTTPDecisionCannotReplaceNewerState(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "low", "xhigh")
	olderStarted := make(chan struct{})
	releaseOlder := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseOlder) }) })
	respond := judge.respond
	judge.respond = func(w http.ResponseWriter, r *http.Request, index int) {
		if index == 0 {
			close(olderStarted)
			select {
			case <-releaseOlder:
			case <-r.Context().Done():
				return
			}
		}
		respond(w, r, index)
	}
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "concurrent", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	headers := map[string]string{"Session-Id": "concurrent-session"}
	olderDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		olderDone <- doProxyRequest(t, env.engine, "/v1/chat/completions", reasoningAutoChatBody("Older simple task."), headers)
	}()
	select {
	case <-olderStarted:
	case <-time.After(time.Second):
		t.Fatal("older decision did not start")
	}
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Newer complex task."), headers)
	releaseOnce.Do(func() { close(releaseOlder) })
	select {
	case response := <-olderDone:
		if response.Code != http.StatusOK {
			t.Fatalf("older request status=%d body=%s", response.Code, response.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("older request did not finish")
	}
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoToolBody("completed"), headers)
	assertReasoningAutoEfforts(t, business.snapshot(), "xhigh", "low", "xhigh")
	if got := len(judge.snapshot()); got != 2 {
		t.Fatalf("tool continuation should reuse newer state; decisions=%d", got)
	}
}

func TestReasoningAutoCanceledBeforeBusinessSendDoesNotCommit(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "high", "xhigh")
	decisionStarted := make(chan struct{})
	respond := judge.respond
	judge.respond = func(w http.ResponseWriter, r *http.Request, index int) {
		if index == 1 {
			close(decisionStarted)
			<-r.Context().Done()
			return
		}
		respond(w, r, index)
	}
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "cancel", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	headers := map[string]string{"Session-Id": "cancel-before-send"}
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("Complex task."), headers)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	encoded, err := json.Marshal(reasoningAutoChatBody("Even more complex task."))
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(encoded)).WithContext(ctx)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer test-api-key")
	request.Header.Set("Session-Id", headers["Session-Id"])
	done := make(chan struct{})
	go func() {
		env.engine.ServeHTTP(httptest.NewRecorder(), request)
		close(done)
	}()
	select {
	case <-decisionStarted:
	case <-time.After(time.Second):
		t.Fatal("cancelled request did not reach decision service")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancelled request did not finish")
	}
	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoToolBody("completed"), headers)
	assertReasoningAutoEfforts(t, business.snapshot(), "high", "high")
	if got := len(judge.snapshot()); got != 2 {
		t.Fatalf("cancelled turn changed effective state; decisions=%d", got)
	}
}

func TestReasoningAutoWebsocketIncrementalAndReplayShareDecision(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "low", "xhigh")
	requests := make(chan []byte, 3)
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade reasoning business websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		connection := handshakes.Add(1)
		turns := 1
		if connection == 1 {
			turns = 2
		}
		for turn := range turns {
			_, body, err := conn.ReadMessage()
			if err != nil {
				t.Errorf("read reasoning websocket business request: %v", err)
				return
			}
			requests <- body
			if connection == 1 && turn == 1 {
				_ = conn.WriteJSON(map[string]any{
					"type": "error", "status": http.StatusBadRequest,
					"error": map[string]any{"type": "invalid_request_error", "code": "previous_response_not_found", "message": "No response found for previous_response_id resp-first"},
				})
				return
			}
			id, text := "resp-first", "settled migration context"
			if connection != 1 {
				id, text = "resp-replayed", "complex analysis complete"
			}
			if err := conn.WriteJSON(reasoningAutoCompletedEvent(id, text)); err != nil {
				t.Errorf("write reasoning websocket completion: %v", err)
				return
			}
		}
	}))
	t.Cleanup(upstream.Close)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "native", upstreamProtocol: "codex", websockets: true, models: "gpt-5.6-sol",
	}}, []string{upstream.URL})
	conn := dialResponsesWebsocketWithSessionID(t, env.engine, "ws-history")
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "gpt-5.6-sol(auto)", "reasoning": map[string]any{"effort": "high", "summary": "auto"}, "input": []any{
		map[string]any{"type": "reasoning", "id": "rs-history", "encrypted_content": "opaque-encrypted-context"},
		map[string]any{"role": "user", "content": "Migrate the database without losing concurrent writes."},
	}}); err != nil {
		t.Fatal(err)
	}
	readWebsocketUntilType(t, conn, "response.completed")
	if err := conn.WriteJSON(map[string]any{"type": "response.create", "previous_response_id": "resp-first", "reasoning": map[string]any{"effort": "low", "summary": "auto"}, "input": []any{
		map[string]any{"role": "user", "content": "Continue; now prove the rollback remains lock-free."},
	}}); err != nil {
		t.Fatal(err)
	}
	readWebsocketUntilType(t, conn, "response.completed")
	first, incremental, replay := <-requests, <-requests, <-requests
	assertReasoningAutoEfforts(t, [][]byte{first, incremental, replay}, "low", "xhigh", "xhigh")
	for _, body := range [][]byte{first, incremental, replay} {
		if gjson.GetBytes(body, "model").String() != "gpt-5.6-sol" || gjson.GetBytes(body, "reasoning.summary").String() != "auto" {
			t.Fatalf("native WS model or summary changed: %s", body)
		}
	}
	if gjson.GetBytes(incremental, "input.#").Int() != 1 || gjson.GetBytes(incremental, "previous_response_id").String() != "resp-first" {
		t.Fatalf("native turn was not incremental: %s", incremental)
	}
	if gjson.GetBytes(replay, "input.#").Int() != 4 || gjson.GetBytes(replay, "previous_response_id").Exists() || handshakes.Load() != 2 {
		t.Fatalf("reconnected turn lost full replay: handshakes=%d body=%s", handshakes.Load(), replay)
	}
	if gjson.GetBytes(replay, "input.0.type").String() != "reasoning" || gjson.GetBytes(replay, "input.0.encrypted_content").String() != "opaque-encrypted-context" {
		t.Fatalf("reconnected replay lost valid opaque reasoning: %s", replay)
	}
	decisions := judge.snapshot()
	if len(decisions) != 2 {
		t.Fatalf("WS replay repeated decision call: calls=%d", len(decisions))
	}
	for _, retained := range []string{"without losing concurrent writes", "settled migration context", "prove the rollback remains lock-free"} {
		if !strings.Contains(decisions[1].Conversation, retained) {
			t.Fatalf("incremental WS decision lost %q: %q", retained, decisions[1].Conversation)
		}
	}
}

/**
 * @brief 验证 Persistent 更新在原生 WebSocket 增量及重连时生效，并保留先前待确认的自动降级。
 * @param t 测试生命周期。
 */
func TestReasoningAutoWebsocketPersistentUpdateSurvivesReplay(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "high", "low:0.4", "low:0.4")
	const attempts = 6
	requests := make(chan []byte, attempts)
	var sent atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade Persistent websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			_, request, err := conn.ReadMessage()
			if err != nil {
				t.Errorf("read Persistent websocket request: %v", err)
				return
			}
			requestNumber := sent.Add(1)
			requests <- request
			if requestNumber == 4 {
				err = conn.WriteJSON(map[string]any{
					"type": "error", "status": http.StatusBadRequest,
					"error": map[string]any{"code": "previous_response_not_found", "message": "No response found for previous_response_id resp-persistent-3"},
				})
			} else {
				turn := requestNumber
				if requestNumber > 4 {
					turn--
				}
				err = conn.WriteJSON(reasoningAutoCompletedEvent(fmt.Sprintf("resp-persistent-%d", turn), "business answer"))
			}
			if err != nil {
				t.Errorf("write Persistent websocket response: %v", err)
				return
			}
			if requestNumber == 4 || requestNumber == attempts {
				return
			}
		}
	}))
	t.Cleanup(upstream.Close)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "native", upstreamProtocol: "codex", websockets: true, models: "gpt-6.3-astra",
	}}, []string{upstream.URL})
	conn := dialResponsesWebsocketWithSessionID(t, env.engine, "persistent-ws")
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for i, update := range []string{"", "", "disabled", "", "medium"} {
		input := []any{map[string]any{"role": "user", "content": fmt.Sprintf("Continue the migration, step %d.", i+1)}}
		if i == 3 {
			input = []any{
				map[string]any{"type": "function_call", "name": "verify_migration", "call_id": "call-verify", "arguments": "{}"},
				map[string]any{"type": "function_call_output", "call_id": "call-verify", "output": "Verification passed."},
			}
		}
		if update != "" {
			input = append(input, map[string]any{"type": "configuration_update", "reasoning": map[string]any{"effort": update}})
		}
		body := map[string]any{"type": "response.create", "input": input}
		if i == 0 {
			body["model"] = "gpt-6.3-astra"
		} else {
			body["previous_response_id"] = fmt.Sprintf("resp-persistent-%d", i)
		}
		if err := conn.WriteJSON(body); err != nil {
			t.Fatal(err)
		}
		readWebsocketUntilType(t, conn, "response.completed")
		if want := []int{1, 2, 2, 2, 3}[i]; len(judge.snapshot()) != want {
			t.Fatalf("Persistent websocket turn %d: decisions=%d, want %d", i+1, len(judge.snapshot()), want)
		}
	}
	if got := len(requests); got != attempts {
		t.Fatalf("Persistent websocket requests=%d, want %d", got, attempts)
	}
	var bodies [][]byte
	for range attempts {
		bodies = append(bodies, <-requests)
	}
	assertReasoningAutoEfforts(t, bodies, "high", "high", "", "", "", "low")
	const updateEffort = `input.#(type=="configuration_update").reasoning.effort`
	if got := gjson.GetBytes(bodies[2], updateEffort).Str; got != "disabled" {
		t.Fatalf("turn did not send the original Persistent update: %s", bodies[2])
	}
	if got := gjson.GetBytes(bodies[3], "previous_response_id").Str; got != "resp-persistent-3" {
		t.Fatalf("expected incremental continuation before replay: %s", bodies[3])
	}
	if replay := gjson.ParseBytes(bodies[4]); replay.Get("previous_response_id").Exists() || replay.Get(updateEffort).Str != "disabled" {
		t.Fatalf("replayed turn lost Persistent configuration: %s", bodies[4])
	}
	// The upstream history still holds "disabled", which a baseline alone cannot override.
	if got := gjson.GetBytes(bodies[5], `input.#(type=="configuration_update")#.reasoning.effort`).Raw; got != `["low"]` {
		t.Fatalf("turn did not replace the ordinary update with the automatic level: %s", bodies[5])
	}
	// 第 2 轮也建议 low 但未采用；日志异步落库，只按建议等级会误取到它。
	entry := waitForProxyLogMatching(t, env, func(entry *model.LogEntry) bool {
		return entry.ReasoningDecision != nil && entry.ReasoningDecision.AppliedEffort == "low"
	})
	if entry == nil || entry.ThinkingEffort != "low" || entry.ReasoningDecision.AppliedEffort != "low" || entry.ReasoningDecision.Reason != "" {
		t.Fatalf("automatic level was not applied over the inherited update: %+v", entry)
	}
}

func TestReasoningAutoHTTPAndWebsocketShareState(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "high", "low:0.4", "medium:0.4")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "shared-transports", upstreamProtocol: "codex", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	headers := map[string]string{"Session-Id": "same-execution", "Thread-Id": "same-thread"}
	reasoningAutoRequest(t, env, "/v1/responses", map[string]any{
		"model": "gpt-5.6-sol", "stream": false, "input": []any{map[string]any{"role": "user", "content": "Analyze a difficult migration."}},
	}, headers)
	conn := dialResponsesWebsocketWithTokenAndHeaders(t, env.engine, "test-api-key", http.Header{
		"Session-Id": []string{headers["Session-Id"]}, "Thread-Id": []string{headers["Thread-Id"]},
	})
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "gpt-5.6-sol", "input": []any{
		map[string]any{"role": "user", "content": "The migration is settled; perform the mechanical work."},
	}}); err != nil {
		t.Fatal(err)
	}
	readWebsocketUntilType(t, conn, "response.completed")
	reasoningAutoRequest(t, env, "/v1/responses", map[string]any{
		"model": "gpt-5.6-sol", "stream": true, "previous_response_id": "resp-auto-2",
		"input": []any{
			map[string]any{"type": "reasoning", "id": "rs-local-history", "encrypted_content": "opaque-local-history"},
			map[string]any{"type": "function_call", "id": "fc-verify", "call_id": "call-verify", "name": "verify_migration", "arguments": "{}"},
			map[string]any{"type": "function_call_output", "call_id": "call-verify", "output": "migration verification completed"},
			map[string]any{"role": "user", "content": "Continue and report the result."},
		},
	}, headers)
	assertReasoningAutoEfforts(t, business.snapshot(), "high", "high", "medium")
	decisions := judge.snapshot()
	if len(decisions) != 3 || !slices.Equal(reasoningAutoJudgedPreviousEfforts(t, env, 3)[1:], []string{"high", "high"}) {
		t.Fatalf("transport switch lost reasoning state: %+v", decisions)
	}
	if !strings.Contains(decisions[2].Conversation, "migration is settled") || !strings.Contains(decisions[2].Conversation, "business answer") || !strings.Contains(decisions[2].Conversation, "migration verification completed") {
		t.Fatalf("HTTP continuation lost locally owned WS history: %q", decisions[2].Conversation)
	}
	entry := waitForProxyLogMatching(t, env, func(entry *model.LogEntry) bool {
		return entry.ClientProtocol != util.ProtocolSystemOne && entry.ReasoningDecision != nil && entry.ReasoningDecision.SuggestedEffort == "medium"
	})
	if entry == nil || entry.ThinkingEffort != "medium" || entry.ReasoningDecision.AppliedEffort != "medium" || entry.ReasoningDecision.ContextIncomplete {
		t.Fatalf("valid opaque reasoning history incorrectly caused fallback: %+v", entry)
	}
}

func TestReasoningAutoWebsocketInheritedEffortIsNotClientExplicit(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "xhigh", "low:0.4", "medium:0.4", "high")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "ws-explicit", upstreamProtocol: "codex", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	conn := dialResponsesWebsocketWithSessionID(t, env.engine, "ws-inherited-effort")
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for turn, text := range []string{"Complex migration.", "Use a low effort body hint.", "Continue.", "Finish the settled plan."} {
		body := map[string]any{"type": "response.create", "input": []any{map[string]any{"role": "user", "content": text}}}
		if turn == 0 {
			body["model"] = "gpt-5.6-sol"
		} else {
			body["previous_response_id"] = fmt.Sprintf("resp-auto-%d", turn)
		}
		if turn == 1 {
			body["reasoning"] = map[string]any{"effort": "low"}
		}
		if err := conn.WriteJSON(body); err != nil {
			t.Fatal(err)
		}
		readWebsocketUntilType(t, conn, "response.completed")
		wantCalls := turn + 1
		if got := len(judge.snapshot()); got != wantCalls {
			t.Fatalf("after WS turn %d decision calls=%d, want %d", turn+1, got, wantCalls)
		}
	}
	assertReasoningAutoEfforts(t, business.snapshot(), "xhigh", "xhigh", "medium", "high")
}

func TestReasoningAutoDecisionLogDoesNotChargeClient(t *testing.T) {
	t.Parallel()
	judge := newReasoningAutoJudge(t, "xhigh")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "billable-business", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	ctx := context.Background()
	for _, channelID := range []int64{1, 2} {
		env.editAPIKeys(t, channelID, func(key *model.APIKey) { key.CostMultiplier = 1 })
	}
	channel, err := env.store.GetConfig(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	inputPrice, outputPrice := 10.0, 20.0
	channel.ModelEntries[0].Pricing = &util.CustomModelPrice{InputPrice: &inputPrice, OutputPrice: &outputPrice}
	if _, err := env.store.UpdateConfig(ctx, channel.ID, channel); err != nil {
		t.Fatal(err)
	}
	client := &model.AuthToken{
		Token: model.HashToken("test-api-key"), CreatedAt: time.Now(), IsActive: true,
		AllowedChannelIDs: []int64{2}, CostLimitMicroUSD: 1_000_000, MaxConcurrency: 1,
	}
	if err := env.store.CreateAuthToken(ctx, client); err != nil {
		t.Fatal(err)
	}
	if err := env.server.authService.ReloadAuthTokens(); err != nil {
		t.Fatal(err)
	}
	body := reasoningAutoChatBody("Complex task with independent decision billing.")
	body["reasoning_effort"] = "low"
	reasoningAutoRequest(t, env, "/v1/chat/completions", body, map[string]string{"Session-Id": "billing"})
	assertReasoningAutoEfforts(t, business.snapshot(), "xhigh")
	proxyLog := waitForProxyLog(t, env, "gpt-5.6-sol")
	var decisionLog *model.LogEntry
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		logs, err := env.store.ListLogs(ctx, time.Now().Add(-time.Minute), 10, 0, &model.LogFilter{ClientProtocol: util.ProtocolSystemOne})
		if err != nil {
			t.Fatal(err)
		}
		if len(logs) == 1 {
			decisionLog = logs[0]
			break
		}
	}
	if decisionLog == nil || proxyLog.ReasoningDecision == nil || decisionLog.ReasoningDecision == nil {
		t.Fatalf("missing decision logs/metadata: proxy=%+v decision=%+v", proxyLog, decisionLog)
	}
	if proxyLog.ThinkingEffort != "xhigh" || proxyLog.ReasoningDecision.AppliedEffort != "xhigh" || proxyLog.ReasoningDecision.SuggestedEffort != "xhigh" ||
		proxyLog.ReasoningDecision.ClientEffort != "low" {
		t.Fatalf("business log did not retain suggested/applied effort: %+v", proxyLog)
	}
	if decisionLog.AuthTokenID != 0 || decisionLog.ChannelID != 1 || decisionLog.InputTokens != 1000 || decisionLog.OutputTokens != 100 || decisionLog.Cost <= 0 || decisionLog.ReasoningDecision.CostUnknown {
		t.Fatalf("decision call lost independent usage/cost identity: %+v", decisionLog)
	}
	if proxyLog.AuthTokenID != client.ID || proxyLog.ChannelID != 2 || proxyLog.InputTokens != 3 || proxyLog.OutputTokens != 2 {
		t.Fatalf("decision usage contaminated business log: %+v", proxyLog)
	}
	var stored *model.AuthToken
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		stored, err = env.store.GetAuthToken(ctx, client.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.SuccessCount == 1 {
			break
		}
	}
	if stored.SuccessCount != 1 || stored.PromptTokensTotal != 3 || stored.CompletionTokensTotal != 2 || math.Abs(stored.TotalCostUSD-proxyLog.Cost) > 1e-10 || stored.CostUsedMicroUSD != util.USDToMicroUSD(proxyLog.Cost) {
		t.Fatalf("decision call charged client quota: token=%+v business cost=%g decision cost=%g", stored, proxyLog.Cost, decisionLog.Cost)
	}
}
