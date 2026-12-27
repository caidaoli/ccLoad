package util

import (
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

/**
 * @brief 同一 IP 前五次允许登录，第六次锁定，锁定期内重试不延长倒计时。
 * @param t 测试上下文
 */
func TestAllowAttempt_Lockout(t *testing.T) {
	limiter := NewLoginRateLimiter()
	defer limiter.Stop()
	clock := &fakeClock{now: time.Unix(0, 0)}
	limiter.now = clock.Now
	const ip = "192.168.1.3"

	for i := 1; i <= 5; i++ {
		if !limiter.AllowAttempt(ip) {
			t.Fatalf("第%d次尝试应该被允许", i)
		}
		if count := limiter.GetAttemptCount(ip); count != i {
			t.Fatalf("第%d次尝试后计数为%d", i, count)
		}
	}
	if limiter.AllowAttempt(ip) {
		t.Fatal("第6次尝试应该被拒绝")
	}
	if seconds := limiter.GetLockoutTime(ip); seconds != 900 {
		t.Fatalf("应锁定900秒，实际%d秒", seconds)
	}

	clock.Advance(time.Minute)
	if limiter.AllowAttempt(ip) {
		t.Fatal("锁定期间应该拒绝登录")
	}
	if seconds := limiter.GetLockoutTime(ip); seconds != 840 {
		t.Fatalf("锁定应剩余840秒，实际%d秒", seconds)
	}

	clock.Advance(14 * time.Minute)
	if seconds := limiter.GetLockoutTime(ip); seconds != 0 {
		t.Fatalf("锁定应已到期，实际剩余%d秒", seconds)
	}
	if limiter.AllowAttempt(ip) {
		t.Fatal("计数尚未重置，应再次锁定")
	}
	if seconds := limiter.GetLockoutTime(ip); seconds != 900 {
		t.Fatalf("应重新锁定900秒，实际%d秒", seconds)
	}
}

/**
 * @brief 并发尝试只能占用剩余容量，归还预留后保留已计入的失败。
 * @param t 测试上下文
 */
func TestReserveAttempt_PendingDoesNotLock(t *testing.T) {
	limiter := NewLoginRateLimiter()
	defer limiter.Stop()
	const ip = "192.168.1.4"
	for range 4 {
		limiter.AllowAttempt(ip)
	}

	const concurrency = 10
	results := make(chan func(bool), concurrency)
	for range concurrency {
		go func() {
			results <- limiter.ReserveAttempt(ip)
		}()
	}
	var reserved []func(bool)
	for range concurrency {
		if finish := <-results; finish != nil {
			reserved = append(reserved, finish)
		}
	}
	if len(reserved) != 1 {
		t.Fatalf("reserved %d attempts with one slot left", len(reserved))
	}
	if seconds := limiter.GetLockoutTime(ip); seconds != 0 {
		t.Fatalf("pending attempt triggered a %d-second lockout", seconds)
	}

	reserved[0](false)
	if count := limiter.GetAttemptCount(ip); count != 4 {
		t.Fatalf("got %d failures after releasing a reservation, want 4", count)
	}
	finish := limiter.ReserveAttempt(ip)
	if finish == nil {
		t.Fatal("released slot should be available")
	}
	finish(true)
	if limiter.ReserveAttempt(ip) != nil || limiter.GetLockoutTime(ip) == 0 {
		t.Fatal("five completed failures should trigger lockout on the next attempt")
	}
}

/**
 * @brief 成功登录和清理后，已开始验证的请求仍可计入后续失败。
 * @param t 测试上下文
 */
func TestReserveAttempt_InFlightAfterSuccess(t *testing.T) {
	limiter := NewLoginRateLimiter()
	defer limiter.Stop()
	const ip = "192.168.1.5"
	limiter.AllowAttempt(ip)
	finish := limiter.ReserveAttempt(ip)
	if finish == nil {
		t.Fatal("expected a reservation")
	}

	limiter.RecordSuccess(ip)
	limiter.cleanup()
	if count := limiter.GetAttemptCount(ip); count != 0 {
		t.Fatalf("got %d failures after success, want 0", count)
	}
	finish(true)
	if count := limiter.GetAttemptCount(ip); count != 1 {
		t.Fatalf("got %d failures after an in-flight attempt failed, want 1", count)
	}
}

/**
 * @brief 成功登录会清除尝试次数和锁定时间，并允许再次尝试。
 * @param t 测试上下文
 */
func TestRecordSuccess(t *testing.T) {
	for _, tc := range []struct {
		name     string
		attempts int
		locked   bool
	}{
		{"before lockout", 3, false},
		{"after lockout", 6, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limiter := NewLoginRateLimiter()
			defer limiter.Stop()
			const ip = "192.168.1.6"
			for range tc.attempts {
				limiter.AllowAttempt(ip)
			}
			if count := limiter.GetAttemptCount(ip); count != tc.attempts {
				t.Fatalf("登录尝试次数为%d，期望%d", count, tc.attempts)
			}
			if locked := limiter.GetLockoutTime(ip) > 0; locked != tc.locked {
				t.Fatalf("是否锁定为%v，期望%v", locked, tc.locked)
			}

			limiter.RecordSuccess(ip)

			if count := limiter.GetAttemptCount(ip); count != 0 {
				t.Errorf("成功登录后计数应重置为0，实际%d", count)
			}
			if lockoutTime := limiter.GetLockoutTime(ip); lockoutTime != 0 {
				t.Errorf("成功登录后锁定应解除，实际剩余%d秒", lockoutTime)
			}
			if !limiter.AllowAttempt(ip) {
				t.Error("成功登录后应该允许新的尝试")
			}
		})
	}
}

// TestConcurrentAccess 测试并发访问
func TestConcurrentAccess(t *testing.T) {
	limiter := NewLoginRateLimiter()
	defer limiter.Stop()

	var wg sync.WaitGroup
	concurrency := 10
	attemptsPerGoroutine := 5

	// 并发执行多个尝试
	for range concurrency {
		wg.Add(1)
		ip := "192.168.1.20" // 同一个IP
		go func() {
			defer wg.Done()
			for range attemptsPerGoroutine {
				limiter.AllowAttempt(ip)
				limiter.GetAttemptCount(ip)
				limiter.GetLockoutTime(ip)
			}
		}()
	}

	wg.Wait()

	if count := limiter.GetAttemptCount("192.168.1.20"); count != 6 {
		t.Fatalf("第6次尝试锁定后，计数应保持为6，实际%d", count)
	}
}

// TestCleanup 测试清理过期记录
func TestCleanup(t *testing.T) {
	limiter := NewLoginRateLimiter()
	defer limiter.Stop()

	clock := &fakeClock{now: time.Unix(0, 0)}
	limiter.now = clock.Now

	// 修改重置间隔为短时间（用于测试）
	limiter.resetInterval = 100 * time.Millisecond

	ip := "192.168.1.40"
	limiter.AllowAttempt(ip)

	// 验证记录存在
	count := limiter.GetAttemptCount(ip)
	if count != 1 {
		t.Fatalf("尝试计数应为1，实际%d", count)
	}

	clock.Advance(150 * time.Millisecond)

	// 手动触发清理
	limiter.cleanup()

	// 验证记录已清除
	limiter.mu.RLock()
	_, exists := limiter.attempts[ip]
	limiter.mu.RUnlock()

	if exists {
		t.Error("过期记录应该被清除")
	}

	t.Logf("[INFO] 清理过期记录正确")
}

/**
 * @brief 重复停止限流器后，后台清理协程正常退出。
 * @param t 测试上下文
 */
func TestCleanupLoop_GracefulShutdown(t *testing.T) {
	limiter := NewLoginRateLimiter()
	limiter.Stop()
	limiter.Stop()

	select {
	case <-limiter.doneCh:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Stop 后 cleanupLoop 未在预期时间内退出")
	}
}

// TestResetInterval 测试重置间隔功能
func TestResetInterval(t *testing.T) {
	limiter := NewLoginRateLimiter()
	defer limiter.Stop()

	clock := &fakeClock{now: time.Unix(0, 0)}
	limiter.now = clock.Now

	// 修改重置间隔为短时间
	limiter.resetInterval = 100 * time.Millisecond

	ip := "192.168.1.50"

	// 尝试3次
	for i := 1; i <= 3; i++ {
		limiter.AllowAttempt(ip)
	}

	count := limiter.GetAttemptCount(ip)
	if count != 3 {
		t.Fatalf("3次尝试后计数应为3，实际%d", count)
	}

	clock.Advance(150 * time.Millisecond)

	// 再次尝试应该重置计数
	allowed := limiter.AllowAttempt(ip)
	if !allowed {
		t.Error("超过重置间隔后应该允许尝试")
	}

	count = limiter.GetAttemptCount(ip)
	if count != 1 {
		t.Errorf("重置后首次尝试计数应为1，实际%d", count)
	}

	t.Logf("[INFO] 重置间隔功能正确：超时后计数从3重置为1")
}

// TestMultipleIPs 测试多个IP独立限制
func TestMultipleIPs(t *testing.T) {
	limiter := NewLoginRateLimiter()
	defer limiter.Stop()

	ip1 := "192.168.1.70"
	ip2 := "192.168.1.71"

	// IP1尝试3次
	for i := 1; i <= 3; i++ {
		limiter.AllowAttempt(ip1)
	}

	// IP2尝试2次
	for i := 1; i <= 2; i++ {
		limiter.AllowAttempt(ip2)
	}

	// 验证计数独立
	count1 := limiter.GetAttemptCount(ip1)
	count2 := limiter.GetAttemptCount(ip2)

	if count1 != 3 {
		t.Errorf("IP1计数应为3，实际%d", count1)
	}
	if count2 != 2 {
		t.Errorf("IP2计数应为2，实际%d", count2)
	}

	// IP1触发锁定
	for i := 1; i <= 3; i++ {
		limiter.AllowAttempt(ip1)
	}

	allowed1 := limiter.AllowAttempt(ip1)
	allowed2 := limiter.AllowAttempt(ip2)

	if allowed1 {
		t.Error("IP1应该被锁定")
	}
	if !allowed2 {
		t.Error("IP2不应该被锁定")
	}

	t.Logf("[INFO] 多IP独立限制正确：IP1被锁定，IP2正常")
}
