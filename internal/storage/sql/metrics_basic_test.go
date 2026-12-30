package sql_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"ccLoad/internal/model"
	sqlstore "ccLoad/internal/storage/sql"
)

func TestMetrics_BasicQueriesAndFilters(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	// 两个渠道：用于覆盖 type/name 过滤与交集逻辑
	openaiCfg, err := store.CreateConfig(ctx, &model.Config{
		Name:           "openai-main",
		URLs:           model.ChannelURLs{{URL: "https://example.com"}},
		Priority:       10,
		Enabled:        true,
		CostMultiplier: 0.85,
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-4o"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig openai failed: %v", err)
	}
	anthCfg, err := store.CreateConfig(ctx, &model.Config{
		Name:     "anthropic-1",
		URLs:     model.ChannelURLs{{URL: "https://example.com"}},
		Priority: 20,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "claude-3-5-sonnet-latest"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig anthropic failed: %v", err)
	}

	now := time.Now()
	start := now.Add(-2 * time.Minute)
	end := now.Add(1 * time.Minute)

	// openai: success + error + cancelled(499)
	// anthropic: success
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{Time: model.JSONTime{Time: now}, ChannelID: openaiCfg.ID, Model: "gpt-4o", ClientProtocol: "openai", UpstreamProtocol: "openai", StatusCode: 200, Duration: 0.1, IsStreaming: true, FirstByteTime: 0.01, InputTokens: 10, OutputTokens: 20, Cost: 0.01, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: openaiCfg.ID, Model: "gpt-4o", ClientProtocol: "openai", UpstreamProtocol: "openai", StatusCode: 500, Duration: 0.2, IsStreaming: false, InputTokens: 1, OutputTokens: 2, Cost: 0.02, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: openaiCfg.ID, Model: "gpt-4o", ClientProtocol: "openai", UpstreamProtocol: "openai", StatusCode: 499, Duration: 0.3, IsStreaming: true, FirstByteTime: 0.02, InputTokens: 999, OutputTokens: 999, Cost: 9.99, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: anthCfg.ID, Model: "claude-3-5-sonnet-latest", ClientProtocol: "anthropic", UpstreamProtocol: "anthropic", StatusCode: 200, Duration: 0.4, IsStreaming: false, InputTokens: 3, OutputTokens: 4, Cost: 0.03, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: openaiCfg.ID, Model: "gpt-4o", ClientProtocol: "openai", UpstreamProtocol: "openai", StatusCode: 200, Duration: 0.05, IsStreaming: false, InputTokens: 100, OutputTokens: 200, Cost: 1.23, LogSource: model.LogSourceManualTest},
		{Time: model.JSONTime{Time: now}, ChannelID: openaiCfg.ID, Model: "gpt-4o", ClientProtocol: "anthropic", UpstreamProtocol: "openai", StatusCode: 500, Duration: 0.05, LogSource: model.LogSourceScheduledCheck},
		{Time: model.JSONTime{Time: now}, ChannelID: 0, ClientProtocol: "codex", StatusCode: 502, Message: "exhausted backends", LogSource: model.LogSourceProxy},
	}); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	// GetDistinctModels：无过滤 + 按实际上游协议过滤。
	modelsAll, err := store.GetDistinctModels(ctx, start, end, nil)
	if err != nil {
		t.Fatalf("GetDistinctModels(all) failed: %v", err)
	}
	if len(modelsAll) < 2 {
		t.Fatalf("GetDistinctModels(all) got %v, want >=2", modelsAll)
	}
	modelsOpenAI, err := store.GetDistinctModels(ctx, start, end, &model.LogFilter{UpstreamProtocol: "openai"})
	if err != nil {
		t.Fatalf("GetDistinctModels(openai) failed: %v", err)
	}
	if len(modelsOpenAI) != 1 || modelsOpenAI[0] != "gpt-4o" {
		t.Fatalf("GetDistinctModels(openai) got %v, want [gpt-4o]", modelsOpenAI)
	}
	statusCodes, err := store.GetDistinctStatusCodes(ctx, start, end, &model.LogFilter{UpstreamProtocol: "openai", LogSource: model.LogSourceProxy})
	if err != nil {
		t.Fatalf("GetDistinctStatusCodes(openai) failed: %v", err)
	}
	if got, want := statusCodes, []int{200, 499, 500}; !slices.Equal(got, want) {
		t.Fatalf("GetDistinctStatusCodes(openai) got %v, want %v", got, want)
	}
	allStatusCodes, err := store.GetDistinctStatusCodes(ctx, start, end, &model.LogFilter{LogSource: model.LogSourceProxy})
	if err != nil {
		t.Fatalf("GetDistinctStatusCodes(all) failed: %v", err)
	}
	if got, want := allStatusCodes, []int{200, 499, 500, 502}; !slices.Equal(got, want) {
		t.Fatalf("GetDistinctStatusCodes(all) got %v, want %v", got, want)
	}

	// GetChannelSuccessRates：openai 成功率 1/2（499 不纳入口径）
	rates, err := store.GetChannelSuccessRates(ctx, start)
	if err != nil {
		t.Fatalf("GetChannelSuccessRates failed: %v", err)
	}
	r := rates[openaiCfg.ID]
	if r.SampleCount != 2 || r.SuccessRate < 0.49 || r.SuccessRate > 0.51 {
		t.Fatalf("openai success rate=%v sample=%d, want ~0.5 and 2", r.SuccessRate, r.SampleCount)
	}

	// GetStats：覆盖 applyChannelFilter(nil) + 渠道信息批量填充 + RPM 降级路径
	stats, err := store.GetStats(ctx, start, end, nil, false)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}
	if len(stats) < 2 {
		t.Fatalf("GetStats len=%d, want >=2", len(stats))
	}
	clientStats, err := store.GetStats(ctx, start, end, &model.LogFilter{
		ClientProtocol: "openai",
		LogSource:      model.LogSourceProxy,
	}, false)
	if err != nil {
		t.Fatalf("GetStats(client protocol) failed: %v", err)
	}
	if len(clientStats) != 1 || clientStats[0].Success != 1 || clientStats[0].Error != 1 || clientStats[0].Total != 2 {
		t.Fatalf("GetStats(client protocol)=%+v, want one 1/1 proxy entry excluding 499", clientStats)
	}
	foundOpenAI := false
	for _, e := range stats {
		if e.ChannelID != nil && int64(*e.ChannelID) == openaiCfg.ID && e.Model == "gpt-4o" {
			foundOpenAI = true
			if e.Total != 2 || e.Success != 1 || e.Error != 1 {
				t.Fatalf("openai stats=%+v, want total=2 success=1 error=1 (exclude 499)", e)
			}
			if e.ChannelName == "" || e.ChannelPriority == nil || e.ChannelAuthType != model.AuthTypeAPIKey {
				t.Fatalf("expected channel info filled, got %+v", e)
			}
			if e.CostMultiplierMin == nil || *e.CostMultiplierMin != 0.85 || e.CostMultiplierMax == nil || *e.CostMultiplierMax != 0.85 {
				t.Fatalf("expected cost_multiplier range [0.85,0.85] in stats entry, got %+v", e)
			}

			encoded, err := json.Marshal(e)
			if err != nil {
				t.Fatalf("marshal stats entry failed: %v", err)
			}
			var payload map[string]any
			if err := json.Unmarshal(encoded, &payload); err != nil {
				t.Fatalf("unmarshal stats entry failed: %v", err)
			}
			if got, ok := payload["cost_multiplier_min"].(float64); !ok || got != 0.85 {
				t.Fatalf("expected cost_multiplier_min=0.85 in stats payload, got %+v", payload)
			}
			if got, ok := payload["cost_multiplier_max"].(float64); !ok || got != 0.85 {
				t.Fatalf("expected cost_multiplier_max=0.85 in stats payload, got %+v", payload)
			}
			if got := payload["channel_auth_type"]; got != model.AuthTypeAPIKey {
				t.Fatalf("expected channel_auth_type=api_key in stats payload, got %+v", payload)
			}
		}
	}
	if !foundOpenAI {
		t.Fatalf("missing openai stats entry")
	}

	// GetStatsLite：轻量版也应可用
	if _, err := store.GetStatsLite(ctx, start, end, nil); err != nil {
		t.Fatalf("GetStatsLite failed: %v", err)
	}

	// GetRPMStats：全局峰值/平均统计
	rpm, err := store.GetRPMStats(ctx, start, end, nil, false)
	if err != nil {
		t.Fatalf("GetRPMStats failed: %v", err)
	}
	if rpm.PeakRPM <= 0 || rpm.AvgRPM <= 0 {
		t.Fatalf("unexpected rpm stats: %+v", rpm)
	}

	// AggregateRangeWithFilter：覆盖渠道解析，并确保健康指标只统计代理请求。
	pts, err := store.AggregateRangeWithFilter(ctx, start, end, time.Minute, &model.LogFilter{
		ChannelNameLike: "openai",
		ClientProtocol:  "openai",
		LogSource:       model.LogSourceProxy,
	})
	if err != nil {
		t.Fatalf("AggregateRangeWithFilter failed: %v", err)
	}
	if len(pts) == 0 {
		t.Fatalf("AggregateRangeWithFilter returned empty points")
	}
	metricSuccess := 0
	metricError := 0
	for _, p := range pts {
		metricSuccess += p.Success
		metricError += p.Error
	}
	if metricSuccess != 1 || metricError != 1 {
		t.Fatalf("proxy metrics success=%d error=%d, want 1/1; manual and scheduled checks must be excluded", metricSuccess, metricError)
	}

	// 空结果：触发 buildEmptyMetricPoints 路径
	emptyPts, err := store.AggregateRangeWithFilter(ctx, start, end, time.Minute, &model.LogFilter{})
	if err != nil {
		t.Fatalf("AggregateRangeWithFilter(empty) failed: %v", err)
	}
	if len(emptyPts) == 0 {
		t.Fatalf("expected empty metric points series, got len=0")
	}

	// 触发 QueryBuilder.WhereIn：GetStats 带 type+name 过滤走 applyChannelFilter
	filteredStats, err := store.GetStats(ctx, start, end, &model.LogFilter{
		ChannelNameLike: "openai",
	}, false)
	if err != nil {
		t.Fatalf("GetStats(filtered) failed: %v", err)
	}
	if len(filteredStats) != 1 {
		t.Fatalf("GetStats(filtered) len=%d, want 1", len(filteredStats))
	}

	manualStats, err := store.GetStats(ctx, start, end, &model.LogFilter{LogSource: model.LogSourceManualTest}, false)
	if err != nil {
		t.Fatalf("GetStats(manual_test) failed: %v", err)
	}
	if len(manualStats) != 1 || manualStats[0].Total != 1 || manualStats[0].Success != 1 {
		t.Fatalf("manual test stats=%+v, want one success record", manualStats)
	}

	// GetTodayChannelCosts：覆盖今日成本聚合
	costs, err := store.GetTodayChannelCosts(ctx, now.Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("GetTodayChannelCosts failed: %v", err)
	}
	if _, ok := costs[openaiCfg.ID]; !ok {
		t.Fatalf("expected openai cost entry in map")
	}

	// 覆盖 SQLStore 的底层 DB wrapper：Ping/Query/Exec/BeginTx/GetHealthTimeline
	ss := store.(*sqlstore.SQLStore)
	if err := ss.Ping(ctx); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}
	row := ss.QueryRowContext(ctx, "SELECT 1")
	var one int
	if err := row.Scan(&one); err != nil || one != 1 {
		t.Fatalf("QueryRowContext got (%d,%v), want (1,nil)", one, err)
	}
	rows, err := ss.QueryContext(ctx, "SELECT 1")
	if err != nil {
		t.Fatalf("QueryContext failed: %v", err)
	}
	_ = rows.Close()
	if _, err := ss.ExecContext(ctx, "SELECT 1"); err != nil {
		t.Fatalf("ExecContext failed: %v", err)
	}
	tx, err := ss.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		t.Fatalf("BeginTx failed: %v", err)
	}
	_ = tx.Rollback()
	hlRows, err := ss.GetHealthTimeline(ctx, model.HealthTimelineParams{
		SinceMs: 0, UntilMs: time.Now().UnixMilli(), BucketMs: 60000,
		Filter: &model.LogFilter{LogSource: model.LogSourceAll},
	})
	if err != nil {
		t.Fatalf("GetHealthTimeline failed: %v", err)
	}
	_ = hlRows

	// CleanupLogsBefore：删除所有日志
	if err := store.CleanupLogsBefore(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("CleanupLogsBefore failed: %v", err)
	}
}

func TestMetrics_TokenSpeedUsesSuccessfulOutputAndEffectiveDuration(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "speed-channel",
		URLs:         model.ChannelURLs{{URL: "https://example.com"}},
		Enabled:      true,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o"}},
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	now := time.Now()
	logs := []*model.LogEntry{
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 200, IsStreaming: true, Duration: 4, FirstByteTime: 1, OutputTokens: 60, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 200, Duration: 2, OutputTokens: 20, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 200, IsStreaming: true, Duration: 1.2, FirstByteTime: 0.6, OutputTokens: 12, LogSource: model.LogSourceProxy},
		// 含推理 Token：隐藏推理在首字前生成，按总耗时 27 秒计
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 200, IsStreaming: true, Duration: 27, FirstByteTime: 25, OutputTokens: 654, ReasoningTokens: 516, LogSource: model.LogSourceProxy},
		// 无推理 Token 但首字 > 3 秒：视为首字前有隐藏生成，按总耗时 10 秒计
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 200, IsStreaming: true, Duration: 10, FirstByteTime: 6, OutputTokens: 100, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 500, Duration: 1, OutputTokens: 1000, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 499, Duration: 1, OutputTokens: 1000, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 200, Duration: 1, LogSource: model.LogSourceProxy},
	}
	if err := store.BatchAddLogs(ctx, logs); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	stats, err := store.GetStats(ctx, now.Add(-time.Minute), now.Add(time.Minute), &model.LogFilter{LogSource: model.LogSourceProxy}, false)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}
	if len(stats) != 1 || stats[0].SpeedOutputTokens == nil || *stats[0].SpeedOutputTokens != 846 ||
		stats[0].SpeedDurationSeconds == nil || math.Abs(*stats[0].SpeedDurationSeconds-43.2) > 1e-9 {
		t.Fatalf("speed aggregates = %+v, want 846 tokens over 43.2 seconds", stats)
	}
}

// 首字/耗时均值只算成功请求，并返回各自样本数供渠道/合计行加权。
func TestMetrics_TimingAveragesUseSuccessfulSamples(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "timing-channel",
		URLs:         model.ChannelURLs{{URL: "https://example.com"}},
		Enabled:      true,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o"}},
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	now := time.Now()
	logs := []*model.LogEntry{
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 200, IsStreaming: true, Duration: 4, FirstByteTime: 1, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 200, Duration: 2, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 502, IsStreaming: true, Duration: 10, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 499, IsStreaming: true, Duration: 30, FirstByteTime: 5, LogSource: model.LogSourceProxy},
	}
	if err := store.BatchAddLogs(ctx, logs); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	stats, err := store.GetStats(ctx, now.Add(-time.Minute), now.Add(time.Minute), &model.LogFilter{LogSource: model.LogSourceProxy}, false)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}
	if len(stats) != 1 {
		t.Fatalf("stats len=%d, want 1", len(stats))
	}
	got := stats[0]
	if got.AvgFirstByteTimeSeconds == nil || *got.AvgFirstByteTimeSeconds != 1 || got.FirstByteSampleCount != 1 {
		t.Fatalf("first byte avg/samples = %v/%d, want 1/1", got.AvgFirstByteTimeSeconds, got.FirstByteSampleCount)
	}
	if got.AvgDurationSeconds == nil || *got.AvgDurationSeconds != 3 || got.DurationSampleCount != 2 {
		t.Fatalf("duration avg/samples = %v/%d, want 3/2", got.AvgDurationSeconds, got.DurationSampleCount)
	}
}

func TestMetrics_UpstreamProtocolFilterUsesPersistedAttemptProtocol(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	nativeOpenAI, err := store.CreateConfig(ctx, &model.Config{
		Name:     "native-openai",
		URLs:     model.ChannelURLs{{URL: "https://openai.example.com"}},
		Priority: 10,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "native-model"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig native-openai failed: %v", err)
	}
	anthropic, err := store.CreateConfig(ctx, &model.Config{
		Name:     "anthropic",
		URLs:     model.ChannelURLs{{URL: "https://anthropic.example.com"}},
		Priority: 20,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "bridge-model"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig anthropic failed: %v", err)
	}
	geminiOnly, err := store.CreateConfig(ctx, &model.Config{
		Name:     "gemini-only",
		URLs:     model.ChannelURLs{{URL: "https://gemini.example.com"}},
		Priority: 30,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "skip-model"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig gemini-only failed: %v", err)
	}

	now := time.Now()
	start := now.Add(-time.Minute)
	end := now.Add(time.Minute)
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{Time: model.JSONTime{Time: now}, ChannelID: nativeOpenAI.ID, Model: "native-model", UpstreamProtocol: "openai", StatusCode: 200, Duration: 0.1, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: anthropic.ID, Model: "bridge-model", UpstreamProtocol: "openai", StatusCode: 200, Duration: 0.2, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: geminiOnly.ID, Model: "skip-model", UpstreamProtocol: "gemini", StatusCode: 200, Duration: 0.3, LogSource: model.LogSourceProxy},
	}); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	stats, err := store.GetStats(ctx, start, end, &model.LogFilter{
		UpstreamProtocol: "openai",
		LogSource:        model.LogSourceProxy,
	}, false)
	if err != nil {
		t.Fatalf("GetStats(openai) failed: %v", err)
	}
	gotStatsNames := make(map[string]bool)
	for _, entry := range stats {
		gotStatsNames[entry.ChannelName] = true
	}
	if len(gotStatsNames) != 2 || !gotStatsNames["native-openai"] || !gotStatsNames["anthropic"] {
		t.Fatalf("GetStats(openai) channel names=%v, want both attempts that actually used openai", gotStatsNames)
	}

	channels, err := store.GetDistinctChannels(ctx, start, end, &model.LogFilter{UpstreamProtocol: "openai", LogSource: model.LogSourceProxy})
	if err != nil {
		t.Fatalf("GetDistinctChannels(openai) failed: %v", err)
	}
	gotChannelNames := make([]string, 0, len(channels))
	for _, channel := range channels {
		gotChannelNames = append(gotChannelNames, channel.Name)
	}
	if len(gotChannelNames) != 2 || !slices.Contains(gotChannelNames, "native-openai") || !slices.Contains(gotChannelNames, "anthropic") {
		t.Fatalf("GetDistinctChannels(openai)=%v, want both openai attempts", gotChannelNames)
	}

	models, err := store.GetDistinctModels(ctx, start, end, &model.LogFilter{UpstreamProtocol: "openai", LogSource: model.LogSourceProxy})
	if err != nil {
		t.Fatalf("GetDistinctModels(openai) failed: %v", err)
	}
	if len(models) != 2 || !slices.Contains(models, "native-model") || !slices.Contains(models, "bridge-model") {
		t.Fatalf("GetDistinctModels(openai)=%v, want [bridge-model native-model]", models)
	}
}

func TestGetHealthTimeline_AppliesFullStatsFilter(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	openaiCfg, err := store.CreateConfig(ctx, &model.Config{
		Name:     "openai-main",
		URLs:     model.ChannelURLs{{URL: "https://example.com"}},
		Priority: 10,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-4o"},
			{Model: "gpt-4.1"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig openai failed: %v", err)
	}
	anthCfg, err := store.CreateConfig(ctx, &model.Config{
		Name:     "anthropic-main",
		URLs:     model.ChannelURLs{{URL: "https://example.com"}},
		Priority: 20,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "claude-3-5-sonnet"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig anthropic failed: %v", err)
	}

	now := time.Now().Truncate(time.Millisecond)
	authTokenID := int64(77)
	otherAuthTokenID := int64(88)
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{Time: model.JSONTime{Time: now}, ChannelID: openaiCfg.ID, Model: "gpt-4o", UpstreamProtocol: "openai", StatusCode: 200, AuthTokenID: authTokenID, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: openaiCfg.ID, Model: "gpt-4.1", UpstreamProtocol: "openai", StatusCode: 200, AuthTokenID: authTokenID, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: openaiCfg.ID, Model: "gpt-4o", UpstreamProtocol: "openai", StatusCode: 200, AuthTokenID: otherAuthTokenID, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: anthCfg.ID, Model: "gpt-4o", UpstreamProtocol: "anthropic", StatusCode: 200, AuthTokenID: authTokenID, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: openaiCfg.ID, Model: "gpt-4o", UpstreamProtocol: "openai", StatusCode: 200, AuthTokenID: authTokenID, LogSource: model.LogSourceManualTest},
	}); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	ss := store.(*sqlstore.SQLStore)
	rows, err := ss.GetHealthTimeline(ctx, model.HealthTimelineParams{
		SinceMs:  now.Add(-time.Minute).UnixMilli(),
		UntilMs:  now.Add(time.Minute).UnixMilli(),
		BucketMs: 60_000,
		Filter: &model.LogFilter{
			UpstreamProtocol: "openai",
			ChannelNameLike:  "main",
			ModelLike:        "gpt-4",
			AuthTokenID:      &authTokenID,
			LogSource:        model.LogSourceProxy,
		},
	})
	if err != nil {
		t.Fatalf("GetHealthTimeline failed: %v", err)
	}

	if len(rows) != 2 {
		t.Fatalf("GetHealthTimeline rows=%+v, want exactly two filtered openai/gpt-4 proxy rows for token %d", rows, authTokenID)
	}
	for _, row := range rows {
		if int64(row.ChannelID) != openaiCfg.ID {
			t.Fatalf("row channel_id=%d, want %d", row.ChannelID, openaiCfg.ID)
		}
		if row.Model != "gpt-4o" && row.Model != "gpt-4.1" {
			t.Fatalf("row model=%q, want gpt-4o or gpt-4.1", row.Model)
		}
		if row.Success != 1 || row.ErrorCount != 0 {
			t.Fatalf("row counts=%+v, want one success and no errors", row)
		}
	}
}

func TestMetrics_LastSuccessAndLastFailedRequest(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:     "last-success-channel",
		URLs:     model.ChannelURLs{{URL: "https://example.com"}},
		Priority: 10,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-4o"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	now := time.Now().Truncate(time.Millisecond)
	successAt := now.Add(-30 * time.Second)
	failedAt := now.Add(-10 * time.Second)
	cancelledAt := now.Add(-5 * time.Second)

	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{Time: model.JSONTime{Time: successAt}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 200, Message: "ok", LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: failedAt}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 429, Message: "rate limit exceeded", LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: failedAt}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 500, Message: "upstream failed later", LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: cancelledAt}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 499, Message: "client cancelled", LogSource: model.LogSourceProxy},
	}); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	stats, err := store.GetStats(ctx, now.Add(-time.Minute), now.Add(time.Minute), nil, false)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}

	for _, e := range stats {
		if e.ChannelID == nil || int64(*e.ChannelID) != cfg.ID || e.Model != "gpt-4o" {
			continue
		}
		if e.LastSuccessAt == nil || *e.LastSuccessAt != successAt.UnixMilli() {
			t.Fatalf("LastSuccessAt=%v, want %d", e.LastSuccessAt, successAt.UnixMilli())
		}
		if e.LastSuccessID == nil || *e.LastSuccessID <= 0 {
			t.Fatalf("LastSuccessID=%v, want positive id", e.LastSuccessID)
		}
		wantLastRequestAt := failedAt.UnixMilli()
		if e.LastRequestAt == nil || *e.LastRequestAt != wantLastRequestAt {
			t.Fatalf("LastRequestAt=%v, want %d", e.LastRequestAt, wantLastRequestAt)
		}
		if e.LastRequestID == nil || *e.LastRequestID <= 0 {
			t.Fatalf("LastRequestID=%v, want positive id", e.LastRequestID)
		}
		if e.LastRequestStatus == nil || *e.LastRequestStatus != 500 {
			t.Fatalf("LastRequestStatus=%v, want 500", e.LastRequestStatus)
		}
		if e.LastRequestMessage != "upstream failed later" {
			t.Fatalf("LastRequestMessage=%q, want upstream failed later", e.LastRequestMessage)
		}
		return
	}

	t.Fatalf("stats missing channel %d model gpt-4o: %+v", cfg.ID, stats)
}

func TestMetrics_ChannelLevelLastRequestIDsExposeTieBreakForFrontEndAggregation(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:     "multi-model-channel",
		URLs:     model.ChannelURLs{{URL: "https://example.com"}},
		Priority: 10,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-4o"},
			{Model: "gpt-4.1"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	now := time.Now().Truncate(time.Millisecond)
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 200, Message: "ok-a", LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4.1", StatusCode: 500, Message: "fail-b", LogSource: model.LogSourceProxy},
	}); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	stats, err := store.GetStats(ctx, now.Add(-time.Minute), now.Add(time.Minute), nil, false)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}

	idsByModel := make(map[string]int64, 2)
	for _, e := range stats {
		if e.ChannelID == nil || int64(*e.ChannelID) != cfg.ID {
			continue
		}
		if e.LastRequestID == nil || *e.LastRequestID <= 0 {
			t.Fatalf("model %s LastRequestID=%v, want positive id", e.Model, e.LastRequestID)
		}
		if e.LastRequestStatus == nil || *e.LastRequestStatus != 500 {
			t.Fatalf("model %s LastRequestStatus=%v, want channel latest status 500", e.Model, e.LastRequestStatus)
		}
		if e.LastRequestMessage != "fail-b" {
			t.Fatalf("model %s LastRequestMessage=%q, want channel latest message fail-b", e.Model, e.LastRequestMessage)
		}
		idsByModel[e.Model] = *e.LastRequestID
	}

	if len(idsByModel) != 2 {
		t.Fatalf("idsByModel=%v, want 2 models", idsByModel)
	}
	if idsByModel["gpt-4.1"] != idsByModel["gpt-4o"] {
		t.Fatalf("want channel-level latest request id shared across entries, got %+v", idsByModel)
	}
}

func TestMetrics_ChannelPeakRPMMergesModelsPerMinute(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:     "peak-channel",
		URLs:     model.ChannelURLs{{URL: "https://example.com"}},
		Priority: 10,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-4o"},
			{Model: "gpt-4.1"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	// 两个分钟桶的渠道合计都是 3，单模型峰值都是 2；各模型峰值相加会得到错误的 4。
	minuteA := time.Now().Add(-10 * time.Minute).Truncate(time.Minute).Add(10 * time.Second)
	minuteB := minuteA.Add(5 * time.Minute)
	logAt := func(at time.Time, modelName string, status int) *model.LogEntry {
		return &model.LogEntry{Time: model.JSONTime{Time: at}, ChannelID: cfg.ID, Model: modelName, StatusCode: status, LogSource: model.LogSourceProxy}
	}
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		logAt(minuteA, "gpt-4o", 200),
		logAt(minuteA, "gpt-4o", 200),
		logAt(minuteA, "gpt-4.1", 500),
		logAt(minuteA, "gpt-4.1", 499), // 客户端取消不计入 RPM
		logAt(minuteB, "gpt-4o", 200),
		logAt(minuteB, "gpt-4.1", 200),
		logAt(minuteB, "gpt-4.1", 200),
	}); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	stats, err := store.GetStats(ctx, minuteA.Add(-time.Hour), minuteB.Add(time.Minute), nil, false)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}

	seen := 0
	for _, e := range stats {
		if e.ChannelID == nil || int64(*e.ChannelID) != cfg.ID {
			continue
		}
		seen++
		if e.PeakRPM == nil || *e.PeakRPM != 2 {
			t.Fatalf("model %s PeakRPM=%v, want 2", e.Model, e.PeakRPM)
		}
		if e.ChannelPeakRPM == nil || *e.ChannelPeakRPM != 3 {
			t.Fatalf("model %s ChannelPeakRPM=%v, want channel-wide 3", e.Model, e.ChannelPeakRPM)
		}
	}
	if seen != 2 {
		t.Fatalf("got %d entries for channel, want 2", seen)
	}
}

func TestMetrics_LastSuccessAtIgnoresCurrentRange(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:     "history-success-channel",
		URLs:     model.ChannelURLs{{URL: "https://example.com"}},
		Priority: 10,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-4o"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	now := time.Now().Truncate(time.Millisecond)
	oldSuccessAt := now.Add(-48 * time.Hour)
	recentFailedAt := now.Add(-10 * time.Second)

	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{Time: model.JSONTime{Time: oldSuccessAt}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 200, Message: "historic ok", LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: recentFailedAt}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 500, Message: "recent failed", LogSource: model.LogSourceProxy},
	}); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	stats, err := store.GetStats(ctx, now.Add(-time.Minute), now.Add(time.Minute), nil, false)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}

	for _, e := range stats {
		if e.ChannelID == nil || int64(*e.ChannelID) != cfg.ID || e.Model != "gpt-4o" {
			continue
		}
		if e.LastSuccessAt == nil || *e.LastSuccessAt != oldSuccessAt.UnixMilli() {
			t.Fatalf("LastSuccessAt=%v, want %d", e.LastSuccessAt, oldSuccessAt.UnixMilli())
		}
		if e.LastRequestAt == nil || *e.LastRequestAt != recentFailedAt.UnixMilli() {
			t.Fatalf("LastRequestAt=%v, want %d", e.LastRequestAt, recentFailedAt.UnixMilli())
		}
		return
	}

	t.Fatalf("stats missing channel %d model gpt-4o: %+v", cfg.ID, stats)
}

func TestMetrics_LastRequestAtIgnoresCurrentRange(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:     "history-request-channel",
		URLs:     model.ChannelURLs{{URL: "https://example.com"}},
		Priority: 10,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-4o"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	now := time.Now().Truncate(time.Millisecond)
	inRangeSuccessAt := now.Add(-30 * time.Second)
	latestFailedAt := now.Add(2 * time.Hour)

	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{Time: model.JSONTime{Time: inRangeSuccessAt}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 200, Message: "in-range ok", LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: latestFailedAt}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 502, Message: "latest failed outside range", LogSource: model.LogSourceProxy},
	}); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	stats, err := store.GetStats(ctx, now.Add(-time.Minute), now.Add(time.Minute), nil, false)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}

	for _, e := range stats {
		if e.ChannelID == nil || int64(*e.ChannelID) != cfg.ID || e.Model != "gpt-4o" {
			continue
		}
		if e.LastSuccessAt == nil || *e.LastSuccessAt != inRangeSuccessAt.UnixMilli() {
			t.Fatalf("LastSuccessAt=%v, want %d", e.LastSuccessAt, inRangeSuccessAt.UnixMilli())
		}
		if e.LastRequestAt == nil || *e.LastRequestAt != latestFailedAt.UnixMilli() {
			t.Fatalf("LastRequestAt=%v, want %d", e.LastRequestAt, latestFailedAt.UnixMilli())
		}
		if e.LastRequestStatus == nil || *e.LastRequestStatus != 502 {
			t.Fatalf("LastRequestStatus=%v, want 502", e.LastRequestStatus)
		}
		if e.LastRequestMessage != "latest failed outside range" {
			t.Fatalf("LastRequestMessage=%q, want latest failed outside range", e.LastRequestMessage)
		}
		return
	}

	t.Fatalf("stats missing channel %d model gpt-4o: %+v", cfg.ID, stats)
}

func TestMetrics_LastStateIsChannelLevelWithoutModelFilter(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:     "channel-level-state",
		URLs:     model.ChannelURLs{{URL: "https://example.com"}},
		Priority: 10,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "model-a"},
			{Model: "model-b"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	now := time.Now().Truncate(time.Millisecond)
	inRangeFailedAt := now.Add(-3 * time.Hour)
	latestSuccessAt := now.Add(-1 * time.Hour)

	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{Time: model.JSONTime{Time: inRangeFailedAt}, ChannelID: cfg.ID, Model: "model-b", StatusCode: 500, Message: "model b failed in range", LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: latestSuccessAt}, ChannelID: cfg.ID, Model: "model-a", StatusCode: 200, Message: "model a recovered after range", LogSource: model.LogSourceProxy},
	}); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	stats, err := store.GetStats(ctx, now.Add(-4*time.Hour), now.Add(-2*time.Hour), nil, false)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}

	for _, e := range stats {
		if e.ChannelID == nil || int64(*e.ChannelID) != cfg.ID || e.Model != "model-b" {
			continue
		}
		if e.LastSuccessAt == nil || *e.LastSuccessAt != latestSuccessAt.UnixMilli() {
			t.Fatalf("LastSuccessAt=%v, want channel latest success %d", e.LastSuccessAt, latestSuccessAt.UnixMilli())
		}
		if e.LastRequestAt == nil || *e.LastRequestAt != latestSuccessAt.UnixMilli() {
			t.Fatalf("LastRequestAt=%v, want channel latest request %d", e.LastRequestAt, latestSuccessAt.UnixMilli())
		}
		if e.LastRequestStatus == nil || *e.LastRequestStatus != 200 {
			t.Fatalf("LastRequestStatus=%v, want 200", e.LastRequestStatus)
		}
		if e.LastRequestMessage != "model a recovered after range" {
			t.Fatalf("LastRequestMessage=%q, want model a recovered after range", e.LastRequestMessage)
		}
		return
	}

	t.Fatalf("stats missing channel %d model model-b: %+v", cfg.ID, stats)
}

func TestMetrics_LastStateRespectsModelFilter(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:     "model-filter-state",
		URLs:     model.ChannelURLs{{URL: "https://example.com"}},
		Priority: 10,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "model-a"},
			{Model: "model-b"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	now := time.Now().Truncate(time.Millisecond)
	inRangeFailedAt := now.Add(-3 * time.Hour)
	latestSuccessAt := now.Add(-1 * time.Hour)

	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{Time: model.JSONTime{Time: inRangeFailedAt}, ChannelID: cfg.ID, Model: "model-b", StatusCode: 500, Message: "model b failed in range", LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: latestSuccessAt}, ChannelID: cfg.ID, Model: "model-a", StatusCode: 200, Message: "model a recovered after range", LogSource: model.LogSourceProxy},
	}); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	stats, err := store.GetStats(ctx, now.Add(-4*time.Hour), now.Add(-2*time.Hour), &model.LogFilter{
		Model:     "model-b",
		LogSource: model.LogSourceProxy,
	}, false)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}

	for _, e := range stats {
		if e.ChannelID == nil || int64(*e.ChannelID) != cfg.ID || e.Model != "model-b" {
			continue
		}
		if e.LastSuccessAt != nil {
			t.Fatalf("LastSuccessAt=%v, want nil for model-b", e.LastSuccessAt)
		}
		if e.LastRequestAt == nil || *e.LastRequestAt != inRangeFailedAt.UnixMilli() {
			t.Fatalf("LastRequestAt=%v, want model latest request %d", e.LastRequestAt, inRangeFailedAt.UnixMilli())
		}
		if e.LastRequestStatus == nil || *e.LastRequestStatus != 500 {
			t.Fatalf("LastRequestStatus=%v, want 500", e.LastRequestStatus)
		}
		return
	}

	t.Fatalf("stats missing channel %d model model-b: %+v", cfg.ID, stats)
}

func TestMetrics_LastStateIgnoresStatusCodeFilter(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:     "status-filter-channel",
		URLs:     model.ChannelURLs{{URL: "https://example.com"}},
		Priority: 10,
		Enabled:  true,
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-4o"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	now := time.Now().Truncate(time.Millisecond)
	successAt := now.Add(-30 * time.Second)
	failed500At := now.Add(-20 * time.Second)
	failed429At := now.Add(-10 * time.Second)

	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{Time: model.JSONTime{Time: successAt}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 200, Message: "historic ok", LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: failed500At}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 500, Message: "old failed", LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: failed429At}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 429, Message: "latest failed", LogSource: model.LogSourceProxy},
	}); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	statusCode := 500
	stats, err := store.GetStats(ctx, now.Add(-time.Minute), now.Add(time.Minute), &model.LogFilter{
		StatusCode: &statusCode,
		LogSource:  model.LogSourceProxy,
	}, false)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}

	for _, e := range stats {
		if e.ChannelID == nil || int64(*e.ChannelID) != cfg.ID || e.Model != "gpt-4o" {
			continue
		}
		if e.Success != 0 || e.Error != 1 || e.Total != 1 {
			t.Fatalf("filtered stats mismatch: success=%d error=%d total=%d", e.Success, e.Error, e.Total)
		}
		if e.LastSuccessAt == nil || *e.LastSuccessAt != successAt.UnixMilli() {
			t.Fatalf("LastSuccessAt=%v, want %d", e.LastSuccessAt, successAt.UnixMilli())
		}
		if e.LastRequestAt == nil || *e.LastRequestAt != failed429At.UnixMilli() {
			t.Fatalf("LastRequestAt=%v, want %d", e.LastRequestAt, failed429At.UnixMilli())
		}
		if e.LastRequestStatus == nil || *e.LastRequestStatus != 429 {
			t.Fatalf("LastRequestStatus=%v, want 429", e.LastRequestStatus)
		}
		if e.LastRequestMessage != "latest failed" {
			t.Fatalf("LastRequestMessage=%q, want latest failed", e.LastRequestMessage)
		}
		return
	}

	t.Fatalf("stats missing channel %d model gpt-4o: %+v", cfg.ID, stats)
}

func TestGetStats_PreservesZeroCostMultiplierForFreeChannels(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:           "free-channel",
		URLs:           model.ChannelURLs{{URL: "https://example.com"}},
		Priority:       1,
		Enabled:        true,
		CostMultiplier: 0,
		ModelEntries: []model.ModelEntry{
			{Model: "gpt-5.4"},
		},
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	now := time.Now()
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{
			Time:       model.JSONTime{Time: now},
			ChannelID:  cfg.ID,
			Model:      "gpt-5.4",
			StatusCode: 200,
			Duration:   0.1,
			Cost:       0.02,
			LogSource:  model.LogSourceProxy,
		},
	}); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	stats, err := store.GetStats(ctx, now.Add(-time.Minute), now.Add(time.Minute), nil, false)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}
	if len(stats) != 1 {
		t.Fatalf("GetStats len=%d, want 1", len(stats))
	}
	if stats[0].CostMultiplierMin == nil || stats[0].CostMultiplierMax == nil {
		t.Fatalf("expected cost_multiplier range [0,0], got min=%v max=%v", stats[0].CostMultiplierMin, stats[0].CostMultiplierMax)
	}
	if *stats[0].CostMultiplierMin != 0 || *stats[0].CostMultiplierMax != 0 {
		t.Fatalf("expected cost_multiplier range [0,0], got [%v,%v]", *stats[0].CostMultiplierMin, *stats[0].CostMultiplierMax)
	}
	if stats[0].EffectiveCost == nil {
		t.Fatalf("expected effective_cost=0, got nil")
	}
	if *stats[0].EffectiveCost != 0 {
		t.Fatalf("expected effective_cost=0, got %v", *stats[0].EffectiveCost)
	}
}

func TestGetStats_SumsTrafficAndKeepsUnmeteredEmpty(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now()

	var channelIDs []int64
	for _, name := range []string{"first", "last"} {
		cfg, err := store.CreateConfig(ctx, &model.Config{
			Name:         name,
			URLs:         model.ChannelURLs{{URL: "https://example.com"}},
			Enabled:      true,
			ModelEntries: []model.ModelEntry{{Model: "gpt-4o"}},
		})
		if err != nil {
			t.Fatalf("CreateConfig failed: %v", err)
		}
		channelIDs = append(channelIDs, cfg.ID)
	}

	entry := func(channelID int64, modelName string, status int) *model.LogEntry {
		return &model.LogEntry{
			Time: model.JSONTime{Time: now}, ChannelID: channelID, Model: modelName,
			StatusCode: status, LogSource: model.LogSourceProxy,
		}
	}
	// 一次请求先失败后换渠道成功，两条日志各有流量。
	failed := entry(channelIDs[0], "gpt-4o", 502)
	failed.TrafficIn, failed.TrafficOut = new(int64(10)), new(int64(200))
	succeeded := entry(channelIDs[1], "gpt-4o", 200)
	succeeded.TrafficIn, succeeded.TrafficOut = new(int64(2650)), new(int64(3200))
	empty := entry(channelIDs[1], "metered-empty", 200)
	empty.TrafficIn, empty.TrafficOut = new(int64(0)), new(int64(0))
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		failed, succeeded, empty,
		entry(channelIDs[1], "gpt-4o", 200),
		entry(channelIDs[1], "unmetered", 200),
	}); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	stats, err := store.GetStats(ctx, now.Add(-time.Minute), now.Add(time.Minute), nil, false)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}
	type key struct {
		channel string
		model   string
	}
	want := map[key][2]*int64{
		{"first", "gpt-4o"}:       {new(int64(10)), new(int64(200))},
		{"last", "gpt-4o"}:        {new(int64(2650)), new(int64(3200))},
		{"last", "metered-empty"}: {new(int64(0)), new(int64(0))},
		{"last", "unmetered"}:     {nil, nil},
	}
	got := make(map[key][2]*int64, len(stats))
	for _, entry := range stats {
		got[key{entry.ChannelName, entry.Model}] = [2]*int64{entry.TrafficIn, entry.TrafficOut}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("traffic = %+v, want %+v", got, want)
	}

	// 趋势分桶按渠道拆开同一批日志，两个渠道之和等于下面的跨渠道合计。
	points, err := store.AggregateRangeWithFilter(ctx, now, now, time.Minute, nil)
	if err != nil {
		t.Fatalf("AggregateRangeWithFilter failed: %v", err)
	}
	gotChannels := make(map[string][2]*int64)
	for _, point := range points {
		for name, metric := range point.Channels {
			gotChannels[name] = [2]*int64{metric.TrafficIn, metric.TrafficOut}
		}
	}
	wantChannels := map[string][2]*int64{
		"first": {new(int64(10)), new(int64(200))},
		"last":  {new(int64(2650)), new(int64(3200))},
	}
	if !reflect.DeepEqual(gotChannels, wantChannels) {
		t.Fatalf("channel traffic = %+v, want %+v", gotChannels, wantChannels)
	}

	// 趋势分桶跨渠道合计同一批日志；没有计量过的日志时保持为空。
	bucketTraffic := func(filter *model.LogFilter) (in, out []int64) {
		points, err := store.AggregateRangeWithFilter(ctx, now, now, time.Minute, filter)
		if err != nil {
			t.Fatalf("AggregateRangeWithFilter failed: %v", err)
		}
		for _, point := range points {
			if point.TrafficIn != nil {
				in = append(in, *point.TrafficIn)
			}
			if point.TrafficOut != nil {
				out = append(out, *point.TrafficOut)
			}
		}
		return in, out
	}
	if in, out := bucketTraffic(nil); !slices.Equal(in, []int64{2660}) || !slices.Equal(out, []int64{3400}) {
		t.Fatalf("bucket traffic in=%v out=%v, want [2660]/[3400]", in, out)
	}
	if in, out := bucketTraffic(&model.LogFilter{Model: "unmetered"}); in != nil || out != nil {
		t.Fatalf("unmetered bucket traffic in=%v out=%v, want none", in, out)
	}
}

func TestAggregateRangeWithFilter_CountsRateLimitedWithinError(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "rate-limited-channel",
		URLs:         model.ChannelURLs{{URL: "https://example.com"}},
		Enabled:      true,
		ModelEntries: []model.ModelEntry{{Model: "gpt-4o"}},
	})
	if err != nil {
		t.Fatalf("CreateConfig failed: %v", err)
	}

	now := time.Now()
	logs := []*model.LogEntry{
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 200, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 429, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 429, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 500, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: cfg.ID, Model: "gpt-4o", StatusCode: 429, LogSource: model.LogSourceManualTest},
	}
	if err := store.BatchAddLogs(ctx, logs); err != nil {
		t.Fatalf("BatchAddLogs failed: %v", err)
	}

	pts, err := store.AggregateRangeWithFilter(ctx, now.Add(-time.Minute), now.Add(time.Minute), time.Minute, &model.LogFilter{LogSource: model.LogSourceProxy})
	if err != nil {
		t.Fatalf("AggregateRangeWithFilter failed: %v", err)
	}
	success, errorCount, rateLimited := 0, 0, 0
	for _, p := range pts {
		success += p.Success
		errorCount += p.Error
		rateLimited += p.RateLimited
	}
	if success != 1 || errorCount != 3 || rateLimited != 2 {
		t.Fatalf("success=%d error=%d rate_limited=%d, want 1/3/2", success, errorCount, rateLimited)
	}
}

func TestAggregateRangeWithFilter_PreservesCancelledBillableUsage(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().Truncate(time.Minute).Add(10 * time.Second)
	if err := store.BatchAddLogs(ctx, []*model.LogEntry{
		{Time: model.JSONTime{Time: now}, ChannelID: 1, Model: "m1", ClientProtocol: "codex", StatusCode: 499,
			IsStreaming: true, FirstByteTime: 99, Duration: 100, InputTokens: 100, OutputTokens: 50,
			CacheReadInputTokens: 30, CacheCreationInputTokens: 20, Cost: 0.125, CostMultiplier: 2, LogSource: model.LogSourceProxy},
		{Time: model.JSONTime{Time: now}, ChannelID: 1, Model: "m1", ClientProtocol: "codex", StatusCode: 200,
			InputTokens: 999, Cost: 99, LogSource: model.LogSourceManualTest},
	}); err != nil {
		t.Fatal(err)
	}
	statusCancelled := 499
	for _, filter := range []*model.LogFilter{nil, {ClientProtocol: "codex", StatusCode: &statusCancelled}} {
		points, err := store.AggregateRangeWithFilter(ctx, now.Add(-time.Minute), now.Add(time.Minute), time.Minute, filter)
		if err != nil {
			t.Fatal(err)
		}
		var input, output, cacheRead, cacheCreation int64
		var cost, effective float64
		for _, point := range points {
			input += point.InputTokens
			output += point.OutputTokens
			cacheRead += point.CacheReadTokens
			cacheCreation += point.CacheCreationTokens
			if point.TotalCost != nil {
				cost += *point.TotalCost
			}
			if point.EffectiveCost != nil {
				effective += *point.EffectiveCost
			}
			if point.Success != 0 || point.Error != 0 || point.RateLimited != 0 || point.AvgFirstByteTimeSeconds != nil || point.AvgDurationSeconds != nil {
				t.Fatalf("cancelled request counted toward requests/latency: %+v", point)
			}
		}
		if input != 100 || output != 50 || cacheRead != 30 || cacheCreation != 20 || cost != 0.125 || effective != 0.25 {
			t.Fatalf("cancelled usage lost: input=%d output=%d cache_read=%d cache_creation=%d cost=%v effective=%v", input, output, cacheRead, cacheCreation, cost, effective)
		}
	}
}
