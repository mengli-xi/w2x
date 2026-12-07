package materialize

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/config/managed"
	"w2x/internal/config/rules"
	"w2x/internal/config/store"
	"w2x/internal/config/values"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/control"
)

const (
	testCreatedAt   = "2026-01-01T00:00:00.000Z"
	testOperationID = "11111111-1111-4111-8111-111111111111"
	testSessionID   = "22222222-2222-4222-8222-222222222222"
	testPort        = 8899
)

// fakeLists 是 ManagedLists 的内存实现，用来精确模拟 Whistle 的正文/selected/顺序。
type fakeLists struct {
	order               []string
	bodies              map[string]string
	selected            map[string]bool
	backRulesFirst      bool
	allowMultipleChoice bool
	writes              int
	moveCalls           int
	// dropWrites 模拟“Whistle 接受请求但没有真正保存正文”的畸形 read-back 场景。
	dropWrites bool
	// writeErr/moveErr 注入 Whistle 端口失败，用于覆盖 Round 物化的每个失败点。
	writeErr error
	moveErr  error
}

// newFakeLists 构造“fresh storage”状态：只有 Default，且优先级设置正常。
func newFakeLists() *fakeLists {
	return &fakeLists{
		order:               []string{control.DefaultListName},
		bodies:              map[string]string{},
		selected:            map[string]bool{},
		allowMultipleChoice: true,
	}
}

// snapshot 生成一次读回快照。
func (f *fakeLists) snapshot() control.ManagedLists {
	bodies := make(map[string]string, len(f.bodies))
	for name, body := range f.bodies {
		bodies[name] = body
	}
	selected := make(map[string]bool, len(f.selected)+1)
	for name, value := range f.selected {
		selected[name] = value
	}
	selected[control.DefaultListName] = true
	order := append([]string(nil), f.order...)
	return control.ManagedLists{
		Order:               order,
		Bodies:              bodies,
		Selected:            selected,
		BackRulesFirst:      f.backRulesFirst,
		AllowMultipleChoice: f.allowMultipleChoice,
	}
}

// Read 见 ManagedLists。
func (f *fakeLists) Read(context.Context, int) (control.ManagedLists, error) {
	return f.snapshot(), nil
}

// Write 见 ManagedLists。
func (f *fakeLists) Write(_ context.Context, _ int, name, value string, selected bool) (control.ManagedLists, error) {
	f.writes++
	if f.writeErr != nil {
		return control.ManagedLists{}, f.writeErr
	}
	if f.dropWrites {
		return f.snapshot(), nil
	}
	if _, present := f.bodies[name]; !present {
		f.order = append(f.order, name)
	}
	f.bodies[name] = value
	f.selected[name] = selected
	return f.snapshot(), nil
}

// MoveBefore 见 ManagedLists。
func (f *fakeLists) MoveBefore(_ context.Context, _ int, name, target string) (control.ManagedLists, error) {
	f.moveCalls++
	if f.moveErr != nil {
		return control.ManagedLists{}, f.moveErr
	}
	from, to := -1, -1
	for index, item := range f.order {
		if item == name {
			from = index
		}
		if item == target {
			to = index
		}
	}
	if from < 0 || to < 0 || from < to {
		return f.snapshot(), nil
	}
	reordered := make([]string, 0, len(f.order))
	reordered = append(reordered, f.order[:to]...)
	reordered = append(reordered, name)
	for _, item := range f.order {
		if item != name {
			reordered = append(reordered, item)
		}
	}
	f.order = dedupe(reordered)
	return f.snapshot(), nil
}

// dedupe 去掉重复项（MoveBefore 的朴素实现会产生重复）。
func dedupe(items []string) []string {
	seen := map[string]struct{}{}
	result := make([]string, 0, len(items))
	for _, item := range items {
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		result = append(result, item)
	}
	return result
}

// tamper 直接改 written 正文，模拟外部 drift。
func (f *fakeLists) tamper(name, body string, selected bool) {
	if _, present := f.bodies[name]; !present {
		f.order = append(f.order, name)
	}
	f.bodies[name] = body
	f.selected[name] = selected
}

// 环境以下。
type env struct {
	t      *testing.T
	store  *store.Store
	lists  *fakeLists
	m      *Materializer
	handle *lock.Handle
	// lockScript 是 store 使用的锁复核端口；failAt 用来把某个写盘步骤钉成失败点。
	lockScript *failingLocks
	// release 在失败注入之后恢复端口，模拟下一次重试时外部依赖已恢复。
	release func()
}

// newEnv 建立临时 store + 内存 managed list 端口。
func newEnv(t *testing.T) *env {
	t.Helper()
	script := &failingLocks{}
	env := newEnvWithLocks(t, script)
	env.lockScript = script
	return env
}

// newEnvWithLocks 用指定锁端口建立环境（用于注入 HEAD 发布失败）。
func newEnvWithLocks(t *testing.T, locks store.LockAsserter) *env {
	t.Helper()
	paths, err := storage.NewPaths(t.TempDir())
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	repo, err := store.New(store.Options{Paths: paths, Locks: locks})
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	lists := newFakeLists()
	m, err := New(Deps{Store: repo, Lists: lists, Clock: session.SystemClock{}})
	if err != nil {
		t.Fatalf("materialize.New: %v", err)
	}
	if err := paths.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(paths.SessionsRoot()); err != nil {
		t.Fatalf("EnsurePrivateChildDirectory: %v", err)
	}
	if err := os.Mkdir(filepath.Join(paths.SessionsRoot(), testSessionID), storage.PrivateDirectoryMode); err != nil {
		t.Fatalf("mkdir session: %v", err)
	}
	return &env{
		t:      t,
		store:  repo,
		lists:  lists,
		m:      m,
		handle: &lock.Handle{Resource: storage.SessionLockResource(testSessionID), OperationID: testOperationID},
	}
}

// allowAllLocks 是“锁始终属于本次调用”的端口。
type allowAllLocks struct{}

// AssertOwned 总是成功。
func (allowAllLocks) AssertOwned(*lock.Handle) error { return nil }

// failingLocks 在第 failAt 次 AssertOwned 上失败一次，之后恢复成功。
//
// 用来把“HEAD 已 durable、后续 effect 未完成”的崩溃点逐个钉到具体写盘步骤上。
type failingLocks struct {
	failAt int
	calls  int
}

// AssertOwned 见 store.LockAsserter。
func (l *failingLocks) AssertOwned(*lock.Handle) error {
	l.calls++
	if l.calls == l.failAt {
		return protocol.NewError(protocol.CategoryOperational, "SESSION_LOCK_LOST",
			"Session mutation lock ownership was lost", protocol.Object{"reasonCode": "OWNER_MISMATCH"})
	}
	return nil
}

// input 返回一次物化输入。
func (e *env) input() Input {
	return Input{SessionID: testSessionID, Port: testPort, OperationID: testOperationID, Lock: e.handle}
}

// initialize 发布初始 canonical 状态并 bootstrap。
func (e *env) initialize() {
	e.t.Helper()
	if err := e.store.EnsureSessionInitialized(testSessionID, testOperationID, testCreatedAt, e.handle); err != nil {
		e.t.Fatalf("EnsureSessionInitialized: %v", err)
	}
	if err := e.m.Bootstrap(context.Background(), e.input()); err != nil {
		e.t.Fatalf("Bootstrap: %v", err)
	}
}

// appendRule 追加一条 Session Rule（离线修改）。
func (e *env) appendRule(name, value string) {
	e.t.Helper()
	set, err := rules.NewSet([]rules.Rule{{Name: name, Value: value}})
	if err != nil {
		e.t.Fatalf("rules.NewSet: %v", err)
	}
	if _, err := e.store.AppendSessionRules(testSessionID, set,
		store.RevisionMeta{Operation: store.OperationAdd, OperationID: testOperationID, CreatedAt: testCreatedAt},
		e.handle); err != nil {
		e.t.Fatalf("AppendSessionRules: %v", err)
	}
}

// appendValue 追加一条 Session Value（离线修改）。
func (e *env) appendValue(name, content string) {
	e.t.Helper()
	set, err := values.NewSet([]values.Source{{Name: name, Value: content, UpdatedAt: testCreatedAt}})
	if err != nil {
		e.t.Fatalf("values.NewSet: %v", err)
	}
	if _, err := e.store.AppendSessionValues(testSessionID, set, store.RevisionMeta{
		Operation:   store.OperationUpdate,
		OperationID: testOperationID,
		CreatedAt:   testCreatedAt,
	}, e.handle); err != nil {
		e.t.Fatalf("AppendSessionValues: %v", err)
	}
}

// current 读取当前 canonical 组合。
func (e *env) current() *store.SessionCurrent {
	e.t.Helper()
	current, err := e.store.ReadSessionCurrent(testSessionID)
	if err != nil {
		e.t.Fatalf("ReadSessionCurrent: %v", err)
	}
	return current
}

// assertBody 断言 fake Whistle 上的 Session 正文。
func (e *env) assertBody(expected string) {
	e.t.Helper()
	if got := e.lists.bodies[control.ManagedSessionListName]; got != expected {
		e.t.Fatalf("session body = %q, want %q", got, expected)
	}
	if !e.lists.selected[control.ManagedSessionListName] {
		e.t.Fatal("session list is not selected")
	}
}

// assertCode 断言错误 code。
func assertCode(t *testing.T, err error, code string) {
	t.Helper()
	typed := protocol.FromError(err)
	if typed == nil || typed.Code != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}

// TestBootstrapWritesBaselineAndClearsRecordList 覆盖 `session new` 的物化。
func TestBootstrapWritesBaselineAndClearsRecordList(t *testing.T) {
	e := newEnv(t)
	e.initialize()
	if got := e.lists.bodies[control.ManagedSessionListName]; got != control.HTTPSInterceptBaseline {
		t.Fatalf("session body = %q", got)
	}
	record := e.lists.bodies[control.ManagedRecordActiveListName]
	if record != "" || e.lists.selected[control.ManagedRecordActiveListName] {
		t.Fatalf("record list = %q selected=%v", record, e.lists.selected[control.ManagedRecordActiveListName])
	}
	current := e.current()
	if current.Head.Materialized == nil || !current.Head.Desired.Equal(*current.Head.Materialized) {
		t.Fatalf("head = %+v", current.Head)
	}
}

// TestBootstrapRequiresCanonicalHead 覆盖“没有 HEAD 就不能物化”的边界。
func TestBootstrapRequiresCanonicalHead(t *testing.T) {
	e := newEnv(t)
	err := e.m.Bootstrap(context.Background(), e.input())
	if err == nil {
		t.Fatal("bootstrap succeeded without canonical head")
	}
	assertCode(t, err, store.CodeCanonicalStateInvalid)
}

// TestReconcileStartLegacySessionChecksBaselineOnly 覆盖检查点 1 旧 Session（没有 Rule HEAD）。
func TestReconcileStartLegacySessionChecksBaselineOnly(t *testing.T) {
	e := newEnv(t)
	// 旧 Session：只有握手写入的基线，没有 rules/HEAD。
	e.lists.tamper(control.ManagedSessionListName, control.HTTPSInterceptBaseline, true)
	if err := e.m.ReconcileStart(context.Background(), e.input()); err != nil {
		t.Fatalf("ReconcileStart: %v", err)
	}
	current := e.current()
	if current.HasHead {
		t.Fatal("legacy session must not get a HEAD before the first configuration change")
	}
}

// TestReconcileStartLegacySessionDriftIsReported 覆盖旧 Session 正文不符。
func TestReconcileStartLegacySessionDriftIsReported(t *testing.T) {
	e := newEnv(t)
	e.lists.tamper(control.ManagedSessionListName, control.HTTPSInterceptBaseline+"* statusCode://418\n", true)
	err := e.m.ReconcileStart(context.Background(), e.input())
	if err == nil {
		t.Fatal("drifted legacy session was accepted")
	}
	assertCode(t, err, CodeArtifactDrift)
}

// TestReconcileStartWritesKnownPendingDesired 覆盖“actual 等于旧 materialized”的 known pending。
func TestReconcileStartWritesKnownPendingDesired(t *testing.T) {
	e := newEnv(t)
	e.initialize()
	e.appendRule("mock-login", "* statusCode://418")
	before := e.lists.writes
	if err := e.m.ReconcileStart(context.Background(), e.input()); err != nil {
		t.Fatalf("ReconcileStart: %v", err)
	}
	if e.lists.writes != before+1 {
		t.Fatalf("writes = %d, want one session-list write", e.lists.writes-before)
	}
	current := e.current()
	expected, err := renderCurrent(current)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	e.assertBody(expected)
	if current.Head.Materialized == nil || !current.Head.Desired.Equal(*current.Head.Materialized) {
		t.Fatalf("head = %+v", current.Head)
	}
}

// TestReconcileStartAdvancesWithoutRewrite 覆盖“actual 已等于 desired”。
func TestReconcileStartAdvancesWithoutRewrite(t *testing.T) {
	e := newEnv(t)
	e.initialize()
	e.appendRule("mock-login", "* statusCode://418")
	// 模拟“Whistle 已写成功但 HEAD 还没推进”的崩溃窗口：手工把正文写成 desired 渲染。
	current := e.current()
	expected, err := renderCurrent(current)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	e.lists.tamper(control.ManagedSessionListName, expected, true)
	before := e.lists.writes
	if err := e.m.ReconcileStart(context.Background(), e.input()); err != nil {
		t.Fatalf("ReconcileStart: %v", err)
	}
	if e.lists.writes != before {
		t.Fatalf("reconcile rewrote an already correct list: %d writes", e.lists.writes-before)
	}
	current = e.current()
	if current.Head.Materialized == nil || !current.Head.Desired.Equal(*current.Head.Materialized) {
		t.Fatalf("head = %+v", current.Head)
	}
}

// TestReconcileStartReportsDrift 覆盖第三种正文。
func TestReconcileStartReportsDrift(t *testing.T) {
	e := newEnv(t)
	e.initialize()
	e.appendRule("mock-login", "* statusCode://418")
	e.lists.tamper(control.ManagedSessionListName, "* statusCode://500\n", true)
	err := e.m.ReconcileStart(context.Background(), e.input())
	if err == nil {
		t.Fatal("drift was not reported")
	}
	assertCode(t, err, CodeArtifactDrift)
	typed := protocol.FromError(err)
	if typed.Details["artifact"] != artifactSessionList {
		t.Fatalf("details = %v", typed.Details)
	}
}

// TestReconcileStartRejectsUnexpectedRecordList 覆盖“没有 Round 却存在 selected Record list”。
func TestReconcileStartRejectsUnexpectedRecordList(t *testing.T) {
	e := newEnv(t)
	e.initialize()
	e.lists.tamper(control.ManagedRecordActiveListName, "# @w2x:rule name=x\n* statusCode://418\n", true)
	err := e.m.ReconcileStart(context.Background(), e.input())
	if err == nil {
		t.Fatal("unexpected record list was accepted")
	}
	assertCode(t, err, CodeArtifactDrift)
	if protocol.FromError(err).Details["artifact"] != artifactRecordList {
		t.Fatalf("details = %v", protocol.FromError(err).Details)
	}
}

// TestReconcileStartHonoursRecordCleanupPending 覆盖 abort/kill 留下的清理义务。
func TestReconcileStartHonoursRecordCleanupPending(t *testing.T) {
	e := newEnv(t)
	e.initialize()
	current := e.current()
	head := current.Head
	head.RecordCleanupPending = true
	if err := e.store.PublishSessionHead(testSessionID, head, e.handle); err != nil {
		t.Fatalf("PublishSessionHead: %v", err)
	}
	e.lists.tamper(control.ManagedRecordActiveListName, "# @w2x:rule name=x\n* statusCode://418\n", true)
	if err := e.m.ReconcileStart(context.Background(), e.input()); err != nil {
		t.Fatalf("ReconcileStart: %v", err)
	}
	if e.lists.bodies[control.ManagedRecordActiveListName] != "" ||
		e.lists.selected[control.ManagedRecordActiveListName] {
		t.Fatal("record list was not cleared")
	}
	if e.current().Head.RecordCleanupPending {
		t.Fatal("recordCleanupPending was not cleared")
	}
}

// TestReconcileStartRejectsBackRulesFirst 覆盖 R21 capability drift。
func TestReconcileStartRejectsBackRulesFirst(t *testing.T) {
	e := newEnv(t)
	e.initialize()
	e.lists.backRulesFirst = true
	err := e.m.ReconcileStart(context.Background(), e.input())
	if err == nil {
		t.Fatal("backRulesFirst was accepted")
	}
	assertCode(t, err, CodeCapabilityUnavailable)
	if protocol.FromError(err).Details["reasonCode"] != "BACK_RULES_FIRST_ENABLED" {
		t.Fatalf("details = %v", protocol.FromError(err).Details)
	}
}

// TestRebuildWithoutDriftIsVerifyOnly 覆盖 rebuild 的 no-op 路径。
func TestRebuildWithoutDriftIsVerifyOnly(t *testing.T) {
	e := newEnv(t)
	e.initialize()
	before := e.lists.writes
	result, err := e.m.Rebuild(context.Background(), e.input())
	if err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if result.Changed || result.RepairedCount != 0 || result.CheckedCount != 2 {
		t.Fatalf("result = %+v", result)
	}
	if e.lists.writes != before {
		t.Fatalf("rebuild rewrote correct artifacts: %d writes", e.lists.writes-before)
	}
}

// TestRebuildOnlyRewritesDrift 覆盖“只重写 drift 项”。
func TestRebuildOnlyRewritesDrift(t *testing.T) {
	e := newEnv(t)
	e.initialize()
	e.appendRule("mock-login", "* statusCode://418")
	e.lists.tamper(control.ManagedSessionListName, "* statusCode://500\n", true)
	before := e.lists.writes
	result, err := e.m.Rebuild(context.Background(), e.input())
	if err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if !result.Changed || result.RepairedCount != 1 {
		t.Fatalf("result = %+v", result)
	}
	if e.lists.writes != before+1 {
		t.Fatalf("writes = %d, want only the drifted artifact", e.lists.writes-before)
	}
	current := e.current()
	expected, err := renderCurrent(current)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	e.assertBody(expected)
	if current.Head.Materialized == nil || !current.Head.Desired.Equal(*current.Head.Materialized) {
		t.Fatalf("head = %+v", current.Head)
	}
}

// TestRebuildCreatesHeadForLegacySession 覆盖旧 Session 的显式 rebuild。
func TestRebuildCreatesHeadForLegacySession(t *testing.T) {
	e := newEnv(t)
	e.lists.tamper(control.ManagedSessionListName, "* statusCode://500\n", true)
	result, err := e.m.Rebuild(context.Background(), e.input())
	if err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if !result.Changed {
		t.Fatalf("result = %+v", result)
	}
	current := e.current()
	if !current.HasHead {
		t.Fatal("rebuild did not publish a HEAD for the legacy session")
	}
	e.assertBody(control.HTTPSInterceptBaseline)
}

// TestOfflineEditsConvergeWithOneStart 覆盖“stopped 时连续多次离线修改后 start 一次收敛”。
func TestOfflineEditsConvergeWithOneStart(t *testing.T) {
	e := newEnv(t)
	e.initialize()
	e.appendRule("first", "* statusCode://418")
	e.appendValue("body.json", "{\"a\":1}")
	e.appendRule("second", "* statusCode://419")
	current := e.current()
	if current.Head.Materialized == nil || current.Head.Desired.Equal(*current.Head.Materialized) {
		t.Fatalf("offline edits must leave a pending combination: %+v", current.Head)
	}
	before := e.lists.writes
	if err := e.m.ReconcileStart(context.Background(), e.input()); err != nil {
		t.Fatalf("ReconcileStart: %v", err)
	}
	if e.lists.writes != before+1 {
		t.Fatalf("writes = %d, want exactly one session-list write", e.lists.writes-before)
	}
	current = e.current()
	expected, err := renderCurrent(current)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	e.assertBody(expected)
	if current.Head.Materialized == nil || !current.Head.Desired.Equal(*current.Head.Materialized) {
		t.Fatalf("head = %+v", current.Head)
	}
}

// renderCurrent 用 canonical 内容渲染 Session managed list 正文。
func renderCurrent(current *store.SessionCurrent) (string, error) {
	return managed.RenderSessionBody(current.Desired.Rules, current.Desired.Values)
}

// TestMaterializerRequiresDependencies 覆盖构造函数的前置条件。
func TestMaterializerRequiresDependencies(t *testing.T) {
	if _, err := New(Deps{}); err == nil {
		t.Fatal("New accepted empty deps")
	}
	lists := newFakeLists()
	if _, err := New(Deps{Lists: lists}); err == nil {
		t.Fatal("New accepted missing store")
	}
}

// TestReconcileRunningMutationWritesKnownPending 覆盖 running mutation 前的 pending 覆盖。
func TestReconcileRunningMutationWritesKnownPending(t *testing.T) {
	e := newEnv(t)
	e.initialize()
	e.appendRule("mock-login", "* statusCode://418")
	before := e.lists.writes
	if err := e.m.ReconcileRunningMutation(context.Background(), e.input()); err != nil {
		t.Fatalf("ReconcileRunningMutation: %v", err)
	}
	if e.lists.writes != before+1 {
		t.Fatalf("writes = %d, want one pending overwrite", e.lists.writes-before)
	}
	current := e.current()
	expected, err := renderCurrent(current)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	e.assertBody(expected)
	if current.Head.Materialized == nil || !current.Head.Desired.Equal(*current.Head.Materialized) {
		t.Fatalf("head = %+v", current.Head)
	}
	// 第二次调用已经没有 pending：不应再写 Whistle。
	before = e.lists.writes
	if err := e.m.ReconcileRunningMutation(context.Background(), e.input()); err != nil {
		t.Fatalf("ReconcileRunningMutation again: %v", err)
	}
	if e.lists.writes != before {
		t.Fatalf("clean reconcile wrote Whistle %d times", e.lists.writes-before)
	}
}

// TestReconcileRunningMutationReportsDriftWithoutWriting 覆盖 external drift 只报告不修复。
func TestReconcileRunningMutationReportsDriftWithoutWriting(t *testing.T) {
	e := newEnv(t)
	e.initialize()
	e.lists.bodies[control.ManagedSessionListName] = "manual edit"
	before := e.lists.writes
	err := e.m.ReconcileRunningMutation(context.Background(), e.input())
	if err == nil {
		t.Fatal("managed list drift was accepted")
	}
	assertCode(t, err, CodeManagedRulesDirty)
	if e.lists.writes != before {
		t.Fatalf("drift was rewritten by a normal mutation (%d writes)", e.lists.writes-before)
	}
}

// TestReconcileRunningMutationRejectsNonIdleRecordList 覆盖 Record active list 必须 idle。
func TestReconcileRunningMutationRejectsNonIdleRecordList(t *testing.T) {
	e := newEnv(t)
	e.initialize()
	if _, err := e.lists.Write(context.Background(), testPort,
		control.ManagedRecordActiveListName, "# stale\n", true); err != nil {
		t.Fatalf("write record list: %v", err)
	}
	err := e.m.ReconcileRunningMutation(context.Background(), e.input())
	if err == nil {
		t.Fatal("a non-idle Record active list was accepted")
	}
	assertCode(t, err, CodeManagedRulesDirty)
}

// TestMaterializeSessionDesiredAdvancesVerifiedHead 覆盖本地 commit 之后的写入与 read-back。
func TestMaterializeSessionDesiredAdvancesVerifiedHead(t *testing.T) {
	e := newEnv(t)
	e.initialize()
	e.appendRule("mock-login", "* statusCode://418")
	if err := e.m.ReconcileRunningMutation(context.Background(), e.input()); err != nil {
		t.Fatalf("ReconcileRunningMutation: %v", err)
	}
	e.appendRule("ppe", "*/api/* reqHeaders://x-env=ppe")
	before := e.lists.writes
	if err := e.m.MaterializeSessionDesired(context.Background(), e.input()); err != nil {
		t.Fatalf("MaterializeSessionDesired: %v", err)
	}
	if e.lists.writes != before+1 {
		t.Fatalf("writes = %d, want one", e.lists.writes-before)
	}
	current := e.current()
	expected, err := renderCurrent(current)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	e.assertBody(expected)
	if current.Head.Materialized == nil || !current.Head.Desired.Equal(*current.Head.Materialized) {
		t.Fatalf("head = %+v", current.Head)
	}
}

// TestMaterializeSessionDesiredFailsClosedWhenReadBackDiffers 覆盖 read-back 不一致时保留 pending。
func TestMaterializeSessionDesiredFailsClosedWhenReadBackDiffers(t *testing.T) {
	e := newEnv(t)
	e.initialize()
	e.appendRule("mock-login", "* statusCode://418")
	// 写入被接受但正文被外部改回：read-back 必须失败，materialized 不得推进。
	e.lists.dropWrites = true
	err := e.m.MaterializeSessionDesired(context.Background(), e.input())
	if err == nil {
		t.Fatal("a mismatched read-back was accepted")
	}
	assertCode(t, err, CodeEffectUnknown)
	current := e.current()
	if current.Head.Materialized != nil && current.Head.Desired.Equal(*current.Head.Materialized) {
		t.Fatalf("materialized advanced despite failed read-back: %+v", current.Head)
	}
}
