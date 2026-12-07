package definition

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/config/materialize"
	"w2x/internal/config/store"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

const (
	testSessionID   = "22222222-2222-4222-8222-222222222222"
	testOperationID = "11111111-1111-4111-8111-111111111111"
	testPort        = 8899
)

// fakeStates 是内存 Session state 读写端口。
//
// CAS 只做 revision 比较并替换指针：持久化 schema/迁移校验由 internal/session 的仓库测试覆盖，这里
// 关心的是 Round 生命周期是否用正确的 revision 与顺序推进指针。
type fakeStates struct {
	states      map[string]session.State
	err         error
	casErr      error
	reads       int
	casCalls    int
	casPayloads []*session.ActiveRound
	beforeCAS   func(session.State) error
}

// ReadState 见 States。
func (f *fakeStates) ReadState(sessionID string) (session.State, error) {
	f.reads++
	if f.err != nil {
		return nil, f.err
	}
	state, ok := f.states[sessionID]
	if !ok {
		return nil, nil
	}
	return state, nil
}

// CompareAndSwapState 见 States。
func (f *fakeStates) CompareAndSwapState(
	_ *lock.Handle,
	expectRevision int,
	next session.State,
) error {
	f.casCalls++
	if f.beforeCAS != nil {
		if err := f.beforeCAS(next); err != nil {
			return err
		}
	}
	if f.casErr != nil {
		return f.casErr
	}
	current, ok := f.states[next.Identity().ID]
	if !ok {
		return protocol.NewError(protocol.CategoryOperational, session.CodeNotFound,
			"Session was not found", protocol.Object{"sessionId": next.Identity().ID})
	}
	if current.Identity().Revision != expectRevision || next.Identity().Revision != expectRevision+1 {
		return protocol.NewError(protocol.CategoryOperational, session.CodeStateConflict,
			"Session state revision conflict", protocol.Object{"reasonCode": "REVISION_MISMATCH"})
	}
	if running, ok := next.(*session.RunningState); ok {
		f.casPayloads = append(f.casPayloads, running.ActiveRound)
	}
	f.states[next.Identity().ID] = next
	return nil
}

// fakeRuntime 是 Round lifecycle 的运行实例事实端口。
type fakeRuntime struct {
	healthyErr  error
	gone        bool
	goneErr     error
	healthCalls int
	goneCalls   int
}

// EnsureHealthy 见 Runtime。
func (f *fakeRuntime) EnsureHealthy(context.Context, string) error {
	f.healthCalls++
	return f.healthyErr
}

// ProvenGone 见 Runtime。
func (f *fakeRuntime) ProvenGone(context.Context, session.CurrentRun) (bool, error) {
	f.goneCalls++
	return f.gone, f.goneErr
}

// fakeTargets 是可控的 ambient 目标解析端口。
//
// Resolve 直接从内存 state 仓库读最新快照（而不是构造时捕获的那一份）：Round 生命周期会多次 CAS
// activeRound，指向旧快照会让 status/list 看到与 durable state 不一致的指针。
type fakeTargets struct {
	states         *fakeStates
	sessionID      string
	resolveErr     error
	reconcileErr   error
	reconciled     bool
	pending        int
	pendingCalls   int
	reconcileCalls int
	resolveCalls   int
}

// Resolve 见 Targets。
func (f *fakeTargets) Resolve() (*session.Target, error) {
	f.resolveCalls++
	if f.resolveErr != nil {
		return nil, f.resolveErr
	}
	state := f.states.states[f.sessionID]
	if state == nil {
		return nil, sessionNotFoundError(f.sessionID)
	}
	return &session.Target{State: state, Selector: f.sessionID, Source: session.TargetSourceEnvironment}, nil
}

// Reconcile 见 Targets。
func (f *fakeTargets) Reconcile(string) (bool, error) {
	f.reconcileCalls++
	if f.reconcileErr != nil {
		return false, f.reconcileErr
	}
	return f.reconciled, nil
}

// PendingInvolves 见 Targets。
func (f *fakeTargets) PendingInvolves(string) (bool, error) {
	f.pendingCalls++
	return f.pendingCalls <= f.pending, nil
}

// fakeMaterializer 记录物化调用顺序并支持失败注入。
type fakeMaterializer struct {
	calls          []string
	reconcileErr   error
	materializeErr error
	rebuildErr     error
	rebuild        materialize.RebuildResult
	inputs         []materialize.Input
	// advance 在成功路径上模拟“read-back 通过、materialized 推进”。nil 表示只记录调用。
	advance func(input materialize.Input) error
	// Record 相关调用与失败注入。
	recordInputs         []materialize.RecordInput
	begunRounds          []string
	resumedRounds        []string
	recordRevisions      materialize.RecordStartRevisions
	recordPrepare        func(input materialize.RecordInput) (materialize.RecordStartRevisions, error)
	recordPrepareErr     error
	recordResumeErr      error
	recordBeginErr       error
	recordReconcileErr   error
	recordMaterializeErr error
	recordClearErr       error
	recordDeferErr       error
	// recordAdvance 在 Record 成功路径上推进 Record HEAD（materialized 或 idle）。
	recordAdvance func(input materialize.RecordInput, roundID string, materialize bool) error
	// recordClear 在成功路径上把 Record HEAD 恢复 idle。
	recordClear func(input materialize.RecordInput) error
	// recordDefer 在成功路径上写 Session recordCleanupPending 并清 Record HEAD。
	recordDefer func(input materialize.RecordInput) error
}

// ReconcileRunningMutation 见 Materializer。
func (f *fakeMaterializer) ReconcileRunningMutation(_ context.Context, input materialize.Input) error {
	f.calls = append(f.calls, "reconcile")
	f.inputs = append(f.inputs, input)
	if f.reconcileErr != nil {
		return f.reconcileErr
	}
	if f.advance != nil {
		return f.advance(input)
	}
	return nil
}

// MaterializeSessionDesired 见 Materializer。
func (f *fakeMaterializer) MaterializeSessionDesired(_ context.Context, input materialize.Input) error {
	f.calls = append(f.calls, "materialize")
	f.inputs = append(f.inputs, input)
	if f.materializeErr != nil {
		return f.materializeErr
	}
	if f.advance != nil {
		return f.advance(input)
	}
	return nil
}

// Rebuild 见 Materializer。
func (f *fakeMaterializer) Rebuild(_ context.Context, input materialize.Input) (materialize.RebuildResult, error) {
	f.calls = append(f.calls, "rebuild")
	f.inputs = append(f.inputs, input)
	return f.rebuild, f.rebuildErr
}

// PrepareRecordStart 见 Materializer。
func (f *fakeMaterializer) PrepareRecordStart(
	_ context.Context, input materialize.RecordInput,
) (materialize.RecordStartRevisions, error) {
	f.calls = append(f.calls, "prepare-record")
	f.recordInputs = append(f.recordInputs, input)
	if f.recordPrepareErr != nil {
		return materialize.RecordStartRevisions{}, f.recordPrepareErr
	}
	if f.recordPrepare != nil {
		return f.recordPrepare(input)
	}
	return f.recordRevisions, nil
}

// ResumeRecordStart 见 Materializer。
func (f *fakeMaterializer) ResumeRecordStart(
	_ context.Context, input materialize.RecordInput, resumeRoundID string,
) (materialize.RecordStartRevisions, error) {
	f.calls = append(f.calls, "resume-record")
	f.recordInputs = append(f.recordInputs, input)
	f.resumedRounds = append(f.resumedRounds, resumeRoundID)
	if f.recordResumeErr != nil {
		return materialize.RecordStartRevisions{}, f.recordResumeErr
	}
	if f.recordPrepare != nil {
		return f.recordPrepare(input)
	}
	return f.recordRevisions, nil
}

// BeginRecordRound 见 Materializer。
func (f *fakeMaterializer) BeginRecordRound(
	_ context.Context, input materialize.RecordInput, roundID string,
) error {
	f.calls = append(f.calls, "begin-record")
	f.recordInputs = append(f.recordInputs, input)
	f.begunRounds = append(f.begunRounds, roundID)
	if f.recordBeginErr != nil {
		return f.recordBeginErr
	}
	if f.recordAdvance == nil {
		return nil
	}
	return f.recordAdvance(input, roundID, false)
}

// ReconcileRecordMutation 见 Materializer。
func (f *fakeMaterializer) ReconcileRecordMutation(_ context.Context, input materialize.RecordInput) error {
	f.calls = append(f.calls, "reconcile-record")
	f.recordInputs = append(f.recordInputs, input)
	if f.recordReconcileErr != nil {
		return f.recordReconcileErr
	}
	if f.recordAdvance == nil {
		return nil
	}
	return f.recordAdvance(input, "", true)
}

// MaterializeRecordDesired 见 Materializer。
func (f *fakeMaterializer) MaterializeRecordDesired(_ context.Context, input materialize.RecordInput) error {
	f.calls = append(f.calls, "materialize-record")
	f.recordInputs = append(f.recordInputs, input)
	if f.recordMaterializeErr != nil {
		return f.recordMaterializeErr
	}
	if f.recordAdvance == nil {
		return nil
	}
	return f.recordAdvance(input, "", true)
}

// ClearRecordActive 见 Materializer。
func (f *fakeMaterializer) ClearRecordActive(_ context.Context, input materialize.RecordInput) error {
	f.calls = append(f.calls, "clear-record")
	f.recordInputs = append(f.recordInputs, input)
	if f.recordClearErr != nil {
		return f.recordClearErr
	}
	if f.recordClear != nil {
		return f.recordClear(input)
	}
	return nil
}

// DeferRecordActiveCleanup 见 Materializer。
func (f *fakeMaterializer) DeferRecordActiveCleanup(_ context.Context, input materialize.RecordInput) error {
	f.calls = append(f.calls, "defer-record")
	f.recordInputs = append(f.recordInputs, input)
	if f.recordDeferErr != nil {
		return f.recordDeferErr
	}
	if f.recordDefer != nil {
		return f.recordDefer(input)
	}
	return nil
}

// fakeLocks 是内存锁端口，并支持“释放失败”注入。
//
// 真实的目录锁需要进程 birth identity（/bin/ps），用例层测试不依赖它；锁语义本身由
// internal/storage/lock 与 session 集成用例覆盖。store 也接收同一个端口，因此 HEAD 发布前后的
// assertOwned 检查仍然会执行。
type fakeLocks struct {
	releaseFail bool
	assert      func() error
	acquires    int
	handles     []*lock.Handle
}

// Acquire 见 Locks。
func (f *fakeLocks) Acquire(
	resource storage.LockResource,
	operation lock.Operation,
	operationID string,
) (*lock.Handle, error) {
	f.acquires++
	handle := &lock.Handle{
		Resource: resource, Operation: operation, OperationID: operationID,
		OwnerToken: "60000000-0000-4000-8000-0000000000cc",
	}
	f.handles = append(f.handles, handle)
	return handle, nil
}

// AssertOwned 见 Locks。
func (f *fakeLocks) AssertOwned(*lock.Handle) error {
	if f.assert != nil {
		return f.assert()
	}
	return nil
}

// Release 见 Locks。
func (f *fakeLocks) Release(*lock.Handle) lock.ReleaseResult {
	if f.releaseFail {
		return lock.ReleaseResult{Released: false, Reason: "IO_FAILED"}
	}
	return lock.ReleaseResult{Released: true}
}

// fakeFiles 是内存 InputFiles。
type fakeFiles struct {
	files map[string]string
	calls int
}

// Read 见 InputFiles。
func (f *fakeFiles) Read(path string, maximum int) ([]byte, error) {
	f.calls++
	content, ok := f.files[path]
	if !ok {
		return nil, fileUnreadableError("file", "not-found")
	}
	if len(content) > maximum {
		return nil, ErrInputFileTooLarge
	}
	return []byte(content), nil
}

// sequenceUUIDs 生成确定但互不相同的 UUID v4。
//
// Round 生命周期需要多次分配 operation ID 与 round ID；固定返回同一个 UUID 会制造真实的
// ROUND_ALREADY_EXISTS 冲突，掩盖被测状态机。
func sequenceUUIDs() func() (string, error) {
	next := 0
	return func() (string, error) {
		next++
		return fmt.Sprintf("10000000-0000-4000-8000-%012d", next), nil
	}
}

// harness 是一次定义命令用例测试的装配。
type harness struct {
	t            *testing.T
	paths        storage.Paths
	locker       *fakeLocks
	store        *store.Store
	states       *fakeStates
	targets      *fakeTargets
	materializer *fakeMaterializer
	runtime      *fakeRuntime
	files        *fakeFiles
	useCase      *UseCase
}

// newHarness 在临时 HOME 下用真实 store 与真实目录锁构造用例。
func newHarness(t *testing.T, state session.State) *harness {
	t.Helper()
	paths, err := storage.NewPaths(t.TempDir())
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	locker := &fakeLocks{}
	configStore, err := store.New(store.Options{Paths: paths, Locks: locker})
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	// Record 定义要求 Session 目录已经存在：真实流程里它由 `session new` 发布。
	if err := paths.EnsureRoot(); err != nil {
		t.Fatalf("ensure root: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(paths.SessionsRoot()); err != nil {
		t.Fatalf("ensure sessions root: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(filepath.Join(paths.SessionsRoot(), state.Identity().ID)); err != nil {
		t.Fatalf("ensure session directory: %v", err)
	}
	// 真实 Session 在 `session new` 时就已经发布初始 canonical 状态；harness 必须一致，否则 Session
	// HEAD 相关的收敛路径（recordCleanupPending、Record 物化）会走成“旧 Session 没有 HEAD”。
	publishLock, err := locker.Acquire(storage.SessionLockResource(state.Identity().ID),
		lock.OperationSessionNew, testOperationID)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := configStore.EnsureSessionInitialized(state.Identity().ID, testOperationID,
		"2026-01-01T00:00:00.000Z", publishLock); err != nil {
		t.Fatalf("EnsureSessionInitialized: %v", err)
	}
	_ = locker.Release(publishLock)
	// 初始化不属于被测命令的锁定行为：计数从 0 开始。
	locker.acquires = 0
	locker.handles = nil
	states := &fakeStates{states: map[string]session.State{state.Identity().ID: state}}
	targets := &fakeTargets{states: states, sessionID: state.Identity().ID}
	materializer := &fakeMaterializer{}
	runtime := &fakeRuntime{}
	h := &harness{
		t: t, paths: paths, locker: locker, store: configStore,
		states: states, targets: targets, materializer: materializer, runtime: runtime,
		files: &fakeFiles{files: map[string]string{}},
	}
	// Record 成功路径必须模拟 HEAD 的真实推进（fence → materialized → idle / cleanup marker），否则
	// 后续的对齐校验与只读投影会看到半个状态。
	materializer.recordPrepare = func(input materialize.RecordInput) (materialize.RecordStartRevisions, error) {
		session, err := configStore.ReadSessionCurrent(input.SessionID)
		if err != nil {
			return materialize.RecordStartRevisions{}, err
		}
		record, err := configStore.ReadRecordCurrent(input.SessionID, input.RecordName)
		if err != nil {
			return materialize.RecordStartRevisions{}, err
		}
		if record == nil {
			return materialize.RecordStartRevisions{}, recordNotFoundError(input.RecordName)
		}
		return materialize.RecordStartRevisions{
			SessionRevision:      session.Desired.RulesRevision,
			RecordRevision:       record.Head.Desired.RulesRevision,
			RecordValuesRevision: record.Head.Desired.ValuesRevision,
		}, nil
	}
	materializer.recordAdvance = func(input materialize.RecordInput, roundID string, _ bool) error {
		current, err := configStore.ReadRecordCurrent(input.SessionID, input.RecordName)
		if err != nil || current == nil {
			return err
		}
		head := current.Head
		if roundID != "" {
			head.ActiveRound = &store.RecordActiveRound{RoundID: roundID}
		}
		if head.ActiveRound == nil {
			return nil
		}
		materialized := head.Desired
		head.ActiveRound.Materialized = &materialized
		return configStore.PublishRecordHead(input.SessionID, input.RecordName, head, input.Lock)
	}
	materializer.recordClear = func(input materialize.RecordInput) error {
		current, err := configStore.ReadRecordCurrent(input.SessionID, input.RecordName)
		if err != nil || current == nil {
			return err
		}
		head := current.Head
		head.ActiveRound = nil
		return configStore.PublishRecordHead(input.SessionID, input.RecordName, head, input.Lock)
	}
	materializer.recordDefer = func(input materialize.RecordInput) error {
		session, err := configStore.ReadSessionCurrent(input.SessionID)
		if err != nil {
			return err
		}
		head := session.Head
		head.RecordCleanupPending = true
		if err := configStore.PublishSessionHead(input.SessionID, head, input.Lock); err != nil {
			return err
		}
		return materializer.recordClear(input)
	}
	// 成功路径必须模拟“read-back 通过 → materialized 推进”，否则后续只读命令会一直看到 pending。
	materializer.advance = func(input materialize.Input) error {
		current, err := configStore.ReadSessionCurrent(input.SessionID)
		if err != nil {
			return err
		}
		if !current.HasHead {
			// 检查点 1 的旧 Session 还没有 HEAD：reconcile 只校验基线，不发布任何组合。
			return nil
		}
		head := current.Head
		head.Materialized = &head.Desired
		return configStore.PublishSessionHead(input.SessionID, head, input.Lock)
	}
	useCase, err := New(Deps{
		States:       states,
		Locks:        h.locker,
		Store:        configStore,
		Materializer: materializer,
		Runtime:      runtime,
		Targets:      targets,
		Clock:        session.SystemClock{},
		NewUUID:      sequenceUUIDs(),
		Files:        h.files,
		Limits:       DefaultLimits(),
	})
	if err != nil {
		t.Fatalf("definition.New: %v", err)
	}
	h.useCase = useCase
	return h
}

// useCaseWithFiles 用指定文件端口重建用例（用于覆盖真实 OSFiles）。
func (h *harness) useCaseWithFiles(files InputFiles) *UseCase {
	h.t.Helper()
	useCase, err := New(Deps{
		States: h.states, Locks: h.locker, Store: h.store, Materializer: h.materializer,
		Runtime: h.runtime, Targets: h.targets, Clock: session.SystemClock{},
		NewUUID: sequenceUUIDs(), Files: files,
		Limits: DefaultLimits(),
	})
	if err != nil {
		h.t.Fatalf("definition.New: %v", err)
	}
	return useCase
}

// runningState 构造一个最小的 running state。
//
// 它只填本包会读的字段：durable schema 的完整校验属于 internal/session；这里注入的是“已经通过
// 仓库校验的 state”的内存投影。
func runningState() *session.RunningState {
	return &session.RunningState{
		Meta: session.Meta{
			SchemaVersion: 1, Revision: 1, ID: testSessionID, Name: "ios-login",
			Kind: "managed", CreationOperationID: testOperationID,
		},
		Status:      session.StatusRunning,
		CurrentRun:  session.CurrentRun{Proxy: session.ProxyAddress{Port: testPort}},
		ActiveRound: nil,
	}
}

// stoppedState 构造一个最小的 stopped state。
func stoppedState() *session.StoppedState {
	return &session.StoppedState{
		Meta: session.Meta{
			SchemaVersion: 1, Revision: 2, ID: testSessionID, Name: "ios-login",
			Kind: "managed", CreationOperationID: testOperationID,
		},
		Status:      session.StatusStopped,
		ActiveRound: nil,
	}
}

// activeRoundState 构造一个带非 null activeRound 的 running state。
//
// record start 尚未实现，测试直接在内存 state 上放一个 active phase 的 Round。
func activeRoundState() *session.RunningState {
	state := runningState()
	state.ActiveRound = &session.ActiveRound{
		RoundID:    "33333333-3333-4333-8333-333333333333",
		RecordName: "login",
		Generation: 1,
		Phase:      session.RoundPhaseActive,
	}
	return state
}

// setState 替换当前目标 state。
func (h *harness) setState(state session.State) {
	h.states.states[state.Identity().ID] = state
}

// currentState 返回内存中最新的目标 state。
func (h *harness) currentState() session.State {
	return h.states.states[testSessionID]
}

// mustCreateRecord 直接通过 store 创建一个 Record 定义。
func (h *harness) mustCreateRecord(name string) {
	h.t.Helper()
	handle, err := h.locker.Acquire(storage.SessionLockResource(testSessionID),
		lock.OperationRecordMutate, testOperationID)
	if err != nil {
		h.t.Fatalf("Acquire: %v", err)
	}
	defer func() { _ = h.locker.Release(handle) }()
	if _, err := h.store.CreateRecordDefinition(testSessionID, name, testOperationID,
		"2026-01-01T00:00:00.000Z", handle); err != nil {
		h.t.Fatalf("CreateRecordDefinition(%s): %v", name, err)
	}
}

// mustActivateRecord 把 Record Rule HEAD 指向给定 Round（模拟本轮已 begin）。
//
// 它只写 canonical HEAD，不接触 Whistle：本包测试用 fake 物化器覆盖 Whistle 交互，读路径与 mutation
// 准入只依赖“HEAD 与 Session 指针指向同一轮”这一 durable 事实。
func (h *harness) mustActivateRecord(name, roundID string) {
	h.t.Helper()
	h.withLock(lock.OperationRecordMutate, func(handle *lock.Handle) {
		current, err := h.store.ReadRecordCurrent(testSessionID, name)
		if err != nil || current == nil {
			h.t.Fatalf("ReadRecordCurrent(%s) = %+v, %v", name, current, err)
		}
		head := current.Head
		materialized := head.Desired
		head.ActiveRound = &store.RecordActiveRound{RoundID: roundID, Materialized: &materialized}
		if err := h.store.PublishRecordHead(testSessionID, name, head, handle); err != nil {
			h.t.Fatalf("PublishRecordHead(%s): %v", name, err)
		}
	})
}

// activeRoundIDOf 返回当前目标 state 上的 open Round ID。
func activeRoundIDOf(t *testing.T, h *harness) string {
	t.Helper()
	running, ok := h.currentState().(*session.RunningState)
	if !ok || running.ActiveRound == nil {
		t.Fatalf("state has no open Round: %T", h.currentState())
	}
	return running.ActiveRound.RoundID
}

// seedRawHead 把手工构造的 HEAD 文档直接写到 canonical 路径。
//
// PublishSessionHead/PublishRecordHead 会立即完成“能完成的” Value 退役义务（写盘、删快照、再写回不带
// 标记的 HEAD），因此无法用它摆出“标记已落盘、删除还没开始”的崩溃窗口。用例如需要这个现场，就按
// store 的 wire 形状直接落盘；recordName 为空表示 Session scope。
func (h *harness) seedRawHead(recordName, document string) {
	h.t.Helper()
	directory := filepath.Join(h.paths.SessionsRoot(), testSessionID, "rules")
	if recordName != "" {
		directory = filepath.Join(h.paths.SessionsRoot(), testSessionID, "records", recordName, "rules")
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		h.t.Fatalf("mkdir head directory: %v", err)
	}
	if err := storage.AtomicWritePrivateFile(filepath.Join(directory, "head.json"), []byte(document)); err != nil {
		h.t.Fatalf("write head: %v", err)
	}
}

// withLock 在 Session 锁内执行一次 store 操作（用于准备 canonical 状态）。
func (h *harness) withLock(operation lock.Operation, action func(handle *lock.Handle)) {
	h.t.Helper()
	handle, err := h.locker.Acquire(storage.SessionLockResource(testSessionID), operation, testOperationID)
	if err != nil {
		h.t.Fatalf("Acquire: %v", err)
	}
	defer func() { _ = h.locker.Release(handle) }()
	action(handle)
}

// assertCode 断言错误携带稳定 code。
func assertCode(t *testing.T, err error, code string) {
	t.Helper()
	typed := protocol.FromError(err)
	if typed == nil || typed.Code != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}

// assertDetail 断言错误 details 的一个字段。
func assertDetail(t *testing.T, err error, key string, want any) {
	t.Helper()
	typed := protocol.FromError(err)
	if typed == nil {
		t.Fatalf("error = %v, want a typed protocol error", err)
	}
	if got := typed.Details[key]; got != want {
		t.Fatalf("details[%q] = %v, want %v (%v)", key, got, want, typed)
	}
}

// countCalls 统计物化调用次数。
func (h *harness) countCalls(name string) int {
	total := 0
	for _, call := range h.materializer.calls {
		if call == name {
			total++
		}
	}
	return total
}

// requireNoMaterialization 断言本次操作完全没有访问 Whistle 路径。
func (h *harness) requireNoMaterialization() {
	h.t.Helper()
	if len(h.materializer.calls) != 0 {
		h.t.Fatalf("materializer calls = %v, want none", h.materializer.calls)
	}
}

// osFile 写一个真实临时文件并返回路径。
func osFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "input.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	return path
}
