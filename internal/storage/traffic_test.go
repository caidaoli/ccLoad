package storage

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"ccLoad/internal/model"
	sqlstore "ccLoad/internal/storage/sql"
)

/**
 * @brief 取服务器本地时区中固定日期的某一分钟起点。
 * @param day 2026 年 6 月内的日期
 * @param hour 小时
 * @param minute 分钟
 * @return 对应的本地时刻
 */
func trafficTime(day, hour, minute int) time.Time {
	return time.Date(2026, 6, day, hour, minute, 0, 0, time.Local)
}

/**
 * @brief 验证批内与批间重复键按量累加、峰值取最大值。
 * @param t 测试上下文
 * @param store 空的待测存储
 */
func assertTrafficAccumulation(t *testing.T, store Store) {
	t.Helper()
	ctx := context.Background()
	minute := trafficTime(10, 9, 30).Unix()
	dims := model.TrafficDims{ChannelID: 1, AuthTokenID: 2, RequestModel: "gpt", ForwardModel: "gpt-up", Protocol: "openai", Source: model.LogSourceProxy}
	bytes := model.TrafficBytes{ClientIn: 1, ClientOut: 2, UpstreamIn: 3, UpstreamOut: 4}
	global := model.TrafficScope{Kind: model.TrafficScopeGlobal}
	for _, peak := range []model.TrafficPeak{{In: 100, Out: 5}, {In: 50, Out: 70}} {
		err := store.AddTrafficBatch(ctx, model.TrafficBatch{
			Points: []model.TrafficPoint{{MinuteAt: minute, Dims: dims, Bytes: bytes}, {MinuteAt: minute, Dims: dims, Bytes: bytes}},
			Peaks:  []model.TrafficPeakPoint{{MinuteAt: minute, Scope: global, Peak: peak}, {MinuteAt: minute, Scope: global, Peak: model.TrafficPeak{In: 1, Out: 1}}},
		})
		if err != nil {
			t.Fatalf("AddTrafficBatch: %v", err)
		}
	}

	want := model.TrafficBytes{ClientIn: 4, ClientOut: 8, UpstreamIn: 12, UpstreamOut: 16}
	// 整日读日表，不足一日读分钟表，两张表必须一致
	for name, filter := range map[string]model.TrafficFilter{
		"day":    {Since: trafficTime(10, 0, 0), Until: trafficTime(11, 0, 0)},
		"minute": {Since: trafficTime(10, 9, 0), Until: trafficTime(10, 10, 0)},
	} {
		got, err := store.TrafficTotals(ctx, filter)
		if err != nil || got != want {
			t.Fatalf("%s totals = (%+v, %v), want %+v", name, got, err, want)
		}
		peak, err := store.TrafficPeak(ctx, global, filter.Since, filter.Until)
		if err != nil || peak != (model.TrafficPeak{In: 100, Out: 70}) {
			t.Fatalf("%s peak = (%+v, %v)", name, peak, err)
		}
	}
}

/**
 * @brief 向指定时刻写入一条上游入站流量及全局峰值。
 * @param t 测试上下文
 * @param store 待写入的存储
 * @param at 分钟起点
 * @param bytes 上游入站字节数，同时作为峰值
 */
func addTrafficAt(t *testing.T, store Store, at time.Time, bytes int64) {
	t.Helper()
	err := store.AddTrafficBatch(context.Background(), model.TrafficBatch{
		Points: []model.TrafficPoint{{MinuteAt: at.Unix(), Dims: model.TrafficDims{ChannelID: 1, Protocol: "openai", Source: model.LogSourceProxy},
			Bytes: model.TrafficBytes{UpstreamIn: bytes}}},
		Peaks: []model.TrafficPeakPoint{{MinuteAt: at.Unix(), Scope: model.TrafficScope{Kind: model.TrafficScopeGlobal}, Peak: model.TrafficPeak{In: bytes}}},
	})
	if err != nil {
		t.Fatalf("AddTrafficBatch: %v", err)
	}
}

/**
 * @brief 验证整日读日汇总、首尾不足一日读分钟汇总，且清理分钟量后历史仍按日可查。
 * @param t 测试上下文
 * @param store 空的待测存储
 */
func assertTrafficSourceSelection(t *testing.T, store Store) {
	t.Helper()
	ctx := context.Background()
	addTrafficAt(t, store, trafficTime(10, 2, 0), 1)
	addTrafficAt(t, store, trafficTime(10, 20, 0), 2)
	addTrafficAt(t, store, trafficTime(11, 12, 0), 4)
	addTrafficAt(t, store, trafficTime(12, 2, 0), 8)
	addTrafficAt(t, store, trafficTime(12, 20, 0), 16)

	check := func(label string, since, until time.Time, wantBytes, wantPeak int64) {
		t.Helper()
		total, err := store.TrafficTotals(ctx, model.TrafficFilter{Since: since, Until: until})
		if err != nil || total != (model.TrafficBytes{UpstreamIn: wantBytes}) {
			t.Fatalf("%s totals = (%+v, %v), want %d", label, total, err, wantBytes)
		}
		peak, err := store.TrafficPeak(ctx, model.TrafficScope{Kind: model.TrafficScopeGlobal}, since, until)
		if err != nil || peak.In != wantPeak {
			t.Fatalf("%s peak = (%+v, %v), want %d", label, peak, err, wantPeak)
		}
	}

	check("partial edges", trafficTime(10, 12, 0), trafficTime(12, 12, 0), 2+4+8, 8)
	check("whole days", trafficTime(10, 0, 0), trafficTime(13, 0, 0), 31, 16)
	check("within one day", trafficTime(12, 12, 0), trafficTime(12, 23, 0), 16, 16)

	// 清理点落在 11 日中间：只删更早的整日分钟量，11 日分钟量保持完整
	if err := store.CleanupTrafficMinutesBefore(ctx, trafficTime(11, 15, 0)); err != nil {
		t.Fatalf("CleanupTrafficMinutesBefore: %v", err)
	}
	check("cleaned first day counts whole", trafficTime(10, 12, 0), trafficTime(12, 12, 0), 1+2+4+8, 8)
	check("retained boundary day", trafficTime(11, 13, 0), trafficTime(12, 0, 0), 0, 0)
	check("whole days after cleanup", trafficTime(10, 0, 0), trafficTime(13, 0, 0), 31, 16)
}

/**
 * @brief 验证趋势按本地日与本地小时分桶，且日趋势与合计取同一数据源。
 * @param t 测试上下文
 * @param store 空的待测存储
 */
func assertTrafficSeries(t *testing.T, store Store) {
	t.Helper()
	ctx := context.Background()
	addTrafficAt(t, store, trafficTime(10, 2, 0), 1)
	addTrafficAt(t, store, trafficTime(10, 20, 5), 2)
	addTrafficAt(t, store, trafficTime(10, 20, 50), 4)
	addTrafficAt(t, store, trafficTime(11, 12, 0), 8)
	addTrafficAt(t, store, trafficTime(12, 2, 0), 16)
	addTrafficAt(t, store, trafficTime(12, 20, 0), 32)

	point := func(at time.Time, bytes int64) model.TrafficSeriesPoint {
		return model.TrafficSeriesPoint{At: at.Unix(), Bytes: model.TrafficBytes{UpstreamIn: bytes}}
	}
	filter := model.TrafficFilter{Since: trafficTime(10, 12, 0), Until: trafficTime(12, 12, 0)}
	for granularity, want := range map[model.TrafficGranularity][]model.TrafficSeriesPoint{
		model.TrafficGranularityDay:  {point(trafficTime(10, 0, 0), 6), point(trafficTime(11, 0, 0), 8), point(trafficTime(12, 0, 0), 16)},
		model.TrafficGranularityHour: {point(trafficTime(10, 20, 0), 6), point(trafficTime(11, 12, 0), 8), point(trafficTime(12, 2, 0), 16)},
	} {
		got, err := store.TrafficSeries(ctx, filter, granularity)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("%s series = (%+v, %v), want %+v", granularity, got, err, want)
		}
	}
}

/**
 * @brief 验证排行与筛选项：当前名称、已删除实体的最后名称、同名重建各自独立、空键不入列。
 * @param t 测试上下文
 * @param store 空的待测存储
 */
func assertTrafficRankAndOptions(t *testing.T, store Store) {
	t.Helper()
	ctx := context.Background()
	newChannel := func(name string) int64 {
		created, err := store.CreateConfig(ctx, &model.Config{Name: name, AuthType: model.AuthTypeAPIKey, URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true})
		if err != nil {
			t.Fatalf("CreateConfig: %v", err)
		}
		return created.ID
	}
	oldChannel := newChannel("same")
	token := &model.AuthToken{Token: model.HashToken("traffic-token"), Description: "team", IsActive: true, CreatedAt: time.Now()}
	if err := store.CreateAuthToken(ctx, token); err != nil {
		t.Fatalf("CreateAuthToken: %v", err)
	}

	longModel := strings.Repeat("模", 200)
	minute := trafficTime(10, 9, 0).Unix()
	write := func(channelID, size int64, requestModel string) {
		t.Helper()
		client := model.TrafficDims{AuthTokenID: token.ID, RequestModel: requestModel, Protocol: "openai", Source: model.LogSourceProxy}
		upstream := client
		upstream.ChannelID, upstream.ForwardModel = channelID, "Model"
		err := store.AddTrafficBatch(ctx, model.TrafficBatch{
			Points: []model.TrafficPoint{
				{MinuteAt: minute, Dims: client, Bytes: model.TrafficBytes{ClientIn: 1}},
				{MinuteAt: minute, Dims: upstream, Bytes: model.TrafficBytes{UpstreamOut: size}},
			},
			Names: []model.TrafficEntityName{
				{Kind: model.TrafficScopeChannel, ID: channelID, Name: "same"},
				{Kind: model.TrafficScopeToken, ID: token.ID, Name: "team-old"},
				{Kind: model.TrafficScopeToken, ID: token.ID, Name: "team"},
			},
		})
		if err != nil {
			t.Fatalf("AddTrafficBatch: %v", err)
		}
	}
	write(oldChannel, 10, "model")
	if err := store.DeleteConfig(ctx, oldChannel); err != nil {
		t.Fatalf("DeleteConfig: %v", err)
	}
	channel := newChannel("same")
	write(channel, 20, longModel)

	day := model.TrafficFilter{Since: trafficTime(10, 0, 0), Until: trafficTime(11, 0, 0)}
	row := func(key, name string, deleted bool, bytes model.TrafficBytes) model.TrafficRankRow {
		return model.TrafficRankRow{Key: key, Name: name, Deleted: deleted, Bytes: bytes}
	}
	oldKey, key, tokenKey := strconv.FormatInt(oldChannel, 10), strconv.FormatInt(channel, 10), strconv.FormatInt(token.ID, 10)
	truncated := strings.Repeat("模", 191)
	both := model.TrafficBytes{ClientIn: 2, UpstreamOut: 30}
	for group, want := range map[model.TrafficGroupBy][]model.TrafficRankRow{
		model.TrafficGroupChannel: {
			row(key, "same", false, model.TrafficBytes{UpstreamOut: 20}),
			row(oldKey, "same", true, model.TrafficBytes{UpstreamOut: 10}),
		},
		model.TrafficGroupToken: {row(tokenKey, "team", false, both)},
		model.TrafficGroupRequestModel: {
			row(truncated, truncated, false, model.TrafficBytes{ClientIn: 1, UpstreamOut: 20}),
			row("model", "model", false, model.TrafficBytes{ClientIn: 1, UpstreamOut: 10}),
		},
		model.TrafficGroupForwardModel: {row("Model", "Model", false, model.TrafficBytes{UpstreamOut: 30})},
		model.TrafficGroupProtocol:     {row("openai", "openai", false, both)},
	} {
		got, err := store.TrafficRank(ctx, day, group)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("%s rank = (%+v, %v), want %+v", group, got, err, want)
		}
	}

	options, err := store.TrafficFilterOptions(ctx, day)
	want := model.TrafficFilterOptions{
		Channels:      []model.TrafficEntity{{ID: oldChannel, Name: "same", Deleted: true}, {ID: channel, Name: "same"}},
		Tokens:        []model.TrafficEntity{{ID: token.ID, Name: "team"}},
		RequestModels: []string{"model", truncated},
		ForwardModels: []string{"Model"},
		Protocols:     []string{"openai"},
		Sources:       []string{model.LogSourceProxy},
	}
	if err != nil || !reflect.DeepEqual(options, want) {
		t.Fatalf("options = (%+v, %v), want %+v", options, err, want)
	}

	// 组合筛选旧渠道和令牌仍能查到；超长模型名按入库形式匹配
	for name, tc := range map[string]struct {
		channelID    int64
		requestModel string
		want         int64
	}{"deleted channel": {oldChannel, "", 10}, "long model": {channel, longModel, 20}} {
		filter := day
		filter.ChannelID, filter.AuthTokenID, filter.RequestModel = &tc.channelID, &token.ID, tc.requestModel
		got, err := store.TrafficTotals(ctx, filter)
		if err != nil || got != (model.TrafficBytes{UpstreamOut: tc.want}) {
			t.Fatalf("%s totals = (%+v, %v)", name, got, err)
		}
	}
	limited := day
	limited.ChannelID = &oldChannel
	options, err = store.TrafficFilterOptions(ctx, limited)
	if err != nil || !slices.Equal(options.RequestModels, []string{"model"}) || len(options.Channels) != 1 {
		t.Fatalf("limited options = (%+v, %v)", options, err)
	}
}

/**
 * @brief 验证采集起点只在首次登记。
 * @param t 测试上下文
 * @param store 空的待测存储
 */
func assertTrafficCollectionStart(t *testing.T, store Store) {
	t.Helper()
	first := trafficTime(10, 9, 0)
	for _, now := range []time.Time{first, first.Add(time.Hour)} {
		got, err := store.EnsureTrafficCollectionStart(context.Background(), now)
		if err != nil || !got.Equal(first) {
			t.Fatalf("EnsureTrafficCollectionStart(%s) = (%s, %v), want %s", now, got, err, first)
		}
	}
}

/**
 * @brief 验证超过单条语句行数的批次完整写入，且无法入库的字节不会让整批失败。
 * @param t 测试上下文
 * @param store 空的待测存储
 */
func assertTrafficLargeAndDirtyBatch(t *testing.T, store Store) {
	t.Helper()
	ctx := context.Background()
	minute := trafficTime(10, 9, 0).Unix()
	batch := model.TrafficBatch{}
	for id := range int64(450) {
		batch.Points = append(batch.Points, model.TrafficPoint{MinuteAt: minute,
			Dims: model.TrafficDims{AuthTokenID: id + 1, RequestModel: "a\x00b\xff", Source: model.LogSourceProxy}, Bytes: model.TrafficBytes{ClientIn: 1}})
	}
	if err := store.AddTrafficBatch(ctx, batch); err != nil {
		t.Fatalf("AddTrafficBatch: %v", err)
	}
	got, err := store.TrafficRank(ctx, model.TrafficFilter{Since: trafficTime(10, 0, 0), Until: trafficTime(11, 0, 0)}, model.TrafficGroupRequestModel)
	if err != nil || len(got) != 1 || got[0].Key != "ab\uFFFD" || got[0].Bytes.ClientIn != 450 {
		t.Fatalf("rank = (%+v, %v)", got, err)
	}
}

/**
 * @brief 各数据库方言共用的流量存储契约，每项须在空库上运行。
 */
var trafficStoreContracts = map[string]func(*testing.T, Store){
	"Accumulation":    assertTrafficAccumulation,
	"SourceSelection": assertTrafficSourceSelection,
	"Series":          assertTrafficSeries,
	"RankAndOptions":  assertTrafficRankAndOptions,
	"CollectionStart": assertTrafficCollectionStart,
	"LargeDirtyBatch": assertTrafficLargeAndDirtyBatch,
}

/**
 * @brief 在 SQLite 上执行全部流量存储契约。
 * @param t 测试上下文
 */
func TestTrafficStoreSQLite(t *testing.T) {
	t.Parallel()
	for name, assert := range trafficStoreContracts {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := createTestSQLiteStore(t)
			t.Cleanup(func() { _ = store.Close() })
			assert(t, store)
		})
	}
}

/**
 * @brief 验证混合模式下流量只进主库，当前名称仍以 SQLite 权威库为准。
 * @param t 测试上下文
 */
func TestHybridStore_TrafficUsesPrimary(t *testing.T) {
	t.Parallel()
	primary, sqlite := createTestSQLiteStore(t), createTestSQLiteStore(t)
	hybrid := NewHybridStore(sqlite, primary)
	t.Cleanup(func() { _ = hybrid.Close() })
	ctx := context.Background()
	// 只存在于权威库的渠道，模拟主库副本尚未追上
	channel, err := sqlite.CreateConfig(ctx, &model.Config{Name: "local", AuthType: model.AuthTypeAPIKey, URLs: model.ChannelURLs{{URL: "https://example.com"}}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	minute := trafficTime(10, 9, 0)
	err = hybrid.AddTrafficBatch(ctx, model.TrafficBatch{Points: []model.TrafficPoint{{MinuteAt: minute.Unix(),
		Dims: model.TrafficDims{ChannelID: channel.ID, Source: model.LogSourceProxy}, Bytes: model.TrafficBytes{UpstreamIn: 7}}}})
	if err != nil {
		t.Fatal(err)
	}

	day := model.TrafficFilter{Since: trafficTime(10, 0, 0), Until: trafficTime(11, 0, 0)}
	for name, tc := range map[string]struct {
		store Store
		want  int64
	}{"primary": {primary, 7}, "sqlite": {sqlite, 0}, "hybrid": {hybrid, 7}} {
		got, err := tc.store.TrafficTotals(ctx, day)
		if err != nil || got.UpstreamIn != tc.want {
			t.Fatalf("%s totals = (%+v, %v), want %d", name, got, err, tc.want)
		}
	}
	ranking, err := hybrid.TrafficRank(ctx, day, model.TrafficGroupChannel)
	if err != nil || len(ranking) != 1 || ranking[0].Name != "local" || ranking[0].Deleted {
		t.Fatalf("hybrid rank = (%+v, %v)", ranking, err)
	}
}

/**
 * @brief 验证没有流量表的旧库升级后保留原数据并可记录流量。
 * @param t 测试上下文
 */
func TestMigrate_SQLite_AddsTrafficTablesToLegacyDatabase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	open := func() *sqlstore.SQLStore {
		store, err := CreateSQLiteStore(path)
		if err != nil {
			t.Fatalf("CreateSQLiteStore: %v", err)
		}
		return store.(*sqlstore.SQLStore)
	}
	legacy := open()
	if err := legacy.UpdateSetting(ctx, "log_retention_days", "3"); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"traffic_minutes", "traffic_minute_peaks", "traffic_days", "traffic_day_peaks", "traffic_entity_names", "traffic_collection"} {
		if _, err := legacy.ExecContext(ctx, "DROP TABLE "+table); err != nil {
			t.Fatal(err)
		}
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded := open()
	t.Cleanup(func() { _ = upgraded.Close() })
	setting, err := upgraded.GetSetting(ctx, "log_retention_days")
	if err != nil || setting.Value != "3" {
		t.Fatalf("legacy setting = (%+v, %v)", setting, err)
	}
	assertTrafficAccumulation(t, upgraded)
}
