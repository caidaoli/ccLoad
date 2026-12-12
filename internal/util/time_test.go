package util

import (
	"testing"
	"time"
)

/**
 * @brief 验证不同错误首次触发的默认冷却时长。
 * @param t 测试上下文
 */
func TestCalculateBackoffDuration_Initial(t *testing.T) {
	now := time.Now()
	for _, tt := range []struct {
		statusCode int
		want       time.Duration
	}{
		{401, 5 * time.Minute},
		{402, 5 * time.Minute},
		{403, 5 * time.Minute},
		{429, time.Minute},
		{598, time.Minute},
		{599, 2 * time.Minute},
	} {
		got := CalculateBackoffDuration(0, time.Time{}, now, &tt.statusCode)
		if got != tt.want {
			t.Errorf("状态码%d首次冷却应为%v，实际%v", tt.statusCode, tt.want, got)
		}
	}
}

func TestCalculateBackoffDuration_ExponentialBackoff(t *testing.T) {
	now := time.Now()
	statusCode := 500 // 使用服务器错误测试指数退避（2分钟起始）

	// 测试指数退避序列：2min -> 4min -> 8min -> 16min -> 30min(上限)
	expectedSequence := []time.Duration{
		2 * time.Minute,  // 初始
		4 * time.Minute,  // 2x
		8 * time.Minute,  // 4x
		16 * time.Minute, // 8x
		30 * time.Minute, // 达到上限
		30 * time.Minute, // 保持上限
	}

	prevMs := int64(0)
	for i, expected := range expectedSequence {
		duration := CalculateBackoffDuration(prevMs, time.Time{}, now, &statusCode)

		if duration != expected {
			t.Errorf("第%d次退避应为%v，实际%v", i+1, expected, duration)
		}

		prevMs = int64(duration / time.Millisecond)
	}
}
