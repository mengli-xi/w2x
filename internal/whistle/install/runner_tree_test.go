//go:build unix

package install

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestRunnerTreeHelper 是测试专用子进程入口；子孙不继承输出管道，复现组长先退出的取消路径。
func TestRunnerTreeHelper(t *testing.T) {
	mode := os.Getenv("W2X_RUNNER_TREE_HELPER")
	if mode == "" {
		return
	}
	if mode == "child" {
		signal.Ignore(syscall.SIGTERM)
		if err := os.WriteFile(os.Getenv("W2X_RUNNER_PID"), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			os.Exit(3)
		}
		time.Sleep(time.Hour)
		os.Exit(0)
	}
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		os.Exit(4)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestRunnerTreeHelper$")
	child.Env = append(os.Environ(), "W2X_RUNNER_TREE_HELPER=child")
	child.Stdout = null
	child.Stderr = null
	if err := child.Start(); err != nil {
		os.Exit(5)
	}
	time.Sleep(time.Hour)
	os.Exit(0)
}

// TestRunnerCancelsDescendantsAfterLeaderExit 防止 npm 先退出时遗弃忽略 TERM 的子孙。
func TestRunnerCancelsDescendantsAfterLeaderExit(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "wsi-r-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	marker := filepath.Join(root, "pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := (ExecRunner{}).Run(ctx, Command{Path: os.Args[0], Args: []string{"-test.run=^TestRunnerTreeHelper$"}, Env: append(os.Environ(), "W2X_RUNNER_TREE_HELPER=parent", "W2X_RUNNER_PID="+marker)})
		done <- err
	}()
	pid := waitForPID(t, marker)
	stopped := false
	// 只清理尚未退出的本次 helper；成功确认退出后不再向可复用的 PID 发信号。
	t.Cleanup(func() {
		if !stopped {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runner did not return")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			stopped = true
			return
		}
		// Linux 的容器 init 可能不及时收养回收；zombie 已退出，不会继续写临时目录。
		if raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
			if _, state, ok := strings.Cut(string(raw), ") "); ok && strings.HasPrefix(state, "Z ") {
				stopped = true
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("owned descendant %d still running after cancellation", pid)
}

func TestRunnerCapturesBothOutputTails(t *testing.T) {
	res, err := (ExecRunner{}).Run(context.Background(), Command{Path: "/bin/sh", Args: []string{"-c", "printf stdout; printf stderr >&2; exit 6"}, CaptureTail: true})
	if err != nil || res.ExitCode != 6 || string(res.Stdout) != "stdout" || string(res.Stderr) != "stderr" {
		t.Fatalf("result=%+v err=%v", res, err)
	}
	buf := &boundedBuffer{limit: 4, tail: true}
	buf.Write([]byte("abc"))
	buf.Write([]byte("def"))
	if string(buf.Bytes()) != "cdef" {
		t.Fatalf("tail=%q", buf.Bytes())
	}
	buf.Write([]byte("123456"))
	if string(buf.Bytes()) != "3456" {
		t.Fatalf("tail=%q", buf.Bytes())
	}
}
