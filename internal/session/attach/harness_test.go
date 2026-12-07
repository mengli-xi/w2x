package attach

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/install"
	"w2x/internal/whistle/plan"
)

const (
	// seedSuffix 是测试 storage 使用的固定 suffix。
	seedSuffix = "0123456789abcdef0123456789abcdef"
	// seedNonce 是 43 字符 identity nonce。
	seedNonce = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	// seedPort 是 seed 运行身份端口。
	seedPort = 18099
	// seedPID 是 seed API PID。
	seedPID = 4242
	// seedBootID 是 birth token 的 boot id。
	seedBootID = "11111111-1111-1111-1111-111111111111"
	// seedNameOperation 是 name 记录使用的 operation。
	seedNameOperation = "60000000-0000-4000-8000-0000000000aa"
)

// stepClock 是每次读取都按固定步长前进的测试时钟。
//
// 默认 1 微秒：足以让 canonical 毫秒时间戳保持单调，又不会让 30 秒预算提前到期。
type stepClock struct {
	mu   sync.Mutex
	next time.Time
	step time.Duration
}

// Now 返回下一个时间点。
func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	step := c.step
	if step <= 0 {
		step = time.Microsecond
	}
	c.next = c.next.Add(step)
	return c.next
}

// setStep 修改每次读取的前进量（模拟扫描预算耗尽）。
func (c *stepClock) setStep(step time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.step = step
}

// advance 推进时钟。
func (c *stepClock) advance(duration time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next = c.next.Add(duration)
}

// fakeLocks 是内存 mutation 锁端口。
type fakeLocks struct {
	mu       sync.Mutex
	held     map[string]*lock.Handle
	count    int
	lockedBy map[string]string
}

// newFakeLocks 构造空锁集合。
func newFakeLocks() *fakeLocks {
	return &fakeLocks{held: map[string]*lock.Handle{}, lockedBy: map[string]string{}}
}

// lockKey 生成稳定的内存键。
func lockKey(resource storage.LockResource) string {
	return string(resource.Kind) + "|" + resource.SessionID + resource.Name
}

// Acquire 模拟非阻塞获取。
func (f *fakeLocks) Acquire(resource storage.LockResource, operation lock.Operation, operationID string) (*lock.Handle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := lockKey(resource)
	if _, busy := f.held[key]; busy {
		return nil, protocol.NewError(protocol.CategoryOperational, lock.CodeLocked,
			"Session resource is locked by another mutation", protocol.Object{"resourceKind": string(resource.Kind)})
	}
	f.count++
	handle := &lock.Handle{
		Resource: resource, Operation: operation, OperationID: operationID,
		OwnerToken: fmt.Sprintf("60000000-0000-4000-8000-%012d", f.count),
	}
	f.held[key] = handle
	return handle, nil
}

// SeedHold 模拟另一个进程持有某把锁（用于并发用例）。
func (f *fakeLocks) SeedHold(resource storage.LockResource) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held[lockKey(resource)] = &lock.Handle{Resource: resource, OwnerToken: "seed-owner"}
}

// ReleaseHold 释放 SeedHold 注入的锁。
func (f *fakeLocks) ReleaseHold(resource storage.LockResource) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.held, lockKey(resource))
}

// AssertOwned 模拟 effect 边界复核。
func (f *fakeLocks) AssertOwned(handle *lock.Handle) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	stored, ok := f.held[lockKey(handle.Resource)]
	if !ok || stored.OwnerToken != handle.OwnerToken {
		return protocol.NewError(protocol.CategoryOperational, lock.CodeLockLost,
			"Session mutation lock ownership was lost", nil)
	}
	return nil
}

// Release 模拟释放。
func (f *fakeLocks) Release(handle *lock.Handle) lock.ReleaseResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.held, lockKey(handle.Resource))
	return lock.ReleaseResult{Released: true}
}

// identityFunc 是固定 cwd 的 workspace identity。
type identityFunc func() (workspace.Canonical, error)

// Current 实现 workspace.Identity。
func (f identityFunc) Current() (workspace.Canonical, error) { return f() }

// harness 是一套完全注入的 attachment 环境（真实文件系统 + 内存锁 + 假时钟）。
type harness struct {
	t        *testing.T
	home     string
	paths    storage.Paths
	repo     *session.Repository
	locks    *fakeLocks
	bindings *workspace.Repository
	registry *workspace.Registry
	service  *Service
	useCase  *UseCase
	clock    *stepClock

	mu           sync.Mutex
	uuidCounter  int
	cwd          string
	installation install.Installation
}

// newHarness 构造测试环境；cwd 初始为 <home>/ws。
func newHarness(t *testing.T) *harness {
	t.Helper()
	// 部分用例会用 h.installation 构造启动计划，而 starting 把 expectedMain 的完整路径编码成单段
	// 文件名（plan.Build 拒绝超过 255 字节）。评审环境的 TMPDIR 可能很长，因此用 /tmp 下的短根。
	home, err := os.MkdirTemp("/tmp", "w2x-attach-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	locks := newFakeLocks()
	repo, err := session.NewRepository(session.RepositoryOptions{Paths: paths, Locks: locks})
	if err != nil {
		t.Fatalf("session.NewRepository: %v", err)
	}
	bindings, err := workspace.NewRepository(paths)
	if err != nil {
		t.Fatalf("workspace.NewRepository: %v", err)
	}
	registry, err := workspace.NewRegistry(paths)
	if err != nil {
		t.Fatalf("workspace.NewRegistry: %v", err)
	}
	h := &harness{
		t: t, home: home, paths: paths, repo: repo, locks: locks,
		bindings: bindings, registry: registry,
		clock: &stepClock{next: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)},
	}
	h.cwd = filepath.Join(home, "ws")
	if err := os.MkdirAll(h.cwd, 0o700); err != nil {
		t.Fatalf("mkdir cwd: %v", err)
	}
	deps := Deps{
		Paths: paths, Repository: repo, Locks: locks, Bindings: bindings, Registry: registry,
		Identity: identityFunc(func() (workspace.Canonical, error) {
			return workspace.OSIdentity{Cwd: func() (string, error) { return h.currentCwd(), nil }}.Current()
		}),
		Clock:   h.clock,
		NewUUID: h.newUUID,
	}
	service, err := NewService(deps)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	useCase, err := NewUseCase(deps)
	if err != nil {
		t.Fatalf("NewUseCase: %v", err)
	}
	h.service = service
	h.useCase = useCase
	h.installation = install.Installation{
		Version:         "2.10.9",
		StartingVersion: "8.0.3",
		PackageRoot:     filepath.Join(home, "whistle"),
		CliEntry:        filepath.Join(home, "whistle", "bin", "whistle.js"),
		MainEntry:       filepath.Join(home, "whistle", "index.js"),
		NodeExecutable:  filepath.Join(home, "bin", "node"),
		WhistleDataBase: filepath.Join(home, "whistle-data"),
		WhistleDataRoot: filepath.Join(home, "whistle-data", ".whistle"),
		CustomDirsRoot:  filepath.Join(home, "whistle-data", ".whistle", "custom_dirs"),
	}
	return h
}

// currentCwd 返回当前测试 cwd。
func (h *harness) currentCwd() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cwd
}

// setCwd 切换测试 cwd（目录必须已创建）。
func (h *harness) setCwd(dir string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cwd = dir
}

// newUUID 生成确定性 UUID v4。
func (h *harness) newUUID() (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.uuidCounter++
	return fmt.Sprintf("70000000-0000-4000-8000-%012d", h.uuidCounter), nil
}

// now 返回 canonical 时间串。
func (h *harness) now() string { return session.FormatTimestamp(h.clock.Now()) }

// workspaceAt 创建并解析一个 canonical workspace。
func (h *harness) workspaceAt(name string) workspace.Canonical {
	h.t.Helper()
	dir := filepath.Join(h.home, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		h.t.Fatalf("mkdir %s: %v", name, err)
	}
	return canonicalOf(h.t, dir)
}

// canonicalOf 解析 path 的 canonical workspace。
func canonicalOf(t *testing.T, path string) workspace.Canonical {
	t.Helper()
	canonical, err := workspace.OSIdentity{Cwd: func() (string, error) { return path, nil }}.Current()
	if err != nil {
		t.Fatalf("workspace identity: %v", err)
	}
	return canonical
}

// seedPlan 构造与 seed state 匹配的启动计划。
func (h *harness) seedPlan(sessionID string) plan.Plan {
	h.t.Helper()
	built, err := plan.Build(plan.Options{
		Paths:            h.paths,
		Installation:     h.installation,
		SessionID:        sessionID,
		StorageSuffix:    seedSuffix,
		CandidateID:      "cand-seed",
		Port:             seedPort,
		RequestCacheSize: 3000,
		IdentityNonce:    seedNonce,
		Plugins:          plan.PluginInput{AllowGlobal: true},
		SourceEnv:        []string{"PATH=/usr/bin:/bin"},
	})
	if err != nil {
		h.t.Fatalf("plan.Build: %v", err)
	}
	return built
}

// seedCreating 写入 reserved name 记录与初始 creating state。
func (h *harness) seedCreating(name string) *session.CreatingState {
	h.t.Helper()
	sessionID, _ := h.newUUID()
	operationID, _ := h.newUUID()
	nameLock, err := h.locks.Acquire(storage.SessionNameLockResource(name), lock.OperationSessionNew, operationID)
	if err != nil {
		h.t.Fatalf("acquire name lock: %v", err)
	}
	record := session.NewNameRecord(name, sessionID, operationID, h.clock)
	if err := h.repo.CreateNameRecord(nameLock, record); err != nil {
		h.t.Fatalf("CreateNameRecord: %v", err)
	}
	incarnationID, _ := h.newUUID()
	bindingID, _ := h.newUUID()
	workdir := h.workspaceAt("ws")
	state, err := session.NewCreatingState(session.NewCreatingInput{
		ID:   sessionID,
		Name: name,
		Operation: session.CreatingOperation{
			Kind: "new", OperationID: operationID, IncarnationID: incarnationID,
			NormalizedOptionsDigest: "b1946ac92492d2347c6235b4d2611184b1946ac92492d2347c6235b4d2611184",
			AutoAttachPlan: session.AutoAttachPlan{
				OperationID: operationID, BindingID: bindingID, Cwd: workdir.Path,
				BindingRoot: workdir.Path, WorkspaceHash: workdir.Hash,
			},
		},
		LaunchIntent: session.LaunchIntent{
			RequestCache: session.RequestCacheSetting{Size: 3000, Source: session.SourceDefault},
			Plugins:      session.PluginPlan{Mode: session.PluginModeDefault, Requested: []session.RequestedPlugin{}},
		},
		Clock: h.clock,
	})
	if err != nil {
		h.t.Fatalf("NewCreatingState: %v", err)
	}
	if err := h.repo.CreateState(nameLock, state); err != nil {
		h.t.Fatalf("CreateState: %v", err)
	}
	_ = h.locks.Release(nameLock)
	return state
}

// seedRunning 写入一个合法 running state（name 记录 active）。
func (h *harness) seedRunning(name string) *session.RunningState {
	h.t.Helper()
	state := h.seedCreating(name)
	p := h.seedPlan(state.ID)
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(state.ID), lock.OperationSessionNew,
		state.Operation.OperationID)
	if err != nil {
		h.t.Fatalf("acquire session lock: %v", err)
	}
	running := h.runningFrom(state, p, lock.OperationSessionNew)
	// creating → running 必须由同一 candidate 的已验证 preflight 投影（session-state.md §4），
	// 因此种子也先按真实 checkpoint 顺序推进到 candidate-preflight。
	preflight := h.advanceCreatingToPreflight(sessionLock, state, p, running)
	running.Revision = preflight.Revision + 1
	running.UpdatedAt = h.now()
	if err := h.repo.CompareAndSwapState(sessionLock, preflight.Revision, running); err != nil {
		h.t.Fatalf("CompareAndSwapState(running): %v", err)
	}
	_ = h.locks.Release(sessionLock)
	h.activateName(name, state.ID, state.Operation.OperationID)
	return running
}

// runningFrom 构造 running state。
func (h *harness) runningFrom(
	state *session.CreatingState,
	p plan.Plan,
	_ lock.Operation,
) *session.RunningState {
	storageValue := session.ManagedStorageFromPlan(provision.CandidatePlanFrom(p, 0))
	metadata := provision.StartingMetadataFromPlan(plan.StartingMetadata{
		Main: p.ExpectedMain, Storage: p.Storage, PID: seedPID, HasPID: true,
	})
	observedAt := h.now()
	run := session.CurrentRun{
		IncarnationID: state.Operation.IncarnationID, AttemptID: state.Operation.OperationID,
		CandidateID: p.CandidateID,
		Storage:     storageValue, Installation: provision.InstallationFromInstall(h.installation),
		ChildEnvironment: provision.ChildEnvironmentFromPlan(p), ExpectedMain: p.ExpectedMain,
		MetadataFile: p.MetadataFile, ErrorFile: p.ErrorFile, IdentityKey: p.IdentityKey,
		IdentityNonce: p.IdentityNonce, Metadata: *metadata, APIPID: seedPID,
		ProcessStartID: fmt.Sprintf("linux-proc-v1:%s:%d", seedBootID, seedPID),
		WhistleVersion: h.installation.Version,
		Proxy: session.ProxyAddress{
			BindHost: session.BindHost, Port: p.Port,
			ControlURL: "http://127.0.0.1:" + strconv.Itoa(p.Port),
			LanURLs:    []string{"http://192.0.2.10:" + strconv.Itoa(p.Port)},
			ObservedAt: observedAt,
		},
		StartedAt: observedAt,
	}
	meta := state.Meta
	meta.Revision = state.Revision + 1
	meta.UpdatedAt = h.now()
	return &session.RunningState{
		Meta: meta, Status: session.StatusRunning, Storage: storageValue, CurrentRun: run,
		CreationCommit: nil, ActiveRound: nil, FailureAudit: []session.FailureAuditEntry{},
	}
}

// advanceCreatingToPreflight 把 reserved creating state 按 checkpoint 顺序推进到 candidate-preflight。
//
// 每步都用真实 repository CAS，preflight 证据直接取自即将发布的 running 身份，保证 candidate 与
// currentRun 逐字段一致；这样测试种子与生产 create 走同一条可验证路径。
func (h *harness) advanceCreatingToPreflight(
	sessionLock *lock.Handle,
	state *session.CreatingState,
	p plan.Plan,
	running *session.RunningState,
) *session.CreatingState {
	h.t.Helper()
	candidatePlan := provision.CandidatePlanFrom(p, 0)
	preparedAt := h.now()
	current := h.casCreating(sessionLock, state, session.CandidateStagePlanned, &session.CandidateAttempt{
		Stage: session.CandidateStagePlanned, Plan: candidatePlan, PreparedAt: preparedAt,
	})
	spawnedAt := h.now()
	current = h.casCreating(sessionLock, current, session.CandidateStageSpawnStarted, &session.CandidateAttempt{
		Stage: session.CandidateStageSpawnStarted, Plan: candidatePlan, PreparedAt: preparedAt, SpawnedAt: &spawnedAt,
	})
	apiPID := running.CurrentRun.APIPID
	processStartID := running.CurrentRun.ProcessStartID
	metadata := running.CurrentRun.Metadata
	current = h.casCreating(sessionLock, current, session.CandidateStageSpawnObserved, &session.CandidateAttempt{
		Stage: session.CandidateStageSpawnObserved, Plan: candidatePlan, PreparedAt: preparedAt, SpawnedAt: &spawnedAt,
		Metadata: &metadata, APIPID: &apiPID, ProcessStartID: &processStartID,
	})
	preflight := session.VerifiedPreflight{
		Version:         running.CurrentRun.WhistleVersion,
		APIPID:          apiPID,
		ProcessStartID:  processStartID,
		Metadata:        metadata,
		Discovered:      []session.DiscoveredPlugin{},
		DisabledPlugins: map[string]bool{},
		ObservedAt:      running.CurrentRun.StartedAt,
	}
	return h.casCreating(sessionLock, current, session.CandidateStagePreflight, &session.CandidateAttempt{
		Stage: session.CandidateStagePreflight, Plan: candidatePlan, PreparedAt: preparedAt,
		SpawnedAt: &spawnedAt, Preflight: &preflight,
	})
}

// casCreating 用 revision CAS 推进 creating state。
func (h *harness) casCreating(
	sessionLock *lock.Handle,
	current *session.CreatingState,
	stage session.CandidateStage,
	candidate *session.CandidateAttempt,
) *session.CreatingState {
	h.t.Helper()
	next := &session.CreatingState{
		Meta:              h.nextMeta(current.Meta),
		Status:            session.StatusCreating,
		Stage:             session.CreationStage(stage),
		Operation:         current.Operation,
		Candidate:         candidate,
		RetiredCandidates: current.RetiredCandidates,
		FailureAudit:      current.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, current.Revision, next); err != nil {
		h.t.Fatalf("CompareAndSwapState(%s): %v", stage, err)
	}
	return next
}

// activateName 把 name 记录推进到 active。
func (h *harness) activateName(name, sessionID, operationID string) {
	h.t.Helper()
	nameLock, err := h.locks.Acquire(storage.SessionNameLockResource(name),
		lock.OperationSessionNameReconcile, operationID)
	if err != nil {
		h.t.Fatalf("acquire name lock: %v", err)
	}
	defer func() { _ = h.locks.Release(nameLock) }()
	record, err := h.repo.ReadNameRecord(name)
	if err != nil || record == nil {
		h.t.Fatalf("ReadNameRecord: %v", err)
	}
	if record.SessionID != sessionID {
		h.t.Fatalf("name record points to %s, want %s", record.SessionID, sessionID)
	}
	if err := h.repo.UpdateNameRecord(nameLock, record.Activated(h.clock)); err != nil {
		h.t.Fatalf("UpdateNameRecord: %v", err)
	}
}

// seedStopped 写入一个合法 stopped state。
func (h *harness) seedStopped(name string) *session.StoppedState {
	h.t.Helper()
	running := h.seedRunning(name)
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(running.ID), lock.OperationSessionStop,
		"60000000-0000-4000-8000-000000000456")
	if err != nil {
		h.t.Fatalf("acquire session lock: %v", err)
	}
	defer func() { _ = h.locks.Release(sessionLock) }()
	stopping := &session.StoppingState{
		Meta:    h.nextMeta(running.Meta),
		Status:  session.StatusStopping,
		Storage: running.Storage,
		Operation: session.StopOperation{
			Kind: "stop", OperationID: "60000000-0000-4000-8000-000000000456",
			Stage: session.StopProofVerified, TargetRun: running.CurrentRun,
			Checkpoints: []session.StoppingStage{session.StopProofVerified},
		},
		Residuals: []session.Residual{}, FailureAudit: running.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, running.Revision, stopping); err != nil {
		h.t.Fatalf("CompareAndSwapState(stopping): %v", err)
	}
	stopped := &session.StoppedState{
		Meta:    h.nextMeta(stopping.Meta),
		Status:  session.StatusStopped,
		Storage: stopping.Storage,
		LastRun: session.LastRun{
			IncarnationID: running.CurrentRun.IncarnationID, Storage: running.CurrentRun.Storage.LogicalStorage,
			WhistleVersion: running.CurrentRun.WhistleVersion, BindHost: running.CurrentRun.Proxy.BindHost,
			Port: running.CurrentRun.Proxy.Port, LanURLs: running.CurrentRun.Proxy.LanURLs,
			StartedAt: running.CurrentRun.StartedAt, StoppedAt: h.now(),
		},
		Resources:    session.StoppedResourcesFromRun(running.CurrentRun),
		FailureAudit: running.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, stopping.Revision, stopped); err != nil {
		h.t.Fatalf("CompareAndSwapState(stopped): %v", err)
	}
	return stopped
}

// seedNeedsRecovery 把 creating state 推进到 needs-recovery/origin=new。
func (h *harness) seedNeedsRecovery(name string) *session.RecoveringNewState {
	h.t.Helper()
	creating := h.seedCreating(name)
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(creating.ID),
		lock.OperationSessionNew, creating.Operation.OperationID)
	if err != nil {
		h.t.Fatalf("acquire session lock: %v", err)
	}
	defer func() { _ = h.locks.Release(sessionLock) }()
	recovering := &session.RecoveringNewState{
		Meta:              h.nextMeta(creating.Meta),
		Status:            session.StatusNeedsRecovery,
		Origin:            session.RecoveryOriginNew,
		Operation:         creating.Operation,
		Stage:             session.StageReserved,
		Candidate:         nil,
		RetiredCandidates: []session.RetiredCandidate{},
		PriorError: session.PriorError{
			Category: string(protocol.CategoryOperational), Code: "SESSION_ROLLBACK_INCOMPLETE",
			Message: "cleanup incomplete", Details: map[string]any{},
		},
		Residuals:    []session.Residual{},
		FailureAudit: []session.FailureAuditEntry{},
	}
	if err := h.repo.CompareAndSwapState(sessionLock, creating.Revision, recovering); err != nil {
		h.t.Fatalf("CompareAndSwapState(recovering): %v", err)
	}
	return recovering
}

// nextMeta 推进 revision 与 updatedAt。
func (h *harness) nextMeta(previous session.Meta) session.Meta {
	next := previous
	next.Revision = previous.Revision + 1
	next.UpdatedAt = h.now()
	if next.UpdatedAt < previous.UpdatedAt {
		next.UpdatedAt = previous.UpdatedAt
	}
	return next
}

// state 读取 durable state。
func (h *harness) state(sessionID string) session.State {
	h.t.Helper()
	state, err := h.repo.ReadState(sessionID)
	if err != nil {
		h.t.Fatalf("ReadState: %v", err)
	}
	return state
}

// binding 读取 forward binding。
func (h *harness) binding(canonical workspace.Canonical) *workspace.Binding {
	h.t.Helper()
	binding, err := h.bindings.Read(canonical)
	if err != nil {
		h.t.Fatalf("Bindings.Read: %v", err)
	}
	return binding
}

// attach 执行一次 attach。
func (h *harness) attach(selector string) (Outcome, error) {
	return h.useCase.Attach(SelectorInput{Session: selector})
}

// detach 执行一次 detach。
func (h *harness) detach() (Outcome, error) { return h.useCase.Detach() }

// requireCode 断言错误码。
func (h *harness) requireCode(err error, code string) *protocol.Error {
	h.t.Helper()
	if err == nil {
		h.t.Fatalf("expected error %s, got nil", code)
	}
	pe := protocol.FromError(err)
	if pe.Code != code {
		h.t.Fatalf("code = %s (%v), want %s", pe.Code, err, code)
	}
	return pe
}

// requireWarning 断言 outcome 含有指定 warning。
func (h *harness) requireWarning(outcome Outcome, code string) protocol.Warning {
	h.t.Helper()
	for _, item := range outcome.Warnings {
		if item.Code == code {
			return item
		}
	}
	h.t.Fatalf("missing warning %s in %+v", code, outcome.Warnings)
	return protocol.Warning{}
}

// publication 是一次手工发布的 pending 事务现场。
type publication struct {
	journal  workspace.Journal
	odd      workspace.Epoch
	final    session.State
	previous session.State
}

// publishJournal 手工发布 odd epoch + journal（模拟事务在写 final state 之前崩溃）。
func (h *harness) publishJournal(mutation mutation, operationID string) publication {
	h.t.Helper()
	observation, err := h.registry.Observe()
	if err != nil {
		h.t.Fatalf("Observe: %v", err)
	}
	base := observation.StableValue()
	oddValue, err := workspace.AddEpoch(base, 1)
	if err != nil {
		h.t.Fatalf("AddEpoch: %v", err)
	}
	odd := workspace.MutatingEpoch(oddValue, operationID)
	if err := h.registry.WriteEpoch(odd, observation.Epoch == nil); err != nil {
		h.t.Fatalf("WriteEpoch: %v", err)
	}
	if err := h.registry.CreateJournal(mutation.journal); err != nil {
		h.t.Fatalf("CreateJournal: %v", err)
	}
	return publication{journal: mutation.journal, odd: odd, final: mutation.finalState}
}

// expireScanDeadline 让 bounded scan 的 2 秒预算在扫描过程中立即耗尽。
func (h *harness) expireScanDeadline() { h.clock.setStep(time.Second) }
