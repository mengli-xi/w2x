//go:build unix && benchmark

package checkpoint4

// 本文件按平台读取“某个进程当前打开的文件描述符数”。
//
// 为什么不在产品代码里做：这是 harness 的观测需求，产品不需要跨进程 FD 统计。darwin 没有无依赖的
// 瞬时来源，只能用 `lsof`；linux 读 `/proc/<pid>/fd`。取不到时返回 error，调用方把报告字段写成 null，
// 不伪造 0（与 observers 包对自身 FD 的处理同一原则）。

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// sampleOpenFDs 返回 pid 当前打开的文件描述符数。
//
// 计数包含 lsof / 列目录自身打开的描述符，因此可能比“业务持有的句柄”多 1；报告只比较同一进程在
// 不同时间的相对变化，不做绝对值承诺。
func sampleOpenFDs(ctx context.Context, pid int) (*int, error) {
	if pid <= 0 {
		return nil, errors.New("checkpoint5: a positive pid is required for FD sampling")
	}
	switch runtime.GOOS {
	case "linux":
		entries, err := os.ReadDir("/proc/" + strconv.Itoa(pid) + "/fd")
		if err != nil {
			return nil, err
		}
		count := len(entries)
		return &count, nil
	case "darwin":
		commandCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		output, err := exec.CommandContext(commandCtx, "lsof", "-nP", "-p", strconv.Itoa(pid)).Output()
		if err != nil {
			// lsof 以退出码 1 表示“没有匹配的句柄/进程”，那也是“取不到”，不能当成 0。
			return nil, err
		}
		count := 0
		for _, line := range strings.Split(string(output), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "COMMAND") {
				continue
			}
			count++
		}
		return &count, nil
	default:
		return nil, errors.New("checkpoint5: FD sampling is not implemented for this platform")
	}
}
