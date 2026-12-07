//go:build darwin || linux

package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestRunnerTerminalHelper 只在 script 创建的隔离控制终端中运行，不接触用户终端或 npx。
func TestRunnerTerminalHelper(t *testing.T) {
	mode := os.Getenv("W2X_INSTALL_TERMINAL_HELPER")
	if mode == "" {
		return
	}
	if !IsTerminal(os.Stdin) || !IsTerminal(os.Stderr) {
		t.Fatal("isolated pseudo-terminal not recognized")
	}
	if mode == "inherited-ignore" {
		signal.Ignore(syscall.SIGTTOU)
	}
	ignored := signal.Ignored(syscall.SIGTTOU)
	fd := int(os.Stdin.Fd())
	group, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := unix.IoctlGetTermios(fd, getTermios)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := Command{Path: "/bin/sh", Args: []string{"-c", "stty -echo -icanon; printf terminal-ready"}, Stdin: os.Stdin, Stdout: os.Stderr, Stderr: os.Stderr, Terminal: os.Stdin, CaptureTail: true}
	if mode == "cancel" {
		command.Args[1] += "; exec sleep 30"
		command.Stdout = terminalCancelWriter{Writer: os.Stderr, cancel: cancel}
	}
	if mode == "start-failed" {
		command.Path = "/nonexistent-w2x-terminal-command"
	}
	res, runErr := (ExecRunner{}).Run(ctx, command)
	if (mode == "success" || mode == "inherited-ignore") && (runErr != nil || res.ExitCode != 0 || string(res.Stdout) != "terminal-ready") {
		t.Fatalf("res=%+v err=%v", res, runErr)
	}
	if mode == "cancel" && !errors.Is(runErr, context.Canceled) {
		t.Fatalf("err=%v", runErr)
	}
	if mode == "start-failed" && runErr == nil {
		t.Fatal("missing start error")
	}
	afterGroup, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil || afterGroup != group {
		t.Fatalf("foreground=%d want %d err=%v", afterGroup, group, err)
	}
	afterState, err := unix.IoctlGetTermios(fd, getTermios)
	// PENDIN 是内核在恢复规范输入后设置的待重显状态，不是用户的终端配置。
	if err == nil {
		initial.Lflag &^= unix.PENDIN
		afterState.Lflag &^= unix.PENDIN
	}
	if err != nil || !reflect.DeepEqual(initial, afterState) {
		t.Fatalf("termios not restored: before=%+v after=%+v err=%v", initial, afterState, err)
	}
	if signal.Ignored(syscall.SIGTTOU) != ignored {
		t.Fatal("SIGTTOU disposition changed")
	}
	// POSIX 非交互 shell 不能捕获启动时已忽略的信号；用它核对系统 disposition，
	// 防止只恢复 Go 的 Ignored 记账，却向后续子进程泄漏 SIG_IGN。
	checkCtx, checkCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer checkCancel()
	check, checkErr := (ExecRunner{}).Run(checkCtx, Command{Path: "/bin/sh", Args: []string{"-c", "trap 'exit 23' TTOU; kill -TTOU $$; exit 24"}, CaptureTail: true})
	wantExit := 23
	if ignored {
		wantExit = 24
	}
	if checkErr != nil || check.ExitCode != wantExit {
		t.Fatalf("signal disposition: exit=%d want %d (%v)", check.ExitCode, wantExit, checkErr)
	}
	fmt.Fprintln(os.Stdout, "TERMINAL_HELPER_PASS")
}

type terminalCancelWriter struct {
	io.Writer
	cancel context.CancelFunc
}

func (w terminalCancelWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if strings.Contains(string(p), "terminal-ready") {
		w.cancel()
	}
	return n, err
}

// TestRunnerRestoresControllingTerminal 复现后台父进程恢复 ioctl 的 EIO，而非仅检查 fake 参数。
func TestRunnerRestoresControllingTerminal(t *testing.T) {
	script, err := exec.LookPath("script")
	if err != nil {
		t.Skip("script is required for isolated pseudo-terminal test")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"success", "cancel", "start-failed", "inherited-ignore"} {
		t.Run(mode, func(t *testing.T) {
			args := []string{"-q", "/dev/null", executable, "-test.run=^TestRunnerTerminalHelper$"}
			if runtime.GOOS == "linux" {
				args = []string{"-q", "-e", "-c", "'" + strings.ReplaceAll(executable, "'", "'\\''") + "' -test.run=^TestRunnerTerminalHelper$", "/dev/null"}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			res, err := (ExecRunner{}).Run(ctx, Command{Path: script, Args: args, Env: append(os.Environ(), "W2X_INSTALL_TERMINAL_HELPER="+mode), CaptureTail: true})
			if err != nil || res.ExitCode != 0 || !strings.Contains(string(res.Stdout), "TERMINAL_HELPER_PASS") {
				t.Fatalf("res=%+v err=%v stdout=%s stderr=%s", res, err, res.Stdout, res.Stderr)
			}
		})
	}
}
