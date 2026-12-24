package app

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	cliproxycommon "ccLoad/internal/protocol/cliproxy/common"
	"ccLoad/internal/vertexauth"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// vertexPublisherPathSuffix marks a channel URL that already points at a Vertex
// publisher endpoint: a service account project, an express API key, or a relay.
const vertexPublisherPathSuffix = "/publishers/google"

// isGeminiAPIURL identifies the Google Gemini API, whose signatures differ
// from Vertex. An arbitrary relay URL does not establish its backend dialect.
func isGeminiAPIURL(target *url.URL) bool {
	return target != nil && strings.EqualFold(target.Hostname(), "generativelanguage.googleapis.com")
}

// usesVertexWire identifies Gemini requests that need Vertex body adaptation.
// Exact URLs still need that adaptation; callers skip only their URL remapping.
func usesVertexWire(cfg *model.Config, upstreamProtocol protocol.Protocol, baseURL string) bool {
	if upstreamProtocol != protocol.Gemini {
		return false
	}
	if cfg.UsesVertexOAuth() {
		return true
	}
	parsed, err := url.Parse(strings.TrimSpace(model.StripExactUpstreamURLMarker(baseURL)))
	if err != nil {
		return false
	}
	path := strings.TrimRight(parsed.Path, "/")
	if strings.HasSuffix(path, vertexPublisherPathSuffix) {
		return true
	}
	if !model.HasExactUpstreamURLMarker(baseURL) {
		return false
	}
	// Exact API-key URLs can name the complete publisher model endpoint.
	// They still need Vertex body/signature policy even though no URL is built.
	_, modelAction, publisherModel := strings.Cut(path, vertexPublisherPathSuffix+"/models/")
	if !publisherModel || strings.Contains(modelAction, "/") {
		return false
	}
	modelName, action, hasAction := strings.CutLast(modelAction, ":")
	return hasAction && modelName != "" && (action == "generateContent" || action == "streamGenerateContent" || action == "countTokens")
}

/**
 * @brief 匹配明确指出 topP 固定范围的完整错误文本。
 */
var vertexTopPRange = regexp.MustCompile(`(?i)^(?:generation_?config\.)?top_?p must be (?:between 0(?:\.0+)? and 1(?:\.0+)?|in (?:the range |range )?\[0(?:\.0+)?, *1(?:\.0+)?\])\.?$`)

/**
 * @brief 确认 Vertex 400 响应明确指出客户端给定的非法 topP。
 * @param client 原始客户端协议。
 * @param original 应用渠道请求规则前的客户端正文。
 * @param body Vertex HTTP 错误正文或 SSE 错误事件 JSON。
 * @return 原始 topP 超出 0–1 且错误只指向该字段时返回 true。
 */
func isVertexTopPRangeError(client protocol.Protocol, original, body []byte) bool {
	var payload struct {
		Error struct {
			Code    int    `json:"code"`
			Status  string `json:"status"`
			Message string `json:"message"`
			Details []struct {
				Type       string `json:"@type"`
				Violations []struct {
					Field string `json:"field"`
				} `json:"fieldViolations"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil || payload.Error.Code != http.StatusBadRequest || payload.Error.Status != "INVALID_ARGUMENT" {
		return false
	}
	if len(payload.Error.Details) == 0 {
		return vertexTopPRange.MatchString(strings.TrimSpace(payload.Error.Message)) && vertexClientTopPOutOfRange(client, original)
	}
	hasTopPViolation := false
	for _, detail := range payload.Error.Details {
		if detail.Type == "type.googleapis.com/google.rpc.ErrorInfo" {
			continue
		}
		if detail.Type != "type.googleapis.com/google.rpc.BadRequest" || len(detail.Violations) == 0 {
			return false
		}
		for _, violation := range detail.Violations {
			switch violation.Field {
			case "generationConfig.topP", "generationConfig.top_p", "generation_config.topP", "generation_config.top_p":
			default:
				return false
			}
		}
		hasTopPViolation = true
	}
	return hasTopPViolation && vertexClientTopPOutOfRange(client, original)
}

/**
 * @brief 判断请求方显式声明的 topP 是否超出 Vertex 的 0–1 范围。
 * @param client 原始客户端协议。
 * @param body 应用渠道请求规则前的客户端正文。
 * @return 至少有一个数值且所有同义字段都超出范围时返回 true。
 */
func vertexClientTopPOutOfRange(client protocol.Protocol, body []byte) bool {
	if client != protocol.Gemini {
		var request struct {
			TopP *float64 `json:"top_p"`
		}
		return json.Unmarshal(body, &request) == nil && request.TopP != nil && (*request.TopP < 0 || *request.TopP > 1)
	}
	type generationConfig struct {
		TopPCamel *float64 `json:"topP"`
		TopPSnake *float64 `json:"top_p"`
	}
	var request struct {
		ConfigCamel generationConfig `json:"generationConfig"`
		ConfigSnake generationConfig `json:"generation_config"`
	}
	if json.Unmarshal(body, &request) != nil {
		return false
	}
	found := false
	for _, topP := range []*float64{request.ConfigCamel.TopPCamel, request.ConfigCamel.TopPSnake, request.ConfigSnake.TopPCamel, request.ConfigSnake.TopPSnake} {
		if topP == nil {
			continue
		}
		if *topP >= 0 && *topP <= 1 {
			return false
		}
		found = true
	}
	return found
}

/**
 * @brief 将 Gemini API 路径映射到 Vertex publisher 路径，并应用模型的区域要求。
 * @param baseURL 配置的 Vertex publisher 基址。
 * @param requestPath 含实际上游模型名的 Gemini API 路径。
 * @param rawQuery 调用方的查询参数。
 * @param defaultSSE 转换请求和渠道测试为 true，Vertex 流式请求未指定 alt 时使用 SSE。
 * @return Vertex 上游 URL。原生流式请求沿用调用方选择的响应格式。
 */
func buildVertexPublisherURL(baseURL, requestPath, rawQuery string, defaultSSE bool) string {
	path := requestPath
	for _, version := range []string{"/v1beta/", "/v1alpha/", "/v1/"} {
		if rest, ok := strings.CutPrefix(path, version+"models/"); ok {
			path = "/models/" + rest
			break
		}
	}
	if strings.EqualFold(extractModelFromPath(path), "gemini-nano-banana-3") {
		baseURL = vertexGlobalPublisherBaseURL(baseURL)
	}
	if defaultSSE && strings.HasSuffix(path, ":streamGenerateContent") {
		query, _ := url.ParseQuery(rawQuery)
		if query.Get("alt") == "" {
			query.Set("alt", "sse")
			rawQuery = query.Encode()
		}
	}
	return buildUpstreamURL(baseURL, path, rawQuery)
}

/**
 * @brief 将 Vertex publisher 基址切换到 Nano Banana 3 提供服务的全球区域。
 * @param baseURL Vertex publisher 基址，允许自定义中转主机和路径前缀。
 * @return 全球区域的基址，保留中转主机和路径前缀；无法解析时返回原值。
 */
func vertexGlobalPublisherBaseURL(baseURL string) string {
	base, err := url.Parse(baseURL)
	if err != nil {
		return baseURL
	}
	host := strings.ToLower(base.Hostname())
	repRegion, repHost := strings.CutPrefix(host, "aiplatform.")
	repRegion, repSuffix := strings.CutSuffix(repRegion, ".rep.googleapis.com")
	if host == "aiplatform.googleapis.com" || strings.HasSuffix(host, "-aiplatform.googleapis.com") ||
		strings.HasSuffix(host, ".aiplatform.googleapis.com") ||
		(repHost && repSuffix && repRegion != "" && !strings.Contains(repRegion, ".")) {
		base.Scheme = "https"
		base.Host = "aiplatform.googleapis.com"
	}
	segments := strings.Split(base.EscapedPath(), "/")
	for i := 0; i+3 < len(segments); i++ {
		if segments[i] == "projects" && segments[i+1] != "" && segments[i+2] == "locations" && segments[i+3] != "" {
			segments[i+3] = vertexauth.GlobalLocation
			base.RawPath = strings.Join(segments, "/")
			base.Path, _ = url.PathUnescape(base.RawPath)
			break
		}
	}
	return base.String()
}

// injectVertexAuthHeaders authenticates with the service account access token.
// A Gemini API key header must not reach Vertex next to it.
func injectVertexAuthHeaders(req *http.Request, accessToken string) {
	req.Header.Del("x-goog-api-key")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
}

/**
 * @brief 调整发往 Vertex 的 Gemini 请求正文。
 * @param body 已转换和应用渠道规则的正文。
 * @param client 原始客户端协议。
 * @return 补全 Content 角色，并移除 Chat 和 Responses 转换器附加的 Vertex 不支持的工具 ID。
 */
func prepareVertexRequestBody(body []byte, client protocol.Protocol) []byte {
	body = normalizeVertexContentRoles(body)
	if client == protocol.OpenAI || client == protocol.Codex {
		body = stripVertexOpenAIToolCallIDs(body)
	}
	return body
}

// normalizeVertexContentRoles fills a missing or invalid content role: the
// Gemini API defaults it to user, Vertex rejects it ("Please use a valid role:
// user, model."). Same rule as CLIProxyAPI ConvertGeminiRequestToGemini: a
// functionResponse turn is user, any other turn alternates starting from user.
func normalizeVertexContentRoles(body []byte) []byte {
	contents := parseJSONBytesNoCopy(body).Get("contents")
	if !contents.IsArray() {
		return body
	}
	type roleFix struct{ path, role string }
	var fixes []roleFix
	previous := ""
	contents.ForEach(func(index, content gjson.Result) bool {
		role := content.Get("role").String()
		if role != "user" && role != "model" {
			role = "user"
			if previous == "user" && !cliproxycommon.ContentHasGeminiFunctionResponse([]byte(content.Raw)) {
				role = "model"
			}
			fixes = append(fixes, roleFix{path: "contents." + index.String() + ".role", role: role})
		}
		previous = role
		return true
	})
	for _, fix := range fixes {
		if updated, err := sjson.SetBytes(body, fix.path, fix.role); err == nil {
			body = updated
		}
	}
	return body
}

/**
 * @brief 移除 Vertex 拒绝的 OpenAI 工具调用和结果 ID。
 * @param body Gemini 请求正文。
 * @return 移除 functionCall.id 和 functionResponse.id 后的正文。
 */
func stripVertexOpenAIToolCallIDs(body []byte) []byte {
	contents := parseJSONBytesNoCopy(body).Get("contents")
	if !contents.IsArray() {
		return body
	}
	var paths []string
	contents.ForEach(func(contentIndex, content gjson.Result) bool {
		content.Get("parts").ForEach(func(partIndex, part gjson.Result) bool {
			for _, field := range []string{"functionCall", "functionResponse"} {
				if part.Get(field + ".id").Exists() {
					paths = append(paths, "contents."+contentIndex.String()+".parts."+partIndex.String()+"."+field+".id")
				}
			}
			return true
		})
		return true
	})
	for _, path := range paths {
		if updated, err := sjson.DeleteBytes(body, path); err == nil {
			body = updated
		}
	}
	return body
}
