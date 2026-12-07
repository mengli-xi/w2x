package kill

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/killstore"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/proc"
)

// TestKillStoppedSession 覆盖 clean stopped 的 kill：storage/state 都被删除，回执 completed。
func TestKillStoppedSession(t *testing.T) {
	h := newHarness(t)
	stopped, p := h.seedStopped("alpha")
	path, err := h.repo.StatePath(stopped.ID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	result, killErr := h.kill("alpha", false)
	if killErr != nil {
		t.Fatalf("kill: %v", killErr)
	}
	if !result.Changed {
		t.Fatalf("changed = false, want true")
	}
	if result.Receipt.Phase != killstore.PhaseCompleted || !result.Receipt.NameMappingFinalized {
		t.Fatalf("receipt = %+v", result.Receipt)
	}
	if _, statErr := os.Stat(p.StorageDir); !os.IsNotExist(statErr) {
		t.Fatalf("storage must be deleted: %v", statErr)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("state must be deleted: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Dir(path)); !os.IsNotExist(statErr) {
		t.Fatalf("state directory must be removed: %v", statErr)
	}
	record, err := h.repo.ReadNameRecord("alpha")
	if err != nil {
		t.Fatalf("ReadNameRecord: %v", err)
	}
	if record != nil {
		t.Fatalf("name mapping must be finalized: %+v", record)
	}
	if h.process.stopCount() != 0 {
		t.Fatalf("stopped session must not signal any process")
	}
}

// TestKillRunningSession 覆盖 running 的完整证明 + 进程停止 + 全部资源删除。
func TestKillRunningSession(t *testing.T) {
	h := newHarness(t)
	running, p := h.seedRunning("beta")
	result, err := h.kill(running.ID, false)
	if err != nil {
		t.Fatalf("kill: %v", err)
	}
	if h.process.stopCount() != 1 {
		t.Fatalf("stop calls = %d, want 1", h.process.stopCount())
	}
	if result.Receipt.Resources.Process != killstore.StatusDeleted {
		t.Fatalf("process status = %s", result.Receipt.Resources.Process)
	}
	if _, statErr := os.Stat(p.StorageDir); !os.IsNotExist(statErr) {
		t.Fatalf("storage must be deleted: %v", statErr)
	}
	for _, path := range []string{p.ConfigPath, p.MetadataFile} {
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Fatalf("%s must be deleted: %v", path, statErr)
		}
	}
	if h.state(running.ID) != nil {
		t.Fatalf("state must be deleted")
	}
}

// TestKillNeedsRecoveryStop 覆盖 needs-recovery/origin=stop 的 kill。
func TestKillNeedsRecoveryStop(t *testing.T) {
	h := newHarness(t)
	recovery, _ := h.seedRecoveringStop("gamma", []session.StoppingStage{session.StopProofVerified})
	result, err := h.kill("gamma", false)
	if err != nil {
		t.Fatalf("kill: %v", err)
	}
	if result.Receipt.Phase != killstore.PhaseCompleted {
		t.Fatalf("receipt phase = %s", result.Receipt.Phase)
	}
	if h.state(recovery.ID) != nil {
		t.Fatalf("state must be deleted")
	}
}

// TestKillRejectsWhenGoneProcessStillServesNonce 覆盖记录 PID 消失但端口仍以本次 nonce 应答。
func TestKillRejectsWhenGoneProcessStillServesNonce(t *testing.T) {
	h := newHarness(t)
	running, p := h.seedRunning("delta")
	h.identity.remove(seedPID)
	h.control.setIdentity(seedNonce, true)
	_, err := h.kill("delta", false)
	h.requireCode(err, CodeOwnershipUnproven)
	if h.state(running.ID) == nil {
		t.Fatalf("state must be preserved")
	}
	if _, statErr := os.Stat(p.StorageDir); statErr != nil {
		t.Fatalf("storage must be preserved: %v", statErr)
	}
	if h.receipt(running.ID) != nil {
		t.Fatalf("no receipt may be written before the proof passes")
	}
	if h.process.stopCount() != 0 {
		t.Fatalf("no signal may be sent when the proof fails")
	}
}

// TestKillProofFailureHasZeroSideEffects 覆盖 unknown/reused 身份与组合证明失败。
func TestKillProofFailureHasZeroSideEffects(t *testing.T) {
	cases := []struct {
		name  string
		setup func(h *harness)
	}{
		{"identity-unknown", func(h *harness) { h.identity.setUnknown(seedPID, process.ReasonTimeout) }},
		{"pid-reused", func(h *harness) { h.identity.setLive(seedPID, seedPID+1000) }},
		{"composite-proof-failure", func(h *harness) { h.process.setProofFailure(&proc.ProofFailure{Reason: "NONCE_MISMATCH"}) }},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			h := newHarness(t)
			running, p := h.seedRunning("epsilon")
			testCase.setup(h)
			_, err := h.kill("epsilon", false)
			h.requireCode(err, CodeOwnershipUnproven)
			if h.state(running.ID) == nil {
				t.Fatalf("state must be preserved")
			}
			if _, statErr := os.Stat(p.StorageDir); statErr != nil {
				t.Fatalf("storage must be preserved: %v", statErr)
			}
			if h.receipt(running.ID) != nil {
				t.Fatalf("no receipt may be written before the proof passes")
			}
			if h.process.stopCount() != 0 {
				t.Fatalf("no signal may be sent when the proof fails")
			}
		})
	}
}

// TestKillReceiptCapacityHasZeroSideEffects 覆盖容量不足时零副作用。
func TestKillReceiptCapacityHasZeroSideEffects(t *testing.T) {
	h := newHarness(t)
	stopped, p := h.seedStopped("zeta")
	// 用极小的账本上限模拟 10 MiB 已经被占满：prepared 阶段就要拒绝，而不是先删一点。
	small, err := killstore.NewStore(killstore.Options{
		Paths: h.paths, Locks: h.locks, Clock: h.clock, Identity: h.identity,
		PID: claimantPID, MaxStoreBytes: 512,
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	h.deps.Store = small
	h.useCase = h.newUseCase()
	_, killErr := h.kill("zeta", false)
	h.requireCode(killErr, killstore.CodeCapacity)
	if h.state(stopped.ID) == nil {
		t.Fatalf("state must be preserved")
	}
	if _, statErr := os.Stat(p.StorageDir); statErr != nil {
		t.Fatalf("storage must be preserved: %v", statErr)
	}
	if got := h.receipt(stopped.ID); got != nil {
		t.Fatalf("no receipt may be written on capacity failure: %+v", got)
	}
}

// TestKillResumesFromEveryBatch 覆盖“每批删除后崩溃再 kill 能继续完成”。
func TestKillResumesFromEveryBatch(t *testing.T) {
	cases := []struct {
		name     string
		progress killingProgress
	}{
		{"after-commit", killingProgress{}},
		{"after-process", killingProgress{process: true}},
		{"after-storage", killingProgress{process: true, storage: true}},
		{"after-runtime", killingProgress{process: true, storage: true, runtime: true}},
		{"after-operations", killingProgress{process: true, storage: true, runtime: true, operations: true}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			h := newHarness(t)
			killing, _, p := h.seedKilling("eta", testCase.progress)
			result, err := h.kill(killing.ID, false)
			if err != nil {
				t.Fatalf("kill: %v (%#v)", err, protocol.FromError(err).Details)
			}
			if result.Receipt.Phase != killstore.PhaseCompleted {
				t.Fatalf("receipt phase = %s", result.Receipt.Phase)
			}
			if h.state(killing.ID) != nil {
				t.Fatalf("state must be deleted")
			}
			if _, statErr := os.Stat(p.StorageDir); !os.IsNotExist(statErr) {
				t.Fatalf("storage must be deleted: %v", statErr)
			}
			if result.Receipt.Resources.Storage != killstore.StatusDeleted {
				t.Fatalf("storage status = %s", result.Receipt.Resources.Storage)
			}
		})
	}
}

// TestKillRetriesCheckpoint1InterruptedState 覆盖“检查点 1 的 kill 被打断”之后的重试。
//
// 检查点 1 写出的 killing state 没有 config 槽位；当前 reader 必须能读这份 session.json，并在内存里
// 补成 config=pending。重试时 config 批次先确认配置子树不存在（或删除它），再继续 state 批次，最终
// 收敛成 completed，而不是卡在 SESSION_STATE_SCHEMA_INVALID。
func TestKillRetriesCheckpoint1InterruptedState(t *testing.T) {
	h := newHarness(t)
	killing, _, p := h.seedKilling("nu",
		killingProgress{process: true, storage: true, runtime: true, operations: true})
	// 真实现场里检查点 1 的 Session 可能已经有规则的本地配置子树；kill 的 config 批次必须真的删掉它。
	sessionDirectory := filepath.Join(h.paths.SessionsRoot(), killing.ID)
	if err := os.MkdirAll(filepath.Join(sessionDirectory, "values"), 0o700); err != nil {
		t.Fatalf("mkdir values: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionDirectory, "values", "snapshot-0.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write value snapshot: %v", err)
	}
	h.downgradeStateToCheckpoint1(killing.ID)

	result, err := h.kill(killing.ID, false)
	if err != nil {
		t.Fatalf("kill: %v (%#v)", err, protocol.FromError(err).Details)
	}
	if result.Receipt.Phase != killstore.PhaseCompleted {
		t.Fatalf("phase = %s", result.Receipt.Phase)
	}
	if result.Receipt.Resources.Config != killstore.StatusDeleted {
		t.Fatalf("resources.config = %s, want deleted", result.Receipt.Resources.Config)
	}
	if result.Receipt.Resources.State != killstore.StatusDeleted {
		t.Fatalf("resources.state = %s, want deleted", result.Receipt.Resources.State)
	}
	steps := map[killstore.Step]bool{}
	for _, step := range result.Receipt.CompletedSteps {
		steps[step] = true
	}
	if !steps[killstore.StepConfig] || !steps[killstore.StepState] {
		t.Fatalf("completedSteps = %v, want config and state", result.Receipt.CompletedSteps)
	}
	if _, statErr := os.Stat(filepath.Join(sessionDirectory, "values")); !os.IsNotExist(statErr) {
		t.Fatalf("config subtree must be deleted: %v", statErr)
	}
	if h.state(killing.ID) != nil {
		t.Fatalf("state must be deleted")
	}
	if _, statErr := os.Stat(p.StorageDir); !os.IsNotExist(statErr) {
		t.Fatalf("storage must be deleted: %v", statErr)
	}
}

// TestKillResumeIgnoresNonceAfterCommit 覆盖 commit 之后不再用 nonce 拒绝。
func TestKillResumeIgnoresNonceAfterCommit(t *testing.T) {
	t.Run("pid-missing", func(t *testing.T) {
		h := newHarness(t)
		killing, _, _ := h.seedKillingRunning("theta", killingProgress{})
		h.identity.remove(seedPID)
		// 端口仍以 nonce 应答：commit 之后这条不能再生效。
		h.control.setIdentity(seedNonce, true)
		result, err := h.kill(killing.ID, false)
		if err != nil {
			t.Fatalf("kill: %v", err)
		}
		if result.Receipt.Phase != killstore.PhaseCompleted {
			t.Fatalf("phase = %s", result.Receipt.Phase)
		}
	})
	t.Run("pid-reused", func(t *testing.T) {
		h := newHarness(t)
		killing, _, _ := h.seedKillingRunning("iota", killingProgress{})
		h.identity.setLive(seedPID, seedPID+500)
		if _, err := h.kill(killing.ID, false); err != nil {
			t.Fatalf("kill: %v", err)
		}
		if h.state(killing.ID) != nil {
			t.Fatalf("state must be deleted")
		}
	})
	t.Run("identity-unknown", func(t *testing.T) {
		h := newHarness(t)
		killing, _, _ := h.seedKillingRunning("kappa", killingProgress{})
		h.identity.setUnknown(seedPID, process.ReasonIOFailed)
		_, err := h.kill(killing.ID, false)
		h.requireCode(err, CodeOwnershipUnproven)
		if h.state(killing.ID) == nil {
			t.Fatalf("killing state must be preserved for the next retry")
		}
	})
}

// TestKillIncompleteOnBudgetExhausted 覆盖预算用尽返回 SESSION_KILL_INCOMPLETE 并可继续。
func TestKillIncompleteOnBudgetExhausted(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning("lambda")
	h.deps.Limits = Limits{
		ProcessDeadline: time.Nanosecond,
		DeleteDeadline:  time.Nanosecond,
		ProbeTimeout:    time.Second,
		ProofDeadline:   time.Second,
	}
	h.useCase = h.newUseCase()
	_, err := h.kill("lambda", false)
	pe := h.requireCode(err, CodeKillIncomplete)
	if retryable, _ := pe.Details["retryable"].(bool); !retryable {
		t.Fatalf("details.retryable = %v", pe.Details["retryable"])
	}
	if pe.Details["pendingStep"] != string(killstore.StepProcess) {
		t.Fatalf("pendingStep = %v", pe.Details["pendingStep"])
	}
	state := h.state(running.ID)
	if state == nil || state.Lifecycle() != session.StatusKilling {
		t.Fatalf("state must stay killing, got %v", state)
	}
	// 预算恢复后同一 UUID 继续完成。
	h.deps.Limits = DefaultLimits()
	h.useCase = h.newUseCase()
	result, retryErr := h.kill(running.ID, false)
	if retryErr != nil {
		t.Fatalf("retry: %v", retryErr)
	}
	if result.Receipt.Phase != killstore.PhaseCompleted {
		t.Fatalf("phase = %s", result.Receipt.Phase)
	}
}

// TestKillIdempotentRetryByUUID 覆盖 UUID 重复 kill。
func TestKillIdempotentRetryByUUID(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("mu")
	first, err := h.kill(stopped.ID, false)
	if err != nil {
		t.Fatalf("kill: %v", err)
	}
	second, err := h.kill(stopped.ID, false)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if second.Changed {
		t.Fatalf("changed must be false on idempotent retry")
	}
	if len(second.Warnings) == 0 || second.Warnings[0].Code != WarningAlreadyKilled {
		t.Fatalf("warnings = %+v", second.Warnings)
	}
	if second.Receipt.IdempotentRetryCount != 1 {
		t.Fatalf("retry count = %d", second.Receipt.IdempotentRetryCount)
	}
	if second.Receipt.DeletedAt == nil || first.Receipt.DeletedAt == nil ||
		*second.Receipt.DeletedAt != *first.Receipt.DeletedAt {
		t.Fatalf("deletedAt must not change on retry")
	}
}

// TestKillNameNeverFallsBackToHistory 覆盖 name selector 只解析 current mapping。
func TestKillNameNeverFallsBackToHistory(t *testing.T) {
	t.Run("missing-mapping", func(t *testing.T) {
		h := newHarness(t)
		if _, err := h.kill("missing-name", false); !isCode(err, CodeNotFound) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("reused-name-targets-new-session", func(t *testing.T) {
		h := newHarness(t)
		oldSession, _ := h.seedStopped("nu")
		if _, err := h.kill("nu", false); err != nil {
			t.Fatalf("kill old: %v", err)
		}
		fresh, _ := h.seedStopped("nu")
		if fresh.ID == oldSession.ID {
			t.Fatalf("test seed reused the same UUID")
		}
		if _, err := h.kill("nu", false); err != nil {
			t.Fatalf("kill new: %v", err)
		}
		if h.state(fresh.ID) != nil {
			t.Fatalf("the current name mapping must be killed, not the historical receipt")
		}
	})
}

// TestKillReservationOnly 覆盖 reserved name + 缺失 state 的 kill。
func TestKillReservationOnly(t *testing.T) {
	h := newHarness(t)
	name, sessionID := h.seedReservedName("xi")
	result, err := h.kill(name, false)
	if err != nil {
		t.Fatalf("kill: %v", err)
	}
	if result.Receipt.Phase != killstore.PhaseCompleted || !result.Receipt.NameMappingFinalized {
		t.Fatalf("receipt = %+v", result.Receipt)
	}
	if result.Receipt.Target.Kind != killstore.TargetNameReservation {
		t.Fatalf("target = %+v", result.Receipt.Target)
	}
	if h.state(sessionID) != nil {
		t.Fatalf("no state should exist")
	}
	record, err := h.repo.ReadNameRecord(name)
	if err != nil || record != nil {
		t.Fatalf("reservation must be removed: %+v (%v)", record, err)
	}
	// UUID 再 kill 一次是幂等成功。
	again, err := h.kill(sessionID, false)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if again.Changed {
		t.Fatalf("changed = true on idempotent retry")
	}
}

// TestKillSharedWorkspacesRequireForce 覆盖多 workspace guard 与 --force。
//
// 两个 workspace 都必须有真实目录、真实 forward binding 与一致的 reverse 条目，才会被计入
// active；reverse-only 的条目按损坏处理，不能冒充共享保护。
func TestKillSharedWorkspacesRequireForce(t *testing.T) {
	h := newHarness(t)
	stopped, p := h.seedStopped("omicron")
	first := seedWorkspace(t, h, "w1", "60000000-0000-4000-8000-000000000801", stopped.ID, stopped.Name)
	second := seedWorkspace(t, h, "w2", "60000000-0000-4000-8000-000000000802", stopped.ID, stopped.Name)
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(stopped.ID), lock.OperationSessionKill, "60000000-0000-4000-8000-000000000777")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	meta := stopped.Meta
	meta.Revision = stopped.Revision + 1
	meta.UpdatedAt = h.now()
	meta.Attachments = []session.Attachment{
		workspace.ProjectAttachment(first),
		workspace.ProjectAttachment(second),
	}
	next := &session.StoppedState{
		Meta: meta, Status: session.StatusStopped, Storage: stopped.Storage, LastRun: stopped.LastRun,
		Resources: stopped.Resources, ActiveRound: nil, FailureAudit: stopped.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, stopped.Revision, next); err != nil {
		t.Fatalf("CompareAndSwapState: %v", err)
	}
	_ = h.locks.Release(sessionLock)
	_, killErr := h.kill("omicron", false)
	h.requireCode(killErr, CodeSharedByWorkspaces)
	if _, statErr := os.Stat(p.StorageDir); statErr != nil {
		t.Fatalf("storage must be preserved: %v", statErr)
	}
	// 零副作用：binding 与 state 都还在。
	if _, readErr := h.bindings.Read(workspace.Canonical{Path: first.WorkspacePath, Hash: first.WorkspaceHash}); readErr != nil {
		t.Fatalf("binding must be preserved: %v", readErr)
	}
	result, forceErr := h.kill("omicron", true)
	if forceErr != nil {
		t.Fatalf("force kill: %v", forceErr)
	}
	if len(result.Receipt.DetachedWorkspaces) != 2 {
		t.Fatalf("detachedWorkspaces = %v", result.Receipt.DetachedWorkspaces)
	}
	if result.Receipt.Resources.WorkspaceBindings != killstore.StatusDeleted {
		t.Fatalf("workspaceBindings = %s", result.Receipt.Resources.WorkspaceBindings)
	}
	for _, binding := range []workspace.Binding{first, second} {
		read, readErr := h.bindings.Read(workspace.Canonical{Path: binding.WorkspacePath, Hash: binding.WorkspaceHash})
		if readErr != nil || read != nil {
			t.Fatalf("binding must be removed: %+v err=%v", read, readErr)
		}
	}
}

// seedWorkspace 创建真实 workspace 目录并写入 forward binding。
func seedWorkspace(t *testing.T, h *harness, name, bindingID, sessionID, sessionName string) workspace.Binding {
	t.Helper()
	dir := filepath.Join(h.home, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	canonical, err := workspace.OSIdentity{Cwd: func() (string, error) { return dir, nil }}.Current()
	if err != nil {
		t.Fatalf("workspace identity: %v", err)
	}
	binding := workspace.Binding{
		SchemaVersion: workspace.BindingSchemaVersion,
		BindingID:     bindingID,
		WorkspacePath: canonical.Path,
		WorkspaceHash: canonical.Hash,
		SessionID:     sessionID,
		SessionName:   sessionName,
		AttachedAt:    h.now(),
	}
	if err := h.bindings.Write(binding); err != nil {
		t.Fatalf("write binding: %v", err)
	}
	return binding
}

// isCode 判断错误是否是指定稳定 code。
func isCode(err error, code string) bool {
	if err == nil {
		return false
	}
	return protocol.FromError(err).Code == code
}

// seedPreparedReservation 预置“reservation-only kill 在 commit 前崩溃”的现场。
//
// claimantPID 扮演上一次 kill 进程：claimantAlive=false 时它的 birth token 已被证明消失。
func (h *harness) seedPreparedReservation(t *testing.T, name string, claimantPID int) (string, string) {
	t.Helper()
	reservedName, sessionID := h.seedReservedName(name)
	h.identity.setLive(claimantPID, claimantPID)
	otherStore, err := killstore.NewStore(killstore.Options{
		Paths: h.paths, Locks: h.locks, Clock: h.clock, Identity: h.identity, PID: claimantPID,
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	operationID, _ := h.newUUID()
	receiptID, _ := h.newUUID()
	claimToken, _ := h.newUUID()
	if _, err := otherStore.Reserve(context.Background(), killstore.ReserveInput{
		OperationID: operationID, ReceiptID: receiptID, SessionID: sessionID, SessionName: reservedName,
		Target: killstore.Target{Kind: killstore.TargetNameReservation}, ClaimToken: claimToken,
	}); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	return reservedName, sessionID
}

// TestKillReservationAdoptsStaleClaim 覆盖上一次 reservation-only kill 崩溃后接管并收尾。
func TestKillReservationAdoptsStaleClaim(t *testing.T) {
	h := newHarness(t)
	const claimant = 9999
	name, sessionID := h.seedPreparedReservation(t, "rho", claimant)
	h.identity.remove(claimant)
	result, err := h.kill(name, false)
	if err != nil {
		t.Fatalf("kill: %v", err)
	}
	if result.Receipt.Phase != killstore.PhaseCompleted || !result.Receipt.NameMappingFinalized {
		t.Fatalf("receipt = %+v", result.Receipt)
	}
	if h.state(sessionID) != nil {
		t.Fatalf("no state should exist")
	}
	record, err := h.repo.ReadNameRecord(name)
	if err != nil || record != nil {
		t.Fatalf("name record must be finalized: %+v (%v)", record, err)
	}
	// UUID retry 是幂等成功。
	again, err := h.kill(sessionID, false)
	if err != nil || again.Changed {
		t.Fatalf("retry = %+v (%v)", again, err)
	}
}

// TestKillReservationRejectsLiveClaim 覆盖 live claim 不抢占。
func TestKillReservationRejectsLiveClaim(t *testing.T) {
	h := newHarness(t)
	const claimant = 8888
	name, _ := h.seedPreparedReservation(t, "sigma", claimant)
	// claimant 仍存活：另一个进程不能接管它的 destructive 授权。
	_, err := h.kill(name, false)
	h.requireCode(err, killstore.CodeBusy)
}

// TestKillResumePromotesPreparedReceipt 覆盖“state=killing 但回执仍是 prepared”的落后镜像。
func TestKillResumePromotesPreparedReceipt(t *testing.T) {
	h := newHarness(t)
	killing, _, _ := h.seedKilling("tau", killingProgress{})
	if _, err := h.store.Mutate(killing.ID, killing.Operation.OperationID, func(receipt *killstore.Receipt) error {
		receipt.Phase = killstore.PhasePreparedCapacity
		return nil
	}); err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	result, err := h.kill(killing.ID, false)
	if err != nil {
		t.Fatalf("kill: %v", err)
	}
	if result.Receipt.Phase != killstore.PhaseCompleted {
		t.Fatalf("phase = %s", result.Receipt.Phase)
	}
}

// TestKillRefusesCompletedReceiptWithLiveState 覆盖回执与 state 互相矛盾的组合。
func TestKillRefusesCompletedReceiptWithLiveState(t *testing.T) {
	h := newHarness(t)
	stopped, p := h.seedStopped("upsilon")
	// 手工制造矛盾现场：state 仍存在，但已有 completed 回执。
	input := reserveInputFor(h, stopped.ID, stopped.Name)
	if _, err := h.store.Reserve(context.Background(), input); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if _, err := h.store.Mutate(stopped.ID, input.OperationID, func(receipt *killstore.Receipt) error {
		receipt.Phase = killstore.PhaseCompleted
		stamp := session.FormatTimestamp(h.clock.Now())
		receipt.DeletedAt = &stamp
		receipt.NameMappingFinalized = true
		return nil
	}); err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	_, err := h.kill(stopped.ID, false)
	h.requireCode(err, killstore.CodeCorrupt)
	if h.state(stopped.ID) == nil {
		t.Fatalf("state must be preserved")
	}
	if _, statErr := os.Stat(p.StorageDir); statErr != nil {
		t.Fatalf("storage must be preserved: %v", statErr)
	}
}

// TestKillInterruptedCreation 覆盖 creating/needs-recovery(new) 的 kill 与不可证明的 candidate。
func TestKillInterruptedCreation(t *testing.T) {
	t.Run("creating-candidate-planned", func(t *testing.T) {
		h := newHarness(t)
		creating, _ := h.seedCreatingCandidate("phi", session.CandidateStagePlanned)
		result, err := h.kill("phi", false)
		if err != nil {
			t.Fatalf("kill: %v", err)
		}
		if result.Receipt.Phase != killstore.PhaseCompleted {
			t.Fatalf("phase = %s", result.Receipt.Phase)
		}
		if h.state(creating.ID) != nil {
			t.Fatalf("state must be deleted")
		}
	})
	t.Run("needs-recovery-new-candidate-planned", func(t *testing.T) {
		h := newHarness(t)
		recovery, _ := h.seedRecoveringNew("chi")
		if _, err := h.kill(recovery.ID, false); err != nil {
			t.Fatalf("kill: %v", err)
		}
		if h.state(recovery.ID) != nil {
			t.Fatalf("state must be deleted")
		}
	})
	t.Run("creating-spawn-started-is-unproven", func(t *testing.T) {
		h := newHarness(t)
		creating, _ := h.seedCreatingCandidate("psi", session.CandidateStageSpawnStarted)
		_, err := h.kill("psi", false)
		h.requireCode(err, CodeOwnershipUnproven)
		if h.state(creating.ID) == nil {
			t.Fatalf("state must be preserved when the candidate has no observed identity")
		}
	})
	t.Run("creating-spawn-observed-stops-process", func(t *testing.T) {
		h := newHarness(t)
		creating, _ := h.seedCreatingCandidate("omega", session.CandidateStageSpawnObserved)
		h.identity.setLive(seedPID, seedPID)
		if err := writeMetadata(h.seedPlan(creating.ID), seedPID); err != nil {
			t.Fatalf("write metadata: %v", err)
		}
		if _, err := h.kill("omega", false); err != nil {
			t.Fatalf("kill: %v", err)
		}
		if h.process.stopCount() != 1 {
			t.Fatalf("stop calls = %d, want 1", h.process.stopCount())
		}
		if h.state(creating.ID) != nil {
			t.Fatalf("state must be deleted")
		}
	})
}

// TestKillRemovesObserverState 覆盖 runtime 批次一并删除观察者状态目录（ADR 0019 R33）。
//
// kill 不等活着的观察者，也不给它们发信号：这里只验证目录与其中文件被删除，且回执 runtime 状态不是
// pending。
func TestKillRemovesObserverState(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning("observer-state")
	directory, err := h.paths.ObserversDirectory(running.ID)
	if err != nil {
		t.Fatalf("ObserversDirectory: %v", err)
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	stateFile := filepath.Join(directory, "70000000-0000-4000-8000-0000000000e1.json")
	if err := os.WriteFile(stateFile, []byte(`{"schemaVersion":1}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	result, killErr := h.kill("observer-state", false)
	if killErr != nil {
		t.Fatalf("kill: %v", killErr)
	}
	if _, err := os.Lstat(directory); !os.IsNotExist(err) {
		t.Fatalf("observer directory must be removed: %v", err)
	}
	if status := result.Receipt.Resources.Runtime; status != killstore.StatusDeleted {
		t.Fatalf("resources.runtime = %s", status)
	}
}

// TestKillKeepsUnsafeObserverState 覆盖观察者目录里的符号链接让 runtime 批次 fail closed。
//
// 目录内容不安全时不能把“看起来像观察者目录”的路径整段删掉，kill 必须报 incomplete 并保留现场。
func TestKillKeepsUnsafeObserverState(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning("observer-unsafe")
	directory, err := h.paths.ObserversDirectory(running.ID)
	if err != nil {
		t.Fatalf("ObserversDirectory: %v", err)
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	victim := filepath.Join(h.home, "victim-observer.json")
	if err := os.WriteFile(victim, []byte("{}"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Symlink(victim, filepath.Join(directory, "70000000-0000-4000-8000-0000000000e2.json")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	_, killErr := h.kill("observer-unsafe", false)
	h.requireCode(killErr, CodeKillIncomplete)
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("symlink target must be untouched: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(directory, "70000000-0000-4000-8000-0000000000e2.json")); err != nil {
		t.Fatalf("symlink must be left in place: %v", err)
	}
}
