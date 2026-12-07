package definition

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"w2x/internal/config/materialize"
	"w2x/internal/config/rules"
	"w2x/internal/config/store"
	"w2x/internal/config/values"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage/lock"
)

// TestApplyReplaceMergeAndEmpty 覆盖 apply 的三种整批语义与内容幂等。
func TestApplyReplaceMergeAndEmpty(t *testing.T) {
	h := newHarness(t, stoppedState())
	ctx := context.Background()
	h.files.files["replace.json"] = `{"mock-login":"*/api/login reqHeaders://x-test-stage=login\n*/api/login statusCode://500",` +
		`"ppe":"*/api/* reqHeaders://x-env=ppe"}`

	applied, warnings, err := h.useCase.ApplyRules(ctx, ApplyRulesInput{File: "replace.json"})
	if err != nil {
		t.Fatalf("ApplyRules: %v", err)
	}
	if !applied.Changed || applied.Revision != 1 || applied.RuleCount != 2 || applied.Scope != "session" {
		t.Fatalf("applied = %+v", applied)
	}
	if applied.Changes != (RuleChanges{Added: 2}) {
		t.Fatalf("changes = %+v", applied.Changes)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v", warnings)
	}
	// stopped Session 只推进本地 desired，不访问 Whistle。
	h.requireNoMaterialization()

	h.files.files["empty.json"] = `{}`
	cleared, _, err := h.useCase.ApplyRules(ctx, ApplyRulesInput{File: "empty.json"})
	if err != nil {
		t.Fatalf("apply empty: %v", err)
	}
	if !cleared.Changed || cleared.RuleCount != 0 || cleared.Changes != (RuleChanges{Removed: 2}) {
		t.Fatalf("cleared = %+v", cleared)
	}
	merged, _, err := h.useCase.ApplyRules(ctx, ApplyRulesInput{File: "empty.json", Merge: true})
	if err != nil {
		t.Fatalf("merge empty: %v", err)
	}
	if merged.Changed || merged.Revision != cleared.Revision {
		t.Fatalf("merge empty must be a no-op: %+v", merged)
	}
	// 多行 value 必须按原样保留在 show/list 里。
	if _, _, err := h.useCase.ApplyRules(ctx, ApplyRulesInput{File: "replace.json"}); err != nil {
		t.Fatalf("re-apply: %v", err)
	}
	shown, _, err := h.useCase.ShowRule(ctx, ShowRuleInput{Name: "mock-login"})
	if err != nil {
		t.Fatalf("ShowRule: %v", err)
	}
	want := "*/api/login reqHeaders://x-test-stage=login\n*/api/login statusCode://500"
	if shown.Value != want || shown.Revision != 3 || shown.Scope != "session" {
		t.Fatalf("shown = %+v", shown)
	}
	items, _, err := h.useCase.ListRules(ctx, ListRulesInput{})
	if err != nil {
		t.Fatalf("ListRules: %v", err)
	}
	if len(items) != 2 || items[0].Name != "mock-login" || items[1].Name != "ppe" {
		t.Fatalf("items = %+v", items)
	}
}

// TestIdleRecordScopeNeverTouchesWhistle 覆盖 idle Record 的本地定义修改。
func TestIdleRecordScopeNeverTouchesWhistle(t *testing.T) {
	h := newHarness(t, runningState())
	ctx := context.Background()
	h.mustCreateRecord("login")
	record := "login"
	added, _, err := h.useCase.AddRule(ctx, AddRuleInput{
		Name: "login-env", Rule: "*/api/login reqHeaders://x-record=1", RecordName: &record,
	})
	if err != nil {
		t.Fatalf("AddRule: %v", err)
	}
	if !added.Changed || added.Scope != "record" || added.RecordName != "login" || added.Revision != 1 {
		t.Fatalf("added = %+v", added)
	}
	updated, _, err := h.useCase.UpdateRule(ctx, UpdateRuleInput{
		Name: "login-env", Rule: "*/api/login reqHeaders://x-record=1", RecordName: &record,
	})
	if err != nil {
		t.Fatalf("UpdateRule: %v", err)
	}
	if updated.Changed || updated.Revision != 1 {
		t.Fatalf("identical update must be a no-op: %+v", updated)
	}
	removed, _, err := h.useCase.RemoveRule(ctx, RemoveRuleInput{Name: "login-env", RecordName: &record})
	if err != nil {
		t.Fatalf("RemoveRule: %v", err)
	}
	if !removed.Changed || removed.Revision != 2 || removed.RuleCount != 0 {
		t.Fatalf("removed = %+v", removed)
	}
	cleared, _, err := h.useCase.ClearRules(ctx, ClearRulesInput{RecordName: &record})
	if err != nil {
		t.Fatalf("ClearRules: %v", err)
	}
	if cleared.Changed || cleared.Revision != 2 {
		t.Fatalf("clear on an empty scope must be a no-op: %+v", cleared)
	}
	h.requireNoMaterialization()
}

// TestNoOpMutationStillEnforcesConflictsAndMissingNames 覆盖 no-op 不绕过 CRUD 前置条件。
func TestNoOpMutationStillEnforcesConflictsAndMissingNames(t *testing.T) {
	h := newHarness(t, stoppedState())
	ctx := context.Background()
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "ppe", Rule: "*/api/* reqHeaders://x-env=ppe"}); err != nil {
		t.Fatalf("AddRule: %v", err)
	}
	updated, _, err := h.useCase.UpdateRule(ctx, UpdateRuleInput{Name: "ppe", Rule: "*/api/* reqHeaders://x-env=ppe"})
	if err != nil {
		t.Fatalf("UpdateRule: %v", err)
	}
	if updated.Changed || updated.Revision != 1 || updated.Changes != (RuleChanges{}) {
		t.Fatalf("updated = %+v", updated)
	}
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "ppe", Rule: "same"}); err == nil {
		t.Fatal("duplicate add was accepted")
	} else {
		assertCode(t, err, rules.CodeAlreadyExists)
	}
	if _, _, err := h.useCase.UpdateRule(ctx, UpdateRuleInput{Name: "missing", Rule: "value"}); err == nil {
		t.Fatal("missing update was accepted")
	} else {
		assertCode(t, err, rules.CodeNotFound)
	}
	if _, _, err := h.useCase.RemoveRule(ctx, RemoveRuleInput{Name: "missing"}); err == nil {
		t.Fatal("missing remove was accepted")
	} else {
		assertCode(t, err, rules.CodeNotFound)
	}
	if _, _, err := h.useCase.ShowRule(ctx, ShowRuleInput{Name: "missing"}); err == nil {
		t.Fatal("missing show was accepted")
	} else {
		assertCode(t, err, rules.CodeNotFound)
	}
}

// TestRulesMutationValidatesInputBeforePendingReconcile 覆盖“非法输入优先于 pending 收敛”。
func TestRulesMutationValidatesInputBeforePendingReconcile(t *testing.T) {
	h := newHarness(t, runningState())
	ctx := context.Background()
	// 先制造一个已知 pending：本地 revision 已推进但 materialized 仍是旧的。
	h.withLock(lock.OperationRulesMutate, func(handle *lock.Handle) {
		set, err := rules.NewSet([]rules.Rule{{Name: "pending", Value: "*/pending statusCode://201"}})
		if err != nil {
			t.Fatalf("rules.NewSet: %v", err)
		}
		if _, err := h.store.AppendSessionRules(testSessionID, set, store.RevisionMeta{
			Operation: store.OperationAdd, OperationID: testOperationID, CreatedAt: "2026-01-01T00:00:00.000Z",
		}, handle); err != nil {
			t.Fatalf("AppendSessionRules: %v", err)
		}
	})
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "INVALID", Rule: "value"}); err == nil {
		t.Fatal("invalid name was accepted")
	} else {
		assertCode(t, err, rules.CodeNameInvalid)
	}
	h.requireNoMaterialization()
}

// TestRunningMutationReconcilesBeforeMaterializing 覆盖 running Session 的物化顺序。
func TestRunningMutationReconcilesBeforeMaterializing(t *testing.T) {
	h := newHarness(t, runningState())
	ctx := context.Background()
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "ppe", Rule: "*/api/* reqHeaders://x-env=ppe"}); err != nil {
		t.Fatalf("AddRule: %v", err)
	}
	if len(h.materializer.calls) != 2 || h.materializer.calls[0] != "reconcile" ||
		h.materializer.calls[1] != "materialize" {
		t.Fatalf("calls = %v", h.materializer.calls)
	}
	if h.materializer.inputs[0].Port != testPort || h.materializer.inputs[0].SessionID != testSessionID {
		t.Fatalf("input = %+v", h.materializer.inputs[0])
	}
	// 内容 no-op 时只做 pending/drift 校验，不再写 Whistle。
	h.materializer.calls = nil
	if _, _, err := h.useCase.UpdateRule(ctx, UpdateRuleInput{Name: "ppe", Rule: "*/api/* reqHeaders://x-env=ppe"}); err != nil {
		t.Fatalf("UpdateRule: %v", err)
	}
	if len(h.materializer.calls) != 1 || h.materializer.calls[0] != "reconcile" {
		t.Fatalf("no-op calls = %v", h.materializer.calls)
	}
}

// TestRunningMutationSurfacesManagedDrift 覆盖 drift 只报告不修复。
func TestRunningMutationSurfacesManagedDrift(t *testing.T) {
	h := newHarness(t, runningState())
	ctx := context.Background()
	h.materializer.reconcileErr = protocol.NewError(protocol.CategoryOperational, "MANAGED_RULES_DIRTY",
		"drift", protocol.Object{"recoveryRequired": true})
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "ppe", Rule: "*/api/*"}); err == nil {
		t.Fatal("drift was ignored")
	} else {
		assertCode(t, err, "MANAGED_RULES_DIRTY")
	}
	if h.countCalls("materialize") != 0 {
		t.Fatalf("materialize ran despite drift: %v", h.materializer.calls)
	}
	// revision 不能因为 drift 就推进。
	current, err := h.store.ReadSessionCurrent(testSessionID)
	if err != nil {
		t.Fatalf("ReadSessionCurrent: %v", err)
	}
	if current.HasHead && current.Head.Desired.RulesRevision != 0 {
		t.Fatalf("head = %+v", current.Head)
	}
}

// TestReadsReportPendingWithoutRecovering 覆盖只读命令只报告 pending。
func TestReadsReportPendingWithoutRecovering(t *testing.T) {
	h := newHarness(t, runningState())
	ctx := context.Background()
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "pending", Rule: "*/pending statusCode://201"}); err != nil {
		t.Fatalf("AddRule: %v", err)
	}
	// 模拟 effect 未收敛：本地 desired 已推进，materialized 仍是 null。
	h.withLock(lock.OperationRulesMutate, func(handle *lock.Handle) {
		current, err := h.store.ReadSessionCurrent(testSessionID)
		if err != nil {
			t.Fatalf("ReadSessionCurrent: %v", err)
		}
		head := current.Head
		head.Materialized = nil
		if err := h.store.PublishSessionHead(testSessionID, head, handle); err != nil {
			t.Fatalf("PublishSessionHead: %v", err)
		}
	})
	h.materializer.calls = nil
	items, warnings, err := h.useCase.ListRules(ctx, ListRulesInput{})
	if err != nil {
		t.Fatalf("ListRules: %v", err)
	}
	if len(items) != 1 || len(warnings) != 1 || warnings[0].Code != WarningRecoveryRequired {
		t.Fatalf("items = %+v warnings = %+v", items, warnings)
	}
	if len(h.materializer.calls) != 0 {
		t.Fatalf("read repaired pending materialization: %v", h.materializer.calls)
	}
	shown, warnings, err := h.useCase.ShowRule(ctx, ShowRuleInput{Name: "pending"})
	if err != nil {
		t.Fatalf("ShowRule: %v", err)
	}
	if len(warnings) != 1 || warnings[0].Code != WarningRecoveryRequired || shown.Revision != 1 {
		t.Fatalf("shown = %+v warnings = %+v", shown, warnings)
	}
}

// TestRulesMutationCompletesValueCleanupOnNoOp 覆盖 no-op 仍完成持久化清理义务。
func TestRulesMutationCompletesValueCleanupOnNoOp(t *testing.T) {
	h := newHarness(t, stoppedState())
	ctx := context.Background()
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "ppe", Rule: "*/api/*"}); err != nil {
		t.Fatalf("AddRule: %v", err)
	}
	// 制造“上次崩溃留下了退休义务”的现场：desired 已指向快照 1，旧快照 0 仍待删除。
	h.withLock(lock.OperationRulesMutate, func(handle *lock.Handle) {
		set, err := values.NewSet([]values.Source{{Name: "flags", Value: "on",
			UpdatedAt: "2026-01-01T00:00:00.000Z"}})
		if err != nil {
			t.Fatalf("values.NewSet: %v", err)
		}
		if _, err := h.store.AppendSessionValues(testSessionID, set, store.RevisionMeta{
			Operation: store.OperationAdd, OperationID: testOperationID, CreatedAt: "2026-01-01T00:00:00.000Z",
		}, handle); err != nil {
			t.Fatalf("AppendSessionValues: %v", err)
		}
		current, err := h.store.ReadSessionCurrent(testSessionID)
		if err != nil {
			t.Fatalf("ReadSessionCurrent: %v", err)
		}
		head := current.Head
		head.ValueCleanupPending = []int{0}
		if err := h.store.PublishSessionHead(testSessionID, head, handle); err != nil {
			t.Fatalf("PublishSessionHead: %v", err)
		}
	})
	result, _, err := h.useCase.UpdateRule(ctx, UpdateRuleInput{Name: "ppe", Rule: "*/api/*"})
	if err != nil {
		t.Fatalf("UpdateRule: %v", err)
	}
	if result.Changed {
		t.Fatalf("result = %+v", result)
	}
	current, err := h.store.ReadSessionCurrent(testSessionID)
	if err != nil {
		t.Fatalf("ReadSessionCurrent: %v", err)
	}
	if len(current.Head.ValueCleanupPending) != 0 {
		t.Fatalf("cleanup obligation was not finished: %+v", current.Head)
	}
}

// TestNoOpMutationKeepsReconciledSessionHead 覆盖 no-op 收尾义务必须使用 reconcile 之后的最新 HEAD。
//
// 现场是“上次崩溃同时留下 valueCleanupPending 与待收敛的物化”：本次 mutation 内容不变，reconcile 会
// 先把 materialized 推进到 desired。收尾义务若重发 reconcile 之前读到的 HEAD，就会把那次推进写回旧值。
func TestNoOpMutationKeepsReconciledSessionHead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(h *harness) error
	}{
		{"rules", func(h *harness) error {
			_, _, err := h.useCase.UpdateRule(context.Background(),
				UpdateRuleInput{Name: "ppe", Rule: "*/api/*"})
			return err
		}},
		{"values", func(h *harness) error {
			_, _, err := h.useCase.UpdateValue(context.Background(),
				UpdateValueInput{Name: "flags", Content: value("on")})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, runningState())
			ctx := context.Background()
			if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "ppe", Rule: "*/api/*"}); err != nil {
				t.Fatalf("AddRule: %v", err)
			}
			if _, _, err := h.useCase.AddValue(ctx, AddValueInput{Name: "flags", Content: value("on")}); err != nil {
				t.Fatalf("AddValue: %v", err)
			}
			// 崩溃现场：desired={rules:1,values:1}，materialized 只到 {rules:0,values:1}，旧快照 0 待退休。
			// HEAD 直接落盘，因为 PublishSessionHead 会立刻完成这条退役义务。
			h.seedRawHead("", `{"schemaVersion":2,"desired":{"rulesRevision":1,"valuesRevision":1},`+
				`"materialized":{"rulesRevision":0,"valuesRevision":1},"valueCleanupPending":[0]}`)
			h.materializer.advance = func(input materialize.Input) error {
				current, err := h.store.ReadSessionCurrent(testSessionID)
				if err != nil {
					return err
				}
				head := current.Head
				head.Materialized = &head.Desired
				return h.store.PublishSessionHead(testSessionID, head, input.Lock)
			}
			if err := tc.mutate(h); err != nil {
				t.Fatalf("no-op mutation: %v", err)
			}
			current, err := h.store.ReadSessionCurrent(testSessionID)
			if err != nil {
				t.Fatalf("ReadSessionCurrent: %v", err)
			}
			if current.Head.Materialized == nil || !current.Head.Desired.Equal(*current.Head.Materialized) {
				t.Fatalf("reconciled materialized was overwritten: %+v", current.Head)
			}
			if len(current.Head.ValueCleanupPending) != 0 {
				t.Fatalf("cleanup obligation was not finished: %+v", current.Head)
			}
		})
	}
}

// TestNoOpMutationKeepsReconciledRecordHead 覆盖 active Record scope 的同一收尾义务。
//
// no-op mutation 在 Round 期间同样先跑 reconcile：Record HEAD 的 materialized 会被推进到 desired。
// 收尾义务必须发布这一份新 HEAD，而不是 mutation 开始时读到的旧快照。
func TestNoOpMutationKeepsReconciledRecordHead(t *testing.T) {
	h := newHarness(t, runningState())
	ctx := context.Background()
	record := "login"
	h.mustCreateRecord(record)
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{
		Name: "local", Rule: "* statusCode://202", RecordName: &record,
	}); err != nil {
		t.Fatalf("AddRule: %v", err)
	}
	if _, _, err := h.useCase.AddValue(ctx, AddValueInput{
		Name: "flags", Content: value("on"), RecordName: &record,
	}); err != nil {
		t.Fatalf("AddValue: %v", err)
	}
	started := h.startRound(t, record)
	h.mustActivateRecord(record, started.Round.ID)
	// 崩溃现场：Record HEAD 的 desired={rules:1,values:1}，materialized 只到 {rules:0,values:1}，旧快照 0 待退休。
	h.seedRawHead(record, `{"schemaVersion":2,"desired":{"rulesRevision":1,"valuesRevision":1},`+
		`"activeRound":{"roundId":"`+started.Round.ID+`","materialized":{"rulesRevision":0,"valuesRevision":1}},`+
		`"valueCleanupPending":[0]}`)
	h.materializer.recordAdvance = func(input materialize.RecordInput, _ string, _ bool) error {
		current, err := h.store.ReadRecordCurrent(testSessionID, record)
		if err != nil {
			return err
		}
		head := current.Head
		if head.ActiveRound == nil {
			return nil
		}
		materialized := head.Desired
		head.ActiveRound.Materialized = &materialized
		return h.store.PublishRecordHead(testSessionID, record, head, input.Lock)
	}
	result, _, err := h.useCase.UpdateValue(ctx, UpdateValueInput{
		Name: "flags", Content: value("on"), RecordName: &record,
	})
	if err != nil {
		t.Fatalf("UpdateValue: %v", err)
	}
	if result.Changed {
		t.Fatalf("identical content reported a change: %+v", result)
	}
	current, err := h.store.ReadRecordCurrent(testSessionID, record)
	if err != nil {
		t.Fatalf("ReadRecordCurrent: %v", err)
	}
	if current.Head.ActiveRound == nil || current.Head.ActiveRound.Materialized == nil ||
		!current.Head.Desired.Equal(*current.Head.ActiveRound.Materialized) {
		t.Fatalf("reconciled materialized was overwritten: %+v", current.Head)
	}
	if len(current.Head.ValueCleanupPending) != 0 {
		t.Fatalf("cleanup obligation was not finished: %+v", current.Head)
	}
}

// TestRulesMutationEnforcesDomainLimitsBeforeAnyEffect 覆盖 apply 文件、单 value 与 scope 数量上限。
func TestRulesMutationEnforcesDomainLimitsBeforeAnyEffect(t *testing.T) {
	h := newHarness(t, runningState())
	ctx := context.Background()
	// apply 文件上限：超过 2 MiB 的文件在读取阶段就被拒绝。
	h.files.files["huge.json"] = strings.Repeat("x", 2*1024*1024+1)
	if _, _, err := h.useCase.ApplyRules(ctx, ApplyRulesInput{File: "huge.json"}); err == nil {
		t.Fatal("oversized apply file was accepted")
	} else {
		assertCode(t, err, rules.CodeLimitExceeded)
		assertDetail(t, err, "limit", "applyFileBytes")
	}
	// 单 Rule value 上限：64 KiB。
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "large", Rule: strings.Repeat("x", 64*1024+1)}); err == nil {
		t.Fatal("oversized rule value was accepted")
	} else {
		assertCode(t, err, rules.CodeLimitExceeded)
		assertDetail(t, err, "limit", "valueBytes")
	}
	// 每 scope Rule 数量上限：256。
	var builder strings.Builder
	builder.WriteString("{")
	for index := 0; index < 257; index++ {
		if index > 0 {
			builder.WriteString(",")
		}
		builder.WriteString(fmt.Sprintf("\"r%03d\":\"v\"", index))
	}
	builder.WriteString("}")
	h.files.files["too-many.json"] = builder.String()
	if _, _, err := h.useCase.ApplyRules(ctx, ApplyRulesInput{File: "too-many.json"}); err == nil {
		t.Fatal("oversized RuleSet was accepted")
	} else {
		assertCode(t, err, rules.CodeLimitExceeded)
		assertDetail(t, err, "limit", "rulesPerScope")
	}
	// 任何一步失败都不能留下 revision 或 Whistle effect。
	h.requireNoMaterialization()
	current, err := h.store.ReadSessionCurrent(testSessionID)
	if err != nil {
		t.Fatalf("ReadSessionCurrent: %v", err)
	}
	if current.HasHead && current.Head.Desired.RulesRevision != 0 {
		t.Fatalf("head = %+v", current.Head)
	}
}

// TestRulesScopeRejectsMissingRecord 覆盖 `--record` 指向不存在的 Record。
func TestRulesScopeRejectsMissingRecord(t *testing.T) {
	h := newHarness(t, stoppedState())
	record := "missing"
	if _, _, err := h.useCase.AddRule(context.Background(), AddRuleInput{
		Name: "r", Rule: "value", RecordName: &record,
	}); err == nil {
		t.Fatal("mutation on a missing Record was accepted")
	} else {
		assertCode(t, err, store.CodeRecordNotFound)
	}
	if _, _, err := h.useCase.ListRules(context.Background(), ListRulesInput{RecordName: &record}); err == nil {
		t.Fatal("read of a missing Record was accepted")
	} else {
		assertCode(t, err, store.CodeRecordNotFound)
	}
}

// TestRulesScopeRejectsInvalidRecordName 覆盖空 `--record=` 与非法 name。
func TestRulesScopeRejectsInvalidRecordName(t *testing.T) {
	h := newHarness(t, stoppedState())
	for _, name := range []string{"", "Not-A-Name", "33333333-3333-4333-8333-333333333333"} {
		selection := name
		if _, _, err := h.useCase.ClearRules(context.Background(), ClearRulesInput{RecordName: &selection}); err == nil {
			t.Fatalf("invalid Record name %q was accepted", name)
		} else {
			assertCode(t, err, "RECORD_NAME_INVALID")
		}
	}
}

// TestActiveRoundScopeAdmission 覆盖 Round 期间的作用域准入（ADR 0017 R24）。
func TestActiveRoundScopeAdmission(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, activeRoundState())
	h.mustCreateRecord("login")
	h.mustCreateRecord("checkout")
	h.mustActivateRecord("login", activeRoundIDOf(t, h))
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "ppe", Rule: "*/api/*"}); err == nil {
		t.Fatal("Session scope mutation during an active Round was accepted")
	} else {
		assertCode(t, err, CodeSessionRulesLocked)
	}
	// 其他 idle Record 不受本轮影响：只写本地，不访问 Whistle。
	other := "checkout"
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "ppe", Rule: "*/api/*", RecordName: &other}); err != nil {
		t.Fatalf("idle Record mutation during another Record's Round: %v", err)
	}
	h.requireNoMaterialization()
	// active Record 的修改必须立即物化。
	record := "login"
	data, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "ppe", Rule: "*/api/*", RecordName: &record})
	if err != nil {
		t.Fatalf("active Record mutation: %v", err)
	}
	if data.Scope != "record" || data.RecordName != "login" || !data.Changed {
		t.Fatalf("data = %+v", data)
	}
	if h.countCalls("reconcile-record") != 1 || h.countCalls("materialize-record") != 1 {
		t.Fatalf("calls = %v, want record reconcile+materialize", h.materializer.calls)
	}
}

// TestActiveRecordRejectsMutationWhileCompleting 覆盖非 active phase 的 Record 修改。
func TestActiveRecordRejectsMutationWhileCompleting(t *testing.T) {
	state := activeRoundState()
	checkpoint := "record-rules-cleared"
	state.ActiveRound.Phase = session.RoundPhaseCompleting
	state.ActiveRound.CompletionCheckpoint = &checkpoint
	h := newHarness(t, state)
	h.mustCreateRecord("login")
	h.mustActivateRecord("login", activeRoundIDOf(t, h))
	record := "login"
	if _, _, err := h.useCase.AddRule(context.Background(),
		AddRuleInput{Name: "ppe", Rule: "*/api/*", RecordName: &record}); err == nil {
		t.Fatal("Record mutation during completing was accepted")
	} else {
		assertCode(t, err, CodeSessionBusy)
		assertDetail(t, err, "reasonCode", "ROUND_NOT_MUTABLE")
	}
	h.requireNoMaterialization()
}

// TestRebuildAdmission 覆盖 `rules rebuild` 的准入矩阵。
func TestRebuildAdmission(t *testing.T) {
	ctx := context.Background()
	stopped := newHarness(t, stoppedState())
	if _, _, err := stopped.useCase.RebuildRules(ctx); err == nil {
		t.Fatal("rebuild on a stopped Session was accepted")
	} else {
		assertCode(t, err, CodeSessionNotRunning)
	}
	active := newHarness(t, activeRoundState())
	if _, _, err := active.useCase.RebuildRules(ctx); err == nil {
		t.Fatal("rebuild with an active Round was accepted")
	} else {
		assertCode(t, err, CodeSessionBusy)
	}
	running := newHarness(t, runningState())
	running.materializer.rebuild = materializeResult(true, 2, 1)
	data, warnings, err := running.useCase.RebuildRules(ctx)
	if err != nil {
		t.Fatalf("RebuildRules: %v", err)
	}
	if data.Operation != "rebuild" || !data.Changed || data.CheckedCount != 2 ||
		data.RepairedCount != 1 || !data.Verified {
		t.Fatalf("data = %+v", data)
	}
	if len(warnings) != 0 || running.materializer.inputs[0].Port != testPort {
		t.Fatalf("warnings = %v input = %+v", warnings, running.materializer.inputs[0])
	}
}

// TestLifecycleAdmissionMatrix 覆盖定义命令的 lifecycle 准入。
func TestLifecycleAdmissionMatrix(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		state session.State
		code  string
	}{
		{
			name: "creation-commit-pending",
			state: &session.RunningState{
				Meta: runningState().Meta, Status: session.StatusRunning,
				CreationCommit: &session.CreationCommit{OperationID: testOperationID},
				ActiveRound:    nil,
			},
			code: CodeSessionCreationCommitPending,
		},
		{
			name: "creating",
			state: &session.CreatingState{
				Meta: runningState().Meta, Status: session.StatusCreating, Stage: session.StageReserved,
			},
			code: session.CodeCreationInProgress,
		},
		{
			name: "recovering-new",
			state: &session.RecoveringNewState{
				Meta: stoppedState().Meta, Status: session.StatusNeedsRecovery, Origin: "new",
			},
			code: CodeSessionNewRecoveryRequired,
		},
		{
			name:  "killing",
			state: &session.KillingState{Meta: stoppedState().Meta, Status: session.StatusKilling},
			code:  session.CodeKillInProgress,
		},
		{
			name:  "stopping",
			state: &session.StoppingState{Meta: stoppedState().Meta, Status: session.StatusStopping},
			code:  CodeSessionBusy,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			h := newHarness(t, testCase.state)
			if _, _, err := h.useCase.ListRules(ctx, ListRulesInput{}); err == nil {
				t.Fatal("read was accepted during a transitional lifecycle")
			} else {
				assertCode(t, err, testCase.code)
			}
			if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "ppe", Rule: "v"}); err == nil {
				t.Fatal("mutation was accepted during a transitional lifecycle")
			} else {
				assertCode(t, err, testCase.code)
			}
		})
	}
}

// TestLockReleaseFailureIsWarningOnly 覆盖锁释放失败降级为 warning。
func TestLockReleaseFailureIsWarningOnly(t *testing.T) {
	h := newHarness(t, stoppedState())
	h.locker.releaseFail = true
	data, warnings, err := h.useCase.AddRule(context.Background(), AddRuleInput{Name: "ppe", Rule: "v"})
	if err != nil {
		t.Fatalf("AddRule: %v", err)
	}
	if !data.Changed {
		t.Fatalf("data = %+v", data)
	}
	if len(warnings) != 1 || warnings[0].Code != lock.CodeReleaseFailed {
		t.Fatalf("warnings = %+v", warnings)
	}
}

// TestAttachmentReconcileOrdering 覆盖 ambient 解析前收敛 journal 与锁内重试。
func TestAttachmentReconcileOrdering(t *testing.T) {
	h := newHarness(t, stoppedState())
	h.targets.reconciled = true
	h.targets.pending = 1
	if _, _, err := h.useCase.AddRule(context.Background(), AddRuleInput{Name: "ppe", Rule: "v"}); err != nil {
		t.Fatalf("AddRule: %v", err)
	}
	if h.targets.reconcileCalls < 2 {
		t.Fatalf("reconcile calls = %d, want the in-lock retry", h.targets.reconcileCalls)
	}
}

// materializeResult 构造一次 rebuild 结果。
func materializeResult(changed bool, checked, repaired int) materialize.RebuildResult {
	return materialize.RebuildResult{Changed: changed, CheckedCount: checked, RepairedCount: repaired}
}

// TestRulesTextRenderers 锁定 text 输出形状。
func TestRulesTextRenderers(t *testing.T) {
	text := RenderRulesMutationText(RulesMutationData{
		Operation: "add", Scope: "record", RecordName: "login", Changed: true, Revision: 3,
		RuleCount: 1, Changes: RuleChanges{Added: 1},
	})
	for _, expected := range []string{"Rules add: changed", "Scope: record login", "Revision: 3",
		"Rule count: 1", "Changes: +1 ~0 -0"} {
		if !strings.Contains(text, expected) {
			t.Fatalf("text is missing %q:\n%s", expected, text)
		}
	}
	if !strings.Contains(RenderRulesRebuildText(RulesRebuildData{Verified: true, Changed: true,
		CheckedCount: 2, RepairedCount: 1}), "Rules rebuild: verified\nChanged: true\nChecked artifacts: 2\nRepaired artifacts: 1\n") {
		t.Fatal("rebuild text changed")
	}
}
