package install

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// Command 是一次子进程调用的完整输入，不经 shell。
type Command struct {
	// Path 是要执行的文件。
	Path string
	// Args 是参数列表（不含 argv[0]）。
	Args []string
	// Dir 是工作目录；空串表示沿用当前进程的工作目录。
	Dir string
	// Env 是完整环境；nil 表示继承当前进程环境。
	Env []string
	// CaptureTail 同时采集 stdout/stderr 的有界尾部；默认仍只采集 stdout 前缀。
	CaptureTail bool
	// Stdin 接调用方输入；Stdout/Stderr 可转发输出，同时仍按 CaptureTail 采集诊断。
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Terminal 是交互 stdin 的控制终端；独立进程组需取得前台权限才能读输入。
	Terminal *os.File
}

// Result 是子进程的退出结果。ExitCode 只在 Run 返回 nil error 时有效；被信号杀死时为 -1。
type Result struct {
	ExitCode int
	Stdout   []byte
	Stderr   []byte
	// Interrupted 区分 SIGINT 与其他信号退出，供交互调用方报告用户取消。
	Interrupted bool
}

// Runner 执行子进程。
//
// 契约：ctx 取消时必须终止子进程（含它派生的子进程）并等到它退出后才返回 ctx 的错误，
// 这样调用方可以在返回后安全删除临时目录，不会和还在写盘的子进程抢文件。
type Runner interface {
	Run(ctx context.Context, cmd Command) (Result, error)
}

// ExecRunner 用 os/exec 执行子进程。
type ExecRunner struct{}

// diagnosticLimit 是每条输出流的采集上限；默认 stdout 前缀，CaptureTail 则保留两条流的尾部。
// 诊断输出不能随安装日志无限增长。
const diagnosticLimit = 64 * 1024

// killGrace 是取消时从 SIGTERM 升级到 SIGKILL 的等待上限。
const killGrace = 5 * time.Second

// Run 执行子进程并采集有界输出。CaptureTail 的原始诊断只交给调用方脱敏，不能直接公开。
func (ExecRunner) Run(ctx context.Context, c Command) (res Result, err error) {
	cmd := exec.Command(c.Path, c.Args...)
	cmd.Dir = c.Dir
	if c.Env != nil {
		cmd.Env = c.Env
	}
	stdout := &boundedBuffer{limit: diagnosticLimit, tail: c.CaptureTail}
	stderr := &boundedBuffer{limit: diagnosticLimit, tail: true}
	cmd.Stdout = stdout
	cmd.Stderr = io.Discard
	if c.CaptureTail {
		cmd.Stderr = stderr
	}
	cmd.Stdin = c.Stdin
	// 两条流可指向同一个终端或 writer；串行转发，避免并发写入非线程安全的 writer。
	var outputMu sync.Mutex
	if c.Stdout != nil {
		cmd.Stdout = &forwardWriter{mu: &outputMu, target: io.MultiWriter(c.Stdout, stdout)}
	}
	if c.Stderr != nil {
		cmd.Stderr = &forwardWriter{mu: &outputMu, target: io.MultiWriter(c.Stderr, cmd.Stderr)}
	}
	result := func(code int) Result { return Result{ExitCode: code, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()} }
	setProcessGroup(cmd)
	restore, err := prepareTerminal(cmd, c.Terminal)
	if err != nil {
		return Result{}, err
	}
	defer func() { err = errors.Join(err, restore()) }()
	if err := cmd.Start(); err != nil {
		return Result{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			return result(0), nil
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res := result(exitErr.ExitCode())
			res.Interrupted = wasInterrupted(exitErr)
			return res, nil
		}
		return Result{}, err
	case <-ctx.Done():
		// 先 TERM 让 npm 自己收尾，超过 killGrace 仍在跑就 KILL 整个进程组；无论哪条路径都要等它退出。
		signalProcessGroup(cmd, terminateSignal)
		select {
		case <-done:
		case <-time.After(killGrace):
			signalProcessGroup(cmd, killSignal)
			<-done
		}
		// 即使组长先退出，也不能遗弃忽略 TERM 的子孙；只向本次创建的进程组收尾。
		signalProcessGroup(cmd, killSignal)
		return result(-1), ctx.Err()
	}
}

// forwardWriter 串行转发共享的调用方输出，不改变原有有界诊断和进程收尾语义。
type forwardWriter struct {
	mu     *sync.Mutex
	target io.Writer
}

func (w *forwardWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.target.Write(p)
}

// boundedBuffer 是按 tail 选择前缀或尾部的有界 io.Writer。
type boundedBuffer struct {
	buf   bytes.Buffer
	limit int
	tail  bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.tail {
		n := len(p)
		if n >= b.limit {
			b.buf.Reset()
			b.buf.Write(p[n-b.limit:])
		} else {
			if drop := b.buf.Len() + n - b.limit; drop > 0 {
				b.buf.Next(drop)
			}
			b.buf.Write(p)
		}
		return n, nil
	}
	if room := b.limit - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	// 始终报告完整写入：截断只是诊断采集策略，不能让子进程因为管道写失败而异常退出。
	return len(p), nil
}

// Bytes 返回已采集的有界输出。
func (b *boundedBuffer) Bytes() []byte { return b.buf.Bytes() }
