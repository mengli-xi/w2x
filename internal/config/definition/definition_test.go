package definition

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage/lock"
)

// TestNewRequiresEveryDependency 覆盖构造期 fail closed。
func TestNewRequiresEveryDependency(t *testing.T) {
	base := newHarness(t, stoppedState())
	valid := Deps{
		States: base.states, Locks: base.locker, Store: base.store,
		Materializer: base.materializer, Runtime: base.runtime, Targets: base.targets,
	}
	cases := map[string]func(*Deps){
		"states":       func(d *Deps) { d.States = nil },
		"locks":        func(d *Deps) { d.Locks = nil },
		"store":        func(d *Deps) { d.Store = nil },
		"materializer": func(d *Deps) { d.Materializer = nil },
		"runtime":      func(d *Deps) { d.Runtime = nil },
		"targets":      func(d *Deps) { d.Targets = nil },
	}
	for name, mutate := range cases {
		deps := valid
		mutate(&deps)
		if _, err := New(deps); err == nil {
			t.Fatalf("missing %s was accepted", name)
		}
	}
	// 可选依赖补默认值。
	useCase, err := New(valid)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if useCase.deps.Clock == nil || useCase.deps.NewUUID == nil || useCase.deps.Files == nil {
		t.Fatalf("defaults were not applied: %+v", useCase.deps)
	}
	if useCase.deps.Limits.RecordsPerSession != DefaultLimits().RecordsPerSession {
		t.Fatalf("limits = %+v", useCase.deps.Limits)
	}
}

// TestLimitDefaults 覆盖 Record 上限的零值补齐。
func TestLimitDefaults(t *testing.T) {
	if got := (Limits{}).withDefaults().RecordsPerSession; got != 256 {
		t.Fatalf("default RecordsPerSession = %d", got)
	}
	if got := (Limits{RecordsPerSession: 3}).withDefaults().RecordsPerSession; got != 3 {
		t.Fatalf("explicit RecordsPerSession = %d", got)
	}
}

// TestOSFilesReadsOnlyRegularFiles 覆盖生产文件读取端口。
func TestOSFilesReadsOnlyRegularFiles(t *testing.T) {
	files := OSFiles{}
	directory := t.TempDir()
	regular := filepath.Join(directory, "rules.json")
	if err := os.WriteFile(regular, []byte(`{"one":"value"}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	data, err := files.Read(regular, 1024)
	if err != nil || string(data) != `{"one":"value"}` {
		t.Fatalf("Read = %q, %v", data, err)
	}
	if _, err := files.Read(regular, 4); !errors.Is(err, ErrInputFileTooLarge) {
		t.Fatalf("oversized read = %v", err)
	}
	link := filepath.Join(directory, "link.json")
	if err := os.Symlink(regular, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	for _, path := range []string{link, directory, filepath.Join(directory, "absent")} {
		if _, err := files.Read(path, 1024); err == nil {
			t.Fatalf("%s was accepted", path)
		} else {
			typed := protocol.FromError(err)
			if typed == nil || typed.Code != protocol.CodeArgumentInvalid {
				t.Fatalf("%s: error = %v", path, err)
			}
		}
	}
}

// TestApplyRulesReportsFileErrors 覆盖 apply 文件缺失与超限的公开错误。
func TestApplyRulesReportsFileErrors(t *testing.T) {
	h := newHarness(t, stoppedState())
	useCase := h.useCaseWithFiles(OSFiles{})
	ctx := context.Background()
	if _, _, err := useCase.ApplyRules(ctx, ApplyRulesInput{File: filepath.Join(t.TempDir(), "absent.json")}); err == nil {
		t.Fatal("missing apply file was accepted")
	} else {
		assertCode(t, err, protocol.CodeArgumentInvalid)
	}
	big := filepath.Join(t.TempDir(), "big.json")
	if err := os.WriteFile(big, []byte(`{"one":"`+string(make([]byte, 2*1024*1024))+`"}`), 0o600); err != nil {
		t.Fatalf("write big file: %v", err)
	}
	if _, _, err := useCase.ApplyRules(ctx, ApplyRulesInput{File: big}); err == nil {
		t.Fatal("oversized apply file was accepted")
	} else {
		assertCode(t, err, "RULE_LIMIT_EXCEEDED")
	}
	invalid := filepath.Join(t.TempDir(), "invalid.json")
	if err := os.WriteFile(invalid, []byte(`[1,2]`), 0o600); err != nil {
		t.Fatalf("write invalid file: %v", err)
	}
	if _, _, err := useCase.ApplyRules(ctx, ApplyRulesInput{File: invalid}); err == nil {
		t.Fatal("non-object apply file was accepted")
	} else {
		assertCode(t, err, protocol.CodeArgumentInvalid)
	}
	if h.locker.acquires != 0 {
		t.Fatalf("invalid input took the lock %d times", h.locker.acquires)
	}
}

// TestTargetResolutionErrorIsPropagated 覆盖 Targets 解析错误直接透传。
func TestTargetResolutionErrorIsPropagated(t *testing.T) {
	h := newHarness(t, stoppedState())
	want := protocol.NewError(protocol.CategoryOperational, session.CodeTargetRequired,
		"No session target was provided or attached", nil)
	h.targets.resolveErr = want
	if _, _, err := h.useCase.ListRules(context.Background(), ListRulesInput{}); err == nil {
		t.Fatal("missing target was not reported")
	} else {
		assertCode(t, err, session.CodeTargetRequired)
	}
	if _, _, err := h.useCase.AddRule(context.Background(), AddRuleInput{Name: "ppe", Rule: "v"}); err == nil {
		t.Fatal("missing target was not reported for a mutation")
	} else {
		assertCode(t, err, session.CodeTargetRequired)
	}
}

// TestFinishCleanupObligationOnRecordScope 覆盖 Record scope 的退休义务收尾。
func TestFinishCleanupObligationOnRecordScope(t *testing.T) {
	h := newHarness(t, stoppedState())
	ctx := context.Background()
	if _, _, err := h.useCase.CreateRecord(ctx, CreateRecordInput{Name: "login"}); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	record := "login"
	// 先写入一条 Value，让 desired 指向快照 1。
	if _, _, err := h.useCase.AddValue(ctx, AddValueInput{Name: "flags", Content: value("on"), RecordName: &record}); err != nil {
		t.Fatalf("AddValue: %v", err)
	}
	h.withLock(lock.OperationRecordMutate, func(handle *lock.Handle) {
		current, err := h.store.ReadRecordCurrent(testSessionID, "login")
		if err != nil || current == nil {
			t.Fatalf("ReadRecordCurrent = %+v, %v", current, err)
		}
		head := current.Head
		head.ValueCleanupPending = []int{0}
		if err := h.store.PublishRecordHead(testSessionID, "login", head, handle); err != nil {
			t.Fatalf("PublishRecordHead: %v", err)
		}
	})
	result, _, err := h.useCase.UpdateValue(ctx, UpdateValueInput{Name: "flags", Content: value("on"), RecordName: &record})
	if err != nil {
		t.Fatalf("UpdateValue: %v", err)
	}
	if result.Changed {
		t.Fatalf("result = %+v", result)
	}
	current, err := h.store.ReadRecordCurrent(testSessionID, "login")
	if err != nil || current == nil {
		t.Fatalf("ReadRecordCurrent = %+v, %v", current, err)
	}
	if len(current.Head.ValueCleanupPending) != 0 {
		t.Fatalf("Record cleanup obligation was not finished: %+v", current.Head)
	}
}
