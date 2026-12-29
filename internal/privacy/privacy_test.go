package privacy_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"ccLoad/internal/privacy"

	"github.com/tidwall/gjson"
)

func enabled() privacy.Config {
	c := privacy.DefaultConfig()
	c.Enabled = true
	c.Personal = true
	return c
}

/**
 * @brief 使用指定策略创建测试和基准共用的独立会话。
 * @param t 测试或基准上下文。
 * @param e 持有调用方字典的引擎。
 * @param scope 调用方标识。
 * @param cfg 待编译的隐私设置。
 * @return 测试会话，策略无效时终止测试。
 */
func newSession(t testing.TB, e *privacy.Engine, scope string, cfg privacy.Config) *privacy.Session {
	t.Helper()
	p, err := privacy.NewPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return e.Session(scope, p)
}

/**
 * @brief 同一时钟刻度内完成的文本和 JSON 扫描也应有计时，停用时保持未扫描
 * @param t 测试上下文
 */
func TestMaskDurationRecordsScansWithinClockTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		text := newSession(t, privacy.NewEngine(), "text", enabled())
		if _, err := text.MaskText("ordinary text"); err != nil {
			t.Fatal(err)
		}
		if text.MaskDuration() <= 0 {
			t.Fatal("completed text scan reported no scan time")
		}
		object := newSession(t, privacy.NewEngine(), "json", enabled())
		if _, err := object.MaskJSON([]byte(`{"content":"ordinary text"}`)); err != nil {
			t.Fatal(err)
		}
		if object.MaskDuration() <= 0 {
			t.Fatal("completed JSON scan reported no scan time")
		}
		disabled := newSession(t, privacy.NewEngine(), "disabled", privacy.DefaultConfig())
		if _, err := disabled.MaskText("ordinary text"); err != nil {
			t.Fatal(err)
		}
		if _, err := disabled.MaskJSON([]byte(`{}`)); err != nil {
			t.Fatal(err)
		}
		if disabled.MaskDuration() != 0 {
			t.Fatal("disabled masking reported scan time")
		}
	})
}

func TestDefaultAndConfig(t *testing.T) {
	defaultConfig, err := privacy.ParseConfig("")
	if err != nil || defaultConfig.Enabled || !defaultConfig.Secrets || defaultConfig.Personal || defaultConfig.Kinds["ip"] || !defaultConfig.Kinds["ssn"] {
		t.Fatalf("unexpected defaults: %+v, %v", defaultConfig, err)
	}
	body := []byte(`{ "content": "password=hello123world", "n": 12345678901234567890 }`)
	s := newSession(t, privacy.NewEngine(), "default", defaultConfig)
	out, err := s.MaskJSON(body)
	if err != nil || string(out) != string(body) {
		t.Fatalf("disabled config changed request: %s, %v", out, err)
	}
	for _, raw := range []string{
		`null`, `[]`, `{"enabled":"yes"}`, `{"Enabled":true}`, `{"rules":[{"prefix":"abc","regex":null}]}`, `{"rules":[{"Prefix":"abc"}]}`, `{"words":["line1\nline2"]}`, `{"enabled":null}`, `{"wat":true}`,
		`{"kinds":{"unknown":true}}`, `{"kinds":{"ip":null}}`,
		`{"block_kinds":null}`, `{"block_kinds":["WORD","WORD"]}`, `{"block_kinds":["UNKNOWN"]}`, `{"block_kinds":[1]}`,
		`{"rules":[{"regex":"["}]}`, `{"rules":[{"regex":"a*"}]}`,
		`{"rules":[{"prefix":"a"}]}`, `{"rules":[{"prefix":"abc","regex":"a"}]}`,
		`{"rules":[{"kind":"1A","regex":"abc"}]}`, `{"words":[null]}`,
		`{"rules":[{"regex":"a","extra":"secretvalue"}]}`,
	} {
		if _, err := privacy.ParseConfig(raw); err == nil {
			t.Errorf("accepted invalid config %s", raw)
		} else if strings.Contains(err.Error(), "secretvalue") {
			t.Error("configuration error leaked a value")
		}
	}
	// Errors name the 1-based rule so the settings dialog can point at it.
	if _, err := privacy.ParseConfig(`{"rules":[{"prefix":"abc"},{"regex":"("}]}`); err == nil || !strings.Contains(err.Error(), "rule 2 ") {
		t.Errorf("rule error does not name the rule: %v", err)
	}
	c, err := privacy.ParseConfig(`{"enabled":true,"kinds":{"ip":true},"rules":[{"kind":"RELAY","prefix":"relay_"}]}`)
	if err != nil || !c.Enabled || !c.Secrets || !c.Kinds["ssn"] || !c.Kinds["ip"] || c.Rules[0].Kind != "RELAY" {
		t.Fatalf("partial defaults not merged: %+v %v", c, err)
	}
	tooMany := privacy.DefaultConfig()
	tooMany.Words = make([]string, 257)
	for i := range tooMany.Words {
		tooMany.Words[i] = "word"
	}
	raw, _ := json.Marshal(tooMany)
	if _, err := privacy.ParseConfig(string(raw)); err == nil {
		t.Error("accepted too many words")
	}
}

func TestBuiltinRules(t *testing.T) {
	cases := []struct{ name, text, secret string }{
		{"bank-grouped", "card 4111-1111-1111-1111", "4111"},
		{"mac-hyphen", "device 02-AB-00-10-20-30", "02-AB"},
		{"private", "-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----", "-----BEGIN"},
		{"openai", "sk-proj-ABcDef012345678901234567890123456", "sk-proj-"},
		{"relay", "oc_sk_ABcDef012345678901234567890123456", "oc_sk_"},
		{"relay-letters", "oc_sk_AbCDefGHijKLmnOPqrSTuvWX", "oc_sk_"},
		{"ark", "ark-ABcDef012345678901234567890123456", "ark-"},
		{"github", "ghp_" + strings.Repeat("A9", 20), "ghp_"},
		{"cloudflare-user", "cfut_" + strings.Repeat("A9", 20), "cfut_"},
		{"cloudflare-account", "cfat_" + strings.Repeat("A9", 20), "cfat_"},
		{"cloudflare-global", "cfk_" + strings.Repeat("A9", 20), "cfk_"},
		{"cloudflare-oauth", "cfoat_" + strings.Repeat("A9", 20), "cfoat_"},
		{"cloudflare-origin", "v1.0-" + strings.Repeat("c", 16) + "-" + strings.Repeat("d", 40), "v1.0-"},
		{"cloudflare-tunnel", base64.StdEncoding.EncodeToString([]byte(`{"a":"account-for-test","t":"tunnel-for-test","s":"synthetic-secret"}`)), "eyJhIjoi"},
		{"cloudflare-header", "X-Auth-Key: " + strings.Repeat("c", 37), strings.Repeat("c", 37)},
		{"cloudflare-origin-header", "X-Auth-User-Service-Key: " + strings.Repeat("d", 40), strings.Repeat("d", 40)},
		{"email-in-pdf", "send invoices/lea" + "@acme.com.PDF", "@acme.com"},
		{"email-in-archive", "backup lea" + "@acme.com.tar.gz", "@acme.com"},
		{"aws", "AKIAIOSFODNN7EXAMPLE", "AKIA"},
		{"jwt", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abcDEF0123456789", "eyJ"},
		{"url", "postgres://alice:s3cr3tPass@db.local/db", "s3cr3tPass"},
		{"assignment", "API_KEY=AbC123dEf456GhI789", "AbC123"},
		{"header", "Authorization: Bearer opaque-token-value", "opaque-token-value"},
		{"cookie", "Cookie: session=opaquevalue123", "opaquevalue123"},
		{"letters", "secret: CorrectHorseBatteryStaple", "CorrectHorseBatteryStaple"},
		{"chinese", "我的密码是 786kih", "786kih"},
		{"traditional", "密碼：hunter2", "hunter2"},
		{"japanese", "パスワードは abc12345", "abc12345"},
		{"korean", "비밀번호는 abc12345", "abc12345"},
		{"numeric-key", "密钥为12231241", "12231241"},
		{"email", "Reach alice@mycompany.com please", "alice@mycompany.com"},
		{"phone", "手机号 13800138000", "13800138000"},
		{"id", "11010519491231002X", "11010519491231002X"},
		{"bank", "4111111111111111", "4111111111111111"},
		{"ssn", "321-54-9876", "321-54-9876"},
		{"passport", "Passport No: E12345678", "E12345678"},
		{"iban", "DE89370400440532013000", "DE89370400440532013000"},
		{"iban-spaced", "BE68 5390 0754 7034 THEN", "BE68 5390 0754 7034"},
		{"birthday", "生日：1990年5月12日", "1990年5月12日"},
		{"mac", "a4:5e:60:12:3b:4c", "a4:5e:60:12:3b:4c"},
		{"serial", "Serial number: C02X9AB12345", "C02X9AB12345"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession(t, privacy.NewEngine(), "test", enabled())
			out, err := s.MaskText(tc.text)
			if err != nil || strings.Contains(out, tc.secret) || !strings.Contains(out, "{{CCLOAD_") {
				t.Fatalf("did not mask %s: %q (%v)", tc.name, out, err)
			}
			if restored := s.RestoreText(out); restored != tc.text {
				t.Fatalf("restored %q, want %q", restored, tc.text)
			}
		})
	}
}

func TestFalsePositives(t *testing.T) {
	for _, text := range []string{
		"password=${PASSWORD}", "PRIVATE_KEY_PATH=~/.ssh/id_ed25519", "access_token = get_access_token_v2",
		"UI_PASSWORD= UI_ADDR=127.0.0.1:39117", "密码： --listen=127.0.0.1:39117",
		`access_token_expires_at: "2026-11-05T12:34:56.123+08:00"`, "令牌是 2026-11-05T12:34:56Z",
		"icon@2x.jpg icon@2x.zip logo@final.pdf lib@base.json", "cfut_" + strings.Repeat("c", 39), strings.Repeat("c", 64),
		base64.StdEncoding.EncodeToString([]byte(`{"a":"account-for-test","t":"ordinary data without a credential"}`)),
		"max_tokens=max_tokens_v3", "令牌是 300000 毫秒", "token.go:L643-669", `"jsonwebtoken": "9.2.0-beta1"`,
		"订单号 13800138000", "order_id=13800138000", "9f13800138000abc",
		"123-45-6789", "999-00-0000", "4111111111111112", "110105194912310021",
		"DOB: 1990-02-30", "release 1990-05-12", "00:00:00:00:00:00", "aa:bb:cc:dd:ee:ff",
		"DE89370400440532013001", "user@package.notarealtld", "sk-this-is-a-public-documentation-example",
		"{ key: 'blocked_requests', format: 'number' }", "labelKey: 'settings.runtimeMetrics.metric.privacyEnabled',", `"key": "dictionaryEntriesTotal"`,
	} {
		s := newSession(t, privacy.NewEngine(), "test", enabled())
		out, err := s.MaskText(text)
		if err != nil || out != text {
			t.Errorf("false positive %q -> %q (%v)", text, out, err)
		}
	}
}

/**
 * @brief 在固定合成语料上统计规则命中、误报及漏报，并校验遮蔽的位置与可还原性。
 * @param t 测试上下文。
 */
func TestMaskAccuracy(t *testing.T) {
	const learned = "gK7rQ2mT9wZ4"
	const uuidKey = "sk-6ce1a41b-67f9-4ff2-bac9-26d9b2fc3d60"
	const fieldValue = "buildTier42Nightly"
	const bearer = "opaque-token-value"
	const cookie = "aX28yWHvV9gPk"
	const card = "41111111" + "11111111"
	const masked = "<masked>"
	placeholder := regexp.MustCompile(`\{\{CCLOAD_[A-Z][A-Z0-9_]{0,23}_[a-f0-9]{16}\}\}`)
	cases := []struct{ name, text, want string }{
		{"known-between-han", "请用" + learned + "登录", "请用" + masked + "登录"},
		{"known-after-han", "请用" + learned, "请用" + masked},
		{"known-before-han", learned + "是旧值", masked + "是旧值"},
		{"identifier-prefix", "请用MY_" + learned + "登录", ""},
		{"identifier-suffix", "请用" + learned + "9登录", ""},
		{"han-word-boundary", "请用cobalt登录", ""},
		{"known-username-boundary", "请用oriontester登录", ""},
		{"bare-lowercase-uuid-key", "Keep " + uuidKey + " private.", "Keep " + masked + " private."},
		{"slug", "sk-hynix-platinum-p41-review", ""},
		{"password-starting-with-decimal", "password=3.14159rQ2mT9", "password=" + masked},
		{"token-starting-with-decimal", "token=1.24abc823fde", "token=" + masked},
		{"prerelease-version", `"jsonwebtoken": "9.2.0-beta1"`, ""},
		{"build-version", `"tokenserver": "v2.10.3+build.5"`, ""},
		{"postrelease-version", `"secretlibrary": "2.10.3.post2"`, ""},
		{"authorization-prose", "Authorization: Required for authenticated requests", ""},
		{"authorization-prose-short", "Authorization: Requires authentication.", ""},
		{"bearer-prose", "Authorization: Bearer tokens are supported", ""},
		{"cookie-prose", "Cookie: This header stores browser preferences", ""},
		{"cookie-pair-prose", "Cookie: name=value pairs are separated by semicolons", ""},
		{"bearer-variable", "Authorization: Bearer ${TOKEN}", ""},
		{"bearer-placeholder", "Authorization: Bearer <token>", ""},
		{"curl-bearer-variable", "curl -H \"Authorization: Bearer $" + "{ACCESS_TOKEN}\" https://example.com", ""},
		{"bearer-lowercase", "Authorization: Bearer qwertyuiopasdfgh", "Authorization: Bearer " + masked},
		{"curl-bearer", "curl -H 'Authorization: Bearer " + bearer + "' https://example.com", "curl -H 'Authorization: Bearer " + masked + "' https://example.com"},
		{"curl-bearer-unspaced", "curl -H\"Authorization: Bearer " + bearer + "\" https://example.com", "curl -H\"Authorization: Bearer " + masked + "\" https://example.com"},
		{"curl-bearer-doc-placeholder", "curl -H \"Authorization: Bearer YOUR_API_KEY\" https://api.example.com/v1/models", ""},
		{"bearer-doc-placeholder", "Authorization: Bearer ACCESS_TOKEN", ""},
		{"bearer-doc-placeholder-lower", "Authorization: Bearer your-api-key-here", ""},
		{"basic-doc-placeholder", "Authorization: Basic base64(user:pass)", ""},
		{"cookie-doc-placeholder", "Cookie: session=YOUR_SESSION_ID", ""},
		{"curl-multiple-headers", "curl --header=\"Authorization: Bearer " + bearer + "\" -H 'Cookie: SID = " + cookie + "'", "curl --header=\"Authorization: Bearer " + masked + "\" -H 'Cookie: SID = " + masked + "'"},
		{"verbose-bearer", "> authorization: Bearer " + bearer + "\r\n> User-Agent: curl", "> authorization: Bearer " + masked + "\r\n> User-Agent: curl"},
		{"bearer-with-comment", "Authorization: Bearer " + bearer + " # Use only here", "Authorization: Bearer " + masked + " # Use only here"},
		{"short-bearer", "Authorization: Bearer A9", "Authorization: " + masked},
		{"authorization-opaque", "Authorization: bX9mQp4zT7", "Authorization: " + masked},
		{"basic", "Authorization: Basic dGVzdDpzYW1wbGU=", "Authorization: Basic " + masked},
		{"curl-digest", "curl -H \"Authorization: Digest username=\\\"dummy\\\", response=\\\"decaf0234abc\\\"\"", "curl -H \"Authorization: " + masked + "\""},
		{"digest", `Authorization: Digest username="dummy", response="decaf0234abc"`, "Authorization: " + masked},
		{"digest spaced", `Authorization: Digest username = "dummy", response = "decaf0234abc"`, "Authorization: " + masked},
		{"cookie-pairs", "Cookie: SID = " + cookie + "; session=" + fieldValue, "Cookie: SID = " + masked + "; session=" + masked},
		{"cookie-value-containing-equals", "Cookie: SID=Z2F0ZXdheQ==", "Cookie: SID=" + masked},
		{"cookie-variable", "Cookie: SID = $" + "{SESSION}; xsrf = " + cookie, "Cookie: SID = $" + "{SESSION}; xsrf = " + masked},
		{"set-cookie", "< Set-Cookie: SID = \"" + cookie + "\"; Path=/; Secure; HttpOnly; SameSite=Lax", "< Set-Cookie: SID = \"" + masked + "\"; Path=/; Secure; HttpOnly; SameSite=Lax"},
		{"set-cookie-expires", "Set-Cookie: SID=; Expires=Wed, 09 Jun 2021 10:18:14 GMT; Path=/; Max-Age=0", ""},
		{"short-cookie", "Cookie: SID=A9", "Cookie: " + masked},
		{"prompt-cache-key", "PROMPT_CACHE_KEY=" + fieldValue, ""},
		{"sort-key", "SORT_KEY=" + fieldValue, ""},
		{"public-key", "PUBLIC_KEY=" + fieldValue, ""},
		{"generic-key", "SIGNING_KEY=" + fieldValue, "SIGNING_KEY=" + masked},
		{"flag-spaced", `tool --password ` + cookie + ` --verbose`, `tool --password ` + masked + ` --verbose`},
		{"flag-quoted", `tool --api-key "` + cookie + `" run`, `tool --api-key "` + masked + `" run`},
		{"mysql-attached-password", `mysql -h db -uroot -p` + cookie + ` app`, `mysql -h db -uroot -p` + masked + ` app`},
		{"sshpass", `sshpass -p ` + cookie + ` ssh host`, `sshpass -p ` + masked + ` ssh host`},
		{"curl-user", `curl -u admin:` + cookie + ` https://example.com`, `curl -u admin:` + masked + ` https://example.com`},
		{"sql-identified-by", `CREATE USER app IDENTIFIED BY '` + cookie + `';`, `CREATE USER app IDENTIFIED BY '` + masked + `';`},
		{"named-json-value", `{"name": "DB_PASSWORD", "value": "` + cookie + `"}`, `{"name": "DB_PASSWORD", "value": "` + masked + `"}`},
		{"named-yaml-value", "- name: DB_PASSWORD\n  value: " + cookie + "\n", "- name: DB_PASSWORD\n  value: " + masked + "\n"},
		{"go-short-assignment", `apiKey := "` + cookie + `"`, `apiKey := "` + masked + `"`},
		{"map-index-assignment", `config["password"] = "` + cookie + `"`, `config["password"] = "` + masked + `"`},
		{"getenv-default", `os.getenv("DB_PASSWORD", "` + cookie + `")`, `os.getenv("DB_PASSWORD", "` + masked + `")`},
		{"xml-element", `<password>` + cookie + `</password>`, `<password>` + masked + `</password>`},
		{"markdown-bold-label", `**Password:** ` + cookie + ` for staging`, `**Password:** ` + masked + ` for staging`},
		{"markdown-code-value", "Password: `" + cookie + "`", "Password: `" + masked + "`"},
		{"markdown-row", `| Password | ` + cookie + ` |`, `| Password | ` + masked + ` |`},
		{"markdown-column", "| user | password |\n| --- | --- |\n| app | " + cookie + " |\n", "| user | password |\n| --- | --- |\n| app | " + masked + " |\n"},
		{"password-prose", `the password for staging is ` + cookie + `.`, `the password for staging is ` + masked + `.`},
		{"password-leading-symbol", `password=` + "$" + cookie + "#7", `password=` + masked},
		{"password-variable", "password=$" + cookie, ""},
		{"password-leading-percent", `password=` + "%" + cookie, `password=` + masked},
		{"proxy-authorization", `Proxy-Authorization: Bearer ` + cookie, `Proxy-Authorization: Bearer ` + masked},
		{"har-header", `{"name":"Authorization","value":"Bearer ` + cookie + `"}`, `{"name":"Authorization","value":"Bearer ` + masked + `"}`},
		{"har-cookie", `"cookies":[{"name":"sid","value":"` + cookie + `"}]`, `"cookies":[{"name":"sid","value":"` + masked + `"}]`},
		{"url-password-containing-at", "postgres://app:p@ss@" + cookie + "@db.internal/app", "postgres://app:" + masked + "@db.internal/app"},
		{"google-access-token", "use ya29." + strings.Repeat("aB3_", 12) + " now", "use " + masked + " now"},
		{"google-refresh-token", "use 1//0" + strings.Repeat("aB3_", 12) + " now", "use " + masked + " now"},
		{"aws-sso-token", "use aoaAAAA" + strings.Repeat("aB3x", 20) + " now", "use " + masked + " now"},
		{"flag-variable", `tool --password "$DB_PASSWORD" --verbose`, ""},
		{"flag-followed-by-flag", `tool --token --verbose`, ""},
		{"mysql-database-name", `mysql -u root -p production2024`, ""},
		{"header-name-list", `[]string{"Authorization", "X-Api-Key"}`, ""},
		{"named-json-reference", `{"name": "DB_PASSWORD", "value": "${DB_PASSWORD}"}`, ""},
		{"getenv", `password := os.Getenv("DB_PASSWORD")`, ""},
		{"markdown-description", `| password | required, 8-64 characters |`, ""},
		{"password-policy-prose", `the password is required before 2026`, ""},
		{"character-class", "token=A-Za-z" + "0-9+/=", ""},
		{"character-class-quoted", `"token": "A-Za-z` + `0-9_-"`, ""},
		{"encoding-alphabet", `secret = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"`, ""},
		{"page-cursor", `"nextPageToken": "` + cookie + `"`, ""},
		{"page-cursor-query", `sort=api_key&page_token=` + cookie, ""},
		{"token-price", `cost_per_token = 1.5e-06*1000`, ""},
		{"token-decimals", `tokenAmount = 10^decimals`, ""},
		{"order-number", `订单号：` + card, ""},
		{"tracking-number", `tracking number: ` + card, ""},
		{"card-number", "card " + card, "card " + masked},
		{"tokenizer-api-key", "tokenizer_api_key=" + cookie, "tokenizer_api_key=" + masked},
		{"tokenizer-name", "tokenizer=" + cookie, ""},
		{"async-token", "async_token=" + cookie, "async_token=" + masked},
		{"async-token-camel", `"asyncToken": "` + cookie + `"`, `"asyncToken": "` + masked + `"`},
		{"sync-token", `"nextSyncToken": "` + cookie + `"`, ""},
		{"quoted-trailing-symbols", `config["password"] = "` + cookie + `!)"`, `config["password"] = "` + masked + `"`},
		{"quoted-trailing-stars", `os.getenv("DB_PASSWORD", "` + cookie + `***")`, `os.getenv("DB_PASSWORD", "` + masked + `")`},
		{"command-stops-at-separator", `mysql -uroot -p` + cookie + `;echo done`, `mysql -uroot -p` + masked + `;echo done`},
		{"command-quoted-separator", `curl -H 'Accept: a; b' -H"X-Mode: c&d" -u admin:` + cookie + ` https://example.com`, `curl -H 'Accept: a; b' -H"X-Mode: c&d" -u admin:` + masked + ` https://example.com`},
		{"command-continued-crlf", "Run curl first.\ndocker login \\\r\n  -u app \\\r\n  -p " + cookie + "\r\nthen -p other", "Run curl first.\ndocker login \\\r\n  -u app \\\r\n  -p " + masked + "\r\nthen -p other"},
		{"command-separate-lines", "说明\n无关段\ncurl \\\r\n -u admin:" + cookie + "\n无关段\nmysql -p" + fieldValue + "\n结束", "说明\n无关段\ncurl \\\r\n -u admin:" + masked + "\n无关段\nmysql -p" + masked + "\n结束"},
		{"command-continued-line", "docker login \\\n  -u app \\\n  -p " + cookie, "docker login \\\n  -u app \\\n  -p " + masked},
		{"port-after-login", `docker login && docker run -p 8080:80 nginx`, ""},
		{"port-after-login-prose", `run docker login then docker run -p 127.0.0.1:8080:80 nginx`, ""},
		{"directory-after-mysql", `mysql -h db && mkdir -p build/out1`, ""},
		{"option-after-redis", `redis-cli ping && ls -a somedir1`, ""},
		{"user-after-curl", `curl https://example.com && docker run -u root:wheel1 img`, ""},
		{"markdown-header-neighbor", "| Password | Region2026 |\n| --- | --- |\n| " + cookie + " | west |\n", "| Password | Region2026 |\n| --- | --- |\n| " + masked + " | west |\n"},
		{"markdown-header-without-values", "| Password | Region2026 |\n| --- | --- |\n| ask the owner | west |\n", ""},
		{"known-card-as-order", "card " + card + "\norder_id: " + card, "card " + masked + "\norder_id: " + card},
		{"url-password-punctuation", "postgres://app:" + cookie + "@x,y(z)@db.internal/app", "postgres://app:" + masked + "@db.internal/app"},
		{"url-host-list", "mongodb://app:" + cookie + "@db1:27017,db2:27017/app", "mongodb://app:" + masked + "@db1:27017,db2:27017/app"},
		{"cookie-leading-dollar", `Cookie: theme=dark; sid=$` + cookie + `!`, `Cookie: ` + masked + `; sid=` + masked},
		{"cookie-short-paired", `{"name":"Cookie","value":"SID=A9"}`, `{"name":"Cookie","value":"` + masked + `"}`},
		{"password-inner-dollar", `password='` + cookie + `-$ABC9x2!'`, `password='` + masked + `'`},
		{"variable-join", `cache_token=go1-$RUNNER_OS-$RUNNER_ARCH`, ""},
		{"tokenizer-query", `sort=api_key&tokenizer=cl100k_base`, ""},
		{"flag-stops-at-separator", `docker login --password ` + cookie + `;echo done`, `docker login --password ` + masked + `;echo done`},
		{"curl-quoted-space", `curl -u 'admin:` + cookie + ` more42' https://example.com`, `curl -u 'admin:` + masked + `' https://example.com`},
		{"curl-quoted-password", `curl -u admin:'` + cookie + `' https://example.com`, `curl -u admin:'` + masked + `' https://example.com`},
		{"curl-password-apostrophe", `curl -u "admin:Mary's` + cookie + `!" https://example.com`, `curl -u "admin:` + masked + `" https://example.com`},
		{"curl-email-user", `curl -u 'dev` + `@corp-mail.io:` + cookie + `'`, `curl -u '` + masked + `:` + masked + `'`},
		{"option-quoted-space", `docker login --password "` + cookie + ` more42"`, `docker login --password "` + masked + `"`},
		{"option-leading-dash", `docker login --password -a` + cookie + `x`, `docker login --password ` + masked},
		{"option-leading-dash-symbol", `docker login --password "-` + `summer2026!"`, `docker login --password "` + masked + `"`},
		{"option-quoted-apostrophe", `docker login --password "` + cookie + `'s more!"`, `docker login --password "` + masked + `"`},
		{"option-quoted-usage", `run with --token "use 16 chars or more"`, ""},
		{"yaml-quoted-space", "- name: DB_PASSWORD\n  value: \"Blue " + cookie + "\"\n", "- name: DB_PASSWORD\n  value: \"" + masked + "\"\n"},
		{"yaml-flag-quoted-space", "args:\n  - --password\n  - \"" + cookie + " more42\"\n", "args:\n  - --password\n  - \"" + masked + "\"\n"},
		{"yaml-flag-next-option", "args:\n  - --password\n  - \"--port=3306\"\n", ""},
		{"har-cookie-escaped-slash", `{"cookies":[{"name":"sid","value":"` + cookie + `\/x"}]}`, `{"cookies":[{"name":"sid","value":"` + masked + `"}]}`},
		{"mongo-single-port", `docker run --name mongo -p 27017 mongo`, ""},
		{"option-equals-quoted-space", `docker login --password="Blue ` + cookie + `"`, `docker login --password="` + masked + `"`},
		{"code-quoted-space", `password := "Blue ` + cookie + `"`, `password := "` + masked + `"`},
		{"code-quoted-apostrophe", `config["password"] = "` + cookie + `'sWorld!"`, `config["password"] = "` + masked + `"`},
		{"json-pair-quoted-space", `{"name":"DB_PASSWORD","value":"Blue ` + cookie + `"}`, `{"name":"DB_PASSWORD","value":"` + masked + `"}`},
		{"password-hint-text", `{"password": "At least 8 characters", "newPassword": "Use 8–64 letters & digits"}`, ""},
		{"password-hint-range", `{"password": "Must be 12-128 characters", "newPassword": "请输入 8-16位字母和数字"}`, ""},
		{"password-hint-name", `{"password": "Enter your Windows11, OAuth2.0 or 16-byte password"}`, ""},
		{"yaml-flag-quoted-short", "args:\n  - --password\n  - \"" + "Pass" + "123\"\n", "args:\n  - --password\n  - \"" + masked + "\"\n"},
		{"yaml-value-leading-dash", "- name: DB_PASSWORD\n  value: \"-" + "summer2026\"\n", "- name: DB_PASSWORD\n  value: \"" + masked + "\"\n"},
		{"cookie-template", `Cookie: sid={{tokenBase64}}; lang={v2Beta64}`, ""},
		{"option-user-mysql", `docker login -u mysql --password ` + cookie, `docker login -u mysql --password ` + masked},
		{"option-array-next-option", `["mysql","--password","--port=3306","app"]`, ""},
		{"mongo-password", `mongo -u app -p ` + cookie, `mongo -u app -p ` + masked},
		{"mongo-port-range", `docker run --name mongo -p 27017-27019:27017-27019 mongo`, ""},
		{"password-inner-variable", `password='` + cookie + `-$USA_2026!'`, `password='` + masked + `'`},
		{"har-cookie-unicode-escape", `"{\"cookies\":[{\"name\":\"a\",\"value\":\"first\u0026second\"},{\"name\":\"sid\",\"value\":\"` + cookie + `\"}]}"`, `"{\"cookies\":[{\"name\":\"a\",\"value\":\"` + masked + `\"},{\"name\":\"sid\",\"value\":\"` + masked + `\"}]}"`},
		{"yaml-flag-value", "args:\n  - --password\n  - " + cookie + "\n", "args:\n  - --password\n  - " + masked + "\n"},
		{"har-cookie-bracket", `{"cookies":[{"name":"a","value":"x]"},{"name":"sid","value":"` + cookie + `]X"}],"n":["value"]}`, `{"cookies":[{"name":"a","value":"x]"},{"name":"sid","value":"` + masked + `"}],"n":["value"]}`},
		{"har-cookie-escaped", `"{\"cookies\":[{\"name\":\"a]\\\"b\",\"value\":\"` + cookie + `\"}],\"n\":[{\"value\":\"` + fieldValue + `\"}]}"`, `"{\"cookies\":[{\"name\":\"a]\\\"b\",\"value\":\"` + masked + `\"}],\"n\":[{\"value\":\"` + fieldValue + `\"}]}"`},
		{"markdown-escaped-pipe", "| user | password |\n| --- | --- |\n| dev\\|Region2026 | " + cookie + " |\n", "| user | password |\n| --- | --- |\n| dev\\|Region2026 | " + masked + " |\n"},
		{"markdown-cell-symbols", "| password |\n| --- |\n| `*" + cookie + "!` |\n", "| password |\n| --- |\n| `" + masked + "` |\n"},
		{"html-trailing-stars", `Password: <code>` + cookie + `***</code>`, `Password: <code>` + masked + `</code>`},
		{"url-password-semicolon", "postgres://app:ab@cd;ef12@db/app", "postgres://app:" + masked + "@db/app"},
		{"known-ascii-boundary", "Value: " + learned, "Value: " + masked},
	}
	cfg := enabled()
	cfg.Kinds["home"] = true
	cfg.Words = []string{"cobalt"}
	cfg.WordsWhole = true
	var truePositives, trueNegatives, falsePositives, falseNegatives int
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine := privacy.NewEngine()
			seed := newSession(t, engine, "caller", cfg)
			for _, line := range []string{"password=" + learned, "/home/oriontester/file"} {
				if got, err := seed.MaskText(line); err != nil || got == line {
					t.Fatalf("seed %q = %q, %v", line, got, err)
				}
			}
			s := newSession(t, engine, "caller", cfg)
			got, err := s.MaskText(tc.text)
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			switch {
			case want != "" && got != tc.text:
				truePositives++
			case want != "":
				falseNegatives++
			case got != tc.text:
				falsePositives++
			default:
				trueNegatives++
			}
			if want == "" {
				want = tc.text
			}
			if shape := placeholder.ReplaceAllString(got, masked); shape != want {
				t.Errorf("masked shape = %q, want %q", shape, want)
			}
			if restored := s.RestoreText(got); restored != tc.text {
				t.Errorf("restored = %q, want %q", restored, tc.text)
			}
		})
	}
	t.Logf("synthetic samples: %d true positives, %d true negatives, %d false positives, %d false negatives", truePositives, trueNegatives, falsePositives, falseNegatives)
}

/**
 * @brief 验证鉴权头示例中的凭据可跨轮遮蔽，且字典按 Token 隔离。
 * @param t 测试上下文。
 */
func TestKnownHeaderCredentialsRemainCallerScoped(t *testing.T) {
	const bearer = "aA79wqP29gH438tj"
	const sessionCookie = "eFn83DDs5bR4ga"
	const secondaryCookie = "wP8BzpVujwUP28"
	const shortCookie = "A9"
	const first = "Authorization: Bearer " + bearer + "\nCookie: SessionID=" + sessionCookie + "; Second=" + secondaryCookie + "; SID=" + shortCookie
	const next = "值为" + bearer + "，" + sessionCookie + " 和 " + secondaryCookie + "，状态 " + shortCookie

	engine := privacy.NewEngine()
	initial := newSession(t, engine, "caller", enabled())
	masked, err := initial.MaskText(first)
	if err != nil || masked == first {
		t.Fatalf("seed was not masked: %q (%v)", masked, err)
	}
	if restored := initial.RestoreText(masked); restored != first {
		t.Fatalf("restored seed = %q, want %q", restored, first)
	}

	same := newSession(t, engine, "caller", enabled())
	masked, err = same.MaskText(next)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{bearer, sessionCookie, secondaryCookie} {
		if strings.Contains(masked, value) {
			t.Errorf("same caller leaked %q: %q", value, masked)
		}
	}
	if !strings.HasSuffix(masked, "状态 "+shortCookie) {
		t.Errorf("same caller masked short value outside a header: %q", masked)
	}
	if restored := same.RestoreText(masked); restored != next {
		t.Fatalf("same caller restored = %q, want %q", restored, next)
	}

	other := newSession(t, engine, "other", enabled())
	if got, err := other.MaskText(next); err != nil || got != next {
		t.Errorf("other caller = %q (%v)", got, err)
	}
	if got := other.RestoreText(masked); got != masked {
		t.Errorf("other caller restored credentials: %q", got)
	}
}

/**
 * @brief 验证正文的历史凭据占位符按调用方复用，新的调用方不继承原值。
 * @param t 测试上下文。
 */
func TestKnownASCIIValueRemainsCallerScoped(t *testing.T) {
	const credential = "gK7rQ2mT9wZ4"
	engine := privacy.NewEngine()
	seed := newSession(t, engine, "caller", enabled())
	first, err := seed.MaskText("password=" + credential)
	if err != nil || first == "password="+credential {
		t.Fatalf("seed = %q, %v", first, err)
	}
	const text = "请用" + credential + "登录"
	same := newSession(t, engine, "caller", enabled())
	if got, err := same.MaskText(text); err != nil || got != "请用"+strings.TrimPrefix(first, "password=")+"登录" {
		t.Fatalf("same caller = %q, %v", got, err)
	}
	other := newSession(t, engine, "other", enabled())
	if got, err := other.MaskText(text); err != nil || got != text {
		t.Fatalf("other caller = %q, %v", got, err)
	}
}

/**
 * @brief 验证普通单词密码只在凭据上下文遮蔽，不改写同一调用方的其他正文，有辨识度的凭据仍跨轮遮蔽。
 * @param t 测试上下文。
 */
func TestOrdinaryWordCredentialsStayContextual(t *testing.T) {
	for _, tc := range []struct {
		value  string
		reused bool
	}{
		{"demo", false}, {"13306", false}, {"sample_config", false},
		{"application_password", false}, {"production-database.primary", false}, {"admin123", true}, {"application_password1", true},
		{"horse7battery", true}, {"p@ssphrase", true}, {"correcthorsebatterystaple", true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			engine := privacy.NewEngine()
			prose := "run " + tc.value + " now"
			dsn := "postgres://app:" + strings.ReplaceAll(tc.value, "@", "%40") + "@127.0.0.1:5432/db"
			label := "密码：" + tc.value
			for _, text := range []string{dsn, label} {
				s := newSession(t, engine, "caller", enabled())
				got, err := s.MaskText(text)
				if err != nil || got == text || s.RestoreText(got) != text {
					t.Fatalf("contextual mask of %q = %q, %v", text, got, err)
				}
			}
			got, err := newSession(t, engine, "caller", enabled()).MaskText(prose)
			if err != nil || (got != prose) != tc.reused {
				t.Fatalf("prose = %q, %v; want masked=%t", got, err, tc.reused)
			}
		})
	}
}

/**
 * @brief 对结构化工具参数保留业务 Key 和依赖版本，并继续遮蔽凭据。
 * @param t 测试上下文。
 */
func TestNamedSecretsPreservePlainKeysAndVersions(t *testing.T) {
	const body = `{"arguments":{"PROMPT_CACHE_KEY":"buildTier42Nightly","SORT_KEY":"sortTier42Nightly","PUBLIC_KEY":"deviceTier42Nightly","jsonwebtoken":"9.2.0-beta1","SIGNING_KEY":"Qx9s7L3pDf8T","password":"3.14159rQ2mT9"}}`
	s := newSession(t, privacy.NewEngine(), "named-secret", enabled())
	masked, err := s.MaskJSON([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	var got, original struct {
		Arguments map[string]string
	}
	if err := json.Unmarshal(masked, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(body), &original); err != nil {
		t.Fatal(err)
	}
	for key, value := range original.Arguments {
		masked := got.Arguments[key]
		if key == "SIGNING_KEY" || key == "password" {
			if masked == value || s.RestoreText(masked) != value {
				t.Errorf("%s = %q; want a restorable placeholder", key, masked)
			}
		} else if masked != value {
			t.Errorf("%s = %q, want %q", key, masked, value)
		}
	}
}

func TestOptionalKindsAndWords(t *testing.T) {
	cfg := enabled()
	text := "/Users/alicechen/project alicechen@work-machine:~$ 45.76.12.34 s3://company-prod-archive"
	s := newSession(t, privacy.NewEngine(), "test", cfg)
	out, err := s.MaskText(text)
	if err != nil || out != text {
		t.Fatalf("optional categories enabled by default: %q %v", out, err)
	}
	for _, kind := range []string{"home", "userhost", "ip", "bucket"} {
		cfg.Kinds[kind] = true
	}
	s = newSession(t, privacy.NewEngine(), "test", cfg)
	out, err = s.MaskText(text)
	for _, value := range []string{"alicechen", "work-machine", "45.76.12.34", "company-prod-archive"} {
		if err != nil || strings.Contains(out, value) {
			t.Errorf("optional category did not mask %s: %q %v", value, out, err)
		}
	}
	for _, text := range []string{"10.0.0.1", "127.0.0.1", "203.0.113.42", "8.8.8.8", "version 45.76.12.34", "git@github.com:~/", "s3://my-bucket"} {
		fresh := newSession(t, privacy.NewEngine(), "test", cfg)
		out, err := fresh.MaskText(text)
		if err != nil || out != text {
			t.Errorf("optional false positive %q -> %q %v", text, out, err)
		}
	}
	cfg.Words = []string{"Acme", "项目甲"}
	cfg.WordsAnyCase, cfg.WordsWhole = true, true
	cfg.Allow = []string{"ACME"}
	s = newSession(t, privacy.NewEngine(), "test", cfg)
	out, err = s.MaskText("acme acmeOther 项目甲 项目甲乙")
	if err != nil || !strings.HasPrefix(out, "acme acmeOther {{CCLOAD_WORD_") || !strings.HasSuffix(out, " 项目甲乙") {
		t.Fatalf("word/allow mismatch: %q %v", out, err)
	}
	cfg.Rules = []privacy.Rule{{Kind: "RELAY", Prefix: "relay_"}, {Kind: "LOCAL", Regex: `local=([A-Z0-9]{8})`}}
	s = newSession(t, privacy.NewEngine(), "test", cfg)
	out, err = s.MaskText("relay_ABCDEF123456 local=ABCD1234")
	if err != nil || strings.Contains(out, "ABCDEF123456") || !strings.Contains(out, "local={{CCLOAD_LOCAL_") {
		t.Fatalf("custom rules mismatch %q %v", out, err)
	}
}

func TestScopeStabilitySnapshotAndConcurrentUse(t *testing.T) {
	e := privacy.NewEngine()
	cfg := enabled()
	cfg.Words = []string{"ProjectSecret"}
	s := newSession(t, e, "token-a", cfg)
	cfg.Words[0] = "changed"
	cfg.Kinds["ssn"] = false
	first, err := s.MaskText("ProjectSecret password=S3cr3tPass123")
	if err != nil || strings.Contains(first, "ProjectSecret") {
		t.Fatal("session did not snapshot configuration")
	}
	same := newSession(t, e, "token-a", enabled())
	second, _ := same.MaskText("password=S3cr3tPass123")
	if !strings.Contains(first, strings.TrimPrefix(second, "password=")) {
		t.Fatal("same scope changed placeholder")
	}
	if same.RestoreText(first) != "ProjectSecret password=S3cr3tPass123" {
		t.Fatal("new session lost prior mapping")
	}
	other := newSession(t, e, "token-b", enabled())
	third, _ := other.MaskText("password=S3cr3tPass123")
	if third == second || other.RestoreText(first) != first {
		t.Fatal("scope mappings leaked")
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			out, err := same.MaskText("password=S3cr3tPass123")
			if err != nil || out != second || same.RestoreText(out) != "password=S3cr3tPass123" {
				t.Error("concurrent mapping failed")
			}
		})
	}
	wg.Wait()
	// Mapping is reused when a later message no longer labels the secret.
	out, err := same.MaskText("use S3cr3tPass123 again")
	if err != nil || strings.Contains(out, "S3cr3tPass123") {
		t.Fatalf("known secret leaked %q %v", out, err)
	}
}

/**
 * @brief 验证输出只能还原当前调用方的完整占位符，兼容模型改写的括号、空格和大小写。
 * @param t 测试上下文。
 */
func TestRestoreResponsePlaceholderVariants(t *testing.T) {
	engine := privacy.NewEngine()
	cfg := enabled()
	const secret = "4242424242424242"
	owner := newSession(t, engine, "owner", cfg)
	other := newSession(t, engine, "other", cfg)
	token, err := owner.MaskText(secret)
	if err != nil || !strings.HasPrefix(token, "{{CCLOAD_BANK_CARD_") {
		t.Fatalf("MaskText = %q, %v", token, err)
	}
	if _, err := other.MaskText(secret); err != nil {
		t.Fatal(err)
	}
	body := token[2 : len(token)-2]
	phrase := func(value string) string { return "返还 (" + value + ")。" }
	for _, tc := range []struct{ name, input, want string }{
		{"spaces", "{{ " + body + " }}", secret},
		{"single braces", "{" + body + "}", secret},
		{"bare", body, secret},
		{"lowercase", strings.ToLower(token), secret},
		{"identifier prefix", "prefix_" + body, "prefix_" + body},
		{"identifier suffix", body + "_suffix", body + "_suffix"},
		{"unknown", "{ccload_word_0123456789abcdef}", "{ccload_word_0123456789abcdef}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, want := phrase(tc.input), phrase(tc.want)
			if got := owner.RestoreText(input); got != want {
				t.Errorf("RestoreText = %q, want %q", got, want)
			}
			wire := fmt.Appendf(nil, `{"content":%q}`, input)
			out, err := owner.RestoreJSON(wire)
			if err != nil || gjson.GetBytes(out, "content").Str != want {
				t.Errorf("RestoreJSON = %s, %v, want content %q", out, err, want)
			}
			if got := other.RestoreText(input); got != input {
				t.Errorf("RestoreText in another scope = %q, want %q", got, input)
			}
		})
	}
	t.Run("JSON Unicode escapes", func(t *testing.T) {
		lower := strings.ToLower(body)
		wire := []byte(`{"content":"\u007b\u007b\u0063` + lower[1:] + `\u007d\u007d"}`)
		out, err := owner.RestoreJSON(wire)
		if err != nil || !json.Valid(out) || gjson.GetBytes(out, "content").Str != secret {
			t.Fatalf("RestoreJSON = %s, %v, want content %q", out, err, secret)
		}
	})
}

func TestJSONProtocolBoundaryAndRestoreEscaping(t *testing.T) {
	cfg := enabled()
	cfg.Words = []string{"my_model", "my_function", "enum_value", "secretname"}
	s := newSession(t, privacy.NewEngine(), "test", cfg)
	body := []byte(`{"model":"my_model","messages":[{"role":"user","content":"alice@company.com my_model"},{"role":"assistant","tool_calls":[{"id":"my_function","type":"function","function":{"name":"my_function","arguments":"{\"name\":\"secretname\",\"api_key\":\"opaque-key-value\",\"mode\":\"enum_value\"}"}}]}],"tools":[{"type":"function","function":{"name":"my_function","description":"alice@company.com","parameters":{"type":"object","properties":{"secretname":{"type":"string","enum":["enum_value"],"description":"alice@company.com"}}}}}],"signature":"alice@company.com","encrypted_content":"alice@company.com","image_url":{"url":"https://img/alice@company.com"},"n":12345678901234567890}`)
	out, err := s.MaskJSON(body)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["model"] != "my_model" || doc["signature"] != "alice@company.com" || doc["encrypted_content"] != "alice@company.com" {
		t.Fatal("protocol fields changed")
	}
	tools := doc["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if tools["name"] != "my_function" || tools["description"] == "alice@company.com" {
		t.Fatal("tool definition handling failed")
	}
	props := tools["parameters"].(map[string]any)["properties"].(map[string]any)
	if props["secretname"].(map[string]any)["enum"].([]any)[0] != "enum_value" {
		t.Fatal("schema enum changed")
	}
	messages := doc["messages"].([]any)
	fn := messages[1].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	var args map[string]any
	if err := json.Unmarshal([]byte(fn["arguments"].(string)), &args); err != nil {
		t.Fatal(err)
	}
	if fn["name"] != "my_function" || args["name"] == "secretname" || args["api_key"] == "opaque-key-value" {
		t.Fatal("tool arguments were not masked")
	}
	restored, err := s.RestoreJSON(out)
	if err != nil {
		t.Fatal(err)
	}
	var want, got any
	if err := json.Unmarshal(body, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(restored, &got); err != nil {
		t.Fatal(err)
	}
	// Embedded JSON string formatting is not part of the tool contract.
	var wantDoc, gotDoc map[string]any
	_ = json.Unmarshal(body, &wantDoc)
	_ = json.Unmarshal(restored, &gotDoc)
	normalizeArguments(t, wantDoc)
	normalizeArguments(t, gotDoc)
	want, got = wantDoc, gotDoc
	wantJSON, _ := json.Marshal(want)
	gotJSON, _ := json.Marshal(got)
	if string(wantJSON) != string(gotJSON) {
		t.Fatalf("JSON restore changed content: %s", restored)
	}
	if !strings.Contains(string(out), "12345678901234567890") {
		t.Fatal("numeric literal rounded")
	}

	secret := "a\"b\\c\nvalue"
	cfg = enabled()
	cfg.Rules = []privacy.Rule{{Kind: "SECRET", Regex: `(?s)secret=(.+)`}}
	s = newSession(t, privacy.NewEngine(), "escaping", cfg)
	maskedWithLabel, err := s.MaskText("secret=" + secret)
	masked := strings.TrimPrefix(maskedWithLabel, "secret=")
	if err != nil {
		t.Fatal(err)
	}
	inner, _ := json.Marshal(map[string]string{"value": masked})
	outer, _ := json.Marshal(map[string]string{"arguments": string(inner)})
	restored, err = s.RestoreJSON(outer)
	if err != nil {
		t.Fatal(err)
	}
	var response map[string]string
	if err := json.Unmarshal(restored, &response); err != nil {
		t.Fatal(err)
	}
	var nested map[string]string
	if err := json.Unmarshal([]byte(response["arguments"]), &nested); err != nil || nested["value"] != secret {
		t.Fatalf("unsafe arguments restoration %s %v", restored, err)
	}
	fragment, _ := json.Marshal(map[string]string{"type": "response.function_call_arguments.delta", "delta": masked})
	restored, err = s.RestoreJSON(fragment)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(restored, &response); err != nil {
		t.Fatal(err)
	}
	assembled := `{"value":"` + response["delta"] + `"}`
	if err := json.Unmarshal([]byte(assembled), &nested); err != nil || nested["value"] != secret {
		t.Fatalf("unsafe fragment restoration %s %v", assembled, err)
	}
	unchanged := []byte(`{ "arguments": "{\"value\":\"already restored\"}", "n": 1e999 }`)
	nochange, err := s.RestoreJSON(unchanged)
	if err != nil || string(nochange) != string(unchanged) {
		t.Fatal("unmodified JSON reencoded")
	}
	if _, err := s.MaskJSON([]byte(`{"broken":`)); err == nil {
		t.Fatal("invalid JSON sent as plaintext")
	}
}

func TestCapacityFailsClosed(t *testing.T) {
	cfg := enabled()
	cfg.Rules = []privacy.Rule{{Kind: "CUSTOM", Prefix: "local_"}}
	s := newSession(t, privacy.NewEngine(), "limit", cfg)
	var body strings.Builder
	for i := range 4097 {
		fmt.Fprintf(&body, "local_%08d ", i)
	}
	out, err := s.MaskText(body.String())
	if err == nil || out != "" {
		t.Fatal("capacity exhaustion returned plaintext")
	}

	// 无效匹配占满上限时，其后的凭据未经检查，不能原样外发。
	const count = 65537
	secret := "Q3zg" + "N92v"
	placeholder := regexp.MustCompile(`\{\{CCLOAD_[A-Z_]+_[0-9a-f]{16}\}\}`)
	words := enabled()
	words.Words, words.WordsWhole, words.WordsAnyCase = []string{"é"}, true, true
	for _, tc := range []struct {
		name string
		cfg  privacy.Config
		text string
		want string ///< 占位符统一替换为 X 后的结果，空表示应拒绝外发。
	}{
		{"url-passwords", enabled(), strings.Repeat("postgres://u:@h\n", count) + "postgres://u:" + secret + "@h", ""},
		{"har-cookies", enabled(), `{"cookies":[` + strings.Repeat(`{"value":"********"},`, count) + `{"value":"` + secret + secret + `"}]}`, ""},
		{"partial-words", words, strings.Repeat("née ", count) + "é", strings.Repeat("née ", count) + "X"},
		{"overlapping-names", enabled(), strings.Repeat("ENV API_KEY "+"R9n7zZkQ2v8x\n", 33000), strings.Repeat("ENV API_KEY X\n", 33000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := newSession(t, privacy.NewEngine(), "limit", tc.cfg).MaskText(tc.text)
			if (err != nil) != (tc.want == "") || placeholder.ReplaceAllString(got, "X") != tc.want {
				t.Fatalf("unexpected result: %d bytes, %v", len(got), err)
			}
		})
	}
}

func normalizeArguments(t *testing.T, value any) {
	t.Helper()
	switch item := value.(type) {
	case map[string]any:
		for key, v := range item {
			if key == "arguments" {
				if text, ok := v.(string); ok {
					var nested any
					if err := json.Unmarshal([]byte(text), &nested); err != nil {
						t.Fatal(err)
					}
					item[key] = nested
				}
			} else {
				normalizeArguments(t, v)
			}
		}
	case []any:
		for _, v := range item {
			normalizeArguments(t, v)
		}
	}
}

/**
 * @brief 空赋值后继续按下一个字段名判定，带等号的真实密钥仍可还原。
 * @param t 测试上下文。
 */
func TestEmptyAssignmentFollowedBySecret(t *testing.T) {
	for _, prefix := range []string{"UI_PASSWORD= UI_TOKEN=", "DB_PASS= DB_KEY=", "密码： token=", "token: ", "token= FIELD= token="} {
		const value = "syntheticAB123=="
		session := newSession(t, privacy.NewEngine(), "field", enabled())
		masked, err := session.MaskText(prefix + value)
		if err != nil || !strings.HasPrefix(masked, prefix+"{{CCLOAD_") || session.RestoreText(masked) != prefix+value {
			t.Errorf("%q: %s, %v", prefix, masked, err)
		}
	}
	for _, text := range []string{"password: hunter2=Xq9zLm", "PASSWORD: ROOT=Zx81kLp9"} {
		session := newSession(t, privacy.NewEngine(), "field", enabled())
		masked, err := session.MaskText(text)
		value := text[strings.Index(text, " ")+1:]
		if err != nil || strings.Contains(masked, value) || session.RestoreText(masked) != text {
			t.Errorf("%q: %s, %v", text, masked, err)
		}
	}
}

/**
 * @brief 工具负载内按用户数据脱敏，调用信封保真；到期时间不是凭据。
 * @param t 测试上下文。
 */
func TestToolCallPrivacyBoundaries(t *testing.T) {
	const marker = "synthetic-marker"
	const expiry = "2026-11-05T12:34:56.123+08:00"
	cfg := enabled()
	cfg.Words = []string{marker}
	for _, tc := range []struct{ event, field string }{
		{"mcp_tool_use", "input"}, {"server_tool_use", "input"}, {"function_call", "arguments"}, {"mcp_call", "arguments"},
		{"custom_tool_call", "input"}, {"local_shell_call", "action"}, {"shell_call", "action"}, {"computer_call", "action"}, {"apply_patch_call", "operation"},
	} {
		t.Run(tc.event, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{"type": tc.event, "id": marker, "name": marker, "server_name": marker, tc.field: map[string]string{
				"data": marker, "customer_id": marker, "access_token_expires_at": expiry, "password": "ordinaryvalue",
			}})
			if err != nil {
				t.Fatal(err)
			}
			session := newSession(t, privacy.NewEngine(), "tool", cfg)
			masked, err := session.MaskJSON(body)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"id", "name", "server_name"} {
				if gjson.GetBytes(masked, field).Str != marker {
					t.Errorf("protocol field %s changed", field)
				}
			}
			for _, field := range []string{"data", "customer_id", "password"} {
				if !strings.HasPrefix(gjson.GetBytes(masked, tc.field+"."+field).Str, "{{CCLOAD_") {
					t.Errorf("payload field %s was not masked", field)
				}
			}
			if gjson.GetBytes(masked, tc.field+".access_token_expires_at").Str != expiry {
				t.Error("expiry was masked")
			}
			restored, err := session.RestoreJSON(masked)
			if err != nil || string(restored) != string(body) {
				t.Fatalf("tool round trip: %s, %v", restored, err)
			}
		})
	}
	for _, tc := range []struct{ event, field string }{{"function_call", "arguments"}, {"function_call_output", "output"}} {
		payload := `{"token_expires_at":"` + expiry + `","token":"2026-11-05T12NotAnExpiry"}`
		body, err := json.Marshal(map[string]string{"type": tc.event, tc.field: payload})
		if err != nil {
			t.Fatal(err)
		}
		session := newSession(t, privacy.NewEngine(), "embedded", cfg)
		masked, err := session.MaskJSON(body)
		inner := gjson.GetBytes(masked, tc.field).Str
		if err != nil || gjson.Get(inner, "token_expires_at").Str != expiry || !strings.HasPrefix(gjson.Get(inner, "token").Str, "{{CCLOAD_") {
			t.Errorf("%s: %s, %v", tc.field, inner, err)
		}
	}
}

/**
 * @brief 验证工具负载中名称与值分开存放时，凭据被遮蔽而业务编号和游标保持原样。
 * @param t 测试上下文。
 */
func TestToolPayloadPairsNamesWithValues(t *testing.T) {
	const secret = "aX28yWHv" + "V9gPk"
	const card = "41111111" + "11111111"
	const order = "55555555" + "55554444"
	payload := `{"command":["mysql","--password","` + secret + `","--host","db"],` +
		`"env":[{"name":"DB_PASSWORD","value":"` + secret + `x"},{"name":"REGION","value":"ap-southeast-1"},{"name":"APP_PASSWORD","value":"` + secret + `!)"}],` +
		`"headers":[{"name":"Proxy-Authorization","value":"Bearer ` + secret + `y"},{"name":"Set-Cookie","value":"sid=` + secret + `z; Path=/"},{"name":"Cookie","value":"a=${A}; sid=` + secret + `v"}],` +
		`"cookies":[{"name":"sid","value":"` + secret + `u"},{"name":"theme","value":"dark"}],` +
		`"argv":["psql","--no-password","release2026"],"gap":["--password",null,"release2026"],` +
		`"tokenizer_api_key":"` + secret + `t","asyncToken":"` + secret + `s","tokenizer":"` + secret + `r",` +
		`"order_id":"` + order + `","nextPageToken":"` + secret + `w","card":"` + card + `"}`
	const shape = "<masked>"
	placeholder := regexp.MustCompile(`\{\{CCLOAD_[A-Z][A-Z0-9_]{0,23}_[a-f0-9]{16}\}\}`)
	hidden := map[string]string{
		"command.2": shape, "env.0.value": shape, "env.2.value": shape, "card": shape,
		"headers.0.value": "Bearer " + shape, "headers.1.value": "sid=" + shape + "; Path=/", "headers.2.value": "a=${A}; sid=" + shape,
		"cookies.0.value": shape, "tokenizer_api_key": shape, "asyncToken": shape,
	}
	kept := []string{"command.0", "command.1", "command.3", "command.4", "env.0.name", "env.1.value", "headers.0.name", "headers.1.name", "order_id", "nextPageToken", "cookies.1.value", "argv.2", "gap.2", "tokenizer"}
	for _, tc := range []struct{ event, field string }{{"function_call", "arguments"}, {"function_call_output", "output"}, {"mcp_tool_use", "input"}} {
		t.Run(tc.event, func(t *testing.T) {
			value := any(payload)
			if tc.event == "mcp_tool_use" {
				value = json.RawMessage(payload)
			}
			body, err := json.Marshal(map[string]any{"type": tc.event, tc.field: value})
			if err != nil {
				t.Fatal(err)
			}
			session := newSession(t, privacy.NewEngine(), "pairs", enabled())
			masked, err := session.MaskJSON(body)
			if err != nil {
				t.Fatal(err)
			}
			inner := gjson.GetBytes(masked, tc.field)
			if inner.Type == gjson.String {
				inner = gjson.Parse(inner.Str)
			}
			for path, want := range hidden {
				if got := placeholder.ReplaceAllString(inner.Get(path).Str, shape); got != want {
					t.Errorf("%s = %q, want %q", path, got, want)
				}
			}
			for _, path := range kept {
				if got, want := inner.Get(path).Str, gjson.Get(payload, path).Str; got != want {
					t.Errorf("%s = %q, want %q", path, got, want)
				}
			}
			restored, err := session.RestoreJSON(masked)
			if err != nil || string(restored) != string(body) {
				t.Fatalf("round trip: %s, %v", restored, err)
			}
		})
	}
}

/**
 * @brief 验证结构化字段与正文登记相同的原值：允许名单和拦截规则按完整凭据判断，已知号码在业务编号字段中保持原样。
 * @param t 测试上下文。
 */
func TestToolPayloadSecretsShareTextValues(t *testing.T) {
	const secret = "aX28yW" + "HvV9gPk"
	const card = "41111111" + "11111111"
	call := func(payload string) []byte {
		body, err := json.Marshal(map[string]any{"type": "function_call", "arguments": payload})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	header := call(`{"headers":[{"name":"Authorization","value":"Bearer ` + secret + `"}]}`)

	cfg := enabled()
	cfg.Allow, cfg.BlockKinds = []string{secret, secret + "***"}, []string{"SECRET", "PASSWORD"}
	allowed := newSession(t, privacy.NewEngine(), "allowed", cfg)
	for _, body := range [][]byte{header, call(`{"code":"config[\"password\"] = \"` + secret + `***\""}`)} {
		if got, err := allowed.MaskJSON(body); err != nil || string(got) != string(body) {
			t.Fatalf("allowed credential: %s, %v", got, err)
		}
	}
	cfg.Allow = nil
	if _, err := newSession(t, privacy.NewEngine(), "blocked", cfg).MaskJSON(header); !errors.Is(err, privacy.ErrBlocked) {
		t.Fatalf("blocked credential: %v", err)
	}

	session := newSession(t, privacy.NewEngine(), "known", enabled())
	if _, err := session.MaskJSON(header); err != nil {
		t.Fatal(err)
	}
	if got, err := session.MaskText("use " + secret + " again"); err != nil || strings.Contains(got, secret) {
		t.Fatalf("learned header credential: %q, %v", got, err)
	}
	if got, err := session.MaskText("card " + card); err != nil || strings.Contains(got, card) {
		t.Fatalf("card: %q, %v", got, err)
	}
	result := func(output string) []byte {
		body, err := json.Marshal(map[string]any{"type": "function_call_output", "output": output})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	for _, order := range [][]byte{call(`{"order_id":"` + card + `"}`), result(`{"\u8ba2\u5355\u53f7":"` + card + `"}`)} {
		if got, err := session.MaskJSON(order); err != nil || string(got) != string(order) {
			t.Errorf("order number: %s, %v", got, err)
		}
	}

	cfg.Allow = []string{"Bearer " + secret, "theme=dark", "token=" + secret + "x"}
	headers := newSession(t, privacy.NewEngine(), "headers", cfg)
	learned := enabled()
	learned.Allow = cfg.Allow
	known := newSession(t, privacy.NewEngine(), "known-header", learned)
	if got, err := known.MaskText("password=" + secret); err != nil || strings.Contains(got, secret) {
		t.Fatalf("learned password: %q, %v", got, err)
	}
	for _, payload := range []string{
		`{"Authorization":"Bearer ` + secret + `"}`,
		`{"Authorization":"\u0042earer ` + secret + `"}`,
		`{"Cookie":"token=` + secret + `x"}`,
		`{"Cookie":"SID=${SESSION}; lang=","Authorization":"Bearer ${TOKEN}"}`,
	} {
		for _, body := range [][]byte{call(payload), result(payload)} {
			for name, session := range map[string]*privacy.Session{"blocking": headers, "learned": known} {
				if got, err := session.MaskJSON(body); err != nil || string(got) != string(body) {
					t.Errorf("%s allowed header: %s, %v", name, got, err)
				}
			}
		}
	}
	for _, body := range [][]byte{
		call(`{"Cookie":"theme=dark; sid=` + secret + `"}`),
		call(`{"Cookie":"theme=dark; sid=` + secret + `,x"}`),
		call(`{"headers":[{"name":"Cookie","value":"SID=A9"}]}`),
		call(`{"headers":[{"name":"Cookie","value":"sid=` + secret + `,x"}]}`),
		call(`{"Authorization":" Bearer ` + secret + `y"}`),
		result(`{"Cookie":"sid={550e8400-e29b-41d4-a716-446655440000}"}`),
		call(`{"cookies":[{"name":"sid","value":"{550e8400-e29b-41d4-a716-446655440000}"}]}`),
		call(`{"cookies":[{"name":"sid","value":"%2FbRk4%2Fqw%3D%3D"}]}`),
		call(`{"Cookie":"session={%22sid%22:%22River9345%22}"}`),
		call(`{"argv":["docker","login","--password","Pass` + `123"]}`),
		call(`{"argv":["docker","login","--password","-aB7Qx9` + `wR4kPs"]}`),
		result(`{"argv":["docker","login","--password","-aB7Qx9` + `wR4kPs"]}`),
		[]byte(`{"parts":[{"functionResponse":{"name":"get_env","response":{"env":[{"name":"DB_PASSWORD","value":"82945327"}]}}}]}`),
	} {
		if got, err := headers.MaskJSON(body); !errors.Is(err, privacy.ErrBlocked) {
			t.Errorf("credential was not blocked: %s, %v", got, err)
		}
	}
	text := "token=" + secret + "x"
	preview, err := privacy.Preview(cfg, text)
	if _, sent := headers.MaskText(text); err != nil || preview.Blocked != errors.Is(sent, privacy.ErrBlocked) {
		t.Errorf("preview differs from request: %+v, %v, %v", preview, err, sent)
	}
	for _, body := range [][]byte{
		call(`{"argv":["mysql","--password","--port=3306","app"]}`),
		result(`{"argv":["mysql","--password","--port=3306","app"]}`),
		call(`{"cookies":[{"name":"sid","value":"XXXXXXXXXXXXXXXX"},{"name":"b","value":"%SESSION_ID%"},{"name":"c","value":"{{sessionId}}"}]}`),
		call(`{"Cookie":"sid={{tokenBase64}}; b=%SESSION_ID%"}`),
	} {
		if got, err := headers.MaskJSON(body); err != nil || string(got) != string(body) {
			t.Errorf("value without a credential changed: %s, %v", got, err)
		}
	}
}

func TestOtherProtocolToolPayloads(t *testing.T) {
	for _, body := range []string{
		`{"input":"password=Hello123secret","content":[{"type":"tool_use","id":"tool-1","name":"get_credential","input":{"name":"alice@company.com","password":"opaque-credential-value"}}]}`,
		`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"get_credential","args":{"name":"alice@company.com","password":"opaque-credential-value"}}},{"functionResponse":{"name":"get_credential","response":{"password":"opaque-credential-value"}}},{"text":"alice@company.com","thoughtSignature":"alice@company.com"}]}]}`,
	} {
		s := newSession(t, privacy.NewEngine(), "protocol", enabled())
		out, err := s.MaskJSON([]byte(body))
		if err != nil || strings.Contains(string(out), "opaque-credential-value") || strings.Contains(string(out), "Hello123secret") {
			t.Fatalf("tool payload leak: %s %v", out, err)
		}
		if !strings.Contains(string(out), "get_credential") {
			t.Fatal("tool name changed")
		}
		restored, err := s.RestoreJSON(out)
		if err != nil {
			t.Fatal(err)
		}
		var want, got any
		if err := json.Unmarshal([]byte(body), &want); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(restored, &got); err != nil {
			t.Fatal(err)
		}
		a, _ := json.Marshal(want)
		b, _ := json.Marshal(got)
		if string(a) != string(b) {
			t.Fatalf("protocol round trip mismatch %s", restored)
		}
	}
}

func TestToolResultEmbeddedJSONDecodesSensitiveValues(t *testing.T) {
	protocols := []struct{ name, template, path string }{
		{"responses", `{"input":[{"type":"function_call_output","call_id":"call-1","output":%s}]}`, "input.0.output"},
		{"responses custom", `{"input":[{"type":"custom_tool_call_output","call_id":"call-1","output":%s}]}`, "input.0.output"},
		{"chat", `{"messages":[{"role":"tool","tool_call_id":"call-1","content":%s}]}`, "messages.0.content"},
		{"chat text part", `{"messages":[{"role":"tool","tool_call_id":"call-1","content":[{"type":"text","text":%s}]}]}`, "messages.0.content.0.text"},
		{"anthropic", `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-1","content":%s}]}]}`, "messages.0.content.0.content"},
		{"anthropic text part", `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-1","content":[{"type":"text","text":%s}]}]}]}`, "messages.0.content.0.content.0.text"},
		{"gemini", `{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"lookup","response":{"result":%s}}}]}]}`, "contents.0.parts.0.functionResponse.response.result"},
		{"gemini snake", `{"contents":[{"role":"user","parts":[{"function_response":{"name":"lookup","response":{"output":%s}}}]}]}`, "contents.0.parts.0.function_response.response.output"},
	}
	secrets := []struct{ name, wire, value string }{
		{"word", `alice\u0040mycompany.com`, "alice@mycompany.com"},
		{"api key", `\u0073k-proj-ABcDef012345678901234567890123456`, "sk-proj-ABcDef012345678901234567890123456"},
		{"pem", `-----BEGIN PRIVATE KEY-----\nabc\"quoted\\value\n-----END PRIVATE KEY-----`, "-----BEGIN PRIVATE KEY-----\nabc\"quoted\\value\n-----END PRIVATE KEY-----"},
		{"surrogate pair", `before\ud83d\ude3cafter`, "before😼after"},
		{"unpaired surrogate", `\ud800\u0061lice\u0040mycompany.com`, "�alice@mycompany.com"},
		{"escaping", `a\"b\\c\nvalue`, "a\"b\\c\nvalue"},
	}
	for _, protocol := range protocols {
		for _, secret := range secrets {
			t.Run(protocol.name+"/"+secret.name, func(t *testing.T) {
				cfg := privacy.DefaultConfig()
				cfg.Enabled = true
				cfg.Secrets = secret.name == "api key" || secret.name == "pem"
				if !cfg.Secrets {
					if secret.name == "escaping" {
						cfg.Rules = []privacy.Rule{{Kind: "WORD", Regex: regexp.QuoteMeta(secret.value)}}
					} else {
						cfg.Words = []string{secret.value}
					}
				}
				s := newSession(t, privacy.NewEngine(), "tool-result", cfg)
				payload := `{ "type": "tool_search_output", "value": "` + secret.wire + `", "number": 12345678901234567890, "safe": "café \/ <ok>" }`
				quoted, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				body := fmt.Appendf(nil, protocol.template, quoted)
				masked, err := s.MaskJSON(body)
				if err != nil || !json.Valid(masked) {
					t.Fatalf("invalid masked JSON: %s %v", masked, err)
				}
				inner := gjson.GetBytes(masked, protocol.path).String()
				if !json.Valid([]byte(inner)) {
					t.Fatalf("invalid embedded JSON: %s", inner)
				}
				token := gjson.Get(inner, "value").String()
				if !strings.HasPrefix(token, "{{CCLOAD_") || s.RestoreText(token) != secret.value {
					t.Fatalf("decoded value was not masked/restorable: %q", token)
				}
				reply, _ := json.Marshal(map[string]string{"content": token, "arguments": `{"value":"` + token + `"}`})
				restoredReply, err := s.RestoreJSON(reply)
				if err != nil || gjson.GetBytes(restoredReply, "content").String() != secret.value {
					t.Fatalf("ordinary reply did not restore decoded value: %s %v", restoredReply, err)
				}
				arguments := gjson.GetBytes(restoredReply, "arguments").String()
				if !json.Valid([]byte(arguments)) || gjson.Get(arguments, "value").String() != secret.value {
					t.Fatalf("arguments did not restore decoded value safely: %s", restoredReply)
				}
				if gjson.Get(inner, "number").Raw != "12345678901234567890" || gjson.Get(inner, "safe").String() != "café / <ok>" {
					t.Fatalf("unrelated tool data changed: %s", inner)
				}
				if again, err := s.MaskJSON(masked); err != nil || string(again) != string(masked) {
					t.Fatalf("repeated masking changed placeholders: %s %v", again, err)
				}
				restored, err := s.RestoreJSON(masked)
				if err != nil {
					t.Fatal(err)
				}
				restoredText := gjson.GetBytes(restored, protocol.path).String()
				if !json.Valid([]byte(restoredText)) || gjson.Get(restoredText, "value").String() != secret.value {
					t.Fatalf("embedded value restored with wrong escaping: %s", restored)
				}
			})
		}
	}
}

func TestToolResultEmbeddedJSONRetainsRawTextRules(t *testing.T) {
	for _, tc := range []struct {
		name, payload, regex string
		removed              []string
	}{
		{"number", `{"count":12345678,"value":"alice\u0040mycompany.com","secret":"a\"b","existing":"{{CCLOAD_WORD_0123456789abcdef}}"}`, `12345678`, []string{"12345678"}},
		{"key", `{"private_key_name":"safe","value":"alice\u0040mycompany.com"}`, `private_key_name`, []string{"private_key_name"}},
		{"cross syntax", `{"private":"confidential","count":123,"value":"alice\u0040mycompany.com"}`, `"private":"confidential","count":123`, []string{"confidential", `"count"`}},
		{"cross string boundary", `{"first":"alpha","second":"beta","value":"alice\u0040mycompany.com","secret":"a\"b"}`, `alpha","second":"be`, []string{"alpha", "beta"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := privacy.DefaultConfig()
			cfg.Enabled, cfg.Secrets = true, false
			cfg.Words = []string{"alice@mycompany.com", `a"b`}
			cfg.Rules = []privacy.Rule{{Kind: "RAW", Regex: tc.regex}}
			s := newSession(t, privacy.NewEngine(), "mixed", cfg)
			quoted, _ := json.Marshal(tc.payload)
			body := fmt.Appendf(nil, `{"input":[{"type":"function_call_output","output":%s}]}`, quoted)
			masked, err := s.MaskJSON(body)
			if err != nil || !json.Valid(masked) {
				t.Fatalf("invalid outer JSON: %s %v", masked, err)
			}
			text := gjson.GetBytes(masked, "input.0.output").String()
			if !strings.Contains(text, "{{CCLOAD_RAW_") || !strings.Contains(text, "{{CCLOAD_WORD_") || strings.Contains(text, `alice\u0040mycompany.com`) {
				t.Fatalf("raw and decoded rules did not both mask: %s", text)
			}
			if again, err := s.MaskJSON(masked); err != nil || string(again) != string(masked) {
				t.Fatalf("repeated masking changed placeholders: %s %v", again, err)
			}
			visible := regexp.MustCompile(`\{\{CCLOAD_[A-Z_]+_[a-f0-9]{16}\}\}`).ReplaceAllString(text, "")
			for _, value := range tc.removed {
				if strings.Contains(visible, value) {
					t.Fatalf("raw match %q survived: %s", value, text)
				}
			}
			var want any
			if err := json.Unmarshal([]byte(tc.payload), &want); err != nil {
				t.Fatal(err)
			}
			wantJSON, _ := json.Marshal(want)
			responses := []string{string(masked)}
			if tc.name == "number" {
				token := regexp.MustCompile(`\{\{CCLOAD_RAW_[a-f0-9]{16}\}\}`).FindString(text)
				if token == "" || !strings.Contains(responses[0], token) {
					t.Fatalf("missing number placeholder: %s", masked)
				}
				variant := strings.ToLower(token[1 : len(token)-1])
				responses = append(responses, strings.Replace(responses[0], token, variant, 1))
			}
			for _, response := range responses {
				restored, err := s.RestoreJSON([]byte(response))
				if err != nil {
					t.Fatal(err)
				}
				var got any
				if err := json.Unmarshal([]byte(gjson.GetBytes(restored, "input.0.output").String()), &got); err != nil {
					t.Fatalf("mixed tool result did not restore valid JSON: %s %v", restored, err)
				}
				gotJSON, _ := json.Marshal(got)
				if string(wantJSON) != string(gotJSON) {
					t.Fatalf("mixed tool result content changed: %s", restored)
				}
			}
		})
	}
	t.Run("raw and decoded duplicates share match budget", func(t *testing.T) {
		cfg := privacy.DefaultConfig()
		cfg.Enabled, cfg.Secrets = true, false
		cfg.Words = []string{"privatevalue"}
		s := newSession(t, privacy.NewEngine(), "repeated", cfg)
		payload := `[` + strings.Repeat(`"privatevalue",`, 32768) + `"privatevalue"]`
		quoted, _ := json.Marshal(payload)
		body := fmt.Appendf(nil, `{"input":[{"type":"function_call_output","output":%s}]}`, quoted)
		masked, err := s.MaskJSON(body)
		if err != nil || strings.Contains(string(masked), "privatevalue") || strings.Count(string(masked), "{{CCLOAD_WORD_") != 32769 {
			t.Fatalf("duplicate raw/decoded candidates exhausted match budget: %v", err)
		}
	})
	t.Run("raw syntax and decoded strings stay distinguishable", func(t *testing.T) {
		cfg := privacy.DefaultConfig()
		cfg.Enabled, cfg.Secrets = true, false
		cfg.Rules = []privacy.Rule{{Kind: "RAW", Regex: `alpha","second":"be`}}
		s := newSession(t, privacy.NewEngine(), "same-scope", cfg)
		inputs := []string{`{"first":"alpha","second":"beta"}`, `{"first":"alpha\",\"second\":\"beta"}`}
		var previous string
		for _, input := range inputs {
			quoted, _ := json.Marshal(input)
			body := fmt.Appendf(nil, `{"input":[{"type":"function_call_output","output":%s}]}`, quoted)
			masked, err := s.MaskJSON(body)
			if err != nil {
				t.Fatal(err)
			}
			text := gjson.GetBytes(masked, "input.0.output").String()
			if text == input || text == previous {
				t.Fatalf("distinct documents collapsed to the same masked text: %s", text)
			}
			previous = text
			restored, err := s.RestoreJSON(masked)
			if err != nil || gjson.GetBytes(restored, "input.0.output").String() != input {
				t.Fatalf("tool result did not restore its original structure: %s %v", restored, err)
			}
		}
	})
}

func TestToolResultJSONDecodingPreservesOtherProtocolFields(t *testing.T) {
	cfg := privacy.DefaultConfig()
	cfg.Enabled, cfg.Secrets = true, false
	cfg.Words = []string{"alice@mycompany.com", "CCLOAD"}
	s := newSession(t, privacy.NewEngine(), "boundaries", cfg)
	text := `{"value":"alice\u0040mycompany.com"}`
	quoted, _ := json.Marshal(text)
	body := fmt.Appendf(nil, `{"messages":[{"role":"user","content":%s}],"text":%s,"output":%s,"content":[{"type":"tool_result","tool_use_id":"alice@mycompany.com","content":[{"type":"image","source":{"type":"base64","data":"alice@mycompany.com"}},{"type":"text","text":%s}]}]}`, quoted, quoted, quoted, quoted)
	masked, err := s.MaskJSON(body)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"messages.0.content", "text", "output"} {
		if gjson.GetBytes(masked, path).String() != text {
			t.Fatalf("ordinary text %s acquired JSON decoding: %s", path, masked)
		}
	}
	for _, path := range []string{"content.0.tool_use_id", "content.0.content.0.source.data"} {
		if gjson.GetBytes(masked, path).String() != "alice@mycompany.com" {
			t.Fatalf("tool result protocol field %s changed: %s", path, masked)
		}
	}
	if inner := gjson.GetBytes(masked, "content.0.content.1.text").String(); gjson.Get(inner, "value").String() == "alice@mycompany.com" || !strings.Contains(inner, "{{CCLOAD_WORD_") {
		t.Fatalf("tool result text was not decoded: %s", inner)
	}
	// Even escaped existing placeholders stay protected from a custom word.
	placeholder := `{"value":"\u007b\u007bCCLOAD_WORD_0123456789abcdef\u007d\u007d"}`
	quoted, _ = json.Marshal(placeholder)
	protectedBody := fmt.Appendf(nil, `{"input":[{"type":"function_call_output","output":%s}]}`, quoted)
	if out, err := s.MaskJSON(protectedBody); err != nil || string(out) != string(protectedBody) {
		t.Fatalf("escaped existing placeholder changed: %s %v", out, err)
	}
}

func TestToolResultJSONInvalidUTF8UsesDecodedOffsets(t *testing.T) {
	for _, tc := range []struct {
		name, key, wire, regex, want string
		secrets                      bool
	}{
		{"decoded word", "value", "\xff" + `alice\u0040mycompany.com`, "", "alice@mycompany.com", false},
		{"raw rule after invalid bytes", "value", "\xe2\x82" + `\u0061lice\u0040mycompany.com`, `u0061lice`, "alice", false},
		{"secret field", "api_key", "\xff" + `secret\u0040mycompany.com`, "", "�secret@mycompany.com", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := privacy.DefaultConfig()
			cfg.Enabled, cfg.Secrets = true, tc.secrets
			if tc.regex != "" {
				cfg.Rules = []privacy.Rule{{Kind: "RAW", Regex: tc.regex}}
			} else if !tc.secrets {
				cfg.Words = []string{tc.want}
			}
			s := newSession(t, privacy.NewEngine(), "invalid-utf8", cfg)
			payload := `{"` + tc.key + `":"` + tc.wire + `"}`
			// encoding/json accepts malformed UTF-8 in otherwise valid JSON,
			// replacing each invalid byte with U+FFFD while decoding strings.
			quoted := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(payload)
			body := []byte(`{"input":[{"type":"function_call_output","output":"` + quoted + `"}]}`)
			if !json.Valid(body) {
				t.Fatal("fixture is not valid JSON")
			}
			masked, err := s.MaskJSON(body)
			if err != nil || !json.Valid(masked) {
				t.Fatalf("MaskJSON = %q, %v", masked, err)
			}
			inner := gjson.GetBytes(masked, "input.0.output").String()
			value := gjson.Get(inner, tc.key).String()
			token := regexp.MustCompile(`\{\{CCLOAD_[A-Z_]+_[a-f0-9]{16}\}\}`).FindString(value)
			if token == "" || s.RestoreText(token) != tc.want {
				t.Fatalf("decoded secret = %q, want %q (masked %q)", s.RestoreText(token), tc.want, inner)
			}
		})
	}
}

/**
 * @brief 同一策略跨过生日识别的年龄门槛后，纯文本和工具 JSON 都应重新判断拦截。
 * @param t 测试上下文。
 */
func TestCachedBirthdayReachesAgeThreshold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := enabled()
		cfg.BlockKinds = []string{"BIRTHDAY"}
		s := newSession(t, privacy.NewEngine(), "birthday", cfg)
		text := "生日：" + time.Now().AddDate(-1, 0, 2).UTC().Format(time.DateOnly)
		body := fmt.Appendf(nil, `{"input":[{"type":"function_call_output","output":%q}]}`, `{"value":"`+text+`"}`)
		if _, err := s.MaskText(text); err != nil {
			t.Fatal(err)
		}
		if _, err := s.MaskJSON(body); err != nil {
			t.Fatal(err)
		}
		time.Sleep(72 * time.Hour)
		if _, err := s.MaskText(text); !errors.Is(err, privacy.ErrBlocked) {
			t.Errorf("text after anniversary: %v", err)
		}
		if _, err := s.MaskJSON(body); !errors.Is(err, privacy.ErrBlocked) {
			t.Errorf("tool JSON after anniversary: %v", err)
		}
	})
}

/**
 * @brief 已检查的正文和各协议消息项必须按新学到的密钥重新判断，改写结果不得覆盖调用方的原始切片。
 * @param t 测试上下文。
 */
func TestMaskJSONRechecksLearnedValues(t *testing.T) {
	for _, history := range []string{"input", "messages", "contents"} {
		t.Run(history, func(t *testing.T) { checkLearnedValues(t, history) })
	}
}

/**
 * @brief 验证同一会话中已放行的消息在其内容成为已知密钥后会被遮蔽。
 * @param t 测试上下文。
 * @param history 保存会话历史的顶层数组名。
 */
func checkLearnedValues(t *testing.T, history string) {
	const value = "Conifer7Alpha9"
	const item = `{"type":"message","content":"` + value + `"}`
	s := newSession(t, privacy.NewEngine(), "learned", enabled())
	body := []byte(`{"` + history + `":[` + item + `]}`)
	for range 2 {
		if out, err := s.MaskJSON(body); err != nil || gjson.GetBytes(out, history+".0.content").Str != value {
			t.Fatalf("unlabelled value changed before assignment: %v", err)
		}
	}
	withSecret := `{"` + history + `":[` + item + `,{"type":"function_call","arguments":{"password":"` + value + `"}}]}`
	buf := []byte(withSecret)
	first, err := s.MaskJSON(buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf) != withSecret {
		t.Fatal("masking modified the caller's input")
	}
	clear(buf)
	token := gjson.GetBytes(first, history+".1.arguments.password").Str
	if token == value || s.RestoreText(token) != value {
		t.Fatal("tool value was not reversibly masked")
	}
	for _, input := range [][]byte{body, []byte(withSecret), body} {
		out, err := s.MaskJSON(input)
		if err != nil || gjson.GetBytes(out, history+".0.content").Str != token {
			t.Fatalf("previously checked message leaked a known value: %v", err)
		}
		restored, err := s.RestoreJSON(out)
		if err != nil || string(restored) != string(input) {
			t.Fatalf("repeated check did not round trip: %v", err)
		}
	}
}

/**
 * @brief 相同的 JSON 在不同协议位置可能有不同的检查语义，改写和失败的请求也必须重查。
 * @param t 测试上下文。
 */
func TestMaskJSONRechecksProtocolContext(t *testing.T) {
	cfg := enabled()
	cfg.Words, cfg.BlockKinds = []string{"CedarOrchid"}, []string{"WORD"}
	s := newSession(t, privacy.NewEngine(), "contexts", cfg)
	const protocol = `{"encrypted_content":"CedarOrchid"}`
	const text = `{"text":"CedarOrchid"}`
	for _, doc := range []string{
		`{"input":[` + protocol + `]}`,
		`{"type":"additional_tools","input":[` + text + `]}`,
		`{"input":[{"text":"CedarOasis"}]}`,
	} {
		if out, err := s.MaskJSON([]byte(doc)); err != nil || string(out) != doc {
			t.Fatalf("safe document changed: %v", err)
		}
	}
	for _, doc := range []string{
		`{"type":"tool_use","input":[` + protocol + `]}`,
		`{"input":[` + text + `]}`,
		`{"input":[` + protocol + `],"instructions":"CedarOrchid"}`,
	} {
		for range 2 {
			if _, err := s.MaskJSON([]byte(doc)); !errors.Is(err, privacy.ErrBlocked) {
				t.Fatalf("expected blocked request, got %v", err)
			}
		}
	}
}

/**
 * @brief 多个扫描共享会话时，初次加载的字典和随后新增的映射都要用于后续请求检查。
 * @param t 测试上下文。
 */
func TestMaskJSONConcurrentKnownValues(t *testing.T) {
	engine := privacy.NewEngine()
	previous := newSession(t, engine, "shared", enabled())
	const existing, added = "Birch4096Pine", "Juniper4096Maple"
	if _, err := previous.MaskText("password=" + existing); err != nil {
		t.Fatal(err)
	}
	s := newSession(t, engine, "shared", enabled())
	body := []byte(`{"input":[{"text":"` + existing + `"},{"encrypted_content":"` + strings.Repeat("Q2lwaGVy", 640) + `"},{"text":"` + added + `"}]}`)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			out, err := s.MaskJSON(body)
			if err != nil || gjson.GetBytes(out, "input.0.text").Str == existing {
				t.Errorf("missing existing mapping during first scan: %v", err)
			}
		})
	}
	wg.Go(func() {
		if _, err := s.MaskText("password=" + added); err != nil {
			t.Error(err)
		}
	})
	wg.Wait()
	out, err := s.MaskJSON(body)
	if err != nil || gjson.GetBytes(out, "input.2.text").Str == added {
		t.Fatalf("missing mapping after concurrent update: %v", err)
	}
	if restored, err := s.RestoreJSON(out); err != nil || string(restored) != string(body) {
		t.Fatalf("concurrent mappings did not round trip: %v", err)
	}
}

func TestToolResultJSONCacheKeepsScopeValuesDynamic(t *testing.T) {
	cfg := privacy.DefaultConfig()
	cfg.Enabled = true
	policy, err := privacy.NewPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	engine := privacy.NewEngine()
	first, second := engine.Session("first", policy), engine.Session("second", policy)
	secret := "PrivateValue01234567"
	if _, err := first.MaskText("password=" + secret); err != nil {
		t.Fatal(err)
	}
	payload := `{"value":"PrivateValue\u00301234567","safe":"` + strings.Repeat("ordinary ", 40) + `"}`
	quoted, _ := json.Marshal(payload)
	body := fmt.Appendf(nil, `{"input":[{"type":"function_call_output","output":%s}]}`, quoted)
	assertMasked := func(s *privacy.Session, want bool) {
		t.Helper()
		masked, err := s.MaskJSON(body)
		if err != nil {
			t.Fatal(err)
		}
		inner := gjson.GetBytes(masked, "input.0.output").String()
		value := gjson.Get(inner, "value").String()
		if strings.HasPrefix(value, "{{CCLOAD_") != want {
			t.Fatalf("scope-specific masking = %q, want masked %v", value, want)
		}
		if want && s.RestoreText(value) != secret {
			t.Fatalf("cached hit restored %q, want %q", s.RestoreText(value), secret)
		}
	}
	assertMasked(first, true)
	assertMasked(second, false)
	if _, err := second.MaskText("password=" + secret); err != nil {
		t.Fatal(err)
	}
	assertMasked(second, true)
}

func TestToolResultJSONOverlappingRulesRetainEligibleHits(t *testing.T) {
	cfg := privacy.DefaultConfig()
	cfg.Enabled = true
	cfg.Rules = []privacy.Rule{{Kind: "CUSTOM", Regex: "bravo charlie"}, {Kind: "CUSTOM", Regex: "charlie delta"}}
	s := newSession(t, privacy.NewEngine(), "overlap", cfg)
	if _, err := s.MaskJSON([]byte(`{"arguments":{"api_key":"alpha bravo"}}`)); err != nil {
		t.Fatal(err)
	}
	payload := `{"value":"alpha bravo charlie delta","safe":"` + strings.Repeat("ordinary ", 40) + `"}`
	quoted, _ := json.Marshal(payload)
	body := fmt.Appendf(nil, `{"input":[{"type":"function_call_output","output":%s}]}`, quoted)
	for range 2 { // the second pass reuses policy candidates from the cache
		masked, err := s.MaskJSON(body)
		if err != nil {
			t.Fatal(err)
		}
		inner := gjson.GetBytes(masked, "input.0.output").String()
		value := gjson.Get(inner, "value").String()
		if strings.Count(value, "{{CCLOAD_") != 2 || strings.Contains(value, "charlie") || strings.Contains(value, "delta") {
			t.Fatalf("eligible overlapping rule was lost: %q", value)
		}
		restored, err := s.RestoreJSON(masked)
		if err != nil || gjson.Get(gjson.GetBytes(restored, "input.0.output").String(), "value").String() != "alpha bravo charlie delta" {
			t.Fatalf("overlapping matches did not restore: %s %v", restored, err)
		}
	}
}

/**
 * @brief 回放工具结果中跨过域名边界的自定义命中和已知凭据，验证 JSON 转义及还原。
 * @param t 测试上下文。
 */
func TestToolResultJSONEscapedOverlappingURLCredential(t *testing.T) {
	const payload = `{"value":"https://redact-replay.te\u0073t\u002fcopperdra\u0066t46\/keep"}`
	const original = "https://redact-replay.test/copperdraft46/keep"
	quoted, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Appendf(nil, `{"input":[{"type":"function_call_output","output":%s}]}`, quoted)
	placeholderKind := regexp.MustCompile(`\{\{CCLOAD_([A-Z_]+)_[a-f0-9]{16}\}\}`)
	for _, test := range []struct {
		name string
		kind string
	}{
		{name: "custom rule", kind: "LINK_TOKEN"},
		{name: "known value", kind: "SECRET"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := enabled()
			cfg.Rules = []privacy.Rule{{Kind: "DOMAIN", Regex: `\bredact-replay\.test\b`}}
			if test.kind == "LINK_TOKEN" {
				cfg.Rules = append(cfg.Rules, privacy.Rule{Kind: "LINK_TOKEN", Regex: `\btest/copperdraft46\b`})
			}
			s := newSession(t, privacy.NewEngine(), "escaped overlap", cfg)
			if test.kind == "SECRET" {
				if _, err := s.MaskText("token=test/copperdraft46"); err != nil {
					t.Fatal(err)
				}
			}
			masked, err := s.MaskJSON(body)
			if err != nil {
				t.Fatal(err)
			}
			inner := gjson.GetBytes(masked, "input.0.output").String()
			if !json.Valid([]byte(inner)) {
				t.Fatalf("invalid masked tool result: %q", inner)
			}
			want := "https://{{DOMAIN}}/{{" + test.kind + "}}/keep"
			if got := placeholderKind.ReplaceAllString(gjson.Get(inner, "value").String(), "{{$1}}"); got != want {
				t.Fatalf("masked URL = %q, want %q", got, want)
			}
			restored, err := s.RestoreJSON(masked)
			if err != nil {
				t.Fatal(err)
			}
			inner = gjson.GetBytes(restored, "input.0.output").String()
			if got := gjson.Get(inner, "value").String(); got != original {
				t.Fatalf("restored URL = %q, want %q", got, original)
			}
		})
	}
}

/**
 * @brief JSON 语法规则与 URL 凭据重叠时验证遮蔽和还原，包括规则在转义中间结束的情况。
 * @param t 测试上下文。
 */
func TestToolResultJSONSyntaxOverlappingURLCredential(t *testing.T) {
	const original = "https://redact-replay.test/" + "copperdraft46"
	for _, test := range []struct {
		name   string
		value  string
		domain string
		link   string
	}{
		{
			name: "syntax then decoded", value: original,
			domain: `"url":"https://redact-replay\.test`, link: `\btest/copperdraft46\b`,
		},
		{
			name: "syntax ending inside an escape", value: `https://redact-replay.test/\u0063opperdraft46`,
			domain: `"url":"https://redact-replay\.test/\\u00`, link: `\btest/copperdraft46\b`,
		},
		{
			name: "decoded then syntax", value: original,
			domain: `\bredact-replay\.test\b`, link: `\btest/copperdraft46"`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := enabled()
			cfg.Rules = []privacy.Rule{{Kind: "DOMAIN", Regex: test.domain}, {Kind: "LINK_TOKEN", Regex: test.link}}
			s := newSession(t, privacy.NewEngine(), "syntax overlap", cfg)
			payload := `{"url":"` + test.value + `"}`
			quoted, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			body := fmt.Appendf(nil, `{"input":[{"type":"function_call_output","output":%s}]}`, quoted)
			masked, err := s.MaskJSON(body)
			if err != nil {
				t.Fatal(err)
			}
			inner := gjson.GetBytes(masked, "input.0.output").String()
			if strings.Contains(inner, "opperdraft46") || !strings.Contains(inner, "{{CCLOAD_LINK_TOKEN_") {
				t.Fatalf("credential leaked in masked result %q", inner)
			}
			restored, err := s.RestoreJSON(masked)
			if err != nil {
				t.Fatal(err)
			}
			inner = gjson.GetBytes(restored, "input.0.output").String()
			var doc map[string]string
			if err := json.Unmarshal([]byte(inner), &doc); err != nil || doc["url"] != original {
				t.Fatalf("restored tool result = %q, want URL %q: %v", inner, original, err)
			}
		})
	}
}

/**
 * @brief 测量多轮对话中大量短消息的扫描开销，覆盖密钥与个人信息两种策略。
 * @param b 基准测试上下文。
 */
func BenchmarkMaskShortMessages(b *testing.B) {
	samples := []string{
		"Inspect build %d for changes to token usage and cache keys in internal/app/proxy.go",
		"Running go test ./internal/... (attempt %d)",
		"步骤 %d 完成，继续检查请求参数和错误日志。",
		"internal/app/proxy.go:%d: request finished in 27ms",
	}
	messages := make([]map[string]string, 256)
	for i := range messages {
		messages[i] = map[string]string{
			"role": "user", "content": fmt.Sprintf(samples[i%len(samples)], i),
		}
	}
	body, err := json.Marshal(map[string]any{"messages": messages})
	if err != nil {
		b.Fatal(err)
	}
	for _, personal := range []bool{false, true} {
		b.Run(fmt.Sprintf("personal=%t", personal), func(b *testing.B) {
			cfg := enabled()
			cfg.Personal = personal
			policy, err := privacy.NewPolicy(cfg)
			if err != nil {
				b.Fatal(err)
			}
			session := privacy.NewEngine().Session("short-messages", policy)
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := session.MaskJSON(body); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

/**
 * @brief 测量每轮新建会话时，完整请求、原生请求和客户端事件共享大段历史的开销。
 * @param b 基准测试上下文。
 */
func BenchmarkMaskWebsocketTurn(b *testing.B) {
	policy, err := privacy.NewPolicy(enabled())
	if err != nil {
		b.Fatal(err)
	}
	engine := privacy.NewEngine()
	var items []map[string]string
	for i := range 128 {
		items = append(items,
			map[string]string{"type": "reasoning", "encrypted_content": strings.Repeat("Q2lwaGVy", 640), "id": fmt.Sprint(i)},
			map[string]string{"type": "message", "role": "user", "content": fmt.Sprintf("Turn %d\n", i) + strings.Repeat("Review the current changes.\n", 140)},
		)
	}
	request := func(fields map[string]any) []byte {
		fields["input"] = items
		body, err := json.Marshal(fields)
		if err != nil {
			b.Fatal(err)
		}
		return body
	}
	full := request(map[string]any{"model": "benchmark"})
	native := request(map[string]any{"model": "benchmark", "stream": true})
	event := request(map[string]any{"type": "response.create", "model": "benchmark"})
	b.ReportAllocs()
	for b.Loop() {
		s := engine.RequestSession("benchmark", policy)
		for _, body := range [][]byte{full, native, event, full, native} {
			if _, err := s.MaskJSON(body); err != nil {
				b.Fatal(err)
			}
		}
	}
}

/**
 * @brief 测量自动判档对新对话正文及其二次 JSON 编码的扫描开销。
 * @param b 基准测试上下文。
 */
func BenchmarkDecisionTranscriptMask(b *testing.B) {
	const turn = `user: 检查 token 用量、缓存 key 和本轮请求的 debug 日志。
assistant: I will compare "private" fields and review internal/app/proxy.go:123.
tool: if (tokenUsage < limit) { result["cacheKey"] = lookup(ctx); }
tool: go test ./internal/...; status=complete, duration=27ms.
assistant: 结果正常。请继续查看 JSON 字段、路径和失败分支。
`
	transcript := strings.Repeat(turn, (24<<10)/len(turn))
	policy, err := privacy.NewPolicy(enabled())
	if err != nil {
		b.Fatal(err)
	}
	engine := privacy.NewEngine()
	b.SetBytes(int64(len(transcript)))
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		judge := engine.RequestSession("decision-benchmark", policy).DecisionSession()
		masked, err := judge.MaskText(fmt.Sprintf("%srequest %08d K ſ", transcript, i))
		if err != nil {
			b.Fatal(err)
		}
		state, err := json.Marshal(map[string]string{"conversation": masked})
		if err != nil {
			b.Fatal(err)
		}
		body, err := json.Marshal(map[string]string{"state": string(state)})
		if err != nil {
			b.Fatal(err)
		}
		if _, err := judge.MaskJSON(body); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkToolResultJSONMask(b *testing.B) {
	var payload strings.Builder
	payload.WriteByte('[')
	for i := range 4000 {
		if i > 0 {
			payload.WriteByte(',')
		}
		fmt.Fprintf(&payload, `{"name":"record-%04d","description":"%s","status":"complete"}`, i, strings.Repeat("ordinary record ", 9))
	}
	payload.WriteByte(']')
	quoted, _ := json.Marshal(payload.String())
	body := fmt.Appendf(nil, `{"input":[{"type":"function_call_output","output":%s}]}`, quoted)
	cfg := privacy.DefaultConfig()
	cfg.Enabled = true
	policy, err := privacy.NewPolicy(cfg)
	if err != nil {
		b.Fatal(err)
	}
	for _, known := range []bool{false, true} {
		b.Run(fmt.Sprintf("known=%t", known), func(b *testing.B) {
			s := privacy.NewEngine().Session("tool-benchmark", policy)
			if known {
				if _, err := s.MaskText("password=PrivateValue01234567"); err != nil {
					b.Fatal(err)
				}
			}
			if _, err := s.MaskJSON(body); err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if _, err := s.MaskJSON(body); err != nil {
					b.Fatal(err)
				}
			}
		})
	}

}

/**
 * @brief 预先还原的字段不再扫描，其余字段仍按响应规则统计。
 * @param t 测试句柄。
 */
func TestRestoreJSONWithFieldsSkipsAlreadyRestoredValues(t *testing.T) {
	cfg := enabled()
	cfg.Words = []string{"sample-text"}
	request := newSession(t, privacy.NewEngine(), "restored-fields", cfg)
	known, err := request.MaskText("sample-text")
	if err != nil || known == "sample-text" {
		t.Fatalf("masking failed: %v", err)
	}
	s := request.ObserveRestoration()
	missing := "{{CCLOAD_SECRET_0123456789abcdef}}"
	body := []byte(`{"content":"` + known + `","other":"` + missing + `"}`)
	index := gjson.GetBytes(body, "content").Index
	replacement := `already "restored" ` + known
	restored, err := s.RestoreJSONWithFields(body, map[int]string{index: replacement})
	if err != nil || !json.Valid(restored) {
		t.Fatalf("RestoreJSONWithFields = %s, %v", restored, err)
	}
	if gjson.GetBytes(restored, "content").String() != replacement || gjson.GetBytes(restored, "other").String() != missing || s.RestoredTokens() != 0 || s.UnrestoredTokens() != 0 || !s.HasUnrecognizedMarkers() {
		t.Fatalf("unexpected output or observations: %s, restored %d, unrestored %d", restored, s.RestoredTokens(), s.UnrestoredTokens())
	}
	unchanged := []byte(`{ "content": "already\u0020restored" }`)
	index = gjson.GetBytes(unchanged, "content").Index
	if restored, err := s.RestoreJSONWithFields(unchanged, map[int]string{index: "already restored"}); err != nil || string(restored) != string(unchanged) {
		t.Fatalf("unchanged replacement reencoded the field: %s, %v", restored, err)
	}
	if _, err := s.RestoreJSONWithFields([]byte(`{"broken":`), map[int]string{0: "ignored"}); err == nil {
		t.Fatal("accepted invalid JSON")
	}
}

func TestToolResultRawStringMatchesRespectEscapesAndAllowList(t *testing.T) {
	for _, tc := range []struct{ name, wire, regex, value string }{
		{"unicode", `prefix\u0040suffix`, `u0040`, "@"},
		{"newline", `prefix\nsecret`, `nsecret`, "\nsecret"},
		{"surrogate pair", `prefix\ud83d\ude3csuffix`, `ud83d`, "😼"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := privacy.DefaultConfig()
			cfg.Enabled, cfg.Secrets = true, false
			cfg.Rules = []privacy.Rule{{Kind: "RAW", Regex: tc.regex}}
			s := newSession(t, privacy.NewEngine(), "raw-escapes", cfg)
			quoted, _ := json.Marshal(`{"value":"` + tc.wire + `"}`)
			body := fmt.Appendf(nil, `{"input":[{"type":"function_call_output","output":%s}]}`, quoted)
			masked, err := s.MaskJSON(body)
			if err != nil {
				t.Fatal(err)
			}
			inner := gjson.GetBytes(masked, "input.0.output").String()
			if !json.Valid([]byte(inner)) {
				t.Fatalf("raw match split a JSON escape: %s", inner)
			}
			value := gjson.Get(inner, "value").String()
			token := strings.TrimSuffix(strings.TrimPrefix(value, "prefix"), "suffix")
			if !strings.HasPrefix(token, "{{CCLOAD_RAW_") || s.RestoreText(token) != tc.value {
				t.Fatalf("raw string match did not register decoded value: %q", token)
			}
			cfg.Allow = []string{tc.value}
			// Allow entries cannot contain newlines; the ordinary escaped value
			// and surrogate cases exercise decoded allow-list handling.
			if tc.name != "newline" {
				allowed := newSession(t, privacy.NewEngine(), "allowed", cfg)
				if out, err := allowed.MaskJSON(body); err != nil || string(out) != string(body) {
					t.Fatalf("decoded allow-list value changed: %s %v", out, err)
				}
			}
		})
	}
}

/**
 * @brief 测量包含多张内嵌图片的请求重新扫描同一批对话时的开销。
 * @param b 基准测试上下文。
 */
func BenchmarkMaskImageRequest(b *testing.B) {
	image := "data:image/png;base64," + strings.Repeat("QUJD", 128<<10)
	body := []byte(`{"input":[` + strings.Repeat(`{"type":"input_image","image_url":"`+image+`"},`, 11) + `{"type":"input_text","text":"describe"}]}`)
	s := newSession(b, privacy.NewEngine(), "images", enabled())
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := s.MaskJSON(body); err != nil {
			b.Fatal(err)
		}
	}
}

/**
 * @brief 大图前后的替换保持正文位置，验证工具中的普通 URL、无效载荷与无效 JSON 仍受检查。
 * @param t 测试上下文。
 */
func TestMaskLargeImageRequest(t *testing.T) {
	const word = "ProjectAlpha"
	cfg := enabled()
	cfg.Words = []string{word}
	image := "data:image/png;base64," + strings.Repeat("QUJD", 32<<10) + word
	s := newSession(t, privacy.NewEngine(), "images", cfg)
	token, err := s.MaskText(word)
	if err != nil || token == word {
		t.Fatal("could not create word mapping")
	}
	makeBody := func(text string) string {
		return `{ "before":"` + text + `", "input":[{"image_url" : "` + image + `"}, {"text":"` + text + `"}, {"image_url":{"url":"` + image + `"}}], "after":"` + text + `" }`
	}
	body := makeBody(word)
	masked, err := s.MaskJSON([]byte(body))
	if err != nil || string(masked) != makeBody(token) {
		t.Fatalf("changed media or surrounding text: %v", err)
	}
	restored, err := s.RestoreJSON(masked)
	if err != nil || string(restored) != body {
		t.Fatalf("image request did not round trip: %v", err)
	}
	cfg.BlockKinds = []string{"WORD"}
	block := newSession(t, privacy.NewEngine(), "block", cfg)
	for _, data := range []string{
		`{"image_url":"` + image + `","text":"` + word + `"}`,
		`{"arguments":{"image_url":"` + image + `!","url":"example"}}`,
		`{"arguments":{"url":"` + strings.TrimPrefix(image, "data:") + `"}}`,
		`{"arguments":{"url":"` + image + `","image_url":"` + word + `"}}`,
	} {
		if _, err := block.MaskJSON([]byte(data)); !errors.Is(err, privacy.ErrBlocked) {
			t.Errorf("expected block, got %v", err)
		}
	}
	for _, invalid := range []string{
		`{"image_url":"` + image + `\u12"}`,
		`{"image_url":"` + image + "\x01" + `"}`,
		`{"image_url":"` + image + `",}`,
		`{"image_url":"` + image,
	} {
		if _, err := s.MaskJSON([]byte(invalid)); err == nil {
			t.Error("accepted malformed image JSON")
		}
	}
}

/**
 * @brief 同一请求混合密文、图片和工具参数时，仅改写普通文本与工具中的同名字段。
 * @param t 测试上下文。
 */
func TestMaskEncryptedContentRoundTrip(t *testing.T) {
	const word = "CedarOrchid"
	cfg := enabled()
	cfg.Words = []string{word}
	s := newSession(t, privacy.NewEngine(), "ciphertext", cfg)
	token, err := s.MaskText(word)
	if err != nil || token == word {
		t.Fatal("could not create word mapping")
	}
	padding := strings.Repeat("Q2lwaGVy", 640)
	cipher := padding + word + "-_/+="
	image := "data:image/webp;charset=UTF-8;BaSe64," + strings.Repeat("QUJD", 20<<10)
	document := func(text string) string {
		return `{"instructions":"` + text + `","input":[
			{"type":"reasoning","encrypted_content" : "` + cipher + `","summary":[{"text":"` + text + `"}]},
			{"type":"input_image","image_url":"` + image + `"},
			{"type":"function_call_output","output":{"encrypted_content":"` + padding + text + `","text":"` + text + `"}},
			{"type":"compaction","encrypted_content":"` + cipher + `"},
			{"type":"message","content":"` + text + `"}]}`
	}
	body := document(word)
	masked, err := s.MaskJSON([]byte(body))
	if err != nil || string(masked) != document(token) {
		t.Fatalf("unexpected rewrite around encrypted content: %v", err)
	}
	restored, err := s.RestoreJSON(masked)
	if err != nil || string(restored) != body {
		t.Fatalf("encrypted content did not round trip: %v", err)
	}
}

/**
 * @brief 工具参数不可沿用协议密文、空值或其他参数的检查结果，非法 JSON 仍须拒绝。
 * @param t 测试上下文。
 */
func TestMaskEncryptedContentChecksToolData(t *testing.T) {
	const word = "CedarOrchid"
	cfg := enabled()
	cfg.Words, cfg.BlockKinds = []string{word}, []string{"WORD"}
	s := newSession(t, privacy.NewEngine(), "ciphertext", cfg)
	padding := strings.Repeat("Q2lwaGVy", 640)
	cipher := padding + word
	field := func(value string) string {
		return `{"type":"reasoning","encrypted_content":"` + value + `"}`
	}
	tool := func(value string) string {
		return `{"type":"function_call","arguments":` + field(value) + `}`
	}
	for _, doc := range []string{
		`{"input":[` + field(cipher) + `]}`,
		`{"input":[` + tool("") + `]}`,
		`{"input":[` + tool(padding) + `]}`,
	} {
		out, err := s.MaskJSON([]byte(doc))
		if err != nil || string(out) != doc {
			t.Fatalf("safe request changed: %v", err)
		}
	}
	for _, doc := range []string{
		`{"input":[` + tool(cipher) + `]}`,
		`{"type":"response.create","input":[` + tool(cipher) + `]}`,
		`{"type":"response.create","input":[` + field(cipher) + `],"ty\u0070e":"tool_use"}`,
		fmt.Sprintf(`{"arguments":%q}`, field(cipher)),
		`{"prefix\"encrypted_content":"` + cipher + `"}`,
		`{"input":[` + field(cipher) + `],"instructions":"` + word + `"}`,
	} {
		if _, err := s.MaskJSON([]byte(doc)); !errors.Is(err, privacy.ErrBlocked) {
			t.Errorf("expected blocked request, got %v", err)
		}
	}
	for _, invalid := range []string{
		field(cipher + `\u12`), field(cipher + "\x01"), field(cipher) + ",", `{"encrypted_content":"` + cipher,
	} {
		if _, err := s.MaskJSON([]byte(invalid)); err == nil {
			t.Error("accepted malformed JSON containing encrypted content")
		}
	}
}

/**
 * @brief 普通 data: 文本参与遮蔽和还原，完整的 Base64 数据保持原样。
 * @param t 测试上下文。
 */
func TestDataPrefixInJSON(t *testing.T) {
	const word = "U2VjcmV0"
	cfg := enabled()
	cfg.Words = []string{word}
	s := newSession(t, privacy.NewEngine(), "data-prefix", cfg)
	for _, tc := range []struct {
		text string
		mask bool
	}{
		{"data: " + word, true},
		{"data:text/plain," + word, true},
		{"data:image/png;base64," + word + "\nmore text", true},
		{"data:text/plain;base64,code=" + word, true},
		{"data:image/png;base64," + word, false},
		{"data:;base64," + word + "-_==", false},
	} {
		body, err := json.Marshal(map[string]string{"content": tc.text})
		if err != nil {
			t.Fatal(err)
		}
		masked, err := s.MaskJSON(body)
		if err != nil {
			t.Fatal(err)
		}
		value := gjson.GetBytes(masked, "content").String()
		if tc.mask && strings.Contains(value, word) || !tc.mask && value != tc.text {
			t.Errorf("unexpected masking for %q: %q", tc.text, value)
		}
		restored, err := s.RestoreJSON(masked)
		if err != nil || gjson.GetBytes(restored, "content").String() != tc.text {
			t.Errorf("round trip failed for %q: %s (%v)", tc.text, restored, err)
		}
	}
	file := []byte(`{"input":[{"type":"input_file","file_data":"data:text/plain;BASE64,U2VjcmV0"}]}`)
	if masked, err := s.MaskJSON(file); err != nil || gjson.GetBytes(masked, "input.0.file_data").Str != "data:text/plain;BASE64,"+word {
		t.Errorf("encoded file changed: %s (%v)", masked, err)
	}
}

/**
 * @brief 判档请求保留原生图片数据、格式和资产引用，相同值出现在普通文本或工具字段时仍遮蔽。
 * @param t 测试上下文。
 */
func TestMaskJSONDecisionImages(t *testing.T) {
	const assetID = "eef92031-a13b-43ce-8bc8-60becd60759a"
	const missingID = "40eac913-ed19-4fca-a27f-59ac6c117e94"
	const payload = "U2VjcmV0"
	cfg := enabled()
	cfg.Rules = []privacy.Rule{{Kind: "CUSTOM", Regex: `U2VjcmV0|image/(?:png|webp)|jpeg|` + assetID + `|` + missingID}}
	s := newSession(t, privacy.NewEngine(), "decision-images", cfg)
	judge := s.DecisionSession()
	body := []byte(fmt.Sprintf(`{
		"state":{"images":[%q,%q],"conversation":%q},
		"assets":{%q:{"type":"image","format":"jpeg","data_base64":%q,"note":%q}},
		"images":[{"mediaType":"image/png","base64":%q},{"mediaType":"image/webp","base64":"%s plain text"}],
		"arguments":{"images":[{"mediaType":"image/png","base64":%q}],"state":{"images":[%q]}}
	}`, assetID, missingID, assetID, assetID, payload, payload, payload, payload, payload, assetID))
	masked, err := judge.MaskJSON(body)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"state.images.0", "assets." + assetID + ".format", "assets." + assetID + ".data_base64", "images.0.mediaType", "images.0.base64"} {
		if got, want := gjson.GetBytes(masked, path).Str, gjson.GetBytes(body, path).Str; got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	for _, path := range []string{"state.images.1", "state.conversation", "assets." + assetID + ".note", "images.1.mediaType", "images.1.base64", "arguments.images.0.mediaType", "arguments.images.0.base64", "arguments.state.images.0"} {
		if got := gjson.GetBytes(masked, path).Str; !strings.HasPrefix(got, "{{CCLOAD_CUSTOM_") {
			t.Errorf("%s was not masked: %q", path, got)
		}
	}
	ordinary, err := s.MaskJSON(body)
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(ordinary, "images.0.base64").Str == payload || gjson.GetBytes(ordinary, "state.images.0").Str == assetID {
		t.Errorf("ordinary request exempted decision media: %s", ordinary)
	}
	if restored, err := judge.RestoreJSON(masked); err != nil || string(restored) != string(body) {
		t.Errorf("RestoreJSON = %s, %v, want %s", restored, err, body)
	}
}

/**
 * @brief 同样的十一位数字在电话、日志、计量及路径语境中应分别判定，已知值也遵守该边界。
 * @param t 测试上下文。
 */
func TestPhoneContext(t *testing.T) {
	const number = "138" + "00138000"
	s := newSession(t, privacy.NewEngine(), "phone-context", enabled())
	for _, template := range []string{
		"phone no. %s", "Mobile # %s", "phone: %s ms", "手机号是 %s 条", "trace +86 %s",
		"/phone/%s", "/unknown/%s", "contact=%s", "avoid %s", "电话 %s/备用", "%s message", "%s 元旦前联系",
		"请拨打 %s 秒接", "https://example.com/?q=%s%%2Cfoo", "%s Ms. Zhang", "%s US",
	} {
		text := fmt.Sprintf(template, number)
		out, err := s.MaskText(text)
		if err != nil || strings.Contains(out, number) || s.RestoreText(out) != text {
			t.Errorf("phone was not masked reversibly: %q -> %q (%v)", text, out, err)
		}
	}
	for _, template := range []string{
		"size %s bytes", "%s ns/op", "took %s ms", "usage: %s tokens", "共 %s 条", "耗时 %s 毫秒", "done %s%%",
		"cost USD %s", "合计 ￥%s", "trace %s failed", "[req %s]", "session-%s", "批次号 %s",
		"/api/users/%s/profile", "orderId=%s", "order no. %s", "hotel no. %s", "id_%s",
	} {
		text := fmt.Sprintf(template, number)
		if out, err := s.MaskText(text); err != nil || out != text {
			t.Errorf("unexpected phone in %q: %q (%v)", text, out, err)
		}
	}
}

/**
 * @brief 自定义规则的类别名与内置类别同名时，只按自定义表达式命中。
 * @param t 测试上下文。
 */
func TestCustomPhoneRule(t *testing.T) {
	cfg := privacy.DefaultConfig()
	cfg.Enabled = true
	cfg.Rules = []privacy.Rule{{Kind: "PHONE", Regex: `id=(\d{6})`}}
	s := newSession(t, privacy.NewEngine(), "custom", cfg)
	const text = "id=123456"
	out, err := s.MaskText(text)
	if err != nil || strings.Contains(out, "123456") || s.RestoreText(out) != text {
		t.Fatalf("custom PHONE rule = %q, %v", out, err)
	}
}

func TestKnownPhoneRespectsIdentifierContext(t *testing.T) {
	s := newSession(t, privacy.NewEngine(), "phone", enabled())
	if _, err := s.MaskText("手机号 13800138000"); err != nil {
		t.Fatal(err)
	}
	out, err := s.MaskText("order_id=13800138000")
	if err != nil || out != "order_id=13800138000" {
		t.Fatalf("known phone overrode identifier context: %q %v", out, err)
	}
}

// gjson pairs an unpaired surrogate escape with the next \u escape, dropping
// that character; upstream decoders keep it.
func TestMessageTextDecodesUnpairedSurrogatesLikeEncodingJSON(t *testing.T) {
	for _, tc := range []struct{ name, wire, want string }{
		{"lone word", `x \ud800\u0073ecret`, "x �{{WORD}}"},
		{"with another hit", `password=hello123world \udc00\u0073ecret`, "password={{SECRET}} �{{WORD}}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := enabled()
			cfg.Words = []string{"secret"}
			s := newSession(t, privacy.NewEngine(), "surrogate", cfg)
			body := []byte(`{"messages":[{"role":"user","content":"` + tc.wire + `"}]}`)
			masked, err := s.MaskJSON(body)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Messages []struct{ Content string } `json:"messages"`
			}
			if err := json.Unmarshal(masked, &got); err != nil {
				t.Fatal(err)
			}
			content := got.Messages[0].Content
			if shape := regexp.MustCompile(`\{\{CCLOAD_([A-Z]+)_[a-f0-9]{16}\}\}`).ReplaceAllString(content, "{{$1}}"); shape != tc.want {
				t.Fatalf("upstream content = %q, want %q", content, tc.want)
			}
			var original string
			if err := json.Unmarshal([]byte(`"`+tc.wire+`"`), &original); err != nil {
				t.Fatal(err)
			}
			if restored := s.RestoreText(content); restored != original {
				t.Fatalf("restored %q, want %q", restored, original)
			}
		})
	}
}

// A known value displaced by an overlapping detection must not hide a later
// known value that overlaps it.
func TestKnownValuesKeepOverlappingCandidates(t *testing.T) {
	s := newSession(t, privacy.NewEngine(), "overlap", enabled())
	learn := `{"messages":[{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{\"password\":\"alpha bravo\",\"token\":\"bravo charlie\"}"}}]}]}`
	if _, err := s.MaskJSON([]byte(learn)); err != nil {
		t.Fatal(err)
	}
	out, err := s.MaskText("password=Z9pQ7mV3-alpha bravo charlie")
	if err != nil || strings.Contains(out, "bravo") || strings.Contains(out, "charlie") {
		t.Fatalf("known value left in clear: %q %v", out, err)
	}
	if restored := s.RestoreText(out); restored != "password=Z9pQ7mV3-alpha bravo charlie" {
		t.Fatalf("restored %q", restored)
	}
}

/**
 * @brief 验证依赖上下文的自定义规则可重新遮蔽已输出的 URL 编码值，规则更换后按新策略判断。
 * @param t 测试上下文。
 */
func TestContextualRuleRemasksRestoredURLValue(t *testing.T) {
	engine := privacy.NewEngine()
	cfg := enabled()
	cfg.Rules = []privacy.Rule{{Kind: "INTERNAL", Regex: `label: (copper draft)`}}
	policy, err := privacy.NewPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	first := engine.Session("scope", policy)
	masked, err := first.MaskText("label: copper draft")
	if err != nil {
		t.Fatal(err)
	}
	placeholder, ok := strings.CutPrefix(masked, "label: {{")
	if !ok {
		t.Fatalf("first request did not mask the value: %q", masked)
	}
	escaped := "%7B%7B" + strings.TrimSuffix(placeholder, "}}") + "%7D%7D"
	const link = "https://files.example.test/copper%20draft"
	if got := first.RestoreText("https://files.example.test/" + escaped); got != link {
		t.Fatalf("restored link = %q, want %q", got, link)
	}
	next := engine.Session("scope", policy)
	remasked, err := next.MaskText(link)
	if err != nil || remasked == link || next.RestoreText(remasked) != link {
		t.Fatalf("replayed link = %q, err = %v", remasked, err)
	}
	cfg.Rules[0].Regex = `label: (tin draft)`
	changed := newSession(t, engine, "scope", cfg)
	if got, err := changed.MaskText(link); err != nil || got != link {
		t.Fatalf("removed match still active: %q, %v", got, err)
	}
}

func TestCustomRulesIndependentAndRemovedRulesDoNotRemask(t *testing.T) {
	e := privacy.NewEngine()
	cfg := privacy.DefaultConfig()
	cfg.Enabled, cfg.Secrets = true, false
	cfg.Rules = []privacy.Rule{{Kind: "RELAY", Prefix: "relay_"}}
	first := newSession(t, e, "scope", cfg)
	// Long enough for the detection cache, which must not outlive its policy.
	text := "relay_ABCDEF123456 " + strings.Repeat("filler ", 64)
	masked, err := first.MaskText(text)
	if err != nil || masked == text || !strings.Contains(masked, "{{CCLOAD_RELAY_") {
		t.Fatalf("custom rule depended on Secrets: %q %v", masked, err)
	}
	cfg.Rules = []privacy.Rule{{Kind: "OTHER", Prefix: "other_"}}
	reconfigured := newSession(t, e, "scope", cfg)
	out, err := reconfigured.MaskText(text)
	if err != nil || out != text {
		t.Fatalf("removed custom rule kept masking: %q %v", out, err)
	}
	if restored := reconfigured.RestoreText(masked); restored != text {
		t.Fatal("removing a custom rule destroyed the previous response mapping")
	}
}

/**
 * @brief 客户端可读签名思考，重放仅撤销展示过的替换且不依赖字典
 * @param t 测试上下文
 */
func TestSignedReasoningRoundTrip(t *testing.T) {
	cfg := enabled()
	cfg.Words = []string{"sample-value"}
	s := newSession(t, privacy.NewEngine(), "owner", cfg)
	token, err := s.MaskText("sample-value")
	if err != nil || token == "sample-value" {
		t.Fatalf("MaskText = %q, %v", token, err)
	}
	body := token[2 : len(token)-2]
	rawText := "前缀 sample-value / " + token + " / {{ " + body + " }} / {" + body + "} / " + body + " / " + strings.ToLower(token)
	visible := "前缀 sample-value" + strings.Repeat(" / sample-value", 5)
	for _, tc := range []struct{ kind, text, sig string }{
		{"thinking", "thinking", "signature"},
		{"reasoning.text", "text", "signature"},
		{"reasoning.summary", "summary", "signature"},
		{"", "text", "thoughtSignature"},
		{"", "text", "thought_signature"},
	} {
		t.Run(tc.kind+tc.sig, func(t *testing.T) {
			const vendorSig = "dmVuZG9y"
			block := map[string]any{tc.text: rawText, tc.sig: vendorSig}
			if tc.kind == "" {
				block["thought"] = true
			} else {
				block["type"] = tc.kind
			}
			wire, err := json.Marshal(block)
			if err != nil {
				t.Fatal(err)
			}
			// JSON escapes are valid even inside a placeholder or signature.
			escaped := strings.ReplaceAll(string(wire), "{{", `\u007b{`)
			local, err := s.RestoreJSON([]byte(escaped))
			if err != nil || gjson.GetBytes(local, tc.text).String() != visible {
				t.Fatalf("visible reasoning = %s, %v", local, err)
			}
			sig := gjson.GetBytes(local, tc.sig).String()
			if sig == vendorSig {
				t.Fatal("missing replay information")
			}
			if tc.kind == "" {
				// Vertex can return an array of complete Gemini response envelopes.
				response := fmt.Appendf(nil, `[{"candidates":[{"content":{"role":"model","parts":[%s]}}]}]`, escaped)
				restored, err := s.RestoreJSON(response)
				part := gjson.GetBytes(restored, "0.candidates.0.content.parts.0")
				if err != nil || part.Raw != string(local) {
					t.Fatalf("Gemini array did not preserve signed replay: %s, %v", restored, err)
				}
				var disabled *privacy.Session
				replayed, err := disabled.MaskJSON(fmt.Appendf(nil, `{"contents":[{"role":"model","parts":[%s]}]}`, part.Raw))
				part = gjson.GetBytes(replayed, "contents.0.parts.0")
				if err != nil || part.Get(tc.text).Str != rawText || part.Get(tc.sig).Str != vendorSig {
					t.Fatalf("Gemini array reasoning did not replay: %s, %v", replayed, err)
				}
			}
			local = []byte(strings.Replace(string(local), sig, fmt.Sprintf(`\u%04x%s`, sig[0], sig[1:]), 1))
			off := cfg
			off.Enabled = false
			for name, replayer := range map[string]*privacy.Session{
				"same": s, "restarted": newSession(t, privacy.NewEngine(), "owner", cfg),
				"disabled": newSession(t, privacy.NewEngine(), "owner", off), "absent": nil,
			} {
				out, err := replayer.MaskJSON(local)
				if err != nil || gjson.GetBytes(out, tc.text).String() != rawText || gjson.GetBytes(out, tc.sig).String() != vendorSig {
					t.Fatalf("%s replay = %s, %v", name, out, err)
				}
				out, err = replayer.MaskJSON(wire)
				if err != nil || string(out) != string(wire) {
					t.Fatalf("%s changed original signed block: %s, %v", name, out, err)
				}
			}
		})
	}
}

/**
 * @brief 验证 Claude 转 Chat 后从 text 展示和回放签名思考
 * @param t 测试上下文
 */
func TestSignedChatThinkingTextRoundTrip(t *testing.T) {
	cfg := enabled()
	cfg.Words = []string{"private thought sample"}
	session := newSession(t, privacy.NewEngine(), "chat", cfg)
	const text = "想 private thought sample"
	masked, err := session.MaskText(text)
	if err != nil || masked == text {
		t.Fatalf("MaskText did not replace the value: %v", err)
	}
	wire := fmt.Appendf(nil, `{"choices":[{"message":{"reasoning":[{"type":"thinking","text":%q,"signature":"cHJvdmlkZXI="}]}}]}`, masked)
	visible, err := session.RestoreJSON(wire)
	if err != nil {
		t.Fatal(err)
	}
	thinking := gjson.GetBytes(visible, "choices.0.message.reasoning.0")
	if thinking.Get("text").Str != text || thinking.Get("signature").Str == "cHJvdmlkZXI=" {
		t.Fatalf("visible Chat reasoning = %s", thinking.Raw)
	}
	request := []byte(`{"messages":[{"role":"assistant","reasoning":[` + thinking.Raw + `]}]}`)
	var disabled *privacy.Session
	replay, err := disabled.MaskJSON(request)
	if err != nil {
		t.Fatal(err)
	}
	thinking = gjson.GetBytes(replay, "messages.0.reasoning.0")
	if thinking.Get("text").Str != masked || thinking.Get("signature").Str != "cHJvdmlkZXI=" {
		t.Fatalf("upstream Chat reasoning = %s", thinking.Raw)
	}
}

/**
 * @brief 在同一签名下还原多段 Responses 正文，回放不依赖对象键顺序或字典
 * @param t 测试上下文
 */
func TestSignedResponsesReasoningRoundTrip(t *testing.T) {
	const secret, vendor = "private thought sample", "cHJvdmlkZXI="
	cfg := enabled()
	cfg.Words = []string{secret}
	session := newSession(t, privacy.NewEngine(), "responses", cfg)
	token, err := session.MaskText(secret)
	if err != nil || token == secret {
		t.Fatalf("MaskText did not replace the value: %v", err)
	}
	first, second, summary := "想 "+secret+" / "+token, token+" 继续 "+token, "摘要 "+token
	wire := fmt.Appendf(nil, `{"output":[{"id":"r1","type":"reasoning","content":[{"type":"reasoning_text","text":%q},{"type":"reasoning_text","text":%q}],"signature":%q,"encrypted_content":%q,"summary":[{"type":"summary_text","text":%q},{"type":"summary_text","text":"unchanged"}],"note":%q}]}`, first, second, vendor, token, summary, token)
	visible, err := session.RestoreJSON(wire)
	if err != nil {
		t.Fatal(err)
	}
	item := gjson.GetBytes(visible, "output.0")
	fields := map[string]string{"content.0.text": "想 " + secret + " / " + secret,
		"content.1.text": secret + " 继续 " + secret, "summary.0.text": "摘要 " + secret,
		"summary.1.text": "unchanged", "encrypted_content": token, "note": secret}
	for path, want := range fields {
		if got := item.Get(path).Str; got != want {
			t.Fatalf("display %s = %q, want %q", path, got, want)
		}
	}
	sig := item.Get("signature").Str
	if sig == vendor {
		t.Fatal("signature did not carry replay information")
	}
	cipher := strings.Repeat("Q2lwaGVy", 640)
	request := fmt.Appendf(nil, `{"input":[{"encrypted_content":%q,"summary":[{"text":%q,"type":"summary_text"},{"text":"unchanged","type":"summary_text"}],"type":"reasoning","note":%q,"signature":%q,"content":[{"text":%q,"type":"reasoning_text"},{"text":%q,"type":"reasoning_text"}],"id":"r1"}]}`,
		cipher, fields["summary.0.text"], secret, sig, fields["content.0.text"], fields["content.1.text"])
	restarted := newSession(t, privacy.NewEngine(), "responses", cfg)
	cfg.Enabled = false
	for name, replayer := range map[string]*privacy.Session{
		"restarted": restarted, "disabled": newSession(t, privacy.NewEngine(), "responses", cfg), "absent": nil,
	} {
		t.Run(name, func(t *testing.T) {
			replay, err := replayer.MaskJSON(request)
			if err != nil {
				t.Fatal(err)
			}
			item := gjson.GetBytes(replay, "input.0")
			fields := map[string]string{"content.0.text": first, "content.1.text": second,
				"summary.0.text": summary, "summary.1.text": "unchanged", "signature": vendor, "encrypted_content": cipher}
			for path, want := range fields {
				if got := item.Get(path).Str; got != want {
					t.Fatalf("replay %s = %q, want %q", path, got, want)
				}
			}
			if note := item.Get("note").Str; (note != secret) != (name == "restarted") {
				t.Fatalf("ordinary sibling did not follow privacy policy: %q", note)
			}
		})
	}
	missing := fmt.Appendf(nil, `{"input":[{"type":"reasoning","signature":%q,"content":[{"text":%q},{"text":%q}]}]}`, sig, fields["content.0.text"], fields["content.1.text"])
	if _, err := restarted.MaskJSON(missing); !errors.Is(err, privacy.ErrInvalidReasoningSignature) {
		t.Fatalf("replay without a required field = %v", err)
	}

	// The HTTP execution session stores the Responses output array by itself.
	history, err := session.RestoreJSON([]byte(gjson.GetBytes(wire, "output").Raw))
	if err != nil || gjson.GetBytes(history, "0").Raw != item.Raw {
		t.Fatalf("restored history array changed the reasoning item: %s, %v", history, err)
	}
	var disabled *privacy.Session
	replayed, err := disabled.MaskJSON(fmt.Appendf(nil, `{"input":%s}`, history))
	if got := gjson.GetBytes(replayed, "input.0"); err != nil || got.Get("signature").Str != vendor ||
		got.Get("content.0.text").Str != first || got.Get("content.1.text").Str != second || got.Get("summary.0.text").Str != summary {
		t.Fatalf("replayed history array changed signed reasoning: %s, %v", replayed, err)
	}
}

/**
 * @brief 加密推理的载体保持不透明，同对象的普通文字仍参与脱敏和还原
 * @param t 测试上下文
 */
func TestEncryptedReasoningPreservesCarrierAndScansSiblings(t *testing.T) {
	const secret = "private thought sample"
	cfg := enabled()
	cfg.Words = []string{secret}
	session := newSession(t, privacy.NewEngine(), "encrypted", cfg)
	token, err := session.MaskText(secret)
	if err != nil || token == secret {
		t.Fatalf("MaskText did not replace the value: %v", err)
	}
	request := fmt.Appendf(nil, `{"metadata":{"type":"reasoning.encrypted","text":%q,"signature":%q,"nested":{"value":%q},"content":[{"type":"thinking","text":%q,"signature":%q}]},"messages":[{"reasoning_details":[{"type":"reasoning.encrypted","data":%q,"encrypted_content":%q,"text":%q}]}]}`,
		secret, token, secret, secret, token, token, token, secret)
	masked, err := session.MaskJSON(request)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"metadata.text", "metadata.nested.value", "metadata.signature", "metadata.content.0.text", "metadata.content.0.signature",
		"messages.0.reasoning_details.0.data", "messages.0.reasoning_details.0.encrypted_content", "messages.0.reasoning_details.0.text"} {
		if got := gjson.GetBytes(masked, path).Str; got != token {
			t.Fatalf("masked %s = %q, want %q", path, got, token)
		}
	}
	restored, err := session.RestoreJSON(masked)
	if err != nil || string(restored) != string(request) {
		t.Fatalf("restored encrypted reasoning = %s, %v", restored, err)
	}
}

/**
 * @brief 限制同一签名覆盖的替换数量及明文扩展，超限时拒绝生成封套
 * @param t 测试上下文
 */
func TestSignedReasoningRestoreRejectsCapacityOverflow(t *testing.T) {
	session := newSession(t, privacy.NewEngine(), "capacity", enabled())
	masked, err := session.MaskText("password=private-reasoning-sample")
	token := strings.TrimPrefix(masked, "password=")
	if err != nil || !strings.HasPrefix(token, "{{CCLOAD_") {
		t.Fatalf("MaskText did not produce a placeholder: %v", err)
	}
	first, second := strings.Repeat(token, privacy.MaxReasoningEdits/2), strings.Repeat(token, privacy.MaxReasoningEdits/2+1)
	tooMany := fmt.Appendf(nil, `{"type":"reasoning","signature":"abcd","content":[{"text":%q}],"summary":[{"text":%q}]}`, first, second)
	if _, err := session.RestoreJSON(tooMany); !errors.Is(err, privacy.ErrInvalidReasoningSignature) {
		t.Fatalf("restoring too many edits = %v", err)
	}
	const secretBytes = 64 << 10
	longSecret, err := session.MaskJSON(fmt.Appendf(nil, `{"arguments":{"password":%q}}`, strings.Repeat("q", secretBytes)))
	token = gjson.GetBytes(longSecret, "arguments.password").Str
	if err != nil || !strings.HasPrefix(token, "{{CCLOAD_") {
		t.Fatalf("MaskJSON did not produce a placeholder: %v", err)
	}
	tooLong := fmt.Appendf(nil, `{"type":"thinking","signature":"abcd","thinking":%q}`, strings.Repeat(token, (64<<20)/secretBytes+1))
	if _, err := session.RestoreJSON(tooLong); !errors.Is(err, privacy.ErrInvalidReasoningSignature) {
		t.Fatalf("restoring too much visible text = %v", err)
	}
	block := strings.Repeat(token, (32<<20)/secretBytes+1)
	tooLong = fmt.Appendf(nil, `{"content":[{"type":"thinking","signature":"abcd","thinking":%q},{"type":"thinking","signature":"abcd","thinking":%q}]}`, block, block)
	if _, err := session.RestoreJSON(tooLong); !errors.Is(err, privacy.ErrInvalidReasoningSignature) {
		t.Fatalf("restoring too much visible text across blocks = %v", err)
	}
}

func TestHasMappingsAndDisabledPassthrough(t *testing.T) {
	e := privacy.NewEngine()
	cfg := enabled()
	s := newSession(t, e, "scope", cfg)
	if e.HasMappings("scope") || e.HasMappings("other") {
		t.Fatal("new engine has mappings")
	}
	if _, err := s.MaskText("password=ExistingSecret123"); err != nil {
		t.Fatal(err)
	}
	if !e.HasMappings("scope") || e.HasMappings("other") {
		t.Fatal("mapping scope check failed")
	}
	cfg.Enabled = false
	disabled := newSession(t, e, "scope", cfg)
	if disabled.Enabled() || !s.Enabled() {
		t.Fatal("Enabled did not reflect the policy")
	}
	for _, body := range [][]byte{nil, []byte("not JSON"), []byte("[" + strings.Repeat("[", 150) + "0" + strings.Repeat("]", 151)), []byte(`{ "content": "password=AnotherSecret456" }`)} {
		out, err := disabled.MaskJSON(body)
		if err != nil || string(out) != string(body) {
			t.Fatal("disabled passthrough contract changed")
		}
	}
}

func TestMaskJSONRewritesOnlyChangedStrings(t *testing.T) {
	s := newSession(t, privacy.NewEngine(), "bytes", enabled())
	placeholder, err := s.MaskText("alice@company.com")
	if err != nil || placeholder == "alice@company.com" {
		t.Fatalf("email not masked: %q %v", placeholder, err)
	}
	body := `{ "z" : "mail alice@company.com", "a": 1e999, "m": {"b": 2.50, "a": "café \/ <ok>"} }`
	out, err := s.MaskJSON([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Replace(body, "alice@company.com", placeholder, 1); string(out) != want {
		t.Fatalf("MaskJSON = %s, want %s", out, want)
	}
	if restored, err := s.RestoreJSON(out); err != nil || string(restored) != body {
		t.Fatalf("RestoreJSON = %s %v", restored, err)
	}
}

func TestDictionaryEvictsIdleValuesAndFailsClosedWhenFull(t *testing.T) {
	e := privacy.NewEngine()
	now := time.Unix(1_700_000_000, 0)
	privacy.SetClock(e, func() time.Time { return now })
	cfg := enabled()
	cfg.Rules = []privacy.Rule{{Kind: "CUSTOM", Prefix: "local_"}}
	s := newSession(t, e, "scope", cfg)
	old, err := s.MaskText("local_oldvalue1")
	if err != nil {
		t.Fatal(err)
	}
	var body strings.Builder
	for i := range 4095 {
		fmt.Fprintf(&body, "local_%08d ", i)
	}
	if _, err := s.MaskText(body.String()); err != nil {
		t.Fatal(err)
	}
	// Every mapping may still be needed by an in-flight reply.
	if out, err := s.MaskText("local_newvalue1"); err == nil || out != "" {
		t.Fatalf("full dictionary returned %q %v", out, err)
	}
	now = now.Add(90 * time.Minute)
	if _, err := s.MaskText(body.String()); err != nil {
		t.Fatal(err)
	}
	fresh, err := s.MaskText("local_newvalue2")
	if err != nil || !strings.HasPrefix(fresh, "{{CCLOAD_CUSTOM_") {
		t.Fatalf("idle value was not evicted: %q %v", fresh, err)
	}
	if s.RestoreText(old) != old || s.RestoreText(fresh) != "local_newvalue2" {
		t.Fatal("eviction kept the idle value or lost the new one")
	}
	now = now.Add(25 * time.Hour)
	if e.HasMappings("scope") {
		t.Fatal("expired mappings still reported")
	}
}

/**
 * @brief 长短文本中的词表都按 Unicode 大小写折叠命中，并保留原始拼写供还原。
 * @param t 测试上下文。
 */
func TestAnyCaseWordsFollowUnicodeFolding(t *testing.T) {
	cfg := enabled()
	cfg.Words = []string{"Acme", "kelvin", "Café", "item�"}
	cfg.WordsAnyCase = true
	s := newSession(t, privacy.NewEngine(), "words", cfg)
	for _, text := range []string{
		"ACME acme Kelvin KELVIN CAFÉ café ITEM�",
		strings.Repeat("ordinary text ", 20) + "ACME acme kelvin KELVIN CAFÉ café ITEM\xff",
	} {
		out, err := s.MaskText(text)
		if err != nil || strings.Count(out, "{{CCLOAD_WORD_") != 7 {
			t.Fatalf("any-case words = %q %v", out, err)
		}
		if s.RestoreText(out) != text {
			t.Fatal("word round trip failed")
		}
	}
}

/**
 * @brief 验证多行文本的标签、大小写折叠、锚点和单词边界保持原有匹配语义。
 * @param t 测试上下文。
 */
func TestRulesMatchOnLaterLinesFoldedLabelsAndAnchors(t *testing.T) {
	cfg := enabled()
	placeholder := regexp.MustCompile(`\{\{CCLOAD_[A-Z][A-Z0-9_]{0,23}_[a-f0-9]{16}\}\}`)
	cfg.Rules = []privacy.Rule{
		{Kind: "START", Regex: `^start\d+`},
		{Kind: "END", Regex: `finish\d+$`},
		{Kind: "LINE", Regex: `(?m)^line\d+\b`},
		{Kind: "FOLDED", Regex: `(?i)sku:(item\d+)`},
		{Kind: "LEFT", Regex: `(?:^|[;:])tag(\d+)`},
		{Kind: "BLOCK", Regex: `(?s)BEGIN.+?END`},
		{Kind: "INVALID", Regex: `id�([0-9]+)`},
	}
	filler := strings.Repeat("plain line without labels\n", 50)
	cases := []struct {
		name, text   string
		masked, kept []string
	}{
		{"later lines", filler + "api_key = AbC123dEf456GhI789\nnext\nmail bob@mycompany.com\n" + filler + "密码：hunter2x",
			[]string{"AbC123dEf456GhI789", "bob@mycompany.com", "hunter2x"}, []string{filler + "api_key = ", "\nnext\nmail "}},
		{"long s label", "pa\u017F\u017Fword = Hunter2Hunter2", []string{"Hunter2Hunter2"}, nil},
		{"kelvin label", "API_\u212AEY = AbC123dEf456GhI789", []string{"AbC123dEf456GhI789"}, nil},
		{"text start anchor", "start1 start2\nstart3", []string{"start1"}, []string{"start2", "start3"}},
		{"text end anchor", "finish1\nfinish2\nfinish3", []string{"finish3"}, []string{"finish1\nfinish2\n"}},
		{"line start and word boundary", "x line1\nline2x\nline3, kept", []string{"line3"}, []string{"x line1\nline2x\n", ", kept"}},
		{"mixed fold windows", filler + "ſKu:item91; k sku:Item97, ſku:Item43; unrelated K", []string{"item91", "Item97", "Item43"}, []string{"ſKu:", "unrelated K"}},
		{"quoted short value", filler + "密钥为：“H7zP”", []string{"H7zP"}, []string{"密钥为：“", "”"}},
		{"left delimiter", "tag101,tag102 other;tag103", []string{"101", "103"}, []string{",tag102 other;tag"}},
		{"empty field before punctuation", "password= NEXT_123456789={}", nil, []string{"password= NEXT_123456789={}"}},
		{"field name inside previous assignment", filler + "x=cloudPaſſwordSuffix\" \t: \"Daisy9Opal21\"", []string{"Daisy9Opal21"}, []string{"x=cloudPaſſwordSuffix\" \t: \""}},
		{"short multilingual assignment", "note: test; API 키 = Q4z8", []string{"Q4z8"}, []string{"note: test; API 키 = "}},
		{"folded assignment value", "X-Auth-Key: abcd1234Kefg5678", []string{"abcd1234Kefg5678"}, []string{"X-Auth-Key: "}},
		{"multiline custom rule", "x BEGIN\nmiddle\nEND y", []string{"BEGIN\nmiddle\nEND"}, []string{"x ", " y"}},
		{"invalid UTF-8 and literal replacement character", filler + "id\xff123;id�456", []string{"123", "456"}, []string{"id\xff", ";id�"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession(t, privacy.NewEngine(), "rules", cfg)
			out, err := s.MaskText(tc.text)
			if err != nil {
				t.Fatal(err)
			}
			// 随机摘要可能恰好包含待检测的短数字。
			visible := placeholder.ReplaceAllString(out, "\x00")
			for _, value := range tc.masked {
				if strings.Contains(visible, value) {
					t.Errorf("did not mask %q: %q", value, out)
				}
			}
			for _, value := range tc.kept {
				if !strings.Contains(visible, value) {
					t.Errorf("changed %q: %q", value, out)
				}
			}
			if restored := s.RestoreText(out); restored != tc.text {
				t.Fatalf("restored %q, want %q", restored, tc.text)
			}
		})
	}
}

/**
 * @brief 已编码的长行中，保留引号、转义和标点，只替换凭据值与自定义捕获内容。
 * @param t 测试上下文。
 */
func TestMaskLongJSONStringWithPunctuation(t *testing.T) {
	cfg := enabled()
	cfg.Rules = []privacy.Rule{{Kind: "TICKET", Regex: `ticket\{([^}]+)\}`}}
	session := newSession(t, privacy.NewEngine(), "long-line", cfg)
	const credential = "SampleValueA42"
	const ticket = `region/alpha, stage: "ready"`
	const retained = `; note="first\tsecond"`
	filler := strings.Repeat(`report, docs\token.go:45; key lookup. `, 640)
	transcript := filler + `"api_key" = "` + credential + `", ticket{` + ticket + `}` + retained
	body, err := json.Marshal(map[string]string{"conversation": transcript})
	if err != nil {
		t.Fatal(err)
	}
	masked, err := session.MaskJSON(body)
	if err != nil {
		t.Fatal(err)
	}
	content := gjson.GetBytes(masked, "conversation").Str
	placeholders := regexp.MustCompile(`\{\{CCLOAD_(?:SECRET|TICKET)_[a-f0-9]{16}\}\}`)
	want := filler + `"api_key" = "<masked>", ticket{<masked>}` + retained
	if got := placeholders.ReplaceAllString(content, "<masked>"); got != want {
		t.Fatalf("masked suffix after %d-byte prefix = %q", len(filler), strings.TrimPrefix(got, filler))
	}
	restored, err := session.RestoreJSON(masked)
	if err != nil || gjson.GetBytes(restored, "conversation").Str != transcript {
		t.Fatalf("long conversation did not round trip: %v", err)
	}
}

func TestToolPayloadProtocolNamedFieldsAreUserData(t *testing.T) {
	const secret = "sk-proj-ABCDEFabcdef012345678901234567890"
	payload := map[string]any{}
	for _, key := range []string{"signature", "encrypted_content", "thoughtSignature", "thought_signature", "name", "model", "id", "user_id", "image_url", "input_audio", "url"} {
		payload[key] = secret
	}
	payload["source"] = map[string]string{"type": "base64", "data": secret}
	payload["audio"] = map[string]string{"data": secret}
	payload["binary"] = "data:image/png;base64," + secret
	body := map[string]any{
		"signature": secret, "encrypted_content": secret, "name": secret, "model": secret, "id": secret,
		"image_url": map[string]string{"url": secret},
		"source":    map[string]string{"type": "base64", "data": secret},
		"content":   []any{map[string]any{"type": "tool_use", "name": "read", "id": "tool-1", "input": payload}},
		"input":     []any{map[string]any{"type": "function_call_output", "call_id": "tool-1", "output": payload}},
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	s := newSession(t, privacy.NewEngine(), "payload", enabled())
	masked, err := s.MaskJSON(encoded)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(masked, &doc); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"signature", "encrypted_content", "name", "model", "id"} {
		if doc[key] != secret {
			t.Errorf("outer protocol field %s changed", key)
		}
	}
	if doc["image_url"].(map[string]any)["url"] != secret || doc["source"].(map[string]any)["data"] != secret {
		t.Fatal("outer binary/image protocol fields changed")
	}
	toolInput := doc["content"].([]any)[0].(map[string]any)["input"].(map[string]any)
	toolOutput := doc["input"].([]any)[0].(map[string]any)["output"].(map[string]any)
	for _, data := range []map[string]any{toolInput, toolOutput} {
		for key := range payload {
			if key == "binary" {
				continue
			}
			value, err := json.Marshal(data[key])
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(value), secret) {
				t.Errorf("tool data field %s escaped masking: %s", key, value)
			}
		}
		if data["binary"] != "data:image/png;base64,"+secret {
			t.Fatal("data URI changed inside tool payload")
		}
	}
	restored, err := s.RestoreJSON(masked)
	if err != nil || string(restored) != string(encoded) {
		t.Fatalf("tool payload did not restore: %s %v", restored, err)
	}
}

/**
 * @brief 重叠命中和工具字段中的敏感类型同样能阻止外发，预览仍展示脱敏效果。
 * @param t 测试上下文。
 */
func TestBlockKinds(t *testing.T) {
	t.Parallel()
	key := "ghp_" + strings.Repeat("Ab14", 9)
	cfg := enabled()
	cfg.Words = []string{"project " + key}
	cfg.Rules = []privacy.Rule{{Kind: "PROJECT", Prefix: "project_"}}
	cfg.BlockKinds = []string{"API_KEY", "PROJECT"}
	cfg.Allow = []string{"project_public123"}
	session := newSession(t, privacy.NewEngine(), "client", cfg)
	text := "project " + key + " project_private123 " + key + " project_public123"
	overlap, err := privacy.Preview(cfg, text)
	if err != nil || !slices.Equal(overlap.BlockedKinds, []string{"API_KEY", "PROJECT"}) || len(overlap.Hits) == 0 || overlap.Hits[0].Kind != "WORD" {
		t.Fatalf("blocking kinds must include hidden matches once in encounter order: %+v %v", overlap, err)
	}
	if masked, err := session.MaskText(text); !errors.Is(err, privacy.ErrBlocked) || err.Error() != "request blocked by privacy policy: API_KEY, PROJECT" || masked != "" {
		t.Fatalf("unexpected overlap block: %q %v", masked, err)
	}
	tool := fmt.Sprintf(`{"allowed":"project_public123","key":%q,"project":"project_private123","again":%q}`, key, key)
	body := fmt.Sprintf(`{"messages":[{"role":"tool","content":%q}]}`, tool)
	if masked, err := session.MaskJSON([]byte(body)); !errors.Is(err, privacy.ErrBlocked) || err.Error() != "request blocked by privacy policy: API_KEY, PROJECT" || len(masked) != 0 {
		t.Fatalf("unexpected tool result block: %s %v", masked, err)
	}
	for _, text := range []string{"project " + key, "project_private123"} {
		if masked, err := session.MaskText(text); !errors.Is(err, privacy.ErrBlocked) || masked != "" {
			t.Fatalf("expected block, got %q %v", masked, err)
		}
		preview, err := privacy.Preview(cfg, text)
		if err != nil || !preview.Blocked || len(preview.Hits) != 1 || preview.Masked != preview.Hits[0].Placeholder {
			t.Fatalf("unexpected preview: %+v %v", preview, err)
		}
	}
	for _, body := range []string{
		fmt.Sprintf(`{"arguments":{"password":%q}}`, key),
		fmt.Sprintf(`{"messages":[{"role":"tool","content":%q}]}`, fmt.Sprintf(`{"password":%q}`, key)),
	} {
		if masked, err := session.MaskJSON([]byte(body)); !errors.Is(err, privacy.ErrBlocked) || err.Error() != "request blocked by privacy policy: API_KEY" || len(masked) != 0 {
			t.Fatalf("expected tool field block, got %s %v", masked, err)
		}
	}
	if masked, err := session.MaskText("project_public123"); err != nil || masked != "project_public123" {
		t.Fatalf("allowed text changed: %q %v", masked, err)
	}
	cfg.Secrets = false
	if _, err := privacy.NewPolicy(cfg); err == nil {
		t.Fatal("blocking a kind whose detection is disabled must be rejected")
	}
	cfg.Secrets, cfg.Words = true, nil
	cfg.BlockKinds = []string{"WORD"}
	if _, err := privacy.NewPolicy(cfg); err == nil {
		t.Fatal("blocking WORD without words must be rejected")
	}
}

/**
 * @brief 被拦截的请求不提交，前面字段的新映射不进入共享字典，原有映射继续有效。
 * @param t 测试上下文。
 */
func TestBlockedDocumentPreservesOnlyPriorMappings(t *testing.T) {
	t.Parallel()
	e := privacy.NewEngine()
	cfg := enabled()
	cfg.Words = []string{"forbidden"}
	cfg.BlockKinds = []string{"WORD"}
	p, err := privacy.NewPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	seed := e.RequestSession("client", p)
	const old = "Authorization: Bearer OldCredential981"
	first, err := seed.MaskText(old)
	if err != nil || first == old {
		t.Fatalf("seed = %q %v", first, err)
	}
	if err := seed.CommitMappings(nil); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"messages":[{"content":"Cookie: SID=NewCredential248"},{"content":"forbidden"}]}`)
	if _, err = e.RequestSession("client", p).MaskJSON(body); !errors.Is(err, privacy.ErrBlocked) {
		t.Fatalf("expected policy rejection, got %v", err)
	}
	current := e.RequestSession("client", p)
	if got, err := current.MaskText("NewCredential248"); err != nil || got != "NewCredential248" || current.RestoreText(first) != old {
		t.Fatalf("blocked document changed dictionary: %q %v", got, err)
	}
	if _, n, _ := e.Stats(); n != 1 {
		t.Fatalf("retained %d mappings, want only the previous one", n)
	}
}

/**
 * @brief 同一值的并发提交保持一个稳定占位符，重用映射时刷新整个作用域的有效期。
 * @param t 测试上下文。
 */
func TestRequestMappingCommitAndReuse(t *testing.T) {
	e := privacy.NewEngine()
	now := time.Now()
	privacy.SetClock(e, func() time.Time { return now })
	cfg := enabled()
	cfg.Words = []string{"forbidden"}
	cfg.BlockKinds = []string{"WORD"}
	p, err := privacy.NewPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	const original = "Authorization: Bearer SharedValue345"
	a, b := e.RequestSession("client", p), e.RequestSession("client", p)
	masked, err := a.MaskText(original)
	if err != nil || masked == original {
		t.Fatalf("first scan = %q %v", masked, err)
	}
	if got, err := b.MaskText(original); err != nil || got != masked || e.HasMappings("client") {
		t.Fatalf("uncommitted mappings visible or unstable: %q %v", got, err)
	}
	var wg sync.WaitGroup
	for _, session := range []*privacy.Session{a, b} {
		wg.Go(func() {
			if err := session.CommitMappings(nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if _, n, _ := e.Stats(); n != 1 {
		t.Fatalf("concurrent commits retained %d entries", n)
	}
	now = now.Add(23 * time.Hour)
	next := e.RequestSession("client", p)
	if got, err := next.MaskText(original); err != nil || got != masked {
		t.Fatalf("reused mapping = %q %v", got, err)
	}
	if err := next.CommitMappings(nil); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if !e.HasMappings("client") || next.RestoreText(masked) != original {
		t.Fatal("reused mapping expired too early")
	}
}

/**
 * @brief 并发请求按不同类型遮蔽同一新值时都能提交，各自外发的占位符都可还原，字典只保留一个原值。
 * @param t 测试上下文。
 */
func TestConcurrentCommitsOfSameValueWithDifferentKinds(t *testing.T) {
	t.Parallel()
	e := privacy.NewEngine()
	cfg := enabled()
	cfg.Words = []string{"forbidden"}
	cfg.BlockKinds = []string{"WORD"}
	p, err := privacy.NewPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	texts := []string{"密码=Zq81xk92LmNp", "api_key=Zq81xk92LmNp"}
	sessions := []*privacy.Session{e.RequestSession("client", p), e.RequestSession("client", p)}
	masked := make([]string, len(texts))
	for i, text := range texts {
		if masked[i], err = sessions[i].MaskText(text); err != nil || masked[i] == text {
			t.Fatalf("mask %q = %q %v", text, masked[i], err)
		}
	}
	if strings.TrimPrefix(masked[0], "密码=") == strings.TrimPrefix(masked[1], "api_key=") {
		t.Fatalf("expected kind-specific placeholders: %q", masked)
	}
	for _, session := range sessions {
		if err := session.CommitMappings(nil); err != nil {
			t.Fatalf("concurrent commit rejected: %v", err)
		}
	}
	reader := e.RequestSession("client", p)
	for i, text := range texts {
		if got := reader.RestoreText(masked[i]); got != text {
			t.Fatalf("restore %q = %q", masked[i], got)
		}
	}
	if _, n, _ := e.Stats(); n != 1 {
		t.Fatalf("retained %d entries, want one value", n)
	}
}

/**
 * @brief 判档只发布实际发送的映射，业务随后被拒绝时不能留下其他入口原值。
 * @param t 测试上下文。
 */
func TestDecisionCommitOnlyIncludesSentValues(t *testing.T) {
	t.Parallel()
	e := privacy.NewEngine()
	cfg := enabled()
	cfg.Words = []string{"forbidden"}
	cfg.BlockKinds = []string{"WORD"}
	p, err := privacy.NewPolicy(cfg)
	if err != nil {
		t.Fatal(err)
	}
	request := e.RequestSession("client", p)
	visible, err := request.MaskText("Authorization: Bearer VisibleExample123")
	if err != nil {
		t.Fatal(err)
	}
	hidden, err := request.MaskText("Cookie: SID=HiddenExample456")
	if err != nil || hidden == "Cookie: SID=HiddenExample456" {
		t.Fatalf("business-only credential was not masked: %q %v", hidden, err)
	}
	judge := request.DecisionSession()
	body, err := judge.MaskJSON(fmt.Appendf(nil, `{"content":%q}`, visible))
	if err != nil {
		t.Fatal(err)
	}
	if err := judge.CommitMappings(body); err != nil {
		t.Fatal(err)
	}
	if _, err := request.MaskText("forbidden"); !errors.Is(err, privacy.ErrBlocked) {
		t.Fatalf("business request not blocked: %v", err)
	}
	next := e.RequestSession("client", p)
	if _, n, _ := e.Stats(); n != 1 || next.RestoreText(visible) != "Authorization: Bearer VisibleExample123" || next.RestoreText(hidden) != hidden {
		t.Fatalf("expected only the decision mapping, found %d", n)
	}
}

func TestPreviewForcesEnabledAndListsDistinctHits(t *testing.T) {
	cfg := privacy.DefaultConfig() // Enabled is false; Preview must still mask.
	cfg.Secrets = false
	cfg.Words = []string{"Project Falcon"}
	cfg.Rules = []privacy.Rule{{Kind: "RELAY", Prefix: "relay_"}}
	cfg.Allow = []string{"relay_ALLOWED123"}
	literal := "{{CCLOAD_RELAY_0123456789abcdef}}"
	text := "relay_ABCDEF123456 Project Falcon relay_ABCDEF123456 relay_ALLOWED123 " + literal
	result, err := privacy.Preview(cfg, text)
	if err != nil {
		t.Fatal(err)
	}
	masked, hits := result.Masked, result.Hits
	if len(hits) != 2 || hits[0].Kind != "RELAY" || hits[0].Value != "relay_ABCDEF123456" || hits[1].Kind != "WORD" || hits[1].Value != "Project Falcon" {
		t.Fatalf("unexpected hits: %+v", hits)
	}
	want := hits[0].Placeholder + " " + hits[1].Placeholder + " " + hits[0].Placeholder + " relay_ALLOWED123 " + literal
	if masked != want {
		t.Fatalf("masked = %q, want %q", masked, want)
	}

	// Each preview uses its own engine key, so placeholders never repeat.
	if again, _ := privacy.Preview(cfg, text); again.Masked == masked {
		t.Fatal("preview reused an engine")
	}

	clean, err := privacy.Preview(cfg, "nothing sensitive")
	if err != nil || clean.Masked != "nothing sensitive" || len(clean.Hits) != 0 {
		t.Fatalf("clean preview: %+v %v", clean, err)
	}
	if _, err := privacy.Preview(privacy.Config{Rules: []privacy.Rule{{Kind: "bad"}}}, "x"); err == nil {
		t.Fatal("invalid config previewed")
	}
}

func TestCountSentGroupsDistinctSentPlaceholders(t *testing.T) {
	e := privacy.NewEngine()
	cfg := enabled()
	cfg.Words = []string{"Orion"}
	cfg.Rules = []privacy.Rule{{Kind: "EMAIL", Regex: "ticket#[a-z]+"}}
	s := newSession(t, e, "scope", cfg)
	masked, err := s.MaskText("sk-proj-ABcDef012345678901234567890123456 alice@company.com 00:1A:2B:3C:4D:5E Orion ticket#alpha")
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := newSession(t, e, "other", cfg).MaskText("alice@mycompany.com")
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(masked + masked + foreign + "{{CCLOAD_EMAIL_0123456789abcdef}}")
	want := privacy.Counts{Secret: 1, Personal: 2, Word: 1, Custom: 1}
	if got := s.CountSent(body); got != want || got.Total() != 5 {
		t.Fatalf("CountSent = %+v total %d, want %+v; masked %q", got, got.Total(), want, masked)
	}
	if got := s.CountSent([]byte(masked)); got != want {
		t.Fatalf("repeated CountSent = %+v, want %+v", got, want)
	}
	if got := s.SentCounts(); got != want {
		t.Fatalf("SentCounts after repeat = %+v, want %+v", got, want)
	}
	extra, err := s.MaskText("alice@mycompany.com")
	if err != nil {
		t.Fatal(err)
	}
	if got := s.CountSent([]byte(extra)); got != (privacy.Counts{Personal: 1}) {
		t.Fatalf("CountSent(extra) = %+v", got)
	}
	if got, want := s.SentCounts(), (privacy.Counts{Secret: 1, Personal: 3, Word: 1, Custom: 1}); got != want {
		t.Fatalf("SentCounts union = %+v, want %+v", got, want)
	}

	cfg.Enabled = false
	disabled := newSession(t, e, "scope", cfg)
	if got := disabled.CountSent(body); got != (privacy.Counts{}) || disabled.SentCounts() != (privacy.Counts{}) {
		t.Fatalf("disabled session counted %+v / %+v", got, disabled.SentCounts())
	}
	var nilSession *privacy.Session
	if got := nilSession.CountSent(body); got != (privacy.Counts{}) || nilSession.SentCounts() != (privacy.Counts{}) {
		t.Fatalf("nil session counted %+v", got)
	}
}

/**
 * @brief 正常还原按出现次数累计，示例前缀和内部历史还原不影响成功计数。
 * @param t 测试句柄。
 */
func TestRestoredTokensCountsObservedOccurrences(t *testing.T) {
	s := newSession(t, privacy.NewEngine(), "scope", enabled())
	p, err := s.MaskText("alice@company.com")
	if err != nil {
		t.Fatal(err)
	}
	observer := s.ObserveRestoration()
	observer.RestoreText(p + " " + p + " {{CCLOAD_broken")
	if observer.RestoredTokens() != 2 || observer.UnrestoredTokens() != 0 || !observer.HasUnrecognizedMarkers() {
		t.Fatalf("restored %d unrestored %d, want 2 and 0 with an unrecognized prefix", observer.RestoredTokens(), observer.UnrestoredTokens())
	}
	s.RestoreText(p)
	if s.RestoredTokens() != 0 {
		t.Fatalf("internal restore counted %d", s.RestoredTokens())
	}
}

/**
 * @brief 按外发时的有效映射区分真实还原失败和示例，过期后同一标记的变体只计一次。
 * @param t 测试句柄。
 */
func TestRestorationTracksSentMappingsAcrossExpiry(t *testing.T) {
	e := privacy.NewEngine()
	now := time.Unix(1_700_000_000, 0)
	privacy.SetClock(e, func() time.Time { return now })
	s := newSession(t, e, "caller", enabled())
	observer := s.ObserveRestoration()
	const original = "alice" + "@example.org"
	token, err := s.MaskText(original)
	if err != nil || token == original {
		t.Fatalf("masking failed: %v", err)
	}
	const example = "{{CCLOAD_EMAIL_0123456789abcdef}}"
	if got := s.CountSent([]byte(token + " " + example)); got.Total() != 1 {
		t.Fatalf("sent counts = %+v", got)
	}
	if got := observer.RestoreText(token); got != original || observer.HasUnrecognizedMarkers() || observer.UnrestoredTokens() != 0 {
		t.Fatalf("live token was not restored cleanly: %q", got)
	}
	other := newSession(t, e, "other", enabled()).ObserveRestoration()
	if got := other.RestoreText(token); got != token || !other.HasUnrecognizedMarkers() || other.UnrestoredTokens() != 0 {
		t.Fatal("another caller's token should remain unrecognized")
	}
	now = now.Add(25 * time.Hour)
	encoded := "%7B%7B" + token[2:len(token)-2] + "%7D%7D"
	if got, found := observer.RestorePlaceholder(encoded); found || got != encoded || observer.UnrestoredTokens() != 1 || observer.HasUnrecognizedMarkers() {
		t.Fatal("expired sent token should count as one confirmed failure")
	}
	repeated := strings.ToUpper(token) + " " + token + " " + example
	if got := observer.RestoreText(repeated); got != repeated || observer.UnrestoredTokens() != 1 || !observer.HasUnrecognizedMarkers() {
		t.Fatal("repeated variants or example changed the confirmed failure count")
	}
}

/**
 * @brief 验证格式不对的占位符密钥被拒绝，而不是退回随机密钥
 * @param t 测试上下文
 */
func TestNewEngineWithKeyRejectsMalformedKey(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"", "abcd", strings.Repeat("z", 64), strings.Repeat("ab", 33)} {
		if engine, err := privacy.NewEngineWithKey(key); err == nil || engine != nil {
			t.Errorf("NewEngineWithKey(%q) = %v, %v, want error", key, engine, err)
		}
	}
}

func TestEngineStatsReportsLiveDictionary(t *testing.T) {
	e := privacy.NewEngine()
	now := time.Now()
	privacy.SetClock(e, func() time.Time { return now })
	if scopes, entries, size := e.Stats(); scopes != 0 || entries != 0 || size != 0 {
		t.Fatalf("new engine Stats = %d %d %d", scopes, entries, size)
	}
	for _, scope := range []string{"a", "b"} {
		if _, err := newSession(t, e, scope, enabled()).MaskText("alice@company.com"); err != nil {
			t.Fatal(err)
		}
	}
	if scopes, entries, size := e.Stats(); scopes != 2 || entries != 2 || size <= 0 {
		t.Fatalf("Stats = %d %d %d, want 2 2 >0", scopes, entries, size)
	}
	privacy.SetClock(e, func() time.Time { return now.Add(25 * time.Hour) })
	if scopes, entries, size := e.Stats(); scopes != 0 || entries != 0 || size != 0 {
		t.Fatalf("expired Stats = %d %d %d", scopes, entries, size)
	}
}

/**
 * @brief 按字节还原签名文本，并保留厂商分片拼接与标准 base64 往返
 * @param t 测试上下文
 */
func TestReasoningSignatureReplay(t *testing.T) {
	const (
		vendor  = "Y2xhdWRlIHNpZ25hdHVyZQ=="
		first   = "{{CCLOAD_WORD_0123456789abcdef}}"
		second  = "{{CCLOAD_PASSWORD_fedcba9876543210}}"
		secret  = "凭据-abc"
		visible = "想了 " + secret + " 再看 z。"
	)
	edits := []privacy.ReasoningEdit{
		{Offset: len("想了 "), Length: len(secret), Placeholder: first},
		{Offset: len("想了 " + secret + " 再看 "), Length: 1, Placeholder: second},
	}
	wrapped, err := privacy.WrapReasoningSignature(vendor[:7], edits)
	if err != nil {
		t.Fatal(err)
	}
	wrapped += vendor[7:]
	decoded, err := base64.StdEncoding.DecodeString(wrapped)
	if err != nil || strings.Contains(string(decoded), secret) {
		t.Fatalf("invalid base64 or visible secret in capsule: %v", err)
	}
	gotSignature, gotText, err := privacy.UnwrapReasoningSignature(base64.StdEncoding.EncodeToString(decoded), visible)
	if want := "想了 " + first + " 再看 " + second + "。"; err != nil || gotSignature != vendor || gotText != want {
		t.Fatalf("unexpected replay: signature=%q, text=%q, err=%v", gotSignature, gotText, err)
	}
	unchanged, err := privacy.WrapReasoningSignature(vendor, nil)
	if err != nil || unchanged != vendor {
		t.Fatalf("signature without edits changed: %q, %v", unchanged, err)
	}
	gotSignature, gotText, err = privacy.UnwrapReasoningSignature(vendor, visible)
	if err != nil || gotSignature != vendor || gotText != visible {
		t.Fatalf("native signed block changed: signature=%q, text=%q, err=%v", gotSignature, gotText, err)
	}
}

/**
 * @brief 跨签名块的占位符按原始分片重放，包括可见正文为空的续片
 * @param t 测试上下文
 */
func TestReasoningSignatureReplaysPartialPlaceholders(t *testing.T) {
	const token = "{{CCLOAD_WORD_0123456789abcdef}}"
	for _, part := range []struct {
		signature string
		visible   string
		text      string
		edit      privacy.ReasoningEdit
	}{
		{"first", "想凭据", "想" + token[:9], privacy.ReasoningEdit{Offset: len("想"), Length: len("凭据"), Placeholder: token, TokenEnd: 9}},
		{"middle", "", token[9:21], privacy.ReasoningEdit{Placeholder: token, TokenStart: 9, TokenEnd: 21}},
		{"last", "结束", token[21:] + "结束", privacy.ReasoningEdit{Placeholder: token, TokenStart: 21, TokenEnd: len(token)}},
		{"suffix", "先", "先" + token[21:], privacy.ReasoningEdit{Offset: len("先"), Placeholder: token, TokenStart: 21, TokenEnd: len(token)}},
	} {
		wrapped, err := privacy.WrapReasoningSignature(part.signature, []privacy.ReasoningEdit{part.edit})
		if err != nil {
			t.Fatal(err)
		}
		signature, text, err := privacy.UnwrapReasoningSignature(wrapped, part.visible)
		if err != nil || signature != part.signature || text != part.text {
			t.Fatalf("unexpected partial replay: signature=%q, text=%q, err=%v", signature, text, err)
		}
	}
}

/**
 * @brief 封套损坏、包含越界编辑或试图替换进普通字符串时拒绝重放
 * @param t 测试上下文
 */
func TestReasoningSignatureRejectsInvalidReplay(t *testing.T) {
	const (
		placeholder = "{{CCLOAD_WORD_0123456789abcdef}}"
		token       = `"` + placeholder + `"`
	)
	wrapPayload := func(payload, signature string) string {
		for len(payload)%3 != 0 {
			payload += " "
		}
		encoded := base64.StdEncoding.EncodeToString([]byte(payload))
		return fmt.Sprintf("%s%08x%s%s", privacy.ReasoningSignaturePrefix, len(encoded), encoded, signature)
	}
	for name, signature := range map[string]string{
		"truncated length":       privacy.ReasoningSignaturePrefix + "001",
		"overlong patch":         privacy.ReasoningSignaturePrefix + "fffffffcAAAAabcd",
		"invalid base64":         privacy.ReasoningSignaturePrefix + "00000004....abcd",
		"missing vendor":         wrapPayload(`[{"offset":0,"length":3,"placeholder":`+token+`}]`, ""),
		"trailing data":          wrapPayload(`[{"offset":0,"length":3,"placeholder":`+token+`}][]`, "abcd"),
		"unknown field":          wrapPayload(`[{"offset":0,"length":3,"placeholder":`+token+`,"text":"extra"}]`, "abcd"),
		"no edits":               wrapPayload(`[]`, "abcd"),
		"out of range":           wrapPayload(`[{"offset":0,"length":5,"placeholder":`+token+`}]`, "abcd"),
		"negative":               wrapPayload(`[{"offset":-1,"length":1,"placeholder":`+token+`}]`, "abcd"),
		"token prefix":           wrapPayload(`[{"offset":0,"length":3,"placeholder":"x{{CCLOAD_WORD_0123456789abcdef}}"}]`, "abcd"),
		"overlap":                wrapPayload(`[{"offset":0,"length":4,"placeholder":`+token+`},{"offset":3,"length":1,"placeholder":`+token+`}]`, "abcd"),
		"split rune":             wrapPayload(`[{"offset":1,"length":3,"placeholder":`+token+`}]`, "abcd"),
		"insert within rune":     wrapPayload(`[{"offset":1,"length":0,"placeholder":`+token+`,"token_end":2}]`, "abcd"),
		"insert full token":      wrapPayload(`[{"offset":4,"length":0,"placeholder":`+token+`}]`, "abcd"),
		"explicit full token":    wrapPayload(fmt.Sprintf(`[{"offset":4,"length":0,"placeholder":%s,"token_end":%d}]`, token, len(placeholder)), "abcd"),
		"negative token start":   wrapPayload(`[{"offset":0,"length":3,"placeholder":`+token+`,"token_start":-1,"token_end":2}]`, "abcd"),
		"empty token segment":    wrapPayload(`[{"offset":0,"length":3,"placeholder":`+token+`,"token_start":5,"token_end":5}]`, "abcd"),
		"token end out of range": wrapPayload(fmt.Sprintf(`[{"offset":0,"length":3,"placeholder":%s,"token_end":%d}]`, token, len(placeholder)+1), "abcd"),
	} {
		t.Run(name, func(t *testing.T) {
			gotSignature, gotText, err := privacy.UnwrapReasoningSignature(signature, "想a")
			if !errors.Is(err, privacy.ErrInvalidReasoningSignature) || gotSignature != "" || gotText != "" {
				t.Fatalf("malformed replay accepted: signature=%q, text=%q, err=%v", gotSignature, gotText, err)
			}
		})
	}
	if _, err := privacy.WrapReasoningSignature("abcd", []privacy.ReasoningEdit{{
		Offset: (64 << 20) - 1, Length: 1, Placeholder: "{{CCLOAD_WORD_0123456789abcdef}}",
	}}); !errors.Is(err, privacy.ErrInvalidReasoningSignature) {
		t.Fatalf("oversized reconstructed text accepted: %v", err)
	}
	if _, err := privacy.WrapReasoningSignature("abcd", []privacy.ReasoningEdit{{
		Offset: (64 << 20) - 1, Placeholder: "{{CCLOAD_WORD_0123456789abcdef}}", TokenEnd: 1,
	}}); err != nil {
		t.Fatalf("partial replay within text limit rejected: %v", err)
	}
}
