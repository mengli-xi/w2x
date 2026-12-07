package definition

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/config/store"
	"w2x/internal/session"
	"w2x/internal/storage/lock"
)

// TestCreateRecordProjectsDefinition 覆盖 create 的投影与初始 revision。
func TestCreateRecordProjectsDefinition(t *testing.T) {
	h := newHarness(t, stoppedState())
	created, warnings, err := h.useCase.CreateRecord(context.Background(), CreateRecordInput{Name: "login"})
	if err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	if !created.Changed || created.Record.Name != "login" || created.Record.CurrentRulesRevision != 0 ||
		created.Record.RoundCount != 0 || created.Record.ActiveRoundID != nil || created.Record.LastRoundID != nil {
		t.Fatalf("created = %+v", created)
	}
	if created.Record.SessionID != testSessionID || len(warnings) != 0 {
		t.Fatalf("created = %+v warnings = %+v", created, warnings)
	}
	// Record 定义必须能用 record 命令面读回，且 Rule HEAD 是 idle。
	snapshot, err := h.store.ReadRecordSnapshot(testSessionID, "login")
	if err != nil || snapshot == nil {
		t.Fatalf("ReadRecordSnapshot = %+v, %v", snapshot, err)
	}
	if snapshot.Current.Head.ActiveRound != nil || snapshot.Current.Head.Desired != (store.ContentRevision{}) {
		t.Fatalf("head = %+v", snapshot.Current.Head)
	}
	// 重复名称是冲突，不是幂等成功。
	if _, _, err := h.useCase.CreateRecord(context.Background(), CreateRecordInput{Name: "login"}); err == nil {
		t.Fatal("duplicate Record name was accepted")
	} else {
		assertCode(t, err, store.CodeRecordNameInUse)
	}
	h.requireNoMaterialization()
}

// TestCreateRecordRejectsInvalidNamesBeforeLock 覆盖 name 文法。
func TestCreateRecordRejectsInvalidNamesBeforeLock(t *testing.T) {
	h := newHarness(t, stoppedState())
	for _, name := range []string{"", "Login", "under_score", "33333333-3333-4333-8333-333333333333"} {
		if _, _, err := h.useCase.CreateRecord(context.Background(), CreateRecordInput{Name: name}); err == nil {
			t.Fatalf("invalid Record name %q was accepted", name)
		} else {
			assertCode(t, err, "RECORD_NAME_INVALID")
		}
	}
	if h.locker.acquires != 0 {
		t.Fatalf("invalid names took the lock %d times", h.locker.acquires)
	}
}

// TestCreateRecordEnforcesPerSessionLimit 覆盖 256 个 Record 的上限与零副作用。
func TestCreateRecordEnforcesPerSessionLimit(t *testing.T) {
	h := newHarness(t, stoppedState())
	useCase, err := New(Deps{
		States: h.states, Locks: h.locker, Store: h.store, Materializer: h.materializer,
		Runtime: h.runtime, Targets: h.targets, Clock: session.SystemClock{},
		NewUUID: func() (string, error) { return testOperationID, nil }, Files: h.files,
		Limits: Limits{RecordsPerSession: 1},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, _, err := useCase.CreateRecord(context.Background(), CreateRecordInput{Name: "login"}); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	if _, _, err := useCase.CreateRecord(context.Background(), CreateRecordInput{Name: "checkout"}); err == nil {
		t.Fatal("Record limit was ignored")
	} else {
		assertCode(t, err, CodeRecordLimitExceeded)
	}
	if snapshot, err := h.store.ReadRecordSnapshot(testSessionID, "checkout"); err != nil || snapshot != nil {
		t.Fatalf("rejected create left state behind: %+v, %v", snapshot, err)
	}
}

// TestRemoveRecordRequiresForceForHistory 覆盖 --force 与 name 立即复用。
func TestRemoveRecordRequiresForceForHistory(t *testing.T) {
	h := newHarness(t, stoppedState())
	ctx := context.Background()
	if _, _, err := h.useCase.CreateRecord(ctx, CreateRecordInput{Name: "login"}); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	// 定义里记录一条 Round 历史（Round 账本属于后续包，这里只验证定义面的准入）。
	writeRecordDefinition(t, h, store.RecordDefinition{
		SchemaVersion: 1, SessionID: testSessionID, Name: "login",
		CreatedAt: "2026-01-01T00:00:00.000Z", UpdatedAt: "2026-01-01T00:00:01.000Z",
		Revision: 1, NextSequence: 2, RoundCount: 1, LastRoundID: stringPtr("33333333-3333-4333-8333-333333333333"),
	})
	if _, _, err := h.useCase.RemoveRecord(ctx, RemoveRecordInput{Name: "login"}); err == nil {
		t.Fatal("Record with history was removed without --force")
	} else {
		assertCode(t, err, CodeRecordHasRounds)
		assertDetail(t, err, "roundCount", 1)
	}
	removed, warnings, err := h.useCase.RemoveRecord(ctx, RemoveRecordInput{Name: "login", Force: true})
	if err != nil {
		t.Fatalf("RemoveRecord --force: %v", err)
	}
	if !removed.Changed || removed.DeletedRounds != 1 || removed.Record.Name != "login" {
		t.Fatalf("removed = %+v", removed)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %+v", warnings)
	}
	if snapshot, err := h.store.ReadRecordSnapshot(testSessionID, "login"); err != nil || snapshot != nil {
		t.Fatalf("removed Record is still readable: %+v, %v", snapshot, err)
	}
	// name 立即可复用。
	if _, _, err := h.useCase.CreateRecord(ctx, CreateRecordInput{Name: "login"}); err != nil {
		t.Fatalf("reuse after remove: %v", err)
	}
	// 删除不存在的 Record 是 RECORD_NOT_FOUND。
	if _, _, err := h.useCase.RemoveRecord(ctx, RemoveRecordInput{Name: "checkout"}); err == nil {
		t.Fatal("removing a missing Record was accepted")
	} else {
		assertCode(t, err, store.CodeRecordNotFound)
	}
}

// TestRemoveRecordRejectsActiveRecordEvenWithForce 覆盖 active Record 的保护。
func TestRemoveRecordRejectsActiveRecordEvenWithForce(t *testing.T) {
	h := newHarness(t, activeRoundState())
	ctx := context.Background()
	h.mustCreateRecord("login")
	if _, _, err := h.useCase.RemoveRecord(ctx, RemoveRecordInput{Name: "login", Force: true}); err == nil {
		t.Fatal("active Record was removed with --force")
	} else {
		assertCode(t, err, CodeRecordActive)
	}
	if snapshot, err := h.store.ReadRecordSnapshot(testSessionID, "login"); err != nil || snapshot == nil {
		t.Fatalf("active Record was deleted: %+v, %v", snapshot, err)
	}
}

// TestListAndStatusProjectRecords 覆盖 list 排序与 status 的空 Round 形状。
func TestListAndStatusProjectRecords(t *testing.T) {
	h := newHarness(t, stoppedState())
	ctx := context.Background()
	for _, name := range []string{"login", "checkout"} {
		if _, _, err := h.useCase.CreateRecord(ctx, CreateRecordInput{Name: name}); err != nil {
			t.Fatalf("CreateRecord %s: %v", name, err)
		}
	}
	items, warnings, err := h.useCase.ListRecords(ctx)
	if err != nil {
		t.Fatalf("ListRecords: %v", err)
	}
	if len(items) != 2 || items[0].Record.Name != "checkout" || items[1].Record.Name != "login" ||
		items[0].ItemType != "record" || len(warnings) != 0 {
		t.Fatalf("items = %+v warnings = %+v", items, warnings)
	}
	status, warnings, err := h.useCase.StatusRecord(ctx, RecordStatusInput{Name: "login"})
	if err != nil {
		t.Fatalf("StatusRecord: %v", err)
	}
	if status.ActiveRound != nil || status.LastRound != nil || status.Record.Name != "login" ||
		status.Record.CurrentRulesRevision != 0 || len(warnings) != 0 {
		t.Fatalf("status = %+v warnings = %+v", status, warnings)
	}
	if _, _, err := h.useCase.StatusRecord(ctx, RecordStatusInput{Name: "absent"}); err == nil {
		t.Fatal("status of a missing Record was accepted")
	} else {
		assertCode(t, err, store.CodeRecordNotFound)
	}
}

// TestStatusFailsClosedWhenRoundLedgerCannotBeRead 覆盖“有历史但本版本读不到账本”。
func TestStatusFailsClosedWhenRoundLedgerCannotBeRead(t *testing.T) {
	h := newHarness(t, stoppedState())
	h.mustCreateRecord("login")
	writeRecordDefinition(t, h, store.RecordDefinition{
		SchemaVersion: 1, SessionID: testSessionID, Name: "login",
		CreatedAt: "2026-01-01T00:00:00.000Z", UpdatedAt: "2026-01-01T00:00:01.000Z",
		Revision: 1, NextSequence: 2, RoundCount: 1, LastRoundID: stringPtr("33333333-3333-4333-8333-333333333333"),
	})
	if _, _, err := h.useCase.StatusRecord(context.Background(), RecordStatusInput{Name: "login"}); err == nil {
		t.Fatal("status lied about a Record with Round history")
	} else {
		assertCode(t, err, CodeRoundStateInvalid)
		assertDetail(t, err, "reasonCode", "ROUND_LEDGER_UNAVAILABLE")
	}
	// list 只投影定义，仍能如实报告 roundCount。
	items, _, err := h.useCase.ListRecords(context.Background())
	if err != nil {
		t.Fatalf("ListRecords: %v", err)
	}
	if len(items) != 1 || items[0].Record.RoundCount != 1 || items[0].Record.LastRoundID == nil {
		t.Fatalf("items = %+v", items)
	}
}

// TestRecordScopeRejectsNonIdleHead 覆盖 Record HEAD 出现 activeRound 时的 fail closed。
func TestRecordScopeRejectsNonIdleHead(t *testing.T) {
	h := newHarness(t, stoppedState())
	ctx := context.Background()
	h.mustCreateRecord("login")
	h.withLock(lock.OperationRecordMutate, func(handle *lock.Handle) {
		current, err := h.store.ReadRecordCurrent(testSessionID, "login")
		if err != nil || current == nil {
			t.Fatalf("ReadRecordCurrent = %+v, %v", current, err)
		}
		head := current.Head
		materialized := head.Desired
		head.ActiveRound = &store.RecordActiveRound{
			RoundID: "33333333-3333-4333-8333-333333333333", Materialized: &materialized,
		}
		if err := h.store.PublishRecordHead(testSessionID, "login", head, handle); err != nil {
			t.Fatalf("PublishRecordHead: %v", err)
		}
	})
	record := "login"
	for _, run := range []func() error{
		func() error {
			_, _, err := h.useCase.StatusRecord(ctx, RecordStatusInput{Name: "login"})
			return err
		},
		func() error {
			_, _, err := h.useCase.ListRules(ctx, ListRulesInput{RecordName: &record})
			return err
		},
		func() error {
			_, _, err := h.useCase.ListValues(ctx, ListValuesInput{RecordName: &record})
			return err
		},
	} {
		if err := run(); err == nil {
			t.Fatal("non-idle Record HEAD was accepted")
		} else {
			assertCode(t, err, store.CodeCanonicalStateInvalid)
		}
	}
}

// TestRecordTextRenderers 锁定 text 输出形状。
func TestRecordTextRenderers(t *testing.T) {
	summary := RecordSummary{Name: "login", CurrentRulesRevision: 2, RoundCount: 3}
	if RenderRecordCreateText(RecordCreateData{Changed: true, Record: summary}) !=
		"Record created: login\nRules revision: 2\n" {
		t.Fatal("create text changed")
	}
	if RenderRecordRemoveText(RecordRemoveData{Changed: true, Record: summary, DeletedRounds: 3}) !=
		"Record removed: login\nDeleted rounds: 3\n" {
		t.Fatal("remove text changed")
	}
	if RenderRecordStatusText(RecordStatusData{Record: summary}) !=
		"Record: login\nLifecycle: idle\nRules revision: 2\nRounds: 3\n" {
		t.Fatal("status text changed")
	}
	if RenderRecordListText(RecordListItem{ItemType: "record", Record: summary}) !=
		"Record: login\nRules revision: 2\nRounds: 3\n" {
		t.Fatal("list text changed")
	}
}

// writeRecordDefinition 直接替换 record.json（模拟 Round 包发布的历史事实）。
func writeRecordDefinition(t *testing.T, h *harness, definition store.RecordDefinition) {
	t.Helper()
	path := filepath.Join(h.paths.SessionsRoot(), testSessionID, "records", definition.Name, "record.json")
	document, err := json.Marshal(definition)
	if err != nil {
		t.Fatalf("marshal definition: %v", err)
	}
	if err := os.WriteFile(path, append(document, '\n'), 0o600); err != nil {
		t.Fatalf("write record definition: %v", err)
	}
	// 文件必须仍是 w2x owned 的私有文件。
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("record definition is not a regular file: %v, %v", info, err)
	}
}
