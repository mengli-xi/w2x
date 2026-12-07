package process

import (
	"context"
	"errors"
	"os/exec"
)

// maxCommandOutputBytes 是单条平台命令 stdout/stderr 的采集上限。
const maxCommandOutputBytes = platformOutputMaxBytes

// execRunner 用 os/exec 执行绝对路径命令，不经 shell。
type execRunner struct{}

// Run 执行命令并采集有界输出。
//
// 超时由 context 触发终止，结果以 TimedOut 表达而不是 error，便于调用方把它映射成 unknown/timeout；
// 只有在命令无法启动等硬失败时才返回 error。
func (execRunner) Run(command Command) (CommandResult, error) {
	parent := command.Context
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, command.Timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, command.Path, command.Args...)
	cmd.Env = command.Env
	stdout := &boundedBuffer{limit: maxCommandOutputBytes}
	stderr := &boundedBuffer{limit: maxCommandOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	result := CommandResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ExitCode: 0}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		result.TimedOut = true
		result.ExitCode = -1
		return result, nil
	}
	if err == nil {
		return result, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		result.ExitCode = exitErr.ExitCode()
		return result, nil
	}
	return CommandResult{}, err
}

// boundedBuffer 只保留前 limit 字节，其余写入按成功返回。
//
// 截断只是诊断采集策略：必须继续报告完整写入，否则子进程会因为管道写失败而异常退出，
// 让“输出过长”看起来像平台命令故障。
type boundedBuffer struct {
	buffer []byte
	limit  int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - len(b.buffer); room > 0 {
		if len(p) > room {
			b.buffer = append(b.buffer, p[:room]...)
		} else {
			b.buffer = append(b.buffer, p...)
		}
	}
	return len(p), nil
}

// Bytes 返回已采集的前缀。
func (b *boundedBuffer) Bytes() []byte { return b.buffer }
