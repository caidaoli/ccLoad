package app

import (
	"net/http"
	"strings"

	"ccLoad/internal/model"

	"github.com/bytedance/sonic"
)

const miniMaxImagePath = "/v1/image_generation"

// Accept only configured regional endpoints. Other URLs in the same channel
// may use a different wire format, even when they accept the same API key.
func miniMaxImageEndpoint(entry model.ChannelURL) string {
	if !entry.UsesAutomaticProtocolDetection() {
		return ""
	}
	raw := strings.TrimRight(entry.URL, "/")
	for _, base := range []string{"https://api.minimax.io", "https://api.minimaxi.com"} {
		endpoint := base + miniMaxImagePath
		if raw == endpoint || (!entry.Exact && (raw == base || raw == base+"/v1")) {
			return endpoint
		}
	}
	return ""
}

func parseMiniMaxImageResponse(result map[string]any, resp *http.Response, body []byte) {
	var payload struct {
		Data struct {
			URLs []string `json:"image_urls"`
		} `json:"data"`
		BaseResponse struct {
			Code    int    `json:"status_code"`
			Message string `json:"status_msg"`
		} `json:"base_resp"`
	}
	if err := sonic.Unmarshal(body, &payload); err != nil {
		result["error"] = "Invalid MiniMax image response"
		return
	}
	if payload.BaseResponse.Code != 0 || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message := strings.TrimSpace(payload.BaseResponse.Message)
		if message == "" {
			message = "MiniMax image generation failed"
		}
		result["error"] = message
		return
	}
	var images []map[string]any
	for _, raw := range payload.Data.URLs {
		if value := strings.TrimSpace(raw); value != "" {
			images = append(images, map[string]any{"url": value})
		}
	}
	if len(images) == 0 {
		result["error"] = "MiniMax returned no image URLs"
		return
	}
	result["success"] = true
	result["images"] = images
}
