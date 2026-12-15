package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"ccLoad/internal/codexauth"
	"ccLoad/internal/model"
	"ccLoad/internal/oauthcost"
)

const (
	codexQuotaHeaderPrefix            = "x-codex-"
	maxCodexPassiveUsageSSEEventBytes = 64 << 10
	codexPassiveUsageSSEEventType     = "codex.rate_limits"
	codexPassiveUsageQueueSize        = 256
)

type codexPassiveUsageTask struct {
	channelID int64
	update    codexPassiveUsageUpdate
}

func (s *Server) persistCodexPassiveUsage(ctx context.Context, cfg *model.Config, resp *http.Response, upstreamModel string) {
	s.observeCodexPassiveUsage(ctx, cfg, resp, upstreamModel, func(update codexPassiveUsageUpdate) {
		s.enqueueCodexPassiveUsage(cfg.ID, update)
	})
}

// 检测同步写日志，必须先保存响应体中的额度窗口，避免首次检测成本丢失。
func (s *Server) persistDetectionCodexPassiveUsage(ctx context.Context, cfg *model.Config, resp *http.Response, upstreamModel string) {
	s.observeCodexPassiveUsage(ctx, cfg, resp, upstreamModel, func(update codexPassiveUsageUpdate) {
		s.persistCodexPassiveUsageUpdate(ctx, cfg, update)
	})
}

func (s *Server) observeCodexPassiveUsage(ctx context.Context, cfg *model.Config, resp *http.Response, upstreamModel string, onUpdate func(codexPassiveUsageUpdate)) {
	if !cfg.UsesCodexOAuth() {
		return
	}
	statusOK := resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices
	if !statusOK && resp.StatusCode != http.StatusTooManyRequests {
		return
	}
	// Use the actual wire model, not the client alias or response model (reserve
	// responses report the underlying normal model). SSE may omit its identity,
	// so retain the HTTP identity for the entire response too.
	identity := resp.Header.Get("X-Codex-Active-Limit")
	if strings.TrimSpace(identity) == "" && strings.EqualFold(strings.TrimSpace(upstreamModel), "gpt-reserve") {
		identity = "gpt-reserve"
	}
	// SSE 异步队列也要保留实际请求账号，不能用工作线程重读到的新账号替代。
	accountID := cfg.CodexAccountID
	epoch := cfg.CodexQuotaEpochAt
	sourceEpoch := &epoch
	if update, ok := sampleCodexPassiveUsage(resp.Header, time.Now().UTC(), identity); ok {
		update.AccountID, update.SourceEpoch = accountID, sourceEpoch
		s.persistCodexPassiveUsageUpdate(ctx, cfg, update)
	}
	if resp.Body == nil {
		return
	}
	resp.Body = &codexPassiveUsageReadCloser{
		ReadCloser: resp.Body,
		onUpdate: func(update codexPassiveUsageUpdate) {
			update.AccountID, update.SourceEpoch = accountID, sourceEpoch
			onUpdate(update)
		},
		identity: identity,
	}
}

func (s *Server) enqueueCodexPassiveUsage(channelID int64, update codexPassiveUsageUpdate) {
	if channelID <= 0 ||
		(len(update.Windows) == 0 && len(update.ReplaceScopes) == 0) || s.isShuttingDown.Load() {
		return
	}
	select {
	case s.codexPassiveUsageCh <- codexPassiveUsageTask{channelID: channelID, update: update}:
	default:
		if dropped := s.codexPassiveUsageDropCount.Add(1); dropped%100 == 1 {
			log.Printf("[WARN] Codex passive usage queue full; dropped updates=%d", dropped)
		}
	}
}

func (s *Server) codexPassiveUsageWorker() {
	defer s.wg.Done()
	for {
		select {
		case <-s.shutdownCh:
			return
		case task := <-s.codexPassiveUsageCh:
			s.persistCodexPassiveUsageUpdate(s.baseCtx, &model.Config{
				ID: task.channelID, AuthType: model.AuthTypeCodexOAuth,
			}, task.update)
		}
	}
}

func (s *Server) persistCodexPassiveUsageUpdate(ctx context.Context, cfg *model.Config, update codexPassiveUsageUpdate) {
	if len(update.Windows) == 0 && len(update.ReplaceScopes) == 0 {
		return
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	updated, err := s.codexCredentials.updatePassiveUsage(persistCtx, cfg, update)
	if err != nil {
		log.Printf("[WARN] persist Codex passive usage: channel_id=%d err=%v", cfg.ID, err)
		return
	}
	if updated {
		s.InvalidateChannelListCache()
	}
}

type codexPassiveUsageReadCloser struct {
	io.ReadCloser
	pending  bytes.Buffer
	done     bool
	onUpdate func(codexPassiveUsageUpdate)
	identity string
}

func (r *codexPassiveUsageReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.observe(p[:n])
	}
	return n, err
}

func (r *codexPassiveUsageReadCloser) observe(chunk []byte) {
	if r == nil || r.done || len(chunk) == 0 {
		return
	}
	remaining := maxCodexPassiveUsageSSEEventBytes - r.pending.Len()
	if remaining <= 0 {
		r.done = true
		r.pending.Reset()
		return
	}
	truncated := len(chunk) > remaining
	if truncated {
		chunk = chunk[:remaining]
	}
	_, _ = r.pending.Write(chunk)
	for {
		rawEvent, ok := nextSSEEvent(&r.pending)
		if !ok {
			break
		}
		update, sampled := sampleCodexPassiveUsageEvent(sseEventData(rawEvent), time.Now().UTC(), r.identity)
		if !sampled {
			continue
		}
		r.done = true
		r.pending.Reset()
		if r.onUpdate != nil {
			r.onUpdate(update)
		}
		return
	}
	if truncated {
		r.done = true
		r.pending.Reset()
	}
}

type codexPassiveUsageSSEWindow struct {
	UsedPercent        *float64 `json:"used_percent"`
	WindowMinutes      int64    `json:"window_minutes"`
	LimitWindowSeconds int64    `json:"limit_window_seconds"`
	ResetAfterSeconds  int64    `json:"reset_after_seconds"`
	ResetAt            int64    `json:"reset_at"`
}

type codexPassiveUsageSSERateLimit struct {
	Primary         *codexPassiveUsageSSEWindow `json:"primary"`
	Secondary       *codexPassiveUsageSSEWindow `json:"secondary"`
	PrimaryWindow   *codexPassiveUsageSSEWindow `json:"primary_window"`
	SecondaryWindow *codexPassiveUsageSSEWindow `json:"secondary_window"`
}

type codexPassiveUsageSSEEvent struct {
	Type                 string                                    `json:"type"`
	MeteredLimitName     string                                    `json:"metered_limit_name"`
	RateLimits           *codexPassiveUsageSSERateLimit            `json:"rate_limits"`
	CodeReviewRateLimits *codexPassiveUsageSSERateLimit            `json:"code_review_rate_limits"`
	AdditionalRateLimits map[string]*codexPassiveUsageSSERateLimit `json:"additional_rate_limits"`
}

func sampleCodexPassiveUsageEvent(payload []byte, sampledAt time.Time, fallbackIdentity string) (codexPassiveUsageUpdate, bool) {
	var event codexPassiveUsageSSEEvent
	if json.Unmarshal(payload, &event) != nil || strings.TrimSpace(event.Type) != codexPassiveUsageSSEEventType {
		return codexPassiveUsageUpdate{}, false
	}
	update := codexPassiveUsageUpdate{
		Windows:       make([]codexauth.PassiveUsageWindow, 0, 4),
		SampledAt:     sampledAt.UTC().Format(time.RFC3339Nano),
		ReplaceScopes: make([]string, 0, 2+len(event.AdditionalRateLimits)),
	}
	// Explicit event identity wins; otherwise retain the response/request
	// identity. Named additional limits remain authoritative for their scope.
	scope := codexPassiveLimitScope(event.MeteredLimitName, fallbackIdentity)
	for name, limit := range event.AdditionalRateLimits {
		if limit != nil && strings.EqualFold(strings.TrimSpace(name), scope) {
			scope = ""
			break
		}
	}
	if event.RateLimits != nil && scope != "" {
		update.ReplaceScopes = append(update.ReplaceScopes, scope)
		update.Windows = appendCodexPassiveEventRateLimit(update.Windows, event.RateLimits, scope, scope, sampledAt)
	}
	if event.CodeReviewRateLimits != nil {
		update.ReplaceScopes = append(update.ReplaceScopes, "code_review")
	}
	update.Windows = appendCodexPassiveEventRateLimit(update.Windows, event.CodeReviewRateLimits, "code_review", "code_review", sampledAt)
	additionalNames := make([]string, 0, len(event.AdditionalRateLimits))
	for name := range event.AdditionalRateLimits {
		additionalNames = append(additionalNames, name)
	}
	sort.Strings(additionalNames)
	for _, name := range additionalNames {
		limitName := strings.TrimSpace(name)
		if limitName == "" {
			continue
		}
		update.ReplaceScopes = append(update.ReplaceScopes, limitName)
		update.Windows = appendCodexPassiveEventRateLimit(
			update.Windows, event.AdditionalRateLimits[name], limitName, limitName, sampledAt,
		)
	}
	if len(update.Windows) == 0 && len(update.ReplaceScopes) == 0 {
		return codexPassiveUsageUpdate{}, false
	}
	return update, true
}

// Missing event identities inherit the response identity; missing response
// identities inherit an explicitly requested reserve model. Unknown identities
// remain unassigned rather than clearing the main counter with another quota.
func codexPassiveLimitScope(active, fallback string) string {
	if strings.TrimSpace(active) == "" {
		active = fallback
	}
	switch strings.ToLower(strings.TrimSpace(active)) {
	case "", "premium", "codex":
		return "codex"
	case "gpt-reserve", "base_model_inference":
		return "gpt-reserve"
	}
	return ""
}

/**
 * @brief 将明确的工作区额度耗尽限定在本渠道的同一额度池内。
 * @param headers Codex 429 的上游响应头。
 * @param actual 本次实际发送的模型。
 * @return 耗尽额度对应的模型族，额度归属不明或与实际模型冲突时返回空字符串。
 */
func codexDepletedQuotaFamily(headers http.Header, actual string) string {
	if !strings.EqualFold(headers.Get("X-Codex-Rate-Limit-Reached-Type"), "workspace_owner_credits_depleted") {
		return ""
	}
	active := strings.TrimSpace(headers.Get("X-Codex-Active-Limit"))
	if active == "" || actual == "" {
		return ""
	}
	prefix := codexQuotaHeaderPrefix
	if group := codexActiveHeaderGroup(headers); group != "" {
		active = codexHeaderLimitName(headers, group)
		named := codexQuotaHeaderPrefix + group + "-"
		if headers.Get(named+"primary-used-percent") != "" || headers.Get(named+"secondary-used-percent") != "" {
			prefix = named
		}
	}
	primary, _ := parseCodexHeaderFloat(headers.Get(prefix + "primary-used-percent"))
	secondary, _ := parseCodexHeaderFloat(headers.Get(prefix + "secondary-used-percent"))
	if primary != 100 && secondary != 100 {
		return ""
	}
	scope := codexPassiveLimitScope(active, "")
	if scope == "" {
		if !oauthcost.FamilyMatches(oauthcost.FamilySpark, active) {
			return ""
		}
		scope = active
	}
	family := oauthcost.WindowFamily(oauthcost.ProviderCodex, scope, "")
	if !oauthcost.FamilyMatches(family, actual) {
		return ""
	}
	return family
}

func appendCodexPassiveEventRateLimit(
	windows []codexauth.PassiveUsageWindow,
	rateLimit *codexPassiveUsageSSERateLimit,
	scope, limitName string,
	sampledAt time.Time,
) []codexauth.PassiveUsageWindow {
	if rateLimit == nil {
		return windows
	}
	primary := rateLimit.Primary
	if primary == nil {
		primary = rateLimit.PrimaryWindow
	}
	secondary := rateLimit.Secondary
	if secondary == nil {
		secondary = rateLimit.SecondaryWindow
	}
	windows = appendCodexPassiveEventWindow(windows, primary, scope, limitName, "primary", sampledAt)
	return appendCodexPassiveEventWindow(windows, secondary, scope, limitName, "secondary", sampledAt)
}

func appendCodexPassiveEventWindow(
	windows []codexauth.PassiveUsageWindow,
	window *codexPassiveUsageSSEWindow,
	scope, limitName, kind string,
	sampledAt time.Time,
) []codexauth.PassiveUsageWindow {
	if window == nil || window.UsedPercent == nil || !validOAuthUsedPercent(*window.UsedPercent) {
		return windows
	}
	windowSeconds := window.WindowMinutes * 60
	if windowSeconds <= 0 {
		windowSeconds = window.LimitWindowSeconds
	}
	if windowSeconds <= 0 {
		return windows
	}
	resetAt := window.ResetAt
	if resetAt > 1e11 {
		resetAt /= 1000
	}
	if resetAt <= 0 && window.ResetAfterSeconds > 0 {
		resetAt = sampledAt.Unix() + window.ResetAfterSeconds
	}
	return append(windows, codexauth.PassiveUsageWindow{
		Scope:              strings.ToLower(strings.TrimSpace(scope)),
		LimitName:          strings.TrimSpace(limitName),
		Kind:               kind,
		UsedPercent:        *window.UsedPercent,
		LimitWindowSeconds: windowSeconds,
		ResetAt:            max(resetAt, 0),
		SampledAt:          sampledAt.UTC().Format(time.RFC3339Nano),
	})
}

func sampleCodexPassiveUsage(headers http.Header, sampledAt time.Time, fallbackIdentity string) (codexPassiveUsageUpdate, bool) {
	update := codexPassiveUsageUpdate{
		Windows:   make([]codexauth.PassiveUsageWindow, 0, 4),
		SampledAt: sampledAt.UTC().Format(time.RFC3339Nano),
	}
	// Generic fields belong to the active limit, with the wire model as a
	// fallback for reserve requests. Other additional limits require named fields.
	active := headers.Get("X-Codex-Active-Limit")
	scope := codexPassiveLimitScope(active, fallbackIdentity)
	activeGroup := codexActiveHeaderGroup(headers)
	groups := codexAdditionalQuotaGroups(headers)
	for _, group := range groups {
		if strings.EqualFold(codexHeaderLimitName(headers, group), scope) {
			// Named fields take precedence over the generic alias, including
			// when the active identity uses the internal base_model_inference name.
			scope, activeGroup = "", group
			break
		}
	}
	if scope != "" {
		update.Windows = appendCodexPassiveHeaderWindow(update.Windows, headers, "x-codex", scope, scope, "primary", sampledAt)
		update.Windows = appendCodexPassiveHeaderWindow(update.Windows, headers, "x-codex", scope, scope, "secondary", sampledAt)
		// When a window (for example Pro secondary) is absent, remove the stale
		// persisted window instead of keeping it in passive usage and cost state.
		if len(update.Windows) > 0 {
			update.ReplaceScopes = append(update.ReplaceScopes, scope)
		}
	} else if activeGroup != "" {
		update.ReplaceScopes = append(update.ReplaceScopes, activeGroup)
	}

	for _, group := range groups {
		base := codexQuotaHeaderPrefix + group
		limitName := codexHeaderLimitName(headers, group)
		update.Windows = appendCodexPassiveHeaderWindow(update.Windows, headers, base, group, limitName, "primary", sampledAt)
		update.Windows = appendCodexPassiveHeaderWindow(update.Windows, headers, base, group, limitName, "secondary", sampledAt)
	}
	if len(update.Windows) == 0 && len(update.ReplaceScopes) == 0 {
		return codexPassiveUsageUpdate{}, false
	}
	return update, true
}

func codexActiveHeaderGroup(headers http.Header) string {
	active := headers.Get("X-Codex-Active-Limit")
	for _, candidate := range codexAdditionalQuotaGroups(headers) {
		if codexActiveLimitMatches(active, candidate, codexHeaderLimitName(headers, candidate)) {
			return candidate
		}
	}
	return ""
}

// Active-Limit may name a header group, its codex_ identifier, or the
// group's explicit limit name. Never infer identity from usage or duration.
func codexActiveLimitMatches(active, group, limitName string) bool {
	active = strings.TrimSpace(active)
	group = strings.TrimSpace(group)
	return active != "" && group != "" && (strings.EqualFold(active, group) ||
		strings.EqualFold(active, "codex_"+group) || strings.EqualFold(active, strings.TrimSpace(limitName)))
}

func codexHeaderLimitName(headers http.Header, group string) string {
	limitName := strings.TrimSpace(headers.Get(codexQuotaHeaderPrefix + group + "-limit-name"))
	if limitName == "" {
		limitName = group
	}
	return limitName
}

func codexAdditionalQuotaGroups(headers http.Header) []string {
	groups := make(map[string]struct{})
	suffixes := [...]string{
		"-limit-name",
		"-primary-used-percent",
		"-secondary-used-percent",
	}
	for name := range headers {
		lowerName := strings.ToLower(strings.TrimSpace(name))
		if !strings.HasPrefix(lowerName, codexQuotaHeaderPrefix) {
			continue
		}
		rest := strings.TrimPrefix(lowerName, codexQuotaHeaderPrefix)
		if strings.HasPrefix(rest, "primary-") || strings.HasPrefix(rest, "secondary-") {
			continue
		}
		for _, suffix := range suffixes {
			if group := strings.TrimSuffix(rest, suffix); group != rest && group != "" {
				groups[group] = struct{}{}
				break
			}
		}
	}
	result := make([]string, 0, len(groups))
	for group := range groups {
		result = append(result, group)
	}
	sort.Strings(result)
	return result
}

func appendCodexPassiveHeaderWindow(
	windows []codexauth.PassiveUsageWindow,
	headers http.Header,
	base, scope, limitName, kind string,
	sampledAt time.Time,
) []codexauth.PassiveUsageWindow {
	prefix := base + "-" + kind + "-"
	usedPercent, ok := parseCodexHeaderFloat(headers.Get(prefix + "used-percent"))
	if !ok || !validOAuthUsedPercent(usedPercent) {
		return windows
	}
	windowMinutes, _ := parseCodexHeaderInt(headers.Get(prefix + "window-minutes"))
	if windowMinutes <= 0 {
		return windows
	}
	resetAt, _ := parseCodexHeaderInt(headers.Get(prefix + "reset-at"))
	if resetAt > 1e11 {
		resetAt /= 1000
	}
	if resetAt <= 0 {
		if resetAfter, ok := parseCodexHeaderInt(headers.Get(prefix + "reset-after-seconds")); ok && resetAfter > 0 {
			resetAt = sampledAt.Unix() + resetAfter
		}
	}
	return append(windows, codexauth.PassiveUsageWindow{
		Scope:              strings.ToLower(strings.TrimSpace(scope)),
		LimitName:          strings.TrimSpace(limitName),
		Kind:               kind,
		UsedPercent:        usedPercent,
		LimitWindowSeconds: windowMinutes * 60,
		ResetAt:            max(resetAt, 0),
		SampledAt:          sampledAt.UTC().Format(time.RFC3339Nano),
	})
}

func cloneCodexQuotaHeaders(headers http.Header) http.Header {
	cloned := make(http.Header)
	for name, values := range headers {
		if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(name)), codexQuotaHeaderPrefix) && !strings.EqualFold(strings.TrimSpace(name), "Retry-After") {
			continue
		}
		cloned[name] = append([]string(nil), values...)
	}
	return cloned
}

func parseCodexHeaderFloat(raw string) (float64, bool) {
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	return value, true
}

func parseCodexHeaderInt(raw string) (int64, bool) {
	value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}

func codexPassiveUsageSummary(credential *codexauth.Credential) *oauthUsageSummary {
	if credential == nil || credential.PassiveUsage == nil || len(credential.PassiveUsage.Windows) == 0 {
		return nil
	}
	summary := &oauthUsageSummary{
		Provider: codexauth.ChannelType,
		PlanType: strings.TrimSpace(credential.PlanType),
		Windows:  make([]oauthUsageWindow, 0, len(credential.PassiveUsage.Windows)),
	}
	for _, window := range credential.PassiveUsage.Windows {
		if !validOAuthUsedPercent(window.UsedPercent) {
			continue
		}
		sampledAt, _ := time.Parse(time.RFC3339Nano, strings.TrimSpace(window.SampledAt))
		usedPercent := window.UsedPercent
		summary.Windows = append(summary.Windows, oauthUsageWindow{
			LimitName:          window.LimitName,
			Kind:               window.Kind,
			UsedPercent:        usedPercent,
			RemainingPercent:   100 - usedPercent,
			LimitWindowSeconds: window.LimitWindowSeconds,
			ResetAt:            window.ResetAt,
			SampledAt:          sampledAt,
		})
	}
	if len(summary.Windows) == 0 {
		return nil
	}
	return summary
}
