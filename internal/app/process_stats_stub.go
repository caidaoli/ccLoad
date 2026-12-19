//go:build !linux && !darwin

package app

/**
 * @brief Windows 等平台未实现进程 CPU 时间采集
 * @return 恒为零值与 false，前端按不可用展示
 */
func readProcessCPUSeconds() (userSeconds, systemSeconds float64, ok bool) {
	return 0, 0, false
}

func readCurrentRSSBytes() uint64 { return 0 }

func readPeakRSSBytes() uint64 { return 0 }
