package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"w2x/internal/session"
	"w2x/internal/session/status"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// TestStopRunningToStopped 覆盖 running→stopping→stopped 的成功路径。
func TestStopRunningToStopped(t *testing.T) {
	h := newHarness(t)
	running, p := h.seedRunning("ios")
	result, err := h.stop(&running.ID)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !result.Changed || result.Recovered {
		t.Fatalf("changed/recovered = %t/%t", result.Changed, result.Recovered)
	}
	if result.PreviousLifecycle == nil || *result.PreviousLifecycle != session.StatusRunning {
		t.Fatalf("previousLifecycle = %v", result.PreviousLifecycle)
	}
	stopped, ok := result.State.(*session.StoppedState)
	if !ok {
		t.Fatalf("state = %T", result.State)
	}
	if stopped.Storage != running.Storage {
		t.Fatalf("storage changed: %+v", stopped.Storage)
	}
	if stopped.LastRun.Port != p.Port || stopped.LastRun.WhistleVersion != "2.10.9" {
		t.Fatalf("lastRun = %+v", stopped.LastRun)
	}
	if stopped.LastRun.StoppedAt == "" || stopped.LastRun.StoppedAt < stopped.LastRun.StartedAt {
		t.Fatalf("stoppedAt = %q", stopped.LastRun.StoppedAt)
	}
	if len(h.process.stopCalls) != 1 {
		t.Fatalf("stop calls = %d", len(h.process.stopCalls))
	}
	// 运行期证据（nonce/PID）不得残留在 stopped state。
	document, err := session.EncodeState(stopped)
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	for _, secret := range []string{seedNonce, `"apiPid"`, `"processStartId"`, `"identityNonce"`} {
		if bytes.Contains(document, []byte(secret)) {
			t.Fatalf("stopped state leaks %q: %s", secret, document)
		}
	}
	// lifetime artifacts 被删除，storage 目录保留。
	for _, path := range []string{p.ConfigPath, p.MetadataFile, p.ErrorFile} {
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("artifact must be removed: %s (%v)", path, statErr)
		}
	}
	if info, statErr := os.Stat(p.StorageDir); statErr != nil || !info.IsDir() {
		t.Fatalf("Whistle storage must be preserved: %v", statErr)
	}
	data := Project(result)
	if data.Changed != true || data.Session.Session.Lifecycle != "stopped" {
		t.Fatalf("data = %+v", data)
	}
	if _, ok := data.Session.Durable.(status.StoppedDurable); !ok {
		t.Fatalf("durable = %T", data.Session.Durable)
	}
	if _, ok := data.Session.Health.(status.NotProbedHealth); !ok {
		t.Fatalf("health = %T", data.Session.Health)
	}
	if len(data.Session.Hints) != 1 || data.Session.Hints[0].Code != "SESSION_START" {
		t.Fatalf("hints = %+v", data.Session.Hints)
	}
	if data.Session.Hints[0].Command == nil ||
		strings.Join(data.Session.Hints[0].Command.Argv, " ") != "w2x session start "+running.ID {
		t.Fatalf("start hint argv = %+v", data.Session.Hints[0].Command)
	}
}

// TestStopAlreadyStoppedIsIdempotent 覆盖 stopped 的幂等成功。
func TestStopAlreadyStoppedIsIdempotent(t *testing.T) {
	h := newHarness(t)
	stopped, p := h.seedStopped("already", true)
	result, err := h.stop(&stopped.ID)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if result.Changed || result.Recovered {
		t.Fatalf("changed/recovered = %t/%t", result.Changed, result.Recovered)
	}
	if result.PreviousLifecycle == nil || *result.PreviousLifecycle != session.StatusStopped {
		t.Fatalf("previousLifecycle = %v", result.PreviousLifecycle)
	}
	current, ok := result.State.(*session.StoppedState)
	if !ok || current.Revision != stopped.Revision {
		t.Fatalf("state = %#v", result.State)
	}
	if len(h.process.stopCalls) != 0 || h.process.proofCalls != 0 {
		t.Fatalf("stop/proof calls = %d/%d", len(h.process.stopCalls), h.process.proofCalls)
	}
	if info, statErr := os.Stat(p.StorageDir); statErr != nil || !info.IsDir() {
		t.Fatalf("storage must stay: %v", statErr)
	}
	if len(Project(result).Session.Hints) != 1 {
		t.Fatalf("idempotent success must still offer SESSION_START")
	}
}

// TestStopResumesFromEveryCheckpoint 覆盖每个 checkpoint 之后崩溃再重试。
func TestStopResumesFromEveryCheckpoint(t *testing.T) {
	cases := map[string][]session.StoppingStage{
		"proof-only":        {session.StopProofVerified},
		"sidecars-stopped":  {session.StopProofVerified, session.StopSidecarsStopped},
		"stop-invoked":      {session.StopProofVerified, session.StopSidecarsStopped, session.StopProcessStopInvoked},
		"process-gone":      {session.StopProofVerified, session.StopSidecarsStopped, session.StopProcessStopInvoked, session.StopProcessGone},
		"identity-gone":     {session.StopProofVerified, session.StopSidecarsStopped, session.StopProcessStopInvoked, session.StopProcessGone, session.StopIdentityGone},
		"artifacts-cleaned": {session.StopProofVerified, session.StopSidecarsStopped, session.StopProcessStopInvoked, session.StopProcessGone, session.StopIdentityGone, session.StopArtifactsCleaned},
	}
	for name, checkpoints := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			stopping := h.seedStopping(checkpoints)
			result, err := h.stop(&stopping.ID)
			if err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if !result.Changed || !result.Recovered {
				t.Fatalf("changed/recovered = %t/%t", result.Changed, result.Recovered)
			}
			if _, ok := result.State.(*session.StoppedState); !ok {
				t.Fatalf("state = %T", result.State)
			}
			// 有 process-gone 的恢复不再重放 signal；其余情况必须重新证明并 stop 一次。
			if hasStopCheckpoint(stopping, session.StopProcessGone) {
				if len(h.process.stopCalls) != 0 {
					t.Fatalf("process-gone recovery must not signal again: %d", len(h.process.stopCalls))
				}
			} else if len(h.process.stopCalls) != 1 {
				t.Fatalf("live recovery must stop once, got %d", len(h.process.stopCalls))
			}
		})
	}
}

// TestStopRecoverySkipsSignalWhenProcessAlreadyGone 覆盖 process-stop-invoked 之后进程已退出。
func TestStopRecoverySkipsSignalWhenProcessAlreadyGone(t *testing.T) {
	h := newHarness(t)
	stopping := h.seedStopping([]session.StoppingStage{
		session.StopProofVerified, session.StopSidecarsStopped, session.StopProcessStopInvoked,
	})
	h.identity.remove(seedPID)
	result, err := h.stop(&stopping.ID)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(h.process.stopCalls) != 0 {
		t.Fatalf("gone process must not be signalled again")
	}
	if _, ok := result.State.(*session.StoppedState); !ok {
		t.Fatalf("state = %T", result.State)
	}
}

// TestStopRecoveryRevalidatesOwnershipWhenStillAlive 覆盖 process-stop-invoked 之后进程仍存活。
func TestStopRecoveryRevalidatesOwnershipWhenStillAlive(t *testing.T) {
	h := newHarness(t)
	stopping := h.seedStopping([]session.StoppingStage{
		session.StopProofVerified, session.StopSidecarsStopped, session.StopProcessStopInvoked,
	})
	// 进程仍以同一 birth token 存活：proc.Stop 内部会重新证明所有权后才允许再次 stop。
	h.identity.setLive(seedPID, seedPID)
	if _, err := h.stop(&stopping.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(h.process.stopCalls) != 1 {
		t.Fatalf("live recovery must retry stop exactly once, got %d", len(h.process.stopCalls))
	}
}

// TestStopRecoveryRefusesUnknownIdentity 覆盖 identity unknown 不当作 gone。
func TestStopRecoveryRefusesUnknownIdentity(t *testing.T) {
	h := newHarness(t)
	stopping := h.seedStopping([]session.StoppingStage{session.StopProofVerified})
	h.identity.setUnknown(seedPID, "permission-denied")
	h.process.setScript(processScript{
		stop: func(context.Context, plan.Plan) (proc.StopResult, error) {
			return proc.StopResult{
				Proven: false,
				Residuals: []proc.Residual{
					{Kind: proc.ResidualProcess, Target: "pid:4242", Reason: "METADATA_PID_IDENTITY_UNKNOWN"},
				},
			}, nil
		},
	})
	_, err := h.stop(&stopping.ID)
	pe := h.requireCode(err, CodeStopIncomplete)
	details := pe.Details
	if details["resultingLifecycle"] != "needs-recovery" || details["recoveryRequired"] != true {
		t.Fatalf("details = %v", details)
	}
	if _, ok := h.onlyState().(*session.RecoveringStopState); !ok {
		t.Fatalf("state must become needs-recovery/stop")
	}
}

// TestStopRefusesSignalWithoutOwnershipProof 覆盖“证明不成立就不 signal、状态不变”。
func TestStopRefusesSignalWithoutOwnershipProof(t *testing.T) {
	h := newHarness(t)
	running, p := h.seedRunning("unproven")
	h.process.setScript(processScript{
		ownershipProve: func(context.Context, plan.Plan) (proc.Ownership, *proc.ProofFailure) {
			return proc.Ownership{}, &proc.ProofFailure{Reason: "API_STORAGE_MISMATCH"}
		},
	})
	_, err := h.stop(&running.ID)
	pe := h.requireCode(err, CodeOwnershipUnproven)
	if pe.Details["resultingLifecycle"] != "running" || pe.Details["recoveryRequired"] != false {
		t.Fatalf("details = %v", pe.Details)
	}
	if pe.Details["reasonCode"] != "API_STORAGE_MISMATCH" {
		t.Fatalf("reasonCode = %v", pe.Details["reasonCode"])
	}
	if len(h.process.stopCalls) != 0 {
		t.Fatalf("unproven ownership must not signal")
	}
	current, ok := h.onlyState().(*session.RunningState)
	if !ok || current.Revision != running.Revision {
		t.Fatalf("state must stay running at the same revision: %#v", h.onlyState())
	}
	if _, statErr := os.Stat(p.MetadataFile); statErr != nil {
		t.Fatalf("metadata must be preserved when proof fails: %v", statErr)
	}
}

// TestStopRefusesWhenGonePIDStillServesNonce 覆盖 main PID 缺失但 nonce 仍被服务。
func TestStopRefusesWhenGonePIDStillServesNonce(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning("zombie")
	h.identity.remove(seedPID)
	h.control.setIdentity(seedNonce, true)
	_, err := h.stop(&running.ID)
	pe := h.requireCode(err, CodeOwnershipUnproven)
	if pe.Details["reasonCode"] != "PROCESS_GONE_IDENTITY_STILL_SERVED" {
		t.Fatalf("details = %v", pe.Details)
	}
	if len(h.process.stopCalls) != 0 {
		t.Fatalf("must not signal")
	}
	if _, ok := h.onlyState().(*session.RunningState); !ok {
		t.Fatalf("state must stay running")
	}
}

// TestStopConvergesWhenProcessAlreadyGone 覆盖记录进程已消失的收敛路径。
func TestStopConvergesWhenProcessAlreadyGone(t *testing.T) {
	h := newHarness(t)
	running, p := h.seedRunning("gone")
	h.identity.remove(seedPID)
	result, err := h.stop(&running.ID)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if len(h.process.stopCalls) != 0 {
		t.Fatalf("already-gone process must not be signalled")
	}
	warned := false
	for _, item := range result.Warnings {
		if item.Code == WarningProcessAlreadyGone {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("warnings = %+v", result.Warnings)
	}
	if _, ok := result.State.(*session.StoppedState); !ok {
		t.Fatalf("state = %T", result.State)
	}
	if info, statErr := os.Stat(p.StorageDir); statErr != nil || !info.IsDir() {
		t.Fatalf("storage must stay: %v", statErr)
	}
	for _, path := range []string{p.ConfigPath, p.MetadataFile, p.ErrorFile} {
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("artifact must be removed: %s (%v)", path, statErr)
		}
	}
}

// TestStopReportsPortReused 覆盖旧端口已被另一个 identity 占用。
func TestStopReportsPortReused(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning("reused")
	h.control.setIdentity("someone-elses-nonce", true)
	result, err := h.stop(&running.ID)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	warned := false
	for _, item := range result.Warnings {
		if item.Code == WarningPortReused {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("warnings = %+v", result.Warnings)
	}
}

// TestStopRecoversNeedsRecoveryWithStopEvidence 覆盖带 stop 证据的 needs-recovery。
func TestStopRecoversNeedsRecoveryWithStopEvidence(t *testing.T) {
	h := newHarness(t)
	recovery := h.seedRecoveringStop([]session.StoppingStage{
		session.StopProofVerified, session.StopProcessGone,
	})
	result, err := h.stop(&recovery.ID)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !result.Changed || !result.Recovered {
		t.Fatalf("changed/recovered = %t/%t", result.Changed, result.Recovered)
	}
	if result.PreviousLifecycle == nil || *result.PreviousLifecycle != session.StatusNeedsRecovery {
		t.Fatalf("previousLifecycle = %v", result.PreviousLifecycle)
	}
	if len(h.process.stopCalls) != 0 {
		t.Fatalf("process-gone evidence must not signal again")
	}
}

// TestStopRefusesUnsupportedLifecycle 覆盖 creating/starting/killing/needs-recovery 的稳定错误。
func TestStopRefusesUnsupportedLifecycle(t *testing.T) {
	t.Run("creating", func(t *testing.T) {
		h := newHarness(t)
		creating := h.seedCreating("creating")
		_, err := h.stop(&creating.ID)
		h.requireCode(err, CodeCreationInProgress)
	})
	t.Run("starting", func(t *testing.T) {
		h := newHarness(t)
		stopped, _ := h.seedStopped("starting", true)
		starting := h.seedStarting(stopped, seedPort)
		pe := h.requireCode(mustErr(h.stop(&starting.ID)), CodeBusy)
		hints := pe.Hints
		if len(hints) != 1 || hints[0].Command == nil ||
			strings.Join(hints[0].Command.Argv, " ") != "w2x session start "+starting.ID {
			t.Fatalf("hints = %+v", hints)
		}
	})
	t.Run("needs-recovery-start", func(t *testing.T) {
		h := newHarness(t)
		stopped, _ := h.seedStopped("recovering-start", true)
		recovery := h.seedRecoveringStart(stopped, seedPort)
		h.requireCode(mustErr(h.stop(&recovery.ID)), CodeNeedsRecovery)
	})
	t.Run("needs-recovery-new", func(t *testing.T) {
		h := newHarness(t)
		recovery := h.seedRecoveringNew("recovering-new")
		h.requireCode(mustErr(h.stop(&recovery.ID)), CodeNewRecoveryRequired)
	})
	t.Run("killing", func(t *testing.T) {
		h := newHarness(t)
		killing := h.seedKilling("killing")
		h.requireCode(mustErr(h.stop(&killing.ID)), CodeKillInProgress)
	})
}

// TestStopRefusesActiveRound 覆盖 open Round 的准入门。
//
// 语义来自 session-command-group §3.1：active Round 存在时 stop 不停止 proxy、不写 stopping，只在
// 同一个锁临界区内返回 SESSION_ACTIVE_ROUND；hint 不带 argv，因为 `record stop` 尚未注册。
func TestStopRefusesActiveRound(t *testing.T) {
	for _, phase := range []session.RoundPhase{
		session.RoundPhaseRegistering, session.RoundPhaseActive,
		session.RoundPhaseCompleting, session.RoundPhaseAborting,
	} {
		t.Run(string(phase), func(t *testing.T) {
			h := newHarness(t)
			running, _ := h.seedRunning("active-round")
			state := h.seedActiveRound(running, phase)
			pe := h.requireCode(mustErr(h.stop(&state.ID)), CodeActiveRound)
			if pe.Details["roundId"] != state.ActiveRound.RoundID ||
				pe.Details["recordName"] != state.ActiveRound.RecordName ||
				pe.Details["roundPhase"] != string(phase) ||
				pe.Details["resultingLifecycle"] != "running" {
				t.Fatalf("details = %v", pe.Details)
			}
			if len(pe.Hints) != 1 || pe.Hints[0].Code != "SESSION_ACTIVE_ROUND_FINISH" {
				t.Fatalf("hints = %+v", pe.Hints)
			}
			// hint 必须指向已实现的收敛入口，并带上本轮 Record name。
			if pe.Hints[0].Command == nil || len(pe.Hints[0].Command.Argv) != 4 ||
				pe.Hints[0].Command.Argv[1] != "record" || pe.Hints[0].Command.Argv[2] != "stop" ||
				pe.Hints[0].Command.Argv[3] != state.ActiveRound.RecordName {
				t.Fatalf("hint command = %+v, want w2x record stop %s",
					pe.Hints[0].Command, state.ActiveRound.RecordName)
			}
			// 零副作用：没有 signal、没有新 revision、state 仍是带同一 Round 的 running。
			if len(h.process.stopCalls) != 0 {
				t.Fatalf("active round guard must not signal: %d", len(h.process.stopCalls))
			}
			current, ok := h.onlyState().(*session.RunningState)
			if !ok || current.Revision != state.Revision || current.ActiveRound == nil ||
				current.ActiveRound.RoundID != state.ActiveRound.RoundID {
				t.Fatalf("state changed: %+v", current)
			}
		})
	}
}

// TestStopCancellationKeepsRunning 覆盖证明阶段取消时零副作用。
func TestStopCancellationKeepsRunning(t *testing.T) {
	h := newHarness(t)
	running, _ := h.seedRunning("cancel")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := h.useCase.Stop(ctx, StopInput{Session: &running.ID})
	pe := h.requireCode(err, CodeCancelled)
	if pe.Details["resultingLifecycle"] != "running" {
		t.Fatalf("details = %v", pe.Details)
	}
	if len(h.process.stopCalls) != 0 {
		t.Fatalf("cancelled stop must not signal")
	}
	if current, ok := h.onlyState().(*session.RunningState); !ok || current.Revision != running.Revision {
		t.Fatalf("state must stay running")
	}
}

// mustErr 断言操作返回错误并返回该错误。
func mustErr(_ Result, err error) error {
	return err
}

// TestNewDefaultsControlClient 锁住生产装配不注入 ControlClient 时的默认值。
// stop/start 自己直接构造 control 客户端；只靠 provision 内部补默认值时，这里是 nil，真实环境第一次所有权证明就 panic。
func TestNewDefaultsControlClient(t *testing.T) {
	h := newHarness(t)
	deps := h.deps
	deps.ControlClient = nil
	useCase, err := New(deps)
	if err != nil {
		t.Fatalf("lifecycle.New: %v", err)
	}
	if useCase.deps.ControlClient == nil {
		t.Fatal("ControlClient must default to control.New")
	}
}
