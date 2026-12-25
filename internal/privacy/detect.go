// Detection patterns and validators are adapted from yetone/magpie at
// c74b932c8288e8aa103d0a231b57f3d71bd75b6d, with later rules from
// 2244b6b34 (MIT). See LICENSE.magpie.
package privacy

import (
	"encoding/base64"
	"encoding/json"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/publicsuffix"
)

/**
 * @brief 内置或自定义的文本脱敏规则。
 */
type detector struct {
	kind, category string
	re             *regexp.Regexp
	bound          string
	mayMatch       func(string) bool ///< 正则匹配的必要条件；nil 表示只按固定字面量筛选。
	check          func(string) bool
	at             func(string, int, int) bool
	groups         []string
	lines          bool                              ///< 匹配不跨行，反斜杠续行除外；用于正则因续行而无法自动在换行处切分的规则。
	field          bool                              ///< 捕获组 1 是赋值右侧；空赋值后从下一字段重新匹配。
	gate           gate                              ///< 由正则表达式推导的只读预筛选条件。
	finder         func(detector, *scanText) []match ///< 由专用扫描确定取值范围的规则，re 仅用于定位起点，也可为 nil；finder 为 nil 表示按捕获组取值。
}

/**
 * @brief 各内置规则共用的字符集合、凭据标签与日期片段。
 */
const (
	alnum           = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	tokenChars      = alnum + "_-"
	secretNames     = `password|passwd|secret|api[_-]?key|access[_-]?key|private[_-]?key|auth[_-]?token|access[_-]?token|refresh[_-]?token|token|credential`
	secretSeparator = `(?:[:：=][ \t]*|[为為是][ \t]*[:：]?[ \t]*|は[ \t]*|는[ \t]*)["'“「]?` ///< 多语言密钥标签和值之间的分隔与可选引号。
	secretChars     = `[A-Za-z0-9_\-./+=~!@#$%^&*]`
	labelSep        = `["']?[ \t]*(?:[:#=：][ \t]*)?`
	months          = `(?i:jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\.?`
)

func pattern(kind, category, re, bound string, check func(string) bool) detector {
	return detector{kind: kind, category: category, re: regexp.MustCompile(re), bound: bound, check: check}
}

/**
 * @brief 随隐私策略类别启用的内置检测规则。
 */
var builtinRules = []detector{
	pattern("PRIVATE_KEY", "", `-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----[\s\S]+?-----END (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----`, "", nil),
	pattern("API_KEY", "", `sk-(?:ant-|proj-|or-|svcacct-|admin-)?[A-Za-z0-9_-]{20,}`, tokenChars, notSlug),
	pattern("API_KEY", "", `[a-z]{2,4}_sk_[A-Za-z0-9_-]{20,}|ark-[A-Za-z0-9][A-Za-z0-9_-]{15,}`, tokenChars, secretValue),
	// 交错放置前缀不同的分支，避免 regexp/syntax 把连续的 gh、github、glpat 提取成单个 g。
	pattern("API_KEY", "", `gh[pousr]_[A-Za-z0-9]{30,}|AIza[0-9A-Za-z_-]{35}|github_pat_[A-Za-z0-9_]{40,}|xox[abposr]-[0-9A-Za-z-]{10,}|glpat-[A-Za-z0-9_-]{20,}|(?:sk|rk)_live_[0-9A-Za-z]{20,}|(?:AKIA|ASIA)[0-9A-Z]{16}`, tokenChars, nil),
	pattern("API_KEY", "", `hf_[A-Za-z0-9]{30,}|gsk_[A-Za-z0-9]{40,}|xai-[A-Za-z0-9]{40,}|npm_[A-Za-z0-9]{36}|pypi-[A-Za-z0-9_-]{50,}|dop_v1_[a-f0-9]{64}|SG\.[A-Za-z0-9_-]{22}\.[A-Za-z0-9_-]{43}`, tokenChars, nil),
	pattern("TOKEN", "", `eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`, tokenChars, nil),
	pattern("API_KEY", "", `cf(?:ut|at|k|oat)_[A-Za-z0-9_-]{40,}|v1\.0-[A-Za-z0-9]{16,}-[A-Za-z0-9]{40,}`, tokenChars, nil),
	pattern("TOKEN", "", `eyJhIjoi[A-Za-z0-9+/_-]{40,}={0,2}`, tokenChars, cloudflareTunnel),
	{kind: "SECRET", field: true, mayMatch: assignmentValue.MatchString, re: regexp.MustCompile(`(?i)\bx-auth-(?:user-service-)?key["']?[ \t]*[:=][ \t]*["']?([A-Za-z0-9._-]{16,})`), check: realValue},
	pattern("PASSWORD", "", `[A-Za-z][A-Za-z0-9+.-]*://[^\s:@/?#"'<>]*:([^\s@/?#"'<>]*(?:@[A-Za-z0-9_\-.+=~!@$%^&*:;,()]*)*)@`, "", urlPassword),
	pattern("TOKEN", "", `ya29\.[A-Za-z0-9_.-]{19,}[A-Za-z0-9_-]|aoaAAAA[A-Za-z0-9_-]{40,}(?::[A-Za-z0-9+/=]{20,})?|aorAAAA[A-Za-z0-9_-]{40,}(?::[A-Za-z0-9+/=]{20,})?`, tokenChars, nil),
	pattern("TOKEN", "", `(?:^|[^A-Za-z0-9_:/.-])(1//0[A-Za-z0-9_-]{20,})`, tokenChars, nil),
	{kind: "SECRET", finder: detector.findURLSecrets, re: regexp.MustCompile(`\b(?i:https?)://[\p{L}\p{M}\p{N}._~%!$&+,;=:@\[\]-]+([/?][\p{L}\p{M}\p{N}._~%!$&()+,;=:@/?#-]*)`)},
	{kind: "SECRET", field: true, mayMatch: hasSecretAssignment, re: regexp.MustCompile(`(?i)[A-Za-z0-9_.-]*(?:` + secretNames + `)[A-Za-z0-9_.-]*["']?[ \t]*[:=][ \t]*["']?(` + secretChars + `{8,})`), check: secretValue, at: secretAt},
	{kind: "SECRET", field: true, mayMatch: assignmentValue.MatchString, re: regexp.MustCompile(`(?:^|[^A-Za-z0-9_.-])[A-Za-z0-9_.-]*_(?:KEY|PASS)["']?[ \t]*[:=][ \t]*["']?(` + secretChars + `{8,})`), check: secretValue, at: secretAt},
	{kind: "SECRET", finder: detector.findHeaderSecrets, re: regexp.MustCompile(`(?m)(?:^[ \t]*(?:[<>][ \t]*)?|(?:^|[ \t])(?:-H[ \t]*|--header(?:[ \t]+|=))(["']))((?i:(?:proxy-)?authorization|(?:set-)?cookie))[ \t]*:[ \t]*`)},
	{kind: "SECRET", field: true, mayMatch: assignmentValue.MatchString, re: regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_.-])["']?key["']?[ \t]*[:=][ \t]*["']?(` + secretChars + `{16,})`), check: secretValue, at: secretAt},
	{kind: "PASSWORD", field: true, re: regexp.MustCompile(`(?i)(?:密码|密碼|口令|PIN[ ]?[码碼]|安全[码碼]|パスワード|暗証番号|비밀번호|암호|비번)[ \t]*(?:[:：=][ \t]*|[为為是][ \t]*[:：]?[ \t]*|は[ \t]*|는[ \t]*)?["'“「]?(` + secretChars + `{3,63}[A-Za-z0-9_\-/+=~!@#$%^&*])`), check: realValue},
	{kind: "SECRET", field: true, mayMatch: hasSecretSeparator, re: regexp.MustCompile(`(?i)(?:密[钥鑰]|秘[钥鑰]|私[钥鑰]|金[钥鑰]|令牌|[权權]杖|授[权權][码碼]|秘密鍵|トークン|シークレット|APIキー|アクセスキー|토큰|비밀키|API[ ]?키|` + secretNames + `|api key|key)[ \t]*` + secretSeparator + `(` + secretChars + `{3,63}[A-Za-z0-9_\-/+=~!@#$%^&*])`), check: secretValue, at: secretAt},
	{kind: "SECRET", finder: detector.findContextSecrets},
	{kind: "SECRET", finder: detector.findHARCookies, re: regexp.MustCompile(`\\?"cookies\\?"\s*:\s*\[`)},
	{kind: "PASSWORD", lines: true, re: regexp.MustCompile(commandSecret), check: argumentPassword},
	pattern("PASSWORD", "", `(?i)\b(?:identified(?:[ \t]+with[ \t]+\S+)?[ \t]+by|password)[ \t]+'([^'\s]{4,})'`, "", argumentPassword),
	{kind: "EMAIL", category: "personal", re: regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}`), bound: alnum + "_%+-", check: realEmail},
	{kind: "PHONE", category: "personal", re: regexp.MustCompile(`(?:\+?86[- ]?)?1[3-9]\d{9}`), bound: alnum, mayMatch: digitRun(11, false), at: phoneAt},
	{kind: "ID_CARD", category: "personal", re: regexp.MustCompile(`[1-9]\d{5}(?:18|19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])\d{3}[\dXx]`), bound: alnum, mayMatch: digitRun(17, false), check: chineseID, at: notRecordNumber},
	{kind: "BANK_CARD", category: "personal", re: regexp.MustCompile(`[3-6]\d{3}(?:[ -]?\d{4}){2,3}(?:[ -]?\d{1,3})?`), bound: alnum, mayMatch: digitRun(12, true), check: luhn, at: notRecordNumber},
	pattern("SSN", "ssn", `\d{3}-\d{2}-\d{4}`, alnum+"-", ssnOK),
	pattern("SSN", "ssn", `(?i:\bssn|\bsocial[ \t]+security(?:[ \t]+(?:number|no\.?|#))?)`+labelSep+`(?:(?i:is)[ \t]+)?["']?(\d{9}|\d{3} \d{2} \d{4})`, alnum, ssnOK),
	pattern("PASSPORT", "passport", `(?:(?i:\bpassport(?:[ \t]*(?:no\.?|number|num|#))?|\breisepass(?:nummer)?)|护照(?:号码|号)?|護照(?:號碼|号码|番号)?|パスポート(?:番号)?)`+labelSep+`(?:(?i:is|was)[ \t]+|是[ \t]*|は[ \t]*)?["']?([A-Z0-9]{6,9})`, alnum, passportOK),
	{kind: "IBAN", category: "iban", re: regexp.MustCompile(`[A-Z]{2}\d{2}(?:[A-Z0-9]{11,30}|(?: [A-Z0-9]{4}){2,7}(?: [A-Z0-9]{1,3})?)`), bound: alnum, mayMatch: hasIBANPrefix, check: ibanOK},
	pattern("BIRTHDAY", "birthday", `(?:(?i:\bdate[ \t]+of[ \t]+birth|\bbirth[ \t_-]?date|\bbirthday|\bdob\b|\bd\.o\.b\.?|\bborn(?:[ \t]+on)?|\bgeburtsdatum|\bgeboren(?:[ \t]+am)?)|生日|出生日期|出生年月日|出生于|出生於|出生|誕生日|生年月日)`+labelSep+`(?:(?i:is|was)[ \t]+|是[ \t]*|[为為][ \t]*|は[ \t]*)?["']?(\d{4}[-/.]\d{1,2}[-/.]\d{1,2}|\d{4}[ \t]*年[ \t]*\d{1,2}[ \t]*月[ \t]*\d{1,2}[ \t]*日?|\d{1,2}[-/.]\d{1,2}[-/.]\d{4}|`+months+`[ \t]+\d{1,2}(?:st|nd|rd|th)?,?[ \t]+\d{4}|\d{1,2}(?:st|nd|rd|th)?[ \t]+`+months+`,?[ \t]+\d{4})`, "0123456789", birthdayOK),
	{kind: "MAC", category: "mac", re: regexp.MustCompile(`[0-9A-Fa-f]{2}(?::[0-9A-Fa-f]{2}){5}|[0-9A-Fa-f]{2}(?:-[0-9A-Fa-f]{2}){5}`), bound: alnum + ":-", mayMatch: hasMACSeparators, check: macOK},
	pattern("SERIAL", "serial", `(?:(?i:\bserial[ \t_-]?(?:number|num|no\.?|#)?|\bs/n|\bsn)|序列号|序列號|シリアル番号|(?i:seriennummer))["']?[ \t]*[:#=：][ \t]*["']?([A-Za-z0-9][A-Za-z0-9-]{4,39})`, alnum+"-", serialOK),
	pattern("USERNAME", "home", `(?:^|[^A-Za-z0-9_.~/\\-])(?:file://)?(?:/mnt/[a-z])?/(?:Users|home)/([^\s/\\:*?"'<>|,;()\[\]{}`+"`"+`$%]{1,64})`, "", userOK),
	pattern("USERNAME", "home", `(?:^|[^A-Za-z0-9])[A-Za-z]:(?:\\{1,4}|/)(?i:users|documents and settings)(?:\\{1,4}|/)([^\s/\\:*?"'<>|,;()\[\]{}$%]{1,64})`, "", userOK),
	{category: "userhost", re: regexp.MustCompile(`(?m)(?:^|[^A-Za-z0-9._%+-])([a-z_][a-z0-9_.-]{0,31})@([A-Za-z0-9][A-Za-z0-9.-]{0,252})(?::[~/]|:[ \t]*$|[ \t]+[~/]|[ \t]*[$%#>](?:[ \t]|$))`), groups: []string{"USERNAME", "HOSTNAME"}},
	{category: "userhost", re: regexp.MustCompile(`(?i:\b(?:ssh|scp|sftp|rsync|mosh|ssh-copy-id))\b[^\n@]{0,80}?[ \t"']([a-z_][a-z0-9_.-]{0,31})@([A-Za-z0-9][A-Za-z0-9.-]{0,252})`), groups: []string{"USERNAME", "HOSTNAME"}},
	pattern("HOSTNAME", "userhost", `(?im)^[ \t]*(?:hostname|computer_name|machine_name|主机名|主機名)[ \t]*[:=：][ \t]*["']?([A-Za-z0-9][A-Za-z0-9.-]{1,252})`, "", hostOK),
	{kind: "IP", category: "ip", re: regexp.MustCompile(`(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?:\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}`), bound: alnum + "._", check: publicIP, at: ipAt},
	pattern("IP", "ip", `[0-9A-Fa-f]{1,4}(?::[0-9A-Fa-f]{0,4}){2,7}`, alnum+":_", publicIP),
	pattern("BUCKET", "bucket", `(?i:\b(?:s3a?|s3n|gs|oss|cosn?|obs|r2|ks3|bos|tos|az|azure|wasbs?|abfss?)://)([A-Za-z0-9][A-Za-z0-9._-]{1,61}[A-Za-z0-9])`, "", bucketOK),
	pattern("BUCKET", "bucket", `(?:^|[^A-Za-z0-9.-])([a-z0-9][a-z0-9.-]{1,61}[a-z0-9])\.(?:s3(?:[.-](?:dualstack\.)?[a-z0-9-]+)?\.amazonaws\.com|storage\.googleapis\.com|oss-[a-z0-9-]+\.aliyuncs\.com|cos\.[a-z0-9-]+\.myqcloud\.com|(?:blob|dfs)\.core\.windows\.net)`, "", bucketOK),
	pattern("BUCKET", "bucket", `(?:s3(?:[.-][a-z0-9-]+)?\.amazonaws\.com|storage\.googleapis\.com|[a-z0-9]{3,24}\.blob\.core\.windows\.net)/([A-Za-z0-9][A-Za-z0-9._-]{1,61}[A-Za-z0-9])`, "", bucketOK),
}

/**
 * @brief 内置正则固定，各策略共用一次解析得到的预筛选条件。
 */
func init() {
	for i := range builtinRules {
		if re := builtinRules[i].re; re != nil {
			builtinRules[i].gate = newGate(re)
			builtinRules[i].gate.lines = builtinRules[i].lines
		}
	}
}

/**
 * @brief 为手机、身份证及银行卡规则生成数字长度预判。
 * @param minimum 至少出现的数字个数。
 * @param grouped 是否允许银行卡分组使用的空格和连字符。
 * @return 仅排除不可能匹配该规则的文本，分组格式由正则校验。
 */
func digitRun(minimum int, grouped bool) func(string) bool {
	return func(text string) bool {
		n := 0
		for i := 0; i < len(text); i++ {
			c := text[i]
			if c >= '0' && c <= '9' {
				n++
				if n == minimum {
					return true
				}
			} else if !grouped || c != ' ' && c != '-' {
				n = 0
			}
		}
		return false
	}
}

/**
 * @brief 预筛赋值右侧所需的最短凭据，以及多语言密钥标签的英文后缀。
 */
var (
	assignmentValue = regexp.MustCompile(`(?i)[:=][ \t]*["']?` + secretChars + `{8}`)     ///< ASCII 赋值字段至少含八个凭据字符。
	labelledValue   = regexp.MustCompile(`(?i)^` + secretSeparator + secretChars + `{4}`) ///< 多语言标签后至少含四个凭据字符。
	secretLabel     = regexp.MustCompile(`(?i)(?:` + secretNames + `|key)$`)              ///< ASCII 标签的必要后缀。
)

/**
 * @brief 截取赋值符前最后一段非空白文本，限定字段名匹配范围。
 * @param before 赋值符之前的文本。
 * @return 紧邻赋值符的单词，可包含引号或标点，无标签时为空。
 */
func assignmentLabel(before string) string {
	label := strings.TrimRight(before, " \t")
	return label[strings.LastIndexAny(label, " \t")+1:]
}

/**
 * @brief 要求英文密钥字段名与足够长的候选值位于同一处赋值。
 * @param text 含标签字面量的候选区段。
 * @return 有可能包含密钥字段的赋值时为真，完整语法由原规则校验。
 */
func hasSecretAssignment(text string) bool {
	for {
		span := assignmentValue.FindStringIndex(text)
		if span == nil {
			return false
		}
		if secretFieldName.MatchString(assignmentLabel(text[:span[0]])) {
			return true
		}
		// 候选值本身可能是下一处赋值的标签，不能直接跳过。
		// 连续赋值符之后的赋值符标签为空，整段跳过，避免长串 = 逐字节重跑正则。
		next := span[0] + 1
		for next < len(text) && (text[next] == ':' || text[next] == '=') {
			next++
		}
		text = text[next:]
	}
}

/**
 * @brief 检查多语言密钥标签的必要分隔符和相邻字段名。
 * @param text 含标签字面量的候选区段。
 * @return 是否可能包含完整的密钥赋值。
 */
func hasSecretSeparator(text string) bool {
	start := 0
	for i, c := range text {
		switch c {
		case ':', '=', '：', '为', '為', '是', 'は', '는':
		default:
			continue
		}
		label := assignmentLabel(text[start:i])
		start = i + utf8.RuneLen(c)
		if len(label) > 0 && labelledValue.MatchString(text[i:]) && (label[len(label)-1] >= utf8.RuneSelf || secretLabel.MatchString(label)) {
			return true
		}
	}
	return false
}

/**
 * @brief 检查 IBAN 的国家代码、校验数字和最短的两组账号字符。
 * @param text 待扫描文本。
 * @return 是否存在满足前缀且后续字符足够的片段。
 */
func hasIBANPrefix(text string) bool {
	for i := 3; i+10 < len(text); i++ {
		if text[i] >= '0' && text[i] <= '9' && text[i-1] >= '0' && text[i-1] <= '9' &&
			text[i-2] >= 'A' && text[i-2] <= 'Z' && text[i-3] >= 'A' && text[i-3] <= 'Z' &&
			strings.Trim(text[i+1:i+11], " ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") == "" {
			return true
		}
	}
	return false
}

/**
 * @brief 检查 MAC 地址所需的同类分隔符。
 * @param text 待扫描文本。
 * @return 是否有五个等距的冒号或连字符，两端各容纳一个字节的十六进制表示。
 */
func hasMACSeparators(text string) bool {
	for i := 2; i+14 < len(text); i++ {
		c := text[i]
		if (c == ':' || c == '-') && text[i+3] == c && text[i+6] == c && text[i+9] == c && text[i+12] == c {
			return true
		}
	}
	return false
}

/**
 * @brief 在规则允许的文本窗口内查找匹配；空赋值不消耗后续字段。
 * @param src 本次扫描的原文和共享索引。
 * @return 原文中的匹配及捕获组字节下标，至多超过命中上限一项。
 * @note 匹配数超过命中上限时停止查找并设置 src.overflow，由策略拒绝外发，避免其后的凭据漏检。
 */
func (r detector) matches(src *scanText) [][]int {
	text := src.text
	if !r.field && r.mayMatch != nil && !r.mayMatch(text) {
		return nil
	}
	var out [][]int
	for _, w := range r.gate.windows(src) {
		if r.field {
			if r.mayMatch != nil && !r.mayMatch(text[w[0]:w[1]]) {
				continue
			}
			for start := w[0]; start < w[1] && len(out) <= maxMatches; {
				indices := r.re.FindStringSubmatchIndex(text[start:w[1]])
				if indices == nil {
					break
				}
				for index := range indices {
					indices[index] += start
				}
				if value := indices[2]; emptyField(text, value) {
					start = value
					continue
				}
				out = append(out, indices)
				start = indices[1]
			}
			continue
		}
		for _, indices := range r.re.FindAllStringSubmatchIndex(text[w[0]:w[1]], maxMatches+1-len(out)) {
			for i := range indices {
				if indices[i] >= 0 {
					indices[i] += w[0]
				}
			}
			out = append(out, indices)
		}
		if len(out) > maxMatches {
			break
		}
	}
	src.overflow = src.overflow || len(out) > maxMatches
	return out
}

/**
 * @brief 独立环境变量、logfmt 字段或命令行选项的赋值开头，捕获字段名；不将 Base64 的填充等号认作字段。
 */
var nextAssignment = regexp.MustCompile(`^(--?[A-Za-z][A-Za-z0-9_-]*|[A-Z_][A-Z0-9_]*|[a-z_][a-z0-9_-]*)=[^=\s]`)

/**
 * @brief 冒号或标签后的下一字段名，其值会由密钥规则自行判定。
 */
var secretFieldName = regexp.MustCompile(`(?i)` + secretNames + `|_(?:KEY|PASS)$`)

/**
 * @brief 判断字段规则截取的值实为空赋值后的下一个字段。
 * @param text 待扫描文本。
 * @param value 捕获值起始字节下标。
 * @return `KEY= NEXT=v` 形式，或冒号/标签后紧跟命令行选项或密钥名字段时为 true。
 * @details 冒号后的 `name=value` 可能本身就是密钥（如 `password: abc=xyz`），
 *          只有选项或另一密钥字段才让位给重新扫描，避免整段明文漏检。
 */
func emptyField(text string, value int) bool {
	label := strings.TrimRight(text[:value], " \t")
	if len(label) == value {
		return false
	}
	next := nextAssignment.FindStringSubmatch(text[value:])
	if next == nil {
		return false
	}
	return strings.HasSuffix(label, "=") || next[1][0] == '-' || secretFieldName.MatchString(next[1])
}

/**
 * @brief Tunnel token 须包含账号、隧道及密钥；避免将同前缀的普通 Base64 JSON 遮蔽。
 * @param value 规则截取的完整 Base64 串。
 * @return 是否为含上述三个非空字段的凭据。
 */
func cloudflareTunnel(value string) bool {
	encoding := base64.RawStdEncoding
	if strings.ContainsAny(value, "-_") {
		encoding = base64.RawURLEncoding
	}
	raw, err := encoding.DecodeString(strings.TrimRight(value, "="))
	if err != nil {
		return false
	}
	var token struct {
		Account string `json:"a"`
		Tunnel  string `json:"t"`
		Secret  string `json:"s"`
	}
	return json.Unmarshal(raw, &token) == nil && token.Account != "" && token.Tunnel != "" && token.Secret != ""
}

/**
 * @brief 按规则查找有效的脱敏位置。
 * @param src 本次扫描的原文和共享索引。
 * @return 原文中的命中及类别。
 */
func (r detector) find(src *scanText) []match {
	text := src.text
	if r.finder != nil {
		return r.finder(r, src)
	}
	var out []match
	for _, indices := range r.matches(src) {
		if len(r.groups) != 0 {
			for i, kind := range r.groups {
				a, b := indices[2+i*2], indices[3+i*2]
				if a < 0 || a == b {
					continue
				}
				ok := kind == "USERNAME" && userOK(text[a:b]) || kind == "HOSTNAME" && hostOK(text[a:b])
				if ok {
					out = append(out, match{a, b, kind, r.category, false})
				}
			}
			continue
		}
		a, b := indices[0], indices[1]
		if len(indices) > 2 {
			a, b = -1, -1
			for i := 2; i < len(indices); i += 2 {
				if indices[i] >= 0 {
					a, b = indices[i], indices[i+1]
					break
				}
			}
		}
		if a >= 0 && r.kind == "IBAN" {
			for !ibanOK(text[a:b]) {
				i := strings.LastIndexByte(text[a:b], ' ')
				if i < 0 {
					break
				}
				b = a + i
			}
		}
		if a < 0 || a == b || r.bound != "" && (a > 0 && strings.IndexByte(r.bound, text[a-1]) >= 0 || b < len(text) && strings.IndexByte(r.bound, text[b]) >= 0) ||
			r.check != nil && !r.check(text[a:b]) || r.at != nil && !r.at(text, a, b) {
			continue
		}
		out = append(out, match{a, b, r.kind, r.category, false})
	}
	return out
}

/**
 * @brief 定位正文链接中的凭据，同一链接可独立遮蔽多个路径段及查询值。
 * @param src 本次扫描的原文和共享索引。
 * @return 原文中的凭据命中，达到上限后多返回一项供策略拒绝外发。
 */
func (r detector) findURLSecrets(src *scanText) []match {
	text := src.text
	var out []match
	for _, w := range r.gate.windows(src) {
		for offset := w[0]; offset < w[1]; {
			indices := r.re.FindStringSubmatchIndex(text[offset:w[1]])
			if indices == nil {
				break
			}
			start, end := offset+indices[2], offset+indices[3]
			target := urlTarget(text[start:end])
			offset = start + len(target)
			link, _, _ := strings.Cut(target, "#")
			path, query, _ := strings.Cut(link, "?")
			if len(path) == len(target) {
				path = strings.TrimRight(path, ".,;:!")
			}
			position := start
			for segment := range strings.SplitSeq(path, "/") {
				if urlPathSecret(segment) {
					out = append(out, match{position, position + len(segment), r.kind, r.category, strings.ContainsRune(segment, '%')})
					if len(out) > maxMatches {
						return out
					}
				}
				position += len(segment) + 1
			}
			position = start + len(path) + 1
			for param := range strings.SplitSeq(query, "&") {
				name, value, _ := strings.Cut(param, "=")
				if urlQuerySecret(name, value) {
					out = append(out, match{position + len(name) + 1, position + len(param), r.kind, r.category, strings.ContainsAny(value, "%+")})
					if len(out) > maxMatches {
						return out
					}
				}
				position += len(param) + 1
			}
		}
	}
	return out
}

/**
 * @brief 将正文或 Markdown 的无配对右括号留在链接之外，保留链接内配对括号。
 * @param candidate 正则捕获的链接路径、查询、片段及可能的正文后缀。
 * @return 去除正文后缀后的原始链接部分，保留编码和字节位置。
 */
func urlTarget(candidate string) string {
	depth := 0
	for i, char := range candidate {
		switch char {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return candidate[:i]
			}
			depth--
		}
	}
	return candidate
}

/**
 * @brief 由多个词、数字或版本号组成的普通路径名。
 */
var urlSlugPattern = regexp.MustCompile(`^[A-Za-z]+(?:[-_](?:[A-Za-z]+|[vV]?[0-9]+)){2,}$`)

/**
 * @brief 无字段名的路径段须像随机令牌，普通路径名、十六进制摘要、UUID 和纯数字 ID 保持原样。
 * @param segment 链接中的单个路径段。
 * @return 是否遮蔽整个路径段。
 */
func urlPathSecret(segment string) bool {
	if len(segment) < 32 {
		return false
	}
	value, err := url.PathUnescape(segment)
	if err != nil || len(value) < 32 || strings.Trim(value, tokenChars) != "" || strings.Trim(value, "0123456789ABCDEFabcdef-") == "" {
		return false
	}
	return strings.ContainsAny(value, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") && strings.ContainsAny(value, "abcdefghijklmnopqrstuvwxyz") &&
		strings.ContainsAny(value, "0123456789") && !urlSlugPattern.MatchString(value) && secretValue(value)
}

/**
 * @brief 只对明确承载凭据的查询字段检查其解码值。
 * @param name 查询字段名。
 * @param raw 查询值，保留原始编码供区间遮蔽。
 * @return 是否遮蔽完整的原始查询值。
 */
func urlQuerySecret(name, raw string) bool {
	if len(raw) < 8 {
		return false
	}
	name, err := url.QueryUnescape(name)
	if err != nil {
		return false
	}
	switch asciiLower(name) {
	case "sig", "signature", "x-amz-signature", "x-goog-signature", "token", "access_token", "access-token", "refresh_token", "refresh-token", "auth_token", "auth-token", "api_key", "api-key", "apikey":
		value, err := url.QueryUnescape(raw)
		return err == nil && len(value) >= 8 && (secretValue(value) || urlBase64Secret(value))
	default:
		return false
	}
}

/**
 * @brief 识别以斜杠开头、容易被通用检测当作路径跳过的 Base64 查询凭据。
 * @param value 已解码的凭据字段值。
 * @return 是否符合标准 Base64，且长度及大小写具有令牌特征。
 */
func urlBase64Secret(value string) bool {
	if len(value) < 12 || value[0] != '/' || strings.Trim(value, alnum+"+/=") != "" ||
		!strings.ContainsAny(value, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") || !strings.ContainsAny(value, "abcdefghijklmnopqrstuvwxyz") {
		return false
	}
	encoding := base64.RawStdEncoding
	if strings.HasSuffix(value, "=") {
		encoding = base64.StdEncoding
	}
	_, err := encoding.Strict().DecodeString(value)
	return err == nil
}

/**
 * @brief 排除变量、模板、通配符和掩码示例，保留恰以 $、%、* 开头的密码。
 * @param v 候选值。
 * @return 值本身可能是凭据时为 true。
 */
func realValue(v string) bool {
	if v == "" || strings.ContainsAny(v[:1], "{<[") || strings.Trim(v, "*xX.") == "" {
		return false
	}
	return !strings.ContainsAny(v[:1], "$%*") || symbolPassword(v)
}

/**
 * @brief 由分隔符拼接大写环境变量的模板，例如 go-$RUNNER_OS-$RUNNER_ARCH。
 */
var variableJoin = regexp.MustCompile(`[-_./:]\$[A-Z][A-Z_]{2,}(?:[-./:$]|$)`)

/**
 * @brief 变量名、格式串、密码哈希和指针引用都不会出现的符号。
 */
const passwordSymbols = "!@#^~?"

/**
 * @brief 判断以 $、%、* 开头的值是密码，而非 $VAR、%s、%TOKEN%、$2b$ 哈希、*ptr 或 **** 掩码。
 * @param v 以上述符号之一开头的候选值。
 * @return 去掉首字符后仍含字母、数字及不会用于引用的符号；% 开头时允许只含字母数字。
 */
func symbolPassword(v string) bool {
	rest := v[1:]
	if len(v) < 8 || strings.IndexByte(rest, v[0]) >= 0 || strings.ContainsAny(rest, "(){}[]") ||
		!strings.ContainsAny(rest, "0123456789") || strings.IndexFunc(rest, unicode.IsLetter) < 0 {
		return false
	}
	return strings.ContainsAny(rest, passwordSymbols) || v[0] == '%' && strings.Trim(rest, alnum) == ""
}

/**
 * @brief 检查连接串中的密码，允许未编码的 @ 和以百分号编码开头的值。
 * @param v 用户名冒号之后、主机名前最后一个 @ 之前的内容。
 * @return 至少三个字符且不是变量或掩码时为 true。
 */
func urlPassword(v string) bool {
	if len(v) >= 3 && v[0] == '%' {
		if decoded, err := url.PathUnescape(v); err == nil && decoded != v {
			return true
		}
	}
	return len(v) >= 3 && realValue(v)
}

func secretValue(v string) bool {
	if !realValue(v) || variableJoin.MatchString(v) || pathValue(v) || versionPattern.MatchString(v) || namesCode(v) || mathValue(v) || characterSet(v) {
		return false
	}
	return strings.IndexFunc(v, unicode.IsLetter) >= 0 && (strings.ContainsAny(v, "0123456789") || len(v) >= 16) || len(v) >= 6 && strings.Trim(v, "0123456789") == ""
}

/**
 * @brief 识别发布版本与常用发布标记；数字和点开头的任意字符串仍可为凭据。
 */
var versionPattern = regexp.MustCompile(`^(?:[~^]|[<>=!]=?|==)?[vV]?\d+(?:\.\d+)+` +
	`(?:[-+._]?(?:(?i:alpha|beta|rc|pre|preview|post|dev|canary|next|nightly|snapshot|release|final|ga|stable|build|incubating)\d*|[abcmABCM]\d+|\d+))*[.,]?$`)
var identifierPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*$`)

func namesCode(v string) bool {
	if !identifierPattern.MatchString(v) || !strings.ContainsAny(v, "_.") && !unicode.IsLower(rune(v[0])) {
		return false
	}
	var parts strings.Builder
	for i, r := range v {
		if r == '_' || r == '.' {
			parts.WriteByte(' ')
			continue
		}
		if i > 0 && r >= 'A' && r <= 'Z' && v[i-1] >= 'a' && v[i-1] <= 'z' {
			parts.WriteByte(' ')
		}
		parts.WriteRune(unicode.ToLower(r))
	}
	words := strings.Fields(parts.String())
	if len(words) < 2 {
		return false
	}
	// Word-shaped names such as i18n keys and snake_case fields are code, not credentials.
	if wordShaped(v) {
		return true
	}
	for _, w := range words {
		if strings.Contains(" token tokens secret secrets password passwd pwd key keys apikey credential credentials ", " "+strings.TrimRight(w, "0123456789")+" ") {
			return true
		}
	}
	return false
}

var wordSegment = regexp.MustCompile(`^[a-z]+(?:[A-Z][a-z]+)*$`)

// wordShaped reports whether every _/. segment is a lowercase or lowerCamel
// word run; random tokens almost always contain uppercase runs or digits.
func wordShaped(v string) bool {
	for _, seg := range strings.FieldsFunc(v, func(r rune) bool { return r == '_' || r == '.' }) {
		if !wordSegment.MatchString(seg) {
			return false
		}
	}
	return true
}

func pathValue(v string) bool {
	return strings.HasPrefix(v, "~/") || strings.HasPrefix(v, "./") || strings.HasPrefix(v, "../") || strings.HasPrefix(v, "/") && strings.Contains(v[1:], "/")
}

/**
 * @brief 校验文本密钥字段的上下文，排除时间戳、计量和代码引用。
 * @param text 待扫描文本。
 * @param a 候选值起始字节下标。
 * @param b 候选值结束字节下标（不含）。
 * @return 是否应保留这次密钥匹配。
 */
func secretAt(text string, a, b int) bool {
	if b-a == len("2006-01-02T15") && b < len(text) && text[b] == ':' {
		stamp := fieldTimestamp.FindString(text[a:])
		end := a + len(stamp)
		if stamp != "" && (end == len(text) || strings.ContainsRune(" \t\r\n,;\"'`})]", rune(text[end]))) {
			return false
		}
	}
	if strings.Trim(text[a:b], "0123456789") == "" {
		after := strings.TrimLeft(text[b:], " \t")
		for _, unit := range []string{"位", "毫秒", "秒", "分钟", "字节", "bits", "bytes", "tokens", "ms"} {
			if strings.HasPrefix(after, unit) {
				return false
			}
		}
	}
	if b < len(text) && (text[b] == '(' || text[b] == '[') || strings.HasPrefix(text[a:b], "=") {
		return false
	}
	before := strings.TrimRight(text[:a], " \t\"'\\:=")
	start := strings.LastIndexAny(before, " \t\n\"'") + 1
	name := strings.ToLower(before[start:])
	// 正文没有空白时 name 含有前面的其他内容，按名称分类只看末尾的字段名。
	field := before[start+strings.LastIndexFunc(before[start:], func(r rune) bool { return !strings.ContainsRune(tokenChars+".", r) })+1:]
	if strings.ContainsAny(name, "/\\") || plainKeyName(field) || strings.Contains(name, "_path") || strings.Contains(name, "_file") || strings.Contains(name, "max_token") || strings.Contains(strings.ToLower(field), "tokenizer") && !secretName(field) {
		return false
	}
	for _, ext := range []string{".go", ".js", ".ts", ".py", ".md", ".rs", ".java"} {
		if strings.HasSuffix(name, ext) {
			return false
		}
	}
	return true
}

/**
 * @brief 小写 UUID 形式的 API Key，分组长度与普通连字符 slug 不同。
 */
var skUUIDPattern = regexp.MustCompile(`^sk-[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)

/**
 * @brief 区分小写连字符 slug 与已知形态的 API Key。
 * @param v 含前缀的完整候选值。
 * @return 候选值具有 API Key 形态时返回 true。
 */
func notSlug(v string) bool {
	if !realValue(v) {
		return false
	}
	// Names such as sk-this-is-a-public-documentation-example are slugs.
	parts := strings.Split(v, "-")
	if len(parts) >= 4 && v == strings.ToLower(v) {
		long := false
		for _, p := range parts {
			long = long || len(p) > 15
		}
		return long || skUUIDPattern.MatchString(v)
	}
	return true
}

/**
 * @brief 从正文鉴权头定位原始凭据，只以有效凭据判定命中上限。
 * @param src 本次扫描的原文和共享索引。
 * @return 鉴权凭据的命中，超出上限时多返回一项。
 */
func (r detector) findHeaderSecrets(src *scanText) []match {
	text := src.text
	var out []match
	for _, w := range r.gate.windows(src) {
		for offset := w[0]; offset < w[1]; {
			indices := r.re.FindStringSubmatchIndex(text[offset:w[1]])
			if indices == nil {
				break
			}
			start := offset + indices[1]
			header := text[offset+indices[4] : offset+indices[5]]
			var quote byte
			if indices[2] >= 0 {
				quote = text[offset+indices[2]]
			}
			end := headerValueEnd(text[start:w[1]], quote)
			out = r.appendHeaderSecrets(out, start, header, text[start:start+end])
			if len(out) > maxMatches {
				return out
			}
			offset = start + end
			if quote != 0 && offset < w[1] && text[offset] == quote {
				offset++
			}
		}
	}
	return out
}

/**
 * @brief 定位头值的行尾或 curl 参数的闭合引号。
 * @param value 从字段值起点开始的待扫描文本。
 * @param quote 包裹 curl 参数的引号，普通头行用零值。
 * @return 字段值的字节长度，不含结束符。
 */
func headerValueEnd(value string, quote byte) int {
	endChars := "\r\n"
	if quote != 0 {
		endChars += string(quote)
	}
	if quote == '"' {
		endChars += "\\"
	}
	for offset := 0; offset < len(value); {
		i := strings.IndexAny(value[offset:], endChars)
		if i < 0 {
			break
		}
		i += offset
		if value[i] != '\\' {
			return i
		}
		offset = i + 1
		if offset < len(value) && (value[offset] == '"' || value[offset] == '\\') {
			offset++
		}
	}
	return len(value)
}

/**
 * @brief 追加头字段中独立凭据的命中，保留鉴权结构和 Cookie 属性。
 * @param out 已定位的命中。
 * @param start 字段值在原文中的起始字节下标。
 * @param header 鉴权头名称。
 * @param value 头字段值。
 * @return 追加本字段命中后的列表，超出上限时多返回一项。
 */
func (r detector) appendHeaderSecrets(out []match, start int, header, value string) []match {
	value = strings.TrimRight(value, " \t")
	if strings.EqualFold(header, "Authorization") || strings.EqualFold(header, "Proxy-Authorization") {
		trimmed := strings.TrimSpace(value)
		start += strings.Index(value, trimmed)
		if a, b := authorizationSecretSpan(trimmed); a < b {
			out = append(out, match{start + a, start + b, r.kind, r.category, false})
		}
		return out
	}

	if strings.EqualFold(header, "Set-Cookie") {
		value, _, _ = strings.Cut(value, ";")
	}
	for pair := range strings.SplitSeq(value, ";") {
		if a, b := cookieSecretSpan(pair); a < b {
			out = append(out, match{start + a, start + b, r.kind, r.category, false})
			if len(out) > maxMatches {
				return out
			}
		}
		start += len(pair) + 1
	}
	return out
}

/**
 * @brief 在 Authorization 头值中识别可独立使用的凭据。
 * @param value 已去掉两端空白的头值。
 * @return 凭据起始字节下标；短凭据包含方案名，避免在后续正文中误报同名短值。
 * @return 凭据结束字节下标（不含）；无命中时与起点均为 0。
 */
func authorizationSecretSpan(value string) (int, int) {
	end := strings.IndexAny(value, " \t")
	if end < 0 {
		if headerCredential(value) {
			return 0, len(value)
		}
		return 0, 0
	}
	scheme, rest := strings.ToLower(value[:end]), strings.TrimLeft(value[end:], " \t")
	start := len(value) - len(rest)
	switch scheme {
	case "basic", "bearer", "negotiate", "ntlm":
		token := rest
		var suffix string
		if end := strings.IndexAny(rest, " \t"); end >= 0 {
			token, suffix = rest[:end], strings.TrimLeft(rest[end:], " \t")
		}
		credential := stripHeaderQuotes(token, "\"'`")
		if !token68.MatchString(credential) || !actualHeaderCredential(credential) ||
			suffix != "" && !strings.HasPrefix(suffix, "#") && !headerCredential(credential) {
			return 0, 0
		}
		if len(credential) < 8 {
			return 0, start + len(token)
		}
		start += (len(token) - len(credential)) / 2
		return start, start + len(credential)
	}
	name, parameter, signed := strings.Cut(rest, "=")
	name = strings.TrimSpace(name)
	if signed && name != "" && !strings.ContainsAny(name, " \t") && strings.TrimSpace(parameter) != "" {
		return 0, len(value)
	}
	if !strings.ContainsAny(rest, " \t") && headerCredential(rest) {
		return start, len(value)
	}
	return 0, 0
}

/**
 * @brief RFC 7235 token68 凭据语法；base64(user:pass) 等示例写法不符合，不视为凭据。
 */
var token68 = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

/**
 * @brief 检查无已知鉴权方案的单个值是否具有不透明凭据形态。
 * @param value 已去掉两端空白的候选值。
 * @return 排除引用后，含非字母或至少 16 字节的候选值返回 true。
 */
func headerCredential(value string) bool {
	return len(value) >= 8 && realValue(value) && !namedPlaceholder(value) && (len(value) >= 16 ||
		strings.Trim(strings.TrimSuffix(value, "."), "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz") != "")
}

/**
 * @brief 定位单个 Cookie 键值对中的凭据，忽略空值和说明文。
 * @param pair 支持等号两侧空白及双引号值的键值对。
 * @return 凭据起始字节下标；短值包含键名，避免在后续正文中误报同名短值。
 * @return 凭据结束字节下标（不含）；无命中时与起点均为 0。
 */
func cookieSecretSpan(pair string) (int, int) {
	pair = strings.TrimRight(pair, " \t")
	field, value, ok := strings.Cut(pair, "=")
	name := strings.Trim(field, " \t")
	value = strings.TrimLeft(value, " \t")
	cookie := stripHeaderQuotes(value, "\"")
	if !ok || name == "" || strings.Trim(name, alnum+"!#$%&'*+-.^_`|~") != "" ||
		!actualHeaderCredential(cookie) || strings.ContainsAny(cookie, " \t,\\\"") {
		return 0, 0
	}
	end := len(pair)
	if len(cookie) < 8 {
		return len(field) - len(strings.TrimLeft(field, " \t")), end
	}
	end -= (len(value) - len(cookie)) / 2
	return end - len(cookie), end
}

/**
 * @brief 取成对引号内的内容，以便替换时保留引号。
 * @param value 候选头字段值。
 * @param quotes 可包裹该值的单字节引号。
 * @return 去掉成对引号的值，否则保留原样。
 */
func stripHeaderQuotes(value, quotes string) string {
	if len(value) >= 2 && value[0] == value[len(value)-1] && strings.IndexByte(quotes, value[0]) >= 0 {
		return value[1 : len(value)-1]
	}
	return value
}

/**
 * @brief 以括号开头的实际会话值（带花括号的 GUID 或 JSON 数据），以及 Windows 环境变量引用。
 */
var (
	bracketedSession = regexp.MustCompile(`^(?:\{[0-9A-Fa-f]{8}(?:-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}\}$|[\[{]+(?:"|%22))`)
	percentVariable  = regexp.MustCompile(`^%[A-Za-z_][A-Za-z0-9_]*%$`)
)

/**
 * @brief 排除头字段中的常见变量、占位符及掩码示例。
 * @param value 已去掉两端空白和成对引号的值。
 * @return 含实际值时返回 true，包括带花括号的 GUID 和 JSON 会话数据。
 */
func actualHeaderCredential(value string) bool {
	if strings.Trim(value, "*xX.") == "" || percentVariable.MatchString(value) || namedPlaceholder(value) {
		return false
	}
	switch value[0] {
	case '$':
		return symbolPassword(value)
	case '{', '<', '[':
		return bracketedSession.MatchString(value)
	}
	return true
}

/**
 * @brief 识别 YOUR_API_KEY、ACCESS_TOKEN、your-api-key-here 等文档示例凭据。
 * @param value 去掉引号的头凭据。
 * @return 由至少两个全大写单词组成，或以 your/my 开头、here 结尾的小写单词串时为 true；
 *         真实凭据几乎总含数字或大小写混杂的随机段。
 */
func namedPlaceholder(value string) bool {
	segments := strings.FieldsFunc(value, func(r rune) bool { return r == '_' || r == '-' || r == '.' })
	if len(segments) < 2 {
		return false
	}
	allOf := func(letters string) bool {
		return !slices.ContainsFunc(segments, func(segment string) bool { return strings.Trim(segment, letters) != "" })
	}
	return allOf("ABCDEFGHIJKLMNOPQRSTUVWXYZ") || allOf("abcdefghijklmnopqrstuvwxyz") &&
		(segments[0] == "your" || segments[0] == "my" || segments[len(segments)-1] == "here")
}

/**
 * @brief 识别用于排序、缓存、传输公钥或翻页的字段名，允许业务前缀。
 * @param key 字段名原文，可含大小写和连字符。
 * @return 字段名按约定描述非密钥用途时返回 true。
 */
func plainKeyName(key string) bool {
	name := "_" + strings.ToLower(strings.ReplaceAll(key, "-", "_"))
	return strings.HasSuffix(name, "_sort_key") || strings.HasSuffix(name, "_cache_key") || strings.HasSuffix(name, "_public_key") || cursorToken(key)
}

/**
 * @brief 日期时间的文本前缀；调用方按文本分隔符或整个 JSON 值校验结束位置。
 */
var fieldTimestamp = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:[Zz]|[+-]\d{2}:\d{2})?`)

/**
 * @brief 识别真实域名或带文件扩展名的邮箱，不把图片倍率及代码仓库地址当邮箱。
 * @param v 邮箱候选文本。
 * @return 去除文件后缀后是否仍有可识别的邮件域名。
 */
func realEmail(v string) bool {
	user, host, ok := strings.Cut(v, "@")
	if !ok {
		return false
	}
	host = strings.ToLower(host)
	for {
		dot := strings.LastIndexByte(host, '.')
		if dot < 0 {
			return false
		}
		switch host[dot+1:] {
		case "jpg", "jpeg", "png", "gif", "svg", "webp", "heic", "heif", "avif", "bmp", "tif", "tiff", "ico", "icns", "pdf",
			"svgz", "apng", "jxl", "psd", "eps", "lottie", "webm", "mkv", "avi", "wav", "ogg", "flac", "aac", "ttf", "otf", "woff", "eot",
			"json", "yaml", "yml", "toml", "xml", "txt", "csv", "tsv", "log", "html", "htm", "css", "scss", "less", "js", "mjs", "cjs", "jsx", "ts", "tsx",
			"doc", "docx", "xls", "xlsx", "ppt", "pptx", "tar", "gz", "tgz", "rar", "dmg":
			host = host[:dot]
			continue
		case "zip", "mov", "md", "map":
			if assetScale.MatchString(host[:dot]) {
				return false
			}
		}
		break
	}
	if user == "git" && (host == "github.com" || host == "gitlab.com" || host == "bitbucket.org") {
		return false
	}
	_, icann := publicsuffix.PublicSuffix(host)
	return icann && !strings.Contains(host, "..")
}

/**
 * @brief 域名与扩展名重名时，用资源倍率（例如 2x）区分文件和邮箱。
 */
var assetScale = regexp.MustCompile(`^\d+(?:\.\d+)?x$`)

/**
 * @brief 手机号前后的明确语境。未知字段和路径仍按手机号保护。
 */
var (
	phoneLabel = regexp.MustCompile(`(?i)(?:(?:^|[^a-z0-9])(?:phone|mobile|tel\.?|telephone|cell|contact|call)|手机|手機|电话|電話|联系|聯繫)` +
		`(?:[ _.-]*(?:no\.?|number|#|号|號|号码|號碼))?$`)
	nonPhonePrefix = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:id|uid|no\.|order|ticket|invoice|trace|span|req|request|build|job|task|session|inode|pid|sku|` +
		`(?:order|user|request|trace|session)id|usd|cny|rmb|eur|gbp)[_-]?$|(?:单号|编号|流水号|批次号|交易号|[#￥¥$€£]|/(?:users|orders|tickets|jobs)/)$`)
	nonPhoneUnit = regexp.MustCompile(`^[ \t]*(?:%|字节|毫秒|纳秒|微秒|秒|条|元|ns/op|B/op|allocs/op|ns|µs|us|ms|secs?|seconds?|` +
		`mins?|minutes?|hrs?|hours?|bytes?|bits?|(?i:[kmgt]i?b)|tokens?|rows?|lines?|items?|records?|entries|ops)(?:$|[^\p{L}\p{N}_])`)
)

/**
 * @brief 区分大陆手机号和同形的日志编号、金额、计量值，已知号码也按当前上下文判断。
 * @param text 待扫描文本。
 * @param a 号码起始字节位置。
 * @param b 号码结束字节位置，不含该位置。
 * @return 带国家区号、电话标签或没有明确排除依据时返回 true。
 */
func phoneAt(text string, a, b int) bool {
	if b-a > 11 {
		return true
	}
	before := strings.TrimRight(text[max(0, a-64):a], " \t\"'“「:=：是为為")
	return phoneLabel.MatchString(before) || !nonPhonePrefix.MatchString(before) && !nonPhoneUnit.MatchString(text[b:])
}

func chineseID(v string) bool {
	weights := []int{7, 9, 10, 5, 8, 4, 2, 1, 6, 3, 7, 9, 10, 5, 8, 4, 2}
	sum := 0
	for i, w := range weights {
		sum += int(v[i]-'0') * w
	}
	return strings.ToUpper(v[17:]) == string("10X98765432"[sum%11])
}

func luhn(v string) bool {
	d := strings.NewReplacer(" ", "", "-", "").Replace(v)
	if len(d) < 13 || len(d) > 19 || strings.Trim(d, d[:1]) == "" {
		return false
	}
	sum := 0
	for i := len(d) - 1; i >= 0; i-- {
		n := int(d[i] - '0')
		if (len(d)-1-i)%2 == 1 {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		sum += n
	}
	return sum%10 == 0
}

func ssnOK(v string) bool {
	d := strings.NewReplacer("-", "", " ", "").Replace(v)
	return len(d) == 9 && d[:3] != "000" && d[:3] != "666" && d[0] != '9' && d[3:5] != "00" && d[5:] != "0000" && d != "123456789" && d != "078051120" && d != "219099999" && strings.Trim(d, d[:1]) != ""
}

func passportOK(v string) bool {
	n := 0
	for _, r := range v {
		if r >= '0' && r <= '9' {
			n++
		}
	}
	return n >= 5 && strings.Trim(v, v[:1]) != ""
}

var ibanLengths = map[string]int{"AD": 24, "AE": 23, "AL": 28, "AT": 20, "AZ": 28, "BA": 20, "BE": 16, "BG": 22, "BH": 22, "BI": 27, "BR": 29, "BY": 28, "CH": 21, "CR": 22, "CY": 28, "CZ": 24, "DE": 22, "DJ": 27, "DK": 18, "DO": 28, "EE": 20, "EG": 29, "ES": 24, "FI": 18, "FK": 18, "FO": 18, "FR": 27, "GB": 22, "GE": 22, "GI": 23, "GL": 18, "GR": 27, "GT": 28, "HN": 28, "HR": 21, "HU": 28, "IE": 22, "IL": 23, "IQ": 23, "IS": 26, "IT": 27, "JO": 30, "KW": 30, "KZ": 20, "LB": 28, "LC": 32, "LI": 21, "LT": 20, "LU": 20, "LV": 21, "LY": 25, "MC": 27, "MD": 24, "ME": 22, "MK": 19, "MN": 20, "MR": 27, "MT": 31, "MU": 30, "NI": 28, "NL": 18, "NO": 15, "OM": 23, "PK": 24, "PL": 28, "PS": 29, "PT": 25, "QA": 29, "RO": 24, "RS": 22, "RU": 33, "SA": 24, "SC": 31, "SD": 18, "SE": 24, "SI": 19, "SK": 24, "SM": 27, "SO": 23, "ST": 25, "SV": 28, "TL": 23, "TN": 24, "TR": 26, "UA": 29, "VA": 22, "VG": 24, "XK": 20, "YE": 30}

func ibanOK(v string) bool {
	v = strings.ReplaceAll(v, " ", "")
	if len(v) < 4 || ibanLengths[v[:2]] != len(v) {
		return false
	}
	rest := v[4:] + v[:4]
	mod := 0
	for _, r := range rest {
		if r >= '0' && r <= '9' {
			mod = (mod*10 + int(r-'0')) % 97
		} else if r >= 'A' && r <= 'Z' {
			mod = (mod*100 + int(r-'A') + 10) % 97
		} else {
			return false
		}
	}
	return mod == 1
}

var dateNumbers = regexp.MustCompile(`\d+`)

/**
 * @brief 生日规则只接受严格早于一年前当前时刻的日期。
 * @return 年龄判断和策略缓存共用的排他上界。
 */
func birthdayCutoff() time.Time {
	return time.Now().AddDate(-1, 0, 0)
}

/**
 * @brief 验证生日的日期格式、日历有效性和年龄范围。
 * @param v 已匹配的日期文本。
 * @return 存在符合条件的日期解释时返回 true。
 */
func birthdayOK(v string) bool {
	numbers := dateNumbers.FindAllString(v, -1)
	integer := func(v string) int { n, _ := strconv.Atoi(v); return n }
	valid := func(y, m, d int) bool {
		t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
		return y >= 1900 && t.Year() == y && int(t.Month()) == m && t.Day() == d && t.Before(birthdayCutoff())
	}
	if len(numbers) == 2 {
		for i, m := range []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"} {
			if strings.Contains(strings.ToLower(v), m) {
				return valid(integer(numbers[1]), i+1, integer(numbers[0]))
			}
		}
	}
	if len(numbers) != 3 {
		return false
	}
	if len(numbers[0]) == 4 {
		return valid(integer(numbers[0]), integer(numbers[1]), integer(numbers[2]))
	}
	return valid(integer(numbers[2]), integer(numbers[0]), integer(numbers[1])) || valid(integer(numbers[2]), integer(numbers[1]), integer(numbers[0]))
}

func macOK(v string) bool {
	v = strings.ToLower(strings.ReplaceAll(v, "-", ":"))
	if slices.Contains([]string{"00:00:00:00:00:00", "ff:ff:ff:ff:ff:ff", "00:11:22:33:44:55", "aa:bb:cc:dd:ee:ff", "01:23:45:67:89:ab", "12:34:56:78:9a:bc"}, v) {
		return false
	}
	return strings.ContainsAny(v, "abcdef")
}
func serialOK(v string) bool {
	return len(v) >= 6 && strings.ContainsAny(v, "0123456789") && strings.Trim(v, v[:1]) != ""
}
func userOK(v string) bool {
	v = strings.ToLower(v)
	if slices.Contains([]string{"root", "git", "ubuntu", "admin", "shared", "public", "guest", "default", "user", "username", "yourname", "example", "runner", "node", "vscode", "codespace"}, v) {
		return false
	}
	return v != "" && !strings.HasPrefix(v, ".")
}
func hostOK(v string) bool {
	v = strings.ToLower(v)
	if _, err := netip.ParseAddr(v); err == nil {
		return false
	}
	if slices.Contains([]string{"github.com", "gitlab.com", "bitbucket.org", "localhost", "host", "hostname", "example.com", "example.net", "example.org", "example", "server"}, v) {
		return false
	}
	return len(v) >= 2 && !versionPattern.MatchString(v) && !strings.HasSuffix(v, ".test") && !strings.HasSuffix(v, ".invalid") && !strings.HasSuffix(v, ".example")
}

var excludedIPs = func() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001:db8::/32", "64:ff9b::/96", "100::/64"} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

func publicIP(v string) bool {
	a, err := netip.ParseAddr(v)
	if err != nil || !a.IsGlobalUnicast() || a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() {
		return false
	}
	a = a.Unmap()
	for _, p := range excludedIPs {
		if p.Contains(a) {
			return false
		}
	}
	return !slices.Contains([]string{"1.1.1.1", "1.0.0.1", "8.8.8.8", "8.8.4.4", "9.9.9.9", "208.67.222.222", "208.67.220.220", "223.5.5.5", "223.6.6.6", "114.114.114.114", "2606:4700:4700::1111", "2001:4860:4860::8888"}, v)
}
func ipAt(text string, a, _ int) bool {
	before := strings.ToLower(strings.TrimRight(text[max(0, a-24):a], " \t:=/"))
	for _, label := range []string{"version", "chrome", "firefox", "safari", "edge", "v"} {
		if strings.HasSuffix(before, label) {
			return false
		}
	}
	return true
}
func bucketOK(v string) bool {
	v = strings.ToLower(v)
	return len(v) >= 3 && v != "my-bucket" && v != "your-bucket" && v != "example-bucket" && v != "bucket-name" && v != "mybucket" && v != "example"
}

var secretNameSeparators = strings.NewReplacer("_", "", "-", "")

/**
 * @brief 对工具参数及解码后的工具结果使用相同的命名密钥规则，保留完整时间戳和发布版本。
 * @param key 解码后的字段名。
 * @param value 字段的字符串值。
 * @return 是否应把整个值作为密钥遮蔽。
 */
func (p *Policy) namedSecret(key, value string) bool {
	return p.config.Secrets && len(value) >= 8 && secretName(key) && realValue(value) && !mathValue(value) && !characterSet(value) &&
		fieldTimestamp.FindString(value) != value && !versionPattern.MatchString(value) && !p.allowed(value)
}

/**
 * @brief 取工具密钥字段中应遮蔽的部分，鉴权头只取凭据，与正文写法登记相同的原值。
 * @param key 字段名原文。
 * @param value 解码后的字段值。
 * @return 命中范围；鉴权头中有无法识别的部分时另含覆盖整个值的命中，不是密钥字段时为 nil。
 */
func (p *Policy) fieldSecrets(key, value string) []match {
	var found []match
	if p.config.Secrets && authHeader(key) && !p.allowed(value) {
		found = detector{kind: "SECRET"}.appendHeaderSecrets(nil, 0, key, value)
		if !unparsedHeader(key, value) {
			return found
		}
	}
	// HAR 的 cookies 条目和命令选项与正文写法使用相同的判断，前者可以是 %2F 等编码，后者可以少于 8 字节。
	sameAsText := key == "cookies" && len(value) >= 8 && actualHeaderCredential(value) || strings.HasPrefix(key, "-") && pairedSecret(key, value)
	if sameAsText && p.config.Secrets && !p.allowed(value) || p.namedSecret(key, value) {
		found = append(found, match{0, len(value), "SECRET", "", false})
	}
	return found
}

/**
 * @brief 判断鉴权头中是否有写法不规范、无法单独取出的凭据。
 * @param header 鉴权头名称。
 * @param value 头字段值。
 * @return 有未识别的内容，且不是空值、变量、占位符或掩码示例时为 true。
 */
func unparsedHeader(header, value string) bool {
	if strings.HasSuffix(strings.ToLower(header), "authorization") {
		value = strings.TrimSpace(value)
		a, b := authorizationSecretSpan(value)
		return a == b && actualHeaderCredential(value[strings.LastIndexAny(value, " \t")+1:])
	}
	if strings.EqualFold(header, "Set-Cookie") {
		value, _, _ = strings.Cut(value, ";")
	}
	for pair := range strings.SplitSeq(value, ";") {
		if a, b := cookieSecretSpan(pair); a == b {
			_, content, ok := strings.Cut(pair, "=")
			if !ok {
				content = pair
			}
			if actualHeaderCredential(stripHeaderQuotes(strings.TrimSpace(content), "\"")) {
				return true
			}
		}
	}
	return false
}

/**
 * @brief 判定结构化工具数据中表明其值为凭据的字段名。
 * @param key 字段名原文。
 * @return 该字段是否按其名称保护。
 */
func secretName(key string) bool {
	if plainKeyName(key) {
		return false
	}
	// tokenizer 不含凭据，但 tokenizer_api_key 等仍按其余部分判断。
	lower := strings.ReplaceAll(strings.ToLower(secretNameSeparators.Replace(key)), "tokenizer", "")
	if lower == "xauthkey" || lower == "xauthuserservicekey" {
		return true
	}
	for _, word := range []string{"password", "passwd", "secret", "apikey", "accesskey", "privatekey", "token", "credential", "authorization", "cookie"} {
		if strings.Contains(lower, word) && !strings.Contains(lower, "path") && !strings.Contains(lower, "file") && !strings.Contains(lower, "max_token") && !strings.Contains(lower, "maxtoken") {
			return true
		}
	}
	return strings.HasSuffix(key, "_KEY") || strings.HasSuffix(key, "_PASS")
}
