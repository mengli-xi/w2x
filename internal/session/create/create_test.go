package create

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/session/status"
	"w2x/internal/storage"
	"w2x/internal/whistle/install"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// TestRunPublishesRunningSession 覆盖成功路径：单次 CAS 发布 running、name 激活、config 清理。
func TestRunPublishesRunningSession(t *testing.T) {
	h := newHarness(t)
	result, err := h.run(Input{Name: "ios-login", GlobalPlugins: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !result.Changed || result.Recovered || result.PreviousLifecycle != nil {
		t.Fatalf("result = %+v", result)
	}
	if len(h.process.spawns) != 1 {
		t.Fatalf("spawns = %d, want 1", len(h.process.spawns))
	}
	spawned := h.process.spawns[0]

	state, err := h.repo.ReadState(result.State.ID)
	if err != nil || state == nil {
		t.Fatalf("ReadState: %v err=%v", state, err)
	}
	running, ok := state.(*session.RunningState)
	if !ok || running.Lifecycle() != session.StatusRunning {
		t.Fatalf("state = %#v", state)
	}
	if running.CreationCommit != nil {
		t.Fatalf("creationCommit must be null in the Go implementation: %+v", running.CreationCommit)
	}
	if running.CurrentRun.Storage.LogicalStorage != spawned.Storage {
		t.Fatalf("storage = %q, want %q", running.CurrentRun.Storage.LogicalStorage, spawned.Storage)
	}
	if running.CurrentRun.APIPID != 4242 {
		t.Fatalf("api pid = %d", running.CurrentRun.APIPID)
	}
	if running.CurrentRun.ProcessStartID == "" || !session.ValidProcessStartID(running.CurrentRun.ProcessStartID) {
		t.Fatalf("processStartId = %q", running.CurrentRun.ProcessStartID)
	}
	if running.CurrentRun.Proxy.Port != spawned.Port {
		t.Fatalf("proxy port = %d, want %d", running.CurrentRun.Proxy.Port, spawned.Port)
	}
	if len(running.CurrentRun.Proxy.LanURLs) != 1 {
		t.Fatalf("lan urls = %v", running.CurrentRun.Proxy.LanURLs)
	}
	if running.CurrentRun.StartedAt != running.CurrentRun.Proxy.ObservedAt {
		t.Fatalf("startedAt = %q observedAt = %q", running.CurrentRun.StartedAt, running.CurrentRun.Proxy.ObservedAt)
	}
	// running 之后 generated config 必须删除（含 identity nonce），metadata 保留供 stop 证明。
	if _, err := os.Lstat(spawned.ConfigPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("generated config must be removed: %v", err)
	}
	if _, err := os.Lstat(spawned.MetadataFile); err != nil {
		t.Fatalf("canonical metadata must be kept: %v", err)
	}
	record, err := h.repo.ReadNameRecord("ios-login")
	if err != nil || record == nil {
		t.Fatalf("name record = %v err=%v", record, err)
	}
	if record.Phase != session.NamePhaseActive || record.SessionID != result.State.ID {
		t.Fatalf("name record = %+v", record)
	}

	data := Project(result)
	durable, ok := data.Session.Durable.(RunningDurable)
	if !ok {
		t.Fatalf("durable projection = %T", data.Session.Durable)
	}
	health, ok := data.Session.Health.(RunningHealth)
	if !ok {
		t.Fatalf("health projection = %T", data.Session.Health)
	}
	if data.Session.Session.Lifecycle != "running" || durable.Storage != spawned.Storage {
		t.Fatalf("data = %+v", data.Session)
	}
	// 成功的 `session new` 会自动 attach 当前 workspace，并在返回前清除 creationCommit marker。
	attachments, ok := durable.Attachments.(status.Attachments)
	if !ok || attachments.Count != 1 || durable.CreationCommit != nil {
		t.Fatalf("durable = %+v", durable)
	}
	if health.Status != "healthy" || health.ProbeScope != "full" {
		t.Fatalf("health = %+v", health)
	}
	if len(data.Session.Hints) != 2 {
		t.Fatalf("hints = %+v", data.Session.Hints)
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, secret := range []string{"identityNonce", spawned.IdentityNonce, "childEnvironment", "allowedPluginList"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("public DTO leaks %q: %s", secret, encoded)
		}
	}
	if text := RenderText(data); strings.Contains(text, "identity") || strings.Contains(text, spawned.IdentityNonce) {
		t.Fatalf("text leaks internals: %s", text)
	}
}

// TestRunValidationLeavesNoFiles 覆盖输入预检：任何 usage 错误都不产生文件。
func TestRunValidationLeavesNoFiles(t *testing.T) {
	cases := []struct {
		name  string
		input Input
		code  string
	}{
		{"name invalid", Input{Name: "Ios_Login", GlobalPlugins: true}, session.CodeNameInvalid},
		{"name reserved", Input{Name: "70000000-0000-4000-8000-000000000001", GlobalPlugins: true}, session.CodeNameReserved},
		{"port not decimal", Input{Name: "ok", Port: "0x10", GlobalPlugins: true}, CodePortInvalid},
		{"port out of range", Input{Name: "ok", Port: "70000", GlobalPlugins: true}, CodePortInvalid},
		{"port provided but empty", Input{Name: "ok", Port: "", PortProvided: true, GlobalPlugins: true}, CodePortInvalid},
		{"cache too small", Input{Name: "ok", RequestCacheSize: "599", GlobalPlugins: true}, CodeRequestCacheInvalid},
		{"cache not canonical", Input{Name: "ok", RequestCacheSize: "0600", GlobalPlugins: true}, CodeRequestCacheInvalid},
		{"cache provided but empty", Input{Name: "ok", RequestCacheSize: "", RequestCacheSizeProvided: true, GlobalPlugins: true}, CodeRequestCacheInvalid},
		{"plugin reserved", Input{Name: "ok", Plugins: []string{"http"}, GlobalPlugins: true}, "SESSION_PLUGIN_INVALID"},
		{"plugin conflict", Input{Name: "ok", Plugins: []string{"script"}, GlobalPlugins: false}, "SESSION_PLUGIN_OPTIONS_CONFLICT"},
		{"plugin count over cap", Input{Name: "ok", Plugins: manyPlugins(session.MaxRequestedPlugins + 1), GlobalPlugins: true}, "SESSION_PLUGIN_INVALID"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			h := newHarness(t)
			_, err := h.run(testCase.input)
			pe := h.requireCode(err, testCase.code)
			if pe.Category != protocol.CategoryUsage {
				t.Fatalf("category = %s, want usage", pe.Category)
			}
			if _, statErr := os.Lstat(h.paths.Root()); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("validation must not touch the state namespace: %v", statErr)
			}
		})
	}
}

// manyPlugins 生成 count 个互不相同的合法 protocol。
func manyPlugins(count int) []string {
	plugins := make([]string, 0, count)
	for index := 0; index < count; index++ {
		plugins = append(plugins, fmt.Sprintf("w2xtest-%04d", index))
	}
	return plugins
}

// TestRunReportsMissingInstallationBeforeAnyState 覆盖安装解析失败：锁定之前返回，不留状态。
func TestRunReportsMissingInstallationBeforeAnyState(t *testing.T) {
	h := newHarness(t)
	h.deps.Installation = func(context.Context) (install.Installation, error) {
		return install.Installation{}, protocol.NewError(protocol.CategoryOperational,
			install.CodeNotInstalled, "No supported Whistle installation was found", nil)
	}
	useCase, err := New(h.deps)
	if err != nil {
		t.Fatalf("create.New: %v", err)
	}
	_, runErr := useCase.Run(context.Background(), Input{Name: "no-whistle", GlobalPlugins: true})
	h.requireCode(runErr, install.CodeNotInstalled)
	if len(h.locks.acquires) != 0 {
		t.Fatalf("installation failure must happen before locking: %v", h.locks.acquires)
	}
	h.requireNoState()
}

// TestRunRejectsExistingSession 覆盖同名 running/stopped 与 needs-recovery 的稳定错误。
func TestRunRejectsExistingSession(t *testing.T) {
	h := newHarness(t)
	if _, err := h.run(Input{Name: "existing", GlobalPlugins: true}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_, err := h.run(Input{Name: "existing", GlobalPlugins: true})
	pe := h.requireCode(err, CodeAlreadyExists)
	if pe.Details["status"] != "running" {
		t.Fatalf("details = %v", pe.Details)
	}
	if len(h.process.spawns) != 1 {
		t.Fatalf("a second spawn must not happen: %d", len(h.process.spawns))
	}
}

// TestRunRejectsNeedsRecoverySession 覆盖同名 needs-recovery：直接拒绝，不重试创建。
func TestRunRejectsNeedsRecoverySession(t *testing.T) {
	h := newHarness(t)
	seedNeedsRecovery(t, h, "needs")
	_, err := h.run(Input{Name: "needs", GlobalPlugins: true})
	pe := h.requireCode(err, CodeNeedsRecovery)
	if pe.Details["origin"] != string(session.RecoveryOriginNew) {
		t.Fatalf("details = %v", pe.Details)
	}
	if len(h.process.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0", len(h.process.spawns))
	}
}

// TestRunReportsLockedName 覆盖 name 锁被占用。
func TestRunReportsLockedName(t *testing.T) {
	h := newHarness(t)
	h.locks.acquireErr[resourceKey(storage.SessionNameLockResource("busy"))] = protocol.NewError(
		protocol.CategoryOperational, "SESSION_LOCKED", "Session resource is locked by another mutation", nil)
	_, err := h.run(Input{Name: "busy", GlobalPlugins: true})
	h.requireCode(err, "SESSION_LOCKED")
	if _, statErr := os.Lstat(h.paths.Root()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("locked name must not create state: %v", statErr)
	}
}

// TestRunReportsLockedSession 覆盖 session 锁被占用：保留 creating state，稍后同名 new 可继续。
func TestRunReportsLockedSession(t *testing.T) {
	h := newHarness(t, 18080)
	h.locks.failSessionAcquire = true
	_, err := h.run(Input{Name: "busy-session", GlobalPlugins: true})
	h.requireCode(err, "SESSION_LOCKED")
	if len(h.process.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0", len(h.process.spawns))
	}
	state := h.onlyState()
	if state.Lifecycle() != session.StatusCreating {
		t.Fatalf("creating state must stay for the next attempt: %#v", state)
	}
	// 锁释放后同名 new 复用同一 UUID 并成功。
	h.locks.failSessionAcquire = false
	result, err := h.run(Input{Name: "busy-session", GlobalPlugins: true})
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if result.State.ID != state.Identity().ID {
		t.Fatalf("retry must reuse the reserved UUID")
	}
	if !result.Recovered || result.PreviousLifecycle == nil || *result.PreviousLifecycle != session.StatusCreating {
		t.Fatalf("result = %+v", result)
	}
}

// TestExistingSessionErrorMapsLifecycle 覆盖同名已存在/需恢复的错误映射。
func TestExistingSessionErrorMapsLifecycle(t *testing.T) {
	stopped := &session.StoppedState{
		Meta:   session.Meta{ID: "70000000-0000-4000-8000-0000000000aa", Name: "stopped-one"},
		Status: session.StatusStopped,
	}
	pe := protocol.FromError(existingSessionError(stopped))
	if pe.Code != CodeAlreadyExists || pe.Details["status"] != "stopped" {
		t.Fatalf("error = %+v", pe)
	}
}

// TestRunRejectsExplicitPortInUse 覆盖显式端口冲突：直接报错，不启动也不换端口。
func TestRunRejectsExplicitPortInUse(t *testing.T) {
	h := newHarness(t)
	h.portAvail[18090] = false
	_, err := h.run(Input{Name: "explicit", Port: "18090", GlobalPlugins: true})
	pe := h.requireCode(err, CodePortInUse)
	if pe.Details["port"] != 18090 {
		t.Fatalf("details = %v", pe.Details)
	}
	if len(h.process.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0", len(h.process.spawns))
	}
	h.requireNoState()
}

// TestRunReportsExplicitPortCollisionAfterSpawn 覆盖“探测时可用、spawn 后才被占用”的显式端口。
//
// 显式端口只有一次机会（不换端口），但对外错误必须是 SESSION_PORT_IN_USE，而不是让 milestone 之前的
// 碰撞事实被兜成 CLI_INTERNAL_ERROR。
func TestRunReportsExplicitPortCollisionAfterSpawn(t *testing.T) {
	h := newHarness(t)
	h.process.setConfig(fakeProcessConfig{
		ownership: func(context.Context, int, plan.Plan) (proc.OwnershipProbe, *proc.HandshakeFailure) {
			return proc.OwnershipProbe{}, &proc.HandshakeFailure{
				Kind: proc.HandshakePortOccupied, Stage: proc.HandshakeStageSpawn, Reason: "STORAGE_MISMATCH",
			}
		},
	})
	_, err := h.run(Input{Name: "explicit-race", Port: "18090", GlobalPlugins: true})
	pe := h.requireCode(err, CodePortInUse)
	if pe.Category != protocol.CategoryOperational {
		t.Fatalf("category = %s", pe.Category)
	}
	if pe.Details["port"] != 18090 || pe.Details["reasonCode"] != "PORT_COLLISION" {
		t.Fatalf("details = %v", pe.Details)
	}
	if len(h.process.spawns) != 1 {
		t.Fatalf("spawns = %d, want 1 (explicit port never retries)", len(h.process.spawns))
	}
	// 清理完整：state 与 name 预留都必须删除，不留下无意义的 needs-recovery。
	h.requireNoState()
}

// TestRunRetriesAutoPortAfterCollision 覆盖 ownership 前碰撞：换新端口/suffix，并留下退休摘要。
func TestRunRetriesAutoPortAfterCollision(t *testing.T) {
	h := newHarness(t, 18080, 18081)
	h.process.setConfig(fakeProcessConfig{
		ownership: func(_ context.Context, idx int, p plan.Plan) (proc.OwnershipProbe, *proc.HandshakeFailure) {
			if idx == 1 {
				return proc.OwnershipProbe{}, &proc.HandshakeFailure{
					Kind: proc.HandshakePortOccupied, Stage: proc.HandshakeStageSpawn, Reason: "STORAGE_MISMATCH",
				}
			}
			return defaultOwnership(p), nil
		},
	})
	result, err := h.run(Input{Name: "retry", GlobalPlugins: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(h.process.spawns) != 2 {
		t.Fatalf("spawns = %d, want 2", len(h.process.spawns))
	}
	if h.process.spawns[0].Port == h.process.spawns[1].Port ||
		h.process.spawns[0].Storage == h.process.spawns[1].Storage ||
		h.process.spawns[0].IdentityNonce == h.process.spawns[1].IdentityNonce {
		t.Fatalf("retry must use a fresh port/storage/nonce: %+v", h.process.spawns)
	}
	state := h.onlyState()
	running, ok := state.(*session.RunningState)
	if !ok {
		t.Fatalf("state = %#v", state)
	}
	if running.CurrentRun.Proxy.Port != 18081 {
		t.Fatalf("port = %d", running.CurrentRun.Proxy.Port)
	}
	// 被碰撞的 candidate 的 artifacts 必须已清理。
	first := h.process.spawns[0]
	if _, err := os.Lstat(first.MetadataFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("first candidate metadata must be removed: %v", err)
	}
	if _, err := os.Lstat(first.StorageDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("first candidate storage must be removed: %v", err)
	}
	_ = result
}

// TestRunFailsWhenAllAutoPortsCollide 覆盖 3 个 candidate 全部碰撞。
func TestRunFailsWhenAllAutoPortsCollide(t *testing.T) {
	h := newHarness(t, 18080, 18081, 18082)
	h.process.setConfig(fakeProcessConfig{
		ownership: func(context.Context, int, plan.Plan) (proc.OwnershipProbe, *proc.HandshakeFailure) {
			return proc.OwnershipProbe{}, &proc.HandshakeFailure{
				Kind: proc.HandshakePortOccupied, Stage: proc.HandshakeStageSpawn, Reason: "STORAGE_MISMATCH",
			}
		},
	})
	_, err := h.run(Input{Name: "all-collide", GlobalPlugins: true})
	h.requireCode(err, CodePortAllocationFailed)
	if len(h.process.spawns) != session.MaxCandidateCount {
		t.Fatalf("spawns = %d, want %d", len(h.process.spawns), session.MaxCandidateCount)
	}
	h.requireNoState()
}

// TestRunDoesNotRetryPerAfterOwnershipFailure 覆盖 milestone 之后的失败：不换端口，直接回滚。
func TestRunDoesNotRetryAfterOwnershipFailure(t *testing.T) {
	h := newHarness(t, 18080, 18081, 18082)
	h.process.setConfig(fakeProcessConfig{
		preflight: func(int, plan.Plan, proc.OwnershipProbe) (proc.HandshakeObservation, *proc.HandshakeFailure) {
			return proc.HandshakeObservation{}, &proc.HandshakeFailure{
				Kind: proc.HandshakeIdentityMismatch, Stage: proc.HandshakeStageIdentity, Reason: "WHISTLE_IDENTITY_MISMATCH",
			}
		},
	})
	_, err := h.run(Input{Name: "identity", GlobalPlugins: true})
	h.requireCode(err, CodeIdentityMismatch)
	if len(h.process.spawns) != 1 {
		t.Fatalf("spawns = %d, want 1 (no port retry after ownership)", len(h.process.spawns))
	}
	if h.process.stopped != 1 {
		t.Fatalf("stop calls = %d, want 1", h.process.stopped)
	}
	h.requireNoState()
}

// TestRunCleansUpWhenCapabilityFails 覆盖 capability 失败后的完整回滚。
func TestRunCleansUpWhenCapabilityFails(t *testing.T) {
	h := newHarness(t, 18080)
	h.process.setConfig(fakeProcessConfig{
		preflight: func(int, plan.Plan, proc.OwnershipProbe) (proc.HandshakeObservation, *proc.HandshakeFailure) {
			return proc.HandshakeObservation{}, &proc.HandshakeFailure{
				Kind: proc.HandshakeCapabilityUnavailable, Stage: proc.HandshakeStageCapability,
				Reason: "WHISTLE_CAPABILITY_UNAVAILABLE",
			}
		},
	})
	_, err := h.run(Input{Name: "capability", GlobalPlugins: true})
	h.requireCode(err, CodeCapabilityUnavailable)
	spawned := h.process.spawns[0]
	for _, path := range []string{spawned.ConfigPath, spawned.MetadataFile, spawned.StorageDir} {
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("%s must be removed by rollback: %v", path, statErr)
		}
	}
	h.requireNoState()
}

// TestRunStartFailureIsReported 覆盖 w2 start 非零退出。
func TestRunStartFailureIsReported(t *testing.T) {
	h := newHarness(t, 18080)
	h.process.setConfig(fakeProcessConfig{
		startResult:        proc.ProcessResult{ExitCode: 2},
		skipSpawnArtifacts: true,
	})
	_, err := h.run(Input{Name: "start-failed", GlobalPlugins: true})
	pe := h.requireCode(err, CodeStartFailed)
	if pe.Details["exitCode"] != 2 {
		t.Fatalf("details = %v", pe.Details)
	}
	h.requireNoState()
}

// TestRunStartTimeoutIsReported 覆盖共享起点 deadline 到期后的回滚。
func TestRunStartTimeoutIsReported(t *testing.T) {
	h := newHarness(t, 18080)
	h.deps.Limits.StartDeadline = 20 * time.Millisecond
	useCase, err := New(h.deps)
	if err != nil {
		t.Fatalf("create.New: %v", err)
	}
	h.useCase = useCase
	h.process.setConfig(fakeProcessConfig{
		ownership: func(ctx context.Context, _ int, p plan.Plan) (proc.OwnershipProbe, *proc.HandshakeFailure) {
			<-ctx.Done()
			return proc.OwnershipProbe{}, &proc.HandshakeFailure{
				Kind: proc.HandshakeTimeout, Stage: proc.HandshakeStageSpawn, Reason: "WHISTLE_START_TIMEOUT",
			}
		},
	})
	_, err = h.useCase.Run(context.Background(), Input{Name: "slow", GlobalPlugins: true})
	h.requireCode(err, CodeStartTimeout)
	h.requireNoState()
	if len(h.process.spawns) != 1 {
		t.Fatalf("spawns = %d, want 1", len(h.process.spawns))
	}
}

// TestRunCancellationUsesRollbackPath 覆盖 SIGINT/SIGTERM：返回取消码且不留下 running。
func TestRunCancellationUsesRollbackPath(t *testing.T) {
	h := newHarness(t, 18080)
	ctx, cancel := context.WithCancel(context.Background())
	h.process.setConfig(fakeProcessConfig{
		ownership: func(inner context.Context, _ int, _ plan.Plan) (proc.OwnershipProbe, *proc.HandshakeFailure) {
			cancel()
			<-inner.Done()
			return proc.OwnershipProbe{}, &proc.HandshakeFailure{
				Kind: proc.HandshakeCancelled, Stage: proc.HandshakeStageSpawn, Reason: "CLI_COMMAND_CANCELLED",
			}
		},
	})
	_, err := h.useCase.Run(ctx, Input{Name: "cancel", GlobalPlugins: true})
	h.requireCode(err, CodeCancelled)
	h.requireNoState()
	if len(h.runningStates()) != 0 {
		t.Fatalf("cancellation must not leave a running state")
	}
}

// TestRunIncompleteCleanupPublishesNeedsRecovery 覆盖回滚不完整：state 进入 needs-recovery。
func TestRunIncompleteCleanupPublishesNeedsRecovery(t *testing.T) {
	h := newHarness(t, 18080)
	h.process.setConfig(fakeProcessConfig{
		ownership: func(context.Context, int, plan.Plan) (proc.OwnershipProbe, *proc.HandshakeFailure) {
			return proc.OwnershipProbe{}, &proc.HandshakeFailure{
				Kind: proc.HandshakeIdentityMismatch, Stage: proc.HandshakeStageIdentity, Reason: "WHISTLE_IDENTITY_MISMATCH",
			}
		},
		stop: func(context.Context, plan.Plan) (proc.StopResult, error) {
			return proc.StopResult{
				Complete: false,
				Proven:   true,
				MainPID:  4242,
				Residuals: []proc.Residual{
					{Kind: proc.ResidualProcess, Target: "pid:4242", Reason: "main-still-alive"},
				},
				Reason: "main-still-alive",
			}, nil
		},
	})
	_, err := h.run(Input{Name: "stuck", GlobalPlugins: true})
	pe := h.requireCode(err, CodeRollbackIncomplete)
	prior, ok := pe.Details["priorError"].(protocol.Object)
	if !ok || prior["code"] != CodeIdentityMismatch {
		t.Fatalf("details = %v", pe.Details)
	}
	state := h.onlyState()
	recovery, ok := state.(*session.RecoveringNewState)
	if !ok || recovery.Lifecycle() != session.StatusNeedsRecovery {
		t.Fatalf("state = %#v", state)
	}
	if recovery.PriorError.Code != CodeIdentityMismatch {
		t.Fatalf("priorError = %+v", recovery.PriorError)
	}
	if len(recovery.Residuals) != 1 || recovery.Residuals[0].ReasonCode != "main-still-alive" {
		t.Fatalf("residuals = %+v", recovery.Residuals)
	}
	// 同名再次 new 必须直接返回 SESSION_NEEDS_RECOVERY，并且不再 spawn。
	_, err = h.run(Input{Name: "stuck", GlobalPlugins: true})
	h.requireCode(err, CodeNeedsRecovery)
	if len(h.process.spawns) != 1 {
		t.Fatalf("spawns = %d, want 1", len(h.process.spawns))
	}
}

// TestRunReportsRuntimePathTooLong 断言长 HOME 在生成启动计划时失败并被完整回滚。
//
// starting 8.0.3 把 expectedMain 的完整路径编码成 metadata/error 文件名；HOME 过长时这些名字会超过
// 255 字节。此时必须在任何 spawn/写文件之前给出 WHISTLE_RUNTIME_PATH_TOO_LONG，而不是把之后的
// lstat ENAMETOOLONG 报成“candidate artifact 已存在”。
func TestRunReportsRuntimePathTooLong(t *testing.T) {
	home := filepath.Join(shortTempDir(t), strings.Repeat("h", 200))
	h := newHarnessAt(t, home)
	_, err := h.run(Input{Name: "long-home", GlobalPlugins: true})
	pe := h.requireCode(err, provision.CodeRuntimePathTooLong)
	if pe.Category != protocol.CategoryOperational || pe.Category.ExitCode() != 1 {
		t.Fatalf("category = %s", pe.Category)
	}
	if len(pe.Hints) == 0 || pe.Hints[0].Kind != protocol.HintRecovery {
		t.Fatalf("hints = %+v", pe.Hints)
	}
	if len(h.process.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0", len(h.process.spawns))
	}
	// creating state 与 name 预留必须被回滚，runtime 目录不能留下任何 artifact。
	h.requireNoState()
	if _, statErr := os.Lstat(h.paths.RuntimeRoot()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("runtime root touched: %v", statErr)
	}
}
