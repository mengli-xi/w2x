//go:build personal

package feedback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"w2x/internal/buildinfo"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

const (
	// testBootID 是 fake identity 使用的合法 boot UUID。
	testBootID = "eae98c4a-4cbc-4f76-8b97-8a9fe41777d5"
	// testSessionUUID 是满足 Session id 语法的 UUID v4。
	testSessionUUID = "550e8400-e29b-41d4-a716-446655440000"
)

// testTime 是注入时钟的固定时间。
var testTime = time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)

// fixedClock 是可注入的固定时钟。
type fixedClock struct{ now time.Time }

// Now 返回固定时间。
func (c fixedClock) Now() time.Time { return c.now }

// testIdentity 用内存事实模拟“当前进程始终存活”，测试不依赖 /bin/ps。
type testIdentity struct{ comparator process.Identity }

// Observe 返回当前 PID 的 live birth token。
func (i testIdentity) Observe(pid int) process.Observation {
	return process.Live(fmt.Sprintf("linux-proc-v1:%s:%d", testBootID, pid), process.PrecisionTick)
}

// Compare 复用真实 comparator，保证 profile 解析与生产一致。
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

// validInput 返回一份最小合法反馈。
func validInput() Input {
	return Input{Type: TypeProblem, Summary: "summary", Expected: "expected", Actual: "actual"}
}

// newTestStore 用临时 HOME、真实锁实现和 fake 进程身份构造 Store。
func newTestStore(t *testing.T, mutate func(*Options)) (*Store, string) {
	t.Helper()
	home := t.TempDir()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	locker, err := lock.New(lock.Options{
		Paths:    paths,
		Clock:    fixedClock{now: testTime},
		Identity: testIdentity{comparator: process.New(process.Options{Platform: "linux"})},
		PID:      os.Getpid(),
		// 预算锁的等待与重试现在由 lock 实现；这里用一个足够大但不会拖慢套件的预算。
		WaitBudget: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("lock.New: %v", err)
	}
	options := Options{
		Home:   home,
		Clock:  fixedClock{now: testTime},
		NewID:  (&idSequence{}).next,
		Locker: locker,
	}
	if mutate != nil {
		mutate(&options)
	}
	store, err := New(options)
	if err != nil {
		t.Fatalf("feedback.New: %v", err)
	}
	return store, home
}

// decodeInput 用 ParseInput 构造已校验的 Input，避免测试绕过生产校验。
func decodeInput(t *testing.T, document string) Input {
	t.Helper()
	input, err := ParseInput([]byte(document))
	if err != nil {
		t.Fatalf("ParseInput: %v", err)
	}
	return input
}

// requireInputError 断言错误是 FEEDBACK_INPUT_INVALID 且 field/reason 匹配。
func requireInputError(t *testing.T, err error, field, reason string) *protocol.Error {
	t.Helper()
	var classified *protocol.Error
	if !errors.As(err, &classified) {
		t.Fatalf("error = %v, want *protocol.Error", err)
	}
	if classified.Code != CodeInputInvalid || classified.Category != protocol.CategoryUsage {
		t.Fatalf("error = %+v, want %s/usage", classified, CodeInputInvalid)
	}
	if got := classified.Details["reason"]; got != reason {
		t.Fatalf("reason = %v, want %s (details %+v)", got, reason, classified.Details)
	}
	if field != "" {
		if got := classified.Details["field"]; got != field {
			t.Fatalf("field = %v, want %s (details %+v)", got, field, classified.Details)
		}
	}
	return classified
}

// TestParseInputAcceptsMinimalAndFullDocuments 覆盖必填/可选字段的正常解析。
func TestParseInputAcceptsMinimalAndFullDocuments(t *testing.T) {
	minimal := decodeInput(t, `{"type":"problem","summary":"summary","expected":"expected","actual":"actual"}`)
	if minimal != validInput() {
		t.Fatalf("minimal input = %+v", minimal)
	}
	full := decodeInput(t, `{
		"type":"missing-feature",
		"summary":"summary",
		"expected":"expected",
		"actual":"actual",
		"reproduction":"example: (a)-\\1",
		"errorCode":"FILTER_REGEX_UNSUPPORTED",
		"sessionId":"`+testSessionUUID+`",
		"command":"w2x traffic search 'b:token=<redacted>'",
		"impact":"blocked the login test"
	}`)
	want := Input{
		Type:         TypeMissingFeature,
		Summary:      "summary",
		Expected:     "expected",
		Actual:       "actual",
		Reproduction: "example: (a)-\\1",
		ErrorCode:    "FILTER_REGEX_UNSUPPORTED",
		SessionID:    testSessionUUID,
		Command:      "w2x traffic search 'b:token=<redacted>'",
		Impact:       "blocked the login test",
	}
	if full != want {
		t.Fatalf("full input = %+v, want %+v", full, want)
	}
}

// TestParseInputRejectsInvalidDocuments 覆盖字段必填、类型、长度、schema 与编码错误。
func TestParseInputRejectsInvalidDocuments(t *testing.T) {
	longSummary := strings.Repeat("a", maxSummaryRunes+1)
	tests := []struct {
		name     string
		document []byte
		field    string
		reason   string
	}{
		{
			name:     "missing type",
			document: []byte(`{"summary":"s","expected":"e","actual":"a"}`),
			field:    "type", reason: "missing",
		},
		{
			name:     "missing summary",
			document: []byte(`{"type":"problem","expected":"e","actual":"a"}`),
			field:    "summary", reason: "missing",
		},
		{
			name:     "missing expected",
			document: []byte(`{"type":"problem","summary":"s","actual":"a"}`),
			field:    "expected", reason: "missing",
		},
		{
			name:     "missing actual",
			document: []byte(`{"type":"problem","summary":"s","expected":"e"}`),
			field:    "actual", reason: "missing",
		},
		{
			name:     "blank summary",
			document: []byte(`{"type":"problem","summary":"  ","expected":"e","actual":"a"}`),
			field:    "summary", reason: "empty",
		},
		{
			name:     "unsupported type",
			document: []byte(`{"type":"complaint","summary":"s","expected":"e","actual":"a"}`),
			field:    "type", reason: "unsupported",
		},
		{
			name:     "summary has wrong JSON type",
			document: []byte(`{"type":"problem","summary":42,"expected":"e","actual":"a"}`),
			field:    "summary", reason: "type",
		},
		{
			name:     "actual is an object",
			document: []byte(`{"type":"problem","summary":"s","expected":"e","actual":{}}`),
			field:    "actual", reason: "type",
		},
		{
			name:     "null required field",
			document: []byte(`{"type":"problem","summary":null,"expected":"e","actual":"a"}`),
			field:    "summary", reason: "missing",
		},
		{
			name:     "unknown field",
			document: []byte(`{"type":"problem","summary":"s","expected":"e","actual":"a","attachment":"x"}`),
			field:    "attachment", reason: "unknown",
		},
		{
			name:     "duplicate key",
			document: []byte(`{"type":"problem","type":"problem","summary":"s","expected":"e","actual":"a"}`),
			field:    "type", reason: "duplicate",
		},
		{
			name:     "invalid sessionId",
			document: []byte(`{"type":"problem","summary":"s","expected":"e","actual":"a","sessionId":"not-a-uuid"}`),
			field:    "sessionId", reason: "invalid-uuid",
		},
		{
			name:     "uppercase sessionId",
			document: []byte(`{"type":"problem","summary":"s","expected":"e","actual":"a","sessionId":"550E8400-E29B-41D4-A716-446655440000"}`),
			field:    "sessionId", reason: "invalid-uuid",
		},
		{
			name:     "provided but empty optional field",
			document: []byte(`{"type":"problem","summary":"s","expected":"e","actual":"a","reproduction":""}`),
			field:    "reproduction", reason: "empty",
		},
		{
			name:     "oversized summary",
			document: []byte(`{"type":"problem","summary":"` + longSummary + `","expected":"e","actual":"a"}`),
			field:    "summary", reason: "too-long",
		},
		{
			name: "oversized command",
			document: []byte(`{"type":"problem","summary":"s","expected":"e","actual":"a","command":"` +
				strings.Repeat("w", maxCommandRunes+1) + `"}`),
			field: "command", reason: "too-long",
		},
		{
			name:     "malformed json",
			document: []byte(`{"type":"problem"`),
			reason:   "malformed-json",
		},
		{
			name:     "top level array",
			document: []byte(`[]`),
			reason:   "malformed-json",
		},
		{
			name:     "empty document",
			document: []byte("  \n"),
			reason:   "malformed-json",
		},
		{
			name:     "invalid utf8",
			document: []byte{0xff, 0xfe, 0x7b, 0x7d},
			reason:   "invalid-utf8",
		},
		{
			name:     "oversized input",
			document: bytes.Repeat([]byte(" "), MaxInputBytes+1),
			reason:   "too-large",
		},
		{
			name:     "trailing content",
			document: []byte(`{"type":"problem","summary":"s","expected":"e","actual":"a"}{}`),
			reason:   "malformed-json",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := ParseInput(test.document)
			requireInputError(t, err, test.field, test.reason)
		})
	}
}

// TestParseInputDetailsDoNotEchoContent 断言错误 details 不含字段取值。
func TestParseInputDetailsDoNotEchoContent(t *testing.T) {
	secret := "Bearer super-secret-token"
	_, err := ParseInput([]byte(`{"type":"complaint","summary":"` + secret + `","expected":"e","actual":"a"}`))
	requireInputError(t, err, "type", "unsupported")
	encoded, marshalErr := json.Marshal(err)
	if marshalErr != nil {
		t.Fatalf("marshal error: %v", marshalErr)
	}
	if strings.Contains(string(encoded), "super-secret-token") {
		t.Fatalf("error details leaked field content: %s", encoded)
	}
}

// TestSubmitStoresRecordAndReceipt 覆盖正常提交、回执、文件位置、权限与 CLI 元数据。
func TestSubmitStoresRecordAndReceipt(t *testing.T) {
	store, home := newTestStore(t, nil)
	receipt, warnings, err := store.Submit(context.Background(), decodeInput(t, `{
		"type":"workflow","summary":"s","expected":"e","actual":"a",
		"sessionId":"`+testSessionUUID+`","reproduction":"r","impact":"i","command":"w2x x --y <redacted>"
	}`))
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %+v", warnings)
	}
	if !receipt.Stored || !storage.IsUUIDv4(receipt.FeedbackID) {
		t.Fatalf("receipt = %+v", receipt)
	}
	wantPath := filepath.Join(home, ".w2x", "go-v1", "personal", "feedback", receipt.FeedbackID+".json")
	if receipt.Path != wantPath {
		t.Fatalf("path = %q, want %q", receipt.Path, wantPath)
	}
	if !filepath.IsAbs(receipt.Path) {
		t.Fatalf("receipt path is not absolute: %q", receipt.Path)
	}
	directory := filepath.Dir(receipt.Path)
	assertMode(t, directory, 0o700)
	assertMode(t, receipt.Path, 0o600)

	raw, err := os.ReadFile(receipt.Path)
	if err != nil {
		t.Fatalf("read record: %v", err)
	}
	if !bytes.HasSuffix(raw, []byte("\n")) {
		t.Fatalf("record does not end with a newline: %q", raw)
	}
	var entry Entry
	if err := json.Unmarshal(raw, &entry); err != nil {
		t.Fatalf("record is not valid JSON: %v", err)
	}
	if entry.SchemaVersion != recordSchemaVersion || entry.FeedbackID != receipt.FeedbackID ||
		entry.Type != TypeWorkflow || entry.SessionID != testSessionUUID {
		t.Fatalf("entry = %+v", entry)
	}
	if entry.Version != buildinfo.Version || entry.Flavor != string(buildinfo.Flavor) {
		t.Fatalf("entry metadata = version %q flavor %q", entry.Version, entry.Flavor)
	}
	if entry.CreatedAt != "2026-11-09T12:00:00.000Z" {
		t.Fatalf("createdAt = %q", entry.CreatedAt)
	}
}

// TestSubmitAcceptsSessionIDThatDoesNotExist 断言 sessionId 只做语法校验，不读 Session。
func TestSubmitAcceptsSessionIDThatDoesNotExist(t *testing.T) {
	store, home := newTestStore(t, nil)
	input := validInput()
	input.SessionID = "123e4567-e89b-42d3-a456-426614174000"
	receipt, _, err := store.Submit(context.Background(), input)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if _, err := os.Stat(receipt.Path); err != nil {
		t.Fatalf("record missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".w2x", "go-v1", "sessions")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("feedback created a sessions directory: %v", err)
	}
}

// TestSubmitOverBudgetFailsAndKeepsExisting 覆盖“预算刚好用尽后明确报满”。
func TestSubmitOverBudgetFailsAndKeepsExisting(t *testing.T) {
	entry := NewEntry(validInput(), Meta{
		FeedbackID: "00000000-0000-4000-8000-000000000001",
		Version:    buildinfo.Version,
		Flavor:     "personal",
		CreatedAt:  testTime.Format(createdAtLayout),
	})
	record, err := entry.Marshal()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	store, _ := newTestStore(t, func(options *Options) { options.MaxStoreBytes = len(record) })
	first, _, err := store.Submit(context.Background(), validInput())
	if err != nil {
		t.Fatalf("first Submit: %v", err)
	}
	before, err := os.ReadFile(first.Path)
	if err != nil {
		t.Fatalf("read first: %v", err)
	}
	_, _, err = store.Submit(context.Background(), validInput())
	var classified *protocol.Error
	if !errors.As(err, &classified) {
		t.Fatalf("second Submit error = %v", err)
	}
	if classified.Code != CodeStoreFull || classified.Category != protocol.CategoryOperational {
		t.Fatalf("error = %+v", classified)
	}
	if classified.Details["limitBytes"] != len(record) || classified.Details["usedBytes"] != len(record) {
		t.Fatalf("details = %+v", classified.Details)
	}
	after, err := os.ReadFile(first.Path)
	if err != nil {
		t.Fatalf("read first after failure: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("existing feedback was modified when the store was full")
	}
	entries, err := os.ReadDir(filepath.Dir(first.Path))
	if err != nil {
		t.Fatalf("read feedback dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("feedback dir entries = %d, want 1", len(entries))
	}
}

// TestSubmitWriteFailureHasNoReceipt 覆盖目标被目录占用时的真实写入失败。
func TestSubmitWriteFailureHasNoReceipt(t *testing.T) {
	store, home := newTestStore(t, nil)
	if err := store.ensureDirectory(); err != nil {
		t.Fatalf("ensureDirectory: %v", err)
	}
	target := filepath.Join(home, ".w2x", "go-v1", "personal", "feedback",
		"00000000-0000-4000-8000-000000000001.json")
	if err := os.Mkdir(target, storage.PrivateDirectoryMode); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	_, warnings, err := store.Submit(context.Background(), validInput())
	if len(warnings) != 0 {
		t.Fatalf("warnings = %+v", warnings)
	}
	var classified *protocol.Error
	if !errors.As(err, &classified) {
		t.Fatalf("error = %v", err)
	}
	if classified.Code != CodeWriteFailed || classified.Category != protocol.CategoryOperational {
		t.Fatalf("error = %+v", classified)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("existing target was removed: %v", err)
	}
}

// TestSubmitPermissionFailureHasNoReceipt 覆盖目录不可写（EACCES）的错误映射。
func TestSubmitPermissionFailureHasNoReceipt(t *testing.T) {
	store, _ := newTestStore(t, func(options *Options) {
		options.WriteFile = func(string, []byte, func() error) error { return fs.ErrPermission }
	})
	_, _, err := store.Submit(context.Background(), validInput())
	var classified *protocol.Error
	if !errors.As(err, &classified) {
		t.Fatalf("error = %v", err)
	}
	if classified.Code != CodeWriteFailed || classified.Details["reason"] != "EACCES" {
		t.Fatalf("error = %+v", classified)
	}
}

// TestSubmitUnwritableHomeFails 覆盖真实目录不可写（EACCES）时的失败语义。
//
// 让 HOME 本身不可写，EnsureRoot 在创建 .w2x 时就失败；这条用例不注入任何假实现，验证真实
// 权限错误被折算成 FEEDBACK_WRITE_FAILED 且没有回执。root 用户可以绕过权限位，按环境跳过。
func TestSubmitUnwritableHomeFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write into a 0500 directory; permission failure cannot be simulated")
	}
	home := t.TempDir()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	locker, err := lock.New(lock.Options{
		Paths:      paths,
		Clock:      fixedClock{now: testTime},
		Identity:   testIdentity{comparator: process.New(process.Options{Platform: "linux"})},
		PID:        os.Getpid(),
		WaitBudget: time.Second,
	})
	if err != nil {
		t.Fatalf("lock.New: %v", err)
	}
	store, err := New(Options{
		Home: home, Clock: fixedClock{now: testTime}, NewID: (&idSequence{}).next, Locker: locker,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := os.Chmod(home, 0o500); err != nil {
		t.Fatalf("chmod home: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(home, 0o700) })
	_, _, err = store.Submit(context.Background(), validInput())
	var classified *protocol.Error
	if !errors.As(err, &classified) {
		t.Fatalf("error = %v", err)
	}
	if classified.Code != CodeWriteFailed || classified.Category != protocol.CategoryOperational {
		t.Fatalf("error = %+v", classified)
	}
	if classified.Details["reason"] != "EACCES" {
		t.Fatalf("reason = %v, want EACCES (details %+v)", classified.Details["reason"], classified.Details)
	}
	if _, err := os.Stat(filepath.Join(home, ".w2x")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unwritable home produced state: %v", err)
	}
}

// TestSubmitBusyAfterWaitBudget 覆盖通用锁等待预算用尽后的失败语义。
//
// 预算锁由本进程的另一条获取路径持有（不同的 fd，因此 flock 冲突），提交方必须等满 lock 的预算后
// 报 FEEDBACK_WRITE_FAILED/LOCK_BUSY，并带上 lockReason=QUEUE_GATE_BUSY 与 waitedMs；闸门文件是
// 通用实现的 `locks/.gates/<hash>.gate`（0600 普通文件），feedback 不再有专用闸门。
func TestSubmitBusyAfterWaitBudget(t *testing.T) {
	store, home := newTestStore(t, nil)
	// 把注入的 Locker 预算收敛到 200ms：断言的是“等满预算”，预算长短不是被测语义。
	locker, err := lock.New(lock.Options{
		Paths:      store.paths,
		Clock:      fixedClock{now: testTime},
		Identity:   testIdentity{comparator: process.New(process.Options{Platform: "linux"})},
		PID:        os.Getpid(),
		WaitBudget: 200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("lock.New: %v", err)
	}
	store.locker = locker
	holder, err := locker.Acquire(storage.FeedbackBudgetLockResource(), lock.OperationFeedbackSubmit,
		"10000000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatalf("hold budget lock: %v", err)
	}
	defer func() {
		if release := locker.Release(holder); !release.Released {
			t.Fatalf("release holder = %+v", release)
		}
	}()

	start := time.Now()
	_, _, submitErr := store.Submit(context.Background(), validInput())
	elapsed := time.Since(start)
	var classified *protocol.Error
	if !errors.As(submitErr, &classified) {
		t.Fatalf("Submit error = %v", submitErr)
	}
	if classified.Code != CodeWriteFailed || classified.Details["reason"] != "LOCK_BUSY" {
		t.Fatalf("error = %+v", classified)
	}
	if classified.Details["lockCode"] != lock.CodeLocked ||
		classified.Details["lockReason"] != "QUEUE_GATE_BUSY" {
		t.Fatalf("lock details = %+v", classified.Details)
	}
	if _, ok := classified.Details["waitedMs"]; !ok {
		t.Fatalf("waitedMs missing from %+v", classified.Details)
	}
	if elapsed < 150*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("submit returned after %v, want it bounded by the injected 200ms budget", elapsed)
	}

	// 通用闸门文件必须存在且是 0600 普通文件；旧 feedback 专用闸门文件不应再被创建。
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	gatePath, err := paths.LockGateFile(storage.FeedbackBudgetLockResource())
	if err != nil {
		t.Fatalf("LockGateFile: %v", err)
	}
	info, err := os.Lstat(gatePath)
	if err != nil {
		t.Fatalf("lstat gate: %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("gate mode = %v, want regular 0600", info.Mode())
	}
	if _, err := os.Lstat(filepath.Join(paths.LocksRoot(), "feedback-budget.gate")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("legacy feedback gate file still exists: %v", err)
	}
}

// TestSubmitRetriesWhileBudgetLockIsBusy 覆盖瞬时锁竞争的有限重试。
func TestSubmitRetriesWhileBudgetLockIsBusy(t *testing.T) {
	store, _ := newTestStore(t, nil)
	handle, err := store.locker.Acquire(storage.FeedbackBudgetLockResource(), lock.OperationFeedbackSubmit,
		"10000000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatalf("hold lock: %v", err)
	}
	done := make(chan struct{})
	var receipt Receipt
	var submitErr error
	go func() {
		defer close(done)
		receipt, _, submitErr = store.Submit(context.Background(), validInput())
	}()
	// 给提交方一个稳定的“先 busy、再成功”窗口；重试上限是 2 秒，远大于这里的 30ms。
	time.Sleep(30 * time.Millisecond)
	if result := store.locker.Release(handle); !result.Released {
		t.Fatalf("release held lock: %+v", result)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Submit did not finish after the lock was released")
	}
	if submitErr != nil || !receipt.Stored {
		t.Fatalf("Submit = %+v, %v", receipt, submitErr)
	}
}

// TestSubmitConcurrentFiveRecords 覆盖 5 个并发提交得到 5 个不同 ID 与 5 个文件。
func TestSubmitConcurrentFiveRecords(t *testing.T) {
	store, _ := newTestStore(t, nil)
	const writers = 5
	var wait sync.WaitGroup
	wait.Add(writers)
	receipts := make([]Receipt, writers)
	errs := make([]error, writers)
	for index := 0; index < writers; index++ {
		index := index
		go func() {
			defer wait.Done()
			receipt, _, err := store.Submit(context.Background(), validInput())
			receipts[index], errs[index] = receipt, err
		}()
	}
	wait.Wait()
	seen := map[string]bool{}
	for index := 0; index < writers; index++ {
		if errs[index] != nil {
			t.Fatalf("writer %d: %v (details %+v)", index, errs[index], protocol.FromError(errs[index]).Details)
		}
		if !receipts[index].Stored || receipts[index].FeedbackID == "" {
			t.Fatalf("writer %d receipt = %+v", index, receipts[index])
		}
		if seen[receipts[index].FeedbackID] {
			t.Fatalf("duplicate feedbackId %q", receipts[index].FeedbackID)
		}
		seen[receipts[index].FeedbackID] = true
		if _, err := os.Stat(receipts[index].Path); err != nil {
			t.Fatalf("record %d missing: %v", index, err)
		}
	}
	entries, err := os.ReadDir(filepath.Dir(receipts[0].Path))
	if err != nil {
		t.Fatalf("read feedback dir: %v", err)
	}
	if len(entries) != writers {
		t.Fatalf("feedback files = %d, want %d", len(entries), writers)
	}
}

// TestNewProductionWiring 用真实构造函数装配，并走到预算锁的第一次调用。
//
// 前半段不依赖 /bin/ps：只构造真实 store 并断言关键依赖非 nil。真正提交需要真实进程身份，
// 沙箱禁止执行 /bin/ps 时按环境能力跳过，不在测试里替换生产身份实现。
func TestNewProductionWiring(t *testing.T) {
	home := t.TempDir()
	store, err := New(Options{Home: home})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if store.paths.Root() != filepath.Join(home, ".w2x", "go-v1") {
		t.Fatalf("paths root = %q", store.paths.Root())
	}
	if store.locker == nil || store.clock == nil || store.newID == nil || store.writeFile == nil {
		t.Fatalf("store has a nil dependency: %+v", store)
	}
	if store.maxStoreBytes != MaxStoreBytes {
		t.Fatalf("maxStoreBytes = %d", store.maxStoreBytes)
	}
	observation := process.New(process.Options{}).Observe(os.Getpid())
	if observation.Status != process.StatusLive {
		t.Skipf("platform process identity is unavailable in this environment (%+v); "+
			"真实身份下的提交由宿主机验证", observation)
	}
	receipt, _, err := store.Submit(context.Background(), validInput())
	if err != nil {
		t.Fatalf("Submit with the production locker: %v", err)
	}
	if !receipt.Stored {
		t.Fatalf("receipt = %+v", receipt)
	}
}

// assertMode 断言路径权限。
func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %o, want %o", path, got, want)
	}
}
