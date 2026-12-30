package sql

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"ccLoad/internal/model"
)

// logs 上带 log_source 前缀的范围索引；按查询的范围列（time / minute_bucket）选用。
const (
	logsTimeRangeIndex   = "idx_logs_source_time"
	logsMinuteRangeIndex = "idx_logs_source_minute"
)

// logsRangeIndexHint 返回紧跟在 "FROM logs [alias]" 后的 MySQL 索引提示。
// log_source 几乎全是 proxy，MySQL 会把它当作 ref 等值前缀（估算半张表）并常选错索引，
// 逐行回表后才过滤时间，耗时随总表行数线性增长。FORCE INDEX 把候选限定为
// 能用上范围的来源索引与渠道索引，渠道/模型筛选仍可走渠道索引。
// filter 语义与 ApplyLogFilter 一致（nil 即 proxy）；LogSourceAll 没有来源条件，强制来源索引只会更慢。
func (s *SQLStore) logsRangeIndexHint(rangeIndex string, filter *model.LogFilter) string {
	if !s.IsMySQL() || (filter != nil && filter.LogSource == model.LogSourceAll) {
		return ""
	}
	return " FORCE INDEX (" + rangeIndex + ", idx_logs_channel_time_id, idx_logs_channel_model_time_id)"
}

// 输出速度口径（统计页、渠道页、令牌页共用）：只算有输出的成功请求，速度 = 输出总量 / 生成总耗时。
// 仅对首字较快（≤ speedFirstByteCapSeconds）、无推理 Token 的流式请求扣除首字，扣除后不足 1 秒时用总耗时；
// 含推理 Token、非流式、或首字过慢时用总耗时。首字慢往往意味着首个可见事件之前存在隐藏推理
// （Claude extended thinking 不单独上报 reasoning_tokens），扣除首字会把这些 Token 摊到过短的时间上导致高估。
// speedGenerationSeconds 是同一口径的增量版本。
const speedFirstByteCapSecondsSQL = `3` ///< 首字耗时上限（秒）；超过则视为首字前存在隐藏生成，不扣首字

const (
	speedSampleCondSQL   = `status_code >= 200 AND status_code < 300 AND output_tokens > 0 AND duration > 0`
	speedOutputTokensSQL = `SUM(CASE WHEN ` + speedSampleCondSQL + ` THEN output_tokens ELSE 0 END)`
	speedDurationSQL     = `SUM(CASE WHEN ` + speedSampleCondSQL + ` THEN
				CASE WHEN reasoning_tokens = 0 AND is_streaming = 1 AND first_byte_time > 0 AND first_byte_time <= ` + speedFirstByteCapSecondsSQL + ` AND first_byte_time < duration AND duration - first_byte_time >= 1
					THEN duration - first_byte_time ELSE duration END
				ELSE 0 END)`
)

/**
 * @brief 计算单条请求计入输出速度的生成耗时
 * @param duration 请求总耗时（秒）
 * @param isStreaming 是否流式请求
 * @param firstByteTime 首个客户端可见事件耗时（秒），非流式为 0
 * @param reasoningTokens 输出中的推理 Token 数
 * @return 生成耗时（秒）；含推理 Token、非流式、首字超过 3 秒或扣除首字后不足 1 秒时返回总耗时
 * @details 首字超过 3 秒往往意味着首字前存在隐藏推理（Claude extended thinking 不单独上报 reasoning_tokens），此时按总耗时计以免高估。
 */
func speedGenerationSeconds(duration float64, isStreaming bool, firstByteTime float64, reasoningTokens int64) float64 {
	if reasoningTokens == 0 && isStreaming && firstByteTime > 0 && firstByteTime <= 3 && firstByteTime < duration && duration-firstByteTime >= 1 {
		return duration - firstByteTime
	}
	return duration
}

// executeStatsQuery 构建并执行统计 SQL，返回行结果与渠道 ID 集合（供后续批量补全）。
// withLastSuccess=true 时额外 SELECT/扫描 last_success_at 列；isEmpty 表示渠道过滤后无候选。
func (s *SQLStore) executeStatsQuery(ctx context.Context, startTime, endTime time.Time, filter *model.LogFilter, withLastSuccess bool) (stats []model.StatsEntry, channelIDsToFetch map[int64]bool, err error) {
	lastSuccessCol := ""
	if withLastSuccess {
		lastSuccessCol = `MAX(CASE WHEN status_code >= 200 AND status_code < 300 THEN time ELSE NULL END) AS last_success_at,
			`
	}
	baseQuery := `
		SELECT
			channel_id,
			COALESCE(model, '') AS model,
			SUM(CASE WHEN status_code >= 200 AND status_code < 300 THEN 1 ELSE 0 END) AS success,
			SUM(CASE WHEN (status_code < 200 OR status_code >= 300) AND status_code != 499 THEN 1 ELSE 0 END) AS error,
			SUM(CASE WHEN status_code != 499 THEN 1 ELSE 0 END) AS total,
			AVG(CASE WHEN is_streaming = 1 AND first_byte_time > 0 AND status_code >= 200 AND status_code < 300 THEN first_byte_time ELSE NULL END) as avg_first_byte_time,
			AVG(CASE WHEN duration > 0 AND status_code >= 200 AND status_code < 300 THEN duration ELSE NULL END) as avg_duration,
			SUM(CASE WHEN is_streaming = 1 AND first_byte_time > 0 AND status_code >= 200 AND status_code < 300 THEN 1 ELSE 0 END) as first_byte_count,
			SUM(CASE WHEN duration > 0 AND status_code >= 200 AND status_code < 300 THEN 1 ELSE 0 END) as duration_count,
			` + lastSuccessCol + `SUM(COALESCE(input_tokens, 0)) as total_input_tokens,
			SUM(COALESCE(output_tokens, 0)) as total_output_tokens,
			` + speedOutputTokensSQL + ` as speed_output_tokens,
			` + speedDurationSQL + ` as speed_duration,
			SUM(COALESCE(cache_read_input_tokens, 0)) as total_cache_read_input_tokens,
			SUM(COALESCE(cache_creation_input_tokens, 0)) as total_cache_creation_input_tokens,
			SUM(COALESCE(cost, 0.0)) as total_cost,
			SUM(COALESCE(cost, 0.0) * COALESCE(cost_multiplier, 1)) as effective_cost,
			SUM(traffic_in) as traffic_in,
			SUM(traffic_out) as traffic_out
		FROM logs` + s.logsRangeIndexHint(logsTimeRangeIndex, filter)

	startMs := startTime.UnixMilli()
	endMs := endTime.UnixMilli()

	qb := NewQueryBuilder(baseQuery).
		Where("time >= ?", startMs).
		Where("time <= ?", endMs).
		Where("channel_id > 0")

	isEmpty, err := s.applyChannelFilter(ctx, qb, filter)
	if err != nil {
		return nil, nil, err
	}
	if isEmpty {
		return []model.StatsEntry{}, map[int64]bool{}, nil
	}

	qb.ApplyFilter(filter)

	suffix := "GROUP BY channel_id, model ORDER BY channel_id ASC, model ASC"
	query, args := qb.BuildWithSuffix(suffix)

	rows, err := s.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()

	stats = make([]model.StatsEntry, 0)
	channelIDsToFetch = make(map[int64]bool)

	for rows.Next() {
		var entry model.StatsEntry
		var avgFirstByteTime, avgDuration sql.NullFloat64
		var lastSuccessAt sql.NullInt64
		var totalInputTokens, totalOutputTokens, speedOutputTokens, totalCacheReadTokens, totalCacheCreationTokens sql.NullInt64
		var speedDuration sql.NullFloat64
		var totalCost, effectiveCost sql.NullFloat64
		var trafficIn, trafficOut sql.NullInt64

		scanArgs := []any{
			&entry.ChannelID, &entry.Model,
			&entry.Success, &entry.Error, &entry.Total,
			&avgFirstByteTime, &avgDuration,
			&entry.FirstByteSampleCount, &entry.DurationSampleCount,
		}
		if withLastSuccess {
			scanArgs = append(scanArgs, &lastSuccessAt)
		}
		scanArgs = append(scanArgs,
			&totalInputTokens, &totalOutputTokens, &speedOutputTokens, &speedDuration,
			&totalCacheReadTokens, &totalCacheCreationTokens,
			&totalCost, &effectiveCost,
			&trafficIn, &trafficOut,
		)

		if err := rows.Scan(scanArgs...); err != nil {
			return nil, nil, err
		}

		if avgFirstByteTime.Valid {
			entry.AvgFirstByteTimeSeconds = &avgFirstByteTime.Float64
		}
		if avgDuration.Valid {
			entry.AvgDurationSeconds = &avgDuration.Float64
		}
		if withLastSuccess && lastSuccessAt.Valid && lastSuccessAt.Int64 > 0 {
			entry.LastSuccessAt = &lastSuccessAt.Int64
		}

		if totalInputTokens.Valid && totalInputTokens.Int64 > 0 {
			entry.TotalInputTokens = &totalInputTokens.Int64
		}
		if totalOutputTokens.Valid && totalOutputTokens.Int64 > 0 {
			entry.TotalOutputTokens = &totalOutputTokens.Int64
		}
		if speedOutputTokens.Valid && speedOutputTokens.Int64 > 0 && speedDuration.Valid && speedDuration.Float64 > 0 {
			entry.SpeedOutputTokens = &speedOutputTokens.Int64
			entry.SpeedDurationSeconds = &speedDuration.Float64
		}
		if totalCacheReadTokens.Valid && totalCacheReadTokens.Int64 > 0 {
			entry.TotalCacheReadInputTokens = &totalCacheReadTokens.Int64
		}
		if totalCacheCreationTokens.Valid && totalCacheCreationTokens.Int64 > 0 {
			entry.TotalCacheCreationInputTokens = &totalCacheCreationTokens.Int64
		}
		if totalCost.Valid && totalCost.Float64 > 0 {
			entry.TotalCost = &totalCost.Float64
		}
		if effectiveCost.Valid && (effectiveCost.Float64 > 0 || (totalCost.Valid && totalCost.Float64 > 0)) {
			entry.EffectiveCost = &effectiveCost.Float64
		}
		if trafficIn.Valid {
			entry.TrafficIn = &trafficIn.Int64
		}
		if trafficOut.Valid {
			entry.TrafficOut = &trafficOut.Int64
		}

		if entry.ChannelID != nil {
			channelIDsToFetch[int64(*entry.ChannelID)] = true
		}
		stats = append(stats, entry)
	}

	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return stats, channelIDsToFetch, nil
}

// GetStats 实现统计功能，按渠道和模型统计成功/失败次数
// 消除 N+1：渠道过滤/名称解析用一次批量查询完成
// [FIX] 2025-12: 排除499（客户端取消）避免污染成功率和调用次数统计
func (s *SQLStore) GetStats(ctx context.Context, startTime, endTime time.Time, filter *model.LogFilter, isToday bool) ([]model.StatsEntry, error) {
	s = s.analytics
	// 分钟桶 RPM 与主统计扫描同一批日志但互不依赖，大范围时两者都是秒级，并行查询。
	rpmCtx, cancelRPM := context.WithCancel(ctx)
	rpmDone := make(chan struct{})
	var rpm statsRPM
	var rpmErr error
	go func() {
		defer close(rpmDone)
		rpm, rpmErr = s.queryStatsRPM(rpmCtx, startTime, endTime, filter, isToday)
	}()
	defer func() {
		cancelRPM()
		<-rpmDone
	}()

	stats, channelIDsToFetch, err := s.executeStatsQuery(ctx, startTime, endTime, filter, true)
	if err != nil {
		return nil, err
	}
	if len(stats) == 0 {
		return stats, nil
	}

	if len(channelIDsToFetch) > 0 {
		channelInfos, err := s.FetchChannelInfoBatch(ctx, channelIDsToFetch)
		if err != nil {
			// 降级处理:查询失败不影响统计返回,仅记录错误
			log.Printf("[WARN]  批量查询渠道信息失败: %v", err)
			channelInfos = make(map[int64]model.ChannelInfo)
		}

		// 填充渠道名称、优先级和类型
		for i := range stats {
			if stats[i].ChannelID != nil {
				if info, ok := channelInfos[int64(*stats[i].ChannelID)]; ok {
					stats[i].ChannelName = info.Name
					stats[i].ChannelPriority = &info.Priority
					stats[i].ChannelAuthType = info.AuthType
					if info.CostMultiplierMin != 1 || info.CostMultiplierMax != 1 {
						min := info.CostMultiplierMin
						max := info.CostMultiplierMax
						stats[i].CostMultiplierMin = &min
						stats[i].CostMultiplierMax = &max
					}
				} else {
					// 如果查询不到渠道信息,使用默认值
					stats[i].ChannelName = "未知渠道"
				}
			}
		}
	}

	if len(stats) > 0 {
		if err := s.fillStatsLastSuccesses(ctx, stats, filter); err != nil {
			log.Printf("[WARN] 查询渠道最后成功时间失败: %v", err)
		}
		if err := s.fillStatsLastRequests(ctx, stats, filter); err != nil {
			log.Printf("[WARN] 查询渠道最近请求失败: %v", err)
		}
	}

	// 计算每个channel_id+model的RPM统计
	<-rpmDone
	if rpmErr != nil {
		// 降级处理：RPM计算失败不影响主要统计数据
		log.Printf("[WARN] 计算RPM统计失败: %v", rpmErr)
	} else {
		rpm.fill(stats, startTime, endTime, isToday)
	}

	return stats, nil
}

type statsRequestKey struct {
	channelID int
	model     string
}

func cloneLogFilterWithoutStatusCode(filter *model.LogFilter) *model.LogFilter {
	if filter == nil {
		return nil
	}

	cloned := *filter
	cloned.StatusCode = nil
	return &cloned
}

func (s *SQLStore) fillStatsLastSuccesses(ctx context.Context, stats []model.StatsEntry, filter *model.LogFilter) error {
	if hasStatsModelFilter(filter) {
		return s.fillStatsLastSuccessesByEntry(ctx, stats, filter)
	}

	entryIndexesByChannel := make(map[int][]int, len(stats))
	for i := range stats {
		if stats[i].ChannelID == nil {
			continue
		}
		channelID := *stats[i].ChannelID
		entryIndexesByChannel[channelID] = append(entryIndexesByChannel[channelID], i)
	}
	if len(entryIndexesByChannel) == 0 {
		return nil
	}

	lastStateFilter := cloneLogFilterWithoutStatusCode(filter)

	query, args := s.buildLatestChannelSuccessQuery(entryIndexesByChannel, lastStateFilter)
	rows, err := s.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var channelID int
		var successAt sql.NullInt64
		var successID sql.NullInt64
		if err := rows.Scan(&channelID, &successAt, &successID); err != nil {
			return err
		}
		if !successAt.Valid || successAt.Int64 <= 0 {
			continue
		}
		for _, idx := range entryIndexesByChannel[channelID] {
			successAtValue := successAt.Int64
			stats[idx].LastSuccessAt = &successAtValue
			if successID.Valid && successID.Int64 > 0 {
				successIDValue := successID.Int64
				stats[idx].LastSuccessID = &successIDValue
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	return nil
}

func (s *SQLStore) fillStatsLastSuccessesByEntry(ctx context.Context, stats []model.StatsEntry, filter *model.LogFilter) error {
	entryIndexes := make(map[statsRequestKey]int, len(stats))
	for i := range stats {
		if stats[i].ChannelID == nil {
			continue
		}
		key := statsRequestKey{channelID: *stats[i].ChannelID, model: stats[i].Model}
		entryIndexes[key] = i
	}
	if len(entryIndexes) == 0 {
		return nil
	}

	lastStateFilter := cloneLogFilterWithoutStatusCode(filter)

	query, args := s.buildLatestEntrySuccessQuery(entryIndexes, lastStateFilter)
	rows, err := s.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var channelID int
		var modelName string
		var successAt sql.NullInt64
		var successID sql.NullInt64
		if err := rows.Scan(&channelID, &modelName, &successAt, &successID); err != nil {
			return err
		}
		if !successAt.Valid || successAt.Int64 <= 0 {
			continue
		}
		key := statsRequestKey{channelID: channelID, model: modelName}
		idx, ok := entryIndexes[key]
		if !ok {
			continue
		}
		stats[idx].LastSuccessAt = &successAt.Int64
		if successID.Valid && successID.Int64 > 0 {
			stats[idx].LastSuccessID = &successID.Int64
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	return nil
}

func (s *SQLStore) fillStatsLastRequests(ctx context.Context, stats []model.StatsEntry, filter *model.LogFilter) error {
	if hasStatsModelFilter(filter) {
		return s.fillStatsLastRequestsByEntry(ctx, stats, filter)
	}

	entryIndexesByChannel := make(map[int][]int, len(stats))
	for i := range stats {
		if stats[i].ChannelID == nil {
			continue
		}
		channelID := *stats[i].ChannelID
		entryIndexesByChannel[channelID] = append(entryIndexesByChannel[channelID], i)
	}
	if len(entryIndexesByChannel) == 0 {
		return nil
	}

	lastStateFilter := cloneLogFilterWithoutStatusCode(filter)

	query, args := s.buildLatestChannelRequestQuery(entryIndexesByChannel, lastStateFilter)
	rows, err := s.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var channelID int
		var requestAt sql.NullInt64
		var requestID sql.NullInt64
		var status sql.NullInt64
		var message sql.NullString
		if err := rows.Scan(&channelID, &requestAt, &requestID, &status, &message); err != nil {
			return err
		}
		if !requestAt.Valid || requestAt.Int64 <= 0 {
			continue
		}
		for _, idx := range entryIndexesByChannel[channelID] {
			requestAtValue := requestAt.Int64
			stats[idx].LastRequestAt = &requestAtValue
			if requestID.Valid && requestID.Int64 > 0 {
				requestIDValue := requestID.Int64
				stats[idx].LastRequestID = &requestIDValue
			}
			if status.Valid {
				statusValue := int(status.Int64)
				stats[idx].LastRequestStatus = &statusValue
			}
			stats[idx].LastRequestMessage = message.String
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	return nil
}

func (s *SQLStore) fillStatsLastRequestsByEntry(ctx context.Context, stats []model.StatsEntry, filter *model.LogFilter) error {
	entryIndexes := make(map[statsRequestKey]int, len(stats))
	for i := range stats {
		if stats[i].ChannelID == nil {
			continue
		}
		key := statsRequestKey{channelID: *stats[i].ChannelID, model: stats[i].Model}
		entryIndexes[key] = i
	}
	if len(entryIndexes) == 0 {
		return nil
	}

	lastStateFilter := cloneLogFilterWithoutStatusCode(filter)

	query, args := s.buildLatestEntryRequestQuery(entryIndexes, lastStateFilter)
	rows, err := s.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var channelID int
		var modelName string
		var requestAt sql.NullInt64
		var requestID sql.NullInt64
		var status sql.NullInt64
		var message sql.NullString
		if err := rows.Scan(&channelID, &modelName, &requestAt, &requestID, &status, &message); err != nil {
			return err
		}
		if !requestAt.Valid || requestAt.Int64 <= 0 {
			continue
		}
		key := statsRequestKey{channelID: channelID, model: modelName}
		idx, ok := entryIndexes[key]
		if !ok {
			continue
		}
		stats[idx].LastRequestAt = &requestAt.Int64
		if requestID.Valid && requestID.Int64 > 0 {
			stats[idx].LastRequestID = &requestID.Int64
		}
		if status.Valid {
			statusValue := int(status.Int64)
			stats[idx].LastRequestStatus = &statusValue
		}
		stats[idx].LastRequestMessage = message.String
	}
	if err := rows.Err(); err != nil {
		return err
	}

	return nil
}

func hasStatsModelFilter(filter *model.LogFilter) bool {
	return filter != nil && (filter.Model != "" || filter.ModelLike != "")
}

func (s *SQLStore) buildLatestChannelSuccessQuery(entryIndexesByChannel map[int][]int, filter *model.LogFilter) (string, []any) {
	return s.buildLatestChannelLogQuery(entryIndexesByChannel, filter, []string{"l.time", "l.id"}, func(qb *QueryBuilder) {
		qb.Where("status_code >= 200").
			Where("status_code < 300")
	})
}

func (s *SQLStore) buildLatestChannelRequestQuery(entryIndexesByChannel map[int][]int, filter *model.LogFilter) (string, []any) {
	return s.buildLatestChannelLogQuery(entryIndexesByChannel, filter, []string{"l.time", "l.id", "l.status_code", "l.message"}, func(qb *QueryBuilder) {
		qb.Where("status_code != 499")
	})
}

func (s *SQLStore) buildLatestEntrySuccessQuery(entryIndexes map[statsRequestKey]int, filter *model.LogFilter) (string, []any) {
	return s.buildLatestEntryLogQuery(entryIndexes, filter, []string{"l.time", "l.id"}, func(qb *QueryBuilder) {
		qb.Where("status_code >= 200").
			Where("status_code < 300")
	})
}

func (s *SQLStore) buildLatestEntryRequestQuery(entryIndexes map[statsRequestKey]int, filter *model.LogFilter) (string, []any) {
	return s.buildLatestEntryLogQuery(entryIndexes, filter, []string{"l.time", "l.id", "l.status_code", "l.message"}, func(qb *QueryBuilder) {
		qb.Where("status_code != 499")
	})
}

func (s *SQLStore) buildLatestChannelLogQuery(entryIndexesByChannel map[int][]int, filter *model.LogFilter, selectColumns []string, applyStatePredicate func(*QueryBuilder)) (string, []any) {
	scopeSQL, scopeArgs := buildChannelScope(entryIndexesByChannel, s.IsPostgres())
	return buildLatestLogQuery(scopeSQL, scopeArgs, filter, selectColumns, s.IsSQLite(), false, applyStatePredicate)
}

func (s *SQLStore) buildLatestEntryLogQuery(entryIndexes map[statsRequestKey]int, filter *model.LogFilter, selectColumns []string, applyStatePredicate func(*QueryBuilder)) (string, []any) {
	scopeSQL, scopeArgs := buildEntryScope(entryIndexes, s.IsPostgres())
	return buildLatestLogQuery(scopeSQL, scopeArgs, filter, selectColumns, s.IsSQLite(), true, applyStatePredicate)
}

func buildLatestLogQuery(scopeSQL string, scopeArgs []any, filter *model.LogFilter, selectColumns []string, scalarProjection, byEntry bool, applyStatePredicate func(*QueryBuilder)) (string, []any) {
	scopeColumns := "scope.channel_id"
	if byEntry {
		scopeColumns += ", scope.model"
	}
	if scalarProjection {
		// SQLite 会扁平化相关 JOIN，并把 logs l 提到 scope 前做全表扫描。
		// 标量投影让小 scope 驱动查询，每列沿 channel_id,time,id 索引定位最新行。
		projections, projectionArgs := buildLatestScalarProjections(selectColumns, filter, byEntry, applyStatePredicate)
		query := fmt.Sprintf(`
			SELECT %s, %s
			FROM (%s) scope`, scopeColumns, strings.Join(projections, ", "), scopeSQL)
		args := make([]any, 0, len(projectionArgs)+len(scopeArgs))
		args = append(args, projectionArgs...)
		args = append(args, scopeArgs...)
		return query, args
	}

	subQB := NewQueryBuilder("SELECT id FROM logs").
		Where("channel_id = scope.channel_id")
	if byEntry {
		subQB.Where("COALESCE(model, '') = scope.model")
	}
	subQB.Where("channel_id > 0")
	applyStatePredicate(subQB)
	subQB.ApplyFilter(filter)
	subQuery, subArgs := subQB.BuildWithSuffix("ORDER BY time DESC, id DESC LIMIT 1")

	query := fmt.Sprintf(`
		SELECT %s, %s
		FROM (%s) scope
		JOIN logs l ON l.id = (%s)`, scopeColumns, strings.Join(selectColumns, ", "), scopeSQL, subQuery)

	args := make([]any, 0, len(scopeArgs)+len(subArgs))
	args = append(args, scopeArgs...)
	args = append(args, subArgs...)
	return query, args
}

func buildLatestScalarProjections(selectColumns []string, filter *model.LogFilter, byEntry bool, applyStatePredicate func(*QueryBuilder)) ([]string, []any) {
	projections := make([]string, 0, len(selectColumns))
	args := make([]any, 0)
	for _, column := range selectColumns {
		column = strings.TrimPrefix(column, "l.")
		qb := NewQueryBuilder("SELECT " + column + " FROM logs").
			Where("channel_id = scope.channel_id").
			Where("channel_id > 0")
		if byEntry {
			qb.Where("COALESCE(model, '') = scope.model")
		}
		applyStatePredicate(qb)
		qb.ApplyFilter(filter)
		query, queryArgs := qb.BuildWithSuffix("ORDER BY time DESC, id DESC LIMIT 1")
		projections = append(projections, "("+query+")")
		args = append(args, queryArgs...)
	}
	return projections, args
}

// buildChannelScope / buildEntryScope 生成待查最新日志的 scope 行。
// MySQL（loose index scan）和 SQLite（IN 列表逐个定位）能廉价地从 logs 去重；
// PostgreSQL 没有 loose index scan，DISTINCT 会扫完这些渠道的全部历史索引，改为直接展开参数数组。
func buildChannelScope(entryIndexesByChannel map[int][]int, postgres bool) (string, []any) {
	channelIDs := make([]int, 0, len(entryIndexesByChannel))
	for channelID := range entryIndexesByChannel {
		channelIDs = append(channelIDs, channelID)
	}
	sort.Ints(channelIDs)

	if len(channelIDs) == 0 {
		return "SELECT channel_id FROM logs WHERE 1=0", nil
	}
	if postgres {
		return "SELECT channel_id FROM unnest(CAST(? AS BIGINT[])) AS scope(channel_id)", []any{channelIDs}
	}
	placeholders := make([]string, len(channelIDs))
	args := make([]any, 0, len(channelIDs))
	for i, channelID := range channelIDs {
		placeholders[i] = "?"
		args = append(args, channelID)
	}
	return fmt.Sprintf(
		"SELECT DISTINCT channel_id FROM logs WHERE channel_id IN (%s)",
		strings.Join(placeholders, ","),
	), args
}

func buildEntryScope(entryIndexes map[statsRequestKey]int, postgres bool) (string, []any) {
	if len(entryIndexes) == 0 {
		return "SELECT channel_id, COALESCE(model, '') AS model FROM logs WHERE 1=0", nil
	}
	if postgres {
		keys := make([]statsRequestKey, 0, len(entryIndexes))
		for key := range entryIndexes {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].channelID != keys[j].channelID {
				return keys[i].channelID < keys[j].channelID
			}
			return keys[i].model < keys[j].model
		})
		channelIDs := make([]int, len(keys))
		models := make([]string, len(keys))
		for i, key := range keys {
			channelIDs[i] = key.channelID
			models[i] = key.model
		}
		return "SELECT channel_id, model FROM unnest(CAST(? AS BIGINT[]), CAST(? AS TEXT[])) AS scope(channel_id, model)", []any{channelIDs, models}
	}

	channelSet := make(map[int]struct{}, len(entryIndexes))
	modelSet := make(map[string]struct{}, len(entryIndexes))
	for key := range entryIndexes {
		channelSet[key.channelID] = struct{}{}
		modelSet[key.model] = struct{}{}
	}

	channelIDs := make([]int, 0, len(channelSet))
	for channelID := range channelSet {
		channelIDs = append(channelIDs, channelID)
	}
	sort.Ints(channelIDs)

	models := make([]string, 0, len(modelSet))
	for modelName := range modelSet {
		models = append(models, modelName)
	}
	sort.Strings(models)

	channelPlaceholders := make([]string, len(channelIDs))
	modelPlaceholders := make([]string, len(models))
	args := make([]any, 0, len(channelIDs)+len(models))
	for i, channelID := range channelIDs {
		channelPlaceholders[i] = "?"
		args = append(args, channelID)
	}
	for i, modelName := range models {
		modelPlaceholders[i] = "?"
		args = append(args, modelName)
	}
	return fmt.Sprintf(
		"SELECT DISTINCT channel_id, COALESCE(model, '') AS model FROM logs WHERE channel_id IN (%s) AND COALESCE(model, '') IN (%s)",
		strings.Join(channelPlaceholders, ","),
		strings.Join(modelPlaceholders, ","),
	), args
}

// GetStatsLite 轻量版统计查询，跳过RPM计算和渠道名称填充
// 适用于 /public/summary 等只需要基础聚合数据的场景
func (s *SQLStore) GetStatsLite(ctx context.Context, startTime, endTime time.Time, filter *model.LogFilter) ([]model.StatsEntry, error) {
	s = s.analytics
	stats, _, err := s.executeStatsQuery(ctx, startTime, endTime, filter, false)
	return stats, err
}

// GetUsageBreakdown 按入口协议×渠道×模型聚合用量，并带出渠道名称与认证类型。
// 首页摘要的各维度汇总都由这一次扫描派生。先在 logs 上聚合再关联 channels：
// 直接 JOIN 时 MySQL 会从 channels 出发按 channel_id 逐渠道回扫全部历史。
func (s *SQLStore) GetUsageBreakdown(ctx context.Context, startTime, endTime time.Time, filter *model.LogFilter) ([]model.UsageBreakdownRow, error) {
	s = s.analytics
	aggregateQuery := `
		SELECT
			COALESCE(client_protocol, '') AS client_protocol,
			channel_id,
			COALESCE(model, '') AS model,
			SUM(CASE WHEN status_code >= 200 AND status_code < 300 THEN 1 ELSE 0 END) AS success,
			SUM(CASE WHEN (status_code < 200 OR status_code >= 300) AND status_code != 499 THEN 1 ELSE 0 END) AS error,
			SUM(COALESCE(input_tokens, 0)) AS input_tokens,
			SUM(COALESCE(output_tokens, 0)) AS output_tokens,
			SUM(COALESCE(cache_read_input_tokens, 0)) AS cache_read_tokens,
			SUM(COALESCE(cache_creation_input_tokens, 0)) AS cache_creation_tokens,
			SUM(COALESCE(cost, 0.0)) AS total_cost,
			SUM(COALESCE(cost, 0.0) * COALESCE(cost_multiplier, 1)) AS effective_cost,
			SUM(traffic_in) AS traffic_in,
			SUM(traffic_out) AS traffic_out
		FROM logs` + s.logsRangeIndexHint(logsTimeRangeIndex, filter)

	qb := NewQueryBuilder(aggregateQuery).
		Where("time >= ?", startTime.UnixMilli()).
		Where("time <= ?", endTime.UnixMilli()).
		Where("channel_id > 0")

	isEmpty, err := s.applyChannelFilter(ctx, qb, filter)
	if err != nil {
		return nil, err
	}
	if isEmpty {
		return []model.UsageBreakdownRow{}, nil
	}
	qb.ApplyFilter(filter)

	aggregate, args := qb.BuildWithSuffix("GROUP BY client_protocol, channel_id, model")
	query := `
		SELECT
			t.client_protocol, t.channel_id, t.model,
			COALESCE(channels.name, ''), COALESCE(channels.auth_type, ''),
			t.success, t.error,
			t.input_tokens, t.output_tokens, t.cache_read_tokens, t.cache_creation_tokens,
			t.total_cost, t.effective_cost, t.traffic_in, t.traffic_out
		FROM (` + aggregate + `) t
		LEFT JOIN channels ON channels.id = t.channel_id`
	rows, err := s.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	breakdown := make([]model.UsageBreakdownRow, 0)
	for rows.Next() {
		var row model.UsageBreakdownRow
		if err := rows.Scan(
			&row.ClientProtocol,
			&row.ChannelID,
			&row.Model,
			&row.ChannelName,
			&row.AuthType,
			&row.SuccessRequests,
			&row.ErrorRequests,
			&row.TotalInputTokens,
			&row.TotalOutputTokens,
			&row.TotalCacheReadTokens,
			&row.TotalCacheCreationTokens,
			&row.TotalCost,
			&row.EffectiveCost,
			&row.TrafficIn,
			&row.TrafficOut,
		); err != nil {
			return nil, err
		}
		row.TotalRequests = row.SuccessRequests + row.ErrorRequests
		breakdown = append(breakdown, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return breakdown, nil
}

// GetRPMStats 获取RPM/QPS统计数据（峰值、平均、最近一分钟）
// isToday参数控制是否计算最近一分钟数据（仅本日有意义）
// [FIX] 2025-12: 排除499（客户端取消）避免污染RPM统计
func (s *SQLStore) GetRPMStats(ctx context.Context, startTime, endTime time.Time, filter *model.LogFilter, isToday bool) (*model.RPMStats, error) {
	s = s.analytics
	stats := &model.RPMStats{}

	startBucket := startTime.UnixMilli() / minuteMs
	endBucket := endTime.UnixMilli() / minuteMs

	// 合并峰值RPM和总数查询为单次数据库往返
	// 子查询按分钟桶分组统计，外层查询同时计算峰值和总数
	// 排除499：客户端取消不应计入RPM
	combinedBaseQuery := `
		SELECT COALESCE(MAX(cnt), 0) as peak_rpm, COALESCE(SUM(cnt), 0) as total_count FROM (
			SELECT COUNT(*) as cnt
			FROM logs` + s.logsRangeIndexHint(logsMinuteRangeIndex, filter)

	combinedQB := NewQueryBuilder(combinedBaseQuery).
		Where("minute_bucket >= ?", startBucket).
		Where("minute_bucket <= ?", endBucket).
		Where("channel_id > 0").
		Where("status_code != 499")

	// 应用渠道和上游协议过滤。
	isEmpty, err := s.applyChannelFilter(ctx, combinedQB, filter)
	if err != nil {
		return nil, fmt.Errorf("apply channel filter: %w", err)
	}
	if isEmpty {
		return stats, nil
	}

	// 应用其余过滤器（模型/状态码等）
	combinedQB.ApplyFilter(filter)

	combinedQuery, combinedArgs := combinedQB.BuildWithSuffix("GROUP BY minute_bucket) t")

	var peakRPM float64
	var totalCount int64
	if err := s.QueryRowContext(ctx, combinedQuery, combinedArgs...).Scan(&peakRPM, &totalCount); err != nil {
		return nil, fmt.Errorf("query peak RPM and total: %w", err)
	}
	stats.PeakRPM = peakRPM
	stats.PeakQPS = peakRPM / 60

	// 计算平均RPM/QPS
	durationSeconds := endTime.Sub(startTime).Seconds()
	if durationSeconds < 1 {
		durationSeconds = 1
	}
	stats.AvgRPM = float64(totalCount) * 60 / durationSeconds
	stats.AvgQPS = float64(totalCount) / durationSeconds

	// 计算最近一分钟（仅本日有意义）
	if isToday {
		now := time.Now()
		recentStartBucket := now.Add(-60*time.Second).UnixMilli() / minuteMs
		recentEndBucket := now.UnixMilli() / minuteMs

		recentBaseQuery := `SELECT COUNT(*) FROM logs` + s.logsRangeIndexHint(logsMinuteRangeIndex, filter)
		recentQB := NewQueryBuilder(recentBaseQuery).
			Where("minute_bucket >= ?", recentStartBucket).
			Where("minute_bucket <= ?", recentEndBucket).
			Where("channel_id > 0").
			Where("status_code != 499")

		// 应用渠道过滤
		isEmpty, err = s.applyChannelFilter(ctx, recentQB, filter)
		if err != nil {
			return nil, fmt.Errorf("apply channel filter for recent: %w", err)
		}
		if !isEmpty {
			// 应用其余过滤器
			recentQB.ApplyFilter(filter)

			recentQuery, recentArgs := recentQB.Build()
			var recentCount int64
			if err := s.QueryRowContext(ctx, recentQuery, recentArgs...).Scan(&recentCount); err != nil {
				return nil, fmt.Errorf("query recent count: %w", err)
			}

			stats.RecentRPM = float64(recentCount)
			stats.RecentQPS = float64(recentCount) / 60

			// 峰值必须 >= 最近值（滑动窗口可能比固定分钟桶更高）
			if stats.RecentRPM > stats.PeakRPM {
				stats.PeakRPM = stats.RecentRPM
				stats.PeakQPS = stats.RecentQPS
			}
		}
	}

	return stats, nil
}

// statsRPM 是按 channel_id+model 统计的峰值与最近一分钟 RPM，以及按渠道合并的峰值。
type statsRPM struct {
	peak        map[statsRequestKey]float64
	recent      map[statsRequestKey]float64
	channelPeak map[int]float64
}

// queryStatsRPM 查询每个channel_id+model组合的RPM统计数据
// [FIX] 2025-12: 排除499（客户端取消）避免污染RPM统计
func (s *SQLStore) queryStatsRPM(ctx context.Context, startTime, endTime time.Time, filter *model.LogFilter, isToday bool) (statsRPM, error) {
	startBucket := startTime.UnixMilli() / minuteMs
	endBucket := endTime.UnixMilli() / minuteMs

	rpm := statsRPM{
		peak:        make(map[statsRequestKey]float64),
		recent:      make(map[statsRequestKey]float64),
		channelPeak: make(map[int]float64),
	}

	// 1) 峰值RPM（分钟桶内最大请求数）
	err := s.queryStatsPeakRPM(ctx, startBucket, endBucket, filter,
		"channel_id, COALESCE(model, '') AS model", "channel_id, model",
		func(rows *sql.Rows) error {
			var channelID int
			var model string
			var peakRPM float64
			if err := rows.Scan(&channelID, &model, &peakRPM); err != nil {
				return err
			}
			rpm.peak[statsRequestKey{channelID, model}] = peakRPM
			return nil
		})
	if err != nil {
		return statsRPM{}, err
	}

	// 渠道峰值必须按渠道合并分钟桶后再取最大值，不能由各模型峰值相加
	err = s.queryStatsPeakRPM(ctx, startBucket, endBucket, filter,
		"channel_id", "channel_id",
		func(rows *sql.Rows) error {
			var channelID int
			var peakRPM float64
			if err := rows.Scan(&channelID, &peakRPM); err != nil {
				return err
			}
			rpm.channelPeak[channelID] = peakRPM
			return nil
		})
	if err != nil {
		return statsRPM{}, err
	}

	// 2) 最近一分钟RPM（仅本日有效）
	if isToday {
		now := time.Now()
		recentStartBucket := now.Add(-60*time.Second).UnixMilli() / minuteMs
		recentEndBucket := now.UnixMilli() / minuteMs

		recentBaseQuery := `
			SELECT channel_id, COALESCE(model, '') AS model, COUNT(*) AS cnt
			FROM logs` + s.logsRangeIndexHint(logsMinuteRangeIndex, filter)
		recentQB := NewQueryBuilder(recentBaseQuery).
			Where("minute_bucket >= ?", recentStartBucket).
			Where("minute_bucket <= ?", recentEndBucket).
			Where("channel_id > 0").
			Where("status_code != 499")

		isEmpty, err := s.applyChannelFilter(ctx, recentQB, filter)
		if err != nil {
			return statsRPM{}, fmt.Errorf("apply channel filter for recent: %w", err)
		}

		// 仅当渠道过滤非空时才执行查询
		if !isEmpty {
			recentQB.ApplyFilter(filter)
			recentQuery, recentArgs := recentQB.BuildWithSuffix("GROUP BY channel_id, model")
			recentRows, err := s.QueryContext(ctx, recentQuery, recentArgs...)
			if err != nil {
				return statsRPM{}, fmt.Errorf("query recent RPM: %w", err)
			}
			defer func() { _ = recentRows.Close() }()

			for recentRows.Next() {
				var channelID int
				var model string
				var cnt float64
				if err := recentRows.Scan(&channelID, &model, &cnt); err != nil {
					return statsRPM{}, fmt.Errorf("scan recent RPM: %w", err)
				}
				rpm.recent[statsRequestKey{channelID, model}] = cnt
			}
			if err := recentRows.Err(); err != nil {
				return statsRPM{}, fmt.Errorf("iterate recent RPM rows: %w", err)
			}
		}
	}

	return rpm, nil
}

// queryStatsPeakRPM 按 groupCols 统计分钟桶内的最大请求数；selectCols 是 groupCols 的取值表达式，
// scan 依次读取 groupCols 与峰值。
func (s *SQLStore) queryStatsPeakRPM(ctx context.Context, startBucket, endBucket int64, filter *model.LogFilter, selectCols, groupCols string, scan func(*sql.Rows) error) error {
	baseQuery := `
		SELECT ` + groupCols + `, MAX(cnt) AS peak_rpm
		FROM (
			SELECT ` + selectCols + `, COUNT(*) AS cnt
			FROM logs` + s.logsRangeIndexHint(logsMinuteRangeIndex, filter)

	qb := NewQueryBuilder(baseQuery).
		Where("minute_bucket >= ?", startBucket).
		Where("minute_bucket <= ?", endBucket).
		Where("channel_id > 0").
		Where("status_code != 499")

	isEmpty, err := s.applyChannelFilter(ctx, qb, filter)
	if err != nil {
		return fmt.Errorf("apply channel filter for peak: %w", err)
	}
	// 仅当渠道过滤非空时才执行查询
	if isEmpty {
		return nil
	}

	qb.ApplyFilter(filter)
	query, args := qb.BuildWithSuffix("GROUP BY " + groupCols + ", minute_bucket) t GROUP BY " + groupCols)

	rows, err := s.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("query peak RPM: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		if err := scan(rows); err != nil {
			return fmt.Errorf("scan peak RPM: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate peak RPM rows: %w", err)
	}
	return nil
}

// fill 把 RPM 统计填充到 stats 中。
func (rpm statsRPM) fill(stats []model.StatsEntry, startTime, endTime time.Time, isToday bool) {
	// 计算时间跨度（秒）用于平均RPM
	durationSeconds := endTime.Sub(startTime).Seconds()
	if durationSeconds < 1 {
		durationSeconds = 1
	}

	// 渠道最近一分钟请求数可按模型相加；峰值至少不低于它（与单条目口径一致）
	channelRecent := make(map[int]float64)
	if isToday {
		for key, recentRPM := range rpm.recent {
			channelRecent[key.channelID] += recentRPM
		}
	}

	for i := range stats {
		entry := &stats[i]
		if entry.ChannelID == nil {
			continue
		}

		key := statsRequestKey{*entry.ChannelID, entry.Model}

		if peakRPM, ok := rpm.peak[key]; ok && peakRPM > 0 {
			entry.PeakRPM = &peakRPM
		}

		if entry.Total > 0 {
			avgRPM := float64(entry.Total) * 60 / durationSeconds
			entry.AvgRPM = &avgRPM
		}

		if isToday {
			if recentRPM, ok := rpm.recent[key]; ok && recentRPM > 0 {
				entry.RecentRPM = &recentRPM
				if entry.PeakRPM == nil || *entry.PeakRPM < recentRPM {
					entry.PeakRPM = &recentRPM
				}
			}
		}

		channelPeak := max(rpm.channelPeak[*entry.ChannelID], channelRecent[*entry.ChannelID])
		if channelPeak > 0 {
			entry.ChannelPeakRPM = &channelPeak
		}
	}
}

/**
 * @brief 获取用于健康度排序的各渠道成功率和样本量。
 * @param ctx 查询上下文；取消时停止查询。
 * @param since 健康度计算的最早时间，按分钟分桶。
 * @return 以渠道 ID 为键的健康度统计，跳过没有合格样本的渠道。
 * @return 查询或读取结果失败时返回错误，成功时为 nil。
 */
func (s *SQLStore) GetChannelSuccessRates(ctx context.Context, since time.Time) (map[int64]model.ChannelHealthStats, error) {
	s = s.analytics
	sinceBucket := since.UnixMilli() / minuteMs
	untilBucket := time.Now().UnixMilli() / minuteMs

	// 成功率统计口径：
	// - 只统计能反映渠道/Key质量的结果（2xx成功 + 可重试/可冷却错误）
	// - 排除客户端误用造成的4xx（404/415等）和客户端取消(499)，避免"坏客户端把好渠道打残"
	//
	// 纳入统计的状态码：
	//   2xx: 成功响应
	//   401/402/403: Key认证/付费/权限错误（Key级）
	//   500/502/503/504: 服务器错误（渠道级）
	//   520/521/524: Cloudflare错误（渠道级）- 520未知错误/521服务器宕机/524超时
	//   597: SSE流错误（Key级，自定义状态码）
	//   注：596(1308配额超限)不纳入统计，因为它不反映渠道质量
	//   598: 上游首字节超时（渠道级，自定义状态码）
	//   599: 流式响应不完整（渠道级，自定义状态码）
	//   408: 上游请求超时（入站读取超时发生在选渠道前）
	//   注：429(限流)不纳入统计——多为单Key限流，故障切换层会重试其他Key并成功；
	//       真正的渠道级429(IP/账户/全局限流)会触发渠道级冷却，冷却过滤优先级高于健康度排序，
	//       已被冷却机制排除，故无需在健康度统计中重复降权。计入分母只会让个别坏Key拉低好渠道成功率。
	eligible := `
				(status_code >= 200 AND status_code < 300)
				OR status_code IN (401, 402, 403, 405, 408, 500, 502, 503, 504, 520, 521, 524, 597, 598, 599)
			`

	// 使用 minute_bucket 索引优化查询
	//nolint:gosec // G202: eligible 为内部定义的常量SQL片段，安全可控
	query := `
		SELECT
			channel_id,
			SUM(CASE WHEN status_code >= 200 AND status_code < 300 THEN 1 ELSE 0 END) AS success,
			SUM(CASE WHEN ` + eligible + ` THEN 1 ELSE 0 END) AS total,
			AVG(CASE WHEN status_code >= 200 AND status_code < 300 AND first_byte_time > 0 THEN first_byte_time ELSE NULL END) AS avg_first_byte,
			SUM(CASE WHEN status_code >= 200 AND status_code < 300 AND first_byte_time > 0 THEN 1 ELSE 0 END) AS first_byte_samples
		FROM logs` + s.logsRangeIndexHint(logsMinuteRangeIndex, nil) + `
		WHERE minute_bucket >= ? AND minute_bucket <= ? AND channel_id > 0 AND log_source = ?
		GROUP BY channel_id`

	rows, err := s.QueryContext(ctx, query, sinceBucket, untilBucket, model.LogSourceProxy)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	result := make(map[int64]model.ChannelHealthStats)
	for rows.Next() {
		var channelID int64
		var success, total, firstByteSamples int64
		var avgFirstByte sql.NullFloat64
		if err := rows.Scan(&channelID, &success, &total, &avgFirstByte, &firstByteSamples); err != nil {
			return nil, err
		}
		if total > 0 {
			stats := model.ChannelHealthStats{
				SuccessRate:          float64(success) / float64(total),
				SampleCount:          total,
				FirstByteSampleCount: firstByteSamples,
			}
			if avgFirstByte.Valid && firstByteSamples > 0 {
				stats.AvgFirstByteSeconds = avgFirstByte.Float64
			}
			result[channelID] = stats
		}
	}

	return result, rows.Err()
}

// GetTodayChannelCosts 获取今日各渠道倍率后成本（effective）
// 语义：与 CostCache 保持一致——累加 cost * cost_multiplier，用于每日限额检查
func (s *SQLStore) GetTodayChannelCosts(ctx context.Context, todayStart time.Time) (map[int64]float64, error) {
	s = s.analytics
	todayStartMs := todayStart.UnixMilli()

	query := `
		SELECT channel_id, COALESCE(SUM(COALESCE(cost, 0.0) * COALESCE(cost_multiplier, 1)), 0) as total_cost
		FROM logs` + s.logsRangeIndexHint(logsTimeRangeIndex, nil) + `
		WHERE time >= ? AND channel_id > 0 AND log_source = ?
		GROUP BY channel_id`

	rows, err := s.QueryContext(ctx, query, todayStartMs, model.LogSourceProxy)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	result := make(map[int64]float64)
	for rows.Next() {
		var channelID int64
		var totalCost float64
		if err := rows.Scan(&channelID, &totalCost); err != nil {
			return nil, err
		}
		result[channelID] = totalCost
	}

	return result, rows.Err()
}
