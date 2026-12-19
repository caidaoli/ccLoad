package app

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"ccLoad/internal/model"
)

/**
 * @brief 验证周日查询上一周时，区间仍以周一开始并以周日结束。
 * @param t 测试上下文。
 */
func TestGetTimeRange_LastWeekOnSunday(t *testing.T) {
	t.Parallel()

	loc := time.FixedZone("UTC+8", 8*3600)
	now := time.Date(2026, 1, 18, 12, 0, 0, 0, loc)
	start, end := (&PaginationParams{Range: "last_week"}).GetTimeRangeAt(now)
	wantStart := time.Date(2026, 1, 5, 0, 0, 0, 0, loc)
	wantEnd := time.Date(2026, 1, 11, 23, 59, 59, 999999999, loc)
	if !start.Equal(wantStart) || !end.Equal(wantEnd) {
		t.Fatalf("Sunday last_week=%v..%v, want %v..%v", start, end, wantStart, wantEnd)
	}
}

func TestGetTimeRange_LastMonthAtMonthEnd(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	for _, date := range []struct {
		year, month, day              int
		wantYear, wantMonth, wantDays int
	}{
		{2026, 3, 29, 2026, 2, 28},
		{2026, 3, 31, 2026, 2, 28},
		{2024, 3, 31, 2024, 2, 29},
		{2026, 5, 31, 2026, 4, 30},
		{2026, 1, 31, 2025, 12, 31},
	} {
		now := time.Date(date.year, time.Month(date.month), date.day, 12, 0, 0, 0, loc)
		start, end := (&PaginationParams{Range: "last_month"}).GetTimeRangeAt(now)
		wantStart := time.Date(date.wantYear, time.Month(date.wantMonth), 1, 0, 0, 0, 0, loc)
		wantEnd := time.Date(date.wantYear, time.Month(date.wantMonth), date.wantDays, 23, 59, 59, 999999999, loc)
		if !start.Equal(wantStart) || !end.Equal(wantEnd) {
			t.Errorf("now=%v: last_month=%v..%v, want %v..%v", now, start, end, wantStart, wantEnd)
		}
	}
}

func TestGetTimeRange_AllBranches(t *testing.T) {
	t.Parallel()

	loc := time.FixedZone("UTC", 0)
	now := time.Date(2026, 1, 15, 12, 34, 56, 0, loc) // 固定时间，避免跨午夜/DST导致用例抖动
	customStart := time.Date(2026, 1, 10, 8, 30, 0, 0, loc)
	customEnd := time.Date(2026, 1, 12, 19, 45, 30, 0, loc)

	cases := []struct {
		name      string
		rng       string
		startTime time.Time
		endTime   time.Time
		check     func(t *testing.T, start, end time.Time)
	}{
		{
			name: "today",
			rng:  "today",
			check: func(t *testing.T, start, end time.Time) {
				if !start.Equal(time.Date(2026, 1, 15, 0, 0, 0, 0, loc)) {
					t.Fatalf("start=%v, want 2026-01-15 00:00:00", start)
				}
				if !end.Equal(now) {
					t.Fatalf("end=%v, want now=%v", end, now)
				}
			},
		},
		{
			name: "yesterday",
			rng:  "yesterday",
			check: func(t *testing.T, start, end time.Time) {
				if !start.Equal(time.Date(2026, 1, 14, 0, 0, 0, 0, loc)) {
					t.Fatalf("start=%v, want 2026-01-14 00:00:00", start)
				}
				if !end.Equal(time.Date(2026, 1, 14, 23, 59, 59, 999999999, loc)) {
					t.Fatalf("end=%v, want 2026-01-14 23:59:59.999999999", end)
				}
			},
		},
		{
			name: "day_before_yesterday",
			rng:  "day_before_yesterday",
			check: func(t *testing.T, start, end time.Time) {
				if !start.Equal(time.Date(2026, 1, 13, 0, 0, 0, 0, loc)) {
					t.Fatalf("start=%v, want 2026-01-13 00:00:00", start)
				}
				if !end.Equal(time.Date(2026, 1, 13, 23, 59, 59, 999999999, loc)) {
					t.Fatalf("end=%v, want 2026-01-13 23:59:59.999999999", end)
				}
			},
		},
		{
			name: "this_week",
			rng:  "this_week",
			check: func(t *testing.T, start, end time.Time) {
				// 2026-01-15 是周四；本周一为 2026-01-12
				if !start.Equal(time.Date(2026, 1, 12, 0, 0, 0, 0, loc)) {
					t.Fatalf("start=%v, want 2026-01-12 00:00:00", start)
				}
				if !end.Equal(now) {
					t.Fatalf("end=%v, want now=%v", end, now)
				}
			},
		},
		{
			name: "last_week",
			rng:  "last_week",
			check: func(t *testing.T, start, end time.Time) {
				// 上周：2026-01-05(周一) ~ 2026-01-11(周日)
				if !start.Equal(time.Date(2026, 1, 5, 0, 0, 0, 0, loc)) {
					t.Fatalf("start=%v, want 2026-01-05 00:00:00", start)
				}
				if !end.Equal(time.Date(2026, 1, 11, 23, 59, 59, 999999999, loc)) {
					t.Fatalf("end=%v, want 2026-01-11 23:59:59.999999999", end)
				}
			},
		},
		{
			name: "this_month",
			rng:  "this_month",
			check: func(t *testing.T, start, end time.Time) {
				if !start.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, loc)) {
					t.Fatalf("start=%v, want 2026-01-01 00:00:00", start)
				}
				if !end.Equal(now) {
					t.Fatalf("end=%v, want now=%v", end, now)
				}
			},
		},
		{
			name:      "custom",
			rng:       "custom",
			startTime: customStart,
			endTime:   customEnd,
			check: func(t *testing.T, start, end time.Time) {
				if !start.Equal(customStart) {
					t.Fatalf("start=%v, want %v", start, customStart)
				}
				if !end.Equal(customEnd) {
					t.Fatalf("end=%v, want %v", end, customEnd)
				}
			},
		},
		{
			name: "unknown_defaults_to_today",
			rng:  "invalid_range",
			check: func(t *testing.T, start, end time.Time) {
				if !start.Equal(time.Date(2026, 1, 15, 0, 0, 0, 0, loc)) {
					t.Fatalf("start=%v, want 2026-01-15 00:00:00", start)
				}
				if !end.Equal(now) {
					t.Fatalf("end=%v, want now=%v", end, now)
				}
			},
		},
	}

	for _, hours := range []int{1, 6, 24} {
		rng := "last_" + strconv.Itoa(hours) + "h"
		cases = append(cases, struct {
			name      string
			rng       string
			startTime time.Time
			endTime   time.Time
			check     func(t *testing.T, start, end time.Time)
		}{name: rng, rng: rng, check: func(t *testing.T, start, end time.Time) {
			if !start.Equal(now.Add(-time.Duration(hours)*time.Hour)) || !end.Equal(now) {
				t.Fatalf("range=%s: got %v .. %v", rng, start, end)
			}
		}})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &PaginationParams{Range: tc.rng, StartTime: tc.startTime, EndTime: tc.endTime}
			start, end := p.GetTimeRangeAt(now)
			tc.check(t, start, end)
		})
	}
}

func TestParsePaginationParams_CustomTimeRange(t *testing.T) {
	t.Parallel()

	loc := time.FixedZone("UTC", 0)
	start := time.Date(2026, 5, 21, 0, 0, 0, 0, loc)
	end := time.Date(2026, 5, 21, 23, 59, 59, 0, loc)
	req := newRequest(http.MethodGet, "/?range=custom&start_time="+strconv.FormatInt(start.UnixMilli(), 10)+"&end_time="+strconv.FormatInt(end.UnixMilli(), 10), nil)
	c, _ := newTestContext(t, req)

	params := ParsePaginationParams(c)

	if params.Range != "custom" {
		t.Fatalf("Range=%q, want custom", params.Range)
	}
	if !params.StartTime.Equal(start) {
		t.Fatalf("StartTime=%v, want %v", params.StartTime, start)
	}
	if !params.EndTime.Equal(end) {
		t.Fatalf("EndTime=%v, want %v", params.EndTime, end)
	}
}

func TestPaginationParams_SetDefaults(t *testing.T) {
	t.Parallel()

	p := &PaginationParams{}
	p.SetDefaults()

	if p.Range != "today" {
		t.Errorf("Range=%q, want %q", p.Range, "today")
	}
	if p.Limit != 200 {
		t.Errorf("Limit=%d, want 200", p.Limit)
	}

	// 已设置的值不应被覆盖
	p2 := &PaginationParams{Range: "yesterday", Limit: 50}
	p2.SetDefaults()
	if p2.Range != "yesterday" {
		t.Errorf("Range should not change, got %q", p2.Range)
	}
	if p2.Limit != 50 {
		t.Errorf("Limit should not change, got %d", p2.Limit)
	}
}

func TestBuildLogFilter(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		query string
		check func(t *testing.T, lf model.LogFilter)
	}{
		{
			name:  "channel_id",
			query: "channel_id=123",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.ChannelID == nil || *lf.ChannelID != 123 {
					t.Error("expected ChannelID=123")
				}
			},
		},
		{
			name:  "channel_name",
			query: "channel_name=test-channel",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.ChannelName != "test-channel" {
					t.Errorf("ChannelName=%q, want %q", lf.ChannelName, "test-channel")
				}
			},
		},
		{
			name:  "channel_name_like",
			query: "channel_name_like=test",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.ChannelNameLike != "test" {
					t.Errorf("ChannelNameLike=%q, want %q", lf.ChannelNameLike, "test")
				}
			},
		},
		{
			name:  "model",
			query: "model=gpt-4o",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.Model != "gpt-4o" {
					t.Errorf("Model=%q, want %q", lf.Model, "gpt-4o")
				}
			},
		},
		{
			name:  "model_like",
			query: "model_like=gpt",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.ModelLike != "gpt" {
					t.Errorf("ModelLike=%q, want %q", lf.ModelLike, "gpt")
				}
			},
		},
		{
			name:  "status_code",
			query: "status_code=200",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.StatusCode == nil || *lf.StatusCode != 200 {
					t.Error("expected StatusCode=200")
				}
			},
		},
		{
			name:  "upstream_protocol",
			query: "upstream_protocol=OpenAI",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.UpstreamProtocol != "openai" {
					t.Errorf("UpstreamProtocol=%q, want %q", lf.UpstreamProtocol, "openai")
				}
			},
		},
		{
			name:  "client_protocol",
			query: "client_protocol=OpenAI",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.ClientProtocol != "openai" {
					t.Errorf("ClientProtocol=%q, want %q", lf.ClientProtocol, "openai")
				}
			},
		},
		{
			name:  "all_client_protocols",
			query: "client_protocol=all",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.ClientProtocol != "" {
					t.Errorf("ClientProtocol=%q, want no filter", lf.ClientProtocol)
				}
			},
		},
		{
			name:  "all_upstream_protocols",
			query: "upstream_protocol=all",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.UpstreamProtocol != "" {
					t.Errorf("UpstreamProtocol=%q, want no filter", lf.UpstreamProtocol)
				}
			},
		},
		{
			name:  "auth_token_id",
			query: "auth_token_id=456",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.AuthTokenID == nil || *lf.AuthTokenID != 456 {
					t.Error("expected AuthTokenID=456")
				}
			},
		},
		{
			name:  "default_log_source_proxy",
			query: "",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.LogSource != model.LogSourceProxy {
					t.Errorf("LogSource=%q, want %q", lf.LogSource, model.LogSourceProxy)
				}
			},
		},
		{
			name:  "log_source_detection",
			query: "log_source=detection",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.LogSource != model.LogSourceDetection {
					t.Errorf("LogSource=%q, want %q", lf.LogSource, model.LogSourceDetection)
				}
			},
		},
		{
			name:  "log_source_all",
			query: "log_source=all",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.LogSource != model.LogSourceAll {
					t.Errorf("LogSource=%q, want %q", lf.LogSource, model.LogSourceAll)
				}
			},
		},
		{
			name:  "log_source_checkin",
			query: "log_source=checkin",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.LogSource != model.LogSourceCheckin {
					t.Errorf("LogSource=%q, want %q", lf.LogSource, model.LogSourceCheckin)
				}
			},
		},
		{
			name:  "invalid_channel_id_ignored",
			query: "channel_id=invalid",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.ChannelID != nil {
					t.Error("expected nil ChannelID for invalid input")
				}
			},
		},
		{
			name:  "combined_filters",
			query: "channel_id=1&model=gpt-4&status_code=500",
			check: func(t *testing.T, lf model.LogFilter) {
				if lf.ChannelID == nil || *lf.ChannelID != 1 {
					t.Error("expected ChannelID=1")
				}
				if lf.Model != "gpt-4" {
					t.Errorf("Model=%q, want %q", lf.Model, "gpt-4")
				}
				if lf.StatusCode == nil || *lf.StatusCode != 500 {
					t.Error("expected StatusCode=500")
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newTestContext(t, newRequest(http.MethodGet, "/test?"+tc.query, nil))

			lf := BuildLogFilter(c)
			tc.check(t, lf)
		})
	}
}

func TestBuildLogFilterForcesAPITokenWebScope(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/dashboard/logs?auth_token_id=999", nil)
	c, _ := newTestContext(t, req)
	c.Set(webIdentityContextKey, WebIdentity{Role: model.WebRoleAPIToken, AuthTokenID: 42})

	filter := BuildLogFilter(c)
	if filter.AuthTokenID == nil || *filter.AuthTokenID != 42 {
		t.Fatalf("AuthTokenID=%v, want forced token ID 42", filter.AuthTokenID)
	}
}
