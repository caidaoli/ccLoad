package app

import (
	"context"
	"io"
	"net/http"

	"ccLoad/internal/traffic"

	"github.com/gin-gonic/gin"
)

/**
 * @brief 建立一个请求的计量句柄，所有来源的请求句柄都从这里建立和结束
 * @return 请求句柄
 * @return 结束函数，调用方必须且只能调用一次（通常 defer）
 * @note 未结束的请求会推迟关闭时最后一批日志的写入
 */
func (s *Server) beginTraffic() (*traffic.Request, func()) {
	handle := &traffic.Request{}
	s.trafficInflight.Add(1)
	return handle, func() {
		handle.Done()
		s.trafficInflight.Done()
	}
}

/**
 * @brief 为定时检测、管理测试与判档建立独立的请求句柄，替换 ctx 中已有的句柄
 * @param ctx 父上下文
 * @return 携带请求句柄的子上下文
 * @return 结束函数，语义同 beginTraffic
 * @note 只经由该 ctx 发出的推理请求计上游侧，管理页面与浏览器之间不计
 */
func (s *Server) meterDetection(ctx context.Context) (context.Context, func()) {
	handle, done := s.beginTraffic()
	return traffic.WithRequest(ctx, handle), done
}

/**
 * @brief 把一次 HTTP 代理交换接入流量计量
 * @param c 尚未读取请求体、尚未写响应的请求
 * @return 请求句柄
 * @return 结束函数，语义同 beginTraffic
 * @note 改写 c.Request（句柄入 ctx、请求体按线上字节计数）与 c.Writer
 */
func (s *Server) meterProxyExchange(c *gin.Context) (*traffic.Request, func()) {
	handle, done := s.beginTraffic()
	c.Request = c.Request.WithContext(traffic.WithRequest(c.Request.Context(), handle))
	if c.Request.Body != nil && c.Request.Body != http.NoBody {
		c.Request.Body = traffic.CountReads(c.Request.Body, handle.AddClientIn)
	}
	// HEAD 的响应正文由 net/http 丢弃，不会上线。
	if c.Request.Method != http.MethodHead {
		c.Writer = &trafficResponseWriter{ResponseWriter: c.Writer, count: handle.AddClientOut}
	}
	return handle, done
}

/**
 * @brief 按写出字节计量客户端响应体，其余能力沿用内层 ResponseWriter
 */
type trafficResponseWriter struct {
	gin.ResponseWriter           ///< 实际写出响应的内层对象。
	count              func(int) ///< 接收每块实际写出的字节数
}

/**
 * @brief 写出响应体并计量
 * @param p 响应体数据
 * @return 实际写出的字节数
 * @return 内层写出错误
 */
func (w *trafficResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.count(n)
	return n, err
}

/**
 * @brief 经 Write 写出字符串，避免绕过计量
 * @param s 响应体数据
 * @return 实际写出的字节数
 * @return 内层写出错误
 */
func (w *trafficResponseWriter) WriteString(s string) (int, error) {
	return io.WriteString(struct{ io.Writer }{w}, s)
}

/**
 * @brief 向 http.ResponseController 暴露内层 ResponseWriter
 * @return 内层 ResponseWriter
 */
func (w *trafficResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
