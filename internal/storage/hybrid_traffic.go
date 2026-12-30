//nolint:revive // HybridStore 方法实现 Store 接口，注释在接口定义处
package storage

import (
	"context"
	"time"

	"ccLoad/internal/model"
)

// 流量汇总直接读写主库：不经 SQLite 副本与 write-behind，启动时也不恢复到本地。

/**
 * @brief 把一批流量写入主库。
 * @param ctx 数据库操作上下文
 * @param batch 待写入的流量
 * @return 写入或提交失败时返回数据库错误
 */
func (h *HybridStore) AddTrafficBatch(ctx context.Context, batch model.TrafficBatch) error {
	return h.primary.AddTrafficBatch(ctx, batch)
}

/**
 * @brief 从主库汇总时段流量。
 * @param ctx 数据库操作上下文
 * @param filter 时段与维度条件
 * @return 四个方向的字节数
 * @return 查询失败时返回数据库错误
 */
func (h *HybridStore) TrafficTotals(ctx context.Context, filter model.TrafficFilter) (model.TrafficBytes, error) {
	return h.primary.TrafficTotals(ctx, filter)
}

/**
 * @brief 从主库查询单个范围的时段峰值。
 * @param ctx 数据库操作上下文
 * @param scope 统计范围
 * @param since 时段起点（含）
 * @param until 时段终点（不含）
 * @return 两个方向的峰值
 * @return 查询失败时返回数据库错误
 */
func (h *HybridStore) TrafficPeak(ctx context.Context, scope model.TrafficScope, since, until time.Time) (model.TrafficPeak, error) {
	return h.primary.TrafficPeak(ctx, scope, since, until)
}

/**
 * @brief 清理主库中过期的分钟量与分钟峰值。
 * @param ctx 数据库操作上下文
 * @param cutoff 所在本地日之前的数据被删除
 * @return 删除失败时返回数据库错误
 */
func (h *HybridStore) CleanupTrafficMinutesBefore(ctx context.Context, cutoff time.Time) error {
	return h.primary.CleanupTrafficMinutesBefore(ctx, cutoff)
}

/**
 * @brief 从主库查询流量趋势。
 * @param ctx 数据库操作上下文
 * @param filter 时段与维度条件
 * @param granularity 时间粒度
 * @return 按时间升序的时间桶
 * @return 粒度未知或查询失败时返回错误
 */
func (h *HybridStore) TrafficSeries(ctx context.Context, filter model.TrafficFilter, granularity model.TrafficGranularity) ([]model.TrafficSeriesPoint, error) {
	return h.primary.TrafficSeries(ctx, filter, granularity)
}

/**
 * @brief 从主库查询流量排行。
 * @param ctx 数据库操作上下文
 * @param filter 时段与维度条件
 * @param groupBy 分组维度
 * @return 按总流量降序的排行行
 * @return 分组维度未知或查询失败时返回错误
 * @details 当前名称读 SQLite 权威库：主库副本可能落后，会把新建的渠道或令牌误标为已删除。
 */
func (h *HybridStore) TrafficRank(ctx context.Context, filter model.TrafficFilter, groupBy model.TrafficGroupBy) ([]model.TrafficRankRow, error) {
	return h.primary.TrafficRankWithEntities(ctx, h.sqlite, filter, groupBy)
}

/**
 * @brief 从主库查询流量筛选项。
 * @param ctx 数据库操作上下文
 * @param filter 时段与维度条件
 * @return 各维度出现过的取值
 * @return 查询失败时返回数据库错误
 * @details 当前名称读 SQLite 权威库：主库副本可能落后，会把新建的渠道或令牌误标为已删除。
 */
func (h *HybridStore) TrafficFilterOptions(ctx context.Context, filter model.TrafficFilter) (model.TrafficFilterOptions, error) {
	return h.primary.TrafficFilterOptionsWithEntities(ctx, h.sqlite, filter)
}

/**
 * @brief 在主库登记并读取采集起点。
 * @param ctx 数据库操作上下文
 * @param now 首次登记使用的时刻
 * @return 已登记的采集起点
 * @return 写入或读取失败时返回数据库错误
 */
func (h *HybridStore) EnsureTrafficCollectionStart(ctx context.Context, now time.Time) (time.Time, error) {
	return h.primary.EnsureTrafficCollectionStart(ctx, now)
}
