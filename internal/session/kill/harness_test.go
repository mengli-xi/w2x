package kill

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

	configstore "w2x/internal/config/store"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/attach"
	"w2x/internal/session/killstore"
	"w2x/internal/session/provision"
	"w2x/internal/session/workspace"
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
	// claimantPID 是 fake claimant（本测试进程替身）的 PID。
	claimantPID = 5150
	// roundRecordName 是 Round 测试使用的 Record name。
	roundRecordName = "login"
	// roundID 是 Round 测试使用的不可变 UUID。
	roundID = "80000000-0000-4000-8000-000000000001"
)

// stepClock 是每次读取都前进 1 微秒的测试时钟。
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

// advance 把时钟推进一个给定跨度（用于 30 天淘汰测试）。
func (c *stepClock) advance(duration time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next = c.next.Add(duration)
}

// fakeLocks 是内存 mutation 锁端口。
type fakeLocks struct {
	assert      func() error
	mu          sync.Mutex
	held        map[string]*lock.Handle
	count       int
	acquireErr  map[string]error
	releaseFail map[string]bool
}

// newFakeLocks 构造空锁集合。
func newFakeLocks() *fakeLocks {
	return &fakeLocks{held: map[string]*lock.Handle{}, acquireErr: map[string]error{}, releaseFail: map[string]bool{}}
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
	if f.assert != nil {
		if err := f.assert(); err != nil {
			return err
		}
	}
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
	mu            sync.Mutex
	identityValue string
	present       bool
}

// setIdentity 设置 identity Value。
func (s *controlState) setIdentity(value string, present bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identityValue = value
	s.present = present
}

// handler 返回 control 服务的 handler。
func (s *controlState) handler() http.HandlerFunc {
	return func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		s.mu.Lock()
		identity := s.identityValue
		present := s.present
		s.mu.Unlock()
		switch request.URL.Path {
		case "/cgi-bin/values/value":
			payload := map[string]any{"value": nil}
			if present {
				payload["value"] = identity
			}
			_ = json.NewEncoder(response).Encode(payload)
		default:
			response.WriteHeader(http.StatusNotFound)
		}
	}
}

// fakeProcess 用真实文件系统模拟 owned artifacts，但从不启动真实进程。
type fakeProcess struct {
	mu           sync.Mutex
	stopCalls    []plan.Plan
	proofCalls   int
	proofFailure *proc.ProofFailure
	stopResult   *proc.StopResult
	stopErr      error
	legacy       bool
}

// setProofFailure 注入所有权证明失败。
func (f *fakeProcess) setProofFailure(failure *proc.ProofFailure) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.proofFailure = failure
}

// setStopResult 注入停止结果。
func (f *fakeProcess) setStopResult(result proc.StopResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopResult = &result
}

// setLegacy 注入 legacy metadata 存在事实。
func (f *fakeProcess) setLegacy(present bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.legacy = present
}

// EnsureRuntimeDirs 创建 runtime 目录。
func (f *fakeProcess) EnsureRuntimeDirs(p plan.Plan) error { return proc.EnsureRuntimeDirs(p) }

// CheckCandidateArtifactsAbsent 执行真实检查。
func (f *fakeProcess) CheckCandidateArtifactsAbsent(p plan.Plan) error {
	return proc.CheckCandidateArtifactsAbsent(p)
}

// WriteConfig 不参与 kill。
func (f *fakeProcess) WriteConfig(plan.Plan) error { return nil }

// ReadStartingMetadata 不参与 kill。
func (f *fakeProcess) ReadStartingMetadata(plan.Plan) (plan.StartingMetadata, bool, error) {
	return plan.StartingMetadata{}, false, nil
}

// LegacyMetadataPresent 报告注入的 legacy 事实。
func (f *fakeProcess) LegacyMetadataPresent(plan.Plan) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.legacy, nil
}

// Start 不参与 kill。
func (f *fakeProcess) Start(context.Context, plan.Plan) (proc.ProcessResult, error) {
	return proc.ProcessResult{}, nil
}

// AwaitPortOwnership 不参与 kill。
func (f *fakeProcess) AwaitPortOwnership(context.Context, plan.Plan, *control.Client) (proc.OwnershipProbe, *proc.HandshakeFailure) {
	return proc.OwnershipProbe{}, &proc.HandshakeFailure{Kind: proc.HandshakeAPIIncompatible}
}

// Preflight 不参与 kill。
func (f *fakeProcess) Preflight(context.Context, plan.Plan, *control.Client, proc.OwnershipProbe) (proc.HandshakeObservation, *proc.HandshakeFailure) {
	return proc.HandshakeObservation{}, &proc.HandshakeFailure{Kind: proc.HandshakeAPIIncompatible}
}

// Stop 按注入结果停止，并删除 owned artifacts。
func (f *fakeProcess) Stop(_ context.Context, p plan.Plan, _ *control.Client) (proc.StopResult, error) {
	f.mu.Lock()
	f.stopCalls = append(f.stopCalls, p)
	result := f.stopResult
	stopErr := f.stopErr
	f.mu.Unlock()
	if stopErr != nil {
		return proc.StopResult{}, stopErr
	}
	if result != nil {
		return *result, nil
	}
	removed := proc.StopResult{Complete: true, Proven: true, MainPID: seedPID}
	for _, path := range []string{p.ConfigPath, p.MetadataFile, p.ErrorFile} {
		removal := proc.RemoveOwnedFile(path)
		if removal.Status == proc.RemovalRemoved {
			removed.Removed = append(removed.Removed, filepath.Base(path))
		}
	}
	return removed, nil
}

// ProveOwnership 按注入结果回答证明。
func (f *fakeProcess) ProveOwnership(
	_ context.Context,
	p plan.Plan,
	_ *control.Client,
) (proc.Ownership, *proc.ProofFailure) {
	f.mu.Lock()
	f.proofCalls++
	failure := f.proofFailure
	f.mu.Unlock()
	if failure != nil {
		return proc.Ownership{}, failure
	}
	return proc.Ownership{
		MainPID:     seedPID,
		MainStartID: tokenFor(seedPID),
		Server:      control.ServerInfo{PID: seedPID, Port: p.Port, Version: p.Installation.Version, BindHost: plan.BindHost},
		Status:      control.Status{Version: p.Installation.Version, Storage: p.EncodedStorage},
	}, nil
}

// stopCount 返回 Stop 调用次数。
func (f *fakeProcess) stopCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.stopCalls)
}

// harness 是一套完全注入的 kill 环境。
type harness struct {
	t        *testing.T
	home     string
	paths    storage.Paths
	repo     *session.Repository
	locks    *fakeLocks
	store    *killstore.Store
	process  *fakeProcess
	identity *fakeIdentity
	clock    *stepClock
	control  *controlState
	client   *control.Client
	bindings *workspace.Repository
	registry *workspace.Registry
	archive  *attach.Service
	rounds   *configstore.Store
	deps     Deps
	useCase  *UseCase

	mu           sync.Mutex
	uuidCounter  int
	installation install.Installation
	env          []string
}

// newHarness 构造测试环境。
func newHarness(t *testing.T) *harness {
	t.Helper()
	// starting 把 expectedMain 编码成 metadata/error 文件名，长度随 HOME 路径增长；用短临时目录
	// 避免文件名上限（与生产路径长度无关）。
	home, err := os.MkdirTemp("/tmp", "w2x-kill-")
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
	identity := newFakeIdentity()
	clock := &stepClock{next: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)}
	store, err := killstore.NewStore(killstore.Options{
		Paths: paths, Locks: locks, Clock: clock, Identity: identity, PID: claimantPID,
	})
	if err != nil {
		t.Fatalf("killstore.NewStore: %v", err)
	}
	h := &harness{
		t: t, home: home, paths: paths, repo: repo, locks: locks, store: store,
		process: &fakeProcess{}, identity: identity, clock: clock,
		control: &controlState{}, env: []string{"PATH=/usr/bin:/bin"},
	}
	identity.setLive(claimantPID, 999)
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
	archive, err := attach.NewService(attach.Deps{
		Paths: paths, Repository: repo, Locks: locks, Bindings: bindings, Registry: registry,
		// kill 的 binding 证明不需要 cwd；给它一个永远不会被使用的 identity。
		Identity: workspace.OSIdentity{Cwd: func() (string, error) { return home, nil }},
		Clock:    clock, NewUUID: h.newUUID,
	})
	if err != nil {
		t.Fatalf("attach.NewService: %v", err)
	}
	rounds, err := configstore.New(configstore.Options{Paths: paths, Locks: locks})
	if err != nil {
		t.Fatalf("configstore.New: %v", err)
	}
	h.rounds = rounds
	h.bindings = bindings
	h.registry = registry
	h.archive = archive
	h.deps = Deps{
		IdentityWait:  func(context.Context, time.Duration) bool { return true },
		Paths:         paths,
		Repository:    repo,
		Locks:         locks,
		Store:         store,
		Attachments:   archive,
		Rounds:        rounds,
		Process:       h.process,
		Identity:      identity,
		Clock:         clock,
		ControlClient: func(int) (*control.Client, error) { return h.client, nil },
		NewUUID:       h.newUUID,
		// 这些预算是“功能路径”用例的上界，不是被测语义：每个批次都要落盘 state + 回执（多次 fsync），
		// 在并行跑全仓测试时 2s 会被机器负载吃掉。预算语义由 TestKillIncompleteOnBudgetExhausted
		// 用纳秒级注入单独覆盖。
		Limits: Limits{
			ProcessDeadline: 10 * time.Second,
			DeleteDeadline:  10 * time.Second,
			ProbeTimeout:    time.Second,
			ProofDeadline:   time.Second,
		},
	}
	h.useCase = h.newUseCase()
	return h
}

// newUseCase 用当前 Deps 构造用例（便于测试替换 Limits）。
func (h *harness) newUseCase() *UseCase {
	useCase, err := New(h.deps)
	if err != nil {
		h.t.Fatalf("kill.New: %v", err)
	}
	return useCase
}

// newUUID 生成确定性的 UUID v4。
func (h *harness) newUUID() (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.uuidCounter++
	return fmt.Sprintf("70000000-0000-4000-8000-%012d", h.uuidCounter), nil
}

// now 返回 canonical 时间串。
func (h *harness) now() string { return session.FormatTimestamp(h.clock.Now()) }

// kill 执行一次 kill。
func (h *harness) kill(selector string, force bool) (Result, error) {
	return h.useCase.Kill(context.Background(), Input{Session: selector, Force: force})
}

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

// state 读取 durable state（nil 表示已删除）。
func (h *harness) state(sessionID string) session.State {
	h.t.Helper()
	state, err := h.repo.ReadState(sessionID)
	if err != nil {
		h.t.Fatalf("ReadState: %v", err)
	}
	return state
}

// receipt 读取回执。
func (h *harness) receipt(sessionID string) *killstore.Receipt {
	h.t.Helper()
	receipt, err := h.store.Lookup(sessionID)
	if err != nil {
		h.t.Fatalf("Lookup: %v", err)
	}
	return receipt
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
		SourceEnv:        h.env,
	})
	if err != nil {
		h.t.Fatalf("plan.Build: %v", err)
	}
	return built
}

// roundOf 构造指定 phase 的 active Round 指针。
func roundOf(phase session.RoundPhase) *session.ActiveRound {
	round := &session.ActiveRound{
		RoundID: roundID, RecordName: roundRecordName, Generation: 1, Phase: phase,
	}
	switch phase {
	case session.RoundPhaseRegistering:
		round.StartOperationID = stringPtr("80000000-0000-4000-8000-000000000002")
	case session.RoundPhaseCompleting:
		round.CompletionCheckpoint = stringPtr("completion-ready")
	case session.RoundPhaseAborting:
		round.AbortOwner = stringPtr("80000000-0000-4000-8000-000000000003")
	}
	return round
}

// seedRound 写入“running + 指定 phase open Round + 对应 Record 定义”的种子。
//
// Record 定义用真实 store 创建，这样 Round 终态账本写入会走与生产相同的路径校验。
func (h *harness) seedRound(name string, phase session.RoundPhase) (*session.RunningState, plan.Plan) {
	h.t.Helper()
	running, p := h.seedRunning(name)
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(running.ID), lock.OperationRulesMutate,
		running.CreationOperationID)
	if err != nil {
		h.t.Fatalf("acquire session lock: %v", err)
	}
	if _, err := h.rounds.CreateRecordDefinition(running.ID, roundRecordName, running.CreationOperationID,
		h.now(), sessionLock); err != nil {
		h.t.Fatalf("CreateRecordDefinition: %v", err)
	}
	// 真实 start 会在发布指针之前写下 Round 账本；这里的种子必须包含它，否则 kill 的终态写入没有归属。
	if _, err := h.rounds.CreateRound(sessionLock, configstore.RoundCreateInput{
		SessionID: running.ID, RecordName: roundRecordName, RoundID: roundID,
		Sequence: 1, StartedAt: h.now(),
	}); err != nil {
		h.t.Fatalf("CreateRound: %v", err)
	}
	meta := running.Meta
	meta.Revision = running.Revision + 1
	meta.UpdatedAt = h.now()
	withRound := &session.RunningState{
		Meta: meta, Status: session.StatusRunning, Storage: running.Storage, CurrentRun: running.CurrentRun,
		CreationCommit: running.CreationCommit, ActiveRound: roundOf(phase), FailureAudit: running.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, running.Revision, withRound); err != nil {
		h.t.Fatalf("CompareAndSwapState(active-round): %v", err)
	}
	_ = h.locks.Release(sessionLock)
	return withRound, p
}

// readRoundLedger 读取 Session 的 Round 终态账本。
func (h *harness) readRoundLedger(sessionID string) (map[string]any, bool) {
	h.t.Helper()
	path := filepath.Join(h.paths.SessionsRoot(), sessionID, "records", roundRecordName, "rounds", roundID, "round.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false
		}
		h.t.Fatalf("read round ledger: %v", err)
	}
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		h.t.Fatalf("decode round ledger: %v", err)
	}
	return document, true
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

// seedRunning 写入一个合法 running state（含 name 索引与真实 owned artifacts）。
func (h *harness) seedRunning(name string) (*session.RunningState, plan.Plan) {
	h.t.Helper()
	state := h.seedCreating(name)
	sessionID := state.ID
	p := h.seedPlan(sessionID)
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(sessionID), lock.OperationSessionNew, state.Operation.OperationID)
	if err != nil {
		h.t.Fatalf("acquire session lock: %v", err)
	}
	storageValue := session.ManagedStorageFromPlan(provision.CandidatePlanFrom(p, 0))
	metadata := provision.StartingMetadataFromPlan(plan.StartingMetadata{
		Main: p.ExpectedMain, Storage: p.Storage, PID: seedPID, HasPID: true,
	})
	preflight := session.VerifiedPreflight{
		Version: h.installation.Version, APIPID: seedPID, ProcessStartID: tokenFor(seedPID), Metadata: *metadata,
		Discovered: []session.DiscoveredPlugin{}, DisabledPlugins: map[string]bool{}, ObservedAt: h.now(),
	}
	run := session.CurrentRun{
		IncarnationID: state.Operation.IncarnationID, AttemptID: state.Operation.OperationID,
		CandidateID: p.CandidateID, Storage: storageValue, Installation: provision.InstallationFromInstall(h.installation),
		ChildEnvironment: provision.ChildEnvironmentFromPlan(p), ExpectedMain: p.ExpectedMain,
		MetadataFile: p.MetadataFile, ErrorFile: p.ErrorFile, IdentityKey: p.IdentityKey,
		IdentityNonce: p.IdentityNonce, Metadata: *metadata, APIPID: seedPID, ProcessStartID: tokenFor(seedPID),
		WhistleVersion: h.installation.Version,
		Proxy: session.ProxyAddress{
			BindHost: session.BindHost, Port: p.Port,
			ControlURL: "http://127.0.0.1:" + strconv.Itoa(p.Port),
			LanURLs:    []string{"http://192.0.2.10:" + strconv.Itoa(p.Port)},
			ObservedAt: preflight.ObservedAt,
		},
		StartedAt: preflight.ObservedAt,
	}
	// creating → running 必须由同一 candidate 的已验证 preflight 投影（session-state.md §4），
	// 因此种子也先按真实 checkpoint 顺序推进到 candidate-preflight。
	preflightState := h.advanceCreatingToPreflight(sessionLock, state, p, preflight)
	meta := preflightState.Meta
	meta.Revision = preflightState.Revision + 1
	meta.UpdatedAt = h.now()
	running := &session.RunningState{
		Meta: meta, Status: session.StatusRunning, Storage: storageValue, CurrentRun: run,
		CreationCommit: nil, ActiveRound: nil, FailureAudit: []session.FailureAuditEntry{},
	}
	if err := h.repo.CompareAndSwapState(sessionLock, preflightState.Revision, running); err != nil {
		h.t.Fatalf("CompareAndSwapState(running): %v", err)
	}
	// running incarnation 会留下 canonical metadata、config 与 storage 目录。
	if err := writeMetadata(p, seedPID); err != nil {
		h.t.Fatalf("write metadata: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(p.ConfigPath), 0o700); err != nil {
		h.t.Fatalf("mkdir configs: %v", err)
	}
	if err := os.WriteFile(p.ConfigPath, []byte("{}"), 0o600); err != nil {
		h.t.Fatalf("write config: %v", err)
	}
	if err := os.MkdirAll(p.StorageDir, 0o700); err != nil {
		h.t.Fatalf("mkdir storage: %v", err)
	}
	h.identity.setLive(seedPID, seedPID)
	_ = h.locks.Release(sessionLock)

	nameLock, err := h.locks.Acquire(storage.SessionNameLockResource(name), lock.OperationSessionNameReconcile, state.Operation.OperationID)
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

// advanceCreatingToPreflight 把 reserved creating state 按 checkpoint 顺序推进到 candidate-preflight。
//
// 每步都用真实 repository CAS；preflight 证据由调用方给出（与即将发布的 running 身份一致），
// 这样测试种子与生产 create 走同一条可验证路径。
func (h *harness) advanceCreatingToPreflight(
	sessionLock *lock.Handle,
	state *session.CreatingState,
	p plan.Plan,
	preflight session.VerifiedPreflight,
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
	apiPID := preflight.APIPID
	processStartID := preflight.ProcessStartID
	metadata := preflight.Metadata
	current = h.casCreating(sessionLock, current, session.CandidateStageSpawnObserved, &session.CandidateAttempt{
		Stage: session.CandidateStageSpawnObserved, Plan: candidatePlan, PreparedAt: preparedAt, SpawnedAt: &spawnedAt,
		Metadata: &metadata, APIPID: &apiPID, ProcessStartID: &processStartID,
	})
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
	meta := current.Meta
	meta.Revision = current.Revision + 1
	meta.UpdatedAt = h.now()
	next := &session.CreatingState{
		Meta:              meta,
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

// stringPtr 返回字符串指针。
func stringPtr(value string) *string { return &value }

// seedStopped 写入一个合法 stopped state（storage 目录保留，per-incarnation artifacts 已清理）。
//
// running 必须先经过 stopping 才能发布 stopped：state 机不接受跳过中间阶段的迁移。
func (h *harness) seedStopped(name string) (*session.StoppedState, plan.Plan) {
	h.t.Helper()
	stopping, p := h.seedStopping(name, []session.StoppingStage{session.StopProofVerified})
	for _, path := range []string{p.ConfigPath, p.MetadataFile, p.ErrorFile} {
		_ = proc.RemoveOwnedFile(path)
	}
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(stopping.ID), lock.OperationSessionStop, "60000000-0000-4000-8000-000000000456")
	if err != nil {
		h.t.Fatalf("acquire session lock: %v", err)
	}
	defer func() { _ = h.locks.Release(sessionLock) }()
	run := stopping.Operation.TargetRun
	meta := stopping.Meta
	meta.Revision = stopping.Revision + 1
	meta.UpdatedAt = h.now()
	stopped := &session.StoppedState{
		Meta: meta, Status: session.StatusStopped, Storage: stopping.Storage,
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

// seedStopping 把 running 推进到指定 checkpoints 的 stopping 状态。
func (h *harness) seedStopping(name string, checkpoints []session.StoppingStage) (*session.StoppingState, plan.Plan) {
	h.t.Helper()
	running, p := h.seedRunning(name)
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(running.ID), lock.OperationSessionStop, "60000000-0000-4000-8000-000000000123")
	if err != nil {
		h.t.Fatalf("acquire session lock: %v", err)
	}
	defer func() { _ = h.locks.Release(sessionLock) }()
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
	return stopping, p
}

// seedRecoveringStop 把 stopping 推进到 origin=stop 的 needs-recovery。
func (h *harness) seedRecoveringStop(name string, checkpoints []session.StoppingStage) (*session.RecoveringStopState, plan.Plan) {
	h.t.Helper()
	stopping, p := h.seedStopping(name, checkpoints)
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(stopping.ID), lock.OperationSessionStop, "60000000-0000-4000-8000-000000000321")
	if err != nil {
		h.t.Fatalf("acquire session lock: %v", err)
	}
	defer func() { _ = h.locks.Release(sessionLock) }()
	meta := stopping.Meta
	meta.Revision = stopping.Revision + 1
	meta.UpdatedAt = h.now()
	recovery := &session.RecoveringStopState{
		Meta: meta, Status: session.StatusNeedsRecovery, Origin: session.RecoveryOriginStop,
		Storage: stopping.Storage, Operation: stopping.Operation,
		PriorError: session.PriorError{
			Category: "operational", Code: "SESSION_STOP_INCOMPLETE",
			Message: "Session stop requires recovery", Details: map[string]any{},
		},
		Residuals:    []session.Residual{{Kind: session.ResidualProcess, ReasonCode: "main-still-alive"}},
		FailureAudit: stopping.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, stopping.Revision, recovery); err != nil {
		h.t.Fatalf("CompareAndSwapState(needs-recovery/stop): %v", err)
	}
	return recovery, p
}

// killingProgress 是一次预置 killing checkpoint 的进度。
type killingProgress struct {
	process, storage, runtime, operations bool
}

// seedKilling 预置 killing state 与同 operation 的回执（模拟某个批次后崩溃）。
//
// 目标来自 stopped state：process 阶段没有需要 signal 的 root，用于验证批次续跑。
func (h *harness) seedKilling(name string, progress killingProgress) (*session.KillingState, killstore.Receipt, plan.Plan) {
	h.t.Helper()
	stopped, p := h.seedStopped(name)
	resources := stopped.Resources
	return h.seedKillingFrom(stopped, stopped.Storage, p, nil, &resources, nil, progress)
}

// seedKillingRunning 预置“进程仍 pending”的 killing state。
//
// 目标来自 running state：`resources.process` 仍 pending，恢复路径必须重新观察 run PID。
func (h *harness) seedKillingRunning(name string, progress killingProgress) (*session.KillingState, killstore.Receipt, plan.Plan) {
	h.t.Helper()
	running, p := h.seedRunning(name)
	run := running.CurrentRun
	return h.seedKillingFrom(running, running.Storage, p, &run, nil, nil, progress)
}

// seedKillingRunningAbortingRound 预置“kill 已 commit 把 Round fence 成 aborting，但随后的终态写入/清理被中断”的现场。
//
// 这是 aborting fence 之后崩溃的真实形状：killing state 携带 aborting 快照、回执已 committed-killing
// 并记录了 abortedRounds，Round 账本还没写。
func (h *harness) seedKillingRunningAbortingRound(
	name string,
	progress killingProgress,
) (*session.KillingState, killstore.Receipt, plan.Plan) {
	h.t.Helper()
	running, p := h.seedRound(name, session.RoundPhaseActive)
	run := running.CurrentRun
	return h.seedKillingFrom(running, running.Storage, p, &run, nil, roundOf(session.RoundPhaseAborting), progress)
}

// seedKillingFrom 构造 killing state 与同 operation 的 committed 回执。
func (h *harness) seedKillingFrom(
	previous session.State,
	storageValue session.ManagedStorage,
	p plan.Plan,
	run *session.CurrentRun,
	stoppedResources *session.StoppedResources,
	activeRound *session.ActiveRound,
	progress killingProgress,
) (*session.KillingState, killstore.Receipt, plan.Plan) {
	h.t.Helper()
	// 让过程看起来像“执行到某批次”：未完成的批次对应资源必须仍然存在，已完成的批次对应资源必须
	// 已经删除，这样续跑断言才能区分“真的继续删了”和“本来就没有”。
	if progress.storage {
		if err := os.RemoveAll(p.StorageDir); err != nil {
			h.t.Fatalf("remove storage: %v", err)
		}
	} else if err := os.MkdirAll(p.StorageDir, 0o700); err != nil {
		h.t.Fatalf("mkdir storage: %v", err)
	}
	if !progress.runtime {
		if err := os.MkdirAll(filepath.Dir(p.ConfigPath), 0o700); err != nil {
			h.t.Fatalf("mkdir configs: %v", err)
		}
		if err := os.WriteFile(p.ConfigPath, []byte("{}"), 0o600); err != nil {
			h.t.Fatalf("write config: %v", err)
		}
	}
	meta := previous.Identity()
	operationID, _ := h.newUUID()
	claimToken, _ := h.newUUID()
	receiptID, _ := h.newUUID()
	lifecycle := string(previous.Lifecycle())
	digest, err := stateDigest(previous)
	if err != nil {
		h.t.Fatalf("stateDigest: %v", err)
	}
	abortedRounds := []string{}
	if activeRound != nil {
		abortedRounds = append(abortedRounds, activeRound.RoundID)
	}
	reservation, err := h.store.Reserve(context.Background(), killstore.ReserveInput{
		OperationID: operationID, ReceiptID: receiptID, SessionID: meta.ID, SessionName: meta.Name,
		Target: killstore.Target{Kind: killstore.TargetAllocated}, PreviousLifecycle: &lifecycle,
		StateDigest: &digest, ClaimToken: claimToken, AbortedRounds: abortedRounds,
	})
	if err != nil {
		h.t.Fatalf("store.Reserve: %v", err)
	}
	if _, err := h.store.Mutate(meta.ID, operationID, func(receipt *killstore.Receipt) error {
		receipt.Phase = killstore.PhaseCommittedKilling
		return nil
	}); err != nil {
		h.t.Fatalf("store.Mutate: %v", err)
	}
	resources := killResources(pendingKillResources())
	steps := []killstore.Step{}
	if progress.process {
		resources.Process = killstore.StatusAbsent
		resources.Sidecars = killstore.StatusAbsent
		steps = append(steps, killstore.StepProcess)
	}
	if progress.storage {
		resources.Storage = killstore.StatusDeleted
		steps = append(steps, killstore.StepStorage)
	}
	if progress.runtime {
		resources.Runtime = killstore.StatusAbsent
		steps = append(steps, killstore.StepRuntime)
	}
	if progress.operations {
		resources.Operations = killstore.StatusAbsent
		steps = append(steps, killstore.StepOperations)
	}
	if _, err := h.store.Mutate(meta.ID, operationID, func(receipt *killstore.Receipt) error {
		receipt.Resources = resources
		receipt.CompletedSteps = steps
		receipt.PendingStep = killstore.NextStep(steps)
		return nil
	}); err != nil {
		h.t.Fatalf("store.Mutate(resources): %v", err)
	}
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(meta.ID), lock.OperationSessionKill, operationID)
	if err != nil {
		h.t.Fatalf("acquire session lock: %v", err)
	}
	defer func() { _ = h.locks.Release(sessionLock) }()
	nextMeta := *meta
	nextMeta.Revision = meta.Revision + 1
	nextMeta.UpdatedAt = h.now()
	if nextMeta.UpdatedAt < nextMeta.CreatedAt {
		nextMeta.UpdatedAt = nextMeta.CreatedAt
	}
	storageCopy := storageValue
	killing := &session.KillingState{
		Meta: nextMeta, Status: session.StatusKilling,
		Operation: session.KillOperation{
			Kind: "kill", OperationID: operationID, ReceiptID: reservation.Receipt.ReceiptID,
			Stage: session.KillCommitted,
			Target: session.KillingTarget{
				Kind: session.KillTargetAllocated, Storage: &storageCopy,
				Run: run, StoppedResources: stoppedResources,
			},
			ActiveRound: activeRound,
			Resources:   killResourcesToSession(resources),
		},
		Residuals: []session.Residual{}, FailureAudit: failureAuditOf(previous),
	}
	if err := h.repo.CompareAndSwapState(sessionLock, meta.Revision, killing); err != nil {
		h.t.Fatalf("CompareAndSwapState(killing): %v", err)
	}
	return killing, reservation.Receipt, p
}

// downgradeStateToCheckpoint1 把 killing state 文件改写成检查点 1 的 v1 形状。
//
// 检查点 1 的 killing resources 没有 config 槽位（那时还没有配置删除批次），schemaVersion 是 1。
// 改写规则与 internal/session/testdata/session-killing-from-checkpoint-1.json 一致：只改版本号并去掉
// config，其余字段原样保留。字段顺序由 map 重新编码，不影响严格解码的语义校验（形状回比按 key 比较）。
func (h *harness) downgradeStateToCheckpoint1(sessionID string) {
	h.t.Helper()
	path, err := h.repo.StatePath(sessionID)
	if err != nil {
		h.t.Fatalf("StatePath: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		h.t.Fatalf("read state: %v", err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		h.t.Fatalf("decode state: %v", err)
	}
	var operation map[string]json.RawMessage
	if err := json.Unmarshal(document["operation"], &operation); err != nil {
		h.t.Fatalf("decode operation: %v", err)
	}
	var resources map[string]json.RawMessage
	if err := json.Unmarshal(operation["resources"], &resources); err != nil {
		h.t.Fatalf("decode resources: %v", err)
	}
	delete(resources, "config")
	if operation["resources"], err = json.Marshal(resources); err != nil {
		h.t.Fatalf("encode resources: %v", err)
	}
	if document["operation"], err = json.Marshal(operation); err != nil {
		h.t.Fatalf("encode operation: %v", err)
	}
	document["schemaVersion"] = json.RawMessage("1")
	downgraded, err := json.Marshal(document)
	if err != nil {
		h.t.Fatalf("encode state: %v", err)
	}
	if err := os.WriteFile(path, downgraded, 0o600); err != nil {
		h.t.Fatalf("write state: %v", err)
	}
}

// killResourcesToSession 把回执资源状态投影回 durable 状态（测试预置用）。
func killResourcesToSession(resources killstore.Resources) session.KillResources {
	convert := func(status killstore.ResourceStatus) session.KillResourceStatus {
		switch status {
		case killstore.StatusDeleted:
			return session.KillResourceDeleted
		case killstore.StatusAbsent, killstore.StatusSkipped:
			return session.KillResourceVerifiedAbsent
		default:
			return session.KillResourcePending
		}
	}
	return session.KillResources{
		Process: convert(resources.Process), Sidecars: convert(resources.Sidecars),
		Storage: convert(resources.Storage), Runtime: convert(resources.Runtime),
		Operations: convert(resources.Operations), Config: convert(resources.Config),
		State: convert(resources.State), WorkspaceBindings: convert(resources.WorkspaceBindings),
	}
}

// seedReservedName 只写 reserved name 记录（没有 state），模拟 `session new` 的崩溃窗口。
func (h *harness) seedReservedName(name string) (string, string) {
	h.t.Helper()
	sessionID, _ := h.newUUID()
	operationID, _ := h.newUUID()
	nameLock, err := h.locks.Acquire(storage.SessionNameLockResource(name), lock.OperationSessionNew, operationID)
	if err != nil {
		h.t.Fatalf("acquire name lock: %v", err)
	}
	defer func() { _ = h.locks.Release(nameLock) }()
	record := session.NewNameRecord(name, sessionID, operationID, h.clock)
	if err := h.repo.CreateNameRecord(nameLock, record); err != nil {
		h.t.Fatalf("CreateNameRecord: %v", err)
	}
	return name, sessionID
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

// reserveInputFor 构造一次测试用容量预留输入。
func reserveInputFor(h *harness, sessionID, name string) killstore.ReserveInput {
	h.t.Helper()
	operationID, _ := h.newUUID()
	receiptID, _ := h.newUUID()
	claimToken, _ := h.newUUID()
	digest := "b1946ac92492d2347c6235b4d2611184b1946ac92492d2347c6235b4d2611184"
	lifecycle := string(session.StatusStopped)
	return killstore.ReserveInput{
		OperationID: operationID, ReceiptID: receiptID, SessionID: sessionID, SessionName: name,
		Target: killstore.Target{Kind: killstore.TargetAllocated}, PreviousLifecycle: &lifecycle,
		StateDigest: &digest, ClaimToken: claimToken,
	}
}

// seedCreatingCandidate 把 creating state 推进到指定 candidate stage（模拟 new 中断的现场）。
func (h *harness) seedCreatingCandidate(name string, stage session.CandidateStage) (*session.CreatingState, plan.Plan) {
	h.t.Helper()
	creating := h.seedCreating(name)
	p := h.seedPlan(creating.ID)
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(creating.ID), lock.OperationSessionNew, creating.Operation.OperationID)
	if err != nil {
		h.t.Fatalf("acquire session lock: %v", err)
	}
	defer func() { _ = h.locks.Release(sessionLock) }()
	current := creating
	preparedAt := h.now()
	candidate := &session.CandidateAttempt{
		Stage: session.CandidateStagePlanned, Plan: provision.CandidatePlanFrom(p, 0), PreparedAt: preparedAt,
	}
	creationStage := session.StageCandidatePlanned
	if stage == session.CandidateStageSpawnStarted || stage == session.CandidateStageSpawnObserved {
		spawnedAt := h.now()
		candidate = &session.CandidateAttempt{
			Stage: session.CandidateStageSpawnStarted, Plan: candidate.Plan,
			PreparedAt: preparedAt, SpawnedAt: &spawnedAt,
		}
		creationStage = session.StageSpawnStarted
	}
	if stage == session.CandidateStageSpawnObserved {
		apiPID := seedPID
		processStartID := tokenFor(seedPID)
		metadata := provision.StartingMetadataFromPlan(plan.StartingMetadata{
			Main: p.ExpectedMain, Storage: p.Storage, PID: seedPID, HasPID: true,
		})
		candidate = &session.CandidateAttempt{
			Stage: session.CandidateStageSpawnObserved, Plan: candidate.Plan, PreparedAt: preparedAt,
			SpawnedAt: candidate.SpawnedAt, Metadata: metadata, APIPID: &apiPID, ProcessStartID: &processStartID,
		}
		creationStage = session.StageSpawnObserved
	}
	meta := current.Meta
	meta.Revision = current.Revision + 1
	meta.UpdatedAt = h.now()
	next := &session.CreatingState{
		Meta: meta, Status: session.StatusCreating, Stage: creationStage,
		Operation: current.Operation, Candidate: candidate,
		RetiredCandidates: current.RetiredCandidates, FailureAudit: current.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, current.Revision, next); err != nil {
		h.t.Fatalf("CompareAndSwapState(creating/%s): %v", creationStage, err)
	}
	return next, p
}

// seedRecoveringNew 发布 origin=new 的 needs-recovery（带 candidate-planned）。
func (h *harness) seedRecoveringNew(name string) (*session.RecoveringNewState, plan.Plan) {
	h.t.Helper()
	creating, p := h.seedCreatingCandidate(name, session.CandidateStagePlanned)
	sessionLock, err := h.locks.Acquire(storage.SessionLockResource(creating.ID), lock.OperationSessionNew, creating.Operation.OperationID)
	if err != nil {
		h.t.Fatalf("acquire session lock: %v", err)
	}
	defer func() { _ = h.locks.Release(sessionLock) }()
	meta := creating.Meta
	meta.Revision = creating.Revision + 1
	meta.UpdatedAt = h.now()
	recovery := &session.RecoveringNewState{
		Meta: meta, Status: session.StatusNeedsRecovery, Origin: session.RecoveryOriginNew,
		Operation: creating.Operation, Stage: creating.Stage, Candidate: creating.Candidate,
		RetiredCandidates: creating.RetiredCandidates,
		PriorError: session.PriorError{
			Category: "operational", Code: "WHISTLE_START_TIMEOUT",
			Message: "Whistle did not become ready before the startup deadline", Details: map[string]any{},
		},
		Residuals: []session.Residual{}, FailureAudit: creating.FailureAudit,
	}
	if err := h.repo.CompareAndSwapState(sessionLock, creating.Revision, recovery); err != nil {
		h.t.Fatalf("CompareAndSwapState(needs-recovery/new): %v", err)
	}
	return recovery, p
}
