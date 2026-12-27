package app

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"ccLoad/internal/accioauth"
	"ccLoad/internal/anthropicauth"
	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/codexauth"
	"ccLoad/internal/config"
	"ccLoad/internal/cooldown"
	"ccLoad/internal/loomyauth"
	"ccLoad/internal/model"
	"ccLoad/internal/privacy"
	"ccLoad/internal/protocol"
	cliproxycommon "ccLoad/internal/protocol/cliproxy/common"
	"ccLoad/internal/protocol/cliproxy/signature"
	"ccLoad/internal/protocol/cliproxy/thinking"
	cliproxyutil "ccLoad/internal/protocol/cliproxy/util"
	"ccLoad/internal/qoderauth"
	"ccLoad/internal/util"
	"ccLoad/internal/xaiauth"
	"ccLoad/internal/zaiauth"

	"github.com/MoeForge/moego/ojson"
	"github.com/bytedance/sonic"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	// SSEProbeSize 用于探测 text/plain 内容是否包含 SSE 事件的前缀长度（2KB 足够覆盖小事件）
	SSEProbeSize = 2 * 1024
	// softErrorProbeSize 用于探测 HTTP 200 非流响应里的结构化错误。
	softErrorProbeSize = 512
)

// readerWithCloser 给 Reader 补回底层 Closer，避免 bufio/TeeReader 包装后取消无法打断阻塞 Read。
type readerWithCloser struct {
	io.Reader
	io.Closer
}

// onceCloseReadCloser 确保 Close 只执行一次（用于协调 defer 与 context.AfterFunc 的并发关闭）
type onceCloseReadCloser struct {
	io.ReadCloser
	once sync.Once
}

func (rc *onceCloseReadCloser) Close() error {
	var closeErr error
	rc.once.Do(func() {
		closeErr = rc.ReadCloser.Close()
	})
	return closeErr
}

// disableResponseWriteTimeout 清除响应写超时（http.Server.WriteTimeout），
// 避免大响应或长流式在写回客户端时被传输层截断。
//
// 流式与非流式都需要：非流式大 body 一次性写回也可能超过 WriteTimeout。
// cancelableResponseWriter 在请求取消时打断下游写入，避免无限阻塞。
func disableResponseWriteTimeout(w http.ResponseWriter, requestKind string) {
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Time{}); err != nil {
		if errors.Is(err, http.ErrNotSupported) {
			return
		}
		// 请求已取消时 cancelableResponseWriter 会拒绝清除截止时间，保护取消回调设定的打断动作。
		// 这是预期控制流，不是传输故障。
		if errors.Is(err, errOperatorAbort) || errors.Is(err, context.Canceled) {
			return
		}
		log.Printf("[WARN] 无法禁用%s请求的 WriteTimeout: %v", requestKind, err)
	}
}

// prependToBody 将前缀数据合并到resp.Body（用于恢复已探测的数据）
func prependToBody(resp *http.Response, prefix []byte) {
	resp.Body = readerWithCloser{
		Reader: io.MultiReader(bytes.NewReader(prefix), resp.Body),
		Closer: resp.Body,
	}
}

func responseIsSSE(resp *http.Response, streamExpected bool) bool {
	if resp == nil {
		return false
	}
	if responseContentTypeIsSSE(resp, false) {
		return true
	}
	if !streamExpected || resp.Body == nil {
		return false
	}

	originalBody := resp.Body
	// Consume+replay (not bufio.Peek): Peek drops a 0-byte terminal error via
	// readErr(), which would turn a probe failure into a later EOF.
	probe := make([]byte, 0, SSEProbeSize)
	chunk := make([]byte, 256)
	var readErr error
	for len(probe) < SSEProbeSize {
		remaining := SSEProbeSize - len(probe)
		if remaining < len(chunk) {
			chunk = chunk[:remaining]
		}
		n, err := originalBody.Read(chunk)
		if n > 0 {
			probe = append(probe, chunk[:n]...)
			matched, needMore := classifySSEPrefix(probe)
			if matched || !needMore {
				readErr = err
				break
			}
		}
		if err != nil {
			readErr = err
			break
		}
		if n == 0 {
			break
		}
	}
	resp.Body = replayResponseProbe(originalBody, probe, readErr)
	matched, _ := classifySSEPrefix(probe)
	return matched
}

type fixedReadError struct{ err error }

func (r fixedReadError) Read([]byte) (int, error) { return 0, r.err }

func replayResponseProbe(original io.ReadCloser, prefix []byte, readErr error) io.ReadCloser {
	readers := []io.Reader{bytes.NewReader(prefix)}
	if readErr != nil {
		readers = append(readers, fixedReadError{err: readErr})
	} else {
		readers = append(readers, original)
	}
	return readerWithCloser{Reader: io.MultiReader(readers...), Closer: original}
}

func responseContentTypeIsSSE(resp *http.Response, allowTextPlain bool) bool {
	if resp == nil {
		return false
	}
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "text/event-stream") {
		return true
	}
	return allowTextPlain && strings.Contains(contentType, "text/plain")
}

// classifySSEPrefix recognizes an SSE field after an optional BOM, whitespace,
// or heartbeat comments. Complete comment lines are skipped, not treated as SSE.
// needMore is true only while the bytes seen so far can still become SSE.
func classifySSEPrefix(prefix []byte) (matched, needMore bool) {
	if len(prefix) < len(utf8BOM) && bytes.HasPrefix(utf8BOM, prefix) {
		return false, true
	}
	for len(prefix) > 0 {
		prefix = normalizeSSEStreamPrefix(prefix)
		if len(prefix) == 0 {
			return false, true
		}
		line := prefix
		complete := false
		if idx := bytes.IndexByte(prefix, '\n'); idx >= 0 {
			line = prefix[:idx]
			prefix = prefix[idx+1:]
			complete = true
		} else {
			prefix = nil
		}
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if bytes.HasPrefix(line, []byte("event:")) || bytes.HasPrefix(line, []byte("data:")) {
			return true, false
		}
		if bytes.HasPrefix(line, []byte(":")) {
			if complete {
				continue
			}
			return false, true
		}
		if !complete && (bytes.HasPrefix([]byte("event:"), line) || bytes.HasPrefix([]byte("data:"), line)) {
			return false, true
		}
		return false, false
	}
	return false, true
}

// ============================================================================
// 请求构建和转发
// ============================================================================

/**
 * @brief 按渠道 URL、协议和认证规则构造可发送的上游请求。
 * @param reqCtx 已解析的下游请求及协议转换上下文。
 * @param cfg 本次操作使用的渠道配置及私有凭证快照。
 * @param apiKey 本次选定的 API Key 或提供商认证材料。
 * @param method 出站 HTTP 方法。
 * @param body 已转换或待按上游规则补充的请求体字节。
 * @param hdr 下游请求头，用于按代理规则复制。
 * @param rawQuery 不含问号的原始查询串。
 * @param requestPath 原始请求路径，用于协议路由。
 * @param baseURL 本次选定的上游根地址或完整端点。
 * @return 返回完成认证与头规则处理的请求；URL、协议转换或请求构造失败返回错误。
 * @note 可能更新请求上下文中的转换结果；Loomy 官方认证头在自定义头之后写入。
 */
func (s *Server) buildProxyRequest(
	reqCtx *requestContext,
	cfg *model.Config,
	apiKey string,
	method string,
	body []byte,
	hdr http.Header,
	rawQuery, requestPath string,
	baseURL string,
) (*http.Request, error) {
	// 1. 构建完整 URL
	upstreamProtocol := protocol.Protocol(runtimeUpstreamProtocol(reqCtx))
	upstreamStreaming := reqCtx != nil && reqCtx.isStreaming
	var sourceBody []byte
	if reqCtx != nil {
		sourceBody = reqCtx.transformPlan.OriginalBody
	}
	callerBody := sourceBody
	if len(callerBody) == 0 {
		callerBody = body
	}
	callerProtocol := upstreamProtocol
	if reqCtx != nil && reqCtx.transformPlan.NeedsTransform {
		callerProtocol = reqCtx.transformPlan.ClientProtocol
	}
	var callerWire anthropicCallerWire
	if isAnthropicMessagesRequest(upstreamProtocol, requestPath) || isAnthropicCountTokensRequest(upstreamProtocol, requestPath) {
		callerWire = classifyAnthropicRequestCallerWire(callerBody, hdr, upstreamProtocol, requestPath, callerProtocol == protocol.Anthropic)
	}
	callerOwnsAnthropicWire := callerWire.ownsWire()
	var oauthFingerprint *anthropicOAuthFingerprint
	if cfg.UsesAnthropicOAuth() {
		var fingerprintSource http.Header
		if callerWire.nativeClaudeCode {
			fingerprintSource = hdr
		}
		// Retries retain the original headers: software selection is pure and
		// never depends on another request's cached software versions.
		oauthFingerprint = s.getAnthropicOAuthFingerprint(reqCtx.ctx, cfg, fingerprintSource)
	}
	// 上游 URL 在 body 最终化前解析，供旧版 Haiku helper 的 CCH 策略使用。
	xaiResponsesRequest := isXAIOAuthResponsesRequest(cfg, upstreamProtocol, requestPath)
	upstreamQuery := upstreamQueryForAttempt(reqCtx, rawQuery)
	upstreamURL := buildUpstreamURL(baseURL, requestPath, upstreamQuery)
	var decisionProvider string
	if upstreamProtocol == protocol.SystemOne {
		decisionProvider = reasoningProvider(reqCtx.transformPlan.RequestModel())
		upstreamURL = reasoningDecisionURL(baseURL, decisionProvider)
		var err error
		body, reqCtx.decision, err = translateSystemOneRequest(body, decisionProvider)
		if err != nil {
			return nil, &protocol.RequestTranslationError{From: protocol.SystemOne, To: upstreamProtocol, Err: err}
		}
	}
	if !isOpenCodeAPIKeyEndpoint(cfg, baseURL) && (isAnthropicClaudeCodeMessagesRequest(cfg, upstreamProtocol, requestPath) ||
		isAnthropicCountTokensRequest(upstreamProtocol, requestPath)) {
		upstreamURL = buildAnthropicClaudeCodeURL(baseURL, requestPath, upstreamQuery)
	}
	if xaiResponsesRequest {
		upstreamURL = buildXAIResponsesURL(baseURL, upstreamQuery)
	}
	if cfg.UsesAntigravityOAuth() {
		antigravityURL, errAntigravity := antigravityUpstreamURL(baseURL, upstreamStreaming)
		if errAntigravity != nil {
			return nil, errAntigravity
		}
		upstreamURL = antigravityURL
	}
	vertexWire := usesVertexWire(cfg, upstreamProtocol, baseURL)
	if vertexWire && !model.HasExactUpstreamURLMarker(baseURL) {
		upstreamURL = buildVertexPublisherURL(baseURL, requestPath, upstreamQuery, reqCtx != nil && reqCtx.transformPlan.NeedsTransform)
	}
	if upstreamProtocol == protocol.Gemini && isOpenCodeAPIKeyEndpoint(cfg, baseURL) && !model.HasExactUpstreamURLMarker(baseURL) {
		upstreamURL = openCodeGeminiURL(baseURL, requestPath, upstreamQuery,
			reqCtx != nil && reqCtx.transformPlan.NeedsTransform, reqCtx != nil && reqCtx.openCodeFree)
	}
	parsedUpstreamURL, err := url.Parse(upstreamURL)
	if err != nil {
		return nil, err
	}

	requestModel := ""
	if reqCtx != nil {
		requestModel = reqCtx.transformPlan.RequestModel()
		// 协议转换器生成的 metadata.user_id 不属于下游 Anthropic 调用方。
		// OAuth 模拟路径只保留调用方明确提供的值；否则由账号指纹生成会话身份。
		if reqCtx.transformPlan.NeedsTransform && cfg.UsesAnthropicOAuth() &&
			upstreamProtocol == protocol.Anthropic &&
			!gjson.GetBytes(sourceBody, "metadata.user_id").Exists() {
			body = deleteJSONPath(body, "metadata.user_id")
		}
	}
	if (cfg.UsesAnthropicOAuth() || cfg.GetAuthType() == model.AuthTypeAPIKey) &&
		(isAnthropicMessagesRequest(upstreamProtocol, requestPath) || isAnthropicCountTokensRequest(upstreamProtocol, requestPath)) {
		owner := sha256.Sum256([]byte(apiKey))
		if cfg.UsesAnthropicOAuth() {
			credential, err := anthropicauth.ParseCredential([]byte(cfg.OAuthCredential))
			if err == nil {
				owner = anthropicAdvisorOAuthOwner(credential)
			}
		}
		advisor := &anthropicAdvisorAttempt{store: &s.anthropicAdvisors, caller: channelRestrictionTokenFromContext(reqCtx.ctx), owner: owner}
		body = advisor.stripForeign(body)
		if isAnthropicMessagesRequest(upstreamProtocol, requestPath) {
			reqCtx.advisor = advisor
		}
	}
	var thinkingOmitStrategy string
	var thinkingLevel thinking.ThinkingLevel
	var generatedThinkingBudget int64
	if reqCtx != nil && !reqCtx.replayBodyRulesApplied && callerProtocol == protocol.Anthropic &&
		isAnthropicMessagesRequest(upstreamProtocol, requestPath) {
		_, suffix, _ := model.ParseThinkingSuffix(reqCtx.transformPlan.RequestedModel)
		thinkingLevel = suffix.Level
		if thinkingLevel != "" {
			generatedThinkingBudget = gjson.GetBytes(body, "thinking.budget_tokens").Int()
		}
	}
	body, thinkingOmitStrategy, err = s.prepareTranslatedUpstreamBody(
		cfg, upstreamProtocol, requestPath, requestModel, body, sourceBody, apiKey, hdr,
		reqCtx != nil && reqCtx.anthropicClaudeCodeWire, parsedUpstreamURL,
		reqCtx != nil && reqCtx.replayBodyRulesApplied,
		callerProtocol,
	)
	if err != nil {
		return nil, err
	}
	if reqCtx != nil {
		reqCtx.anthropicThinkingOmitStrategy = thinkingOmitStrategy
		if generatedThinkingBudget > 0 {
			if body, err = finalizeAnthropicManualThinkingLevel(body, generatedThinkingBudget, thinkingLevel, requestModel); err != nil {
				return nil, err
			}
		}
	}
	if vertexWire {
		body = prepareVertexRequestBody(body, callerProtocol)
	} else if upstreamProtocol == protocol.Gemini && !cfg.UsesAntigravityOAuth() && isGeminiAPIURL(parsedUpstreamURL) {
		body = signature.SanitizeVertexSignaturesForNonVertex(body, "contents")
	}
	// 重试回放的是已改写的 wire，沿用首轮映射；只有 OAuth 模拟路径改名。
	if reqCtx != nil && reqCtx.anthropicToolAliases == nil && cfg.UsesAnthropicOAuth() && !callerOwnsAnthropicWire &&
		(isAnthropicMessagesRequest(upstreamProtocol, requestPath) || isAnthropicCountTokensRequest(upstreamProtocol, requestPath)) {
		body, reqCtx.anthropicToolAliases = aliasAnthropicMCPToolNames(body, anthropicMCPAliasSecret(cfg, apiKey))
	}
	mappedAnthropicSessionID := ""
	if cfg.UsesAnthropicOAuth() &&
		(isAnthropicMessagesRequest(upstreamProtocol, requestPath) || isAnthropicCountTokensRequest(upstreamProtocol, requestPath)) {
		// 必须早于 refreshAnthropicCallerCCH：dateline 改写后调用方 CCH 要按新 body 重签。
		body = normalizeAnthropicDateline(body)
		identityHeaders := hdr
		if oauthFingerprint != nil {
			identityHeaders = cloneHeaders(hdr)
			identityHeaders.Set("User-Agent", oauthFingerprint.UserAgent)
		}
		body, mappedAnthropicSessionID, err = rebaseAnthropicNativeOAuthIdentity(body, callerBody, cfg, callerWire, identityHeaders)
		if err != nil {
			return nil, err
		}
		if oauthFingerprint != nil {
			body = syncAnthropicOAuthBillingIdentity(body, oauthFingerprint.UserAgent, hdr, callerWire.nativeClaudeCode, parsedUpstreamURL)
		}
	}
	if xaiResponsesRequest {
		reqCtx.xaiResponses = true
		body, reqCtx.xaiTools, err = prepareXAIResponsesToolsRequest(body, reqCtx.xaiTools)
		if err != nil {
			return nil, err
		}
		body, err = finalizeXAIResponsesBody(body, reqCtx.transformPlan.RequestModel(), reqCtx.executionIdentity)
		if err != nil {
			return nil, err
		}
	}
	if reqCtx != nil {
		// Complete replay and incremental WS bodies must share the same aliases.
		body, reqCtx.openCodeResponses = prepareOpenCodeResponsesRequest(parsedUpstreamURL, upstreamProtocol, requestPath, body, reqCtx.openCodeResponses)
	}
	// Channel rules and wire repairs may introduce new text. Mask their final
	// result before signing, compression, debug capture or either transport.
	if reqCtx != nil && !isZAICodingPlanRequest(cfg, upstreamProtocol, requestPath) {
		body, err = maskPrivacyBodyFromContext(reqCtx.ctx, body, hdr.Get("Content-Type"))
		if err != nil {
			return nil, err
		}
	}
	if isCodeBuddyChatRequest(cfg, upstreamProtocol) {
		body = s.codeBuddyCommas.apply(cfg, parsedUpstreamURL, body)
	}
	// ZAI 在选择套餐后执行最终隐私/CCH，其他渠道仍在原位置处理。
	if !isZAICodingPlanRequest(cfg, upstreamProtocol, requestPath) {
		body, err = refreshAnthropicCallerCCH(body, callerBody, callerWire)
		if err != nil {
			return nil, err
		}
	}

	anthropicClaudeCodeWire := isAnthropicClaudeCodeMessagesRequest(cfg, upstreamProtocol, requestPath) && !isOpenCodeAPIKeyEndpoint(cfg, parsedUpstreamURL.String())
	if isAnthropicMessagesRequest(upstreamProtocol, requestPath) {
		if err = validateAnthropicLegacySystemRequestForUpstream(body, callerOwnsAnthropicWire, parsedUpstreamURL); err != nil {
			return nil, err
		}
	}

	// 1.8 Codex Responses 缓存提示：向 body 注入 prompt_cache_key
	if !cfg.UsesXAIOAuth() {
		if cacheKey := resolveCodexSessionHint(reqCtx, body, apiKey, hdr); cacheKey != "" {
			body = injectCodexPromptCacheKey(body, cacheKey)
		}
	}
	// 1.9 Codex OAuth 账号作用域身份。重试回放的 wire body 已经映射过，不能再映射。
	codexIdentityNamespace := codexAccountIdentityNamespace(cfg)
	if codexIdentityNamespace != "" && isCodexOAuthResponsesRequest(cfg, upstreamProtocol, requestPath) {
		if reqCtx == nil || !reqCtx.replayBodyRulesApplied {
			body = scopeCodexAccountIdentityBody(body, codexIdentityNamespace)
		}
	}

	// 2. 创建带上下文的请求
	req, err := buildUpstreamRequest(reqCtx.ctx, method, upstreamURL, body)
	if err != nil {
		return nil, err
	}

	// 3. Codex 使用专用白名单；其他上游继续执行通用反代复制。
	if upstreamProtocol == protocol.Codex || (cfg.UsesCodexOAuth() &&
		(requestPath == "/images/generations" || requestPath == "/images/edits")) {
		copyCodexHTTPHeaders(req.Header, hdr)
		// 只映射客户端原始头；自定义规则稍后写入的值按运维配置原样发送。
		scopeCodexAccountIdentityHeaders(req.Header, codexIdentityNamespace)
	} else {
		copyRequestHeaders(req, hdr)
	}

	// 4. 注入普通渠道的静态认证头。Codex 的认证与官方客户端身份必须在
	// 自定义 Header 规则之后重建，否则规则可以篡改渠道身份。
	if upstreamProtocol == protocol.SystemOne {
		setDecisionAuth(req.Header, decisionProvider, apiKey)
	} else if !cfg.UsesOAuth() && upstreamProtocol != protocol.Codex {
		injectAPIKeyHeaders(req, apiKey, runtimeUpstreamProtocol(reqCtx))
	}

	// 5. 本地协议转换到 Anthropic 上游时，OpenAI/Codex/Gemini 客户端不会携带
	// anthropic-version。缺失该头会让部分 Claude Code 兼容上游按 OpenAI body 解析。
	ensureAnthropicVersionHeader(req, runtimeUpstreamProtocol(reqCtx))

	// 5.6 Codex OAuth 路由提示与 responses-lite 头：由最终 body 派生，早于自定义规则以便
	// 运维覆盖或删除。WS 客户端的 lite 信号在 client_metadata 里，HTTP 上游只认请求头。
	if isCodexOAuthResponsesRequest(cfg, upstreamProtocol, requestPath) {
		setCodexRoutingHint(req.Header, body)
		if codexResponsesLiteRequested(body, req.Header) {
			req.Header.Set(codexResponsesLiteHeader, "true")
		}
	}

	// 6. 自定义请求头规则（认证头黑名单保护）
	applyHeaderRules(req.Header, cfg.HeaderRules())
	wireRebuilt := false
	if cfg.UsesLoomySession() {
		injectLoomyHeaders(req, cfg, apiKey)
		wireRebuilt = true
	} else if cfg.UsesCodeBuddyOAuth() {
		if err := injectCodeBuddyHeaders(req, cfg, apiKey); err != nil {
			return nil, err
		}
		wireRebuilt = true
	} else if cfg.UsesVertexOAuth() {
		injectVertexAuthHeaders(req, apiKey)
	} else if cfg.UsesXAIOAuth() {
		if isImagesResponsesPlan(reqCtx.transformPlan) {
			injectXAIAPIResponsesHeaders(req, apiKey)
		} else {
			injectXAIResponsesHeaders(req, apiKey, reqCtx.executionIdentity)
		}
	} else if upstreamProtocol == protocol.Codex || (cfg.UsesCodexOAuth() &&
		(requestPath == "/images/generations" || requestPath == "/images/edits")) {
		if isCodexOAuthResponsesRequest(cfg, upstreamProtocol, requestPath) {
			upstreamStreaming = true
		}
		injectCodexHeaders(req, cfg, apiKey, body, upstreamStreaming)
	} else if cfg.UsesAntigravityOAuth() {
		// injectAntigravityOAuthHeaders 整体替换 req.Header，同样属于重建路径。
		injectAntigravityOAuthHeaders(req, cfg)
		wireRebuilt = true
	} else if isAnthropicCountTokensRequest(upstreamProtocol, requestPath) {
		injectAnthropicCountTokensHeadersWithFingerprint(req, cfg, apiKey, body, callerOwnsAnthropicWire, oauthFingerprint, hdr)
		wireRebuilt = true
	} else if isAnthropicOAuthMessagesRequest(cfg, upstreamProtocol, requestPath) {
		injectAnthropicOAuthHeadersWithFingerprint(req, apiKey, body, callerOwnsAnthropicWire, oauthFingerprint, hdr)
		applyAnthropicFirstPartyMessagesProfile(req, body, hdr, callerWire)
		wireRebuilt = true
	} else if isZAICodingPlanRequest(cfg, upstreamProtocol, requestPath) {
		captureZAISources(req, apiKey, hdr, callerBody, callerWire)
		// 流式 timer 不体现在 context.Deadline 中；busy 等待仍必须遵守原预算。
		if reqCtx.isStreaming {
			zaiState(req).retryDeadline = zaiRetryDeadline(req.Context(), reqCtx.startTime, reqCtx.firstByteTimeout, reqCtx.streamTimeout, reqCtx.streamIdleTimeout)
		}
	} else if anthropicClaudeCodeWire {
		injectAnthropicAPIKeyHeaders(req, cfg, apiKey, body, callerOwnsAnthropicWire, hdr)
		applyAnthropicFirstPartyMessagesProfile(req, body, hdr, callerWire)
		wireRebuilt = true
	}
	if mappedAnthropicSessionID != "" && anthropicHeaderValue(hdr, "X-Claude-Code-Session-Id") != "" &&
		anthropicSessionIDFromBody(body) == mappedAnthropicSessionID {
		setRawHeader(req.Header, "X-Claude-Code-Session-Id", mappedAnthropicSessionID)
	}
	if isAnthropicCountTokensRequest(upstreamProtocol, requestPath) && isOfficialAnthropicURL(parsedUpstreamURL) {
		req.Header.Del("X-Claude-Code-Session-Id")
	}

	// 6.1 Claude Code CLI / ZCode / Antigravity 指纹路径清空（或整体替换）了请求头再
	// 重建，步骤 6 的规则产物随之丢失。OAuth 恢复本次已选的软件组合与账号平台。
	if wireRebuilt {
		applyHeaderRules(req.Header, cfg.HeaderRules())
		if cfg.UsesAnthropicOAuth() {
			applyAnthropicOAuthFingerprint(req, oauthFingerprint)
		} else if cfg.UsesAntigravityOAuth() {
			stripAntigravityLocalProjectHeader(req.Header)
		}
	}

	// 6.2 anyrouter 渠道：确保 anthropic-beta 包含 context-1m。必须排在指纹重建
	// 之后——重建清空了整个请求头，之前注入的 beta flag 会随之丢失。
	if runtimeUpstreamProtocol(reqCtx) == util.ProtocolAnthropic &&
		isAnyrouterChannel(cfg) {
		injectAnthropicBetaFlag(req, "context-1m-2025-08-07")
	}
	if isOpenCodeAPIKeyEndpoint(cfg, req.URL.String()) {
		executionIdentity := ""
		if reqCtx != nil {
			executionIdentity = reqCtx.executionIdentity
		}
		injectOpenCodeHeaders(req, cfg, upstreamProtocol, apiKey, hdr, executionIdentity)
	}
	if isAnthropicClaudeCodeMessagesRequest(cfg, upstreamProtocol, requestPath) || isAnthropicCountTokensRequest(upstreamProtocol, requestPath) {
		// Header rules and the OpenCode wire have the last word on anthropic-beta.
		// Strip fields gated by absent tokens from the actual wire body, then
		// refresh any legacy CCH.
		body, err = applyFinalAnthropicBetaBodyPolicy(req, body)
		if err != nil {
			return nil, err
		}
	}
	// 7. 非 Anthropic 上游：移除 Anthropic 协议专属头（anthropic-version/anthropic-beta 等）
	stripAnthropicProtocolHeaders(req, runtimeUpstreamProtocol(reqCtx))

	if reqCtx != nil {
		if reqCtx.requireFastFallback {
			tier := requestBodyServiceTier(upstreamProtocol, body)
			preservesFast := upstreamProtocol == protocol.Anthropic && tier == "fast" ||
				(upstreamProtocol == protocol.OpenAI || upstreamProtocol == protocol.Codex) && tier == "priority"
			if !preservesFast {
				return nil, errFastFallbackUnsupported
			}
		}
		if anthropicClaudeCodeWire {
			reqCtx.anthropicClaudeCodeWire = true
		}
		reqCtx.translatedBody = body
		reqCtx.transformPlan.TranslatedBody = body
		if reqCtx.advisor != nil {
			reqCtx.advisor.sent(body)
		}
	}

	return req, nil
}

/**
 * @brief 正常代理和管理测试共用的协议转换后正文准备入口。
 * @param cfg 当前渠道配置。
 * @param upstreamProtocol 上游协议。
 * @param requestPath 上游请求路径。
 * @param requestModel 实际路由模型，用于模型默认值与目录上限。
 * @param body 转换后的正文。
 * @param sourceBody 调用方正文，保留显式参数和身份来源。
 * @param apiKey 当前上游凭据。
 * @param headers 出站请求头。
 * @param anthropicAlreadyFinalized 是否已完成 Anthropic wire 最终化。
 * @param target 上游地址，可为空。
 * @param wireBodyRulesApplied 是否重放已应用规则的 wire；跳过默认注入与规则。
 * @param callerProtocol 原始调用方协议，用于判定调用方原生字段。
 * @return 准备后的正文。
 * @return 思考省略策略；空字符串表示未指定。
 * @return JSON 或提供商正文校验失败时返回错误。
 */
func (s *Server) prepareTranslatedUpstreamBody(
	cfg *model.Config,
	upstreamProtocol protocol.Protocol,
	requestPath string,
	requestModel string,
	body []byte,
	sourceBody []byte,
	apiKey string,
	headers http.Header,
	anthropicAlreadyFinalized bool,
	target *url.URL,
	wireBodyRulesApplied bool,
	callerProtocol protocol.Protocol,
) ([]byte, string, error) {
	var geminiIncludeThoughts ojson.Type
	if !wireBodyRulesApplied && callerProtocol == protocol.Gemini && isAnthropicMessagesRequest(upstreamProtocol, requestPath) &&
		!isZAICodingPlanRequest(cfg, upstreamProtocol, requestPath) {
		// Model compatibility may turn an explicit zero budget into adaptive.
		// It should not turn that caller intent into visible thinking.
		switch gjson.GetBytes(body, "thinking.type").Str {
		case "disabled", "between_tools":
		default:
			geminiIncludeThoughts = cliproxycommon.GeminiIncludeThoughts(cliproxyutil.ParseGJSONBytesNoCopy(sourceBody))
		}
	}
	if isOpenCodeInferencePath(upstreamProtocol, requestPath) && target != nil && isOpenCodeAPIKeyEndpoint(cfg, target.String()) {
		if wireBodyRulesApplied {
			return body, "", nil
		}
		// Same protocol-level normalization as ordinary API-key channels, but no
		// Claude Code mimicry. It runs before the OpenCode vendor repair so the
		// repaired thinking history is what reaches the wire.
		prepared := prepareCodexResponsesBodyForUpstream(cfg, upstreamProtocol, requestPath, body)
		var err error
		if isAnthropicMessagesRequest(upstreamProtocol, requestPath) {
			prepared = applyGeminiAnthropicThinkingDisplay(prepared, requestModel, geminiIncludeThoughts)
			if !isOpenCodeVendorReasoningModel(requestModel) {
				// Claude 目标与普通 API Key 渠道一样拒收不合规的工具属性名。
				prepared = normalizeAnthropicToolPropertyNames(prepared)
			}
			if prepared, err = normalizeOpenCodeAnthropicMessagesBody(prepared); err != nil {
				return nil, "", err
			}
		}
		if prepared, err = prepareOpenCodeRequestBody(prepared, upstreamProtocol, requestPath); err != nil {
			return nil, "", err
		}
		prepared = applyBodyRules(headers.Get("Content-Type"), prepared, cfg.BodyRules())
		// Judge by the routed model, like the transport decision in forwardAttempt.
		if isOpenCodeFreeRequest(cfg, target.String(), upstreamProtocol, requestPath, requestModel) {
			prepared, err = prepareOpenCodeFreeBody(prepared, upstreamProtocol)
		}
		return prepared, "", err
	}
	thinkingOmitStrategy := ""
	callerBody := sourceBody
	if len(callerBody) == 0 {
		callerBody = body
	}
	var callerWire anthropicCallerWire
	if isAnthropicMessagesRequest(upstreamProtocol, requestPath) || isAnthropicCountTokensRequest(upstreamProtocol, requestPath) {
		callerBodyIsAnthropic := callerProtocol == protocol.Anthropic
		callerWire = classifyAnthropicRequestCallerWire(callerBody, headers, upstreamProtocol, requestPath, callerBodyIsAnthropic)
		if callerBodyIsAnthropic {
			if err := validateAnthropicClaude55Request(callerBody, requestModel); err != nil {
				return nil, "", err
			}
		} else if !wireBodyRulesApplied {
			body = prepareAnthropicConvertedRequest(body, requestModel)
		}
		if !wireBodyRulesApplied && !isZAICodingPlanRequest(cfg, upstreamProtocol, requestPath) {
			body = normalizeAnthropicAdvisorToolModels(body)
			// Claude 拒收不匹配 ^[a-zA-Z0-9_.-]{1,64}$ 的属性名；此类请求原样发出必然
			// 400，且客户端每轮重发工具，退避重试删工具只会让工具永久不可用。先于 MCP
			// 别名改写、CCH 重签与渠道 BodyRules 执行，保证规则可覆盖 description。
			body = normalizeAnthropicToolPropertyNames(body)
		}
	}
	codexOAuthResponsesRequest := isCodexOAuthResponsesRequest(cfg, upstreamProtocol, requestPath)
	if !wireBodyRulesApplied && isAccioChatRequest(cfg, upstreamProtocol) {
		var err error
		body, err = accioauth.PreserveSessionFields(body, sourceBody)
		if err != nil {
			return nil, "", &protocol.RequestTranslationError{Err: err}
		}
	}
	if isCodeBuddyChatRequest(cfg, upstreamProtocol) {
		body = prepareCodeBuddyDefaults(body, sourceBody)
	}
	if !wireBodyRulesApplied && isZAICodingPlanRequest(cfg, upstreamProtocol, requestPath) {
		// 渠道规则可以覆盖默认值；修复重放不重复增加思考额度。
		body = prepareZAIThinkingDefaults(body, sourceBody, requestModel)
	}
	body = normalizeAnyrouterAdaptiveThinking(cfg, string(upstreamProtocol), requestPath, body)
	body = applyGeminiAnthropicThinkingDisplay(body, requestModel, geminiIncludeThoughts)
	if !wireBodyRulesApplied && !isCodeBuddyChatRequest(cfg, upstreamProtocol) {
		body = normalizeOpenAIChatMaxTokens(upstreamProtocol, requestPath, body)
	}
	if !wireBodyRulesApplied && cfg.UsesAntigravityOAuth() && target != nil && antigravityauth.IsAICodeURL(target.String()) {
		business := antigravityauth.IsBusinessAICodeURL(target.String())
		prepared, err := prepareAICodeEnvelope(requestModel, body, sourceBody, callerProtocol, business, headers.Get("Content-Type"), cfg.BodyRules())
		if err != nil {
			return nil, "", &protocol.RequestTranslationError{From: callerProtocol, To: upstreamProtocol, Err: err}
		}
		return prepared, "", nil
	}
	// Codex OAuth 的契约归一化会删除上游不接受的字段。这类请求的自定义
	// 规则必须最后执行，才能真正覆盖内置值。
	// wireBodyRulesApplied：重试路径的 wire body 已经过规则处理，跳过避免
	// 数组索引规则（如 remove input.0）因元素移位导致二次删除丢失历史。
	if !wireBodyRulesApplied && !codexOAuthResponsesRequest {
		body = applyBodyRules(headers.Get("Content-Type"), body, cfg.BodyRules())
	}
	if !wireBodyRulesApplied {
		body = prepareCodexResponsesBodyForUpstream(cfg, upstreamProtocol, requestPath, body)
	}
	// A retry replay starts from the wire body that already passed the Codex
	// finalizers and the channel BodyRules. Running them again can
	// resurrect fields deliberately removed or overridden by those rules (for
	// example instructions, reasoning.effort, or parallel_tool_calls).
	if !wireBodyRulesApplied {
		body = prepareCodexOAuthResponsesBody(cfg, upstreamProtocol, requestPath, body, headers)
	}
	if !wireBodyRulesApplied && codexOAuthResponsesRequest {
		body = applyBodyRules(headers.Get("Content-Type"), body, cfg.BodyRules())
	}
	if isAnthropicCountTokensRequest(upstreamProtocol, requestPath) {
		var err error
		body, err = finalizeAnthropicCountTokensBody(body, cfg, target, callerWire.nativeClaudeCode)
		if err != nil {
			return nil, "", err
		}
	} else if isAnthropicMessagesRequest(upstreamProtocol, requestPath) {
		var err error
		switch {
		case isZAICodingPlanRequest(cfg, upstreamProtocol, requestPath):
			// 套餐尚未确定，保留 GLM 候选参数；付费在私有最终化中复用原归一。
			if !isAnthropicJSONObject(body) {
				return nil, "", errors.New("prepare ZAI request: invalid JSON body")
			}
		case !isAnthropicClaudeCodeMessagesRequest(cfg, upstreamProtocol, requestPath):
			body, err = normalizeAnthropicMessagesBody(body)
		case anthropicAlreadyFinalized:
			// 重试重放已经是完整 wire，请求修复后的 body 不再重判原生身份。
			if !isAnthropicJSONObject(body) {
				return nil, "", errors.New("finalize Anthropic Claude Code request: invalid JSON body")
			}
			body, thinkingOmitStrategy, err = finishAnthropicPassthrough(body,
				callerWire.haikuHelper == anthropicHaikuHelperStructured && anthropicCCHSigningEnabled(cfg, target), cfg, target, headers)
		default:
			body, thinkingOmitStrategy, err = finalizeAnthropicClaudeCodeMessagesBodyForCaller(body, cfg, apiKey, headers, target, callerWire)
		}
		if err != nil {
			return nil, "", err
		}
		if target != nil && isXAIUpstreamHost(target.Hostname()) {
			body = fillXAIAnthropicToolDescriptions(body)
		}
	}
	body = injectAnyrouterClaudeCodeFallbackTools(cfg, upstreamProtocol, requestPath, headers, callerBody, body)
	if !wireBodyRulesApplied && cfg != nil && cfg.UsesAntigravityOAuth() {
		var err error
		body, err = prepareAntigravityRequestBody(
			cfg, requestModel, body, sourceBody, headers, s.antigravityPromptMatcher,
		)
		if err != nil {
			return nil, "", err
		}
	}
	if isCodeBuddyChatRequest(cfg, upstreamProtocol) {
		body, err := finalizeCodeBuddyBody(body, s.antigravityPromptMatcher)
		return body, thinkingOmitStrategy, err
	}
	return body, thinkingOmitStrategy, nil
}

func refreshAnthropicCallerCCH(body, callerBody []byte, callerWire anthropicCallerWire) ([]byte, error) {
	if !callerWire.ownsWire() || bytes.Equal(body, callerBody) {
		return body, nil
	}
	if _, signed := anthropicCCHDigitsOffset(body); !signed {
		return body, nil
	}
	return finalizeAnthropicCCH(body)
}

func applyFinalAnthropicBetaBodyPolicy(req *http.Request, body []byte) ([]byte, error) {
	sanitized := sanitizeAnthropicBodyForBetaTokens(body, normalizedAnthropicBetaHeader(req.Header))
	if bytes.Equal(sanitized, body) {
		return body, nil
	}
	if _, signed := anthropicCCHDigitsOffset(sanitized); signed {
		var err error
		sanitized, err = finalizeAnthropicCCH(sanitized)
		if err != nil {
			return nil, err
		}
	}
	req.Body = io.NopCloser(bytes.NewReader(sanitized))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(sanitized)), nil }
	req.ContentLength = int64(len(sanitized))
	return sanitized, nil
}

func upstreamQueryForAttempt(reqCtx *requestContext, rawQuery string) string {
	if reqCtx == nil {
		return rawQuery
	}

	clientProtocol := reqCtx.transformPlan.ClientProtocol
	if clientProtocol == "" {
		clientProtocol = reqCtx.clientProtocol
	}
	upstreamProtocol := reqCtx.transformPlan.UpstreamProtocol
	if upstreamProtocol == "" {
		upstreamProtocol = reqCtx.upstreamProtocol
	}
	if clientProtocol != "" && upstreamProtocol != "" && clientProtocol != upstreamProtocol {
		return ""
	}
	return rawQuery
}

func runtimeUpstreamProtocol(reqCtx *requestContext) string {
	if reqCtx != nil {
		if reqCtx.transformPlan.UpstreamProtocol != "" {
			return string(reqCtx.transformPlan.UpstreamProtocol)
		}
		if reqCtx.upstreamProtocol != "" {
			return string(reqCtx.upstreamProtocol)
		}
	}
	return ""
}

// ============================================================================
// 响应处理
// ============================================================================

// handleRequestError 处理网络请求错误
// 从proxy.go提取，遵循SRP原则
func (s *Server) handleRequestError(
	reqCtx *requestContext,
	cfg *model.Config,
	err error,
) (*fwResult, float64, error) {
	reqCtx.stopFirstByteTimer()
	duration := reqCtx.Duration()
	durationSec := duration.Seconds()

	// 检测超时错误：使用统一的内部状态码+冷却策略
	var statusCode int
	if reqCtx.firstByteTimeoutTriggered() {
		// 流式请求首字节超时（定时器触发）
		statusCode = util.StatusFirstByteTimeout
		timeoutMsg := fmt.Sprintf("upstream first byte timeout after %.2fs", durationSec)
		timeout := reqCtx.firstByteTimeout
		if timeout == 0 {
			timeout = s.firstByteTimeout
		}
		if timeout > 0 {
			timeoutMsg = fmt.Sprintf("%s (threshold=%v)", timeoutMsg, timeout)
		}
		err = fmt.Errorf("%s: %w", timeoutMsg, util.ErrUpstreamFirstByteTimeout)
		log.Printf("[TIMEOUT] [上游首字节超时] 渠道ID=%d, 阈值=%v, 实际耗时=%.2fs", cfg.ID, timeout, durationSec)
	} else if reqCtx.streamTimeoutTriggered() {
		statusCode = util.StatusStreamIncomplete
		err = reqCtx.streamTimeoutError(durationSec)
		log.Printf("[TIMEOUT] [流式请求超时] 渠道ID=%d: %v", cfg.ID, err)
	} else if errors.Is(err, context.DeadlineExceeded) {
		if reqCtx.isStreaming {
			// 流式请求超时
			err = fmt.Errorf("upstream timeout after %.2fs (streaming): %w", durationSec, err)
			statusCode = util.StatusFirstByteTimeout
			log.Printf("[TIMEOUT] [流式请求超时] 渠道ID=%d, 耗时=%.2fs", cfg.ID, durationSec)
		} else {
			// 非流式请求超时（context.WithTimeout触发）
			timeout := reqCtx.nonStreamTimeout
			if timeout == 0 {
				timeout = s.nonStreamTimeout
			}
			err = fmt.Errorf("upstream timeout after %.2fs (non-stream, threshold=%v): %w",
				durationSec, timeout, err)
			statusCode = 504 // Gateway Timeout
			log.Printf("[TIMEOUT] [非流式请求超时] 渠道ID=%d, 阈值=%v, 耗时=%.2fs", cfg.ID, timeout, durationSec)
		}
	} else {
		// 其他错误：使用统一分类器
		statusCode, _, _ = util.ClassifyError(err)
	}

	return &fwResult{
		Status:        statusCode,
		Body:          []byte(err.Error()),
		FirstByteTime: 0,
	}, durationSec, err
}

/**
 * @brief 读取有界错误响应体，将已知 CodeBuddy 业务错误映射为有效代理状态。
 * @param reqCtx 当前尝试的请求上下文。
 * @param resp 上游原始 HTTP 响应。
 * @param hdrClone 上游响应头快照。
 * @param readStats 上游读取统计。
 * @param rules 非 2xx 响应适用的规则，用于在归一前匹配原始错误；不预先匹配时为 nil。
 * @return 保留原始 HTTP 状态与供故障切换使用的有效状态。
 * @return 尝试耗时，单位秒。
 * @return nil；读取异常作为结果中的诊断保留。
 */
func (s *Server) handleErrorResponse(
	reqCtx *requestContext,
	resp *http.Response,
	hdrClone http.Header,
	readStats *streamReadStats,
	rules *model.CooldownDetectionRules,
) (*fwResult, float64, error) {
	rb, readErr := io.ReadAll(io.LimitReader(resp.Body, int64(config.DefaultMaxBodyBytes)))
	diagMsg := ""
	if readErr != nil {
		// 不要创建“孤儿日志”（StatusCode=0），而是把诊断信息合并到本次请求的日志中（KISS）。
		diagMsg = fmt.Sprintf("error reading upstream body: %v", readErr)
	}

	status := resp.StatusCode
	if (reqCtx.transformPlan.UpstreamProtocol == protocol.Codex || reqCtx.transformPlan.UpstreamProtocol == protocol.OpenAI) &&
		util.AccountQuotaErrorReason(rb) != "" {
		status = http.StatusTooManyRequests
	}
	var detection *cooldown.DetectionEvaluation
	if reqCtx.codeBuddyOAuth && status != http.StatusGatewayTimeout && status != util.StatusClientClosedRequest && gjson.ValidBytes(rb) {
		normalized, mapped := normalizeCodeBuddyBusinessError(gjson.ParseBytes(rb))
		if mapped != 0 && (status != http.StatusUnauthorized || mapped == http.StatusUnauthorized) {
			if rules != nil && (mapped == http.StatusTooManyRequests || mapped == http.StatusServiceUnavailable) {
				evaluation := cooldown.EvaluateCooldownDetectionRules(rules, cooldown.DetectionInput{StatusCode: status, ErrorBody: rb}, time.Now())
				detection = &evaluation
			}
			status, rb = mapped, normalized
			hdrClone.Set("Content-Type", "application/json")
			hdrClone.Del("Content-Length")
			markFirstStreamResponse(reqCtx, readStats)
		}
	}
	duration := reqCtx.Duration().Seconds()

	return &fwResult{
		Status:              status,
		UpstreamStatus:      resp.StatusCode,
		Header:              hdrClone,
		Body:                rb,
		FirstByteTime:       responseFirstByteSec(reqCtx, readStats),
		StreamDiagMsg:       diagMsg,
		ThinkingEffort:      extractThinkingEffortFromJSON(rb),
		ConfiguredDetection: detection,
	}, duration, nil
}

/**
 * @brief 按实际响应类型转发正文并解析用量与流事件。
 * @param reqCtx 当前尝试的取消信号、流式模式和 advisor 归属。
 * @param body 已解码的上游响应体。
 * @param w 本次转发的响应写入器。
 * @param contentType 上游声明的媒体类型。
 * @param upstreamProtocol 本次尝试的上游协议。
 * @param responses 非空时为原生 HTTP Responses 按完整事件转发并单独保活。
 * @param beforeWrite 解析数据后、写入前的回调，可中止转发。
 * @return 本次使用的解析器，含已接收到的用量与结束状态。
 * @return 读取、解析、回调、取消或写入产生的错误。
 */
func streamAndParseResponse(
	reqCtx *requestContext,
	body io.ReadCloser,
	w http.ResponseWriter,
	contentType string,
	upstreamProtocol string,
	responses *responsesHTTPStream,
	beforeWrite func(usageParser) error,
) (usageParser, error) {
	makeFeed := func(parser usageParser) func([]byte) error {
		return func(data []byte) error {
			if err := parser.Feed(data); err != nil {
				return err
			}
			if beforeWrite != nil {
				return beforeWrite(parser)
			}
			return nil
		}
	}
	copySSE := func(stream io.Reader, parser *sseUsageParser) error {
		parser.advisor = reqCtx.advisor
		feed := makeFeed(parser)
		stopAtTerminal := func() bool {
			if !parser.IsStreamEnded() {
				return false
			}
			if parser.GetLastError() == nil {
				// 协议正常终止：响应处理返回后、关闭上游前排空剩余正文，让
				// HTTP/1.1 连接回到空闲池。错误事件与取消不置位。
				reqCtx.upstreamStreamTerminated = true
			}
			return true
		}
		if responses != nil {
			var dataEvent bool
			parser.observeEvent = func(data string, _ map[string]any) {
				dataEvent = true
				responses.cursor.observe(gjson.Parse(data), "")
			}
			// 只有完整事件才写给客户端，避免干净 EOF 留下的半帧污染随后的失败事件。
			return streamTransformSSEEventsUntil(reqCtx.ctx, stream, w, nil, func(event []byte) ([][]byte, error) {
				dataEvent = false
				heartbeats := parser.heartbeats
				if err := feed(event); err != nil {
					return nil, err
				}
				if parser.heartbeats > heartbeats {
					if !parser.HasStreamOutput() {
						return nil, responses.heartbeat(event)
					}
					dataEvent = true
				}
				if dataEvent && parser.HasStreamOutput() {
					responses.next = time.Now().Add(responsesKeepaliveInterval)
				}
				return [][]byte{event}, nil
			}, stopAtTerminal)
		}
		if upstreamProtocol == util.ProtocolOpenAI && reqCtx.isStreaming {
			return streamCopySSE(reqCtx.ctx, stream, w, func(data []byte) error {
				if err := feed(data); err != nil {
					return err
				}
				if parser.isEmptyOpenAIStreamEnd() {
					return errStopStreamAfterWrite
				}
				return nil
			})
		}
		if upstreamProtocol != util.ProtocolCodex && upstreamProtocol != util.ProtocolAnthropic {
			return streamCopySSE(reqCtx.ctx, stream, w, feed)
		}
		return streamCopySSE(reqCtx.ctx, stream, w, func(data []byte) error {
			offset := 0
			for offset < len(data) {
				end := len(data)
				if lineEnd := bytes.IndexByte(data[offset:], '\n'); lineEnd >= 0 {
					end = offset + lineEnd + 1
				}
				if err := feed(data[offset:end]); err != nil {
					return err
				}
				offset = end
				if stopAtTerminal() {
					return &stopStreamAfterWriteError{writeBytes: offset}
				}
			}
			return nil
		})
	}

	// SSE流式响应
	if strings.Contains(contentType, "text/event-stream") {
		parser := newSSEUsageParser(upstreamProtocol)
		streamErr := copySSE(body, parser)
		return parser, streamErr
	}

	// 非标准SSE场景：上游以text/plain发送SSE事件
	if strings.Contains(contentType, "text/plain") && reqCtx.isStreaming {
		reader := bufio.NewReader(body)
		isSSE := peekUntilSSEOrLimit(reader, SSEProbeSize)
		streamBody := readerWithCloser{Reader: reader, Closer: body}

		if isSSE {
			parser := newSSEUsageParser(upstreamProtocol)
			sseErr := copySSE(streamBody, parser)
			return parser, sseErr
		}
		parser := newJSONUsageParser(upstreamProtocol)
		copyErr := streamCopy(reqCtx.ctx, streamBody, w, makeFeed(parser))
		return parser, copyErr
	}

	// 非SSE响应：边转发边缓存
	parser := newJSONUsageParser(upstreamProtocol)
	copyErr := streamCopy(reqCtx.ctx, body, w, makeFeed(parser))
	return parser, copyErr
}

// isClientDisconnectError 判断是否为客户端主动断开导致的错误
// 只识别明确的客户端取消信号，不包括上游服务器错误
// 注意：http2: response body closed 和 stream error 是上游服务器问题，不是客户端断开！
func isClientDisconnectError(err error) bool {
	if err == nil {
		return false
	}
	// context.Canceled 是明确的客户端取消信号（用户点"停止"）
	if errors.Is(err, context.Canceled) {
		return true
	}
	// "client disconnected" 是 gin/net/http 报告的客户端断开
	// 注意：http2: response body closed 和 stream error 是上游服务器问题，
	// 不应在此判断，否则会导致上游异常被忽略而不触发冷却逻辑
	errStr := err.Error()
	return strings.Contains(errStr, "client disconnected")
}

// buildStreamDiagnostics 生成流诊断消息
// 触发条件：流传输错误且未检测到流完成语义（原始结束标志或已转译终态）；
// Anthropic 上游即使干净 EOF，没有 stop_reason/message_stop 也算不完整。
// streamComplete: 是否已确认流完成（比 hasUsage 更可靠，因为不是所有请求都有 usage）
func buildStreamDiagnostics(streamErr error, readStats *streamReadStats, streamComplete bool, upstreamProtocol string, contentType string) string {
	if readStats == nil {
		return ""
	}

	bytesRead := readStats.totalBytes
	readCount := readStats.readCount

	// 流传输异常中断(排除客户端主动断开)
	// 关键：如果检测到流完成语义，说明流已完整传输
	if streamErr != nil && !isClientDisconnectError(streamErr) {
		// 已检测到流完成语义 = 流完整，http2关闭只是正常结束信号
		if streamComplete {
			return "" // 不触发冷却，数据已完整
		}
		return fmt.Sprintf("stream interrupted: %v | in=%dB reads=%d complete=%v protocol=%s type=%s | %s",
			streamErr, bytesRead, readCount, streamComplete, upstreamProtocol, contentType,
			streamTimingDiagnostics(readStats))
	}

	// Anthropic 流必有 stop_reason/message_stop：干净 EOF 却两者都没有，说明上游半路断了。
	// 其他协议存在合法省略终止标记的上游，只按传输错误判定。
	if streamErr == nil && !streamComplete && bytesRead > 0 &&
		upstreamProtocol == string(protocol.Anthropic) &&
		strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return fmt.Sprintf("upstream: EOF before stop_reason/message_stop | in=%dB reads=%d protocol=%s type=%s | %s",
			bytesRead, readCount, upstreamProtocol, contentType, streamTimingDiagnostics(readStats))
	}

	return ""
}

// annotateStreamDisconnectError keeps context cancellation discoverable by
// errors.Is while making the transport direction and timing visible in the
// ordinary 499 error log. It deliberately does not populate StreamDiagMsg,
// which is reserved for upstream stream failures and drives cooldown.
func annotateStreamDisconnectError(streamErr error, readStats *streamReadStats) error {
	if streamErr == nil || readStats == nil || !isClientDisconnectError(streamErr) {
		return streamErr
	}
	return fmt.Errorf("%w (%s)", streamErr, streamTimingDiagnostics(readStats))
}

func streamTimingDiagnostics(readStats *streamReadStats) string {
	if readStats == nil {
		return "stream timing unavailable"
	}
	return fmt.Sprintf(
		"last read=%.3fs write=%.3fs (%d) flush=%.3fs (%d) out=%dB",
		readStats.lastReadSec,
		readStats.lastWriteSec, readStats.downstreamWrites,
		readStats.lastFlushSec, readStats.downstreamFlushes,
		readStats.downstreamBytes,
	)
}

func translatedStreamChunksComplete(clientProtocol protocol.Protocol, chunks [][]byte) bool {
	for _, chunk := range chunks {
		if translatedStreamChunkCompletes(clientProtocol, chunk) {
			return true
		}
	}
	return false
}

var sseDoneMarker = []byte("[DONE]")

/**
 * @brief 判断翻译后的 SSE 事件是否完成客户端协议的输出。
 * @param clientProtocol 下游客户端协议。
 * @param chunk 已翻译的 SSE 事件。
 * @return 识别到客户端协议的成功终态时返回 true。
 */
func translatedStreamChunkCompletes(clientProtocol protocol.Protocol, chunk []byte) bool {
	eventType, data := parseSSEEventChunk(chunk)
	if len(data) == 0 && eventType == "" {
		return false
	}

	switch clientProtocol {
	case protocol.Anthropic:
		return eventType == "message_stop" || ssePayloadType(data) == "message_stop"
	case protocol.Codex:
		event := parseJSONBytesNoCopy(data)
		eventType = cmp.Or(event.Get("type").Str, eventType)
		return isSuccessfulResponsesTerminal(responsesTerminalType(eventType, event))
	case protocol.OpenAI:
		if bytes.Equal(data, sseDoneMarker) {
			return true
		}
		payload, ok := decodeSSEPayload(data)
		if !ok {
			return false
		}
		return openAIStreamPayloadComplete(payload)
	case protocol.Gemini:
		return gjson.ValidBytes(data) && gjsonGeminiStreamComplete(string(data))
	default:
		return false
	}
}

// sseSynthesizedDoneEvent 是网关补喂给转换器的流终止哨兵。
var sseSynthesizedDoneEvent = []byte("data: [DONE]\n\n")

// sseSynthesizedMessageStopEvent 是 Anthropic 上游给了 stop_reason 却没发 message_stop 时补喂的收尾事件。
var sseSynthesizedMessageStopEvent = []byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")

// synthesizedStreamTerminator 返回跨协议转换要补喂给转换器的终止事件，不需要补时返回 nil。
//
// OpenAI Chat Completions 的终止哨兵是 [DONE]，openai→{anthropic,codex,gemini}
// 三个转换器都只在收到它时才吐出终止事件（Anthropic 的 message_delta+message_stop、
// Codex 的 response.completed）。而部分 OpenAI 兼容上游给完 finish_reason 就断流，
// 客户端会一直等不到终止事件。上游语义既然已判完整，就必须给下游一个完整的终止序列。
//
// Gemini 线协议没有 [DONE]，但 CLIProxyAPI executor 会在 EOF 补喂一次；
// gemini→{Responses,Claude} 转换器在 finishReason 后等 usage 或 [DONE] 才发终态，
// 末帧不带 usageMetadata 时同样要靠这里收尾（只回 promptFeedback.blockReason 的拦截
// 在提交前已按客户端错误返回，见 translatedGeminiPromptBlockError）。
// 转换器在 [DONE] 上沿用已记下的 finishReason，MAX_TOKENS 不会被改报成 end_turn。
//
// Anthropic 的语义终态是 message_delta.stop_reason，claude→Responses 转换器却只在
// message_stop 上发 response.completed；上游在两者之间断流时补喂 message_stop。
//
// 补的是协议自身的终止事件而不是手搓客户端终止帧：open content block、stop_reason、
// usage 都在转换器的内部状态里，只有它自己收得干净。同协议直通不补，避免改动透传字节。
func synthesizedStreamTerminator(upstream, client protocol.Protocol, upstreamComplete, translatedComplete, committed bool) []byte {
	if !committed || !upstreamComplete || translatedComplete || client == upstream {
		return nil
	}
	switch upstream {
	case protocol.OpenAI, protocol.Gemini:
		return sseSynthesizedDoneEvent
	case protocol.Anthropic:
		return sseSynthesizedMessageStopEvent
	default:
		return nil
	}
}

/**
 * @brief 拦截转换流的干净 EOF 截断。
 * @details Claude 客户端靠 message_stop、Responses 客户端靠 response.completed、OpenAI Chat 客户端靠
 * finish_reason 或 [DONE] 判完成；上游与转换输出都没有终态就 EOF，客户端拿到的是半截回复
 * （Claude Code 与 OpenAI SDK 会当成完成）。两边都缺才判截断；Responses 客户端例外，
 * 上游已结束但转换器因工具参数残缺没发终态时也判截断。
 * Gemini 客户端只按传输错误判定，直通流由各协议分别处理。
 * @param client 客户端协议
 * @param readStats 上游读取统计；nil 或未读到字节时不判截断
 * @param upstreamProtocol 上游协议名，写入诊断文案
 * @param contentType 上游响应的 Content-Type
 * @return 截断诊断文案；不属于截断时为空串
 */
func translatedStreamTruncationDiagnostics(client protocol.Protocol, readStats *streamReadStats, upstreamProtocol, contentType string) string {
	if readStats == nil || readStats.totalBytes == 0 || (client != protocol.Anthropic && client != protocol.Codex && client != protocol.OpenAI) {
		return ""
	}
	return fmt.Sprintf("upstream: EOF before terminal event | client=%s in=%dB reads=%d protocol=%s type=%s | %s",
		client, readStats.totalBytes, readStats.readCount, upstreamProtocol, contentType, streamTimingDiagnostics(readStats))
}

// parseSSEEventChunk 在 []byte 视图上解析 SSE 事件块，避免 string(chunk) 与 []byte(data) 来回拷贝。
// 返回的 data 是 chunk 的字节副本（拼接多行时已分配新切片），调用方可安全持有。
func parseSSEEventChunk(chunk []byte) (eventType string, data []byte) {
	chunk = bytes.TrimSpace(chunk)
	if len(chunk) == 0 {
		return "", nil
	}
	lines := bytes.Split(chunk, []byte{'\n'})
	dataLines := make([][]byte, 0, 1)
	for _, line := range lines {
		line = bytes.TrimRight(line, "\r")
		if after, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			eventType = string(bytes.TrimSpace(after))
			continue
		}
		if after, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			dataLines = append(dataLines, bytes.TrimSpace(after))
		}
	}
	if len(dataLines) == 0 {
		return eventType, nil
	}
	return eventType, bytes.Join(dataLines, []byte{'\n'})
}

func ssePayloadType(data []byte) string {
	if !gjson.ValidBytes(data) {
		return ""
	}
	return jsonStringValue(gjson.GetBytes(data, "type"))
}

func decodeSSEPayload(data []byte) (map[string]any, bool) {
	if len(data) == 0 || bytes.Equal(data, sseDoneMarker) {
		return nil, false
	}

	var payload map[string]any
	if err := sonic.Unmarshal(data, &payload); err != nil {
		return nil, false
	}
	return payload, true
}

func maybePrepareDynamicStreamTransform(reqCtx *requestContext, resp *http.Response) (protocol.Protocol, bool, error) {
	if reqCtx == nil || resp == nil || resp.Body == nil {
		return "", false, nil
	}
	if !reqCtx.isStreaming {
		return "", false, nil
	}
	// Images responses have a known wire format and may start with a multi-MiB
	// image. Protocol probing must not buffer that entire first event.
	if reqCtx.transformPlan.RequestFamily == protocol.RequestFamilyImages {
		return "", false, nil
	}
	if !responseIsSSE(resp, true) {
		return "", false, nil
	}
	resp.Header.Set("Content-Type", "text/event-stream")
	// Repair before locating the first event. Glued Codex frames have no \n\n
	// until a later event; wrapping first lets firstSSEEventEnd see a real
	// boundary. Known Anthropic/OpenAI upstreams skip the filter.
	if reqCtx.transformPlan.UpstreamProtocol == "" || reqCtx.transformPlan.UpstreamProtocol == protocol.Codex {
		resp.Body = wrapCodexSSEBody(resp.Body)
	}

	prefix, err := readSSEPrefixThroughFirstEvent(resp.Body)
	if len(prefix) > 0 {
		prependToBody(resp, prefix)
	}
	if err != nil {
		return "", false, err
	}

	return applyDetectedResponseProtocol(reqCtx, detectProtocolFromSSEPrefix(prefix))
}

func maybePrepareDynamicNonStreamTransform(reqCtx *requestContext, resp *http.Response) (protocol.Protocol, bool, error) {
	if reqCtx == nil || resp == nil || resp.Body == nil || reqCtx.isStreaming {
		return "", false, nil
	}
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.Contains(contentType, "application/json") && !strings.Contains(contentType, "text/plain") {
		return "", false, nil
	}

	rawBody, err := io.ReadAll(resp.Body)
	if len(rawBody) > 0 {
		prependToBody(resp, rawBody)
	}
	if err != nil {
		return "", false, err
	}

	detected := detectProtocolFromJSONBody(rawBody)
	return applyDetectedResponseProtocol(reqCtx, detected)
}

func applyDetectedResponseProtocol(reqCtx *requestContext, detected protocol.Protocol) (protocol.Protocol, bool, error) {
	if detected == "" {
		return "", false, nil
	}
	clientProtocol := reqCtx.transformPlan.ClientProtocol
	if clientProtocol == "" {
		clientProtocol = reqCtx.clientProtocol
	}
	if clientProtocol == "" {
		return detected, false, nil
	}
	if detected == clientProtocol {
		plan := reqCtx.transformPlan
		plan.ClientProtocol = clientProtocol
		plan.UpstreamProtocol = detected
		plan.NeedsTransform = false
		reqCtx.transformPlan = plan
		reqCtx.clientProtocol = clientProtocol
		reqCtx.upstreamProtocol = detected
		return detected, false, nil
	}
	if !protocol.SupportsTransform(detected, clientProtocol) {
		return detected, false, fmt.Errorf("no response transform for detected protocol mismatch: %s -> %s", detected, clientProtocol)
	}

	plan := reqCtx.transformPlan
	plan.ClientProtocol = clientProtocol
	plan.UpstreamProtocol = detected
	plan.NeedsTransform = true
	reqCtx.transformPlan = plan
	reqCtx.clientProtocol = clientProtocol
	reqCtx.upstreamProtocol = detected

	return detected, true, nil
}

func readSSEPrefixThroughFirstEvent(r io.Reader) ([]byte, error) {
	var buf bytes.Buffer
	tmp := make([]byte, SSEBufferSize)
	for buf.Len() < maxSSEEventSize {
		remaining := maxSSEEventSize - buf.Len()
		if remaining < len(tmp) {
			tmp = tmp[:remaining]
		}
		n, err := r.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
			if firstSSEEventEnd(buf.Bytes()) >= 0 {
				return append([]byte(nil), buf.Bytes()...), nil
			}
		}
		if err != nil {
			if err == io.EOF {
				return append([]byte(nil), buf.Bytes()...), nil
			}
			return append([]byte(nil), buf.Bytes()...), err
		}
	}
	return append([]byte(nil), buf.Bytes()...), fmt.Errorf("SSE first event exceeds max size (%d bytes)", maxSSEEventSize)
}

func detectProtocolFromSSEPrefix(prefix []byte) protocol.Protocol {
	for len(prefix) > 0 {
		eventEnd := firstSSEEventEnd(prefix)
		if eventEnd < 0 {
			eventEnd = len(prefix)
		}
		if detected := detectProtocolFromSSEEvent(prefix[:eventEnd]); detected != "" {
			return detected
		}
		if eventEnd >= len(prefix) {
			break
		}
		prefix = prefix[eventEnd:]
	}
	return ""
}

func detectProtocolFromSSEEvent(event []byte) protocol.Protocol {
	eventType, data := parseSSEEventChunk(event)
	payload, _ := decodeSSEPayload(data)
	if payloadType, _ := payload["type"].(string); payloadType != "" {
		return detectProtocolFromJSONPayload(payload)
	}
	if isAnthropicSSEEventType(eventType) {
		return protocol.Anthropic
	}
	if isCodexSSEEventType(eventType) {
		return protocol.Codex
	}
	return detectProtocolFromJSONPayload(payload)
}

func detectProtocolFromJSONBody(raw []byte) protocol.Protocol {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	var payload map[string]any
	if err := sonic.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return detectProtocolFromJSONPayload(payload)
}

func detectProtocolFromJSONPayload(payload map[string]any) protocol.Protocol {
	payloadType, _ := payload["type"].(string)
	if isCodexSSEEventType(payloadType) {
		return protocol.Codex
	}
	if object, _ := payload["object"].(string); object == "response" {
		return protocol.Codex
	}
	if _, ok := payload["choices"].([]any); ok {
		return protocol.OpenAI
	}
	if object, _ := payload["object"].(string); strings.HasPrefix(object, "chat.completion") {
		return protocol.OpenAI
	}
	if _, ok := payload["candidates"].([]any); ok {
		return protocol.Gemini
	}
	if _, ok := payload["usageMetadata"].(map[string]any); ok {
		return protocol.Gemini
	}
	if isAnthropicSSEEventType(payloadType) || (payloadType == "message" && payload["role"] != nil && payload["content"] != nil) {
		return protocol.Anthropic
	}
	return ""
}

func firstSSEEventEnd(data []byte) int {
	pos := 0
	for pos < len(data) {
		idx := bytes.IndexByte(data[pos:], '\n')
		if idx < 0 {
			return -1
		}
		lineEnd := pos + idx
		if len(bytes.TrimRight(data[pos:lineEnd], "\r")) == 0 {
			return lineEnd + 1
		}
		pos = lineEnd + 1
	}
	return -1
}

func isAnthropicSSEEventType(value string) bool {
	switch value {
	case "message_start",
		"content_block_start",
		"content_block_delta",
		"content_block_stop",
		"message_delta",
		"message_stop",
		"ping":
		return true
	default:
		return false
	}
}

func isCodexSSEEventType(value string) bool {
	return strings.HasPrefix(value, "response.")
}

/**
 * @brief 识别经过响应写入器包装的 Responses WebSocket 桥接端。
 * @param w 客户端响应写入端。
 * @return 下游是 Responses WebSocket 时为 true。
 */
func isResponsesWebsocketResponseWriter(w http.ResponseWriter) bool {
	for {
		if _, ok := w.(*responsesWebsocketBridgeWriter); ok {
			return true
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return false
		}
		w = unwrapper.Unwrap()
	}
}

/**
 * @brief 仅为直通 Responses HTTP 流安装保活，正文探测和正常转发共用同一计时器。
 * @param reqCtx 本次尝试的请求及协议转换计划。
 * @param resp 上游响应，匹配时包装其正文。
 * @param w 带写入统计的下游。
 * @param upstreamProtocol 已知或探测出的上游协议。
 * @return 原生 Responses 流状态，其他路径返回 nil。
 */
func prepareResponsesHTTPStream(reqCtx *requestContext, resp *http.Response, w http.ResponseWriter, upstreamProtocol string) *responsesHTTPStream {
	if !reqCtx.isStreaming || upstreamProtocol != util.ProtocolCodex ||
		reqCtx.transformPlan.ClientProtocol != protocol.Codex ||
		reqCtx.transformPlan.RequestFamily != protocol.RequestFamilyResponses ||
		!responseContentTypeIsSSE(resp, true) || isResponsesWebsocketResponseWriter(w) {
		return nil
	}
	disableResponseWriteTimeout(w, "Responses SSE")
	stream := &responsesHTTPStream{ReadCloser: resp.Body, target: w, next: time.Now().Add(responsesKeepaliveInterval)}
	resp.Body = stream
	return stream
}

/**
 * @brief 转发成功的上游响应并保留流内业务错误及已消耗用量
 * @param reqCtx 当前请求及协议转换状态
 * @param resp 上游 HTTP 响应
 * @param hdrClone 原始响应头快照
 * @param w 客户端响应写入端
 * @param upstreamProtocol 实际上游协议
 * @param readStats 上游读取统计
 * @param observer 首字节及响应观测回调
 * @return 响应状态、用量与提交状态
 * @return 当前请求耗时，单位秒
 * @return 上游读取、转换、客户端写入或提示词过滤错误
 */
func (s *Server) handleSuccessResponse(
	reqCtx *requestContext,
	resp *http.Response,
	hdrClone http.Header,
	w http.ResponseWriter,
	upstreamProtocol string,
	readStats *streamReadStats,
	observer *ForwardObserver,
) (*fwResult, float64, error) {
	if reqCtx != nil && reqCtx.isStreaming {
		w = wrapStreamResponseWriter(w, readStats, reqCtx.startTime)
	}
	finishStreaming := func(result *fwResult, duration float64, streamErr error) (*fwResult, float64, error) {
		if reqCtx != nil && reqCtx.isStreaming {
			if result != nil && (streamErr != nil || result.StreamDiagMsg != "") {
				result.streamLogMessage = readStats.failureSummary(streamErr)
			}
			streamErr = annotateStreamDisconnectError(streamErr, readStats)
		}
		return result, duration, streamErr
	}
	// The framing repair is a Codex Responses compatibility fix. Do not put a
	// generic decorator on every SSE response: Anthropic/OpenAI SSE must remain
	// byte-for-byte passthrough, and probing an arbitrary stream can block before
	// the first chunk arrives.
	isCodexResponses := reqCtx != nil && (protocol.Protocol(upstreamProtocol) == protocol.Codex ||
		reqCtx.transformPlan.UpstreamProtocol == protocol.Codex)
	if reqCtx.decision != nil {
		return s.handleTranslatedNonStreamSuccessResponse(reqCtx, resp, hdrClone, w, upstreamProtocol, readStats)
	}
	if reqCtx.accioOAuth {
		if !reqCtx.isStreaming {
			return s.handleAccioNonStream(reqCtx, resp, hdrClone, w, readStats)
		}
		return finishStreaming(s.handleTranslatedStreamSuccessResponse(reqCtx, resp, hdrClone, w, upstreamProtocol, readStats, observer))
	}
	if reqCtx.qoderOAuth {
		if !reqCtx.isStreaming {
			return s.handleQoderNonStream(reqCtx, resp, hdrClone, w, readStats)
		}
		return finishStreaming(s.handleTranslatedStreamSuccessResponse(reqCtx, resp, hdrClone, w, upstreamProtocol, readStats, observer))
	}
	if reqCtx.codeBuddyOAuth {
		if !responseIsSSE(resp, true) {
			result, duration, err := s.handleErrorResponse(reqCtx, resp, hdrClone, readStats, nil)
			if result.Status != resp.StatusCode {
				return result, duration, err
			}
			return &fwResult{Status: resp.StatusCode, UpstreamStatus: resp.StatusCode, Header: hdrClone},
				reqCtx.Duration().Seconds(), fmt.Errorf("%w: CodeBuddy requires an SSE completion", util.ErrUpstreamInvalidResponse)
		}
		resp.Header.Set("Content-Type", "text/event-stream")
		if !reqCtx.isStreaming {
			result, duration, err := s.handleCodeBuddyNonStream(reqCtx, resp, hdrClone, w, readStats)
			if result != nil && err == nil && len(result.SSEErrorEvent) == 0 {
				result.codeBuddyStreamComplete = true
			}
			return result, duration, err
		}
		return finishStreaming(s.handleTranslatedStreamSuccessResponse(reqCtx, resp, hdrClone, w, upstreamProtocol, readStats, observer))
	}
	if reqCtx.openCodeFree && !reqCtx.isStreaming && responseIsSSE(resp, true) {
		body, parser, err := collectOpenCodeCompletion(reqCtx.ctx, resp.Body, protocol.Protocol(upstreamProtocol), func(parser *sseUsageParser) {
			if shouldMarkUpstreamFirstByte(parser) {
				markFirstStreamResponse(reqCtx, readStats)
			}
		})
		result := &fwResult{Status: resp.StatusCode, UpstreamStatus: resp.StatusCode, Header: hdrClone, FirstByteTime: responseFirstByteSec(reqCtx, readStats), BytesReceived: readStats.totalBytes}
		populateFWResultFromUsageParser(result, parser)
		if result.SSEErrorEvent != nil {
			return result, reqCtx.Duration().Seconds(), nil
		}
		if err != nil {
			if !isClientDisconnectError(err) {
				result.StreamDiagMsg = err.Error()
			}
			return result, reqCtx.Duration().Seconds(), err
		}
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.Header.Set("Content-Type", "application/json")
		resp.Header.Del("Content-Length")
		resp.Header.Del("Content-Encoding")
		resp.ContentLength = int64(len(body))
		hdrClone = resp.Header.Clone()
	}
	isResponsesSSE := reqCtx != nil && reqCtx.responsesSSEUpstreamNonStream
	isSSE := false
	if isCodexResponses || isResponsesSSE {
		// The OAuth Responses endpoints are SSE even when their HTTP media type is
		// text/plain. Trust that endpoint contract instead of waiting for a body
		// probe; this handles leading heartbeats and short streaming reads.
		allowTextPlain := isResponsesSSE || (isCodexResponses && reqCtx.isStreaming)
		isSSE = responseContentTypeIsSSE(resp, allowTextPlain)
		if !isSSE && (isResponsesSSE || reqCtx.isStreaming) {
			isSSE = responseIsSSE(resp, true)
		}
	}
	responses, _ := resp.Body.(*responsesHTTPStream)
	if responses == nil && isSSE {
		responses = prepareResponsesHTTPStream(reqCtx, resp, w, upstreamProtocol)
	}
	if isSSE && isCodexResponses {
		resp.Body = wrapCodexSSEBody(resp.Body)
	}
	if reqCtx.xaiResponses {
		prepareXAIResponsesResponse(resp, reqCtx.isStreaming || isSSE, reqCtx.xaiTools.declaresXSearch())
		prepareXAIResponsesToolsResponse(resp, reqCtx.xaiTools, reqCtx.isStreaming || isSSE)
	}
	prepareOpenCodeResponsesResponse(resp, reqCtx.openCodeResponses, reqCtx.isStreaming)
	prepareAnthropicMCPToolAliasResponse(resp, reqCtx.anthropicToolAliases, reqCtx.isStreaming)
	if reqCtx.xaiResponses || reqCtx.openCodeResponses != nil || len(reqCtx.anthropicToolAliases) > 0 {
		hdrClone.Del("Content-Length")
	}
	if isSSE && (!reqCtx.isStreaming && isCodexResponses || isResponsesSSE) {
		return s.handleResponsesSSENonStreamSuccessResponse(reqCtx, resp, hdrClone, w, readStats)
	}
	if reqCtx.transformPlan.Streaming && isImagesResponsesPlan(reqCtx.transformPlan) {
		return finishStreaming(s.handleImagesResponsesStreamSuccessResponse(reqCtx, resp, hdrClone, w, readStats, observer))
	}
	if reqCtx.isStreaming {
		detectedProtocol, transform, err := maybePrepareDynamicStreamTransform(reqCtx, resp)
		if detectedProtocol != "" {
			upstreamProtocol = string(detectedProtocol)
		}
		if detectedProtocol == protocol.Codex && !isSSE {
			// maybePrepareDynamicStreamTransform may have already wrapped it
			// when UpstreamProtocol was Codex; wrapCodexSSEBody is idempotent.
			resp.Body = wrapCodexSSEBody(resp.Body)
			isSSE = true
		}
		if err != nil {
			// Protocol probing reads the upstream stream before the normal
			// forwarding loop. If an operator abort closes that read, preserve
			// the cancellation cause and classify it as an incomplete upstream
			// stream so Responses WebSocket can terminate the turn.
			if cause := context.Cause(reqCtx.ctx); cause != nil {
				err = cause
			}
			result := &fwResult{
				Status:         resp.StatusCode,
				UpstreamStatus: resp.StatusCode,
				Header:         hdrClone,
				FirstByteTime:  responseFirstByteSec(reqCtx, readStats),
				BytesReceived:  readStats.totalBytes,
			}
			if diagMsg := buildStreamDiagnostics(err, readStats, false, upstreamProtocol, resp.Header.Get("Content-Type")); diagMsg != "" {
				result.StreamDiagMsg = diagMsg
			}
			return finishStreaming(result, reqCtx.Duration().Seconds(), err)
		}
		if reqCtx.transformPlan.ClientProtocol == protocol.Codex && !responseContentTypeIsSSE(resp, false) && responseWritten(w) {
			// 前一渠道可能已发出 HTTP 200 和心跳，不能再把普通 JSON 当作 SSE 转发。
			return finishStreaming(&fwResult{
				Status: resp.StatusCode, UpstreamStatus: resp.StatusCode, Header: hdrClone, BytesReceived: readStats.totalBytes,
			}, reqCtx.Duration().Seconds(), fmt.Errorf("%w: expected SSE after Responses keepalive", util.ErrUpstreamInvalidResponse))
		}
		if transform {
			return finishStreaming(s.handleTranslatedStreamSuccessResponse(reqCtx, resp, hdrClone, w, string(detectedProtocol), readStats, observer))
		}
		if responses == nil && detectedProtocol == protocol.Codex {
			responses = prepareResponsesHTTPStream(reqCtx, resp, w, upstreamProtocol)
		}
	}

	if !reqCtx.isStreaming {
		detectedProtocol, transform, err := maybePrepareDynamicNonStreamTransform(reqCtx, resp)
		if detectedProtocol != "" {
			upstreamProtocol = string(detectedProtocol)
		}
		if err != nil {
			return &fwResult{
				Status:         resp.StatusCode,
				UpstreamStatus: resp.StatusCode,
				Header:         hdrClone,
				FirstByteTime:  responseFirstByteSec(reqCtx, readStats),
				BytesReceived:  readStats.totalBytes,
			}, reqCtx.Duration().Seconds(), err
		}
		if transform {
			return s.handleTranslatedNonStreamSuccessResponse(reqCtx, resp, hdrClone, w, string(detectedProtocol), readStats)
		}
	}

	if reqCtx.isStreaming &&
		(reqCtx.transformPlan.NeedsTransform || reqCtx.antigravityOAuth || upstreamProtocol == util.ProtocolGemini) &&
		(strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") ||
			strings.Contains(resp.Header.Get("Content-Type"), "text/plain")) {
		return finishStreaming(s.handleTranslatedStreamSuccessResponse(reqCtx, resp, hdrClone, w, upstreamProtocol, readStats, observer))
	}

	if !reqCtx.isStreaming &&
		(reqCtx.transformPlan.NeedsTransform || reqCtx.antigravityOAuth || reqCtx.responsesCompaction != nil || upstreamProtocol == util.ProtocolGemini) {
		return s.handleTranslatedNonStreamSuccessResponse(reqCtx, resp, hdrClone, w, upstreamProtocol, readStats)
	}

	// [FIX] 流式请求：禁用 WriteTimeout，避免长时间流被服务器自己切断
	// Go 1.20+ http.ResponseController 支持动态调整 WriteDeadline
	if reqCtx.isStreaming && responses == nil {
		disableResponseWriteTimeout(w, "流式")
	} else if !reqCtx.isStreaming {
		disableResponseWriteTimeout(w, "非流式")
	}

	// Keep non-stream responses uncommitted until the upstream body has been
	// read successfully. Some providers incorrectly return an SSE body (often
	// heartbeat-only `: PING`) for a stream=false request. Writing that body
	// directly would commit a 200 response, then a cancelled attempt could
	// append a failover response to the same client connection.
	deferredWriter := newDeferredResponseWriter(w)
	streamWriter := http.ResponseWriter(deferredWriter)

	// 写入响应头
	filterAndWriteResponseHeaders(streamWriter, resp.Header)
	streamWriter.WriteHeader(resp.StatusCode)

	// 流式传输并解析usage
	contentType := resp.Header.Get("Content-Type")
	parser, streamErr := streamAndParseResponse(
		reqCtx, resp.Body, streamWriter, contentType, upstreamProtocol, responses,
		func(parser usageParser) error {
			if deferredWriter == nil || deferredWriter.Committed() {
				return nil
			}
			if shouldMarkUpstreamFirstByte(parser) {
				markFirstStreamResponse(reqCtx, readStats)
			}
			if reqCtx.isStreaming {
				if lastErr := parser.GetLastError(); lastErr != nil {
					// 中转站可能先发不带详情的 response.failed、再发带错误码的 error：
					// 未提交时继续缓冲读取，拿到详情才能分类和修复重试。
					if sseErrorHasDetail(lastErr) || parser.HasStreamOutput() {
						return errAbortStreamBeforeWrite
					}
					return nil
				}
			}
			if reqCtx.isStreaming && parser.HasStreamOutput() {
				if err := deferredWriter.Commit(); err != nil {
					return err
				}
				markClientFirstByte(reqCtx, readStats, observer)
				// 提交后不再重试，同协议流也不再读取发送体；大正文不必留到流结束。
				reqCtx.translatedBody = nil
				reqCtx.transformPlan.TranslatedBody = nil
			}
			return nil
		},
	)
	nativeResponsesTruncated := false
	if sseParser, ok := parser.(*sseUsageParser); ok {
		streamErr = sseParser.geminiFilterBlockError(streamErr)
		if responses != nil && streamErr == nil && parser.GetLastError() == nil &&
			!parser.IsStreamComplete() && (parser.HasStreamOutput() || sseParser.HasStreamMetadata()) {
			streamErr = context.Cause(reqCtx.ctx)
			if streamErr == nil {
				nativeResponsesTruncated = true
				streamErr = fmt.Errorf("upstream stream closed before terminal event: %w", io.ErrUnexpectedEOF)
			}
		}
	}
	abortedBeforeCommit := errors.Is(streamErr, errAbortStreamBeforeWrite) ||
		(reqCtx.isStreaming && !deferredWriter.Committed() && parser.GetLastError() != nil)
	var nonStreamResponsesTurn responsesWebsocketTurnResult
	var hasNonStreamResponsesTurn bool
	if reqCtx.isStreaming {
		if abortedBeforeCommit {
			streamErr = nil
		} else if !deferredWriter.Committed() && isEmptyStreamOutput(parser, readStats) {
			if streamErr == nil {
				return emptyOKResponseResult(reqCtx, resp, hdrClone, readStats, emptyStreamDetail(readStats))
			}
		} else if !deferredWriter.Committed() && !errors.Is(streamErr, util.ErrUpstreamPromptBlocked) {
			if commitErr := deferredWriter.Commit(); commitErr != nil && streamErr == nil {
				streamErr = commitErr
			}
		}
	} else if !deferredWriter.Committed() && streamErr == nil {
		reqCtx.advisor.observeJSON(deferredWriter.buffer.Bytes())
		if reqCtx.transformPlan.ClientProtocol == protocol.Codex && reqCtx.transformPlan.RequestFamily == protocol.RequestFamilyResponses {
			nonStreamResponsesTurn, hasNonStreamResponsesTurn = responsesHTTPJSONTurn(deferredWriter.buffer.Bytes())
		}
		// Non-stream responses are atomic: any bytes read successfully are
		// committed together. Empty-body validation is handled before this path
		// by probeEmptyOKResponse; preserving the existing passthrough behavior
		// here also covers providers that return non-standard SSE framing.
		if commitErr := deferredWriter.Commit(); commitErr != nil {
			streamErr = commitErr
		}
	}

	// 构建结果
	result := &fwResult{
		Status:            resp.StatusCode,
		UpstreamStatus:    resp.StatusCode,
		Header:            hdrClone,
		FirstByteTime:     responseFirstByteSec(reqCtx, readStats),
		BytesReceived:     readStats.totalBytes, // 记录已接收字节数，用于499诊断
		ResponseCommitted: deferredWriter == nil || deferredWriter.Committed(),
	}

	// 提取usage数据和错误事件
	var streamComplete bool
	result.InputTokens, result.OutputTokens, result.CacheReadInputTokens, result.CacheCreationInputTokens = parser.GetUsage()
	result.ResponseModel = parser.GetResponseModel()
	result.ReasoningTokens = parser.GetReasoningTokens()
	result.Cache5mInputTokens, result.Cache1hInputTokens, result.ServiceTier = parser.GetCacheBreakdown()
	result.Cache30mInputTokens, result.Cache12hInputTokens = parser.GetOpenAICacheBreakdown()
	result.ToolCostUSD = parser.GetToolCostUSD()
	if jsonParser, ok := parser.(*jsonUsageParser); ok && reqCtx.transformPlan.RequestFamily == protocol.RequestFamilyCountTokens {
		result.InputTokens = jsonParser.countTokensResult()
	}
	if reqCtx.transformPlan.RequestFamily == protocol.RequestFamilyImages && !reqCtx.transformPlan.NeedsTransform {
		usage := parser.GetImageUsage()
		result.ImageUsage = &usage
	}
	result.ThinkingEffort = parser.GetThinkingEffort()
	result.CodexHasCredits = parser.GetCodexHasCredits()

	if errorEvent := parser.GetLastError(); errorEvent != nil {
		result.SSEErrorEvent = errorEvent
		if sseParser, ok := parser.(*sseUsageParser); ok {
			adoptGeminiSSEErrorStatus(result, sseParser)
		}
	}
	streamComplete = parser.IsStreamComplete()
	result.ResponsesTurnResult, result.HasResponsesTurnResult = parser.GetResponsesTurnResult()
	if hasNonStreamResponsesTurn && !result.HasResponsesTurnResult {
		result.ResponsesTurnResult, result.HasResponsesTurnResult = nonStreamResponsesTurn, true
	}
	if errors.Is(streamErr, util.ErrUpstreamPromptBlocked) {
		if result.ResponseCommitted {
			if writeErr := writeGeminiPromptBlockStreamError(w, reqCtx.transformPlan.ClientProtocol, responsesStreamCursor{}, streamErr.Error()); writeErr != nil {
				return finishStreaming(result, reqCtx.Duration().Seconds(), writeErr)
			}
		}
		return finishStreaming(result, reqCtx.Duration().Seconds(), streamErr)
	}
	if reqCtx.isStreaming && result.ImageUsage != nil && responseContentTypeIsSSE(resp, true) && !streamComplete &&
		len(result.SSEErrorEvent) == 0 && streamErr == nil {
		streamErr = io.ErrUnexpectedEOF
		if result.ResponseCommitted {
			chunk, _ := xaiImagesStreamErrorEvent(nil, "Images stream disconnected before completion")
			if _, writeErr := w.Write(chunk); writeErr != nil {
				streamErr = writeErr
			}
		}
	}
	if nativeResponsesTruncated && result.ResponseCommitted {
		result.UnterminatedStream = &responses.cursor
	}

	// 生成流诊断消息（仅流请求）
	if reqCtx.isStreaming {
		// [VALIDATE] 诊断增强: 传递contentType帮助定位问题(区分SSE/JSON/其他)
		// 使用 streamComplete 而非 hasUsage，因为不是所有请求都有 usage 信息
		if diagMsg := buildStreamDiagnostics(streamErr, readStats, streamComplete, upstreamProtocol, contentType); diagMsg != "" {
			result.StreamDiagMsg = diagMsg
			log.Print(diagMsg)
		} else if streamComplete && streamErr != nil {
			// [FIX] 流式请求：上游已给出语义终态（见 sseUsageParser.streamComplete）说明数据完整
			// 所有收尾阶段的错误都应忽略，包括：
			// - http2 流关闭（正常结束信号）
			// - context.Canceled（客户端在传输完成后取消，不应标记为499）
			streamErr = nil
		}
	} else {
		// [FIX] 非流式请求：如果有数据被传输，且错误是 HTTP/2 流关闭相关的，视为成功
		// 原因：streamCopy 已将数据写入 ResponseWriter，客户端已收到完整响应
		// http2 流关闭只是 "确认结束" 阶段的错误，不影响已传输的数据
		if readStats.totalBytes > 0 && streamErr != nil && isHTTP2StreamCloseError(streamErr) {
			streamErr = nil
		}
	}

	return finishStreaming(result, reqCtx.Duration().Seconds(), streamErr)
}

/**
 * @brief 校验完整上游响应并转换客户端协议；Gemini 零输出异常在提交前返回 502。
 * @param reqCtx 请求身份、转换计划及提供商状态。
 * @param resp 成功状态的上游 HTTP 响应。
 * @param hdrClone 上游响应头快照。
 * @param w 客户端写入端。
 * @param upstreamProtocol 实际上游协议。
 * @param readStats 上游读取统计。
 * @return 转发结果，包含失败响应的原始用量；信封解包失败时可能为 nil。
 * @return 本次请求耗时，单位秒。
 * @return 读取、解包、转换、写入或提示词拦截错误；已分类零输出异常以结果状态返回。
 */
func (s *Server) handleTranslatedNonStreamSuccessResponse(
	reqCtx *requestContext,
	resp *http.Response,
	hdrClone http.Header,
	w http.ResponseWriter,
	upstreamProtocol string,
	readStats *streamReadStats,
) (*fwResult, float64, error) {
	rawBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return &fwResult{
			Status:         resp.StatusCode,
			UpstreamStatus: resp.StatusCode,
			Header:         hdrClone,
			Body:           []byte(err.Error()),
			FirstByteTime:  responseFirstByteSec(reqCtx, readStats),
		}, reqCtx.Duration().Seconds(), err
	}

	readStats.totalBytes = int64(len(rawBody))
	if len(rawBody) > 0 {
		readStats.readCount = 1
	}
	responseBody := rawBody
	reqCtx.advisor.observeJSON(rawBody)
	translatedRequestBody := reqCtx.transformPlan.TranslatedBody
	if reqCtx.antigravityOAuth {
		if status := antigravityInBandHTTPStatus(rawBody); status != 0 {
			if status == http.StatusTooManyRequests {
				hdrClone.Del("Retry-After")
			}
			return &fwResult{
				Status:         status,
				UpstreamStatus: resp.StatusCode,
				Header:         hdrClone,
				Body:           rawBody,
				FirstByteTime:  responseFirstByteSec(reqCtx, readStats),
				BytesReceived:  readStats.totalBytes,
			}, reqCtx.Duration().Seconds(), nil
		}
		responseBody, err = unwrapAntigravityResponse(rawBody)
		if err != nil {
			return nil, reqCtx.Duration().Seconds(), err
		}
		translatedRequestBody, err = unwrapAntigravityRequest(reqCtx.transformPlan.TranslatedBody)
		if err != nil {
			return nil, reqCtx.Duration().Seconds(), err
		}
	}

	var result *fwResult
	if reqCtx.decision != nil {
		result, _ = reasoningDecisionUsage(rawBody, reqCtx.decision.provider)
		if result.ResponseModel == "" {
			result.ResponseModel = reqCtx.transformPlan.RequestModel()
		}
	} else {
		parser := newJSONUsageParser(upstreamProtocol)
		if err := parser.Feed(responseBody); err != nil {
			return &fwResult{
				Status:         resp.StatusCode,
				UpstreamStatus: resp.StatusCode,
				Header:         hdrClone,
				Body:           rawBody,
				FirstByteTime:  responseFirstByteSec(reqCtx, readStats),
			}, reqCtx.Duration().Seconds(), err
		}
		result = &fwResult{}
		populateFWResultFromUsageParser(result, parser)
	}
	result.Status, result.UpstreamStatus = resp.StatusCode, resp.StatusCode
	result.Header = hdrClone
	result.FirstByteTime = responseFirstByteSec(reqCtx, readStats)
	result.BytesReceived = readStats.totalBytes

	if (reqCtx.decision != nil && checkSoftError(rawBody, resp.Header.Get("Content-Type"))) ||
		(upstreamProtocol == util.ProtocolCodex && isErrorPayload(string(responseBody), true)) {
		result.Status = classifySSEErrorStatus(responseBody)
		result.Body = responseBody
		return result, reqCtx.Duration().Seconds(), nil
	}

	if blockErr := translatedGeminiPromptBlockError(reqCtx, responseBody); blockErr != nil {
		result.Body = []byte(blockErr.Error())
		return result, reqCtx.Duration().Seconds(), blockErr
	}

	if upstreamProtocol == util.ProtocolGemini {
		if errorBody := geminiNonStreamResponseErrorBody(responseBody, reqCtx.antigravityOAuth); len(errorBody) > 0 {
			result.Status = http.StatusBadGateway
			result.Body = errorBody
			result.Header.Set("Content-Type", "application/json")
			result.Header.Del("Content-Encoding")
			result.Header.Del("Content-Length")
			return result, reqCtx.Duration().Seconds(), nil
		}
	}

	if reqCtx.responsesCompaction != nil && !responsesCompactionSummaryComplete(protocol.Protocol(upstreamProtocol), responseBody) {
		result.Body = []byte("compaction summary did not finish successfully")
		return result, reqCtx.Duration().Seconds(), fmt.Errorf("%w: %s", util.ErrUpstreamInvalidResponse, result.Body)
	}

	var translatedBody []byte
	if reqCtx.decision != nil {
		translatedBody, err = reqCtx.decision.response(rawBody, result.ResponseModel)
	} else if reqCtx.antigravityOAuth {
		translatedBody, err = translateAntigravityResponseNonStream(
			reqCtx.ctx,
			reqCtx.transformPlan.ClientProtocol,
			reqCtx.transformPlan.ResponseModel(),
			reqCtx.transformPlan.OriginalBody,
			reqCtx.transformPlan.TranslatedBody,
			rawBody,
		)
	} else {
		translatedBody, err = s.protocolRegistry.TranslateResponseNonStream(
			reqCtx.ctx,
			reqCtx.transformPlan.UpstreamProtocol,
			reqCtx.transformPlan.ClientProtocol,
			reqCtx.transformPlan.ResponseModel(),
			reqCtx.transformPlan.OriginalBody,
			translatedRequestBody,
			responseBody,
		)
	}
	if err != nil {
		result.Body = rawBody
		return result, reqCtx.Duration().Seconds(), err
	}

	if reqCtx.responsesCompaction != nil {
		translatedBody, err = buildResponsesCompactionResponse(translatedBody, reqCtx.responsesCompaction.compactEndpoint)
		if err != nil {
			result.Body = []byte(err.Error())
			return result, reqCtx.Duration().Seconds(), fmt.Errorf("%w: %w", util.ErrUpstreamInvalidResponse, err)
		}
	}
	if reqCtx.transformPlan.ClientProtocol == protocol.Codex && reqCtx.transformPlan.RequestFamily == protocol.RequestFamilyResponses {
		result.ResponsesTurnResult, result.HasResponsesTurnResult = responsesHTTPJSONTurn(translatedBody)
		result.ResponsesTurnResult.localResponseID = result.HasResponsesTurnResult &&
			(upstreamProtocol != util.ProtocolCodex || reqCtx.responsesCompaction != nil)
	}

	reqCtx.antigravityReplay.captureJSON(translatedBody)

	translatedHeader := resp.Header.Clone()
	translatedHeader.Set("Content-Type", "application/json")
	translatedHeader.Del("Content-Encoding")
	translatedHeader.Del("Content-Length")

	if reqCtx.responsesCompaction != nil && reqCtx.responsesCompaction.stream {
		chunks, err := responsesCompactionStream(translatedBody)
		if err != nil {
			return result, reqCtx.Duration().Seconds(), err
		}
		translatedHeader.Set("Content-Type", "text/event-stream")
		translatedBody = bytes.Join(chunks, nil)
	}

	disableResponseWriteTimeout(w, "非流式")

	filterAndWriteResponseHeaders(w, translatedHeader)
	w.WriteHeader(resp.StatusCode)
	headerErr := responseHeaderWriteError(w)
	committed := headerErr == nil
	if committed {
		_, writeErr := w.Write(translatedBody)
		if reqCtx.responsesCompaction != nil {
			headerErr = writeErr
			if reqCtx.responsesCompaction.stream && headerErr == nil {
				headerErr = http.NewResponseController(w).Flush()
			}
		}
	}

	result.ResponseCommitted = committed

	return result, reqCtx.Duration().Seconds(), headerErr
}

/**
 * @brief 转换上游生成流，按客户端协议传递正常终态或请求过滤错误
 * @param reqCtx 当前请求及协议转换状态
 * @param resp 上游 HTTP 响应
 * @param hdrClone 原始响应头快照
 * @param w 客户端响应写入端
 * @param upstreamProtocol 实际上游协议
 * @param readStats 上游读取统计
 * @param observer 首字节及响应观测回调
 * @return 响应状态、原始用量与客户端提交状态
 * @return 当前请求耗时，单位秒
 * @return 读取、转换、写入或提示词过滤错误；正常完成返回 nil
 */
func (s *Server) handleTranslatedStreamSuccessResponse(
	reqCtx *requestContext,
	resp *http.Response,
	hdrClone http.Header,
	w http.ResponseWriter,
	upstreamProtocol string,
	readStats *streamReadStats,
	observer *ForwardObserver,
) (*fwResult, float64, error) {
	disableResponseWriteTimeout(w, "流式")

	deferredWriter := newDeferredResponseWriter(w)
	filterAndWriteResponseHeaders(deferredWriter, resp.Header)
	deferredWriter.WriteHeader(resp.StatusCode)

	parser := newSSEUsageParser(upstreamProtocol)
	parser.advisor = reqCtx.advisor
	parser.antigravityFilter = reqCtx.antigravityOAuth
	// Usage belongs to the upstream; continuation IDs and output belong to the
	// Responses events actually sent to the client after translation.
	var responsesCursor responsesStreamCursor
	var translatedComplete bool
	var codeBuddyDone bool
	var state any
	var translatedError []byte
	var translationErr error
	var promptBlockErr error
	var pendingGeminiFilterEvent []byte
	codexClient := reqCtx.transformPlan.ClientProtocol == protocol.Codex
	codexToChat := upstreamProtocol == util.ProtocolCodex && reqCtx.transformPlan.ClientProtocol == protocol.OpenAI
	recordTranslatedOutput := func(chunks [][]byte) {
		for _, chunk := range chunks {
			eventType, data := parseSSEEventChunk(chunk)
			event := parseJSONBytesNoCopy(data)
			eventType = cmp.Or(event.Get("type").Str, eventType)
			terminalType := responsesTerminalType(eventType, event)
			if codexClient {
				responsesCursor.observe(event, terminalType)
				translatedComplete = translatedComplete || isSuccessfulResponsesTerminal(terminalType)
			}
			if (terminalType == "response.failed" || eventType == "error" || isErrorPayload(string(data), upstreamProtocol == util.ProtocolCodex)) &&
				(reqCtx.transformPlan.ClientProtocol != protocol.Gemini || !geminiSSEHasCandidates(event)) {
				translatedError = bytes.Clone(data)
			}
		}
		if !codexClient && !translatedComplete && translatedStreamChunksComplete(reqCtx.transformPlan.ClientProtocol, chunks) {
			translatedComplete = true
		}
	}
	commitTranslatedOutput := func(chunks [][]byte) error {
		// Responses metadata may produce pass-through chunks, but it is not semantic
		// output. Keep those chunks buffered so a following error can still replace
		// the attempt (for example invalid_encrypted_content after Codex metadata).
		if deferredWriter.Committed() || !parser.HasStreamOutput() {
			return nil
		}
		for _, chunk := range chunks {
			if len(chunk) == 0 {
				continue
			}
			if codexToChat && parser.GetLastError() != nil {
				_, payload := parseSSEEventChunk(chunk)
				if isErrorPayload(string(payload), true) {
					continue
				}
			}
			if err := deferredWriter.Commit(); err != nil {
				return err
			}
			markClientFirstByte(reqCtx, readStats, observer)
			return nil
		}
		return nil
	}
	translateEvent := func(rawEvent []byte) ([][]byte, error) {
		if parser.geminiAbnormalFinish != "" || parser.geminiErrorStatus != 0 ||
			reqCtx.transformPlan.ClientProtocol == protocol.Gemini && parser.GetLastError() != nil {
			return nil, nil
		}
		if upstreamProtocol == util.ProtocolGemini && len(rawEvent) != 0 && len(bytes.TrimSpace(rawEvent)) == 0 {
			return nil, nil
		}
		if reqCtx.codeBuddyOAuth && len(rawEvent) > 0 {
			rawEvent = normalizeCodeBuddySSEEvent(rawEvent)
		}
		translatedRequestBody := reqCtx.transformPlan.TranslatedBody
		if reqCtx.antigravityOAuth {
			var providerEvent []byte
			if len(rawEvent) > 0 {
				if providerEvent = antigravitySSEData(rawEvent); providerEvent == nil {
					return nil, nil
				}
			}
			chunks, translateErr := translateAntigravityResponseStream(
				reqCtx.ctx,
				reqCtx.transformPlan.ClientProtocol,
				reqCtx.transformPlan.ResponseModel(),
				reqCtx.transformPlan.OriginalBody,
				reqCtx.transformPlan.TranslatedBody,
				providerEvent,
				&state,
			)
			if translateErr != nil {
				translationErr = translateErr
			}
			reqCtx.antigravityReplay.captureStream(chunks)
			recordTranslatedOutput(chunks)
			if err := commitTranslatedOutput(chunks); err != nil {
				return nil, err
			}
			return chunks, translateErr
		}
		chunks, err := s.protocolRegistry.TranslateResponseStream(
			reqCtx.ctx,
			reqCtx.transformPlan.UpstreamProtocol,
			reqCtx.transformPlan.ClientProtocol,
			reqCtx.transformPlan.ResponseModel(),
			reqCtx.transformPlan.OriginalBody,
			translatedRequestBody,
			rawEvent,
			&state,
		)
		if err != nil {
			translationErr = err
		}
		recordTranslatedOutput(chunks)
		if commitErr := commitTranslatedOutput(chunks); commitErr != nil {
			return nil, commitErr
		}
		return chunks, err
	}
	// Initialize optional tool validation state even when the upstream ends
	// before sending its first event. Native same-protocol streams stay untouched.
	if reqCtx.transformPlan.ClientProtocol == protocol.Codex && reqCtx.transformPlan.UpstreamProtocol != protocol.Codex {
		chunks, err := translateEvent(nil)
		if err == nil {
			err = writeSSEChunks(deferredWriter, chunks)
		}
		if err != nil {
			return nil, reqCtx.Duration().Seconds(), err
		}
	}
	streamBody := resp.Body
	if reqCtx.antigravityOAuth || upstreamProtocol == util.ProtocolGemini {
		streamBody = terminateAntigravitySSE(streamBody)
	}
	streamErr := streamTransformSSEEventsUntil(
		reqCtx.ctx,
		streamBody,
		deferredWriter,
		func(rawEvent []byte) error {
			parser.geminiFilterEvent = false
			parserEvent := rawEvent
			if reqCtx.codeBuddyOAuth {
				codeBuddyDone = bytes.Equal(sseEventData(parserEvent), sseDoneMarker)
				parserEvent = normalizeCodeBuddySSEEvent(parserEvent)
			}
			if reqCtx.antigravityOAuth {
				// 终态之后追加的后端错误不能把已完整送达的流改判为失败。
				if parser.IsStreamComplete() {
					payload := antigravityEventPayload(rawEvent)
					if _, failure := geminiSSEErrorPayload(string(payload)); failure.Exists() || isAntigravityErrorPayload(payload) {
						log.Printf("[WARN] ignored Antigravity error after stream completion: %s", payload)
						return nil
					}
				}
				var err error
				parserEvent, err = unwrapAntigravitySSEEvent(rawEvent)
				if err != nil || parserEvent == nil {
					return err
				}
			}
			if err := parser.Feed(parserEvent); err != nil {
				return err
			}
			if shouldMarkUpstreamFirstByte(parser) {
				markFirstStreamResponse(reqCtx, readStats)
			}
			if !deferredWriter.Committed() && parser.GetLastError() != nil && parser.geminiAbnormalFinish == "" {
				// Codex Chat may still hold text waiting for the message phase.
				// Let the translator release it before deciding whether to fail over.
				if (!codexToChat || !parser.HasStreamOutput()) &&
					(!parser.responsesSSE || sseErrorHasDetail(parser.GetLastError()) || parser.HasStreamOutput()) {
					return errAbortStreamBeforeWrite
				}
			}
			if !deferredWriter.Committed() {
				if promptBlockErr = translatedGeminiPromptBlockError(reqCtx, sseEventData(parserEvent)); promptBlockErr != nil {
					return errAbortStreamBeforeWrite
				}
			}
			return nil
		},
		func(rawEvent []byte) ([][]byte, error) {
			if parser.geminiFilterNotice != "" {
				if parser.geminiFilterEvent {
					pendingGeminiFilterEvent = bytes.Clone(rawEvent)
				}
				return nil, nil
			}
			pending := pendingGeminiFilterEvent
			pendingGeminiFilterEvent = nil
			if pending == nil || parser.GetLastError() != nil {
				return translateEvent(rawEvent)
			}
			chunks, err := translateEvent(pending)
			if err != nil {
				return chunks, err
			}
			next, err := translateEvent(rawEvent)
			return append(chunks, next...), err
		},
		func() bool {
			if parser.geminiErrorStatus != 0 || parser.geminiErrorUsage || parser.isEmptyOpenAIStreamEnd() {
				return true
			}
			if reqCtx.transformPlan.ClientProtocol == protocol.Gemini && parser.geminiAbnormalFinish == "" &&
				parser.GetLastError() != nil && (!parser.responsesSSE || sseErrorHasDetail(parser.GetLastError())) {
				return true
			}
			if reqCtx.codeBuddyOAuth {
				return codeBuddyDone
			}
			if parser.responsesSSE && reqCtx.transformPlan.ClientProtocol != protocol.Codex &&
				sseErrorHasDetail(parser.GetLastError()) {
				return true
			}
			terminalProtocol := parser.responsesSSE || reqCtx.transformPlan.UpstreamProtocol == protocol.Anthropic
			ended := terminalProtocol && parser.IsStreamEnded()
			if ended && parser.GetLastError() == nil && translatedComplete {
				// 协议正常终止：响应处理返回后、关闭上游前排空剩余正文，让 HTTP/1.1
				// 连接回到空闲池。错误事件、截断与取消不置位。
				reqCtx.upstreamStreamTerminated = true
			}
			return ended && (translatedComplete || parser.GetLastError() != nil)
		},
	)
	streamErr = parser.geminiFilterBlockError(streamErr)
	if streamErr == nil {
		parser.finalizeGeminiOutput()
	}

	// 上游已给出语义终态（如 finish_reason、stop_reason）时先补发终止事件，转换器据此完成收尾；
	// 之后的 Finalize 只拦截真正缺少终态的截断流。
	// 上游已报错时不替转换器伪造正常终态。
	if pending, ok := state.(interface{ HasPendingFinish() bool }); ok && streamErr == nil && pending.HasPendingFinish() {
		// 一个 Chat 候选已经结束时，其他 Gemini 候选仍可能有等待 usage 或 EOF 的结束原因。
		translatedComplete = false
	}
	terminator := synthesizedStreamTerminator(
		reqCtx.transformPlan.UpstreamProtocol,
		reqCtx.transformPlan.ClientProtocol,
		parser.IsStreamComplete(),
		translatedComplete,
		deferredWriter.Committed() || upstreamProtocol == util.ProtocolGemini && parser.HasStreamOutput(),
	)
	if terminator != nil && protocol.ResponseToolInputError(state) == nil && parser.GetLastError() == nil {
		chunks, doneErr := translateEvent(terminator)
		if writeErr := writeSSEChunks(deferredWriter, chunks); writeErr != nil && streamErr == nil {
			streamErr = writeErr
		} else if doneErr != nil {
			streamErr = doneErr
		}
	}
	// 传输错误、取消与上游错误事件保留原始错误，不改判为工具参数错误。
	if streamErr == nil && context.Cause(reqCtx.ctx) == nil && parser.GetLastError() == nil {
		chunks, finalizeErr := protocol.FinalizeResponseToolInput(state)
		if finalizeErr != nil {
			translationErr = finalizeErr
		}
		recordTranslatedOutput(chunks)
		if commitErr := commitTranslatedOutput(chunks); commitErr != nil {
			streamErr = commitErr
		} else if writeErr := writeSSEChunks(deferredWriter, chunks); writeErr != nil {
			streamErr = writeErr
		} else {
			streamErr = finalizeErr
		}
	}
	toolInputErr := protocol.ResponseToolInputError(state)

	abortedBeforeCommit := errors.Is(streamErr, errAbortStreamBeforeWrite) ||
		(streamErr == nil && !deferredWriter.Committed() && parser.GetLastError() != nil)
	if abortedBeforeCommit {
		streamErr = nil
	} else if !deferredWriter.Committed() {
		if streamErr == nil {
			return emptyOKResponseResult(reqCtx, resp, hdrClone, readStats, emptyStreamDetail(readStats))
		}
	}

	result := &fwResult{
		Status:            resp.StatusCode,
		UpstreamStatus:    resp.StatusCode,
		Header:            hdrClone,
		FirstByteTime:     responseFirstByteSec(reqCtx, readStats),
		BytesReceived:     readStats.totalBytes,
		ResponseCommitted: deferredWriter.Committed(),
	}
	result.InputTokens, result.OutputTokens, result.CacheReadInputTokens, result.CacheCreationInputTokens = parser.GetUsage()
	result.ResponseModel = parser.GetResponseModel()
	result.ReasoningTokens = parser.GetReasoningTokens()
	result.Cache5mInputTokens = parser.Cache5mInputTokens
	result.Cache1hInputTokens = parser.Cache1hInputTokens
	result.Cache30mInputTokens = parser.Cache30mInputTokens
	result.Cache12hInputTokens = parser.Cache12hInputTokens
	result.ServiceTier = parser.ServiceTier
	result.ToolCostUSD = parser.GetToolCostUSD()
	result.ThinkingEffort = parser.GetThinkingEffort()
	result.CodexHasCredits = parser.GetCodexHasCredits()
	if errors.Is(streamErr, util.ErrUpstreamPromptBlocked) {
		if result.ResponseCommitted {
			if writeErr := writeGeminiPromptBlockStreamError(w, reqCtx.transformPlan.ClientProtocol, responsesCursor, streamErr.Error()); writeErr != nil {
				return result, reqCtx.Duration().Seconds(), writeErr
			}
		}
		return result, reqCtx.Duration().Seconds(), streamErr
	}
	result.SSEErrorEvent = parser.GetLastError()
	adoptGeminiSSEErrorStatus(result, parser)
	if translatedError != nil && result.SSEErrorEvent == nil {
		result.SSEErrorEvent = translatedError
	}
	if result.ResponseCommitted && result.SSEErrorEvent != nil && translatedError == nil && parser.geminiErrorStatus == 0 &&
		parser.responsesSSE && reqCtx.ctx.Err() == nil {
		if reqCtx.transformPlan.ClientProtocol == protocol.Anthropic {
			writeAnthropicStreamErrorEvent(w, http.StatusInternalServerError, committedStreamFailureMessage(result.SSEErrorEvent))
		}
	}
	result.ResponsesTurnResult, result.HasResponsesTurnResult = parser.GetResponsesTurnResult()
	if reqCtx.transformPlan.ClientProtocol == protocol.Codex {
		result.ResponsesTurnResult, result.HasResponsesTurnResult = responsesCursor.turn, responsesCursor.turn.completedResponseID != ""
		result.ResponsesTurnResult.localResponseID = result.HasResponsesTurnResult && upstreamProtocol != util.ProtocolCodex
	}
	if (reqCtx.transformPlan.ClientProtocol == protocol.Codex || reqCtx.transformPlan.ClientProtocol == protocol.OpenAI) &&
		result.ResponseCommitted && !translatedComplete && translatedError == nil {
		result.UnterminatedStream = &responsesCursor
	}
	// Responses 客户端只认转换后的终态：上游已结束但工具参数残缺时转换器不发终态，仍算截断。
	upstreamComplete := parser.IsStreamComplete() &&
		(reqCtx.transformPlan.ClientProtocol != protocol.Codex || result.UnterminatedStream == nil)
	streamComplete := translationErr == nil && toolInputErr == nil && (upstreamComplete || translatedComplete)
	result.codeBuddyStreamComplete = reqCtx.codeBuddyOAuth && parser.IsStreamComplete()

	contentType := resp.Header.Get("Content-Type")
	diagMsg := buildStreamDiagnostics(streamErr, readStats, streamComplete, upstreamProtocol, contentType)
	if diagMsg == "" && streamErr == nil && !streamComplete && result.SSEErrorEvent == nil {
		diagMsg = translatedStreamTruncationDiagnostics(reqCtx.transformPlan.ClientProtocol, readStats, upstreamProtocol, contentType)
	}
	if diagMsg != "" {
		result.StreamDiagMsg = diagMsg
		log.Print(diagMsg)
	} else if streamComplete && streamErr != nil {
		streamErr = nil
	}
	if promptBlockErr != nil {
		return result, reqCtx.Duration().Seconds(), promptBlockErr
	}

	return result, reqCtx.Duration().Seconds(), streamErr
}

/**
 * @brief 向已提交的生成流追加过滤请求错误，保留客户端协议的终态结构
 * @param w 已提交的客户端响应
 * @param client 客户端协议
 * @param cursor Responses 流的 ID 与序号位置
 * @param message 上游过滤原因
 * @return JSON 编码或下游写入失败；成功返回 nil
 */
func writeGeminiPromptBlockStreamError(w http.ResponseWriter, client protocol.Protocol, cursor responsesStreamCursor, message string) error {
	errorBody := map[string]any{"type": "invalid_request_error", "code": "content_filter", "message": message}
	var payload any = map[string]any{"error": errorBody}
	var event string
	switch client {
	case protocol.Anthropic:
		event = "error"
		payload = anthropicErrorBody(http.StatusBadRequest, message)
	case protocol.Codex:
		event = "response.failed"
		payload = map[string]any{"type": event, "sequence_number": cursor.nextSequence, "response": map[string]any{
			"id": cursor.responseID, "object": "response", "status": "failed", "error": errorBody,
		}}
	case protocol.Gemini:
		return writeGeminiStreamError(w, http.StatusBadRequest, nil, message)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if event != "" {
		if _, err = fmt.Fprintf(w, "event: %s\n", event); err != nil {
			return err
		}
	}
	if _, err = fmt.Fprintf(w, "data: %s\n\n", encoded); err != nil {
		return err
	}
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	return nil
}

// translatedGeminiPromptBlockError 把 Gemini 拦截提示词的响应（没有 candidates，只有
// promptFeedback.blockReason）转成客户端错误。原生 Gemini 客户端能读 promptFeedback，照常透传；
// 跨协议转换后它只剩一条空的正常完成，客户端会把拦截当成模型无话可说（对齐 CLIProxyAPI
// 3f5d3a16）。拦截由提示词决定，按客户端错误返回，不冷却、不换渠道。
func translatedGeminiPromptBlockError(reqCtx *requestContext, payload []byte) error {
	if reqCtx.transformPlan.UpstreamProtocol != protocol.Gemini || reqCtx.transformPlan.ClientProtocol == protocol.Gemini {
		return nil
	}
	if candidates := gjson.GetBytes(payload, "candidates"); candidates.IsArray() && len(candidates.Array()) > 0 {
		return nil
	}
	reason := strings.TrimSpace(gjson.GetBytes(payload, "promptFeedback.blockReason").String())
	if reason == "" {
		return nil
	}
	if detail := strings.TrimSpace(gjson.GetBytes(payload, "promptFeedback.blockReasonMessage").String()); detail != "" {
		return fmt.Errorf("%w: %s - %s", util.ErrUpstreamPromptBlocked, reason, detail)
	}
	return fmt.Errorf("%w: %s", util.ErrUpstreamPromptBlocked, reason)
}

// isHTTP2StreamCloseError 判断是否是 HTTP/2 流关闭相关的错误
// 这类错误发生在数据传输完成后，不影响已传输的数据完整性
func isHTTP2StreamCloseError(err error) bool {
	if err == nil {
		return false
	}
	errStr := strings.ToLower(err.Error())
	return strings.Contains(errStr, "http2: response body closed") ||
		strings.Contains(errStr, "stream error:")
}

// peekUntilSSEOrLimit 增量探测 text/plain SSE，避免短流在上游不 EOF 时等待满 2KB。
func peekUntilSSEOrLimit(reader *bufio.Reader, limit int) bool {
	for n := 1; n <= limit; n++ {
		current, err := reader.Peek(n)
		matched, needMore := classifySSEPrefix(current)
		if matched {
			return true
		}
		if !needMore || err != nil {
			return false
		}
	}
	return false
}

// looksLikeSSE reports whether data already contains both an event: and a
// data: line prefix. This is stricter than classifySSEPrefix (which matches
// either field alone for incremental streaming probes) because looksLikeSSE
// operates on a buffered text/plain body where a lone "data:" could be normal
// JSON — requiring both fields avoids false positives in proxy_sse_parser.
func looksLikeSSE(data []byte) bool {
	hasEvent, hasData := false, false
	for len(data) > 0 {
		var line []byte
		if idx := bytes.IndexByte(data, '\n'); idx >= 0 {
			line = data[:idx]
			data = data[idx+1:]
		} else {
			line = data
			data = nil
		}
		line = bytes.TrimLeft(line, " \t\r")
		if bytes.HasPrefix(line, []byte("event:")) {
			hasEvent = true
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			hasData = true
		}
		if hasEvent && hasData {
			return true
		}
	}
	return false
}

func attachFirstByteDetector(
	reqCtx *requestContext,
	resp *http.Response,
	readStats *streamReadStats,
	observer *ForwardObserver,
) {
	resp.Body = &firstByteDetector{
		ReadCloser: resp.Body,
		stats:      readStats,
		requestStart: func() time.Time {
			if reqCtx == nil {
				return time.Time{}
			}
			return reqCtx.startTime
		}(),
		onFirstRead: func() {
			if (reqCtx.isStreaming || reqCtx.codeBuddyOAuth || reqCtx.openCodeFree) && resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return
			}
			if reqCtx.isStreaming || reqCtx.codeBuddyOAuth || reqCtx.openCodeFree {
				reqCtx.stopFirstByteTimer()
			}
			if readStats.firstByteSec == 0 {
				firstByteTime := positiveDuration(reqCtx.Duration())
				readStats.firstByteSec = firstByteTime.Seconds()
				readStats.clientFirstByteSec = readStats.firstByteSec
				if reqCtx.isStreaming && observer != nil && observer.OnFirstByteRead != nil {
					observer.OnFirstByteRead(firstByteTime)
				}
			}
		},
		onBytesRead: func(n int64) {
			reqCtx.touchStreamIdle()
			if observer != nil && observer.OnBytesRead != nil {
				observer.OnBytesRead(n)
			}
		},
	}
}

// markFirstStreamResponse 记录上游首个有效响应事件的时间。
// Responses 元数据也属于上游已返回数据，可以结束上游首字节计时；但此处
// 不通知客户端，因为 deferredResponseWriter 可能仍在缓冲，客户端尚未收到任何字节。
func markFirstStreamResponse(reqCtx *requestContext, readStats *streamReadStats) {
	if (!reqCtx.isStreaming && !reqCtx.codeBuddyOAuth && !reqCtx.openCodeFree) || readStats.firstByteSec > 0 {
		return
	}

	reqCtx.stopFirstByteTimer()
	readStats.firstByteSec = positiveDuration(reqCtx.Duration()).Seconds()
}

func markClientFirstByte(reqCtx *requestContext, readStats *streamReadStats, observer *ForwardObserver) {
	if reqCtx == nil || readStats == nil || !reqCtx.isStreaming || readStats.clientFirstByteSec > 0 {
		return
	}
	firstByteTime := positiveDuration(reqCtx.Duration())
	readStats.clientFirstByteSec = firstByteTime.Seconds()
	if observer != nil && observer.OnFirstByteRead != nil {
		observer.OnFirstByteRead(firstByteTime)
	}
}

func responseFirstByteSec(reqCtx *requestContext, readStats *streamReadStats) float64 {
	if readStats == nil {
		return 0
	}
	if reqCtx != nil && reqCtx.isStreaming {
		return readStats.clientFirstByteSec
	}
	return readStats.firstByteSec
}

func positiveDuration(d time.Duration) time.Duration {
	if d <= 0 {
		return time.Nanosecond
	}
	return d
}

/**
 * @brief 判断是否已收到有效上游响应以结束首字节等待。
 * @param parser 当前尝试的响应解析器。
 * @return 有错误、输出、终态或流元数据时为 true；单独心跳返回 false。
 */
func shouldMarkUpstreamFirstByte(parser usageParser) bool {
	return parser.GetLastError() != nil || parser.HasStreamOutput() ||
		parser.IsStreamComplete() || parser.HasStreamMetadata()
}

func shouldProbeSoftError(reqCtx *requestContext, resp *http.Response, upstreamProtocol string) bool {
	if resp.StatusCode != http.StatusOK || reqCtx.isStreaming {
		return false
	}
	if !shouldCheckSoftErrorForUpstreamProtocol(upstreamProtocol) {
		return false
	}
	ct := resp.Header.Get("Content-Type")
	return strings.Contains(ct, "text/plain") || strings.Contains(ct, "application/json")
}

/**
 * @brief 将 SSE 错误映射为代理失败状态，保留可重试零输出与明确上游状态。
 * @param body 上游或本地合成的 SSE 错误 JSON。
 * @return 对应 HTTP 状态或 596/597/599 内部错误状态。
 */
func classifySSEErrorStatus(body []byte) int {
	status, _ := websocketErrorStatusAndHeaders(body)
	return classifySSEErrorStatusWithEmbeddedStatus(body, status)
}

/**
 * @brief 应用通用 SSE 错误分类，同时保留已验证的上游业务状态。
 * @param body 上游或本地合成的 SSE 错误 JSON。
 * @param status 从错误帧提取的 HTTP 等价状态，未知时为 0。
 * @return 对应 HTTP 状态或 596/597/599 内部错误状态。
 */
func classifySSEErrorStatusWithEmbeddedStatus(body []byte, status int) int {
	if util.AccountQuotaErrorReason(body) != "" {
		return http.StatusTooManyRequests
	}
	// 加密内容失效与 HTTP 400 同属请求语义错误：按 400 才能触发同渠道修复重试，
	// 冷却也只限当前模型，而不是冷却整个 Key。内容拒绝按 400 才能让客户端看到请求错误。
	if util.IsContextLengthExceededError(body) || util.IsRequestContentRejection(status, body) || isInvalidEncryptedContentError(body) {
		return http.StatusBadRequest
	}
	if gjson.GetBytes(body, "error.code").String() == responsesWebsocketInterruptedCode {
		return util.StatusStreamIncomplete
	}
	if gjson.GetBytes(body, "error.code").String() == "gemini_zero_output" {
		return http.StatusBadGateway
	}
	if status >= 400 && status <= 599 {
		return status
	}
	if isResponsesForeignResourceError(body) {
		return http.StatusBadRequest
	}
	// Google 风格错误帧（Gemini / Antigravity）用数字 error.code 携带 HTTP 状态，
	// 以字符串 error.status 为结构特征；其他上游的数字 code 不可信，交给后面的分类。
	if code := gjson.GetBytes(body, "error.code"); code.Type == gjson.Number && code.Int() >= 400 && code.Int() <= 599 &&
		gjson.GetBytes(body, "error.status").Type == gjson.String {
		return int(code.Int())
	}
	if _, is1308 := util.ParseResetTimeFrom1308Error(body); is1308 {
		return util.StatusQuotaExceeded
	}
	if util.IsTransientCapacityError(body) || isSSERateLimitError(body) {
		return http.StatusTooManyRequests
	}
	return util.StatusSSEError
}

func isSSERateLimitError(body []byte) bool {
	var payload struct {
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
		// OpenAI Responses: error 嵌在 response.error
		Response struct {
			Error struct {
				Type string `json:"type"`
				Code string `json:"code"`
			} `json:"error"`
		} `json:"response"`
	}
	if err := sonic.Unmarshal(body, &payload); err != nil {
		return false
	}
	return isRateLimitErrorType(payload.Error.Type) ||
		isRateLimitErrorType(payload.Error.Code) ||
		isRateLimitErrorType(payload.Response.Error.Type) ||
		isRateLimitErrorType(payload.Response.Error.Code)
}

func isRateLimitErrorType(value string) bool {
	switch strings.ToLower(value) {
	case "rate_limit_error", "rate_limit_exceeded", "too_many_requests", "model_cooldown", "websocket_connection_limit_reached":
		return true
	default:
		return false
	}
}

/**
 * @brief 提取错误帧携带的 HTTP 状态与可转发响应头。
 * @param body SSE 或原生 WebSocket 错误帧 JSON。
 * @return 顶层 status/status_code 在 400–599 内的状态，否则为 0。
 * @return 经白名单过滤的响应头；无可转发头或正文不是合法 JSON 时为 nil。
 * @details 上游把 Retry-After、请求 ID、限流头放在不同层级，依次读 headers、body.headers、
 * error.headers、body.error.headers、response.error.headers；外层一旦出现同名头（不区分大小写），
 * 即使值为空也遮蔽内层。
 */
func websocketErrorStatusAndHeaders(body []byte) (int, http.Header) {
	if !gjson.ValidBytes(body) {
		return 0, nil
	}
	status := 0
	for _, path := range [...]string{"status", "status_code"} {
		if value := gjson.GetBytes(body, path); value.Type == gjson.Number && value.Int() != 0 {
			status = int(value.Int())
			break
		}
	}
	if status < 400 || status > 599 {
		status = 0
	}
	headers := make(http.Header)
	seen := make(map[string]struct{})
	for _, path := range [...]string{"headers", "body.headers", "error.headers", "body.error.headers", "response.error.headers"} {
		gjson.GetBytes(body, path).ForEach(func(key, value gjson.Result) bool {
			name := strings.TrimSpace(key.String())
			canonical := http.CanonicalHeaderKey(name)
			if _, shadowed := seen[canonical]; shadowed || name == "" {
				return true
			}
			seen[canonical] = struct{}{}
			if !isForwardableWebsocketErrorHeader(name) {
				return true
			}
			switch value.Type {
			case gjson.String:
				if v := strings.TrimSpace(value.Str); v != "" {
					headers.Set(name, v)
				}
			case gjson.Number, gjson.True, gjson.False:
				headers.Set(name, value.Raw)
			}
			return true
		})
	}
	if len(headers) == 0 {
		headers = nil
	}
	return status, headers
}

func isForwardableWebsocketErrorHeader(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch lower {
	case "retry-after", "retry-after-ms", "request-id", "x-request-id", "openai-request-id":
		return true
	default:
		return strings.HasPrefix(lower, "ratelimit-") || strings.HasPrefix(lower, "x-ratelimit-")
	}
}

func (s *Server) probeSoftErrorResponse(
	reqCtx *requestContext,
	resp *http.Response,
	hdrClone http.Header,
	cfg *model.Config,
	upstreamProtocol string,
	readStats *streamReadStats,
) (handled bool, res *fwResult, duration float64, err error) {
	if !shouldProbeSoftError(reqCtx, resp, upstreamProtocol) {
		return false, nil, 0, nil
	}

	ct := resp.Header.Get("Content-Type")
	buf := make([]byte, softErrorProbeSize)
	n, readErr := resp.Body.Read(buf)
	if readErr != nil && readErr != io.EOF {
		log.Printf("[WARN] 软错误检测读取失败: %v", readErr)
	}

	validData := buf[:n]
	if n > 0 && checkSoftError(validData, ct) {
		log.Printf("[WARN] [软错误检测] 渠道ID=%d, 响应200但疑似错误响应: %s", cfg.ID, truncateErr(safeBodyToString(validData)))
		resp.StatusCode = classifySSEErrorStatus(validData)
		prependToBody(resp, validData)
		res, duration, err = s.handleErrorResponse(reqCtx, resp, hdrClone, readStats, nil)
		if res != nil {
			res.UpstreamStatus = http.StatusOK
		}
		return true, res, duration, err
	}

	if n > 0 {
		prependToBody(resp, validData)
	}
	return false, nil, 0, nil
}

func emptyOKResponseResult(reqCtx *requestContext, resp *http.Response, hdrClone http.Header, readStats *streamReadStats, detail string) (*fwResult, float64, error) {
	duration := reqCtx.Duration().Seconds()
	err := fmt.Errorf("%w (200 OK %s)", util.ErrUpstreamEmptyResponse, detail)
	return &fwResult{
		Status:         resp.StatusCode,
		UpstreamStatus: resp.StatusCode,
		Header:         hdrClone,
		Body:           []byte(err.Error()),
		FirstByteTime:  responseFirstByteSec(reqCtx, readStats),
	}, duration, err
}

func isEmptyStreamOutput(parser usageParser, readStats *streamReadStats) bool {
	if readStats == nil || readStats.totalBytes == 0 {
		return true
	}
	return parser != nil && !parser.HasStreamOutput()
}

func emptyStreamDetail(readStats *streamReadStats) string {
	if readStats == nil || readStats.totalBytes == 0 {
		return "without response body"
	}
	return "without response content"
}

func probeEmptyOKResponse(reqCtx *requestContext, resp *http.Response, hdrClone http.Header, readStats *streamReadStats) (bool, *fwResult, float64, error) {
	if reqCtx.isStreaming || resp.StatusCode != http.StatusOK {
		return false, nil, 0, nil
	}

	if resp.Body == nil {
		res, duration, err := emptyOKResponseResult(reqCtx, resp, hdrClone, readStats, "with nil body")
		return true, res, duration, err
	}

	if resp.Header.Get("Content-Length") == "0" {
		res, duration, err := emptyOKResponseResult(reqCtx, resp, hdrClone, readStats, "with Content-Length: 0")
		return true, res, duration, err
	}

	var firstByte [1]byte
	n, readErr := resp.Body.Read(firstByte[:])
	if n > 0 {
		prependToBody(resp, firstByte[:n])
		return false, nil, 0, nil
	}
	if readErr == io.EOF {
		res, duration, err := emptyOKResponseResult(reqCtx, resp, hdrClone, readStats, "without response body")
		return true, res, duration, err
	}
	return false, nil, 0, nil
}

func invalidHTMLSuccessResponseResult(
	reqCtx *requestContext,
	resp *http.Response,
	hdrClone http.Header,
	readStats *streamReadStats,
) (*fwResult, float64, error) {
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, int64(config.DefaultMaxBodyBytes)))
	err := fmt.Errorf(
		"%w (HTTP %d Content-Type %q)",
		util.ErrUpstreamInvalidResponse,
		resp.StatusCode,
		resp.Header.Get("Content-Type"),
	)
	if readErr != nil {
		err = fmt.Errorf("%w: read body: %v", err, readErr)
	}
	return &fwResult{
		Status:         resp.StatusCode,
		UpstreamStatus: resp.StatusCode,
		Header:         hdrClone,
		Body:           body,
		FirstByteTime:  responseFirstByteSec(reqCtx, readStats),
		BytesReceived:  readStats.totalBytes,
	}, reqCtx.Duration().Seconds(), err
}

/**
 * @brief 处理上游响应，在下游提交前检测内置错误和显式成功响应冷却规则
 * @param reqCtx 请求上下文及超时控制
 * @param resp 上游响应，处理期间会包装 Body
 * @param w 下游响应写入端
 * @param upstreamProtocol 实际上游协议
 * @param cfg 当前渠道配置
 * @param _ 保留的 API Key 参数
 * @param observer 读取与首字节观测回调
 * @return 转发结果及未提交的错误结果
 * @return 请求耗时，单位秒
 * @return 读取、转换或写入错误；规则命中本身不返回 error
 */
func (s *Server) handleResponse(
	reqCtx *requestContext,
	resp *http.Response,
	w http.ResponseWriter,
	upstreamProtocol string,
	cfg *model.Config,
	_ string,
	observer *ForwardObserver,
) (*fwResult, float64, error) {
	hdrClone := resp.Header.Clone()
	readStats := &streamReadStats{}
	configuredRules, _ := s.effectiveChannelCooldownDetectionRules(cfg.CooldownDetectionRules)
	rules := cooldown.SuccessResponseDetectionRules(configuredRules, resp.StatusCode)
	if rules != nil && cfg.UsesOAuth() {
		rules.Rules = slices.DeleteFunc(rules.Rules, func(rule model.CooldownDetectionRule) bool {
			return rule.Scope == model.CooldownScopeKey
		})
		if rules.IsEmpty() {
			rules = nil
		}
	}
	var probeBody *successProbeBody
	if rules != nil {
		probeBody = &successProbeBody{ReadCloser: resp.Body}
		// Cancellation closes only the upstream; probe state belongs to this goroutine.
		resp.Body = readerWithCloser{Reader: probeBody, Closer: resp.Body}
		defer func() { _ = probeBody.Close() }()
	}

	attachFirstByteDetector(reqCtx, resp, readStats, observer)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return s.handleErrorResponse(reqCtx, resp, hdrClone, readStats, configuredRules)
	}
	if looksLikeHTMLResponse(resp.Header.Get("Content-Type"), "") {
		log.Printf(
			"[WARN] 渠道ID=%d 返回 HTTP %d HTML 页面，拒绝作为 API 成功响应",
			cfg.ID,
			resp.StatusCode,
		)
		return invalidHTMLSuccessResponseResult(reqCtx, resp, hdrClone, readStats)
	}

	if handled, res, duration, err := probeEmptyOKResponse(reqCtx, resp, hdrClone, readStats); handled {
		return res, duration, err
	}

	if handled, res, duration, err := s.probeSoftErrorResponse(reqCtx, resp, hdrClone, cfg, upstreamProtocol, readStats); handled {
		return res, duration, err
	}
	var filtered *oauthQuotaResponseWriter
	if hideOAuthQuota(cfg) {
		filtered = &oauthQuotaResponseWriter{ResponseWriter: w, streaming: reqCtx.isStreaming}
		w = filtered
	}
	if rules != nil {
		if reqCtx.isStreaming {
			w = wrapStreamResponseWriter(w, readStats, reqCtx.startTime)
			prepareResponsesHTTPStream(reqCtx, resp, w, upstreamProtocol)
		}
		if res := probeConfiguredSuccessResponse(reqCtx, resp, probeBody, rules, readStats, upstreamProtocol); res != nil {
			return res, reqCtx.Duration().Seconds(), nil
		}
	}

	result, duration, err := s.handleSuccessResponse(reqCtx, resp, hdrClone, w, upstreamProtocol, readStats, observer)
	if filtered != nil {
		if finishErr := filtered.finish(); finishErr != nil && err == nil {
			err = finishErr
		}
	}
	return result, duration, err
}

// ============================================================================
// 核心转发函数
// ============================================================================

type nativeCodexWebsocketAttempt struct {
	effortPinned                bool ///< 等级由自动判断或模型后缀指定，须覆盖上游历史中的会话更新。
	session                     *codexUpstreamWebsocketSession
	incrementalBody             []byte
	incrementalBodyRulesApplied bool
	initialPrewarm              bool ///< 握手失败后改用下游本地预热，不发送 HTTP。
}

/**
 * @brief 首轮预热遇到原生 WebSocket 握手失败，HTTP 降级应由下游本地处理。
 */
var errResponsesWebsocketPrewarmHTTPFallback = errors.New("responses websocket prewarm needs local HTTP fallback")

/**
 * @brief 执行一次协议转换与上游转发，支持原生 Responses WebSocket 会话和已最终化的重试正文。
 * @param ctx 请求上下文；取消时终止本次转发。
 * @param cfg 本次选择的渠道配置。
 * @param apiKey KeySelector 已选中的上游凭据。
 * @param method 客户端 HTTP 方法。
 * @param plan 包含调用方原文、实际转换输入与上下游协议的请求计划。
 * @param hdr 调用方请求头。
 * @param rawQuery 调用方原始查询参数。
 * @param baseURL 本次选择的上游地址。
 * @param w 下游响应写入器。
 * @param observer 转发观测器；nil 表示不额外观测。
 * @param native 原生 Codex WebSocket 尝试；nil 时使用 HTTP。
 * @param executionIdentity 本轮工具与会话映射使用的执行身份。
 * @param translatedRequestOverride 已生成的上游正文；nil 时按计划转换。
 * @param replayBodyRulesApplied 是否重放已应用渠道规则的 wire 正文。
 * @param wireAliases 重试沿用的工具别名映射。
 * @return 转发结果；请求构造或转换失败时可能为 nil。
 * @return 本次转发耗时，单位秒；发送前失败时为零。
 * @return 转换、构造、传输或响应处理失败时返回错误；无法表示的跨协议请求包含 protocol.RequestTranslationError。
 * @note 可能写入下游响应，转发结束时清理本次请求上下文。
 */
func (s *Server) forwardOnceAsyncWithNativeCodexWebsocket(
	ctx context.Context,
	cfg *model.Config,
	apiKey string,
	method string,
	plan protocol.TransformPlan,
	hdr http.Header,
	rawQuery string,
	baseURL string,
	w http.ResponseWriter,
	observer *ForwardObserver,
	native *nativeCodexWebsocketAttempt,
	executionIdentity string,
	translatedRequestOverride []byte,
	replayBodyRulesApplied bool,
	wireAliases upstreamWireAliases,
	requireFastFallback bool,
) (*fwResult, float64, error) {
	clientBody := plan.OriginalBody
	var compaction *responsesCompactionRequest
	if plan.ClientProtocol == protocol.Codex {
		expanded, err := expandResponsesCompaction(plan.TranslatedBody)
		if err != nil {
			return nil, 0, &protocol.RequestTranslationError{From: plan.ClientProtocol, To: plan.UpstreamProtocol, Err: err}
		}
		plan.TranslatedBody = expanded
		if plan.NeedsTransform && hasForeignResponsesCompaction(expanded) {
			return nil, 0, &protocol.RequestTranslationError{From: plan.ClientProtocol, To: plan.UpstreamProtocol, Err: errForeignResponsesCompaction}
		}
		if native != nil {
			incremental, err := expandResponsesCompaction(native.incrementalBody)
			if err != nil {
				return nil, 0, &protocol.RequestTranslationError{From: plan.ClientProtocol, To: plan.UpstreamProtocol, Err: err}
			}
			copyAttempt := *native
			copyAttempt.incrementalBody = incremental
			native = &copyAttempt
		}
		if plan.NeedsTransform && responsesCompactionRequested(plan.OriginalPath, clientBody) {
			compaction = &responsesCompactionRequest{
				stream:          plan.Streaming,
				compactEndpoint: strings.HasSuffix(strings.TrimRight(plan.OriginalPath, "/"), "/responses/compact"),
			}
			summarySource := plan.TranslatedBody
			if translatedRequestOverride != nil {
				// An in-place retry already has a finalized summary wire body.
				summarySource = clientBody
			}
			summary, err := prepareResponsesCompactionSummary(summarySource)
			if err != nil {
				return nil, 0, &protocol.RequestTranslationError{From: plan.ClientProtocol, To: plan.UpstreamProtocol, Err: err}
			}
			plan.OriginalBody = summary
			plan.TranslatedBody = summary
			plan.Streaming = false
			plan.UpstreamPath = buildCodexResponsesPath()
		}
	}
	if plan.ClientProtocol == protocol.Codex && plan.NeedsTransform &&
		strings.TrimSpace(gjson.GetBytes(plan.TranslatedBody, "previous_response_id").String()) != "" {
		return nil, 0, &protocol.RequestTranslationError{
			From: plan.ClientProtocol, To: plan.UpstreamProtocol,
			Err: errResponsesPreviousResponseUnavailable,
		}
	}
	// 1. 创建请求上下文（处理超时）
	openCodePath := plan.UpstreamPath
	if plan.NeedsTransform {
		switch plan.UpstreamProtocol {
		case protocol.OpenAI:
			openCodePath = buildOpenAIChatPath()
		case protocol.Anthropic:
			openCodePath = buildAnthropicMessagesPath()
		case protocol.Codex:
			openCodePath = buildCodexResponsesPath()
		case protocol.Gemini:
			openCodePath = buildGeminiGeneratePath(plan.RequestModel(), plan.Streaming)
		}
	}
	openCodeFree := isOpenCodeFreeRequest(cfg, baseURL, plan.UpstreamProtocol, openCodePath, plan.RequestModel())
	upstreamStreaming := isStreamingRequest(plan.UpstreamPath, plan.TranslatedBody) || isCodeBuddyChatRequest(cfg, plan.UpstreamProtocol) || isQoderChatRequest(cfg, plan.UpstreamProtocol) || isAccioChatRequest(cfg, plan.UpstreamProtocol) || openCodeFree
	if cfg.UsesAntigravityOAuth() {
		// Antigravity 的重放信封不含 stream 字段，流式意图保留在转换计划中。
		upstreamStreaming = plan.Streaming
	}
	ctx = anthropicTranslationFor(cfg, baseURL, plan).apply(ctx)
	reqCtx := newRequestContextForStreaming(ctx, upstreamStreaming, s.resolveProtocolTimeouts(plan))
	if isCodeBuddyChatRequest(cfg, plan.UpstreamProtocol) || isQoderChatRequest(cfg, plan.UpstreamProtocol) || isAccioChatRequest(cfg, plan.UpstreamProtocol) || openCodeFree {
		reqCtx.isStreaming = plan.Streaming
	}
	reqCtx.openCodeFree = openCodeFree
	reqCtx.responsesCompaction = compaction
	reqCtx.transformPlan = plan
	reqCtx.clientProtocol = plan.ClientProtocol
	reqCtx.upstreamProtocol = plan.UpstreamProtocol
	reqCtx.originalBody = clientBody
	reqCtx.translatedBody = plan.TranslatedBody
	reqCtx.originalModel = plan.ResponseModel()
	reqCtx.antigravityOAuth = cfg.UsesAntigravityOAuth()
	reqCtx.anthropicClaudeCodeWire = translatedRequestOverride != nil &&
		isAnthropicClaudeCodeMessagesRequest(cfg, plan.UpstreamProtocol, plan.UpstreamPath)
	reqCtx.replayBodyRulesApplied = replayBodyRulesApplied
	reqCtx.requireFastFallback = requireFastFallback
	reqCtx.openCodeResponses = wireAliases.openCode
	reqCtx.xaiTools = wireAliases.xaiTools
	reqCtx.anthropicToolAliases = wireAliases.anthropicTools
	reqCtx.executionIdentity = executionIdentity
	defer reqCtx.cleanup() // [INFO] 统一清理：定时器 + context（总是安全）

	if cfg.UsesAntigravityOAuth() {
		reqCtx.antigravityReplay = s.antigravityReplay.begin(cfg, plan.RequestModel(), baseURL, hdr, plan.OriginalBody, plan.ClientProtocol)
		defer reqCtx.antigravityReplay.close()
		var translatedBody []byte
		if translatedRequestOverride != nil {
			translatedBody = translatedRequestOverride
		} else {
			var err error
			translatedBody, err = translateAntigravityRequest(
				plan.ClientProtocol,
				plan.RequestModel(),
				reqCtx.antigravityReplay.restore(plan.TranslatedBody),
				plan.Streaming,
			)
			if err != nil {
				return nil, 0, fmt.Errorf("translate Antigravity request for channel %d: %w", cfg.ID, err)
			}
		}
		plan.TranslatedBody = translatedBody
		plan.UpstreamPath = buildGeminiGeneratePath(plan.RequestModel(), plan.Streaming)
		reqCtx.transformPlan = plan
		reqCtx.translatedBody = translatedBody
	} else if plan.NeedsTransform {
		translatedBody := plan.TranslatedBody
		if translatedRequestOverride != nil {
			translatedBody = translatedRequestOverride
		} else {
			if plan.ClientProtocol == protocol.Codex && plan.UpstreamProtocol != protocol.Codex {
				translatedBody = rewriteCodexMultiAgentV2Input(hdr, translatedBody)
				if codexMultiAgentV2Enabled(hdr) && len(codexSpawnAgentToolPaths(translatedBody)) > 0 {
					translatedBody = prepareCodexMultiAgentV2Tools(
						hdr, translatedBody, s.codexMultiAgentV2Models(reqCtx.ctx),
					)
				}
			}
			translationSource := translatedBody
			var err error
			translatedBody, err = s.protocolRegistry.TranslateRequestWithContext(
				reqCtx.ctx,
				plan.ClientProtocol,
				plan.UpstreamProtocol,
				plan.RequestModel(),
				translatedBody,
				plan.Streaming,
			)
			if err != nil {
				return nil, 0, fmt.Errorf("translate request for channel %d: %w", cfg.ID, err)
			}
			if plan.UpstreamProtocol == protocol.Anthropic {
				translatedBody = preserveAnthropicConvertedEffort(translatedBody, translationSource, plan.RequestModel())
			}
		}
		plan.TranslatedBody = translatedBody
		switch plan.UpstreamProtocol {
		case protocol.Gemini:
			plan.UpstreamPath = buildGeminiGeneratePath(plan.RequestModel(), plan.Streaming)
		case protocol.Anthropic:
			plan.UpstreamPath = buildAnthropicMessagesPath()
		case protocol.OpenAI:
			plan.UpstreamPath = buildOpenAIChatPath()
		case protocol.Codex:
			plan.UpstreamPath = buildCodexResponsesPath()
		}
		reqCtx.transformPlan = plan
		reqCtx.translatedBody = translatedBody
	}
	reqCtx.accioOAuth = isAccioChatRequest(cfg, plan.UpstreamProtocol)
	reqCtx.qoderOAuth = isQoderChatRequest(cfg, plan.UpstreamProtocol)
	reqCtx.codeBuddyOAuth = isCodeBuddyChatRequest(cfg, plan.UpstreamProtocol)
	reqCtx.responsesSSEUpstreamNonStream = !plan.Streaming &&
		(isCodexOAuthResponsesRequest(cfg, plan.UpstreamProtocol, plan.UpstreamPath) ||
			isXAIOAuthResponsesRequest(cfg, plan.UpstreamProtocol, plan.UpstreamPath))

	// 2. 构建上游请求
	// 正文切片从不原地改写，各阶段直接共用；克隆会让大正文在整个流式期间多占一份。
	replaySourceBody := reqCtx.transformPlan.TranslatedBody
	req, err := s.buildProxyRequest(reqCtx, cfg, apiKey, method, reqCtx.transformPlan.TranslatedBody, hdr, rawQuery, reqCtx.transformPlan.UpstreamPath, baseURL)
	if err != nil {
		return nil, 0, err
	}
	httpReq := req
	replayBody := reqCtx.transformPlan.TranslatedBody

	// 2.5 发送请求。原生 Codex WS 会在持锁后决定发送增量请求还是完整回放请求。
	var resp *http.Response
	var rawTransportBody io.ReadCloser
	var sentBody []byte
	var zaiRepairBody []byte
	var wsReplayBody []byte
	var nativeUsageEffort *codexWebsocketUsageEffort
	usedNativeWebsocket := false
	// HTTP 上游请求在返回前跟随 reqCtx 取消；读到终止事件后摘离，后台排空不被随后的取消打断。
	// 从 req.Context() 派生，保留构建阶段挂上的请求值（如 Z.ai 套餐标记）。
	upstreamCtx, detachUpstream := newDetachableUpstreamContext(req.Context())
	if (reqCtx.codeBuddyOAuth || reqCtx.qoderOAuth) && reqCtx.streamIdleTimer != nil {
		upstreamCtx = context.WithValue(upstreamCtx, inferenceProbeReadKey{}, reqCtx.touchStreamIdle)
	}
	if native != nil && native.session != nil {
		wsReplayBody = stripInjectedCodexOAuthInstructionsForWebsocket(
			cfg, replaySourceBody, replayBody,
		)
		replayReq := cloneRequestWithBody(httpReq, wsReplayBody)
		// 规则删掉的头会从客户端头补回，补回值也必须是账号作用域映射后的。
		wsHeaderSource := hdr
		if namespace := codexAccountIdentityNamespace(cfg); namespace != "" {
			wsHeaderSource = hdr.Clone()
			scopeCodexAccountIdentityHeaders(wsHeaderSource, namespace)
		}
		prepareCodexWebsocketInputHeaders(replayReq.Header, wsHeaderSource, cfg.HeaderRules())
		incrementalSourceBody := native.incrementalBody
		// The replay request and the incremental request do not necessarily share
		// the same body provenance. A retry replay is built from an already
		// finalized wire body, while native.incrementalBody is the normalized
		// session body and may still need channel BodyRules. Keep the state local
		// to this build so the replay flag cannot suppress incremental rules.
		incrementalReq, errBuild := func() (*http.Request, error) {
			previous := reqCtx.replayBodyRulesApplied
			reqCtx.replayBodyRulesApplied = native.incrementalBodyRulesApplied
			defer func() { reqCtx.replayBodyRulesApplied = previous }()
			return s.buildProxyRequest(
				reqCtx, cfg, apiKey, method, incrementalSourceBody, hdr, rawQuery,
				reqCtx.transformPlan.UpstreamPath, baseURL,
			)
		}()
		if errBuild != nil {
			return nil, 0, errBuild
		}
		prepareCodexWebsocketInputHeaders(incrementalReq.Header, wsHeaderSource, cfg.HeaderRules())
		// buildProxyRequest applies body rules and prompt_cache_key; send the
		// resulting wire body, not the pre-normalized caller input.
		incrementalBody := stripInjectedCodexOAuthInstructionsForWebsocket(
			cfg, incrementalSourceBody, reqCtx.transformPlan.TranslatedBody,
		)
		incrementalReq = cloneRequestWithBody(incrementalReq, incrementalBody)
		nativeUsageEffort = &codexWebsocketUsageEffort{pinned: native.effortPinned}
		resp, req, sentBody, err = s.doCodexWebsocketRequest(
			reqCtx.ctx, cfg, native.session,
			replayReq, wsReplayBody, incrementalReq, incrementalBody,
			baseURL, nativeUsageEffort,
		)
		var handshakeFailure string
		switch {
		case err != nil && isCodexWebsocketHandshakeFallbackError(err):
			handshakeFailure = err.Error()
		case err == nil && resp != nil && (resp.StatusCode < 200 || resp.StatusCode >= 300):
			// A concrete HTTP response here is a rejected WebSocket handshake. The
			// selected channel may still support the ordinary Responses HTTP endpoint.
			s.persistCodexPassiveUsage(reqCtx.ctx, cfg, resp, gjson.GetBytes(sentBody, "model").String())
			_ = resp.Body.Close()
			handshakeFailure = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		if handshakeFailure != "" {
			nativeUsageEffort = nil
			if cause := context.Cause(reqCtx.ctx); cause != nil {
				return s.handleRequestError(reqCtx, cfg, cause)
			}
			if native.initialPrewarm {
				return nil, 0, errResponsesWebsocketPrewarmHTTPFallback
			}
			log.Printf("[INFO] 渠道 %d WebSocket 握手失败 (%s)，同 Key/URL 回退 HTTP", cfg.ID, handshakeFailure)
			sentBody = responsesBodyForHTTPTransport(cfg, plan, replayBody)
			req = cloneRequestWithBody(httpReq.WithContext(upstreamCtx), sentBody)
			resp, err = s.doUpstreamRequest(cfg, req)
		} else {
			usedNativeWebsocket = err == nil && resp != nil
		}
	} else {
		sentBody = responsesBodyForHTTPTransport(cfg, plan, replayBody)
		req = cloneRequestWithBody(req.WithContext(upstreamCtx), sentBody)
		resp, err = s.doUpstreamRequest(cfg, req)
	}
	// 后移的套餐最终化仍遵守隐私失败先于 Debug 与外发统计的契约。
	if isPrivacyRequestError(err) {
		return nil, reqCtx.Duration().Seconds(), err
	}
	req, sentBody, zaiRepairBody = captureZAIForwardRequest(cfg, resp, req, sentBody)

	if observer != nil && observer.OnUpstreamWebsocket != nil {
		observer.OnUpstreamWebsocket(usedNativeWebsocket)
	}
	if resp != nil {
		// 原始 transport body 须在任何包装（Codex 额度采样、解压、Debug 捕获）之前留档：
		// 终止事件后排空的是 HTTP 分帧层剩余字节，经包装层读不到 chunked 结尾。只有 HTTP/1.x
		// 提前关闭会丢连接；HTTP/2 关闭只重置单个 stream，无需排空。
		if !usedNativeWebsocket && resp.ProtoMajor == 1 {
			rawTransportBody = resp.Body
		}
		s.persistCodexPassiveUsage(reqCtx.ctx, cfg, resp, gjson.GetBytes(sentBody, "model").String())
		s.persistAnthropicPassiveUsage(cfg, resp)
		// Claude Code 的 Accept-Encoding 声明了 br/zstd；请求显式带了该头时 Go transport
		// 连 gzip 都不自动解。Messages 与 count_tokens 的模拟头都会发它——发了那个头
		// 就得负责解码。
		if err == nil && req != nil && runtimeUpstreamProtocol(reqCtx) == string(protocol.Anthropic) &&
			anthropicHeaderValue(req.Header, "Accept-Encoding") != "" {
			err = decodeAnthropicResponse(resp)
		}
	}
	if req != nil {
		reqCtx.translatedBody = sentBody
		reqCtx.transformPlan.TranslatedBody = sentBody
	}

	// 2.6 Debug捕获：记录真正发出的请求，而不是未采用的 replay/incremental 候选。
	debugReq := req
	if cfg.UsesCodeBuddyOAuth() && resp != nil && resp.Request != nil {
		debugReq = resp.Request
	}
	debugBody := sentBody
	var websocketDebug codexWebsocketDebugSnapshot
	debugEnabled := s.configService.GetBool("debug_log_enabled", false)
	if debugEnabled && cfg.UsesAntigravityOAuth() && resp != nil && resp.Request != nil && antigravityauth.IsAICodeURL(resp.Request.URL.String()) {
		debugReq = resp.Request
		if wire, err := debugReq.GetBody(); err == nil {
			debugBody, _ = io.ReadAll(io.LimitReader(wire, int64(config.DefaultMaxBodyBytes)))
			_ = wire.Close()
		}
	}
	if usedNativeWebsocket && req != nil && debugEnabled {
		websocketDebug = native.session.debugSnapshot()
		debugReq = req.Clone(req.Context())
		if websocketDebug.RequestHeaders != nil {
			debugReq.Header = websocketDebug.RequestHeaders.Clone()
		}
		if wsURL, errURL := codexWebsocketURL(req.URL.String()); errURL == nil {
			if parsedURL, errParse := url.Parse(wsURL); errParse == nil {
				debugReq.URL = parsedURL
			}
		}
		debugReq.Method = "WEBSOCKET"
		if wireBody, errWire := buildCodexWebsocketRequestBody(sentBody); errWire == nil {
			debugBody = wireBody
		}
	}
	dc := s.captureDebugRequest(debugReq, debugBody)
	dc.captureUpstreamError(err)
	if reqCtx.transformPlan.NeedsTransform || reqCtx.antigravityOAuth || reqCtx.xaiResponses || reqCtx.openCodeResponses != nil {
		originalReqURL := reqCtx.transformPlan.OriginalPath
		if rawQuery != "" {
			separator := "?"
			if strings.Contains(originalReqURL, "?") {
				separator = "&"
			}
			originalReqURL += separator + rawQuery
		}
		dc.markProtocolTransform(originalReqURL, hdr, reqCtx.transformPlan.OriginalBody)
	}
	if observer != nil && observer.OnDebugCapture != nil {
		observer.OnDebugCapture(dc)
	}

	if err != nil && (errors.Is(err, ErrChannelRPMExceeded) || errors.Is(err, ErrChannelConcurrencyExceeded)) {
		return nil, reqCtx.Duration().Seconds(), err
	}
	privacyMasked := privacySessionFromContext(ctx).CountSent(sentBody)
	// 此后只经 reqCtx.translatedBody 引用发送体，响应提交时才能释放。
	sentModel := gjson.GetBytes(sentBody, "model").String()
	var httpSentEffort codexSentEffort
	if nativeUsageEffort == nil && reqCtx.upstreamProtocol == protocol.Codex {
		httpSentEffort.update = strings.Clone(lastCodexConfigurationUpdateEffort(parseJSONBytesNoCopy(sentBody)))
	}
	loggedEffort := func(echo string) string {
		if nativeUsageEffort != nil {
			if sent := nativeUsageEffort.sent.Load(); sent != nil {
				return sent.logged(echo)
			}
		}
		return httpSentEffort.logged(echo)
	}

	// [INFO] 修复（2025-12）：客户端取消时主动关闭 response body，立即中断上游传输
	// 问题：streamCopy 中的 Read 阻塞时，无法立即响应 context 取消，上游继续生成完整响应
	// 解决：使用 Go 1.21+ context.AfterFunc 替代手动 goroutine（零泄漏风险）
	//   - HTTP/1.1: 关闭 TCP 连接 → 上游收到 RST，立即停止发送
	//   - HTTP/2: 发送 RST_STREAM 帧 → 取消当前 stream（不影响同连接的其他请求）
	// 效果：避免 AI 流式生成场景下，用户点"停止"后上游仍生成数千 tokens 的浪费
	if resp != nil {
		// Debug捕获：在 resp.Body 被其他层包装前，用 TeeReader 旁路捕获响应体
		dc.wrapResponseBody(resp)

		// 注意：resp.Body 后续会被包装（例如 firstByteDetector）。
		// 因此需要先把 body 封装成“稳定引用”，避免取消 goroutine 与包装赋值发生 data race。
		body := &onceCloseReadCloser{ReadCloser: resp.Body}
		resp.Body = body

		// 正常返回时关闭（Close 幂等，允许与 AfterFunc 并发触发）。此 defer 晚于 AfterFunc
		// 注销执行；上游已终止且摘离成功时转后台排空，不推迟客户端收尾。
		defer func() {
			if reqCtx.upstreamStreamTerminated && rawTransportBody != nil && detachUpstream() {
				go drainAndCloseTerminatedUpstreamBody(rawTransportBody, resp.Body)
				return
			}
			_ = resp.Body.Close()
		}()

		// [INFO] 使用 context.AfterFunc 监听请求取消/超时（Go 1.21+，标准库保证无泄漏）
		// 必须监听 reqCtx.ctx（而非父 ctx），否则 nonStreamTimeout/firstByteTimeout 触发时无法强制打断阻塞 Read。
		stop := context.AfterFunc(reqCtx.ctx, func() { _ = body.Close() })
		defer stop() // 取消注册（请求正常结束时避免内存泄漏）
	}

	if err != nil {
		// 请求取消时，出站传输可能先报连接错误，再观察到取消原因。
		if cause := context.Cause(reqCtx.ctx); cause != nil {
			err = cause
		}
		errRes, errDur, errErr := s.handleRequestError(reqCtx, cfg, err)
		dc.captureUpstreamError(errErr)
		if errRes != nil {
			errRes.ThinkingEffort = loggedEffort(errRes.ThinkingEffort)
			annotateZAIForwardResult(cfg, errRes, resp, sentModel, err)
			errRes.DebugData, errRes.PrivacyMasked = dc.buildEntry(resp), privacyMasked
			if usedNativeWebsocket {
				annotateNativeWebsocketDebug(errRes.DebugData, websocketDebug)
			}
		}
		return errRes, errDur, errErr
	}

	tagCodexTurnStateHeader(resp.Header, codexAccountIdentityNamespace(cfg))

	// 4. 处理响应(传递upstreamProtocol用于精确识别usage格式,传递渠道信息用于日志记录,传递观测回调)
	var res *fwResult
	var duration float64
	cancelableWriter, stopWrites := newCancelableResponseWriter(reqCtx.ctx, w)
	defer stopWrites()
	var responseWriter http.ResponseWriter = cancelableWriter
	if (reqCtx.transformPlan.NeedsTransform || reqCtx.antigravityOAuth || reqCtx.xaiResponses || reqCtx.openCodeResponses != nil) && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		responseWriter = dc.wrapTranslatedResponseWriter(cancelableWriter)
	}
	res, duration, err = s.handleResponse(reqCtx, resp, responseWriter, string(reqCtx.upstreamProtocol), cfg, apiKey, observer)
	if res != nil {
		res.ThinkingEffort = loggedEffort(res.ThinkingEffort)
		res.RetryStrategy = reqCtx.anthropicThinkingOmitStrategy
		annotateZAIForwardResult(cfg, res, resp, sentModel, nil)
	}
	reqCtx.antigravityReplay.finish(res, err)
	if res != nil && (res.Status == http.StatusBadRequest || res.Status == http.StatusNotFound ||
		res.Status == http.StatusBadGateway && isCodexEncryptedFunctionOutputError(res.Body) ||
		!res.ResponseCommitted && len(res.SSEErrorEvent) > 0) {
		repairBody := reqCtx.translatedBody
		if len(zaiRepairBody) > 0 {
			repairBody = zaiRepairBody
		}
		res.upstreamRequestBody = repairBody
		if usedNativeWebsocket {
			res.upstreamReplayBody = wsReplayBody
		}
		res.wireAliases = upstreamWireAliases{openCode: reqCtx.openCodeResponses, xaiTools: reqCtx.xaiTools, anthropicTools: reqCtx.anthropicToolAliases}
	}
	if usedNativeWebsocket {
		// Reconnects happen while handleResponse drains the upstream frames. Take
		// the final snapshot here so the persisted debug log describes the actual
		// transport lifecycle instead of the state immediately after the first dial.
		websocketDebug = native.session.debugSnapshot()
	}
	var reconnectFallbackErr *codexWebsocketHTTPFallbackError
	if err != nil && usedNativeWebsocket && res != nil && !res.ResponseCommitted && reqCtx.ctx.Err() == nil &&
		errors.As(err, &reconnectFallbackErr) {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if native.initialPrewarm {
			return nil, duration, errResponsesWebsocketPrewarmHTTPFallback
		}
		log.Printf("[INFO] 渠道 %d WebSocket 重连握手失败，同 Key/URL 回退 HTTP: %v", cfg.ID, reconnectFallbackErr)
		return s.forwardOnceAsyncWithNativeCodexWebsocket(
			ctx, cfg, apiKey, method, plan, hdr, rawQuery, baseURL, w, observer, nil, executionIdentity, nil,
			false, upstreamWireAliases{}, requireFastFallback,
		)
	}
	if res != nil {
		res.UpstreamWebsocket = usedNativeWebsocket
		res.CodexHasCredits = cfg.UsesCodexOAuth() && res.CodexHasCredits
		res.RateCard = openAIRateCard(cfg.UsesCodexOAuth(), res.CodexHasCredits)
		var transportErr *codexWebsocketTransportError
		res.UpstreamWebsocketTransportFailure = usedNativeWebsocket && errors.As(err, &transportErr)
	}

	// [FIX] 2025-12: 流式传输过程中首字节超时的错误修正
	// 场景：响应头已收到(200 OK)，但在读取响应体时超时定时器触发
	// 此时 streamCopy 返回 context.Canceled，但实际原因是首字节超时
	// 需要将错误包装为 ErrUpstreamFirstByteTimeout，确保正确分类和日志记录
	if err != nil && reqCtx.firstByteTimeoutTriggered() {
		timeoutMsg := fmt.Sprintf("upstream first byte timeout after %.2fs", duration)
		timeout := reqCtx.firstByteTimeout
		if timeout == 0 {
			timeout = s.firstByteTimeout
		}
		if timeout > 0 {
			timeoutMsg = fmt.Sprintf("%s (threshold=%v)", timeoutMsg, timeout)
		}
		err = fmt.Errorf("%s: %w", timeoutMsg, util.ErrUpstreamFirstByteTimeout)
		res.Status = util.StatusFirstByteTimeout
		log.Printf("[TIMEOUT] [上游首字节超时-流传输中断] 渠道ID=%d, 阈值=%v, 实际耗时=%.2fs", cfg.ID, timeout, duration)
	} else if err != nil && reqCtx.streamTimeoutTriggered() {
		err = reqCtx.streamTimeoutError(duration)
		if res != nil {
			res.Status = util.StatusStreamIncomplete
		}
		log.Printf("[TIMEOUT] [流式请求超时-流传输中断] 渠道ID=%d: %v", cfg.ID, err)
	} else if err != nil {
		// 取消关闭响应体时可能只读到 closed pipe，此时以取消原因为准。
		// 已包装同一原因的错误还包含流时序，直接保留。
		if cause := context.Cause(reqCtx.ctx); cause != nil && !errors.Is(err, cause) {
			err = cause
		}
	}

	// 5. Debug捕获：构建完整的 debug 日志条目（响应体已通过 TeeReader 收集完毕）
	dc.captureUpstreamError(err)
	if res != nil {
		res.DebugData, res.PrivacyMasked = dc.buildEntry(resp), privacyMasked
		if usedNativeWebsocket {
			annotateNativeWebsocketDebug(res.DebugData, websocketDebug)
		}
	}

	return res, duration, err
}

// responsesBodyForHTTPTransport 收尾 HTTP 传输边界的 Codex Responses 上游 body。
// input item 的 status 原样保留：官方 Codex 后端对 web_search_call/apply_patch_call
// 把 status 当必填，预剥离会撞 400 missing_required_parameter；拒收 status 的中转
// 由 strip_unknown_input_parameter 重试兜底。prepareCodexOAuthHTTPBody 是 HTTP 专有
// 处理：它删掉 previous_response_id/stream_options，WS 增量请求依赖这两个字段续接，
// 所以本函数整体不可被 WS 路径复用。
func responsesBodyForHTTPTransport(cfg *model.Config, plan protocol.TransformPlan, body []byte) []byte {
	body = prepareCodexOAuthHTTPBody(cfg, plan.UpstreamProtocol, plan.UpstreamPath, body)
	if plan.ClientProtocol != protocol.Codex || plan.UpstreamProtocol != protocol.Codex ||
		plan.RequestFamily != protocol.RequestFamilyResponses {
		return body
	}
	if !gjson.GetBytes(body, "generate").Exists() {
		return body
	}
	stripped, err := sjson.DeleteBytes(body, "generate")
	if err != nil {
		return body
	}
	return stripped
}

// stripResponsesInputItemStatus 剥离 Responses input item 的 status 字段，只供
// strip_unknown_input_parameter 重试使用：部分 Codex 兼容中转对 status 报 400
// "Unknown parameter"，官方后端则接受且对部分工具项必填，所以不能在发送边界预剥离。
// 必须定点删除而不能整份 Unmarshal/Marshal：Go map 重编码会随机改变 transcript 字段
// 顺序，破坏相邻请求共享的 prompt-cache 字节前缀。一次收集全部删除区间并压缩，
// 避免逐字段 DeleteBytes 随历史 status 数量增长成 O(k·n)。
func stripResponsesInputItemStatus(body []byte) []byte {
	if !bytes.Contains(body, []byte(`"status"`)) {
		return body
	}
	if !gjson.ValidBytes(body) {
		return body
	}
	statuses := gjson.GetBytes(body, "input.#.status")
	values := statuses.Array()
	if len(values) == 0 || len(values) != len(statuses.Indexes) {
		return body
	}

	ranges := make([][2]int, 0, len(values))
	previousEnd := 0
	for i, value := range values {
		start, end, ok := jsonObjectMemberDeletionRange(body, statuses.Indexes[i], len(value.Raw), "status")
		if !ok || start < previousEnd {
			return body
		}
		ranges = append(ranges, [2]int{start, end})
		previousEnd = end
	}
	return deleteJSONRanges(body, ranges)
}

// deleteJSONRanges 删除按升序排列、互不重叠的字节区间，一次复制剩余内容。
func deleteJSONRanges(body []byte, ranges [][2]int) []byte {
	deletedBytes := 0
	for _, deletion := range ranges {
		deletedBytes += deletion[1] - deletion[0]
	}
	updated := make([]byte, 0, len(body)-deletedBytes)
	previousEnd := 0
	for _, deletion := range ranges {
		updated = append(updated, body[previousEnd:deletion[0]]...)
		previousEnd = deletion[1]
	}
	return append(updated, body[previousEnd:]...)
}

// jsonObjectMemberDeletionRange 根据 gjson 给出的字段值位置，返回包含对象逗号的
// 完整成员删除区间。调用方按升序一次复制未删除区间，避免反复移动整个 JSON body。
func jsonObjectMemberDeletionRange(body []byte, valueStart, valueLength int, memberName string) (int, int, bool) {
	valueEnd := valueStart + valueLength
	if valueStart <= 0 || valueLength <= 0 || valueEnd > len(body) {
		return 0, 0, false
	}

	colon := skipJSONWhitespaceBackward(body, valueStart-1)
	if colon < 0 || body[colon] != ':' {
		return 0, 0, false
	}
	keyEnd := skipJSONWhitespaceBackward(body, colon-1)
	if keyEnd < 0 || body[keyEnd] != '"' {
		return 0, 0, false
	}
	keyStart := bytes.LastIndexByte(body[:keyEnd], '"')
	if keyStart < 0 || gjson.ParseBytes(body[keyStart:keyEnd+1]).String() != memberName {
		return 0, 0, false
	}

	afterValue := skipJSONWhitespaceForward(body, valueEnd)
	if afterValue >= len(body) || (body[afterValue] != ',' && body[afterValue] != '}') {
		return 0, 0, false
	}
	beforeKey := skipJSONWhitespaceBackward(body, keyStart-1)
	switch {
	case beforeKey >= 0 && body[beforeKey] == ',':
		return beforeKey, valueEnd, true
	case beforeKey >= 0 && body[beforeKey] == '{' && body[afterValue] == ',':
		return keyStart, afterValue + 1, true
	case beforeKey >= 0 && body[beforeKey] == '{' && body[afterValue] == '}':
		return keyStart, valueEnd, true
	default:
		return 0, 0, false
	}
}

func skipJSONWhitespaceBackward(body []byte, position int) int {
	for position >= 0 {
		switch body[position] {
		case ' ', '\t', '\r', '\n':
			position--
		default:
			return position
		}
	}
	return position
}

func skipJSONWhitespaceForward(body []byte, position int) int {
	for position < len(body) {
		switch body[position] {
		case ' ', '\t', '\r', '\n':
			position++
		default:
			return position
		}
	}
	return position
}

func cloneRequestWithBody(req *http.Request, body []byte) *http.Request {
	if req == nil {
		return nil
	}
	cloned := req.Clone(req.Context())
	cloned.Body = io.NopCloser(bytes.NewReader(body))
	cloned.ContentLength = int64(len(body))
	cloned.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	return cloned
}

// ============================================================================
// 单次转发尝试
// ============================================================================

/**
 * @brief 备用上游的实际出站正文无法携带 Fast 档位。
 */
var errFastFallbackUnsupported = errors.New("upstream cannot serve the requested fast tier")

/**
 * @brief 保留 Gemini SSE 业务错误的 HTTP 等价状态。
 * @param res 尚待提交感知分类的 HTTP 转发结果。
 * @param parser 当前响应的上游 SSE 解析器。
 * @note 忽略外层成功响应的重试头，保留错误帧自己的重试提示。
 */
func adoptGeminiSSEErrorStatus(res *fwResult, parser *sseUsageParser) {
	if parser.geminiErrorStatus != 0 {
		res.UpstreamStatus = parser.geminiErrorStatus
		res.Header.Del("Retry-After")
		res.Header.Del("Retry-After-Ms")
	}
}

/**
 * @brief 将已检测的流内失败转换为现有 HTTP 错误路由可处理的结果。
 * @param res 含 SSE 错误事件的转发结果，原地更新业务状态和错误正文。
 */
func markSSEErrorForwardResult(res *fwResult) {
	res.Body = res.SSEErrorEvent
	upstreamStatus, headers := websocketErrorStatusAndHeaders(res.SSEErrorEvent)
	if res.UpstreamStatus >= 400 {
		upstreamStatus = res.UpstreamStatus
	}
	res.Status = classifySSEErrorStatusWithEmbeddedStatus(res.SSEErrorEvent, upstreamStatus)
	if upstreamStatus != 0 {
		res.UpstreamStatus = upstreamStatus
	}
	if len(headers) > 0 {
		res.Header = res.Header.Clone()
		if res.Header == nil {
			res.Header = make(http.Header)
		}
		maps.Copy(res.Header, headers)
	}
	if res.Header != nil && looksLikeJSON(res.Body) {
		// 重试耗尽时 body 是错误事件的 JSON 负载，不能再沿用上游的 text/event-stream。
		res.Header = res.Header.Clone()
		res.Header.Set("Content-Type", "application/json")
		res.Header.Del("Content-Length")
	}
	if res.Status == util.StatusQuotaExceeded {
		res.StreamDiagMsg = fmt.Sprintf("Quota Exceeded (1308): %s", safeBodyToString(res.SSEErrorEvent))
		return
	}
	res.StreamDiagMsg = fmt.Sprintf("SSE error event: %s", safeBodyToString(res.SSEErrorEvent))
}

func markIncompleteStreamForwardResult(res *fwResult) {
	res.Body = []byte(res.StreamDiagMsg)
	// 598 已经表达了更精确的流故障语义（冷却时长与 599 不同），不要降级覆盖。
	if !util.IsModelScopedStreamFailure(res.Status) {
		res.Status = util.StatusStreamIncomplete
	}
}

/**
 * @brief 按响应是否提交决定故障转移或协议内报错，已提交流不重放。
 * @param ctx 请求上下文。
 * @param cfg 本次渠道快照。
 * @param keyIndex 当前凭据索引。
 * @param actualModel 实际上游模型。
 * @param selectedKey 本次凭据。
 * @param res 上游失败与提交状态。
 * @param duration 尝试耗时，单位秒。
 * @param reqCtx 代理请求状态。
 * @param w 客户端写入端。
 * @param deferChannelCooldown 是否延迟渠道冷却。
 * @return 已记录日志及部分用量的代理结果。
 * @return 未提交时允许故障转移；已提交时返回客户端。
 */
func (s *Server) handleCommittedAwareProxyError(
	ctx context.Context,
	cfg *model.Config,
	keyIndex int,
	actualModel string,
	selectedKey string,
	res *fwResult,
	duration float64,
	reqCtx *proxyRequestContext,
	w http.ResponseWriter,
	deferChannelCooldown bool,
) (*proxyResult, cooldown.Action) {
	if res.UpstreamWebsocketTransportFailure && !res.ResponseCommitted {
		return s.handleUncommittedWebsocketTransportFailure(
			cfg, actualModel, selectedKey, res, duration, reqCtx,
		)
	}
	if !res.ResponseCommitted {
		return s.handleProxyErrorResponse(
			ctx, cfg, keyIndex, actualModel, selectedKey, res, duration, reqCtx,
			deferChannelCooldown, false, false,
		)
	}
	// 上游断流时客户端只看到半截流：没有终态也没有错误，Claude Code 与 OpenAI SDK
	// 会把残缺回复当成完成。补一条协议内的错误终态让客户端报错并自行重试。
	// Anthropic：上游已经发过 error 事件的不重复补；Antigravity 转换器不转发后端错误帧，按未发过处理。
	// Responses/OpenAI Chat：只补下游没有终态与错误的流；Responses WebSocket 回合改由
	// close 1011 通知客户端重放，补终态会让客户端把回合当作失败结束。
	if reqCtx.isStreaming && ctx.Err() == nil && w != nil {
		message := committedStreamFailureMessage(res.SSEErrorEvent)
		geminiZeroOutput := gjson.GetBytes(res.SSEErrorEvent, "error.code").String() == "gemini_zero_output"
		switch {
		case reqCtx.clientProtocol == protocol.Anthropic:
			if contextMessage := anthropicGoogleInputTokenLimitMessage(reqCtx, res.Status, res.SSEErrorEvent); contextMessage != "" {
				writeAnthropicStreamErrorEvent(w, http.StatusBadRequest, contextMessage)
			} else if len(res.SSEErrorEvent) == 0 || cfg.UsesAntigravityOAuth() || reqCtx.upstreamProtocol == protocol.Gemini || geminiZeroOutput {
				status := http.StatusInternalServerError
				if reqCtx.upstreamProtocol == protocol.Gemini && !geminiZeroOutput && len(res.SSEErrorEvent) > 0 {
					status = res.Status
				}
				writeAnthropicStreamErrorEvent(w, status, message)
			}
		case reqCtx.clientProtocol == protocol.Gemini &&
			(len(res.SSEErrorEvent) > 0 || responseContentTypeIsSSE(&http.Response{Header: res.Header}, true)):
			_ = writeGeminiStreamError(w, res.Status, res.SSEErrorEvent, message)
		case reqCtx.clientProtocol == protocol.Codex && isResponsesWebsocketResponseWriter(w) &&
			isAntigravityTOSViolation(cfg, res):
			result, action := s.handleStreamingErrorNoRetry(ctx, cfg, keyIndex, actualModel, selectedKey, res, duration, reqCtx)
			_ = writeSyntheticSSEFrame(w, responsesWebsocketAntigravityTOSError(res.SSEErrorEvent))
			return result, action
		case res.UnterminatedStream == nil:
		case reqCtx.clientProtocol == protocol.OpenAI:
			writeOpenAIStreamErrorEvent(w, message)
		case reqCtx.clientProtocol == protocol.Codex:
			if !isResponsesWebsocketResponseWriter(w) {
				writeResponsesStreamFailedEvent(w, *res.UnterminatedStream, res.SSEErrorEvent)
			}
		}
	}
	return s.handleStreamingErrorNoRetry(ctx, cfg, keyIndex, actualModel, selectedKey, res, duration, reqCtx)
}

func (s *Server) handleSuccessfulForwardAnomaly(
	ctx context.Context,
	cfg *model.Config,
	keyIndex int,
	actualModel string,
	selectedKey string,
	res *fwResult,
	duration float64,
	reqCtx *proxyRequestContext,
	w http.ResponseWriter,
	deferChannelCooldown bool,
) (*proxyResult, cooldown.Action, bool) {
	if res.SSEErrorEvent != nil {
		log.Printf("[WARN]  [SSE错误处理] HTTP状态码200但检测到SSE error事件，触发冷却逻辑")
		markSSEErrorForwardResult(res)
		result, action := s.handleCommittedAwareProxyError(
			ctx, cfg, keyIndex, actualModel, selectedKey, res, duration, reqCtx, w, deferChannelCooldown,
		)
		return result, action, true
	}

	if res.StreamDiagMsg != "" {
		log.Printf("[WARN]  [流响应不完整] HTTP状态码200但检测到流响应不完整，触发冷却逻辑: %s", res.StreamDiagMsg)
		markIncompleteStreamForwardResult(res)
		result, action := s.handleCommittedAwareProxyError(
			ctx, cfg, keyIndex, actualModel, selectedKey, res, duration, reqCtx, w, deferChannelCooldown,
		)
		return result, action, true
	}

	return nil, cooldown.ActionReturnClient, false
}

// forwardAttempt 单次转发尝试（包含错误处理和日志记录）
// 从proxy.go提取，遵循SRP原则
// 返回：(proxyResult, nextAction)
func (s *Server) forwardAttempt(
	ctx context.Context,
	cfg *model.Config,
	keyIndex int,
	selectedKey string,
	reqCtx *proxyRequestContext,
	upstreamProtocol protocol.Protocol,
	baseURL string, // 显式传入的URL（多URL场景）
	w http.ResponseWriter,
	deferChannelCooldown bool, // 多URL场景下，非最后一个URL不应触发渠道级冷却
	antigravityCapacityRetries int,
) (*proxyResult, cooldown.Action, error) {
	// 记录渠道尝试开始时间（用于日志记录，每次渠道/Key切换时更新）
	reqCtx.attemptStartTime = time.Now()
	reqCtx.baseURL = baseURL
	reqCtx.upstreamProtocol = upstreamProtocol
	reqCtx.debugData, reqCtx.privacyMasked = nil, privacy.Counts{}
	actualModel, bodyToSend := s.prepareRequestBody(cfg, reqCtx, upstreamProtocol)
	if upstreamProtocol == protocol.SystemOne {
		billingModel := util.ResolveBillingModel(actualModel, reqCtx.originalModel)
		reqCtx.attemptModelPrice = util.DecisionModelPrice(billingModel, reqCtx.attemptModelPrice)
	}
	if cfg.UsesAntigravityOAuth() && (wantsAntigravityWebSearch(reqCtx.body) || wantsAntigravityWebSearch(bodyToSend)) {
		actualModel = antigravityWebSearchModel(actualModel)
	}
	if reqCtx.routingSession != nil {
		reqCtx.routingSession.noteActualModel(actualModel)
	}
	requestPath := rewriteUpstreamRequestPath(reqCtx.requestPath, actualModel)
	forwardHeaders := reqCtx.header
	if directModel, direct := s.codexDirectImagesModel(cfg, reqCtx); direct && upstreamProtocol == protocol.Codex {
		var err error
		bodyToSend, err = prepareCodexDirectImagesBody(reqCtx.body, reqCtx.header.Get("Content-Type"), directModel)
		if err != nil {
			return &proxyResult{status: http.StatusBadRequest, body: []byte(err.Error()), channelID: &cfg.ID,
				nextAction: cooldown.ActionReturnClient}, cooldown.ActionReturnClient, nil
		}
		actualModel = directModel
		requestPath = strings.TrimPrefix(strings.TrimRight(reqCtx.requestPath, "/"), "/v1")
		baseURL = codexImagesURL(baseURL, requestPath) + model.ExactUpstreamURLMarker
		// Codex authentication serves the native OpenAI Images wire protocol.
		upstreamProtocol = protocol.OpenAI
		reqCtx.upstreamProtocol = upstreamProtocol
		forwardHeaders = reqCtx.header.Clone()
		forwardHeaders.Set("Content-Type", "application/json")
	}
	var translatedRequestOverride []byte
	if bridgeModel, bridge := s.imagesResponsesModel(cfg, reqCtx); bridge && upstreamProtocol == protocol.Codex {
		actualModel = bridgeModel
		var err error
		if cfg.UsesCodexOAuth() {
			translatedRequestOverride, err = buildCodexImagesResponsesRequest(reqCtx.body, actualModel)
		} else {
			translatedRequestOverride, err = buildXAIImagesResponsesRequest(reqCtx.body, actualModel)
		}
		if err != nil {
			channelID := cfg.ID
			if errors.Is(err, errXAIImagesBridgeUnsupported) {
				logged := s.logProtocolCapabilityFallback(
					reqCtx, cfg, actualModel, selectedKey, http.StatusBadRequest,
					time.Since(reqCtx.attemptStartTime).Seconds(), nil, err.Error(),
				)
				return &proxyResult{
					status:                    http.StatusBadRequest,
					body:                      []byte(err.Error()),
					channelID:                 &channelID,
					succeeded:                 false,
					nextAction:                cooldown.ActionRetryChannel,
					proxyLogWritten:           logged,
					protocolCapabilityMissing: true,
					requestScopedProtocolMiss: true,
				}, cooldown.ActionRetryChannel, nil
			}
			return &proxyResult{
				status:     http.StatusBadRequest,
				body:       []byte(err.Error()),
				channelID:  &channelID,
				succeeded:  false,
				nextAction: cooldown.ActionReturnClient,
			}, cooldown.ActionReturnClient, nil
		}
		bodyToSend = translatedRequestOverride
		requestPath = buildCodexResponsesPath()
	}
	if upstreamProtocol == protocol.Codex {
		requestPath = normalizeCodexClientPath(requestPath)
	}
	// 记录本次尝试的实际模型与 Key：中断可能发生在 forwardAttempt 之外（凭证刷新、
	// Key/URL 重试等待），那些路径只能靠 reqCtx 还原尝试上下文。
	reqCtx.attemptActualModel = actualModel
	reqCtx.attemptSelectedKey = selectedKey

	// 转发请求（传递实际的API Key字符串和观测回调）
	// [FIX] 2026-01: 使用传入的 requestPath（可能已替换模型名）而非 reqCtx.requestPath
	bodyToSend = prepareCodexResponsesBodyForUpstream(cfg, upstreamProtocol, requestPath, bodyToSend)
	var plan protocol.TransformPlan
	var err error
	if translatedRequestOverride != nil {
		plan = protocol.TransformPlan{
			ClientProtocol:   reqCtx.clientProtocol,
			UpstreamProtocol: upstreamProtocol,
			RequestFamily:    protocol.RequestFamilyImages,
			OriginalPath:     reqCtx.requestPath,
			UpstreamPath:     requestPath,
			OriginalBody:     reqCtx.body,
			TranslatedBody:   bodyToSend,
			OriginalModel:    reqCtx.originalModel,
			ActualModel:      actualModel,
			Streaming:        reqCtx.isStreaming,
			NeedsTransform:   true,
		}
	} else {
		plan, err = protocol.BuildTransformPlan(
			reqCtx.clientProtocol,
			upstreamProtocol,
			reqCtx.requestPath,
			requestPath,
			reqCtx.body,
			bodyToSend,
			reqCtx.originalModel,
			actualModel,
			reqCtx.isStreaming,
		)
	}
	if err != nil {
		channelID := cfg.ID
		return &proxyResult{
			status:     http.StatusInternalServerError,
			body:       []byte(err.Error()),
			channelID:  &channelID,
			succeeded:  false,
			nextAction: cooldown.ActionRetryChannel,
		}, cooldown.ActionRetryChannel, nil
	}
	if plan.ClientProtocol == protocol.Codex && plan.NeedsTransform &&
		responsesCompactionRequested(plan.OriginalPath, plan.OriginalBody) {
		// Keep the complete, replayable source for in-place wire repair retries;
		// the client's original body may contain only previous_response_id.
		plan.OriginalBody = bodyToSend
	}
	plan.RequestedModel = reqCtx.requestedModel
	var nativeAttempt *nativeCodexWebsocketAttempt
	if reqCtx.nativeCodexWS != nil && cfg.Websockets && !cfg.UsesXAIOAuth() && upstreamProtocol == protocol.Codex &&
		protocol.DetectRequestFamily(requestPath) == protocol.RequestFamilyResponses && !plan.NeedsTransform {
		requestedModel := reqCtx.requestedModel
		if requestedModel == "" {
			requestedModel = reqCtx.originalModel
		}
		incrementalBody := applyThinkingSuffixForModel(
			reqCtx.nativeCodexBody,
			protocol.Codex,
			protocol.Codex,
			requestedModel,
			actualModel,
		)
		incrementalBody = replaceJSONRequestModel(incrementalBody, actualModel)
		incrementalBody = applyAutomaticReasoning(incrementalBody, reqCtx, upstreamProtocol, actualModel)
		incrementalBody = prepareCodexResponsesBodyForUpstream(cfg, upstreamProtocol, requestPath, incrementalBody)
		nativeAttempt = &nativeCodexWebsocketAttempt{
			effortPinned:                reqCtx.reasoningExpected != "" || hasExplicitThinkingSuffix(requestedModel),
			session:                     reqCtx.nativeCodexWS,
			incrementalBody:             incrementalBody,
			incrementalBodyRulesApplied: false,
			initialPrewarm:              reqCtx.initialPrewarm,
		}
	} else if reqCtx.initialPrewarm {
		result := localResponsesWebsocketPrewarmResult()
		return result, result.nextAction, nil
	} else if reqCtx.nativeCodexWS != nil {
		// The conversation state belongs to the execution session, not the socket.
		// Once this turn changes transport, the old upstream connection must not
		// remain reusable with a response ID that belongs to the previous target.
		reqCtx.nativeCodexWS.Close()
	}

	executionIdentity := deriveXAIExecutionIDForRequest(reqCtx)
	res, duration, err := s.forwardOnceAsyncWithNativeCodexWebsocket(
		ctx, cfg, selectedKey, reqCtx.requestMethod,
		plan, forwardHeaders, reqCtx.rawQuery, baseURL, w, reqCtx.observer, nativeAttempt, executionIdentity,
		translatedRequestOverride,
		false, upstreamWireAliases{}, reqCtx.requireFastFallback,
	)
	if isPrivacyRequestError(err) {
		result := s.privacyRejectedResult(reqCtx, err)
		return result, result.nextAction, nil
	}
	// 传递 debug 数据与脱敏计数到 proxyRequestContext（用于日志记录）
	if res != nil {
		reqCtx.privacyMasked = res.PrivacyMasked
		if res.DebugData != nil {
			reqCtx.debugData = res.DebugData
		}
	}

	if err == nil && cfg.UsesAntigravityOAuth() && !cfg.AntigravityCredits && res != nil && !res.ResponseCommitted {
		errorBody, status := forwardResultErrorPayload(res)
		now := time.Now()
		if status == http.StatusTooManyRequests && parseAntigravityLimit(errorBody).reason == "RATE_LIMIT_EXCEEDED" {
			delay := antigravityAttemptRetryAt(res, now).Sub(now)
			if delay >= 0 && delay < 3*time.Second {
				credential, parseErr := antigravityauth.ParseCredential([]byte(cfg.OAuthCredential))
				if parseErr == nil && !antigravityCredentialAttempted(&reqCtx.antigravityRateRetried, cfg, credential) {
					if waitErr := waitForChannelURLRetry(ctx, delay); waitErr != nil {
						if errors.Is(context.Cause(ctx), errOperatorAbort) {
							result := s.handleOperatorAbort(cfg, actualModel, selectedKey, res, duration, reqCtx)
							return result, result.nextAction, nil
						}
						return buildCtxDoneResult(cfg, waitErr), cooldown.ActionReturnClient, nil
					}
					s.activeRequests.Retry(reqCtx.activeReqID)
					res, _, err = s.forwardOnceAsyncWithNativeCodexWebsocket(ctx, cfg, selectedKey, reqCtx.requestMethod,
						plan, reqCtx.header, reqCtx.rawQuery, baseURL, w, reqCtx.observer, nativeAttempt, executionIdentity, translatedRequestOverride,
						false, upstreamWireAliases{}, reqCtx.requireFastFallback)
					duration = time.Since(reqCtx.attemptStartTime).Seconds()
				}
			}
		}
	}
	retryStrategies := make([]string, 0, 2)
	missingStoredItemRetries := 0
	bodyRepaired := false
	unreadableAgentTask := false
	// 只有主机名参与官方 Anthropic 判定，解析失败按非官方处理。
	retryTarget, _ := url.Parse(strings.TrimSpace(baseURL))
	for !cfg.AntigravityCredits && ctx.Err() == nil {
		retryStrategies = appendSendStrategy(retryStrategies, res)
		retrySourcePlan := plan
		retryBodyRulesApplied := false
		// Use the last wire body so retry strategies see the upstream-protocol
		// shape (not the client-protocol body which may be Anthropic/OpenAI).
		if res != nil && len(res.upstreamRequestBody) > 0 {
			retrySourcePlan.TranslatedBody = res.upstreamRequestBody
			retryBodyRulesApplied = true
		}
		// A state rejection closes the native WS connection. Repair the
		// finalized full replay: the last send may only contain new input and a
		// response ID scoped to the old socket. Keep other repairs on the actual
		// wire body, since an input[N] error refers to its indexes.
		if res != nil && res.UpstreamWebsocket && len(res.upstreamReplayBody) > 0 &&
			(shouldRetryCodexInvalidEncryptedContent(upstreamProtocol, cfg, retrySourcePlan, res) ||
				canStripCodexRejectedReasoning(upstreamProtocol, retrySourcePlan.TranslatedBody, res) ||
				shouldRetryResponsesForeignResource(upstreamProtocol, res)) {
			retrySourcePlan.TranslatedBody = res.upstreamReplayBody
			retryBodyRulesApplied = true
		}
		retryBody, retryStrategy, ok := retryBodyForRejectedRequest(upstreamProtocol, cfg, retryTarget, retrySourcePlan, res)
		// 剥离密文后仍因密文被拒时，删除 reasoning 配置也修不好，保留用原请求换渠的机会。
		if retryStrategy == stripCodexThinkingStrategy &&
			hasRetryStrategy(retryStrategies, stripCodexRejectedReasoningStrategy) &&
			isCodexRejectedReasoning(upstreamProtocol, res) {
			break
		}
		if !ok || hasRetryStrategy(retryStrategies, retryStrategy) {
			// 各级修复都保留 compaction 条目，其解码失败与当前任务无关。
			errorBody, _ := forwardResultErrorPayload(res)
			unreadableAgentTask = err == nil &&
				shouldRetryCodexInvalidEncryptedContent(upstreamProtocol, cfg, retrySourcePlan, res) &&
				!isCodexCompactionBlobMessage(codexErrorMessage(gjson.ParseBytes(errorBody))) &&
				codexCurrentEncryptedAgentTaskIndex(parseJSONBytesNoCopy(retrySourcePlan.TranslatedBody).Get("input")) >= 0
			break
		}
		if res.UpstreamWebsocket && len(res.upstreamReplayBody) > 0 && retryStrategy == stripUnknownInputParameterStrategy {
			// Status is stripped from every item, so preserve the complete replay
			// for this reconnect and any subsequent encrypted-content repair.
			retryBody = stripResponsesInputItemStatus(res.upstreamReplayBody)
			retryBodyRulesApplied = true
		}
		if strings.HasPrefix(retryStrategy, stripMissingStoredInputItemStrategy+":") {
			if missingStoredItemRetries >= responsesMissingStoredItemRetryLimit {
				break
			}
			missingStoredItemRetries++
		}
		retryStrategies = append(retryStrategies, retryStrategy)
		if retryStrategy == stripAnthropicInvalidThinkingSignatureStrategy {
			rememberAnthropicThinkingOmit(reqCtx.header, retrySourcePlan.TranslatedBody)
		}
		retryPlan := plan
		retryPlan.TranslatedBody = retryBody
		// 可复用的 WS 连接优先发 attempt.incrementalBody。status
		// 策略必须从原增量体剥离；retryBody 可能是完整 transcript，
		// 直接当增量体会把历史再发一遍。
		retryAttempt := nativeAttempt
		if nativeAttempt != nil && res.UpstreamWebsocket {
			incrementalRetryBody := retryBody
			incrementalBodyRulesApplied := retryBodyRulesApplied
			if retryStrategy == stripUnknownInputParameterStrategy {
				incrementalRetryBody = stripResponsesInputItemStatus(nativeAttempt.incrementalBody)
				incrementalBodyRulesApplied = nativeAttempt.incrementalBodyRulesApplied
			}
			retryAttempt = &nativeCodexWebsocketAttempt{
				session:                     nativeAttempt.session,
				incrementalBody:             incrementalRetryBody,
				incrementalBodyRulesApplied: incrementalBodyRulesApplied,
				initialPrewarm:              nativeAttempt.initialPrewarm,
			}
		}
		s.activeRequests.Retry(reqCtx.activeReqID)
		var codeBuddySystemKey [32]byte
		rememberCodeBuddyComma := false
		if retryStrategy == pauseCodeBuddyIdentityStrategy {
			codeBuddySystemKey = codeBuddyCommaKey(cfg, retryTarget, retrySourcePlan.TranslatedBody)
			rememberCodeBuddyComma = codeBuddySystemKey != codeBuddyCommaKey(cfg, retryTarget, retryBody)
		}
		res, duration, err = s.forwardOnceAsyncWithNativeCodexWebsocket(
			ctx, cfg, selectedKey, reqCtx.requestMethod,
			retryPlan, reqCtx.header, reqCtx.rawQuery, baseURL, w, reqCtx.observer, retryAttempt, executionIdentity,
			retryBody,
			retryBodyRulesApplied,
			res.wireAliases,
			reqCtx.requireFastFallback,
		)
		if isPrivacyRequestError(err) {
			result := s.privacyRejectedResult(reqCtx, err)
			return result, result.nextAction, nil
		}
		// 剥离密文只是推测性修复：仍被拒时原请求换渠仍可能成功，不能按修复终态直接返回。
		bodyRepaired = retryStrategy != stripCodexRejectedReasoningStrategy
		plan = retryPlan
		if res != nil {
			reqCtx.privacyMasked = res.PrivacyMasked
			if res.DebugData != nil {
				reqCtx.debugData = res.DebugData
			}
		}
		if err == nil && res != nil && res.Status >= 200 && res.Status < 300 {
			if len(res.SSEErrorEvent) == 0 {
				if rememberCodeBuddyComma && res.codeBuddyStreamComplete && res.StreamDiagMsg == "" {
					s.codeBuddyCommas.remember(codeBuddySystemKey)
				}
				break
			}
			continue
		}
		if err != nil || res == nil {
			break
		}
	}
	if errors.Is(err, errResponsesWebsocketPrewarmHTTPFallback) {
		result := localResponsesWebsocketPrewarmResult()
		return result, result.nextAction, nil
	}
	// 未提交的 SSE 错误先归一，才能与 HTTP 错误共用修复终态和冷却判定。
	if err == nil && res != nil && !res.ResponseCommitted && res.SSEErrorEvent != nil {
		markSSEErrorForwardResult(res)
	}
	if unreadableAgentTask {
		// 合成体只给客户端处置建议；上游原文留在日志诊断里。SSE 归一已写入原事件。
		if res.StreamDiagMsg == "" {
			res.StreamDiagMsg = "upstream error: " + safeBodyToString(res.Body)
		}
		res.Status = http.StatusBadRequest
		res.Body = []byte(`{"error":{"type":"invalid_request_error","code":"unreadable_encrypted_agent_task","message":"The upstream cannot decrypt the current agent task. Use the same backend as the parent agent or resend the task as plaintext."}}`)
		res.SSEErrorEvent = nil
		res.Header = res.Header.Clone()
		if res.Header == nil {
			res.Header = make(http.Header)
		}
		res.Header.Set("Content-Type", "application/json")
		res.Header.Del("Content-Length")
	}
	// 只看最后一次修复重试的结果：仍是通用请求拒绝时换渠也只会重放坏请求，直接返回；
	// 其余结果按正常分类冷却和换渠。Anthropic 修复失败按契约用原请求换渠。
	forceReturnClient := unreadableAgentTask || (bodyRepaired && err == nil && upstreamProtocol != protocol.Anthropic &&
		s.repairedRequestStillRejected(cfg, res))
	// 请求中的 priority 是 Fast 模式计费下限；上游未回显或错误回显
	// default/standard 都不能把它降档。resolveBillingServiceTier 仍允许更贵的
	// ultrafast 以及非 priority 请求的真实终态覆盖请求值。
	if res != nil {
		retryStrategies = appendSendStrategy(retryStrategies, res)
		if len(retryStrategies) > 0 {
			res.RetryStrategy = strings.Join(retryStrategies, ",")
		}
		res.ServiceTier = resolveBillingServiceTier(requestedServiceTier(reqCtx), res.ServiceTier)
	}
	if res != nil && antigravityCapacityRetries > 0 {
		capacityRetryStrategy := modelCapacityRetryStrategy(antigravityCapacityRetries)
		if res.RetryStrategy == "" {
			res.RetryStrategy = capacityRetryStrategy
		} else {
			res.RetryStrategy += "," + capacityRetryStrategy
		}
	}
	modelCapacityRateLimited := err == nil && res != nil && cfg.UsesAntigravityOAuth() &&
		isAntigravityModelCapacityExhausted(res.Status, res.Body)
	if modelCapacityRateLimited {
		if antigravityCapacityRetries == 0 {
			s.applyAntigravityModelCapacityCooldown(ctx, cfg, keyIndex, actualModel, reqCtx.attemptStartTime, res)
		}
		// 保留 UpstreamStatus=503 供诊断和自定义规则使用；网关侧按模型容量限流处理。
		res.Status = http.StatusTooManyRequests
	}

	if errors.Is(context.Cause(ctx), errOperatorAbort) {
		result := s.handleOperatorAbort(cfg, actualModel, selectedKey, res, duration, reqCtx)
		return result, result.nextAction, nil
	}

	// 处理网络错误或异常响应（如空响应）
	// [INFO] 修复：handleResponse可能返回err即使StatusCode=200（例如Content-Length=0）
	// [FIX] 2025-12: 传递 res 和 reqCtx，用于保留 499 场景下已消耗的 token 统计
	if err != nil {
		if errors.Is(err, errAntigravityCreditsUnavailable) {
			return nil, cooldown.ActionRetryChannel, nil
		}
		if errors.Is(err, errFastFallbackUnsupported) {
			return &proxyResult{
				status: http.StatusBadRequest, nextAction: cooldown.ActionRetryChannel,
				protocolCapabilityMissing: true, requestScopedProtocolMiss: true, candidateSkipped: true,
			}, cooldown.ActionRetryChannel, nil
		}
		if validationErr, ok := errors.AsType[*requestValidationError](err); ok {
			return &proxyResult{
				status:     http.StatusBadRequest,
				body:       []byte(validationErr.Error()),
				channelID:  &cfg.ID,
				succeeded:  false,
				nextAction: cooldown.ActionReturnClient,
			}, cooldown.ActionReturnClient, nil
		}
		if targetCooldownErr, ok := errors.AsType[*codexWebsocketTargetCooldownError](err); ok {
			return &proxyResult{
				status:                 util.StatusStreamIncomplete,
				body:                   []byte(targetCooldownErr.Error()),
				channelID:              &cfg.ID,
				succeeded:              false,
				nextAction:             cooldown.ActionRetryChannel,
				candidateSkipped:       true,
				websocketTargetCooling: true,
			}, cooldown.ActionRetryChannel, nil
		}
		if _, ok := errors.AsType[*protocol.RequestTranslationError](err); ok {
			// 无法表示当前请求不是上游故障，也不该当成最终客户端错误。
			// auto/local 都要继续探下一个协议或渠道；否则 Codex compaction
			// 这类专用状态会把整个请求钉死在第一个 Anthropic 候选上。
			logged := s.logProtocolCapabilityFallback(
				reqCtx, cfg, actualModel, selectedKey, http.StatusBadRequest,
				duration, res, err.Error(),
			)
			return &proxyResult{
				status:                    http.StatusBadRequest,
				body:                      []byte(err.Error()),
				channelID:                 &cfg.ID,
				succeeded:                 false,
				nextAction:                cooldown.ActionRetryChannel,
				proxyLogWritten:           logged,
				protocolCapabilityMissing: true,
				requestScopedProtocolMiss: true,
			}, cooldown.ActionRetryChannel, nil
		}
		if errors.Is(err, ErrChannelRPMExceeded) || errors.Is(err, ErrChannelConcurrencyExceeded) {
			return nil, cooldown.ActionRetryChannel, err
		}
		if errors.Is(err, util.ErrUpstreamStreamTimeout) && res != nil {
			res.streamLogMessage = "gateway: " + strings.TrimSuffix(err.Error(), ": "+util.ErrUpstreamStreamTimeout.Error())
			res.StreamDiagMsg = err.Error()
		}
		if res != nil && res.StreamDiagMsg != "" {
			markIncompleteStreamForwardResult(res)
			result, action := s.handleCommittedAwareProxyError(
				ctx, cfg, keyIndex, actualModel, selectedKey, res, duration, reqCtx, w, deferChannelCooldown,
			)
			return result, action, nil
		}
		// 上游已发送的限频或容量错误在已提交流取消后仍有效，当前请求保留 499。
		if errors.Is(err, context.Canceled) && res != nil && res.ResponseCommitted && len(res.SSEErrorEvent) > 0 {
			rateLimit := *res
			markSSEErrorForwardResult(&rateLimit)
			codeBuddyModelLimit := false
			if cfg.UsesCodeBuddyOAuth() && (rateLimit.Status == http.StatusTooManyRequests || rateLimit.Status == http.StatusServiceUnavailable) {
				codeBuddyModelLimit, _ = codeBuddyFailureRecovery(rateLimit.Body, rateLimit.Header, rateLimit.Status, time.Now())
			}
			if !s.recordCodeBuddyQuotaState(ctx, cfg, &rateLimit, reqCtx.attemptStartTime) &&
				(codeBuddyModelLimit || rateLimit.Status == http.StatusTooManyRequests) &&
				!s.recordAntigravity429State(ctx, cfg, actualModel, &rateLimit, reqCtx.attemptStartTime) {
				cooldownModel := actualModel
				if cfg.UsesZAIOAuth() && res.zaiTrial {
					cooldownModel = zaiTrialModelKey(actualModel)
				}
				input := cooldownInputForModel(httpErrorInput(cfg.ID, keyIndex, &rateLimit), cooldownModel)
				input.StartedAt = reqCtx.attemptStartTime
				var until time.Time
				if cfg.UsesZAIOAuth() && isZAITrialModel(cooldownModel) {
					until = s.evaluateZAITrialCooldown(cfg, input).Until
				} else {
					until = s.cooldownManager.Evaluate(s.completeCooldownInput(cfg, input)).Until
				}
				if codeBuddyModelLimit || until.After(time.Now()) {
					// 请求已取消；冷却针对上游限流，ZCode 体验路径不能因取消跳过写入。
					s.applyCooldownDecision(context.WithoutCancel(ctx), cfg, input)
				}
			}
		}
		result, action := s.handleNetworkError(
			ctx, cfg, keyIndex, actualModel, selectedKey, reqCtx.tokenID, reqCtx.clientIP,
			duration, err, res, reqCtx, deferChannelCooldown,
		)
		return result, action, nil
	}

	// 处理成功响应（仅当err==nil且状态码2xx时）
	if res.Status >= 200 && res.Status < 300 {
		if result, action, handled := s.handleSuccessfulForwardAnomaly(
			ctx, cfg, keyIndex, actualModel, selectedKey, res, duration, reqCtx, w, deferChannelCooldown,
		); handled {
			return result, action, nil
		}

		result, action := s.handleProxySuccess(ctx, cfg, keyIndex, actualModel, selectedKey, res, duration, reqCtx)
		return result, action, nil
	}

	openCodeProtocolUnsupported := !res.ResponseCommitted &&
		isOpenCodeModelProtocolUnsupported(cfg, baseURL, res.Status, res.Body)
	messagesDispatchForbidden := !res.ResponseCommitted && upstreamProtocol == protocol.Anthropic &&
		util.IsMessagesDispatchForbidden(res.Status, res.Body)
	if openCodeProtocolUnsupported || (cfg.GetProtocolTransformMode() != model.ProtocolTransformModeUpstream &&
		!res.zaiTrial && // 固定体验端点的拒绝不能用于推断配置 URL 的协议能力。
		!isAntigravityModelNotFound(cfg, res.Status) &&
		(messagesDispatchForbidden || isProtocolEndpointMissing(res))) {
		logged := s.logProtocolCapabilityFallback(
			reqCtx, cfg, actualModel, selectedKey, res.Status, duration, res,
			fmt.Sprintf("upstream protocol %s rejected request", upstreamProtocol),
		)
		return &proxyResult{
			status:                    res.Status,
			header:                    res.Header,
			body:                      res.Body,
			channelID:                 &cfg.ID,
			duration:                  duration,
			succeeded:                 false,
			nextAction:                cooldown.ActionRetryChannel,
			proxyLogWritten:           logged,
			protocolCapabilityMissing: true,
			requestScopedProtocolMiss: messagesDispatchForbidden,
		}, cooldown.ActionRetryChannel, nil
	}

	// 处理错误响应
	result, action := s.handleProxyErrorResponse(
		ctx, cfg, keyIndex, actualModel, selectedKey, res, duration, reqCtx,
		deferChannelCooldown, forceReturnClient, modelCapacityRateLimited,
	)
	if result != nil {
		result.antigravityCapacity429 = modelCapacityRateLimited
	}
	return result, action, nil
}

// repairedRequestStillRejected 判断请求体修复后的上游错误是否仍只是通用请求拒绝。
// 渠道冷却规则命中，或 Key/凭证/配额等专门分类的 400，都不是请求语义问题。
func (s *Server) repairedRequestStillRejected(cfg *model.Config, res *fwResult) bool {
	if res == nil || res.Status != http.StatusBadRequest {
		return false
	}
	statusCode := res.UpstreamStatus
	if statusCode == 0 {
		statusCode = res.Status
	}
	rules, _ := s.effectiveChannelCooldownDetectionRules(cfg.CooldownDetectionRules)
	detection := cooldown.EvaluateCooldownDetectionRules(rules, cooldown.DetectionInput{
		StatusCode: statusCode,
		ErrorBody:  res.Body,
	}, time.Now())
	if detection.Actionable {
		return false
	}
	return util.IsGenericRequestRejection(res.Status, res.Header, res.Body)
}

func shouldRetryCodexInvalidEncryptedContent(
	upstreamProtocol protocol.Protocol,
	cfg *model.Config,
	plan protocol.TransformPlan,
	res *fwResult,
) bool {
	if upstreamProtocol != protocol.Codex || res == nil || res.ResponseCommitted {
		return false
	}
	errorBody, status := forwardResultErrorPayload(res)
	if status != http.StatusBadRequest &&
		(status != http.StatusBadGateway || !isCodexEncryptedFunctionOutputError(errorBody)) {
		return false
	}
	if !plan.NeedsTransform {
		return isInvalidEncryptedContentError(errorBody)
	}
	if cfg == nil || !cfg.UsesXAIOAuth() {
		return false
	}
	return isInvalidEncryptedContentError(errorBody) || codexBodyHasEncryptedInputItems(plan.TranslatedBody)
}

const codexEncryptedFunctionOutputError = "Encrypted function output content could not be decrypted or decoded."

func isCodexEncryptedFunctionOutputError(body []byte) bool {
	if strings.TrimSpace(string(body)) == codexEncryptedFunctionOutputError {
		return true
	}
	if !gjson.ValidBytes(body) {
		return false
	}
	root := gjson.ParseBytes(body)
	for _, path := range []string{"error.message", "response.error.message", "message", "error", "detail"} {
		message := root.Get(path)
		if message.Type == gjson.String && strings.TrimSpace(message.String()) == codexEncryptedFunctionOutputError {
			return true
		}
	}
	return false
}

func isInvalidEncryptedContentError(body []byte) bool {
	if isCodexEncryptedFunctionOutputError(body) {
		return true
	}
	if !gjson.ValidBytes(body) {
		return false
	}
	root := gjson.ParseBytes(body)
	// OpenAI Responses 的 response.failed 把错误放在 response.error。
	code := ""
	for _, path := range []string{"error.code", "response.error.code", "code"} {
		if code = strings.ToLower(strings.TrimSpace(root.Get(path).String())); code != "" {
			break
		}
	}
	if code == "invalid_encrypted_content" {
		return true
	}
	message := codexErrorMessage(root)
	if strings.Contains(message, "invalid_encrypted_content") {
		return true
	}
	if strings.Contains(message, "encrypted content") &&
		(strings.Contains(message, "could not be verified") ||
			strings.Contains(message, "could not be decrypted") ||
			strings.Contains(message, "could not be parsed") ||
			strings.Contains(message, "could not decode")) {
		return true
	}
	// Packy uses the Responses error shape with a provider-specific
	// `invalid-argument` code and keeps the field name's underscore in its
	// message: "Could not decrypt the provided encrypted_content. Ensure the
	// value is the unmodified encrypted_content from a previous response.".
	// Keep the surrounding provenance wording in the predicate so an unrelated
	// decryption failure does not trigger a replay that drops conversation state.
	if strings.Contains(message, "encrypted_content") &&
		strings.Contains(message, "could not decrypt") &&
		(strings.Contains(message, "unmodified encrypted_content") ||
			strings.Contains(message, "previous response")) {
		return true
	}
	return isCodexCompactionBlobMessage(message)
}

func codexErrorMessage(root gjson.Result) string {
	message := strings.TrimSpace(root.Get("error.message").String())
	if message == "" && root.Get("error").Type == gjson.String {
		message = root.Get("error").String()
	}
	if message == "" {
		message = root.Get("response.error.message").String()
	}
	if message == "" {
		message = root.Get("message").String()
	}
	return strings.ToLower(message)
}

/**
 * @brief Codex reasoning 修复的策略名，写入日志与渠道测试结果
 */
const (
	stripCodexRejectedReasoningStrategy = "strip_codex_rejected_reasoning" ///< 只删携带密文的 reasoning 条目
	stripCodexThinkingStrategy          = "strip_codex_thinking"           ///< 删除 reasoning 配置及全部 reasoning 条目
)

/**
 * @brief 上游拒收加密 reasoning 的已知文案，均匹配小写消息
 * @details 点名密文的文案可能内嵌在转义 JSON 中，按子串匹配；“not supported” 须在句末，
 * 避免截走针对其他位置的说明。未说明原因的文案必须整句相等。
 */
var (
	codexSealedReasoningRejection = regexp.MustCompile(`invalid encrypted reasoning|encrypted reasoning was created for a different account or provider|encrypted content is not supported(?:[.\\"]|$)`)
	codexUnnamedRejection         = regexp.MustCompile(`^(?:command code(?: plan)?: )?the provider rejected this request\.?(?: \((?:type: invalid_request_error|code: invalid_value)(?:, param: input)?\)\.?)?(?: \(http 400\))?$`)
)

/**
 * @brief 判断上游 400 是否可能由历史中的加密 reasoning 引起
 * @param upstreamProtocol 上游协议，仅 Codex 适用
 * @param res 本次上游结果；nil 或响应已提交时不适用
 * @return 命中已知拒收文案，且错误未指向 input 以外的参数或 include 配置时为 true
 * @note 与 isInvalidEncryptedContentError 分开：后者参与 SSE 状态归类，扩大会把 429/503 改判为 400
 */
func isCodexRejectedReasoning(upstreamProtocol protocol.Protocol, res *fwResult) bool {
	if upstreamProtocol != protocol.Codex || res == nil || res.ResponseCommitted {
		return false
	}
	body, status := forwardResultErrorPayload(res)
	if status != http.StatusBadRequest || !gjson.ValidBytes(body) {
		return false
	}
	root := gjson.ParseBytes(body)
	// message 与 param/type/code 必须取自同一对象，否则会漏看指向其他参数的 param。
	detail, message := root, ""
	for _, source := range []gjson.Result{root.Get("error"), root.Get("response.error"), root} {
		if message = source.Get("message").String(); message != "" {
			detail = source
			break
		}
	}
	for _, path := range []string{"error", "detail"} {
		if text := root.Get(path); message == "" && text.Type == gjson.String {
			message = text.String()
		}
	}
	message = strings.ToLower(strings.TrimSpace(message))
	param := detail.Get("param").String()
	if param != "" && param != "input" && !strings.HasPrefix(param, "input[") ||
		strings.Contains(message, "include") || strings.Contains(message, "reasoning.encrypted_content") {
		return false
	}
	if codexSealedReasoningRejection.MatchString(message) {
		return true
	}
	return codexUnnamedRejection.MatchString(message) &&
		slices.Contains([]string{"", "invalid_request_error", "error", "response.failed"}, detail.Get("type").String()) &&
		slices.Contains([]string{"", "invalid_request_error", "invalid_value"}, detail.Get("code").String())
}

/**
 * @brief 判断实际发送体能否通过剥离加密 reasoning 修复本次拒绝
 * @param upstreamProtocol 上游协议
 * @param sentBody 实际发送体；原生 WebSocket 续轮时是增量体，不是完整回放体
 * @param res 本次上游结果
 * @return 拒绝命中、发送体含加密 reasoning 且删除后仍有其他输入时为 true
 */
func canStripCodexRejectedReasoning(upstreamProtocol protocol.Protocol, sentBody []byte, res *fwResult) bool {
	if !isCodexRejectedReasoning(upstreamProtocol, res) {
		return false
	}
	_, ok := codexBodyWithoutSealedReasoning(sentBody)
	return ok
}

func isCodexCompactionBlobMessage(message string) bool {
	return strings.Contains(message, "compaction blob") &&
		(strings.Contains(message, "could not decode") || strings.Contains(message, "unmodified from the compact response"))
}

func shouldRetryAnyrouterCodexInvalidResponsesRequest(upstreamProtocol protocol.Protocol, cfg *model.Config, res *fwResult) bool {
	if upstreamProtocol != protocol.Codex || cfg == nil ||
		!strings.Contains(strings.ToLower(cfg.Name), "anyrouter") ||
		res == nil || res.ResponseCommitted {
		return false
	}
	errorBody, status := forwardResultErrorPayload(res)
	return status == http.StatusBadRequest && isInvalidResponsesRequestError(errorBody)
}

func isInvalidResponsesRequestError(body []byte) bool {
	var payload struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := sonic.Unmarshal(body, &payload); err != nil {
		return false
	}
	code := strings.ToLower(payload.Error.Code)
	if code == "invalid_responses_request" {
		return true
	}
	return strings.Contains(strings.ToLower(payload.Error.Message), "invalid_responses_request")
}

/**
 * @brief 为可修复的上游拒绝生成重发正文；明确的 Trial 验证与风控拒绝不重放。
 * @param upstreamProtocol 当前尝试的上游协议。
 * @param cfg 当前渠道；允许为空的通用修复不依赖渠道配置。
 * @param target 当前尝试的目标地址。
 * @param plan 当前请求的正文修复基准。
 * @param res 上游结果；为空或不可修复时不生成正文。
 * @return 修复后的正文；没有修复时为 nil。
 * @return 实际采用的修复策略；没有修复时为空。
 * @return 允许按修复正文重发时为 true。
 */
func retryBodyForRejectedRequest(
	upstreamProtocol protocol.Protocol,
	cfg *model.Config,
	target *url.URL,
	plan protocol.TransformPlan,
	res *fwResult,
) ([]byte, string, bool) {
	if res != nil && res.zaiTrial {
		body, _ := forwardResultErrorPayload(res)
		// 业务终态优先于正文校验文案，避免修复器绕过账号风控或人机验证。
		if isZAITrialVerificationError(body) {
			return nil, "", false
		}
	}
	if retryBody, ok := antigravityThinkingSignatureRetryBody(cfg, plan, res); ok {
		return retryBody, stripAntigravityInvalidThinkingSignatureStrategy, true
	}
	if retryBody, strategy, ok := codeBuddyRetryBodyFor11128(upstreamProtocol, cfg, plan, res); ok {
		return retryBody, strategy, true
	}
	if retryBody, ok := codeBuddyRetryBodyForNamedToolChoice(upstreamProtocol, cfg, plan, res); ok {
		return retryBody, codeBuddyNamedToolChoiceStrategy, true
	}
	if retryBody, strategy, ok := anthropicRetryBodyFor400(upstreamProtocol, cfg, target, plan, res); ok {
		return retryBody, strategy, true
	}
	if retryBody, strategy, ok := qoderRetryBodyForMaxTokens(upstreamProtocol, cfg, plan, res); ok {
		return retryBody, strategy, true
	}
	if retryBody, strategy, ok := openAIRetryBodyForMaxTokens(upstreamProtocol, plan, res); ok {
		return retryBody, strategy, true
	}
	if retryBody, strategy, ok := responsesRetryBodyForUnknownParameter(upstreamProtocol, plan, res); ok {
		return retryBody, strategy, true
	}
	if retryBody, strategy, ok := responsesRetryBodyForMissingRequiredParameter(plan, res); ok {
		return retryBody, strategy, true
	}
	if retryBody, strategy, ok := responsesRetryBodyForMissingStoredInputItem(plan, res); ok {
		return retryBody, strategy, true
	}
	if retryBody, strategy, ok := responsesRetryBodyForForeignResource(upstreamProtocol, plan, res); ok {
		return retryBody, strategy, true
	}
	return codexRetryBodyFor400(upstreamProtocol, cfg, plan, res)
}

func codexRetryBodyFor400(
	upstreamProtocol protocol.Protocol,
	cfg *model.Config,
	plan protocol.TransformPlan,
	res *fwResult,
) ([]byte, string, bool) {
	if shouldRetryCodexInvalidEncryptedContent(upstreamProtocol, cfg, plan, res) {
		if retryBody, ok := codexBodyWithoutEncryptedInputItems(plan.TranslatedBody); ok {
			return retryBody, "strip_codex_encrypted_input", true
		}
		// 上一级修复后仍被拒（或无可删的加密推理）时，加密片段本身无法解密。
		if retryBody, ok := codexBodyWithEncryptedContentPartsReplaced(plan.TranslatedBody); ok {
			return retryBody, "replace_codex_encrypted_parts", true
		}
	}
	if shouldRetryAnyrouterCodexInvalidResponsesRequest(upstreamProtocol, cfg, res) {
		if retryBody, ok := codexBodyWithoutEncryptedContent(plan.TranslatedBody); ok {
			return retryBody, "strip_codex_encrypted_content", true
		}
	}
	if isCodexRejectedReasoning(upstreamProtocol, res) {
		if retryBody, ok := codexBodyWithoutSealedReasoning(plan.TranslatedBody); ok {
			return retryBody, stripCodexRejectedReasoningStrategy, true
		}
	}
	if shouldRetryCodexUnsupportedThinking(upstreamProtocol, res) {
		if retryBody, ok := codexBodyWithoutThinking(plan.TranslatedBody); ok {
			return retryBody, stripCodexThinkingStrategy, true
		}
	}
	return nil, "", false
}

// modelCapacityRetryStrategy 与其余重试策略保持同一形状：英文 snake_case 标识符，
// 便于日志和渠道测试结果按前缀统一解析。
func modelCapacityRetryStrategy(retries int) string {
	return fmt.Sprintf("model_capacity_retry_%d", retries)
}

// appendSendStrategy keeps the body rewrite a single upstream send applied
// (res.RetryStrategy before aggregation) so later sends do not erase it.
func appendSendStrategy(strategies []string, res *fwResult) []string {
	if res == nil || res.RetryStrategy == "" || hasRetryStrategy(strategies, res.RetryStrategy) {
		return strategies
	}
	return append(strategies, res.RetryStrategy)
}

func hasRetryStrategy(strategies []string, strategy string) bool {
	return slices.Contains(strategies, strategy)
}

func shouldRetryCodexUnsupportedThinking(upstreamProtocol protocol.Protocol, res *fwResult) bool {
	if upstreamProtocol != protocol.Codex || res == nil || res.ResponseCommitted {
		return false
	}
	errorBody, status := forwardResultErrorPayload(res)
	return status == http.StatusBadRequest && isUnsupportedThinkingError(errorBody)
}

func isUnsupportedThinkingError(body []byte) bool {
	var payload struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Param   string `json:"param"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := sonic.Unmarshal(body, &payload); err != nil {
		return false
	}

	code := strings.ToLower(strings.TrimSpace(payload.Error.Code))
	message := strings.ToLower(strings.TrimSpace(payload.Error.Message))
	param := strings.ToLower(strings.TrimSpace(payload.Error.Param))
	typ := strings.ToLower(strings.TrimSpace(payload.Error.Type))

	mentionsThinking := strings.Contains(message, "reasoning") ||
		strings.Contains(message, "thinking") ||
		strings.Contains(param, "reasoning") ||
		strings.Contains(param, "thinking")
	if !mentionsThinking {
		return false
	}

	switch code {
	case "unsupported_parameter", "invalid_request_error", "invalid_responses_request", "unknown_parameter":
		return true
	}
	if typ == "invalid_request_error" {
		return true
	}
	return strings.Contains(message, "unsupported") ||
		strings.Contains(message, "unknown parameter") ||
		strings.Contains(message, "not support") ||
		strings.Contains(message, "does not support") ||
		strings.Contains(message, "invalid")
}

func codexBodyWithoutEncryptedInputItems(body []byte) ([]byte, bool) {
	input := parseJSONBytesNoCopy(body).Get("input")
	if !input.IsArray() {
		return nil, false
	}
	updated, decoded := codexBodyWithRelayMessagesDecoded(body, input)
	// Only encrypted reasoning is provider-private retry metadata. Keep
	// compaction and tool call/output items so the replay retains its history.
	removed := false
	retainedHistory := false
	for _, item := range input.Array() {
		if isCodexEncryptedReasoningItem(item) {
			removed = true
			continue
		}
		retainedHistory = true
	}
	if removed && retainedHistory {
		return deleteCodexInputItems(updated, isCodexEncryptedReasoningItem)
	}
	if !decoded {
		return nil, false
	}
	return updated, true
}

const codexEncryptedContentPlaceholder = "[encrypted content omitted: the upstream could not decrypt it]"

// 当前 agent_message 携带本轮任务，不能像历史密文一样丢弃；尾部配置项不算新输入。
func codexCurrentEncryptedAgentTaskIndex(input gjson.Result) int {
	items := input.Array()
	for index, item := range slices.Backward(items) {
		switch item.Get("type").String() {
		case "compaction_trigger", "additional_tools", "configuration_update":
			continue
		case "agent_message":
			for _, part := range item.Get("content").Array() {
				if part.Get("type").String() == "encrypted_content" && part.Get("encrypted_content").String() != "" {
					return index
				}
			}
		}
		break
	}
	return -1
}

// codexBodyWithEncryptedContentPartsReplaced replaces historical encrypted
// parts with placeholders, retaining the current agent task and call_id pairs.
func codexBodyWithEncryptedContentPartsReplaced(body []byte) ([]byte, bool) {
	input := parseJSONBytesNoCopy(body).Get("input")
	if !input.IsArray() {
		return nil, false
	}
	updated := body
	replaced := false
	currentTask := codexCurrentEncryptedAgentTaskIndex(input)
	for itemIndex, item := range input.Array() {
		if itemIndex == currentTask {
			continue
		}
		for _, field := range []string{"output", "content"} {
			parts := item.Get(field)
			if !parts.IsArray() {
				continue
			}
			for partIndex, part := range parts.Array() {
				if part.Get("type").String() != "encrypted_content" {
					continue
				}
				next, err := sjson.SetBytes(updated, fmt.Sprintf("input.%d.%s.%d", itemIndex, field, partIndex), struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}{Type: "input_text", Text: codexEncryptedContentPlaceholder})
				if err != nil {
					return nil, false
				}
				updated = next
				replaced = true
			}
		}
	}
	return updated, replaced
}

func isCodexEncryptedReasoningItem(item gjson.Result) bool {
	return item.IsObject() &&
		item.Get("type").Type == gjson.String &&
		item.Get("type").String() == "reasoning" &&
		item.Get("encrypted_content").Exists()
}

/**
 * @brief 判断条目是否为携带非空密文的 reasoning
 * @param item input 数组中的条目
 * @return 密文缺失、不是字符串或为空白时为 false
 */
func isCodexSealedReasoningItem(item gjson.Result) bool {
	ciphertext := item.Get("encrypted_content")
	return isCodexEncryptedReasoningItem(item) && ciphertext.Type == gjson.String && strings.TrimSpace(ciphertext.String()) != ""
}

/**
 * @brief 删除携带密文的 reasoning 条目，保留 reasoning 配置、compaction 与其他输入
 * @param body Codex Responses 请求体
 * @return 删除后的请求体；未删除时为 nil
 * @return 没有可删条目，或删除后不剩其他输入时为 false
 */
func codexBodyWithoutSealedReasoning(body []byte) ([]byte, bool) {
	input := parseJSONBytesNoCopy(body).Get("input").Array()
	if !slices.ContainsFunc(input, func(item gjson.Result) bool { return !isCodexSealedReasoningItem(item) }) {
		return nil, false
	}
	return deleteCodexInputItems(body, isCodexSealedReasoningItem)
}

func codexBodyHasEncryptedInputItems(body []byte) bool {
	input := parseJSONBytesNoCopy(body).Get("input")
	if !input.IsArray() {
		return false
	}
	for _, item := range input.Array() {
		if item.IsObject() && item.Get("encrypted_content").Exists() {
			return true
		}
	}
	return false
}

func codexBodyWithoutThinking(body []byte) ([]byte, bool) {
	if !gjson.ParseBytes(body).IsObject() {
		return nil, false
	}
	updated := body
	removed := false
	if gjson.GetBytes(updated, "reasoning").Exists() {
		var err error
		updated, err = sjson.DeleteBytes(updated, "reasoning")
		if err != nil {
			return nil, false
		}
		removed = true
	}
	if include := gjson.GetBytes(updated, "include"); include.IsArray() {
		indices := make([]int, 0)
		for index, value := range include.Array() {
			if value.Type == gjson.String && strings.HasPrefix(value.String(), "reasoning.") {
				indices = append(indices, index)
			}
		}
		for _, indice := range slices.Backward(indices) {
			var err error
			updated, err = sjson.DeleteBytes(updated, fmt.Sprintf("include.%d", indice))
			if err != nil {
				return nil, false
			}
			removed = true
		}
		if len(indices) > 0 && len(gjson.GetBytes(updated, "include").Array()) == 0 {
			updated, _ = sjson.DeleteBytes(updated, "include")
		}
	}
	if filtered, ok := deleteCodexInputItems(updated, func(item gjson.Result) bool {
		return item.Get("type").Type == gjson.String && item.Get("type").String() == "reasoning"
	}); ok {
		updated = filtered
		removed = true
	}
	if !removed {
		return nil, false
	}
	return updated, true
}

/**
 * @brief 规整发往 Codex Responses 上游的请求体。
 * @param cfg 本次使用的渠道配置，可为空。
 * @param upstreamProtocol 上游协议。
 * @param requestPath 上游请求路径。
 * @param body 待规整的请求体。
 * @return 规整后的请求体，其他请求原样返回。
 */
func prepareCodexResponsesBodyForUpstream(cfg *model.Config, upstreamProtocol protocol.Protocol, requestPath string, body []byte) []byte {
	if upstreamProtocol != protocol.Codex ||
		protocol.DetectRequestFamily(requestPath) != protocol.RequestFamilyResponses {
		return body
	}
	body = clampCodexMaxOutputTokens(body)
	body = sanitizeCodexInputItemIDs(body)
	body = normalizeCodexToolSchemas(body, cfg.UsesCodexOAuth())
	// Anyrouter rejects Codex's per-content classification metadata.
	if cfg != nil && strings.Contains(strings.ToLower(cfg.Name), "anyrouter") {
		for index, item := range parseJSONBytesNoCopy(body).Get("input").Array() {
			if !item.Get("internal_chat_message_metadata_passthrough.content_item_kinds").Exists() {
				continue
			}
			path := fmt.Sprintf("input.%d.internal_chat_message_metadata_passthrough.content_item_kinds", index)
			if stripped, err := sjson.DeleteBytes(body, path); err == nil {
				body = stripped
			}
		}
	}
	if normalized, ok := normalizeCodexToolSearchInputItems(body); ok {
		body = normalized
	}
	if isAnyrouterChannel(cfg) {
		if stripped, ok := codexBodyWithoutToolSearchOnlyInputItems(body); ok {
			return stripped
		}
	}
	return body
}

// clampCodexMaxOutputTokens raises a positive max_output_tokens below the
// Responses minimum of 16; the upstream 400 would otherwise cool the model.
func clampCodexMaxOutputTokens(body []byte) []byte {
	if budget := gjson.GetBytes(body, "max_output_tokens"); budget.Type == gjson.Number && budget.Num > 0 && budget.Num < 16 {
		body, _ = sjson.SetBytes(body, "max_output_tokens", 16)
	}
	return body
}

func normalizeCodexToolSearchInputItems(body []byte) ([]byte, bool) {
	root := parseJSONBytesNoCopy(body)
	if !root.IsObject() {
		return nil, false
	}
	input := root.Get("input")
	if !input.IsArray() {
		return nil, false
	}

	changed := false
	deleteIndexes := make([]int, 0)
	updated := body
	for index, item := range input.Array() {
		if !item.IsObject() {
			continue
		}
		typValue := item.Get("type")
		if typValue.Type != gjson.String {
			continue
		}
		typ := typValue.String()
		if !strings.HasPrefix(typ, "tool_search_") {
			continue
		}
		rawArgs := item.Get("arguments")
		if !rawArgs.Exists() {
			continue
		}
		if rawArgs.IsObject() {
			continue
		}
		if rawArgs.Type != gjson.String {
			deleteIndexes = append(deleteIndexes, index)
			changed = true
			continue
		}
		argsRaw := []byte(rawArgs.String())
		if !isMutableJSONObject(argsRaw) {
			deleteIndexes = append(deleteIndexes, index)
			changed = true
			continue
		}
		var err error
		updated, err = sjson.SetRawBytes(updated, fmt.Sprintf("input.%d.arguments", index), argsRaw)
		if err != nil {
			return nil, false
		}
		changed = true
	}
	if !changed {
		return nil, false
	}
	for _, deleteIndexe := range slices.Backward(deleteIndexes) {
		var err error
		updated, err = sjson.DeleteBytes(updated, fmt.Sprintf("input.%d", deleteIndexe))
		if err != nil {
			return nil, false
		}
	}
	return updated, true
}

func codexBodyWithoutToolSearchOnlyInputItems(body []byte) ([]byte, bool) {
	return deleteCodexInputItems(body, func(item gjson.Result) bool {
		return strings.HasPrefix(item.Get("type").String(), "tool_search_")
	})
}

func deleteCodexInputItems(body []byte, shouldDrop func(gjson.Result) bool) ([]byte, bool) {
	root := parseJSONBytesNoCopy(body)
	if !root.IsObject() {
		return nil, false
	}
	input := root.Get("input")
	if !input.IsArray() {
		return nil, false
	}
	indices := make([]int, 0)
	for index, item := range input.Array() {
		if shouldDrop(item) {
			indices = append(indices, index)
		}
	}
	if len(indices) == 0 {
		return nil, false
	}
	updated := body
	for _, indice := range slices.Backward(indices) {
		var err error
		updated, err = sjson.DeleteBytes(updated, fmt.Sprintf("input.%d", indice))
		if err != nil {
			return nil, false
		}
	}
	return updated, true
}

func codexBodyWithoutEncryptedContent(body []byte) ([]byte, bool) {
	if !gjson.ParseBytes(body).IsObject() {
		return nil, false
	}
	paths := make([]string, 0)
	collectJSONKeyPaths(gjson.ParseBytes(body), "", "encrypted_content", 0, &paths)
	if len(paths) == 0 {
		return nil, false
	}
	// 无需按长度排序：collectJSONKeyPaths 命中目标键后不再下钻，
	// 因此不会产出互相嵌套的路径；删除对象成员也不会移动兄弟数组下标。
	updated := body
	removed := false
	currentTask := codexCurrentEncryptedAgentTaskIndex(parseJSONBytesNoCopy(body).Get("input"))
	taskPath := sjsonPathJoin(sjsonObjectPathJoin("", "input"), fmt.Sprint(currentTask)) + "."
	for _, path := range paths {
		if currentTask >= 0 && strings.HasPrefix(path, taskPath) {
			continue
		}
		var err error
		updated, err = sjson.DeleteBytes(updated, path)
		if err != nil {
			return nil, false
		}
		removed = true
	}
	return updated, removed
}

func collectJSONKeyPaths(value gjson.Result, prefix, key string, depth int, paths *[]string) {
	if depth > jsonWalkMaxDepth {
		return
	}
	if value.IsObject() {
		// Compaction payloads carry opaque conversation history. Keep the entire
		// subtree intact when stripping optional encrypted content elsewhere.
		typ := value.Get("type")
		if typ.Type == gjson.String &&
			(typ.String() == "compaction" || typ.String() == "compaction_summary") {
			return
		}
		value.ForEach(func(name, child gjson.Result) bool {
			childPath := sjsonObjectPathJoin(prefix, name.String())
			if name.String() == key {
				*paths = append(*paths, childPath)
				return true
			}
			collectJSONKeyPaths(child, childPath, key, depth+1, paths)
			return true
		})
		return
	}
	if value.IsArray() {
		for index, child := range value.Array() {
			childPath := sjsonPathJoin(prefix, fmt.Sprintf("%d", index))
			collectJSONKeyPaths(child, childPath, key, depth+1, paths)
		}
	}
}

// ============================================================================
// 渠道内Key重试
// ============================================================================

// tryChannelWithKeys 在单个渠道内尝试多个Key（Key级重试）
// 从proxy.go提取，遵循SRP原则
// buildCtxDoneResult 构造 ctx 取消/超时时的 proxyResult，统一 fail-fast 路径。
func buildCtxDoneResult(cfg *model.Config, ctxErr error) *proxyResult {
	status := util.StatusClientClosedRequest
	isClientCanceled := errors.Is(ctxErr, context.Canceled)
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		status = http.StatusGatewayTimeout
	}
	return &proxyResult{
		status:           status,
		body:             []byte(`{"error":"` + ctxErr.Error() + `"}`),
		channelID:        &cfg.ID,
		succeeded:        false,
		isClientCanceled: isClientCanceled,
		nextAction:       cooldown.ActionReturnClient,
	}
}

/**
 * @brief 计算一次请求在当前渠道可尝试的 Key 数量。
 * @param cfg 渠道配置；启用故障优先换 Key 时可尝试全部候选。
 * @param count 当前模型允许的候选 Key 数量。
 * @return 受候选数和全局 Key 尝试上限约束的次数。
 */
func (s *Server) channelKeyAttemptLimit(cfg *model.Config, count int) int {
	if cfg.RetryOtherKeysOnFailure {
		return count
	}
	return min(s.maxKeyRetries, count)
}

// selectKeyWithFallback 在 triedKeys 之外选 Key：先 SelectAvailableKey，
// 启用 cooldown fallback 时再 SelectCooldownFallbackKey；全部失败包装 ErrAllKeysUnavailable。
func (s *Server) selectKeyWithFallback(cfg *model.Config, apiKeys []*model.APIKey, triedKeys map[int]bool) (int, string, error) {
	keyIndex, selectedKey, selectErr := s.keySelector.SelectAvailableKey(cfg.ID, apiKeys, triedKeys)
	if selectErr != nil && cfg.CooldownFallback {
		keyIndex, selectedKey, selectErr = s.keySelector.SelectCooldownFallbackKey(cfg.ID, apiKeys, triedKeys)
	}
	if selectErr != nil {
		return 0, "", fmt.Errorf("%w: %v", ErrAllKeysUnavailable, selectErr)
	}
	return keyIndex, selectedKey, nil
}

func selectPinnedCodexWebsocketKey(
	cfg *model.Config,
	apiKeys []*model.APIKey,
	triedKeys map[int]bool,
	session *codexUpstreamWebsocketSession,
) (int, string, bool) {
	target, ok := session.affinitySnapshot()
	if !ok || target.channelID != cfg.ID {
		return 0, "", false
	}
	now := time.Now()
	for _, apiKey := range apiKeys {
		if apiKey == nil || apiKey.Disabled || apiKey.IsCoolingDown(now) || triedKeys[apiKey.KeyIndex] {
			continue
		}
		if codexWebsocketKeyHash(apiKey.APIKey) == target.keyHash {
			return apiKey.KeyIndex, apiKey.APIKey, true
		}
	}
	return 0, "", false
}

// keyByIndex 在 Key 切片中按语义索引（APIKey.KeyIndex）定位，未找到返回 nil。
func keyByIndex(apiKeys []*model.APIKey, keyIndex int) *model.APIKey {
	for _, apiKey := range apiKeys {
		if apiKey != nil && apiKey.KeyIndex == keyIndex {
			return apiKey
		}
	}
	return nil
}

func (s *Server) filterAPIKeysForModelRow(cfg *model.Config, apiKeys []*model.APIKey, selected modelRoutingSelection, requestProtocol string) ([]*model.APIKey, bool) {
	filtered := make([]*model.APIKey, 0, len(apiKeys))
	for _, key := range apiKeys {
		if s.keyAllowsModelRow(cfg, key, selected, requestProtocol) {
			filtered = append(filtered, key)
		}
	}
	return filtered, len(filtered) != len(apiKeys)
}

// recordSuccessTTFBToSelector 在2xx响应里把TTFB回报给URLSelector。
// 非2xx/无延迟数据直接跳过。优先用 firstByteTime，缺失时回退到 duration。
func recordSuccessTTFBToSelector(selector *URLSelector, channelID int64, urlStr string, result *proxyResult) {
	if selector == nil || result == nil {
		return
	}
	if result.status < 200 || result.status >= 300 {
		return
	}
	ttfb := time.Duration(result.firstByteTime * float64(time.Second))
	if ttfb <= 0 {
		ttfb = time.Duration(result.duration * float64(time.Second))
	}
	if ttfb > 0 {
		selector.RecordLatency(channelID, urlStr, ttfb)
	}
}

/**
 * @brief 在选定 Key 上尝试兼容的 URL，跳过候选时保留已有请求失败。
 * @param ctx 请求上下文；取消后停止尝试。
 * @param cfg 当前渠道配置。
 * @param urls 当前渠道的运行时 URL 列表。
 * @param selector URL 排序与冷却状态；nil 时按配置顺序尝试。
 * @param keyIndex 当前 Key 序号，OAuth 使用 cooldown.NoKeyIndex。
 * @param selectedKey 本轮上游认证材料。
 * @param selectedAPIKey 当前 Key 的模型范围；OAuth 可为 nil。
 * @param reqCtx 本轮代理状态，随尝试更新。
 * @param w 客户端响应写入器。
 * @return 必须立即返回的结果；nil 时由调用方处理最后失败。
 * @return 供 Key 重试决策的最后失败；尚无失败时为 nil。
 * @return URL 配置无效或尝试无法执行时返回错误，正常完成尝试返回 nil。
 * @note 可发送上游请求、写客户端响应、更新冷却和日志；模型级错误不触发同渠道 URL 回退。
 */
func (s *Server) attemptKeyAcrossURLs(
	ctx context.Context,
	cfg *model.Config,
	urls []string,
	selector *URLSelector,
	keyIndex int,
	selectedKey string,
	selectedAPIKey *model.APIKey,
	reqCtx *proxyRequestContext,
	w http.ResponseWriter,
) (immediate *proxyResult, urlLastFailure *proxyResult, err error) {
	sortedURLs := orderChannelAttemptURLs(selector, cfg, urls)
	if len(sortedURLs) == 0 {
		return nil, nil, fmt.Errorf("no enabled URLs configured for channel %d", cfg.ID)
	}
	clientProtocol := reqCtx.clientProtocol
	transformMode := cfg.GetProtocolTransformMode()
	if transformMode == model.ProtocolTransformModeAuto {
		// auto 模式先让未声明协议的 URL 用客户端原协议探测；只有原协议不支持时才进入转换候选。
		sortedURLs = prioritizeAutomaticProtocolURLs(sortedURLs, cfg.URLs)
	}
	if target, ok := reqCtx.nativeCodexWS.affinitySnapshot(); ok &&
		target.channelID == cfg.ID && target.keyHash == codexWebsocketKeyHash(selectedKey) {
		sortedURLs = prioritizePinnedCodexWebsocketURL(sortedURLs, target.url, reqCtx.requestPath, reqCtx.rawQuery)
	}
	if transformMode == model.ProtocolTransformModeLocal {
		sortedURLs = prioritizeDeclaredProtocolURLs(sortedURLs, cfg.URLs)
	}
	localProtocolOrder := localUpstreamProtocolOrder(cfg.URLs)
	if cfg.AntigravityCredits {
		sortedURLs = sortedURLs[:1]
	}
	requestFamily := protocol.DetectRequestFamily(reqCtx.requestPath)
	urlsCount := len(sortedURLs)
	var urlPolicy channelURLAttemptPolicy
	var deferredFallbackLog *model.LogEntry
	var keyTargetSkipped bool
	capabilityModel := s.protocolCapabilityModel(cfg, reqCtx, requestFamily)
	defer func() {
		if deferredFallbackLog != nil {
			s.addProxyLog(reqCtx, deferredFallbackLog)
		}
	}()
	for urlIdx, urlEntry := range sortedURLs {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return buildCtxDoneResult(cfg, ctxErr), nil, nil
		}

		attemptBaseURL := urlEntry.url
		if _, bridge := s.imagesResponsesModel(cfg, reqCtx); bridge && cfg.UsesXAIOAuth() {
			// The Grok CLI chat proxy silently removes hosted image_generation
			// tools. xAI exposes that tool only on the public Responses API.
			attemptBaseURL = xaiauth.APIBaseURL
		}

		reqCtx.activeReqID = s.activeRequests.BeginAttempt(reqCtx.activeReqID, activeRequestAttempt{
			StartTime:        time.Now(),
			Model:            reqCtx.originalModel,
			ClientIP:         reqCtx.clientIP,
			Streaming:        reqCtx.isStreaming,
			ChannelID:        cfg.ID,
			ChannelName:      cfg.Name,
			ClientProtocol:   string(clientProtocol),
			UpstreamProtocol: "",
			APIKey:           selectedKey,
			TokenID:          reqCtx.tokenID,
			BaseURL:          attemptBaseURL,
			CostMultiplier:   reqCtx.attemptCostMultiplier,
			ThinkingEffort:   reqCtx.thinkingEffort,
			Abort:            reqCtx.abortChannel,
		})

		shouldDeferChannelCooldown := urlIdx < len(sortedURLs)-1
		capabilityKey := protocolCapabilityKey{
			channelID: cfg.ID, baseURL: attemptBaseURL,
			clientProtocol: clientProtocol, requestFamily: requestFamily,
			upstreamModel: capabilityModel,
		}
		if urlEntry.idx < 0 || urlEntry.idx >= len(cfg.URLs) {
			return nil, nil, fmt.Errorf("invalid URL selector index %d for channel %d", urlEntry.idx, cfg.ID)
		}
		protocolCandidates, declared := protocolCandidatesForURLWithPreference(
			cfg.URLs[urlEntry.idx], transformMode, clientProtocol, requestFamily, localProtocolOrder,
			reqCtx.codexClient,
		)
		if _, bridge := s.imagesResponsesModel(cfg, reqCtx); bridge &&
			cfg.URLs[urlEntry.idx].SupportsProtocol(string(protocol.Codex)) {
			// Hosted image tools are a provider-specific Images -> Responses
			// bridge, not a general protocol conversion capability.
			protocolCandidates = []protocol.Protocol{protocol.Codex}
			declared = true
		}
		if _, direct := s.codexDirectImagesModel(cfg, reqCtx); direct &&
			cfg.URLs[urlEntry.idx].SupportsProtocol(string(protocol.Codex)) {
			protocolCandidates = []protocol.Protocol{protocol.Codex}
			declared = true
		}
		if cfg.IsSystemOne() {
			// 决策渠道按实际模型选择原生接口，不参与聊天协议探测。
			protocolCandidates = []protocol.Protocol{protocol.SystemOne}
			declared = true
		}
		learnCapability := transformMode == model.ProtocolTransformModeAuto && !declared
		if learnCapability {
			if cachedProtocol, known := s.protocolCapabilities.get(capabilityKey); known {
				if cachedProtocol == protocolUnsupported {
					protocolCandidates = nil
				} else {
					protocolCandidates = prioritizeProtocolCandidate(protocolCandidates, cachedProtocol)
				}
			}
		}
		if selectedAPIKey != nil && len(selectedAPIKey.DetectedModels) > 0 {
			eligible := protocolCandidates[:0]
			for _, upstreamProtocol := range protocolCandidates {
				if selectedAPIKey.AllowsUpstreamModel(s.resolveFinalUpstreamModel(cfg, reqCtx.attemptModel, string(upstreamProtocol))) {
					eligible = append(eligible, upstreamProtocol)
				}
			}
			if len(eligible) == 0 && len(protocolCandidates) > 0 {
				keyTargetSkipped = true
				s.activeRequests.Retry(reqCtx.activeReqID)
				continue
			}
			protocolCandidates = eligible
		}
		if len(protocolCandidates) == 0 {
			if urlLastFailure == nil {
				urlLastFailure = &proxyResult{
					status:                    http.StatusNotFound,
					body:                      []byte(`{"error":"upstream endpoint unsupported"}`),
					channelID:                 &cfg.ID,
					succeeded:                 false,
					nextAction:                cooldown.ActionRetryChannel,
					protocolCapabilityMissing: true,
					candidateSkipped:          true,
				}
			}
			if cfg.UsesAntigravityOAuth() {
				break
			}
			continue
		}

		var result *proxyResult
		var nextAction cooldown.Action
		stableEndpointUnsupported := true
		requestScopedMiss := false
		for protocolIdx, upstreamProtocol := range protocolCandidates {
			s.activeRequests.SetUpstreamProtocol(reqCtx.activeReqID, string(upstreamProtocol))
			var attemptErr error
			result, nextAction, attemptErr = s.forwardAttempt(
				ctx, cfg, keyIndex, selectedKey, reqCtx, upstreamProtocol, attemptBaseURL, w,
				shouldDeferChannelCooldown, urlPolicy.antigravityCapacityRetries)
			if attemptErr != nil {
				return nil, nil, attemptErr
			}
			if result != nil && (result.operatorAborted || result.localResponsesPrewarm) {
				return result, nil, nil
			}
			if cfg.AntigravityCredits || result == nil || !result.protocolCapabilityMissing {
				// 仅影响本次请求形态或 Key 的拒绝不能代表端点能力。
				if learnCapability && !requestScopedMiss {
					s.protocolCapabilities.set(capabilityKey, upstreamProtocol)
				}
				break
			}
			requestScopedMiss = requestScopedMiss || result.requestScopedProtocolMiss
			if !shouldCacheProtocolUnsupported(result.status) {
				stableEndpointUnsupported = false
			}
			if protocolIdx < len(protocolCandidates)-1 {
				s.activeRequests.Retry(reqCtx.activeReqID)
				continue
			}
			if (learnCapability || requestFamily == protocol.RequestFamilyAlphaSearch) &&
				stableEndpointUnsupported {
				s.protocolCapabilities.set(capabilityKey, protocolUnsupported)
			}
		}

		if result != nil {
			result.aicodeScopedUnauthorized = cfg.UsesAntigravityOAuth() && result.status == http.StatusUnauthorized && antigravityauth.IsAICodeURL(attemptBaseURL)
			if result.deferredLog != nil {
				deferredFallbackLog = result.deferredLog
				result.deferredLog = nil
			} else if result.proxyLogWritten {
				deferredFallbackLog = nil
			}
		}

		if result != nil && result.succeeded {
			// 成功：记录TTFB到URLSelector，供单URL和多URL统一展示实时统计。
			if requestFamily != protocol.RequestFamilyCountTokens {
				recordSuccessTTFBToSelector(selector, cfg.ID, urlEntry.url, result)
			}
			return result, nil, nil
		}

		if result != nil {
			urlLastFailure = result
		}
		if result != nil && result.status == http.StatusTooManyRequests && util.AnthropicFastModeCreditsRequired(result.body) {
			reqCtx.requireFastFallback = true
		}
		if nextAction == cooldown.ActionSkipChannel {
			return nil, urlLastFailure, nil
		}
		if cfg.AntigravityCredits {
			return nil, urlLastFailure, nil
		}
		if cfg.UsesAntigravityOAuth() && result != nil && result.status == http.StatusTooManyRequests {
			if parseAntigravityLimit(result.body).reason != "" {
				// Typed quota failures skip URL fallback, so persist any cooldown
				// deferred by the first URL before moving to another account.
				if result.deferredCooldown != nil {
					result.nextAction = s.applyCooldownDecision(ctx, cfg, *result.deferredCooldown)
					result.deferredCooldown = nil
				}
				return nil, result, nil
			}
		}
		if result != nil {
			decision := urlPolicy.decide(cfg, shouldDeferChannelCooldown, channelURLFailure{
				statusCode:          result.status,
				body:                result.body,
				network:             result.isNetworkError,
				antigravityCapacity: result.antigravityCapacity429,
			})
			if decision.retry {
				if waitErr := waitForChannelURLRetry(ctx, decision.delay); waitErr != nil {
					return buildCtxDoneResult(cfg, waitErr), nil, nil
				}
				result.deferredCooldown = nil
				s.activeRequests.Retry(reqCtx.activeReqID)
				continue
			}
			if decision.capacity {
				break
			}
		}
		if result != nil && result.protocolCapabilityMissing {
			// 能力协商不是 URL 健康故障，不进入通用 URL 冷却。
			if cfg.UsesAntigravityOAuth() {
				break
			}
			continue
		}
		if result != nil && result.websocketTargetCooling {
			if urlIdx < len(sortedURLs)-1 {
				s.activeRequests.Retry(reqCtx.activeReqID)
				continue
			}
			if cfg.RetryOtherKeysOnFailure {
				result.nextAction = cooldown.ActionRetryKey
				nextAction = cooldown.ActionRetryKey
			}
			break
		}

		// Key 冷却耗尽整个渠道时，也不能用已冷却的 Key 再换 URL。
		if nextAction == cooldown.ActionRetryKey || nextAction == cooldown.ActionSkipKey || (result != nil && result.keyCooldownPromoted) {
			break
		}
		// 模型级错误与 URL 无关，不要在同渠道继续浪费请求。
		if nextAction == cooldown.ActionRetryModel {
			// Antigravity 回退错误的冷却被推迟到 URL 重试结束；走到这里说明不再回退，必须落库。
			if result != nil && result.deferredCooldown != nil {
				nextAction = s.applyCooldownDecision(ctx, cfg, *result.deferredCooldown)
				result.nextAction = nextAction
				result.deferredCooldown = nil
			}
			break
		}
		// 客户端错误：直接返回
		if nextAction == cooldown.ActionReturnClient {
			return urlLastFailure, nil, nil
		}
		// 渠道级错误 (ActionRetryChannel) 或网络错误：
		// 在多URL场景下，默认先尝试下一个URL
		if urlsCount > 1 {
			// 408/5xx 先按模型冷却；若恰好耗尽所有模型，动作会升级为渠道级。
			// 无论是否升级，这种故障都与 URL 无关，不应改打同渠道的其他 URL。
			if isModelScopedHTTPFailure(result) {
				if result.deferredCooldown != nil {
					nextAction = s.applyCooldownDecision(ctx, cfg, *result.deferredCooldown)
					result.nextAction = nextAction
					result.deferredCooldown = nil
				}
				break
			}
			if cfg.UsesAntigravityOAuth() {
				if result != nil && result.deferredCooldown != nil {
					nextAction = s.applyCooldownDecision(ctx, cfg, *result.deferredCooldown)
					result.nextAction = nextAction
					result.deferredCooldown = nil
				}
				break
			}
			if selector != nil && requestFamily != protocol.RequestFamilyCountTokens {
				selector.CooldownURL(cfg.ID, urlEntry.url)
			}

			continue // 下一个URL
		}
		// 单URL：保持原有行为
		break
	}
	if urlLastFailure == nil && keyTargetSkipped {
		return nil, nil, fmt.Errorf("%w: channel %d model %q", ErrNoAPIKeyForModel, cfg.ID, reqCtx.attemptModel.logicalModel)
	}
	return nil, urlLastFailure, nil
}

func prioritizePinnedCodexWebsocketURL(
	urls []sortedURL,
	targetURL string,
	requestPath string,
	rawQuery string,
) []sortedURL {
	for index, entry := range urls {
		if buildUpstreamURL(entry.url, requestPath, rawQuery) != targetURL || index == 0 {
			continue
		}
		ordered := make([]sortedURL, 0, len(urls))
		ordered = append(ordered, entry)
		ordered = append(ordered, urls[:index]...)
		ordered = append(ordered, urls[index+1:]...)
		return ordered
	}
	return urls
}

/**
 * @brief 按渠道认证方式执行 Key、URL 尝试并统一取消与额度结果处理。
 * @param ctx 本次操作的取消与截止时间上下文。
 * @param cfg 本次操作使用的渠道配置及私有凭证快照。
 * @param reqCtx 已解析的下游请求及协议转换上下文。
 * @param w 下游响应写入器。
 * @param skippedKeys 本次请求在当前渠道已被明确拒绝的 Key，将补充本轮命中的 Key。
 * @return 返回代理结果及错误；全部候选耗尽返回 ErrAllKeysExhausted，操作员中断转换为专用结果。
 * @note 可能提交下游响应及更新渠道状态；凭证渠道进入对应 OAuth 公共流程。
 */
func (s *Server) tryChannelWithKeys(ctx context.Context, cfg *model.Config, reqCtx *proxyRequestContext, w http.ResponseWriter, skippedKeys map[int]bool) (result *proxyResult, err error) {
	defer func() { filterOAuthQuotaResult(cfg, result) }()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	reqCtx.abortChannel = cancel
	defer func() {
		// 兜底：中断也可能发生在 Key/URL 重试间隔、查库或选 Key 期间，而非 forwardAttempt 内。
		// 这些路径只看得到 context.Canceled，产出的结果需要在此改写成中断语义。
		if !errors.Is(context.Cause(ctx), errOperatorAbort) || (result != nil && (result.operatorAborted || result.succeeded)) {
			return
		}
		result = s.newOperatorAbortResult(cfg, reqCtx.attemptModelOrOriginal(), reqCtx.attemptSelectedKey, reqCtx)
		err = nil
	}()

	reqCtx.channelStartTime = time.Now()
	// 换渠道即清空上一渠道的尝试上下文，避免中断日志写入别的渠道的模型/Key。
	reqCtx.attemptActualModel = ""
	reqCtx.attemptSelectedKey = ""
	reqCtx.attemptModel = modelRoutingSelection{}
	reqCtx.attemptModelPrice = nil
	// 倍率默认取渠道级：OAuth 凭证 1:1，渠道级即权威；api_key 渠道稍后按选中 Key 覆盖。
	reqCtx.attemptCostMultiplier = cfg.CostMultiplier
	// 已结束的请求不查询冷却状态，也不推进轮转游标。
	if ctxErr := ctx.Err(); ctxErr != nil {
		return buildCtxDoneResult(cfg, ctxErr), nil
	}
	var apiKeys []*model.APIKey
	if !cfg.UsesOAuth() {
		apiKeys, err = s.getAPIKeys(ctx, cfg.ID)
		if err != nil {
			return nil, fmt.Errorf("failed to get API keys: %w", err)
		}
		if len(apiKeys) == 0 {
			return nil, fmt.Errorf("no API keys configured for channel %d", cfg.ID)
		}
	}
	// 仅本地排队的 Trial 复用原模型，唤醒不得推进模型组轮转。
	selectedModel, pinned := zaiStartPinnedModel(reqCtx, cfg.ID)
	var selectErr error
	if reqCtx.cursorToolRoute.channelID == cfg.ID {
		selectedModel = reqCtx.cursorToolRoute.model
	} else if !pinned {
		modelKeys := apiKeys
		if len(skippedKeys) > 0 {
			modelKeys = slices.DeleteFunc(slices.Clone(apiKeys), func(key *model.APIKey) bool {
				return skippedKeys[key.KeyIndex]
			})
		}
		selectedModel, selectErr = s.selectChannelModelRow(ctx, cfg, reqCtx.originalModel, string(reqCtx.clientProtocol), reqCtx.routingSession, modelKeys, "")
	}
	if selectErr != nil {
		return nil, selectErr
	}
	reqCtx.attemptModel = selectedModel
	reqCtx.attemptModelPrice = selectedModel.entry.Pricing.Clone()

	// Fail-fast：ctx 已结束（客户端断开/请求超时）时不要再做任何 I/O（查库、选Key、发请求）。
	if ctxErr := ctx.Err(); ctxErr != nil {
		return buildCtxDoneResult(cfg, ctxErr), nil
	}
	if cfg.UsesCodexOAuth() {
		return s.tryCodexOAuthChannel(ctx, cfg, reqCtx, w)
	}
	if cfg.UsesLoomySession() {
		return s.tryLoomyChannel(ctx, cfg, reqCtx, w)
	}
	if cfg.UsesAccioOAuth() {
		return s.tryAccioOAuthChannel(ctx, cfg, reqCtx, w)
	}
	if cfg.UsesQoderOAuth() {
		return s.tryQoderOAuthChannel(ctx, cfg, reqCtx, w)
	}
	if cfg.UsesCodeBuddyOAuth() {
		return s.tryCodeBuddyOAuthChannel(ctx, cfg, reqCtx, w)
	}
	if cfg.UsesAntigravityOAuth() {
		return s.tryAntigravityOAuthChannel(ctx, cfg, reqCtx, w)
	}
	if cfg.UsesXAIOAuth() {
		return s.tryXAIOAuthChannel(ctx, cfg, reqCtx, w)
	}
	if cfg.UsesAnthropicOAuth() {
		return s.tryAnthropicOAuthChannel(ctx, cfg, reqCtx, w)
	}
	if cfg.UsesZAIOAuth() {
		return s.tryZAIOAuthChannel(ctx, cfg, reqCtx, w)
	}
	if cfg.UsesCursorOAuth() {
		return s.tryCursorOAuthChannel(ctx, cfg, reqCtx, w)
	}
	if cfg.UsesVertexOAuth() {
		return s.tryVertexOAuthChannel(ctx, cfg, reqCtx, w)
	}

	channelModel := reqCtx.attemptModel.logicalModel
	apiKeys, modelScoped := s.filterAPIKeysForModelRow(cfg, apiKeys, selectedModel, string(reqCtx.clientProtocol))
	if len(apiKeys) == 0 {
		return nil, fmt.Errorf("%w: channel %d model %q", ErrNoAPIKeyForModel, cfg.ID, channelModel)
	}

	// 计算实际重试次数
	actualKeyCount := len(apiKeys)
	maxKeyRetries := s.channelKeyAttemptLimit(cfg, actualKeyCount)

	triedKeys := make(map[int]bool)
	if len(skippedKeys) > 0 {
		for _, key := range apiKeys {
			if skippedKeys[key.KeyIndex] {
				triedKeys[key.KeyIndex] = true
			}
		}
	}

	var lastFailure *proxyResult
	var skippedTargetErr error

	// 获取渠道URL列表（单URL时退化为单元素切片）
	urls := cfg.GetURLs()
	if len(urls) == 0 {
		return nil, fmt.Errorf("no valid URLs configured for channel %d", cfg.ID)
	}
	selector := s.urlSelector

	// Key重试循环
	for attemptedKeys := 0; attemptedKeys < maxKeyRetries && len(triedKeys) < actualKeyCount; {
		// 检查context是否已取消/超时
		if ctxErr := ctx.Err(); ctxErr != nil {
			return buildCtxDoneResult(cfg, ctxErr), nil
		}

		// 选择可用的API Key（直接传入apiKeys，避免重复查询）
		keyIndex, selectedKey, pinned := 0, "", false
		if !cfg.RetryOtherKeysOnFailure {
			keyIndex, selectedKey, pinned = selectPinnedCodexWebsocketKey(cfg, apiKeys, triedKeys, reqCtx.nativeCodexWS)
		}
		if !pinned && reqCtx.sessionAffinity.channelID == cfg.ID {
			keyIndex, selectedKey, pinned = selectSessionAffinityKey(apiKeys, triedKeys, reqCtx.sessionAffinity.keyIndex)
		}
		var selectErr error
		if !pinned {
			keyIndex, selectedKey, selectErr = s.selectKeyWithFallback(cfg, apiKeys, triedKeys)
		}
		if selectErr != nil {
			if lastFailure != nil && errors.Is(selectErr, ErrAllKeysUnavailable) {
				return lastFailure, nil
			}
			if skippedTargetErr != nil && errors.Is(selectErr, ErrAllKeysUnavailable) {
				return nil, skippedTargetErr
			}
			if modelScoped && errors.Is(selectErr, ErrAllKeysUnavailable) {
				return nil, fmt.Errorf("%w: channel %d model %q", ErrNoAPIKeyForModel, cfg.ID, channelModel)
			}
			return nil, selectErr
		}

		// 标记Key为已尝试
		triedKeys[keyIndex] = true
		// 倍率取选中 Key 的权威值，日志快照与 Token 计费随本次 attempt 走。
		// keyIndex 是 Key 的语义索引（APIKey.KeyIndex），apiKeys 可能已被模型白名单过滤，需按索引定位。
		if attemptKey := keyByIndex(apiKeys, keyIndex); attemptKey != nil {
			reqCtx.attemptCostMultiplier = attemptKey.CostMultiplier
		}

		// URL循环（单URL时退化为单次迭代）
		immediate, urlLastFailure, attemptErr := s.attemptKeyAcrossURLs(
			ctx, cfg, urls, selector,
			keyIndex, selectedKey, keyByIndex(apiKeys, keyIndex), reqCtx, w)
		if attemptErr != nil {
			if errors.Is(attemptErr, ErrNoAPIKeyForModel) {
				skippedTargetErr = attemptErr
				continue
			}
			if lastFailure != nil && (errors.Is(attemptErr, ErrChannelRPMExceeded) || errors.Is(attemptErr, ErrChannelConcurrencyExceeded)) {
				return lastFailure, nil
			}
			return nil, attemptErr
		}
		attemptedKeys++
		if immediate != nil {
			return immediate, nil
		}

		// URL循环结束后的Key级决策
		if urlLastFailure != nil {
			lastFailure = selectProxyFailure(lastFailure, urlLastFailure)
			if urlLastFailure.nextAction == cooldown.ActionSkipKey {
				skippedKeys[keyIndex] = true
			}
			if urlLastFailure.nextAction == cooldown.ActionRetryKey || urlLastFailure.nextAction == cooldown.ActionSkipKey {
				continue // 下一个Key
			}
			break // ActionRetryChannel 或 ActionReturnClient
		}
		break
	}

	// Key重试循环结束：返回最后一次失败结果
	if lastFailure != nil {
		return lastFailure, nil
	}
	if skippedTargetErr != nil {
		return nil, skippedTargetErr
	}

	// 所有Key都尝试过但都失败（无 lastFailure 说明循环未执行或逻辑异常）
	return nil, ErrAllKeysExhausted
}

const rejectedOAuthCredentialCooldown = 24 * time.Hour

/**
 * @brief 使用 OAuth 凭证转发请求，认证拒绝后刷新一次并按失败性质冷却或禁用渠道
 * @param ctx 请求上下文；取消后停止转发且不施加凭证冷却
 * @param cfg 当前渠道配置
 * @param reqCtx 当前代理请求状态
 * @param w 客户端响应写入器
 * @param provider 用于诊断的提供商名称
 * @param disableRejectedCredential 是否允许禁用被永久拒绝的凭证快照
 * @param loadCredential 加载或刷新凭证；失败时可同时返回仍有效的旧令牌
 * @param credentialRejected 判断转发结果是否表示访问令牌被拒绝
 * @return 转发结果；没有可用凭证时返回可切换渠道的失败结果
 * @return 渠道没有有效 URL 或尝试转发失败时返回错误
 * @note 可刷新凭证、写入冷却或禁用渠道，并向客户端写响应。
 */
func (s *Server) tryOAuthChannel(
	ctx context.Context,
	cfg *model.Config,
	reqCtx *proxyRequestContext,
	w http.ResponseWriter,
	provider string,
	disableRejectedCredential bool,
	loadCredential func(forceRefresh bool, rejectedAccessToken string) (*model.Config, string, error),
	credentialRejected func(*proxyResult) bool,
) (*proxyResult, error) {
	urls := cfg.GetURLs()
	if len(urls) == 0 {
		return nil, fmt.Errorf("no valid URLs configured for channel %d", cfg.ID)
	}
	selector := s.urlSelector

	var rejectedAccessToken string
	var rejectedResult *proxyResult
	for attempt := range 2 {
		runtimeCfg, accessToken, credentialErr := loadCredential(attempt == 1, rejectedAccessToken)
		if ctxErr := ctx.Err(); ctxErr != nil {
			// 中断优先于取消：ctx.Err() 只给 context.Canceled，管理员信号只在 cause 里。
			if errors.Is(context.Cause(ctx), errOperatorAbort) {
				// 刷新成功时用新 token，失败时退回上次尝试选中的 token。
				abortKey := strings.TrimSpace(accessToken)
				if abortKey == "" {
					abortKey = reqCtx.attemptSelectedKey
				}
				return s.newOperatorAbortResult(cfg, reqCtx.attemptModelOrOriginal(), abortKey, reqCtx), nil
			}
			return buildCtxDoneResult(cfg, ctxErr), nil
		}
		accessToken = strings.TrimSpace(accessToken)
		if runtimeCfg == nil {
			runtimeCfg = cfg
		}
		if credentialErr != nil {
			if errors.Is(credentialErr, model.ErrChannelNotFound) {
				if rejectedResult != nil {
					rejectedResult.nextAction = cooldown.ActionRetryChannel
				}
				return rejectedResult, nil
			}
			if errors.Is(credentialErr, errZAICredentialSiteChanged) {
				rejectedResult.nextAction = cooldown.ActionRetryChannel
				return rejectedResult, nil
			}
			if errors.Is(credentialErr, errAntigravityCreditsUnavailable) {
				return nil, nil
			}
			log.Printf("[WARN] %s OAuth credential refresh failed: channel_id=%d err=%v", provider, cfg.ID, credentialErr)
			if errors.Is(credentialErr, antigravityauth.ErrProjectUnavailable) {
				s.cooldownOAuthCredentialFailure(ctx, runtimeCfg, provider, credentialErr)
				return oauthCredentialUnavailableResult(cfg, provider), nil
			}
			if accessToken == "" || (rejectedResult != nil && accessToken == rejectedAccessToken) {
				if disableRejectedCredential && s.disableTerminalOAuthCredential(ctx, cfg, provider, credentialErr) {
					if rejectedResult != nil {
						rejectedResult.nextAction = cooldown.ActionRetryChannel
						return rejectedResult, nil
					}
					return oauthCredentialUnavailableResult(cfg, provider), nil
				}
				s.cooldownOAuthCredentialFailure(ctx, runtimeCfg, provider, credentialErr)
				if rejectedResult != nil {
					rejectedResult.nextAction = cooldown.ActionRetryChannel
					return rejectedResult, nil
				}
				return oauthCredentialUnavailableResult(cfg, provider), nil
			}
			log.Printf("[WARN] %s OAuth refresh failed; checking existing access token: channel_id=%d", provider, cfg.ID)
		}

		immediate, lastFailure, err := s.attemptKeyAcrossURLs(
			ctx, runtimeCfg, urls, selector, cooldown.NoKeyIndex, accessToken, nil, reqCtx, w,
		)
		if err != nil {
			return nil, err
		}
		result := immediate
		if result == nil {
			result = lastFailure
		}
		if result != nil && credentialRejected(result) {
			// Loomy has no refresh grant: disable only the rejected snapshot.
			if cfg.UsesLoomySession() {
				s.handleLoomyRejection(ctx, runtimeCfg, loomyauth.ErrSessionExpired)
				result.nextAction = cooldown.ActionRetryChannel
				return result, nil
			}
			if credentialErr != nil || attempt == 1 {
				if disableRejectedCredential && credentialErr != nil &&
					s.disableTerminalOAuthCredential(ctx, cfg, provider, credentialErr) {
					result.nextAction = cooldown.ActionRetryChannel
					return result, nil
				}
				s.cooldownOAuthCredentialFailure(ctx, runtimeCfg, provider, credentialErr)
				result.nextAction = cooldown.ActionRetryChannel
				return result, nil
			}
			rejectedAccessToken = accessToken
			rejectedResult = result
			s.activeRequests.Retry(reqCtx.activeReqID)
			continue
		}
		if result != nil && result.nextAction == cooldown.ActionRetryKey {
			result.nextAction = cooldown.ActionRetryChannel
		}
		if immediate != nil {
			return immediate, nil
		}
		if lastFailure != nil {
			return lastFailure, nil
		}
		break
	}
	return nil, ErrAllKeysExhausted
}

/**
 * @brief 仅对已确认终态失效且认证材料仍匹配的快照尝试禁用。
 * @param ctx 本次操作的取消与截止时间上下文。
 * @param cfg 本次操作使用的渠道配置及私有凭证快照。
 * @param provider 用于错误摘要和日志的提供商名称。
 * @param refreshErr 携带失败凭证快照的终态认证错误。
 * @return 终态拒绝处理完成返回 true，包括凭证已更新而跳过禁用；非终态、缺失失败快照或写库失败返回 false。
 * @note 纯额度或签到元数据变化允许重试条件更新；认证材料更新后绝不禁用新登录。
 */
func (s *Server) disableTerminalOAuthCredential(
	ctx context.Context,
	cfg *model.Config,
	provider string,
	refreshErr error,
) bool {
	handled, _ := s.applyTerminalOAuthRejection(ctx, cfg, provider, refreshErr)
	return handled
}

/**
 * @brief 处理终态凭证拒绝，并分别报告已处理与本次实际禁用。
 * @param ctx 持久化上下文，取消后使用有限时长的冷却写入上下文。
 * @param cfg 失败请求对应的渠道快照。
 * @param provider 日志中的提供商名称。
 * @param refreshErr 携带认证类型及失败凭证的终态错误。
 * @return 已处理终态拒绝时为 true；非终态、缺失凭证或写库失败时为 false。
 * @return 仅本次 CAS 将渠道从启用改为禁用时为 true，跳过或失败时为 false。
 * @note 重试仅合并元数据差异；不禁用已换认证材料的渠道，并失效相关缓存。
 */
func (s *Server) applyTerminalOAuthRejection(ctx context.Context, cfg *model.Config, provider string, refreshErr error) (bool, bool) {
	if !oauthRefreshTokenRejected(refreshErr) {
		return false, false
	}
	var failedRefresh *codexCredentialRefreshError
	if !errors.As(refreshErr, &failedRefresh) || strings.TrimSpace(failedRefresh.credential) == "" {
		return false, false
	}

	disableCtx, cancel := cooldownWriteContext(ctx)
	defer cancel()
	expected := failedRefresh.credential
	var disabled bool
	for attempt := 0; ; attempt++ {
		var err error
		disabled, err = s.store.DisableOAuthChannelIfCredentialMatches(
			disableCtx, cfg.ID, failedRefresh.authType, expected,
		)
		if err != nil {
			log.Printf("[ERROR] 禁用 OAuth 凭证失效渠道失败: provider=%s channel_id=%d err=%v", provider, cfg.ID, err)
			return false, false
		}
		if disabled || attempt == 2 {
			break
		}
		// 指纹、被动额度等元数据写入也会改变凭证 blob；只有 token 变了才代表别人已刷新。
		current, getErr := s.store.GetConfig(disableCtx, cfg.ID)
		if getErr != nil || current == nil || !current.Enabled || current.OAuthCredential == expected ||
			current.GetAuthType() != failedRefresh.authType ||
			!sameOAuthCredentialMaterial(failedRefresh.authType, current.OAuthCredential, expected) {
			break
		}
		expected = current.OAuthCredential
	}
	if disabled {
		log.Printf("[DISABLED] OAuth 凭证已被上游永久拒绝: provider=%s channel_id=%d", provider, cfg.ID)
	} else {
		log.Printf("[INFO] OAuth 凭证快照已变化，跳过禁用: provider=%s channel_id=%d", provider, cfg.ID)
	}
	s.invalidateChannelRelatedCache(cfg.ID)
	s.InvalidateChannelListCache()
	return true, disabled
}

/**
 * @brief 将已加载的 OAuth token 绑定到请求私有的配置，必要时保存实际凭证快照。
 * @param cfg 路由选中的配置快照。
 * @param credential 经过校验的实际凭证，用于编码快照且不做原地归一。
 * @param accessToken 访问令牌。
 * @param refreshToken 刷新令牌。
 * @return 保留当前路由的独立配置，凭证与本次发送的令牌对应。
 */
func oauthConfigWithTokenSnapshot(cfg *model.Config, credential any, accessToken, refreshToken string) *model.Config {
	runtimeCfg := cfg.Clone()
	if gjson.Get(cfg.OAuthCredential, "access_token").String() != accessToken ||
		gjson.Get(cfg.OAuthCredential, "refresh_token").String() != refreshToken {
		payload, _ := json.Marshal(credential)
		runtimeCfg.OAuthCredential = string(payload)
	}
	return runtimeCfg
}

/**
 * @brief 按凭证实测的恢复时间、指数退避或终态失败规则冷却渠道。
 * @param ctx 已检查取消状态的请求上下文；写库使用独立的有界上下文
 * @param cfg 当前尝试使用的渠道及凭证快照
 * @param provider 用于诊断的提供商名称
 * @param credentialErr 凭证加载错误；nil 表示刷新后的访问令牌仍被上游拒绝
 * @note 写入渠道冷却并失效缓存；Codex 不确定结果只允许随后恢复回执，不允许重放 grant。
 */
func (s *Server) cooldownOAuthCredentialFailure(ctx context.Context, cfg *model.Config, provider string, credentialErr error) {
	statusCode, _, _ := util.ClassifyError(credentialErr)
	_, isTransportFailure := errors.AsType[net.Error](credentialErr)
	retryable := isTransportFailure ||
		errors.Is(credentialErr, io.EOF) || errors.Is(credentialErr, io.ErrUnexpectedEOF)
	if endpointFailure, ok := errors.AsType[oauthTokenEndpointFailure](credentialErr); ok {
		statusCode = endpointFailure.StatusCode()
		retryable = statusCode == http.StatusTooManyRequests || statusCode >= http.StatusInternalServerError
	}
	projectDiscoveryFailed := errors.Is(credentialErr, antigravityauth.ErrProjectUnavailable)
	if projectDiscoveryFailed {
		if metadataFailure, ok := errors.AsType[*antigravityauth.MetadataError](credentialErr); ok {
			statusCode = metadataFailure.HTTPStatus
			retryable = statusCode == http.StatusTooManyRequests || statusCode >= http.StatusInternalServerError
		}
		if !retryable {
			return
		}
	}
	if cfg.UsesCodexOAuth() && codexauth.IsRefreshOutcomeUnknown(credentialErr) {
		retryable = true
		if statusCode != http.StatusTooManyRequests && statusCode < http.StatusInternalServerError {
			statusCode = http.StatusServiceUnavailable
		}
	}
	duration := rejectedOAuthCredentialCooldown
	if retryable || cfg.UsesAccioOAuth() || cfg.UsesQoderOAuth() {
		if suggested := oauthCredentialRetryAfterDuration(credentialErr, time.Now()); suggested > 0 || retryable {
			duration = suggested
		}
	}
	authType, expected := cfg.GetAuthType(), cfg.OAuthCredential
	if failedRefresh, ok := errors.AsType[*codexCredentialRefreshError](credentialErr); ok {
		authType, expected = failedRefresh.authType, failedRefresh.credential
	}
	scope := oauthCooldownCredential
	if projectDiscoveryFailed {
		scope = oauthCooldownAntigravityProjectDiscovery
	}
	s.applyOAuthCredentialCooldown(ctx, cfg.ID, provider, authType, expected, statusCode, duration, scope)
}

/**
 * @brief 将令牌接口提供的未来恢复时间转换为存储冷却时长。
 * @param err 凭证错误链，其中可能保留上游 Retry-After。
 * @param now 计算冷却时长的起始时间。
 * @return 保证不会提前解除的冷却时长；缺失或已过期返回零。
 */
func oauthCredentialRetryAfterDuration(err error, now time.Time) time.Duration {
	var recovery interface{ RetryAfter() time.Time }
	if errors.As(err, &recovery) {
		if until := recovery.RetryAfter(); until.After(now) {
			// Cooldown timestamps are stored in whole seconds. Round up so
			// a subsecond fraction cannot release the credential early.
			return until.Add(time.Second - time.Nanosecond).Truncate(time.Second).Sub(now)
		}
	}
	return 0
}

/**
 * @brief 限定 OAuth 冷却写入所依赖的凭证状态。
 */
type oauthCredentialCooldownScope uint8

/**
 * @brief 区分令牌、项目缺失和账号验证三种失败作用域。
 */
const (
	oauthCooldownCredential                  oauthCredentialCooldownScope = iota ///< 认证材料不变时冷却。
	oauthCooldownAntigravityProjectDiscovery                                     ///< 认证材料不变且仍缺少项目时冷却。
	oauthCooldownAntigravityValidation                                           ///< 仍是同一 refresh token 的账号时冷却。
)

/**
 * @brief 仅在失败认证材料仍有效于该渠道时写入冷却。
 * @param ctx 当前请求上下文，存储写入使用独立的限时上下文。
 * @param channelID 目标渠道。
 * @param provider 用于日志的提供商名称。
 * @param authType 失败凭证的认证类型。
 * @param expected 失败尝试中的凭证快照。
 * @param statusCode 指数退避使用的状态码。
 * @param duration 固定冷却时长，零值使用指数退避。
 * @param scope 决定哪些凭证变化使失败失效。
 * @return 本次成功写入渠道冷却时为 true。
 * @note 原子核对凭证原文；纯用量等元数据更新只需重取原文。
 */
func (s *Server) applyOAuthCredentialCooldown(ctx context.Context, channelID int64, provider, authType, expected string, statusCode int, duration time.Duration, scope oauthCredentialCooldownScope) bool {
	cooldownCtx, cancel := cooldownWriteContext(ctx)
	defer cancel()

	now := time.Now()
	for attempt := range 3 {
		if scope == oauthCooldownAntigravityProjectDiscovery && strings.TrimSpace(gjson.Get(expected, "project_id").String()) != "" {
			return false
		}
		applied, err := s.store.CooldownChannelIfOAuthCredential(cooldownCtx, channelID, authType, expected, now, statusCode, duration)
		if err != nil {
			log.Printf("[WARN] 设置 OAuth 凭证不可用渠道冷却失败: provider=%s channel_id=%d err=%v", provider, channelID, err)
			return false
		}
		if applied > 0 {
			s.invalidateChannelRelatedCache(channelID)
			log.Printf("[COOLDOWN] OAuth 凭证不可用渠道冷却: provider=%s channel_id=%d 冷却至 %s (%s)",
				provider, channelID, now.Add(applied).Format("2006-01-02 15:04:05"), applied)
			return true
		}
		if attempt == 2 {
			break
		}
		current, getErr := s.store.GetConfig(cooldownCtx, channelID)
		if getErr != nil || !current.Enabled || current.GetAuthType() != authType || current.OAuthCredential == expected {
			return false
		}
		if scope == oauthCooldownAntigravityValidation {
			if !sameAntigravityRefreshToken(current.OAuthCredential, expected) {
				return false
			}
		} else if !sameOAuthCredentialMaterial(authType, current.OAuthCredential, expected) {
			return false
		}
		expected = current.OAuthCredential
	}
	return false
}

/**
 * @brief 判断两份不相同的凭证原文是否仅有非认证字段不同。
 * @param authType 已知的 OAuth 认证类型。
 * @param a 当前持久化凭证。
 * @param b 失败尝试使用的凭证。
 * @return 认证材料相同才允许用新原文重试条件写入。
 */
func sameOAuthCredentialMaterial(authType, a, b string) bool {
	switch authType {
	case model.AuthTypeVertexOAuth:
		return false // Vertex 的短期 token 不持久化，凭证原文标识签发来源。
	case model.AuthTypeZAIOAuth:
		left, err := zaiauth.ParseCredential([]byte(a))
		if err != nil {
			return false
		}
		right, err := zaiauth.ParseCredential([]byte(b))
		return err == nil && left.Site == right.Site && left.APIKey == right.APIKey &&
			left.AccessToken == right.AccessToken && left.JWTToken == right.JWTToken
	case model.AuthTypeAccioOAuth:
		return accioauth.SameCredentialAuthentication(a, b)
	case model.AuthTypeQoderOAuth:
		left, err := qoderauth.ParseCredential([]byte(a))
		if err != nil {
			return false
		}
		right, err := qoderauth.ParseCredential([]byte(b))
		return err == nil && sameQoderAuthentication(left, right)
	case model.AuthTypeLoomySession:
		left, err := loomyauth.ParseCredential([]byte(a))
		if err != nil {
			return false
		}
		right, err := loomyauth.ParseCredential([]byte(b))
		return err == nil && left.UserID == right.UserID && left.Session == right.Session
	}
	left := gjson.GetMany(a, "access_token", "refresh_token", "api_key")
	right := gjson.GetMany(b, "access_token", "refresh_token", "api_key")
	return (left[0].String() != "" || left[1].String() != "") &&
		left[0].String() == right[0].String() && left[1].String() == right[1].String() && left[2].String() == right[2].String()
}

func oauthCredentialUnavailableResult(cfg *model.Config, provider string) *proxyResult {
	channelID := cfg.ID
	return &proxyResult{
		status:           http.StatusServiceUnavailable,
		body:             fmt.Appendf(nil, `{"error":{"message":"%s channel credential is unavailable","type":"upstream_auth_error"}}`, provider),
		channelID:        &channelID,
		candidateSkipped: true,
		succeeded:        false,
		nextAction:       cooldown.ActionRetryChannel,
	}
}

func (s *Server) tryCodexOAuthChannel(
	ctx context.Context,
	cfg *model.Config,
	reqCtx *proxyRequestContext,
	w http.ResponseWriter,
) (*proxyResult, error) {
	cfg = s.withOAuthBaseURLOverride(cfg)
	return s.tryOAuthChannel(ctx, cfg, reqCtx, w, "Codex", true, func(forceRefresh bool, rejectedAccessToken string) (*model.Config, string, error) {
		var credential *codexauth.Credential
		var err error
		if forceRefresh {
			credential, err = s.codexCredentials.credentialAfterUnauthorized(ctx, cfg, rejectedAccessToken)
		} else {
			credential, err = s.codexCredentials.credential(ctx, cfg, false)
		}
		if credential == nil {
			return cfg, "", err
		}
		runtimeCfg := oauthConfigWithTokenSnapshot(cfg, credential, credential.AccessToken, credential.RefreshToken)
		runtimeCfg.CodexAccessToken = credential.AccessToken
		runtimeCfg.CodexAccountID = credential.AccountID
		runtimeCfg.CodexUserID = credential.ChatGPTUserID
		runtimeCfg.CodexQuotaEpochAt = credential.QuotaCostUsage.EpochTime()
		runtimeCfg.CodexAccountFedRAMP = credential.AccountFedRAMP
		return runtimeCfg, credential.AccessToken, err
	}, func(result *proxyResult) bool {
		return result != nil && !result.succeeded && result.status == http.StatusUnauthorized
	})
}

func (s *Server) tryXAIOAuthChannel(
	ctx context.Context,
	cfg *model.Config,
	reqCtx *proxyRequestContext,
	w http.ResponseWriter,
) (*proxyResult, error) {
	cfg = s.withOAuthBaseURLOverride(cfg)
	return s.tryOAuthChannel(ctx, cfg, reqCtx, w, "xAI", false, func(forceRefresh bool, rejectedAccessToken string) (*model.Config, string, error) {
		var credential *xaiauth.Credential
		var err error
		if forceRefresh {
			credential, err = s.xaiCredentials.credentialAfterUnauthorized(ctx, cfg, rejectedAccessToken)
		} else {
			credential, err = s.xaiCredentials.credential(ctx, cfg, false)
		}
		if credential == nil {
			return cfg, "", err
		}
		return oauthConfigWithTokenSnapshot(cfg, credential, credential.AccessToken, credential.RefreshToken), credential.AccessToken, err
	}, func(result *proxyResult) bool {
		return result != nil && !result.succeeded && xaiCredentialRejected(result.status, result.header, result.body)
	})
}

func (s *Server) tryAnthropicOAuthChannel(
	ctx context.Context,
	cfg *model.Config,
	reqCtx *proxyRequestContext,
	w http.ResponseWriter,
) (*proxyResult, error) {
	cfg = s.withOAuthBaseURLOverride(cfg)
	return s.tryOAuthChannel(ctx, cfg, reqCtx, w, "Anthropic", true, func(forceRefresh bool, rejectedAccessToken string) (*model.Config, string, error) {
		var credential *anthropicauth.Credential
		var err error
		if forceRefresh {
			credential, err = s.anthropicCredentials.credentialAfterUnauthorized(ctx, cfg, rejectedAccessToken)
		} else {
			credential, err = s.anthropicCredentials.credential(ctx, cfg, false)
		}
		if credential == nil {
			return cfg, "", err
		}
		runtimeCfg := cfg.Clone()
		payload, _ := json.Marshal(credential)
		runtimeCfg.OAuthCredential = string(payload)
		return runtimeCfg, credential.AccessToken, err
	}, func(result *proxyResult) bool {
		return result != nil && !result.succeeded && result.status == http.StatusUnauthorized
	})
}

// tryZAIOAuthChannel forwards through a Z.ai Coding Plan credential. The
// Coding Plan key is static, so a rejection re-derives it from the stored
// account authorization instead of refreshing a token.
func (s *Server) tryZAIOAuthChannel(
	ctx context.Context,
	cfg *model.Config,
	reqCtx *proxyRequestContext,
	w http.ResponseWriter,
) (*proxyResult, error) {
	if reqCtx.zaiStart == nil {
		reqCtx.zaiStart = &zaiStartRequest{}
	}
	// 只给 ZAI 尝试附加身份，防止跨渠道重试重复计入全局忙拒绝窗口。
	ctx = context.WithValue(ctx, zaiStartRequestKey{}, reqCtx.zaiStart)
	return s.tryOAuthChannel(ctx, cfg, reqCtx, w, "Z.ai", false, func(forceRefresh bool, _ string) (*model.Config, string, error) {
		credential, err := s.zaiCredentials.credential(ctx, cfg, forceRefresh)
		if credential == nil {
			return cfg, "", err
		}
		runtimeCfg, key, encodeErr := zaiRuntimeConfig(cfg, credential)
		if encodeErr != nil {
			return cfg, "", encodeErr
		}
		return runtimeCfg, key, err
	}, func(result *proxyResult) bool {
		return result != nil && !result.succeeded && !result.zaiTrial && !isZAITrialModel(reqCtx.attemptModelOrOriginal()) && zaiCredentialRejected(result.status)
	})
}

// tryVertexOAuthChannel retries once with a freshly minted token after a 401.
// A mint failure cools the channel instead of disabling it; re-importing the
// key clears the cooldown.
func (s *Server) tryVertexOAuthChannel(
	ctx context.Context,
	cfg *model.Config,
	reqCtx *proxyRequestContext,
	w http.ResponseWriter,
) (*proxyResult, error) {
	return s.tryOAuthChannel(ctx, cfg, reqCtx, w, "Vertex", false, func(_ bool, rejectedAccessToken string) (*model.Config, string, error) {
		accessToken, err := s.vertexCredentials.accessToken(ctx, cfg, rejectedAccessToken)
		return cfg, accessToken, err
	}, func(result *proxyResult) bool {
		return result != nil && !result.succeeded && result.status == http.StatusUnauthorized
	})
}

/**
 * @brief Routes Antigravity through its broad Cloud Code grant or an independently downscoped AICode grant.
 * @param ctx Request context.
 * @param cfg Candidate channel, with paid attempts marked separately.
 * @param reqCtx Proxy request and account-attempt state.
 * @param w Client response writer.
 * @return Attempt result; nil when spent credits are unavailable.
 * @return Forwarding or channel configuration failure.
 * @note Paid attempts always validate persisted quota and current account balance, even for AICode-only channels.
 */
func (s *Server) tryAntigravityOAuthChannel(
	ctx context.Context,
	cfg *model.Config,
	reqCtx *proxyRequestContext,
	w http.ResponseWriter,
) (*proxyResult, error) {
	if isAntigravityCountTokensPath(reqCtx.requestPath) {
		body := []byte(`{"totalTokens":0}`)
		headers := make(http.Header, 1)
		headers.Set("Content-Type", "application/json; charset=utf-8")
		writeResponseWithHeaders(w, http.StatusOK, headers, body)
		return &proxyResult{
			status: http.StatusOK, body: body, channelID: &cfg.ID,
			succeeded: true, nextAction: cooldown.ActionReturnClient,
		}, nil
	}
	cfg = s.withOAuthBaseURLOverride(cfg)
	scopedOnly := usesOnlyAICodeURLs(cfg.URLs)
	return s.tryOAuthChannel(ctx, cfg, reqCtx, w, "Antigravity", true, func(forceRefresh bool, rejectedAccessToken string) (*model.Config, string, error) {
		if scopedOnly && !cfg.AntigravityCredits {
			return cfg, "", nil
		}
		var credential *antigravityauth.Credential
		var err error
		if forceRefresh {
			credential, err = s.antigravityCredentials.credentialAfterUnauthorized(ctx, cfg, rejectedAccessToken)
		} else {
			credential, err = s.antigravityCredentials.credential(ctx, cfg, false)
		}
		if credential == nil {
			return cfg, "", err
		}
		if cfg.AntigravityCredits && credential.ProjectID != "" {
			if err != nil {
				if oauthRefreshTokenRejected(err) {
					return cfg, "", err
				}
				return cfg, "", errAntigravityCreditsUnavailable
			}
			credential, err = s.prepareAntigravityCredits(ctx, cfg, reqCtx, credential)
			if err != nil {
				return cfg, "", err
			}
			if !forceRefresh {
				if antigravityCredentialAttempted(&reqCtx.antigravityCreditsTried, cfg, credential) {
					return cfg, "", errAntigravityCreditsUnavailable
				}
			}
		}
		runtimeCfg := cfg.Clone()
		runtimeCfg.AntigravityAccessToken = credential.AccessToken
		runtimeCfg.AntigravityProjectID = credential.ProjectID
		payload, _ := json.Marshal(credential)
		runtimeCfg.OAuthCredential = string(payload)
		if credential.ProjectID == "" {
			// A token without its project cannot be used as a fallback.
			return runtimeCfg, "", err
		}
		return runtimeCfg, credential.AccessToken, err
	}, func(result *proxyResult) bool {
		return result != nil && !result.succeeded && result.status == http.StatusUnauthorized && !result.aicodeScopedUnauthorized
	})
}

func isModelScopedHTTPFailure(result *proxyResult) bool {
	if result == nil || result.header == nil {
		return false
	}
	return util.IsModelScopedHTTPStatus(result.status)
}

func shouldCheckSoftErrorForUpstreamProtocol(upstreamProtocol string) bool {
	switch util.NormalizeProtocol(upstreamProtocol) {
	case util.ProtocolAnthropic, util.ProtocolCodex:
		return true
	default:
		return false
	}
}

// checkSoftError 检测“200 OK 但实际是错误”的软错误响应
// 原则：宁可漏判也不要误判（避免把正常响应当错误导致重试/冷却）
//
// 规则：
// - JSON：先用 bytes.Contains 短路，仅含可能错误标记时才完整 Unmarshal；只看顶层结构
// - text/plain：只接受“前缀匹配 + 短消息”，禁止 Contains 误判用户内容
// - SSE：若看起来像 SSE（data:/event:），直接跳过
func checkSoftError(data []byte, contentType string) bool {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return false
	}

	// 非 JSON 形态下，先排除 SSE（上游可能用 text/plain 返回 SSE）
	if trimmed[0] != '{' {
		if bytes.HasPrefix(trimmed, []byte("data:")) || bytes.HasPrefix(trimmed, []byte("event:")) ||
			bytes.Contains(data, []byte("\ndata:")) || bytes.Contains(data, []byte("\nevent:")) {
			return false
		}
	}

	ctLower := strings.ToLower(contentType)
	isJSONCT := strings.Contains(ctLower, "application/json")

	// JSON：仅看顶层结构。软错误检测故意宽松——重复 key 按 gjson 所见字段判定，
	// 解析失败不猜，避免把正常响应当错误。
	if isJSONCT || trimmed[0] == '{' {
		// 快速短路：99% 成功响应顶层不含错误标记。
		// 同时覆盖紧凑/带空格两种格式；"error" 带引号避免误匹配 "api_error" 等子串
		if !maybeContainsTopLevelError(trimmed) {
			if trimmed[0] == '{' {
				return false // 形态确实是 JSON 对象 → 已确认无错误
			}
			// CT=JSON 但内容不像 JSON 对象（如纯文本错误消息）→ 走兜底
		} else if json.Valid(trimmed) {
			payload := gjson.ParseBytes(trimmed)
			if payload.IsObject() {
				errorField := payload.Get("error")
				if errorField.Exists() && errorField.Type != gjson.Null {
					return true
				}
				if t := payload.Get("type"); t.Type == gjson.String && strings.EqualFold(t.String(), "error") {
					return true
				}
				return false
			}
			if trimmed[0] == '{' {
				return false
			}
		} else if trimmed[0] == '{' {
			return false
		}
	}

	// text/plain：仅前缀 + 短消息
	const maxPlainLen = 256
	if len(trimmed) > maxPlainLen {
		return false
	}
	if bytes.HasPrefix(trimmed, []byte("当前模型负载过高")) {
		return true
	}
	if bytes.HasPrefix(trimmed, []byte("Current model load too high")) {
		return true
	}

	return false
}

// maybeContainsTopLevelError 字节级扫描快速判断响应体是否可能含顶层 error 标记。
// 假阳性（如 {"errors":[...]} 含 "error" 子串）会进入慢路径精确判定，结果仍正确。
func maybeContainsTopLevelError(data []byte) bool {
	return bytes.Contains(data, []byte(`"error"`)) ||
		bytes.Contains(data, []byte(`"type":"error"`)) ||
		bytes.Contains(data, []byte(`"type": "error"`))
}
