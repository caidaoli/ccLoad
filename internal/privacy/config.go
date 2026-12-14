// Package privacy masks sensitive text before it leaves the gateway and restores
// the original values from bounded, process-local, scope-isolated memory.
package privacy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Rule matches its first participating capture group, or the whole match when
// there are no groups. Prefix and Regex are mutually exclusive.
type Rule struct {
	Kind   string `json:"kind"`
	Prefix string `json:"prefix,omitempty"`
	Regex  string `json:"regex,omitempty"`
}

/**
 * @brief 脱敏配置。个人信息子类依赖 Personal，词表和自定义规则独立生效。
 */
type Config struct {
	Enabled      bool            `json:"enabled"`
	Secrets      bool            `json:"secrets"`
	Personal     bool            `json:"personal"`
	Kinds        map[string]bool `json:"kinds"`
	Words        []string        `json:"words"`
	WordsAnyCase bool            `json:"words_any_case"`
	WordsWhole   bool            `json:"words_whole"`
	Rules        []Rule          `json:"rules"`
	Allow        []string        `json:"allow"`
	BlockKinds   []string        `json:"block_kinds,omitempty"` ///< 已启用且允许名单未豁免的命中类型，命中即阻止外发。
}

// DefaultConfig leaves masking disabled until the user opts in.
func DefaultConfig() Config {
	return Config{Secrets: true, Kinds: map[string]bool{
		"ssn": true, "passport": true, "iban": true, "birthday": true,
		"mac": true, "serial": true, "home": false, "userhost": false,
		"ip": false, "bucket": false,
	}, Words: []string{}, Rules: []Rule{}, Allow: []string{}}
}

var kindPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,23}$`)

// ParseConfig merges omitted fields with defaults and rejects malformed or
// excessive configuration. Error messages never echo configuration values.
func ParseConfig(raw string) (Config, error) {
	c := DefaultConfig()
	if strings.TrimSpace(raw) == "" {
		return c, nil
	}
	if len(raw) > 2<<20 {
		return Config{}, errors.New("privacy configuration exceeds 2 MiB")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil || fields == nil {
		return Config{}, errors.New("privacy configuration must be a JSON object")
	}
	for k, value := range fields {
		switch k {
		case "enabled", "secrets", "personal", "kinds", "words", "words_any_case", "words_whole", "rules", "allow", "block_kinds":
		default:
			return Config{}, errors.New("unknown privacy configuration field")
		}
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return Config{}, errors.New("privacy configuration fields cannot be null")
		}
		if k == "rules" {
			var rules []map[string]json.RawMessage
			if err := json.Unmarshal(value, &rules); err != nil {
				return Config{}, errors.New("privacy rules must be an array of objects")
			}
			for _, rule := range rules {
				for field, raw := range rule {
					var text string
					if field != "kind" && field != "prefix" && field != "regex" || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &text) != nil {
						return Config{}, errors.New("invalid privacy rule field or type")
					}
				}
			}
		}
		if k == "kinds" {
			var kinds map[string]json.RawMessage
			if err := json.Unmarshal(value, &kinds); err != nil {
				return Config{}, errors.New("privacy kinds must be an object of booleans")
			}
			// Unknown categories are rejected by validate.
			for _, v := range kinds {
				if string(v) != "true" && string(v) != "false" {
					return Config{}, errors.New("privacy kinds contain an unknown category or non-boolean value")
				}
			}
		}
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return Config{}, errors.New("invalid privacy configuration field or type")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return Config{}, errors.New("privacy configuration must contain one JSON object")
	}
	if err := c.validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// validate normalizes rule kinds and enforces the limits shared by stored and
// programmatic configurations. Callers must pass a private copy.
func (c *Config) validate() error {
	defaults := DefaultConfig().Kinds
	for kind := range c.Kinds {
		if _, ok := defaults[kind]; !ok {
			return errors.New("privacy kinds contain an unknown category or non-boolean value")
		}
	}
	if len(c.Words) > 256 || len(c.Allow) > 256 || len(c.Rules) > 32 {
		return errors.New("privacy configuration has too many words, allow entries, or rules")
	}
	for _, list := range [][]string{c.Words, c.Allow} {
		for _, v := range list {
			if strings.TrimSpace(v) == "" || strings.ContainsAny(v, "\r\n") || utf8.RuneCountInString(v) > 512 {
				return errors.New("privacy word or allow entry is empty, multiline, or too long")
			}
		}
	}
	for i := range c.Rules {
		r := &c.Rules[i]
		r.Kind = strings.TrimSpace(r.Kind)
		if r.Kind == "" {
			r.Kind = "CUSTOM"
		}
		if !kindPattern.MatchString(r.Kind) || (r.Prefix == "") == (r.Regex == "") ||
			r.Prefix != "" && (utf8.RuneCountInString(r.Prefix) < 3 || utf8.RuneCountInString(r.Prefix) > 64) || utf8.RuneCountInString(r.Regex) > 300 {
			return fmt.Errorf("privacy rule %d has an invalid kind, prefix, or pattern", i+1)
		}
		re, err := compileRule(*r)
		if err != nil || re.MatchString("") {
			return fmt.Errorf("privacy rule %d has an invalid or empty-matching regular expression", i+1)
		}
	}
	if len(c.BlockKinds) != 0 {
		// 只能拦截已启用检测会产生的类型，否则配置看似生效却从不拦截。
		kinds := map[string]bool{"WORD": c.covers("word")}
		for _, r := range builtinRules {
			if !c.covers(r.category) {
				continue
			}
			if r.kind != "" {
				kinds[r.kind] = true
			}
			for _, kind := range r.groups {
				kinds[kind] = true
			}
		}
		for _, r := range c.Rules {
			kinds[r.Kind] = true
		}
		for _, kind := range c.BlockKinds {
			if !kinds[kind] {
				return errors.New("privacy block_kinds contains an unknown, disabled, or duplicate kind")
			}
			delete(kinds, kind)
		}
	}
	return nil
}

/**
 * @brief 判断检测类别在本配置下是否启用。
 * @param category 内置规则类别；空串为凭据，其余为 personal、word、custom 或个人信息子类。
 * @return 类别启用时为 true；个人信息子类同时依赖 Personal。
 */
func (c *Config) covers(category string) bool {
	switch category {
	case "":
		return c.Secrets
	case "personal":
		return c.Personal
	case "word":
		return len(c.Words) != 0
	case "custom":
		return len(c.Rules) != 0
	default:
		return c.Personal && c.Kinds[category]
	}
}

func (c Config) clone() Config {
	c.Kinds = maps.Clone(c.Kinds)
	c.Words = slices.Clone(c.Words)
	c.Rules = slices.Clone(c.Rules)
	c.Allow = slices.Clone(c.Allow)
	c.BlockKinds = slices.Clone(c.BlockKinds)
	return c
}

func compileRule(r Rule) (*regexp.Regexp, error) {
	if r.Prefix != "" {
		return regexp.Compile(regexp.QuoteMeta(r.Prefix) + `[A-Za-z0-9_-]{8,}`)
	}
	return regexp.Compile(r.Regex)
}
