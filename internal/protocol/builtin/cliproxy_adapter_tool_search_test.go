package builtin

import (
	"context"
	"strings"
	"testing"

	"ccLoad/internal/protocol"

	"github.com/tidwall/gjson"
)

/**
 * @brief 验证 Responses 强制搜索选择在 Registry 边界转换为 Chat 函数选择
 * @param t 测试上下文
 */
func TestRegistryCodexToolSearchChoice(t *testing.T) {
	reg := protocol.NewRegistry()
	Register(reg)
	raw := []byte(`{"tools":[{"type":"tool_search","execution":"client","parameters":{"type":"object","properties":{"query":{"type":"string"}}}}],"tool_choice":{"type":"tool_search"},"input":"find a tool"}`)
	out, err := reg.TranslateRequest(protocol.Codex, protocol.OpenAI, "chat-model", raw, false)
	if err != nil {
		t.Fatal(err)
	}
	choice := gjson.GetBytes(out, "tool_choice")
	if choice.Get("type").String() != "function" || choice.Get("function.name").String() != gjson.GetBytes(out, "tools.0.function.name").String() {
		t.Fatalf("tool_choice does not select the bridged search function: %s", out)
	}
}

func TestCodexToolSearchIsEnabledForOpenAIAndGeminiBridges(t *testing.T) {
	raw := []byte(`{
		"model":"gpt-5.4",
		"tools":[{"type":"tool_search","execution":"client","parameters":{"type":"object"}}],
		"input":[
			{"type":"tool_search_call","execution":"client","call_id":"ts_1","arguments":{"goal":"find"}},
			{"type":"tool_search_output","execution":"client","call_id":"ts_1","tools":[]}
		]
	}`)

	translated, err := cliproxyCodexRequestToOpenAI(t.Context(), "gpt-5.4", raw, false)
	if err != nil {
		t.Fatalf("OpenAI bridge rejected client tool_search: %v", err)
	}
	if got := gjson.GetBytes(translated, "tools.0.function.name").String(); got != "tool_search" {
		t.Fatalf("unexpected translated search function %q: %s", got, translated)
	}

	geminiTranslated, err := cliproxyCodexRequestToGemini(t.Context(), "gpt-5.4", raw, false)
	if err != nil {
		t.Fatalf("Gemini bridge rejected client tool_search: %v", err)
	}
	if got := gjson.GetBytes(geminiTranslated, "tools.0.functionDeclarations.0.name").String(); got != "tool_search" {
		t.Fatalf("unexpected Gemini search function %q: %s", got, geminiTranslated)
	}
	if got := gjson.GetBytes(geminiTranslated, "contents.0.parts.0.functionCall.name").String(); got != "tool_search" {
		t.Fatalf("Gemini bridge dropped tool_search history: %s", geminiTranslated)
	}
	if _, err := cliproxyCodexRequestToAnthropic(t.Context(), "gpt-5.4", raw, false); err == nil || !strings.Contains(err.Error(), "tool_search") {
		t.Fatalf("Anthropic bridge should reject unimplemented tool_search, got %v", err)
	}
}

func TestOpenAIToCodexToolSearchResponseRejectsMalformedArguments(t *testing.T) {
	request := []byte(`{"model":"gpt-5.4","tools":[{"type":"tool_search","execution":"client","parameters":{"type":"object"}}]}`)
	nonStream := []byte(`{"id":"chat_1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"ts_1","type":"function","function":{"name":"tool_search","arguments":"{bad"}}]},"finish_reason":"tool_calls"}]}`)
	if _, err := cliproxyOpenAIResponseToCodexNonStream(context.Background(), "gpt-5.4", request, request, nonStream); err == nil || !strings.Contains(err.Error(), "tool_search_call") {
		t.Fatalf("expected non-stream translation error, got %v", err)
	}

	stream := []byte("data: {\"id\":\"chat_1\",\"object\":\"chat.completion.chunk\",\"created\":1710000000,\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"ts_1\",\"type\":\"function\",\"function\":{\"name\":\"tool_search\",\"arguments\":\"{bad\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
	var state any
	if _, err := cliproxyOpenAIResponseToCodexStream(context.Background(), "gpt-5.4", request, request, stream, &state); err != nil {
		t.Fatalf("arguments may still continue after finish_reason, got %v", err)
	}
	if _, err := cliproxyOpenAIResponseToCodexStream(context.Background(), "gpt-5.4", request, request, []byte("data: [DONE]\n\n"), &state); err == nil || !strings.Contains(err.Error(), "tool_search_call") {
		t.Fatalf("expected stream translation error, got %v", err)
	}
}

func TestCodexCompactionIsDroppedForOpenAIChatBridge(t *testing.T) {
	raw := []byte(`{
		"model":"gpt-5.6-sol",
		"input":[
			{"type":"compaction","encrypted_content":"opaque"},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}
		]
	}`)

	translated, err := cliproxyCodexRequestToOpenAI(t.Context(), "gpt-5.6-sol", raw, true)
	if err != nil {
		t.Fatalf("OpenAI bridge rejected representable request with compaction metadata: %v", err)
	}
	if got := gjson.GetBytes(translated, "messages.0.content.0.text").String(); got != "continue" {
		t.Fatalf("translated message = %q, want continue: %s", got, translated)
	}
	if gjson.GetBytes(translated, "input").Exists() || gjson.GetBytes(translated, "messages.0.type").Exists() {
		t.Fatalf("compaction item leaked into Chat Completions request: %s", translated)
	}
}
