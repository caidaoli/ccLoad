package privacy

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	mappingTTL = 24 * time.Hour
	// At capacity, values idle for longer than this may be evicted. Newer
	// values can still be needed by an in-flight response, so they are kept
	// and masking fails closed instead.
	evictionGrace = time.Hour
	pruneInterval = time.Minute
	maxEntries    = 65536
	maxScopeItems = 4096
	maxHeldBytes  = 32 << 20
	maxTextBytes  = 64 << 20
	maxMatches    = 65536
)

var errCapacity = errors.New("privacy mapping capacity exceeded")

/**
 * @brief 原占位符及响应中可还原的 URL 编码形式。
 */
const (
	placeholderBodyPattern = `CCLOAD_[A-Z][A-Z0-9_]{0,23}_[a-f0-9]{16}` ///< 两种占位符共用的类型与摘要。
	encodedPlaceholderOpen = `%7[Bb]%7[Bb]`                             ///< URL 编码的左花括号。
	encodedPlaceholderEnd  = `%7[Dd]%7[Dd]`                             ///< URL 编码的右花括号。
)

/**
 * @brief 请求原占位符和响应可还原标记的匹配范围。
 */
var (
	placeholderPattern         = regexp.MustCompile(`\{\{` + placeholderBodyPattern + `\}\}`)
	encodedPlaceholderPrefix   = regexp.MustCompile(encodedPlaceholderOpen + `CCLOAD_`)
	responsePlaceholderPattern = regexp.MustCompile(placeholderPattern.String() + `|` + encodedPlaceholderOpen +
		placeholderBodyPattern + encodedPlaceholderEnd)
)

/**
 * @brief 单块签名推理允许回放的最大可见文本字节数
 */
const MaxReasoningTextBytes = maxTextBytes

/**
 * @brief 调用方字典中的原值与占位符映射。
 * @note 仅使用时间、当前规则版本和 URL 别名状态可在发布后更新。
 */
type entry struct {
	value, placeholder, kind, category string        ///< 原值、占位符、类型与规则分类。
	syntax                             bool          ///< 对应原始 JSON 语法片段。
	rawURL                             bool          ///< 原值已经是 URL 内的编码字节。
	used                               time.Time     ///< 最近使用时间，受 Engine.mu 保护。
	urlAlias                           atomic.Bool   ///< URL 编码表示曾经给客户端使用，后续请求须重新遮蔽。
	matchedVersion                     atomic.Uint64 ///< 最近认出该值的自定义策略版本。
}

/**
 * @brief 区分相同字节的普通文本、JSON 语法和已编码 URL 值。
 */
type valueKey struct {
	value  string ///< 要恢复的原字节。
	syntax bool   ///< 是否为独立 JSON 语法片段。
	rawURL bool   ///< 是否是已编码的 URL 片段。
}

// A scope is in Engine.scopes only while it holds values; drop removes it.
type scopeValues struct {
	key          [32]byte
	values       map[valueKey]*entry // value and its JSON representation → mapping
	placeholders map[string]*entry   // placeholder → mapping
	used         time.Time
}

// Engine owns process-local mappings. Scopes and values are never persisted.
// A value expires 24 hours after it was last masked or restored. At capacity,
// values idle for over an hour are evicted least recently used first.
type Engine struct {
	mu      sync.Mutex
	key     [32]byte
	scopes  map[[32]byte]*scopeValues
	entries int
	bytes   int
	pruned  time.Time
	now     func() time.Time
}

// NewEngine creates an engine with a fresh cryptographic process key.
func NewEngine() *Engine {
	e := &Engine{scopes: make(map[[32]byte]*scopeValues), now: time.Now}
	_, _ = rand.Read(e.key[:]) // crypto/rand.Read never returns an error.
	return e
}

// HasMappings reports whether scope still has unexpired reversible values.
// It does not extend their lifetime.
func (e *Engine) HasMappings(scope string) bool {
	key := sha256.Sum256([]byte(scope))
	e.mu.Lock()
	defer e.mu.Unlock()
	held := e.scopes[key]
	return held != nil && e.now().Sub(held.used) < mappingTTL
}

// Session binds one request's policy to its scope's shared dictionary.
type Session struct {
	engine *Engine
	scope  [32]byte
	policy *Policy

	indexOnce sync.Once
	mu        sync.RWMutex
	known     knownIndex

	sent map[string]string // placeholder → category sent upstream, guarded by mu

	observe              bool
	restored, unrestored atomic.Uint64
	masking              atomic.Int64 // nanoseconds spent in MaskText and MaskJSON
}

// Session returns a request session. policy must not be nil; it stays fixed
// for the request's retries and protocol conversions.
func (e *Engine) Session(scope string, policy *Policy) *Session {
	return &Session{engine: e, scope: sha256.Sum256([]byte(scope)), policy: policy}
}

// Enabled reports whether this request's policy masks new sensitive values.
// Restoration works when it is false.
func (s *Session) Enabled() bool { return s.policy.Enabled() }

/**
 * @brief 待遮蔽的区间及其检测来源。
 */
type match struct {
	start, end     int    ///< 原文起止位置。
	kind, category string ///< 脱敏类型与类别。
	rawURL         bool   ///< 来自已经转义的 URL 片段。
}

func wordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' }

func whole(s string, a, b int) bool {
	if a > 0 {
		r, _ := utf8.DecodeLastRuneInString(s[:a])
		if wordRune(r) {
			return false
		}
	}
	if b < len(s) {
		r, _ := utf8.DecodeRuneInString(s[b:])
		if wordRune(r) {
			return false
		}
	}
	return true
}

// MaskText replaces sensitive spans with stable, scope-specific placeholders.
func (s *Session) MaskText(text string) (string, error) {
	if !s.Enabled() {
		return text, nil
	}
	defer s.addMaskTime(time.Now())
	return s.maskText(text)
}

// MaskDuration returns the total time this session spent in MaskText and MaskJSON.
func (s *Session) MaskDuration() time.Duration { return time.Duration(s.masking.Load()) }

/**
 * @brief 累计扫描耗时，同一时钟刻度内完成的扫描仍计为已执行
 * @param start 扫描开始时刻
 * @note 并发安全；每次扫描至少计一纳秒，零值保留给尚未扫描的会话
 */
func (s *Session) addMaskTime(start time.Time) {
	// 统计层以零值识别未扫描；粗粒度时钟不应让已完成扫描消失。
	s.masking.Add(int64(max(time.Since(start), time.Nanosecond)))
}

func (s *Session) maskText(text string) (string, error) {
	if len(text) > maxTextBytes {
		return "", errors.New("privacy text exceeds 64 MiB")
	}
	detected, err := s.policy.find(text)
	if err != nil {
		return "", err
	}
	// A secret found on an earlier turn stays masked when later prose no
	// longer has the label that originally identified it.
	known := s.knownMatches(text)
	if len(detected)+len(known) > maxMatches {
		return "", errTooManyMatches
	}
	if len(detected)+len(known) == 0 {
		return text, nil
	}
	found := make([]match, 0, len(detected)+len(known))
	found = append(append(found, detected...), known...)
	return s.apply(text, found)
}

/**
 * @brief 选择可替换的命中；用户规则与其他命中重叠时继续遮蔽超出的部分。
 * @param text 待遮蔽文本。
 * @param found 规则与已知值的候选命中。
 * @param onClip 命中裁剪时通知预览沿用原规则来源；可为 nil。
 * @return 按文本顺序排列的非重叠命中，无命中时为空。
 * @note 就地重排 found。
 */
func (s *Session) selectMatches(text string, found []match, onClip func(original, clipped match)) []match {
	sort.SliceStable(found, func(i, j int) bool {
		if found[i].start != found[j].start {
			return found[i].start < found[j].start
		}
		return found[i].end > found[j].end
	})
	protected := placeholderPattern.FindAllStringIndex(text, -1)
	selected := make([]match, 0, len(found))
	end, p := 0, 0
	for _, m := range found {
		for p < len(protected) && protected[p][1] <= m.start {
			p++
		}
		if m.end <= m.start || p < len(protected) && protected[p][0] < m.end || s.policy.allowed(text[m.start:m.end]) {
			continue
		}
		if m.start < end {
			previous := len(selected) - 1
			// A complete match remains preferred when clipping exposed its start.
			if m.start == selected[previous].start && m.end > end {
				selected[previous], end = m, m.end
				continue
			}
			if !m.keepsTailAfter(selected[previous]) {
				continue
			}
			tail := strings.TrimLeft(text[end:m.end], overlapSeparators)
			if tail == "" || s.policy.allowed(tail) {
				continue
			}
			original := m
			m.start = m.end - len(tail)
			if onClip != nil {
				onClip(original, m)
			}
		}
		selected = append(selected, m)
		end = m.end
	}
	return selected
}

/**
 * @brief 重叠命中边界处保留的 URL 分隔符与空白。
 */
const overlapSeparators = "/.: \t\r\n"

/**
 * @brief 判断后一命中是否越过前一命中，且其中之一来自用户规则或词表。
 * @param previous 已选中的前一命中，与当前命中重叠。
 * @return 是否应继续处理当前命中未被覆盖的部分。
 */
func (m match) keepsTailAfter(previous match) bool {
	return m.end > previous.end && (m.category == "custom" || m.category == "word" ||
		previous.category == "custom" || previous.category == "word")
}

func (s *Session) apply(text string, found []match) (string, error) {
	selected := s.selectMatches(text, found, nil)
	if len(selected) == 0 {
		return text, nil
	}
	values, err := s.remember(text, selected, false)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	last := 0
	for _, m := range selected {
		out.WriteString(text[last:m.start])
		out.WriteString(values[valueKey{text[m.start:m.end], false, m.rawURL}])
		last = m.end
	}
	out.WriteString(text[last:])
	return out.String(), nil
}

/**
 * @brief 登记所选敏感片段，并按其编码方式返回可逆占位符。
 * @param text 敏感片段所在的文本。
 * @param selected 要登记的区间。
 * @param syntax 是否用 JSON 语法模式登记。
 * @return 原值及编码方式对应的占位符。
 * @return 字典容量不足时返回 errCapacity。
 */
func (s *Session) remember(text string, selected []match, syntax bool) (map[valueKey]string, error) {
	e := s.engine
	e.mu.Lock()
	now := e.now()
	e.prune(now)
	held := e.scopes[s.scope]
	if held == nil {
		held = &scopeValues{key: s.scope, values: make(map[valueKey]*entry), placeholders: make(map[string]*entry)}
	}
	out := make(map[valueKey]string, len(selected))
	items := make([]*entry, 0, len(selected))
	var added []*entry
	size := 0
	for _, m := range selected {
		value := text[m.start:m.end]
		key := valueKey{value, syntax, m.rawURL}
		if _, ok := out[key]; ok {
			continue
		}
		item := held.values[key]
		if item == nil {
			h := hmac.New(sha256.New, e.key[:])
			_, _ = h.Write(s.scope[:])
			mode := byte(0)
			if syntax {
				mode |= 1
			}
			if m.rawURL {
				mode |= 2
			}
			_, _ = h.Write([]byte{mode})
			_, _ = h.Write([]byte(m.kind + "\x00" + value))
			item = &entry{
				value:       strings.Clone(value),
				placeholder: "{{CCLOAD_" + m.kind + "_" + hex.EncodeToString(h.Sum(nil)[:8]) + "}}",
				kind:        m.kind,
				category:    m.category,
				syntax:      syntax,
				rawURL:      m.rawURL,
			}
			added = append(added, item)
			size += len(item.value) + len(item.placeholder)
		}
		item.used = now
		if item.category == "word" || item.category == "custom" {
			item.matchedVersion.Store(s.policy.version)
		}
		out[key] = item.placeholder
		items = append(items, item)
	}
	if len(added) > 0 {
		if err := e.makeRoom(held, len(added), size, now); err != nil {
			e.mu.Unlock()
			return nil, err
		}
		for _, item := range added {
			held.values[valueKey{item.value, item.syntax, item.rawURL}] = item
			held.placeholders[item.placeholder] = item
		}
		e.entries += len(added)
		e.bytes += size
		e.scopes[s.scope] = held
	}
	held.used = now
	e.mu.Unlock()
	s.learn(items)
	return out, nil
}

func (e *Engine) prune(now time.Time) {
	if now.Sub(e.pruned) < pruneInterval {
		return
	}
	e.pruned = now
	for _, held := range e.scopes {
		for _, item := range held.values {
			if now.Sub(item.used) >= mappingTTL {
				e.drop(held, item)
			}
		}
	}
}

func (e *Engine) drop(held *scopeValues, item *entry) {
	delete(held.values, valueKey{item.value, item.syntax, item.rawURL})
	delete(held.placeholders, item.placeholder)
	e.entries--
	e.bytes -= len(item.value) + len(item.placeholder)
	if len(held.values) == 0 {
		delete(e.scopes, held.key)
	}
}

type heldEntry struct {
	held *scopeValues
	item *entry
}

// makeRoom evicts only values idle beyond evictionGrace, least recently used
// first. The scope count needs no limit of its own: every scope holds values.
func (e *Engine) makeRoom(held *scopeValues, items, size int, now time.Time) error {
	if size > maxHeldBytes {
		return errCapacity
	}
	idle := func(scopes ...*scopeValues) []heldEntry {
		var out []heldEntry
		for _, scope := range scopes {
			for _, item := range scope.values {
				if now.Sub(item.used) > evictionGrace {
					out = append(out, heldEntry{scope, item})
				}
			}
		}
		slices.SortFunc(out, func(a, b heldEntry) int { return a.item.used.Compare(b.item.used) })
		return out
	}
	if over := len(held.values) + items - maxScopeItems; over > 0 {
		victims := idle(held)
		if len(victims) < over {
			return errCapacity
		}
		for _, victim := range victims[:over] {
			e.drop(held, victim.item)
		}
	}
	if e.entries+items > maxEntries || e.bytes+size > maxHeldBytes {
		all := make([]*scopeValues, 0, len(e.scopes))
		for _, scope := range e.scopes {
			all = append(all, scope)
		}
		// Free some headroom too, so a full engine does not sort every value
		// under the lock for each new one.
		for _, victim := range idle(all...) {
			if e.entries+items <= maxEntries-maxEntries/16 && e.bytes+size <= maxHeldBytes-maxHeldBytes/16 {
				break
			}
			e.drop(victim.held, victim.item)
		}
	}
	if e.entries+items > maxEntries || e.bytes+size > maxHeldBytes {
		return errCapacity
	}
	return nil
}

func (e *Engine) snapshot(scope [32]byte) []*entry {
	e.mu.Lock()
	defer e.mu.Unlock()
	held := e.scopes[scope]
	if held == nil {
		return nil
	}
	now := e.now()
	out := make([]*entry, 0, len(held.values))
	for _, item := range held.values {
		if now.Sub(item.used) < mappingTTL {
			out = append(out, item)
		}
	}
	return out
}

// knownIndex finds a scope's earlier values in one pass over the text. Every
// match must be a whole word, so only positions after a non-word rune are tried.
// Values share a bucket by their first two bytes and a group by length, so
// each position costs one lookup per distinct length, longest first. Scanning
// continues inside a hit: when another detection displaces it, an overlapping
// later value must still be a candidate for selectMatches.
type knownIndex struct {
	pairs  map[uint16][]knownGroup
	single [256]*entry
	size   int
}

type knownGroup struct {
	length int
	values map[string]*entry
}

func (k *knownIndex) add(item *entry) {
	if len(item.value) == 1 {
		if k.single[item.value[0]] == nil {
			k.single[item.value[0]] = item
			k.size++
		}
		return
	}
	if k.pairs == nil {
		k.pairs = make(map[uint16][]knownGroup)
	}
	key := uint16(item.value[0])<<8 | uint16(item.value[1])
	groups := k.pairs[key]
	i, found := slices.BinarySearchFunc(groups, len(item.value), func(g knownGroup, length int) int { return length - g.length })
	if !found {
		groups = slices.Insert(groups, i, knownGroup{length: len(item.value), values: make(map[string]*entry)})
		k.pairs[key] = groups
	}
	if groups[i].values[item.value] == nil {
		groups[i].values[item.value] = item
		k.size++
	}
}

func (k *knownIndex) find(text string) []match {
	if k.size == 0 {
		return nil
	}
	var out []match
	afterWord := false
	for i := 0; i < len(text); {
		if !afterWord {
			if item := k.at(text, i); item != nil {
				out = append(out, match{i, i + len(item.value), item.kind, item.category, item.rawURL})
				if len(out) > maxMatches {
					return out
				}
			}
		}
		r, size := rune(text[i]), 1
		if r >= utf8.RuneSelf {
			r, size = utf8.DecodeRuneInString(text[i:])
		}
		afterWord = wordRune(r)
		i += size
	}
	return out
}

func (k *knownIndex) at(text string, i int) *entry {
	accept := func(item *entry) bool {
		end := i + len(item.value)
		return whole(text, i, end) && (item.kind != "PHONE" || phoneAt(text, i, end))
	}
	if i+1 < len(text) {
		for _, g := range k.pairs[uint16(text[i])<<8|uint16(text[i+1])] {
			if end := i + g.length; end <= len(text) {
				if item := g.values[text[i:end]]; item != nil && accept(item) {
					return item
				}
			}
		}
	}
	if item := k.single[text[i]]; item != nil && accept(item) {
		return item
	}
	return nil
}

func (s *Session) knownMatches(text string) []match {
	s.indexOnce.Do(s.buildIndex)
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.known.find(text)
}

func (s *Session) buildIndex() {
	for _, item := range s.engine.snapshot(s.scope) {
		s.index(item)
	}
}

func (s *Session) learn(items []*entry) {
	s.indexOnce.Do(s.buildIndex)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, item := range items {
		s.index(item)
	}
}

/**
 * @brief 添加当前策略仍可遮蔽的历史原值或已输出的 URL 别名。
 * @param item 当前调用方的字典项。
 * @details 用户词表和规则继续按当前匹配结果生效，包括 URL 编码前仍命中的完整值。
 */
func (s *Session) index(item *entry) {
	if item.syntax || !s.policy.covers(item.category) || s.policy.allowed(item.value) {
		return
	}
	configured := item.category == "word" || item.category == "custom"
	if !configured {
		s.known.add(item)
	}
	if !item.urlAlias.Load() {
		return
	}
	if configured && item.matchedVersion.Load() != s.policy.version {
		matches, err := s.policy.find(item.value)
		if err != nil || !slices.ContainsFunc(matches, func(m match) bool {
			return m.start == 0 && m.end == len(item.value) && m.kind == item.kind && m.category == item.category
		}) {
			return
		}
	}
	s.known.add(&entry{value: escapeURLComponent(item.value), kind: item.kind, category: item.category, rawURL: true})
}

// ObserveRestoration returns an independent output observer sharing this scope's
// dictionary. Internal history restoration on the original session is not counted.
func (s *Session) ObserveRestoration() *Session {
	return &Session{engine: s.engine, scope: s.scope, policy: s.policy, observe: true}
}

// UnrestoredTokens counts observed occurrences with the {{CCLOAD_ marker that
// could not be restored, including damaged and truncated placeholders.
func (s *Session) UnrestoredTokens() uint64 { return s.unrestored.Load() }

// RestoredTokens counts observed placeholder occurrences that were restored.
func (s *Session) RestoredTokens() uint64 { return s.restored.Load() }

// Counts groups distinct placeholders by settings category.
type Counts struct {
	Secret   int `json:"secret,omitempty"`
	Personal int `json:"personal,omitempty"`
	Word     int `json:"word,omitempty"`
	Custom   int `json:"custom,omitempty"`
}

// Total returns the number of counted placeholders.
func (c Counts) Total() int { return c.Secret + c.Personal + c.Word + c.Custom }

func (c *Counts) add(category string) {
	switch category {
	case "":
		c.Secret++
	case "word":
		c.Word++
	case "custom":
		c.Custom++
	default: // personal and the optional personal kinds
		c.Personal++
	}
}

// CountSent counts the distinct live placeholders of this scope in a body sent
// upstream and adds them to the request's sent set. A disabled policy counts
// nothing: placeholders it passes through were masked by an earlier policy.
func (s *Session) CountSent(body []byte) Counts {
	if s == nil || !s.policy.Enabled() || !bytes.Contains(body, []byte("{{CCLOAD_")) {
		return Counts{}
	}
	found := s.engine.categories(s.scope, body)
	var counts Counts
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sent == nil {
		s.sent = make(map[string]string, len(found))
	}
	for placeholder, category := range found {
		counts.add(category)
		s.sent[placeholder] = category
	}
	return counts
}

// SentCounts returns the union of all bodies passed to CountSent.
func (s *Session) SentCounts() Counts {
	var counts Counts
	if s == nil {
		return counts
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, category := range s.sent {
		counts.add(category)
	}
	return counts
}

// RestoreText restores only placeholders owned by this authenticated scope.
func (s *Session) RestoreText(text string) string {
	return s.restore(text, false)
}

/**
 * @brief 记录一次按原文输出的占位符
 * @note 仅更新当前输出观测会话的计数。
 */
func (s *Session) ObserveUnrestoredPlaceholder() {
	if s.observe {
		s.unrestored.Add(1)
	}
}

/**
 * @brief 查询已识别的完整占位符，复用不可变字典原值
 * @param token 当前文本通道已识别的占位符，可用原花括号或 URL 编码花括号
 * @return 原值，URL 编码占位符返回组件转义后的值；字典缺失或过期时返回 token
 * @return 是否命中
 * @note 刷新命中项的空闲时间，在输出观测会话中计数。
 */
func (s *Session) RestorePlaceholder(token string) (string, bool) {
	e := s.engine
	e.mu.Lock()
	var item *entry
	if held := e.scopes[s.scope]; held != nil {
		item = held.resolvePlaceholder(canonicalPlaceholder(token), e.now(), false)
	}
	e.mu.Unlock()
	if item == nil {
		s.ObserveUnrestoredPlaceholder()
		return token, false
	}
	if s.observe {
		s.restored.Add(1)
	}
	return restorePlaceholderValue(token, item), true
}

/**
 * @brief 将已识别的完整占位符转换为字典键。
 * @param token 完整占位符。
 * @return 使用原花括号的字典键。
 */
func canonicalPlaceholder(token string) string {
	const open, close = "%7B%7B", "%7D%7D"
	if len(token) > len(open)+len(close) && token[0] == '%' &&
		strings.EqualFold(token[:len(open)], open) && strings.EqualFold(token[len(token)-len(close):], close) {
		return "{{" + token[len(open):len(token)-len(close)] + "}}"
	}
	return token
}

/**
 * @brief 判断已解码文本是否有可还原的占位符前缀。
 * @param text 已解码的文本。
 * @return 在原花括号或 URL 编码花括号之后读到占位符标记时为 true。
 */
func hasResponsePlaceholderPrefix(text string) bool {
	return strings.Contains(text, "{{CCLOAD_") || strings.Contains(text, "%7") && encodedPlaceholderPrefix.MatchString(text)
}

/**
 * @brief 统计原始或 URL 编码形式的待还原候选。
 * @param text 已解码的文本片段。
 * @return 含损坏与截断候选的前缀数。
 */
func countResponsePlaceholderPrefixes(text string) int {
	count := strings.Count(text, "{{CCLOAD_")
	if strings.Contains(text, "%7") {
		count += len(encodedPlaceholderPrefix.FindAllStringIndex(text, -1))
	}
	return count
}

/**
 * @brief 按占位符使用的表示方式渲染已解析的字典值。
 * @param token 完整占位符。
 * @param item 命中的不可变字典映射。
 * @return URL 编码占位符的值按 URL 组件转义，其余返回原值。
 * @note 标记可见的不同 URL 编码，后续请求可重新遮蔽。
 */
func restorePlaceholderValue(token string, item *entry) string {
	if token[0] != '%' || item.rawURL {
		return item.value
	}
	value := escapeURLComponent(item.value)
	if value != item.value && !item.syntax {
		item.urlAlias.Store(true)
	}
	return value
}

/**
 * @brief 编码路径段或查询参数中的一个完整值。
 * @param value 未编码的字典原值。
 * @return URL 组件值，统一以 %20 表示空格。
 */
func escapeURLComponent(value string) string {
	return strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
}

/**
 * @brief 在签名块的剩余预算内规划还原，校验完成后一次拼出明文
 * @param text 当前字段的上游原文
 * @param edits 接收相对此字段的逆向编辑
 * @param maxBytes 剩余可见文本字节数
 * @param maxEdits 允许本次新增的编辑数
 * @return 还原后的字段，未发生替换时复用原文
 * @return 超出字节数或编辑数预算时返回 ErrInvalidReasoningSignature
 * @note 命中值来自调用方字典；编辑记录只包含占位符与坐标。
 */
func (s *Session) restoreReasoning(text string, edits *[]ReasoningEdit, maxBytes, maxEdits int) (string, error) {
	var parts []string
	last, visibleBytes, scan := 0, 0, 0
	for scan < len(text) {
		span := responsePlaceholderPattern.FindStringIndex(text[scan:])
		if span == nil {
			break
		}
		start, end := scan+span[0], scan+span[1]
		if s.observe {
			s.unrestored.Add(uint64(countResponsePlaceholderPrefixes(text[scan:start])))
		}
		scan = end
		token := text[start:end]
		value, ok := s.RestorePlaceholder(token)
		if !ok {
			continue
		}
		prefix := text[last:start]
		visibleBytes += len(prefix)
		if maxEdits == 0 || visibleBytes+len(value) > maxBytes {
			return "", ErrInvalidReasoningSignature
		}
		*edits = append(*edits, ReasoningEdit{Offset: visibleBytes, Length: len(value), Placeholder: token})
		maxEdits--
		parts = append(parts, prefix, value)
		visibleBytes += len(value)
		last = end
	}
	if s.observe {
		s.unrestored.Add(uint64(countResponsePlaceholderPrefixes(text[scan:])))
	}
	tail := text[last:]
	if visibleBytes+len(tail) > maxBytes {
		return "", ErrInvalidReasoningSignature
	}
	if len(parts) == 0 {
		return text, nil
	}
	return strings.Join(append(parts, tail), ""), nil
}

func (s *Session) restore(text string, escaped bool) string {
	return s.restoreMode(text, escaped, false)
}

// Rebuild tool JSON syntax before restoring its decoded string values. A raw
// fragment and an identical decoded value have different placeholder identities.
func (s *Session) restoreSyntax(text string) string {
	return s.restoreMode(text, false, true)
}

/**
 * @brief 按响应文本的上下文恢复字典值或重建工具结果 JSON 语法。
 * @param text 已解码的响应文本或待重建的 JSON。
 * @param escaped 普通还原值是否须转义成内层 JSON 字符串内容。
 * @param syntaxOnly 是否仅接受可重建工具结果 JSON 的原始语法占位符。
 * @return 还原文本，无有效字典项时返回原文。
 */
func (s *Session) restoreMode(text string, escaped, syntaxOnly bool) string {
	pattern := placeholderPattern
	if syntaxOnly {
		if !strings.Contains(text, "{{CCLOAD_") {
			return text
		}
	} else {
		if !hasResponsePlaceholderPrefix(text) {
			return text
		}
		pattern = responsePlaceholderPattern
	}
	spans := pattern.FindAllStringIndex(text, -1)
	values := s.engine.resolve(s.scope, text, spans, syntaxOnly)
	if s.observe && !syntaxOnly {
		resolved := 0
		for _, span := range spans {
			if _, ok := values[text[span[0]:span[1]]]; ok {
				resolved++
			}
		}
		s.restored.Add(uint64(resolved))
		s.unrestored.Add(uint64(countResponsePlaceholderPrefixes(text) - resolved))
	}
	if len(values) == 0 {
		return text
	}
	var out strings.Builder
	last := 0
	for _, span := range spans {
		token := text[span[0]:span[1]]
		item := values[token]
		if item == nil {
			continue
		}
		value := restorePlaceholderValue(token, item)
		if escaped {
			value = jsonQuote(value)
			value = value[1 : len(value)-1]
		}
		out.WriteString(text[last:span[0]])
		out.WriteString(value)
		last = span[1]
	}
	out.WriteString(text[last:])
	return out.String()
}

/**
 * @brief 一次锁定当前调用方字典，查询文本中匹配的占位符。
 * @param scope 已认证的字典作用域。
 * @param text 待还原文本。
 * @param spans 文本中的完整占位符范围。
 * @param syntaxOnly 是否只接受 JSON 语法片段。
 * @return 以文本中的占位符表示方式为键的字典项；未命中时为空。
 */
func (e *Engine) resolve(scope [32]byte, text string, spans [][]int, syntaxOnly bool) map[string]*entry {
	if len(spans) == 0 {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	held := e.scopes[scope]
	if held == nil {
		return nil
	}
	now := e.now()
	out := make(map[string]*entry)
	for _, span := range spans {
		placeholder := text[span[0]:span[1]]
		if item := held.resolvePlaceholder(canonicalPlaceholder(placeholder), now, syntaxOnly); item != nil {
			out[placeholder] = item
		}
	}
	return out
}

/**
 * @brief 在已锁定的调用方字典中读取有效条目并刷新空闲时间
 * @param token 完整占位符
 * @param now 本次查询的时刻
 * @param syntaxOnly 是否限定为 JSON 语法片段
 * @return 命中的条目；类型不符、过期或缺失时为 nil
 * @note 调用方持有 Engine.mu；返回条目的原值不可变。
 */
func (held *scopeValues) resolvePlaceholder(token string, now time.Time, syntaxOnly bool) *entry {
	item := held.placeholders[token]
	if item == nil || syntaxOnly && !item.syntax || now.Sub(item.used) >= mappingTTL {
		return nil
	}
	item.used, held.used = now, now
	return item
}

// categories maps this scope's live placeholders in body to their category
// without extending their lifetime.
func (e *Engine) categories(scope [32]byte, body []byte) map[string]string {
	spans := placeholderPattern.FindAllIndex(body, -1)
	e.mu.Lock()
	defer e.mu.Unlock()
	held := e.scopes[scope]
	if held == nil {
		return nil
	}
	now := e.now()
	out := make(map[string]string)
	for _, span := range spans {
		placeholder := body[span[0]:span[1]]
		if item := held.placeholders[string(placeholder)]; item != nil && now.Sub(item.used) < mappingTTL {
			out[item.placeholder] = item.category
		}
	}
	return out
}

// Stats reports the live dictionary: scopes, values and their held bytes.
func (e *Engine) Stats() (scopes, entries, size int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.prune(e.now())
	return len(e.scopes), e.entries, e.bytes
}

// jsonQuote encodes s as a JSON string without HTML escaping.
func jsonQuote(s string) string {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(s) // strings always encode
	return strings.TrimSuffix(b.String(), "\n")
}
