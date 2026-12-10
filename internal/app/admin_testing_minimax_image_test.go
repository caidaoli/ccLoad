package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"ccLoad/internal/model"

	"github.com/gin-gonic/gin"
)

func TestMiniMaxImageEndpoint(t *testing.T) {
	for _, entry := range []model.ChannelURL{
		{URL: "https://api.minimax.io/v1", Exact: true},
		{URL: "https://example.test/v1/image_generation", Exact: true},
		{URL: "https://api.minimax.io/v1/image_generation", Protocols: []string{"other"}},
		{URL: "https://api.minimax.io/chat"},
	} {
		if endpoint := miniMaxImageEndpoint(entry); endpoint != "" {
			t.Errorf("unexpected endpoint %q for %+v", endpoint, entry)
		}
	}
	for _, entry := range []model.ChannelURL{
		{URL: "https://api.minimaxi.com"},
		{URL: "https://api.minimaxi.com/v1/"},
		{URL: "https://api.minimaxi.com/v1/image_generation", Exact: true},
	} {
		if endpoint := miniMaxImageEndpoint(entry); endpoint != "https://api.minimaxi.com/v1/image_generation" {
			t.Errorf("incorrect endpoint %q for %+v", endpoint, entry)
		}
	}
}

func TestHandleChannelImageGeneration_MiniMax(t *testing.T) {
	srv := newInMemoryServer(t)
	cfg, err := srv.store.CreateConfig(context.Background(), &model.Config{
		Name: "image generation", Enabled: true, Priority: 1,
		URLs:         model.ChannelURLs{{URL: "https://unrelated.test"}, {URL: "https://api.minimax.io/v1"}},
		ModelEntries: []model.ModelEntry{{Model: "image-alias", RedirectModel: "image-01"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateAPIKeysBatch(context.Background(), []*model.APIKey{{ChannelID: cfg.ID, APIKey: "image-test"}}); err != nil {
		t.Fatal(err)
	}
	srv.client = &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.String() != "https://api.minimax.io/v1/image_generation" || req.Header.Get("Authorization") != "Bearer image-test" {
			t.Fatalf("unexpected upstream request to %s", req.URL)
		}
		var payload map[string]string
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if len(payload) != 3 || payload["model"] != "image-01" || payload["prompt"] != "A cat" || payload["response_format"] != "url" {
			t.Fatalf("unexpected payload: %v", payload)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"base_resp":{"status_code":0},"data":{"image_urls":["https://example.test/cat.png"]}}`)),
		}, nil
	})}
	req := newJSONRequest(t, http.MethodPost, fmt.Sprintf("/admin/channels/%d/images/generations", cfg.ID), map[string]any{
		"generation_api": imageGenerationAPIMiniMax,
		"model":          "image-alias",
		"prompt":         "A cat",
	})
	c, w := newTestContext(t, req)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(cfg.ID)}}
	srv.HandleChannelImageGeneration(c)
	response := mustParseAPIResponse[map[string]any](t, w.Body.Bytes())
	if w.Code != http.StatusOK || response.Data["success"] != true {
		t.Fatalf("unexpected result: %s", w.Body.String())
	}
	images := response.Data["images"].([]any)
	if len(images) != 1 || images[0].(map[string]any)["url"] != "https://example.test/cat.png" {
		t.Fatalf("unexpected images: %v", images)
	}
}

func TestMiniMaxImageError(t *testing.T) {
	result := map[string]any{}
	parseMiniMaxImageResponse(result, &http.Response{StatusCode: 200}, []byte(`{"base_resp":{"status_code":1001,"status_msg":"generation failed"},"data":{"image_urls":["unused"]}}`))
	if result["error"] != "generation failed" || result["images"] != nil {
		t.Fatalf("unexpected result: %v", result)
	}
}
