package app

import "syscall"

// readCurrentRSSBytes 在 macOS 上没有免 cgo 的当前 RSS 获取途径,返回 0 表示不可用。
func readCurrentRSSBytes() uint64 { return 0 }

/**
 * @brief 读取进程峰值物理内存
 * @return macOS ru_maxrss（单位为字节）；getrusage 失败时为 0
 */
func readPeakRSSBytes() uint64 {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil || usage.Maxrss <= 0 {
		return 0
	}
	return uint64(usage.Maxrss)
}
