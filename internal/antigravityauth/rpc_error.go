package antigravityauth

import (
	"iter"
	"strings"

	"github.com/tidwall/gjson"
)

/**
 * @brief 枚举 Antigravity 返回的 Google RPC 错误对象。
 * @param body HTTP 正文或单个 SSE 事件的 JSON 数据。
 * @return 按原始顺序访问普通、response 嵌套、扁平及数组信封中的错误。
 * @details 扁平信封必须携带 details 数组，避免将正常生成对象的 status 当作错误。
 */
func RPCErrorObjects(body []byte) iter.Seq[gjson.Result] {
	return func(yield func(gjson.Result) bool) {
		if !gjson.ValidBytes(body) {
			return
		}
		root := gjson.ParseBytes(body)
		items := []gjson.Result{root}
		if root.IsArray() {
			items = root.Array()
		}
		for _, item := range items {
			for _, path := range [...]string{"error", "response.error"} {
				if failure := item.Get(path); failure.IsObject() && !yield(failure) {
					return
				}
			}
			if item.Get("details").IsArray() && !yield(item) {
				return
			}
		}
	}
}

/**
 * @brief 将已确认的 Google RPC 错误转换为 HTTP 业务状态。
 * @param code 上游提供的 HTTP 或 gRPC 整数错误码。
 * @param status gRPC 错误状态名称。
 * @return HTTP 等价状态，无法识别时为 502。
 */
func RPCErrorHTTPStatus(code int, status string) int {
	if code >= 400 && code <= 599 || code >= 1 && code <= 16 {
		return googleRPCErrorStatus(code, "")
	}
	return googleRPCErrorStatus(0, strings.ToUpper(strings.TrimSpace(status)))
}

/**
 * @brief 识别应停用当前 Antigravity 账号的服务条款拒绝原因。
 * @param reason Google ErrorInfo 原因。
 * @return 原因明确指向服务条款违规时为 true。
 */
func IsTOSViolationReason(reason string) bool {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "TOS_VIOLATION", "TOS_VIOLATION_CONTACT_SUPPORT", "WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT":
		return true
	default:
		return false
	}
}
