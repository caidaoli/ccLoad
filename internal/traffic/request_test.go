package traffic

import (
	"slices"
	"strconv"
	"sync"
	"testing"

	"ccLoad/internal/model"
)

/**
 * @brief 结束请求并返回其唯一一条日志，收发流量均已补齐。
 * @param req 待结束的请求。
 * @return 已写出的日志。
 */
func finish(req *Request) *model.LogEntry {
	entry := &model.LogEntry{}
	req.Log(entry, func(*model.LogEntry) {})
	req.Done()
	return entry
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
 * @brief 断言已写出的日志及其流量，依次为接收、发送。
 * @param t 测试上下文。
 * @param want 每条日志的期望文本，未记录的方向为 "-"。
 */
func (s *logSink) expect(t *testing.T, want ...string) {
	t.Helper()
	got := make([]string, 0, len(s.entries))
	for _, e := range s.entries {
		text := e.Message
		for _, n := range []*int64{e.TrafficIn, e.TrafficOut} {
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
 * @brief 验证日志在下一次上游发送或下一条日志到来时即写出，客户端量只计入最后一条；
 *        实时收发量与此刻结束时最后一条日志的取值一致。
 * @param t 测试上下文。
 */
func TestRequestLogsReleaseAndShareClientBytes(t *testing.T) {
	req := &Request{}
	var sink logSink
	log := func(name string) { req.Log(&model.LogEntry{Message: name}, sink.write) }
	totals := func(wantIn, wantOut int64) {
		t.Helper()
		if in, out := req.Totals(); in != wantIn || out != wantOut {
			t.Fatalf("totals = %d in, %d out, want %d and %d", in, out, wantIn, wantOut)
		}
	}

	req.AddClientIn(10)
	first := req.Attempt()
	first.AddUpstreamOut(11)
	first.AddUpstreamOut(11)
	first.AddUpstreamIn(3)
	log("first")
	totals(13, 22)
	first.AddUpstreamIn(1) // 日志之后、下次发送之前到达的尾部
	sink.expect(t)

	second := req.Attempt()
	sink.expect(t, "first 4 22")
	second.AddUpstreamIn(5)
	totals(15, 0)
	log("second")
	log("summary")
	sink.expect(t, "first 4 22", "second 5 0")

	req.AddClientOut(7)
	totals(10, 7)
	req.Done()
	sink.expect(t, "first 4 22", "second 5 0", "summary 10 7")

	first.AddUpstreamIn(2) // 请求结束后后台排空
	log("late")
	sink.expect(t, "first 4 22", "second 5 0", "summary 10 7", "late 2 0")
}

/**
 * @brief 验证没有请求句柄时日志立即写出且不带流量。
 * @param t 测试上下文。
 */
func TestLogWithoutRequestIsWrittenImmediately(t *testing.T) {
	var sink logSink
	RequestFrom(t.Context()).Log(&model.LogEntry{Message: "plain"}, sink.write)
	sink.expect(t, "plain - -")
}

/**
 * @brief 验证写日志、上游发送与请求结束并发时，每条日志恰好写出一次且上游量不重不漏。
 * @param t 测试上下文。
 */
func TestConcurrentLogsAreWrittenOnce(t *testing.T) {
	const workers, logs = 8, 100
	req := &Request{}
	var sink logSink
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range logs {
				req.Attempt().AddUpstreamOut(1)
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
		upstreamOut += *entry.TrafficOut
	}
	if len(sink.entries) != workers*logs || len(seen) != workers*logs || upstreamOut != workers*logs {
		t.Fatalf("written %d logs (%d distinct) with %d upstream bytes, want %d each", len(sink.entries), len(seen), upstreamOut, workers*logs)
	}
}
