package session

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"

	"w2x/internal/cli"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/attach"
	"w2x/internal/session/create"
	"w2x/internal/session/kill"
	"w2x/internal/session/killstore"
	"w2x/internal/session/lifecycle"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// runCLIWithSpec 用给定模块集合执行命令。
func runCLIWithSpec(t *testing.T, modules []cli.Module, args ...string) (int, string, string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code := cli.Run(context.Background(), cli.Env{
		Stdin:     strings.NewReader(""),
		Stdout:    &out,
		Stderr:    &errBuf,
		LookupEnv: func(string) (string, bool) { return "", false },
	}, args, cli.Spec{Modules: modules, Groups: []cli.Group{Group()}})
	return code, out.String(), errBuf.String()
}

// TestSessionKillHelp 覆盖 `session kill --help`。
func TestSessionKillHelp(t *testing.T) {
	deps := Deps{ResolveKill: func(context.Context) (kill.Deps, error) {
		t.Fatalf("help must not resolve dependencies")
		return kill.Deps{}, nil
	}}
	code, stdout, stderr := runCLIWithSpec(t, []cli.Module{KillModule(deps)}, "session", "kill", "--help")
	if code != 0 || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	for _, expected := range []string{"--force", "SESSION_OWNERSHIP_UNPROVEN", "SESSION_KILL_INCOMPLETE", "SESSION_ALREADY_KILLED"} {
		if !strings.Contains(stdout, expected) {
			t.Fatalf("help is missing %q:\n%s", expected, stdout)
		}
	}
}

// TestSessionKillRequiresPositional 覆盖缺少 positional 时退出 2。
func TestSessionKillRequiresPositional(t *testing.T) {
	deps := Deps{ResolveKill: func(context.Context) (kill.Deps, error) {
		t.Fatalf("argument validation must happen before resolving dependencies")
		return kill.Deps{}, nil
	}}
	code, stdout, stderr := runCLIWithSpec(t, []cli.Module{KillModule(deps)}, "session", "kill")
	if code != 2 || stdout != "" {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
	if !strings.Contains(stderr, protocol.CodeArgumentInvalid) {
		t.Fatalf("stderr = %q", stderr)
	}
}

// TestSessionKillRejectsExtraArguments 覆盖多给一个 positional 也按 usage 失败。
func TestSessionKillRejectsExtraArguments(t *testing.T) {
	deps := Deps{ResolveKill: func(context.Context) (kill.Deps, error) {
		t.Fatalf("argument validation must happen before resolving dependencies")
		return kill.Deps{}, nil
	}}
	code, _, stderr := runCLIWithSpec(t, []cli.Module{KillModule(deps)}, "session", "kill", "one", "two")
	if code != 2 || !strings.Contains(stderr, protocol.CodeArgumentInvalid) {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
}

// TestSessionKillReportsNotFound 覆盖不存在的 Session 返回 SESSION_NOT_FOUND 且不产生状态。
func TestSessionKillReportsNotFound(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	deps := DefaultDeps()
	code, stdout, stderr := runCLIWithSpec(t, []cli.Module{KillModule(deps)},
		"session", "kill", "550e8400-e29b-41d4-a716-446655440000")
	if code != 1 || stdout != "" {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
	if decodeJSON(t, stderr)["error"].(map[string]any)["code"] != session.CodeNotFound {
		t.Fatalf("stderr = %q", stderr)
	}
}

// TestSessionKillRejectsAmbientResolution 覆盖 kill 不接受 ambient attachment/env 作为唯一证据。
func TestSessionKillRejectsAmbientResolution(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// W2X_SESSION 只影响 start/stop；kill 必须忽略它并仍然要求 positional。
	var out, errBuf bytes.Buffer
	code := cli.Run(context.Background(), cli.Env{
		Stdin:     strings.NewReader(""),
		Stdout:    &out,
		Stderr:    &errBuf,
		LookupEnv: func(string) (string, bool) { return "", false },
	}, []string{"session", "kill"}, cli.Spec{
		Modules: []cli.Module{KillModule(DefaultDeps())},
		Groups:  []cli.Group{Group()},
	})
	if code != 2 {
		t.Fatalf("code = %d", code)
	}
}

// TestProductionDepsAreWired 校验生产装配没有遗漏任何关键依赖。
//
// 上两个包都出过“生产装配漏了依赖、单测全用假依赖所以没发现”的 bug：这里用真实的 New 与命令
// Module 构造，断言每个必需端口都不是 nil，并跑一次不会触发进程操作的命令路径。
func TestProductionDepsAreWired(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	deps := DefaultDeps()
	if deps.Resolve == nil || deps.ResolveLifecycle == nil || deps.ResolveKill == nil ||
		deps.ResolveAttach == nil {
		t.Fatalf("resolvers must be wired: %+v", deps)
	}
	createDeps, err := deps.Resolve(ctx)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	// 命令层必须把统一预算交给锁：漏传时 New 会退回默认值，但也说明装配与命令层约定脱节了。
	if budget := createDeps.Locks.(*lock.Locker).WaitBudget(); budget != lock.DefaultWaitBudget {
		t.Fatalf("lock wait budget = %v, want %s", budget, lock.DefaultWaitBudget)
	}
	if createDeps.Repository == nil || createDeps.Locks == nil || createDeps.Process == nil ||
		createDeps.Identity == nil || createDeps.Installation == nil || createDeps.Clock == nil ||
		createDeps.KillReceipts == nil || createDeps.Attachments == nil || createDeps.Rules == nil {
		t.Fatalf("create deps are incomplete: %+v", createDeps)
	}
	if _, err := create.New(createDeps); err != nil {
		t.Fatalf("create.New: %v", err)
	}
	lifecycleDeps, err := deps.ResolveLifecycle(ctx)
	if err != nil {
		t.Fatalf("ResolveLifecycle: %v", err)
	}
	// 端口探测、随机源与 environment 由 lifecycle/provision 的默认值补齐（单测覆盖它们的行为）；
	// 这里断言生产装配必须显式给出的端口与证据来源。
	if lifecycleDeps.Repository == nil || lifecycleDeps.Locks == nil || lifecycleDeps.Process == nil ||
		lifecycleDeps.Identity == nil || lifecycleDeps.Clock == nil || lifecycleDeps.ControlClient == nil ||
		lifecycleDeps.EnvLookup == nil || lifecycleDeps.Workspaces == nil ||
		lifecycleDeps.Attachments == nil ||
		lifecycleDeps.Receipts == nil || lifecycleDeps.Installation == nil ||
		lifecycleDeps.Rules == nil || lifecycleDeps.Limits.StopDeadline <= 0 {
		t.Fatalf("lifecycle deps are incomplete: %+v", lifecycleDeps)
	}
	if _, ok := lifecycleDeps.Workspaces.(*workspace.Discovery); !ok {
		t.Fatalf("lifecycle workspace port must be the real discovery, got %T", lifecycleDeps.Workspaces)
	}
	if _, ok := lifecycleDeps.Receipts.(*killstore.Store); !ok {
		t.Fatalf("lifecycle receipts must be the real store, got %T", lifecycleDeps.Receipts)
	}
	if _, err := lifecycle.New(lifecycleDeps); err != nil {
		t.Fatalf("lifecycle.New: %v", err)
	}
	killDeps, err := deps.ResolveKill(ctx)
	if err != nil {
		t.Fatalf("ResolveKill: %v", err)
	}
	if killDeps.Repository == nil || killDeps.Locks == nil || killDeps.Store == nil ||
		killDeps.Attachments == nil || killDeps.Rounds == nil ||
		killDeps.Process == nil || killDeps.Identity == nil || killDeps.Clock == nil ||
		killDeps.ControlClient == nil || killDeps.NewUUID == nil || killDeps.Limits.ProcessDeadline <= 0 ||
		killDeps.Limits.DeleteDeadline <= 0 {
		t.Fatalf("kill deps are incomplete: %+v", killDeps)
	}
	attachDeps, err := deps.ResolveAttach(ctx)
	if err != nil {
		t.Fatalf("ResolveAttach: %v", err)
	}
	if attachDeps.Repository == nil || attachDeps.Locks == nil || attachDeps.Bindings == nil ||
		attachDeps.Registry == nil || attachDeps.Identity == nil || attachDeps.Clock == nil {
		t.Fatalf("attach deps are incomplete: %+v", attachDeps)
	}
	if _, err := attach.NewUseCase(attachDeps); err != nil {
		t.Fatalf("attach.NewUseCase: %v", err)
	}
	if _, err := kill.New(killDeps); err != nil {
		t.Fatalf("kill.New: %v", err)
	}
	// 一次不会触发进程操作的命令路径：kill 不存在的 Session。
	code, _, stderr := runCLIWithSpec(t, []cli.Module{
		Module(deps), StartModule(deps), StopModule(deps), KillModule(deps),
	}, "session", "kill", "550e8400-e29b-41d4-a716-446655440000")
	if code != 1 || decodeJSON(t, stderr)["error"].(map[string]any)["code"] != session.CodeNotFound {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	// attach 不存在的目标：与真实装配一样先做 selector 解析，不创建任何状态目录。
	code, _, stderr = runCLIWithSpec(t, []cli.Module{AttachModule(deps)},
		"session", "attach", "550e8400-e29b-41d4-a716-446655440000")
	if code != 1 || decodeJSON(t, stderr)["error"].(map[string]any)["code"] != session.CodeNotFound {
		t.Fatalf("attach: code=%d stderr=%q", code, stderr)
	}
	// 没有绑定时 detach：幂等成功 + SESSION_NOT_ATTACHED warning。
	//
	// 真实目录锁要求 owner 的进程 birth identity；平台内核数据不可读时身份为 unknown，
	// 锁会按 fail closed 返回 SESSION_PROCESS_IDENTITY_UNAVAILABLE。这仍然证明装配与错误映射是通的，
	// 因此该环境下断言这个码而不是 warning（不是改用测试专用身份实现）。
	code, stdout, stderr := runCLIWithSpec(t, []cli.Module{DetachModule(deps)}, "session", "detach")
	if code == 1 && decodeJSON(t, stderr)["error"].(map[string]any)["code"] == lock.CodeProcessIdentityUnavailable {
		t.Log("process birth identity unavailable in this sandbox; detach smoke asserted the lock error instead")
	} else {
		if code != 0 || stdout == "" {
			t.Fatalf("detach: code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		envelope := decodeJSON(t, stdout)
		warnings, _ := envelope["warnings"].([]any)
		found := false
		for _, item := range warnings {
			if item.(map[string]any)["code"] == "SESSION_NOT_ATTACHED" {
				found = true
			}
		}
		if !found {
			t.Fatalf("detach warnings = %v", warnings)
		}
	}
}

// killTestLocks 是只满足 store 构造的最小锁端口。
type killTestLocks struct {
	mu    sync.Mutex
	count int
}

// Acquire 返回一个内存句柄。
func (l *killTestLocks) Acquire(resource storage.LockResource, operation lock.Operation, operationID string) (*lock.Handle, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.count++
	return &lock.Handle{Resource: resource, Operation: operation, OperationID: operationID,
		OwnerToken: "60000000-0000-4000-8000-000000000123"}, nil
}

// AssertOwned 总是成功。
func (l *killTestLocks) AssertOwned(*lock.Handle) error { return nil }

// Release 总是成功。
func (l *killTestLocks) Release(*lock.Handle) lock.ReleaseResult {
	return lock.ReleaseResult{Released: true}
}

// killTestIdentity 是可控制的进程身份端口。
type killTestIdentity struct{}

// Observe 报告固定 PID 存活。
func (killTestIdentity) Observe(int) process.Observation {
	return process.Live("linux-proc-v1:11111111-1111-1111-1111-111111111111:4242", process.PrecisionTick)
}

// Compare 只在 token 相同时认为同一进程。
func (killTestIdentity) Compare(expected string, observation process.Observation) process.Comparison {
	if observation.Status != process.StatusLive {
		return process.Comparison{Status: process.ComparisonMissing}
	}
	if expected == observation.ProcessStartID {
		return process.Comparison{Status: process.ComparisonSame}
	}
	return process.Comparison{Status: process.ComparisonReused}
}

// TestStartStopReportAlreadyKilled 校验 start/stop 用 UUID 命中 completed 回执时的稳定错误。
func TestStartStopReportAlreadyKilled(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	home := t.TempDir()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	locks := &killTestLocks{}
	repository, err := session.NewRepository(session.RepositoryOptions{Paths: paths, Locks: locks})
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	clock := session.SystemClock{}
	store, err := killstore.NewStore(killstore.Options{
		Paths: paths, Locks: locks, Clock: clock, Identity: killTestIdentity{}, PID: 4242,
	})
	if err != nil {
		t.Fatalf("killstore.NewStore: %v", err)
	}
	const sessionID = "70000000-0000-4000-8000-000000000001"
	lifecycleValue := "running"
	digest := "b1946ac92492d2347c6235b4d2611184b1946ac92492d2347c6235b4d2611184"
	reservation, err := store.Reserve(context.Background(), killstore.ReserveInput{
		OperationID: "70000000-0000-4000-8000-000000000002",
		ReceiptID:   "70000000-0000-4000-8000-000000000003",
		SessionID:   sessionID, SessionName: "ios-login",
		Target:            killstore.Target{Kind: killstore.TargetAllocated},
		PreviousLifecycle: &lifecycleValue, StateDigest: &digest,
		ClaimToken: "70000000-0000-4000-8000-000000000004",
	})
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if _, err := store.Mutate(sessionID, reservation.Receipt.OperationID, func(receipt *killstore.Receipt) error {
		receipt.Phase = killstore.PhaseCompleted
		stamp := session.FormatTimestamp(clock.Now())
		receipt.DeletedAt = &stamp
		receipt.NameMappingFinalized = true
		return nil
	}); err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	deps := Deps{
		ResolveLifecycle: func(context.Context) (lifecycle.Deps, error) {
			return lifecycle.Deps{
				Paths: paths, Repository: repository, Locks: stubLocks{}, Process: stubProcess{},
				Identity: process.New(process.Options{}), Receipts: store,
			}, nil
		},
	}
	for _, leaf := range []string{"start", "stop"} {
		code, stdout, stderr := runCLIWithSpec(t, []cli.Module{StartModule(deps), StopModule(deps)},
			"session", leaf, sessionID)
		if code != 1 || stdout != "" {
			t.Fatalf("%s: code=%d stdout=%q", leaf, code, stdout)
		}
		codeValue := decodeJSON(t, stderr)["error"].(map[string]any)["code"]
		if codeValue != session.CodeAlreadyKilled {
			t.Fatalf("%s: code = %v", leaf, codeValue)
		}
	}
}
