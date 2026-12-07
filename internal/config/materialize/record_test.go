package materialize

import (
	"context"
	"testing"

	"w2x/internal/config/managed"
	"w2x/internal/config/rules"
	"w2x/internal/config/store"
	"w2x/internal/protocol"
	"w2x/internal/whistle/control"
)

// 本文件覆盖 Round 生命周期需要的 Record active list 物化：只读预检、fence+read-back、drift 报告、
// 清空与离线延迟清理。

// recordInput 返回一次 Record 物化输入。
func (e *env) recordInput(recordName string) RecordInput {
	return RecordInput{Input: e.input(), RecordName: recordName}
}

// createRecord 创建一个 Record 定义。
func (e *env) createRecord(recordName string) {
	e.t.Helper()
	if _, err := e.store.CreateRecordDefinition(testSessionID, recordName, testOperationID, testCreatedAt,
		e.handle); err != nil {
		e.t.Fatalf("CreateRecordDefinition: %v", err)
	}
}

// appendRecordRule 追加一条 Record Rule（离线修改）。
func (e *env) appendRecordRule(recordName, name, value string) {
	e.t.Helper()
	set, err := rules.NewSet([]rules.Rule{{Name: name, Value: value}})
	if err != nil {
		e.t.Fatalf("rules.NewSet: %v", err)
	}
	if _, err := e.store.AppendRecordRules(testSessionID, recordName, set, store.RevisionMeta{
		Operation: store.OperationAdd, OperationID: testOperationID, CreatedAt: testCreatedAt,
	}, e.handle); err != nil {
		e.t.Fatalf("AppendRecordRules: %v", err)
	}
}

// TestPrepareRecordStartRequiresCleanEnvironment 覆盖预检的 drift 分支。
func TestPrepareRecordStartRequiresCleanEnvironment(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.initialize()
	e.createRecord("login")
	e.appendRecordRule("login", "local", "* statusCode://202")
	revisions, err := e.m.PrepareRecordStart(ctx, e.recordInput("login"))
	if err != nil {
		t.Fatalf("PrepareRecordStart: %v", err)
	}
	if revisions.SessionRevision != 0 || revisions.RecordRevision != 1 {
		t.Fatalf("revisions = %+v", revisions)
	}
	// Session list 被外部改写 → drift，不生成任何 Round 状态。
	e.lists.bodies[control.ManagedSessionListName] = "* statusCode://500"
	if _, err := e.m.PrepareRecordStart(ctx, e.recordInput("login")); err == nil {
		t.Fatal("dirty Session list was accepted")
	} else {
		assertCode(t, err, CodeManagedRulesDirty)
	}
	// Record list 非空且被选中同样是 drift。
	delete(e.lists.bodies, control.ManagedSessionListName)
	e.lists.selected[control.ManagedSessionListName] = true
	e.lists.bodies[control.ManagedSessionListName] = control.HTTPSInterceptBaseline
	e.lists.bodies[control.ManagedRecordActiveListName] = "* statusCode://1"
	e.lists.selected[control.ManagedRecordActiveListName] = true
	e.lists.order = append(e.lists.order, control.ManagedRecordActiveListName)
	if _, err := e.m.PrepareRecordStart(ctx, e.recordInput("login")); err == nil {
		t.Fatal("non-idle Record list was accepted")
	} else {
		assertCode(t, err, CodeManagedRulesDirty)
	}
}

// TestPrepareRecordStartRejectsBackRulesFirst 覆盖 R21 的 capability drift。
func TestPrepareRecordStartRejectsBackRulesFirst(t *testing.T) {
	e := newEnv(t)
	e.initialize()
	e.createRecord("login")
	e.lists.backRulesFirst = true
	if _, err := e.m.PrepareRecordStart(context.Background(), e.recordInput("login")); err == nil {
		t.Fatal("backRulesFirst was accepted")
	} else {
		assertCode(t, err, CodeCapabilityUnavailable)
		typed := protocol.FromError(err)
		if typed.Details["reasonCode"] != "BACK_RULES_FIRST_ENABLED" {
			t.Fatalf("details = %v", typed.Details)
		}
	}
}

// TestBeginRecordRoundFencesAndAdvancesMaterialized 覆盖 fence → 写入 → read-back → materialized。
func TestBeginRecordRoundFencesAndAdvancesMaterialized(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.initialize()
	e.createRecord("login")
	e.appendRecordRule("login", "local", "* statusCode://202")
	roundID := "33333333-3333-4333-8333-333333333333"
	if err := e.m.BeginRecordRound(ctx, e.recordInput("login"), roundID); err != nil {
		t.Fatalf("BeginRecordRound: %v", err)
	}
	current, err := e.store.ReadRecordCurrent(testSessionID, "login")
	if err != nil || current == nil {
		t.Fatalf("ReadRecordCurrent = %+v, %v", current, err)
	}
	if current.Head.ActiveRound == nil || current.Head.ActiveRound.RoundID != roundID ||
		current.Head.ActiveRound.Materialized == nil ||
		!current.Head.ActiveRound.Materialized.Equal(current.Head.Desired) {
		t.Fatalf("record head = %+v", current.Head)
	}
	expected := e.recordBody("login")
	if got := e.lists.bodies[control.ManagedRecordActiveListName]; got != expected {
		t.Fatalf("record body = %q, want %q", got, expected)
	}
	if !e.lists.selected[control.ManagedRecordActiveListName] {
		t.Fatal("record list is not selected")
	}
	// R21：Record list 必须排在 Session list 之前。
	lists := e.lists.snapshot()
	if lists.Index(control.ManagedRecordActiveListName) < 0 ||
		lists.Index(control.ManagedRecordActiveListName) > lists.Index(control.ManagedSessionListName) {
		t.Fatalf("order = %v", e.lists.order)
	}
	// 幂等重试只验证，不重复写。
	writes := e.lists.writes
	if err := e.m.BeginRecordRound(ctx, e.recordInput("login"), roundID); err != nil {
		t.Fatalf("repeated BeginRecordRound: %v", err)
	}
	if e.lists.writes != writes {
		t.Fatalf("repeated begin rewrote Whistle: %d -> %d", writes, e.lists.writes)
	}
	// 另一轮不能覆盖已有的 Round fence。
	if err := e.m.BeginRecordRound(ctx, e.recordInput("login"),
		"44444444-4444-4444-8444-444444444444"); err == nil {
		t.Fatal("a different round took over the Record fence")
	}
}

// TestResumeRecordStartAcceptsOwnFence 覆盖 resume 预检的可接受现场与仍然拒绝的现场。
//
// 崩溃窗口有两种：指针已发布而 HEAD fence 还没写（HEAD idle），以及 fence 已写而 Whistle 效果未知
// （列表为空或已写入期望正文）。首次 start 的预检对这些现场仍然全部拒绝。
func TestResumeRecordStartAcceptsOwnFence(t *testing.T) {
	ctx := context.Background()
	roundID := "33333333-3333-4333-8333-333333333333"
	otherRoundID := "44444444-4444-4444-8444-444444444444"

	t.Run("head-not-fenced", func(t *testing.T) {
		e := newEnv(t)
		e.initialize()
		e.createRecord("login")
		if _, err := e.m.ResumeRecordStart(ctx, e.recordInput("login"), roundID); err != nil {
			t.Fatalf("ResumeRecordStart: %v", err)
		}
	})

	t.Run("fenced-but-not-written", func(t *testing.T) {
		e := newEnv(t)
		e.initialize()
		e.createRecord("login")
		e.fenceHead("login", roundID)
		if _, err := e.m.PrepareRecordStart(ctx, e.recordInput("login")); err == nil {
			t.Fatal("first start accepted an existing fence")
		} else {
			assertCode(t, err, "RULES_CANONICAL_STATE_INVALID")
		}
		revisions, err := e.m.ResumeRecordStart(ctx, e.recordInput("login"), roundID)
		if err != nil {
			t.Fatalf("ResumeRecordStart: %v", err)
		}
		if revisions.RecordRevision != 0 {
			t.Fatalf("revisions = %+v", revisions)
		}
	})

	t.Run("fenced-and-half-written", func(t *testing.T) {
		e := newEnv(t)
		e.initialize()
		e.createRecord("login")
		e.appendRecordRule("login", "local", "* statusCode://202")
		e.fenceHead("login", roundID)
		// Whistle 的写入分成 rules/add 与 selection 两步：这里模拟“正文已写、selected 还没设置”。
		e.lists.tamper(control.ManagedRecordActiveListName, e.recordBody("login"), false)
		if _, err := e.m.PrepareRecordStart(ctx, e.recordInput("login")); err == nil {
			t.Fatal("first start accepted a fenced half-written list")
		}
		if _, err := e.m.ResumeRecordStart(ctx, e.recordInput("login"), roundID); err != nil {
			t.Fatalf("ResumeRecordStart: %v", err)
		}
		// 顺序还没补上同样属于可恢复现场：BeginRecordRound 会 MoveBefore。
		if err := e.m.BeginRecordRound(ctx, e.recordInput("login"), roundID); err != nil {
			t.Fatalf("BeginRecordRound: %v", err)
		}
		if !e.lists.selected[control.ManagedRecordActiveListName] {
			t.Fatal("resume did not restore the selected bit")
		}
	})

	t.Run("fenced-by-another-round", func(t *testing.T) {
		e := newEnv(t)
		e.initialize()
		e.createRecord("login")
		e.fenceHead("login", otherRoundID)
		if _, err := e.m.ResumeRecordStart(ctx, e.recordInput("login"), roundID); err == nil {
			t.Fatal("a different round's fence was accepted")
		} else {
			assertCode(t, err, "RULES_CANONICAL_STATE_INVALID")
		}
	})

	t.Run("fenced-with-foreign-body", func(t *testing.T) {
		e := newEnv(t)
		e.initialize()
		e.createRecord("login")
		e.appendRecordRule("login", "local", "* statusCode://202")
		e.fenceHead("login", roundID)
		e.lists.tamper(control.ManagedRecordActiveListName, "* statusCode://500", true)
		if _, err := e.m.ResumeRecordStart(ctx, e.recordInput("login"), roundID); err == nil {
			t.Fatal("an externally rewritten Record list was accepted")
		} else {
			assertCode(t, err, CodeManagedRulesDirty)
		}
	})

	t.Run("missing-round-id", func(t *testing.T) {
		e := newEnv(t)
		e.initialize()
		e.createRecord("login")
		if _, err := e.m.ResumeRecordStart(ctx, e.recordInput("login"), ""); err == nil {
			t.Fatal("empty resume roundId was accepted")
		}
	})
}

// TestBeginRecordRoundConvergesAfterEveryFailure 覆盖 BeginRecordRound 内每个失败点的重试收敛。
//
// 五个失败点分别是：发布 HEAD fence、写 Whistle、read-back 不符、补顺序、推进 materialized。每次都在
// 同一 roundId 上重试，最终 durable 结果必须与一次成功的 BeginRecordRound 完全一致。
func TestBeginRecordRoundConvergesAfterEveryFailure(t *testing.T) {
	roundID := "33333333-3333-4333-8333-333333333333"
	cases := []struct {
		name       string
		prepare    func(*env)
		wantCode   string
		wantReason string
	}{
		{"head-publish", func(e *env) { e.lockScript.failAt = 1 }, "SESSION_LOCK_LOST", "OWNER_MISMATCH"},
		{"whistle-write", func(e *env) {
			e.lists.writeErr = &listFailure{reason: "WRITE_FAILED"}
			e.release = func() { e.lists.writeErr = nil }
		}, CodeEffectUnknown, "WRITE_FAILED"},
		{"read-back", func(e *env) {
			e.lists.dropWrites = true
			e.release = func() { e.lists.dropWrites = false }
		}, CodeEffectUnknown, "READ_BACK_UNVERIFIED"},
		{"order", func(e *env) {
			e.lists.moveErr = &listFailure{reason: "MOVE_FAILED"}
			e.release = func() { e.lists.moveErr = nil }
		}, CodeEffectUnknown, "MOVE_FAILED"},
		{"advance-materialized", func(e *env) { e.lockScript.failAt = 4 }, "SESSION_LOCK_LOST", "OWNER_MISMATCH"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.initialize()
			e.createRecord("login")
			e.appendRecordRule("login", "local", "* statusCode://202")
			tc.prepare(e)
			// 前面准备 canonical 状态的写入也复核锁：把计数清零，失败点才能精确落在 BeginRecordRound 里。
			e.lockScript.calls = 0
			err := e.m.BeginRecordRound(context.Background(), e.recordInput("login"), roundID)
			if err == nil {
				t.Fatal("injected failure was reported as success")
			}
			// 钉住失败来源：断言次数若因实现变化而漂移，这个用例必须立刻失败，而不是悄悄改覆盖点。
			typed := protocol.FromError(err)
			if typed == nil || typed.Code != tc.wantCode {
				t.Fatalf("error = %v, want code %s", err, tc.wantCode)
			}
			if reason, _ := typed.Details["reasonCode"].(string); reason != tc.wantReason {
				t.Fatalf("reasonCode = %q (%v), want %q", reason, typed.Details, tc.wantReason)
			}
			if e.release != nil {
				e.release()
			}
			e.lockScript.failAt = 0
			if err := e.m.BeginRecordRound(context.Background(), e.recordInput("login"), roundID); err != nil {
				t.Fatalf("retry BeginRecordRound: %v", err)
			}
			assertRecordRoundBegun(t, e, roundID)
		})
	}

	// 基准：一次成功的 BeginRecordRound 得出同样的 durable 结果。
	t.Run("baseline", func(t *testing.T) {
		e := newEnv(t)
		e.initialize()
		e.createRecord("login")
		e.appendRecordRule("login", "local", "* statusCode://202")
		if err := e.m.BeginRecordRound(context.Background(), e.recordInput("login"), roundID); err != nil {
			t.Fatalf("BeginRecordRound: %v", err)
		}
		assertRecordRoundBegun(t, e, roundID)
	})
}

// TestWriteRecordActiveRequiresJointSessionList 覆盖 Record list 写回后对 Session list 的联合确认。
//
// R21 的前提是两份 list 同时 selected：Record list 生效而 Session 基线被取消选中/改写时，本轮不能
// 被记成“已验证”。Session list 不是本次 effect 写的，它不符按 MANAGED_RULES_DIRTY 报告。
func TestWriteRecordActiveRequiresJointSessionList(t *testing.T) {
	ctx := context.Background()
	roundID := "33333333-3333-4333-8333-333333333333"
	cases := []struct {
		name   string
		tamper func(e *env)
	}{
		{"session-unselected", func(e *env) {
			e.lists.selected[control.ManagedSessionListName] = false
		}},
		{"session-rewritten", func(e *env) {
			e.lists.tamper(control.ManagedSessionListName, "* statusCode://500", true)
		}},
		{"session-removed", func(e *env) {
			delete(e.lists.bodies, control.ManagedSessionListName)
			delete(e.lists.selected, control.ManagedSessionListName)
			kept := make([]string, 0, len(e.lists.order))
			for _, name := range e.lists.order {
				if name != control.ManagedSessionListName {
					kept = append(kept, name)
				}
			}
			e.lists.order = kept
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.initialize()
			e.createRecord("login")
			e.appendRecordRule("login", "local", "* statusCode://202")
			tc.tamper(e)
			if err := e.m.BeginRecordRound(ctx, e.recordInput("login"), roundID); err == nil {
				t.Fatal("a drifted Session list was recorded as verified")
			} else {
				assertCode(t, err, CodeManagedRulesDirty)
			}
			// HEAD 停在 pending fence：materialized 不能推进。
			current, err := e.store.ReadRecordCurrent(testSessionID, "login")
			if err != nil || current == nil {
				t.Fatalf("ReadRecordCurrent = %+v, %v", current, err)
			}
			if current.Head.ActiveRound == nil || current.Head.ActiveRound.RoundID != roundID {
				t.Fatalf("record head = %+v", current.Head)
			}
			if current.Head.ActiveRound.Materialized != nil {
				t.Fatalf("materialized was advanced over drift: %+v", current.Head.ActiveRound)
			}
			// 修好 Session list 之后重试收敛，结果与成功路径一致。
			e.repairSessionList()
			if err := e.m.BeginRecordRound(ctx, e.recordInput("login"), roundID); err != nil {
				t.Fatalf("retry BeginRecordRound: %v", err)
			}
			assertRecordRoundBegun(t, e, roundID)
		})
	}
}

// TestReconcileAndMaterializeRecordDrift 覆盖 active Record mutation 的 pending 与 drift 分支。
func TestReconcileAndMaterializeRecordDrift(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.initialize()
	e.createRecord("login")
	e.appendRecordRule("login", "local", "* statusCode://202")
	roundID := "33333333-3333-4333-8333-333333333333"
	if err := e.m.BeginRecordRound(ctx, e.recordInput("login"), roundID); err != nil {
		t.Fatalf("BeginRecordRound: %v", err)
	}
	// 新增 revision 但不物化：materialized 落后于 desired，reconcile 必须覆盖。
	e.appendRecordRule("login", "local2", "* statusCode://203")
	if err := e.m.ReconcileRecordMutation(ctx, e.recordInput("login")); err != nil {
		t.Fatalf("ReconcileRecordMutation(pending): %v", err)
	}
	current, err := e.store.ReadRecordCurrent(testSessionID, "login")
	if err != nil || current.Head.ActiveRound == nil || current.Head.ActiveRound.Materialized == nil ||
		!current.Head.ActiveRound.Materialized.Equal(current.Head.Desired) {
		t.Fatalf("record head = %+v, %v", current, err)
	}
	// 已收敛时外部改写正文 → MANAGED_RULES_DIRTY，且不写 Whistle。
	e.lists.bodies[control.ManagedRecordActiveListName] = "* statusCode://500"
	writes := e.lists.writes
	if err := e.m.ReconcileRecordMutation(ctx, e.recordInput("login")); err == nil {
		t.Fatal("external drift was accepted")
	} else {
		assertCode(t, err, CodeManagedRulesDirty)
	}
	if e.lists.writes != writes {
		t.Fatalf("drift path rewrote Whistle: %d -> %d", writes, e.lists.writes)
	}
	// MaterializeRecordDesired 在 pending 时覆盖并推进 materialized。
	e.appendRecordRule("login", "local3", "* statusCode://204")
	if err := e.m.MaterializeRecordDesired(ctx, e.recordInput("login")); err != nil {
		t.Fatalf("MaterializeRecordDesired: %v", err)
	}
	expected := e.recordBody("login")
	if got := e.lists.bodies[control.ManagedRecordActiveListName]; got != expected {
		t.Fatalf("record body = %q, want %q", got, expected)
	}
}

// TestClearRecordActiveRestoresIdle 覆盖 stop/abort 的撤销路径。
func TestClearRecordActiveRestoresIdle(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.initialize()
	e.createRecord("login")
	e.appendRecordRule("login", "local", "* statusCode://202")
	if err := e.m.BeginRecordRound(ctx, e.recordInput("login"), "33333333-3333-4333-8333-333333333333"); err != nil {
		t.Fatalf("BeginRecordRound: %v", err)
	}
	if err := e.m.ClearRecordActive(ctx, e.recordInput("login")); err != nil {
		t.Fatalf("ClearRecordActive: %v", err)
	}
	if e.lists.bodies[control.ManagedRecordActiveListName] != "" ||
		e.lists.selected[control.ManagedRecordActiveListName] {
		t.Fatalf("record list = %q selected=%t", e.lists.bodies[control.ManagedRecordActiveListName],
			e.lists.selected[control.ManagedRecordActiveListName])
	}
	current, err := e.store.ReadRecordCurrent(testSessionID, "login")
	if err != nil || current == nil || current.Head.ActiveRound != nil {
		t.Fatalf("record head = %+v, %v", current, err)
	}
	// 幂等。
	if err := e.m.ClearRecordActive(ctx, e.recordInput("login")); err != nil {
		t.Fatalf("repeated ClearRecordActive: %v", err)
	}
}

// TestDeferRecordActiveCleanupWritesMarker 覆盖离线 abort 的清理义务。
func TestDeferRecordActiveCleanupWritesMarker(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.initialize()
	e.createRecord("login")
	if err := e.m.BeginRecordRound(ctx, e.recordInput("login"), "33333333-3333-4333-8333-333333333333"); err != nil {
		t.Fatalf("BeginRecordRound: %v", err)
	}
	// 模拟进程消失后仍残留的运行时列表。
	leftover := "* statusCode://202"
	e.lists.bodies[control.ManagedRecordActiveListName] = leftover
	if err := e.m.DeferRecordActiveCleanup(ctx, e.recordInput("login")); err != nil {
		t.Fatalf("DeferRecordActiveCleanup: %v", err)
	}
	current, err := e.store.ReadSessionCurrent(testSessionID)
	if err != nil || !current.HasHead || !current.Head.RecordCleanupPending {
		t.Fatalf("session head = %+v, %v", current, err)
	}
	record, err := e.store.ReadRecordCurrent(testSessionID, "login")
	if err != nil || record == nil || record.Head.ActiveRound != nil {
		t.Fatalf("record head = %+v, %v", record, err)
	}
	// 运行时列表此刻仍在：只有下一次 session start 会清掉它。
	if e.lists.bodies[control.ManagedRecordActiveListName] != leftover {
		t.Fatalf("deferred cleanup must not touch Whistle: %q",
			e.lists.bodies[control.ManagedRecordActiveListName])
	}
	// session start 的收敛路径清空并 read-back，然后删除标记。
	if err := e.m.ReconcileStart(ctx, e.input()); err != nil {
		t.Fatalf("ReconcileStart: %v", err)
	}
	if e.lists.bodies[control.ManagedRecordActiveListName] != "" ||
		e.lists.selected[control.ManagedRecordActiveListName] {
		t.Fatalf("record list was not cleared: %q", e.lists.bodies[control.ManagedRecordActiveListName])
	}
	after, err := e.store.ReadSessionCurrent(testSessionID)
	if err != nil || after.Head.RecordCleanupPending {
		t.Fatalf("cleanup marker survived: %+v, %v", after, err)
	}
}

// recordBody 返回 Record active list 的期望正文。
func (e *env) recordBody(recordName string) string {
	e.t.Helper()
	current, err := e.store.ReadRecordCurrent(testSessionID, recordName)
	if err != nil || current == nil {
		e.t.Fatalf("ReadRecordCurrent = %+v, %v", current, err)
	}
	body, err := managed.RenderRecordBody(current.Desired.Rules, current.Desired.Values, recordName)
	if err != nil {
		e.t.Fatalf("RenderRecordBody: %v", err)
	}
	return body
}

// fenceHead 只发布 Record Rule HEAD 的 pending fence（materialized:null）。
//
// 它对应 BeginRecordRound 的第一件事：HEAD 已 durable 指向本轮，Whistle 效果还没开始。
func (e *env) fenceHead(recordName, roundID string) {
	e.t.Helper()
	current, err := e.store.ReadRecordCurrent(testSessionID, recordName)
	if err != nil || current == nil {
		e.t.Fatalf("ReadRecordCurrent = %+v, %v", current, err)
	}
	head := current.Head
	head.ActiveRound = &store.RecordActiveRound{RoundID: roundID}
	if err := e.store.PublishRecordHead(testSessionID, recordName, head, e.handle); err != nil {
		e.t.Fatalf("PublishRecordHead: %v", err)
	}
}

// assertRecordRoundBegun 断言一次成功的（或重试收敛后的）BeginRecordRound 的全部 durable 事实。
func assertRecordRoundBegun(t *testing.T, e *env, roundID string) {
	t.Helper()
	current, err := e.store.ReadRecordCurrent(testSessionID, "login")
	if err != nil || current == nil {
		t.Fatalf("ReadRecordCurrent = %+v, %v", current, err)
	}
	if current.Head.ActiveRound == nil || current.Head.ActiveRound.RoundID != roundID {
		t.Fatalf("record head = %+v", current.Head)
	}
	if current.Head.ActiveRound.Materialized == nil ||
		!current.Head.ActiveRound.Materialized.Equal(current.Head.Desired) {
		t.Fatalf("materialized = %+v, desired = %+v", current.Head.ActiveRound.Materialized, current.Head.Desired)
	}
	expected := e.recordBody("login")
	state := e.lists.snapshot().List(control.ManagedRecordActiveListName)
	if !state.Present || !state.Selected || state.Value != expected {
		t.Fatalf("record list = %+v, want selected %q", state, expected)
	}
	lists := e.lists.snapshot()
	if lists.Index(control.ManagedRecordActiveListName) > lists.Index(control.ManagedSessionListName) {
		t.Fatalf("order = %v", lists.Order)
	}
}

// repairSessionList 把 Session managed list 恢复成 canonical desired 的渲染结果并重新选中。
func (e *env) repairSessionList() {
	e.t.Helper()
	session, err := e.store.ReadSessionCurrent(testSessionID)
	if err != nil {
		e.t.Fatalf("ReadSessionCurrent: %v", err)
	}
	body, err := managed.RenderSessionBody(session.Desired.Rules, session.Desired.Values)
	if err != nil {
		e.t.Fatalf("RenderSessionBody: %v", err)
	}
	e.lists.tamper(control.ManagedSessionListName, body, true)
}
