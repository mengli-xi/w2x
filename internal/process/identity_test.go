package process

import (
	"io"
	"os"
	"os/exec"
	"runtime"
	"testing"

	"w2x/internal/testutil/processenv"
)

// TestIdentityHelperProcess 是可被父测试回收的辅助子进程。
//
// 它阻塞在 stdin 上直到父测试关闭管道，因此不会引入固定 sleep：父测试用 Wait 回收后可以确定该 PID
// 已经不存在。
func TestIdentityHelperProcess(t *testing.T) {
	if os.Getenv("W2X_IDENTITY_HELPER") != "1" {
		t.Skip("helper process")
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

// startHelperProcess 启动辅助子进程并返回它和 stdin 管道。
func startHelperProcess(t *testing.T) (*exec.Cmd, io.WriteCloser) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestIdentityHelperProcess$")
	cmd.Env = append(os.Environ(), "W2X_IDENTITY_HELPER=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	return cmd, stdin
}

// stopHelperProcess 关闭 stdin 并等待子进程退出，避免测试结束后留下孤儿。
func stopHelperProcess(t *testing.T, cmd *exec.Cmd, stdin io.WriteCloser) {
	t.Helper()
	_ = stdin.Close()
	_ = cmd.Wait()
}

// requirePlatformObservation 独立检查内核数据是否可读，不再以 ps 执行权限决定 darwin 的 skip。
func requirePlatformObservation(t *testing.T) {
	t.Helper()
	if err := processenv.IdentityError(); err != nil {
		t.Skipf("platform process data is unavailable in this environment: %v", err)
	}
}

func TestObserveOwnProcessIsLive(t *testing.T) {
	requirePlatformObservation(t)
	observation := New(Options{}).Observe(os.Getpid())
	if observation.Status != StatusLive {
		t.Fatalf("own process status = %q (reason %q)", observation.Status, observation.Reason)
	}
	parsed := ParseProcessStartID(observation.ProcessStartID)
	if parsed.Status != TokenKnown {
		t.Fatalf("own token %q parse = %q", observation.ProcessStartID, parsed.Status)
	}
	switch runtime.GOOS {
	case "darwin":
		if parsed.Scheme != "darwin-ps-v1" || observation.Precision != PrecisionSecond {
			t.Fatalf("darwin observation = %+v", observation)
		}
	case "linux":
		if parsed.Scheme != "linux-proc-v1" || observation.Precision != PrecisionTick {
			t.Fatalf("linux observation = %+v", observation)
		}
	default:
		t.Skipf("unsupported platform %s", runtime.GOOS)
	}
}

func TestObserveReapedChildIsMissing(t *testing.T) {
	requirePlatformObservation(t)
	cmd, stdin := startHelperProcess(t)
	pid := cmd.Process.Pid
	// 先确认子进程活着，再回收；否则测试没有证明“活着 → 回收 → missing”的迁移。
	if observation := New(Options{}).Observe(pid); observation.Status != StatusLive {
		stopHelperProcess(t, cmd, stdin)
		t.Fatalf("live child status = %q (reason %q)", observation.Status, observation.Reason)
	}
	stopHelperProcess(t, cmd, stdin)
	observation := New(Options{}).Observe(pid)
	if observation.Status != StatusMissing {
		t.Fatalf("reaped child status = %q (reason %q)", observation.Status, observation.Reason)
	}
}

func TestObserveRejectsInvalidPID(t *testing.T) {
	identity := New(Options{})
	for _, pid := range []int{0, -1, -100} {
		observation := identity.Observe(pid)
		if observation.Status != StatusUnknown || observation.Reason != ReasonMalformedPlatformData {
			t.Fatalf("pid %d observation = %+v", pid, observation)
		}
	}
}

func TestObserveUnsupportedPlatform(t *testing.T) {
	observation := New(Options{Platform: "plan9"}).Observe(1)
	if observation.Status != StatusUnknown || observation.Reason != ReasonUnsupportedPlatform {
		t.Fatalf("observation = %+v", observation)
	}
}
