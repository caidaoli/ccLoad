package app

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"maps"
	"mime"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"ccLoad/internal/accioauth"
	"ccLoad/internal/anthropicauth"
	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/codebuddyauth"
	"ccLoad/internal/codexauth"
	"ccLoad/internal/cooldown"
	"ccLoad/internal/cursorauth"
	"ccLoad/internal/loomyauth"
	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	cliproxysignature "ccLoad/internal/protocol/cliproxy/signature"
	"ccLoad/internal/protocol/cliproxy/thinking"
	"ccLoad/internal/qoderauth"
	"ccLoad/internal/testutil"
	"ccLoad/internal/util"
	"ccLoad/internal/xaiauth"
	"ccLoad/internal/zaiauth"

	"github.com/bytedance/sonic"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ==================== 渠道测试功能 ====================
// 从admin.go拆分渠道测试,遵循SRP原则

// HandleChannelTest 测试指定渠道的连通性
func (s *Server) HandleChannelTest(c *gin.Context) {
	s.handleChannelTestRequest(c, false)
}

// HandleChannelURLTest 测试指定渠道的单个 URL。
func (s *Server) HandleChannelURLTest(c *gin.Context) {
	s.handleChannelTestRequest(c, true)
}

type channelWebsocketProbeRequest struct {
	ChannelID          int64                     `json:"channel_id,omitempty"`
	URL                string                    `json:"url" binding:"required"`
	APIKey             string                    `json:"api_key,omitempty"`
	ProxyURL           string                    `json:"proxy_url,omitempty"`
	CustomRequestRules *model.CustomRequestRules `json:"custom_request_rules,omitempty"`
}

func (r *channelWebsocketProbeRequest) Validate() error {
	var err error
	r.URL, err = validateChannelBaseURL(r.URL, model.AuthTypeAPIKey)
	if err != nil {
		return err
	}
	r.APIKey = strings.TrimSpace(r.APIKey)
	if r.ChannelID < 0 {
		return errors.New("channel_id must be positive")
	}
	if r.APIKey == "" && r.ChannelID == 0 {
		return errors.New("api_key cannot be empty")
	}
	r.ProxyURL, err = normalizeChannelProxyURL(r.ProxyURL)
	if err != nil {
		return err
	}
	return validateCustomRequestRules(r.CustomRequestRules)
}

type channelWebsocketProbeResult struct {
	Supported bool   `json:"supported"`
	Status    int    `json:"status,omitempty"`
	Error     string `json:"error,omitempty"`
}

// HandleChannelWebsocketProbe 只探测 Codex Responses WebSocket 握手能力。
// 不发送模型请求、不写冷却；OAuth 凭据按需刷新。
func (s *Server) HandleChannelWebsocketProbe(c *gin.Context) {
	var probe channelWebsocketProbeRequest
	if err := BindAndValidate(c, &probe); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid websocket probe request: "+err.Error())
		return
	}

	cfg := &model.Config{
		URLs:               model.ChannelURLs{{URL: model.StripExactUpstreamURLMarker(probe.URL), Exact: model.HasExactUpstreamURLMarker(probe.URL)}},
		ProxyURL:           probe.ProxyURL,
		CustomRequestRules: probe.CustomRequestRules,
	}
	if probe.ChannelID != 0 {
		stored, err := s.store.GetConfig(c.Request.Context(), probe.ChannelID)
		if err != nil {
			RespondError(c, http.StatusNotFound, err)
			return
		}
		if !stored.UsesCodexOAuth() {
			RespondErrorMsg(c, http.StatusBadRequest, "channel_id must identify a Codex OAuth channel")
			return
		}
		// 使用草稿的连接设置刷新凭据，凭据本身仅从服务端读取。
		stored = stored.Clone()
		stored.ProxyURL = probe.ProxyURL
		runtimeCfg, _, _, err := s.prepareOAuthChannelTestAuth(c.Request.Context(), stored, oauthCredentialRefreshIfNeeded)
		if err != nil {
			RespondError(c, http.StatusBadGateway, err)
			return
		}
		runtimeCfg.URLs = cfg.URLs
		runtimeCfg.CustomRequestRules = cfg.CustomRequestRules
		cfg = runtimeCfg
	}
	testReq := &testutil.TestChannelRequest{Model: "websocket-probe", Stream: true, Content: "probe"}
	fullURL, headers, _, err := (&testutil.CodexTester{}).Build(cfg, probe.APIKey, testReq)
	if err != nil {
		RespondError(c, http.StatusBadRequest, fmt.Errorf("build websocket probe: %w", err))
		return
	}
	upstreamHeaders := make(http.Header)
	copyCodexHTTPHeaders(upstreamHeaders, headers)
	applyHeaderRules(upstreamHeaders, cfg.HeaderRules())
	probeRequest, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, fullURL, nil)
	if err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}
	probeRequest.Header = upstreamHeaders
	injectCodexHeaders(probeRequest, cfg, probe.APIKey, nil, true)
	prepareCodexWebsocketInputHeaders(upstreamHeaders, headers, cfg.HeaderRules())
	websocketURL, err := codexWebsocketURL(fullURL)
	if err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}

	conn, resp, dialErr := s.codexWebsocketDialer(cfg).DialContext(
		c.Request.Context(), websocketURL, codexWebsocketHeaders(upstreamHeaders),
	)
	if conn != nil {
		_ = conn.Close()
	}
	status := 0
	if resp != nil {
		status = resp.StatusCode
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}
	if dialErr != nil {
		errorMessage := dialErr.Error()
		if resp != nil && resp.Status != "" {
			errorMessage = resp.Status
		}
		RespondJSON(c, http.StatusOK, channelWebsocketProbeResult{
			Supported: false,
			Status:    status,
			Error:     errorMessage,
		})
		return
	}

	RespondJSON(c, http.StatusOK, channelWebsocketProbeResult{
		Supported: true,
		Status:    http.StatusSwitchingProtocols,
	})
}

/**
 * @brief 保存单次渠道测试中选定的客户端和上游请求参数，供 HTTP 与流式入口共用。
 */
type channelTestRequestPlan struct {
	anthropicTranslation anthropicTranslationPolicy ///< 响应回译沿用请求的 Claude 工具与系统项策略。
	actualModel          string                     ///< 实际发往上游的模型；内置搜索回退时不同于路由结果。
	clientProtocol       string
	upstreamProtocol     string
	upstreamStreaming    bool
	codeBuddyOAuth       bool
	openCodeFree         bool
	apiKey               string
	xaiOAuth             bool
	xaiConversationID    string
	clientTester         testutil.ChannelTester
	clientURL            string
	clientHeaders        http.Header
	fullURL              string
	// endpointPath 是下游端点路径，协议族判定一律用它，不能用 fullURL 的完整
	// 路径——渠道基础 URL 带子路径时两者不等，见 downstreamEndpointPath。
	endpointPath              string
	headers                   http.Header
	upstreamHeaders           http.Header
	requestBody               []byte
	clientBody                []byte
	anthropicOAuthFingerprint *anthropicOAuthFingerprint
	anthropicMappedSessionID  string
	anthropicTestBody         []byte
	anthropicThinkingLevel    thinking.ThinkingLevel ///< 合成手动预算的显式等级。
	openCodeResponses         *openCodeResponsesPlan
	xaiTools                  *xaiResponsesToolsPlan
	timeout                   *channelTestTimeout
	debugCapture              *debugCapture
	wireRequest               *channelTestWireRequest
	antigravityOAuth          bool
}

type channelTestWireRequest struct {
	url     string
	headers map[string]string
	body    []byte
}

/**
 * @brief Carries the channel test plan to providers that finalize requests during transport.
 */
type channelTestWireContextKey struct{}

// captureAccioWireRequest records the native request after provider identity and
// body rules have been applied, without changing the logical request used by retries.
func captureAccioWireRequest(req *http.Request) {
	plan, _ := req.Context().Value(channelTestWireContextKey{}).(*channelTestRequestPlan)
	if plan == nil || req.GetBody == nil {
		return
	}
	source, err := req.GetBody()
	if err != nil {
		return
	}
	defer func() { _ = source.Close() }()
	body, err := io.ReadAll(source)
	if err != nil {
		return
	}
	// Accio authenticates in its native JSON body instead of Authorization.
	body, err = sjson.SetBytes(body, "token", "******")
	if err != nil {
		return
	}
	headers := req.Header.Clone()
	if headers.Get("utdid") != "" {
		headers.Set("utdid", "******")
	}
	plan.captureWireRequest(req, headers, body)
}

/**
 * @brief Record the finalized provider request in the channel test view and optional debug capture.
 * @param req Outbound request supplying the actual HTTP method and URL.
 * @param headers Final outbound headers. The capture masks credentials.
 * @param body Final outbound body. The caller masks any credentials embedded in JSON.
 * @note Stores the body in the test view and shares it with debug capture; do not modify it afterwards.
 */
func (plan *channelTestRequestPlan) captureWireRequest(req *http.Request, headers http.Header, body []byte) {
	plan.wireRequest = &channelTestWireRequest{
		url: req.URL.String(), headers: maskSensitiveHeaderMap(flattenHeader(headers)), body: body,
	}
	if dc := plan.debugCapture; dc != nil {
		dc.mu.Lock()
		dc.reqMethod = req.Method
		dc.reqURL = req.URL.String()
		dc.reqHeaders = encodeDebugHeaders(headers)
		dc.reqBody = limitDebugBody(body)
		dc.mu.Unlock()
	}
}

// requestedServiceTier 读取本次测试上游请求体声明的计费档位，与代理 requestedServiceTier 同源。
func (p *channelTestRequestPlan) requestedServiceTier() string {
	if p == nil {
		return ""
	}
	return requestBodyServiceTier(protocol.Protocol(p.upstreamProtocol), p.requestBody)
}

type channelTestTimeout struct {
	cancel                     context.CancelFunc
	firstByteTimeout           time.Duration
	streamTimeout              time.Duration
	nonStreamTimeout           time.Duration
	firstStreamContentTimer    *time.Timer
	streamTimer                *time.Timer
	firstStreamContentTimedOut atomic.Bool
	streamTimedOut             atomic.Bool
}

func (t *channelTestTimeout) cancelAll() {
	if t == nil {
		return
	}
	if t.firstStreamContentTimer != nil {
		t.firstStreamContentTimer.Stop()
	}
	if t.streamTimer != nil {
		t.streamTimer.Stop()
	}
	if t.cancel != nil {
		t.cancel()
	}
}

func (t *channelTestTimeout) markFirstStreamContent() {
	if t == nil || t.firstStreamContentTimer == nil {
		return
	}
	t.firstStreamContentTimer.Stop()
}

func (t *channelTestTimeout) firstStreamContentTimeoutTriggered() bool {
	return t != nil && t.firstStreamContentTimedOut.Load()
}

func (t *channelTestTimeout) streamTimeoutTriggered() bool {
	return t != nil && t.streamTimedOut.Load()
}

func newChannelTester(protocolName string) testutil.ChannelTester {
	switch util.NormalizeProtocol(protocolName) {
	case "codex":
		return &testutil.CodexTester{}
	case "openai":
		return &testutil.OpenAITester{}
	case "gemini":
		return &testutil.GeminiTester{}
	case "anthropic":
		return &testutil.AnthropicTester{}
	default:
		return &testutil.AnthropicTester{}
	}
}

/**
 * @brief 决策渠道按实际模型测试原生接口，其他渠道必须指定模拟的客户端协议。
 * @param cfg 被测渠道。
 * @param testReq 包含客户端协议的测试请求。
 * @return 协议不符合渠道要求时返回错误，成功返回 nil。
 */
func validateTestClientProtocol(cfg *model.Config, testReq *testutil.TestChannelRequest) error {
	if cfg.IsSystemOne() {
		if testReq.ClientProtocol != "" {
			return errors.New("client_protocol is not supported for System One channels")
		}
		return nil
	}
	if testReq.ClientProtocol == "" {
		return errors.New("client_protocol cannot be empty")
	}
	return nil
}

func resolveClientProtocol(testReq *testutil.TestChannelRequest) string {
	if protocolName := strings.TrimSpace(testReq.ClientProtocol); protocolName != "" {
		return strings.ToLower(protocolName)
	}
	return ""
}

func cloneHeaders(src http.Header) http.Header {
	dst := make(http.Header, len(src))
	for key, values := range src {
		dst[key] = append([]string(nil), values...)
	}
	return dst
}

// flattenHeader 将 http.Header 扁平化为字符串 map（多值用 "; " 拼接，空值跳过）。
func flattenHeader(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for k, vs := range h {
		switch len(vs) {
		case 0:
			continue
		case 1:
			out[k] = vs[0]
		default:
			out[k] = strings.Join(vs, "; ")
		}
	}
	return out
}

func extractRequestPath(fullURL string) string {
	parsed, err := neturl.Parse(fullURL)
	if err != nil {
		return ""
	}
	path := parsed.EscapedPath()
	if path == "" {
		path = parsed.Path
	}
	if parsed.RawQuery != "" {
		return path + "?" + parsed.RawQuery
	}
	return path
}

// downstreamEndpointPath 还原 tester 拼在渠道基础 URL 之后的下游端点路径。
//
// 协议族谓词（isAnthropicMessagesRequest / isZAICodingPlanRequest /
// isXAIOAuthResponsesRequest 等）判定的是**下游端点**，不是上游完整路径。渠道基础
// URL 自带子路径时两者不等：ZCode 是 https://zcode.z.ai/api/v1/ultra-zai/anthropic，
// 完整路径成了 /api/v1/ultra-zai/anthropic/v1/messages，直接拿去判定必然落空，
// 管理测试就会发出一份和真实转发不同形态的请求。
func downstreamEndpointPath(fullURL, baseURL string) string {
	parsed, err := neturl.Parse(fullURL)
	if err != nil {
		return ""
	}
	base, err := neturl.Parse(strings.TrimSpace(model.StripExactUpstreamURLMarker(baseURL)))
	if err != nil {
		return parsed.Path
	}
	prefix := strings.TrimRight(base.Path, "/")
	if prefix == "" || (parsed.Path != prefix && !strings.HasPrefix(parsed.Path, prefix+"/")) {
		return parsed.Path
	}
	// Exact 标记的 URL 不拼后缀，剥完是空串，此时完整路径本身就是端点。
	if suffix := strings.TrimPrefix(parsed.Path, prefix); suffix != "" {
		return suffix
	}
	return parsed.Path
}

func (s *Server) newChannelTestTimeoutContextWithTimeouts(parent context.Context, stream bool, timeouts protocolTimeoutConfig) (context.Context, *channelTestTimeout) {
	ctx, cancel := context.WithCancel(parent)
	timeout := &channelTestTimeout{
		cancel:           cancel,
		firstByteTimeout: timeouts.FirstByteTimeout,
		streamTimeout:    timeouts.StreamTimeout,
		nonStreamTimeout: timeouts.NonStreamTimeout,
	}

	if stream {
		if timeouts.StreamTimeout > 0 {
			timeout.streamTimer = time.AfterFunc(timeouts.StreamTimeout, func() {
				timeout.streamTimedOut.Store(true)
				cancel()
			})
		}
		if timeouts.FirstByteTimeout > 0 {
			timeout.firstStreamContentTimer = time.AfterFunc(timeouts.FirstByteTimeout, func() {
				timeout.firstStreamContentTimedOut.Store(true)
				cancel()
			})
		}
		return ctx, timeout
	}

	if timeouts.NonStreamTimeout > 0 {
		timeoutCtx, timeoutCancel := context.WithTimeout(ctx, timeouts.NonStreamTimeout)
		timeout.cancel = func() {
			timeoutCancel()
			cancel()
		}
		return timeoutCtx, timeout
	}

	return ctx, timeout
}

func (s *Server) describeChannelTestTimeoutError(start time.Time, testReq *testutil.TestChannelRequest, timeout *channelTestTimeout, err error) (int, string, bool) {
	durationSec := time.Since(start).Seconds()
	if timeout.firstStreamContentTimeoutTriggered() {
		threshold := timeout.firstByteTimeout
		if threshold == 0 {
			threshold = s.firstByteTimeout
		}
		return util.StatusFirstByteTimeout,
			fmt.Sprintf("流式请求首个有效内容超时: upstream first valid stream content timeout after %.2fs (threshold=%v): %v", durationSec, threshold, err),
			true
	}
	if timeout.streamTimeoutTriggered() {
		return util.StatusStreamIncomplete,
			fmt.Sprintf("流式请求总超时: upstream stream timeout after %.2fs (threshold=%v): %v", durationSec, timeout.streamTimeout, err),
			true
	}
	if !testReq.Stream && timeout != nil && timeout.nonStreamTimeout > 0 && errors.Is(err, context.DeadlineExceeded) {
		threshold := timeout.nonStreamTimeout
		if threshold == 0 {
			threshold = s.nonStreamTimeout
		}
		return http.StatusGatewayTimeout,
			fmt.Sprintf("非流式请求超时: upstream timeout after %.2fs (threshold=%v): %v", durationSec, threshold, err),
			true
	}
	return 0, "", false
}

func testStreamParserHasFirstContent(parser usageParser) bool {
	return parser != nil && (parser.GetLastError() != nil || parser.HasStreamOutput())
}

func markTestFirstStreamContent(requestPlan *channelTestRequestPlan, result map[string]any, start time.Time) {
	if requestPlan == nil {
		return
	}
	if _, exists := result["first_byte_duration_ms"]; !exists {
		result["first_byte_duration_ms"] = time.Since(start).Milliseconds()
	}
	requestPlan.timeout.markFirstStreamContent()
}

/**
 * @brief 识别强制思考且没有可选档位的 Chat 模型。
 * @param name 不含提供商前缀的小写模型名。
 * @return 是否只能使用模型内置的思考模式。
 */
func chatTestHasFixedThinking(name string) bool {
	return anthropicModelMatchesFamily(name, "kimi-k2.7-code") || name == "qwen3.8-2.4t-a95b" ||
		name == "qwen3.7-max-preview" || name == "qwen3.7-max-2026-05-17"
}

/**
 * @brief 将管理测试的 Chat 关闭指令转换为实际模型和服务商接受的参数。
 * @param body 已完成协议转换及模型后缀处理的 Chat 正文。
 * @param targetModel 重定向和渠道规则指定的最终模型。
 * @param host 实际请求主机名，不包含端口。
 * @return 供渠道规则继续改写的正文，未知模型保留标准 effort。
 */
func adaptChatTestThinkingOff(body []byte, targetModel, host string) []byte {
	if gjson.GetBytes(body, "reasoning_effort").Str != "none" {
		return body
	}
	host = strings.ToLower(host)
	name := anthropicCanonicalModelName(targetModel)
	dashScope := strings.HasSuffix(host, ".maas.aliyuncs.com") || host == "dashscope.aliyuncs.com" ||
		host == "dashscope-intl.aliyuncs.com" || host == "dashscope-us.aliyuncs.com"
	if chatTestHasFixedThinking(name) {
		return deleteJSONPath(body, "reasoning_effort")
	}
	// 百炼上带 kimi/ 前缀的是月之暗面直供，只有百炼自己部署的这两款能关闭思考。
	dashScopeKimi := dashScope && (strings.EqualFold(targetModel, "kimi-k3") || strings.EqualFold(targetModel, "kimi-k3.1-pro"))
	mandatory := !dashScopeKimi && anthropicModelMatchesFamily(name, "glm-5.3", "glm-5.4", "kimi-k3",
		"kimi-k3.1-pro", "kimi-k3.2-flash", "minimax-m4", "minimax-m3.1-flash")
	if host == "openrouter.ai" {
		effort := "none"
		if mandatory {
			effort = "low"
		}
		return setJSONValue(deleteJSONPath(body, "reasoning_effort"), "reasoning.effort", effort)
	}
	if mandatory {
		return setJSONValue(body, "reasoning_effort", "low")
	}
	qwen := anthropicModelMatchesFamily(name, "qwen3", "qwen3.5", "qwen3.6", "qwen3.7", "qwen3.8", "qwen4", "qwen-plus", "qwen-flash") &&
		!strings.Contains(name, "-thinking") && !strings.Contains(name, "-instruct") && !strings.HasPrefix(name, "qwen3-coder")
	sharedModels := anthropicModelMatchesFamily(name, "deepseek-flash", "deepseek-v3.1", "deepseek-v3.2", "deepseek-v4", "deepseek-v4.1",
		"glm-4.5", "glm-4.6", "glm-4.6v", "glm-4.7", "glm-5", "glm-5v-turbo", "glm-5.1", "glm-5.2", "kimi-k2.5", "kimi-k2.6")
	if qwen || dashScopeKimi || sharedModels && (dashScope || host == "api.siliconflow.cn" || host == "api.siliconflow.com") {
		return setJSONValue(deleteJSONPath(body, "reasoning_effort"), "enable_thinking", false)
	}
	if sharedModels || anthropicModelMatchesFamily(name, "doubao-seed-2-0", "doubao-seed-2-1", "doubao-seed-2-2-turbo", "doubao-seed-evolving",
		"doubao-seed-character", "mimo-v2.6-flash", "mimo-v2.6-pro", "minimax-m3", "hy3", "hy4") {
		return setJSONValue(deleteJSONPath(body, "reasoning_effort"), "thinking.type", "disabled")
	}
	return body
}

// patchUpstreamTestFields 将上游测试器拥有的顶层字段覆盖到协议转换结果。
// upstreamBody 已应用 TestChannelRequest，因此显式请求选项必须优先于转换器默认值。
func patchUpstreamTestFields(translatedBody, upstreamBody []byte, upstreamProtocol string) []byte {
	var keys []string
	switch upstreamProtocol {
	case "anthropic":
		keys = []string{"system"}
	case "codex":
		keys = []string{
			"instructions",
			"reasoning",
			"include",
			"text",
			"tool_choice",
			"client_metadata",
			"prompt_cache_key",
		}
	default:
		return translatedBody
	}

	if !isMutableJSONObject(translatedBody) || !isMutableJSONObject(upstreamBody) {
		return translatedBody
	}
	result := translatedBody
	for _, key := range keys {
		// 读写指向同一个字面键，但两套路径语法不同：sjson 靠 `:` 前缀强制对象键，
		// gjson 不认 `:`，只认 `\` 转义。共用一份转义结果才能保证二者定位一致。
		escaped := sjsonPathEscape(key)
		path := sjsonObjectPathJoin("", key)
		if value := gjson.GetBytes(upstreamBody, escaped); value.Exists() {
			var err error
			result, err = sjson.SetRawBytes(result, path, []byte(value.Raw))
			if err != nil {
				return translatedBody
			}
			continue
		}
		if gjson.GetBytes(result, escaped).Exists() {
			var err error
			result, err = sjson.DeleteBytes(result, path)
			if err != nil {
				return translatedBody
			}
		}
	}
	return result
}

/**
 * @brief 构造管理检测和聊天请求，保留用户思考选项供提供商默认值判断。
 * @param cfgForBuild 目标渠道配置。
 * @param apiKey 选定的上游凭据。
 * @param testReq 已解析实际上游模型的检测参数。
 * @param requestedModel 用户原始模型名，可能携带显式思考后缀。
 * @param clientProtocol 客户端协议。
 * @param upstreamProtocol 上游协议。
 * @return 包含原始意图和转换正文的请求计划；失败时为空。
 * @return 模板构建或协议转换失败时返回错误。
 */
func (s *Server) buildChannelTestRequestPlan(
	cfgForBuild *model.Config,
	apiKey string,
	testReq *testutil.TestChannelRequest,
	requestedModel string,
	clientProtocol, upstreamProtocol string,
) (*channelTestRequestPlan, error) {
	clientTester := newChannelTester(clientProtocol)

	fullURL, headers, body, err := clientTester.Build(cfgForBuild, apiKey, testReq)
	if err != nil {
		return nil, err
	}
	zaiMessages := cfgForBuild.UsesZAIOAuth() && upstreamProtocol == util.ProtocolAnthropic
	if zaiMessages && normalizeThinkingEffort(testReq.ThinkingEffort) == "" {
		// ZAI 决定缺省等级，忽略检测模板中的 medium。
		switch clientProtocol {
		case util.ProtocolAnthropic:
			body = deleteAnthropicOutputEffort(body)
		case util.ProtocolCodex:
			body = deleteJSONPath(body, "reasoning.effort")
		}
	}
	// 测试器只保留显式参数；模型默认值复用正式 Anthropic 构造层的目录。
	if clientProtocol == util.ProtocolAnthropic && !gjson.GetBytes(body, "max_tokens").Exists() {
		body = setJSONRaw(body, "max_tokens", anthropicClaudeCodeDefaultMaxTokens(testReq.Model))
	}
	if clientProtocol == util.ProtocolAnthropic && testReq.ThinkingEffort == "" &&
		!anthropicModelSupportsEffort(testReq.Model) {
		body = deleteAnthropicOutputEffort(body)
	}
	// 与代理一样，在协议转换和思考等级选择前确定实际搜索模型。
	targetModel := testReq.Model
	if cfgForBuild.UsesAntigravityOAuth() && wantsAntigravityWebSearch(body) {
		targetModel = antigravityWebSearchModel(targetModel)
	}
	if clientProtocol == util.ProtocolGemini && upstreamProtocol == util.ProtocolGemini && normalizeThinkingEffort(testReq.ThinkingEffort) == "none" {
		body = applyGeminiThinking(body, thinking.ThinkingConfig{Mode: thinking.ModeNone}, targetModel, protocol.Gemini)
	}
	body = applyThinkingSuffixForModel(body, protocol.Protocol(clientProtocol), protocol.Protocol(upstreamProtocol), requestedModel, targetModel)
	var anthropicThinkingLevel thinking.ThinkingLevel
	nativeClaudeTest := clientProtocol == util.ProtocolAnthropic && upstreamProtocol == util.ProtocolAnthropic
	translatedGeminiTest := clientProtocol == util.ProtocolGemini && upstreamProtocol != util.ProtocolGemini
	if nativeClaudeTest || translatedGeminiTest {
		_, suffix, hasSuffix := model.ParseThinkingSuffix(requestedModel)
		level := suffix.Level
		if !hasSuffix {
			level, _ = thinking.ParseLevelSuffix(strings.TrimSpace(testReq.ThinkingEffort))
			if level == thinking.LevelMax {
				level = thinking.LevelXHigh // The test option uses max as an alias for xhigh.
			}
			if level != "" {
				choice := thinking.ThinkingConfig{Mode: thinking.ModeLevel, Level: level}
				if nativeClaudeTest {
					body = applyAnthropicThinking(body, choice, testReq.Model, protocol.Anthropic)
				} else {
					body = applyGeminiThinking(body, choice, testReq.Model, protocol.Protocol(upstreamProtocol))
				}
			}
		}
		if nativeClaudeTest {
			anthropicThinkingLevel = level
		}
	}

	plan := &channelTestRequestPlan{
		actualModel:            targetModel,
		clientProtocol:         clientProtocol,
		upstreamProtocol:       upstreamProtocol,
		apiKey:                 apiKey,
		clientTester:           clientTester,
		clientURL:              fullURL,
		clientHeaders:          cloneHeaders(headers),
		fullURL:                fullURL,
		headers:                headers,
		requestBody:            body,
		clientBody:             body,
		antigravityOAuth:       cfgForBuild.UsesAntigravityOAuth(),
		anthropicThinkingLevel: anthropicThinkingLevel,
	}
	if zaiMessages {
		// 实际出站仍用基名；来源保留后缀，防止 (none)/(0) 被当作缺省重启。
		plan.clientBody = replaceJSONRequestModel(body, requestedModel)
	}

	if clientProtocol == upstreamProtocol {
		return plan, nil
	}
	if s == nil || s.protocolRegistry == nil {
		return nil, fmt.Errorf("protocol registry unavailable for transform %s -> %s", clientProtocol, upstreamProtocol)
	}

	upstreamTester := newChannelTester(upstreamProtocol)
	upstreamURL, upstreamHeaders, upstreamBody, err := upstreamTester.Build(cfgForBuild, apiKey, testReq)
	if err != nil {
		return nil, err
	}
	// 跨协议 patch 会用上游测试器的 thinking/reasoning 覆盖转换结果。后缀是显式
	// 请求选项，必须先写进上游 tester body，否则 Codex 模板默认 medium 会盖掉它。
	upstreamBody = applyThinkingSuffixForModel(
		upstreamBody,
		protocol.Protocol(upstreamProtocol),
		protocol.Protocol(upstreamProtocol),
		requestedModel,
		targetModel,
	)

	transformPlan, err := protocol.BuildTransformPlan(
		protocol.Protocol(clientProtocol),
		protocol.Protocol(upstreamProtocol),
		channelTestClientRequestPath(clientProtocol, testReq),
		extractRequestPath(upstreamURL),
		body,
		body,
		testReq.Model,
		targetModel,
		testReq.Stream,
	)
	if err != nil {
		return nil, err
	}

	var translatedBody []byte
	if cfgForBuild.UsesAntigravityOAuth() {
		translatedBody, err = translateAntigravityRequest(
			transformPlan.ClientProtocol,
			transformPlan.RequestModel(),
			transformPlan.TranslatedBody,
			transformPlan.Streaming,
		)
	} else {
		plan.anthropicTranslation = anthropicTranslationFor(cfgForBuild, upstreamURL, transformPlan)
		translatedBody, err = s.protocolRegistry.TranslateRequestWithContext(
			plan.anthropicTranslation.apply(context.Background()),
			transformPlan.ClientProtocol,
			transformPlan.UpstreamProtocol,
			transformPlan.RequestModel(),
			transformPlan.TranslatedBody,
			transformPlan.Streaming,
		)
	}
	if err != nil {
		return nil, err
	}

	if transformPlan.UpstreamProtocol == protocol.Anthropic {
		translatedBody = preserveAnthropicConvertedEffort(translatedBody, transformPlan.TranslatedBody, transformPlan.RequestModel())
	}

	// 协议转换负责消息和工具的格式变换；上游测试器负责系统提示、请求选项和协议默认值。
	translatedBody = patchUpstreamTestFields(translatedBody, upstreamBody, upstreamProtocol)
	if transformPlan.UpstreamProtocol == protocol.Anthropic {
		translatedBody = prepareAnthropicConvertedRequest(translatedBody, transformPlan.RequestModel())
	}

	plan.fullURL = upstreamURL
	plan.headers = cloneHeaders(upstreamHeaders)
	plan.requestBody = translatedBody
	return plan, nil
}

func channelTestClientRequestPath(protocolName string, testReq *testutil.TestChannelRequest) string {
	switch protocol.Protocol(protocolName) {
	case protocol.OpenAI:
		return "/v1/chat/completions"
	case protocol.Anthropic:
		return "/v1/messages"
	case protocol.Codex:
		return "/v1/responses"
	case protocol.Gemini:
		action := ":generateContent"
		if testReq != nil && testReq.Stream {
			action = ":streamGenerateContent"
		}
		return "/v1beta/models/test" + action
	default:
		return ""
	}
}

func parseTestStreamResponseBytes(
	raw []byte,
	parseProtocol string,
	statusCode int,
	result map[string]any,
	testReq *testutil.TestChannelRequest,
	requestedServiceTier string,
) map[string]any {
	collector := newTestSSECollector()
	usageParser := newSSEUsageParser(parseProtocol)
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	buf := make([]byte, 0, 1024*1024)
	scanner.Buffer(buf, 16*1024*1024)

	for scanner.Scan() {
		line := scanner.Text()
		collector.consumeLine(line, usageParser)
	}

	result["raw_response"] = collector.rawResponse()
	if scanner.Err() != nil {
		result["success"] = false
		result["error"] = "读取流式响应失败: " + scanner.Err().Error()
		return result
	}
	if collector.dataLineCount == 0 {
		result["success"] = false
		result["error"] = summarizeUnexpectedTestResponse("text/event-stream", raw)
		return result
	}
	collector.applyResult(result)
	populateTestSSEUsageAndCost(result, testReq, requestedServiceTier, usageParser, collector.lastUsage)

	if collector.lastErrMsg != "" {
		result["success"] = false
		result["error"] = collector.lastErrMsg
	} else if statusCode >= 200 && statusCode < 300 {
		result["message"] = "API测试成功（流式）"
	} else {
		result["error"] = "API返回错误状态: " + http.StatusText(statusCode)
	}

	return result
}

/**
 * @brief 执行管理检测；体验认证拒绝不触发付费 Key 刷新。
 * @param c 管理请求及 JSON 响应上下文。
 * @param requireBaseURL 是否必须指定检测地址；false 时禁止指定地址。
 * @note 可能发送检测请求、刷新认证、记录日志并应用冷却。
 */
func (s *Server) handleChannelTestRequest(c *gin.Context, requireBaseURL bool) {
	id, err := ParseInt64Param(c, "id")
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid channel id")
		return
	}

	var testReq testutil.TestChannelRequest
	if err := BindAndValidate(c, &testReq); err != nil {
		log.Printf("[WARN] invalid channel test request: %v", err)
		RespondErrorMsg(c, http.StatusBadRequest, "invalid request")
		return
	}

	forcedBaseURL := strings.TrimSpace(testReq.BaseURL)
	if requireBaseURL {
		if forcedBaseURL == "" {
			RespondErrorMsg(c, http.StatusBadRequest, "base_url is required for /admin/channels/:id/test-url")
			return
		}
	} else if forcedBaseURL != "" {
		RespondErrorMsg(c, http.StatusBadRequest, "base_url is not supported on /admin/channels/:id/test; use /admin/channels/:id/test-url")
		return
	}

	cfg, err := s.store.GetConfig(c.Request.Context(), id)
	if err != nil {
		RespondError(c, http.StatusNotFound, fmt.Errorf("channel not found"))
		return
	}
	if err := validateTestClientProtocol(cfg, &testReq); err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, err.Error())
		return
	}
	if forcedBaseURL != "" {
		normalizedBaseURL, err := validateChannelBaseURL(forcedBaseURL, cfg.GetAuthType())
		if err != nil {
			RespondErrorMsg(c, http.StatusBadRequest, "invalid base_url: "+err.Error())
			return
		}
		testReq.BaseURL = normalizedBaseURL
	}
	testCfg, selectErr := s.selectChannelTestModel(cfg, &testReq)
	if selectErr != nil {
		if strings.TrimSpace(testReq.TargetModel) != "" {
			RespondErrorMsg(c, http.StatusBadRequest, selectErr.Error())
		} else {
			RespondJSON(c, http.StatusOK, gin.H{
				"success":          false,
				"error":            selectErr.Error(),
				"model":            testReq.Model,
				"supported_models": cfg.GetModels(),
			})
		}
		return
	}
	cfg = testCfg

	apiKeys, err := s.store.GetAPIKeys(c.Request.Context(), id)
	if err != nil {
		RespondError(c, http.StatusInternalServerError, err)
		return
	}
	runtimeCfg, keySelection, err := s.prepareChannelTestAuth(
		c.Request.Context(), cfg, apiKeys, testReq.Model, resolveClientProtocol(&testReq), testReq.KeyIndex, strings.TrimSpace(testReq.APIKey),
		oauthCredentialUseCurrent,
	)
	if err != nil {
		RespondJSON(c, http.StatusOK, gin.H{
			"success":    false,
			"error":      err.Error(),
			"total_keys": len(apiKeys),
		})
		return
	}

	requestedModel := testReq.Model
	logModel, logThinking := channelTestLogIdentity(requestedModel, testReq.ThinkingEffort)
	trafficCtx, trafficDone := s.meterDetection(c.Request.Context())
	defer trafficDone()
	c.Request = c.Request.WithContext(trafficCtx)
	testResult := s.testChannelAPIWithCooldownTarget(
		c.Request.Context(), runtimeCfg, keySelection.requestCredential, &testReq,
		keySelection.keyIndex, keySelection.updatePersistedCooldown,
	)
	statusCode, _ := getResultInt(testResult["status_code"])
	trial := cfg.UsesZAIOAuth() && (testReq.ZAI.Trial || isZAITrialModel(testReq.Model))
	scopedAICode := cfg.UsesAntigravityOAuth() && antigravityauth.IsAICodeURL(getResultString(testResult, "base_url"))
	if cfg.UsesOAuth() && statusCode == http.StatusUnauthorized && !scopedAICode && canRemintOAuthChannelTest(cfg) && !trial && testResult["response_committed"] != true {
		refreshedCfg, refreshedSelection, handled, refreshErr := s.prepareRejectedOAuthChannelTestAuth(
			c.Request.Context(), cfg, oauthCredentialTestAccessToken(cfg, runtimeCfg, keySelection),
		)
		if !handled && refreshErr == nil {
			refreshErr = errors.New("OAuth credential refresh is unavailable")
		}
		if refreshErr != nil {
			if errors.Is(refreshErr, errZAICredentialSiteChanged) {
				testResult["cooldown_action"] = "credential_changed_no_cooldown"
			}
			message := "刷新 OAuth 凭证失败: " + refreshErr.Error()
			if original := strings.TrimSpace(getResultString(testResult, "error")); original != "" {
				message = original + "; " + message
			}
			testResult["error"] = message
		} else {
			runtimeCfg = refreshedCfg
			keySelection = refreshedSelection
			testResult = s.testChannelAPIWithCooldownTarget(
				c.Request.Context(), runtimeCfg, keySelection.requestCredential, &testReq,
				keySelection.keyIndex, keySelection.updatePersistedCooldown,
			)
		}
	}
	testResult = s.applyChannelTestResultCooldown(
		c.Request.Context(), runtimeCfg, keySelection.keyIndex, &testReq,
		keySelection.updatePersistedCooldown, testResult,
	)
	s.persistDetectionLog(c.Request.Context(), detectionLogFromResult(cfg, model.LogSourceManualTest, logModel, channelTestActualModel(testResult, testReq.Model), keySelection, c.ClientIP(), logThinking, testResult))
	testResult["tested_key_index"] = keySelection.keyIndex
	testResult["total_keys"] = len(apiKeys)

	RespondJSON(c, http.StatusOK, testResult)
}

/**
 * @brief 为手动测试选定一行模型配置，并绑定到仅供本次请求使用的渠道配置副本。
 * @details 手动测试不受模型冷却限制，也允许选中已停用的模型行。
 * @param cfg 当前渠道配置。
 * @param req 测试请求，提供待测模型与目标模型。
 * @return 已绑定所选模型行的渠道配置。
 * @return 参数为空或没有匹配的模型行时返回错误。
 */
func (s *Server) selectChannelTestModel(cfg *model.Config, req *testutil.TestChannelRequest) (*model.Config, error) {
	return s.selectChannelTestModelWithAvailability(cfg, req, false, nil)
}

func (s *Server) selectChannelTestModelWithAvailability(cfg *model.Config, req *testutil.TestChannelRequest, requireEnabled bool, rowAvailable func(modelRoutingSelection) bool) (*model.Config, error) {
	if cfg == nil || req == nil {
		return nil, errors.New("channel test model is missing")
	}
	name := model.RoutingModelName(req.Model)
	if requireEnabled {
		configured, enabled := false, false
		for _, entry := range cfg.ModelEntries {
			if model.RoutingModelName(entry.Model) != name {
				continue
			}
			configured = true
			enabled = enabled || !entry.Disabled
		}
		if configured && !enabled {
			return nil, fmt.Errorf("模型 %s 的配置行均已停用", req.Model)
		}
	}
	var rows []modelRoutingSelection
	for _, entry := range cfg.ModelEntries {
		if entry.Model == name && (!requireEnabled || !entry.Disabled) {
			rows = append(rows, modelRoutingSelection{logicalModel: name, entry: entry})
		}
	}
	if len(rows) == 0 {
		rows = s.configuredModelRows(cfg, name)
	}
	if len(rows) == 0 {
		for _, entry := range cfg.ModelEntries {
			if model.RoutingModelName(entry.Model) == name && (!requireEnabled || !entry.Disabled) {
				rows = append(rows, modelRoutingSelection{logicalModel: name, entry: entry})
			}
		}
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("模型 %s 不在此渠道的支持列表中", req.Model)
	}
	chosen := -1
	if target := strings.TrimSpace(req.TargetModel); target != "" {
		for i, row := range rows {
			effective := row.entry.RedirectModel
			if effective == "" {
				effective = row.logicalModel
			}
			if strings.EqualFold(model.RoutingModelName(effective), model.RoutingModelName(target)) {
				chosen = i
				break
			}
		}
		if chosen < 0 {
			return nil, fmt.Errorf("模型 %q 未配置目标 %q", req.Model, target)
		}
	} else {
		available := make([]bool, len(rows))
		for i, row := range rows {
			available[i] = !row.entry.Disabled && (rowAvailable == nil || rowAvailable(row))
		}
		if s.keySelector != nil {
			if index, ok := s.keySelector.SelectModelRow(cfg.ID, rows[0].logicalModel, available); ok {
				chosen = index
			}
		} else {
			for i, ok := range available {
				if ok {
					chosen = i
					break
				}
			}
		}
		if chosen < 0 {
			if rowAvailable != nil {
				return nil, fmt.Errorf("模型 %s 没有可用的 API Key", req.Model)
			}
			chosen = 0
		}
	}
	selected := rows[chosen]
	clone := cfg.Clone()
	clone.ModelEntries = clone.ModelEntries[:0]
	for _, entry := range cfg.ModelEntries {
		if entry.Model != selected.entry.Model {
			clone.ModelEntries = append(clone.ModelEntries, entry)
			continue
		}
		if entry.Identity() == selected.entry.Identity() {
			entry.Disabled = false
			clone.ModelEntries = append(clone.ModelEntries, entry)
		}
	}
	return clone, nil
}

func channelTestActualModel(result map[string]any, fallback string) string {
	if actualModel, _ := result["actual_model"].(string); strings.TrimSpace(actualModel) != "" {
		return model.RoutingModelName(actualModel)
	}
	return model.RoutingModelName(fallback)
}

/**
 * @brief 判断认证拒绝后是否具备重新签发测试凭证的能力。
 * @param cfg 本次操作使用的渠道配置及私有凭证快照。
 * @return Loomy 返回 false；Cursor 仅有效 API Key 存在时返回 true；其他配置沿用公共续期流程。
 */
func canRemintOAuthChannelTest(cfg *model.Config) bool {
	if cfg.UsesLoomySession() {
		return false
	}
	if cfg == nil || !cfg.UsesCursorOAuth() {
		return true
	}
	credential, err := cursorauth.ParseCredential([]byte(cfg.OAuthCredential))
	return err == nil && credential != nil && strings.TrimSpace(credential.APIKey) != ""
}

type channelTestKeySelection struct {
	keyIndex                int
	apiKey                  string
	requestCredential       string
	updatePersistedCooldown bool
	// costMultiplier 是检测日志的倍率快照，与代理一致：api_key 取所选 Key，OAuth 取渠道级。
	costMultiplier float64
}

type oauthCredentialLoadMode uint8

const (
	oauthCredentialUseCurrent oauthCredentialLoadMode = iota
	oauthCredentialRefreshIfNeeded
	oauthCredentialForceRefresh
)

/**
 * @brief 为管理端测试加载凭据；点名测试可使用禁用的 Key，持久化 Key 仍须满足模型范围。
 * @param ctx 凭据加载使用的请求上下文。
 * @param cfg 本次测试的渠道配置。
 * @param apiKeys 渠道保存的全部 Key。
 * @param requestedModel 本次测试请求的模型。
 * @param requestProtocol 客户端请求协议，用于核对实际上游模型的范围。
 * @param requestedKeyIndex 点名测试的 Key 索引，nil 表示未指定。
 * @param requestAPIKey 请求携带的测试凭据，空串表示使用渠道凭据。
 * @param oauthMode OAuth 渠道加载或刷新凭据的策略。
 * @return 本次测试使用的运行时渠道配置。
 * @return 选定的凭据及其冷却、计费归属。
 * @return 凭据加载失败、找不到指定或可用的 Key，或指定 Key 不允许该模型时返回错误。
 */
func (s *Server) prepareChannelTestAuth(
	ctx context.Context,
	cfg *model.Config,
	apiKeys []*model.APIKey,
	requestedModel string,
	requestProtocol string,
	requestedKeyIndex *int,
	requestAPIKey string,
	oauthMode oauthCredentialLoadMode,
) (*model.Config, channelTestKeySelection, error) {
	cfg = s.withOAuthBaseURLOverride(cfg)
	if runtimeCfg, selection, handled, err := s.prepareOAuthChannelTestAuth(ctx, cfg, oauthMode); handled {
		return runtimeCfg, selection, err
	}
	if len(apiKeys) == 0 && requestAPIKey == "" {
		return nil, channelTestKeySelection{}, errors.New("渠道未配置有效的 API Key")
	}
	selected, _ := s.firstModelRow(cfg, requestedModel)
	if requestedKeyIndex != nil {
		if persisted, ok := findAPIKeyByIndex(apiKeys, *requestedKeyIndex); ok &&
			(requestAPIKey == "" || persisted.APIKey == requestAPIKey) && !s.keyModelScopeAllowsRow(cfg, persisted, selected,
			possibleUpstreamProtocols(cfg, protocol.Protocol(util.NormalizeProtocol(requestProtocol)))) {
			return nil, channelTestKeySelection{}, fmt.Errorf("key #%d 不允许模型 %s", *requestedKeyIndex, requestedModel)
		}
	} else if requestAPIKey == "" {
		apiKeys, _ = s.filterAPIKeysForModelRow(cfg, apiKeys, selected, requestProtocol)
		if len(apiKeys) == 0 {
			return nil, channelTestKeySelection{}, fmt.Errorf("模型 %s 没有可用的 API Key", requestedModel)
		}
	}

	selection, err := s.selectChannelTestKey(cfg, apiKeys, requestedKeyIndex, requestAPIKey)
	return cfg, selection, err
}

func (s *Server) prepareOAuthChannelTestAuth(
	ctx context.Context,
	cfg *model.Config,
	mode oauthCredentialLoadMode,
) (*model.Config, channelTestKeySelection, bool, error) {
	return s.prepareOAuthChannelTestAuthForRejectedToken(ctx, cfg, mode, "")
}

func (s *Server) prepareRejectedOAuthChannelTestAuth(
	ctx context.Context,
	cfg *model.Config,
	rejectedAccessToken string,
) (*model.Config, channelTestKeySelection, bool, error) {
	return s.prepareOAuthChannelTestAuthForRejectedToken(
		ctx, cfg, oauthCredentialForceRefresh, rejectedAccessToken,
	)
}

/**
 * @brief 为渠道测试装载指定刷新策略下的认证材料。
 * @param ctx 本次操作的取消与截止时间上下文。
 * @param cfg 本次操作使用的渠道配置及私有凭证快照。
 * @param mode 凭证装载或强制刷新策略。
 * @param rejectedAccessToken 上次被拒绝的访问令牌，用于避免覆盖并发刷新结果。
 * @return 依次返回运行时配置、Key 选择、是否属于 OAuth 处理范围和错误；非 OAuth 返回 nil、默认选择、false、nil。
 * @note 可读取或刷新凭证；Loomy 仅装载已有 session，禁止以原会话伪造刷新。
 */
func (s *Server) prepareOAuthChannelTestAuthForRejectedToken(
	ctx context.Context,
	cfg *model.Config,
	mode oauthCredentialLoadMode,
	rejectedAccessToken string,
) (*model.Config, channelTestKeySelection, bool, error) {
	selection := channelTestKeySelection{
		keyIndex:                cooldown.NoKeyIndex,
		updatePersistedCooldown: true,
	}
	if cfg == nil || !cfg.UsesOAuth() {
		return nil, selection, false, nil
	}
	selection.costMultiplier = cfg.CostMultiplier

	cfg = s.withOAuthBaseURLOverride(cfg)
	switch {
	case cfg.UsesCodexOAuth():
		var credential *codexauth.Credential
		var err error
		switch mode {
		case oauthCredentialUseCurrent:
			credential, err = codexauth.ParseCredential([]byte(cfg.OAuthCredential))
		case oauthCredentialForceRefresh:
			credential, err = s.codexCredentials.credentialAfterUnauthorized(ctx, cfg, rejectedAccessToken)
		default:
			credential, err = s.codexCredentials.credential(ctx, cfg, false)
		}
		if credential == nil {
			if err == nil {
				err = errors.New("codex OAuth credential is unavailable")
			}
			return nil, selection, true, fmt.Errorf("加载 Codex OAuth 凭证失败: %w", err)
		}
		runtimeCfg := cfg.Clone()
		runtimeCfg.CodexAccessToken = credential.AccessToken
		runtimeCfg.CodexAccountID = credential.AccountID
		runtimeCfg.CodexQuotaEpochAt = credential.QuotaCostUsage.EpochTime()
		runtimeCfg.CodexAccountFedRAMP = credential.AccountFedRAMP
		if err != nil {
			return runtimeCfg, selection, true, fmt.Errorf("加载 Codex OAuth 凭证失败: %w", err)
		}
		return runtimeCfg, selection, true, nil
	case cfg.UsesLoomySession():
		credential, err := loomyauth.ParseCredential([]byte(cfg.OAuthCredential))
		if err != nil {
			return nil, selection, true, err
		}
		selection.requestCredential = credential.Session
		return cfg.Clone(), selection, true, nil
	case cfg.UsesAccioOAuth():
		var credential *accioauth.Credential
		var err error
		if mode == oauthCredentialUseCurrent {
			credential, err = accioauth.ParseCredential([]byte(cfg.OAuthCredential))
		} else {
			credential, err = s.accioCredentials.credential(ctx, cfg, mode == oauthCredentialForceRefresh, rejectedAccessToken)
		}
		if err != nil {
			return nil, selection, true, err
		}
		runtime := cfg.Clone()
		runtime.OAuthCredential, _ = credential.JSON()
		selection.requestCredential = credential.AccessToken
		return runtime, selection, true, nil
	case cfg.UsesQoderOAuth():
		var credential *qoderauth.Credential
		var err error
		if mode == oauthCredentialUseCurrent {
			credential, err = qoderauth.ParseCredential([]byte(cfg.OAuthCredential))
		} else {
			credential, err = s.qoderCredentials.credential(ctx, cfg, mode == oauthCredentialForceRefresh, rejectedAccessToken)
		}
		if err != nil {
			return nil, selection, true, err
		}
		runtime := cfg.Clone()
		runtime.OAuthCredential, _ = credential.JSON()
		selection.requestCredential = credential.AccessToken
		return runtime, selection, true, nil
	case cfg.UsesCodeBuddyOAuth():
		var credential *codebuddyauth.Credential
		var err error
		if mode == oauthCredentialUseCurrent {
			credential, err = codebuddyauth.ParseCredential([]byte(cfg.OAuthCredential))
		} else {
			credential, err = s.codeBuddyCredentials.credential(ctx, cfg, mode == oauthCredentialForceRefresh, rejectedAccessToken)
		}
		if err != nil {
			return nil, selection, true, err
		}
		runtime := cfg.Clone()
		runtime.OAuthCredential, _ = credential.JSON()
		selection.requestCredential = credential.AccessToken
		return runtime, selection, true, nil
	case cfg.UsesAntigravityOAuth():
		if usesOnlyAICodeURLs(cfg.URLs) {
			return cfg, selection, true, nil
		}
		var credential *antigravityauth.Credential
		var err error
		switch mode {
		case oauthCredentialUseCurrent:
			credential, err = antigravityauth.ParseCredential([]byte(cfg.OAuthCredential))
		case oauthCredentialForceRefresh:
			credential, err = s.antigravityCredentials.credentialAfterUnauthorized(ctx, cfg, rejectedAccessToken)
		default:
			credential, err = s.antigravityCredentials.credential(ctx, cfg, false)
		}
		if credential == nil {
			if err == nil {
				err = errors.New("antigravity OAuth credential is unavailable")
			}
			return nil, selection, true, fmt.Errorf("加载 Antigravity OAuth 凭证失败: %w", err)
		}
		runtimeCfg := cfg.Clone()
		runtimeCfg.AntigravityAccessToken = credential.AccessToken
		runtimeCfg.AntigravityProjectID = credential.ProjectID
		runtimeCfg.OAuthCredential, _ = credential.JSON()
		if err != nil {
			return runtimeCfg, selection, true, fmt.Errorf("加载 Antigravity OAuth 凭证失败: %w", err)
		}
		return runtimeCfg, selection, true, nil
	case cfg.UsesXAIOAuth():
		var credential *xaiauth.Credential
		var err error
		switch mode {
		case oauthCredentialUseCurrent:
			credential, err = xaiauth.ParseCredential([]byte(cfg.OAuthCredential))
		case oauthCredentialForceRefresh:
			credential, err = s.xaiCredentials.credentialAfterUnauthorized(ctx, cfg, rejectedAccessToken)
		default:
			credential, err = s.xaiCredentials.credential(ctx, cfg, false)
		}
		if credential == nil {
			if err == nil {
				err = errors.New("xAI OAuth credential is unavailable")
			}
			return nil, selection, true, fmt.Errorf("加载 xAI OAuth 凭证失败: %w", err)
		}
		selection.requestCredential = credential.AccessToken
		if err != nil {
			return cfg.Clone(), selection, true, fmt.Errorf("加载 xAI OAuth 凭证失败: %w", err)
		}
		return cfg.Clone(), selection, true, nil
	case cfg.UsesAnthropicOAuth():
		var credential *anthropicauth.Credential
		var err error
		switch mode {
		case oauthCredentialUseCurrent:
			credential, err = anthropicauth.ParseCredential([]byte(cfg.OAuthCredential))
		case oauthCredentialForceRefresh:
			credential, err = s.anthropicCredentials.credentialAfterUnauthorized(ctx, cfg, rejectedAccessToken)
		default:
			credential, err = s.anthropicCredentials.credential(ctx, cfg, false)
		}
		if credential == nil {
			if err == nil {
				err = errors.New("anthropic OAuth credential is unavailable")
			}
			return nil, selection, true, fmt.Errorf("加载 Anthropic OAuth 凭证失败: %w", err)
		}
		selection.requestCredential = credential.AccessToken
		if err != nil {
			return cfg.Clone(), selection, true, fmt.Errorf("加载 Anthropic OAuth 凭证失败: %w", err)
		}
		return cfg.Clone(), selection, true, nil
	case cfg.UsesZAIOAuth():
		var credential *zaiauth.Credential
		var err error
		switch mode {
		case oauthCredentialUseCurrent:
			credential, err = zaiauth.ParseCredential([]byte(cfg.OAuthCredential))
		case oauthCredentialForceRefresh:
			credential, err = s.zaiCredentials.credential(ctx, cfg, true)
		default:
			credential, err = s.zaiCredentials.credential(ctx, cfg, false)
		}
		if credential == nil {
			if err == nil {
				err = errors.New("z.ai Coding Plan credential is unavailable")
			}
			return nil, selection, true, fmt.Errorf("加载 Z.ai Coding Plan 凭证失败: %w", err)
		}
		runtimeCfg, key, encodeErr := zaiRuntimeConfig(cfg, credential)
		if encodeErr != nil {
			return nil, selection, true, fmt.Errorf("加载 Z.ai Coding Plan 凭证失败: %w", encodeErr)
		}
		selection.requestCredential = key
		if err != nil {
			return runtimeCfg, selection, true, fmt.Errorf("加载 Z.ai Coding Plan 凭证失败: %w", err)
		}
		return runtimeCfg, selection, true, nil
	case cfg.UsesCursorOAuth():
		var credential *cursorauth.Credential
		var err error
		switch mode {
		case oauthCredentialUseCurrent:
			credential, err = cursorauth.ParseCredential([]byte(cfg.OAuthCredential))
		case oauthCredentialForceRefresh:
			credential, err = s.cursorCredentials.credentialAfterUnauthorized(ctx, cfg, rejectedAccessToken)
		default:
			credential, err = s.cursorCredentials.credential(ctx, cfg, false)
		}
		if credential == nil {
			if err == nil {
				err = errors.New("cursor credential is unavailable")
			}
			return nil, selection, true, fmt.Errorf("加载 Cursor 凭证失败: %w", err)
		}
		selection.requestCredential = credential.AccessToken
		if err != nil {
			return cfg.Clone(), selection, true, fmt.Errorf("加载 Cursor 凭证失败: %w", err)
		}
		return cfg.Clone(), selection, true, nil
	case cfg.UsesVertexOAuth():
		// Vertex 只存服务账号私钥，任何模式都得 mint；强制刷新只跳过被拒的 token。
		if mode != oauthCredentialForceRefresh {
			rejectedAccessToken = ""
		}
		accessToken, err := s.vertexCredentials.accessToken(ctx, cfg, rejectedAccessToken)
		if accessToken == "" {
			if err == nil {
				err = errors.New("vertex credential is unavailable")
			}
			return nil, selection, true, fmt.Errorf("加载 Vertex 凭证失败: %w", err)
		}
		selection.requestCredential = accessToken
		if err != nil {
			return cfg.Clone(), selection, true, fmt.Errorf("加载 Vertex 凭证失败: %w", err)
		}
		return cfg.Clone(), selection, true, nil
	default:
		return nil, selection, true, fmt.Errorf("不支持的 OAuth 认证类型 %q", cfg.GetAuthType())
	}
}

func (s *Server) selectChannelTestKey(
	cfg *model.Config,
	apiKeys []*model.APIKey,
	requestedKeyIndex *int,
	requestAPIKey string,
) (channelTestKeySelection, error) {
	if requestAPIKey != "" {
		keyIndex := cooldown.NoKeyIndex
		if requestedKeyIndex != nil {
			keyIndex = *requestedKeyIndex
		}
		matchedKey, ok := findAPIKeyByIndex(apiKeys, keyIndex)
		persisted := ok && matchedKey.APIKey == requestAPIKey
		costMultiplier := cfg.CostMultiplier
		if persisted {
			costMultiplier = matchedKey.CostMultiplier
		}
		return channelTestKeySelection{
			keyIndex:                keyIndex,
			apiKey:                  requestAPIKey,
			requestCredential:       requestAPIKey,
			updatePersistedCooldown: persisted,
			costMultiplier:          costMultiplier,
		}, nil
	}
	if requestedKeyIndex == nil {
		keyIndex, apiKey, err := s.selectKeyWithFallback(cfg, apiKeys, nil)
		if err != nil {
			return channelTestKeySelection{}, err
		}
		return channelTestKeySelection{
			keyIndex:                keyIndex,
			apiKey:                  apiKey,
			requestCredential:       apiKey,
			updatePersistedCooldown: true,
			costMultiplier:          apiKeyCostMultiplierAt(cfg, apiKeys, keyIndex),
		}, nil
	}

	// 显式优于隐式：调用方指定了 key_index 就严格使用该 Key（无视冷却状态）。
	// 既往的"冷却时静默回退到其他可用 Key"会导致 tested_key_index 与请求不一致，
	// 让用户困惑（点了 key 0 却测了 key 4）。要测全部冷却中的渠道，请显式指定 key_index 或调用方自行选择。
	requestedKey, ok := findAPIKeyByIndex(apiKeys, *requestedKeyIndex)
	if !ok {
		return channelTestKeySelection{}, fmt.Errorf("未找到 Key #%d", *requestedKeyIndex)
	}
	return channelTestKeySelection{
		keyIndex:                requestedKey.KeyIndex,
		apiKey:                  requestedKey.APIKey,
		requestCredential:       requestedKey.APIKey,
		updatePersistedCooldown: true,
		costMultiplier:          requestedKey.CostMultiplier,
	}, nil
}

// apiKeyCostMultiplierAt 按语义索引取 Key 倍率；找不到时回落渠道级，与代理 attempt 的默认值一致。
func apiKeyCostMultiplierAt(cfg *model.Config, apiKeys []*model.APIKey, keyIndex int) float64 {
	if key, ok := findAPIKeyByIndex(apiKeys, keyIndex); ok {
		return key.CostMultiplier
	}
	return cfg.CostMultiplier
}

func findAPIKeyByIndex(apiKeys []*model.APIKey, keyIndex int) (*model.APIKey, bool) {
	for _, apiKey := range apiKeys {
		if apiKey != nil && apiKey.KeyIndex == keyIndex {
			return apiKey, true
		}
	}
	return nil, false
}

func (s *Server) executeChannelTestWithCooldown(ctx context.Context, cfg *model.Config, keyIndex int, apiKey string, testReq *testutil.TestChannelRequest, updatePersistedCooldown bool) map[string]any {
	result := s.testChannelAPIWithCooldownTarget(ctx, cfg, apiKey, testReq, keyIndex, updatePersistedCooldown)
	return s.applyChannelTestResultCooldown(ctx, cfg, keyIndex, testReq, updatePersistedCooldown, result)
}

/**
 * @brief 根据测试结果更新冷却状态并反馈实际执行的处理动作。
 * @param ctx 本次操作的取消与截止时间上下文。
 * @param cfg 本次操作使用的渠道配置及私有凭证快照。
 * @param keyIndex 测试使用的 Key 索引；无独立 Key 时使用 NoKeyIndex。
 * @param testReq 包含测试模型与请求选项的输入。
 * @param updatePersistedCooldown 是否允许本次测试修改持久化冷却状态。
 * @param result 测试结果映射，将被原地修改。
 * @return 返回原地补充 cooldown_action 等字段的结果映射。
 * @note 允许持久化时写入冷却或认证失效状态；Loomy 仅按本次 CAS 结果报告禁用，重读只用于识别凭证变化。
 */
func (s *Server) applyChannelTestResultCooldown(ctx context.Context, cfg *model.Config, keyIndex int, testReq *testutil.TestChannelRequest, updatePersistedCooldown bool, result map[string]any) map[string]any {
	actualModel := channelTestActualModel(result, testReq.Model)
	if cfg.UsesZAIOAuth() && (testReq.ZAI.Trial || isZAITrialModel(actualModel) || testReq.ZAI.LocalPlanError) {
		return s.applyZAIChannelTestCooldown(ctx, cfg, keyIndex, testReq, updatePersistedCooldown, result, actualModel)
	}
	if success, ok := result["success"].(bool); ok && success {
		if updatePersistedCooldown {
			recoveredAt := time.Now()
			if keyIndex != cooldown.NoKeyIndex {
				if err := s.cooldownManager.ClearKeyCooldown(ctx, cfg.ID, keyIndex, recoveredAt); err != nil {
					log.Printf("[WARN] 清除Key #%d冷却状态失败: %v", keyIndex, err)
				}
			}
			if err := s.cooldownManager.ClearChannelCooldown(ctx, cfg.ID, recoveredAt); err != nil {
				log.Printf("[WARN] 清除渠道冷却状态失败: %v", err)
			}
			if actualModel != "" {
				if err := s.cooldownManager.ClearModelCooldown(ctx, cfg.ID, actualModel, recoveredAt); err != nil {
					log.Printf("[WARN] 清除模型 %s 冷却状态失败: %v", actualModel, err)
				}
			}
			s.invalidateChannelRelatedCache(cfg.ID)
		}
		return result
	}

	if limited, _ := result["rpm_limited"].(bool); limited {
		result["cooldown_action"] = "rpm_limited_no_cooldown"
		return result
	}
	if limited, _ := result["concurrency_limited"].(bool); limited {
		result["cooldown_action"] = "concurrency_limited_no_cooldown"
		return result
	}
	if existing, ok := result["cooldown_action"].(string); ok && existing != "" {
		return result
	}

	if !updatePersistedCooldown {
		result["cooldown_action"] = "request_key_no_cooldown"
		return result
	}
	if capacity, _ := result["antigravity_model_capacity"].(bool); capacity && cfg.UsesAntigravityOAuth() {
		s.applyChannelTestCapacityCooldown(ctx, cfg, keyIndex, testReq, result)
		result["cooldown_action"] = "model_cooldown_applied"
		return result
	}

	statusCode, errorBody, headers := buildTestFailureClassificationInput(result)
	statusCode = channelTestCooldownStatus(cfg, statusCode, errorBody)
	if cfg.UsesLoomySession() && statusCode == http.StatusUnauthorized {
		result["cooldown_action"] = "unknown_action"
		// 最终禁用状态可能来自管理员或并发请求，只有本次 CAS 成功才能认领动作。
		if s.handleLoomyRejection(ctx, cfg, loomyauth.ErrSessionExpired) {
			result["cooldown_action"] = "channel_disabled"
		} else if current, err := s.store.GetConfig(ctx, cfg.ID); err == nil && current != nil {
			if current.GetAuthType() != cfg.GetAuthType() ||
				!sameOAuthCredentialMaterial(cfg.GetAuthType(), current.OAuthCredential, cfg.OAuthCredential) {
				result["cooldown_action"] = "credential_changed_no_cooldown"
			}
		}
		return result
	}
	input := httpErrorInputFromParts(cfg.ID, keyIndex, statusCode, errorBody, headers)
	if upstreamStatusCode, ok := getResultInt(result["status_code"]); ok {
		input.UpstreamStatusCode = upstreamStatusCode
		input.ModelScoped = isAntigravityModelNotFound(cfg, upstreamStatusCode)
		if cfg.UsesCursorOAuth() && upstreamStatusCode == http.StatusTooManyRequests {
			input.ModelScoped = true
			input.ModelCooldownUntil, _ = util.ParseRetryAfter(headers, time.Now())
		}
	}
	if upstreamStatusCode, ok := getResultInt(result["upstream_status_code"]); ok {
		input.UpstreamStatusCode = upstreamStatusCode
	}
	input.SSEError = input.UpstreamStatusCode >= 200 && input.UpstreamStatusCode < 300
	if cfg.UsesAntigravityOAuth() && isAntigravityPermissionReason(statusCode, errorBody, "VALIDATION_REQUIRED") {
		result["cooldown_action"] = "unknown_action"
		if s.applyAntigravityValidationCooldown(ctx, cfg, input) {
			result["cooldown_action"] = "channel_cooldown_applied"
		} else if current, err := s.store.GetConfig(ctx, cfg.ID); errors.Is(err, model.ErrChannelNotFound) ||
			err == nil && (!current.UsesAntigravityOAuth() || !sameAntigravityRefreshToken(current.OAuthCredential, cfg.OAuthCredential)) {
			result["cooldown_action"] = "credential_changed_no_cooldown"
		}
		return result
	}
	action := s.applyCooldownDecision(
		ctx,
		cfg,
		cooldownInputForModel(input, actualModel),
	)

	switch action {
	case cooldown.ActionRetryKey:
		result["cooldown_action"] = "key_cooldown_applied"
	case cooldown.ActionRetryModel:
		result["cooldown_action"] = "model_cooldown_applied"
	case cooldown.ActionRetryChannel:
		result["cooldown_action"] = "channel_cooldown_applied"
	case cooldown.ActionReturnClient, cooldown.ActionSkipChannel, cooldown.ActionSkipKey:
		result["cooldown_action"] = "client_error_no_cooldown"
	default:
		result["cooldown_action"] = "unknown_action"
	}

	return result
}

func channelRPMExceededTestResult(start time.Time, retryAfter time.Duration) map[string]any {
	retryAfterMs := int64(retryAfter / time.Millisecond)
	if retryAfter > 0 && retryAfterMs == 0 {
		retryAfterMs = 1
	}
	return map[string]any{
		"success":        false,
		"error":          "渠道已达到RPM限制",
		"status_code":    http.StatusTooManyRequests,
		"duration_ms":    time.Since(start).Milliseconds(),
		"rpm_limited":    true,
		"retry_after_ms": retryAfterMs,
	}
}

func channelConcurrencyExceededTestResult(start time.Time, err error) map[string]any {
	active, limit, _ := channelConcurrencyLimit(err)
	return map[string]any{
		"success":             false,
		"error":               "渠道已达到并发限制",
		"status_code":         http.StatusTooManyRequests,
		"duration_ms":         time.Since(start).Milliseconds(),
		"concurrency_limited": true,
		"active_concurrency":  active,
		"max_concurrency":     limit,
	}
}

func resolveConfiguredURLUpstreamProtocols(
	cfg *model.Config,
	entry model.ChannelURL,
	clientProtocol string,
) []string {
	client := protocol.Protocol(clientProtocol)
	candidates, _ := protocolCandidatesForURL(
		entry,
		cfg.GetProtocolTransformMode(),
		client,
		channelTestRequestFamily(client),
		localUpstreamProtocolOrder(cfg.URLs),
	)
	upstreamProtocols := make([]string, len(candidates))
	for idx, candidate := range candidates {
		upstreamProtocols[idx] = string(candidate)
	}
	return upstreamProtocols
}

func configuredURLAt(cfg *model.Config, index int, runtimeURL string) model.ChannelURL {
	if cfg == nil {
		return model.ChannelURL{
			URL:   model.StripExactUpstreamURLMarker(runtimeURL),
			Exact: model.HasExactUpstreamURLMarker(runtimeURL),
		}
	}
	return configuredURLFrom(cfg.URLs, index, runtimeURL)
}

// 测试渠道API连通性
func (s *Server) testChannelAPI(reqCtx context.Context, cfg *model.Config, apiKey string, testReq *testutil.TestChannelRequest) map[string]any {
	return s.testChannelAPIWithCooldownTarget(reqCtx, cfg, apiKey, testReq, cooldown.NoKeyIndex, false)
}

/**
 * @brief 在候选协议和 URL 上执行检测，固定体验端点的失败不重试付费 URL。
 * @param reqCtx 检测上下文，取消时中止请求。
 * @param cfg 待检测的渠道配置。
 * @param apiKey 本次请求使用的认证材料。
 * @param testReq 检测参数，会更新实际套餐标记。
 * @param keyIndex 持久化 Key 序号；cooldown.NoKeyIndex 表示没有目标。
 * @param updatePersistedCooldown 是否允许写入持久化冷却。
 * @return 结构化的成功或失败检测结果。
 * @note 按候选协议和 URL 发送请求；允许持久化时可更新冷却。
 */
func (s *Server) testChannelAPIWithCooldownTarget(
	reqCtx context.Context,
	cfg *model.Config,
	apiKey string,
	testReq *testutil.TestChannelRequest,
	keyIndex int,
	updatePersistedCooldown bool,
) map[string]any {
	// 决策调用固定非流式：忽略 stream，前端流式开关不影响决策渠道测试。
	if cfg.IsSystemOne() {
		testCfg := cfg
		if baseURL := strings.TrimSpace(testReq.BaseURL); baseURL != "" {
			idx := slices.IndexFunc(cfg.URLs, func(endpoint model.ChannelURL) bool {
				return endpoint.RuntimeURL() == baseURL || endpoint.URL == baseURL
			})
			if idx < 0 {
				return map[string]any{"success": false, "error": "System One test URL must belong to the channel"}
			}
			testCfg = cfg.Clone()
			testCfg.URLs = model.ChannelURLs{cfg.URLs[idx]}
		}
		ctx, timeout := s.newChannelTestTimeoutContextWithTimeouts(reqCtx, false, s.resolveProtocolTimeouts(protocol.TransformPlan{
			UpstreamProtocol: protocol.Protocol(util.ProtocolSystemOne),
		}))
		defer timeout.cancelAll()
		return s.testSystemOneChannel(ctx, testCfg, apiKey, testReq.Model, testReq.Content)
	}
	// 设置默认测试内容（从配置读取）
	if strings.TrimSpace(testReq.Content) == "" {
		testReq.Content = configuredChannelTestContent(s.configService)
	}
	s.bindChannelTestBilling(cfg, testReq)
	if cfg != nil && cfg.UsesCursorOAuth() {
		return s.testCursorOAuthChannel(reqCtx, cfg, apiKey, testReq)
	}

	clientProtocol := resolveClientProtocol(testReq)

	urls := cfg.GetURLs()
	if forcedBaseURL := strings.TrimSpace(testReq.BaseURL); forcedBaseURL != "" {
		urls = []string{forcedBaseURL}
	}
	if len(urls) == 0 {
		return map[string]any{"success": false, "error": "渠道URL为空"}
	}

	var selector *URLSelector
	if len(urls) > 1 && s != nil && s.urlSelector != nil {
		selector = s.urlSelector
	}
	orderedURLs := orderChannelAttemptURLs(selector, cfg, urls)
	if testReq.UseURLProtocol {
		orderedURLs = prioritizeDeclaredProtocolURLs(orderedURLs, cfg.URLs)
	} else {
		switch cfg.GetProtocolTransformMode() {
		case model.ProtocolTransformModeAuto:
			orderedURLs = prioritizeAutomaticProtocolURLs(orderedURLs, cfg.URLs)
		case model.ProtocolTransformModeLocal:
			orderedURLs = prioritizeDeclaredProtocolURLs(orderedURLs, cfg.URLs)
		}
	}

	var lastResult map[string]any
	var urlPolicy channelURLAttemptPolicy
	for idx, entry := range orderedURLs {
		configuredURL := configuredURLAt(cfg, entry.idx, entry.url)
		var upstreamProtocols []string
		if testReq.UseURLProtocol {
			upstreamProtocols = configuredURL.Protocols
			if len(upstreamProtocols) == 0 {
				for _, candidate := range automaticFallbackProtocolOrder {
					upstreamProtocols = append(upstreamProtocols, string(candidate))
				}
			}
		} else {
			upstreamProtocols = resolveConfiguredURLUpstreamProtocols(cfg, configuredURL, clientProtocol)
		}
		if len(upstreamProtocols) == 0 {
			if lastResult == nil {
				lastResult = map[string]any{
					"success":  false,
					"error":    fmt.Sprintf("URL 不支持当前协议 %s", clientProtocol),
					"base_url": entry.url,
				}
			}
			continue
		}

		capabilityExhausted := false
		for protocolIdx, upstreamProtocol := range upstreamProtocols {
			if testReq.UseURLProtocol {
				clientProtocol = upstreamProtocol
			}
			lastResult = s.testChannelAPIWithURLForProtocol(
				reqCtx, cfg, apiKey, testReq, clientProtocol, upstreamProtocol, entry.url,
			)
			lastResult["base_url"] = entry.url
			success, _ := lastResult["success"].(bool)
			if success {
				annotateChannelTestCapacityRetries(lastResult, urlPolicy.antigravityCapacityRetries)
				if selector != nil {
					latency := pickURLSelectorLatency(lastResult)
					selector.RecordLatency(cfg.ID, entry.url, latency)
				}
				return lastResult
			}
			if (cfg.UsesZAIOAuth() && testReq.ZAI.Trial) || !isChannelTestProtocolEndpointMissing(cfg, lastResult) {
				break
			}
			capabilityExhausted = protocolIdx == len(upstreamProtocols)-1
		}
		hasNextURL := idx < len(orderedURLs)-1
		decision := urlPolicy.decide(cfg, hasNextURL, channelURLFailureFromTestResult(lastResult))
		if decision.firstCapacity && updatePersistedCooldown {
			s.applyChannelTestCapacityCooldown(reqCtx, cfg, keyIndex, testReq, lastResult)
		}
		if decision.retry {
			if err := waitForChannelURLRetry(reqCtx, decision.delay); err != nil {
				lastResult["error"] = "渠道测试已取消: " + err.Error()
				return lastResult
			}
			continue
		}
		if decision.capacity {
			lastResult["antigravity_capacity_cooldown_applied"] = urlPolicy.antigravityCapacityObserved
			markChannelTestCapacityExhausted(lastResult, urlPolicy.antigravityCapacityRetries)
		}
		if !hasNextURL {
			break
		}
		if cfg.UsesZAIOAuth() && testReq.ZAI.Trial {
			// 体验使用固定端点，换配置 URL 或协议仍会重复相同请求。
			return lastResult
		}
		if capabilityExhausted && (testReq.UseURLProtocol || cfg.GetProtocolTransformMode() != model.ProtocolTransformModeUpstream) {
			continue
		}
		continueFallback, shouldCooldown := shouldFallbackToNextURL(cfg, lastResult)
		if shouldCooldown && selector != nil {
			selector.CooldownURL(cfg.ID, entry.url)
		}
		if !continueFallback {
			return lastResult
		}
	}

	if lastResult != nil {
		return lastResult
	}
	return map[string]any{"success": false, "error": "渠道测试失败: 未找到可用URL"}
}

/**
 * @brief 通过 SDK 执行 Cursor 渠道测试，展示客户端响应并按真实用量计费。
 * @param reqCtx 当前测试请求上下文。
 * @param cfg 测试渠道及凭证快照。
 * @param apiKey 构造客户端请求所需的凭证。
 * @param testReq 已绑定渠道模型价格的测试请求。
 * @return 测试结果，usage 保存真实用量，usage_estimate 仅用于展示。
 */
func (s *Server) testCursorOAuthChannel(
	reqCtx context.Context,
	cfg *model.Config,
	apiKey string,
	testReq *testutil.TestChannelRequest,
) map[string]any {
	start := time.Now()
	clientProtocol := resolveClientProtocol(testReq)
	if clientProtocol == "" {
		clientProtocol = util.ProtocolAnthropic
	}
	result := map[string]any{
		"client_protocol":      clientProtocol,
		"upstream_protocol":    "cursor-sdk-bridge",
		"is_streaming":         testReq.Stream,
		"upstream_request_url": "cursor-sdk-bridge",
		"transport":            "cursor-sdk-bridge",
		"actual_model":         testReq.Model,
	}
	fail := func(status int, errMsg string, skipCooldown bool) map[string]any {
		result["success"] = false
		result["error"] = errMsg
		result["status_code"] = status
		result["duration_ms"] = time.Since(start).Milliseconds()
		if skipCooldown {
			result["cooldown_action"] = "client_error_no_cooldown"
		}
		return result
	}

	if testReq.ImageGeneration != nil {
		return fail(http.StatusBadRequest, "Cursor OAuth 不支持图片生成测试", true)
	}
	requestPath := channelTestClientRequestPath(clientProtocol, testReq)
	if !cursorSupportsRequestFamily(requestPath) {
		return fail(http.StatusBadRequest, "Cursor OAuth 仅支持 Anthropic messages、OpenAI chat completions/responses 与 Gemini generateContent", true)
	}

	requestedModel := testReq.Model
	attemptReq := *testReq
	selected, _ := s.firstModelRow(cfg, requestedModel)
	attemptReq.Model = s.resolveFinalUpstreamModel(cfg, selected, clientProtocol)
	result["actual_model"] = attemptReq.Model

	if testReq.WaitForCapacity {
		release, err := s.waitForUpstreamRequest(reqCtx, cfg)
		if err != nil {
			return fail(0, err.Error(), true)
		}
		defer release()
	}

	clientTester := newChannelTester(clientProtocol)
	cfgForBuild := cfg.Clone()
	_, _, body, err := clientTester.Build(cfgForBuild, apiKey, &attemptReq)
	if err != nil {
		return fail(0, "构造测试请求失败: "+err.Error(), true)
	}
	body = applyThinkingSuffixForModel(body, protocol.Protocol(clientProtocol), protocol.OpenAI, requestedModel, attemptReq.Model)
	result["upstream_request_body"] = string(body)

	credential, err := cursorauth.ParseCredential([]byte(cfg.OAuthCredential))
	if err != nil || credential == nil || strings.TrimSpace(credential.AccessToken) == "" {
		message := "Cursor 凭证不可用"
		if err != nil {
			message = "加载 Cursor 凭证失败: " + err.Error()
		}
		return fail(http.StatusUnauthorized, message, true)
	}
	if strings.TrimSpace(credential.APIKey) == "" {
		return fail(http.StatusUnauthorized, "Cursor 推理需要导入 User API Key", true)
	}

	rec := httptest.NewRecorder()
	proxyReq := &proxyRequestContext{
		originalModel:       attemptReq.Model,
		clientProtocol:      protocol.Protocol(clientProtocol),
		requestPath:         requestPath,
		body:                body,
		isStreaming:         testReq.Stream,
		skipProxyLog:        true,
		deferCursorCooldown: true,
	}
	proxyRes, err := s.forwardCursorAgent(reqCtx, cfg, credential, proxyReq, rec)
	if proxyReq.debugData != nil {
		result["debug_data"] = proxyReq.debugData
	}
	if err != nil {
		return fail(http.StatusBadGateway, err.Error(), false)
	}
	if proxyRes == nil {
		return fail(http.StatusBadGateway, "Cursor SDK Bridge 未返回结果", false)
	}
	defer populateCursorTestUsageAndCost(
		result, &attemptReq, requestBodyServiceTier(protocol.Protocol(clientProtocol), body), proxyRes.forwarded,
	)
	status := proxyRes.status
	bodyBytes := proxyRes.body
	if rec.Body.Len() > 0 {
		bodyBytes = rec.Body.Bytes()
	}
	result["status_code"] = status
	result["duration_ms"] = time.Since(start).Milliseconds()
	if proxyRes.protocolCapabilityMissing {
		result["cooldown_action"] = "protocol_capability_missing_no_cooldown"
	} else if status != http.StatusTooManyRequests && (proxyRes.nextAction == cooldown.ActionSkipChannel ||
		(proxyRes.nextAction == cooldown.ActionReturnClient && (!proxyRes.succeeded || status == http.StatusBadRequest))) {
		result["cooldown_action"] = "client_error_no_cooldown"
	}
	if hint := proxyRes.header.Get("Retry-After"); hint != "" {
		result["response_headers"] = flattenHeader(proxyRes.header)
	}

	if proxyRes.succeeded && status >= 200 && status < 300 {
		result["success"] = true
		result["message"] = "API测试成功"
		if testReq.Stream {
			result["response_text"] = string(proxyRes.body)
			result["raw_response"] = rec.Body.String()
			result["upstream_response_body"] = rec.Body.String()
			return result
		}
		parsed := clientTester.Parse(status, bodyBytes)
		maps.Copy(result, parsed)
		if _, ok := result["api_response"]; !ok {
			result["success"] = false
			result["error"] = summarizeUnexpectedTestResponse("application/json", bodyBytes)
			result["raw_response"] = string(bodyBytes)
			return result
		}
		if success, ok := result["success"].(bool); ok && !success {
			result["upstream_response_body"] = string(bodyBytes)
			return result
		}
		result["success"] = true
		result["message"] = "API测试成功"
		result["upstream_response_body"] = string(bodyBytes)
		return result
	}

	result["success"] = false
	result["upstream_response_body"] = string(bodyBytes)
	if rec.Body.Len() > 0 && testReq.Stream {
		result["response_committed"] = true
		result["raw_response"] = rec.Body.String()
	}
	var apiError map[string]any
	if unmarshalErr := sonic.Unmarshal(proxyRes.body, &apiError); unmarshalErr == nil {
		if errorMsg := extractTestAPIErrorMessage(apiError); errorMsg != "" {
			result["error"] = errorMsg
			result["api_error"] = apiError
			return result
		}
		result["api_error"] = apiError
	} else {
		result["raw_response"] = string(bodyBytes)
	}
	if _, ok := result["error"]; !ok {
		result["error"] = fmt.Sprintf("API返回错误状态: %d", status)
	}
	return result
}

/**
 * @brief 发送一次指定协议的检测，并将实际套餐身份回传外层重试与冷却流程。
 * @param reqCtx 检测上下文，取消时中止请求。
 * @param cfg 待检测的渠道配置。
 * @param apiKey 本次请求使用的认证材料。
 * @param testReq 检测参数，会回传实际套餐、wire 模型及本地拒绝标记。
 * @param clientProtocol 检测输入协议。
 * @param upstreamProtocol 本次上游协议。
 * @param selectedURL 已选定的上游地址。
 * @return 含状态、协议与实际模型的成功或失败检测结果。
 * @note 负责清理超时、响应体及请求容量。
 */
func (s *Server) testChannelAPIWithURLForProtocol(
	reqCtx context.Context,
	cfg *model.Config,
	apiKey string,
	testReq *testutil.TestChannelRequest,
	clientProtocol, upstreamProtocol, selectedURL string,
) (result map[string]any) {
	requestedModel := testReq.Model
	attemptReq := *testReq
	callerReq := testReq
	attemptReq.ZAI = testutil.ZAITestOutcome{}
	selected, _ := s.firstModelRow(cfg, requestedModel)
	attemptReq.Model = s.resolveFinalUpstreamModel(cfg, selected, upstreamProtocol)
	if attemptReq.Model != requestedModel {
		log.Printf("[INFO] [测试-请求体修改] 渠道ID=%d, 修改后模型=%s", cfg.ID, attemptReq.Model)
	}
	testReq = &attemptReq
	defer func() {
		callerReq.ZAI = attemptReq.ZAI
		if result == nil {
			return
		}
		result["client_protocol"] = clientProtocol
		result["upstream_protocol"] = upstreamProtocol
		result["actual_model"] = attemptReq.Model
		markChannelTestProtocolCapabilityMissing(cfg, selectedURL, result)
	}()

	start := time.Now()
	var (
		req              *http.Request
		requestPlan      *channelTestRequestPlan
		cancel           context.CancelFunc
		capacityRelease  func()
		websocketSession *codexUpstreamWebsocketSession
		err              error
	)
	if testReq.WaitForCapacity {
		var cfgForBuild *model.Config
		cfgForBuild, requestPlan, err = s.buildTestUpstreamRequestPlan(
			reqCtx, cfg, apiKey, testReq, requestedModel, clientProtocol, upstreamProtocol, selectedURL,
		)
		// ZAI 先检查套餐资格，再在实际发送边界等待容量。
		if err == nil && !cfg.UsesZAIOAuth() {
			capacityRelease, err = s.waitForUpstreamRequest(reqCtx, cfg)
		}
		if err == nil {
			if cfg.UsesZAIOAuth() {
				req, err = s.buildTestUpstreamHTTPRequest(reqCtx, cfgForBuild, testReq, requestPlan)
				cancel = func() {}
			} else {
				req, cancel, err = s.newTestUpstreamRequest(reqCtx, cfgForBuild, testReq, requestPlan)
			}
		}
		if err != nil && capacityRelease != nil {
			capacityRelease()
		}
	} else {
		req, requestPlan, cancel, err = s.buildTestUpstreamRequestForProtocol(
			reqCtx, cfg, apiKey, testReq, requestedModel, clientProtocol, upstreamProtocol, selectedURL,
		)
	}
	if err != nil {
		result := map[string]any{
			"success":     false,
			"error":       err.Error(),
			"duration_ms": time.Since(start).Milliseconds(),
		}
		if isAutomaticProtocolTranslationFailure(cfg, err) {
			result["protocol_capability_missing"] = true
		}
		return result
	}
	defer func() { cancel() }()
	attemptReq.Model = requestPlan.actualModel
	ctx := req.Context()
	useNativeCodexWebsocket := cfg.Websockets && !requestPlan.xaiOAuth && testReq.Stream &&
		clientProtocol == string(protocol.Codex) && requestPlan.upstreamProtocol == string(protocol.Codex)
	if useNativeCodexWebsocket {
		prepareCodexWebsocketInputHeaders(req.Header, requestPlan.upstreamHeaders, cfg.HeaderRules())
		preparedBody, prepareErr := buildCodexWebsocketRequestBody(requestPlan.requestBody)
		if prepareErr != nil {
			if capacityRelease != nil {
				capacityRelease()
			}
			return map[string]any{
				"success":     false,
				"error":       prepareErr.Error(),
				"duration_ms": time.Since(start).Milliseconds(),
			}
		}
		websocketURL, websocketURLErr := codexWebsocketURL(requestPlan.fullURL)
		if websocketURLErr != nil {
			if capacityRelease != nil {
				capacityRelease()
			}
			return map[string]any{
				"success":     false,
				"error":       websocketURLErr.Error(),
				"duration_ms": time.Since(start).Milliseconds(),
			}
		}
		debugRequest := req.Clone(ctx)
		debugRequest.Method = "WEBSOCKET"
		debugRequest.URL, err = neturl.Parse(websocketURL)
		if err != nil {
			if capacityRelease != nil {
				capacityRelease()
			}
			return map[string]any{
				"success":     false,
				"error":       "解析 WebSocket URL 失败: " + err.Error(),
				"duration_ms": time.Since(start).Milliseconds(),
			}
		}
		requestPlan.fullURL = websocketURL
		requestPlan.requestBody = preparedBody
		requestPlan.debugCapture = s.captureDebugRequest(debugRequest, preparedBody)
		websocketSession = newCodexUpstreamWebsocketSession(
			s.bodyLimits.maxForPath("/v1/responses"),
			s.upstreamConnectionMaxAge,
			newCodexWebsocketFailureTracker(),
		)
		defer websocketSession.Close()
	}

	// 发送请求
	var resp *http.Response
	if useNativeCodexWebsocket {
		resp, err = s.doChannelTestCodexWebsocket(ctx, cfg, websocketSession, req, requestPlan.requestBody, capacityRelease)
	} else if capacityRelease != nil {
		resp, err = s.doReservedUpstreamRequest(cfg, req, capacityRelease, nil)
	} else if testReq.WaitForCapacity {
		resp, cancel, err = s.sendZAIChannelTest(reqCtx, cfg, testReq, requestPlan, req, cancel)
	} else {
		resp, err = s.doUpstreamRequest(cfg, req)
	}
	s.syncZAIChannelTestRequest(cfg, requestPlan, req, resp, testReq, err)
	if err != nil {
		if errors.Is(err, ErrChannelRPMExceeded) {
			result := channelRPMExceededTestResult(start, channelRPMRetryAfter(err))
			result["is_streaming"] = testReq.Stream
			return attachTestDebugData(requestPlan, nil, result)
		}
		if errors.Is(err, ErrChannelConcurrencyExceeded) {
			result := channelConcurrencyExceededTestResult(start, err)
			result["is_streaming"] = testReq.Stream
			return attachTestDebugData(requestPlan, nil, result)
		}
		errorMsg := "网络请求失败: " + err.Error()
		statusCode := 0
		if timeoutStatus, timeoutMsg, ok := s.describeChannelTestTimeoutError(start, testReq, requestPlan.timeout, err); ok {
			errorMsg = timeoutMsg
			statusCode = timeoutStatus
		}
		result := map[string]any{
			"success":     false,
			"error":       errorMsg,
			"duration_ms": time.Since(start).Milliseconds(),
		}
		if statusCode > 0 {
			result["status_code"] = statusCode
		}
		result["is_streaming"] = testReq.Stream
		annotateZAITrialTestError(result, testReq, err)
		return attachTestDebugData(requestPlan, nil, result)
	}
	s.persistDetectionCodexPassiveUsage(ctx, cfg, resp, gjson.GetBytes(requestPlan.requestBody, "model").String())
	s.persistDetectionAnthropicPassiveUsage(ctx, cfg, resp)
	defer func() { _ = resp.Body.Close() }()
	if isAnthropicClaudeCodeMessagesRequest(cfg, protocol.Protocol(requestPlan.upstreamProtocol), requestPlan.endpointPath) {
		if decodeErr := decodeAnthropicResponse(resp); decodeErr != nil {
			return attachTestDebugData(requestPlan, resp, map[string]any{
				"success": false, "error": "解码 Anthropic 测试响应失败: " + decodeErr.Error(),
				"duration_ms": time.Since(start).Milliseconds(), "status_code": resp.StatusCode,
				"is_streaming": testReq.Stream,
			})
		}
	}
	if requestPlan.debugCapture != nil {
		if testReq.ImageGeneration != nil {
			// 图片成功响应通常携带数 MiB base64。调试日志保留响应元数据，
			// 但不能把整张图片再复制进 SQLite。
			requestPlan.debugCapture.captureResponseMeta(resp)
		} else {
			requestPlan.debugCapture.wrapResponseBody(resp)
		}
	}

	if requestPlan.openCodeFree && !testReq.Stream && resp.StatusCode >= 200 && resp.StatusCode < 300 && responseIsSSE(resp, true) {
		collectedResult := map[string]any{"is_streaming": false}
		body, parser, collectErr := collectOpenCodeCompletion(ctx, resp.Body, protocol.Protocol(requestPlan.upstreamProtocol), func(parser *sseUsageParser) {
			if testStreamParserHasFirstContent(parser) {
				markTestFirstStreamContent(requestPlan, collectedResult, start)
			}
		})
		if collectErr != nil {
			// Same classification as the proxy: an upstream SSE error keeps its
			// own status; any other cut-short collection is an incomplete stream.
			collectedResult["success"], collectedResult["status_code"], collectedResult["error"] = false, util.StatusStreamIncomplete, collectErr.Error()
			populateTestNormalizedUsageAndCost(collectedResult, testReq, requestPlan.requestedServiceTier(), parser)
			if streamError := parser.GetLastError(); streamError != nil {
				collectedResult["status_code"] = classifySSEErrorStatus(streamError)
				var event map[string]any
				if sonic.Unmarshal(streamError, &event) == nil {
					if message, raw, matched := extractSSEErrorMessage(event); matched {
						collectedResult["error"], collectedResult["api_error"] = message, raw
					}
				}
			}
			if status, message, ok := s.describeChannelTestTimeoutError(start, testReq, requestPlan.timeout, collectErr); ok {
				collectedResult["status_code"], collectedResult["error"] = status, message
			}
			return attachTestDebugData(requestPlan, resp, collectedResult)
		}
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.Header.Set("Content-Type", "application/json")
		resp.Header.Del("Content-Length")
		resp.Header.Del("Content-Encoding")
		resp.ContentLength = int64(len(body))
	}
	// 判断是否为SSE响应，以及是否请求了流式
	contentType := resp.Header.Get("Content-Type")
	isEventStream := responseIsSSE(resp, requestPlan.upstreamStreaming)
	if requestPlan.codeBuddyOAuth && resp.StatusCode >= 200 && resp.StatusCode < 300 && !isEventStream {
		return attachTestDebugData(requestPlan, resp, map[string]any{
			"success": false, "status_code": http.StatusBadGateway,
			"error": "CodeBuddy requires an SSE completion", "is_streaming": testReq.Stream,
		})
	}
	wrapCodexSSEResponseBody(resp, protocol.Protocol(requestPlan.upstreamProtocol), isEventStream)
	if requestPlan.xaiOAuth {
		prepareXAIResponsesResponse(resp, requestPlan.upstreamStreaming || isEventStream, requestPlan.xaiTools.declaresXSearch())
		prepareXAIResponsesToolsResponse(resp, requestPlan.xaiTools, requestPlan.upstreamStreaming || isEventStream)
	}
	prepareOpenCodeResponsesResponse(resp, requestPlan.openCodeResponses, requestPlan.upstreamStreaming)

	// 通用结果初始化
	result = map[string]any{
		"success":      resp.StatusCode >= 200 && resp.StatusCode < 300,
		"status_code":  resp.StatusCode,
		"is_streaming": testReq.Stream,
	}
	if useNativeCodexWebsocket {
		result["transport"] = "websocket"
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			result["websocket_handshake_status"] = http.StatusSwitchingProtocols
		}
	}

	// 始终返回上游请求原始数据，便于调试排查（不依赖 debug_log_enabled）
	result["upstream_request_url"] = requestPlan.fullURL
	result["upstream_request_headers"] = maskSensitiveHeaderMap(flattenHeader(req.Header))
	result["upstream_request_body"] = string(requestPlan.requestBody)
	if effort := testRequestThinkingEffort(testReq, requestPlan); effort != "" {
		result["thinking_effort"] = effort
	}

	// 附带响应头与类型，便于排查（不含请求头以避免泄露）
	if len(resp.Header) > 0 {
		result["response_headers"] = flattenHeader(resp.Header)
	}
	if contentType != "" {
		result["content_type"] = contentType
	}

	if isEventStream {
		if cfg.UsesAccioOAuth() && !testReq.Stream {
			var rawUpstream bytes.Buffer
			body, parser, collectErr := collectChatCompletion(ctx, io.TeeReader(resp.Body, &rawUpstream), func(parser *sseUsageParser) {
				if testStreamParserHasFirstContent(parser) {
					markTestFirstStreamContent(requestPlan, result, start)
				}
			}, nil, "Accio")
			if collectErr != nil {
				result["duration_ms"] = time.Since(start).Milliseconds()
				result["upstream_response_body"] = rawUpstream.String()
				if len(parser.GetLastError()) > 0 {
					return attachTestDebugData(requestPlan, resp, parseTestStreamResponseBytes(rawUpstream.Bytes(), requestPlan.upstreamProtocol, resp.StatusCode, result, testReq, requestPlan.requestedServiceTier()))
				}
				result["success"], result["error"] = false, collectErr.Error()
				return attachTestDebugData(requestPlan, resp, result)
			}
			return attachTestDebugData(requestPlan, resp, s.parseTestNonStreamResponse(ctx, requestPlan, testReq, resp, "application/json", start, body, result))
		}
		if cfg.UsesQoderOAuth() && !testReq.Stream {
			body, _, collectErr := collectChatCompletion(ctx, resp.Body, func(parser *sseUsageParser) {
				if testStreamParserHasFirstContent(parser) {
					markTestFirstStreamContent(requestPlan, result, start)
				}
			}, nil, "Qoder")
			if collectErr != nil {
				result["success"], result["error"] = false, collectErr.Error()
				return attachTestDebugData(requestPlan, resp, result)
			}
			return attachTestDebugData(requestPlan, resp, s.parseTestNonStreamResponse(ctx, requestPlan, testReq, resp, "application/json", start, body, result))
		}
		if cfg.UsesCodeBuddyOAuth() && !testReq.Stream {
			body, _, collectErr := collectCodeBuddyCompletion(ctx, resp.Body, func(parser *sseUsageParser) {
				if testStreamParserHasFirstContent(parser) {
					markTestFirstStreamContent(requestPlan, result, start)
				}
			})
			if collectErr != nil {
				result["success"], result["error"] = false, collectErr.Error()
				return attachTestDebugData(requestPlan, resp, result)
			}
			return attachTestDebugData(requestPlan, resp, s.parseTestNonStreamResponse(ctx, requestPlan, testReq, resp, "application/json", start, body, result))
		}
		if requestPlan.clientProtocol != requestPlan.upstreamProtocol || requestPlan.antigravityOAuth || requestPlan.codeBuddyOAuth {
			return attachTestDebugData(requestPlan, resp, s.parseTestTranslatedSSEResponse(ctx, requestPlan, testReq, resp, start, result))
		}
		return attachTestDebugData(requestPlan, resp, s.parseTestNativeSSEResponse(ctx, requestPlan, testReq, resp, contentType, start, result))
	}

	// 非流式或非SSE响应：按原逻辑读取完整响应（即便前端请求了流式，但上游未返回SSE，也按普通响应处理，确保能展示完整错误体）
	var respBody []byte
	if testReq.ImageGeneration != nil {
		respBody, err = readLimitedImageGenerationResponse(resp.Body, s.bodyLimits.maxForPath(imageGenerationPath))
	} else {
		respBody, err = io.ReadAll(resp.Body)
	}
	if err != nil {
		errorMsg := err.Error()
		if !strings.HasPrefix(errorMsg, "读取响应失败:") {
			errorMsg = "读取响应失败: " + errorMsg
		}
		statusCode := resp.StatusCode
		if timeoutStatus, timeoutMsg, ok := s.describeChannelTestTimeoutError(start, testReq, requestPlan.timeout, err); ok {
			errorMsg = timeoutMsg
			statusCode = timeoutStatus
		}
		failureResult := map[string]any{
			"success":      false,
			"error":        errorMsg,
			"duration_ms":  time.Since(start).Milliseconds(),
			"status_code":  statusCode,
			"is_streaming": testReq.Stream,
		}
		if testReq.ImageGeneration != nil {
			captureImageGenerationFailureDebug(requestPlan, failureResult, respBody, nil)
		}
		annotateZAITrialTestError(failureResult, testReq, err)
		return attachTestDebugData(requestPlan, resp, failureResult)
	}
	return attachTestDebugData(requestPlan, resp, s.parseTestNonStreamResponse(ctx, requestPlan, testReq, resp, contentType, start, respBody, result))
}

/**
 * @brief 通过原生 WebSocket 发送渠道测试并交付响应。
 * @param ctx 渠道测试上下文。
 * @param cfg 待测渠道。
 * @param session 本次测试使用的连接会话。
 * @param req 待发送的 Responses 请求。
 * @param body 待发送的请求正文。
 * @param capacityRelease 已获取并发配额的归还函数；为空时在发送时获取配额。
 * @return 上游响应，发送失败时可能为空。
 * @return 获取配额、握手或发送失败时返回错误。
 * @note 响应正文由调用方关闭以归还并发配额。
 */
func (s *Server) doChannelTestCodexWebsocket(
	ctx context.Context,
	cfg *model.Config,
	session *codexUpstreamWebsocketSession,
	req *http.Request,
	body []byte,
	capacityRelease func(),
) (*http.Response, error) {
	usage := new(codexWebsocketUsageEffort)
	if capacityRelease == nil {
		resp, _, _, err := s.doCodexWebsocketRequest(
			ctx, cfg, session, req, body, nil, nil, req.URL.String(), usage,
		)
		return resp, err
	}

	resp, _, _, err := session.roundTrip(
		ctx,
		cfg,
		s.codexWebsocketDialer(cfg),
		req,
		body,
		nil,
		nil,
		s.skipTLSVerify,
		s.codexWebsocketTimeouts(),
		req.URL.String(),
		usage,
		func(headers http.Header) {
			if len(headers) == 0 {
				return
			}
			s.persistCodexPassiveUsage(ctx, cfg, &http.Response{
				StatusCode: http.StatusOK,
				Header:     headers,
			}, gjson.GetBytes(body, "model").String())
		},
	)
	if err != nil || resp == nil || resp.Body == nil {
		capacityRelease()
		return resp, err
	}
	resp.Body = &releaseOnCloseReadCloser{ReadCloser: resp.Body, release: capacityRelease}
	return resp, nil
}

/**
 * @brief 解析管理测试非流式响应，识别 Antigravity 业务错误和 Gemini 零输出异常。
 * @param ctx 测试请求上下文。
 * @param requestPlan 已确定客户端、上游协议和提供商的请求计划。
 * @param testReq 测试模型、计费和图片选项。
 * @param resp 上游 HTTP 响应。
 * @param contentType 上游响应内容类型。
 * @param start 本次测试开始时间。
 * @param bodyBytes 完整上游响应体。
 * @param result 待写入的测试结果。
 * @return 含成功状态、响应或错误诊断的原结果映射。
 */
func (s *Server) parseTestNonStreamResponse(
	ctx context.Context,
	requestPlan *channelTestRequestPlan,
	testReq *testutil.TestChannelRequest,
	resp *http.Response,
	contentType string,
	start time.Time,
	bodyBytes []byte,
	result map[string]any,
) map[string]any {
	var translatedImageBody []byte
	if testReq.ImageGeneration != nil {
		defer func() {
			captureImageGenerationFailureDebug(requestPlan, result, bodyBytes, translatedImageBody)
		}()
	}
	result["duration_ms"] = time.Since(start).Milliseconds()

	statusCode := resp.StatusCode
	if requestPlan.antigravityOAuth && statusCode >= 200 && statusCode < 300 {
		if status := antigravityInBandHTTPStatus(bodyBytes); status != 0 {
			statusCode = status
			result["success"] = false
			result["status_code"] = status
			result["upstream_status_code"] = resp.StatusCode
		}
	}
	if statusCode >= 200 && statusCode < 300 {
		parseBody := bodyBytes
		upstreamBody := bodyBytes
		translatedRequestBody := requestPlan.requestBody
		if requestPlan.antigravityOAuth && len(bodyBytes) > 0 {
			var unwrapErr error
			upstreamBody, unwrapErr = unwrapAntigravityResponse(bodyBytes)
			if unwrapErr != nil {
				result["success"] = false
				result["error"] = "解包 Antigravity 测试响应失败: " + unwrapErr.Error()
				result["raw_response"] = string(bodyBytes)
				return result
			}
			translatedRequestBody, unwrapErr = unwrapAntigravityRequest(requestPlan.requestBody)
			if unwrapErr != nil {
				result["success"] = false
				result["error"] = "解包 Antigravity 测试请求失败: " + unwrapErr.Error()
				return result
			}
			parseBody = upstreamBody
		}
		if requestPlan.upstreamProtocol == util.ProtocolGemini {
			if errorBody := geminiNonStreamResponseErrorBody(upstreamBody, requestPlan.antigravityOAuth); len(errorBody) > 0 {
				result["success"] = false
				result["upstream_status_code"] = resp.StatusCode
				result["status_code"] = http.StatusBadGateway
				result["error"] = gjson.GetBytes(errorBody, "error.message").String()
				result["raw_response"] = string(errorBody)
				result["upstream_response_body"] = string(bodyBytes)
				return result
			}
		}
		if (requestPlan.clientProtocol != requestPlan.upstreamProtocol || requestPlan.antigravityOAuth) && len(bodyBytes) > 0 {
			translatedBody, translateErr := s.protocolRegistry.TranslateResponseNonStream(
				requestPlan.anthropicTranslation.apply(ctx),
				protocol.Protocol(requestPlan.upstreamProtocol),
				protocol.Protocol(requestPlan.clientProtocol),
				testReq.Model,
				requestPlan.clientBody,
				translatedRequestBody,
				upstreamBody,
			)
			if translateErr != nil {
				result["success"] = false
				result["error"] = "转换测试响应失败: " + translateErr.Error()
				result["raw_response"] = string(bodyBytes)
				return result
			}
			parseBody = translatedBody
			translatedImageBody = translatedBody
			translatedHeader := resp.Header.Clone()
			translatedHeader.Set("Content-Type", "application/json")
			translatedHeader.Del("Content-Encoding")
			requestPlan.debugCapture.captureTranslatedResponseMeta(resp.StatusCode, translatedHeader)
			if testReq.ImageGeneration == nil {
				requestPlan.debugCapture.captureTranslatedResponse(translatedBody)
			}
		}

		parsed := requestPlan.clientTester.Parse(resp.StatusCode, parseBody)
		maps.Copy(result, parsed)

		if success, ok := result["success"].(bool); !ok || success {
			if _, ok := result["api_response"]; !ok {
				result["success"] = false
				result["error"] = summarizeUnexpectedTestResponse(contentType, bodyBytes)
				if _, hasRaw := result["raw_response"]; !hasRaw {
					result["raw_response"] = string(bodyBytes)
				}
				delete(result, "message")
				return result
			}
		}

		usageParser := newJSONUsageParser(requestPlan.upstreamProtocol)
		_ = usageParser.Feed(upstreamBody)
		populateTestNormalizedUsageAndCost(result, testReq, requestPlan.requestedServiceTier(), usageParser)

		result["upstream_response_body"] = string(bodyBytes)

		if success, ok := result["success"].(bool); !ok || success {
			result["message"] = "API测试成功"
		}
		return result
	}

	var errorMsg string
	var apiError map[string]any
	if err := sonic.Unmarshal(bodyBytes, &apiError); err == nil {
		errorMsg = extractTestAPIErrorMessage(apiError)
		result["api_error"] = apiError
	} else {
		result["raw_response"] = string(bodyBytes)
	}
	if errorMsg == "" {
		if statusCode != resp.StatusCode {
			errorMsg = fmt.Sprintf("API返回错误状态: %d %s", statusCode, http.StatusText(statusCode))
		} else {
			errorMsg = "API返回错误状态: " + resp.Status
		}
	}
	result["error"] = errorMsg
	result["upstream_response_body"] = string(bodyBytes)
	return result
}

func captureImageGenerationFailureDebug(
	requestPlan *channelTestRequestPlan,
	result map[string]any,
	upstreamBody, translatedBody []byte,
) {
	if requestPlan == nil || requestPlan.debugCapture == nil || result == nil {
		return
	}
	if success, _ := result["success"].(bool); success {
		return
	}
	if len(upstreamBody) > 0 && requestPlan.debugCapture.respBuf != nil {
		_, _ = requestPlan.debugCapture.respBuf.Write([]byte(imageGenerationDiagnosticBody(upstreamBody)))
	}
	if len(translatedBody) > 0 {
		requestPlan.debugCapture.captureTranslatedResponse([]byte(imageGenerationDiagnosticBody(translatedBody)))
	}
}

/**
 * @brief 按指定渠道和目标地址构造与代理共享身份规则的测试请求。
 * @param ctx 测试上下文。
 * @param cfg 待测渠道配置。
 * @param apiKey 测试所用凭证。
 * @param testReq 测试输入。
 * @param requestedModel 原始模型名。
 * @param clientProtocol 客户端协议。
 * @param upstreamProtocol 目标上游协议。
 * @param selectedURL 已选择的上游地址。
 * @return 仅含选定地址的渠道副本，失败时为 nil。
 * @return 准备发送的测试请求，失败时为 nil。
 * @return 构造、转换或签名失败时返回错误，成功时为 nil。
 */
func (s *Server) buildTestUpstreamRequestPlan(
	ctx context.Context,
	cfg *model.Config,
	apiKey string,
	testReq *testutil.TestChannelRequest,
	requestedModel string,
	clientProtocol, upstreamProtocol, selectedURL string,
) (*model.Config, *channelTestRequestPlan, error) {
	cfgForBuild := cfg.Clone()
	cfgForBuild.URLs = model.ChannelURLs{{
		URL:   model.StripExactUpstreamURLMarker(selectedURL),
		Exact: model.HasExactUpstreamURLMarker(selectedURL),
	}}

	requestPlan, err := s.buildChannelTestRequestPlan(cfgForBuild, apiKey, testReq, requestedModel, clientProtocol, upstreamProtocol)
	if err != nil {
		return nil, nil, fmt.Errorf("构造测试请求失败: %w", err)
	}
	requestPath := downstreamEndpointPath(requestPlan.fullURL, selectedURL)
	upstreamProtocolValue := protocol.Protocol(requestPlan.upstreamProtocol)
	if cfgForBuild.UsesZAIOAuth() && upstreamProtocolValue == protocol.Anthropic {
		// 管理测试已选定 Messages 协议，自定义完整 URL 只决定传输地址。
		requestPath = buildAnthropicMessagesPath()
	}
	if isAnthropicClaudeCodeMessagesRequest(cfgForBuild, upstreamProtocolValue, requestPath) && !isOpenCodeAPIKeyEndpoint(cfgForBuild, selectedURL) {
		// name.txt 的轻量请求结构用于正常问答；不注入主循环 billing/system/cache，
		// 指纹与账号身份仍由共享 wire 层生成，避免模板硬编码版本与身份。
		requestPlan.requestBody = injectClaudeCodeFallbackTools(requestPlan.requestBody)
		requestPlan.requestBody, err = injectAnthropicClaudeCodeMetadata(
			requestPlan.requestBody, cfgForBuild, requestPlan.apiKey, requestPlan.headers)
		if err != nil {
			return nil, nil, fmt.Errorf("构造 Anthropic 测试身份失败: %w", err)
		}
		applyAnthropicClaudeCodeHeaders(&http.Request{Header: requestPlan.headers},
			anthropicClaudeCodeMimicBetas(requestPlan.requestBody, cfgForBuild.UsesAnthropicOAuth()),
			anthropicSessionIDFromBody(requestPlan.requestBody), anthropicCLIVersion)
		requestPlan.anthropicTestBody = requestPlan.requestBody
	}
	for key, value := range testReq.Headers {
		requestPlan.headers.Set(key, value)
	}

	xaiResponsesRequest := isXAIOAuthResponsesRequest(cfgForBuild, upstreamProtocolValue, requestPath)
	if xaiResponsesRequest {
		requestPlan.fullURL = buildXAIResponsesURL(selectedURL, "")
		requestPath = downstreamEndpointPath(requestPlan.fullURL, selectedURL)
	}
	if isAnthropicClaudeCodeMessagesRequest(cfgForBuild, upstreamProtocolValue, requestPath) && !isOpenCodeAPIKeyEndpoint(cfgForBuild, selectedURL) {
		requestPlan.fullURL = buildAnthropicClaudeCodeURL(selectedURL, requestPath, "")
	}
	vertexWire := usesVertexWire(cfgForBuild, upstreamProtocolValue, selectedURL)
	if vertexWire && !model.HasExactUpstreamURLMarker(selectedURL) {
		testerURL, parseErr := neturl.Parse(requestPlan.fullURL)
		if parseErr != nil {
			return nil, nil, fmt.Errorf("parse test upstream URL: %w", parseErr)
		}
		requestPlan.fullURL = buildVertexPublisherURL(selectedURL, requestPath, testerURL.RawQuery, true)
	}
	if upstreamProtocolValue == protocol.Gemini && isOpenCodeAPIKeyEndpoint(cfgForBuild, selectedURL) && !model.HasExactUpstreamURLMarker(selectedURL) {
		testerURL, parseErr := neturl.Parse(requestPlan.fullURL)
		if parseErr != nil {
			return nil, nil, fmt.Errorf("parse test upstream URL: %w", parseErr)
		}
		free := isOpenCodeFreeRequest(cfgForBuild, selectedURL, upstreamProtocolValue, requestPath, testReq.Model)
		requestPlan.fullURL = openCodeGeminiURL(selectedURL, requestPath, testerURL.RawQuery, true, free)
		requestPath = downstreamEndpointPath(requestPlan.fullURL, selectedURL)
	}
	requestedStreaming := isStreamingRequest(requestPath, requestPlan.requestBody)
	// 与代理链路一致：Anthropic CCH 签名按上游 origin 分流，最终化前必须先有 URL。
	parsedTestURL, err := neturl.Parse(requestPlan.fullURL)
	if err != nil {
		return nil, nil, fmt.Errorf("parse test upstream URL: %w", err)
	}
	callerBody := requestPlan.clientBody
	if len(requestPlan.anthropicTestBody) > 0 {
		callerBody = requestPlan.anthropicTestBody
	}
	if len(callerBody) == 0 {
		callerBody = requestPlan.requestBody
	}
	callerProtocol := protocol.Protocol(requestPlan.clientProtocol)
	if len(requestPlan.anthropicTestBody) > 0 {
		callerProtocol = protocol.Anthropic
	}
	callerWire := classifyAnthropicRequestCallerWire(
		callerBody, requestPlan.headers, upstreamProtocolValue, requestPath, callerProtocol == protocol.Anthropic)
	if cfgForBuild.UsesAnthropicOAuth() {
		fingerprintSource := http.Header(nil)
		if callerWire.nativeClaudeCode && len(requestPlan.anthropicTestBody) == 0 {
			fingerprintSource = requestPlan.headers
		}
		requestPlan.anthropicOAuthFingerprint = s.getAnthropicOAuthFingerprint(ctx, cfgForBuild, fingerprintSource)
	}
	var generatedThinkingBudget int64
	if requestPlan.anthropicThinkingLevel != "" {
		generatedThinkingBudget = gjson.GetBytes(requestPlan.requestBody, "thinking.budget_tokens").Int()
	}
	if upstreamProtocolValue == protocol.OpenAI && cfgForBuild.GetAuthType() == model.AuthTypeAPIKey &&
		!isOpenCodeAPIKeyEndpoint(cfgForBuild, selectedURL) {
		requestPlan.requestBody = adaptChatTestThinkingOff(requestPlan.requestBody, requestPlan.actualModel, parsedTestURL.Hostname())
	}
	requestPlan.requestBody, _, err = s.prepareTranslatedUpstreamBody(
		cfgForBuild, upstreamProtocolValue, requestPath, requestPlan.actualModel, requestPlan.requestBody, callerBody,
		requestPlan.apiKey, requestPlan.headers, false, parsedTestURL,
		false, callerProtocol,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("finalize test request body: %w", err)
	}
	if isAnthropicMessagesRequest(upstreamProtocolValue, requestPath) {
		requestPlan.requestBody, err = finalizeAnthropicManualThinkingLevel(requestPlan.requestBody, generatedThinkingBudget, requestPlan.anthropicThinkingLevel, testReq.Model)
		if err != nil {
			return nil, nil, fmt.Errorf("finalize test request body: %w", err)
		}
	}
	if vertexWire {
		requestPlan.requestBody = prepareVertexRequestBody(requestPlan.requestBody, callerProtocol)
	} else if upstreamProtocolValue == protocol.Gemini && !cfgForBuild.UsesAntigravityOAuth() && isGeminiAPIURL(parsedTestURL) {
		requestPlan.requestBody = cliproxysignature.SanitizeVertexSignaturesForNonVertex(requestPlan.requestBody, "contents")
	}
	if cfgForBuild.UsesAnthropicOAuth() &&
		(isAnthropicMessagesRequest(upstreamProtocolValue, requestPath) || isAnthropicCountTokensRequest(upstreamProtocolValue, requestPath)) {
		identityHeaders := requestPlan.headers
		if requestPlan.anthropicOAuthFingerprint != nil {
			identityHeaders = cloneHeaders(requestPlan.headers)
			identityHeaders.Set("User-Agent", requestPlan.anthropicOAuthFingerprint.UserAgent)
		}
		requestPlan.requestBody, requestPlan.anthropicMappedSessionID, err = rebaseAnthropicNativeOAuthIdentity(
			requestPlan.requestBody, callerBody, cfgForBuild, callerWire, identityHeaders)
		if err != nil {
			return nil, nil, fmt.Errorf("rebase test request identity: %w", err)
		}
		if requestPlan.anthropicOAuthFingerprint != nil {
			requestPlan.requestBody = syncAnthropicOAuthBillingIdentity(
				requestPlan.requestBody, requestPlan.anthropicOAuthFingerprint.UserAgent, requestPlan.headers, callerWire.nativeClaudeCode, parsedTestURL)
		}
	}
	requestPlan.requestBody, requestPlan.openCodeResponses = prepareOpenCodeResponsesRequest(
		parsedTestURL, upstreamProtocolValue, requestPath, requestPlan.requestBody, nil,
	)
	// ZAI 选择套餐后才签名最终付费正文。
	if !isZAICodingPlanRequest(cfgForBuild, upstreamProtocolValue, requestPath) {
		requestPlan.requestBody, err = refreshAnthropicCallerCCH(requestPlan.requestBody, callerBody, callerWire)
		if err != nil {
			return nil, nil, fmt.Errorf("refresh test request CCH: %w", err)
		}
	}
	if xaiResponsesRequest {
		requestPlan.xaiConversationID = testReq.ResolveSessionID()
		requestPlan.requestBody, requestPlan.xaiTools, err = prepareXAIResponsesToolsRequest(requestPlan.requestBody, nil)
		if err != nil {
			return nil, nil, fmt.Errorf("adapt xAI test tools: %w", err)
		}
		requestPlan.requestBody, err = finalizeXAIResponsesBody(
			requestPlan.requestBody,
			testReq.Model,
			requestPlan.xaiConversationID,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("finalize xAI test request body: %w", err)
		}
		requestPlan.xaiOAuth = true
		requestPlan.upstreamStreaming = true
	} else if cfgForBuild.UsesAntigravityOAuth() {
		requestPlan.upstreamStreaming = requestedStreaming
		requestPlan.fullURL, err = antigravityUpstreamURL(selectedURL, requestedStreaming)
		if err != nil {
			return nil, nil, err
		}
	} else {
		requestPlan.upstreamStreaming = isStreamingRequest(requestPath, requestPlan.requestBody)
	}
	if upstreamProtocolValue == protocol.Codex && !requestPlan.xaiOAuth {
		sessionID := testReq.ResolveSessionID()
		requestPlan.requestBody = injectCodexPromptCacheKey(requestPlan.requestBody, sessionID)
	}
	requestPlan.endpointPath = requestPath
	requestPlan.codeBuddyOAuth = cfgForBuild.UsesCodeBuddyOAuth()
	// Same model source as prepareTranslatedUpstreamBody, so body shaping and transport agree.
	requestPlan.openCodeFree = isOpenCodeFreeRequest(cfgForBuild, requestPlan.fullURL, upstreamProtocolValue, requestPath, testReq.Model)
	return cfgForBuild, requestPlan, nil
}

/**
 * @brief 按测试计划构造含提供商认证与超时控制的出站请求。
 * @param reqCtx 测试请求的父取消上下文。
 * @param cfgForBuild 用于认证和代理请求构造的运行时配置。
 * @param testReq 测试协议、流式模式及业务参数。
 * @param requestPlan 已生成 URL 和请求体的测试计划，将记录超时与调试状态。
 * @return 返回请求、必须调用的取消函数和错误；构造失败时已取消内部超时。
 * @note 更新测试计划的超时和调试记录；Loomy 复用正式请求的认证头规则。
 */
func (s *Server) newTestUpstreamRequest(
	reqCtx context.Context,
	cfgForBuild *model.Config,
	testReq *testutil.TestChannelRequest,
	requestPlan *channelTestRequestPlan,
) (*http.Request, context.CancelFunc, error) {
	started := time.Now()
	ctx, timeout := s.newChannelTestTimeoutContextWithTimeouts(reqCtx, testReq.Stream || cfgForBuild.UsesCodeBuddyOAuth() || cfgForBuild.UsesQoderOAuth() || cfgForBuild.UsesAccioOAuth() || requestPlan.openCodeFree, s.resolveProtocolTimeouts(protocol.TransformPlan{
		UpstreamProtocol: protocol.Protocol(requestPlan.upstreamProtocol),
	}))
	requestPlan.timeout = timeout
	req, err := s.buildTestUpstreamHTTPRequest(ctx, cfgForBuild, testReq, requestPlan)
	if err != nil {
		timeout.cancelAll()
		return nil, nil, err
	}
	if state := zaiState(req); state != nil && testReq.Stream {
		// 手动与定时流式检测共用原 timer，重试不得越过首内容或总超时。
		state.retryDeadline = zaiRetryDeadline(ctx, started, timeout.firstByteTimeout, timeout.streamTimeout)
	}
	return req, timeout.cancelAll, nil
}

/**
 * @brief 按测试计划构造完整出站请求，容量等待调用者可在发送前另行启动协议超时。
 * @param ctx 请求上下文，不在此处增加超时。
 * @param cfgForBuild 用于认证及请求头规则的运行时配置。
 * @param testReq 测试协议、流式模式及业务参数。
 * @param requestPlan 已生成的测试计划，将记录最终请求体及调试状态。
 * @return 可直接发送或交给套餐选择的请求。
 * @return URL、认证头或请求体最终化失败时返回错误。
 * @note 修改 requestPlan 的请求体、请求头及调试记录。
 */
func (s *Server) buildTestUpstreamHTTPRequest(ctx context.Context, cfgForBuild *model.Config, testReq *testutil.TestChannelRequest, requestPlan *channelTestRequestPlan) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", requestPlan.fullURL, bytes.NewReader(requestPlan.requestBody))
	if err != nil {
		return nil, fmt.Errorf("创建HTTP请求失败: %w", err)
	}

	sourceHeaders := cloneHeaders(requestPlan.headers)
	requestPlan.upstreamHeaders = sourceHeaders
	callerBody := requestPlan.clientBody
	if len(requestPlan.anthropicTestBody) > 0 {
		callerBody = requestPlan.anthropicTestBody
	}
	if len(callerBody) == 0 {
		callerBody = requestPlan.requestBody
	}
	requestProtocol := protocol.Protocol(requestPlan.upstreamProtocol)
	callerWire := classifyAnthropicRequestCallerWire(callerBody, sourceHeaders, requestProtocol,
		requestPlan.endpointPath, requestPlan.clientProtocol == string(protocol.Anthropic))
	callerOwnsAnthropicWire := callerWire.ownsWire()
	if requestProtocol == protocol.Codex {
		copyCodexHTTPHeaders(req.Header, sourceHeaders)
	} else {
		for k, vs := range sourceHeaders {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
	}
	applyHeaderRules(req.Header, cfgForBuild.HeaderRules())
	wireRebuilt := false
	oauthFingerprint := requestPlan.anthropicOAuthFingerprint
	if cfgForBuild.UsesLoomySession() {
		injectLoomyHeaders(req, cfgForBuild, requestPlan.apiKey)
		wireRebuilt = true
	} else if cfgForBuild.UsesCodeBuddyOAuth() {
		if err := injectCodeBuddyHeaders(req, cfgForBuild, requestPlan.apiKey); err != nil {
			return nil, err
		}
		requestPlan.fullURL = req.URL.String()
		wireRebuilt = true
	} else if cfgForBuild.UsesVertexOAuth() {
		injectVertexAuthHeaders(req, requestPlan.apiKey)
	} else if requestPlan.xaiOAuth {
		injectXAIResponsesHeaders(req, requestPlan.apiKey, requestPlan.xaiConversationID)
	} else if requestProtocol == protocol.Codex {
		if cfgForBuild.UsesCodexOAuth() {
			req.Header.Set("User-Agent", codexUserAgent)
			req.Header.Set("Version", codexVersion)
		}
		injectCodexHeaders(req, cfgForBuild, requestPlan.apiKey, requestPlan.requestBody, requestPlan.upstreamStreaming)
	} else if cfgForBuild.UsesAntigravityOAuth() {
		// injectAntigravityOAuthHeaders 整体替换 req.Header，同样属于重建路径。
		injectAntigravityOAuthHeaders(req, cfgForBuild)
		wireRebuilt = true
	} else if isAnthropicCountTokensRequest(requestProtocol, requestPlan.endpointPath) {
		injectAnthropicCountTokensHeadersWithFingerprint(req, cfgForBuild, requestPlan.apiKey,
			requestPlan.requestBody, callerOwnsAnthropicWire, oauthFingerprint, sourceHeaders)
		wireRebuilt = true
	} else if isAnthropicOAuthMessagesRequest(cfgForBuild, requestProtocol, requestPlan.endpointPath) {
		injectAnthropicOAuthHeadersWithFingerprint(req, requestPlan.apiKey, requestPlan.requestBody,
			callerOwnsAnthropicWire, oauthFingerprint, sourceHeaders)
		if len(requestPlan.anthropicTestBody) == 0 {
			applyAnthropicFirstPartyMessagesProfile(req, requestPlan.requestBody, sourceHeaders, callerWire)
		}
		wireRebuilt = true
	} else if isZAICodingPlanRequest(cfgForBuild, requestProtocol, requestPlan.endpointPath) {
		captureZAISources(req, requestPlan.apiKey, sourceHeaders, callerBody, callerWire)
		// 最终头在套餐选择后重建，管理压缩约定也必须随之延后恢复。
		zaiState(req).adminTest = true
	} else if isAnthropicClaudeCodeMessagesRequest(cfgForBuild, requestProtocol, requestPlan.endpointPath) && !isOpenCodeAPIKeyEndpoint(cfgForBuild, req.URL.String()) {
		injectAnthropicAPIKeyHeaders(req, cfgForBuild, requestPlan.apiKey, requestPlan.requestBody,
			callerOwnsAnthropicWire, sourceHeaders)
		if len(requestPlan.anthropicTestBody) == 0 {
			applyAnthropicFirstPartyMessagesProfile(req, requestPlan.requestBody, sourceHeaders, callerWire)
		}
		wireRebuilt = true
	}
	if requestPlan.anthropicMappedSessionID != "" &&
		anthropicHeaderValue(sourceHeaders, "X-Claude-Code-Session-Id") != "" &&
		anthropicSessionIDFromBody(requestPlan.requestBody) == requestPlan.anthropicMappedSessionID {
		setRawHeader(req.Header, "X-Claude-Code-Session-Id", requestPlan.anthropicMappedSessionID)
	}
	if isAnthropicCountTokensRequest(requestProtocol, requestPlan.endpointPath) && isOfficialAnthropicURL(req.URL) {
		req.Header.Del("X-Claude-Code-Session-Id")
	}
	// 指纹路径重建请求头后，恢复本次软件组合与账号固定平台。
	if wireRebuilt {
		applyHeaderRules(req.Header, cfgForBuild.HeaderRules())
		if cfgForBuild.UsesAnthropicOAuth() {
			applyAnthropicOAuthFingerprint(req, oauthFingerprint)
		} else if cfgForBuild.UsesAntigravityOAuth() {
			stripAntigravityLocalProjectHeader(req.Header)
		}
	}
	// anyrouter 渠道：确保 anthropic-beta 包含 context-1m，与代理链路步骤 6.2 对齐。
	if requestProtocol == protocol.Anthropic && isAnyrouterChannel(cfgForBuild) {
		injectAnthropicBetaFlag(req, "context-1m-2025-08-07")
	}
	if isOpenCodeAPIKeyEndpoint(cfgForBuild, req.URL.String()) {
		executionIdentity := ""
		if testReq != nil {
			executionIdentity = testReq.ResolveSessionID()
		}
		injectOpenCodeHeaders(req, cfgForBuild, requestProtocol, requestPlan.apiKey, sourceHeaders, executionIdentity)
	}
	if isAnthropicClaudeCodeMessagesRequest(cfgForBuild, requestProtocol, requestPlan.endpointPath) ||
		isAnthropicCountTokensRequest(requestProtocol, requestPlan.endpointPath) {
		requestPlan.requestBody, err = applyFinalAnthropicBetaBodyPolicy(req, requestPlan.requestBody)
		if err != nil {
			return nil, err
		}
	}
	// Anthropic 与代理链路共用显式响应解压，保留 provider 的压缩协商头。
	if !isAnthropicClaudeCodeMessagesRequest(cfgForBuild, requestProtocol, requestPlan.endpointPath) {
		setAdminTestAcceptEncoding(cfgForBuild, req)
	}
	requestPlan.debugCapture = s.captureDebugRequest(req, requestPlan.requestBody)
	if requestPlan.clientProtocol != requestPlan.upstreamProtocol || cfgForBuild.UsesAccioOAuth() {
		originalHeaders := cloneHeaders(requestPlan.clientHeaders)
		for key, value := range testReq.Headers {
			originalHeaders.Set(key, value)
		}
		if cfgForBuild.UsesAccioOAuth() && originalHeaders.Get("utdid") != "" {
			originalHeaders.Set("utdid", "******")
		}
		requestPlan.debugCapture.markProtocolTransform(extractRequestPath(requestPlan.clientURL), originalHeaders, requestPlan.clientBody)
	}
	if cfgForBuild.UsesAccioOAuth() || cfgForBuild.UsesAntigravityOAuth() && antigravityauth.IsAICodeURL(req.URL.String()) {
		req = req.WithContext(context.WithValue(req.Context(), channelTestWireContextKey{}, requestPlan))
	}

	return req, nil
}

// setAdminTestAcceptEncoding 让管理测试拿到上游原始响应体：部分兼容网关解压响应后
// 仍保留 gzip 标记，net/http 再自动解压会报 gzip: invalid header，因此一律请求 identity。
// Codex OAuth 例外：凭证池已关闭自动解压，官方客户端也不发 Accept-Encoding，保持线上一致。
func setAdminTestAcceptEncoding(cfg *model.Config, req *http.Request) {
	if cfg.UsesCodexOAuth() {
		return
	}
	req.Header.Set("Accept-Encoding", "identity")
}

func (s *Server) buildTestUpstreamRequestForProtocol(
	reqCtx context.Context,
	cfg *model.Config,
	apiKey string,
	testReq *testutil.TestChannelRequest,
	requestedModel string,
	clientProtocol, upstreamProtocol, selectedURL string,
) (*http.Request, *channelTestRequestPlan, context.CancelFunc, error) {
	cfgForBuild, requestPlan, err := s.buildTestUpstreamRequestPlan(reqCtx, cfg, apiKey, testReq, requestedModel, clientProtocol, upstreamProtocol, selectedURL)
	if err != nil {
		return nil, nil, nil, err
	}
	req, cancel, err := s.newTestUpstreamRequest(reqCtx, cfgForBuild, testReq, requestPlan)
	if err != nil {
		return nil, nil, nil, err
	}
	return req, requestPlan, cancel, nil
}

func attachTestDebugData(requestPlan *channelTestRequestPlan, resp *http.Response, result map[string]any) map[string]any {
	if result == nil || requestPlan == nil {
		return result
	}
	if wire := requestPlan.wireRequest; wire != nil {
		result["upstream_request_url"] = wire.url
		result["upstream_request_headers"] = wire.headers
		result["upstream_request_body"] = string(wire.body)
	}
	if requestPlan.debugCapture != nil {
		result["debug_data"] = requestPlan.debugCapture.buildEntry(resp)
	}
	return result
}

/**
 * @brief 翻译管理检测的生成流，保留源协议业务错误和已消耗用量。
 * @param ctx 管理检测上下文。
 * @param requestPlan 实际发送计划。
 * @param testReq 管理检测请求。
 * @param resp 源协议响应。
 * @param start 请求开始时间。
 * @param result 待补充的检测结果。
 * @return 补充了翻译结果或上游错误的检测结果。
 */
func (s *Server) parseTestTranslatedSSEResponse(
	ctx context.Context,
	requestPlan *channelTestRequestPlan,
	testReq *testutil.TestChannelRequest,
	resp *http.Response,
	start time.Time,
	result map[string]any,
) map[string]any {
	recorder := httptest.NewRecorder()
	ctx = requestPlan.anthropicTranslation.apply(ctx)
	translatedWriter := http.ResponseWriter(recorder)
	if requestPlan.debugCapture != nil {
		translatedWriter = requestPlan.debugCapture.wrapTranslatedResponseWriter(recorder)
	}
	filterAndWriteResponseHeaders(translatedWriter, resp.Header)
	translatedWriter.WriteHeader(resp.StatusCode)
	var rawUpstreamBuf bytes.Buffer
	upstreamTee := io.TeeReader(resp.Body, &rawUpstreamBuf)
	var streamReader io.ReadCloser = readerWithCloser{Reader: upstreamTee, Closer: resp.Body}
	if requestPlan.antigravityOAuth || requestPlan.upstreamProtocol == util.ProtocolGemini {
		streamReader = terminateAntigravitySSE(streamReader)
	}
	firstContentCaptured := false
	upstreamParser := newSSEUsageParser(requestPlan.upstreamProtocol)
	var translatedComplete bool
	var codeBuddyDone bool
	var state any

	streamErr := streamTransformSSEEventsUntil(
		ctx,
		streamReader,
		translatedWriter,
		func(rawEvent []byte) error {
			if len(rawEvent) == 0 {
				return nil
			}
			parserEvent := rawEvent
			if requestPlan.codeBuddyOAuth {
				codeBuddyDone = bytes.Equal(sseEventData(parserEvent), sseDoneMarker)
				parserEvent = normalizeCodeBuddySSEEvent(parserEvent)
			}
			if requestPlan.antigravityOAuth {
				var err error
				parserEvent, err = unwrapAntigravitySSEEvent(rawEvent)
				if err != nil || parserEvent == nil {
					return err
				}
			}
			if err := upstreamParser.Feed(parserEvent); err != nil {
				log.Printf("[WARN] SSE 内容解析失败: %v", err)
			}
			if !firstContentCaptured && testStreamParserHasFirstContent(upstreamParser) {
				firstContentCaptured = true
				markTestFirstStreamContent(requestPlan, result, start)
			}
			return nil
		},
		func(rawEvent []byte) ([][]byte, error) {
			if upstreamParser.geminiErrorStatus != 0 {
				return nil, nil
			}
			translatedRequestBody := requestPlan.requestBody
			if requestPlan.codeBuddyOAuth {
				rawEvent = normalizeCodeBuddySSEEvent(rawEvent)
			}
			if requestPlan.antigravityOAuth {
				// 与代理链路一致：后端错误帧只交给 usage parser，不进转换器。
				if isAntigravityErrorPayload(antigravityEventPayload(rawEvent)) {
					return nil, nil
				}
				var err error
				rawEvent, err = unwrapAntigravitySSEEvent(rawEvent)
				if err != nil || rawEvent == nil {
					return nil, err
				}
				translatedRequestBody, err = unwrapAntigravityRequest(requestPlan.requestBody)
				if err != nil {
					return nil, err
				}
			}
			chunks, err := s.protocolRegistry.TranslateResponseStream(
				ctx,
				protocol.Protocol(requestPlan.upstreamProtocol),
				protocol.Protocol(requestPlan.clientProtocol),
				testReq.Model,
				requestPlan.clientBody,
				translatedRequestBody,
				rawEvent,
				&state,
			)
			if err != nil {
				return nil, err
			}
			if !translatedComplete && translatedStreamChunksComplete(protocol.Protocol(requestPlan.clientProtocol), chunks) {
				translatedComplete = true
			}
			return chunks, nil
		},
		func() bool {
			if upstreamParser.geminiErrorStatus != 0 {
				return true
			}
			if requestPlan.codeBuddyOAuth {
				return codeBuddyDone
			}
			return upstreamParser.IsStreamEnded() && translatedComplete
		},
	)
	if streamErr != nil {
		errorMsg := "读取流式响应失败: " + streamErr.Error()
		statusCode := resp.StatusCode
		if timeoutStatus, timeoutMsg, ok := s.describeChannelTestTimeoutError(start, testReq, requestPlan.timeout, streamErr); ok {
			errorMsg = timeoutMsg
			statusCode = timeoutStatus
		}
		result["success"] = false
		result["status_code"] = statusCode
		result["duration_ms"] = time.Since(start).Milliseconds()
		result["error"] = errorMsg
		result["upstream_response_body"] = rawUpstreamBuf.String()
		return result
	}

	result["duration_ms"] = time.Since(start).Milliseconds()
	result["upstream_response_body"] = rawUpstreamBuf.String()
	if applyGeminiTestSSEError(result, upstreamParser, resp.StatusCode) {
		populateTestNormalizedUsageAndCost(result, testReq, requestPlan.requestedServiceTier(), upstreamParser)
		return result
	}
	if payload := upstreamParser.GetLastError(); requestPlan.antigravityOAuth && len(payload) != 0 {
		status := classifySSEErrorStatus(payload)
		if status == http.StatusTooManyRequests || isAntigravityPermissionReason(status, payload, "VALIDATION_REQUIRED") {
			var apiError map[string]any
			_ = sonic.Unmarshal(payload, &apiError)
			result["success"] = false
			result["status_code"] = status
			result["upstream_status_code"] = resp.StatusCode
			result["api_error"] = apiError
			result["error"] = extractTestAPIErrorMessage(apiError)
			return result
		}
	}
	return parseTestStreamResponseBytes(recorder.Body.Bytes(), requestPlan.clientProtocol, resp.StatusCode, result, testReq, requestPlan.requestedServiceTier())
}

// extractSSEDeltaText 从 SSE 单事件 JSON 对象提取增量文本（覆盖 OpenAI/Gemini/Anthropic/Codex）。
// 返回空字符串表示该事件无文本增量。
func extractSSEDeltaText(obj map[string]any) string {
	// OpenAI: choices[0].delta.content
	if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
		if choice, ok := choices[0].(map[string]any); ok {
			if delta, ok := choice["delta"].(map[string]any); ok {
				if content, ok := delta["content"].(string); ok && content != "" {
					return content
				}
			}
		}
	}
	// Gemini: candidates[0].content.parts[0].text
	if candidates, ok := obj["candidates"].([]any); ok && len(candidates) > 0 {
		if candidate, ok := candidates[0].(map[string]any); ok {
			if content, ok := candidate["content"].(map[string]any); ok {
				if parts, ok := content["parts"].([]any); ok && len(parts) > 0 {
					if part, ok := parts[0].(map[string]any); ok {
						if text, ok := part["text"].(string); ok && text != "" {
							return text
						}
					}
				}
			}
		}
	}
	// Anthropic / Codex by event type
	typ, _ := obj["type"].(string)
	switch typ {
	case "content_block_delta":
		if delta, ok := obj["delta"].(map[string]any); ok {
			if tx, ok := delta["text"].(string); ok && tx != "" {
				return tx
			}
		}
	case "response.output_text.delta":
		if delta, ok := obj["delta"].(string); ok && delta != "" {
			return delta
		}
	}
	return ""
}

// extractSSEErrorMessage 从事件对象识别错误。
// matched=true 表示当前事件携带错误对象，msg 为人类可读消息（可能为空），raw 用于 api_error 字段。
// 覆盖：
//   - 顶层 error 对象/字符串（Anthropic/Chat 风格）
//   - OpenAI Responses：type=response.failed 或 response.status=failed / response.error
func extractSSEErrorMessage(obj map[string]any) (msg string, raw map[string]any, matched bool) {
	if msg, raw, matched = errorMessageFromObject(obj["error"], obj); matched {
		return msg, raw, true
	}
	if errStr, ok := obj["error"].(string); ok {
		if trimmed := strings.TrimSpace(errStr); trimmed != "" {
			return trimmed, obj, true
		}
	}
	if typ, _ := obj["type"].(string); typ == "response.failed" {
		if resp, ok := obj["response"].(map[string]any); ok {
			if msg, raw, matched = errorMessageFromObject(resp["error"], obj); matched {
				return msg, raw, true
			}
		}
		return "response.failed", obj, true
	}
	if resp, ok := obj["response"].(map[string]any); ok {
		if status, _ := resp["status"].(string); strings.EqualFold(strings.TrimSpace(status), "failed") {
			if msg, raw, matched = errorMessageFromObject(resp["error"], obj); matched {
				return msg, raw, true
			}
			return "response status failed", obj, true
		}
		if msg, raw, matched = errorMessageFromObject(resp["error"], obj); matched {
			return msg, raw, true
		}
	}
	if m, ok := obj["message"].(string); ok && m != "" {
		return m, obj, true
	}
	return "", nil, false
}

func errorMessageFromObject(v any, raw map[string]any) (msg string, out map[string]any, matched bool) {
	errObj, ok := v.(map[string]any)
	if !ok {
		return "", nil, false
	}
	if m, ok := errObj["message"].(string); ok && m != "" {
		return m, raw, true
	}
	if t, ok := errObj["type"].(string); ok && t != "" {
		return t, raw, true
	}
	if code, ok := errObj["code"].(string); ok && code != "" {
		return code, raw, true
	}
	return "", raw, true
}

type testSSECollector struct {
	rawBuilder    strings.Builder
	textBuilder   strings.Builder
	lastErrMsg    string
	lastUsage     map[string]any
	lastAPIError  map[string]any
	dataLineCount int
}

func newTestSSECollector() *testSSECollector {
	return &testSSECollector{}
}

func (c *testSSECollector) consumeLine(line string, usageParser *sseUsageParser) {
	if err := usageParser.Feed([]byte(line + "\n")); err != nil {
		log.Printf("[WARN] SSE usage解析失败: %v", err)
	}

	c.rawBuilder.WriteString(line)
	c.rawBuilder.WriteString("\n")

	if !strings.HasPrefix(line, "data:") {
		return
	}

	c.dataLineCount++
	data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	if data == "" || data == "[DONE]" {
		return
	}

	var obj map[string]any
	if err := sonic.Unmarshal([]byte(data), &obj); err != nil {
		return
	}

	if usage := extractUsage(obj); usage != nil {
		c.lastUsage = usage
	}
	if text := extractSSEDeltaText(obj); text != "" {
		c.textBuilder.WriteString(text)
		return
	}
	if msg, raw, matched := extractSSEErrorMessage(obj); matched {
		if msg != "" {
			c.lastErrMsg = msg
		}
		c.lastAPIError = raw
	}
}

func (c *testSSECollector) applyResult(result map[string]any) {
	if c.textBuilder.Len() > 0 {
		result["response_text"] = c.textBuilder.String()
	}
	if c.lastAPIError != nil {
		result["api_error"] = c.lastAPIError
	}
}

func (c *testSSECollector) rawResponse() string {
	return c.rawBuilder.String()
}

func populateTestSSEUsageAndCost(
	result map[string]any,
	testReq *testutil.TestChannelRequest,
	requestedServiceTier string,
	usageParser *sseUsageParser,
	lastUsage map[string]any,
) {
	if lastUsage != nil {
		result["api_response"] = map[string]any{"usage": lastUsage}
	}
	usage, ok := normalizedTestUsage(usageParser)
	if ok {
		result["usage"] = usage
		if lastUsage == nil {
			result["api_response"] = map[string]any{"usage": usage}
		}
	}
	populateTestNormalizedUsageAndCost(result, testReq, requestedServiceTier, usageParser)
}

func normalizedTestUsage(parser usageParser) (map[string]any, bool) {
	input, output, cacheRead, cacheCreation := parser.GetUsage()
	cache5m, cache1h, _ := parser.GetCacheBreakdown()
	cache30m, cache12h := parser.GetOpenAICacheBreakdown()
	reasoningTokens := parser.GetReasoningTokens()
	if input+output+cacheRead+cacheCreation+cache5m+cache1h+reasoningTokens == 0 {
		return nil, false
	}
	return map[string]any{
		"input_tokens":                input,
		"output_tokens":               output,
		"reasoning_tokens":            reasoningTokens,
		"cache_read_input_tokens":     cacheRead,
		"cache_creation_input_tokens": cacheCreation,
		"cache_5m_input_tokens":       cache5m,
		"cache_1h_input_tokens":       cache1h,
		"cache_30m_input_tokens":      cache30m,
		"cache_12h_input_tokens":      cache12h,
	}, true
}

// populateTestNormalizedUsageAndCost 写入用量与成本；testReq.Model 此时已是实际上游模型。
func populateTestNormalizedUsageAndCost(result map[string]any, testReq *testutil.TestChannelRequest, requestedServiceTier string, parser usageParser) {
	usage, ok := normalizedTestUsage(parser)
	result["codex_has_credits"] = parser.GetCodexHasCredits()
	if ok {
		result["usage"] = usage
	}
	if effort := parser.GetThinkingEffort(); effort != "" {
		result["thinking_effort"] = effort
	}
	if cost, ok := channelTestCostUSD(testReq, testReq.Model, requestedServiceTier, parser); ok {
		result["cost_usd"] = cost
	}
}

// bindChannelTestBilling 快照与代理同源的计费输入：价格挂在重定向前的渠道逻辑模型上，
// 请求模型留给计费模型回退（实际上游模型没有目录价格时按请求模型定价）。
func (s *Server) bindChannelTestBilling(cfg *model.Config, testReq *testutil.TestChannelRequest) {
	if cfg == nil || testReq == nil {
		return
	}
	testReq.RequestModel = testReq.Model
	testReq.CodexOAuth = cfg.UsesCodexOAuth()
	if selected, ok := s.firstModelRow(cfg, testReq.Model); ok {
		testReq.ChannelModelPrice = selected.entry.Pricing
	}
}

/**
 * @brief 使用 SDK 的真实用量填充管理测试与聊天日志，估算独立保留。
 * @param result 待补充真实用量与成本的测试结果。
 * @param testReq 已绑定价格的实际上游测试请求。
 * @param requestedServiceTier 请求声明的计费档位。
 * @param forwarded SDK 转发结果；nil 表示发送前已失败，不产生用量。
 */
func populateCursorTestUsageAndCost(result map[string]any, testReq *testutil.TestChannelRequest, requestedServiceTier string, forwarded *fwResult) {
	if forwarded == nil {
		return
	}
	result["usage"] = map[string]any{
		"input_tokens":                forwarded.InputTokens,
		"output_tokens":               forwarded.OutputTokens,
		"reasoning_tokens":            forwarded.ReasoningTokens,
		"cache_read_input_tokens":     forwarded.CacheReadInputTokens,
		"cache_creation_input_tokens": forwarded.CacheCreationInputTokens,
		"cache_5m_input_tokens":       forwarded.Cache5mInputTokens,
		"cache_1h_input_tokens":       forwarded.Cache1hInputTokens,
		"cache_30m_input_tokens":      forwarded.Cache30mInputTokens,
		"cache_12h_input_tokens":      forwarded.Cache12hInputTokens,
	}
	if forwarded.UsageEstimate != nil {
		result["usage_estimate"] = forwarded.UsageEstimate
	}
	if cost, breakdown, ok := channelTestCostFromUsage(testReq, testReq.Model, requestedServiceTier, forwarded); ok {
		result["cost_usd"] = cost
		if breakdown != nil {
			result["cost_breakdown"] = breakdown
		}
	}
}

/**
 * @brief 从响应解析器提取真实用量，按代理统一口径计算管理测试成本。
 * @param testReq 已绑定渠道模型价格的测试请求。
 * @param actualModel 实际请求的上游模型。
 * @param requestedServiceTier 请求声明的计费档位。
 * @param parser 上游响应的用量解析器。
 * @return 标准 Token 成本与工具成本之和。
 * @return 存在可计费用量时为 true，否则为 false。
 */
func channelTestCostUSD(testReq *testutil.TestChannelRequest, actualModel, requestedServiceTier string, parser usageParser) (float64, bool) {
	input, output, cacheRead, cacheCreation := parser.GetUsage()
	cache5m, cache1h, observedServiceTier := parser.GetCacheBreakdown()
	cache30m, cache12h := parser.GetOpenAICacheBreakdown()
	cost, _, ok := channelTestCostFromUsage(testReq, actualModel, requestedServiceTier, &fwResult{
		InputTokens:              input,
		OutputTokens:             output,
		CacheReadInputTokens:     cacheRead,
		CacheCreationInputTokens: cacheCreation,
		Cache5mInputTokens:       cache5m,
		Cache1hInputTokens:       cache1h,
		Cache30mInputTokens:      cache30m,
		Cache12hInputTokens:      cache12h,
		ServiceTier:              observedServiceTier,
		RateCard:                 openAIRateCard(testReq.CodexOAuth, parser.GetCodexHasCredits()),
		ToolCostUSD:              parser.GetToolCostUSD(),
	})
	return cost, ok
}

/**
 * @brief 按真实转发用量和渠道价格计算管理测试成本。
 * @param testReq 已绑定渠道模型价格的测试请求。
 * @param actualModel 实际请求的上游模型。
 * @param requestedServiceTier 请求声明的计费档位。
 * @param usage 真实 Token 与工具用量；nil 表示未发送请求。
 * @return 标准 Token 成本与工具成本之和。
 * @return 多份 Cursor 用量的分项费用快照；其它用量返回 nil。
 * @return 存在可计费用量时为 true，否则为 false。
 */
func channelTestCostFromUsage(testReq *testutil.TestChannelRequest, actualModel, requestedServiceTier string, usage *fwResult) (float64, *util.StandardCostBreakdown, bool) {
	if usage == nil {
		return 0, nil, false
	}
	if usage.InputTokens+usage.OutputTokens+usage.CacheReadInputTokens+usage.CacheCreationInputTokens <= 0 {
		return usage.ToolCostUSD, nil, usage.ToolCostUSD > 0
	}
	requestModel := testReq.RequestModel
	if requestModel == "" {
		requestModel = testReq.Model
	}
	if testReq.ZAI.WireModel != "" {
		actualModel = testReq.ZAI.WireModel
	}
	billingModel := util.ResolveBillingModel(model.RoutingModelName(actualModel), model.RoutingModelName(requestModel))
	serviceTier := resolveBillingServiceTier(requestedServiceTier, usage.ServiceTier)
	cost, breakdown := calculateRequestCost(billingModel, serviceTier, testReq.ChannelModelPrice, usage)
	return cost, breakdown, true
}

/**
 * @brief 优先记录渠道改写后的实际思考参数。
 * @param testReq 测试选项，可为空。
 * @param requestPlan 已构建的上游请求，可为空。
 * @return 实际档位，只有开关时返回 none 或 enabled，无法识别时取测试选项，均未指定时为空。
 */
func testRequestThinkingEffort(testReq *testutil.TestChannelRequest, requestPlan *channelTestRequestPlan) string {
	if requestPlan != nil {
		if effort := extractThinkingEffortFromJSON(requestPlan.requestBody); effort != "" {
			return effort
		}
		if requestPlan.upstreamProtocol == util.ProtocolOpenAI {
			enabled := gjson.GetBytes(requestPlan.requestBody, "enable_thinking").Type
			mode := gjson.GetBytes(requestPlan.requestBody, "thinking.type").Str
			if enabled == gjson.False || mode == "disabled" {
				return "none"
			}
			if enabled == gjson.True || mode == "enabled" || chatTestHasFixedThinking(anthropicCanonicalModelName(requestPlan.actualModel)) {
				return "enabled"
			}
		}
	}
	if testReq == nil {
		return ""
	}
	return normalizeThinkingEffort(testReq.ThinkingEffort)
}

// channelTestLogIdentity 把检测日志的模型名和思考等级收成与代理链路同一口径：
// 模型用基名，等级优先取后缀声明（none/auto 在部分协议上会删字段，body 里读不回来）。
func channelTestLogIdentity(requestedModel, fallbackThinking string) (logModel, thinkingEffort string) {
	logModel = model.RoutingModelName(requestedModel)
	thinkingEffort = thinkingEffortFromRequest(requestedModel, nil)
	if thinkingEffort == "" {
		thinkingEffort = fallbackThinking
	}
	return logModel, thinkingEffort
}

/**
 * @brief 解析原生协议 SSE 检测结果，保留上游错误和真实读取故障的分类。
 * @param ctx 当前检测上下文。
 * @param requestPlan 实际发送计划及协议超时状态。
 * @param testReq 检测请求及套餐身份。
 * @param resp 尚未读取完成的上游响应。
 * @param contentType 上游声明的媒体类型。
 * @param start 检测开始时间。
 * @param result 待补充的检测结果映射。
 * @return 原地补充内容、用量或失败详情的检测结果。
 * @note 消费响应体；调用方负责关闭。Trial 取消错误不会触发冷却或账号退役。
 */
func (s *Server) parseTestNativeSSEResponse(
	ctx context.Context,
	requestPlan *channelTestRequestPlan,
	testReq *testutil.TestChannelRequest,
	resp *http.Response,
	contentType string,
	start time.Time,
	result map[string]any,
) map[string]any {
	collector := newTestSSECollector()
	firstContentCaptured := false

	// [DRY] 复用代理链路的SSE usage解析器，保证tokens/成本口径一致
	usageParser := newSSEUsageParser(requestPlan.upstreamProtocol)

	scanner := bufio.NewScanner(resp.Body)
	buf := make([]byte, 0, 1024*1024)
	scanner.Buffer(buf, 16*1024*1024)

	for scanner.Scan() {
		line := scanner.Text()
		collector.consumeLine(line, usageParser)
		if !firstContentCaptured && testStreamParserHasFirstContent(usageParser) {
			firstContentCaptured = true
			markTestFirstStreamContent(requestPlan, result, start)
		}
		if usageParser.IsStreamComplete() || usageParser.geminiErrorStatus != 0 {
			break
		}
	}

	if err := scanner.Err(); err != nil && !usageParser.IsStreamComplete() {
		errorMsg := "读取流式响应失败: " + err.Error()
		statusCode := resp.StatusCode
		if timeoutStatus, timeoutMsg, ok := s.describeChannelTestTimeoutError(start, testReq, requestPlan.timeout, err); ok {
			errorMsg = timeoutMsg
			statusCode = timeoutStatus
		}
		result["success"] = false
		result["status_code"] = statusCode
		result["duration_ms"] = time.Since(start).Milliseconds()
		result["error"] = errorMsg
		result["raw_response"] = collector.rawResponse()
		annotateZAITrialTestError(result, testReq, err)
		return result
	}
	if timeoutStatus, timeoutMsg, ok := s.describeChannelTestTimeoutError(start, testReq, requestPlan.timeout, ctx.Err()); ok {
		result["success"] = false
		result["status_code"] = timeoutStatus
		result["duration_ms"] = time.Since(start).Milliseconds()
		result["error"] = timeoutMsg
		result["raw_response"] = collector.rawResponse()
		return result
	}
	if requestPlan.upstreamProtocol == util.ProtocolGemini && !usageParser.IsStreamComplete() {
		_ = usageParser.Feed([]byte("\n"))
	}
	// 容错：部分上游错误地返回 text/event-stream 但实际是完整 JSON。
	// 若未发现任何 SSE data 行，按非流式响应解析。
	if collector.dataLineCount == 0 && usageParser.geminiErrorStatus == 0 {
		return s.parseTestNonStreamResponse(ctx, requestPlan, testReq, resp, contentType, start, []byte(collector.rawResponse()), result)
	}

	result["duration_ms"] = time.Since(start).Milliseconds()
	collector.applyResult(result)
	result["raw_response"] = collector.rawResponse()
	result["upstream_response_body"] = collector.rawResponse()
	populateTestSSEUsageAndCost(result, testReq, requestPlan.requestedServiceTier(), usageParser, collector.lastUsage)
	if applyGeminiTestSSEError(result, usageParser, resp.StatusCode) {
		return result
	}

	if timeoutStatus, timeoutMsg, ok := s.describeChannelTestTimeoutError(start, testReq, requestPlan.timeout, ctx.Err()); ok {
		result["success"] = false
		result["status_code"] = timeoutStatus
		result["error"] = timeoutMsg
		return result
	}

	if collector.lastErrMsg != "" {
		// 软错误：HTTP 200 但 SSE 流携带错误事件（余额不足、配额耗尽等）
		result["success"] = false
		result["error"] = collector.lastErrMsg
	} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		result["message"] = "API测试成功（流式）"
	} else {
		result["error"] = "API返回错误状态: " + resp.Status
	}
	return result
}

/**
 * @brief 将已验证的 Gemini 内嵌错误状态保留于管理检测和聊天结果。
 * @param result 管理请求结果；检测到错误时原地更新。
 * @param parser 源协议 SSE 解析器。
 * @param upstreamStatus 外层 HTTP 响应状态。
 * @return 当前成功响应携带 Gemini 业务错误时为 true。
 */
func applyGeminiTestSSEError(result map[string]any, parser *sseUsageParser, upstreamStatus int) bool {
	if parser.geminiErrorStatus == 0 || upstreamStatus < http.StatusOK || upstreamStatus >= http.StatusMultipleChoices {
		return false
	}
	body := parser.GetLastError()
	result["success"] = false
	result["upstream_status_code"] = upstreamStatus
	result["status_code"] = classifySSEErrorStatusWithEmbeddedStatus(body, parser.geminiErrorStatus)
	result["error"] = committedStreamFailureMessage(body)
	result["api_error"], _ = sseJSONObjectMap(body)
	if headers, ok := result["response_headers"].(map[string]string); ok {
		delete(headers, "Retry-After")
		delete(headers, "Retry-After-Ms")
	}
	return true
}

func buildTestFailureClassificationInput(result map[string]any) (statusCode int, errorBody []byte, headers map[string][]string) {
	statusCode, _ = getResultInt(result["status_code"])

	hasStructuredAPIError := false
	if apiError, ok := result["api_error"].(map[string]any); ok {
		errorBody, _ = sonic.Marshal(apiError)
		hasStructuredAPIError = true
	} else if rawResp, ok := result["raw_response"].(string); ok {
		errorBody = []byte(rawResp)
	} else if errMsg, ok := result["error"].(string); ok {
		errorBody = []byte(errMsg)
	}

	switch h := result["response_headers"].(type) {
	case map[string]string:
		headers = make(map[string][]string, len(h))
		for k, v := range h {
			headers[k] = []string{v}
		}
	case map[string]any:
		headers = make(map[string][]string, len(h))
		for k, v := range h {
			if vs, ok := v.(string); ok {
				headers[k] = []string{vs}
			}
		}
	}

	// 上游测试会保留真实HTTP状态码，但冷却分类器需要内部软错误码才能正确识别
	// “HTTP 200 + 结构化 error 对象”本质上不是成功，只是上游把错误塞进了响应体。
	if statusCode >= 200 && statusCode < 300 && hasStructuredAPIError {
		if _, is1308 := util.ParseResetTimeFrom1308Error(errorBody); is1308 {
			statusCode = util.StatusQuotaExceeded
		} else {
			statusCode = util.StatusSSEError
		}
	}

	return statusCode, errorBody, headers
}

/**
 * @brief 让渠道检测的冷却和 URL 重试使用相同的有效错误状态。
 * @param cfg 被测渠道。
 * @param status HTTP 状态或结构化错误的内部状态。
 * @param body 上游错误正文。
 * @return 用于冷却分类的有效状态。
 */
func channelTestCooldownStatus(cfg *model.Config, status int, body []byte) int {
	if status == util.StatusSSEError {
		effective := classifySSEErrorStatus(body)
		if cfg.UsesAccioOAuth() || cfg.UsesAntigravityOAuth() || (!cfg.UsesOAuth() && effective == http.StatusTooManyRequests) {
			return effective
		}
	}
	return status
}

/**
 * @brief 判断渠道检测失败后是否应换 URL 并登记 URL 冷却。
 * @param cfg 被测渠道，决定 429 能否归属于独立 Key。
 * @param result 被测上游返回的结果。
 * @return 应尝试备用 URL 时为 true。
 * @return 应登记当前 URL 冷却时为 true。
 */
func shouldFallbackToNextURL(cfg *model.Config, result map[string]any) (continueFallback bool, shouldCooldown bool) {
	if _, hasStatus := getResultInt(result["status_code"]); !hasStatus {
		errMsg, _ := result["error"].(string)
		if strings.HasPrefix(errMsg, "网络请求失败:") || strings.HasPrefix(errMsg, "读取响应失败:") {
			return true, true
		}
		return false, false
	}

	statusCode, errorBody, headers := buildTestFailureClassificationInput(result)
	statusCode = channelTestCooldownStatus(cfg, statusCode, errorBody)
	if statusCode == http.StatusTooManyRequests && !cfg.UsesOAuth() {
		return false, false
	}
	if util.IsModelScopedHTTPStatus(statusCode) || util.IsModelScopedStreamFailure(statusCode) {
		return false, false
	}

	classification := util.ClassifyHTTPResponseWithMeta(statusCode, headers, errorBody)
	switch classification.Level {
	case util.ErrorLevelChannel:
		return true, true
	case util.ErrorLevelNone:
		// 软错误场景：2xx 但业务层已标记 success=false，继续换URL尝试。
		if statusCode >= 200 && statusCode < 300 {
			return true, true
		}
		return false, false
	default:
		return false, false
	}
}

func channelURLFailureFromTestResult(result map[string]any) channelURLFailure {
	if result == nil {
		return channelURLFailure{}
	}
	statusCode, errorBody, _ := buildTestFailureClassificationInput(result)
	errMsg, _ := result["error"].(string)
	return channelURLFailure{
		statusCode: statusCode,
		body:       errorBody,
		network: strings.HasPrefix(errMsg, "网络请求失败:") ||
			strings.HasPrefix(errMsg, "读取响应失败:"),
	}
}

func annotateChannelTestCapacityRetries(result map[string]any, retries int) {
	if result == nil || retries <= 0 {
		return
	}
	result["retry_strategy"] = modelCapacityRetryStrategy(retries)
}

func markChannelTestCapacityExhausted(result map[string]any, retries int) {
	if result == nil {
		return
	}
	if _, exists := result["upstream_status_code"]; !exists {
		if statusCode, ok := getResultInt(result["status_code"]); ok {
			result["upstream_status_code"] = statusCode
		}
	}
	result["status_code"] = http.StatusTooManyRequests
	result["antigravity_model_capacity"] = true
	annotateChannelTestCapacityRetries(result, retries)
}

func (s *Server) applyChannelTestCapacityCooldown(
	ctx context.Context,
	cfg *model.Config,
	keyIndex int,
	testReq *testutil.TestChannelRequest,
	result map[string]any,
) {
	if s == nil || cfg == nil || result == nil {
		return
	}
	if applied, _ := result["antigravity_capacity_cooldown_applied"].(bool); applied {
		return
	}
	upstreamStatus, ok := getResultInt(result["upstream_status_code"])
	if !ok {
		upstreamStatus, _ = getResultInt(result["status_code"])
	}
	_, errorBody, headers := buildTestFailureClassificationInput(result)
	actualModel := ""
	if testReq != nil {
		actualModel = channelTestActualModel(result, testReq.Model)
	}
	s.applyAntigravityModelCapacityCooldown(ctx, cfg, keyIndex, actualModel, time.Time{}, &fwResult{
		Status:         http.StatusServiceUnavailable,
		UpstreamStatus: upstreamStatus,
		Body:           errorBody,
		Header:         headers,
	})
	result["antigravity_capacity_cooldown_applied"] = true
}

/**
 * @brief 标记渠道测试的 OpenCode 协议拒绝或 Sub2API 分组 Messages 拒绝，以便按配置回退且不记录冷却。
 * @param cfg 待测试的渠道配置。
 * @param target 当次请求使用的上游地址。
 * @param result 当次测试结果，命中后写入协议能力和冷却动作字段。
 */
func markChannelTestProtocolCapabilityMissing(cfg *model.Config, target string, result map[string]any) {
	status, body, _ := buildTestFailureClassificationInput(result)
	messagesDispatchForbidden := cfg.GetProtocolTransformMode() != model.ProtocolTransformModeUpstream &&
		result["upstream_protocol"] == util.ProtocolAnthropic && util.IsMessagesDispatchForbidden(status, body)
	if messagesDispatchForbidden || isOpenCodeModelProtocolUnsupported(cfg, target, status, body) {
		result["protocol_capability_missing"] = true
		result["cooldown_action"] = "protocol_capability_missing_no_cooldown"
	}
}

func isChannelTestProtocolEndpointMissing(cfg *model.Config, result map[string]any) bool {
	if missing, _ := result["protocol_capability_missing"].(bool); missing {
		return true
	}
	statusCode, ok := getResultInt(result["status_code"])
	if !ok || isAntigravityModelNotFound(cfg, statusCode) {
		return false
	}
	_, errorBody, _ := buildTestFailureClassificationInput(result)
	return util.ShouldFallbackProtocol(statusCode, errorBody)
}

func isAutomaticProtocolTranslationFailure(cfg *model.Config, err error) bool {
	if cfg == nil || cfg.GetProtocolTransformMode() != model.ProtocolTransformModeAuto || err == nil {
		return false
	}
	var translationErr *protocol.RequestTranslationError
	return errors.As(err, &translationErr)
}

func pickURLSelectorLatency(result map[string]any) time.Duration {
	if ms, ok := getResultInt64(result["first_byte_duration_ms"]); ok && ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	if ms, ok := getResultInt64(result["duration_ms"]); ok && ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return time.Millisecond
}

func getResultInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

func extractTestAPIErrorMessage(apiError map[string]any) string {
	if apiError == nil {
		return ""
	}

	switch errValue := apiError["error"].(type) {
	case string:
		if msg := strings.TrimSpace(errValue); msg != "" {
			return msg
		}
	case map[string]any:
		if msg, ok := errValue["message"].(string); ok && strings.TrimSpace(msg) != "" {
			return strings.TrimSpace(msg)
		}
		if nested, ok := errValue["error"].(string); ok && strings.TrimSpace(nested) != "" {
			return strings.TrimSpace(nested)
		}
		if typeStr, ok := errValue["type"].(string); ok && strings.TrimSpace(typeStr) != "" {
			return strings.TrimSpace(typeStr)
		}
	}

	if msg, ok := apiError["message"].(string); ok && strings.TrimSpace(msg) != "" {
		return strings.TrimSpace(msg)
	}

	return ""
}

func summarizeUnexpectedTestResponse(contentType string, bodyBytes []byte) string {
	body := strings.TrimSpace(string(bodyBytes))
	if body == "" {
		if ct := strings.TrimSpace(contentType); ct != "" {
			return "上游返回空响应体: " + ct
		}
		return "上游返回空响应体"
	}

	if looksLikeHTMLResponse(contentType, body) {
		if heading := extractHTMLTagText(body, "h1"); heading != "" {
			return heading
		}
		if title := extractHTMLTagText(body, "title"); title != "" {
			return title
		}
	}

	if snippet := normalizeUnexpectedResponseText(stripHTMLTags(body)); snippet != "" {
		return snippet
	}
	if ct := strings.TrimSpace(contentType); ct != "" {
		return "上游返回了非预期响应: " + ct
	}
	return "上游返回了非预期响应"
}

func looksLikeHTMLResponse(contentType, body string) bool {
	if ct := strings.TrimSpace(contentType); ct != "" {
		if mediaType, _, err := mime.ParseMediaType(ct); err == nil {
			switch strings.ToLower(mediaType) {
			case "text/html", "application/xhtml+xml":
				return true
			}
		}
	}

	bodyLower := strings.ToLower(body)
	return strings.Contains(bodyLower, "<!doctype html") ||
		strings.Contains(bodyLower, "<html") ||
		strings.Contains(bodyLower, "<body") ||
		strings.Contains(bodyLower, "<title")
}

func extractHTMLTagText(body, tag string) string {
	tagLower := strings.ToLower(tag)
	bodyLower := strings.ToLower(body)
	openIdx := strings.Index(bodyLower, "<"+tagLower)
	if openIdx < 0 {
		return ""
	}

	contentStart := strings.Index(bodyLower[openIdx:], ">")
	if contentStart < 0 {
		return ""
	}
	contentStart += openIdx + 1

	closeIdx := strings.Index(bodyLower[contentStart:], "</"+tagLower+">")
	if closeIdx < 0 {
		return ""
	}

	return normalizeUnexpectedResponseText(stripHTMLTags(body[contentStart : contentStart+closeIdx]))
}

func stripHTMLTags(body string) string {
	var builder strings.Builder
	builder.Grow(len(body))

	inTag := false
	for _, r := range body {
		switch r {
		case '<':
			inTag = true
		case '>':
			if inTag {
				inTag = false
				builder.WriteByte(' ')
			}
		default:
			if !inTag {
				builder.WriteRune(r)
			}
		}
	}

	return html.UnescapeString(builder.String())
}

func normalizeUnexpectedResponseText(text string) string {
	text = strings.TrimSpace(strings.Join(strings.Fields(text), " "))
	if text == "" {
		return ""
	}

	const maxRunes = 200
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	return string(runes[:maxRunes]) + "..."
}

func getResultInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		return int64(n), true
	default:
		return 0, false
	}
}
