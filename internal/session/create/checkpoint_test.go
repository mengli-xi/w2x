package create

import (
	"context"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	"w2x/internal/session"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// TestRunDurablyRecordsCheckpointsBeforeEffects 验证每个 checkpoint 先落盘再执行对应 effect。
func TestRunDurablyRecordsCheckpointsBeforeEffects(t *testing.T) {
	h := newHarness(t, 18080)
	var seen []string
	h.process.setConfig(fakeProcessConfig{
		startHook: func(_ context.Context, p plan.Plan) error {
			stage, candidate := creatingStageOf(t, h, p.SessionID)
			seen = append(seen, "start:"+string(stage)+"/"+string(candidate))
			return nil
		},
		ownership: func(_ context.Context, _ int, p plan.Plan) (proc.OwnershipProbe, *proc.HandshakeFailure) {
			stage, candidate := creatingStageOf(t, h, p.SessionID)
			seen = append(seen, "ownership:"+string(stage)+"/"+string(candidate))
			return defaultOwnership(p), nil
		},
		preflight: func(_ int, p plan.Plan, owned proc.OwnershipProbe) (proc.HandshakeObservation, *proc.HandshakeFailure) {
			state, err := h.repo.ReadState(p.SessionID)
			if err != nil {
				t.Fatalf("ReadState: %v", err)
			}
			creating, ok := state.(*session.CreatingState)
			if !ok || creating.Candidate == nil {
				t.Fatalf("preflight must observe a durable candidate: %#v", state)
			}
			seen = append(seen, "preflight:"+string(creating.Stage)+"/"+string(creating.Candidate.Stage))
			if creating.Candidate.Metadata == nil || creating.Candidate.APIPID == nil || creating.Candidate.ProcessStartID == nil {
				t.Fatalf("spawn-observed evidence is incomplete: %+v", creating.Candidate)
			}
			return defaultObservation(p, owned), nil
		},
	})
	if _, err := h.run(Input{Name: "checkpoints", GlobalPlugins: true}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := []string{
		"start:spawn-started/spawn-started",
		"ownership:spawn-started/spawn-started",
		"preflight:spawn-observed/spawn-observed",
	}
	if len(seen) != len(want) {
		t.Fatalf("seen = %v, want %v", seen, want)
	}
	for index := range want {
		if seen[index] != want[index] {
			t.Fatalf("seen = %v, want %v", seen, want)
		}
	}
}

// creatingStageOf 读取指定 Session 的 creating stage 与 candidate stage。
func creatingStageOf(t *testing.T, h *harness, sessionID string) (session.CreationStage, session.CandidateStage) {
	t.Helper()
	state, err := h.repo.ReadState(sessionID)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	creating, ok := state.(*session.CreatingState)
	if !ok || creating.Candidate == nil {
		t.Fatalf("state is not a creating candidate: %#v", state)
	}
	return creating.Stage, creating.Candidate.Stage
}

// TestRunRecordsCleanupCheckpointsOnIncompleteRollback 验证回滚的追加式 checkpoint。
func TestRunRecordsCleanupCheckpointsOnIncompleteRollback(t *testing.T) {
	h := newHarness(t, 18080)
	h.process.setConfig(fakeProcessConfig{
		preflight: func(int, plan.Plan, proc.OwnershipProbe) (proc.HandshakeObservation, *proc.HandshakeFailure) {
			return proc.HandshakeObservation{}, &proc.HandshakeFailure{
				Kind: proc.HandshakeCapabilityUnavailable, Stage: proc.HandshakeStageCapability,
				Reason: "WHISTLE_CAPABILITY_UNAVAILABLE",
			}
		},
		stop: func(context.Context, plan.Plan) (proc.StopResult, error) {
			return proc.StopResult{
				Complete: false,
				Residuals: []proc.Residual{
					{Kind: proc.ResidualProcess, Target: "pid:4242", Reason: "main-still-alive"},
				},
			}, nil
		},
	})
	if _, err := h.run(Input{Name: "cleanup-steps", GlobalPlugins: true}); err == nil {
		t.Fatalf("run must fail")
	}
	state := h.onlyState()
	recovery, ok := state.(*session.RecoveringNewState)
	if !ok || recovery.Candidate == nil {
		t.Fatalf("state = %#v", state)
	}
	if len(recovery.Candidate.Cleanup) != 1 || recovery.Candidate.Cleanup[0] != session.CleanupProcessStopInvoked {
		t.Fatalf("cleanup steps = %+v", recovery.Candidate.Cleanup)
	}
}

// TestRunUsesExplicitPort 验证显式端口被冻结进计划与 running 身份。
func TestRunUsesExplicitPort(t *testing.T) {
	h := newHarness(t)
	result, err := h.run(Input{Name: "explicit", Port: "18090", GlobalPlugins: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(h.process.spawns) != 1 || h.process.spawns[0].Port != 18090 {
		t.Fatalf("spawns = %+v", h.process.spawns)
	}
	if result.State.CurrentRun.RequestedPort == nil || *result.State.CurrentRun.RequestedPort != 18090 {
		t.Fatalf("requestedPort = %v", result.State.CurrentRun.RequestedPort)
	}
	if result.State.CurrentRun.Proxy.Port != 18090 {
		t.Fatalf("proxy port = %d", result.State.CurrentRun.Proxy.Port)
	}
	state := h.onlyState().(*session.RunningState)
	if state.LaunchIntent.RequestCache.Size != session.DefaultRequestCacheSize ||
		state.LaunchIntent.RequestCache.Source != session.SourceDefault {
		t.Fatalf("launch intent = %+v", state.LaunchIntent)
	}
}

// TestRunPersistsPluginModes 验证两种 plugin 模式被规范化并写入 launch intent 与启动计划。
func TestRunPersistsPluginModes(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		h := newHarness(t)
		result, err := h.run(Input{Name: "no-plugins", GlobalPlugins: false})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		intent := result.State.LaunchIntent.Plugins
		if intent.Mode != session.PluginModeDisabled || len(intent.Requested) != 0 {
			t.Fatalf("intent = %+v", intent)
		}
		spawned := h.process.spawns[0]
		if spawned.Plugins.Mode != plan.PluginModeDisabled || len(spawned.AllowPluginList) != 1 {
			t.Fatalf("plan plugins = %+v list=%v", spawned.Plugins, spawned.AllowPluginList)
		}
	})
	t.Run("allowlist", func(t *testing.T) {
		h := newHarness(t)
		result, err := h.run(Input{Name: "allow-script", Plugins: []string{"script"}, GlobalPlugins: true})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		intent := result.State.LaunchIntent.Plugins
		if intent.Mode != session.PluginModeAllowlist || len(intent.Requested) != 1 ||
			intent.Requested[0].Protocol != "script" || intent.Requested[0].PackageName != nil {
			t.Fatalf("intent = %+v", intent)
		}
		spawned := h.process.spawns[0]
		if spawned.Plugins.Mode != plan.PluginModeAllowlist ||
			len(spawned.AllowPluginList) != 1 || spawned.AllowPluginList[0] != "script" {
			t.Fatalf("plan plugins = %+v list=%v", spawned.Plugins, spawned.AllowPluginList)
		}
	})
}

// TestRunReportsAutoAttachFailureWhenLocksCannotBeReleased 验证锁清理失败不会把已健康实例伪装成成功。
//
// running 已发布后锁释放失败会让后续 attachment 事务无法完成：如实返回 SESSION_AUTO_ATTACH_FAILED，
// 保留 running 实例与 pending marker，由同名 `new` 继续收敛。
func TestRunReportsAutoAttachFailureWhenLocksCannotBeReleased(t *testing.T) {
	h := newHarness(t, 18080)
	h.locks.failSessionRelease = true
	_, err := h.run(Input{Name: "lock-warning", GlobalPlugins: true})
	h.requireCode(err, CodeAutoAttachFailed)
	state := h.onlyState().(*session.RunningState)
	if state.Lifecycle() != session.StatusRunning || state.CreationCommit == nil {
		t.Fatalf("session must stay running with a pending marker: %+v", state.CreationCommit)
	}
}

// TestRunConvergesAfterNameActivationFailure 验证 name 激活失败后同名 `new` 只完成收尾。
func TestRunConvergesAfterNameActivationFailure(t *testing.T) {
	h := newHarness(t, 18080)
	// 第 1 次获取是 name 预留，第 2 次是 attachment finalizer 的 name 激活；让第 2 次失败。
	h.locks.acquireFailAt[resourceKey(storage.SessionNameLockResource("late-name"))] = 2
	_, err := h.run(Input{Name: "late-name", GlobalPlugins: true})
	h.requireCode(err, CodeAutoAttachFailed)
	record, readErr := h.repo.ReadNameRecord("late-name")
	if readErr != nil || record == nil {
		t.Fatalf("name record = %v err=%v", record, readErr)
	}
	if record.Phase != session.NamePhaseReserved {
		t.Fatalf("phase = %s, want reserved", record.Phase)
	}
	state := h.onlyState().(*session.RunningState)
	if state.CreationCommit == nil || state.CreationCommit.Phase != "attachment-verified-name-pending" {
		t.Fatalf("marker = %+v", state.CreationCommit)
	}
	// 同名再次 new 只完成 name CAS 与 marker clear：不重新 spawn，返回成功。
	second, secondErr := h.run(Input{Name: "late-name", GlobalPlugins: true})
	if secondErr != nil {
		t.Fatalf("second Run: %v", secondErr)
	}
	if !second.Recovered || second.State.CreationCommit != nil {
		t.Fatalf("second result = %+v marker=%+v", second, second.State.CreationCommit)
	}
	record, readErr = h.repo.ReadNameRecord("late-name")
	if readErr != nil || record == nil || record.Phase != session.NamePhaseActive {
		t.Fatalf("name record after convergence = %+v err=%v", record, readErr)
	}
	if len(h.process.spawns) != 1 {
		t.Fatalf("second run must not spawn: %d", len(h.process.spawns))
	}
}

// errArtifactPresent / errConfigWrite 是注入用的稳定测试错误。
var (
	errArtifactPresent = errors.New("artifacts already exist")
	errConfigWrite     = errors.New("config write failed")
)

// TestRunWaitsForNaturalExitBeforeMilestone 验证 milestone 之前证明失败时不 signal，而是等待自然退出。
func TestRunWaitsForNaturalExitBeforeMilestone(t *testing.T) {
	h := newHarness(t, 18080)
	h.process.setConfig(fakeProcessConfig{
		// 端口碰撞前就失败（milestone 未建立）。
		ownership: func(context.Context, int, plan.Plan) (proc.OwnershipProbe, *proc.HandshakeFailure) {
			return proc.OwnershipProbe{}, &proc.HandshakeFailure{
				Kind: proc.HandshakeAPIIncompatible, Stage: proc.HandshakeStageSpawn, Reason: "CAPABILITIES_UNREADABLE",
			}
		},
		// 所有权证明失败：返回 residual，同时让 metadata 记录的 PID 稍后自然消失。
		stop: func(context.Context, plan.Plan) (proc.StopResult, error) {
			go func() {
				time.Sleep(20 * time.Millisecond)
				h.identity.mu.Lock()
				h.identity.missing[4242] = true
				h.identity.mu.Unlock()
			}()
			return proc.StopResult{
				Complete:  false,
				Residuals: []proc.Residual{{Kind: proc.ResidualProcess, Target: "pid:4242", Reason: "METADATA_PID_NOT_LIVE"}},
			}, nil
		},
	})
	_, err := h.run(Input{Name: "natural-exit", GlobalPlugins: true})
	h.requireCode(err, CodeAPIIncompatible)
	spawned := h.process.spawns[0]
	for _, path := range []string{spawned.ConfigPath, spawned.MetadataFile, spawned.StorageDir} {
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("%s must be removed after the process exits naturally: %v", path, statErr)
		}
	}
	h.requireNoState()
}

// TestRunFailsWhenArtifactsAlreadyExist 验证 spawn 前的 absent 检查失败不触碰别人的 artifact。
func TestRunFailsWhenArtifactsAlreadyExist(t *testing.T) {
	h := newHarness(t, 18080)
	h.process.setConfig(fakeProcessConfig{artifactsAbsentErr: errArtifactPresent})
	_, err := h.run(Input{Name: "artifacts", GlobalPlugins: true})
	h.requireCode(err, session.CodeStateIOFailed)
	if len(h.process.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0", len(h.process.spawns))
	}
	h.requireNoState()
}

// TestRunFailsWhenConfigCannotBeWritten 验证 config 写入失败也走回滚并删除 state。
func TestRunFailsWhenConfigCannotBeWritten(t *testing.T) {
	h := newHarness(t, 18080)
	h.process.setConfig(fakeProcessConfig{writeConfigErr: errConfigWrite})
	_, err := h.run(Input{Name: "config", GlobalPlugins: true})
	h.requireCode(err, CodeStartFailed)
	if len(h.process.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0", len(h.process.spawns))
	}
	h.requireNoState()
}

// TestRunReplaysAutoAttachPending 覆盖 `session new` 在 auto-attach-pending 之后崩溃、同名 new 收敛。
//
// 收敛路径不重新 spawn：durable running 实例已经过 preflight，只重放冻结的 autoAttachPlan，
// 完成 new-commit 事务、name 激活与 marker clear。
func TestRunReplaysAutoAttachPending(t *testing.T) {
	h := newHarness(t, 18080)
	const name = "replay"
	digest := seededDigest(t, name)
	sessionID, creating := seedCreatingRecord(t, h, name, digest)
	p := seedCandidate(t, h, sessionID, name, digest, session.CandidateStagePreflight, true)
	state, err := h.repo.ReadState(sessionID)
	if err != nil || state == nil {
		t.Fatalf("ReadState: %v", err)
	}
	current := state.(*session.CreatingState)
	checkpoint := current.Candidate
	if checkpoint == nil || checkpoint.Preflight == nil {
		t.Fatalf("seed candidate = %+v", checkpoint)
	}
	storageValue := session.ManagedStorageFromPlan(checkpoint.Plan)
	preflight := *checkpoint.Preflight
	run := session.CurrentRun{
		IncarnationID: current.Operation.IncarnationID, AttemptID: current.Operation.OperationID,
		CandidateID: checkpoint.Plan.CandidateID, RequestedPort: current.Operation.RequestedPort,
		Storage:          storageValue,
		Installation:     checkpoint.Plan.Installation,
		ChildEnvironment: checkpoint.Plan.ChildEnvironment,
		ExpectedMain:     p.ExpectedMain, MetadataFile: p.MetadataFile, ErrorFile: p.ErrorFile,
		IdentityKey: p.IdentityKey, IdentityNonce: p.IdentityNonce,
		Metadata: preflight.Metadata, APIPID: preflight.APIPID,
		ProcessStartID: preflight.ProcessStartID, WhistleVersion: preflight.Version,
		Proxy: session.ProxyAddress{
			BindHost: session.BindHost, Port: p.Port,
			ControlURL: "http://127.0.0.1:" + strconv.Itoa(p.Port),
			LanURLs:    []string{"http://192.0.2.10:" + strconv.Itoa(p.Port)},
			ObservedAt: preflight.ObservedAt,
		},
		StartedAt: preflight.ObservedAt,
	}
	meta := current.Meta
	meta.Revision = current.Revision + 1
	meta.UpdatedAt = h.now()
	marker := &session.CreationCommit{
		OperationID: current.Operation.OperationID, Phase: "auto-attach-pending",
		AutoAttachPlan: current.Operation.AutoAttachPlan,
	}
	marked := &session.RunningState{
		Meta: meta, Status: session.StatusRunning, Storage: storageValue, CurrentRun: run,
		CreationCommit: marker, ActiveRound: nil, FailureAudit: []session.FailureAuditEntry{},
	}
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(sessionID), lock.OperationSessionNew,
		current.Operation.OperationID)
	if err != nil {
		t.Fatalf("acquire session lock: %v", err)
	}
	if err := h.repo.CompareAndSwapState(sessionLock, current.Revision, marked); err != nil {
		t.Fatalf("CompareAndSwapState(marker): %v", err)
	}
	_ = h.locks.Release(sessionLock)

	result, err := h.run(Input{Name: name, GlobalPlugins: true})
	if err != nil {
		t.Fatalf("Run: %v details=%v", err, protocolErrorDetails(err))
	}
	if !result.Recovered || result.State.CreationCommit != nil {
		t.Fatalf("result = %+v marker=%+v", result, result.State.CreationCommit)
	}
	if len(h.process.spawns) != 0 {
		t.Fatalf("convergence must not spawn: %d", len(h.process.spawns))
	}
	final := h.onlyState().(*session.RunningState)
	if len(final.Attachments) != 1 || final.Attachments[0].BindingID != marker.AutoAttachPlan.BindingID {
		t.Fatalf("attachments = %+v", final.Attachments)
	}
	record, err := h.repo.ReadNameRecord(name)
	if err != nil || record == nil || record.Phase != session.NamePhaseActive {
		t.Fatalf("name record = %+v err=%v", record, err)
	}
	_ = creating
}

// TestRunConvergesActiveNameWithVerifiedMarker 覆盖 active name + attachment-verified marker 的收敛。
//
// 这是“name 已激活但 session marker 还没清”的崩溃窗口：同名 `new` 只完成最终 session CAS，
// 不重新 spawn、不重写绑定。
func TestRunConvergesActiveNameWithVerifiedMarker(t *testing.T) {
	h := newHarness(t, 18080)
	first, err := h.run(Input{Name: "active-marker", GlobalPlugins: true})
	if err != nil {
		t.Fatalf("first Run: %v", err)
	}
	running := first.State
	if len(running.Attachments) != 1 {
		t.Fatalf("attachments = %+v", running.Attachments)
	}
	attachment := running.Attachments[0]
	handle, err := h.locks.Acquire(storage.SessionLockResource(running.ID), lock.OperationSessionNew,
		running.CreationOperationID)
	if err != nil {
		t.Fatalf("acquire session lock: %v", err)
	}
	meta := running.Meta
	meta.Revision = running.Revision + 1
	meta.UpdatedAt = h.now()
	marked := &session.RunningState{
		Meta: meta, Status: session.StatusRunning, Storage: running.Storage, CurrentRun: running.CurrentRun,
		CreationCommit: &session.CreationCommit{
			OperationID: running.CreationOperationID,
			Phase:       "attachment-verified-name-pending",
			AutoAttachPlan: session.AutoAttachPlan{
				OperationID:   running.CreationOperationID,
				BindingID:     attachment.BindingID,
				Cwd:           canonicalWorkdir(t, h),
				BindingRoot:   canonicalWorkdir(t, h),
				WorkspaceHash: attachment.WorkspaceHash,
			},
		},
		FailureAudit: running.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(handle, running.Revision, marked); err != nil {
		t.Fatalf("CompareAndSwapState(marker): %v", err)
	}
	_ = h.locks.Release(handle)

	second, err := h.run(Input{Name: "active-marker", GlobalPlugins: true})
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if !second.Recovered || second.State.CreationCommit != nil {
		t.Fatalf("second result = %+v marker=%+v", second, second.State.CreationCommit)
	}
	if second.State.ID != running.ID {
		t.Fatalf("session id changed: %s", second.State.ID)
	}
	if len(h.process.spawns) != 1 {
		t.Fatalf("convergence must not spawn again: %d", len(h.process.spawns))
	}
}

// canonicalWorkdir 返回测试 workspace 的 canonical 路径。
func canonicalWorkdir(t *testing.T, h *harness) string {
	t.Helper()
	canonical, err := workspace.OSIdentity{Cwd: func() (string, error) { return h.workdir, nil }}.Current()
	if err != nil {
		t.Fatalf("workspace identity: %v", err)
	}
	return canonical.Path
}

// TestRunWarnsWhenNameLockReleaseFails 覆盖“name 已激活、只有 name 锁释放失败”。
//
// 此时创建事实已经推进（name → active），唯一的次生问题是锁没确认释放。它必须是
// SESSION_LOCK_RELEASE_FAILED warning 而不是名称激活 pending/创建失败：否则 Agent 会以为需要重试一次
// 已经完成的激活，而契约把 running 之后的锁释放失败固定为 warning。
func TestRunWarnsWhenNameLockReleaseFails(t *testing.T) {
	h := newHarness(t, 18080)
	// 第 1 次释放是 name 预留收尾，第 2 次是 attachment finalizer 的 name 激活收尾。
	h.locks.releaseFailAt[resourceKey(storage.SessionNameLockResource("name-release"))] = 2
	result, err := h.run(Input{Name: "name-release", GlobalPlugins: true})
	if err != nil {
		t.Fatalf("Run: %v details=%v", err, protocolErrorDetails(err))
	}
	assertWarningCode(t, result, warningLockReleaseFailed)
	assertNoWarningCode(t, result, "SESSION_NAME_ACTIVATION_PENDING")
	record, readErr := h.repo.ReadNameRecord("name-release")
	if readErr != nil || record == nil || record.Phase != session.NamePhaseActive {
		t.Fatalf("name record = %+v err=%v", record, readErr)
	}
	// marker 仍必须清除：锁残留不能阻断 durable success point。
	state := h.onlyState().(*session.RunningState)
	if state.CreationCommit != nil {
		t.Fatalf("creation marker was not cleared: %+v", state.CreationCommit)
	}
	if result.State.CreationCommit != nil {
		t.Fatalf("published state marker = %+v", result.State.CreationCommit)
	}
}
