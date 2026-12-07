package create

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// TestRunReconcilesStaleCandidateAtEveryCheckpoint 覆盖“在任一 checkpoint 之后崩溃”的重启行为。
//
// 对每个阶段构造一份遗留 creating state（模拟崩溃现场），再执行同名 new：能证明清理完整的必须
// 收敛后重新创建，不能证明归属的必须进入 needs-recovery。
func TestRunReconcilesStaleCandidateAtEveryCheckpoint(t *testing.T) {
	cases := []struct {
		name         string
		stage        session.CandidateStage
		withMetadata bool
	}{
		{"candidate-planned", session.CandidateStagePlanned, false},
		{"spawn-started-no-metadata", session.CandidateStageSpawnStarted, false},
		{"spawn-started-process-gone", session.CandidateStageSpawnStarted, true},
		{"spawn-observed", session.CandidateStageSpawnObserved, true},
		{"preflight", session.CandidateStagePreflight, true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			h := newHarness(t, 18080)
			digest := seededDigest(t, "stale")
			sessionID, _ := seedCreatingRecord(t, h, "stale", digest)
			seeded := seedCandidate(t, h, sessionID, "stale", digest, testCase.stage, testCase.withMetadata)
			// spawn-started-process-gone：metadata 已写出但进程已退出，identity 必须报告 missing。
			if testCase.name == "spawn-started-process-gone" {
				h.identity.missing[seedMetadataPID] = true
			}

			result, err := h.run(Input{Name: "stale", GlobalPlugins: true})
			if err != nil {
				t.Fatalf("Run: %v details=%v", err, protocolErrorDetails(err))
			}
			if !result.Recovered {
				t.Fatalf("result = %+v, want recovered", result)
			}
			if result.PreviousLifecycle == nil || *result.PreviousLifecycle != session.StatusCreating {
				t.Fatalf("previousLifecycle = %v", result.PreviousLifecycle)
			}
			assertNoWarningCode(t, result, "SESSION_NAME_ACTIVATION_PENDING")
			assertWarningCode(t, result, warningStaleAttemptRecovered)
			if result.State.ID != sessionID {
				t.Fatalf("session id changed: %s != %s", result.State.ID, sessionID)
			}
			// 旧 candidate 的全部 owned artifacts 必须消失。
			for _, path := range []string{seeded.ConfigPath, seeded.MetadataFile, seeded.ErrorFile, seeded.StorageDir} {
				if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("%s must be removed: %v", path, statErr)
				}
			}
			if state := h.onlyState(); state.Lifecycle() != session.StatusRunning {
				t.Fatalf("state = %#v", state)
			}
		})
	}
}

// TestRunNeedsRecoveryWhenStaleIdentityUnknown 覆盖“无法证明进程已退出”：绝不 signal，进入 needs-recovery。
func TestRunNeedsRecoveryWhenStaleIdentityUnknown(t *testing.T) {
	h := newHarness(t, 18080)
	digest := seededDigest(t, "unknown")
	sessionID, _ := seedCreatingRecord(t, h, "unknown", digest)
	seedCandidate(t, h, sessionID, "unknown", digest, session.CandidateStageSpawnStarted, true)
	h.identity.unknown[4242] = true

	_, err := h.run(Input{Name: "unknown", GlobalPlugins: true})
	h.requireCode(err, CodeNeedsRecovery)
	if h.process.stopped != 0 {
		t.Fatalf("stop must not be invoked without identity: %d", h.process.stopped)
	}
	state := h.onlyState()
	recovery, ok := state.(*session.RecoveringNewState)
	if !ok {
		t.Fatalf("state = %#v", state)
	}
	if len(recovery.Residuals) != 1 || recovery.Residuals[0].ReasonCode != "process-identity-unknown" {
		t.Fatalf("residuals = %+v", recovery.Residuals)
	}
	// 再次 new 仍然是 SESSION_NEEDS_RECOVERY，不会重新 spawn。
	if _, err := h.run(Input{Name: "unknown", GlobalPlugins: true}); err == nil {
		t.Fatalf("second new must fail")
	}
	if len(h.process.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0", len(h.process.spawns))
	}
}

// TestRunNeedsRecoveryWhenStaleStopIncomplete 覆盖归属可证明但 stop 未收敛的 stale candidate。
func TestRunNeedsRecoveryWhenStaleStopIncomplete(t *testing.T) {
	h := newHarness(t, 18080)
	digest := seededDigest(t, "stuck")
	sessionID, _ := seedCreatingRecord(t, h, "stuck", digest)
	seedCandidate(t, h, sessionID, "stuck", digest, session.CandidateStagePreflight, true)
	h.process.setConfig(fakeProcessConfig{
		stop: func(context.Context, plan.Plan) (proc.StopResult, error) {
			return proc.StopResult{
				Complete:  false,
				Proven:    true,
				Residuals: []proc.Residual{{Kind: proc.ResidualArtifact, Target: "config", Reason: "ARTIFACT_REMOVE_FAILED"}},
			}, nil
		},
	})
	_, err := h.run(Input{Name: "stuck", GlobalPlugins: true})
	h.requireCode(err, CodeNeedsRecovery)
	state := h.onlyState()
	recovery, ok := state.(*session.RecoveringNewState)
	if !ok {
		t.Fatalf("state = %#v", state)
	}
	if len(recovery.Residuals) != 1 || recovery.Residuals[0].Kind != session.ResidualConfig {
		t.Fatalf("residuals = %+v", recovery.Residuals)
	}
	if len(h.process.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0", len(h.process.spawns))
	}
}

// TestRunKeepsCandidateBudgetAfterStaleReconcile 覆盖“崩溃重试后本次调用仍有完整尝试预算”。
//
// reconcile 退休的 candidate 属于上一次调用；它占了一条退休摘要，但本次调用仍必须能尝试
// MaxCandidateCount 个新 candidate，否则§7.4 的“清理完整后继续创建”会退化成零次尝试。
func TestRunKeepsCandidateBudgetAfterStaleReconcile(t *testing.T) {
	h := newHarness(t, 18080, 18081, 18082)
	digest := seededDigest(t, "budget")
	sessionID, _ := seedCreatingRecord(t, h, "budget", digest)
	seedRetiredCandidates(t, h, sessionID, 2)
	seedCandidate(t, h, sessionID, "budget", digest, session.CandidateStageSpawnStarted, true)
	h.process.setConfig(fakeProcessConfig{
		ownership: func(context.Context, int, plan.Plan) (proc.OwnershipProbe, *proc.HandshakeFailure) {
			return proc.OwnershipProbe{}, &proc.HandshakeFailure{
				Kind: proc.HandshakePortOccupied, Stage: proc.HandshakeStageSpawn, Reason: "STORAGE_MISMATCH",
			}
		},
	})

	_, err := h.run(Input{Name: "budget", GlobalPlugins: true})
	h.requireCode(err, CodePortAllocationFailed)
	if len(h.process.spawns) != session.MaxCandidateCount {
		t.Fatalf("spawns = %d, want %d", len(h.process.spawns), session.MaxCandidateCount)
	}
	// 全部 candidate 都在 milestone 前碰撞且清理完整：creating state 与 name 预留必须删除。
	h.requireNoState()
}

// TestRunReconcilesStaleCandidateWhenRetiredHistoryIsFull 覆盖退休摘要已满额时继续收敛。
//
// 退休列表是有界历史：满额后再退休必须丢弃最旧摘要，而不是写出超限 state 后以
// SESSION_STATE_SCHEMA_INVALID 把创建永久卡住。
func TestRunReconcilesStaleCandidateWhenRetiredHistoryIsFull(t *testing.T) {
	h := newHarness(t, 18080, 18081, 18082)
	digest := seededDigest(t, "bounded")
	sessionID, _ := seedCreatingRecord(t, h, "bounded", digest)
	seedRetiredCandidates(t, h, sessionID, session.MaxRetiredCandidates)
	seedCandidate(t, h, sessionID, "bounded", digest, session.CandidateStageSpawnStarted, true)
	h.process.setConfig(fakeProcessConfig{
		ownership: func(context.Context, int, plan.Plan) (proc.OwnershipProbe, *proc.HandshakeFailure) {
			return proc.OwnershipProbe{}, &proc.HandshakeFailure{
				Kind: proc.HandshakePortOccupied, Stage: proc.HandshakeStageSpawn, Reason: "STORAGE_MISMATCH",
			}
		},
	})

	_, err := h.run(Input{Name: "bounded", GlobalPlugins: true})
	h.requireCode(err, CodePortAllocationFailed)
	if len(h.process.spawns) != session.MaxCandidateCount {
		t.Fatalf("spawns = %d, want %d", len(h.process.spawns), session.MaxCandidateCount)
	}
	h.requireNoState()
}

// TestRunKeepsResidualWhenProvenStopIsIncomplete 覆盖“所有权已证明、但 stop 未收敛”的 stale candidate。
//
// 时序：candidate 停在 spawn-started（ownership milestone 尚未建立），Stop 证明成立但报告子孙进程未确认
// 退出；stop 之后 metadata 记录的 PID 已消失。此时 metadata PID 全部 missing 只能说明主进程退出，不能
// 证明子孙进程也退出，因此必须保留 residual 进入 needs-recovery，并且不得删除 Whistle storage。
func TestRunKeepsResidualWhenProvenStopIsIncomplete(t *testing.T) {
	h := newHarness(t, 18080)
	digest := seededDigest(t, "incomplete")
	sessionID, _ := seedCreatingRecord(t, h, "incomplete", digest)
	seeded := seedCandidate(t, h, sessionID, "incomplete", digest, session.CandidateStageSpawnStarted, true)
	const childPID = 4300
	h.process.setConfig(fakeProcessConfig{
		stop: func(context.Context, plan.Plan) (proc.StopResult, error) {
			// stop 期间主进程退出、metadata 随之消失；子孙进程的状态仍未被确认。
			h.identity.mu.Lock()
			h.identity.missing[4242] = true
			h.identity.mu.Unlock()
			return proc.StopResult{
				Proven:   true,
				Complete: false,
				MainPID:  4242,
				Residuals: []proc.Residual{{
					Kind: proc.ResidualProcess, Target: "pid:4300", Reason: "descendant-still-alive",
				}},
			}, nil
		},
	})

	_, err := h.run(Input{Name: "incomplete", GlobalPlugins: true})
	h.requireCode(err, CodeNeedsRecovery)
	if len(h.process.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0", len(h.process.spawns))
	}
	state := h.onlyState()
	recovery, ok := state.(*session.RecoveringNewState)
	if !ok {
		t.Fatalf("state = %#v", state)
	}
	if len(recovery.Residuals) != 1 {
		t.Fatalf("residuals = %+v", recovery.Residuals)
	}
	residual := recovery.Residuals[0]
	if residual.Kind != session.ResidualProcess || residual.PID == nil || *residual.PID != childPID ||
		residual.ReasonCode != "descendant-still-alive" {
		t.Fatalf("residual = %+v", residual)
	}
	// residual 未收敛前不得删除 storage：它是恢复与 kill 的唯一线索。
	if _, statErr := os.Lstat(seeded.StorageDir); statErr != nil {
		t.Fatalf("storage must be retained while the residual is unresolved: %v", statErr)
	}
}

// TestRunResumesReservedOnlyCrashWindow 覆盖 name 已 reserved、state 还没发布的崩溃窗口。
func TestRunResumesReservedOnlyCrashWindow(t *testing.T) {
	h := newHarness(t, 18080)
	sessionID, err := h.newUUID()
	if err != nil {
		t.Fatalf("newUUID: %v", err)
	}
	operationID, err := h.newUUID()
	if err != nil {
		t.Fatalf("newUUID: %v", err)
	}
	nameLock, err := h.locks.Acquire(storage.SessionNameLockResource("window"), lock.OperationSessionNew, operationID)
	if err != nil {
		t.Fatalf("acquire name lock: %v", err)
	}
	record := session.NewNameRecord("window", sessionID, operationID, h.clock)
	if err := h.repo.CreateNameRecord(nameLock, record); err != nil {
		t.Fatalf("CreateNameRecord: %v", err)
	}
	h.locks.Release(nameLock)

	result, err := h.run(Input{Name: "window", GlobalPlugins: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !result.Recovered || result.PreviousLifecycle != nil {
		t.Fatalf("result = %+v", result)
	}
	if result.State.ID != sessionID {
		t.Fatalf("session id = %s, want %s", result.State.ID, sessionID)
	}
	state := h.onlyState()
	if state.Identity().CreationOperationID != operationID {
		t.Fatalf("creation operation = %s, want %s", state.Identity().CreationOperationID, operationID)
	}
}

// TestRunRejectsRetryWithDifferentOptions 覆盖同名中断创建但输入不同的情况。
func TestRunRejectsRetryWithDifferentOptions(t *testing.T) {
	h := newHarness(t, 18080)
	otherDigest := strings.Repeat("f", 64)
	seedCreatingRecord(t, h, "conflict", otherDigest)
	_, err := h.run(Input{Name: "conflict", GlobalPlugins: true})
	h.requireCode(err, CodeNewRetryConflict)
	if len(h.process.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0", len(h.process.spawns))
	}
}

// TestRunActivatesReservedNameForRunningSession 覆盖“running 已发布但 name 未激活”的崩溃窗口。
func TestRunActivatesReservedNameForRunningSession(t *testing.T) {
	h := newHarness(t, 18080)
	sessionID := seedRunningWithReservedName(t, h, "reserved-running")
	_, err := h.run(Input{Name: "reserved-running", GlobalPlugins: true})
	pe := h.requireCode(err, CodeAlreadyExists)
	if pe.Details["status"] != "running" || pe.Details["sessionId"] != sessionID {
		t.Fatalf("details = %v", pe.Details)
	}
	record, err := h.repo.ReadNameRecord("reserved-running")
	if err != nil || record == nil {
		t.Fatalf("name record = %v err=%v", record, err)
	}
	if record.Phase != session.NamePhaseActive {
		t.Fatalf("phase = %s, want active", record.Phase)
	}
}

// protocolErrorDetails 返回错误 details，供测试输出诊断。
func protocolErrorDetails(err error) map[string]any {
	pe := protocol.FromError(err)
	if pe == nil {
		return nil
	}
	return pe.Details
}

// assertWarningCode 断言结果里包含指定 warning。
func assertWarningCode(t *testing.T, result Result, code string) {
	t.Helper()
	for _, warning := range result.Warnings {
		if warning.Code == code {
			return
		}
	}
	t.Fatalf("warnings = %+v, want %s", result.Warnings, code)
}

// assertNoWarningCode 断言结果里不包含指定 warning。
func assertNoWarningCode(t *testing.T, result Result, code string) {
	t.Helper()
	for _, warning := range result.Warnings {
		if warning.Code == code {
			t.Fatalf("unexpected warning %s in %+v", code, result.Warnings)
		}
	}
}

// TestRunReportsNeedsRecoveryStageFromPublicEnum 覆盖 needs-recovery error details 的 stage。
//
// durable stage 是 checkpoint 名（spawn-started 等），而 session-new §8 规定 details.stage 只能是
// validate | lock | prepare-state | allocate-port | spawn | identity | preflight | persist-ready |
// rollback。把 checkpoint 名直接放进 details 会让 Agent 依赖内部枚举。
func TestRunReportsNeedsRecoveryStageFromPublicEnum(t *testing.T) {
	allowed := map[string]bool{
		"validate": true, "lock": true, "prepare-state": true, "allocate-port": true,
		"spawn": true, "identity": true, "preflight": true, "persist-ready": true, "rollback": true,
	}
	h := newHarness(t, 18080)
	digest := seededDigest(t, "stage-enum")
	sessionID, _ := seedCreatingRecord(t, h, "stage-enum", digest)
	seedCandidate(t, h, sessionID, "stage-enum", digest, session.CandidateStageSpawnStarted, true)
	h.process.setConfig(fakeProcessConfig{
		stop: func(context.Context, plan.Plan) (proc.StopResult, error) {
			return proc.StopResult{
				Proven:   true,
				Complete: false,
				MainPID:  4242,
				Residuals: []proc.Residual{{
					Kind: proc.ResidualProcess, Target: "pid:4300", Reason: "descendant-still-alive",
				}},
			}, nil
		},
	})

	_, err := h.run(Input{Name: "stage-enum", GlobalPlugins: true})
	pe := h.requireCode(err, CodeNeedsRecovery)
	stage, ok := pe.Details["stage"].(string)
	if !ok || !allowed[stage] {
		t.Fatalf("details.stage = %v, want one of the §8 enum values", pe.Details["stage"])
	}
	// spawn-started checkpoint 对应的对外 stage 是 spawn。
	if stage != provision.StageSpawn {
		t.Fatalf("details.stage = %q, want %q", stage, provision.StageSpawn)
	}
}
