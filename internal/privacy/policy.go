package privacy

import (
	"crypto/sha256"
	"errors"
	"iter"
	"regexp"
	"regexp/syntax"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/crypto/blake2b"
)

const (
	// Every turn resends a conversation's history, so the cache must hold the
	// active conversations of all users, or each request rescans them in full.
	// Two generations bound it to 2×cacheEntries texts and 2×cacheMatches
	// spans; it stores offsets and kinds, never plaintext. Tool JSON shares
	// this same budget with ordinary text instead of adding another cache.
	cacheEntries = 65536
	cacheMatches = 262144
	// Shards split the lock and the budget alike, so one text with more than
	// shardMatches spans is not cached.
	cacheShards  = 16
	shardEntries = cacheEntries / cacheShards
	shardMatches = cacheMatches / cacheShards
)

var errTooManyMatches = errors.New("privacy text has too many sensitive spans")

/**
 * @brief 命中拦截策略，禁止发送本次请求。错误不携带敏感内容。
 */
var ErrBlocked = errors.New("request blocked by privacy policy")

/**
 * @brief 拒绝外发时只携带策略中已校验的类型，不保留命中值。
 */
type BlockedError struct {
	kinds []string ///< 触发拦截的类型，按首次命中顺序去重。
}

/**
 * @brief 生成可直接展示给客户端和管理员的拦截原因。
 * @return 通用拦截消息和类型标识。
 */
func (e *BlockedError) Error() string {
	return ErrBlocked.Error() + ": " + strings.Join(e.kinds, ", ")
}

/**
 * @brief 允许调用方用 errors.Is 判断策略拒绝。
 * @return 统一的拦截错误 ErrBlocked。
 */
func (e *BlockedError) Unwrap() error { return ErrBlocked }

/**
 * @brief 为已编译策略分配进程内版本，字典无需持有旧策略及其缓存。
 */
var policyVersion atomic.Uint64

/**
 * @brief 已编译的不可变脱敏配置，检测缓存仅供创建它的策略使用。
 */
type Policy struct {
	version uint64 ///< 区分策略热更新前后的自定义规则命中。
	config  Config
	rules   []detector
	words   []wordMatcher
	cache   *matchCache ///< 同一策略版本的各令牌共用检测结果，不含调用方字典。
}

/**
 * @brief 校验并编译脱敏配置。
 * @param config 脱敏配置，策略保存独立副本。
 * @return 已编译策略，校验失败为 nil。
 * @return 配置无效时返回错误。
 */
func NewPolicy(config Config) (*Policy, error) {
	c := config.clone()
	if err := c.validate(); err != nil {
		return nil, err
	}
	p := &Policy{version: policyVersion.Add(1), config: c, cache: &matchCache{}}
	for _, r := range builtinRules {
		if c.covers(r.category) {
			p.rules = append(p.rules, r)
		}
	}
	for _, r := range c.Rules {
		re, _ := compileRule(r) // validate compiled it already
		p.rules = append(p.rules, detector{kind: r.Kind, category: "custom", re: re, gate: newGate(re)})
	}
	for _, word := range c.Words {
		p.words = append(p.words, newWordMatcher(word, c.WordsAnyCase))
	}
	return p, nil
}

// Enabled reports whether the policy masks new sensitive values. Restoration
// of a scope's existing placeholders works either way.
func (p *Policy) Enabled() bool { return p != nil && p.config.Enabled }

/**
 * @brief 覆盖当前令牌的脱敏开关，复用全局快照的规则和检测缓存。
 * @param enabled 令牌指定的开关。
 * @return 仅开关不同的策略，不修改全局配置。
 */
func (p Policy) WithEnabled(enabled bool) *Policy {
	p.config.Enabled = enabled
	return &p
}

/**
 * @brief 按检测顺序收集首次触发拦截的类型。
 * @param blocked 本次扫描已收集的类型。
 * @param kind 已排除允许名单和占位符的命中类型。
 * @return 仅包含策略指定类型的去重列表。
 */
func (p *Policy) appendBlockedKind(blocked []string, kind string) []string {
	if slices.Contains(p.config.BlockKinds, kind) && !slices.Contains(blocked, kind) {
		return append(blocked, kind)
	}
	return blocked
}

func (p *Policy) allowed(value string) bool {
	for _, allowed := range p.config.Allow {
		if strings.EqualFold(value, allowed) {
			return true
		}
	}
	return false
}

/**
 * @brief 复用会话历史中相同文本的规则和词表命中，包括短消息与工具参数。
 * @param text 解码后的文本或待检查的工具 JSON。
 * @return 只读候选位置，不含调用方已知值。追加或排序前必须复制。
 * @return 命中超限时返回 errTooManyMatches。
 */
func (p *Policy) find(text string) ([]match, error) {
	key := p.cacheKey(text)
	if found, ok := p.cache.get(key); ok {
		return found.text, nil
	}
	found, err := p.scan(text, nil)
	if err == nil {
		p.cache.put(key, cachedMatches{text: found})
	}
	return found, err
}

/**
 * @brief 短文本直接搜索，长文本复用三字节片段索引。
 */
const minIndexedBytes = 128

/**
 * @brief 同一段文本的所有检测规则共用大小写视图和三字节片段索引。
 */
type scanText struct {
	text        string       ///< 原文。
	lower       string       ///< 等长的 ASCII 小写文本。
	unusualFold bool         ///< 包含可折叠为 s 或 k 的非 ASCII 字符。
	triples     [1024]uint32 ///< 长文本中出现过的三字节组合，每个字节只取低五位。
	overflow    bool         ///< 某条规则过滤前的匹配数超过 maxMatches，其后的文本未检查，不能外发。
}

/**
 * @brief 为长文本建立 4 KiB 的索引，避免每条规则都全文搜索多个不存在的字面量。
 * @param text 待扫描的原文。
 * @note 只初始化本次扫描的零值索引，不写入策略缓存。
 * @details ASCII 大小写字母的低五位相同。截断造成的碰撞只会多做一次字面量查找。
 */
func (src *scanText) init(text string) {
	src.text = text
	src.lower = asciiLower(text)
	src.unusualFold = strings.Contains(text, "\u017F") || strings.Contains(text, "\u212A")
	if len(text) >= minIndexedBytes {
		for i := 2; i < len(text); i++ {
			src.triples[pairIndex(text, i)] |= 1 << (text[i] & 31)
		}
	}
}

/**
 * @brief 将当前位置之前两个字节的低五位拼成行号。
 * @param text 待扫描的文本或字面量。
 * @param i 三字节片段的最后一个字节位置。
 * @return 三字节索引对应的行号。
 */
func pairIndex(text string, i int) int {
	return int(text[i-2]&31)<<5 | int(text[i-1]&31)
}

/**
 * @brief 排除存在缺失三字节片段的字面量，短字面量和短文本交给原查找处理。
 * @param lit 必须出现在候选区段中的字面量。
 * @return 所有片段均可能存在时为 true。
 */
func (src *scanText) mayContain(lit string) bool {
	if len(src.text) >= minIndexedBytes {
		for i := 2; i < len(lit); i++ {
			if src.triples[pairIndex(lit, i)]&(1<<(lit[i]&31)) == 0 {
				return false
			}
		}
	}
	return true
}

/**
 * @brief 共享大小写预处理后按策略顺序查找所有候选。
 * @param text 待扫描的解码文本。
 * @param record 预览记录来源的回调，生产扫描传 nil。
 * @return 检测候选，尚未合并会话已知值。
 * @return 命中数量或单条规则过滤前的匹配数超限时返回 errTooManyMatches。
 */
func (p *Policy) scan(text string, record func(matches []match, source string, index int)) ([]match, error) {
	var src scanText
	src.init(text)
	var found []match
	customIndex := 0
	for _, r := range p.rules {
		matches := r.find(&src)
		if record != nil {
			if r.category == "custom" {
				record(matches, "custom", customIndex)
			} else {
				record(matches, "builtin", -1)
			}
		}
		if r.category == "custom" {
			customIndex++
		}
		found = append(found, matches...)
		if src.overflow || len(found) > maxMatches {
			return nil, errTooManyMatches
		}
	}
	for index, w := range p.words {
		start := len(found)
		found = w.find(&src, p.config.WordsWhole, found)
		if record != nil {
			record(found[start:], "word", index)
		}
		if len(found) > maxMatches {
			return nil, errTooManyMatches
		}
	}
	return found, nil
}

// wordMatcher finds a configured word with the same leftmost, non-overlapping
// semantics as a quoted regular expression. A case-insensitive word is searched
// in the text's ASCII-lowercased copy when asciiFold allows it, and with its
// (?i) expression otherwise.
type wordMatcher struct {
	text string // ASCII-lowercased when fold
	fold bool
	re   *regexp.Regexp // nil for case-sensitive literals
}

func newWordMatcher(word string, anyCase bool) wordMatcher {
	if !anyCase {
		return wordMatcher{text: word}
	}
	re := regexp.MustCompile("(?i)" + regexp.QuoteMeta(word))
	if !asciiFold(word) {
		return wordMatcher{re: re} // e.g. é/É
	}
	return wordMatcher{text: asciiLower(word), fold: true, re: re}
}

/**
 * @brief 按词表配置查找互不重叠的值，非 ASCII 折叠继续使用完整正则语义。
 * @param src 原始文本和共享索引。
 * @param wholeOnly 是否仅接受完整单词。
 * @param out 在已有候选后追加本词命中。
 * @return 合并后的候选，最多超出上限一项供调用方拒绝请求。
 */
func (w wordMatcher) find(src *scanText, wholeOnly bool, out []match) []match {
	text := src.text
	add := func(a, b int) bool {
		if !wholeOnly || whole(text, a, b) {
			out = append(out, match{a, b, "WORD", "word", false})
		}
		return len(out) <= maxMatches
	}
	if w.re != nil && (!w.fold || src.unusualFold) {
		for offset := 0; ; {
			span := w.re.FindStringIndex(text[offset:])
			if span == nil || !add(offset+span[0], offset+span[1]) {
				return out
			}
			offset += span[1]
		}
	}
	if !src.mayContain(w.text) {
		return out
	}
	haystack := text
	if w.fold {
		haystack = src.lower
	}
	for offset := 0; ; {
		i := strings.Index(haystack[offset:], w.text)
		if i < 0 {
			return out
		}
		a := offset + i
		offset = a + len(w.text)
		if !add(a, offset) {
			return out
		}
	}
}

/**
 * @brief 判断词表或规则能否按等长 ASCII 小写文本定位。
 * @param s 需要忽略大小写的字面量。
 * @return 除 ſ 和 K 外无需特殊折叠，且不含能匹配非法 UTF-8 字节的替换字符时为真。
 */
func asciiFold(s string) bool {
	for _, r := range s {
		if r == utf8.RuneError {
			return false
		}
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if r >= utf8.RuneSelf || f >= utf8.RuneSelf && f != '\u017F' && f != '\u212A' {
				return false
			}
		}
	}
	return true
}

/**
 * @brief 仅折叠 ASCII 大写字母，使候选位置仍对应原文字节下标。
 * @param s 规则字面量或待扫描文本。
 * @return 等长的小写搜索文本，无大写字母时复用原文。
 */
func asciiLower(s string) string {
	i := 0
	for i < len(s) && (s[i] < 'A' || s[i] > 'Z') {
		i++
	}
	if i == len(s) {
		return s
	}
	b := []byte(s)
	for ; i < len(b); i++ {
		if c := b[i]; c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

/**
 * @brief 根据正则语法定位必含字面量，跳过不可能匹配的区段。
 */
type gate struct {
	lits       []literal   ///< 每次匹配至少包含其中一个字面量，空表示无法预筛。
	set        *literalSet ///< 一次扫描同时查找 lits，字面量较少或过短时为 nil。
	foldLits   []literal   ///< 含特殊折叠字符时，额外检查可出现在必含字面量中的字符。
	prefix     bool        ///< 规则以行首或一个边界字符开头，窗口保留左侧分隔符。
	separators *[256]bool  ///< 正则无法跨过的 ASCII 分隔符，仅在存在字面量时使用。
	lines      bool        ///< 同 detector.lines，换行也作为分隔符，反斜杠续行除外。
}

type literal struct {
	text string // ASCII-lowercased when fold
	fold bool
}

/**
 * @brief 改用 literalSet 的最少字面量个数，更少时逐个调用 strings.Index 更快。
 */
const minSetLiterals = 4

/**
 * @brief 一次扫描同时查找多个字面量，避免逐个搜索全文。
 */
type literalSet struct {
	starts     [1024]uint32  ///< 各字面量的前三个字节，格式同 scanText.triples。
	candidates [32][]literal ///< 按第三个字节的低五位分组的字面量。
}

/**
 * @brief 为一组字面量建立查找表。
 * @param lits 各至少三个字节的字面量。
 * @return 可并发使用的只读查找表。
 */
func newLiteralSet(lits []literal) *literalSet {
	s := new(literalSet)
	for _, l := range lits {
		third := l.text[2] & 31
		s.starts[pairIndex(l.text, 2)] |= 1 << third
		s.candidates[third] = append(s.candidates[third], l)
	}
	return s
}

/**
 * @brief 按起始位置升序遍历所有出现的字面量，结果可以重叠。
 * @param src 本次扫描的原文和共享索引。
 * @return 起始字节下标与对应的字面量。
 */
func (s *literalSet) all(src *scanText) iter.Seq2[int, literal] {
	return func(yield func(int, literal) bool) {
		text := src.lower
		triple := uint32(0)
		for i := range len(text) {
			triple = triple<<5 | uint32(text[i]&31)
			if s.starts[triple>>5&1023]&(1<<(triple&31)) == 0 || i < 2 {
				continue
			}
			for _, l := range s.candidates[triple&31] {
				haystack := text
				if !l.fold {
					haystack = src.text
				}
				if strings.HasPrefix(haystack[i-2:], l.text) && !yield(i-2, l) {
					return
				}
			}
		}
	}
}

/**
 * @brief 编译规则的必要匹配条件。
 * @param re 已编译的规则。
 * @return 预筛选条件，无法推导时保留全文匹配。
 */
func newGate(re *regexp.Regexp) gate {
	tree, err := syntax.Parse(re.String(), syntax.Perl) // as regexp.Compile does
	if err != nil {
		return gate{}
	}
	lits, ok := required(tree)
	if !ok {
		return gate{}
	}
	// A literal containing another is redundant: finding the shorter suffices.
	slices.SortFunc(lits, func(a, b literal) int { return len(a.text) - len(b.text) })
	var minimal []literal
	for _, l := range lits {
		if !slices.ContainsFunc(minimal, func(m literal) bool { return m.fold == l.fold && strings.Contains(l.text, m.text) }) {
			minimal = append(minimal, l)
		}
	}
	var separators [256]bool
	for c := range utf8.RuneSelf {
		separators[c] = !syntax.IsWordChar(rune(c))
	}
	// (?:^|[^…]) 仅检查左侧一个字符。保留该分隔符即可让原正则自行判定边界。
	var prefix bool
	if tree.Op == syntax.OpConcat && tree.Sub[0].Op == syntax.OpAlternate {
		left := tree.Sub[0].Sub
		if len(left) == 2 && left[0].Op == syntax.OpBeginText && left[1].Op == syntax.OpCharClass {
			prefix = true
			tree.Sub = tree.Sub[1:]
		}
	}
	excludeMatchedBytes(tree, &separators)
	foldLits := minimal
	if slices.ContainsFunc(minimal, func(l literal) bool { return l.fold && strings.Contains(l.text, "s") }) {
		foldLits = append(foldLits, literal{text: "\u017F"})
	}
	if slices.ContainsFunc(minimal, func(l literal) bool { return l.fold && strings.Contains(l.text, "k") }) {
		foldLits = append(foldLits, literal{text: "\u212A"})
	}
	g := gate{lits: minimal, foldLits: foldLits, separators: &separators, prefix: prefix}
	if len(minimal) >= minSetLiterals && len(minimal[0].text) >= 3 {
		g.set = newLiteralSet(minimal)
	}
	return g
}

/**
 * @brief 推导每次正则命中必然包含的字节串集合。
 * @param re 已解析的正则语法节点。
 * @return 每次命中至少出现其中一个字面量，无法推导时返回 nil。
 * @return 能否安全地按这些字节串预筛。
 */
func required(re *syntax.Regexp) ([]literal, bool) {
	switch re.Op {
	case syntax.OpLiteral:
		// Go 正则也用 U+FFFD 匹配非法 UTF-8 的单个字节。
		if slices.Contains(re.Rune, utf8.RuneError) {
			return nil, false
		}
		text, fold := string(re.Rune), re.Flags&syntax.FoldCase != 0
		if fold {
			if !asciiFold(text) {
				return nil, false
			}
			text = asciiLower(text)
		}
		return []literal{{text, fold}}, true
	case syntax.OpCapture, syntax.OpPlus:
		return required(re.Sub[0])
	case syntax.OpRepeat:
		if re.Min > 0 {
			return required(re.Sub[0])
		}
	case syntax.OpConcat:
		var best []literal
		for _, sub := range re.Sub {
			if lits, ok := required(sub); ok && (best == nil || stronger(lits, best)) {
				best = lits
			}
		}
		return best, best != nil
	case syntax.OpAlternate:
		var all []literal
		for _, sub := range re.Sub {
			lits, ok := required(sub)
			if !ok {
				return nil, false
			}
			all = append(all, lits...)
		}
		return all, true
	}
	return nil, false
}

// stronger prefers the set whose shortest literal is longer, then the smaller set.
func stronger(a, b []literal) bool {
	shortest := func(lits []literal) int {
		n := len(lits[0].text)
		for _, l := range lits[1:] {
			n = min(n, len(l.text))
		}
		return n
	}
	if sa, sb := shortest(a), shortest(b); sa != sb {
		return sa > sb
	}
	return len(a) < len(b)
}

/**
 * @brief 排除正则可消费的字符和会改变锚点语义的边界。
 * @param re 当前正则语法节点。
 * @param separators 初始仅含 ASCII 非单词字符，递归移除不安全的切分点。
 * @details 非单词字符与文本边界对词边界断言等价。行锚点只能在换行处切分，全文锚点不能切分。
 */
func excludeMatchedBytes(re *syntax.Regexp, separators *[256]bool) {
	switch re.Op {
	case syntax.OpAnyChar, syntax.OpBeginText, syntax.OpEndText:
		clear(separators[:])
	case syntax.OpAnyCharNotNL, syntax.OpBeginLine, syntax.OpEndLine:
		newline := separators['\n']
		clear(separators[:])
		separators['\n'] = newline
	case syntax.OpLiteral:
		for _, r := range re.Rune {
			if r < utf8.RuneSelf {
				separators[r] = false
			}
		}
	case syntax.OpCharClass:
		for i := 0; i < len(re.Rune) && re.Rune[i] < utf8.RuneSelf; i += 2 {
			clear(separators[re.Rune[i]:min(re.Rune[i+1]+1, utf8.RuneSelf)])
		}
	}
	for _, sub := range re.Sub {
		excludeMatchedBytes(sub, separators)
	}
}

/**
 * @brief 判断匹配能否跨过指定字节。
 * @param text 待扫描的原文。
 * @param i 字节下标。
 * @return 该字节可作为窗口边界时为 true。
 */
func (g gate) separates(text string, i int) bool {
	return g.separators[text[i]] || g.lines && text[i] == '\n' && !strings.HasSuffix(strings.TrimSuffix(text[:i], "\r"), `\`)
}

/**
 * @brief 仅搜索包含必要字面量的完整区段，按原文顺序合并重叠窗口。
 * @param src 本次扫描的原文和共享索引。
 * @return 原文中的候选字节范围，空表示不可能匹配。
 */
func (g gate) windows(src *scanText) [][2]int {
	text := src.text
	if g.lits == nil {
		return [][2]int{{0, len(text)}}
	}
	lits := g.lits
	if src.unusualFold {
		lits = g.foldLits
	}
	var windows [][2]int
	// 展开字面量所在的窗口，已占满全文或窗口过多时返回 false。
	add := func(i int, l literal) bool {
		start, end := i, i+len(l.text)
		for start > 0 && !g.separates(text, start-1) {
			start--
		}
		for end < len(text) && !g.separates(text, end) {
			end++
		}
		if g.prefix && start > 0 {
			start--
		}
		windows = append(windows, [2]int{start, end})
		return (start > 0 || end < len(text)) && len(windows) <= maxMatches
	}
	possible := 0
	if g.set != nil && !src.unusualFold {
		for _, l := range lits {
			if src.mayContain(l.text) {
				possible++
			}
		}
	}
	if possible >= minSetLiterals {
		for i, l := range g.set.all(src) {
			if n := len(windows); n > 0 && i < windows[n-1][1] {
				continue
			}
			if !add(i, l) {
				return [][2]int{{0, len(text)}}
			}
		}
		lits = nil
	}
	for _, l := range lits {
		if !src.mayContain(l.text) {
			continue
		}
		haystack := text
		if l.fold {
			haystack = src.lower
		}
		for from := 0; from < len(text); {
			i := strings.Index(haystack[from:], l.text)
			if i < 0 {
				break
			}
			if !add(from+i, l) {
				return [][2]int{{0, len(text)}}
			}
			from = windows[len(windows)-1][1] + 1
		}
	}
	slices.SortFunc(windows, func(a, b [2]int) int { return a[0] - b[0] })
	merged := windows[:0]
	for _, w := range windows {
		if n := len(merged); n > 0 && w[0] <= merged[n-1][1]+1 {
			merged[n-1][1] = max(merged[n-1][1], w[1])
			continue
		}
		merged = append(merged, w)
	}
	return merged
}

/**
 * @brief 让每轮重发的会话历史跳过检测。
 * @details 并发请求的每段文本都要查缓存，单锁会使它们串行；按摘要分片同时拆分锁与容量。
 */
type matchCache struct {
	shards [cacheShards]cacheShard ///< 按摘要首字节分配的分片。
}

/**
 * @brief 缓存的一个分片，轮换两代保留近期文本，不做逐条淘汰记账。
 */
type cacheShard struct {
	mu                sync.Mutex
	current, previous map[cacheKey]cachedMatches ///< 当前代与上一代，命中上一代时提升到当前代。
	size              int                        ///< 当前代的命中总数。
}

/**
 * @brief 影响策略匹配的正文摘要、日期和解析方式。
 */
type cacheKey struct {
	hash        [32]byte ///< 正文的 256 位摘要。
	birthdayDay int64    ///< 允许识别的最后一个 UTC 日期的起始秒数，未启用时为零。
	json        bool     ///< 工具 JSON 还需合并解码值和键名命中。
}

/**
 * @brief 为进程内检测缓存计算摘要，避免无 SHA 扩展的 x86 主机反复做软件 SHA-256。
 * @param data 本次扫描的正文或文本。
 * @return 256 位摘要，仅供内存去重，不用于占位符或调用方身份。
 */
func cacheDigest(data []byte) [32]byte {
	if runtime.GOARCH == "amd64" {
		return blake2b.Sum256(data)
	}
	return sha256.Sum256(data)
}

/**
 * @brief 为文本与工具 JSON 生成共享的缓存键，年龄条件变化后重新检测。
 * @param text 待扫描文本。
 * @return 默认按普通文本处理的缓存键。
 * @details 摘要只读文本内存，不先复制成字节切片：每段文本都要计算摘要，复制会成倍增加分配。
 */
func (p *Policy) cacheKey(text string) cacheKey {
	return cacheKey{hash: cacheDigest(unsafe.Slice(unsafe.StringData(text), len(text))), birthdayDay: p.birthdayDay()}
}

/**
 * @brief 使正文和文本检测结果在生日年龄条件变化时一同失效。
 * @return 可识别的最后一个 UTC 日期的起始秒数，未启用时为零。
 */
func (p *Policy) birthdayDay() int64 {
	if p.config.covers("birthday") {
		return birthdayCutoff().Add(-time.Nanosecond).Truncate(24 * time.Hour).Unix()
	}
	return 0
}

type cachedMatches struct {
	text []match
	json []jsonMatch
}

/**
 * @brief 查找摘要对应的检测结果。
 * @param key 正文摘要与检测条件。
 * @return 只读的缓存结果。
 * @return 未命中时为 false。
 * @note 并发安全；命中上一代时提升到当前代。
 */
func (c *matchCache) get(key cacheKey) (cachedMatches, bool) {
	return c.shard(key).get(key)
}

/**
 * @brief 保存检测结果，超过单个分片命中容量的结果不缓存。
 * @param key 正文摘要与检测条件。
 * @param found 只读检测结果，调用方之后不得修改。
 * @note 并发安全；分片满时整代轮换。
 */
func (c *matchCache) put(key cacheKey, found cachedMatches) {
	c.shard(key).put(key, found)
}

/**
 * @brief 按摘要选择分片，摘要已均匀分布。
 * @param key 正文摘要与检测条件。
 * @return 负责该摘要的分片。
 */
func (c *matchCache) shard(key cacheKey) *cacheShard {
	return &c.shards[int(key.hash[0])%cacheShards]
}

func (c *cacheShard) get(key cacheKey) (cachedMatches, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if found, ok := c.current[key]; ok {
		return found, true
	}
	found, ok := c.previous[key]
	if ok {
		c.addLocked(key, found)
	}
	return found, ok
}

func (c *cacheShard) put(key cacheKey, found cachedMatches) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addLocked(key, found)
}

func (c *cacheShard) addLocked(key cacheKey, found cachedMatches) {
	size := len(found.text) + len(found.json)
	if size > shardMatches {
		return
	}
	old, exists := c.current[key]
	previousSize := len(old.text) + len(old.json)
	if c.current == nil || !exists && len(c.current) >= shardEntries || c.size-previousSize+size > shardMatches {
		c.previous, c.current, c.size = c.current, make(map[cacheKey]cachedMatches), 0
		previousSize = 0
	}
	c.current[key] = found
	c.size += size - previousSize
}
