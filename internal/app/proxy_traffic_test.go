package app

import (
	"bytes"
	"cmp"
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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/codebuddyauth"
	"ccLoad/internal/codexauth"
	"ccLoad/internal/cursorauth"
	"ccLoad/internal/model"
	"ccLoad/internal/storage"
	"ccLoad/internal/traffic"

	"github.com/gin-gonic/gin"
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
 * @brief 日志记录的接收与发送字节数。
 */
type loggedTraffic struct {
	In, Out int64
}

/**
 * @brief 合计两份流量。
 * @param other 另一份流量。
 * @return 两个方向各自之和。
 */
func (l loggedTraffic) plus(other loggedTraffic) loggedTraffic {
	return loggedTraffic{In: l.In + other.In, Out: l.Out + other.Out}
}

/**
 * @brief 发送一次代理请求，并给出其客户端侧流量。
 * @param t 测试上下文。
 * @param env 代理环境。
 * @param path 请求路径。
 * @param body 请求体，编码方式同 doProxyRequest。
 * @return 代理应答。
 * @return 网关从客户端收到与发给客户端的正文字节数。
 */
func doTrafficRequest(t *testing.T, env *proxyTestEnv, path string, body map[string]any) (*httptest.ResponseRecorder, loggedTraffic) {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	response := doProxyRequest(t, env.engine, path, body, nil)
	return response, loggedTraffic{In: int64(len(encoded)), Out: int64(response.Body.Len())}
}

/**
 * @brief 合计各日志的收发字节数，未记录的方向按 0 计。
 * @param entries 待合计的日志。
 * @return 接收与发送字节数。
 */
func sumTraffic(entries ...*model.LogEntry) loggedTraffic {
	var sum loggedTraffic
	for _, entry := range entries {
		if entry.TrafficIn != nil {
			sum.In += *entry.TrafficIn
		}
		if entry.TrafficOut != nil {
			sum.Out += *entry.TrafficOut
		}
	}
	return sum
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
 * @brief 应答首个 SSE 事件后等待放行，再写完其余事件的上游。
 * @param t 测试上下文。
 * @param received 累计收到的请求体字节数。
 * @return 监听本地端口的上游服务。
 * @return 放行函数，可重复调用；测试结束时自动放行。
 */
func newGatedStreamUpstream(t *testing.T, received *atomic.Int64) (*httptest.Server, func()) {
	t.Helper()
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		received.Add(n)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, trafficStreamHead)
		w.(http.Flusher).Flush()
		<-gate
		_, _ = io.WriteString(w, trafficStreamTail)
	}))
	t.Cleanup(upstream.Close)
	t.Cleanup(release)
	return upstream, release
}

/**
 * @brief OpenAI 上游分两段发送的流式应答。
 */
const (
	trafficStreamHead = `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n\n"                                                                                             ///< 放行前先到达的首段。
	trafficStreamTail = `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}` + "\n\ndata: [DONE]\n\n" ///< 放行后的结束段与用量。
)

/**
 * @brief 经本地端口发起流式请求，收到响应头后返回。
 * @param t 测试上下文。
 * @param env 代理环境。
 * @param body 请求体。
 * @return 尚未读完的响应正文，测试结束时关闭。
 */
func openTrafficStream(t *testing.T, env *proxyTestEnv, body string) io.Reader {
	t.Helper()
	proxy := httptest.NewServer(env.engine)
	t.Cleanup(proxy.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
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
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp.Body
}

/**
 * @brief 验证两次失败后换渠道成功的流式请求：失败日志不等流结束即可查到，各记自己那次发送；
 *        进行中的请求可查到当前收发量；客户端收发量只记在最后一条，各日志相加等于实际传输量。
 * @param t 测试上下文。
 */
func TestProxyLogTrafficAcrossFailover(t *testing.T) {
	const failReply = `{"error":{"message":"upstream exploded","type":"server_error"}}`
	var firstReceived, secondReceived, thirdReceived atomic.Int64
	first := newCountingUpstream(t, http.StatusInternalServerError, failReply, &firstReceived)
	second := newCountingUpstream(t, http.StatusInternalServerError, failReply, &secondReceived)
	third, finishStream := newGatedStreamUpstream(t, &thirdReceived)
	env := setupTrafficTestEnv(t, []testChannel{
		{name: "first", models: "gpt-4o", apiKey: "sk-first"},
		{name: "second", models: "gpt-4o", apiKey: "sk-second"},
		{name: "third", models: "gpt-4o", apiKey: "sk-third"},
	}, map[int]string{0: first.URL, 1: second.URL, 2: third.URL})

	body := `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	stream := openTrafficStream(t, env, body)
	for _, entry := range waitForProxyLogs(t, env, 2) {
		if want := (loggedTraffic{In: int64(len(failReply)), Out: firstReceived.Load()}); entry.StatusCode != http.StatusInternalServerError || sumTraffic(entry) != want {
			t.Fatalf("failure log = %+v, want only the bytes of its own attempt %+v", entry, want)
		}
	}

	if _, err := io.ReadFull(stream, make([]byte, len(trafficStreamHead))); err != nil {
		t.Fatalf("read stream head: %v", err)
	}
	live := loggedTraffic{In: int64(len(body) + len(trafficStreamHead)), Out: thirdReceived.Load() + int64(len(trafficStreamHead))}
	var active []*ActiveRequest
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		active = env.server.activeRequests.List()
		if len(active) == 1 && (loggedTraffic{In: active[0].TrafficIn, Out: active[0].TrafficOut}) == live {
			break
		}
	}
	if len(active) != 1 || (loggedTraffic{In: active[0].TrafficIn, Out: active[0].TrafficOut}) != live {
		t.Fatalf("active requests = %+v, want one with %+v", active, live)
	}

	finishStream()
	rest, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	shutdownForTraffic(t, env.server)

	want := loggedTraffic{
		In:  int64(len(body) + 2*len(failReply) + len(trafficStreamHead) + len(trafficStreamTail)),
		Out: int64(len(trafficStreamHead)+len(rest)) + firstReceived.Load() + secondReceived.Load() + thirdReceived.Load(),
	}
	if got := sumTraffic(waitForProxyLogs(t, env, 3)...); got != want {
		t.Fatalf("logs sum = %+v, want %+v", got, want)
	}
}

/**
 * @brief 全部渠道失败时，客户端收发量记在令牌用户可见的最后一条渠道日志上，不带令牌的汇总日志不含流量。
 * @param t 测试上下文。
 */
func TestProxyLogTrafficAllChannelsFailed(t *testing.T) {
	const failReply = `{"error":{"message":"upstream exploded","type":"server_error"}}`
	var received atomic.Int64
	upstream := newCountingUpstream(t, http.StatusInternalServerError, failReply, &received)
	env := setupTrafficTestEnv(t, []testChannel{
		{name: "first", models: "gpt-4o", apiKey: "sk-first"},
		{name: "second", models: "gpt-4o", apiKey: "sk-second"},
	}, map[int]string{0: upstream.URL, 1: upstream.URL})

	response, client := doTrafficRequest(t, env, "/v1/chat/completions", map[string]any{
		"model": "gpt-4o", "messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	if response.Code < http.StatusInternalServerError {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	shutdownForTraffic(t, env.server)

	var withClient, summaries int
	logs := waitForProxyLogs(t, env, 3)
	for _, entry := range logs {
		if entry.ChannelID == 0 {
			summaries++
			if entry.TrafficIn != nil || entry.TrafficOut != nil {
				t.Fatalf("summary log = %+v, want no traffic", entry)
			}
			continue
		}
		if sumTraffic(entry).In > int64(len(failReply)) {
			withClient++
		}
	}
	want := client.plus(loggedTraffic{In: int64(2 * len(failReply)), Out: received.Load()})
	if sum := sumTraffic(logs...); summaries != 1 || withClient != 1 || sum != want {
		t.Fatalf("summaries = %d, channel logs with client bytes = %d, sum = %+v, want %+v", summaries, withClient, sum, want)
	}
}

/**
 * @brief HEAD 响应的正文不会上线，不计入发送。
 * @param t 测试上下文。
 */
func TestProxyTrafficHeadHasNoClientOut(t *testing.T) {
	env := setupTrafficTestEnv(t, []testChannel{{name: "c", models: "gpt-4o", apiKey: "sk"}}, map[int]string{0: "http://127.0.0.1:1"})
	proxy := httptest.NewServer(env.engine)
	t.Cleanup(proxy.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodHead, proxy.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("x-api-key", "test-api-key")
	response, err := proxy.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	shutdownForTraffic(t, env.server)

	if totals := sumTraffic(waitForProxyLogs(t, env, 1)...); totals.Out != 0 {
		t.Fatalf("HEAD %d totals = %+v, want nothing sent", response.StatusCode, totals)
	}
}

/**
 * @brief 验证关闭开始、日志 Worker 已退出后才结束的请求仍会写出日志。
 * @param t 测试上下文。
 */
func TestShutdownKeepsLogOfInflightRequest(t *testing.T) {
	var received atomic.Int64
	upstream, finishStream := newGatedStreamUpstream(t, &received)
	env := setupTrafficTestEnv(t, []testChannel{{name: "only", models: "gpt-4o", apiKey: "sk-only"}},
		map[int]string{0: upstream.URL})
	stream := openTrafficStream(t, env, `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- env.server.Shutdown(ctx) }()
	<-env.server.shutdownCh
	env.server.wg.Wait()

	finishStream()
	streamed, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if err := <-stopped; err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if entry := waitForProxyLogs(t, env, 1)[0]; entry.StatusCode != http.StatusOK || sumTraffic(entry).Out != received.Load()+int64(len(streamed)) {
		t.Fatalf("log = %+v, want the completed stream with %d client bytes and %d upstream bytes sent", entry, len(streamed), received.Load())
	}
}

/**
 * @brief 验证检测日志在请求结束时带流量写入，即使请求上下文已先行取消。
 * @param t 测试上下文。
 */
func TestDetectionLogCarriesRequestTraffic(t *testing.T) {
	env := setupTrafficTestEnv(t, nil, nil)
	handle, done := env.server.beginTraffic()
	ctx, cancel := context.WithCancel(traffic.WithRequest(context.Background(), handle))
	attempt := handle.Attempt()
	attempt.AddUpstreamOut(5)
	attempt.AddUpstreamIn(7)
	env.server.persistDetectionLog(ctx, &model.LogEntry{
		Time: model.JSONTime{Time: time.Now()}, LogSource: model.LogSourceManualTest, ChannelID: 1, Model: "gpt-4o", StatusCode: http.StatusOK,
	})
	cancel()
	done()

	logs, err := env.store.ListLogs(context.Background(), time.Now().Add(-time.Minute), 10, 0, &model.LogFilter{LogSource: model.LogSourceManualTest})
	if err != nil || len(logs) != 1 {
		t.Fatalf("logs = %+v, error = %v, want 1", logs, err)
	}
	if got := sumTraffic(logs[0]); got != (loggedTraffic{In: 7, Out: 5}) {
		t.Fatalf("traffic = %+v, want in 7 out 5", got)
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

	want := loggedTraffic{
		In:  int64(len(compressedBody) + len(compressedReply)),
		Out: int64(w.Body.Len()) + received.Load(),
	}
	if got := sumTraffic(waitForProxyLogs(t, env, 1)...); got != want {
		t.Fatalf("totals = %+v, want %+v", got, want)
	}
}

/**
 * @brief 验证 SSE 传输中客户端取消后，日志只记已传部分。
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

	cancel()
	select {
	case <-upstreamCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream request was not canceled")
	}
	shutdownForTraffic(t, env.server)

	got := sumTraffic(waitForProxyLogs(t, env, 1)...)
	if want := int64(len(body) + len(firstEvent)); got.In != want {
		t.Fatalf("in = %d, want %d", got.In, want)
	}
	if want := received.Load() + int64(len(read)); got.Out < want {
		t.Fatalf("out = %d, want at least %d with the bytes the client read", got.Out, want)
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

	response, client := doTrafficRequest(t, env, "/v1/responses", map[string]any{
		"model": "gpt-test", "stream": false, "input": "hello",
	})
	if response.Code != http.StatusOK || refreshes.Load() != 1 {
		t.Fatalf("status = %d, refreshes = %d: %s", response.Code, refreshes.Load(), response.Body.String())
	}

	shutdownForTraffic(t, env.server)

	want := client.plus(loggedTraffic{In: int64(len(rejected) + len(completed)), Out: received.Load()})
	if got := sumTraffic(waitForProxyLogs(t, env, 2)...); got != want {
		t.Fatalf("totals = %+v, want %+v", got, want)
	}
}

/**
 * @brief 验证自动判档按网关开销单独记账，不记到触发它的客户端请求名下。
 * @param t 测试上下文。
 */
func TestProxyTrafficReasoningJudgeIsGatewayOverhead(t *testing.T) {
	const verdict = `{"model":"judge","answers":{"effort":{"type":"choice","choice":"low"}},"usage":{"input_tokens":1,"output_tokens":1}}`
	var judgeOut, businessOut atomic.Int64
	serve := func(reply string, received *atomic.Int64) *testHTTPServer {
		return newTestHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n, _ := io.Copy(io.Discard, r.Body)
			received.Add(n)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, reply)
		}))
	}
	judge, business := serve(verdict, &judgeOut), serve(trafficOKReply, &businessOut)
	env := setupReasoningAutoTestEnv(t, judge.URL, []testChannel{{
		name: "business", upstreamProtocol: "openai", models: "gpt-5.6-sol",
	}}, []string{business.URL})
	// 判定与业务上游都是内存服务，在其传输外层套上生产同款计量传输。
	env.server.client = &http.Client{Transport: traffic.NewTransport(env.server.client.Transport, false)}

	response, client := doTrafficRequest(t, env, "/v1/chat/completions", reasoningAutoChatBody("What is 2+2?"))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}

	want := map[string]loggedTraffic{
		"judge":       {In: int64(len(verdict)), Out: judgeOut.Load()},
		"gpt-5.6-sol": client.plus(loggedTraffic{In: int64(len(trafficOKReply)), Out: businessOut.Load()}),
	}
	for _, entry := range waitForProxyLogs(t, env, 2) {
		if got := sumTraffic(entry); got != want[entry.Model] {
			t.Fatalf("log of %s = %+v, want %+v", entry.Model, got, want[entry.Model])
		}
	}
}

/**
 * @brief 验证后台检测与管理测试的日志只记上游侧。
 * @param t 测试上下文。
 */
func TestProxyTrafficAdminDetections(t *testing.T) {
	const imageReply = `{"data":[{"b64_json":"aGVsbG8="}]}`
	callAdmin := func(t *testing.T, handler gin.HandlerFunc, channelID int64, body map[string]any) {
		t.Helper()
		c, _ := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/test", body))
		c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(channelID, 10)}}
		handler(c)
	}
	for _, tc := range []struct {
		name, source, model, reply string
		protocol                   string ///< 渠道 URL 声明的协议，空表示 openai。
		run                        func(t *testing.T, srv *Server, cfg *model.Config)
	}{
		{name: "manual test", source: model.LogSourceManualTest, model: "gpt-4o", reply: trafficOKReply,
			run: func(t *testing.T, srv *Server, cfg *model.Config) {
				callAdmin(t, srv.HandleChannelTest, cfg.ID, map[string]any{"model": "gpt-4o", "client_protocol": "openai"})
			}},
		{name: "manual chat", source: model.LogSourceManualChat, model: "gpt-4o", reply: trafficOKReply,
			run: func(t *testing.T, srv *Server, cfg *model.Config) {
				callAdmin(t, srv.HandleChannelChat, cfg.ID, map[string]any{"model": "gpt-4o", "client_protocol": "openai"})
			}},
		{name: "image test", source: model.LogSourceManualTest, model: "gpt-image-1", reply: imageReply,
			run: func(t *testing.T, srv *Server, cfg *model.Config) {
				callAdmin(t, srv.HandleChannelImageGeneration, cfg.ID, map[string]any{
					"model": "gpt-image-1", "prompt": "a cat", "generation_api": "images", "size": "1024x1024",
				})
			}},
		{name: "scheduled check", source: model.LogSourceScheduledCheck, model: "gpt-4o", reply: trafficOKReply,
			run: func(t *testing.T, srv *Server, cfg *model.Config) {
				keys, err := srv.store.GetAPIKeys(t.Context(), cfg.ID)
				if err != nil {
					t.Fatal(err)
				}
				srv.runScheduledChannelCheck(t.Context(), cfg, keys, "hello")
			}},
		{name: "scheduled check on declared protocol", source: model.LogSourceScheduledCheck, model: "claude-sonnet-4-5", protocol: "anthropic",
			reply: `{"id":"m1","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
			run: func(t *testing.T, srv *Server, cfg *model.Config) {
				keys, err := srv.store.GetAPIKeys(t.Context(), cfg.ID)
				if err != nil {
					t.Fatal(err)
				}
				srv.runScheduledChannelCheck(t.Context(), cfg, keys, "hello")
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			protocolName := cmp.Or(tc.protocol, "openai")
			var received atomic.Int64
			upstream := newCountingUpstream(t, http.StatusOK, tc.reply, &received)
			env := setupTrafficTestEnv(t, []testChannel{{name: "c", upstreamProtocol: protocolName, models: tc.model}}, map[int]string{0: upstream.URL})
			configs, err := env.store.ListConfigs(t.Context())
			if err != nil {
				t.Fatal(err)
			}

			tc.run(t, env.server, configs[0])
			shutdownForTraffic(t, env.server)

			if received.Load() == 0 {
				t.Fatal("upstream was not called")
			}
			logs, err := env.store.ListLogs(t.Context(), time.Now().Add(-time.Minute), 10, 0, &model.LogFilter{LogSource: tc.source})
			if err != nil || len(logs) != 1 {
				t.Fatalf("logs = %+v, error = %v, want 1", logs, err)
			}
			entry := logs[0]
			want := loggedTraffic{In: int64(len(tc.reply)), Out: received.Load()}
			if got := sumTraffic(entry); entry.Model != tc.model || got != want {
				t.Fatalf("log of %s = %+v, want %+v for %s", entry.Model, got, want, tc.model)
			}
		})
	}
}

/**
 * @brief 验证 AICode 独立出口只把推理与续写请求计入渠道，授权和目录请求不计。
 * @param t 测试上下文。
 */
func TestProxyTrafficAntigravityAICode(t *testing.T) {
	const modelID = "gemini-3-flash"
	replies := map[string]string{
		"/token":                      `{"access_token":"scoped","expires_in":3600,"scope":"` + antigravityauth.AICodeScope + `"}`,
		"/v1alpha:fetchLicenses":      `{"licenses":[{"userTier":"paid-tier"}]}`,
		"/v1alpha:fetchConfig":        `{"availableExperiences":[{"name":"exp","model":{"modelId":"` + modelID + `"},"surfaceConfig":{"clientModelEnumName":"MODEL_GOOGLE_GEMINI_2_5_PRO"}}],"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp"]}}}`,
		"/v1alpha:generateContent":    `{"candidates":[{"content":{"role":"model","parts":[{"text":"one"}]},"finish_reason":"CONTINUATION","continuation_token":"next"}]}`,
		"/v1internal:generateContent": `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"two"}]},"finishReason":"STOP"}]}}`,
	}
	env := setupProxyTestEnv(t, []testChannel{{name: "aicode", upstreamProtocol: "gemini", models: modelID,
		authType: model.AuthTypeAntigravityOAuth, oauthCredential: antigravityProxyTestCredential(t, "broad-grant")}},
		map[int]string{0: antigravityauth.AICodeAPIBaseURL})
	var sent, received int64
	env.server.antigravityClient = &http.Client{Transport: traffic.NewTransport(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		reply, ok := replies[req.URL.Path]
		if !ok {
			t.Errorf("unexpected provider request %s", req.URL.Path)
		}
		var body []byte
		if req.Body != nil {
			body, _ = io.ReadAll(req.Body)
		}
		if strings.HasSuffix(req.URL.Path, ":generateContent") {
			sent += int64(len(body))
			received += int64(len(reply))
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(reply)), Request: req}, nil
	}), false)}
	env.server.antigravityService = antigravityauth.NewService(env.server.antigravityClient)
	env.server.antigravityService.ClientID, env.server.antigravityService.ClientSecret = "authorized-client", "test-secret"

	response, client := doTrafficRequest(t, env, "/v1beta/models/"+modelID+":generateContent", map[string]any{
		"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "hello"}}}},
	})
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "two") {
		t.Fatalf("status=%d body=%s", response.Code, response.Body)
	}

	want := client.plus(loggedTraffic{In: received, Out: sent})
	if got := sumTraffic(waitForProxyLogs(t, env, 1)...); got != want {
		t.Fatalf("aicode traffic = %+v, want %+v", got, want)
	}
}

/**
 * @brief 验证 Accio、Qoder、CodeBuddy 的推理请求计入渠道，目录请求不计。
 * @param t 测试上下文。
 */
func TestProxyTrafficNativeProviders(t *testing.T) {
	codeBuddy, err := (&codebuddyauth.Credential{AccessToken: "access"}).JSON()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		channel testChannel ///< 经原生出口访问的渠道。
		url     string      ///< 渠道上游地址。
		catalog string      ///< 目录端点；空表示该出口不取目录。
		listing string      ///< 目录应答。
		reply   string      ///< 推理应答。
	}{
		{
			channel: testChannel{name: "accio", authType: model.AuthTypeAccioOAuth, oauthCredential: accioTestCredential(t, "global", "access"), models: "accio-test", upstreamProtocol: "openai"},
			url:     "https://phoenix-gw.alibaba.com/v1/chat/completions",
			catalog: "/api/llm/config", listing: accioTestCatalog, reply: accioTestCompletion,
		},
		{
			channel: testChannel{name: "qoder", authType: model.AuthTypeQoderOAuth, oauthCredential: qoderIntegrationJSON(t, qoderIntegrationCredential(t, "cn", "dt-access")), models: "QwenTest", upstreamProtocol: "openai"},
			url:     "https://gateway.qoder.com.cn/v1/chat/completions",
			catalog: "/algo/api/v2/model/list", listing: `{"chat":[{"key":"native-key","display_name":"Qwen Test","enable":true}]}`,
			reply: qoderIntegrationEvent(map[string]any{"id": "chat", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "hello"}, "finish_reason": "stop"}}}) +
				"data: {\"statusCodeValue\":200,\"body\":\"[DONE]\"}\n\n",
		},
		{
			channel: testChannel{name: "codebuddy", authType: model.AuthTypeCodeBuddyOAuth, oauthCredential: codeBuddy, models: "hy3", upstreamProtocol: "openai"},
			url:     "https://codebuddy.example.invalid/v2/chat/completions#",
			reply:   "data: {\"id\":\"chat\",\"model\":\"hy3\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
		},
	} {
		t.Run(tc.channel.name, func(t *testing.T) {
			env := setupProxyTestEnv(t, []testChannel{tc.channel}, map[int]string{0: tc.url})
			var sent, received int64
			var listed bool
			env.server.client = &http.Client{Transport: traffic.NewTransport(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				var body []byte
				if req.Body != nil {
					body, _ = io.ReadAll(req.Body)
				}
				reply, contentType := tc.listing, "application/json"
				if req.URL.Path == tc.catalog {
					listed = true
				} else {
					reply, contentType = tc.reply, "text/event-stream"
					sent += int64(len(body))
					received += int64(len(reply))
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}},
					Body: io.NopCloser(strings.NewReader(reply)), Request: req}, nil
			}), false)}
			env.server.accioService.Client = env.server.client
			env.server.qoderService.Client = env.server.client

			response, client := doTrafficRequest(t, env, "/v1/chat/completions", map[string]any{
				"model": tc.channel.models, "messages": []any{map[string]any{"role": "user", "content": "hi"}},
			})
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "hello") || sent == 0 {
				t.Fatalf("status=%d sent=%d body=%s", response.Code, sent, response.Body)
			}

			if listed != (tc.catalog != "") {
				t.Fatalf("catalog requested = %t", listed)
			}
			want := client.plus(loggedTraffic{In: received, Out: sent})
			if got := sumTraffic(waitForProxyLogs(t, env, 1)...); got != want {
				t.Fatalf("%s traffic = %+v, want %+v", tc.channel.name, got, want)
			}
		})
	}
}

/**
 * @brief 验证代理与手动测试都把当轮尝试交给 Cursor 执行器，Bridge 载荷计入当轮日志。
 * @param t 测试上下文。
 */
func TestProxyTrafficCursorBridge(t *testing.T) {
	env := setupTrafficTestEnv(t, []testChannel{{name: "cursor", upstreamProtocol: "openai", models: "grok-4.6",
		authType: model.AuthTypeCursorOAuth, oauthCredential: `{"access_token":"test-session","api_key":"cursor-key"}`}},
		map[int]string{0: "https://unused.invalid"})
	env.server.cursorRunner = cursorRunnerFunc(func(ctx context.Context, credential *cursorauth.Credential, request cursorauth.Request) (<-chan cursorauth.Event, error) {
		if attempt := cursorauth.TrafficAttemptFrom(ctx); attempt != nil {
			attempt.AddUpstreamOut(11)
			attempt.AddUpstreamIn(22)
		}
		return cursorUsageEventsRunner{{Done: true, Text: "ok"}}.Run(ctx, credential, request)
	})
	configs, err := env.store.ListConfigs(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	response, client := doTrafficRequest(t, env, "/v1/chat/completions", map[string]any{
		"model": "grok-4.6", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body)
	}
	c, _ := newTestContext(t, newJSONRequest(t, http.MethodPost, "/admin/channels/test", map[string]any{"model": "grok-4.6", "client_protocol": "openai"}))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(configs[0].ID, 10)}}
	env.server.HandleChannelTest(c)
	shutdownForTraffic(t, env.server)

	for _, source := range []string{model.LogSourceProxy, model.LogSourceManualTest} {
		logs, err := env.store.ListLogs(t.Context(), time.Now().Add(-time.Minute), 10, 0, &model.LogFilter{LogSource: source})
		if err != nil || len(logs) != 1 {
			t.Fatalf("%s logs = %+v, error = %v, want 1", source, logs, err)
		}
		want := loggedTraffic{In: 22, Out: 11}
		if source == model.LogSourceProxy {
			want = want.plus(client)
		}
		if got := sumTraffic(logs[0]); got != want {
			t.Fatalf("%s cursor log = %+v, want %+v", source, got, want)
		}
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
 * @return 网关本回合从客户端收到与发给客户端的字节数。
 */
func runTrafficWebsocketTurn(t *testing.T, conn *websocket.Conn, request string) loggedTraffic {
	t.Helper()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
		t.Fatalf("write turn: %v", err)
	}
	client := loggedTraffic{In: int64(len(request))}
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read turn: %v", err)
		}
		client.Out += int64(len(message))
		switch gjson.GetBytes(message, "type").String() {
		case "response.completed":
			return client
		case "error", "response.failed":
			t.Fatalf("turn failed: %s", message)
		}
	}
}

/**
 * @brief 验证复用的上游 WebSocket 按回合记入各自日志，接收按压缩后的线上载荷记账。
 * @param t 测试上下文。
 */
func TestProxyTrafficNativeWebsocketTurns(t *testing.T) {
	delta := []byte(`{"type":"response.output_text.delta","delta":"` + strings.Repeat("compress me ", 64<<10) + `"}`)
	turns := make(chan loggedTraffic, 2)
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
			got := loggedTraffic{Out: int64(len(message))}
			completed := fmt.Appendf(nil, `{"type":"response.completed","response":{"id":"resp-%d","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`, turn)
			for _, event := range [][]byte{delta, completed} {
				got.In += deflatedMessageSize(t, event)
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
	want := make(map[string]loggedTraffic)
	for _, name := range []string{"gpt-a", "gpt-b"} {
		client := runTrafficWebsocketTurn(t, conn,
			`{"type":"response.create","model":"`+name+`","input":[{"role":"user","content":"`+strings.Repeat(name, 20<<10)+`"}]}`)
		want[name] = client.plus(<-turns)
	}
	_ = conn.Close()
	shutdownForTraffic(t, env.server)

	if connections.Load() != 1 {
		t.Fatalf("upstream connections = %d, want one reused connection", connections.Load())
	}
	for _, entry := range waitForProxyLogs(t, env, 2) {
		if got := sumTraffic(entry); got != want[entry.Model] {
			t.Errorf("log of %s = %+v, want %+v", entry.Model, got, want[entry.Model])
		}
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
			client := runTrafficWebsocketTurn(t, conn, `{"type":"response.create","model":"gpt-test","input":[{"role":"user","content":"hello"}]}`)
			_ = conn.Close()
			shutdownForTraffic(t, env.server)

			if sends.Load() != 2 || handshakes.Load() != 2 {
				t.Fatalf("upstream saw %d sends and %d handshakes, want 2 of each", sends.Load(), handshakes.Load())
			}
			want := client.plus(loggedTraffic{In: replied.Load(), Out: received.Load()})
			if got := sumTraffic(waitForProxyLogs(t, env, 1)...); got != want {
				t.Fatalf("totals = %+v, want %+v", got, want)
			}
		})
	}
}

/**
 * @brief 验证被中断回合的日志计入中断消息与已发给客户端的部分，不含此前的本地预热与回合外消息。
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
	var client loggedTraffic // 只累计当前回合
	send := func(message string) {
		t.Helper()
		if err := conn.WriteMessage(websocket.TextMessage, []byte(message)); err != nil {
			t.Fatalf("write %s: %v", message, err)
		}
		client.In += int64(len(message))
	}
	readUntil := func(eventType string) {
		t.Helper()
		for {
			_, message, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("read until %s: %v", eventType, err)
			}
			client.Out += int64(len(message))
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
	client = loggedTraffic{}
	send(`{"type":"response.create","model":"gpt-test","input":[{"role":"user","content":"long task"}]}`)
	readUntil("response.output_text.delta")
	send(`{"type":"response.interrupt","response_id":"resp-1"}`)
	readUntil("response.incomplete")
	_ = conn.Close()
	shutdownForTraffic(t, env.server)

	want := client.plus(loggedTraffic{In: int64(len(partial)), Out: received.Load()})
	if got := sumTraffic(waitForProxyLogs(t, env, 1)...); got != want {
		t.Fatalf("interrupted turn log = %+v, want %+v", got, want)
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
			client := runTrafficWebsocketTurn(t, conn, `{"type":"response.create","model":"gpt-test","input":[{"role":"user","content":"hello"}]}`)
			_ = conn.Close()
			shutdownForTraffic(t, env.server)

			if proxied := tunnels.Load() == 1; proxied != (tc.proxyURL != "") {
				t.Fatalf("tunnels = %d with proxy %q", tunnels.Load(), tc.proxyURL)
			}
			want := client.plus(loggedTraffic{In: deflatedMessageSize(t, completed), Out: received.Load()})
			if got := sumTraffic(waitForProxyLogs(t, env, 1)...); got != want {
				t.Fatalf("totals = %+v, want %+v", got, want)
			}
		})
	}
}
