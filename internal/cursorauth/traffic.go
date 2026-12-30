package cursorauth

import (
	"context"
	"sync/atomic"

	"ccLoad/internal/traffic"
)

// Bridge 与 Cursor 服务端之间的连接在子进程内，ccLoad 看不到；流量只能计 ccLoad 与
// 本地 Bridge 之间的推理载荷：CreateAgent、Send 的收发正文与自定义工具回调消息。
// 目录、鉴权、生命周期管理调用不计。

/**
 * @brief 调用方指定本次 Run 流量归属的 ctx 键。
 */
type trafficAttemptContextKey struct{}

/**
 * @brief 标记发往 Bridge 的单个 RPC 需要计量。
 */
type bridgeMeterContextKey struct{}

/**
 * @brief 单个 Bridge RPC 正文的计量目标。
 */
type bridgeMeter interface {
	/**
	 * @brief 记录发给 Bridge 的字节。
	 * @param n 字节数。
	 */
	AddUpstreamOut(n int)
	/**
	 * @brief 记录从 Bridge 收到的字节。
	 * @param n 字节数。
	 */
	AddUpstreamIn(n int)
}

/**
 * @brief 指定本次 Run 请求的流量归属。
 * @param ctx 当前请求上下文。
 * @param attempt 本次上游尝试句柄；nil 表示不计量。
 * @return 只供 SDKRunner 读取的派生上下文，不会让目录等其他请求被计量。
 */
func WithTrafficAttempt(ctx context.Context, attempt *traffic.Attempt) context.Context {
	return context.WithValue(ctx, trafficAttemptContextKey{}, attempt)
}

/**
 * @brief 取出 WithTrafficAttempt 指定的尝试句柄，供 Runner 实现记账。
 * @param ctx 当前请求上下文。
 * @return 尝试句柄；未指定时为 nil。
 */
func TrafficAttemptFrom(ctx context.Context) *traffic.Attempt {
	attempt, _ := ctx.Value(trafficAttemptContextKey{}).(*traffic.Attempt)
	return attempt
}

/**
 * @brief 保存一个 Agent 当前附着请求的尝试句柄。
 * @details 工具会话的 Send 流跨多个下游请求，字节应记到读写发生时的那一轮。
 */
type sessionMeter struct {
	attempt atomic.Pointer[traffic.Attempt] ///< 最近附着请求的尝试；nil 表示不计量。
}

/**
 * @brief 切换到当前请求的尝试。
 * @param ctx 当前请求上下文。
 */
func (m *sessionMeter) use(ctx context.Context) { m.attempt.Store(TrafficAttemptFrom(ctx)) }

/**
 * @brief 记录发给 Bridge 的字节。
 * @param n 字节数。
 */
func (m *sessionMeter) AddUpstreamOut(n int) {
	if attempt := m.attempt.Load(); attempt != nil {
		attempt.AddUpstreamOut(n)
	}
}

/**
 * @brief 记录从 Bridge 收到的字节。
 * @param n 字节数。
 */
func (m *sessionMeter) AddUpstreamIn(n int) {
	if attempt := m.attempt.Load(); attempt != nil {
		attempt.AddUpstreamIn(n)
	}
}
