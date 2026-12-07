package proc

import (
	"context"
	"io"
	"os/exec"
	"sync"
	"time"
)

// psKillGrace 给通常能立即响应 SIGKILL 的 ps 留 150 ms 回收时间，避免调度延迟造成不必要的
// 后台等待；内核不可中断等待没有退出时限，宽限后必须返回，不能把 2 s 采样预算变成无限等待。
const psKillGrace = 150 * time.Millisecond

// psChild 是只读 ps 的子进程端口。Wait 必须等输出写入结束才返回；Kill 只针对本次启动的子进程。
// 不用于 Whistle start/stop 等 mutation：它们必须等待明确收尾，不能放弃等待。
type psChild interface {
	Wait() error
	Kill() error
}

// psExecution 持有一个采样器的未回收子进程，零值可用，首次使用后不可复制。
// benchmark/soak 会反复采样；同一实例最多允许一个在途 ps，避免内核卡住时无限累积进程和回收 goroutine。
type psExecution struct {
	mu      sync.Mutex
	pending <-chan struct{}
	// start 是测试用进程边界；nil 使用 os/exec，不向调用方暴露仍在写入的缓冲。
	start func(path string, args []string, stdout, stderr io.Writer) (psChild, error)
}

// run 执行只读 ps。取消后发 SIGKILL 并仅等待固定宽限，剩余 Wait 由后台 goroutine 回收。
// 只有未超时且成功退出才能返回完整输出；任何错误都不交付可能仍被写入的缓冲。
func (e *psExecution) run(ctx context.Context, path string, args []string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	if e.pending != nil {
		select {
		case <-e.pending:
		default:
			e.mu.Unlock()
			return nil, context.DeadlineExceeded
		}
	}
	done := make(chan struct{})
	e.pending = done
	e.mu.Unlock()

	stdout := &boundedBuffer{limit: maxTopologyBytes}
	stderr := &boundedBuffer{limit: 4096}
	start := e.start
	if start == nil {
		start = startPS
	}
	child, err := start(path, args, stdout, stderr)
	if err != nil {
		close(done)
		return nil, err
	}
	var waitErr error
	go func() {
		waitErr = child.Wait()
		// close 发布 Wait 结果与完整输出；放弃等待的调用方永远不再接触缓冲。
		close(done)
	}()
	select {
	case <-done:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if waitErr != nil {
			return nil, waitErr
		}
		return stdout.Bytes(), nil
	case <-ctx.Done():
		// 即使 Kill 失败也不能延长只读采样的等待；不据此宣称子进程已经退出。
		_ = child.Kill()
		timer := time.NewTimer(psKillGrace)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		}
		return nil, ctx.Err()
	}
}

// startPS 只启动 ps；不用 CommandContext，取消与有界回收统一由 psExecution 负责。
func startPS(path string, args []string, stdout, stderr io.Writer) (psChild, error) {
	cmd := exec.Command(path, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return psCommand{cmd}, nil
}

// psCommand 只允许终止自己刚启动的 ps，不发进程组信号、不参与 Session 所有权操作。
type psCommand struct{ *exec.Cmd }

func (c psCommand) Kill() error { return c.Process.Kill() }
