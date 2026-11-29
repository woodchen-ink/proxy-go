//go:build !linux

package metrics

// 非 Linux (本地开发) 不取系统记账: CPU 退回运行时估算, RSS 报 0

func processCPUSeconds() (float64, bool) { return 0, false }

func processRSSBytes() uint64 { return 0 }
