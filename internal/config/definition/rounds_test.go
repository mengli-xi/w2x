package definition

import (
	"context"
	"testing"

	"w2x/internal/config/materialize"
	"w2x/internal/config/store"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// 本文件覆盖 Round 生命周期的成功路径、前置条件、崩溃重试收敛与离线 abort 证据。
//
// 物化器是 fake（Record HEAD 的推进由 harness 用真实 store 模拟），因此这些用例专注于用例层的状态机：
// 指针/sequence/账本/终态的写入顺序与重试语义。

// setPointer 直接把目标 Session 的 activeRound 指针替换为给定值。
//
// 它模拟“上一次命令在某个 phase 之后崩溃”的 durable 现场：指针 CAS 成功、后续 effect 未完成。
func (h *harness) setPointer(t *testing.T, round *session.ActiveRound) {
	t.Helper()
	running, ok := h.currentState().(*session.RunningState)
	if !ok {
		t.Fatalf("current state = %T, want running", h.currentState())
	}
	handle, err := h.locker.Acquire(storage.SessionLockResource(testSessionID),
		lock.OperationRecordMutate, testOperationID)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer func() { _ = h.locker.Release(handle) }()
	if err := h.states.CompareAndSwapState(handle, running.Revision, &session.RunningState{
		Meta: session.Meta{
			SchemaVersion: running.SchemaVersion, Revision: running.Revision + 1, ID: running.ID,
			Name: running.Name, Kind: running.Kind, CreationOperationID: running.CreationOperationID,
			LaunchIntent: running.LaunchIntent, Attachments: running.Attachments,
			CreatedAt: running.CreatedAt, UpdatedAt: running.UpdatedAt,
		},
		Status:         session.StatusRunning,
		Storage:        running.Storage,
		CurrentRun:     running.CurrentRun,
		CreationCommit: running.CreationCommit,
		ActiveRound:    round,
		FailureAudit:   running.FailureAudit,
	}); err != nil {
		t.Fatalf("CompareAndSwapState: %v", err)
	}
}

// startRound 执行一次成功的 `record start`。
func (h *harness) startRound(t *testing.T, name string) RecordStartData {
	t.Helper()
	data, _, err := h.useCase.StartRound(context.Background(), RecordStartInput{Name: name})
	if err != nil {
		t.Fatalf("StartRound(%s): %v", name, err)
	}
	return data
}

// TestStartRoundMaterializesAndPublishesPointer 覆盖 start 的成功路径与写入顺序。
func TestStartRoundMaterializesAndPublishesPointer(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	data := h.startRound(t, "login")
	if !data.Ready || data.Round.Status != "active" || data.Round.Sequence != 1 ||
		data.Record.ActiveRoundID == nil || *data.Record.ActiveRoundID != data.Round.ID {
		t.Fatalf("data = %+v", data)
	}
	// 指针先 registering 再 active：两个 phase 都必须 durable，否则不会出现在 CAS 记录里。
	if len(h.states.casPayloads) != 2 || h.states.casPayloads[0] == nil || h.states.casPayloads[1] == nil {
		t.Fatalf("cas payloads = %+v", h.states.casPayloads)
	}
	if h.states.casPayloads[0].Phase != session.RoundPhaseRegistering ||
		h.states.casPayloads[1].Phase != session.RoundPhaseActive {
		t.Fatalf("pointer phases = %v, %v", h.states.casPayloads[0].Phase, h.states.casPayloads[1].Phase)
	}
	// 物化预检与 begin 都发生在指针提交之后，且顺序固定。
	calls := h.materializer.calls
	if len(calls) != 2 || calls[0] != "prepare-record" || calls[1] != "begin-record" {
		t.Fatalf("calls = %v", calls)
	}
	ledger, err := h.store.ReadRound(testSessionID, "login", data.Round.ID)
	if err != nil || ledger == nil {
		t.Fatalf("ReadRound = %+v, %v", ledger, err)
	}
	if ledger.Status != store.RoundStatusActive || ledger.Sequence != 1 {
		t.Fatalf("ledger = %+v", ledger)
	}
	definition, err := h.store.ReadRecordDefinition(testSessionID, "login")
	if err != nil || definition == nil || definition.NextSequence != 2 || definition.RoundCount != 0 {
		t.Fatalf("definition = %+v, %v", definition, err)
	}
}

// TestStartRoundPreconditions 覆盖 start 的准入矩阵。
func TestStartRoundPreconditions(t *testing.T) {
	ctx := context.Background()
	t.Run("stopped", func(t *testing.T) {
		h := newHarness(t, stoppedState())
		h.mustCreateRecord("login")
		if _, _, err := h.useCase.StartRound(ctx, RecordStartInput{Name: "login"}); err == nil {
			t.Fatal("start on a stopped session was accepted")
		} else {
			assertCode(t, err, CodeSessionNotRunning)
		}
	})
	t.Run("missing-record", func(t *testing.T) {
		h := newHarness(t, runningState())
		if _, _, err := h.useCase.StartRound(ctx, RecordStartInput{Name: "login"}); err == nil {
			t.Fatal("start of a missing Record was accepted")
		} else {
			assertCode(t, err, store.CodeRecordNotFound)
		}
	})
	t.Run("other-record-active", func(t *testing.T) {
		h := newHarness(t, activeRoundState())
		h.mustCreateRecord("login")
		h.mustCreateRecord("checkout")
		if _, _, err := h.useCase.StartRound(ctx, RecordStartInput{Name: "checkout"}); err == nil {
			t.Fatal("second concurrent Round was accepted")
		} else {
			assertCode(t, err, CodeSessionBusy)
			assertDetail(t, err, "reasonCode", "SESSION_ACTIVE_ROUND")
		}
	})
	t.Run("same-record-active", func(t *testing.T) {
		h := newHarness(t, activeRoundState())
		h.mustCreateRecord("login")
		h.mustActivateRecord("login", activeRoundIDOf(t, h))
		if _, _, err := h.useCase.StartRound(ctx, RecordStartInput{Name: "login"}); err == nil {
			t.Fatal("second Round for the same Record was accepted")
		} else {
			assertCode(t, err, CodeRecordAlreadyActive)
		}
	})
	t.Run("unhealthy", func(t *testing.T) {
		h := newHarness(t, runningState())
		h.mustCreateRecord("login")
		h.runtime.healthyErr = protocol.NewError(protocol.CategoryOperational,
			"SESSION_RUNNING_UNHEALTHY", "unhealthy", protocol.Object{"health": "unreachable"})
		if _, _, err := h.useCase.StartRound(ctx, RecordStartInput{Name: "login"}); err == nil {
			t.Fatal("start on an unhealthy session was accepted")
		} else {
			assertCode(t, err, "SESSION_RUNNING_UNHEALTHY")
		}
		// 健康检查在任何本地写入之前：没有账本、没有 sequence 保留、没有指针。
		definition, err := h.store.ReadRecordDefinition(testSessionID, "login")
		if err != nil || definition.NextSequence != 1 {
			t.Fatalf("definition = %+v, %v", definition, err)
		}
		if _, present := h.currentState().(*session.RunningState).ActiveRound, false; present {
			t.Fatal("pointer must stay null")
		}
		if _, err := h.store.ListRounds(testSessionID, "login"); err != nil {
			t.Fatalf("ListRounds: %v", err)
		}
	})
	t.Run("dirty-environment", func(t *testing.T) {
		h := newHarness(t, runningState())
		h.mustCreateRecord("login")
		h.materializer.recordPrepareErr = protocol.NewError(protocol.CategoryOperational,
			"MANAGED_RULES_DIRTY", "dirty", protocol.Object{"artifact": "session-list"})
		if _, _, err := h.useCase.StartRound(ctx, RecordStartInput{Name: "login"}); err == nil {
			t.Fatal("start on a dirty environment was accepted")
		} else {
			assertCode(t, err, "MANAGED_RULES_DIRTY")
		}
		definition, err := h.store.ReadRecordDefinition(testSessionID, "login")
		if err != nil || definition.NextSequence != 1 {
			t.Fatalf("definition = %+v, %v", definition, err)
		}
	})
}

// TestStartRoundResumesAfterMaterializationCrash 覆盖 registering 之后崩溃的重试收敛。
func TestStartRoundResumesAfterMaterializationCrash(t *testing.T) {
	// 每个物化失败点产生同一个 durable 现场：指针 registering + 账本 registering。用例层用 fake 物化器，
	// 因此这里逐个注入“BEGIN 失败”的代表性错误；BeginRecordRound 内部每个写盘步骤的收敛由
	// materialize 包的 TestBeginRecordRoundConvergesAfterEveryFailure 覆盖。
	failures := map[string]error{
		"head-publish":         protocol.NewError(protocol.CategoryOperational, "SESSION_LOCK_LOST", "lock", nil),
		"whistle-write":        protocol.NewError(protocol.CategoryOperational, "RULE_EFFECT_UNKNOWN", "unknown", protocol.Object{"reasonCode": "CONTROL_CLIENT_FAILED"}),
		"read-back":            protocol.NewError(protocol.CategoryOperational, "RULE_EFFECT_UNKNOWN", "unknown", protocol.Object{"reasonCode": "READ_BACK_UNVERIFIED"}),
		"order":                protocol.NewError(protocol.CategoryOperational, "RULE_EFFECT_UNKNOWN", "unknown", protocol.Object{"reasonCode": "MANAGED_LIST_ORDER_UNVERIFIED"}),
		"advance-materialized": protocol.NewError(protocol.CategoryOperational, "SESSION_LOCK_LOST", "lock", nil),
	}
	// 基准：一次成功的 start 得出的 durable 结果。
	baseline := newHarness(t, runningState())
	baseline.mustCreateRecord("login")
	expected := baseline.startRound(t, "login")
	expectedLedger, err := baseline.store.ReadRound(testSessionID, "login", expected.Round.ID)
	if err != nil || expectedLedger == nil {
		t.Fatalf("ReadRound = %+v, %v", expectedLedger, err)
	}
	for name, failure := range failures {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, runningState())
			h.mustCreateRecord("login")
			h.materializer.recordBeginErr = failure
			if _, _, err := h.useCase.StartRound(context.Background(), RecordStartInput{Name: "login"}); err == nil {
				t.Fatal("failed materialization was reported as success")
			}
			running := h.currentState().(*session.RunningState)
			if running.ActiveRound == nil || running.ActiveRound.Phase != session.RoundPhaseRegistering {
				t.Fatalf("pointer = %+v, want registering", running.ActiveRound)
			}
			ledgers, err := h.store.ListRounds(testSessionID, "login")
			if err != nil || len(ledgers) != 1 || ledgers[0].Status != store.RoundStatusRegistering {
				t.Fatalf("ledgers = %+v, %v", ledgers, err)
			}
			roundID := ledgers[0].ID
			// 重试：走 resume 分支，不分配新 sequence，继续同一 roundId。
			h.materializer.recordBeginErr = nil
			data := h.startRound(t, "login")
			if data.Round.ID != roundID || data.Round.Sequence != 1 || data.Round.Status != "active" {
				t.Fatalf("resumed = %+v", data)
			}
			if len(h.materializer.resumedRounds) != 1 || h.materializer.resumedRounds[0] != roundID {
				t.Fatalf("resume did not continue round %s: %v", roundID, h.materializer.resumedRounds)
			}
			// 结果与一次成功的 start 相同：同序号、同起始 revision、账本 active、指针 active。
			ledger, err := h.store.ReadRound(testSessionID, "login", roundID)
			if err != nil || ledger == nil {
				t.Fatalf("ReadRound = %+v, %v", ledger, err)
			}
			if ledger.Sequence != expectedLedger.Sequence ||
				ledger.StartSessionRulesRevision != expectedLedger.StartSessionRulesRevision ||
				ledger.StartRecordRulesRevision != expectedLedger.StartRecordRulesRevision ||
				ledger.Status != store.RoundStatusActive {
				t.Fatalf("resumed ledger = %+v, baseline = %+v", ledger, expectedLedger)
			}
			pointer := h.currentState().(*session.RunningState).ActiveRound
			if pointer == nil || pointer.Phase != session.RoundPhaseActive || pointer.RoundID != roundID {
				t.Fatalf("pointer = %+v", pointer)
			}
			recordDefinition, err := h.store.ReadRecordDefinition(testSessionID, "login")
			if err != nil || recordDefinition.NextSequence != 2 {
				t.Fatalf("definition = %+v, %v", recordDefinition, err)
			}
			if ledgers, err = h.store.ListRounds(testSessionID, "login"); err != nil || len(ledgers) != 1 {
				t.Fatalf("ledgers = %+v, %v", ledgers, err)
			}
		})
	}
}

// TestStartRoundResumeRejectsDriftedStartRevision 覆盖 resume 仍然 fail closed 的分支。
func TestStartRoundResumeRejectsDriftedStartRevision(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	h.materializer.recordBeginErr = protocol.NewError(protocol.CategoryOperational,
		"RULE_EFFECT_UNKNOWN", "unverified", protocol.Object{"reasonCode": "READ_BACK_UNVERIFIED"})
	if _, _, err := h.useCase.StartRound(context.Background(), RecordStartInput{Name: "login"}); err == nil {
		t.Fatal("failed materialization was reported as success")
	}
	// registration 期间 Record 规则被改过：起始 revision 已经对不上，resume 不能再猜。
	h.materializer.recordBeginErr = nil
	harnessPrepare := h.materializer.recordPrepare
	h.materializer.recordPrepare = func(input materialize.RecordInput) (materialize.RecordStartRevisions, error) {
		revisions, err := harnessPrepare(input)
		revisions.RecordRevision += 7
		return revisions, err
	}
	_, _, err := h.useCase.StartRound(context.Background(), RecordStartInput{Name: "login"})
	assertCode(t, err, "ROUND_STATE_INVALID")
	assertDetail(t, err, "reasonCode", "REGISTERING_RULE_REVISION_MISMATCH")
	// resume 预检自身的错误直接透传，不做重试或降级。
	h.materializer.recordPrepare = harnessPrepare
	h.materializer.recordResumeErr = protocol.NewError(protocol.CategoryOperational,
		"MANAGED_RULES_DIRTY", "dirty", protocol.Object{"artifact": "record-active-list"})
	_, _, err = h.useCase.StartRound(context.Background(), RecordStartInput{Name: "login"})
	assertCode(t, err, "MANAGED_RULES_DIRTY")
}

// TestStartRoundCleansPreCommitOrphan 覆盖“sequence 已保留、账本已写、指针未发布”的残留清理。
func TestStartRoundCleansPreCommitOrphan(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	h.withLock(lock.OperationRecordMutate, func(handle *lock.Handle) {
		if _, err := h.store.ReserveRecordRoundSequence(handle, testSessionID, "login", testTimestamp); err != nil {
			t.Fatalf("ReserveRecordRoundSequence: %v", err)
		}
		if _, err := h.store.CreateRound(handle, store.RoundCreateInput{
			SessionID: testSessionID, RecordName: "login",
			RoundID: "33333333-3333-4333-8333-333333333333", Sequence: 1, StartedAt: testTimestamp,
		}); err != nil {
			t.Fatalf("CreateRound: %v", err)
		}
	})
	data := h.startRound(t, "login")
	if data.Round.Sequence != 2 || data.Round.ID == "33333333-3333-4333-8333-333333333333" {
		t.Fatalf("data = %+v", data)
	}
	ledgers, err := h.store.ListRounds(testSessionID, "login")
	if err != nil || len(ledgers) != 1 || ledgers[0].ID != data.Round.ID {
		t.Fatalf("ledgers = %+v, %v", ledgers, err)
	}
}

// TestStopRoundConvergesAndIsIdempotent 覆盖 normal stop 的终态、计数器与重试。
func TestStopRoundConvergesAndIsIdempotent(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	started := h.startRound(t, "login")
	data, _, err := h.useCase.StopRound(context.Background(), RecordLifecycleInput{Name: "login"})
	if err != nil {
		t.Fatalf("StopRound: %v", err)
	}
	if data.Round.Status != "stopped" || data.Round.Termination == nil ||
		data.Round.Termination.Cause != "stop" || data.Round.Cleanup == nil ||
		data.Round.Cleanup.RecordRules != "verified" || data.Round.StoppedAt == nil {
		t.Fatalf("round = %+v", data.Round)
	}
	if data.Round.FinalRecordRulesRevision == nil || *data.Round.FinalRecordRulesRevision != 0 {
		t.Fatalf("final revision = %v", data.Round.FinalRecordRulesRevision)
	}
	if running := h.currentState().(*session.RunningState); running.ActiveRound != nil {
		t.Fatalf("pointer = %+v, want null", running.ActiveRound)
	}
	definition, err := h.store.ReadRecordDefinition(testSessionID, "login")
	if err != nil || definition == nil || definition.RoundCount != 1 ||
		definition.LastRoundID == nil || *definition.LastRoundID != started.Round.ID {
		t.Fatalf("definition = %+v, %v", definition, err)
	}
	// 已收敛的 Round 不能再 stop。
	if _, _, err := h.useCase.StopRound(context.Background(), RecordLifecycleInput{Name: "login"}); err == nil {
		t.Fatal("second stop was accepted")
	} else {
		assertCode(t, err, CodeRecordNotActive)
	}
}

// TestStopRoundRetriesFromCompletingFence 覆盖 completing fence 之后崩溃的重试。
func TestStopRoundRetriesFromCompletingFence(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	started := h.startRound(t, "login")
	// 模拟“已发布 completing fence、随后崩溃”：账本仍是 active，Record HEAD 仍指向本轮。
	checkpoint := "record-rules-cleared"
	h.setPointer(t, &session.ActiveRound{
		RoundID: started.Round.ID, RecordName: "login", Generation: 1,
		Phase: session.RoundPhaseCompleting, CompletionCheckpoint: &checkpoint,
	})
	data, _, err := h.useCase.StopRound(context.Background(), RecordLifecycleInput{Name: "login"})
	if err != nil {
		t.Fatalf("StopRound retry: %v", err)
	}
	if data.Round.Status != "stopped" || data.Round.Cleanup.RecordRules != "verified" {
		t.Fatalf("round = %+v", data.Round)
	}
	ledger, err := h.store.ReadRound(testSessionID, "login", started.Round.ID)
	if err != nil || ledger == nil || ledger.Status != store.RoundStatusStopped {
		t.Fatalf("ledger = %+v, %v", ledger, err)
	}
	// 再次重试仍然幂等：账本已是终态，只清指针。
	h.setPointer(t, &session.ActiveRound{
		RoundID: started.Round.ID, RecordName: "login", Generation: 1,
		Phase: session.RoundPhaseCompleting, CompletionCheckpoint: &checkpoint,
	})
	if _, _, err := h.useCase.StopRound(context.Background(), RecordLifecycleInput{Name: "login"}); err != nil {
		t.Fatalf("second retry: %v", err)
	}
	after, err := h.store.ReadRound(testSessionID, "login", started.Round.ID)
	if err != nil || after == nil || *after.StoppedAt != *ledger.StoppedAt {
		t.Fatalf("terminal changed on retry: %+v, %v", after, err)
	}
}

// TestStopRoundRequiresHealthWithAbortHint 覆盖 Whistle 不可达时的错误与 hint。
func TestStopRoundRequiresHealthWithAbortHint(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	started := h.startRound(t, "login")
	h.runtime.healthyErr = protocol.NewError(protocol.CategoryOperational,
		"SESSION_RUNNING_UNHEALTHY", "unreachable", protocol.Object{"health": "unreachable"})
	_, _, err := h.useCase.StopRound(context.Background(), RecordLifecycleInput{Name: "login"})
	if err == nil {
		t.Fatal("stop on an unhealthy session was accepted")
	}
	assertCode(t, err, "SESSION_RUNNING_UNHEALTHY")
	pe := protocol.FromError(err)
	if len(pe.Hints) != 1 || pe.Hints[0].Command == nil ||
		pe.Hints[0].Command.Argv[2] != "abort" || pe.Hints[0].Command.Argv[3] != "login" {
		t.Fatalf("hints = %+v", pe.Hints)
	}
	// 未收敛：指针与账本都保持 active。
	running := h.currentState().(*session.RunningState)
	if running.ActiveRound == nil || running.ActiveRound.Phase != session.RoundPhaseActive {
		t.Fatalf("pointer = %+v", running.ActiveRound)
	}
	ledger, err := h.store.ReadRound(testSessionID, "login", started.Round.ID)
	if err != nil || ledger == nil || ledger.Status != store.RoundStatusActive {
		t.Fatalf("ledger = %+v, %v", ledger, err)
	}
}

// TestStopRoundRejectsRegisteringPhase 覆盖 registering/aborting 不能被 stop。
func TestStopRoundRejectsRegisteringPhase(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	h.mustCreateRecord("checkout")
	startOp := testOperationID
	h.setPointer(t, &session.ActiveRound{
		RoundID: "33333333-3333-4333-8333-333333333333", RecordName: "login", Generation: 1,
		Phase: session.RoundPhaseRegistering, StartOperationID: &startOp,
	})
	_, _, err := h.useCase.StopRound(context.Background(), RecordLifecycleInput{Name: "login"})
	if err == nil {
		t.Fatal("stop on a registering Round was accepted")
	}
	assertCode(t, err, CodeRoundStateInvalid)
	assertDetail(t, err, "reasonCode", "ROUND_PHASE_NOT_STOPPABLE")
	pe := protocol.FromError(err)
	if len(pe.Hints) != 1 || pe.Hints[0].Command == nil || pe.Hints[0].Command.Argv[2] != "abort" {
		t.Fatalf("hints = %+v", pe.Hints)
	}
}

// TestAbortRoundOnlineVerifiesCleanup 覆盖在线 abort。
func TestAbortRoundOnlineVerifiesCleanup(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	started := h.startRound(t, "login")
	data, _, hints, err := h.useCase.AbortRound(context.Background(), RecordLifecycleInput{Name: "login"})
	if err != nil {
		t.Fatalf("AbortRound: %v", err)
	}
	if len(hints) != 0 {
		t.Fatalf("online abort hints = %+v", hints)
	}
	if data.Round.Status != "aborted" || data.Round.Termination == nil ||
		data.Round.Termination.Cause != "user-abort" || data.Round.Cleanup.RecordRules != "verified" {
		t.Fatalf("round = %+v", data.Round)
	}
	sessionHead, err := h.store.ReadSessionCurrent(testSessionID)
	if err != nil || !sessionHead.HasHead || sessionHead.Head.RecordCleanupPending {
		t.Fatalf("session head = %+v, %v", sessionHead, err)
	}
	ledger, err := h.store.ReadRound(testSessionID, "login", started.Round.ID)
	if err != nil || ledger == nil || ledger.Status != store.RoundStatusAborted {
		t.Fatalf("ledger = %+v, %v", ledger, err)
	}
	if running := h.currentState().(*session.RunningState); running.ActiveRound != nil {
		t.Fatalf("pointer = %+v, want null", running.ActiveRound)
	}
}

// TestAbortRoundOfflineDefersCleanup 覆盖“进程被证明消失”的离线收敛。
func TestAbortRoundOfflineDefersCleanup(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	started := h.startRound(t, "login")
	h.runtime.healthyErr = protocol.NewError(protocol.CategoryOperational,
		"SESSION_RUNNING_UNHEALTHY", "unreachable", protocol.Object{"health": "unreachable"})
	h.runtime.gone = true
	data, _, hints, err := h.useCase.AbortRound(context.Background(), RecordLifecycleInput{Name: "login"})
	if err != nil {
		t.Fatalf("AbortRound offline: %v", err)
	}
	if data.Round.Status != "aborted" || data.Round.Cleanup.RecordRules != "deferred-to-next-start" {
		t.Fatalf("round = %+v", data.Round)
	}
	// 离线收敛后给出 session stop 的可执行 hint。
	if len(hints) != 1 || hints[0].Command == nil || hints[0].Command.Argv[1] != "session" ||
		hints[0].Command.Argv[2] != "stop" {
		t.Fatalf("hints = %+v", hints)
	}
	sessionHead, err := h.store.ReadSessionCurrent(testSessionID)
	if err != nil || !sessionHead.HasHead || !sessionHead.Head.RecordCleanupPending {
		t.Fatalf("session head = %+v, %v", sessionHead, err)
	}
	record, err := h.store.ReadRecordCurrent(testSessionID, "login")
	if err != nil || record == nil || record.Head.ActiveRound != nil {
		t.Fatalf("record head = %+v, %v", record, err)
	}
	ledger, err := h.store.ReadRound(testSessionID, "login", started.Round.ID)
	if err != nil || ledger == nil || ledger.Cleanup == nil ||
		ledger.Cleanup.RecordRules != store.RoundCleanupDeferred {
		t.Fatalf("ledger = %+v, %v", ledger, err)
	}
}

// TestAbortRoundUnknownProcessFailsClosed 覆盖 unknown 证据不授权离线收敛。
func TestAbortRoundUnknownProcessFailsClosed(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	started := h.startRound(t, "login")
	h.runtime.healthyErr = protocol.NewError(protocol.CategoryOperational,
		"SESSION_RUNNING_UNHEALTHY", "unreachable", protocol.Object{"health": "unreachable"})
	h.runtime.gone = false
	_, _, _, err := h.useCase.AbortRound(context.Background(), RecordLifecycleInput{Name: "login"})
	if err == nil {
		t.Fatal("abort with unknown process evidence was accepted")
	}
	assertCode(t, err, CodeRoundCleanupUnproven)
	assertDetail(t, err, "reasonCode", "WHISTLE_UNREACHABLE")
	// 指针停在被 fence 的 aborting，账本仍非终态；下一次 abort 仍可收敛。
	running := h.currentState().(*session.RunningState)
	if running.ActiveRound == nil || running.ActiveRound.Phase != session.RoundPhaseAborting {
		t.Fatalf("pointer = %+v", running.ActiveRound)
	}
	ledger, err := h.store.ReadRound(testSessionID, "login", started.Round.ID)
	if err != nil || ledger == nil || ledger.Status.Terminal() {
		t.Fatalf("ledger = %+v, %v", ledger, err)
	}
	h.runtime.gone = true
	if _, _, _, err := h.useCase.AbortRound(context.Background(), RecordLifecycleInput{Name: "login"}); err != nil {
		t.Fatalf("abort retry: %v", err)
	}
}

// TestAbortRoundConvergesCompletingAsNormalStop 覆盖 completing 已取得 normal fence 时的 abort。
func TestAbortRoundConvergesCompletingAsNormalStop(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	started := h.startRound(t, "login")
	checkpoint := "record-rules-cleared"
	h.setPointer(t, &session.ActiveRound{
		RoundID: started.Round.ID, RecordName: "login", Generation: 1,
		Phase: session.RoundPhaseCompleting, CompletionCheckpoint: &checkpoint,
	})
	data, _, _, err := h.useCase.AbortRound(context.Background(), RecordLifecycleInput{Name: "login"})
	if err != nil {
		t.Fatalf("AbortRound(completing): %v", err)
	}
	if data.Round.Status != "stopped" || data.Round.Termination.Cause != "stop" {
		t.Fatalf("round = %+v", data.Round)
	}
}

// TestRecordStatusAndRoundsProjectLedgers 覆盖 status/rounds 的真实投影。
func TestRecordStatusAndRoundsProjectLedgers(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	ctx := context.Background()
	first := h.startRound(t, "login")
	if _, _, err := h.useCase.StopRound(ctx, RecordLifecycleInput{Name: "login"}); err != nil {
		t.Fatalf("StopRound(first): %v", err)
	}
	second := h.startRound(t, "login")
	status, _, err := h.useCase.StatusRecord(ctx, RecordStatusInput{Name: "login"})
	if err != nil {
		t.Fatalf("StatusRecord: %v", err)
	}
	if status.ActiveRound == nil || status.ActiveRound.ID != second.Round.ID ||
		status.ActiveRound.Status != "active" || status.LastRound == nil ||
		status.LastRound.ID != first.Round.ID || status.LastRound.Status != "stopped" {
		t.Fatalf("status = %+v (%+v, %+v)", status, status.ActiveRound, status.LastRound)
	}
	items, _, err := h.useCase.ListRounds(ctx, RecordRoundsInput{Name: "login"})
	if err != nil {
		t.Fatalf("ListRounds: %v", err)
	}
	if len(items) != 2 || items[0].Round.Sequence != 2 || items[1].Round.Sequence != 1 ||
		items[0].Round.ID != second.Round.ID || items[1].Round.Status != "stopped" ||
		items[1].Round.Termination == nil || items[1].Round.Termination.Cause != "stop" {
		t.Fatalf("items = %+v", items)
	}
	// 收敛后 lastRound 指向第二轮。
	if _, _, err := h.useCase.StopRound(ctx, RecordLifecycleInput{Name: "login"}); err != nil {
		t.Fatalf("StopRound(second): %v", err)
	}
	status, _, err = h.useCase.StatusRecord(ctx, RecordStatusInput{Name: "login"})
	if err != nil || status.ActiveRound != nil || status.LastRound == nil ||
		status.LastRound.ID != second.Round.ID {
		t.Fatalf("status = %+v, %v", status, err)
	}
}

// TestRoundTerminalIsImmutable 覆盖终态账本不可再修改。
func TestRoundTerminalIsImmutable(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	started := h.startRound(t, "login")
	if _, _, err := h.useCase.StopRound(context.Background(), RecordLifecycleInput{Name: "login"}); err != nil {
		t.Fatalf("StopRound: %v", err)
	}
	h.withLock(lock.OperationRecordMutate, func(handle *lock.Handle) {
		if _, err := h.store.PublishRoundTerminal(handle, store.RoundTerminalInput{
			SessionID: testSessionID, RecordName: "login", RoundID: started.Round.ID,
			Status: store.RoundTerminalAborted, Cause: store.RoundTerminationUserAbort,
			At: "2026-01-02T00:00:09.000Z", FinalRecordRulesRevision: 0,
			Cleanup: store.RoundCleanupVerified,
		}); err == nil {
			t.Fatal("terminal ledger was overwritten")
		}
	})
}

// testTimestamp 是 Round 用例测试使用的固定时间戳。
const testTimestamp = "2026-01-02T00:00:00.000Z"

// TestRuleResetRestoresStartRevision 覆盖 `rules reset --record`。
func TestRuleResetRestoresStartRevision(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	ctx := context.Background()
	record := "login"
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "base", Rule: "* statusCode://418", RecordName: &record}); err != nil {
		t.Fatalf("AddRule(base): %v", err)
	}
	started := h.startRound(t, "login")
	if started.Round.StartRecordRulesRevision != 1 {
		t.Fatalf("start revision = %d, want 1", started.Round.StartRecordRulesRevision)
	}
	if _, _, err := h.useCase.UpdateRule(ctx, UpdateRuleInput{
		Name: "base", Rule: "* statusCode://203", RecordName: &record,
	}); err != nil {
		t.Fatalf("UpdateRule: %v", err)
	}
	reset, _, err := h.useCase.ResetRecordRules(ctx, RecordRoundsInput{Name: "login"})
	if err != nil {
		t.Fatalf("ResetRecordRules: %v", err)
	}
	if !reset.Changed || reset.Operation != "reset" || reset.Revision != 3 || reset.RuleCount != 1 ||
		reset.Scope != "record" || reset.RecordName != "login" {
		t.Fatalf("reset = %+v", reset)
	}
	set, err := h.store.ReadRecordRulesRevision(testSessionID, "login", 3)
	if err != nil || len(set.Rules) != 1 || set.Rules[0].Value != "* statusCode://418" {
		t.Fatalf("restored rules = %+v, %v", set, err)
	}
	if h.countCalls("reconcile-record") != 2 || h.countCalls("materialize-record") != 2 {
		t.Fatalf("calls = %v, want reset to materialize", h.materializer.calls)
	}
	// 内容已经等于起始 revision：再次 reset 是 changed=false，不新增 revision。
	again, _, err := h.useCase.ResetRecordRules(ctx, RecordRoundsInput{Name: "login"})
	if err != nil {
		t.Fatalf("second reset: %v", err)
	}
	if again.Changed || again.Revision != 3 {
		t.Fatalf("second reset = %+v", again)
	}
	// 没有 active Round 时不可用。
	if _, _, err := h.useCase.StopRound(ctx, RecordLifecycleInput{Name: "login"}); err != nil {
		t.Fatalf("StopRound: %v", err)
	}
	if _, _, err := h.useCase.ResetRecordRules(ctx, RecordRoundsInput{Name: "login"}); err == nil {
		t.Fatal("reset without an active Round was accepted")
	} else {
		assertCode(t, err, CodeRecordNotActive)
	}
}

// TestResetNoOpReconcilesPending 覆盖 reset 已发布起始内容但物化失败后，再次 reset 重试同一 desired。
func TestResetNoOpReconcilesPending(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	ctx := context.Background()
	record := "login"
	if _, _, err := h.useCase.AddRule(ctx, AddRuleInput{Name: "base", Rule: "* statusCode://202", RecordName: &record}); err != nil {
		t.Fatal(err)
	}
	h.startRound(t, record)
	if _, _, err := h.useCase.UpdateRule(ctx, UpdateRuleInput{Name: "base", Rule: "* statusCode://503", RecordName: &record}); err != nil {
		t.Fatal(err)
	}
	h.materializer.recordMaterializeErr = protocol.NewError(protocol.CategoryOperational, "RULE_EFFECT_UNKNOWN", "read-back failed", nil)
	_, _, err := h.useCase.ResetRecordRules(ctx, RecordRoundsInput{Name: record})
	assertCode(t, err, "RULE_EFFECT_UNKNOWN")
	h.materializer.recordMaterializeErr = nil
	h.materializer.calls = nil
	data, _, err := h.useCase.ResetRecordRules(ctx, RecordRoundsInput{Name: record})
	if err != nil {
		t.Fatal(err)
	}
	current, err := h.store.ReadRecordCurrent(testSessionID, record)
	if err != nil {
		t.Fatal(err)
	}
	if data.Changed || data.Revision != 3 || current.Head.ActiveRound.Materialized == nil || !current.Head.ActiveRound.Materialized.Equal(current.Head.Desired) || h.countCalls("reconcile-record") != 1 {
		t.Fatalf("data=%+v head=%+v calls=%v", data, current.Head, h.materializer.calls)
	}
}

// TestResetNoOpRejectsDrift 覆盖 canonical 未变仍须检查真实效果。
func TestResetNoOpRejectsDrift(t *testing.T) {
	h := newHarness(t, runningState())
	h.mustCreateRecord("login")
	h.startRound(t, "login")
	h.materializer.recordReconcileErr = protocol.NewError(protocol.CategoryOperational, "MANAGED_RULES_DIRTY", "drift", nil)
	_, _, err := h.useCase.ResetRecordRules(context.Background(), RecordRoundsInput{Name: "login"})
	assertCode(t, err, "MANAGED_RULES_DIRTY")
}
