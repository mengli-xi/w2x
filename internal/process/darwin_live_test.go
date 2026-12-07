//go:build darwin

package process

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// TestDarwinLegacyTokenChild 只在父测试启动的子进程中等 stdin EOF，不启动代理、不碰用户状态。
func TestDarwinLegacyTokenChild(t *testing.T) {
	if os.Getenv("W2X_TEST_DARWIN_TOKEN_CHILD") != "1" {
		return
	}
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		t.Fatal(err)
	}
}

// legacyPSLstart 为只读 ps 设置总超时；超时后的 Wait 在后台收尾，不让卡住的 ps 挂住测试。
func legacyPSLstart(pid int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC0")
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() { data, err := cmd.Output(); done <- result{data, err} }()
	select {
	case got := <-done:
		return got.data, got.err
	case <-ctx.Done():
		return nil, fmt.Errorf("/bin/ps exceeded 2s budget: %w", ctx.Err())
	}
}

// TestDarwinObserveMatchesRealLegacyPS 对同一个真实 PID 逐字符串比较 sysctl 与旧 C/UTC lstart token。
func TestDarwinObserveMatchesRealLegacyPS(t *testing.T) {
	// 先独立读取内核 boot UUID，不能从新 adapter 的 token 反推旧 token。
	boot, err := readDarwinBootSession()
	if err != nil {
		t.Skipf("kernel boot session unavailable: %v", err)
	}
	bootID, ok := parseExactUUIDOutput([]byte(boot))
	if !ok {
		t.Fatalf("kernel boot session malformed: %q", boot)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	childCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	child := exec.CommandContext(childCtx, executable, "-test.run=^TestDarwinLegacyTokenChild$")
	child.Env = append(os.Environ(), "W2X_TEST_DARWIN_TOKEN_CHILD=1")
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		stdin.Close()
		t.Skipf("test child cannot start: %v", err)
	}
	defer func() {
		stdin.Close()
		if err := child.Wait(); err != nil {
			t.Errorf("test child cleanup: %v", err)
		}
	}()
	for _, tc := range []struct {
		name string
		pid  int
	}{{"self", os.Getpid()}, {"child", child.Process.Pid}} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := legacyPSLstart(tc.pid)
			if err != nil {
				t.Skipf("legacy /bin/ps unavailable or timed out: %v", err)
			}
			epoch, ok := parseDarwinLstartEpochSeconds(data)
			if !ok {
				t.Fatalf("legacy ps lstart malformed: %q", data)
			}
			want := "darwin-ps-v1:" + bootID + ":" + epoch
			observed := New(Options{}).Observe(tc.pid)
			if observed.Status != StatusLive || observed.ProcessStartID != want || observed.Precision != PrecisionSecond {
				t.Fatalf("pid=%d sysctl=%+v legacy token=%q", tc.pid, observed, want)
			}
		})
	}
}
