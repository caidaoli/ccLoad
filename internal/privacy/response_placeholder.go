package privacy

import (
	"iter"
	"strings"
)

/**
 * @brief 限制流式通道为括号内空格保留的前缀长度。
 */
const maxResponsePlaceholderSpaces = 8

/**
 * @brief 在响应文本中定位完整占位符或需要等待下一帧的前缀。
 * @param text 解码后的通道文本。
 * @param previous 紧邻 text 的前一个字节，通道起点为零，用于裸标记的单词边界。
 * @param final 通道已结束，不再等待后续字节。
 * @return 标记起点，未找到时为 -1。
 * @return 标记终点（不含）；待续写时为文本长度。
 * @return 是否需要续写才能判定匹配。
 */
func FindResponsePlaceholder(text string, previous byte, final bool) (int, int, bool) {
	for i := 0; i < len(text); {
		start := i
		prev := previous
		if i > 0 {
			prev = text[i-1]
		}
		var close string
		switch text[i] {
		case '%':
			const open = "%7B%7B"
			n := min(len(open), len(text)-i)
			if !strings.EqualFold(text[i:i+n], open[:n]) {
				i++
				continue
			}
			i += n
			close = "%7D%7D"
		case '{':
			i++
			close = "}"
			if i < len(text) && text[i] == '{' {
				i++
				close = "}}"
			}
			i += responsePadding(text[i:])
		case 'C', 'c':
			if responseWordByte(prev) {
				i++
				continue
			}
		default:
			i++
			continue
		}
		const prefix = "CCLOAD_"
		n := min(len(prefix), len(text)-i)
		if !strings.EqualFold(text[i:i+n], prefix[:n]) {
			// An unrelated opening brace may precede another token.
			i = start + 1
			continue
		}
		i += n
		kind := i
		for i < len(text) && responseWordByte(text[i]) {
			i++
		}
		word := text[kind:i]
		atStreamEdge := i == len(text) && !final
		if len(word) == 0 {
			if atStreamEdge {
				return start, i, true
			}
			continue
		}
		if !asciiLetter(word[0]) {
			continue
		}
		// Before the kind is full, even a trailing underscore can still
		// belong to its name. Beyond it only a valid digest can continue.
		if atStreamEdge && len(word) <= 24 {
			return start, i, true
		}
		separator := strings.LastIndexByte(word, '_')
		if separator < 1 || separator > 24 {
			continue
		}
		digest := word[separator+1:]
		if len(digest) > 16 || strings.Trim(digest, "0123456789abcdefABCDEF") != "" {
			continue
		}
		if atStreamEdge {
			return start, i, true
		}
		if len(digest) != 16 {
			continue
		}
		if close == "" {
			return start, i, false
		}
		end := i
		if close[0] == '}' {
			end += responsePadding(text[end:])
		}
		n = min(len(close), len(text)-end)
		if strings.EqualFold(text[end:end+n], close[:n]) {
			if n == len(close) {
				return start, end + n, false
			}
			if !final {
				return start, len(text), true
			}
		}
	}
	return -1, -1, false
}

/**
 * @brief 读取括号内允许随标记一起还原的 ASCII 空格。
 * @param text 从空格区开始的剩余文本。
 * @return 消费的空格字节数。
 */
func responsePadding(text string) int {
	n := 0
	for n < min(len(text), maxResponsePlaceholderSpaces) && text[n] == ' ' {
		n++
	}
	return n
}

/**
 * @brief 判断类型首字节允许的 ASCII 字母。
 * @param c 待检查的字节。
 * @return 是否为 ASCII 字母。
 */
func asciiLetter(c byte) bool { return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' }

/**
 * @brief 判断裸占位符两侧的 ASCII 标识符边界。
 * @param c 待检查的字节。
 * @return 是否为字母、数字或下划线。
 */
func responseWordByte(c byte) bool { return asciiLetter(c) || c >= '0' && c <= '9' || c == '_' }

/**
 * @brief 遍历完整字段中的响应占位符并记录未匹配的旧格式标记。
 * @param text 完整字段。
 * @param syntaxOnly 是否仅重建内层 JSON 语法，跳过 URL 形式并留待可见字段还原时统计。
 * @return 逐个产生标记的起止字节位置。
 */
func (s *Session) responsePlaceholders(text string, syntaxOnly bool) iter.Seq2[int, int] {
	return func(yield func(int, int) bool) {
		start, previous := 0, byte(0)
		for start < len(text) {
			a, b, _ := FindResponsePlaceholder(text[start:], previous, true)
			if a < 0 {
				break
			}
			if !syntaxOnly {
				s.ObserveUnrecognizedPrefixes(text[start : start+a])
			}
			if (!syntaxOnly || text[start+a] != '%') && !yield(start+a, start+b) {
				return
			}
			start += b
			previous = text[start-1]
		}
		if !syntaxOnly {
			s.ObserveUnrecognizedPrefixes(text[start:])
		}
	}
}
