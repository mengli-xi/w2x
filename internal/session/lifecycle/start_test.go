package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/session/status"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// TestStartStoppedToRunning 覆盖 stopped→starting→running 的成功路径。
func TestStartStoppedToRunning(t *testing.T) {
	h := newHarness(t)
	stopped, p := h.seedStopped("ios", true)
	result, err := h.start(&stopped.ID, "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !result.Changed || result.Recovered {
		t.Fatalf("changed/recovered = %t/%t", result.Changed, result.Recovered)
	}
	if result.PreviousLifecycle == nil || *result.PreviousLifecycle != session.StatusStopped {
		t.Fatalf("previousLifecycle = %v", result.PreviousLifecycle)
	}
	running, ok := result.State.(*session.RunningState)
	if !ok {
		t.Fatalf("state = %T", result.State)
	}
	if running.Storage != stopped.Storage {
		t.Fatalf("storage changed: %+v", running.Storage)
	}
	if running.CurrentRun.Proxy.Port != p.Port {
		t.Fatalf("port = %d, want last port %d", running.CurrentRun.Proxy.Port, p.Port)
	}
	// 新 incarnation 必须换新的 nonce 与 candidate，不能沿用 stopped 之前的证据。
	if running.CurrentRun.IdentityNonce == seedNonce {
		t.Fatalf("identity nonce must rotate on start")
	}
	if running.CurrentRun.CandidateID == stopped.Resources.CandidateID {
		t.Fatalf("candidate id must be new")
	}
	if running.CurrentRun.APIPID != seedPID || running.CurrentRun.ProcessStartID == "" {
		t.Fatalf("currentRun identity = %+v", running.CurrentRun)
	}
	if running.CurrentRun.Metadata.Main != p.ExpectedMain {
		t.Fatalf("metadata = %+v", running.CurrentRun.Metadata)
	}
	if h.process.spawns != 1 || h.process.proofCalls != 0 {
		t.Fatalf("spawns/proofs = %d/%d", h.process.spawns, h.process.proofCalls)
	}
	if _, statErr := os.Lstat(h.process.plans[0].ConfigPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("generated config must be removed: %v", statErr)
	}
	if info, statErr := os.Stat(p.StorageDir); statErr != nil || !info.IsDir() {
		t.Fatalf("storage must be reused: %v", statErr)
	}
	data := Project(result)
	if _, ok := data.Session.Durable.(status.RunningDurable); !ok {
		t.Fatalf("durable = %T", data.Session.Durable)
	}
	health, ok := data.Session.Health.(status.RunningHealth)
	if !ok || health.Status != "healthy" || health.ProbeScope != "full" {
		t.Fatalf("health = %+v", data.Session.Health)
	}
	if len(data.Session.Hints) != 2 {
		t.Fatalf("hints = %+v", data.Session.Hints)
	}
	// 公共 DTO 不泄露 nonce 或 candidate/storage 内部路径。
	encoded, marshalErr := jsonMarshal(data)
	if marshalErr != nil {
		t.Fatalf("marshal: %v", marshalErr)
	}
	for _, secret := range []string{running.CurrentRun.IdentityNonce, running.CurrentRun.CandidateID, running.CurrentRun.MetadataFile} {
		if bytes.Contains(encoded, []byte(secret)) {
			t.Fatalf("public DTO leaks %q: %s", secret, encoded)
		}
	}
}

// TestStartUsesNewPortWhenLastPortUnavailable 覆盖上次端口被占用时自动换端口。
func TestStartUsesNewPortWhenLastPortUnavailable(t *testing.T) {
	h := newHarness(t, 18080)
	stopped, _ := h.seedStopped("ios", true)
	h.setPortAvailable(seedPort, false)
	result, err := h.start(&stopped.ID, "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	running := result.State.(*session.RunningState)
	if running.CurrentRun.Proxy.Port != 18080 {
		t.Fatalf("port = %d", running.CurrentRun.Proxy.Port)
	}
	warned := false
	for _, item := range result.Warnings {
		if item.Code == WarningPortChanged {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("warnings = %+v", result.Warnings)
	}
}

// TestStartExplicitPortConflict 覆盖显式端口冲突不自动替换。
func TestStartExplicitPortConflict(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("ios", true)
	h.setPortAvailable(18090, false)
	_, err := h.start(&stopped.ID, "18090")
	pe := h.requireCode(err, CodePortInUse)
	if pe.Details["resultingLifecycle"] != "stopped" || pe.Details["recoveryRequired"] != false {
		t.Fatalf("details = %v", pe.Details)
	}
	if h.process.spawns != 0 {
		t.Fatalf("conflicting explicit port must not spawn")
	}
	if _, ok := h.onlyState().(*session.StoppedState); !ok {
		t.Fatalf("state must stay stopped")
	}
}

// TestStartExplicitPortCollisionAfterSpawnReportsPortInUse 覆盖“探测时可用、spawn 后才被占用”的显式端口。
//
// 显式端口不允许换端口重试；碰撞事实必须报 SESSION_PORT_IN_USE（stopped 可重试），而不是把
// 没有 protocol 语义的 CollisionError 兜成 priorError: CLI_INTERNAL_ERROR。
func TestStartExplicitPortCollisionAfterSpawnReportsPortInUse(t *testing.T) {
	h := newHarness(t)
	stopped, p := h.seedStopped("ios", true)
	h.process.setScript(processScript{
		ownership: func(context.Context, int, plan.Plan) (proc.OwnershipProbe, *proc.HandshakeFailure) {
			return proc.OwnershipProbe{}, &proc.HandshakeFailure{
				Kind: proc.HandshakePortOccupied, Stage: proc.HandshakeStageSpawn, Reason: "STORAGE_MISMATCH",
			}
		},
	})
	_, err := h.start(&stopped.ID, "18090")
	pe := h.requireCode(err, CodePortInUse)
	if pe.Category != protocol.CategoryOperational {
		t.Fatalf("category = %s", pe.Category)
	}
	if pe.Details["port"] != 18090 || pe.Details["reasonCode"] != "PORT_COLLISION" {
		t.Fatalf("details = %v", pe.Details)
	}
	if pe.Details["resultingLifecycle"] != "stopped" || pe.Details["recoveryRequired"] != false {
		t.Fatalf("details = %v", pe.Details)
	}
	if h.process.spawns != 1 {
		t.Fatalf("spawns = %d, want 1 (explicit port never retries)", h.process.spawns)
	}
	if _, ok := h.onlyState().(*session.StoppedState); !ok {
		t.Fatalf("state = %T, want stopped after a complete rollback", h.onlyState())
	}
	// start 回滚永远不得删除跨 stop/start 复用的 Whistle storage。
	if info, statErr := os.Stat(p.StorageDir); statErr != nil || !info.IsDir() {
		t.Fatalf("start rollback must never delete Whistle storage: %v", statErr)
	}
}

// TestStartFailureRollsBackToStopped 覆盖 spawn 之后失败回到 stopped 且不删 storage。
func TestStartFailureRollsBackToStopped(t *testing.T) {
	h := newHarness(t)
	stopped, p := h.seedStopped("ios", true)
	h.process.setScript(processScript{
		preflight: func(int, plan.Plan, proc.OwnershipProbe) (proc.HandshakeObservation, *proc.HandshakeFailure) {
			return proc.HandshakeObservation{}, &proc.HandshakeFailure{
				Kind: proc.HandshakeCapabilityUnavailable, Stage: proc.HandshakeStageCapability,
				Reason: "WHISTLE_CAPABILITY_UNAVAILABLE",
			}
		},
	})
	_, err := h.start(&stopped.ID, "")
	pe := h.requireCode(err, CodeStartFailed)
	if pe.Details["resultingLifecycle"] != "stopped" || pe.Details["recoveryRequired"] != false {
		t.Fatalf("details = %v", pe.Details)
	}
	cleaned, ok := h.onlyState().(*session.StoppedState)
	if !ok {
		t.Fatalf("state = %T", h.onlyState())
	}
	if cleaned.Storage != stopped.Storage {
		t.Fatalf("storage changed")
	}
	if info, statErr := os.Stat(p.StorageDir); statErr != nil || !info.IsDir() {
		t.Fatalf("start rollback must never delete Whistle storage: %v", statErr)
	}
	if h.process.spawns != 1 {
		t.Fatalf("spawns = %d", h.process.spawns)
	}
	// 清理完整后 candidate 的临时 artifacts 必须消失。
	for _, path := range []string{p.ConfigPath, p.MetadataFile, p.ErrorFile} {
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("artifact must be removed: %s (%v)", path, statErr)
		}
	}
	if len(cleaned.FailureAudit) == 0 {
		t.Fatalf("failure audit must be appended")
	}
}

// TestStartRollbackIncompleteEntersNeedsRecovery 覆盖回滚不完整进入 needs-recovery/origin:start。
func TestStartRollbackIncompleteEntersNeedsRecovery(t *testing.T) {
	h := newHarness(t)
	stopped, p := h.seedStopped("ios", true)
	h.process.setScript(processScript{
		preflight: func(int, plan.Plan, proc.OwnershipProbe) (proc.HandshakeObservation, *proc.HandshakeFailure) {
			return proc.HandshakeObservation{}, &proc.HandshakeFailure{
				Kind: proc.HandshakeCapabilityUnavailable, Stage: proc.HandshakeStageCapability,
				Reason: "WHISTLE_CAPABILITY_UNAVAILABLE",
			}
		},
		stop: func(context.Context, plan.Plan) (proc.StopResult, error) {
			return proc.StopResult{
				Proven: true, Complete: false, MainPID: seedPID,
				Residuals: []proc.Residual{{Kind: proc.ResidualProcess, Target: "pid:4242", Reason: "main-still-alive"}},
			}, nil
		},
	})
	_, err := h.start(&stopped.ID, "")
	pe := h.requireCode(err, CodeStartRollbackIncomplete)
	if pe.Details["resultingLifecycle"] != "needs-recovery" || pe.Details["recoveryRequired"] != true {
		t.Fatalf("details = %v", pe.Details)
	}
	recovery, ok := h.onlyState().(*session.RecoveringStartState)
	if !ok {
		t.Fatalf("state = %T", h.onlyState())
	}
	if recovery.Origin != session.RecoveryOriginStart {
		t.Fatalf("origin = %s", recovery.Origin)
	}
	if len(recovery.Residuals) == 0 {
		t.Fatalf("residuals must be recorded")
	}
	if info, statErr := os.Stat(p.StorageDir); statErr != nil || !info.IsDir() {
		t.Fatalf("storage must stay: %v", statErr)
	}
}

// TestStartKeepsResidualWhenProvenStopIsIncomplete 覆盖“证明成立、但 stop 未收敛”的 start 回滚。
//
// 时序：spawn 之后、port ownership milestone 之前失败（candidate 停在 spawn-started），Stop 能证明
// 所有权但报告子孙进程未确认退出；stop 之后 metadata 记录的 PID 已消失。此时必须保留 residual 进入
// needs-recovery/origin:start，且不得删除跨 stop/start 复用的 Whistle storage。
func TestStartKeepsResidualWhenProvenStopIsIncomplete(t *testing.T) {
	h := newHarness(t)
	stopped, p := h.seedStopped("ios", true)
	h.process.setScript(processScript{
		ownership: func(context.Context, int, plan.Plan) (proc.OwnershipProbe, *proc.HandshakeFailure) {
			return proc.OwnershipProbe{}, &proc.HandshakeFailure{
				Kind: proc.HandshakeTimeout, Stage: proc.HandshakeStageSpawn, Reason: "PORT_OWNERSHIP_TIMEOUT",
			}
		},
		stop: func(context.Context, plan.Plan) (proc.StopResult, error) {
			// 主进程在 stop 期间退出、metadata 随之消失，子孙进程状态仍未确认。
			h.identity.remove(seedPID)
			return proc.StopResult{
				Proven:   true,
				Complete: false,
				MainPID:  seedPID,
				Residuals: []proc.Residual{{
					Kind: proc.ResidualProcess, Target: "pid:4243", Reason: "descendant-still-alive",
				}},
			}, nil
		},
	})

	_, err := h.start(&stopped.ID, "")
	pe := h.requireCode(err, CodeStartRollbackIncomplete)
	if pe.Details["resultingLifecycle"] != "needs-recovery" || pe.Details["recoveryRequired"] != true {
		t.Fatalf("details = %v", pe.Details)
	}
	recovery, ok := h.onlyState().(*session.RecoveringStartState)
	if !ok {
		t.Fatalf("state = %T, want needs-recovery/origin:start", h.onlyState())
	}
	if len(recovery.Residuals) != 1 || recovery.Residuals[0].ReasonCode != "descendant-still-alive" ||
		recovery.Residuals[0].PID == nil || *recovery.Residuals[0].PID != 4243 {
		t.Fatalf("residuals = %+v", recovery.Residuals)
	}
	if info, statErr := os.Stat(p.StorageDir); statErr != nil || !info.IsDir() {
		t.Fatalf("start rollback must never delete Whistle storage: %v", statErr)
	}
}

// TestStartRunningHealthyIsIdempotent 覆盖 running 的健康幂等确认。
func TestStartRunningHealthyIsIdempotent(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning("ios")
	result, err := h.start(&running.ID, "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if result.Changed || result.Recovered {
		t.Fatalf("changed/recovered = %t/%t", result.Changed, result.Recovered)
	}
	if result.PreviousLifecycle == nil || *result.PreviousLifecycle != session.StatusRunning {
		t.Fatalf("previousLifecycle = %v", result.PreviousLifecycle)
	}
	if h.process.spawns != 0 {
		t.Fatalf("healthy ensure-running must not restart")
	}
	if h.process.proofCalls != 1 {
		t.Fatalf("proof calls = %d", h.process.proofCalls)
	}
	data := Project(result)
	health, ok := data.Session.Health.(status.RunningHealth)
	if !ok || health.Status != "healthy" {
		t.Fatalf("health = %+v", data.Session.Health)
	}
	if current, ok := h.onlyState().(*session.RunningState); !ok || current.Revision != running.Revision {
		t.Fatalf("state must not change")
	}
}

// TestStartRunningWithActiveRoundIsUnchanged 覆盖 running + open Round 的 ensure-running。
//
// `start` 不碰 Round 指针：它只确认当前实例健康；收敛 Round 是 `record stop/abort` 的责任，
// 因此 state（含 revision 与 Round）必须逐字段保持原样，投影里 recording 仍然存在。
func TestStartRunningWithActiveRoundIsUnchanged(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning("ios")
	state := h.seedActiveRound(running, session.RoundPhaseActive)
	result, err := h.start(&state.ID, "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if result.Changed || result.Recovered {
		t.Fatalf("changed/recovered = %t/%t", result.Changed, result.Recovered)
	}
	current, ok := h.onlyState().(*session.RunningState)
	if !ok {
		t.Fatalf("state = %T", h.onlyState())
	}
	if current.Revision != state.Revision || current.ActiveRound == nil ||
		current.ActiveRound.RoundID != state.ActiveRound.RoundID ||
		current.ActiveRound.Phase != session.RoundPhaseActive {
		t.Fatalf("state changed: %+v", current)
	}
	data := Project(result)
	durable, ok := data.Session.Durable.(status.RunningDurable)
	if !ok || durable.Recording == nil || durable.Recording.Phase != string(session.RoundPhaseActive) {
		t.Fatalf("durable = %+v", data.Session.Durable)
	}
	if h.process.spawns != 0 {
		t.Fatalf("ensure-running must not restart")
	}
}

// TestStartRunningUnhealthyReportsError 覆盖 running 身份不符时不自动重启。
func TestStartRunningUnhealthyReportsError(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning("ios")
	h.process.setScript(processScript{
		ownershipProve: func(context.Context, plan.Plan) (proc.Ownership, *proc.ProofFailure) {
			return proc.Ownership{}, &proc.ProofFailure{Reason: "API_IDENTITY_MISMATCH"}
		},
	})
	_, err := h.start(&running.ID, "")
	pe := h.requireCode(err, CodeRunningUnhealthy)
	if pe.Details["health"] != "identity-mismatch" || pe.Details["resultingLifecycle"] != "running" {
		t.Fatalf("details = %v", pe.Details)
	}
	if h.process.spawns != 0 || len(h.process.stopCalls) != 0 {
		t.Fatalf("unhealthy ensure-running must not restart or stop")
	}
	if current, ok := h.onlyState().(*session.RunningState); !ok || current.Revision != running.Revision {
		t.Fatalf("state must not change")
	}
}

// TestStartRunningCapabilityDrift 覆盖 running 的 capability drift。
func TestStartRunningCapabilityDrift(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning("ios")
	h.control.setCapabilities(map[string]any{"interceptHttpsConnects": false})
	_, err := h.start(&running.ID, "")
	pe := h.requireCode(err, CodeRunningUnhealthy)
	if pe.Details["health"] != "drifted" {
		t.Fatalf("details = %v", pe.Details)
	}
	drifts, _ := pe.Details["driftCodes"].([]string)
	if len(drifts) != 1 || drifts[0] != "HTTPS_CAPTURE_DISABLED" {
		t.Fatalf("driftCodes = %+v", pe.Details["driftCodes"])
	}
}

// TestStartRunningExplicitPortChange 覆盖 running 换端口必须先 stop。
func TestStartRunningExplicitPortChange(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning("ios")
	_, err := h.start(&running.ID, "18091")
	pe := h.requireCode(err, CodePortChangeRequiresStop)
	if pe.Details["currentPort"] != seedPort || pe.Details["requestedPort"] != 18091 {
		t.Fatalf("details = %v", pe.Details)
	}
	if len(pe.Hints) != 2 {
		t.Fatalf("hints = %+v", pe.Hints)
	}
	argv := strings.Join(pe.Hints[0].Command.Argv, " ")
	if argv != "w2x session stop "+running.ID {
		t.Fatalf("stop hint = %s", argv)
	}
	argv = strings.Join(pe.Hints[1].Command.Argv, " ")
	if argv != "w2x session start "+running.ID+" --port 18091" {
		t.Fatalf("start hint = %s", argv)
	}
}

// TestStartAutoPortCollisionRetriesWithNewCandidate 覆盖 milestone 前端口碰撞换候选。
func TestStartAutoPortCollisionRetriesWithNewCandidate(t *testing.T) {
	h := newHarness(t, 18080)
	stopped, _ := h.seedStopped("ios", true)
	h.process.setScript(processScript{
		ownership: func(_ context.Context, attempt int, p plan.Plan) (proc.OwnershipProbe, *proc.HandshakeFailure) {
			if attempt == 1 {
				return proc.OwnershipProbe{}, &proc.HandshakeFailure{
					Kind: proc.HandshakePortOccupied, Stage: proc.HandshakeStageSpawn, Reason: "STORAGE_MISMATCH",
				}
			}
			return defaultOwnership(p), nil
		},
	})
	result, err := h.start(&stopped.ID, "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	running := result.State.(*session.RunningState)
	if running.CurrentRun.Proxy.Port != 18080 {
		t.Fatalf("port = %d, want retried port 18080", running.CurrentRun.Proxy.Port)
	}
	if h.process.spawns != 2 {
		t.Fatalf("spawns = %d, want 2 candidates", h.process.spawns)
	}
	candidateIDs := map[string]struct{}{}
	for _, spawned := range h.process.plans {
		candidateIDs[spawned.CandidateID] = struct{}{}
	}
	if len(candidateIDs) != 2 {
		t.Fatalf("each candidate must use a fresh candidate/config identity: %+v", candidateIDs)
	}
	warned := false
	for _, item := range result.Warnings {
		if item.Code == WarningPortChanged {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("warnings = %+v", result.Warnings)
	}
}

// TestStartRecoversInterruptedStart 覆盖 starting 被回滚后重启。
func TestStartRecoversInterruptedStart(t *testing.T) {
	h := newHarness(t)
	stopped, p := h.seedStopped("ios", true)
	starting := h.seedStarting(stopped, seedPort)
	result, err := h.start(&starting.ID, "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !result.Changed || !result.Recovered {
		t.Fatalf("changed/recovered = %t/%t", result.Changed, result.Recovered)
	}
	if result.PreviousLifecycle == nil || *result.PreviousLifecycle != session.StatusStarting {
		t.Fatalf("previousLifecycle = %v", result.PreviousLifecycle)
	}
	if _, ok := result.State.(*session.RunningState); !ok {
		t.Fatalf("state = %T", result.State)
	}
	if info, statErr := os.Stat(p.StorageDir); statErr != nil || !info.IsDir() {
		t.Fatalf("storage must stay: %v", statErr)
	}
	warned := false
	for _, item := range result.Warnings {
		if item.Code == WarningLifecycleRecovered {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("warnings = %+v", result.Warnings)
	}
}

// TestStartRecoversNeedsRecoveryStart 覆盖 needs-recovery/origin:start 的收敛。
func TestStartRecoversNeedsRecoveryStart(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("ios", true)
	recovery := h.seedRecoveringStart(stopped, seedPort)
	result, err := h.start(&recovery.ID, "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !result.Recovered {
		t.Fatalf("recovered = false")
	}
	if _, ok := result.State.(*session.RunningState); !ok {
		t.Fatalf("state = %T", result.State)
	}
}

// TestStartRecoversInterruptedStop 覆盖 stopping 先收敛再启动。
func TestStartRecoversInterruptedStop(t *testing.T) {
	h := newHarness(t)
	stopping := h.seedStopping([]session.StoppingStage{session.StopProofVerified, session.StopProcessGone})
	result, err := h.start(&stopping.ID, "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !result.Recovered {
		t.Fatalf("recovered = false")
	}
	if result.PreviousLifecycle == nil || *result.PreviousLifecycle != session.StatusStopping {
		t.Fatalf("previousLifecycle = %v", result.PreviousLifecycle)
	}
	if _, ok := result.State.(*session.RunningState); !ok {
		t.Fatalf("state = %T", result.State)
	}
}

// TestStartRecoversStopNeedsRecovery 覆盖 needs-recovery/origin:stop 先收敛再启动。
func TestStartRecoversStopNeedsRecovery(t *testing.T) {
	h := newHarness(t)
	recovery := h.seedRecoveringStop([]session.StoppingStage{session.StopProofVerified, session.StopProcessGone})
	result, err := h.start(&recovery.ID, "")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !result.Recovered {
		t.Fatalf("recovered = false")
	}
	if result.PreviousLifecycle == nil || *result.PreviousLifecycle != session.StatusNeedsRecovery {
		t.Fatalf("previousLifecycle = %v", result.PreviousLifecycle)
	}
}

// TestStartRejectsStorageRootMismatch 覆盖 data root 不一致时保持 stopped。
func TestStartRejectsStorageRootMismatch(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("ios", true)
	h.installation.WhistleDataBase = h.home + "/other-data"
	_, err := h.start(&stopped.ID, "")
	pe := h.requireCode(err, CodeStorageRootUnavailable)
	if pe.Details["resultingLifecycle"] != "stopped" || pe.Details["recoveryRequired"] != false {
		t.Fatalf("details = %v", pe.Details)
	}
	if h.process.spawns != 0 {
		t.Fatalf("root mismatch must not spawn")
	}
	if _, ok := h.onlyState().(*session.StoppedState); !ok {
		t.Fatalf("state must stay stopped")
	}
}

// TestStartReportsRuntimePathTooLong 断言长安装路径在重启计划阶段就报新错误码。
//
// starting 8.0.3 的 metadata/error 文件名由 expectedMain 的完整路径派生；路径过长时必须在写 config、
// spawn 之前失败，并把 Session 留在 stopped，而不是把 spawn 前的 lstat ENAMETOOLONG 报成
// “candidate artifact 已存在”。
func TestStartReportsRuntimePathTooLong(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("long-path", true)
	// 只让包根变长：数据根必须与 state 冻结值一致，否则会先报 STORAGE_ROOT_UNAVAILABLE。
	packageRoot := filepath.Join("/"+strings.Repeat("h", 250), "node_modules", "whistle")
	h.installation.PackageRoot = packageRoot
	h.installation.MainEntry = filepath.Join(packageRoot, "index.js")
	h.installation.CliEntry = filepath.Join(packageRoot, "bin", "whistle.js")

	_, err := h.start(&stopped.ID, "")
	pe := h.requireCode(err, provision.CodeRuntimePathTooLong)
	if pe.Category != protocol.CategoryOperational || pe.Category.ExitCode() != 1 {
		t.Fatalf("category = %s", pe.Category)
	}
	if pe.Details["resultingLifecycle"] != "stopped" || pe.Details["recoveryRequired"] != false {
		t.Fatalf("details = %v", pe.Details)
	}
	if len(pe.Hints) == 0 || pe.Hints[0].Kind != protocol.HintRecovery {
		t.Fatalf("hints = %+v", pe.Hints)
	}
	if h.process.spawns != 0 {
		t.Fatalf("spawns = %d, want 0", h.process.spawns)
	}
	if _, ok := h.onlyState().(*session.StoppedState); !ok {
		t.Fatalf("state must stay stopped")
	}
}

// TestStartCancellationRollsBack 覆盖取消不把半成品留成 running。
func TestStartCancellationRollsBack(t *testing.T) {
	h := newHarness(t)
	stopped, p := h.seedStopped("ios", true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := h.useCase.Start(ctx, StartInput{Session: &stopped.ID})
	pe := h.requireCode(err, CodeCancelled)
	if pe.Details["resultingLifecycle"] != "stopped" {
		t.Fatalf("details = %v", pe.Details)
	}
	if _, ok := h.onlyState().(*session.StoppedState); !ok {
		t.Fatalf("state = %T", h.onlyState())
	}
	if info, statErr := os.Stat(p.StorageDir); statErr != nil || !info.IsDir() {
		t.Fatalf("storage must stay: %v", statErr)
	}
}

// TestStartRejectsUnsupportedLifecycle 覆盖 creating/killing/needs-recovery 的稳定错误。
func TestStartRejectsUnsupportedLifecycle(t *testing.T) {
	t.Run("creating", func(t *testing.T) {
		h := newHarness(t)
		creating := h.seedCreating("creating")
		h.requireCode(mustErr(h.start(&creating.ID, "")), CodeCreationInProgress)
	})
	t.Run("killing", func(t *testing.T) {
		h := newHarness(t)
		killing := h.seedKilling("killing")
		h.requireCode(mustErr(h.start(&killing.ID, "")), CodeKillInProgress)
	})
	t.Run("needs-recovery-new", func(t *testing.T) {
		h := newHarness(t)
		recovery := h.seedRecoveringNew("recovering")
		h.requireCode(mustErr(h.start(&recovery.ID, "")), CodeNewRecoveryRequired)
	})
}

// TestStartUsesControlCapabilitiesFromServer 保证 probe 走真实 control 客户端解析。
func TestStartUsesControlCapabilitiesFromServer(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning("ios")
	h.control.setCapabilities(map[string]any{"allowMultipleChoice": false})
	_, err := h.start(&running.ID, "")
	pe := h.requireCode(err, CodeRunningUnhealthy)
	if pe.Details["health"] != "drifted" {
		t.Fatalf("details = %v", pe.Details)
	}
	if _, ok := pe.Details["driftCodes"].([]string); !ok {
		t.Fatalf("driftCodes missing: %v", pe.Details)
	}
}

// jsonMarshal 是测试内的 JSON 序列化包装，避免在多个断言里重复导入 encoding/json 逻辑。
func jsonMarshal(value any) ([]byte, error) {
	return json.Marshal(value)
}

// TestStartFailureAfterOwnershipDoesNotChangePort 覆盖 ownership milestone 之后的失败不换端口。
func TestStartFailureAfterOwnershipDoesNotChangePort(t *testing.T) {
	h := newHarness(t, 18080)
	stopped, _ := h.seedStopped("ios", true)
	h.setPortAvailable(seedPort, false)
	h.process.setScript(processScript{
		preflight: func(int, plan.Plan, proc.OwnershipProbe) (proc.HandshakeObservation, *proc.HandshakeFailure) {
			return proc.HandshakeObservation{}, &proc.HandshakeFailure{
				Kind: proc.HandshakeIdentityMismatch, Stage: proc.HandshakeStageIdentity,
				Reason: "WHISTLE_IDENTITY_MISMATCH",
			}
		},
	})
	_, err := h.start(&stopped.ID, "")
	pe := h.requireCode(err, CodeStartFailed)
	if pe.Details["resultingLifecycle"] != "stopped" || pe.Details["recoveryRequired"] != false {
		t.Fatalf("details = %v", pe.Details)
	}
	if h.process.spawns != 1 {
		t.Fatalf("post-milestone failure must not try another candidate: spawns = %d", h.process.spawns)
	}
	if h.process.plans[0].Port != 18080 {
		t.Fatalf("port = %d", h.process.plans[0].Port)
	}
	if _, ok := h.onlyState().(*session.StoppedState); !ok {
		t.Fatalf("state must roll back to stopped")
	}
}

// TestStartExhaustsAutoPortCandidates 覆盖 3 个自动端口 candidate 全部在 milestone 前碰撞。
func TestStartExhaustsAutoPortCandidates(t *testing.T) {
	h := newHarness(t, 18080, 18081)
	stopped, _ := h.seedStopped("ios", true)
	h.process.setScript(processScript{
		ownership: func(_ context.Context, _ int, _ plan.Plan) (proc.OwnershipProbe, *proc.HandshakeFailure) {
			return proc.OwnershipProbe{}, &proc.HandshakeFailure{
				Kind: proc.HandshakePortOccupied, Stage: proc.HandshakeStageSpawn, Reason: "STORAGE_MISMATCH",
			}
		},
	})
	_, err := h.start(&stopped.ID, "")
	pe := h.requireCode(err, CodePortAllocationFailed)
	if pe.Details["resultingLifecycle"] != "stopped" || pe.Details["recoveryRequired"] != false {
		t.Fatalf("details = %v", pe.Details)
	}
	if h.process.spawns != 3 {
		t.Fatalf("spawns = %d, want 3 candidates", h.process.spawns)
	}
	if _, ok := h.onlyState().(*session.StoppedState); !ok {
		t.Fatalf("state must stay stopped")
	}
}

// TestCreationMarkerBlocksStartAndStop 覆盖 initial `session new` 收尾期间 start/stop 的阻断。
//
// marker 存在时普通 lifecycle mutation 必须返回 SESSION_CREATION_COMMIT_PENDING：running 实例
// 已经发布，但它的 workspace attachment/name 收尾还没完成，先 stop 会让同名 `new` 无法收敛。
func TestCreationMarkerBlocksStartAndStop(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning(h.uniqueName("marker"))
	handle := h.lockSession(running.ID)
	meta := running.Meta
	meta.Revision = running.Revision + 1
	meta.UpdatedAt = h.now()
	marker := &session.CreationCommit{
		OperationID: running.CreationOperationID,
		Phase:       "auto-attach-pending",
		AutoAttachPlan: session.AutoAttachPlan{
			OperationID:   running.CreationOperationID,
			BindingID:     "60000000-0000-4000-8000-0000000000c1",
			Cwd:           "/repo/app",
			BindingRoot:   "/repo/app",
			WorkspaceHash: "c1946ac92492d2347c6235b4d2611184b1946ac92492d2347c6235b4d2611184",
		},
	}
	next := &session.RunningState{
		Meta: meta, Status: session.StatusRunning, Storage: running.Storage,
		CurrentRun: running.CurrentRun, CreationCommit: marker,
		ActiveRound: running.ActiveRound, FailureAudit: running.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(handle, running.Revision, next); err != nil {
		t.Fatalf("CompareAndSwapState(marker): %v", err)
	}
	if result := h.locks.Release(handle); !result.Released {
		t.Fatalf("release: %+v", result)
	}
	selector := running.ID
	_, stopErr := h.stop(&selector)
	h.requireCode(stopErr, CodeCreationCommitPending)
	_, startErr := h.start(&selector, "")
	h.requireCode(startErr, CodeCreationCommitPending)
	// 状态保持原样：仍是 running + marker，没有被 stop 改成 stopping。
	state := h.onlyState().(*session.RunningState)
	if state.Lifecycle() != session.StatusRunning || state.CreationCommit == nil {
		t.Fatalf("state = %+v", state)
	}
}

// TestStartRejectsEmptyExplicitPort 覆盖 `session start --port=` 的显式空值。
//
// 空串默认表示“复用上次端口/自动分配”，但命令行显式给 `--port=` 时它必须是 usage 错误：否则用户以为
// 指定了端口，实际却自动换端口。预检必须在解析目标与取锁之前完成，且没有副作用。
func TestStartRejectsEmptyExplicitPort(t *testing.T) {
	h := newHarness(t)
	_, err := h.useCase.Start(context.Background(), StartInput{Port: "", PortProvided: true})
	pe := h.requireCode(err, CodePortInvalid)
	if pe.Category != protocol.CategoryUsage {
		t.Fatalf("category = %s, want usage", pe.Category)
	}
	if h.locks.count != 0 || h.process.spawns != 0 {
		t.Fatalf("invalid port must not lock or spawn: locks=%d spawns=%d", h.locks.count, h.process.spawns)
	}
}
