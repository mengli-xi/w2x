//go:build unix

package process

import (
	"strings"
	"testing"
	"time"
)

func TestExecRunnerCapturesOutputAndExitCode(t *testing.T) {
	runner := execRunner{}
	result, err := runner.Run(Command{Path: "/bin/echo", Args: []string{"hello"}, Env: []string{"LC_ALL=C"}, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("echo: %v", err)
	}
	if result.TimedOut || result.ExitCode != 0 || strings.TrimSpace(string(result.Stdout)) != "hello" {
		t.Fatalf("echo result = %+v", result)
	}

	failing, err := runner.Run(Command{Path: "/usr/bin/false", Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("false: %v", err)
	}
	if failing.TimedOut || failing.ExitCode != 1 {
		t.Fatalf("false result = %+v", failing)
	}
}

func TestExecRunnerBoundsOutput(t *testing.T) {
	// 输出远超上限时只保留前缀，且不能因为管道写失败让子进程异常退出。
	result, err := execRunner{}.Run(Command{
		Path:    "/bin/sh",
		Args:    []string{"-c", "printf 'x%.0s' $(seq 1 9000)"},
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("oversized output: %v", err)
	}
	if result.ExitCode != 0 {
		t.Fatalf("exit code = %d", result.ExitCode)
	}
	if len(result.Stdout) != platformOutputMaxBytes {
		t.Fatalf("stdout length = %d", len(result.Stdout))
	}
}

func TestExecRunnerReportsTimeout(t *testing.T) {
	result, err := execRunner{}.Run(Command{
		Path:    "/bin/sleep",
		Args:    []string{"5"},
		Timeout: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("sleep: %v", err)
	}
	if !result.TimedOut {
		t.Fatalf("result = %+v", result)
	}
}
