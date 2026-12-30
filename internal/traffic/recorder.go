// Package traffic 在内存中记录代理流量，提供请求与上游尝试两级计量句柄。
package traffic

import (
	"sync"
	"time"

	"ccLoad/internal/model"
)

/**
 * @brief 实时曲线覆盖的秒数。
 */
const curveSeconds = 300

/**
 * @brief 待写流量增量的键。
 */
type pointKey struct {
	minuteAt int64             ///< 分钟起点，Unix 秒。
	dims     model.TrafficDims ///< 归属维度。
}

/**
 * @brief 待写秒级峰值的键。
 */
type peakKey struct {
	minuteAt int64              ///< 分钟起点，Unix 秒。
	scope    model.TrafficScope ///< 峰值统计范围。
}

/**
 * @brief 实体显示名称的键。
 */
type entityKey struct {
	kind model.TrafficScopeKind ///< 渠道或令牌。
	id   int64                  ///< 实体稳定 ID。
}

/**
 * @brief 流量的内存记账器，保存待写库的增量、峰值与名称，以及实时曲线所需的逐秒合计。
 * @details 峰值先合计同一秒、同一方向的字节数再取最大。逐秒合计在取走批次后仍保留，
 *          因此跨批次到达同一秒的字节给出的峰值仍是该秒的完整合计，写库时取最大即可。
 */
type Recorder struct {
	mu      sync.Mutex                                         ///< 保护以下各 map 与所属句柄的可变字段。
	now     func() time.Time                                   ///< 时钟。
	seconds map[int64]map[model.TrafficScope]model.TrafficPeak ///< 按 Unix 秒保存各范围的双向合计。
	points  map[pointKey]model.TrafficBytes                    ///< 尚未取走的分钟增量。
	peaks   map[peakKey]model.TrafficPeak                      ///< 尚未取走的分钟峰值。
	names   map[entityKey]string                               ///< 尚未取走的实体名称。
	waiting map[*Request]struct{}                              ///< 有暂存字节、请求模型未定的句柄。
}

/**
 * @brief 创建记账器。
 * @param now 时钟，返回值的时区决定“今日”的边界，生产环境传 time.Now。
 * @return 记账器。
 */
func NewRecorder(now func() time.Time) *Recorder {
	return &Recorder{
		now:     now,
		seconds: make(map[int64]map[model.TrafficScope]model.TrafficPeak),
		points:  make(map[pointKey]model.TrafficBytes),
		peaks:   make(map[peakKey]model.TrafficPeak),
		names:   make(map[entityKey]string),
		waiting: make(map[*Request]struct{}),
	}
}

/**
 * @brief 取出全部待写数据并清空待写部分，同时回收不会再被用到的逐秒合计。
 * @return 待写批次，没有数据时各切片为空。
 * @note 并发安全。写库失败时须用 Restore 放回。逐秒合计只在此回收，须周期性调用。
 */
func (r *Recorder) Take() model.TrafficBatch {
	r.mu.Lock()
	defer r.mu.Unlock()

	var batch model.TrafficBatch
	for key, bytes := range r.points {
		batch.Points = append(batch.Points, model.TrafficPoint{MinuteAt: key.minuteAt, Dims: key.dims, Bytes: bytes})
	}
	for key, peak := range r.peaks {
		batch.Peaks = append(batch.Peaks, model.TrafficPeakPoint{MinuteAt: key.minuteAt, Scope: key.scope, Peak: peak})
	}
	for key, name := range r.names {
		batch.Names = append(batch.Names, model.TrafficEntityName{Kind: key.kind, ID: key.id, Name: name})
	}
	clear(r.points)
	clear(r.peaks)
	clear(r.names)
	r.expireSeconds()
	return batch
}

/**
 * @brief 放回写库失败的批次：增量累加、峰值取最大、名称不覆盖之后记录的更新值。
 * @param batch 由 Take 取出且未写入的批次。
 * @note 并发安全。
 */
func (r *Recorder) Restore(batch model.TrafficBatch) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, p := range batch.Points {
		key := pointKey{minuteAt: p.MinuteAt, dims: p.Dims}
		r.points[key] = r.points[key].Plus(p.Bytes)
	}
	for _, p := range batch.Peaks {
		key := peakKey{minuteAt: p.MinuteAt, scope: p.Scope}
		r.peaks[key] = maxPeak(r.peaks[key], p.Peak)
	}
	for _, n := range batch.Names {
		key := entityKey{n.Kind, n.ID}
		if _, newer := r.names[key]; !newer {
			r.names[key] = n.Name
		}
	}
}

/**
 * @brief 全局或单个令牌的实时流量，单位为字节每秒。
 */
type Snapshot struct {
	Since     int64               ///< Curve 首个元素对应的 Unix 秒。
	Curve     []model.TrafficPeak ///< 截至上一个完整秒的最近 300 秒，逐秒双向字节数。
	Rate      model.TrafficPeak   ///< 上一个完整秒的速率。
	TodayPeak model.TrafficPeak   ///< 内存中已知的今日峰值，须与库内日峰值取最大。
}

/**
 * @brief 读取实时流量。
 * @param authTokenID 令牌稳定 ID，0 表示全局。
 * @return 实时快照，无流量的秒为零值。
 * @note 并发安全。TodayPeak 覆盖尚未写库的分钟与仍保留的秒。
 */
func (r *Recorder) Snapshot(authTokenID int64) Snapshot {
	scope := model.TrafficScope{Kind: model.TrafficScopeGlobal}
	if authTokenID != 0 {
		scope = entityScope(model.TrafficScopeToken, authTokenID)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	snapshot := Snapshot{Since: now.Unix() - curveSeconds, Curve: make([]model.TrafficPeak, curveSeconds)}
	for i := range snapshot.Curve {
		snapshot.Curve[i] = r.seconds[snapshot.Since+int64(i)][scope]
	}
	snapshot.Rate = snapshot.Curve[curveSeconds-1]

	year, month, day := now.Date()
	today := time.Date(year, month, day, 0, 0, 0, 0, now.Location()).Unix()
	for key, peak := range r.peaks {
		if key.scope == scope && key.minuteAt >= today {
			snapshot.TodayPeak = maxPeak(snapshot.TodayPeak, peak)
		}
	}
	// 批次取走到写库完成之间，峰值两边都查不到，由逐秒合计补上。
	for second, bucket := range r.seconds {
		if second >= today {
			snapshot.TodayPeak = maxPeak(snapshot.TodayPeak, bucket[scope])
		}
	}
	return snapshot
}

/**
 * @brief 删除早于实时曲线、且不会再被请求模型补记用到的逐秒合计。
 * @note 调用方须持有 r.mu。
 */
func (r *Recorder) expireSeconds() {
	keep := r.now().Unix() - curveSeconds
	for req := range r.waiting {
		keep = min(keep, req.pendingSince)
	}
	for second := range r.seconds {
		if second < keep {
			delete(r.seconds, second)
		}
	}
}

/**
 * @brief 把字节计入某一秒的某个范围，并更新该分钟的待写峰值。
 * @param second Unix 秒。
 * @param scope 统计范围。
 * @param bytes 字节增量。
 * @note 调用方须持有 r.mu。
 */
func (r *Recorder) addSecond(second int64, scope model.TrafficScope, bytes model.TrafficBytes) {
	bucket := r.seconds[second]
	if bucket == nil {
		bucket = make(map[model.TrafficScope]model.TrafficPeak)
		r.seconds[second] = bucket
	}
	total := bucket[scope]
	total.In += bytes.In()
	total.Out += bytes.Out()
	bucket[scope] = total

	key := peakKey{minuteAt: second - second%60, scope: scope}
	r.peaks[key] = maxPeak(r.peaks[key], total)
}

/**
 * @brief 按方向取两个峰值的较大者。
 * @param a 峰值。
 * @param b 峰值。
 * @return 各方向独立取最大后的峰值。
 */
func maxPeak(a, b model.TrafficPeak) model.TrafficPeak {
	return model.TrafficPeak{In: max(a.In, b.In), Out: max(a.Out, b.Out)}
}
