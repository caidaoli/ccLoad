package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ccLoad/internal/accioauth"
	"ccLoad/internal/anthropicauth"
	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/codebuddyauth"
	"ccLoad/internal/codexauth"
	"ccLoad/internal/cooldown"
	"ccLoad/internal/cursorauth"
	"ccLoad/internal/loomyauth"
	"ccLoad/internal/model"
	"ccLoad/internal/privacy"
	"ccLoad/internal/qoderauth"
	"ccLoad/internal/storage"
	"ccLoad/internal/testutil"
	"ccLoad/internal/traffic"
	"ccLoad/internal/util"
	"ccLoad/internal/xaiauth"
	"ccLoad/internal/zaiauth"

	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
)

// 固定第一方与第三方 target，覆盖 API Key 认证边界和 Haiku helper 的窄 CCH 策略。
var (
	anthropicOfficialTestURL   = mustParseTestURL("https://api.anthropic.com/v1/messages")
	anthropicThirdPartyTestURL = mustParseTestURL("https://gateway.example.com/v1/messages")
)

func mustParseTestURL(raw string) *url.URL {
	parsed, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return parsed
}

func channelURLsForTest(rawValues ...string) model.ChannelURLs {
	urls := make(model.ChannelURLs, 0, len(rawValues))
	for _, raw := range rawValues {
		for line := range strings.SplitSeq(raw, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			urls = append(urls, model.ChannelURL{
				URL:   model.StripExactUpstreamURLMarker(line),
				Exact: model.HasExactUpstreamURLMarker(line),
			})
		}
	}
	return urls
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func automaticFallbackToPath(wantPath string, next http.RoundTripper) http.RoundTripper {
	return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == wantPath {
			return next.RoundTrip(req)
		}
		body := fmt.Sprintf(`{"error":{"message":"Invalid URL (%s %s)"}}`, req.Method, req.URL.Path)
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
}

type testHTTPServer struct {
	URL    string
	host   string
	closed atomic.Bool
}

type testHTTPResponseWriter struct {
	header         http.Header
	headerSnapshot http.Header
	statusCode     int
	body           *io.PipeWriter
	pending        bytes.Buffer
	closedErr      error
	bodyClosed     bool
	ready          chan struct{}
	readyOnce      sync.Once
	mu             sync.Mutex
}

type dataThenBlockReadCloser struct {
	closeOnce sync.Once
	data      []byte
	offset    int
	maxChunk  int
	closed    chan struct{}
}

func newDataThenBlockReadCloser(data []byte, maxChunk int) *dataThenBlockReadCloser {
	return &dataThenBlockReadCloser{
		data:     data,
		maxChunk: maxChunk,
		closed:   make(chan struct{}),
	}
}

func (r *dataThenBlockReadCloser) Read(p []byte) (int, error) {
	if r.offset < len(r.data) {
		n := len(r.data) - r.offset
		if r.maxChunk > 0 && n > r.maxChunk {
			n = r.maxChunk
		}
		if n > len(p) {
			n = len(p)
		}
		copy(p, r.data[r.offset:r.offset+n])
		r.offset += n
		return n, nil
	}
	<-r.closed
	return 0, errors.New("read closed")
}

func (r *dataThenBlockReadCloser) Close() error {
	r.closeOnce.Do(func() {
		close(r.closed)
	})
	return nil
}

var (
	testHTTPServerSeq      atomic.Uint64
	testHTTPServerRegistry sync.Map // host -> http.Handler
	sharedTestHTTPClient   = &http.Client{
		Transport: roundTripperFunc(dispatchTestHTTPRequest),
		Timeout:   0,
	}
)

func init() {
	util.SetModelsFetcherHTTPClientForTesting(sharedTestHTTPClient)
}

func newTestHTTPClient() *http.Client {
	return sharedTestHTTPClient
}

func newTestHTTPServer(t testing.TB, handler http.Handler) *testHTTPServer {
	t.Helper()

	host := fmt.Sprintf("test-upstream-%d.invalid", testHTTPServerSeq.Add(1))
	testHTTPServerRegistry.Store(host, handler)

	srv := &testHTTPServer{
		URL:  "http://" + host,
		host: host,
	}
	t.Cleanup(srv.Close)
	return srv
}

func (s *testHTTPServer) Client() *http.Client {
	return sharedTestHTTPClient
}

func (s *testHTTPServer) Close() {
	if s == nil {
		return
	}
	if s.closed.CompareAndSwap(false, true) {
		testHTTPServerRegistry.Delete(s.host)
	}
}

func dispatchTestHTTPRequest(req *http.Request) (*http.Response, error) {
	handlerValue, ok := testHTTPServerRegistry.Load(req.URL.Host)
	if !ok {
		return nil, fmt.Errorf("no test upstream registered for host %q", req.URL.Host)
	}

	pr, pw := io.Pipe()
	rw := &testHTTPResponseWriter{
		header: make(http.Header),
		body:   pw,
		ready:  make(chan struct{}),
	}

	// 与真实 net/http 一致：请求 context 被 WithCancelCause 取消时，传输层向调用方
	// 暴露的是 cause 本身而不是 context.Canceled。管理端手动中断依赖这条语义走网络故障
	// 分类，harness 若在这里退化成 ctx.Err() 就会把中断测成客户端取消。
	stopAbort := context.AfterFunc(req.Context(), func() {
		rw.abort(context.Cause(req.Context()))
	})

	go func() {
		defer stopAbort()
		defer func() {
			if recovered := recover(); recovered != nil {
				rw.finish(fmt.Errorf("test upstream panic: %v", recovered))
				return
			}
			rw.finish(nil)
		}()

		clone := req.Clone(req.Context())
		if clone.Body == nil {
			clone.Body = http.NoBody
		}
		// 模拟 Codex 和 CodeBuddy 上游解码。其他 gzip 请求由相应测试处理。
		encoding := strings.ToLower(clone.Header.Get("Content-Encoding"))
		if encoding == "zstd" || (encoding == "gzip" && clone.Header.Get("X-CodeBuddy-Request") == "1") {
			body, err := readTestUpstreamRequestBody(clone)
			if err != nil {
				panic(err)
			}
			clone.Body = io.NopCloser(bytes.NewReader(body))
			clone.ContentLength = int64(len(body))
		}
		clone.RequestURI = clone.URL.RequestURI()
		if clone.Host == "" {
			clone.Host = clone.URL.Host
		}

		handlerValue.(http.Handler).ServeHTTP(rw, clone)
	}()

	select {
	case <-rw.ready:
		return rw.response(req, pr), nil
	case <-req.Context().Done():
		cause := context.Cause(req.Context())
		_ = pw.CloseWithError(cause)
		return nil, cause
	}
}

/**
 * @brief 读取模拟上游收到的正文并按请求头解码。
 * @param r 模拟传输边界收到的请求。
 * @return 解码后的正文，未压缩时返回原文。
 * @return 读取或解码失败时的错误。
 */
func readTestUpstreamRequestBody(r *http.Request) ([]byte, error) {
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		decoder, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, err
		}
		defer func() { _ = decoder.Close() }()
		return io.ReadAll(decoder)
	}
	body, err := io.ReadAll(r.Body)
	if err != nil || !strings.EqualFold(r.Header.Get("Content-Encoding"), "zstd") {
		return body, err
	}
	decoder, err := zstd.NewReader(nil)
	if err != nil {
		return nil, err
	}
	defer decoder.Close()
	return decoder.DecodeAll(body, nil)
}

func (w *testHTTPResponseWriter) Header() http.Header {
	return w.header
}

func (w *testHTTPResponseWriter) WriteHeader(statusCode int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.headerSnapshot != nil {
		return
	}
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	w.statusCode = statusCode
	w.headerSnapshot = w.header.Clone()
	w.readyOnce.Do(func() { close(w.ready) })
}

func (w *testHTTPResponseWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closedErr != nil {
		return 0, w.closedErr
	}
	return w.pending.Write(p)
}

func (w *testHTTPResponseWriter) Flush() {
	w.WriteHeader(http.StatusOK)
	w.mu.Lock()
	if w.closedErr != nil {
		w.mu.Unlock()
		return
	}
	if w.pending.Len() == 0 {
		w.mu.Unlock()
		return
	}
	data := append([]byte(nil), w.pending.Bytes()...)
	w.pending.Reset()
	w.mu.Unlock()
	if _, err := w.body.Write(data); err != nil {
		w.mu.Lock()
		if w.closedErr == nil {
			w.closedErr = err
		}
		w.mu.Unlock()
	}
}

func (w *testHTTPResponseWriter) response(req *http.Request, body *io.PipeReader) *http.Response {
	w.mu.Lock()
	defer w.mu.Unlock()

	statusCode := w.statusCode
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	header := w.headerSnapshot
	if header == nil {
		header = w.header.Clone()
	}

	return &http.Response{
		StatusCode:    statusCode,
		Status:        fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
		Header:        header,
		Body:          body,
		ContentLength: -1,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Request:       req,
	}
}

func (w *testHTTPResponseWriter) finish(err error) {
	w.WriteHeader(http.StatusOK)
	w.Flush()
	w.mu.Lock()
	if w.bodyClosed {
		w.mu.Unlock()
		return
	}
	w.bodyClosed = true
	if err != nil && w.closedErr == nil {
		w.closedErr = err
	}
	w.mu.Unlock()
	if err != nil {
		_ = w.body.CloseWithError(err)
		return
	}
	_ = w.body.Close()
}

func (w *testHTTPResponseWriter) abort(err error) {
	if err == nil {
		err = context.Canceled
	}
	w.mu.Lock()
	if w.bodyClosed {
		w.mu.Unlock()
		return
	}
	w.bodyClosed = true
	w.closedErr = err
	w.pending.Reset()
	w.mu.Unlock()
	_ = w.body.CloseWithError(err)
}

func newTestContext(t testing.TB, req *http.Request) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	return testutil.NewTestContext(t, req)
}

// setMaxBodyBytesForTest 收紧单个 Server 及其尚未创建的 Responses 会话上限。
func setMaxBodyBytesForTest(t testing.TB, srv *Server, limit int) {
	t.Helper()
	srv.bodyLimits = newRequestBodyLimits(limit, limit)
	if srv.responsesExecutionSessions != nil {
		srv.responsesExecutionSessions.maxBodyBytes = int64(limit)
	}
}

func newRecorder() *httptest.ResponseRecorder {
	return testutil.NewRecorder()
}

func waitForGoroutineDeltaLE(t testing.TB, baseline int, maxDelta int, timeout time.Duration) int {
	t.Helper()
	return testutil.WaitForGoroutineDeltaLE(t, baseline, maxDelta, timeout)
}

// waitForGoroutineBaselineStable 等待 goroutine 数量“启动完成并稳定”后再取基线。
//
// 逻辑：持续 GC + 采样 goroutine 数量，只要在 stableFor 时间内没有出现“新峰值”，就认为后台 goroutine 已经起齐。
// 返回观测到的最大值（保守基线，避免把惰性启动/调度噪音误判成泄漏）。
func waitForGoroutineBaselineStable(t testing.TB, stableFor, timeout time.Duration) int {
	t.Helper()

	if stableFor <= 0 {
		runtime.GC()
		return runtime.NumGoroutine()
	}

	if timeout <= 0 {
		timeout = stableFor
	}

	deadline := time.Now().Add(timeout)

	runtime.GC()
	maxSeen := runtime.NumGoroutine()
	lastMaxAt := time.Now()

	for {
		cur := runtime.NumGoroutine()
		if cur > maxSeen {
			maxSeen = cur
			lastMaxAt = time.Now()
		}
		if time.Since(lastMaxAt) >= stableFor {
			return maxSeen
		}
		if time.Now().After(deadline) {
			return maxSeen
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func serveHTTP(t testing.TB, h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	return testutil.ServeHTTP(t, h, req)
}

func newInMemoryServer(t testing.TB) *Server {
	return newInMemoryServerWithSettings(t, nil)
}

// newInMemoryServerWithCustomStore 创建内存服务器，并在 NewServer 之前用 wrapper
// 替换 store，避免后台 goroutine 启动后直接写 server.store 导致的 data race。
func newInMemoryServerWithCustomStore(t testing.TB, wrap func(storage.Store) storage.Store) *Server {
	return newInMemoryServerCore(t, nil, wrap)
}

/**
 * @brief 建服务前写入数据库的调试日志开关
 * @details 启动时的调试日志清理按数据库开关异步清空 debug_logs；只改内存缓存时，
 * 高负载下清理可能晚于测试写入而删掉调试日志，读取落库调试日志的测试须用此设置建服务。
 */
var debugLogEnabledSettings = map[string]string{"debug_log_enabled": "true"}

func newInMemoryServerWithSettings(t testing.TB, settings map[string]string) *Server {
	return newInMemoryServerCore(t, settings, nil)
}

/**
 * @brief 缓存进程内 SQLite 空库快照的默认设置，供各服务复制。
 */
var initialTestSettings = sync.OnceValues(func() ([]*model.SystemSetting, error) {
	store, err := storage.CreateSQLiteStore(":memory:")
	if err != nil {
		return nil, err
	}
	defer func() { _ = store.Close() }()
	return store.ListAllSettings(context.Background())
})

/**
 * @brief 各测试只读共享内置协议转换器，覆盖转换器的测试单独建立注册表。
 */
var testProtocolRegistry = newProtocolRegistry()

/**
 * @brief 创建独立测试服务，配置覆写和自定义存储仍走完整启动查询。
 * @param t 测试上下文。
 * @param settings 启动前写入的配置。
 * @param wrapStore 启动前安装的存储包装。
 * @return 由测试清理函数关闭的服务。
 */
func newInMemoryServerCore(t testing.TB, settings map[string]string, wrapStore func(storage.Store) storage.Store) *Server {
	t.Helper()
	cs := newInMemoryTestConfig(t, settings, wrapStore)
	srv := newServer(cs, testLogBatchTimeout)
	closeUpstreamHTTPClient(srv.client)
	closeUpstreamHTTPClient(srv.antigravityClient)
	srv.client = newTestHTTPClient()
	srv.antigravityClient = newTestHTTPClient()
	cleanupTestServer(t, srv)
	return srv
}

/**
 * @brief 测试保留异步日志落库，缩短批量写入的等待时间。
 */
const testLogBatchTimeout = 20 * time.Millisecond

/**
 * @brief 在独立空库上运行代理请求，省去管理端登录、历史恢复与定时维护。
 * @param t 负责服务清理的测试。
 * @param settings 构造代理前写入的配置。
 * @return 启用真实认证、日志、计费及额度更新的代理实例。
 */
func newProxyTestServer(t testing.TB, settings map[string]string) *Server {
	t.Helper()
	cs := newInMemoryTestConfig(t, settings, nil)
	loadStartupSettings(cs)
	client := newTestHTTPClient()
	srv := newProxyServer(cs, loadServerRuntimeConfig(cs), client, client, testLogBatchTimeout)
	srv.protocolRegistry = testProtocolRegistry
	srv.authService = NewAuthService(os.Getenv("CCLOAD_PASS"), nil, cs.store, cs)
	srv.startProxyWorkers()
	cleanupTestServer(t, srv)
	return srv
}

/**
 * @brief 创建独立测试库并按启动条件准备设置。
 * @param t 测试上下文。
 * @param settings 建服务之前持久化的配置。
 * @param wrapStore 可选的存储包装器，先于所有后台任务安装。
 * @return 绑定内存库的配置服务，存储随服务关闭。
 */
func newInMemoryTestConfig(t testing.TB, settings map[string]string, wrapStore func(storage.Store) storage.Store) *ConfigService {
	t.Helper()
	store, err := storage.CreateSQLiteStore(":memory:")
	if err != nil {
		t.Fatalf("CreateSQLiteStore failed: %v", err)
	}
	if len(settings) > 0 {
		if err = store.BatchUpdateSettings(context.Background(), settings); err != nil {
			_ = store.Close()
			t.Fatalf("BatchUpdateSettings failed: %v", err)
		}
	}

	if wrapStore != nil {
		store = wrapStore(store)
	}
	cs := NewConfigService(store)
	if len(settings) == 0 && wrapStore == nil {
		defaults, err := initialTestSettings()
		if err != nil {
			_ = store.Close()
			t.Fatal(err)
		}
		for _, setting := range defaults {
			value := *setting
			cs.cache[setting.Key] = &value
		}
		cs.loaded = true
	}
	return cs
}

/**
 * @brief 注册服务关闭流程，等待异步写入完成后关闭测试库。
 * @param t 拥有服务的测试。
 * @param srv 由测试独占的服务。
 */
func cleanupTestServer(t testing.TB, srv *Server) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Errorf("Server.Shutdown failed: %v", err)
		}
	})
}

func newRequest(method, target string, body io.Reader) *http.Request {
	return testutil.NewRequestReader(method, target, body)
}

func newJSONRequest(t testing.TB, method, target string, v any) *http.Request {
	t.Helper()
	return testutil.MustNewJSONRequest(t, method, target, v)
}

func newJSONRequestBytes(method, target string, b []byte) *http.Request {
	return testutil.NewJSONRequestBytes(method, target, b)
}

func mustUnmarshalJSON(t testing.TB, b []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("unmarshal json failed: %v", err)
	}
}

func mustParseAPIResponse[T any](t testing.TB, body []byte) APIResponse[T] {
	t.Helper()

	var resp APIResponse[T]
	mustUnmarshalJSON(t, body, &resp)
	return resp
}

func mustUnmarshalAPIResponseData(t testing.TB, body []byte, out any) {
	t.Helper()

	wrapper := mustParseAPIResponse[json.RawMessage](t, body)
	if len(wrapper.Data) == 0 {
		t.Fatalf("api response missing data field")
	}
	if err := json.Unmarshal(wrapper.Data, out); err != nil {
		t.Fatalf("unmarshal api response data failed: %v", err)
	}
}

/**
 * @brief 创建测试用 AuthService，令牌由测试直接注入内存
 * @param t 测试句柄，用于注册 store 与服务的清理
 * @return 带内存 SQLite store 的 AuthService；不启动 worker，令牌视为刚加载，不会自动 reload
 */
func newTestAuthService(t testing.TB) *AuthService {
	t.Helper()
	store, cleanup := testutil.SetupTestStore(t)
	t.Cleanup(cleanup)
	s := &AuthService{
		store:               store,
		authTokens:          make(map[string]int64),
		authTokenIDs:        make(map[string]int64),
		authTokenModels:     make(map[string]model.ModelRestriction),
		authTokenChannels:   make(map[string]model.ChannelRestriction),
		authTokenCostLimits: make(map[string]tokenCostLimit),
		authTokenMaxConns:   make(map[string]int),
		authTokenActiveReqs: make(map[string]int),
		authTokenHashes:     make(map[int64]string),
		validTokens:         make(map[string]model.WebSession),
		lastUsedCh:          make(chan string, 256),
		done:                make(chan struct{}),
	}
	s.authTokensReloadAt.Store(time.Now().UnixMilli())
	t.Cleanup(s.Close) // 幂等关闭（closeOnce 保护）
	return s
}

func mustChannelRestriction(t testing.TB, mode string, channelIDs ...int64) model.ChannelRestriction {
	t.Helper()
	restriction, err := model.NewChannelRestriction(mode, channelIDs)
	if err != nil {
		t.Fatalf("NewChannelRestriction failed: %v", err)
	}
	return restriction
}

/**
 * @brief 为测试构建令牌的模型访问策略。
 * @param t 测试上下文，策略无效时终止用例。
 * @param mode 白名单或黑名单模式。
 * @param names 列表中的公开模型名。
 * @return 校验后的策略。
 */
func mustModelRestriction(t testing.TB, mode string, names ...string) model.ModelRestriction {
	t.Helper()
	restriction, err := model.NewModelRestriction(mode, names)
	if err != nil {
		t.Fatalf("NewModelRestriction failed: %v", err)
	}
	return restriction
}

// injectAPIToken 注入测试 API token 到 AuthService 的内存映射
func injectAPIToken(svc *AuthService, token string, expiresAt int64, tokenID int64) {
	tokenHash := model.HashToken(token)
	svc.authTokensMux.Lock()
	svc.authTokens[tokenHash] = expiresAt
	svc.authTokenIDs[tokenHash] = tokenID
	svc.authTokenHashes[tokenID] = tokenHash
	svc.authTokensMux.Unlock()
}

// injectAdminToken 注入测试管理 token 到 AuthService 的内存映射
func injectAdminToken(svc *AuthService, token string, expiry time.Time) {
	tokenHash := model.HashToken(token)
	svc.tokensMux.Lock()
	svc.validTokens[tokenHash] = model.WebSession{TokenHash: tokenHash, Role: model.WebRoleAdmin, ExpiresAt: expiry}
	svc.tokensMux.Unlock()
}

// runMiddleware 在 gin 路由中运行中间件并返回响应
func runMiddleware(t testing.TB, middleware gin.HandlerFunc, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)

	w := httptest.NewRecorder()
	_, engine := gin.CreateTestContext(w)

	// 注册路由：先经过中间件，再到达 handler
	engine.Any("/test", middleware, func(c *gin.Context) {
		data := gin.H{"passed": true}
		if v, ok := c.Get("token_hash"); ok {
			data["token_hash"] = v
		}
		if v, ok := c.Get("token_id"); ok {
			data["token_id"] = v
		}
		c.JSON(http.StatusOK, data)
	})

	engine.ServeHTTP(w, req)
	return w
}

/**
 * @brief 为测试手写的 Server 补齐 NewServer 无条件创建的运行时依赖
 * @param s 测试显式设置了部分字段的 Server；已设置的字段保持不变
 * @return 同一个 s，便于直接包裹字面量
 * @note 修改入参；健康度排序默认关闭且不启动后台协程，ConfigService 使用 s.store 且未加载默认值
 */
func newTestServer(s *Server) *Server {
	if s.baseCtx == nil {
		s.baseCtx = context.Background()
	}
	if s.configService == nil {
		s.configService = NewConfigService(s.store)
	}
	if s.credentialTransports == nil {
		s.credentialTransports = newCredentialHTTPClientCache(credentialHTTPClientCacheCapacity)
	}
	if s.keySelector == nil {
		s.keySelector = NewKeySelector()
	}
	if s.traffic == nil {
		s.traffic = traffic.NewRecorder(time.Now)
	}
	if s.urlSelector == nil {
		s.urlSelector = NewURLSelector()
	}
	if s.healthCache == nil {
		s.healthCache = NewHealthCache(s.store, model.HealthScoreConfig{}, s.shutdownCh, &s.isShuttingDown, &s.wg)
	}
	if s.costCache == nil {
		s.costCache = NewCostCache()
	}
	if s.channelRPMLimiter == nil {
		s.channelRPMLimiter = newRPMLimiter(time.Now)
	}
	if s.privacyEngine == nil {
		s.privacyEngine = privacy.NewEngine()
	}
	if s.privacyPolicy.Load() == nil {
		policy, err := parsePrivacyPolicy("{}")
		if err != nil {
			panic(err)
		}
		s.privacyPolicy.Store(policy)
	}
	if s.protocolRegistry == nil {
		s.protocolRegistry = testProtocolRegistry
	}
	if s.sessionAffinity == nil {
		s.sessionAffinity = newSessionAffinityStore()
	}
	if s.channelConcurrencyLimiter == nil {
		s.channelConcurrencyLimiter = newChannelConcurrencyLimiter()
	}
	if s.oauthCredentialRefreshes == nil {
		s.oauthCredentialRefreshes = newOAuthCredentialRefreshTracker()
	}
	if s.channelManagement == nil {
		s.channelManagement = newChannelManagementService(s.store, s.getClientForChannel)
	}
	if s.cooldownManager == nil {
		s.cooldownManager = cooldown.NewManager(s.store)
	}
	if s.authService == nil {
		s.authService = &AuthService{store: s.store}
	}
	invalidateChannelList := func(int64) { s.InvalidateChannelListCache() }
	if s.codexService == nil {
		s.codexService = codexauth.NewService(s.client)
	}
	if s.codexCredentials == nil {
		s.codexCredentials = newCodexCredentialManager(s.codexService, s.store, s.getClientForChannel, invalidateChannelList)
	}
	if s.antigravityService == nil {
		s.antigravityService = antigravityauth.NewService(s.antigravityClient)
	}
	if s.antigravityCredentials == nil {
		s.antigravityCredentials = newAntigravityCredentialManager(s.antigravityService, s.store, s.getClientForChannel, invalidateChannelList)
	}
	if s.xaiService == nil {
		s.xaiService = xaiauth.NewService(s.client)
	}
	if s.xaiCredentials == nil {
		s.xaiCredentials = newXAICredentialManager(s.store, s.getClientForChannel, invalidateChannelList)
	}
	if s.anthropicService == nil {
		s.anthropicService = anthropicauth.NewService(s.client)
	}
	if s.anthropicCredentials == nil {
		s.anthropicCredentials = newAnthropicCredentialManager(s.anthropicService, s.store, s.getClientForChannel, invalidateChannelList)
		s.anthropicCredentials.disableAccountOnHold = s.disableTerminalOAuthCredential
	}
	if s.zaiService == nil {
		s.zaiService = zaiauth.NewService(s.client)
	}
	if s.zaiCredentials == nil {
		s.zaiCredentials = newZAICredentialManager(s.store, s.getClientForChannel, invalidateChannelList)
	}
	if s.cursorService == nil {
		s.cursorService = cursorauth.NewService(s.client)
	}
	if s.cursorCredentials == nil {
		s.cursorCredentials = newCursorCredentialManager(s.store, s.getClientForChannel, invalidateChannelList)
	}
	if s.vertexCredentials == nil {
		s.vertexCredentials = newVertexCredentialManager(s.getClientForChannel)
	}
	if s.loomyService == nil {
		s.loomyService = loomyauth.NewService(s.client)
	}
	if s.codeBuddyService == nil {
		s.codeBuddyService = codebuddyauth.NewService(s.client)
	}
	if s.codeBuddyCredentials == nil {
		s.codeBuddyCredentials = &codeBuddyCredentialManager{server: s}
	}
	if s.accioService == nil {
		s.accioService = accioauth.NewService(s.client)
	}
	if s.accioCredentials == nil {
		s.accioCredentials = &accioCredentialManager{server: s}
	}
	if s.qoderService == nil {
		s.qoderService = qoderauth.NewService(s.client)
	}
	if s.qoderCredentials == nil {
		s.qoderCredentials = &qoderCredentialManager{server: s}
	}
	return s
}
