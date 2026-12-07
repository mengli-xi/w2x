//go:build personal

package feedbackcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"w2x/internal/buildinfo"
	"w2x/internal/cli"
	"w2x/internal/feedback"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

const (
	// testBootID 是 fake identity 使用的合法 boot UUID。
	testBootID = "eae98c4a-4cbc-4f76-8b97-8a9fe41777d5"
	// validDocument 是一份最小合法 feedback。
	validDocument = `{"type":"problem","summary":"summary","expected":"expected","actual":"actual"}`
)

// testTime 是注入时钟的固定时间。
var testTime = time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)

// fixedClock 是可注入的固定时钟。
type fixedClock struct{}

// Now 返回固定时间。
func (fixedClock) Now() time.Time { return testTime }

// testIdentity 让 fake 进程身份始终报告当前 PID 存活，测试不依赖 /bin/ps。
type testIdentity struct{ comparator process.Identity }

// Observe 返回 live birth token。
func (i testIdentity) Observe(pid int) process.Observation {
	return process.Live(fmt.Sprintf("linux-proc-v1:%s:%d", testBootID, pid), process.PrecisionTick)
}

// Compare 复用真实 comparator。
func (i testIdentity) Compare(expected string, observation process.Observation) process.Comparison {
	return i.comparator.Compare(expected, observation)
}

// idSequence 生成确定性的 UUID v4 序列。
type idSequence struct {
	mu sync.Mutex
	n  int
}

// next 返回下一个 UUID v4。
func (s *idSequence) next() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", s.n), nil
}

// testDeps 用临时 HOME、真实锁实现和 fake 进程身份构造命令依赖。
//
// 同一份 Deps 可能被多次命令调用复用，因此 Locker、ID 序列与 HOME 都在闭包外创建：每次
// NewStore 只是重新装配，不换身份、不重置 ID，避免测试里出现重复 feedbackId。
func testDeps(t *testing.T, mutate func(*feedback.Options)) (Deps, string) {
	t.Helper()
	home := t.TempDir()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	locker, err := lock.New(lock.Options{
		Paths:    paths,
		Clock:    fixedClock{},
		Identity: testIdentity{comparator: process.New(process.Options{Platform: "linux"})},
		PID:      os.Getpid(),
		// 预算锁的等待与重试由 lock 实现；这里给一个足够大但不会拖慢套件的预算。
		WaitBudget: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("lock.New: %v", err)
	}
	sequence := &idSequence{}
	return Deps{NewStore: func() (*feedback.Store, error) {
		options := feedback.Options{
			Home:   home,
			Clock:  fixedClock{},
			NewID:  sequence.next,
			Locker: locker,
		}
		if mutate != nil {
			mutate(&options)
		}
		return feedback.New(options)
	}}, home
}

// runCLI 通过真实 cli.Run 执行 feedback 命令。
func runCLI(t *testing.T, deps Deps, stdin string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code = cli.Run(context.Background(), cli.Env{
		Stdin:     strings.NewReader(stdin),
		Stdout:    &out,
		Stderr:    &errBuf,
		LookupEnv: func(string) (string, bool) { return "", false },
	}, args, cli.Spec{Modules: []cli.Module{Module(deps)}})
	return code, out.String(), errBuf.String()
}

// decodeJSON 解析 envelope。
func decodeJSON(t *testing.T, raw string) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatalf("not JSON: %q: %v", raw, err)
	}
	return value
}

// errorObject 取出 error envelope 里的 error 对象。
func errorObject(t *testing.T, stderr string) map[string]any {
	t.Helper()
	envelope := decodeJSON(t, stderr)
	object, ok := envelope["error"].(map[string]any)
	if !ok {
		t.Fatalf("stderr has no error object: %v", envelope)
	}
	return object
}

// TestModuleContract 固定 descriptor、flag 与命令注册面。
func TestModuleContract(t *testing.T) {
	module := Module(DefaultDeps())
	if len(module.Path) != 1 || module.Path[0] != "feedback" {
		t.Fatalf("path = %v", module.Path)
	}
	if module.Descriptor.ID != "feedback.submit" || module.Descriptor.DataVersion != 1 {
		t.Fatalf("descriptor = %+v", module.Descriptor)
	}
	if module.Collection != nil {
		t.Fatalf("feedback must be unary, collection = %+v", module.Collection)
	}
	deps, _ := testDeps(t, nil)
	code, stdout, stderr := runCLI(t, deps, "", "feedback", "--help")
	if code != 0 || stderr != "" {
		t.Fatalf("--help: code=%d stderr=%q", code, stderr)
	}
	for _, want := range []string{"feedback", "--file", "FEEDBACK_INPUT_INVALID", "FEEDBACK_STORE_FULL"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("help is missing %q: %s", want, stdout)
		}
	}
}

// TestSubmitFromStdin 覆盖 stdin 输入、回执形状和落盘元数据。
func TestSubmitFromStdin(t *testing.T) {
	deps, home := testDeps(t, nil)
	code, stdout, stderr := runCLI(t, deps, validDocument, "feedback", "--file", "-")
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	envelope := decodeJSON(t, stdout)
	if envelope["ok"] != true {
		t.Fatalf("envelope = %v", envelope)
	}
	command := envelope["command"].(map[string]any)
	if command["id"] != "feedback.submit" || command["dataVersion"] != float64(1) {
		t.Fatalf("command = %v", command)
	}
	data := envelope["data"].(map[string]any)
	feedbackID, _ := data["feedbackId"].(string)
	path, _ := data["path"].(string)
	if data["stored"] != true || !storage.IsUUIDv4(feedbackID) {
		t.Fatalf("data = %v", data)
	}
	wantPath := filepath.Join(home, ".w2x", "go-v1", "personal", "feedback", feedbackID+".json")
	if path != wantPath || !filepath.IsAbs(path) {
		t.Fatalf("path = %q, want %q", path, wantPath)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	var entry feedback.Entry
	if err := json.Unmarshal(raw, &entry); err != nil {
		t.Fatalf("record JSON: %v", err)
	}
	if entry.FeedbackID != feedbackID || entry.Version != buildinfo.Version ||
		entry.Flavor != string(buildinfo.Flavor) || entry.CreatedAt != "2026-11-09T12:00:00.000Z" {
		t.Fatalf("entry = %+v", entry)
	}
	if _, err := os.Stat(filepath.Join(home, ".w2x", "go-v1", "sessions")); !os.IsNotExist(err) {
		t.Fatalf("feedback created a sessions directory: %v", err)
	}
}

// TestSubmitFromFile 覆盖 --file <path>。
func TestSubmitFromFile(t *testing.T) {
	deps, _ := testDeps(t, nil)
	inputPath := filepath.Join(t.TempDir(), "feedback.json")
	if err := os.WriteFile(inputPath, []byte(validDocument), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runCLI(t, deps, "", "feedback", "--file", inputPath)
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	if data := decodeJSON(t, stdout)["data"].(map[string]any); data["stored"] != true {
		t.Fatalf("data = %v", data)
	}
}

// TestSubmitTextFormat 覆盖 text 渲染：只写回执事实，不重复反馈正文。
func TestSubmitTextFormat(t *testing.T) {
	deps, _ := testDeps(t, nil)
	code, stdout, stderr := runCLI(t, deps,
		`{"type":"workflow","summary":"very-secret-summary","expected":"e","actual":"a"}`,
		"feedback", "--file", "-", "--format", "text")
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "stored feedback ") || !strings.Contains(stdout, "\npath: ") {
		t.Fatalf("text output = %q", stdout)
	}
	if strings.Contains(stdout, "very-secret-summary") {
		t.Fatalf("text output repeats feedback content: %q", stdout)
	}
}

// TestMissingFileFlagIsUsageError 覆盖缺少 --file：usage、exit 2、不落盘。
func TestMissingFileFlagIsUsageError(t *testing.T) {
	deps, home := testDeps(t, nil)
	code, stdout, stderr := runCLI(t, deps, validDocument, "feedback")
	if code != protocol.ExitUsage || stdout != "" {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
	object := errorObject(t, stderr)
	if object["code"] != feedback.CodeInputInvalid || object["category"] != "usage" {
		t.Fatalf("error = %v", object)
	}
	details := object["details"].(map[string]any)
	if details["field"] != "file" || details["reason"] != "missing" {
		t.Fatalf("details = %v", details)
	}
	if _, err := os.Stat(filepath.Join(home, ".w2x")); !os.IsNotExist(err) {
		t.Fatalf("missing --file created state: %v", err)
	}
}

// TestInvalidInputIsUsageError 覆盖非法输入：usage、exit 2、不落盘。
func TestInvalidInputIsUsageError(t *testing.T) {
	deps, home := testDeps(t, nil)
	for _, document := range []string{
		`{"type":"problem","summary":"s","expected":"e"}`,
		`{"type":"problem","summary":"s","expected":"e","actual":"a","extra":"x"}`,
		`{"type":"problem","summary":"s","expected":"e","actual":"a"}{}`,
		"\xff\xfe",
	} {
		code, stdout, stderr := runCLI(t, deps, document, "feedback", "--file", "-")
		if code != protocol.ExitUsage || stdout != "" {
			t.Fatalf("document %q: code=%d stdout=%q", document, code, stdout)
		}
		if object := errorObject(t, stderr); object["code"] != feedback.CodeInputInvalid {
			t.Fatalf("document %q: error = %v", document, object)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".w2x")); !os.IsNotExist(err) {
		t.Fatalf("invalid input created state: %v", err)
	}
}

// TestSessionIDNeedsNoExistingSession 覆盖 sessionId 只做语法校验。
func TestSessionIDNeedsNoExistingSession(t *testing.T) {
	deps, home := testDeps(t, nil)
	document := `{"type":"problem","summary":"s","expected":"e","actual":"a",` +
		`"sessionId":"123e4567-e89b-42d3-a456-426614174000"}`
	code, stdout, stderr := runCLI(t, deps, document, "feedback", "--file", "-")
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	if data := decodeJSON(t, stdout)["data"].(map[string]any); data["stored"] != true {
		t.Fatalf("data = %v", data)
	}
	if _, err := os.Stat(filepath.Join(home, ".w2x", "go-v1", "sessions")); !os.IsNotExist(err) {
		t.Fatalf("feedback read or created a Session: %v", err)
	}
}

// TestStoreFullFailsWithoutReceipt 覆盖预算满：exit 1、stdout 为空、已有文件不变。
func TestStoreFullFailsWithoutReceipt(t *testing.T) {
	deps, home := testDeps(t, nil)
	code, stdout, stderr := runCLI(t, deps, validDocument, "feedback", "--file", "-")
	if code != 0 || stderr != "" {
		t.Fatalf("first submit: code=%d stderr=%q", code, stderr)
	}
	firstPath := decodeJSON(t, stdout)["data"].(map[string]any)["path"].(string)
	first, err := os.ReadFile(firstPath)
	if err != nil {
		t.Fatal(err)
	}

	entry := feedback.NewEntry(feedback.Input{
		Type: feedback.TypeProblem, Summary: "summary", Expected: "expected", Actual: "actual",
	}, feedback.Meta{
		FeedbackID: "00000000-0000-4000-8000-000000000001",
		Version:    buildinfo.Version,
		Flavor:     string(buildinfo.Flavor),
		CreatedAt:  testTime.Format("2006-01-02T15:04:05.000Z"),
	})
	record, err := entry.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	fullDeps, _ := testDepsAt(t, home, func(options *feedback.Options) {
		options.MaxStoreBytes = len(record)
	})
	code, stdout, stderr = runCLI(t, fullDeps, validDocument, "feedback", "--file", "-")
	if code != protocol.ExitFailure || stdout != "" {
		t.Fatalf("full store: code=%d stdout=%q", code, stdout)
	}
	object := errorObject(t, stderr)
	if object["code"] != feedback.CodeStoreFull || object["category"] != "operational" {
		t.Fatalf("error = %v", object)
	}
	after, err := os.ReadFile(firstPath)
	if err != nil {
		t.Fatalf("existing record disappeared: %v", err)
	}
	if !bytes.Equal(first, after) {
		t.Fatal("existing feedback changed when the store was full")
	}
}

// TestWriteFailureFailsWithoutReceipt 覆盖写入失败：exit 1、stdout 为空、没有回执。
func TestWriteFailureFailsWithoutReceipt(t *testing.T) {
	deps, home := testDeps(t, func(options *feedback.Options) {
		options.WriteFile = func(string, []byte, func() error) error { return fs.ErrPermission }
	})
	code, stdout, stderr := runCLI(t, deps, validDocument, "feedback", "--file", "-")
	if code != protocol.ExitFailure || stdout != "" {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
	object := errorObject(t, stderr)
	if object["code"] != feedback.CodeWriteFailed || object["category"] != "operational" {
		t.Fatalf("error = %v", object)
	}
	entries, err := os.ReadDir(filepath.Join(home, ".w2x", "go-v1", "personal", "feedback"))
	if err != nil {
		t.Fatalf("read feedback dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed write left %d entries", len(entries))
	}
}

// TestProductionWiring 用 DefaultDeps 走生产装配。
//
// 构造与第一次依赖调用不依赖 /bin/ps；真正提交需要真实进程身份，沙箱不可用时跳过并在
// report 里注明，不在测试里替换生产身份实现。
func TestProductionWiring(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	deps := DefaultDeps()
	if deps.NewStore == nil {
		t.Fatal("DefaultDeps.NewStore is nil")
	}
	store, err := deps.NewStore()
	if err != nil || store == nil {
		t.Fatalf("DefaultDeps.NewStore = %v, %v", store, err)
	}
	observation := process.New(process.Options{}).Observe(os.Getpid())
	if observation.Status != process.StatusLive {
		t.Skipf("platform process identity is unavailable in this environment (%+v); "+
			"真实身份下的提交由宿主机验证", observation)
	}
	code, stdout, stderr := runCLI(t, deps, validDocument, "feedback", "--file", "-")
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	path := decodeJSON(t, stdout)["data"].(map[string]any)["path"].(string)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("production submit did not store the record: %v", err)
	}
}

// testDepsAt 在指定 HOME 上构造命令依赖，并共享同一个 ID 序列，避免覆盖已有记录。
func testDepsAt(t *testing.T, home string, mutate func(*feedback.Options)) (Deps, string) {
	t.Helper()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	locker, err := lock.New(lock.Options{
		Paths:    paths,
		Clock:    fixedClock{},
		Identity: testIdentity{comparator: process.New(process.Options{Platform: "linux"})},
		PID:      os.Getpid(),
		// 预算锁的等待与重试由 lock 实现；这里给一个足够大但不会拖慢套件的预算。
		WaitBudget: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("lock.New: %v", err)
	}
	sequence := &idSequence{}
	return Deps{NewStore: func() (*feedback.Store, error) {
		options := feedback.Options{
			Home:   home,
			Clock:  fixedClock{},
			NewID:  sequence.next,
			Locker: locker,
		}
		if mutate != nil {
			mutate(&options)
		}
		return feedback.New(options)
	}}, home
}
