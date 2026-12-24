package gjson

import (
	"encoding/json"
	"math/rand"
	"testing"
)

// The patched scanners must agree with encoding/json on arbitrary strings,
// whatever the position of quotes, escapes and control bytes in an 8-byte word.
func TestPatchedStringScanMatchesEncodingJSON(t *testing.T) {
	alphabet := []string{
		"a", "z0Z+/=", "abcdefgh", " ", "é", "中", "\x7f",
		`\\`, `\"`, `\n`, `\/`, `\u00e9`, `\ud83d\ude00`,
		`"`, `\`, `\x`, `\u12g4`, "\x01", "\n",
	}
	rng := rand.New(rand.NewSource(1))
	valid := 0
	for range 200000 {
		var body string
		for range rng.Intn(12) {
			// Favor well-formed pieces so that both outcomes are well covered.
			n := len(alphabet)
			if rng.Intn(4) > 0 {
				n = 13
			}
			body += alphabet[rng.Intn(n)]
		}
		doc := `{"k":"` + body + `","next":[1,"x"]}`
		want := json.Valid([]byte(doc))
		if got := Valid(doc); got != want {
			t.Fatalf("Valid(%q) = %v, want %v", doc, got, want)
		}
		if !want {
			continue
		}
		valid++
		var decoded map[string]any
		if err := json.Unmarshal([]byte(doc), &decoded); err != nil {
			t.Fatal(err)
		}
		if got := Get(doc, "k").String(); got != decoded["k"] {
			t.Fatalf("Get(%q, k) = %q, want %q", doc, got, decoded["k"])
		}
		if got := Get(doc, "next.1").String(); got != "x" {
			t.Fatalf("Get(%q, next.1) = %q", doc, got)
		}
		if got := Get("["+doc+"]", "0.next").Raw; got != `[1,"x"]` {
			t.Fatalf("nested Get(%q) = %q", doc, got)
		}
	}
	if valid < 50000 {
		t.Fatalf("only %d valid documents generated", valid)
	}
}

func TestPatchedStringScanUnterminated(t *testing.T) {
	for _, doc := range []string{`{"k":"abc`, `{"k":"abc\"`, `{"k":"abcdefghijk\\\"`, `["`} {
		if Valid(doc) {
			t.Errorf("Valid(%q) = true", doc)
		}
		Parse(doc).ForEach(func(_, _ Result) bool { return true })
		Get(doc, "k.x")
		Get(doc, "0")
	}
}
