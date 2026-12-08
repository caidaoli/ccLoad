package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/config"
	cliproxycommon "ccLoad/internal/protocol/cliproxy/common"

	"github.com/MoeForge/moego/ojson"
	"github.com/tidwall/gjson"
)

/**
 * @brief 单次 Antigravity 生成请求的续传上限，对齐 Hub 的 32 段。
 */
const maxAICodeResponseLegs = 32

/**
 * @brief 关闭下游读取时取消当前上游段和待发续传。
 */
type aicodeStreamBody struct {
	*io.PipeReader
	cancel context.CancelFunc ///< 每条逻辑请求独立取消。
}

/**
 * @brief 停止续传并解除读写两端的阻塞。
 * @return 管道关闭的结果。
 */
func (b *aicodeStreamBody) Close() error {
	b.cancel()
	return b.PipeReader.Close()
}

/**
 * @brief 将 AICode 成功回包变为现有 Antigravity 信封，并完成同一账号的自动续传。
 * @param ctx 逻辑请求上下文。
 * @param resp 首段 HTTP 回包。接管 2xx 的读取和关闭，非 2xx 时原样交给调用者。
 * @param streaming 是否向调用者输出 SSE；上游各段按自身 Content-Type 读取。
 * @param next 使用绑定账号和地址发起下一段的回调。
 * @param retryUnauthorized 当前段首个有效帧是 401 时换取新令牌并重放；返回 nil 回包表示保留原始错误。
 * @return 非流读取或续传失败时的错误。流式读取错误从替换后的 Body 交付。
 */
func completeAICodeResponse(ctx context.Context, resp *http.Response, streaming bool, next func(context.Context, string) (*http.Response, error), retryUnauthorized func(context.Context, *http.Request) (*http.Response, error)) error {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}

	if streaming {
		first := *resp
		first.Header = resp.Header.Clone()
		legCtx, cancel := context.WithCancel(ctx)
		reader, writer := io.Pipe()
		resp.Body = &aicodeStreamBody{PipeReader: reader, cancel: cancel}
		resp.ContentLength = -1
		resp.Header.Del("Content-Length")
		resp.Header.Set("Content-Type", "text/event-stream")
		go func() {
			defer cancel()
			stop := context.AfterFunc(legCtx, func() {
				_ = writer.CloseWithError(context.Cause(legCtx))
			})
			defer stop()

			emit := func(payload []byte) error { return writeSyntheticSSEFrame(writer, payload) }
			err := runAICodeResponse(legCtx, &first, true, next, retryUnauthorized, emit)
			_ = writer.CloseWithError(err)
		}()
		return nil
	}

	var unary aicodeUnaryResponse
	if err := runAICodeResponse(ctx, resp, false, next, nil, unary.add); err != nil {
		resp.Body = http.NoBody
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}
	body := unary.bytes()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Type", "application/json")
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

/**
 * @brief 记录一段响应的结束状态、续传令牌及该段累计计量。
 */
type aicodeResponseLeg struct {
	token        string     ///< 最近一帧携带的令牌。
	continuation bool       ///< 该段是否在 CONTINUATION 边界结束。
	terminal     bool       ///< 已识别正常完成或拦截终态。
	failed       bool       ///< 已交付上游错误帧。
	stop         bool       ///< 错误或 SSE [DONE] 已终止该段传输。
	usage        *ojson.Doc ///< 段内累计用量，稀疏帧只覆盖出现的字段。
}

/**
 * @brief 顺序读取各段，在续传边界去掉上游令牌和非终态原因，并保留累积的生成用量。
 * @param ctx 逻辑请求上下文。
 * @param initial 首段 HTTP 回包；非流续传遇到 HTTP 错误时写入失败响应。
 * @param streaming 是否已选用下游 SSE，失败时以错误帧交付。
 * @param next 已绑定账号的续传回调。
 * @param retryUnauthorized 仅复用当前段请求的认证重试回调，可为 nil。
 * @param emit 消费普通信封、终态信封或 Google 错误对象。
 * @return 读取、续传或消费失败时返回错误。非流 HTTP 错误体由调用方关闭。
 */
func runAICodeResponse(ctx context.Context, initial *http.Response, streaming bool, next func(context.Context, string) (*http.Response, error), retryUnauthorized func(context.Context, *http.Request) (*http.Response, error), emit func([]byte) error) error {
	var nextToken string
	var retryRequest *http.Request
	var unauthorized []byte
	var retriedUnauthorized bool
	var priorUsage []byte
	var firstCandidateIndex int64
	var seenCandidate, multipleCandidates bool
	for segment := 1; ; {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		current := initial
		var err error
		switch {
		case retryRequest != nil:
			current, err = retryUnauthorized(ctx, retryRequest)
			if err != nil {
				return err
			}
			if current == nil {
				return emit(unauthorized)
			}
			retryRequest, unauthorized = nil, nil
			retriedUnauthorized = true
		case segment > 1:
			current, err = next(ctx, nextToken)
			if err != nil {
				return err
			}
			retriedUnauthorized = false
		}
		httpFailure := current.StatusCode < 200 || current.StatusCode >= 300
		if httpFailure && !streaming {
			*initial = *current
			return nil
		}
		current.Body = &onceCloseReadCloser{ReadCloser: current.Body}
		if httpFailure {
			body, err := readAICodeJSONResponse(ctx, current.Body)
			_ = current.Body.Close()
			if err != nil {
				return err
			}
			return emit(aicodeErrorPayload(body, current.StatusCode))
		}
		mediaType, _, _ := mime.ParseMediaType(current.Header.Get("Content-Type"))
		legIsSSE := mediaType == "text/event-stream"
		leg := aicodeResponseLeg{usage: ojson.NewDocString("{}")}
		var observedPayload bool
		consume := func(raw []byte) error {
			if bytes.Equal(raw, sseDoneMarker) {
				leg.stop = true
				return nil
			}
			payload := normalizeAICodeResponse(raw)
			if isAntigravityErrorPayload(payload) {
				leg.stop = true
				leg.failed = true
				if legIsSSE && retryUnauthorized != nil && !retriedUnauthorized && !observedPayload &&
					aicodeRefreshableUnauthorized(payload) {
					unauthorized = payload
					return nil
				}
				return emit(payload)
			}
			observedPayload = true
			doc := ojson.NewDoc(payload)
			if !doc.Get("response").IsObject() {
				return errors.New("invalid Antigravity AICode response")
			}
			seenInFrame := false
			for position, candidate := range doc.Get("response.candidates").Array() {
				if !candidate.IsObject() {
					continue
				}
				index := int64(position)
				if explicit := candidate.Get("index"); explicit.Type == ojson.Number {
					index = explicit.Int()
				}
				if !seenCandidate {
					firstCandidateIndex = index
					seenCandidate = true
				}
				multipleCandidates = multipleCandidates || seenInFrame || index != firstCandidateIndex
				seenInFrame = true
				path := "response.candidates." + strconv.Itoa(position) + "."
				_, terminal := cliproxycommon.AntigravityCandidateTerminalFinishReason(candidate)
				if candidate.Get("continuationToken").Exists() || candidate.Get("continuation_token").Exists() {
					if token := strings.TrimSpace(aicodeResponseField(candidate, "continuationToken", "continuation_token").Str); token != "" {
						leg.token = strings.Clone(token)
					}
					if err := removeAICodeCandidateFields(doc, path, "continuationToken", "continuation_token"); err != nil {
						return err
					}
				}
				reason := aicodeResponseField(candidate, "finishReason", "finish_reason")
				if terminal {
					leg.terminal = true
				} else if reason.Exists() {
					if strings.EqualFold(strings.TrimSpace(reason.Str), "CONTINUATION") {
						leg.continuation = true
					}
					if err := removeAICodeCandidateFields(doc, path, "finishReason", "finish_reason"); err != nil {
						return err
					}
				}
			}
			if multipleCandidates && (segment > 1 || leg.continuation || leg.token != "") {
				return errors.New("antigravity does not support continuation with multiple candidates")
			}
			if reason := doc.Get("response.promptFeedback.blockReason").Str; reason != "" && reason != "BLOCKED_REASON_UNSPECIFIED" {
				leg.terminal = true
			}
			if usage := aicodeResponseField(doc.Get("response"), "usageMetadata", "usage_metadata"); usage.IsObject() {
				mergeAICodeUsageFrame(leg.usage, usage)
				_ = doc.SetRawBytes("response.usageMetadata", mergeAICodeResponseUsage(priorUsage, leg.usage.Bytes()))
				_ = doc.Delete("response.usage_metadata")
			}
			return emit(doc.Bytes())
		}
		err = readAICodeResponseLeg(ctx, current.Body, legIsSSE, consume, func() bool { return leg.stop })
		_ = current.Body.Close()
		if err != nil {
			return err
		}
		if unauthorized != nil {
			retryRequest = current.Request
			continue
		}
		if !leg.continuation || leg.terminal || leg.failed {
			if (segment > 1 || legIsSSE) && !leg.terminal && !leg.failed {
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		if leg.token == "" {
			return errors.New("antigravity returned CONTINUATION without continuationToken")
		}
		if leg.usage.Len() > 2 {
			priorUsage = mergeAICodeResponseUsage(priorUsage, leg.usage.Bytes())
		}
		if segment == maxAICodeResponseLegs {
			doc := ojson.NewDocString(`{"response":{"candidates":[{"finishReason":"MAX_TOKENS"}]}}`)
			if len(priorUsage) > 0 {
				_ = doc.SetRawBytes("response.usageMetadata", priorUsage)
			}
			return emit(doc.Bytes())
		}
		nextToken = leg.token
		segment++
	}
}

/**
 * @brief 限制续传重试到令牌失效，避免对策略或账号拒绝重复请求。
 * @param payload 已规范化为 Google RPC 信封的流内错误。
 * @return 标准 401 且结构化详情仅指向令牌失效时为 true；没有 ErrorInfo 的普通 401 也允许刷新。
 */
func aicodeRefreshableUnauthorized(payload []byte) bool {
	if classifySSEErrorStatus(payload) != http.StatusUnauthorized || gjson.GetBytes(payload, "error.status").Str != "UNAUTHENTICATED" {
		return false
	}
	for _, detail := range gjson.GetBytes(payload, "error.details").Array() {
		if detail.Get("@type").Str != "type.googleapis.com/google.rpc.ErrorInfo" {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(detail.Get("reason").Str)) {
		case "", "ACCESS_TOKEN_EXPIRED", "ACCESS_TOKEN_INVALID":
		default:
			return false
		}
	}
	return true
}

/**
 * @brief 从转发的候选项里移除续传控制字段的全部序列化值。
 * @param doc 待转发信封。
 * @param prefix 候选项路径。
 * @param fields 需要移除的字段及别名。
 * @return 改写 JSON 失败时返回错误。
 */
func removeAICodeCandidateFields(doc *ojson.Doc, prefix string, fields ...string) error {
	for _, field := range fields {
		path := prefix + field
		for doc.Get(path).Exists() {
			if err := doc.Delete(path); err != nil {
				return err
			}
		}
	}
	return nil
}

/**
 * @brief 读取一个 JSON 或 SSE 上游段。
 * @param ctx 请求上下文，用于取消正在阻塞的读取。
 * @param raw 上游响应体。
 * @param streaming 上游是否使用 SSE 媒体类型。
 * @param consume 同步处理解析后的载荷。
 * @param stopped 报告逻辑终止帧是否已交付。
 * @return 上游读取或消费错误。
 */
func readAICodeResponseLeg(ctx context.Context, raw io.ReadCloser, streaming bool, consume func([]byte) error, stopped func() bool) error {
	if streaming {
		return streamTransformSSEEventsUntil(ctx, terminateAntigravitySSE(raw), discardHTTPResponseWriter{}, nil, func(event []byte) ([][]byte, error) {
			payload := antigravityEventPayload(event)
			if len(payload) == 0 {
				return nil, nil
			}
			return nil, consume(payload)
		}, stopped)
	}

	body, err := readAICodeJSONResponse(ctx, raw)
	if err != nil {
		return err
	}
	return consume(body)
}

/**
 * @brief 按代理响应体上限读取单个 JSON 回包。
 * @param ctx 请求上下文，用于取消正在阻塞的读取。
 * @param raw 上游响应体。
 * @return 响应原文。
 * @return 超出上限或读取失败时的错误。
 */
func readAICodeJSONResponse(ctx context.Context, raw io.ReadCloser) ([]byte, error) {
	stop := closeReaderOnContextCancel(ctx, raw)
	defer stop()
	data, err := io.ReadAll(io.LimitReader(raw, config.DefaultMaxBodyBytes+1))
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	if len(data) > config.DefaultMaxBodyBytes {
		return nil, errors.New("antigravity response exceeds output limit")
	}
	return data, err
}

/**
 * @brief 取得 AICode ProtoJSON 字段，非 null 的驼峰字段优先。
 * @param parent 含有该字段的对象。
 * @param camel 驼峰字段名。
 * @param snake 蛇形字段名。
 * @return 字段的原始 JSON 值。
 */
func aicodeResponseField(parent ojson.Result, camel, snake string) ojson.Result {
	if value := parent.Get(camel); value.Exists() && value.Type != ojson.Null {
		return value
	}
	return parent.Get(snake)
}

/**
 * @brief 将 flat AICode GenerateContent 载荷包进 Antigravity 的 response 字段。
 * @param raw 上游单个 JSON 载荷。
 * @return 规范化信封或业务错误。载荷不是合法的 JSON 时返回 nil。
 */
func normalizeAICodeResponse(raw []byte) []byte {
	if !ojson.ValidBytes(raw) {
		return nil
	}
	root := ojson.ParseBytes(raw)
	if _, ok := firstAntigravityRPCError(raw); ok {
		return aicodeErrorPayload(raw, 0)
	}
	if root.Get("response").IsObject() || !root.IsObject() {
		return raw
	}
	doc := ojson.NewDocString("{}")
	response := ojson.NewDocString("{}")
	credits := aicodeResponseField(root, "creditUsageMetadata", "credit_usage_metadata")
	hasResponse := false
	for _, names := range [][2]string{
		{"candidates", "candidates"},
		{"promptFeedback", "prompt_feedback"},
		{"usageMetadata", "usage_metadata"},
		{"modelVersion", "model_version"},
		{"responseId", "response_id"},
	} {
		if value := aicodeResponseField(root, names[0], names[1]); value.Exists() {
			_ = response.SetRaw(names[0], value.Raw)
			hasResponse = true
		}
	}
	if !hasResponse && !credits.IsObject() {
		return raw
	}
	for i, candidate := range response.Get("candidates").Array() {
		path := fmt.Sprintf("candidates.%d.", i)
		normalizeAICodeResponseEnum(response, path+"finishReason", path+"finish_reason", candidate,
			[]string{"FINISH_REASON_UNSPECIFIED", "STOP", "MAX_TOKENS", "SAFETY", "RECITATION", "OTHER",
				"BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "MALFORMED_FUNCTION_CALL", "IMAGE_SAFETY",
				"IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION", "IMAGE_OTHER", "UNEXPECTED_TOOL_CALL", "NO_IMAGE"})
		normalizeAICodeSafetyRatings(response, path, candidate)
	}
	if prompt := response.Get("promptFeedback"); prompt.IsObject() {
		normalizeAICodeResponseEnum(response, "promptFeedback.blockReason", "promptFeedback.block_reason", prompt,
			[]string{"BLOCKED_REASON_UNSPECIFIED", "SAFETY", "OTHER", "BLOCKLIST", "PROHIBITED_CONTENT", "IMAGE_SAFETY"})
		normalizeAICodeSafetyRatings(response, "promptFeedback.", prompt)
	}
	_ = doc.SetRawBytes("response", response.Bytes())
	for _, names := range [][2]string{{"consumedCredits", "consumed_credits"}, {"remainingCredits", "remaining_credits"}} {
		if value := aicodeResponseField(credits, names[0], names[1]); value.Exists() && value.Type != ojson.Null {
			_ = doc.SetRaw(names[0], value.Raw)
		}
	}
	for _, field := range []string{"traceId", "metadata"} {
		if value := root.Get(field); value.Exists() && value.Type != ojson.Null {
			_ = doc.SetRaw(field, value.Raw)
		}
	}
	return doc.Bytes()
}

/**
 * @brief 将 AICode 数字枚举写为 Gemini 转换器识别的名称。
 * @param doc 待修改信封。
 * @param camel 枚举的规范路径。
 * @param snake 旧别名完整路径。
 * @param parent 枚举所在对象。
 * @param names 该枚举由编号索引的名称，未知编号使用第零项。
 */
func normalizeAICodeResponseEnum(doc *ojson.Doc, camel, snake string, parent ojson.Result, names []string) {
	field := camel[strings.LastIndexByte(camel, '.')+1:]
	snakeField := snake[strings.LastIndexByte(snake, '.')+1:]
	value := aicodeResponseField(parent, field, snakeField)
	if !value.Exists() {
		return
	}
	_ = doc.Delete(snake)
	var number float64
	if value.Type == ojson.Number {
		number = value.Float()
	} else {
		stringInt, err := strconv.Atoi(strings.TrimSpace(value.Str))
		if err != nil {
			_ = doc.SetRaw(camel, value.Raw)
			return
		}
		number = float64(stringInt)
	}
	if number < 0 || number >= float64(len(names)) || number != float64(int(number)) {
		_ = doc.Set(camel, names[0])
	} else {
		_ = doc.Set(camel, names[int(number)])
	}
}

/**
 * @brief 映射 AICode 的数字 HarmCategory，同时保留未知值。
 * @param doc 待修改信封。
 * @param prefix 评分数组所在对象的路径前缀。
 * @param parent 含有评分数组的对象。
 */
func normalizeAICodeSafetyRatings(doc *ojson.Doc, prefix string, parent ojson.Result) {
	ratings := aicodeResponseField(parent, "safetyRatings", "safety_ratings")
	if !ratings.IsArray() {
		return
	}
	path := prefix + "safetyRatings"
	_ = doc.SetRaw(path, ratings.Raw)
	_ = doc.Delete(prefix + "safety_ratings")
	for i, rating := range ratings.Array() {
		var name string
		switch rating.Get("category").String() {
		case "0":
			name = "HARM_CATEGORY_UNSPECIFIED"
		case "7":
			name = "HARM_CATEGORY_HARASSMENT"
		case "8":
			name = "HARM_CATEGORY_HATE_SPEECH"
		case "9":
			name = "HARM_CATEGORY_SEXUALLY_EXPLICIT"
		case "10":
			name = "HARM_CATEGORY_DANGEROUS_CONTENT"
		}
		if name != "" {
			_ = doc.Set(fmt.Sprintf("%s.%d.category", path, i), name)
		}
	}
}

/**
 * @brief 将 AICode 段内 RPC 错误写成 Antigravity 已有错误处理支持的 shape。
 * @param raw 错误帧或续传段的非 2xx 正文。
 * @param httpStatus 实际 HTTP 错误码，段内错误传 0。
 * @return 带 HTTP code、RPC status 及原始错误详情的 JSON 对象。
 */
func aicodeErrorPayload(raw []byte, httpStatus int) []byte {
	detail, found := firstAntigravityRPCError(raw)
	doc := ojson.NewDocString(`{"error":{}}`)
	if found {
		_ = doc.SetRaw("error", detail.Raw)
	} else {
		_ = doc.Set("error.message", http.StatusText(httpStatus))
	}
	code := int(detail.Get("code").Int())
	status := strings.ToUpper(strings.TrimSpace(detail.Get("status").Str))
	if httpStatus == 0 {
		httpStatus = aicodeRPCToHTTP(code, status)
	}
	if status == "" {
		status = geminiRPCStatus(httpStatus)
	}
	_ = doc.Set("error.code", httpStatus)
	_ = doc.Set("error.status", status)
	return doc.Bytes()
}

/**
 * @brief 取得分段生成返回的首个 RPC 错误。
 * @param raw 上游 JSON 载荷。
 * @return 原始错误对象。
 * @return 存在错误信封时为 true。
 */
func firstAntigravityRPCError(raw []byte) (gjson.Result, bool) {
	for failure := range antigravityauth.RPCErrorObjects(raw) {
		return failure, true
	}
	return gjson.Result{}, false
}

/**
 * @brief 将 Google RPC 的数字或名字映射为对应 HTTP 状态。
 * @param code 来自上游的整数错误码。
 * @param status 来自上游的状态名字。
 * @return 可用于错误分类的 HTTP 状态，未知值为 502。
 */
func aicodeRPCToHTTP(code int, status string) int {
	if code >= 400 && code < 600 {
		return code
	}
	httpCodes := [...]int{502, 499, 500, 400, 504, 404, 409, 403, 429, 400, 409, 400, 501, 500, 503, 500, 401}
	names := [...]string{"", "CANCELLED", "UNKNOWN", "INVALID_ARGUMENT", "DEADLINE_EXCEEDED", "NOT_FOUND", "ALREADY_EXISTS", "PERMISSION_DENIED", "RESOURCE_EXHAUSTED", "FAILED_PRECONDITION", "ABORTED", "OUT_OF_RANGE", "UNIMPLEMENTED", "INTERNAL", "UNAVAILABLE", "DATA_LOSS", "UNAUTHENTICATED"}
	if code > 0 && code < len(httpCodes) {
		return httpCodes[code]
	}
	for i := 1; i < len(names); i++ {
		if names[i] == status {
			return httpCodes[i]
		}
	}
	return http.StatusBadGateway
}

/**
 * @brief 按原生 Gemini 字段名保存每个段内最新出现的用量值。
 */
var aicodeUsageCountFields = [][2]string{
	{"promptTokenCount", "prompt_token_count"}, {"cachedContentTokenCount", "cached_content_token_count"},
	{"toolUsePromptTokenCount", "tool_use_prompt_token_count"}, {"candidatesTokenCount", "candidates_token_count"},
	{"thoughtsTokenCount", "thoughts_token_count"}, {"totalTokenCount", "total_token_count"},
}

/**
 * @brief 计量数组的原生字段及 ProtoJSON 别名。
 */
var aicodeUsageDetailFields = [][2]string{
	{"promptTokensDetails", "prompt_tokens_details"}, {"cacheTokensDetails", "cache_tokens_details"},
	{"cachedContentTokenDetails", "cached_content_token_details"}, {"toolUsePromptTokensDetails", "tool_use_prompt_tokens_details"},
	{"candidatesTokensDetails", "candidates_tokens_details"},
}

/**
 * @brief 合并同一段的累计计量帧，忽略缺失值和 null。
 * @param dst 当前段的计量累积对象。
 * @param frame 新计量帧；显式零值覆盖旧值。
 */
func mergeAICodeUsageFrame(dst *ojson.Doc, frame ojson.Result) {
	frame.ForEach(func(k, v ojson.Result) bool {
		if v.Type != ojson.Null {
			_ = dst.SetRaw(ojson.Escape(k.Str), v.Raw)
		}
		return true
	})
	for _, names := range aicodeUsageCountFields {
		if value := aicodeResponseField(frame, names[0], names[1]); value.Type != ojson.Null {
			_ = dst.Set(names[0], value.Int())
		}
		_ = dst.Delete(names[1])
	}
	for _, names := range aicodeUsageDetailFields {
		if value := aicodeResponseField(frame, names[0], names[1]); value.IsArray() {
			_ = dst.SetRaw(names[0], value.Raw)
		}
		_ = dst.Delete(names[1])
	}
}

/**
 * @brief 合并不同续传段的用量，输入和缓存取最后出现的值，生成和思考求和。
 * @param previous 已结束段的累积计量。
 * @param current 当前段的累积计量。
 * @return 可交给既有 Gemini 计费逻辑的用量对象。
 */
func mergeAICodeResponseUsage(previous, current []byte) []byte {
	if len(previous) == 0 {
		return current
	}
	doc := ojson.NewDocString("{}")
	prior := ojson.ParseBytes(previous)
	latest := ojson.ParseBytes(current)
	for _, usage := range []ojson.Result{prior, latest} {
		usage.ForEach(func(key, value ojson.Result) bool {
			_ = doc.SetRaw(ojson.Escape(key.Str), value.Raw)
			return true
		})
	}
	var total int64
	var hasCounts bool
	for _, names := range aicodeUsageCountFields {
		if names[0] == "totalTokenCount" {
			continue
		}
		old, val := aicodeResponseField(prior, names[0], names[1]), aicodeResponseField(latest, names[0], names[1])
		if val.Type == ojson.Null && old.Type == ojson.Null {
			continue
		}
		var count int64
		if names[0] == "candidatesTokenCount" || names[0] == "thoughtsTokenCount" {
			count = old.Int() + val.Int()
		} else if val.Type != ojson.Null {
			count = val.Int()
		} else {
			count = old.Int()
		}
		_ = doc.Delete(names[1])
		_ = doc.Set(names[0], count)
		if names[0] != "cachedContentTokenCount" {
			total += count
			hasCounts = true
		}
	}
	if hasCounts {
		_ = doc.Set("totalTokenCount", total)
	}
	for _, names := range aicodeUsageDetailFields {
		raw := mergeAICodeUsageModalities(prior.Get(names[0]), latest.Get(names[0]), names[0] == "candidatesTokensDetails")
		if raw != nil {
			_ = doc.SetRawBytes(names[0], raw)
		}
	}
	return doc.Bytes()
}

/**
 * @brief 按模态合并不同续传段的用量，保持第一次出现的顺序。
 * @param previous 先前段的模态明细。
 * @param current 当前段的模态明细。
 * @param sum 生成用量累加，输入或缓存用量取最近出现的值。
 * @return 模态明细；两段都没有已识别的模态时返回 nil。
 */
func mergeAICodeUsageModalities(previous, current ojson.Result, sum bool) []byte {
	var order []string
	counts := make(map[string]int64)
	for _, values := range []ojson.Result{previous, current} {
		for _, value := range values.Array() {
			modality := value.Get("modality").String()
			if modality == "" {
				continue
			}
			count := aicodeResponseField(value, "tokenCount", "token_count")
			before, found := counts[modality]
			if !found {
				order = append(order, modality)
			}
			if sum {
				counts[modality] = before + count.Int()
			} else if !found || count.Type != ojson.Null {
				counts[modality] = count.Int()
			}
		}
	}
	if len(order) == 0 {
		return nil
	}
	doc := ojson.NewDocString("[]")
	for i, modality := range order {
		index := strconv.Itoa(i)
		_ = doc.Set(index+".modality", modality)
		_ = doc.Set(index+".tokenCount", counts[modality])
	}
	return doc.Bytes()
}

/**
 * @brief 将同一逻辑生成的多个 Antigravity 载荷聚合成单个非流回包。
 */
type aicodeUnaryResponse struct {
	payload    *ojson.Doc                         ///< 稀疏信封字段与最新计量。
	candidates map[int64]*openCodeGeminiCandidate ///< 按候选索引聚合的 Gemini Parts。
	order      []int64                            ///< 候选首次出现顺序。
	totalBytes int                                ///< 已累计的载荷体积。
	first      []byte                             ///< 单载荷直接返回，保留完整字段。
}

/**
 * @brief 接收一个规范化的 Antigravity 载荷。
 * @param payload 上游单帧内容或错误。
 * @return 聚合超过原生响应体大小上限时返回错误。
 */
func (r *aicodeUnaryResponse) add(payload []byte) error {
	if len(payload) > config.DefaultMaxBodyBytes-r.totalBytes {
		return errors.New("antigravity response exceeds output limit")
	}
	r.totalBytes += len(payload)
	if r.first == nil || isAntigravityErrorPayload(payload) {
		r.first = payload
		r.payload = nil
		return nil
	}
	if r.payload == nil {
		r.payload = ojson.NewDocString(`{"response":{}}`)
		r.candidates = make(map[int64]*openCodeGeminiCandidate)
		r.append(r.first)
	}
	r.append(payload)
	return nil
}

/**
 * @brief 合并信封和候选字段，按帧顺序追加文本、签名及工具 Parts。
 * @param payload 单个 Antigravity response 信封。
 */
func (r *aicodeUnaryResponse) append(payload []byte) {
	root := gjson.ParseBytes(payload)
	root.ForEach(func(key, value gjson.Result) bool {
		if key.Str != "response" {
			_ = r.payload.SetRaw(ojson.Escape(key.Str), value.Raw)
			return true
		}
		value.ForEach(func(k, v gjson.Result) bool {
			if k.Str == "candidates" {
				for position, item := range v.Array() {
					index := int64(position)
					if explicit := item.Get("index"); explicit.Type == gjson.Number {
						index = explicit.Int()
					}
					candidate := r.candidates[index]
					if candidate == nil {
						candidate = &openCodeGeminiCandidate{values: make(map[string]string)}
						r.candidates[index] = candidate
						r.order = append(r.order, index)
					}
					candidate.add(item)
				}
			} else {
				_ = r.payload.SetRaw("response."+ojson.Escape(k.Str), v.Raw)
			}
			return true
		})
		return true
	})
}

/**
 * @brief 生成可供既有 Antigravity 解包和协议转换的完整 JSON。
 * @return 聚合后的响应或原始错误。
 */
func (r *aicodeUnaryResponse) bytes() []byte {
	if r.payload == nil {
		return r.first
	}
	if len(r.order) > 0 {
		var candidates bytes.Buffer
		candidates.WriteByte('[')
		for i, index := range r.order {
			if i > 0 {
				candidates.WriteByte(',')
			}
			r.candidates[index].renderTo(&candidates)
		}
		candidates.WriteByte(']')
		_ = r.payload.SetRawBytes("response.candidates", candidates.Bytes())
	}
	return r.payload.Bytes()
}
