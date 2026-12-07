package install

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestExecRunnerCapturesExitCodeAndStdout 验证真实子进程的退出码与有界 stdout 采集。
func TestExecRunnerCapturesExitCodeAndStdout(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("/bin/sh not available")
	}
	res, err := (ExecRunner{}).Run(context.Background(), Command{
		Path: "/bin/sh", Args: []string{"-c", "echo hello; exit 3"},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != 3 {
		t.Fatalf("exit code = %d, want 3", res.ExitCode)
	}
	if strings.TrimSpace(string(res.Stdout)) != "hello" {
		t.Fatalf("stdout = %q", res.Stdout)
	}
}

// TestExecRunnerCancelsAndWaitsForExit 验证取消时 Runner 终止子进程、等它退出后才返回
// ctx 的错误；否则后续 RemoveAll 会和仍在写盘的子进程竞争。
func TestExecRunnerCancelsAndWaitsForExit(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("/bin/sh not available")
	}
	marker := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := (ExecRunner{}).Run(ctx, Command{
			Path: "/bin/sh",
			// 子进程把自己变成 sleep，并先落盘 pid，测试无需 sleep 轮询就能确定它已经启动。
			Args: []string{"-c", "echo $$ > " + marker + "; exec sleep 30"},
		})
		done <- err
	}()

	pid := waitForPID(t, marker)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
	// Run 返回即代表子进程已经退出：ESRCH 才能证明这一点。
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("child process %d still alive: %v", pid, err)
	}
}

// waitForPID 轮询 marker 文件直到子进程写入自己的 pid；超时视为测试环境问题。
func waitForPID(t *testing.T, marker string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(marker); err == nil {
			pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if convErr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("child process did not start in time")
	return 0
}

// TestBoundedBufferTruncates 验证诊断采集上限：超出部分被丢弃，但 Write 仍报告完整写入。
func TestBoundedBufferTruncates(t *testing.T) {
	buf := &boundedBuffer{limit: 4}
	if n, err := buf.Write([]byte("abcdefgh")); n != 8 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if got := string(buf.Bytes()); got != "abcd" {
		t.Fatalf("buffer = %q, want abcd", got)
	}
}
