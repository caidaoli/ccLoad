package app

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ccLoad/internal/codexauth"
	"ccLoad/internal/model"
	"ccLoad/internal/storage"
	"ccLoad/internal/traffic"

	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
)

/**
 * @brief 关闭服务后仍可查询的存储，真实关闭交给测试清理。
 */
type keepOpenStore struct{ storage.Store }

/**
 * @brief 忽略服务关闭流程对存储的关闭。
 * @return 恒为 nil。
 */
func (keepOpenStore) Close() error { return nil }

/**
 * @brief 建立经生产上游客户端转发的代理环境。
 * @param t 测试上下文。
 * @param channels 初始渠道。
 * @param upstreamURLs 按渠道下标指定的上游地址。
 * @return 代理环境；其 store 在 Server.Shutdown 之后仍可查询。
 */
func setupTrafficTestEnv(t *testing.T, channels []testChannel, upstreamURLs map[int]string) *proxyTestEnv {
	t.Helper()
	var backing storage.Store
	cs := newInMemoryTestConfig(t, nil, func(store storage.Store) storage.Store {
		backing = store
		return keepOpenStore{store}
	})
	t.Cleanup(func() { _ = backing.Close() })
	loadStartupSettings(cs)
	client := newUpstreamHTTPClient(buildHTTPTransport(false, len(channels)), 0)
	srv := newProxyServer(cs, loadServerRuntimeConfig(cs), client, client, testLogBatchTimeout)
	srv.protocolRegistry = testProtocolRegistry
	srv.authService = NewAuthService(os.Getenv("CCLOAD_PASS"), nil, cs.store, cs)
	srv.startProxyWorkers()
	cleanupTestServer(t, srv)
	return setupProxyTestEnvWithServer(t, srv, channels, upstreamURLs)
}

/**
 * @brief 关闭服务，使剩余流量落库。
 * @param t 测试上下文。
 * @param srv 待关闭的服务。
 */
func shutdownForTraffic(t *testing.T, srv *Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

/**
 * @brief 覆盖当前时刻前后一小时的查询条件。
 * @return 不含维度限制的筛选条件。
 */
func recentTraffic() model.TrafficFilter {
	return model.TrafficFilter{Since: time.Now().Add(-time.Hour), Until: time.Now().Add(time.Hour)}
}

/**
 * @brief 查询流量合计。
 * @param t 测试上下文。
 * @param store 待查询的存储。
 * @param filter 查询条件。
 * @return 四个方向的字节数。
 */
func trafficTotals(t *testing.T, store storage.Store, filter model.TrafficFilter) model.TrafficBytes {
	t.Helper()
	totals, err := store.TrafficTotals(context.Background(), filter)
	if err != nil {
		t.Fatalf("TrafficTotals: %v", err)
	}
	return totals
}

/**
 * @brief 按维度查询排行并以键索引。
 * @param t 测试上下文。
 * @param store 待查询的存储。
 * @param groupBy 分组维度。
 * @return 键到排行行的映射。
 */
func trafficRank(t *testing.T, store storage.Store, groupBy model.TrafficGroupBy) map[string]model.TrafficRankRow {
	t.Helper()
	rows, err := store.TrafficRank(context.Background(), recentTraffic(), groupBy)
	if err != nil {
		t.Fatalf("TrafficRank(%s): %v", groupBy, err)
	}
	byKey := make(map[string]model.TrafficRankRow, len(rows))
	for _, row := range rows {
		byKey[row.Key] = row
	}
	return byKey
}

/**
 * @brief 记录收到的请求体字节数后按固定状态与正文应答的上游。
 * @param t 测试上下文。
 * @param status 应答状态码。
 * @param reply 应答正文。
 * @param received 累计收到的请求体字节数。
 * @return 监听本地端口的上游服务。
 */
func newCountingUpstream(t *testing.T, status int, reply string, received *atomic.Int64) *httptest.Server {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		received.Add(n)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(upstream.Close)
	return upstream
}

/**
 * @brief OpenAI 上游的成功应答正文。
 */
const trafficOKReply = `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`

/**
 * @brief 验证换渠道时客户端量只记一次、上游量按每次发送记账，且实体删除后名称仍可查。
 * @param t 测试上下文。
 */
func TestProxyTrafficChannelFailover(t *testing.T) {
	const failReply = `{"error":{"message":"upstream exploded","type":"server_error"}}`
	var firstReceived, secondReceived atomic.Int64
	first := newCountingUpstream(t, http.StatusInternalServerError, failReply, &firstReceived)
	second := newCountingUpstream(t, http.StatusOK, trafficOKReply, &secondReceived)

	env := setupTrafficTestEnv(t, []testChannel{
		{name: "first", models: "gpt-4o", apiKey: "sk-first"},
		{name: "second", apiKey: "sk-second", modelEntries: []model.ModelEntry{{Model: "gpt-4o", RedirectModel: "gpt-4o-mini"}}},
	}, map[int]string{0: first.URL, 1: second.URL})
	backing := env.store

	token := &model.AuthToken{Token: model.HashToken("traffic-key"), Description: "billing team", IsActive: true}
	if err := backing.CreateAuthToken(context.Background(), token); err != nil {
		t.Fatalf("CreateAuthToken: %v", err)
	}
	if err := env.server.authService.ReloadAuthTokens(); err != nil {
		t.Fatalf("ReloadAuthTokens: %v", err)
	}

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"` + strings.Repeat("a", 1<<20) + `"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer traffic-key")
	w := serveHTTP(t, env.engine, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	if firstReceived.Load() < 1<<20 || secondReceived.Load() < 1<<20 {
		t.Fatalf("upstreams received %d and %d bytes, want both to get the whole body", firstReceived.Load(), secondReceived.Load())
	}
	configs, err := backing.ListConfigs(context.Background())
	if err != nil {
		t.Fatalf("ListConfigs: %v", err)
	}
	channelIDs := make(map[string]int64, len(configs))
	for _, cfg := range configs {
		channelIDs[cfg.Name] = cfg.ID
	}

	shutdownForTraffic(t, env.server)

	want := model.TrafficBytes{
		ClientIn:    int64(len(body)),
		ClientOut:   int64(w.Body.Len()),
		UpstreamOut: firstReceived.Load() + secondReceived.Load(),
		UpstreamIn:  int64(len(failReply) + len(trafficOKReply)),
	}
	if got := trafficTotals(t, backing, recentTraffic()); got != want {
		t.Fatalf("totals = %+v, want %+v", got, want)
	}
	proxied := recentTraffic()
	proxied.Protocol, proxied.Source, proxied.RequestModel = "openai", model.LogSourceProxy, "gpt-4o"
	if got := trafficTotals(t, backing, proxied); got != want {
		t.Fatalf("proxy/openai/gpt-4o totals = %+v, want %+v", got, want)
	}

	// 删除实体后只剩流量写入时记录的名称。
	if err := backing.DeleteConfig(context.Background(), channelIDs["first"]); err != nil {
		t.Fatalf("DeleteConfig: %v", err)
	}
	if err := backing.DeleteAuthToken(context.Background(), token.ID); err != nil {
		t.Fatalf("DeleteAuthToken: %v", err)
	}
	channels := trafficRank(t, backing, model.TrafficGroupChannel)
	for name, expected := range map[string]model.TrafficBytes{
		"first":  {UpstreamOut: firstReceived.Load(), UpstreamIn: int64(len(failReply))},
		"second": {UpstreamOut: secondReceived.Load(), UpstreamIn: int64(len(trafficOKReply))},
	} {
		row := channels[strconv.FormatInt(channelIDs[name], 10)]
		if row.Name != name || row.Bytes != expected {
			t.Fatalf("channel %s rank = %+v, want %+v", name, row, expected)
		}
	}
	tokens := trafficRank(t, backing, model.TrafficGroupToken)
	if row := tokens[strconv.FormatInt(token.ID, 10)]; row.Name != "billing team" || !row.Deleted || row.Bytes != want {
		t.Fatalf("token rank = %+v, want %+v", row, want)
	}
	forwarded := trafficRank(t, backing, model.TrafficGroupForwardModel)
	if got := forwarded["gpt-4o"].Bytes.UpstreamOut; got != firstReceived.Load() {
		t.Fatalf("forward model gpt-4o upstream out = %d, want %d", got, firstReceived.Load())
	}
	if got := forwarded["gpt-4o-mini"].Bytes.UpstreamOut; got != secondReceived.Load() {
		t.Fatalf("forward model gpt-4o-mini upstream out = %d, want %d", got, secondReceived.Load())
	}
}

/**
 * @brief 返回 data 的 gzip 压缩结果。
 * @param t 测试上下文。
 * @param data 原文。
 * @return 压缩后的字节。
 */
func gzipBytes(t *testing.T, data string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := io.WriteString(zw, data); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

/**
 * @brief 验证客户端压缩上传与上游压缩应答都按线上字节记账。
 * @param t 测试上下文。
 */
func TestProxyTrafficCountsCompressedWireBytes(t *testing.T) {
	compressedReply := gzipBytes(t, trafficOKReply)
	var received atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		received.Add(n)
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			t.Errorf("Accept-Encoding = %q, want gzip", r.Header.Get("Accept-Encoding"))
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(compressedReply)
	}))
	t.Cleanup(upstream.Close)
	env := setupTrafficTestEnv(t, []testChannel{{name: "only", models: "gpt-4o", apiKey: "sk-only"}},
		map[int]string{0: upstream.URL})

	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"` + strings.Repeat("a", 64<<10) + `"}]}`
	compressedBody := gzipBytes(t, body)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(compressedBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("x-api-key", "test-api-key")
	w := serveHTTP(t, env.engine, req)
	if w.Code != http.StatusOK || !json.Valid(w.Body.Bytes()) {
		t.Fatalf("status = %d: %q", w.Code, w.Body.String())
	}

	shutdownForTraffic(t, env.server)

	want := model.TrafficBytes{
		ClientIn:    int64(len(compressedBody)),
		ClientOut:   int64(w.Body.Len()),
		UpstreamOut: received.Load(),
		UpstreamIn:  int64(len(compressedReply)),
	}
	if got := trafficTotals(t, env.store, recentTraffic()); got != want {
		t.Fatalf("totals = %+v, want %+v", got, want)
	}
}

/**
 * @brief 验证 SSE 传输中实时曲线即有数据，客户端中途取消后只记已传部分。
 * @param t 测试上下文。
 */
func TestProxyTrafficStreamingCancel(t *testing.T) {
	const firstEvent = `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n\n"
	var received atomic.Int64
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		received.Add(n)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, firstEvent)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	t.Cleanup(upstream.Close)
	env := setupTrafficTestEnv(t, []testChannel{{name: "only", models: "gpt-4o", apiKey: "sk-only"}},
		map[int]string{0: upstream.URL})
	proxy := httptest.NewServer(env.engine)
	t.Cleanup(proxy.Close)

	body := `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxy.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", "test-api-key")
	resp, err := proxy.Client().Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	read := make([]byte, len(firstEvent))
	if _, err := io.ReadFull(resp.Body, read); err != nil {
		t.Fatalf("read first event: %v", err)
	}

	// 曲线只含已结束的整秒，请求仍在传输时最多约 1 秒后可见。
	deadline := time.Now().Add(3 * time.Second)
	for {
		var live model.TrafficPeak
		for _, second := range env.server.traffic.Snapshot(0).Curve {
			live.In += second.In
			live.Out += second.Out
		}
		if live.In > 0 && live.Out > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("live curve = %+v while streaming, want traffic in both directions", live)
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	select {
	case <-upstreamCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream request was not canceled")
	}
	shutdownForTraffic(t, env.server)

	got := trafficTotals(t, env.store, recentTraffic())
	if got.ClientIn != int64(len(body)) || got.UpstreamOut != received.Load() || got.UpstreamIn != int64(len(firstEvent)) {
		t.Fatalf("totals = %+v, want client in %d, upstream out %d, upstream in %d", got, len(body), received.Load(), len(firstEvent))
	}
	if got.ClientOut < int64(len(read)) {
		t.Fatalf("client out = %d, want at least the %d bytes the client read", got.ClientOut, len(read))
	}
}

/**
 * @brief 验证代理请求中触发的 OAuth 刷新不计入流量，即使经同一计量客户端发送。
 * @param t 测试上下文。
 */
func TestProxyTrafficExcludesOAuthRefresh(t *testing.T) {
	const rejected = `{"error":{"type":"authentication_error","message":"expired"}}`
	const completed = `data: {"type":"response.completed","response":{"id":"r1","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n"
	var received, attempts, refreshes atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		received.Add(n)
		if attempts.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, rejected)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completed)
	}))
	t.Cleanup(upstream.Close)
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		refreshes.Add(1)
		_, _ = io.WriteString(w, `{"access_token":"at-new","refresh_token":"rt-new","expires_in":604800}`)
	}))
	t.Cleanup(tokenServer.Close)

	env := setupTrafficTestEnv(t, []testChannel{{
		name: "codex", upstreamProtocol: "codex", models: "gpt-test",
		authType:        model.AuthTypeCodexOAuth,
		oauthCredential: codexProxyTestCredential(t, "at-old", "rt-old", "account-traffic"),
	}}, map[int]string{0: upstream.URL})
	metered := env.server.client
	service := codexauth.NewService(metered)
	service.TokenURL = tokenServer.URL
	env.server.codexCredentials.service = service
	env.server.codexCredentials.clientFor = func(*model.Config) *http.Client { return metered }

	response := doProxyRequest(t, env.engine, "/v1/responses", map[string]any{
		"model": "gpt-test", "stream": false, "input": "hello",
	}, nil)
	if response.Code != http.StatusOK || refreshes.Load() != 1 {
		t.Fatalf("status = %d, refreshes = %d: %s", response.Code, refreshes.Load(), response.Body.String())
	}

	shutdownForTraffic(t, env.server)

	got := trafficTotals(t, env.store, recentTraffic())
	if got.UpstreamOut != received.Load() || got.UpstreamIn != int64(len(rejected)+len(completed)) {
		t.Fatalf("totals = %+v, want upstream out %d in %d", got, received.Load(), len(rejected)+len(completed))
	}
}

/**
 * @brief 验证自动判档的收发量不记到触发它的客户端请求名下。
 * @param t 测试上下文。
 */
func TestProxyTrafficExcludesReasoningJudge(t *testing.T) {
	judge := newReasoningAutoJudge(t, "low")
	business := newReasoningAutoBusiness(t)
	env := setupReasoningAutoTestEnv(t, judge.server.URL, []testChannel{{
		name: "business", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.server.URL})
	// 判定与业务上游都是内存服务，在其传输外层套上生产同款计量传输。
	env.server.client = &http.Client{Transport: traffic.NewTransport(env.server.client.Transport, false)}

	reasoningAutoRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("What is 2+2?"), nil)

	requests := business.snapshot()
	if len(requests) != 1 || len(judge.snapshot()) != 1 {
		t.Fatalf("business calls = %d, judge calls = %d, want 1 each", len(requests), len(judge.snapshot()))
	}
	var upstreamOut int64
	for _, point := range env.server.traffic.Take().Points {
		upstreamOut += point.Bytes.UpstreamOut
	}
	if upstreamOut != int64(len(requests[0])) {
		t.Fatalf("upstream out = %d, want only the %d business bytes", upstreamOut, len(requests[0]))
	}
}

/**
 * @brief 计算 permessage-deflate 消息在线上的载荷字节数。
 * @param t 测试上下文。
 * @param message 压缩前的消息。
 * @return 去掉 RFC 7692 规定省略的 4 字节尾部后的压缩长度，压缩等级同 gorilla 服务端默认值。
 */
func deflatedMessageSize(t *testing.T, message []byte) int64 {
	t.Helper()
	var buf bytes.Buffer
	fw, err := flate.NewWriter(&buf, flate.BestSpeed)
	if err != nil {
		t.Fatalf("flate writer: %v", err)
	}
	if _, err := fw.Write(message); err != nil {
		t.Fatalf("flate write: %v", err)
	}
	if err := fw.Flush(); err != nil {
		t.Fatalf("flate flush: %v", err)
	}
	return int64(buf.Len() - 4)
}

/**
 * @brief 发送一个下游 WebSocket 回合并读到终态。
 * @param t 测试上下文。
 * @param conn 下游连接。
 * @param request 客户端消息。
 * @return 本回合客户端侧的收发字节数。
 */
func runTrafficWebsocketTurn(t *testing.T, conn *websocket.Conn, request string) model.TrafficBytes {
	t.Helper()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
		t.Fatalf("write turn: %v", err)
	}
	bytes := model.TrafficBytes{ClientIn: int64(len(request))}
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read turn: %v", err)
		}
		bytes.ClientOut += int64(len(message))
		switch gjson.GetBytes(message, "type").String() {
		case "response.completed":
			return bytes
		case "error", "response.failed":
			t.Fatalf("turn failed: %s", message)
		}
	}
}

/**
 * @brief 验证复用的上游 WebSocket 按回合归属模型，入站按压缩后的线上载荷记账。
 * @param t 测试上下文。
 */
func TestProxyTrafficNativeWebsocketTurns(t *testing.T) {
	delta := []byte(`{"type":"response.output_text.delta","delta":"` + strings.Repeat("compress me ", 64<<10) + `"}`)
	turns := make(chan model.TrafficBytes, 2)
	var connections atomic.Int32
	upgrader := websocket.Upgrader{EnableCompression: true, CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		connections.Add(1)
		for turn := 1; ; turn++ {
			_, message, err := conn.ReadMessage()
			if err != nil {
				return
			}
			got := model.TrafficBytes{UpstreamOut: int64(len(message))}
			completed := fmt.Appendf(nil, `{"type":"response.completed","response":{"id":"resp-%d","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`, turn)
			for _, event := range [][]byte{delta, completed} {
				got.UpstreamIn += deflatedMessageSize(t, event)
			}
			// 控制帧不计入流量。
			_ = conn.WriteControl(websocket.PingMessage, []byte("keepalive"), time.Now().Add(time.Second))
			turns <- got
			for _, event := range [][]byte{delta, completed} {
				if err := conn.WriteMessage(websocket.TextMessage, event); err != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(upstream.Close)
	env := setupTrafficTestEnv(t, []testChannel{{
		name: "native", upstreamProtocol: "codex", websockets: true, apiKey: "sk-native",
		modelEntries: []model.ModelEntry{{Model: "gpt-a", RedirectModel: "gpt-wire"}, {Model: "gpt-b", RedirectModel: "gpt-wire"}},
	}}, map[int]string{0: upstream.URL})

	conn := dialResponsesWebsocketWithSessionID(t, env.engine, "traffic-turns")
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	// 实际模型变化会换新连接，两个请求模型因此重定向到同一个上游模型。
	want := make(map[string]model.TrafficBytes)
	for _, name := range []string{"gpt-a", "gpt-b"} {
		client := runTrafficWebsocketTurn(t, conn,
			`{"type":"response.create","model":"`+name+`","input":[{"role":"user","content":"`+strings.Repeat(name, 20<<10)+`"}]}`)
		want[name] = client.Plus(<-turns)
	}
	_ = conn.Close()
	shutdownForTraffic(t, env.server)

	if connections.Load() != 1 {
		t.Fatalf("upstream connections = %d, want one reused connection", connections.Load())
	}
	requested := trafficRank(t, env.store, model.TrafficGroupRequestModel)
	for name, expected := range want {
		if got := requested[name].Bytes; got != expected {
			t.Errorf("request model %s = %+v, want %+v", name, got, expected)
		}
	}
	total := want["gpt-a"].Plus(want["gpt-b"])
	upstreamOnly := model.TrafficBytes{UpstreamIn: total.UpstreamIn, UpstreamOut: total.UpstreamOut}
	if got := trafficRank(t, env.store, model.TrafficGroupForwardModel)["gpt-wire"].Bytes; got != upstreamOnly {
		t.Errorf("forward model gpt-wire = %+v, want %+v", got, upstreamOnly)
	}
	proxied := recentTraffic()
	proxied.Protocol, proxied.Source = "codex", model.LogSourceProxy
	if got := trafficTotals(t, env.store, proxied); got != total {
		t.Errorf("proxy/codex totals = %+v, want %+v", got, total)
	}
}

/**
 * @brief 验证上游 WebSocket 中途断开后，重放与 HTTP 回退都按实际发送记账，被拒握手不计。
 * @param t 测试上下文。
 */
func TestProxyTrafficNativeWebsocketReplay(t *testing.T) {
	const completed = `{"type":"response.completed","response":{"id":"resp-1","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`
	for _, tc := range []struct {
		name            string
		rejectReconnect bool
	}{
		{name: "reconnect with replay"},
		{name: "reconnect rejected, fall back to HTTP", rejectReconnect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var handshakes, sends atomic.Int32
			var received, replied atomic.Int64
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !websocket.IsWebSocketUpgrade(r) {
					n, _ := io.Copy(io.Discard, r.Body)
					sends.Add(1)
					received.Add(n)
					w.Header().Set("Content-Type", "text/event-stream")
					sent, _ := io.WriteString(w, "data: "+completed+"\n\n")
					replied.Add(int64(sent))
					return
				}
				first := handshakes.Add(1) == 1
				if !first && tc.rejectReconnect {
					w.WriteHeader(http.StatusUpgradeRequired)
					_, _ = io.WriteString(w, strings.Repeat("handshake rejected ", 32))
					return
				}
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Errorf("upgrade: %v", err)
					return
				}
				defer func() { _ = conn.Close() }()
				_, message, err := conn.ReadMessage()
				if err != nil {
					t.Errorf("read request: %v", err)
					return
				}
				sends.Add(1)
				received.Add(int64(len(message)))
				if first {
					return
				}
				replied.Add(int64(len(completed)))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(completed))
				_, _, _ = conn.ReadMessage()
			}))
			t.Cleanup(upstream.Close)
			env := setupTrafficTestEnv(t, []testChannel{{
				name: "native", models: "gpt-test", upstreamProtocol: "codex", websockets: true, apiKey: "sk-native",
			}}, map[int]string{0: upstream.URL})

			conn := dialResponsesWebsocket(t, env.engine)
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			want := runTrafficWebsocketTurn(t, conn, `{"type":"response.create","model":"gpt-test","input":[{"role":"user","content":"hello"}]}`)
			_ = conn.Close()
			shutdownForTraffic(t, env.server)

			if sends.Load() != 2 || handshakes.Load() != 2 {
				t.Fatalf("upstream saw %d sends and %d handshakes, want 2 of each", sends.Load(), handshakes.Load())
			}
			want.UpstreamOut, want.UpstreamIn = received.Load(), replied.Load()
			if got := trafficTotals(t, env.store, recentTraffic()); got != want {
				t.Fatalf("totals = %+v, want %+v", got, want)
			}
		})
	}
}

/**
 * @brief 验证本地预热、本地中断与回合外消息都计入客户端侧。
 * @param t 测试上下文。
 */
func TestProxyTrafficWebsocketClientMessages(t *testing.T) {
	const partial = `data: {"type":"response.created","response":{"id":"resp-1"}}` + "\n\n" +
		`data: {"type":"response.output_text.delta","delta":"partial"}` + "\n\n"
	var received atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		received.Add(n)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, partial)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(upstream.Close)
	env := setupTrafficTestEnv(t, []testChannel{{
		name: "http", models: "gpt-test", upstreamProtocol: "codex", apiKey: "sk-http",
	}}, map[int]string{0: upstream.URL})

	conn := dialResponsesWebsocket(t, env.engine)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var client model.TrafficBytes
	send := func(message string) {
		t.Helper()
		if err := conn.WriteMessage(websocket.TextMessage, []byte(message)); err != nil {
			t.Fatalf("write %s: %v", message, err)
		}
		client.ClientIn += int64(len(message))
	}
	readUntil := func(eventType string) {
		t.Helper()
		for {
			_, message, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("read until %s: %v", eventType, err)
			}
			client.ClientOut += int64(len(message))
			if gjson.GetBytes(message, "type").String() == eventType {
				return
			}
		}
	}

	send(`{"type":"response.create","model":"gpt-test","generate":false,"input":[{"role":"user","content":"warm up"}]}`)
	readUntil("response.completed")
	send(`{"type":"session.update"}`)
	readUntil("error")
	if received.Load() != 0 {
		t.Fatalf("upstream received %d bytes before the first generating turn", received.Load())
	}
	send(`{"type":"response.create","model":"gpt-test","input":[{"role":"user","content":"long task"}]}`)
	readUntil("response.output_text.delta")
	send(`{"type":"response.interrupt","response_id":"resp-1"}`)
	readUntil("response.incomplete")
	_ = conn.Close()
	shutdownForTraffic(t, env.server)

	want := client
	want.UpstreamOut, want.UpstreamIn = received.Load(), int64(len(partial))
	if got := trafficRank(t, env.store, model.TrafficGroupRequestModel)["gpt-test"].Bytes; got != want {
		t.Fatalf("request model gpt-test = %+v, want %+v", got, want)
	}
}

/**
 * @brief 启动只支持无认证 CONNECT 的 SOCKS5 代理。
 * @param t 测试上下文。
 * @param tunnels 累计建立的隧道数。
 * @return 代理监听地址。
 */
func newSOCKS5Proxy(t *testing.T, tunnels *atomic.Int32) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	serve := func(client net.Conn) {
		defer func() { _ = client.Close() }()
		// 问候 05 01 00；请求 05 01 00 01 + IPv4 + 端口。
		var greeting [3]byte
		var request [10]byte
		if _, err := io.ReadFull(client, greeting[:]); err != nil {
			t.Errorf("SOCKS5 greeting: %v", err)
			return
		}
		_, _ = client.Write([]byte{5, 0})
		if _, err := io.ReadFull(client, request[:]); err != nil || request[3] != 1 {
			t.Errorf("SOCKS5 request %x: %v", request, err)
			return
		}
		target, err := net.DialTCP("tcp", nil, &net.TCPAddr{
			IP: request[4:8], Port: int(binary.BigEndian.Uint16(request[8:])),
		})
		if err != nil {
			t.Errorf("SOCKS5 target: %v", err)
			return
		}
		defer func() { _ = target.Close() }()
		tunnels.Add(1)
		_, _ = client.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
		go func() {
			defer func() { _ = target.Close() }()
			_, _ = io.Copy(target, client)
		}()
		_, _ = io.Copy(client, target)
	}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(client)
		}
	}()
	return listener.Addr().String()
}

/**
 * @brief 验证 TLS 上游经各类渠道代理时，仍按压缩后的载荷计量。
 * @param t 测试上下文。
 */
func TestProxyTrafficNativeWebsocketThroughTLSAndProxies(t *testing.T) {
	completed := []byte(`{"type":"response.completed","response":{"id":"resp-1","output":[],"instructions":"` +
		strings.Repeat("compress me ", 1<<10) + `","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
	var tunnels atomic.Int32
	connect := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tunnels.Add(1)
		serveConnectTunnel(t, w, r)
	})
	httpProxy := httptest.NewServer(connect)
	t.Cleanup(httpProxy.Close)
	httpsProxy := httptest.NewTLSServer(connect)
	t.Cleanup(httpsProxy.Close)

	for _, tc := range []struct {
		name     string
		proxyURL string
	}{
		{name: "direct"},
		{name: "http proxy", proxyURL: httpProxy.URL},
		{name: "https proxy", proxyURL: httpsProxy.URL},
		{name: "socks5 proxy", proxyURL: "socks5://" + newSOCKS5Proxy(t, &tunnels)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tunnels.Store(0)
			var received atomic.Int64
			upgrader := websocket.Upgrader{EnableCompression: true, CheckOrigin: func(*http.Request) bool { return true }}
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Errorf("upgrade: %v", err)
					return
				}
				defer func() { _ = conn.Close() }()
				_, message, err := conn.ReadMessage()
				if err != nil {
					t.Errorf("read request: %v", err)
					return
				}
				received.Add(int64(len(message)))
				_ = conn.WriteMessage(websocket.TextMessage, completed)
				_, _, _ = conn.ReadMessage()
			}))
			t.Cleanup(upstream.Close)
			env := setupTrafficTestEnv(t, []testChannel{{
				name: "native", models: "gpt-test", upstreamProtocol: "codex", websockets: true, apiKey: "sk-native",
			}}, map[int]string{0: upstream.URL})
			env.server.skipTLSVerify = true
			configs, err := env.store.ListConfigs(context.Background())
			if err != nil {
				t.Fatalf("ListConfigs: %v", err)
			}
			configs[0].ProxyURL = tc.proxyURL
			if _, err := env.store.UpdateConfig(context.Background(), configs[0].ID, configs[0]); err != nil {
				t.Fatalf("UpdateConfig: %v", err)
			}
			env.server.InvalidateChannelListCache()

			conn := dialResponsesWebsocket(t, env.engine)
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			want := runTrafficWebsocketTurn(t, conn, `{"type":"response.create","model":"gpt-test","input":[{"role":"user","content":"hello"}]}`)
			_ = conn.Close()
			shutdownForTraffic(t, env.server)

			if proxied := tunnels.Load() == 1; proxied != (tc.proxyURL != "") {
				t.Fatalf("tunnels = %d with proxy %q", tunnels.Load(), tc.proxyURL)
			}
			want.UpstreamOut, want.UpstreamIn = received.Load(), deflatedMessageSize(t, completed)
			if got := trafficTotals(t, env.store, recentTraffic()); got != want {
				t.Fatalf("totals = %+v, want %+v", got, want)
			}
		})
	}
}
