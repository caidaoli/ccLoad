package sql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"ccLoad/internal/model"
)

/**
 * @brief 流量写入的列长与分块上限。
 */
const (
	trafficModelMaxChars = 191 ///< 模型名列长。
	trafficNameMaxChars  = 512 ///< 实体名称列长。
	trafficUpsertChunk   = 200 ///< 单条 INSERT 的最大行数。
)

/**
 * @brief 主键冲突时单个值列的合并写法。
 * @details 模板参数依次为表名和列名。
 */
type trafficMergeRule struct {
	onConflict  string ///< SQLite 与 PostgreSQL 写法。
	onDuplicate string ///< MySQL 写法。
}

/**
 * @brief 字节量累加规则。
 */
var trafficSum = trafficMergeRule{"%[2]s = %[1]s.%[2]s + excluded.%[2]s", "%[2]s = %[2]s + VALUES(%[2]s)"}

/**
 * @brief 峰值取大规则；SQLite 没有 GREATEST，ON CONFLICT 方言统一用 CASE。
 */
var trafficMax = trafficMergeRule{"%[2]s = CASE WHEN excluded.%[2]s > %[1]s.%[2]s THEN excluded.%[2]s ELSE %[1]s.%[2]s END", "%[2]s = GREATEST(%[2]s, VALUES(%[2]s))"}

/**
 * @brief 名称覆盖规则。
 */
var trafficReplace = trafficMergeRule{"%[2]s = excluded.%[2]s", "%[2]s = VALUES(%[2]s)"}

/**
 * @brief 流量表的字节列，顺序与 model.TrafficBytes 的扫描顺序一致。
 */
var trafficByteColumns = []string{"client_in", "client_out", "upstream_in", "upstream_out"}

/**
 * @brief 峰值表的值列。
 */
var trafficPeakColumns = []string{"peak_in", "peak_out"}

/**
 * @brief 分钟或日流量表中一行的键。
 */
type trafficAmountKey struct {
	at   int64             ///< 分钟起点秒数或日期键。
	dims model.TrafficDims ///< 归属维度。
}

/**
 * @brief 分钟或日峰值表中一行的键。
 */
type trafficPeakKey struct {
	at    int64              ///< 分钟起点秒数或日期键。
	scope model.TrafficScope ///< 统计范围。
}

/**
 * @brief 实体名称表中一行的键。
 */
type trafficNameKey struct {
	kind model.TrafficScopeKind ///< 实体类别。
	id   int64                  ///< 实体 ID。
}

/**
 * @brief 把文本整理成可入库的值。
 * @param value 来自客户端请求或配置的文本
 * @param maxChars 列的字符上限
 * @return 合法 UTF-8、不含 NUL 且不超过上限的文本
 * @details PostgreSQL 拒绝非法 UTF-8 和 NUL，单个坏模型名会让整批写入失败。
 */
func trafficText(value string, maxChars int) string {
	value = strings.ReplaceAll(strings.ToValidUTF8(value, "\uFFFD"), "\x00", "")
	chars := 0
	for i := range value {
		if chars == maxChars {
			return value[:i]
		}
		chars++
	}
	return value
}

/**
 * @brief 取时刻所在本地日历日的起点。
 * @param t 任意时区的时刻
 * @return 服务器本地时区当日零点
 */
func trafficDayStart(t time.Time) time.Time {
	year, month, day := t.In(time.Local).Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.Local)
}

/**
 * @brief 取时刻所在本地日历日的日期键。
 * @param t 任意时区的时刻
 * @return YYYYMMDD 形式的整数
 */
func trafficDayKey(t time.Time) int64 {
	year, month, day := t.In(time.Local).Date()
	return int64(year*10000 + int(month)*100 + day)
}

/**
 * @brief 把一批流量写入本库。
 * @param ctx 数据库操作上下文
 * @param batch 待写入的流量
 * @return 写入或提交失败时返回数据库错误
 */
func (s *SQLStore) AddTrafficBatch(ctx context.Context, batch model.TrafficBatch) error {
	minutes := make(map[trafficAmountKey]model.TrafficBytes, len(batch.Points))
	days := make(map[trafficAmountKey]model.TrafficBytes)
	for _, point := range batch.Points {
		dims := point.Dims
		dims.RequestModel = trafficText(dims.RequestModel, trafficModelMaxChars)
		dims.ForwardModel = trafficText(dims.ForwardModel, trafficModelMaxChars)
		minute := trafficAmountKey{point.MinuteAt, dims}
		day := trafficAmountKey{trafficDayKey(time.Unix(point.MinuteAt, 0)), dims}
		minutes[minute] = minutes[minute].Plus(point.Bytes)
		days[day] = days[day].Plus(point.Bytes)
	}

	minutePeaks := make(map[trafficPeakKey]model.TrafficPeak, len(batch.Peaks))
	dayPeaks := make(map[trafficPeakKey]model.TrafficPeak)
	for _, point := range batch.Peaks {
		scope := point.Scope
		scope.ID = trafficText(scope.ID, trafficModelMaxChars)
		for _, target := range []struct {
			peaks map[trafficPeakKey]model.TrafficPeak ///< 要合并进的峰值表。
			key   trafficPeakKey                       ///< 该表使用的时间桶与范围。
		}{
			{minutePeaks, trafficPeakKey{point.MinuteAt, scope}},
			{dayPeaks, trafficPeakKey{trafficDayKey(time.Unix(point.MinuteAt, 0)), scope}},
		} {
			current := target.peaks[target.key]
			target.peaks[target.key] = model.TrafficPeak{In: max(current.In, point.Peak.In), Out: max(current.Out, point.Peak.Out)}
		}
	}

	names := make(map[trafficNameKey]string, len(batch.Names))
	for _, name := range batch.Names {
		names[trafficNameKey{name.Kind, name.ID}] = trafficText(name.Name, trafficNameMaxChars)
	}

	amountRows := func(amounts map[trafficAmountKey]model.TrafficBytes) [][]any {
		rows := make([][]any, 0, len(amounts))
		for key, b := range amounts {
			d := key.dims
			rows = append(rows, []any{key.at, d.ChannelID, d.AuthTokenID, d.RequestModel, d.ForwardModel, d.Protocol, d.Source,
				b.ClientIn, b.ClientOut, b.UpstreamIn, b.UpstreamOut})
		}
		return rows
	}
	peakRows := func(peaks map[trafficPeakKey]model.TrafficPeak) [][]any {
		rows := make([][]any, 0, len(peaks))
		for key, peak := range peaks {
			rows = append(rows, []any{key.at, string(key.scope.Kind), key.scope.ID, peak.In, peak.Out})
		}
		return rows
	}
	nameRows := make([][]any, 0, len(names))
	for key, name := range names {
		nameRows = append(nameRows, []any{string(key.kind), key.id, name})
	}

	const dims = "channel_id, auth_token_id, request_model, forward_model, protocol, source"
	const scope = "scope_kind, scope_id"
	writes := []struct {
		table  string           ///< 目标表。
		keys   string           ///< 冲突判定列。
		values []string         ///< 冲突时合并的列。
		rule   trafficMergeRule ///< 合并方式。
		rows   [][]any          ///< 待写入行，列序为 keys 后接 values。
	}{
		{"traffic_minutes", "minute_at, " + dims, trafficByteColumns, trafficSum, amountRows(minutes)},
		{"traffic_days", "day_key, " + dims, trafficByteColumns, trafficSum, amountRows(days)},
		{"traffic_minute_peaks", "minute_at, " + scope, trafficPeakColumns, trafficMax, peakRows(minutePeaks)},
		{"traffic_day_peaks", "day_key, " + scope, trafficPeakColumns, trafficMax, peakRows(dayPeaks)},
		{"traffic_entity_names", "kind, entity_id", []string{"name"}, trafficReplace, nameRows},
	}
	err := s.WithTransaction(ctx, func(tx *sql.Tx) error {
		for _, w := range writes {
			if err := s.upsertTrafficTx(ctx, tx, w.table, w.keys, w.values, w.rule, w.rows); err != nil {
				return fmt.Errorf("upsert %s: %w", w.table, err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("add traffic batch: %w", err)
	}
	return nil
}

/**
 * @brief 分块写入流量行，主键冲突时按规则合并值列。
 * @param ctx 数据库操作上下文
 * @param tx 所在事务
 * @param table 目标表
 * @param keys 逗号分隔的主键列
 * @param values 值列
 * @param rule 值列合并规则
 * @param rows 主键互不相同的行，列顺序为主键列后接值列
 * @return 任一分块执行失败时返回数据库错误
 * @note 行数可变的语句绕过 SQLite 预编译缓存，避免占满缓存容量
 */
func (s *SQLStore) upsertTrafficTx(ctx context.Context, tx *sql.Tx, table, keys string, values []string, rule trafficMergeRule, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	conflict, format := " ON DUPLICATE KEY UPDATE ", rule.onDuplicate
	if s.supportsONConflict() {
		conflict, format = " ON CONFLICT ("+keys+") DO UPDATE SET ", rule.onConflict
	}
	updates := make([]string, len(values))
	for i, column := range values {
		updates[i] = fmt.Sprintf(format, table, column)
	}
	conflict += strings.Join(updates, ", ")
	prefix := "INSERT INTO " + table + " (" + keys + ", " + strings.Join(values, ", ") + ") VALUES "
	placeholder := "(" + strings.TrimSuffix(strings.Repeat("?, ", len(rows[0])), ", ") + ")"

	for start := 0; start < len(rows); start += trafficUpsertChunk {
		chunk := rows[start:min(start+trafficUpsertChunk, len(rows))]
		args := make([]any, 0, len(chunk)*len(rows[0]))
		for _, row := range chunk {
			args = append(args, row...)
		}
		query := prefix + strings.TrimSuffix(strings.Repeat(placeholder+", ", len(chunk)), ", ") + conflict
		if _, err := tx.ExecContext(ctx, s.q(query), args...); err != nil {
			return err
		}
	}
	return nil
}

/**
 * @brief 一次查询要读取的数据源区间。
 */
type trafficPlan struct {
	fromDay int64      ///< 日汇总起始日期键（含）。
	toDay   int64      ///< 日汇总结束日期键（不含）。
	minutes [][2]int64 ///< 改读分钟汇总的左闭右开秒区间，最多首尾两段。
}

/**
 * @brief 决定时段内每个本地日读日汇总还是分钟汇总。
 * @param ctx 数据库操作上下文
 * @param since 时段起点（含）
 * @param until 时段终点（不含）
 * @return 同一天只出现在一种数据源中的读取计划
 * @return 探测分钟量是否留存失败时返回数据库错误
 * @details 只有首尾两日可能不足一日。分钟量按整日清理，因此某日有任一分钟行即表示该日分钟量完整。
 */
func (s *SQLStore) planTraffic(ctx context.Context, since, until time.Time) (trafficPlan, error) {
	first, last := trafficDayStart(since), trafficDayStart(until.Add(-time.Nanosecond))
	plan := trafficPlan{fromDay: trafficDayKey(first), toDay: trafficDayKey(last) + 1}
	edges := []time.Time{first}
	if last.After(first) {
		edges = append(edges, last)
	}
	for _, day := range edges {
		next := day.AddDate(0, 0, 1)
		if !since.After(day) && !until.Before(next) {
			continue
		}
		var retained bool
		if err := s.db.QueryRowContext(ctx, s.q(`SELECT EXISTS(SELECT 1 FROM traffic_minutes WHERE minute_at >= ? AND minute_at < ?)`),
			day.Unix(), next.Unix()).Scan(&retained); err != nil {
			return trafficPlan{}, fmt.Errorf("probe traffic minutes: %w", err)
		}
		if !retained {
			continue
		}
		from, to := day, next
		if since.After(from) {
			from = since
		}
		if until.Before(to) {
			to = until
		}
		plan.minutes = append(plan.minutes, [2]int64{from.Unix(), to.Unix()})
		if day.Equal(first) {
			plan.fromDay = trafficDayKey(next)
		}
		if day.Equal(last) {
			plan.toDay = trafficDayKey(day)
		}
	}
	return plan, nil
}

/**
 * @brief 按读取计划拼接日表与分钟表的联合子查询。
 * @param dayTable 日汇总表
 * @param minuteTable 分钟汇总表
 * @param columns 两表共有的查询列
 * @param where 以 AND 开头的附加条件，可为空
 * @param whereArgs 附加条件参数
 * @return 带括号和别名 t 的子查询，附加列 bucket 为该行所在日期键
 * @return 与占位符顺序一致的参数
 */
func (p trafficPlan) source(dayTable, minuteTable, columns, where string, whereArgs []any) (string, []any) {
	parts := []string{"SELECT day_key AS bucket, " + columns + " FROM " + dayTable + " WHERE day_key >= ? AND day_key < ?" + where}
	args := append([]any{p.fromDay, p.toDay}, whereArgs...)
	for _, span := range p.minutes {
		parts = append(parts, fmt.Sprintf("SELECT %d AS bucket, %s FROM %s WHERE minute_at >= ? AND minute_at < ?%s",
			trafficDayKey(time.Unix(span[0], 0)), columns, minuteTable, where))
		args = append(append(args, span[0], span[1]), whereArgs...)
	}
	return "(" + strings.Join(parts, " UNION ALL ") + ") AS t", args
}

/**
 * @brief 把筛选条件中的维度部分转换为查询条件。
 * @param filter 筛选条件，时段字段不参与
 * @return 以 AND 开头的条件，无维度条件时为空
 * @return 条件参数
 */
func trafficDimWhere(filter model.TrafficFilter) (string, []any) {
	var where strings.Builder
	var args []any
	add := func(column string, value any) {
		where.WriteString(" AND " + column + " = ?")
		args = append(args, value)
	}
	if filter.ChannelID != nil {
		add("channel_id", *filter.ChannelID)
	}
	if filter.AuthTokenID != nil {
		add("auth_token_id", *filter.AuthTokenID)
	}
	if filter.RequestModel != "" {
		add("request_model", trafficText(filter.RequestModel, trafficModelMaxChars))
	}
	if filter.ForwardModel != "" {
		add("forward_model", trafficText(filter.ForwardModel, trafficModelMaxChars))
	}
	if filter.Protocol != "" {
		add("protocol", filter.Protocol)
	}
	if filter.Source != "" {
		add("source", filter.Source)
	}
	return where.String(), args
}

/**
 * @brief 生成对一组列做聚合并转为整数的查询列表。
 * @param function 聚合函数名
 * @param columns 列名
 * @return 逗号分隔的聚合表达式，无行时结果为零
 */
func (s *SQLStore) trafficAggregate(function string, columns []string) string {
	expressions := make([]string, len(columns))
	for i, column := range columns {
		expressions[i] = fmt.Sprintf("CAST(COALESCE(%s(%s), 0) AS %s)", function, column, s.ledgerSumType())
	}
	return strings.Join(expressions, ", ")
}

/**
 * @brief 从本库汇总时段流量。
 * @param ctx 数据库操作上下文
 * @param filter 时段与维度条件
 * @return 四个方向的字节数
 * @return 查询失败时返回数据库错误
 */
func (s *SQLStore) TrafficTotals(ctx context.Context, filter model.TrafficFilter) (model.TrafficBytes, error) {
	s = s.analytics
	plan, err := s.planTraffic(ctx, filter.Since, filter.Until)
	if err != nil {
		return model.TrafficBytes{}, err
	}
	where, whereArgs := trafficDimWhere(filter)
	source, args := plan.source("traffic_days", "traffic_minutes", strings.Join(trafficByteColumns, ", "), where, whereArgs)
	var total model.TrafficBytes
	err = s.db.QueryRowContext(ctx, s.q("SELECT "+s.trafficAggregate("SUM", trafficByteColumns)+" FROM "+source), args...).
		Scan(&total.ClientIn, &total.ClientOut, &total.UpstreamIn, &total.UpstreamOut)
	if err != nil {
		return model.TrafficBytes{}, fmt.Errorf("sum traffic: %w", err)
	}
	return total, nil
}

/**
 * @brief 从本库查询单个范围的时段峰值。
 * @param ctx 数据库操作上下文
 * @param scope 统计范围
 * @param since 时段起点（含）
 * @param until 时段终点（不含）
 * @return 两个方向的峰值
 * @return 查询失败时返回数据库错误
 */
func (s *SQLStore) TrafficPeak(ctx context.Context, scope model.TrafficScope, since, until time.Time) (model.TrafficPeak, error) {
	s = s.analytics
	plan, err := s.planTraffic(ctx, since, until)
	if err != nil {
		return model.TrafficPeak{}, err
	}
	source, args := plan.source("traffic_day_peaks", "traffic_minute_peaks", strings.Join(trafficPeakColumns, ", "),
		" AND scope_kind = ? AND scope_id = ?", []any{string(scope.Kind), trafficText(scope.ID, trafficModelMaxChars)})
	var peak model.TrafficPeak
	err = s.db.QueryRowContext(ctx, s.q("SELECT "+s.trafficAggregate("MAX", trafficPeakColumns)+" FROM "+source), args...).
		Scan(&peak.In, &peak.Out)
	if err != nil {
		return model.TrafficPeak{}, fmt.Errorf("peak traffic: %w", err)
	}
	return peak, nil
}

/**
 * @brief 清理本库中过期的分钟量与分钟峰值。
 * @param ctx 数据库操作上下文
 * @param cutoff 所在本地日之前的数据被删除
 * @return 删除失败时返回数据库错误
 */
func (s *SQLStore) CleanupTrafficMinutesBefore(ctx context.Context, cutoff time.Time) error {
	boundary := trafficDayStart(cutoff).Unix()
	for _, table := range []string{"traffic_minutes", "traffic_minute_peaks"} {
		if _, err := s.db.ExecContext(ctx, s.q("DELETE FROM "+table+" WHERE minute_at < ?"), boundary); err != nil {
			return fmt.Errorf("cleanup %s: %w", table, err)
		}
	}
	return nil
}

/**
 * @brief 从本库查询流量趋势。
 * @param ctx 数据库操作上下文
 * @param filter 时段与维度条件
 * @param granularity 时间粒度
 * @return 按时间升序的时间桶
 * @return 粒度未知或查询失败时返回错误
 */
func (s *SQLStore) TrafficSeries(ctx context.Context, filter model.TrafficFilter, granularity model.TrafficGranularity) ([]model.TrafficSeriesPoint, error) {
	s = s.analytics
	where, whereArgs := trafficDimWhere(filter)
	columns := strings.Join(trafficByteColumns, ", ")
	var source string
	var args []any
	var bucketStart func(bucket int64) time.Time
	switch granularity {
	case model.TrafficGranularityDay:
		plan, err := s.planTraffic(ctx, filter.Since, filter.Until)
		if err != nil {
			return nil, err
		}
		source, args = plan.source("traffic_days", "traffic_minutes", columns, where, whereArgs)
		bucketStart = func(key int64) time.Time {
			return time.Date(int(key/10000), time.Month(key/100%100), int(key%100), 0, 0, 0, 0, time.Local)
		}
	case model.TrafficGranularityHour:
		// 时区偏移都是 15 分钟的整数倍，SQL 先按刻钟聚合，再归到本地小时
		source = "(SELECT minute_at - minute_at % 900 AS bucket, " + columns +
			" FROM traffic_minutes WHERE minute_at >= ? AND minute_at < ?" + where + ") AS t"
		args = append([]any{filter.Since.Unix(), filter.Until.Unix()}, whereArgs...)
		bucketStart = func(quarter int64) time.Time { return model.TrafficHourStart(time.Unix(quarter, 0)) }
	default:
		return nil, fmt.Errorf("unsupported traffic granularity %q", granularity)
	}

	rows, err := s.queryWith(ctx, s.db, "SELECT bucket, "+s.trafficAggregate("SUM", trafficByteColumns)+
		" FROM "+source+" GROUP BY bucket ORDER BY bucket", args...)
	if err != nil {
		return nil, fmt.Errorf("query traffic series: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var series []model.TrafficSeriesPoint
	for rows.Next() {
		var bucket int64
		var b model.TrafficBytes
		if err := rows.Scan(&bucket, &b.ClientIn, &b.ClientOut, &b.UpstreamIn, &b.UpstreamOut); err != nil {
			return nil, fmt.Errorf("scan traffic series: %w", err)
		}
		at := bucketStart(bucket).Unix()
		if last := len(series) - 1; last >= 0 && series[last].At == at {
			series[last].Bytes = series[last].Bytes.Plus(b)
			continue
		}
		series = append(series, model.TrafficSeriesPoint{At: at, Bytes: b})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("read traffic series: %w", err)
	}
	return series, nil
}

/**
 * @brief 排行维度对应的列和实体类别。
 */
var trafficGroups = map[model.TrafficGroupBy]struct {
	column string                 ///< 分组列名。
	empty  string                 ///< 表示无归属的 SQL 字面量。
	entity model.TrafficScopeKind ///< 键为实体 ID 时的类别，其余为空。
}{
	model.TrafficGroupChannel:      {"channel_id", "0", model.TrafficScopeChannel},
	model.TrafficGroupToken:        {"auth_token_id", "0", model.TrafficScopeToken},
	model.TrafficGroupRequestModel: {"request_model", "''", ""},
	model.TrafficGroupForwardModel: {"forward_model", "''", ""},
	model.TrafficGroupProtocol:     {"protocol", "''", ""},
}

/**
 * @brief 从本库查询流量排行。
 * @param ctx 数据库操作上下文
 * @param filter 时段与维度条件
 * @param groupBy 分组维度
 * @return 按总流量降序的排行行
 * @return 分组维度未知或查询失败时返回错误
 */
func (s *SQLStore) TrafficRank(ctx context.Context, filter model.TrafficFilter, groupBy model.TrafficGroupBy) ([]model.TrafficRankRow, error) {
	return s.TrafficRankWithEntities(ctx, s, filter, groupBy)
}

/**
 * @brief 从本库读取流量排行，从另一个库读取渠道与令牌的当前名称。
 * @param ctx 数据库操作上下文
 * @param entities 渠道与令牌的权威库
 * @param filter 时段与维度条件
 * @param groupBy 分组维度
 * @return 排行行，语义同 Store.TrafficRank
 * @return 分组维度未知或任一库查询失败时返回错误
 */
func (s *SQLStore) TrafficRankWithEntities(ctx context.Context, entities *SQLStore, filter model.TrafficFilter, groupBy model.TrafficGroupBy) ([]model.TrafficRankRow, error) {
	group, ok := trafficGroups[groupBy]
	if !ok {
		return nil, fmt.Errorf("unsupported traffic group %q", groupBy)
	}
	s = s.analytics
	plan, err := s.planTraffic(ctx, filter.Since, filter.Until)
	if err != nil {
		return nil, err
	}
	where, whereArgs := trafficDimWhere(filter)
	source, args := plan.source("traffic_days", "traffic_minutes", group.column+", "+strings.Join(trafficByteColumns, ", "), where, whereArgs)
	rows, err := s.queryWith(ctx, s.db, "SELECT "+group.column+", "+s.trafficAggregate("SUM", trafficByteColumns)+
		" FROM "+source+" WHERE "+group.column+" <> "+group.empty+" GROUP BY "+group.column+
		" ORDER BY SUM(client_in + client_out + upstream_in + upstream_out) DESC, "+group.column, args...)
	if err != nil {
		return nil, fmt.Errorf("query traffic rank: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ranking []model.TrafficRankRow
	for rows.Next() {
		var row model.TrafficRankRow
		b := &row.Bytes
		if err := rows.Scan(&row.Key, &b.ClientIn, &b.ClientOut, &b.UpstreamIn, &b.UpstreamOut); err != nil {
			return nil, fmt.Errorf("scan traffic rank: %w", err)
		}
		row.Name = row.Key
		ranking = append(ranking, row)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("read traffic rank: %w", err)
	}
	if group.entity == "" {
		return ranking, nil
	}

	ids := make([]int64, len(ranking))
	for i, row := range ranking {
		if ids[i], err = strconv.ParseInt(row.Key, 10, 64); err != nil {
			return nil, fmt.Errorf("parse traffic rank id %q: %w", row.Key, err)
		}
	}
	named, err := s.trafficEntities(ctx, entities, group.entity, ids)
	if err != nil {
		return nil, err
	}
	for i := range ranking {
		ranking[i].Name, ranking[i].Deleted = named[i].Name, named[i].Deleted
	}
	return ranking, nil
}

/**
 * @brief 为实体 ID 补充当前名称，已删除的实体回退到最后记录的名称。
 * @param ctx 数据库操作上下文
 * @param entities 渠道与令牌的权威库
 * @param kind TrafficScopeChannel 或 TrafficScopeToken
 * @param ids 实体 ID
 * @return 与 ids 一一对应的实体；从未记录名称的已删除实体名称为空
 * @return 查询任一库失败时返回数据库错误
 */
func (s *SQLStore) trafficEntities(ctx context.Context, entities *SQLStore, kind model.TrafficScopeKind, ids []int64) ([]model.TrafficEntity, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	current := "SELECT id, name FROM channels WHERE id IN ("
	if kind == model.TrafficScopeToken {
		current = "SELECT id, description FROM auth_tokens WHERE id IN ("
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ") + ")"
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	names := func(store *SQLStore, query string, args ...any) (map[int64]string, error) {
		rows, err := store.queryWith(ctx, store.db, query+placeholders, args...)
		if err != nil {
			return nil, fmt.Errorf("query traffic %s names: %w", kind, err)
		}
		defer func() { _ = rows.Close() }()
		result := make(map[int64]string, len(ids))
		for rows.Next() {
			var id int64
			var name string
			if err := rows.Scan(&id, &name); err != nil {
				return nil, fmt.Errorf("scan traffic %s name: %w", kind, err)
			}
			result[id] = name
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, fmt.Errorf("read traffic %s names: %w", kind, err)
		}
		return result, nil
	}

	live, err := names(entities, current, args...)
	if err != nil {
		return nil, err
	}
	recorded, err := names(s, "SELECT entity_id, name FROM traffic_entity_names WHERE kind = ? AND entity_id IN (",
		append([]any{string(kind)}, args...)...)
	if err != nil {
		return nil, err
	}
	result := make([]model.TrafficEntity, len(ids))
	for i, id := range ids {
		name, exists := live[id]
		if !exists {
			name = recorded[id]
		}
		result[i] = model.TrafficEntity{ID: id, Name: name, Deleted: !exists}
	}
	return result, nil
}

/**
 * @brief 从本库查询流量筛选项。
 * @param ctx 数据库操作上下文
 * @param filter 时段与维度条件
 * @return 各维度出现过的取值
 * @return 查询失败时返回数据库错误
 */
func (s *SQLStore) TrafficFilterOptions(ctx context.Context, filter model.TrafficFilter) (model.TrafficFilterOptions, error) {
	return s.TrafficFilterOptionsWithEntities(ctx, s, filter)
}

/**
 * @brief 从本库读取流量筛选项，从另一个库读取渠道与令牌的当前名称。
 * @param ctx 数据库操作上下文
 * @param entities 渠道与令牌的权威库
 * @param filter 时段与维度条件
 * @return 筛选项，语义同 Store.TrafficFilterOptions
 * @return 任一库查询失败时返回数据库错误
 */
func (s *SQLStore) TrafficFilterOptionsWithEntities(ctx context.Context, entities *SQLStore, filter model.TrafficFilter) (model.TrafficFilterOptions, error) {
	var options model.TrafficFilterOptions
	s = s.analytics
	plan, err := s.planTraffic(ctx, filter.Since, filter.Until)
	if err != nil {
		return options, err
	}
	where, whereArgs := trafficDimWhere(filter)
	const columns = "channel_id, auth_token_id, request_model, forward_model, protocol, source"
	source, args := plan.source("traffic_days", "traffic_minutes", columns, where, whereArgs)
	rows, err := s.queryWith(ctx, s.db, "SELECT DISTINCT "+columns+" FROM "+source, args...)
	if err != nil {
		return options, fmt.Errorf("query traffic filter options: %w", err)
	}
	defer func() { _ = rows.Close() }()
	channels, tokens := map[int64]struct{}{}, map[int64]struct{}{}
	requestModels, forwardModels := map[string]struct{}{}, map[string]struct{}{}
	protocols, sources := map[string]struct{}{}, map[string]struct{}{}
	for rows.Next() {
		var d model.TrafficDims
		if err := rows.Scan(&d.ChannelID, &d.AuthTokenID, &d.RequestModel, &d.ForwardModel, &d.Protocol, &d.Source); err != nil {
			return options, fmt.Errorf("scan traffic filter options: %w", err)
		}
		channels[d.ChannelID], tokens[d.AuthTokenID] = struct{}{}, struct{}{}
		requestModels[d.RequestModel], forwardModels[d.ForwardModel] = struct{}{}, struct{}{}
		protocols[d.Protocol], sources[d.Source] = struct{}{}, struct{}{}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return options, fmt.Errorf("read traffic filter options: %w", err)
	}

	delete(channels, 0)
	delete(tokens, 0)
	if options.Channels, err = s.trafficEntities(ctx, entities, model.TrafficScopeChannel, slices.Sorted(maps.Keys(channels))); err != nil {
		return options, err
	}
	if options.Tokens, err = s.trafficEntities(ctx, entities, model.TrafficScopeToken, slices.Sorted(maps.Keys(tokens))); err != nil {
		return options, err
	}
	values := func(set map[string]struct{}) []string {
		delete(set, "")
		return slices.Sorted(maps.Keys(set))
	}
	options.RequestModels, options.ForwardModels = values(requestModels), values(forwardModels)
	options.Protocols, options.Sources = values(protocols), values(sources)
	return options, nil
}

/**
 * @brief 读取本库的采集起点，尚未登记时先登记。
 * @param ctx 数据库操作上下文
 * @param now 首次登记使用的时刻
 * @return 已登记的采集起点
 * @return 写入或读取失败时返回数据库错误
 * @note 只有尚未登记时才写库，只读查询不争抢写锁；并发首次登记以先写入者为准
 */
func (s *SQLStore) EnsureTrafficCollectionStart(ctx context.Context, now time.Time) (time.Time, error) {
	var startedAt int64
	read := func() error {
		return s.QueryRowContext(ctx, "SELECT started_at FROM traffic_collection WHERE id = 1").Scan(&startedAt)
	}
	err := read()
	if errors.Is(err, sql.ErrNoRows) {
		insert := "INSERT IGNORE INTO traffic_collection (id, started_at) VALUES (1, ?)"
		if s.supportsONConflict() {
			insert = "INSERT INTO traffic_collection (id, started_at) VALUES (1, ?) ON CONFLICT (id) DO NOTHING"
		}
		if _, err := s.ExecContext(ctx, insert, now.Unix()); err != nil {
			return time.Time{}, fmt.Errorf("record traffic collection start: %w", err)
		}
		err = read()
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("read traffic collection start: %w", err)
	}
	return time.Unix(startedAt, 0), nil
}
