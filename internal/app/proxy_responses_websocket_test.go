package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/codexauth"
	"ccLoad/internal/config"
	"ccLoad/internal/model"
	"ccLoad/internal/util"
	"ccLoad/internal/xaiauth"

	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

func dialResponsesWebsocket(t testing.TB, handler http.Handler) *websocket.Conn {
	return dialResponsesWebsocketWithToken(t, handler, "test-api-key")
}

func dialResponsesWebsocketWithToken(t testing.TB, handler http.Handler, token string) *websocket.Conn {
	return dialResponsesWebsocketAtPath(t, handler, token, "/v1/responses")
}

func dialResponsesWebsocketWithSessionID(t testing.TB, handler http.Handler, sessionID string) *websocket.Conn {
	return dialResponsesWebsocketWithTokenAndSessionID(t, handler, "test-api-key", sessionID)
}

func dialResponsesWebsocketWithTokenAndSessionID(
	t testing.TB,
	handler http.Handler,
	token string,
	sessionID string,
) *websocket.Conn {
	return dialResponsesWebsocketWithTokenAndHeaders(
		t,
		handler,
		token,
		http.Header{"Session-Id": []string{sessionID}},
	)
}

func dialResponsesWebsocketWithTokenAndHeaders(
	t testing.TB,
	handler http.Handler,
	token string,
	extraHeaders http.Header,
) *websocket.Conn {
	t.Helper()
	appServer := httptest.NewServer(handler)
	t.Cleanup(appServer.Close)
	return dialResponsesWebsocketAtURL(t, appServer.URL, token, "/v1/responses", extraHeaders)
}

// dialResponsesWebsocketAtPath dials a Responses WebSocket at an arbitrary
// upgrade path, so tests can cover route aliases (e.g. the Codex CLI direct
// route /backend-api/codex/responses) alongside the canonical /v1/responses.
func dialResponsesWebsocketAtPath(t testing.TB, handler http.Handler, token, path string) *websocket.Conn {
	t.Helper()
	appServer := httptest.NewServer(handler)
	t.Cleanup(appServer.Close)
	return dialResponsesWebsocketAtURL(t, appServer.URL, token, path, nil)
}

func dialResponsesWebsocketAtURL(
	t testing.TB,
	serverURL string,
	token string,
	path string,
	extraHeaders http.Header,
) *websocket.Conn {
	t.Helper()
	headers := http.Header{"Authorization": []string{"Bearer " + token}}
	for name, values := range extraHeaders {
		for _, value := range values {
			headers.Add(name, value)
		}
	}
	wsURL := "ws" + strings.TrimPrefix(serverURL, "http") + path
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, headers)
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		if resp != nil {
			t.Fatalf("websocket upgrade failed: %v (status=%d)", err, resp.StatusCode)
		}
		t.Fatalf("websocket upgrade failed: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func readWebsocketUntilType(t testing.TB, conn *websocket.Conn, wanted string) map[string]any {
	t.Helper()
	for {
		var event map[string]any
		if err := conn.ReadJSON(&event); err != nil {
			t.Fatalf("read websocket response: %v", err)
		}
		eventType, _ := event["type"].(string)
		if eventType == "error" {
			t.Fatalf("unexpected websocket error event: %#v", event)
		}
		if eventType == wanted {
			return event
		}
	}
}

/**
 * @brief 验证同一 WebSocket 连接能区分不存在的模型和暂时冷却的模型。
 * @param t Go 测试上下文。
 */
func TestResponsesWebsocketUnavailableModel(t *testing.T) {
	t.Parallel()
	env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "cooled", models: "known", apiKey: "sk-test"}},
		map[int]string{0: "https://unused.invalid"}, map[string]string{"cooldown_fallback_enabled": "false"})
	if err := env.store.SetModelCooldown(context.Background(), 1, "known", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	conn := dialResponsesWebsocket(t, env.engine)
	for _, tc := range []struct {
		model  string
		status int64
		code   string
	}{
		{"missing", http.StatusNotFound, "model_not_found"},
		{"known", http.StatusServiceUnavailable, "upstream_unavailable"},
	} {
		if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": tc.model, "input": []any{map[string]string{"role": "user", "content": "hi"}}}); err != nil {
			t.Fatal(err)
		}
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		event := gjson.ParseBytes(raw)
		if event.Get("type").String() != "error" || event.Get("status").Int() != tc.status || event.Get("error.code").String() != tc.code {
			t.Fatalf("%s: unexpected event %s", tc.model, raw)
		}
	}
}

/**
 * @brief 验证黑名单拦截带思考后缀的下游 WebSocket 模型请求。
 * @param t Go 测试上下文。
 */
func TestResponsesWebsocketDeniesListedModel(t *testing.T) {
	t.Parallel()
	var upstreamCalls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	env := setupProxyTestEnv(t, []testChannel{{name: "restricted", upstreamProtocol: "codex", models: "gpt-5.5"}}, map[int]string{0: upstream.URL})
	env.server.modelFuzzyMatch = true
	plainToken := "model-restricted-websocket-token"
	if err := env.store.CreateAuthToken(context.Background(), &model.AuthToken{
		Token:                model.HashToken(plainToken),
		IsActive:             true,
		AllowedModels:        []string{"GPT-5.5(high)"},
		ModelRestrictionMode: model.ModelRestrictionModeDeny,
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.server.authService.ReloadAuthTokens(); err != nil {
		t.Fatal(err)
	}
	conn := dialResponsesWebsocketWithToken(t, env.engine, plainToken)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, requested := range []string{"gpt-5.5(high)", "gpt-5"} {
		if err := conn.WriteJSON(map[string]any{
			"type": "response.create", "model": requested,
			"input": []any{map[string]string{"role": "user", "content": "hi"}},
		}); err != nil {
			t.Fatal(err)
		}
		var event struct {
			Type  string `json:"type"`
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := conn.ReadJSON(&event); err != nil {
			t.Fatal(err)
		}
		if event.Type != "error" || !strings.HasSuffix(event.Error.Message, "is not allowed for this token") {
			t.Fatalf("%s: unexpected WebSocket event: %+v", requested, event)
		}
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("deny-listed model reached upstream %d times", upstreamCalls.Load())
	}
}

/**
 * @brief 验证 WebSocket 首轮和续轮中重复的 model 按最后一个鉴权，且只向上游发送一个。
 * @param t Go 测试上下文。
 */
func TestResponsesWebsocketConvergesDuplicateModel(t *testing.T) {
	t.Parallel()
	bodies := make(chan []byte, 4)
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"msg_1\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
	}))
	env := setupProxyTestEnv(t, []testChannel{{name: "restricted", upstreamProtocol: "codex", models: "good,bad"}}, map[int]string{0: upstream.URL})
	plainToken := "duplicate-model-websocket-token"
	restrictTokenToModel(t, env, plainToken, "good")
	conn := dialResponsesWebsocketWithToken(t, env.engine, plainToken)
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		models  string
		allowed bool
	}{
		{`"model":"good","model":"bad"`, false},
		{`"model":"bad","MODEL":"good"`, true},
		{`"model":"good","model":"bad"`, false},
		{`"model":"good","model":"bad","MODEL":"good"`, true},
	} {
		frame := `{"type":"response.create",` + tc.models + `,"input":[{"type":"message","role":"user","content":"hi"}]}`
		if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
			t.Fatal(err)
		}
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		event := gjson.ParseBytes(raw)
		if !tc.allowed {
			if event.Get("type").String() != "error" || !strings.HasSuffix(event.Get("error.message").String(), "is not allowed for this token") || len(bodies) != 0 {
				t.Fatalf("%s: event=%s upstream calls=%d", tc.models, raw, len(bodies))
			}
			continue
		}
		if event.Get("type").String() != "response.completed" {
			t.Fatalf("%s: unexpected event %s", tc.models, raw)
		}
		if got := topLevelModelValues(<-bodies); !slices.Equal(got, []string{"good"}) {
			t.Fatalf("%s: upstream models=%v, want [good]", tc.models, got)
		}
	}
}

func readResponsesWebsocketRetryAndClose(t testing.TB, conn *websocket.Conn) {
	t.Helper()
	seenRetry := false
	for {
		messageType, payload, err := conn.ReadMessage()
		if err != nil {
			var closeErr *websocket.CloseError
			if !errors.As(err, &closeErr) || closeErr.Code != websocket.CloseInternalServerErr {
				t.Fatalf("operator-abort close=%v, want websocket 1011", err)
			}
			if !seenRetry {
				t.Fatal("operator abort closed websocket without retry error")
			}
			return
		}
		if messageType != websocket.TextMessage {
			continue
		}
		var event struct {
			Type   string `json:"type"`
			Status int    `json:"status"`
			Error  struct {
				Type string `json:"type"`
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(payload, &event); err != nil {
			t.Fatalf("operator-abort websocket payload is not JSON: %v", err)
		}
		if event.Type != "error" {
			continue
		}
		if event.Status != http.StatusBadGateway || event.Error.Type != "server_error" ||
			event.Error.Code != responsesWebsocketInterruptedCode {
			t.Fatalf("operator-abort retry event=%s", payload)
		}
		seenRetry = true
	}
}

func waitForResponsesWebsocketAttachments(
	t testing.TB,
	store *responsesExecutionSessionStore,
	want int,
) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for store.stats().ActiveAttachments != want {
		if time.Now().After(deadline) {
			t.Fatalf("active websocket attachments did not become %d", want)
		}
		runtime.Gosched()
	}
}

func TestResponsesExecutionSessionPreferredChannelLifecycle(t *testing.T) {
	t.Parallel()
	store := newResponsesExecutionSessionStore(NewConfigService(nil), 1024, 0)
	defer store.close()

	parentID := responsesExecutionSessionID(http.Header{
		"Session-Id": {"shared"},
		"Thread-Id":  {"parent"},
	})
	childID := responsesExecutionSessionID(http.Header{
		"Session-Id": {"shared"},
		"Thread-Id":  {"child"},
	})
	if parentID == "" || childID == "" || parentID == childID || responsesExecutionSessionID(http.Header{}) != "" {
		t.Fatalf("unexpected execution identities parent=%q child=%q", parentID, childID)
	}

	parent, releaseParent, err := store.acquire("subject", parentID)
	if err != nil {
		t.Fatalf("acquire parent session: %v", err)
	}
	parent.rememberPreferredChannel(11)
	parent.rememberPreferredChannel(22)
	if channelID, ok := parent.preferredChannelSnapshot(); !ok || channelID != 11 {
		t.Fatalf("preferred channel=%d ok=%v, want first successful channel 11", channelID, ok)
	}

	child, releaseChild, err := store.acquire("subject", childID)
	if err != nil {
		t.Fatalf("acquire child session: %v", err)
	}
	if channelID, ok := child.preferredChannelSnapshot(); ok || channelID != 0 {
		t.Fatalf("child inherited parent preferred channel=%d ok=%v", channelID, ok)
	}
	releaseChild()
	releaseParent()

	store.cleanup(time.Now().Add(defaultResponsesExecutionSessionTTL*time.Minute + time.Second))
	reopened, releaseReopened, err := store.acquire("subject", parentID)
	if err != nil {
		t.Fatalf("reacquire expired parent session: %v", err)
	}
	defer releaseReopened()
	if channelID, ok := reopened.preferredChannelSnapshot(); ok || channelID != 0 {
		t.Fatalf("expired session retained preferred channel=%d ok=%v", channelID, ok)
	}
}

type responsesWebsocketTestError struct {
	Type         string `json:"type"`
	Code         string `json:"code"`
	Param        string `json:"param"`
	Message      string `json:"message"`
	Setting      string `json:"setting"`
	SettingValue int64  `json:"setting_value"`
	Current      int64  `json:"current"`
	Unit         string `json:"unit"`
}

func readResponsesWebsocketRateLimit(t testing.TB, conn *websocket.Conn) responsesWebsocketTestError {
	t.Helper()
	var event struct {
		Type   string                      `json:"type"`
		Status int                         `json:"status"`
		Error  responsesWebsocketTestError `json:"error"`
	}
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatalf("read websocket rate limit: %v", err)
	}
	if event.Type != "error" || event.Status != http.StatusTooManyRequests ||
		event.Error.Type != "rate_limit_error" || event.Error.Code != "rate_limit" {
		t.Fatalf("unexpected websocket rate limit: %+v", event)
	}
	return event.Error
}

func readResponsesWebsocketUpgradeError(t testing.TB, response *http.Response) responsesWebsocketTestError {
	t.Helper()
	var payload struct {
		Error responsesWebsocketTestError `json:"error"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatalf("decode websocket upgrade error: %v", err)
	}
	return payload.Error
}

func TestResponsesWebsocketSessionCapacityPreservesStableReconnect(t *testing.T) {
	t.Parallel()
	var upstreamCalls atomic.Int32
	requests := make(chan []byte, 2)
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turn := upstreamCalls.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read capacity upstream request: %v", err)
			return
		}
		requests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(
			w,
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-capacity-%d\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"answer-%d\"}]}],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n",
			turn,
			turn,
		)
	}))
	env := setupProxyTestEnvWithSettings(t, []testChannel{{
		name: "stable-capacity", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL}, map[string]string{
		"responses_ws_max_sessions": "1",
	})

	first := dialResponsesWebsocketWithSessionID(t, env.engine, "stable-a")
	if err := first.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "one"}},
	}); err != nil {
		t.Fatalf("write first capacity turn: %v", err)
	}
	readWebsocketUntilType(t, first, "response.completed")
	_ = first.Close()
	waitForResponsesWebsocketAttachments(t, env.server.responsesExecutionSessions, 0)

	unrelated := dialResponsesWebsocketWithSessionID(t, env.engine, "stable-b")
	if err := unrelated.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "unrelated"}},
	}); err != nil {
		t.Fatalf("write capacity-rejected turn: %v", err)
	}
	capacityErr := readResponsesWebsocketRateLimit(t, unrelated)
	if capacityErr.Setting != responsesWebsocketMaxSessionsSetting ||
		capacityErr.SettingValue != 1 || capacityErr.Current != 1 || capacityErr.Unit != "sessions" ||
		capacityErr.Message != "Responses WebSocket execution session limit reached (current: 1, limit: 1). Reuse an existing Session-Id, wait for an idle session to expire, or increase responses_ws_max_sessions." {
		t.Fatalf("capacity error missing actionable setting details: %+v", capacityErr)
	}
	_ = unrelated.Close()
	if got := upstreamCalls.Load(); got != 1 {
		t.Fatalf("capacity-rejected work reached upstream; calls=%d", got)
	}

	continued := dialResponsesWebsocketWithSessionID(t, env.engine, "stable-a")
	if err := continued.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"previous_response_id": "resp-capacity-1",
		"input":                []any{map[string]any{"role": "user", "content": "two"}},
	}); err != nil {
		t.Fatalf("write stable continuation after capacity pressure: %v", err)
	}
	readWebsocketUntilType(t, continued, "response.completed")
	if got := upstreamCalls.Load(); got != 2 {
		t.Fatalf("stable continuation upstream calls=%d, want 2", got)
	}
	<-requests
	secondRequest := <-requests
	if input := gjson.GetBytes(secondRequest, "input"); !input.IsArray() || len(input.Array()) != 3 {
		t.Fatalf("stable continuation did not replay complete transcript: %s", secondRequest)
	}
}

func TestResponsesWebsocketTranscriptBudgetRejectsNewWorkWithoutEvictingStableSession(t *testing.T) {
	t.Parallel()
	var upstreamCalls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-budget","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
	}))
	env := setupProxyTestEnvWithSettings(t, []testChannel{{
		name: "stable-budget", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL}, map[string]string{
		"responses_ws_max_transcript_bytes": "1",
	})

	first := dialResponsesWebsocketWithSessionID(t, env.engine, "budget-a")
	if err := first.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "one"}},
	}); err != nil {
		t.Fatalf("write first budget turn: %v", err)
	}
	readWebsocketUntilType(t, first, "response.completed")
	if err := first.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"previous_response_id": "resp-budget",
		"input":                []any{map[string]any{"role": "user", "content": "two"}},
	}); err != nil {
		t.Fatalf("write in-place budget-rejected continuation: %v", err)
	}
	firstBudgetErr := readResponsesWebsocketRateLimit(t, first)
	if firstBudgetErr.Setting != responsesWebsocketMaxTranscriptBytesSetting ||
		firstBudgetErr.SettingValue != 1 || firstBudgetErr.Current <= firstBudgetErr.SettingValue ||
		firstBudgetErr.Unit != "bytes" || firstBudgetErr.Message != fmt.Sprintf(
		"Responses WebSocket transcript budget exceeded (current: %d bytes, limit: 1 byte). Disconnect unused sessions and wait for them to expire, or increase responses_ws_max_transcript_bytes.",
		firstBudgetErr.Current,
	) {
		t.Fatalf("transcript budget error missing actionable setting details: %+v", firstBudgetErr)
	}
	_ = first.Close()
	waitForResponsesWebsocketAttachments(t, env.server.responsesExecutionSessions, 0)

	continued := dialResponsesWebsocketWithSessionID(t, env.engine, "budget-a")
	if err := continued.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"previous_response_id": "resp-budget",
		"input":                []any{map[string]any{"role": "user", "content": "two"}},
	}); err != nil {
		t.Fatalf("write budget-rejected continuation: %v", err)
	}
	continuedBudgetErr := readResponsesWebsocketRateLimit(t, continued)
	if continuedBudgetErr != firstBudgetErr {
		t.Fatalf("reconnected budget error changed details: got %+v, want %+v", continuedBudgetErr, firstBudgetErr)
	}

	unrelated := dialResponsesWebsocketWithSessionID(t, env.engine, "budget-b")
	if err := unrelated.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "unrelated"}},
	}); err != nil {
		t.Fatalf("write budget-rejected new session: %v", err)
	}
	unrelatedBudgetErr := readResponsesWebsocketRateLimit(t, unrelated)
	if unrelatedBudgetErr != firstBudgetErr {
		t.Fatalf("new-session budget error changed details: got %+v, want %+v", unrelatedBudgetErr, firstBudgetErr)
	}
	if got := upstreamCalls.Load(); got != 1 {
		t.Fatalf("budget-rejected work reached upstream; calls=%d", got)
	}
	stats := env.server.responsesExecutionSessions.stats()
	if stats.Sessions != 1 || stats.TranscriptBytes <= stats.MaxTranscriptBytes || stats.BudgetRejected != 3 {
		t.Fatalf("budget pressure silently changed stable state: %+v", stats)
	}
}

func newBridgeWriterTestConn(t *testing.T) *websocket.Conn {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		for {
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial bridge writer test websocket: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// TestResponsesWebsocketBridgeWriterRejectsInvalidJSON ensures truncated or
// otherwise invalid upstream SSE payloads are not forwarded as websocket
// TextMessage frames and do not mark the bridge as successfully completed.
func TestResponsesWebsocketBridgeWriterRejectsInvalidJSON(t *testing.T) {
	t.Parallel()

	truncated := []byte(`{"type":"response.completed"`)
	if json.Valid(truncated) {
		t.Fatal("test fixture must be invalid JSON for encoding/json")
	}
	if gjson.ValidBytes(truncated) {
		t.Fatal("test fixture must be invalid JSON for gjson.ValidBytes")
	}
	if got := strings.TrimSpace(gjson.GetBytes(truncated, "type").String()); got != "response.completed" {
		t.Fatalf("gjson still reads type from truncated payload: %q", got)
	}

	var received [][]byte
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		for {
			_, message, errRead := conn.ReadMessage()
			if errRead != nil {
				return
			}
			received = append(received, bytes.Clone(message))
		}
	}))
	t.Cleanup(server.Close)

	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial bridge writer test websocket: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	writer := newResponsesWebsocketBridgeWriter(conn, config.DefaultMaxBodyBytes)
	_, writeErr := writer.Write([]byte("data: " + string(truncated) + "\n\n"))
	if writeErr == nil {
		t.Fatal("truncated response.completed SSE must fail Write")
	}
	if !strings.Contains(writeErr.Error(), "invalid JSON in upstream SSE event") {
		t.Fatalf("unexpected Write error: %v", writeErr)
	}
	if writer.completed {
		t.Fatal("invalid upstream SSE must not mark bridge as completed")
	}
	if len(received) != 0 {
		t.Fatalf("invalid upstream SSE must not send TextMessage, got %d frame(s)", len(received))
	}
}

// TestResponsesWebsocketBridgeWriterCapsCollectedOutputBytes locks down the
// cumulative output item ceiling: the per-event pending limit clears after
// every parsed event, so a stream of many small response.output_item.done
// events must still fail once the collected transcript snapshot exceeds the
// request-side transcript limit, instead of accumulating without bound.
func TestResponsesWebsocketBridgeWriterCapsCollectedOutputBytes(t *testing.T) {
	t.Parallel()
	const limit = 32 << 10
	writer := newResponsesWebsocketBridgeWriter(newBridgeWriterTestConn(t), limit)

	text := strings.Repeat("x", limit/64)
	var failed error
	for i := range 64 {
		event := fmt.Sprintf(
			`{"type":"response.output_item.done","output_index":%d,"item":{"id":"item_%d","type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}}`,
			i, i, text,
		)
		if _, err := writer.Write([]byte("data: " + event + "\n\n")); err != nil {
			failed = err
			break
		}
	}
	if failed == nil {
		t.Fatal("unbounded output item accumulation must fail once past the transcript limit")
	}
	if !strings.Contains(failed.Error(), "transcript limit") {
		t.Fatalf("unexpected error: %v", failed)
	}
}

func TestNativeCodexWebsocketReaderDetachesClosedConnectionImmediately(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade reader test websocket: %v", err)
			return
		}
		_ = conn.Close()
	}))
	defer upstream.Close()

	session := newCodexUpstreamWebsocketSession(0, 0, newCodexWebsocketFailureTracker())
	defer session.Close()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, upstream.URL+"/v1/responses", nil)
	if err != nil {
		t.Fatalf("build websocket request: %v", err)
	}
	target := codexWebsocketTarget{channelID: 1, url: req.URL.String()}
	conn, resp, err := session.dial(
		context.Background(),
		websocket.DefaultDialer,
		target,
		req,
		codexWebsocketTimeouts{idle: codexWebsocketReadTimeout, ping: codexWebsocketPingInterval},
	)
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		t.Fatalf("dial reader test websocket: %v", err)
	}
	if conn == nil {
		t.Fatal("dial returned nil websocket connection")
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, connected := session.targetSnapshot(); !connected {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("closed upstream websocket remained attached to execution session")
}

func TestCodexWebsocketTargetChangesWithTransportConfiguration(t *testing.T) {
	t.Parallel()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.com/v1/responses", nil)
	if err != nil {
		t.Fatalf("build target request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer stable-key")
	base := &model.Config{ID: 1}
	withProxy := base.Clone()
	withProxy.ProxyURL = "http://proxy.example:8080"
	withHeader := base.Clone()
	withHeader.CustomRequestRules = &model.CustomRequestRules{Headers: []model.CustomHeaderRule{{
		Action: model.RuleActionOverride, Name: "OpenAI-Beta", Value: "changed",
	}}}

	baseTarget := codexWebsocketTargetForRequest(base, req, false, "https://example.com")
	if baseTarget == codexWebsocketTargetForRequest(withProxy, req, false, "https://example.com") {
		t.Fatal("proxy configuration change did not invalidate websocket target")
	}
	if baseTarget == codexWebsocketTargetForRequest(withHeader, req, false, "https://example.com") {
		t.Fatal("custom header configuration change did not invalidate websocket target")
	}
	if baseTarget == codexWebsocketTargetForRequest(base, req, true, "https://example.com") {
		t.Fatal("TLS verification configuration change did not invalidate websocket target")
	}
}

func TestResponsesWebsocketUpgradeAndRejectUnsupportedEvent(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("unsupported downstream event must not reach upstream")
		w.WriteHeader(http.StatusInternalServerError)
	}))

	env := setupProxyTestEnv(t, []testChannel{{
		name:     "codex-http",
		models:   "gpt-test",
		apiKey:   "sk-upstream",
		priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)

	if err := conn.WriteJSON(map[string]any{"type": "unsupported"}); err != nil {
		t.Fatalf("write websocket request: %v", err)
	}

	var event struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
		Error  struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatalf("read websocket error event: %v", err)
	}
	if event.Type != "error" || event.Status != http.StatusBadRequest ||
		event.Error.Type != "invalid_request_error" || event.Error.Code != "unsupported_event" {
		t.Fatalf("unexpected websocket error event: %+v", event)
	}
}

/**
 * @brief 验证 Codex 路径别名可建立 Responses WebSocket 并完成一轮请求
 * @param t 测试上下文
 */
func TestResponsesWebsocketAcceptsCodexPathAliases(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/backend-api/codex/responses", "/v1/codex/responses"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-alias\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}))
			env := setupProxyTestEnv(t, []testChannel{{
				name: "codex-path-alias", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
			}}, map[int]string{0: upstream.URL})
			conn := dialResponsesWebsocketAtPath(t, env.engine, "test-api-key", path)

			if err := conn.WriteJSON(map[string]any{
				"type": "response.create", "model": "gpt-test",
				"input": []any{map[string]any{"role": "user", "content": "hello"}},
			}); err != nil {
				t.Fatalf("write turn: %v", err)
			}
			readWebsocketUntilType(t, conn, "response.completed")
		})
	}
}

// TestCodexResponsePathsHTTPSSEFallback verifies the codex response path
// aliases also serve plain HTTP SSE turns (the omp fallback when the
// websocket upgrade fails), for both /v1/codex/responses and
// /backend-api/codex/responses. The upstream must see the canonical
// /v1/responses path, not the alias.
func TestCodexResponsePathsHTTPSSEFallback(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("upstream method = %q, want POST", r.Method)
		}
		if r.URL.Path != "/v1/responses" {
			t.Errorf("upstream path = %q, want /v1/responses", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-sse-codex\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))

	for _, path := range []string{"/v1/codex/responses", "/backend-api/codex/responses"} {
		t.Run(path, func(t *testing.T) {
			env := setupProxyTestEnv(t, []testChannel{{
				name: "codex-sse-fallback", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
			}}, map[int]string{0: upstream.URL})
			response := doProxyRequest(t, env.engine, path, map[string]any{
				"model": "gpt-test", "stream": true, "input": "hello",
			}, nil)
			if response.Code != http.StatusOK {
				t.Fatalf("SSE fallback status=%d body=%s", response.Code, response.Body.String())
			}
			body := response.Body.String()
			if !strings.Contains(body, `"type":"response.completed"`) ||
				!strings.Contains(body, `"id":"resp-sse-codex"`) {
				t.Fatalf("SSE fallback body=%s", body)
			}
		})
	}
}

func TestResponsesGetWithoutWebsocketUpgradeDoesNotReachUpstream(t *testing.T) {
	t.Parallel()
	for _, path := range responsesWebsocketUpgradePaths {
		t.Run(path, func(t *testing.T) {
			var upstreamCalls atomic.Int32
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				upstreamCalls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			env := setupProxyTestEnv(t, []testChannel{{
				name: "codex-plain-get", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
			}}, map[int]string{0: upstream.URL})

			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer test-api-key")
			response := httptest.NewRecorder()
			env.engine.ServeHTTP(response, req)

			if response.Code != http.StatusUpgradeRequired {
				t.Fatalf("plain GET status=%d body=%s, want %d", response.Code, response.Body.String(), http.StatusUpgradeRequired)
			}
			if upstreamCalls.Load() != 0 {
				t.Fatalf("plain GET reached upstream %d time(s)", upstreamCalls.Load())
			}
		})
	}
}

func TestResponsesWebsocketRequiresAPIAuthentication(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "codex-http", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	appServer := httptest.NewServer(env.engine)
	defer appServer.Close()

	wsURL := "ws" + strings.TrimPrefix(appServer.URL, "http") + "/v1/responses"
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if conn != nil {
		_ = conn.Close()
	}
	if err == nil {
		t.Fatal("unauthenticated websocket upgrade succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated websocket status=%v, want 401", resp)
	}
}

func TestResponsesWebsocketRejectsUnknownPreviousResponseOnNewSession(t *testing.T) {
	t.Parallel()
	var upstreamCalls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "unknown-previous", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set unknown previous response deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "previous_response_id": "resp-missing",
		"input": []any{map[string]any{"role": "user", "content": "continue"}},
	}); err != nil {
		t.Fatalf("write unknown previous response request: %v", err)
	}

	var event struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
		Error  struct {
			Code  string `json:"code"`
			Param string `json:"param"`
		} `json:"error"`
	}
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatalf("read unknown previous response error: %v", err)
	}
	if event.Type != "error" || event.Status != http.StatusBadRequest ||
		event.Error.Code != "previous_response_not_found" ||
		event.Error.Param != "previous_response_id" {
		t.Fatalf("unexpected unknown previous response error: %+v", event)
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("unknown previous response reached upstream %d times", upstreamCalls.Load())
	}
}

func TestResponsesWebsocketRejectsStalePreviousResponse(t *testing.T) {
	t.Parallel()
	var upstreamCalls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-current","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
	}))
	defer upstream.Close()
	env := setupProxyTestEnv(t, []testChannel{{
		name: "stale-previous", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set stale previous response deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "first"}},
	}); err != nil {
		t.Fatalf("write first stale previous response request: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "previous_response_id": "resp-stale",
		"input": []any{map[string]any{"role": "user", "content": "second"}},
	}); err != nil {
		t.Fatalf("write stale previous response request: %v", err)
	}

	var event struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
		Error  struct {
			Code  string `json:"code"`
			Param string `json:"param"`
		} `json:"error"`
	}
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatalf("read stale previous response error: %v", err)
	}
	if event.Type != "error" || event.Status != http.StatusBadRequest ||
		event.Error.Code != "previous_response_not_found" ||
		event.Error.Param != "previous_response_id" {
		t.Fatalf("unexpected stale previous response error: %+v", event)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("stale previous response reached upstream; calls=%d", upstreamCalls.Load())
	}
}

func TestResponsesWebsocketRejectsBinaryAndOversizedFrames(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("invalid websocket frame must not reach upstream")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "codex-http", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	setMaxBodyBytesForTest(t, env.server, 256)

	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set websocket read deadline: %v", err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte(`{"type":"response.create"}`)); err != nil {
		t.Fatalf("write binary websocket frame: %v", err)
	}
	var event struct {
		Type  string `json:"type"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatalf("read unsupported frame error: %v", err)
	}
	if event.Type != "error" || event.Error.Code != "unsupported_frame" {
		t.Fatalf("unexpected binary frame response: %+v", event)
	}

	oversized := dialResponsesWebsocket(t, env.engine)
	if err := oversized.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set oversized frame read deadline: %v", err)
	}
	if err := oversized.WriteMessage(websocket.TextMessage, bytes.Repeat([]byte("x"), 257)); err != nil {
		t.Fatalf("write oversized websocket frame: %v", err)
	}
	_, _, err := oversized.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != websocket.CloseMessageTooBig {
		t.Fatalf("oversized frame error=%v, want close code %d", err, websocket.CloseMessageTooBig)
	}
}

func TestResponsesWebsocketIdleConnectionsDoNotConsumeTokenConcurrency(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name:             "codex-http",
		upstreamProtocol: "codex",
		models:           "gpt-test",
		apiKey:           "sk-upstream",
		priority:         100,
	}}, map[int]string{0: upstream.URL})

	tokenHash := model.HashToken("test-api-key")
	env.server.authService.authTokensMux.Lock()
	env.server.authService.authTokenMaxConns[tokenHash] = 1
	env.server.authService.authTokensMux.Unlock()

	first := dialResponsesWebsocket(t, env.engine)
	second := dialResponsesWebsocket(t, env.engine)
	if first == nil || second == nil {
		t.Fatal("expected both idle websocket connections to upgrade")
	}
}

func TestResponsesWebsocketPanicReleasesTurnAndConcurrency(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"recovered"}`+"\n\n")
		_, _ = io.WriteString(w, "data: "+`{"type":"response.completed","response":{"id":"resp-recovered","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"recovered"}]}],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`+"\n\n")
	}))
	env := setupProxyTestEnvWithSettings(t, []testChannel{{
		name: "panic-release", upstreamProtocol: "codex", models: "gpt-test",
	}}, map[int]string{0: upstream.URL}, map[string]string{"max_concurrency": "1"})
	tokenHash := model.HashToken("test-api-key")
	env.server.authService.authTokensMux.Lock()
	env.server.authService.authTokenMaxConns[tokenHash] = 1
	env.server.authService.authTokensMux.Unlock()
	transport := env.server.client.Transport
	var calls atomic.Int64
	env.server.client = &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			panic("test websocket turn panic")
		}
		return transport.RoundTrip(request)
	})}
	panicked := make(chan any, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if value := recover(); value != nil {
				panicked <- value
			}
		}()
		env.engine.ServeHTTP(w, r)
	})
	request := map[string]any{"type": "response.create", "model": "gpt-test", "input": "hello"}
	first := dialResponsesWebsocketWithSessionID(t, handler, "panic-release")
	if err := first.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := first.WriteJSON(request); err != nil {
		t.Fatal(err)
	}
	if _, _, err := first.ReadMessage(); err == nil {
		t.Fatal("panicked turn must close its websocket")
	}
	select {
	case value := <-panicked:
		if value != "test websocket turn panic" {
			t.Fatalf("unexpected panic: %v", value)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not reach the failing transport")
	}
	second := dialResponsesWebsocketWithSessionID(t, handler, "panic-release")
	if err := second.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := second.WriteJSON(request); err != nil {
		t.Fatal(err)
	}
	completed := readWebsocketUntilType(t, second, "response.completed")
	response, _ := completed["response"].(map[string]any)
	if response["id"] != "resp-recovered" || calls.Load() != 2 {
		t.Fatalf("same-session retry did not recover: response=%#v calls=%d", response, calls.Load())
	}
}

func TestResponsesWebsocketOversizedMessageCloseReportsLimit(t *testing.T) {
	t.Parallel()
	env := setupProxyTestEnv(t, []testChannel{{
		name: "message-limit", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: "http://127.0.0.1:1"})
	const limit = 300
	env.server.bodyLimits = newRequestBodyLimits(limit, limit)
	conn := dialResponsesWebsocketWithTokenAndHeaders(t, env.engine, "test-api-key", nil)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))

	if err := conn.WriteMessage(websocket.TextMessage, bytes.Repeat([]byte("x"), limit)); err != nil {
		t.Fatal(err)
	}
	if _, payload, err := conn.ReadMessage(); err != nil || gjson.GetBytes(payload, "type").String() != "error" {
		t.Fatalf("message at the limit: payload=%s err=%v, want an error event on an open connection", payload, err)
	}

	// 分帧发送，确认上限约束整条消息而不是单帧。
	writer, err := conn.NextWriter(websocket.TextMessage)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := writer.Write(bytes.Repeat([]byte("x"), 8<<10)); err != nil {
			t.Fatal(err)
		}
	}
	_ = writer.Close()
	_, _, err = conn.ReadMessage()
	closeErr, ok := errors.AsType[*websocket.CloseError](err)
	if !ok || closeErr.Code != websocket.CloseMessageTooBig || !strings.Contains(closeErr.Text, "max_body_bytes=300 bytes") {
		t.Fatalf("close error = %v, want 1009 naming max_body_bytes=300 bytes", err)
	}
}

func TestResponsesWebsocketConnectionLimitRejectsIdleUpgrades(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "connection-limit", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	appServer := httptest.NewServer(env.engine)
	defer appServer.Close()

	const expectedPerTokenLimit = defaultResponsesWebsocketConnectionPerSubjectLimit
	for range expectedPerTokenLimit {
		dialResponsesWebsocketAtURL(t, appServer.URL, "test-api-key", "/v1/responses", nil)
	}

	headers := http.Header{"Authorization": []string{"Bearer test-api-key"}}
	conn, resp, err := websocket.DefaultDialer.Dial(
		"ws"+strings.TrimPrefix(appServer.URL, "http")+"/v1/responses",
		headers,
	)
	if conn != nil {
		_ = conn.Close()
	}
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err == nil {
		t.Fatalf("idle websocket %d unexpectedly upgraded", expectedPerTokenLimit+1)
	}
	if resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("idle websocket %d status=%d, want %d", expectedPerTokenLimit+1, status, http.StatusTooManyRequests)
	}
	limitErr := readResponsesWebsocketUpgradeError(t, resp)
	if limitErr.Type != "rate_limit_error" ||
		limitErr.Code != "responses_websocket_connection_limit_exceeded" ||
		limitErr.Setting != responsesWebsocketMaxConnectionsPerTokenSetting ||
		limitErr.SettingValue != expectedPerTokenLimit || limitErr.Current != expectedPerTokenLimit ||
		limitErr.Unit != "connections" ||
		limitErr.Message != fmt.Sprintf(
			"Responses WebSocket downstream connection limit for this API token reached (current: %d, limit: %d). Close an existing connection for this token or increase responses_ws_max_connections_per_token, then try again.",
			expectedPerTokenLimit,
			expectedPerTokenLimit,
		) {
		t.Fatalf("per-token connection error missing actionable setting details: %+v", limitErr)
	}
}

func TestResponsesWebsocketGlobalConnectionLimitRejectsIdleUpgrades(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "global-connection-limit", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	env.server.responsesWebsocketConnections = newResponsesWebsocketConnectionLimiter(1, 1)
	injectAPIToken(env.server.authService, "second-api-key", 0, 2)
	appServer := httptest.NewServer(env.engine)
	defer appServer.Close()

	dialResponsesWebsocketAtURL(t, appServer.URL, "test-api-key", "/v1/responses", nil)
	headers := http.Header{"Authorization": []string{"Bearer second-api-key"}}
	conn, resp, err := websocket.DefaultDialer.Dial(
		"ws"+strings.TrimPrefix(appServer.URL, "http")+"/v1/responses",
		headers,
	)
	if conn != nil {
		_ = conn.Close()
	}
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err == nil {
		t.Fatal("second global websocket unexpectedly upgraded")
	}
	if resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("second global websocket status=%d, want %d", status, http.StatusTooManyRequests)
	}
	limitErr := readResponsesWebsocketUpgradeError(t, resp)
	if limitErr.Type != "rate_limit_error" ||
		limitErr.Code != "responses_websocket_connection_limit_exceeded" ||
		limitErr.Setting != responsesWebsocketMaxConnectionsSetting ||
		limitErr.SettingValue != 1 || limitErr.Current != 1 || limitErr.Unit != "connections" ||
		limitErr.Message != "Responses WebSocket process-wide downstream connection limit reached (current: 1, limit: 1). Close an existing connection or increase responses_ws_max_connections, then try again." {
		t.Fatalf("global connection error missing actionable setting details: %+v", limitErr)
	}
}

func TestResponsesWebsocketRevokedTokenClosesBeforeNextTurn(t *testing.T) {
	t.Parallel()
	upstreamCalls := atomic.Int32{}
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "revoked-token", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)

	tokenHash := model.HashToken("test-api-key")
	env.server.authService.authTokensMux.Lock()
	delete(env.server.authService.authTokens, tokenHash)
	env.server.authService.authTokensMux.Unlock()

	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "must be rejected"}},
	}); err != nil {
		t.Fatalf("write revoked-token turn: %v", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set revoked-token deadline: %v", err)
	}
	_, _, err := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != websocket.ClosePolicyViolation {
		t.Fatalf("revoked token close error=%v, want code %d", err, websocket.ClosePolicyViolation)
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("revoked token reached upstream %d times", upstreamCalls.Load())
	}
}

/**
 * @brief 验证 WebSocket 轮次在等待全局槽期间撤销令牌时会关闭连接。
 * @param t Go 测试上下文。
 */
func TestResponsesWebsocketRevokedTokenClosesQueuedTurn(t *testing.T) {
	t.Parallel()
	env := setupProxyTestEnv(t, nil, nil)
	env.server.concurrencySem = make(chan struct{}, 1)
	env.server.concurrencySem <- struct{}{}
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "queue-check",
		"input": []any{map[string]any{"role": "user", "content": "queued turn"}},
	}); err != nil {
		t.Fatal(err)
	}

	waitForResponsesWebsocketAttachments(t, env.server.responsesExecutionSessions, 1)
	if err := env.server.authService.ReloadAuthTokens(); err != nil {
		t.Fatal(err)
	}
	<-env.server.concurrencySem

	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	_, _, err := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != websocket.ClosePolicyViolation {
		t.Fatalf("queued turn close error=%v, want code %d", err, websocket.ClosePolicyViolation)
	}
}

func TestResponsesWebsocketExpiredTokenClosesWhileIdle(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "expired-token", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	env.server.responsesWebsocketPingIntervalOverride = 20 * time.Millisecond
	conn := dialResponsesWebsocket(t, env.engine)

	tokenHash := model.HashToken("test-api-key")
	env.server.authService.authTokensMux.Lock()
	env.server.authService.authTokens[tokenHash] = time.Now().Add(-time.Second).UnixMilli()
	env.server.authService.authTokensMux.Unlock()

	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set expired-token deadline: %v", err)
	}
	_, _, err := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != websocket.ClosePolicyViolation {
		t.Fatalf("expired token close error=%v, want code %d", err, websocket.ClosePolicyViolation)
	}
}

func TestResponsesWebsocketClosesWhenServerShutsDown(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name:             "codex-http",
		upstreamProtocol: "codex",
		models:           "gpt-test",
		apiKey:           "sk-upstream",
		priority:         100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set websocket read deadline: %v", err)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := env.server.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("shutdown server: %v", err)
	}

	_, _, err := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != websocket.CloseGoingAway {
		t.Fatalf("websocket shutdown error=%v, want close code %d", err, websocket.CloseGoingAway)
	}
}

func TestResponsesWebsocketServerPingKeepsLongTurnAlive(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(600 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-long\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "long-http", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	env.server.responsesWebsocketIdleTimeoutOverride = 250 * time.Millisecond
	env.server.responsesWebsocketPingIntervalOverride = 50 * time.Millisecond

	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set long turn deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "long"}},
	}); err != nil {
		t.Fatalf("write long turn: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")
}

func TestResponsesWebsocketClientDisconnectCancelsUpstreamTurn(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	canceled := make(chan struct{})
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-time.After(2 * time.Second):
			w.WriteHeader(http.StatusGatewayTimeout)
		}
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name:             "codex-http",
		upstreamProtocol: "codex",
		models:           "gpt-test",
		apiKey:           "sk-upstream",
		priority:         100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)

	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "cancel me"}},
	}); err != nil {
		t.Fatalf("write websocket request: %v", err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("upstream turn did not start")
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("close websocket client: %v", err)
	}

	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("upstream request was not canceled after websocket client disconnected")
	}
}

func TestResponsesWebsocketNativeClientDisconnectStopsFailover(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	stopped := make(chan struct{})
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade primary websocket: %v", err)
			return
		}
		defer close(stopped)
		defer func() { _ = conn.Close() }()
		if _, _, err = conn.ReadMessage(); err != nil {
			t.Errorf("read primary websocket request: %v", err)
			return
		}
		close(started)
		_, _, _ = conn.ReadMessage()
	}))
	defer primary.Close()

	var fallbackCalls atomic.Int32
	fallback := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbackCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	env := setupProxyTestEnv(t, []testChannel{
		{name: "primary-native", upstreamProtocol: "codex", websockets: true, models: "gpt-test", priority: 100},
		{name: "fallback-http", upstreamProtocol: "codex", models: "gpt-test", priority: 90},
	}, map[int]string{0: primary.URL, 1: fallback.URL})
	downstream := dialResponsesWebsocket(t, env.engine)

	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "cancel native turn"}},
	}); err != nil {
		t.Fatalf("write websocket request: %v", err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("primary websocket turn did not start")
	}
	if err := downstream.Close(); err != nil {
		t.Fatalf("close downstream websocket: %v", err)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("primary websocket was not closed after downstream cancellation")
	}
	deadline := time.Now().Add(time.Second)
	for env.server.responsesWebsocketConnections.stats().Active != 0 {
		if time.Now().After(deadline) {
			t.Fatal("downstream websocket handler did not stop after cancellation")
		}
		time.Sleep(time.Millisecond)
	}

	entry := waitForProxyLog(t, env, "gpt-test")
	if entry.StatusCode != StatusClientClosedRequest {
		t.Fatalf(
			"canceled websocket status=%d, want %d (channel=%q message=%q fallback_calls=%d)",
			entry.StatusCode, StatusClientClosedRequest, entry.ChannelName, entry.Message, fallbackCalls.Load(),
		)
	}
	if fallbackCalls.Load() != 0 {
		t.Fatalf("fallback called %d times after downstream cancellation", fallbackCalls.Load())
	}
}

func TestResponsesWebsocketInterruptForwardsToNativeUpstream(t *testing.T) {
	t.Parallel()
	interrupts := make(chan map[string]any, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade native upstream: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		var request map[string]any
		if err := conn.ReadJSON(&request); err != nil {
			t.Errorf("read first native request: %v", err)
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp-native-1"}})
		_ = conn.WriteJSON(map[string]any{"type": "response.output_text.delta", "delta": "partial"})
		var interrupt map[string]any
		if err := conn.ReadJSON(&interrupt); err != nil {
			t.Errorf("read native interrupt: %v", err)
			return
		}
		interrupts <- interrupt
		_ = conn.WriteJSON(map[string]any{"type": "response.incomplete", "response": map[string]any{
			"id": "resp-native-1", "status": "incomplete",
			"incomplete_details": map[string]any{"reason": "interrupted"}, "output": []any{},
		}})
		if err := conn.ReadJSON(&request); err != nil {
			t.Errorf("read second native request: %v", err)
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "response.completed", "response": map[string]any{
			"id": "resp-native-2", "output": []any{},
			"usage": map[string]any{"input_tokens": 2, "output_tokens": 1, "total_tokens": 3},
		}})
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "native-codex", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", apiKey: "sk-upstream", priority: 100,
	}}, map[int]string{0: upstream.URL})
	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set downstream read deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "long task"}},
	}); err != nil {
		t.Fatalf("write first turn: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.output_text.delta")
	if err := downstream.WriteJSON(map[string]any{"type": "response.interrupt", "response_id": "unknown-response"}); err != nil {
		t.Fatal(err)
	}
	if err := downstream.WriteJSON(map[string]any{"type": "response.interrupt", "response_id": "resp-native-1"}); err != nil {
		t.Fatalf("write interrupt: %v", err)
	}
	incomplete := readWebsocketUntilType(t, downstream, "response.incomplete")
	response, _ := incomplete["response"].(map[string]any)
	details, _ := response["incomplete_details"].(map[string]any)
	if response["id"] != "resp-native-1" || details["reason"] != "interrupted" {
		t.Fatalf("interrupt acknowledgement=%#v", incomplete)
	}
	select {
	case interrupt := <-interrupts:
		if interrupt["type"] != "response.interrupt" || interrupt["response_id"] != "resp-native-1" {
			t.Fatalf("native upstream interrupt=%#v", interrupt)
		}
	default:
		t.Fatal("interrupt was not forwarded to native upstream")
	}

	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "previous_response_id": "resp-native-1",
		"input": []any{map[string]any{"role": "user", "content": "next"}},
	}); err != nil {
		t.Fatalf("write second turn: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")
}

// responsesWebsocketWriteReturnGate pauses after bytes reach the peer but before
// Write returns, matching a client interrupt racing the end of a frame write.
type responsesWebsocketWriteReturnGate struct {
	net.Conn
	armed   atomic.Bool
	wrote   chan struct{}
	release chan struct{}
}

func (c *responsesWebsocketWriteReturnGate) Write(payload []byte) (int, error) {
	n, err := c.Conn.Write(payload)
	if c.armed.CompareAndSwap(true, false) {
		close(c.wrote)
		<-c.release
	}
	return n, err
}

func TestResponsesWebsocketInterruptDuringHTTPFrameWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		localInterrupt bool
		privacy        bool
	}{
		{name: "local interrupt", localInterrupt: true},
		{name: "disconnect"},
		{name: "local interrupt with privacy", localInterrupt: true, privacy: true},
		{name: "disconnect with privacy", privacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peers := make(chan *websocket.Conn, 1)
			stopPeer := make(chan struct{})
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				peer, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = peer.Close() }()
				peers <- peer
				<-stopPeer
			}))
			t.Cleanup(func() { close(stopPeer); server.Close() })
			var gate *responsesWebsocketWriteReturnGate
			dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				raw, err := (&net.Dialer{}).DialContext(ctx, network, address)
				if err != nil {
					return nil, err
				}
				gate = &responsesWebsocketWriteReturnGate{Conn: raw, wrote: make(chan struct{}), release: make(chan struct{})}
				return gate, nil
			}}
			conn, resp, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(gate.release) }) }
			t.Cleanup(release)
			peer := <-peers
			_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			interrupt := &responsesWebsocketInterrupt{}
			interrupt.begin(cancel, nil)
			defer interrupt.end()
			bridge := newResponsesWebsocketBridgeWriter(conn, config.DefaultMaxBodyBytes)
			bridge.interrupt = interrupt
			var target http.ResponseWriter = bridge
			if tc.privacy {
				target = newPrivacyResponseWriter(bridge, privacyOutputTestSession(t))
			}
			writer, stopWriteCancel := newCancelableResponseWriter(ctx, target)
			defer stopWriteCancel()
			if _, err := writer.Write([]byte("data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-1\"}}\n\n")); err != nil {
				t.Fatal(err)
			}
			readWebsocketUntilType(t, peer, "response.created")
			gate.armed.Store(true)
			written := make(chan error, 1)
			go func() {
				_, err := writer.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"))
				written <- err
			}()
			readWebsocketUntilType(t, peer, "response.output_text.delta")
			select {
			case <-gate.wrote:
			case <-time.After(3 * time.Second):
				t.Fatal("frame write did not reach return barrier")
			}
			payload := []byte(`{"type":"response.interrupt","response_id":"resp-1"}`)
			if tc.localInterrupt {
				if !interrupt.deliver(payload) {
					t.Fatal("active local interrupt was not accepted")
				}
			} else {
				cancel()
			}
			// Wait for the cancellation callback while the frame write is still
			// active, so the result cannot depend on goroutine scheduling.
			stopWriteCancel()
			release()
			if err := <-written; err != nil {
				t.Fatalf("already delivered frame write failed: %v", err)
			}
			_, err = writeResponsesWebsocketLocalInterrupt(conn, payload, []byte("[]"))
			if !tc.localInterrupt {
				if err == nil {
					t.Fatal("ordinary context cancellation did not close the active websocket write")
				}
				return
			}
			if err != nil {
				t.Fatalf("local interrupt closed connection before incomplete: %v", err)
			}
			incomplete := readWebsocketUntilType(t, peer, "response.incomplete")
			response := incomplete["response"].(map[string]any)
			details := response["incomplete_details"].(map[string]any)
			if response["id"] != "resp-1" || details["reason"] != "interrupted" {
				t.Fatalf("local interrupt event=%v", incomplete)
			}
			if err := writeResponsesWebsocketPayload(conn, []byte(`{"type":"response.completed","response":{"id":"resp-next","output":[]}}`)); err != nil {
				t.Fatalf("next turn could not reuse connection: %v", err)
			}
			readWebsocketUntilType(t, peer, "response.completed")
		})
	}
}

func TestResponsesWebsocketInterruptCancelsHTTPTurnLocally(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	canceled := make(chan struct{})
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			_, _ = io.WriteString(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-1\"}}\n\n")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				close(canceled)
			case <-time.After(2 * time.Second):
			}
			return
		}
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-2\",\"output\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":1,\"total_tokens\":4}}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "codex-http", upstreamProtocol: "codex",
		models: "gpt-test", apiKey: "sk-upstream", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set websocket read deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "long task"}},
	}); err != nil {
		t.Fatalf("write first turn: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.output_text.delta")
	if err := conn.WriteJSON(map[string]any{"type": "response.interrupt", "response_id": "unknown-response"}); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(map[string]any{"type": "response.interrupt", "response_id": "resp-1"}); err != nil {
		t.Fatalf("write interrupt: %v", err)
	}
	incomplete := readWebsocketUntilType(t, conn, "response.incomplete")
	response, _ := incomplete["response"].(map[string]any)
	details, _ := response["incomplete_details"].(map[string]any)
	if response["id"] != "resp-1" || response["status"] != "incomplete" || details["reason"] != "interrupted" {
		t.Fatalf("local interrupt event=%#v", incomplete)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("upstream HTTP request was not canceled by interrupt")
	}
	if entry := waitForProxyLog(t, env, "gpt-test"); entry.StatusCode != StatusClientClosedRequest {
		t.Fatalf("interrupted turn status=%d, want %d (message=%q)", entry.StatusCode, StatusClientClosedRequest, entry.Message)
	}

	// 同一连接继续下一轮：渠道未冷却，previous_response_id 指向被中断的响应。
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "previous_response_id": "resp-1",
		"input": []any{map[string]any{"role": "user", "content": "next"}},
	}); err != nil {
		t.Fatalf("write second turn: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")
	if calls.Load() != 2 {
		t.Fatalf("upstream calls=%d, want 2", calls.Load())
	}
}

func TestResponsesWebsocketInterruptWithoutActiveTurn(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-1\",\"output\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":1,\"total_tokens\":4}}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "codex-http", upstreamProtocol: "codex",
		models: "gpt-test", apiKey: "sk-upstream", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set websocket read deadline: %v", err)
	}

	if err := conn.WriteJSON(map[string]any{"type": "response.interrupt"}); err != nil {
		t.Fatalf("write interrupt: %v", err)
	}
	var event struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
		Error  struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatalf("read websocket error event: %v", err)
	}
	if event.Type != "error" || event.Status != http.StatusBadRequest || event.Error.Type != "invalid_request_error" {
		t.Fatalf("missing response_id event=%+v", event)
	}

	// 轮次已结束后到达的合法中断静默忽略，不能把错误归到客户端下一轮。
	if err := conn.WriteJSON(map[string]any{"type": "response.interrupt", "response_id": "resp-0"}); err != nil {
		t.Fatalf("write late interrupt: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "hi"}},
	}); err != nil {
		t.Fatalf("write turn: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")
}

func TestResponsesWebsocketBridgesHTTPSSEResponse(t *testing.T) {
	t.Parallel()
	requestSeen := make(chan map[string]any, 1)
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream request: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var request map[string]any
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode upstream request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requestSeen <- request

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-1\"}}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-1\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"hello\"}]}],\"usage\":{\"input_tokens\":3,\"output_tokens\":1,\"total_tokens\":4}}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))

	env := setupProxyTestEnv(t, []testChannel{{
		name:             "codex-http",
		upstreamProtocol: "codex",
		models:           "gpt-test",
		apiKey:           "sk-upstream",
		priority:         100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set websocket read deadline: %v", err)
	}

	if err := conn.WriteJSON(map[string]any{
		"type":  "response.create",
		"model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "hi"}},
	}); err != nil {
		t.Fatalf("write websocket request: %v", err)
	}

	var eventTypes []string
	for {
		var event map[string]any
		if err := conn.ReadJSON(&event); err != nil {
			t.Fatalf("read websocket response: %v", err)
		}
		eventType, _ := event["type"].(string)
		eventTypes = append(eventTypes, eventType)
		if eventType == "error" {
			t.Fatalf("unexpected websocket error event: %#v", event)
		}
		if eventType == "response.completed" {
			break
		}
	}
	if strings.Join(eventTypes, ",") != "response.created,response.output_text.delta,response.completed" {
		t.Fatalf("unexpected websocket event sequence: %v", eventTypes)
	}

	request := <-requestSeen
	if request["type"] != nil {
		t.Fatalf("upstream HTTP request must not contain websocket event type: %#v", request)
	}
	if request["stream"] != true {
		t.Fatalf("upstream HTTP request must force stream=true: %#v", request)
	}
}

func TestResponsesWebsocketMultimodalFallbackUsesFullTranscript(t *testing.T) {
	t.Parallel()
	upstreamModels := make(chan string, 3)
	var turn int
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream request: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		upstreamModels <- gjson.GetBytes(body, "model").String()
		turn++
		responseID := fmt.Sprintf("resp-mm-%d", turn)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":%q,\"model\":\"gpt-vision-served\"}}\n\n", responseID)
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"model\":\"gpt-vision-served\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n", responseID)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "multimodal-fallback-ws", upstreamProtocol: "codex",
		models: "gpt-text,gpt-vision", apiKey: "sk-upstream", priority: 100,
	}}, map[int]string{0: upstream.URL})
	env.server.setMultimodalFallbackModels(map[string]string{"gpt-text": "gpt-vision"})

	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set websocket read deadline: %v", err)
	}

	// 第一轮带图：命中映射，改写为回退模型。
	if err := conn.WriteJSON(map[string]any{
		"type":  "response.create",
		"model": "gpt-text",
		"input": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "input_image", "image_url": "https://example.com/a.png"},
		}}},
	}); err != nil {
		t.Fatalf("write first websocket request: %v", err)
	}
	completed := readWebsocketUntilType(t, conn, "response.completed")
	firstResponse, _ := completed["response"].(map[string]any)
	firstID, _ := firstResponse["id"].(string)
	if got := <-upstreamModels; got != "gpt-vision" {
		t.Fatalf("first upstream model=%q, want gpt-vision", got)
	}
	fallbackLog := waitForProxyLog(t, env, "gpt-text")
	if fallbackLog.ActualModel != "gpt-vision" || fallbackLog.ResponseModel != "gpt-vision-served" {
		t.Fatalf("websocket fallback log model=%q actual_model=%q response_model=%q, want gpt-text / gpt-vision / gpt-vision-served",
			fallbackLog.Model, fallbackLog.ActualModel, fallbackLog.ResponseModel)
	}

	// 第二轮纯文本：历史 transcript 里还留着上一轮的图，完整 transcript 检测
	// 必须保持同一个回退模型（与 HTTP 入口按单请求判定不同的 WS 契约）。
	if err := conn.WriteJSON(map[string]any{
		"type":                 "response.create",
		"previous_response_id": firstID,
		"model":                "gpt-text",
		"input":                []any{map[string]any{"role": "user", "content": "any text"}},
	}); err != nil {
		t.Fatalf("write second websocket request: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")
	if got := <-upstreamModels; got != "gpt-vision" {
		t.Fatalf("second upstream model=%q, want gpt-vision (full transcript keeps the image)", got)
	}

	// 带图但模型不在映射里：模型不变。
	if err := conn.WriteJSON(map[string]any{
		"type":  "response.create",
		"model": "gpt-vision",
		"input": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "input_image", "image_url": "https://example.com/b.png"},
		}}},
	}); err != nil {
		t.Fatalf("write third websocket request: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")
	if got := <-upstreamModels; got != "gpt-vision" {
		t.Fatalf("third upstream model=%q, want gpt-vision", got)
	}
}

func TestResponsesWebsocketXAIOAuthAlwaysBridgesHTTPSSEResponse(t *testing.T) {
	t.Parallel()
	var websocketCalls atomic.Int32
	var httpCalls atomic.Int32
	requestSeen := make(chan map[string]any, 2)
	conversationIDs := make(chan string, 2)
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			websocketCalls.Add(1)
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		turn := httpCalls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
			t.Errorf("xAI upstream request = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer ws-access" {
			t.Errorf("Authorization = %q", got)
		}
		conversationIDs <- r.Header.Get("x-grok-conv-id")
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream request: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var request map[string]any
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode upstream request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requestSeen <- request
		w.Header().Set("Content-Type", "text/event-stream")
		responseID := fmt.Sprintf("resp-xai-ws-%d", turn)
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":%q}}\n\n", responseID)
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello-xai-ws\"}\n\n")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n", responseID)
	}))
	defer upstream.Close()

	credential := mustXAICredentialJSON(t, &xaiauth.Credential{
		Type: xaiauth.ChannelType, AuthKind: "oauth", AccessToken: "ws-access", RefreshToken: "ws-refresh",
		Expired: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	})
	env := setupProxyTestEnv(t, []testChannel{{
		name: "xai-ws-bridge", upstreamProtocol: "codex", websockets: true,
		models: "grok-4.5", priority: 100, authType: model.AuthTypeXAIOAuth, oauthCredential: credential,
	}}, map[int]string{0: upstream.URL + "/v1"})
	env.server.xaiCredentials = newXAICredentialManager(env.store, env.server.getClientForChannel, nil)

	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set websocket read deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "grok-4.5",
		"input": []any{map[string]any{"role": "user", "content": "hello"}},
	}); err != nil {
		t.Fatalf("write websocket request: %v", err)
	}
	completed := readWebsocketUntilType(t, conn, "response.completed")
	response, _ := completed["response"].(map[string]any)
	if response["id"] != "resp-xai-ws-1" {
		t.Fatalf("completed event = %#v", completed)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "previous_response_id": "resp-xai-ws-1",
		"input": []any{map[string]any{"role": "user", "content": "again"}},
	}); err != nil {
		t.Fatalf("write second websocket request: %v", err)
	}
	completed = readWebsocketUntilType(t, conn, "response.completed")
	response, _ = completed["response"].(map[string]any)
	if response["id"] != "resp-xai-ws-2" {
		t.Fatalf("second completed event = %#v", completed)
	}
	if websocketCalls.Load() != 0 || httpCalls.Load() != 2 {
		t.Fatalf("xAI upstream websocket/http calls=%d/%d, want 0/2", websocketCalls.Load(), httpCalls.Load())
	}
	firstConversationID := <-conversationIDs
	secondConversationID := <-conversationIDs
	if firstConversationID == "" || firstConversationID != secondConversationID {
		t.Fatalf("xAI websocket conversation IDs=%q/%q, want one stable identity", firstConversationID, secondConversationID)
	}
	request := <-requestSeen
	if request["type"] != nil || request["stream"] != true || request["model"] != "grok-4.5" {
		t.Fatalf("xAI upstream request = %#v", request)
	}
	if _, exists := request["previous_response_id"]; exists {
		t.Fatalf("xAI upstream retained previous_response_id: %#v", request)
	}
	request = <-requestSeen
	if _, exists := request["previous_response_id"]; exists {
		t.Fatalf("xAI upstream retained previous_response_id on continued turn: %#v", request)
	}
}

func TestResponsesWebsocketExpandsIncrementalTurnForHTTPUpstream(t *testing.T) {
	t.Parallel()
	requests := make(chan map[string]any, 2)
	var turn int
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upstream request: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var request map[string]any
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode upstream request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests <- request
		turn++
		responseID := "resp-1"
		text := "B"
		if turn == 2 {
			responseID = "resp-2"
			text = "D"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\""+text+"\"}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\""+responseID+"\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\""+text+"\"}]}],\"usage\":{\"input_tokens\":3,\"output_tokens\":1,\"total_tokens\":4}}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))

	env := setupProxyTestEnv(t, []testChannel{{
		name:             "codex-http",
		upstreamProtocol: "codex",
		models:           "gpt-test",
		apiKey:           "sk-upstream",
		priority:         100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set websocket read deadline: %v", err)
	}

	if err := conn.WriteJSON(map[string]any{
		"type":  "response.create",
		"model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "A"}},
	}); err != nil {
		t.Fatalf("write first websocket request: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")

	if err := conn.WriteJSON(map[string]any{
		"type":                 "response.create",
		"previous_response_id": "resp-1",
		"input":                []any{map[string]any{"role": "user", "content": "C"}},
	}); err != nil {
		t.Fatalf("write second websocket request: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")

	<-requests
	second := <-requests
	if second["previous_response_id"] != nil {
		t.Fatalf("HTTP failover request must not retain previous_response_id: %#v", second)
	}
	if second["model"] != "gpt-test" {
		t.Fatalf("second request did not inherit model: %#v", second)
	}
	input, ok := second["input"].([]any)
	if !ok || len(input) != 3 {
		t.Fatalf("second request input=%#v, want complete three-item transcript", second["input"])
	}
	roles := make([]string, 0, len(input))
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		role, _ := item["role"].(string)
		roles = append(roles, role)
	}
	if strings.Join(roles, ",") != "user,assistant,user" {
		t.Fatalf("second request roles=%v, want user,assistant,user", roles)
	}
}

func TestResponsesWebsocketBoundsAccumulatedTranscript(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-limit","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"`+strings.Repeat("B", 180)+`"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name:             "codex-http",
		upstreamProtocol: "codex",
		models:           "gpt-test",
		apiKey:           "sk-upstream",
		priority:         100,
	}}, map[int]string{0: upstream.URL})
	setMaxBodyBytesForTest(t, env.server, 600)
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set websocket read deadline: %v", err)
	}

	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": strings.Repeat("A", 180)}},
	}); err != nil {
		t.Fatalf("write first websocket request: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")

	if err := conn.WriteJSON(map[string]any{
		"type":                 "response.create",
		"previous_response_id": "resp-limit",
		"input":                []any{map[string]any{"role": "user", "content": strings.Repeat("C", 180)}},
	}); err != nil {
		t.Fatalf("write second websocket request: %v", err)
	}
	var event struct {
		Type  string `json:"type"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatalf("read transcript limit error: %v", err)
	}
	if event.Type != "error" || event.Error.Code != "invalid_request" {
		t.Fatalf("unexpected transcript limit event: %+v", event)
	}
	if calls.Load() != 1 {
		t.Fatalf("oversized accumulated transcript reached upstream; calls=%d", calls.Load())
	}
}

func TestResponsesWebsocketCompactionReplacesStaleTranscript(t *testing.T) {
	t.Parallel()
	requests := make(chan map[string]any, 2)
	var turn atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var request map[string]any
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode compacted request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests <- request
		w.Header().Set("Content-Type", "text/event-stream")
		id := turn.Add(1)
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-compact-%d\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"stale answer\"}]}],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n", id)
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "compact-http", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set compact downstream deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "old prompt"}},
	}); err != nil {
		t.Fatalf("write pre-compaction request: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "compacted prompt"},
			map[string]any{"type": "compaction", "encrypted_content": "opaque summary"},
		},
	}); err != nil {
		t.Fatalf("write compacted request: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")

	<-requests
	compacted := <-requests
	input, ok := compacted["input"].([]any)
	if !ok || len(input) != 2 {
		t.Fatalf("compacted input=%#v, want exactly replacement transcript", compacted["input"])
	}
	encoded, _ := json.Marshal(compacted)
	if bytes.Contains(encoded, []byte("old prompt")) || bytes.Contains(encoded, []byte("stale answer")) {
		t.Fatalf("compacted request contains stale transcript: %s", encoded)
	}
}

func TestResponsesCompactEndpointStaysOnHTTP(t *testing.T) {
	t.Parallel()
	requestSeen := make(chan []byte, 1)
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			t.Error("/responses/compact must not use WebSocket")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Path != "/v1/responses/compact" {
			t.Errorf("compact upstream path=%q", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		requestSeen <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"cmp-1","object":"response.compaction","output":[{"type":"compaction","encrypted_content":"opaque"}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "compact-endpoint", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	response := doProxyRequest(t, env.engine, "/v1/responses/compact", map[string]any{
		"model": "gpt-test",
		"input": []any{
			map[string]any{"role": "user", "content": "long history"},
			map[string]any{"type": "compaction_trigger"},
		},
	}, nil)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "response.compaction") {
		t.Fatalf("compact response status=%d body=%s", response.Code, response.Body.String())
	}
	if got := gjson.GetBytes(<-requestSeen, "input.1.type").String(); got != "compaction_trigger" {
		t.Fatalf("compact trigger=%q", got)
	}
}

func TestResponsesWebsocketOpenAICompactionRoundTrip(t *testing.T) {
	t.Parallel()
	requests := make(chan []byte, 2)
	var calls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- body
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("openai compact path=%q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\"summary from openai\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":4,\"total_tokens\":15}}")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-continued\",\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-continued\",\"choices\":[{\"delta\":{\"content\":\"continued\"},\"finish_reason\":null}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-continued\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "openai-ws-compact", upstreamProtocol: "openai", models: "gpt-test", apiKey: "test-key", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set compact websocket deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "stream": true,
		"tools":       []any{map[string]any{"type": "function", "name": "unused", "parameters": map[string]any{"type": "object"}}},
		"tool_choice": "auto",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "prior websocket history"},
			map[string]any{"type": "function_call", "call_id": "call_1", "name": "lookup", "arguments": "{}"},
			map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "websocket tool result"},
			map[string]any{"type": "compaction_trigger"},
		},
	}); err != nil {
		t.Fatalf("write websocket compaction request: %v", err)
	}
	var types []string
	var capsule string
	previousResponseID := ""
	for {
		var event map[string]any
		if err := conn.ReadJSON(&event); err != nil {
			t.Fatalf("read websocket compaction response: %v", err)
		}
		eventType, _ := event["type"].(string)
		types = append(types, eventType)
		if eventType == "response.output_item.done" {
			item, _ := event["item"].(map[string]any)
			if item["type"] == "compaction" {
				capsule, _ = item["encrypted_content"].(string)
			}
		}
		if eventType == "response.completed" {
			response, _ := event["response"].(map[string]any)
			previousResponseID, _ = response["id"].(string)
			break
		}
		if eventType == "error" {
			t.Fatalf("websocket compaction error: %#v", event)
		}
	}
	wantTypes := "response.created,response.in_progress,response.output_item.added,response.output_item.done,response.completed"
	if strings.Join(types, ",") != wantTypes || !strings.HasPrefix(capsule, "ccload-compact-v1:") || previousResponseID == "" {
		t.Fatalf("websocket compaction events=%v capsule=%q previous_response_id=%q", types, capsule, previousResponseID)
	}
	first := <-requests
	if gjson.GetBytes(first, "stream").Bool() || gjson.GetBytes(first, "tools").Exists() ||
		gjson.GetBytes(first, "tool_choice").Exists() || !bytes.Contains(first, []byte("websocket tool result")) {
		t.Fatalf("unexpected OpenAI summary request: %s", first)
	}

	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "previous_response_id": previousResponseID,
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "continue websocket session"},
		},
	}); err != nil {
		t.Fatalf("write websocket continuation: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")
	second := <-requests
	if calls.Load() != 2 || !gjson.GetBytes(second, "stream").Bool() ||
		!bytes.Contains(second, []byte("summary from openai")) ||
		bytes.Contains(second, []byte("ccload-compact-v1:")) ||
		bytes.Contains(second, []byte("prior websocket history")) ||
		bytes.Contains(second, []byte("compaction_trigger")) {
		t.Fatalf("continuation did not expand compacted websocket history: calls=%d body=%s", calls.Load(), second)
	}
}

func TestBuildCodexWebsocketRequestBodySanitizesInputItemIDs(t *testing.T) {
	t.Parallel()
	longReasoningID := "rs_" + strings.Repeat("r", 64)
	longCallID := strings.Repeat("call-item-", 8)
	body := []byte(`{"model":"gpt-test","input":[` +
		`{"type":"message","id":"msg-1","role":"user","content":"before"},` +
		`{"type":"reasoning","id":"` + longReasoningID + `","encrypted_content":"opaque","summary":[]},` +
		`{"type":"function_call","id":"` + longCallID + `","call_id":"call-1","name":"lookup","arguments":"{}"}` +
		`]}`)

	first, err := buildCodexWebsocketRequestBody(body)
	if err != nil {
		t.Fatalf("build websocket request body: %v", err)
	}
	second, err := buildCodexWebsocketRequestBody(body)
	if err != nil {
		t.Fatalf("build websocket request body twice: %v", err)
	}
	input := gjson.GetBytes(first, "input").Array()
	if len(input) != 2 {
		t.Fatalf("wire input len=%d, want encrypted overlong reasoning item dropped: %s", len(input), first)
	}
	if input[0].Get("id").String() != "msg-1" {
		t.Fatalf("ordinary input item changed: %s", first)
	}
	shortened := input[1].Get("id").String()
	if shortened == longCallID || len([]rune(shortened)) != 64 {
		t.Fatalf("overlong wire item id was not deterministically shortened: %q", shortened)
	}
	if got := gjson.GetBytes(second, "input.1.id").String(); got != shortened {
		t.Fatalf("wire item id normalization is unstable: first=%q second=%q", shortened, got)
	}
}

func TestResponsesReplayDropsOnlyNonPortableReasoning(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt-test","input":[` +
		`{"type":"reasoning","id":"rs_drop","summary":[]},` +
		`{"type":"reasoning","id":"rs_keep","encrypted_content":"opaque","summary":[]},` +
		`{"type":"message","id":"msg_keep","role":"assistant","content":[{"type":"output_text","text":"answer"}]},` +
		`{"type":"function_call","id":"fc_keep","call_id":"call_1","name":"lookup","arguments":"{}"},` +
		`{"type":"function_call_output","id":"fco_keep","call_id":"call_1","output":"done"},` +
		`{"type":"custom_tool_call","id":"ctc_keep","call_id":"custom_1","name":"shell","input":"pwd"},` +
		`{"type":"custom_tool_call_output","id":"ctco_keep","call_id":"custom_1","output":"ok"}` +
		`]}`)

	got := responsesReplayWithoutNonPortableReasoning(body)
	if gjson.GetBytes(got, "input.#").Int() != 6 {
		t.Fatalf("replay input count=%d, want 6: %s", gjson.GetBytes(got, "input.#").Int(), got)
	}
	if gjson.GetBytes(got, `input.#(id=="rs_drop")`).Exists() {
		t.Fatalf("non-portable reasoning survived replay: %s", got)
	}
	for _, id := range []string{"rs_keep", "msg_keep", "fc_keep", "fco_keep", "ctc_keep", "ctco_keep"} {
		if !gjson.GetBytes(got, `input.#(id=="`+id+`").id`).Exists() {
			t.Fatalf("replay lost required item id %q: %s", id, got)
		}
	}
}

func TestResponsesWebsocketCarriesCompletedToolCallIntoNextTurn(t *testing.T) {
	t.Parallel()
	requests := make(chan map[string]any, 2)
	var turn atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var request map[string]any
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode upstream request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests <- request
		w.Header().Set("Content-Type", "text/event-stream")
		if turn.Add(1) == 1 {
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-tool","output":[{"type":"function_call","id":"fc-1","call_id":"call-1","name":"lookup","arguments":"{}"}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\ndata: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-after-tool","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`+"\n\ndata: [DONE]\n\n")
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "codex-http", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set websocket read deadline: %v", err)
	}

	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "call the tool"}},
	}); err != nil {
		t.Fatalf("write first websocket request: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")

	if err := conn.WriteJSON(map[string]any{
		"type":  "response.append",
		"input": []any{map[string]any{"role": "user", "content": "skip tool output"}},
	}); err != nil {
		t.Fatalf("write invalid tool continuation: %v", err)
	}
	var rejected map[string]any
	if err := conn.ReadJSON(&rejected); err != nil {
		t.Fatalf("read missing tool output error: %v", err)
	}
	if rejected["type"] != "error" {
		t.Fatalf("missing tool output was accepted: %#v", rejected)
	}
	if err := conn.WriteJSON(map[string]any{
		"type":                 "response.append",
		"previous_response_id": "resp-tool",
		"input": []any{map[string]any{
			"type": "function_call_output", "call_id": "call-1", "output": "42",
		}},
	}); err != nil {
		t.Fatalf("write tool output continuation: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")

	<-requests
	second := <-requests
	input, ok := second["input"].([]any)
	if !ok || len(input) != 3 {
		t.Fatalf("tool continuation input=%#v, want three transcript items", second["input"])
	}
	call, _ := input[1].(map[string]any)
	output, _ := input[2].(map[string]any)
	if call["type"] != "function_call" || call["call_id"] != "call-1" ||
		output["type"] != "function_call_output" || output["call_id"] != "call-1" {
		t.Fatalf("tool call transcript pairing was lost: %#v", input)
	}
	if turn.Load() != 2 {
		t.Fatalf("invalid continuation reached upstream; calls=%d", turn.Load())
	}
}

func TestResponsesWebsocketDropsIncompleteCollectedToolCall(t *testing.T) {
	t.Parallel()
	requests := make(chan []byte, 2)
	var turn atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		if turn.Add(1) == 1 {
			_, _ = io.WriteString(w, `data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc-incomplete","call_id":"call-incomplete","name":"lookup"}}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-incomplete","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
			return
		}
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-after-incomplete","output":[],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`+"\n\n")
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "incomplete-tool-call", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set incomplete tool call deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "first"}},
	}); err != nil {
		t.Fatalf("write first incomplete tool call request: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")

	if err := conn.WriteJSON(map[string]any{
		"type":  "response.append",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "continue"}},
	}); err != nil {
		t.Fatalf("write continuation after incomplete tool call: %v", err)
	}
	completed := readWebsocketUntilType(t, conn, "response.completed")
	response, _ := completed["response"].(map[string]any)
	if response["id"] != "resp-after-incomplete" {
		t.Fatalf("continuation after incomplete tool call failed: %#v", completed)
	}
	<-requests
	second := <-requests
	if strings.Contains(string(second), "call-incomplete") {
		t.Fatalf("incomplete tool call leaked into replay transcript: %s", second)
	}
}

func TestResponsesWebsocketReconcilesCompletedToolCallBeforeReplay(t *testing.T) {
	t.Parallel()
	requests := make(chan []byte, 2)
	var turn atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		if turn.Add(1) == 1 {
			_, _ = io.WriteString(w, `data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc-1","call_id":"call-1","name":"lookup","arguments":"{}"}}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-tool","output":[{"type":"function_call","id":"fc-1","call_id":"call-1","name":"lookup"}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
			return
		}
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-after-tool","output":[],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`+"\n\n")
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "reconcile-tool-call", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set reconciled tool call deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "lookup"}},
	}); err != nil {
		t.Fatalf("write reconciled tool call request: %v", err)
	}
	completed := readWebsocketUntilType(t, conn, "response.completed")
	completedJSON, _ := json.Marshal(completed)
	if gjson.GetBytes(completedJSON, "response.output.0.arguments").Type != gjson.String {
		t.Fatalf("downstream completion did not expose reconciled tool call: %s", completedJSON)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.append", "previous_response_id": "resp-tool",
		"input": []any{map[string]any{"type": "function_call_output", "call_id": "call-1", "output": "ok"}},
	}); err != nil {
		t.Fatalf("write reconciled tool output: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")

	<-requests
	replay := <-requests
	call := gjson.GetBytes(replay, "input.1")
	if call.Get("call_id").String() != "call-1" || call.Get("arguments").Type != gjson.String {
		t.Fatalf("replayed tool call was not reconciled from output_item.done: %s", replay)
	}
}

// TestResponsesWebsocketRecoversCompletedToolCallAfterInterruptedStream locks
// down the side-effect boundary: once a complete tool call has reached the
// downstream client, losing the upstream stream before response.completed must
// not make the client's matching tool output an orphan. The next turn must
// replay the delivered call and its output without executing the tool again.
func TestResponsesWebsocketRecoversCompletedToolCallAfterInterruptedStream(t *testing.T) {
	t.Parallel()
	requests := make(chan []byte, 3)
	var turn atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		switch turn.Add(1) {
		case 1:
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-base","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
		case 2:
			partial := `data: {"type":"response.created","response":{"id":"resp-interrupted","output":[]}}` + "\n\n" +
				`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc-interrupted","call_id":"call-interrupted","name":"lookup","arguments":"{}"}}` + "\n\n"
			w.Header().Set("Content-Length", fmt.Sprint(len(partial)+64))
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, partial)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		case 3:
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-recovered","output":[],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`+"\n\n")
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "interrupted-tool-call", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocketWithSessionID(t, env.engine, "interrupted-tool-recovery")
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set interrupted tool call deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "first"}},
	}); err != nil {
		t.Fatalf("write base turn: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")

	if err := conn.WriteJSON(map[string]any{
		"type": "response.append", "previous_response_id": "resp-base",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "use tool"}},
	}); err != nil {
		t.Fatalf("write interrupted turn: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.output_item.done")
	var retryEvent map[string]any
	if err := conn.ReadJSON(&retryEvent); err != nil {
		t.Fatalf("read interrupted turn retry error: %v", err)
	}
	errorObject, _ := retryEvent["error"].(map[string]any)
	if retryEvent["type"] != "error" || retryEvent["status"] != float64(http.StatusBadGateway) ||
		errorObject["type"] != "server_error" || errorObject["code"] != "upstream_stream_interrupted" {
		t.Fatalf("interrupted turn retry event=%#v", retryEvent)
	}
	_, _, errClose := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(errClose, &closeErr) || closeErr.Code != websocket.CloseInternalServerErr {
		t.Fatalf("interrupted turn close error=%v, want websocket 1011", errClose)
	}

	conn = dialResponsesWebsocketWithSessionID(t, env.engine, "interrupted-tool-recovery")
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set interrupted tool replay deadline: %v", err)
	}

	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "first"},
			map[string]any{"type": "message", "role": "user", "content": "use tool"},
			map[string]any{
				"type": "function_call", "id": "fc-interrupted", "call_id": "call-interrupted",
				"name": "lookup", "arguments": "{}",
			},
			map[string]any{
				"type": "function_call_output", "call_id": "call-interrupted", "output": "42",
			},
		},
	}); err != nil {
		t.Fatalf("replay interrupted turn with tool output: %v", err)
	}
	recovered := readWebsocketUntilType(t, conn, "response.completed")
	response, _ := recovered["response"].(map[string]any)
	if response["id"] != "resp-recovered" {
		t.Fatalf("recovered response=%#v", recovered)
	}

	<-requests
	<-requests
	replay := <-requests
	input := gjson.GetBytes(replay, "input")
	if !input.IsArray() {
		t.Fatalf("recovered replay input is not an array: %s", replay)
	}
	var calls, outputs int
	for _, item := range input.Array() {
		switch item.Get("type").String() {
		case "function_call":
			if item.Get("call_id").String() == "call-interrupted" {
				calls++
			}
		case "function_call_output":
			if item.Get("call_id").String() == "call-interrupted" {
				outputs++
			}
		}
	}
	if calls != 1 || outputs != 1 {
		t.Fatalf("interrupted tool call pairing was not replayed exactly once: %s", replay)
	}
}

// TestResponsesWebsocketClientRetryAfterInterruptedTextStream locks down the
// auto-continue contract: once semantic text has reached the downstream client,
// losing the upstream stream before response.completed must still return a
// client-retryable server_error and close 1011 so Codex can reconnect and
// replay the turn instead of treating it as an invalid_request_error.
func TestResponsesWebsocketClientRetryAfterInterruptedTextStream(t *testing.T) {
	t.Parallel()
	requests := make(chan []byte, 3)
	var turn atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		switch turn.Add(1) {
		case 1:
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-base","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
		case 2:
			partial := `data: {"type":"response.created","response":{"id":"resp-interrupted-text","output":[]}}` + "\n\n" +
				`data: {"type":"response.output_text.delta","delta":"partial answer"}` + "\n\n"
			w.Header().Set("Content-Length", fmt.Sprint(len(partial)+64))
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, partial)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		case 3:
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-retried","output":[],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`+"\n\n")
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "interrupted-text-stream", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocketWithSessionID(t, env.engine, "interrupted-text-retry")
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set interrupted text deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "first"}},
	}); err != nil {
		t.Fatalf("write base turn: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")

	if err := conn.WriteJSON(map[string]any{
		"type": "response.append", "previous_response_id": "resp-base",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "continue"}},
	}); err != nil {
		t.Fatalf("write interrupted text turn: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.output_text.delta")
	var retryEvent map[string]any
	if err := conn.ReadJSON(&retryEvent); err != nil {
		t.Fatalf("read interrupted text retry error: %v", err)
	}
	errorObject, _ := retryEvent["error"].(map[string]any)
	if retryEvent["type"] != "error" || retryEvent["status"] != float64(http.StatusBadGateway) ||
		errorObject["type"] != "server_error" || errorObject["code"] != "upstream_stream_interrupted" {
		t.Fatalf("interrupted text retry event=%#v", retryEvent)
	}
	_, _, errClose := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(errClose, &closeErr) || closeErr.Code != websocket.CloseInternalServerErr {
		t.Fatalf("interrupted text close error=%v, want websocket 1011", errClose)
	}

	conn = dialResponsesWebsocketWithSessionID(t, env.engine, "interrupted-text-retry")
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set interrupted text replay deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "first"},
			map[string]any{"type": "message", "role": "user", "content": "continue"},
		},
	}); err != nil {
		t.Fatalf("replay interrupted text turn: %v", err)
	}
	recovered := readWebsocketUntilType(t, conn, "response.completed")
	response, _ := recovered["response"].(map[string]any)
	if response["id"] != "resp-retried" {
		t.Fatalf("retried response=%#v", recovered)
	}

	<-requests
	<-requests
	replay := <-requests
	input := gjson.GetBytes(replay, "input").Array()
	if len(input) != 2 ||
		input[0].Get("type").String() != "message" || input[0].Get("role").String() != "user" ||
		input[0].Get("content").String() != "first" ||
		input[1].Get("type").String() != "message" || input[1].Get("role").String() != "user" ||
		input[1].Get("content").String() != "continue" {
		t.Fatalf("retried replay input=%s, want exactly [first, continue]", gjson.GetBytes(replay, "input").Raw)
	}
}

// 转换流在 WebSocket 回合里截断时不补 response.failed：那会被客户端当成回合的
// 最终失败，必须仍走 upstream_stream_interrupted + close 1011 让客户端重放。
func TestResponsesWebsocketTranslatedTruncationInterruptsWithoutFailedTerminal(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"Hel"}}]}`+"\n\n")
	}))
	defer upstream.Close()
	env := setupProxyTestEnv(t, []testChannel{{
		name: "translated-ws-truncation", upstreamProtocol: "openai", models: "gpt-test",
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocketWithSessionID(t, env.engine, "translated-ws-truncation")
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "hi"}},
	}); err != nil {
		t.Fatalf("write turn: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.output_text.delta")
	for {
		var event map[string]any
		if err := conn.ReadJSON(&event); err != nil {
			t.Fatalf("read interruption event: %v", err)
		}
		if event["type"] == "response.output_text.delta" {
			continue
		}
		errorObject, _ := event["error"].(map[string]any)
		if event["type"] != "error" || errorObject["code"] != "upstream_stream_interrupted" {
			t.Fatalf("truncated translated turn event=%#v, want upstream_stream_interrupted error", event)
		}
		break
	}
	_, _, errClose := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(errClose, &closeErr) || closeErr.Code != websocket.CloseInternalServerErr {
		t.Fatalf("close error=%v, want websocket 1011", errClose)
	}
}

// TestResponsesWebsocketClientRetryAfterUpstreamErrorEvent locks down turn
// termination for a bare upstream `error` event that carries no upstream HTTP
// status (HTTP 200 + SSE error body, e.g. server_is_overloaded). Such an event
// terminates nothing: forwarding it verbatim leaves the client waiting for
// response.completed / response.failed forever. It must be handled exactly like
// an interrupted stream — 502 upstream_stream_interrupted plus close 1011 — so
// the client reconnects and replays the full turn. An error event that DOES
// carry a status (usage_limit_reached + 429) stays a verbatim terminal answer;
// TestNativeCodexWebsocketUsageLimitCoolsWithoutReplay guards that side.
func TestResponsesWebsocketClientRetryAfterUpstreamErrorEvent(t *testing.T) {
	t.Parallel()
	var turn atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		if turn.Add(1) == 1 {
			_, _ = io.WriteString(w, `data: {"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later.","param":null},"sequence_number":2}`+"\n\n")
			return
		}
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-replayed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "upstream-error-event", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocketWithSessionID(t, env.engine, "upstream-error-event-retry")
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set upstream error deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "first"}},
	}); err != nil {
		t.Fatalf("write overloaded turn: %v", err)
	}

	// 第一条消息就必须是网关的中断事件；读到裸 error 事件说明它泄漏给了客户端。
	var retryEvent map[string]any
	if err := conn.ReadJSON(&retryEvent); err != nil {
		t.Fatalf("read upstream error retry event: %v", err)
	}
	errorObject, _ := retryEvent["error"].(map[string]any)
	if retryEvent["type"] != "error" || retryEvent["status"] != float64(http.StatusBadGateway) ||
		errorObject["type"] != "server_error" || errorObject["code"] != "upstream_stream_interrupted" {
		t.Fatalf("upstream error retry event=%#v", retryEvent)
	}
	message, _ := errorObject["message"].(string)
	if !strings.Contains(message, "Our servers are currently overloaded") {
		t.Fatalf("retry message=%q, want the upstream reason", message)
	}
	_, _, errClose := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(errClose, &closeErr) || closeErr.Code != websocket.CloseInternalServerErr {
		t.Fatalf("upstream error close=%v, want websocket 1011", errClose)
	}

	conn = dialResponsesWebsocketWithSessionID(t, env.engine, "upstream-error-event-retry")
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set upstream error replay deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "first"}},
	}); err != nil {
		t.Fatalf("replay overloaded turn: %v", err)
	}
	recovered := readWebsocketUntilType(t, conn, "response.completed")
	if response, _ := recovered["response"].(map[string]any); response["id"] != "resp-replayed" {
		t.Fatalf("replayed response=%#v", recovered)
	}
}

func TestResponsesWebsocketSwitchesChannelAfterMetadataThenBareError(t *testing.T) {
	t.Parallel()
	var firstCalls atomic.Int32
	upstream1 := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		firstCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.created","response":{"id":"resp-ch1-created","status":"in_progress"}}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later.","param":null},"sequence_number":2}`+"\n\n")
	}))
	defer upstream1.Close()

	var secondCalls atomic.Int32
	upstream2 := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		secondCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-from-ch2","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
	}))
	defer upstream2.Close()

	env := setupProxyTestEnv(t, []testChannel{
		{name: "ws-ch1-created-then-overloaded", upstreamProtocol: "codex", models: "gpt-test", priority: 100},
		{name: "ws-ch2-ok", upstreamProtocol: "codex", models: "gpt-test", priority: 90},
	}, map[int]string{0: upstream1.URL, 1: upstream2.URL})
	conn := dialResponsesWebsocketWithSessionID(t, env.engine, "metadata-then-error-switch")
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set metadata-then-error switch deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "first"}},
	}); err != nil {
		t.Fatalf("write metadata-then-error switch turn: %v", err)
	}

	var firstEvent map[string]any
	if err := conn.ReadJSON(&firstEvent); err != nil {
		t.Fatalf("read first event after metadata-then-error: %v", err)
	}
	if firstEvent["type"] == "response.created" {
		t.Fatalf("leaked first-channel response.created to client: %#v", firstEvent)
	}
	if firstEvent["type"] == "error" {
		t.Fatalf("did not switch channels after metadata-only error: %#v", firstEvent)
	}
	completed := firstEvent
	if completed["type"] != "response.completed" {
		completed = readWebsocketUntilType(t, conn, "response.completed")
	}
	if response, _ := completed["response"].(map[string]any); response["id"] != "resp-from-ch2" {
		t.Fatalf("switched response=%#v, want resp-from-ch2", completed)
	}
	if firstCalls.Load() != 1 || secondCalls.Load() != 1 {
		t.Fatalf("upstream calls first=%d second=%d, want 1/1", firstCalls.Load(), secondCalls.Load())
	}
}

// TestResponsesWebsocketClientRetryAfterCommittedUpstreamErrorEvent covers the
// reported production shape: the upstream streams real output first (so the
// response is already committed downstream and failover is off the table) and
// only then emits a bare `error` event. The client must not receive that event
// — it terminates nothing — and the turn must end with 502
// upstream_stream_interrupted plus close 1011.
func TestResponsesWebsocketClientRetryAfterCommittedUpstreamErrorEvent(t *testing.T) {
	t.Parallel()
	for name, errorEvent := range map[string]string{
		"typed":   `{"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later.","param":null},"sequence_number":7}`,
		"untyped": `{"error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later.","param":null},"sequence_number":7}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testResponsesWebsocketClientRetryAfterCommittedUpstreamErrorEvent(t, errorEvent)
		})
	}
}

/**
 * @brief 已提交输出后收到上游 error 事件时，网关下发中断事件并以 1011 关闭，客户端重连可完整重放。
 * @param t 测试上下文。
 * @param errorEvent 上游在输出中途发送的 error 事件 JSON，可缺少 type。
 */
func testResponsesWebsocketClientRetryAfterCommittedUpstreamErrorEvent(t *testing.T, errorEvent string) {
	var turn atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		if turn.Add(1) > 1 {
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-committed-replayed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
			return
		}
		_, _ = io.WriteString(w, `data: {"type":"response.created","response":{"id":"resp-committed-error","output":[]}}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"partial answer"}`+"\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		_, _ = io.WriteString(w, "data: "+errorEvent+"\n\n")
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "committed-upstream-error", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocketWithSessionID(t, env.engine, "committed-upstream-error-retry-"+strconv.Itoa(len(errorEvent)))
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set committed upstream error deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "first"}},
	}); err != nil {
		t.Fatalf("write committed overloaded turn: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.output_text.delta")

	// 已提交输出之后紧跟的第一条消息必须是网关的中断事件，不能是上游那条裸 error。
	var retryEvent map[string]any
	if err := conn.ReadJSON(&retryEvent); err != nil {
		t.Fatalf("read committed upstream error retry event: %v", err)
	}
	errorObject, _ := retryEvent["error"].(map[string]any)
	if retryEvent["type"] != "error" || retryEvent["status"] != float64(http.StatusBadGateway) ||
		errorObject["type"] != "server_error" || errorObject["code"] != "upstream_stream_interrupted" {
		t.Fatalf("committed upstream error retry event=%#v", retryEvent)
	}
	_, _, errClose := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(errClose, &closeErr) || closeErr.Code != websocket.CloseInternalServerErr {
		t.Fatalf("committed upstream error close=%v, want websocket 1011", errClose)
	}

	conn = dialResponsesWebsocketWithSessionID(t, env.engine, "committed-upstream-error-retry-"+strconv.Itoa(len(errorEvent)))
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set committed upstream error replay deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "first"}},
	}); err != nil {
		t.Fatalf("replay committed overloaded turn: %v", err)
	}
	recovered := readWebsocketUntilType(t, conn, "response.completed")
	if response, _ := recovered["response"].(map[string]any); response["id"] != "resp-committed-replayed" {
		t.Fatalf("replayed committed response=%#v", recovered)
	}
}

/**
 * @brief 验证 response.failed 下发可解码的错误码，并保留连接供下一回合使用。
 * @param t 测试上下文。
 */
func TestResponsesWebsocketForwardsUpstreamResponseFailed(t *testing.T) {
	t.Parallel()
	var turn atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		if turn.Add(1) == 1 {
			_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"partial"}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.failed","response":{"id":"resp-failed","status":"failed","error":{"code":400,"message":"upstream gave up","code":503}}}`+"\n\n")
			return
		}
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-after-failed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "response-failed-event", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocketWithSessionID(t, env.engine, "response-failed-terminal")
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set response.failed deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "first"}},
	}); err != nil {
		t.Fatalf("write response.failed turn: %v", err)
	}
	failed := readWebsocketUntilType(t, conn, "response.failed")
	response, _ := failed["response"].(map[string]any)
	errorBody, _ := response["error"].(map[string]any)
	if response["id"] != "resp-failed" || errorBody["code"] != "503" || errorBody["message"] != "upstream gave up" {
		t.Fatalf("forwarded response.failed=%#v", failed)
	}

	// 终结事件之后连接必须仍然可用，下一回合照常执行。
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "second"}},
	}); err != nil {
		t.Fatalf("write turn after response.failed: %v", err)
	}
	recovered := readWebsocketUntilType(t, conn, "response.completed")
	if response, _ := recovered["response"].(map[string]any); response["id"] != "resp-after-failed" {
		t.Fatalf("turn after response.failed=%#v", recovered)
	}
}

/**
 * @brief 验证 HTTP→WS 桥接补齐事件类型、回填输出并只发送一次失败终态。
 * @param t 测试上下文。
 */
func TestResponsesWebsocketHTTPBridgeTerminalVariants(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, header, typed, status, wantType string
		bareError                             bool
	}{
		{name: "header completed", header: "response.completed", status: "completed", wantType: "response.completed"},
		{name: "header incomplete", header: "response.incomplete", status: "incomplete", wantType: "response.incomplete"},
		{name: "typed completed wins", header: "response.failed", typed: `"response.completed"`, status: "completed", wantType: "response.completed"},
		{name: "non-string type falls back to header", header: "response.incomplete", typed: "123", status: "incomplete", wantType: "response.incomplete"},
		{name: "done cancelled", header: "response.done", status: "cancelled", wantType: "response.done"},
		{name: "done failed", header: "response.done", status: "failed", wantType: "response.done"},
		{name: "header failed", header: "response.failed", status: "failed", wantType: "response.failed"},
		{name: "bare error before failed", header: "response.failed", status: "failed", wantType: "response.failed", bareError: true},
		{name: "bare error before done failed", header: "response.done", status: "failed", wantType: "response.done", bareError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var turns atomic.Int32
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if turns.Add(1) != 1 {
					_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"after","output":[]}}`+"\n\n")
					return
				}
				item := "event: response.output_item.done\n" +
					`data: {"output_index":0,"item":{"id":"m","type":"message","role":"assistant","content":[{"type":"output_text","text":"partial"}]}}` + "\n\n"
				if tc.bareError {
					item += `data: {"type":"error","error":{"code":"server_error","message":"preliminary detail"}}` + "\n\n"
				}
				terminal := fmt.Sprintf(`"response":{"id":"first","status":%q,"output":[]}`, tc.status)
				if tc.status == "failed" {
					terminal = `"response":{"id":"first","status":"failed","error":{"code":"server_error","message":"upstream detail"}}`
				}
				if tc.typed != "" {
					terminal = `"type":` + tc.typed + "," + terminal
				}
				_, _ = io.WriteString(w, item+"event: "+tc.header+"\ndata: {"+terminal+"}\n\n")
			}))
			defer upstream.Close()
			env := setupProxyTestEnv(t, []testChannel{{
				name: "http-terminal", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
			}}, map[int]string{0: upstream.URL})
			conn := dialResponsesWebsocket(t, env.engine)
			if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			request := map[string]any{
				"type": "response.create", "model": "gpt-test",
				"input": []any{map[string]any{"type": "message", "role": "user", "content": "hi"}},
			}
			if err := conn.WriteJSON(request); err != nil {
				t.Fatal(err)
			}
			_, item, err := conn.ReadMessage()
			if err != nil || gjson.GetBytes(item, "type").String() != "response.output_item.done" {
				t.Fatalf("first event = %s, err = %v", item, err)
			}
			_, rawTerminal, err := conn.ReadMessage()
			terminal := gjson.ParseBytes(rawTerminal)
			if err != nil || terminal.Get("type").String() != tc.wantType ||
				terminal.Get("response.status").String() != tc.status || terminal.Get("response.id").String() != "first" {
				t.Fatalf("terminal = %s, err = %v", rawTerminal, err)
			}
			if tc.status == "failed" {
				if terminal.Get("response.error.message").String() != "upstream detail" {
					t.Fatalf("missing upstream failure reason: %s", rawTerminal)
				}
			} else {
				if terminal.Get("response.output.0.content.0.text").String() != "partial" {
					t.Fatalf("missing completed output: %s", rawTerminal)
				}
				request["previous_response_id"] = "first"
			}
			if err := conn.WriteJSON(request); err != nil {
				t.Fatal(err)
			}
			_, next, err := conn.ReadMessage()
			if err != nil || gjson.GetBytes(next, "response.id").String() != "after" {
				t.Fatalf("next event (must not repeat terminal) = %s, err = %v", next, err)
			}
		})
	}
}

// TestResponsesWebsocketRejectsOrphanToolCallOutputOnInitialRequest locks down
// local rejection of a function_call_output whose call_id has no matching
// function_call anywhere in the same input array. Upstream would hard-reject
// this transcript with an HTTP 400, which classifier.go treats as a
// model-level failure — cooling down and retrying an unrelated channel for
// what is actually a malformed client request. Rejecting locally avoids that.
func TestResponsesWebsocketRejectsOrphanToolCallOutputOnInitialRequest(t *testing.T) {
	t.Parallel()
	var upstreamCalls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "orphan-tool-output-initial", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set orphan tool call output deadline: %v", err)
	}

	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{
			"type": "function_call_output", "call_id": "call-never-issued", "output": "42",
		}},
	}); err != nil {
		t.Fatalf("write orphan tool call output request: %v", err)
	}

	var event struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatalf("read orphan tool call output error: %v", err)
	}
	if event.Type != "error" || event.Error.Code != "invalid_request" {
		t.Fatalf("unexpected orphan tool call output error: %+v", event)
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("orphan tool call output reached upstream %d times", upstreamCalls.Load())
	}
}

// TestResponsesWebsocketRejectsOrphanToolCallOutputOnIncrementalTurn covers
// the merge path: a second turn's function_call_output references a call_id
// that was never issued in the first turn's request or response, so the
// merged transcript still contains an orphan output that must be rejected
// before it reaches upstream.
func TestResponsesWebsocketRejectsOrphanToolCallOutputOnIncrementalTurn(t *testing.T) {
	t.Parallel()
	var upstreamCalls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-plain","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\ndata: [DONE]\n\n")
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "orphan-tool-output-incremental", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set orphan tool output incremental deadline: %v", err)
	}

	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "hello"}},
	}); err != nil {
		t.Fatalf("write first plain turn: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")

	if err := conn.WriteJSON(map[string]any{
		"type": "response.append",
		"input": []any{map[string]any{
			"type": "function_call_output", "call_id": "call-never-issued", "output": "42",
		}},
	}); err != nil {
		t.Fatalf("write orphan tool call output continuation: %v", err)
	}

	var event struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatalf("read orphan tool call output continuation error: %v", err)
	}
	if event.Type != "error" || event.Error.Code != "invalid_request" {
		t.Fatalf("unexpected orphan tool call output continuation error: %+v", event)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("orphan tool call output continuation reached upstream; calls=%d", upstreamCalls.Load())
	}
}

func TestNativeCodexWebsocketReusesUpstreamConnection(t *testing.T) {
	t.Parallel()
	var handshakes atomic.Int32
	requests := make(chan map[string]any, 3)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || !websocket.IsWebSocketUpgrade(r) {
			t.Errorf("unexpected native upstream request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk-upstream" {
			t.Errorf("native upstream authorization=%q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("X-Api-Key") != "" {
			t.Errorf("native upstream X-Api-Key=%q, want empty", r.Header.Get("X-Api-Key"))
		}
		if got := r.Header.Get("OpenAI-Beta"); got != codexResponsesWebsocketBeta {
			t.Errorf("native upstream beta header=%q, want %q", got, codexResponsesWebsocketBeta)
		}
		if r.Header.Get("User-Agent") != codexUserAgent || r.Header.Get("Originator") != "codex-tui" {
			t.Errorf("native upstream identity headers=%v", r.Header)
		}
		for name, want := range map[string]string{
			"Conversation_id":                       "",
			"Session-Id":                            "ws-session",
			"Session_id":                            "",
			"Thread-Id":                             "worker-thread",
			"Version":                               codexVersion,
			"X-Client-Request-Id":                   "request-1",
			"X-Codex-Beta-Features":                 "feature-1",
			"X-Codex-Turn-Metadata":                 `{"turn_id":"turn-1"}`,
			"X-Codex-Turn-State":                    "turn-state-1",
			"X-Responsesapi-Include-Timing-Metrics": "true",
		} {
			if got := r.Header.Get(name); got != want {
				t.Errorf("native upstream %s=%q, want %q; headers=%v", name, got, want, r.Header)
			}
		}
		// responses-lite 在 WebSocket 上只走 client_metadata，握手不带 HTTP 头。
		for _, name := range []string{"Accept", "Content-Type", "X-Arbitrary-Client", "X-Forwarded-For", "X-Openai-Internal-Codex-Responses-Lite"} {
			if got := r.Header.Get(name); got != "" {
				t.Errorf("native upstream unexpected %s=%q; headers=%v", name, got, r.Header)
			}
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade native upstream: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		handshakes.Add(1)
		for turn := 1; turn <= 3; turn++ {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				t.Errorf("read native upstream request: %v", err)
				return
			}
			if got := topLevelModelValues(raw); !slices.Equal(got, []string{"gpt-test"}) {
				t.Errorf("native turn %d models=%v, want [gpt-test]", turn, got)
			}
			var request map[string]any
			if err := json.Unmarshal(raw, &request); err != nil {
				t.Errorf("decode native upstream request: %v", err)
				return
			}
			requests <- request
			responseID := fmt.Sprintf("resp-native-%d", turn)
			text := fmt.Sprintf("native-%d", turn)
			if err := conn.WriteJSON(map[string]any{
				"type": "response.output_text.delta", "delta": text,
			}); err != nil {
				t.Errorf("write native delta: %v", err)
				return
			}
			if err := conn.WriteJSON(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id": responseID,
					"output": []any{map[string]any{
						"type": "message", "role": "assistant",
						"content": []any{map[string]any{"type": "output_text", "text": text}},
					}},
					"usage": map[string]any{"input_tokens": 2, "output_tokens": 1, "total_tokens": 3},
				},
			}); err != nil {
				t.Errorf("write native completion: %v", err)
				return
			}
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "native-codex", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", apiKey: "sk-upstream", priority: 100,
	}}, map[int]string{0: upstream.URL})
	downstream := dialResponsesWebsocketWithTokenAndHeaders(
		t,
		env.engine,
		"test-api-key",
		http.Header{
			"Content-Type":                           []string{"text/plain"},
			"OpenAI-Beta":                            []string{"other-feature"},
			"Originator":                             []string{"client-attacker"},
			"Session-Id":                             []string{"ws-session"},
			"Thread-Id":                              []string{"worker-thread"},
			"User-Agent":                             []string{"client-attacker"},
			"Version":                                []string{"1.2.3"},
			"X-Arbitrary-Client":                     []string{"drop-me"},
			"X-Client-Request-Id":                    []string{"request-1"},
			"X-Codex-Beta-Features":                  []string{"feature-1"},
			"X-Codex-Turn-Metadata":                  []string{`{"turn_id":"turn-1"}`},
			"X-Codex-Turn-State":                     []string{"turn-state-1"},
			"X-Forwarded-For":                        []string{"203.0.113.10"},
			"X-Openai-Internal-Codex-Responses-Lite": []string{"true"},
			"X-ResponsesAPI-Include-Timing-Metrics":  []string{"true"},
		},
	)
	if err := downstream.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set downstream read deadline: %v", err)
	}

	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "parallel_tool_calls": true,
		"max_output_tokens": 128,
		"client_metadata": map[string]any{
			"ws_request_header_x_openai_internal_codex_responses_lite": "true",
		},
		"input": []any{map[string]any{"role": "user", "content": "one"}},
	}); err != nil {
		t.Fatalf("write first downstream turn: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "previous_response_id": "resp-native-1",
		"input": []any{map[string]any{"role": "user", "content": "two"}},
	}); err != nil {
		t.Fatalf("write second downstream turn: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")
	if err := downstream.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-test","model":"other","MODEL":"gpt-test","previous_response_id":"resp-native-2","input":[{"role":"user","content":"three"}]}`)); err != nil {
		t.Fatalf("write third downstream turn: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")

	if handshakes.Load() != 1 {
		t.Fatalf("native upstream handshakes=%d, want 1", handshakes.Load())
	}
	first := <-requests
	second := <-requests
	third := <-requests
	if input, _ := third["input"].([]any); third["previous_response_id"] != "resp-native-2" || len(input) != 1 {
		t.Fatalf("third native request=%#v, want an incremental turn", third)
	}
	if first["max_output_tokens"] != float64(128) {
		t.Fatalf("API key output token limit changed: %#v", first)
	}
	if first["type"] != "response.create" || second["type"] != "response.create" {
		t.Fatalf("native request types first=%#v second=%#v", first["type"], second["type"])
	}
	if parallel, ok := first["parallel_tool_calls"].(bool); !ok || parallel {
		t.Fatalf("responses-lite parallel_tool_calls=%#v, want false", first["parallel_tool_calls"])
	}
	secondInput, ok := second["input"].([]any)
	if !ok || len(secondInput) != 1 {
		t.Fatalf("native incremental input=%#v, want only the current turn", second["input"])
	}
	// 握手头上的 lite 信号转成每个请求的 client_metadata。
	secondMetadata, _ := second["client_metadata"].(map[string]any)
	if secondMetadata["ws_request_header_x_openai_internal_codex_responses_lite"] != "true" {
		t.Fatalf("native incremental client_metadata=%#v, want responses-lite key", second["client_metadata"])
	}
	if second["previous_response_id"] != "resp-native-1" {
		t.Fatalf("native previous_response_id=%#v, want resp-native-1", second["previous_response_id"])
	}
}

/**
 * @brief 验证原生 Codex WebSocket 的 OAuth 认证、身份、工具参数和用量上报。
 * @param t 当前测试上下文。
 */
func TestNativeCodexWebsocketUsesOAuthCredentialAndIdentityHeaders(t *testing.T) {
	t.Parallel()
	const clientUserAgent = "codex-tui/0.153.4 (Mac OS 26.6.2; arm64) Apple_Terminal/470.2 (codex-tui; 0.153.4)"
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	requestBody := make(chan map[string]any, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer at-ws" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("ChatGPT-Account-ID"); got != "account-ws" {
			t.Errorf("ChatGPT-Account-ID = %q", got)
		}
		if got := r.Header.Get("X-OpenAI-FedRAMP"); got != "true" {
			t.Errorf("X-OpenAI-FedRAMP = %q", got)
		}
		if r.Header.Get("User-Agent") != clientUserAgent || r.Header.Get("Originator") != "codex-tui" {
			t.Errorf("Codex identity headers = %v", r.Header)
		}
		if got := r.Header.Get("Version"); got != "" {
			t.Errorf("Version = %q, want absent like the client", got)
		}
		if got := r.Header.Get("X-Codex-Window-Id"); got != "" {
			t.Errorf("X-Codex-Window-Id = %q, want omitted from native WebSocket", got)
		}
		if r.Header.Get("Session-Id") == "" {
			t.Errorf("Codex Session-Id header is missing: %v", r.Header)
		}
		if r.Header.Get("Session_id") != "" || r.Header.Get("Conversation_id") != "" {
			t.Errorf("legacy session headers were generated: %v", r.Header)
		}
		if !strings.Contains(r.Header.Get("OpenAI-Beta"), "responses_websockets=") {
			t.Errorf("OpenAI-Beta = %q", r.Header.Get("OpenAI-Beta"))
		}
		conn, err := upgrader.Upgrade(w, r, http.Header{
			"X-Codex-Plan-Type":                   []string{"pro"},
			"X-Codex-Primary-Used-Percent":        []string{"25"},
			"X-Codex-Primary-Window-Minutes":      []string{"10080"},
			"X-Codex-Primary-Reset-After-Seconds": []string{"604800"},
		})
		if err != nil {
			t.Errorf("upgrade upstream websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		var request map[string]any
		if err := conn.ReadJSON(&request); err != nil {
			t.Errorf("read upstream request: %v", err)
			return
		}
		requestBody <- request
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-oauth-ws", "output": []any{},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
			},
		})
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "native-codex-oauth", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", authType: model.AuthTypeCodexOAuth,
		oauthCredential: codexProxyTestCredential(t, "at-ws", "rt-ws", "account-ws", true), priority: 100,
	}}, map[int]string{0: upstream.URL})
	downstream := dialResponsesWebsocketWithTokenAndHeaders(t, env.engine, "test-api-key", http.Header{
		"User-Agent":        {clientUserAgent},
		"Originator":        {"codex-tui"},
		"X-Codex-Window-Id": {"019a3c5e-7f21-7c3a-9b4d-2f6e8a1c0d11:0"},
	})
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"max_tokens": 8,
		"input":      []any{map[string]any{"role": "user", "content": "hello"}},
		"tools":      json.RawMessage(`[{"type":"function","name":"pick","parameters":{"type":"object","properties":{"options":{"type":"array","items":{"type":"string"},"uniqueItems":true}}}}]`),
	}); err != nil {
		t.Fatalf("write downstream request: %v", err)
	}
	completed := readWebsocketUntilType(t, downstream, "response.completed")
	response, _ := completed["response"].(map[string]any)
	if response["id"] != "resp-oauth-ws" {
		t.Fatalf("completed response = %#v", completed)
	}
	request := <-requestBody
	_, hasInstructions := request["instructions"]
	if request["max_output_tokens"] != float64(16) {
		t.Fatalf("upstream output token limit = %#v", request)
	}
	if _, exists := request["max_tokens"]; exists {
		t.Fatalf("legacy token limit reached upstream: %#v", request)
	}
	if request["stream"] != true || request["store"] != false || hasInstructions {
		t.Fatalf("upstream Codex request = %#v", request)
	}
	if _, exists := request["include"]; exists {
		t.Fatalf("upstream include = %#v", request["include"])
	}
	wantTools := []any{map[string]any{
		"type": "function", "name": "pick", "parameters": map[string]any{
			"type": "object", "properties": map[string]any{
				"options": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			},
		},
	}}
	if !reflect.DeepEqual(request["tools"], wantTools) {
		t.Fatalf("upstream tools = %#v, want %#v", request["tools"], wantTools)
	}
	configs, err := env.store.ListConfigs(context.Background())
	if err != nil || len(configs) != 1 {
		t.Fatalf("list persisted Codex WebSocket quota channel = (%#v, %v)", configs, err)
	}
	persistedCredential, err := codexauth.ParseCredential([]byte(configs[0].OAuthCredential))
	if err != nil || persistedCredential.PassiveUsage == nil || len(persistedCredential.PassiveUsage.Windows) != 1 ||
		persistedCredential.PassiveUsage.Windows[0].UsedPercent != 25 {
		t.Fatalf("persisted Codex WebSocket quota = (%#v, %v)", persistedCredential, err)
	}
}

func TestNativeCodexWebsocketScopesTurnStateToIssuingAccount(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	echoed := make(chan gjson.Result, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade upstream websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			_, payload, err := conn.ReadMessage()
			if err != nil {
				return
			}
			echoed <- gjson.GetBytes(payload, "client_metadata.x-codex-turn-state")
			_ = conn.WriteJSON(map[string]any{
				"type":    "codex.response.metadata",
				"headers": map[string]any{"x-codex-turn-state": "state-ws"},
			})
			_ = conn.WriteJSON(map[string]any{
				"type": "response.metadata",
				"headers": map[string]any{
					"x-codex-turn-state": "state-lower",
					"X-Codex-Turn-State": "state-upper",
					"X-CODEX-TURN-STATE": []any{[]any{"state-array"}, "state-ignored"},
				},
			})
			_ = conn.WriteJSON(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id": "resp-turn-state", "output": []any{},
					"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
				},
			})
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "native-codex-turn-state", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", authType: model.AuthTypeCodexOAuth,
		oauthCredential: codexProxyTestCredential(t, "at-turn-state", "rt-turn-state", "account-turn-state"), priority: 100,
	}}, map[int]string{0: upstream.URL})
	downstream := dialResponsesWebsocketWithTokenAndHeaders(t, env.engine, "test-api-key", nil)
	send := func(turnState string) gjson.Result {
		t.Helper()
		request := map[string]any{
			"type": "response.create", "model": "gpt-test",
			"input": []any{map[string]any{"role": "user", "content": "hello"}},
		}
		if turnState != "" {
			request["client_metadata"] = map[string]any{"x-codex-turn-state": turnState}
		}
		if err := downstream.WriteJSON(request); err != nil {
			t.Fatalf("write downstream request: %v", err)
		}
		readWebsocketUntilType(t, downstream, "response.completed")
		return <-echoed
	}

	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "hello"}},
	}); err != nil {
		t.Fatalf("write downstream request: %v", err)
	}
	metadata := readWebsocketUntilType(t, downstream, "codex.response.metadata")
	headers, _ := metadata["headers"].(map[string]any)
	tagged, _ := headers["x-codex-turn-state"].(string)
	if tagged == "state-ws" || !strings.HasSuffix(tagged, "state-ws") {
		t.Fatalf("relayed metadata turn-state = %q, want account-tagged state-ws", tagged)
	}
	metadata = readWebsocketUntilType(t, downstream, "response.metadata")
	headers, _ = metadata["headers"].(map[string]any)
	array, _ := headers["X-CODEX-TURN-STATE"].([]any)
	if len(array) != 2 {
		t.Fatalf("relayed metadata array = %#v, want two elements", array)
	}
	nested, _ := array[0].([]any)
	if len(nested) != 1 {
		t.Fatalf("relayed metadata nested array = %#v, want one element", nested)
	}
	for _, tc := range []struct {
		name  string
		value any
		want  string
	}{
		{name: "lowercase", value: headers["x-codex-turn-state"], want: "state-lower"},
		{name: "mixed case", value: headers["X-Codex-Turn-State"], want: "state-upper"},
		{name: "nested array first element", value: nested[0], want: "state-array"},
	} {
		value, _ := tc.value.(string)
		if !strings.HasPrefix(value, "ccl1.") || !strings.HasSuffix(value, "."+tc.want) {
			t.Errorf("%s turn-state = %q, want account-tagged %s", tc.name, value, tc.want)
		}
	}
	if array[1] != "state-ignored" {
		t.Errorf("non-first array value = %#v, want unchanged", array[1])
	}
	readWebsocketUntilType(t, downstream, "response.completed")
	if first := <-echoed; first.Exists() {
		t.Fatalf("first request echoed turn-state %q", first.String())
	}

	if got := send(tagged); got.String() != "state-ws" {
		t.Fatalf("issuing account received turn-state %q, want original state-ws", got.Raw)
	}
	upperTagged, _ := headers["X-Codex-Turn-State"].(string)
	if got := send(upperTagged); got.String() != "state-upper" {
		t.Fatalf("issuing account received mixed-case turn-state %q, want original state-upper", got.Raw)
	}
	arrayTagged, _ := nested[0].(string)
	if got := send(arrayTagged); got.String() != "state-array" {
		t.Fatalf("issuing account received array turn-state %q, want original state-array", got.Raw)
	}
	if got := send("ccl1.0123456789abcdef.state-other"); got.Exists() {
		t.Fatalf("other account's turn-state reached upstream as %q", got.Raw)
	}
	if got := send("untagged-state"); got.String() != "untagged-state" {
		t.Fatalf("untagged turn-state reached upstream as %q, want unchanged", got.Raw)
	}
}

// HTTP 客户端只从响应头取 turn-state；HTTP 续写重拨原生 WS 时，握手头里的令牌
// 必须经合成响应带标签回到 HTTP 响应头。
func TestHTTPResponsesTagsNativeCodexWebsocketHandshakeTurnState(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	completeTurn := func(conn *websocket.Conn, responseID string) {
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read %s request: %v", responseID, err)
			return
		}
		if err := conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": responseID, "output": []any{},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
			},
		}); err != nil {
			t.Errorf("write %s completion: %v", responseID, err)
		}
	}
	serveWebsocket := func(responseID string, handshakeHeader http.Header, handshakes *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !websocket.IsWebSocketUpgrade(r) {
				t.Errorf("%s upstream received HTTP request, want native websocket", responseID)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			conn, err := upgrader.Upgrade(w, r, handshakeHeader)
			if err != nil {
				t.Errorf("upgrade %s websocket: %v", responseID, err)
				return
			}
			defer func() { _ = conn.Close() }()
			handshakes.Add(1)
			completeTurn(conn, responseID)
			_, _, _ = conn.ReadMessage()
		}))
	}
	var firstHandshakes, secondHandshakes atomic.Int32
	first := serveWebsocket("resp-handshake-1", nil, &firstHandshakes)
	defer first.Close()
	second := serveWebsocket("resp-handshake-2", http.Header{"X-Codex-Turn-State": []string{"state-handshake"}}, &secondHandshakes)
	defer second.Close()

	env := setupProxyTestEnv(t, []testChannel{
		{name: "handshake-first", upstreamProtocol: "codex", websockets: true, models: "gpt-test", priority: 100},
		{
			name: "handshake-oauth", upstreamProtocol: "codex", websockets: true, models: "gpt-test", priority: 90,
			authType:        model.AuthTypeCodexOAuth,
			oauthCredential: codexProxyTestCredential(t, "at-handshake", "rt-handshake", "account-handshake"),
		},
	}, map[int]string{0: first.URL, 1: second.URL})

	downstream := dialResponsesWebsocketWithSessionID(t, env.engine, "handshake-turn-state")
	if err := downstream.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set handshake downstream deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "one"}},
	}); err != nil {
		t.Fatalf("write first handshake turn: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")
	_ = downstream.Close()

	// 停用首个渠道：HTTP 续写仍挂着已建立的上游 WS，但目标换成 OAuth 渠道，必须重拨。
	configs, err := env.store.ListConfigs(context.Background())
	if err != nil {
		t.Fatalf("list handshake channels: %v", err)
	}
	for _, cfg := range configs {
		if cfg.Name == "handshake-first" {
			cfg.Enabled = false
			if _, err := env.store.UpdateConfig(context.Background(), cfg.ID, cfg); err != nil {
				t.Fatalf("disable first handshake channel: %v", err)
			}
		}
	}
	env.server.InvalidateChannelListCache()

	response := doProxyRequest(t, env.engine, "/v1/responses", map[string]any{
		"model": "gpt-test", "stream": true, "previous_response_id": "resp-handshake-1",
		"input": []any{map[string]any{"role": "user", "content": "two"}},
	}, map[string]string{"Session-Id": "handshake-turn-state"})
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "resp-handshake-2") {
		t.Fatalf("HTTP continuation status=%d body=%s", response.Code, response.Body.String())
	}
	if firstHandshakes.Load() != 1 || secondHandshakes.Load() != 1 {
		t.Fatalf("handshakes first=%d second=%d, want 1/1", firstHandshakes.Load(), secondHandshakes.Load())
	}
	tagged := response.Header().Get("X-Codex-Turn-State")
	if !strings.HasPrefix(tagged, "ccl1.") || !strings.HasSuffix(tagged, ".state-handshake") {
		t.Fatalf("HTTP turn-state header = %q, want account-tagged state-handshake", tagged)
	}
}

func TestNativeCodexWebsocketWindowHeaderRules(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		action string
		want   []string
	}{
		{name: "default"},
		{name: "override", action: model.RuleActionOverride, want: []string{"configured-window:0"}},
		{name: "append", action: model.RuleActionAppend, want: []string{"configured-window:0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captured := make(chan http.Header, 1)
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				captured <- r.Header.Clone()
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = conn.Close() }()
				var request map[string]any
				if err := conn.ReadJSON(&request); err != nil {
					t.Error(err)
					return
				}
				if err := conn.WriteJSON(map[string]any{
					"type":     "response.completed",
					"response": map[string]any{"id": "resp-window", "output": []any{}},
				}); err != nil {
					t.Error(err)
				}
			}))
			defer upstream.Close()
			rules := []model.CustomHeaderRule{
				{Action: model.RuleActionAppend, Name: "X-Configured", Value: "once"},
				{Action: model.RuleActionRemove, Name: "X-Codex-Exclude-Stream-Fields"},
				{Action: model.RuleActionRemove, Name: "X-Codex-Beta-Features"},
			}
			if tc.action != "" {
				rules = append(rules, model.CustomHeaderRule{
					Action: tc.action, Name: "x-codex-window-id", Value: "configured-window:0",
				})
			}
			env := setupProxyTestEnv(t, []testChannel{{
				name: "window-headers", upstreamProtocol: "codex", websockets: true, models: "gpt-test",
				customRequestRules: &model.CustomRequestRules{Headers: rules},
			}}, map[int]string{0: upstream.URL})
			downstream := dialResponsesWebsocketWithTokenAndHeaders(t, env.engine, "test-api-key", http.Header{
				"X-Codex-Window-Id":             {"019a3c5e-7f21-7c3a-9b4d-2f6e8a1c0d11:0"},
				"X-Codex-Exclude":               {"first", " ", "second"},
				"X-Codex-Exclude-Stream-Fields": {"response.output"},
				"X-Codex-Beta-Features":         {"client-feature"},
			})
			if err := downstream.WriteJSON(map[string]any{
				"type": "response.create", "model": "gpt-test", "input": []any{},
			}); err != nil {
				t.Fatal(err)
			}
			readWebsocketUntilType(t, downstream, "response.completed")
			got := <-captured
			if !slices.Equal(got.Values("X-Codex-Window-Id"), tc.want) {
				t.Errorf("X-Codex-Window-Id = %v, want %v", got.Values("X-Codex-Window-Id"), tc.want)
			}
			if !slices.Equal(got.Values("X-Configured"), []string{"once"}) {
				t.Errorf("unrelated header rules applied more than once: %v", got.Values("X-Configured"))
			}
			if !slices.Equal(got.Values("X-Codex-Exclude"), []string{"first", "second"}) || len(got.Values("X-Codex-Exclude-Stream-Fields")) != 0 {
				t.Errorf("unexpected exclusion headers after applying channel rules: %v", got)
			}
			if got.Get("X-Codex-Beta-Features") != "" {
				t.Errorf("removed Codex beta header reached the WebSocket upstream: %v", got)
			}
		})
	}
}

func TestNativeCodexWebsocketUsageLimitCoolsWithoutReplay(t *testing.T) {
	t.Parallel()
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade usage-limit websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		handshakes.Add(1)
		_, _, err = conn.ReadMessage()
		if err != nil {
			t.Errorf("read usage-limit websocket: %v", err)
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"type": "error",
			"error": map[string]any{
				"type": "usage_limit_reached", "message": "The usage limit has been reached",
				"plan_type": "plus", "resets_in_seconds": 7260,
			},
			"status_code": http.StatusTooManyRequests,
		})
	}))
	defer upstream.Close()

	credential := strings.TrimSuffix(codexProxyTestCredential(t, "at-usage-limit-ws", "rt-usage-limit-ws", "account-usage-limit-ws"), "}") +
		`,"quota_overdraft":{"enabled":true}}`
	env := setupProxyTestEnv(t, []testChannel{{
		name: "native-codex-usage-limit", upstreamProtocol: "codex", websockets: true,
		models: "gpt-5.4-mini", authType: model.AuthTypeCodexOAuth,
		oauthCredential: credential, priority: 100,
	}}, map[int]string{0: upstream.URL})
	downstream := dialResponsesWebsocketAtPath(t, env.engine, "test-api-key", "/backend-api/codex/responses")
	if err := downstream.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set usage-limit websocket deadline: %v", err)
	}
	before := time.Now()
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-5.4-mini",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "fail"}},
	}); err != nil {
		t.Fatalf("write usage-limit websocket turn: %v", err)
	}
	var terminal map[string]any
	if err := downstream.ReadJSON(&terminal); err != nil {
		t.Fatalf("read usage-limit terminal event: %v", err)
	}
	errorObject, _ := terminal["error"].(map[string]any)
	if terminal["type"] != "error" || terminal["status_code"] != float64(http.StatusTooManyRequests) ||
		errorObject["type"] != "usage_limit_reached" {
		t.Fatalf("usage-limit terminal event=%#v", terminal)
	}
	if handshakes.Load() != 1 {
		t.Fatalf("usage-limit websocket handshakes=%d, want exactly 1", handshakes.Load())
	}
	configs, err := env.store.ListConfigs(context.Background())
	if err != nil || len(configs) != 1 {
		t.Fatalf("list usage-limit websocket config: configs=%d err=%v", len(configs), err)
	}
	cooldowns, err := env.store.GetAllModelCooldowns(context.Background())
	if err != nil {
		t.Fatalf("get usage-limit websocket cooldowns: %v", err)
	}
	duration := cooldowns[configs[0].ID]["gpt-5.4-mini"].Sub(before)
	if duration < 7250*time.Second || duration > 7270*time.Second {
		t.Fatalf("usage-limit websocket cooldown=%v, want about 7260s", duration)
	}
	entry := waitForProxyLog(t, env, "gpt-5.4-mini")
	if entry.StatusCode != http.StatusTooManyRequests ||
		!entry.UpstreamWebsocket {
		t.Fatalf("usage-limit websocket log=%#v", entry)
	}
}

func TestResponsesWebsocketReconnectResumesExplicitExecutionSession(t *testing.T) {
	t.Parallel()
	var handshakes atomic.Int32
	requests := make(chan map[string]any, 2)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade resumable websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		handshakes.Add(1)
		for turn := 1; turn <= 2; turn++ {
			var request map[string]any
			if err := conn.ReadJSON(&request); err != nil {
				t.Errorf("read resumable request %d: %v", turn, err)
				return
			}
			requests <- request
			if err := conn.WriteJSON(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id": fmt.Sprintf("resp-resume-%d", turn),
					"output": []any{map[string]any{
						"type": "message", "role": "assistant",
						"content": []any{map[string]any{"type": "output_text", "text": fmt.Sprintf("answer-%d", turn)}},
					}},
					"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
				},
			}); err != nil {
				t.Errorf("write resumable response %d: %v", turn, err)
				return
			}
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "resumable-native", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	first := dialResponsesWebsocketWithSessionID(t, env.engine, "resume-me")
	if err := first.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set first resumable deadline: %v", err)
	}
	if err := first.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "one"}},
	}); err != nil {
		t.Fatalf("write first resumable request: %v", err)
	}
	readWebsocketUntilType(t, first, "response.completed")
	_ = first.Close()

	second := dialResponsesWebsocketWithSessionID(t, env.engine, "resume-me")
	if err := second.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set second resumable deadline: %v", err)
	}
	if err := second.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"previous_response_id": "resp-resume-1",
		"input":                []any{map[string]any{"role": "user", "content": "two"}},
	}); err != nil {
		t.Fatalf("write second resumable request: %v", err)
	}
	readWebsocketUntilType(t, second, "response.completed")

	if handshakes.Load() != 1 {
		t.Fatalf("resumable upstream handshakes=%d, want 1", handshakes.Load())
	}
	<-requests
	continued := <-requests
	if continued["previous_response_id"] != "resp-resume-1" {
		t.Fatalf("reconnected request did not resume incrementally: %#v", continued)
	}
}

func TestNativeCodexWebsocketIgnoresUnapprovedHandshakeHeaderChanges(t *testing.T) {
	t.Parallel()
	organizations := make(chan string, 2)
	var handshakes atomic.Int32
	var responses atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Codex-Window-Id"); got != "" {
			t.Errorf("unapproved window header reached upstream: %q", got)
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade header-fingerprint websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		handshakes.Add(1)
		organizations <- r.Header.Get("OpenAI-Organization")
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			responseID := fmt.Sprintf("resp-header-%d", responses.Add(1))
			if err := conn.WriteJSON(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id": responseID, "output": []any{},
					"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
				},
			}); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "header-fingerprint", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	first := dialResponsesWebsocketWithTokenAndHeaders(t, env.engine, "test-api-key", http.Header{
		"Session-Id":          []string{"header-fingerprint"},
		"OpenAI-Organization": []string{"org-a"},
		"X-Codex-Window-Id":   []string{"window-a:0"},
	})
	if err := first.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "first"}},
	}); err != nil {
		t.Fatalf("write first header-fingerprint request: %v", err)
	}
	readWebsocketUntilType(t, first, "response.completed")
	if organization := <-organizations; organization != "" {
		t.Fatalf("first handshake organization=%q, want dropped", organization)
	}
	_ = first.Close()

	second := dialResponsesWebsocketWithTokenAndHeaders(t, env.engine, "test-api-key", http.Header{
		"Session-Id":          []string{"header-fingerprint"},
		"OpenAI-Organization": []string{"org-b"},
		"X-Codex-Window-Id":   []string{"window-b:0"},
	})
	if err := second.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "previous_response_id": "resp-header-1",
		"input": []any{map[string]any{"role": "user", "content": "second"}},
	}); err != nil {
		t.Fatalf("write second header-fingerprint request: %v", err)
	}
	readWebsocketUntilType(t, second, "response.completed")

	if handshakes.Load() != 1 {
		t.Fatalf("unapproved handshake header split upstream sessions: handshakes=%d", handshakes.Load())
	}
	select {
	case organization := <-organizations:
		t.Fatalf("unapproved header forced a second handshake with organization=%q", organization)
	default:
	}
}

func TestResponsesWebsocketCacheHintsDoNotShareTranscript(t *testing.T) {
	t.Parallel()
	type upstreamRequest struct {
		headers http.Header
		body    map[string]any
	}
	tests := []struct {
		name         string
		bodyHint     map[string]any
		extraHeaders http.Header
	}{
		{name: "no cache hint"},
		{
			name:     "shared prompt_cache_key",
			bodyHint: map[string]any{"prompt_cache_key": "shared-cache-bucket"},
		},
		{
			name:         "shared Session_id",
			bodyHint:     map[string]any{},
			extraHeaders: http.Header{"Session_id": []string{"shared-cache-session"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requests := make(chan upstreamRequest, 2)
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				turn := calls.Add(1)
				var request map[string]any
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Errorf("decode independent websocket request %d: %v", turn, err)
					return
				}
				requests <- upstreamRequest{headers: r.Header.Clone(), body: request}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-independent-%d\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"answer-%d\"}]}],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n", turn, turn)
			}))
			defer upstream.Close()

			inner := setupProxyTestEnv(t, []testChannel{{
				name: "inner-independent-websockets", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
			}}, map[int]string{0: upstream.URL})
			inner.server.client = upstream.Client()
			innerGateway := httptest.NewServer(inner.engine)
			defer innerGateway.Close()
			outer := setupProxyTestEnv(t, []testChannel{{
				name: "outer-independent-websockets", upstreamProtocol: "codex", websockets: true,
				models: "gpt-test", apiKey: "test-api-key", priority: 100,
			}}, map[int]string{0: innerGateway.URL})
			outer.server.client = innerGateway.Client()

			for _, prompt := range []string{"one", "independent two"} {
				downstream := dialResponsesWebsocketWithTokenAndHeaders(
					t,
					outer.engine,
					"test-api-key",
					tt.extraHeaders,
				)
				if err := downstream.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
					t.Fatalf("set independent websocket deadline: %v", err)
				}
				payload := map[string]any{
					"type": "response.create", "model": "gpt-test",
					"input": []any{map[string]any{"role": "user", "content": prompt}},
				}
				maps.Copy(payload, tt.bodyHint)
				if err := downstream.WriteJSON(payload); err != nil {
					t.Fatalf("write independent websocket request: %v", err)
				}
				readWebsocketUntilType(t, downstream, "response.completed")
				_ = downstream.Close()
			}

			first := <-requests
			second := <-requests
			for index, request := range []upstreamRequest{first, second} {
				if got := request.headers.Get("Session-Id"); got != "" {
					t.Errorf("independent websocket request %d acquired Session-Id=%q", index+1, got)
				}
				if got := request.headers.Get("Session_id"); got != "" {
					t.Errorf("independent websocket request %d forwarded legacy Session_id=%q", index+1, got)
				}
				for key, want := range tt.bodyHint {
					if got := request.body[key]; got != want {
						t.Errorf("independent websocket request %d %s=%#v, want %#v", index+1, key, got, want)
					}
				}
			}
			input, ok := second.body["input"].([]any)
			if !ok || len(input) != 1 {
				t.Fatalf("independent websocket request inherited transcript: %#v", second.body["input"])
			}
			message, ok := input[0].(map[string]any)
			if !ok || message["content"] != "independent two" {
				t.Fatalf("independent websocket input=%#v, want only second prompt", input)
			}
		})
	}
}

func TestResponsesWebsocketExecutionSessionExpires(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-expire\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
	}))
	env := setupProxyTestEnvWithSettings(t, []testChannel{{
		name: "expiring-session", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL}, map[string]string{
		responsesWebsocketSessionTTLSetting: "7",
	})
	first := dialResponsesWebsocketWithSessionID(t, env.engine, "expire-me")
	if err := first.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set expiring first deadline: %v", err)
	}
	if err := first.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "one"}},
	}); err != nil {
		t.Fatalf("write expiring first request: %v", err)
	}
	readWebsocketUntilType(t, first, "response.completed")
	_ = first.Close()
	waitForResponsesWebsocketAttachments(t, env.server.responsesExecutionSessions, 0)
	env.server.responsesExecutionSessions.cleanup(
		time.Now().Add(env.server.responsesExecutionSessions.sessionTTL() + time.Second),
	)

	second := dialResponsesWebsocketWithSessionID(t, env.engine, "expire-me")
	if err := second.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set expiring second deadline: %v", err)
	}
	if err := second.WriteJSON(map[string]any{
		"type":                 "response.create",
		"model":                "gpt-test",
		"previous_response_id": "resp-expire",
		"input":                []any{map[string]any{"role": "user", "content": "two"}},
	}); err != nil {
		t.Fatalf("write expired continuation: %v", err)
	}
	var event struct {
		Type   string                      `json:"type"`
		Status int                         `json:"status"`
		Error  responsesWebsocketTestError `json:"error"`
	}
	if err := second.ReadJSON(&event); err != nil {
		t.Fatalf("read expired continuation error: %v", err)
	}
	if event.Type != "error" || event.Status != http.StatusBadRequest ||
		event.Error.Type != "invalid_request_error" ||
		event.Error.Code != "previous_response_not_found" ||
		event.Error.Param != "previous_response_id" ||
		event.Error.Setting != responsesWebsocketSessionTTLSetting ||
		event.Error.SettingValue != 7 ||
		event.Error.Unit != "minutes" ||
		event.Error.Message != "previous_response_id is not available in this execution session. Resend the full conversation input without previous_response_id. Idle sessions are retained for 7 minutes by responses_ws_session_ttl_minutes." {
		t.Fatalf("expired continuation event=%+v", event)
	}
	if calls.Load() != 1 {
		t.Fatalf("expired continuation reached upstream; calls=%d", calls.Load())
	}
	if stats := env.server.responsesExecutionSessions.stats(); stats.TTLExpired != 1 || stats.PreviousResponseMisses != 1 {
		t.Fatalf("expired continuation metrics=%+v", stats)
	}
}

func TestResponsesWebsocketClosesDetachedUpstreamButKeepsTranscript(t *testing.T) {
	t.Parallel()
	upstreamClosed := make(chan struct{}, 1)
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade detached-transport websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		connection := handshakes.Add(1)
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read detached-transport request %d: %v", connection, err)
			return
		}
		if err := conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": fmt.Sprintf("resp-detached-%d", connection), "output": []any{},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
			},
		}); err != nil {
			t.Errorf("write detached-transport response %d: %v", connection, err)
			return
		}
		if connection == 1 {
			if _, _, err := conn.ReadMessage(); err != nil {
				upstreamClosed <- struct{}{}
			}
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "detached-transport", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	first := dialResponsesWebsocketWithSessionID(t, env.engine, "detached-transport")
	if err := first.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "first"}},
	}); err != nil {
		t.Fatalf("write detached-transport first turn: %v", err)
	}
	readWebsocketUntilType(t, first, "response.completed")
	_ = first.Close()

	deadline := time.Now().Add(time.Second)
	for env.server.responsesExecutionSessions.stats().ActiveAttachments != 0 {
		if time.Now().After(deadline) {
			t.Fatal("downstream attachment was not released")
		}
		time.Sleep(time.Millisecond)
	}
	env.server.responsesExecutionSessions.cleanup(time.Now().Add(5*time.Minute + time.Second))
	select {
	case <-upstreamClosed:
	case <-time.After(time.Second):
		t.Fatal("detached upstream websocket was not closed")
	}

	second := dialResponsesWebsocketWithSessionID(t, env.engine, "detached-transport")
	if err := second.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "previous_response_id": "resp-detached-1",
		"input": []any{map[string]any{"role": "user", "content": "second"}},
	}); err != nil {
		t.Fatalf("write detached-transport continuation: %v", err)
	}
	readWebsocketUntilType(t, second, "response.completed")
	if handshakes.Load() != 2 {
		t.Fatalf("detached transport handshakes=%d, want 2", handshakes.Load())
	}
}

func TestResponsesWebsocketExecutionSessionIsolatedByAuthSubject(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-private\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "isolated-session", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	injectAPIToken(env.server.authService, "other-api-key", 0, 2)
	first := dialResponsesWebsocketWithTokenAndSessionID(t, env.engine, "test-api-key", "shared-name")
	if err := first.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set isolated first deadline: %v", err)
	}
	if err := first.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "private"}},
	}); err != nil {
		t.Fatalf("write isolated first request: %v", err)
	}
	readWebsocketUntilType(t, first, "response.completed")

	second := dialResponsesWebsocketWithTokenAndSessionID(t, env.engine, "other-api-key", "shared-name")
	if err := second.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set isolated second deadline: %v", err)
	}
	if err := second.WriteJSON(map[string]any{
		"type":                 "response.append",
		"previous_response_id": "resp-private",
		"input":                []any{map[string]any{"role": "user", "content": "steal"}},
	}); err != nil {
		t.Fatalf("write cross-subject continuation: %v", err)
	}
	var event map[string]any
	if err := second.ReadJSON(&event); err != nil {
		t.Fatalf("read cross-subject rejection: %v", err)
	}
	if event["type"] != "error" {
		t.Fatalf("cross-subject session was shared: %#v", event)
	}
	if calls.Load() != 1 {
		t.Fatalf("cross-subject continuation reached upstream; calls=%d", calls.Load())
	}
}

func TestResponsesWebsocketThreadIsolationPreservesParentContinuation(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	requests := make(chan []byte, 3)
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turn := calls.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read thread-isolation upstream request: %v", err)
			return
		}
		requests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(
			w,
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-thread-%d\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"answer-%d\"}]}],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n",
			turn,
			turn,
		)
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "thread-isolation", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})

	parentHeaders := http.Header{
		"Session-Id": {"shared-session"},
		"Thread-Id":  {"parent-thread"},
	}
	parent := dialResponsesWebsocketWithTokenAndHeaders(t, env.engine, "test-api-key", parentHeaders)
	if err := parent.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "parent-one"}},
	}); err != nil {
		t.Fatalf("write parent thread first turn: %v", err)
	}
	readWebsocketUntilType(t, parent, "response.completed")
	_ = parent.Close()

	child := dialResponsesWebsocketWithTokenAndHeaders(t, env.engine, "test-api-key", http.Header{
		"Session-Id": {"shared-session"},
		"Thread-Id":  {"child-thread"},
	})
	if err := child.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "developer", "content": "child-prewarm"}},
	}); err != nil {
		t.Fatalf("write child thread first turn: %v", err)
	}
	readWebsocketUntilType(t, child, "response.completed")

	parent = dialResponsesWebsocketWithTokenAndHeaders(t, env.engine, "test-api-key", parentHeaders)
	if err := parent.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"previous_response_id": "resp-thread-1",
		"input":                []any{map[string]any{"role": "user", "content": "parent-two"}},
	}); err != nil {
		t.Fatalf("write parent continuation after child turn: %v", err)
	}
	readWebsocketUntilType(t, parent, "response.completed")

	if got := calls.Load(); got != 3 {
		t.Fatalf("thread-isolated upstream calls=%d, want 3", got)
	}
	<-requests
	childRequest := <-requests
	if input := gjson.GetBytes(childRequest, "input"); !input.IsArray() || len(input.Array()) != 1 ||
		input.Array()[0].Get("content").String() != "child-prewarm" {
		t.Fatalf("child thread inherited parent transcript: %s", childRequest)
	}
	parentContinuation := <-requests
	if input := gjson.GetBytes(parentContinuation, "input"); !input.IsArray() || len(input.Array()) != 3 {
		t.Fatalf("parent thread continuation lost its transcript: %s", parentContinuation)
	}
}

func TestHTTPResponsesWithoutExistingUpstreamWebsocketUsesHTTP(t *testing.T) {
	t.Parallel()
	var websocketCalls atomic.Int32
	var httpCalls atomic.Int32
	requests := make(chan map[string]any, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			websocketCalls.Add(1)
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		turn := httpCalls.Add(1)
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode HTTP upstream request %d: %v", turn, err)
			return
		}
		requests <- request
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-http-%d\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n", turn)
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "http-native", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	env.server.client = upstream.Client()
	headers := map[string]string{"Session-Id": "native-http-session"}
	first := doProxyRequest(t, env.engine, "/v1/responses", map[string]any{
		"model": "gpt-test", "stream": true, "prompt_cache_key": "http-resume",
		"input": []any{map[string]any{"role": "user", "content": "one"}},
	}, headers)
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "response.completed") {
		t.Fatalf("first HTTP response status=%d body=%s", first.Code, first.Body.String())
	}
	second := doProxyRequest(t, env.engine, "/v1/responses", map[string]any{
		"model": "gpt-test", "stream": true, "prompt_cache_key": "http-resume",
		"previous_response_id": "resp-http-1",
		"input":                []any{map[string]any{"role": "user", "content": "two"}},
	}, headers)
	if second.Code != http.StatusOK || !strings.Contains(second.Body.String(), "response.completed") {
		t.Fatalf("second HTTP response status=%d body=%s", second.Code, second.Body.String())
	}
	if websocketCalls.Load() != 0 || httpCalls.Load() != 2 {
		t.Fatalf("HTTP downstream calls websocket=%d http=%d, want 0/2", websocketCalls.Load(), httpCalls.Load())
	}
	<-requests
	continued := <-requests
	if continued["previous_response_id"] != "resp-http-1" {
		t.Fatalf("HTTP continuation changed upstream previous_response_id: %#v", continued)
	}
}

func TestHTTPResponsesTranslatedContinuationReplaysConversation(t *testing.T) {
	t.Parallel()
	for _, toolCall := range []bool{false, true} {
		t.Run(fmt.Sprintf("tool_call=%v", toolCall), func(t *testing.T) {
			requests := make(chan []byte, 2)
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				requests <- body
				w.Header().Set("Content-Type", "text/event-stream")
				delta := `{"role":"assistant","content":"first reply"}`
				finishReason := "stop"
				if toolCall {
					delta = `{"role":"assistant","tool_calls":[{"index":0,"id":"call_first","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]}`
					finishReason = "tool_calls"
				}
				_, _ = fmt.Fprintf(w, "data: {\"id\":\"chat-first\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":null}]}\n\ndata: {\"id\":\"chat-first\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n", delta, finishReason)
			}))
			defer upstream.Close()
			env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "translated", upstreamProtocol: "openai", models: "gpt-test"}}, map[int]string{0: upstream.URL}, map[string]string{"debug_log_enabled": "true"})
			headers := map[string]string{"Session-Id": "translated-http-session"}
			tools := []any{map[string]any{"type": "function", "name": "get_weather", "parameters": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}}}}
			var firstInput any = "original task"
			if toolCall {
				firstInput = []any{map[string]any{"role": "user", "content": "original task"}}
			}
			first := doProxyRequest(t, env.engine, "/v1/responses", map[string]any{
				"model": "gpt-test", "stream": true, "tools": tools,
				"input": firstInput,
			}, headers)
			parser := newSSEUsageParser("codex")
			if err := parser.Feed(first.Body.Bytes()); err != nil {
				t.Fatal(err)
			}
			turn, ok := parser.GetResponsesTurnResult()
			if first.Code != http.StatusOK || !ok || turn.completedResponseID == "" {
				t.Fatalf("first response status=%d body=%s", first.Code, first.Body.String())
			}
			var nextInput any = "follow up"
			if toolCall {
				nextInput = []any{map[string]any{"type": "function_call_output", "call_id": "call_first", "output": "sunny"}}
			}
			second := doProxyRequest(t, env.engine, "/v1/responses", map[string]any{
				"model": "gpt-test", "stream": true, "tools": tools,
				"previous_response_id": turn.completedResponseID, "input": nextInput,
			}, headers)
			if second.Code != http.StatusOK {
				t.Fatalf("second response status=%d body=%s", second.Code, second.Body.String())
			}
			<-requests
			body := <-requests
			messages := gjson.GetBytes(body, "messages").Array()
			if len(messages) != 3 || messages[0].Get("role").String() != "user" || messages[0].Get("content").String() != "original task" || messages[1].Get("role").String() != "assistant" {
				t.Fatalf("continued request lost conversation: %s", body)
			}
			if toolCall {
				if messages[1].Get("tool_calls.0.id").String() != "call_first" || messages[1].Get("tool_calls.0.function.arguments").String() != `{"city":"Paris"}` || messages[2].Get("role").String() != "tool" || messages[2].Get("tool_call_id").String() != "call_first" || messages[2].Get("content").String() != "sunny" {
					t.Fatalf("continued request lost tool pairing: %s", body)
				}
			} else if messages[1].Get("content.0.text").String() != "first reply" || messages[2].Get("content").String() != "follow up" {
				t.Fatalf("continued request lost text history: %s", body)
			}
			// 请求页展示客户端增量体；完整会话体另存，供合并视图还原整段对话。
			var continuedDebug *model.DebugLogEntry
			for _, entry := range waitForProxyLogs(t, env, 2) {
				debug, err := env.store.GetDebugLogByLogID(context.Background(), entry.ID)
				if err != nil || debug == nil {
					t.Fatalf("debug log %d missing: %v", entry.ID, err)
				}
				if gjson.GetBytes(debug.OriginalReqBody, "previous_response_id").Exists() {
					continuedDebug = debug
				}
			}
			if continuedDebug == nil {
				t.Fatal("continued turn debug log missing")
			}
			if got := gjson.GetBytes(continuedDebug.SessionReqBody, "input.#").Int(); got != 3 {
				t.Fatalf("debug session request input items=%d, want 3: %s", got, continuedDebug.SessionReqBody)
			}
		})
	}
}

/**
 * @brief 验证原生 Codex WebSocket 续接轮次的调试日志另存完整会话请求体
 * @param t 当前测试上下文
 */
func TestNativeCodexWebsocketDebugLogKeepsSessionTranscript(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade native upstream: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		for turn := 1; turn <= 2; turn++ {
			var request map[string]any
			if err := conn.ReadJSON(&request); err != nil {
				t.Errorf("read native upstream request: %v", err)
				return
			}
			text := fmt.Sprintf("native-%d", turn)
			if err := conn.WriteJSON(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id": fmt.Sprintf("resp-native-%d", turn),
					"output": []any{map[string]any{
						"type": "message", "role": "assistant",
						"content": []any{map[string]any{"type": "output_text", "text": text}},
					}},
					"usage": map[string]any{"input_tokens": 2, "output_tokens": 1, "total_tokens": 3},
				},
			}); err != nil {
				t.Errorf("write native completion: %v", err)
				return
			}
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnvWithSettings(t, []testChannel{{
		name: "native-codex", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", apiKey: "sk-upstream", priority: 100,
	}}, map[int]string{0: upstream.URL}, map[string]string{"debug_log_enabled": "true"})
	downstream := dialResponsesWebsocketWithTokenAndHeaders(t, env.engine, "test-api-key",
		http.Header{"Session-Id": []string{"debug-session"}})
	if err := downstream.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set downstream read deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "one"}},
	}); err != nil {
		t.Fatalf("write first downstream turn: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "previous_response_id": "resp-native-1",
		"input": []any{map[string]any{"role": "user", "content": "two"}},
	}); err != nil {
		t.Fatalf("write second downstream turn: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")

	sessionItems := map[int64]int64{}
	for _, entry := range waitForProxyLogs(t, env, 2) {
		debug, err := env.store.GetDebugLogByLogID(context.Background(), entry.ID)
		if err != nil || debug == nil {
			t.Fatalf("debug log %d missing: %v", entry.ID, err)
		}
		if got := gjson.GetBytes(debug.ReqBody, "input.#").Int(); got != 1 {
			t.Fatalf("debug req body input items=%d, want the sent increment only: %s", got, debug.ReqBody)
		}
		sessionItems[gjson.GetBytes(debug.SessionReqBody, "input.#").Int()]++
	}
	// 首轮上送体已是完整对话，不重复保存；续接轮次保存 one + native-1 + two。
	if sessionItems[0] != 1 || sessionItems[3] != 1 {
		t.Fatalf("debug session request input item counts=%v, want one empty and one with 3 items", sessionItems)
	}
}

func TestHTTPResponsesTranslatedUnknownPreviousIDFailsBeforeUpstream(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer upstream.Close()
	env := setupProxyTestEnv(t, []testChannel{{name: "translated", upstreamProtocol: "openai", models: "gpt-test"}}, map[int]string{0: upstream.URL})
	for _, headers := range []map[string]string{nil, {"Session-Id": "unknown-history"}} {
		response := doProxyRequest(t, env.engine, "/v1/responses", map[string]any{
			"model": "gpt-test", "stream": true, "previous_response_id": "resp-unknown",
			"input": []any{map[string]any{"role": "user", "content": "continue"}},
		}, headers)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "resend the full conversation") {
			t.Fatalf("unknown response status=%d body=%s", response.Code, response.Body.String())
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("unknown transcript reached upstream %d times", calls.Load())
	}
}

func TestHTTPResponsesTranslatedIncompleteFinishesBeforeUpstreamEOF(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-first\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":1}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	env := setupProxyTestEnv(t, []testChannel{{name: "translated-incomplete", upstreamProtocol: "anthropic", models: "claude-test"}}, map[int]string{0: upstream.URL})
	done := make(chan struct{})
	go func() {
		defer close(done)
		response := doProxyRequest(t, env.engine, "/v1/responses", map[string]any{
			"model": "claude-test", "stream": true, "input": []any{map[string]any{"role": "user", "content": "hi"}},
		}, map[string]string{"X-Timeout-Ms": "5000"})
		parser := newSSEUsageParser("codex")
		if err := parser.Feed(response.Body.Bytes()); err != nil {
			t.Error(err)
		}
		turn, ok := parser.GetResponsesTurnResult()
		if response.Code != http.StatusOK || !ok || turn.completedResponseID == "" || len(gjson.ParseBytes(turn.completedOutput).Array()) == 0 || !slices.Contains(parseCodexResponseEventTypes(t, response.Body.String()), "response.incomplete") {
			t.Errorf("incomplete terminal lost: status=%d body=%s", response.Code, response.Body.String())
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("translated incomplete response waited for upstream EOF")
		<-done
	}
}

func TestHTTPResponsesCacheHintsDoNotSerializeIndependentRequests(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		body       map[string]any
		headerName string
		header     string
	}{
		{
			name: "shared prompt_cache_key",
			body: map[string]any{"prompt_cache_key": "shared-cache-bucket"},
		},
		{
			name:       "shared Session_id",
			body:       map[string]any{},
			headerName: "Session_id",
			header:     "shared-cache-session",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			arrived := make(chan struct{}, 2)
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseUpstream := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(releaseUpstream)

			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				arrived <- struct{}{}
				<-release
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-done\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
			}))
			defer upstream.Close()

			env := setupProxyTestEnv(t, []testChannel{{
				name: "parallel-http", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
			}}, map[int]string{0: upstream.URL})
			env.server.client = upstream.Client()

			responses := make(chan *httptest.ResponseRecorder, 2)
			for index := range 2 {
				payload := map[string]any{
					"model": "gpt-test", "stream": true,
					"input": []any{map[string]any{"role": "user", "content": fmt.Sprintf("request-%d", index)}},
				}
				maps.Copy(payload, tt.body)
				body, err := json.Marshal(payload)
				if err != nil {
					t.Fatalf("marshal request %d: %v", index, err)
				}
				req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer test-api-key")
				if tt.headerName != "" {
					req.Header.Set(tt.headerName, tt.header)
				}
				recorder := httptest.NewRecorder()
				go func() {
					env.engine.ServeHTTP(recorder, req)
					responses <- recorder
				}()
			}

			arrivals := 0
			timer := time.NewTimer(time.Second)
			for arrivals < 2 {
				select {
				case <-arrived:
					arrivals++
				case <-timer.C:
					releaseUpstream()
					for range 2 {
						select {
						case <-responses:
						case <-time.After(2 * time.Second):
						}
					}
					t.Fatalf("upstream arrivals before release=%d, want 2; requests were serialized", arrivals)
				}
			}
			if !timer.Stop() {
				<-timer.C
			}
			releaseUpstream()

			for range 2 {
				select {
				case recorder := <-responses:
					if recorder.Code != http.StatusOK {
						t.Fatalf("HTTP response status=%d body=%s", recorder.Code, recorder.Body.String())
					}
				case <-time.After(2 * time.Second):
					t.Fatal("parallel HTTP response did not finish")
				}
			}
		})
	}
}

func TestCodexHTTPGatewayChainPreservesThreadConcurrency(t *testing.T) {
	t.Parallel()
	type executionIdentity struct {
		sessionID string
		threadID  string
	}

	arrived := make(chan executionIdentity, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseUpstream := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseUpstream)

	finalUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- executionIdentity{
			sessionID: r.Header.Get("Session-Id"),
			threadID:  r.Header.Get("Thread-Id"),
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-done\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
	}))
	defer finalUpstream.Close()

	inner := setupProxyTestEnv(t, []testChannel{{
		name: "inner-codex", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: finalUpstream.URL})
	inner.server.client = finalUpstream.Client()
	innerGateway := httptest.NewServer(inner.engine)
	defer innerGateway.Close()

	outer := setupProxyTestEnv(t, []testChannel{{
		name: "outer-codex", upstreamProtocol: "codex", models: "gpt-test",
		apiKey: "test-api-key", priority: 100,
	}}, map[int]string{0: innerGateway.URL})
	outer.server.client = innerGateway.Client()

	responses := make(chan *httptest.ResponseRecorder, 2)
	for _, threadID := range []string{"parent-thread", "child-thread"} {
		body, err := json.Marshal(map[string]any{
			"model": "gpt-test", "stream": true,
			"input": []any{map[string]any{"role": "user", "content": threadID}},
		})
		if err != nil {
			t.Fatalf("marshal %s request: %v", threadID, err)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-api-key")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Session-Id", "shared-session")
		req.Header.Set("Thread-Id", threadID)
		recorder := httptest.NewRecorder()
		go func() {
			outer.engine.ServeHTTP(recorder, req)
			responses <- recorder
		}()
	}

	identities := make(map[string]string, 2)
	serialized := false
	timer := time.NewTimer(time.Second)
	for len(identities) < 2 && !serialized {
		select {
		case identity := <-arrived:
			identities[identity.threadID] = identity.sessionID
		case <-timer.C:
			serialized = true
		}
	}
	if !serialized && !timer.Stop() {
		<-timer.C
	}
	releaseUpstream()

	for range 2 {
		select {
		case recorder := <-responses:
			if recorder.Code != http.StatusOK {
				t.Fatalf("gateway-chain response status=%d body=%s", recorder.Code, recorder.Body.String())
			}
		case <-time.After(2 * time.Second):
			t.Fatal("gateway-chain HTTP response did not finish")
		}
	}
	if serialized {
		t.Fatalf("final upstream arrivals before release=%d, want 2; inner gateway serialized distinct threads", len(identities))
	}
	for _, threadID := range []string{"parent-thread", "child-thread"} {
		if got := identities[threadID]; got != "shared-session" {
			t.Errorf("final upstream identity for %s: Session-Id=%q", threadID, got)
		}
	}
}

func TestHTTPResponsesReportsActiveUpstreamLifecycle(t *testing.T) {
	t.Parallel()
	requestArrived := make(chan struct{})
	allowResponse := make(chan struct{}, 1)
	responseFlushed := make(chan struct{})
	finishResponse := make(chan struct{}, 1)
	defer func() {
		select {
		case allowResponse <- struct{}{}:
		default:
		}
		select {
		case finishResponse <- struct{}{}:
		default:
		}
	}()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(requestArrived)
		<-allowResponse
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n")
		w.(http.Flusher).Flush()
		close(responseFlushed)
		<-finishResponse
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-done\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "active-upstream", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	env.server.client = upstream.Client()

	body, err := json.Marshal(map[string]any{
		"model": "gpt-test", "stream": true,
		"input": []any{map[string]any{"role": "user", "content": "hello"}},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer test-api-key")
	recorder := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		env.engine.ServeHTTP(recorder, req)
		close(done)
	}()

	select {
	case <-requestArrived:
	case <-time.After(time.Second):
		t.Fatal("request did not reach upstream")
	}
	active := env.server.activeRequests.List()
	if len(active) != 1 {
		t.Fatalf("active upstream requests=%d, want 1", len(active))
	}
	if active[0].UpstreamStatus != activeRequestStatusRequesting {
		t.Fatalf("upstream status before response=%q, want %q", active[0].UpstreamStatus, activeRequestStatusRequesting)
	}
	if active[0].ChannelName != "active-upstream" || active[0].BaseURL != upstream.URL {
		t.Fatalf("active upstream route=%+v", active[0])
	}

	allowResponse <- struct{}{}
	select {
	case <-responseFlushed:
	case <-time.After(time.Second):
		t.Fatal("upstream response was not flushed")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		active = env.server.activeRequests.List()
		if len(active) == 1 && active[0].UpstreamStatus == activeRequestStatusReceiving && active[0].BytesReceived > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if len(active) != 1 || active[0].UpstreamStatus != activeRequestStatusReceiving || active[0].BytesReceived == 0 {
		t.Fatalf("active upstream did not enter receiving state: %+v", active)
	}

	finishResponse <- struct{}{}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP response did not finish")
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("HTTP response status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestResponsesExecutionSessionSwitchesFromDownstreamWebsocketToHTTP(t *testing.T) {
	t.Parallel()
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade cross-transport websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		handshakes.Add(1)
		for turn := 1; turn <= 2; turn++ {
			var request map[string]any
			if err := conn.ReadJSON(&request); err != nil {
				t.Errorf("read cross-transport request %d: %v", turn, err)
				return
			}
			if turn == 2 && request["previous_response_id"] != "resp-cross-1" {
				t.Errorf("cross-transport continuation=%#v", request)
			}
			_ = conn.WriteJSON(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id": fmt.Sprintf("resp-cross-%d", turn), "output": []any{},
					"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
				},
			})
		}
	}))
	defer upstream.Close()
	env := setupProxyTestEnv(t, []testChannel{{
		name: "cross-transport", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	downstreamWS := dialResponsesWebsocketWithSessionID(t, env.engine, "cross-mode")
	if err := downstreamWS.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set cross-transport WS deadline: %v", err)
	}
	if err := downstreamWS.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "prompt_cache_key": "cross-mode",
		"input": []any{map[string]any{"role": "user", "content": "one"}},
	}); err != nil {
		t.Fatalf("write cross-transport WS request: %v", err)
	}
	readWebsocketUntilType(t, downstreamWS, "response.completed")
	_ = downstreamWS.Close()

	downstreamHTTP := doProxyRequest(t, env.engine, "/v1/responses", map[string]any{
		"model": "gpt-test", "stream": true,
		"previous_response_id": "resp-cross-1",
		"input":                []any{map[string]any{"role": "user", "content": "two"}},
	}, map[string]string{"Session-Id": "cross-mode"})
	if downstreamHTTP.Code != http.StatusOK || !strings.Contains(downstreamHTTP.Body.String(), "resp-cross-2") {
		t.Fatalf("cross-transport HTTP status=%d body=%s", downstreamHTTP.Code, downstreamHTTP.Body.String())
	}
	if handshakes.Load() != 1 {
		t.Fatalf("cross-transport handshakes=%d, want 1", handshakes.Load())
	}
}

func TestHTTPResponsesUnknownPreviousIDStaysOnHTTP(t *testing.T) {
	t.Parallel()
	var websocketCalls atomic.Int32
	var httpCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			websocketCalls.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		httpCalls.Add(1)
		body, _ := io.ReadAll(r.Body)
		if got := gjson.GetBytes(body, "previous_response_id").String(); got != "resp-owned-by-upstream" {
			t.Errorf("HTTP fallback previous_response_id=%q", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-http\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
	}))
	defer upstream.Close()
	env := setupProxyTestEnv(t, []testChannel{{
		name: "unknown-previous", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	env.server.client = upstream.Client()
	response := doProxyRequest(t, env.engine, "/v1/responses", map[string]any{
		"model": "gpt-test", "stream": true, "prompt_cache_key": "unknown-local-session",
		"previous_response_id": "resp-owned-by-upstream",
		"input":                []any{map[string]any{"role": "user", "content": "continue"}},
	}, nil)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "response.completed") {
		t.Fatalf("unknown previous response status=%d body=%s", response.Code, response.Body.String())
	}
	if websocketCalls.Load() != 0 || httpCalls.Load() != 1 {
		t.Fatalf("unknown previous calls websocket=%d http=%d, want 0/1", websocketCalls.Load(), httpCalls.Load())
	}
}

func TestHTTPResponsesWithoutPreviousIDReplacesSessionTranscript(t *testing.T) {
	t.Parallel()
	var websocketCalls atomic.Int32
	var httpCalls atomic.Int32
	requests := make(chan map[string]any, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			websocketCalls.Add(1)
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		turn := httpCalls.Add(1)
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode replacement HTTP request %d: %v", turn, err)
			return
		}
		requests <- request
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-replace-%d\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n", turn)
	}))
	defer upstream.Close()
	env := setupProxyTestEnv(t, []testChannel{{
		name: "replacement-native", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	env.server.client = upstream.Client()
	for _, prompt := range []string{"one", "independent two"} {
		response := doProxyRequest(t, env.engine, "/v1/responses", map[string]any{
			"model": "gpt-test", "stream": true, "prompt_cache_key": "reused-cache-bucket",
			"input": []any{map[string]any{"role": "user", "content": prompt}},
		}, nil)
		if response.Code != http.StatusOK {
			t.Fatalf("replacement HTTP response status=%d body=%s", response.Code, response.Body.String())
		}
	}
	if websocketCalls.Load() != 0 || httpCalls.Load() != 2 {
		t.Fatalf("replacement calls websocket=%d http=%d, want 0/2", websocketCalls.Load(), httpCalls.Load())
	}
	<-requests
	second := <-requests
	if _, exists := second["previous_response_id"]; exists {
		t.Fatalf("independent HTTP request gained previous_response_id: %#v", second)
	}
	input, ok := second["input"].([]any)
	if !ok || len(input) != 1 {
		t.Fatalf("independent HTTP request merged transcript: %#v", second["input"])
	}
}

func TestResponsesWebsocketClosesNativeConnectionWhenTransportSwitchesToHTTP(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstreamClosed := make(chan struct{}, 1)
	httpBodies := make(chan []byte, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Errorf("upgrade transport-switch websocket: %v", err)
				return
			}
			defer func() { _ = conn.Close() }()
			if _, _, err := conn.ReadMessage(); err != nil {
				t.Errorf("read transport-switch websocket request: %v", err)
				return
			}
			if err := conn.WriteJSON(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id": "resp-ws-before-switch", "output": []any{map[string]any{
						"type": "message", "role": "assistant", "content": "first",
					}},
					"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
				},
			}); err != nil {
				t.Errorf("write transport-switch websocket response: %v", err)
				return
			}
			if _, _, err := conn.ReadMessage(); err != nil {
				upstreamClosed <- struct{}{}
			}
			return
		}
		body, _ := io.ReadAll(r.Body)
		httpBodies <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-http-after-switch","output":[],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`+"\n\n")
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "transport-switch", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	env.server.client = upstream.Client()
	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set transport-switch deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "first"}},
	}); err != nil {
		t.Fatalf("write native turn before transport switch: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")

	configs, err := env.store.ListConfigs(context.Background())
	if err != nil || len(configs) != 1 {
		t.Fatalf("list transport-switch channel: configs=%d err=%v", len(configs), err)
	}
	configs[0].Websockets = false
	if _, err := env.store.UpdateConfig(context.Background(), configs[0].ID, configs[0]); err != nil {
		t.Fatalf("disable websocket transport: %v", err)
	}
	env.server.InvalidateChannelListCache()

	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "previous_response_id": "resp-ws-before-switch",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "second"}},
	}); err != nil {
		t.Fatalf("write HTTP turn after transport switch: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")
	select {
	case <-upstreamClosed:
	case <-time.After(time.Second):
		t.Fatal("native upstream connection remained open after switching to HTTP")
	}
	body := <-httpBodies
	if gjson.GetBytes(body, "previous_response_id").Exists() || len(gjson.GetBytes(body, "input").Array()) != 3 {
		t.Fatalf("HTTP transport did not receive full transcript replay: %s", body)
	}
}

func TestNativeCodexWebsocketPinsChannelKeyAndURLAcrossTurns(t *testing.T) {
	t.Parallel()
	authorizations := make(chan string, 2)
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade pinned websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		handshakes.Add(1)
		authorizations <- r.Header.Get("Authorization")
		for turn := 1; turn <= 2; turn++ {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			if err := conn.WriteJSON(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id": fmt.Sprintf("resp-pin-%d", turn), "output": []any{},
					"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
				},
			}); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{
		{name: "pinned-native", upstreamProtocol: "codex", websockets: true,
			models: "gpt-test", apiKey: "sk-pin-0", priority: 100},
		{name: "globally-preferred-native", upstreamProtocol: "codex", websockets: true,
			models: "gpt-test", apiKey: "sk-other", priority: 90},
	}, map[int]string{0: upstream.URL, 1: upstream.URL})
	configs, err := env.store.ListConfigs(context.Background())
	if err != nil || len(configs) != 2 {
		t.Fatalf("list pinned config: configs=%d err=%v", len(configs), err)
	}
	if err := env.store.CreateAPIKeysBatch(context.Background(), []*model.APIKey{{
		ChannelID: configs[0].ID, KeyIndex: 1, APIKey: "sk-pin-1", KeyStrategy: model.KeyStrategyRoundRobin,
	}}); err != nil {
		t.Fatalf("create second pinned key: %v", err)
	}
	env.editAPIKeys(t, configs[0].ID, func(key *model.APIKey) { key.KeyStrategy = model.KeyStrategyRoundRobin })
	env.server.InvalidateAPIKeysCache(configs[0].ID)

	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set pinned downstream deadline: %v", err)
	}
	for turn := 1; turn <= 2; turn++ {
		request := map[string]any{
			"type": "response.create", "model": "gpt-test",
			"input": []any{map[string]any{"role": "user", "content": fmt.Sprintf("turn-%d", turn)}},
		}
		if turn == 2 {
			request["previous_response_id"] = "resp-pin-1"
		}
		if err := downstream.WriteJSON(request); err != nil {
			t.Fatalf("write pinned turn %d: %v", turn, err)
		}
		readWebsocketUntilType(t, downstream, "response.completed")
		if turn == 1 {
			configs[1].Priority = 200
			if _, err := env.store.UpdateConfig(context.Background(), configs[1].ID, configs[1]); err != nil {
				t.Fatalf("raise competing channel priority: %v", err)
			}
			env.server.InvalidateChannelListCache()
		}
	}

	if handshakes.Load() != 1 {
		t.Fatalf("pinned websocket handshakes=%d, want 1", handshakes.Load())
	}
	if authorization := <-authorizations; authorization != "Bearer sk-pin-1" {
		t.Fatalf("pinned authorization=%q, want first round-robin key", authorization)
	}
}

func TestNativeCodexWebsocketRetainsAffinityAfterPhysicalDisconnect(t *testing.T) {
	t.Parallel()
	authorizations := make(chan string, 2)
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade affinity websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		connection := handshakes.Add(1)
		authorizations <- r.Header.Get("Authorization")
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read affinity request %d: %v", connection, err)
			return
		}
		if err := conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": fmt.Sprintf("resp-affinity-%d", connection), "output": []any{},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
			},
		}); err != nil {
			t.Errorf("write affinity response %d: %v", connection, err)
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "disconnect-affinity", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", apiKey: "sk-affinity-0", priority: 100,
	}}, map[int]string{0: upstream.URL})
	configs, err := env.store.ListConfigs(context.Background())
	if err != nil || len(configs) != 1 {
		t.Fatalf("list affinity config: configs=%d err=%v", len(configs), err)
	}
	if err := env.store.CreateAPIKeysBatch(context.Background(), []*model.APIKey{{
		ChannelID: configs[0].ID, KeyIndex: 1, APIKey: "sk-affinity-1", KeyStrategy: model.KeyStrategyRoundRobin,
	}}); err != nil {
		t.Fatalf("create affinity key: %v", err)
	}
	env.editAPIKeys(t, configs[0].ID, func(key *model.APIKey) { key.KeyStrategy = model.KeyStrategyRoundRobin })
	env.server.InvalidateAPIKeysCache(configs[0].ID)

	downstream := dialResponsesWebsocketWithSessionID(t, env.engine, "disconnect-affinity")
	if err := downstream.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set affinity downstream deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "first"}},
	}); err != nil {
		t.Fatalf("write first affinity turn: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")

	// A higher-priority alternative must not override the established session.
	env.editAPIKeys(t, configs[0].ID, func(key *model.APIKey) { key.Priority = 100 - 200*key.KeyIndex })
	env.server.InvalidateAPIKeysCache(configs[0].ID)

	deadline := time.Now().Add(time.Second)
	for env.server.responsesExecutionSessions.stats().UpstreamConnections != 0 {
		if time.Now().After(deadline) {
			t.Fatal("upstream disconnect was not observed by the execution session")
		}
		time.Sleep(time.Millisecond)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "previous_response_id": "resp-affinity-1",
		"input": []any{map[string]any{"role": "user", "content": "second"}},
	}); err != nil {
		t.Fatalf("write second affinity turn: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")

	firstAuthorization := <-authorizations
	secondAuthorization := <-authorizations
	if secondAuthorization != firstAuthorization {
		t.Fatalf("authorization changed after physical disconnect: first=%q second=%q", firstAuthorization, secondAuthorization)
	}
	if handshakes.Load() != 2 {
		t.Fatalf("affinity handshakes=%d, want 2", handshakes.Load())
	}
}

func TestNativeCodexWebsocketProcessesPingBetweenTurns(t *testing.T) {
	t.Parallel()
	pongReceived := make(chan bool, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade ping websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		pong := make(chan struct{}, 1)
		conn.SetPongHandler(func(string) error {
			select {
			case pong <- struct{}{}:
			default:
			}
			return nil
		})
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read ping first request: %v", err)
			return
		}
		if err := conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-ping-1", "output": []any{},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
			},
		}); err != nil {
			t.Errorf("complete ping first request: %v", err)
			return
		}
		if err := conn.WriteControl(websocket.PingMessage, []byte("idle"), time.Now().Add(time.Second)); err != nil {
			t.Errorf("send upstream ping: %v", err)
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		go func() {
			_, _, _ = conn.ReadMessage()
		}()
		select {
		case <-pong:
			pongReceived <- true
		case <-time.After(250 * time.Millisecond):
			pongReceived <- false
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "ping-native", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set ping downstream deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "ping"}},
	}); err != nil {
		t.Fatalf("write ping downstream request: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")
	if ok := <-pongReceived; !ok {
		t.Fatal("native upstream ping was not processed between turns")
	}
}

func TestNativeCodexWebsocketSendsPingBetweenTurns(t *testing.T) {
	t.Parallel()
	pingReceived := make(chan struct{}, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade active-ping websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		conn.SetPingHandler(func(appData string) error {
			select {
			case pingReceived <- struct{}{}:
			default:
			}
			return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(time.Second))
		})
		for turn := 1; turn <= 2; turn++ {
			if _, _, err := conn.ReadMessage(); err != nil {
				t.Errorf("read active-ping request %d: %v", turn, err)
				return
			}
			if err := conn.WriteJSON(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id": fmt.Sprintf("resp-active-ping-%d", turn), "output": []any{},
					"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
				},
			}); err != nil {
				t.Errorf("write active-ping completion %d: %v", turn, err)
				return
			}
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "active-ping-native", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	env.server.responsesWebsocketPingIntervalOverride = 20 * time.Millisecond
	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set active-ping downstream deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "ping upstream"}},
	}); err != nil {
		t.Fatalf("write active-ping downstream request: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")

	select {
	case <-pingReceived:
	case <-time.After(time.Second):
		t.Fatal("gateway did not actively ping the idle upstream websocket")
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "previous_response_id": "resp-active-ping-1",
		"input": []any{map[string]any{"role": "user", "content": "reuse upstream"}},
	}); err != nil {
		t.Fatalf("write active-ping reused request: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/runtime-metrics", nil))
	env.server.HandleRuntimeMetrics(c)
	metrics := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	ws, ok := metrics.Data["responses_websocket"].(map[string]any)
	if !ok {
		t.Fatalf("responses websocket runtime metrics missing: %#v", metrics.Data)
	}
	if ws["upstream_handshakes"] != float64(1) || ws["upstream_reuses"] != float64(1) {
		t.Fatalf("unexpected upstream websocket reuse metrics: %#v", ws)
	}
	httpMetrics, ok := metrics.Data["http_proxy"].(map[string]any)
	if !ok {
		t.Fatalf("HTTP runtime metrics missing: %#v", metrics.Data)
	}
	if httpMetrics["active_requests"] != float64(0) || httpMetrics["completed_requests"] != float64(0) {
		t.Fatalf("Responses WebSocket must not be counted as HTTP proxy traffic: %#v", httpMetrics)
	}
}

func TestNativeCodexWebsocketBackpressuresFullReadQueue(t *testing.T) {
	t.Parallel()
	upstreamClosed := make(chan bool, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade queue-overflow websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read queue-overflow request: %v", err)
			return
		}
		if err := conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-queue-overflow", "output": []any{},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
			},
		}); err != nil {
			t.Errorf("write queue-overflow completion: %v", err)
			return
		}
		for index := range 256 {
			if err := conn.WriteJSON(map[string]any{
				"type": "response.output_text.delta", "delta": fmt.Sprintf("late-%d", index),
			}); err != nil {
				upstreamClosed <- true
				return
			}
		}
		_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		_, _, err = conn.ReadMessage()
		var netErr net.Error
		upstreamClosed <- err != nil && (!errors.As(err, &netErr) || !netErr.Timeout())
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "queue-overflow-native", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set queue-overflow downstream deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "bound the queue"}},
	}); err != nil {
		t.Fatalf("write queue-overflow request: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")

	select {
	case closed := <-upstreamClosed:
		if closed {
			t.Fatal("gateway closed the upstream websocket instead of applying read backpressure")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for upstream backpressure observation")
	}
}

func TestNativeCodexWebsocketCancelUnblocksFullReadQueue(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	upstreamStopped := make(chan struct{})
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade queue-cancel websocket: %v", err)
			return
		}
		defer close(upstreamStopped)
		defer func() { _ = conn.Close() }()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read queue-cancel request: %v", err)
			return
		}
		close(started)
		payload, err := json.Marshal(map[string]any{
			"type":  "response.output_text.delta",
			"delta": strings.Repeat("x", 64*1024),
		})
		if err != nil {
			t.Errorf("marshal queue-cancel payload: %v", err)
			return
		}
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		for {
			if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "queue-cancel-native", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	downstream := dialResponsesWebsocket(t, env.engine)
	if tcpConn, ok := downstream.UnderlyingConn().(*net.TCPConn); ok {
		if err := tcpConn.SetReadBuffer(1024); err != nil {
			t.Fatalf("shrink downstream receive buffer: %v", err)
		}
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "cancel full queue"}},
	}); err != nil {
		t.Fatalf("write queue-cancel request: %v", err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("queue-cancel upstream turn did not start")
	}

	const queuedBytesTarget = 8 * 1024 * 1024
	deadline := time.Now().Add(3 * time.Second)
	for {
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/runtime-metrics", nil))
		env.server.HandleRuntimeMetrics(c)
		metrics := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
		websocketMetrics, ok := metrics.Data["responses_websocket"].(map[string]any)
		if !ok {
			t.Fatalf("responses websocket runtime metrics missing: %#v", metrics.Data)
		}
		queuedBytes, _ := websocketMetrics["upstream_queued_read_bytes"].(float64)
		if queuedBytes >= queuedBytesTarget {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("upstream read queue did not fill: queued_bytes=%.0f", queuedBytes)
		}
		time.Sleep(5 * time.Millisecond)
	}

	if err := downstream.Close(); err != nil {
		t.Fatalf("close queue-cancel downstream: %v", err)
	}
	select {
	case <-upstreamStopped:
	case <-time.After(time.Second):
		t.Fatal("cancel did not unblock the full upstream read queue")
	}
}

func TestNativeCodexWebsocketAcceptsAllSuccessfulTerminalEvents(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name           string
		terminalType   string
		downstreamType string
		responseStatus string
	}{
		{name: "response done", terminalType: "response.done", downstreamType: "response.done", responseStatus: "completed"},
		{name: "response incomplete", terminalType: "response.incomplete", downstreamType: "response.incomplete", responseStatus: "incomplete"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Errorf("upgrade terminal websocket: %v", err)
					return
				}
				defer func() { _ = conn.Close() }()
				for turn := 1; turn <= 2; turn++ {
					if _, _, err := conn.ReadMessage(); err != nil {
						t.Errorf("read terminal request %d: %v", turn, err)
						return
					}
					eventType := "response.completed"
					status := "completed"
					if turn == 1 {
						eventType = testCase.terminalType
						status = testCase.responseStatus
					}
					if err := conn.WriteJSON(map[string]any{
						"type": eventType,
						"response": map[string]any{
							"id": fmt.Sprintf("resp-terminal-%d", turn), "status": status,
							"output": []any{map[string]any{
								"type": "message", "role": "assistant",
								"content": []any{map[string]any{"type": "output_text", "text": status}},
							}},
							"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
						},
					}); err != nil {
						t.Errorf("write terminal response %d: %v", turn, err)
						return
					}
				}
			}))
			defer upstream.Close()

			env := setupProxyTestEnv(t, []testChannel{{
				name: "terminal-native", upstreamProtocol: "codex", websockets: true,
				models: "gpt-test", priority: 100,
			}}, map[int]string{0: upstream.URL})
			downstream := dialResponsesWebsocket(t, env.engine)
			if err := downstream.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatalf("set terminal read deadline: %v", err)
			}
			if err := downstream.WriteJSON(map[string]any{
				"type": "response.create", "model": "gpt-test",
				"input": []any{map[string]any{"role": "user", "content": "first"}},
			}); err != nil {
				t.Fatalf("write first terminal request: %v", err)
			}
			readWebsocketUntilType(t, downstream, testCase.downstreamType)

			if err := downstream.WriteJSON(map[string]any{
				"type": "response.create", "previous_response_id": "resp-terminal-1",
				"input": []any{map[string]any{"role": "user", "content": "second"}},
			}); err != nil {
				t.Fatalf("write second terminal request: %v", err)
			}
			readWebsocketUntilType(t, downstream, "response.completed")
		})
	}
}

func TestResponsesWebsocketHandlesHTTPPrewarmLocally(t *testing.T) {
	t.Parallel()
	var upstreamCalls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "http-prewarm", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set prewarm deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "generate": false,
	}); err != nil {
		t.Fatalf("write prewarm request: %v", err)
	}

	created := readWebsocketUntilType(t, conn, "response.created")
	createdResponse, _ := created["response"].(map[string]any)
	responseID, _ := createdResponse["id"].(string)
	if responseID == "" {
		t.Fatalf("prewarm response id is empty: %#v", created)
	}
	completed := readWebsocketUntilType(t, conn, "response.completed")
	completedResponse, _ := completed["response"].(map[string]any)
	if completedResponse["id"] != responseID {
		t.Fatalf("prewarm completed id=%v, want %q", completedResponse["id"], responseID)
	}
	usage, _ := completedResponse["usage"].(map[string]any)
	if usage["total_tokens"] != float64(0) {
		t.Fatalf("prewarm usage=%#v, want zero tokens", usage)
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("HTTP prewarm reached upstream %d times", upstreamCalls.Load())
	}
}

/**
 * @brief 验证原生上游预热失败时，本地完成预热，HTTP 渠道只接收后续生成请求。
 * @param t Go 测试上下文。
 */
func TestResponsesWebsocketNativePrewarmStaysLocalOnHTTPFallback(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"usage_limit_event", "rejected_handshake", "rejected_reconnect", "empty_incomplete"} {
		t.Run(failure, func(t *testing.T) {
			testResponsesWebsocketNativePrewarmFallback(t, failure)
		})
	}
}

/**
 * @brief 通过公开 WebSocket 入口执行预热和随后的一次真实生成。
 * @param t Go 测试上下文。
 * @param failure 原生上游的失败类型，涵盖限额、握手拒绝和空终态。
 */
func testResponsesWebsocketNativePrewarmFallback(t *testing.T, failure string) {
	t.Helper()
	const modelName = "gpt-5.4-mini"
	const turnMetadata = `{"request_kind":"prewarm","history_initialization":"new"}`
	reconnect := failure == "rejected_reconnect"
	emptyIncomplete := failure == "empty_incomplete"
	fallbackChannel := failure == "usage_limit_event" || emptyIncomplete
	prewarmInput := json.RawMessage(`[]`)
	wantInputCount := int64(1)
	userItem := "0"
	if reconnect {
		prewarmInput = json.RawMessage(`[{"type":"message","role":"developer","content":[{"type":"input_text","text":"initial instructions"}]}]`)
		wantInputCount = 2
		userItem = "1"
	}
	var websocketCalls, httpCalls atomic.Int32
	nativeClose := make(chan error, 1)
	httpFallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		body, err := readTestUpstreamRequestBody(r)
		if err != nil {
			t.Errorf("read HTTP fallback request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		input := gjson.GetBytes(body, "input")
		user := input.Get(userItem)
		if !input.IsArray() || user.Get("role").String() != "user" {
			t.Errorf("prewarm reached HTTP fallback with input=%q", input.Raw)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":"missing_required_parameter","message":"One of \"input\" or \"previous_response_id\" or 'prompt' or 'conversation' must be provided.","param":null,"type":"invalid_request_error"}}`)
			return
		}
		if input.Get("#").Int() != wantInputCount || user.Get("content.0.text").String() != "generate now" ||
			gjson.GetBytes(body, "previous_response_id").Exists() || gjson.GetBytes(body, "generate").Exists() {
			t.Errorf("HTTP fallback generation did not receive full input: %s", body)
		}
		if reconnect && (input.Get("0.role").String() != "developer" ||
			input.Get("0.content.0.text").String() != "initial instructions") {
			t.Errorf("HTTP fallback generation lost initial developer input: %s", input.Raw)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-generated","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
	})
	upgrader := websocket.Upgrader{}
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			if fallbackChannel {
				t.Error("native upstream received HTTP instead of using the fallback channel")
			}
			httpFallback.ServeHTTP(w, r)
			return
		}
		handshakes := websocketCalls.Add(1)
		if failure == "rejected_handshake" || reconnect && handshakes > 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade native prewarm upstream: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, frame, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("read native prewarm upstream: %v", err)
			return
		}
		if gjson.GetBytes(frame, "generate").Type != gjson.False {
			t.Errorf("native upstream received a generation instead of prewarm: %s", frame)
		}
		if reconnect {
			return
		}
		if emptyIncomplete && handshakes == 1 {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.incomplete","response":{"id":"upstream-incomplete","output":[],"usage":{"output_tokens":0},"incomplete_details":{"reason":"max_output_tokens"}}}`)); err != nil {
				t.Errorf("write empty native prewarm terminal: %v", err)
				return
			}
			if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Errorf("set native prewarm close deadline: %v", err)
				return
			}
			_, _, err := conn.ReadMessage()
			nativeClose <- err
			return
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status_code":429,"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":7260}}`)); err != nil {
			t.Errorf("write native prewarm limit: %v", err)
		}
	}))
	t.Cleanup(native.Close)

	channels := []testChannel{{
		name: "limited-native-prewarm", upstreamProtocol: "codex", websockets: true,
		models: modelName, authType: model.AuthTypeCodexOAuth,
		oauthCredential: codexProxyTestCredential(t, "at-prewarm", "rt-prewarm", "account-prewarm"),
	}}
	urls := map[int]string{0: native.URL}
	if fallbackChannel {
		httpUpstream := httptest.NewServer(httpFallback)
		t.Cleanup(httpUpstream.Close)
		channels = append(channels, testChannel{name: "http-prewarm-fallback", upstreamProtocol: "codex", models: modelName})
		urls[1] = httpUpstream.URL
	}
	env := setupProxyTestEnv(t, channels, urls)
	env.server.client = native.Client()
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set prewarm fallback deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": modelName, "generate": false, "input": prewarmInput,
		"client_metadata": map[string]string{"x-codex-turn-metadata": turnMetadata},
	}); err != nil {
		t.Fatalf("write prewarm request: %v", err)
	}
	created := readWebsocketUntilType(t, conn, "response.created")
	createdResponse, _ := created["response"].(map[string]any)
	prewarmID, _ := createdResponse["id"].(string)
	completed := readWebsocketUntilType(t, conn, "response.completed")
	completedResponse, _ := completed["response"].(map[string]any)
	usage, _ := completedResponse["usage"].(map[string]any)
	if prewarmID == "" || completedResponse["id"] != prewarmID || usage["total_tokens"] != float64(0) {
		t.Fatalf("prewarm response did not complete locally: created=%#v completed=%#v", created, completed)
	}
	wantHandshakes := int32(1)
	if reconnect {
		wantHandshakes = 2
	}
	if websocketCalls.Load() != wantHandshakes || httpCalls.Load() != 0 {
		t.Fatalf("prewarm upstream websocket/http calls=%d/%d, want %d/0", websocketCalls.Load(), httpCalls.Load(), wantHandshakes)
	}
	if emptyIncomplete {
		select {
		case err := <-nativeClose:
			if !websocket.IsCloseError(err, websocket.CloseAbnormalClosure, websocket.CloseNormalClosure) {
				t.Fatalf("old native prewarm connection did not close: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("native prewarm connection remained open after local completion")
		}
	}

	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "previous_response_id": prewarmID,
		"input": json.RawMessage(`[{"type":"message","role":"user","content":[{"type":"input_text","text":"generate now"}]}]`),
	}); err != nil {
		t.Fatalf("write generation after prewarm: %v", err)
	}
	generated := readWebsocketUntilType(t, conn, "response.completed")
	generatedResponse, _ := generated["response"].(map[string]any)
	if generatedResponse["id"] != "resp-generated" || httpCalls.Load() != 1 {
		t.Fatalf("generation after prewarm: response=%#v HTTP calls=%d, want resp-generated and 1 call", generated, httpCalls.Load())
	}
}

/**
 * @brief 验证首轮明确传 generate:null 时仍将真实输入转发到 HTTP。
 * @param t Go 测试上下文。
 */
func TestResponsesWebsocketNullGenerateStartsHTTPGeneration(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := readTestUpstreamRequestBody(r)
		if err != nil {
			t.Errorf("read null generate HTTP request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if got := gjson.GetBytes(body, "input.0.content").String(); got != "generate now" {
			t.Errorf("null generate HTTP input = %q, want %q", got, "generate now")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-null-generate","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
	}))
	env := setupProxyTestEnv(t, []testChannel{{
		name: "null-generate-http", upstreamProtocol: "codex", models: "gpt-test",
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set null generate deadline: %v", err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-test","generate":null,"input":[{"role":"user","content":"generate now"}]}`)); err != nil {
		t.Fatalf("write null generate request: %v", err)
	}
	event := readWebsocketUntilType(t, conn, "response.completed")
	response, _ := event["response"].(map[string]any)
	if response["id"] != "resp-null-generate" {
		t.Fatalf("null generate did not reach HTTP upstream: %#v", event)
	}
}

func TestResponsesWebsocketOnlyHandlesInitialHTTPPrewarmLocally(t *testing.T) {
	t.Parallel()
	var upstreamCalls atomic.Int32
	requestBodies := make(chan []byte, 1)
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		body, _ := io.ReadAll(r.Body)
		requestBodies <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-generated","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "initial-prewarm-only", upstreamProtocol: "codex", models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set initial prewarm deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "generate": false,
	}); err != nil {
		t.Fatalf("write initial prewarm request: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.created")
	prewarm := readWebsocketUntilType(t, conn, "response.completed")
	prewarmResponse, _ := prewarm["response"].(map[string]any)
	prewarmID, _ := prewarmResponse["id"].(string)

	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "previous_response_id": prewarmID, "generate": false,
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "generate now"}},
	}); err != nil {
		t.Fatalf("write post-prewarm request: %v", err)
	}
	completed := readWebsocketUntilType(t, conn, "response.completed")
	response, _ := completed["response"].(map[string]any)
	if response["id"] != "resp-generated" {
		t.Fatalf("post-prewarm response was handled locally again: %#v", completed)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("post-prewarm upstream calls=%d, want 1", upstreamCalls.Load())
	}
	if body := <-requestBodies; gjson.GetBytes(body, "generate").Exists() {
		t.Fatalf("generate leaked to HTTP upstream after prewarm: %s", body)
	}
}

func TestNativeCodexWebsocketPreservesFinalFailedEvent(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade failed-event websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read failed-event request: %v", err)
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"type": "response.failed",
			"response": map[string]any{
				"id": "resp-final-failure", "status": "failed", "output": []any{},
				"error": map[string]any{"code": "upstream_final_failure", "message": "preserve me"},
			},
		})
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "failed-event-native", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set failed-event deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "fail"}},
	}); err != nil {
		t.Fatalf("write failed-event request: %v", err)
	}

	var event map[string]any
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatalf("read failed event: %v", err)
	}
	if event["type"] != "response.failed" {
		t.Fatalf("final event=%#v, want original response.failed", event)
	}
	response, _ := event["response"].(map[string]any)
	apiError, _ := response["error"].(map[string]any)
	if apiError["code"] != "upstream_final_failure" {
		t.Fatalf("final error payload was not preserved: %#v", event)
	}
	if err := conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatalf("set duplicate-event deadline: %v", err)
	}
	if _, duplicate, err := conn.ReadMessage(); err == nil {
		t.Fatalf("response.failed was forwarded twice: %s", duplicate)
	} else if netErr, ok := err.(net.Error); !ok || !netErr.Timeout() {
		t.Fatalf("unexpected websocket state after response.failed: %v", err)
	}
}

/**
 * @brief 验证原生 WebSocket 在已输出后保留无状态账单错误，并补齐 HTTP 429 结束回合。
 * @param t 测试上下文。
 */
func TestNativeCodexWebsocketDeliversBillingFailureAfterOutput(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade upstream: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read upstream request: %v", err)
			return
		}
		for _, payload := range []string{
			`{"type":"response.output_text.delta","delta":"partial"}`,
			`{"type":"error","error":{"code":"credit_balance_exhausted","message":"account cannot pay"}}`,
		} {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(payload)); err != nil {
				t.Errorf("write upstream frame: %v", err)
				return
			}
		}
	}))
	t.Cleanup(upstream.Close)
	env := setupProxyTestEnv(t, []testChannel{
		{name: "ws-billing", upstreamProtocol: "codex", websockets: true, models: "gpt-test", apiKey: "primary"},
	}, map[int]string{0: upstream.URL})
	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := downstream.WriteJSON(map[string]any{"type": "response.create", "model": "gpt-test", "input": "fail"}); err != nil {
		t.Fatal(err)
	}
	if delta := readWebsocketUntilType(t, downstream, "response.output_text.delta"); delta["delta"] != "partial" {
		t.Fatalf("output delta=%v", delta)
	}
	var event map[string]any
	if err := downstream.ReadJSON(&event); err != nil {
		t.Fatalf("read billing error: %v", err)
	}
	detail, _ := event["error"].(map[string]any)
	if event["type"] != "error" || event["status"] != float64(http.StatusTooManyRequests) || detail["code"] != "credit_balance_exhausted" {
		t.Fatalf("terminal error=%v", event)
	}
}

/**
 * @brief 验证原生 WS 的 response.done 失败保留原帧，下一回合切换上游连接。
 * @param t 测试上下文。
 */
func TestNativeCodexWebsocketFailedDoneRotatesUpstream(t *testing.T) {
	t.Parallel()
	for _, immediateEOF := range []bool{false, true} {
		t.Run(fmt.Sprintf("immediate EOF=%t", immediateEOF), func(t *testing.T) {
			var sockets, turns atomic.Int32
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Errorf("upgrade upstream connection: %v", err)
					return
				}
				defer func() { _ = conn.Close() }()
				sockets.Add(1)
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
					if turns.Add(1) == 1 {
						payload := `{"type":"response.done","response":{"id":"failed","status":"failed","error":{"code":"server_error","message":"original reason"}}}`
						if err := conn.WriteMessage(websocket.TextMessage, []byte(payload)); err != nil {
							t.Errorf("write failed response: %v", err)
							return
						}
						if immediateEOF {
							return
						}
						continue
					}
					payload := `{"type":"response.completed","response":{"id":"next","status":"completed","output":[]}}`
					if err := conn.WriteMessage(websocket.TextMessage, []byte(payload)); err != nil {
						t.Errorf("write successful response: %v", err)
					}
					return
				}
			}))
			defer upstream.Close()
			env := setupProxyTestEnv(t, []testChannel{{
				name: "failed-done-native", upstreamProtocol: "codex", websockets: true, models: "gpt-test", priority: 100,
			}}, map[int]string{0: upstream.URL})
			conn := dialResponsesWebsocket(t, env.engine)
			if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			request := map[string]any{
				"type": "response.create", "model": "gpt-test",
				"input": []any{map[string]any{"role": "user", "content": "hello"}},
			}
			if err := conn.WriteJSON(request); err != nil {
				t.Fatal(err)
			}
			_, failure, err := conn.ReadMessage()
			if err != nil || gjson.GetBytes(failure, "type").String() != "response.done" ||
				gjson.GetBytes(failure, "response.error.message").String() != "original reason" {
				t.Fatalf("failure frame = %s, err = %v", failure, err)
			}
			tracker := env.server.responsesExecutionSessions.websocketFailures
			tracker.mu.Lock()
			transportFailures := len(tracker.states)
			tracker.mu.Unlock()
			if transportFailures != 0 {
				t.Fatalf("terminal failure was counted as %d transport failures", transportFailures)
			}
			if err := conn.WriteJSON(request); err != nil {
				t.Fatal(err)
			}
			_, success, err := conn.ReadMessage()
			if err != nil || gjson.GetBytes(success, "type").String() != "response.completed" ||
				gjson.GetBytes(success, "response.id").String() != "next" || sockets.Load() != 2 {
				t.Fatalf("next frame = %s, upstream sockets = %d, err = %v", success, sockets.Load(), err)
			}
		})
	}
}

func TestResponsesWebsocketMapsFinal429To503ForCodexRetry(t *testing.T) {
	t.Parallel()
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"retry later"}}`)
	}))
	defer upstream.Close()

	env := setupProxyTestEnvWithSettings(t, []testChannel{{
		name: "websocket-final-429", upstreamProtocol: util.ProtocolCodex, models: "gpt-test",
	}}, map[int]string{0: upstream.URL}, map[string]string{
		config.CodexMap429To503SettingKey: "true",
	})
	conn := dialResponsesWebsocketWithTokenAndHeaders(t, env.engine, "test-api-key", http.Header{
		"User-Agent": {"codex_cli_rs/0.147.0"},
	})
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set websocket deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "hello"}},
	}); err != nil {
		t.Fatalf("write websocket request: %v", err)
	}

	var event map[string]any
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatalf("read websocket retry event: %v", err)
	}
	errorBody, _ := event["error"].(map[string]any)
	if event["type"] != "error" || event["status"] != float64(http.StatusServiceUnavailable) ||
		errorBody["type"] != "server_error" || errorBody["code"] != "upstream_rate_limited" {
		t.Fatalf("websocket retry event=%#v, want 503 server_error/upstream_rate_limited", event)
	}
	headers, _ := event["headers"].(map[string]any)
	retryAfter, _ := headers["Retry-After"].(string)
	if seconds, err := strconv.Atoi(retryAfter); err != nil || seconds < 58 || seconds > 60 {
		t.Fatalf("mapped websocket Retry-After=%q, want pool cooldown of 60 seconds", retryAfter)
	}
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseInternalServerErr) {
		t.Fatalf("websocket close error=%v, want 1011", err)
	}
}

/**
 * @brief 验证池级 Retry-After 取代 Responses WebSocket 错误对象中的凭证级提示。
 * @param t 测试上下文。
 */
func TestResponsesWebsocketReplacesStaleRetryAfter(t *testing.T) {
	t.Parallel()
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			t.Parallel()
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				const detail = `{"type":"rate_limit_error","code":"subscription_sharing_usage_limit_exceeded","message":"shared limit","resets_in_seconds":147,"headers":{"rEtRy-AfTeR":"1","retry-after-ms":1000,"x-request-id":"req-keep"}}`
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: "+`{"type":"response.failed","status":"429","response":{"status":"failed","error":`+detail+"}}\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After-Ms", "1000")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":`+detail+"}")
			}))
			env := setupProxyTestEnv(t, []testChannel{{
				name: "ws-pool-retry", upstreamProtocol: "codex", models: "gpt-test", apiKey: "primary",
			}}, map[int]string{0: upstream.URL})
			conn := dialResponsesWebsocket(t, env.engine)
			if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "gpt-test", "input": "hi"}); err != nil {
				t.Fatal(err)
			}
			_, payload, err := conn.ReadMessage()
			if err != nil {
				t.Fatal(err)
			}
			event := gjson.ParseBytes(payload)
			remaining := event.Get("headers.Retry-After").Int()
			status := event.Get("status")
			if event.Get("type").Str != "error" || status.Type != gjson.Number || status.Int() != http.StatusTooManyRequests ||
				remaining < 145 || remaining > 147 ||
				event.Get("error.code").Str != "subscription_sharing_usage_limit_exceeded" ||
				event.Get("error.headers.Retry-After").Int() != remaining ||
				event.Get("headers.Retry-After-Ms").Exists() ||
				event.Get("error.headers.retry-after-ms").Exists() ||
				event.Get("error.headers.rEtRy-AfTeR").Exists() ||
				event.Get("error.headers.x-request-id").Str != "req-keep" {
				t.Fatalf("unexpected error event: %s", payload)
			}
		})
	}
}

/**
 * @brief 验证 Antigravity 403 TOS 拒绝能在有无部分输出时终结 Responses WebSocket 回合。
 * @param t 测试上下文。
 */
func TestResponsesWebsocketAntigravityTOSViolation(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"http", "sse", "sse after output"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				const failure = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Account suspended","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION_CONTACT_SUPPORT","metadata":{"appeal_url":"https://support.google.com/test?Plt=private-appeal&hl=en","internal":"do-not-forward"}}]}}`
				if phase == "http" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(w, failure)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if phase == "sse after output" {
					_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]}}]}}`+"\n\n")
					w.(http.Flusher).Flush()
				}
				_, _ = io.WriteString(w, "data: "+failure+"\n\n")
			}))
			env := setupProxyTestEnv(t, []testChannel{{
				name: "ws-tos", upstreamProtocol: "gemini", models: "gemini-3-flash",
				authType: model.AuthTypeAntigravityOAuth, oauthCredential: antigravityProxyTestCredential(t, "at-ws-tos"),
			}}, map[int]string{0: upstream.URL})
			conn := dialResponsesWebsocket(t, env.engine)
			if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "gemini-3-flash", "input": "hi"}); err != nil {
				t.Fatal(err)
			}
			if phase == "sse after output" {
				if delta := readWebsocketUntilType(t, conn, "response.output_text.delta"); delta["delta"] != "partial" {
					t.Fatalf("output delta=%v", delta)
				}
			}
			var event map[string]any
			if err := conn.ReadJSON(&event); err != nil {
				t.Fatal(err)
			}
			detail, _ := event["error"].(map[string]any)
			if event["type"] != "error" || event["status"] != float64(http.StatusForbidden) || detail["code"] != "tos_violation" ||
				detail["type"] != "permission_error" || detail["retryable"] != false ||
				detail["appeal_url"] != "https://support.google.com/test?Plt=%5BREDACTED%5D&hl=en" || detail["details"] != nil {
				t.Fatalf("TOS error=%v", event)
			}
			configs, err := env.store.ListConfigs(t.Context())
			if err != nil || len(configs) != 1 || configs[0].Enabled {
				t.Fatalf("TOS channel config=%v err=%v", configs, err)
			}
		})
	}
}

/**
 * @brief 验证 HTTP 上游最终失败保留状态、结构化错误和安全响应头
 * @param t 测试上下文
 */
func TestResponsesWebsocketPreservesFinalHTTPError(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name             string
		status           int
		body             string
		userAgent        string
		map429           string
		wantType         string
		wantError        string
		omitRetryAfter   bool
		retryAfterMS     string
		wantRetryAfter   string
		wantRetryAfterMS string
	}{
		{
			name: "other client keeps 429", status: http.StatusTooManyRequests,
			body:      `{"error":{"type":"rate_limit_error","code":"usage_limit_reached","message":"retry later","param":null}}`,
			userAgent: "openai-python/2.21.0", map429: "true",
		},
		{
			name: "Codex keeps 429 when mapping disabled", status: http.StatusTooManyRequests,
			body:      `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"retry later"}}`,
			userAgent: "codex_cli_rs/0.147.0", map429: "false",
		},
		{
			name: "request error", status: http.StatusBadRequest,
			body:      `{"error":{"type":"invalid_request_error","code":"invalid_value","message":"invalid input","param":"input"}}`,
			userAgent: "openai-python/2.21.0", map429: "true",
		},
		{
			name: "HTTP error with event type", status: http.StatusTooManyRequests,
			body:      `{"type":"error","error":{"type":"rate_limit_error","message":"retry later"}}`,
			userAgent: "openai-python/2.21.0", map429: "true",
		},
		{
			name: "HTTP request error with event type", status: http.StatusBadRequest,
			body:      `{"type":"error","error":{"type":"invalid_request_error","message":"invalid input"}}`,
			userAgent: "openai-python/2.21.0", map429: "true",
		},
		{
			name: "server error", status: http.StatusServiceUnavailable,
			body:      `{"error":{"type":"server_error","code":"overloaded","message":"upstream busy"}}`,
			userAgent: "openai-python/2.21.0", map429: "true",
		},
		{
			name: "Google wrapped numeric code", status: http.StatusServiceUnavailable,
			body:      `[{"error":{"code":503,"message":"upstream busy","status":"UNAVAILABLE"}}]`,
			wantError: `{"code":"UNAVAILABLE","message":"upstream busy","status":"UNAVAILABLE"}`,
		},
		{
			name: "bare numeric code", status: http.StatusBadGateway,
			body:      `{"code":502,"message":"bad gateway"}`,
			wantError: `{"code":"502","message":"bad gateway"}`,
		},
		{
			name: "structured code omitted", status: http.StatusBadGateway,
			body:      `{"error":{"code":{"unsupported":true},"message":"bad gateway"}}`,
			wantError: `{"message":"bad gateway"}`,
		},
		{
			name: "null code preserved", status: http.StatusBadGateway,
			body: `{"error":{"code":null,"message":"bad gateway"}}`,
		},
		{
			name: "overload with retry hints in JSON", status: http.StatusBadGateway,
			body:           `{"error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"overloaded","headers":{"retry-after-ms":347000}},"headers":{"retry-after":"347","x-request-id":"untrusted"}}`,
			omitRetryAfter: true, wantRetryAfter: "347", wantRetryAfterMS: "347000",
		},
		{
			name: "overload with retry hints outside an error object", status: http.StatusBadGateway,
			body:           `{"status":503,"message":"upstream busy","headers":{"Retry-After":"347"}}`,
			omitRetryAfter: true, wantRetryAfter: "347", wantType: "server_error",
		},
		{
			name: "overload with real HTTP retry headers", status: http.StatusBadGateway,
			body:         `{"error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"overloaded"},"headers":{"retry-after":"347","retry-after-ms":"347000"}}`,
			retryAfterMS: "120000", wantRetryAfterMS: "120000",
		},
		{
			name: "overload with invalid retry hints in JSON", status: http.StatusBadGateway,
			body:           `{"error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"overloaded"},"headers":{"retry-after":"347\r\nSet-Cookie: private","retry-after-ms":"9223372036854775807"}}`,
			omitRetryAfter: true,
		},
		{
			name: "unstructured body", status: http.StatusServiceUnavailable, body: "upstream busy",
			userAgent: "openai-python/2.21.0", map429: "true", wantType: "server_error",
		},
		{
			name: "empty body", status: http.StatusBadGateway,
			userAgent: "openai-python/2.21.0", map429: "true", wantType: "server_error",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if !tt.omitRetryAfter {
					w.Header().Set("Retry-After", "120")
				}
				if tt.retryAfterMS != "" {
					w.Header().Set("Retry-After-Ms", tt.retryAfterMS)
				}
				w.Header().Set("X-Request-Id", "request-final-error")
				w.Header().Set("X-Ratelimit-Remaining-Requests", "0")
				w.Header().Set("Set-Cookie", "private=value")
				w.Header().Set("X-Upstream-Secret", "private")
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer upstream.Close()

			env := setupProxyTestEnvWithSettings(t, []testChannel{{
				name: "websocket-final-error", upstreamProtocol: util.ProtocolCodex, models: "gpt-test",
			}}, map[int]string{0: upstream.URL}, map[string]string{
				config.CodexMap429To503SettingKey: tt.map429,
			})
			conn := dialResponsesWebsocketWithTokenAndHeaders(t, env.engine, "test-api-key", http.Header{
				"User-Agent": {tt.userAgent},
			})
			if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatalf("set websocket deadline: %v", err)
			}
			if err := conn.WriteJSON(map[string]any{
				"type": "response.create", "model": "gpt-test",
				"input": []any{map[string]any{"role": "user", "content": "hello"}},
			}); err != nil {
				t.Fatalf("write websocket request: %v", err)
			}

			var event struct {
				Type    string            `json:"type"`
				Status  int               `json:"status"`
				Error   map[string]any    `json:"error"`
				Headers map[string]string `json:"headers"`
			}
			if err := conn.ReadJSON(&event); err != nil {
				t.Fatalf("read websocket error event: %v", err)
			}
			if event.Type != "error" || event.Status != tt.status {
				t.Fatalf("websocket final error=%#v, want status %d", event, tt.status)
			}
			if tt.wantType == "" {
				var upstreamBody struct {
					Error map[string]any `json:"error"`
				}
				if tt.wantError != "" {
					if err := json.Unmarshal([]byte(tt.wantError), &upstreamBody.Error); err != nil {
						t.Fatalf("decode expected error: %v", err)
					}
				} else if err := json.Unmarshal([]byte(tt.body), &upstreamBody); err != nil {
					t.Fatalf("decode upstream error: %v", err)
				}
				if !reflect.DeepEqual(event.Error, upstreamBody.Error) {
					t.Fatalf("error=%#v, want upstream error %#v", event.Error, upstreamBody.Error)
				}
			} else if message, _ := event.Error["message"].(string); event.Error["type"] != tt.wantType ||
				event.Error["code"] != "upstream_error" || !strings.Contains(message, fmt.Sprintf("upstream status %d", tt.status)) {
				t.Fatalf("unstructured upstream error=%#v", event.Error)
			}
			wantHeaders := map[string]string{
				"X-Request-Id": "request-final-error", "X-Ratelimit-Remaining-Requests": "0",
			}
			if !tt.omitRetryAfter {
				wantHeaders["Retry-After"] = "120"
			} else if tt.wantRetryAfter != "" {
				wantHeaders["Retry-After"] = tt.wantRetryAfter
			}
			if tt.wantRetryAfterMS != "" {
				wantHeaders["Retry-After-Ms"] = tt.wantRetryAfterMS
			}
			if tt.status == http.StatusTooManyRequests {
				seconds, err := strconv.Atoi(event.Headers["Retry-After"])
				if err != nil || seconds <= 0 {
					t.Fatalf("Retry-After=%q, want a positive pool cooldown", event.Headers["Retry-After"])
				}
				cooldowns, err := env.store.GetAllModelCooldowns(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				until := cooldowns[1]["gpt-test"]
				channels, err := env.store.GetAllChannelCooldowns(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				keys, err := env.store.GetAllKeyCooldowns(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				for _, deadline := range []time.Time{channels[1], keys[1][0]} {
					if deadline.After(until) {
						until = deadline
					}
				}
				if delta := time.Now().Add(time.Duration(seconds) * time.Second).Sub(until); delta < -2*time.Second || delta > 2*time.Second {
					t.Fatalf("Retry-After=%q differs from stored pool deadline %s", event.Headers["Retry-After"], until)
				}
				wantHeaders["Retry-After"] = event.Headers["Retry-After"]
			}
			if !reflect.DeepEqual(event.Headers, wantHeaders) {
				t.Fatalf("headers=%#v, want safe headers %#v", event.Headers, wantHeaders)
			}
		})
	}
}

func TestNativeCodexWebsocketReadFailureReconnectsWithReplay(t *testing.T) {
	t.Parallel()
	testNativeCodexWebsocketReadFailureReconnectsWithReplay(t, "EOF", nil)
}

func TestNativeCodexWebsocketInterruptedEventReconnectsWithReplayBeforeSemanticOutput(t *testing.T) {
	t.Parallel()
	testNativeCodexWebsocketReadFailureReconnectsWithReplay(
		t,
		responsesWebsocketInterruptedCode,
		func(conn *websocket.Conn) error {
			return conn.WriteJSON(map[string]any{
				"type":   "error",
				"status": http.StatusBadGateway,
				"error": map[string]any{
					"type":    "server_error",
					"code":    responsesWebsocketInterruptedCode,
					"message": responsesWebsocketInterruptedMessage,
				},
			})
		},
	)
}

// keepalive 是保活帧而非语义输出：上游发完 keepalive 就断连时，
// 只要还没出现真实内容就必须允许同目标重连重放。
func TestNativeCodexWebsocketKeepaliveReconnectsWithReplayBeforeSemanticOutput(t *testing.T) {
	t.Parallel()
	testNativeCodexWebsocketReadFailureReconnectsWithReplay(
		t,
		"keepalive",
		func(conn *websocket.Conn) error {
			return conn.WriteJSON(map[string]any{"type": "keepalive", "sequence_number": 2})
		},
	)
}

func testNativeCodexWebsocketReadFailureReconnectsWithReplay(
	t *testing.T,
	failureName string,
	interrupt func(*websocket.Conn) error,
) {
	t.Helper()
	primaryRequests := make(chan map[string]any, 3)
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade primary websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		connection := handshakes.Add(1)

		var first map[string]any
		if err := conn.ReadJSON(&first); err != nil {
			t.Errorf("read first primary request: %v", err)
			return
		}
		primaryRequests <- first
		if connection == 2 {
			if err := conn.WriteJSON(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id": "resp-primary-2",
					"output": []any{map[string]any{
						"type": "message", "role": "assistant",
						"content": []any{map[string]any{"type": "output_text", "text": "second"}},
					}},
					"usage": map[string]any{"input_tokens": 3, "output_tokens": 1, "total_tokens": 4},
				},
			}); err != nil {
				t.Errorf("complete replayed primary turn: %v", err)
			}
			return
		}
		if err := conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-primary-1",
				"output": []any{map[string]any{
					"type": "message", "role": "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": "first"}},
				}},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
			},
		}); err != nil {
			t.Errorf("complete first primary turn: %v", err)
			return
		}

		var second map[string]any
		if err := conn.ReadJSON(&second); err != nil {
			t.Errorf("read second primary request: %v", err)
			return
		}
		primaryRequests <- second
		// No semantic event: the transport failure must permit a same-target full replay.
		if interrupt != nil {
			if err := interrupt(conn); err != nil {
				t.Errorf("interrupt %s websocket: %v", failureName, err)
			}
		}
	}))
	defer primary.Close()

	var fallbackCalls atomic.Int32
	fallback := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbackCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-fallback-2\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"second\"}]}],\"usage\":{\"input_tokens\":3,\"output_tokens\":1,\"total_tokens\":4}}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))

	env := setupProxyTestEnv(t, []testChannel{
		{name: "primary-native", upstreamProtocol: "codex", websockets: true, models: "gpt-test", priority: 100},
		{name: "fallback-http", upstreamProtocol: "codex", models: "gpt-test", priority: 90},
	}, map[int]string{0: primary.URL, 1: fallback.URL})
	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set downstream read deadline: %v", err)
	}

	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "one"}},
	}); err != nil {
		t.Fatalf("write first downstream turn: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "previous_response_id": "resp-primary-1",
		"input": []any{map[string]any{"role": "user", "content": "two"}},
	}); err != nil {
		t.Fatalf("write second downstream turn: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")

	<-primaryRequests
	primarySecond := <-primaryRequests
	if primarySecond["previous_response_id"] != "resp-primary-1" {
		t.Fatalf("primary incremental request=%#v", primarySecond)
	}

	replay := <-primaryRequests
	if _, exists := replay["previous_response_id"]; exists {
		t.Fatalf("same-target replay leaked stale previous_response_id: %#v", replay)
	}
	input, ok := replay["input"].([]any)
	if !ok || len(input) != 3 {
		t.Fatalf("same-target replay input=%#v, want user+assistant+user", replay["input"])
	}
	if handshakes.Load() != 2 || fallbackCalls.Load() != 0 {
		t.Fatalf("handshakes=%d fallback calls=%d, want 2/0", handshakes.Load(), fallbackCalls.Load())
	}
	cooldowns, err := env.store.GetAllModelCooldowns(context.Background())
	if err != nil {
		t.Fatalf("get model cooldowns after %s replay: %v", failureName, err)
	}
	if len(cooldowns) != 0 {
		t.Fatalf("%s replay created model cooldowns: %v", failureName, cooldowns)
	}
}

func TestNativeCodexWebsocketMaxAgeReconnectsWithTranscriptReplay(t *testing.T) {
	t.Parallel()

	requests := make(chan map[string]any, 2)
	firstConnectionClosed := make(chan struct{}, 1)
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade max-age websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		connection := handshakes.Add(1)
		var request map[string]any
		if err = conn.ReadJSON(&request); err != nil {
			t.Errorf("read max-age request: %v", err)
			return
		}
		requests <- request
		responseID := "resp-max-age-2"
		outputText := "two"
		if connection == 1 {
			responseID = "resp-max-age-1"
			outputText = "one"
		}
		if err = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": responseID,
				"output": []any{map[string]any{
					"type": "message", "role": "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": outputText}},
				}},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
			},
		}); err != nil {
			t.Errorf("write max-age completion: %v", err)
			return
		}
		if connection == 1 {
			if _, _, err = conn.ReadMessage(); err == nil {
				t.Error("max-age upstream connection accepted another message instead of closing")
			}
			firstConnectionClosed <- struct{}{}
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnvWithSettings(t, []testChannel{{
		name: "max-age-native", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL}, map[string]string{
		"upstream_connection_reuse_limit_seconds": "1",
	})
	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set max-age downstream deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "one"}},
	}); err != nil {
		t.Fatalf("write first max-age turn: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")
	select {
	case <-firstConnectionClosed:
	case <-time.After(2500 * time.Millisecond):
		t.Fatal("idle native websocket was not closed after max age")
	}

	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "previous_response_id": "resp-max-age-1",
		"input": []any{map[string]any{"role": "user", "content": "two"}},
	}); err != nil {
		t.Fatalf("write second max-age turn: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")

	firstRequest := <-requests
	secondRequest := <-requests
	if _, exists := secondRequest["previous_response_id"]; exists {
		t.Fatalf("max-age reconnect leaked stale previous_response_id: %#v", secondRequest)
	}
	input, ok := secondRequest["input"].([]any)
	if !ok || len(input) != 3 {
		t.Fatalf("max-age replay input=%#v, want user+assistant+user; first=%#v", secondRequest["input"], firstRequest)
	}
	if handshakes.Load() != 2 {
		t.Fatalf("max-age handshakes=%d, want 2", handshakes.Load())
	}
}

func TestNativeCodexWebsocketMaxAgeDrainsActiveTurnBeforeClosing(t *testing.T) {
	t.Parallel()

	turnStarted := make(chan struct{}, 1)
	releaseTurn := make(chan struct{})
	connectionClosed := make(chan struct{}, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade active max-age websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, _, err = conn.ReadMessage(); err != nil {
			t.Errorf("read active max-age request: %v", err)
			return
		}
		if err = conn.WriteJSON(map[string]any{"type": "response.output_text.delta", "delta": "still-running"}); err != nil {
			t.Errorf("write active max-age delta: %v", err)
			return
		}
		turnStarted <- struct{}{}
		<-releaseTurn
		if err = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-active-max-age", "output": []any{},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
			},
		}); err != nil {
			t.Errorf("active max-age turn was interrupted: %v", err)
			return
		}
		if _, _, err = conn.ReadMessage(); err == nil {
			t.Error("expired websocket remained open after active turn completed")
		}
		connectionClosed <- struct{}{}
	}))
	defer upstream.Close()

	env := setupProxyTestEnvWithSettings(t, []testChannel{{
		name: "active-max-age-native", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL}, map[string]string{
		"upstream_connection_reuse_limit_seconds": "1",
	})
	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set active max-age deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "long turn"}},
	}); err != nil {
		t.Fatalf("write active max-age turn: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.output_text.delta")
	<-turnStarted
	<-time.After(1200 * time.Millisecond)
	close(releaseTurn)
	readWebsocketUntilType(t, downstream, "response.completed")
	select {
	case <-connectionClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("expired websocket did not close after active turn drained")
	}
}

func TestNativeCodexWebsocketPriorityKeyFailbackReplaysBetweenTurns(t *testing.T) {
	t.Parallel()
	var phase atomic.Int32
	var keyAHandshakes, keyBHandshakes atomic.Int32
	keyAReplay := make(chan map[string]any, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization := r.Header.Get("Authorization")
		if !websocket.IsWebSocketUpgrade(r) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"error":{"message":"key A unavailable"}}`)
			return
		}

		if authorization == "Bearer sk-ws-a" && phase.Load() == 0 {
			keyAHandshakes.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			return
		}

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade keyed upstream websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		switch authorization {
		case "Bearer sk-ws-a":
			keyAHandshakes.Add(1)
			var replay map[string]any
			if err := conn.ReadJSON(&replay); err != nil {
				t.Errorf("read key A replay: %v", err)
				return
			}
			keyAReplay <- replay
			_ = conn.WriteJSON(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id": "resp-a-3", "output": []any{map[string]any{
						"type": "message", "role": "assistant", "content": "answer three",
					}},
					"usage": map[string]any{"input_tokens": 5, "output_tokens": 1, "total_tokens": 6},
				},
			})
		case "Bearer sk-ws-b":
			keyBHandshakes.Add(1)
			for responseNumber := 1; responseNumber <= 2; responseNumber++ {
				var request map[string]any
				if err := conn.ReadJSON(&request); err != nil {
					if responseNumber == 2 {
						return
					}
					t.Errorf("read key B request: %v", err)
					return
				}
				_ = conn.WriteJSON(map[string]any{
					"type": "response.completed",
					"response": map[string]any{
						"id": fmt.Sprintf("resp-b-%d", responseNumber), "output": []any{map[string]any{
							"type": "message", "role": "assistant", "content": fmt.Sprintf("answer %d", responseNumber),
						}},
						"usage": map[string]any{"input_tokens": responseNumber, "output_tokens": 1, "total_tokens": responseNumber + 1},
					},
				})
			}
		default:
			t.Errorf("unexpected upstream authorization %q", authorization)
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "keyed-native", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", apiKey: "sk-ws-a", priority: 100, retryOtherKeysOnFailure: true,
	}}, map[int]string{0: upstream.URL})
	if err := env.store.CreateAPIKeysBatch(context.Background(), []*model.APIKey{{
		ChannelID: 1, KeyIndex: 1, APIKey: "sk-ws-b", Priority: -1, KeyStrategy: model.KeyStrategySequential,
	}}); err != nil {
		t.Fatalf("create websocket fallback key: %v", err)
	}
	env.server.maxKeyRetries = 1

	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set keyed websocket deadline: %v", err)
	}
	writeTurn := func(input, previousResponseID string) {
		t.Helper()
		request := map[string]any{
			"type": "response.create", "model": "gpt-test",
			"input": []any{map[string]any{"role": "user", "content": input}},
		}
		if previousResponseID != "" {
			request["previous_response_id"] = previousResponseID
		}
		if err := downstream.WriteJSON(request); err != nil {
			t.Fatalf("write keyed websocket turn: %v", err)
		}
		readWebsocketUntilType(t, downstream, "response.completed")
	}

	writeTurn("one", "")
	if keyAHandshakes.Load() != 1 || keyBHandshakes.Load() != 1 {
		t.Fatalf("first turn A/B handshakes=%d/%d, want 1/1",
			keyAHandshakes.Load(), keyBHandshakes.Load())
	}

	phase.Store(1)
	writeTurn("two", "resp-b-1")
	if keyAHandshakes.Load() != 1 || keyBHandshakes.Load() != 1 {
		t.Fatalf("cooled A must keep B socket: A/B handshakes=%d/%d, want 1/1",
			keyAHandshakes.Load(), keyBHandshakes.Load())
	}

	if _, err := env.store.ResetKeyCooldown(context.Background(), 1, 0); err != nil {
		t.Fatalf("recover websocket key A: %v", err)
	}
	env.server.invalidateChannelRelatedCache(1)
	writeTurn("three", "resp-b-2")

	replay := <-keyAReplay
	if _, exists := replay["previous_response_id"]; exists {
		t.Fatalf("new Key websocket received stale previous_response_id: %#v", replay)
	}
	input, ok := replay["input"].([]any)
	if !ok || len(input) != 5 {
		t.Fatalf("new Key replay input=%#v, want full five-item transcript", replay["input"])
	}
	if keyAHandshakes.Load() != 2 || keyBHandshakes.Load() != 1 {
		t.Fatalf("recovered A must replace idle B socket: A/B handshakes=%d/%d, want 2/1",
			keyAHandshakes.Load(), keyBHandshakes.Load())
	}
}

func TestNativeCodexWebsocketModelRowBindingAndSwitchReplaysTranscript(t *testing.T) {
	t.Parallel()
	var handshakes, responses atomic.Int32
	requests := make(chan map[string]any, 3)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade upstream websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		handshakes.Add(1)
		for {
			var request map[string]any
			if err := conn.ReadJSON(&request); err != nil {
				return
			}
			requests <- request
			number := responses.Add(1)
			if err := conn.WriteJSON(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id":     fmt.Sprintf("resp-%d", number),
					"output": []any{map[string]any{"type": "message", "role": "assistant", "content": "ok"}},
					"usage":  map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
				},
			}); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{name: "model-rows-native", upstreamProtocol: "codex", websockets: true, models: "auto", apiKey: "sk-test", priority: 100}}, map[int]string{0: upstream.URL})
	cfg, err := env.store.GetConfig(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ModelEntries = []model.ModelEntry{{Model: "auto", RedirectModel: "gpt-target-a"}, {Model: "auto", RedirectModel: "gpt-target-b"}}
	if _, err := env.store.UpdateConfig(context.Background(), cfg.ID, cfg); err != nil {
		t.Fatal(err)
	}
	env.server.InvalidateChannelListCache()

	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	writeTurn := func(input, previous string) map[string]any {
		t.Helper()
		request := map[string]any{"type": "response.create", "model": "auto", "input": []any{map[string]any{"role": "user", "content": input}}}
		if previous != "" {
			request["previous_response_id"] = previous
		}
		if err := downstream.WriteJSON(request); err != nil {
			t.Fatal(err)
		}
		readWebsocketUntilType(t, downstream, "response.completed")
		return <-requests
	}
	first := writeTurn("one", "")
	second := writeTurn("two", "resp-1")
	if first["model"] != "gpt-target-a" || second["model"] != "gpt-target-a" || handshakes.Load() != 1 {
		t.Fatalf("session row was not bound: first=%v second=%v handshakes=%d", first["model"], second["model"], handshakes.Load())
	}
	cfg, err = env.store.GetConfig(context.Background(), cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ModelEntries[0].Disabled = true
	if _, err := env.store.UpdateConfig(context.Background(), cfg.ID, cfg); err != nil {
		t.Fatal(err)
	}
	env.server.InvalidateChannelListCache()
	third := writeTurn("three", "resp-2")
	if third["model"] != "gpt-target-b" || handshakes.Load() != 2 {
		t.Fatalf("session did not switch target: model=%v handshakes=%d", third["model"], handshakes.Load())
	}
	if _, exists := third["previous_response_id"]; exists {
		t.Fatalf("switched target received stale response ID: %+v", third)
	}
	if input, ok := third["input"].([]any); !ok || len(input) != 5 {
		t.Fatalf("switched target received incomplete transcript: %+v", third["input"])
	}
}

func TestNativeCodexWebsocketConnectionBoundErrorReconnectsWithReplay(t *testing.T) {
	t.Parallel()
	tests := map[string]map[string]any{
		"previous_response_not_found": {
			"type": "error", "status": http.StatusBadRequest,
			"error": map[string]any{
				"type": "invalid_request_error", "code": "previous_response_not_found",
				"message": "No response found for previous_response_id resp-first",
			},
		},
		"websocket_connection_limit_reached": {
			"type": "error", "status": http.StatusBadRequest,
			"error": map[string]any{
				"type": "invalid_request_error", "code": "websocket_connection_limit_reached", "param": nil,
				"message": "Responses websocket connection limit reached (60 minutes). Create a new websocket connection to continue.",
			},
		},
	}
	for name, errorEvent := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assertNativeCodexWebsocketErrorReconnectsWithReplay(t, errorEvent)
		})
	}
}

func assertNativeCodexWebsocketErrorReconnectsWithReplay(t *testing.T, errorEvent map[string]any) {
	t.Helper()
	requests := make(chan map[string]any, 3)
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connection := handshakes.Add(1)
		responseHeaders := http.Header{
			"X-Codex-Primary-Used-Percent":        []string{strconv.Itoa(int(connection * 25))},
			"X-Codex-Primary-Window-Minutes":      []string{"10080"},
			"X-Codex-Primary-Reset-After-Seconds": []string{"604800"},
		}
		conn, err := upgrader.Upgrade(w, r, responseHeaders)
		if err != nil {
			t.Errorf("upgrade previous-response websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if connection == 1 {
			var first map[string]any
			if err := conn.ReadJSON(&first); err != nil {
				t.Errorf("read first request: %v", err)
				return
			}
			requests <- first
			_ = conn.WriteJSON(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id": "resp-first", "output": []any{map[string]any{
						"type": "message", "role": "assistant", "content": "first answer",
					}},
					"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
				},
			})
			var incremental map[string]any
			if err := conn.ReadJSON(&incremental); err != nil {
				t.Errorf("read incremental request: %v", err)
				return
			}
			requests <- incremental
			_ = conn.WriteJSON(errorEvent)
			return
		}

		var replay map[string]any
		if err := conn.ReadJSON(&replay); err != nil {
			t.Errorf("read replay request: %v", err)
			return
		}
		requests <- replay
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-replayed", "output": []any{},
				"usage": map[string]any{"input_tokens": 3, "output_tokens": 1, "total_tokens": 4},
			},
		})
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "previous-response-replay", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100, authType: model.AuthTypeCodexOAuth,
		oauthCredential: codexProxyTestCredential(t, "at-reconnect", "rt-reconnect", "account-reconnect"),
	}}, map[int]string{0: upstream.URL})
	downstream := dialResponsesWebsocketWithSessionID(t, env.engine, "quota-reconnect")
	if err := downstream.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set previous-response replay deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "one"}},
	}); err != nil {
		t.Fatalf("write first request: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "previous_response_id": "resp-first",
		"input": []any{map[string]any{"role": "user", "content": "two"}},
	}); err != nil {
		t.Fatalf("write continuation request: %v", err)
	}
	completed := readWebsocketUntilType(t, downstream, "response.completed")
	completedJSON, _ := json.Marshal(completed)
	if gjson.GetBytes(completedJSON, "response.id").String() != "resp-replayed" {
		t.Fatalf("unexpected replay completion: %#v", completed)
	}

	<-requests
	incremental := <-requests
	if incremental["previous_response_id"] != "resp-first" {
		t.Fatalf("incremental request did not use prior response id: %#v", incremental)
	}
	replay := <-requests
	if _, exists := replay["previous_response_id"]; exists {
		t.Fatalf("replay leaked invalid previous response id: %#v", replay)
	}
	input, _ := replay["input"].([]any)
	if len(input) != 3 || handshakes.Load() != 2 {
		t.Fatalf("replay input=%#v handshakes=%d, want full transcript and two handshakes", input, handshakes.Load())
	}
	configs, err := env.store.ListConfigs(context.Background())
	if err != nil || len(configs) != 1 {
		t.Fatalf("list reconnect quota channel = (%#v, %v)", configs, err)
	}
	persistedCredential, err := codexauth.ParseCredential([]byte(configs[0].OAuthCredential))
	if err != nil || persistedCredential.PassiveUsage == nil || len(persistedCredential.PassiveUsage.Windows) != 1 ||
		persistedCredential.PassiveUsage.Windows[0].UsedPercent != 50 {
		t.Fatalf("reconnect handshake quota = (%#v, %v)", persistedCredential, err)
	}
	if configs[0].CooldownUntil != 0 {
		t.Fatalf("connection-bound error cooled channel until %d", configs[0].CooldownUntil)
	}
}

func TestNativeCodexWebsocketMissingStoredInputItemReconnectsWithStrippedReplay(t *testing.T) {
	t.Parallel()
	const missingID = "rs_item_813dd000e22bc4aa5ed48884"
	requests := make(chan []byte, 2)
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connection := handshakes.Add(1)
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade missing-stored-item websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, payload, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("read missing-stored-item request: %v", err)
			return
		}
		requests <- bytes.Clone(payload)
		if connection == 1 {
			_ = conn.WriteJSON(map[string]any{"type": "codex.rate_limits", "plan_type": "team"})
			_ = conn.WriteJSON(map[string]any{
				"type": "codex.response.metadata",
				"headers": map[string]any{
					"x-models-etag": `W/"049c5ac287d558ad890fafdc6480d0e9"`,
				},
			})
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{
  "type": "error",
  "error": {
    "type": "invalid_request_error",
    "code": null,
    "message": "Item with id '`+missingID+`' not found. Items are not persisted when store is set to false.",
    "param": "input"
  },
  "status": 404
}`))
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-stripped", "output": []any{},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
			},
		})
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "missing-stored-item-replay", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100, authType: model.AuthTypeCodexOAuth,
		oauthCredential: codexProxyTestCredential(t, "at-missing-item", "rt-missing-item", "account-missing-item"),
	}}, map[int]string{0: upstream.URL})
	downstream := dialResponsesWebsocketWithSessionID(t, env.engine, "missing-stored-item")
	if err := downstream.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set missing-stored-item deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "store": false,
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "keep going"},
			map[string]any{
				"type": "reasoning", "id": missingID,
				"encrypted_content": "opaque",
				"summary":           []any{map[string]any{"type": "summary_text", "text": "prior"}},
			},
			map[string]any{
				"type": "message", "id": "msg_item_keep", "role": "assistant",
				"content": []any{map[string]any{"type": "output_text", "text": "ok"}},
			},
		},
	}); err != nil {
		t.Fatalf("write missing-stored-item request: %v", err)
	}
	completed := readWebsocketUntilType(t, downstream, "response.completed")
	completedJSON, _ := json.Marshal(completed)
	if gjson.GetBytes(completedJSON, "response.id").String() != "resp-stripped" {
		t.Fatalf("unexpected stripped replay completion: %#v", completed)
	}

	first := <-requests
	replay := <-requests
	if !bytes.Contains(first, []byte(missingID)) {
		t.Fatalf("first upstream request dropped the missing item too early: %s", first)
	}
	if bytes.Contains(replay, []byte(missingID)) {
		t.Fatalf("replay still contained missing stored item: %s", replay)
	}
	if gjson.GetBytes(replay, "input.#").Int() != 2 || handshakes.Load() != 2 {
		t.Fatalf("replay input=%s handshakes=%d, want two remaining items and two handshakes", replay, handshakes.Load())
	}
	if gjson.GetBytes(replay, "input.1.id").String() != "msg_item_keep" {
		t.Fatalf("unrelated input item lost on replay: %s", replay)
	}
}

func TestNativeCodexWebsocketInvalidEncryptedContentReconnectsWithStrippedReplay(t *testing.T) {
	t.Parallel()
	requests := make(chan []byte, 2)
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connection := handshakes.Add(1)
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade invalid-encrypted-content websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, payload, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("read invalid-encrypted-content request: %v", err)
			return
		}
		requests <- bytes.Clone(payload)
		if connection == 1 {
			_ = conn.WriteJSON(map[string]any{"type": "codex.rate_limits", "plan_type": "team"})
			_ = conn.WriteJSON(map[string]any{
				"type": "codex.response.metadata",
				"headers": map[string]any{
					"x-models-etag": `W/"invalid-encrypted-content"`,
				},
			})
			_ = conn.WriteJSON(map[string]any{
				"type": "error", "status": http.StatusBadRequest,
				"error": map[string]any{
					"type": "invalid_request_error", "code": "invalid_encrypted_content",
					"message": "The encrypted content could not be verified.",
				},
			})
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-encrypted-content-stripped", "output": []any{},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
			},
		})
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "invalid-encrypted-content-replay", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100, authType: model.AuthTypeCodexOAuth,
		oauthCredential: codexProxyTestCredential(t, "at-invalid-encrypted", "rt-invalid-encrypted", "account-invalid-encrypted"),
	}}, map[int]string{0: upstream.URL})
	downstream := dialResponsesWebsocketWithTokenAndHeaders(t, env.engine, "test-api-key", http.Header{
		"Session-Id": {"invalid-encrypted-content"},
		"User-Agent": {"codex-tui/0.148.0"},
	})
	if err := downstream.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set invalid-encrypted-content deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "store": false,
		"input": []any{
			map[string]any{
				"type": "reasoning", "id": "rs_rejected",
				"encrypted_content": "opaque", "summary": []any{},
			},
			map[string]any{"type": "compaction", "encrypted_content": "opaque-compaction"},
			map[string]any{"type": "message", "role": "user", "content": "keep going"},
		},
		"tools": []any{map[string]any{
			"type": "namespace", "name": "collaboration",
			"tools": []any{map[string]any{
				"type": "function", "name": "spawn_agent", "description": "Spawns an agent.",
				"parameters": map[string]any{"type": "object", "properties": map[string]any{}},
			}},
		}},
	}); err != nil {
		t.Fatalf("write invalid-encrypted-content request: %v", err)
	}
	completed := readWebsocketUntilType(t, downstream, "response.completed")
	completedJSON, _ := json.Marshal(completed)
	if gjson.GetBytes(completedJSON, "response.id").String() != "resp-encrypted-content-stripped" {
		t.Fatalf("unexpected stripped replay completion: %#v", completed)
	}

	first := <-requests
	replay := <-requests
	if gjson.GetBytes(first, "tools.0.name").String() != "collaboration" {
		t.Fatalf("native Codex request changed the collaboration namespace: %s", first)
	}
	if !bytes.Contains(first, []byte(`"encrypted_content"`)) {
		t.Fatalf("first upstream request dropped encrypted content too early: %s", first)
	}
	items := gjson.GetBytes(replay, "input").Array()
	if len(items) != 2 || items[0].Get("type").String() != "compaction" ||
		items[1].Get("type").String() != "message" || handshakes.Load() != 2 {
		t.Fatalf("replay input=%s handshakes=%d, want compaction, message and two handshakes", gjson.GetBytes(replay, "input").Raw, handshakes.Load())
	}
	if items[0].Raw != gjson.GetBytes(first, "input.1").Raw {
		t.Fatalf("replay changed the compaction history: %s", items[0].Raw)
	}
	if items[1].Get("content").String() != "keep going" {
		t.Fatalf("replay changed the retained message: %s", items[1].Raw)
	}
}

func TestNativeCodexWebsocketInvalidEncryptedContentContinuationReplaysTranscript(t *testing.T) {
	t.Parallel()
	const firstResponseID = "resp-encrypted-continuation-first"
	const recoveredResponseID = "resp-encrypted-continuation-recovered"
	const relayContent = "c2a-msg-v1:d29ya2VyIHJlc3VsdA=="
	for _, tc := range []struct {
		name         string
		input        []any
		wantType     string
		wantTextPath string
		wantText     string
		rejectStatus bool
		unnamed      bool
	}{
		{
			name: "relay_agent_message",
			input: []any{map[string]any{
				"type": "agent_message", "id": "amsg_encrypted_continuation",
				"author": "/root/worker", "recipient": "/root",
				"content": []any{map[string]any{"type": "encrypted_content", "encrypted_content": relayContent}},
			}},
			wantType: "agent_message", wantTextPath: "content.0.text", wantText: "worker result",
		},
		{
			name: "encrypted_reasoning",
			input: []any{
				map[string]any{"type": "reasoning", "id": "rs_encrypted_continuation", "encrypted_content": "opaque", "summary": []any{}},
				map[string]any{"type": "message", "role": "user", "content": "continue task"},
			},
			wantType: "message", wantTextPath: "content", wantText: "continue task",
		},
		{
			name: "status_then_encrypted_reasoning", rejectStatus: true,
			input: []any{
				map[string]any{"type": "reasoning", "id": "rs_encrypted_continuation", "status": "completed", "encrypted_content": "opaque", "summary": []any{}},
				map[string]any{"type": "message", "role": "user", "status": "completed", "content": "continue task"},
			},
			wantType: "message", wantTextPath: "content", wantText: "continue task",
		},
		{
			name: "unnamed_rejection", unnamed: true,
			input: []any{
				map[string]any{"type": "reasoning", "id": "rs_encrypted_continuation", "encrypted_content": "opaque", "summary": []any{}},
				map[string]any{"type": "message", "role": "user", "content": "continue task"},
			},
			wantType: "message", wantTextPath: "content", wantText: "continue task",
		},
		{
			name: "status_then_unnamed_rejection", rejectStatus: true, unnamed: true,
			input: []any{
				map[string]any{"type": "reasoning", "id": "rs_encrypted_continuation", "status": "completed", "encrypted_content": "opaque", "summary": []any{}},
				map[string]any{"type": "message", "role": "user", "status": "completed", "content": "continue task"},
			},
			wantType: "message", wantTextPath: "content", wantText: "continue task",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var handshakes atomic.Int32
			validateRequest := func(body []byte, stage string) error {
				request := gjson.ParseBytes(body)
				if !request.IsObject() || request.Get("type").String() != "response.create" || request.Get("model").String() != "gpt-test" {
					return fmt.Errorf("invalid response.create request: %s", body)
				}
				// Removing tools.0 twice would also delete keep_history. Both
				// the incremental attempt and the full replay must retain it.
				tools := request.Get("tools").Array()
				if len(tools) != 1 || tools[0].Get("name").String() != "keep_history" {
					return fmt.Errorf("body rule was skipped or reapplied: %s", body)
				}
				items := request.Get("input").Array()
				if stage == "incremental" {
					if request.Get("previous_response_id").String() != firstResponseID || len(items) != len(tc.input) {
						return fmt.Errorf("continuation did not reuse the first connection incrementally: %s", body)
					}
					if tc.wantType == "agent_message" && items[0].Get("content.0.encrypted_content").String() != relayContent ||
						tc.wantType == "message" && items[0].Get("encrypted_content").String() != "opaque" {
						return fmt.Errorf("encrypted input was repaired before the upstream rejected it: %s", body)
					}
					if tc.rejectStatus && (items[0].Get("status").String() != "completed" || items[1].Get("status").String() != "completed") {
						return fmt.Errorf("input status was removed before the upstream rejected it: %s", body)
					}
					return nil
				}
				if request.Get("previous_response_id").Exists() {
					return fmt.Errorf("new connection received a previous_response_id from the old connection: %s", body)
				}
				wantItems := 1
				switch stage {
				case "replay":
					wantItems = 3
				case "status_replay":
					wantItems = 2 + len(tc.input)
				}
				if len(items) != wantItems || items[0].Get("role").String() != "user" || items[0].Get("content").String() != "original task" {
					return fmt.Errorf("request lost the original task or replay history: %s", body)
				}
				if stage == "first" {
					if tc.rejectStatus && items[0].Get("status").String() != "completed" {
						return fmt.Errorf("first input status was not preserved: %s", body)
					}
					return nil
				}
				if items[1].Get("role").String() != "assistant" || items[1].Get("content.0.text").String() != "first answer" {
					return fmt.Errorf("replay lost the prior assistant output: %s", body)
				}
				last := items[len(items)-1]
				if last.Get("type").String() != tc.wantType || last.Get(tc.wantTextPath).String() != tc.wantText {
					return fmt.Errorf("replay lost or failed to repair the continuation: %s", body)
				}
				if tc.rejectStatus {
					for _, item := range items {
						if item.Get("status").Exists() {
							return fmt.Errorf("replay retained rejected input status: %s", body)
						}
					}
				}
				if stage == "status_replay" {
					if items[2].Get("type").String() != "reasoning" || items[2].Get("encrypted_content").String() != "opaque" {
						return fmt.Errorf("status repair removed encrypted reasoning before it was rejected: %s", body)
					}
					return nil
				}
				for _, item := range items {
					if item.Get("type").String() == "reasoning" || item.Get("encrypted_content").Exists() {
						return fmt.Errorf("replay retained rejected encrypted reasoning: %s", body)
					}
				}
				if tc.wantType == "agent_message" && (last.Get("id").String() != "amsg_encrypted_continuation" ||
					last.Get("author").String() != "/root/worker" || last.Get("recipient").String() != "/root" ||
					last.Get("content.0.type").String() != "input_text" || last.Get("content.0.encrypted_content").Exists()) {
					return fmt.Errorf("replay changed the relay message identity or left its carrier encrypted: %s", body)
				}
				return nil
			}
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Errorf("upgrade continuation websocket: %v", err)
					return
				}
				defer func() { _ = conn.Close() }()
				if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
					t.Errorf("set upstream read deadline: %v", err)
					return
				}
				connection := handshakes.Add(1)
				readRequest := func(stage string) bool {
					_, body, err := conn.ReadMessage()
					if err != nil {
						t.Errorf("read %s request: %v", stage, err)
						return false
					}
					if err := validateRequest(body, stage); err != nil {
						t.Errorf("%s: %v", stage, err)
						// Reject a bad replay instead of allowing a successful
						// completion to hide an invalid upstream request.
						_ = conn.WriteJSON(map[string]any{
							"type": "error", "status": http.StatusBadRequest,
							"error": map[string]any{"type": "invalid_request_error", "code": "invalid_replay", "message": "The replay does not contain the complete conversation."},
						})
						return false
					}
					return true
				}
				rejectEncryptedContent := func() {
					rejection := map[string]any{
						"type": "invalid_request_error", "code": "invalid_encrypted_content",
						"message": "The encrypted content could not be verified.",
					}
					if tc.unnamed {
						rejection = map[string]any{
							"type": "invalid_request_error", "param": "input",
							"message": "The provider rejected this request.",
						}
					}
					_ = conn.WriteJSON(map[string]any{
						"type": "error", "status": http.StatusBadRequest, "error": rejection,
					})
				}
				if connection == 1 {
					if !readRequest("first") {
						return
					}
					if err := conn.WriteJSON(map[string]any{
						"type": "response.completed", "response": map[string]any{
							"id": firstResponseID,
							"output": []any{map[string]any{
								"type": "message", "role": "assistant",
								"content": []any{map[string]any{"type": "output_text", "text": "first answer"}},
							}},
							"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
						},
					}); err != nil {
						t.Errorf("complete first turn: %v", err)
						return
					}
					if !readRequest("incremental") {
						return
					}
					if tc.rejectStatus {
						_ = conn.WriteJSON(map[string]any{
							"type": "error", "status": http.StatusBadRequest,
							"error": map[string]any{
								"type": "invalid_request_error", "code": "unknown_parameter", "param": "input[0].status",
								"message": "Unknown parameter: 'input[0].status'.",
							},
						})
					} else {
						rejectEncryptedContent()
					}
					return
				}
				if tc.rejectStatus && connection == 2 {
					if readRequest("status_replay") {
						rejectEncryptedContent()
					}
					return
				}
				if !readRequest("replay") {
					return
				}
				if err := conn.WriteJSON(map[string]any{
					"type": "response.completed", "response": map[string]any{
						"id": recoveredResponseID, "output": []any{},
						"usage": map[string]any{"input_tokens": 3, "output_tokens": 1, "total_tokens": 4},
					},
				}); err != nil {
					t.Errorf("complete recovered turn: %v", err)
				}
			}))
			defer upstream.Close()

			env := setupProxyTestEnv(t, []testChannel{{
				name: "encrypted-continuation-replay", upstreamProtocol: "codex", websockets: true,
				models: "gpt-test", priority: 100, authType: model.AuthTypeCodexOAuth,
				oauthCredential:    codexProxyTestCredential(t, "at-continuation", "rt-continuation", "account-continuation"),
				customRequestRules: &model.CustomRequestRules{Body: []model.CustomBodyRule{{Action: model.RuleActionRemove, Path: "tools.0"}}},
			}}, map[int]string{0: upstream.URL})
			downstream := dialResponsesWebsocketWithSessionID(t, env.engine, "encrypted-continuation")
			if err := downstream.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatalf("set downstream read deadline: %v", err)
			}
			tools := []any{
				map[string]any{"type": "function", "name": "drop_by_rule", "parameters": map[string]any{"type": "object", "properties": map[string]any{}}},
				map[string]any{"type": "function", "name": "keep_history", "parameters": map[string]any{"type": "object", "properties": map[string]any{}}},
			}
			firstInput := map[string]any{"type": "message", "role": "user", "content": "original task"}
			if tc.rejectStatus {
				firstInput["status"] = "completed"
			}
			if err := downstream.WriteJSON(map[string]any{
				"type": "response.create", "model": "gpt-test",
				"input": []any{firstInput},
				"tools": tools,
			}); err != nil {
				t.Fatalf("write first turn: %v", err)
			}
			readWebsocketUntilType(t, downstream, "response.completed")
			if err := downstream.WriteJSON(map[string]any{
				"type": "response.create", "previous_response_id": firstResponseID, "input": tc.input, "tools": tools,
			}); err != nil {
				t.Fatalf("write continuation: %v", err)
			}
			completed := readWebsocketUntilType(t, downstream, "response.completed")
			response, _ := completed["response"].(map[string]any)
			wantHandshakes := int32(2)
			if tc.rejectStatus {
				wantHandshakes++
			}
			if response["id"] != recoveredResponseID || handshakes.Load() != wantHandshakes {
				t.Fatalf("completion=%#v handshakes=%d, want recovered response on a new connection", completed, handshakes.Load())
			}
		})
	}
}

func TestNativeCodexWebsocketForeignResourceContinuationReplaysTranscript(t *testing.T) {
	t.Parallel()
	const firstResponseID = "resp-foreign-resource-first"
	const recoveredResponseID = "resp-foreign-resource-recovered"
	firstInput := map[string]any{
		"type": "message", "id": "msg_foreign_original", "role": "user", "content": "original task", "status": "completed",
	}
	functionCall := map[string]any{
		"type": "function_call", "id": "fc_foreign_history", "call_id": "call_history",
		"name": "keep_history", "arguments": `{"value":42}`, "status": "completed",
	}
	continuation := []any{
		map[string]any{
			"type": "function_call_output", "id": "fco_foreign_result", "call_id": "call_history",
			"output": "42", "status": "completed",
		},
		map[string]any{
			"type": "message", "id": "msg_foreign_continue", "role": "user", "content": "explain the result", "status": "completed",
		},
	}
	requests := make(chan []byte, 3)
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade foreign-resource websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Errorf("set foreign-resource upstream deadline: %v", err)
			return
		}
		readRequest := func() bool {
			_, body, err := conn.ReadMessage()
			if err != nil {
				t.Errorf("read foreign-resource request: %v", err)
				return false
			}
			requests <- bytes.Clone(body)
			return true
		}
		connection := handshakes.Add(1)
		if !readRequest() {
			return
		}
		if connection == 1 {
			if err := conn.WriteJSON(map[string]any{
				"type": "response.completed", "response": map[string]any{
					"id": firstResponseID, "output": []any{functionCall},
					"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
				},
			}); err != nil {
				t.Errorf("complete foreign-resource first turn: %v", err)
				return
			}
			if readRequest() {
				_ = conn.WriteJSON(map[string]any{
					"type": "error", "status": http.StatusBadRequest,
					"error": map[string]any{
						"type":    "invalid_request_error",
						"message": "The requested item was created under a different Azure OpenAI resource.",
					},
				})
			}
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed", "response": map[string]any{
				"id": recoveredResponseID, "output": []any{},
				"usage": map[string]any{"input_tokens": 3, "output_tokens": 1, "total_tokens": 4},
			},
		})
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "foreign-resource-continuation", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100, authType: model.AuthTypeCodexOAuth,
		oauthCredential:    codexProxyTestCredential(t, "at-foreign-resource", "rt-foreign-resource", "account-foreign-resource"),
		customRequestRules: &model.CustomRequestRules{Body: []model.CustomBodyRule{{Action: model.RuleActionRemove, Path: "tools.0"}}},
	}}, map[int]string{0: upstream.URL})
	downstream := dialResponsesWebsocketWithSessionID(t, env.engine, "foreign-resource-continuation")
	if err := downstream.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set foreign-resource downstream deadline: %v", err)
	}
	tools := []any{
		map[string]any{"type": "function", "name": "drop_by_rule", "parameters": map[string]any{"type": "object", "properties": map[string]any{}}},
		map[string]any{"type": "function", "name": "keep_history", "parameters": map[string]any{"type": "object", "properties": map[string]any{}}},
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "input": []any{firstInput}, "tools": tools,
	}); err != nil {
		t.Fatalf("write foreign-resource first turn: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "previous_response_id": firstResponseID, "input": continuation, "tools": tools,
	}); err != nil {
		t.Fatalf("write foreign-resource continuation: %v", err)
	}
	completed := readWebsocketUntilType(t, downstream, "response.completed")
	response, _ := completed["response"].(map[string]any)
	if response["id"] != recoveredResponseID || handshakes.Load() != 2 {
		t.Fatalf("completion=%#v handshakes=%d, want recovered response on a new connection", completed, handshakes.Load())
	}

	first, incremental, replay := <-requests, <-requests, <-requests
	for _, body := range [][]byte{first, incremental, replay} {
		request := gjson.ParseBytes(body)
		if request.Get("type").String() != "response.create" || request.Get("model").String() != "gpt-test" {
			t.Fatalf("invalid foreign-resource response.create request: %s", body)
		}
		if request.Get("tools.#").Int() != 1 || request.Get("tools.0.name").String() != "keep_history" {
			t.Fatalf("body rule was skipped or reapplied: %s", body)
		}
	}
	if !reflect.DeepEqual(gjson.GetBytes(first, "input").Value(), []any{firstInput}) {
		t.Fatalf("first request changed the original input: %s", first)
	}
	if gjson.GetBytes(incremental, "previous_response_id").String() != firstResponseID ||
		!reflect.DeepEqual(gjson.GetBytes(incremental, "input").Value(), continuation) {
		t.Fatalf("continuation was not sent incrementally before the resource rejection: %s", incremental)
	}
	if gjson.GetBytes(replay, "previous_response_id").Exists() {
		t.Fatalf("new connection retained the previous response ID: %s", replay)
	}
	wantReplay := []any{
		map[string]any{"type": "message", "role": "user", "content": "original task", "status": "completed"},
		map[string]any{
			"type": "function_call", "call_id": "call_history", "name": "keep_history",
			"arguments": `{"value":42}`, "status": "completed",
		},
		map[string]any{"type": "function_call_output", "call_id": "call_history", "output": "42", "status": "completed"},
		map[string]any{"type": "message", "role": "user", "content": "explain the result", "status": "completed"},
	}
	if !reflect.DeepEqual(gjson.GetBytes(replay, "input").Value(), wantReplay) {
		t.Fatalf("resource repair changed more than item IDs or lost conversation history: %s", replay)
	}
}

func TestNativeCodexWebsocketFailsOverToAnotherWebsocketAfterReconnectExhausted(t *testing.T) {
	t.Parallel()
	var primaryHandshakes atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade failing primary websocket: %v", err)
			return
		}
		primaryHandshakes.Add(1)
		defer func() { _ = conn.Close() }()
		_, _, _ = conn.ReadMessage()
		// Close before any semantic event. The first close exercises same-target
		// reconnect; the second must release the attempt loop to another channel.
	}))
	defer primary.Close()

	var fallbackHandshakes atomic.Int32
	fallbackRequest := make(chan map[string]any, 1)
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade fallback websocket: %v", err)
			return
		}
		fallbackHandshakes.Add(1)
		defer func() { _ = conn.Close() }()
		var request map[string]any
		if err := conn.ReadJSON(&request); err != nil {
			t.Errorf("read fallback websocket replay: %v", err)
			return
		}
		fallbackRequest <- request
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-ws-fallback", "output": []any{},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
			},
		})
	}))
	defer fallback.Close()

	env := setupProxyTestEnv(t, []testChannel{
		{name: "failing-native", upstreamProtocol: "codex", websockets: true, models: "gpt-test", priority: 100},
		{name: "fallback-native", upstreamProtocol: "codex", websockets: true, models: "gpt-test", priority: 90},
	}, map[int]string{0: primary.URL, 1: fallback.URL})
	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set websocket-to-websocket failover deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "fail over"}},
	}); err != nil {
		t.Fatalf("write websocket-to-websocket failover request: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")
	request := <-fallbackRequest
	if primaryHandshakes.Load() != 2 || fallbackHandshakes.Load() != 1 {
		t.Fatalf("WS failover handshakes primary=%d fallback=%d, want 2/1", primaryHandshakes.Load(), fallbackHandshakes.Load())
	}
	if _, exists := request["previous_response_id"]; exists {
		t.Fatalf("fallback websocket received stale previous_response_id: %#v", request)
	}
	modelCooldowns, err := env.store.GetAllModelCooldowns(context.Background())
	if err != nil {
		t.Fatalf("get model cooldowns after websocket failover: %v", err)
	}
	if len(modelCooldowns) != 0 {
		t.Fatalf("websocket transport failure created model cooldowns: %v", modelCooldowns)
	}
}

func TestResponsesWebsocketFailsOverBeforeSemanticOutput(t *testing.T) {
	t.Parallel()
	var primaryCalls atomic.Int32
	var fallbackCalls atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		primaryCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"temporarily unavailable"}}`)
	}))
	defer primary.Close()
	fallback := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbackCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"fallback\"}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-fallback\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"fallback\"}]}],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))

	env := setupProxyTestEnv(t, []testChannel{
		{name: "primary", upstreamProtocol: "codex", websockets: true, models: "gpt-test", priority: 100},
		{name: "fallback", upstreamProtocol: "codex", models: "gpt-test", priority: 90},
	}, map[int]string{0: primary.URL, 1: fallback.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set websocket read deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "hi"}},
	}); err != nil {
		t.Fatalf("write websocket request: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")
	if primaryCalls.Load() != 1 || fallbackCalls.Load() != 1 {
		t.Fatalf("upstream calls primary=%d fallback=%d, want 1/1", primaryCalls.Load(), fallbackCalls.Load())
	}
}

/**
 * @brief HTTP 渠道的 Key 仅本轮受限时，在原下游连接上向原生 WebSocket 回放完整历史。
 * @param t 测试上下文。
 */
func TestResponsesWebsocketPromoRestrictionReplaysToNativeFallbackInPlace(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	primary := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-first","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}]}}`+"\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"codex_byok_restricted_by_api_credit_promo"}}`)
	}))
	upgrader := websocket.Upgrader{}
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade fallback: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, request, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("read replay: %v", err)
			return
		}
		body := gjson.ParseBytes(request)
		if body.Get("previous_response_id").Exists() || body.Get("input.#").Int() != 3 ||
			body.Get("input.0.content").String() != "one" || body.Get("input.1.content.0.text").String() != "answer" ||
			body.Get("input.2.content").String() != "two" {
			t.Errorf("unexpected replay: %s", request)
		}
		_ = conn.WriteJSON(map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp-fallback", "output": []any{}}})
	}))
	defer fallback.Close()

	env := setupProxyTestEnv(t, []testChannel{
		{name: "http", upstreamProtocol: "codex", models: "gpt-test", priority: 100},
		{name: "native", upstreamProtocol: "codex", models: "gpt-test", priority: 1, websockets: true},
	}, map[int]string{0: primary.URL, 1: fallback.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, turn := range []struct{ request, id string }{
		{`{"type":"response.create","model":"gpt-test","input":[{"type":"message","role":"user","content":"one"}]}`, "resp-first"},
		{`{"type":"response.create","previous_response_id":"resp-first","input":[{"type":"message","role":"user","content":"two"}]}`, "resp-fallback"},
	} {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(turn.request)); err != nil {
			t.Fatal(err)
		}
		event := readWebsocketUntilType(t, conn, "response.completed")
		response, _ := event["response"].(map[string]any)
		if response["id"] != turn.id {
			t.Fatalf("completion=%v, want %s", event, turn.id)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("HTTP calls=%d, want 2", calls.Load())
	}
}

/**
 * @brief 本地跳过不支持附件的渠道或冷却中的 WS 目标时，保留最近的真实上游错误。
 * @param t 测试上下文。
 */
func TestResponsesWebsocketPromoRestrictionWithSkippedFallbacks(t *testing.T) {
	t.Parallel()
	primary := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"codex_byok_restricted_by_api_credit_promo","message":"restricted"}}`)
	}))
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{}
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		handshakes.Add(1)
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "response.output_text.delta", "delta": "partial"})
	}))
	defer fallback.Close()
	env := setupProxyTestEnv(t, []testChannel{
		{name: "http", upstreamProtocol: "codex", models: "gpt-test"},
		{name: "cursor", authType: model.AuthTypeCursorOAuth, oauthCredential: `{"access_token":"session","api_key":"key"}`, models: "gpt-test"},
		{name: "native", upstreamProtocol: "codex", models: "gpt-test", websockets: true},
	}, map[int]string{0: primary.URL, 1: "https://unused.invalid", 2: fallback.URL})
	const request = `{"type":"response.create","model":"gpt-test","input":[{"role":"user","content":[{"type":"input_text","text":"read"},{"type":"input_file","file_id":"file-example"}]}]}`
	for attempt := 1; attempt <= 3; attempt++ {
		conn := dialResponsesWebsocket(t, env.engine)
		if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
			t.Fatal(err)
		}
		status, code := int64(http.StatusBadRequest), "codex_byok_restricted_by_api_credit_promo"
		if attempt <= 2 {
			readWebsocketUntilType(t, conn, "response.output_text.delta")
			status, code = http.StatusBadGateway, responsesWebsocketInterruptedCode
		}
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		event := gjson.ParseBytes(raw)
		if event.Get("type").String() != "error" || event.Get("status").Int() != status || event.Get("error.code").String() != code {
			t.Fatalf("attempt %d: unexpected error %s", attempt, raw)
		}
	}
	if handshakes.Load() != 2 {
		t.Fatalf("handshakes=%d, want 2", handshakes.Load())
	}
}

func TestResponsesWebsocketRetryableErrorReplaysTranscriptToNativeFallback(t *testing.T) {
	t.Parallel()
	var primaryCalls atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		call := primaryCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if call == 1 {
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-http-first","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"first answer"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"temporarily unavailable"}}`)
	}))
	defer primary.Close()

	var secondaryCalls atomic.Int32
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondaryCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"secondary temporarily unavailable"}}`)
	}))
	defer secondary.Close()

	var fallbackHandshakes atomic.Int32
	fallbackRequests := make(chan map[string]any, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade native fallback websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		fallbackHandshakes.Add(1)
		var request map[string]any
		if err := conn.ReadJSON(&request); err != nil {
			t.Errorf("read native fallback replay: %v", err)
			return
		}
		fallbackRequests <- request
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-native-replay", "output": []any{},
				"usage": map[string]any{"input_tokens": 3, "output_tokens": 1, "total_tokens": 4},
			},
		})
	}))
	defer fallback.Close()

	env := setupProxyTestEnv(t, []testChannel{
		{name: "http-primary", upstreamProtocol: "codex", models: "gpt-test", priority: 100},
		{name: "http-secondary", upstreamProtocol: "codex", models: "gpt-test", priority: 90},
		{name: "native-fallback", upstreamProtocol: "codex", websockets: true, models: "gpt-test", priority: 1},
	}, map[int]string{0: primary.URL, 1: secondary.URL, 2: fallback.URL})
	env.server.client = primary.Client()

	appServer := httptest.NewServer(env.engine)
	defer appServer.Close()

	first := dialResponsesWebsocketAtURL(
		t,
		appServer.URL,
		"test-api-key",
		"/v1/responses",
		http.Header{"Session-Id": []string{"retryable-replay"}},
	)
	if err := first.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set first websocket deadline: %v", err)
	}
	if err := first.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "one"}},
	}); err != nil {
		t.Fatalf("write first turn: %v", err)
	}
	readWebsocketUntilType(t, first, "response.completed")
	if err := first.WriteJSON(map[string]any{
		"type": "response.create", "previous_response_id": "resp-http-first",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "two"}},
	}); err != nil {
		t.Fatalf("write failing second turn: %v", err)
	}
	var retryEvent map[string]any
	if err := first.ReadJSON(&retryEvent); err != nil {
		t.Fatalf("read retry event: %v", err)
	}
	if retryEvent["type"] != "error" || retryEvent["status"] != float64(http.StatusBadGateway) {
		t.Fatalf("retry event=%#v, want 502 error", retryEvent)
	}
	errorObject, ok := retryEvent["error"].(map[string]any)
	if !ok || errorObject["type"] != "server_error" || errorObject["code"] != "upstream_unavailable" {
		t.Fatalf("retry error payload=%#v, want server_error/upstream_unavailable", retryEvent["error"])
	}
	_, _, closeErrRaw := first.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(closeErrRaw, &closeErr) || closeErr.Code != websocket.CloseInternalServerErr {
		t.Fatalf("first websocket close=%v, want code %d", closeErrRaw, websocket.CloseInternalServerErr)
	}
	_ = first.Close()
	if secondaryCalls.Load() != 1 || fallbackHandshakes.Load() != 0 {
		t.Fatalf(
			"secondary calls=%d native fallback handshakes=%d before reconnect, want 1/0",
			secondaryCalls.Load(),
			fallbackHandshakes.Load(),
		)
	}

	reconnected := dialResponsesWebsocketAtURL(
		t,
		appServer.URL,
		"test-api-key",
		"/v1/responses",
		http.Header{"Session-Id": []string{"retryable-replay"}},
	)
	defer func() { _ = reconnected.Close() }()
	if err := reconnected.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set replay websocket deadline: %v", err)
	}
	if err := reconnected.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "one"},
			map[string]any{"type": "message", "role": "assistant", "content": []any{
				map[string]any{"type": "output_text", "text": "first answer"},
			}},
			map[string]any{"type": "message", "role": "user", "content": "two"},
		},
	}); err != nil {
		t.Fatalf("write full replay request: %v", err)
	}
	readWebsocketUntilType(t, reconnected, "response.completed")

	request := <-fallbackRequests
	if fallbackHandshakes.Load() != 1 || primaryCalls.Load() != 2 || secondaryCalls.Load() != 1 {
		t.Fatalf(
			"fallback handshakes=%d primary calls=%d secondary calls=%d, want 1/2/1",
			fallbackHandshakes.Load(),
			primaryCalls.Load(),
			secondaryCalls.Load(),
		)
	}
	if _, exists := request["previous_response_id"]; exists {
		t.Fatalf("native fallback replay leaked previous_response_id: %#v", request)
	}
	input, ok := request["input"].([]any)
	if !ok || len(input) != 3 {
		t.Fatalf("native fallback replay input=%#v, want full three-item transcript", request["input"])
	}
}

func TestNativeCodexWebsocketRejectedHandshakeFallsBackToSameChannelHTTP(t *testing.T) {
	t.Parallel()

	const clientUserAgent = "codex_exec/0.177.1 (Mac OS 27.2.1; arm64) unknown (codex_exec; 0.177.1)"
	var websocketCalls atomic.Int32
	var httpCalls atomic.Int32
	longInputID := strings.Repeat("fallback-item-", 8)
	longCollisionID := strings.Repeat("a", codexInputItemIDLimit-2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.UserAgent() != clientUserAgent || r.Header.Get("Originator") != "codex_exec" || r.Header.Values("Version") != nil {
			t.Errorf("%s changed codex exec identity: User-Agent=%q Originator=%q Version=%q", r.Method, r.UserAgent(), r.Header.Get("Originator"), r.Header.Values("Version"))
		}
		if websocket.IsWebSocketUpgrade(r) {
			websocketCalls.Add(1)
			if got := r.Header.Get("X-Codex-Window-Id"); got != "" {
				t.Errorf("HTTP-only window header reached WebSocket: %q", got)
			}
			if r.Header.Get("X-Codex-Turn-State") != "turn-state" || r.Header.Get("X-ResponsesAPI-Include-Timing-Metrics") != "true" {
				t.Errorf("websocket-only headers missing from handshake: %v", r.Header)
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Codex-Primary-Used-Percent", "100")
			w.Header().Set("X-Codex-Primary-Window-Minutes", "10080")
			w.Header().Set("X-Codex-Primary-Reset-After-Seconds", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"websocket quota exhausted"}}`)
			return
		}
		httpCalls.Add(1)
		for _, name := range []string{"OpenAI-Beta", "X-ResponsesAPI-Include-Timing-Metrics"} {
			if got := r.Header.Get(name); got != "" {
				t.Errorf("websocket-only header leaked into HTTP fallback: %s=%q; headers=%v", name, got, r.Header)
			}
		}
		if got := r.Header.Get("X-Codex-Turn-State"); got != "turn-state" {
			t.Errorf("HTTP fallback X-Codex-Turn-State=%q, want %q; headers=%v", got, "turn-state", r.Header)
		}
		// Codex OAuth 发送账号作用域映射后的窗口 ID，代数后缀保持不变。
		if got := r.Header.Get("X-Codex-Window-Id"); got == "019a3c5e-7f21-7c3a-9b4d-2f6e8a1c0d11:0" || !strings.HasSuffix(got, ":0") {
			t.Errorf("HTTP fallback X-Codex-Window-Id=%q, want account-scoped <id>:0", got)
		}
		// WS 降级到 HTTP 后与官方 ChatGPT 登录的 HTTP 请求一致：请求体 zstd 压缩。
		if got := r.Header.Get("Content-Encoding"); got != "zstd" {
			t.Errorf("HTTP fallback Content-Encoding=%q, want zstd", got)
		}
		body, err := readTestUpstreamRequestBody(r)
		if err != nil || !json.Valid(body) {
			t.Errorf("same-channel HTTP replay body=%q err=%v", body, err)
		}
		if gjson.GetBytes(body, "generate").Exists() {
			t.Errorf("websocket-only generate leaked into HTTP fallback: %s", body)
		}
		if got := gjson.GetBytes(body, "stream_options.reasoning_summary_delivery").String(); got != "sequential_cutoff" {
			t.Errorf("HTTP fallback reasoning summary delivery=%q, want sequential_cutoff: %s", got, body)
		}
		if gjson.GetBytes(body, "stream_options.include_usage").Exists() {
			t.Errorf("unsupported include_usage leaked into HTTP fallback: %s", body)
		}
		if got := gjson.GetBytes(body, "input.0.id").String(); len([]rune(got)) != codexInputItemIDLimit || !strings.HasPrefix(got, "msg_") {
			t.Errorf("HTTP fallback message id=%q, want msg_ prefix and length %d", got, codexInputItemIDLimit)
		}
		if got := gjson.GetBytes(body, "input.1.id").String(); got != "rs_item_reasoning" {
			t.Errorf("HTTP fallback reasoning id=%q, want rs_ prefix", got)
		}
		if got := gjson.GetBytes(body, "input.2.id").String(); got != "fc_item_function_call" {
			t.Errorf("HTTP fallback function call id=%q, want fc_ prefix", got)
		}
		if got := gjson.GetBytes(body, "input.4.id").String(); got != "ctc_item_custom_call" {
			t.Errorf("HTTP fallback custom tool call id=%q, want ctc_ prefix", got)
		}
		if got := gjson.GetBytes(body, "input.5.id").String(); got != "ctco_item_custom_output" {
			t.Errorf("HTTP fallback custom tool output id=%q, want ctco_ prefix", got)
		}
		collisionID := gjson.GetBytes(body, "input.6.id").String()
		preservedID := gjson.GetBytes(body, "input.7.id").String()
		if preservedID != "msg_collision" {
			t.Errorf("HTTP fallback valid message id=%q, want preserved msg_collision", preservedID)
		}
		if collisionID == preservedID || !strings.HasPrefix(collisionID, "msg_") ||
			len([]rune(collisionID)) > codexInputItemIDLimit {
			t.Errorf("HTTP fallback colliding message id=%q, want unique bounded msg_ id", collisionID)
		}
		longNormalizedID := gjson.GetBytes(body, "input.8.id").String()
		longPrefixedID := gjson.GetBytes(body, "input.9.id").String()
		if longNormalizedID == longPrefixedID ||
			len([]rune(longNormalizedID)) != codexInputItemIDLimit ||
			len([]rune(longPrefixedID)) != codexInputItemIDLimit ||
			!strings.HasPrefix(longNormalizedID, "msg_") ||
			!strings.HasPrefix(longPrefixedID, "msg_") {
			t.Errorf(
				"HTTP fallback long colliding ids=(%q, %q), want distinct bounded msg_ ids",
				longNormalizedID,
				longPrefixedID,
			)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-http-fallback\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "same-channel-fallback", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100, authType: model.AuthTypeCodexOAuth,
		oauthCredential: codexProxyTestCredential(t, "at-fallback", "rt-fallback", "account-fallback"),
	}}, map[int]string{0: upstream.URL})
	env.server.client = upstream.Client()
	downstream := dialResponsesWebsocketWithTokenAndHeaders(
		t,
		env.engine,
		"test-api-key",
		http.Header{
			"User-Agent":                            []string{clientUserAgent},
			"Originator":                            []string{"codex_exec"},
			"OpenAI-Beta":                           []string{"other-feature"},
			"X-Codex-Turn-State":                    []string{"turn-state"},
			"X-Codex-Window-Id":                     []string{"019a3c5e-7f21-7c3a-9b4d-2f6e8a1c0d11:0"},
			"X-ResponsesAPI-Include-Timing-Metrics": []string{"true"},
		},
	)
	if err := downstream.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set same-channel fallback deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "generate": true,
		"stream_options": map[string]any{
			"reasoning_summary_delivery": "sequential_cutoff",
			"include_usage":              true,
		},
		"input": []any{
			map[string]any{"type": "message", "id": longInputID, "role": "user", "content": "fallback"},
			map[string]any{"type": "reasoning", "id": "item_reasoning", "summary": []any{}},
			map[string]any{
				"type": "function_call", "id": "item_function_call", "call_id": "call-function-1",
				"name": "lookup", "arguments": "{}",
			},
			map[string]any{
				"type": "function_call_output", "call_id": "call-function-1", "output": "done",
			},
			map[string]any{
				"type": "custom_tool_call", "id": "item_custom_call", "call_id": "call-custom-1",
				"name": "apply_patch", "input": "{}",
			},
			map[string]any{
				"type": "custom_tool_call_output", "id": "item_custom_output",
				"call_id": "call-custom-1", "output": "done",
			},
			map[string]any{"type": "message", "id": "collision", "role": "user", "content": "normalize"},
			map[string]any{"type": "message", "id": "msg_collision", "role": "user", "content": "preserve"},
			map[string]any{"type": "message", "id": longCollisionID, "role": "user", "content": "long normalize"},
			map[string]any{"type": "message", "id": "msg_" + longCollisionID, "role": "user", "content": "long prefixed"},
		},
	}); err != nil {
		t.Fatalf("write same-channel fallback request: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")
	if websocketCalls.Load() != 1 || httpCalls.Load() != 1 {
		t.Fatalf("same-channel calls websocket=%d http=%d, want 1/1", websocketCalls.Load(), httpCalls.Load())
	}
	entry := waitForProxyLog(t, env, "gpt-test")
	if entry.UpstreamWebsocket {
		t.Fatal("HTTP fallback log must not be marked as upstream websocket")
	}
	configs, err := env.store.ListConfigs(context.Background())
	if err != nil || len(configs) != 1 {
		t.Fatalf("list persisted rejected-handshake quota channel = (%#v, %v)", configs, err)
	}
	persistedCredential, err := codexauth.ParseCredential([]byte(configs[0].OAuthCredential))
	if err != nil || persistedCredential.PassiveUsage == nil || len(persistedCredential.PassiveUsage.Windows) != 1 ||
		persistedCredential.PassiveUsage.Windows[0].UsedPercent != 100 {
		t.Fatalf("persisted rejected-handshake quota = (%#v, %v)", persistedCredential, err)
	}
}

/**
 * @brief 验证握手 EOF 只回退一次 HTTP，并保留 HTTP 的成功或错误响应。
 * @param t Go 测试上下文。
 */
func TestNativeCodexWebsocketEOFHandshakeFallsBackToSameChannelHTTP(t *testing.T) {
	t.Parallel()
	t.Run("http_success", func(t *testing.T) {
		testNativeCodexWebsocketEOFHandshakeFallback(t, http.StatusOK)
	})
	t.Run("http_rejected", func(t *testing.T) {
		testNativeCodexWebsocketEOFHandshakeFallback(t, http.StatusBadRequest)
	})
}

/**
 * @brief 通过 WebSocket 代理入口验证握手 EOF 后实际 HTTP 响应。
 * @param t Go 测试上下文。
 * @param httpStatus HTTP 上游返回的状态码。
 */
func testNativeCodexWebsocketEOFHandshakeFallback(t *testing.T, httpStatus int) {
	t.Helper()
	var websocketCalls atomic.Int32
	var httpCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			websocketCalls.Add(1)
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Error("response writer does not support hijacking")
				return
			}
			conn, _, err := hijacker.Hijack()
			if err != nil {
				t.Errorf("hijack websocket handshake: %v", err)
				return
			}
			_ = conn.Close()
			return
		}
		httpCalls.Add(1)
		if httpStatus == http.StatusBadRequest {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(httpStatus)
			_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","code":"invalid_input","message":"upstream rejected input","param":"input"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-eof-fallback\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "eof-handshake-fallback", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	env.server.client = upstream.Client()
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set EOF fallback deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "fallback"}},
	}); err != nil {
		t.Fatalf("write EOF fallback request: %v", err)
	}
	if httpStatus == http.StatusBadRequest {
		_, event, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read EOF fallback error: %v", err)
		}
		if gjson.GetBytes(event, "type").String() != "error" ||
			gjson.GetBytes(event, "status").Int() != int64(httpStatus) ||
			gjson.GetBytes(event, "error.code").String() != "invalid_input" ||
			gjson.GetBytes(event, "error.message").String() != "upstream rejected input" {
			t.Fatalf("EOF fallback error did not preserve the upstream rejection: %s", event)
		}
	} else {
		readWebsocketUntilType(t, conn, "response.completed")
	}
	if websocketCalls.Load() != 1 || httpCalls.Load() != 1 {
		t.Fatalf("EOF fallback calls websocket=%d http=%d, want 1/1", websocketCalls.Load(), httpCalls.Load())
	}
	entry := waitForProxyLog(t, env, "gpt-test")
	if entry.UpstreamWebsocket || entry.StatusCode != httpStatus {
		t.Fatalf("EOF fallback log got upstream_websocket=%t status=%d, want false/%d", entry.UpstreamWebsocket, entry.StatusCode, httpStatus)
	}
}

func TestNativeCodexWebsocketReconnectRejectionFallsBackToSameChannelHTTP(t *testing.T) {
	t.Parallel()
	var websocketHandshakes atomic.Int32
	var httpCalls atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			httpCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-http-after-reconnect\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		if websocketHandshakes.Add(1) > 1 {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade reconnect fallback websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read first request: %v", err)
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{"id": "resp-first", "output": []any{}, "usage": map[string]any{
				"input_tokens": 1, "output_tokens": 1, "total_tokens": 2,
			}},
		})
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read second request: %v", err)
			return
		}
		// Drop the reused connection before semantic output. The internal reconnect
		// is rejected, so the same selected channel must replay over HTTP.
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "reconnect-http-fallback", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	env.server.client = upstream.Client()
	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set reconnect fallback deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "first"}},
	}); err != nil {
		t.Fatalf("write first request: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "previous_response_id": "resp-first",
		"input": []any{map[string]any{"role": "user", "content": "second"}},
	}); err != nil {
		t.Fatalf("write second request: %v", err)
	}
	completed := readWebsocketUntilType(t, downstream, "response.completed")
	response, _ := completed["response"].(map[string]any)
	if response["id"] != "resp-http-after-reconnect" {
		t.Fatalf("second response did not use HTTP fallback: %#v", completed)
	}
	if websocketHandshakes.Load() != 2 || httpCalls.Load() != 1 {
		t.Fatalf("reconnect fallback calls ws=%d http=%d, want 2/1", websocketHandshakes.Load(), httpCalls.Load())
	}
}

func TestNativeCodexWebsocketMessageTooBigDoesNotFailOver(t *testing.T) {
	t.Parallel()
	var primaryHandshakes atomic.Int32
	var fallbackCalls atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHandshakes.Add(1)
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade message-too-big websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read message-too-big request: %v", err)
			return
		}
		_ = conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseMessageTooBig, "upstream websocket message too big"),
			time.Now().Add(time.Second),
		)
	}))
	defer primary.Close()
	fallback := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbackCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-should-not-run","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
	}))

	env := setupProxyTestEnv(t, []testChannel{
		{name: "message-too-big-primary", upstreamProtocol: "codex", websockets: true, models: "gpt-test", priority: 100},
		{name: "message-too-big-fallback", upstreamProtocol: "codex", models: "gpt-test", priority: 90},
	}, map[int]string{0: primary.URL, 1: fallback.URL})
	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set message-too-big downstream deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "too large"}},
	}); err != nil {
		t.Fatalf("write message-too-big request: %v", err)
	}
	_, _, err := downstream.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != websocket.CloseMessageTooBig {
		t.Fatalf("downstream error=%v, want websocket close %d", err, websocket.CloseMessageTooBig)
	}
	if primaryHandshakes.Load() != 1 {
		t.Fatalf("message-too-big websocket handshakes=%d, want 1 without reconnect", primaryHandshakes.Load())
	}
	if fallbackCalls.Load() != 0 {
		t.Fatalf("message-too-big request failed over %d times", fallbackCalls.Load())
	}
}

func TestNativeCodexWebsocketMessageTooBigAfterOutputClosesDownstream(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade committed message-too-big websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read committed message-too-big request: %v", err)
			return
		}
		if err := conn.WriteJSON(map[string]any{
			"type": "response.output_text.delta", "delta": "partial",
		}); err != nil {
			t.Errorf("write committed message-too-big delta: %v", err)
			return
		}
		_ = conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseMessageTooBig, "upstream websocket message too big"),
			time.Now().Add(time.Second),
		)
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "committed-message-too-big", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set committed message-too-big deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "too large after output"}},
	}); err != nil {
		t.Fatalf("write committed message-too-big request: %v", err)
	}
	var delta map[string]any
	if err := downstream.ReadJSON(&delta); err != nil {
		t.Fatalf("read committed message-too-big delta: %v", err)
	}
	if delta["type"] != "response.output_text.delta" {
		t.Fatalf("unexpected event before committed message-too-big close: %#v", delta)
	}
	_, _, err := downstream.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(err, &closeErr) || closeErr.Code != websocket.CloseMessageTooBig {
		t.Fatalf("downstream error after output=%v, want websocket close %d", err, websocket.CloseMessageTooBig)
	}
}

func TestNativeCodexWebsocketUsesChannelHTTPProxy(t *testing.T) {
	t.Parallel()
	var proxyCalls atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("proxied upstream upgrade: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("proxied upstream read frame: %v", err)
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-proxy", "output": []any{},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
			},
		})
	}))
	defer upstream.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalls.Add(1)
		if r.Method != http.MethodConnect {
			t.Errorf("proxy method=%q, want CONNECT", r.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		upstreamConn, err := net.Dial("tcp", r.Host)
		if err != nil {
			t.Errorf("proxy dial target %q: %v", r.Host, err)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			_ = upstreamConn.Close()
			t.Error("proxy response writer cannot hijack")
			return
		}
		clientConn, _, err := hijacker.Hijack()
		if err != nil {
			_ = upstreamConn.Close()
			t.Errorf("proxy hijack: %v", err)
			return
		}
		_, _ = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		go func() {
			defer func() { _ = clientConn.Close() }()
			defer func() { _ = upstreamConn.Close() }()
			_, _ = io.Copy(upstreamConn, clientConn)
		}()
		_, _ = io.Copy(clientConn, upstreamConn)
	}))
	defer proxy.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "proxied-native", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	configs, err := env.store.ListConfigs(context.Background())
	if err != nil || len(configs) != 1 {
		t.Fatalf("list proxied channel: configs=%d err=%v", len(configs), err)
	}
	configs[0].ProxyURL = proxy.URL
	if _, err := env.store.UpdateConfig(context.Background(), configs[0].ID, configs[0]); err != nil {
		t.Fatalf("set channel proxy: %v", err)
	}
	env.server.InvalidateChannelListCache()

	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set proxied downstream deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "through proxy"}},
	}); err != nil {
		t.Fatalf("write proxied request: %v", err)
	}
	readWebsocketUntilType(t, downstream, "response.completed")
	if proxyCalls.Load() != 1 {
		t.Fatalf("channel proxy calls=%d, want 1", proxyCalls.Load())
	}
}

func TestResponsesWebsocketDoesNotFailOverAfterSemanticOutput(t *testing.T) {
	t.Parallel()
	var fallbackCalls atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
	}))
	defer primary.Close()
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbackCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer fallback.Close()

	env := setupProxyTestEnv(t, []testChannel{
		{name: "primary", upstreamProtocol: "codex", models: "gpt-test", priority: 100},
		{name: "fallback", upstreamProtocol: "codex", websockets: true, models: "gpt-test", priority: 90},
	}, map[int]string{0: primary.URL, 1: fallback.URL})
	env.server.client = primary.Client()
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set websocket read deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "hi"}},
	}); err != nil {
		t.Fatalf("write websocket request: %v", err)
	}

	var event map[string]any
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatalf("read partial websocket event: %v", err)
	}
	if event["type"] != "response.output_text.delta" {
		t.Fatalf("first event=%#v, want output delta", event)
	}
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatalf("read terminal websocket error: %v", err)
	}
	errorObject, _ := event["error"].(map[string]any)
	if event["type"] != "error" || event["status"] != float64(http.StatusBadGateway) ||
		errorObject["type"] != "server_error" || errorObject["code"] != responsesWebsocketInterruptedCode {
		t.Fatalf("terminal event=%#v, want interrupted-stream client retry", event)
	}
	_, _, errClose := conn.ReadMessage()
	var closeErr *websocket.CloseError
	if !errors.As(errClose, &closeErr) || closeErr.Code != websocket.CloseInternalServerErr {
		t.Fatalf("terminal close error=%v, want websocket 1011", errClose)
	}
	if fallbackCalls.Load() != 0 {
		t.Fatalf("fallback called %d times after committed output", fallbackCalls.Load())
	}
}

func TestNativeCodexWebsocketAbnormalCloseRequiresTwoPhysicalConnectionsBeforeTargetCooldown(t *testing.T) {
	t.Parallel()

	testNativeCodexWebsocketTransportFailureRequiresTwoPhysicalConnectionsBeforeTargetCooldown(
		t,
		"1006",
		func(conn *websocket.Conn) error { return conn.UnderlyingConn().Close() },
	)
}

func TestNativeCodexWebsocketInterruptedEventRequiresTwoPhysicalConnectionsBeforeTargetCooldown(t *testing.T) {
	t.Parallel()

	testNativeCodexWebsocketTransportFailureRequiresTwoPhysicalConnectionsBeforeTargetCooldown(
		t,
		responsesWebsocketInterruptedCode,
		func(conn *websocket.Conn) error {
			return conn.WriteJSON(map[string]any{
				"type":   "error",
				"status": http.StatusBadGateway,
				"error": map[string]any{
					"type":    "server_error",
					"code":    responsesWebsocketInterruptedCode,
					"message": responsesWebsocketInterruptedMessage,
				},
			})
		},
	)
}

func testNativeCodexWebsocketTransportFailureRequiresTwoPhysicalConnectionsBeforeTargetCooldown(
	t *testing.T,
	failureName string,
	interrupt func(*websocket.Conn) error,
) {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var primaryHandshakes atomic.Int32
	primaryRecoveryBodies := make(chan []byte, 1)
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade %s websocket: %v", failureName, err)
			return
		}
		defer func() { _ = conn.Close() }()
		connection := primaryHandshakes.Add(1)
		_, payload, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("read %s request: %v", failureName, err)
			return
		}
		if connection > 2 {
			for _, item := range gjson.GetBytes(payload, "input").Array() {
				if item.Get("type").String() != "reasoning" {
					continue
				}
				missingID := item.Get("id").String()
				_ = conn.WriteJSON(map[string]any{
					"type": "error", "status": http.StatusNotFound,
					"error": map[string]any{
						"type": "invalid_request_error", "code": nil,
						"message": "Item with id '" + missingID + "' not found. Items are not persisted when store is set to false.",
						"param":   "input",
					},
				})
				return
			}
			primaryRecoveryBodies <- bytes.Clone(payload)
			_ = conn.WriteJSON(map[string]any{
				"type": "response.completed",
				"response": map[string]any{
					"id": "resp-primary-recovered", "status": "completed", "output": []any{},
					"usage": map[string]any{"input_tokens": 2, "output_tokens": 1, "total_tokens": 3},
				},
			})
			return
		}
		if err := conn.WriteJSON(map[string]any{
			"type": "response.output_text.delta", "delta": "partial",
		}); err != nil {
			t.Errorf("write %s delta: %v", failureName, err)
			return
		}
		if err := interrupt(conn); err != nil {
			t.Errorf("interrupt %s websocket: %v", failureName, err)
		}
	}))
	defer primary.Close()

	var fallbackCalls atomic.Int32
	fallbackBodies := make(chan []byte, 1)
	fallback := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read fallback request: %v", err)
			return
		}
		fallbackBodies <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"fallback\"}\n\n")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-fallback","status":"completed","output":[{"type":"reasoning","id":"rs_http_fallback_1","summary":[]},{"type":"reasoning","id":"rs_http_fallback_2","summary":[]},{"type":"function_call","id":"fc_http_fallback","call_id":"call_http_fallback","name":"lookup","arguments":"{}"},{"type":"message","id":"msg_http_fallback","status":"completed","role":"assistant","content":[{"type":"output_text","text":"use the tool"}]}]}}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer fallback.Close()

	env := setupProxyTestEnv(t, []testChannel{
		{name: "abnormal-close-native", upstreamProtocol: "codex", websockets: true, models: "gpt-test", priority: 100},
		{name: "healthy-http-fallback", upstreamProtocol: "codex", models: "gpt-test", priority: 90},
	}, map[int]string{0: primary.URL, 1: fallback.URL})
	request := map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "full replay"}},
	}
	readInterruptedTurn := func(conn *websocket.Conn) {
		t.Helper()
		if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatalf("set %s deadline: %v", failureName, err)
		}
		if err := conn.WriteJSON(request); err != nil {
			t.Fatalf("write %s request: %v", failureName, err)
		}

		var event map[string]any
		if err := conn.ReadJSON(&event); err != nil {
			t.Fatalf("read partial event: %v", err)
		}
		if event["type"] != "response.output_text.delta" {
			t.Fatalf("first event=%#v, want output delta", event)
		}
		if err := conn.ReadJSON(&event); err != nil {
			t.Fatalf("read interrupted event: %v", err)
		}
		errorObject, _ := event["error"].(map[string]any)
		if event["type"] != "error" || event["status"] != float64(http.StatusBadGateway) ||
			errorObject["code"] != responsesWebsocketInterruptedCode {
			t.Fatalf("terminal event=%#v, want 502 error", event)
		}
		_, _, closeReadErr := conn.ReadMessage()
		var closeErr *websocket.CloseError
		if !errors.As(closeReadErr, &closeErr) || closeErr.Code != websocket.CloseInternalServerErr {
			t.Fatalf("terminal close=%v, want websocket 1011", closeReadErr)
		}
		waitForResponsesWebsocketAttachments(t, env.server.responsesExecutionSessions, 0)
	}
	assertNoModelCooldown := func() {
		t.Helper()
		cooldowns, err := env.store.GetAllModelCooldowns(context.Background())
		if err != nil {
			t.Fatalf("get model cooldowns: %v", err)
		}
		if len(cooldowns) != 0 {
			t.Fatalf("native websocket %s created model cooldowns: %v", failureName, cooldowns)
		}
	}

	first := dialResponsesWebsocketWithSessionID(t, env.engine, "two-physical-failures-a")
	readInterruptedTurn(first)
	if primaryHandshakes.Load() != 1 || fallbackCalls.Load() != 0 {
		t.Fatalf("after first %s primary/fallback=%d/%d, want 1/0", failureName, primaryHandshakes.Load(), fallbackCalls.Load())
	}
	assertNoModelCooldown()

	entry := waitForProxyLog(t, env, "gpt-test")
	if entry.StatusCode != util.StatusStreamIncomplete {
		t.Fatalf("proxy log status=%d message=%q, want %d", entry.StatusCode, entry.Message, util.StatusStreamIncomplete)
	}
	if !entry.UpstreamWebsocket {
		t.Fatal("proxy log did not mark native upstream websocket")
	}

	second := dialResponsesWebsocketWithSessionID(t, env.engine, "two-physical-failures-b")
	readInterruptedTurn(second)
	if primaryHandshakes.Load() != 2 || fallbackCalls.Load() != 0 {
		t.Fatalf("after second %s primary/fallback=%d/%d, want 2/0", failureName, primaryHandshakes.Load(), fallbackCalls.Load())
	}
	assertNoModelCooldown()

	third := dialResponsesWebsocketWithSessionID(t, env.engine, "two-physical-failures-b")
	defer func() { _ = third.Close() }()
	if err := third.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set fallback deadline: %v", err)
	}
	if err := third.WriteJSON(request); err != nil {
		t.Fatalf("write fallback replay request: %v", err)
	}
	readWebsocketUntilType(t, third, "response.completed")
	if primaryHandshakes.Load() != 2 || fallbackCalls.Load() != 1 {
		t.Fatalf("after target cooldown primary/fallback=%d/%d, want 2/1", primaryHandshakes.Load(), fallbackCalls.Load())
	}
	fallbackBody := <-fallbackBodies
	if gjson.GetBytes(fallbackBody, "previous_response_id").Exists() ||
		gjson.GetBytes(fallbackBody, "input.0.content").String() != "full replay" {
		t.Fatalf("fallback did not receive full replay: %s", fallbackBody)
	}

	tracker := env.server.responsesExecutionSessions.websocketFailures
	tracker.mu.Lock()
	if len(tracker.states) == 0 {
		tracker.mu.Unlock()
		t.Fatal("native websocket target cooldown state was not recorded")
	}
	for target, state := range tracker.states {
		state.cooldownUntil = time.Now().Add(-time.Second)
		tracker.states[target] = state
	}
	tracker.mu.Unlock()

	if err := third.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set recovered native deadline: %v", err)
	}
	if err := third.WriteJSON(map[string]any{
		"type": "response.create", "previous_response_id": "resp-fallback",
		"input": []any{map[string]any{
			"type": "function_call_output", "call_id": "call_http_fallback", "output": "done",
		}},
	}); err != nil {
		t.Fatalf("write request after native cooldown expiry: %v", err)
	}
	completed := readWebsocketUntilType(t, third, "response.completed")
	completedJSON, _ := json.Marshal(completed)
	if got := gjson.GetBytes(completedJSON, "response.id").String(); got != "resp-primary-recovered" {
		t.Fatalf("recovered native completion id=%q, want resp-primary-recovered", got)
	}
	if primaryHandshakes.Load() != 3 || fallbackCalls.Load() != 1 {
		t.Fatalf("after cooldown expiry primary/fallback=%d/%d, want 3/1", primaryHandshakes.Load(), fallbackCalls.Load())
	}
	recoveryBody := <-primaryRecoveryBodies
	if gjson.GetBytes(recoveryBody, "previous_response_id").Exists() ||
		gjson.GetBytes(recoveryBody, "input.#").Int() != 4 {
		t.Fatalf("recovered native request was not a new first request: %s", recoveryBody)
	}
	if got := gjson.GetBytes(recoveryBody, `input.#(type=="reasoning")`).Raw; got != "" {
		t.Fatalf("recovered native request retained non-portable reasoning: %s", recoveryBody)
	}
	if got := gjson.GetBytes(recoveryBody, `input.#(id=="fc_http_fallback").id`).String(); got != "fc_http_fallback" {
		t.Fatalf("recovered native request lost function call id: %s", recoveryBody)
	}
	if got := gjson.GetBytes(recoveryBody, `input.#(id=="msg_http_fallback").id`).String(); got != "msg_http_fallback" {
		t.Fatalf("recovered native request lost assistant message id: %s", recoveryBody)
	}
}

func TestNativeCodexWebsocketCompletedTurnResetsAbnormalCloseStreak(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var primaryHandshakes atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade reset-streak websocket: %v", err)
			return
		}
		connection := primaryHandshakes.Add(1)
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read reset-streak request: %v", err)
			_ = conn.Close()
			return
		}
		if connection%2 == 1 {
			_ = conn.WriteJSON(map[string]any{
				"type": "response.output_text.delta", "delta": "partial",
			})
			_ = conn.UnderlyingConn().Close()
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-reset", "status": "completed", "output": []any{},
			},
		})
		_ = conn.Close()
	}))
	defer primary.Close()

	var fallbackCalls atomic.Int32
	fallback := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallbackCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"unexpected-fallback\",\"status\":\"completed\",\"output\":[]}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer fallback.Close()

	env := setupProxyTestEnv(t, []testChannel{
		{name: "reset-streak-native", upstreamProtocol: "codex", websockets: true, models: "gpt-test", priority: 100},
		{name: "must-not-run", upstreamProtocol: "codex", models: "gpt-test", priority: 90},
	}, map[int]string{0: primary.URL, 1: fallback.URL})
	request := map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "reset streak"}},
	}
	runInterrupted := func(sessionID string) {
		t.Helper()
		conn := dialResponsesWebsocketWithSessionID(t, env.engine, sessionID)
		if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatalf("set interrupted deadline: %v", err)
		}
		if err := conn.WriteJSON(request); err != nil {
			t.Fatalf("write interrupted request: %v", err)
		}
		readWebsocketUntilType(t, conn, "response.output_text.delta")
		var event map[string]any
		if err := conn.ReadJSON(&event); err != nil || event["type"] != "error" {
			t.Fatalf("interrupted event=%#v err=%v", event, err)
		}
		_, _, _ = conn.ReadMessage()
		waitForResponsesWebsocketAttachments(t, env.server.responsesExecutionSessions, 0)
	}
	runCompleted := func(sessionID string) {
		t.Helper()
		conn := dialResponsesWebsocketWithSessionID(t, env.engine, sessionID)
		if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatalf("set completed deadline: %v", err)
		}
		if err := conn.WriteJSON(request); err != nil {
			t.Fatalf("write completed request: %v", err)
		}
		readWebsocketUntilType(t, conn, "response.completed")
		_ = conn.Close()
		waitForResponsesWebsocketAttachments(t, env.server.responsesExecutionSessions, 0)
	}

	runInterrupted("reset-streak-1")
	runCompleted("reset-streak-2")
	runInterrupted("reset-streak-3")
	runCompleted("reset-streak-4")
	if primaryHandshakes.Load() != 4 || fallbackCalls.Load() != 0 {
		t.Fatalf("handshakes/fallback=%d/%d, want 4/0 after completed turn reset", primaryHandshakes.Load(), fallbackCalls.Load())
	}
}

func TestResponsesWebsocketPersistsUsageCostAndRedactedDebugContent(t *testing.T) {
	t.Parallel()

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var handshakes atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, http.Header{"X-Upstream-Handshake": []string{"native-codex"}})
		if err != nil {
			t.Errorf("upgrade logging websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read logging websocket request: %v", err)
			return
		}
		if handshakes.Add(1) == 1 {
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "response.output_text.delta", "delta": "logged"})
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-log",
				"output": []any{map[string]any{
					"type": "message", "role": "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": "logged"}},
				}},
				"usage": map[string]any{"input_tokens": 100, "output_tokens": 50, "total_tokens": 150},
			},
		})
	}))
	defer upstream.Close()

	env := setupProxyTestEnvWithSettings(t, []testChannel{{
		name:             "codex-native-ws",
		upstreamProtocol: "codex",
		websockets:       true,
		models:           "gpt-4o-mini",
		apiKey:           "sk-upstream-secret",
		priority:         100,
	}}, map[int]string{0: upstream.URL}, debugLogEnabledSettings)

	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set websocket read deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-4o-mini",
		"input": []any{map[string]any{"role": "user", "content": "audit me"}},
	}); err != nil {
		t.Fatalf("write websocket request: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")

	entry := waitForProxyLog(t, env, "gpt-4o-mini")
	if entry.InputTokens != 100 || entry.OutputTokens != 50 || entry.Cost <= 0 {
		t.Fatalf("unexpected websocket billing log: %+v", entry)
	}
	if !entry.IsStreaming {
		t.Fatal("websocket proxy log must be marked streaming")
	}
	if !entry.UpstreamWebsocket {
		t.Fatal("native websocket proxy log must be marked as upstream websocket")
	}
	debugLog, err := env.store.GetDebugLogByLogID(context.Background(), entry.ID)
	if err != nil {
		t.Fatalf("get websocket debug log: %v", err)
	}
	if debugLog == nil {
		t.Fatal("websocket request must persist debug content when debug logging is enabled")
	}
	if strings.Contains(debugLog.ReqHeaders, "sk-upstream-secret") {
		t.Fatalf("debug headers leaked upstream API key: %s", debugLog.ReqHeaders)
	}
	if !strings.Contains(debugLog.ReqHeaders, codexResponsesWebsocketBeta) {
		t.Fatalf("debug request headers do not reflect emitted beta header: %s", debugLog.ReqHeaders)
	}
	if debugLog.ReqMethod != "WEBSOCKET" || !strings.HasPrefix(debugLog.ReqURL, "ws://") {
		t.Fatalf("debug transport method=%q url=%q, want WebSocket wire request", debugLog.ReqMethod, debugLog.ReqURL)
	}
	if debugLog.RespStatus != http.StatusSwitchingProtocols ||
		!strings.Contains(debugLog.RespHeaders, "X-CCLoad-Upstream-Transport") ||
		!strings.Contains(debugLog.RespHeaders, "native-codex") ||
		gjson.Get(debugLog.RespHeaders, "X-CCLoad-WebSocket-Reconnects").Uint() != 1 {
		t.Fatalf("debug handshake status=%d headers=%s", debugLog.RespStatus, debugLog.RespHeaders)
	}
	if gjson.GetBytes(debugLog.ReqBody, "type").String() != "response.create" ||
		!gjson.GetBytes(debugLog.ReqBody, "stream").Bool() {
		t.Fatalf("debug request is not the emitted WebSocket frame: %s", debugLog.ReqBody)
	}
	if !strings.Contains(string(debugLog.ReqBody), "audit me") || !strings.Contains(string(debugLog.RespBody), "response.completed") {
		t.Fatalf("debug request/response content missing: request=%q response=%q", debugLog.ReqBody, debugLog.RespBody)
	}
}

/**
 * @brief 验证模型后缀指定的等级覆盖上游历史中的会话更新，且日志记录后缀等级。
 * @param t 测试上下文。
 */
func TestResponsesWebsocketSuffixOverridesInheritedConfigurationUpdate(t *testing.T) {
	t.Parallel()

	requests := make(chan []byte, 2)
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		for turn := 1; turn <= 2; turn++ {
			_, body, err := conn.ReadMessage()
			if err != nil {
				t.Error(err)
				return
			}
			requests <- body
			if err := conn.WriteJSON(map[string]any{"type": "response.completed", "response": map[string]any{
				"id": fmt.Sprintf("resp-%d", turn), "status": "completed", "output": []any{},
				"usage": map[string]any{"input_tokens": turn, "output_tokens": 1},
			}}); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	t.Cleanup(upstream.Close)
	env := setupProxyTestEnv(t, []testChannel{{
		name: "suffix-native-ws", upstreamProtocol: "codex", websockets: true, models: "gpt-6.3-astra", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocketWithSessionID(t, env.engine, "suffix-inherited")
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, request := range []string{
		`{"type":"response.create","model":"gpt-6.3-astra","input":[{"role":"user","content":"first"},{"type":"configuration_update","reasoning":{"effort":"xhigh"}}]}`,
		`{"type":"response.create","model":"gpt-6.3-astra(low)","previous_response_id":"resp-1","input":[{"role":"user","content":"second"}]}`,
	} {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
			t.Fatal(err)
		}
		readWebsocketUntilType(t, conn, "response.completed")
	}
	<-requests
	second := gjson.ParseBytes(<-requests)
	if second.Get("previous_response_id").Str != "resp-1" || second.Get("reasoning.effort").Str != "low" ||
		second.Get(`input.#(type=="configuration_update")#.reasoning.effort`).Raw != `["low"]` {
		t.Fatalf("suffix did not override the inherited update: %s", second.Raw)
	}
	for tokens, want := range map[int]string{1: "xhigh", 2: "low"} {
		entry := waitForProxyLogMatching(t, env, func(entry *model.LogEntry) bool { return entry.InputTokens == tokens })
		if entry == nil || entry.ThinkingEffort != want {
			t.Fatalf("turn %d log=%+v, want effort %q", tokens, entry, want)
		}
	}
}

/**
 * @brief 验证原生 Codex WebSocket 日志按显式更新继承，且会话更新优先于只回显顶层值的上游响应。
 * @param t 测试上下文。
 */
func TestResponsesWebsocketInheritsConfigurationUpdateInUsageLogs(t *testing.T) {
	t.Parallel()

	const (
		userInput       = `[{"role":"user","content":"next turn"}]`
		independentTurn = 4
		reconnectTurn   = 6
	)
	turns := []struct {
		parent, baseline, input, responseEffort, loggedEffort string
	}{
		{"", "xhigh", userInput, "", "xhigh"},
		{"resp-1", "medium", userInput, "", "medium"},
		{"resp-2", "medium", `[{"type":"configuration_update","reasoning":{"effort":"low"}},{"type":"configuration_update","reasoning":{"effort":"high"}},{"type":"configuration_update","text":{"format":{"type":"text"}}},{"role":"user","content":"update reasoning"}]`, "", "high"},
		{"resp-3", "medium", userInput, "medium", "high"},
		{"", "medium", userInput, "xhigh", "xhigh"},
		{"resp-4", "medium", `[{"type":"configuration_update","text":{"format":{"type":"text"}}},{"role":"user","content":"update format"}]`, "", "high"},
		{"resp-6", "low", userInput, "", "low"},
		{"resp-7", "xhigh", userInput, "", "xhigh"},
	}
	var handshakes, received atomic.Int32
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		connection := handshakes.Add(1)
		for {
			_, body, err := conn.ReadMessage()
			if err != nil {
				return
			}
			index := int(received.Load())
			if index >= len(turns) {
				t.Errorf("unexpected upstream request: %s", body)
				return
			}
			turn := turns[index]
			wire := gjson.ParseBytes(body)
			replay := index == reconnectTurn && connection == 3
			if replay {
				if wire.Get("previous_response_id").Exists() ||
					wire.Get("input.2.type").Str != "configuration_update" || wire.Get("input.2.reasoning.effort").Exists() ||
					wire.Get("input.3.type").Str != "configuration_update" || wire.Get("input.3.reasoning.effort").Exists() {
					t.Errorf("replay did not drop connection-bound ID and overridden efforts: %s", body)
				}
			} else if wire.Get("previous_response_id").Str != turn.parent ||
				!reflect.DeepEqual(wire.Get("input").Value(), gjson.Parse(turn.input).Value()) {
				t.Errorf("turn %d changed upstream request: %s", index+1, body)
			}
			if wire.Get("reasoning.effort").Str != turn.baseline {
				t.Errorf("turn %d changed upstream baseline: %s", index+1, body)
			}
			if index == reconnectTurn && !replay {
				if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":400,"error":{"code":"previous_response_not_found","message":"connection expired"}}`)); err != nil {
					t.Error(err)
				}
				return
			}
			received.Add(1)
			response := map[string]any{
				"id": fmt.Sprintf("resp-%d", index+1), "status": "completed", "output": []any{},
				"usage": map[string]any{"input_tokens": index + 1, "output_tokens": 1},
			}
			if turn.responseEffort != "" {
				response["reasoning"] = map[string]any{"effort": turn.responseEffort}
			}
			if err := conn.WriteJSON(map[string]any{"type": "response.completed", "response": response}); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	t.Cleanup(upstream.Close)
	env := setupProxyTestEnv(t, []testChannel{{
		name: "effort-native-ws", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
		// The updates are at indices 0/1 when sent incrementally and 2/3 in the full replay.
		customRequestRules: &model.CustomRequestRules{Body: []model.CustomBodyRule{
			{Action: model.RuleActionRemove, Path: "input.2.reasoning.effort"},
			{Action: model.RuleActionRemove, Path: "input.3.reasoning.effort"},
		}},
	}}, map[int]string{0: upstream.URL})

	primary := dialResponsesWebsocketWithSessionID(t, env.engine, "effort-primary")
	for index, turn := range turns {
		conn := primary
		if index == independentTurn {
			conn = dialResponsesWebsocketWithSessionID(t, env.engine, "effort-independent")
		}
		req := map[string]any{
			"type": "response.create", "model": "gpt-test",
			"reasoning": map[string]string{"effort": turn.baseline},
			"input":     json.RawMessage(turn.input),
		}
		if turn.parent != "" {
			req["previous_response_id"] = turn.parent
		}
		if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := conn.WriteJSON(req); err != nil {
			t.Fatal(err)
		}
		event := readWebsocketUntilType(t, conn, "response.completed")
		response := event["response"].(map[string]any)
		if got := response["id"]; got != fmt.Sprintf("resp-%d", index+1) {
			t.Fatalf("turn %d completed with id %q", index+1, got)
		}
		entry := waitForProxyLogMatching(t, env, func(entry *model.LogEntry) bool {
			return entry.InputTokens == index+1
		})
		if entry == nil {
			t.Fatalf("turn %d did not persist a usage log", index+1)
		}
		if !entry.UpstreamWebsocket || entry.ThinkingEffort != turn.loggedEffort {
			t.Errorf("turn %d logged websocket=%t effort=%q, want true and %q", index+1, entry.UpstreamWebsocket, entry.ThinkingEffort, turn.loggedEffort)
		}
	}
	if got := handshakes.Load(); got != 3 {
		t.Fatalf("upstream handshakes=%d, want one per session plus one reconnect", got)
	}
}

func TestResponsesWebsocketExposesActualUpstreamTransportWhileActive(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	requestStarted := make(chan struct{}, 1)
	releaseResponse := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseResponse:
		default:
			close(releaseResponse)
		}
	})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade active-request websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read active-request websocket payload: %v", err)
			return
		}
		select {
		case requestStarted <- struct{}{}:
		default:
		}
		<-releaseResponse
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-active-transport", "output": []any{},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
			},
		})
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "active-native-ws", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	env.server.client = upstream.Client()
	downstream := dialResponsesWebsocket(t, env.engine)
	if err := downstream.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set active-request websocket deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"reasoning": map[string]any{"effort": "high"},
		"input":     []any{map[string]any{"role": "user", "content": "show active transport"}},
	}); err != nil {
		t.Fatalf("write active-request websocket request: %v", err)
	}
	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream websocket request did not start")
	}

	var activeResponse struct {
		Data []ActiveRequest `json:"data"`
	}
	// Reading the request upstream can precede publication of its transport.
	// Wait for the observable admin state while the response remains blocked.
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/active_requests", nil))
		env.server.HandleActiveRequests(c)
		if w.Code != http.StatusOK {
			t.Fatalf("active requests status=%d, want %d", w.Code, http.StatusOK)
		}
		mustUnmarshalJSON(t, w.Body.Bytes(), &activeResponse)
		if len(activeResponse.Data) == 1 && activeResponse.Data[0].UpstreamWebsocket {
			break
		}
		select {
		case <-deadline.C:
			t.Fatalf("active request did not expose upstream websocket transport: %+v", activeResponse.Data)
		case <-ticker.C:
		}
	}
	if activeResponse.Data[0].ThinkingEffort != "high" {
		t.Fatalf("active request thinking_effort=%q, want high", activeResponse.Data[0].ThinkingEffort)
	}

	close(releaseResponse)
	readWebsocketUntilType(t, downstream, "response.completed")
}

func TestResponsesWebsocketOperatorAbortPingOnlyUpstream(t *testing.T) {
	t.Parallel()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	requestStarted := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade operator-abort websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read operator-abort websocket payload: %v", err)
			return
		}
		select {
		case requestStarted <- struct{}{}:
		default:
		}
		// Metadata-only frames mirror a heartbeat-only Responses stream: they
		// must not commit the downstream response and the turn remains pending.
		for {
			if err := conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp-ping-only"}}); err != nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "active-abort-native-ws", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100,
	}}, map[int]string{0: upstream.URL})
	env.server.client = upstream.Client()
	downstream := dialResponsesWebsocket(t, env.engine)
	defer func() { _ = downstream.Close() }()
	if err := downstream.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set operator-abort websocket deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test",
		"input": []any{map[string]any{"role": "user", "content": "abort ping-only"}},
	}); err != nil {
		t.Fatalf("write operator-abort websocket request: %v", err)
	}
	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream websocket request did not start")
	}
	var aborted bool
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		for _, active := range env.server.activeRequests.List() {
			if active.Abortable && env.server.activeRequests.Abort(active.ID) {
				aborted = true
				break
			}
		}
		if aborted {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !aborted {
		t.Fatal("no abortable native websocket request appeared")
	}
	// The operator abort must send a retryable error and close the downstream
	// turn promptly. A timeout here reproduces the issue's stuck "aborting" request.
	readResponsesWebsocketRetryAndClose(t, downstream)
}

func TestResponsesWebsocketOperatorAbortPingOnlyHTTPUpstream(t *testing.T) {
	t.Parallel()
	for _, withBackup := range []bool{false, true} {
		t.Run(fmt.Sprintf("nativeBackup=%v", withBackup), func(t *testing.T) {
			requestStarted := make(chan struct{}, 1)
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				select {
				case requestStarted <- struct{}{}:
				default:
				}
				flusher := w.(http.Flusher)
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-r.Context().Done():
						return
					case <-ticker.C:
						_, _ = io.WriteString(w, ": PING\n\n")
						flusher.Flush()
					}
				}
			}))
			defer upstream.Close()
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			var backupHits atomic.Int64
			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upstreamConn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Errorf("backup upgrade: %v", err)
					return
				}
				defer func() { _ = upstreamConn.Close() }()
				if _, _, err := upstreamConn.ReadMessage(); err != nil {
					t.Errorf("backup request: %v", err)
					return
				}
				backupHits.Add(1)
				_ = upstreamConn.WriteJSON(map[string]any{"type": "response.output_text.delta", "response_id": "resp-backup", "item_id": "msg-backup", "output_index": 0, "content_index": 0, "delta": "backup"})
				_ = upstreamConn.WriteJSON(map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp-backup", "status": "completed", "output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "backup"}}}}}})
			}))
			defer backup.Close()
			channels := []testChannel{{name: "active-abort-http-ping", upstreamProtocol: "codex", models: "gpt-test", priority: 100}}
			if withBackup {
				channels = append(channels, testChannel{name: "abort-native-backup", upstreamProtocol: "codex", websockets: true, models: "gpt-test", priority: 50})
			}
			env := setupProxyTestEnv(t, channels, map[int]string{0: upstream.URL, 1: backup.URL})

			conn := dialResponsesWebsocketWithSessionID(t, env.engine, "http-ping-abort")
			defer func() { _ = conn.Close() }()
			if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatalf("set http-ping websocket deadline: %v", err)
			}
			if err := conn.WriteJSON(map[string]any{
				"type": "response.create", "model": "gpt-test",
				"input": []any{map[string]any{"role": "user", "content": "abort http ping-only"}},
			}); err != nil {
				t.Fatalf("write http-ping websocket request: %v", err)
			}
			select {
			case <-requestStarted:
			case <-time.After(2 * time.Second):
				t.Fatal("http upstream request did not start")
			}
			var aborted bool
			for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
				for _, active := range env.server.activeRequests.List() {
					if active.Abortable && env.server.activeRequests.Abort(active.ID) {
						aborted = true
						break
					}
				}
				if aborted {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !aborted {
				t.Fatal("no abortable http ping-only request appeared")
			}
			if !withBackup {
				readResponsesWebsocketRetryAndClose(t, conn)
				return
			}
			for {
				_, payload, err := conn.ReadMessage()
				if err != nil {
					t.Fatalf("abort failed to switch to native backup: %v", err)
				}
				event := gjson.ParseBytes(payload)
				if event.Get("type").String() == "error" {
					t.Fatalf("unexpected retry error: %s", payload)
				}
				if event.Get("type").String() == "response.completed" {
					if event.Get("response.id").String() != "resp-backup" || backupHits.Load() != 1 {
						t.Fatalf("unexpected backup response: %s", payload)
					}
					break
				}
			}
		})
	}
}

func TestNativeCodexWebsocketFailedTerminalPersistsUsageWithoutCost(t *testing.T) {
	t.Parallel()

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade failed-terminal websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Errorf("read failed-terminal request: %v", err)
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"type": "response.failed",
			"response": map[string]any{
				"id": "resp-failed-cost", "status": "failed", "output": []any{},
				"error": map[string]any{"code": "server_error", "message": "failed after generation"},
				"usage": map[string]any{"input_tokens": 100, "output_tokens": 50, "total_tokens": 150},
			},
		})
	}))
	defer upstream.Close()
	env := setupProxyTestEnv(t, []testChannel{{
		name: "failed-cost-native", upstreamProtocol: "codex", websockets: true,
		models: "gpt-4o-mini", priority: 100,
	}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set failed-terminal deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-4o-mini",
		"input": []any{map[string]any{"role": "user", "content": "bill failure"}},
	}); err != nil {
		t.Fatalf("write failed-terminal request: %v", err)
	}
	for {
		var event map[string]any
		if err := conn.ReadJSON(&event); err != nil {
			t.Fatalf("read failed-terminal event: %v", err)
		}
		if event["type"] == "response.failed" {
			break
		}
	}
	entry := waitForProxyLog(t, env, "gpt-4o-mini")
	if entry.InputTokens != 100 || entry.OutputTokens != 50 {
		t.Fatalf("failed-terminal usage log=%+v", entry)
	}
	if entry.Cost != 0 {
		t.Fatalf("failed-terminal cost=%v, want 0", entry.Cost)
	}
}

func TestResponsesWebsocketAntigravityCreditsFallback(t *testing.T) {
	t.Parallel()
	for _, initialEmpty := range []bool{false, true} {
		t.Run(strconv.FormatBool(initialEmpty), func(t *testing.T) {
			var standard, paid atomic.Int32
			upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Credits []string `json:"enabledCreditTypes"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				if len(request.Credits) == 0 {
					standard.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(429)
					_, _ = io.WriteString(w, `{"error":{"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`)
					return
				}
				paid.Add(1)
				if !slices.Equal(request.Credits, []string{"GOOGLE_ONE_AI"}) {
					t.Errorf("credits=%v", request.Credits)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"paid answer\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":2,\"totalTokenCount\":5}}}\n\n")
			}))
			credential, err := antigravityauth.ParseCredential([]byte(antigravityProxyTestCredential(t, "ws-credits")))
			if err != nil {
				t.Fatal(err)
			}
			balance, minimum := 10.0, 1.0
			credential.Credits = &antigravityauth.Credits{Balance: &balance, Minimum: &minimum, SampledAt: time.Now()}
			if initialEmpty {
				credential.StandardQuota = map[string]time.Time{"claude-sonnet-4-6": time.Now().Add(time.Hour)}
			}
			raw, err := credential.JSON()
			if err != nil {
				t.Fatal(err)
			}
			env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "ws credits", upstreamProtocol: "gemini", models: "claude-sonnet-4-6", authType: model.AuthTypeAntigravityOAuth, oauthCredential: raw}}, map[int]string{0: upstream.URL}, map[string]string{"cooldown_fallback_enabled": "false"})
			conn := dialResponsesWebsocket(t, env.engine)
			if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "claude-sonnet-4-6", "input": []any{map[string]any{"role": "user", "content": "hello"}}}); err != nil {
				t.Fatal(err)
			}
			readWebsocketUntilType(t, conn, "response.completed")
			wantStandard := int32(1)
			if initialEmpty {
				wantStandard = 0
			}
			if standard.Load() != wantStandard || paid.Load() != 1 {
				t.Fatalf("standard=%d paid=%d", standard.Load(), paid.Load())
			}
		})
	}
}

func TestResponsesWebsocketBridgesToGeminiHTTPChannel(t *testing.T) {
	t.Parallel()
	requestSeen := make(chan struct {
		path string
		body []byte
	}, 4)
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requestSeen <- struct {
			path string
			body []byte
		}{path: r.URL.Path, body: body}
		if r.URL.Path != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"Invalid URL (POST /v1/responses)"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"Hello from Gemini\"}]}}],\"usageMetadata\":{\"promptTokenCount\":5,\"candidatesTokenCount\":3,\"totalTokenCount\":8}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))

	env := setupProxyTestEnv(t, []testChannel{{
		name:                  "gemini-http",
		upstreamProtocol:      "gemini",
		protocolTransformMode: model.ProtocolTransformModeAuto,
		models:                "gemini-2.5-pro",
		priority:              100,
	}}, map[int]string{0: upstream.URL})
	configs, err := env.store.ListConfigs(context.Background())
	if err != nil || len(configs) != 1 {
		t.Fatalf("list test channel: configs=%d err=%v", len(configs), err)
	}
	if _, err := env.store.UpdateConfig(context.Background(), configs[0].ID, configs[0]); err != nil {
		t.Fatalf("enable codex transform: %v", err)
	}
	env.server.InvalidateChannelListCache()

	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set websocket read deadline: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{
		"type":  "response.create",
		"model": "gemini-2.5-pro",
		"input": []any{map[string]any{
			"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": "hi"}},
		}},
	}); err != nil {
		t.Fatalf("write websocket request: %v", err)
	}
	readWebsocketUntilType(t, conn, "response.completed")

	attempts := make([]struct {
		path string
		body []byte
	}, 4)
	for idx := range attempts {
		attempts[idx] = <-requestSeen
	}
	paths := []string{attempts[0].path, attempts[1].path, attempts[2].path, attempts[3].path}
	if !slices.Equal(paths, []string{
		"/v1/responses",
		"/v1/chat/completions",
		"/v1/messages",
		"/v1beta/models/gemini-2.5-pro:streamGenerateContent",
	}) {
		t.Fatalf("protocol attempts=%v, want client Codex then OpenAI, Anthropic, Gemini", paths)
	}
	if !bytes.Contains(attempts[3].body, []byte(`"contents"`)) {
		t.Fatalf("unexpected Gemini bridge request body=%s", attempts[3].body)
	}
}

// 原生 WS 首帧与 HTTP 一样原样保留 input item status：官方 Codex 后端对
// web_search_call/apply_patch_call 的 status 必填，预剥离会撞 400 missing_required_parameter。
func TestNativeCodexWebsocketPreservesInputItemStatusOnFirstSend(t *testing.T) {
	t.Parallel()
	requests := make(chan []byte, 1)
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handshakes.Add(1)
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade status-strip websocket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, payload, err := conn.ReadMessage()
		if err != nil {
			t.Errorf("read status-strip request: %v", err)
			return
		}
		requests <- bytes.Clone(payload)
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-status-stripped", "output": []any{},
				"usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
			},
		})
	}))
	defer upstream.Close()

	env := setupProxyTestEnv(t, []testChannel{{
		name: "ws-status-strip", upstreamProtocol: "codex", websockets: true,
		models: "gpt-test", priority: 100, authType: model.AuthTypeCodexOAuth,
		oauthCredential: codexProxyTestCredential(t, "at-status-strip", "rt-status-strip", "account-status-strip"),
	}}, map[int]string{0: upstream.URL})
	downstream := dialResponsesWebsocketWithSessionID(t, env.engine, "ws-status-strip")
	if err := downstream.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set status-strip deadline: %v", err)
	}
	if err := downstream.WriteJSON(map[string]any{
		"type": "response.create", "model": "gpt-test", "store": false,
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "keep going"},
			map[string]any{
				"type": "function_call", "id": "fc_item_1", "call_id": "call_status_strip",
				"name": "shell", "arguments": "{}", "status": "completed",
			},
			map[string]any{
				"type": "function_call_output", "call_id": "call_status_strip",
				"output": "done", "status": "completed",
			},
			map[string]any{
				"type": "web_search_call", "id": "ws_item_1", "status": "completed",
				"action": map[string]any{"type": "search", "query": "q"},
			},
		},
	}); err != nil {
		t.Fatalf("write status-strip request: %v", err)
	}
	completed := readWebsocketUntilType(t, downstream, "response.completed")
	completedJSON, _ := json.Marshal(completed)
	if gjson.GetBytes(completedJSON, "response.id").String() != "resp-status-stripped" {
		t.Fatalf("unexpected status-strip completion: %#v", completed)
	}

	// 官方后端对 web_search_call 的 status 必填，首帧必须原样带上全部 status。
	sent := <-requests
	if statuses := gjson.GetBytes(sent, "input.#.status").Array(); len(statuses) != 3 {
		t.Fatalf("first websocket send kept %d input item status fields, want 3: %s", len(statuses), sent)
	}
	if gjson.GetBytes(sent, "input.3.status").String() != "completed" {
		t.Fatalf("web_search_call status missing on first send: %s", sent)
	}
	if got := handshakes.Load(); got != 1 {
		t.Fatalf("status-preserving request must succeed on the first send, handshakes=%d", got)
	}
}

func TestResponsesWebsocketTokenRPMSharedAdmissionAndRecovery(t *testing.T) {
	requests := make(chan []byte, 10)
	var calls atomic.Int32
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		requests <- body
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-rpm-%d\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\ndata: [DONE]\n\n", n)
	}))
	var failedCalls atomic.Int32
	failed := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		failedCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"type":"server_error","message":"retry elsewhere"}}`)
	}))
	env := setupDashboardProxyTestEnv(t, []testChannel{
		{name: "rpm-failover", upstreamProtocol: "codex", models: "gpt-test", priority: 100},
		{name: "rpm-success", upstreamProtocol: "codex", models: "gpt-test", priority: 90},
	}, map[int]string{0: failed.URL, 1: upstream.URL})
	token := &model.AuthToken{Description: "shared RPM", RPMLimit: 2, MaxConcurrency: 1}
	webSession := createDashboardSession(t, env, "rpm-shared", token)
	clock := &channelRPMFakeClock{now: time.Unix(1000, 0)}
	env.server.authService.tokenRPMLimiter = newRPMLimiter(clock.Now)
	conn := dialResponsesWebsocketWithToken(t, env.engine, "rpm-shared")
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	writeTurn := func(kind, content string) {
		t.Helper()
		if err := conn.WriteJSON(map[string]any{"type": kind, "model": "gpt-test", "input": []any{map[string]any{"role": "user", "content": content}}}); err != nil {
			t.Fatal(err)
		}
	}
	// Token concurrency rejection releases the acquired global/session slots
	// without consuming any of the two available RPM admissions.
	releaseToken, _, _, acquired := env.server.authService.acquireTokenConcurrencySlot(token.Token)
	if !acquired {
		t.Fatal("could not hold token concurrency slot")
	}
	writeTurn("response.create", "concurrency-rejected")
	var concurrencyEvent struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
		Error  struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	errConcurrency := conn.ReadJSON(&concurrencyEvent)
	releaseToken()
	if errConcurrency != nil || concurrencyEvent.Type != "error" || concurrencyEvent.Status != http.StatusTooManyRequests ||
		concurrencyEvent.Error.Type != "rate_limit_error" || concurrencyEvent.Error.Code != "token_concurrency_exceeded" {
		t.Fatalf("concurrency event=%+v err=%v", concurrencyEvent, errConcurrency)
	}
	writeTurn("response.create", "first")
	readWebsocketUntilType(t, conn, "response.completed")
	<-requests
	if failedCalls.Load() != 1 || calls.Load() != 1 {
		t.Fatalf("failover calls=%d successful=%d", failedCalls.Load(), calls.Load())
	}
	// Control frames and the upgrade itself cannot consume a generation slot.
	if err := conn.WriteControl(websocket.PingMessage, []byte("rpm"), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(map[string]any{"type": "response.interrupt", "response_id": "resp-rpm-1"}); err != nil {
		t.Fatal(err)
	}
	// A control-event reply is the public boundary showing the previous turn's
	// completion bookkeeping and concurrency release have finished.
	if err := conn.WriteJSON(map[string]any{"type": "rpm-test-barrier"}); err != nil {
		t.Fatal(err)
	}
	var controlEvent struct {
		Type  string `json:"type"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := conn.ReadJSON(&controlEvent); err != nil {
		t.Fatal(err)
	}
	if controlEvent.Type != "error" || controlEvent.Error.Code != "unsupported_event" {
		t.Fatalf("control event=%+v", controlEvent)
	}
	w := doProxyRequest(t, env.engine, "/v1/responses", map[string]any{"model": "gpt-test", "input": "http", "stream": true}, map[string]string{"Authorization": "Bearer rpm-shared"})
	if w.Code != http.StatusOK {
		t.Fatalf("HTTP status=%d body=%s", w.Code, w.Body.String())
	}
	<-requests
	w = doProxyRequest(t, env.engine, "/dashboard/v1/responses", map[string]any{"model": "gpt-test", "input": "web"}, map[string]string{"Authorization": "Bearer " + webSession})
	assertTokenRPMHTTPError(t, w, 60)
	writeTurn("response.append", "rejected")
	assertTokenRPMWebsocketError(t, conn, 60)
	setLimit := func(limit int) {
		token.RPMLimit = limit
		if err := env.store.UpdateAuthToken(context.Background(), token); err != nil {
			t.Fatal(err)
		}
		if err := env.server.authService.ReloadAuthTokens(); err != nil {
			t.Fatal(err)
		}
	}
	setLimit(3)
	writeTurn("response.append", "accepted")
	readWebsocketUntilType(t, conn, "response.completed")
	var body struct {
		Input []struct {
			Content string `json:"content"`
		} `json:"input"`
	}
	mustUnmarshalJSON(t, <-requests, &body)
	if len(body.Input) != 2 || body.Input[0].Content != "first" || body.Input[1].Content != "accepted" {
		t.Fatalf("rejected turn polluted transcript: %+v", body.Input)
	}
	setLimit(1)
	writeTurn("response.create", "limited")
	assertTokenRPMWebsocketError(t, conn, 60)
	clock.Advance(time.Minute)
	writeTurn("response.append", "recovered")
	readWebsocketUntilType(t, conn, "response.completed")
	<-requests
	setLimit(0)
	writeTurn("response.append", "unlimited")
	readWebsocketUntilType(t, conn, "response.completed")
	<-requests
	setLimit(1)
	writeTurn("response.append", "still-limited")
	assertTokenRPMWebsocketError(t, conn, 60)
	// A different token has its own quota despite sharing upstream channels.
	other := &model.AuthToken{Token: model.HashToken("rpm-other"), Description: "other", IsActive: true, RPMLimit: 1}
	if err := env.store.CreateAuthToken(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	if err := env.server.authService.ReloadAuthTokens(); err != nil {
		t.Fatal(err)
	}
	w = doProxyRequest(t, env.engine, "/v1/responses", map[string]any{"model": "gpt-test", "input": "other", "stream": true}, map[string]string{"Authorization": "Bearer rpm-other"})
	if w.Code != http.StatusOK {
		t.Fatalf("different token status=%d body=%s", w.Code, w.Body.String())
	}
	<-requests
}

func assertTokenRPMWebsocketError(t testing.TB, conn *websocket.Conn, seconds int) {
	t.Helper()
	var event struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
		Error  struct {
			Type, Code, Message string
			RetryAfter          int `json:"retry_after"`
		} `json:"error"`
	}
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatal(err)
	}
	if event.Type != "error" || event.Status != 429 || event.Error.Type != "rate_limit_error" || event.Error.Code != "token_rpm_exceeded" || event.Error.RetryAfter != seconds || event.Error.Message == "" {
		t.Fatalf("RPM event=%+v", event)
	}
}

func TestResponsesWebsocketTokenRPMUnknownInterruptWhileWaitingForGlobalSlot(t *testing.T) {
	upstream := newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-after-wait\",\"output\":[]}}\n\ndata: [DONE]\n\n")
	}))
	env := setupProxyTestEnvWithSettings(t, []testChannel{{name: "rpm-wait", upstreamProtocol: "codex", models: "gpt-test"}}, map[int]string{0: upstream.URL}, map[string]string{"max_concurrency": "1"})
	token := &model.AuthToken{Token: model.HashToken("rpm-wait"), Description: "wait", IsActive: true, RPMLimit: 1}
	if err := env.store.CreateAuthToken(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	if err := env.server.authService.ReloadAuthTokens(); err != nil {
		t.Fatal(err)
	}
	release, err := env.server.acquireConcurrencySlotForContext(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	conn := dialResponsesWebsocketWithToken(t, env.engine, "rpm-wait")
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "gpt-test", "input": "waiting"}); err != nil {
		t.Fatal(err)
	}
	// Wait until the turn owns its execution-session slot; the global slot is
	// still occupied, so no upstream request can have begun.
	deadline := time.Now().Add(3 * time.Second)
	for {
		active := false
		env.server.responsesExecutionSessions.mu.Lock()
		for _, session := range env.server.responsesExecutionSessions.sessions {
			active = active || len(session.turn) > 0
		}
		env.server.responsesExecutionSessions.mu.Unlock()
		if active {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn did not reach global slot wait")
		}
		time.Sleep(time.Millisecond)
	}
	if err := conn.WriteJSON(map[string]any{"type": "response.interrupt", "response_id": "resp-waiting"}); err != nil {
		t.Fatal(err)
	}
	// No response exists while queued: the client cannot invent an identity
	// and cancel this turn. Releasing capacity must complete the original turn.
	release()
	release = nil
	var event map[string]any
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatal(err)
	}
	if event["type"] != "response.completed" {
		t.Fatalf("queued turn event=%#v", event)
	}

}

func TestResponsesWebsocketTokenRPMAdmittedLocalFailureCounts(t *testing.T) {
	env := setupProxyTestEnv(t, nil, nil)
	token := &model.AuthToken{Token: model.HashToken("rpm-failed-turn"), Description: "failed turn", IsActive: true, RPMLimit: 1}
	if err := env.store.CreateAuthToken(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	if err := env.server.authService.ReloadAuthTokens(); err != nil {
		t.Fatal(err)
	}
	clock := &channelRPMFakeClock{now: time.Unix(1000, 0)}
	env.server.authService.tokenRPMLimiter = newRPMLimiter(clock.Now)
	conn := dialResponsesWebsocketWithToken(t, env.engine, "rpm-failed-turn")
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(map[string]any{"type": "response.create", "input": "missing model"}); err != nil {
		t.Fatal(err)
	}
	var event struct {
		Type  string `json:"type"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatal(err)
	}
	if event.Type != "error" || event.Error.Code != "invalid_request" {
		t.Fatalf("invalid turn event=%+v", event)
	}
	if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "gpt-test", "input": "next"}); err != nil {
		t.Fatal(err)
	}
	assertTokenRPMWebsocketError(t, conn, 60)
}

func TestResponsesWebsocketToolSearchIDsAtOutboundBoundary(t *testing.T) {
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			captured := make(chan []byte, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if native {
					conn, err := upgrader.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer func() { _ = conn.Close() }()
					_, body, err := conn.ReadMessage()
					if err != nil {
						t.Error(err)
						return
					}
					captured <- body
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-search","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}`))
					return
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				captured <- body
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-search\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\ndata: [DONE]\n\n")
			}))
			defer upstream.Close()
			env := setupProxyTestEnv(t, []testChannel{{name: "tool-search-ids", upstreamProtocol: "codex", websockets: native, models: "gpt-test"}}, map[int]string{0: upstream.URL})
			env.server.client = upstream.Client()
			conn := dialResponsesWebsocket(t, env.engine)
			if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			input := []any{}
			for _, id := range []string{"ts_old", "plain", "tsc_valid", "ts_collision", "tsc_collision", "ts_" + strings.Repeat("x", 80), "tscwithout", "ts_"} {
				input = append(input, map[string]any{"type": "tool_search_call", "id": id, "call_id": "call-preserved", "status": "completed", "arguments": "{}"})
			}
			if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "gpt-test", "input": input}); err != nil {
				t.Fatal(err)
			}
			readWebsocketUntilType(t, conn, "response.completed")
			body := <-captured
			items := gjson.GetBytes(body, "input").Array()
			if len(items) != len(input) {
				t.Fatalf("outbound input=%s", body)
			}
			for idx, want := range []string{"tsc_old", "tsc_plain", "tsc_valid"} {
				if items[idx].Get("id").String() != want {
					t.Errorf("item %d id=%q want=%q", idx, items[idx].Get("id").String(), want)
				}
			}
			seen := map[string]bool{}
			for _, item := range items {
				id := item.Get("id").String()
				if !strings.HasPrefix(id, "tsc_") || len([]rune(id)) > codexInputItemIDLimit || seen[id] {
					t.Errorf("invalid/colliding outbound id=%q", id)
				}
				seen[id] = true
				if item.Get("call_id").String() != "call-preserved" {
					t.Errorf("call_id changed: %s", item.Raw)
				}
			}
			if items[6].Get("id").String() != "tsc_tscwithout" || items[7].Get("id").String() != "tsc_ts_" {
				t.Errorf("noncanonical prefix IDs=%s", body)
			}
			if items[4].Get("id").String() != "tsc_collision" {
				t.Error("existing valid ID must win collision")
			}
		})
	}
}

func TestResponsesWebsocketInputItemIDsSanitizeInvalidCharacters(t *testing.T) {
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			captured := make(chan []byte, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if native {
					conn, err := upgrader.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer func() { _ = conn.Close() }()
					_, body, err := conn.ReadMessage()
					if err != nil {
						t.Error(err)
						return
					}
					captured <- body
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-input-ids","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}`))
					return
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				captured <- body
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-input-ids\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\ndata: [DONE]\n\n")
			}))
			defer upstream.Close()
			env := setupProxyTestEnv(t, []testChannel{{name: "input-item-ids", upstreamProtocol: "codex", websockets: native, models: "gpt-test"}}, map[int]string{0: upstream.URL})
			env.server.client = upstream.Client()
			send := func(input []map[string]any) []gjson.Result {
				t.Helper()
				conn := dialResponsesWebsocket(t, env.engine)
				defer func() { _ = conn.Close() }()
				if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
					t.Fatal(err)
				}
				if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "gpt-test", "input": input}); err != nil {
					t.Fatal(err)
				}
				readWebsocketUntilType(t, conn, "response.completed")
				items := gjson.GetBytes(<-captured, "input").Array()
				if len(items) != len(input) {
					t.Fatalf("outbound input length=%d, want %d", len(items), len(input))
				}
				return items
			}
			longPlusSlash := "msg_" + strings.Repeat("A", 30) + "+/" + strings.Repeat("A", 414)
			longSlashPlus := "msg_" + strings.Repeat("A", 30) + "/+" + strings.Repeat("A", 414)
			longTailPlus := "msg_" + strings.Repeat("B", 100) + "+" + strings.Repeat("B", 100)
			longTailSlash := "msg_" + strings.Repeat("B", 100) + "/" + strings.Repeat("B", 100)
			input := []map[string]any{
				{"type": "message", "id": longPlusSlash, "role": "assistant", "content": "plus slash"},
				{"type": "message", "id": longSlashPlus, "role": "assistant", "content": "slash plus"},
				{"type": "message", "id": longTailPlus, "role": "assistant", "content": "tail plus"},
				{"type": "message", "id": longTailSlash, "role": "assistant", "content": "tail slash"},
				{"type": "message", "id": "msg_short+id/with=chars", "role": "assistant", "content": "short plus"},
				{"type": "message", "id": "msg_short/id+with=chars", "role": "assistant", "content": "short slash"},
				{"type": "message", "id": "msg_short_id_with_chars", "role": "assistant", "content": "existing valid"},
				{"type": "message", "id": "msg-A_09", "role": "user", "content": "valid prefix"},
				{"type": "message", "id": "msg_中文🙂", "role": "user", "content": "unicode"},
				{"type": "reasoning", "id": "rs_short+id/=", "encrypted_content": "opaque", "summary": []any{}},
				{"type": "function_call", "id": "call:0+1/2", "call_id": "call:kept+/=", "name": "lookup", "arguments": "{}"},
				{"type": "function_call_output", "id": "fco:0+1/2", "call_id": "call:kept+/=", "output": "ok"},
				{"type": "custom_tool_call", "id": "custom+id/", "call_id": "custom:kept+/=", "name": "shell", "input": "pwd"},
				{"type": "custom_tool_call_output", "id": "custom+output/", "call_id": "custom:kept+/=", "output": "ok"},
				{"type": "tool_search_call", "id": "ts_short+id/=", "call_id": "search:kept+/=", "status": "completed", "arguments": "{}"},
				{"type": "message", "id": longPlusSlash, "role": "assistant", "content": "repeat long"},
				{"type": "message", "id": "msg_short+id/with=chars", "role": "assistant", "content": "repeat short"},
			}
			first := send(input)
			seen := make(map[string]string, len(input))
			mapped := make(map[string]string, len(input))
			for idx, item := range first {
				id := item.Get("id").String()
				originalID := input[idx]["id"].(string)
				if len(id) > codexInputItemIDLimit || strings.ContainsFunc(id, func(r rune) bool {
					return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-'
				}) {
					t.Errorf("input.%d.id=%q, want at most 64 portable characters", idx, id)
				}
				if previous, exists := seen[id]; exists && previous != originalID {
					t.Errorf("distinct input IDs %q and %q collided as %q", previous, originalID, id)
				}
				if previous, exists := mapped[originalID]; exists && previous != id {
					t.Errorf("repeated ID %q mapped to %q and %q", originalID, previous, id)
				}
				seen[id] = originalID
				mapped[originalID] = id
				if callID, exists := input[idx]["call_id"]; exists && item.Get("call_id").String() != callID {
					t.Errorf("input.%d.call_id changed: %s", idx, item.Raw)
				}
			}
			for originalID, wantID := range map[string]string{
				"msg_short_id_with_chars": "msg_short_id_with_chars", "msg-A_09": "msg-A_09", "msg_中文🙂": "msg____",
				"rs_short+id/=": "rs_short_id__", "call:0+1/2": "fc_call_0_1_2", "fco:0+1/2": "fco_0_1_2",
				"custom+id/": "ctc_custom_id_", "custom+output/": "ctco_custom_output_", "ts_short+id/=": "tsc_short_id__",
			} {
				if got := mapped[originalID]; got != wantID {
					t.Errorf("normalized ID %q=%q, want %q", originalID, got, wantID)
				}
			}
			reversed := slices.Clone(input)
			slices.Reverse(reversed)
			normalized := make([]map[string]any, len(input))
			for idx, item := range input {
				normalized[idx] = maps.Clone(item)
				normalized[idx]["id"] = first[idx].Get("id").String()
			}
			for name, nextInput := range map[string][]map[string]any{"repeat": input, "reverse": reversed, "normalized": normalized} {
				next := send(nextInput)
				for idx, item := range next {
					want := nextInput[idx]["id"].(string)
					if name != "normalized" {
						want = mapped[want]
					}
					if got := item.Get("id").String(); got != want {
						t.Errorf("%s input.%d.id=%q, want stable %q", name, idx, got, want)
					}
				}
			}
		})
	}
}

// codexInterruptWriteGate blocks one application write after the handshake.
// Closing the socket still works, but the failed write returns only after release
// so replacement-socket invalidation can be checked without scheduler timing.
type codexInterruptWriteGate struct {
	net.Conn
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (c *codexInterruptWriteGate) Write(payload []byte) (int, error) {
	if c.armed.CompareAndSwap(true, false) {
		close(c.entered)
		<-c.release
	}
	return c.Conn.Write(payload)
}

func TestNativeCodexWebsocketInterruptWriteDoesNotBlockSession(t *testing.T) {
	for _, outcome := range []string{"terminal", "disconnect", "replacement"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			peers := make(chan *websocket.Conn, 2)
			stop := make(chan struct{})
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				peer, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = peer.Close() }()
				peers <- peer
				<-stop
			}))
			t.Cleanup(func() { close(stop); upstream.Close() })
			session := newCodexUpstreamWebsocketSession(1<<20, 0, newCodexWebsocketFailureTracker())
			t.Cleanup(session.Close)
			gates := make(chan *codexInterruptWriteGate, 2)
			dialer := &websocket.Dialer{NetDialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				raw, err := (&net.Dialer{}).DialContext(ctx, network, address)
				if err != nil {
					return nil, err
				}
				gate := &codexInterruptWriteGate{Conn: raw, entered: make(chan struct{}), release: make(chan struct{})}
				gates <- gate
				return gate, nil
			}}
			target := codexWebsocketTarget{channelID: 1, url: upstream.URL}
			dial := func() (*websocket.Conn, *websocket.Conn, *codexInterruptWriteGate) {
				t.Helper()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstream.URL, nil)
				if err != nil {
					t.Fatal(err)
				}
				conn, resp, err := session.dial(ctx, dialer, target, req, codexWebsocketTimeouts{idle: time.Minute, ping: time.Minute})
				if resp != nil && resp.Body != nil {
					_ = resp.Body.Close()
				}
				if err != nil {
					t.Fatal(err)
				}
				peer, gate := <-peers, <-gates
				session.setStreamingConn(conn)
				return conn, peer, gate
			}
			read := func(conn *websocket.Conn) codexWebsocketRead {
				t.Helper()
				// Bound the test even if a regression holds the state lock in Write.
				reads := make(chan codexWebsocketRead, 1)
				go func() {
					event, err := session.nextRead(ctx, conn)
					if err != nil {
						event.err = err
					}
					reads <- event
				}()
				select {
				case event := <-reads:
					return event
				case <-ctx.Done():
					t.Fatal("session reader blocked behind interrupt write")
					return codexWebsocketRead{}
				}
			}
			conn, peer, gate := dial()
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(gate.release) }) }
			t.Cleanup(release)
			if err := peer.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-active"}}`)); err != nil {
				t.Fatal(err)
			}
			if event := read(conn); event.err != nil {
				t.Fatal(event.err)
			}
			gate.armed.Store(true)
			forwarded := make(chan bool, 1)
			go func() {
				forwarded <- session.forwardInterrupt([]byte(`{"type":"response.interrupt","response_id":"resp-active"}`))
			}()
			select {
			case <-gate.entered:
			case <-ctx.Done():
				t.Fatal("interrupt did not reach write barrier")
			}
			switch outcome {
			case "terminal":
				if err := peer.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-active","output":[]}}`)); err != nil {
					t.Fatal(err)
				}
				if event := read(conn); event.err != nil || event.terminal != "response.completed" {
					t.Fatalf("terminal did not progress during blocked interrupt: %+v", event)
				}
				release()
				if !<-forwarded {
					t.Fatal("interrupt accepted by live snapshot was not written")
				}
				_ = peer.SetReadDeadline(time.Now().Add(time.Second))
				var interrupt map[string]any
				if err := peer.ReadJSON(&interrupt); err != nil || interrupt["response_id"] != "resp-active" {
					t.Fatalf("accepted interrupt=%v err=%v", interrupt, err)
				}
				if session.forwardInterrupt([]byte(`{"type":"response.interrupt","response_id":"resp-active"}`)) {
					t.Fatal("terminal turn accepted a later interrupt")
				}
			case "disconnect":
				_ = peer.Close()
				if event := read(conn); event.err == nil {
					t.Fatal("disconnect did not progress during blocked interrupt")
				}
				release()
				if <-forwarded {
					t.Fatal("disconnected turn reported successful interrupt")
				}
			case "replacement":
				closed := make(chan struct{})
				go func() { session.CloseTransport(); close(closed) }()
				select {
				case <-closed:
				case <-ctx.Done():
					t.Fatal("CloseTransport blocked behind interrupt write")
				}
				replacement, replacementPeer, _ := dial()
				release()
				if <-forwarded {
					t.Fatal("closed original socket reported successful interrupt")
				}
				if reused, ok := session.connectionReusable(target); !ok || reused != replacement {
					t.Fatal("failed old interrupt invalidated the replacement socket")
				}
				if err := replacementPeer.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-next"}}`)); err != nil {
					t.Fatal(err)
				}
				if event := read(replacement); event.err != nil {
					t.Fatal(event.err)
				}
				if session.forwardInterrupt([]byte(`{"type":"response.interrupt","response_id":"resp-active"}`)) {
					t.Fatal("old response interrupt reached the replacement turn")
				}
				if !session.forwardInterrupt([]byte(`{"type":"response.interrupt","response_id":"resp-next"}`)) {
					t.Fatal("current response interrupt was not forwarded")
				}
				_ = replacementPeer.SetReadDeadline(time.Now().Add(time.Second))
				var interrupt map[string]any
				if err := replacementPeer.ReadJSON(&interrupt); err != nil || interrupt["response_id"] != "resp-next" {
					t.Fatalf("replacement interrupt=%v err=%v", interrupt, err)
				}
			}
		})
	}
}

func TestResponsesWebsocketNativeLateInterruptDoesNotReachNextTurn(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		for _, responseID := range []string{"resp-first", "resp-next"} {
			var request map[string]any
			if err := conn.ReadJSON(&request); err != nil {
				t.Error(err)
				return
			}
			if request["type"] != "response.create" {
				t.Errorf("late interrupt reached upstream: %#v", request)
				return
			}
			_ = conn.WriteJSON(map[string]any{"type": "response.completed", "response": map[string]any{"id": responseID, "output": []any{}, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}})
		}
	}))
	defer upstream.Close()
	env := setupProxyTestEnv(t, []testChannel{{name: "late-interrupt", upstreamProtocol: "codex", websockets: true, models: "gpt-test"}}, map[int]string{0: upstream.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"type": "response.create", "model": "gpt-test", "input": []any{map[string]any{"role": "user", "content": "hello"}}}
	if err := conn.WriteJSON(request); err != nil {
		t.Fatal(err)
	}
	readWebsocketUntilType(t, conn, "response.completed")
	if err := conn.WriteJSON(map[string]any{"type": "response.interrupt", "response_id": "resp-first"}); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(request); err != nil {
		t.Fatal(err)
	}
	var event map[string]any
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatal(err)
	}
	if event["type"] != "response.completed" || event["response"].(map[string]any)["id"] != "resp-next" {
		t.Fatalf("next turn event=%#v", event)
	}
}

func TestResponsesWebsocketNativeInterruptFailureDoesNotPoisonTurns(t *testing.T) {
	for _, timing := range []string{"before_terminal", "between_turns", "next_turn"} {
		t.Run(timing, func(t *testing.T) {
			var connections atomic.Int32
			idleFrameConsumed := make(chan struct{})
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = conn.Close() }()
				if connections.Add(1) != 1 {
					t.Error("interrupt acknowledgement caused an upstream reconnect")
					return
				}
				conn.SetPongHandler(func(data string) error {
					if data == "interrupt-read" {
						close(idleFrameConsumed)
					}
					return nil
				})
				write := func(payload string) bool {
					if err := conn.WriteMessage(websocket.TextMessage, []byte(payload)); err != nil {
						t.Error(err)
						return false
					}
					return true
				}
				read := func(want string) bool {
					var request map[string]any
					if err := conn.ReadJSON(&request); err != nil {
						t.Error(err)
						return false
					}
					if request["type"] != want {
						t.Errorf("upstream request=%v, want %s", request, want)
						return false
					}
					return true
				}
				if !read("response.create") ||
					!write(`{"type":"response.created","response":{"id":"resp-first"}}`) ||
					!write(`{"type":"response.output_text.delta","delta":"partial"}`) ||
					!read("response.interrupt") {
					return
				}
				const interruptFailed = `{"type":"response.interrupt.failed","response_id":"resp-first","error":{"type":"invalid_request_error","code":"response_not_in_progress","message":"This response is no longer in progress.","param":"response_id"},"sequence_number":10}`
				if timing == "before_terminal" && !write(interruptFailed) {
					return
				}
				if !write(`{"type":"response.completed","response":{"id":"resp-first","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}`) {
					return
				}
				if timing == "between_turns" {
					if !write(interruptFailed) {
						return
					}
					// Pong proves the reader consumed the preceding error before reuse.
					if err := conn.WriteControl(websocket.PingMessage, []byte("interrupt-read"), time.Now().Add(time.Second)); err != nil {
						t.Error(err)
						return
					}
				}
				if !read("response.create") {
					return
				}
				// Delay the old acknowledgement until after the next reuse check.
				if timing == "next_turn" && !write(interruptFailed) {
					return
				}
				if !write(`{"type":"response.completed","response":{"id":"resp-next","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}`) {
					return
				}
				_, _, _ = conn.ReadMessage()
			}))
			defer upstream.Close()
			env := setupProxyTestEnvWithSettings(t, []testChannel{{
				name: "interrupt-failure", upstreamProtocol: "codex", websockets: true, models: "gpt-test",
			}}, map[int]string{0: upstream.URL}, map[string]string{"cooldown_fallback_enabled": "false"})
			conn := dialResponsesWebsocket(t, env.engine)
			if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			request := map[string]any{"type": "response.create", "model": "gpt-test", "input": []any{map[string]any{"role": "user", "content": "work"}}}
			if err := conn.WriteJSON(request); err != nil {
				t.Fatal(err)
			}
			readWebsocketUntilType(t, conn, "response.output_text.delta")
			if err := conn.WriteJSON(map[string]any{"type": "response.interrupt", "response_id": "resp-first"}); err != nil {
				t.Fatal(err)
			}
			readCompleted := func(wantID string) {
				t.Helper()
				var event map[string]any
				if err := conn.ReadJSON(&event); err != nil {
					t.Fatal(err)
				}
				response, _ := event["response"].(map[string]any)
				if event["type"] != "response.completed" || response["id"] != wantID {
					t.Fatalf("received=%v, want completed %s", event, wantID)
				}
			}
			readCompleted("resp-first")
			if timing == "between_turns" {
				select {
				case <-idleFrameConsumed:
				case <-time.After(3 * time.Second):
					t.Fatal("upstream reader did not consume the interrupt acknowledgement")
				}
			}
			request["previous_response_id"] = "resp-first"
			if err := conn.WriteJSON(request); err != nil {
				t.Fatal(err)
			}
			readCompleted("resp-next")
			if got := connections.Load(); got != 1 {
				t.Fatalf("upstream connections=%d, want 1", got)
			}
		})
	}
}

/**
 * @brief 验证原生 WebSocket 限流只报告错误码时也按恢复时间冷却当前 Key，Retry-After 可位于顶层或 error.headers。
 * @param t 测试上下文。
 */
func TestResponsesWebsocketNativeCodeOnlyCapacityCoolsReportingKey(t *testing.T) {
	for name, frame := range map[string]string{
		"top_level_headers": `{"type":"error","error":{"code":"turn_rate_limit_exceeded"},"headers":{"retry-after":"7"}}`,
		"error_headers":     `{"type":"error","error":{"code":"turn_rate_limit_exceeded","headers":{"retry-after":"7"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = conn.Close() }()
				if _, _, err := conn.ReadMessage(); err != nil {
					t.Error(err)
					return
				}
				_ = conn.WriteMessage(websocket.TextMessage, []byte(frame))
			}))
			defer upstream.Close()
			env := setupProxyTestEnv(t, []testChannel{{name: "capacity-code-only", upstreamProtocol: "codex", websockets: true, models: "gpt-test,gpt-other"}}, map[int]string{0: upstream.URL})
			conn := dialResponsesWebsocket(t, env.engine)
			if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			before := time.Now()
			if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "gpt-test", "input": []any{map[string]any{"role": "user", "content": "hello"}}}); err != nil {
				t.Fatal(err)
			}
			var event map[string]any
			if err := conn.ReadJSON(&event); err != nil {
				t.Fatal(err)
			}
			if event["type"] != "error" {
				t.Fatalf("capacity event=%#v", event)
			}
			if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseInternalServerErr) {
				t.Fatalf("capacity close=%v", err)
			}
			entry := waitForProxyLog(t, env, "gpt-test")
			if entry.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("capacity status=%d want=429", entry.StatusCode)
			}
			cooldowns, err := env.store.GetAllKeyCooldowns(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			configs, err := env.store.ListConfigs(context.Background())
			if err != nil || len(configs) != 1 {
				t.Fatalf("configs=%v err=%v", configs, err)
			}
			until := cooldowns[configs[0].ID][0]
			if until.Before(before.Add(6*time.Second)) || until.After(time.Now().Add(8*time.Second)) {
				t.Fatalf("capacity cooldown=%v", until)
			}
			modelCooldowns, err := env.store.GetAllModelCooldowns(context.Background())
			if err != nil || len(modelCooldowns[configs[0].ID]) != 0 {
				t.Fatalf("model cooldowns=%v err=%v, want none", modelCooldowns, err)
			}
			if got := configs[0].CooldownUntil; got != until.Unix() {
				t.Fatalf("channel cooldown=%d, want deadline of its only Key (%d)", got, until.Unix())
			}
		})
	}
}

/**
 * @brief 验证原生 WebSocket 缺少 type 的策略拦截帧立即结束回合，以 400 错误帧返回且不冷却、不换渠道。
 * @param t 测试上下文。
 */
func TestResponsesWebsocketNativeUntypedPolicyErrorEndsTurn(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Error(err)
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-blocked","status":"in_progress"}}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"error":{"code":"bio_policy","message":"This content was flagged for possible biological risk."},"sequence_number":7}`))
		// 不主动关闭：回合必须由错误帧本身结束。
		_, _, _ = conn.ReadMessage()
	}))
	defer upstream.Close()
	var fallbackCalls atomic.Int32
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls.Add(1)
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	defer fallback.Close()
	env := setupProxyTestEnv(t, []testChannel{
		{name: "policy-blocked", upstreamProtocol: "codex", websockets: true, models: "gpt-test", priority: 100},
		{name: "must-not-run", upstreamProtocol: "codex", websockets: true, models: "gpt-test", priority: 50},
	}, map[int]string{0: upstream.URL, 1: fallback.URL})
	conn := dialResponsesWebsocket(t, env.engine)
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "gpt-test", "input": []any{map[string]any{"role": "user", "content": "blocked"}}}); err != nil {
		t.Fatal(err)
	}
	var event struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
		Error  struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	for event.Type != "error" {
		if err := conn.ReadJSON(&event); err != nil {
			t.Fatal(err)
		}
	}
	if event.Status != http.StatusBadRequest || event.Error.Code != "bio_policy" {
		t.Fatalf("error event=%+v, want status 400 with bio_policy", event)
	}
	if got := fallbackCalls.Load(); got != 0 {
		t.Fatalf("fallback calls=%d, want 0", got)
	}
	ctx := context.Background()
	keyCooldowns, err := env.store.GetAllKeyCooldowns(ctx)
	if err != nil || len(keyCooldowns) != 0 {
		t.Fatalf("key cooldowns=%v err=%v, want none", keyCooldowns, err)
	}
	modelCooldowns, err := env.store.GetAllModelCooldowns(ctx)
	if err != nil || len(modelCooldowns) != 0 {
		t.Fatalf("model cooldowns=%v err=%v, want none", modelCooldowns, err)
	}
	channelCooldowns, err := env.store.GetAllChannelCooldowns(ctx)
	if err != nil || len(channelCooldowns) != 0 {
		t.Fatalf("channel cooldowns=%v err=%v, want none", channelCooldowns, err)
	}
}
