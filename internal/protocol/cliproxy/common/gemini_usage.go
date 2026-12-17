package common

import "github.com/MoeForge/moego/ojson"

// GeminiUsageSnapshot accumulates numeric counts from cumulative Gemini usage frames.
type GeminiUsageSnapshot struct {
	Present    bool
	Prompt     int64
	Candidates int64
	Thoughts   int64
	Total      int64
	Cached     int64
}

// Merge retains counts absent from a later snapshot and accepts explicit zeroes.
func (u *GeminiUsageSnapshot) Merge(metadata ojson.Result) bool {
	if !metadata.IsObject() {
		return false
	}
	return u.MergeCounts(func(key string) (int64, bool) {
		value := metadata.Get(key)
		return value.Int(), value.Type == ojson.Number
	})
}

// MergeCounts shares the same cumulative semantics with the gateway's billing parser.
// read reports whether a numeric field was supplied, including an explicit zero.
func (u *GeminiUsageSnapshot) MergeCounts(read func(string) (int64, bool)) bool {
	valid := false
	for _, field := range [...]struct {
		keys  []string
		count *int64
	}{
		{[]string{"promptTokenCount", "prompt_token_count"}, &u.Prompt},
		{[]string{"candidatesTokenCount", "candidates_token_count"}, &u.Candidates},
		{[]string{"thoughtsTokenCount", "thoughts_token_count", "totalThoughtTokens", "total_thought_tokens"}, &u.Thoughts},
		{[]string{"totalTokenCount", "total_token_count"}, &u.Total},
		{[]string{"cachedContentTokenCount", "cached_content_token_count"}, &u.Cached},
	} {
		for _, key := range field.keys {
			if count, ok := read(key); ok {
				*field.count = count
				valid = true
				break
			}
		}
	}
	u.Present = u.Present || valid
	return valid
}

// ClaudeInputTokens excludes the cache reads reported separately to Claude.
func (u GeminiUsageSnapshot) ClaudeInputTokens() int64 {
	return max(0, u.Prompt-u.Cached)
}

// ClaudeOutputTokens includes hidden thought and falls back to total minus prompt.
func (u GeminiUsageSnapshot) ClaudeOutputTokens() int64 {
	if output := u.Candidates + u.Thoughts; output != 0 {
		return output
	}
	return max(0, u.Total-u.Prompt)
}
