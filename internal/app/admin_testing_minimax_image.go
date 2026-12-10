package app

import (
	"net/http"
	"strings"

	"ccLoad/internal/model"

	"github.com/bytedance/sonic"
)

const miniMaxImagePath = "/v1/image_generation"

/**
 * @brief 从自动协议的区域地址解析 MiniMax 原生生图端点。
 * @param entry 渠道配置的上游地址。
 * @return 已确认的官方生图端点，其他地址返回空字符串。
 */
func miniMaxImageEndpoint(entry model.ChannelURL) string {
	if !entry.UsesAutomaticProtocolDetection() {
		return ""
	}
	raw := strings.TrimRight(entry.URL, "/")
	for _, base := range []string{"https://api.minimax.io", "https://api.minimax.cn", "https://api.minimaxi.com"} {
		endpoint := base + miniMaxImagePath
		if raw == endpoint || (!entry.Exact && (raw == base || raw == base+"/v1")) {
			return endpoint
		}
	}
	return ""
}

/**
 * @brief 将 MiniMax 图片与业务错误转换为渠道检测结果。
 * @param result 检测结果；软错误同时记录有效状态与上游 HTTP 状态。
 * @param resp 上游 HTTP 响应。
 * @param body 已限制大小的上游 JSON。
 */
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
	httpSuccess := resp.StatusCode >= 200 && resp.StatusCode < 300
	if payload.BaseResponse.Code != 0 || !httpSuccess {
		message := strings.TrimSpace(payload.BaseResponse.Message)
		if message == "" {
			message = "MiniMax image generation failed"
		}
		result["error"] = message
		var status int
		switch payload.BaseResponse.Code {
		case 1002:
			status = http.StatusTooManyRequests
		case 1004, 2049:
			status = http.StatusUnauthorized
		case 1008:
			status = http.StatusPaymentRequired
		case 1026, 2013:
			status = http.StatusBadRequest
		}
		if status != 0 && (httpSuccess || resp.StatusCode == status) {
			apiError := map[string]any{"code": payload.BaseResponse.Code, "message": message}
			if status == http.StatusBadRequest {
				apiError["type"] = "image_generation_user_error"
			}
			result["api_error"] = apiError
			if httpSuccess {
				result["status_code"] = status
				result["upstream_status_code"] = resp.StatusCode
			}
		}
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
	result["message"] = "图片生成成功"
	result["images"] = images
}
