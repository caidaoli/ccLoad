package responses

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestConvertOpenAIResponsesRequestToCodexMaxOutputTokens(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"no limit", `{}`, ""},
		{"preserves output limit", `{"max_output_tokens":4096}`, "4096"},
		{"completion limit fallback", `{"max_completion_tokens":2048}`, "2048"},
		{"max_tokens fallback", `{"max_tokens":1024}`, "1024"},
		{"output limit takes precedence", `{"max_output_tokens":4096,"max_completion_tokens":2048,"max_tokens":1024}`, "4096"},
		{"completion limit takes precedence", `{"max_completion_tokens":2048,"max_tokens":1024}`, "2048"},
		{"zero output limit takes precedence", `{"max_output_tokens":0,"max_completion_tokens":2048,"max_tokens":1024}`, "0"},
		{"null output limit uses completion fallback", `{"max_output_tokens":null,"max_completion_tokens":2048,"max_tokens":1024}`, "2048"},
		{"null output limit uses max_tokens fallback", `{"max_output_tokens":null,"max_tokens":1024}`, "1024"},
		{"invalid completion limit skipped", `{"max_completion_tokens":"2048","max_tokens":1024}`, "1024"},
		{"null completion limit skipped", `{"max_completion_tokens":null,"max_tokens":1024}`, "1024"},
		{"zero completion limit takes precedence", `{"max_completion_tokens":0,"max_tokens":1024}`, "0"},
		{"non-numeric output limit preserved", `{"max_output_tokens":"4096","max_completion_tokens":2048}`, `"4096"`},
		{"non-numeric legacy limits stripped", `{"max_completion_tokens":true,"max_tokens":{}}`, ""},
		{"null legacy limits stripped", `{"max_completion_tokens":null,"max_tokens":null}`, ""},
		{"null output limit without numeric fallback preserved", `{"max_output_tokens":null,"max_tokens":"1024"}`, "null"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, errConvert := ConvertOpenAIResponsesRequestToCodex("codex-test", []byte(tt.input), false)
			if errConvert != nil {
				t.Fatalf("ConvertOpenAIResponsesRequestToCodex() error = %v", errConvert)
			}
			if got := ojson.GetBytesNoCopy(out, "max_output_tokens").Raw; got != tt.want {
				t.Fatalf("max_output_tokens = %q, want %q; output=%s", got, tt.want, out)
			}
			for _, path := range []string{"max_completion_tokens", "max_tokens"} {
				if ojson.GetBytesNoCopy(out, path).Exists() {
					t.Fatalf("%s should be stripped; output=%s", path, out)
				}
			}
		})
	}
}

// TestConvertSystemRoleToDeveloper_BasicConversion tests the basic system -> developer role conversion
func TestConvertSystemRoleToDeveloper_BasicConversion(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.2",
		"input": [
			{
				"type": "message",
				"role": "system",
				"content": [{"type": "input_text", "text": "You are a pirate."}]
			},
			{
				"type": "message",
				"role": "user",
				"content": [{"type": "input_text", "text": "Say hello."}]
			}
		]
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.2", inputJSON, false)
	outputStr := string(output)

	// Check that system role was converted to developer
	firstItemRole := ojson.Get(outputStr, "input.0.role")
	if firstItemRole.String() != "developer" {
		t.Errorf("Expected role 'developer', got '%s'", firstItemRole.String())
	}

	// Check that user role remains unchanged
	secondItemRole := ojson.Get(outputStr, "input.1.role")
	if secondItemRole.String() != "user" {
		t.Errorf("Expected role 'user', got '%s'", secondItemRole.String())
	}

	// Check content is preserved
	firstItemContent := ojson.Get(outputStr, "input.0.content.0.text")
	if firstItemContent.String() != "You are a pirate." {
		t.Errorf("Expected content 'You are a pirate.', got '%s'", firstItemContent.String())
	}
}

// TestConvertSystemRoleToDeveloper_MultipleSystemMessages tests conversion with multiple system messages
func TestConvertSystemRoleToDeveloper_MultipleSystemMessages(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.2",
		"input": [
			{
				"type": "message",
				"role": "system",
				"content": [{"type": "input_text", "text": "You are helpful."}]
			},
			{
				"type": "message",
				"role": "system",
				"content": [{"type": "input_text", "text": "Be concise."}]
			},
			{
				"type": "message",
				"role": "user",
				"content": [{"type": "input_text", "text": "Hello"}]
			}
		]
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.2", inputJSON, false)
	outputStr := string(output)

	// Check that both system roles were converted
	firstRole := ojson.Get(outputStr, "input.0.role")
	if firstRole.String() != "developer" {
		t.Errorf("Expected first role 'developer', got '%s'", firstRole.String())
	}

	secondRole := ojson.Get(outputStr, "input.1.role")
	if secondRole.String() != "developer" {
		t.Errorf("Expected second role 'developer', got '%s'", secondRole.String())
	}

	// Check that user role is unchanged
	thirdRole := ojson.Get(outputStr, "input.2.role")
	if thirdRole.String() != "user" {
		t.Errorf("Expected third role 'user', got '%s'", thirdRole.String())
	}
}

// TestConvertSystemRoleToDeveloper_NoSystemMessages tests that requests without system messages are unchanged
func TestConvertSystemRoleToDeveloper_NoSystemMessages(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.2",
		"input": [
			{
				"type": "message",
				"role": "user",
				"content": [{"type": "input_text", "text": "Hello"}]
			},
			{
				"type": "message",
				"role": "assistant",
				"content": [{"type": "output_text", "text": "Hi there!"}]
			}
		]
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.2", inputJSON, false)
	outputStr := string(output)

	// Check that user and assistant roles are unchanged
	firstRole := ojson.Get(outputStr, "input.0.role")
	if firstRole.String() != "user" {
		t.Errorf("Expected role 'user', got '%s'", firstRole.String())
	}

	secondRole := ojson.Get(outputStr, "input.1.role")
	if secondRole.String() != "assistant" {
		t.Errorf("Expected role 'assistant', got '%s'", secondRole.String())
	}
}

// TestConvertSystemRoleToDeveloper_EmptyInput tests that empty input arrays are handled correctly
func TestConvertSystemRoleToDeveloper_EmptyInput(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.2",
		"input": []
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.2", inputJSON, false)
	outputStr := string(output)

	// Check that input is still an empty array
	inputArray := ojson.Get(outputStr, "input")
	if !inputArray.IsArray() {
		t.Error("Input should still be an array")
	}
	if len(inputArray.Array()) != 0 {
		t.Errorf("Expected empty array, got %d items", len(inputArray.Array()))
	}
}

// TestConvertSystemRoleToDeveloper_NoInputField tests that requests without input field are unchanged
func TestConvertSystemRoleToDeveloper_NoInputField(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.2",
		"stream": false
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.2", inputJSON, false)
	outputStr := string(output)

	// Check that other fields are still set correctly
	stream := ojson.Get(outputStr, "stream")
	if !stream.Bool() {
		t.Error("Stream should be set to true by conversion")
	}

	store := ojson.Get(outputStr, "store")
	if store.Bool() {
		t.Error("Store should be set to false by conversion")
	}
}

// TestConvertOpenAIResponsesRequestToCodex_OriginalIssue tests the exact issue reported by the user
func TestConvertOpenAIResponsesRequestToCodex_OriginalIssue(t *testing.T) {
	// This is the exact input that was failing with "System messages are not allowed"
	inputJSON := []byte(`{
		"model": "gpt-5.2",
		"input": [
			{
				"type": "message",
				"role": "system",
				"content": "You are a pirate. Always respond in pirate speak."
			},
			{
				"type": "message",
				"role": "user",
				"content": "Say hello."
			}
		],
		"stream": false
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.2", inputJSON, false)
	outputStr := string(output)

	// Verify system role was converted to developer
	firstRole := ojson.Get(outputStr, "input.0.role")
	if firstRole.String() != "developer" {
		t.Errorf("Expected role 'developer', got '%s'", firstRole.String())
	}

	// Verify stream was set to true (as required by Codex)
	stream := ojson.Get(outputStr, "stream")
	if !stream.Bool() {
		t.Error("Stream should be set to true")
	}

	// Verify other required fields for Codex
	store := ojson.Get(outputStr, "store")
	if store.Bool() {
		t.Error("Store should be false")
	}

	parallelCalls := ojson.Get(outputStr, "parallel_tool_calls")
	if !parallelCalls.Bool() {
		t.Error("parallel_tool_calls should be true")
	}

	include := ojson.Get(outputStr, "include")
	if include.Exists() {
		t.Errorf("include should be absent without reasoning, got %s", include.Raw)
	}
}

func TestConvertOpenAIResponsesRequestToCodexReusesNormalizedPayload(t *testing.T) {
	inputJSON := []byte(`{"model":"gpt-5.6","stream":true,"store":false,"parallel_tool_calls":true,"include":["reasoning.encrypted_content"],"service_tier":"priority","input":[{"type":"message","role":"user","content":"hello"}]}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.6", inputJSON, true)

	if &output[0] != &inputJSON[0] {
		t.Fatal("normalized request payload was copied")
	}
	if string(output) != string(inputJSON) {
		t.Fatalf("normalized request changed:\n got: %s\nwant: %s", output, inputJSON)
	}
}

func TestConvertOpenAIResponsesRequestToCodexNormalizesRequiredFields(t *testing.T) {
	inputJSON := []byte(`{
		"model":"gpt-5.6",
		"stream":"true",
		"store":true,
		"parallel_tool_calls":null,
		"include":["file_search_call.results","reasoning.encrypted_content"],
		"max_output_tokens":4096,
		"max_completion_tokens":4096,
		"temperature":0.2,
		"top_p":0.9,
		"service_tier":"standard",
		"truncation":"auto",
		"prompt_cache_options":{"mode":"implicit"},
		"prompt_cache_retention":"24h",
		"user":"request-owner",
		"input":[{"type":"message","role":"system","content":"hello"}]
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.6", inputJSON, true)

	if stream := ojson.GetBytesNoCopy(output, "stream"); stream.Type != ojson.True {
		t.Fatalf("stream = %s, want true", stream.Raw)
	}
	if store := ojson.GetBytesNoCopy(output, "store"); store.Type != ojson.False {
		t.Fatalf("store = %s, want false", store.Raw)
	}
	if parallel := ojson.GetBytesNoCopy(output, "parallel_tool_calls"); parallel.Type != ojson.True {
		t.Fatalf("parallel_tool_calls = %s, want true", parallel.Raw)
	}
	include := ojson.GetBytesNoCopy(output, "include").Array()
	if len(include) != 2 || include[0].String() != "file_search_call.results" || include[1].String() != "reasoning.encrypted_content" {
		t.Fatalf("include = %s, want existing values preserved", ojson.GetBytesNoCopy(output, "include").Raw)
	}
	if role := ojson.GetBytesNoCopy(output, "input.0.role").String(); role != "developer" {
		t.Fatalf("input.0.role = %q, want developer", role)
	}
	if maxOutputTokens := ojson.GetBytesNoCopy(output, "max_output_tokens").Int(); maxOutputTokens != 4096 {
		t.Fatalf("max_output_tokens = %d, want 4096", maxOutputTokens)
	}
	for _, path := range []string{
		"max_completion_tokens",
		"temperature",
		"top_p",
		"service_tier",
		"truncation",
		"prompt_cache_options",
		"prompt_cache_retention",
		"user",
	} {
		if ojson.GetBytesNoCopy(output, path).Exists() {
			t.Fatalf("%s should be removed: %s", path, output)
		}
	}
}

func TestConvertOpenAIResponsesRequestToCodexReusesNormalizedPayloadWithSources(t *testing.T) {
	for _, includeJSON := range []string{
		`["reasoning.encrypted_content","web_search_call.action.sources"]`,
		`[ "reasoning.encrypted_content" , "web_search_call.action.sources" ]`,
		`[ "reasoning.encrypted_content" ]`,
	} {
		inputJSON := []byte(`{"model":"gpt-5.6","stream":true,"store":false,"parallel_tool_calls":true,"include":` + includeJSON + `,"service_tier":"priority","input":[{"type":"message","role":"user","content":"hello"}]}`)

		output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.6", inputJSON, true)

		if &output[0] != &inputJSON[0] {
			t.Fatalf("normalized request payload with include %s was copied", includeJSON)
		}
		if string(output) != string(inputJSON) {
			t.Fatalf("normalized request changed:\n got: %s\nwant: %s", output, inputJSON)
		}
	}
}

func TestConvertOpenAIResponsesRequestToCodexReusesNormalizedPayloadWithCodexIncludes(t *testing.T) {
	for _, includeJSON := range []string{
		`["reasoning.encrypted_content","web_search_call.results"]`,
		`["reasoning.encrypted_content","output.encrypted_content"]`,
		`["reasoning.encrypted_content","web_search_call.action.sources","web_search_call.results"]`,
		`["reasoning.encrypted_content","web_search_call.action.sources","web_search_call.results","output.encrypted_content"]`,
		`[ "reasoning.encrypted_content" , "web_search_call.results" , "output.encrypted_content" ]`,
	} {
		inputJSON := []byte(`{"model":"gpt-6-luna","stream":true,"store":false,"parallel_tool_calls":true,"include":` + includeJSON + `,"service_tier":"priority","input":[{"type":"message","role":"user","content":"hello"}]}`)

		output, errConvert := ConvertOpenAIResponsesRequestToCodex("gpt-6-luna", inputJSON, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToCodex() error = %v", errConvert)
		}
		if &output[0] != &inputJSON[0] {
			t.Fatalf("normalized request payload with include %s was copied", includeJSON)
		}
		if string(output) != string(inputJSON) {
			t.Fatalf("normalized request changed:\n got: %s\nwant: %s", output, inputJSON)
		}
	}
}

func TestConvertOpenAIResponsesRequestToCodexAddsReasoningIncludeIncrementally(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantInclude string
	}{
		{
			name:        "missing include",
			input:       `{"model":"gpt-5.6","reasoning":{"effort":"medium"},"input":[]}`,
			wantInclude: `["reasoning.encrypted_content"]`,
		},
		{
			name:        "append to existing include",
			input:       `{"model":"gpt-5.6","reasoning":{"effort":"medium"},"include":["file_search_call.results"],"input":[]}`,
			wantInclude: `["file_search_call.results","reasoning.encrypted_content"]`,
		},
		{
			name:        "do not duplicate",
			input:       `{"model":"gpt-5.6","reasoning":{"effort":"medium"},"include":["reasoning.encrypted_content","file_search_call.results"],"input":[]}`,
			wantInclude: `["reasoning.encrypted_content","file_search_call.results"]`,
		},
		{
			name:        "preserve malformed include",
			input:       `{"model":"gpt-5.6","reasoning":{"effort":"medium"},"include":"file_search_call.results","input":[]}`,
			wantInclude: `"file_search_call.results"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.6", []byte(tt.input), true)
			if got := ojson.GetBytesNoCopy(output, "include").Raw; got != tt.wantInclude {
				t.Fatalf("include = %s, want %s; body=%s", got, tt.wantInclude, output)
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToCodex_FiltersPromptCacheRetention(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.6-terra",
		"prompt_cache_retention": "24h",
		"input": [
			{
				"type": "message",
				"role": "user",
				"content": [
					{
						"type": "input_text",
						"text": "hello"
					}
				]
			}
		]
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.6-terra", inputJSON, true)
	if ojson.GetBytesNoCopy(output, "prompt_cache_retention").Exists() {
		t.Fatalf("prompt_cache_retention should be removed: %s", string(output))
	}
}

// TestConvertSystemRoleToDeveloper_AssistantRole tests that assistant role is preserved
func TestConvertSystemRoleToDeveloper_AssistantRole(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.2",
		"input": [
			{
				"type": "message",
				"role": "system",
				"content": [{"type": "input_text", "text": "You are helpful."}]
			},
			{
				"type": "message",
				"role": "user",
				"content": [{"type": "input_text", "text": "Hello"}]
			},
			{
				"type": "message",
				"role": "assistant",
				"content": [{"type": "output_text", "text": "Hi!"}]
			}
		]
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.2", inputJSON, false)
	outputStr := string(output)

	// Check system -> developer
	firstRole := ojson.Get(outputStr, "input.0.role")
	if firstRole.String() != "developer" {
		t.Errorf("Expected first role 'developer', got '%s'", firstRole.String())
	}

	// Check user unchanged
	secondRole := ojson.Get(outputStr, "input.1.role")
	if secondRole.String() != "user" {
		t.Errorf("Expected second role 'user', got '%s'", secondRole.String())
	}

	// Check assistant unchanged
	thirdRole := ojson.Get(outputStr, "input.2.role")
	if thirdRole.String() != "assistant" {
		t.Errorf("Expected third role 'assistant', got '%s'", thirdRole.String())
	}
}

func TestConvertOpenAIResponsesRequestToCodex_NormalizesWebSearchPreview(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.4-mini",
		"input": "find latest OpenAI model news",
		"tools": [
			{"type": "web_search_preview_2025_03_11"}
		],
		"tool_choice": {
			"type": "allowed_tools",
			"tools": [
				{"type": "web_search_preview"},
				{"type": "web_search_preview_2025_03_11"}
			]
		}
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.4-mini", inputJSON, false)

	if got := ojson.GetBytesNoCopy(output, "tools.0.type").String(); got != "web_search" {
		t.Fatalf("tools.0.type = %q, want %q: %s", got, "web_search", string(output))
	}
	if got := ojson.GetBytesNoCopy(output, "tool_choice.type").String(); got != "allowed_tools" {
		t.Fatalf("tool_choice.type = %q, want %q: %s", got, "allowed_tools", string(output))
	}
	if got := ojson.GetBytesNoCopy(output, "tool_choice.tools.0.type").String(); got != "web_search" {
		t.Fatalf("tool_choice.tools.0.type = %q, want %q: %s", got, "web_search", string(output))
	}
	if got := ojson.GetBytesNoCopy(output, "tool_choice.tools.1.type").String(); got != "web_search" {
		t.Fatalf("tool_choice.tools.1.type = %q, want %q: %s", got, "web_search", string(output))
	}
}

func TestConvertOpenAIResponsesRequestToCodex_NormalizesTopLevelToolChoicePreviewAlias(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.4-mini",
		"input": "find latest OpenAI model news",
		"tool_choice": {"type": "web_search_preview_2025_03_11"}
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.4-mini", inputJSON, false)

	if got := ojson.GetBytesNoCopy(output, "tool_choice.type").String(); got != "web_search" {
		t.Fatalf("tool_choice.type = %q, want %q: %s", got, "web_search", string(output))
	}
}

func TestUserFieldDeletion(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.2",
		"user": "test-user",
		"input": [{"role": "user", "content": "Hello"}]
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.2", inputJSON, false)
	outputStr := string(output)

	// Verify user field is deleted
	userField := ojson.Get(outputStr, "user")
	if userField.Exists() {
		t.Errorf("user field should be deleted, but it was found with value: %s", userField.Raw)
	}
}

func TestContextManagementCompactionCompatibility(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.2",
		"context_management": [
			{
				"type": "compaction",
				"compact_threshold": 12000
			}
		],
		"input": [{"role":"user","content":"hello"}]
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.2", inputJSON, false)
	outputStr := string(output)

	if ojson.Get(outputStr, "context_management").Exists() {
		t.Fatalf("context_management should be removed for Codex compatibility")
	}
	if ojson.Get(outputStr, "truncation").Exists() {
		t.Fatalf("truncation should be removed for Codex compatibility")
	}
}

func TestTruncationRemovedForCodexCompatibility(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.2",
		"truncation": "disabled",
		"input": [{"role":"user","content":"hello"}]
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.2", inputJSON, false)
	outputStr := string(output)

	if ojson.Get(outputStr, "truncation").Exists() {
		t.Fatalf("truncation should be removed for Codex compatibility")
	}
}

func TestStripCodexResponsesCacheBreakpoints(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.2",
		"input": [
			{
				"type": "message",
				"role": "user",
				"content": [
					{
						"type": "input_text",
						"text": "Hello world",
						"prompt_cache_breakpoint": {"mode": "explicit"}
					},
					{
						"type": "input_text",
						"text": "Second part"
					}
				]
			}
		]
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.2", inputJSON, false)
	outputStr := string(output)

	if strings.Contains(outputStr, "prompt_cache_breakpoint") {
		t.Fatalf("prompt_cache_breakpoint should not exist in the output JSON")
	}
	if ojson.Get(outputStr, "input.0.content.0.text").String() != "Hello world" {
		t.Fatalf("text content should be preserved")
	}
	if ojson.Get(outputStr, "input.0.content.1.text").String() != "Second part" {
		t.Fatalf("second content part should be preserved")
	}
}

func TestStripCodexResponsesCacheBreakpoints_FunctionCallOutputParts(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.2",
		"input": [
			{
				"type": "function_call",
				"name": "shell",
				"call_id": "call_abc",
				"arguments": "{}"
			},
			{
				"type": "function_call_output",
				"call_id": "call_abc",
				"output": [
					{
						"type": "input_text",
						"text": "tool output",
						"prompt_cache_breakpoint": {"mode": "explicit"}
					}
				]
			}
		]
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.2", inputJSON, false)
	outputStr := string(output)

	if strings.Contains(outputStr, "prompt_cache_breakpoint") {
		t.Fatalf("prompt_cache_breakpoint should not exist in the output JSON")
	}
	if ojson.Get(outputStr, "input.1.output.0.text").String() != "tool output" {
		t.Fatalf("function_call_output text should be preserved")
	}
}

func TestStripCodexResponsesCacheBreakpoints_ItemLevel(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.2",
		"input": [
			{
				"type": "message",
				"role": "user",
				"content": [{"type": "input_text", "text": "hi"}],
				"prompt_cache_breakpoint": {"mode": "explicit"}
			},
			{
				"type": "function_call_output",
				"call_id": "call_abc",
				"output": "plain string output",
				"prompt_cache_breakpoint": {"mode": "explicit"}
			}
		]
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.2", inputJSON, false)
	outputStr := string(output)

	if strings.Contains(outputStr, "prompt_cache_breakpoint") {
		t.Fatalf("prompt_cache_breakpoint should not exist in the output JSON")
	}
	if ojson.Get(outputStr, "input.0.content.0.text").String() != "hi" {
		t.Fatalf("message content should be preserved")
	}
	if ojson.Get(outputStr, "input.1.output").String() != "plain string output" {
		t.Fatalf("string output should be preserved")
	}
}

func TestStripCodexResponsesCacheBreakpoints_UnicodeEscapedKeys(t *testing.T) {
	inputJSON := []byte(`{"model":"gpt-5.2","input":[` +
		`{"type":"message","role":"user","prompt_cache_breakpoint":true,"content":[{"type":"input_text","text":"a"}]},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"untouched"}]},` +
		`{"type":"message","role":"user","prompt_cache_\u0062reakpoint":true,"content":[{"type":"input_text","text":"b","prompt_cache_\u0062reakpoint":true}]}]}`)

	output, err := ConvertOpenAIResponsesRequestToCodex("gpt-5.2", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertOpenAIResponsesRequestToCodex: %v", err)
	}
	for _, path := range []string{"input.0.prompt_cache_breakpoint", "input.2.prompt_cache_breakpoint", "input.2.content.0.prompt_cache_breakpoint"} {
		if ojson.GetBytesNoCopy(output, path).Exists() {
			t.Fatalf("%s should be stripped, got: %s", path, output)
		}
	}
	for path, want := range map[string]string{"input.0.content.0.text": "a", "input.1.content.0.text": "untouched", "input.2.content.0.text": "b"} {
		if got := ojson.GetBytesNoCopy(output, path).String(); got != want {
			t.Fatalf("%s = %q, want %q", path, got, want)
		}
	}
}

func TestStripCodexResponsesCacheBreakpoints_CombinedItemAndPartLevel(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.2",
		"input": [
			{
				"type": "function_call_output",
				"call_id": "call_123",
				"prompt_cache_breakpoint": {"mode": "explicit"},
				"output": [
					{
						"type": "input_text",
						"text": "result part 1",
						"prompt_cache_breakpoint": {"mode": "explicit"}
					},
					{
						"type": "input_text",
						"text": "result part 2"
					}
				]
			}
		]
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.2", inputJSON, false)
	outputStr := string(output)

	if strings.Contains(outputStr, "prompt_cache_breakpoint") {
		t.Fatalf("prompt_cache_breakpoint should not exist in the output JSON")
	}
	if ojson.Get(outputStr, "input.#").Int() != 1 {
		t.Fatalf("expected 1 input item, got %d", ojson.Get(outputStr, "input.#").Int())
	}
	if ojson.Get(outputStr, "input.0.call_id").String() != "call_123" {
		t.Fatalf("call_id should be preserved")
	}
	if ojson.Get(outputStr, "input.0.output.0.text").String() != "result part 1" {
		t.Fatalf("output part 0 text should be preserved")
	}
	if ojson.Get(outputStr, "input.0.output.1.text").String() != "result part 2" {
		t.Fatalf("output part 1 text should be preserved")
	}
}

func TestStripCodexResponsesCacheBreakpoints_WithSystemRole(t *testing.T) {
	inputJSON := []byte(`{
		"model": "gpt-5.2",
		"input": [
			{
				"type": "message",
				"role": "system",
				"content": [
					{
						"type": "input_text",
						"text": "System prompt",
						"prompt_cache_breakpoint": {"mode": "explicit"}
					}
				]
			},
			{
				"type": "message",
				"role": "user",
				"content": [
					{
						"type": "input_text",
						"text": "User query",
						"prompt_cache_breakpoint": {"mode": "explicit"}
					}
				]
			}
		]
	}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.2", inputJSON, false)
	outputStr := string(output)

	// Check system role is converted to developer
	if ojson.Get(outputStr, "input.0.role").String() != "developer" {
		t.Fatalf("expected role 'developer', got %q", ojson.Get(outputStr, "input.0.role").String())
	}
	// Check prompt_cache_breakpoint is completely removed from payload
	if strings.Contains(outputStr, "prompt_cache_breakpoint") {
		t.Fatalf("prompt_cache_breakpoint should not exist in the output JSON")
	}
	if ojson.Get(outputStr, "input.0.content.0.text").String() != "System prompt" {
		t.Fatalf("expected system prompt text preserved, got %q", ojson.Get(outputStr, "input.0.content.0.text").String())
	}
	if ojson.Get(outputStr, "input.1.content.0.text").String() != "User query" {
		t.Fatalf("expected user query text preserved, got %q", ojson.Get(outputStr, "input.1.content.0.text").String())
	}
}

func TestConvertOpenAIResponsesRequestToCodex_ServiceTier(t *testing.T) {
	tests := []struct {
		name       string
		tierJSON   string
		wantExists bool
		wantTier   string
	}{
		{
			name:       "priority preserved",
			tierJSON:   `"priority"`,
			wantExists: true,
			wantTier:   "priority",
		},
		{
			name:       "priority case insensitive and trimmed",
			tierJSON:   `" Priority "`,
			wantExists: true,
			wantTier:   "priority",
		},
		{
			name:       "fast normalized to priority",
			tierJSON:   `"fast"`,
			wantExists: true,
			wantTier:   "priority",
		},
		{
			name:       "ultrafast preserved",
			tierJSON:   `"ultrafast"`,
			wantExists: true,
			wantTier:   "ultrafast",
		},
		{
			name:       "ultrafast case insensitive and trimmed",
			tierJSON:   `" UltraFast "`,
			wantExists: true,
			wantTier:   "ultrafast",
		},
		{
			name:       "standard stripped",
			tierJSON:   `"standard"`,
			wantExists: false,
		},
		{
			name:       "default stripped",
			tierJSON:   `"default"`,
			wantExists: false,
		},
		{
			name:       "flex stripped",
			tierJSON:   `"flex"`,
			wantExists: false,
		},
		{
			name:       "non-string stripped",
			tierJSON:   `123`,
			wantExists: false,
		},
		{
			name:       "null stripped",
			tierJSON:   `null`,
			wantExists: false,
		},
		{
			name:       "bool stripped",
			tierJSON:   `true`,
			wantExists: false,
		},
		{
			name:       "empty string stripped",
			tierJSON:   `""`,
			wantExists: false,
		},
		{
			name:       "whitespace string stripped",
			tierJSON:   `"   "`,
			wantExists: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inputJSON := []byte(fmt.Sprintf(`{"model":"gpt-5.6","service_tier":%s,"input":[{"type":"message","role":"user","content":"hello"}]}`, tt.tierJSON))
			output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.6", inputJSON, true)
			res := ojson.GetBytesNoCopy(output, "service_tier")
			if res.Exists() != tt.wantExists {
				t.Fatalf("service_tier exists = %v, want %v; output: %s", res.Exists(), tt.wantExists, string(output))
			}
			if tt.wantExists && res.String() != tt.wantTier {
				t.Fatalf("service_tier = %q, want %q; output: %s", res.String(), tt.wantTier, string(output))
			}
		})
	}
}

// TestConvertOpenAIResponsesRequestToCodex_NormalizesEmptyFunctionCallArguments
// covers the parameter-less tool call shape that strict Codex Responses
// upstreams reject with "`arguments` must be valid JSON": only blank string
// arguments on function_call history items become "{}", everything else is
// preserved byte-for-byte in intent.
func TestConvertOpenAIResponsesRequestToCodex_NormalizesEmptyFunctionCallArguments(t *testing.T) {
	inputJSON := []byte(`{"model":"gpt-5.6","input":[
		{"type":"function_call","id":"fc_empty","call_id":"call_empty","name":"create_worktree","arguments":""},
		{"type":"function_call","id":"fc_blank","call_id":"call_blank","name":"list_artifacts","arguments":"   \t\n"},
		{"type":"function_call","id":"fc_kept","call_id":"call_kept","name":"exec_command","arguments":"{\"cmd\":\"pwd\"}"},
		{"type":"function_call","id":"fc_broken","call_id":"call_broken","name":"exec_command","arguments":"not-json"},
		{"type":"function_call","id":"fc_missing","call_id":"call_missing","name":"no_args"},
		{"type":"function_call","id":"fc_null","call_id":"call_null","name":"null_args","arguments":null},
		{"type":"function_call","id":"fc_num","call_id":"call_num","name":"num_args","arguments":123},
		{"type":"function_call_output","call_id":"call_empty","output":"worktree created"},
		{"type":"custom_tool_call","id":"ctc_1","call_id":"call_custom","name":"apply_patch","input":"exact patch"},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}
	]}`)
	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.6", inputJSON, true)
	for index, want := range []string{"{}", "{}", `{"cmd":"pwd"}`, "not-json"} {
		if got := ojson.GetBytesNoCopy(output, "input."+strconv.Itoa(index)+".arguments").String(); got != want {
			t.Fatalf("input.%d.arguments = %q, want %q; output: %s", index, got, want, string(output))
		}
	}
	if ojson.GetBytesNoCopy(output, "input.4.arguments").Exists() {
		t.Fatalf("input.4 (missing arguments) should not gain arguments field; output: %s", string(output))
	}
	if got := ojson.GetBytesNoCopy(output, "input.5.arguments").Type; got != ojson.Null {
		t.Fatalf("input.5.arguments type = %v, want null; output: %s", got, string(output))
	}
	if got := ojson.GetBytesNoCopy(output, "input.6.arguments").Int(); got != 123 {
		t.Fatalf("input.6.arguments = %d, want 123; output: %s", got, string(output))
	}
	if got := ojson.GetBytesNoCopy(output, "input.7.type").String(); got != "function_call_output" || ojson.GetBytesNoCopy(output, "input.7.output").String() != "worktree created" {
		t.Fatalf("input.7 should be function_call_output with unchanged output; output: %s", string(output))
	}
	if got := ojson.GetBytesNoCopy(output, "input.8.type").String(); got != "custom_tool_call" {
		t.Fatalf("input.8.type = %q, want custom_tool_call; output: %s", got, string(output))
	}
	if got := ojson.GetBytesNoCopy(output, "input.8.input").String(); got != "exact patch" {
		t.Fatalf("input.8.input = %q, want exact patch; output: %s", got, string(output))
	}
	if ojson.GetBytesNoCopy(output, "input.8.arguments").Exists() {
		t.Fatalf("custom_tool_call must not gain arguments; output: %s", string(output))
	}
	if got := ojson.GetBytesNoCopy(output, "input.9.type").String(); got != "message" {
		t.Fatalf("input.9.type = %q, want message; output: %s", got, string(output))
	}
}

func TestConvertOpenAIResponsesRequestToCodexParallelToolCalls(t *testing.T) {
	tests := []struct {
		name     string
		field    string
		wantType ojson.Type
	}{
		{name: "false preserved", field: `"parallel_tool_calls":false,`, wantType: ojson.False},
		{name: "true preserved", field: `"parallel_tool_calls":true,`, wantType: ojson.True},
		{name: "null defaults to true", field: `"parallel_tool_calls":null,`, wantType: ojson.True},
		{name: "omitted defaults to true", field: "", wantType: ojson.True},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inputJSON := []byte(`{"model":"gpt-5.6","stream":true,"store":false,` + tt.field + `"include":["reasoning.encrypted_content"],"input":[{"type":"message","role":"user","content":"hello"}]}`)
			output, errConvert := ConvertOpenAIResponsesRequestToCodex("gpt-5.6", inputJSON, true)
			if errConvert != nil {
				t.Fatalf("ConvertOpenAIResponsesRequestToCodex returned error: %v", errConvert)
			}
			if got := ojson.GetBytesNoCopy(output, "parallel_tool_calls"); got.Type != tt.wantType {
				t.Fatalf("parallel_tool_calls = %s (type %v), want type %v; output: %s", got.Raw, got.Type, tt.wantType, string(output))
			}
		})
	}

	t.Run("reuses normalized payload with parallel_tool_calls false", func(t *testing.T) {
		inputJSON := []byte(`{"model":"gpt-5.6","stream":true,"store":false,"parallel_tool_calls":false,"include":["reasoning.encrypted_content"],"service_tier":"priority","input":[{"type":"message","role":"user","content":"hello"}]}`)
		output, errConvert := ConvertOpenAIResponsesRequestToCodex("gpt-5.6", inputJSON, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToCodex returned error: %v", errConvert)
		}
		if &output[0] != &inputJSON[0] {
			t.Fatal("normalized request payload with parallel_tool_calls:false was copied")
		}
		if string(output) != string(inputJSON) {
			t.Fatalf("normalized request changed:\n got: %s\nwant: %s", output, inputJSON)
		}
	})
}

func TestConvertOpenAIResponsesRequestToCodexSanitizesOrphanToolOutputs(t *testing.T) {
	raw := []byte(`{
		"model":"gpt-5.4",
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},
			{"type":"function_call_output","id":"fco_1","name":"codex_apps_open_page","namespace":"agent","output":"{\"page_id\":null}"},
			{"type":"custom_tool_call_output","id":"fco_2","name":"custom_ctx","output":[{"type":"input_text","text":"part one"},{"type":"input_text","text":"part two"},{"type":"input_image","image_url":"https://example.com/page.png"}]},
			{"type":"function_call","call_id":"call_ok","name":"shell","arguments":""},
			{"type":"function_call_output","call_id":"call_ok","output":"ok"},
			{"type":"function_call_output","call_id":" ","output":"blank id"},
			{"type":"function_call_output","id":"fco_3","name":"create_thread","namespace":"codex_app","output":"<codex_delegation>task</codex_delegation>"},
			{"type":"function_call","call_id":"call_pair","name":"shell","arguments":"{}"},
			{"type":"function_call_output","output":"paired without call_id"}
		]
	}`)

	out, errConvert := ConvertOpenAIResponsesRequestToCodex("gpt-5.4", raw, false)
	if errConvert != nil {
		t.Fatalf("ConvertOpenAIResponsesRequestToCodex returned error: %v", errConvert)
	}
	input := ojson.GetBytesNoCopy(out, "input").Array()
	if len(input) != 9 {
		t.Fatalf("input len = %d, want 9", len(input))
	}

	if got := input[1].Get("type").String(); got != "message" {
		t.Fatalf("input[1].type = %q, want %q", got, "message")
	}
	if got := input[1].Get("role").String(); got != "user" {
		t.Fatalf("input[1].role = %q, want %q", got, "user")
	}
	want1 := "Tool output from codex_apps_open_page:\n{\"page_id\":null}"
	if got := input[1].Get("content.0.text").String(); got != want1 {
		t.Fatalf("input[1].content.0.text = %q, want %q", got, want1)
	}

	if got := input[2].Get("type").String(); got != "message" {
		t.Fatalf("input[2].type = %q, want %q", got, "message")
	}
	want2 := "Tool output from custom_ctx:\npart one\npart two"
	if got := input[2].Get("content.0.text").String(); got != want2 {
		t.Fatalf("input[2].content.0.text = %q, want %q", got, want2)
	}
	if got := input[2].Get("content.1.type").String(); got != "input_image" {
		t.Fatalf("input[2].content.1.type = %q, want %q", got, "input_image")
	}
	if got := input[2].Get("content.1.image_url").String(); got != "https://example.com/page.png" {
		t.Fatalf("input[2].content.1.image_url = %q, want %q", got, "https://example.com/page.png")
	}

	if got := input[3].Get("arguments").String(); got != "{}" {
		t.Fatalf("input[3].arguments = %q, want %q", got, "{}")
	}
	if got := input[4].Get("type").String(); got != "function_call_output" {
		t.Fatalf("input[4].type = %q, want %q", got, "function_call_output")
	}
	if got := input[4].Get("call_id").String(); got != "call_ok" {
		t.Fatalf("input[4].call_id = %q, want %q", got, "call_ok")
	}

	if got := input[5].Get("type").String(); got != "message" {
		t.Fatalf("input[5].type = %q, want %q", got, "message")
	}
	want5 := "Tool output from tool:\nblank id"
	if got := input[5].Get("content.0.text").String(); got != want5 {
		t.Fatalf("input[5].content.0.text = %q, want %q", got, want5)
	}

	if got := input[6].Get("type").String(); got != "function_call_output" {
		t.Fatalf("input[6].type = %q, want %q", got, "function_call_output")
	}
	if got := input[6].Get("namespace").String(); got != "codex_app" {
		t.Fatalf("input[6].namespace = %q, want %q", got, "codex_app")
	}

	if got := input[8].Get("type").String(); got != "function_call_output" {
		t.Fatalf("input[8].type = %q, want %q", got, "function_call_output")
	}
	if got := input[8].Get("call_id").String(); got != "call_pair" {
		t.Fatalf("input[8].call_id = %q, want %q", got, "call_pair")
	}
}

func TestConvertOpenAIResponsesRequestToCodexPairsOrphanToolOutputs(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "Companion Page context",
			input: `[{"type":"function_call_output","id":"fco_1","name":"codex_apps_open_page","namespace":"agent","output":"{\"page_id\":null}"}]`,
			want:  `[{"type":"message","role":"user","content":[{"type":"input_text","text":"Tool output from codex_apps_open_page:\n{\"page_id\":null}"}]}]`,
		},
		{
			name:  "custom output retains text images and files",
			input: `[{"type":"custom_tool_call_output","id":"fco_2","name":"custom_ctx","output":[{"type":"input_text","text":"part one"},{"type":"output_text","text":"part two"},"part three",{"type":"input_image","image_url":"https://example.com/page.png","detail":"high"},{"type":"input_file","file_id":"file_123"}]}]`,
			want:  `[{"type":"message","role":"user","content":[{"type":"input_text","text":"Tool output from custom_ctx:\npart one\npart two\npart three"},{"type":"input_image","image_url":"https://example.com/page.png","detail":"high"},{"type":"input_file","file_id":"file_123"}]}]`,
		},
		{
			name: "pairing preserves explicit output reservations and order",
			input: `[
				{"type":"function_call","call_id":"call_a","name":"tool_a","arguments":"{}"},
				{"type":"function_call","call_id":"call_b","name":"tool_b","arguments":"{}"},
				{"type":"function_call_output","id":"fco_b","output":"result_b"},
				{"type":"function_call_output","tool_call_id":"call_a","output":"result_a"}
			]`,
			want: `[
				{"type":"function_call","call_id":"call_a","name":"tool_a","arguments":"{}"},
				{"type":"function_call","call_id":"call_b","name":"tool_b","arguments":"{}"},
				{"type":"function_call_output","id":"fco_b","call_id":"call_b","output":"result_b"},
				{"type":"function_call_output","tool_call_id":"call_a","call_id":"call_a","output":"result_a"}
			]`,
		},
		{
			name:  "custom call pairing",
			input: `[{"type":"custom_tool_call","call_id":"custom_1","name":"patch","input":"patch"},{"type":"custom_tool_call_output","output":"applied"}]`,
			want:  `[{"type":"custom_tool_call","call_id":"custom_1","name":"patch","input":"patch"},{"type":"custom_tool_call_output","call_id":"custom_1","output":"applied"}]`,
		},
		{
			name:  "continuation retains explicit references without local calls",
			input: `[{"type":"function_call_output","call_id":"call_remote","output":"remote result"},{"type":"custom_tool_call_output","callId":"custom_remote","output":"custom result"}]`,
			want:  `[{"type":"function_call_output","call_id":"call_remote","output":"remote result"},{"type":"custom_tool_call_output","callId":"custom_remote","call_id":"custom_remote","output":"custom result"}]`,
		},
		{
			name: "delegation outputs do not consume local calls",
			input: `[
				{"type":"function_call","call_id":"call_local","name":"create_thread","arguments":"{}"},
				{"type":"function_call_output","namespace":"codex_app","name":"create_thread","output":"<codex_delegation>task</codex_delegation>"},
				{"type":"function_call_output","namespace":"codex_app","name":"send_message_to_thread","output":"<codex_delegation>follow up</codex_delegation>"},
				{"type":"function_call_output","output":"local result"}
			]`,
			want: `[
				{"type":"function_call","call_id":"call_local","name":"create_thread","arguments":"{}"},
				{"type":"function_call_output","namespace":"codex_app","name":"create_thread","output":"<codex_delegation>task</codex_delegation>"},
				{"type":"function_call_output","namespace":"codex_app","name":"send_message_to_thread","output":"<codex_delegation>follow up</codex_delegation>"},
				{"type":"function_call_output","call_id":"call_local","output":"local result"}
			]`,
		},
		{
			name:  "idless call pairs retain existing validation semantics",
			input: `[{"type":"function_call","name":"shell","arguments":"{}"},{"type":"function_call_output","output":"result"},{"type":"custom_tool_call","name":"patch","input":"patch"},{"type":"custom_tool_call_output","output":"applied"}]`,
			want:  `[{"type":"function_call","name":"shell","arguments":"{}"},{"type":"function_call_output","output":"result"},{"type":"custom_tool_call","name":"patch","input":"patch"},{"type":"custom_tool_call_output","output":"applied"}]`,
		},
		{
			name:  "blank call reference and empty output",
			input: `[{"type":"function_call_output","call_id":" ","output":null}]`,
			want:  `[{"type":"message","role":"user","content":[{"type":"input_text","text":"Tool output from tool:\n(empty)"}]}]`,
		},
		{
			name:  "item id is not a continuation call reference",
			input: `[{"type":"function_call_output","id":"context_1","output":{"results":[1,true]}}]`,
			want:  `[{"type":"message","role":"user","content":[{"type":"input_text","text":"Tool output from tool:\n{\"results\":[1,true]}"}]}]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := []byte(`{"model":"gpt-5.4","previous_response_id":"resp_previous","input":` + tt.input + `}`)
			out, err := ConvertOpenAIResponsesRequestToCodex("gpt-5.4", raw, false)
			if err != nil {
				t.Fatal(err)
			}
			var got, want any
			if err := json.Unmarshal([]byte(ojson.GetBytesNoCopy(out, "input").Raw), &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tt.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("input = %s, want %s", ojson.GetBytesNoCopy(out, "input").Raw, tt.want)
			}
			if previous := ojson.GetBytesNoCopy(out, "previous_response_id").String(); previous != "resp_previous" {
				t.Fatalf("previous_response_id = %q", previous)
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToCodex_MaxOutputTokens(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"preserve", `{"max_output_tokens":2048}`, "2048"},
		{"existing wins", `{"max_output_tokens":2048,"max_completion_tokens":1024,"max_tokens":512}`, "2048"},
		{"completion alias", `{"max_completion_tokens":1024}`, "1024"},
		{"legacy alias", `{"max_tokens":512}`, "512"},
		{"completion wins", `{"max_completion_tokens":1024,"max_tokens":512}`, "1024"},
		{"null falls back", `{"max_output_tokens":null,"max_tokens":512}`, "512"},
		{"skip nonnumeric alias", `{"max_completion_tokens":"1024","max_tokens":512}`, "512"},
		{"preserve invalid canonical", `{"max_output_tokens":"2048","max_tokens":512}`, `"2048"`},
		{"preserve null without alias", `{"max_output_tokens":null}`, "null"},
		{"zero", `{"max_output_tokens":0,"max_tokens":512}`, "0"},
		{"absent", `{}`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := ConvertOpenAIResponsesRequestToCodex("gpt-5.1-codex", []byte(tt.input), false)
			if err != nil {
				t.Fatal(err)
			}
			if got := ojson.GetBytes(out, "max_output_tokens"); got.Raw != tt.want {
				t.Fatalf("max_output_tokens = %s, want %s; output=%s", got.Raw, tt.want, out)
			}
			for _, path := range []string{"max_completion_tokens", "max_tokens"} {
				if ojson.GetBytes(out, path).Exists() {
					t.Fatalf("legacy token limit %s remains: %s", path, out)
				}
			}
		})
	}
}

func TestConvertOpenAIResponsesRequestToCodexPreservesUltrafastServiceTier(t *testing.T) {
	inputJSON := []byte(`{"model":"gpt-5.3-codex","service_tier":"ultrafast","input":[]}`)

	output, _ := ConvertOpenAIResponsesRequestToCodex("gpt-5.3-codex", inputJSON, false)
	if got := ojson.GetBytes(output, "service_tier").String(); got != "ultrafast" {
		t.Fatalf("service_tier = %q, want ultrafast; body=%s", got, output)
	}
}
