package antigravityauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/MoeForge/moego/ojson"
)

/**
 * @brief Identifies an AICode consumer account without a verified paid entitlement.
 */
var ErrAICodePaidLicenseRequired = errors.New("aicode: consumer account has no verified paid license")

/**
 * @brief Account routing modes for the official AICode service.
 */
const (
	AICodeAuthModePersonalConsumer           = "personal_consumer"             ///< Consumer account with a verified paid license.
	AICodeAuthModeBusinessLicensedEnterprise = "business_licensed_enterprise"  ///< Enterprise billing project with a licensed account.
	AICodeAuthModeBusinessAgentPlatformPaygo = "business_agent_platform_paygo" ///< Enterprise billing project with usage-based billing.
)

/**
 * @brief Account-authorized AICode model IDs and their explicit agent experience mappings.
 */
type AICodeCatalog struct {
	Models      []string          ///< Exact upstream model identifiers.
	Experiences map[string]string ///< Agent experience by normalized model ID.
	UserTier    string            ///< Verified consumer license tier; empty on business routes.
}

/**
 * @brief Identify an official AICode host and check the endpoint transport.
 * @param rawURL Configured provider URL.
 * @return Normalized AICode hostname or the empty string.
 * @return Error when a recognized host has an unsafe endpoint URL.
 */
func aicodeEndpoint(rawURL string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", nil
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	switch host {
	case "aicode.googleapis.com", "preprod-aicode.sandbox.googleapis.com", "businessaicode.googleapis.com":
	default:
		return "", nil
	}
	if parsed.Scheme != "https" || parsed.User != nil || (parsed.Port() != "" && parsed.Port() != "443") {
		return host, errors.New("aicode: official endpoints require HTTPS on port 443 without user information")
	}
	return host, nil
}

/**
 * @brief Reject insecure configurations targeting an official AICode host.
 * @param rawURL Configured provider URL.
 * @return Error for a recognized AICode host with an unsafe URL; nil for other hosts.
 */
func ValidateAICodeURL(rawURL string) error {
	_, err := aicodeEndpoint(rawURL)
	return err
}

/**
 * @brief Determine whether an upstream URL can receive scoped AICode credentials.
 * @param rawURL Configured provider URL or resolved AICode request URL.
 * @return True for an official AICode host on HTTPS with the standard port.
 */
func IsAICodeURL(rawURL string) bool {
	host, err := aicodeEndpoint(rawURL)
	return host != "" && err == nil
}

/**
 * @brief Determine whether a trusted AICode URL targets the business service.
 * @param rawURL Configured provider URL or resolved request URL.
 * @return True for the official business endpoint.
 */
func IsBusinessAICodeURL(rawURL string) bool {
	host, err := aicodeEndpoint(rawURL)
	return host == "businessaicode.googleapis.com" && err == nil
}

/**
 * @brief Select the metadata host for requests using the Cloud Code access token.
 * @return Default Cloud Code base when AICode is configured, or the configured Cloud Code base.
 */
func (s *Service) cloudCodeBaseURL() string {
	if host, _ := aicodeEndpoint(s.DailyAPIBaseURL); host != "" {
		return DefaultDailyAPIBaseURL
	}
	return strings.TrimRight(strings.TrimSpace(s.DailyAPIBaseURL), "/")
}

/**
 * @brief Validate and strip the optional projects/ resource prefix.
 * @param raw Operator-supplied Google Cloud billing project.
 * @return Bare project ID, or empty for invalid input.
 */
func normalizeAICodeQuotaProject(raw string) string {
	if strings.ContainsFunc(raw, unicode.IsControl) {
		return ""
	}
	project := strings.Trim(raw, " ")
	const prefix = "projects/"
	if len(project) >= len(prefix) && strings.EqualFold(project[:len(prefix)], prefix) {
		project = project[len(prefix):]
	}
	if strings.ContainsFunc(project, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("-_.:", r)
	}) {
		return ""
	}
	return project
}

/**
 * @brief Check that account metadata authorizes the configured AICode route.
 * @param baseURL Selected HTTPS AICode endpoint.
 * @return Error for an untrusted endpoint or incompatible account and billing configuration.
 */
func (c *Credential) ValidateAICodeRoute(baseURL string) error {
	if c == nil {
		return errors.New("aicode: account credential is required")
	}
	host, err := aicodeEndpoint(baseURL)
	if err != nil {
		return err
	}
	if host == "" {
		return errors.New("aicode: the endpoint is not an official AICode service")
	}
	if host == "businessaicode.googleapis.com" {
		switch c.AuthMode {
		case AICodeAuthModeBusinessLicensedEnterprise, AICodeAuthModeBusinessAgentPlatformPaygo:
			if c.QuotaProject != "" {
				return nil
			}
		}
		return errors.New("aicode: the business endpoint requires a configured business auth_mode and quota_project")
	}
	if c.AuthMode != "" && c.AuthMode != AICodeAuthModePersonalConsumer {
		return errors.New("aicode: a business account requires the business endpoint")
	}
	return nil
}

/**
 * @brief Fetch the selected account's catalog using its downscoped token.
 * @param ctx Request context.
 * @param baseURL Official AICode endpoint selected for the request.
 * @param credential Selected account's billing configuration.
 * @param token Bearer obtained from the selected account's AICode grant.
 * @return Account-specific catalog, including verified consumer tier.
 * @return Error when the grant, entitlement, routing metadata or catalog is unusable.
 */
func (s *Service) FetchAICodeCatalog(ctx context.Context, baseURL string, credential *Credential, token AICodeAccessToken) (AICodeCatalog, error) {
	if err := credential.ValidateAICodeRoute(baseURL); err != nil {
		return AICodeCatalog{}, err
	}
	if token.AccessToken == "" || !token.ExpiresAt.After(time.Now()) {
		return AICodeCatalog{}, errors.New("aicode: scoped token is missing or expired")
	}

	host, _ := aicodeEndpoint(baseURL)
	origin := "https://" + host
	userTier := ""
	quotaProject := ""
	if host == "businessaicode.googleapis.com" {
		if credential.AuthMode == AICodeAuthModeBusinessLicensedEnterprise {
			quotaProject = credential.QuotaProject
		}
	} else {
		body, err := s.getAICodeMetadata(ctx, origin+"/v1alpha:fetchLicenses", token.AccessToken, "")
		if err != nil {
			return AICodeCatalog{}, err
		}
		userTier, err = parseAICodeUserTier(body)
		if err != nil {
			return AICodeCatalog{}, err
		}
	}

	body, err := s.getAICodeMetadata(ctx, origin+"/v1alpha:fetchConfig", token.AccessToken, quotaProject)
	if err != nil {
		return AICodeCatalog{}, err
	}
	catalog, err := parseAICodeCatalog(body)
	if err != nil {
		return AICodeCatalog{}, err
	}
	catalog.UserTier = userTier
	return catalog, nil
}

/**
 * @brief Read trusted AICode metadata without forwarding credentials on redirects.
 * @param ctx Request context.
 * @param endpoint Canonical HTTPS AICode RPC URL.
 * @param accessToken Scoped bearer for that request.
 * @param quotaProject Licensed enterprise billing project; empty for other modes.
 * @return Bounded JSON response body.
 * @return Transport, RPC, or response decoding error.
 */
func (s *Service) getAICodeMetadata(ctx context.Context, endpoint, accessToken, quotaProject string) ([]byte, error) {
	ctx, cancel := requestContext(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Goog-Api-Client", AICodeGoogAPIClientHeader())
	if quotaProject != "" {
		req.Header.Set("X-Goog-User-Project", quotaProject)
	}
	client := *s.Client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxResponseBytes {
		return nil, errors.New("aicode: metadata response exceeds size limit")
	}
	if IsAICodeScopeError(resp.StatusCode, body) {
		return nil, ErrAICodeScopeMissing
	}
	/**
	 * @brief Google RPC error fields used to classify failed AICode metadata requests.
	 */
	type rpcError struct {
		Code   int    `json:"code"`   ///< Google RPC or HTTP error code.
		Status string `json:"status"` ///< Canonical Google RPC status name.
	}
	var metadata struct {
		Error    *rpcError `json:"error"`
		Response struct {
			Error *rpcError `json:"error"`
		} `json:"response"`
	}
	decodeErr := json.Unmarshal(body, &metadata)
	failure := metadata.Error
	if failure == nil {
		failure = metadata.Response.Error
	}
	retryAfter := antigravityRetryAfter(resp.Header, time.Now())
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		status := ""
		if failure != nil {
			status = failure.Status
		}
		return nil, &MetadataError{HTTPStatus: resp.StatusCode, Code: status, retryAfter: retryAfter}
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("aicode: invalid metadata response: %w", decodeErr)
	}
	if failure != nil {
		upstreamStatus := googleRPCErrorStatus(failure.Code, failure.Status)
		return nil, &MetadataError{HTTPStatus: upstreamStatus, Code: failure.Status, retryAfter: retryAfter}
	}
	return body, nil
}

/**
 * @brief Read the first usable license tier using AICode's response order.
 * @param body Validated fetchLicenses response.
 * @return Verified paid tier.
 * @return Error for a missing or free primary tier.
 */
func parseAICodeUserTier(body []byte) (string, error) {
	root := ojson.ParseBytes(body)
	licenses := root.Get("licenses")
	if licenses.Exists() && !licenses.IsArray() {
		return "", errors.New("aicode: invalid consumer license response")
	}
	tier := ""
	for _, license := range licenses.Array() {
		field := aicodeField(license, "userTier", "user_tier")
		if !license.IsObject() || field.Exists() && field.Type != ojson.Null && field.Type != ojson.String {
			return "", errors.New("aicode: invalid consumer license response")
		}
		if tier == "" {
			tier = strings.TrimSpace(field.Str)
		}
	}
	if tier == "" {
		tier = strings.TrimSpace(aicodeField(root, "userTier", "user_tier").Str)
	}
	if tier == "" || strings.EqualFold(tier, "free-tier") {
		return "", ErrAICodePaidLicenseRequired
	}
	return tier, nil
}

/**
 * @brief Retrieve an upstream protobuf JSON field using its two supported spellings.
 * @param parent Containing object.
 * @param camel ProtoJSON field name.
 * @param snake Protobuf field name.
 * @return First non-null field.
 */
func aicodeField(parent ojson.Result, camel, snake string) ojson.Result {
	if field := parent.Get(camel); field.Exists() && field.Type != ojson.Null {
		return field
	}
	return parent.Get(snake)
}

/**
 * @brief Extract normalized catalog IDs and account availability.
 * @param model Model object from an available model or experience.
 * @return Model ID suitable for a request, or empty when missing.
 */
func aicodeModelID(model ojson.Result) string {
	id := strings.TrimSpace(aicodeField(model, "modelId", "model_id").Str)
	if id == "" {
		id = strings.TrimSpace(aicodeField(model, "modelName", "model_name").Str)
	}
	if id == "" {
		id = strings.TrimSpace(model.Get("name").Str)
	}
	id = strings.TrimPrefix(id, "models/")
	if len(id) > 256 || strings.ContainsFunc(id, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("-_.", r)
	}) {
		return ""
	}
	return id
}

/**
 * @brief Check explicit account restrictions on a model or experience.
 * @param item Catalog model, experience, or experience surface.
 * @return True for explicitly disabled, internal, or unauthorized entries.
 */
func aicodeCatalogUnavailable(item ojson.Result) bool {
	for _, key := range []string{"disabled", "isInternal", "is_internal", "internal", "internalOnly", "internal_only"} {
		if v := item.Get(key); v.Exists() && v.Type != ojson.Null && v.Type != ojson.False {
			return true
		}
	}
	for _, key := range []string{"authorized", "available", "enabled", "isEnabled", "is_enabled", "public", "isPublic", "is_public"} {
		if v := item.Get(key); v.Exists() && v.Type != ojson.Null && v.Type != ojson.True {
			return true
		}
	}
	if visibility := item.Get("visibility"); visibility.Exists() && visibility.Type != ojson.Null {
		if visibility.Type != ojson.String {
			return true
		}
		switch strings.ToUpper(strings.TrimSpace(visibility.Str)) {
		case "", "PUBLIC", "AUTHORIZED":
		default:
			return true
		}
	}
	return false
}

/**
 * @brief Decode the catalog subset needed for account model discovery and inference.
 * @param body Validated fetchConfig response.
 * @return Model IDs and exact agent experiences allowed for this account.
 * @return Error for incomplete or unusable catalogs.
 */
func parseAICodeCatalog(body []byte) (AICodeCatalog, error) {
	root := ojson.ParseBytes(body)
	surfaces := aicodeField(root, "agySurfaceConfig", "agy_surface_config")
	agents := aicodeField(surfaces, "agentExperiences", "agent_experiences")
	agentNames := make(map[string]struct{})
	for _, name := range aicodeField(agents, "experienceNames", "experience_names").Array() {
		if s := strings.TrimSpace(name.Str); s != "" {
			agentNames[s] = struct{}{}
		}
	}
	defaultAgent := strings.TrimSpace(aicodeField(agents, "defaultExperience", "default_experience").Str)
	if defaultAgent != "" {
		agentNames[defaultAgent] = struct{}{}
	}
	experiences := aicodeField(root, "availableExperiences", "available_experiences")
	models := aicodeField(root, "availableModels", "available_models")
	if len(agentNames) == 0 || !experiences.IsArray() || len(experiences.Array()) > 1024 ||
		(models.Exists() && models.Type != ojson.Null && (!models.IsArray() || len(models.Array()) > 1024)) {
		return AICodeCatalog{}, errors.New("aicode: incomplete or invalid model catalog")
	}

	allowed := make(map[string]string)
	denied := make(map[string]struct{})
	register := func(model ojson.Result, fallbackDenied bool) string {
		id := aicodeModelID(model)
		key := strings.ToLower(id)
		if id != "" {
			if fallbackDenied || aicodeCatalogUnavailable(model) {
				denied[key] = struct{}{}
			} else if _, exists := allowed[key]; !exists {
				allowed[key] = id
			}
		}
		return key
	}
	for _, model := range models.Array() {
		if !model.IsObject() {
			return AICodeCatalog{}, errors.New("aicode: invalid catalog model")
		}
		register(model, false)
	}

	modelExperiences := make(map[string]string)
	for _, exp := range experiences.Array() {
		if !exp.IsObject() {
			return AICodeCatalog{}, errors.New("aicode: invalid catalog experience")
		}
		name := strings.TrimSpace(exp.Get("name").Str)
		surface := aicodeField(exp, "surfaceConfig", "surface_config")
		model := exp.Get("model")
		id := register(model, aicodeCatalogUnavailable(exp) || aicodeCatalogUnavailable(surface))
		if id == "" || !surface.IsObject() {
			continue
		}
		if _, listed := agentNames[name]; !listed {
			continue
		}
		enum := aicodeField(surface, "clientModelEnumName", "client_model_enum_name").Str
		if enum == "" {
			enum = aicodeField(exp, "clientModelEnumName", "client_model_enum_name").Str
		}
		if _, known := aicodeCatalogModelEnums[enum]; known && (modelExperiences[id] == "" || name == defaultAgent) {
			modelExperiences[id] = name
		}
	}
	for id := range denied {
		delete(allowed, id)
		delete(modelExperiences, id)
	}
	if len(modelExperiences) == 0 {
		return AICodeCatalog{}, errors.New("aicode: model catalog has no authorized agent experience")
	}
	return AICodeCatalog{Models: slices.Sorted(maps.Values(allowed)), Experiences: modelExperiences}, nil
}

/**
 * @brief Known model enum names from CLIProxyAPI v8.1.9 sdk/auth/antigravity_models.go.
 */
var aicodeCatalogModelEnums = map[string]struct{}{
	"MODEL_GOOGLE_GEMINI_2_0_FLASH":          {},
	"MODEL_GOOGLE_GEMINI_2_5_PRO":            {},
	"MODEL_GOOGLE_GEMINI_2_5_FLASH":          {},
	"MODEL_GOOGLE_GEMINI_2_5_FLASH_LITE":     {},
	"MODEL_GOOGLE_GEMINI_2_5_FLASH_THINKING": {},
	"MODEL_GOOGLE_GEMINI_3_0_FLASH":          {},
	"MODEL_GOOGLE_GEMINI_3_0_FLASH_MINIMAL":  {},
	"MODEL_GOOGLE_GEMINI_3_0_FLASH_LOW":      {},
	"MODEL_GOOGLE_GEMINI_3_0_FLASH_MEDIUM":   {},
	"MODEL_GOOGLE_GEMINI_3_0_FLASH_HIGH":     {},
	"MODEL_GOOGLE_GEMINI_3_0_PRO":            {},
	"MODEL_GOOGLE_GEMINI_3_0_PRO_LOW":        {},
	"MODEL_GOOGLE_GEMINI_3_0_PRO_HIGH":       {},
	"MODEL_GOOGLE_GEMINI_3_0_PRO_IMAGE":      {},
	"MODEL_GEMINI_2_5_PRO":                   {},
	"MODEL_GEMINI_2_5_FLASH":                 {},
	"MODEL_GEMINI_2_5_FLASH_LITE":            {},
	"MODEL_GEMINI_2_5_FLASH_THINKING":        {},
	"MODEL_GEMINI_3_FLASH":                   {},
	"MODEL_GEMINI_3_FLASH_PREVIEW":           {},
	"MODEL_GEMINI_3_PRO":                     {},
	"MODEL_GEMINI_3_PRO_LOW":                 {},
	"MODEL_GEMINI_3_PRO_HIGH":                {},
	"MODEL_GEMINI_3_PRO_IMAGE":               {},
	"MODEL_GEMINI_3_1_PRO_LOW":               {},
	"MODEL_GEMINI_3_1_PRO_HIGH":              {},
	"MODEL_GEMINI_3_1_PRO_LOW_THINKING":      {},
	"MODEL_GEMINI_3_1_FLASH_IMAGE":           {},
	"MODEL_GEMINI_3_1_FLASH_LITE":            {},
	"MODEL_GEMINI_3_1_FLASH_LITE_PREVIEW":    {},
	"MODEL_GEMINI_3_5_FLASH_LITE":            {},
	"MODEL_GEMINI_3_6_FLASH":                 {},
	"MODEL_GEMINI_3_7_FLASH_MEDIUM":          {},
	"MODEL_GEMINI_3_8_FLASH_HIGH":            {},
	"MODEL_GEMINI_3_8_FLASH_TIERED":          {},
	"MODEL_GEMINI_4_ARGON_LOW":               {},
	"MODEL_GEMINI_4_ARGON_MEDIUM":            {},
	"MODEL_GEMINI_4_ARGON_HIGH":              {},
	"MODEL_GEMINI_4_CARBON_LOW":              {},
	"MODEL_GEMINI_4_CARBON_MEDIUM":           {},
	"MODEL_GEMINI_4_CARBON_HIGH":             {},
	"MODEL_GEMINI_4_HYDROGEN_LOW":            {},
	"MODEL_GEMINI_4_HYDROGEN_MEDIUM":         {},
	"MODEL_GEMINI_4_HYDROGEN_HIGH":           {},
	"MODEL_GEMINI_4_HYDROGEN_XHIGH":          {},
	"MODEL_GEMINI_4_NEON_LOW":                {},
	"MODEL_GEMINI_4_NEON_MEDIUM":             {},
	"MODEL_GEMINI_4_NEON_HIGH":               {},
	"MODEL_GEMINI_4_NEON_XHIGH":              {},
	"MODEL_CLAUDE_3_5_SONNET":                {},
	"MODEL_CLAUDE_3_7_SONNET":                {},
	"MODEL_CLAUDE_3_7_SONNET_THINKING":       {},
	"MODEL_CLAUDE_4_SONNET":                  {},
	"MODEL_CLAUDE_4_SONNET_THINKING":         {},
	"MODEL_CLAUDE_4_OPUS":                    {},
	"MODEL_CLAUDE_4_OPUS_THINKING":           {},
	"MODEL_CLAUDE_4_5_SONNET":                {},
	"MODEL_CLAUDE_4_5_SONNET_THINKING":       {},
	"MODEL_CLAUDE_4_5_OPUS":                  {},
	"MODEL_CLAUDE_4_5_OPUS_THINKING":         {},
	"MODEL_CLAUDE_4_6_SONNET":                {},
	"MODEL_CLAUDE_4_6_SONNET_THINKING":       {},
	"MODEL_CLAUDE_4_6_OPUS":                  {},
	"MODEL_CLAUDE_4_6_OPUS_THINKING":         {},
	"MODEL_CLAUDE_SONNET_4_5":                {},
	"MODEL_CLAUDE_SONNET_4_5_THINKING":       {},
	"MODEL_CLAUDE_OPUS_4_5":                  {},
	"MODEL_CLAUDE_OPUS_4_5_THINKING":         {},
	"MODEL_CLAUDE_SONNET_4_6":                {},
	"MODEL_CLAUDE_SONNET_4_6_THINKING":       {},
	"MODEL_CLAUDE_OPUS_4_6":                  {},
	"MODEL_CLAUDE_OPUS_4_6_THINKING":         {},
	"MODEL_CLAUDE_SONNET_5_5_LOW":            {},
	"MODEL_CLAUDE_SONNET_5_5_MEDIUM":         {},
	"MODEL_CLAUDE_SONNET_5_5_HIGH":           {},
	"MODEL_CLAUDE_SONNET_5_5_MAX":            {},
	"MODEL_CLAUDE_OPUS_5_5_LOW":              {},
	"MODEL_CLAUDE_OPUS_5_5_MEDIUM":           {},
	"MODEL_CLAUDE_OPUS_5_5_HIGH":             {},
	"MODEL_CLAUDE_OPUS_5_5_MAX":              {},
	"MODEL_OPENAI_GPT_OSS_120B_MEDIUM":       {},
	"MODEL_GPT_OSS_120B_MEDIUM":              {},
	"MODEL_CHAT_GPT_4_1_2025_04_14":          {},
	"MODEL_CHAT_20706":                       {},
	"MODEL_CHAT_23310":                       {},
	"MODEL_PLACEHOLDER_M18":                  {},
	"MODEL_PLACEHOLDER_M35":                  {},
	"MODEL_PLACEHOLDER_M36":                  {},
	"MODEL_PLACEHOLDER_M37":                  {},
	"MODEL_PLACEHOLDER_M47":                  {},
	"MODEL_PLACEHOLDER_M50":                  {},
	"MODEL_PLACEHOLDER_M99":                  {},
	"MODEL_PLACEHOLDER_M260":                 {},
	"MODEL_PLACEHOLDER_M354":                 {},
	"MODEL_PLACEHOLDER_M417":                 {},
	"MODEL_PLACEHOLDER_M418":                 {},
	"MODEL_PLACEHOLDER_M419":                 {},
	"MODEL_PLACEHOLDER_M422":                 {},
	"MODEL_PLACEHOLDER_M468":                 {},
	"MODEL_PLACEHOLDER_M526":                 {},
	"MODEL_PLACEHOLDER_M650":                 {},
	"MODEL_PLACEHOLDER_M660":                 {},
	"MODEL_PLACEHOLDER_M667":                 {},
	"MODEL_PLACEHOLDER_M669":                 {},
	"MODEL_PLACEHOLDER_M700":                 {},
	"MODEL_PLACEHOLDER_M701":                 {},
}
