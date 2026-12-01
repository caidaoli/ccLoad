package codexauth

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"sync/atomic"
)

/**
 * @brief 标记应使用独立连接的单次刷新 grant。
 */
type refreshTransportContextKey struct{}

/**
 * @brief 记录 TLS 或 HTTP 写出的真实网络字节，用于区分确证未发送和结果未知。
 */
type refreshWireConn struct {
	net.Conn
	written  atomic.Int64 ///< 已知写出的线字节数，含拨号后的代理和 TLS 握手。
	inFlight atomic.Int64 ///< 尚未返回的写调用数；这种调用可能已经发出字节。
	closed   atomic.Bool  ///< 一旦关闭便阻止尚未开始的写入。
}

/**
 * @brief 在线路写入返回后记录实际字节数，包括失败时的部分写入。
 * @param p 需要写入的字节。
 * @return 已写出的字节数。
 * @return 底层错误或连接关闭时的 net.ErrClosed。
 */
func (c *refreshWireConn) Write(p []byte) (int, error) {
	c.inFlight.Add(1)
	defer c.inFlight.Add(-1)
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	n, err := c.Conn.Write(p)
	c.written.Add(int64(n))
	return n, err
}

/**
 * @brief 关闭连接并阻止后续写入。
 * @return 底层关闭错误。
 */
func (c *refreshWireConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

/**
 * @brief 关闭失败连接并判断它是否完全没有写出刷新请求。
 * @param baseline 建立代理隧道和完成 TLS 握手后的线字节数。
 * @return 已阻止后续写入且没有未完成或实际写出的请求字节时为 true。
 */
func (c *refreshWireConn) proveUnsent(baseline int64) bool {
	_ = c.Close()
	return c.inFlight.Load() == 0 && c.written.Load() == baseline
}

/**
 * @brief 从真正交给本次请求的连接中找出记录器，避免把其他拨号误认为已使用的连接。
 * @param conn httptrace 报告的连接；HTTPS 代理可能产生两层 TLS。
 * @return 由本地 transport 包装的线连接；其他连接返回 nil。
 */
func trackedRefreshWireConn(conn net.Conn) *refreshWireConn {
	for {
		switch c := conn.(type) {
		case *refreshWireConn:
			return c
		case *tls.Conn:
			// Multiplexed protocols can write connection control frames independently of the request.
			if alpn := c.ConnectionState().NegotiatedProtocol; alpn != "" && alpn != "http/1.1" {
				return nil
			}
			conn = c.NetConn()
		default:
			return nil
		}
	}
}

/**
 * @brief 让使用标准 http.Transport 的单次刷新走独立的传输。
 */
type refreshRoundTripper struct {
	base *http.Transport ///< 调用方的代理和 TLS 配置。
}

/**
 * @brief 发送刷新交换请求。
 * @param req 配有刷新标记和线字节观测回调的 OAuth 请求。
 * @return 上游响应，请求失败时为 nil。
 * @return 原始 HTTP 传输错误。
 */
func (t refreshRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return roundTripIsolatedRefresh(t.base, req, false)
}

/**
 * @brief 发送网关标准 HTTP 请求；刷新交换独立走 HTTP/1.1。
 * @param base 网关构造且使用原始 DialContext 的标准传输。
 * @param req 实际发送的请求。
 * @return 上游响应，请求失败时为 nil。
 * @return 原始 HTTP 传输错误。
 * @details 避免刷新复用已闲置的连接；保留代理、TLS 验证和拨号配置。
 */
func RoundTripWithRefreshIsolation(base *http.Transport, req *http.Request) (*http.Response, error) {
	if req.Context().Value(refreshTransportContextKey{}) == nil {
		return base.RoundTrip(req)
	}
	return roundTripIsolatedRefresh(base, req, true)
}

/**
 * @brief 独立发送一次刷新请求，并在传输提供原始拨号时记录线字节。
 * @param base 调用方的 HTTP 传输。
 * @param req 本次刷新请求。
 * @param preferHTTP1 网关标准传输可固定为 HTTP/1.1；调用方注入的传输保留协议协商。
 * @return 上游响应，请求失败时为 nil。
 * @return 原始 HTTP 传输错误。
 * @details 不替换调用方的 TLS 拨号器，也不改变缺少 DialContext 的原始拨号选择。
 */
func roundTripIsolatedRefresh(base *http.Transport, req *http.Request, preferHTTP1 bool) (*http.Response, error) {
	cloned := base.Clone()
	defer cloned.CloseIdleConnections()
	cloned.DisableKeepAlives = true
	if dial := cloned.DialContext; dial != nil && (cloned.Protocols == nil || cloned.Protocols.HTTP1()) {
		if preferHTTP1 {
			cloned.Protocols = new(http.Protocols)
			cloned.Protocols.SetHTTP1(true)
			cloned.ForceAttemptHTTP2 = false
			cloned.TLSNextProto = nil
			if cloned.TLSClientConfig != nil {
				cloned.TLSClientConfig.NextProtos = nil
			}
		}
		cloned.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dial(ctx, network, addr)
			if err != nil || conn == nil {
				return conn, err
			}
			return &refreshWireConn{Conn: conn}, nil
		}
	}
	return cloned.RoundTrip(req)
}
