//go:build !darwin

package proc

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
)

// NewTopology 返回当前平台的进程表读取器；非 darwin 保持 ps 实现。
func NewTopology() Topology { return &PSTopology{} }

// PSTopology 用 /bin/ps 实现进程表 snapshot。
type PSTopology struct {
	// Path 默认 /bin/ps。
	Path string
	// Timeout 是单次 ps 的上限，默认 2s。
	Timeout time.Duration
	// execution 与实例一起复用，未回收的 ps 会阻止后续采样；首次使用后不可复制。
	execution psExecution
}

// Snapshot 执行一次 ps 并解析输出。
//
// 输出为空是合法 snapshot（某些受限环境）；非零退出、超时、超限或字段不合法都返回 error。
// 不解析命令文案判断进程身份，只有 PPID 树与 birth token 参与所有权证明。
func (t *PSTopology) Snapshot(ctx context.Context) ([]ProcessRow, error) {
	path := t.Path
	if path == "" {
		path = psPath
	}
	timeout := t.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	output, err := t.execution.run(commandCtx, path, psArgsOptions())
	if errors.Is(commandCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return nil, errors.New("proc: process topology snapshot timed out")
	}
	if err != nil {
		return nil, errors.New("proc: process topology snapshot failed")
	}
	return parseProcessRows(output)
}

// psArgsOptions 返回 ps 的参数列表。
func psArgsOptions() []string { return []string{"-axo", "pid=,ppid="} }

// parseProcessRows 解析 ps 输出；非法行返回 error 而不是被静默跳过。
func parseProcessRows(data []byte) ([]ProcessRow, error) {
	text := string(data)
	rows := make([]ProcessRow, 0, 128)
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) != 2 {
			return nil, errors.New("proc: process topology row is malformed")
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid <= 0 {
			return nil, errors.New("proc: process topology pid is malformed")
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil || ppid < 0 {
			return nil, errors.New("proc: process topology ppid is malformed")
		}
		rows = append(rows, ProcessRow{PID: pid, PPID: ppid})
	}
	return rows, nil
}
