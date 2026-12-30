package traffic

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ccLoad/internal/model"
)

/**
 * @brief 把函数适配为 RoundTripper。
 */
type roundTripFunc func(*http.Request) (*http.Response, error)

/**
 * @brief 调用适配的函数。
 * @param req 请求。
 * @return 响应。
 * @return 错误。
 */
func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

/**
 * @brief 压缩测试数据。
 * @param plain 明文。
 * @return gzip 字节。
 */
func gzipped(plain string) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte(plain))
	_ = zw.Close()
	return buf.Bytes()
}

/**
 * @brief 发送请求并读完响应。
 * @param t 测试上下文。
 * @param client 客户端。
 * @param req 请求。
 * @return 响应头部信息的副本，Body 已读完关闭。
 * @return 响应正文。
 */
func do(t *testing.T, client *http.Client, req *http.Request) (http.Response, string) {
	t.Helper()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return *resp, string(body)
}

/**
 * @brief 验证自动 gzip 与标准库语义一致，但按压缩后字节计量。
 * @param t 测试上下文。
 */
func TestTransportCountsCompressedResponse(t *testing.T) {
	plain := strings.Repeat("traffic ", 4096)
	compressed := gzipped(plain)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(compressed)
			return
		}
		_, _ = w.Write([]byte(plain))
	}))
	defer server.Close()

	for _, tc := range []struct {
		name               string
		disableCompression bool
		method             string
		header             http.Header
		wantBody           string
		wantIn             int
		wantUncompressed   bool
	}{
		{name: "added by wrapper", method: http.MethodPost, wantBody: plain, wantIn: len(compressed), wantUncompressed: true},
		{name: "compression disabled", disableCompression: true, method: http.MethodPost, wantBody: plain, wantIn: len(plain)},
		{name: "caller accept-encoding", method: http.MethodPost, header: http.Header{"Accept-Encoding": {"gzip"}}, wantBody: string(compressed), wantIn: len(compressed)},
		{name: "range request", method: http.MethodPost, header: http.Header{"Range": {"bytes=0-"}}, wantBody: plain, wantIn: len(plain)},
		{name: "head request", method: http.MethodHead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, _ := newTestRecorder()
			req := rec.NewRequest(RequestInfo{})
			attempt := req.Attempt(1, "alpha", "m")
			client := &http.Client{Transport: NewTransport(&http.Transport{DisableCompression: tc.disableCompression}, tc.disableCompression)}
			var body io.Reader
			if tc.method == http.MethodPost {
				body = strings.NewReader("request body")
			}
			httpReq, err := http.NewRequestWithContext(WithAttempt(context.Background(), attempt), tc.method, server.URL, body)
			if err != nil {
				t.Fatal(err)
			}
			maps.Copy(httpReq.Header, tc.header)
			sentHeader := httpReq.Header.Clone()

			resp, got := do(t, client, httpReq)
			if got != tc.wantBody {
				t.Fatalf("body len=%d, want %d", len(got), len(tc.wantBody))
			}
			if resp.Uncompressed != tc.wantUncompressed || resp.Request != httpReq {
				t.Fatalf("uncompressed=%v request replaced=%v", resp.Uncompressed, resp.Request != httpReq)
			}
			if tc.wantUncompressed && (resp.ContentLength != -1 || resp.Header.Get("Content-Encoding") != "" || resp.Header.Get("Content-Length") != "") {
				t.Fatalf("length=%d header=%v", resp.ContentLength, resp.Header)
			}
			if len(httpReq.Header) != len(sentHeader) || httpReq.Header.Get("Accept-Encoding") != sentHeader.Get("Accept-Encoding") {
				t.Fatalf("caller request mutated: %v", httpReq.Header)
			}
			var wantOut int
			if tc.method == http.MethodPost {
				wantOut = len("request body")
			}
			want := model.TrafficBytes{UpstreamIn: int64(tc.wantIn), UpstreamOut: int64(wantOut)}
			if total := req.TakeUpstreamBytes(); total != want {
				t.Fatalf("bytes = %+v, want %+v", total, want)
			}
		})
	}
}

/**
 * @brief 验证重定向重发请求体时每次都计。
 * @param t 测试上下文。
 */
func TestTransportCountsRedirectedBodyEveryTime(t *testing.T) {
	const payload = "payload"
	var received int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received += len(body)
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/end", http.StatusTemporaryRedirect)
		}
	}))
	defer server.Close()

	rec, _ := newTestRecorder()
	req := rec.NewRequest(RequestInfo{})
	client := &http.Client{Transport: NewTransport(&http.Transport{}, false)}
	httpReq, err := http.NewRequestWithContext(WithAttempt(context.Background(), req.Attempt(1, "alpha", "m")),
		http.MethodPost, server.URL+"/start", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	do(t, client, httpReq)

	if received != 2*len(payload) {
		t.Fatalf("server received %d bytes", received)
	}
	if got := req.TakeUpstreamBytes().UpstreamOut; got != 2*int64(len(payload)) {
		t.Fatalf("upstream out = %d, want %d", got, 2*len(payload))
	}
}

/**
 * @brief 验证内层传输经 GetBody 重放（uTLS 回退、连接复用重试）时每次都计。
 * @param t 测试上下文。
 */
func TestTransportCountsReplayedBody(t *testing.T) {
	rec, _ := newTestRecorder()
	req := rec.NewRequest(RequestInfo{})
	replaying := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_, _ = io.Copy(io.Discard, r.Body)
		body, err := r.GetBody()
		if err != nil {
			return nil, err
		}
		_, _ = io.Copy(io.Discard, body)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
	})
	httpReq, err := http.NewRequestWithContext(WithAttempt(context.Background(), req.Attempt(1, "alpha", "m")),
		http.MethodPost, "https://upstream.invalid", strings.NewReader("12345"))
	if err != nil {
		t.Fatal(err)
	}
	do(t, &http.Client{Transport: NewTransport(replaying, false)}, httpReq)

	if got := req.TakeUpstreamBytes().UpstreamOut; got != 10 {
		t.Fatalf("upstream out = %d, want 10", got)
	}
}

/**
 * @brief 验证没有尝试句柄的请求（OAuth 刷新、余额等）原样透传，即使 ctx 里有请求句柄。
 * @param t 测试上下文。
 */
func TestTransportPassesThroughWithoutAttempt(t *testing.T) {
	rec, _ := newTestRecorder()
	original := io.NopCloser(strings.NewReader("response"))
	var seen *http.Request
	next := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = r
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: original}, nil
	})
	ctx := WithRequest(context.Background(), rec.NewRequest(RequestInfo{}))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://upstream.invalid", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	body := httpReq.Body
	resp, err := NewTransport(next, false).RoundTrip(httpReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if seen != httpReq || seen.Body != body || resp.Body != original || len(seen.Header) != 0 {
		t.Fatalf("request or response was altered")
	}
	if RequestFrom(ctx) == nil || AttemptFrom(ctx) != nil {
		t.Fatalf("context handles are mixed up")
	}
}

/**
 * @brief 记录连接回收调用的传输。
 */
type closeRecorder struct {
	roundTripFunc     ///< 使其满足 RoundTripper。
	closed        int ///< Close 调用次数。
	idle          int ///< CloseIdleConnections 调用次数。
}

/**
 * @brief 记录一次彻底关闭。
 */
func (c *closeRecorder) Close() { c.closed++ }

/**
 * @brief 记录一次空闲连接关闭。
 */
func (c *closeRecorder) CloseIdleConnections() { c.idle++ }

/**
 * @brief 验证包装后仍能让内层连接池退役。
 * @param t 测试上下文。
 */
func TestTransportForwardsConnectionRetirement(t *testing.T) {
	inner := &closeRecorder{}
	wrapped := NewTransport(inner, false)
	(&http.Client{Transport: wrapped}).CloseIdleConnections()
	wrapped.Close()
	if inner.idle != 1 || inner.closed != 1 || wrapped.Unwrap() != http.RoundTripper(inner) {
		t.Fatalf("idle=%d closed=%d", inner.idle, inner.closed)
	}
}

/**
 * @brief 验证客户端请求体计数：经 CountReads 读到的字节进入请求句柄。
 * @param t 测试上下文。
 */
func TestCountReads(t *testing.T) {
	rec, _ := newTestRecorder()
	req := rec.NewRequest(RequestInfo{})
	body := CountReads(io.NopCloser(strings.NewReader("hello")), req.AddClientIn)
	if got, err := io.ReadAll(body); err != nil || string(got) != "hello" {
		t.Fatalf("read %q, %v", got, err)
	}
	if got := req.ClientBytes(); got != (model.TrafficBytes{ClientIn: 5}) {
		t.Fatalf("client bytes = %+v", got)
	}
}
