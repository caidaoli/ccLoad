package privacy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

var protocolKeys = map[string]bool{
	"model": true, "id": true, "ids": true, "type": true, "role": true, "name": true,
	"namespace": true, "server_label": true, "server_name": true,
	"signature": true, "thoughtSignature": true, "thought_signature": true,
	"encrypted_content": true, "data": true, "url": true, "image_url": true,
	"media_type": true, "mime_type": true, "mimeType": true, "prompt_cache_key": true,
	"reasoning_effort": true, "effort": true, "stop_reason": true, "finish_reason": true,
	"status": true, "object": true, "event": true,
}

var definitionKeys = map[string]bool{
	"tools": true, "tool_choice": true, "functions": true, "function_call": true,
	"toolConfig": true, "tool_config": true, "response_format": true,
	"reasoning": true, "include": true, "output_format": true, "output_config": true,
	"generationConfig": true, "generation_config": true, "stream_options": true,
	"client_metadata": true,
}

func identifierKey(key string) bool {
	return strings.HasSuffix(key, "_id") || strings.HasSuffix(key, "_ids") || strings.HasSuffix(key, "Id") || strings.HasSuffix(key, "Ids")
}

type jsonContext struct {
	key, event       string
	data, definition bool
	root             bool
	toolResult       bool
	textKeys         bool
	reasoning        reasoningJSONPosition
}

/**
 * @brief 允许协议思考块出现的 JSON 位置
 */
type reasoningJSONPosition uint8

/**
 * @brief 记录协议容器直系关系，避免普通对象凭同名 type 进入签名回放
 */
const (
	reasoningJSONEnvelope  reasoningJSONPosition = iota + 1 ///< 包裹的请求或响应
	reasoningJSONChoice                                     ///< Chat choices 数组元素
	reasoningJSONMessage                                    ///< Claude 或 Chat 的消息及 Chat delta
	reasoningJSONCandidate                                  ///< Gemini candidates 数组元素
	reasoningJSONContent                                    ///< Gemini 消息的 content 或 contents 元素
	reasoningJSONBlock                                      ///< 在协议位置的可见思考块
	reasoningJSONRootItem                                   ///< 顶层数组元素，可为独立思考块或完整 Gemini 响应
)

/**
 * @brief 确定子字段是否处在原生或转换后的协议结构内
 * @param parent 当前对象的协议位置
 * @param key 子字段的名字
 * @param event 当前对象的 type
 * @return 子字段对应的协议位置；普通字段返回零
 */
func reasoningPosition(parent jsonContext, key, event string) reasoningJSONPosition {
	if parent.root || parent.reasoning == reasoningJSONEnvelope || parent.reasoning == reasoningJSONRootItem {
		switch key {
		case "request", "response":
			if parent.root {
				return reasoningJSONEnvelope
			}
		case "messages":
			return reasoningJSONMessage
		case "choices":
			return reasoningJSONChoice
		case "candidates":
			return reasoningJSONCandidate
		case "contents":
			return reasoningJSONContent
		case "content", "input", "output", "parts":
			return reasoningJSONBlock
		case "item":
			if strings.HasPrefix(event, "response.output_item.") {
				return reasoningJSONBlock
			}
		case "content_block":
			if event == "content_block_start" {
				return reasoningJSONBlock
			}
		}
	}
	switch parent.reasoning {
	case reasoningJSONChoice:
		if key == "message" || key == "delta" {
			return reasoningJSONMessage
		}
	case reasoningJSONMessage:
		if key == "content" || key == "reasoning" || key == "reasoning_details" {
			return reasoningJSONBlock
		}
	case reasoningJSONCandidate:
		if key == "content" {
			return reasoningJSONContent
		}
	case reasoningJSONContent:
		if key == "parts" {
			return reasoningJSONBlock
		}
	}
	return 0
}

/**
 * @brief 匹配编码成 JSON Unicode 转义的协议前缀
 * @param prefix 不含引号、斜杠或反斜杠的 ASCII 标记
 * @param foldMarker 是否兼容占位符标记的 ASCII 大小写
 * @return 可混合匹配原字符与 Unicode 转义的正则
 */
func escapedJSONPrefix(prefix string, foldMarker bool) *regexp.Regexp {
	var pattern strings.Builder
	for _, c := range prefix {
		if foldMarker && c >= 'A' && c <= 'Z' {
			fmt.Fprintf(&pattern, `(?i:%c|\\u%04x|\\u%04x)`, c, c, c+32)
		} else {
			fmt.Fprintf(&pattern, `(?:%s|\\u(?i:%04x))`, regexp.QuoteMeta(string(c)), c)
		}
	}
	return regexp.MustCompile(pattern.String())
}

/**
 * @brief 可逆占位符和重放签名的 JSON 转义形式
 */
var (
	escapedPlaceholderPrefix = escapedJSONPrefix("CCLOAD_", true)
	escapedSignaturePrefix   = escapedJSONPrefix(ReasoningSignaturePrefix, false)
)

/**
 * @brief 判断响应 JSON 是否可能含有完整或跨帧占位符前缀
 * @param body JSON 字节
 * @return 存在大小写兼容的占位符标记或其 JSON 转义表示时为 true
 */
func MayContainPlaceholder(body []byte) bool {
	return responseMarker.Match(body) || bytes.Contains(body, []byte(`\u`)) && escapedPlaceholderPrefix.Match(body)
}

/**
 * @brief 遮蔽请求正文，并将带回放信息的思考块还原为上游签名时的文本
 * @param body 客户端协议 JSON
 * @return 可转发的正文，未发生替换时复用原切片
 * @return JSON 遍历、签名回放或脱敏失败时返回错误
 * @note nil 或停用的会话仅处理历史签名，无需进程内字典
 */
func (s *Session) MaskJSON(body []byte) ([]byte, error) {
	if s == nil || !s.Enabled() {
		if !bytes.Contains(body, []byte(ReasoningSignaturePrefix)) && (!bytes.Contains(body, []byte(`\u`)) || !escapedSignaturePrefix.Match(body)) {
			return body, nil
		}
		return (*Session)(nil).transformJSONWithFields(body, false, nil)
	}
	defer s.addMaskTime(time.Now())
	return s.transformJSONWithFields(body, false, nil)
}

// RestoreJSON restores string values with JSON-safe escaping, including the
// second level of escaping in stringified tool arguments and argument deltas.
func (s *Session) RestoreJSON(body []byte) ([]byte, error) {
	return s.RestoreJSONWithFields(body, nil)
}

// RestoreJSONWithFields supplies decoded values for fields whose output
// channels have already restored them. Keys are the opening quote's byte
// offset in this document; nested stringified JSON uses independent offsets.
func (s *Session) RestoreJSONWithFields(body []byte, replacements map[int]string) ([]byte, error) {
	if len(replacements) == 0 && !MayContainPlaceholder(body) {
		return body, nil
	}
	return s.transformJSONWithFields(body, true, replacements)
}

/**
 * @brief 本轮已经完整检查且无需改写的 JSON 扫描视图。
 * @details 同一正文可能包含后续字段才揭示的密钥，已知值新增后必须重查。
 */
type checkedJSON struct {
	hash        [32]byte ///< 扫描视图的 256 位摘要。
	known       int      ///< 开始检查时已知值索引的大小。
	birthdayDay int64    ///< 本次检查适用的生日日期上界。
	container   string   ///< 所在的顶层消息数组名，不同数组的协议语义不同；独立正文为空。
}

/**
 * @brief 各协议保存会话历史的顶层数组，成员的检查结果与其他字段无关，可在同轮复用。
 */
var messageArrays = map[string]bool{"input": true, "messages": true, "contents": true}

/**
 * @brief 查询当前请求中已经完整检查且无需改写的内容。
 * @param body 已省略大图和长密文载荷的 JSON 或其中的一个消息项。
 * @param container 消息项所在的顶层数组名，独立正文为空。
 * @return 后续检查成功时可登记的摘要，包含检查前的字典版本。
 * @return 命中时可原样保留本次输入。
 */
func (s *Session) checkedBefore(body []byte, container string) (checkedJSON, bool) {
	key := checkedJSON{hash: cacheDigest(body), birthdayDay: s.policy.birthdayDay(), container: container}
	s.mu.RLock()
	key.known = s.known.size
	_, ok := s.checked[key]
	s.mu.RUnlock()
	return key, ok
}

/**
 * @brief 限制单轮去重占用的内存，超出预算的内容继续正常检查。
 * @param key 本次未产生改写的正文或消息项的摘要。
 */
func (s *Session) markChecked(key checkedJSON) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.checked == nil {
		s.checked = make(map[checkedJSON]struct{})
	}
	if len(s.checked) < 1024 {
		s.checked[key] = struct{}{}
	}
}

/**
 * @brief 遍历请求或响应 JSON，只拼接被修改的字段。
 * @param body 原始 JSON。
 * @param restore 是否执行响应还原。
 * @param replacements 按原文位置指定的响应替换值。
 * @return 未改变时返回原切片，否则返回改写后的 JSON。
 * @return 正文超限、语法无效、签名处理或隐私转换失败时返回错误。
 * @note 调用期间只读借用输入字节。改写输出使用独立缓冲区，字典在登记时复制原值。
 */
func (s *Session) transformJSONWithFields(body []byte, restore bool, replacements map[int]string) ([]byte, error) {
	if len(body) > maxTextBytes {
		return nil, errors.New("privacy JSON exceeds 64 MiB")
	}
	p := &jsonPatcher{replacements: replacements}
	view := body
	var key checkedJSON
	if !restore {
		if buf := p.compactPayloads(body); buf != nil {
			view = buf.Bytes()
			if buf.Cap() <= 1<<20 {
				defer func() {
					clear(view)
					buf.Reset()
					compactJSONBuffers.Put(buf)
				}()
			}
		}
		if s != nil {
			p.requestView = view
			var checked bool
			key, checked = s.checkedBefore(view, "")
			if checked {
				return body, nil
			}
		}
	}
	// encoding/json validates iteratively; gjson's validator recurses without a
	// depth limit.
	if !json.Valid(view) {
		return nil, errors.New("privacy requires a valid JSON document")
	}
	p.src = unsafe.String(unsafe.SliceData(view), len(view))
	if err := s.transformDocumentWithPatcher(restore, jsonContext{root: true}, p); err != nil {
		return nil, err
	}
	if p.out == nil {
		if p.requestView != nil && p.toolCiphertexts == 0 {
			s.markChecked(key)
		}
		return body, nil
	}
	return p.out, nil
}

/**
 * @brief 请求扫描时暂时省略的图片或密文载荷，写出时按位置逐段复原。
 */
type omittedPayload struct {
	at   int    ///< 原文中的起点，生成扫描视图后改为视图中的插入位置。
	data []byte ///< 引用原请求中未转义的 Base64 字节。
}

/**
 * @brief 复用同轮多次检查时的临时扫描视图，只回收已清空且不超过 1 MiB 的缓冲区。
 */
var compactJSONBuffers = sync.Pool{New: func() any { return new(bytes.Buffer) }}

/**
 * @brief 按源文档顺序拼接字段替换，保留其余字段的原始表示。
 */
type jsonPatcher struct {
	src             string
	requestView     []byte           ///< 与 src 偏移一致的请求字节，用于直接计算消息项摘要。
	payloads        []omittedPayload ///< 尚未写出的载荷，按正文位置排列。
	toolCiphertexts int              ///< 工具中与省略密文同形的字段数，用于排除不安全的摘要复用。
	out             []byte           ///< 第一次改写时分配，nil 表示原文未变。
	last            int
	decoded         *[]jsonTextMatch
	protected       *[][2]int
	rawMatches      []jsonTextMatch
	rawNext         int
	known           bool // collect session values instead of policy detections
	replacements    map[int]string
	decisionMedia   map[int]bool ///< 原生判档图片字段及有效资产引用的原文位置。
	reasoning       map[int]reasoningJSONPatch
	reasoningBytes  int
}

/**
 * @brief 避免校验、摘要和逐层遍历大型 JSON 时反复扫描内嵌图片与协议密文。
 * @param body 已检查大小的请求正文。
 * @return 保留媒体头和字符串边界的扫描视图，没有可省略的载荷时返回 nil。
 * @note 载荷字符集不含引号、反斜杠或控制字符，移除载荷不改变 JSON 语法有效性。
 *       密文是否属于协议字段仍由正常遍历决定，工具数据会取回原值检查。
 */
func (p *jsonPatcher) compactPayloads(body []byte) *bytes.Buffer {
	const minImage = 64 << 10
	const marker = ";base64,"
	last, omitted := 0, 0
	// 分号比 JSON 字符串的开引号稀少，先定位媒体标记再验证完整 Data URL。
	for from := 0; len(body)-from >= minImage+len(marker); {
		i := bytes.IndexByte(body[from:], ';')
		if i < 0 {
			break
		}
		at := from + i
		payload := at + len(marker)
		if len(body)-payload < minImage {
			break
		}
		from = at + 1
		if !bytes.EqualFold(body[at:payload], []byte(marker)) {
			continue
		}
		n := bytes.IndexByte(body[payload:], '"')
		if n < 0 {
			break
		}
		end := payload + n
		from = end
		if n < minImage {
			continue
		}
		start := bytes.LastIndexByte(body[:at], '"') + 1
		if start == 0 || !bytes.HasPrefix(body[start:at], []byte("data:")) {
			continue
		}
		field := bytes.TrimRight(body[:start-1], " \t\r\n")
		if len(field) == 0 || field[len(field)-1] != ':' {
			continue
		}
		key := bytes.TrimRight(field[:len(field)-1], " \t\r\n")
		if !bytes.HasSuffix(key, []byte(`"image_url"`)) && !bytes.HasSuffix(key, []byte(`"url"`)) {
			continue
		}
		if base64PayloadSize(body[start:end]) != n {
			continue
		}
		omitted += p.collectEncrypted(body[:payload], last) + n
		p.payloads = append(p.payloads, omittedPayload{payload, body[payload:end]})
		last = end
	}
	omitted += p.collectEncrypted(body, last)
	// 没有大图时，密文占比过低会让复制其余正文的成本抵消收益。
	if last == 0 && omitted*6 <= len(body) {
		p.payloads = nil
		return nil
	}
	view := compactJSONBuffers.Get().(*bytes.Buffer)
	view.Grow(len(body) - omitted)
	last = 0
	for i, payload := range p.payloads {
		view.Write(body[last:payload.at])
		last = payload.at + len(payload.data)
		p.payloads[i].at = view.Len()
	}
	view.Write(body[last:])
	return view
}

/**
 * @brief 在相邻图片之间收集完整、未转义的长 encrypted_content 字符串。
 * @param body 截至下一张图片或文档末尾的原文。
 * @param from 上一张图片之后的起始偏移。
 * @return 新收集的载荷总字节数。
 * @note 只匹配完整键名，避免把其他键中转义引号之后的后缀当成协议键。
 */
func (p *jsonPatcher) collectEncrypted(body []byte, from int) int {
	const key = `"encrypted_content"`
	const suffix = `_content"`
	const minCiphertext = 2 << 10
	omitted := 0
	for len(body)-from >= minCiphertext {
		// 从下划线定位再核对完整键，避免逐个匹配 JSON 中密集的引号。
		i := bytes.Index(body[from:], []byte(suffix))
		if i < 0 {
			break
		}
		from += i + len(suffix)
		start := from - len(key)
		if !bytes.HasSuffix(body[:from], []byte(key)) || start > 0 && body[start-1] == '\\' {
			continue
		}
		field, ok := bytes.CutPrefix(bytes.TrimLeft(body[from:], " \t\r\n"), []byte(":"))
		if !ok {
			continue
		}
		value := bytes.TrimLeft(field, " \t\r\n")
		if len(value) == 0 || value[0] != '"' {
			continue
		}
		payload := value[1:]
		n := bytes.IndexByte(payload, '"')
		if n < minCiphertext || !validBase64Payload(payload[:n], "+/_-") {
			continue
		}
		at := len(body) - len(payload)
		p.payloads = append(p.payloads, omittedPayload{at, payload[:n]})
		omitted += n
		from = at + n
	}
	return omitted
}

/**
 * @brief 将未修改的 JSON 区间及其中的载荷按原样写回。
 * @param end 当前区间在扫描视图中的结束偏移。
 * @note 消费区间内的载荷并移动写出位置。
 */
func (p *jsonPatcher) writeSource(end int) {
	for len(p.payloads) > 0 && p.payloads[0].at <= end {
		payload := p.payloads[0]
		p.out = append(p.out, p.src[p.last:payload.at]...)
		p.out = append(p.out, payload.data...)
		p.last = payload.at
		p.payloads = p.payloads[1:]
	}
	p.out = append(p.out, p.src[p.last:end]...)
	p.last = end
}

/**
 * @brief 将当前字段替换为已编码的 JSON。
 * @param value 原字段。
 * @param text 已编码的替换内容。
 * @return 无法按顺序定位原字段时返回错误。
 */
func (p *jsonPatcher) replace(value gjson.Result, text string) error {
	start, end := value.Index, value.Index+len(value.Raw)
	if start < p.last || end > len(p.src) || p.src[start:end] != value.Raw {
		return errors.New("privacy could not locate a JSON string")
	}
	if p.out == nil {
		size := len(p.src)
		for _, payload := range p.payloads {
			if payload.at < start || payload.at >= end {
				size += len(payload.data)
			}
		}
		p.out = make([]byte, 0, size-len(value.Raw)+len(text))
	}
	p.writeSource(start)
	if len(p.payloads) > 0 && p.payloads[0].at < end {
		// 工具数据中的同名字段已改写，不能再次拼回原值。
		p.payloads = p.payloads[1:]
	}
	p.out = append(p.out, text...)
	p.last = end
	return nil
}

/**
 * @brief 仅重写解码值发生变化的 JSON 字符串，保留原有转义
 * @param value 原字符串及其文档偏移
 * @param text 新的解码值
 * @return 字段无法按顺序定位时返回错误
 */
func (p *jsonPatcher) replaceString(value gjson.Result, text string) error {
	if JSONString(value) == text {
		return nil
	}
	return p.replace(value, jsonQuote(text))
}

/**
 * @brief 应用预先转换的字段或保留签名覆盖的字段，让兄弟字段继续正常遍历
 * @param value 当前 JSON 值
 * @return 若该值已有预先确定的处理方式则为 true
 * @return 字段无法按顺序定位时返回错误
 */
func (p *jsonPatcher) replaceAssigned(value gjson.Result) (bool, error) {
	if replacement, ok := p.replacements[value.Index]; ok {
		return true, p.replaceString(value, replacement)
	}
	if patch, ok := p.reasoning[value.Index]; ok {
		if patch.insertKey != "" {
			return true, p.replace(value, jsonQuote(patch.value)+","+jsonQuote(patch.insertKey)+":"+jsonQuote(patch.insertValue))
		}
		return true, p.replaceString(value, patch.value)
	}
	return false, nil
}

/**
 * @brief 转换包含 JSON 的工具参数或返回值。
 * @param text 已验证的嵌套 JSON。
 * @param restore 是否执行响应还原。
 * @param ctx 嵌套文档的工具字段语义。
 * @return 未改写时返回原文，否则返回重新拼接的文档。
 * @return 遍历、还原或脱敏失败时返回错误。
 */
func (s *Session) transformDocument(text string, restore bool, ctx jsonContext) (string, error) {
	p := &jsonPatcher{src: text}
	if err := s.transformDocumentWithPatcher(restore, ctx, p); err != nil {
		return "", err
	}
	if p.out == nil {
		return text, nil
	}
	return string(p.out), nil
}

/**
 * @brief 按原始字节顺序拼接已更改的字段及末尾未改写部分。
 * @param restore 是否执行响应还原。
 * @param ctx 根节点的协议语义。
 * @param p 本次文档的源文本和改写记录。
 * @return 遍历、签名处理或隐私转换失败时返回错误。
 * @note 仅在发生改写时填充 p.out。
 */
func (s *Session) transformDocumentWithPatcher(restore bool, ctx jsonContext, p *jsonPatcher) error {
	if err := s.walk(gjson.Parse(p.src), restore, ctx, p, 0); err != nil {
		return err
	}
	if p.out != nil {
		p.writeSource(len(p.src))
	}
	return nil
}

type jsonMember struct {
	key      string
	keyValue gjson.Result
	value    gjson.Result
}

// last returns the member that encoding/json would decode for key.
func last(members []jsonMember, key string) gjson.Result {
	for _, member := range slices.Backward(members) {
		if member.key == key {
			return member.value
		}
	}
	return gjson.Result{}
}

func lastString(members []jsonMember, key string) string {
	if value := last(members, key); value.Type == gjson.String {
		return value.Str
	}
	return ""
}

/**
 * @brief 按原始顺序收集成员，供协议字段查找和逐字段改写共用。
 * @param object 需要解析的 JSON 对象。
 * @param members 可复用的小对象缓冲区，nil 表示按需分配。
 * @return 已收集的成员，可能与缓冲区共用存储。
 */
func objectMembers(object gjson.Result, members []jsonMember) []jsonMember {
	object.ForEach(func(key, value gjson.Result) bool {
		members = append(members, jsonMember{key: key.Str, keyValue: key, value: value})
		return true
	})
	return members
}

/**
 * @brief 遍历协议正文和工具数据，在原始位置记录需改写的字段。
 * @param value 当前 JSON 值。
 * @param restore 是否还原响应。
 * @param ctx 当前字段的协议语义。
 * @param p 本次文档的改写记录。
 * @param depth 从根节点开始的嵌套层数。
 * @return 嵌套超限、隐私检查或改写失败时返回错误。
 */
func (s *Session) walk(value gjson.Result, restore bool, ctx jsonContext, p *jsonPatcher, depth int) error {
	if depth > 128 {
		return errors.New("privacy JSON nesting exceeds 128 levels")
	}
	switch {
	case value.IsObject():
		var buf [6]jsonMember
		return s.walkObject(objectMembers(value, buf[:0]), restore, ctx, p, depth)
	case value.IsArray():
		if ctx.root {
			// Responses stores its output array; Gemini HTTP can return an array of envelopes.
			ctx.root, ctx.reasoning = false, reasoningJSONRootItem
		}
		// 入口、出站和重试共享会话历史，未变的消息只检查一次。工具负载中同名字段仍按普通数据处理。
		reuseItems := p.requestView != nil && depth == 1 && messageArrays[ctx.key] && !ctx.data && !ctx.definition
		var err error
		var flag string
		value.ForEach(func(_, child gjson.Result) bool {
			reuse := reuseItems && child.IsObject()
			var key checkedJSON
			if reuse {
				var checked bool
				key, checked = s.checkedBefore(p.requestView[child.Index:child.Index+len(child.Raw)], ctx.key)
				if checked {
					return true
				}
			}
			last, reasoningBytes, toolCiphertexts := p.last, p.reasoningBytes, p.toolCiphertexts
			item := ctx
			if ctx.data && !restore {
				if strings.HasPrefix(flag, "-") && pairedSecret(flag, child.Str) {
					item.key = flag
				}
				flag = child.Str
			}
			err = s.walk(child, restore, item, p, depth+1)
			if reuse && err == nil && p.last == last && p.reasoningBytes == reasoningBytes && p.toolCiphertexts == toolCiphertexts {
				s.markChecked(key)
			}
			return err == nil
		})
		return err
	case value.Type == gjson.String:
		if p.decisionMedia[value.Index] {
			return nil
		}
		if assigned, err := p.replaceAssigned(value); assigned {
			return err
		}
		return s.walkString(value, restore, ctx, p)
	}
	return nil
}

/**
 * @brief 识别判档请求中由上游按媒体格式解析的字段，Jev 的引用须指向请求中的有效资产。
 * @param members 顶层判档请求对象的成员。
 * @return 应原样写出的字符串位置，无有效图片时为 nil。
 */
func decisionImageFields(members []jsonMember) map[int]bool {
	var fields map[int]bool
	keepImage := func(media, payload gjson.Result) bool {
		data := JSONString(payload)
		if len(data) == 0 || len(data)%4 != 0 || !validBase64Payload([]byte(data), "+/") {
			return false
		}
		if fields == nil {
			fields = make(map[int]bool)
		}
		fields[media.Index], fields[payload.Index] = true, true
		return true
	}
	if images := last(members, "images"); images.IsArray() {
		images.ForEach(func(_, image gjson.Result) bool {
			if image.IsObject() {
				var buf [2]jsonMember
				item := objectMembers(image, buf[:0])
				media := last(item, "mediaType")
				switch JSONString(media) {
				case "image/png", "image/jpeg", "image/webp":
					keepImage(media, last(item, "base64"))
				}
			}
			return true
		})
	}
	state, assets := last(members, "state"), last(members, "assets")
	if !state.IsObject() || !assets.IsObject() {
		return fields
	}
	references := last(objectMembers(state, nil), "images")
	if !references.IsArray() {
		return fields
	}
	byID := make(map[string]gjson.Result)
	assets.ForEach(func(key, asset gjson.Result) bool {
		byID[JSONString(key)] = asset
		return true
	})
	references.ForEach(func(_, ref gjson.Result) bool {
		id := JSONString(ref)
		if len(id) != 36 || uuid.Validate(id) != nil {
			return true
		}
		asset := byID[id]
		if !asset.IsObject() {
			return true
		}
		var buf [3]jsonMember
		item := objectMembers(asset, buf[:0])
		if lastString(item, "type") == "image" {
			media := last(item, "format")
			switch JSONString(media) {
			case "png", "jpg", "jpeg":
				if keepImage(media, last(item, "data_base64")) {
					fields[ref.Index] = true
				}
			}
		}
		return true
	})
	return fields
}

/**
 * @brief 遍历协议对象，工具负载继承数据语义，调用信封仍保留协议字段。
 * @param members 当前对象的有序成员。
 * @param restore 是否还原而非遮蔽。
 * @param parent 当前对象从父节点继承的上下文。
 * @param p 当前文档的替换记录。
 * @param depth JSON 嵌套深度。
 * @return 遍历或替换失败时的错误，成功为 nil。
 */
func (s *Session) walkObject(members []jsonMember, restore bool, parent jsonContext, p *jsonPatcher, depth int) error {
	if parent.root && !restore && s != nil && s.parent != nil {
		p.decisionMedia = decisionImageFields(members)
	}
	event, role := lastString(members, "type"), lastString(members, "role")
	if !parent.data && !parent.definition && (parent.root || parent.reasoning == reasoningJSONBlock || parent.reasoning == reasoningJSONRootItem) {
		if event == "" && parent.key == "reasoning_details" {
			event = "reasoning.text"
			if last(members, "summary").Type == gjson.String {
				event = "reasoning.summary"
			}
		}
		if sig := reasoningSignature(members, event); sig.Type == gjson.String && sig.Str != "" {
			if err := s.signedReasoning(members, event, sig, restore, p); err != nil {
				return err
			}
		}
	}
	for _, member := range members {
		key, child := member.key, member.value
		if assigned, err := p.replaceAssigned(child); assigned {
			if err != nil {
				return err
			}
			continue
		}
		if p.decoded != nil {
			s.normalizeRawMatches(member.keyValue, "", p)
		}
		if restore && parent.textKeys {
			if out := s.restore(key, false); out != key {
				if err := p.replace(member.keyValue, jsonQuote(out)); err != nil {
					return err
				}
			}
		}
		ctx := jsonContext{key: key, event: event, data: parent.data, definition: parent.definition,
			toolResult: parent.toolResult, textKeys: parent.textKeys, reasoning: reasoningPosition(parent, key, event)}
		if parent.root && (definitionKeys[key] || key == "text" && child.IsObject()) {
			ctx.definition = true
		}
		if !parent.data && (event == "additional_tools" || event == "tool_search_output") {
			ctx.definition = true
		}
		if !parent.data && (key == "output" && (event == "function_call_output" || event == "custom_tool_call_output") ||
			key == "content" && (role == "tool" || event == "tool_result") ||
			key == "response" && (parent.key == "functionResponse" || parent.key == "function_response")) {
			ctx.toolResult = true
		}
		if key == "input" && (event == "tool_use" || strings.HasSuffix(event, "_tool_use")) ||
			(key == "input" || key == "action" || key == "operation") && strings.HasSuffix(event, "_call") ||
			key == "args" && (parent.key == "functionCall" || parent.key == "function_call") ||
			key == "response" && (parent.key == "functionResponse" || parent.key == "function_response") ||
			key == "arguments" || key == "output" && event == "function_call_output" || key == "content" && role == "tool" {
			ctx.data = true
		}
		// System One 的题名可与协议字段同名。Decisions 的选项值还会成为概率表的键。
		if restore && parent.root && key == "answers" && child.IsObject() {
			ctx.data, ctx.textKeys = true, true
		}
		if ctx.data && !restore && key == "value" && child.Type == gjson.String {
			// {"name":"DB_PASSWORD","value":"…"} 的字段名在相邻成员中，HAR 的 cookies 条目由数组名说明用途。
			name := lastString(members, "name")
			if name == "" {
				name = lastString(members, "key")
			}
			if pairedSecret(name, child.Str) {
				ctx.key = name
			} else if parent.key == "cookies" && actualHeaderCredential(child.Str) {
				ctx.key = parent.key
			}
		}
		questionName := depth == 1 && parent.key == "questions" && child.IsObject()
		if !ctx.data && !questionName && (protocolKeys[key] || identifierKey(key)) {
			continue
		}
		if !ctx.data && !questionName && (key == "image_url" || key == "input_audio" || key == "audio" && child.IsObject() || key == "source" && child.IsObject() && isBinarySource(child)) {
			continue
		}
		if err := s.walk(child, restore, ctx, p, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// JSONString decodes a string value from a valid document as encoding/json
// does. gjson keeps invalid UTF-8 bytes and pairs an unpaired surrogate escape
// with the next \u escape, dropping that character, so matching or rewriting
// its result would miss text that upstream decoders still see.
func JSONString(value gjson.Result) string {
	text := value.Str
	if utf8.ValidString(text) && !surrogateEscape(value.Raw) {
		return text
	}
	_ = json.Unmarshal([]byte(value.Raw), &text) // the document was validated
	return text
}

// surrogateEscape reports a \uD800-\uDFFF escape. An escaped backslash before
// "ud8" only costs a redundant decode.
func surrogateEscape(raw string) bool {
	for {
		i := strings.Index(raw, `\u`)
		if i < 0 || i+3 >= len(raw) {
			return false
		}
		if c := raw[i+3] | 0x20; raw[i+2]|0x20 == 'd' && (c == '8' || c == '9' || c >= 'a' && c <= 'f') {
			return true
		}
		raw = raw[i+2:]
	}
}

/**
 * @brief 检查完整的 Base64 Data URL，支持标准或 URL-safe 字符。
 * @tparam T 请求字节切片或已解码的字符串。
 * @param text 待检查的完整字段值。
 * @return 含填充的载荷字节数，格式不符时返回 -1，空载荷返回 0。
 * @details 参照 Magpie 5eba324，只验证字符边界，不解码或复制媒体载荷。
 */
func base64PayloadSize[T string | []byte](text T) int {
	const prefix = "data:"
	if len(text) < len(prefix) || !strings.EqualFold(string(text[:len(prefix)]), prefix) {
		return -1
	}
	comma := len(prefix)
	for comma < len(text) && text[comma] != ',' {
		comma++
	}
	if comma == len(text) {
		return -1
	}
	header, payload := []byte(text[len(prefix):comma]), []byte(text[comma+1:])
	encoding := bytes.LastIndexByte(header, ';')
	if encoding < 0 || !bytes.EqualFold(header[encoding:], []byte(";base64")) {
		return -1
	}
	if len(bytes.Trim(header[:encoding], alnum+"!#$&^_.+-/;=")) != 0 || !validBase64Payload(payload, "+/_-") {
		return -1
	}
	return len(payload)
}

/**
 * @brief 检查指定的 Base64 字符集及末尾填充，不解码载荷。
 * @param payload 待检查的字符串内容。
 * @param extra 字母和数字之外允许的字符。
 * @return 字符均合法且填充不超过两个等号时为真。
 */
func validBase64Payload(payload []byte, extra string) bool {
	unpadded := bytes.TrimRight(payload, "=")
	return len(payload)-len(unpadded) <= 2 && len(bytes.Trim(unpadded, alnum+extra)) == 0
}

/**
 * @brief 在协议结构内处理可遮蔽或还原的 JSON 字符串
 * @param value 当前字符串值
 * @param restore 是否还原占位符
 * @param ctx 从外层协议和工具负载继承的语义
 * @param p 当前文档的替换记录
 * @return 匹配、遍历或替换失败时返回错误；成功返回 nil
 */
func (s *Session) walkString(value gjson.Result, restore bool, ctx jsonContext, p *jsonPatcher) error {
	if s == nil {
		return nil // Only signed reasoning needs processing during replay.
	}
	item := JSONString(value)
	if ctx.key == "encrypted_content" && item == "" && p.requestView != nil {
		// 协议密文已在 walkObject 跳过。此处是工具数据，真实空串与精简后的
		// 长字符串有相同摘要，二者都不能缓存，否则下次可能漏查新值。
		p.toolCiphertexts++
		at := value.Index + 1
		i := sort.Search(len(p.payloads), func(i int) bool { return p.payloads[i].at >= at })
		if i < len(p.payloads) && p.payloads[i].at == at {
			data := p.payloads[i].data
			item = unsafe.String(unsafe.SliceData(data), len(data))
		}
	}
	value.Str = item
	if ctx.definition && ctx.key != "description" || base64PayloadSize(item) >= 0 {
		return nil
	}
	if restore && !responseMarker.MatchString(item) {
		return nil
	}
	if p.decoded != nil {
		return s.collectDecodedMatches(value, ctx.key, p)
	}
	if restore && ctx.toolResult {
		// Syntax placeholders must be expanded before parsing. A decoded
		// value may contain quotes or backslashes, so it must wait until the
		// restored document tells us its JSON string context.
		item = s.restoreSyntax(item)
	}
	arguments := ctx.key == "arguments" || ctx.key == "partial_json" || ctx.key == "delta" && (strings.Contains(ctx.event, "arguments") || ctx.event == "input_json_delta")
	var out string
	var err error
	switch {
	case arguments && json.Valid([]byte(item)):
		out, err = s.transformDocument(item, restore, jsonContext{data: true})
	case ctx.toolResult && json.Valid([]byte(item)) && strings.ContainsAny(strings.TrimLeft(item, " \t\r\n")[:1], "{[\""): // 数字等标量没有内部结构，按字段名检查。
		if restore {
			out, err = s.transformDocument(item, true, jsonContext{data: true, textKeys: true})
		} else {
			out, err = s.maskToolResult(item)
		}
	case restore:
		out = s.restore(item, arguments)
	default:
		field := ""
		if ctx.data {
			field = ctx.key
		}
		out, err = s.maskText(item, field)
	}
	if err != nil || out == value.Str {
		return err
	}
	return p.replace(value, jsonQuote(out))
}

// jsonMatch is safe to cache: it contains coordinates and rule metadata only.
type jsonMatch struct {
	match
	syntax bool
}

type jsonTextMatch struct {
	jsonMatch
	value string
}

func (s *Session) maskToolResult(text string) (string, error) {
	spans, err := s.policyToolMatches(text)
	if err != nil {
		return "", err
	}
	var candidates []jsonTextMatch
	for _, span := range spans {
		value := text[span.start:span.end]
		if !span.syntax {
			if err := json.Unmarshal([]byte(`"`+value+`"`), &value); err != nil {
				return "", err
			}
		}
		candidates = append(candidates, jsonTextMatch{span, value})
	}
	s.indexOnce.Do(s.buildIndex)
	s.mu.RLock()
	hasKnown := s.known.size != 0
	s.mu.RUnlock()
	if hasKnown {
		known, err := s.collectToolMatches(text, true)
		if err != nil {
			return "", err
		}
		candidates = append(candidates, known...)
	}
	selected, blocked := s.selectJSONMatches(text, candidates)
	if len(blocked) > 0 {
		return "", &BlockedError{kinds: blocked}
	}
	if len(selected) > maxMatches {
		return "", errTooManyMatches
	}
	if len(selected) == 0 {
		return text, nil
	}
	// The dictionary distinguishes syntax from decoded values even when
	// both have identical bytes. Only the actual sensitive spans are held.
	tokens := make([]string, len(selected))
	for _, syntax := range []bool{false, true} {
		var originals strings.Builder
		var mappings []match
		for _, m := range selected {
			if m.syntax != syntax {
				continue
			}
			start := originals.Len()
			originals.WriteString(m.value)
			mappings = append(mappings, match{start, originals.Len(), m.kind, m.category, m.rawURL})
		}
		if len(mappings) == 0 {
			continue
		}
		values, err := s.remember(originals.String(), mappings, syntax)
		if err != nil {
			return "", err
		}
		for i, m := range selected {
			if m.syntax == syntax {
				tokens[i] = values[valueKey{m.value, syntax, m.rawURL}]
			}
		}
	}
	var out strings.Builder
	out.Grow(len(text))
	last := 0
	for i, m := range selected {
		out.WriteString(text[last:m.start])
		out.WriteString(tokens[i])
		last = m.end
	}
	out.WriteString(text[last:])
	return out.String(), nil
}

/**
 * @brief 缓存工具 JSON 的策略命中位置，调用方的已知值始终单独检查。
 * @param text 工具返回的 JSON 文本。
 * @return 只读的候选位置和表示形式，不含原文。
 * @return 解析、扫描或命中数量超限时返回错误。
 */
func (s *Session) policyToolMatches(text string) ([]jsonMatch, error) {
	key := s.policy.cacheKey(text)
	key.json = true
	if found, ok := s.policy.cache.get(key); ok {
		return found.json, nil
	}
	found, err := s.collectToolMatches(text, false)
	if err != nil {
		return nil, err
	}
	spans := make([]jsonMatch, 0, len(found))
	for _, m := range found {
		spans = append(spans, m.jsonMatch)
	}
	s.policy.cache.put(key, cachedMatches{json: spans})
	return spans, nil
}

func (s *Session) collectToolMatches(text string, known bool) ([]jsonTextMatch, error) {
	var found []match
	var err error
	if known {
		found = s.knownMatches(text)
		if len(found) == 0 && !strings.ContainsRune(text, '\\') && utf8.ValidString(text) {
			// Without JSON escapes or invalid UTF-8, decoding cannot reveal a
			// value that the scope's raw-text scan did not already see.
			return nil, nil
		}
	} else {
		found, err = s.policy.find(text)
	}
	if err != nil {
		return nil, err
	}
	found = append([]match(nil), found...)
	if len(found) > maxMatches {
		return nil, errTooManyMatches
	}
	sort.SliceStable(found, func(i, j int) bool {
		if found[i].start != found[j].start {
			return found[i].start < found[j].start
		}
		return found[i].end > found[j].end
	})
	var rawMatches []jsonTextMatch
	for _, m := range found {
		if s.policy.allowed(text[m.start:m.end]) {
			continue
		}
		rawMatches = append(rawMatches, jsonTextMatch{jsonMatch{m, true}, text[m.start:m.end]})
	}
	var candidates []jsonTextMatch
	var protected [][2]int
	p := &jsonPatcher{src: text, decoded: &candidates, protected: &protected, rawMatches: rawMatches, known: known}
	// Reuse the argument traversal, but collect decoded string matches before
	// applying any replacements. Raw matches may replace numbers or cross JSON
	// syntax, so parsing the already-masked text would lose other decoded hits.
	if err := s.walk(gjson.Parse(text), false, jsonContext{data: true}, p, 0); err != nil {
		return nil, err
	}
	for _, m := range p.rawMatches {
		if m.value != "" {
			candidates = append(candidates, m)
		}
	}
	// Keep overlapping candidates until policy and scope detections have
	// been combined. A known value can displace the first policy hit, making
	// a later overlapping policy hit eligible again.
	for _, span := range placeholderPattern.FindAllStringIndex(text, -1) {
		protected = append(protected, [2]int{span[0], span[1]})
	}
	sort.Slice(protected, func(i, j int) bool { return protected[i][0] < protected[j][0] })
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].start != candidates[j].start {
			return candidates[i].start < candidates[j].start
		}
		return candidates[i].end > candidates[j].end
	})
	kept := candidates[:0]
	pi := 0
	for _, m := range candidates {
		if s.policy.allowed(m.value) {
			continue
		}
		for pi < len(protected) && protected[pi][1] <= m.start {
			pi++
		}
		if pi == len(protected) || protected[pi][0] >= m.end {
			kept = append(kept, m)
		}
	}
	return kept, nil
}

/**
 * @brief 合并工具结果的原始及解码命中，保留用户规则重叠处未遮蔽的尾部。
 * @param text 原始工具结果 JSON。
 * @param candidates 已过滤受保护区域和允许项的候选命中。
 * @return 按原文顺序排列的非重叠命中，无命中时为空。
 * @return 裁剪重叠范围前按首次命中顺序去重的拦截类型。
 * @note 就地重排 candidates。
 */
func (s *Session) selectJSONMatches(text string, candidates []jsonTextMatch) ([]jsonTextMatch, []string) {
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].start != candidates[j].start {
			return candidates[i].start < candidates[j].start
		}
		return candidates[i].end > candidates[j].end
	})
	selected := candidates[:0]
	var blocked []string
	end := 0
	for _, m := range candidates {
		blocked = s.policy.appendBlockedKind(blocked, m.kind)
		if m.start < end {
			previous := len(selected) - 1
			// A complete match remains preferred when clipping exposed its start.
			if m.start == selected[previous].start && m.end > end {
				selected[previous], end = m, m.end
				continue
			}
			if !m.keepsTailAfter(selected[previous].match) {
				continue
			}
			m = clipJSONMatch(text, m, end)
			if m.value == "" || s.policy.allowed(m.value) {
				continue
			}
		}
		selected = append(selected, m)
		end = m.end
	}
	return selected, blocked
}

/**
 * @brief 从工具结果命中中移除已遮蔽的前缀，保留边界处分隔符和完整的 JSON 转义。
 * @param text 原始工具结果 JSON。
 * @param m 越过上一命中的候选项。
 * @param start 上一命中的结束位置；原始语法命中可能在 JSON 转义中间结束。
 * @return 仅保留未遮蔽部分的命中；没有剩余敏感字节时其值为空。
 */
func clipJSONMatch(text string, m jsonTextMatch, start int) jsonTextMatch {
	if m.syntax {
		m.value = strings.TrimLeft(text[start:m.end], overlapSeparators)
		m.start = m.end - len(m.value)
		return m
	}
	offset := 0
	for m.start < start {
		rawSize, size := jsonStringStep(text, m.start)
		m.start += rawSize
		offset += size
	}
	if m.start > start {
		// Restore both raw fragments before decoding the split character.
		m.start, m.value, m.syntax = start, text[start:m.end], true
		return m
	}
	value := m.value[offset:]
	m.value = strings.TrimLeft(value, overlapSeparators)
	for skipped := len(value) - len(m.value); skipped > 0; {
		rawSize, size := jsonStringStep(text, m.start)
		m.start += rawSize
		skipped -= size
	}
	return m
}

func (s *Session) collectDecodedMatches(value gjson.Result, key string, p *jsonPatcher) error {
	s.normalizeRawMatches(value, key, p)
	text := value.Str
	if p.known && !strings.ContainsRune(value.Raw, '\\') && utf8.ValidString(value.Raw) {
		return nil // already covered by the raw scope-value scan
	}
	var found []match
	var err error
	if p.known {
		found = s.knownMatches(text)
	} else {
		found, err = s.policy.find(text)
	}
	if err != nil {
		return err
	}
	found = s.policy.withoutExcluded(slices.Clone(found), key, text)
	if !p.known {
		found = append(found, s.policy.fieldSecrets(key, text)...)
	}
	if len(found) > maxMatches {
		return errTooManyMatches
	}
	sort.SliceStable(found, func(i, j int) bool {
		if found[i].start != found[j].start {
			return found[i].start < found[j].start
		}
		return found[i].end > found[j].end
	})
	rawSpans := jsonStringSpans(value, found)
	for i, m := range found {
		*p.decoded = append(*p.decoded, jsonTextMatch{jsonMatch{rawSpans[i], false}, text[m.start:m.end]})
	}
	if len(*p.decoded) > maxMatches {
		return errTooManyMatches
	}
	var placeholders []match
	for _, span := range placeholderPattern.FindAllStringIndex(text, -1) {
		placeholders = append(placeholders, match{start: span[0], end: span[1]})
	}
	for _, span := range jsonStringSpans(value, placeholders) {
		*p.protected = append(*p.protected, [2]int{span.start, span.end})
	}
	return nil
}

/**
 * @brief 把字符串内的原文命中换算为解码后的值，并去掉只有解码后才能排除的命中。
 * @param value 命中所在的 JSON 字符串。
 * @param key 解码后的字段名。
 * @param p 当前文档的替换记录，已处理的原文命中就地改写，排除的命中 value 置空。
 * @details 原文规则还会看到 JSON 语法、键名和数字。命中在字符串内时须覆盖完整的转义序列，
 *          否则只替换 \uXXXX 或 \n 的一部分会破坏 JSON。
 */
func (s *Session) normalizeRawMatches(value gjson.Result, key string, p *jsonPatcher) {
	end := value.Index + len(value.Raw) - 1
	type boundary struct {
		offset, index int
		end           bool
	}
	var points []boundary
	var indices []int
	for p.rawNext < len(p.rawMatches) {
		m := &p.rawMatches[p.rawNext]
		if m.start >= end {
			break
		}
		index := p.rawNext
		p.rawNext++
		if m.start < value.Index+1 || m.end > end {
			continue
		}
		points = append(points, boundary{m.start - value.Index, len(indices), false}, boundary{m.end - value.Index, len(indices), true})
		indices = append(indices, index)
	}
	if len(points) == 0 {
		return
	}
	sort.Slice(points, func(i, j int) bool { return points[i].offset < points[j].offset })
	spans := make([][2]int, len(indices))
	raw, decoded, previousRaw, previousDecoded := 1, 0, 1, 0
	for _, point := range points {
		for raw < point.offset {
			previousRaw, previousDecoded = raw, decoded
			rawSize, size := jsonStringStep(value.Raw, raw)
			raw, decoded = raw+rawSize, decoded+size
		}
		m := &p.rawMatches[indices[point.index]]
		if point.end {
			m.end, spans[point.index][1] = value.Index+raw, decoded
		} else if raw > point.offset {
			m.start, spans[point.index][0] = value.Index+previousRaw, previousDecoded
		} else {
			m.start, spans[point.index][0] = value.Index+raw, decoded
		}
	}
	text := JSONString(value)
	for i, index := range indices {
		m := &p.rawMatches[index]
		m.value = text[spans[i][0]:spans[i][1]]
		m.syntax = false
		if s.policy.allowed(m.value) || s.policy.excluded(m.match, m.value == text, key, text) {
			m.value = ""
		}
	}
}

// jsonStringSpans translates overlapping decoded spans through JSON escapes in
// one forward pass. It stores only match boundaries, not every byte's offset.
func jsonStringSpans(value gjson.Result, found []match) []match {
	if len(found) == 0 {
		return nil
	}
	points := make([]int, 0, 2*len(found))
	for _, m := range found {
		points = append(points, m.start, m.end)
	}
	sort.Ints(points)
	points = slices.Compact(points)
	offsets := make([]int, len(points))
	raw, decoded := 1, 0 // skip the opening quote
	for i, point := range points {
		for decoded < point {
			rawSize, size := jsonStringStep(value.Raw, raw)
			raw, decoded = raw+rawSize, decoded+size
		}
		offsets[i] = value.Index + raw
	}
	out := make([]match, 0, len(found))
	for _, m := range found {
		m.start, m.end = offsets[sort.SearchInts(points, m.start)], offsets[sort.SearchInts(points, m.end)]
		out = append(out, m)
	}
	return out
}

func jsonStringStep(raw string, at int) (int, int) {
	if raw[at] != '\\' {
		if raw[at] >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(raw[at:])
			return size, utf8.RuneLen(r)
		}
		return 1, 1
	}
	if raw[at+1] != 'u' {
		return 2, 1
	}
	hex, _ := strconv.ParseUint(raw[at+2:at+6], 16, 16)
	r := rune(hex)
	if utf16.IsSurrogate(r) {
		if at+12 <= len(raw)-1 && raw[at+6:at+8] == `\u` {
			next, _ := strconv.ParseUint(raw[at+8:at+12], 16, 16)
			if joined := utf16.DecodeRune(r, rune(next)); joined != utf8.RuneError {
				return 12, utf8.RuneLen(joined)
			}
		}
		r = utf8.RuneError
	}
	return 6, utf8.RuneLen(r)
}

/**
 * @brief 识别协议中的二进制源对象，普通工具数据仍需扫描。
 * @param value source 字段对象。
 * @return 带媒体类型、Base64 标记或 URL 标记时为真。
 */
func isBinarySource(value gjson.Result) bool {
	members := objectMembers(value, nil)
	typ := lastString(members, "type")
	mediaType := last(members, "media_type")
	return typ == "base64" || typ == "url" || mediaType.Exists() && mediaType.Type != gjson.Null
}

/**
 * @brief 定位供应商签名，Gemini 的普通文本 part 仍走常规脱敏
 * @param members 对象成员
 * @param event 对象的 type 字段
 * @return 签名字段，缺失时为零值
 */
func reasoningSignature(members []jsonMember, event string) gjson.Result {
	if event == "reasoning.encrypted" {
		return gjson.Result{}
	}
	if last(members, "thought").Type == gjson.True {
		if signature := last(members, "thoughtSignature"); signature.Str != "" {
			return signature
		}
		return last(members, "thought_signature")
	}
	if event == "thinking" || event == "reasoning" || strings.HasPrefix(event, "reasoning.") {
		return last(members, "signature")
	}
	return gjson.Result{}
}

/**
 * @brief 签名覆盖的可见正文及其在回放正文中的稳定位置
 */
type reasoningJSONField struct {
	path  string       ///< Responses 数组及下标；空字符串表示单字段正文
	value gjson.Result ///< 当前文档中的字符串及其字节位置
}

/**
 * @brief 签名回放需要改写或保护的字段
 */
type reasoningJSONPatch struct {
	value       string ///< 待写入的解码值
	insertKey   string ///< Gemini SDK 可省略的空正文字段；空字符串表示不插入
	insertValue string ///< 插入字段的解码值
}

/**
 * @brief 定位 Claude、Chat 和 Responses 中受同一签名覆盖的可见正文
 * @param members 签名对象成员
 * @param event 对象类型
 * @return 单字段正文的键名，供 Gemini 补写省略的正文
 * @return 与对象字段顺序无关的回放字段列表
 */
func signedReasoningFields(members []jsonMember, event string) (string, []reasoningJSONField) {
	key := "text"
	switch event {
	case "thinking":
		if last(members, "thinking").Type == gjson.String || last(members, "text").Type != gjson.String {
			key = "thinking"
		}
	case "reasoning.summary":
		key = "summary"
	}
	field := last(members, key)
	var fields []reasoningJSONField
	if event == "reasoning" {
		for _, section := range []string{"content", "summary"} {
			array := last(members, section)
			if !array.IsArray() {
				continue
			}
			for index, item := range array.Array() {
				if !item.IsObject() {
					continue
				}
				value := last(objectMembers(item, nil), "text")
				if value.Type == gjson.String {
					fields = append(fields, reasoningJSONField{path: section + "." + strconv.Itoa(index), value: value})
				}
			}
		}
	}
	if len(fields) == 0 || field.Type == gjson.String {
		fields = append(fields, reasoningJSONField{value: field})
	}
	return key, fields
}

/**
 * @brief 为签名及可见思考正文准备替换，普通兄弟字段仍按正常顺序遍历
 * @param members 对象成员
 * @param event 对象类型
 * @param sig 原始签名字段
 * @param restore 输出给客户端时为 true，回放给供应商时为 false
 * @param p 当前文档的替换记录
 * @return 无法解封签名、记录替换或定位字段时返回错误
 */
func (s *Session) signedReasoning(members []jsonMember, event string, sig gjson.Result, restore bool, p *jsonPatcher) error {
	key, fields := signedReasoningFields(members, event)
	if p.reasoning == nil {
		p.reasoning = make(map[int]reasoningJSONPatch)
	}
	_, handled := p.replacements[sig.Index]
	visibleBytes := 0
	for _, field := range fields {
		if field.value.Type == gjson.String {
			visible := JSONString(field.value)
			p.reasoning[field.value.Index] = reasoningJSONPatch{value: visible}
			if text, precomputed := p.replacements[field.value.Index]; precomputed {
				handled = true
				visible = text
			}
			visibleBytes += len(visible)
		}
	}
	signature := JSONString(sig)
	if handled || !restore && !strings.HasPrefix(signature, ReasoningSignaturePrefix) {
		p.reasoningBytes += visibleBytes
		if p.reasoningBytes > maxTextBytes {
			return ErrInvalidReasoningSignature
		}
		return nil
	}
	if !restore {
		return p.replaySignedReasoning(signature, sig, key, fields)
	}
	var edits []ReasoningEdit
	remaining := maxTextBytes - p.reasoningBytes
	for _, field := range fields {
		if field.value.Type != gjson.String {
			continue
		}
		start := len(edits)
		visible, err := s.restoreReasoning(p.reasoning[field.value.Index].value, &edits, remaining, MaxReasoningEdits-start)
		if err != nil {
			return err
		}
		remaining -= len(visible)
		for i := start; i < len(edits); i++ {
			edits[i].Field = field.path
		}
		p.reasoning[field.value.Index] = reasoningJSONPatch{value: visible}
	}
	signature, err := WrapReasoningSignature(signature, edits)
	if err != nil {
		return err
	}
	p.reasoningBytes = maxTextBytes - remaining
	p.reasoning[sig.Index] = reasoningJSONPatch{value: signature}
	return nil
}

/**
 * @brief 仅在签名覆盖的字段中撤销客户端展示时的实际替换
 * @param signature 客户端提供的签名值
 * @param sig 签名在当前 JSON 中的位置
 * @param key 单字段正文的键名
 * @param fields 允许封套引用的正文位置
 * @return 封套损坏、引用缺失或容量超限时返回 ErrInvalidReasoningSignature
 */
func (p *jsonPatcher) replaySignedReasoning(signature string, sig gjson.Result, key string, fields []reasoningJSONField) error {
	original, edits, err := parseReasoningSignature(signature)
	if err != nil || len(edits) == 0 {
		return err
	}
	groups, err := reasoningEditsByField(edits)
	if err != nil {
		return err
	}
	signaturePatch := reasoningJSONPatch{value: original}
	remaining := maxTextBytes - p.reasoningBytes
	for _, field := range fields {
		visible := p.reasoning[field.value.Index].value
		if fieldEdits := groups[field.path]; len(fieldEdits) > 0 {
			if field.value.Type != gjson.String && field.value.Exists() {
				return ErrInvalidReasoningSignature
			}
			visible, err = applyReasoningEdits(visible, fieldEdits, remaining)
			if err != nil {
				return err
			}
			delete(groups, field.path)
			if field.value.Exists() {
				p.reasoning[field.value.Index] = reasoningJSONPatch{value: visible}
			} else {
				// Gemini SDKs may omit an empty text field when replaying its signed part.
				signaturePatch.insertKey, signaturePatch.insertValue = key, visible
			}
		}
		remaining -= len(visible)
	}
	if len(groups) != 0 || remaining < 0 {
		return ErrInvalidReasoningSignature
	}
	p.reasoningBytes = maxTextBytes - remaining
	p.reasoning[sig.Index] = signaturePatch
	return nil
}
