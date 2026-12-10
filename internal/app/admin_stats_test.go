package app

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"testing"
	"time"

	"ccLoad/internal/model"

	"github.com/gin-gonic/gin"
)

func TestMetricsRejectsUnboundedBuckets(t *testing.T) {
	server, _, cleanup := setupAdminTestServer(t)
	defer cleanup()
	start := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, query    string
		status, points int
	}{
		{"at limit", fmt.Sprintf("range=custom&start_time=%d&end_time=%d&bucket_min=1", start.UnixMilli(), start.Add(9999*time.Minute).UnixMilli()), 200, 10000},
		{"over limit", fmt.Sprintf("range=custom&start_time=%d&end_time=%d&bucket_min=1", start.UnixMilli(), start.Add(10000*time.Minute).UnixMilli()), 400, 0},
		{"epoch to present", "range=custom&start_time=0&end_time=1767225600000&bucket_min=1", 400, 0},
		{"extreme start", "range=custom&start_time=-9223372036854775808&end_time=1767225600000&bucket_min=1", 400, 0},
		{"duration overflow", "bucket_min=153722868", 400, 0},
		{"integer overflow", "bucket_min=9223372036854775808", 400, 0},
		{"zero", "bucket_min=0", 400, 0},
		{"negative", "bucket_min=-1", 400, 0},
		{"not integer", "bucket_min=1.5", 400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w := newTestContext(t, newRequest(http.MethodGet, "/dashboard/metrics?"+tc.query, nil))
			server.HandleMetrics(c)
			if w.Code != tc.status {
				t.Fatalf("status=%d, want %d: %s", w.Code, tc.status, w.Body.String())
			}
			response := mustParseAPIResponse[[]model.MetricPoint](t, w.Body.Bytes())
			if response.Success != (tc.status == http.StatusOK) || len(response.Data) != tc.points {
				t.Fatalf("success=%t points=%d, want status=%d points=%d", response.Success, len(response.Data), tc.status, tc.points)
			}
			if tc.status == http.StatusBadRequest && response.Error == "" {
				t.Fatal("missing validation error")
			}
			if tc.status == http.StatusOK && w.Header().Get("X-CCLoad-Duration-Ms") != "599940000" {
				t.Fatalf("metrics duration=%q, want 599940000 ms", w.Header().Get("X-CCLoad-Duration-Ms"))
			}
		})
	}
}

func TestStatsHealthTimeline_UsesSecondsForAvgTimes(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "timeline-channel",
		URLs:         model.ChannelURLs{{URL: "https://example.com"}},
		ModelEntries: []model.ModelEntry{{Model: "claude-test"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig: %v", err)
	}
	end := time.Date(2026, 1, 2, 0, 10, 0, 0, time.UTC)
	start := end.Add(-4 * time.Hour)
	if err := store.AddLog(ctx, &model.LogEntry{
		Time:          model.JSONTime{Time: end.Add(-30 * time.Minute)},
		Model:         "claude-test",
		ActualModel:   "claude-test",
		ChannelID:     cfg.ID,
		LogSource:     model.LogSourceProxy,
		StatusCode:    200,
		Message:       "ok",
		Duration:      2.3,
		IsStreaming:   true,
		FirstByteTime: 1.5,
	}); err != nil {
		t.Fatalf("写入日志失败: %v", err)
	}

	query := fmt.Sprintf("/admin/stats?range=custom&start_time=%d&end_time=%d&health_timeline=1", start.UnixMilli(), end.UnixMilli())
	c, w := newTestContext(t, newRequest(http.MethodGet, query, nil))
	server.HandleStats(c)
	type statsResp struct {
		Stats []model.StatsEntry `json:"stats"`
	}
	stats := mustParseAPIResponse[statsResp](t, w.Body.Bytes()).Data.Stats
	if len(stats) != 1 {
		t.Fatalf("stats=%d entries, want 1: %s", len(stats), w.Body.String())
	}
	if len(stats[0].HealthTimeline) != 48 {
		t.Fatalf("期望 health timeline 长度=48，实际=%d", len(stats[0].HealthTimeline))
	}

	var found bool
	for _, point := range stats[0].HealthTimeline {
		if point.SuccessCount == 1 && point.ErrorCount == 0 {
			found = true
			if math.Abs(point.AvgFirstByteTime-1.5) > 1e-9 {
				t.Fatalf("AvgFirstByteTime 期望≈1.5(秒)，实际=%v", point.AvgFirstByteTime)
			}
			if math.Abs(point.AvgDuration-2.3) > 1e-9 {
				t.Fatalf("AvgDuration 期望≈2.3(秒)，实际=%v", point.AvgDuration)
			}
			break
		}
	}
	if !found {
		t.Fatalf("未找到包含写入日志的时间桶")
	}
}

/**
 * @brief 验证自定义范围首尾请求和桶边界在统计 API 中保持一致
 * @param t 测试上下文
 */
func TestStatsHealthTimeline_CountsRangeAndBucketEdges(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "timeline-edges",
		URLs:         model.ChannelURLs{{URL: "https://example.com"}},
		ModelEntries: []model.ModelEntry{{Model: "test-model"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig: %v", err)
	}
	start := time.Date(2026, 1, 2, 0, 0, 0, 137_000_000, time.UTC)
	end := start.Add(48*time.Minute + time.Millisecond)
	bucket := time.Minute + time.Millisecond
	for _, entry := range []struct {
		time   time.Time
		status int
	}{
		{start.Add(-time.Millisecond), 500},
		{start, 200},
		{start.Add(bucket - time.Millisecond), 429},
		{start.Add(bucket), 200},
		{end.Add(-time.Millisecond), 200},
		{end, 500},
		{end.Add(time.Millisecond), 500},
	} {
		if err := store.AddLog(ctx, &model.LogEntry{
			Time:       model.JSONTime{Time: entry.time},
			Model:      "test-model",
			ChannelID:  cfg.ID,
			LogSource:  model.LogSourceProxy,
			StatusCode: entry.status,
		}); err != nil {
			t.Fatalf("AddLog: %v", err)
		}
	}

	type counts struct{ success, errorCount, rateLimited int }
	for _, tc := range []struct {
		name         string
		since, until time.Time
		bucket       time.Duration
		counts       map[int]counts
	}{
		{"exact edges", start, end, bucket, map[int]counts{0: {1, 1, 1}, 1: {1, 0, 0}, 47: {1, 1, 0}}},
		{"same start second", start.Add(500 * time.Millisecond), end.Add(500 * time.Millisecond), bucket, map[int]counts{0: {1, 1, 1}, 47: {1, 2, 0}}},
		{"short range", start, start.Add(30 * time.Millisecond), time.Millisecond, map[int]counts{0: {1, 0, 0}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			since, until := tc.since, tc.until
			query := fmt.Sprintf("/admin/stats?range=custom&start_time=%d&end_time=%d&health_timeline=1", since.UnixMilli(), until.UnixMilli())
			c, w := newTestContext(t, newRequest(http.MethodGet, query, nil))
			server.HandleStats(c)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d: %s", w.Code, w.Body.String())
			}
			response := mustParseAPIResponse[struct {
				Stats       []model.StatsEntry `json:"stats"`
				TimelineEnd int64              `json:"health_timeline_end"`
			}](t, w.Body.Bytes()).Data
			if response.TimelineEnd != until.UnixMilli() || len(response.Stats) != 1 || len(response.Stats[0].HealthTimeline) != 48 {
				t.Fatalf("unexpected stats response: %+v", response)
			}

			stats := response.Stats[0]
			var success, failures int
			for i, point := range stats.HealthTimeline {
				if wantStart := since.Add(min(time.Duration(i)*tc.bucket, until.Sub(since))); !point.Ts.Equal(wantStart) {
					t.Fatalf("bucket %d start=%v, want %v", i, point.Ts, wantStart)
				}
				if got := (counts{point.SuccessCount, point.ErrorCount, point.RateLimitedCount}); got != tc.counts[i] {
					t.Fatalf("bucket %d counts=%+v, want %+v", i, got, tc.counts[i])
				}
				success += point.SuccessCount
				failures += point.ErrorCount
			}
			if stats.Success != success || stats.Error != failures || stats.Total != success+failures {
				t.Fatalf("stats=%d success, %d errors, %d total, want %d success, %d errors, %d total", stats.Success, stats.Error, stats.Total, success, failures, success+failures)
			}
		})
	}
}

// 当日开始不足4小时时，窗口仍须以当前时刻结尾：最近的请求落在最后一个桶，而不是让末尾桶落在未来。
func TestHealthTimelineToday_EndsAtNowWhenDayIsShorterThanWindow(t *testing.T) {
	_, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "timeline-early-day",
		URLs:         model.ChannelURLs{{URL: "https://example.com"}},
		ModelEntries: []model.ModelEntry{{Model: "claude-test"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig: %v", err)
	}
	now := time.Date(2026, 1, 2, 1, 0, 0, 137_000_000, time.UTC)
	dayStart := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	if err := store.AddLog(ctx, &model.LogEntry{
		Time:       model.JSONTime{Time: now},
		Model:      "claude-test",
		ChannelID:  cfg.ID,
		LogSource:  model.LogSourceProxy,
		StatusCode: 200,
		Message:    "ok",
	}); err != nil {
		t.Fatalf("写入日志失败: %v", err)
	}

	lf := model.LogFilter{LogSource: model.LogSourceProxy}
	stats, err := store.GetStats(ctx, dayStart, now, &lf, true)
	if err != nil || len(stats) != 1 {
		t.Fatalf("GetStats: %v, entries=%d", err, len(stats))
	}
	params := healthTimelineParams(dayStart, now, &lf, true)
	rows, err := store.GetHealthTimeline(ctx, params)
	if err != nil {
		t.Fatalf("GetHealthTimeline: %v", err)
	}
	fillHealthTimeline(stats, params, rows)

	points := stats[0].HealthTimeline
	if len(points) != healthTimelineBuckets {
		t.Fatalf("health points=%d, want %d", len(points), healthTimelineBuckets)
	}
	if want := now.Add(-4 * time.Hour); !points[0].Ts.Equal(want) {
		t.Fatalf("first bucket ts=%v, want %v", points[0].Ts, want)
	}
	if last := points[len(points)-1]; last.SuccessCount != 1 {
		t.Fatalf("恰好位于查询终点的请求应落在最后一个桶，实际 last=%+v", last)
	}
}

func TestHealthPointJSON_EmptyBucketOnlyCarriesTimestampAndRate(t *testing.T) {
	ts := time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		point model.HealthPoint
		want  map[string]any
	}{
		{"no data", model.HealthPoint{Ts: ts, SuccessRate: -1}, map[string]any{"ts": "2026-10-06T00:00:00Z", "rate": -1.0}},
		// 全失败桶的 rate=0 必须保留，前端靠它区分“无数据”和“全部失败”
		{"all failed", model.HealthPoint{Ts: ts, SuccessRate: 0, ErrorCount: 2}, map[string]any{"ts": "2026-10-06T00:00:00Z", "rate": 0.0, "error": 2.0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.point)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var got map[string]any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("字段集合不符: got=%s", raw)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Fatalf("%s: got=%v want=%v (%s)", k, got[k], v, raw)
				}
			}
		})
	}
}

// 健康时间线、逐渠道拆分和 RPM 都是额外查询/大体积字段，只有显式需要的页面才拿到。
func TestStatsEndpoints_HeavyFieldsAreOptIn(t *testing.T) {
	server, store, cleanup := setupAdminTestServer(t)
	defer cleanup()

	ctx := context.Background()
	cfg, err := store.CreateConfig(ctx, &model.Config{
		Name:         "opt-in-channel",
		URLs:         model.ChannelURLs{{URL: "https://example.com"}},
		ModelEntries: []model.ModelEntry{{Model: "m1"}},
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateConfig: %v", err)
	}
	if err := store.AddLog(ctx, &model.LogEntry{
		Time:           model.JSONTime{Time: time.Now()},
		ChannelID:      cfg.ID,
		Model:          "m1",
		ClientProtocol: "anthropic",
		LogSource:      model.LogSourceProxy,
		StatusCode:     http.StatusOK,
		Duration:       0.5,
	}); err != nil {
		t.Fatalf("AddLog: %v", err)
	}

	type statsResp struct {
		Stats []map[string]json.RawMessage `json:"stats"`
	}
	statsHas := func(query, field string) bool {
		t.Helper()
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/stats?range=today"+query, nil))
		server.HandleStats(c)
		stats := mustParseAPIResponse[statsResp](t, w.Body.Bytes()).Data.Stats
		if len(stats) != 1 {
			t.Fatalf("stats%s=%d entries, want 1: %s", query, len(stats), w.Body.String())
		}
		_, ok := stats[0][field]
		return ok
	}
	if statsHas("", "health_timeline") {
		t.Fatal("默认 stats 不应附带 health_timeline")
	}
	if !statsHas("&health_timeline=1", "health_timeline") {
		t.Fatal("health_timeline=1 时应附带 health_timeline")
	}
	// 统计结果有缓存，附带时间线的请求不能污染之后的默认请求
	if statsHas("", "health_timeline") {
		t.Fatal("health_timeline=1 之后的默认 stats 不应附带 health_timeline")
	}

	metricsHasChannels := func(query string) bool {
		t.Helper()
		c, w := newTestContext(t, newRequest(http.MethodGet, "/admin/metrics?range=today&bucket_min=5"+query, nil))
		server.HandleMetrics(c)
		for _, point := range mustParseAPIResponse[[]map[string]json.RawMessage](t, w.Body.Bytes()).Data {
			if _, ok := point["channels"]; ok {
				return true
			}
		}
		return false
	}
	if metricsHasChannels("") {
		t.Fatal("默认 metrics 不应附带逐渠道 channels")
	}
	if !metricsHasChannels("&by_channel=1") {
		t.Fatal("by_channel=1 时应附带逐渠道 channels")
	}

	summaryFields := func(handler func(*gin.Context), identity *WebIdentity) map[string]json.RawMessage {
		t.Helper()
		c, w := newTestContext(t, newRequest(http.MethodGet, "/summary?range=today", nil))
		if identity != nil {
			c.Set(webIdentityContextKey, *identity)
		}
		handler(c)
		return mustParseAPIResponse[map[string]json.RawMessage](t, w.Body.Bytes()).Data
	}
	dashboard := summaryFields(server.HandleDashboardSummary, &WebIdentity{Role: model.WebRoleAdmin})
	if _, ok := dashboard["rpm_stats"]; ok {
		t.Fatalf("dashboard summary 不应计算 rpm_stats: %v", dashboard)
	}
	if string(dashboard["total_requests"]) != "1" {
		t.Fatalf("dashboard total_requests=%s, want 1", dashboard["total_requests"])
	}
	public := summaryFields(server.HandlePublicSummary, nil)
	for _, field := range []string{"rpm_stats", "duration_seconds", "is_today", "range"} {
		if _, ok := public[field]; !ok {
			t.Fatalf("public summary 缺少 %s: %v", field, public)
		}
	}
}

func TestStatsHealthTimeline_RollingRangesUseSelectedWindow(t *testing.T) {
	for _, hours := range []int{1, 6, 24} {
		t.Run(fmt.Sprintf("last_%dh", hours), func(t *testing.T) {
			server, store, cleanup := setupAdminTestServer(t)
			defer cleanup()
			ctx := context.Background()
			cfg, err := store.CreateConfig(ctx, &model.Config{
				Name: "rolling-channel", URLs: model.ChannelURLs{{URL: "https://example.com"}},
				ModelEntries: []model.ModelEntry{{Model: "test-model"}}, Enabled: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.AddLog(ctx, &model.LogEntry{
				Time: model.JSONTime{Time: time.Now().Add(-time.Minute)}, Model: "test-model",
				ChannelID: cfg.ID, StatusCode: 200,
			}); err != nil {
				t.Fatal(err)
			}
			query := fmt.Sprintf("/admin/stats?range=last_%dh&health_timeline=1", hours)
			before := time.Now()
			c, w := newTestContext(t, newRequest(http.MethodGet, query, nil))
			server.HandleStats(c)
			after := time.Now()
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			type statsResponse struct {
				Stats    []model.StatsEntry `json:"stats"`
				Duration float64            `json:"duration_seconds"`
				Live     bool               `json:"is_today"`
			}
			resp := mustParseAPIResponse[statsResponse](t, w.Body.Bytes()).Data
			if !resp.Live || resp.Duration != float64(hours*3600) {
				t.Fatalf("unexpected stats response: %+v", resp)
			}
			if len(resp.Stats) != 1 || len(resp.Stats[0].HealthTimeline) != 48 {
				t.Fatalf("unexpected timeline: %+v", resp.Stats)
			}
			points := resp.Stats[0].HealthTimeline
			window := time.Duration(hours) * time.Hour
			start := points[0].Ts
			if start.Before(before.Add(-window).Truncate(time.Second)) || start.After(after.Add(-window)) {
				t.Fatalf("start=%v, expected selected %dh window", start, hours)
			}
			bucket := window / 48
			if !points[47].Ts.Equal(start.Add(47 * bucket)) {
				t.Fatalf("last bucket=%v, start=%v, bucket=%v", points[47].Ts, start, bucket)
			}
		})
	}
}
