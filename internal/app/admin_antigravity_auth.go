package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/model"
	cliproxyregistry "ccLoad/internal/protocol/cliproxy/registry"
	"ccLoad/internal/storage"

	"github.com/gin-gonic/gin"
)

const (
	antigravityDailyBaseURL        = "https://daily-cloudcode-pa.googleapis.com"
	antigravityProdBaseURL         = "https://cloudcode-pa.googleapis.com"
	antigravitySandboxDailyBaseURL = "https://daily-cloudcode-pa.sandbox.googleapis.com"
	antigravityOAuthMaxConcurrency = 3
)

func createAntigravityChannel(
	ctx context.Context,
	store storage.Store,
	credential *antigravityauth.Credential,
	models []string,
	proxyURL string,
) (*model.Config, error) {
	credentialJSON, err := credential.JSON()
	if err != nil {
		return nil, err
	}
	configs, err := store.ListConfigs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list channels for Antigravity credential: %w", err)
	}
	for _, cfg := range configs {
		if cfg == nil || !cfg.UsesAntigravityOAuth() || cfg.OAuthCredential == "" || usesOnlyAICodeURLs(cfg.URLs) {
			continue
		}
		existing, parseErr := antigravityauth.ParseCredential([]byte(cfg.OAuthCredential))
		if parseErr != nil || !sameAntigravityIdentity(existing, credential) {
			continue
		}
		for {
			currentCfg, getErr := store.GetConfig(ctx, cfg.ID)
			if getErr != nil {
				return nil, getErr
			}
			current, parseErr := antigravityauth.ParseCredential([]byte(currentCfg.OAuthCredential))
			if parseErr != nil || !currentCfg.UsesAntigravityOAuth() || usesOnlyAICodeURLs(currentCfg.URLs) || !sameAntigravityIdentity(current, credential) {
				return nil, errors.New("antigravity credential changed identity during reauthorization")
			}
			merged, mergeErr := current.MergeRefresh(credential)
			if mergeErr != nil {
				return nil, mergeErr
			}
			mergedJSON, encodeErr := merged.JSON()
			if encodeErr != nil {
				return nil, encodeErr
			}
			credentialUpdated, updateErr := store.CompareAndSwapOAuthCredential(
				ctx, currentCfg.ID, model.AuthTypeAntigravityOAuth, currentCfg.OAuthCredential, mergedJSON,
			)
			if updateErr != nil {
				return nil, updateErr
			}
			if !credentialUpdated {
				continue
			}
			for {
				cfg, err = store.GetConfig(ctx, currentCfg.ID)
				if err != nil {
					return nil, err
				}
				currentCredential, parseErr := antigravityauth.ParseCredential([]byte(cfg.OAuthCredential))
				if !cfg.UsesAntigravityOAuth() || parseErr != nil ||
					!sameAntigravityIdentity(currentCredential, merged) ||
					currentCredential.AccessToken != merged.AccessToken ||
					currentCredential.RefreshToken != merged.RefreshToken {
					return nil, errors.New("antigravity credential changed during model update")
				}
				expected := cfg.Clone()
				if len(models) > 0 {
					cfg.ModelEntries = preserveConfiguredVariants(cfg.ModelEntries,
						model.CarryModelPricing(cfg.ModelEntries, oauthModelEntries(models)))
				}
				maxConcurrency := antigravityOAuthMaxConcurrency
				matched, saveErr := store.UpdateModelStateIfSnapshotMatches(
					ctx, expected, cfg.ModelEntries, cfg.ScheduledCheckModel, &maxConcurrency,
				)
				if saveErr != nil {
					return nil, fmt.Errorf("update Antigravity channel: %w", saveErr)
				}
				if matched {
					return reactivateReauthorizedChannel(ctx, store, cfg.ID, proxyURL)
				}
			}
		}
	}
	channel := newAntigravityOAuthChannel(uniqueAntigravityChannelName(configs, credential), credentialJSON, models)
	channel.ProxyURL = proxyURL
	created, err := store.CreateConfig(ctx, channel)
	if err != nil {
		return nil, fmt.Errorf("create Antigravity channel: %w", err)
	}
	return created, nil
}

func newAntigravityOAuthChannel(name, credentialJSON string, models []string) *model.Config {
	return &model.Config{
		Name: name, AuthType: model.AuthTypeAntigravityOAuth, OAuthCredential: credentialJSON,
		URLs:                  antigravityOAuthPersistedURLs(),
		ProtocolTransformMode: model.ProtocolTransformModeLocal,
		Priority:              0, Enabled: true, CostMultiplier: 1,
		MaxConcurrency: antigravityOAuthMaxConcurrency,
		ModelEntries:   oauthModelEntries(models),
	}
}

// antigravityOAuthPersistedURLs is the single endpoint written for newly
// created OAuth channels. Runtime fallback stays separate so the editor shows
// only the primary endpoint instead of provider-internal fallback targets.
func antigravityOAuthPersistedURLs() model.ChannelURLs {
	return model.ChannelURLs{
		{URL: antigravityDailyBaseURL, Protocols: []string{"gemini"}},
	}
}

func antigravityOAuthDefaultURLs() model.ChannelURLs {
	return model.ChannelURLs{
		{URL: antigravityDailyBaseURL, Protocols: []string{"gemini"}},
		{URL: antigravitySandboxDailyBaseURL, Protocols: []string{"gemini"}},
	}
}

// antigravityCatalogModels is the embedded CLIProxyAPI Antigravity catalog. The
// request path reads output caps and thinking levels from the same entries, so
// channels only list models it knows.
func antigravityCatalogModels() []string {
	return cliproxyregistry.CatalogModelIDs(antigravityauth.ChannelType)
}

// antigravityOAuthAvailableModels keeps the catalog models the account lists,
// matching IDs case-insensitively like CLIProxyAPI.
func antigravityOAuthAvailableModels(upstreamModels []string) []string {
	available := make(map[string]struct{}, len(upstreamModels))
	for _, name := range upstreamModels {
		available[strings.ToLower(name)] = struct{}{}
	}
	catalog := antigravityCatalogModels()
	models := make([]string, 0, len(catalog))
	for _, name := range catalog {
		if _, ok := available[strings.ToLower(name)]; ok {
			models = append(models, name)
		}
	}
	return models
}

/**
 * @brief Discover model IDs when signing in to an Antigravity account.
 * @param ctx OAuth flow context.
 * @param service OAuth service for the configured endpoint.
 * @param credential Authorized account.
 * @return Available models, or nil if AICode discovery failed.
 */
func antigravityAccountModels(ctx context.Context, service *antigravityauth.Service, credential *antigravityauth.Credential) []string {
	upstream, err := service.FetchAvailableModels(ctx, service.DailyAPIBaseURL, credential)
	if antigravityauth.IsAICodeURL(service.DailyAPIBaseURL) || antigravityauth.ValidateAICodeURL(service.DailyAPIBaseURL) != nil {
		if err != nil {
			log.Printf("[WARN] Antigravity AICode 模型发现失败: %v", err)
		}
		return upstream
	}
	if err == nil {
		if models := antigravityOAuthAvailableModels(upstream); len(models) > 0 {
			return models
		}
		err = errors.New("no catalog model listed")
	}
	log.Printf("[WARN] Antigravity 模型发现失败，使用完整目录: %v", err)
	return antigravityCatalogModels()
}

func sameAntigravityIdentity(a, b *antigravityauth.Credential) bool {
	if a == nil || b == nil {
		return false
	}
	if a.AuthMode != b.AuthMode || a.QuotaProject != b.QuotaProject {
		return false
	}
	if a.Email != "" && b.Email != "" {
		return strings.EqualFold(a.Email, b.Email)
	}
	return a.ProjectID != "" && a.ProjectID == b.ProjectID
}

func antigravityChannelBaseName(credential *antigravityauth.Credential) string {
	identity := strings.TrimSpace(credential.Email)
	if identity == "" {
		identity = strings.TrimSpace(credential.ProjectID)
	}
	if identity == "" {
		identity = credential.QuotaProject
	}
	if identity == "" {
		identity = "OAuth"
	}
	return "Antigravity-" + identity
}

func uniqueAntigravityChannelName(configs []*model.Config, credential *antigravityauth.Credential) string {
	base := antigravityChannelBaseName(credential)
	used := make(map[string]struct{}, len(configs))
	for _, cfg := range configs {
		if cfg != nil {
			used[strings.ToLower(strings.TrimSpace(cfg.Name))] = struct{}{}
		}
	}
	if _, exists := used[strings.ToLower(base)]; !exists {
		return base
	}
	for suffix := 2; ; suffix++ {
		candidate := fmt.Sprintf("%s (%d)", base, suffix)
		if _, exists := used[strings.ToLower(candidate)]; !exists {
			return candidate
		}
	}
}

// HandleStartAntigravityOAuth starts a local Antigravity OAuth callback flow.
func (s *Server) HandleStartAntigravityOAuth(c *gin.Context) {
	var request oauthLoginStartRequest
	if !bindOAuthLoginStart(c, &request) {
		return
	}
	options, err := s.oauthLoginOptions(request, true)
	if err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}
	authURL, state, err := s.antigravityOAuth.start(options)
	if err != nil {
		RespondError(c, http.StatusConflict, err)
		return
	}
	RespondJSON(c, http.StatusOK, gin.H{"url": authURL, "state": state, "status": "pending"})
}

// HandleAntigravityOAuthStatus returns one Antigravity OAuth flow status.
func (s *Server) HandleAntigravityOAuthStatus(c *gin.Context) {
	status, ok := s.antigravityOAuth.status(c.Query("state"))
	if !ok {
		RespondErrorMsg(c, http.StatusNotFound, "Antigravity OAuth session not found")
		return
	}
	RespondJSON(c, http.StatusOK, status)
}

// HandleCancelAntigravityOAuth cancels one pending Antigravity OAuth flow.
func (s *Server) HandleCancelAntigravityOAuth(c *gin.Context) {
	var request codexOAuthCancelRequest
	if err := BindAndValidate(c, &request); err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}
	if err := s.antigravityOAuth.cancel(request.State); err != nil {
		RespondError(c, http.StatusConflict, err)
		return
	}
	RespondJSON(c, http.StatusOK, gin.H{"state": strings.TrimSpace(request.State), "status": "cancelled"})
}

// HandleSubmitAntigravityOAuthCallback accepts a copied loopback callback URL.
func (s *Server) HandleSubmitAntigravityOAuthCallback(c *gin.Context) {
	var request codexOAuthCallbackRequest
	if err := BindAndValidate(c, &request); err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}
	state, err := s.antigravityOAuth.submitCallbackURL(request.CallbackURL)
	if err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}
	RespondJSON(c, http.StatusOK, gin.H{"state": state, "status": "accepted"})
}

// HandleRefreshAntigravityCredential forces and persists one credential refresh.
func (s *Server) HandleRefreshAntigravityCredential(c *gin.Context) {
	id, err := ParseInt64Param(c, "id")
	if err != nil {
		RespondErrorMsg(c, http.StatusBadRequest, "invalid channel id")
		return
	}
	cfg, err := s.store.GetConfig(c.Request.Context(), id)
	if err != nil {
		RespondErrorMsg(c, http.StatusNotFound, "channel not found")
		return
	}
	if !cfg.UsesAntigravityOAuth() {
		RespondErrorMsg(c, http.StatusConflict, "channel does not use Antigravity OAuth")
		return
	}
	credential, err := s.antigravityCredentials.credential(c.Request.Context(), cfg, true)
	if err != nil {
		RespondError(c, http.StatusBadGateway, err)
		return
	}
	s.InvalidateChannelListCache()
	RespondJSON(c, http.StatusOK, gin.H{"oauth_credential": credential})
}
