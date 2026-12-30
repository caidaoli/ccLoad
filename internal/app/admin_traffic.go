package app

import (
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"ccLoad/internal/model"

	"github.com/gin-gonic/gin"
)

/**
 * @brief 流量查询的时段与趋势参数。
 */
const (
	trafficMinuteRetention   = 90 * 24 * time.Hour ///< 分钟汇总保留时长，更早的时段只能按本地整日读取。
	trafficHourlyDefaultSpan = 48 * time.Hour      ///< 未指定粒度时，不超过该时长的时段按小时返回。
)

/**
 * @brief 一次流量查询的生效时段。
 */
type trafficWindow struct {
	since   time.Time ///< 含起点，对齐到分钟。
	until   time.Time ///< 查询终点。
	dayOnly bool      ///< 时段触及分钟汇总留存期以外。
}

/**
 * @brief 按统计接口的时间范围参数确定生效时段。
 * @param c 请求上下文
 * @param now 当前时刻
 * @return 生效时段；超出分钟汇总留存期的端点扩展到整日
 */
func trafficQueryWindow(c *gin.Context, now time.Time) trafficWindow {
	since, until := ParsePaginationParams(c).GetTimeRangeAt(now)
	window := trafficWindow{since: since.Truncate(time.Minute), until: until}
	retained := beginningOfDay(now.Add(-trafficMinuteRetention))
	if window.since.Before(retained) {
		window.dayOnly = true
		window.since = beginningOfDay(window.since)
		if until.Before(retained) {
			window.until = endOfDay(until.Add(-time.Nanosecond))
		}
	}
	return window
}

/**
 * @brief 解析可选的正整数 ID 参数。
 * @param c 请求上下文
 * @param name 参数名
 * @return 未传时为 nil
 * @return 不是正整数时返回错误
 */
func trafficIDParam(c *gin.Context, name string) (*int64, error) {
	raw := strings.TrimSpace(c.Query(name))
	if raw == "" {
		return nil, nil
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return nil, fmt.Errorf("invalid %s", name)
	}
	return &id, nil
}

/**
 * @brief 读取可选的枚举维度参数。
 * @param c 请求上下文
 * @param name 参数名
 * @return 参数值，未传或为 all 时为空
 */
func trafficDimParam(c *gin.Context, name string) string {
	value := strings.ToLower(strings.TrimSpace(c.Query(name)))
	if value == "all" {
		return ""
	}
	return value
}

/**
 * @brief 取令牌用户被强制限定的令牌。
 * @param c 已认证的请求
 * @return 令牌 ID；管理员返回 nil
 */
func trafficTokenScope(c *gin.Context) *int64 {
	var scope model.LogFilter
	ApplyWebIdentityScope(c, &scope)
	return scope.AuthTokenID
}

/**
 * @brief 解析流量查询的时段与维度筛选，并按登录身份收敛。
 * @param c 已认证的请求
 * @param window 生效时段
 * @return 筛选条件
 * @return 参数非法或越权时为 false
 * @note 返回 false 时已写入错误响应。令牌用户的 auth_token_id、隐藏渠道时的 channel_id 不被读取。
 */
func parseTrafficFilter(c *gin.Context, window trafficWindow) (model.TrafficFilter, bool) {
	filter := model.TrafficFilter{
		Since:       window.since,
		Until:       window.until,
		AuthTokenID: trafficTokenScope(c),
		Protocol:    trafficDimParam(c, "protocol"),
		Source:      trafficDimParam(c, "source"),
	}
	hidden := hideTokenChannels(c)
	var err error
	if !hidden {
		if filter.ChannelID, err = trafficIDParam(c, "channel_id"); err != nil {
			RespondError(c, http.StatusBadRequest, err)
			return filter, false
		}
	}
	if filter.AuthTokenID == nil {
		if filter.AuthTokenID, err = trafficIDParam(c, "auth_token_id"); err != nil {
			RespondError(c, http.StatusBadRequest, err)
			return filter, false
		}
	}
	name := strings.TrimSpace(c.Query("model"))
	switch c.Query("model_view") {
	case "", "request":
		filter.RequestModel = name
	case "forward":
		if hidden {
			respondTrafficChannelsHidden(c)
			return filter, false
		}
		filter.ForwardModel = name
	default:
		RespondErrorMsg(c, http.StatusBadRequest, "invalid model_view")
		return filter, false
	}
	return filter, true
}

/**
 * @brief 拒绝隐藏渠道的令牌用户访问渠道与转发模型信息。
 * @param c 请求上下文
 */
func respondTrafficChannelsHidden(c *gin.Context) {
	RespondErrorMsg(c, http.StatusForbidden, "渠道信息已隐藏")
}

/**
 * @brief 确定趋势粒度。
 * @param c 请求上下文
 * @param window 生效时段
 * @return 实际使用的粒度
 * @return 请求了小时但时段只能按天时为 true
 * @return 粒度参数非法时返回错误
 */
func trafficGranularity(c *gin.Context, window trafficWindow) (model.TrafficGranularity, bool, error) {
	requested := model.TrafficGranularity(c.Query("granularity"))
	switch requested {
	case "":
		if window.dayOnly || window.until.Sub(window.since) > trafficHourlyDefaultSpan {
			return model.TrafficGranularityDay, false, nil
		}
		return model.TrafficGranularityHour, false, nil
	case model.TrafficGranularityHour:
		if window.dayOnly {
			return model.TrafficGranularityDay, true, nil
		}
	case model.TrafficGranularityDay:
	default:
		return "", false, errors.New("invalid granularity")
	}
	return requested, false, nil
}

/**
 * @brief 时段峰值；仅单一统计范围的筛选才有预聚合峰值。
 */
type trafficPeakResult struct {
	Available bool  `json:"available"` ///< 当前筛选组合是否有峰值。
	In        int64 `json:"in"`        ///< 接收峰值，字节每秒。
	Out       int64 `json:"out"`       ///< 发送峰值，字节每秒。
}

/**
 * @brief 判断筛选条件是否恰为一个预聚合峰值范围。
 * @param filter 已按身份收敛的筛选条件，令牌用户的强制令牌计为一个条件
 * @return 对应的统计范围
 * @return 条件多于一个，或按协议、来源筛选时为 false
 */
func trafficPeakScope(filter model.TrafficFilter) (model.TrafficScope, bool) {
	var scopes []model.TrafficScope
	add := func(kind model.TrafficScopeKind, id string) {
		scopes = append(scopes, model.TrafficScope{Kind: kind, ID: id})
	}
	if filter.ChannelID != nil {
		add(model.TrafficScopeChannel, strconv.FormatInt(*filter.ChannelID, 10))
	}
	if filter.AuthTokenID != nil {
		add(model.TrafficScopeToken, strconv.FormatInt(*filter.AuthTokenID, 10))
	}
	if filter.RequestModel != "" {
		add(model.TrafficScopeRequestModel, filter.RequestModel)
	}
	if filter.ForwardModel != "" {
		add(model.TrafficScopeForwardModel, filter.ForwardModel)
	}
	if filter.Protocol != "" || filter.Source != "" || len(scopes) > 1 {
		return model.TrafficScope{}, false
	}
	if len(scopes) == 0 {
		return model.TrafficScope{Kind: model.TrafficScopeGlobal}, true
	}
	return scopes[0], true
}

/**
 * @brief 历史趋势接口的响应。
 */
type trafficHistory struct {
	Since         int64                      `json:"since"`                   ///< 生效查询起点，Unix 秒。
	Until         int64                      `json:"until"`                   ///< 生效查询终点，Unix 秒。
	Granularity   model.TrafficGranularity   `json:"granularity"`             ///< Series 实际使用的粒度。
	Granularities []model.TrafficGranularity `json:"granularities"`           ///< 本时段可用的粒度。
	Downgraded    bool                       `json:"downgraded"`              ///< 请求了小时粒度但已降为按天。
	StartedAt     int64                      `json:"collection_started_at"`   ///< 流量采集起点，Unix 秒。
	CoveredSince  int64                      `json:"covered_since,omitempty"` ///< 时段内有采集的起点，整段早于采集起点时省略。
	CoveredUntil  int64                      `json:"covered_until,omitempty"` ///< 时段内有采集的终点，与 CoveredSince 同时省略。
	Totals        model.TrafficBytes         `json:"totals"`                  ///< 四个方向合计。
	Series        []model.TrafficSeriesPoint `json:"series"`                  ///< 覆盖时段内的全部时间桶。
	Peak          trafficPeakResult          `json:"peak"`                    ///< 时段峰值。
}

/**
 * @brief 按服务器本地时区取某一时刻所在小时的起点。
 * @param t 时刻
 * @return 本地整点
 * @details 与存储层的小时分桶一致：按偏移回退，夏令时回拨的两个同名小时保持独立。
 */
func trafficHourStart(t time.Time) time.Time {
	at := time.Unix(t.Unix()-t.Unix()%900, 0)
	return at.Add(-time.Duration(at.Minute()) * time.Minute)
}

/**
 * @brief 为覆盖时段内没有流量的时间桶补零。
 * @param points 存储层返回的非空时间桶
 * @param from 覆盖起点（含）
 * @param to 覆盖终点（不含）
 * @param granularity 时间粒度
 * @return 按时间升序的时间桶，零值表示已采集但无流量
 */
func fillTrafficSeries(points []model.TrafficSeriesPoint, from, to time.Time, granularity model.TrafficGranularity) []model.TrafficSeriesPoint {
	buckets := make(map[int64]model.TrafficBytes, len(points))
	if granularity == model.TrafficGranularityDay {
		year, month, day := from.Date()
		for i := 0; ; i++ {
			at := time.Date(year, month, day+i, 0, 0, 0, 0, from.Location())
			if !at.Before(to) {
				break
			}
			buckets[at.Unix()] = model.TrafficBytes{}
		}
	} else {
		for quarter := from.Unix() - from.Unix()%900; quarter < to.Unix(); quarter += 900 {
			buckets[trafficHourStart(time.Unix(quarter, 0)).Unix()] = model.TrafficBytes{}
		}
	}
	for _, point := range points {
		buckets[point.At] = point.Bytes
	}
	series := make([]model.TrafficSeriesPoint, 0, len(buckets))
	for _, at := range slices.Sorted(maps.Keys(buckets)) {
		series = append(series, model.TrafficSeriesPoint{At: at, Bytes: buckets[at]})
	}
	return series
}

/**
 * @brief 让空集合序列化为 [] 而非 null。
 * @tparam T 元素类型
 * @param values 存储层返回的切片
 * @return values，为 nil 时返回空切片
 */
func nonNilSlice[T any](values []T) []T {
	if values == nil {
		return []T{}
	}
	return values
}

/**
 * @brief 记录流量查询的内部错误，只向调用方返回固定文案。
 * @param c 请求上下文
 * @param err 存储层错误
 * @details 数据库错误可能带连接地址，不能返回给令牌用户。
 */
func respondTrafficError(c *gin.Context, err error) {
	log.Printf("[ERROR] 流量查询失败: %v", err)
	RespondErrorMsg(c, http.StatusInternalServerError, "流量查询失败")
}

/**
 * @brief 返回流量合计与趋势。
 * @param c 已认证的请求
 */
func (s *Server) HandleTrafficHistory(c *gin.Context) {
	ctx := c.Request.Context()
	now := time.Now()
	window := trafficQueryWindow(c, now)
	filter, ok := parseTrafficFilter(c, window)
	if !ok {
		return
	}
	granularity, downgraded, err := trafficGranularity(c, window)
	if err != nil {
		RespondError(c, http.StatusBadRequest, err)
		return
	}
	started, err := s.store.EnsureTrafficCollectionStart(ctx, now)
	if err != nil {
		respondTrafficError(c, err)
		return
	}
	result := trafficHistory{
		Since: window.since.Unix(), Until: window.until.Unix(), StartedAt: started.Unix(),
		Granularity: granularity, Downgraded: downgraded,
		Granularities: []model.TrafficGranularity{model.TrafficGranularityHour, model.TrafficGranularityDay},
	}
	if window.dayOnly {
		result.Granularities = result.Granularities[1:]
	}
	if result.Totals, err = s.store.TrafficTotals(ctx, filter); err != nil {
		respondTrafficError(c, err)
		return
	}
	if scope, ok := trafficPeakScope(filter); ok {
		peak, err := s.store.TrafficPeak(ctx, scope, window.since, window.until)
		if err != nil {
			respondTrafficError(c, err)
			return
		}
		result.Peak = trafficPeakResult{Available: true, In: peak.In, Out: peak.Out}
	}
	points, err := s.store.TrafficSeries(ctx, filter, granularity)
	if err != nil {
		respondTrafficError(c, err)
		return
	}
	from := window.since
	if started.After(from) {
		from = started
	}
	to := window.until
	if now.Before(to) {
		to = now
	}
	result.Series = []model.TrafficSeriesPoint{}
	if from.Before(to) {
		result.CoveredSince, result.CoveredUntil = from.Unix(), to.Unix()
		result.Series = fillTrafficSeries(points, from, to, granularity)
	}
	RespondJSON(c, http.StatusOK, result)
}

/**
 * @brief 排行接口的响应。
 */
type trafficRanking struct {
	GroupBy     model.TrafficGroupBy   `json:"group_by"`    ///< 分组维度。
	Since       int64                  `json:"since"`       ///< 生效查询起点，Unix 秒。
	Until       int64                  `json:"until"`       ///< 生效查询终点，Unix 秒。
	Totals      model.TrafficBytes     `json:"totals"`      ///< 筛选范围四个方向合计，含无法归组的流量。
	Denominator model.TrafficBytes     `json:"denominator"` ///< 占比分母；渠道与转发模型排行只含上游侧。
	Rows        []model.TrafficRankRow `json:"rows"`        ///< 按总字节降序。
}

/**
 * @brief 返回按单一维度分组的流量排行。
 * @param c 已认证的请求
 */
func (s *Server) HandleTrafficRanking(c *gin.Context) {
	groupBy := model.TrafficGroupBy(c.Query("group_by"))
	upstreamOnly := false
	switch groupBy {
	case model.TrafficGroupChannel, model.TrafficGroupForwardModel:
		if hideTokenChannels(c) {
			respondTrafficChannelsHidden(c)
			return
		}
		upstreamOnly = true
	case model.TrafficGroupToken:
		if isAPITokenWebRequest(c) {
			RespondErrorMsg(c, http.StatusForbidden, "管理员权限不足")
			return
		}
	case model.TrafficGroupRequestModel, model.TrafficGroupProtocol:
	default:
		RespondErrorMsg(c, http.StatusBadRequest, "invalid group_by")
		return
	}
	window := trafficQueryWindow(c, time.Now())
	filter, ok := parseTrafficFilter(c, window)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	totals, err := s.store.TrafficTotals(ctx, filter)
	if err != nil {
		respondTrafficError(c, err)
		return
	}
	rows, err := s.store.TrafficRank(ctx, filter, groupBy)
	if err != nil {
		respondTrafficError(c, err)
		return
	}
	result := trafficRanking{
		GroupBy: groupBy, Since: window.since.Unix(), Until: window.until.Unix(),
		Totals: totals, Denominator: totals, Rows: nonNilSlice(rows),
	}
	if upstreamOnly {
		result.Denominator.ClientIn, result.Denominator.ClientOut = 0, 0
	}
	RespondJSON(c, http.StatusOK, result)
}

/**
 * @brief 返回时段内出现过的筛选项。
 * @param c 已认证的请求
 * @details 只按时段与登录身份收敛，不随其他筛选联动。
 */
func (s *Server) HandleTrafficFilterOptions(c *gin.Context) {
	window := trafficQueryWindow(c, time.Now())
	filter := model.TrafficFilter{Since: window.since, Until: window.until, AuthTokenID: trafficTokenScope(c)}
	options, err := s.store.TrafficFilterOptions(c.Request.Context(), filter)
	if err != nil {
		respondTrafficError(c, err)
		return
	}
	if filter.AuthTokenID != nil {
		options.Tokens = nil
	}
	if hideTokenChannels(c) {
		options.Channels, options.ForwardModels = nil, nil
	}
	options.Channels, options.Tokens = nonNilSlice(options.Channels), nonNilSlice(options.Tokens)
	options.RequestModels, options.ForwardModels = nonNilSlice(options.RequestModels), nonNilSlice(options.ForwardModels)
	options.Protocols, options.Sources = nonNilSlice(options.Protocols), nonNilSlice(options.Sources)
	RespondJSON(c, http.StatusOK, options)
}

/**
 * @brief 实时接口的响应。
 */
type trafficRealtime struct {
	StartedAt  int64               `json:"collection_started_at"` ///< 流量采集起点，Unix 秒。
	CurveSince int64               `json:"curve_since"`           ///< Curve 首个元素对应的 Unix 秒。
	Curve      []model.TrafficPeak `json:"curve"`                 ///< 最近 300 个完整秒的逐秒双向字节数。
	Rate       model.TrafficPeak   `json:"rate"`                  ///< 上一个完整秒的速率，字节每秒。
	TodayPeak  model.TrafficPeak   `json:"today_peak"`            ///< 今日秒级峰值，字节每秒。
	Today      model.TrafficBytes  `json:"today"`                 ///< 今日已写库的四方向合计。
}

/**
 * @brief 返回实时曲线与今日概况；管理员为全局，令牌用户为本令牌。
 * @param c 已认证的请求
 */
func (s *Server) HandleTrafficRealtime(c *gin.Context) {
	ctx := c.Request.Context()
	now := time.Now()
	filter := model.TrafficFilter{Since: beginningOfDay(now), Until: now, AuthTokenID: trafficTokenScope(c)}
	var snapshotID int64 // 0 表示全局
	if filter.AuthTokenID != nil {
		snapshotID = *filter.AuthTokenID
	}
	started, err := s.store.EnsureTrafficCollectionStart(ctx, now)
	if err != nil {
		respondTrafficError(c, err)
		return
	}
	totals, err := s.store.TrafficTotals(ctx, filter)
	if err != nil {
		respondTrafficError(c, err)
		return
	}
	scope, _ := trafficPeakScope(filter)
	stored, err := s.store.TrafficPeak(ctx, scope, filter.Since, filter.Until)
	if err != nil {
		respondTrafficError(c, err)
		return
	}
	live := s.traffic.Snapshot(snapshotID)
	RespondJSON(c, http.StatusOK, trafficRealtime{
		StartedAt: started.Unix(), CurveSince: live.Since, Curve: live.Curve, Rate: live.Rate, Today: totals,
		TodayPeak: model.TrafficPeak{In: max(stored.In, live.TodayPeak.In), Out: max(stored.Out, live.TodayPeak.Out)},
	})
}
