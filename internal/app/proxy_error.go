package app

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"ccLoad/internal/accioauth"
	"ccLoad/internal/cooldown"
	"ccLoad/internal/model"
	"ccLoad/internal/oauthcost"
	"ccLoad/internal/protocol"
	"ccLoad/internal/util"

	"github.com/tidwall/gjson"
)

// ============================================================================
// 错误处理核心函数
// ============================================================================

const cooldownWriteTimeout = 3 * time.Second

// requestValidationError rejects the caller's request before any upstream call.
// It is returned as 400 and never counts against the channel.
type requestValidationError struct{ message string }

func (e *requestValidationError) Error() string { return e.message }

var cooldownClearChannelFailCount atomic.Uint64
var cooldownClearKeyFailCount atomic.Uint64
var cooldownClearModelFailCount atomic.Uint64

/**
 * @brief 从 Antigravity 非流式成功响应中识别顶层业务错误。
 * @param body 完整 HTTP 响应体。
 * @return 内嵌 HTTP 状态，缺少有效错误码时为 502，没有顶层错误时为 0。
 */
func antigravityInBandHTTPStatus(body []byte) int {
	upstreamError := gjson.GetBytes(body, "error")
	if upstreamError.Type == gjson.Null || !gjson.ValidBytes(body) {
		return 0
	}
	code, ok := jsonIntegerValue(upstreamError.Get("code"))
	if !ok || code < http.StatusBadRequest || code > 599 {
		return http.StatusBadGateway
	}
	return int(code)
}

func cooldownWriteContext(ctx context.Context) (context.Context, context.CancelFunc) {
	// 断开请求取消链，但保留 ctx.Value（例如 trace ID）。
	// 避免客户端取消/首字节超时导致冷却写入或清理被短路，从而出现“坏 Key/渠道反复被打爆”或“冷却未清除”的假象。
	return context.WithTimeout(context.WithoutCancel(ctx), cooldownWriteTimeout)
}

/**
 * @brief 应用冷却决策；ZCode 体验错误先使用套餐规则，避免通用故障分类误冻 Trial。
 * @param ctx 当前请求及延迟冷却上下文。
 * @param cfg 当前渠道配置与错误处理规则。
 * @param in 本次错误及实际模型身份。
 * @return 换 Key、模型、渠道或返回客户端的后续动作。
 * @note 同渠道重试可暂存冷却输入；公共冷却写入断开请求取消链并限时执行，写入后失效相关缓存。
 */
func (s *Server) applyCooldownDecision(
	ctx context.Context,
	cfg *model.Config,
	in cooldown.ErrorInput,
) cooldown.Action {
	if cfg.UsesZAIOAuth() && isZAITrialModel(in.Model) {
		action, _ := s.applyZAITrialCooldown(ctx, cfg, in)
		return action
	}
	cooldownCtx, cancel := cooldownWriteContext(ctx)
	defer cancel()

	in = s.completeCooldownInput(cfg, in)
	if cfg.UsesAccioOAuth() && in.StatusCode == http.StatusTooManyRequests &&
		accioauth.IsQuotaExhaustedMessage(gjson.GetBytes(in.ErrorBody, "error.message").String()) {
		decision := s.cooldownManager.Evaluate(in)
		if decision.Action == cooldown.ActionRetryModel && decision.Until.IsZero() {
			s.startAccioQuotaCooldown(cooldownCtx, cfg, decision.Model)
			return decision.Action
		}
	}
	if cfg.UsesAntigravityOAuth() && in.StatusCode == http.StatusTooManyRequests &&
		!in.ModelCooldownUntil.IsZero() && !in.ModelCooldownUntil.After(time.Now()) {
		decision := s.cooldownManager.Evaluate(in)
		if decision.Action == cooldown.ActionRetryModel && decision.Until.Equal(in.ModelCooldownUntil) {
			// 零秒提示无需写库，避免覆盖同模型已存的较晚截止时间。
			return decision.Action
		}
	}

	return s.applyRouteCooldown(ctx, cooldownCtx, cfg, in)
}

/**
 * @brief 按实际路由动作暂缓或应用已分类准备的冷却输入。
 * @param ctx 当前尝试上下文，用于读取同渠道重试状态。
 * @param writeCtx 冷却写入的上下文，由调用方决定取消和超时边界。
 * @param cfg 本次尝试使用的渠道配置。
 * @param in 已附加渠道检测规则和实际模型范围的错误。
 * @return 换 Key、模型、渠道或返回客户端的后续动作。
 * @note 可重试的渠道或模型故障暂缓写入；故障优先换 Key 时仍立即冷却失败的 Key。
 */
func (s *Server) applyRouteCooldown(ctx, writeCtx context.Context, cfg *model.Config, in cooldown.ErrorInput) cooldown.Action {
	// 同渠道重试期间，可重试故障的冷却先登记不落库，由重试循环在放弃该渠道时统一提交；
	// 换 Key 回退本身就是重试手段，照常冷却当前 Key。
	if pending := pendingSameChannelCooldownsFrom(ctx); pending != nil &&
		(!cfg.RetryOtherKeysOnFailure || !s.cooldownManager.CanFallbackToOtherKey(in)) {
		if action := s.cooldownManager.DecideAction(ctx, in); sameChannelRetryableFailure(action, in) {
			pending.inputs = append(pending.inputs, in)
			return action
		}
	}

	return s.persistChannelCooldown(writeCtx, cfg, in)
}

/**
 * @brief 按渠道的换 Key 策略写入冷却，并使相关缓存失效。
 * @param ctx 调用方分配给冷却写入的上下文。
 * @param cfg 本次请求的渠道配置。
 * @param in 已包含渠道检测规则和模型范围的错误。
 * @return 冷却管理器根据实际资源状态给出的下一步动作。
 */
func (s *Server) persistChannelCooldown(ctx context.Context, cfg *model.Config, in cooldown.ErrorInput) cooldown.Action {
	var action cooldown.Action
	if cfg.RetryOtherKeysOnFailure {
		action = s.cooldownManager.HandleErrorWithKeyFallback(ctx, in)
	} else {
		action = s.cooldownManager.HandleError(ctx, in)
	}

	if action == cooldown.ActionRetryKey || action == cooldown.ActionRetryModel || action == cooldown.ActionRetryChannel {
		s.invalidateChannelRelatedCache(cfg.ID)
	}

	return action
}

/**
 * @brief 无副作用地选择错误后的动作，体验故障使用独立套餐分类。
 * @param ctx 当前请求上下文。
 * @param cfg 当前渠道配置与错误处理规则。
 * @param in 已附加渠道检测规则和实际模型范围的错误。
 * @return 换 Key、模型、渠道或返回客户端的后续动作。
 */
func (s *Server) decideCooldownAction(
	ctx context.Context,
	cfg *model.Config,
	in cooldown.ErrorInput,
) cooldown.Action {
	if cfg.UsesZAIOAuth() && isZAITrialModel(in.Model) {
		return s.evaluateZAITrialCooldown(cfg, in).Action
	}
	return s.cooldownManager.DecideAction(ctx, in)
}

/**
 * @brief 判断已有备用 URL 时是否可以用同一 Key 换 URL，并暂缓写入渠道冷却。
 * @param ctx 当前请求上下文。
 * @param cfg 当前渠道配置，包含优先换 Key 策略。
 * @param in 已附加渠道检测规则和实际模型范围的错误。
 * @return 渠道级错误且不应优先换 Key 时为 true。
 */
func (s *Server) canTryAnotherURL(ctx context.Context, cfg *model.Config, in cooldown.ErrorInput) bool {
	return s.decideCooldownAction(ctx, cfg, in) == cooldown.ActionRetryChannel &&
		(!cfg.RetryOtherKeysOnFailure || !s.cooldownManager.CanFallbackToOtherKey(in))
}

/**
 * @brief 对 Antigravity 容量错误按上游提示或默认 503 策略写入冷却。
 * @param ctx 当前请求上下文。
 * @param cfg 实际出站渠道配置。
 * @param keyIndex 当前 Key 索引。
 * @param actualModel 实际上游模型。
 * @param startedAt 本次尝试开始时间；零值不检查此后是否已恢复。
 * @param res 已确认的容量错误。
 */
func (s *Server) applyAntigravityModelCapacityCooldown(
	ctx context.Context,
	cfg *model.Config,
	keyIndex int,
	actualModel string,
	startedAt time.Time,
	res *fwResult,
) {
	cooldownCtx, cancel := cooldownWriteContext(ctx)
	defer cancel()

	// MODEL_CAPACITY_EXHAUSTED is a provider-defined model failure. Apply the
	// original 503 before converting the client response to 429 so the normal
	// server-error policy starts at two minutes. Bypass channel rules here: this
	// exact error must never cool a Key, URL, or unrelated model.
	in := cooldownInputForModel(httpErrorInput(cfg.ID, keyIndex, res), actualModel)
	in.StartedAt = startedAt
	setAntigravityCapacityRetryHint(&in)
	in.ChannelModels = s.channelModelCooldownKeys(cfg)
	s.cooldownManager.HandleError(cooldownCtx, in)
	s.invalidateChannelRelatedCache(cfg.ID)
}

/**
 * @brief 为 Antigravity 容量错误指定实际上游模型的冷却截止时间。
 * @param in 已识别的容量错误；内嵌错误仅使用正文提示，缺少未来截止时间时保留默认策略。
 */
func setAntigravityCapacityRetryHint(in *cooldown.ErrorInput) {
	headers := in.Headers
	if in.SSEError || in.UpstreamStatusCode >= http.StatusOK && in.UpstreamStatusCode < http.StatusMultipleChoices {
		headers = nil
	}
	now := time.Now()
	until := antigravityRetryAt(in.ErrorBody, headers, now)
	if !until.After(now) {
		return
	}
	// 存储只保留秒，向上取整避免提前恢复。
	if until.Nanosecond() != 0 {
		until = until.Truncate(time.Second).Add(time.Second)
	}
	in.ModelScoped = true
	in.ModelCooldownUntil = until
}

/**
 * @brief 附加渠道规则、启用 Key 数量及上游确认的模型冷却。
 * @param cfg 当前渠道配置。
 * @param in 从本次错误及实际模型构造的输入。
 * @return 补全后的冷却输入。
 */
func (s *Server) completeCooldownInput(cfg *model.Config, in cooldown.ErrorInput) cooldown.ErrorInput {
	if cfg.UsesAntigravityOAuth() && in.ModelCooldownUntil.IsZero() {
		switch {
		case in.StatusCode == http.StatusTooManyRequests:
			if in.SSEError {
				in.Headers = nil
			}
			in.ModelCooldownUntil = antigravityRetryAt(in.ErrorBody, in.Headers, time.Now())
		case isAntigravityModelCapacityExhausted(in.StatusCode, in.ErrorBody):
			setAntigravityCapacityRetryHint(&in)
		}
	}
	if cfg.UsesVertexOAuth() && in.SSEError && in.StatusCode == http.StatusTooManyRequests && in.ModelCooldownUntil.IsZero() {
		now := time.Now()
		if until := antigravityRetryAt(in.ErrorBody, nil, now); until.After(now) {
			in.ModelCooldownUntil = until
		}
	}
	if cfg.UsesQoderOAuth() && in.StatusCode == http.StatusTooManyRequests {
		failure := gjson.GetBytes(in.ErrorBody, "error")
		if failure.Get("code").Str == "insufficient_quota" && failure.Get("message").Str == qoderDisabledQuotaMessage(in.Model) {
			in.ModelScoped = true
			now := time.Now()
			until, ok := util.ParseRetryAfter(in.Headers, now)
			if !ok {
				until = now.Add(30 * time.Minute)
			}
			in.ModelCooldownUntil = until
		}
	}
	if cfg.UsesCodeBuddyOAuth() && (in.StatusCode == http.StatusTooManyRequests || in.StatusCode == http.StatusServiceUnavailable) {
		if matched, until := codeBuddyFailureRecovery(in.ErrorBody, in.Headers, in.StatusCode, time.Now()); matched {
			in.ModelScoped = true
			in.ModelCooldownUntil = until
		}
	}
	in.CooldownDetectionRules, _ = s.effectiveChannelCooldownDetectionRules(cfg.CooldownDetectionRules)
	in.ChannelKeyCount = cfg.KeyCount
	if len(in.ChannelModels) == 0 {
		in.ChannelModels = s.channelModelCooldownKeys(cfg)
	}
	if in.StatusCode == http.StatusTooManyRequests {
		var family string
		switch {
		case cfg.UsesAntigravityOAuth() && !cfg.AntigravityCredits && oauthcost.FamilyMatches(oauthcost.FamilyGemini, in.Model):
			family = antigravityDepletedQuotaFamily(cfg, parseAntigravityLimit(in.ErrorBody), in.Model, in.ModelCooldownUntil, time.Now())
		case !in.SSEError && cfg.UsesCodexOAuth():
			family = codexDepletedQuotaFamily(in.Headers, in.Model)
		case !in.SSEError && cfg.UsesAnthropicOAuth() && oauthcost.FamilyMatches(oauthcost.FamilyFable, in.Model):
			if until := util.AnthropicFableQuotaReset(in.Headers, time.Now()); !until.IsZero() {
				family = oauthcost.FamilyFable
				in.ModelCooldownUntil = until
			}
		}
		if family != "" {
			in.SharedQuotaModels = []string{in.Model}
			for _, name := range in.ChannelModels {
				if name != in.Model && oauthcost.FamilyMatches(family, name) {
					in.SharedQuotaModels = append(in.SharedQuotaModels, name)
				}
			}
			sort.Strings(in.SharedQuotaModels)
		}
	}
	return in
}

func (s *Server) effectiveChannelCooldownDetectionRules(channelRules *model.CooldownDetectionRules) (*model.CooldownDetectionRules, bool) {
	if channelRules == nil || channelRules.IsEmpty() {
		return s.globalCooldownDetectionRules, true
	}
	return channelRules, false
}

func (s *Server) channelModelCooldownKeys(cfg *model.Config) []string {
	if cfg == nil || len(cfg.ModelEntries) == 0 {
		return nil
	}

	seen := make(map[string]struct{}, len(cfg.ModelEntries))
	models := make([]string, 0, len(cfg.ModelEntries))
	for _, upstreamProtocol := range protocol.AllProtocols() {
		for _, entry := range cfg.ModelEntries {
			if entry.Disabled {
				continue
			}
			selected := modelRoutingSelection{logicalModel: model.RoutingModelName(entry.Model), entry: entry}
			modelName := strings.TrimSpace(s.resolveFinalUpstreamModel(cfg, selected, string(upstreamProtocol)))
			if modelName == "" {
				continue
			}
			if _, exists := seen[modelName]; exists {
				continue
			}
			seen[modelName] = struct{}{}
			models = append(models, modelName)
		}
	}
	return models
}

/**
 * @brief 将转发结果转换为冷却输入，保留原始状态及规则匹配结果
 * @param channelID 当前渠道 ID
 * @param keyIndex 当前 Key 索引
 * @param res 转发结果；nil 时生成空错误输入
 * @return 冷却分类所需的错误与规则结果
 */
func httpErrorInput(channelID int64, keyIndex int, res *fwResult) cooldown.ErrorInput {
	if res == nil {
		return httpErrorInputFromParts(channelID, keyIndex, 0, nil, nil)
	}
	in := httpErrorInputFromParts(channelID, keyIndex, res.Status, res.Body, res.Header)
	in.SSEError = len(res.SSEErrorEvent) > 0
	in.ConfiguredDetection = res.ConfiguredDetection
	if res.UpstreamStatus != 0 {
		in.UpstreamStatusCode = res.UpstreamStatus
	}
	return in
}

func httpErrorInputFromParts(
	channelID int64,
	keyIndex int,
	statusCode int,
	body []byte,
	headers map[string][]string,
) cooldown.ErrorInput {
	return cooldown.ErrorInput{
		ChannelID:          channelID,
		KeyIndex:           keyIndex,
		StatusCode:         statusCode,
		UpstreamStatusCode: statusCode,
		ErrorBody:          body,
		IsNetworkError:     false,
		Headers:            headers,
	}
}

func networkErrorInput(channelID int64, keyIndex int, statusCode int) cooldown.ErrorInput {
	return cooldown.ErrorInput{
		ChannelID:      channelID,
		KeyIndex:       keyIndex,
		StatusCode:     statusCode,
		ErrorBody:      nil,
		IsNetworkError: true,
		Headers:        nil,
	}
}

func cooldownInputForModel(in cooldown.ErrorInput, model string) cooldown.ErrorInput {
	in.Model = strings.TrimSpace(model)
	return in
}

func isProtocolEndpointMissing(res *fwResult) bool {
	if res == nil || res.ResponseCommitted {
		return false
	}
	return util.ShouldFallbackProtocol(res.Status, res.Body)
}

func (s *Server) logProxyResult(
	reqCtx *proxyRequestContext,
	cfg *model.Config,
	actualModel string,
	selectedKey string,
	statusCode int,
	duration float64,
	res *fwResult,
	errMsg string,
) {
	s.addProxyLog(reqCtx, buildProxyLogEntry(reqCtx, cfg, actualModel, selectedKey, statusCode, duration, res, errMsg))
}

/**
 * @brief 给当前业务日志分配本次请求尚未记录的非判档扫描耗时。
 * @return 本次分配的纳秒数，尚无扫描或耗时已记录时为零。
 * @note 只在确定写入日志时调用，避免终止回退时丢弃已分配的耗时。
 */
func (reqCtx *proxyRequestContext) takePrivacyMaskNS() int64 {
	if reqCtx.privacySession == nil {
		return 0
	}
	total := reqCtx.privacySession.BusinessMaskDuration().Nanoseconds()
	elapsed := total - reqCtx.privacyLoggedNS
	reqCtx.privacyLoggedNS = total
	return elapsed
}

/**
 * @brief 将本次尚未记录的脱敏耗时随代理日志异步写入。
 * @param reqCtx 当前代理请求或 WS 回合上下文。
 * @param entry 已确定写入的尝试或汇总日志。
 */
func (s *Server) addProxyLog(reqCtx *proxyRequestContext, entry *model.LogEntry) {
	entry.PrivacyMaskNS = reqCtx.takePrivacyMaskNS()
	s.AddLogAsync(entry)
}

// logCountTokensUpstreamFailure 在服务日志中标出回退本地估算的上游失败；
// 日志表记录由 count_tokens 来源承载，不进入渠道健康度。
func logCountTokensUpstreamFailure(cfg *model.Config, status int, detail string) {
	log.Printf("[WARN] count_tokens 上游失败，回退本地估算: channel=%s(id=%d) status=%d detail=%s",
		cfg.Name, cfg.ID, status, truncateErr(detail))
}

// logProtocolCapabilityFallback 记录一次真实发生的协议能力探测失败。
// 它只改变可观测性，不参与冷却；管理测试等外层统一落日志的调用路径继续跳过。
func (s *Server) logProtocolCapabilityFallback(
	reqCtx *proxyRequestContext,
	cfg *model.Config,
	actualModel string,
	selectedKey string,
	statusCode int,
	duration float64,
	res *fwResult,
	detail string,
) bool {
	if reqCtx == nil || reqCtx.skipProxyLog {
		return false
	}
	message := "protocol capability fallback"
	if detail = strings.TrimSpace(detail); detail != "" {
		message += ": " + detail
	}
	s.logProxyResult(reqCtx, cfg, actualModel, selectedKey, statusCode, duration, res, message)
	return true
}

func buildProxyLogEntry(
	reqCtx *proxyRequestContext,
	cfg *model.Config,
	actualModel string,
	selectedKey string,
	statusCode int,
	duration float64,
	res *fwResult,
	errMsg string,
) *model.LogEntry {
	if res != nil && res.zaiModel != "" {
		actualModel = res.zaiModel
	}
	responseModel := ""
	if res != nil && statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices && res.ResponseModel != "" {
		responseModel = res.ResponseModel
	}
	entry := buildLogEntry(logEntryParams{
		RequestModel:     reqCtx.requestLogModel(),
		ActualModel:      actualModel,
		ResponseModel:    responseModel,
		RequestPath:      reqCtx.requestPath,
		ChannelID:        cfg.ID,
		StatusCode:       statusCode,
		Duration:         duration,
		IsStreaming:      reqCtx.isStreaming,
		APIKeyUsed:       selectedKey,
		AuthTokenID:      reqCtx.tokenID,
		ClientProtocol:   reqCtx.clientProtocol,
		UpstreamProtocol: reqCtx.upstreamProtocol,
		ClientIP:         reqCtx.clientIP,
		BaseURL:          reqCtx.baseURL,
		Result:           res,
		ErrMsg:           errMsg,
		StartTime:        reqCtx.attemptStartTime,
		DebugData:        reqCtx.debugData,
		CostMultiplier:   reqCtx.attemptCostMultiplier,
		ModelPrice:       reqCtx.attemptModelPrice,
		ThinkingEffort:   reqCtx.thinkingEffort,
	})
	if cfg.UsesAntigravityOAuth() && cfg.AntigravityCredits {
		const suffix = " [credits]"
		entry.Message = truncateUTF8(entry.Message, maxProxyLogMessageBytes-len(suffix)) + suffix
	}
	entry.ReasoningDecision = reqCtx.reasoningLogMetadata()
	if reqCtx.privacyMasked.Total() > 0 {
		masked := reqCtx.privacyMasked
		entry.PrivacyMasked = &masked
	}
	if reqCtx.countTokens() {
		entry.LogSource = model.LogSourceCountTokens
		entry.Cost = 0
	}
	return entry
}

func (s *Server) updateTokenStatsForProxy(
	reqCtx *proxyRequestContext,
	outcome model.TokenStatsOutcome,
	duration float64,
	res *fwResult,
	actualModel string,
) {
	requestModel := ""
	requestPath := ""
	if reqCtx != nil {
		requestModel = reqCtx.originalModel
		requestPath = reqCtx.requestPath
	}
	billingModel := resolveProxyBillingModel(requestPath, actualModel, requestModel)
	if res != nil && res.zaiModel != "" {
		billingModel = resolveProxyBillingModel(requestPath, res.zaiModel, requestModel)
	}
	s.updateTokenStatsAsync(reqCtx.tokenHash, reqCtx.attemptCostMultiplier, reqCtx.attemptModelPrice, outcome, duration, reqCtx.isStreaming, res, billingModel, nil)
}

// failureTokenStatsOutcome 499 不计成功/失败次数，与 logs 聚合排除 499 一致。
func failureTokenStatsOutcome(status int) model.TokenStatsOutcome {
	if status == StatusClientClosedRequest {
		return model.TokenStatsCanceled
	}
	return model.TokenStatsFailure
}

// billsPartialUsage 判定失败结果是否仍按已解析的 usage 计费：响应已提交给客户端，
// 说明上游已为这些 token 收费（客户端中途取消、上游断流/超时、提交后的 SSE error、管理员中断）。
// 未提交的失败会切换渠道重试，客户端没拿到内容，不计费。
func billsPartialUsage(res *fwResult) bool {
	return res != nil && res.ResponseCommitted && hasConsumedTokens(res)
}

// billableResult 是日志成本与令牌费用共用的计费口径。
func billableResult(status int, res *fwResult) bool {
	if res == nil {
		return false
	}
	return status >= http.StatusOK && status < http.StatusMultipleChoices || billsPartialUsage(res)
}

// newOperatorAbortResult 构造"未向下游提交响应"时的中断结果：跳过当前渠道，不施加冷却。
// 已提交响应的中断走 handleOperatorAbort（记 599 并停止切换）。
//
// 中断可能发生在 forwardAttempt 之外（凭证刷新、Key/URL 重试等待），这些路径直接返回本结果，
// 不经过 handleOperatorAbort，因此必须在此记 502，否则日志只剩"上一次失败 + 换渠道成功"，
// 无法解释换渠原因。
func (s *Server) newOperatorAbortResult(cfg *model.Config, actualModel, selectedKey string, reqCtx *proxyRequestContext) *proxyResult {
	logged := false
	if reqCtx != nil && !reqCtx.skipProxyLog {
		duration := 0.0
		if !reqCtx.channelStartTime.IsZero() {
			duration = time.Since(reqCtx.channelStartTime).Seconds()
		}
		s.logProxyResult(reqCtx, cfg, actualModel, selectedKey, http.StatusBadGateway, duration, nil, errOperatorAbort.Error())
		logged = true
	}
	return &proxyResult{
		status: http.StatusBadGateway, body: []byte(errOperatorAbort.Error()), channelID: &cfg.ID,
		operatorAborted: true, nextAction: cooldown.ActionRetryChannel, proxyLogWritten: logged,
	}
}

// handleOperatorAbort 只记录本次尝试，不把人工控制转成渠道故障。
func (s *Server) handleOperatorAbort(cfg *model.Config, actualModel, selectedKey string, res *fwResult, duration float64, reqCtx *proxyRequestContext) *proxyResult {
	committed := res != nil && res.ResponseCommitted
	status, action := http.StatusBadGateway, cooldown.ActionRetryChannel
	if committed {
		status, action = util.StatusStreamIncomplete, cooldown.ActionReturnClient
	}
	if !reqCtx.skipProxyLog {
		s.logProxyResult(reqCtx, cfg, actualModel, selectedKey, status, duration, res, errOperatorAbort.Error())
	}
	if res != nil && hasConsumedTokens(res) {
		s.updateTokenStatsForProxy(reqCtx, model.TokenStatsFailure, duration, res, actualModel)
	}
	return &proxyResult{
		status: status, body: []byte(errOperatorAbort.Error()), channelID: &cfg.ID,
		// succeeded 表示"响应已提交给下游，不要再写第二份"，而非请求成功。
		duration: duration, succeeded: committed, nextAction: action,
		operatorAborted: true, proxyLogWritten: !reqCtx.skipProxyLog,
	}
}

/**
 * @brief 记录转发错误及已提交用量，按错误分类决定重试与冷却
 * @param ctx 请求上下文
 * @param cfg 当前渠道
 * @param keyIndex 当前 Key 索引
 * @param actualModel 实际上游模型
 * @param selectedKey 当前凭证
 * @param _ 保留的令牌 ID 参数
 * @param _ 保留的客户端 IP 参数
 * @param duration 本次尝试耗时，单位秒
 * @param err 转发错误；提示词过滤由客户端错误分支直接返回
 * @param res 失败前的响应和用量；未取得响应时为 nil
 * @param reqCtx 当前代理请求状态
 * @param deferChannelCooldown 是否延迟渠道冷却
 * @return 已记录的失败结果；过滤错误已写入流时标记为已响应
 * @return 下一次重试或返回客户端的动作
 */
func (s *Server) handleNetworkError(
	ctx context.Context,
	cfg *model.Config,
	keyIndex int,
	actualModel string, // [INFO] 重定向后的实际模型名称
	selectedKey string,
	_ int64, // authTokenID: API令牌ID（用于日志记录，2025-12新增，当前未使用）
	_ string, // clientIP: 客户端IP（用于日志记录，2025-12新增，当前未使用）
	duration float64,
	err error,
	res *fwResult, // [FIX] 流式响应中途取消时，res 包含已解析的 token 统计
	reqCtx *proxyRequestContext, // [FIX] 用于获取 tokenHash 和 isStreaming
	deferChannelCooldown bool,
) (*proxyResult, cooldown.Action) {
	statusCode, _, shouldRetry := util.ClassifyError(err)

	// 记录日志：requestModel=原始请求模型，actualModel=实际转发模型
	// Duration 使用「当前渠道开始到现在」的累计耗时：覆盖渠道内多 Key/多 URL 的累计等待时间，
	// 但不跨越渠道边界，避免把先前渠道耗时算到本渠道日志上。
	message := err.Error()
	s.logProxyResult(reqCtx, cfg, actualModel, selectedKey, statusCode, time.Since(reqCtx.channelStartTime).Seconds(), res, message)

	clientCanceled := errors.Is(err, context.Canceled)
	if clientCanceled {
		message = context.Canceled.Error() // 流时序仅用于日志。
	}
	failure := &proxyResult{
		status:           statusCode,
		body:             []byte(message),
		channelID:        &cfg.ID,
		duration:         duration,
		succeeded:        false,
		isClientCanceled: clientCanceled,
		proxyLogWritten:  true,
	}
	if errors.Is(err, util.ErrUpstreamPromptBlocked) && res != nil && res.ResponseCommitted {
		failure.succeeded = true
	}

	// 流式响应中途失败（用户按 Esc 为 499、上游断连为 5xx）时上游已按 token 收费：
	// 已提交的部分 usage 照常计费，499 只是不计失败次数。
	if res != nil && !reqCtx.countTokens() && hasConsumedTokens(res) {
		s.updateTokenStatsForProxy(reqCtx, failureTokenStatsOutcome(statusCode), duration, res, actualModel)
	}
	if reqCtx.countTokens() && !failure.isClientCanceled {
		logCountTokensUpstreamFailure(cfg, statusCode, err.Error())
		failure.nextAction = cooldown.ActionRetryChannel
		return failure, cooldown.ActionRetryChannel
	}

	if !shouldRetry {
		failure.nextAction = cooldown.ActionReturnClient
		return failure, cooldown.ActionReturnClient
	}
	failure.isNetworkError = true
	input := cooldownInputForModel(networkErrorInput(cfg.ID, keyIndex, statusCode), actualModel)
	if cfg.UsesZAIOAuth() && res != nil && res.zaiTrial {
		input.Model = zaiTrialModelKey(actualModel)
		failure.zaiTrial = true
	}
	input.ModelScoped = util.IsModelScopedNetworkError(err)
	if deferChannelCooldown && s.canTryAnotherURL(ctx, cfg, s.completeCooldownInput(cfg, input)) {
		failure.nextAction = cooldown.ActionRetryChannel
		return failure, cooldown.ActionRetryChannel
	}

	action := s.applyCooldownDecision(ctx, cfg, input)
	failure.nextAction = action
	return failure, action
}

// hasConsumedTokens 检查响应是否包含已消耗的 token 统计
// 用于判断是否需要在错误场景下记录 token 统计
func hasConsumedTokens(res *fwResult) bool {
	if res == nil {
		return false
	}
	return res.InputTokens > 0 || res.OutputTokens > 0 ||
		res.CacheReadInputTokens > 0 || res.CacheCreationInputTokens > 0
}

type tokenStatsUpdate struct {
	tokenHash           string
	completedAt         time.Time
	outcome             model.TokenStatsOutcome
	duration            float64
	isStreaming         bool
	firstByteTime       float64
	promptTokens        int64
	completionTokens    int64
	reasoningTokens     int64 ///< 输出中的推理 Token，决定输出速度是否扣除首字
	cacheReadTokens     int64
	cacheCreationTokens int64
	costUSD             float64 // 标准成本
	costMultiplier      float64 // 渠道倍率（0=免费，<0 视为 1）
}

func (s *Server) tokenStatsWorker() {
	defer s.wg.Done()

	if s.tokenStatsCh == nil {
		return
	}

	for {
		select {
		case <-s.shutdownCh:
			s.drainTokenStats()
			return
		case upd := <-s.tokenStatsCh:
			s.applyTokenStatsUpdate(upd)
		}
	}
}

func (s *Server) drainTokenStats() {
	for {
		select {
		case upd := <-s.tokenStatsCh:
			s.applyTokenStatsUpdate(upd)
		default:
			return
		}
	}
}

func (s *Server) applyTokenStatsUpdate(upd tokenStatsUpdate) {
	updateCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// 计算倍率后成本，用于内存限额与 auth_tokens.effective_cost_usd。
	multiplier := upd.costMultiplier
	if multiplier < 0 {
		multiplier = 1
	}
	// multiplier == 0 时成本为 0（免费渠道）
	effectiveCostUSD := upd.costUSD * multiplier

	// 内存缓存是费用限额的实时权威来源。DB 落盘失败不能让限额 fail-open。
	if upd.costUSD > 0 {
		s.authService.AddCostToCache(upd.tokenHash, util.USDToMicroUSD(effectiveCostUSD), upd.completedAt)
	}

	if err := s.store.UpdateTokenStats(updateCtx, upd.tokenHash, upd.outcome, upd.duration, upd.isStreaming, upd.firstByteTime, upd.promptTokens, upd.completionTokens, upd.reasoningTokens, upd.cacheReadTokens, upd.cacheCreationTokens, upd.costUSD, effectiveCostUSD, upd.completedAt); err != nil {
		// Token 被删除是正常的并发场景（请求进行中 token 被删除），静默忽略
		if strings.Contains(err.Error(), "token not found") {
			return
		}
		log.Printf("[ERROR] 更新令牌统计失败 hash=%s: %v", upd.tokenHash, err)
		return
	}
}

/**
 * @brief 根据请求结果异步累计令牌用量、请求统计和费用。
 * @param tokenHash 令牌哈希；空字符串不累计。
 * @param costMultiplier 渠道成本倍率；0 为免费，负数按 1。
 * @param modelPrice 渠道价格覆盖；nil 时用全局或系统目录。
 * @param outcome 成功、失败或取消。
 * @param duration 请求耗时（秒）。
 * @param isStreaming 是否流式请求。
 * @param res 含真实用量及首字节耗时的转发结果；nil 时无消费。
 * @param actualModel 用于计费与诊断的模型。
 * @param loggedCost 本次日志采用的标准成本；nil 时按转发结果计算。
 * @note 关停期间同步落库；计费请求排队保留有限等待时间。
 */
func (s *Server) updateTokenStatsAsync(tokenHash string, costMultiplier float64, modelPrice *util.CustomModelPrice, outcome model.TokenStatsOutcome, duration float64, isStreaming bool, res *fwResult, actualModel string, loggedCost *float64) {
	if tokenHash == "" || s.tokenStatsCh == nil {
		return
	}
	billed := res != nil && (outcome == model.TokenStatsSuccess || billsPartialUsage(res))
	if outcome == model.TokenStatsCanceled && !billed {
		return // 取消不动任何计数器，没有可计费用量就无事可记
	}
	completedAt := time.Now()

	var promptTokens, completionTokens, reasoningTokens, cacheReadTokens, cacheCreationTokens int64
	var costUSD float64
	var firstByteTime float64

	if res != nil {
		firstByteTime = res.FirstByteTime
	}
	if billed {
		promptTokens = int64(res.InputTokens)
		completionTokens = int64(res.OutputTokens)
		reasoningTokens = int64(res.ReasoningTokens)
		cacheReadTokens = int64(res.CacheReadInputTokens)
		cacheCreationTokens = int64(res.CacheCreationInputTokens)
		if loggedCost != nil {
			costUSD = *loggedCost
		} else {
			costUSD = computeRequestCostWithPrice(actualModel, res.ServiceTier, modelPrice, res)
		}

		// 财务安全检查：费用为0但有token消耗时告警（可能是定价缺失）
		if costUSD == 0.0 && (res.InputTokens > 0 || res.OutputTokens > 0) {
			log.Printf("[WARN] 计费 cost=0 但有 token 消耗（可能定价缺失） model=%s in=%d out=%d cache_r=%d cache_5m=%d cache_1h=%d",
				actualModel, res.InputTokens, res.OutputTokens, res.CacheReadInputTokens, res.Cache5mInputTokens, res.Cache1hInputTokens)
		}
		// 注意：费用缓存更新已移至 applyTokenStatsUpdate，并先于 DB 落盘以避免限额 fail-open。
	}

	upd := tokenStatsUpdate{
		tokenHash:           tokenHash,
		completedAt:         completedAt,
		outcome:             outcome,
		duration:            duration,
		isStreaming:         isStreaming,
		firstByteTime:       firstByteTime,
		promptTokens:        promptTokens,
		completionTokens:    completionTokens,
		reasoningTokens:     reasoningTokens,
		cacheReadTokens:     cacheReadTokens,
		cacheCreationTokens: cacheCreationTokens,
		costUSD:             costUSD,
		costMultiplier:      costMultiplier,
	}

	// ✅ shutdown期间仍需保证在途请求的计费/用量落库：
	// - 这时 worker 可能正在退出/队列可能不再被消费
	// - 直接同步写入可避免“优雅关闭=静默丢账单”的时序窗口
	if s.isShuttingDown.Load() {
		s.applyTokenStatsUpdate(upd)
		return
	}

	// 优先级策略：计费请求必须记录，不计费的失败请求可丢弃
	if billed {
		// 计费数据：带超时的阻塞发送（避免计费数据丢失）
		timer := time.NewTimer(100 * time.Millisecond)
		defer timer.Stop()

		select {
		case s.tokenStatsCh <- upd:
			// 成功发送
		case <-timer.C:
			// 超时后降级为非阻塞（避免卡住请求）
			select {
			case s.tokenStatsCh <- upd:
			default:
				count := s.tokenStatsDropCount.Add(1)
				log.Printf("[ERROR] 计费统计队列持续饱和，计费请求统计被迫丢弃 (累计: %d)", count)
			}
		}
	} else {
		// 非计费数据：非阻塞发送，队列满时直接丢弃
		select {
		case s.tokenStatsCh <- upd:
		default:
			count := s.tokenStatsDropCount.Add(1)
			if count%100 == 1 {
				log.Printf("[WARN]  Token统计队列已满，失败请求统计被丢弃 (累计: %d)", count)
			}
		}
	}
}

/**
 * @brief 清除成功渠道、实际使用的 Key 和模型各自的冷却及退避历史。
 * @param ctx 冷却清理的上下文，由调用方决定取消和超时边界。
 * @param cfg 实际成功渠道。
 * @param keyIndex 实际成功的 Key 索引；NoKeyIndex 表示只有渠道凭证。
 * @param actualModel 实际成功的上游模型；为空时没有模型冷却需要清理。
 * @param startedAt 成功请求的开始时间；更早发出的请求不能再按旧结果重新冷却这些资源。
 * @note 清除失败按各自计数记录，相关缓存始终失效。
 */
func (s *Server) clearSuccessfulRouteCooldowns(ctx context.Context, cfg *model.Config, keyIndex int, actualModel string, startedAt time.Time) {
	if err := s.cooldownManager.ClearChannelCooldown(ctx, cfg.ID, startedAt); err != nil {
		count := cooldownClearChannelFailCount.Add(1)
		if count%100 == 1 {
			log.Printf("[WARN] ClearChannelCooldown 失败 (累计: %d): channel_id=%d err=%v", count, cfg.ID, err)
		}
	}
	if keyIndex != cooldown.NoKeyIndex {
		if err := s.cooldownManager.ClearKeyCooldown(ctx, cfg.ID, keyIndex, startedAt); err != nil {
			count := cooldownClearKeyFailCount.Add(1)
			if count%100 == 1 {
				log.Printf("[WARN] ClearKeyCooldown 失败 (累计: %d): channel_id=%d key_index=%d err=%v", count, cfg.ID, keyIndex, err)
			}
		}
	}
	if actualModel != "" {
		if err := s.cooldownManager.ClearModelCooldown(ctx, cfg.ID, actualModel, startedAt); err != nil {
			count := cooldownClearModelFailCount.Add(1)
			if count%100 == 1 {
				log.Printf("[WARN] ClearModelCooldown 失败 (累计: %d): channel_id=%d model=%s err=%v",
					count, cfg.ID, actualModel, err)
			}
		}
	}
	s.invalidateChannelRelatedCache(cfg.ID)
}

/**
 * @brief 记录代理成功结果、计费用量并清除对应渠道冷却。
 * @param ctx 当前请求上下文。
 * @param cfg 实际成功渠道。
 * @param keyIndex 实际使用的 Key 索引。
 * @param actualModel 实际上游模型。
 * @param selectedKey 实际使用的凭证。
 * @param res 成功响应及用量。
 * @param duration 本次尝试耗时，单位秒。
 * @param reqCtx 当前代理请求状态。
 * @return 已记账的成功结果。
 * @return 返回客户端的动作。
 * @note Trial 成功不清除付费冷却；冷却写入断开请求取消链并限时执行。
 */
func (s *Server) handleProxySuccess(
	ctx context.Context,
	cfg *model.Config,
	keyIndex int,
	actualModel string,
	selectedKey string,
	res *fwResult,
	duration float64,
	reqCtx *proxyRequestContext,
) (*proxyResult, cooldown.Action) {
	cooldownCtx, cancel := cooldownWriteContext(ctx)
	defer cancel()

	if cfg.UsesZAIOAuth() && res.zaiTrial && !reqCtx.countTokens() {
		s.recoverZAITrialCooldown(cooldownCtx, cfg, actualModel, res.zaiTrialStarted)
	}
	if !cfg.AntigravityCredits && !reqCtx.countTokens() && (!cfg.UsesZAIOAuth() || !res.zaiTrial) {
		s.clearSuccessfulRouteCooldowns(cooldownCtx, cfg, keyIndex, actualModel, reqCtx.attemptStartTime)
	}
	if cfg.SameChannelRetries > 0 {
		s.sameChannelFailures.reset(sameChannelFailureKey{channelID: cfg.ID, model: actualModel})
	}
	if !cfg.AntigravityCredits && s.antigravityCredentials.standardQuotaUntil(cfg, actualModel).After(time.Now()) {
		s.antigravityCredentials.updateQuotaState(ctx, cfg, []string{actualModel}, time.Time{}, false)
	}

	if cfg.RetryOtherKeysOnFailure && reqCtx.routingSession != nil {
		reqCtx.routingSession.rememberPreferredChannel(cfg.ID)
	}
	s.sessionAffinity.bind(reqCtx.sessionAffinityKey, sessionAffinityTarget{channelID: cfg.ID, keyIndex: keyIndex}, time.Now())

	s.logProxyResult(reqCtx, cfg, actualModel, selectedKey, res.Status, duration, res, "")
	if !reqCtx.countTokens() {
		// 异步更新Token统计
		s.updateTokenStatsForProxy(reqCtx, model.TokenStatsSuccess, duration, res, actualModel)
	}

	return &proxyResult{
		status:           res.Status,
		header:           res.Header,
		channelID:        &cfg.ID,
		duration:         duration,
		firstByteTime:    res.FirstByteTime,
		succeeded:        true,
		nextAction:       cooldown.ActionReturnClient,
		proxyLogWritten:  true,
		responsesTurn:    res.ResponsesTurnResult,
		hasResponsesTurn: res.HasResponsesTurnResult,
	}, cooldown.ActionReturnClient
}

/**
 * @brief 记录已提交响应的流错误与部分用量，并按错误性质冷却或停用账号。
 * @param ctx 请求上下文。
 * @param cfg 实际发送请求使用的渠道及凭证快照。
 * @param keyIndex 当前 Key 索引。
 * @param actualModel 实际上游模型。
 * @param selectedKey 当前凭证。
 * @param res 已提交的上游响应及流错误。
 * @param duration 本次尝试耗时，单位秒。
 * @param reqCtx 当前代理请求状态。
 * @return 标记响应已提交的失败结果，避免重复下发响应。
 * @return 始终返回客户端，不在已提交流上重试。
 * @note TOS 拒绝持久停用账号且不再写冷却；原生 WS 传输故障由目标级 tracker 处理。
 */
func (s *Server) handleStreamingErrorNoRetry(
	ctx context.Context,
	cfg *model.Config,
	keyIndex int,
	actualModel string,
	selectedKey string,
	res *fwResult,
	duration float64,
	reqCtx *proxyRequestContext,
) (*proxyResult, cooldown.Action) {
	tosRejected := s.disableAntigravityTOSCredential(ctx, cfg, res)
	input := cooldownInputForModel(httpErrorInput(cfg.ID, keyIndex, res), actualModel)
	input.StartedAt = reqCtx.attemptStartTime
	if cfg.UsesZAIOAuth() && res.zaiTrial {
		input.Model = zaiTrialModelKey(actualModel)
	}
	// 记录错误日志；已提交的部分 usage 上游已收费，照常计入令牌费用
	s.logProxyResult(reqCtx, cfg, actualModel, selectedKey, res.Status, duration, res, res.StreamDiagMsg)
	s.updateTokenStatsForProxy(reqCtx, model.TokenStatsFailure, duration, res, actualModel)

	// 原生 WS close 1006/心跳传输错误按“两个新物理连接连续失败”冷却具体目标。
	// 这里再做模型冷却会把网络抖动错误扩大到同渠道的整个模型。
	if !tosRejected && !res.UpstreamWebsocketTransportFailure {
		if cfg.UsesAntigravityOAuth() && isAntigravityPermissionReason(res.Status, res.Body, "VALIDATION_REQUIRED") {
			s.applyAntigravityValidationCooldown(ctx, cfg, input)
		} else if isXAIOAuthCredentialForbidden(cfg, res) {
			decision := s.cooldownManager.Evaluate(s.completeCooldownInput(cfg, input))
			if decision.Action == cooldown.ActionRetryChannel {
				var duration time.Duration
				if !decision.Until.IsZero() {
					duration = time.Until(decision.Until)
				}
				s.applyOAuthCredentialCooldown(ctx, cfg.ID, "xAI", cfg.GetAuthType(), cfg.OAuthCredential, res.Status, duration, oauthCooldownCredential)
			} else {
				_ = s.applyCooldownDecision(ctx, cfg, input)
			}
		} else if !s.recordCodeBuddyQuotaState(ctx, cfg, res, reqCtx.attemptStartTime) && !s.recordAntigravity429State(ctx, cfg, actualModel, res, reqCtx.attemptStartTime) {
			_ = s.applyCooldownDecision(ctx, cfg, input)
		}
	}

	// 返回"成功"：数据已发送给客户端，不触发重试
	return &proxyResult{
		status:          res.Status,
		channelID:       &cfg.ID,
		duration:        duration,
		succeeded:       true, // 关键：标记为成功，避免触发重试逻辑
		nextAction:      cooldown.ActionReturnClient,
		proxyLogWritten: true,
	}, cooldown.ActionReturnClient
}

func (s *Server) handleUncommittedWebsocketTransportFailure(
	cfg *model.Config,
	actualModel string,
	selectedKey string,
	res *fwResult,
	duration float64,
	reqCtx *proxyRequestContext,
) (*proxyResult, cooldown.Action) {
	s.logProxyResult(
		reqCtx,
		cfg,
		actualModel,
		selectedKey,
		res.Status,
		time.Since(reqCtx.channelStartTime).Seconds(),
		res,
		res.StreamDiagMsg,
	)
	s.updateTokenStatsForProxy(reqCtx, model.TokenStatsFailure, duration, res, actualModel)

	return &proxyResult{
		status:                 res.Status,
		header:                 res.Header,
		body:                   res.Body,
		channelID:              &cfg.ID,
		duration:               duration,
		succeeded:              false,
		nextAction:             cooldown.ActionRetryChannel,
		proxyLogWritten:        true,
		websocketTargetCooling: true,
	}, cooldown.ActionRetryChannel
}

/**
 * @brief 请求正文或客户端签名被拒时直接使用本地估算，不再尝试其他官方账号。
 * @param cfg 本次尝试的渠道。
 * @param res 上游失败响应。
 * @param duration 尝试耗时（秒）。
 * @return 不写冷却或生成统计的计数结果。
 * @return 请求级拒绝结束尝试，其他错误换渠道。
 */
func countTokensUpstreamErrorResult(cfg *model.Config, res *fwResult, duration float64) (*proxyResult, cooldown.Action) {
	logCountTokensUpstreamFailure(cfg, res.Status, string(res.Body))
	action := cooldown.ActionRetryChannel
	if res.Status == http.StatusBadRequest || res.Status == http.StatusRequestEntityTooLarge ||
		(res.Status == http.StatusForbidden && util.ClassifyHTTPResponseWithMeta(res.Status, res.Header, res.Body).Level == util.ErrorLevelClient) {
		action = cooldown.ActionReturnClient
	}
	return &proxyResult{
		status:          res.Status,
		header:          res.Header,
		body:            res.Body,
		channelID:       &cfg.ID,
		duration:        duration,
		succeeded:       false,
		nextAction:      action,
		proxyLogWritten: true,
	}, action
}

/**
 * @brief 记录上游业务错误，停用 TOS 违规账号或按 Key、模型及渠道范围决定故障转移
 * @param ctx 请求上下文
 * @param cfg 当前渠道
 * @param keyIndex 当前 Key 索引
 * @param actualModel 实际上游模型
 * @param selectedKey 当前凭证
 * @param res 上游响应及流错误来源
 * @param duration 本次尝试耗时，单位秒
 * @param reqCtx 当前代理请求状态
 * @param deferChannelCooldown 是否延迟渠道冷却
 * @param forceReturnClient 是否直接返回客户端
 * @param modelCapacityRateLimited 是否已处理模型容量冷却
 * @return 保留 HTTP 状态、响应头及错误事件来源的失败结果
 * @return 下一次重试或返回客户端的动作
 * @note TOS 拒绝先持久停用账号并切换渠道，不再写入普通冷却。
 */
func (s *Server) handleProxyErrorResponse(
	ctx context.Context,
	cfg *model.Config,
	keyIndex int,
	actualModel string,
	selectedKey string,
	res *fwResult,
	duration float64,
	reqCtx *proxyRequestContext,
	deferChannelCooldown bool,
	forceReturnClient bool,
	modelCapacityRateLimited bool,
) (*proxyResult, cooldown.Action) {
	if failure := zaiLocalPlanFailure(cfg, res, forceReturnClient); failure != nil {
		return failure, failure.nextAction
	}
	tosRejected := s.disableAntigravityTOSCredential(ctx, cfg, res)

	if reqCtx.countTokens() {
		s.logProxyResult(reqCtx, cfg, actualModel, selectedKey, res.Status, time.Since(reqCtx.channelStartTime).Seconds(), res, "")
		return countTokensUpstreamErrorResult(cfg, res, duration)
	}
	input := cooldownInputForModel(httpErrorInput(cfg.ID, keyIndex, res), actualModel)
	input.StartedAt = reqCtx.attemptStartTime
	if cfg.UsesZAIOAuth() && res.zaiTrial {
		input.Model = zaiTrialModelKey(actualModel)
	}
	if isAntigravityModelNotFound(cfg, res.Status) {
		input.ModelScoped = true
	}
	// Duration 使用「当前渠道开始到现在」的累计耗时（覆盖同渠道多URL尝试，不跨渠道）。
	// Antigravity URL 回退错误要等重试器决定最终结果后再落日志；否则一次逻辑请求会产生多条日志。
	logEntry := buildProxyLogEntry(
		reqCtx, cfg, actualModel, selectedKey, res.Status,
		time.Since(reqCtx.channelStartTime).Seconds(), res, "",
	)

	s.updateTokenStatsForProxy(reqCtx, failureTokenStatsOutcome(res.Status), duration, res, actualModel)

	failure := &proxyResult{
		status:             res.Status,
		header:             res.Header,
		body:               res.Body,
		channelID:          &cfg.ID,
		duration:           duration,
		succeeded:          false,
		upstreamErrorEvent: len(res.SSEErrorEvent) > 0,
		zaiTrial:           res.zaiTrial,
	}
	if message := anthropicGoogleInputTokenLimitMessage(reqCtx, res.Status, res.Body); message != "" {
		failure.body, _ = json.Marshal(anthropicErrorBody(res.Status, message))
		failure.header = res.Header.Clone()
		if failure.header != nil {
			failure.header.Set("Content-Type", "application/json")
			failure.header.Del("Content-Encoding")
		}
	}
	deferAntigravityFallbackLog := cfg.UsesAntigravityOAuth() && deferChannelCooldown &&
		shouldFallbackAntigravityBaseURL(res.Status, res.Body)
	if modelCapacityRateLimited || deferAntigravityFallbackLog {
		failure.deferredLog = logEntry
	} else {
		s.addProxyLog(reqCtx, logEntry)
		failure.proxyLogWritten = true
	}

	if tosRejected {
		failure.nextAction = cooldown.ActionRetryChannel
		return failure, cooldown.ActionRetryChannel
	}
	if cfg.UsesAntigravityOAuth() && isAntigravityPermissionReason(res.Status, res.Body, "VALIDATION_REQUIRED") {
		s.applyAntigravityValidationCooldown(ctx, cfg, input)
		failure.nextAction = cooldown.ActionRetryChannel
		return failure, cooldown.ActionRetryChannel
	}
	if forceReturnClient || isXAIOAuthCredentialForbidden(cfg, res) ||
		(res.Status == http.StatusBadRequest && usesVertexWire(cfg, reqCtx.upstreamProtocol, reqCtx.baseURL) &&
			isVertexTopPRangeError(reqCtx.clientProtocol, reqCtx.body, res.Body)) {
		failure.nextAction = cooldown.ActionReturnClient
		return failure, cooldown.ActionReturnClient
	}
	if modelCapacityRateLimited {
		// The original 503 already installed the model cooldown before URL retry.
		// Only decide where to continue; applying this converted 429 again would
		// double the same failure and change the initial two-minute cooldown.
		action := s.decideCooldownAction(ctx, cfg, s.completeCooldownInput(cfg, input))
		failure.nextAction = action
		return failure, action
	}
	if s.recordCodeBuddyQuotaState(ctx, cfg, res, reqCtx.attemptStartTime) {
		failure.nextAction = cooldown.ActionSkipChannel
		return failure, cooldown.ActionSkipChannel
	}
	if s.recordAntigravity429State(ctx, cfg, actualModel, res, reqCtx.attemptStartTime) {
		failure.nextAction = cooldown.ActionRetryChannel
		return failure, cooldown.ActionRetryChannel
	}
	if deferChannelCooldown {
		completed := s.completeCooldownInput(cfg, input)
		if cfg.UsesAntigravityOAuth() && shouldFallbackAntigravityBaseURL(res.Status, res.Body) {
			action := s.decideCooldownAction(ctx, cfg, completed)
			failure.nextAction = action
			failure.deferredCooldown = &input
			return failure, action
		}
		if s.canTryAnotherURL(ctx, cfg, completed) {
			failure.nextAction = cooldown.ActionRetryChannel
			failure.deferredCooldown = &input
			return failure, cooldown.ActionRetryChannel
		}
	}

	action := s.applyCooldownDecision(ctx, cfg, input)
	failure.nextAction = action
	if action == cooldown.ActionRetryChannel && input.StatusCode == http.StatusTooManyRequests && keyIndex != cooldown.NoKeyIndex {
		completed := s.completeCooldownInput(cfg, input)
		failure.keyCooldownPromoted = s.decideCooldownAction(ctx, cfg, completed) == cooldown.ActionRetryKey ||
			cfg.RetryOtherKeysOnFailure && s.cooldownManager.CanFallbackToOtherKey(completed)
	}
	return failure, action
}

/**
 * @brief 按实际被要求验证的 Antigravity 账号写入渠道冷却。
 * @param ctx 当前请求上下文。
 * @param cfg 实际出站凭证的渠道快照。
 * @param input 归一后的上游失败及原始状态。
 * @return 本次成功写入账号冷却时为 true。
 * @note 账号验证不因更换模型或 access token 恢复，显式渠道级冷却规则仍决定期限。
 */
func (s *Server) applyAntigravityValidationCooldown(ctx context.Context, cfg *model.Config, input cooldown.ErrorInput) bool {
	decision := s.cooldownManager.Evaluate(s.completeCooldownInput(cfg, input))
	var duration time.Duration
	if decision.Action == cooldown.ActionRetryChannel && !decision.Until.IsZero() {
		duration = time.Until(decision.Until)
	}
	return s.applyOAuthCredentialCooldown(ctx, cfg.ID, "Antigravity", cfg.GetAuthType(), cfg.OAuthCredential, input.StatusCode, duration, oauthCooldownAntigravityValidation)
}

/**
 * @brief 判断两个 Antigravity 快照是否仍具有同一非空刷新令牌。
 * @param current 当前持久化凭证。
 * @param expected 请求实际发送的凭证。
 * @return 刷新令牌相同时为 true。
 */
func sameAntigravityRefreshToken(current, expected string) bool {
	token := gjson.Get(expected, "refresh_token").String()
	return token != "" && gjson.Get(current, "refresh_token").String() == token
}

/**
 * @brief 识别明确表示 xAI OAuth 令牌被拒绝的 403。
 * @param cfg 实际发送请求的渠道配置。
 * @param res 已归一的上游结果。
 * @return 只有结构化认证拒绝返回 true；普通权限和套餐错误沿用通用分类。
 */
func isXAIOAuthCredentialForbidden(cfg *model.Config, res *fwResult) bool {
	return cfg.UsesXAIOAuth() && res.Status == http.StatusForbidden && xaiCredentialRejected(res.Status, res.Header, res.Body)
}
