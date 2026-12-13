package sql_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/storage"
	sqlstore "ccLoad/internal/storage/sql"
	"ccLoad/internal/util"

	_ "modernc.org/sqlite"
)

func TestConfig_CreateAndGet(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	store, err := storage.CreateSQLiteStore(filepath.Join(tmp, "config.db"))
	if err != nil {
		t.Fatalf("create sqlite store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()

	// 创建渠道
	cfg := &model.Config{
		Name:                          `test-channel "with quotes"`,
		ScheduledCheckEnabled:         true,
		ScheduledCheckIntervalMinutes: 37,
		ScheduledCheckStartTime:       "08:30",
		URLs: model.ChannelURLs{
			{URL: "https://api.openai.com", Protocols: []string{"openai", "codex"}},
			{URL: "https://api.openai.com/v1/responses", Exact: true, Protocols: []string{"codex"}},
		},
		Priority:                10,
		Enabled:                 true,
		Websockets:              true,
		ProtocolTransformMode:   model.ProtocolTransformModeLocal,
		RetryOtherKeysOnFailure: true,
		SameChannelRetries:      2,
		Weight:                  7,
		AvailableTimeStart:      "22:00",
		AvailableTimeEnd:        "08:00",
		RPMLimit:                60,
		MaxConcurrency:          3,
		ModelEntries: []model.ModelEntry{
			{Model: "model, with, commas"},
			{Model: `model"with"quotes`},
		},
		CooldownDetectionRules: &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
			Enabled: true, Name: "Rate limit", Priority: 0, StatusCodes: []int{429},
			Scope: model.CooldownScopeKey, Mode: model.CooldownModeFixed, CooldownSeconds: 90,
		}}},
	}
	created, err := store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("create config: %v", err)
	}
	if created.ID == 0 {
		t.Error("expected non-zero ID")
	}
	if created.ScheduledCheckIntervalMinutes != 37 || created.ScheduledCheckStartTime != "08:30" {
		t.Fatalf("schedule not persisted: %+v", created)
	}

	// 获取渠道
	got, err := store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	if got.Name != cfg.Name {
		t.Errorf("name: got %q, want %q", got.Name, cfg.Name)
	}
	if urls := got.GetURLs(); len(urls) != 2 || urls[0] != "https://api.openai.com" || urls[1] != "https://api.openai.com/v1/responses#" {
		t.Errorf("urls: got %v", urls)
	}
	if len(got.URLs[0].Protocols) != 2 || got.URLs[0].Protocols[0] != "openai" || got.URLs[1].Protocols[0] != "codex" {
		t.Errorf("URL protocols: got %+v", got.URLs)
	}
	if got.Priority != 10 {
		t.Errorf("priority: got %d, want %d", got.Priority, 10)
	}
	if !got.Enabled {
		t.Error("expected enabled=true")
	}
	if !got.Websockets {
		t.Error("expected websockets=true")
	}
	if got.GetProtocolTransformMode() != model.ProtocolTransformModeLocal {
		t.Fatalf("protocol_transform_mode=%q, want local", got.GetProtocolTransformMode())
	}
	if !got.RetryOtherKeysOnFailure {
		t.Error("expected retry_other_keys_on_failure=true")
	}
	if got.SameChannelRetries != 2 {
		t.Errorf("same_channel_retries: got %d, want 2", got.SameChannelRetries)
	}
	if got.Weight != 7 {
		t.Errorf("weight: got %d, want 7", got.Weight)
	}
	if got.AvailableTimeStart != "22:00" || got.AvailableTimeEnd != "08:00" {
		t.Errorf("available time: got %q-%q, want 22:00-08:00", got.AvailableTimeStart, got.AvailableTimeEnd)
	}
	if got.RPMLimit != 60 {
		t.Errorf("rpm_limit: got %d, want 60", got.RPMLimit)
	}
	if got.MaxConcurrency != 3 {
		t.Errorf("max_concurrency: got %d, want 3", got.MaxConcurrency)
	}
	if len(got.ModelEntries) != len(cfg.ModelEntries) {
		t.Fatalf("model entries count: got %d, want %d", len(got.ModelEntries), len(cfg.ModelEntries))
	}
	for i, entry := range got.ModelEntries {
		if entry.Model != cfg.ModelEntries[i].Model {
			t.Errorf("model entry %d: got %q, want %q", i, entry.Model, cfg.ModelEntries[i].Model)
		}
	}
	if got.CooldownDetectionRules == nil || len(got.CooldownDetectionRules.Rules) != 1 {
		t.Fatalf("cooldown detection rules = %#v, want one persisted rule", got.CooldownDetectionRules)
	}
	rule := got.CooldownDetectionRules.Rules[0]
	if !rule.Enabled || rule.Name != "Rate limit" || rule.Priority != 0 || rule.Scope != model.CooldownScopeKey || rule.Mode != model.CooldownModeFixed || rule.CooldownSeconds != 90 {
		t.Fatalf("persisted cooldown detection rule = %#v", rule)
	}

	// 获取不存在的渠道
	_, err = store.GetConfig(ctx, 99999)
	if err == nil {
		t.Error("expected error for non-existent config")
	}
}

func TestConfig_OAuthCredentialRoundTripAndPrivateJSON(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	ctx := context.Background()
	credential := `{"type":"codex","access_token":"at-secret","refresh_token":"rt-secret","expired":"2030-01-01T00:00:00Z"}`

	created, err := store.CreateConfig(ctx, &model.Config{
		Name: "codex-user@example.com", AuthType: model.AuthTypeCodexOAuth,
		OAuthCredential: credential, URLs: model.ChannelURLs{{URL: "https://chatgpt.com/backend-api/codex", Protocols: []string{"codex"}}},
		Websockets: true, Enabled: true, ModelEntries: []model.ModelEntry{{Model: "gpt-5"}},
	})
	if err != nil {
		t.Fatalf("CreateConfig() error = %v", err)
	}
	if created.GetAuthType() != model.AuthTypeCodexOAuth || created.OAuthCredential != credential || !created.Websockets {
		t.Fatalf("created Codex channel = %#v", created)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "forbidden"}}); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("CreateAPIKeysBatch() error = %v, want read-only rejection", err)
	}
	raw, err := json.Marshal(created)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if strings.Contains(string(raw), "at-secret") || strings.Contains(string(raw), "rt-secret") || strings.Contains(string(raw), "oauth_credential") {
		t.Fatalf("admin JSON leaked credential: %s", raw)
	}

	updatedCredential := `{"type":"codex","access_token":"new-at","refresh_token":"new-rt","expired":"2031-01-01T00:00:00Z"}`
	updated, err := store.CompareAndSwapOAuthCredential(ctx, created.ID, model.AuthTypeCodexOAuth, credential, updatedCredential)
	if err != nil || !updated {
		t.Fatalf("CompareAndSwapOAuthCredential() = (%v, %v), want (true, nil)", updated, err)
	}
	updated, err = store.CompareAndSwapOAuthCredential(ctx, created.ID, model.AuthTypeCodexOAuth, updatedCredential, updatedCredential)
	if err != nil || !updated {
		t.Fatalf("same-value CompareAndSwapOAuthCredential() = (%v, %v), want (true, nil)", updated, err)
	}
	staleCredential := `{"type":"codex","access_token":"stale-at","refresh_token":"stale-rt","expired":"2032-01-01T00:00:00Z"}`
	caseChangedExpected := strings.Replace(updatedCredential, "new-at", "NEW-AT", 1)
	updated, err = store.CompareAndSwapOAuthCredential(ctx, created.ID, model.AuthTypeCodexOAuth, caseChangedExpected, staleCredential)
	if err != nil || updated {
		t.Fatalf("case-changed CompareAndSwapOAuthCredential() = (%v, %v), want (false, nil)", updated, err)
	}
	updated, err = store.CompareAndSwapOAuthCredential(ctx, created.ID, model.AuthTypeCodexOAuth, updatedCredential+" ", staleCredential)
	if err != nil || updated {
		t.Fatalf("space-suffixed CompareAndSwapOAuthCredential() = (%v, %v), want (false, nil)", updated, err)
	}
	updated, err = store.CompareAndSwapOAuthCredential(ctx, created.ID, model.AuthTypeCodexOAuth, credential, staleCredential)
	if err != nil || updated {
		t.Fatalf("stale CompareAndSwapOAuthCredential() = (%v, %v), want (false, nil)", updated, err)
	}
	updated, err = store.CompareAndSwapOAuthCredential(ctx, created.ID, model.AuthTypeAntigravityOAuth, updatedCredential, staleCredential)
	if err != nil || updated {
		t.Fatalf("wrong provider CompareAndSwapOAuthCredential() = (%v, %v), want (false, nil)", updated, err)
	}
	updated, err = store.CompareAndSwapOAuthCredential(ctx, created.ID+99999, model.AuthTypeCodexOAuth, updatedCredential, staleCredential)
	if err != nil || updated {
		t.Fatalf("missing channel CompareAndSwapOAuthCredential() = (%v, %v), want (false, nil)", updated, err)
	}
	got, err := store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetConfig() error = %v", err)
	}
	if got.OAuthCredential != updatedCredential {
		t.Fatalf("credential=%q, want updated payload", got.OAuthCredential)
	}
	if _, err := store.CompareAndSwapOAuthCredential(ctx, created.ID, model.AuthTypeAPIKey, updatedCredential, staleCredential); err == nil {
		t.Fatal("CompareAndSwapOAuthCredential() accepted API key auth type")
	}
	if _, err := store.CompareAndSwapOAuthCredential(ctx, created.ID, model.AuthTypeCodexOAuth, "", staleCredential); err == nil {
		t.Fatal("CompareAndSwapOAuthCredential() accepted empty expected credential")
	}
	if _, err := store.CompareAndSwapOAuthCredential(ctx, created.ID, model.AuthTypeCodexOAuth, updatedCredential, ""); err == nil {
		t.Fatal("CompareAndSwapOAuthCredential() accepted empty next credential")
	}
}

func TestConfig_DisableOAuthChannelIfCredentialMatches(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	ctx := context.Background()
	original := `{"type":"codex","access_token":"rejected-at","refresh_token":"rejected-rt"}`
	created, err := store.CreateConfig(ctx, &model.Config{
		Name: "rejected-codex", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: original,
		URLs:    model.ChannelURLs{{URL: "https://example.com", Protocols: []string{"codex"}}},
		Enabled: true, ModelEntries: []model.ModelEntry{{Model: "gpt-test"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetChannelCooldown(ctx, created.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	disabled, err := store.DisableOAuthChannelIfCredentialMatches(
		ctx, created.ID, model.AuthTypeCodexOAuth, original+" ",
	)
	if err != nil || disabled {
		t.Fatalf("stale disable = (%v, %v), want (false, nil)", disabled, err)
	}
	current, err := store.GetConfig(ctx, created.ID)
	if err != nil || !current.Enabled || current.CooldownUntil == 0 {
		t.Fatalf("stale disable changed channel: config=%+v err=%v", current, err)
	}

	disabled, err = store.DisableOAuthChannelIfCredentialMatches(
		ctx, created.ID, model.AuthTypeCodexOAuth, original,
	)
	if err != nil || !disabled {
		t.Fatalf("matching disable = (%v, %v), want (true, nil)", disabled, err)
	}
	current, err = store.GetConfig(ctx, created.ID)
	if err != nil || current.Enabled || current.CooldownUntil != 0 || current.CooldownDurationMs != 0 {
		t.Fatalf("matching disable did not clear availability state: config=%+v err=%v", current, err)
	}

	if _, err := store.UpdateChannelEnabled(ctx, created.ID, true); err != nil {
		t.Fatal(err)
	}
	renewed := `{"type":"codex","access_token":"renewed-at","refresh_token":"renewed-rt"}`
	swapped, err := store.CompareAndSwapOAuthCredential(
		ctx, created.ID, model.AuthTypeCodexOAuth, original, renewed,
	)
	if err != nil || !swapped {
		t.Fatalf("renew credential = (%v, %v), want (true, nil)", swapped, err)
	}
	disabled, err = store.DisableOAuthChannelIfCredentialMatches(
		ctx, created.ID, model.AuthTypeCodexOAuth, original,
	)
	if err != nil || disabled {
		t.Fatalf("old snapshot disable after renewal = (%v, %v), want (false, nil)", disabled, err)
	}
	current, err = store.GetConfig(ctx, created.ID)
	if err != nil || !current.Enabled || current.OAuthCredential != renewed {
		t.Fatalf("old snapshot disabled renewed credential: config=%+v err=%v", current, err)
	}
	if err := store.SetChannelCooldown(ctx, created.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	staleSnapshot := snapshot.Clone()
	staleSnapshot.URLs = model.ChannelURLs{{URL: "https://edited.example.com", Protocols: []string{"codex"}}}
	disabled, err = store.DisableConfigIfOAuthSnapshotMatches(ctx, staleSnapshot)
	if err != nil || disabled {
		t.Fatalf("stale snapshot disable = (%v, %v), want (false, nil)", disabled, err)
	}
	disabled, err = store.DisableConfigIfOAuthSnapshotMatches(ctx, snapshot)
	if err != nil || !disabled {
		t.Fatalf("matching snapshot disable = (%v, %v), want (true, nil)", disabled, err)
	}
	current, err = store.GetConfig(ctx, created.ID)
	if err != nil || current.Enabled || current.CooldownUntil != 0 || current.CooldownDurationMs != 0 {
		t.Fatalf("matching snapshot did not disable channel: config=%+v err=%v", current, err)
	}

	if _, err := store.DisableOAuthChannelIfCredentialMatches(
		ctx, created.ID, model.AuthTypeAPIKey, renewed,
	); err == nil {
		t.Fatal("DisableOAuthChannelIfCredentialMatches() accepted API key auth type")
	}
}

/**
 * @brief 验证 Antigravity 账号停用状态重开数据库后仍生效，并保留 OAuth 凭证供后续刷新或重新授权。
 * @param t 测试上下文。
 */
func TestConfig_DisabledAntigravityOAuthPersists(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "antigravity-disabled.db")
	store, err := storage.CreateSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	credential := `{"type":"antigravity","access_token":"at","refresh_token":"rt","expired":"2031-01-01T00:00:00Z"}`
	created, err := store.CreateConfig(ctx, &model.Config{
		Name: "tos-disabled", AuthType: model.AuthTypeAntigravityOAuth, OAuthCredential: credential,
		URLs:    model.ChannelURLs{{URL: "https://example.com", Protocols: []string{"gemini"}}},
		Enabled: true, ModelEntries: []model.ModelEntry{{Model: "gemini-test"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetChannelCooldown(ctx, created.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if disabled, err := store.DisableOAuthChannelIfCredentialMatches(ctx, created.ID, model.AuthTypeAntigravityOAuth, credential); err != nil || !disabled {
		t.Fatalf("disable=(%v, %v), want (true, nil)", disabled, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := storage.CreateSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	store = reopened
	current, err := store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Enabled || current.OAuthCredential != credential || current.CooldownUntil != 0 || current.CooldownDurationMs != 0 {
		t.Fatalf("reopened disabled channel: %+v", current)
	}
	available, err := store.GetEnabledChannelsByModel(ctx, "gemini-test")
	if err != nil || len(available) != 0 {
		t.Fatalf("disabled channel available after reopen: channels=%v err=%v", available, err)
	}
}

func TestConfig_CreateWithExistingExplicitOAuthIDCannotReplaceCredential(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	winner := `{"type":"codex","access_token":"at-winner","refresh_token":"rt-winner","expired":"2031-01-01T00:00:00Z"}`
	created, err := store.CreateConfig(ctx, &model.Config{
		Name: "codex-explicit", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: winner,
		URLs:    model.ChannelURLs{{URL: "https://example.com", Protocols: []string{"codex"}}},
		Enabled: true, ModelEntries: []model.ModelEntry{{Model: "gpt-test"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.CreateConfig(ctx, &model.Config{
		ID: created.ID, Name: created.Name, AuthType: model.AuthTypeCodexOAuth,
		OAuthCredential: `{"type":"codex","access_token":"at-stale","refresh_token":"rt-stale","expired":"2032-01-01T00:00:00Z"}`,
		URLs:            model.ChannelURLs{{URL: "https://stale.example.com", Protocols: []string{"codex"}}},
		Enabled:         true, ModelEntries: []model.ModelEntry{{Model: "gpt-stale"}},
	})
	if err == nil {
		t.Fatal("CreateConfig() replaced an existing OAuth channel by explicit ID")
	}
	persisted, err := store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.OAuthCredential != winner {
		t.Fatalf("OAuth credential = %q, want CAS winner", persisted.OAuthCredential)
	}
}

func TestConfig_DeleteConfigIfOAuthSnapshotMatches(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	original := `{"type":"codex","access_token":"old-at","refresh_token":"old-rt"}`
	created, err := store.CreateConfig(ctx, &model.Config{
		Name: "conditional-oauth-delete", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: original,
		URLs:    model.ChannelURLs{{URL: "https://example.com", Protocols: []string{"codex"}}},
		Enabled: true, ModelEntries: []model.ModelEntry{{Model: "gpt-test"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	staleSnapshot := created.Clone()
	staleSnapshot.OAuthCredential = original + " "
	deleted, err := store.DeleteConfigIfOAuthSnapshotMatches(ctx, staleSnapshot)
	if err != nil || deleted {
		t.Fatalf("stale conditional delete = (%v, %v), want (false, nil)", deleted, err)
	}
	if _, err := store.GetConfig(ctx, created.ID); err != nil {
		t.Fatalf("stale cleanup deleted current channel: %v", err)
	}

	updated := `{"type":"codex","access_token":"new-at","refresh_token":"new-rt"}`
	if swapped, err := store.CompareAndSwapOAuthCredential(
		ctx, created.ID, model.AuthTypeCodexOAuth, original, updated,
	); err != nil || !swapped {
		t.Fatalf("credential update = (%v, %v)", swapped, err)
	}
	deleted, err = store.DeleteConfigIfOAuthSnapshotMatches(ctx, created)
	if err != nil || deleted {
		t.Fatalf("old snapshot conditional delete = (%v, %v), want (false, nil)", deleted, err)
	}
	updatedSnapshot, err := store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	beforeEdit := updatedSnapshot.Clone()
	updatedSnapshot.URLs = model.ChannelURLs{{URL: "https://healthy.example.com", Protocols: []string{"codex"}}}
	updatedSnapshot.ModelEntries = []model.ModelEntry{{Model: "gpt-next"}}
	if _, err := store.UpdateConfig(ctx, created.ID, updatedSnapshot); err != nil {
		t.Fatal(err)
	}
	deleted, err = store.DeleteConfigIfOAuthSnapshotMatches(ctx, beforeEdit)
	if err != nil || deleted {
		t.Fatalf("edited routing snapshot conditional delete = (%v, %v), want (false, nil)", deleted, err)
	}
	updatedSnapshot, err = store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	deleted, err = store.DeleteConfigIfOAuthSnapshotMatches(ctx, updatedSnapshot)
	if err != nil || !deleted {
		t.Fatalf("matching conditional delete = (%v, %v), want (true, nil)", deleted, err)
	}
	if _, err := store.GetConfig(ctx, created.ID); err == nil {
		t.Fatal("matching conditional delete kept the channel")
	}
}

func TestConfig_CreateWithExplicitIDRejectsOAuthAcrossExistingAPIKey(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	created, err := store.CreateConfig(ctx, &model.Config{
		Name: "api-key-winner", AuthType: model.AuthTypeAPIKey,
		URLs: model.ChannelURLs{{URL: "https://api-key.example.com"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.CreateConfig(ctx, &model.Config{
		ID: created.ID, Name: "oauth-stale", AuthType: model.AuthTypeCodexOAuth,
		OAuthCredential: `{"type":"codex","access_token":"at-stale","refresh_token":"rt-stale","expired":"2031-01-01T00:00:00Z"}`,
		URLs:            model.ChannelURLs{{URL: "https://oauth.example.com", Protocols: []string{"codex"}}},
		Enabled:         true,
	})
	if err == nil {
		t.Fatal("CreateConfig() replaced an existing API-key channel with incoming OAuth state")
	}
	persisted, err := store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.AuthType != model.AuthTypeAPIKey || persisted.Name != "api-key-winner" || persisted.OAuthCredential != "" {
		t.Fatalf("persisted config = %#v, want original API-key channel", persisted)
	}
}

func TestConfig_ListConfigs(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)

	ctx := context.Background()

	// 创建多个渠道
	for i := 1; i <= 3; i++ {
		cfg := &model.Config{
			Name:     fmt.Sprintf("channel-%c", rune('A'+i-1)),
			URLs:     model.ChannelURLs{{URL: "https://api.example.com"}},
			Priority: i * 10,
			Enabled:  true,
			ModelEntries: []model.ModelEntry{
				{Model: fmt.Sprintf("model-%c", rune('a'+i-1))},
			},
		}
		if _, err := store.CreateConfig(ctx, cfg); err != nil {
			t.Fatalf("create config %d: %v", i, err)
		}
	}

	// 列出所有渠道
	configs, err := store.ListConfigs(ctx)
	if err != nil {
		t.Fatalf("list configs: %v", err)
	}
	if len(configs) != 3 {
		t.Errorf("expected 3 configs, got %d", len(configs))
	}
	for _, cfg := range configs {
		if cfg.GetProtocolTransformMode() != model.ProtocolTransformModeAuto {
			t.Fatalf("channel %d protocol_transform_mode=%q, want auto", cfg.ID, cfg.GetProtocolTransformMode())
		}
	}

	// 验证按优先级降序排列
	for i := 1; i < len(configs); i++ {
		if configs[i-1].Priority < configs[i].Priority {
			t.Errorf("configs not sorted by priority DESC: %d < %d",
				configs[i-1].Priority, configs[i].Priority)
		}
	}
}

func TestConfig_UpdateChannelEnabledOnlyTouchesEnabled(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	ctx := context.Background()

	created, err := store.CreateConfig(ctx, &model.Config{
		Name:     "toggle-only",
		URLs:     model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority: 42,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "gemini-2.5-pro", RedirectModel: "gemini-2.5-pro"},
			{Model: "gemini-2.5-flash", RedirectModel: "flash-upstream"},
		},
	})
	if err != nil {
		t.Fatalf("create config: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID:   created.ID,
		KeyIndex:    0,
		APIKey:      "sk-toggle",
		KeyStrategy: model.KeyStrategyRoundRobin,
	}}); err != nil {
		t.Fatalf("create api key: %v", err)
	}

	updated, err := store.UpdateChannelEnabled(ctx, created.ID, false)
	if err != nil {
		t.Fatalf("update enabled: %v", err)
	}
	if updated.Enabled {
		t.Fatalf("updated response should be disabled")
	}

	got, err := store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	if got.Enabled {
		t.Fatalf("stored channel should be disabled")
	}
	if got.Name != created.Name || got.GetURLs()[0] != created.GetURLs()[0] || got.Priority != created.Priority {
		t.Fatalf("non-enabled fields changed: got=%+v want=%+v", got, created)
	}
	if len(got.ModelEntries) != 2 || got.ModelEntries[1].RedirectModel != "flash-upstream" {
		t.Fatalf("model entries changed: %#v", got.ModelEntries)
	}

	keys, err := store.GetAPIKeys(ctx, created.ID)
	if err != nil {
		t.Fatalf("get api keys: %v", err)
	}
	if len(keys) != 1 || keys[0].APIKey != "sk-toggle" || keys[0].KeyStrategy != model.KeyStrategyRoundRobin {
		t.Fatalf("api keys changed: %#v", keys)
	}
}

func TestConfig_UpdateConfig(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	store, err := storage.CreateSQLiteStore(filepath.Join(tmp, "update.db"))
	if err != nil {
		t.Fatalf("create sqlite store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()

	// 创建渠道
	cfg := &model.Config{
		Name:     "original-name",
		URLs:     model.ChannelURLs{{URL: "https://old.api.com"}},
		Priority: 1,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "old-model"},
		},
	}
	created, err := store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("create config: %v", err)
	}

	// 更新渠道
	created.Name = "updated-name"
	created.URLs = model.ChannelURLs{{URL: "https://new.api.com"}}
	created.Priority = 100
	created.Enabled = false
	created.RetryOtherKeysOnFailure = true
	created.ModelEntries = []model.ModelEntry{
		{Model: "new-model-1"},
		{Model: "new-model-2"},
	}
	created.CooldownDetectionRules = &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
		Enabled: true, Name: "Reset time", Priority: 0, MessagePattern: `reset at (?P<until>\d{4}-\d{2}-\d{2})`,
		Scope: model.CooldownScopeChannel, Mode: model.CooldownModeResetTime,
		TimeCapture: "until", TimeFormat: model.CooldownTimeFormatDateTime, TimeLayout: "2006-01-02", Timezone: "UTC",
	}}}

	if _, err := store.UpdateConfig(ctx, created.ID, created); err != nil {
		t.Fatalf("update config: %v", err)
	}

	// 验证更新
	got, err := store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatalf("get config after update: %v", err)
	}
	if got.Name != "updated-name" {
		t.Errorf("name: got %q, want %q", got.Name, "updated-name")
	}
	if urls := got.GetURLs(); len(urls) != 1 || urls[0] != "https://new.api.com" {
		t.Errorf("urls: got %v, want [https://new.api.com]", urls)
	}
	if got.Priority != 100 {
		t.Errorf("priority: got %d, want %d", got.Priority, 100)
	}
	if got.Enabled {
		t.Error("expected enabled=false")
	}
	if !got.RetryOtherKeysOnFailure {
		t.Error("expected retry_other_keys_on_failure=true")
	}
	if len(got.ModelEntries) != 2 {
		t.Errorf("model entries count: got %d, want 2", len(got.ModelEntries))
	}
	if got.CooldownDetectionRules == nil || len(got.CooldownDetectionRules.Rules) != 1 || got.CooldownDetectionRules.Rules[0].Mode != model.CooldownModeResetTime || got.CooldownDetectionRules.Rules[0].TimeFormat != model.CooldownTimeFormatDateTime {
		t.Fatalf("updated cooldown detection rules = %#v", got.CooldownDetectionRules)
	}
}

func TestConfig_DeleteConfig(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	store, err := storage.CreateSQLiteStore(filepath.Join(tmp, "delete.db"))
	if err != nil {
		t.Fatalf("create sqlite store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()

	// 创建渠道
	cfg := &model.Config{
		Name:     "to-delete",
		URLs:     model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority: 1,
		Enabled:  true,
	}
	created, err := store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("create config: %v", err)
	}
	other, err := store.CreateConfig(ctx, &model.Config{
		Name:    "keep-channel",
		URLs:    model.ChannelURLs{{URL: "https://keep.example.com"}},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("create other config: %v", err)
	}

	allowToken := &model.AuthToken{
		Token:                  "delete-config-allow-token",
		Description:            "allow restriction",
		IsActive:               true,
		AllowedChannelIDs:      []int64{created.ID, other.ID},
		ChannelRestrictionMode: model.ChannelRestrictionModeAllow,
	}
	allowOnlyToken := &model.AuthToken{
		Token:                  "delete-config-allow-only-token",
		Description:            "allow only deleted channel",
		IsActive:               true,
		AllowedChannelIDs:      []int64{created.ID},
		ChannelRestrictionMode: model.ChannelRestrictionModeAllow,
	}
	denyToken := &model.AuthToken{
		Token:                  "delete-config-deny-token",
		Description:            "deny restriction",
		IsActive:               true,
		AllowedChannelIDs:      []int64{created.ID},
		ChannelRestrictionMode: model.ChannelRestrictionModeDeny,
	}
	for _, token := range []*model.AuthToken{allowToken, allowOnlyToken, denyToken} {
		if err := store.CreateAuthToken(ctx, token); err != nil {
			t.Fatalf("create auth token %q: %v", token.Description, err)
		}
	}

	// 删除渠道
	if err := store.DeleteConfig(ctx, created.ID); err != nil {
		t.Fatalf("delete config: %v", err)
	}

	// 验证已删除
	_, err = store.GetConfig(ctx, created.ID)
	if err == nil {
		t.Error("expected error after delete")
	}

	storedAllow, err := store.GetAuthToken(ctx, allowToken.ID)
	if err != nil {
		t.Fatalf("get allow token after delete: %v", err)
	}
	if !slices.Equal(storedAllow.AllowedChannelIDs, []int64{other.ID}) {
		t.Fatalf("allow token channel ids=%v, want [%d]", storedAllow.AllowedChannelIDs, other.ID)
	}
	storedAllowOnly, err := store.GetAuthToken(ctx, allowOnlyToken.ID)
	if err != nil {
		t.Fatalf("get allow-only token after delete: %v", err)
	}
	if storedAllowOnly.IsActive {
		t.Fatal("allow-only token must be disabled after its last allowed channel is deleted")
	}
	if len(storedAllowOnly.AllowedChannelIDs) != 0 {
		t.Fatalf("allow-only token channel ids=%v, want empty", storedAllowOnly.AllowedChannelIDs)
	}
	storedDeny, err := store.GetAuthToken(ctx, denyToken.ID)
	if err != nil {
		t.Fatalf("get deny token after delete: %v", err)
	}
	if len(storedDeny.AllowedChannelIDs) != 0 {
		t.Fatalf("deny token channel ids=%v, want empty", storedDeny.AllowedChannelIDs)
	}
	if storedDeny.ChannelRestrictionMode != model.ChannelRestrictionModeDeny {
		t.Fatalf("deny token mode=%q, want deny", storedDeny.ChannelRestrictionMode)
	}
	if !storedDeny.IsActive {
		t.Fatal("deny token must remain active after its only denied channel is deleted")
	}
	denyRestriction, err := storedDeny.ChannelRestriction()
	if err != nil {
		t.Fatalf("build deny restriction: %v", err)
	}
	if !denyRestriction.Allows(other.ID) {
		t.Fatalf("deny token must allow remaining channel %d", other.ID)
	}
}

func TestConfig_DeleteConfig_RemovesLogsAndDebugLogs(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	store, err := storage.CreateSQLiteStore(filepath.Join(tmp, "delete-logs.db"))
	if err != nil {
		t.Fatalf("create sqlite store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	created, err := store.CreateConfig(ctx, &model.Config{
		Name:    "delete-with-logs",
		URLs:    model.ChannelURLs{{URL: "https://api.example.com"}},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("create config: %v", err)
	}

	now := time.Now()
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{{
		Time:       model.JSONTime{Time: now},
		Model:      "model-1",
		ChannelID:  created.ID,
		StatusCode: 200,
		DebugData: &model.DebugLogEntry{
			CreatedAt:   now.Unix(),
			ReqMethod:   "POST",
			ReqURL:      "https://api.example.com/v1/messages",
			ReqHeaders:  "{}",
			ReqBody:     []byte(`{"model":"model-1"}`),
			RespStatus:  200,
			RespHeaders: "{}",
			RespBody:    []byte(`{"ok":true}`),
		},
	}}); err != nil {
		t.Fatalf("add log with debug data: %v", err)
	}

	logs, err := store.ListLogsRange(ctx, now.Add(-time.Minute), now.Add(time.Minute), 10, 0, nil)
	if err != nil {
		t.Fatalf("list logs before delete: %v", err)
	}
	if len(logs) != 1 {
		t.Fatalf("expected 1 log before delete, got %d", len(logs))
	}
	logID := logs[0].ID
	debugLog, err := store.GetDebugLogByLogID(ctx, logID)
	if err != nil {
		t.Fatalf("get debug log before delete: %v", err)
	}
	if debugLog == nil {
		t.Fatalf("expected debug log before delete")
	}

	if err := store.DeleteConfig(ctx, created.ID); err != nil {
		t.Fatalf("delete config: %v", err)
	}

	channelID := created.ID
	_, count, err := store.ListLogsRangeWithCount(ctx, now.Add(-time.Minute), now.Add(time.Minute), 1, 0, &model.LogFilter{ChannelID: &channelID})
	if err != nil {
		t.Fatalf("count logs after delete: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected channel logs removed, got %d", count)
	}
	debugLog, err = store.GetDebugLogByLogID(ctx, logID)
	if err != nil {
		t.Fatalf("get debug log after delete: %v", err)
	}
	if debugLog != nil {
		t.Fatalf("expected debug log removed after deleting channel")
	}
}

func TestLog_AddLogAndBatchAddLogs_IgnoreDeletedChannel(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	store, err := storage.CreateSQLiteStore(filepath.Join(tmp, "deleted-channel-log.db"))
	if err != nil {
		t.Fatalf("create sqlite store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	created, err := store.CreateConfig(ctx, &model.Config{
		Name:    "deleted-channel",
		URLs:    model.ChannelURLs{{URL: "https://api.example.com"}},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("create config: %v", err)
	}
	if err := store.DeleteConfig(ctx, created.ID); err != nil {
		t.Fatalf("delete config: %v", err)
	}

	now := time.Now()
	if err := store.AddLog(ctx, &model.LogEntry{
		Time:       model.JSONTime{Time: now},
		Model:      "stale-single-log",
		ChannelID:  created.ID,
		StatusCode: 200,
	}); err != nil {
		t.Fatalf("add stale single log: %v", err)
	}
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{
			Time:       model.JSONTime{Time: now},
			Model:      "stale-channel-log",
			ChannelID:  created.ID,
			StatusCode: 200,
		},
		{
			Time:       model.JSONTime{Time: now},
			Model:      "system-log",
			ChannelID:  0,
			StatusCode: 503,
		},
	}); err != nil {
		t.Fatalf("batch add logs: %v", err)
	}

	deletedChannelID := created.ID
	_, deletedCount, err := store.ListLogsRangeWithCount(ctx, now.Add(-time.Minute), now.Add(time.Minute), 1, 0, &model.LogFilter{ChannelID: &deletedChannelID})
	if err != nil {
		t.Fatalf("count deleted-channel logs: %v", err)
	}
	if deletedCount != 0 {
		t.Fatalf("deleted channel log was inserted after channel deletion: count=%d", deletedCount)
	}

	allLogs, err := store.ListLogsRange(ctx, now.Add(-time.Minute), now.Add(time.Minute), 10, 0, nil)
	if err != nil {
		t.Fatalf("list all logs: %v", err)
	}
	if len(allLogs) != 1 || allLogs[0].ChannelID != 0 {
		t.Fatalf("expected only channel_id=0 log to remain, got %+v", allLogs)
	}
}

func TestConfig_DeleteConfig_PurgesOrphanLogsWhenChannelMissing(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	store, err := storage.CreateSQLiteStore(filepath.Join(tmp, "orphan-channel-log.db"))
	if err != nil {
		t.Fatalf("create sqlite store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	const orphanChannelID int64 = 194
	now := time.Now()
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{
			Time:       model.JSONTime{Time: now},
			Model:      "orphan-channel-log",
			ChannelID:  orphanChannelID,
			StatusCode: 200,
		},
		{
			Time:       model.JSONTime{Time: now},
			Model:      "system-log",
			ChannelID:  0,
			StatusCode: 503,
		},
	}); err != nil {
		t.Fatalf("batch add orphan logs: %v", err)
	}

	if err := store.DeleteConfig(ctx, orphanChannelID); err != nil {
		t.Fatalf("delete missing config: %v", err)
	}

	channelID := orphanChannelID
	_, count, err := store.ListLogsRangeWithCount(ctx, now.Add(-time.Minute), now.Add(time.Minute), 1, 0, &model.LogFilter{ChannelID: &channelID})
	if err != nil {
		t.Fatalf("count orphan-channel logs: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected orphan channel logs purged, got %d", count)
	}

	allLogs, err := store.ListLogsRange(ctx, now.Add(-time.Minute), now.Add(time.Minute), 10, 0, nil)
	if err != nil {
		t.Fatalf("list all logs: %v", err)
	}
	if len(allLogs) != 1 || allLogs[0].ChannelID != 0 {
		t.Fatalf("expected only channel_id=0 log to remain, got %+v", allLogs)
	}
}

func TestConfig_DeleteConfig_ImportBatchWithSameIDAcceptsLogs(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	store, err := storage.CreateSQLiteStore(filepath.Join(tmp, "restore-deleted-channel.db"))
	if err != nil {
		t.Fatalf("create sqlite store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	created, err := store.CreateConfig(ctx, &model.Config{
		Name:    "deleted-before-restore",
		URLs:    model.ChannelURLs{{URL: "https://api.example.com"}},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("create config: %v", err)
	}
	if err := store.DeleteConfig(ctx, created.ID); err != nil {
		t.Fatalf("delete config: %v", err)
	}

	imported := &model.ChannelWithKeys{
		Config: &model.Config{
			ID:      created.ID,
			Name:    "restored-channel",
			URLs:    model.ChannelURLs{{URL: "https://api-restored.example.com"}},
			Enabled: true,
			ModelEntries: []model.ModelEntry{
				{Model: "restored-model"},
			},
		},
		APIKeys: []model.APIKey{
			{KeyIndex: 0, APIKey: "sk-restored", KeyStrategy: model.KeyStrategySequential},
		},
	}
	createdCount, updatedCount, err := store.ImportChannelBatch(ctx, []*model.ChannelWithKeys{imported})
	if err != nil {
		t.Fatalf("import restored channel: %v", err)
	}
	if createdCount != 1 || updatedCount != 0 {
		t.Fatalf("import counts = (%d,%d), want (1,0)", createdCount, updatedCount)
	}

	now := time.Now()
	if err := store.AddLog(ctx, &model.LogEntry{
		Time:       model.JSONTime{Time: now},
		Model:      "restored-model",
		ChannelID:  created.ID,
		StatusCode: 200,
	}); err != nil {
		t.Fatalf("add restored channel log: %v", err)
	}

	channelID := created.ID
	_, count, err := store.ListLogsRangeWithCount(ctx, now.Add(-time.Minute), now.Add(time.Minute), 1, 0, &model.LogFilter{ChannelID: &channelID})
	if err != nil {
		t.Fatalf("count restored channel logs: %v", err)
	}
	if count != 1 {
		t.Fatalf("restored channel log count=%d, want 1", count)
	}
}

func TestConfig_DeleteConfig_AllowsRecreateWithSameIDAndKeyIndicesInMemoryStore(t *testing.T) {
	t.Parallel()

	store, err := storage.CreateSQLiteStore(":memory:")
	if err != nil {
		t.Fatalf("create sqlite store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	created, err := store.CreateConfig(ctx, &model.Config{
		Name:    "to-delete-memory",
		URLs:    model.ChannelURLs{{URL: "https://api.example.com"}},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("create config: %v", err)
	}

	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-old-0", KeyStrategy: model.KeyStrategySequential},
		{ChannelID: created.ID, KeyIndex: 1, APIKey: "sk-old-1", KeyStrategy: model.KeyStrategySequential},
	}); err != nil {
		t.Fatalf("create api keys batch: %v", err)
	}

	if err := store.DeleteConfig(ctx, created.ID); err != nil {
		t.Fatalf("delete config: %v", err)
	}

	recreated, err := store.CreateConfig(ctx, &model.Config{
		ID:      created.ID,
		Name:    "recreated-memory",
		URLs:    model.ChannelURLs{{URL: "https://api-recreated.example.com"}},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("recreate config with explicit id: %v", err)
	}

	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: recreated.ID, KeyIndex: 0, APIKey: "sk-new-0", KeyStrategy: model.KeyStrategySequential},
	}); err != nil {
		t.Fatalf("create api key after recreate: %v", err)
	}

	keys, err := store.GetAPIKeys(ctx, recreated.ID)
	if err != nil {
		t.Fatalf("get recreated api keys: %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("expected 1 recreated api key, got %d", len(keys))
	}
}

func TestConfig_GetEnabledChannelsByModel(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)

	ctx := context.Background()

	// 创建启用的渠道支持 gpt-4
	cfg1 := &model.Config{
		Name:     "gpt4-channel",
		URLs:     model.ChannelURLs{{URL: "https://api.openai.com"}},
		Priority: 10,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-4"},
			{Model: "gpt-4-turbo"},
		},
	}
	created1, err := store.CreateConfig(ctx, cfg1)
	if err != nil {
		t.Fatalf("create config 1: %v", err)
	}

	// 创建启用的渠道支持 claude
	cfg2 := &model.Config{
		Name:     "claude-channel",
		URLs:     model.ChannelURLs{{URL: "https://api.anthropic.com"}},
		Priority: 20,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "claude-3-opus"},
			{Model: "gpt-4", RedirectModel: "gpt-4-upstream", Disabled: true},
		},
	}
	created2, err := store.CreateConfig(ctx, cfg2)
	if err != nil {
		t.Fatalf("create config 2: %v", err)
	}

	// 创建禁用的渠道支持 gpt-4
	cfg3 := &model.Config{
		Name:     "disabled-channel",
		URLs:     model.ChannelURLs{{URL: "https://api.disabled.com"}},
		Priority: 30,
		Enabled:  false,
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-4"},
		},
	}
	if _, err := store.CreateConfig(ctx, cfg3); err != nil {
		t.Fatalf("create config 3: %v", err)
	}

	// 为渠道添加 API Key（需要至少有一个 key 才能被选中）
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created1.ID, KeyIndex: 0, APIKey: "sk-key1"},
	}); err != nil {
		t.Fatalf("create api keys batch for channel 1: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created2.ID, KeyIndex: 0, APIKey: "sk-key2"},
	}); err != nil {
		t.Fatalf("create api keys batch for channel 2: %v", err)
	}

	// 查询支持 gpt-4 的启用渠道
	configs, err := store.GetEnabledChannelsByModel(ctx, "gpt-4")
	if err != nil {
		t.Fatalf("get enabled channels by model: %v", err)
	}
	if len(configs) != 1 {
		t.Errorf("expected 1 enabled channel with gpt-4, got %d", len(configs))
	}
	if len(configs) > 0 && configs[0].Name != "gpt4-channel" {
		t.Errorf("expected gpt4-channel, got %s", configs[0].Name)
	}

	persisted, err := store.GetConfig(ctx, created2.ID)
	if err != nil {
		t.Fatalf("get config with disabled model: %v", err)
	}
	if len(persisted.ModelEntries) != 2 || !persisted.ModelEntries[1].Disabled {
		t.Fatalf("disabled model state not persisted: %#v", persisted.ModelEntries)
	}
	if persisted.SupportsModel("gpt-4") {
		t.Fatal("persisted disabled model must not be supported")
	}

	// 通配符查询所有启用渠道
	allConfigs, err := store.GetEnabledChannelsByModel(ctx, "*")
	if err != nil {
		t.Fatalf("get all enabled channels: %v", err)
	}
	if len(allConfigs) != 2 {
		t.Errorf("expected 2 enabled channels, got %d", len(allConfigs))
	}
}

func TestConfig_GetEnabledChannelsByModelUsesRoutingModelName(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	ctx := context.Background()

	for _, entry := range []struct {
		name  string
		model string
	}{
		{name: "thinking-suffix", model: "gpt-5.6-luna(max)"},
		{name: "unknown-suffix", model: "gpt-5.6-luna(custom)"},
		{name: "same-prefix", model: "gpt-5.6-luna-other"},
	} {
		if _, err := store.CreateConfig(ctx, &model.Config{
			Name:         entry.name,
			URLs:         model.ChannelURLs{{URL: "https://api.example.com"}},
			Enabled:      true,
			ModelEntries: []model.ModelEntry{{Model: entry.model}},
		}); err != nil {
			t.Fatalf("create %s: %v", entry.name, err)
		}
	}

	configs, err := store.GetEnabledChannelsByModel(ctx, "gpt-5.6-luna")
	if err != nil {
		t.Fatalf("GetEnabledChannelsByModel(base): %v", err)
	}
	if len(configs) != 1 || configs[0].Name != "thinking-suffix" {
		t.Fatalf("channels for routing base = %#v, want only thinking-suffix", configs)
	}
}

func TestConfig_GetEnabledChannelsIncludesCooledEnabledChannels(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	ctx := context.Background()

	cooled, err := store.CreateConfig(ctx, &model.Config{
		Name:     "cooled-enabled",
		URLs:     model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority: 100,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-4o"},
		},
	})
	if err != nil {
		t.Fatalf("create cooled config: %v", err)
	}
	if err := store.SetChannelCooldown(ctx, cooled.ID, time.Now().Add(2*time.Minute)); err != nil {
		t.Fatalf("set channel cooldown: %v", err)
	}

	disabled, err := store.CreateConfig(ctx, &model.Config{
		Name:     "disabled",
		URLs:     model.ChannelURLs{{URL: "https://disabled.example.com"}},
		Priority: 90,
		Enabled:  false,
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-4o"},
		},
	})
	if err != nil {
		t.Fatalf("create disabled config: %v", err)
	}

	assertHasOnlyCooled := func(name string, configs []*model.Config) {
		t.Helper()
		foundCooled := false
		for _, cfg := range configs {
			switch cfg.ID {
			case cooled.ID:
				foundCooled = true
			case disabled.ID:
				t.Fatalf("%s returned disabled channel: %+v", name, cfg)
			}
		}
		if !foundCooled {
			t.Fatalf("%s did not return cooled enabled channel; got %+v", name, configs)
		}
	}

	byModel, err := store.GetEnabledChannelsByModel(ctx, "gpt-4o")
	if err != nil {
		t.Fatalf("GetEnabledChannelsByModel: %v", err)
	}
	assertHasOnlyCooled("GetEnabledChannelsByModel", byModel)

	allByModel, err := store.GetEnabledChannelsByModel(ctx, "*")
	if err != nil {
		t.Fatalf("GetEnabledChannelsByModel(*): %v", err)
	}
	assertHasOnlyCooled("GetEnabledChannelsByModel(*)", allByModel)

}

func TestConfig_BatchUpdatePriority(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)

	ctx := context.Background()

	// 创建多个渠道
	var ids []int64
	for i := 1; i <= 3; i++ {
		cfg := &model.Config{
			Name:     "channel-" + string(rune('A'+i-1)),
			URLs:     model.ChannelURLs{{URL: "https://api.example.com"}},
			Priority: i,
			Enabled:  true,
		}
		created, err := store.CreateConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("create config %d: %v", i, err)
		}
		ids = append(ids, created.ID)
	}

	// 批量更新优先级
	updates := []struct {
		ID       int64
		Priority int
	}{
		{ids[0], 100},
		{ids[1], 200},
		{ids[2], 300},
	}
	if _, err := store.BatchUpdatePriority(ctx, updates); err != nil {
		t.Fatalf("batch update priority: %v", err)
	}

	// 验证更新
	for i, id := range ids {
		got, err := store.GetConfig(ctx, id)
		if err != nil {
			t.Fatalf("get config %d: %v", i, err)
		}
		expected := (i + 1) * 100
		if got.Priority != expected {
			t.Errorf("config %d priority: got %d, want %d", i, got.Priority, expected)
		}
	}
}

func TestConfig_BatchPatchConfigs(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	ctx := context.Background()
	create := func(name, mode, scheduledModel string, models []model.ModelEntry) *model.Config {
		t.Helper()
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name:                    name,
			URLs:                    model.ChannelURLs{{URL: "https://" + name + ".example.com"}},
			Priority:                7,
			Enabled:                 true,
			ProtocolTransformMode:   mode,
			ScheduledCheckEnabled:   true,
			ScheduledCheckModel:     scheduledModel,
			CostMultiplier:          1,
			DailyCostLimit:          5,
			RPMLimit:                10,
			MaxConcurrency:          2,
			ModelEntries:            models,
			RetryOtherKeysOnFailure: true,
		})
		if err != nil {
			t.Fatalf("CreateConfig(%s): %v", name, err)
		}
		return cfg
	}

	first := create("batch-first", model.ProtocolTransformModeAuto, "upstream-a", []model.ModelEntry{
		{Model: "alias-a", RedirectModel: "upstream-a", Disabled: true},
	})
	second := create("batch-second", model.ProtocolTransformModeLocal, "model-x", []model.ModelEntry{
		{Model: "model-x"},
	})
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: first.ID, KeyIndex: 0, APIKey: "sk-first", AllowedModels: []string{"alias-a"}},
		{ChannelID: second.ID, KeyIndex: 0, APIKey: "sk-second", AllowedModels: []string{"model-x"}},
	}); err != nil {
		t.Fatalf("CreateAPIKeysBatch: %v", err)
	}

	multiplier := 0.5
	priority := -12
	dailyCostLimit := 25.5
	rpmLimit := 120
	maxConcurrency := 8
	mode := model.ProtocolTransformModeLocal
	result, err := store.BatchPatchConfigs(ctx, []int64{first.ID, second.ID, first.ID, 99999}, model.BatchConfigPatch{
		Priority:              &priority,
		CostMultiplier:        &multiplier,
		DailyCostLimit:        &dailyCostLimit,
		RPMLimit:              &rpmLimit,
		MaxConcurrency:        &maxConcurrency,
		ProtocolTransformMode: &mode,
		ModelImportMode:       model.ModelImportModeAppend,
		ModelEntries: []model.ModelEntry{
			{Model: "alias-a", RedirectModel: "upstream-a"},
			{Model: "model-b", RedirectModel: "upstream-b"},
		},
	})
	if err != nil {
		t.Fatalf("BatchPatchConfigs append: %v", err)
	}
	if result.Updated != 2 || result.Unchanged != 0 || len(result.NotFound) != 1 || result.NotFound[0] != 99999 {
		t.Fatalf("unexpected append result: %+v", result)
	}

	for _, channelID := range []int64{first.ID, second.ID} {
		got, err := store.GetConfig(ctx, channelID)
		if err != nil {
			t.Fatalf("GetConfig(%d): %v", channelID, err)
		}
		if got.Priority != priority || got.DailyCostLimit != dailyCostLimit ||
			got.RPMLimit != rpmLimit || got.MaxConcurrency != maxConcurrency || got.GetProtocolTransformMode() != mode {
			t.Fatalf("channel %d advanced fields = (%v, %v, %d, %d, %q)", channelID,
				got.CostMultiplier, got.DailyCostLimit, got.RPMLimit, got.MaxConcurrency, got.GetProtocolTransformMode())
		}
		// 倍率属于凭证：api_key 渠道批量设置落到全部 Key，渠道列保持原值。
		if got.CostMultiplier != 1 {
			t.Fatalf("channel %d cost_multiplier column changed to %v, want key-level 1", channelID, got.CostMultiplier)
		}
		keys, err := store.GetAPIKeys(ctx, channelID)
		if err != nil {
			t.Fatalf("GetAPIKeys(%d): %v", channelID, err)
		}
		if len(keys) != 1 || keys[0].CostMultiplier != multiplier {
			t.Fatalf("channel %d key multiplier = %+v, want one key with %v", channelID, keys, multiplier)
		}
		if !got.RetryOtherKeysOnFailure {
			t.Fatalf("channel %d unrelated fields changed: %+v", channelID, got)
		}
		if channelID == first.ID {
			if len(got.ModelEntries) != 2 || got.ModelEntries[0].Model != "alias-a" || !got.ModelEntries[0].Disabled || got.ModelEntries[1].Model != "model-b" {
				t.Fatalf("channel %d models=%+v", channelID, got.ModelEntries)
			}
		} else if len(got.ModelEntries) != 3 || got.ModelEntries[1].Model != "alias-a" || got.ModelEntries[2].Model != "model-b" || got.ModelEntries[2].RedirectModel != "upstream-b" {
			t.Fatalf("channel %d models=%+v", channelID, got.ModelEntries)
		}
	}

	zeroRPM := 0
	limitOnlyResult, err := store.BatchPatchConfigs(ctx, []int64{first.ID}, model.BatchConfigPatch{RPMLimit: &zeroRPM})
	if err != nil {
		t.Fatalf("BatchPatchConfigs RPM only: %v", err)
	}
	if limitOnlyResult.Updated != 1 || limitOnlyResult.Unchanged != 0 {
		t.Fatalf("unexpected RPM-only result: %+v", limitOnlyResult)
	}
	firstAfterRPM, err := store.GetConfig(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if firstAfterRPM.RPMLimit != 0 || firstAfterRPM.MaxConcurrency != maxConcurrency ||
		firstAfterRPM.DailyCostLimit != dailyCostLimit || firstAfterRPM.CostMultiplier != 1 ||
		firstAfterRPM.Priority != priority {
		t.Fatalf("RPM-only patch changed unrelated limits: %+v", firstAfterRPM)
	}

	replaceResult, err := store.BatchPatchConfigs(ctx, []int64{first.ID, second.ID}, model.BatchConfigPatch{
		ModelImportMode: model.ModelImportModeReplace,
		ModelEntries:    []model.ModelEntry{{Model: "replacement"}},
	})
	if err != nil {
		t.Fatalf("BatchPatchConfigs replace: %v", err)
	}
	if replaceResult.Updated != 2 || replaceResult.Unchanged != 0 {
		t.Fatalf("unexpected replace result: %+v", replaceResult)
	}
	for _, channelID := range []int64{first.ID, second.ID} {
		got, err := store.GetConfig(ctx, channelID)
		if err != nil {
			t.Fatalf("GetConfig(%d) after replace: %v", channelID, err)
		}
		if len(got.ModelEntries) != 1 || got.ModelEntries[0].Model != "replacement" {
			t.Fatalf("channel %d replacement models=%+v", channelID, got.ModelEntries)
		}
		if got.ScheduledCheckModel != "" {
			t.Fatalf("channel %d scheduled_check_model=%q, want empty", channelID, got.ScheduledCheckModel)
		}
		keys, err := store.GetAPIKeys(ctx, channelID)
		if err != nil {
			t.Fatalf("GetAPIKeys(%d) after replace: %v", channelID, err)
		}
		if len(keys) != 1 || len(keys[0].AllowedModels) != 0 || !keys[0].ModelScopeEmpty || !keys[0].Disabled {
			t.Fatalf("channel %d key model scopes=%v, want disabled after removing every scoped model", channelID, keys)
		}
	}

	// 重复设置相同的 Key 倍率必须保持幂等，不应再次计入 Updated。
	sameMultiplier := multiplier
	unchangedMultiplier, err := store.BatchPatchConfigs(ctx, []int64{first.ID, second.ID}, model.BatchConfigPatch{
		CostMultiplier: &sameMultiplier,
	})
	if err != nil {
		t.Fatalf("BatchPatchConfigs repeated multiplier: %v", err)
	}
	if unchangedMultiplier.Updated != 0 || unchangedMultiplier.Unchanged != 2 {
		t.Fatalf("unexpected repeated multiplier result: %+v", unchangedMultiplier)
	}

	// 没有任何 Key 的 API Key 渠道没有实际受影响行，也必须报告未变化。
	empty := create("batch-empty", model.ProtocolTransformModeAuto, "", []model.ModelEntry{{Model: "empty-model"}})
	emptyResult, err := store.BatchPatchConfigs(ctx, []int64{empty.ID}, model.BatchConfigPatch{
		CostMultiplier: &sameMultiplier,
	})
	if err != nil {
		t.Fatalf("BatchPatchConfigs empty-key channel: %v", err)
	}
	if emptyResult.Updated != 0 || emptyResult.Unchanged != 1 {
		t.Fatalf("unexpected empty-key multiplier result: %+v", emptyResult)
	}

	unchanged, err := store.BatchPatchConfigs(ctx, []int64{first.ID, second.ID}, model.BatchConfigPatch{
		ModelImportMode: model.ModelImportModeReplace,
		ModelEntries:    []model.ModelEntry{{Model: "replacement"}},
	})
	if err != nil {
		t.Fatalf("BatchPatchConfigs unchanged: %v", err)
	}
	if unchanged.Updated != 0 || unchanged.Unchanged != 2 {
		t.Fatalf("unexpected unchanged result: %+v", unchanged)
	}
}

func TestConfig_UpdatePrunesAPIKeyModelScopes(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name: "prune-key-model-scopes", URLs: model.ChannelURLs{{URL: "https://api.example.com"}}, Enabled: true,
		ModelEntries: []model.ModelEntry{{Model: "model-a"}, {Model: "model-b"}, {Model: "model-c(max)"}},
	})
	if err != nil {
		t.Fatalf("CreateConfig: %v", err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "sk-restricted", AllowedModels: []string{"MODEL-A", "model-b"}, ModelScopeAuto: true},
		{ChannelID: cfg.ID, KeyIndex: 1, APIKey: "sk-unrestricted"},
		{ChannelID: cfg.ID, KeyIndex: 2, APIKey: "sk-only-removed", AllowedModels: []string{"model-b"}},
		{ChannelID: cfg.ID, KeyIndex: 3, APIKey: "sk-routing-name", AllowedModels: []string{"model-c"}},
	}); err != nil {
		t.Fatalf("CreateAPIKeysBatch: %v", err)
	}

	cfg.ModelEntries = []model.ModelEntry{{Model: "model-a"}, {Model: "model-c(max)"}}
	cfg, err = store.UpdateConfig(ctx, cfg.ID, cfg)
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	keys, err := store.GetAPIKeys(ctx, cfg.ID)
	if err != nil {
		t.Fatalf("GetAPIKeys: %v", err)
	}
	if len(keys) != 4 || !slices.Equal(keys[0].AllowedModels, []string{"MODEL-A"}) || len(keys[1].AllowedModels) != 0 ||
		len(keys[2].AllowedModels) != 0 || !keys[2].ModelScopeEmpty || !keys[2].Disabled ||
		!slices.Equal(keys[3].AllowedModels, []string{"model-c"}) || keys[3].ModelScopeEmpty {
		t.Fatalf("key model scopes after removal=%v", keys)
	}
	if !keys[0].ModelScopeAuto || keys[2].ModelScopeAuto {
		t.Fatal("pruning changed automatic or manual scope source")
	}

	if err := store.UpdateAPIKeyModelScopes(ctx, cfg.ID, map[int]model.APIKeyModelScope{
		0: {AllowedModels: []string{"dynamic-model"}},
	}); err != nil {
		t.Fatalf("UpdateAPIKeyModelScopes: %v", err)
	}
	cfg.ModelEntries = []model.ModelEntry{{Model: "*"}}
	if _, err := store.UpdateConfig(ctx, cfg.ID, cfg); err == nil || !strings.Contains(err.Error(), "wildcard model is not supported") {
		t.Fatalf("UpdateConfig wildcard error = %v, want rejection", err)
	}
}

func TestConfig_BatchPatchConfigsUpdatesOAuthModelsWithoutCredentialMutation(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	ctx := context.Background()
	credential := `{"type":"codex","access_token":"winner","refresh_token":"winner-rt"}`
	oauth, err := store.CreateConfig(ctx, &model.Config{
		Name: "batch-patch-oauth", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credential,
		URLs: model.ChannelURLs{{URL: "https://oauth.example.com"}}, Enabled: true,
		ModelEntries: []model.ModelEntry{{Model: "winner-model"}}, ScheduledCheckModel: "winner-model",
	})
	if err != nil {
		t.Fatal(err)
	}
	apiKey, err := store.CreateConfig(ctx, &model.Config{
		Name: "batch-patch-api-key", URLs: model.ChannelURLs{{URL: "https://key.example.com"}}, Enabled: true,
		ModelEntries: []model.ModelEntry{{Model: "key-model"}}, ScheduledCheckModel: "key-model",
	})
	if err != nil {
		t.Fatal(err)
	}

	result, err := store.BatchPatchConfigs(ctx, []int64{apiKey.ID, oauth.ID}, model.BatchConfigPatch{
		ModelImportMode: model.ModelImportModeReplace,
		ModelEntries:    []model.ModelEntry{{Model: "replacement-model"}},
	})
	if err != nil {
		t.Fatalf("BatchPatchConfigs: %v", err)
	}
	if result.Updated != 2 || result.Unchanged != 0 || len(result.NotFound) != 0 {
		t.Fatalf("unexpected result: %+v", result)
	}
	for _, channelID := range []int64{oauth.ID, apiKey.ID} {
		got, getErr := store.GetConfig(ctx, channelID)
		if getErr != nil {
			t.Fatal(getErr)
		}
		if len(got.ModelEntries) != 1 || got.ModelEntries[0].Model != "replacement-model" || got.ScheduledCheckModel != "" {
			t.Fatalf("channel %d model state = %+v", channelID, got)
		}
	}
	persistedOAuth, err := store.GetConfig(ctx, oauth.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !persistedOAuth.UsesCodexOAuth() || persistedOAuth.OAuthCredential != credential {
		t.Fatalf("OAuth identity changed: auth_type=%q credential=%q", persistedOAuth.GetAuthType(), persistedOAuth.OAuthCredential)
	}
}

func TestConfig_SyncOAuthConfigReplicaIsAtomicAndProviderRestricted(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	replica := store.(*sqlstore.SQLStore)
	ctx := context.Background()
	credential := `{"type":"codex","access_token":"old","refresh_token":"old-rt"}`
	created, err := store.CreateConfig(ctx, &model.Config{
		Name: "replica-old", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credential,
		URLs: model.ChannelURLs{{URL: "https://old.example.com"}}, Enabled: true,
		ModelEntries: []model.ModelEntry{{Model: "old-model"}}, ScheduledCheckModel: "old-model",
	})
	if err != nil {
		t.Fatal(err)
	}
	wrongProvider := created.Clone()
	wrongProvider.AuthType = model.AuthTypeAntigravityOAuth
	wrongProvider.OAuthCredential = `{"type":"antigravity","access_token":"wrong"}`
	if err := replica.SyncOAuthConfigReplica(ctx, wrongProvider); err == nil {
		t.Fatal("SyncOAuthConfigReplica accepted a different OAuth provider")
	}

	if _, err := replica.ExecContext(ctx, `
		CREATE TRIGGER reject_replica_model_insert
		BEFORE INSERT ON channel_models
		BEGIN
			SELECT RAISE(FAIL, 'replica models are read only');
		END
	`); err != nil {
		t.Fatal(err)
	}
	winner := created.Clone()
	winner.Name = "replica-winner"
	winner.URLs = model.ChannelURLs{{URL: "https://winner.example.com", Protocols: []string{"codex"}}}
	winner.OAuthCredential = `{"type":"codex","access_token":"winner","refresh_token":"winner-rt"}`
	winner.ModelEntries = []model.ModelEntry{{Model: "winner-model"}}
	winner.ScheduledCheckModel = "winner-model"
	if err := replica.SyncOAuthConfigReplica(ctx, winner); err == nil {
		t.Fatal("SyncOAuthConfigReplica succeeded after model persistence failed")
	}
	got, err := store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != created.Name || got.OAuthCredential != credential || !got.SupportsModel("old-model") || got.SupportsModel("winner-model") {
		t.Fatalf("failed replica sync was not atomic: %+v", got)
	}
}

func TestConfig_ModelRedirect(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)

	ctx := context.Background()

	// 创建带模型重定向的渠道
	cfg := &model.Config{
		Name:     "redirect-channel",
		URLs:     model.ChannelURLs{{URL: "https://api.example.com"}},
		Priority: 10,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-4", RedirectModel: "gpt-4-turbo"},
			{Model: "gpt-3.5-turbo"},
		},
	}
	created, err := store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("create config: %v", err)
	}

	// 验证模型重定向被保存
	got, err := store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatalf("get config: %v", err)
	}

	var foundRedirect bool
	for _, entry := range got.ModelEntries {
		if entry.Model == "gpt-4" && entry.RedirectModel == "gpt-4-turbo" {
			foundRedirect = true
			break
		}
	}
	if !foundRedirect {
		t.Error("expected to find gpt-4 -> gpt-4-turbo redirect")
	}
}

func TestConfig_ChannelManagementCompareAndSwap(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	ctx := context.Background()

	created, err := store.CreateConfig(ctx, &model.Config{
		Name: "managed-api-key", AuthType: model.AuthTypeAPIKey,
		URLs: model.ChannelURLs{{URL: "https://api.example.com"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	first := `{"kind":"channel_management","version":1,"profile":"sub2api","settings":{"base_url":"https://panel.example.com","access_token":"first-private-token"},"state":{}}`
	second := `{"kind":"channel_management","version":1,"profile":"sub2api_pro","settings":{"base_url":"https://pro.example.com","access_token":"second-private-token","daily_checkin_enabled":true,"daily_checkin_time":"08:30"},"state":{}}`

	updated, err := store.CompareAndSwapChannelManagement(ctx, created.ID, "", first)
	if err != nil || !updated {
		t.Fatalf("empty -> first CAS = (%v, %v), want (true, nil)", updated, err)
	}
	got, err := store.GetConfig(ctx, created.ID)
	if err != nil || got.OAuthCredential != first {
		t.Fatalf("first persisted envelope = (%q, %v)", got.OAuthCredential, err)
	}

	updated, err = store.CompareAndSwapChannelManagement(ctx, created.ID, first+" ", second)
	if err != nil || updated {
		t.Fatalf("non-exact expected CAS = (%v, %v), want (false, nil)", updated, err)
	}
	updated, err = store.CompareAndSwapChannelManagement(ctx, created.ID, first, second)
	if err != nil || !updated {
		t.Fatalf("replace CAS = (%v, %v), want (true, nil)", updated, err)
	}
	updated, err = store.CompareAndSwapChannelManagement(ctx, created.ID, first, "")
	if err != nil || updated {
		t.Fatalf("stale CAS = (%v, %v), want (false, nil)", updated, err)
	}
	updated, err = store.CompareAndSwapChannelManagement(ctx, created.ID, second, "")
	if err != nil || !updated {
		t.Fatalf("clear CAS = (%v, %v), want (true, nil)", updated, err)
	}
	got, err = store.GetConfig(ctx, created.ID)
	if err != nil || got.OAuthCredential != "" {
		t.Fatalf("cleared envelope = (%q, %v)", got.OAuthCredential, err)
	}

	db := store.(*sqlstore.SQLStore)
	if _, err := db.ExecContext(ctx, `UPDATE channels SET auth_type = '' WHERE id = ?`, created.ID); err != nil {
		t.Fatal(err)
	}
	updated, err = store.CompareAndSwapChannelManagement(ctx, created.ID, "", first)
	if err != nil || updated {
		t.Fatalf("legacy empty auth_type CAS = (%v, %v), want (false, nil)", updated, err)
	}

	if _, err := store.CompareAndSwapChannelManagement(ctx, created.ID, "", `{"kind":"channel_management"}`); err == nil {
		t.Fatal("CAS accepted invalid next envelope")
	}
}

/**
 * @brief 两次从同一版本开始的渠道保存只允许一个事务提交配置、模型和 Key。
 * @param t 测试上下文。
 */
func TestConfig_ChannelEditVersionConcurrentSave(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "channel-edit.db")
	store, err := storage.CreateSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	secondStore, err := storage.CreateSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = secondStore.Close() })
	const keyValue = "edit-key"
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name: "edit-source", AuthType: model.AuthTypeAPIKey, Enabled: true,
		URLs:         model.ChannelURLs{{URL: "https://example.test"}},
		ModelEntries: []model.ModelEntry{{Model: "original-model"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: cfg.ID, APIKey: keyValue, CostMultiplier: 1}}); err != nil {
		t.Fatal(err)
	}
	cfg, keys, version, err := store.GetChannelEditSnapshot(ctx, cfg.ID)
	if err != nil || len(keys) != 1 || cfg.KeyCount != 1 || len(version) != 64 {
		t.Fatalf("read edit snapshot: key_count=%d keys=%d version=%q err=%v", cfg.KeyCount, len(keys), version, err)
	}
	until := time.Now().Add(time.Hour).Truncate(time.Second)
	if err := store.SetKeyCooldown(ctx, cfg.ID, 0, until); err != nil {
		t.Fatal(err)
	}
	if err := store.SetAPIKeyDisabled(ctx, cfg.ID, 0, true); err != nil {
		t.Fatal(err)
	}
	type saveResult struct {
		name string
		err  error
	}
	start := make(chan struct{})
	results := make(chan saveResult, 2)
	for index, writer := range []storage.Store{store, secondStore} {
		go func() {
			name := fmt.Sprintf("edit-%d", index)
			next := cfg.Clone()
			next.Name = name
			next.ModelEntries = []model.ModelEntry{{Model: name}}
			editedKey := *keys[0]
			editedKey.Note = name
			editedKey.AllowedModels = []string{name}
			<-start
			_, err := writer.UpdateChannelIfEditVersion(ctx, cfg.ID, next, []*model.APIKey{&editedKey}, false, version, nil)
			results <- saveResult{name, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil {
		first, second = second, first
	}
	if first.err != nil || !errors.Is(second.err, storage.ErrChannelEditConflict) {
		t.Fatalf("concurrent saves=%v, %v; want success and edit conflict", first, second)
	}
	current, currentKeys, currentVersion, err := store.GetChannelEditSnapshot(ctx, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Name != first.name || !slices.Equal(current.GetModels(), []string{first.name}) || currentVersion == version ||
		len(currentKeys) != 1 || currentKeys[0].ID != keys[0].ID || currentKeys[0].Note != first.name ||
		!slices.Equal(currentKeys[0].AllowedModels, []string{first.name}) || currentKeys[0].CooldownUntil != until.Unix() || !currentKeys[0].Disabled {
		t.Fatalf("unexpected committed edit: channel=%s models=%v keys=%+v version_changed=%t", current.Name, current.GetModels(), currentKeys, currentVersion != version)
	}
	next := []*model.APIKey{
		{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "new-key", CostMultiplier: 1},
		{ChannelID: cfg.ID, KeyIndex: 1, APIKey: keyValue, CostMultiplier: 1},
		{ChannelID: cfg.ID, KeyIndex: 2, APIKey: keyValue, CostMultiplier: 1},
	}
	if _, err := store.UpdateChannelIfEditVersion(ctx, cfg.ID, current, next, true, currentVersion, nil); err != nil {
		t.Fatal(err)
	}
	_, replaced, _, err := store.GetChannelEditSnapshot(ctx, cfg.ID)
	if err != nil || len(replaced) != 3 || replaced[0].Disabled || !replaced[1].Disabled || replaced[2].Disabled {
		t.Fatalf("replacement did not preserve disabled state by occurrence: keys=%+v err=%v", replaced, err)
	}
}

/**
 * @brief 表单保存使用旧版本时保留并发更新的 OAuth 凭证。
 * @param t 测试上下文。
 */
func TestConfig_ChannelEditVersionOAuthRefresh(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := newTestStore(t)
	const oldCredential = `{"type":"codex","access_token":"original"}`
	const nextCredential = `{"type":"codex","access_token":"rotated"}`
	created, err := store.CreateConfig(ctx, &model.Config{
		Name: "oauth-original", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: oldCredential,
		URLs: model.ChannelURLs{{URL: "https://example.test"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	form, _, version, err := store.GetChannelEditSnapshot(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := store.CompareAndSwapOAuthCredential(ctx, created.ID, model.AuthTypeCodexOAuth, oldCredential, nextCredential); err != nil || !ok {
		t.Fatalf("rotate OAuth credential=(%t, %v)", ok, err)
	}
	form.Name = "oauth-edited"
	if _, err := store.UpdateChannelIfEditVersion(ctx, created.ID, form, nil, false, version, nil); err != nil {
		t.Fatal(err)
	}
	current, _, _, err := store.GetChannelEditSnapshot(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Name != form.Name || current.OAuthCredential != nextCredential {
		t.Fatal("save did not apply form edits while preserving the rotated OAuth credential")
	}
}

/**
 * @brief 管理会话和冷却不改变编辑版本，过时编辑与事务失败均不覆盖当前数据。
 * @param t 测试上下文。
 */
func TestConfig_ChannelEditVersionManagement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := newTestStore(t)
	created, err := store.CreateConfig(ctx, &model.Config{
		Name: "edit-management", AuthType: model.AuthTypeAPIKey, Enabled: true,
		URLs: model.ChannelURLs{{URL: "https://example.test"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	envelope := &model.ChannelManagementEnvelope{
		Kind: model.ChannelManagementKind, Version: model.ChannelManagementVersion, Profile: model.ChannelManagementProfileSub2APIPro,
		Settings: model.ChannelManagementSettings{BaseURL: "https://panel.example.test", AccessToken: "first-session"},
	}
	raw, err := envelope.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := store.CompareAndSwapChannelManagement(ctx, created.ID, "", raw); err != nil || !ok {
		t.Fatalf("initial management CAS=(%t, %v)", ok, err)
	}
	cfg, _, version, err := store.GetChannelEditSnapshot(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	envelope.Settings.AccessToken = "refreshed-session"
	envelope.State.LastScheduledDay = "2026-11-22"
	refreshed, err := envelope.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := store.CompareAndSwapChannelManagement(ctx, created.ID, raw, refreshed); err != nil || !ok {
		t.Fatalf("management session CAS=(%t, %v)", ok, err)
	}
	if err := store.SetChannelCooldown(ctx, created.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, _, retainedVersion, err := store.GetChannelEditSnapshot(ctx, created.ID); err != nil || retainedVersion != version {
		t.Fatalf("runtime updates changed version: %v", err)
	}
	cfg.Name = "edited-management"
	merge := func(current string) (string, error) {
		latest, err := model.ParseChannelManagementEnvelope(current)
		if err != nil {
			return "", err
		}
		latest.Settings.DailyCheckinEnabled = true
		latest.Settings.DailyCheckinTime = "09:15"
		return latest.Marshal()
	}
	_, err = store.UpdateChannelIfEditVersion(ctx, cfg.ID, cfg, nil, false, version, merge)
	if err != nil {
		t.Fatal(err)
	}
	after, _, nextVersion, err := store.GetChannelEditSnapshot(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	latest, err := model.ParseChannelManagementEnvelope(after.OAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if after.Name != cfg.Name || nextVersion == version || after.CooldownUntil <= time.Now().Unix() ||
		latest.Settings.DailyCheckinTime != "09:15" || latest.Settings.AccessToken != "refreshed-session" ||
		latest.State.LastScheduledDay != envelope.State.LastScheduledDay {
		t.Fatal("failed to merge the management edit with the latest runtime state")
	}
	staleMerge := func(string) (string, error) {
		t.Error("stale edit evaluated the merge")
		return "", nil
	}
	if _, err := store.UpdateChannelIfEditVersion(ctx, cfg.ID, cfg, nil, false, version, staleMerge); !errors.Is(err, storage.ErrChannelEditConflict) {
		t.Fatalf("stale save error=%v, want edit conflict", err)
	}
	cfg.Name = "invalid-write"
	badKey := &model.APIKey{ChannelID: cfg.ID, KeyIndex: 9, APIKey: "absent"}
	if _, err := store.UpdateChannelIfEditVersion(ctx, cfg.ID, cfg, []*model.APIKey{badKey}, false, nextVersion, func(string) (string, error) { return "", nil }); !errors.Is(err, storage.ErrChannelEditConflict) {
		t.Fatalf("unexpected key update error=%v", err)
	}
	current, _, finalVersion, err := store.GetChannelEditSnapshot(ctx, created.ID)
	if err != nil || current.Name != after.Name || current.OAuthCredential != after.OAuthCredential || finalVersion != nextVersion {
		t.Fatalf("failed key write did not roll back config and management, err=%v", err)
	}
}

func TestConfig_ChannelManagementCompareAndSwapRejectsOAuthChannel(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	ctx := context.Background()
	credential := `{"type":"codex","access_token":"oauth-private-token","refresh_token":"oauth-refresh-token"}`
	created, err := store.CreateConfig(ctx, &model.Config{
		Name: "oauth-channel", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: credential,
		URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	next := `{"kind":"channel_management","version":1,"profile":"sub2api","settings":{"base_url":"https://panel.example.com","access_token":"management-private-token"},"state":{}}`
	updated, err := store.CompareAndSwapChannelManagement(ctx, created.ID, credential, next)
	if err != nil || updated {
		t.Fatalf("OAuth channel CAS = (%v, %v), want (false, nil)", updated, err)
	}
	got, err := store.GetConfig(ctx, created.ID)
	if err != nil || got.OAuthCredential != credential || !got.UsesCodexOAuth() {
		t.Fatalf("OAuth channel changed = (%#v, %v)", got, err)
	}
}

func TestConfig_ModelPricingPersistsAcrossWritePaths(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	ctx := context.Background()
	price := func(value float64) *float64 { return &value }
	sonnetPrice := &util.CustomModelPrice{InputPrice: price(1.5), OutputPrice: price(7.5), CacheReadPrice: price(0)}
	created, err := store.CreateConfig(ctx, &model.Config{
		Name: "pricing-channel", URLs: model.ChannelURLs{{URL: "https://pricing.example.com"}}, Enabled: true,
		ModelEntries: []model.ModelEntry{{Model: "claude-sonnet", Pricing: sonnetPrice}, {Model: "gpt-5"}},
	})
	if err != nil {
		t.Fatalf("CreateConfig: %v", err)
	}
	got, err := store.GetConfig(ctx, created.ID)
	if err != nil || !got.ModelEntries[0].Pricing.Equal(sonnetPrice) || got.ModelEntries[1].Pricing != nil {
		t.Fatalf("created pricing = (%+v, %v)", got, err)
	}

	// 批量替换导入不表达价格：保留下来的模型沿用原渠道价格，新模型没有价格。
	result, err := store.BatchPatchConfigs(ctx, []int64{created.ID}, model.BatchConfigPatch{
		ModelImportMode: model.ModelImportModeReplace,
		ModelEntries:    []model.ModelEntry{{Model: "CLAUDE-SONNET"}, {Model: "new-model"}},
	})
	if err != nil || result.Updated != 1 {
		t.Fatalf("BatchPatchConfigs replace = (%+v, %v)", result, err)
	}
	replaced, err := store.GetConfig(ctx, created.ID)
	if err != nil || !replaced.ModelEntries[0].Pricing.Equal(sonnetPrice) || replaced.ModelEntries[1].Pricing != nil {
		t.Fatalf("replaced pricing = (%+v, %v)", replaced, err)
	}

	// 损坏的价格必须让读取失败，不能静默按全局价格计费。
	if _, err := store.(*sqlstore.SQLStore).ExecContext(ctx,
		`UPDATE channel_models SET pricing = ? WHERE channel_id = ? AND model = ?`,
		`{"input_price":-1}`, created.ID, "new-model"); err != nil {
		t.Fatalf("corrupt pricing: %v", err)
	}
	if _, err := store.GetConfig(ctx, created.ID); err == nil || !strings.Contains(err.Error(), "new-model") {
		t.Fatalf("GetConfig with corrupt pricing error = %v, want model-scoped failure", err)
	}
}

func TestConfig_ModelVariantsPersistAndProject(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	ctx := context.Background()
	priceValue := 3.0
	price := &util.CustomModelPrice{InputPrice: &priceValue, OutputPrice: &priceValue}
	entries := []model.ModelEntry{
		{Model: "auto", RedirectModel: "upstream-a", Disabled: true},
		{Model: "auto", RedirectModel: "upstream-b", Pricing: price},
		{Model: "auto", RedirectModel: "upstream-c"},
	}
	created, err := store.CreateConfig(ctx, &model.Config{
		Name: "variants", URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true,
		ModelEntries: entries,
	})
	if err != nil {
		t.Fatal(err)
	}
	check := func(want []model.ModelEntry, redirect string, disabled bool, wantVariants bool) {
		t.Helper()
		got, err := store.GetConfig(ctx, created.ID)
		if err != nil || len(got.ModelEntries) != len(want) {
			t.Fatalf("GetConfig = (%+v, %v), want %d rows", got, err, len(want))
		}
		for i := range want {
			if !got.ModelEntries[i].Equal(want[i]) {
				t.Fatalf("row %d = %+v, want %+v", i, got.ModelEntries[i], want[i])
			}
		}
		var actualRedirect string
		var actualDisabled bool
		var variants sql.NullString
		err = store.(*sqlstore.SQLStore).QueryRowContext(ctx,
			`SELECT redirect_model, disabled, model_variants FROM channel_models WHERE channel_id = ? AND model = ?`,
			created.ID, "auto").Scan(&actualRedirect, &actualDisabled, &variants)
		if err != nil || actualRedirect != redirect || actualDisabled != disabled || variants.Valid != wantVariants {
			t.Fatalf("projection = (%q, %v, variants=%v, %v), want (%q, %v, variants=%v)", actualRedirect, actualDisabled, variants.Valid, err, redirect, disabled, wantVariants)
		}
	}
	check(entries, "upstream-b", false, true)
	for i := range entries {
		entries[i].Disabled = true
	}
	if _, err := store.UpdateConfig(ctx, created.ID, &model.Config{Name: "variants", URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true, ModelEntries: entries}); err != nil {
		t.Fatal(err)
	}
	check(entries, "upstream-a", true, true)
	entries = []model.ModelEntry{{Model: "auto", RedirectModel: "upstream-c"}}
	if _, err := store.UpdateConfig(ctx, created.ID, &model.Config{Name: "variants", URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true, ModelEntries: entries}); err != nil {
		t.Fatal(err)
	}
	check(entries, "upstream-c", false, false)
	if _, err := store.(*sqlstore.SQLStore).ExecContext(ctx,
		`UPDATE channel_models SET model_variants = ? WHERE channel_id = ? AND model = ?`,
		`[{"model":"other"},{"model":"other"}]`, created.ID, "auto"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetConfig(ctx, created.ID); err == nil {
		t.Fatal("mismatched model_variants must fail to load")
	}
}

func TestConfigOAuthQuotaPassthroughPersistence(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{Name: "quota", URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true, ModelEntries: []model.ModelEntry{{Model: "gpt-5"}}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OAuthQuotaPassthrough {
		t.Fatal("new channel must default to false")
	}
	for _, enabled := range []bool{true, false} {
		cfg.OAuthQuotaPassthrough = enabled
		cfg, err = store.UpdateConfig(ctx, cfg.ID, cfg)
		if err != nil {
			t.Fatal(err)
		}
		configs, err := store.ListConfigs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		routed, err := store.GetEnabledChannelsByModel(ctx, "gpt-5")
		if err != nil {
			t.Fatal(err)
		}
		for _, got := range []*model.Config{cfg, cfg.Clone(), configs[0], routed[0]} {
			if got.OAuthQuotaPassthrough != enabled {
				t.Fatalf("quota passthrough=%v want %v", got.OAuthQuotaPassthrough, enabled)
			}
		}
	}
}

/**
 * @brief 验证渠道连通性配置可同步到新副本，并可覆盖副本已有设置。
 * @param t 测试上下文。
 */
func TestConfigReachabilityReplica(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	replica := store.(*sqlstore.SQLStore)
	ctx := context.Background()
	channel := &model.Config{
		ID: 42, Name: "replica-reachability", URLs: model.ChannelURLs{{URL: "https://example.com"}},
		ReachabilityEnabled: true, ReachabilityIntervalMinutes: 29,
	}
	if err := replica.SyncConfigReplica(ctx, channel); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetConfig(ctx, channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.ReachabilityEnabled || got.ReachabilityIntervalMinutes != 29 {
		t.Fatalf("replica reachability = %v/%d, want true/29", got.ReachabilityEnabled, got.ReachabilityIntervalMinutes)
	}
	channel.ReachabilityEnabled, channel.ReachabilityIntervalMinutes = false, 75
	if err := replica.SyncConfigReplica(ctx, channel); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetConfig(ctx, channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ReachabilityEnabled || got.ReachabilityIntervalMinutes != 75 {
		t.Fatalf("updated replica reachability = %v/%d, want false/75", got.ReachabilityEnabled, got.ReachabilityIntervalMinutes)
	}
}

func TestSystemOneConfigExcludedFromChatCandidates(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{Name: "decision-only", Enabled: true, AuthType: model.AuthTypeSystemOne,
		URLs:         model.ChannelURLs{{URL: "https://one.example/v1"}},
		ModelEntries: []model.ModelEntry{{Model: "jev-latest"}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.GetConfig(ctx, cfg.ID)
	if err != nil || !got.IsSystemOne() {
		t.Fatalf("GetConfig() = %+v, error = %v", got, err)
	}
	for _, name := range []string{"*", "jev-latest"} {
		candidates, err := store.GetEnabledChannelsByModel(ctx, name)
		if err != nil || len(candidates) != 0 {
			t.Fatalf("chat candidates(%s) = %+v, error = %v", name, candidates, err)
		}
	}
	got.URLs = append(got.URLs, model.ChannelURL{URL: "https://chat.example", Protocols: []string{"openai"}})
	if _, err := store.UpdateConfig(ctx, cfg.ID, got); err == nil {
		t.Fatal("System One URL protocols must be rejected")
	}
}
