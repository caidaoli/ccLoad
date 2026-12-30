package app

import (
	"context"
	"io"
	"log"
	"net/http"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	"ccLoad/internal/traffic"

	"github.com/gin-gonic/gin"
)

/**
 * @brief 代理流量写库、清理与计量的固定参数
 */
const (
	trafficFlushInterval      = 10 * time.Second ///< 批量写库周期
	trafficCleanupInterval    = time.Hour        ///< 分钟汇总清理周期
	trafficStoreTimeout       = 10 * time.Second ///< 单次流量写库或清理的超时
	trafficResponseWriteChunk = 32 * 1024        ///< 客户端响应分块计量的单块字节数
)

/**
 * @brief 上下文中转发模型的键类型
 */
type trafficForwardModelKey struct{}

/**
 * @brief 记录本次上游尝试实际请求的模型，供发送点归属流量
 * @param ctx 父上下文
 * @param forwardModel 本次尝试发给上游的模型
 * @return 携带转发模型的子上下文
 */
func withTrafficForwardModel(ctx context.Context, forwardModel string) context.Context {
	return context.WithValue(ctx, trafficForwardModelKey{}, forwardModel)
}

/**
 * @brief 为一次上游推理发送建立尝试句柄
 * @param ctx 待发送请求的上下文，提供请求句柄与转发模型
 * @param cfg 本次尝试选中的渠道
 * @return 尝试句柄；ctx 不属于任何计量请求时返回 nil
 */
func newTrafficAttempt(ctx context.Context, cfg *model.Config) *traffic.Attempt {
	handle := traffic.RequestFrom(ctx)
	if handle == nil {
		return nil
	}
	forwardModel, _ := ctx.Value(trafficForwardModelKey{}).(string)
	return handle.Attempt(cfg.ID, cfg.Name, forwardModel)
}

/**
 * @brief 建立一个请求的计量句柄，所有来源的请求句柄都从这里建立和结束
 * @param info 令牌、协议与来源；TokenName 按 AuthTokenID 补齐
 * @return 请求句柄
 * @return 结束函数，调用方必须且只能调用一次（通常 defer）
 * @note 未结束的请求会推迟关闭时的最后一次写库
 */
func (s *Server) beginTraffic(info traffic.RequestInfo) (*traffic.Request, func()) {
	info.TokenName = s.authService.TokenName(info.AuthTokenID)
	handle := s.traffic.NewRequest(info)
	s.trafficInflight.Add(1)
	return handle, func() {
		handle.Done()
		s.trafficInflight.Done()
	}
}

/**
 * @brief 为定时检测与管理测试建立无令牌的请求句柄，替换 ctx 中已有的句柄
 * @param ctx 检测的父上下文
 * @param cfg 被检测渠道；决策渠道的协议固定为 system_one
 * @param clientProtocol 检测请求的入口协议
 * @param source 来源，取 model.LogSource* 常量
 * @param requestModel 请求模型基名
 * @return 携带请求句柄的子上下文
 * @return 结束函数，语义同 beginTraffic
 * @note 只经由该 ctx 发出的推理请求计上游侧，管理页面与浏览器之间不计
 */
func (s *Server) meterDetection(ctx context.Context, cfg *model.Config, clientProtocol, source, requestModel string) (context.Context, func()) {
	if cfg.IsSystemOne() {
		clientProtocol = string(protocol.SystemOne)
	}
	handle, done := s.beginTraffic(traffic.RequestInfo{Protocol: clientProtocol, Source: source})
	handle.SetModel(requestModel)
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
	protocolName, path := clientRequestMetadata(c)
	source := model.LogSourceProxy
	if protocol.DetectRequestFamily(path) == protocol.RequestFamilyCountTokens {
		source = model.LogSourceCountTokens
	}
	handle, done := s.beginTraffic(traffic.RequestInfo{
		AuthTokenID: c.GetInt64("token_id"),
		Protocol:    string(protocolName),
		Source:      source,
	})
	c.Request = c.Request.WithContext(traffic.WithRequest(c.Request.Context(), handle))
	if c.Request.Body != nil && c.Request.Body != http.NoBody {
		c.Request.Body = traffic.CountReads(c.Request.Body, handle.AddClientIn)
	}
	c.Writer = &trafficResponseWriter{ResponseWriter: c.Writer, count: handle.AddClientOut}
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
 * @brief 分块写出响应体并计量
 * @param p 响应体数据
 * @return 实际写出的字节数
 * @return 内层写出错误
 * @note 分块让大响应在传输过程中就进入实时曲线
 */
func (w *trafficResponseWriter) Write(p []byte) (int, error) {
	written := 0
	for {
		n, err := w.ResponseWriter.Write(p[written:min(written+trafficResponseWriteChunk, len(p))])
		w.count(n)
		written += n
		if err != nil || written >= len(p) {
			return written, err
		}
	}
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

/**
 * @brief 周期性写入流量汇总并清理过期分钟数据
 * @note 在 s.wg 中运行，收到关闭信号退出；剩余数据由 Shutdown 在请求排空后写入
 */
func (s *Server) trafficFlushLoop() {
	defer s.wg.Done()

	flush := time.NewTicker(trafficFlushInterval)
	defer flush.Stop()
	cleanup := time.NewTicker(trafficCleanupInterval)
	defer cleanup.Stop()

	s.cleanupTraffic()
	for {
		select {
		case <-s.shutdownCh:
			return
		case <-flush.C:
			s.flushTraffic()
		case <-cleanup.C:
			s.cleanupTraffic()
		}
	}
}

/**
 * @brief 把内存中累计的流量批量写库
 * @note 写库失败时回补到 Recorder，下次重试
 */
func (s *Server) flushTraffic() {
	batch := s.traffic.Take()
	ctx, cancel := context.WithTimeout(context.Background(), trafficStoreTimeout)
	defer cancel()
	if err := s.store.AddTrafficBatch(ctx, batch); err != nil {
		log.Printf("[WARN] 写入流量汇总失败: %v", err)
		s.traffic.Restore(batch)
	}
}

/**
 * @brief 删除超过保留期的分钟汇总
 */
func (s *Server) cleanupTraffic() {
	ctx, cancel := context.WithTimeout(context.Background(), trafficStoreTimeout)
	defer cancel()
	if err := s.store.CleanupTrafficMinutesBefore(ctx, time.Now().Add(-trafficMinuteRetention)); err != nil {
		log.Printf("[WARN] 清理过期流量汇总失败: %v", err)
	}
}
