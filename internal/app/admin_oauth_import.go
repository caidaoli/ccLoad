package app

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"ccLoad/internal/accioauth"
	"ccLoad/internal/anthropicauth"
	"ccLoad/internal/antigravityauth"
	"ccLoad/internal/codebuddyauth"
	"ccLoad/internal/codexauth"
	"ccLoad/internal/model"
	"ccLoad/internal/oauthcost"
	"ccLoad/internal/qoderauth"
	"ccLoad/internal/storage"
	"ccLoad/internal/vertexauth"
	"ccLoad/internal/xaiauth"

	"github.com/gin-gonic/gin"
)

const (
	oauthCredentialProviderAuto       = "auto"
	oauthCredentialUnknownTypeMessage = "credential type could not be determined"
	oauthCredentialImportWorkers      = 8
	codexCredentialProbeAttempts      = 3
	codexCredentialProbeRetryDelay    = 200 * time.Millisecond
)

var errOAuthCredentialUnusable = errors.New("OAuth credential could not obtain a usable access token")

type oauthCredentialImportResult struct {
	FileName    string `json:"file_name"`
	ChannelName string `json:"channel_name,omitempty"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
}

type oauthCredentialImportSummary struct {
	Created int                           `json:"created"`
	Skipped int                           `json:"skipped"`
	Failed  int                           `json:"failed"`
	Results []oauthCredentialImportResult `json:"results"`
}

type oauthCredentialImportBatch struct {
	Files                  []oauthCredentialImportFile
	Provider               string
	PriorityIncrement      int
	NextPriorityByProvider map[string]int
}

type preparedOAuthCredentialImport struct {
	Index       int
	Provider    string
	ChannelName string
	Config      *model.Config
	Result      oauthCredentialImportResult
}

type oauthCredentialImportEvent struct {
	Event     string                       `json:"event"`
	JobID     string                       `json:"job_id,omitempty"`
	Processed int                          `json:"processed"`
	Total     int                          `json:"total"`
	Created   int                          `json:"created"`
	Skipped   int                          `json:"skipped"`
	Failed    int                          `json:"failed"`
	FileName  string                       `json:"file_name,omitempty"`
	Result    *oauthCredentialImportResult `json:"result,omitempty"`
}

type oauthCredentialImportObserver func(oauthCredentialImportEvent) bool

func normalizeOAuthCredentialProvider(provider string) (string, error) {
	switch normalized := strings.ToLower(strings.TrimSpace(provider)); normalized {
	case "", oauthCredentialProviderAuto:
		return oauthCredentialProviderAuto, nil
	case accioauth.ChannelType, qoderauth.ChannelType, codexauth.ChannelType, antigravityauth.ChannelType, xaiauth.ChannelType, anthropicauth.ChannelType, codebuddyauth.ChannelType, vertexauth.ChannelType:
		return normalized, nil
	default:
		return "", fmt.Errorf("unsupported credential provider %q", normalized)
	}
}

func parseOAuthPriorityIncrement(raw string) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	increment, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, errors.New("priority_increment must be one of 0, 10, 20, or 50")
	}
	switch increment {
	case 0, 10, 20, 50:
		return increment, nil
	default:
		return 0, errors.New("priority_increment must be one of 0, 10, 20, or 50")
	}
}

func decodeOAuthCredentialFields(raw []byte) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	if err := decoder.Decode(&fields); err != nil {
		return nil, fmt.Errorf("decode credential: %w", err)
	}
	if fields == nil {
		return nil, errors.New("credential must be a JSON object")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("credential contains trailing JSON")
	}
	return fields, nil
}

func parseOAuthCredentialPriority(fields map[string]json.RawMessage) (int, error) {
	rawPriority, exists := fields["priority"]
	if !exists || string(rawPriority) == "null" {
		return 0, nil
	}
	var priority int
	if err := json.Unmarshal(rawPriority, &priority); err == nil {
		return priority, nil
	}
	var priorityString string
	if err := json.Unmarshal(rawPriority, &priorityString); err == nil {
		if parsed, parseErr := strconv.Atoi(strings.TrimSpace(priorityString)); parseErr == nil {
			return parsed, nil
		}
	}
	return 0, errors.New("credential priority must be an integer")
}

// parseOAuthCredentialProxyURL reads the per-account proxy CLIProxyAPI stores
// at the top level of an auth file. Its "direct"/"none" only bypass
// CLIProxyAPI's global proxy; ccLoad channels have no such mode, so those
// accounts import without a channel proxy.
func parseOAuthCredentialProxyURL(fields map[string]json.RawMessage) (string, error) {
	rawProxyURL, exists := fields["proxy_url"]
	if !exists || string(rawProxyURL) == "null" {
		return "", nil
	}
	var proxyURL string
	if err := json.Unmarshal(rawProxyURL, &proxyURL); err != nil {
		return "", errors.New("credential proxy_url must be a string")
	}
	switch strings.ToLower(strings.TrimSpace(proxyURL)) {
	case "direct", "none":
		return "", nil
	}
	return normalizeChannelProxyURL(proxyURL)
}

func detectOAuthCredentialProvider(raw []byte) (string, error) {
	fields, err := decodeOAuthCredentialFields(raw)
	if err != nil {
		return "", err
	}

	if rawType, exists := fields["type"]; exists {
		var credentialType string
		if err := json.Unmarshal(rawType, &credentialType); err != nil {
			return "", errors.New("credential type must be a string")
		}
		switch normalized := strings.ToLower(strings.TrimSpace(credentialType)); normalized {
		case accioauth.ChannelType, qoderauth.ChannelType, codexauth.ChannelType, antigravityauth.ChannelType, xaiauth.ChannelType, anthropicauth.ChannelType, codebuddyauth.ChannelType:
			return normalized, nil
		case "workbuddy":
			return codebuddyauth.ChannelType, nil
		case "claude":
			return anthropicauth.ChannelType, nil
		case vertexauth.ChannelType, "service_account":
			return vertexauth.ChannelType, nil
		case "", "oauth":
			// Empty and omitted types use the same field-based inference.
		default:
			return "", nil
		}
	}

	if _, ok := fields["auth"]; ok {
		if credential, err := codebuddyauth.ParseCredential(raw); err == nil && credential.AccessToken != "" {
			return codebuddyauth.ChannelType, nil
		}
	}
	codexFields := hasAnyJSONField(fields, "account_id", "plan_type")
	antigravityFields := hasAnyJSONField(fields, "project_id", "timestamp")
	xaiFields := hasStrongXAIImportMarker(fields)
	anthropicFields := hasStrongAnthropicImportMarker(fields)
	providerCount := 0
	for _, matched := range []bool{codexFields, antigravityFields, xaiFields, anthropicFields} {
		if matched {
			providerCount++
		}
	}
	if providerCount != 1 {
		return "", nil
	}
	if codexFields {
		return codexauth.ChannelType, nil
	}
	if antigravityFields {
		return antigravityauth.ChannelType, nil
	}
	if anthropicFields {
		return anthropicauth.ChannelType, nil
	}
	return xaiauth.ChannelType, nil
}

func hasStrongAnthropicImportMarker(fields map[string]json.RawMessage) bool {
	return hasAnyJSONField(fields, "org_uuid", "account_uuid", "email_address")
}

func hasStrongXAIImportMarker(fields map[string]json.RawMessage) bool {
	readString := func(name string) string {
		var value string
		if raw, ok := fields[name]; ok {
			_ = json.Unmarshal(raw, &value)
		}
		return strings.TrimSpace(value)
	}
	if readString("client_id") == xaiauth.ClientID {
		return true
	}
	if endpoint := readString("token_endpoint"); endpoint != "" {
		parsed, err := url.Parse(endpoint)
		if err == nil && parsed.Scheme == "https" && strings.EqualFold(parsed.Host, "auth.x.ai") && parsed.User == nil {
			return true
		}
	}
	if baseURL := readString("base_url"); baseURL != "" {
		parsed, err := url.Parse(baseURL)
		if err == nil && parsed.Scheme == "https" && parsed.User == nil {
			return isXAIUpstreamHost(parsed.Hostname())
		}
	}
	return false
}

func hasAnyJSONField(fields map[string]json.RawMessage, names ...string) bool {
	for _, name := range names {
		if _, exists := fields[name]; exists {
			return true
		}
	}
	return false
}

func (s *Server) prepareOAuthCredentialImport(c *gin.Context) (*oauthCredentialImportBatch, int, error) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxOAuthCredentialImportRequestBytes)
	reader, err := c.Request.MultipartReader()
	if err != nil {
		return nil, http.StatusBadRequest, errors.New("credential multipart form is required")
	}
	credentialFiles, values, err := parseOAuthCredentialMultipart(reader)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	if len(credentialFiles) == 0 {
		return nil, http.StatusBadRequest, errors.New("credential files are required")
	}

	provider, err := normalizeOAuthCredentialProvider(values["provider"])
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	priorityIncrement, err := parseOAuthPriorityIncrement(values["priority_increment"])
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	credentialFiles, err = expandOAuthCredentialContainers(credentialFiles, provider)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	nextPriorityByProvider := map[string]int{
		codebuddyauth.ChannelType:   0,
		accioauth.ChannelType:       0,
		qoderauth.ChannelType:       0,
		codexauth.ChannelType:       0,
		antigravityauth.ChannelType: 0,
		xaiauth.ChannelType:         0,
		anthropicauth.ChannelType:   0,
		vertexauth.ChannelType:      0,
	}
	if priorityIncrement > 0 {
		configs, listErr := s.store.ListConfigs(c.Request.Context())
		if listErr != nil {
			return nil, http.StatusInternalServerError, fmt.Errorf("list channels for OAuth credential priorities: %w", listErr)
		}
		for _, cfg := range configs {
			if cfg == nil {
				continue
			}
			switch {
			case cfg.UsesAccioOAuth() && cfg.Priority > nextPriorityByProvider[accioauth.ChannelType]:
				nextPriorityByProvider[accioauth.ChannelType] = cfg.Priority
			case cfg.UsesQoderOAuth() && cfg.Priority > nextPriorityByProvider[qoderauth.ChannelType]:
				nextPriorityByProvider[qoderauth.ChannelType] = cfg.Priority
			case cfg.UsesCodeBuddyOAuth() && cfg.Priority > nextPriorityByProvider[codebuddyauth.ChannelType]:
				nextPriorityByProvider[codebuddyauth.ChannelType] = cfg.Priority
			case cfg.UsesCodexOAuth() && cfg.Priority > nextPriorityByProvider[codexauth.ChannelType]:
				nextPriorityByProvider[codexauth.ChannelType] = cfg.Priority
			case cfg.UsesAntigravityOAuth() && cfg.Priority > nextPriorityByProvider[antigravityauth.ChannelType]:
				nextPriorityByProvider[antigravityauth.ChannelType] = cfg.Priority
			case cfg.UsesXAIOAuth() && cfg.Priority > nextPriorityByProvider[xaiauth.ChannelType]:
				nextPriorityByProvider[xaiauth.ChannelType] = cfg.Priority
			case cfg.UsesAnthropicOAuth() && cfg.Priority > nextPriorityByProvider[anthropicauth.ChannelType]:
				nextPriorityByProvider[anthropicauth.ChannelType] = cfg.Priority
			case cfg.UsesVertexOAuth() && cfg.Priority > nextPriorityByProvider[vertexauth.ChannelType]:
				nextPriorityByProvider[vertexauth.ChannelType] = cfg.Priority
			}
		}
		for credentialProvider := range nextPriorityByProvider {
			nextPriorityByProvider[credentialProvider] += priorityIncrement
		}
	}
	return &oauthCredentialImportBatch{
		Files:                  credentialFiles,
		Provider:               provider,
		PriorityIncrement:      priorityIncrement,
		NextPriorityByProvider: nextPriorityByProvider,
	}, 0, nil
}

func (s *Server) runOAuthCredentialImport(
	ctx context.Context,
	batch *oauthCredentialImportBatch,
	observer oauthCredentialImportObserver,
) (oauthCredentialImportSummary, bool) {
	s.oauthCredentialImportRunMu.Lock()
	defer s.oauthCredentialImportRunMu.Unlock()

	summary := oauthCredentialImportSummary{Results: make([]oauthCredentialImportResult, 0, len(batch.Files))}
	if len(batch.Files) == 0 {
		return summary, true
	}

	configs, err := s.store.ListConfigs(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return summary, false
		}
		completed := s.failOAuthCredentialImportBatch(
			batch,
			observer,
			&summary,
			fmt.Errorf("list channels for OAuth credential import: %w", err),
		)
		return summary, completed
	}
	initialNames := oauthCredentialChannelNames(configs)
	committedNames := make(map[string]string, len(initialNames)+len(batch.Files))
	maps.Copy(committedNames, initialNames)

	workerCtx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()
	workerCount := min(oauthCredentialImportWorkers, len(batch.Files))
	jobs := make(chan int, len(batch.Files))
	prepared := make(chan preparedOAuthCredentialImport, workerCount)
	for index := range batch.Files {
		jobs <- index
	}
	close(jobs)

	var workers sync.WaitGroup
	workers.Add(workerCount)
	for range workerCount {
		go func() {
			defer workers.Done()
			for index := range jobs {
				if workerCtx.Err() != nil {
					return
				}
				result := s.prepareOAuthCredentialImportFile(
					workerCtx,
					batch,
					index,
					initialNames,
				)
				select {
				case prepared <- result:
				case <-workerCtx.Done():
					return
				}
			}
		}()
	}
	go func() {
		workers.Wait()
		close(prepared)
	}()

	next := 0
	pending := make(map[int]preparedOAuthCredentialImport, workerCount)
	stopped := false
	for item := range prepared {
		if stopped {
			continue
		}
		if ctx.Err() != nil {
			stopped = true
			cancelWorkers()
			continue
		}
		pending[item.Index] = item
		for {
			current, ready := pending[next]
			if !ready {
				break
			}
			delete(pending, next)
			if observer != nil && !observer(oauthCredentialImportEvent{
				Event:     "processing",
				Processed: len(summary.Results),
				Total:     len(batch.Files),
				Created:   summary.Created,
				Skipped:   summary.Skipped,
				Failed:    summary.Failed,
				FileName:  current.Result.FileName,
			}) {
				stopped = true
				cancelWorkers()
				break
			}

			result := s.commitPreparedOAuthCredentialImport(ctx, batch, current, committedNames)
			appendOAuthCredentialImportResult(&summary, result)
			next++
			if observer != nil {
				resultCopy := result
				if !observer(oauthCredentialImportEvent{
					Event:     "progress",
					Processed: len(summary.Results),
					Total:     len(batch.Files),
					Created:   summary.Created,
					Skipped:   summary.Skipped,
					Failed:    summary.Failed,
					FileName:  result.FileName,
					Result:    &resultCopy,
				}) {
					stopped = true
					cancelWorkers()
					break
				}
			}
		}
	}
	if summary.Created > 0 {
		s.InvalidateChannelListCache()
	}
	return summary, !stopped && next == len(batch.Files)
}

/**
 * @brief 校验一份导入文件并准备渠道写入，Codex 刷新共享持久化 grant 记录
 * @param ctx 导入上下文
 * @param batch 已解析的导入批次
 * @param index 批次中的文件索引
 * @param existingNames 已存在的规范化渠道名与显示名
 * @return 待提交的渠道或包含失败、跳过原因的文件结果
 * @note 上游校验可能交换并持久化刷新回执，但不在此写入渠道。
 */
func (s *Server) prepareOAuthCredentialImportFile(
	ctx context.Context,
	batch *oauthCredentialImportBatch,
	index int,
	existingNames map[string]string,
) preparedOAuthCredentialImport {
	file := batch.Files[index]
	result := oauthCredentialImportResult{FileName: file.FileName}
	prepared := preparedOAuthCredentialImport{Index: index, Result: result}
	if file.Err != nil {
		prepared.Result.Status, prepared.Result.Error = "failed", file.Err.Error()
		return prepared
	}

	credentialProvider := batch.Provider
	if credentialProvider == oauthCredentialProviderAuto {
		detectedProvider, err := detectOAuthCredentialProvider(file.Raw)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		if detectedProvider == "" {
			prepared.Result.Status, prepared.Result.Error = "skipped", oauthCredentialUnknownTypeMessage
			return prepared
		}
		credentialProvider = detectedProvider
	}
	prepared.Provider = credentialProvider

	switch credentialProvider {
	case accioauth.ChannelType:
		credential, err := accioauth.ParseCredential(file.Raw)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		credential, err = validateAccioImport(ctx, s.accioService, credential)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		credentialJSON, err := credential.JSON()
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		prepared.ChannelName = accioChannelBaseName(credential)
		prepared.Config, err = s.prepareAccioChannel(ctx, prepared.ChannelName, credentialJSON)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
	case qoderauth.ChannelType:
		credential, err := qoderauth.ParseCredential(file.Raw)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		credential.UnavailableWindow = 0
		credential, err = s.qoderService.CompleteIdentity(ctx, credential)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		credentialJSON, err := credential.JSON()
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		prepared.ChannelName = qoderChannelBaseName(credential)
		prepared.Config, err = s.prepareQoderChannel(ctx, prepared.ChannelName, credentialJSON)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
	case codebuddyauth.ChannelType:
		credential, err := codebuddyauth.ParseCredential(file.Raw)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		copyCodeBuddySchedule(credential, &codebuddyauth.Credential{})
		credentialJSON, err := credential.JSON()
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		prepared.ChannelName = codeBuddyChannelBaseName(credential)
		prepared.Config, err = s.prepareCodeBuddyChannel(ctx, prepared.ChannelName, credentialJSON, "")
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
	case codexauth.ChannelType:
		credential, err := codexauth.ParseCredential(file.Raw)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		if !credential.IsPersonalAccessToken() {
			if existingName, exists := existingNames[normalizeOAuthCredentialChannelName(codexChannelBaseName(credential))]; exists {
				prepared.Result.Status, prepared.Result.ChannelName = "skipped", existingName
				return prepared
			}
		}
		service := s.codexService
		if service == nil && s.client != nil {
			service = codexauth.NewService(s.client)
		}
		credential, err = completeImportedCodexCredential(ctx, service, credential, s.store)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		if existingName, exists := existingNames[normalizeOAuthCredentialChannelName(codexChannelBaseName(credential))]; exists {
			prepared.Result.Status, prepared.Result.ChannelName = "skipped", existingName
			return prepared
		}
		credentialJSON, err := credential.JSON()
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		prepared.ChannelName = codexChannelBaseName(credential)
		prepared.Config = newCodexOAuthChannel(prepared.ChannelName, credentialJSON, credential.PlanType)
	case antigravityauth.ChannelType:
		credential, err := antigravityauth.ParseCredential(file.Raw)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		service := *s.antigravityService
		baseURL := service.DailyAPIBaseURL
		if err := antigravityauth.ValidateAICodeURL(baseURL); err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		var models []string
		usingAICode := antigravityauth.IsAICodeURL(baseURL)
		if usingAICode {
			service.Client = s.antigravityClient
			models, err = service.FetchAvailableModels(ctx, baseURL, credential)
		} else {
			if existingName, exists := existingNames[normalizeOAuthCredentialChannelName(antigravityChannelBaseName(credential))]; exists {
				prepared.Result.Status, prepared.Result.ChannelName = "skipped", existingName
				return prepared
			}
			credential, err = service.CompleteCredential(ctx, credential)
		}
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		credentialJSON, err := credential.JSON()
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		if !usingAICode {
			models = antigravityAccountModels(ctx, &service, credential)
		}
		prepared.ChannelName = antigravityChannelBaseName(credential)
		prepared.Config = newAntigravityOAuthChannel(prepared.ChannelName, credentialJSON, models)
		if usingAICode {
			prepared.Config.URLs[0].URL = baseURL
		}
	case xaiauth.ChannelType:
		credential, err := xaiauth.ParseCredential(file.Raw)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		if existingName, exists := existingNames[normalizeOAuthCredentialChannelName(xaiChannelBaseName(credential))]; exists {
			prepared.Result.Status, prepared.Result.ChannelName = "skipped", existingName
			return prepared
		}
		credential, err = completeXAICredential(
			ctx, xaiauth.NewService(s.client), s.client, credential, xaiauth.CLIBaseURL,
		)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		credentialJSON, err := credential.JSON()
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		prepared.ChannelName = xaiChannelBaseName(credential)
		prepared.Config = newXAIOAuthChannel(prepared.ChannelName, credentialJSON)
	case anthropicauth.ChannelType:
		credential, err := anthropicauth.ParseCredential(file.Raw)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		baseName := uniqueAnthropicChannelName(nil, credential)
		if existingName, exists := existingNames[normalizeOAuthCredentialChannelName(baseName)]; exists {
			prepared.Result.Status, prepared.Result.ChannelName = "skipped", existingName
			return prepared
		}
		needsRefresh, err := credential.NeedsRefresh(time.Now(), anthropicauth.CredentialRefreshLead)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		if needsRefresh {
			credential, err = refreshImportedAnthropicCredential(ctx, s.store, s.anthropicService, credential)
			if err != nil {
				prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
				return prepared
			}
		}
		credentialJSON, err := credential.JSON()
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		prepared.ChannelName = baseName
		prepared.Config = newAnthropicOAuthChannel(prepared.ChannelName, credentialJSON)
		prepared.Config.ProxyURL = file.ProxyURL
		runtimeCfg := s.withOAuthBaseURLOverride(prepared.Config)
		models, err := requestAnthropicModels(ctx, s.getClientForChannel(runtimeCfg), runtimeCfg.URLs[0].RuntimeURL(), credential.AccessToken)
		if err != nil {
			prepared.Config = nil
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		prepared.Config.ModelEntries = models
	case vertexauth.ChannelType:
		credential, err := vertexauth.ParseCredential(file.Raw)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		if existingName, exists := existingNames[normalizeOAuthCredentialChannelName(vertexChannelBaseName(credential))]; exists {
			prepared.Result.Status, prepared.Result.ChannelName = "skipped", existingName
			return prepared
		}
		credentialJSON, err := credential.JSON()
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
		prepared.ChannelName = vertexChannelBaseName(credential)
		prepared.Config = newVertexOAuthChannel(prepared.ChannelName, credentialJSON, credential)
		if err := s.validateVertexCredential(ctx, prepared.Config, credential); err != nil {
			prepared.Config = nil
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared
		}
	default:
		prepared.Result.Status = "failed"
		prepared.Result.Error = fmt.Sprintf("unsupported credential provider %q", credentialProvider)
	}
	if prepared.Config != nil {
		prepared.Config.ProxyURL = file.ProxyURL
	}
	return prepared
}

/**
 * @brief 恢复或持久化导入时的一次性 Anthropic 凭证轮换，避免后续模型查询失败丢失新凭证。
 * @param ctx 导入上下文
 * @param store 权威刷新回执存储
 * @param service Anthropic 认证服务
 * @param credential 导入文件中的过期凭证
 * @return 可用于后续模型查询的已刷新凭证
 * @return 刷新、回执读写失败或已提交但无回执时返回错误；不重放已提交的 refresh token
 * @note 回执按 OAuth client ID 和 refresh token 指纹隔离；成功轮换后即使导入取消也尝试保存回执。
 */
func refreshImportedAnthropicCredential(ctx context.Context, store storage.Store, service *anthropicauth.Service, credential *anthropicauth.Credential) (*anthropicauth.Credential, error) {
	seen := make(map[string]bool)
	for {
		key := codexauth.RefreshGrantKey(service.ClientID, credential.RefreshToken)
		if seen[key] {
			return nil, errors.New("anthropic refresh receipt cycle; sign in again")
		}
		receipt, exists, err := store.RefreshRead(ctx, key)
		if err != nil {
			return nil, fmt.Errorf("read Anthropic import refresh receipt: %w", err)
		}
		if exists {
			if len(receipt) == 0 {
				return nil, errors.New("anthropic refresh outcome unknown; recover refreshed credentials or sign in again")
			}
			recovered, err := anthropicauth.ParseCredential(receipt)
			if err != nil {
				return nil, fmt.Errorf("parse Anthropic import refresh receipt: %w", err)
			}
			needsRefresh, err := recovered.NeedsRefresh(time.Now(), anthropicauth.CredentialRefreshLead)
			if err != nil || !needsRefresh {
				return recovered, err
			}
			seen[key] = true
			credential = recovered
			continue
		}
		claimed, err := store.RefreshClaim(ctx, key, rand.Text())
		if err != nil {
			return nil, fmt.Errorf("claim Anthropic import refresh: %w", err)
		}
		if !claimed {
			continue
		}
		refreshed, err := service.Refresh(ctx, credential.RefreshToken)
		if err != nil {
			return nil, err
		}
		merged, err := credential.MergeRefresh(refreshed)
		if err != nil {
			return nil, err
		}
		raw, err := merged.JSON()
		if err != nil {
			return nil, err
		}
		persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		err = store.RefreshComplete(persistCtx, key, []byte(raw))
		if err != nil {
			return nil, fmt.Errorf("persist Anthropic import refresh receipt: %w", err)
		}
		return merged, nil
	}
}

func (s *Server) commitPreparedOAuthCredentialImport(
	ctx context.Context,
	batch *oauthCredentialImportBatch,
	prepared preparedOAuthCredentialImport,
	committedNames map[string]string,
) oauthCredentialImportResult {
	if prepared.Result.Status != "" {
		return prepared.Result
	}
	if prepared.Provider == accioauth.ChannelType {
		accioChannelCreateMu.Lock()
		defer accioChannelCreateMu.Unlock()
		credential, err := accioauth.ParseCredential([]byte(prepared.Config.OAuthCredential))
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared.Result
		}
		configs, err := s.store.ListConfigs(ctx)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared.Result
		}
		for _, cfg := range configs {
			if !cfg.UsesAccioOAuth() {
				continue
			}
			stored, parseErr := accioauth.ParseCredential([]byte(cfg.OAuthCredential))
			if parseErr == nil && accioIdentityMatches(stored, credential) {
				prepared.Result.Status, prepared.Result.ChannelName = "skipped", cfg.Name
				return prepared.Result
			}
		}
		prepared.ChannelName = uniqueChannelName(configs, prepared.ChannelName)
		prepared.Config.Name = prepared.ChannelName
	}
	if prepared.Provider == antigravityauth.ChannelType && usesOnlyAICodeURLs(prepared.Config.URLs) {
		credential, err := antigravityauth.ParseCredential([]byte(prepared.Config.OAuthCredential))
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared.Result
		}
		configs, err := s.store.ListConfigs(ctx)
		if err != nil {
			prepared.Result.Status, prepared.Result.Error = "failed", err.Error()
			return prepared.Result
		}
		urls := prepared.Config.GetURLs()
		for _, cfg := range configs {
			if !cfg.UsesAntigravityOAuth() || !slices.Equal(cfg.GetURLs(), urls) || !sameAntigravityRefreshToken(cfg.OAuthCredential, prepared.Config.OAuthCredential) {
				continue
			}
			stored, err := antigravityauth.ParseCredential([]byte(cfg.OAuthCredential))
			if err == nil && stored.AuthMode == credential.AuthMode && stored.QuotaProject == credential.QuotaProject {
				prepared.Result.Status, prepared.Result.ChannelName = "skipped", cfg.Name
				return prepared.Result
			}
		}
		prepared.ChannelName = uniqueChannelName(configs, prepared.ChannelName)
		prepared.Config.Name = prepared.ChannelName
	}
	normalizedName := normalizeOAuthCredentialChannelName(prepared.ChannelName)
	if existingName, exists := committedNames[normalizedName]; exists {
		prepared.Result.Status, prepared.Result.ChannelName = "skipped", existingName
		return prepared.Result
	}
	prepared.Config.Priority = batch.NextPriorityByProvider[prepared.Provider]
	created, err := s.store.CreateConfig(ctx, prepared.Config)
	if err != nil {
		prepared.Result.Status = "failed"
		prepared.Result.Error = fmt.Sprintf("create %s channel: %v", oauthCredentialProviderLabel(prepared.Provider), err)
		return prepared.Result
	}
	prepared.Result.Status, prepared.Result.ChannelName = "created", created.Name
	committedNames[normalizedName] = created.Name
	batch.NextPriorityByProvider[prepared.Provider] += batch.PriorityIncrement
	return prepared.Result
}

func oauthCredentialProviderLabel(provider string) string {
	if provider == codexauth.ChannelType {
		return "Codex"
	}
	if provider == antigravityauth.ChannelType {
		return "Antigravity"
	}
	if provider == xaiauth.ChannelType {
		return "xAI"
	}
	if provider == anthropicauth.ChannelType {
		return "Anthropic"
	}
	if provider == vertexauth.ChannelType {
		return "Vertex"
	}
	return provider
}

func oauthCredentialChannelNames(configs []*model.Config) map[string]string {
	names := make(map[string]string, len(configs))
	for _, cfg := range configs {
		if cfg == nil {
			continue
		}
		name := strings.TrimSpace(cfg.Name)
		names[normalizeOAuthCredentialChannelName(name)] = name
	}
	return names
}

func normalizeOAuthCredentialChannelName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func (s *Server) failOAuthCredentialImportBatch(
	batch *oauthCredentialImportBatch,
	observer oauthCredentialImportObserver,
	summary *oauthCredentialImportSummary,
	err error,
) bool {
	for _, file := range batch.Files {
		if observer != nil && !observer(oauthCredentialImportEvent{
			Event:     "processing",
			Processed: len(summary.Results),
			Total:     len(batch.Files),
			Created:   summary.Created,
			Skipped:   summary.Skipped,
			Failed:    summary.Failed,
			FileName:  file.FileName,
		}) {
			return false
		}
		result := oauthCredentialImportResult{FileName: file.FileName, Status: "failed", Error: err.Error()}
		appendOAuthCredentialImportResult(summary, result)
		if observer != nil {
			resultCopy := result
			if !observer(oauthCredentialImportEvent{
				Event:     "progress",
				Processed: len(summary.Results),
				Total:     len(batch.Files),
				Created:   summary.Created,
				Skipped:   summary.Skipped,
				Failed:    summary.Failed,
				FileName:  file.FileName,
				Result:    &resultCopy,
			}) {
				return false
			}
		}
	}
	return true
}

func appendOAuthCredentialImportResult(summary *oauthCredentialImportSummary, result oauthCredentialImportResult) {
	switch result.Status {
	case "created":
		summary.Created++
	case "skipped":
		summary.Skipped++
	default:
		summary.Failed++
	}
	summary.Results = append(summary.Results, result)
}

func writeOAuthCredentialImportEvent(c *gin.Context, event oauthCredentialImportEvent) error {
	return writeSSEEvent(c, event.Event, event)
}

func writeSSEEvent(c *gin.Context, eventName string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", eventName, raw); err != nil {
		return err
	}
	c.Writer.Flush()
	return nil
}

/**
 * @brief 验证导入的 Codex 凭据，并对需要刷新的 grant 使用全局持久化防重放记录
 * @param ctx 导入上下文
 * @param service Codex 认证服务
 * @param credential 已解析的导入凭据
 * @param journal 与渠道共享的权威刷新记录
 * @return 经上游验证的凭据；失败时返回 nil
 * @return 输入、上游验证或刷新失败时返回错误
 */
func completeImportedCodexCredential(
	ctx context.Context,
	service *codexauth.Service,
	credential *codexauth.Credential,
	journal codexauth.RefreshJournal,
) (*codexauth.Credential, error) {
	if credential == nil {
		return nil, errors.New("codex credential is nil")
	}
	if service == nil || service.Client == nil {
		return nil, errors.New("codex credential validation is unavailable")
	}
	if credential.IsPersonalAccessToken() {
		validated, validateErr := service.ValidatePersonalAccessToken(ctx, credential.AccessToken)
		if validateErr != nil {
			return nil, fmt.Errorf("%w: Codex personal access token validation failed: %v", errOAuthCredentialUnusable, validateErr)
		}
		validated.PassiveUsage = codexauth.ClonePassiveUsage(credential.PassiveUsage)
		validated.OAuthUsage = append(json.RawMessage(nil), credential.OAuthUsage...)
		validated.QuotaCostUsage = oauthcost.Clone(credential.QuotaCostUsage)
		return validated, nil
	}

	needsRefresh, err := credential.NeedsRefresh(time.Now(), codexCredentialExpirySkew)
	if err != nil {
		return nil, err
	}
	if !needsRefresh {
		accepted, probeErr := probeCodexAccessToken(ctx, service.Client, credential)
		if probeErr != nil {
			return nil, probeErr
		}
		if accepted {
			return credential, nil
		}
	}

	refreshed, err := service.Refresh(ctx, credential.RefreshToken, journal)
	if err != nil {
		return nil, fmt.Errorf("%w: Codex refresh failed: %v", errOAuthCredentialUnusable, err)
	}
	merged, err := credential.MergeRefresh(refreshed, time.Now().UTC())
	if err != nil {
		return nil, fmt.Errorf("%w: Codex refresh response was invalid: %v", errOAuthCredentialUnusable, err)
	}
	accepted, probeErr := probeCodexAccessToken(ctx, service.Client, merged)
	if probeErr != nil {
		return nil, fmt.Errorf("%w: refreshed Codex access token validation failed: %v", errOAuthCredentialUnusable, probeErr)
	}
	if !accepted {
		return nil, fmt.Errorf("%w: refreshed Codex access token was not accepted", errOAuthCredentialUnusable)
	}
	return merged, nil
}

func probeCodexAccessToken(ctx context.Context, client *http.Client, credential *codexauth.Credential) (bool, error) {
	if client == nil || credential == nil || strings.TrimSpace(credential.AccessToken) == "" {
		return false, errors.New("codex credential validation is unavailable")
	}
	probeCtx, cancel := context.WithTimeout(ctx, oauthUsageTimeout)
	defer cancel()
	for attempt := range codexCredentialProbeAttempts {
		req, err := newCodexUsageRequest(probeCtx, credential)
		if err != nil {
			return false, errors.New("build Codex credential validation request")
		}
		_, err = executeOAuthUsageRequest(client, req, "Codex")
		if err == nil {
			return true, nil
		}
		var statusErr *oauthUsageHTTPStatusError
		if errors.As(err, &statusErr) && (statusErr.statusCode == http.StatusUnauthorized || statusErr.statusCode == http.StatusForbidden) {
			return false, nil
		}
		if attempt+1 == codexCredentialProbeAttempts || !isTransientOAuthUsageError(err) {
			return false, fmt.Errorf("validate Codex access token: %w", err)
		}
		delay := time.Duration(attempt+1) * codexCredentialProbeRetryDelay
		timer := time.NewTimer(delay)
		select {
		case <-probeCtx.Done():
			timer.Stop()
			return false, fmt.Errorf("validate Codex access token: %w", probeCtx.Err())
		case <-timer.C:
		}
	}
	return false, errors.New("validate Codex access token: retry budget exhausted")
}

func isTransientOAuthUsageError(err error) bool {
	if _, ok := errors.AsType[*oauthUsageRequestError](err); ok {
		return true
	}
	var statusErr *oauthUsageHTTPStatusError
	return errors.As(err, &statusErr) &&
		(statusErr.statusCode == http.StatusTooManyRequests || statusErr.statusCode >= http.StatusInternalServerError)
}

/**
 * @brief 为新建渠道生成不与现有渠道重名的名称
 * @param configs 现有渠道配置；名称按去空白、忽略大小写比较
 * @param base 期望名称
 * @return 未占用时原样返回 base，否则追加 " (n)" 后缀（n 从 2 起）
 */
func uniqueChannelName(configs []*model.Config, base string) string {
	used := make(map[string]struct{}, len(configs))
	for _, cfg := range configs {
		if cfg != nil {
			used[strings.ToLower(strings.TrimSpace(cfg.Name))] = struct{}{}
		}
	}
	if _, ok := used[strings.ToLower(base)]; !ok {
		return base
	}
	for suffix := 2; ; suffix++ {
		candidate := fmt.Sprintf("%s (%d)", base, suffix)
		if _, ok := used[strings.ToLower(candidate)]; !ok {
			return candidate
		}
	}
}
