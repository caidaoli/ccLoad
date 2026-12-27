package util

import (
	"log"
	"sync"
	"time"
)

// LoginRateLimiter 登录速率限制器（防暴力破解）
// 设计原则：
// - 基于IP地址限制：防止单个IP暴力破解
// - 指数退避：失败次数越多，锁定时间越长
// - 自动清理：1小时后重置计数器
// 支持优雅关闭
type LoginRateLimiter struct {
	attempts map[string]*attemptRecord // IP -> 尝试记录
	mu       sync.RWMutex

	// 配置参数
	maxAttempts     int           // 最大尝试次数（默认5次）
	lockoutDuration time.Duration // 锁定时长（默认15分钟）
	resetInterval   time.Duration // 计数重置间隔（默认1小时）
	now             func() time.Time

	// 优雅关闭机制
	stopCh   chan struct{} // 关闭信号
	doneCh   chan struct{} // cleanupLoop 退出信号（用于测试与验证）
	stopOnce sync.Once
}

/**
 * @brief 同一限流键已计费的尝试与等待验证结果的请求。
 */
type attemptRecord struct {
	count       int       ///< 失败预算已使用次数
	pending     int       ///< 仍在验证的请求数
	lastAttempt time.Time ///< 最近一次计入预算的时间
	lockUntil   time.Time ///< 锁定截止时间
}

// NewLoginRateLimiter 创建登录速率限制器
func NewLoginRateLimiter() *LoginRateLimiter {
	limiter := &LoginRateLimiter{
		attempts:        make(map[string]*attemptRecord),
		maxAttempts:     5,                // 最大5次尝试
		lockoutDuration: 15 * time.Minute, // 锁定15分钟
		resetInterval:   1 * time.Hour,    // 1小时后重置
		now:             time.Now,
		stopCh:          make(chan struct{}), // 初始化关闭信号
		doneCh:          make(chan struct{}), // 初始化退出信号
	}

	// 启动后台清理协程（每小时清理过期记录）
	// 支持优雅关闭
	go limiter.cleanupLoop()

	return limiter
}

/**
 * @brief 检查并计入一次尝试；调用方可在认证成功时重置预算。
 * @param ip 登录限流键
 * @return 允许尝试为真，预算用尽时为假
 * @note 并发安全。
 */
func (rl *LoginRateLimiter) AllowAttempt(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := rl.now()
	record := rl.admitAttempt(ip, now)
	if record == nil {
		return false
	}
	record.count++
	record.lastAttempt = now
	return true
}

/**
 * @brief 为正在验证的登录预留一次预算，按验证结果计入失败或归还。
 * @param ip 登录限流键
 * @return 完成回调，传入 true 计入失败，false 归还预留；预算用尽时返回 nil
 * @note 并发安全。每次预留成功后必须调用一次完成回调。
 */
func (rl *LoginRateLimiter) ReserveAttempt(ip string) func(failed bool) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	record := rl.admitAttempt(ip, rl.now())
	if record == nil {
		return nil
	}
	record.pending++
	return func(failed bool) {
		rl.mu.Lock()
		defer rl.mu.Unlock()

		record.pending--
		if failed {
			record.count++
			record.lastAttempt = rl.now()
		} else if record.pending == 0 && record.count == 0 {
			delete(rl.attempts, ip)
		}
	}
}

/**
 * @brief 检查失败预算和预留总数；只有已耗尽的失败预算触发持续锁定。
 * @param ip 登录限流键
 * @param now 用于比较锁定和计数过期的当前时间
 * @return 可用于记账的记录，当前不允许尝试时返回 nil
 * @note 调用者必须持有写锁。
 */
func (rl *LoginRateLimiter) admitAttempt(ip string, now time.Time) *attemptRecord {
	record := rl.attempts[ip]
	if record == nil {
		record = &attemptRecord{}
		rl.attempts[ip] = record
	}
	if now.Before(record.lockUntil) {
		return nil
	}
	if now.Sub(record.lastAttempt) > rl.resetInterval {
		record.count = 0
	}

	if record.count >= rl.maxAttempts {
		record.count++
		record.lastAttempt = now
		record.lockUntil = now.Add(rl.lockoutDuration)
		return nil
	}
	if record.count+record.pending >= rl.maxAttempts {
		return nil
	}

	return record
}

/**
 * @brief 成功登录后重置失败预算和锁定时间，继续限制已开始的验证。
 * @param ip 登录限流键
 * @note 并发安全。
 */
func (rl *LoginRateLimiter) RecordSuccess(ip string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if record := rl.attempts[ip]; record != nil && record.pending > 0 {
		*record = attemptRecord{pending: record.pending}
	} else {
		delete(rl.attempts, ip)
	}
}

// GetLockoutTime 获取锁定剩余时间（秒）
// 返回值：0=未锁定，>0=锁定剩余秒数
func (rl *LoginRateLimiter) GetLockoutTime(ip string) int {
	rl.mu.RLock()
	defer rl.mu.RUnlock()

	record, exists := rl.attempts[ip]
	if !exists {
		return 0
	}

	now := rl.now()
	if now.Before(record.lockUntil) {
		return int(record.lockUntil.Sub(now).Seconds())
	}

	return 0
}

// GetAttemptCount 获取当前尝试次数
func (rl *LoginRateLimiter) GetAttemptCount(ip string) int {
	rl.mu.RLock()
	defer rl.mu.RUnlock()

	record, exists := rl.attempts[ip]
	if !exists {
		return 0
	}

	// 检查是否已过期
	now := rl.now()
	if now.Sub(record.lastAttempt) > rl.resetInterval {
		return 0
	}

	return record.count
}

// cleanupLoop 定期清理过期记录（后台协程）
// 支持优雅关闭
func (rl *LoginRateLimiter) cleanupLoop() {
	defer close(rl.doneCh)

	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			rl.cleanup()
		case <-rl.stopCh:
			// 收到关闭信号，执行最后一次清理后退出
			rl.cleanup()
			return
		}
	}
}

/**
 * @brief 清理已过期且没有正在验证请求的记录。
 * @note 并发安全。
 */
func (rl *LoginRateLimiter) cleanup() {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := rl.now()
	toDelete := make([]string, 0)

	for ip, record := range rl.attempts {
		if record.pending == 0 && now.Sub(record.lastAttempt) > rl.resetInterval && now.After(record.lockUntil) {
			toDelete = append(toDelete, ip)
		}
	}

	for _, ip := range toDelete {
		delete(rl.attempts, ip)
	}

	if len(toDelete) > 0 {
		log.Printf("🧹 登录速率限制器：清理 %d 条过期记录", len(toDelete))
	}
}

// Stop 停止 cleanupLoop 后台协程，优雅关闭 LoginRateLimiter。
func (rl *LoginRateLimiter) Stop() {
	rl.stopOnce.Do(func() {
		close(rl.stopCh)
	})
}
