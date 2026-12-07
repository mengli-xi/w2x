package proc

import (
	"context"
	"errors"
	"os/exec"
	"syscall"
	"time"

	"w2x/internal/process"
	"w2x/internal/whistle/plan"
)

const (
	// maxDiagnosticBytes 是单次 CLI stdout/stderr 的采集上限；只做诊断，不解析文案。
	maxDiagnosticBytes = 64 * 1024
	// defaultStopCommandTimeout 是 storage-scoped `w2 stop` 的单步上限。
	defaultStopCommandTimeout = 5 * time.Second
	// defaultExitTimeout 是确认主 PID 与子孙退出的轮询上限。
	defaultExitTimeout = 5 * time.Second
	// defaultPollInterval 是退出确认的轮询间隔。
	defaultPollInterval = 100 * time.Millisecond
)

// Command 是一次结构化子进程调用；Args 不含 argv[0]，Env 是完整环境。
type Command struct {
	// Path 是绝对可执行路径。
	Path string
	// Args 是参数列表。
	Args []string
	// Env 是完整子进程环境。
	Env []string
	// Dir 是冻结的工作目录；不依赖调用方当前目录。
	Dir string
}

// ProcessResult 是一次 CLI 调用的有界结果。
type ProcessResult struct {
	// TimedOut 表示调用方 deadline 到期后进程被终止。
	TimedOut bool
	// ExitCode 是退出码；被信号杀死时为 -1。
	ExitCode int
	// Stdout 是有界前缀。
	Stdout []byte
	// Stderr 是有界前缀。
	Stderr []byte
}

// CommandRunner 执行结构化命令；测试注入 fake，不启动真实 Node。
type CommandRunner interface {
	Run(ctx context.Context, command Command) (ProcessResult, error)
}

// ExecRunner 用 os/exec 执行绝对路径命令，不经 shell。
type ExecRunner struct{}

// Run 执行命令并采集有界输出。
//
// deadline 由 caller 的 context 表达；超时返回 TimedOut 而不是把 SIGKILL 折叠成普通非零退出。
// 只有在命令无法启动时才返回 error。
func (ExecRunner) Run(ctx context.Context, command Command) (ProcessResult, error) {
	if command.Path == "" {
		return ProcessResult{}, errors.New("proc: command path is empty")
	}
	cmd := exec.CommandContext(ctx, command.Path, command.Args...)
	cmd.Env = command.Env
	cmd.Dir = command.Dir
	stdout := &boundedBuffer{limit: maxDiagnosticBytes}
	stderr := &boundedBuffer{limit: maxDiagnosticBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	result := ProcessResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ExitCode: 0}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		result.TimedOut = true
		result.ExitCode = -1
		return result, nil
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err == nil {
		return result, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		result.ExitCode = exitErr.ExitCode()
		return result, nil
	}
	return ProcessResult{}, err
}

// Adapter 是托管 Whistle 的进程适配器。
//
// Identity 与 Topology 决定“这个 PID 还是不是当初那个进程、它的子孙是谁”；缺少任一可靠证据时
// Stop 只返回 residual。Signals 是可注入的 signal 边界，测试用它证明拒绝路径没有发出任何信号。
type Adapter struct {
	identity   process.Identity
	topology   Topology
	runner     CommandRunner
	signals    func(pid int, signal syscall.Signal) error
	now        func() time.Time
	sleep      func(ctx context.Context, duration time.Duration) bool
	stopTime   time.Duration
	exitTime   time.Duration
	pollPeriod time.Duration
}

// Options 是 Adapter 的依赖注入点；零值使用生产实现。
type Options struct {
	// Identity 默认 process.New(process.Options{})。
	Identity process.Identity
	// Topology 默认由 NewTopology 按平台选择。
	Topology Topology
	// Runner 默认 ExecRunner。
	Runner CommandRunner
	// Signals 默认 syscall.Kill。
	Signals func(pid int, signal syscall.Signal) error
	// Now 是退出确认和身份重读使用的单调时钟；默认 time.Now。
	Now func() time.Time
	// Sleep 默认用 timer；返回 false 表示 context 已结束。
	Sleep func(ctx context.Context, duration time.Duration) bool
	// StopCommandTimeout 默认 5s。
	StopCommandTimeout time.Duration
	// ExitTimeout 默认 5s。
	ExitTimeout time.Duration
	// PollInterval 默认 100ms。
	PollInterval time.Duration
}

// New 构造进程适配器并补齐默认值。
func New(options Options) *Adapter {
	adapter := &Adapter{
		identity:   options.Identity,
		now:        options.Now,
		topology:   options.Topology,
		runner:     options.Runner,
		signals:    options.Signals,
		sleep:      options.Sleep,
		stopTime:   options.StopCommandTimeout,
		exitTime:   options.ExitTimeout,
		pollPeriod: options.PollInterval,
	}
	if adapter.now == nil {
		adapter.now = time.Now
	}
	if adapter.identity == nil {
		adapter.identity = process.New(process.Options{})
	}
	if adapter.topology == nil {
		adapter.topology = NewTopology()
	}
	if adapter.runner == nil {
		adapter.runner = ExecRunner{}
	}
	if adapter.signals == nil {
		adapter.signals = func(pid int, signal syscall.Signal) error { return syscall.Kill(pid, signal) }
	}
	if adapter.sleep == nil {
		adapter.sleep = sleepContext
	}
	if adapter.stopTime <= 0 {
		adapter.stopTime = defaultStopCommandTimeout
	}
	if adapter.exitTime <= 0 {
		adapter.exitTime = defaultExitTimeout
	}
	if adapter.pollPeriod <= 0 {
		adapter.pollPeriod = defaultPollInterval
	}
	return adapter
}

// sleepContext 是可被 context 取消的定时等待。
func sleepContext(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Start 用冻结的 Node 与 argv spawn 托管 Whistle。
//
// 命令在 plan.Installation.PackageRoot 下执行，不依赖 CLI 当前目录；stdout/stderr 只作为有界
// 诊断，成功与否由之后的 HTTP 握手判定。spawn 前必须已由调用方完成 write-ahead 与
// CheckCandidateArtifactsAbsent，本函数不重复写状态。
func (a *Adapter) Start(ctx context.Context, p plan.Plan) (ProcessResult, error) {
	if err := p.Validate(); err != nil {
		return ProcessResult{}, err
	}
	return a.runner.Run(ctx, Command{
		Path: p.Installation.NodeExecutable,
		// p.Argv 只含 Whistle CLI 参数；Node 需要先拿到 CLI entry，否则会把 "start" 当成模块路径加载。
		Args: append([]string{p.Installation.CliEntry}, p.Argv...),
		Env:  p.Env,
		Dir:  p.Installation.PackageRoot,
	})
}

// stopCommand 执行 storage-scoped `w2 stop -S <storage>`。
//
// 空 storage 在函数入口再次拒绝，防止任何调用路径构造出不带 -S 的 stop。
func (a *Adapter) stopCommand(ctx context.Context, p plan.Plan) (ProcessResult, error) {
	if p.Storage == "" {
		return ProcessResult{}, errors.New("proc: whistle stop requires explicit storage")
	}
	if err := p.Validate(); err != nil {
		return ProcessResult{}, err
	}
	stopCtx, cancel := context.WithTimeout(ctx, a.stopTime)
	defer cancel()
	return a.runner.Run(stopCtx, Command{
		Path: p.Installation.NodeExecutable,
		Args: []string{p.Installation.CliEntry, "stop", "-S", p.Storage},
		Env:  p.Env,
		Dir:  p.Installation.PackageRoot,
	})
}

// observe 只重读身份，所有权比较与 signal 边界仍由各原有步骤负责。
func (a *Adapter) observe(ctx context.Context, pid int) process.Observation {
	return process.ObserveWithRetry(ctx, a.identity, pid, process.RetryOptions{Now: a.now, Wait: a.sleep}).Observation
}
