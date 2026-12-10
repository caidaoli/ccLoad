package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"ccLoad/internal/model"
	"ccLoad/internal/storage"
)

// StatsCache 统计结果缓存层
//
// 核心职责：
// - 缓存统计查询结果，减少重复聚合计算
// - 智能 TTL：越近的数据 TTL 越短
// - filter 哈希：支持复杂过滤器的缓存键生成
// - 定期清理：后台 goroutine 清理过期条目，防止内存泄漏
// - 容量限制：最多 1000 个条目，超过时强制清理
//
// 设计原则：
// - KISS：简单的 sync.Map，避免过度工程
// - 透明降级：缓存失效不影响业务
type StatsCache struct {
	store      storage.Store
	cache      sync.Map     // key: cacheKey, value: *cachedStats
	entryCount atomic.Int64 // 当前缓存条目数（原子计数，避免锁）
	stopCh     chan struct{}
	stopWg     sync.WaitGroup
}

const maxCacheEntries = 1000 // 最大缓存条目数

// cachedStats 缓存的统计数据
type cachedStats struct {
	data   any       // 实际数据（[]model.StatsEntry 或 *model.RPMStats）
	expiry time.Time // 过期时间
}

// NewStatsCache 创建统计缓存实例
func NewStatsCache(store storage.Store) *StatsCache {
	sc := &StatsCache{
		store:  store,
		stopCh: make(chan struct{}),
	}

	// 启动后台清理 goroutine
	sc.stopWg.Add(1)
	go sc.cleanupWorker()

	return sc
}

// cleanupWorker 后台清理过期缓存条目
func (sc *StatsCache) cleanupWorker() {
	defer sc.stopWg.Done()

	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-sc.stopCh:
			return
		case <-ticker.C:
			sc.cleanupExpired()
		}
	}
}

// cleanupExpired 清理所有过期条目
func (sc *StatsCache) cleanupExpired() {
	now := time.Now()
	sc.cache.Range(func(key, value any) bool {
		cs := value.(*cachedStats)
		if now.After(cs.expiry) {
			if _, ok := sc.cache.LoadAndDelete(key); ok {
				sc.entryCount.Add(-1)
			}
		}
		return true
	})
}

// storeCache 存储缓存条目（带容量检查）
//
// 使用 LoadOrStore 保证原子性：要么是新插入（计数+1），要么是更新（计数不变）
func (sc *StatsCache) storeCache(key string, value *cachedStats) {
	if _, loaded := sc.cache.LoadOrStore(key, value); loaded {
		// key 已存在，LoadOrStore 不会插入，手动更新值
		sc.cache.Store(key, value)
		return
	}
	// 新插入成功，增加计数
	if sc.entryCount.Add(1) > maxCacheEntries {
		sc.cleanupExpired()
	}
}

// Close 关闭缓存（停止清理 goroutine）
func (sc *StatsCache) Close() {
	close(sc.stopCh)
	sc.stopWg.Wait()
}

// cachedLoad 命中未过期缓存直接返回，否则加载并按 endTime 计算 TTL 写入。
// 缓存值在请求间共享，调用方不得修改返回结果。
func cachedLoad[T any](sc *StatsCache, key string, endTime time.Time, load func() (T, error)) (T, error) {
	if cached, ok := sc.cache.Load(key); ok {
		cs := cached.(*cachedStats)
		if time.Now().Before(cs.expiry) {
			return cs.data.(T), nil
		}
	}

	result, err := load()
	if err != nil {
		var zero T
		return zero, err
	}
	sc.storeCache(key, &cachedStats{
		data:   result,
		expiry: time.Now().Add(calculateTTL(endTime)),
	})
	return result, nil
}

/**
 * @brief 查询并缓存渠道和模型统计数据
 * @param ctx 查询上下文
 * @param startTime 查询起点
 * @param endTime 查询终点
 * @param filter 日志筛选条件，可为 nil
 * @param isToday 是否统计最近一分钟的请求速率
 * @param withTimeline 是否需要匹配健康时间线的精确毫秒边界
 * @return 统计结果，调用方不得修改共享缓存
 * @return 查询失败时返回存储错误
 */
func (sc *StatsCache) GetStats(ctx context.Context, startTime, endTime time.Time, filter *model.LogFilter, isToday, withTimeline bool) ([]model.StatsEntry, error) {
	var key string
	if withTimeline {
		key = fmt.Sprintf("stats_exact:%t:%d:%d:%s", isToday, startTime.UnixMilli(), endTime.UnixMilli(), hashFilter(filter))
	} else {
		key = buildCacheKey(fmt.Sprintf("stats:%t", isToday), startTime, endTime, filter)
	}
	return cachedLoad(sc, key, endTime, func() ([]model.StatsEntry, error) {
		return sc.store.GetStats(ctx, startTime, endTime, filter, isToday)
	})
}

// GetStatsLite 获取轻量统计数据（带缓存）
func (sc *StatsCache) GetStatsLite(ctx context.Context, startTime, endTime time.Time, filter *model.LogFilter) ([]model.StatsEntry, error) {
	return cachedLoad(sc, buildCacheKey("stats_lite", startTime, endTime, filter), endTime, func() ([]model.StatsEntry, error) {
		return sc.store.GetStatsLite(ctx, startTime, endTime, filter)
	})
}

// GetUsageBreakdown 获取首页摘要所需的入口协议×渠道×模型用量（带缓存）。
func (sc *StatsCache) GetUsageBreakdown(ctx context.Context, startTime, endTime time.Time, filter *model.LogFilter) ([]model.UsageBreakdownRow, error) {
	return cachedLoad(sc, buildCacheKey("usage_breakdown", startTime, endTime, filter), endTime, func() ([]model.UsageBreakdownRow, error) {
		return sc.store.GetUsageBreakdown(ctx, startTime, endTime, filter)
	})
}

// GetRPMStats 获取 RPM 统计（带缓存）
func (sc *StatsCache) GetRPMStats(ctx context.Context, startTime, endTime time.Time, filter *model.LogFilter, isToday bool) (*model.RPMStats, error) {
	return cachedLoad(sc, buildCacheKey(fmt.Sprintf("rpm:%t", isToday), startTime, endTime, filter), endTime, func() (*model.RPMStats, error) {
		return sc.store.GetRPMStats(ctx, startTime, endTime, filter, isToday)
	})
}

/**
 * @brief 查询并缓存健康时间线分桶数据
 * @param ctx 查询上下文
 * @param params 毫秒级查询窗口、桶宽及日志筛选条件
 * @return 分桶结果，调用方不得修改共享缓存
 * @return 查询失败时返回存储错误
 * @details 缓存键使用精确时间边界，避免复用不同起点或终点的桶。
 */
func (sc *StatsCache) GetHealthTimeline(ctx context.Context, params model.HealthTimelineParams) ([]model.HealthTimelineRow, error) {
	until := time.UnixMilli(params.UntilMs)
	key := fmt.Sprintf("health_timeline:%d:%d:%d:%s", params.SinceMs, params.UntilMs, params.BucketMs, hashFilter(params.Filter))
	return cachedLoad(sc, key, until, func() ([]model.HealthTimelineRow, error) {
		return sc.store.GetHealthTimeline(ctx, params)
	})
}

// AggregateRangeWithFilter 获取趋势指标分桶数据（带缓存）。
func (sc *StatsCache) AggregateRangeWithFilter(ctx context.Context, since, until time.Time, bucket time.Duration, filter *model.LogFilter) ([]model.MetricPoint, error) {
	key := buildCacheKey(fmt.Sprintf("metrics:%d", bucket/time.Second), since, until, filter)
	return cachedLoad(sc, key, until, func() ([]model.MetricPoint, error) {
		return sc.store.AggregateRangeWithFilter(ctx, since, until, bucket, filter)
	})
}

// GetDistinctChannels 获取时间范围内出现过的渠道（带缓存）。
func (sc *StatsCache) GetDistinctChannels(ctx context.Context, startTime, endTime time.Time, filter *model.LogFilter) ([]model.ChannelNameID, error) {
	return cachedLoad(sc, buildCacheKey("distinct_channels", startTime, endTime, filter), endTime, func() ([]model.ChannelNameID, error) {
		return sc.store.GetDistinctChannels(ctx, startTime, endTime, filter)
	})
}

// GetDistinctModels 获取时间范围内出现过的模型（带缓存）。
func (sc *StatsCache) GetDistinctModels(ctx context.Context, startTime, endTime time.Time, filter *model.LogFilter) ([]string, error) {
	return cachedLoad(sc, buildCacheKey("distinct_models", startTime, endTime, filter), endTime, func() ([]string, error) {
		return sc.store.GetDistinctModels(ctx, startTime, endTime, filter)
	})
}

// GetAuthTokenRangeStats 获取时间范围内各令牌的统计与 RPM（带缓存）。
func (sc *StatsCache) GetAuthTokenRangeStats(ctx context.Context, startTime, endTime time.Time, isToday bool) (map[int64]*model.AuthTokenRangeStats, error) {
	return cachedLoad(sc, buildCacheKey(fmt.Sprintf("auth_token_range:%t", isToday), startTime, endTime, nil), endTime, func() (map[int64]*model.AuthTokenRangeStats, error) {
		stats, err := sc.store.GetAuthTokenStatsInRange(ctx, startTime, endTime)
		if err != nil {
			return nil, err
		}
		if err := sc.store.FillAuthTokenRPMStats(ctx, stats, startTime, endTime, isToday); err != nil {
			return nil, err
		}
		return stats, nil
	})
}

// buildCacheKey 生成缓存键
func buildCacheKey(typ string, startTime, endTime time.Time, filter *model.LogFilter) string {
	// 使用时间戳（秒）+ filter 哈希作为键。实时范围的 endTime 会随 time.Now()
	// 每秒变化，必须按 TTL 分桶，否则 30 秒缓存永远打不着。
	filterHash := hashFilter(filter)
	return fmt.Sprintf("%s:%d:%d:%s", typ, startTime.Unix(), cacheKeyEndUnix(endTime), filterHash)
}

func cacheKeyEndUnix(endTime time.Time) int64 {
	ttl := calculateTTL(endTime)
	if ttl <= 0 || ttl > 30*time.Second {
		return endTime.Unix()
	}

	bucketSeconds := int64(ttl / time.Second)
	if bucketSeconds <= 0 {
		return endTime.Unix()
	}
	return (endTime.Unix() / bucketSeconds) * bucketSeconds
}

// hashFilter 对 filter 进行哈希
func hashFilter(filter *model.LogFilter) string {
	if filter == nil {
		return "nil"
	}

	// 构建 filter 的字符串表示
	var parts []string
	if filter.ChannelID != nil {
		parts = append(parts, fmt.Sprintf("ch:%d", *filter.ChannelID))
	}
	if filter.UpstreamProtocol != "" {
		parts = append(parts, fmt.Sprintf("upstream_protocol:%s", filter.UpstreamProtocol))
	}
	if filter.ClientProtocol != "" {
		parts = append(parts, fmt.Sprintf("client_protocol:%s", filter.ClientProtocol))
	}
	if filter.ChannelName != "" {
		parts = append(parts, fmt.Sprintf("name_exact:%s", filter.ChannelName))
	}
	if filter.Model != "" {
		parts = append(parts, fmt.Sprintf("model:%s", filter.Model))
	}
	if filter.ChannelNameLike != "" {
		parts = append(parts, fmt.Sprintf("name:%s", filter.ChannelNameLike))
	}
	if filter.ModelLike != "" {
		parts = append(parts, fmt.Sprintf("model_like:%s", filter.ModelLike))
	}
	if filter.AuthTokenID != nil {
		parts = append(parts, fmt.Sprintf("auth:%d", *filter.AuthTokenID))
	}
	if filter.StatusCode != nil {
		parts = append(parts, fmt.Sprintf("status:%d", *filter.StatusCode))
	}
	if filter.LogSource != "" {
		parts = append(parts, fmt.Sprintf("source:%s", filter.LogSource))
	}

	// 排序确保顺序一致性
	sort.Strings(parts)

	// 计算 SHA256 哈希
	h := sha256.New()
	for _, part := range parts {
		h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil))[:16] // 取前16字符即可
}

// calculateTTL 根据时间范围计算 TTL
//
// TTL 策略：越近的数据 TTL 越短
//   - 最近 1 小时：30 秒
//   - 今天：5 分钟
//   - 最近 7 天：30 分钟
//   - 历史数据：2 小时
func calculateTTL(endTime time.Time) time.Duration {
	now := time.Now()

	// 最近 1 小时
	if endTime.After(now.Add(-1 * time.Hour)) {
		return 30 * time.Second
	}

	// 今天
	if endTime.After(now.Add(-24 * time.Hour)) {
		return 5 * time.Minute
	}

	// 最近 7 天
	if endTime.After(now.Add(-7 * 24 * time.Hour)) {
		return 30 * time.Minute
	}

	// 历史数据
	return 2 * time.Hour
}
