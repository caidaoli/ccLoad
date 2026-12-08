package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

/**
 * @brief 构造可供实际回包处理入口读取的 HTTP 响应。
 * @param contentType 上游声明的媒体类型。
 * @param status HTTP 状态。
 * @param body JSON 或完整 SSE。
 * @return 尚未读取的 HTTP 响应。
 */
func aicodeResponseFixture(contentType string, status int, body string) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Header:        http.Header{"Content-Type": {contentType}, "Content-Length": {"200"}},
		ContentLength: int64(len(body)),
		Body:          io.NopCloser(strings.NewReader(body)),
	}
}

func TestAICodeResponseNormalizesProtoJSON(t *testing.T) {
	resp := aicodeResponseFixture("application/json", http.StatusOK, `{
		"candidates":[{"finish_reason":10,"safety_ratings":[{"category":"7"},{"category":10}]}],
		"prompt_feedback":{"block_reason":5},
		"usage_metadata":{"prompt_token_count":10,"candidates_token_count":4,"total_token_count":14},
		"model_version":"gemini","response_id":"response-1","traceId":"trace-1",
		"creditUsageMetadata":{"consumedCredits":[{"count":"1"}],"remainingCredits":[{"count":"9"}]}
	}`)
	if err := completeAICodeResponse(t.Context(), resp, false, nil, nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]string{
		"response.candidates.0.finishReason":             "IMAGE_SAFETY",
		"response.candidates.0.safetyRatings.0.category": "HARM_CATEGORY_HARASSMENT",
		"response.candidates.0.safetyRatings.1.category": "HARM_CATEGORY_DANGEROUS_CONTENT",
		"response.promptFeedback.blockReason":            "IMAGE_SAFETY",
		"response.usageMetadata.totalTokenCount":         "14",
		"response.modelVersion":                          "gemini",
		"response.responseId":                            "response-1",
		"traceId":                                        "trace-1",
		"consumedCredits.0.count":                        "1",
		"remainingCredits.0.count":                       "9",
	} {
		if got := gjson.GetBytes(body, path).String(); got != want {
			t.Errorf("%s = %q, want %q. Body: %s", path, got, want, body)
		}
	}
}

func TestAICodeResponseCompletesContinuation(t *testing.T) {
	const first = `{"candidates":[{"content":{"role":"model","parts":[{"text":"Start "}]},
		"finishReason":"CONTINUATION","continuationToken":"token-1"}],
		"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"thoughtsTokenCount":4,"cachedContentTokenCount":3,"totalTokenCount":19,
			"promptTokensDetails":[{"modality":"TEXT","tokenCount":8},{"modality":"IMAGE","tokenCount":2}],
			"candidatesTokensDetails":[{"modality":"TEXT","tokenCount":5}]},
		"responseId":"response-1"}`
	const second = "data: " + `{"response":{"candidates":[{"content":{"parts":[{"text":"end."}]}}],"usage_metadata":{"prompt_token_count":12,"candidates_token_count":2}}}` + "\n\n" +
		"data: " + `{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"candidatesTokenCount":3,"thoughtsTokenCount":1,"cachedContentTokenCount":0,"prompt_tokens_details":[{"modality":"TEXT","token_count":10}],"candidates_tokens_details":[{"modality":"TEXT","token_count":3}]}}}` + "\n\n" +
		"data: [DONE]\n\n"
	for _, streaming := range []bool{false, true} {
		name := "unary"
		if streaming {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			resp := aicodeResponseFixture("application/json", http.StatusOK, first)
			var tokens []string
			if err := completeAICodeResponse(t.Context(), resp, streaming, func(_ context.Context, token string) (*http.Response, error) {
				tokens = append(tokens, token)
				return aicodeResponseFixture("text/event-stream", http.StatusOK, second), nil
			}, nil); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(tokens, []string{"token-1"}) {
				t.Fatalf("continuation tokens = %q", tokens)
			}
			var payloads [][]byte
			if streaming {
				for event := range bytes.SplitSeq(body, []byte("\n\n")) {
					if payload := antigravityEventPayload(event); len(payload) > 0 {
						payloads = append(payloads, payload)
					}
				}
			} else {
				payloads = [][]byte{body}
			}
			var text string
			for _, payload := range payloads {
				candidate := gjson.GetBytes(payload, "response.candidates.0")
				if candidate.Get("continuationToken").Exists() || candidate.Get("finishReason").Str == "CONTINUATION" {
					t.Fatalf("intermediate continuation escaped: %s", body)
				}
				for _, part := range candidate.Get("content.parts").Array() {
					text += part.Get("text").Str
				}
			}
			if text != "Start end." || len(payloads) == 0 {
				t.Fatalf("continued content = %q, body=%s", text, body)
			}
			last := gjson.ParseBytes(payloads[len(payloads)-1])
			if got := last.Get("response.candidates.0.finishReason").Str; got != "STOP" {
				t.Fatalf("finish reason = %q. Body: %s", got, body)
			}
			for field, want := range map[string]int64{
				"promptTokenCount": 12, "cachedContentTokenCount": 0,
				"candidatesTokenCount": 8, "thoughtsTokenCount": 5, "totalTokenCount": 25,
				`promptTokensDetails.#(modality=="TEXT").tokenCount`:     10,
				`promptTokensDetails.#(modality=="IMAGE").tokenCount`:    2,
				`candidatesTokensDetails.#(modality=="TEXT").tokenCount`: 8,
			} {
				if got := last.Get("response.usageMetadata." + field); !got.Exists() || got.Int() != want {
					t.Errorf("usage %s = %s, want %d. Body: %s", field, got.Raw, want, body)
				}
			}
		})
	}
}

func TestAICodeResponseRejectsMultiCandidateContinuation(t *testing.T) {
	const first = `{"candidates":[{"index":0,"content":{"parts":[{"text":"first"}]}},` +
		`{"index":1,"content":{"parts":[{"text":"second"}]},"finish_reason":"CONTINUATION","continuation_token":"private-token"}]}`
	t.Run("unary rejects a continuation token on the second candidate", func(t *testing.T) {
		resp := aicodeResponseFixture("application/json", http.StatusOK, first)
		defer func() { _ = resp.Body.Close() }()
		err := completeAICodeResponse(t.Context(), resp, false, func(context.Context, string) (*http.Response, error) {
			t.Fatal("attempted an ambiguous continuation")
			return nil, nil
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "multiple candidates") || strings.Contains(err.Error(), "private-token") {
			t.Fatalf("unexpected continuation result: %v", err)
		}
	})
	t.Run("stream checks candidate identity across frames", func(t *testing.T) {
		const first = "data: " + `{"candidates":[{"index":0,"content":{"parts":[{"text":"already visible"}]},"continuationToken":"private-token-old","continuationToken":"private-token","continuation_token":"private-token-alias"}]}` + "\n\n"
		const second = "data: " + `{"candidates":[{"index":1,"content":{"parts":[{"text":"second"}]},"finishReason":"STOP"}]}` + "\n\n"
		resp := aicodeResponseFixture("text/event-stream", http.StatusOK, first+second)
		defer func() { _ = resp.Body.Close() }()
		if err := completeAICodeResponse(t.Context(), resp, true, func(context.Context, string) (*http.Response, error) {
			return nil, errors.New("unexpected continuation request")
		}, nil); err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		if err == nil || !strings.Contains(err.Error(), "multiple candidates") {
			t.Fatalf("unexpected continuation result: %v", err)
		}
		event := gjson.ParseBytes(antigravityEventPayload(body))
		if event.Get("response.candidates.0.content.parts.0.text").Str != "already visible" ||
			event.Get("response.candidates.0.continuationToken").Exists() ||
			bytes.Contains(body, []byte("private-token")) {
			t.Fatalf("invalid streamed output before continuation error: %s", body)
		}
	})
}

func TestAICodeResponsePreservesOrdinaryMultiCandidateCompletion(t *testing.T) {
	const first = "data: " + `{"candidates":[{"content":{"parts":[{"text":"first"}]}},{"content":{"parts":[{"text":"second"}]}}]}` + "\n\n"
	const second = "data: " + `{"candidates":[{"finishReason":"STOP"},{"finishReason":"STOP"}]}` + "\n\n"
	resp := aicodeResponseFixture("text/event-stream", http.StatusOK, first+second)
	defer func() { _ = resp.Body.Close() }()
	if err := completeAICodeResponse(t.Context(), resp, false, nil, nil); err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	candidates := gjson.GetBytes(body, "response.candidates").Array()
	if len(candidates) != 2 {
		t.Fatalf("expected two candidates: %s", body)
	}
	for i, text := range []string{"first", "second"} {
		if candidates[i].Get("content.parts.0.text").Str != text || candidates[i].Get("finishReason").Str != "STOP" {
			t.Fatalf("candidate %d lost its content or finish: %s", i, body)
		}
	}
}

func TestAICodeResponsePreservesHTTPFailuresAndMapsInBandErrors(t *testing.T) {
	t.Run("initial HTTP error stays intact", func(t *testing.T) {
		resp := aicodeResponseFixture("application/json", http.StatusTooManyRequests, "upstream quota")
		original := resp.Body
		if err := completeAICodeResponse(t.Context(), resp, true, nil, nil); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusTooManyRequests || resp.Body != original || resp.Header.Get("Content-Length") != "200" {
			t.Fatalf("HTTP error response was changed: %#v", resp)
		}
	})
	t.Run("RPC error maps to HTTP code in original envelope", func(t *testing.T) {
		resp := aicodeResponseFixture("application/json", http.StatusOK,
			`[{"response":{}},{"response":{"error":{"code":8,"message":"quota","details":[{"reason":"QUOTA_EXHAUSTED"}]}}}]`)
		if err := completeAICodeResponse(t.Context(), resp, false, nil, nil); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		root := gjson.ParseBytes(body)
		if resp.StatusCode != http.StatusOK || root.Get("error.code").Int() != 429 ||
			root.Get("error.status").Str != "RESOURCE_EXHAUSTED" ||
			root.Get("error.details.0.reason").Str != "QUOTA_EXHAUSTED" {
			t.Fatalf("unexpected normalized error: %s", body)
		}
	})
}

/**
 * @brief 验证末帧占位结束原因不会覆盖已收到的真实终态。
 * @param t 测试上下文。
 */
func TestAICodeResponseKeepsTerminalFinishReasonInUnaryAggregation(t *testing.T) {
	resp := aicodeResponseFixture("text/event-stream", http.StatusOK,
		"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"complete\"}]},\"finishReason\":\"STOP\"}]}\n\n"+
			"data: {\"candidates\":[{\"content\":{\"role\":null},\"finish_reason\":0}],\"usage_metadata\":{\"candidates_token_count\":8}}\n\n")
	if err := completeAICodeResponse(t.Context(), resp, false, nil, nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	candidate := gjson.GetBytes(body, "response.candidates.0")
	if candidate.Get("finishReason").Str != "STOP" || candidate.Get("content.role").Str != "model" ||
		candidate.Get("content.parts.0.text").Str != "complete" || gjson.GetBytes(body, "response.usageMetadata.candidatesTokenCount").Int() != 8 {
		t.Fatalf("unexpected merged response: %s", body)
	}
}

func TestAICodeResponseRejectsTruncatedContinuation(t *testing.T) {
	for name, nextBody := range map[string]string{
		"no token": "",
		"no finish": "data: " + `{"response":{"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}}` + "\n\n" +
			"data: [DONE]\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			initial := `{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"token"}]}`
			if nextBody == "" {
				initial = `{"candidates":[{"finishReason":"CONTINUATION"}]}`
			}
			resp := aicodeResponseFixture("application/json", http.StatusOK, initial)
			defer func() { _ = resp.Body.Close() }()
			err := completeAICodeResponse(t.Context(), resp, false, func(_ context.Context, _ string) (*http.Response, error) {
				if nextBody == "" {
					t.Fatal("attempted continuation without a token")
				}
				return aicodeResponseFixture("text/event-stream", http.StatusOK, nextBody), nil
			}, nil)
			if nextBody == "" {
				if err == nil || !strings.Contains(err.Error(), "without continuationToken") {
					t.Fatalf("unexpected missing token result: %v", err)
				}
			} else if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("unexpected truncated continuation result: %v", err)
			}
		})
	}
}

func TestAICodeResponseCloseCancelsContinuation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	resp := aicodeResponseFixture("application/json", http.StatusOK,
		`{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"token"}]}`)
	started := make(chan struct{})
	canceled := make(chan error, 1)
	if err := completeAICodeResponse(ctx, resp, true, func(legCtx context.Context, _ string) (*http.Response, error) {
		close(started)
		<-legCtx.Done()
		err := context.Cause(legCtx)
		canceled <- err
		return nil, err
	}, nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := resp.Body.Read(make([]byte, 4096)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("continuation did not start")
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-canceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("continuation context: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("closing the stream did not cancel continuation")
	}
}
