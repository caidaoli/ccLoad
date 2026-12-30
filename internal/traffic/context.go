package traffic

import "context"

/**
 * @brief 请求句柄与尝试句柄的 context 键。
 */
type (
	requestKey struct{}
	attemptKey struct{}
)

/**
 * @brief 把请求句柄放进 ctx。
 * @param ctx 父上下文。
 * @param req 请求句柄。
 * @return 携带句柄的上下文。
 */
func WithRequest(ctx context.Context, req *Request) context.Context {
	return context.WithValue(ctx, requestKey{}, req)
}

/**
 * @brief 读取请求句柄。
 * @param ctx 上下文。
 * @return 请求句柄，未设置时为 nil。
 */
func RequestFrom(ctx context.Context) *Request {
	req, _ := ctx.Value(requestKey{}).(*Request)
	return req
}

/**
 * @brief 把尝试句柄放进 ctx，使 Transport 计量该请求。
 * @param ctx 某个推理 http.Request 的上下文。
 * @param attempt 尝试句柄。
 * @return 携带句柄的上下文。
 * @note 只能用于实际发送推理请求的 http.Request；挂到请求根 ctx 会把刷新令牌、查余额等旁路请求一并计入。
 */
func WithAttempt(ctx context.Context, attempt *Attempt) context.Context {
	return context.WithValue(ctx, attemptKey{}, attempt)
}

/**
 * @brief 读取尝试句柄。
 * @param ctx 上下文。
 * @return 尝试句柄，未设置时为 nil。
 */
func AttemptFrom(ctx context.Context) *Attempt {
	attempt, _ := ctx.Value(attemptKey{}).(*Attempt)
	return attempt
}
