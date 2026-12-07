package observers

import (
	"os"
	"runtime"
)

// readSelfMetrics 采集观察者自身的资源事实。
//
// 每一项都“取不到就 null”：stats 与验收要能区分“真的 0”与“这个平台没有该数据源”。本包不引入
// 新的监控/系统信息依赖，只用标准库与平台已有的只读文件。
func readSelfMetrics() Self {
	goroutines := runtime.NumGoroutine()
	return Self{
		CPUMs:      selfCPUMs(),
		RSSBytes:   selfRSSBytes(),
		Goroutines: &goroutines,
		FDs:        selfFDs(),
	}
}

// selfFDs 统计当前打开的文件描述符数。
//
// linux 用 `/proc/self/fd`，darwin 用 `/dev/fd`（devfs）。两者的条目里都包含列目录这一次调用自己
// 打开的句柄，因此数值可能比“业务持有的句柄”多 1；这里不做猜测性修正，也不把计数失败折叠成 0。
func selfFDs() *int {
	directory := "/proc/self/fd"
	if runtime.GOOS == "darwin" {
		directory = "/dev/fd"
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil
	}
	count := len(entries)
	return &count
}
