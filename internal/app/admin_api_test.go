package app

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/codexauth"
	"ccLoad/internal/loomyauth"
	"ccLoad/internal/model"
	"ccLoad/internal/xaiauth"

	"github.com/gin-gonic/gin"
)

// ==================== Admin API 集成测试 ====================

// TestAdminAPI_ExportChannelsCSV 测试CSV导出功能
func TestAdminAPI_ExportChannelsCSV(t *testing.T) {
	// 创建测试环境
	server := newInMemoryServer(t)

	// 先创建测试渠道
	ctx := context.Background()
	testChannels := []*model.Config{
		{
			Name:       "Test-Export-1",
			URLs:       model.ChannelURLs{{URL: "https://api1.example.com"}},
			Priority:   10,
			Websockets: true,
			ModelEntries: []model.ModelEntry{
				{Model: "model-1", RedirectModel: ""},
			},
			Enabled:                 true,
			RetryOtherKeysOnFailure: true,
			SameChannelRetries:      3,
			Weight:                  6,
		},
		{
			Name:     "Test-Export-2",
			URLs:     model.ChannelURLs{{URL: "https://api2.example.com"}},
			Priority: 5,
			ModelEntries: []model.ModelEntry{
				{Model: "model-2", RedirectModel: ""},
			},
			Enabled: false,
		},
	}

	for _, cfg := range testChannels {
		created, err := server.store.CreateConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("创建测试渠道失败: %v", err)
		}

		// 创建API Key
		apiKey := &model.APIKey{
			ChannelID:      created.ID,
			KeyIndex:       0,
			APIKey:         "sk-test-key-" + created.Name,
			AllowedModels:  []string{cfg.ModelEntries[0].Model},
			DetectedModels: []string{cfg.ModelEntries[0].Model},
			KeyStrategy:    model.KeyStrategySequential,
			Weight:         cfg.Weight / 2,
		}
		if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{apiKey}); err != nil {
			t.Fatalf("创建API Key失败: %v", err)
		}
	}

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/export", nil))

	// 调用handler
	server.HandleExportChannelsCSV(c)

	// 验证响应
	if w.Code != http.StatusOK {
		t.Fatalf("期望状态码 200, 实际 %d", w.Code)
	}

	// 验证Content-Type
	contentType := w.Header().Get("Content-Type")
	if !strings.Contains(contentType, "text/csv") {
		t.Errorf("期望 Content-Type 包含 text/csv, 实际: %s", contentType)
	}

	// 验证Content-Disposition
	disposition := w.Header().Get("Content-Disposition")
	if !strings.Contains(disposition, "attachment") || !strings.Contains(disposition, "channels-") {
		t.Errorf("期望 Content-Disposition 包含 attachment 和 channels-, 实际: %s", disposition)
	}

	// 解析CSV内容
	csvReader := csv.NewReader(w.Body)
	records, err := csvReader.ReadAll()
	if err != nil {
		t.Fatalf("解析CSV失败: %v", err)
	}

	if len(records) < 3 { // 至少header + 2行数据
		t.Fatalf("期望至少3行记录（含header），实际: %d", len(records))
	}

	// 验证CSV header（实际格式：带UTF-8 BOM + 包含api_key和key_strategy）
	header := records[0]
	// 移除BOM前缀（如果存在）
	if len(header) > 0 {
		header[0] = strings.TrimPrefix(header[0], "\ufeff")
	}

	expectedHeaders := []string{"id", "name", "api_key", "api_key_allowed_models", "api_key_detected_models", "api_key_cost_multipliers", "api_key_priorities", "api_key_weights", "api_key_model_scope_empty", "api_key_model_scope_auto", "urls", "priority", "rpm_limit", "max_concurrency", "model_entries_json", "protocol_transform_mode", "key_strategy", "enabled", "scheduled_check_enabled", "scheduled_check_model", "cooldown_detection_rules", "retry_other_keys_on_failure", "auth_type", "oauth_credential", "management_daily_checkin_enabled", "management_daily_checkin_time", "websockets", "oauth_quota_passthrough", "scheduled_check_interval_minutes", "scheduled_check_start_time", "same_channel_retries", "weight", "reachability_enabled", "reachability_interval_minutes"}
	if len(header) != len(expectedHeaders) {
		t.Fatalf("Header字段数量不匹配: 期望 %d, 实际: %d\nHeader: %v", len(expectedHeaders), len(header), header)
	}

	for i, expected := range expectedHeaders {
		if i >= len(header) || header[i] != expected {
			t.Errorf("Header[%d] 期望 %s, 实际: %s", i, expected, header[i])
		}
	}

	if len(records[1]) < len(expectedHeaders) {
		t.Errorf("数据行字段不足，期望至少%d个字段，实际: %d", len(expectedHeaders), len(records[1]))
	}
	retryIndex := slices.Index(header, "retry_other_keys_on_failure")
	if retryIndex < 0 || records[1][retryIndex] != "true" {
		t.Errorf("retry_other_keys_on_failure 导出值错误: row=%v", records[1])
	}
	sameChannelRetriesIndex := slices.Index(header, "same_channel_retries")
	if sameChannelRetriesIndex < 0 || records[1][sameChannelRetriesIndex] != "3" {
		t.Errorf("same_channel_retries 导出值错误: row=%v", records[1])
	}
	if weightIndex := slices.Index(header, "weight"); records[1][weightIndex] != "6" {
		t.Errorf("weight 导出值错误: row=%v", records[1])
	}
	if keyWeightsIndex := slices.Index(header, "api_key_weights"); records[1][keyWeightsIndex] != "[3]" {
		t.Errorf("api_key_weights 导出值错误: row=%v", records[1])
	}
	allowedModelsIndex := slices.Index(header, "api_key_allowed_models")
	if allowedModelsIndex < 0 || records[1][allowedModelsIndex] != `[["model-1"]]` {
		t.Errorf("api_key_allowed_models 导出值错误: row=%v", records[1])
	}
	detectedModelsIndex := slices.Index(header, "api_key_detected_models")
	if detectedModelsIndex < 0 || records[1][detectedModelsIndex] != `[["model-1"]]` {
		t.Errorf("api_key_detected_models 导出值错误: row=%v", records[1])
	}
	websocketsIndex := slices.Index(header, "websockets")
	if websocketsIndex < 0 || records[1][websocketsIndex] != "true" {
		t.Errorf("websockets 导出值错误: row=%v", records[1])
	}
}

func TestAdminAPI_ExportChannelsCSVSelectedIDs(t *testing.T) {
	t.Parallel()
	server := newInMemoryServer(t)
	ctx := context.Background()

	ids := make([]int64, 0, 3)
	for _, name := range []string{"Selected-A", "Skipped-B", "Selected-C"} {
		created, err := server.store.CreateConfig(ctx, &model.Config{
			Name:         name,
			URLs:         model.ChannelURLs{{URL: "https://" + strings.ToLower(name) + ".example.com"}},
			ModelEntries: []model.ModelEntry{{Model: "model-1"}},
			Enabled:      true,
		})
		if err != nil {
			t.Fatalf("CreateConfig(%s): %v", name, err)
		}
		ids = append(ids, created.ID)
	}

	target := fmt.Sprintf("/admin/channels/export?ids=%d,%d", ids[0], ids[2])
	c, w := newTestContext(t, newRequest(http.MethodGet, target, nil))
	server.HandleExportChannelsCSV(c)
	if w.Code != http.StatusOK {
		t.Fatalf("export status=%d, want 200", w.Code)
	}

	records, err := csv.NewReader(bytes.NewReader(w.Body.Bytes())).ReadAll()
	if err != nil {
		t.Fatalf("parse exported CSV: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("exported row count=%d, want header plus two selected channels", len(records))
	}
	headerIndex := buildCSVColumnIndex(records[0])
	exported := []string{records[1][headerIndex["name"]], records[2][headerIndex["name"]]}
	if !slices.Contains(exported, "Selected-A") || !slices.Contains(exported, "Selected-C") {
		t.Fatalf("exported channels=%v, want Selected-A and Selected-C", exported)
	}
	if slices.Contains(exported, "Skipped-B") {
		t.Fatal("unselected channel leaked into the export")
	}

	badC, badW := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/export?ids=abc", nil))
	server.HandleExportChannelsCSV(badC)
	if badW.Code != http.StatusBadRequest {
		t.Fatalf("invalid ids status=%d, want 400", badW.Code)
	}
}

func TestAdminAPI_CSVExportImportsChannelManagementEnvelope(t *testing.T) {
	t.Parallel()
	server := newInMemoryServer(t)
	ctx := context.Background()
	// Today's scheduled day keeps the server's background check-in scan from rewriting the envelope.
	scheduledDay := time.Now().Format("2006-01-02")
	managementEnvelope := `{"kind":"channel_management","version":1,"profile":"new_api","settings":{"base_url":"https://panel.example.com","access_token":"management-export-token","daily_checkin_enabled":true,"daily_checkin_time":"09:30"},"state":{"last_scheduled_day":"` + scheduledDay + `","last_checkin_status":"success"}}`
	oauthCredential := `{"type":"codex","access_token":"oauth-export-access","refresh_token":"oauth-export-refresh","expired":"2030-01-01T00:00:00Z"}`

	managed, err := server.store.CreateConfig(ctx, &model.Config{
		Name: "Managed API Key", AuthType: model.AuthTypeAPIKey,
		URLs: model.ChannelURLs{{URL: "https://api.example.com"}}, Enabled: true,
		ModelEntries: []model.ModelEntry{{Model: "model-1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := server.store.CompareAndSwapChannelManagement(ctx, managed.ID, "", managementEnvelope)
	if err != nil || !updated {
		t.Fatalf("seed management envelope = (%v, %v)", updated, err)
	}
	if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID: managed.ID, KeyIndex: 0, APIKey: "sk-managed-export", KeyStrategy: model.KeyStrategySequential,
	}}); err != nil {
		t.Fatal(err)
	}
	oauth, err := server.store.CreateConfig(ctx, &model.Config{
		Name: "OAuth Export", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: oauthCredential,
		URLs: model.ChannelURLs{{URL: "https://oauth.example.com"}}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	target := fmt.Sprintf("/admin/channels/export?ids=%d,%d", managed.ID, oauth.ID)
	c, w := newTestContext(t, newRequest(http.MethodGet, target, nil))
	server.HandleExportChannelsCSV(c)
	if w.Code != http.StatusOK {
		t.Fatalf("export status=%d, want 200", w.Code)
	}
	records, err := csv.NewReader(bytes.NewReader(w.Body.Bytes())).ReadAll()
	if err != nil {
		t.Fatalf("parse exported CSV: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("exported row count=%d, want header plus two channels", len(records))
	}
	headerIndex := buildCSVColumnIndex(records[0])
	rowsByName := map[string][]string{
		records[1][headerIndex["name"]]: records[1],
		records[2][headerIndex["name"]]: records[2],
	}
	if got := rowsByName[managed.Name][headerIndex["oauth_credential"]]; got != managementEnvelope {
		t.Fatalf("API Key management envelope=%q, want exported envelope", got)
	}
	if got := rowsByName[managed.Name][headerIndex["management_daily_checkin_enabled"]]; got != "true" {
		t.Fatalf("management_daily_checkin_enabled=%q, want true", got)
	}
	if got := rowsByName[managed.Name][headerIndex["management_daily_checkin_time"]]; got != "09:30" {
		t.Fatalf("management_daily_checkin_time=%q, want 09:30", got)
	}
	if got := rowsByName[oauth.Name][headerIndex["oauth_credential"]]; got != oauthCredential {
		t.Fatalf("OAuth oauth_credential=%q, want original credential", got)
	}
	if got := rowsByName[oauth.Name][headerIndex["management_daily_checkin_enabled"]]; got != "" {
		t.Fatalf("OAuth management_daily_checkin_enabled=%q, want empty", got)
	}
	if got := rowsByName[oauth.Name][headerIndex["management_daily_checkin_time"]]; got != "" {
		t.Fatalf("OAuth management_daily_checkin_time=%q, want empty", got)
	}

	importCSV := func(fileName string, header, row []string) (int, string) {
		t.Helper()
		var csvBody bytes.Buffer
		csvWriter := csv.NewWriter(&csvBody)
		if err := csvWriter.Write(header); err != nil {
			t.Fatal(err)
		}
		if err := csvWriter.Write(row); err != nil {
			t.Fatal(err)
		}
		csvWriter.Flush()
		if err := csvWriter.Error(); err != nil {
			t.Fatal(err)
		}

		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreateFormFile("file", fileName)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(csvBody.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		request := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
		request.Header.Set("Content-Type", writer.FormDataContentType())
		importC, importW := newTestContext(t, request)
		server.HandleImportChannelsCSV(importC)
		return importW.Code, importW.Body.String()
	}
	baseHeader := []string{"name", "api_key", "urls", "models", "auth_type"}
	baseRow := []string{managed.Name, "sk-managed-export", `[{"url":"https://api.example.com"}]`, "model-1", model.AuthTypeAPIKey}
	if status, body := importCSV("legacy.csv", baseHeader, baseRow); status != http.StatusOK {
		t.Fatalf("legacy import status=%d body=%s", status, body)
	}
	persisted, err := server.store.GetConfig(ctx, managed.ID)
	if err != nil || persisted.OAuthCredential != managementEnvelope {
		t.Fatalf("legacy CSV changed management account: credential=%q err=%v", persisted.OAuthCredential, err)
	}
	if updated, err := server.store.CompareAndSwapChannelManagement(ctx, managed.ID, managementEnvelope, ""); err != nil || !updated {
		t.Fatalf("clear target management envelope = (%v, %v)", updated, err)
	}
	migrationStatus, migrationBody := importCSV("migration.csv", records[0], rowsByName[managed.Name])
	if migrationStatus != http.StatusOK {
		t.Fatalf("migration import status=%d body=%s", migrationStatus, migrationBody)
	}
	persisted, err = server.store.GetConfig(ctx, managed.ID)
	if err != nil {
		t.Fatal(err)
	}
	persistedManagement, err := model.ParseChannelManagementEnvelope(persisted.OAuthCredential)
	if err != nil {
		t.Fatalf("parse imported management account: %v response=%s", err, migrationBody)
	}
	if persistedManagement.Settings.AccessToken != "management-export-token" ||
		!persistedManagement.Settings.DailyCheckinEnabled || persistedManagement.Settings.DailyCheckinTime != "09:30" {
		t.Fatalf("imported management settings=%+v", persistedManagement.Settings)
	}
	if persistedManagement.State.LastScheduledDay != scheduledDay || persistedManagement.State.LastCheckinStatus != "success" {
		t.Fatalf("imported management state changed: %+v", persistedManagement.State)
	}
	checkinHeader := append(append([]string(nil), baseHeader...), "management_daily_checkin_enabled", "management_daily_checkin_time")
	if status, body := importCSV(
		"explicit-empty.csv",
		checkinHeader,
		append(append([]string(nil), baseRow...), "", ""),
	); status != http.StatusOK {
		t.Fatalf("explicit-empty import status=%d body=%s", status, body)
	}
	persisted, err = server.store.GetConfig(ctx, managed.ID)
	if err != nil {
		t.Fatal(err)
	}
	persistedManagement, err = model.ParseChannelManagementEnvelope(persisted.OAuthCredential)
	if err != nil {
		t.Fatalf("parse cleared management account: %v", err)
	}
	if persistedManagement.Settings.DailyCheckinEnabled || persistedManagement.Settings.DailyCheckinTime != "" {
		t.Fatalf("explicit empty checkin settings=%+v", persistedManagement.Settings)
	}
	if persistedManagement.Settings.AccessToken != "management-export-token" ||
		persistedManagement.State.LastScheduledDay != scheduledDay || persistedManagement.State.LastCheckinStatus != "success" {
		t.Fatalf("explicit empty checkin changed private management data: %+v", persistedManagement)
	}
}

func TestAdminAPI_CSVExportImportOAuthChannelWithFilters(t *testing.T) {
	server := newInMemoryServer(t)
	ctx := context.Background()
	const desiredCredential = `{"type":"codex","access_token":"wanted-access","refresh_token":"wanted-refresh","expired":"2030-01-01T00:00:00Z"}`

	testChannels := []*model.Config{
		{
			Name: "Needle Codex", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: desiredCredential,
			URLs: model.ChannelURLs{{URL: "https://codex.example.com"}}, Enabled: true, Websockets: true, OAuthQuotaPassthrough: true,
			ModelEntries: []model.ModelEntry{{Model: "grok-4.5"}},
		},
		{
			Name: "Needle Disabled", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: desiredCredential,
			URLs: model.ChannelURLs{{URL: "https://disabled.example.com"}}, Enabled: false,
			ModelEntries: []model.ModelEntry{{Model: "grok-4.5"}},
		},
		{
			Name: "Needle Other Model", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: desiredCredential,
			URLs: model.ChannelURLs{{URL: "https://model.example.com"}}, Enabled: true,
			ModelEntries: []model.ModelEntry{{Model: "other-model"}},
		},
		{
			Name: "Other Codex", AuthType: model.AuthTypeCodexOAuth, OAuthCredential: desiredCredential,
			URLs: model.ChannelURLs{{URL: "https://name.example.com"}}, Enabled: true,
			ModelEntries: []model.ModelEntry{{Model: "grok-4.5"}},
		},
		{
			Name: "Needle xAI", AuthType: model.AuthTypeXAIOAuth,
			OAuthCredential: `{"type":"xai","auth_kind":"oauth","access_token":"xai-access","refresh_token":"xai-refresh","expired":"2030-01-01T00:00:00Z"}`,
			URLs:            model.ChannelURLs{{URL: "https://xai.example.com"}}, Enabled: true,
			ModelEntries: []model.ModelEntry{{Model: "grok-4.5"}},
		},
	}
	var desiredID int64
	for _, cfg := range testChannels {
		created, err := server.store.CreateConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("CreateConfig(%s): %v", cfg.Name, err)
		}
		if cfg.Name == "Needle Codex" {
			desiredID = created.ID
		}
	}

	exportRequest := newRequest(http.MethodGet, "/admin/channels/export?search=needle&status=enabled&auth_type=codex_oauth&model=grok-4.5", nil)
	exportC, exportW := newTestContext(t, exportRequest)
	server.HandleExportChannelsCSV(exportC)
	if exportW.Code != http.StatusOK {
		t.Fatalf("export status=%d", exportW.Code)
	}
	records, err := csv.NewReader(bytes.NewReader(exportW.Body.Bytes())).ReadAll()
	if err != nil {
		t.Fatalf("parse exported CSV: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("exported row count=%d, want header plus one matching channel", len(records))
	}
	headerIndex := buildCSVColumnIndex(records[0])
	for _, column := range []string{"auth_type", "oauth_credential", "api_key", "websockets"} {
		if _, exists := headerIndex[column]; !exists {
			t.Fatalf("exported CSV is missing %s", column)
		}
	}
	row := records[1]
	if row[headerIndex["name"]] != "Needle Codex" || row[headerIndex["auth_type"]] != model.AuthTypeCodexOAuth {
		t.Fatal("exported CSV did not contain the matching Codex OAuth channel")
	}
	if row[headerIndex["api_key"]] != "" || row[headerIndex["oauth_credential"]] == "" {
		t.Fatal("exported OAuth credential columns are inconsistent")
	}
	if row[headerIndex["websockets"]] != "true" {
		t.Fatal("exported OAuth channel lost its websockets setting")
	}

	if err := server.store.DeleteConfig(ctx, desiredID); err != nil {
		t.Fatalf("delete exported channel: %v", err)
	}
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "oauth-roundtrip.csv")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(exportW.Body.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	importRequest := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
	importRequest.Header.Set("Content-Type", writer.FormDataContentType())
	importC, importW := newTestContext(t, importRequest)
	server.HandleImportChannelsCSV(importC)
	if importW.Code != http.StatusOK {
		t.Fatalf("import status=%d", importW.Code)
	}

	configs, err := server.store.ListConfigs(ctx)
	if err != nil {
		t.Fatalf("list restored OAuth channels: %v", err)
	}
	var restored *model.Config
	for _, cfg := range configs {
		if cfg.Name == "Needle Codex" {
			restored = cfg
			break
		}
	}
	if restored == nil {
		t.Fatal("restored OAuth channel not found by name")
	}
	credential, err := codexauth.ParseCredential([]byte(restored.OAuthCredential))
	if err != nil {
		t.Fatal("restored OAuth credential is invalid")
	}
	if restored.GetAuthType() != model.AuthTypeCodexOAuth || credential.AccessToken != "wanted-access" {
		t.Fatal("restored OAuth channel lost its authentication state")
	}
	if !restored.OAuthQuotaPassthrough {
		t.Fatal("restored OAuth channel lost quota passthrough setting")
	}
	if !restored.Websockets {
		t.Fatal("restored OAuth channel lost its websockets setting")
	}
	keys, err := server.store.GetAPIKeys(ctx, restored.ID)
	if err != nil || len(keys) != 0 {
		t.Fatalf("restored OAuth channel API key count=%d err=%v", len(keys), err)
	}
}

func TestAdminAPI_CSVExportImportRoundtripsAPIKeyCostMultipliers(t *testing.T) {
	source := newInMemoryServer(t)
	ctx := context.Background()

	cfg := &model.Config{
		Name:                          "Key Multiplier Source",
		ScheduledCheckEnabled:         true,
		ScheduledCheckModel:           "gpt-5.4",
		ScheduledCheckIntervalMinutes: 37,
		ScheduledCheckStartTime:       "08:30",
		AuthType:                      model.AuthTypeAPIKey,
		URLs:                          model.ChannelURLs{{URL: "https://key.example.com"}},
		Enabled:                       true,
		ModelEntries:                  []model.ModelEntry{{Model: "gpt-5.4"}},
	}
	created, err := source.store.CreateConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("CreateConfig: %v", err)
	}
	if err := source.store.CreateAPIKeysBatch(ctx, []*model.APIKey{
		{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-half", CostMultiplier: 0.5, Priority: -8, DetectedModels: []string{"upstream-half"}, ModelScopeAuto: true},
		{ChannelID: created.ID, KeyIndex: 1, APIKey: "sk-double", CostMultiplier: 2.0, Priority: 20, DetectedModels: []string{"upstream-double"}},
	}); err != nil {
		t.Fatalf("CreateAPIKeysBatch: %v", err)
	}

	exportC, exportW := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/export", nil))
	source.HandleExportChannelsCSV(exportC)
	if exportW.Code != http.StatusOK {
		t.Fatalf("export status=%d", exportW.Code)
	}

	target := newInMemoryServer(t)
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "key-multipliers.csv")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(exportW.Body.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
	request.Header.Set("Content-Type", writer.FormDataContentType())
	importC, importW := newTestContext(t, request)
	target.HandleImportChannelsCSV(importC)
	if importW.Code != http.StatusOK {
		t.Fatalf("import status=%d", importW.Code)
	}

	configs, err := target.store.ListConfigs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 1 {
		t.Fatalf("restored channel count=%d, want 1", len(configs))
	}
	if got := configs[0]; !got.ScheduledCheckEnabled || got.ScheduledCheckModel != "gpt-5.4" || got.ScheduledCheckIntervalMinutes != 37 || got.ScheduledCheckStartTime != "08:30" {
		t.Fatalf("CSV round trip lost daily schedule: %+v", got)
	}
	keys, err := target.store.GetAPIKeys(ctx, configs[0].ID)
	if err != nil {
		t.Fatalf("GetAPIKeys: %v", err)
	}
	if len(keys) != 2 {
		t.Fatalf("restored API key count=%d, want 2", len(keys))
	}
	want := map[int]float64{0: 0.5, 1: 2.0}
	wantPriority := map[int]int{0: -8, 1: 20}
	wantDetected := map[int][]string{0: {"upstream-half"}, 1: {"upstream-double"}}
	wantAuto := map[int]bool{0: true, 1: false}
	for _, key := range keys {
		if key.ModelScopeAuto != wantAuto[key.KeyIndex] {
			t.Fatalf("model scope source lost: %+v", key)
		}
		if !slices.Equal(key.DetectedModels, wantDetected[key.KeyIndex]) {
			t.Fatalf("detected model targets lost: %+v", key)
		}
		if key.Priority != wantPriority[key.KeyIndex] {
			t.Fatalf("priority lost: %+v", key)
		}
		if got, ok := want[key.KeyIndex]; !ok || key.CostMultiplier != got {
			t.Fatalf("restored key %d multiplier=%v, want %v", key.KeyIndex, key.CostMultiplier, got)
		}
	}
}

func TestAdminAPI_CSVRoundTripsModelVariants(t *testing.T) {
	source := newInMemoryServer(t)
	ctx := context.Background()
	entries := []model.ModelEntry{
		{Model: "auto", RedirectModel: "upstream-a", Disabled: true, Pricing: channelPrice(1, 2)},
		{Model: "auto", RedirectModel: "upstream-b", Pricing: channelPrice(3, 4)},
	}
	created, err := source.store.CreateConfig(ctx, &model.Config{
		Name: "variant CSV", URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true,
		ModelEntries: entries,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := source.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: created.ID, KeyIndex: 0, APIKey: "sk-variant"}}); err != nil {
		t.Fatal(err)
	}
	exportC, exportW := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/export", nil))
	source.HandleExportChannelsCSV(exportC)
	if exportW.Code != http.StatusOK {
		t.Fatalf("export status=%d", exportW.Code)
	}
	target := newInMemoryServer(t)
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "variants.csv")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(exportW.Body.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
	request.Header.Set("Content-Type", writer.FormDataContentType())
	importC, importW := newTestContext(t, request)
	target.HandleImportChannelsCSV(importC)
	if importW.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", importW.Code, importW.Body.String())
	}
	restored, err := target.store.ListConfigs(ctx)
	if err != nil || len(restored) != 1 || len(restored[0].ModelEntries) != len(entries) {
		t.Fatalf("restored = (%+v, %v)", restored, err)
	}
	for i, want := range entries {
		if !restored[0].ModelEntries[i].Equal(want) {
			t.Fatalf("row %d = %+v, want %+v", i, restored[0].ModelEntries[i], want)
		}
	}
}

/**
 * @brief 验证凭证渠道通过 CSV 导出再导入后保留认证类型且不生成 API Key。
 * @param t 当前测试上下文。
 * @note 使用独立内存数据库；Loomy 同时验证签到、任务及额度快照完整保留。
 */
func TestAdminAPI_CSVExportImportSupportsEveryOAuthType(t *testing.T) {
	source := newInMemoryServer(t)
	ctx := context.Background()
	testChannels := []*model.Config{
		{
			Name: "Loomy CSV", AuthType: model.AuthTypeLoomySession,
			OAuthCredential: `{"session":"loomy-exported-session","user_id":"loomy-user","last_checkin_day":"2030-01-02","daily_quota":100,"daily_cycle_date":"2030-01-02","onboarding_completed_at":"2030-01-01T00:00:00Z","next_checkin_attempt_at":"2030-01-03T00:01:00+08:00","oauth_usage":{"sampled_at":"2030-01-02T00:00:00Z","requested_at":"2030-01-02T00:00:00Z","summary":{"provider":"loomy","loomy_credits":{"balance":10,"dailyBalance":80}}}}`,
			URLs:            model.ChannelURLs{{URL: loomyauth.CompletionsURL, Exact: true, Protocols: []string{"openai"}}}, Enabled: true,
			ModelEntries: []model.ModelEntry{{Model: "loomy-chat"}},
		},
		{
			Name: "Codex OAuth", AuthType: model.AuthTypeCodexOAuth,
			OAuthCredential: `{"type":"codex","access_token":"codex-access","refresh_token":"codex-refresh","expired":"2030-01-01T00:00:00Z"}`,
			URLs:            model.ChannelURLs{{URL: "https://codex.example.com"}}, Enabled: true,
			ModelEntries: []model.ModelEntry{{Model: "gpt-5.4"}},
		},
		{
			Name: "Antigravity OAuth", AuthType: model.AuthTypeAntigravityOAuth,
			OAuthCredential: `{"type":"antigravity","access_token":"gravity-access","refresh_token":"gravity-refresh","expired":"2030-01-01T00:00:00Z"}`,
			URLs:            model.ChannelURLs{{URL: "https://gravity.example.com"}}, Enabled: true,
			ModelEntries: []model.ModelEntry{{Model: "gemini-3-pro"}},
		},
		{
			Name: "xAI OAuth", AuthType: model.AuthTypeXAIOAuth,
			OAuthCredential: `{"type":"xai","auth_kind":"oauth","access_token":"xai-access","refresh_token":"xai-refresh","expired":"2030-01-01T00:00:00Z"}`,
			URLs:            model.ChannelURLs{{URL: xaiauth.CLIBaseURL}}, Enabled: true,
			ModelEntries: []model.ModelEntry{{Model: "grok-4.5"}},
		},
		{
			Name: "Anthropic OAuth", AuthType: model.AuthTypeAnthropicOAuth,
			OAuthCredential: `{"type":"anthropic","access_token":"anthropic-access","refresh_token":"anthropic-refresh","expired":"2030-01-01T00:00:00Z","account_uuid":"account-1"}`,
			URLs:            model.ChannelURLs{{URL: "https://api.anthropic.com", Protocols: []string{"anthropic"}}}, Enabled: true,
			ModelEntries: []model.ModelEntry{{Model: "claude-sonnet-4-6"}},
		},
	}
	for _, cfg := range testChannels {
		if _, err := source.store.CreateConfig(ctx, cfg); err != nil {
			t.Fatalf("CreateConfig(%s): %v", cfg.Name, err)
		}
	}

	exportC, exportW := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/export", nil))
	source.HandleExportChannelsCSV(exportC)
	if exportW.Code != http.StatusOK {
		t.Fatalf("export status=%d", exportW.Code)
	}

	target := newInMemoryServer(t)
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "oauth-channels.csv")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(exportW.Body.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
	request.Header.Set("Content-Type", writer.FormDataContentType())
	importC, importW := newTestContext(t, request)
	target.HandleImportChannelsCSV(importC)
	if importW.Code != http.StatusOK {
		t.Fatalf("import status=%d", importW.Code)
	}

	configs, err := target.store.ListConfigs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != len(testChannels) {
		t.Fatalf("restored channel count=%d, want %d", len(configs), len(testChannels))
	}
	wantAuthType := make(map[string]string, len(testChannels))
	for _, cfg := range testChannels {
		wantAuthType[cfg.Name] = cfg.GetAuthType()
	}
	for _, cfg := range configs {
		if cfg.GetAuthType() != wantAuthType[cfg.Name] || cfg.OAuthCredential == "" {
			t.Fatalf("restored channel %q lost its OAuth authentication type", cfg.Name)
		}
		if cfg.UsesLoomySession() {
			want, err := loomyauth.ParseCredential([]byte(testChannels[0].OAuthCredential))
			if err != nil {
				t.Fatal(err)
			}
			wantJSON, err := want.JSON()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.OAuthCredential != wantJSON || !cfg.URLs[0].Exact || !cfg.SupportsModel("loomy-chat") {
				t.Fatal("Loomy CSV roundtrip lost credential state or routing configuration")
			}
		}
		keys, err := target.store.GetAPIKeys(ctx, cfg.ID)
		if err != nil || len(keys) != 0 {
			t.Fatalf("restored OAuth channel %q API key count=%d err=%v", cfg.Name, len(keys), err)
		}
	}
}

func TestAdminAPI_ImportChannelsCSVValidatesExistingOAuthBeforeUpdate(t *testing.T) {
	for _, tc := range []struct {
		name       string
		client     func() *http.Client
		wantStatus int
		wantToken  string
		wantModel  string
	}{
		{
			name: "accepted credential updates channel", client: newAcceptedCodexImportClient,
			wantStatus: http.StatusOK, wantToken: "at-imported", wantModel: "gpt-imported",
		},
		{
			name: "rejected credential preserves channel",
			client: func() *http.Client {
				return &http.Client{Transport: oauthUsageRoundTripper(func(request *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Body:       io.NopCloser(strings.NewReader(`{"error":"rejected"}`)),
						Request:    request,
					}, nil
				})}
			},
			wantStatus: http.StatusBadRequest, wantToken: "at-original", wantModel: "gpt-original",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newInMemoryServer(t)
			ctx := context.Background()
			originalCredential := `{"type":"codex","access_token":"at-original","refresh_token":"rt-original","expired":"2030-01-01T00:00:00Z"}`
			created, err := server.store.CreateConfig(ctx, &model.Config{
				Name: "Codex CSV Update", AuthType: model.AuthTypeCodexOAuth,
				OAuthCredential: originalCredential,
				URLs:            model.ChannelURLs{{URL: "https://original.example.com", Protocols: []string{"codex"}}},
				Enabled:         true,
				ModelEntries:    []model.ModelEntry{{Model: "gpt-original"}},
			})
			if err != nil {
				t.Fatalf("CreateConfig() error = %v", err)
			}

			client := tc.client()
			server.client = client
			server.codexService = codexauth.NewService(client)
			importedCredential := `{"type":"codex","access_token":"at-imported","refresh_token":"rt-imported","expired":"2031-01-01T00:00:00Z"}`
			var csvBody bytes.Buffer
			csvWriter := csv.NewWriter(&csvBody)
			if err := csvWriter.Write([]string{"name", "urls", "models", "auth_type", "oauth_credential", "enabled"}); err != nil {
				t.Fatal(err)
			}
			if err := csvWriter.Write([]string{
				created.Name,
				`[{"url":"https://imported.example.com","protocols":["codex"]}]`,
				"gpt-imported", model.AuthTypeCodexOAuth, importedCredential, "true",
			}); err != nil {
				t.Fatal(err)
			}
			csvWriter.Flush()
			if err := csvWriter.Error(); err != nil {
				t.Fatal(err)
			}

			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			part, err := writer.CreateFormFile("file", "oauth-update.csv")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := part.Write(csvBody.Bytes()); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}

			request := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
			request.Header.Set("Content-Type", writer.FormDataContentType())
			c, response := newTestContext(t, request)
			server.HandleImportChannelsCSV(c)
			if response.Code != tc.wantStatus {
				t.Fatalf("import status=%d, want %d; body=%s", response.Code, tc.wantStatus, response.Body.String())
			}

			persisted, err := server.store.GetConfig(ctx, created.ID)
			if err != nil {
				t.Fatal(err)
			}
			credential, err := codexauth.ParseCredential([]byte(persisted.OAuthCredential))
			if err != nil {
				t.Fatal(err)
			}
			if credential.AccessToken != tc.wantToken {
				t.Fatalf("persisted access token was not the expected winner")
			}
			if !persisted.SupportsModel(tc.wantModel) {
				t.Fatalf("persisted models=%v, want %s", persisted.GetModels(), tc.wantModel)
			}
			if strings.Contains(response.Body.String(), "at-imported") || strings.Contains(response.Body.String(), "rt-imported") {
				t.Fatal("import response leaked the rejected credential")
			}
		})
	}
}

func TestAdminAPI_ImportChannelsCSV(t *testing.T) {
	// 创建测试环境
	server := newInMemoryServer(t)

	// 创建测试CSV文件（注意：列名是api_key而不是api_keys）
	csvContent := `name,urls,priority,rpm_limit,max_concurrency,websockets,models,model_redirects,protocol_transform_mode,protocol_transforms,enabled,api_key,key_strategy,scheduled_check_model,api_key_allowed_models
Import-Test-1,"[{""url"":""https://import1.example.com"",""protocols"" : [""anthropic"",""openai""]}]",10,0,3,true,test-model-1,{},local,openai,true,sk-import-key-1,sequential,test-model-1,"[[""test-model-1""]]"
Import-Test-2,"[{""url"":""https://import2.example.com"",""exact"":true}]",5,0,0,false,"test-model-2,test-model-3","{""old"":""new""}",upstream,"openai,anthropic",false,sk-import-key-2,round_robin,test-model-3,"[[""test-model-3""]]"
`

	// 创建multipart表单
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	// 添加文件字段
	part, err := writer.CreateFormFile("file", "test-import.csv")
	if err != nil {
		t.Fatalf("创建表单文件字段失败: %v", err)
	}
	if _, err := io.WriteString(part, csvContent); err != nil {
		t.Fatalf("写入CSV内容失败: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭writer失败: %v", err)
	}

	// [INFO] 修复：使用bytes.NewReader创建新的读取器，避免buffer读取位置问题
	req := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	c, w := newTestContext(t, req)

	// 调用handler
	server.HandleImportChannelsCSV(c)

	// 验证响应
	if w.Code != http.StatusOK {
		t.Fatalf("期望状态码 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	// [INFO] 调试：输出原始响应内容
	t.Logf("原始响应内容: %s", w.Body.String())

	var summary ChannelImportSummary
	mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &summary)

	// 验证导入结果
	totalImported := summary.Created + summary.Updated
	if totalImported != 2 {
		t.Errorf("期望导入2条记录，实际: %d (Created: %d, Updated: %d)", totalImported, summary.Created, summary.Updated)
	}

	// 输出完整的summary信息用于调试
	t.Logf("导入Summary: Created=%d, Updated=%d, Skipped=%d, Processed=%d",
		summary.Created, summary.Updated, summary.Skipped, summary.Processed)

	// 如果有错误，输出错误信息
	if len(summary.Errors) > 0 {
		t.Logf("导入过程中的错误: %v", summary.Errors)
	}

	// 验证数据库中的数据（数据库中的实际结果）
	ctx := context.Background()
	configs, err := server.store.ListConfigs(ctx)
	if err != nil {
		t.Fatalf("查询渠道列表失败: %v", err)
	}

	// 查找导入的渠道
	var importedConfigs []*model.Config
	for _, cfg := range configs {
		if strings.HasPrefix(cfg.Name, "Import-Test-") {
			importedConfigs = append(importedConfigs, cfg)
		}
	}

	if len(importedConfigs) != 2 {
		t.Errorf("数据库中应有2个导入的渠道，实际: %d", len(importedConfigs))
	}

	// 验证API Keys是否正确导入
	for _, cfg := range importedConfigs {
		if cfg.ReachabilityEnabled || cfg.ReachabilityIntervalMinutes != 15 {
			t.Errorf("渠道 %s 连通性检测 = %v/%d, want false/15", cfg.Name, cfg.ReachabilityEnabled, cfg.ReachabilityIntervalMinutes)
		}
		keys, err := server.store.GetAPIKeys(ctx, cfg.ID)
		if err != nil {
			t.Errorf("查询API Keys失败 (渠道 %s): %v", cfg.Name, err)
			continue
		}

		if len(keys) != 1 {
			t.Errorf("渠道 %s 应有1个API Key，实际: %d", cfg.Name, len(keys))
		}
		if len(keys) == 1 {
			wantModel := "test-model-1"
			if cfg.Name == "Import-Test-2" {
				wantModel = "test-model-3"
			}
			if !slices.Equal(keys[0].AllowedModels, []string{wantModel}) {
				t.Errorf("渠道 %s Key 模型范围=%v, want [%s]", cfg.Name, keys[0].AllowedModels, wantModel)
			}
		}
		if cfg.Name == "Import-Test-1" && cfg.ScheduledCheckModel != "test-model-1" {
			t.Errorf("渠道 %s scheduled_check_model = %q", cfg.Name, cfg.ScheduledCheckModel)
		}
		if cfg.Name == "Import-Test-1" && cfg.MaxConcurrency != 3 {
			t.Errorf("渠道 %s max_concurrency = %d, want 3", cfg.Name, cfg.MaxConcurrency)
		}
		if cfg.Name == "Import-Test-1" && !cfg.Websockets {
			t.Errorf("渠道 %s websockets = false, want true", cfg.Name)
		}
		if cfg.Name == "Import-Test-2" && cfg.MaxConcurrency != 0 {
			t.Errorf("渠道 %s max_concurrency = %d, want 0", cfg.Name, cfg.MaxConcurrency)
		}
		if cfg.Name == "Import-Test-2" && cfg.Websockets {
			t.Errorf("渠道 %s websockets = true, want false", cfg.Name)
		}
		if cfg.Name == "Import-Test-2" && cfg.ScheduledCheckModel != "test-model-3" {
			t.Errorf("渠道 %s scheduled_check_model = %q", cfg.Name, cfg.ScheduledCheckModel)
		}
		if cfg.Name == "Import-Test-1" && cfg.GetProtocolTransformMode() != model.ProtocolTransformModeLocal {
			t.Errorf("渠道 %s protocol_transform_mode = %q", cfg.Name, cfg.GetProtocolTransformMode())
		}
		if cfg.Name == "Import-Test-1" && (len(cfg.URLs) != 1 || !slices.Equal(cfg.URLs[0].Protocols, []string{"anthropic", "openai"})) {
			t.Errorf("渠道 %s URLs = %+v", cfg.Name, cfg.URLs)
		}
		if cfg.Name == "Import-Test-2" && cfg.GetProtocolTransformMode() != model.ProtocolTransformModeUpstream {
			t.Errorf("渠道 %s protocol_transform_mode = %q", cfg.Name, cfg.GetProtocolTransformMode())
		}
		if cfg.Name == "Import-Test-2" && (len(cfg.URLs) != 1 || !cfg.URLs[0].Exact) {
			t.Errorf("渠道 %s URLs = %+v", cfg.Name, cfg.URLs)
		}
	}
}

func TestAdminAPI_ImportChannelsCSV_IgnoresIDAndMatchesByName(t *testing.T) {
	server := newInMemoryServer(t)
	ctx := context.Background()

	IDOwner, err := server.store.CreateConfig(ctx, &model.Config{
		Name:         "Import-ID-Owner",
		URLs:         model.ChannelURLs{{URL: "https://id-owner.example.com"}},
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "owner-model"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建 ID 占用渠道失败: %v", err)
	}
	if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID:   IDOwner.ID,
		KeyIndex:    0,
		APIKey:      "sk-owner-key",
		KeyStrategy: model.KeyStrategySequential,
	}}); err != nil {
		t.Fatalf("创建 ID 占用渠道 key 失败: %v", err)
	}

	nameMatch, err := server.store.CreateConfig(ctx, &model.Config{
		Name:                  "Import-Name-Match",
		URLs:                  model.ChannelURLs{{URL: "https://name-old.example.com"}},
		Priority:              10,
		Websockets:            true,
		OAuthQuotaPassthrough: true,
		ModelEntries:          []model.ModelEntry{{Model: "name-old-model"}},
		Enabled:               true,
	})
	if err != nil {
		t.Fatalf("创建名称匹配渠道失败: %v", err)
	}
	if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID:   nameMatch.ID,
		KeyIndex:    0,
		APIKey:      "sk-name-old",
		KeyStrategy: model.KeyStrategySequential,
	}}); err != nil {
		t.Fatalf("创建名称匹配渠道 key 失败: %v", err)
	}

	var csvContent bytes.Buffer
	csvWriter := csv.NewWriter(&csvContent)
	if err := csvWriter.Write([]string{
		"id", "name", "auth_type", "oauth_credential", "urls", "priority", "models",
		"model_redirects", "enabled", "api_key", "key_strategy", "websockets", "oauth_quota_passthrough",
	}); err != nil {
		t.Fatalf("写入 CSV 表头失败: %v", err)
	}
	if err := csvWriter.Write([]string{
		strconv.FormatInt(IDOwner.ID, 10), "Import-Name-Match", model.AuthTypeAPIKey, "",
		`[{"url":"https://name-new.example.com"}]`, "20", "name-new-model", "{}", "true", "sk-name-new", model.KeyStrategySequential, "false", "false",
	}); err != nil {
		t.Fatalf("写入名称匹配行失败: %v", err)
	}
	if err := csvWriter.Write([]string{
		strconv.FormatInt(nameMatch.ID, 10), "Import-New-Codex", model.AuthTypeCodexOAuth,
		`{"type":"codex","access_token":"new-access","refresh_token":"new-refresh","expired":"2030-01-01T00:00:00Z"}`,
		`[{"url":"https://codex-new.example.com"}]`, "5", "gpt-5.4", "{}", "true", "", model.KeyStrategySequential, "false", "false",
	}); err != nil {
		t.Fatalf("写入 OAuth 新增行失败: %v", err)
	}
	csvWriter.Flush()
	if err := csvWriter.Error(); err != nil {
		t.Fatalf("生成 CSV 失败: %v", err)
	}

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "cross-database-import.csv")
	if err != nil {
		t.Fatalf("创建表单文件字段失败: %v", err)
	}
	if _, err := part.Write(csvContent.Bytes()); err != nil {
		t.Fatalf("写入CSV内容失败: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭writer失败: %v", err)
	}

	req := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	c, w := newTestContext(t, req)

	server.HandleImportChannelsCSV(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望状态码 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	var summary ChannelImportSummary
	mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &summary)
	if summary.Updated != 1 || summary.Created != 1 {
		t.Fatalf("期望更新1条并创建1条，实际 summary=%+v", summary)
	}

	updated, err := server.store.GetConfig(ctx, nameMatch.ID)
	if err != nil {
		t.Fatalf("查询按名称更新后的渠道失败: %v", err)
	}
	if updated.Name != "Import-Name-Match" {
		t.Fatalf("名称匹配渠道被错误改名为 %q", updated.Name)
	}
	if urls := updated.GetURLs(); len(urls) != 1 || urls[0] != "https://name-new.example.com" {
		t.Fatalf("期望按名称更新 URL，实际为 %v", urls)
	}
	if len(updated.ModelEntries) != 1 || updated.ModelEntries[0].Model != "name-new-model" {
		t.Fatalf("期望按名称更新模型，实际为 %+v", updated.ModelEntries)
	}
	if updated.OAuthQuotaPassthrough {
		t.Fatal("CSV explicit false must disable quota passthrough")
	}
	if updated.Websockets {
		t.Fatal("CSV 中显式 websockets=false 应覆盖已有 true")
	}
	keys, err := server.store.GetAPIKeys(ctx, nameMatch.ID)
	if err != nil {
		t.Fatalf("查询按名称更新后的 key 失败: %v", err)
	}
	if len(keys) != 1 || keys[0].APIKey != "sk-name-new" {
		t.Fatalf("期望按名称更新 key，实际为 %+v", keys)
	}

	owner, err := server.store.GetConfig(ctx, IDOwner.ID)
	if err != nil {
		t.Fatalf("查询 ID 占用渠道失败: %v", err)
	}
	if owner.Name != "Import-ID-Owner" || owner.GetURLs()[0] != "https://id-owner.example.com" {
		t.Fatalf("CSV ID 不应修改占用该 ID 的渠道: %+v", owner)
	}
	ownerKeys, err := server.store.GetAPIKeys(ctx, IDOwner.ID)
	if err != nil || len(ownerKeys) != 1 || ownerKeys[0].APIKey != "sk-owner-key" {
		t.Fatalf("ID 占用渠道 key 不应被修改: keys=%+v err=%v", ownerKeys, err)
	}

	configs, err := server.store.ListConfigs(ctx)
	if err != nil {
		t.Fatalf("查询渠道列表失败: %v", err)
	}
	var newCodex *model.Config
	for _, cfg := range configs {
		if cfg.Name == "Import-New-Codex" {
			newCodex = cfg
			break
		}
	}
	if newCodex == nil {
		t.Fatal("未找到新增 OAuth 渠道")
	}
	if newCodex.ID == IDOwner.ID || newCodex.ID == nameMatch.ID {
		t.Fatalf("新渠道不应复用 CSV 中的跨库 ID: %d", newCodex.ID)
	}
	if newCodex.GetAuthType() != model.AuthTypeCodexOAuth {
		t.Fatalf("新渠道认证类型错误: %s", newCodex.GetAuthType())
	}
	newCodexKeys, err := server.store.GetAPIKeys(ctx, newCodex.ID)
	if err != nil || len(newCodexKeys) != 0 {
		t.Fatalf("OAuth 渠道不应导入 API key: keys=%+v err=%v", newCodexKeys, err)
	}
}

/**
 * @brief 验证旧版 CSV 更新渠道时保留缺列的既有设置。
 * @param t 测试上下文。
 */
func TestAdminAPI_ImportChannelsCSV_MissingScheduledCheckColumnPreservesExistingValue(t *testing.T) {
	server := newInMemoryServer(t)
	ctx := context.Background()

	created, err := server.store.CreateConfig(ctx, &model.Config{
		Name:                          "Import-Preserve-Scheduled",
		URLs:                          model.ChannelURLs{{URL: "https://old.example.com"}},
		Priority:                      10,
		Websockets:                    true,
		OAuthQuotaPassthrough:         true,
		ModelEntries:                  []model.ModelEntry{{Model: "old-model", RedirectModel: ""}},
		Enabled:                       true,
		RetryOtherKeysOnFailure:       true,
		SameChannelRetries:            4,
		Weight:                        9,
		ScheduledCheckEnabled:         true,
		ScheduledCheckModel:           "old-model",
		ScheduledCheckIntervalMinutes: 17,
		ScheduledCheckStartTime:       "09:15",
		ReachabilityEnabled:           true,
		ReachabilityIntervalMinutes:   120,
		CooldownDetectionRules: &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
			Enabled: true, Name: "preserved-rule", Priority: 0, StatusCodes: []int{429},
			Scope: model.CooldownScopeKey, Mode: model.CooldownModeFixed, CooldownSeconds: 90,
		}}},
	})
	if err != nil {
		t.Fatalf("创建现有渠道失败: %v", err)
	}
	if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID:      created.ID,
		KeyIndex:       0,
		APIKey:         "sk-old-key",
		Priority:       -19,
		Weight:         7,
		AllowedModels:  []string{"old-model"},
		DetectedModels: []string{"old-upstream-model"},
		KeyStrategy:    model.KeyStrategySequential,
	}}); err != nil {
		t.Fatalf("创建现有 key 失败: %v", err)
	}

	csvContent := `name,urls,priority,models,model_redirects,enabled,api_key,key_strategy
Import-Preserve-Scheduled,"[{""url"":""https://new.example.com""}]",20,"old-model,new-model",{},true,sk-old-key,sequential
`

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "legacy-import.csv")
	if err != nil {
		t.Fatalf("创建表单文件字段失败: %v", err)
	}
	if _, err := io.WriteString(part, csvContent); err != nil {
		t.Fatalf("写入CSV内容失败: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭writer失败: %v", err)
	}

	req := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	c, w := newTestContext(t, req)

	server.HandleImportChannelsCSV(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望状态码 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	var summary ChannelImportSummary
	mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &summary)
	if summary.Updated != 1 {
		t.Fatalf("期望更新1条记录，实际 summary=%+v", summary)
	}

	updated, err := server.store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatalf("查询更新后的渠道失败: %v", err)
	}
	if !updated.ScheduledCheckEnabled {
		t.Fatalf("缺少 scheduled_check_enabled 列时应保留旧值 true")
	}
	if updated.ScheduledCheckModel != "old-model" {
		t.Fatalf("缺少 scheduled_check_model 列时应保留旧值 old-model，实际为 %q", updated.ScheduledCheckModel)
	}
	if updated.ScheduledCheckIntervalMinutes != 17 || updated.ScheduledCheckStartTime != "09:15" {
		t.Fatalf("missing CSV columns overwrote schedule: %+v", updated)
	}
	if !updated.ReachabilityEnabled || updated.ReachabilityIntervalMinutes != 120 {
		t.Fatalf("missing CSV columns overwrote reachability: %v/%d", updated.ReachabilityEnabled, updated.ReachabilityIntervalMinutes)
	}
	if updated.CooldownDetectionRules == nil || len(updated.CooldownDetectionRules.Rules) != 1 || updated.CooldownDetectionRules.Rules[0].Name != "preserved-rule" {
		t.Fatalf("缺少 cooldown_detection_rules 列时应保留旧规则，实际为 %#v", updated.CooldownDetectionRules)
	}
	if !updated.RetryOtherKeysOnFailure {
		t.Fatal("缺少 retry_other_keys_on_failure 列时应保留旧值 true")
	}
	if updated.SameChannelRetries != 4 {
		t.Fatalf("缺少 same_channel_retries 列时应保留旧值 4，实际为 %d", updated.SameChannelRetries)
	}
	if updated.Weight != 9 {
		t.Fatalf("缺少 weight 列时应保留旧值 9，实际为 %d", updated.Weight)
	}
	if !updated.OAuthQuotaPassthrough {
		t.Fatal("missing quota passthrough column should preserve true")
	}
	if !updated.Websockets {
		t.Fatal("缺少 websockets 列时应保留旧值 true")
	}
	if urls := updated.GetURLs(); len(urls) != 1 || urls[0] != "https://new.example.com" {
		t.Fatalf("期望 URL 已更新，实际为 %v", urls)
	}
	if len(updated.ModelEntries) != 2 || updated.ModelEntries[0].Model != "old-model" || updated.ModelEntries[1].Model != "new-model" {
		t.Fatalf("期望模型已更新，实际为 %+v", updated.ModelEntries)
	}
	keys, err := server.store.GetAPIKeys(ctx, created.ID)
	if err != nil {
		t.Fatalf("查询更新后的 key 失败: %v", err)
	}
	if len(keys) != 1 || keys[0].Priority != -19 || keys[0].Weight != 7 || keys[0].APIKey != "sk-old-key" || !slices.Equal(keys[0].AllowedModels, []string{"old-model"}) || !slices.Equal(keys[0].DetectedModels, []string{"old-upstream-model"}) {
		t.Fatalf("旧 CSV 缺少 api_key_allowed_models 列时应保留范围，实际为 %+v", keys)
	}
}

func TestAdminAPI_ImportChannelsCSV_MissingScheduledCheckColumnClearsInvalidLegacyValue(t *testing.T) {
	server := newInMemoryServer(t)
	ctx := context.Background()

	created, err := server.store.CreateConfig(ctx, &model.Config{
		Name:                  "Import-Clear-Scheduled",
		URLs:                  model.ChannelURLs{{URL: "https://old.example.com"}},
		Priority:              10,
		ModelEntries:          []model.ModelEntry{{Model: "old-model", RedirectModel: ""}},
		Enabled:               true,
		ScheduledCheckEnabled: true,
		ScheduledCheckModel:   "old-model",
	})
	if err != nil {
		t.Fatalf("创建现有渠道失败: %v", err)
	}
	if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID:   created.ID,
		KeyIndex:    0,
		APIKey:      "sk-old-key",
		KeyStrategy: model.KeyStrategySequential,
	}}); err != nil {
		t.Fatalf("创建现有 key 失败: %v", err)
	}

	csvContent := `name,urls,priority,models,model_redirects,enabled,api_key,key_strategy
Import-Clear-Scheduled,"[{""url"":""https://new.example.com""}]",20,new-model,{},true,sk-new-key,sequential
`

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "legacy-import-clear.csv")
	if err != nil {
		t.Fatalf("创建表单文件字段失败: %v", err)
	}
	if _, err := io.WriteString(part, csvContent); err != nil {
		t.Fatalf("写入CSV内容失败: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭writer失败: %v", err)
	}

	req := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	c, w := newTestContext(t, req)

	server.HandleImportChannelsCSV(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望状态码 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	var summary ChannelImportSummary
	mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &summary)
	if summary.Updated != 1 {
		t.Fatalf("期望更新1条记录，实际 summary=%+v", summary)
	}

	updated, err := server.store.GetConfig(ctx, created.ID)
	if err != nil {
		t.Fatalf("查询更新后的渠道失败: %v", err)
	}
	if updated.ScheduledCheckModel != "" {
		t.Fatalf("缺少 scheduled_check_model 列且旧值失效时应清空，实际为 %q", updated.ScheduledCheckModel)
	}
}

func TestAdminAPI_ImportChannelsCSV_InvalidURLRejected(t *testing.T) {
	server := newInMemoryServer(t)

	csvContent := `name,urls,priority,models,model_redirects,enabled,api_key,key_strategy
Bad-URL,"[{""url"":""https://bad.example.com/v1""}]",10,test-model,{},true,sk-import-key-1,sequential
Good-URL,"[{""url"":""https://good.example.com""}]",10,test-model,{},true,sk-import-key-2,sequential
`

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "test-import.csv")
	if err != nil {
		t.Fatalf("创建表单文件字段失败: %v", err)
	}
	if _, err := io.WriteString(part, csvContent); err != nil {
		t.Fatalf("写入CSV内容失败: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭writer失败: %v", err)
	}

	req := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	c, w := newTestContext(t, req)

	server.HandleImportChannelsCSV(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望状态码 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	var summary ChannelImportSummary
	mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &summary)

	imported := summary.Created + summary.Updated
	if imported != 1 {
		t.Fatalf("期望导入1条记录，实际: %d (Created: %d, Updated: %d, Skipped: %d, Errors: %v)",
			imported, summary.Created, summary.Updated, summary.Skipped, summary.Errors)
	}
	if summary.Skipped != 1 {
		t.Fatalf("期望Skipped=1，实际: %d (Errors: %v)", summary.Skipped, summary.Errors)
	}
	if len(summary.Errors) == 0 {
		t.Fatalf("期望有错误信息，但为空")
	}

	ctx := context.Background()
	configs, err := server.store.ListConfigs(ctx)
	if err != nil {
		t.Fatalf("查询渠道列表失败: %v", err)
	}

	var hasBad, hasGood bool
	for _, cfg := range configs {
		switch cfg.Name {
		case "Bad-URL":
			hasBad = true
		case "Good-URL":
			hasGood = true
		}
	}
	if hasBad {
		t.Fatalf("Bad-URL 不应被导入")
	}
	if !hasGood {
		t.Fatalf("Good-URL 应被导入")
	}
}

func TestAdminAPI_ImportChannelsCSV_InvalidScheduledCheckModelRejected(t *testing.T) {
	server := newInMemoryServer(t)

	csvContent := `name,urls,priority,models,model_redirects,enabled,api_key,key_strategy,scheduled_check_model
Bad-Scheduled-Model,"[{""url"":""https://bad.example.com""}]",10,test-model,{},true,sk-import-key-1,sequential,missing-model
`

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "test-import.csv")
	if err != nil {
		t.Fatalf("创建表单文件字段失败: %v", err)
	}
	if _, err := io.WriteString(part, csvContent); err != nil {
		t.Fatalf("写入CSV内容失败: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭writer失败: %v", err)
	}

	req := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	c, w := newTestContext(t, req)

	server.HandleImportChannelsCSV(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望状态码 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	var summary ChannelImportSummary
	mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &summary)
	if summary.Skipped != 1 || len(summary.Errors) == 0 {
		t.Fatalf("期望该行被跳过并返回错误，实际 summary=%+v", summary)
	}
	if !strings.Contains(summary.Errors[0], "scheduled_check_model") {
		t.Fatalf("期望错误包含 scheduled_check_model，实际: %v", summary.Errors)
	}
}

func TestAdminAPI_ImportChannelsCSV_RemovedProtocolColumnsAreIgnored(t *testing.T) {
	server := newInMemoryServer(t)

	csvContent := `name,urls,priority,models,model_redirects,protocol_transforms,enabled,api_key,key_strategy
Bad-Transforms,"[{""url"":""https://bad.example.com""}]",10,test-model,{},"openai,gemini,openai",true,sk-import-key-1,sequential
Good-Transforms,"[{""url"":""https://good.example.com""}]",10,test-model,{},openai,true,sk-import-key-2,sequential
`

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "test-import.csv")
	if err != nil {
		t.Fatalf("创建表单文件字段失败: %v", err)
	}
	if _, err := io.WriteString(part, csvContent); err != nil {
		t.Fatalf("写入CSV内容失败: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭writer失败: %v", err)
	}

	req := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	c, w := newTestContext(t, req)

	server.HandleImportChannelsCSV(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望状态码 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	var summary ChannelImportSummary
	mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &summary)
	if summary.Created != 2 || summary.Skipped != 0 {
		t.Fatalf("removed protocol columns should be ignored, summary=%+v", summary)
	}

	ctx := context.Background()
	configs, err := server.store.ListConfigs(ctx)
	if err != nil {
		t.Fatalf("查询渠道列表失败: %v", err)
	}

	var hasBad, hasGood bool
	for _, cfg := range configs {
		switch cfg.Name {
		case "Bad-Transforms":
			hasBad = true
		case "Good-Transforms":
			hasGood = true
		}
	}
	if !hasBad || !hasGood {
		t.Fatalf("both rows should be imported when obsolete columns are ignored: bad=%v good=%v", hasBad, hasGood)
	}
}

func TestAdminAPI_ImportChannelsCSV_PrunesURLSelectorStateForUpdatedChannel(t *testing.T) {
	server := newInMemoryServer(t)
	ctx := context.Background()

	targetCfg, err := server.store.CreateConfig(ctx, &model.Config{
		Name:         "Import-Prune-Target",
		URLs:         channelURLsForTest("https://old-import.example.com", "https://keep-import.example.com"),
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "m1", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建目标渠道失败: %v", err)
	}
	if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID:   targetCfg.ID,
		KeyIndex:    0,
		APIKey:      "sk-target-import",
		KeyStrategy: model.KeyStrategySequential,
	}}); err != nil {
		t.Fatalf("创建目标渠道 key 失败: %v", err)
	}

	otherCfg, err := server.store.CreateConfig(ctx, &model.Config{
		Name:         "Import-Prune-Other",
		URLs:         model.ChannelURLs{{URL: "https://other-import.example.com"}},
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "m1", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建其他渠道失败: %v", err)
	}

	server.urlSelector.RecordLatency(targetCfg.ID, "https://old-import.example.com", 10*time.Millisecond)
	server.urlSelector.RecordLatency(targetCfg.ID, "https://keep-import.example.com", 20*time.Millisecond)
	server.urlSelector.CooldownURL(targetCfg.ID, "https://old-import.example.com")
	server.urlSelector.RecordLatency(otherCfg.ID, "https://other-import.example.com", 30*time.Millisecond)

	csvContent := `name,urls,priority,models,model_redirects,enabled,api_key,key_strategy
Import-Prune-Target,"[{""url"":""https://keep-import.example.com""}]",10,m1,{},true,sk-target-import,sequential
`

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "import-prune.csv")
	if err != nil {
		t.Fatalf("创建表单文件字段失败: %v", err)
	}
	if _, err := io.WriteString(part, csvContent); err != nil {
		t.Fatalf("写入CSV内容失败: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭writer失败: %v", err)
	}

	req := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	c, w := newTestContext(t, req)

	server.HandleImportChannelsCSV(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望状态码 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	var summary ChannelImportSummary
	mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &summary)
	if summary.Updated < 1 {
		t.Fatalf("期望至少更新1条记录，实际 summary=%+v", summary)
	}

	if _, ok := server.urlSelector.latencies[urlKey{channelID: targetCfg.ID, url: "https://old-import.example.com"}]; ok {
		t.Fatalf("期望导入更新后旧URL latency状态被清理")
	}
	if _, ok := server.urlSelector.cooldowns[urlKey{channelID: targetCfg.ID, url: "https://old-import.example.com"}]; ok {
		t.Fatalf("期望导入更新后旧URL cooldown状态被清理")
	}
	if _, ok := server.urlSelector.latencies[urlKey{channelID: targetCfg.ID, url: "https://keep-import.example.com"}]; !ok {
		t.Fatalf("期望保留更新后URL的状态")
	}
	if _, ok := server.urlSelector.latencies[urlKey{channelID: otherCfg.ID, url: "https://other-import.example.com"}]; !ok {
		t.Fatalf("期望其他渠道状态不受影响")
	}
}

func TestAdminAPI_ImportChannelsCSV_CleansOrphanedURLDisabledStateForNameUpdate(t *testing.T) {
	server := newInMemoryServer(t)
	ctx := context.Background()

	targetCfg, err := server.store.CreateConfig(ctx, &model.Config{
		Name:         "Import-URL-State",
		URLs:         channelURLsForTest("https://old-import-state.example.com", "https://keep-import-state.example.com"),
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "m1", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建目标渠道失败: %v", err)
	}
	if err := server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{
		ChannelID:   targetCfg.ID,
		KeyIndex:    0,
		APIKey:      "sk-import-state",
		KeyStrategy: model.KeyStrategySequential,
	}}); err != nil {
		t.Fatalf("创建目标渠道 key 失败: %v", err)
	}

	otherCfg, err := server.store.CreateConfig(ctx, &model.Config{
		Name:         "Import-URL-State-Other",
		URLs:         model.ChannelURLs{{URL: "https://other-import-state.example.com"}},
		Priority:     10,
		ModelEntries: []model.ModelEntry{{Model: "m1", RedirectModel: ""}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("创建其他渠道失败: %v", err)
	}

	if err := server.store.SetURLDisabled(ctx, targetCfg.ID, "https://old-import-state.example.com", true); err != nil {
		t.Fatalf("禁用旧 URL 失败: %v", err)
	}
	if err := server.store.SetURLDisabled(ctx, targetCfg.ID, "https://keep-import-state.example.com", true); err != nil {
		t.Fatalf("禁用保留 URL 失败: %v", err)
	}
	if err := server.store.SetURLDisabled(ctx, otherCfg.ID, "https://other-import-state.example.com", true); err != nil {
		t.Fatalf("禁用其他渠道 URL 失败: %v", err)
	}

	csvContent := `name,urls,priority,models,model_redirects,enabled,api_key,key_strategy
Import-URL-State,"[{""url"":""https://keep-import-state.example.com""}]",10,m1,{},true,sk-import-state,sequential
`

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "import-url-state.csv")
	if err != nil {
		t.Fatalf("创建表单文件字段失败: %v", err)
	}
	if _, err := io.WriteString(part, csvContent); err != nil {
		t.Fatalf("写入CSV内容失败: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭writer失败: %v", err)
	}

	req := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	c, w := newTestContext(t, req)

	server.HandleImportChannelsCSV(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望状态码 200, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}

	var summary ChannelImportSummary
	mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &summary)
	if summary.Updated < 1 {
		t.Fatalf("期望按名称更新已有渠道，实际 summary=%+v", summary)
	}

	disabledURLs, err := server.store.LoadDisabledURLs(ctx)
	if err != nil {
		t.Fatalf("加载禁用 URL 状态失败: %v", err)
	}
	if slices.Contains(disabledURLs[targetCfg.ID], "https://old-import-state.example.com") {
		t.Fatalf("期望 CSV 更新后旧 URL 禁用状态被清理")
	}
	if !slices.Contains(disabledURLs[targetCfg.ID], "https://keep-import-state.example.com") {
		t.Fatalf("期望保留 URL 的禁用状态仍存在")
	}
	if !slices.Contains(disabledURLs[otherCfg.ID], "https://other-import-state.example.com") {
		t.Fatalf("期望其他渠道禁用状态不受影响")
	}
}

// TestAdminAPI_ExportImportRoundTrip 测试完整的导出-导入循环
/**
 * @brief 验证 CSV 导出后重新导入可恢复渠道设置和凭据。
 * @param t 测试上下文。
 */
func TestAdminAPI_ExportImportRoundTrip(t *testing.T) {
	// 创建测试环境
	server := newInMemoryServer(t)

	ctx := context.Background()

	// 步骤1：创建原始测试数据
	originalConfig := &model.Config{
		Name:                        "RoundTrip-Test",
		URLs:                        model.ChannelURLs{{URL: "https://roundtrip.example.com"}},
		Priority:                    15,
		Websockets:                  true,
		ReachabilityEnabled:         true,
		ReachabilityIntervalMinutes: 17,
		ModelEntries: []model.ModelEntry{
			{Model: "model-a", RedirectModel: ""},
			{Model: "model-b", RedirectModel: ""},
			{Model: "old-model", RedirectModel: "new-model"},
		},
		Enabled: true,
		CooldownDetectionRules: &model.CooldownDetectionRules{Rules: []model.CooldownDetectionRule{{
			Enabled: true, Name: "Round-trip cooldown", Priority: 0, StatusCodes: []int{429},
			Scope: model.CooldownScopeKey, Mode: model.CooldownModeFixed, CooldownSeconds: 90,
		}}},
	}

	created, err := server.store.CreateConfig(ctx, originalConfig)
	if err != nil {
		t.Fatalf("创建原始渠道失败: %v", err)
	}

	// 创建API Keys
	apiKeys := []*model.APIKey{
		{
			ChannelID:   created.ID,
			KeyIndex:    0,
			APIKey:      "sk-roundtrip-key-1",
			KeyStrategy: model.KeyStrategySequential,
		},
		{
			ChannelID:   created.ID,
			KeyIndex:    1,
			APIKey:      "sk-roundtrip-key-2",
			KeyStrategy: model.KeyStrategySequential,
		},
	}

	if err := server.store.CreateAPIKeysBatch(ctx, apiKeys); err != nil {
		t.Fatalf("创建API Keys失败: %v", err)
	}
	// 步骤2：导出CSV
	exportC, exportW := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/export", nil))
	server.HandleExportChannelsCSV(exportC)

	if exportW.Code != http.StatusOK {
		t.Fatalf("导出失败，状态码: %d", exportW.Code)
	}

	exportedCSV := exportW.Body.Bytes()

	// 步骤3：删除原始数据
	if err := server.store.DeleteConfig(ctx, created.ID); err != nil {
		t.Fatalf("删除原始渠道失败: %v", err)
	}

	// 步骤4：重新导入CSV
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "roundtrip.csv")
	if err != nil {
		t.Fatalf("创建表单文件字段失败: %v", err)
	}
	if _, err := part.Write(exportedCSV); err != nil {
		t.Fatalf("写入CSV内容失败: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭writer失败: %v", err)
	}

	// [INFO] 修复：使用bytes.NewReader创建新的读取器
	importReq := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
	importReq.Header.Set("Content-Type", writer.FormDataContentType())
	importC, importW := newTestContext(t, importReq)
	server.HandleImportChannelsCSV(importC)

	if importW.Code != http.StatusOK {
		t.Fatalf("导入失败，状态码: %d, 响应: %s", importW.Code, importW.Body.String())
	}

	// 步骤5：验证数据完整性
	configs, err := server.store.ListConfigs(ctx)
	if err != nil {
		t.Fatalf("查询渠道列表失败: %v", err)
	}

	var restoredConfig *model.Config
	for _, cfg := range configs {
		if cfg.Name == "RoundTrip-Test" {
			restoredConfig = cfg
			break
		}
	}

	if restoredConfig == nil {
		t.Fatalf("未找到恢复的渠道 RoundTrip-Test")
	}

	// 验证字段完整性
	if restoredConfig.GetURLs()[0] != originalConfig.GetURLs()[0] {
		t.Errorf("URL不匹配: 期望 %v, 实际 %v", originalConfig.GetURLs(), restoredConfig.GetURLs())
	}

	if restoredConfig.Priority != originalConfig.Priority {
		t.Errorf("Priority不匹配: 期望 %d, 实际 %d", originalConfig.Priority, restoredConfig.Priority)
	}
	if restoredConfig.Websockets != originalConfig.Websockets {
		t.Errorf("Websockets不匹配: 期望 %t, 实际 %t", originalConfig.Websockets, restoredConfig.Websockets)
	}
	if !restoredConfig.ReachabilityEnabled || restoredConfig.ReachabilityIntervalMinutes != 17 {
		t.Fatalf("CSV restored reachability = %v/%d, want true/17", restoredConfig.ReachabilityEnabled, restoredConfig.ReachabilityIntervalMinutes)
	}

	if len(restoredConfig.ModelEntries) != len(originalConfig.ModelEntries) {
		t.Errorf("ModelEntries数量不匹配: 期望 %d, 实际 %d", len(originalConfig.ModelEntries), len(restoredConfig.ModelEntries))
	}
	if restoredConfig.CooldownDetectionRules == nil || len(restoredConfig.CooldownDetectionRules.Rules) != 1 {
		t.Fatalf("冷却探测规则未恢复: %#v", restoredConfig.CooldownDetectionRules)
	}
	restoredRule := restoredConfig.CooldownDetectionRules.Rules[0]
	if restoredRule.Name != "Round-trip cooldown" || restoredRule.Scope != model.CooldownScopeKey || restoredRule.CooldownSeconds != 90 {
		t.Fatalf("恢复的冷却探测规则不匹配: %#v", restoredRule)
	}
	// 验证API Keys
	restoredKeys, err := server.store.GetAPIKeys(ctx, restoredConfig.ID)
	if err != nil {
		t.Fatalf("查询恢复的API Keys失败: %v", err)
	}

	if len(restoredKeys) != len(apiKeys) {
		t.Errorf("API Keys数量不匹配: 期望 %d, 实际 %d", len(apiKeys), len(restoredKeys))
	}
}

// ==================== 边界条件测试 ====================

// TestAdminAPI_ImportCSV_InvalidFormat 测试无效CSV格式
func TestAdminAPI_ImportCSV_InvalidFormat(t *testing.T) {
	server := newInMemoryServer(t)

	// 缺少必要字段的CSV
	invalidCSV := `name,urls
Test-Invalid,"[{""url"":""https://invalid.com""}]"
`

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "invalid.csv")
	if err != nil {
		t.Fatalf("创建表单文件字段失败: %v", err)
	}
	if _, err := io.WriteString(part, invalidCSV); err != nil {
		t.Fatalf("写入CSV内容失败: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭writer失败: %v", err)
	}

	// [INFO] 修复：使用bytes.NewReader创建新的读取器
	req := newRequest(http.MethodPost, "/admin/channels/import", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	c, w := newTestContext(t, req)
	server.HandleImportChannelsCSV(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("期望状态码 400, 实际 %d, 响应: %s", w.Code, w.Body.String())
	}
	resp := mustParseAPIResponse[json.RawMessage](t, w.Body.Bytes())
	if resp.Success {
		t.Fatalf("期望 success=false, 实际=true, data=%s", string(resp.Data))
	}
	if !strings.Contains(resp.Error, "缺少必需列") {
		t.Fatalf("期望错误包含“缺少必需列”，实际 error=%q", resp.Error)
	}
}

// TestAdminAPI_ExportCSV_EmptyDatabase 测试空数据库导出
func TestAdminAPI_ExportCSV_EmptyDatabase(t *testing.T) {
	server := newInMemoryServer(t)

	c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/channels/export", nil))
	server.HandleExportChannelsCSV(c)

	if w.Code != http.StatusOK {
		t.Fatalf("期望状态码 200, 实际 %d", w.Code)
	}

	// 解析CSV
	csvReader := csv.NewReader(w.Body)
	records, err := csvReader.ReadAll()
	if err != nil {
		t.Fatalf("解析CSV失败: %v", err)
	}

	// 空数据库应该只有header行
	if len(records) != 1 {
		t.Errorf("空数据库导出应该只有1行（header），实际: %d", len(records))
	}
}

// TestHealthEndpoint 测试健康检查端点
func TestHealthEndpoint(t *testing.T) {
	server := newInMemoryServer(t)

	r := gin.New()
	server.SetupRoutes(r)

	// 测试健康检查端点
	w := serveHTTP(t, r, newRequest(http.MethodGet, "/health", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("期望状态码 200，实际: %d, 响应: %s", w.Code, w.Body.String())
	}

	type healthData struct {
		Status string `json:"status"`
	}
	resp := mustParseAPIResponse[healthData](t, w.Body.Bytes())
	if !resp.Success {
		t.Fatalf("success=false, error=%q", resp.Error)
	}
	if resp.Data.Status != "ok" {
		t.Fatalf("期望 status='ok'，实际: %v", resp.Data.Status)
	}
}

func TestAdminAPI_CSVKeyPriorityValidation(t *testing.T) {
	server := newInMemoryServer(t)
	type invalidCase struct{ column, value string }
	cases := []invalidCase{{"weight", "-1"}, {"weight", "10001"}, {"weight", "1.5"}}
	for _, priorities := range []string{`[1]`, `[1,2,3]`, `[1.5,0]`, `[null,0]`, `[10000000,0]`, `[-100000,0]`} {
		cases = append(cases, invalidCase{"api_key_priorities", priorities})
	}
	for _, weights := range []string{`[1]`, `[1.5,0]`, `[null,0]`, `[-1,0]`, `[10001,0]`} {
		cases = append(cases, invalidCase{"api_key_weights", weights})
	}
	for _, tc := range cases {
		var data bytes.Buffer
		csvWriter := csv.NewWriter(&data)
		if err := csvWriter.WriteAll([][]string{
			{"name", "api_key", "urls", "models", tc.column},
			{"invalid-routing", "sk-one,sk-two", `[{"url":"https://api.example.com"}]`, "model-1", tc.value},
		}); err != nil {
			t.Fatal(err)
		}
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreateFormFile("file", "priorities.csv")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(data.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		req := newRequest(http.MethodPost, "/admin/channels/import", &body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		c, w := newTestContext(t, req)
		server.HandleImportChannelsCSV(c)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		var summary ChannelImportSummary
		mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &summary)
		if summary.Skipped != 1 || summary.Created != 0 || len(summary.Errors) != 1 || !strings.Contains(summary.Errors[0], tc.column) {
			t.Fatalf("%s %s: %+v", tc.column, tc.value, summary)
		}
	}
}

func TestAdminAPI_CSVReorderedKeysRetainDiscovery(t *testing.T) {
	server := newInMemoryServer(t)
	ctx := context.Background()
	cfg, err := server.store.CreateConfig(ctx, &model.Config{Name: "review-reordered", URLs: model.ChannelURLs{{URL: "https://example.com"}}, ModelEntries: []model.ModelEntry{{Model: "auto", RedirectModel: "a"}, {Model: "auto", RedirectModel: "b"}}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	err = server.store.CreateAPIKeysBatch(ctx, []*model.APIKey{{ChannelID: cfg.ID, KeyIndex: 0, APIKey: "key-a", AllowedModels: []string{"auto"}, DetectedModels: []string{"a"}}, {ChannelID: cfg.ID, KeyIndex: 1, APIKey: "key-b", AllowedModels: []string{"auto"}, DetectedModels: []string{"b"}}})
	if err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	csvWriter := csv.NewWriter(&data)
	if err := csvWriter.WriteAll([][]string{{"name", "urls", "api_key", "model_entries_json"}, {"review-reordered", `[{"url":"https://example.com"}]`, "key-b,key-a", `[{"model":"auto","redirect_model":"a"},{"model":"auto","redirect_model":"b"}]`}}); err != nil {
		t.Fatal(err)
	}
	csvContent := data.String()
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "old.csv")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(part, csvContent); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := newRequest(http.MethodPost, "/admin/channels/import", body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	c, w := newTestContext(t, req)
	server.HandleImportChannelsCSV(c)
	var summary ChannelImportSummary
	mustUnmarshalAPIResponseData(t, w.Body.Bytes(), &summary)
	if summary.Updated != 1 {
		t.Fatalf("import: %s", w.Body.String())
	}
	keys, err := server.store.GetAPIKeys(ctx, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || !slices.Equal(keys[0].DetectedModels, []string{"b"}) || !slices.Equal(keys[1].DetectedModels, []string{"a"}) {
		t.Fatalf("lost detection: key0=%+v key1=%+v", keys[0], keys[1])
	}
}
