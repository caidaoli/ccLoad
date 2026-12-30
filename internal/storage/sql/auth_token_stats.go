package sql

import (
	"context"
	"database/sql"
	"time"

	"ccLoad/internal/model"
)

// GetAuthTokenStatsInRange 查询指定时间范围内每个token的统计数据（从logs表聚合）
// 用于tokens.html页面按时间范围筛选显示（2025-12新增）
// 客户端取消不计次数，但保留已计费的 token 与成本；首字节、耗时与输出速度只算成功请求，与统计页口径一致。
func (s *SQLStore) GetAuthTokenStatsInRange(ctx context.Context, startTime, endTime time.Time) (map[int64]*model.AuthTokenRangeStats, error) {
	s = s.analytics
	sinceMs := startTime.UnixMilli()
	untilMs := endTime.UnixMilli()

	// 499 只从次数聚合中排除，用量与费用仍累加。
	query := `
		SELECT
			auth_token_id,
			SUM(CASE WHEN status_code >= 200 AND status_code < 300 THEN 1 ELSE 0 END) AS success_count,
			SUM(CASE WHEN (status_code < 200 OR status_code >= 300) AND status_code != 499 THEN 1 ELSE 0 END) AS failure_count,
			SUM(input_tokens) AS prompt_tokens,
			SUM(output_tokens) AS completion_tokens,
			SUM(cache_read_input_tokens) AS cache_read_tokens,
			SUM(cache_creation_input_tokens) AS cache_creation_tokens,
			SUM(cost) AS total_cost,
			SUM(COALESCE(cost, 0.0) * COALESCE(cost_multiplier, 1)) AS effective_cost,
			AVG(CASE WHEN is_streaming = 1 AND first_byte_time > 0 AND status_code >= 200 AND status_code < 300 THEN first_byte_time ELSE NULL END) AS stream_avg_ttfb,
			AVG(CASE WHEN duration > 0 AND status_code >= 200 AND status_code < 300 THEN duration ELSE NULL END) AS avg_duration,
			SUM(CASE WHEN is_streaming = 1 AND first_byte_time > 0 AND status_code >= 200 AND status_code < 300 THEN 1 ELSE 0 END) AS stream_count,
			SUM(CASE WHEN duration > 0 AND status_code >= 200 AND status_code < 300 THEN 1 ELSE 0 END) AS duration_count,
			` + speedOutputTokensSQL + ` AS speed_output_tokens,
			` + speedDurationSQL + ` AS speed_duration,
			SUM(traffic_in) AS traffic_in,
			SUM(traffic_out) AS traffic_out
		FROM logs` + s.logsRangeIndexHint(logsTimeRangeIndex, nil) + `
		WHERE time >= ? AND time <= ? AND auth_token_id > 0 AND log_source = 'proxy'
		GROUP BY auth_token_id
	`

	rows, err := s.QueryContext(ctx, query, sinceMs, untilMs)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	stats := make(map[int64]*model.AuthTokenRangeStats)
	for rows.Next() {
		var tokenID int64
		var stat model.AuthTokenRangeStats
		var streamAvgTTFB, avgDuration, speedDuration sql.NullFloat64
		var speedOutputTokens sql.NullInt64

		if err := rows.Scan(&tokenID, &stat.SuccessCount, &stat.FailureCount,
			&stat.PromptTokens, &stat.CompletionTokens,
			&stat.CacheReadTokens, &stat.CacheCreationTokens,
			&stat.TotalCost, &stat.EffectiveCost,
			&streamAvgTTFB, &avgDuration,
			&stat.StreamCount, &stat.DurationCount,
			&speedOutputTokens, &speedDuration,
			&stat.TrafficIn, &stat.TrafficOut); err != nil {
			return nil, err
		}

		// 处理NULL值（当没有该类型请求时AVG返回NULL）
		if streamAvgTTFB.Valid {
			stat.StreamAvgTTFB = streamAvgTTFB.Float64
		}
		if avgDuration.Valid {
			stat.AvgDuration = avgDuration.Float64
		}
		stat.SpeedOutputTokens = speedOutputTokens.Int64
		stat.SpeedDurationSeconds = speedDuration.Float64

		stats[tokenID] = &stat
	}

	return stats, rows.Err()
}

// FillAuthTokenRPMStats 计算每个token的RPM统计（峰值、平均、最近）
// 直接修改传入的stats map中的RPM字段
// [FIX] 2025-12: 排除499（客户端取消）避免污染RPM统计
func (s *SQLStore) FillAuthTokenRPMStats(ctx context.Context, stats map[int64]*model.AuthTokenRangeStats, startTime, endTime time.Time, isToday bool) error {
	s = s.analytics
	if len(stats) == 0 {
		return nil
	}

	sinceBucket := startTime.UnixMilli() / minuteMs
	untilBucket := endTime.UnixMilli() / minuteMs

	// 计算时间跨度（秒）
	durationSeconds := endTime.Sub(startTime).Seconds()
	if durationSeconds < 1 {
		durationSeconds = 1
	}

	// 1. 计算平均RPM = 总请求数 × 60 / 时间范围秒数
	for _, stat := range stats {
		totalCount := stat.SuccessCount + stat.FailureCount
		stat.AvgRPM = float64(totalCount) * 60 / durationSeconds
	}

	// 2. 计算峰值RPM（每分钟请求数的最大值）
	// 排除499：客户端取消不应计入RPM
	peakQuery := `
		SELECT auth_token_id, MAX(cnt) AS peak_rpm
		FROM (
			SELECT auth_token_id, COUNT(*) AS cnt
			FROM logs` + s.logsRangeIndexHint(logsMinuteRangeIndex, nil) + `
			WHERE minute_bucket >= ? AND minute_bucket <= ? AND auth_token_id > 0 AND status_code != 499 AND log_source = 'proxy'
			GROUP BY auth_token_id, minute_bucket
		) t
		GROUP BY auth_token_id
	`
	peakRows, err := s.QueryContext(ctx, peakQuery, sinceBucket, untilBucket)
	if err != nil {
		return err
	}
	defer func() { _ = peakRows.Close() }()

	for peakRows.Next() {
		var tokenID int64
		var peakRPM float64
		if err := peakRows.Scan(&tokenID, &peakRPM); err != nil {
			return err
		}
		if stat, ok := stats[tokenID]; ok {
			stat.PeakRPM = peakRPM
		}
	}

	// 3. 计算最近一分钟RPM（仅本日有效）
	// 排除499：客户端取消不应计入RPM
	if isToday {
		now := time.Now()
		recentStartBucket := now.Add(-60*time.Second).UnixMilli() / minuteMs
		recentEndBucket := now.UnixMilli() / minuteMs

		recentQuery := `
			SELECT auth_token_id, COUNT(*) AS cnt
			FROM logs` + s.logsRangeIndexHint(logsMinuteRangeIndex, nil) + `
			WHERE minute_bucket >= ? AND minute_bucket <= ? AND auth_token_id > 0 AND status_code != 499 AND log_source = 'proxy'
			GROUP BY auth_token_id
		`
		recentRows, err := s.QueryContext(ctx, recentQuery, recentStartBucket, recentEndBucket)
		if err != nil {
			return err
		}
		defer func() { _ = recentRows.Close() }()

		for recentRows.Next() {
			var tokenID int64
			var recentRPM float64
			if err := recentRows.Scan(&tokenID, &recentRPM); err != nil {
				return err
			}
			if stat, ok := stats[tokenID]; ok {
				stat.RecentRPM = recentRPM
				// 峰值必须 >= 最近值
				if stat.PeakRPM < recentRPM {
					stat.PeakRPM = recentRPM
				}
			}
		}
	}

	return nil
}
