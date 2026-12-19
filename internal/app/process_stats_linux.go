package app

import "os"

// readCurrentRSSBytes 读取当前物理内存占用(/proc/self/statm)。
func readCurrentRSSBytes() uint64 {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	return parseStatmResidentBytes(string(data), os.Getpagesize())
}

/**
 * @brief 读取当前进程映像的峰值物理内存
 * @return /proc/self/status 中 VmHWM 换算的字节数；读取或解析失败时为 0
 * @details 不用 getrusage 的 ru_maxrss：它跨 execve 保留，自重启后仍是旧进程峰值；VmHWM 随新映像重置
 */
func readPeakRSSBytes() uint64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	return parseStatusPeakRSSBytes(string(data))
}
