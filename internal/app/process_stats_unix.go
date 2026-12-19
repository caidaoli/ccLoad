//go:build linux || darwin

package app

import "syscall"

/**
 * @brief 读取进程映像累计的用户态与内核态 CPU 时间
 * @return 用户态 CPU 秒数
 * @return 内核态 CPU 秒数
 * @return getrusage 失败时为 false，前两个返回值为零
 * @note Linux/macOS 的 rusage 跨 execve 保留，结果包含自重启前的历史；展示前需扣除启动基准
 */
func readProcessCPUSeconds() (userSeconds, systemSeconds float64, ok bool) {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return 0, 0, false
	}
	return timevalSeconds(usage.Utime), timevalSeconds(usage.Stime), true
}

func timevalSeconds(tv syscall.Timeval) float64 {
	return float64(tv.Sec) + float64(tv.Usec)/1e6
}
