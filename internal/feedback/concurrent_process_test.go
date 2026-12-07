//go:build personal

package feedback

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

const (
	// concurrentChildEnv 让同一个测试二进制进入“提交一个 feedback”的子进程模式。
	concurrentChildEnv = "W2X_FEEDBACK_CONCURRENT_CHILD"
	// concurrentHomeEnv 是父测试注入的临时 HOME。
	concurrentHomeEnv = "W2X_FEEDBACK_CONCURRENT_HOME"
	// concurrentGateEnv 是子进程等待的起跑文件。
	concurrentGateEnv = "W2X_FEEDBACK_CONCURRENT_GATE"
	// concurrentResultEnv 是子进程写回执/错误的目录。
	concurrentResultEnv = "W2X_FEEDBACK_CONCURRENT_RESULT"
	// concurrentIdentityEnv 选择 fake（跨进程确定性，沙箱可跑）或 real（真实进程身份）身份。
	concurrentIdentityEnv = "W2X_FEEDBACK_CONCURRENT_IDENTITY"
)

// TestConcurrentProcessSubmit 用真实子进程验证多个独立进程同时提交。
//
// fake-identity 变体让每个子进程使用内存身份，专门复现锁的 pending artifact 竞争：它不依赖
// /bin/ps，沙箱也能跑，是这条回归的主断言。real-identity 变体走生产装配，需要真实平台进程数据，
// 沙箱里按环境能力跳过，由宿主机验证。
func TestConcurrentProcessSubmit(t *testing.T) {
	t.Run("fake-identity", func(t *testing.T) {
		runConcurrentProcessSubmit(t, "fake")
	})
	t.Run("real-identity", func(t *testing.T) {
		observation := process.New(process.Options{}).Observe(os.Getpid())
		if observation.Status != process.StatusLive {
			t.Skipf("platform process identity is unavailable in this environment (%+v); "+
				"真实进程身份下的并发提交由宿主机验证", observation)
		}
		runConcurrentProcessSubmit(t, "real")
	})
}

// TestFeedbackConcurrentChild 是子进程入口，不是独立用例。
func TestFeedbackConcurrentChild(t *testing.T) {
	mode := os.Getenv(concurrentChildEnv)
	if mode == "" {
		t.Skip("child process for TestConcurrentProcessSubmit")
	}
	home := os.Getenv(concurrentHomeEnv)
	resultDir := os.Getenv(concurrentResultEnv)
	gatePath := os.Getenv(concurrentGateEnv)
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	options := Options{Home: home, Clock: fixedClock{now: testTime}}
	if mode == "fake" {
		locker, err := lock.New(lock.Options{
			Paths:    paths,
			Clock:    fixedClock{now: testTime},
			Identity: testIdentity{comparator: process.New(process.Options{Platform: "linux"})},
			PID:      os.Getpid(),
		})
		if err != nil {
			t.Fatalf("lock.New: %v", err)
		}
		options.Locker = locker
	} else if mode != "real" {
		t.Fatalf("unknown identity mode %q", mode)
	}
	store, err := New(options)
	if err != nil {
		t.Fatalf("feedback.New: %v", err)
	}
	// ready 文件让父测试确认所有子进程都已装配完成，再同时放行，避免启动时间差掩盖竞争。
	ready := filepath.Join(resultDir, fmt.Sprintf("ready-%d", os.Getpid()))
	if err := os.WriteFile(ready, nil, 0o600); err != nil {
		t.Fatalf("write ready: %v", err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		if _, err := os.Stat(gatePath); err == nil {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal("timed out waiting for the start gate")
		}
		time.Sleep(2 * time.Millisecond)
	}

	receipt, _, submitErr := store.Submit(context.Background(), validInput())
	result := map[string]any{
		"feedbackId": receipt.FeedbackID,
		"stored":     receipt.Stored,
		"path":       receipt.Path,
		"error":      "",
	}
	if submitErr != nil {
		result["error"] = submitErr.Error()
	}
	encoded, _ := json.Marshal(result)
	resultPath := filepath.Join(resultDir, fmt.Sprintf("result-%d.json", os.Getpid()))
	if err := os.WriteFile(resultPath, encoded, 0o600); err != nil {
		t.Fatalf("write result: %v", err)
	}
	if submitErr != nil {
		t.Fatalf("Submit: %v", submitErr)
	}
}

// runConcurrentProcessSubmit 启动 5 个独立子进程同时提交并断言 5 个不同 ID、5 个文件。
func runConcurrentProcessSubmit(t *testing.T, mode string) {
	t.Helper()
	const writers = 5
	home := t.TempDir()
	resultDir := filepath.Join(home, "results")
	if err := os.Mkdir(resultDir, 0o700); err != nil {
		t.Fatalf("mkdir results: %v", err)
	}
	gatePath := filepath.Join(home, "start")

	type child struct {
		cmd *exec.Cmd
		out *bytes.Buffer
	}
	children := make([]*child, 0, writers)
	stopped := false
	t.Cleanup(func() {
		if stopped {
			return
		}
		for _, c := range children {
			_ = c.cmd.Process.Kill()
			_ = c.cmd.Wait()
		}
	})
	for index := 0; index < writers; index++ {
		// 用父测试二进制自身启动子进程；环境变量选择子进程入口，不依赖外部构建产物。
		cmd := exec.Command(os.Args[0], "-test.run=^TestFeedbackConcurrentChild$", "-test.timeout=90s")
		cmd.Env = append(os.Environ(),
			concurrentChildEnv+"="+mode,
			concurrentHomeEnv+"="+home,
			concurrentGateEnv+"="+gatePath,
			concurrentResultEnv+"="+resultDir,
		)
		out := &bytes.Buffer{}
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Start(); err != nil {
			t.Fatalf("start child %d: %v", index, err)
		}
		children = append(children, &child{cmd: cmd, out: out})
	}

	// 等所有子进程都完成装配，再创建起跑文件，尽量同时进入 Submit。
	readyDeadline := time.Now().Add(30 * time.Second)
	for {
		entries, err := os.ReadDir(resultDir)
		if err != nil {
			t.Fatalf("read result dir: %v", err)
		}
		ready := 0
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "ready-") {
				ready++
			}
		}
		if ready == writers {
			break
		}
		if !time.Now().Before(readyDeadline) {
			for _, c := range children {
				t.Logf("child output while waiting for ready:\n%s", c.out.String())
			}
			t.Fatalf("only %d/%d children became ready", ready, writers)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := os.WriteFile(gatePath, nil, 0o600); err != nil {
		t.Fatalf("release start gate: %v", err)
	}

	for index, c := range children {
		if err := c.cmd.Wait(); err != nil {
			t.Fatalf("child %d failed: %v\n%s", index, err, c.out.String())
		}
	}
	stopped = true

	seen := map[string]bool{}
	for index := 0; index < writers; index++ {
		resultPath := filepath.Join(resultDir, fmt.Sprintf("result-%d.json", children[index].cmd.Process.Pid))
		raw, err := os.ReadFile(resultPath)
		if err != nil {
			t.Fatalf("read result for child %d: %v", index, err)
		}
		var result struct {
			FeedbackID string `json:"feedbackId"`
			Stored     bool   `json:"stored"`
			Path       string `json:"path"`
			Error      string `json:"error"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatalf("decode result for child %d: %v", index, err)
		}
		if result.Error != "" || !result.Stored || !storage.IsUUIDv4(result.FeedbackID) {
			t.Fatalf("child %d result = %+v", index, result)
		}
		if seen[result.FeedbackID] {
			t.Fatalf("duplicate feedbackId %q", result.FeedbackID)
		}
		seen[result.FeedbackID] = true
		if _, err := os.Stat(result.Path); err != nil {
			t.Fatalf("child %d record missing: %v", index, err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(home, ".w2x", "go-v1", "personal", "feedback"))
	if err != nil {
		t.Fatalf("read feedback dir: %v", err)
	}
	files := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			files++
		}
	}
	if files != writers {
		t.Fatalf("feedback files = %d, want %d", files, writers)
	}
}
