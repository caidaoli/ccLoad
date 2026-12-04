package claude

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestConvertClaudeRequestToCodex_ToolSearchDeferredLoadingPreservesPromptCachePrefix(t *testing.T) {
	before := []byte(`{"system":"You are Claude Code.","tools":[{"name":"ToolSearch","input_schema":{"type":"object"}},{"name":"DeferredToolPlaceholder","defer_loading":true,"input_schema":{"type":"object"}},{"name":"Read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"Find tools"},{"role":"assistant","content":[{"type":"tool_use","id":"search_1","name":"ToolSearch","input":{}}]}]}`)
	after, _ := ojson.SetRawBytes(before, "tools.1", []byte(`{"name":"WebSearch","defer_loading":true,"input_schema":{"type":"object"}}`))
	after, _ = ojson.SetRawBytes(after, "tools.-1", []byte(`{"name":"WebFetch","defer_loading":true,"input_schema":{"type":"object"}}`))
	after, _ = ojson.SetRawBytes(after, "messages.-1", []byte(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"search_1","content":[{"type":"tool_reference","tool_name":"WebSearch"},{"type":"tool_reference","name":"WebFetch"},{"type":"tool_reference","tool_name":"WebSearch"}]}]}`))
	for _, stream := range []bool{false, true} {
		beforeOut, err := ConvertClaudeRequestToCodex("gpt-6.1-sol", before, stream)
		if err != nil {
			t.Fatal(err)
		}
		afterOut, err := ConvertClaudeRequestToCodex("gpt-6.1-sol", after, stream)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := ojson.GetBytes(afterOut, "tools").Raw, ojson.GetBytes(beforeOut, "tools").Raw; got != want || ojson.GetBytes(afterOut, "tools.#").Int() != 2 {
			t.Fatalf("tool discovery changed the top-level cache prefix: before=%s after=%s", beforeOut, afterOut)
		}
		beforeInputs, afterInputs := ojson.GetBytes(beforeOut, "input").Array(), ojson.GetBytes(afterOut, "input").Array()
		if len(beforeInputs) != 2 || len(afterInputs) != 4 {
			t.Fatalf("unexpected discovery history: before=%s after=%s", beforeOut, afterOut)
		}
		for i, item := range beforeInputs {
			if item.Raw != afterInputs[i].Raw {
				t.Fatalf("input prefix changed at %d: before=%s after=%s", i, beforeOut, afterOut)
			}
		}
		if afterInputs[2].Get("type").String() != "function_call_output" || afterInputs[3].Get("type").String() != "additional_tools" || afterInputs[3].Get("role").String() != "developer" {
			t.Fatalf("discovery must follow its tool result: %s", afterOut)
		}
		tools := afterInputs[3].Get("tools").Array()
		if len(tools) != 2 || tools[0].Get("name").String() != "WebSearch" || tools[1].Get("name").String() != "WebFetch" || tools[0].Get("defer_loading").Exists() {
			t.Fatalf("discovered definitions lost order or deduplication: %s", afterOut)
		}
		refs := ojson.Parse(afterInputs[2].Get("output").String()).Array()
		if len(refs) != 3 || refs[1].Get("name").String() != "WebFetch" {
			t.Fatalf("search result references were lost: %s", afterOut)
		}
	}
}

func TestConvertClaudeRequestToCodex_RepeatedToolSearchAndLongMCPToolMapping(t *testing.T) {
	eager := "mcp__eager_server_with_a_long_name_for_testing__deliver_final_subagent_handback_report"
	first := "mcp__first_server_with_a_long_name_for_testing__deliver_final_subagent_handback_report"
	second := "mcp__second_server_with_a_long_name_for_testing__deliver_final_subagent_handback_report"
	before := []byte(fmt.Sprintf(`{"tools":[{"name":"ToolSearch","input_schema":{"type":"object"}},{"name":%q,"input_schema":{"type":"object"}},{"name":%q,"defer_loading":true,"input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"start"},{"role":"assistant","content":[{"type":"tool_use","id":"search_1","name":"ToolSearch","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"search_1","content":[{"type":"tool_reference","tool_name":%q}]}]}]}`, eager, first, first))
	after, _ := ojson.SetRawBytes(before, "tools", []byte(fmt.Sprintf(`[{"name":%q,"defer_loading":true,"input_schema":{"type":"object"}},{"name":"ToolSearch","input_schema":{"type":"object"}},{"name":%q,"defer_loading":true,"input_schema":{"type":"object"}},{"name":%q,"input_schema":{"type":"object"}}]`, second, first, eager)))
	for _, message := range []string{
		`{"role":"assistant","content":[{"type":"tool_use","id":"search_2","name":"ToolSearch","input":{}}]}`,
		fmt.Sprintf(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"search_2","content":[{"type":"tool_reference","name":%q},{"type":"tool_reference","tool_name":%q}]}]}`, second, first),
		fmt.Sprintf(`{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_reference","name":%q}}]}`, first),
	} {
		after, _ = ojson.SetRawBytes(after, "messages.-1", []byte(message))
	}
	beforeOut, err := ConvertClaudeRequestToCodex("gpt-6.1-sol", before, false)
	if err != nil {
		t.Fatal(err)
	}
	afterOut, err := ConvertClaudeRequestToCodex("gpt-6.1-sol", after, false)
	if err != nil {
		t.Fatal(err)
	}
	if ojson.GetBytes(beforeOut, "tools").Raw != ojson.GetBytes(afterOut, "tools").Raw {
		t.Fatalf("new deferred collision changed eager tools: before=%s after=%s", beforeOut, afterOut)
	}
	beforeInputs, afterInputs := ojson.GetBytes(beforeOut, "input").Array(), ojson.GetBytes(afterOut, "input").Array()
	for i, item := range beforeInputs {
		if i >= len(afterInputs) || item.Raw != afterInputs[i].Raw {
			t.Fatalf("new deferred collision changed input prefix: before=%s after=%s", beforeOut, afterOut)
		}
	}
	var discovered []string
	for _, item := range afterInputs {
		if item.Get("type").String() == "additional_tools" {
			for _, tool := range item.Get("tools").Array() {
				discovered = append(discovered, tool.Get("name").String())
			}
		}
	}
	if len(discovered) != 2 || discovered[0] == discovered[1] || len(discovered[0]) > 64 || len(discovered[1]) > 64 {
		t.Fatalf("repeated references or colliding names changed discovery: %s", afterOut)
	}
	refs := ojson.Parse(afterInputs[5].Get("output").String()).Array()
	if len(refs) != 2 || refs[0].Get("name").String() != discovered[1] || refs[1].Get("tool_name").String() != discovered[0] {
		t.Fatalf("tool references did not use declaration short names: %s", afterOut)
	}
	reply := []byte(fmt.Sprintf(`{"type":"response.completed","response":{"status":"completed","output":[{"type":"function_call","name":%q,"call_id":"call_1","arguments":"{}"},{"type":"function_call","name":%q,"call_id":"call_2","arguments":"{}"}]}}`, discovered[0], discovered[1]))
	out := ConvertCodexResponseToClaudeNonStream(context.Background(), "gpt-6.1-sol", after, afterOut, reply, nil)
	if ojson.GetBytes(out, "content.0.name").String() != first || ojson.GetBytes(out, "content.1.name").String() != second {
		t.Fatalf("deferred tool names did not round-trip: %s", out)
	}
}

func TestConvertClaudeRequestToCodex_StandaloneToolReferenceAndSearchResultOrdering(t *testing.T) {
	input := []byte(`{"tools":[{"name":"ToolSearch","input_schema":{"type":"object"}},{"name":"WebSearch","defer_loading":true,"input_schema":{"type":"object"}},{"name":"WebFetch","defer_loading":true,"input_schema":{"type":"object"}},{"name":"Lookup","defer_loading":true,"input_schema":{"type":"object"}}],"messages":[{"role":"user","content":[{"type":"text","text":"before"},{"type":"tool_reference","tool_name":"WebSearch"},{"type":"text","text":"between"},{"type":"tool_search_tool_result","content":{"tool_references":[{"type":"tool_reference","name":"WebFetch"}]}},{"type":"text","text":"after"}]},{"role":"assistant","content":[{"type":"tool_use","id":"search_1","name":"ToolSearch","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"search_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aW1n"}},{"type":"text","text":"found"},{"type":"tool_reference","tool_name":"Lookup"}]},{"type":"text","text":"continue"}]}]}`)
	out, err := ConvertClaudeRequestToCodex("gpt-6.1-sol", input, false)
	if err != nil {
		t.Fatal(err)
	}
	items := ojson.GetBytes(out, "input").Array()
	wantTypes := []string{"message", "additional_tools", "message", "additional_tools", "message", "function_call", "function_call_output", "additional_tools", "message"}
	if len(items) != len(wantTypes) {
		t.Fatalf("discovery changed mixed content history: %s", out)
	}
	for i, want := range wantTypes {
		if items[i].Get("type").String() != want {
			t.Fatalf("input[%d] must be %s: %s", i, want, out)
		}
	}
	for i, want := range map[int]string{0: "before", 2: "between", 4: "after", 8: "continue"} {
		if items[i].Get("content.0.text").String() != want {
			t.Fatalf("text crossed discovery point %d: %s", i, out)
		}
	}
	result := items[6].Get("output").Array()
	if len(result) != 3 || result[0].Get("type").String() != "input_image" || result[1].Get("text").String() != "found" || ojson.Parse(result[2].Get("text").String()).Get("tool_name").String() != "Lookup" {
		t.Fatalf("mixed tool result lost image, text or reference: %s", out)
	}
	if items[1].Get("tools.0.name").String() != "WebSearch" || items[3].Get("tools.0.name").String() != "WebFetch" || items[7].Get("tools.0.name").String() != "Lookup" {
		t.Fatalf("tool definitions moved across discovery points: %s", out)
	}
}

func TestConvertClaudeRequestToCodex_ForcedDeferredTool(t *testing.T) {
	raw := []byte(`{"tools":[{"name":"Lookup","defer_loading":true,"input_schema":{"type":"object"}}],"tool_choice":{"type":"tool","name":"Lookup"},"messages":[{"role":"user","content":"lookup"}]}`)
	out, err := ConvertClaudeRequestToCodex("gpt-6.1-sol", raw, false)
	if err != nil {
		t.Fatal(err)
	}
	if ojson.GetBytes(out, "tools.0.name").String() != "Lookup" || ojson.GetBytes(out, "tool_choice.name").String() != "Lookup" {
		t.Fatalf("explicit choice must make the deferred tool available: %s", out)
	}
}

func TestConvertClaudeRequestToCodex_ToolResultPreservesUnresolvedReferences(t *testing.T) {
	for _, content := range []string{
		`[{"type":"tool_reference","tool_name":"Bash"}]`,
		`[{"type":"text","text":"found"},{"type":"tool_reference","name":"Bash"}]`,
		`[{"type":"tool_reference"}]`,
	} {
		raw := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"search_1","name":"ToolSearch","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"search_1","content":` + content + `}]}]}`)
		out, err := ConvertClaudeRequestToCodex("gpt-6.1-sol", raw, false)
		if err != nil {
			t.Fatal(err)
		}
		items := ojson.GetBytes(out, "input").Array()
		if len(items) != 2 || items[1].Get("type").String() != "function_call_output" {
			t.Fatalf("unresolved result generated a tool declaration: %s", out)
		}
		output := items[1].Get("output")
		parts := ojson.Parse(content).Array()
		if len(parts) == 1 {
			if output.Type != ojson.String || output.String() != content {
				t.Fatalf("reference-only result changed: %s", out)
			}
		} else if output.Get("0.text").String() != "found" || output.Get("1.type").String() != "input_text" || output.Get("1.text").String() != parts[1].Raw {
			t.Fatalf("mixed result lost its unresolved reference: %s", out)
		}
	}
}

func TestConvertClaudeRequestToCodex_RepeatedStandaloneReference(t *testing.T) {
	raw := []byte(`{"tools":[{"name":"Lookup","defer_loading":true,"input_schema":{"type":"object"}}],"messages":[{"role":"user","content":[{"type":"tool_reference","name":"Lookup"}]},{"role":"assistant","content":"ready"},{"role":"user","content":[{"type":"tool_reference","name":"Lookup"}]}]}`)
	out, err := ConvertClaudeRequestToCodex("gpt-6.1-sol", raw, false)
	if err != nil {
		t.Fatal(err)
	}
	items := ojson.GetBytes(out, "input").Array()
	if len(items) != 2 || items[0].Get("type").String() != "additional_tools" || items[1].Get("content.0.text").String() != "ready" {
		t.Fatalf("repeated standalone references must not duplicate declarations: %s", out)
	}
}

func TestConvertClaudeRequestToCodex_ParallelToolResultsDeferDiscovery(t *testing.T) {
	raw := []byte(`{"tools":[{"name":"ToolSearch","input_schema":{"type":"object"}},{"name":"Read","input_schema":{"type":"object"}},{"name":"Lookup","defer_loading":true,"input_schema":{"type":"object"}}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"search_1","name":"ToolSearch","input":{}},{"type":"tool_use","id":"read_1","name":"Read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"search_1","content":[{"type":"tool_reference","name":"Lookup"}]},{"type":"text","text":"between results"},{"type":"tool_result","tool_use_id":"read_1","content":"file"}]}]}`)
	out, err := ConvertClaudeRequestToCodex("gpt-6.1-sol", raw, false)
	if err != nil {
		t.Fatal(err)
	}
	items := ojson.GetBytes(out, "input").Array()
	if len(items) != 6 || items[2].Get("type").String() != "function_call_output" || items[3].Get("content.0.text").String() != "between results" || items[4].Get("type").String() != "function_call_output" || items[5].Get("type").String() != "additional_tools" {
		t.Fatalf("discovered definitions must follow all parallel tool results: %s", out)
	}
}

func TestConvertClaudeRequestToCodex_MaxOutputTokens(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  int64
	}{
		{"max tokens", `{"max_tokens":2048}`, 2048},
		{"responses alias", `{"max_output_tokens":1024}`, 1024},
		{"max tokens wins", `{"max_tokens":2048,"max_output_tokens":1024}`, 2048},
		{"zero", `{"max_tokens":0}`, 0},
		{"absent", `{}`, -1},
		{"nonnumeric", `{"max_tokens":"2048"}`, -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := ConvertClaudeRequestToCodex("gpt-5.1-codex", []byte(tt.input), false)
			if err != nil {
				t.Fatal(err)
			}
			got := ojson.GetBytes(out, "max_output_tokens")
			if tt.want < 0 {
				if got.Exists() {
					t.Fatalf("unexpected max_output_tokens: %s", out)
				}
			} else if got.Type != ojson.Number || got.Int() != tt.want {
				t.Fatalf("max_output_tokens = %s, want %d; output=%s", got.Raw, tt.want, out)
			}
		})
	}
}

func TestConvertClaudeRequestToCodex_SystemMessageScenarios(t *testing.T) {
	tests := []struct {
		name             string
		inputJSON        string
		wantInstructions string
	}{
		{
			name: "No system field",
			inputJSON: `{
				"model": "claude-3-opus",
				"messages": [{"role": "user", "content": "hello"}]
			}`,
		},
		{
			name: "Empty string system field",
			inputJSON: `{
				"model": "claude-3-opus",
				"system": "",
				"messages": [{"role": "user", "content": "hello"}]
			}`,
		},
		{
			name: "String system field",
			inputJSON: `{
				"model": "claude-3-opus",
				"system": "Be helpful",
				"messages": [{"role": "user", "content": "hello"}]
			}`,
			wantInstructions: "Be helpful",
		},
		{
			name: "Message system role does not become top-level instructions",
			inputJSON: `{
				"model": "claude-3-opus",
				"messages": [
					{"role": "system", "content": "Follow the project instructions"},
					{"role": "user", "content": "hello"}
				]
			}`,
		},
		{
			name: "Array system field with filtered billing header",
			inputJSON: `{
				"model": "claude-3-opus",
				"system": [
					{"type": "text", "text": "x-anthropic-billing-header: tenant-123"},
					{"type": "text", "text": "Block 1"},
					{"type": "text", "text": "Block 2"}
				],
				"messages": [{"role": "user", "content": "hello"}]
			}`,
			wantInstructions: "Block 1\nBlock 2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, _ := ConvertClaudeRequestToCodex("test-model", []byte(tt.inputJSON), false)
			resultJSON := ojson.ParseBytes(result)
			if got := resultJSON.Get("instructions").String(); got != tt.wantInstructions {
				t.Fatalf("instructions = %q, want %q. Output: %s", got, tt.wantInstructions, string(result))
			}
			for i, input := range resultJSON.Get("input").Array() {
				if input.Get("role").String() == "developer" {
					t.Fatalf("input[%d] unexpectedly contains a developer message: %s", i, input.Raw)
				}
			}
		})
	}
}

func TestConvertClaudeRequestToCodex_MessageSystemRoleWrapsAsUserReminder(t *testing.T) {
	inputJSON := `{
		"model": "claude-3-opus",
		"system": [{"type": "text", "text": "Top-level rules"}],
		"messages": [
			{"role": "user", "content": "hello"},
			{"role": "system", "content": "Follow the project instructions"},
			{"role": "assistant", "content": [{"type": "text", "text": "ok"}]},
			{"role": "system", "content": [{"type": "text", "text": "Use the current repo"}]}
		]
	}`

	result, _ := ConvertClaudeRequestToCodex("test-model", []byte(inputJSON), false)
	inputs := ojson.GetBytes(result, "input").Array()
	if got := ojson.GetBytes(result, "instructions").String(); got != "Top-level rules" {
		t.Fatalf("top-level instructions = %q, want %q", got, "Top-level rules")
	}
	if len(inputs) != 4 {
		t.Fatalf("got %d input items, want 4: %s", len(inputs), ojson.GetBytes(result, "input").Raw)
	}
	if got := inputs[1].Get("role").String(); got != "user" {
		t.Fatalf("message-level system role = %q, want user", got)
	}
	if got := inputs[1].Get("content.0.text").String(); got != "<system-reminder>\nFollow the project instructions\n</system-reminder>" {
		t.Fatalf("unexpected first reminder text: %q", got)
	}
	if got := inputs[3].Get("role").String(); got != "user" {
		t.Fatalf("array message-level system role = %q, want user", got)
	}
	if got := inputs[3].Get("content.0.text").String(); got != "<system-reminder>\nUse the current repo\n</system-reminder>" {
		t.Fatalf("unexpected second reminder text: %q", got)
	}
}

func TestConvertClaudeRequestToCodex_PreservesToolAdjacencyWithInterveningSystemMessage(t *testing.T) {
	inputJSON := `{
		"model": "gpt-5.4",
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "Execute tools"}]},
			{
				"role": "assistant",
				"content": [
					{"type": "tool_use", "id": "call_1", "name": "tool_one", "input": {"a": 1}},
					{"type": "tool_use", "id": "call_2", "name": "tool_two", "input": {"b": 2}}
				]
			},
			{"role": "system", "content": "Context update between tool call and tool result"},
			{
				"role": "user",
				"content": [
					{"type": "tool_result", "tool_use_id": "call_2", "content": "result 2"},
					{"type": "tool_result", "tool_use_id": "call_1", "content": "result 1"},
					{"type": "text", "text": "Now summarize"}
				]
			}
		]
	}`

	result, _ := ConvertClaudeRequestToCodex("gpt-5.4", []byte(inputJSON), false)
	inputs := ojson.GetBytes(result, "input").Array()

	// Expected item types:
	// 0: message (role: user, "Execute tools")
	// 1: function_call (call_id: call_1)
	// 2: function_call (call_id: call_2)
	// 3: function_call_output (call_id: call_1)
	// 4: function_call_output (call_id: call_2)
	// 5: message (role: user, text: <system-reminder>...)
	// 6: message (role: user, text: Now summarize)
	types := make([]string, 0, len(inputs))
	for _, item := range inputs {
		types = append(types, item.Get("type").String())
	}
	wantTypes := []string{"message", "function_call", "function_call", "function_call_output", "function_call_output", "message", "message"}
	if fmt.Sprintf("%v", types) != fmt.Sprintf("%v", wantTypes) {
		t.Fatalf("unexpected types: got %v, want %v", types, wantTypes)
	}

	if inputs[3].Get("call_id").String() != "call_1" {
		t.Fatalf("expected output 0 to respond to call_1, got %q", inputs[3].Get("call_id").String())
	}
	if inputs[4].Get("call_id").String() != "call_2" {
		t.Fatalf("expected output 1 to respond to call_2, got %q", inputs[4].Get("call_id").String())
	}
	if inputs[5].Get("content.0.text").String() != "<system-reminder>\nContext update between tool call and tool result\n</system-reminder>" {
		t.Fatalf("unexpected system reminder content: %q", inputs[5].Get("content.0.text").String())
	}
	if inputs[6].Get("content.0.text").String() != "Now summarize" {
		t.Fatalf("unexpected user summary content: %q", inputs[6].Get("content.0.text").String())
	}
}

func TestConvertClaudeRequestToCodex_ParameterlessToolCall(t *testing.T) {
	input := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_ping","name":"ping"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_ping","content":"pong"}]}]}`)
	out, err := ConvertClaudeRequestToCodex("gpt-5.5", input, false)
	if err != nil {
		t.Fatal(err)
	}
	call := ojson.GetBytes(out, "input.0")
	args := call.Get("arguments")
	if call.Get("type").String() != "function_call" || args.Type != ojson.String || args.String() != "{}" {
		t.Fatalf("expected a function call with an empty argument object string, got %s", call.Raw)
	}
	result := ojson.GetBytes(out, "input.1")
	if result.Get("type").String() != "function_call_output" || result.Get("call_id").String() != call.Get("call_id").String() {
		t.Fatalf("expected matching tool output, call=%s result=%s", call.Raw, result.Raw)
	}
}

func TestConvertClaudeRequestToCodex_ParallelToolCalls(t *testing.T) {
	tests := []struct {
		name                  string
		inputJSON             string
		wantParallelToolCalls bool
	}{
		{
			name: "Default to true when tool_choice.disable_parallel_tool_use is absent",
			inputJSON: `{
				"model": "claude-3-opus",
				"messages": [{"role": "user", "content": "hello"}]
			}`,
			wantParallelToolCalls: true,
		},
		{
			name: "Disable parallel tool calls when client opts out",
			inputJSON: `{
				"model": "claude-3-opus",
				"tool_choice": {"disable_parallel_tool_use": true},
				"messages": [{"role": "user", "content": "hello"}]
			}`,
			wantParallelToolCalls: false,
		},
		{
			name: "Keep parallel tool calls enabled when client explicitly allows them",
			inputJSON: `{
				"model": "claude-3-opus",
				"tool_choice": {"disable_parallel_tool_use": false},
				"messages": [{"role": "user", "content": "hello"}]
			}`,
			wantParallelToolCalls: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, _ := ConvertClaudeRequestToCodex("test-model", []byte(tt.inputJSON), false)
			resultJSON := ojson.ParseBytes(result)

			if got := resultJSON.Get("parallel_tool_calls").Bool(); got != tt.wantParallelToolCalls {
				t.Fatalf("parallel_tool_calls = %v, want %v. Output: %s", got, tt.wantParallelToolCalls, string(result))
			}
		})
	}
}

func TestConvertClaudeRequestToCodex_ServiceTier(t *testing.T) {
	tests := []struct {
		name            string
		serviceTierJSON string
		speedJSON       string
		want            string
		wantExists      bool
	}{
		{
			name:            "Priority passes through",
			serviceTierJSON: `"priority"`,
			want:            "priority",
			wantExists:      true,
		},
		{
			name:            "Fast tier normalizes to priority",
			serviceTierJSON: `"fast"`,
			want:            "priority",
			wantExists:      true,
		},
		{
			name:            "Ultrafast passes through",
			serviceTierJSON: `"ultrafast"`,
			want:            "ultrafast",
			wantExists:      true,
		},
		{
			name:            "Ultrafast trimmed and case insensitive",
			serviceTierJSON: `"  ULTRAFAST  "`,
			want:            "ultrafast",
			wantExists:      true,
		},
		{
			name:            "Unsupported tier is omitted",
			serviceTierJSON: `"default"`,
		},
		{
			name:            "Non-string tier is omitted",
			serviceTierJSON: `true`,
		},
		{
			name:       "Fast speed maps to priority",
			speedJSON:  `"fast"`,
			want:       "priority",
			wantExists: true,
		},
		{
			name:      "Standard speed is omitted",
			speedJSON: `"standard"`,
		},
		{
			name:      "Non-string speed is omitted",
			speedJSON: `true`,
		},
		{
			name:            "Fast speed overrides unsupported Anthropic tier",
			serviceTierJSON: `"auto"`,
			speedJSON:       `"fast"`,
			want:            "priority",
			wantExists:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inputJSON := []byte(`{
				"model": "gpt-5.4",
				"messages": [{"role": "user", "content": "Reply with OK"}]
			}`)
			if tt.serviceTierJSON != "" {
				inputJSON, _ = ojson.SetRawBytes(inputJSON, "service_tier", []byte(tt.serviceTierJSON))
			}
			if tt.speedJSON != "" {
				inputJSON, _ = ojson.SetRawBytes(inputJSON, "speed", []byte(tt.speedJSON))
			}

			result, _ := ConvertClaudeRequestToCodex("gpt-5.4", inputJSON, false)
			serviceTierResult := ojson.GetBytes(result, "service_tier")
			if serviceTierResult.Exists() != tt.wantExists {
				t.Fatalf("service_tier exists = %v, want %v. Output: %s", serviceTierResult.Exists(), tt.wantExists, string(result))
			}
			if !tt.wantExists {
				return
			}
			if got := serviceTierResult.String(); got != tt.want {
				t.Fatalf("service_tier = %q, want %q. Output: %s", got, tt.want, string(result))
			}
		})
	}
}

func TestConvertClaudeRequestToCodex_ShortenLongToolUseIDs(t *testing.T) {
	longID := "toolu_" + strings.Repeat("a", 62)
	if len(longID) <= 64 {
		t.Fatalf("test setup error: longID length = %d, want > 64", len(longID))
	}

	inputJSON := `{
		"model": "claude-3-opus",
		"messages": [
			{"role": "user", "content": [{"type":"text","text":"run pwd"}]},
			{"role": "assistant", "content": [
				{"type":"tool_use","id":"` + longID + `","name":"Bash","input":{"cmd":"pwd"}}
			]},
			{"role": "user", "content": [
				{"type":"tool_result","tool_use_id":"` + longID + `","content":"ok"}
			]}
		]
	}`

	result, _ := ConvertClaudeRequestToCodex("test-model", []byte(inputJSON), false)
	inputs := ojson.GetBytes(result, "input").Array()

	var callID string
	var outputCallID string
	for _, item := range inputs {
		switch item.Get("type").String() {
		case "function_call":
			callID = item.Get("call_id").String()
		case "function_call_output":
			outputCallID = item.Get("call_id").String()
		}
	}

	if callID == "" {
		t.Fatalf("missing function_call item. Output: %s", string(result))
	}
	if outputCallID == "" {
		t.Fatalf("missing function_call_output item. Output: %s", string(result))
	}
	if callID != outputCallID {
		t.Fatalf("call_id mismatch: function_call=%q function_call_output=%q. Output: %s", callID, outputCallID, string(result))
	}
	if len(callID) > 64 {
		t.Fatalf("call_id length = %d, want <= 64: %q", len(callID), callID)
	}
	if callID == longID {
		t.Fatalf("long call_id was not shortened: %q", callID)
	}
}

func TestConvertClaudeRequestToCodex_ToolChoiceModeMapping(t *testing.T) {
	tests := []struct {
		name                string
		claudeToolChoice    string
		wantCodexToolChoice string
	}{
		{
			name:                "Any requires at least one tool",
			claudeToolChoice:    `{"type":"any"}`,
			wantCodexToolChoice: "required",
		},
		{
			name:                "None disables tools",
			claudeToolChoice:    `{"type":"none"}`,
			wantCodexToolChoice: "none",
		},
		{
			name:                "Auto stays auto",
			claudeToolChoice:    `{"type":"auto"}`,
			wantCodexToolChoice: "auto",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inputJSON := `{
				"model": "claude-3-opus",
				"tools": [
					{"name": "lookup", "description": "Lookup", "input_schema": {"type":"object","properties":{}}}
				],
				"tool_choice": ` + tt.claudeToolChoice + `,
				"messages": [{"role": "user", "content": "hello"}]
			}`

			result, _ := ConvertClaudeRequestToCodex("test-model", []byte(inputJSON), false)
			resultJSON := ojson.ParseBytes(result)

			if got := resultJSON.Get("tool_choice").String(); got != tt.wantCodexToolChoice {
				t.Fatalf("tool_choice = %q, want %q. Output: %s", got, tt.wantCodexToolChoice, string(result))
			}
		})
	}
}

func TestConvertClaudeRequestToCodex_ToolChoiceSpecificFunctionUsesConvertedName(t *testing.T) {
	longName := "mcp__server_with_a_very_long_name_that_exceeds_sixty_four_characters__search"
	inputJSON := `{
		"model": "claude-3-opus",
		"tools": [
			{"name": "` + longName + `", "description": "Search", "input_schema": {"type":"object","properties":{}}}
		],
		"tool_choice": {"type":"tool","name":"` + longName + `"},
		"messages": [{"role": "user", "content": "hello"}]
	}`

	result, _ := ConvertClaudeRequestToCodex("test-model", []byte(inputJSON), false)
	resultJSON := ojson.ParseBytes(result)

	if got := resultJSON.Get("tool_choice.type").String(); got != "function" {
		t.Fatalf("tool_choice.type = %q, want function. Output: %s", got, string(result))
	}
	toolName := resultJSON.Get("tools.0.name").String()
	choiceName := resultJSON.Get("tool_choice.name").String()
	if choiceName != toolName {
		t.Fatalf("tool_choice.name = %q, want converted tool name %q. Output: %s", choiceName, toolName, string(result))
	}
	if choiceName == longName {
		t.Fatalf("tool_choice.name should use shortened Codex tool name. Output: %s", string(result))
	}
}

func TestConvertClaudeRequestToCodex_WebSearchSourcesInclude(t *testing.T) {
	tests := []struct {
		name        string
		tools       string
		wantSources bool
	}{
		{name: "no tools"},
		{name: "empty tools", tools: `[]`},
		{name: "ordinary function", tools: `[{"name":"lookup","input_schema":{"type":"object"}}]`},
		{name: "same name function", tools: `[{"name":"web_search","input_schema":{"type":"object"}}]`},
		{name: "unsupported type", tools: `[{"type":"web_search_20990101","name":"web_search"}]`},
		{name: "20250305", tools: `[{"type":"web_search_20250305","name":"web_search"}]`, wantSources: true},
		{name: "20260209", tools: `[{"type":"web_search_20260209","name":"web_search"}]`, wantSources: true},
		{name: "custom name", tools: `[{"type":"web_search_20250305","name":"browser_search"}]`, wantSources: true},
		{name: "nameless search", tools: `[{"type":"web_search_20250305"}]`, wantSources: true},
		{name: "multiple searches and function", tools: `[{"type":"web_search_20250305","name":"search_one"},{"type":"web_search_20260209","name":"search_two"},{"name":"lookup","input_schema":{"type":"object"}}]`, wantSources: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, stream := range []bool{false, true} {
				inputJSON := `{"model":"claude-opus-4-7","messages":[{"role":"user","content":"hello"}]`
				if tt.tools != "" {
					inputJSON += `,"tools":` + tt.tools
				}
				inputJSON += `}`
				result, _ := ConvertClaudeRequestToCodex("test-model", []byte(inputJSON), stream)
				wantInclude := `["reasoning.encrypted_content"]`
				if tt.wantSources {
					wantInclude = `["reasoning.encrypted_content","web_search_call.action.sources"]`
				}
				if got := ojson.GetBytes(result, "include").Raw; got != wantInclude {
					t.Errorf("stream=%v: include = %s, want %s", stream, got, wantInclude)
				}
			}
		})
	}
}

func TestConvertClaudeRequestToCodex_WebSearchToolMapping(t *testing.T) {
	inputJSON := `{
		"model": "claude-3-opus",
		"tools": [
			{
				"type": "web_search_20260209",
				"name": "web_search",
				"allowed_domains": ["example.com"],
				"blocked_domains": ["blocked.example"],
				"user_location": {
					"type": "approximate",
					"city": "Beijing",
					"country": "CN",
					"timezone": "Asia/Shanghai"
				}
			}
		],
		"tool_choice": {"type":"tool","name":"web_search"},
		"messages": [{"role": "user", "content": "hello"}]
	}`

	result, _ := ConvertClaudeRequestToCodex("test-model", []byte(inputJSON), false)
	resultJSON := ojson.ParseBytes(result)

	if got := resultJSON.Get("tools.0.type").String(); got != "web_search" {
		t.Fatalf("tools.0.type = %q, want web_search. Output: %s", got, string(result))
	}
	if got := resultJSON.Get("tools.0.filters.allowed_domains.0").String(); got != "example.com" {
		t.Fatalf("tools.0.filters.allowed_domains.0 = %q, want example.com. Output: %s", got, string(result))
	}
	if resultJSON.Get("tools.0.blocked_domains").Exists() {
		t.Fatalf("tools.0.blocked_domains should not be forwarded to Codex. Output: %s", string(result))
	}
	if got := resultJSON.Get("tools.0.user_location.city").String(); got != "Beijing" {
		t.Fatalf("tools.0.user_location.city = %q, want Beijing. Output: %s", got, string(result))
	}
	if got := resultJSON.Get("tool_choice.type").String(); got != "web_search" {
		t.Fatalf("tool_choice.type = %q, want web_search. Output: %s", got, string(result))
	}
}

func TestConvertClaudeRequestToCodex_WebSearchToolChoiceUsesDeclaredTypedToolName(t *testing.T) {
	inputJSON := `{
		"model": "claude-opus-4-7",
		"tools": [
			{"type": "web_search_20250305", "name": "browser_search"},
			{"name": "web_search", "description": "Local search", "input_schema": {"type":"object","properties":{}}}
		],
		"tool_choice": {"type":"tool","name":"web_search"},
		"messages": [{"role": "user", "content": "hello"}]
	}`

	result, _ := ConvertClaudeRequestToCodex("test-model", []byte(inputJSON), false)
	resultJSON := ojson.ParseBytes(result)

	if got := resultJSON.Get("tool_choice.type").String(); got != "function" {
		t.Fatalf("tool_choice.type = %q, want function. Output: %s", got, string(result))
	}
	if got := resultJSON.Get("tool_choice.name").String(); got != "web_search" {
		t.Fatalf("tool_choice.name = %q, want web_search. Output: %s", got, string(result))
	}
}

func TestConvertClaudeRequestToCodex_AssistantThinkingSignatureToReasoningItem(t *testing.T) {
	signature := validCodexReasoningSignature()
	inputJSON := `{
		"model": "claude-3-opus",
		"messages": [
			{
				"role": "assistant",
				"content": [
					{
						"type": "thinking",
						"thinking": "visible summary must not be replayed",
						"signature": "` + signature + `"
					},
					{
						"type": "text",
						"text": "visible answer"
					}
				]
			},
			{
				"role": "user",
				"content": "continue"
			}
		]
	}`

	result, _ := ConvertClaudeRequestToCodex("test-model", []byte(inputJSON), false)
	resultJSON := ojson.ParseBytes(result)
	inputs := resultJSON.Get("input").Array()
	if len(inputs) != 3 {
		t.Fatalf("got %d input items, want 3. Output: %s", len(inputs), string(result))
	}

	reasoning := inputs[0]
	if got := reasoning.Get("type").String(); got != "reasoning" {
		t.Fatalf("first input type = %q, want reasoning. Output: %s", got, string(result))
	}
	if got := reasoning.Get("encrypted_content").String(); got != signature {
		t.Fatalf("encrypted_content = %q, want %q", got, signature)
	}
	if got := reasoning.Get("summary").Raw; got != "[]" {
		t.Fatalf("summary = %s, want []", got)
	}
	if got := reasoning.Get("content").Raw; got != "null" {
		t.Fatalf("content = %s, want null", got)
	}

	assistantMessage := inputs[1]
	if got := assistantMessage.Get("role").String(); got != "assistant" {
		t.Fatalf("second input role = %q, want assistant. Output: %s", got, string(result))
	}
	if got := assistantMessage.Get("content.0.type").String(); got != "output_text" {
		t.Fatalf("assistant content type = %q, want output_text", got)
	}
	if got := assistantMessage.Get("content.0.text").String(); got != "visible answer" {
		t.Fatalf("assistant text = %q, want visible answer", got)
	}
	if strings.Contains(string(result), "visible summary must not be replayed") {
		t.Fatalf("thinking text should not be replayed into Codex input. Output: %s", string(result))
	}
}

func TestConvertClaudeRequestToCodex_PreservesBase64PDFDocumentContent(t *testing.T) {
	inputJSON := `{
		"messages": [{
			"role": "user",
			"content": [
				{"type": "text", "text": "before"},
				{"type": "document", "source": {"type": "base64", "media_type": "application/pdf", "data": "JVBERi0xLjQK"}},
				{"type": "text", "text": "after"}
			]
		}]
	}`

	result, _ := ConvertClaudeRequestToCodex("gpt-5.6-sol", []byte(inputJSON), false)
	content := ojson.GetBytes(result, "input.0.content").Array()
	if len(content) != 3 {
		t.Fatalf("got %d content items, want 3. Output: %s", len(content), result)
	}

	wantTypes := []string{"input_text", "input_file", "input_text"}
	for i, wantType := range wantTypes {
		if got := content[i].Get("type").String(); got != wantType {
			t.Fatalf("content[%d].type = %q, want %q. Output: %s", i, got, wantType, result)
		}
	}
	if got := content[0].Get("text").String(); got != "before" {
		t.Fatalf("content[0].text = %q, want %q", got, "before")
	}
	if got := content[1].Get("file_data").String(); got != "data:application/pdf;base64,JVBERi0xLjQK" {
		t.Fatalf("content[1].file_data = %q, want PDF data URL", got)
	}
	if got := content[1].Get("filename").String(); got != "document.pdf" {
		t.Fatalf("content[1].filename = %q, want %q", got, "document.pdf")
	}
	if got := content[2].Get("text").String(); got != "after" {
		t.Fatalf("content[2].text = %q, want %q", got, "after")
	}
}

func TestConvertClaudeRequestToCodex_PreservesContentOrderAcrossToolAndReasoningItems(t *testing.T) {
	signature := validCodexReasoningSignature()
	inputJSON := `{
		"system": "system rules",
		"messages": [
			{"role":"assistant","content":[
				{"type":"text","text":"before reasoning"},
				{"type":"thinking","signature":"` + signature + `"},
				{"type":"text","text":"before tool"},
				{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"query":"test"}},
				{"type":"text","text":"after tool"}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"toolu_1","content":[
					{"type":"text","text":"tool output"},
					{"type":"image","source":{"media_type":"image/png","data":"aW1hZ2U="}}
				]},
				{"type":"text","text":"continue"}
			]}
		],
		"tools": [{"name":"lookup","input_schema":{"type":"object"}}]
	}`

	result, _ := ConvertClaudeRequestToCodex("gpt-5.4", []byte(inputJSON), false)
	if got := ojson.GetBytes(result, "instructions").String(); got != "system rules" {
		t.Fatalf("instructions = %q, want system rules. Output: %s", got, result)
	}
	inputs := ojson.GetBytes(result, "input").Array()
	if len(inputs) != 7 {
		t.Fatalf("got %d input items, want 7. Output: %s", len(inputs), result)
	}

	wantTypes := []string{"message", "reasoning", "message", "function_call", "message", "function_call_output", "message"}
	for i := 0; i < len(wantTypes); i++ {
		if got := inputs[i].Get("type").String(); got != wantTypes[i] {
			t.Fatalf("input[%d].type = %q, want %q. Output: %s", i, got, wantTypes[i], result)
		}
	}

	if got := inputs[0].Get("content.0.text").String(); got != "before reasoning" {
		t.Fatalf("input[0] text = %q, want before reasoning", got)
	}
	if got := inputs[2].Get("content.0.text").String(); got != "before tool" {
		t.Fatalf("input[2] text = %q, want before tool", got)
	}
	if got := inputs[4].Get("content.0.text").String(); got != "after tool" {
		t.Fatalf("input[4] text = %q, want after tool", got)
	}
	if got := inputs[5].Get("output.0.type").String(); got != "input_text" {
		t.Fatalf("tool result output.0.type = %q, want input_text", got)
	}
	if got := inputs[5].Get("output.1.image_url").String(); got != "data:image/png;base64,aW1hZ2U=" {
		t.Fatalf("tool result image_url = %q, want data URL", got)
	}
	if got := inputs[6].Get("content.0.text").String(); got != "continue" {
		t.Fatalf("input[6] text = %q, want continue", got)
	}
}

func TestConvertClaudeRequestToCodex_AssistantGrokSignatureToReasoningItem(t *testing.T) {
	signature := "HmlYdr2aCAqCYP/m9mr8PS6KOsdMs72FGDigmydR+Jsmuv8KX97yWPlbOwmXJgWn0CbHaCacdQD3+n5EvpgLfPNmafS3kdICBjRuDf4bzHy7uBiUhNVhqPtp/ee1y9q4imPE4LYgD1VZ4J+bp9mTeqA1+nC9Oue58CiNEMV9SVaGenCD+aBnVuSTzQhD32Y+68i6HLJW0Dx6ifaRfb8hxYtA/sPM+/FTvAMW11nRho5a2BBSkpnzfqqAz/e/vGJ77/bygpXM823QA9wL9i0X"
	payload := []byte(`{"model":"grok-4.5","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"summary","signature":""},{"type":"text","text":"answer"}]},{"role":"user","content":"next"}]}`)
	payload, _ = ojson.SetBytes(payload, "messages.0.content.0.signature", signature)

	out, _ := ConvertClaudeRequestToCodex("grok-4.5", payload, false)
	reasoning := ojson.GetBytes(out, "input.0")
	if reasoning.Get("type").String() != "reasoning" {
		t.Fatalf("input.0 type = %q, want reasoning; output=%s", reasoning.Get("type").String(), out)
	}
	if got := reasoning.Get("encrypted_content").String(); got != signature {
		t.Fatalf("encrypted_content = %q, want Grok signature", got)
	}
}

func testMetaClaudeSignature() string {
	// Shape-valid synthetic Meta envelope; no captured value is embedded.
	signature := "Q-PaDgE"
	for len(signature) < 1426 {
		signature += "A"
	}
	return signature
}

func TestConvertClaudeRequestToCodex_AssistantMetaSignatureToReasoningItem(t *testing.T) {
	signature := testMetaClaudeSignature()
	payload := []byte(`{"model":"muse-spark-1.3","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"summary","signature":""},{"type":"text","text":"answer"}]},{"role":"user","content":"next"}]}`)
	payload, _ = ojson.SetBytes(payload, "messages.0.content.0.signature", signature)

	out, _ := ConvertClaudeRequestToCodex("muse-spark-1.3", payload, false)
	reasoning := ojson.GetBytes(out, "input.0")
	if reasoning.Get("type").String() != "reasoning" {
		t.Fatalf("input.0 type = %q, want reasoning; output=%s", reasoning.Get("type").String(), out)
	}
	if got := reasoning.Get("encrypted_content").String(); got != signature {
		t.Fatalf("encrypted_content = %q, want Meta signature", got)
	}
}

func TestConvertClaudeRequestToCodex_IgnoresMetaSignatureForNonMetaTargets(t *testing.T) {
	signature := testMetaClaudeSignature()
	payload := []byte(`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"summary","signature":""},{"type":"text","text":"answer"}]},{"role":"user","content":"next"}]}`)
	payload, _ = ojson.SetBytes(payload, "messages.0.content.0.signature", signature)

	for _, modelName := range []string{"gpt-5.4", "claude-sonnet-4-6", "grok-4.5"} {
		t.Run(modelName, func(t *testing.T) {
			out, _ := ConvertClaudeRequestToCodex(modelName, payload, false)
			if got := countRequestInputItemsByType(out, "reasoning"); got != 0 {
				t.Fatalf("got %d reasoning items for non-Meta target, want 0; output=%s", got, out)
			}
		})
	}
}

func TestConvertClaudeRequestToCodex_AssistantRoutedMetaSignatureToReasoningItem(t *testing.T) {
	// OpenRouter serves Meta Muse models and appends a dot-delimited
	// alphanumeric suffix to the native envelope; the full value must replay
	// verbatim.
	signature := testMetaClaudeSignature() + "." + strings.Repeat("Ab3", 23)[:67]
	payload := []byte(`{"model":"meta/muse-wonder","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"summary","signature":""},{"type":"text","text":"answer"}]},{"role":"user","content":"next"}]}`)
	payload, _ = ojson.SetBytes(payload, "messages.0.content.0.signature", signature)

	out, _ := ConvertClaudeRequestToCodex("meta/muse-wonder", payload, false)
	reasoning := ojson.GetBytes(out, "input.0")
	if reasoning.Get("type").String() != "reasoning" {
		t.Fatalf("input.0 type = %q, want reasoning; output=%s", reasoning.Get("type").String(), out)
	}
	if got := reasoning.Get("encrypted_content").String(); got != signature {
		t.Fatalf("encrypted_content = %q, want routed Meta signature verbatim", got)
	}

	out, _ = ConvertClaudeRequestToCodex("gpt-5.4", payload, false)
	if got := countRequestInputItemsByType(out, "reasoning"); got != 0 {
		t.Fatalf("got %d reasoning items for non-Meta target, want 0; output=%s", got, out)
	}

	// A foreign GPT signature must not be replayed when the target is a Meta Muse model.
	gptPayload := []byte(`{"model":"muse-spark-1.3","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"summary","signature":""},{"type":"text","text":"answer"}]},{"role":"user","content":"next"}]}`)
	gptPayload, _ = ojson.SetBytes(gptPayload, "messages.0.content.0.signature", validCodexReasoningSignature())
	out, _ = ConvertClaudeRequestToCodex("muse-spark-1.3", gptPayload, false)
	if got := countRequestInputItemsByType(out, "reasoning"); got != 0 {
		t.Fatalf("got %d reasoning items for GPT signature on Meta target, want 0; output=%s", got, out)
	}

	// When modelName is an unmapped upstream deployment alias, the client-requested
	// Meta Muse model in the payload preserves Meta signatures.
	aliasOut, _ := ConvertClaudeRequestToCodex("deployment-123", payload, false)
	if got := countRequestInputItemsByType(aliasOut, "reasoning"); got != 1 {
		t.Fatalf("got %d reasoning items for aliased Meta target, want 1; output=%s", got, aliasOut)
	}
}

func TestConvertClaudeRequestToCodex_IgnoresGrokSignatureForNonGrokTargets(t *testing.T) {
	signature := "HmlYdr2aCAqCYP/m9mr8PS6KOsdMs72FGDigmydR+Jsmuv8KX97yWPlbOwmXJgWn0CbHaCacdQD3+n5EvpgLfPNmafS3kdICBjRuDf4bzHy7uBiUhNVhqPtp/ee1y9q4imPE4LYgD1VZ4J+bp9mTeqA1+nC9Oue58CiNEMV9SVaGenCD+aBnVuSTzQhD32Y+68i6HLJW0Dx6ifaRfb8hxYtA/sPM+/FTvAMW11nRho5a2BBSkpnzfqqAz/e/vGJ77/bygpXM823QA9wL9i0X"
	payload := []byte(`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"summary","signature":""},{"type":"text","text":"answer"}]},{"role":"user","content":"next"}]}`)
	payload, _ = ojson.SetBytes(payload, "messages.0.content.0.signature", signature)

	for _, modelName := range []string{"gpt-5.4", "claude-sonnet-4-6"} {
		t.Run(modelName, func(t *testing.T) {
			out, _ := ConvertClaudeRequestToCodex(modelName, payload, false)
			if got := countRequestInputItemsByType(out, "reasoning"); got != 0 {
				t.Fatalf("got %d reasoning items for non-Grok target, want 0; output=%s", got, out)
			}
		})
	}
}

func TestConvertClaudeRequestToCodex_IgnoresNonCodexThinkingSignatures(t *testing.T) {
	tests := []struct {
		name      string
		inputJSON string
	}{
		{
			name: "Ignore user thinking even with Codex-shaped signature",
			inputJSON: `{
				"model": "claude-3-opus",
				"messages": [
					{
						"role": "user",
						"content": [
							{
								"type": "thinking",
								"thinking": "user supplied thinking",
								"signature": "` + validCodexReasoningSignature() + `"
							},
							{
								"type": "text",
								"text": "hello"
							}
						]
					}
				]
			}`,
		},
		{
			name: "Ignore Anthropic native signature",
			inputJSON: `{
				"model": "claude-3-opus",
				"messages": [
					{
						"role": "assistant",
						"content": [
							{
								"type": "thinking",
								"thinking": "anthropic thinking",
								"signature": "Eo8Canthropic-state"
							},
							{
								"type": "text",
								"text": "visible answer"
							}
						]
					}
				]
			}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, _ := ConvertClaudeRequestToCodex("test-model", []byte(tt.inputJSON), false)
			if got := countRequestInputItemsByType(result, "reasoning"); got != 0 {
				t.Fatalf("got %d reasoning items, want 0. Output: %s", got, string(result))
			}
		})
	}
}

func countRequestInputItemsByType(result []byte, itemType string) int {
	count := 0
	ojson.GetBytes(result, "input").ForEach(func(_, item ojson.Result) bool {
		if item.Get("type").String() == itemType {
			count++
		}
		return true
	})
	return count
}

func validCodexReasoningSignature() string {
	raw := make([]byte, 1+8+16+16+32)
	raw[0] = 0x80
	raw[8] = 1
	return base64.URLEncoding.EncodeToString(raw)
}

func TestConvertClaudeRequestToCodex_OutputConfigFormat(t *testing.T) {
	t.Run("Valid json_schema format", func(t *testing.T) {
		payload := []byte(`{
			"model": "gpt-5.4",
			"max_tokens": 128,
			"messages": [
				{"role": "user", "content": "Return an object with one string field named answer."}
			],
			"output_config": {
				"format": {
					"type": "json_schema",
					"schema": {
						"type": "object",
						"properties": {
							"answer": {"type": "string"}
						},
						"required": ["answer"],
						"additionalProperties": false
					}
				}
			}
		}`)

		translated, _ := ConvertClaudeRequestToCodex("gpt-5.4", payload, false)
		root := ojson.ParseBytes(translated)

		if !root.Get("text.format").Exists() {
			t.Fatalf("expected text.format in translated payload, got: %s", translated)
		}
		if got := root.Get("text.format.type").String(); got != "json_schema" {
			t.Errorf("expected text.format.type to be 'json_schema', got %q", got)
		}
		if got := root.Get("text.format.name").String(); got != "cli_proxy_structured_output" {
			t.Errorf("expected text.format.name to be 'cli_proxy_structured_output', got %q", got)
		}
		if got := root.Get("text.format.strict").Bool(); !got {
			t.Errorf("expected text.format.strict to be true, got %v", got)
		}
		if got := root.Get("text.format.schema.properties.answer.type").String(); got != "string" {
			t.Errorf("expected schema.properties.answer.type to be 'string', got %q", got)
		}
	})

	t.Run("Valid json_schema format with custom name and strict false", func(t *testing.T) {
		payload := []byte(`{
			"model": "gpt-5.4",
			"messages": [
				{"role": "user", "content": "hello"}
			],
			"output_config": {
				"format": {
					"type": "json_schema",
					"name": "custom_schema",
					"strict": false,
					"schema": {
						"type": "object"
					}
				}
			}
		}`)

		translated, _ := ConvertClaudeRequestToCodex("gpt-5.4", payload, false)
		root := ojson.ParseBytes(translated)

		if got := root.Get("text.format.name").String(); got != "custom_schema" {
			t.Errorf("expected text.format.name to be 'custom_schema', got %q", got)
		}
		if got := root.Get("text.format.strict").Bool(); got != false {
			t.Errorf("expected text.format.strict to be false, got %v", got)
		}
	})

	t.Run("No output_config.format", func(t *testing.T) {
		payload := []byte(`{
			"model": "gpt-5.4",
			"messages": [
				{"role": "user", "content": "hello"}
			]
		}`)

		translated, _ := ConvertClaudeRequestToCodex("gpt-5.4", payload, false)
		root := ojson.ParseBytes(translated)
		if root.Get("text.format").Exists() {
			t.Fatalf("expected no text.format in translated payload, got: %s", translated)
		}
	})

	t.Run("output_config with effort only", func(t *testing.T) {
		payload := []byte(`{
			"model": "gpt-5.4",
			"output_config": {"effort": "high"},
			"messages": [
				{"role": "user", "content": "hello"}
			]
		}`)

		translated, _ := ConvertClaudeRequestToCodex("gpt-5.4", payload, false)
		root := ojson.ParseBytes(translated)
		if root.Get("text.format").Exists() {
			t.Fatalf("expected no text.format in translated payload, got: %s", translated)
		}
		if got := root.Get("reasoning.effort").String(); got != "high" {
			t.Errorf("expected reasoning.effort to be 'high', got %q", got)
		}
	})

	t.Run("json_schema with optional property downgrades strict", func(t *testing.T) {
		payload := []byte(`{
			"model": "gpt-5.4",
			"messages": [
				{"role": "user", "content": "hello"}
			],
			"output_config": {
				"format": {
					"type": "json_schema",
					"name": "cli_proxy_structured_output",
					"strict": true,
					"schema": {
						"type": "object",
						"properties": {
							"answer": {"type": "string"},
							"impossible": {"type": "string"}
						},
						"required": ["answer"],
						"additionalProperties": false
					}
				}
			}
		}`)

		translated, _ := ConvertClaudeRequestToCodex("gpt-5.4", payload, false)
		root := ojson.ParseBytes(translated)
		if got := root.Get("text.format.strict").Bool(); got != false {
			t.Errorf("expected text.format.strict to be false for non-strict-compatible schema, got %v (%s)", got, translated)
		}
		if got := root.Get("text.format.name").String(); got != "cli_proxy_structured_output" {
			t.Errorf("expected text.format.name to be preserved, got %q", got)
		}
	})

	t.Run("json_schema fully required keeps strict", func(t *testing.T) {
		payload := []byte(`{
			"model": "gpt-5.4",
			"messages": [
				{"role": "user", "content": "hello"}
			],
			"output_config": {
				"format": {
					"type": "json_schema",
					"schema": {
						"type": "object",
						"properties": {
							"answer": {"type": "string"}
						},
						"required": ["answer"],
						"additionalProperties": false
					}
				}
			}
		}`)

		translated, _ := ConvertClaudeRequestToCodex("gpt-5.4", payload, false)
		root := ojson.ParseBytes(translated)
		if got := root.Get("text.format.strict").Bool(); !got {
			t.Errorf("expected text.format.strict to stay true for strict-compatible schema, got %v (%s)", got, translated)
		}
	})
}

func TestNormalizeToolParameters_StripsNestedSchemaAndId(t *testing.T) {
	input := `{
		"type": "object",
		"$schema": "http://json-schema.org/draft-07/schema#",
		"$id": "https://example.invalid/root",
		"properties": {
			"q": {
				"type": "string",
				"$schema": "http://json-schema.org/draft-07/schema#",
				"$id": "https://example.invalid/q"
			},
			"tags": {
				"type": "array",
				"items": {"type": "string", "$id": "https://example.invalid/tag"}
			},
			"mode": {
				"anyOf": [
					{"type": "string", "$schema": "http://json-schema.org/draft-07/schema#"},
					{"type": "null"}
				]
			},
			"refField": {
				"$ref": "#/$defs/hint"
			}
		},
		"$defs": {
			"hint": {"type": "string", "$id": "https://example.invalid/hint"}
		},
		"required": ["q"]
	}`

	got := normalizeToolParameters(input)
	parsed := ojson.Parse(got)

	if parsed.Get("$schema").Exists() {
		t.Errorf("expected root $schema to be removed, got %v", parsed.Get("$schema").Raw)
	}
	if parsed.Get("$id").Exists() {
		t.Errorf("expected root $id to be removed, got %v", parsed.Get("$id").Raw)
	}
	if parsed.Get("properties.q.$schema").Exists() {
		t.Errorf("expected properties.q.$schema to be removed, got %v", parsed.Get("properties.q.$schema").Raw)
	}
	if parsed.Get("properties.q.$id").Exists() {
		t.Errorf("expected properties.q.$id to be removed, got %v", parsed.Get("properties.q.$id").Raw)
	}
	if parsed.Get("properties.tags.items.$id").Exists() {
		t.Errorf("expected properties.tags.items.$id to be removed, got %v", parsed.Get("properties.tags.items.$id").Raw)
	}
	if parsed.Get("properties.mode.anyOf.0.$schema").Exists() {
		t.Errorf("expected properties.mode.anyOf.0.$schema to be removed, got %v", parsed.Get("properties.mode.anyOf.0.$schema").Raw)
	}
	if parsed.Get("$defs.hint.$id").Exists() {
		t.Errorf("expected $defs.hint.$id to be removed, got %v", parsed.Get("$defs.hint.$id").Raw)
	}
	if parsed.Get("properties.refField.$ref").String() != "#/$defs/hint" {
		t.Errorf("expected $ref to be preserved, got %v", parsed.Get("properties.refField.$ref").Raw)
	}
	if parsed.Get("properties.q.type").String() != "string" {
		t.Errorf("expected properties.q.type to be 'string', got %v", parsed.Get("properties.q.type").Raw)
	}
}

func TestNormalizeToolParameters_PreservesPropertyNamesAndLiteralData(t *testing.T) {
	input := `{
		"type": "object",
		"properties": {
			"$schema": {
				"type": "string",
				"$schema": "http://json-schema.org/draft-07/schema#",
				"$id": "https://example.invalid/sub-schema"
			},
			"$id": {
				"type": "string"
			},
			"config": {
				"type": "object",
				"default": {
					"$id": "default-id-123"
				}
			}
		}
	}`

	got := normalizeToolParameters(input)
	parsed := ojson.Parse(got)

	if !parsed.Get("properties.$schema").Exists() {
		t.Errorf("expected property named '$schema' to be preserved")
	}
	if parsed.Get("properties.$schema.$schema").Exists() {
		t.Errorf("expected properties.$schema.$schema dialect keyword to be removed")
	}
	if parsed.Get("properties.$schema.$id").Exists() {
		t.Errorf("expected properties.$schema.$id dialect keyword to be removed")
	}
	if !parsed.Get("properties.$id").Exists() {
		t.Errorf("expected property named '$id' to be preserved")
	}
	if gotDefaultID := parsed.Get("properties.config.default.$id").String(); gotDefaultID != "default-id-123" {
		t.Errorf("expected literal default.$id to be preserved, got %q", gotDefaultID)
	}

	// Test empty / null / invalid fallback
	if emptyGot := normalizeToolParameters(""); emptyGot != `{"type":"object","properties":{}}` {
		t.Errorf("expected empty string to normalize to empty object schema, got %s", emptyGot)
	}
	if nullGot := normalizeToolParameters("null"); nullGot != `{"type":"object","properties":{}}` {
		t.Errorf("expected null to normalize to empty object schema, got %s", nullGot)
	}

	// Test array union type preservation (e.g. ["object", "null"])
	unionInput := `{"type": ["object", "null"]}`
	unionGot := normalizeToolParameters(unionInput)
	unionParsed := ojson.Parse(unionGot)
	typeArr := unionParsed.Get("type").Array()
	if len(typeArr) != 2 || typeArr[0].String() != "object" || typeArr[1].String() != "null" {
		t.Errorf("expected union type array to be preserved, got %s", unionParsed.Get("type").Raw)
	}
	if !unionParsed.Get("properties").Exists() {
		t.Errorf("expected properties to be added when object is part of union type")
	}
}

func TestConvertClaudeRequestToCodex_StripsNestedToolSchemaMeta(t *testing.T) {
	inputJSON := `{
		"model": "gpt-5",
		"messages": [{"role": "user", "content": "hi"}],
		"tools": [{
			"name": "lookup",
			"description": "Lookup",
			"input_schema": {
				"type": "object",
				"$schema": "http://json-schema.org/draft-07/schema#",
				"properties": {
					"q": {
						"type": "string",
						"$schema": "http://json-schema.org/draft-07/schema#",
						"$id": "https://example.invalid/q"
					},
					"tags": {
						"type": "array",
						"items": {"type": "string", "$id": "https://example.invalid/tag"}
					},
					"mode": {
						"anyOf": [
							{"type": "string", "$schema": "http://json-schema.org/draft-07/schema#"},
							{"type": "null"}
						]
					}
				},
				"$defs": {
					"hint": {"type": "string", "$id": "https://example.invalid/hint"}
				},
				"required": ["q"]
			}
		}]
	}`

	translated, _ := ConvertClaudeRequestToCodex("gpt-5", []byte(inputJSON), false)
	tools := ojson.GetBytes(translated, "tools").Array()
	if len(tools) == 0 {
		t.Fatalf("expected tools in translated payload, got: %s", translated)
	}
	params := tools[0].Get("parameters")
	if params.Get("$schema").Exists() {
		t.Errorf("expected root parameters.$schema to be removed, got %v", params.Get("$schema").Raw)
	}
	if params.Get("properties.q.$schema").Exists() {
		t.Errorf("expected parameters.properties.q.$schema to be removed, got %v", params.Get("properties.q.$schema").Raw)
	}
	if params.Get("properties.q.$id").Exists() {
		t.Errorf("expected parameters.properties.q.$id to be removed, got %v", params.Get("properties.q.$id").Raw)
	}
	if params.Get("properties.tags.items.$id").Exists() {
		t.Errorf("expected parameters.properties.tags.items.$id to be removed, got %v", params.Get("properties.tags.items.$id").Raw)
	}
	if params.Get("properties.mode.anyOf.0.$schema").Exists() {
		t.Errorf("expected parameters.properties.mode.anyOf.0.$schema to be removed, got %v", params.Get("properties.mode.anyOf.0.$schema").Raw)
	}
	if params.Get("$defs.hint.$id").Exists() {
		t.Errorf("expected parameters.$defs.hint.$id to be removed, got %v", params.Get("$defs.hint.$id").Raw)
	}
}

func TestConvertClaudeRequestToCodex_StripsUnsupportedUnicodePropertyEscapePatterns(t *testing.T) {
	inputJSON := `{
		"model": "gpt-5.6",
		"messages": [{"role": "user", "content": "hello"}],
		"tools": [{
			"name": "Artifact",
			"description": "Render an HTML file to an Artifact",
			"input_schema": {
				"type": "object",
				"properties": {
					"field": {
						"type": "string",
						"description": "field to replace",
						"pattern": "^(?!__.*__$)[^\\p{Cc}\\p{Cf}\\p{Zl}\\p{Zp}\"\\\\./[\\]]{1,200}$"
					},
					"asset_id": {
						"type": "string",
						"pattern": "^[0-9a-f]{32}$"
					},
					"lookahead_safe": {
						"type": "string",
						"pattern": "^(?!__.*__$).{1,200}$"
					},
					"literal_p": {
						"type": "string",
						"pattern": "^\\\\p{Cc}$"
					},
					"nested": {
						"type": "object",
						"properties": {
							"inner_field": {
								"type": "string",
								"pattern": "\\P{L}+"
							}
						}
					},
					"union_field": {
						"anyOf": [
							{
								"type": "string",
								"pattern": "\\p{N}+"
							},
							{
								"type": "null"
							}
						]
					}
				},
				"required": ["field"]
			}
		}]
	}`

	translated, _ := ConvertClaudeRequestToCodex("gpt-5.6", []byte(inputJSON), false)
	tools := ojson.GetBytes(translated, "tools").Array()
	if len(tools) == 0 {
		t.Fatalf("expected tools in translated payload, got: %s", translated)
	}
	params := tools[0].Get("parameters")

	// The \p{...} pattern on field must be removed to avoid Python re failure upstream
	if params.Get("properties.field.pattern").Exists() {
		t.Errorf("expected properties.field.pattern to be removed, got %v", params.Get("properties.field.pattern").Raw)
	}
	// Other attributes on field must be preserved
	if got := params.Get("properties.field.type").String(); got != "string" {
		t.Errorf("expected properties.field.type == 'string', got %q", got)
	}
	if got := params.Get("properties.field.description").String(); got != "field to replace" {
		t.Errorf("expected properties.field.description == 'field to replace', got %q", got)
	}

	// Valid patterns without unescaped \p must be preserved
	if got := params.Get("properties.asset_id.pattern").String(); got != "^[0-9a-f]{32}$" {
		t.Errorf("expected asset_id.pattern preserved, got %q", got)
	}
	if got := params.Get("properties.lookahead_safe.pattern").String(); got != "^(?!__.*__$).{1,200}$" {
		t.Errorf("expected lookahead_safe.pattern preserved, got %q", got)
	}
	if got := params.Get("properties.literal_p.pattern").String(); got != "^\\\\p{Cc}$" {
		t.Errorf("expected literal_p.pattern preserved, got %q", got)
	}

	// Nested object with \P{L}+ must have its pattern removed
	if params.Get("properties.nested.properties.inner_field.pattern").Exists() {
		t.Errorf("expected properties.nested.properties.inner_field.pattern to be removed, got %v", params.Get("properties.nested.properties.inner_field.pattern").Raw)
	}
	if got := params.Get("properties.nested.properties.inner_field.type").String(); got != "string" {
		t.Errorf("expected nested inner_field.type preserved, got %q", got)
	}

	// Union anyOf with \p{N}+ must have its pattern removed
	if params.Get("properties.union_field.anyOf.0.pattern").Exists() {
		t.Errorf("expected union_field.anyOf.0.pattern to be removed, got %v", params.Get("properties.union_field.anyOf.0.pattern").Raw)
	}

	// Required array must be preserved
	if got := params.Get("required.0").String(); got != "field" {
		t.Errorf("expected required.0 == 'field', got %q", got)
	}
}

func TestConvertClaudeRequestToCodex_StripsPatternPropertiesIncompatibleKeys(t *testing.T) {
	inputJSON := `{
		"model": "gpt-5.6",
		"messages": [{"role": "user", "content": "hello"}],
		"tools": [{
			"name": "pattern_tool",
			"input_schema": {
				"type": "object",
				"patternProperties": {
					"^\\\\p{L}+$": {
						"type": "string"
					},
					"^[a-z]+$": {
						"type": "number"
					}
				}
			}
		}]
	}`

	translated, _ := ConvertClaudeRequestToCodex("gpt-5.6", []byte(inputJSON), false)
	tools := ojson.GetBytes(translated, "tools").Array()
	if len(tools) == 0 {
		t.Fatalf("expected tools in translated payload, got: %s", translated)
	}
	params := tools[0].Get("parameters")

	patternProps := params.Get("patternProperties").Map()
	if _, exists := patternProps[`^\p{L}+$`]; exists {
		t.Errorf("expected patternProperties key '^\\\\p{L}+$' to be removed, got: %s", params.Get("patternProperties").Raw)
	}
	if _, exists := patternProps[`^[a-z]+$`]; !exists {
		t.Errorf("expected patternProperties key '^[a-z]+$' to be preserved, got: %s", params.Get("patternProperties").Raw)
	}
}

func TestConvertClaudeRequestToCodex_MidConversationToolAdditions(t *testing.T) {
	longMCPTool := "mcp__very_long_server_name_for_testing__deliver_final_subagent_handback_report"
	inputJSON := `{
		"model": "gpt-6.1-sol",
		"tools": [
			{
				"name": "Read",
				"description": "Read a file",
				"input_schema": {"type": "object", "properties": {"path": {"type": "string"}}}
			},
			{
				"name": "deferred_lookup",
				"description": "Look up deferred notes",
				"defer_loading": true,
				"input_schema": {"type": "object", "properties": {"query": {"type": "string"}}, "required": ["query"]}
			}
		],
		"messages": [
			{"role": "user", "content": "Start task"},
			{
				"role": "system",
				"content": [
					{"type": "text", "text": "<system-reminder>SubagentHandback is now available</system-reminder>"},
					{
						"type": "tool_addition",
						"tool": {
							"type": "tool_definition",
							"definition": {
								"name": "SubagentHandback",
								"description": "Deliver subagent report",
								"input_schema": {
									"$schema": "https://json-schema.org/draft/2020-12/schema",
									"type": "object",
									"properties": {"summary": {"type": "string"}},
									"required": ["summary"]
								}
							}
						}
					},
					{
						"type": "tool_addition",
						"tool": {"type": "tool_reference", "name": "deferred_lookup"}
					},
					{
						"type": "tool_removal",
						"tool": {"type": "tool_reference", "name": "Read"}
					}
				]
			},
			{
				"role": "assistant",
				"content": [
					{"type": "tool_use", "id": "call_1", "name": "Read", "input": {"path": "README.md"}}
				]
			},
			{
				"role": "system",
				"content": [
					{
						"type": "tool_addition",
						"tool": {
							"type": "tool_definition",
							"definition": {
								"name": "` + longMCPTool + `",
								"description": "Long MCP handback tool",
								"input_schema": {"type": "object"}
							}
						}
					}
				]
			},
			{
				"role": "user",
				"content": [
					{"type": "tool_result", "tool_use_id": "call_1", "content": "file contents"},
					{"type": "text", "text": "Finish up"}
				]
			}
		]
	}`

	translated, err := ConvertClaudeRequestToCodex("gpt-6.1-sol", []byte(inputJSON), false)
	if err != nil {
		t.Fatalf("ConvertClaudeRequestToCodex returned error: %v", err)
	}

	// Deferred declarations are emitted only at their discovery point.
	topTools := ojson.GetBytes(translated, "tools").Array()
	if len(topTools) != 1 || topTools[0].Get("name").String() != "Read" {
		t.Fatalf("expected only Read in top-level tools: %s", ojson.GetBytes(translated, "tools").Raw)
	}

	// Expected input items:
	// 0: message (user: "Start task")
	// 1: message (user: "<system-reminder>...")
	// 2: additional_tools (developer: SubagentHandback, deferred_lookup)
	// 3: function_call (call_1)
	// 4: function_call_output (call_1)
	// 5: additional_tools (developer: shortened longMCPTool, deferred after function_call_output)
	// 6: message (user: "Finish up")
	inputs := ojson.GetBytes(translated, "input").Array()
	if len(inputs) != 7 {
		t.Fatalf("expected 7 input items, got %d: %s", len(inputs), ojson.GetBytes(translated, "input").Raw)
	}

	addTools1 := inputs[2]
	if got := addTools1.Get("type").String(); got != "additional_tools" {
		t.Fatalf("inputs[2].type = %q, want additional_tools: %s", got, addTools1.Raw)
	}
	if got := addTools1.Get("role").String(); got != "developer" {
		t.Fatalf("inputs[2].role = %q, want developer: %s", got, addTools1.Raw)
	}
	addTools1List := addTools1.Get("tools").Array()
	if len(addTools1List) != 2 {
		t.Fatalf("expected 2 tools in first additional_tools, got %d: %s", len(addTools1List), addTools1.Raw)
	}
	if addTools1List[0].Get("type").String() != "function" || addTools1List[0].Get("name").String() != "SubagentHandback" {
		t.Fatalf("unexpected first additional tool: %s", addTools1List[0].Raw)
	}
	if addTools1List[0].Get("strict").Type != ojson.False {
		t.Fatalf("expected strict=false on SubagentHandback, got: %s", addTools1List[0].Raw)
	}
	if addTools1List[0].Get("input_schema").Exists() || addTools1List[0].Get("parameters.$schema").Exists() {
		t.Fatalf("expected input_schema and parameters.$schema to be stripped: %s", addTools1List[0].Raw)
	}
	if addTools1List[0].Get("parameters.properties.summary.type").String() != "string" {
		t.Fatalf("expected normalized parameters on SubagentHandback, got: %s", addTools1List[0].Raw)
	}
	if addTools1List[1].Get("type").String() != "function" || addTools1List[1].Get("name").String() != "deferred_lookup" {
		t.Fatalf("unexpected second additional tool (resolved tool_reference): %s", addTools1List[1].Raw)
	}
	if addTools1List[1].Get("defer_loading").Exists() {
		t.Fatalf("expected defer_loading to be stripped on resolved tool_reference: %s", addTools1List[1].Raw)
	}

	if inputs[3].Get("type").String() != "function_call" || inputs[4].Get("type").String() != "function_call_output" {
		t.Fatalf("expected function_call (3) followed by function_call_output (4), got %q and %q", inputs[3].Get("type").String(), inputs[4].Get("type").String())
	}
	addTools2 := inputs[5]
	if got := addTools2.Get("type").String(); got != "additional_tools" {
		t.Fatalf("inputs[5].type = %q, want additional_tools: %s", got, addTools2.Raw)
	}
	shortLongName := addTools2.Get("tools.0.name").String()
	if shortLongName == "" || shortLongName == longMCPTool || len(shortLongName) > 64 {
		t.Fatalf("expected shortened MCP tool name <= 64 chars, got %q (len=%d)", shortLongName, len(shortLongName))
	}
}

// Gateway shortening tests exercise request and response wire behavior rather than
// the private name-map helpers. Names remain identical to the upstream regressions.
const gatewayPrefix = "mcp__gateway__mcp_github-12345678-9abc-def0-1234-56789abcdef0-12345678_"

func TestBuildShortNameMapKeepsGatewayToolNamesDistinct(t *testing.T) {
	names := []string{
		gatewayPrefix + "add-comment-to-pending-review",
		gatewayPrefix + "create-branch",
		gatewayPrefix + "get_file_contents",
		"mcp__gateway__mcp_playwright-browser-67892a0b_browser_click",
		"Bash",
	}
	want := []string{
		"mcp__github_add-comment-to-pending-review",
		"mcp__github_create-branch",
		"mcp__github_get_file_contents",
		names[3], names[4],
	}
	tools := make([]map[string]any, 0, len(names))
	for _, name := range names {
		tools = append(tools, map[string]any{"name": name, "input_schema": map[string]any{"type": "object"}})
	}
	req, err := json.Marshal(map[string]any{"tools": tools, "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := ConvertClaudeRequestToCodex("test-model", req, false)
	if err != nil {
		t.Fatal(err)
	}
	got := ojson.GetBytes(out, "tools").Array()
	if len(got) != len(want) {
		t.Fatalf("tool count=%d, want %d; body=%s", len(got), len(want), out)
	}
	for i, tool := range got {
		if name := tool.Get("name").String(); name != want[i] {
			t.Errorf("tool %d name=%q, want %q", i, name, want[i])
		}
	}
}

func TestBuildShortNameMapDisambiguatesSameToolOnTwoServers(t *testing.T) {
	a := gatewayPrefix + "create-branch"
	b := "mcp__gateway__mcp_github-0b9e7c1d-1111-2222-3333-444455556666-89abcdef_create-branch"
	req := []byte(fmt.Sprintf(`{"tools":[{"name":%q,"input_schema":{"type":"object"}},{"name":%q,"input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`, a, b))
	out, err := ConvertClaudeRequestToCodex("test-model", req, false)
	if err != nil {
		t.Fatal(err)
	}
	first := ojson.GetBytes(out, "tools.0.name").String()
	second := ojson.GetBytes(out, "tools.1.name").String()
	if first != "mcp__github_create-branch" {
		t.Fatalf("first tool name=%q", first)
	}
	if first == second || !strings.HasPrefix(second, "mcp__github_create-branch") || len(second) > 64 {
		t.Fatalf("second tool name lost readable uniqueness: %q", second)
	}
}

func TestReverseMapRestoresReadableGatewayNames(t *testing.T) {
	original := gatewayPrefix + "add-issue-comment"
	req := []byte(fmt.Sprintf(`{"tools":[{"name":%q,"input_schema":{"type":"object"}}],"tool_choice":{"type":"tool","name":%q},"messages":[{"role":"user","content":"hi"}]}`, original, original))
	translated, err := ConvertClaudeRequestToCodex("test-model", req, false)
	if err != nil {
		t.Fatal(err)
	}
	const shortened = "mcp__github_add-issue-comment"
	if got := ojson.GetBytes(translated, "tools.0.name").String(); got != shortened {
		t.Fatalf("tool name=%q, want %q", got, shortened)
	}
	if got := ojson.GetBytes(translated, "tool_choice.name").String(); got != shortened {
		t.Fatalf("tool_choice name=%q, want %q", got, shortened)
	}
	response := []byte(`{"type":"response.completed","response":{"id":"resp_test","model":"test-model","output":[{"type":"function_call","call_id":"call_test","name":"mcp__github_add-issue-comment","arguments":"{}"}],"usage":{"input_tokens":1,"output_tokens":1}}}`)
	out := ConvertCodexResponseToClaudeNonStream(context.Background(), "test-model", req, translated, response, nil)
	if got := ojson.GetBytes(out, "content.0.name").String(); got != original {
		t.Fatalf("restored tool name=%q, want %q; body=%s", got, original, out)
	}
}

func TestShortenNameIfNeededFallsBackForUnknownLongNames(t *testing.T) {
	name := "mcp__srv__" + strings.Repeat("x", 80)
	req := []byte(fmt.Sprintf(`{"tools":[{"name":%q,"input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`, name))
	out, err := ConvertClaudeRequestToCodex("test-model", req, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := ojson.GetBytes(out, "tools.0.name").String(); got != "mcp__"+strings.Repeat("x", 59) {
		t.Fatalf("fallback tool name=%q", got)
	}
}

func TestConvertClaudeRequestToCodex_ToolResultMediaDocumentAndURLImage(t *testing.T) {
	const pdfPart = `{"type":"input_file","filename":"document.pdf","file_data":"data:application/pdf;base64,JVBERi0xLjQK"}`
	pdfDoc := `{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}`
	plainDoc := `{"type":"document","source":{"type":"base64","media_type":"text/plain","data":"aGVsbG8="}}`
	urlImage := `{"type":"image","source":{"type":"url","url":"https://example.com/chart.png"}}`
	tests := []struct {
		name    string
		content string
		want    []string
	}{
		{"array text and pdf document", `[{"type":"text","text":"Loaded sample.pdf"},` + pdfDoc + `]`, []string{`{"type":"input_text","text":"Loaded sample.pdf"}`, pdfPart}},
		{"array pdf document only", `[` + pdfDoc + `]`, []string{pdfPart}},
		{"singleton object pdf document", pdfDoc, []string{pdfPart}},
		{"array text and url image", `[{"type":"text","text":"Chart"},` + urlImage + `]`, []string{`{"type":"input_text","text":"Chart"}`, `{"type":"input_image","image_url":"https://example.com/chart.png"}`}},
		{"singleton object url image", urlImage, []string{`{"type":"input_image","image_url":"https://example.com/chart.png"}`}},
		{"singleton object base64 image", `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}`, []string{`{"type":"input_image","image_url":"data:image/png;base64,aGVsbG8="}`}},
		// ccLoad keeps non-PDF base64 documents as raw file_data instead of upstream's placeholder.
		{"array text and non-pdf document keeps file data", `[{"type":"text","text":"Header"},` + plainDoc + `]`, []string{`{"type":"input_text","text":"Header"}`, `{"type":"input_file","file_data":"aGVsbG8="}`}},
		{"singleton non-pdf document keeps file data", plainDoc, []string{`{"type":"input_file","file_data":"aGVsbG8="}`}},
		{"array text-source document preserves text", `[{"type":"document","title":"notes.txt","source":{"type":"text","media_type":"text/plain","data":"ORANGE-42"}}]`, []string{`{"type":"input_text","text":"Document: notes.txt\nORANGE-42"}`}},
		{"singleton text-source document preserves text", `{"type":"document","source":{"type":"text","media_type":"text/plain","data":"ORANGE-42"}}`, []string{`{"type":"input_text","text":"ORANGE-42"}`}},
		{"singleton empty document emits placeholder", `{"type":"document","source":{"type":"text","data":"  "}}`, []string{`{"type":"input_text","text":"` + codexUnsupportedDocumentPlaceholder + `"}`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := `{"model":"gpt-5","messages":[` +
				`{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"read_file","input":{}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":` + tt.content + `}]}]}`
			out, err := ConvertClaudeRequestToCodex("gpt-5", []byte(input), false)
			if err != nil {
				t.Fatalf("ConvertClaudeRequestToCodex error: %v", err)
			}
			output := ojson.GetBytes(out, `input.#(type=="function_call_output").output`)
			arr := output.Array()
			if !output.IsArray() || len(arr) != len(tt.want) {
				t.Fatalf("output = %s, want %d items", output.Raw, len(tt.want))
			}
			for i, want := range tt.want {
				var got, exp any
				if err := json.Unmarshal([]byte(arr[i].Raw), &got); err != nil {
					t.Fatalf("unmarshal output[%d]: %v", i, err)
				}
				if err := json.Unmarshal([]byte(want), &exp); err != nil {
					t.Fatalf("unmarshal want[%d]: %v", i, err)
				}
				if !reflect.DeepEqual(got, exp) {
					t.Fatalf("output[%d] = %s, want %s", i, arr[i].Raw, want)
				}
			}
		})
	}
}

func TestConvertClaudeRequestToCodex_DefaultsMissingToolInputToEmptyObject(t *testing.T) {
	input := []byte(`{"model":"test-model","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"get_time"}]}]}`)

	out, errConvert := ConvertClaudeRequestToCodex("test-model", input, false)
	if errConvert != nil {
		t.Fatalf("ConvertClaudeRequestToCodex() error = %v", errConvert)
	}

	functionCall := ojson.GetBytesNoCopy(out, `input.#(type=="function_call")`)
	arguments := functionCall.Get("arguments")
	if arguments.Type != ojson.String {
		t.Fatalf("function_call.arguments type = %v, want string; item=%s", arguments.Type, functionCall.Raw)
	}
	if got := arguments.String(); got != "{}" {
		t.Fatalf("function_call.arguments = %q, want %q; item=%s", got, "{}", functionCall.Raw)
	}
}

func TestConvertClaudeRequestToCodex_ToolResultMixedContentAndUnknownToolReference(t *testing.T) {
	inputJSON := `{
		"model": "gpt-6-astra",
		"tools": [
			{"name": "ToolSearch", "input_schema": {"type": "object"}},
			{"name": "WebSearch", "defer_loading": true, "input_schema": {"type": "object", "properties": {"query": {"type": "string"}}}}
		],
		"messages": [
			{"role": "user", "content": "Find tools"},
			{
				"role": "assistant",
				"content": [
					{"type": "tool_use", "id": "call_1", "name": "ToolSearch", "input": {"query": "web"}}
				]
			},
			{
				"role": "user",
				"content": [
					{
						"type": "tool_result",
						"tool_use_id": "call_1",
						"content": [
							{"type": "text", "text": "Matched tools:"},
							{"type": "tool_reference", "tool_name": "WebSearch"},
							{"type": "tool_reference", "tool_name": "NonExistentTool"}
						]
					}
				]
			}
		]
	}`

	out, err := ConvertClaudeRequestToCodex("gpt-6-astra", []byte(inputJSON), false)
	if err != nil {
		t.Fatalf("ConvertClaudeRequestToCodex error: %v", err)
	}

	outputParts := ojson.GetBytesNoCopy(out, `input.#(type=="function_call_output").output`).Array()
	if len(outputParts) != 3 {
		t.Fatalf("expected 3 output parts in mixed tool_result, got %d: %s", len(outputParts), ojson.GetBytesNoCopy(out, `input.#(call_id=="call_1").output`).Raw)
	}
	if outputParts[0].Get("text").String() != "Matched tools:" {
		t.Fatalf("unexpected outputParts[0]: %s", outputParts[0].Raw)
	}
	if !strings.Contains(outputParts[1].Get("text").String(), "WebSearch") {
		t.Fatalf("expected WebSearch tool_reference in outputParts[1], got: %s", outputParts[1].Raw)
	}

	addTools := ojson.GetBytesNoCopy(out, `input.#(type=="additional_tools").tools`).Array()
	if len(addTools) != 1 || addTools[0].Get("name").String() != "WebSearch" {
		t.Fatalf("expected only known WebSearch in additional_tools, got: %s", ojson.GetBytesNoCopy(out, `input.#(type=="additional_tools")`).Raw)
	}
}
