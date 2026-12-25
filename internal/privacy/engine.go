package privacy

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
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
 * @brief 出站占位符正文及可识别的 URL 编码左括号。
 */
const (
	placeholderBodyPattern = `CCLOAD_[A-Z][A-Z0-9_]{0,23}_[a-f0-9]{16}` ///< 出站占位符的类型与摘要。
	encodedPlaceholderOpen = `%7[Bb]%7[Bb]`                             ///< URL 编码的左花括号。
)

/**
 * @brief 请求原占位符和响应可还原标记的匹配范围。
 */
var (
	placeholderPattern       = regexp.MustCompile(`\{\{` + placeholderBodyPattern + `\}\}`)
	encodedPlaceholderPrefix = regexp.MustCompile(encodedPlaceholderOpen + `CCLOAD_`)
	responseMarker           = regexp.MustCompile(`(?i:CCLOAD_)`)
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
	aliases                            []string      ///< 并发请求按其他类型为同一原值发出的占位符，随本条目淘汰，受 Engine.mu 保护。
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

/**
 * @brief 用持久化密钥创建引擎，使同一调用方的同一原值在重启后仍得到相同占位符
 * @param hexKey 32 字节密钥的十六进制
 * @return 还原字典为空的引擎，失败时为 nil
 * @return 密钥不是 32 字节十六进制时返回错误，错误不含密钥内容
 */
func NewEngineWithKey(hexKey string) (*Engine, error) {
	key, err := hex.DecodeString(hexKey)
	if err != nil || len(key) != sha256.Size {
		return nil, errors.New("placeholder key must be 32 hex-encoded bytes")
	}
	e := NewEngine()
	copy(e.key[:], key)
	return e, nil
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

/**
 * @brief 将一次请求的策略和已检查正文限定在调用方的字典作用域内。
 */
type Session struct {
	engine *Engine
	scope  [32]byte
	policy *Policy

	indexOnce sync.Once
	mu        sync.RWMutex
	known     knownIndex
	checked   map[checkedJSON]struct{} ///< 本轮无需改写的正文和消息项摘要，受 mu 保护。

	sent map[string]string // placeholder → category sent upstream, guarded by mu

	observedRequest *Session            ///< 输出观测会话关联的请求，外发集合可能在观测会话创建后才填入。
	restored        atomic.Uint64       ///< 成功还原的出现次数。
	unrestored      map[string]struct{} ///< 已确认来源但未还原的规范占位符，受 mu 保护。
	unknownToken    atomic.Bool         ///< 本次响应中是否出现来源不明的完整占位符。
	partialPrefix   atomic.Bool         ///< 本次响应中是否出现未构成完整占位符的前缀。
	masking         atomic.Int64        // nanoseconds spent in MaskText and MaskJSON
	decisionTime    atomic.Int64        ///< 本次业务请求下判档扫描的总耗时。
	parent          *Session            ///< 判档会话对应的业务会话。
	pending         map[valueKey]*entry ///< 当前扫描尚未发布的映射，受 Engine.mu 保护。
	pendingBytes    int                 ///< 暂存值和占位符总字节数。
}

// Session returns a request session. policy must not be nil; it stays fixed
// for the request's retries and protocol conversions.
func (e *Engine) Session(scope string, policy *Policy) *Session {
	return &Session{engine: e, scope: sha256.Sum256([]byte(scope)), policy: policy}
}

/**
 * @brief 为可能被策略拦截的请求暂存新映射，直到全部外发检查通过。
 * @param scope 调用方身份。
 * @param policy 请求策略快照。
 * @return 贯穿入口扫描和最终外发检查的会话。
 * @note 有拦截规则时，调用方须在外发前调用 CommitMappings。
 */
func (e *Engine) RequestSession(scope string, policy *Policy) *Session {
	s := e.Session(scope, policy)
	if policy.Enabled() && len(policy.config.BlockKinds) != 0 {
		s.pending = make(map[valueKey]*entry)
	}
	return s
}

/**
 * @brief 每次自动判档独立计时，继承已遮蔽的入口内容，隔离判档规则新引入的原值。
 * @return 判档会话；没有业务会话时返回 nil。
 * @note 业务和判档可并发进行，外发计数和总耗时归入同一个请求。
 */
func (s *Session) DecisionSession() *Session {
	if s == nil {
		return nil
	}
	child := &Session{engine: s.engine, scope: s.scope, policy: s.policy, parent: s}
	if s.pending != nil {
		s.engine.mu.Lock()
		child.pending = maps.Clone(s.pending)
		child.pendingBytes = s.pendingBytes
		s.engine.mu.Unlock()
		for _, item := range child.pending {
			child.index(item)
		}
	}
	return child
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
	return s.maskText(text, "")
}

/**
 * @brief 统计本次请求所有扫描，包括自动判档。
 * @return 总扫描耗时。
 */
func (s *Session) MaskDuration() time.Duration {
	return s.BusinessMaskDuration() + time.Duration(s.decisionTime.Load())
}

/**
 * @brief 获取当前会话自身的扫描时间，排除子会话。
 * @return 供本次业务尝试分摊的扫描耗时。
 */
func (s *Session) BusinessMaskDuration() time.Duration { return time.Duration(s.masking.Load()) }

/**
 * @brief 累计扫描耗时，同一时钟刻度内完成的扫描仍计为已执行
 * @param start 扫描开始时刻
 * @note 并发安全；每次扫描至少计一纳秒，零值保留给尚未扫描的会话
 */
func (s *Session) addMaskTime(start time.Time) {
	// 统计层以零值识别未扫描；粗粒度时钟不应让已完成扫描消失。
	elapsed := int64(max(time.Since(start), time.Nanosecond))
	s.masking.Add(elapsed)
	if s.parent != nil {
		s.parent.decisionTime.Add(elapsed)
	}
}

/**
 * @brief 对普通文本和工具密钥字段应用拦截及替换规则。
 * @param text 明文。
 * @param field 工具字段名，用于遮蔽密钥字段的整个值和排除业务编号；普通文本为空。
 * @return 遮蔽后文本，出错时为空。
 * @return 命中拦截类型返回可匹配 ErrBlocked 的 BlockedError，检测或字典容量超限返回对应错误。
 */
func (s *Session) maskText(text, field string) (string, error) {
	if len(text) > maxTextBytes {
		return "", errors.New("privacy text exceeds 64 MiB")
	}
	found := s.policy.fieldSecrets(field, text)
	if len(found) == 1 && found[0].end-found[0].start == len(text) && len(s.policy.config.BlockKinds) == 0 {
		return s.apply(text, found)
	}
	detected, err := s.policy.find(text)
	if err != nil {
		return "", err
	}
	// A secret found on an earlier turn stays masked when later prose no
	// longer has the label that originally identified it.
	known := s.knownMatches(text)
	total := len(found) + len(detected) + len(known)
	if total > maxMatches {
		return "", errTooManyMatches
	}
	if total == 0 {
		return text, nil
	}
	found = slices.Grow(found, len(detected)+len(known))
	found = s.policy.withoutExcluded(append(append(found, detected...), known...), field, text)
	return s.apply(text, found)
}

/**
 * @brief 选择可替换的命中；用户规则与其他命中重叠时继续遮蔽超出的部分。
 * @param text 待遮蔽文本。
 * @param found 规则与已知值的候选命中。
 * @param onClip 命中裁剪时通知预览沿用原规则来源；可为 nil。
 * @return 按文本顺序排列的非重叠命中，无命中时为空。
 * @return 按首次命中顺序去重的拦截类型，包含被更大遮蔽范围覆盖的命中。
 * @note 就地重排 found。
 */
func (s *Session) selectMatches(text string, found []match, onClip func(original, clipped match)) ([]match, []string) {
	sort.SliceStable(found, func(i, j int) bool {
		if found[i].start != found[j].start {
			return found[i].start < found[j].start
		}
		return found[i].end > found[j].end
	})
	protected := placeholderPattern.FindAllStringIndex(text, -1)
	selected := make([]match, 0, len(found))
	var blocked []string
	end, p := 0, 0
	for _, m := range found {
		for p < len(protected) && protected[p][1] <= m.start {
			p++
		}
		if m.end <= m.start || p < len(protected) && protected[p][0] < m.end || s.policy.allowed(text[m.start:m.end]) {
			continue
		}
		blocked = s.policy.appendBlockedKind(blocked, m.kind)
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
	return selected, blocked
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

/**
 * @brief 在登记字典前执行拦截策略。
 * @param text 原始文本。
 * @param found 规则和已知值命中，会就地重排。
 * @return 遮蔽后文本，失败时为空。
 * @return 包含命中类型的 BlockedError 或字典容量错误。
 */
func (s *Session) apply(text string, found []match) (string, error) {
	selected, blocked := s.selectMatches(text, found, nil)
	if len(blocked) > 0 {
		return "", &BlockedError{kinds: blocked}
	}
	return s.replaceSelected(text, selected)
}

/**
 * @brief 将按顺序选定的值登记在当前作用域内并替换为占位符。
 * @param text 原始文本。
 * @param selected 不重叠的命中。
 * @return 遮蔽后文本，失败时为空。
 * @return 字典容量不足时返回 errCapacity。
 */
func (s *Session) replaceSelected(text string, selected []match) (string, error) {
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
		item := s.pending[key]
		if item == nil {
			item = held.values[key]
		}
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
		if held.values[key] == item {
			held.used = now
			item.used = now
			if item.category == "word" || item.category == "custom" {
				item.matchedVersion.Store(s.policy.version)
			}
		}
		out[key] = item.placeholder
		items = append(items, item)
	}
	if s.pending != nil {
		if len(s.pending)+len(added) > maxScopeItems || s.pendingBytes+size > maxHeldBytes {
			e.mu.Unlock()
			return nil, errCapacity
		}
		for _, item := range added {
			s.pending[valueKey{item.value, item.syntax, item.rawURL}] = item
		}
		s.pendingBytes += size
	} else if err := s.publish(held, added, size, now); err != nil {
		e.mu.Unlock()
		return nil, err
	}
	e.mu.Unlock()
	s.indexOnce.Do(s.buildIndex)
	s.learn(items)
	return out, nil
}

/**
 * @brief 外发检查全部通过后一次发布暂存映射，检查失败时随请求丢弃。
 * @param body 判档实际发送的正文；业务传 nil 以保留完整重放与增量请求中的映射。
 * @return 字典容量不足时返回 errCapacity，调用方必须停止外发。
 * @note nil 会话或没有暂存项时不做操作。并发请求只在发布时合并，不回滚其他请求。
 */
func (s *Session) CommitMappings(body []byte) error {
	if s == nil || s.pending == nil {
		return nil
	}
	var sent map[string]bool
	if body != nil {
		sent = make(map[string]bool)
		for _, span := range placeholderPattern.FindAllIndex(body, -1) {
			sent[string(body[span[0]:span[1]])] = true
		}
	}
	e := s.engine
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(s.pending) == 0 {
		return nil
	}
	now := e.now()
	held := e.scopes[s.scope]
	if held == nil {
		held = &scopeValues{key: s.scope, values: make(map[valueKey]*entry), placeholders: make(map[string]*entry)}
	}
	added := make([]*entry, 0, len(s.pending))
	aliases := make(map[string]*entry)
	size := 0
	for key, item := range s.pending {
		if sent != nil && !sent[item.placeholder] {
			continue
		}
		if current := held.values[key]; current != nil {
			// 并发请求可能按不同类型为同一原值生成了占位符，本请求正文已带上自己的那个，须一并可还原。
			current.used = now
			if current.placeholder != item.placeholder && held.placeholders[item.placeholder] == nil {
				aliases[item.placeholder] = current
				size += len(item.placeholder)
			}
			continue
		}
		added = append(added, item)
		size += len(item.value) + len(item.placeholder)
	}
	if err := s.publish(held, added, size, now); err != nil {
		return err
	}
	for placeholder, current := range aliases {
		current.aliases = append(current.aliases, placeholder)
		held.placeholders[placeholder] = current
	}
	clear(s.pending)
	s.pendingBytes = 0
	return nil
}

/**
 * @brief 检查整个批次的容量后再发布，不能部分登记。
 * @param held 当前调用方的字典。
 * @param added 已去重的新映射。
 * @param size 新增映射与并发别名的总字节数；别名不占条目数。
 * @param now 统一的登记时间。
 * @return 无法容纳整个批次时返回 errCapacity。
 * @note 调用者持有 Engine.mu。
 */
func (s *Session) publish(held *scopeValues, added []*entry, size int, now time.Time) error {
	e := s.engine
	if size != 0 {
		if err := e.makeRoom(held, len(added), size, now); err != nil {
			return err
		}
		for _, item := range added {
			item.used = now
			item.matchedVersion.Store(s.policy.version)
			held.values[valueKey{item.value, item.syntax, item.rawURL}] = item
			held.placeholders[item.placeholder] = item
		}
		e.entries += len(added)
		e.bytes += size
		e.scopes[s.scope] = held
	}
	held.used = now
	return nil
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
	for _, alias := range item.aliases {
		delete(held.placeholders, alias)
		e.bytes -= len(alias)
	}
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

/**
 * @brief 在当前调用方已知值中按前缀和长度查找候选。
 * @details 同一位置优先取最长值，命中后继续检查其内部起点，保留与其他规则重叠的候选。
 */
type knownIndex struct {
	starts [256]bool               ///< 有候选的首字节，跳过无关位置的词边界判断和字典查询。
	pairs  map[uint16][]knownGroup ///< 前两个字节相同的值按长度降序排列。
	single [256]*entry             ///< 只有一个字节的已知值。
	size   int                     ///< 本轮已登记的不同原值数量，只增不减。
}

type knownGroup struct {
	length int
	values map[string]*entry
}

/**
 * @brief 将新值加入本轮索引，已存在的值保留首次登记的类别。
 * @param item 非空的字典项。
 */
func (k *knownIndex) add(item *entry) {
	k.starts[item.value[0]] = true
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

/**
 * @brief 查找当前调用方已登记的原值，按当前文本重新判定边界。
 * @param text 待扫描文本。
 * @return 原文中的命中，超出上限时多返回一项供调用方拒绝外发。
 */
func (k *knownIndex) find(text string) []match {
	if k.size == 0 {
		return nil
	}
	var out []match
	for i := range text {
		if !k.starts[text[i]] {
			continue
		}
		previous, _ := utf8.DecodeLastRuneInString(text[:i])
		afterHan := text[i] < utf8.RuneSelf && previous >= utf8.RuneSelf && unicode.Is(unicode.Han, previous)
		if !wordRune(previous) || afterHan {
			if item := k.at(text, i, afterHan); item != nil {
				out = append(out, match{i, i + len(item.value), item.kind, item.category, item.rawURL})
				if len(out) > maxMatches {
					return out
				}
			}
		}
	}
	return out
}

/**
 * @brief 获取当前位置最长的可遮蔽已知值，且继续校验手机号、身份证和银行卡的当前语境。
 * @param text 待扫描文本。
 * @param i 候选值首字节，左侧为普通分隔符或汉字。
 * @param afterHan 左侧为汉字时仅接受强 ASCII 凭据。
 * @return 合法的字典项，无匹配时为 nil。
 */
func (k *knownIndex) at(text string, i int, afterHan bool) *entry {
	accept := func(item *entry) bool {
		end := i + len(item.value)
		next, _ := utf8.DecodeRuneInString(text[end:])
		beforeWord := wordRune(next)
		if beforeWord && !unicode.Is(unicode.Han, next) || (afterHan || beforeWord) && !item.allowsHanBoundary() {
			return false
		}
		return item.category != "personal" || personalNumberAt(item.kind, text, i, end)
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

/**
 * @brief 判断已登记的凭据是否可与汉字相邻；词表和个人信息沿用 Unicode 词边界。
 * @return 8 字节以上、同时含英文字母和数字或标点的紧凑 ASCII 原值返回 true。
 */
func (item *entry) allowsHanBoundary() bool {
	if item.category != "" || item.rawURL || len(item.value) < 8 {
		return false
	}
	var hasLetter, hasOther bool
	for i := range len(item.value) {
		c := item.value[i]
		if c <= ' ' || c >= 0x7f {
			return false
		}
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' {
			hasLetter = true
		} else {
			hasOther = true
		}
	}
	return hasLetter && hasOther
}

/**
 * @brief 匹配由 `_-.` 连接的纯小写词组，如 application_password，这类值常与变量名或库名同形
 */
var lowercasePhrase = regexp.MustCompile(`^[a-z]+(?:[_.-][a-z]+)+$`)

/**
 * @brief 判断原值脱离标签后是否仍可认定为同一凭据，而非恰好同形的普通词。
 * @return 个人信息、词表和自定义规则恒为 true；凭据短于 6 字节、短于 16 字节且仅由字母和
 *         `_-.` 组成，或为任意长度的小写词组时返回 false。
 * @details 示例连接串的密码常是普通单词，全局替换会改写无关历史正文并使上游 prompt cache 失效。
 */
func (item *entry) distinctive() bool {
	if item.category != "" {
		return true
	}
	if lowercasePhrase.MatchString(item.value) {
		return false
	}
	return len(item.value) >= 16 || len(item.value) >= 6 && strings.ContainsFunc(item.value, func(r rune) bool {
		return !unicode.IsLetter(r) && r != '_' && r != '-' && r != '.'
	})
}

func (s *Session) knownMatches(text string) []match {
	s.indexOnce.Do(s.buildIndex)
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.known.find(text)
}

/**
 * @brief 首次需要查找已知值时载入调用方字典快照。
 */
func (s *Session) buildIndex() {
	s.learn(s.engine.snapshot(s.scope))
}

/**
 * @brief 将历史快照或新识别的值合入本轮只增不减的索引。
 * @param items 已登记或暂存的映射。
 * @note 与已检查正文的索引版本读取共用会话锁。
 */
func (s *Session) learn(items []*entry) {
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
 *          无辨识度的凭据不进入索引，只在标签或连接串等上下文命中处遮蔽。
 */
func (s *Session) index(item *entry) {
	if item.syntax || !item.distinctive() || !s.policy.config.covers(item.category) || s.policy.allowed(item.value) {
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

/**
 * @brief 为本次响应单独统计还原结果，不计入内部历史还原。
 * @return 共用当前调用方字典和本轮外发记录的观测会话。
 */
func (s *Session) ObserveRestoration() *Session {
	return &Session{engine: s.engine, scope: s.scope, policy: s.policy, observedRequest: s}
}

/**
 * @brief 统计当前响应中能确认来源的还原失败。
 * @return 未能还原的不同占位符数，同一标记的多个流式事件只计一次。
 */
func (s *Session) UnrestoredTokens() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return uint64(len(s.unrestored))
}

/**
 * @brief 检查本次响应是否含有无法确认来源的标记。
 * @return 发现未知占位符或残缺前缀时为 true。
 */
func (s *Session) HasUnrecognizedMarkers() bool {
	return s.HasUnknownPlaceholders() || s.HasIncompletePrefixes()
}

/**
 * @brief 检查本次响应是否含有格式完整但来源不明的占位符。
 * @return 映射已失效、模型抄错摘要或引用示例占位符时为 true。
 */
func (s *Session) HasUnknownPlaceholders() bool { return s.unknownToken.Load() }

/**
 * @brief 检查本次响应是否含有未构成完整占位符的前缀。
 * @return 正文只提到标记前缀或占位符残缺时为 true。
 */
func (s *Session) HasIncompletePrefixes() bool { return s.partialPrefix.Load() }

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
	if s.parent != nil {
		return s.parent.CountSent(body)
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
 * @brief 记录因跨越 Gemini 签名边界而必须原样保留的标记。
 * @param token 已识别的完整占位符，可能来自上游保存的历史。
 * @note 仅核实本调用方的映射，不续期、不返回原值。
 */
func (s *Session) ObserveUnrestoredPlaceholder(token string) {
	key := canonicalPlaceholder(token)
	e := s.engine
	e.mu.Lock()
	held := e.scopes[s.scope]
	known := held != nil && held.livePlaceholder(key, e.now()) != nil
	e.mu.Unlock()
	s.recordUnrestored(key, known)
}

/**
 * @brief 仅将字典已确认或本轮实际发出过的映射计为还原失败。
 * @param key 规范化后的完整占位符。
 * @param known 当前调用方字典中是否存在有效映射。
 * @note 未知文本可能来自源码示例，不保存其内容。
 */
func (s *Session) recordUnrestored(key string, known bool) {
	request := s.observedRequest
	if request == nil {
		return
	}
	if !known {
		request.mu.RLock()
		_, known = request.sent[key]
		request.mu.RUnlock()
	}
	if !known {
		s.unknownToken.Store(true)
		return
	}
	s.mu.Lock()
	if s.unrestored == nil {
		s.unrestored = make(map[string]struct{})
	}
	s.unrestored[key] = struct{}{}
	s.mu.Unlock()
}

/**
 * @brief 查询已识别的完整占位符，复用不可变字典原值
 * @param token 当前文本通道已识别的完整占位符，保留上游写法。
 * @return 原值，URL 编码占位符返回组件转义后的值；字典缺失或过期时返回 token
 * @return 是否命中
 * @note 刷新命中项的空闲时间，在输出观测会话中计数。
 */
func (s *Session) RestorePlaceholder(token string) (string, bool) {
	key := canonicalPlaceholder(token)
	e := s.engine
	e.mu.Lock()
	var item *entry
	if held := e.scopes[s.scope]; held != nil {
		item = held.resolvePlaceholder(key, e.now(), false)
	}
	e.mu.Unlock()
	if item == nil {
		s.recordUnrestored(key, false)
		return token, false
	}
	if s.observedRequest != nil {
		s.restored.Add(1)
	}
	return restorePlaceholderValue(token, item), true
}

/**
 * @brief 将已识别的完整占位符转换为字典键。
 * @param token 完整占位符。
 * @return 使用双花括号、大写类型和小写摘要的字典键。
 */
func canonicalPlaceholder(token string) string {
	var core string
	if token[0] == '%' {
		core = token[6 : len(token)-6]
	} else {
		core = strings.Trim(token, "{} ")
	}
	digest := len(core) - 16
	return "{{" + strings.ToUpper(core[:digest]) + strings.ToLower(core[digest:]) + "}}"
}

/**
 * @brief 将未构成完整占位符的前缀归入来源不明的标记。
 * @param text 已解码的文本片段。
 * @note 仅更新输出观测会话。
 */
func (s *Session) ObserveUnrecognizedPrefixes(text string) {
	if s.observedRequest == nil || s.partialPrefix.Load() {
		return
	}
	if strings.Contains(text, "{{CCLOAD_") || strings.Contains(text, "%7") && encodedPlaceholderPrefix.MatchString(text) {
		s.partialPrefix.Store(true)
	}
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
	last, visibleBytes := 0, 0
	for start, end := range s.responsePlaceholders(text, false) {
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
	if !responseMarker.MatchString(text) {
		return text
	}
	var spans [][2]int
	for a, b := range s.responsePlaceholders(text, syntaxOnly) {
		spans = append(spans, [2]int{a, b})
	}
	values := s.engine.resolve(s.scope, text, spans, syntaxOnly)
	if s.observedRequest != nil && !syntaxOnly {
		resolved := 0
		for _, span := range spans {
			token := text[span[0]:span[1]]
			if _, ok := values[token]; ok {
				resolved++
			} else {
				s.recordUnrestored(canonicalPlaceholder(token), false)
			}
		}
		s.restored.Add(uint64(resolved))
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
func (e *Engine) resolve(scope [32]byte, text string, spans [][2]int, syntaxOnly bool) map[string]*entry {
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
 * @brief 在已锁定的调用方字典中查找有效映射，统计时不续期。
 * @param token 规范化的占位符。
 * @param now 当前时间。
 * @return 有效映射，缺失或过期时为 nil。
 */
func (held *scopeValues) livePlaceholder(token string, now time.Time) *entry {
	item := held.placeholders[token]
	if item == nil || now.Sub(item.used) >= mappingTTL {
		return nil
	}
	return item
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
	item := held.livePlaceholder(token, now)
	if item == nil || syntaxOnly && !item.syntax {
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
		if item := held.livePlaceholder(string(placeholder), now); item != nil {
			out[string(placeholder)] = item.category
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
