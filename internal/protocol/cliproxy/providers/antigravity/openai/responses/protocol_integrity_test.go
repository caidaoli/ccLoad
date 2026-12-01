package responses

import (
	"errors"
	"testing"

	translatorcommon "ccLoad/internal/protocol/cliproxy/common"

	"github.com/MoeForge/moego/ojson"
)

func TestAntigravityResponsesJoinsUserTurnsAfterRemovingUnsignedThought(t *testing.T) {
	input := antigravityTurnPayload("", antigravityTurnHello,
		`{"type":"reasoning","summary":[{"type":"summary_text","text":"unsigned history"}]}`,
		antigravityTurnNext,
	)
	body, err := ConvertOpenAIResponsesRequestToAntigravity("claude-sonnet-4-6", input, false)
	if err != nil {
		t.Fatal(err)
	}
	turns := ojson.GetBytesNoCopy(body, "request.contents").Array()
	if len(turns) != 1 || turns[0].Get("parts.0.text").String() != "hello" || turns[0].Get("parts.1.text").String() != "next" {
		t.Fatalf("user replies were lost or split after discarding unsigned reasoning: %s", body)
	}
}

func TestAntigravityResponsesWebSearchRejectsGenericInlineMedia(t *testing.T) {
	input := antigravityTurnPayload(`"tools":[{"type":"web_search"}],`,
		antigravityUserTurn(antigravityTurnText, `{"type":"input_file","file_data":"data:application/octet-stream;base64,QUJD"}`),
	)
	_, err := ConvertOpenAIResponsesRequestToAntigravity("gemini-3-flash", input, false)
	var unsupported *translatorcommon.UnsupportedPartError
	if !errors.As(err, &unsupported) || unsupported.StatusCode() != 400 || !unsupported.IsRequestScoped() {
		t.Fatalf("expected request-scoped HTTP 400, got %v", err)
	}
}
