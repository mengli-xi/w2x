package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"w2x/internal/config/materialize"
	"w2x/internal/config/store"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/install"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

const (
	// seedSuffix 是 seed 计划使用的 32 位 storage suffix。
	seedSuffix = "0123456789abcdef0123456789abcdef"
	// seedNonce 是 seed 计划使用的 43 字符 identity nonce。
	seedNonce = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	// seedBootID 是 fake birth token 的 boot id。
	seedBootID = "11111111-1111-1111-1111-111111111111"
	// seedPID 是 seed 计划里的 API PID。
	seedPID = 4242
	// seedPort 是 seed 运行身份使用的端口。
	seedPort = 18099
)

// stepClock 是每次读取都前进 1 微秒的测试时钟。
//
// 微秒级前进不会让毫秒级预算提前到期，但能让 canonical 毫秒时间戳保持单调，schema 的
// updatedAt/stoppedAt 不回退约束因此总能满足。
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

// fakeLocks 是内存 mutation 锁端口。
type fakeLocks struct {
	mu    sync.Mutex
	held  map[string]*lock.Handle
	count int
	// acquireErr 让指定资源的下一次获取失败。
	acquireErr map[string]error
	// releaseFail 让指定资源的释放失败。
	releaseFail map[string]bool
}

// newFakeLocks 构造空锁集合。
func newFakeLocks() *fakeLocks {
	return &fakeLocks{held: map[string]*lock.Handle{}, acquireErr: map[string]error{}, releaseFail: map[string]bool{}}
}

// key 生成稳定的内存键。
func lockKey(resource storage.LockResource) string {
	return string(resource.Kind) + "|" + resource.SessionID + resource.Name
}

// Acquire 模拟非阻塞获取。
func (f *fakeLocks) Acquire(resource storage.LockResource, operation lock.Operation, operationID string) (*lock.Handle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := lockKey(resource)
	if err, configured := f.acquireErr[key]; configured {
		return nil, err
	}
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

// AssertOwned 模拟 effect 边界的锁复核。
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
	key := lockKey(handle.Resource)
	if f.releaseFail[key] {
		return lock.ReleaseResult{Released: false, Reason: lock.ReleaseIOFailed}
	}
	delete(f.held, key)
	return lock.ReleaseResult{Released: true}
}

// fakeIdentity 是可控的进程身份端口。
type fakeIdentity struct {
	mu      sync.Mutex
	live    map[int]string
	unknown map[int]process.UnknownReason
}

// newFakeIdentity 构造空身份表。
func newFakeIdentity() *fakeIdentity {
	return &fakeIdentity{live: map[int]string{}, unknown: map[int]process.UnknownReason{}}
}

// setLive 设置一个 live PID 与 birth token。
func (f *fakeIdentity) setLive(pid, tick int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.live[pid] = tokenFor(tick)
	delete(f.unknown, pid)
}

// remove 标记 PID 已消失。
func (f *fakeIdentity) remove(pid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.live, pid)
	delete(f.unknown, pid)
}

// setUnknown 标记 PID 身份不可判定。
func (f *fakeIdentity) setUnknown(pid int, reason process.UnknownReason) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.live, pid)
	f.unknown[pid] = reason
}

// Observe 实现 process.Identity。
func (f *fakeIdentity) Observe(pid int) process.Observation {
	f.mu.Lock()
	defer f.mu.Unlock()
	if reason, ok := f.unknown[pid]; ok {
		return process.Unknown(reason)
	}
	if token, ok := f.live[pid]; ok {
		return process.Live(token, process.PrecisionTick)
	}
	return process.Missing()
}

// Compare 实现 process.Identity，语义与生产比较器一致。
func (f *fakeIdentity) Compare(expected string, observation process.Observation) process.Comparison {
	switch observation.Status {
	case process.StatusMissing:
		return process.Comparison{Status: process.ComparisonMissing}
	case process.StatusLive:
	default:
		return process.Comparison{Status: process.ComparisonUnknown, Reason: observation.Reason}
	}
	parsedExpected := process.ParseProcessStartID(expected)
	parsedCurrent := process.ParseProcessStartID(observation.ProcessStartID)
	if parsedExpected.Status != process.TokenKnown || parsedCurrent.Status != process.TokenKnown ||
		parsedExpected.Scheme != parsedCurrent.Scheme {
		return process.Comparison{Status: process.ComparisonUnknown, Reason: process.ReasonCrossOrUnknownScheme}
	}
	if parsedExpected.Token == parsedCurrent.Token {
		return process.Comparison{Status: process.ComparisonSame}
	}
	return process.Comparison{Status: process.ComparisonReused}
}

// tokenFor 生成合法 birth token。
func tokenFor(tick int) string {
	return fmt.Sprintf("linux-proc-v1:%s:%d", seedBootID, tick)
}

// controlState 是可编程的本地 control 服务端事实。
type controlState struct {
	mu sync.Mutex
	// identityValue 是 /values/value 返回值；present=false 时返回 null。
	identityValue string
	present       bool
	// capabilities 覆盖 get-data 的字段。
	capabilities map[string]any
}

// setIdentity 设置 identity Value。
func (s *controlState) setIdentity(value string, present bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identityValue = value
	s.present = present
}

// setCapabilities 覆盖 get-data 字段。
func (s *controlState) setCapabilities(overrides map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.capabilities = overrides
}

// handler 返回 control 服务的 handler。
func (s *controlState) handler() http.HandlerFunc {
	return func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		s.mu.Lock()
		identity := s.identityValue
		present := s.present
		overrides := map[string]any{}
		for key, value := range s.capabilities {
			overrides[key] = value
		}
		s.mu.Unlock()
		switch request.URL.Path {
		case "/cgi-bin/values/value":
			payload := map[string]any{"value": nil}
			if present {
				payload["value"] = identity
			}
			_ = json.NewEncoder(response).Encode(payload)
		case "/cgi-bin/get-data":
			payload := map[string]any{
				"ec":                     0,
				"server":                 map[string]any{"multiEnv": false},
				"disabledPlugins":        map[string]any{},
				"plugins":                map[string]any{},
				"interceptHttpsConnects": true,
				"allowMultipleChoice":    true,
				"disabledAllRules":       false,
				"disabledAllPlugins":     false,
			}
			for key, value := range overrides {
				payload[key] = value
			}
			_ = json.NewEncoder(response).Encode(payload)
		default:
			response.WriteHeader(http.StatusNotFound)
		}
	}
}

// processScript 是 fake Whistle 进程的可编程行为。
type processScript struct {
	startResult    proc.ProcessResult
	startErr       error
	metadata       func(p plan.Plan) (plan.StartingMetadata, bool, error)
	ownership      func(ctx context.Context, attempt int, p plan.Plan) (proc.OwnershipProbe, *proc.HandshakeFailure)
	preflight      func(attempt int, p plan.Plan, owned proc.OwnershipProbe) (proc.HandshakeObservation, *proc.HandshakeFailure)
	stop           func(ctx context.Context, p plan.Plan) (proc.StopResult, error)
	ownershipProve func(ctx context.Context, p plan.Plan) (proc.Ownership, *proc.ProofFailure)
	// skipArtifacts 让 Start 不写 metadata/storage（模拟 spawn 完全失败）。
	skipArtifacts bool
}

// fakeProcess 用真实文件系统模拟 owned artifacts，但从不启动真实进程。
type fakeProcess struct {
	mu         sync.Mutex
	script     processScript
	plans      []plan.Plan
	spawns     int
	stopCalls  []plan.Plan
	proofCalls int
	attempts   int
}

// setScript 原子替换行为脚本。
func (f *fakeProcess) setScript(script processScript) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.script = script
}

// EnsureRuntimeDirs 创建 runtime 目录。
func (f *fakeProcess) EnsureRuntimeDirs(p plan.Plan) error { return proc.EnsureRuntimeDirs(p) }

// CheckCandidateArtifactsAbsent 执行真实检查。
func (f *fakeProcess) CheckCandidateArtifactsAbsent(p plan.Plan) error {
	return proc.CheckCandidateArtifactsAbsent(p)
}

// WriteConfig 真实写入 generated config。
func (f *fakeProcess) WriteConfig(p plan.Plan) error {
	if err := os.MkdirAll(filepath.Dir(p.ConfigPath), 0o700); err != nil {
		return err
	}
	content, err := p.ConfigJSON()
	if err != nil {
		return err
	}
	return os.WriteFile(p.ConfigPath, content, 0o600)
}

// ReadStartingMetadata 读取真实 metadata 或按脚本返回。
func (f *fakeProcess) ReadStartingMetadata(p plan.Plan) (plan.StartingMetadata, bool, error) {
	f.mu.Lock()
	hook := f.script.metadata
	f.mu.Unlock()
	if hook != nil {
		return hook(p)
	}
	return proc.ReadStartingMetadata(p)
}

// LegacyMetadataPresent 报告 legacy fallback。
func (f *fakeProcess) LegacyMetadataPresent(p plan.Plan) (bool, error) {
	return proc.LegacyMetadataPresent(p)
}

// Start 写入 metadata/storage 模拟 starting，再返回脚本结果。
func (f *fakeProcess) Start(_ context.Context, p plan.Plan) (proc.ProcessResult, error) {
	f.mu.Lock()
	script := f.script
	f.spawns++
	f.plans = append(f.plans, p)
	f.mu.Unlock()
	if !script.skipArtifacts {
		if err := writeMetadata(p, seedPID); err != nil {
			return proc.ProcessResult{}, err
		}
		if err := os.MkdirAll(p.StorageDir, 0o700); err != nil {
			return proc.ProcessResult{}, err
		}
	}
	return script.startResult, script.startErr
}

// AwaitPortOwnership 默认返回与计划匹配的证据。
func (f *fakeProcess) AwaitPortOwnership(
	ctx context.Context,
	p plan.Plan,
	_ *control.Client,
) (proc.OwnershipProbe, *proc.HandshakeFailure) {
	f.mu.Lock()
	f.attempts++
	attempt := f.attempts
	hook := f.script.ownership
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, attempt, p)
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
	f.mu.Lock()
	hook := f.script.preflight
	attempt := f.attempts
	f.mu.Unlock()
	if hook != nil {
		return hook(attempt, p, owned)
	}
	return defaultObservation(p, owned), nil
}

// Stop 按脚本停止；默认删除 artifacts 并报告完整清理。
func (f *fakeProcess) Stop(ctx context.Context, p plan.Plan, _ *control.Client) (proc.StopResult, error) {
	f.mu.Lock()
	f.stopCalls = append(f.stopCalls, p)
	hook := f.script.stop
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, p)
	}
	return defaultStop(p), nil
}

// ProveOwnership 默认报告成功；脚本可注入失败。
func (f *fakeProcess) ProveOwnership(
	ctx context.Context,
	p plan.Plan,
	_ *control.Client,
) (proc.Ownership, *proc.ProofFailure) {
	f.mu.Lock()
	f.proofCalls++
	hook := f.script.ownershipProve
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, p)
	}
	return defaultOwnershipProof(p), nil
}

// defaultOwnership 生成与计划匹配的 server-info/status 证据。
func defaultOwnership(p plan.Plan) proc.OwnershipProbe {
	return proc.OwnershipProbe{
		Server: control.ServerInfo{PID: seedPID, Port: p.Port, Version: p.Installation.Version, BindHost: plan.BindHost},
		Status: control.Status{Version: p.Installation.Version, Storage: p.EncodedStorage},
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

// defaultStop 删除 owned artifacts 并报告完整清理。
func defaultStop(p plan.Plan) proc.StopResult {
	result := proc.StopResult{Complete: true, Proven: true, MainPID: seedPID}
	for _, path := range []string{p.ConfigPath, p.MetadataFile, p.ErrorFile} {
		removal := proc.RemoveOwnedFile(path)
		if removal.Status == proc.RemovalRemoved {
			result.Removed = append(result.Removed, filepath.Base(path))
		}
	}
	return result
}

// defaultOwnershipProof 生成成功证明。
func defaultOwnershipProof(p plan.Plan) proc.Ownership {
	return proc.Ownership{
		MainPID:     seedPID,
		MainStartID: tokenFor(seedPID),
		Server:      control.ServerInfo{PID: seedPID, Port: p.Port, Version: p.Installation.Version, BindHost: plan.BindHost},
		Status:      control.Status{Version: p.Installation.Version, Storage: p.EncodedStorage},
	}
}

// writeMetadata 写入 starting 8.0.3 canonical metadata。
func writeMetadata(p plan.Plan, pid int) error {
	if err := os.MkdirAll(filepath.Dir(p.MetadataFile), 0o700); err != nil {
		return err
	}
	payload := fmt.Sprintf(`{"main":%q,"options":{"storage":%q},"_pid":%d,"pid":%d}`,
		p.ExpectedMain, p.Storage, pid, pid)
	return os.WriteFile(p.MetadataFile, []byte(payload), 0o600)
}

// harness 是一套完全注入的 start/stop 环境。
// fakeRules 是 start 流程使用的 materialize.Port fake：不访问 Whistle managed list。
//
// 单测覆盖编排（收敛发生在 running 之前、失败走回滚、running 拒绝 --rebuild-rules、rebuild 走
// Rebuild 而不是 ReconcileStart）；真实正文与 drift 判定由 internal/config/materialize 的测试覆盖。
type fakeRules struct {
	mu           sync.Mutex
	calls        []string
	reconcileErr error
	rebuildErr   error
	rebuilds     int
}

// EnsureSessionInitialized 在 start 流程不被调用。
func (f *fakeRules) EnsureSessionInitialized(
	context.Context, string, string, string, *lock.Handle, ...store.InitialContent,
) error {
	return nil
}

// Bootstrap 在 start 流程不被调用。
func (f *fakeRules) Bootstrap(context.Context, materialize.Input) error { return nil }

// ReconcileStart 记录一次 known-pending 收敛。
func (f *fakeRules) ReconcileStart(_ context.Context, input materialize.Input) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "reconcile:"+input.SessionID)
	return f.reconcileErr
}

// Rebuild 记录一次显式 rebuild。
func (f *fakeRules) Rebuild(_ context.Context, input materialize.Input) (materialize.RebuildResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "rebuild:"+input.SessionID)
	f.rebuilds++
	if f.rebuildErr != nil {
		return materialize.RebuildResult{}, f.rebuildErr
	}
	return materialize.RebuildResult{Changed: true, CheckedCount: 2, RepairedCount: 1}, nil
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
	paths    storage.Paths
	repo     *session.Repository
	locks    *fakeLocks
	process  *fakeProcess
	identity *fakeIdentity
	clock    *stepClock
	control  *controlState
	client   *control.Client
	rules    *fakeRules
	deps     Deps
	useCase  *UseCase

	mu           sync.Mutex
	uuidCounter  int
	portIndex    int
	ports        []int
	portAvail    map[int]bool
	installation install.Installation
	env          []string
	// sessionEnv 模拟 W2X_SESSION；nil 表示未设置。
	sessionEnv *string
}

// newHarness 构造测试环境；ports 是自动端口分配序列。
func newHarness(t *testing.T, ports ...int) *harness {
	t.Helper()
	// starting 把 expectedMain 编码成 metadata 文件名，长度随 HOME 路径增长；用短临时目录避免
	// 文件名上限（与生产路径长度无关）。
	home, err := os.MkdirTemp("/tmp", "w2x-life-")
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
	h := &harness{
		t:         t,
		home:      home,
		paths:     paths,
		repo:      repo,
		locks:     locks,
		process:   &fakeProcess{},
		identity:  newFakeIdentity(),
		clock:     &stepClock{next: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)},
		control:   &controlState{},
		ports:     ports,
		portAvail: map[int]bool{},
		env:       []string{"PATH=/usr/bin:/bin"},
	}
	if len(h.ports) == 0 {
		h.ports = []int{18080, 18081, 18082}
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := httptest.NewUnstartedServer(h.control.handler())
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	client, err := control.New(listener.Addr().(*net.TCPAddr).Port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	h.client = client
	h.rules = &fakeRules{}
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
	h.deps = Deps{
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
		ControlClient:   func(int) (*control.Client, error) { return h.client, nil },
		IsPortAvailable: h.isPortAvailable,
		AllocatePort:    h.allocatePort,
		LanURLs: func(port int) []string {
			return []string{"http://192.0.2.10:" + strconv.Itoa(port)}
		},
		Environment:       func() []string { return h.env },
		NewCandidateID:    h.newCandidateID,
		NewIdentityNonce:  h.newIdentityNonce,
		NewPluginSentinel: h.newPluginSentinel,
		NewUUID:           h.newUUID,
		EnvLookup:         h.lookupEnv,
		Rules:             h.rules,
		Limits: Limits{
			StartDeadline:        5 * time.Second,
			RollbackDeadline:     2 * time.Second,
			StopDeadline:         2 * time.Second,
			MetadataPollInterval: time.Millisecond,
			ProbeTimeout:         time.Second,
			ProofDeadline:        2 * time.Second,
		},
	}
	useCase, err := New(h.deps)
	if err != nil {
		t.Fatalf("lifecycle.New: %v", err)
	}
	h.useCase = useCase
	return h
}

// lookupEnv 读取注入的 W2X_SESSION。
func (h *harness) lookupEnv(name string) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if name == session.EnvSession && h.sessionEnv != nil {
		return *h.sessionEnv, true
	}
	return "", false
}

// setSessionEnv 设置 W2X_SESSION。
func (h *harness) setSessionEnv(value string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sessionEnv = &value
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
	h.uuidCounter++
	return fmt.Sprintf("cand-%04d", h.uuidCounter), nil
}

// newIdentityNonce 生成确定性的 43 字符 nonce。
func (h *harness) newIdentityNonce() (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.uuidCounter++
	return fmt.Sprintf("%043d", h.uuidCounter), nil
}

// newPluginSentinel 生成确定性的 disabled sentinel。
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

// isPortAvailable 按测试配置回答端口探测。
func (h *harness) isPortAvailable(port int) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if available, configured := h.portAvail[port]; configured {
		return available, nil
	}
	return true, nil
}

// setPortAvailable 配置端口探测结果。
func (h *harness) setPortAvailable(port int, available bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.portAvail[port] = available
}

// now 返回 canonical 时间串。
func (h *harness) now() string { return session.FormatTimestamp(h.clock.Now()) }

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

// seedPlan 构造与 seed state 匹配的启动计划。
func (h *harness) seedPlan(sessionID string, port int) plan.Plan {
	h.t.Helper()
	built, err := plan.Build(plan.Options{
		Paths:            h.paths,
		Installation:     h.installation,
		SessionID:        sessionID,
		StorageSuffix:    seedSuffix,
		CandidateID:      "cand-seed",
		Port:             port,
		RequestCacheSize: 3000,
		IdentityNonce:    seedNonce,
		Plugins:          plan.PluginInput{AllowGlobal: true},
		SourceEnv:        h.env,
	})
	if err != nil {
		h.t.Fatalf("plan.Build: %v", err)
	}
	return built
}

// seedCreating 写入 reserved name 记录与初始 creating state。
func (h *harness) seedCreating(name string) *session.CreatingState {
	h.t.Helper()
	sessionID, err := h.newUUID()
	if err != nil {
		h.t.Fatalf("newUUID: %v", err)
	}
	operationID, err := h.newUUID()
	if err != nil {
		h.t.Fatalf("newUUID: %v", err)
	}
	nameLock, err := h.locks.Acquire(storage.SessionNameLockResource(name), lock.OperationSessionNew, operationID)
	if err != nil {
		h.t.Fatalf("acquire name lock: %v", err)
	}
	defer func() { _ = h.locks.Release(nameLock) }()
	record := session.NewNameRecord(name, sessionID, operationID, h.clock)
	if err := h.repo.CreateNameRecord(nameLock, record); err != nil {
		h.t.Fatalf("CreateNameRecord: %v", err)
	}
	incarnationID, _ := h.newUUID()
	bindingID, _ := h.newUUID()
	workdir := filepath.Join(h.home, "workspace")
	if err := os.MkdirAll(workdir, 0o700); err != nil {
		h.t.Fatalf("mkdir workspace: %v", err)
	}
	state, err := session.NewCreatingState(session.NewCreatingInput{
		ID:   sessionID,
		Name: name,
		Operation: session.CreatingOperation{
			Kind: "new", OperationID: operationID, IncarnationID: incarnationID,
			NormalizedOptionsDigest: "b1946ac92492d2347c6235b4d2611184b1946ac92492d2347c6235b4d2611184",
			AutoAttachPlan: session.AutoAttachPlan{
				OperationID: operationID, BindingID: bindingID, Cwd: workdir, BindingRoot: workdir,
				WorkspaceHash: "c1946ac92492d2347c6235b4d2611184b1946ac92492d2347c6235b4d2611184",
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
	return state
}

// seedRunning 写入一个合法 running state（含 name 索引）。
func (h *harness) seedRunning(name string) (*session.RunningState, plan.Plan) {
	h.t.Helper()
	state := h.seedCreating(name)
	sessionID := state.ID
	operationID := state.Operation.OperationID
	incarnationID := state.Operation.IncarnationID

	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(sessionID), lock.OperationSessionNew, operationID)
	if err != nil {
		h.t.Fatalf("acquire session lock: %v", err)
	}
	p := h.seedPlan(sessionID, seedPort)
	current := state
	preparedAt := h.now()
	planned := &session.CandidateAttempt{
		Stage: session.CandidateStagePlanned, Plan: provision.CandidatePlanFrom(p, 0), PreparedAt: preparedAt,
	}
	current = h.casCreating(sessionLock, current, session.StageCandidatePlanned, planned)
	spawnedAt := h.now()
	started := &session.CandidateAttempt{
		Stage: session.CandidateStageSpawnStarted, Plan: planned.Plan, PreparedAt: preparedAt, SpawnedAt: &spawnedAt,
	}
	current = h.casCreating(sessionLock, current, session.StageSpawnStarted, started)
	apiPID := seedPID
	processStartID := tokenFor(seedPID)
	metadata := provision.StartingMetadataFromPlan(plan.StartingMetadata{
		Main: p.ExpectedMain, Storage: p.Storage, PID: seedPID, HasPID: true,
	})
	observed := &session.CandidateAttempt{
		Stage: session.CandidateStageSpawnObserved, Plan: planned.Plan, PreparedAt: preparedAt, SpawnedAt: &spawnedAt,
		Metadata: metadata, APIPID: &apiPID, ProcessStartID: &processStartID,
	}
	current = h.casCreating(sessionLock, current, session.StageSpawnObserved, observed)
	preflight := &session.VerifiedPreflight{
		Version: h.installation.Version, APIPID: apiPID, ProcessStartID: processStartID, Metadata: *metadata,
		Discovered: []session.DiscoveredPlugin{}, DisabledPlugins: map[string]bool{}, ObservedAt: h.now(),
	}
	checkpoint := &session.CandidateAttempt{
		Stage: session.CandidateStagePreflight, Plan: planned.Plan, PreparedAt: preparedAt,
		SpawnedAt: &spawnedAt, Preflight: preflight,
	}
	current = h.casCreating(sessionLock, current, session.StagePreflight, checkpoint)

	storageValue := session.ManagedStorageFromPlan(planned.Plan)
	run := session.CurrentRun{
		IncarnationID:    incarnationID,
		AttemptID:        operationID,
		CandidateID:      planned.Plan.CandidateID,
		Storage:          storageValue,
		Installation:     planned.Plan.Installation,
		ChildEnvironment: planned.Plan.ChildEnvironment,
		ExpectedMain:     p.ExpectedMain,
		MetadataFile:     p.MetadataFile,
		ErrorFile:        p.ErrorFile,
		IdentityKey:      p.IdentityKey,
		IdentityNonce:    p.IdentityNonce,
		Metadata:         *metadata,
		APIPID:           apiPID,
		ProcessStartID:   processStartID,
		WhistleVersion:   h.installation.Version,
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
	running := &session.RunningState{
		Meta: meta, Status: session.StatusRunning, Storage: storageValue, CurrentRun: run,
		CreationCommit: nil, ActiveRound: nil, FailureAudit: []session.FailureAuditEntry{},
	}
	if err := h.repo.CompareAndSwapState(sessionLock, current.Revision, running); err != nil {
		h.t.Fatalf("CompareAndSwapState(running): %v", err)
	}
	// 一个真实 running incarnation 会留下 canonical metadata、storage 目录与 live 身份；
	// 这些就是 stop 需要清理/保留的对象。
	if err := writeMetadata(p, seedPID); err != nil {
		h.t.Fatalf("write metadata: %v", err)
	}
	if err := os.MkdirAll(p.StorageDir, 0o700); err != nil {
		h.t.Fatalf("mkdir storage: %v", err)
	}
	h.identity.setLive(seedPID, seedPID)
	// control 默认不服务 nonce（端口已关闭），需要“旧 nonce 仍在服务”的用例自行开启。
	if err := h.locks.Release(sessionLock); !err.Released {
		h.t.Fatalf("release session lock: %+v", err)
	}

	nameLock, err := h.locks.Acquire(storage.SessionNameLockResource(name), lock.OperationSessionNameReconcile, operationID)
	if err != nil {
		h.t.Fatalf("acquire name lock: %v", err)
	}
	active, err := h.repo.ReadNameRecord(name)
	if err != nil || active == nil {
		h.t.Fatalf("ReadNameRecord: %v", err)
	}
	if err := h.repo.UpdateNameRecord(nameLock, active.Activated(h.clock)); err != nil {
		h.t.Fatalf("UpdateNameRecord: %v", err)
	}
	_ = h.locks.Release(nameLock)
	return running, p
}

// ptr 返回值的指针，便于构造 phase 专属的可空字段。
func ptr[T any](value T) *T { return &value }

// seedActiveRound 把 running state 推进成带指定 phase open Round 的版本。
//
// Round 生命周期命令属于后续包，因此测试直接写 state：这是构造 durable 事实的唯一入口，也保证
// stop 的守卫跑在真实 state 上而不是构造出来的内存对象上。
func (h *harness) seedActiveRound(state *session.RunningState, phase session.RoundPhase) *session.RunningState {
	h.t.Helper()
	sessionLock := h.lockSession(state.ID)
	defer h.locks.Release(sessionLock)
	meta := state.Meta
	meta.Revision = state.Revision + 1
	meta.UpdatedAt = h.now()
	round := &session.ActiveRound{
		RoundID:    "70000000-0000-4000-8000-000000000001",
		RecordName: "login",
		Generation: 1,
		Phase:      phase,
	}
	switch phase {
	case session.RoundPhaseRegistering:
		round.StartOperationID = ptr("70000000-0000-4000-8000-000000000002")
	case session.RoundPhaseCompleting:
		round.CompletionCheckpoint = ptr("completion-ready")
	case session.RoundPhaseAborting:
		round.AbortOwner = ptr("70000000-0000-4000-8000-000000000003")
	}
	next := &session.RunningState{
		Meta: meta, Status: session.StatusRunning, Storage: state.Storage, CurrentRun: state.CurrentRun,
		CreationCommit: state.CreationCommit, ActiveRound: round, FailureAudit: state.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, state.Revision, next); err != nil {
		h.t.Fatalf("CompareAndSwapState(active-round): %v", err)
	}
	return next
}

// casCreating 用 revision CAS 推进 creating state。
func (h *harness) casCreating(
	sessionLock *lock.Handle,
	current *session.CreatingState,
	stage session.CreationStage,
	candidate *session.CandidateAttempt,
) *session.CreatingState {
	h.t.Helper()
	meta := current.Meta
	meta.Revision = current.Revision + 1
	meta.UpdatedAt = h.now()
	next := &session.CreatingState{
		Meta: meta, Status: session.StatusCreating, Stage: stage,
		Operation: current.Operation, Candidate: candidate,
		RetiredCandidates: current.RetiredCandidates, FailureAudit: current.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, current.Revision, next); err != nil {
		h.t.Fatalf("CompareAndSwapState(%s): %v", stage, err)
	}
	return next
}

// seedStopping 把 running state 推进到指定 checkpoints 的 stopping 状态。
func (h *harness) seedStopping(checkpoints []session.StoppingStage) *session.StoppingState {
	h.t.Helper()
	running, _ := h.seedRunning(h.uniqueName("stop"))
	sessionLock := h.lockSession(running.ID)
	defer h.locks.Release(sessionLock)
	meta := running.Meta
	meta.Revision = running.Revision + 1
	meta.UpdatedAt = h.now()
	stopping := &session.StoppingState{
		Meta: meta, Status: session.StatusStopping, Storage: running.Storage,
		Operation: session.StopOperation{
			Kind: "stop", OperationID: "60000000-0000-4000-8000-000000000123",
			Stage: checkpoints[len(checkpoints)-1], TargetRun: running.CurrentRun, Checkpoints: checkpoints,
		},
		Residuals: []session.Residual{}, FailureAudit: running.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, running.Revision, stopping); err != nil {
		h.t.Fatalf("CompareAndSwapState(stopping): %v", err)
	}
	return stopping
}

// seedStopped 写入一个合法 stopped state（storage 目录保留）。
func (h *harness) seedStopped(name string, withStorage bool) (*session.StoppedState, plan.Plan) {
	h.t.Helper()
	running, p := h.seedRunning(name)
	if withStorage {
		if err := os.MkdirAll(p.StorageDir, 0o700); err != nil {
			h.t.Fatalf("mkdir storage: %v", err)
		}
	}
	// 一个干净 stopped 状态没有 per-incarnation 的临时 artifacts。
	for _, path := range []string{p.ConfigPath, p.MetadataFile, p.ErrorFile} {
		_ = proc.RemoveOwnedFile(path)
	}
	sessionLock := h.lockSession(running.ID)
	defer h.locks.Release(sessionLock)
	meta := running.Meta
	meta.Revision = running.Revision + 1
	meta.UpdatedAt = h.now()
	stopping := &session.StoppingState{
		Meta: meta, Status: session.StatusStopping, Storage: running.Storage,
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
	run := running.CurrentRun
	nextMeta := stopping.Meta
	nextMeta.Revision = stopping.Revision + 1
	nextMeta.UpdatedAt = h.now()
	stopped := &session.StoppedState{
		Meta: nextMeta, Status: session.StatusStopped, Storage: stopping.Storage,
		LastRun: session.LastRun{
			IncarnationID: run.IncarnationID, Storage: run.Storage.LogicalStorage,
			WhistleVersion: run.WhistleVersion, BindHost: run.Proxy.BindHost, Port: run.Proxy.Port,
			LanURLs: run.Proxy.LanURLs, StartedAt: run.StartedAt, StoppedAt: h.now(),
		},
		Resources: session.StoppedResourcesFromRun(run), ActiveRound: nil,
		FailureAudit: stopping.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, stopping.Revision, stopped); err != nil {
		h.t.Fatalf("CompareAndSwapState(stopped): %v", err)
	}
	return stopped, p
}

// uniqueName 生成一个唯一的合法 session name（用于同一测试里多个 seed）。
func (h *harness) uniqueName(prefix string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.uuidCounter++
	return fmt.Sprintf("%s-%04d", prefix, h.uuidCounter)
}

// lockSession 获取 session 锁。
func (h *harness) lockSession(sessionID string) *lock.Handle {
	h.t.Helper()
	handle, err := h.locks.Acquire(storage.SessionLockResource(sessionID), lock.OperationSessionStop, "60000000-0000-4000-8000-0000000000ff")
	if err != nil {
		h.t.Fatalf("acquire session lock: %v", err)
	}
	return handle
}

// stop 执行一次 stop。
func (h *harness) stop(selector *string) (Result, error) {
	return h.useCase.Stop(context.Background(), StopInput{Session: selector})
}

// start 执行一次 start。
func (h *harness) start(selector *string, port string) (Result, error) {
	return h.useCase.Start(context.Background(), StartInput{Session: selector, Port: port})
}

// sessionID 返回 selector 指向的 UUID。
func (h *harness) sessionID(name string) string {
	h.t.Helper()
	record, err := h.repo.ReadNameRecord(name)
	if err != nil || record == nil {
		h.t.Fatalf("ReadNameRecord(%q): %v", name, err)
	}
	return record.SessionID
}

// seedRecoveringNew 发布 origin=new 的 needs-recovery。
func (h *harness) seedRecoveringNew(name string) *session.RecoveringNewState {
	h.t.Helper()
	creating := h.seedCreating(name)
	sessionLock := h.lockSession(creating.ID)
	defer func() { _ = h.locks.Release(sessionLock) }()
	meta := creating.Meta
	meta.Revision = creating.Revision + 1
	meta.UpdatedAt = h.now()
	recovery := &session.RecoveringNewState{
		Meta: meta, Status: session.StatusNeedsRecovery, Origin: session.RecoveryOriginNew,
		Operation: creating.Operation, Stage: creating.Stage, Candidate: creating.Candidate,
		RetiredCandidates: creating.RetiredCandidates,
		PriorError: session.PriorError{
			Category: "operational", Code: CodeStartTimeout,
			Message: "Whistle did not become ready before the startup deadline", Details: map[string]any{},
		},
		Residuals: []session.Residual{}, FailureAudit: creating.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, creating.Revision, recovery); err != nil {
		h.t.Fatalf("CompareAndSwapState(needs-recovery/new): %v", err)
	}
	return recovery
}

// restartPlan 用 stopped 的冻结 storage 构造一个 candidate-planned 重启计划。
func (h *harness) restartPlan(stopped *session.StoppedState, port int) plan.Plan {
	h.t.Helper()
	built, err := plan.Build(plan.Options{
		Paths:            h.paths,
		Installation:     provision.InstallFromSession(stopped.Resources.Installation),
		SessionID:        stopped.ID,
		StorageSuffix:    seedSuffix,
		CandidateID:      "cand-restart",
		Port:             port,
		RequestCacheSize: stopped.LaunchIntent.RequestCache.Size,
		IdentityNonce:    "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Plugins:          provision.PluginInput(stopped.LaunchIntent.Plugins),
		SourceEnv:        h.env,
	})
	if err != nil {
		h.t.Fatalf("plan.Build(restart): %v", err)
	}
	return built
}

// seedStarting 把 stopped state 推进到 candidate-planned 的 starting。
func (h *harness) seedStarting(stopped *session.StoppedState, port int) *session.StartingState {
	h.t.Helper()
	sessionLock := h.lockSession(stopped.ID)
	defer func() { _ = h.locks.Release(sessionLock) }()
	p := h.restartPlan(stopped, port)
	incarnationID, _ := h.newUUID()
	meta := stopped.Meta
	meta.Revision = stopped.Revision + 1
	meta.UpdatedAt = h.now()
	starting := &session.StartingState{
		Meta: meta, Status: session.StatusStarting, Storage: stopped.Storage, LastRun: stopped.LastRun,
		Operation: session.StartOperation{
			Kind: "start", OperationID: "60000000-0000-4000-8000-000000000789",
			IncarnationID: incarnationID, Stage: session.StageCandidatePlanned,
		},
		Candidate: session.CandidateAttempt{
			Stage: session.CandidateStagePlanned, Plan: provision.CandidatePlanFrom(p, 0), PreparedAt: h.now(),
		},
		RetiredCandidates: []session.RetiredCandidate{}, FailureAudit: stopped.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, stopped.Revision, starting); err != nil {
		h.t.Fatalf("CompareAndSwapState(starting): %v", err)
	}
	return starting
}

// seedRecoveringStart 发布 origin=start 的 needs-recovery（candidate-planned）。
func (h *harness) seedRecoveringStart(stopped *session.StoppedState, port int) *session.RecoveringStartState {
	h.t.Helper()
	starting := h.seedStarting(stopped, port)
	sessionLock := h.lockSession(stopped.ID)
	defer func() { _ = h.locks.Release(sessionLock) }()
	meta := starting.Meta
	meta.Revision = starting.Revision + 1
	meta.UpdatedAt = h.now()
	recovery := &session.RecoveringStartState{
		Meta: meta, Status: session.StatusNeedsRecovery, Origin: session.RecoveryOriginStart,
		Storage: starting.Storage, LastRun: starting.LastRun, Operation: starting.Operation,
		Candidate: starting.Candidate, RetiredCandidates: starting.RetiredCandidates,
		PriorError: session.PriorError{
			Category: "operational", Code: CodeStartFailed,
			Message: "Session restart failed", Details: map[string]any{},
		},
		Residuals: []session.Residual{}, FailureAudit: starting.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, starting.Revision, recovery); err != nil {
		h.t.Fatalf("CompareAndSwapState(needs-recovery/start): %v", err)
	}
	return recovery
}

// seedRecoveringStop 把 stopping 推进到 origin=stop 的 needs-recovery。
func (h *harness) seedRecoveringStop(checkpoints []session.StoppingStage) *session.RecoveringStopState {
	h.t.Helper()
	stopping := h.seedStopping(checkpoints)
	sessionLock := h.lockSession(stopping.ID)
	defer func() { _ = h.locks.Release(sessionLock) }()
	meta := stopping.Meta
	meta.Revision = stopping.Revision + 1
	meta.UpdatedAt = h.now()
	recovery := &session.RecoveringStopState{
		Meta: meta, Status: session.StatusNeedsRecovery, Origin: session.RecoveryOriginStop,
		Storage: stopping.Storage, Operation: stopping.Operation,
		PriorError: session.PriorError{
			Category: "operational", Code: CodeStopIncomplete,
			Message: "Session stop requires recovery", Details: map[string]any{},
		},
		Residuals:    []session.Residual{{Kind: session.ResidualProcess, ReasonCode: "main-still-alive"}},
		FailureAudit: stopping.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, stopping.Revision, recovery); err != nil {
		h.t.Fatalf("CompareAndSwapState(needs-recovery/stop): %v", err)
	}
	return recovery
}

// seedKilling 把 stopped 推进到 killing。
func (h *harness) seedKilling(name string) *session.KillingState {
	h.t.Helper()
	stopped, _ := h.seedStopped(name, true)
	sessionLock := h.lockSession(stopped.ID)
	defer func() { _ = h.locks.Release(sessionLock) }()
	storageCopy := stopped.Storage
	resourcesCopy := stopped.Resources
	meta := stopped.Meta
	meta.Revision = stopped.Revision + 1
	meta.UpdatedAt = h.now()
	killing := &session.KillingState{
		Meta: meta, Status: session.StatusKilling,
		Operation: session.KillOperation{
			Kind: "kill", OperationID: "60000000-0000-4000-8000-0000000009ab",
			ReceiptID: "60000000-0000-4000-8000-0000000009ac", Stage: session.KillCommitted,
			Target: session.KillingTarget{
				Kind: session.KillTargetAllocated, Storage: &storageCopy, StoppedResources: &resourcesCopy,
			},
			Resources: session.KillResources{
				Process: session.KillResourcePending, Sidecars: session.KillResourcePending,
				Storage: session.KillResourcePending, Runtime: session.KillResourcePending,
				Operations: session.KillResourcePending, Config: session.KillResourcePending,
				State: session.KillResourcePending, WorkspaceBindings: session.KillResourcePending,
			},
		},
		Residuals: []session.Residual{}, FailureAudit: stopped.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, stopped.Revision, killing); err != nil {
		h.t.Fatalf("CompareAndSwapState(killing): %v", err)
	}
	return killing
}
