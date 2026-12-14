package sql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

var fastTransactionRetryPolicy = transactionRetryPolicy{
	maxRetries: 12,
	delay:      func(int) time.Duration { return 10 * time.Millisecond },
}

var instantTransactionRetryPolicy = transactionRetryPolicy{
	maxRetries: 12,
	delay:      func(int) time.Duration { return 0 },
}

/**
 * @brief 验证 SQLite 锁冲突重试受截止时间、次数上限和取消信号约束。
 * @param t 测试上下文
 */
func TestWithTransaction_ContextDeadline(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	t.Run("context 有 deadline 时应该提前退出", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		attemptCount := 0
		start := time.Now()

		// 模拟一个总是返回 BUSY 错误的事务
		err := withTransactionWithRetryPolicy(ctx, db, func(_ *sql.Tx) error {
			attemptCount++
			return errors.New("database is locked")
		}, fastTransactionRetryPolicy)

		elapsed := time.Since(start)

		// 验证：应该在 deadline 前退出（不是等到 12 次重试完）
		if err == nil {
			t.Fatal("期望失败，但成功了")
		}

		if elapsed > 200*time.Millisecond {
			t.Errorf("重试耗时过长: %v（应该在 deadline 前退出）", elapsed)
		}

		// 验证：应该有多次重试（至少 2-3 次）
		if attemptCount < 2 {
			t.Errorf("重试次数过少: %d（应该至少有几次重试）", attemptCount)
		}

		// 验证：不应该达到最大重试次数 12
		if attemptCount >= 12 {
			t.Errorf("重试次数过多: %d（应该在 deadline 前退出）", attemptCount)
		}

		t.Logf("context.Deadline 生效: 耗时 %v, 重试 %d 次后提前退出", elapsed, attemptCount)
	})

	t.Run("没有 deadline 时应该正常重试到最大次数", func(t *testing.T) {
		deadlock := errors.New("database is deadlocked")
		attemptCount := 0
		err := withTransactionWithRetryPolicy(context.Background(), db, func(_ *sql.Tx) error {
			attemptCount++
			return deadlock
		}, instantTransactionRetryPolicy)

		// 验证：应该重试到最大次数
		if attemptCount != 12 {
			t.Errorf("重试次数不符合预期: got %d, want 12", attemptCount)
		}

		if !errors.Is(err, deadlock) {
			t.Fatalf("重试耗尽后应保留死锁错误，实际为 %v", err)
		}
	})

	t.Run("context 取消时应该立即退出", func(t *testing.T) {
		// 创建可取消的 context
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		attemptCount := 0
		start := time.Now()

		firstAttempt := make(chan struct{})
		var closeOnce sync.Once
		closeFirstAttempt := func() { closeOnce.Do(func() { close(firstAttempt) }) }
		go func() {
			<-firstAttempt
			cancel()
		}()

		err := withTransactionWithRetryPolicy(ctx, db, func(_ *sql.Tx) error {
			attemptCount++
			if attemptCount == 1 {
				closeFirstAttempt()
			}
			return errors.New("database is locked")
		}, fastTransactionRetryPolicy)
		closeFirstAttempt()

		elapsed := time.Since(start)

		// 验证：应该快速退出（不是等到 12 次重试完）
		if elapsed > 500*time.Millisecond {
			t.Errorf("取消后耗时过长: %v", elapsed)
		}

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消事务应返回 context.Canceled，实际为 %v", err)
		}

		t.Logf("context 取消时立即退出: 耗时 %v, 重试 %d 次", elapsed, attemptCount)
	})
}

func TestWithTransaction_DefaultRetryPolicyUsesExponentialBackoff(t *testing.T) {
	for attempt, minDelay := range []time.Duration{
		12 * time.Millisecond,
		25 * time.Millisecond,
		50 * time.Millisecond,
	} {
		t.Run(fmt.Sprintf("attempt_%d", attempt), func(t *testing.T) {
			delay := defaultTransactionRetryPolicy.delay(attempt)
			if delay < minDelay {
				t.Fatalf("delay=%v, want >= %v", delay, minDelay)
			}
		})
	}
}
