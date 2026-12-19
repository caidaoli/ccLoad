package app

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"ccLoad/internal/antigravityauth"
	protocolcommon "ccLoad/internal/protocol/cliproxy/common"
	protocolutil "ccLoad/internal/protocol/cliproxy/util"
	"ccLoad/internal/util"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ============================================================================
// SSE Usage 解析器 (重构版 - 遵循SRP)
// ============================================================================

/**
 * @brief 保存上游原始累计用量；Anthropic 与 OpenAI 写入时长使用独立分桶。
 */
type usageAccumulator struct {
	InputTokens              int
	OutputTokens             int
	ReasoningTokens          int
	CacheReadInputTokens     int
	CacheCreationInputTokens int
	Cache5mInputTokens       int
	Cache1hInputTokens       int
	Cache30mInputTokens      int ///< OpenAI 30 分钟写入，与 Anthropic 分桶互斥。
	Cache12hInputTokens      int ///< OpenAI 12 小时写入，与 Anthropic 分桶互斥。
	ToolCostUSD              float64
	WebSearchRequests        int                           // Anthropic server_tool_use 累计快照，GetToolCostUSD 按次折价
	ImageUsage               util.ImageGenerationToolUsage // Native Images usage, distinct from Responses tool usage.
	ServiceTier              string                        // 上游实际声明的 service_tier/speed
	ThinkingEffort           string
	CodexHasCredits          bool
	ResponseModel            string // 上游原始响应声明的模型；只用于日志观测
	usageVersion             int
	geminiUsage              protocolcommon.GeminiUsageSnapshot ///< 累计的正式用量，保留分帧到达的计数。
	imageGenerationToolModel string
	toolUsageSeen            bool
	imageFallbackItemCosts   map[string]float64
	unknownUsageLogged       bool ///< 未知 usage 格式每个响应只告警一次，流式分块逐个携带 usage 时避免刷屏
}

/**
 * @brief 增量解析上游 SSE 的用量、错误和语义终态
 */
type sseUsageParser struct {
	advisor      *anthropicAdvisorAttempt     ///< 当前上游 Messages 尝试的 advisor 归属记录。
	observeEvent func(string, map[string]any) ///< 可选观察器，只接收通过解析的非心跳 JSON 事件。
	usageAccumulator

	// 内部状态（增量解析）
	buffer           bytes.Buffer // 未完成的数据缓冲区
	bufferSize       int          // 当前缓冲区大小
	eventType        string       // 当前正在解析的事件类型（跨Feed保存）
	dataLines        []string     // 当前事件的data行（跨Feed保存）
	oversized        bool         // 当前事件超出大小限制，丢弃到事件边界后恢复解析
	upstreamProtocol string       // 实际上游协议，用于精确平台判断。
	responsesSSE     bool         ///< 上游声明 Responses 或已经发送 Responses 事件。
	heartbeats       int          ///< 已解析的 JSON 保活事件数，供前缀探测和逐帧转发使用。
	discardTail      string       // 丢弃超大事件时保留少量尾部，用于识别跨chunk的空行边界
	scanner          jsonUsageParser
	scanVersion      int
	sanitizer        sseLargeFieldSanitizer

	geminiFilteredUsage protocolcommon.GeminiUsageSnapshot ///< 尚未收到正式用量时的中转计数。

	// [INFO] 新增：存储SSE流中检测到的error事件（用于1308等错误的延迟处理）
	lastError            []byte // 最后一个error事件的完整JSON（data字段内容）
	geminiErrorStatus    int    ///< 已确认 Gemini RPC 错误的 HTTP 等价状态。
	geminiBareEvent      bool   ///< 当前事件使用不带 data: 前缀的 Google RPC JSON。
	geminiFilterNotice   string ///< 等待后续生成内容确认的稀疏过滤通知
	geminiFilterEvent    bool   ///< 当前帧是过滤通知，需要挂起原始帧
	antigravityFilter    bool   ///< Antigravity 过滤通知只能由后续可见内容解除
	geminiVisibleOutput  bool   ///< 已见非思考文本、有效工具调用、媒体或搜索结果。
	geminiSawPayload     bool   ///< 已见 Gemini candidate 或用量，纯签名不能构成输出。
	geminiAbnormalFinish string ///< 零可见输出时的异常结束原因，锁定后只继续收集用量。
	geminiErrorUsage     bool   ///< 异常结束帧或后续帧已提供用量，可以停止读取。

	// streamComplete 表示上游已给出语义终态，用于判定流是否完整：[DONE]、message_stop、
	// Responses/Images 终态，以及 OpenAI finish_reason、Gemini finishReason、
	// Anthropic message_delta.stop_reason。
	streamComplete bool
	// streamEnded 表示已收到协议的最后一个事件（[DONE]、message_stop、Responses/Images 终态）。
	// 提前结束读取只能看它：语义终态之后还有 usage、message_stop 等收尾事件要转发。
	streamEnded bool

	// hasStreamOutput 表示已经看到应转发给客户端的非心跳流事件。
	// ping 只是上游保活，不能让 200 空流被误判为成功。
	hasStreamOutput   bool
	hasStreamMetadata bool ///< Chat 或 Responses 元数据已到达，可结束上游首字节等待，仍允许故障切换。

	responsesTurnResult responsesWebsocketTurnResult
	hasResponsesTurn    bool
}

/**
 * @brief 解析 JSON 用量，并在响应超过缓冲限制时继续提取计数字段。
 */
type jsonUsageParser struct {
	usageAccumulator
	buffer           bytes.Buffer
	truncated        bool
	upstreamProtocol string // 实际上游协议，用于精确平台判断。
	hasBody          bool

	filteredUsage      *protocolcommon.GeminiUsageSnapshot ///< 仅 Gemini SSE 扫描器与事件解析器共享中转用量。
	scanObjectDepth    int                                 ///< 当前对象深度，Gemini 只采信每个响应对象的顶层用量。
	scanInString       bool
	scanEscape         bool
	scanStringBuf      []byte
	scanStringTooLong  bool
	scanHaveToken      bool
	scanStringToken    string
	scanPendingKey     string
	scanExpectValue    bool
	scanCaptureKey     string
	scanCaptureBuf     []byte
	scanCaptureDepth   int
	scanCaptureString  bool
	scanCaptureEscape  bool
	scanCaptureDiscard bool
}

type sseLargeFieldSanitizer struct {
	inString      bool
	escape        bool
	stringBuf     []byte
	stringTooLong bool
	haveToken     bool
	stringToken   string
	pendingKey    string
	expectValue   bool
	dropping      bool
	dropEscape    bool
}

/**
 * @brief 从上游响应提取原始计费用量及流语义，不依赖下游协议转换结果。
 */
type usageParser interface {
	Feed([]byte) error
	GetUsage() (inputTokens, outputTokens, cacheRead, cacheCreation int)
	GetCacheBreakdown() (cache5m, cache1h int, serviceTier string) // 返回缓存分桶与上游 service_tier/speed
	/**
	 * @brief 返回由完整上游明细确定的 OpenAI 写入 token。
	 * @return cache30m 30 分钟写入 token。
	 * @return cache12h 12 小时写入 token。
	 */
	GetOpenAICacheBreakdown() (cache30m, cache12h int)
	GetToolCostUSD() float64 // 返回服务端工具调用（Responses 图像、Anthropic web_search）的额外费用
	GetImageUsage() util.ImageGenerationToolUsage
	GetThinkingEffort() string
	GetReasoningTokens() int
	GetResponseModel() string
	GetCodexHasCredits() bool
	GetLastError() []byte    // [INFO] 返回SSE流中检测到的最后一个error事件（用于1308等错误的延迟处理）
	IsStreamComplete() bool  // 返回上游是否已给出语义终态（见 sseUsageParser.streamComplete）
	HasStreamOutput() bool   // 语义输出，提交给客户端后不可再内部切渠道
	HasStreamMetadata() bool ///< 已收到足以结束上游首字节等待的元数据，下游仍可延迟提交。
	GetResponsesTurnResult() (responsesWebsocketTurnResult, bool)
}

// GetCacheBreakdown 由 sseUsageParser/jsonUsageParser 通过嵌入共享。
func (u *usageAccumulator) GetCacheBreakdown() (cache5m, cache1h int, serviceTier string) {
	return u.Cache5mInputTokens, u.Cache1hInputTokens, u.ServiceTier
}

/**
 * @brief 返回上游已确认的 OpenAI 缓存写入时长分桶。
 * @return 30 分钟写入 token 数，未报告有效明细时为 0。
 * @return 12 小时写入 token 数，未报告有效明细时为 0。
 */
func (u *usageAccumulator) GetOpenAICacheBreakdown() (cache30m, cache12h int) {
	return u.Cache30mInputTokens, u.Cache12hInputTokens
}

func (u *usageAccumulator) GetToolCostUSD() float64 {
	return u.ToolCostUSD + util.CalculateWebSearchToolCost(u.WebSearchRequests)
}

func (u *usageAccumulator) GetImageUsage() util.ImageGenerationToolUsage {
	return u.ImageUsage
}

func (u *usageAccumulator) GetCodexHasCredits() bool {
	return u.CodexHasCredits
}

func (u *usageAccumulator) GetThinkingEffort() string {
	return normalizeThinkingEffort(u.ThinkingEffort)
}

func (u *usageAccumulator) GetReasoningTokens() int {
	return u.ReasoningTokens
}

func (u *usageAccumulator) GetResponseModel() string {
	return u.ResponseModel
}

/**
 * @brief 保存上游声明的实际模型，供请求日志展示。
 * @param payload 已解析的上游响应或 SSE 事件。
 * @param upstreamProtocol 实际上游协议。
 * @note 模型名可能从整帧 JSON 字符串切出，只有变化时复制短字符串。
 */
func (u *usageAccumulator) captureResponseModel(payload map[string]any, upstreamProtocol string) {
	if payload == nil {
		return
	}

	var candidates []string
	switch strings.ToLower(strings.TrimSpace(upstreamProtocol)) {
	case "openai", "codex", "system_one":
		candidates = []string{nestedResponseModel(payload, "response"), responseModelValue(payload, "model")}
	case "anthropic":
		candidates = []string{anthropicFallbackServedModel(payload), nestedResponseModel(payload, "message"), responseModelValue(payload, "model")}
	case "gemini":
		candidates = []string{responseModelValue(payload, "modelVersion"), responseModelValue(payload, "model")}
	default:
		return
	}

	for _, candidate := range candidates {
		if normalized := normalizeResponseModel(candidate); normalized != "" {
			if normalized != u.ResponseModel {
				u.ResponseModel = strings.Clone(normalized)
			}
			return
		}
	}
}

/**
 * @brief 提取 Anthropic 服务端 fallback 后实际服务的模型
 * @param payload Anthropic 流事件或非流消息
 * @return 流内 fallback 块的 to.model，或 usage.iterations 中最后一个
 *         fallback_message 的模型；未发生 fallback 时返回空串
 * @details 发生 fallback 时 message_start 与非流顶层 model 仍是请求的主模型，
 *          只有这两处字段声明真正的服务模型。
 */
func anthropicFallbackServedModel(payload map[string]any) string {
	if block, _ := payload["content_block"].(map[string]any); block["type"] == "fallback" {
		to, _ := block["to"].(map[string]any)
		return responseModelValue(to, "model")
	}
	usage, _ := payload["usage"].(map[string]any)
	iterations, _ := usage["iterations"].([]any)
	served := ""
	for _, raw := range iterations {
		iteration, _ := raw.(map[string]any)
		if iteration["type"] == "fallback_message" {
			if model := normalizeResponseModel(responseModelValue(iteration, "model")); model != "" {
				served = model
			}
		}
	}
	return served
}

func nestedResponseModel(payload map[string]any, key string) string {
	nested, _ := payload[key].(map[string]any)
	return responseModelValue(nested, "model")
}

func responseModelValue(payload map[string]any, key string) string {
	value, _ := payload[key].(string)
	return value
}

func normalizeResponseModel(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || !utf8.ValidString(value) || utf8.RuneCountInString(value) > 191 ||
		strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return ""
	}
	return value
}

const (
	// maxSSEEventSize SSE事件最大尺寸（防止内存耗尽攻击）
	maxSSEEventSize = 1 << 20 // 1MB

	// maxUsageBodySize 用于普通JSON响应 usage 提取时的最大缓存（防止内存过大）
	maxUsageBodySize = 1 << 20 // 1MB

	maxJSONUsageFragmentSize = 64 << 10
	maxJSONKeySize           = 128
)

/**
 * @brief 创建 SSE 用量解析器，同步普通事件与超限分片的计量来源。
 * @param upstreamProtocol 实际上游协议。
 * @return 当前请求独享的解析器。
 */
func newSSEUsageParser(upstreamProtocol string) *sseUsageParser {
	p := &sseUsageParser{
		upstreamProtocol: upstreamProtocol,
		responsesSSE:     upstreamProtocol == util.ProtocolCodex,
	}
	p.scanner.upstreamProtocol = upstreamProtocol
	if upstreamProtocol == util.ProtocolGemini {
		p.scanner.filteredUsage = &p.geminiFilteredUsage
	}
	return p
}

// newJSONUsageParser 创建JSON响应的usage解析器
// upstreamProtocol 用于精确识别平台 usage 格式。
func newJSONUsageParser(upstreamProtocol string) *jsonUsageParser {
	return &jsonUsageParser{upstreamProtocol: upstreamProtocol}
}

// Feed 喂入数据进行解析（供streamCopySSE调用）
// 采用增量解析，避免重复扫描已处理数据
func (p *sseUsageParser) Feed(data []byte) error {
	p.scanUsageFragments(data)
	data = p.sanitizer.sanitize(data)

	for len(data) > 0 {
		if p.oversized {
			data = p.discardUntilEventBoundary(data)
			continue
		}

		available := maxSSEEventSize - p.bufferSize
		if available <= 0 {
			p.enterOversizedEventMode()
			continue
		}

		n := min(len(data), available)

		p.buffer.Write(data[:n])
		p.bufferSize += n
		data = data[n:]

		if err := p.parseBuffer(); err != nil {
			return err
		}

		if p.bufferSize >= maxSSEEventSize && len(data) > 0 {
			p.enterOversizedEventMode()
		}
	}

	return nil
}

/**
 * @brief 即使事件超过缓冲限制也保留上游用量快照。
 * @param data 尚未按 SSE 行拆分的响应分片。
 */
func (p *sseUsageParser) scanUsageFragments(data []byte) {
	// 多行 data 由事件解析器拼接后才能解码，后续分片须从该快照继续累计。
	p.scanner.geminiUsage = p.geminiUsage
	p.scanner.scanJSONUsage(data)
	if p.scanner.usageVersion > p.scanVersion {
		p.geminiUsage = p.scanner.geminiUsage
		p.InputTokens = p.scanner.InputTokens
		p.OutputTokens = p.scanner.OutputTokens
		p.ReasoningTokens = p.scanner.ReasoningTokens
		p.CacheReadInputTokens = p.scanner.CacheReadInputTokens
		p.CacheCreationInputTokens = p.scanner.CacheCreationInputTokens
		p.Cache5mInputTokens = p.scanner.Cache5mInputTokens
		p.Cache1hInputTokens = p.scanner.Cache1hInputTokens
		p.Cache30mInputTokens = p.scanner.Cache30mInputTokens
		p.Cache12hInputTokens = p.scanner.Cache12hInputTokens
		p.WebSearchRequests = p.scanner.WebSearchRequests
		p.ImageUsage = p.scanner.ImageUsage
		p.scanVersion = p.scanner.usageVersion
	}
	if p.scanner.ThinkingEffort != "" {
		p.ThinkingEffort = p.scanner.ThinkingEffort
	}
	if p.scanner.ToolCostUSD > 0 {
		p.ToolCostUSD = p.scanner.ToolCostUSD
		p.toolUsageSeen = true
	}
}

/**
 * @brief 丢弃超限事件的解析状态，在下一个事件边界恢复解析。
 * @note 清空当前数据行及裸 JSON 标记，保留已累计的用量。
 */
func (p *sseUsageParser) enterOversizedEventMode() {
	log.Printf("[WARN] SSE usage 事件超出最大长度（%d 字节），跳过此事件的 usage 提取", maxSSEEventSize)
	p.oversized = true
	p.buffer.Reset()
	p.bufferSize = 0
	p.eventType = ""
	p.dataLines = nil
	p.geminiBareEvent = false
	p.discardTail = ""
}

func (p *sseUsageParser) discardUntilEventBoundary(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}

	if len(p.discardTail) > 0 {
		prefixLen := min(len(data), 3)
		combined := make([]byte, 0, len(p.discardTail)+prefixLen)
		combined = append(combined, p.discardTail...)
		combined = append(combined, data[:prefixLen]...)
		if end, ok := findSSEEventBoundary(combined); ok {
			return p.leaveOversizedEventMode(data, end-len(p.discardTail))
		}
	}

	if end, ok := findSSEEventBoundary(data); ok {
		return p.leaveOversizedEventMode(data, end)
	}

	p.discardTail = trailingSSEBoundaryTail(p.discardTail, data)
	return nil
}

func (p *sseUsageParser) leaveOversizedEventMode(data []byte, consume int) []byte {
	if consume < 0 {
		consume = 0
	}
	if consume > len(data) {
		consume = len(data)
	}
	p.oversized = false
	p.discardTail = ""
	return data[consume:]
}

func trailingSSEBoundaryTail(tail string, data []byte) string {
	if len(data) >= 3 {
		return string(data[len(data)-3:])
	}
	combined := append([]byte(tail), data...)
	if len(combined) > 3 {
		combined = combined[len(combined)-3:]
	}
	return string(combined)
}

func findSSEEventBoundary(data []byte) (int, bool) {
	patterns := [][]byte{
		[]byte("\n\n"),
		[]byte("\n\r\n"),
		[]byte("\r\n\r\n"),
	}
	bestStart := -1
	bestEnd := -1
	for _, pattern := range patterns {
		if idx := bytes.Index(data, pattern); idx >= 0 {
			end := idx + len(pattern)
			if bestStart == -1 || idx < bestStart || (idx == bestStart && end > bestEnd) {
				bestStart = idx
				bestEnd = end
			}
		}
	}
	if bestEnd == -1 {
		return 0, false
	}
	return bestEnd, true
}

func (s *sseLargeFieldSanitizer) sanitize(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}

	out := make([]byte, 0, min(len(data), maxSSEEventSize))
	for _, b := range data {
		if s.dropping {
			s.consumeDroppedStringByte(b)
			continue
		}

		if s.expectValue && isLargeJSONStringField(s.pendingKey) {
			if isJSONWhitespace(b) {
				out = append(out, b)
				continue
			}
			if b == '"' {
				out = append(out, '"', '<', 'o', 'm', 'i', 't', 't', 'e', 'd', '>', '"')
				s.dropping = true
				s.dropEscape = false
				s.clearPending()
				continue
			}
			s.clearPending()
		}

		out = append(out, b)

		if s.inString {
			s.scanStringByte(b)
			continue
		}
		if s.haveToken {
			if isJSONWhitespace(b) {
				continue
			}
			if b == ':' {
				s.pendingKey = s.stringToken
				s.expectValue = true
				s.haveToken = false
				s.stringToken = ""
				continue
			}
			s.haveToken = false
			s.stringToken = ""
		}
		if b == '"' {
			s.inString = true
			s.escape = false
			s.stringBuf = s.stringBuf[:0]
			s.stringTooLong = false
		}
	}
	return out
}

func (s *sseLargeFieldSanitizer) consumeDroppedStringByte(b byte) {
	if s.dropEscape {
		s.dropEscape = false
		return
	}
	switch b {
	case '\\':
		s.dropEscape = true
	case '"':
		s.dropping = false
	}
}

func (s *sseLargeFieldSanitizer) scanStringByte(b byte) {
	if s.escape {
		s.escape = false
		s.appendStringByte(b)
		return
	}
	switch b {
	case '\\':
		s.escape = true
	case '"':
		s.inString = false
		if !s.stringTooLong {
			s.haveToken = true
			s.stringToken = string(s.stringBuf)
		}
	default:
		s.appendStringByte(b)
	}
}

func (s *sseLargeFieldSanitizer) appendStringByte(b byte) {
	if s.stringTooLong {
		return
	}
	if len(s.stringBuf) >= maxJSONKeySize {
		s.stringTooLong = true
		s.stringBuf = s.stringBuf[:0]
		return
	}
	s.stringBuf = append(s.stringBuf, b)
}

func (s *sseLargeFieldSanitizer) clearPending() {
	s.pendingKey = ""
	s.expectValue = false
}

func isLargeJSONStringField(key string) bool {
	return key == "result" || key == "partial_image_b64" || key == "b64_json"
}

/**
 * @brief 增量处理缓冲区中的完整 SSE 行。
 * @return 已处理的事件错误由解析状态保留。
 * @details 保留尚未接收完整的行；Gemini 也接收 SSE 中的裸 Google RPC JSON 错误。
 */
func (p *sseUsageParser) parseBuffer() error {
	bufData := p.buffer.Bytes()
	offset := 0

	for {
		// 查找下一个换行符
		lineEnd := bytes.IndexByte(bufData[offset:], '\n')
		if lineEnd == -1 {
			// 没有完整的行，保留剩余数据
			break
		}

		// 提取当前行（去除\r\n）
		lineEnd += offset
		line := string(bytes.TrimRight(bufData[offset:lineEnd], "\r"))
		offset = lineEnd + 1

		// SSE事件格式：
		// event: message_start
		// data: {...}
		// (空行表示事件结束)

		if after, ok := strings.CutPrefix(line, "event:"); ok {
			p.eventType = strings.TrimSpace(after)
		} else if after0, ok0 := strings.CutPrefix(line, "data:"); ok0 {
			dataLine := strings.TrimSpace(after0)
			p.dataLines = append(p.dataLines, dataLine)
		} else if line == "" && len(p.dataLines) > 0 {
			// 事件结束，解析数据
			if err := p.parseEvent(p.eventType, strings.Join(p.dataLines, "\n")); err != nil {
				log.Printf("[WARN] SSE 事件解析失败 (type=%s): %v", p.eventType, err)
			}
			p.eventType = ""
			p.dataLines = nil
			p.geminiBareEvent = false
		} else if p.upstreamProtocol == util.ProtocolGemini {
			trimmed := strings.TrimSpace(line)
			if p.geminiBareEvent || len(p.dataLines) == 0 &&
				(strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) {
				p.geminiBareEvent = true
				p.dataLines = append(p.dataLines, trimmed)
			}
		}
	}

	// 保留未处理的数据（从offset开始）
	if offset > 0 {
		remaining := bufData[offset:]
		p.buffer.Reset()
		p.buffer.Write(remaining)
		p.bufferSize = len(remaining)
	}

	return nil
}

/**
 * @brief 解析单个上游 SSE 事件，累计用量并记录错误与终态
 * @param eventType SSE 事件名称
 * @param data 已拼接的事件 JSON 或结束标记
 * @return 非法 JSON 的解析错误；上游业务错误保存在解析器状态中
 */
func (p *sseUsageParser) parseEvent(eventType, data string) error {
	// [INFO] 事件类型过滤优化（2025-12-07）
	// 问题：anyrouter等聚合服务使用非标准事件类型（如"."），导致usage丢失
	// 方案：改为黑名单模式 - 只过滤已知无用事件，其他都尝试解析

	if data == "[DONE]" {
		if p.geminiAbnormalFinish != "" || p.antigravityFilter && p.geminiFilterNotice != "" ||
			p.upstreamProtocol == util.ProtocolGemini && !p.hasStreamOutput && !p.streamComplete {
			return nil
		}
		p.streamComplete, p.streamEnded = true, true
		return nil
	}
	var geminiFailure gjson.Result
	if p.upstreamProtocol == util.ProtocolGemini && !isHeartbeatEventType(eventType) {
		if payload, failure := geminiSSEErrorPayload(data); failure.Exists() {
			data = payload
			geminiFailure = failure
		} else if p.geminiBareEvent {
			return nil
		}
	}
	// 先解析 usage。失败终态也可能包含已经消耗的 token，计费不能因为
	// response.failed 提前返回而静默归零。Unmarshal 失败不改写、不丢弃
	// 下游已经在拷的字节；终态仍用廉价字段认，避免把完整流记成 599。
	event, err := sseJSONObjectMap([]byte(data))
	if err != nil {
		if isHeartbeatEventType(eventType) {
			return nil
		}
		if eventType == "error" || eventType == "response.failed" || isErrorPayload(data, p.upstreamProtocol == util.ProtocolCodex) {
			log.Printf("[WARN] [SSE错误事件] 上游返回error内容(eventType=%q): %s", eventType, data)
			p.geminiFilterNotice = ""
			p.recordError([]byte(data))
			return nil
		}
		if p.geminiFilterNotice == "" {
			markSSETerminalFromRaw(p, eventType, data)
		}
		return fmt.Errorf("json unmarshal failed: %w", err)
	}
	payloadType, _ := event["type"].(string)
	effectiveType := cmp.Or(payloadType, eventType)
	if isHeartbeatEventType(effectiveType) {
		p.heartbeats++
		return nil
	}
	if p.observeEvent != nil {
		p.observeEvent(data, event)
	}
	p.responsesSSE = p.responsesSSE || isCodexSSEEventType(effectiveType)
	if p.advisor != nil && (event["type"] == "message_start" || event["type"] == "content_block_start") {
		p.advisor.observe(gjson.Parse(data))
	}
	if event["type"] == codexPassiveUsageSSEEventType || eventType == codexPassiveUsageSSEEventType {
		// Owning credits does not mean this request consumed them. The active
		// quota must first exhaust either its primary or secondary window.
		credits, _ := event["credits"].(map[string]any)
		hasCredits, _ := credits["has_credits"].(bool)
		limits, _ := event["rate_limits"].(map[string]any)
		p.CodexHasCredits = false
		for _, slot := range []string{"primary", "secondary"} {
			window, _ := limits[slot].(map[string]any)
			used, _ := window["used_percent"].(float64)
			if hasCredits && used >= 100 {
				p.CodexHasCredits = true
				break
			}
		}
	}
	p.captureResponseModel(event, p.upstreamProtocol)
	usage := extractUsage(event)
	previousUsageVersion := p.usageVersion
	p.applyUsage(usage, p.upstreamProtocol)
	hasUsageCounts := p.usageVersion != previousUsageVersion
	if p.upstreamProtocol == util.ProtocolGemini && !p.geminiUsage.Present {
		// 中转用量只供计量，不能让异常流在正式用量到达前停止读取。
		for _, key := range []string{"cpaUsageMetadata", "cpa_usage_metadata"} {
			if filtered, ok := event[key].(map[string]any); ok && p.applyGeminiUsage(filtered, &p.geminiFilteredUsage) {
				break
			}
		}
	}
	p.applyToolUsageFromPayload(event)
	if p.upstreamProtocol == util.ProtocolGemini {
		if geminiFailure.Exists() {
			p.geminiFilterNotice = ""
			p.geminiAbnormalFinish = ""
			p.geminiErrorStatus = geminiSSEErrorHTTPStatus(geminiFailure)
			p.lastError = []byte(data)
			return nil
		}
		if p.geminiAbnormalFinish != "" {
			p.geminiErrorUsage = p.geminiErrorUsage || hasUsageCounts
			return nil
		}
		if notice := geminiFilterNotice(event); notice != "" {
			p.geminiFilterNotice = notice
			p.geminiFilterEvent = true
			return nil
		}
	}

	terminalType := responsesTerminalType(effectiveType, gjson.Parse(data))

	// 特殊处理：error 事件（记录日志 + 存储错误体用于后续冷却处理）
	// - Anthropic/聚合站：event: error 或 data 顶层 type=error / error 对象
	// - OpenAI Responses：event/type=response.failed，error 嵌在 response.error
	// 兼容不带 event 行的不规范上游（如 sub2api），与 isHeartbeatEvent 的 JSON 回退对称。
	if (effectiveType == "error" || terminalType == "response.failed" || isErrorPayload(data, p.upstreamProtocol == util.ProtocolCodex)) &&
		(p.upstreamProtocol != util.ProtocolGemini || !geminiSSEHasCandidates(gjson.Parse(data))) {
		log.Printf("[WARN] [SSE错误事件] 上游返回error内容(eventType=%q): %s", eventType, data)
		p.geminiFilterNotice = ""
		errorData := []byte(data)
		if payloadType == "" && (effectiveType == "error" || effectiveType == "response.done" || terminalType == "response.failed") {
			errorData, _ = sjson.SetBytes(errorData, "type", effectiveType)
		}
		p.recordError(errorData)
		// A detail-free failure may be followed by a more specific error event.
		if terminalType == "response.failed" && sseErrorHasDetail(errorData) {
			p.streamEnded = true
		}
		return nil // 不解析usage，避免误判
	}

	if !p.hasStreamOutput && isEmptyResponsesIncomplete(effectiveType, data) {
		log.Printf("[WARN] [SSE错误事件] 上游 response.incomplete 无任何输出(0 tokens)，按流中断处理: %s", data)
		p.lastError = []byte(responsesEmptyIncompleteErrorPayload)
		return nil
	}

	// Responses 元数据与空骨架事件不构成语义输出：客户端可以在这些事件后重新开始回合。
	// event: 行与 JSON type 都要认，和 isSuccessfulResponsesTerminal 一样。只有真正的
	// 内容事件才标记为有流输出，以便 deferredWriter 在 error 到来前不会过早 commit。
	openAIComplete := openAIStreamPayloadComplete(event)
	geminiComplete := gjsonGeminiStreamComplete(data)
	if p.upstreamProtocol == util.ProtocolGemini {
		visible, thought := geminiPayloadOutput(event)
		if p.geminiFilterNotice != "" {
			if p.antigravityFilter && !visible {
				return nil
			}
			p.geminiFilterNotice = ""
		}
		p.geminiVisibleOutput = p.geminiVisibleOutput || visible
		_, hasCandidates := event["candidates"]
		p.geminiSawPayload = p.geminiSawPayload || hasCandidates || usage != nil || p.geminiFilteredUsage.Present
		if reason := geminiAbnormalFinishReason([]byte(data)); reason != "" && !p.geminiVisibleOutput {
			p.geminiAbnormalFinish = reason
			p.geminiErrorUsage = hasUsageCounts
			p.recordError(geminiZeroOutputErrorBody("Gemini response finished with " + reason))
			return nil
		}
		p.hasStreamOutput = p.hasStreamOutput || visible || thought || geminiComplete
	} else if isResponsesPreOutputEvent(effectiveType, data) {
		p.hasStreamMetadata = true
	} else if p.upstreamProtocol == util.ProtocolOpenAI && !openAIComplete && isOpenAIStreamMetadata(event) {
		p.hasStreamMetadata = true
	} else {
		p.hasStreamOutput = true
	}

	// 已知无用事件（不包含usage）
	ignoredEvents := []string{
		"content_block_start", // Claude内容块开始（无usage）
		"content_block_delta", // Claude增量内容（无usage）
	}

	if effectiveType == eventType && slices.Contains(ignoredEvents, eventType) {
		return nil // 跳过已知无用事件
	}
	if effectiveType == "message_stop" || isSuccessfulResponsesTerminal(terminalType) {
		p.streamComplete, p.streamEnded = true, true
	}
	if isImagesStreamTerminal(effectiveType) {
		p.streamComplete, p.streamEnded = true, true
	}
	// OpenAI Chat Completions 与 Gemini 在 finish_reason 处、Anthropic 在 message_delta.stop_reason
	// 处就已给出语义终态，之后的 usage 分片、[DONE]、message_stop 都是可选尾巴。客户端常在读到
	// 终态时立刻断开，此处不认终态会把完整响应误判成 499（客户端取消）或 599（流不完整）。
	if openAIComplete || geminiComplete || anthropicStreamPayloadComplete(event) {
		p.streamComplete = true
	}
	if isSuccessfulResponsesTerminal(terminalType) {
		responseRaw := gjson.Get(data, "response")
		if responseRaw.IsObject() {
			p.responsesTurnResult = responsesWebsocketTurnFromResponse(responseRaw)
			p.hasResponsesTurn = true
		}
	}

	// Responses 的 response.created/queued/in_progress 通常只是请求回显，
	// 不能当作实际上游服务档位。仅采信终止事件；无 type 的 Chat 分片仍可读取。
	if tier := observedServiceTierFromEvent(effectiveType, payloadType, terminalType, event); tier != "" {
		p.ServiceTier = tier
	}
	if effort := extractThinkingEffortFromPayload(event); effort != "" {
		p.ThinkingEffort = strings.Clone(effort)
	}

	p.observeUsageSpeed(usage)
	return nil
}

/**
 * @brief 选出 Gemini SSE 事件中代表 Google RPC 错误的对象。
 * @param data 已拼接的事件 JSON。
 * @return 对象或数组中首个错误成员的原始 JSON，无明确错误时为空。
 * @return 成员中实际包含的错误值，无明确错误时为空。
 */
func geminiSSEErrorPayload(data string) (string, gjson.Result) {
	if !strings.Contains(data, `"error"`) || !gjson.Valid(data) {
		return "", gjson.Result{}
	}
	root := gjson.Parse(data)
	if !root.IsArray() {
		if failure := geminiSSEErrorObject(root); failure.Exists() {
			return root.Raw, failure
		}
		return "", gjson.Result{}
	}
	for _, item := range root.Array() {
		if failure := geminiSSEErrorObject(item); failure.Exists() {
			return item.Raw, failure
		}
	}
	return "", gjson.Result{}
}

/**
 * @brief 识别只报告错误的 Gemini RPC 信封。
 * @param frame 已验证的事件 JSON 对象。
 * @return 顶层或 response 内的错误对象或非空字符串，生成帧或无错误时为空。
 */
func geminiSSEErrorObject(frame gjson.Result) gjson.Result {
	if !geminiSSEHasCandidates(frame) {
		for _, path := range [...]string{"error", "response.error"} {
			if failure := frame.Get(path); failure.IsObject() || strings.TrimSpace(failure.Str) != "" {
				return failure
			}
		}
	}
	return gjson.Result{}
}

/**
 * @brief 判断 Gemini 事件是否携带生成候选。
 * @param frame 已验证的事件 JSON 对象。
 * @return 顶层或 response 内存在非空 candidates 数组时为 true。
 */
func geminiSSEHasCandidates(frame gjson.Result) bool {
	return frame.Get("candidates.#").Int() > 0 || frame.Get("response.candidates.#").Int() > 0
}

/**
 * @brief 将 Gemini 内嵌 RPC 错误状态转换为 HTTP 状态以便路由。
 * @param failure 仅含错误的 Gemini 事件中的错误值。
 * @return HTTP 等价状态，无可识别的状态时为 502。
 */
func geminiSSEErrorHTTPStatus(failure gjson.Result) int {
	code := geminiSSEErrorCode(failure.Get("code"))
	if code < http.StatusBadRequest || code > 599 {
		statusCode := geminiSSEErrorCode(failure.Get("status_code"))
		if code == 0 || statusCode >= http.StatusBadRequest && statusCode <= 599 {
			code = statusCode
		}
	}
	return antigravityauth.RPCErrorHTTPStatus(code, failure.Get("status").Str)
}

/**
 * @brief 读取 Gemini 错误中的正整数 HTTP 或 gRPC 代码。
 * @param value 上游提供的 JSON 数字或十进制数字字符串。
 * @return 整数代码，类型不符、非整数、非正数或溢出时为 0。
 */
func geminiSSEErrorCode(value gjson.Result) int {
	raw := value.Raw
	if value.Type == gjson.String {
		raw = strings.TrimSpace(value.Str)
	}
	if value.Type != gjson.Number && value.Type != gjson.String || strings.HasPrefix(raw, "+") {
		return 0
	}
	code, err := strconv.Atoi(raw)
	if err != nil || code <= 0 {
		return 0
	}
	return code
}

/**
 * @brief 识别 Gemini 注入的稀疏过滤通知帧，保留正常生成和用量证据
 * @param event 已解析的上游事件
 * @return 严格匹配的通知文字；普通生成帧返回空串
 */
func geminiFilterNotice(event map[string]any) string {
	for _, key := range []string{"responseId", "modelVersion", "usageMetadata", "usage_metadata", "cpaUsageMetadata", "cpa_usage_metadata"} {
		if _, exists := event[key]; exists {
			return ""
		}
	}
	candidates, _ := event["candidates"].([]any)
	if len(candidates) != 1 {
		return ""
	}
	candidate, _ := candidates[0].(map[string]any)
	for _, key := range []string{"index", "safetyRatings", "citationMetadata"} {
		if _, exists := candidate[key]; exists {
			return ""
		}
	}
	finishReason, _ := candidate["finishReason"].(string)
	content, _ := candidate["content"].(map[string]any)
	role, _ := content["role"].(string)
	if strings.TrimSpace(finishReason) != "" || strings.TrimSpace(role) != "" {
		return ""
	}
	parts, _ := content["parts"].([]any)
	if len(parts) != 1 {
		return ""
	}
	part, _ := parts[0].(map[string]any)
	for _, key := range []string{"thought", "thoughtSignature", "functionCall"} {
		if _, exists := part[key]; exists {
			return ""
		}
	}
	text, _ := part["text"].(string)
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "This request was blocked by Gemini's filters.") &&
		strings.Contains(text, "https://policies.google.com/terms/generative-ai/use-policy") {
		return text
	}
	return ""
}

/**
 * @brief 仅在干净 EOF 且上游未完成时将未解除的过滤通知判为请求错误
 * @param streamErr 上游读取或取消错误
 * @return 过滤通知对应的客户端错误，或原有读取错误；正常流返回 nil
 */
func (p *sseUsageParser) geminiFilterBlockError(streamErr error) error {
	if streamErr == nil && p.lastError == nil && !p.streamComplete && p.geminiFilterNotice != "" {
		return fmt.Errorf("%w: %s", util.ErrUpstreamPromptBlocked, p.geminiFilterNotice)
	}
	return streamErr
}

// GetUsage 获取累积的usage统计
// 重要: 返回的inputTokens已归一化为"可计费输入token"
// - OpenAI/Codex: input/prompt_tokens 包含 cached_tokens 与 cache_write_tokens，已自动扣除避免双计
// - Gemini: promptTokenCount包含cachedContentTokenCount，已自动扣除
// - Claude: input_tokens本身就是非缓存部分，无需处理
func (p *sseUsageParser) GetUsage() (inputTokens, outputTokens, cacheRead, cacheCreation int) {
	return p.normalizedUsage(p.upstreamProtocol)
}

func (u *usageAccumulator) normalizedUsage(upstreamProtocol string) (inputTokens, outputTokens, cacheRead, cacheCreation int) {
	billableInput := u.InputTokens

	// OpenAI/Codex/Gemini语义归一化: prompt_tokens/input_tokens 包含缓存分项，需扣除避免双计
	// - cached_tokens / cache_read → CacheReadInputTokens
	// - cache_write_tokens / cache_creation → CacheCreationInputTokens（仅 openai/codex 计入 input）
	// 设计原则: 平台差异在解析层处理，计费层无需关心
	if upstreamProtocol == "openai" || upstreamProtocol == "codex" || upstreamProtocol == "gemini" {
		includedCache := u.CacheReadInputTokens
		if upstreamProtocol == "openai" || upstreamProtocol == "codex" {
			includedCache += u.CacheCreationInputTokens
		}
		if includedCache > 0 {
			if includedCache <= u.InputTokens {
				billableInput = u.InputTokens - includedCache
			} else {
				log.Printf("[WARN] %s usage 中 cacheRead(%d)+cacheCreation(%d) > inputTokens(%d)，将 inputTokens 视为非缓存 token",
					upstreamProtocol, u.CacheReadInputTokens, u.CacheCreationInputTokens, u.InputTokens)
			}
		}
	}

	return billableInput, u.OutputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens
}

// [INFO] GetLastError 返回SSE流中检测到的最后一个error事件
func (p *sseUsageParser) GetLastError() []byte {
	return p.lastError
}

// recordError 记录流内错误事件。部分中转站会在带详情的 error 事件前后补发
// 不含 error 的 response.failed；不能让它覆盖已记录的详情，否则错误码丢失、
// 无法分类和修复。
func (p *sseUsageParser) recordError(data []byte) {
	if sseErrorHasDetail(p.lastError) && !sseErrorHasDetail(data) {
		return
	}
	p.lastError = data
}

// sseErrorHasDetail 判断错误事件是否带有可分类的错误详情：顶层 error/code/message，
// response.error（OpenAI Responses 的 response.failed）或中转包装的 body.error。
func sseErrorHasDetail(data []byte) bool {
	for _, path := range []string{"error", "response.error", "body.error"} {
		v := gjson.GetBytes(data, path)
		if (v.IsObject() && len(v.Map()) > 0) || (v.Type == gjson.String && v.String() != "") {
			return true
		}
	}
	return gjson.GetBytes(data, "code").String() != "" || gjson.GetBytes(data, "message").String() != ""
}

// IsStreamComplete 返回上游是否已给出语义终态。
func (p *sseUsageParser) IsStreamComplete() bool {
	return p.streamComplete
}

// IsStreamEnded 返回是否已收到协议的最后一个事件，之后可以停止读取上游。
func (p *sseUsageParser) IsStreamEnded() bool {
	return p.streamEnded
}

func (p *sseUsageParser) HasStreamOutput() bool {
	return p.hasStreamOutput
}

/**
 * @brief 判断是否收到可结束上游首字节等待的流元数据。
 * @return 收到元数据时为 true，即使流随后已有实际输出；尚未收到时为 false。
 */
func (p *sseUsageParser) HasStreamMetadata() bool {
	return p.hasStreamMetadata
}

/**
 * @brief 判断 OpenAI 流是否只有无有效输出的结束标记，支持在上游关闭连接前换渠。
 * @return OpenAI 流已收到结束标记且没有输出时为 true。
 */
func (p *sseUsageParser) isEmptyOpenAIStreamEnd() bool {
	return p.upstreamProtocol == util.ProtocolOpenAI && p.streamEnded && !p.hasStreamOutput && p.lastError == nil
}

func (p *sseUsageParser) GetResponsesTurnResult() (responsesWebsocketTurnResult, bool) {
	return p.responsesTurnResult, p.hasResponsesTurn
}

// isResponsesMetadataEvent 判断 Responses 流事件是否只是元数据（非语义输出）。
// response.created/queued/in_progress 不算语义输出，出现 error 时仍可切换渠道重试。
// response.metadata 只携带提示审核标记，上游会把它插在 in_progress 与
// server_is_overloaded 之间（CLIProxyAPI #6856、sub2api e068c3d02）。
// 无 type 的负载由实际协议按各自的内容格式处理。
func isResponsesMetadataEvent(payloadType string) bool {
	switch payloadType {
	case "response.created", "response.queued", "response.in_progress",
		"codex.rate_limits", "codex.response.metadata", "response.metadata":
		return true
	default:
		return false
	}
}

// isResponsesPreOutputEvent 判断 Responses 流事件是否尚无可观察输出：元数据，或只宣告
// 条目/片段而内容仍为空的骨架（对齐 CLIProxyAPI isCodexBootstrapBufferableEvent）。
// 上游会在过载拒绝前先发这些空骨架，按输出提交会把随后的拒绝漏给客户端。
// 清单刻意封闭：web_search_call 等服务端工具宣告时已在执行，换渠道重放会重复副作用，
// 未识别的条目与片段类型一律按已输出处理。
func isResponsesPreOutputEvent(eventType, data string) bool {
	switch eventType {
	case "response.output_item.added":
		return isResponsesEmptyOutputItem(gjson.Get(data, "item"))
	case "response.content_part.added", "response.reasoning_summary_part.added":
		return isResponsesEmptyPart(gjson.Get(data, "part"))
	default:
		return isResponsesMetadataEvent(eventType)
	}
}

func isResponsesEmptyOutputItem(item gjson.Result) bool {
	switch item.Get("type").String() {
	case "message":
		return isResponsesEmptyParts(item.Get("content"))
	case "reasoning":
		return item.Get("encrypted_content").String() == "" &&
			isResponsesEmptyParts(item.Get("summary")) && isResponsesEmptyParts(item.Get("content"))
	case "function_call":
		return item.Get("arguments").String() == ""
	case "custom_tool_call":
		return item.Get("input").String() == ""
	default:
		return false
	}
}

func isResponsesEmptyParts(parts gjson.Result) bool {
	for _, part := range parts.Array() {
		if !isResponsesEmptyPart(part) {
			return false
		}
	}
	return true
}

// isResponsesEmptyPart 只认已知的文本片段：其他类型可能把内容放在这里看不到的字段
// （如 output_audio 的 audio），按已输出处理。
func isResponsesEmptyPart(part gjson.Result) bool {
	switch part.Get("type").String() {
	case "output_text", "summary_text", "text", "reasoning_text":
		return part.Get("text").String() == ""
	case "refusal":
		return part.Get("refusal").String() == ""
	default:
		return false
	}
}

// responsesEmptyIncompleteErrorPayload 复用流中断错误码：分类为 599，
// 冷却当前模型并切换候选；候选耗尽时 Responses WS 客户端按中断重放。
const responsesEmptyIncompleteErrorPayload = `{"type":"error","error":{"type":"server_error","code":"` +
	responsesWebsocketInterruptedCode + `","message":"upstream terminated with incomplete empty response (0 tokens)"}}`

/**
 * @brief 识别 Responses 上游在无输出时静默中止的终态，以便尝试其他渠道。
 * @param eventType SSE 数据的 type 字段，缺失时采用 event 行。
 * @param data SSE 事件的 JSON 数据。
 * @return 不完整终态没有 output 且 output_tokens 明确为数字 0 时返回 true。
 * @note 调用方须保证此前没有语义输出。内容过滤及客户端中断的确认会直接结束请求。
 */
func isEmptyResponsesIncomplete(eventType, data string) bool {
	if eventType != "response.incomplete" && eventType != "response.done" {
		return false
	}
	response := gjson.Get(data, "response")
	if eventType == "response.done" && !strings.EqualFold(strings.TrimSpace(response.Get("status").String()), "incomplete") {
		return false
	}
	switch response.Get("incomplete_details.reason").String() {
	case "content_filter", "interrupted":
		return false
	}
	if output := response.Get("output"); output.IsArray() && len(output.Array()) > 0 {
		return false
	}
	outputTokens := response.Get("usage.output_tokens")
	return outputTokens.Type == gjson.Number && strings.TrimSpace(outputTokens.Raw) == "0"
}

func isImagesStreamTerminal(eventType string) bool {
	return eventType == "image_generation.completed" || eventType == "image_edit.completed"
}

// sseJSONObjectMap 解析单个 SSE 帧。
//
// 值构造用 gjson 是刻意的：gjson 对重复成员采用前者，和 parseEvent 里用
// gjson.Get(data, "response") 提取 Responses 终态的那条路径一致，避免同一帧的
// usage 和 response 取自两个不同的成员。这只统一 parseEvent 内共同裁决同一帧的
// 两条路径，不代表全仓库 JSON 读取语义已经统一。
//
// 守卫用 encoding/json 而不是 gjson.ValidBytes：两者只在嵌套深度上分歧——
// encoding/json 有 10000 层硬上限，gjson 无上限且随后 root.Value() 的物化是
// O(n²)，1 MiB 以内的深嵌套帧实测可烧掉 20 秒以上 CPU。非法 \u 转义、尾随数据、
// 多余逗号等其余分歧点两者判定一致，典型帧上多付约 18 ns。
func sseJSONObjectMap(raw []byte) (map[string]any, error) {
	if !json.Valid(raw) {
		return nil, sseJSONSyntaxError(raw)
	}
	root := gjson.ParseBytes(raw)
	event, ok := root.Value().(map[string]any)
	if !ok {
		if root.Type == gjson.Null {
			return nil, errors.New("JSON object expected, got null")
		}
		return nil, errors.New("JSON object expected")
	}
	return event, nil
}

// sseJSONSyntaxError 只在守卫已判定失败后调用，重新解析一次换取定位信息。
// json.Valid 是布尔的，而 sonic 的错误原本带 index——上游帧坏在哪个字节是排障的
// 起点，不能因为换了守卫就丢掉。多扫一遍只发生在失败路径，热路径不受影响。
func sseJSONSyntaxError(raw []byte) error {
	var probe json.RawMessage
	err := json.Unmarshal(raw, &probe)
	if err == nil {
		return errors.New("invalid JSON object")
	}
	if syntaxErr, ok := errors.AsType[*json.SyntaxError](err); ok {
		return fmt.Errorf("invalid JSON object at offset %d: %w", syntaxErr.Offset, err)
	}
	return fmt.Errorf("invalid JSON object: %w", err)
}

// markSSETerminalFromRaw 用廉价字段在解析失败的帧上补认终态。只认语法完整的首个
// JSON 值：gjson 对未闭合结构是宽松的，能从被截断的字节里读出 finish_reason，把真实
// 中断的流记成完整流——那正是 599 要抓的故障。反过来，尾随垃圾之前的那个值本身是完整
// 的，不该因为帧尾多了字节就把一次送达完整的响应误判成中断。
func markSSETerminalFromRaw(p *sseUsageParser, eventType, data string) {
	var first json.RawMessage
	if err := json.NewDecoder(strings.NewReader(data)).Decode(&first); err != nil {
		return
	}
	payload := string(first)
	event := gjson.Parse(payload)
	effectiveType := cmp.Or(event.Get("type").Str, eventType)
	if effectiveType == "message_stop" || isSuccessfulResponsesTerminal(responsesTerminalType(effectiveType, event)) {
		p.streamComplete, p.streamEnded = true, true
	}
	if isImagesStreamTerminal(effectiveType) {
		p.streamComplete, p.streamEnded = true, true
	}
	openAIComplete := gjsonOpenAIStreamComplete(payload)
	if openAIComplete && p.upstreamProtocol == util.ProtocolOpenAI {
		p.hasStreamOutput = true
	}
	if openAIComplete || gjsonGeminiStreamComplete(payload) || gjsonAnthropicStreamComplete(payload) {
		p.streamComplete = true
	}
}

func gjsonAnthropicStreamComplete(data string) bool {
	return gjson.Get(data, "type").String() == "message_delta" &&
		strings.TrimSpace(gjson.Get(data, "delta.stop_reason").String()) != ""
}

func gjsonOpenAIStreamComplete(data string) bool {
	choices := gjson.Get(data, "choices")
	if !choices.IsArray() {
		return false
	}
	for _, choice := range choices.Array() {
		reason := choice.Get("finish_reason")
		if !reason.Exists() || reason.Type == gjson.Null {
			continue
		}
		if reason.Type == gjson.String && strings.TrimSpace(reason.String()) == "" {
			continue
		}
		return true
	}
	return false
}

/**
 * @brief 识别 Gemini 流的候选终态或提示词拒绝，跳过占位结束原因。
 * @param data 上游 SSE JSON 数据。
 * @return 任一候选真正终止或提示词被拒绝时为 true。
 */
func gjsonGeminiStreamComplete(data string) bool {
	if strings.TrimSpace(gjson.Get(data, "promptFeedback.blockReason").String()) != "" {
		return true
	}
	_, terminal := protocolcommon.AntigravityTerminalFinishReason([]byte(data))
	return terminal
}

/**
 * @brief 读取成功结束的 Responses 回包或 Chat 分片实际声明的计费档位。
 * @param eventType 优先取 JSON 的事件类型，缺失时取 SSE event 行。
 * @param payloadType JSON 中声明的事件类型，缺失或非字符串时为空。
 * @param terminalType 已归一的 Responses 终态，非终态为空。
 * @param event 上游事件正文，缺失时可为 nil。
 * @return 已知的实际档位；未声明、未知档位或请求回显返回空字符串。
 */
func observedServiceTierFromEvent(eventType, payloadType, terminalType string, event map[string]any) string {
	if event == nil {
		return ""
	}
	if !isSuccessfulResponsesTerminal(terminalType) && eventType != "" {
		// Responses 的 typed delta 一律忽略，避免读取请求回显；没有 type
		// 的自定义 Chat 事件仍可读取 service_tier。
		if payloadType != "" || isResponsesMetadataEvent(eventType) {
			return ""
		}
	}

	if tier, ok := event["service_tier"].(string); ok {
		return normalizeBillingServiceTier(tier)
	}
	if response, ok := event["response"].(map[string]any); ok {
		if tier, ok := response["service_tier"].(string); ok {
			return normalizeBillingServiceTier(tier)
		}
	}
	return ""
}

/**
 * @brief 识别未给出结束原因的 OpenAI 分片中仅携带角色或用量等元数据的帧。
 * @param payload 已解码的 SSE JSON 对象。
 * @return 已识别为 OpenAI completion 分片且没有实际输出时为 true。
 * @note 保留旧 Completions 的 text、非标准 message 以及非空的扩展 delta 字段。
 */
func isOpenAIStreamMetadata(payload map[string]any) bool {
	choices, ok := payload["choices"].([]any)
	if !ok {
		return payload["object"] == "chat.completion.chunk"
	}
	for _, item := range choices {
		choice, _ := item.(map[string]any)
		if text, _ := choice["text"].(string); text != "" {
			return false
		}
		for _, name := range []string{"delta", "message"} {
			message, _ := choice[name].(map[string]any)
			for field, value := range message {
				if field != "role" && hasOpenAIStreamFieldValue(value) {
					return false
				}
			}
		}
	}
	return true
}

/**
 * @brief 判断 OpenAI 增量字段是否包含实际值。
 * @param value 已解码的字段值，可为 null。
 * @return null、空字符串、空数组和空对象返回 false；其他值返回 true。
 */
func hasOpenAIStreamFieldValue(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	default:
		return true
	}
}

// openAIStreamPayloadComplete 判断 Chat Completions 分片是否给出终态。
// 非空 finish_reason 代表该 choice 已结束；空串是部分中转的占位写法，不算终态。
func openAIStreamPayloadComplete(payload map[string]any) bool {
	choices, _ := payload["choices"].([]any)
	for _, item := range choices {
		choice, _ := item.(map[string]any)
		if choice == nil {
			continue
		}
		finishReason, ok := choice["finish_reason"]
		if !ok || finishReason == nil {
			continue
		}
		if reason, isString := finishReason.(string); isString && strings.TrimSpace(reason) == "" {
			continue
		}
		return true
	}
	return false
}

// anthropicStreamPayloadComplete 判断 Anthropic 流分片是否给出终态：message_delta 带非空
// stop_reason 时回复已经完整，随后的 message_stop 只是收尾事件。
func anthropicStreamPayloadComplete(payload map[string]any) bool {
	if payloadType, _ := payload["type"].(string); payloadType != "message_delta" {
		return false
	}
	delta, _ := payload["delta"].(map[string]any)
	reason, _ := delta["stop_reason"].(string)
	return strings.TrimSpace(reason) != ""
}

/**
 * @brief 区分 Gemini 可见输出与真实思考；签名载体和空对象不算输出。
 * @param payload 已解码的 Gemini 响应或流事件，不含 provider 信封。
 * @return 是否包含非空白文本、有效工具/媒体/执行结果或搜索依据。
 * @return 是否包含真实思考内容；用于保持思考首字节及时下发。
 */
func geminiPayloadOutput(payload map[string]any) (bool, bool) {
	visible, thought := false, false
	candidates, _ := payload["candidates"].([]any)
	for _, item := range candidates {
		candidate, _ := item.(map[string]any)
		grounding, _ := candidate["groundingMetadata"].(map[string]any)
		chunks, _ := grounding["groundingChunks"].([]any)
		visible = visible || len(chunks) > 0
		content, _ := candidate["content"].(map[string]any)
		parts, _ := content["parts"].([]any)
		for _, item := range parts {
			part, _ := item.(map[string]any)
			text, _ := part["text"].(string)
			hasContent := geminiPartHasStructuredOutput(part)
			if isThought, _ := part["thought"].(bool); isThought {
				thought = thought || text != "" || hasContent
			} else {
				visible = visible || strings.TrimSpace(text) != "" || hasContent
			}
		}
	}
	return visible, thought
}

/**
 * @brief 检查 Gemini part 中实际生成的结构化内容，兼容官方两种字段拼写。
 * @param part 上游 part 对象。
 * @return 有工具身份/参数、媒体、可执行代码、执行结果或音频转录文本时为 true。
 */
func geminiPartHasStructuredOutput(part map[string]any) bool {
	for _, key := range []string{"functionCall", "function_call"} {
		call, _ := part[key].(map[string]any)
		for _, field := range []string{"name", "id"} {
			if value, _ := call[field].(string); strings.TrimSpace(value) != "" {
				return true
			}
		}
		if args, _ := call["args"].(map[string]any); len(args) > 0 {
			return true
		}
		for _, field := range []string{"partialArgs", "partial_args"} {
			if args, _ := call[field].([]any); len(args) > 0 {
				return true
			}
		}
	}
	for _, fields := range [][2]string{
		{"inlineData", "data"}, {"inline_data", "data"},
		{"fileData", "fileUri"}, {"fileData", "file_uri"},
		{"file_data", "fileUri"}, {"file_data", "file_uri"},
		{"executableCode", "code"}, {"executable_code", "code"},
		{"codeExecutionResult", "output"}, {"codeExecutionResult", "outcome"},
		{"code_execution_result", "output"}, {"code_execution_result", "outcome"},
		{"audioTranscription", "text"}, {"audio_transcription", "text"},
	} {
		value, _ := part[fields[0]].(map[string]any)
		if text, _ := value[fields[1]].(string); strings.TrimSpace(text) != "" {
			return true
		}
	}
	return false
}

/**
 * @brief 识别上游明确的生成异常，不把正常限长和内容拒绝当作可重试失败。
 * @param payload Gemini 响应或流事件的 JSON。
 * @return 已识别的异常 finishReason；正常或未知原因返回空字符串。
 */
func geminiAbnormalFinishReason(payload []byte) string {
	candidates := protocolutil.GetGJSONBytesNoCopy(payload, "candidates")
	for _, candidate := range candidates.Array() {
		reason, _ := protocolcommon.AntigravityCandidateTerminalFinishReason(candidate)
		switch reason {
		case "MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL", "MALFORMED_RESPONSE":
			return reason
		}
	}
	return ""
}

/**
 * @brief 将零输出异常表示为可跨协议传递的上游错误。
 * @param message 错误说明。
 * @return 带 gemini_zero_output 错误码的 JSON。
 */
func geminiZeroOutputErrorBody(message string) []byte {
	return fmt.Appendf(nil, `{"error":{"type":"api_error","code":"gemini_zero_output","message":%q}}`, message)
}

/**
 * @brief 在协议转换前识别 Gemini 非流式零输出异常，已有有效输出保持原语义。
 * @param response 已去除 provider 信封的响应 JSON。
 * @param antigravityOAuth 是否来自必须返回非空 response 对象的 Antigravity。
 * @return 零输出异常错误体；其他响应返回 nil，由原有响应校验继续处理。
 */
func geminiNonStreamResponseErrorBody(response []byte, antigravityOAuth bool) []byte {
	payload, err := sseJSONObjectMap(response)
	if err != nil {
		return nil
	}
	if antigravityOAuth && len(payload) == 0 {
		return geminiZeroOutputErrorBody("Antigravity returned an empty response object")
	}
	if reason := geminiAbnormalFinishReason(response); reason != "" {
		if visible, _ := geminiPayloadOutput(payload); !visible {
			return geminiZeroOutputErrorBody("Gemini response finished with " + reason)
		}
	}
	return nil
}

/**
 * @brief 流结束时拒绝只有签名、空壳或用量且没有正常终态的 Gemini 流。
 * @note 仅补充没有既有上游错误的解析状态，不覆盖传输错误与取消。
 */
func (p *sseUsageParser) finalizeGeminiOutput() {
	if p.geminiSawPayload && !p.hasStreamOutput && !p.streamComplete && p.lastError == nil {
		p.recordError(geminiZeroOutputErrorBody("Gemini stream closed with zero output"))
	}
}

// isHeartbeatEventType 判断事件类型是否为纯心跳。
// Codex 上游在响应开始与终态之间插入 `event: keepalive`
// （data: {"type":"keepalive","sequence_number":N}）。它和 ping 一样只是保活，
// 既不是语义输出（否则 deferredWriter 提前 commit，后续 error 无法切渠道），
// 也不能阻止首个语义输出前的重试。
func isHeartbeatEventType(eventType string) bool {
	switch eventType {
	case "ping", "keepalive":
		return true
	default:
		return false
	}
}

// isErrorPayload 检测 data 是否为 error 事件 JSON，用于兼容不带 event: error 行的不规范上游。
// 判定：
//  1. 顶层 type=="error"（Anthropic 风格）
//  2. 顶层 type=="response.failed"（OpenAI Responses 失败终态）
//  3. 顶层 error 字段为非空对象（聚合站风格）
//  4. response.error 为非空对象，或 response.status=="failed"
//  5. 缺少 type 的错误帧（见 codexResponseEventType；code+message 兜底仅在 codexUpstream 时启用）
func isErrorPayload(data string, codexUpstream bool) bool {
	if data == "" {
		return false
	}
	// 快速过滤：常见错误帧至少包含 error / failed / code 关键字之一
	if !strings.Contains(data, `"error"`) &&
		!strings.Contains(data, `"response.failed"`) &&
		!strings.Contains(data, `"failed"`) &&
		!strings.Contains(data, `"code"`) {
		return false
	}
	if codexResponseEventType([]byte(data), codexUpstream) == "error" {
		return true
	}
	var event struct {
		Type     string          `json:"type"`
		Error    json.RawMessage `json:"error"`
		Response *struct {
			Status string          `json:"status"`
			Error  json.RawMessage `json:"error"`
		} `json:"response"`
	}
	if json.Unmarshal([]byte(data), &event) != nil {
		return false
	}
	switch event.Type {
	case "error", "response.failed":
		return true
	}
	if isNonEmptyJSONObject(event.Error) {
		return true
	}
	if event.Response != nil {
		if strings.EqualFold(strings.TrimSpace(event.Response.Status), "failed") {
			return true
		}
		if isNonEmptyJSONObject(event.Response.Error) {
			return true
		}
	}
	return false
}

func isNonEmptyJSONObject(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return false
	}
	return strings.HasPrefix(trimmed, "{")
}

func (p *jsonUsageParser) Feed(data []byte) error {
	if len(data) > 0 {
		p.hasBody = true
	}
	p.scanJSONUsage(data)

	if p.truncated {
		return nil
	}
	if p.buffer.Len()+len(data) > maxUsageBodySize {
		p.truncated = true
		p.buffer = bytes.Buffer{}
		log.Printf("[WARN] usage 响应体超过最大长度（%d 字节），切换到流式 usage 提取", maxUsageBodySize)
		return nil
	}
	_, err := p.buffer.Write(data)
	return err
}

/**
 * @brief 跨分片提取用量，避免把 Gemini 工具参数里的同名字段当成响应计数。
 * @param data 原始 JSON 或 SSE 分片。
 */
func (p *jsonUsageParser) scanJSONUsage(data []byte) {
	for _, b := range data {
		if p.scanCaptureKey != "" {
			p.scanJSONCaptureByte(b)
			continue
		}
		if p.scanInString {
			p.scanJSONStringByte(b)
			continue
		}
		if p.scanExpectValue {
			if isJSONWhitespace(b) {
				continue
			}
			switch p.scanPendingKey {
			case "usage", "usageMetadata", "usage_metadata", "tool_usage":
				if b == '{' {
					p.startJSONValueCapture(b)
					continue
				}
			case "cpaUsageMetadata", "cpa_usage_metadata":
				if b == '{' && p.filteredUsage != nil && !p.geminiUsage.Present {
					p.startJSONValueCapture(b)
					continue
				}
			case "service_tier":
				if b == '"' {
					p.startJSONValueCapture(b)
					continue
				}
			}
			p.clearJSONPendingKey()
		}
		if p.scanHaveToken {
			if isJSONWhitespace(b) {
				continue
			}
			if b == ':' && (p.upstreamProtocol != util.ProtocolGemini || p.scanObjectDepth == 1) {
				p.scanPendingKey = p.scanStringToken
				p.scanExpectValue = true
				p.scanHaveToken = false
				p.scanStringToken = ""
				continue
			}
			p.scanHaveToken = false
			p.scanStringToken = ""
		}
		switch b {
		case '{':
			p.scanObjectDepth++
		case '}':
			p.scanObjectDepth--
		case '"':
			p.scanInString = true
			p.scanEscape = false
			p.scanStringBuf = p.scanStringBuf[:0]
			p.scanStringTooLong = false
		}
	}
}

func (p *jsonUsageParser) scanJSONStringByte(b byte) {
	if p.scanEscape {
		p.scanEscape = false
		p.appendJSONKeyByte(b)
		return
	}
	switch b {
	case '\\':
		p.scanEscape = true
	case '"':
		p.scanInString = false
		if !p.scanStringTooLong {
			p.scanHaveToken = true
			p.scanStringToken = string(p.scanStringBuf)
		}
	default:
		p.appendJSONKeyByte(b)
	}
}

func (p *jsonUsageParser) appendJSONKeyByte(b byte) {
	if p.scanStringTooLong {
		return
	}
	if len(p.scanStringBuf) >= maxJSONKeySize {
		p.scanStringTooLong = true
		p.scanStringBuf = p.scanStringBuf[:0]
		return
	}
	p.scanStringBuf = append(p.scanStringBuf, b)
}

func (p *jsonUsageParser) startJSONValueCapture(first byte) {
	p.scanCaptureKey = p.scanPendingKey
	p.scanCaptureBuf = p.scanCaptureBuf[:0]
	p.scanCaptureDepth = 0
	p.scanCaptureString = false
	p.scanCaptureEscape = false
	p.scanCaptureDiscard = false
	p.clearJSONPendingKey()
	p.scanJSONCaptureByte(first)
}

func (p *jsonUsageParser) scanJSONCaptureByte(b byte) {
	if !p.scanCaptureDiscard {
		if len(p.scanCaptureBuf) >= maxJSONUsageFragmentSize {
			p.scanCaptureDiscard = true
			p.scanCaptureBuf = p.scanCaptureBuf[:0]
		} else {
			p.scanCaptureBuf = append(p.scanCaptureBuf, b)
		}
	}

	if p.scanCaptureString {
		if p.scanCaptureEscape {
			p.scanCaptureEscape = false
			return
		}
		switch b {
		case '\\':
			p.scanCaptureEscape = true
		case '"':
			p.scanCaptureString = false
			if p.scanCaptureDepth == 0 {
				p.finishJSONValueCapture()
			}
		}
		return
	}

	switch b {
	case '"':
		p.scanCaptureString = true
	case '{':
		p.scanCaptureDepth++
	case '}':
		if p.scanCaptureDepth > 0 {
			p.scanCaptureDepth--
		}
		if p.scanCaptureDepth == 0 {
			p.finishJSONValueCapture()
		}
	}
}

/**
 * @brief 仅在完整捕获并解析用量片段后更新计数。
 */
func (p *jsonUsageParser) finishJSONValueCapture() {
	key := p.scanCaptureKey
	discard := p.scanCaptureDiscard
	if !discard && len(p.scanCaptureBuf) > 0 {
		switch key {
		case "usage", "usageMetadata", "usage_metadata":
			var usage map[string]any
			if err := json.Unmarshal(p.scanCaptureBuf, &usage); err == nil {
				p.applyUsageMap(usage)
			}
		case "cpaUsageMetadata", "cpa_usage_metadata":
			var usage map[string]any
			if json.Unmarshal(p.scanCaptureBuf, &usage) == nil && p.applyGeminiUsage(usage, p.filteredUsage) {
				p.usageVersion++
			}
		case "tool_usage":
			var toolUsage map[string]any
			if err := json.Unmarshal(p.scanCaptureBuf, &toolUsage); err == nil {
				p.applyToolUsageMap(toolUsage, "")
			}
		case "service_tier":
			var tier string
			if err := json.Unmarshal(p.scanCaptureBuf, &tier); err == nil && tier != "" {
				if normalized := normalizeBillingServiceTier(tier); normalized != "" {
					p.ServiceTier = normalized
				}
			}
		}
	}
	p.scanCaptureKey = ""
	p.scanCaptureBuf = p.scanCaptureBuf[:0]
	p.scanCaptureDepth = 0
	p.scanCaptureString = false
	p.scanCaptureEscape = false
	p.scanCaptureDiscard = false
}

/**
 * @brief 记录 Anthropic 用量中的实际速度，保留上游降至 standard 的计费依据。
 * @param usage 上游用量；缺失、非字符串或未知速度保留已有计费档位。
 */
func (u *usageAccumulator) observeUsageSpeed(usage map[string]any) {
	speed, _ := usage["speed"].(string)
	switch speed := normalizeBillingServiceTier(speed); speed {
	case "fast", "standard":
		u.ServiceTier = speed
	}
}

/**
 * @brief 将非流式响应的用量快照用于计费。
 * @param usage 上游声明的用量；nil 不更新计费数据。
 */
func (p *jsonUsageParser) applyUsageMap(usage map[string]any) {
	p.observeUsageSpeed(usage)
	p.applyUsage(usage, p.upstreamProtocol)
}

func (p *jsonUsageParser) clearJSONPendingKey() {
	p.scanPendingKey = ""
	p.scanExpectValue = false
}

func isJSONWhitespace(b byte) bool {
	return b == ' ' || b == '\n' || b == '\r' || b == '\t'
}

// countTokensResult 读取 count_tokens 响应顶层的 input_tokens。它是计数结果而非生成用量，
// 不放进 GetUsage，避免其它响应里同名顶层字段被误计。
func (p *jsonUsageParser) countTokensResult() int {
	if p.truncated {
		return 0
	}
	return int(gjson.GetBytes(p.buffer.Bytes(), "input_tokens").Int())
}

/**
 * @brief 读取响应的累计用量，Gemini 分块数组按响应顺序应用用量快照。
 * @return 非缓存输入 token 数，缺失时为零。
 * @return 输出 token 数，缺失时为零。
 * @return 缓存读取 token 数，缺失时为零。
 * @return 缓存写入 token 数，缺失时为零。
 */
func (p *jsonUsageParser) GetUsage() (inputTokens, outputTokens, cacheRead, cacheCreation int) {
	if p.truncated {
		return p.normalizedUsage(p.upstreamProtocol)
	}
	if p.buffer.Len() == 0 {
		return p.normalizedUsage(p.upstreamProtocol)
	}

	data := p.buffer.Bytes()

	// 兼容 text/plain SSE 回退：上游偶尔用 text/plain 发送 SSE 事件
	if looksLikeSSE(data) {
		sseParser := newSSEUsageParser(p.upstreamProtocol)
		if err := sseParser.Feed(data); err != nil {
			log.Printf("[WARN] 类 SSE 格式的 usage 解析失败: %v", err)
		} else {
			p.ServiceTier = sseParser.ServiceTier
			p.ThinkingEffort = sseParser.GetThinkingEffort()
			p.ReasoningTokens = sseParser.GetReasoningTokens()
			// 复制原始字段而非合计：p 自身的扫描可能已记下 web_search 次数，混用会重复计费。
			p.ToolCostUSD = sseParser.ToolCostUSD
			p.WebSearchRequests = sseParser.WebSearchRequests
			p.ImageUsage = sseParser.GetImageUsage()
			p.ResponseModel = sseParser.GetResponseModel()
			p.CodexHasCredits = sseParser.GetCodexHasCredits()
			return sseParser.GetUsage()
		}
	}

	if p.upstreamProtocol == util.ProtocolGemini && bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
		var chunks []map[string]any
		if err := json.Unmarshal(data, &chunks); err != nil {
			log.Printf("[WARN] usage JSON 解析失败: %v", err)
			return 0, 0, 0, 0
		}
		// 整体解码后只采信分块的协议字段，排除增量扫描可能读到的工具参数。
		p.usageAccumulator = usageAccumulator{}
		for _, chunk := range chunks {
			p.captureResponseModel(chunk, p.upstreamProtocol)
			p.applyUsageMap(extractUsage(chunk))
		}
		return p.normalizedUsage(p.upstreamProtocol)
	}

	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		log.Printf("[WARN] usage JSON 解析失败: %v", err)
		return 0, 0, 0, 0
	}
	p.captureResponseModel(payload, p.upstreamProtocol)

	usage := extractUsage(payload)
	// Anthropic fast mode: 从 usage.speed 推断计费层级
	p.applyUsageMap(usage)
	p.applyToolUsageFromPayload(payload)
	if effort := extractThinkingEffortFromPayload(payload); effort != "" {
		p.ThinkingEffort = effort
	}

	// 非流式 JSON 整体就是响应体，可直接读取顶层或 response 内的档位。
	if tier, ok := payload["service_tier"].(string); ok && tier != "" {
		if normalized := normalizeBillingServiceTier(tier); normalized != "" {
			p.ServiceTier = normalized
		}
	} else if resp, ok := payload["response"].(map[string]any); ok {
		if tier, ok := resp["service_tier"].(string); ok && tier != "" {
			if normalized := normalizeBillingServiceTier(tier); normalized != "" {
				p.ServiceTier = normalized
			}
		}
	}

	return p.normalizedUsage(p.upstreamProtocol)
}

// [INFO] GetLastError 返回nil（jsonUsageParser不处理SSE error事件）
func (p *jsonUsageParser) GetLastError() []byte {
	return nil // JSON解析器不处理SSE error事件
}

// [INFO] IsStreamComplete 返回false（非流式请求无结束标志概念）
func (p *jsonUsageParser) IsStreamComplete() bool {
	return false // JSON解析器不处理流结束标志
}

func (p *jsonUsageParser) HasStreamOutput() bool {
	return p.hasBody
}

/**
 * @brief JSON 整体响应不存在单独的流元数据事件。
 * @return 始终为 false。
 */
func (p *jsonUsageParser) HasStreamMetadata() bool {
	return false
}

func (p *jsonUsageParser) GetResponsesTurnResult() (responsesWebsocketTurnResult, bool) {
	return responsesWebsocketTurnResult{}, false
}

func (u *usageAccumulator) applyToolUsageFromPayload(payload map[string]any) {
	toolUsage, model := extractToolUsageAndImageModel(payload)
	if model != "" {
		u.imageGenerationToolModel = model
	}
	if u.applyToolUsageMap(toolUsage, model) {
		return
	}
	u.applyImageGenerationFallbackFromPayload(payload, model)
}

func (u *usageAccumulator) applyToolUsageMap(toolUsage map[string]any, imageModel string) bool {
	if toolUsage == nil {
		return false
	}
	imageUsage, ok := toolUsage["image_gen"].(map[string]any)
	if !ok {
		return false
	}
	cost := util.CalculateImageGenerationToolCost(imageModel, imageGenerationToolUsageFromMap(imageUsage))
	if cost <= 0 {
		return false
	}
	u.ToolCostUSD = cost
	u.toolUsageSeen = true
	return true
}

func (u *usageAccumulator) applyImageGenerationFallbackFromPayload(payload map[string]any, imageModel string) {
	if u.toolUsageSeen || payload == nil {
		return
	}
	if imageModel == "" {
		imageModel = u.imageGenerationToolModel
	}
	for _, item := range extractCompletedImageGenerationItems(payload) {
		cost := util.CalculateImageGenerationToolFallbackCost(imageModel, item.quality, item.size)
		if cost <= 0 {
			continue
		}
		if u.imageFallbackItemCosts == nil {
			u.imageFallbackItemCosts = make(map[string]float64)
		}
		if prev, ok := u.imageFallbackItemCosts[item.key]; ok {
			if prev != cost {
				u.ToolCostUSD += cost - prev
				u.imageFallbackItemCosts[item.key] = cost
			}
			continue
		}
		u.imageFallbackItemCosts[item.key] = cost
		u.ToolCostUSD += cost
	}
}

func extractToolUsageAndImageModel(payload map[string]any) (map[string]any, string) {
	if payload == nil {
		return nil, ""
	}
	if resp, ok := payload["response"].(map[string]any); ok {
		toolUsage, _ := resp["tool_usage"].(map[string]any)
		return toolUsage, extractImageGenerationModel(resp["tools"])
	}
	toolUsage, _ := payload["tool_usage"].(map[string]any)
	return toolUsage, extractImageGenerationModel(payload["tools"])
}

type completedImageGenerationItem struct {
	key     string
	quality string
	size    string
}

func extractCompletedImageGenerationItems(payload map[string]any) []completedImageGenerationItem {
	items := make([]completedImageGenerationItem, 0, 1)
	if item, ok := payload["item"].(map[string]any); ok {
		if parsed, ok := completedImageGenerationItemFromMap(item, "item"); ok {
			items = append(items, parsed)
		}
	}
	if resp, ok := payload["response"].(map[string]any); ok {
		if output, ok := resp["output"].([]any); ok {
			for i, rawItem := range output {
				item, ok := rawItem.(map[string]any)
				if !ok {
					continue
				}
				if parsed, ok := completedImageGenerationItemFromMap(item, fmt.Sprintf("response.output.%d", i)); ok {
					items = append(items, parsed)
				}
			}
		}
	}
	return items
}

func completedImageGenerationItemFromMap(item map[string]any, fallbackKey string) (completedImageGenerationItem, bool) {
	itemType, _ := item["type"].(string)
	if itemType != "image_generation_call" {
		return completedImageGenerationItem{}, false
	}
	result, _ := item["result"].(string)
	if result == "" {
		return completedImageGenerationItem{}, false
	}
	quality, _ := item["quality"].(string)
	size, _ := item["size"].(string)
	if quality == "" || size == "" {
		return completedImageGenerationItem{}, false
	}
	key, _ := item["id"].(string)
	if strings.TrimSpace(key) == "" {
		key = fallbackKey
	}
	return completedImageGenerationItem{
		key:     key,
		quality: quality,
		size:    size,
	}, true
}

func extractImageGenerationModel(rawTools any) string {
	tools, ok := rawTools.([]any)
	if !ok {
		return ""
	}
	for _, rawTool := range tools {
		tool, ok := rawTool.(map[string]any)
		if !ok {
			continue
		}
		toolType, _ := tool["type"].(string)
		if toolType != "image_generation" {
			continue
		}
		model, _ := tool["model"].(string)
		return strings.TrimSpace(model)
	}
	return ""
}

func imageGenerationToolUsageFromMap(usage map[string]any) util.ImageGenerationToolUsage {
	inputDetails, _ := usage["input_tokens_details"].(map[string]any)
	outputDetails, _ := usage["output_tokens_details"].(map[string]any)
	return util.ImageGenerationToolUsage{
		InputTokens:       usageInt(usage, "input_tokens"),
		OutputTokens:      usageInt(usage, "output_tokens"),
		TextInputTokens:   usageInt(inputDetails, "text_tokens"),
		TextCachedTokens:  usageInt(inputDetails, "cached_text_tokens"),
		ImageInputTokens:  usageInt(inputDetails, "image_tokens"),
		ImageCachedTokens: usageInt(inputDetails, "cached_image_tokens"),
		ImageOutputTokens: usageInt(outputDetails, "image_tokens"),
	}
}

// Images API input detail counts include cached tokens; the cost calculator
// accepts disjoint buckets, unlike the Responses image tool's flat details.
func imageAPIUsageFromMap(usage map[string]any) util.ImageGenerationToolUsage {
	result := imageGenerationToolUsageFromMap(usage)
	input, _ := usage["input_tokens_details"].(map[string]any)
	cached, _ := input["cached_tokens_details"].(map[string]any)
	if cached != nil {
		result.TextCachedTokens = usageInt(cached, "text_tokens")
		result.ImageCachedTokens = usageInt(cached, "image_tokens")
	}
	result.TextCachedTokens = min(result.TextInputTokens, result.TextCachedTokens)
	result.ImageCachedTokens = min(result.ImageInputTokens, result.ImageCachedTokens)
	result.TextInputTokens -= result.TextCachedTokens
	result.ImageInputTokens -= result.ImageCachedTokens
	return result
}

// usageTokenCount 是 usage 数值转 token 计数的唯一入口。
//
// 上游 JSON 里的数字一律解成 float64，直接 int(v) 会把 NaN、±Inf、1e300 这类坏数据
// 变成 MaxInt，随后按单价乘进成本、写进日志、参与限额判定。这里统一收敛：非有限、
// 负数、超出 int 表示范围的值一律归零，当作「上游没给这个计数」——这正是本函数
// default 分支已有的语义。新增 usage 字段一律走这里，不要在调用点各补一次
// math.IsInf。
//
// 第二个返回值只表示「字段存在且是数字」，不表示值落在合法区间：字段存在但数值荒谬
// 时仍然覆盖成 0，因为上游确实声明了这个计数。
func usageTokenCount(value any) (int, bool) {
	switch v := value.(type) {
	case float64:
		if math.IsNaN(v) || v < 0 || v >= math.MaxInt {
			return 0, true
		}
		return int(v), true
	case int:
		return max(v, 0), true
	case int64:
		if v < 0 {
			return 0, true
		}
		return int(min(v, math.MaxInt)), true
	default:
		return 0, false
	}
}

func usageInt(m map[string]any, key string) int {
	val, _ := usageTokenCount(m[key])
	return val
}

func usageFirstInt(m map[string]any, keys ...string) int {
	for _, key := range keys {
		if val := usageInt(m, key); val > 0 {
			return val
		}
	}
	return 0
}

/**
 * @brief 按上游协议更新计量，空的 Gemini 用量对象不覆盖临时计数。
 * @param usage 已解码的上游用量。
 * @param upstreamProtocol 实际上游协议，未知时根据字段判断。
 */
func (u *usageAccumulator) applyUsage(usage map[string]any, upstreamProtocol string) {
	if usage == nil {
		return
	}
	if upstreamProtocol == "openai" || upstreamProtocol == "codex" {
		u.ImageUsage = imageAPIUsageFromMap(usage)
	}

	// 优先使用本次请求的实际上游协议，缺失时才回退到字段特征检测。
	switch upstreamProtocol {
	case "gemini":
		if !u.applyGeminiUsage(usage, &u.geminiUsage) {
			return
		}

	case "openai", "codex":
		// OpenAI平台:需区分Chat Completions vs Responses API
		// Chat Completions: prompt_tokens + completion_tokens
		// Responses API: input_tokens + output_tokens
		if hasOpenAIChatUsageFields(usage) {
			u.applyOpenAIChatUsage(usage)
		} else if hasAnthropicUsageFields(usage) {
			// OpenAI Responses API使用类似Anthropic的字段
			u.applyAnthropicOrResponsesUsage(usage)
		} else if !u.unknownUsageLogged {
			u.unknownUsageLogged = true
			log.Printf("[WARN] OpenAI 渠道返回未知的 usage 格式，keys: %v", getUsageKeys(usage))
		}

	case "anthropic", "system_one":
		// Anthropic平台:input_tokens + output_tokens + cache字段；System One 同名字段
		u.applyAnthropicOrResponsesUsage(usage)

	default:
		log.Printf("[WARN] 未知 upstream_protocol '%s'，回退到字段探测", upstreamProtocol)
		switch {
		case hasGeminiUsageFields(usage):
			u.applyGeminiUsage(usage, &u.geminiUsage)
		case hasOpenAIChatUsageFields(usage):
			u.applyOpenAIChatUsage(usage)
		case hasAnthropicUsageFields(usage):
			u.applyAnthropicOrResponsesUsage(usage)
		default:
			log.Printf("[ERROR] 无法识别 upstream_protocol '%s' 的 usage 格式，keys: %v", upstreamProtocol, getUsageKeys(usage))
		}
	}
	u.usageVersion++
}

// hasGeminiUsageFields 检测是否为Gemini usage格式
// 组合判断:usageMetadata(包装) 或 promptTokenCount+candidatesTokenCount(直接字段)
func hasGeminiUsageFields(usage map[string]any) bool {
	// 检查usageMetadata包装格式
	if _, ok := usage["usageMetadata"].(map[string]any); ok {
		return true
	}
	if _, ok := usage["usage_metadata"].(map[string]any); ok {
		return true
	}
	// 检查直接字段格式(至少有一个Gemini特有字段)
	return usageFirstInt(usage,
		"promptTokenCount", "prompt_token_count",
		"candidatesTokenCount", "candidates_token_count",
		"thoughtsTokenCount", "thoughts_token_count",
		"totalThoughtTokens", "total_thought_tokens",
	) > 0
}

// hasOpenAIChatUsageFields 检测是否为OpenAI Chat Completions格式
// 组合判断:必须有prompt_tokens和completion_tokens
func hasOpenAIChatUsageFields(usage map[string]any) bool {
	_, hasPromptTokens := usage["prompt_tokens"].(float64)
	_, hasCompletionTokens := usage["completion_tokens"].(float64)
	// OpenAI Chat格式必须同时有这两个字段
	return hasPromptTokens && hasCompletionTokens
}

// hasAnthropicUsageFields 检测是否为Anthropic/OpenAI Responses格式
// 组合判断:至少有input_tokens或output_tokens之一
func hasAnthropicUsageFields(usage map[string]any) bool {
	_, hasInputTokens := usage["input_tokens"].(float64)
	_, hasOutputTokens := usage["output_tokens"].(float64)
	return hasInputTokens || hasOutputTokens
}

/**
 * @brief 独立累计 Gemini 正式或临时快照，按整组快照更新计量。
 * @param usage 用量对象或包含用量的响应。
 * @param snapshot 本次用量来源对应的累计快照。
 * @return 本帧提供至少一个数值计数时为 true。
 */
func (u *usageAccumulator) applyGeminiUsage(usage map[string]any, snapshot *protocolcommon.GeminiUsageSnapshot) bool {
	if nested, ok := usage["usageMetadata"].(map[string]any); ok {
		usage = nested
	} else if nested, ok := usage["usage_metadata"].(map[string]any); ok {
		usage = nested
	}

	if !snapshot.MergeCounts(func(key string) (int64, bool) {
		count, ok := usageTokenCount(usage[key])
		return int64(count), ok
	}) {
		return false
	}
	u.InputTokens = int(snapshot.Prompt)
	u.OutputTokens = int(snapshot.ClaudeOutputTokens())
	u.ReasoningTokens = int(snapshot.Thoughts)
	u.CacheReadInputTokens = int(snapshot.Cached)
	return true
}

// applyOpenAIChatUsage 处理OpenAI Chat Completions API格式
func (u *usageAccumulator) applyOpenAIChatUsage(usage map[string]any) {
	if val, ok := usageTokenCount(usage["prompt_tokens"]); ok {
		u.InputTokens = val
	}
	if val, ok := usageTokenCount(usage["completion_tokens"]); ok {
		u.OutputTokens = val
	}
	// 标准字段（含显式 0）优先；DeepSeek 的 hit 已包含在 prompt_tokens 中。
	details, _ := usage["prompt_tokens_details"].(map[string]any)
	if val, ok := usageTokenCount(details["cached_tokens"]); ok {
		u.CacheReadInputTokens = val
	} else if val, ok := usageTokenCount(usage["prompt_cache_hit_tokens"]); ok {
		u.CacheReadInputTokens = val
	}
	u.applyOpenAICacheWrite(details)
	if details, ok := usage["completion_tokens_details"].(map[string]any); ok {
		if val := usageFirstInt(details, "reasoning_tokens", "thinking_tokens"); val > 0 {
			u.ReasoningTokens = val
		}
	}
	if details, ok := usage["output_tokens_details"].(map[string]any); ok {
		if val := usageFirstInt(details, "reasoning_tokens", "thinking_tokens"); val > 0 {
			u.ReasoningTokens = val
		}
	}
	if val := usageFirstInt(usage, "reasoning_tokens", "thinking_tokens"); val > 0 {
		u.ReasoningTokens = val
	}
	u.applyBillingUsageOpenAIReasoning(usage)
}

// applyAnthropicOrResponsesUsage 处理Anthropic或OpenAI Responses API格式
// 重要：Anthropic SSE流中，message_start包含input_tokens，message_delta包含cumulative output_tokens
// 某些中间代理（如anyrouter）会在message_delta中添加input_tokens:0，需要防御性处理
func (u *usageAccumulator) applyAnthropicOrResponsesUsage(usage map[string]any) {
	// 这些字段都是**累计快照**：每一帧给的是从流开始到此刻的总量。
	// 正值一律采用最新快照（即使比上一个正值小——中转层会对先前统计做向下修正，
	// 所以不能改成 max）；显式 0 只当占位符忽略，因为中转层习惯在较晚的帧里
	// 把自己不掌握的字段补成 0，那会抹掉 message_start 里唯一正确的值。
	if val, ok := usageTokenCount(usage["input_tokens"]); ok && val > 0 {
		u.InputTokens = val
	}
	if val, ok := usageTokenCount(usage["output_tokens"]); ok && val > 0 {
		u.OutputTokens = val
	}
	if val, ok := usageTokenCount(usage["cache_read_input_tokens"]); ok && val > 0 {
		u.CacheReadInputTokens = val
	}
	if serverToolUse, ok := usage["server_tool_use"].(map[string]any); ok {
		if val := usageInt(serverToolUse, "web_search_requests"); val > 0 {
			u.WebSearchRequests = val
		}
	}

	_, hasAggregateCacheCreation := usage["cache_creation_input_tokens"]
	aggregateCacheCreation := usageInt(usage, "cache_creation_input_tokens")

	// Anthropic 缓存细分字段 (新增2025-12) 是一个**原子快照**：任一 bucket 为正就
	// 整组生效（含把另一个清零），aggregate 永远由两者重算。分开赋值会产生
	// aggregate != 5m+1h 的自相矛盾状态，而 1h 是最贵的写价，直接算错钱。
	hasDetailedCacheCreation := false
	detailedCache5m := 0
	detailedCache1h := 0
	if cacheCreation, ok := usage["cache_creation"].(map[string]any); ok {
		hasDetailedCacheCreation = true
		detailedCache5m = usageInt(cacheCreation, "ephemeral_5m_input_tokens")
		detailedCache1h = usageInt(cacheCreation, "ephemeral_1h_input_tokens")
	}
	if _, present := usage["cache_creation"]; !present {
		if total, valid := cacheCreationCount(usage["cache_creation_input_tokens"]); valid && total > 0 {
			if cache5m, cache1h, ok := cacheCreationFromIterations(usage["iterations"], total); ok {
				detailedCache5m, detailedCache1h = cache5m, cache1h
			}
		}
	}
	if detailedCache5m > 0 || detailedCache1h > 0 {
		u.setCacheCreationSnapshot(detailedCache5m, detailedCache1h)
	} else if aggregateCacheCreation > 0 &&
		aggregateCacheCreation != u.Cache5mInputTokens+u.Cache1hInputTokens {
		// 只有 aggregate 且与已知 split 不一致时才按 5m 计价，并清掉旧 1h bucket。
		// Anthropic 的 message_delta 会只带 aggregate 重发同一快照（无 cache_creation），
		// 此时必须保留 message_start 的 split，否则 1h 写入会被错记为 5m。
		u.setCacheCreationSnapshot(aggregateCacheCreation, 0)
	}

	// OpenAI Responses / Codex 缓存字段:
	// input_tokens_details.cached_tokens      → 缓存读
	// input_tokens_details.cache_write_tokens → 缓存建（写入）
	if details, ok := usage["input_tokens_details"].(map[string]any); ok {
		if val, ok := usageTokenCount(details["cached_tokens"]); ok && val > 0 {
			u.CacheReadInputTokens = val
		}
		// 仅在尚未拿到 Anthropic 风格 cache_creation 字段时采用 cache_write_tokens
		if !hasAggregateCacheCreation && !hasDetailedCacheCreation {
			u.applyOpenAICacheWrite(details)
		}
	}

	if details, ok := usage["output_tokens_details"].(map[string]any); ok {
		if val := usageFirstInt(details, "reasoning_tokens", "thinking_tokens"); val > 0 {
			u.ReasoningTokens = val
		}
	}
	if val := usageFirstInt(usage,
		"reasoning_tokens", "thinking_tokens",
		"total_thought_tokens", "totalThoughtTokens",
	); val > 0 {
		u.ReasoningTokens = val
	}
	// NewAPI 等网关在 Claude 风格 usage 外包一层 billing_usage.openai_usage，
	// 真实 reasoning_tokens 只在 completion_tokens_details 里。
	u.applyBillingUsageOpenAIReasoning(usage)
}

/**
 * @brief 从上游用量采纳完整且与总量一致的 OpenAI 30m/12h 写入快照。
 * @param details OpenAI input_tokens_details 或 prompt_tokens_details。
 * @note 占位 0 或同总量且不带明细的帧保留快照；其余缺失或无效明细沿用通用写入价，不从请求推断时长。
 */
func (u *usageAccumulator) applyOpenAICacheWrite(details map[string]any) {
	total, ok := usageTokenCount(details["cache_write_tokens"])
	if !ok || total <= 0 {
		return
	}
	_, hasDetails := details["cache_write_tokens_details"]
	if !hasDetails && total == u.Cache30mInputTokens+u.Cache12hInputTokens {
		return
	}
	u.setCacheCreationSnapshot(total, 0)
	split, _ := details["cache_write_tokens_details"].(map[string]any)
	short, shortOK := cacheCreationCount(split["ttl_30m_tokens"])
	long, longOK := cacheCreationCount(split["ttl_12h_tokens"])
	aggregate, aggregateOK := cacheCreationCount(details["cache_write_tokens"])
	if !aggregateOK || !shortOK || !longOK || short > aggregate || long != aggregate-short {
		return
	}
	u.Cache5mInputTokens = 0
	u.Cache30mInputTokens = short
	u.Cache12hInputTokens = long
}

// cacheCreationFromIterations 只恢复完整、与顶层累计总量一致的已知 TTL 分档。
// 每项总量可以证明省略的 bucket 为 0；缺总量时必须显式给出两个 bucket。
func cacheCreationFromIterations(value any, total int) (cache5m, cache1h int, ok bool) {
	iterations, ok := value.([]any)
	if !ok || len(iterations) == 0 {
		return 0, 0, false
	}
	for _, value := range iterations {
		iteration, valid := value.(map[string]any)
		if !valid {
			return 0, 0, false
		}
		if kind, present := iteration["type"]; present && kind != nil {
			name, valid := kind.(string)
			if !valid {
				return 0, 0, false
			}
			if name != "" && name != "message" {
				continue
			}
		}
		aggregate, hasAggregate := iteration["cache_creation_input_tokens"]
		iterationTotal := 0
		if hasAggregate {
			iterationTotal, valid = cacheCreationCount(aggregate)
			if !valid {
				return 0, 0, false
			}
		}
		rawSplit, splitPresent := iteration["cache_creation"]
		split, hasSplit := rawSplit.(map[string]any)
		if !hasSplit {
			if !splitPresent && hasAggregate && iterationTotal == 0 {
				continue
			}
			return 0, 0, false
		}
		var counts [2]int
		var present [2]bool
		for key, value := range split {
			index := 0
			switch key {
			case "ephemeral_5m_input_tokens":
			case "ephemeral_1h_input_tokens":
				index = 1
			case "mode", "ttl", "retention":
				continue
			default:
				// 未知 TTL 没有本地写价，不能混进 5m 或 1h 分档。
				return 0, 0, false
			}
			counts[index], valid = cacheCreationCount(value)
			if !valid {
				return 0, 0, false
			}
			present[index] = true
		}
		if !present[0] && !present[1] || !hasAggregate && (!present[0] || !present[1]) {
			return 0, 0, false
		}
		// 先与剩余总量比较，避免 bucket 求和或跨 iteration 累计溢出。
		remaining := total - cache5m - cache1h
		if counts[0] > remaining || counts[1] > remaining-counts[0] {
			return 0, 0, false
		}
		if hasAggregate && counts[0]+counts[1] != iterationTotal {
			return 0, 0, false
		}
		cache5m += counts[0]
		cache1h += counts[1]
	}
	return cache5m, cache1h, cache5m+cache1h == total
}

/**
 * @brief 校验上游缓存明细中的非负整数 token 数。
 * @param value JSON 数值。
 * @return 合法 token 数；无效数返回 0。
 * @return 非负且未溢出的整数返回 true，其他类型或数值返回 false。
 */
func cacheCreationCount(value any) (int, bool) {
	count, ok := value.(float64)
	if !ok || count < 0 || count >= math.MaxInt || math.Trunc(count) != count {
		return 0, false
	}
	return int(count), true
}

/**
 * @brief 发布 Anthropic 分桶或既有通用写入价回退快照，并清除旧 OpenAI 分桶。
 * @param cache5m 5 分钟或无明细的通用写入 token 数。
 * @param cache1h Anthropic 1 小时写入 token 数。
 */
func (u *usageAccumulator) setCacheCreationSnapshot(cache5m, cache1h int) {
	u.Cache5mInputTokens = cache5m
	u.Cache1hInputTokens = cache1h
	u.Cache30mInputTokens = 0
	u.Cache12hInputTokens = 0
	u.CacheCreationInputTokens = cache5m + cache1h
}

// applyBillingUsageOpenAIReasoning 从 NewAPI 风格 billing_usage.openai_usage 补齐推理 token。
// 仅在尚未从标准字段拿到 reasoning 时回填，避免覆盖原生路径。
func (u *usageAccumulator) applyBillingUsageOpenAIReasoning(usage map[string]any) {
	if u.ReasoningTokens > 0 || usage == nil {
		return
	}
	billing, ok := usage["billing_usage"].(map[string]any)
	if !ok {
		return
	}
	oai, ok := billing["openai_usage"].(map[string]any)
	if !ok {
		return
	}
	if details, ok := oai["completion_tokens_details"].(map[string]any); ok {
		if val := usageFirstInt(details, "reasoning_tokens", "thinking_tokens"); val > 0 {
			u.ReasoningTokens = val
			return
		}
	}
	if details, ok := oai["output_tokens_details"].(map[string]any); ok {
		if val := usageFirstInt(details, "reasoning_tokens", "thinking_tokens"); val > 0 {
			u.ReasoningTokens = val
			return
		}
	}
	if val := usageFirstInt(oai, "reasoning_tokens", "thinking_tokens"); val > 0 {
		u.ReasoningTokens = val
	}
}

// getUsageKeys 获取usage map的所有key用于日志
func getUsageKeys(usage map[string]any) []string {
	keys := make([]string, 0, len(usage))
	for k := range usage {
		keys = append(keys, k)
	}
	return keys
}

func extractUsage(payload map[string]any) map[string]any {
	// Claude/OpenAI格式: {"usage": {...}}
	if usage, ok := payload["usage"].(map[string]any); ok {
		return usage
	}
	// Claude消息格式: {"message": {"usage": {...}}}
	if msg, ok := payload["message"].(map[string]any); ok {
		if usage, ok := msg["usage"].(map[string]any); ok {
			return usage
		}
	}
	// OpenAI部分格式: {"response": {"usage": {...}}}
	if resp, ok := payload["response"].(map[string]any); ok {
		if usage, ok := resp["usage"].(map[string]any); ok {
			return usage
		}
	}
	// Gemini格式: {"usageMetadata": {...}}
	if usageMetadata, ok := payload["usageMetadata"].(map[string]any); ok {
		return usageMetadata
	}
	if usageMetadata, ok := payload["usage_metadata"].(map[string]any); ok {
		return usageMetadata
	}

	return nil
}
