package registry

import (
	"slices"
	"testing"
)

func TestLookupThinkingLevels(t *testing.T) {
	for _, tc := range []struct {
		model string
		want  []string
	}{
		{"gpt-6-chat-thinking", []string{"low", "medium", "high", "xhigh", "max"}},
		{"claude-sonnet-5-5", []string{"low", "medium", "high", "xhigh", "max"}},
		{"claude-opus-5-5-high", []string{"low", "medium", "high"}},
		{"claude-sonnet-5-5-high", []string{"low", "medium", "high"}},
		// Catalogs Lookup leaves out still provide levels.
		{"kimi-k3", []string{"low", "high", "max"}},
		{"grok-4.7", []string{"low", "medium", "high", "xhigh"}},
		// The gemini catalog lists only minimal,high; aistudio's entry is fuller.
		{"gemini-3.1-flash-lite-preview", []string{"minimal", "low", "medium", "high"}},
		{"gemini-nano-banana-3", []string{"minimal", "medium", "high"}},
		{"muse-ember-1.1", []string{"minimal", "low", "medium", "high", "xhigh", "max"}},
		{"gemini-2.5-pro", nil},
		{"no-such-model", nil},
		{"", nil},
	} {
		if got := LookupThinkingLevels(tc.model); !slices.Equal(got, tc.want) {
			t.Errorf("LookupThinkingLevels(%q)=%v, want %v", tc.model, got, tc.want)
		}
	}
	if info := LookupModelInfo("kimi-k3"); info != nil {
		t.Fatalf("Lookup must keep excluding catalogs without an executor, got %+v", info)
	}
}

func TestCatalogModelIDsCodexChatThinking(t *testing.T) {
	for _, catalog := range []string{"codex-free", "codex-team", "codex-plus", "codex-pro"} {
		if ids := CatalogModelIDs(catalog); !slices.Contains(ids, "gpt-6-chat-thinking") {
			t.Errorf("CatalogModelIDs(%q)=%v, missing gpt-6-chat-thinking", catalog, ids)
		}
	}
}

func TestLookupCodexModes(t *testing.T) {
	for _, tc := range []struct {
		model string
		want  []string
	}{
		{"gpt-6.3-astra", []string{"ultra", "persistent"}},
		{"gpt-5.6-terra", []string{"ultra"}},
		{"gpt-6-chat-thinking", nil},
		{"no-such-model", nil},
		{"", nil},
	} {
		got := LookupCodexModes(tc.model)
		if !slices.Equal(got, tc.want) {
			t.Fatalf("LookupCodexModes(%q) = %v, want %v", tc.model, got, tc.want)
		}
		clear(got)
		if again := LookupCodexModes(tc.model); !slices.Equal(again, tc.want) {
			t.Fatalf("mutating the modes changed the catalog for %q: %v", tc.model, again)
		}
	}

	astra := LookupModelInfo("gpt-6.3-astra", "codex")
	clear(astra.Thinking.Modes)
	if again := LookupModelInfo("gpt-6.3-astra", "codex"); !slices.Equal(again.Thinking.Modes, []string{"ultra", "persistent"}) {
		t.Fatalf("mutating the model changed the catalog modes: %v", again.Thinking.Modes)
	}
}

func TestLookupModelInfoGeminiVariants(t *testing.T) {
	const imageModel = "gemini-nano-banana-3"
	for _, catalog := range []string{"gemini", "vertex", "aistudio"} {
		if !slices.Contains(CatalogModelIDs(catalog), imageModel) {
			t.Errorf("%s missing %s", catalog, imageModel)
		}
		info := LookupModelInfo(imageModel, catalog)
		if info == nil || !slices.Contains(info.SupportedOutputModalities, "image") ||
			!slices.Contains(info.SupportedGenerationMethods, "generateContent") {
			t.Fatalf("%s image generation capabilities = %+v", catalog, info)
		}
		clear(info.SupportedOutputModalities)
		clear(info.SupportedGenerationMethods)
		again := LookupModelInfo(imageModel, catalog)
		if !slices.Contains(again.SupportedOutputModalities, "image") ||
			!slices.Contains(again.SupportedGenerationMethods, "generateContent") {
			t.Fatalf("mutating lookup results changed the %s catalog", catalog)
		}
	}

	for _, tc := range []struct {
		model         string
		catalog       string
		levels        []string
		budgetMax     int
		contextLength int
	}{
		{"gemini-4-hydrogen", "gemini", []string{"low", "medium", "high", "xhigh"}, 0, 1048576},
		{"gemini-4-neon", "vertex", []string{"low", "medium", "high", "xhigh"}, 0, 1048576},
		{"gemini-4-hydrogen-xhigh", "antigravity", []string{"low", "medium", "high", "xhigh"}, 65535, 1048576},
		{"gemini-4-neon-xhigh", "antigravity", []string{"low", "medium", "high", "xhigh"}, 65535, 524288},
		{"gemini-3.8-flash-tiered", "antigravity", []string{"low", "medium", "high"}, 65535, 1048576},
	} {
		t.Run(tc.model, func(t *testing.T) {
			if !slices.Contains(CatalogModelIDs(tc.catalog), tc.model) {
				t.Fatalf("catalog %q does not list %q", tc.catalog, tc.model)
			}
			for _, provider := range []string{tc.catalog, "gemini"} {
				info := LookupModelInfo(tc.model, provider)
				if info == nil || info.Thinking == nil {
					t.Fatalf("provider %q missing capabilities for %q: %+v", provider, tc.model, info)
				}
				if info.ContextLength != tc.contextLength || info.MaxCompletionTokens != 65536 {
					t.Fatalf("provider %q limits = %d/%d, want %d/65536", provider, info.ContextLength, info.MaxCompletionTokens, tc.contextLength)
				}
				if !slices.Equal(info.Thinking.Levels, tc.levels) || info.Thinking.Max != tc.budgetMax ||
					info.Thinking.DynamicAllowed != (tc.budgetMax != 0) {
					t.Fatalf("provider %q thinking = %+v, want levels %v and budget max %d", provider, info.Thinking, tc.levels, tc.budgetMax)
				}
				if !slices.Equal(info.InputModalities, []string{"text", "image", "audio", "video"}) {
					t.Fatalf("provider %q input modalities = %v", provider, info.InputModalities)
				}
				if info.NativeCapabilities == nil || info.NativeCapabilities.WebSearch == nil || !*info.NativeCapabilities.WebSearch {
					t.Fatalf("provider %q missing native search capability", provider)
				}
			}
			if got := LookupThinkingLevels(tc.model); !slices.Equal(got, tc.levels) {
				t.Fatalf("thinking levels = %v, want %v", got, tc.levels)
			}
			if info := LookupModelInfo(tc.model, "claude"); info != nil {
				t.Fatalf("Gemini variant leaked into Claude provider: %+v", info)
			}
		})
	}
	for _, model := range []string{"gemini-4-hydrogen", "gemini-4-neon"} {
		if info := LookupModelInfo(model, "antigravity"); info != nil {
			t.Fatalf("Google model ID leaked into Antigravity provider: %+v", info)
		}
	}
	if info := LookupModelInfo("gemini-4-neon-xhigh", "vertex"); info != nil {
		t.Fatalf("Antigravity model ID leaked into Vertex provider: %+v", info)
	}
}

func TestLookupStaticModelInfoByChannelStaysInCatalog(t *testing.T) {
	const model = "gemini-3.1-flash-image"
	if info := LookupStaticModelInfoByChannel(model, "gemini"); info != nil {
		t.Fatalf("gemini catalog lookup borrowed %q from another catalog", info.ID)
	}
	for _, channel := range []string{"vertex", "antigravity"} {
		info := LookupStaticModelInfoByChannel(model, channel)
		if info == nil || !slices.Contains(info.SupportedOutputModalities, "image") {
			t.Fatalf("%s lookup = %+v, want image-capable %s", channel, info, model)
		}
	}
	if LookupStaticModelInfoByChannel(model, "unknown") != nil {
		t.Fatal("unknown catalog must not match")
	}
}
