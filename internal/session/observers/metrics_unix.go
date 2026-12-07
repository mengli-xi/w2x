//go:build unix

package observers

import (
	"os"
	"runtime"
	"strconv"
	"strings"

	"w2x/internal/process"
)

// selfCPUMs 复用 internal/process 的 getrusage(RUSAGE_SELF) 累计 CPU 时间（user+sys，毫秒）。
//
// 不 spawn 子进程，适合每 5 s 的写入路径。
func selfCPUMs() *int64 { return process.SelfCPUMs() }

// selfRSSBytes 采集常驻内存字节数。
//
// linux 读 `/proc/self/statm` 的第二个字段（resident pages）乘页大小，得到当前 RSS。darwin 没有
// 无依赖的瞬时 RSS 来源（`/proc` 不存在，libproc 需要 cgo），复用 getrusage 的 ru_maxrss：它是
// 进程启动以来的峰值，单位本就是字节。两者都在注释与 session-stats.md 里写明，不假装是同一个量。
func selfRSSBytes() *int64 {
	switch runtime.GOOS {
	case "linux":
		return linuxRSSBytes()
	case "darwin":
		return process.SelfMaxRSSBytes()
	default:
		// 其他 unix 平台的 ru_maxrss 单位与语义不经契约核查，按“取不到”处理。
		return nil
	}
}

// linuxRSSBytes 从 /proc/self/statm 读取当前 RSS。
func linuxRSSBytes() *int64 {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return nil
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return nil
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || pages < 0 {
		return nil
	}
	bytes := pages * int64(os.Getpagesize())
	return &bytes
}
