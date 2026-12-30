package traffic

import (
	"compress/gzip"
	"io"
	"net/http"
	"strings"
)

/**
 * @brief 对读出的字节计数的 ReadCloser。
 */
type countingBody struct {
	io.ReadCloser           ///< 被包装的 body。
	count         func(int) ///< 接收每次读出的字节数。
}

/**
 * @brief 读取并上报本次读到的字节数。
 * @param p 目标缓冲区。
 * @return 读到的字节数。
 * @return 底层读取的错误。
 */
func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.count(n)
	return n, err
}

/**
 * @brief 包装 body，使每次读出的字节数上报给 count。
 * @param body 被计数的 body。
 * @param count 计数回调，例如 Request.AddClientIn；可能以 0 调用。
 * @return 包装后的 ReadCloser，Close 透传；动态类型可比较，调用方可与原 body 做 ==。
 */
func CountReads(body io.ReadCloser, count func(int)) io.ReadCloser {
	return &countingBody{ReadCloser: body, count: count}
}

/**
 * @brief 计量上游 HTTP 收发正文的 RoundTripper，须作为 http.Client 的最外层传输。
 * @details 只处理 ctx 带尝试句柄的请求，其余原样透传。内层传输经 GetBody 的重放与
 *          http.Client 的重定向都逐次计入。
 */
type Transport struct {
	next               http.RoundTripper ///< 内层传输。
	disableCompression bool              ///< 内层传输是否关闭了自动解压。
}

/**
 * @brief 创建计量传输。
 * @param next 内层传输。
 * @param disableCompression 须与内层 http.Transport.DisableCompression 一致。
 * @return 计量传输。
 */
func NewTransport(next http.RoundTripper, disableCompression bool) *Transport {
	return &Transport{next: next, disableCompression: disableCompression}
}

/**
 * @brief 返回内层传输。
 * @return 构造时传入的 RoundTripper。
 */
func (t *Transport) Unwrap() http.RoundTripper { return t.next }

/**
 * @brief 发送请求并计量正文。
 * @details Go 传输自动解压 gzip 后看不到压缩大小，因此在与标准库相同的条件下自行添加
 *          Accept-Encoding，先计数再解压，响应呈现的语义与标准库一致。
 * @param req 上游请求，不会被修改。
 * @return 响应；被计量时 Request 仍指向 req。
 * @return 内层传输的错误。
 */
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	attempt := AttemptFrom(req.Context())
	if attempt == nil {
		return t.next.RoundTrip(req)
	}

	out := req.Clone(req.Context())
	// NoBody 保持原样：包装后传输层会把它当成长度未知的请求体。
	if out.Body != nil && out.Body != http.NoBody {
		out.Body = CountReads(out.Body, attempt.AddUpstreamOut)
		if getBody := out.GetBody; getBody != nil {
			out.GetBody = func() (io.ReadCloser, error) {
				body, err := getBody()
				if err != nil {
					return nil, err
				}
				return CountReads(body, attempt.AddUpstreamOut), nil
			}
		}
	}
	addedGzip := !t.disableCompression &&
		out.Header.Get("Accept-Encoding") == "" &&
		out.Header.Get("Range") == "" &&
		out.Method != http.MethodHead
	if addedGzip {
		out.Header.Set("Accept-Encoding", "gzip")
	}

	resp, err := t.next.RoundTrip(out)
	if err != nil {
		return resp, err
	}
	resp.Request = req
	resp.Body = CountReads(resp.Body, attempt.AddUpstreamIn)
	if addedGzip && resp.ContentLength != 0 && strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		resp.Body = &gzipBody{compressed: resp.Body}
		resp.Header.Del("Content-Encoding")
		resp.Header.Del("Content-Length")
		resp.ContentLength = -1
		resp.Uncompressed = true
	}
	return resp, nil
}

/**
 * @brief 关闭内层传输的空闲连接。
 */
func (t *Transport) CloseIdleConnections() {
	if closer, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

/**
 * @brief 让内层连接池退役；内层没有 Close 时退化为关闭空闲连接。
 */
func (t *Transport) Close() {
	if closer, ok := t.next.(interface{ Close() }); ok {
		closer.Close()
		return
	}
	t.CloseIdleConnections()
}

/**
 * @brief 首次读取时才解析 gzip 头的响应体。
 */
type gzipBody struct {
	compressed io.ReadCloser ///< 压缩的响应体。
	reader     *gzip.Reader  ///< 首次读取时创建。
	err        error         ///< gzip 头解析错误，之后每次 Read 都返回它。
}

/**
 * @brief 读取解压后的数据。
 * @param p 目标缓冲区。
 * @return 读到的字节数。
 * @return gzip 或底层读取错误。
 */
func (b *gzipBody) Read(p []byte) (int, error) {
	if b.reader == nil && b.err == nil {
		b.reader, b.err = gzip.NewReader(b.compressed)
	}
	if b.err != nil {
		return 0, b.err
	}
	return b.reader.Read(p)
}

/**
 * @brief 关闭底层响应体。
 * @return 底层关闭错误。
 * @note 不触碰解压器，可与 Read 并发调用以中断阻塞的读取。
 */
func (b *gzipBody) Close() error { return b.compressed.Close() }
