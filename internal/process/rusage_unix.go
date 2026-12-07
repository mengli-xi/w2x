//go:build unix

package process

import (
	"runtime"
	"syscall"
)

// SelfUsage 用一次 getrusage(RUSAGE_SELF) 采集当前进程的累计 CPU（毫秒）与峰值 RSS（字节）。
//
// 它不 spawn 子进程，也不采磁盘块计数（ru_inblock/ru_oublock 不含页缓存命中，对短命 CLI 只有噪音）。
// 系统调用失败时两项均为 nil，不写 0。
func SelfUsage() SelfResourceUsage {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return SelfResourceUsage{}
	}
	result := SelfResourceUsage{
		MaxRSSBytes: maxRSSBytesForOS(runtime.GOOS, int64(usage.Maxrss)),
	}
	cpuMs := timevalMillis(usage.Utime) + timevalMillis(usage.Stime)
	if cpuMs >= 0 {
		result.CPUMs = &cpuMs
	}
	return result
}

// SelfCPUMs 返回当前进程的累计 CPU 时间（user+sys，毫秒）；失败返回 nil。
//
// 精度是微秒，折算成毫秒向下取整会让短命进程显示 0——那是真实测量值（不到 1 ms），不是伪造。
func SelfCPUMs() *int64 { return SelfUsage().CPUMs }

// SelfMaxRSSBytes 返回当前进程的峰值常驻内存（字节）；失败或未核对平台返回 nil。
func SelfMaxRSSBytes() *int64 { return SelfUsage().MaxRSSBytes }

// timevalMillis 把 timeval 折算成毫秒。
func timevalMillis(value syscall.Timeval) int64 {
	seconds := int64(value.Sec)
	micros := int64(value.Usec)
	return seconds*1000 + micros/1000
}
