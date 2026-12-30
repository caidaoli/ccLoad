package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/config"
	"ccLoad/internal/model"
	"ccLoad/internal/storage"
	"ccLoad/internal/traffic"
	"ccLoad/internal/util"
)

type closeIdleTrackingRoundTripper struct {
	mu     sync.Mutex
	closes int
}

/**
 * @brief 检查渠道代理日志与配置错误不含凭据，实际 HTTP 请求仍能通过代理验证。
 * @param t 测试上下文。
 */
func TestChannelProxyDiagnosticsRedactCredentials(t *testing.T) {
	const username = "proxy-fixture-user"
	const password = "proxy-fixture-pass@word"
	const pathSecret = "proxy-fixture-path"
	const querySecret = "proxy-fixture-query"
	const fragmentSecret = "proxy-fixture-fragment"
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != wantAuth || r.URL.Host != "upstream.example" {
			http.Error(w, "expected proxy authentication", http.StatusProxyAuthRequired)
			return
		}
		_, _ = io.WriteString(w, "proxied")
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL.User = url.UserPassword(username, password)
	proxyURL.Path = "/" + pathSecret
	proxyURL.RawQuery = "token=" + querySecret
	proxyURL.Fragment = fragmentSecret
	malformed := "socks5h://" + username + ":proxy-fixture-pass%ZZ@proxy.example:1080"

	server := newTestServer(&Server{
		client: newUpstreamHTTPClient(buildHTTPTransport(false, 1), 0),
	})
	t.Cleanup(func() {
		closeUpstreamHTTPClient(server.client)
		server.credentialTransports.closeAll()
	})
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })

	normalized, err := normalizeChannelProxyURL(proxyURL.String())
	if err != nil || normalized != proxyURL.String() {
		t.Fatal("valid proxy config or its credentials were modified")
	}
	client := server.getClientForChannel(&model.Config{ID: 11, ProxyURL: normalized})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://upstream.example", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxy response status = %d", resp.StatusCode)
	}

	server.getClientForChannel(&model.Config{ID: 12, ProxyURL: malformed})
	server.getClientForChannel(&model.Config{
		ID: 13, ProxyURL: malformed, AuthType: model.AuthTypeCodexOAuth,
		OAuthCredential: `{"type":"codex","account_id":"test-account","access_token":"test-token"}`,
	})
	server.codexWebsocketDialer(&model.Config{ID: 14, ProxyURL: malformed})
	log.SetOutput(previous)

	for _, expected := range []string{
		"使用独立代理: " + proxy.URL,
		"渠道 12 代理", "渠道 13 代理", "渠道 14 WebSocket 代理", "invalid proxy_url",
	} {
		if !strings.Contains(logs.String(), expected) {
			t.Errorf("expected diagnostic %q, logs: %s", expected, logs.String())
		}
	}
	diagnostics := logs.String()
	for _, secret := range []string{username, "proxy-fixture-pass", pathSecret, querySecret, fragmentSecret, wantAuth} {
		if strings.Contains(diagnostics, secret) {
			t.Errorf("proxy diagnostic exposed %q: %s", secret, diagnostics)
		}
	}
}

/**
 * @brief 验证 Antigravity 订阅元数据超时会回收卡住的 SOCKS5 握手。
 * @param t 测试上下文。
 */
func TestAntigravityMetadataTimeoutClosesSOCKS5Handshake(t *testing.T) {
	t.Parallel()
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Close() }()
	if err := proxy.(*net.TCPListener).SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	store := newCodexAuthTestStore(t)
	ctx := t.Context()
	const upstream = "http://antigravity.test"
	credential := &antigravityauth.Credential{
		Type: antigravityauth.ChannelType, AccessToken: "fixture-at", RefreshToken: "fixture-rt",
		Expired: time.Now().Add(time.Hour).Format(time.RFC3339), ProjectID: "fixture-project",
	}
	raw, err := credential.JSON()
	if err != nil {
		t.Fatal(err)
	}
	cfg := newAntigravityOAuthChannel("SOCKS5 metadata", raw, antigravityCatalogModels())
	cfg.ProxyURL = "socks5://" + proxy.Addr().String()
	cfg, err = store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(store)
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})
	server.antigravityService.DailyAPIBaseURL = upstream
	// 用虚拟时钟验证订阅本身的超时预算，真实 TCP 握手只需验证任务到期后的连接隔离。
	synctest.Test(t, func(t *testing.T) {
		client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})}
		manager := newAntigravityCredentialManager(antigravityauth.NewService(client), store, nil, nil)
		start := time.Now()
		_, err := manager.credentialWithMetadata(t.Context(), cfg)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 5*time.Second {
			t.Fatalf("subscription timeout after %v: %v", time.Since(start), err)
		}
	})
	taskCtx, cancelTask := context.WithTimeout(ctx, time.Second)
	defer cancelTask()
	manager := newAntigravityCredentialManager(server.antigravityService, store, server.getClientForChannel, nil)
	manager.refreshTracker = &oauthCredentialRefreshTracker{ctx: taskCtx, cancel: cancelTask}
	waiterCtx, cancelWaiter := context.WithCancel(ctx)
	defer cancelWaiter()
	waiterDone := make(chan error, 1)
	go func() {
		_, err := manager.credentialWithMetadata(waiterCtx, cfg)
		waiterDone <- err
	}()
	taskConn, err := proxy.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taskConn.Close() }()
	if err := taskConn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var greeting [3]byte
	if _, err := io.ReadFull(taskConn, greeting[:]); err != nil || greeting != [3]byte{5, 1, 0} {
		t.Fatalf("SOCKS5 greeting = %x, err=%v", greeting, err)
	}

	taskDone := make(chan error, 1)
	go func() {
		_, err := manager.credentialWithMetadata(ctx, cfg)
		taskDone <- err
	}()
	cancelWaiter()
	select {
	case err := <-waiterDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter err=%v, want context canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled waiter did not return")
	}
	if err := taskConn.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := taskConn.Read(greeting[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("connection closed while metadata task was still active: %v", err)
	}

	// Start a second request through the same client while both dials are active.
	otherService := *server.antigravityService
	otherService.Client = server.getClientForChannel(cfg)
	otherDone := make(chan error, 1)
	otherCtx, cancelOther := context.WithTimeout(ctx, 10*time.Second)
	defer cancelOther()
	go func() {
		models, err := otherService.FetchAvailableModels(otherCtx, upstream, credential)
		if err == nil && !slices.Equal(models, []string{"fixture-model"}) {
			err = fmt.Errorf("models=%v", models)
		}
		otherDone <- err
	}()
	otherConn, err := proxy.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = otherConn.Close() }()
	if err := otherConn.SetDeadline(time.Now().Add(8 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(otherConn, greeting[:]); err != nil || greeting != [3]byte{5, 1, 0} {
		t.Fatalf("second SOCKS5 greeting = %x, err=%v", greeting, err)
	}

	select {
	case err := <-taskDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("metadata err=%v, want context deadline", err)
		}
	case <-time.After(7 * time.Second):
		t.Fatal("metadata task did not finish")
	}
	if err := taskConn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := taskConn.Read(greeting[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("SOCKS5 connection remained open after metadata deadline: %v", err)
	}

	if _, err := otherConn.Write([]byte{5, 0}); err != nil {
		t.Fatal(err)
	}
	connect := make([]byte, 5+len("antigravity.test")+2)
	if _, err := io.ReadFull(otherConn, connect); err != nil {
		t.Fatalf("second SOCKS5 handshake did not survive metadata cancellation: %v", err)
	}
	if _, err := otherConn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	req, err := http.ReadRequest(bufio.NewReader(otherConn))
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(io.Discard, req.Body)
	_ = req.Body.Close()
	if err != nil || req.URL.Path != "/v1internal:fetchAvailableModels" {
		t.Fatalf("second request path=%q body read err=%v", req.URL.Path, err)
	}
	body := `{"models":{"fixture-model":{}}}`
	if _, err := fmt.Fprintf(otherConn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body); err != nil {
		t.Fatal(err)
	}
	if err := <-otherDone; err != nil {
		t.Fatalf("second request failed: %v", err)
	}
}

func (t *closeIdleTrackingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func (t *closeIdleTrackingRoundTripper) CloseIdleConnections() {
	t.mu.Lock()
	t.closes++
	t.mu.Unlock()
}

func (t *closeIdleTrackingRoundTripper) closeCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closes
}

func TestServerUsesStandardHTTP11OnlyForAntigravity(t *testing.T) {
	t.Parallel()
	type observedRequest struct {
		path     string
		protocol int
	}
	observed := make(chan observedRequest, 4)
	closed := make(chan struct{}, 2)
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed <- observedRequest{path: r.URL.Path, protocol: r.ProtoMajor}
		_, _ = io.WriteString(w, "ok")
	}))
	upstream.EnableHTTP2 = true
	upstream.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	upstream.StartTLS()
	t.Cleanup(upstream.Close)

	base := buildHTTPTransport(true, 1)
	// Long enough for the first TLS handshake and the reuse request under a loaded race run.
	maxAge := time.Second
	server := newTestServer(&Server{
		client:                   newUpstreamHTTPClient(base, maxAge),
		skipTLSVerify:            true,
		upstreamConnectionMaxAge: maxAge,
	})
	t.Cleanup(func() {
		closeUpstreamHTTPClient(server.client)
		if server.credentialTransports != nil {
			server.credentialTransports.closeAll()
		}
	})

	request := func(config *model.Config, path string) httptrace.GotConnInfo {
		t.Helper()
		gotConn := make(chan httptrace.GotConnInfo, 1)
		req, err := http.NewRequestWithContext(
			context.Background(), http.MethodPost, upstream.URL+path, bytes.NewBufferString(`{"request":{}}`),
		)
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { gotConn <- info },
		}))
		resp, err := server.getClientForChannel(config).Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		if err = resp.Body.Close(); err != nil {
			t.Fatalf("close %s response: %v", path, err)
		}
		return <-gotConn
	}

	antigravity := &model.Config{ID: 1, AuthType: model.AuthTypeAntigravityOAuth,
		OAuthCredential: `{"type":"antigravity","access_token":"access","refresh_token":"refresh","expired":"2099-01-01T00:00:00Z"}`}
	first := request(antigravity, "/antigravity-first")
	second := request(antigravity, "/antigravity-second")
	if !second.Reused || first.Conn != second.Conn {
		t.Fatalf("Antigravity HTTP/1.1 connection was not reused: reused=%t same=%t", second.Reused, first.Conn == second.Conn)
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Antigravity HTTP/1.1 connection was not closed after max age")
	}
	third := request(antigravity, "/antigravity-third")
	request(&model.Config{}, "/default")

	if third.Reused || third.Conn == first.Conn {
		t.Fatalf("Antigravity reused an aged connection: reused=%t same=%t", third.Reused, third.Conn == first.Conn)
	}

	protocols := make(map[string]int, 4)
	for range 4 {
		got := <-observed
		protocols[got.path] = got.protocol
	}
	for _, path := range []string{"/antigravity-first", "/antigravity-second", "/antigravity-third"} {
		if got := protocols[path]; got != 1 {
			t.Fatalf("%s protocol = HTTP/%d, want HTTP/1.1", path, got)
		}
	}
	if got := protocols["/default"]; got != 2 {
		t.Fatalf("default protocol = HTTP/%d, want HTTP/2", got)
	}
}

func TestServerIsolatesAntigravityHTTP11PoolByRefreshCredential(t *testing.T) {
	server := newTestServer(&Server{
		client:            http.DefaultClient,
		antigravityClient: newAntigravityHTTPClient(buildHTTPTransport(true, 1), 0),
	})
	t.Cleanup(func() {
		closeUpstreamHTTPClient(server.antigravityClient)
		if server.credentialTransports != nil {
			server.credentialTransports.closeAll()
		}
	})

	credential := func(refresh, access string) string {
		return fmt.Sprintf(`{"type":"antigravity","access_token":%q,"refresh_token":%q,"expired":"2099-01-01T00:00:00Z"}`, access, refresh)
	}
	first := &model.Config{ID: 1, AuthType: model.AuthTypeAntigravityOAuth, OAuthCredential: credential("refresh-a", "access-a")}
	rotated := first.Clone()
	rotated.OAuthCredential = credential("refresh-a", "access-b")
	second := &model.Config{ID: 2, AuthType: model.AuthTypeAntigravityOAuth, OAuthCredential: credential("refresh-b", "access-c")}

	firstClient := server.getClientForChannel(first)
	rotatedClient := server.getClientForChannel(rotated)
	secondClient := server.getClientForChannel(second)
	if firstClient != rotatedClient {
		t.Fatal("access-token rotation should retain the refresh-token scoped client")
	}
	if firstClient == secondClient {
		t.Fatal("different Antigravity refresh credentials must not share an HTTP client")
	}
	if got := server.credentialTransports.order.Len(); got != 2 {
		t.Fatalf("cache entries=%d, want 2", got)
	}
}

/**
 * @brief 验证 Cloud Code 和 OAuth token 连接都按账号隔离，同账号可复用连接。
 * @param t 测试上下文。
 */
func TestServerDoesNotReuseAntigravityConnectionAcrossCredentials(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_, _ = io.WriteString(w, `{"access_token":"new-access","expires_in":3600}`)
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(upstream.Close)
	server := newTestServer(&Server{
		client:            http.DefaultClient,
		antigravityClient: newAntigravityHTTPClient(buildHTTPTransport(false, 1), 0),
	})
	t.Cleanup(func() {
		closeUpstreamHTTPClient(server.antigravityClient)
		if server.credentialTransports != nil {
			server.credentialTransports.closeAll()
		}
	})
	credential := func(refresh string) string {
		return fmt.Sprintf(`{"type":"antigravity","access_token":"access","refresh_token":%q,"expired":"2099-01-01T00:00:00Z"}`, refresh)
	}
	firstCredential := &model.Config{ID: 1, AuthType: model.AuthTypeAntigravityOAuth, OAuthCredential: credential("refresh-a")}
	secondCredential := &model.Config{ID: 2, AuthType: model.AuthTypeAntigravityOAuth, OAuthCredential: credential("refresh-b")}

	request := func(t *testing.T, cfg *model.Config, token bool) httptrace.GotConnInfo {
		t.Helper()
		gotConn := make(chan httptrace.GotConnInfo, 1)
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { gotConn <- info },
		})
		client := server.getClientForChannel(cfg)
		if token {
			service := antigravityauth.NewService(client)
			service.TokenURL = upstream.URL + "/token"
			if _, err := service.Refresh(ctx, "refresh"); err != nil {
				t.Fatal(err)
			}
			return <-gotConn
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstream.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return <-gotConn
	}

	for _, endpoint := range []struct {
		name  string
		token bool
	}{
		{name: "Cloud Code"},
		{name: "OAuth token", token: true},
	} {
		t.Run(endpoint.name, func(t *testing.T) {
			first := request(t, firstCredential, endpoint.token)
			reused := request(t, firstCredential, endpoint.token)
			other := request(t, secondCredential, endpoint.token)
			if !reused.Reused || reused.Conn != first.Conn {
				t.Fatalf("same credential did not reuse its HTTP/1.1 connection: reused=%t same=%t", reused.Reused, reused.Conn == first.Conn)
			}
			if other.Conn == first.Conn {
				t.Fatal("different Antigravity credentials reused the same physical connection")
			}
		})
	}
}

func TestServerIsolatesAnthropicConnectionByAccountAndProxy(t *testing.T) {
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 {
			t.Errorf("Anthropic upstream protocol = HTTP/%d, want HTTP/1.1", r.ProtoMajor)
		}
		_, _ = io.WriteString(w, "ok")
	}))
	upstream.StartTLS()
	t.Cleanup(upstream.Close)

	var connectCount atomic.Int32
	newProxy := func() *httptest.Server {
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect || r.Host != "api.anthropic.com:443" {
				http.Error(w, "unexpected CONNECT target", http.StatusBadRequest)
				return
			}
			connectCount.Add(1)
			clientConn, buffered, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack proxy connection: %v", err)
				return
			}
			upstreamConn, err := net.Dial("tcp", upstream.Listener.Addr().String())
			if err != nil {
				_ = clientConn.Close()
				t.Errorf("dial upstream: %v", err)
				return
			}
			if _, err = buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err == nil {
				err = buffered.Flush()
			}
			if err != nil {
				_ = clientConn.Close()
				_ = upstreamConn.Close()
				t.Errorf("write CONNECT response: %v", err)
				return
			}
			go func() {
				_, _ = io.Copy(upstreamConn, buffered)
				_ = upstreamConn.Close()
			}()
			_, _ = io.Copy(clientConn, upstreamConn)
			_ = clientConn.Close()
		}))
		t.Cleanup(proxy.Close)
		return proxy
	}
	proxy := newProxy()

	server := newTestServer(&Server{
		client:        newUpstreamHTTPClient(buildHTTPTransport(true, 2), 0),
		skipTLSVerify: true,
	})
	t.Cleanup(func() {
		closeUpstreamHTTPClient(server.client)
		if server.credentialTransports != nil {
			server.credentialTransports.closeAll()
		}
	})
	credential := func(account, access, refresh string) string {
		return fmt.Sprintf(`{"type":"anthropic","account_uuid":%q,"access_token":%q,"refresh_token":%q,"expired":"2099-01-01T00:00:00Z"}`, account, access, refresh)
	}
	first := &model.Config{ID: 1, AuthType: model.AuthTypeAnthropicOAuth, ProxyURL: proxy.URL,
		OAuthCredential: credential("account-a", "access-a", "refresh-a")}
	rotated := first.Clone()
	rotated.OAuthCredential = credential("account-a", "access-b", "refresh-b")
	second := &model.Config{ID: 2, AuthType: model.AuthTypeAnthropicOAuth, ProxyURL: proxy.URL,
		OAuthCredential: credential("account-b", "access-c", "refresh-c")}
	replaced := first.Clone()
	replaced.OAuthCredential = credential("account-c", "access-d", "refresh-d")

	request := func(cfg *model.Config) httptrace.GotConnInfo {
		t.Helper()
		gotConn := make(chan httptrace.GotConnInfo, 1)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
			"https://api.anthropic.com/v1/messages", strings.NewReader(`{"messages":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { gotConn <- info },
		}))
		resp, err := server.getClientForChannel(cfg).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		if err := resp.Body.Close(); err != nil {
			t.Fatal(err)
		}
		return <-gotConn
	}

	firstConn := request(first)
	rotatedConn := request(rotated)
	secondConn := request(second)
	replacedConn := request(replaced)
	if !rotatedConn.Reused || rotatedConn.Conn != firstConn.Conn {
		t.Fatal("same Anthropic account did not reuse its connection after token rotation")
	}
	if secondConn.Conn == firstConn.Conn || replacedConn.Conn == firstConn.Conn || replacedConn.Conn == secondConn.Conn {
		t.Fatal("different Anthropic accounts reused a physical connection through the same proxy")
	}
	otherProxy := first.Clone()
	otherProxy.ProxyURL = newProxy().URL
	otherProxyConn := request(otherProxy)
	if otherProxyConn.Conn == firstConn.Conn {
		t.Fatal("same Anthropic account reused a physical connection through a different proxy")
	}
	if got := connectCount.Load(); got != 4 {
		t.Fatalf("CONNECT count = %d, want one per account and proxy pool", got)
	}
}

func TestServerDoesNotReuseAnthropicDirectConnectionAcrossAccounts(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(upstream.Close)
	server := newTestServer(&Server{client: newUpstreamHTTPClient(buildHTTPTransport(false, 2), 0)})
	t.Cleanup(func() {
		closeUpstreamHTTPClient(server.client)
		if server.credentialTransports != nil {
			server.credentialTransports.closeAll()
		}
	})
	request := func(channelID int64) httptrace.GotConnInfo {
		t.Helper()
		gotConn := make(chan httptrace.GotConnInfo, 1)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, upstream.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { gotConn <- info },
		}))
		cfg := &model.Config{ID: channelID, AuthType: model.AuthTypeAnthropicOAuth,
			OAuthCredential: fmt.Sprintf(`{"type":"anthropic","account_uuid":"account-%d","access_token":"access","expired":"2099-01-01T00:00:00Z"}`, channelID)}
		resp, err := server.getClientForChannel(cfg).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		if err := resp.Body.Close(); err != nil {
			t.Fatal(err)
		}
		return <-gotConn
	}
	first := request(1)
	second := request(2)
	reused := request(1)
	if first.Conn == second.Conn {
		t.Fatal("different direct Anthropic accounts reused a physical connection")
	}
	if !reused.Reused || reused.Conn != first.Conn {
		t.Fatal("same direct Anthropic account did not reuse its physical connection")
	}
}

func TestServerIsolatesOtherOAuthConnectionsByAccountAndProxy(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(upstream.Close)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(proxy.Close)

	credential := func(authType, account, access string) string {
		switch authType {
		case model.AuthTypeCodexOAuth:
			return fmt.Sprintf(`{"type":"codex","account_id":%q,"access_token":%q,"refresh_token":"refresh","expired":"2099-01-01T00:00:00Z"}`, account, access)
		case model.AuthTypeXAIOAuth:
			return fmt.Sprintf(`{"type":"xai","sub":%q,"access_token":%q,"refresh_token":"refresh","expired":"2099-01-01T00:00:00Z"}`, account, access)
		case model.AuthTypeZAIOAuth:
			return fmt.Sprintf(`{"type":"zai","user_id":%q,"api_key":"key","access_token":%q}`, account, access)
		case model.AuthTypeCursorOAuth:
			return fmt.Sprintf(`{"type":"cursor","user_id":%q,"access_token":%q}`, account, access)
		case model.AuthTypeCodeBuddyOAuth:
			return fmt.Sprintf(`{"type":"codebuddy","uid":%q,"access_token":%q}`, account, access)
		default:
			t.Fatalf("unexpected OAuth auth type %q", authType)
			return ""
		}
	}

	for _, authType := range []string{
		model.AuthTypeCodexOAuth,
		model.AuthTypeXAIOAuth,
		model.AuthTypeZAIOAuth,
		model.AuthTypeCursorOAuth,
		model.AuthTypeCodeBuddyOAuth,
	} {
		for _, useProxy := range []bool{false, true} {
			name := authType + "/direct"
			if useProxy {
				name = authType + "/proxy"
			}
			t.Run(name, func(t *testing.T) {
				server := newTestServer(&Server{client: newUpstreamHTTPClient(buildHTTPTransport(false, 2), 0)})
				t.Cleanup(func() {
					closeUpstreamHTTPClient(server.client)
					if server.credentialTransports != nil {
						server.credentialTransports.closeAll()
					}
				})
				first := &model.Config{ID: 1, AuthType: authType, OAuthCredential: credential(authType, "account-a", "access-a")}
				rotated := first.Clone()
				rotated.OAuthCredential = credential(authType, "account-a", "access-rotated")
				second := &model.Config{ID: 2, AuthType: authType, OAuthCredential: credential(authType, "account-b", "access-b")}
				replaced := first.Clone()
				replaced.OAuthCredential = credential(authType, "account-c", "access-c")
				url := upstream.URL
				if useProxy {
					first.ProxyURL, rotated.ProxyURL, second.ProxyURL, replaced.ProxyURL = proxy.URL, proxy.URL, proxy.URL, proxy.URL
					url = "http://oauth.example.test/resource"
				}
				request := func(cfg *model.Config) httptrace.GotConnInfo {
					t.Helper()
					gotConn := make(chan httptrace.GotConnInfo, 1)
					req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
					if err != nil {
						t.Fatal(err)
					}
					req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
						GotConn: func(info httptrace.GotConnInfo) { gotConn <- info },
					}))
					resp, err := server.getClientForChannel(cfg).Do(req)
					if err != nil {
						t.Fatal(err)
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					if err := resp.Body.Close(); err != nil {
						t.Fatal(err)
					}
					return <-gotConn
				}
				firstConn := request(first)
				rotatedConn := request(rotated)
				secondConn := request(second)
				replacedConn := request(replaced)
				if !rotatedConn.Reused || rotatedConn.Conn != firstConn.Conn {
					t.Fatal("access-token rotation did not reuse the same account connection")
				}
				if secondConn.Conn == firstConn.Conn || replacedConn.Conn == firstConn.Conn || replacedConn.Conn == secondConn.Conn {
					t.Fatal("different OAuth accounts reused a physical connection")
				}
			})
		}
	}
}

func TestServerClosedCredentialCacheDoesNotUseSharedClient(t *testing.T) {
	var requests atomic.Int32
	respond := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, "ok")
	})
	upstream := httptest.NewServer(respond)
	t.Cleanup(upstream.Close)
	proxy := httptest.NewServer(respond)
	t.Cleanup(proxy.Close)

	server := newTestServer(&Server{
		client:               newUpstreamHTTPClient(buildHTTPTransport(false, 1), 0),
		antigravityClient:    newAntigravityHTTPClient(buildHTTPTransport(false, 1), 0),
		credentialTransports: newCredentialHTTPClientCache(1),
	})
	t.Cleanup(func() {
		closeUpstreamHTTPClient(server.client)
		closeUpstreamHTTPClient(server.antigravityClient)
	})
	server.credentialTransports.closeAll()

	for _, tt := range []struct {
		name       string
		authType   string
		credential string
		proxyURL   string
	}{
		{name: "API Key proxy", authType: model.AuthTypeAPIKey, proxyURL: proxy.URL},
		{name: "Anthropic direct", authType: model.AuthTypeAnthropicOAuth,
			credential: `{"type":"anthropic","account_uuid":"account-a","access_token":"access","expired":"2099-01-01T00:00:00Z"}`},
		{name: "Anthropic proxy", authType: model.AuthTypeAnthropicOAuth, proxyURL: proxy.URL,
			credential: `{"type":"anthropic","account_uuid":"account-b","access_token":"access","expired":"2099-01-01T00:00:00Z"}`},
		{name: "Antigravity direct", authType: model.AuthTypeAntigravityOAuth,
			credential: `{"type":"antigravity","access_token":"access","refresh_token":"refresh-a","expired":"2099-01-01T00:00:00Z"}`},
		{name: "Antigravity proxy", authType: model.AuthTypeAntigravityOAuth, proxyURL: proxy.URL,
			credential: `{"type":"antigravity","access_token":"access","refresh_token":"refresh-b","expired":"2099-01-01T00:00:00Z"}`},
		{name: "Codex direct", authType: model.AuthTypeCodexOAuth,
			credential: `{"type":"codex","account_id":"account-a","access_token":"access","refresh_token":"refresh"}`},
		{name: "Codex proxy", authType: model.AuthTypeCodexOAuth, proxyURL: proxy.URL,
			credential: `{"type":"codex","account_id":"account-b","access_token":"access","refresh_token":"refresh"}`},
		{name: "xAI direct", authType: model.AuthTypeXAIOAuth,
			credential: `{"type":"xai","sub":"account-a","access_token":"access","refresh_token":"refresh"}`},
		{name: "Z.ai direct", authType: model.AuthTypeZAIOAuth,
			credential: `{"type":"zai","user_id":"account-a","api_key":"key"}`},
		{name: "Cursor direct", authType: model.AuthTypeCursorOAuth,
			credential: `{"type":"cursor","user_id":"account-a","access_token":"access"}`},
		{name: "CodeBuddy direct", authType: model.AuthTypeCodeBuddyOAuth,
			credential: `{"type":"codebuddy","uid":"account-a","access_token":"access"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &model.Config{ID: 1, AuthType: tt.authType, OAuthCredential: tt.credential, ProxyURL: tt.proxyURL}
			body := newDataThenBlockReadCloser(nil, 0)
			t.Cleanup(func() { _ = body.Close() })
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, upstream.URL, body)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := server.getClientForChannel(cfg).Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if !errors.Is(err, errCredentialHTTPClientCacheClosed) {
				t.Fatalf("request after credential cache close: response=%v err=%v", resp, err)
			}
			select {
			case <-body.closed:
			default:
				t.Error("closed cache client did not close the rejected request body")
			}
		})
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("shared client sent %d request(s) after credential cache close", got)
	}
}

func TestServerCodexOAuthCloudflareCookiesPerAccountSharedWithWebsocket(t *testing.T) {
	server := newTestServer(&Server{client: newUpstreamHTTPClient(buildHTTPTransport(false, 2), 0)})
	t.Cleanup(func() {
		closeUpstreamHTTPClient(server.client)
		if server.credentialTransports != nil {
			server.credentialTransports.closeAll()
		}
	})
	credential := func(account, access string) string {
		return fmt.Sprintf(`{"type":"codex","account_id":%q,"access_token":%q,"refresh_token":"refresh","expired":"2099-01-01T00:00:00Z"}`, account, access)
	}
	accountA := &model.Config{ID: 1, AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credential("account-a", "access-a")}
	refreshedA := accountA.Clone()
	refreshedA.OAuthCredential = credential("account-a", "access-refreshed")
	accountB := &model.Config{ID: 2, AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credential("account-b", "access-b")}
	apiKey := &model.Config{ID: 3, AuthType: model.AuthTypeAPIKey}

	mustURL := func(raw string) *url.URL {
		t.Helper()
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	responses := mustURL("https://chatgpt.com/backend-api/codex/responses")
	cookieNames := func(jar http.CookieJar, u *url.URL) []string {
		t.Helper()
		if jar == nil {
			t.Fatal("Codex OAuth client has no cookie jar")
		}
		var names []string
		for _, cookie := range jar.Cookies(u) {
			names = append(names, cookie.Name)
		}
		slices.Sort(names)
		return names
	}

	jarA := server.getClientForChannel(accountA).Jar
	if jarA == nil {
		t.Fatal("Codex OAuth client has no cookie jar")
	}
	jarA.SetCookies(responses, []*http.Cookie{
		{Name: "__cf_bm", Value: "bm"},
		{Name: "cf_chl_rc_m", Value: "challenge"},
		{Name: "__oailb", Value: "lb"},
		{Name: "__Secure-next-auth.session-token", Value: "session"},
		{Name: "oai-did", Value: "device"},
	})
	jarA.SetCookies(mustURL("http://chatgpt.com/backend-api/codex/responses"), []*http.Cookie{{Name: "_cfuvid", Value: "plain-http"}})
	jarA.SetCookies(mustURL("https://api.openai.com/v1/responses"), []*http.Cookie{{Name: "__cflb", Value: "other-host"}})

	want := []string{"__cf_bm", "__oailb", "cf_chl_rc_m"}
	// gorilla/websocket 在查询 jar 前把 wss 改写为 https；刷新 access token 不换账号池。
	if got := cookieNames(server.codexWebsocketDialer(refreshedA).Jar, responses); !slices.Equal(got, want) {
		t.Fatalf("WebSocket cookies for same account = %v, want %v", got, want)
	}
	if got := cookieNames(jarA, mustURL("http://chatgpt.com/backend-api/codex/responses")); len(got) != 0 {
		t.Fatalf("plain-http ChatGPT cookies = %v, want none", got)
	}
	if got := cookieNames(jarA, mustURL("https://api.openai.com/v1/responses")); len(got) != 0 {
		t.Fatalf("non-ChatGPT host cookies = %v, want none", got)
	}
	if got := cookieNames(server.getClientForChannel(accountB).Jar, responses); len(got) != 0 {
		t.Fatalf("another account sees cookies %v", got)
	}
	if server.getClientForChannel(apiKey).Jar != nil || server.codexWebsocketDialer(apiKey).Jar != nil {
		t.Fatal("Codex API key channel must not carry a ChatGPT cookie jar")
	}
}

func TestServerCodexOAuthPoolOmitsAcceptEncoding(t *testing.T) {
	acceptEncoding := make(chan string, 1)
	respond := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		acceptEncoding <- r.Header.Get("Accept-Encoding")
		_, _ = io.WriteString(w, "ok")
	})
	upstream := httptest.NewServer(respond)
	t.Cleanup(upstream.Close)
	proxy := httptest.NewServer(respond)
	t.Cleanup(proxy.Close)

	server := newTestServer(&Server{client: newUpstreamHTTPClient(buildHTTPTransport(false, 2), 0)})
	t.Cleanup(func() {
		closeUpstreamHTTPClient(server.client)
		if server.credentialTransports != nil {
			server.credentialTransports.closeAll()
		}
	})
	codexCredential := `{"type":"codex","account_id":"account-a","access_token":"access","refresh_token":"refresh","expired":"2099-01-01T00:00:00Z"}`
	for _, tt := range []struct {
		name string
		cfg  *model.Config
		url  string
		want string
	}{
		// 官方 Codex 不发 Accept-Encoding；其他渠道保持 Go 默认的 gzip 协商。
		{name: "Codex OAuth direct", url: upstream.URL,
			cfg: &model.Config{ID: 1, AuthType: model.AuthTypeCodexOAuth, OAuthCredential: codexCredential}},
		{name: "Codex OAuth proxy", url: "http://chatgpt.example.test/backend-api/codex/responses",
			cfg: &model.Config{ID: 2, AuthType: model.AuthTypeCodexOAuth, OAuthCredential: codexCredential, ProxyURL: proxy.URL}},
		{name: "API key", url: upstream.URL, want: "gzip",
			cfg: &model.Config{ID: 3, AuthType: model.AuthTypeAPIKey}},
		{name: "xAI OAuth", url: upstream.URL, want: "gzip",
			cfg: &model.Config{ID: 4, AuthType: model.AuthTypeXAIOAuth,
				OAuthCredential: `{"type":"xai","sub":"account-x","access_token":"access","refresh_token":"refresh","expired":"2099-01-01T00:00:00Z"}`}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, tt.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := server.getClientForChannel(tt.cfg).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if got := <-acceptEncoding; got != tt.want {
				t.Fatalf("Accept-Encoding = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCredentialHTTPClientCacheIsBounded(t *testing.T) {
	cache := newCredentialHTTPClientCache(2)
	trackers := make([]*closeIdleTrackingRoundTripper, 0, 3)
	for _, scope := range []string{"a", "b", "c"} {
		client, err := cache.getOrCreate(upstreamHTTPClientCacheKey{credentialScope: scope}, func() (*http.Client, error) {
			tracker := &closeIdleTrackingRoundTripper{}
			trackers = append(trackers, tracker)
			return &http.Client{Transport: tracker}, nil
		})
		if err != nil || client == nil {
			t.Fatalf("create %s: client=%v err=%v", scope, client, err)
		}
	}
	if got := cache.order.Len(); got != 2 {
		t.Fatalf("cache entries=%d, want bounded size 2", got)
	}
	if _, ok := cache.entries[upstreamHTTPClientCacheKey{credentialScope: "a"}]; ok {
		t.Fatal("least-recently-used client was not evicted")
	}
	if got := trackers[0].closeCount(); got != 1 {
		t.Fatalf("evicted client CloseIdleConnections calls=%d, want 1", got)
	}
	agingCache := newCredentialHTTPClientCache(1)
	agingClient, err := agingCache.getOrCreate(upstreamHTTPClientCacheKey{credentialScope: "aging"}, func() (*http.Client, error) {
		return newAntigravityHTTPClient(buildHTTPTransport(false, 1), time.Hour), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = agingCache.getOrCreate(upstreamHTTPClientCacheKey{credentialScope: "evict-aging"}, func() (*http.Client, error) {
		return &http.Client{Transport: &closeIdleTrackingRoundTripper{}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	response, err := agingClient.Get("http://upstream.invalid/retired")
	if response != nil {
		_ = response.Body.Close()
	}
	if !errors.Is(err, errUpstreamConnectionAgeTransportClosed) {
		t.Fatalf("evicted aging client accepted a request: %v", err)
	}
	agingCache.closeAll()
	cache.closeAll()
	if _, err := cache.getOrCreate(upstreamHTTPClientCacheKey{credentialScope: "after-close"}, func() (*http.Client, error) {
		return &http.Client{Transport: &closeIdleTrackingRoundTripper{}}, nil
	}); !errors.Is(err, errCredentialHTTPClientCacheClosed) {
		t.Fatalf("closed cache accepted a new pool: %v", err)
	}

	closingCache := newCredentialHTTPClientCache(1)
	builderStarted := make(chan struct{})
	releaseBuilder := make(chan struct{})
	buildResult := make(chan error, 1)
	inFlightTracker := &closeIdleTrackingRoundTripper{}
	go func() {
		_, err := closingCache.getOrCreate(upstreamHTTPClientCacheKey{credentialScope: "in-flight"}, func() (*http.Client, error) {
			close(builderStarted)
			<-releaseBuilder
			return &http.Client{Transport: inFlightTracker}, nil
		})
		buildResult <- err
	}()
	<-builderStarted
	closingCache.closeAll()
	close(releaseBuilder)
	if err := <-buildResult; !errors.Is(err, errCredentialHTTPClientCacheClosed) {
		t.Fatalf("in-flight builder resurrected a closed cache: %v", err)
	}
	if got := inFlightTracker.closeCount(); got != 1 {
		t.Fatalf("discarded in-flight pool close calls=%d, want 1", got)
	}
}

func TestServerBoundsSharedProxyHTTPClients(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "proxied")
	}))
	t.Cleanup(proxy.Close)
	server := newTestServer(&Server{credentialTransports: newCredentialHTTPClientCache(2)})
	t.Cleanup(server.credentialTransports.closeAll)
	// Proxy credentials distinguish three pools at the same local endpoint.
	proxyURL := func(identity string) string {
		return strings.Replace(proxy.URL, "http://", "http://"+identity+"@", 1)
	}
	request := func(client *http.Client) httptrace.GotConnInfo {
		t.Helper()
		gotConn := make(chan httptrace.GotConnInfo, 1)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://upstream.invalid/resource", nil)
		if err != nil {
			t.Fatal(err)
		}
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { gotConn <- info },
		}))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return <-gotConn
	}
	firstConfig := &model.Config{ID: 1, ProxyURL: proxyURL("first")}
	firstClient := server.getClientForChannel(firstConfig)
	firstConn := request(firstClient)
	secondClient := server.getClientForChannel(&model.Config{ID: 2, ProxyURL: proxyURL("second")})
	request(secondClient)
	// API Key channels on the same proxy keep sharing the existing pool and
	// refresh its LRU position, so the second pool must be the next eviction.
	sharedConn := request(server.getClientForChannel(&model.Config{ID: 3, ProxyURL: firstConfig.ProxyURL}))
	if !sharedConn.Reused || sharedConn.Conn != firstConn.Conn {
		t.Fatal("API Key channels with the same proxy stopped sharing connections")
	}
	request(server.getClientForChannel(&model.Config{ID: 4, ProxyURL: proxyURL("third")}))
	resp, err := secondClient.Get("http://upstream.invalid/retired")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, errUpstreamConnectionAgeTransportClosed) {
		t.Fatalf("least-recently-used proxy client accepted a request after eviction: %v", err)
	}
	if got := request(firstClient); !got.Reused || got.Conn != firstConn.Conn {
		t.Fatal("proxy eviction closed the recently used shared connection")
	}
}

func TestUpstreamHTTPClientRetirementDrainsActiveResponses(t *testing.T) {
	for _, tt := range []struct {
		name        string
		factory     func(*http.Transport, time.Duration) *http.Client
		enableHTTP2 bool
	}{
		{name: "default-http1", factory: newUpstreamHTTPClient},
		{name: "default-http2", factory: newUpstreamHTTPClient, enableHTTP2: true},
		{name: "antigravity-http1", factory: newAntigravityHTTPClient},
	} {
		for _, maxAge := range []time.Duration{0, time.Hour} {
			for _, retirement := range []string{"eviction", "close"} {
				t.Run(fmt.Sprintf("%s/max-age-%s/%s", tt.name, maxAge, retirement), func(t *testing.T) {
					releaseResponse := make(chan struct{})
					var releaseOnce sync.Once
					closed := make(chan struct{}, 1)
					upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path == "/active" {
							_, _ = io.WriteString(w, "before retirement;")
							w.(http.Flusher).Flush()
							<-releaseResponse
						}
						_, _ = io.WriteString(w, "after retirement")
					}))
					upstream.EnableHTTP2 = tt.enableHTTP2
					upstream.Config.ConnState = func(_ net.Conn, state http.ConnState) {
						if state == http.StateClosed {
							select {
							case closed <- struct{}{}:
							default:
							}
						}
					}
					upstream.StartTLS()
					t.Cleanup(upstream.Close)
					t.Cleanup(func() { releaseOnce.Do(func() { close(releaseResponse) }) })
					cache := newCredentialHTTPClientCache(1)
					t.Cleanup(cache.closeAll)
					client, err := cache.getOrCreate(upstreamHTTPClientCacheKey{credentialScope: "first"}, func() (*http.Client, error) {
						return tt.factory(buildHTTPTransport(true, 1), maxAge), nil
					})
					if err != nil {
						t.Fatal(err)
					}
					active, err := client.Get(upstream.URL + "/active")
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = active.Body.Close() })
					wantProtocol := 1
					if tt.enableHTTP2 {
						wantProtocol = 2
					}
					if active.ProtoMajor != wantProtocol {
						t.Fatalf("active response protocol=HTTP/%d, want HTTP/%d", active.ProtoMajor, wantProtocol)
					}
					if retirement == "close" {
						cache.closeAll()
					} else if _, err = cache.getOrCreate(upstreamHTTPClientCacheKey{credentialScope: "second"}, func() (*http.Client, error) {
						return tt.factory(buildHTTPTransport(true, 1), maxAge), nil
					}); err != nil {
						t.Fatal(err)
					}
					lateBody := newDataThenBlockReadCloser(nil, 0)
					t.Cleanup(func() { _ = lateBody.Close() })
					lateRequest, err := http.NewRequestWithContext(context.Background(), http.MethodPost, upstream.URL+"/late", lateBody)
					if err != nil {
						t.Fatal(err)
					}
					late, lateErr := client.Do(lateRequest)
					if late != nil {
						_, _ = io.Copy(io.Discard, late.Body)
						_ = late.Body.Close()
					}
					if !errors.Is(lateErr, errUpstreamConnectionAgeTransportClosed) {
						t.Errorf("retired client accepted a new request: %v", lateErr)
					}
					select {
					case <-lateBody.closed:
					default:
						t.Error("retired client did not close the rejected request body")
					}
					releaseOnce.Do(func() { close(releaseResponse) })
					body, readErr := io.ReadAll(active.Body)
					_ = active.Body.Close()
					if readErr != nil || string(body) != "before retirement;after retirement" {
						t.Fatalf("retirement interrupted the active response: body=%q err=%v", body, readErr)
					}
					select {
					case <-closed:
					case <-time.After(2 * time.Second):
						t.Fatal("retired connection remained open after the response drained")
					}
				})
			}
		}
	}
}

/**
 * @brief 验证 Antigravity 两种连接池都继承上游空闲连接策略。
 * @param t 测试上下文。
 */
func TestAntigravityPoolMatchesSharedTransportPolicy(t *testing.T) {
	base := &http.Transport{
		MaxIdleConns:        1000,
		MaxIdleConnsPerHost: config.HTTPMaxIdleConnsPerHost,
		IdleConnTimeout:     90 * time.Second,
	}
	client := newAntigravityHTTPClient(base, 0)
	t.Cleanup(func() { closeUpstreamHTTPClient(client) })
	pool := client.Transport.(*traffic.Transport).Unwrap().(*upstreamConnectionAgeTransport)
	transport := pool.current.transport.(*antigravityUpstreamRoundTripper)
	for _, pool := range []*http.Transport{transport.cloudCode, transport.oauth} {
		if pool.DisableKeepAlives != base.DisableKeepAlives ||
			pool.MaxIdleConns != base.MaxIdleConns ||
			pool.MaxIdleConnsPerHost != base.MaxIdleConnsPerHost ||
			pool.IdleConnTimeout != base.IdleConnTimeout {
			t.Fatalf("Antigravity pool policy = keepalive-disabled %t, idle %d, per-host %d, timeout %v",
				pool.DisableKeepAlives, pool.MaxIdleConns, pool.MaxIdleConnsPerHost, pool.IdleConnTimeout)
		}
	}
	if base.MaxIdleConns != 1000 || base.MaxIdleConnsPerHost != config.HTTPMaxIdleConnsPerHost || base.IdleConnTimeout != 90*time.Second {
		t.Fatal("Antigravity client mutated the shared base transport")
	}
}

func TestBuildHTTPTransportSizesIdlePoolByChannelCount(t *testing.T) {
	for _, tt := range []struct {
		name         string
		channelCount int
		want         int
	}{
		{name: "empty", channelCount: 0, want: 2},
		{name: "single", channelCount: 1, want: 2},
		{name: "five_hundred", channelCount: 500, want: 1000},
		{name: "at_limit", channelCount: 512, want: 1024},
		{name: "above_limit", channelCount: 513, want: 1024},
	} {
		t.Run(tt.name, func(t *testing.T) {
			transport := buildHTTPTransport(false, tt.channelCount)
			t.Cleanup(transport.CloseIdleConnections)
			if transport.MaxIdleConns != tt.want {
				t.Fatalf("MaxIdleConns=%d, want %d", transport.MaxIdleConns, tt.want)
			}
			if transport.DisableKeepAlives {
				t.Fatal("connection reuse is disabled")
			}
		})
	}
}

/**
 * @brief 验证模型发现与 OAuth token 刷新直连及经 CONNECT 时的实际 HTTP 协议和 User-Agent。
 * @param t 测试上下文。
 */
func TestServerSeparatesAntigravityHTTP11FromDefaultClientThroughSameProxy(t *testing.T) {
	const probePath = "/v1internal:fetchAvailableModels"
	const tokenPath = "/token"
	const probeModel = "gemini-3.8-flash-high"
	type observedRequest struct {
		path       string
		protocol   string
		negotiated string
		userAgent  string
	}
	observed := make(chan observedRequest, 5)
	offered := make(chan []string, 5)
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed <- observedRequest{path: r.URL.Path, protocol: r.Proto, negotiated: r.TLS.NegotiatedProtocol, userAgent: r.UserAgent()}
		if r.URL.Path == tokenPath {
			if err := r.ParseForm(); err != nil || r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "refresh" {
				t.Error("token endpoint did not receive the saved refresh grant")
			}
			_, _ = io.WriteString(w, `{"access_token":"new-access","expires_in":3600}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"models":{%q:{}}}`, probeModel)
	}))
	upstream.EnableHTTP2 = true
	upstream.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"h2", "http/1.1"},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			offered <- slices.Clone(hello.SupportedProtos)
			return nil, nil
		},
	}
	upstream.StartTLS()
	t.Cleanup(upstream.Close)

	proxyErrors := make(chan error, 3)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			proxyErrors <- fmt.Errorf("proxy method = %s, want CONNECT", r.Method)
			http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
			return
		}
		if got := r.Host; got != "upstream.example:443" {
			t.Errorf("CONNECT target = %q, want upstream.example:443", got)
		}
		if got := r.Header.Get("Proxy-Authorization"); got != "Basic cHJveHk6c2VjcmV0" {
			t.Errorf("Proxy-Authorization = %q, want proxy credentials", got)
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			proxyErrors <- fmt.Errorf("proxy response writer cannot hijack")
			return
		}
		clientConn, buffered, err := hijacker.Hijack()
		if err != nil {
			proxyErrors <- fmt.Errorf("hijack proxy connection: %w", err)
			return
		}
		upstreamConn, err := net.Dial("tcp", upstream.Listener.Addr().String())
		if err != nil {
			_ = clientConn.Close()
			proxyErrors <- fmt.Errorf("dial test upstream: %w", err)
			return
		}
		if _, err = buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			_ = clientConn.Close()
			_ = upstreamConn.Close()
			proxyErrors <- fmt.Errorf("write CONNECT response: %w", err)
			return
		}
		if err = buffered.Flush(); err != nil {
			_ = clientConn.Close()
			_ = upstreamConn.Close()
			proxyErrors <- fmt.Errorf("flush CONNECT response: %w", err)
			return
		}
		go func() {
			_, _ = io.Copy(upstreamConn, buffered)
			_ = upstreamConn.Close()
		}()
		_, _ = io.Copy(clientConn, upstreamConn)
		_ = clientConn.Close()
	}))
	t.Cleanup(proxy.Close)

	store, err := storage.CreateSQLiteStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	server := newTestServer(&Server{
		skipTLSVerify:     true,
		antigravityClient: newAntigravityHTTPClient(buildHTTPTransport(true, 1), 0),
	})
	server.antigravityService = antigravityauth.NewService(server.antigravityClient)
	server.antigravityCredentials = newAntigravityCredentialManager(server.antigravityService, store, server.getClientForChannel, nil)
	t.Cleanup(func() {
		closeUpstreamHTTPClient(server.antigravityClient)
		if server.credentialTransports != nil {
			server.credentialTransports.closeAll()
		}
	})
	proxyURL := strings.Replace(proxy.URL, "http://", "http://proxy:secret@", 1)
	client := server.getClientForChannel(&model.Config{ID: 1, ProxyURL: proxyURL})
	resp, err := client.Post("https://upstream.example/default", "application/json", strings.NewReader(`{"request":{}}`))
	if err != nil {
		t.Fatalf("default request through proxy: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close default response: %v", err)
	}
	if got := <-observed; got.path != "/default" || got.protocol != "HTTP/2.0" || got.negotiated != "h2" {
		t.Fatalf("default proxied request = %+v, want /default over HTTP/2", got)
	}
	if got := <-offered; !slices.Contains(got, "h2") {
		t.Fatalf("default ClientHello protocols = %q, want h2 offered", got)
	}

	for _, tt := range []struct {
		name     string
		upstream string
		proxy    string
	}{
		{name: "direct", upstream: upstream.URL},
		{name: "CONNECT", upstream: "https://upstream.example", proxy: proxyURL},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &model.Config{
				ID:              2,
				AuthType:        model.AuthTypeAntigravityOAuth,
				OAuthCredential: `{"type":"antigravity","access_token":"access","refresh_token":"refresh","project_id":"project","expired":"2099-01-01T00:00:00Z"}`,
				URLs:            model.ChannelURLs{{URL: tt.upstream, Protocols: []string{"gemini"}}},
				ProxyURL:        tt.proxy,
			}
			result, err := server.fetchModelsForChannel(t.Context(), cfg, "", modelFetchFirstAvailableKey)
			if err != nil {
				t.Fatalf("Antigravity model discovery: %v", err)
			}
			if len(result.Models) != 1 || result.Models[0].Model != probeModel {
				t.Errorf("Antigravity models = %+v, want %s", result.Models, probeModel)
			}
			if got := <-observed; got.path != probePath || got.protocol != "HTTP/1.1" || got.negotiated != "" {
				t.Errorf("Antigravity probe request = %+v, want %s over HTTP/1.1 without negotiated ALPN", got, probePath)
			}
			if got := <-offered; len(got) != 0 {
				t.Errorf("Antigravity ClientHello protocols = %q, want no ALPN", got)
			}

			cfg.ID = 0
			cfg.Name = tt.name
			stored, err := store.CreateConfig(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			server.antigravityService.TokenURL = tt.upstream + tokenPath
			credential, err := server.antigravityCredentials.credential(t.Context(), stored, true)
			if err != nil || credential.AccessToken != "new-access" {
				t.Fatalf("Antigravity channel did not obtain a refreshed token: %v", err)
			}
			if got := <-observed; got.path != tokenPath || got.protocol != "HTTP/2.0" || got.negotiated != "h2" || got.userAgent != "Go-http-client/2.0" {
				t.Fatalf("Antigravity token request = %+v, want %s over HTTP/2 with the default Go HTTP/2 User-Agent", got, tokenPath)
			}
			if got := <-offered; !slices.Contains(got, "h2") {
				t.Errorf("token ClientHello protocols = %q, want h2 offered", got)
			}
		})
	}
	select {
	case err := <-proxyErrors:
		t.Fatal(err)
	default:
	}
}

func TestUpstreamHTTPTransportClosesIdleConnectionAtMaxAge(t *testing.T) {
	closed := make(chan struct{}, 2)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	server.StartTLS()
	defer server.Close()

	transport := newUpstreamConnectionAgeTransportWithFactory(buildHTTPTransport(true, 1), 50*time.Millisecond, newDefaultUpstreamRoundTripper)
	client := &http.Client{Transport: transport}
	t.Cleanup(transport.Close)

	doRequest := func() httptrace.GotConnInfo {
		t.Helper()
		gotConn := make(chan httptrace.GotConnInfo, 1)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { gotConn <- info },
		}))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		if _, err = io.Copy(io.Discard, resp.Body); err != nil {
			_ = resp.Body.Close()
			t.Fatalf("read response: %v", err)
		}
		if err = resp.Body.Close(); err != nil {
			t.Fatalf("close response: %v", err)
		}
		return <-gotConn
	}

	first := doRequest()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("idle upstream connection was not closed after max age")
	}
	second := doRequest()
	if first.Conn == second.Conn || second.Reused {
		t.Fatalf("aged connection was reused: same=%t reused=%t", first.Conn == second.Conn, second.Reused)
	}
}

func TestUpstreamHTTPTransportClosesIdleCodexUTLSConnectionAtMaxAge(t *testing.T) {
	closed := make(chan struct{}, 2)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	server.EnableHTTP2 = true
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	server.StartTLS()
	defer server.Close()

	base := buildHTTPTransport(true, 1)
	dialer := &net.Dialer{}
	base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, server.Listener.Addr().String())
	}
	transport := newUpstreamConnectionAgeTransportWithFactory(base, 50*time.Millisecond, newDefaultUpstreamRoundTripper)
	client := &http.Client{Transport: transport}
	t.Cleanup(transport.Close)

	doRequest := func() {
		t.Helper()
		req, err := http.NewRequestWithContext(
			context.Background(),
			http.MethodGet,
			"https://chatgpt.com/backend-api/codex/responses",
			nil,
		)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		if err = resp.Body.Close(); err != nil {
			t.Fatalf("close response: %v", err)
		}
	}

	doRequest()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("idle Codex uTLS connection was not closed after max age")
	}
	doRequest()
}

func TestNewServerAppliesUpstreamConnectionMaxAgeToHTTP(t *testing.T) {
	t.Parallel()

	store, err := storage.CreateSQLiteStore(":memory:")
	if err != nil {
		t.Fatalf("CreateSQLiteStore: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err = store.UpdateSetting(ctx, "upstream_connection_reuse_limit_seconds", "1"); err != nil {
		_ = store.Close()
		t.Fatalf("UpdateSetting: %v", err)
	}
	server := NewServer(store)
	t.Cleanup(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer shutdownCancel()
		if errShutdown := server.Shutdown(shutdownCtx); errShutdown != nil {
			t.Errorf("Shutdown: %v", errShutdown)
		}
	})

	closed := make(chan struct{}, 1)
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	upstream.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	upstream.Start()
	defer upstream.Close()

	resp, err := server.client.Get(upstream.URL)
	if err != nil {
		t.Fatalf("GET upstream: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	if err = resp.Body.Close(); err != nil {
		t.Fatalf("close response: %v", err)
	}

	select {
	case <-closed:
	case <-time.After(2500 * time.Millisecond):
		t.Fatal("NewServer HTTP client did not apply upstream connection max age")
	}
}

func TestUpstreamHTTPTransportDrainsActiveResponsesAndRotatesNewRequests(t *testing.T) {
	for _, enableHTTP2 := range []bool{false, true} {
		name := "http1"
		if enableHTTP2 {
			name = "http2"
		}
		t.Run(name, func(t *testing.T) {
			releaseSlow := make(chan struct{})
			var releaseOnce sync.Once
			t.Cleanup(func() { releaseOnce.Do(func() { close(releaseSlow) }) })
			protocols := make(chan int, 2)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				protocols <- r.ProtoMajor
				if r.URL.Path == "/slow" {
					w.WriteHeader(http.StatusOK)
					if flusher, ok := w.(http.Flusher); ok {
						flusher.Flush()
					}
					<-releaseSlow
				}
				_, _ = io.WriteString(w, r.URL.Path)
			}))
			server.EnableHTTP2 = enableHTTP2
			server.StartTLS()
			defer server.Close()

			transport := newUpstreamConnectionAgeTransportWithFactory(buildHTTPTransport(true, 1), 50*time.Millisecond, newDefaultUpstreamRoundTripper)
			client := &http.Client{Transport: transport}
			t.Cleanup(transport.Close)

			requestWithTrace := func(path string) (*http.Response, httptrace.GotConnInfo) {
				t.Helper()
				gotConn := make(chan httptrace.GotConnInfo, 1)
				req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
					GotConn: func(info httptrace.GotConnInfo) { gotConn <- info },
				}))
				resp, err := client.Do(req)
				if err != nil {
					t.Fatalf("GET %s: %v", path, err)
				}
				return resp, <-gotConn
			}

			slowResp, slowConn := requestWithTrace("/slow")
			// Let the max-age timer retire the generation while /slow remains active.
			<-time.After(150 * time.Millisecond)
			fastResp, fastConn := requestWithTrace("/fast")
			fastBody, err := io.ReadAll(fastResp.Body)
			if err != nil {
				_ = fastResp.Body.Close()
				t.Fatalf("read fast response: %v", err)
			}
			_ = fastResp.Body.Close()
			if string(fastBody) != "/fast" {
				t.Fatalf("fast body=%q, want /fast", fastBody)
			}
			if slowConn.Conn == fastConn.Conn || fastConn.Reused {
				t.Fatalf("new request used retired connection: same=%t reused=%t", slowConn.Conn == fastConn.Conn, fastConn.Reused)
			}

			releaseOnce.Do(func() { close(releaseSlow) })
			slowBody, err := io.ReadAll(slowResp.Body)
			if err != nil {
				_ = slowResp.Body.Close()
				t.Fatalf("active response was interrupted: %v", err)
			}
			_ = slowResp.Body.Close()
			if string(slowBody) != "/slow" {
				t.Fatalf("slow body=%q, want /slow", slowBody)
			}

			wantProtocol := 1
			if enableHTTP2 {
				wantProtocol = 2
			}
			for range 2 {
				if got := <-protocols; got != wantProtocol {
					t.Fatalf("protocol=%d, want HTTP/%d", got, wantProtocol)
				}
			}
		})
	}
}

func TestServerAppliesUpstreamConnectionMaxAgeToChannelProxy(t *testing.T) {
	closed := make(chan struct{}, 2)
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "proxied")
	}))
	proxy.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	proxy.Start()
	defer proxy.Close()

	server := newTestServer(&Server{upstreamConnectionMaxAge: 50 * time.Millisecond})
	config := &model.Config{ID: 1, ProxyURL: proxy.URL}
	client := server.getClientForChannel(config)
	t.Cleanup(func() {
		if server.credentialTransports != nil {
			server.credentialTransports.closeAll()
		}
	})

	resp, err := client.Get("http://upstream.invalid/test")
	if err != nil {
		t.Fatalf("GET through channel proxy: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || string(body) != "proxied" {
		t.Fatalf("proxy response body=%q err=%v", body, err)
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("channel proxy connection was not closed after max age")
	}
}

// net/http keeps x-api-key and other non-Authorization credentials on a
// redirect to any host, so upstream clients must not follow one off-origin.
func TestUpstreamHTTPClientRefusesCrossOriginRedirect(t *testing.T) {
	t.Parallel()
	var foreignHits atomic.Int32
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		foreignHits.Add(1)
		_, _ = io.WriteString(w, "leaked")
	}))
	t.Cleanup(foreign.Close)
	var origin *httptest.Server
	origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, origin.URL+"/final", http.StatusTemporaryRedirect)
		case "/cross":
			http.Redirect(w, r, foreign.URL+"/final", http.StatusTemporaryRedirect)
		case "/final":
			_, _ = io.WriteString(w, r.Header.Get("x-api-key"))
		}
	}))
	t.Cleanup(origin.Close)
	client := newUpstreamHTTPClient(buildHTTPTransport(false, 1), 0)
	t.Cleanup(func() { closeUpstreamHTTPClient(client) })

	get := func(path string) (*http.Response, error) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, origin.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("x-api-key", "secret")
		return client.Do(req)
	}

	resp, err := get("/same")
	if err != nil {
		t.Fatalf("same-origin redirect: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "secret" {
		t.Fatalf("same-origin redirect = (%d, %q, %v), want followed with credentials", resp.StatusCode, body, err)
	}

	resp, err = get("/cross")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, util.ErrUpstreamInvalidResponse) {
		t.Fatalf("cross-origin redirect error = %v, want invalid upstream response", err)
	}
	if _, level, retry := util.ClassifyError(err); level != util.ErrorLevelChannel || !retry {
		t.Fatalf("cross-origin redirect classified as (%v, retry=%t), want channel failover", level, retry)
	}
	if hits := foreignHits.Load(); hits != 0 {
		t.Fatalf("foreign origin received %d requests", hits)
	}
}
