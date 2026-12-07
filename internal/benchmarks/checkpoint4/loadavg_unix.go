//go:build unix && benchmark

package checkpoint4

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// loadAverage 采集 1/5/15 分钟负载。
//
// darwin 用 `sysctl -n vm.loadavg`，linux 读 `/proc/loadavg`；其它 unix 返回 nil。取不到时报告里
// 是 null，不假装机器空闲。
func loadAverage(ctx context.Context) (*[3]float64, error) {
	switch runtime.GOOS {
	case "darwin":
		return darwinLoadAverage(ctx)
	case "linux":
		data, err := os.ReadFile("/proc/loadavg")
		if err != nil {
			return nil, err
		}
		return parseLoadAverage(string(data))
	default:
		return nil, nil
	}
}

// darwinLoadAverage 解析 sysctl 的 `{ 1.23 2.34 3.45 }` 输出。
func darwinLoadAverage(ctx context.Context) (*[3]float64, error) {
	commandCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	output, err := exec.CommandContext(commandCtx, "sysctl", "-n", "vm.loadavg").Output()
	if err != nil {
		return nil, err
	}
	return parseLoadAverage(string(output))
}

// parseLoadAverage 从文本里取出前三个浮点数。
func parseLoadAverage(text string) (*[3]float64, error) {
	fields := strings.FieldsFunc(text, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '{' || r == '}'
	})
	if len(fields) < 3 {
		return nil, os.ErrInvalid
	}
	var load [3]float64
	for index := 0; index < 3; index++ {
		value, err := strconv.ParseFloat(fields[index], 64)
		if err != nil {
			return nil, err
		}
		load[index] = value
	}
	return &load, nil
}
