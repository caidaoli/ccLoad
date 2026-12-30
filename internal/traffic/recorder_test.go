package traffic

import (
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"ccLoad/internal/model"
)

const mb = 1_000_000

/**
 * @brief 测试用的手动时钟。
 */
type fakeClock struct {
	at time.Time ///< 当前模拟时刻。
}

/**
 * @brief 返回当前的模拟时刻。
 * @return 模拟时刻。
 */
func (c *fakeClock) now() time.Time { return c.at }

/**
 * @brief 推进模拟时刻。
 * @param d 推进的时长。
 */
func (c *fakeClock) advance(d time.Duration) { c.at = c.at.Add(d) }

/**
 * @brief 创建使用手动时钟的记账器，时钟起点为本地时间某分钟整点。
 * @return 记账器。
 * @return 手动时钟。
 */
func newTestRecorder() (*Recorder, *fakeClock) {
	clock := &fakeClock{at: time.Date(2026, 12, 30, 10, 0, 0, 0, time.Local)}
	return NewRecorder(clock.now), clock
}

/**
 * @brief 取批次中某统计范围跨分钟的最大峰值。
 * @param batch 待检查的批次。
 * @param kind 范围类别。
 * @param id 范围标识。
 * @return 两个方向各自的最大值，范围不存在时为零值。
 */
func peakOf(batch model.TrafficBatch, kind model.TrafficScopeKind, id string) model.TrafficPeak {
	var peak model.TrafficPeak
	for _, p := range batch.Peaks {
		if p.Scope == (model.TrafficScope{Kind: kind, ID: id}) {
			peak = model.TrafficPeak{In: max(peak.In, p.Peak.In), Out: max(peak.Out, p.Peak.Out)}
		}
	}
	return peak
}

/**
 * @brief 汇总批次中满足条件的流量点。
 * @param batch 待检查的批次。
 * @param match 维度筛选条件。
 * @return 匹配流量点的字节合计。
 */
func sumOf(batch model.TrafficBatch, match func(model.TrafficDims) bool) model.TrafficBytes {
	var total model.TrafficBytes
	for _, p := range batch.Points {
		if match(p.Dims) {
			total = total.Plus(p.Bytes)
		}
	}
	return total
}

/**
 * @brief 匹配全部维度。
 * @return 恒为 true。
 */
func anyDims(model.TrafficDims) bool { return true }

/**
 * @brief 结束请求并汇总记账器中的全部字节。
 * @param rec 只含该请求流量的记账器。
 * @param req 待结束的请求。
 * @return 该请求四个方向的字节数。
 */
func finish(rec *Recorder, req *Request) model.TrafficBytes {
	req.Done()
	return sumOf(rec.Take(), anyDims)
}

/**
 * @brief 验证规格验收示例 1：一次上传、两个渠道各发送一次，客户端上传只计一次。
 * @param t 测试上下文。
 */
func TestRetriedRequestCountsClientUploadOnce(t *testing.T) {
	rec, clock := newTestRecorder()
	req := rec.NewRequest(RequestInfo{AuthTokenID: 7, TokenName: "team", Protocol: "anthropic", Source: model.LogSourceProxy})
	req.AddClientIn(mb)
	req.SetModel("claude")
	clock.advance(time.Second)
	req.Attempt(1, "alpha", "claude-a").AddUpstreamOut(mb)
	clock.advance(time.Second)
	req.Attempt(2, "beta", "claude-b").AddUpstreamOut(mb)
	req.Done()

	batch := rec.Take()
	if got := sumOf(batch, anyDims); got.In() != mb || got.Out() != 2*mb {
		t.Fatalf("global in=%d out=%d, want in=%d out=%d", got.In(), got.Out(), mb, 2*mb)
	}
	token := sumOf(batch, func(d model.TrafficDims) bool { return d.AuthTokenID == 7 })
	if total := token.In() + token.Out(); total != 3*mb {
		t.Fatalf("token total=%d, want %d", total, 3*mb)
	}
	for _, channel := range []int64{1, 2} {
		got := sumOf(batch, func(d model.TrafficDims) bool { return d.ChannelID == channel })
		if got != (model.TrafficBytes{UpstreamOut: mb}) {
			t.Fatalf("channel %d = %+v, want only 1MB upstream out", channel, got)
		}
	}
	for _, p := range batch.Points {
		want := model.TrafficDims{AuthTokenID: 7, RequestModel: "claude", Protocol: "anthropic", Source: model.LogSourceProxy}
		switch p.Dims.ChannelID {
		case 1:
			want.ChannelID, want.ForwardModel = 1, "claude-a"
		case 2:
			want.ChannelID, want.ForwardModel = 2, "claude-b"
		}
		if p.Dims != want || p.MinuteAt != clock.at.Truncate(time.Minute).Unix() {
			t.Fatalf("point = %+v, want dims %+v", p, want)
		}
	}
	wantNames := map[model.TrafficEntityName]bool{
		{Kind: model.TrafficScopeToken, ID: 7, Name: "team"}:    true,
		{Kind: model.TrafficScopeChannel, ID: 1, Name: "alpha"}: true,
		{Kind: model.TrafficScopeChannel, ID: 2, Name: "beta"}:  true,
	}
	if len(batch.Names) != len(wantNames) {
		t.Fatalf("names = %+v", batch.Names)
	}
	for _, name := range batch.Names {
		if !wantNames[name] {
			t.Fatalf("unexpected name %+v", name)
		}
	}
}

/**
 * @brief 验证规格验收示例 2：峰值按同一秒合计后取最大，不能由各渠道峰值相加。
 * @param t 测试上下文。
 */
func TestGlobalPeakSumsBytesOfTheSameSecond(t *testing.T) {
	for _, tc := range []struct {
		name string
		gap  time.Duration
		want int64
	}{
		{"different seconds", time.Second, mb},
		{"same second", 0, 2 * mb},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, clock := newTestRecorder()
			req := rec.NewRequest(RequestInfo{Source: model.LogSourceScheduledCheck})
			req.SetModel("m")
			req.Attempt(1, "alpha", "m").AddUpstreamOut(mb)
			clock.advance(tc.gap)
			req.Attempt(2, "beta", "m").AddUpstreamOut(mb)

			batch := rec.Take()
			if got := peakOf(batch, model.TrafficScopeGlobal, ""); got != (model.TrafficPeak{Out: tc.want}) {
				t.Fatalf("global peak = %+v, want out=%d", got, tc.want)
			}
			if got := peakOf(batch, model.TrafficScopeChannel, "1"); got.Out != mb {
				t.Fatalf("channel peak = %+v", got)
			}
			for _, kind := range []model.TrafficScopeKind{model.TrafficScopeRequestModel, model.TrafficScopeForwardModel} {
				if got := peakOf(batch, kind, "m"); got.Out != tc.want {
					t.Fatalf("%s peak = %+v, want out=%d", kind, got, tc.want)
				}
			}
			for _, p := range batch.Peaks {
				if p.Scope.Kind == model.TrafficScopeToken {
					t.Fatalf("token scope recorded without a token: %+v", p)
				}
			}
		})
	}
}

/**
 * @brief 验证长上传期间模型未定：实时曲线立即有数据，模型确定后按原来的秒补记，不堆到确定时刻。
 * @param t 测试上下文。
 */
func TestModelResolvedLateKeepsOriginalSeconds(t *testing.T) {
	rec, clock := newTestRecorder()
	start := clock.at
	other := rec.NewRequest(RequestInfo{AuthTokenID: 8})
	other.SetModel("m")
	other.AddClientIn(mb)

	req := rec.NewRequest(RequestInfo{AuthTokenID: 7})
	req.AddClientIn(mb) // 与 other 同一秒
	// 超过实时曲线长度的上传，期间批次照常取走。
	clock.advance(10 * time.Minute)
	req.AddClientIn(mb)
	early := rec.Take()
	if got := peakOf(early, model.TrafficScopeGlobal, "").In; got != 2*mb {
		t.Fatalf("global peak before model is known = %d, want %d", got, 2*mb)
	}
	if got := peakOf(early, model.TrafficScopeToken, "7").In; got != mb {
		t.Fatalf("token peak before model is known = %d, want %d", got, mb)
	}
	if got := sumOf(early, func(d model.TrafficDims) bool { return d.AuthTokenID == 7 }); got != (model.TrafficBytes{}) {
		t.Fatalf("points written before model is known: %+v", got)
	}

	clock.advance(time.Second)
	req.SetModel("m")
	batch := rec.Take()
	minutes := map[int64]int64{}
	for _, p := range batch.Points {
		if p.Dims.RequestModel != "m" {
			t.Fatalf("point without request model: %+v", p)
		}
		minutes[p.MinuteAt] += p.Bytes.ClientIn
	}
	if len(minutes) != 2 || minutes[start.Unix()] != mb || minutes[start.Add(10*time.Minute).Unix()] != mb {
		t.Fatalf("bytes per minute = %v", minutes)
	}
	// 首秒与 other 合计 2MB；之后的秒只有 1MB。
	for _, p := range batch.Peaks {
		if p.Scope != (model.TrafficScope{Kind: model.TrafficScopeRequestModel, ID: "m"}) {
			t.Fatalf("backfill rewrote a scope already recorded: %+v", p)
		}
		want := int64(mb)
		if p.MinuteAt == start.Unix() {
			want = 2 * mb
		}
		if p.Peak != (model.TrafficPeak{In: want}) {
			t.Fatalf("model peak at %d = %+v, want in=%d", p.MinuteAt, p.Peak, want)
		}
	}
}

/**
 * @brief 验证请求结束时模型仍未确定：按空模型写出，不产生请求模型范围。
 * @param t 测试上下文。
 */
func TestDoneWithoutModelRecordsEmptyModel(t *testing.T) {
	rec, _ := newTestRecorder()
	req := rec.NewRequest(RequestInfo{})
	req.AddClientIn(10)
	req.AddClientOut(20)
	req.Done()
	req.SetModel("late")
	req.AddClientOut(1)

	batch := rec.Take()
	if got := sumOf(batch, func(d model.TrafficDims) bool { return d == model.TrafficDims{} }); got != (model.TrafficBytes{ClientIn: 10, ClientOut: 21}) {
		t.Fatalf("points = %+v", batch.Points)
	}
	for _, p := range batch.Peaks {
		if p.Scope.Kind != model.TrafficScopeGlobal {
			t.Fatalf("unexpected scope %+v", p.Scope)
		}
	}
}

/**
 * @brief 验证写库失败放回后不丢不重；同一秒跨批次到达的字节给出完整的该秒峰值。
 * @param t 测试上下文。
 */
func TestRestoreAndSameSecondAcrossBatches(t *testing.T) {
	rec, clock := newTestRecorder()
	old := rec.NewRequest(RequestInfo{AuthTokenID: 7, TokenName: "old"})
	old.SetModel("m")
	old.AddClientIn(mb)
	failed := rec.Take()
	clock.advance(10 * time.Millisecond)
	renamed := rec.NewRequest(RequestInfo{AuthTokenID: 7, TokenName: "new"})
	renamed.SetModel("m")
	renamed.AddClientIn(mb)
	rec.Restore(failed)

	batch := rec.Take()
	if len(batch.Points) != 1 || batch.Points[0].Bytes != (model.TrafficBytes{ClientIn: 2 * mb}) {
		t.Fatalf("points = %+v", batch.Points)
	}
	if len(batch.Peaks) != 3 {
		t.Fatalf("peaks = %+v", batch.Peaks)
	}
	for _, p := range batch.Peaks {
		if p.Peak != (model.TrafficPeak{In: 2 * mb}) {
			t.Fatalf("peak = %+v", p)
		}
	}
	if len(batch.Names) != 1 || batch.Names[0].Name != "new" {
		t.Fatalf("names = %+v, want the newer name", batch.Names)
	}
	if again := rec.Take(); len(again.Points)+len(again.Peaks)+len(again.Names) != 0 {
		t.Fatalf("second take = %+v", again)
	}

	// 成功取走之后同一秒又有字节：峰值是该秒累计值，增量只含新字节。
	old.AddClientIn(mb)
	next := rec.Take()
	if got := sumOf(next, anyDims).ClientIn; got != mb {
		t.Fatalf("delta = %d, want %d", got, mb)
	}
	if got := peakOf(next, model.TrafficScopeGlobal, "").In; got != 3*mb {
		t.Fatalf("peak = %d, want %d", got, 3*mb)
	}
}

/**
 * @brief 按写出顺序收集日志及其流量的写出目标。
 */
type logSink struct {
	mu      sync.Mutex        ///< 保护 entries。
	entries []*model.LogEntry ///< 已写出的日志。
}

/**
 * @brief 接收一条写出的日志。
 * @param entry 已补齐流量的日志。
 */
func (s *logSink) write(entry *model.LogEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, entry)
}

/**
 * @brief 断言已写出的日志及其四向流量，依次为客户端入、客户端出、上游入、上游出。
 * @param t 测试上下文。
 * @param want 每条日志的期望文本，未记录的方向为 "-"。
 */
func (s *logSink) expect(t *testing.T, want ...string) {
	t.Helper()
	got := make([]string, 0, len(s.entries))
	for _, e := range s.entries {
		text := e.Message
		for _, n := range []*int64{e.ClientIn, e.ClientOut, e.UpstreamIn, e.UpstreamOut} {
			if n == nil {
				text += " -"
			} else {
				text += " " + strconv.FormatInt(*n, 10)
			}
		}
		got = append(got, text)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("written logs = %q, want %q", got, want)
	}
}

/**
 * @brief 验证日志在下一次上游发送或下一条日志到来时即写出，客户端量只写在最后一条。
 * @param t 测试上下文。
 */
func TestRequestLogsReleaseAndShareClientBytes(t *testing.T) {
	rec, _ := newTestRecorder()
	req := rec.NewRequest(RequestInfo{})
	var sink logSink
	log := func(name string) { req.Log(&model.LogEntry{Message: name}, sink.write) }

	req.AddClientIn(10)
	first := req.Attempt(1, "alpha", "m")
	first.AddUpstreamOut(11)
	first.AddUpstreamOut(11)
	first.AddUpstreamIn(3)
	log("first")
	first.AddUpstreamIn(1) // 日志之后、下次发送之前到达的尾部
	sink.expect(t)

	second := req.Attempt(2, "beta", "m")
	sink.expect(t, "first - - 4 22")
	second.AddUpstreamIn(5)
	log("second")
	log("summary")
	sink.expect(t, "first - - 4 22", "second - - 5 0")

	req.AddClientOut(7)
	req.Done()
	sink.expect(t, "first - - 4 22", "second - - 5 0", "summary 10 7 0 0")

	first.AddUpstreamIn(2) // 请求结束后后台排空
	log("late")
	sink.expect(t, "first - - 4 22", "second - - 5 0", "summary 10 7 0 0", "late - - 2 0")
}

/**
 * @brief 验证没有请求句柄时日志立即写出且不带流量。
 * @param t 测试上下文。
 */
func TestLogWithoutRequestIsWrittenImmediately(t *testing.T) {
	var sink logSink
	RequestFrom(t.Context()).Log(&model.LogEntry{Message: "plain"}, sink.write)
	sink.expect(t, "plain - - - -")
}

/**
 * @brief 验证写日志、上游发送与请求结束并发时，每条日志恰好写出一次且上游量不重不漏。
 * @param t 测试上下文。
 */
func TestConcurrentLogsAreWrittenOnce(t *testing.T) {
	rec, _ := newTestRecorder()
	const workers, logs = 8, 100
	req := rec.NewRequest(RequestInfo{})
	var sink logSink
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range logs {
				req.Attempt(1, "alpha", "m").AddUpstreamOut(1)
				req.Log(&model.LogEntry{}, sink.write)
			}
		})
	}
	wg.Go(req.Done)
	wg.Wait()

	var upstreamOut int64
	seen := make(map[*model.LogEntry]bool)
	for _, entry := range sink.entries {
		seen[entry] = true
		upstreamOut += *entry.UpstreamOut
	}
	if len(sink.entries) != workers*logs || len(seen) != workers*logs || upstreamOut != workers*logs {
		t.Fatalf("written %d logs (%d distinct) with %d upstream bytes, want %d each", len(sink.entries), len(seen), upstreamOut, workers*logs)
	}
}

/**
 * @brief 验证实时快照：最近 300 个完整秒的双向曲线、当前速率与未写库的今日峰值，可限定令牌。
 * @param t 测试上下文。
 */
func TestSnapshot(t *testing.T) {
	rec, clock := newTestRecorder()
	clock.at = time.Date(2026, 12, 29, 23, 59, 59, 0, time.Local)
	start := clock.at
	mine := rec.NewRequest(RequestInfo{AuthTokenID: 7})
	other := rec.NewRequest(RequestInfo{AuthTokenID: 8})
	other.AddClientIn(9 * mb) // 昨天
	clock.advance(time.Second)
	mine.AddClientIn(mb) // 今天 00:00:00
	other.Attempt(1, "alpha", "m").AddUpstreamOut(3 * mb)
	clock.advance(time.Second)
	mine.AddClientOut(2 * mb)
	clock.advance(time.Second)
	mine.AddClientOut(mb / 2) // 当前未满的一秒

	global := rec.Snapshot(0)
	if len(global.Curve) != 300 || global.Since != start.Unix()+3-300 {
		t.Fatalf("curve len=%d since=%d", len(global.Curve), global.Since)
	}
	tail := global.Curve[297:]
	want := []model.TrafficPeak{{In: 9 * mb}, {In: mb, Out: 3 * mb}, {Out: 2 * mb}}
	for i := range want {
		if tail[i] != want[i] {
			t.Fatalf("curve tail = %+v", tail)
		}
	}
	if global.Rate != want[2] {
		t.Fatalf("rate = %+v", global.Rate)
	}
	if global.TodayPeak != (model.TrafficPeak{In: mb, Out: 3 * mb}) {
		t.Fatalf("today peak = %+v", global.TodayPeak)
	}
	token := rec.Snapshot(7)
	if token.TodayPeak != (model.TrafficPeak{In: mb, Out: 2 * mb}) || token.Rate != (model.TrafficPeak{Out: 2 * mb}) {
		t.Fatalf("token snapshot peak=%+v rate=%+v", token.TodayPeak, token.Rate)
	}

	// 取走批次后曲线仍在；请求结束且超过 300 秒后过期。
	mine.Done()
	other.Done()
	rec.Take()
	if got := rec.Snapshot(0); got.Rate != want[2] || got.TodayPeak.Out != 3*mb {
		t.Fatalf("after take: rate=%+v peak=%+v", got.Rate, got.TodayPeak)
	}
	clock.advance(10 * time.Minute)
	rec.Take()
	expired := rec.Snapshot(0)
	for _, point := range expired.Curve {
		if point != (model.TrafficPeak{}) {
			t.Fatalf("expired seconds still visible: %+v", point)
		}
	}
	if expired.TodayPeak != (model.TrafficPeak{}) {
		t.Fatalf("written peak still pending: %+v", expired.TodayPeak)
	}
}

/**
 * @brief 验证并发记账、取批与快照不丢字节。
 * @param t 测试上下文。
 */
func TestConcurrentRecording(t *testing.T) {
	rec, _ := newTestRecorder()
	const workers, writes = 8, 200
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			req := rec.NewRequest(RequestInfo{AuthTokenID: 1, TokenName: "t"})
			attempt := req.Attempt(1, "alpha", "m")
			for i := range writes {
				req.AddClientIn(1)
				attempt.AddUpstreamOut(1)
				if i == writes/2 {
					req.SetModel("m")
					rec.Snapshot(1)
				}
			}
			req.Done()
		})
	}
	var total model.TrafficBytes
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		total = total.Plus(sumOf(rec.Take(), anyDims))
	}
	if total != (model.TrafficBytes{ClientIn: workers * writes, UpstreamOut: workers * writes}) {
		t.Fatalf("total = %+v", total)
	}
}
