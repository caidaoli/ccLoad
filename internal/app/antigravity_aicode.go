package app

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/model"
	"ccLoad/internal/protocol"
	"ccLoad/internal/protocol/cliproxy/signature"
	"ccLoad/internal/traffic"
	"ccLoad/internal/util"

	"github.com/tidwall/gjson"
	"golang.org/x/net/http/httpguts"
)

/**
 * @brief 续传检查发现管理员已换账号或更换授权时的错误。
 */
var errAntigravityContinuationAccountChanged = errors.New("aicode: account changed during inference")

/**
 * @brief Canonical thinking level field in the flat AICode payload.
 */
const aicodeThinkingLevelPath = "generationConfig.thinkingConfig.thinkingLevel"

/**
 * @brief Determine if every configured inference endpoint uses a scoped AICode grant.
 * @param urls Effective channel URLs after the global provider override.
 * @return True only for a nonempty list of official AICode endpoints.
 */
func usesOnlyAICodeURLs(urls model.ChannelURLs) bool {
	if len(urls) == 0 {
		return false
	}
	for _, entry := range urls {
		if !antigravityauth.IsAICodeURL(model.StripExactUpstreamURLMarker(entry.RuntimeURL())) {
			return false
		}
	}
	return true
}

/**
 * @brief Prepare canonical fields shared by the AICode request and its response translators.
 * @param modelName Selected upstream model.
 * @param body Translated Gemini request, with or without the provider envelope.
 * @param source Original client request supplying explicit safety settings.
 * @param caller Client protocol.
 * @param business Whether correlation labels become HTTP headers on this endpoint.
 * @param contentType Outbound request content type used by channel rules.
 * @param rules Channel body rules targeting the canonical request envelope.
 * @return Canonical envelope with validated v1alpha request fields.
 * @return Error for a request that the v1alpha schema cannot represent.
 */
func prepareAICodeEnvelope(modelName string, body, source []byte, caller protocol.Protocol, business bool, contentType string, rules []model.CustomBodyRule) ([]byte, error) {
	request := gjson.ParseBytes(body)
	if nested := request.Get("request"); nested.IsObject() {
		request = nested
	}
	if !request.IsObject() {
		return nil, errors.New("aicode: expected a Gemini request object")
	}
	out := setJSONRaw([]byte(`{"request":{}}`), "request", request.Raw)
	out = setJSONValue(out, "model", modelName)
	out = deleteJSONPath(out, "request.safetySettings")
	out = deleteJSONPath(out, "request.safety_settings")
	// The provider adapters inject legacy safety defaults even without a client setting.
	if caller == protocol.Gemini {
		settings := gjson.GetBytes(source, "safetySettings")
		if settings.Type == gjson.Null {
			settings = gjson.GetBytes(source, "safety_settings")
		}
		if settings.Type != gjson.Null {
			out = setJSONRaw(out, "request.safetySettings", settings.Raw)
		}
	}

	var err error
	out, err = canonicalizeAICodeRequestFields(out)
	if err != nil {
		return nil, err
	}
	out, err = normalizeAICodeRequestEnums(out, true)
	if err != nil {
		return nil, err
	}
	out = fillAntigravityClaudeToolIDs(modelName, out)
	if len(rules) > 0 {
		out = applyBodyRules(contentType, out, rules)
		out, err = canonicalizeAICodeRequestFields(out)
		if err != nil {
			return nil, err
		}
		out, err = normalizeAICodeRequestEnums(out, false)
		if err != nil {
			return nil, err
		}
	}
	if err := validateAICodeLabels(gjson.GetBytes(out, "request.labels"), business); err != nil {
		return nil, err
	}

	for i, content := range gjson.GetBytes(out, "request.contents").Array() {
		for j, part := range content.Get("parts").Array() {
			for _, key := range []string{"thoughtSignature", "thought_signature"} {
				if signature.IsGeminiThoughtSignatureBypass(part.Get(key).String()) {
					out = deleteJSONPath(out, fmt.Sprintf("request.contents.%d.parts.%d.%s", i, j, key))
				}
			}
		}
	}
	// Only fields of GenerateContentRequest cross the v1alpha boundary.
	canonical := setJSONValue([]byte(`{"request":{}}`), "model", modelName)
	for _, field := range [...]string{"contents", "tools", "labels", "systemInstruction", "toolConfig", "generationConfig", "sessionId", "safetySettings"} {
		if value := gjson.GetBytes(out, "request."+field); value.Type != gjson.Null {
			canonical = setJSONRaw(canonical, "request."+field, value.Raw)
		}
	}
	return canonical, nil
}

/**
 * @brief Validate labels as ProtoJSON strings and business correlation labels as HTTP header values.
 * @param labels Optional request label map.
 * @param business Whether the endpoint emits correlation headers.
 * @return Error for invalid label types or correlation values.
 */
func validateAICodeLabels(labels gjson.Result, business bool) error {
	if labels.Type == gjson.Null {
		return nil
	}
	if !labels.IsObject() {
		return errors.New("aicode: labels must be a map of strings")
	}
	var err error
	labels.ForEach(func(key, value gjson.Result) bool {
		if value.Type != gjson.String {
			err = errors.New("aicode: labels must be a map of strings")
			return false
		}
		if business {
			switch key.Str {
			case "prompt_id", "request_id", "trajectory_id":
				if !httpguts.ValidHeaderFieldValue(value.Str) {
					err = errors.New("aicode: invalid correlation label")
					return false
				}
			}
		}
		return true
	})
	return err
}

/**
 * @brief Consolidate supported AICode aliases before BodyRules and validate any rule-supplied configuration.
 * @param body Canonical request envelope.
 * @return Envelope with camelCase request fields and combined non-conflicting configuration.
 * @return Error when a configuration container cannot be represented as a ProtoJSON object.
 */
func canonicalizeAICodeRequestFields(body []byte) ([]byte, error) {
	if !gjson.GetBytes(body, "request").IsObject() {
		return nil, errors.New("aicode: expected a Gemini request object")
	}
	body = canonicalizeAICodeAliases(body, "request.", [][2]string{
		{"systemInstruction", "system_instruction"}, {"sessionId", "session_id"}, {"safetySettings", "safety_settings"},
	})
	for _, cfg := range []struct {
		keys, nested [2]string
		fields       [][2]string
		nestedFields [][2]string
	}{
		{
			keys:   [2]string{"generationConfig", "generation_config"},
			nested: [2]string{"thinkingConfig", "thinking_config"},
			fields: [][2]string{
				{"topP", "top_p"}, {"topK", "top_k"}, {"maxOutputTokens", "max_output_tokens"},
				{"candidateCount", "candidate_count"}, {"stopSequences", "stop_sequences"},
				{"responseMimeType", "response_mime_type"}, {"responseSchema", "response_schema"},
				{"responseJsonSchema", "response_json_schema"}, {"presencePenalty", "presence_penalty"},
				{"frequencyPenalty", "frequency_penalty"}, {"responseLogprobs", "response_logprobs"},
				{"responseModalities", "response_modalities"}, {"mediaResolution", "media_resolution"},
			},
			nestedFields: [][2]string{
				{"thinkingLevel", "thinking_level"}, {"thinkingBudget", "thinking_budget"}, {"includeThoughts", "include_thoughts"},
			},
		},
		{
			keys:         [2]string{"toolConfig", "tool_config"},
			nested:       [2]string{"functionCallingConfig", "function_calling_config"},
			nestedFields: [][2]string{{"allowedFunctionNames", "allowed_function_names"}},
		},
	} {
		var merged, mergedNested []byte
		for _, key := range cfg.keys {
			part := gjson.GetBytes(body, "request."+key)
			if part.Type == gjson.Null {
				continue
			}
			if !part.IsObject() {
				return nil, fmt.Errorf("aicode: %s must be an object", key)
			}
			merged = mergeAntigravityProtoObject(merged, gjson.ParseBytes(canonicalizeAICodeAliases([]byte(part.Raw), "", cfg.fields)), cfg.nested[0])
			for _, nested := range cfg.nested {
				child := part.Get(nested)
				if child.Type == gjson.Null {
					continue
				}
				if !child.IsObject() {
					return nil, fmt.Errorf("aicode: %s.%s must be an object", key, nested)
				}
				rawChild := []byte(child.Raw)
				if nested == "thinkingConfig" || nested == "thinking_config" {
					for _, name := range [...]string{"thinkingLevel", "thinking_level"} {
						if level := child.Get(name); level.Type == gjson.String && strings.TrimSpace(level.Str) == "" {
							rawChild = deleteJSONPath(rawChild, name)
						}
					}
				}
				mergedNested = mergeAntigravityProtoObject(mergedNested, gjson.ParseBytes(canonicalizeAICodeAliases(rawChild, "", cfg.nestedFields)))
			}
		}
		if merged != nil {
			if mergedNested != nil {
				merged = setJSONRaw(merged, cfg.nested[0], string(mergedNested))
			}
			body = setJSONRaw(body, "request."+cfg.keys[0], string(merged))
		}
		body = deleteJSONPath(body, "request."+cfg.keys[1])
	}
	return body, nil
}

/**
 * @brief Select the populated field when a supported alias is present.
 * @param body JSON object containing the fields.
 * @param prefix Common path prefix.
 * @param fields Canonical and alternate names.
 * @return Object using canonical paths.
 */
func canonicalizeAICodeAliases(body []byte, prefix string, fields [][2]string) []byte {
	for _, field := range fields {
		canonical, alt := prefix+field[0], prefix+field[1]
		if alias := gjson.GetBytes(body, alt); alias.Exists() {
			if alias.Type != gjson.Null && gjson.GetBytes(body, canonical).Type == gjson.Null {
				body = setJSONRaw(body, canonical, alias.Raw)
			}
			body = deleteJSONPath(body, alt)
		}
	}
	return body
}

/**
 * @brief Convert client enum numbers and enforce the AICode thinking oneof.
 * @param body Canonical Antigravity request.
 * @param beforeRules True for client numbers in the Gemini enum dialect and source-level thinking preference.
 * @return Request with v1alpha-compatible enums.
 * @return Error for an unsupported field or a conflict introduced by BodyRules.
 */
func normalizeAICodeRequestEnums(body []byte, beforeRules bool) ([]byte, error) {
	const levelPath = "request." + aicodeThinkingLevelPath
	const budgetPath = "request.generationConfig.thinkingConfig.thinkingBudget"
	const modePath = "request.toolConfig.functionCallingConfig.mode"
	levels := []string{"THINKING_LEVEL_UNSPECIFIED", "LOW", "MEDIUM", "HIGH", "MINIMAL"}
	modes := []string{"MODE_UNSPECIFIED", "AUTO", "ANY", "NONE"}

	var err error
	body, err = normalizeAICodeEnum(body, levelPath, levels)
	if err != nil {
		return nil, err
	}
	body, err = normalizeAICodeEnum(body, modePath, modes)
	if err != nil {
		return nil, err
	}
	level := gjson.GetBytes(body, levelPath)
	switch aicodeEnumName(level, levels) {
	case "THINKING_LEVEL_UNSPECIFIED":
		body = deleteJSONPath(body, levelPath)
	case "":
	default:
		if beforeRules {
			body = deleteJSONPath(body, budgetPath)
		} else if gjson.GetBytes(body, budgetPath).Type != gjson.Null {
			return nil, errors.New("aicode: thinkingLevel and thinkingBudget are mutually exclusive")
		}
	}

	if settings := gjson.GetBytes(body, "request.safetySettings"); settings.Type != gjson.Null {
		if !settings.IsArray() {
			return nil, errors.New("aicode: safetySettings must be an array")
		}
		categories := []string{"HARM_CATEGORY_UNSPECIFIED", "HARM_CATEGORY_HATE_SPEECH", "HARM_CATEGORY_DANGEROUS_CONTENT", "HARM_CATEGORY_HARASSMENT", "HARM_CATEGORY_SEXUALLY_EXPLICIT"}
		if !beforeRules {
			categories = []string{"HARM_CATEGORY_UNSPECIFIED", "", "", "", "", "", "", "HARM_CATEGORY_HARASSMENT", "HARM_CATEGORY_HATE_SPEECH", "HARM_CATEGORY_SEXUALLY_EXPLICIT", "HARM_CATEGORY_DANGEROUS_CONTENT"}
		}
		for i, setting := range settings.Array() {
			prefix := fmt.Sprintf("request.safetySettings.%d.", i)
			if !setting.IsObject() {
				return nil, fmt.Errorf("aicode: safetySettings[%d] must be an object", i)
			}
			for _, field := range []struct {
				key   string
				names []string
			}{
				{"category", categories},
				{"threshold", []string{"HARM_BLOCK_THRESHOLD_UNSPECIFIED", "BLOCK_LOW_AND_ABOVE", "BLOCK_MEDIUM_AND_ABOVE", "BLOCK_ONLY_HIGH", "BLOCK_NONE", "OFF"}},
				{"method", []string{"HARM_BLOCK_METHOD_UNSPECIFIED", "SEVERITY", "PROBABILITY"}},
			} {
				body, err = normalizeAICodeEnum(body, prefix+field.key, field.names)
				if err != nil {
					return nil, err
				}
			}
		}
	}
	return body, nil
}

/**
 * @brief Validate an optional ProtoJSON enum and write its dialect-independent symbolic name.
 * @param body Canonical request.
 * @param path Optional field to validate.
 * @param names Symbolic names indexed by the input enum code.
 * @return Updated body, or nil for an unsupported value.
 * @return Error for a value outside the target schema.
 */
func normalizeAICodeEnum(body []byte, path string, names []string) ([]byte, error) {
	v := gjson.GetBytes(body, path)
	if v.Type == gjson.Null {
		return body, nil
	}
	name := aicodeEnumName(v, names)
	if name == "" {
		return nil, fmt.Errorf("unsupported AICode enum at %s", path)
	}
	if v.Type != gjson.String || v.Str != name {
		body = setJSONValue(body, path, name)
	}
	return body, nil
}

/**
 * @brief Resolve a symbolic, integer, or quoted integer enum without rounding fractional codes.
 * @param value Enum value as received.
 * @param names Symbolic names indexed by numeric code.
 * @return Canonical name or an empty string for an unknown code or type.
 */
func aicodeEnumName(value gjson.Result, names []string) string {
	var code int64 = -1
	switch value.Type {
	case gjson.String:
		name := strings.ToUpper(strings.TrimSpace(value.Str))
		if name != "" && slices.Contains(names, name) {
			return name
		}
		if n, err := strconv.ParseInt(name, 10, 64); err == nil {
			code = n
		}
	case gjson.Number:
		if n, exact := jsonIntegerValue(value); exact {
			code = n
		} else {
			code = aicodeSmallDecimalEnumCode(value.Raw)
		}
	}
	if code >= 0 && code < int64(len(names)) {
		return names[code]
	}
	return ""
}

/**
 * @brief Read an exact decimal or exponent form of a nonnegative enum code up to two digits.
 * @param raw Valid JSON numeric literal.
 * @return Integer enum code, or -1 if the value is fractional or out of range.
 */
func aicodeSmallDecimalEnumCode(raw string) int64 {
	negative := strings.HasPrefix(raw, "-")
	raw = strings.TrimPrefix(raw, "-")
	mantissa, exponent := raw, 0
	if split := strings.IndexAny(raw, "eE"); split >= 0 {
		var err error
		exponent, err = strconv.Atoi(raw[split+1:])
		if err != nil {
			return -1
		}
		mantissa = raw[:split]
	}
	whole, frac, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+frac, "0")
	if digits == "" {
		return 0
	}
	significant := strings.TrimRight(digits, "0")
	if negative || len(significant) > 2 {
		return -1
	}
	if exponent == len(frac)-(len(digits)-len(significant)) {
		code, _ := strconv.ParseInt(significant, 10, 64)
		return code
	}
	if len(significant) == 1 && exponent == len(frac)-(len(digits)-len(significant))+1 {
		return int64(significant[0]-'0') * 10
	}
	return -1
}

/**
 * @brief Send an admitted v1alpha inference request and bind continuation to its original credential.
 * @param cfg Channel credential snapshot and per-channel HTTP settings.
 * @param req Canonical request targeting the selected trusted v1alpha endpoint.
 * @return Normalized provider response. The caller owns its body.
 * @return A grant, catalog, framing, transport or continuation failure.
 * @note Consumes req.Body and charges each continuation POST to the channel RPM limit.
 */
func (s *Server) sendAICodeRequest(cfg *model.Config, req *http.Request) (*http.Response, error) {
	raw, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}
	cred, err := antigravityauth.ParseCredential([]byte(cfg.OAuthCredential))
	if err != nil {
		return nil, err
	}
	base := req.URL.Scheme + "://" + req.URL.Host
	service := *s.antigravityService
	client := *s.getClientForChannel(cfg)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	service.Client = &client
	catalog, token, err := service.FetchAICodeCatalog(req.Context(), base, cred)
	if err != nil {
		return aicodeDiscoveryError(req, err)
	}
	requestedModel := gjson.GetBytes(raw, "model").String()
	flat := []byte(gjson.GetBytes(raw, "request").Raw)
	level := gjson.GetBytes(flat, aicodeThinkingLevelPath).Str
	name, variant := catalog.ResolveModel(requestedModel, level)
	if name == "" {
		return aicodeHTTPFailure(req, http.StatusNotFound, fmt.Sprintf("aicode: model %q is absent from the account catalog", requestedModel), time.Time{}), nil
	}
	if level != "" && variant != "" && variant != "tiered" {
		if variant == "xhigh" || variant == "max" {
			// The model ID selects this effort. The v1alpha enum has no equivalent.
			flat = deleteJSONPath(flat, aicodeThinkingLevelPath)
		} else {
			flat = setJSONValue(flat, aicodeThinkingLevelPath, strings.ToUpper(variant))
		}
	}
	exp := catalog.Experiences[strings.ToLower(name)]
	if exp != "" {
		flat = setJSONValue(flat, "aicode.experience", exp)
	} else {
		flat = setJSONValue(flat, "model", name)
	}
	if cfg.AntigravityCredits {
		if exp == "" {
			return nil, errAntigravityCreditsUnavailable
		}
		flat = setJSONRaw(flat, "aicode.enabledCredits", `["GOOGLE_ONE_AI"]`)
	}
	if catalog.UserTier != "" {
		flat = setJSONValue(flat, "entitlement.userTier", catalog.UserTier)
	}
	header := req.Header.Clone()
	header.Del("X-Goog-User-Project")
	header.Set("X-Goog-Api-Client", antigravityauth.AICodeGoogAPIClientHeader())
	header.Set("Authorization", "Bearer "+token.AccessToken)
	header.Set("Content-Type", "application/json")
	if antigravityauth.IsBusinessAICodeURL(base) {
		flat = deleteJSONPath(flat, "sessionId")
		flat = setJSONValue(flat, "parent", "projects/"+cred.QuotaProject)
		if cred.AuthMode == antigravityauth.AICodeAuthModeBusinessLicensedEnterprise {
			header.Set("X-Goog-User-Project", cred.QuotaProject)
		}
		if fields := gjson.GetBytes(flat, "labels"); fields.IsObject() {
			labels := make(map[string]string)
			fields.ForEach(func(key, value gjson.Result) bool {
				switch key.Str {
				case "prompt_id", "request_id", "trajectory_id":
					header.Set("X-Aicode-"+strings.ReplaceAll(key.Str, "_", "-"), value.Str)
				default:
					labels[key.Str] = strings.ToLower(value.Str)
				}
				return true
			})
			if len(labels) == 0 {
				flat = deleteJSONPath(flat, "labels")
			} else {
				flat = setJSONValue(flat, "labels", labels)
			}
		}
	}
	out := cloneRequestWithBody(req, flat)
	out.Header = header
	if plan, _ := req.Context().Value(channelTestWireContextKey{}).(*channelTestRequestPlan); plan != nil {
		plan.captureWireRequest(out, header, flat)
	}
	do := func(r *http.Request) (*http.Response, error) {
		// 推理发送点（首发、续写、重试）挂尝试句柄；目录与授权请求不挂，不计量。
		if attempt := traffic.RequestFrom(r.Context()).Attempt(); attempt != nil {
			r = r.WithContext(traffic.WithAttempt(r.Context(), attempt))
		}
		res, err := client.Do(r)
		if err != nil {
			return nil, err
		}
		if err := decodeAnthropicResponse(res); err != nil {
			return nil, err
		}
		res.Request = r
		return res, nil
	}
	resp, err := do(out)
	if err != nil {
		return nil, err
	}
	streaming := req.URL.Path == "/v1alpha:streamGenerateContent"
	boundRefreshToken := cred.RefreshToken
	currentAccount := func(ctx context.Context) (*model.Config, error) {
		current, err := s.store.GetConfig(ctx, cfg.ID)
		if err != nil {
			return nil, err
		}
		if !current.UsesAntigravityOAuth() || gjson.Get(current.OAuthCredential, "refresh_token").Str != boundRefreshToken {
			return nil, errAntigravityContinuationAccountChanged
		}
		return current, nil
	}
	sendNext := func(r *http.Request) (*http.Response, error) {
		if rpm := s.reserveChannelRPM(cfg); !rpm.allowed {
			return nil, &channelRPMExceededError{retryAfter: rpm.retryAfter}
		}
		return do(r)
	}
	next := func(ctx context.Context, token string) (*http.Response, error) {
		// Only the server-returned continuation handle goes to Cloud Code, under
		// the same account that made the first call.
		current, err := currentAccount(ctx)
		if err != nil {
			return nil, err
		}
		cloudCredential, err := s.antigravityCredentials.credentialForContinuation(ctx, current, boundRefreshToken, "")
		if err != nil {
			return nil, err
		}
		boundRefreshToken = cloudCredential.RefreshToken
		body := prepareAICodeCloudContinuation(cfg, raw, name, cloudCredential.ProjectID, token)
		endpoint, err := antigravityUpstreamURL(antigravityauth.DefaultDailyAPIBaseURL, streaming)
		if err != nil {
			return nil, err
		}
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
		if err != nil {
			return nil, err
		}
		r = cloneRequestWithBody(r, body)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+cloudCredential.AccessToken)
		if userAgent := req.Header.Get("User-Agent"); userAgent != "" {
			r.Header.Set("User-Agent", userAgent)
		}
		return sendNext(r)
	}
	retryUnauthorized := func(ctx context.Context, rejected *http.Request) (*http.Response, error) {
		current, err := currentAccount(ctx)
		if err != nil {
			return nil, err
		}
		rejectedToken := strings.TrimPrefix(rejected.Header.Get("Authorization"), "Bearer ")
		var freshToken string
		if antigravityauth.IsAICodeURL(rejected.URL.String()) {
			var fresh antigravityauth.AICodeAccessToken
			fresh, err = service.ExchangeAICodeAccessToken(ctx, boundRefreshToken)
			freshToken = fresh.AccessToken
		} else {
			var fresh *antigravityauth.Credential
			fresh, err = s.antigravityCredentials.credentialForContinuation(ctx, current, boundRefreshToken, rejectedToken)
			if err == nil {
				boundRefreshToken = fresh.RefreshToken
				freshToken = fresh.AccessToken
			}
		}
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return nil, cause
			}
			if errors.Is(err, errAntigravityContinuationAccountChanged) {
				return nil, err
			}
			// Classified OAuth failures keep their own status. For a failed
			// exchange without an HTTP status the caller still receives the 401.
			failure, _ := aicodeDiscoveryError(rejected, err)
			return failure, nil
		}
		if subtle.ConstantTimeCompare([]byte(freshToken), []byte(rejectedToken)) == 1 {
			return nil, nil
		}
		r := rejected.Clone(ctx)
		r.Body, err = rejected.GetBody()
		if err != nil {
			return nil, err
		}
		r.Header.Set("Authorization", "Bearer "+freshToken)
		return sendNext(r)
	}
	if err := completeAICodeResponse(req.Context(), resp, streaming, next, retryUnauthorized); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

/**
 * @brief Build the legacy Cloud Code request after scoped inference returns a continuation.
 * @param cfg Channel and its existing credit selection.
 * @param canonical Original canonical message and client-provided request settings.
 * @param modelName Actual model ID authorized by the first request's catalog.
 * @param projectID Cloud Code project discovered for the same account.
 * @param continuation Server-issued continuation token.
 * @return Cloud Code request envelope preserving client instructions and safety settings.
 */
func prepareAICodeCloudContinuation(cfg *model.Config, canonical []byte, modelName, projectID, continuation string) []byte {
	request := []byte(gjson.GetBytes(canonical, "request").Raw)
	requestType := "agent"
	requestID := "agent-" + util.NewUUIDv4()
	if wantsAntigravityWebSearch(request) {
		requestType = "web_search"
		request = ensureAntigravityGoogleSearchTool(request)
	} else {
		request = stripAntigravityGoogleSearchTools(request)
		if strings.Contains(strings.ToLower(modelName), "image") {
			requestType = "image_gen"
			requestID = fmt.Sprintf("image_gen/%d/%s/12", time.Now().UnixMilli(), util.NewUUIDv4())
		}
	}
	request = normalizeAntigravityContentsRoles(request)
	request = normalizeAntigravityThinkingConfig(request, modelName)
	if antigravityClaudeModel(modelName) {
		var schemaPrompt string
		request, schemaPrompt = takeAntigravityClaude55StructuredOutput(request, modelName)
		request = normalizeAntigravitySchemas(request, modelName)
		request = normalizeAntigravityClaudeOutputLimit(request, strings.ToLower(modelName))
		request = normalizeAntigravityClaudeToolResultOrder(request)
		request = normalizeAntigravityClaudeToolMode(request, schemaPrompt != "")
		if schemaPrompt != "" {
			request = setJSONValue(request, "systemInstruction.parts.-1.text", schemaPrompt)
		}
	} else {
		request = normalizeAntigravitySchemas(request, modelName)
		request = signature.SanitizeVertexSignaturesForNonVertex(request, "contents")
		request = deleteJSONPath(request, "generationConfig.maxOutputTokens")
		request = deleteJSONPath(request, "generationConfig.max_output_tokens")
	}
	request = setJSONValue(request, "continuationToken", continuation)
	body := setJSONRaw([]byte(`{}`), "request", string(request))
	body = setJSONValue(body, "model", modelName)
	body = setJSONValue(body, "project", projectID)
	body = setJSONValue(body, "requestType", requestType)
	body = setJSONValue(body, "requestId", requestID)
	if cfg.AntigravityCredits {
		body = setJSONRaw(body, "enabledCreditTypes", `["GOOGLE_ONE_AI"]`)
	}
	return body
}

/**
 * @brief Route scoped grant and catalog failures through status-based retry and cooldown handling.
 * @param req Original inference request for any synthesized response.
 * @param err Failure from scoped token exchange or catalog discovery.
 * @return HTTP failure for a recognized grant or metadata error, or nil.
 * @return Original failure when it has no usable HTTP status, or nil after synthesis.
 */
func aicodeDiscoveryError(req *http.Request, err error) (*http.Response, error) {
	if errors.Is(err, antigravityauth.ErrAICodeScopeMissing) || errors.Is(err, antigravityauth.ErrAICodePaidLicenseRequired) {
		return aicodeHTTPFailure(req, http.StatusForbidden, err.Error(), time.Time{}), nil
	}
	if metadata, ok := errors.AsType[*antigravityauth.MetadataError](err); ok {
		if isAntigravityMetadataTOSViolation(err) {
			detail := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Antigravity metadata upstream returned HTTP 403","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`)
			return aicodeHTTPErrorResponse(req, metadata.HTTPStatus, detail, metadata.RetryAfter()), nil
		}
		return aicodeHTTPFailure(req, metadata.HTTPStatus, metadata.Error(), metadata.RetryAfter()), nil
	}
	/**
	 * @brief Scoped grant failure with the metadata needed by channel retry handling.
	 */
	type grantFailure interface {
		error
		/**
		 * @brief Read the status returned by the scoped grant endpoint.
		 * @return Upstream HTTP status.
		 */
		StatusCode() int
		/**
		 * @brief Read the upstream retry deadline.
		 * @return Retry deadline, or the zero time when absent.
		 */
		RetryAfter() time.Time
	}
	if grant, ok := errors.AsType[grantFailure](err); ok {
		status := grant.StatusCode()
		if status == http.StatusBadRequest {
			status = http.StatusUnauthorized
		}
		return aicodeHTTPFailure(req, status, grant.Error(), grant.RetryAfter()), nil
	}
	return nil, err
}

/**
 * @brief Represent an AICode discovery failure in the Google RPC envelope.
 * @param req Original inference request.
 * @param status HTTP failure status. Values outside 400–599 become 502.
 * @param message Detail for upstream error classification.
 * @param retryAfter Upstream retry deadline, or the zero time when absent.
 * @return Response with the error envelope and any upstream retry deadline. The caller closes its body.
 */
func aicodeHTTPFailure(req *http.Request, status int, message string, retryAfter time.Time) *http.Response {
	if status < 400 || status > 599 {
		status = http.StatusBadGateway
	}
	body, _ := json.Marshal(map[string]any{"error": map[string]any{"code": status, "status": geminiRPCStatus(status), "message": message}})
	return aicodeHTTPErrorResponse(req, status, body, retryAfter)
}

/**
 * @brief 以已校验的 HTTP 状态及 Google RPC 信封构造 AICode 错误响应。
 * @param req 原推理请求。
 * @param status HTTP 错误状态。
 * @param body 可交付给客户端的 RPC 正文。
 * @param retryAfter 上游恢复时间，没有时为零值。
 * @return 调用方负责关闭响应 Body。
 */
func aicodeHTTPErrorResponse(req *http.Request, status int, body []byte, retryAfter time.Time) *http.Response {
	headers := http.Header{"Content-Type": {"application/json"}}
	if !retryAfter.IsZero() {
		headers.Set("Retry-After", retryAfter.UTC().Format(http.TimeFormat))
	}
	return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Request: req}
}
