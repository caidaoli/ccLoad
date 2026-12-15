package antigravityauth

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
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
	Models      []string            ///< Exact upstream model identifiers.
	Experiences map[string]string   ///< Agent experience by normalized model ID.
	UserTier    string              ///< Verified consumer license tier; empty on business routes.
	unavailable map[string]struct{} ///< Explicitly restricted model identifiers.
}

/**
 * @brief Preference order when the account lacks the requested thinking variant.
 */
var geminiFamilyVariants = [...]string{"high", "medium", "xhigh", "low", "max", "minimal", "tiered"}

/**
 * @brief Resolve a model using only the current account's AICode catalog.
 * @param modelID Upstream model selected by the channel.
 * @param thinkingLevel Normalized v1alpha level supplied by the prepared request, or empty.
 * @return Exact authorized catalog ID, or empty if this account has no eligible model.
 * @return Variant suffix if a missing Gemini family ID was resolved, otherwise empty.
 */
func (c AICodeCatalog) ResolveModel(modelID, thinkingLevel string) (string, string) {
	modelID = strings.ToLower(strings.TrimSpace(modelID))
	lookup := func(target string) string {
		if idx := slices.IndexFunc(c.Models, func(id string) bool { return strings.EqualFold(id, target) }); idx >= 0 {
			return c.Models[idx]
		}
		return ""
	}
	if id := lookup(modelID); id != "" {
		return id, ""
	}
	if _, blocked := c.unavailable[modelID]; blocked {
		return "", ""
	}
	if !strings.HasPrefix(modelID, "gemini-") || modelID == "gemini-" || geminiVariantFamily(modelID) != "" {
		return "", ""
	}
	if level := strings.ToLower(thinkingLevel); level != "" {
		if id := lookup(modelID + "-" + level); id != "" {
			return id, level
		}
	}
	for _, variant := range geminiFamilyVariants {
		if id := lookup(modelID + "-" + variant); id != "" {
			return id, variant
		}
	}
	return "", ""
}

/**
 * @brief Find the family of a concrete Gemini thinking variant.
 * @param modelID Lowercase model ID.
 * @return Family without the recognized suffix, or empty.
 */
func geminiVariantFamily(modelID string) string {
	sep := strings.LastIndexByte(modelID, '-')
	if sep <= len("gemini-") || !strings.HasPrefix(modelID, "gemini-") {
		return ""
	}
	family, suffix := modelID[:sep], modelID[sep+1:]
	if !slices.Contains(geminiFamilyVariants[:], suffix) {
		return ""
	}
	return family
}

/**
 * @brief Generate selectable family IDs backed by concrete available models.
 * @return Sorted model IDs for discovery, including resolvable family names.
 */
func (c AICodeCatalog) availableModelIDs() []string {
	modelIDs := make(map[string]string, len(c.Models))
	for _, id := range c.Models {
		modelIDs[strings.ToLower(id)] = id
	}
	for _, modelID := range c.Models {
		family := geminiVariantFamily(strings.ToLower(modelID))
		if family == "" || modelIDs[family] != "" || geminiVariantFamily(family) != "" {
			continue
		}
		if _, blocked := c.unavailable[family]; !blocked {
			modelIDs[family] = family
		}
	}
	return slices.Sorted(maps.Values(modelIDs))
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
 * @brief Validate a Google project ID and strip its optional projects/ resource prefix.
 * @param raw Cloud Code companion project or AICode billing project.
 * @return Bare project ID, or empty for invalid input.
 */
func normalizeProjectID(raw string) string {
	if strings.ContainsFunc(raw, unicode.IsControl) {
		return ""
	}
	project := strings.Trim(raw, " ")
	const prefix = "projects/"
	if len(project) >= len(prefix) && strings.EqualFold(project[:len(prefix)], prefix) {
		project = project[len(prefix):]
	}
	if IsLocalProjectID(project) || strings.ContainsFunc(project, func(r rune) bool {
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
			if c.QuotaProject != "" && !IsLocalProjectID(c.QuotaProject) {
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
 * @return Account-specific catalog, including verified consumer tier.
 * @return Scoped token accepted by the account catalog, or zero on failure.
 * @return Error when the grant, entitlement, routing metadata or catalog is unusable.
 */
func (s *Service) FetchAICodeCatalog(ctx context.Context, baseURL string, credential *Credential) (AICodeCatalog, AICodeAccessToken, error) {
	if err := credential.ValidateAICodeRoute(baseURL); err != nil {
		return AICodeCatalog{}, AICodeAccessToken{}, err
	}
	token, err := s.ExchangeAICodeAccessToken(ctx, credential.RefreshToken)
	if err != nil {
		return AICodeCatalog{}, AICodeAccessToken{}, err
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
		endpoint := origin + "/v1alpha:fetchLicenses"
		body, err := s.getAICodeMetadata(ctx, endpoint, token.AccessToken, "")
		if AccessTokenRejected(err) {
			token, err = s.ExchangeAICodeAccessToken(ctx, credential.RefreshToken)
			if err != nil {
				return AICodeCatalog{}, AICodeAccessToken{}, err
			}
			body, err = s.getAICodeMetadata(ctx, endpoint, token.AccessToken, "")
		}
		if err != nil {
			return AICodeCatalog{}, AICodeAccessToken{}, err
		}
		userTier, err = parseAICodeUserTier(body)
		if err != nil {
			return AICodeCatalog{}, AICodeAccessToken{}, err
		}
	}

	body, err := s.getAICodeMetadata(ctx, origin+"/v1alpha:fetchConfig", token.AccessToken, quotaProject)
	if err != nil {
		return AICodeCatalog{}, AICodeAccessToken{}, err
	}
	catalog, err := parseAICodeCatalog(body)
	if err != nil {
		return AICodeCatalog{}, AICodeAccessToken{}, err
	}
	catalog.UserTier = userTier
	return catalog, token, nil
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
	if failure := metadataRPCFailure(resp.StatusCode, resp.Header, body); failure != nil {
		return nil, failure
	}
	if !ojson.ValidBytes(body) || !ojson.ParseBytes(body).IsObject() {
		return nil, errors.New("aicode: invalid metadata response")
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
		if validAICodeModelEnum(enum) && (modelExperiences[id] == "" || name == defaultAgent) {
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
	return AICodeCatalog{Models: slices.Sorted(maps.Values(allowed)), Experiences: modelExperiences, unavailable: denied}, nil
}

/**
 * @brief Validate an enum declared by an account's AICode agent experience.
 * @param value Upstream clientModelEnumName as returned by fetchConfig.
 * @return True for a bounded MODEL_* enum with uppercase ASCII letters, digits or underscores.
 */
func validAICodeModelEnum(value string) bool {
	name, found := strings.CutPrefix(value, "MODEL_")
	return found && name != "" && len(value) <= 256 && name != "UNSPECIFIED" &&
		!strings.ContainsFunc(name, func(r rune) bool {
			return (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_'
		})
}
