package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
)

func TestUpstreamHTTP2KeepAlive(t *testing.T) {
	t.Parallel()
	for _, protected := range []bool{false, true} {
		for _, acknowledge := range []bool{false, true} {
			t.Run(fmt.Sprintf("protected=%t/ack=%t", protected, acknowledge), func(t *testing.T) {
				t.Parallel()
				peerDone := make(chan error, 1)
				upstream := httptest.NewUnstartedServer(nil)
				upstream.EnableHTTP2 = true
				upstream.Config.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){
					"h2": func(_ *http.Server, conn *tls.Conn, _ http.Handler) {
						peerDone <- serveKeepAlivePeer(conn, acknowledge)
					},
				}
				upstream.StartTLS()
				defer upstream.Close()

				base := buildHTTPTransport(true, 1)
				base.Proxy = nil
				if base.HTTP2 == nil || base.HTTP2.SendPingTimeout <= 0 || base.HTTP2.PingTimeout <= 0 {
					t.Fatal("upstream HTTP/2 health checks are disabled")
				}
				base.HTTP2.SendPingTimeout = 20 * time.Millisecond
				base.HTTP2.PingTimeout = 500 * time.Millisecond
				client := newUpstreamHTTPClient(base, 0)
				defer closeUpstreamHTTPClient(client)
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstream.URL, nil)
				if err != nil {
					t.Fatal(err)
				}
				if protected {
					req = withChromeUTLS(req)
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = resp.Body.Close() }()
				body, readErr := io.ReadAll(resp.Body)
				if resp.ProtoMajor != 2 {
					t.Fatalf("protocol = %s, want HTTP/2", resp.Proto)
				}
				if acknowledge {
					if readErr != nil || string(body) != "startfinish" {
						t.Fatalf("healthy stream: body=%q error=%v", body, readErr)
					}
				} else if readErr == nil || ctx.Err() != nil || string(body) != "start" {
					t.Fatalf("unresponsive peer must interrupt active body before request deadline: body=%q error=%v context=%v", body, readErr, ctx.Err())
				}
				select {
				case err := <-peerDone:
					if err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal("HTTP/2 peer did not finish")
				}
			})
		}
	}
}

// Exchange real HTTP/2 frames while the response body stays open. A healthy
// peer resumes the body after two PINGs; an unresponsive peer never sends ACK.
func serveKeepAlivePeer(conn net.Conn, acknowledge bool) error {
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	preface := make([]byte, len(http2.ClientPreface))
	if _, err := io.ReadFull(conn, preface); err != nil {
		return err
	}
	if string(preface) != http2.ClientPreface {
		return fmt.Errorf("invalid HTTP/2 client preface")
	}
	framer := http2.NewFramer(conn, conn)
	if err := framer.WriteSettings(); err != nil {
		return err
	}
	var streamID uint32
	pings := 0
	for {
		frame, err := framer.ReadFrame()
		if err != nil {
			if !acknowledge && pings > 0 && errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("read peer frame after %d PINGs: %w", pings, err)
		}
		switch frame := frame.(type) {
		case *http2.SettingsFrame:
			if !frame.IsAck() {
				if err := framer.WriteSettingsAck(); err != nil {
					return err
				}
			}
		case *http2.HeadersFrame:
			streamID = frame.StreamID
			// HPACK static-table index 8 is :status 200.
			if err := framer.WriteHeaders(http2.HeadersFrameParam{StreamID: streamID, BlockFragment: []byte{0x88}, EndHeaders: true}); err != nil {
				return err
			}
			if err := framer.WriteData(streamID, false, []byte("start")); err != nil {
				return err
			}
		case *http2.PingFrame:
			if frame.IsAck() {
				continue
			}
			pings++
			if acknowledge {
				if err := framer.WritePing(true, frame.Data); err != nil {
					return err
				}
				if pings == 2 {
					return framer.WriteData(streamID, true, []byte("finish"))
				}
			}
		}
	}
}

func TestUpstreamHTTPClientUsesChromeUTLSForProtectedWebOrigins(t *testing.T) {
	for _, targetURL := range []string{
		"https://chatgpt.com/backend-api/codex/responses",
	} {
		t.Run(targetURL, func(t *testing.T) {
			protocol := make(chan int, 1)
			upstream, captured := newCapturedTLSServer(t, true, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				protocol <- r.ProtoMajor
				_, _ = io.WriteString(w, "ok")
			}))

			base := buildHTTPTransport(true, 1)
			dialer := &net.Dialer{}
			base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, upstream.Listener.Addr().String())
			}
			client := newUpstreamHTTPClient(base, 0)
			t.Cleanup(func() { closeUpstreamHTTPClient(client) })

			req, err := http.NewRequestWithContext(
				context.Background(), http.MethodPost, targetURL, bytes.NewBufferString(`{"input":"hello"}`),
			)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("send request: %v", err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			if err = resp.Body.Close(); err != nil {
				t.Fatalf("close response: %v", err)
			}

			if got := <-protocol; got != 2 {
				t.Fatalf("upstream protocol = HTTP/%d, want HTTP/2", got)
			}
			if !clientHelloHasGREASECipherSuite(captured.Bytes()) {
				t.Fatal("protected origin TLS ClientHello has no GREASE cipher suite; Chrome uTLS fingerprint was not used")
			}
		})
	}
}

func TestChromeUTLSManagementRequestUsesChromeForArbitraryHTTPS(t *testing.T) {
	upstream, captured := newCapturedTLSServer(t, true, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	base := buildHTTPTransport(true, 1)
	dialer := &net.Dialer{}
	base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	client := newUpstreamHTTPClient(base, 0)
	t.Cleanup(func() { closeUpstreamHTTPClient(client) })

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://management.example/status", nil)
	if err != nil {
		t.Fatalf("build management request: %v", err)
	}
	resp, err := client.Do(withChromeUTLS(req))
	if err != nil {
		t.Fatalf("send management request: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if !clientHelloHasGREASECipherSuite(captured.Bytes()) {
		t.Fatal("marked arbitrary HTTPS management host did not use Chrome uTLS")
	}
}

func TestChromeUTLSUnmarkedManagementHostUsesFallback(t *testing.T) {
	upstream, captured := newCapturedTLSServer(t, true, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	base := buildHTTPTransport(true, 1)
	dialer := &net.Dialer{}
	base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	client := newUpstreamHTTPClient(base, 0)
	t.Cleanup(func() { closeUpstreamHTTPClient(client) })

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://management.example/status", nil)
	if err != nil {
		t.Fatalf("build ordinary request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("send ordinary request: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if clientHelloHasGREASECipherSuite(captured.Bytes()) {
		t.Fatal("unmarked ordinary HTTPS host unexpectedly used Chrome uTLS")
	}
}

func TestChromeUTLSMarkedHTTPManagementRequestDoesNotEnterTLS(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	base := buildHTTPTransport(false, 1)
	tlsCalls := 0
	base.DialTLSContext = func(context.Context, string, string) (net.Conn, error) {
		tlsCalls++
		return nil, errors.New("TLS must not be called for HTTP")
	}
	client := newUpstreamHTTPClient(base, 0)
	t.Cleanup(func() { closeUpstreamHTTPClient(client) })

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, upstream.URL, nil)
	if err != nil {
		t.Fatalf("build HTTP management request: %v", err)
	}
	resp, err := client.Do(withChromeUTLS(req))
	if err != nil {
		t.Fatalf("send HTTP management request: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if tlsCalls != 0 {
		t.Fatalf("marked HTTP request entered TLS path %d times", tlsCalls)
	}
}

func TestUpstreamHTTPClientUsesClaudeCodeUTLSHTTP11ForAnthropicAPI(t *testing.T) {
	for _, targetURL := range []string{
		"https://api.anthropic.com/v1/messages",
		"https://claude.ai/api/organizations",
		"https://platform.claude.com/v1/oauth/token",
	} {
		t.Run(targetURL, func(t *testing.T) {
			type handshake struct {
				protocol int
				curve    tls.CurveID
				resumed  bool
			}
			handshakes := make(chan handshake, 1)
			upstream, captured := newCapturedTLSServer(t, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handshakes <- handshake{r.ProtoMajor, r.TLS.CurveID, r.TLS.DidResume}
				w.Header().Set("Connection", "close")
				_, _ = io.WriteString(w, "ok")
			}))

			base := buildHTTPTransport(true, 1)
			dialer := &net.Dialer{}
			base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, upstream.Listener.Addr().String())
			}
			client := newUpstreamHTTPClient(base, 0)
			t.Cleanup(func() { closeUpstreamHTTPClient(client) })

			for _, resumed := range []bool{false, true} {
				req, err := http.NewRequestWithContext(
					context.Background(), http.MethodPost, targetURL, strings.NewReader(`{"messages":[]}`),
				)
				if err != nil {
					t.Fatalf("build request: %v", err)
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatalf("send request: %v", err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if got := <-handshakes; got != (handshake{1, tls.X25519MLKEM768, resumed}) {
					t.Fatalf("Anthropic handshake = %+v, want HTTP/1.1, X25519MLKEM768, resumed=%t", got, resumed)
				}
			}
			if clientHelloHasGREASECipherSuite(captured.Bytes()) {
				t.Fatal("Anthropic API used the Chrome cipher profile instead of the Claude Code profile")
			}
		})
	}
}

/**
 * @brief 验证 Claude Code 握手及 Messages、计数请求头顺序。
 * @param t 测试上下文。
 */
func TestAnthropicClaudeCodeTransportMatchesCLIProxyProfile(t *testing.T) {
	spec := anthropicClaudeCodeClientHelloSpec()
	wantCiphers := []uint16{
		utls.TLS_AES_128_GCM_SHA256,
		utls.TLS_AES_256_GCM_SHA384,
		utls.TLS_CHACHA20_POLY1305_SHA256,
		utls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
		utls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
		utls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
		utls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		utls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
		utls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
		utls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,
		utls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
		utls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA,
		utls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
		utls.TLS_RSA_WITH_AES_128_GCM_SHA256,
		utls.TLS_RSA_WITH_AES_256_GCM_SHA384,
		utls.TLS_RSA_WITH_AES_128_CBC_SHA,
		utls.TLS_RSA_WITH_AES_256_CBC_SHA,
	}
	if !reflect.DeepEqual(spec.CipherSuites, wantCiphers) {
		t.Fatalf("Claude Code cipher suites = %v, want CLIProxyAPI profile %v", spec.CipherSuites, wantCiphers)
	}
	var gotSigAlgs []utls.SignatureScheme
	for _, ext := range spec.Extensions {
		if sigAlgs, ok := ext.(*utls.SignatureAlgorithmsExtension); ok {
			gotSigAlgs = sigAlgs.SupportedSignatureAlgorithms
		}
	}
	wantSigAlgs := []utls.SignatureScheme{
		0x0905, 0x0906, 0x0904, // ML-DSA-65, ML-DSA-87, ML-DSA-44
		utls.ECDSAWithP256AndSHA256,
		utls.PSSWithSHA256,
		utls.PKCS1WithSHA256,
		utls.ECDSAWithP384AndSHA384,
		utls.PSSWithSHA384,
		utls.PKCS1WithSHA384,
		utls.PSSWithSHA512,
		utls.PKCS1WithSHA512,
		utls.Ed25519,
		utls.ECDSAWithP521AndSHA512,
		utls.PKCS1WithSHA1,
	}
	if !reflect.DeepEqual(gotSigAlgs, wantSigAlgs) {
		t.Fatalf("Claude Code signature algorithms = %#04x, want 2.1.351 capture %#04x", gotSigAlgs, wantSigAlgs)
	}
	if len(spec.Extensions) < 2 {
		t.Fatalf("Claude Code ClientHello has too few extensions: %d", len(spec.Extensions))
	}
	if _, ok := spec.Extensions[len(spec.Extensions)-2].(*utls.UtlsPaddingExtension); !ok {
		t.Fatalf("padding extension is not immediately before PSK: %T", spec.Extensions[len(spec.Extensions)-2])
	}
	if _, ok := spec.Extensions[len(spec.Extensions)-1].(*utls.UtlsPreSharedKeyExtension); !ok {
		t.Fatalf("PSK extension is not final: %T", spec.Extensions[len(spec.Extensions)-1])
	}
	if _, ok := spec.Extensions[1].(*utls.GREASEEncryptedClientHelloExtension); ok {
		t.Fatal("Claude Code profile unexpectedly contains ECH GREASE")
	}

	wantMessages := []string{
		"Accept", "Authorization", "Content-Type", "User-Agent", "X-Claude-Code-Session-Id",
		"X-Stainless-Arch", "X-Stainless-Lang", "X-Stainless-OS", "X-Stainless-Package-Version",
		"X-Stainless-Retry-Count", "X-Stainless-Runtime", "X-Stainless-Runtime-Version",
		"X-Stainless-Timeout", "anthropic-beta", "anthropic-dangerous-direct-browser-access",
		"anthropic-version", "x-anthropic-additional-protection", "x-app",
		"x-claude-1p-request-class",
		"x-claude-code-agent-id", "x-claude-code-agent-type", "x-claude-code-compaction",
		"x-claude-code-context-compacted", "x-claude-code-parent-agent-id",
		"x-claude-code-prev-tool-durations", "x-claude-code-prompt-id", "x-claude-code-request-class",
		"x-claude-code-sandy-plover",
		"x-claude-remote-container-id", "x-claude-remote-session-id", "x-client-app",
		"x-client-request-id", "x-stainless-helper-method", "Connection", "Host", "Accept-Encoding", "Content-Length",
	}
	if got := anthropicClaudeCodeHeaderOrder("POST", "/v1/messages"); !reflect.DeepEqual(got, wantMessages) {
		t.Fatalf("messages header order = %v, want %v", got, wantMessages)
	}
	wantCountTokens := []string{
		"Accept", "Authorization", "Content-Type", "User-Agent", "X-Claude-Code-Session-Id",
		"X-Stainless-Arch", "X-Stainless-Lang", "X-Stainless-OS", "X-Stainless-Package-Version",
		"X-Stainless-Retry-Count", "X-Stainless-Runtime", "X-Stainless-Runtime-Version",
		"anthropic-beta", "anthropic-dangerous-direct-browser-access", "anthropic-version",
		"x-anthropic-additional-protection", "x-app",
		"x-claude-1p-request-class",
		"x-claude-code-agent-id", "x-claude-code-agent-type", "x-claude-code-compaction",
		"x-claude-code-context-compacted", "x-claude-code-parent-agent-id",
		"x-claude-code-prev-tool-durations", "x-claude-code-prompt-id", "x-claude-code-request-class",
		"x-claude-remote-container-id", "x-claude-remote-session-id", "x-client-app",
		"x-client-request-id", "x-stainless-helper-method", "Connection", "Host", "Accept-Encoding", "Content-Length",
	}
	if got := anthropicClaudeCodeHeaderOrder("POST", "/v1/messages/count_tokens?beta=true"); !reflect.DeepEqual(got, wantCountTokens) {
		t.Fatalf("count_tokens header order = %v, want %v", got, wantCountTokens)
	}
}

func TestProtectedWebOriginsIsolateHTTP2Fallback(t *testing.T) {
	chatGPTProtocol := make(chan int, 1)
	chatGPTUpstream, _ := newCapturedTLSServer(t, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chatGPTProtocol <- r.ProtoMajor
		_, _ = io.WriteString(w, "ok")
	}))
	managementProtocol := make(chan int, 1)
	managementUpstream, _ := newCapturedTLSServer(t, true, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		managementProtocol <- r.ProtoMajor
		_, _ = io.WriteString(w, "ok")
	}))

	base := buildHTTPTransport(true, 1)
	dialer := &net.Dialer{}
	base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		target := chatGPTUpstream.Listener.Addr().String()
		if strings.HasPrefix(address, "management.example:") {
			target = managementUpstream.Listener.Addr().String()
		}
		return dialer.DialContext(ctx, network, target)
	}
	client := newUpstreamHTTPClient(base, 0)
	t.Cleanup(func() { closeUpstreamHTTPClient(client) })

	for _, targetURL := range []string{
		"https://chatgpt.com/backend-api/codex/responses",
		"https://management.example/api/organizations",
	} {
		request, err := http.NewRequestWithContext(
			context.Background(), http.MethodPost, targetURL, bytes.NewBufferString(`{"input":"hello"}`),
		)
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		response, err := client.Do(withChromeUTLS(request))
		if err != nil {
			t.Fatalf("send %s: %v", targetURL, err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}

	if got := <-chatGPTProtocol; got != 1 {
		t.Fatalf("ChatGPT fallback protocol = HTTP/%d, want HTTP/1", got)
	}
	if got := <-managementProtocol; got != 2 {
		t.Fatalf("Management protocol after ChatGPT fallback = HTTP/%d, want isolated HTTP/2", got)
	}
}

func TestUpstreamHTTPClientFallsBackToUTLSHTTP11WithBodyReplay(t *testing.T) {
	type receivedRequest struct {
		protocol int
		body     string
	}
	received := make(chan receivedRequest, 1)
	upstream, _ := newCapturedTLSServer(t, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		received <- receivedRequest{protocol: r.ProtoMajor, body: string(body)}
		_, _ = io.WriteString(w, "ok")
	}))

	base := buildHTTPTransport(true, 1)
	dialer := &net.Dialer{}
	base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	client := newUpstreamHTTPClient(base, 0)
	t.Cleanup(func() { closeUpstreamHTTPClient(client) })

	wantBody := `{"input":"fallback"}`
	req, err := http.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		"https://chatgpt.com/backend-api/codex/responses",
		strings.NewReader(wantBody),
	)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("send request: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	got := <-received
	if got.protocol != 1 {
		t.Fatalf("fallback protocol = HTTP/%d, want HTTP/1.1", got.protocol)
	}
	if got.body != wantBody {
		t.Fatalf("fallback body = %q, want %q", got.body, wantBody)
	}
}

func TestUpstreamHTTPClientCancellationDoesNotDegradeUTLSHTTP2(t *testing.T) {
	started := make(chan struct{}, 1)
	protocol := make(chan int, 1)
	upstream, _ := newCapturedTLSServer(t, true, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cancel" {
			started <- struct{}{}
			<-r.Context().Done()
			return
		}
		protocol <- r.ProtoMajor
		_, _ = io.WriteString(w, "ok")
	}))

	base := buildHTTPTransport(true, 1)
	dialer := &net.Dialer{}
	base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	client := newUpstreamHTTPClient(base, 0)
	t.Cleanup(func() { closeUpstreamHTTPClient(client) })

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://chatgpt.com/cancel", nil)
	if err != nil {
		t.Fatalf("build canceled request: %v", err)
	}
	requestErr := make(chan error, 1)
	go func() {
		resp, errDo := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		requestErr <- errDo
	}()
	<-started
	cancel()
	if err = <-requestErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request error = %v, want context.Canceled", err)
	}

	resp, err := client.Get("https://chatgpt.com/next")
	if err != nil {
		t.Fatalf("send request after cancellation: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if got := <-protocol; got != 2 {
		t.Fatalf("protocol after cancellation = HTTP/%d, want HTTP/2", got)
	}
}

func TestUpstreamHTTPClientUsesUTLSThroughHTTPProxy(t *testing.T) {
	protocol := make(chan int, 1)
	upstream, captured := newCapturedTLSServer(t, true, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protocol <- r.ProtoMajor
		_, _ = io.WriteString(w, "proxied")
	}))
	connectTarget := make(chan string, 1)
	proxyAuthorization := make(chan string, 1)
	proxyErrors := make(chan error, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			proxyErrors <- fmt.Errorf("proxy method = %s, want CONNECT", r.Method)
			http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
			return
		}
		connectTarget <- r.Host
		proxyAuthorization <- r.Header.Get("Proxy-Authorization")
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			proxyErrors <- errors.New("proxy response writer cannot hijack")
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
	defer proxy.Close()

	proxyURL := strings.Replace(proxy.URL, "http://", "http://codex:secret@", 1)
	base, err := buildChannelProxyTransport(proxyURL, true, 1)
	if err != nil {
		t.Fatalf("build channel proxy transport: %v", err)
	}
	client := newUpstreamHTTPClient(base, 0)
	defer closeUpstreamHTTPClient(client)
	req, err := http.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		"https://chatgpt.com/backend-api/codex/responses",
		strings.NewReader(`{"input":"proxy"}`),
	)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("send proxied request: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	select {
	case err = <-proxyErrors:
		t.Fatal(err)
	default:
	}
	if got := <-connectTarget; got != "chatgpt.com:443" {
		t.Fatalf("CONNECT target = %q, want chatgpt.com:443", got)
	}
	if got := <-proxyAuthorization; got != "Basic Y29kZXg6c2VjcmV0" {
		t.Fatalf("Proxy-Authorization = %q, want channel proxy basic credentials", got)
	}
	if got := <-protocol; got != 2 {
		t.Fatalf("proxied upstream protocol = HTTP/%d, want HTTP/2", got)
	}
	if !clientHelloHasGREASECipherSuite(captured.Bytes()) {
		t.Fatal("proxied ChatGPT TLS ClientHello has no GREASE cipher suite")
	}
}

func newCapturedTLSServer(
	t *testing.T,
	enableHTTP2 bool,
	handler http.Handler,
) (*httptest.Server, *clientHelloCapture) {
	t.Helper()
	captured := &clientHelloCapture{}
	server := httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.EnableHTTP2 = enableHTTP2
	server.Listener = &clientHelloCaptureListener{Listener: server.Listener, capture: captured}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, captured
}

type clientHelloCapture struct {
	mu  sync.Mutex
	raw []byte
}

func (c *clientHelloCapture) append(raw []byte) {
	c.mu.Lock()
	c.raw = append(c.raw, raw...)
	c.mu.Unlock()
}

func (c *clientHelloCapture) Bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.raw)
}

type clientHelloCaptureListener struct {
	net.Listener
	capture *clientHelloCapture
}

func (l *clientHelloCaptureListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &clientHelloCaptureConn{Conn: conn, capture: l.capture}, nil
}

type clientHelloCaptureConn struct {
	net.Conn
	capture *clientHelloCapture
}

func (c *clientHelloCaptureConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.capture.append(p[:n])
	}
	return n, err
}

func clientHelloHasGREASECipherSuite(raw []byte) bool {
	if len(raw) < 5 || raw[0] != 22 {
		return false
	}
	recordLength := int(raw[3])<<8 | int(raw[4])
	if recordLength > len(raw)-5 {
		return false
	}
	handshake := raw[5 : 5+recordLength]
	if len(handshake) < 39 || handshake[0] != 1 {
		return false
	}
	offset := 4 + 2 + 32
	sessionIDLength := int(handshake[offset])
	offset += 1 + sessionIDLength
	if offset+2 > len(handshake) {
		return false
	}
	cipherSuitesLength := int(handshake[offset])<<8 | int(handshake[offset+1])
	offset += 2
	if cipherSuitesLength%2 != 0 || offset+cipherSuitesLength > len(handshake) {
		return false
	}
	for i := offset; i < offset+cipherSuitesLength; i += 2 {
		cipherSuite := uint16(handshake[i])<<8 | uint16(handshake[i+1])
		if cipherSuite&0x0f0f == 0x0a0a {
			return true
		}
	}
	return false
}
