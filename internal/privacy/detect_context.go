// Context rules are adapted from yetone/magpie at
// 2244b6b34409cbb11833157ba77c00d76411c30f (MIT). See LICENSE.magpie.

package privacy

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
)

/**
 * @brief 凭据名称与值之间的扫描范围，避免长文本中的每个名称都检查剩余全文。
 */
const (
	contextBefore   = 512                                                                                                ///< 名称之前最多检查的字节数。
	contextAfter    = 1024                                                                                               ///< 名称之后最多检查的字节数。
	contextHeaders  = 8 << 10                                                                                            ///< 鉴权头名称之后最多检查的字节数，容纳较长的 JWT 与多个 Cookie。
	contextTable    = 16 << 10                                                                                           ///< Markdown 表头之后最多检查的字节数。
	contextRows     = 64                                                                                                 ///< Markdown 表头之后最多检查的数据行数。
	bareChars       = `[!#$%&()*+,\-./0-9:;=?@A-Z\[\]^_a-z{}~]`                                                          ///< 无引号值的字符；不含空白、引号、反引号、竖线、尖括号和非 ASCII 字符。
	codeOpen        = `\\?["'` + "`" + `]`                                                                               ///< 代码中的引号，允许位于另一层字符串内。
	codeValue       = `([^\s"'` + "`" + `\\<>]{8,})` + codeOpen                                                          ///< 完整引号内的值。
	quotedArgument  = `(?:\\?"([^"\\\n]{6,})\\?"|\\?'([^'\\\n]{6,})\\?'|` + "`" + `([^` + "`" + `\\\n]{6,})` + "`" + `)` ///< 完整引号内的参数，可含空格和另一种引号；最短长度由 check 决定。
	codeAssign      = `(?:::?=|\|\|=|\?\??=|\+=|=>|[!=]==?|<-|\|\||\?\?|[:=])`                                           ///< 赋值、比较与默认值运算符。
	openingTags     = `(?:<[A-Za-z][^<>]{0,80}>\s*)`                                                                     ///< 值之前的 HTML 起始标签。
	commandArgument = `(?:[^\n|;&\\"'` + "`" + `]|(?:[ \t=]|-[A-Za-z])(?:"[^"\n]*"|'[^'\n]*')|\\\r?\n|\\[^n\n])*?[ \t]`  ///< 同一命令中的其他参数，允许反斜杠续行；引号外的命令分隔符和反引号表示命令结束。
	doubleBody      = `(?:([^"\\\n]{4,})\\?"|([^\s"\\]{4,}))`                                                            ///< 开双引号之后的参数，可含空格和单引号，缺少结束引号时到空白为止。
	singleBody      = `(?:([^'\\\n]{4,})\\?'|([^\s'\\]{4,}))`                                                            ///< 开单引号之后的参数，规则同 doubleBody。
	bareArgument    = `([^\s"'` + "`" + `\\;|&<>()]{4,})`                                                                ///< 无引号参数，到命令分隔符为止。
	shellChars      = `[!#$%*+,\-./0-9:=?@A-Z\[\]^_a-z{}~]`                                                              ///< bareChars 中无须引号或转义即可写在命令行的字符。
)

/**
 * @brief 可单独出现在值之前的凭据名称，小写。
 * @details 名称须位于字段名末尾，因此长名称以短名称结尾时只列短的；下划线开头的两项只匹配大写环境变量。
 */
var contextNames = append(strings.Split(passwordNames+"|密钥|密鑰|秘钥|秘鑰|私钥|私鑰|金钥|金鑰|令牌|秘密鍵|비밀키", "|"),
	"password", "passwd", "secret", "token", "credential", "authorization", "cookie", "_key", "_pass",
	"apikey", "api key", "api_key", "api-key", "accesskey", "access key", "access_key", "access-key",
	"secretkey", "secret key", "secret_key", "secret-key", "privatekey", "private key", "private_key", "private-key")

/**
 * @brief 一次扫描查找全部凭据名称，不区分 ASCII 大小写。
 */
var contextNameSet = func() *literalSet {
	var lits []literal
	for _, name := range contextNames {
		lits = append(lits, literal{text: asciiLower(name), fold: true})
	}
	return newLiteralSet(lits)
}()

/**
 * @brief 中日韩文本中的密码标签，值的要求低于密钥与令牌。
 */
const passwordNames = `密码|密碼|口令|パスワード|暗証番号|비밀번호|암호|비번`

/**
 * @brief curl -u 的用户名及冒号，用户名可以是邮箱，不含 URL 的斜杠。
 */
const curlUser = `[^\s:"'/]+:`

/**
 * @brief 短选项之后的密码参数，以及引号内同时含用户名和密码的 curl 参数。
 */
const (
	argumentValue = `(?:\\?"` + doubleBody + `|\\?'` + singleBody + `|` + bareArgument + `)`
	userArgument  = `\\?"` + curlUser + doubleBody + `|\\?'` + curlUser + singleBody
)

/**
 * @brief 命令行短选项携带的密码。mysql 系列的值必须紧跟 -p，分开写时后者是库名；
 *        mongo 也常作容器名，须先出现用户名选项，才不会与 docker run -p 的端口混淆。
 */
const commandSecret = `(?:^|[^A-Za-z0-9_.-])(?:(?:(?:mysql|mysqldump|mysqladmin|mariadb|mariadb-dump)\b` + commandArgument + `-p|` +
	`sshpass[ \t]+-p[ \t]*|` +
	`redis-cli\b` + commandArgument + `-a[ \t]+|` +
	`(?:mongosh|mongodump|mongorestore|mongo\b` + commandArgument + `(?:-u|--username)|(?:docker|podman|nerdctl)[ \t]+login)\b` + commandArgument + `-p[ \t]+)` + argumentValue + `|` +
	`curl\b` + commandArgument + `(?:-u[ \t]*|--(?:proxy-)?user(?:[ \t]+|=))(?:` + userArgument + `|` + curlUser + argumentValue + `))`

/**
 * @brief 名称与值的一种书写形式。
 */
type contextForm struct {
	next   string                                               ///< 名称及空白之后首字节的可能取值，用于跳过其余写法，空表示不限。
	before func(string) bool                                    ///< 名称之前的文本须满足的条件，nil 表示不限。
	name   *regexp.Regexp                                       ///< 名称自身须符合的写法，nil 表示不限。
	after  *regexp.Regexp                                       ///< 从名称末尾开始匹配，首个参与匹配的捕获组是值。
	check  func(password bool, value string, after string) bool ///< 判断值是否为凭据，after 是值之后的文本。
}

/**
 * @brief 变量名之前的环境变量命令，只匹配变量名所在的行，避免对正文逐处回扫前文。
 */
var environmentCommand = regexp.MustCompile(`^[ \t]*(?:ENV|ARG|setx|set[ \t]+-g?x)[ \t]+$`)

/**
 * @brief 名称与值不在同一处简单赋值时的书写形式，按顺序采用首个通过检查的值。
 */
var contextForms = []contextForm{
	{ // password := "x"、'password' => 'x'、const password: string = "x"、config["password"] = "x"、env.DB_PASSWORD || "x"
		next: `\"'[:=?|!<+&*_` + alnum,
		after: regexp.MustCompile(`^(?:\\?["']\]?[ \t]*` + codeAssign + `|(?:\[\])?[ \t]*(?:(?:\??[ \t]*:)?[ \t]*[A-Za-z_&*][A-Za-z0-9_.<>|&*\[\]? ]{0,32}[ \t]*=|` + codeAssign + `))[ \t]*` +
			`(?:(?:\[\]byte|String::from|SecretStr|Buffer\.from)\()?[bru@]?(?:` + quotedArgument + `|` + codeOpen + codeValue + `)`),
		check: quotedSecret,
	},
	{ // define('DB_PASSWORD', 'x')、os.getenv("DB_PASSWORD", "x")
		next:   `\"'`,
		before: regexp.MustCompile(`(?i)\b(?:define|putenv|setenv|getenv|env|get|set|put|getOrDefault|setProperty|getProperty)\([ \t]*\\?["']$`).MatchString,
		after:  regexp.MustCompile(`^\\?["'][ \t]*,[ \t]*` + codeOpen + codeValue),
		check:  quotedSecret,
	},
	{ // .WithPassword("x")、db.password('x')
		next:  "(",
		name:  regexp.MustCompile(`(?i)(?:^|[._])(?:with|set)[A-Za-z_]*$|\.password$`),
		after: regexp.MustCompile(`^\([ \t]*` + codeOpen + codeValue + `[ \t]*[,)]`),
		check: quotedSecret,
	},
	{ // {"name": "DB_PASSWORD", "value": "x"}
		next:  `\"'`,
		after: regexp.MustCompile(`^\\?["']\s*,\s*\\?["']value\\?["']\s*:\s*` + quotedArgument),
		check: quotedSecret,
	},
	{ // - name: DB_PASSWORD 换行 value: x
		next:   "\"'\r\n",
		before: regexp.MustCompile(`(?:name|key):[ \t]*["']?$`).MatchString,
		after:  regexp.MustCompile(`^["']?[ \t]*\r?\n[ \t]*value:[ \t]*(?:` + quotedArgument + `|["']?(` + bareChars + `{8,})["']?)[ \t]*(?:\r?\n|#|$)`),
		check:  quotedSecret,
	},
	{ // <property name="password" value="x"/>
		next:  `\"'`,
		after: regexp.MustCompile(`^\\?["'][^<>\n]{0,80}[ \t]value=` + codeOpen + codeValue),
		check: quotedSecret,
	},
	{ // <password>x</password>、<string name="api_key">x</string>
		next:   `\"'>` + alnum,
		before: regexp.MustCompile(`<[^<>]{0,100}$`).MatchString,
		after:  regexp.MustCompile(`^[^<>\n]{0,80}>[ \t]*(` + bareChars + `{6,})[ \t]*</`),
		check:  bareSecret,
	},
	{ // <td>Password</td><td>x</td>、<b>Password</b>: x、Password: <code>x</code>
		next:  ":<\xef",
		after: regexp.MustCompile(`^[ \t]*(?:[:：]\s*` + openingTags + `|[:：][ \t]*</[A-Za-z0-9]+>\s*|</[A-Za-z0-9]+>\s*(?:[:：]\s*|` + openingTags + `))` + openingTags + `{0,3}(` + bareChars + `{6,})(?:</)?`),
		check: bareSecret,
	},
	{ // **Password:** x、**密码**：x、Password: `x`
		next:  "*`:=\xef",
		after: regexp.MustCompile("^(?:(?:\\*{1,3}|`)[ \\t]*[:：=][ \\t]*(?:\\*{1,3}|`{1,2})?|[ \\t]*[:：=][ \\t]*(?:\\*{2,3}[ \\t]*`{0,2}|`{1,2}))[ \\t]*(" + bareChars + `{6,})`),
		check: bareSecret,
	},
	{ // | Password | x |
		next:   "*|",
		before: func(s string) bool { i := strings.LastIndexAny(s, "|\n"); return i >= 0 && s[i] == '|' },
		after:  regexp.MustCompile("^[ \\t*]*\\|[ \\t]*(?:`{1,2}|\\*\\*)?(" + bareChars + "{6,}?)(?:`{1,2}|\\*\\*)?[ \\t]*\\|"),
		check:  bareSecret,
	},
	{ // the password is x、password for staging is x、password has been changed to x
		next:  "*\"'`fiIwWhH",
		after: regexp.MustCompile("^[*\"'`]{0,3}(?:[ \\t]+for(?:[ \\t]+[A-Za-z0-9_.-]+){1,4}?)?[ \\t]+(?i:(?:is|was)(?:[ \\t]+now)?|(?:is|was|has[ \\t]+been)[ \\t]+(?:changed|reset|set)[ \\t]+to)[ \\t]*:?[ \\t]*[*\"'`]{0,2}(" + bareChars + `{6,})`),
		check: proseSecret,
	},
	{ // --token "x"、["--token", "x"]
		next:  "\\\"'`",
		name:  regexp.MustCompile(`^--?[A-Za-z]`),
		after: regexp.MustCompile(`^(?:\\?["'][ \t]*,\s*|[ \t]+(?:\\\r?\n[ \t]*)?)` + quotedArgument),
		check: argumentSecret,
	},
	{ // --password x
		name:  regexp.MustCompile(`^--?[A-Za-z]`),
		after: regexp.MustCompile(`^[ \t]+(?:\\\r?\n[ \t]*)?(` + shellChars + `{6,})`),
		check: bareSecret,
	},
	{ // YAML 参数列表中的 --password 与下一项
		next:  "\"'\r\n",
		name:  regexp.MustCompile(`^--?[A-Za-z]`),
		after: regexp.MustCompile(`^["']?[ \t]*\r?\n[ \t]*-[ \t]+` + quotedArgument),
		check: argumentSecret,
	},
	{ // 同上，值没有引号
		next:  "\"'\r\n",
		name:  regexp.MustCompile(`^--?[A-Za-z]`),
		after: regexp.MustCompile(`^["']?[ \t]*\r?\n[ \t]*-[ \t]+(` + bareChars + `{6,})`),
		check: bareSecret,
	},
	{ // Dockerfile 的 ENV DB_PASSWORD x、fish 与 Windows 的环境变量命令
		before: func(s string) bool { return environmentCommand.MatchString(s[strings.LastIndexByte(s, '\n')+1:]) },
		after:  regexp.MustCompile(`^[ \t]+["']?(` + bareChars + `{8,})`),
		check:  quotedSecret,
	},
	{ // Makefile 的 DB_PASSWORD := x
		next:  ":?",
		name:  regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`),
		after: regexp.MustCompile(`^[ \t]*(?:::?=|\?=)[ \t]*(` + bareChars + `{8,})`),
		check: bareSecret,
	},
}

/**
 * @brief 判断选项之后的参数是另一个选项，而非恰以连字符开头的随机凭据。
 * @param v 候选参数。
 * @return 以 - 开头且为长选项、带等号，或既不像随机串也不含口令符号时为 true。
 */
func commandOption(v string) bool {
	return strings.HasPrefix(v, "-") && (strings.HasPrefix(v, "--") || strings.Contains(strings.TrimRight(v, "="), "=") || !randomShaped(v) && !strings.ContainsAny(v, passwordSymbols))
}

/**
 * @brief 承载鉴权头的名称之后的引号值，值内允许空格以容纳方案名和多个 Cookie。
 */
var contextHeader = regexp.MustCompile(`^\\?["']?\]?\s*(?:,\s*(?:\\?["']value\\?["']\s*:\s*)?|=>\s*|[:=]\s*)` + codeOpen + `([^"'` + "`" + `\\\r\n]+)` + codeOpen)

/**
 * @brief 查找与名称隔着引号、标签、换行或命令行空格的凭据。
 * @param src 本次扫描的原文和共享索引。
 * @return 原文中的命中，达到上限后多返回一项供策略拒绝外发。
 * @details 从名称末尾匹配各种写法，不含凭据名称的文本只需查找字面量。
 */
func (r detector) findContextSecrets(src *scanText) []match {
	text := src.text
	var out []match
	var last [2]int // api_key 与 _key 等名称会扩展为同一个字段名，只检查一次。
	for start, name := range contextNameSet.all(src) {
		b := start + len(name.text)
		label := text[start:b]
		if b == len(text) || contextNameByte(text[b]) || !contextNameCase(label) {
			continue
		}
		for start > 0 && b-start < 128 && contextNameByte(text[start-1]) {
			start--
		}
		if last == [2]int{start, b} {
			continue
		}
		last = [2]int{start, b}
		out = r.appendContextSecrets(out, text, start, b, label)
		if len(out) > maxMatches {
			break
		}
	}
	return out
}

/**
 * @brief 判断凭据名称的大小写是否成立。
 * @param label 原文中的凭据名称。
 * @return 下划线开头的名称仅在全大写时返回 true，避免 cache_key 等普通字段；其余名称不限。
 */
func contextNameCase(label string) bool {
	return label[0] != '_' || label == strings.ToUpper(label)
}

/**
 * @brief 判断字节是否属于字段名，用于确认凭据名称位于字段名末尾。
 * @param c 紧邻凭据名称的字节。
 * @return ASCII 字母、数字、下划线、连字符和点返回 true。
 */
func contextNameByte(c byte) bool {
	return strings.IndexByte(tokenChars+".", c) >= 0
}

/**
 * @brief 按名称之后的写法追加凭据命中。
 * @param out 已定位的命中。
 * @param text 待扫描的原文。
 * @param a 完整字段名的起始字节下标。
 * @param b 字段名的结束字节下标（不含）。
 * @param label 字段名末尾的凭据名称。
 * @return 追加后的命中，单个名称在表格中可对应多行。
 */
func (r detector) appendContextSecrets(out []match, text string, a, b int, label string) []match {
	name := text[a:b]
	after := text[b:min(len(text), b+contextAfter)]
	if header := strings.ToLower(strings.TrimLeft(name, "-")); authHeader(header) {
		if value := contextHeader.FindStringSubmatchIndex(text[b:min(len(text), b+contextHeaders)]); value != nil {
			v := text[b+value[2] : b+value[3]]
			if strings.HasSuffix(header, "authorization") && !strings.Contains(v, " ") && !randomShaped(v) {
				return out // 头名列表中的下一个名称，例如 "Authorization", "X-Api-Key"。
			}
			out = r.appendHeaderSecrets(out, b+value[2], header, v)
		}
		return out
	}
	kind, password := r.kind, false
	if label[0] >= 0x80 {
		if password = strings.Contains(passwordNames, asciiLower(label)); password {
			kind = "PASSWORD"
		}
	} else {
		field := strings.TrimLeft(strings.ReplaceAll(name, " ", "_"), "-")
		if !secretName(field) || strings.HasPrefix(name, "--no-") {
			return out
		}
		password = passwordField(field)
	}
	if cells := tableColumn(text, a, b); cells != nil { // 表头右侧是另一列的名称，不能当作值。
		for _, cell := range cells {
			if v := text[cell[0]:cell[1]]; bareSecret(password, v, "") {
				out = append(out, match{cell[0], cell[1], kind, r.category, false})
			}
		}
		return out
	}
	before := text[max(0, a-contextBefore):a]
	next := strings.TrimLeft(after, " \t")
	if next == "" {
		return out
	}
	for _, form := range contextForms {
		if form.next != "" && strings.IndexByte(form.next, next[0]) < 0 || form.name != nil && !form.name.MatchString(name) {
			continue
		}
		value := form.after.FindStringSubmatchIndex(after)
		if value == nil || form.before != nil && !form.before(before) {
			continue
		}
		from, to := value[2], value[3]
		for i := 4; from < 0; i += 2 {
			from, to = value[i], value[i+1]
		}
		v := after[from:to]
		if value[1] == to { // 没有匹配到结束引号或标签，末尾可能是句子的标点。
			v = strings.TrimRight(v, "*.,;:)]}")
		}
		if form.check(password, v, after[from+len(v):]) {
			start := b + from
			return append(out, match{start, start + len(v), kind, r.category, false})
		}
	}
	return out
}

/**
 * @brief 判断字段保存的是口令，而非随机生成的密钥或令牌。
 * @param name 字段名，不含命令行选项前缀。
 * @return 口令可由用户自定，检查时接受更短、更规则的值。
 */
func passwordField(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, "password") || strings.HasSuffix(lower, "passwd") || strings.HasSuffix(lower, "_pass")
}

/**
 * @brief 表头与数据行之间的 Markdown 分隔行。
 */
var tableSeparator = regexp.MustCompile(`^[ \t]*\|?(?:[ \t]*:?-+:?[ \t]*\|?)+[ \t\r]*$`)

/**
 * @brief 取以凭据名称为表头的 Markdown 列，去掉单元格两侧的空白与代码标记。
 * @param text 待扫描的原文。
 * @param a 表头名称的起始字节下标。
 * @param b 表头名称的结束字节下标（不含）。
 * @return 各数据行该列不含空白的单元格位置，名称不是表头时为 nil；是表头但没有这样的单元格时为空切片。
 */
func tableColumn(text string, a, b int) [][2]int {
	if rest := strings.TrimLeft(text[b:min(len(text), b+16)], " \t*`"); rest == "" || rest[0] != '|' {
		return nil
	}
	line := text[max(0, a-contextBefore):a]
	line = line[strings.LastIndexByte(line, '\n')+1:]
	if !strings.HasPrefix(strings.TrimLeft(line, " \t"), "|") {
		return nil
	}
	column := 0
	for i := cellEnd(line); i >= 0; i = cellEnd(line) {
		column++
		line = line[i+1:]
	}
	limit := min(len(text), b+contextTable)
	next := func(at int) int {
		if i := strings.IndexByte(text[at:limit], '\n'); i >= 0 {
			return at + i + 1
		}
		return limit
	}
	row := next(b)
	end := next(row)
	if !tableSeparator.MatchString(strings.TrimRight(text[row:end], "\n")) {
		return nil
	}
	cells := [][2]int{}
	for range contextRows {
		row, end = end, next(end)
		if !strings.HasPrefix(strings.TrimLeft(text[row:end], " \t"), "|") {
			break
		}
		at := row
		for range column {
			i := cellEnd(text[at:end])
			if i < 0 {
				break
			}
			at += i + 1
		}
		width := cellEnd(text[at:end])
		if width < 0 {
			continue
		}
		cell := strings.TrimLeft(text[at:at+width], " \t")
		start := at + width - len(cell)
		cell = strings.TrimRight(cell, " \t")
		for _, mark := range []string{"**", "``", "`"} { // 只去掉成对的标记，单侧的 * 可能属于密码。
			if len(cell) > 2*len(mark) && strings.HasPrefix(cell, mark) && strings.HasSuffix(cell, mark) {
				start += len(mark)
				cell = cell[len(mark) : len(cell)-len(mark)]
			}
		}
		if cell != "" && !strings.ContainsAny(cell, " \t") {
			cells = append(cells, [2]int{start, start + len(cell)})
		}
	}
	return cells
}

/**
 * @brief 查找 Markdown 单元格的结束竖线。
 * @param s 从单元格开头到行尾的文本。
 * @return 首个未用反斜杠转义的竖线下标，没有时为 -1。
 */
func cellEnd(s string) int {
	for i := range len(s) {
		if s[i] == '|' && (i == 0 || s[i-1] != '\\') {
			return i
		}
	}
	return -1
}

/**
 * @brief 检查引号、环境变量等写法明确界定的值。
 * @param password 名称是否为口令。
 * @param v 完整的候选值。
 * @return 含数字且不是代码引用、模板或普通词组时为 true；口令也可用符号代替数字。
 *         只有口令可含空格，且须有一段像口令，以排除“Must be 12-128 characters”等提示文字。
 */
func quotedSecret(password bool, v, _ string) bool {
	if words := strings.Fields(v); len(words) != 1 {
		return password && slices.ContainsFunc(words, passphraseWord) && plausibleSecret(true, v)
	}
	return len(v) >= 8 && (strings.ContainsAny(v, "0123456789") || password && innerSymbol(v)) && plausibleSecret(password, v)
}

/**
 * @brief 判断带空格的口令中是否有一段足以区别于提示文字。
 * @param word 以空白分隔的一段。
 * @return 含英文字母、像口令，且不是名称编号或数量时为 true。
 */
func passphraseWord(word string) bool {
	word = strings.TrimRight(word, ".,;:!?")
	return strings.ContainsAny(word, alnum[:52]) && !numberedWord.MatchString(word) && bareSecret(true, word, "")
}

/**
 * @brief 检查命令选项之后带引号的参数。
 * @param password 选项是否为口令。
 * @param v 完整的参数。
 * @return 不是下一个选项且像凭据时为 true；引号不改变短口令的判断。
 */
func argumentSecret(password bool, v, _ string) bool {
	return !commandOption(v) && (quotedSecret(password, v, "") || !strings.ContainsAny(v, " \t") && bareSecret(password, v, ""))
}

/**
 * @brief 检查没有引号界定、可能只是说明文字的值。
 * @param password 名称是否为口令。
 * @param v 候选值，已去掉末尾标点。
 * @return 口令须混用字母与数字或符号，也接受六位以上数字；其他凭据须像随机串。
 */
func bareSecret(password bool, v, _ string) bool {
	if len(v) < 6 || commandOption(v) || strings.ContainsAny(v, "(){}[]") {
		return false
	}
	letters := strings.Trim(v, "0123456789") != ""
	if password {
		return (!letters || strings.ContainsAny(v, "0123456789") && !quantityPattern.MatchString(v) || len(v) >= 8 && innerSymbol(v)) && plausibleSecret(password, v)
	}
	return len(v) >= 12 && letters && randomShaped(v) && plausibleSecret(password, v)
}

/**
 * @brief 检查句子中紧跟“是”的值。
 * @param password 名称是否为口令。
 * @param v 候选值，已去掉末尾标点。
 * @param after 值之后的文本。
 * @return 像凭据，且纯数字不是后面名词的数量时为 true。
 */
func proseSecret(password bool, v, after string) bool {
	if strings.Trim(v, "0123456789") == "" && followingWord.MatchString(after) {
		return false
	}
	return bareSecret(password, v, after)
}

/**
 * @brief 检查固定命令选项或 SQL 子句中的密码。
 * @param v 选项的完整值。
 * @return 含数字或符号，且不是变量、模板和路径时为 true；纯字母值与命令的普通参数无法区分。
 */
func argumentPassword(v string) bool {
	return realValue(v) && !pathValue(v) && !portMapping.MatchString(v) && !templatePattern.MatchString(v) && (strings.ContainsAny(v, "0123456789") || innerSymbol(v))
}

/**
 * @brief 排除命令、代码和说明文字中与凭据同形的常见内容。
 */
var (
	templatePattern   = regexp.MustCompile(`\$[{(]|\{\{|%\(|%[sdvq]\b|\{[A-Za-z0-9_.]*\}|[A-Za-z0-9_]\(`)                                                        ///< 变量、格式串和函数调用。
	portMapping       = regexp.MustCompile(`^[\d.:-]*:[\d-]+(?:/(?:tcp|udp))?$`)                                                                                 ///< 文档中 docker login 之后的 docker run -p 端口映射。
	constantPattern   = regexp.MustCompile(`^[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+$`)                                                                                    ///< 环境变量名。
	algorithmPattern  = regexp.MustCompile(`(?i)^(?:0x[0-9a-f]+|(?:sha\d|md5|base\d|bcrypt|argon2|pbkdf2|aes\d|rsa\d|utf-?8|x509|oauth2)[A-Za-z0-9_-]{0,16})$`)  ///< 算法、编码和十六进制数。
	secretFilePattern = regexp.MustCompile(`(?i)\.(?:pem|key|crt|cer|pub|p12|pfx|jks|json|ya?ml|toml|ini|env|conf|txt|md|go|js|ts|py|rs|java|php|rb|sh|html?)$`) ///< 保存凭据的文件名。
	quantityPattern   = regexp.MustCompile(`^\d+(?:-\d+)?[A-Za-z]+$`)                                                                                            ///< 带单位的数量。
	numberedWord      = regexp.MustCompile(`^(?:[A-Za-z]+-?\d{0,3}(?:\.\d+)*|\d+(?:[-–~]\d+)?-?[A-Za-z]+)$`)                                                     ///< 提示文字中的名称编号和数量，例如 Windows11、OAuth2.0、16-byte。
	emailValue        = regexp.MustCompile(`^[A-Za-z0-9._%+-]+@(?:[A-Za-z0-9-]+\.)+[A-Za-z]{2,}$`)                                                               ///< 邮箱由个人信息规则处理。
	followingWord     = regexp.MustCompile(`^[ \t]+[\p{L}(]`)                                                                                                    ///< 数字之后的名词。
	plainPiece        = regexp.MustCompile(`^(?:[A-Z]?[a-z]+\d{0,3}|[A-Z]+\d{0,3}|[a-z]{2,}\d[a-z]{2,}|[vV]?\d{1,4}|20\d{6}|\d{1,3}[a-z]{1,2})$`)                ///< 普通词组、版本和日期中的一段。
)

/**
 * @brief 排除变量、路径、文件名、版本、算法名和普通词组。
 * @param password 口令允许由两个普通词组成，其他凭据不允许。
 * @param v 候选值。
 * @return 仍可能是凭据时为 true。
 */
func plausibleSecret(password bool, v string) bool {
	if !realValue(v) || pathValue(v) || versionPattern.MatchString(v) || namesCode(v) || mathValue(v) || characterSet(v) || namedPlaceholder(v) ||
		fieldTimestamp.FindString(v) == v || emailValue.MatchString(v) || variableJoin.MatchString(v) ||
		strings.Contains(v, "://") || templatePattern.MatchString(v) || constantPattern.MatchString(v) || algorithmPattern.MatchString(v) || secretFilePattern.MatchString(v) {
		return false
	}
	pieces := strings.FieldsFunc(v, func(r rune) bool { return strings.ContainsRune("-_./:,", r) })
	limit := 2
	if password {
		limit = 3
	}
	return len(pieces) < limit || slices.ContainsFunc(pieces, func(piece string) bool { return !plainPiece.MatchString(piece) })
}

/**
 * @brief 判断值中间含有口令常用符号，排除仅在末尾出现的标点。
 * @param v 候选口令。
 * @return 符号两侧均有内容时为 true。
 */
func innerSymbol(v string) bool {
	i := strings.IndexAny(v, passwordSymbols+"$%&")
	return i > 0 && i < len(v)-1
}

/**
 * @brief 判断值像随机生成的密钥，而非带编号的名称。
 * @param v 候选密钥。
 * @return 含数字，并混用大小写或字母与数字至少交替四次时为 true。
 */
func randomShaped(v string) bool {
	digits, upper, lower, changes := 0, false, false, 0
	var previous rune
	for _, c := range v {
		class := 'x'
		switch {
		case c >= '0' && c <= '9':
			class = '0'
			digits++
		case c >= 'A' && c <= 'Z':
			class, upper = 'a', true
		case c >= 'a' && c <= 'z':
			class, lower = 'a', true
		}
		if class != 'x' {
			if previous != 0 && previous != class {
				changes++
			}
			previous = class
		}
	}
	return digits >= 2 && (upper && lower || changes >= 4)
}

/**
 * @brief HAR 中 Cookie 条目的值；数组本身已说明用途，因此不检查 Cookie 名称。
 */
var harCookieValue = regexp.MustCompile(`\\?"value\\?"\s*:\s*\\?"((?:[^"\\]|\\{1,2}(?:u[0-9A-Fa-f]{4}|/)){8,})\\?"`)

/**
 * @brief cookies 数组中右方括号之前的内容，跳过字符串内的方括号；后者用于整段 JSON 又被编码为字符串的情况。
 */
var (
	harEntries        = regexp.MustCompile(`^(?:[^"\]]|"(?:[^"\\]|\\.)*")*`)
	harEscapedEntries = regexp.MustCompile(`^(?:[^"\\\]]|\\[nrt]|\\"(?:[^"\\]|\\[^"\\]|\\\\(?:\\.|[^\\]))*\\")*`)
)

/**
 * @brief 查找 HAR 导出文件中 cookies 数组的值。
 * @param src 本次扫描的原文和共享索引。
 * @return 原文中的命中，达到上限后多返回一项供策略拒绝外发。
 */
func (r detector) findHARCookies(src *scanText) []match {
	text := src.text
	var out []match
	end := 0
	for _, array := range r.matches(src) {
		if array[0] < end {
			continue
		}
		start := array[1]
		entries := harEntries
		if text[array[0]] == '\\' {
			entries = harEscapedEntries
		}
		end = start + entries.FindStringIndex(text[start:])[1]
		values := harCookieValue.FindAllStringSubmatchIndex(text[start:end], maxMatches+1)
		src.overflow = src.overflow || len(values) > maxMatches
		for _, value := range values {
			if a, b := start+value[2], start+value[3]; actualHeaderCredential(text[a:b]) {
				out = append(out, match{a, b, r.kind, r.category, false})
			}
		}
		if len(out) > maxMatches {
			break
		}
	}
	return out
}

/**
 * @brief 判断字段名是否为鉴权头，其值除凭据外还含方案名或 Cookie 属性。
 * @param name 字段名，不区分大小写。
 * @return Authorization、Proxy-Authorization、Cookie 和 Set-Cookie 返回 true。
 */
func authHeader(name string) bool {
	switch strings.ToLower(name) {
	case "authorization", "proxy-authorization", "cookie", "set-cookie":
		return true
	}
	return false
}

/**
 * @brief 判断结构化数据中分开存放的名称和值是否为凭据，例如 K8s 环境变量、HAR 请求头和命令参数数组。
 * @param name 相邻字段或前一个数组元素中的名称。
 * @param value 名称对应的字符串值。
 * @return 名称是鉴权头，或以凭据名结尾且值像凭据时为 true。
 */
func pairedSecret(name, value string) bool {
	if authHeader(name) {
		return true // 头值由 fieldSecrets 判断。
	}
	field := strings.TrimLeft(name, "-")
	if strings.Trim(field, tokenChars+".") != "" || !secretName(field) || strings.HasPrefix(name, "--no-") {
		return false
	}
	check := quotedSecret
	if name[0] == '-' {
		check = argumentSecret
	}
	lower := asciiLower(field)
	return slices.ContainsFunc(contextNames, func(label string) bool {
		return strings.HasSuffix(lower, label) && contextNameCase(field[len(field)-len(label):])
	}) && check(passwordField(field), value, "")
}

/**
 * @brief 识别数量、科学计数法和幂的算式，例如 1.5e-06*1000 与 10^decimals。
 */
var (
	mathSingle = regexp.MustCompile(`^(?:` + mathNumber + `|` + mathPower + `)$`)
	mathExpr   = regexp.MustCompile(`^(?:` + mathOperand + `)(?:[*/](?:` + mathOperand + `))+$`)
)

/**
 * @brief 算式的操作数；纯整数只在算式中出现时才视为数量，单独出现仍可能是数字密码。
 */
const (
	mathNumber  = `[+-]?(?:(?:\d+\.\d*|\.\d+)[eE][+-]?\d{1,4}|\d+[eE][+-]\d{1,4})`
	mathPower   = `\d{1,4}\^(?:[a-z][a-z_]{0,23}|\d{1,4}(?:[+-]\d{1,4})?)`
	mathOperand = mathNumber + `|` + mathPower + `|[+-]?(?:\d+(?:\.\d+)?|\.\d+)[KkMmBbTt%]?`
)

/**
 * @brief 判断密钥字段的值实为数量或算式。
 * @param v 候选值。
 * @return 完整值是科学计数法、幂或乘除算式时为 true；仅含整数的算式仍按凭据处理。
 */
func mathValue(v string) bool {
	if v == "" || !strings.ContainsAny(v[:1], "0123456789+-.") {
		return false
	}
	return mathSingle.MatchString(v) || mathExpr.MatchString(v) && strings.ContainsAny(v, ".^%eEkKmMbBtT")
}

/**
 * @brief 正则字符类、含字符类的正则表达式，以及编码字母表的片段。
 */
var (
	classRanges = regexp.MustCompile(`^` + classSymbol + `(?:(?:[A-Z]-[A-Z]|[a-z]-[a-z]|[0-9]-[0-9]|\\[wdsWDS])` + classSymbol + `){2,}$`)
	classRegexp = regexp.MustCompile(`\[[^\]\s]*(?:A-Z|a-z|0-9|A-F|a-f|\\[wd])[^\]\s]*\](?:[+*]|\{\d+(?:,\d*)?\})`)
	alphabetRun = regexp.MustCompile(`^(?:[012][1-9]*[79]|A[B-Z]*[FV-Z]|a[b-z]*[fv-z]|[+/=_.~-])+$`)
)

/**
 * @brief 字符类内的标点，字母和数字只能以区间出现。
 */
const classSymbol = `(?:[^A-Za-z0-9\\\s]|\\[^A-Za-z0-9\s])*`

/**
 * @brief 判断密钥字段的值是字符类、匹配密钥的正则或编码字母表。
 * @param v 候选值。
 * @return 值描述可用字符而不是凭据时为 true。
 * @details 误遮蔽后，同一片段还会加入已知值索引，继续替换其他代码中的正则。
 */
func characterSet(v string) bool {
	return classRanges.MatchString(v) && strings.IndexFunc(v, unicode.IsLetter) >= 0 ||
		classRegexp.MatchString(v) && !strings.ContainsAny(v, " \t\r\n") || alphabetValue(v)
}

/**
 * @brief 判断值是按顺序写出的编码字母表，例如 Base62、Base58 和十六进制字符。
 * @param v 候选值。
 * @return 含字母，且至少 16 个字母或数字分成两到三段连续递增的字符时为 true。
 */
func alphabetValue(v string) bool {
	if len(v) < 16 || !alphabetRun.MatchString(v) {
		return false
	}
	runs, size := 0, 0
	letters := false
	for i := range len(v) {
		if strings.IndexByte(alnum, v[i]) < 0 {
			continue
		}
		size++
		letters = letters || v[i] > '9'
		if i == 0 || v[i] <= v[i-1] || v[i]-v[i-1] > 2 {
			runs++
		}
	}
	return letters && size >= 16 && runs >= 2 && runs <= 3
}

/**
 * @brief 翻页游标的字段名，以及表明 token 实为凭据的词。
 */
var (
	cursorTokenName = regexp.MustCompile(`(?:^|[_.])(?:(?:next|prev|previous)_?)?(?:page|pagination|next|prev|previous|cursor|continuation|sync)_?token$`)
	credentialWord  = regexp.MustCompile(`access|refresh|auth|api|session|bearer|secret|private|jwt|csrf|xsrf|login|sign|verif|reset|recovery|invite|pass|key|cookie|cred`)
)

/**
 * @brief 识别 nextPageToken、page_token 等翻页游标，遮蔽后客户端无法请求下一页。
 * @param key 字段名原文，驼峰写法须保留大小写以区分单词。
 * @return 描述翻页位置且不含凭据用词时为 true；page_access_token、async_token 等仍按凭据处理。
 */
func cursorToken(key string) bool {
	if len(key) < len("token") || !strings.EqualFold(key[len(key)-len("token"):], "token") {
		return false
	}
	name := strings.ToLower(strings.ReplaceAll(camelWord.ReplaceAllString(key, "${1}_$2"), "-", "_"))
	return cursorTokenName.MatchString(name) && !credentialWord.MatchString(name)
}

/**
 * @brief 业务记录与银行卡、证件的用词，用于区分同形的数字编号。
 */
var (
	recordWords = regexp.MustCompile(`(?:^| )(?:orders?|traces?|span|req|requests?|txn|trx|transactions?|invoices?|tickets?|sku|tracking|waybill|shipment|parcel|refund|receipt|trade|batch)(?: |$)`)
	cardWords   = regexp.MustCompile(`(?:^| )(?:cards?|bank|account|acct|pan|iban|idcard|identity|passport|citizen|ssn|cert|certificate|licen[sc]e)(?: |$)`)
	recordMark  = regexp.MustCompile(`(?:订单|訂單|单号|單號|流水号|流水號|工单|交易号|账单号|批次号|批号|退款号)(?:号|號|号码|编号|編號| ?(?i:id))?$`)
	recordTail  = regexp.MustCompile(`([A-Za-z0-9_.-]+)(?:[ \t]+(?i:id|no\.?|number|num))?$`)
	camelWord   = regexp.MustCompile(`([a-z0-9])([A-Z])`)
)

/**
 * @brief 去掉须看到完整字段才能排除的命中，字段值单独检测时没有这些信息。
 * @param found 字段值中的命中，含已知值；调用方须持有该切片。
 * @param field 工具字段名，普通文本为空。
 * @param text 完整字段值。
 * @return 其余命中。
 * @note 就地修改 found。
 */
func (p *Policy) withoutExcluded(found []match, field, text string) []match {
	return slices.DeleteFunc(found, func(m match) bool {
		return p.excluded(m, m.end-m.start == len(text), field, text)
	})
}

/**
 * @brief 判断字段值中的命中是否因完整字段而排除。
 * @param m 字段值中的命中。
 * @param whole 命中是否覆盖整个字段值。
 * @param field 工具字段名，普通文本为空。
 * @param text 完整字段值。
 * @return 完整值在允许名单中（例如整个鉴权头）时，凭据类命中为 true；整值为业务编号时，个人信息命中为 true。
 */
func (p *Policy) excluded(m match, whole bool, field, text string) bool {
	return field != "" && (m.category == "" && p.allowed(text) || whole && recordNumberField(m, field, text))
}

/**
 * @brief 判断覆盖整个字段值的个人信息命中是否实为字段名所说的业务编号。
 * @param m 覆盖整个字段值的命中。
 * @param field 工具字段名。
 * @param text 完整字段值。
 * @return 字段名表明该数字是订单号、运单号等业务编号时为 true。
 */
func recordNumberField(m match, field, text string) bool {
	a := len(field) + 1
	return m.category == "personal" && !personalNumberAt(m.kind, field+":"+text, a, a+len(text))
}

/**
 * @brief 按上下文判断同形数字是否为个人信息，供规则命中的字段和已知值共用。
 * @param kind 命中类型。
 * @param text 含上下文的文本。
 * @param a 号码起始字节下标。
 * @param b 号码结束字节下标（不含）。
 * @return 手机号、身份证或银行卡处于业务编号语境时为 false，其他类型始终为 true。
 */
func personalNumberAt(kind, text string, a, b int) bool {
	switch kind {
	case "PHONE":
		return phoneAt(text, a, b)
	case "ID_CARD", "BANK_CARD":
		return notRecordNumber(text, a, b)
	}
	return true
}

/**
 * @brief 判断通过校验的数字是银行卡或身份证，而非订单、流水等业务编号。
 * @param text 待扫描文本。
 * @param a 号码起始字节下标。
 * @return 紧邻的字段名、路径段或中文标签没有指明业务编号时为 true；同时含卡或账户用词时仍为 true。
 */
func notRecordNumber(text string, a, _ int) bool {
	before := strings.TrimRight(text[max(0, a-64):a], " \t\\\"'“「:=：>/#是为為")
	if recordMark.MatchString(before) {
		return false
	}
	tail := recordTail.FindStringSubmatch(before)
	if tail == nil {
		return true
	}
	words := strings.ToLower(camelWord.ReplaceAllString(tail[1], "$1 $2"))
	words = strings.NewReplacer("_", " ", "-", " ", ".", " ").Replace(words)
	return !recordWords.MatchString(words) || cardWords.MatchString(words)
}
