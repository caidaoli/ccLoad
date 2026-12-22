package protocol_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"ccLoad/internal/protocol"
	"ccLoad/internal/protocol/builtin"

	"github.com/tidwall/gjson"
)

func registryToolInputEvents(t *testing.T, chunks [][]byte) []gjson.Result {
	t.Helper()
	var events []gjson.Result
	for _, chunk := range chunks {
		for line := range bytes.SplitSeq(chunk, []byte{'\n'}) {
			if !bytes.HasPrefix(line, []byte("data:")) {
				continue
			}
			payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
			if bytes.Equal(payload, []byte("[DONE]")) {
				continue
			}
			if !json.Valid(payload) {
				t.Fatalf("invalid translated SSE data %q", payload)
			}
			events = append(events, gjson.ParseBytes(payload))
		}
	}
	return events
}

func TestRegistryVertexPartialArgs(t *testing.T) {
	t.Parallel()
	for _, target := range []protocol.Protocol{protocol.OpenAI, protocol.Anthropic, protocol.Codex} {
		for _, tc := range []struct {
			name, identity, continuationIdentity string
			incomplete, signatureCarrier         bool
		}{
			{name: "id", identity: `"id":"call_1",`},
			{name: "incomplete", identity: `"id":"call_1",`, incomplete: true},
			{name: "call_id", identity: `"call_id":"call_1",`, continuationIdentity: `"call_id":"call_1",`},
			{name: "callId", identity: `"callId":"call_1",`, continuationIdentity: `"callId":"call_1",`},
			{name: "id_precedence", identity: `"id":"call_1","call_id":"ignored","callId":"ignored_too",`, continuationIdentity: `"id":"call_1","call_id":"different","callId":"different_too",`},
			{name: "call_id_precedence", identity: `"id":"","call_id":"call_1","callId":"ignored",`, continuationIdentity: `"call_id":"call_1","callId":"different",`},
			{name: "empty_signature_carrier", identity: `"id":"call_1",`, signatureCarrier: true},
		} {
			t.Run(fmt.Sprintf("%s/%s", target, tc.name), func(t *testing.T) {
				reg := protocol.NewRegistry()
				builtin.Register(reg)
				var state any
				var args strings.Builder
				var chatCallID string
				failed, succeeded := 0, false
				frames := []string{fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{%s"name":"weather","partialArgs":[{"jsonPath":"$.city","stringValue":"New ","willContinue":true}],"willContinue":true}}]}}],"responseId":"resp_1"}`, tc.identity)}
				if tc.signatureCarrier {
					frames = append(frames, `{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"","thoughtSignature":"signature"}]}}],"responseId":"resp_1"}`)
				}
				if !tc.incomplete {
					frames = append(frames, fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{%s"partialArgs":[{"jsonPath":"$.city","stringValue":"York"}],"willContinue":false}}]},"finishReason":"STOP"}],"responseId":"resp_1"}`, tc.continuationIdentity), "[DONE]")
				}
				consume := func(chunks [][]byte) {
					for _, event := range registryToolInputEvents(t, chunks) {
						switch target {
						case protocol.OpenAI:
							for _, call := range event.Get("choices.0.delta.tool_calls").Array() {
								if id := call.Get("id").String(); id != "" {
									if chatCallID != "" && chatCallID != id {
										t.Fatalf("tool call identity changed: %q -> %q", chatCallID, id)
									}
									chatCallID = id
								}
								args.WriteString(call.Get("function.arguments").String())
							}
							succeeded = succeeded || event.Get("choices.0.finish_reason").String() == "tool_calls"
						case protocol.Anthropic:
							if event.Get("delta.type").String() == "input_json_delta" {
								args.WriteString(event.Get("delta.partial_json").String())
							}
							succeeded = succeeded || event.Get("type").String() == "message_stop"
						case protocol.Codex:
							if event.Get("type").String() == "response.function_call_arguments.delta" {
								args.WriteString(event.Get("delta").String())
							}
							if event.Get("type").String() == "response.failed" {
								failed++
							}
							succeeded = succeeded || event.Get("type").String() == "response.completed"
						}
					}
				}
				for _, frame := range frames {
					chunks, err := reg.TranslateResponseStream(context.Background(), protocol.Gemini, target, "gemini-3-pro", nil, nil, []byte("data: "+frame+"\n\n"), &state)
					if err != nil {
						t.Fatal(err)
					}
					consume(chunks)
				}
				chunks, err := protocol.FinalizeResponseToolInput(state)
				consume(chunks)
				if target == protocol.OpenAI && chatCallID != "call_1" {
					t.Fatalf("tool call ID=%q, want call_1", chatCallID)
				}
				if tc.incomplete {
					if err == nil || succeeded {
						t.Fatalf("incomplete args reported success: err=%v success=%v args=%q", err, succeeded, args.String())
					}
					more, _ := protocol.FinalizeResponseToolInput(state)
					consume(more)
					if target == protocol.Codex && failed != 1 {
						t.Fatalf("failure events=%d, want 1", failed)
					}
				} else if err != nil || !succeeded || !json.Valid([]byte(args.String())) || gjson.Get(args.String(), "city").String() != "New York" {
					t.Fatalf("assembled args=%q success=%v error=%v", args.String(), succeeded, err)
				}
			})
		}
	}
}

func TestRegistryVertexInvalidPartialArgsReportsError(t *testing.T) {
	t.Parallel()
	for _, target := range []protocol.Protocol{protocol.OpenAI, protocol.Anthropic, protocol.Codex} {
		for _, tc := range []struct {
			name, initialIdentity, invalidPart string
		}{
			{name: "invalid_path", invalidPart: `{"functionCall":{"id":"call_1","name":"weather","partialArgs":[{"jsonPath":"$.cities[999999999]","stringValue":"x"}],"willContinue":false}}`},
			{name: "interleaved_text", initialIdentity: `"id":"call_1",`, invalidPart: `{"text":"interrupted"}`},
			{name: "interleaved_thought", initialIdentity: `"id":"call_1",`, invalidPart: `{"thought":true,"text":"interrupted"}`},
			{name: "changed_id", initialIdentity: `"id":"call_1",`, invalidPart: `{"functionCall":{"id":"call_2","partialArgs":[{"jsonPath":"$.city","stringValue":"wrong"}],"willContinue":false}}`},
			{name: "changed_call_id", initialIdentity: `"call_id":"call_1",`, invalidPart: `{"functionCall":{"call_id":"call_2","partialArgs":[{"jsonPath":"$.city","stringValue":"wrong"}],"willContinue":false}}`},
			{name: "changed_callId", initialIdentity: `"callId":"call_1",`, invalidPart: `{"functionCall":{"callId":"call_2","partialArgs":[{"jsonPath":"$.city","stringValue":"wrong"}],"willContinue":false}}`},
		} {
			t.Run(fmt.Sprintf("%s/%s", target, tc.name), func(t *testing.T) {
				reg := protocol.NewRegistry()
				builtin.Register(reg)
				var state any
				var events []gjson.Result
				translate := func(frame string) error {
					chunks, err := reg.TranslateResponseStream(context.Background(), protocol.Gemini, target, "gemini-3-pro", nil, nil, []byte("data: "+frame+"\n\n"), &state)
					events = append(events, registryToolInputEvents(t, chunks)...)
					return err
				}
				if tc.initialIdentity != "" {
					initial := fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{%s"name":"weather","partialArgs":[{"jsonPath":"$.city","stringValue":"New ","willContinue":true}],"willContinue":true}}]}}],"responseId":"resp_1"}`, tc.initialIdentity)
					if err := translate(initial); err != nil {
						t.Fatal(err)
					}
				}
				invalid := fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[%s]}}],"responseId":"resp_1"}`, tc.invalidPart)
				if err := translate(invalid); err == nil {
					t.Fatal("invalid partialArgs must propagate a conversion error")
				}
				for _, frame := range []string{
					`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.city","stringValue":"York"}],"willContinue":false}}]},"finishReason":"STOP"}],"responseId":"resp_1"}`,
					"[DONE]",
				} {
					if err := translate(frame); err == nil {
						t.Fatalf("failed tool input recovered on frame %s", frame)
					}
				}
				for range 2 {
					chunks, err := protocol.FinalizeResponseToolInput(state)
					events = append(events, registryToolInputEvents(t, chunks)...)
					if err == nil {
						t.Fatal("failed tool input finalized successfully")
					}
				}
				failures := 0
				for _, event := range events {
					if event.Get("type").String() == "response.failed" {
						failures++
					}
					if event.Get("type").String() == "response.completed" || event.Get("type").String() == "message_stop" || event.Get("choices.0.finish_reason").String() != "" {
						t.Fatalf("invalid arguments reported success: %s", event.Raw)
					}
					if event.Get("choices.0.delta.content").String() != "" || event.Get("choices.0.delta.reasoning_content").String() != "" || event.Get("type").String() == "response.content_part.added" || event.Get("type").String() == "response.output_text.delta" || event.Get("type").String() == "response.reasoning_summary_text.delta" {
						t.Fatalf("invalid arguments emitted interleaved content: %s", event.Raw)
					}
					if event.Get("type").String() == "content_block_start" && event.Get("content_block.type").String() != "tool_use" {
						t.Fatalf("invalid arguments opened another content block: %s", event.Raw)
					}
					if event.Get("type").String() == "response.output_item.added" && event.Get("item.type").String() != "function_call" {
						t.Fatalf("invalid arguments opened another output item: %s", event.Raw)
					}
				}
				if target == protocol.Codex && failures != 1 {
					t.Fatalf("failure events=%d, want 1", failures)
				}
			})
		}
	}
}

func TestRegistryApplyPatchResponsesValidateArgumentsAndCompleteConsistently(t *testing.T) {
	request := []byte(`{"model":"test","input":"edit","tools":[{"type":"custom","name":"apply_patch"}]}`)
	for _, source := range []protocol.Protocol{protocol.OpenAI, protocol.Anthropic, protocol.Gemini} {
		for _, invalid := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/invalid=%v", source, invalid), func(t *testing.T) {
				reg := protocol.NewRegistry()
				builtin.Register(reg)
				translated, err := reg.TranslateRequest(protocol.Codex, source, "test", request, true)
				if err != nil {
					t.Fatal(err)
				}
				input := any("patch\nnext")
				if invalid {
					input = 42
				}
				args, err := json.Marshal(map[string]any{"input": input})
				if err != nil {
					t.Fatal(err)
				}
				call := map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "apply_patch", "arguments": string(args)}}
				var response any
				var rawEvents []any
				switch source {
				case protocol.OpenAI:
					response = map[string]any{"id": "chat_1", "choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "tool_calls": []any{call}}, "finish_reason": "tool_calls"}}}
					call["index"] = 0
					rawEvents = []any{map[string]any{"id": "chat_1", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{call}}, "finish_reason": "tool_calls"}}}, "[DONE]"}
				case protocol.Anthropic:
					response = map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "model": "test", "content": []any{map[string]any{"type": "tool_use", "id": "c1", "name": "apply_patch", "input": json.RawMessage(args)}}, "stop_reason": "tool_use", "usage": map[string]int{"input_tokens": 1, "output_tokens": 1}}
					rawEvents = []any{
						map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_1", "model": "test", "usage": map[string]int{"input_tokens": 1}}},
						map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use", "id": "c1", "name": "apply_patch", "input": map[string]any{}}},
						map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(args)}},
						map[string]any{"type": "content_block_stop", "index": 0},
						map[string]any{"type": "message_delta", "delta": map[string]string{"stop_reason": "tool_use"}, "usage": map[string]int{"output_tokens": 1}},
						map[string]any{"type": "message_stop"},
					}
				case protocol.Gemini:
					response = map[string]any{"responseId": "gemini_1", "modelVersion": "test", "candidates": []any{map[string]any{"index": 0, "content": map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"id": "c1", "name": "apply_patch", "args": json.RawMessage(args)}}}}, "finishReason": "STOP"}}}
					// Gemini 线协议没有 [DONE]，网关在语义终态后补喂（同 CLIProxyAPI executor）。
					rawEvents = []any{response, "[DONE]"}
				}
				raw, err := json.Marshal(response)
				if err != nil {
					t.Fatal(err)
				}
				body, nonStreamErr := reg.TranslateResponseNonStream(context.Background(), source, protocol.Codex, "test", request, translated, raw)
				if (nonStreamErr != nil) != invalid {
					t.Fatalf("non-stream error=%v, invalid=%v, response=%s", nonStreamErr, invalid, body)
				}
				var state any
				var events []gjson.Result
				var streamErr error
				for _, event := range rawEvents {
					var payload []byte
					if event == "[DONE]" {
						payload = []byte("[DONE]")
					} else {
						payload, err = json.Marshal(event)
						if err != nil {
							t.Fatal(err)
						}
					}
					chunks, err := reg.TranslateResponseStream(context.Background(), source, protocol.Codex, "test", request, translated, append(append([]byte("data: "), payload...), '\n', '\n'), &state)
					events = append(events, registryToolInputEvents(t, chunks)...)
					if err != nil {
						streamErr = err
						break
					}
				}
				chunks, finalizeErr := protocol.FinalizeResponseToolInput(state)
				events = append(events, registryToolInputEvents(t, chunks)...)
				if (streamErr != nil) != invalid || (finalizeErr != nil) != invalid {
					t.Fatalf("stream error=%v finalize error=%v, invalid=%v", streamErr, finalizeErr, invalid)
				}
				failures, completions := 0, 0
				var deltaInput, doneInput, itemInput, terminalInput string
				for _, event := range events {
					switch event.Get("type").String() {
					case "response.failed":
						failures++
						if event.Get("response.error.code").String() != "invalid_tool_arguments" {
							t.Fatalf("unexpected failure: %s", event.Raw)
						}
					case "response.completed":
						completions++
						terminalInput = event.Get("response.output.0.input").String()
					case "response.custom_tool_call_input.delta":
						deltaInput += event.Get("delta").String()
					case "response.custom_tool_call_input.done":
						doneInput = event.Get("input").String()
					case "response.output_item.done":
						itemInput = event.Get("item.input").String()
					}
				}
				if invalid {
					if failures != 1 || completions != 0 || doneInput != "" || itemInput != "" {
						t.Fatalf("invalid input completed: failures=%d completions=%d done=%q item=%q", failures, completions, doneInput, itemInput)
					}
				} else if failures != 0 || completions != 1 || deltaInput != input || doneInput != input || itemInput != input || terminalInput != input || gjson.GetBytes(body, "output.0.input").String() != input {
					t.Fatalf("inconsistent successful patch: delta=%q done=%q item=%q terminal=%q nonstream=%s", deltaInput, doneInput, itemInput, terminalInput, body)
				}
			})
		}
	}
}

func TestRegistryApplyPatchEmptyEOFRejectsMissingSourceTerminator(t *testing.T) {
	request := []byte(`{"model":"test","input":"edit","tools":[{"type":"custom","name":"apply_patch"}]}`)
	for _, source := range []protocol.Protocol{protocol.OpenAI, protocol.Anthropic, protocol.Gemini} {
		t.Run(string(source), func(t *testing.T) {
			reg := protocol.NewRegistry()
			builtin.Register(reg)
			var state any
			if _, err := reg.TranslateResponseStream(context.Background(), source, protocol.Codex, "test", request, nil, nil, &state); err != nil {
				t.Fatal(err)
			}
			chunks, err := protocol.FinalizeResponseToolInput(state)
			events := registryToolInputEvents(t, chunks)
			if err == nil || len(events) != 1 || events[0].Get("type").String() != "response.failed" {
				t.Fatalf("empty EOF succeeded: error=%v events=%v", err, events)
			}
			if chunks, err := protocol.FinalizeResponseToolInput(state); err == nil || len(chunks) != 0 {
				t.Fatalf("repeated EOF duplicated failure: error=%v chunks=%q", err, chunks)
			}
		})
	}
}

const (
	registryBarePatch       = "*** Begin Patch\n*** Add File: a.txt\n+body\n*** End Patch"
	registryBarePatchFinish = `{"id":"r1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`
)

/**
 * @brief 构造一帧 Chat Completions 工具调用增量
 * @param index 工具调用序号
 * @param id 调用 ID；空表示该帧不携带
 * @param name 函数名；空表示该帧不携带
 * @param args 本帧参数片段
 * @return 不含 SSE 前缀的 JSON
 */
func registryChatToolDelta(index int, id, name, args string) string {
	return fmt.Sprintf(`{"id":"r1","choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}]}}]}`, index, id, name, args)
}

/**
 * @brief 把 Chat 流经 Registry 转为 Responses 事件并执行流末校验
 * @param t 测试上下文
 * @param request 客户端 Responses 请求
 * @param frames 上游数据帧，不含 SSE 前缀
 * @return 已输出的 Responses 事件
 * @return 首个转换或流末校验错误；成功时为 nil
 */
func translateRegistryChatStream(t *testing.T, request []byte, frames []string) ([]gjson.Result, error) {
	t.Helper()
	reg := protocol.NewRegistry()
	builtin.Register(reg)
	var state any
	var events []gjson.Result
	for _, frame := range frames {
		chunks, err := reg.TranslateResponseStream(t.Context(), protocol.OpenAI, protocol.Codex, "test", request, nil, []byte("data: "+frame+"\n\n"), &state)
		events = append(events, registryToolInputEvents(t, chunks)...)
		if err != nil {
			return events, err
		}
	}
	chunks, err := protocol.FinalizeResponseToolInput(state)
	return append(events, registryToolInputEvents(t, chunks)...), err
}

/**
 * @brief 上游直接以补丁文本作为参数时，流式与非流式都还原为完整的 apply_patch 调用
 * @param t 测试上下文
 */
func TestRegistryApplyPatchRecoversBarePatch(t *testing.T) {
	request := []byte(`{"model":"test","input":"edit","tools":[{"type":"custom","name":"apply_patch"},{"type":"function","name":"other"}]}`)
	t.Run("stream", func(t *testing.T) {
		events, err := translateRegistryChatStream(t, request, []string{
			registryChatToolDelta(0, "c1", "", "  *** Beg"),
			registryChatToolDelta(1, "c2", "other", `{"x":1}`),
			registryChatToolDelta(0, "", "apply_patch", registryBarePatch[len("*** Beg"):]+"\n"),
			registryBarePatchFinish, "[DONE]",
		})
		if err != nil {
			t.Fatal(err)
		}
		var delta, done string
		var completed gjson.Result
		for _, event := range events {
			switch event.Get("type").String() {
			case "response.custom_tool_call_input.delta":
				delta += event.Get("delta").String()
			case "response.custom_tool_call_input.done":
				done += event.Get("input").String()
			case "response.completed":
				completed = event.Get("response.output")
			}
		}
		if delta != registryBarePatch || done != registryBarePatch || completed.Get("0.input").String() != registryBarePatch ||
			completed.Get("0.call_id").String() != "c1" || completed.Get("1.arguments").String() != `{"x":1}` {
			t.Fatalf("unexpected recovered stream: delta=%q done=%q output=%s", delta, done, completed.Raw)
		}
	})
	for name, patch := range map[string]string{
		"add":         registryBarePatch,
		"delete":      "*** Begin Patch\n*** Delete File: a.txt\n*** End Patch",
		"update":      "*** Begin Patch\n*** Environment ID: env\n*** Update File: a.txt\n*** Move to: b.txt\n@@ func a\n-old\n+new\n@@\n context\n*** End of File\n*** Delete File: c.txt\n*** End Patch",
		"CRLF update": "*** Begin Patch\r\n*** Update File: a.txt\r\n+new\r\n*** End Patch",
	} {
		t.Run("nonstream "+name, func(t *testing.T) {
			body, err := translateRegistryBarePatch(t, request, patch, "tool_calls")
			if err != nil || gjson.GetBytes(body, "output.0.type").String() != "custom_tool_call" || gjson.GetBytes(body, "output.0.input").String() != patch {
				t.Fatalf("error=%v response=%s", err, body)
			}
		})
	}
}

/**
 * @brief 以裸补丁参数转换一条非流式 Chat 响应
 * @param t 测试上下文
 * @param request 客户端 Responses 请求
 * @param args apply_patch 参数原文
 * @param finishReason 上游结束原因
 * @return Responses 响应
 * @return 转换错误；成功时为 nil
 */
func translateRegistryBarePatch(t *testing.T, request []byte, args, finishReason string) ([]byte, error) {
	t.Helper()
	reg := protocol.NewRegistry()
	builtin.Register(reg)
	raw := fmt.Appendf(nil, `{"id":"r1","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"apply_patch","arguments":%q}}]},"finish_reason":%q}]}`, args, finishReason)
	return reg.TranslateResponseNonStream(t.Context(), protocol.OpenAI, protocol.Codex, "test", request, nil, raw)
}

/**
 * @brief 语法残缺或结束状态不明的裸补丁必须失败，不能交给客户端执行
 * @param t 测试上下文
 */
func TestRegistryApplyPatchRejectsUnsafeBarePatch(t *testing.T) {
	request := []byte(`{"model":"test","input":"edit","tools":[{"type":"custom","name":"apply_patch"}]}`)
	for name, patch := range map[string]string{
		"truncated":              "*** Begin Patch\n*** Add File: a.txt\n+body",
		"no file operation":      "*** Begin Patch\n*** Environment ID: env\n*** End Patch",
		"empty path":             "*** Begin Patch\n*** Delete File: \n*** End Patch",
		"unknown directive":      "*** Begin Patch\n*** Rename File: a.txt\n*** End Patch",
		"add line without plus":  "*** Begin Patch\n*** Add File: a.txt\nbody\n*** End Patch",
		"empty add":              "*** Begin Patch\n*** Add File: a.txt\n*** End Patch",
		"empty hunk":             "*** Begin Patch\n*** Update File: a.txt\n@@\n*** End Patch",
		"empty trailing hunk":    "*** Begin Patch\n*** Update File: a.txt\n+new\n@@\n*** End Patch",
		"move after body":        "*** Begin Patch\n*** Update File: a.txt\n+new\n*** Move to: b.txt\n*** End Patch",
		"body after end of file": "*** Begin Patch\n*** Update File: a.txt\n+new\n*** End of File\n+more\n*** End Patch",
		"content after delete":   "*** Begin Patch\n*** Delete File: a.txt\n+body\n*** End Patch",
		"mixed with JSON":        registryBarePatch + `{"input":"x"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if body, err := translateRegistryBarePatch(t, request, patch, "tool_calls"); err == nil {
				t.Fatalf("nonstream accepted invalid patch: %s", body)
			}
			events, err := translateRegistryChatStream(t, request, []string{registryChatToolDelta(0, "c1", "apply_patch", patch), registryBarePatchFinish, "[DONE]"})
			assertRegistryPatchFailure(t, events, err)
		})
	}

	first := registryChatToolDelta(0, "c1", "apply_patch", registryBarePatch)
	lengthFinish := strings.Replace(registryBarePatchFinish, "tool_calls", "length", 1)
	for name, frames := range map[string][]string{
		"EOF without finish":     {first},
		"impossible prefix":      {registryChatToolDelta(0, "c1", "apply_patch", "*** Inv")},
		"finish on other choice": {first, strings.Replace(registryBarePatchFinish, `"index":0`, `"index":1`, 1), "[DONE]"},
		"length":                 {first, lengthFinish, "[DONE]"},
		"duplicate call ID":      {first, registryChatToolDelta(1, "c1", "apply_patch", registryBarePatch), registryBarePatchFinish, "[DONE]"},
		"identity conflict":      {first, registryChatToolDelta(0, "c2", "apply_patch", ""), registryBarePatchFinish, "[DONE]"},
	} {
		t.Run(name, func(t *testing.T) {
			events, err := translateRegistryChatStream(t, request, frames)
			assertRegistryPatchFailure(t, events, err)
		})
	}
	t.Run("nonstream content_filter", func(t *testing.T) {
		if body, err := translateRegistryBarePatch(t, request, registryBarePatch, "content_filter"); err == nil {
			t.Fatalf("accepted filtered patch: %s", body)
		}
	})
}

/**
 * @brief 断言补丁流以唯一的 response.failed 结束且未交付任何可执行输入
 * @param t 测试上下文
 * @param events 已输出的 Responses 事件
 * @param err 转换或流末校验错误
 */
func assertRegistryPatchFailure(t *testing.T, events []gjson.Result, err error) {
	t.Helper()
	failures := 0
	for _, event := range events {
		switch event.Get("type").String() {
		case "response.failed":
			failures++
		case "response.completed", "response.incomplete", "response.custom_tool_call_input.done", "response.output_item.done":
			t.Fatalf("unsafe patch was delivered: %s", event.Raw)
		}
	}
	if err == nil || failures != 1 {
		t.Fatalf("error=%v failures=%d events=%v", err, failures, events)
	}
}

// TestRegistry_Stream_OpenAIToCodex_ToolCalls 验证 OpenAI stream tool_calls 增量
// 经过多个 chunk 拼接 arguments 后，[DONE] 时输出 response.output_item.done（type=function_call）。
func TestRegistry_Stream_OpenAIToCodex_ToolCalls(t *testing.T) {
	t.Parallel()
	reg := protocol.NewRegistry()
	builtin.Register(reg)

	chunks := []string{
		// chunk 1: tool_call 开头，携带 id/name，arguments 为空字符串
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_abc","type":"function","function":{"name":"get_weather","arguments":""}}]}}]}` + "\n\n",
		// chunk 2: arguments 第一段
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}}]}` + "\n\n",
		// chunk 3: arguments 第二段（完整 JSON 闭合）
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Beijing\"}"}}]}}]}` + "\n\n",
		// chunk 4: finish_reason
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
		// chunk 5: [DONE]
		"data: [DONE]\n\n",
	}

	var state any
	var allOutput bytes.Buffer
	for _, chunk := range chunks {
		out, err := reg.TranslateResponseStream(context.Background(), protocol.OpenAI, protocol.Codex, "gpt-4o", nil, nil, []byte(chunk), &state)
		if err != nil {
			t.Fatalf("stream error: %v", err)
		}
		for _, b := range out {
			allOutput.Write(b)
		}
	}

	result := allOutput.String()
	if !strings.Contains(result, `event: response.output_item.done`) {
		t.Fatalf("expected response.output_item.done event, got:\n%s", result)
	}
	if !strings.Contains(result, `"type":"function_call"`) {
		t.Fatalf("expected type=function_call, got:\n%s", result)
	}
	if !strings.Contains(result, `"name":"get_weather"`) {
		t.Fatalf("expected name=get_weather, got:\n%s", result)
	}
	// 拼接后的完整 arguments 字符串应完整出现（JSON 字符串内部以转义形式存在）
	if !strings.Contains(result, `city`) {
		t.Fatalf("expected city in arguments, got:\n%s", result)
	}
	if !strings.Contains(result, `Beijing`) {
		t.Fatalf("expected Beijing in arguments, got:\n%s", result)
	}
	// call_id 应保留原始 id
	if !strings.Contains(result, `"call_id":"call_abc"`) {
		t.Fatalf("expected call_id=call_abc, got:\n%s", result)
	}
	// 必须有 response.completed
	if !strings.Contains(result, `event: response.completed`) {
		t.Fatalf("expected response.completed event, got:\n%s", result)
	}
}

func TestRegistry_Stream_CodexToOpenAI_FunctionCallStringArgumentsStayRawJSON(t *testing.T) {
	t.Parallel()
	reg := protocol.NewRegistry()
	builtin.Register(reg)

	codexChunk := `event: response.output_item.done
data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_skill_1","name":"Skill","arguments":"{\"args\":\"skill: \\\"superpowers:using-superpowers\\\"\",\"skill\":\"superpowers:using-superpowers\"}"}}

`

	var state any
	out, err := reg.TranslateResponseStream(context.Background(), protocol.Codex, protocol.OpenAI, "gpt-4o", nil, nil, []byte(codexChunk), &state)
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("expected one output chunk, got %#v", out)
	}
	result := string(out[0])
	if !strings.Contains(result, `"arguments":"{\"args\":\"skill: \\\"superpowers:using-superpowers\\\"\",\"skill\":\"superpowers:using-superpowers\"}"`) {
		t.Fatalf("expected raw JSON arguments string, got:\n%s", result)
	}
}

func TestRegistry_Stream_CodexToOpenAI_FunctionCallIndices(t *testing.T) {
	t.Parallel()
	reg := protocol.NewRegistry()
	builtin.Register(reg)

	chunks := []string{
		`event: response.output_item.done
data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"one\"}"}}

`,
		`event: response.output_item.done
data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_2","name":"search","arguments":"{\"q\":\"two\"}"}}

`,
	}

	var state any
	var outputs [][]byte
	for _, chunk := range chunks {
		out, err := reg.TranslateResponseStream(context.Background(), protocol.Codex, protocol.OpenAI, "gpt-4o", nil, nil, []byte(chunk), &state)
		if err != nil {
			t.Fatalf("stream error: %v", err)
		}
		outputs = append(outputs, out...)
	}

	if len(outputs) != 2 {
		t.Fatalf("expected 2 output chunks, got %d", len(outputs))
	}
	if !strings.Contains(string(outputs[0]), `"index":0`) {
		t.Fatalf("expected first tool call index 0, got:\n%s", outputs[0])
	}
	if !strings.Contains(string(outputs[1]), `"index":1`) {
		t.Fatalf("expected second tool call index 1, got:\n%s", outputs[1])
	}
}

func TestRegistry_Stream_CodexToOpenAI_FunctionCallCompletion(t *testing.T) {
	t.Parallel()
	reg := protocol.NewRegistry()
	builtin.Register(reg)

	chunks := []string{
		`event: response.output_item.done
data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"one\"}"}}

`,
		`event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-4o","usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}

`,
	}

	var state any
	var outputs [][]byte
	for _, chunk := range chunks {
		out, err := reg.TranslateResponseStream(context.Background(), protocol.Codex, protocol.OpenAI, "gpt-4o", nil, nil, []byte(chunk), &state)
		if err != nil {
			t.Fatalf("stream error: %v", err)
		}
		outputs = append(outputs, out...)
	}

	if len(outputs) != 3 {
		t.Fatalf("expected tool call chunk + finish chunk + [DONE], got %d", len(outputs))
	}
	events := parseSSEEvents(t, string(bytes.Join(outputs, nil)))
	if len(events) != 3 {
		t.Fatalf("expected three SSE events, got %q", outputs)
	}
	tool := gjson.Get(events[0].RawData, "choices.0.delta.tool_calls.0")
	args := mustJSONMap(t, []byte(tool.Get("function.arguments").String()))
	if tool.Get("id").String() != "call_1" || tool.Get("function.name").String() != "lookup" || args["q"] != "one" {
		t.Fatalf("unexpected tool call: %s", tool.Raw)
	}
	if gjson.Get(events[1].RawData, "choices.0.finish_reason").String() != "tool_calls" {
		t.Fatalf("expected completion finish_reason=tool_calls, got:\n%s", outputs[1])
	}
	if string(outputs[2]) != "data: [DONE]\n\n" {
		t.Fatalf("expected OpenAI DONE sentinel, got:\n%s", outputs[2])
	}
}

// TestRegistry_Stream_CodexToAnthropic_FunctionCall 验证 Codex stream function_call
// 转成 Anthropic content_block_start(type=tool_use) + input_json_delta + content_block_stop。
func TestRegistry_Stream_CodexToAnthropic_FunctionCall(t *testing.T) {
	t.Parallel()
	reg := protocol.NewRegistry()
	builtin.Register(reg)

	codexChunk := `event: response.output_item.done
data: {"type":"response.output_item.done","item":{"type":"function_call","id":"toolu_01","call_id":"call_fc1","name":"calculator","arguments":"{\"expr\":\"1+2\"}"}}

`

	var state any
	out, err := reg.TranslateResponseStream(context.Background(), protocol.Codex, protocol.Anthropic, "claude-3-5-sonnet", nil, nil, []byte(codexChunk), &state)
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if len(out) == 0 {
		t.Fatalf("expected output chunks, got none")
	}

	result := string(bytes.Join(out, nil))
	if !strings.Contains(result, `event: content_block_start`) {
		t.Fatalf("expected content_block_start, got:\n%s", result)
	}
	if !strings.Contains(result, `"type":"tool_use"`) {
		t.Fatalf("expected type=tool_use, got:\n%s", result)
	}
	if !strings.Contains(result, `"name":"calculator"`) {
		t.Fatalf("expected name=calculator, got:\n%s", result)
	}
	if !strings.Contains(result, `event: content_block_delta`) {
		t.Fatalf("expected content_block_delta, got:\n%s", result)
	}
	if !strings.Contains(result, `"input_json_delta"`) {
		t.Fatalf("expected input_json_delta type, got:\n%s", result)
	}
	if !strings.Contains(result, `expr`) {
		t.Fatalf("expected expr in partial_json, got:\n%s", result)
	}
	if !strings.Contains(result, `event: content_block_stop`) {
		t.Fatalf("expected content_block_stop, got:\n%s", result)
	}
}

func TestRegistry_Stream_CodexToAnthropic_FunctionCallUsesCallID(t *testing.T) {
	t.Parallel()
	reg := protocol.NewRegistry()
	builtin.Register(reg)

	codexChunk := `event: response.output_item.done
data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_fc1","name":"calculator","arguments":"{\"expr\":\"1+2\"}"}}

`

	var state any
	out, err := reg.TranslateResponseStream(context.Background(), protocol.Codex, protocol.Anthropic, "claude-3-5-sonnet", nil, nil, []byte(codexChunk), &state)
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if len(out) == 0 {
		t.Fatalf("expected output chunks, got none")
	}

	result := string(bytes.Join(out, nil))
	if !strings.Contains(result, `"id":"call_fc1"`) {
		t.Fatalf("expected tool_use id to preserve call_id, got:\n%s", result)
	}
}

func TestRegistry_Stream_CodexToAnthropic_FunctionCallCompletion(t *testing.T) {
	t.Parallel()
	reg := protocol.NewRegistry()
	builtin.Register(reg)

	chunks := []string{
		`event: response.output_item.done
data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_fc1","name":"calculator","arguments":"{\"expr\":\"1+2\"}"}}

`,
		`event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","model":"claude-3-5-sonnet","usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}

`,
	}

	var state any
	var outputs [][]byte
	for _, chunk := range chunks {
		out, err := reg.TranslateResponseStream(context.Background(), protocol.Codex, protocol.Anthropic, "claude-3-5-sonnet", nil, nil, []byte(chunk), &state)
		if err != nil {
			t.Fatalf("stream error: %v", err)
		}
		outputs = append(outputs, out...)
	}

	result := string(bytes.Join(outputs, nil))
	if strings.Count(result, `event: content_block_stop`) != 1 {
		t.Fatalf("expected exactly one content_block_stop for tool-only response, got:\n%s", result)
	}
	if !strings.Contains(result, `"stop_reason":"tool_use"`) {
		t.Fatalf("expected stop_reason=tool_use for tool-only response, got:\n%s", result)
	}
}

func TestRegistry_Stream_CodexToAnthropic_TextThenFunctionCall(t *testing.T) {
	t.Parallel()
	reg := protocol.NewRegistry()
	builtin.Register(reg)

	chunks := []string{
		`event: response.output_text.delta
data: {"type":"response.output_text.delta","delta":"thinking..."}

`,
		`event: response.output_item.done
data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_fc1","name":"calculator","arguments":"{\"expr\":\"1+2\"}"}}

`,
		`event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","model":"claude-3-5-sonnet","usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}

`,
	}

	var state any
	var outputs [][]byte
	for _, chunk := range chunks {
		out, err := reg.TranslateResponseStream(context.Background(), protocol.Codex, protocol.Anthropic, "claude-3-5-sonnet", nil, nil, []byte(chunk), &state)
		if err != nil {
			t.Fatalf("stream error: %v", err)
		}
		outputs = append(outputs, out...)
	}

	result := string(bytes.Join(outputs, nil))
	if strings.Count(result, `event: content_block_start`) != 2 {
		t.Fatalf("expected separate text/tool content blocks, got:\n%s", result)
	}
	if !strings.Contains(result, `event: content_block_start`) || !strings.Contains(result, `"index":0`) || !strings.Contains(result, `"type":"text"`) {
		t.Fatalf("expected text block at index 0, got:\n%s", result)
	}
	if !strings.Contains(result, `"index":1`) || !strings.Contains(result, `"type":"tool_use"`) || !strings.Contains(result, `"id":"call_fc1"`) || !strings.Contains(result, `"name":"calculator"`) {
		t.Fatalf("expected tool block at index 1, got:\n%s", result)
	}
	if strings.Count(result, `event: content_block_stop`) != 2 {
		t.Fatalf("expected exactly two content_block_stop events, got:\n%s", result)
	}
	if !strings.Contains(result, `"stop_reason":"tool_use"`) {
		t.Fatalf("expected stop_reason=tool_use when final block is tool_use, got:\n%s", result)
	}
}

// TestRegistry_Stream_CodexToAnthropic_Reasoning 验证 Codex stream reasoning（有 summary text）
// 转成 Anthropic thinking 块（content_block_start + thinking_delta + content_block_stop）。
func TestRegistry_Stream_CodexToAnthropic_Reasoning(t *testing.T) {
	t.Parallel()
	reg := protocol.NewRegistry()
	builtin.Register(reg)

	// reasoning item 包含 summary 数组
	codexChunk := `event: response.output_item.done
data: {"type":"response.output_item.done","item":{"type":"reasoning","id":"rs_01","summary":[{"type":"summary_text","text":"step by step reasoning"}]}}

`

	var state any
	out, err := reg.TranslateResponseStream(context.Background(), protocol.Codex, protocol.Anthropic, "claude-3-5-sonnet", nil, nil, []byte(codexChunk), &state)
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	if len(out) == 0 {
		t.Fatalf("expected output chunks, got none")
	}

	result := string(bytes.Join(out, nil))
	if !strings.Contains(result, `event: content_block_start`) {
		t.Fatalf("expected content_block_start, got:\n%s", result)
	}
	if !strings.Contains(result, `"type":"thinking"`) {
		t.Fatalf("expected type=thinking, got:\n%s", result)
	}
	if !strings.Contains(result, `event: content_block_delta`) {
		t.Fatalf("expected content_block_delta, got:\n%s", result)
	}
	if !strings.Contains(result, `"thinking_delta"`) {
		t.Fatalf("expected thinking_delta type, got:\n%s", result)
	}
	if !strings.Contains(result, `"step by step reasoning"`) {
		t.Fatalf("expected reasoning text, got:\n%s", result)
	}
	if !strings.Contains(result, `event: content_block_stop`) {
		t.Fatalf("expected content_block_stop, got:\n%s", result)
	}
}

// TestRegistry_Stream_OpenAIToAnthropic_ToolCalls 验证 OpenAI stream tool_calls 增量
// 在 finish_reason=tool_calls 时批量输出 Anthropic tool_use 块（start+delta+stop）。
func TestRegistry_Stream_OpenAIToAnthropic_ToolCalls(t *testing.T) {
	t.Parallel()
	reg := protocol.NewRegistry()
	builtin.Register(reg)

	chunks := []string{
		// chunk 1: tool_call 首 chunk，携带 id/name
		`data: {"id":"chatcmpl-2","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_t1","type":"function","function":{"name":"translate","arguments":""}}]}}]}` + "\n\n",
		// chunk 2: arguments 增量
		`data: {"id":"chatcmpl-2","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"text\":\"hello\"}"}}]}}]}` + "\n\n",
		// chunk 3: finish_reason，触发 flush
		`data: {"id":"chatcmpl-2","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
		"data: [DONE]\n\n",
	}

	var state any
	var allOutput bytes.Buffer
	for _, chunk := range chunks {
		out, err := reg.TranslateResponseStream(context.Background(), protocol.OpenAI, protocol.Anthropic, "gpt-4o", nil, nil, []byte(chunk), &state)
		if err != nil {
			t.Fatalf("stream error: %v", err)
		}
		for _, b := range out {
			allOutput.Write(b)
		}
	}

	result := allOutput.String()
	if !strings.Contains(result, `event: content_block_start`) {
		t.Fatalf("expected content_block_start, got:\n%s", result)
	}
	if !strings.Contains(result, `"type":"tool_use"`) {
		t.Fatalf("expected type=tool_use, got:\n%s", result)
	}
	if !strings.Contains(result, `"name":"translate"`) {
		t.Fatalf("expected name=translate, got:\n%s", result)
	}
	if !strings.Contains(result, `event: content_block_delta`) {
		t.Fatalf("expected content_block_delta, got:\n%s", result)
	}
	if !strings.Contains(result, `"input_json_delta"`) {
		t.Fatalf("expected input_json_delta type, got:\n%s", result)
	}
	if !strings.Contains(result, `"partial_json":"{\"text\":\"hello\"}"`) {
		t.Fatalf("expected tool arguments in partial_json, got:\n%s", result)
	}
	if !strings.Contains(result, `event: content_block_stop`) {
		t.Fatalf("expected content_block_stop, got:\n%s", result)
	}
	if !strings.Contains(result, `"stop_reason":"tool_use"`) {
		t.Fatalf("expected stop_reason=tool_use, got:\n%s", result)
	}
}

func TestRegistry_Stream_OpenAIToAnthropic_TextThenFragmentedToolCalls(t *testing.T) {
	t.Parallel()
	reg := protocol.NewRegistry()
	builtin.Register(reg)

	chunks := []string{
		`data: {"id":"chatcmpl-4","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"让我检查一下"}}]}` + "\n\n",
		`data: {"id":"chatcmpl-4","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_lookup","type":"function","function":{"name":"Bash","arguments":""}}]}}]}` + "\n\n",
		`data: {"id":"chatcmpl-4","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"command\":\"ls\""}}]}}]}` + "\n\n",
		`data: {"id":"chatcmpl-4","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n",
		"data: [DONE]\n\n",
	}

	var state any
	var allOutput bytes.Buffer
	for _, chunk := range chunks {
		out, err := reg.TranslateResponseStream(context.Background(), protocol.OpenAI, protocol.Anthropic, "gpt-4o", nil, nil, []byte(chunk), &state)
		if err != nil {
			t.Fatalf("stream error: %v", err)
		}
		for _, b := range out {
			allOutput.Write(b)
		}
	}

	result := allOutput.String()
	events := parseSSEEvents(t, result)
	expectedEvents := []string{
		"message_start",
		"content_block_start",
		"content_block_delta",
		"content_block_stop",
		"content_block_start",
		"content_block_delta",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}
	if len(events) != len(expectedEvents) {
		t.Fatalf("expected %d SSE events, got %d:\n%s", len(expectedEvents), len(events), result)
	}
	for i, expected := range expectedEvents {
		if events[i].Event != expected {
			t.Fatalf("expected event[%d]=%s, got %s:\n%s", i, expected, events[i].Event, result)
		}
	}

	textStart := mustMap(t, events[1].Data["content_block"])
	if mustInt(t, events[1].Data["index"]) != 0 || mustString(t, textStart["type"]) != "text" {
		t.Fatalf("expected text block to start at index 0, got:\n%s", result)
	}
	textDelta := mustMap(t, events[2].Data["delta"])
	if mustInt(t, events[2].Data["index"]) != 0 || mustString(t, textDelta["type"]) != "text_delta" || mustString(t, textDelta["text"]) != "让我检查一下" {
		t.Fatalf("expected text delta to stay on index 0, got:\n%s", result)
	}
	if mustInt(t, events[3].Data["index"]) != 0 {
		t.Fatalf("expected text block to close on index 0 before tool call, got:\n%s", result)
	}

	toolStart := mustMap(t, events[4].Data["content_block"])
	if mustInt(t, events[4].Data["index"]) != 1 ||
		mustString(t, toolStart["type"]) != "tool_use" ||
		mustString(t, toolStart["id"]) != "call_lookup" ||
		mustString(t, toolStart["name"]) != "Bash" {
		t.Fatalf("expected tool block to open on index 1, got:\n%s", result)
	}
	toolDelta := mustMap(t, events[5].Data["delta"])
	if mustInt(t, events[5].Data["index"]) != 1 ||
		mustString(t, toolDelta["type"]) != "input_json_delta" ||
		mustString(t, toolDelta["partial_json"]) != `{"command":"ls"}` {
		t.Fatalf("expected fragmented tool arguments to be reassembled, got:\n%s", result)
	}
	if mustInt(t, events[6].Data["index"]) != 1 {
		t.Fatalf("expected tool block to close on index 1, got:\n%s", result)
	}

	messageDelta := mustMap(t, events[7].Data["delta"])
	if mustString(t, messageDelta["stop_reason"]) != "tool_use" {
		t.Fatalf("expected stop_reason=tool_use, got:\n%s", result)
	}
}

func TestRegistry_Stream_OpenAIToAnthropic_ToolCalls_AllSplitPoints(t *testing.T) {
	t.Parallel()
	reg := protocol.NewRegistry()
	builtin.Register(reg)

	arguments := `{"command":"ls"}`
	for split := 0; split <= len(arguments); split++ {
		t.Run(fmt.Sprintf("split-%d", split), func(t *testing.T) {
			chunks := []string{
				`data: {"id":"chatcmpl-2","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_lookup","type":"function","function":{"name":"Bash","arguments":""}}]}}]}` + "\n\n",
				fmt.Sprintf(`data: {"id":"chatcmpl-2","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":%q}}]}}]}`+"\n\n", arguments[:split]),
				fmt.Sprintf(`data: {"id":"chatcmpl-2","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":%q}}]},"finish_reason":"tool_calls"}]}`+"\n\n", arguments[split:]),
				"data: [DONE]\n\n",
			}

			var state any
			var allOutput bytes.Buffer
			for _, chunk := range chunks {
				out, err := reg.TranslateResponseStream(context.Background(), protocol.OpenAI, protocol.Anthropic, "gpt-4o", nil, nil, []byte(chunk), &state)
				if err != nil {
					t.Fatalf("split %d stream error: %v", split, err)
				}
				for _, b := range out {
					allOutput.Write(b)
				}
			}

			result := allOutput.String()
			if !strings.Contains(result, `"id":"call_lookup"`) || !strings.Contains(result, `"name":"Bash"`) {
				t.Fatalf("split %d expected tool_use metadata, got:\n%s", split, result)
			}
			if !strings.Contains(result, `"partial_json":"{\"command\":\"ls\"}"`) || !strings.Contains(result, `"stop_reason":"tool_use"`) {
				t.Fatalf("split %d expected reassembled anthropic tool payload, got:\n%s", split, result)
			}
		})
	}
}

// TestRegistry_Stream_OpenAIToAnthropic_Reasoning 验证 OpenAI stream reasoning_content
// 转成 Anthropic thinking 块（start + thinking_delta + stop），finish_reason=stop 时关闭块。
func TestRegistry_Stream_OpenAIToAnthropic_Reasoning(t *testing.T) {
	t.Parallel()
	reg := protocol.NewRegistry()
	builtin.Register(reg)

	chunks := []string{
		// chunk 1: reasoning_content 第一段
		`data: {"id":"chatcmpl-3","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"reasoning_content":"Let me think"}}]}` + "\n\n",
		// chunk 2: reasoning_content 第二段
		`data: {"id":"chatcmpl-3","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"reasoning_content":" carefully"}}]}` + "\n\n",
		// chunk 3: finish_reason=stop，关闭 thinking 块
		`data: {"id":"chatcmpl-3","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		"data: [DONE]\n\n",
	}

	var state any
	var allOutput bytes.Buffer
	for _, chunk := range chunks {
		out, err := reg.TranslateResponseStream(context.Background(), protocol.OpenAI, protocol.Anthropic, "gpt-4o", nil, nil, []byte(chunk), &state)
		if err != nil {
			t.Fatalf("stream error: %v", err)
		}
		for _, b := range out {
			allOutput.Write(b)
		}
	}

	result := allOutput.String()
	if !strings.Contains(result, `event: content_block_start`) {
		t.Fatalf("expected content_block_start, got:\n%s", result)
	}
	if !strings.Contains(result, `"type":"thinking"`) {
		t.Fatalf("expected type=thinking, got:\n%s", result)
	}
	if !strings.Contains(result, `"thinking_delta"`) {
		t.Fatalf("expected thinking_delta type, got:\n%s", result)
	}
	if !strings.Contains(result, `"Let me think"`) {
		t.Fatalf("expected first reasoning chunk, got:\n%s", result)
	}
	if !strings.Contains(result, `" carefully"`) {
		t.Fatalf("expected second reasoning chunk, got:\n%s", result)
	}
	if !strings.Contains(result, `event: content_block_stop`) {
		t.Fatalf("expected content_block_stop, got:\n%s", result)
	}
	// finish_reason=stop → stop_reason=end_turn
	if !strings.Contains(result, `"stop_reason":"end_turn"`) {
		t.Fatalf("expected stop_reason=end_turn, got:\n%s", result)
	}
}
