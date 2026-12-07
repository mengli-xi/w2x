package create

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"w2x/internal/config/materialize"
	"w2x/internal/config/store"
	"w2x/internal/process"
	"w2x/internal/profile"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/attach"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/install"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// stepClock 是每次读取都前进 1 微秒的测试时钟。
//
// 微秒级前进不会让 30 秒（或测试里的毫秒级）deadline 提前到达，但能让 canonical 毫秒时间戳
// 保持单调，schema 的 updatedAt 不回退约束因此总能满足。
type stepClock struct {
	mu   sync.Mutex
	next time.Time
}

// Now 返回下一个时间点。
func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next = c.next.Add(time.Microsecond)
	return c.next
}

// advance 推进测试时钟，用来构造“启动 deadline 已到”的时序而不真实等待。
func (c *stepClock) advance(duration time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next = c.next.Add(duration)
}

// fakeLocks 是内存 mutation 锁端口。
type fakeLocks struct {
	mu          sync.Mutex
	held        map[string]*lock.Handle
	acquireErr  map[string]error
	releaseFail map[string]bool
	assertErr   error
	acquires    []string
	releases    []string
	tokens      int
	// failSessionRelease 让所有 session 锁释放失败（模拟运行后清理不确定）。
	failSessionRelease bool
	// failSessionAcquire 让所有 session 锁获取失败（模拟另一 mutation 持锁）。
	failSessionAcquire bool
	// acquireFailAt 指定某个 key 的第 N 次（1 起）获取必须失败。
	acquireFailAt map[string]int
	// acquireCount 记录每个 key 的获取次数。
	acquireCount map[string]int
	// releaseFailAt 指定某个 key 的第 N 次（1 起）释放必须失败。
	releaseFailAt map[string]int
	// releaseCount 记录每个 key 的释放次数。
	releaseCount map[string]int
}

// newFakeLocks 构造空锁集合。
func newFakeLocks() *fakeLocks {
	return &fakeLocks{
		held:          map[string]*lock.Handle{},
		acquireErr:    map[string]error{},
		releaseFail:   map[string]bool{},
		acquireFailAt: map[string]int{},
		acquireCount:  map[string]int{},
		releaseFailAt: map[string]int{},
		releaseCount:  map[string]int{},
	}
}

// resourceKey 生成稳定的内存键。
func resourceKey(resource storage.LockResource) string {
	return string(resource.Kind) + "|" + resource.SessionID + resource.Name
}

// Acquire 模拟非阻塞获取。
func (f *fakeLocks) Acquire(resource storage.LockResource, operation lock.Operation, operationID string) (*lock.Handle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := resourceKey(resource)
	f.acquires = append(f.acquires, key)
	f.acquireCount[key]++
	if err, configured := f.acquireErr[key]; configured {
		return nil, err
	}
	if f.failSessionAcquire && resource.Kind == storage.LockResourceSession {
		return nil, protocol.NewError(protocol.CategoryOperational, lock.CodeLocked,
			"Session resource is locked by another mutation", protocol.Object{"resourceKind": string(resource.Kind)})
	}
	if ordinal, configured := f.acquireFailAt[key]; configured && f.acquireCount[key] == ordinal {
		return nil, protocol.NewError(protocol.CategoryOperational, lock.CodeLocked,
			"Session resource is locked by another mutation", protocol.Object{"resourceKind": string(resource.Kind)})
	}
	if _, busy := f.held[key]; busy {
		return nil, protocol.NewError(protocol.CategoryOperational, lock.CodeLocked,
			"Session resource is locked by another mutation", protocol.Object{"resourceKind": string(resource.Kind)})
	}
	f.tokens++
	handle := &lock.Handle{
		Resource:    resource,
		Operation:   operation,
		OperationID: operationID,
		OwnerToken:  fmt.Sprintf("60000000-0000-4000-8000-%012d", f.tokens),
	}
	f.held[key] = handle
	return handle, nil
}

// AssertOwned 模拟 effect 边界的锁复核。
func (f *fakeLocks) AssertOwned(handle *lock.Handle) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.assertErr != nil {
		return f.assertErr
	}
	stored, ok := f.held[resourceKey(handle.Resource)]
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
	key := resourceKey(handle.Resource)
	f.releases = append(f.releases, key)
	f.releaseCount[key]++
	if f.releaseFail[key] || (f.failSessionRelease && handle.Resource.Kind == storage.LockResourceSession) ||
		(f.releaseFailAt[key] != 0 && f.releaseCount[key] == f.releaseFailAt[key]) {
		return lock.ReleaseResult{Released: false, Reason: lock.ReleaseIOFailed}
	}
	delete(f.held, key)
	return lock.ReleaseResult{Released: true}
}

// fakeIdentity 是可控的进程身份端口。
type fakeIdentity struct {
	mu      sync.Mutex
	missing map[int]bool
	unknown map[int]bool
	// script 为每个 PID 预设观察序列（下标从 1 起按观察次数取）；用尽后回落到 missing/unknown/live。
	script map[int][]process.Observation
	// observed 记录每个 PID 的观察次数（含回滚路径的观察）。
	observed map[int]int
	// onObserve 在返回观察之前调用，参数是本次是该 PID 的第几次观察。
	onObserve func(pid int, count int)
}

// newFakeIdentity 构造默认对所有 PID 返回 live 的身份端口。
func newFakeIdentity() *fakeIdentity {
	return &fakeIdentity{
		missing:  map[int]bool{},
		unknown:  map[int]bool{},
		script:   map[int][]process.Observation{},
		observed: map[int]int{},
	}
}

// scriptFor 为某个 PID 预设前 N 次观察结果；用尽后按 missing/unknown/live 配置回答。
func (f *fakeIdentity) scriptFor(pid int, observations ...process.Observation) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.script[pid] = observations
}

// count 返回某个 PID 已被观察的次数。
func (f *fakeIdentity) count(pid int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.observed[pid]
}

// Observe 按规定返回 live/missing/unknown。
func (f *fakeIdentity) Observe(pid int) process.Observation {
	f.mu.Lock()
	f.observed[pid]++
	count := f.observed[pid]
	var scripted process.Observation
	scriptedOK := false
	if list := f.script[pid]; count <= len(list) {
		scripted, scriptedOK = list[count-1], true
	}
	hook := f.onObserve
	unknown := f.unknown[pid]
	missing := f.missing[pid]
	f.mu.Unlock()
	if hook != nil {
		hook(pid, count)
	}
	if scriptedOK {
		return scripted
	}
	if unknown {
		return process.Unknown(process.ReasonPermissionDenied)
	}
	if missing {
		return process.Missing()
	}
	return process.Live(fmt.Sprintf("linux-proc-v1:0b6a2f7e-1d7e-4b1c-8d1e-2f3a4b5c6d7e:%d", pid), process.PrecisionTick)
}

// Compare 精确比较 token；测试只关心 same/missing。
func (f *fakeIdentity) Compare(expected string, observation process.Observation) process.Comparison {
	switch observation.Status {
	case process.StatusMissing:
		return process.Comparison{Status: process.ComparisonMissing}
	case process.StatusLive:
		if observation.ProcessStartID == expected {
			return process.Comparison{Status: process.ComparisonSame}
		}
		return process.Comparison{Status: process.ComparisonReused}
	default:
		return process.Comparison{Status: process.ComparisonUnknown, Reason: observation.Reason}
	}
}

// fakeProcessConfig 是 fake Whistle 的行为脚本。
type fakeProcessConfig struct {
	// writeConfigErr 让 WriteConfig 失败。
	writeConfigErr error
	// artifactsAbsentErr 让 spawn 前的 absent 检查失败。
	artifactsAbsentErr error
	// startResult / startErr 控制 Start 的返回值；零值表示“启动成功”。
	startResult proc.ProcessResult
	startErr    error
	// startHook 在默认 artifact 写入之后调用，可用于注入阻塞或额外副作用。
	startHook func(ctx context.Context, p plan.Plan) error
	// ownership 覆盖 AwaitPortOwnership；idx 从 1 开始计 candidate。
	ownership func(ctx context.Context, idx int, p plan.Plan) (proc.OwnershipProbe, *proc.HandshakeFailure)
	// preflight 覆盖 Preflight。
	preflight func(idx int, p plan.Plan, owned proc.OwnershipProbe) (proc.HandshakeObservation, *proc.HandshakeFailure)
	// metadata 覆盖 Starting metadata 的读取（默认读真实文件）。
	metadata func(p plan.Plan) (plan.StartingMetadata, bool, error)
	// stop 覆盖 Stop（默认删除 owned artifacts 并报告完整）。
	stop func(ctx context.Context, p plan.Plan) (proc.StopResult, error)
	// skipSpawnArtifacts 让 Start 不写 metadata/storage（模拟启动完全失败）。
	skipSpawnArtifacts bool
}

// fakeProcess 用真实文件系统模拟 owned artifacts，但从不启动真实进程。
type fakeProcess struct {
	mu      sync.Mutex
	cfg     fakeProcessConfig
	calls   []string
	spawns  []plan.Plan
	started int
	stopped int
	owned   int
}

// newFakeProcess 构造默认成功的 fake。
func newFakeProcess() *fakeProcess { return &fakeProcess{} }

// setConfig 原子替换行为脚本。
func (f *fakeProcess) setConfig(cfg fakeProcessConfig) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cfg = cfg
}

// record 记录一次调用。
func (f *fakeProcess) record(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name)
}

// EnsureRuntimeDirs 创建 runtime 目录。
func (f *fakeProcess) EnsureRuntimeDirs(p plan.Plan) error {
	f.record("ensure-runtime-dirs")
	return proc.EnsureRuntimeDirs(p)
}

// CheckCandidateArtifactsAbsent 执行真实检查，或按脚本失败。
func (f *fakeProcess) CheckCandidateArtifactsAbsent(p plan.Plan) error {
	f.record("check-artifacts")
	f.mu.Lock()
	cfg := f.cfg
	f.mu.Unlock()
	if cfg.artifactsAbsentErr != nil {
		return cfg.artifactsAbsentErr
	}
	return nil
}

// WriteConfig 按脚本失败，否则真实写入 generated config。
func (f *fakeProcess) WriteConfig(p plan.Plan) error {
	f.record("write-config")
	f.mu.Lock()
	cfg := f.cfg
	f.mu.Unlock()
	if cfg.writeConfigErr != nil {
		return cfg.writeConfigErr
	}
	if err := os.MkdirAll(filepath.Dir(p.ConfigPath), 0o700); err != nil {
		return err
	}
	content, err := p.ConfigJSON()
	if err != nil {
		return err
	}
	return os.WriteFile(p.ConfigPath, content, 0o600)
}

// ReadStartingMetadata 默认读取真实 canonical metadata。
func (f *fakeProcess) ReadStartingMetadata(p plan.Plan) (plan.StartingMetadata, bool, error) {
	f.record("read-metadata")
	f.mu.Lock()
	hook := f.cfg.metadata
	f.mu.Unlock()
	if hook != nil {
		return hook(p)
	}
	return proc.ReadStartingMetadata(p)
}

// LegacyMetadataPresent 判断 legacy fallback。
func (f *fakeProcess) LegacyMetadataPresent(p plan.Plan) (bool, error) {
	f.record("legacy-metadata")
	return proc.LegacyMetadataPresent(p)
}

// Start 写入 metadata/storage 以模拟 starting，再按脚本返回结果。
func (f *fakeProcess) Start(ctx context.Context, p plan.Plan) (proc.ProcessResult, error) {
	f.record("start")
	f.mu.Lock()
	cfg := f.cfg
	f.started++
	f.spawns = append(f.spawns, p)
	f.mu.Unlock()
	if !cfg.skipSpawnArtifacts {
		if err := writeFakeMetadata(p); err != nil {
			return proc.ProcessResult{}, err
		}
		if err := os.MkdirAll(p.StorageDir, 0o700); err != nil {
			return proc.ProcessResult{}, err
		}
	}
	if cfg.startHook != nil {
		if err := cfg.startHook(ctx, p); err != nil {
			return proc.ProcessResult{}, err
		}
	}
	return cfg.startResult, cfg.startErr
}

// AwaitPortOwnership 默认返回匹配当前计划的证据。
func (f *fakeProcess) AwaitPortOwnership(
	ctx context.Context,
	p plan.Plan,
	_ *control.Client,
) (proc.OwnershipProbe, *proc.HandshakeFailure) {
	f.record("ownership")
	f.mu.Lock()
	f.owned++
	idx := f.owned
	hook := f.cfg.ownership
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, idx, p)
	}
	return defaultOwnership(p), nil
}

// Preflight 默认返回全部 capability 满足的观察。
func (f *fakeProcess) Preflight(
	_ context.Context,
	p plan.Plan,
	_ *control.Client,
	owned proc.OwnershipProbe,
) (proc.HandshakeObservation, *proc.HandshakeFailure) {
	f.record("preflight")
	f.mu.Lock()
	hook := f.cfg.preflight
	idx := f.owned
	f.mu.Unlock()
	if hook != nil {
		return hook(idx, p, owned)
	}
	return defaultObservation(p, owned), nil
}

// Stop 默认删除 owned artifacts 并报告完整清理。
func (f *fakeProcess) Stop(ctx context.Context, p plan.Plan, _ *control.Client) (proc.StopResult, error) {
	f.record("stop")
	f.mu.Lock()
	f.stopped++
	hook := f.cfg.stop
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, p)
	}
	return defaultStop(p), nil
}

// defaultOwnership 生成与计划匹配的 server-info/status 证据。
func defaultOwnership(p plan.Plan) proc.OwnershipProbe {
	return proc.OwnershipProbe{
		Server: control.ServerInfo{PID: 4242, Port: p.Port, Version: "2.10.9", BindHost: plan.BindHost},
		Status: control.Status{Version: "2.10.9", Storage: p.EncodedStorage},
	}
}

// defaultObservation 生成 capability 全部满足的 preflight 观察。
func defaultObservation(p plan.Plan, owned proc.OwnershipProbe) proc.HandshakeObservation {
	return proc.HandshakeObservation{
		Server: owned.Server,
		Status: owned.Status,
		Capabilities: control.Capabilities{
			InterceptHttpsConnects: true,
			AllowMultipleChoice:    true,
			DisabledPlugins:        map[string]bool{},
			Plugins:                []control.PluginEntry{},
		},
		ManagedLists: control.ManagedLists{
			Order:               []string{control.DefaultListName, control.ManagedSessionListName},
			Bodies:              map[string]string{control.ManagedSessionListName: control.HTTPSInterceptBaseline},
			Selected:            map[string]bool{control.ManagedSessionListName: true},
			AllowMultipleChoice: true,
		},
	}
}

// defaultStop 删除 owned artifacts 与 storage 并报告完整。
func defaultStop(p plan.Plan) proc.StopResult {
	result := proc.StopResult{Complete: true, Proven: true, MainPID: 4242}
	for _, path := range []string{p.ConfigPath, p.MetadataFile, p.ErrorFile} {
		removal := proc.RemoveOwnedFile(path)
		if removal.Status == proc.RemovalRemoved {
			result.Removed = append(result.Removed, filepath.Base(path))
		}
	}
	if err := storage.RemoveOwnedDirectory(p.StorageDir); err == nil {
		result.Removed = append(result.Removed, "storage")
	}
	return result
}

// writeFakeMetadata 按 starting 8.0.3 的 canonical 形状写 metadata。
func writeFakeMetadata(p plan.Plan) error {
	if err := os.MkdirAll(filepath.Dir(p.MetadataFile), 0o700); err != nil {
		return err
	}
	payload := fmt.Sprintf(`{"main":%q,"options":{"storage":%q},"_pid":4242,"pid":4242}`,
		p.ExpectedMain, p.Storage)
	return os.WriteFile(p.MetadataFile, []byte(payload), 0o600)
}

// harness 是一套完全注入的创建环境：临时 HOME/WHISTLE_PATH、内存锁、fake 进程与假时钟。
// fakeRules 是 create 流程使用的 materialize.Port fake：不访问 Whistle managed list。
//
// 单测只验证编排（初始 HEAD 先于 spawn、bootstrap 先于 running、失败走回滚），真实正文物化由
// internal/config/materialize 的测试覆盖。
type fakeRules struct {
	mu           sync.Mutex
	calls        []string
	ensureErr    error
	bootstrapErr error
	bootstrap    int
}

// EnsureSessionInitialized 记录一次初始 canonical 发布。
func (f *fakeRules) EnsureSessionInitialized(
	_ context.Context, sessionID, operationID, createdAt string, _ *lock.Handle, _ ...store.InitialContent,
) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "ensure:"+sessionID)
	return f.ensureErr
}

// Bootstrap 记录一次 bootstrap。
func (f *fakeRules) Bootstrap(_ context.Context, input materialize.Input) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "bootstrap:"+input.SessionID)
	f.bootstrap++
	return f.bootstrapErr
}

// ReconcileStart 在 create 流程不被调用。
func (f *fakeRules) ReconcileStart(context.Context, materialize.Input) error { return nil }

// Rebuild 在 create 流程不被调用。
func (f *fakeRules) Rebuild(context.Context, materialize.Input) (materialize.RebuildResult, error) {
	return materialize.RebuildResult{}, nil
}

// callLog 返回已记录调用。
func (f *fakeRules) callLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

type harness struct {
	t        *testing.T
	home     string
	workdir  string
	paths    storage.Paths
	repo     *session.Repository
	locks    *fakeLocks
	process  *fakeProcess
	identity *fakeIdentity
	clock    *stepClock
	bindings *workspace.Repository
	registry *workspace.Registry
	archive  *attach.Service
	rules    *fakeRules
	deps     Deps
	useCase  *UseCase

	mu           sync.Mutex
	uuidCounter  int
	portIndex    int
	ports        []int
	portAvail    map[int]bool
	installation install.Installation
}

// newHarness 构造测试环境；ports 是自动端口分配序列。
func newHarness(t *testing.T, ports ...int) *harness {
	t.Helper()
	// starting 的 canonical metadata 文件名是 expectedMain 的 encodeURIComponent 结果，长度随
	// HOME 路径增长；用短临时目录避免普通用例触发文件名上限，长 HOME 由专门用例覆盖。
	return newHarnessAt(t, shortTempDir(t), ports...)
}

// shortTempDir 返回 /tmp 下的短路径临时目录。
func shortTempDir(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("/tmp", "w2x-create-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return directory
}

// newHarnessAt 用指定 HOME 构造测试环境；HOME 的长度由调用方决定，生命周期也由调用方管理。
func newHarnessAt(t *testing.T, home string, ports ...int) *harness {
	t.Helper()
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	locks := newFakeLocks()
	repo, err := session.NewRepository(session.RepositoryOptions{Paths: paths, Locks: locks})
	if err != nil {
		t.Fatalf("session.NewRepository: %v", err)
	}
	h := &harness{
		t:         t,
		home:      home,
		workdir:   filepath.Join(home, "workspace"),
		paths:     paths,
		repo:      repo,
		locks:     locks,
		process:   newFakeProcess(),
		identity:  newFakeIdentity(),
		clock:     &stepClock{next: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)},
		ports:     ports,
		portAvail: map[int]bool{},
	}
	if len(h.ports) == 0 {
		h.ports = []int{18080, 18081, 18082}
	}
	if err := os.MkdirAll(h.workdir, 0o700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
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
	bindings, err := workspace.NewRepository(paths)
	if err != nil {
		t.Fatalf("workspace.NewRepository: %v", err)
	}
	registry, err := workspace.NewRegistry(paths)
	if err != nil {
		t.Fatalf("workspace.NewRegistry: %v", err)
	}
	h.bindings = bindings
	h.registry = registry
	// 测试的 workspace 是临时目录 h.workdir；identity 只模拟 OS cwd + realpath，不读真实 PWD。
	workdir := h.workdir
	identityFn := workspace.OSIdentity{
		Cwd: func() (string, error) { return workdir, nil },
	}
	archive, err := attach.NewService(attach.Deps{
		Paths: paths, Repository: repo, Locks: locks, Bindings: bindings, Registry: registry,
		Identity: identityFn, Clock: h.clock, NewUUID: h.newUUID,
	})
	if err != nil {
		t.Fatalf("attach.NewService: %v", err)
	}
	h.archive = archive
	h.rules = &fakeRules{}
	h.deps = Deps{
		Profiles: func(ctx context.Context, selectors []string, noDefault bool) (*session.ProfileSelection, store.InitialContent, error) {
			if len(selectors) == 0 && noDefault {
				return readProfiles(nil, selectors, noDefault)
			}
			files, err := profile.New(ctx, home, h.workdir)
			if err != nil {
				return nil, store.InitialContent{}, err
			}
			return readProfiles(files, selectors, noDefault)
		},
		IdentityWait: func(context.Context, time.Duration) bool { return true },
		Paths:        paths,
		Repository:   repo,
		Locks:        locks,
		Process:      h.process,
		Identity:     h.identity,
		Clock:        h.clock,
		Installation: func(context.Context) (install.Installation, error) {
			return h.installation, nil
		},
		AllocatePort:    h.allocatePort,
		IsPortAvailable: h.isPortAvailable,
		ControlClient:   control.New,
		Environment:     func() []string { return []string{"PATH=/usr/bin:/bin"} },
		LanURLs: func(port int) []string {
			return []string{"http://192.0.2.10:" + strconv.Itoa(port)}
		},
		NewUUID:           h.newUUID,
		NewCandidateID:    h.newCandidateID,
		NewStorageSuffix:  h.newStorageSuffix,
		NewIdentityNonce:  h.newIdentityNonce,
		NewPluginSentinel: h.newPluginSentinel,
		Attachments:       h.archive,
		Rules:             h.rules,
		Limits: Limits{
			StartDeadline:        5 * time.Second,
			RollbackDeadline:     2 * time.Second,
			MetadataPollInterval: time.Millisecond,
		},
	}
	useCase, err := New(h.deps)
	if err != nil {
		t.Fatalf("create.New: %v", err)
	}
	h.useCase = useCase
	return h
}

// newUUID 生成确定性的 UUID v4。
func (h *harness) newUUID() (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.uuidCounter++
	return fmt.Sprintf("70000000-0000-4000-8000-%012d", h.uuidCounter), nil
}

// newCandidateID 生成确定性的 candidate 标识。
func (h *harness) newCandidateID() (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return fmt.Sprintf("cand-%04d", h.uuidCounter+1), nil
}

// newStorageSuffix 生成确定性的 32 位 hex。
func (h *harness) newStorageSuffix() (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.uuidCounter++
	return fmt.Sprintf("%032x", h.uuidCounter), nil
}

// newIdentityNonce 生成确定性的 43 字符 base64url nonce。
func (h *harness) newIdentityNonce() (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.uuidCounter++
	return fmt.Sprintf("%043d", h.uuidCounter), nil
}

// newPluginSentinel 生成确定性的 sentinel。
func (h *harness) newPluginSentinel() (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.uuidCounter++
	return fmt.Sprintf("w2xsentinel-%06d", h.uuidCounter), nil
}

// allocatePort 依次返回预设端口。
func (h *harness) allocatePort() (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.portIndex >= len(h.ports) {
		return 0, fmt.Errorf("no more fake ports")
	}
	port := h.ports[h.portIndex]
	h.portIndex++
	return port, nil
}

// isPortAvailable 按测试配置回答显式端口探测。
func (h *harness) isPortAvailable(port int) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if available, configured := h.portAvail[port]; configured {
		return available, nil
	}
	return true, nil
}

// now 返回测试时钟的 canonical 时间串。
func (h *harness) now() string { return session.FormatTimestamp(h.clock.Now()) }

// run 执行一次 session new。
func (h *harness) run(input Input) (Result, error) {
	return h.useCase.Run(context.Background(), input)
}

// requireCode 断言错误码并返回错误对象。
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

// requireNoState 断言 namespace 里没有任何 session state 或 name 记录。
func (h *harness) requireNoState() {
	h.t.Helper()
	if _, err := os.Lstat(h.paths.Root()); err != nil {
		if os.IsNotExist(err) {
			return
		}
		h.t.Fatalf("lstat root: %v", err)
	}
	entries, err := os.ReadDir(h.paths.Root())
	if err != nil {
		h.t.Fatalf("read root: %v", err)
	}
	for _, entry := range entries {
		switch entry.Name() {
		case "sessions", "names":
			children, readErr := os.ReadDir(filepath.Join(h.paths.Root(), entry.Name()))
			if readErr != nil {
				h.t.Fatalf("read %s: %v", entry.Name(), readErr)
			}
			if len(children) != 0 {
				h.t.Fatalf("%s is not empty: %v", entry.Name(), children)
			}
		}
	}
}

// runningStates 返回当前全部 running state。
func (h *harness) runningStates() []*session.RunningState {
	h.t.Helper()
	items, err := h.repo.ListStates()
	if err != nil {
		h.t.Fatalf("ListStates: %v", err)
	}
	var out []*session.RunningState
	for _, item := range items {
		if running, ok := item.State.(*session.RunningState); ok {
			out = append(out, running)
		}
	}
	return out
}

// onlyState 返回唯一的 durable state。
func (h *harness) onlyState() session.State {
	h.t.Helper()
	items, err := h.repo.ListStates()
	if err != nil {
		h.t.Fatalf("ListStates: %v", err)
	}
	if len(items) != 1 || items[0].State == nil {
		h.t.Fatalf("expected exactly one readable state, got %d (%v)", len(items), items)
	}
	return items[0].State
}
