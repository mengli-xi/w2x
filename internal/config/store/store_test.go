package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/config/rules"
	"w2x/internal/config/values"
	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// 固定时间戳与 UUID：store 不做时间推导，测试用常量让所有字节比较可复现。
const (
	testCreatedAt   = "2026-01-01T00:00:00.000Z"
	testOperationID = "11111111-1111-4111-8111-111111111111"
	testSessionID   = "22222222-2222-4222-8222-222222222222"
)

// fakeLocks 是只负责 AssertOwned 的锁端口。
type fakeLocks struct {
	err   error
	calls int
}

// AssertOwned 模拟锁复核。
func (f *fakeLocks) AssertOwned(*lock.Handle) error {
	f.calls++
	return f.err
}

// testEnv 是 store 单测的最小环境。
type testEnv struct {
	t       *testing.T
	paths   storage.Paths
	store   *Store
	locks   *fakeLocks
	handle  *lock.Handle
	session string
}

// newTestEnv 建立临时 go-v1 布局并发布初始 canonical 状态。
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	home := t.TempDir()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	locks := &fakeLocks{}
	repo, err := New(Options{Paths: paths, Locks: locks})
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	handle := &lock.Handle{
		Resource:    storage.SessionLockResource(testSessionID),
		Operation:   lock.OperationRulesMutate,
		OperationID: testOperationID,
		OwnerToken:  "33333333-3333-4333-8333-333333333333",
	}
	env := &testEnv{t: t, paths: paths, store: repo, locks: locks, handle: handle, session: testSessionID}
	env.ensureSessionDirectory()
	return env
}

// ensureSessionDirectory 创建 `sessions/<uuid>`（初始 session.json 由 state 仓库负责，本包不需要）。
func (e *testEnv) ensureSessionDirectory() {
	e.t.Helper()
	if err := e.paths.EnsureRoot(); err != nil {
		e.t.Fatalf("EnsureRoot: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(e.paths.SessionsRoot()); err != nil {
		e.t.Fatalf("EnsurePrivateChildDirectory(sessions): %v", err)
	}
	sessionDirectory := filepath.Join(e.paths.SessionsRoot(), e.session)
	if err := os.Mkdir(sessionDirectory, storage.PrivateDirectoryMode); err != nil && !errors.Is(err, os.ErrExist) {
		e.t.Fatalf("mkdir session: %v", err)
	}
}

// initialize 发布初始 revision 0、空 Value 快照与 HEAD。
func (e *testEnv) initialize() {
	e.t.Helper()
	if err := e.store.EnsureSessionInitialized(e.session, testOperationID, testCreatedAt, e.handle); err != nil {
		e.t.Fatalf("EnsureSessionInitialized: %v", err)
	}
}

// revisionPath 返回 revision 文件路径。
func (e *testEnv) revisionPath(revision int) string {
	e.t.Helper()
	paths, err := e.store.pathsFor(Scope{sessionID: e.session})
	if err != nil {
		e.t.Fatalf("pathsFor: %v", err)
	}
	path, err := paths.revisionFile(revision)
	if err != nil {
		e.t.Fatalf("revisionFile: %v", err)
	}
	return path
}

// snapshotPath 返回 Value 快照路径。
func (e *testEnv) snapshotPath(revision int) string {
	e.t.Helper()
	paths, err := e.store.pathsFor(Scope{sessionID: e.session})
	if err != nil {
		e.t.Fatalf("pathsFor: %v", err)
	}
	path, err := paths.snapshotFile(revision)
	if err != nil {
		e.t.Fatalf("snapshotFile: %v", err)
	}
	return path
}

// headPath 返回 HEAD 路径。
func (e *testEnv) headPath() string {
	e.t.Helper()
	paths, err := e.store.pathsFor(Scope{sessionID: e.session})
	if err != nil {
		e.t.Fatalf("pathsFor: %v", err)
	}
	return paths.headFile
}

// current 读取当前 Session 组合。
func (e *testEnv) current() *SessionCurrent {
	e.t.Helper()
	current, err := e.store.ReadSessionCurrent(e.session)
	if err != nil {
		e.t.Fatalf("ReadSessionCurrent: %v", err)
	}
	return current
}

// valueMeta 返回 Values mutation 的来源事实。
func valueMeta() RevisionMeta {
	return RevisionMeta{Operation: OperationAdd, OperationID: testOperationID, CreatedAt: testCreatedAt}
}

// valueNames 返回 ValueSet 的 logical name 列表。
func valueNames(set values.Set) []string {
	names := make([]string, 0, len(set.Values))
	for _, item := range set.Values {
		names = append(names, item.Name)
	}
	return names
}

// valueSet 建立一条 Value 的 canonical ValueSet。
func valueSet(t *testing.T, name, content string) values.Set {
	t.Helper()
	set, err := values.NewSet([]values.Source{{Name: name, Value: content, UpdatedAt: testCreatedAt}})
	if err != nil {
		t.Fatalf("values.NewSet: %v", err)
	}
	return set
}

// ruleSet 建立一条 Rule 的 canonical RuleSet。
func ruleSet(t *testing.T, name, content string) rules.Set {
	t.Helper()
	set, err := rules.NewSet([]rules.Rule{{Name: name, Value: content}})
	if err != nil {
		t.Fatalf("rules.NewSet: %v", err)
	}
	return set
}

// TestEnsureSessionInitializedPublishesInitialHead 覆盖新建 Session 的初始 durable 状态。
func TestEnsureSessionInitializedPublishesInitialHead(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	current := env.current()
	if !current.HasHead {
		t.Fatal("HEAD was not published")
	}
	if current.Head.Desired != (ContentRevision{}) || current.Head.Materialized != nil {
		t.Fatalf("head = %+v", current.Head)
	}
	if len(current.Desired.Rules.Rules) != 0 || len(current.Desired.Values.Values) != 0 {
		t.Fatalf("desired = %+v", current.Desired)
	}
	// revision 0 与空快照都必须真实存在：desired 组合不能在第一次 Whistle effect 时才发现引用了不存在
	// 的文件。
	if _, err := os.Stat(env.revisionPath(0)); err != nil {
		t.Fatalf("revision 0 missing: %v", err)
	}
	if _, err := os.Stat(env.snapshotPath(0)); err != nil {
		t.Fatalf("snapshot 0 missing: %v", err)
	}
	// 第二次调用是 no-op。
	before, err := os.ReadFile(env.headPath())
	if err != nil {
		t.Fatalf("read head: %v", err)
	}
	env.initialize()
	after, err := os.ReadFile(env.headPath())
	if err != nil {
		t.Fatalf("read head: %v", err)
	}
	if string(before) != string(after) {
		t.Fatalf("head changed by idempotent init: %q -> %q", before, after)
	}
}

// TestReadSessionCurrentWithoutHeadIsVirtualZero 覆盖检查点 1 旧 Session 的默认组合。
func TestReadSessionCurrentWithoutHeadIsVirtualZero(t *testing.T) {
	env := newTestEnv(t)
	current := env.current()
	if current.HasHead {
		t.Fatal("head must be reported absent")
	}
	if current.Head.Desired != (ContentRevision{}) || current.Head.Materialized != nil {
		t.Fatalf("virtual head = %+v", current.Head)
	}
	if len(current.Desired.Rules.Rules) != 0 || len(current.Desired.Values.Values) != 0 {
		t.Fatalf("virtual desired = %+v", current.Desired)
	}
}

// TestAppendSessionRulesIsContentIdempotent 覆盖“内容相同不新增 revision”。
func TestAppendSessionRulesIsContentIdempotent(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	meta := RevisionMeta{Operation: OperationAdd, OperationID: testOperationID, CreatedAt: testCreatedAt}
	first, err := env.store.AppendSessionRules(env.session, ruleSet(t, "mock", "* statusCode://418"), meta, env.handle)
	if err != nil {
		t.Fatalf("AppendSessionRules: %v", err)
	}
	if !first.Changed || first.Revision.RulesRevision != 1 {
		t.Fatalf("first append = %+v", first)
	}
	second, err := env.store.AppendSessionRules(env.session, ruleSet(t, "mock", "* statusCode://418"), meta, env.handle)
	if err != nil {
		t.Fatalf("AppendSessionRules: %v", err)
	}
	if second.Changed || second.Revision != first.Revision {
		t.Fatalf("second append = %+v", second)
	}
	if _, err := os.Stat(env.revisionPath(2)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no-op append created revision 2: %v", err)
	}
	current := env.current()
	if current.Head.Desired.RulesRevision != 1 || current.Head.Materialized != nil {
		t.Fatalf("head = %+v", current.Head)
	}
	if got := len(current.Desired.Rules.Rules); got != 1 {
		t.Fatalf("desired rules = %d", got)
	}
}

// TestAppendSessionRulesRecoversExactOrphan 覆盖“发布 HEAD 前崩溃只留下精确 orphan”。
func TestAppendSessionRulesRecoversExactOrphan(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	content := ruleSet(t, "mock", "* statusCode://418")
	// 模拟崩溃：revision 1 已落盘但 HEAD 仍指向 0。
	if _, err := env.store.CreateRuleRevision(Scope{sessionID: env.session}, RevisionInput{
		Revision:    1,
		Rules:       content,
		Operation:   OperationAdd,
		OperationID: testOperationID,
		CreatedAt:   testCreatedAt,
	}, env.handle); err != nil {
		t.Fatalf("CreateRuleRevision: %v", err)
	}
	result, err := env.store.AppendSessionRules(env.session, content,
		RevisionMeta{Operation: OperationAdd, OperationID: testOperationID, CreatedAt: testCreatedAt}, env.handle)
	if err != nil {
		t.Fatalf("AppendSessionRules: %v", err)
	}
	if !result.Changed || result.Revision.RulesRevision != 1 {
		t.Fatalf("append = %+v", result)
	}
	if _, err := os.Stat(env.revisionPath(2)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("append created a second revision: %v", err)
	}
}

// TestAppendSessionRulesRejectsMismatchedOrphan 覆盖“同一编号对应另一份内容”必须 fail closed。
func TestAppendSessionRulesRejectsMismatchedOrphan(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	if _, err := env.store.CreateRuleRevision(Scope{sessionID: env.session}, RevisionInput{
		Revision:    1,
		Rules:       ruleSet(t, "other", "* statusCode://500"),
		Operation:   OperationAdd,
		OperationID: testOperationID,
		CreatedAt:   testCreatedAt,
	}, env.handle); err != nil {
		t.Fatalf("CreateRuleRevision: %v", err)
	}
	_, err := env.store.AppendSessionRules(env.session, ruleSet(t, "mock", "* statusCode://418"),
		RevisionMeta{Operation: OperationAdd, OperationID: testOperationID, CreatedAt: testCreatedAt}, env.handle)
	if err == nil {
		t.Fatal("mismatched orphan was accepted")
	}
	assertCode(t, err, CodeCanonicalStateInvalid)
}

// TestPublishHeadRetiresOnlyUnreferencedSnapshots 覆盖值快照退休与精确清理。
func TestPublishHeadRetiresOnlyUnreferencedSnapshots(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	// snapshot1：只被 desired 引用（materialized 仍为 nil）。
	first, err := env.store.AppendSessionValues(env.session, valueSet(t, "a.txt", "one"), valueMeta(), env.handle)
	if err != nil {
		t.Fatalf("AppendSessionValues: %v", err)
	}
	if !first.Changed || first.Revision.ValuesRevision != 1 {
		t.Fatalf("append = %+v", first)
	}
	current := env.current()
	head := current.Head
	head.Materialized = &head.Desired
	if err := env.store.PublishSessionHead(env.session, head, env.handle); err != nil {
		t.Fatalf("PublishSessionHead: %v", err)
	}
	// snapshot2：desired 推进到 2，materialized 仍引用 1，因此 1 必须保留。
	second, err := env.store.AppendSessionValues(env.session, valueSet(t, "a.txt", "two"), valueMeta(), env.handle)
	if err != nil {
		t.Fatalf("AppendSessionValues: %v", err)
	}
	if second.Revision.ValuesRevision != 2 {
		t.Fatalf("append = %+v", second)
	}
	if _, err := os.Stat(env.snapshotPath(1)); err != nil {
		t.Fatalf("materialized snapshot 1 must be kept: %v", err)
	}
	current = env.current()
	head = current.Head
	head.Materialized = &head.Desired
	if err := env.store.PublishSessionHead(env.session, head, env.handle); err != nil {
		t.Fatalf("PublishSessionHead: %v", err)
	}
	for _, revision := range []int{0, 1} {
		if _, err := os.Stat(env.snapshotPath(revision)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("snapshot %d should have been retired: %v", revision, err)
		}
	}
	if _, err := os.Stat(env.snapshotPath(2)); err != nil {
		t.Fatalf("snapshot 2 must exist: %v", err)
	}
	final := env.current()
	if len(final.Head.ValueCleanupPending) != 0 {
		t.Fatalf("cleanup marker was not cleared: %+v", final.Head.ValueCleanupPending)
	}
	if names := valueNames(final.Desired.Values); len(names) != 1 || names[0] != "a.txt" {
		t.Fatalf("desired values = %v", names)
	}
}

// TestPublishHeadRetriesExactCleanupObligation 覆盖“删除义务先落盘，再逐项删除”的崩溃重试。
func TestPublishHeadRetriesExactCleanupObligation(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	// desired 推进到 3，materialized 停在 1：snapshot 0 已退休，snapshot 1 仍被 materialized 引用。
	for index, content := range []string{"one", "two", "three"} {
		if _, err := env.store.AppendSessionValues(env.session, valueSet(t, "a.txt", content), valueMeta(), env.handle); err != nil {
			t.Fatalf("AppendSessionValues: %v", err)
		}
		if index == 0 {
			current := env.current()
			head := current.Head
			head.Materialized = &head.Desired
			if err := env.store.PublishSessionHead(env.session, head, env.handle); err != nil {
				t.Fatalf("PublishSessionHead: %v", err)
			}
		}
	}
	// 模拟“上次崩溃”：HEAD 已带删除义务 [2]，但文件还没删。
	current := env.current()
	if current.Head.Desired.ValuesRevision != 3 || current.Head.Materialized == nil ||
		current.Head.Materialized.ValuesRevision != 1 {
		t.Fatalf("head = %+v", current.Head)
	}
	head := current.Head
	head.ValueCleanupPending = []int{2}
	paths, err := env.store.pathsFor(Scope{sessionID: env.session})
	if err != nil {
		t.Fatalf("pathsFor: %v", err)
	}
	document, err := encodeSessionHead(head)
	if err != nil {
		t.Fatalf("encodeSessionHead: %v", err)
	}
	if err := storage.AtomicWritePrivateFile(paths.headFile, document); err != nil {
		t.Fatalf("write head: %v", err)
	}
	head = env.current().Head
	head.Materialized = &head.Desired
	if err := env.store.PublishSessionHead(env.session, head, env.handle); err != nil {
		t.Fatalf("PublishSessionHead: %v", err)
	}
	for _, revision := range []int{1, 2} {
		if _, err := os.Stat(env.snapshotPath(revision)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("snapshot %d should have been retired: %v", revision, err)
		}
	}
	if _, err := os.Stat(env.snapshotPath(3)); err != nil {
		t.Fatalf("snapshot 3 must exist: %v", err)
	}
	final := env.current()
	if len(final.Head.ValueCleanupPending) != 0 {
		t.Fatalf("cleanup marker was not cleared: %+v", final.Head.ValueCleanupPending)
	}
}

// TestFirstMutationOnLegacySessionPublishesHead 覆盖检查点 1 旧 Session 的“第一次修改才写 HEAD”。
func TestFirstMutationOnLegacySessionPublishesHead(t *testing.T) {
	env := newTestEnv(t)
	if env.current().HasHead {
		t.Fatal("fixture already has a HEAD")
	}
	result, err := env.store.AppendSessionRules(env.session, ruleSet(t, "mock", "* statusCode://418"),
		valueMeta(), env.handle)
	if err != nil {
		t.Fatalf("AppendSessionRules: %v", err)
	}
	if !result.Changed || result.Revision.RulesRevision != 1 || result.Revision.ValuesRevision != 0 {
		t.Fatalf("append = %+v", result)
	}
	current := env.current()
	if !current.HasHead || current.Head.Materialized != nil {
		t.Fatalf("head = %+v", current.Head)
	}
	// revision 0 与空快照 0 必须已经存在：否则新 revision 引用了不存在的基线。
	if _, err := os.Stat(env.revisionPath(0)); err != nil {
		t.Fatalf("revision 0 missing: %v", err)
	}
	if _, err := os.Stat(env.snapshotPath(0)); err != nil {
		t.Fatalf("snapshot 0 missing: %v", err)
	}
}

// TestBrokenHeadFailsClosed 覆盖 schema/交叉引用损坏。
func TestBrokenHeadFailsClosed(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"unknown-schema", `{"schemaVersion":1,"desired":{"rulesRevision":0,"valuesRevision":0},"materialized":null}` + "\n"},
		{"materialized-ahead", `{"schemaVersion":2,"desired":{"rulesRevision":0,"valuesRevision":0},` +
			`"materialized":{"rulesRevision":1,"valuesRevision":0}}` + "\n"},
		{"missing-revision", `{"schemaVersion":2,"desired":{"rulesRevision":9,"valuesRevision":0},` +
			`"materialized":null}` + "\n"},
		{"unknown-field", `{"schemaVersion":2,"desired":{"rulesRevision":0,"valuesRevision":0},` +
			`"materialized":null,"extra":true}` + "\n"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			env := newTestEnv(t)
			env.initialize()
			if err := os.WriteFile(env.headPath(), []byte(testCase.body), storage.PrivateFileMode); err != nil {
				t.Fatalf("write head: %v", err)
			}
			if _, err := env.store.ReadSessionCurrent(env.session); err == nil {
				t.Fatal("corrupt head was accepted")
			}
		})
	}
}

// TestStoreRejectsSymlinkedHead 覆盖 reader 拒绝符号链接。
func TestStoreRejectsSymlinkedHead(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	head := env.headPath()
	target := filepath.Join(t.TempDir(), "elsewhere.json")
	if err := os.WriteFile(target, []byte("{}\n"), storage.PrivateFileMode); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Remove(head); err != nil {
		t.Fatalf("remove head: %v", err)
	}
	if err := os.Symlink(target, head); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := env.store.ReadSessionCurrent(env.session); err == nil {
		t.Fatal("symlinked head was followed")
	}
}

// TestStoreWritesRequireSessionLock 覆盖写前锁复核。
func TestStoreWritesRequireSessionLock(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	env.locks.err = protocol.NewError(protocol.CategoryOperational, lock.CodeLockLost,
		"lock lost", protocol.Object{})
	if _, err := env.store.AppendSessionRules(env.session, ruleSet(t, "mock", "* statusCode://418"),
		RevisionMeta{Operation: OperationAdd, OperationID: testOperationID, CreatedAt: testCreatedAt},
		env.handle); err == nil {
		t.Fatal("append succeeded without the lock")
	}
	wrong := &lock.Handle{Resource: storage.SessionNameLockResource("other"), OperationID: testOperationID}
	if _, err := env.store.AppendSessionValues(env.session, valueSet(t, "a.txt", "one"), valueMeta(), wrong); err == nil {
		t.Fatal("append succeeded with a foreign lock handle")
	}
}

// TestRemoveSessionConfigOnlyRemovesKnownDirectories 覆盖配置删除的 basename 判定。
func TestRemoveSessionConfigOnlyRemovesKnownDirectories(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	sessionDirectory := filepath.Join(env.paths.SessionsRoot(), env.session)
	unknown := filepath.Join(sessionDirectory, "diagnostics")
	if err := os.Mkdir(unknown, storage.PrivateDirectoryMode); err != nil {
		t.Fatalf("mkdir unknown: %v", err)
	}
	result, err := RemoveSessionConfig(env.paths, env.session)
	if err != nil {
		t.Fatalf("RemoveSessionConfig: %v", err)
	}
	if !result.Removed || !result.Present {
		t.Fatalf("removal = %+v", result)
	}
	for _, base := range SessionConfigDirectoryNames() {
		if _, err := os.Stat(filepath.Join(sessionDirectory, base)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s should have been removed: %v", base, err)
		}
	}
	if _, err := os.Stat(unknown); err != nil {
		t.Fatalf("unknown content must be preserved: %v", err)
	}
	// 再次调用是幂等的 absent。
	again, err := RemoveSessionConfig(env.paths, env.session)
	if err != nil {
		t.Fatalf("RemoveSessionConfig: %v", err)
	}
	if again.Removed {
		t.Fatalf("second removal = %+v", again)
	}
}

// TestRemoveSessionConfigRejectsSymlink 覆盖配置子树里的符号链接。
func TestRemoveSessionConfigRejectsSymlink(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	sessionDirectory := filepath.Join(env.paths.SessionsRoot(), env.session)
	target := filepath.Join(t.TempDir(), "victim")
	if err := os.Mkdir(target, storage.PrivateDirectoryMode); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(sessionDirectory, "records")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := RemoveSessionConfig(env.paths, env.session); err == nil {
		t.Fatal("symlinked config directory was removed")
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("symlink target must be untouched: %v", err)
	}
}

// TestRecordDefinitionRoundTrip 覆盖 record.json 与 Record Rule HEAD 的读写。
func TestRecordDefinitionRoundTrip(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	if err := storage.EnsurePrivateChildDirectory(filepath.Join(env.paths.SessionsRoot(), env.session)); err != nil {
		t.Fatalf("ensure session dir: %v", err)
	}
	definition, err := env.store.CreateRecordDefinition(env.session, "login", testOperationID, testCreatedAt, env.handle)
	if err != nil {
		t.Fatalf("CreateRecordDefinition: %v", err)
	}
	if definition.RoundCount != 0 || definition.NextSequence != 1 || definition.LastRoundID != nil {
		t.Fatalf("definition = %+v", definition)
	}
	read, err := env.store.ReadRecordDefinition(env.session, "login")
	if err != nil || read == nil {
		t.Fatalf("ReadRecordDefinition = %+v, %v", read, err)
	}
	if read.Name != "login" || read.SessionID != env.session {
		t.Fatalf("definition = %+v", read)
	}
	current, err := env.store.ReadRecordCurrent(env.session, "login")
	if err != nil || current == nil {
		t.Fatalf("ReadRecordCurrent = %+v, %v", current, err)
	}
	if current.Head.ActiveRound != nil || current.Head.Desired != (ContentRevision{}) {
		t.Fatalf("record head = %+v", current.Head)
	}
	// 重复创建同名 Record 必须冲突，不能覆盖已有定义。
	if _, err := env.store.CreateRecordDefinition(env.session, "login", testOperationID, testCreatedAt, env.handle); err == nil {
		t.Fatal("duplicate record definition was accepted")
	}
}

// assertCode 断言错误携带稳定 code。
func assertCode(t *testing.T, err error, code string) {
	t.Helper()
	typed := protocol.FromError(err)
	if typed == nil || typed.Code != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}

// createRecord 在测试环境里创建一个 Record 定义。
func (e *testEnv) createRecord(name string) *RecordDefinition {
	e.t.Helper()
	definition, err := e.store.CreateRecordDefinition(e.session, name, testOperationID, testCreatedAt, e.handle)
	if err != nil {
		e.t.Fatalf("CreateRecordDefinition(%s): %v", name, err)
	}
	return definition
}

// recordHeadPath 返回 Record Rule HEAD 路径。
func (e *testEnv) recordHeadPath(recordName string) string {
	e.t.Helper()
	paths, err := e.store.pathsFor(Scope{sessionID: e.session, recordName: recordName})
	if err != nil {
		e.t.Fatalf("pathsFor: %v", err)
	}
	return paths.headFile
}

// TestRecordSnapshotRequiresStableDirectoryIdentity 覆盖 RECORD_CHANGED 的两次 lstat 判据。
func TestRecordSnapshotRequiresStableDirectoryIdentity(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	env.createRecord("login")
	layout, err := env.store.recordPaths(env.session, "login")
	if err != nil {
		t.Fatalf("recordPaths: %v", err)
	}
	// 在两次 lstat 之间把目录换掉并重建同名目录：只有 dev/ino 判据能发现这次替换。
	moved := layout.ownerDirectory + "-old"
	env.store.beforeRecordIdentityRecheck = func(string, string) {
		env.store.beforeRecordIdentityRecheck = nil
		if err := os.Rename(layout.ownerDirectory, moved); err != nil {
			t.Fatalf("rename record directory: %v", err)
		}
		if err := storage.EnsurePrivateChildDirectory(layout.ownerDirectory); err != nil {
			t.Fatalf("recreate record directory: %v", err)
		}
	}
	if _, err := env.store.ReadRecordSnapshot(env.session, "login"); err == nil {
		t.Fatal("a replaced Record directory was accepted as a stable snapshot")
	} else {
		assertCode(t, err, CodeRecordChanged)
	}
	// 把原目录放回原处：稳定窗口恢复后必须能读到完整视图。
	if err := os.Remove(layout.ownerDirectory); err != nil {
		t.Fatalf("remove replacement directory: %v", err)
	}
	if err := os.Rename(moved, layout.ownerDirectory); err != nil {
		t.Fatalf("restore record directory: %v", err)
	}
	snapshot, err := env.store.ReadRecordSnapshot(env.session, "login")
	if err != nil || snapshot == nil {
		t.Fatalf("ReadRecordSnapshot = %+v, %v", snapshot, err)
	}
	if snapshot.Definition.Name != "login" || snapshot.Current.Head.ActiveRound != nil {
		t.Fatalf("snapshot = %+v", snapshot)
	}
}

// TestReadRecordSnapshotMissingRecordIsNil 覆盖“Record 不存在不是损坏”。
func TestReadRecordSnapshotMissingRecordIsNil(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	snapshot, err := env.store.ReadRecordSnapshot(env.session, "login")
	if err != nil || snapshot != nil {
		t.Fatalf("ReadRecordSnapshot = %+v, %v", snapshot, err)
	}
}

// TestListRecordNamesSortsAndSkipsQuarantine 覆盖 Record 枚举的排序与 quarantine 忽略规则。
func TestListRecordNamesSortsAndSkipsQuarantine(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	env.createRecord("login")
	env.createRecord("checkout")
	layout, err := env.store.recordPaths(env.session, "login")
	if err != nil {
		t.Fatalf("recordPaths: %v", err)
	}
	recordsDirectory := filepath.Dir(layout.ownerDirectory)
	if err := storage.EnsurePrivateChildDirectory(filepath.Join(recordsDirectory, ".remove-deadbeef")); err != nil {
		t.Fatalf("create quarantine directory: %v", err)
	}
	names, err := env.store.ListRecordNames(env.session)
	if err != nil {
		t.Fatalf("ListRecordNames: %v", err)
	}
	if len(names) != 2 || names[0] != "checkout" || names[1] != "login" {
		t.Fatalf("names = %v", names)
	}
	// 不合文法的条目说明有外部写者，不能静默跳过。
	if err := storage.EnsurePrivateChildDirectory(filepath.Join(recordsDirectory, "Not-A-Name")); err != nil {
		t.Fatalf("create unknown directory: %v", err)
	}
	if _, err := env.store.ListRecordNames(env.session); err == nil {
		t.Fatal("unknown Record directory name was silently ignored")
	} else {
		assertCode(t, err, CodeCanonicalStateInvalid)
	}
}

// TestAppendRecordRulesIsContentIdempotent 覆盖 Record scope 的内容幂等与 revision 推进。
func TestAppendRecordRulesIsContentIdempotent(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	env.createRecord("login")
	meta := RevisionMeta{Operation: OperationAdd, OperationID: testOperationID, CreatedAt: testCreatedAt}
	result, err := env.store.AppendRecordRules(env.session, "login", ruleSet(t, "ppe", "*/api/*"), meta, env.handle)
	if err != nil {
		t.Fatalf("AppendRecordRules: %v", err)
	}
	if !result.Changed || result.Revision.RulesRevision != 1 {
		t.Fatalf("result = %+v", result)
	}
	again, err := env.store.AppendRecordRules(env.session, "login", ruleSet(t, "ppe", "*/api/*"), meta, env.handle)
	if err != nil {
		t.Fatalf("AppendRecordRules again: %v", err)
	}
	if again.Changed || again.Revision.RulesRevision != 1 {
		t.Fatalf("same content produced a revision: %+v", again)
	}
	current, err := env.store.ReadRecordCurrent(env.session, "login")
	if err != nil || current == nil {
		t.Fatalf("ReadRecordCurrent = %+v, %v", current, err)
	}
	if current.Head.Desired.RulesRevision != 1 || len(current.Desired.Rules.Rules) != 1 {
		t.Fatalf("head = %+v", current.Head)
	}
	// Record 不存在时不能静默成功。
	if _, err := env.store.AppendRecordRules(env.session, "missing", ruleSet(t, "ppe", "x"), meta, env.handle); err == nil {
		t.Fatal("mutation on a missing Record was accepted")
	} else {
		assertCode(t, err, CodeRecordNotFound)
	}
}

// TestAppendRecordValuesPreservesActiveRoundFacts 覆盖 Value mutation 不改写 Round 事实。
func TestAppendRecordValuesPreservesActiveRoundFacts(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	env.createRecord("login")
	roundID := "33333333-3333-4333-8333-333333333333"
	scope, err := RecordScope(env.session, "login")
	if err != nil {
		t.Fatalf("RecordScope: %v", err)
	}
	head, err := env.store.ReadRecordCurrent(env.session, "login")
	if err != nil || head == nil {
		t.Fatalf("ReadRecordCurrent: %v", err)
	}
	materialized := head.Head.Desired
	if err := env.store.PublishRecordHead(env.session, "login", RecordHead{
		SchemaVersion: SchemaVersion,
		Desired:       head.Head.Desired,
		ActiveRound:   &RecordActiveRound{RoundID: roundID, Materialized: &materialized},
	}, env.handle); err != nil {
		t.Fatalf("PublishRecordHead: %v", err)
	}
	meta := RevisionMeta{Operation: OperationAdd, OperationID: testOperationID, CreatedAt: testCreatedAt}
	if _, err := env.store.AppendRecordValues(env.session, "login", valueSet(t, "flags", "on"), meta, env.handle); err != nil {
		t.Fatalf("AppendRecordValues: %v", err)
	}
	updated, err := env.store.ReadRecordCurrent(env.session, "login")
	if err != nil || updated == nil {
		t.Fatalf("ReadRecordCurrent after append: %v", err)
	}
	if updated.Head.ActiveRound == nil || updated.Head.ActiveRound.RoundID != roundID {
		t.Fatalf("activeRound facts were lost: %+v", updated.Head)
	}
	if updated.Head.Desired.ValuesRevision != 1 || updated.Head.ActiveRound.Materialized == nil {
		t.Fatalf("head = %+v", updated.Head)
	}
	_ = scope
}

// TestRemoveRecordDefinitionAllowsImmediateNameReuse 覆盖 quarantine commit 与 name 复用。
func TestRemoveRecordDefinitionAllowsImmediateNameReuse(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	env.createRecord("login")
	removal, err := env.store.RemoveRecordDefinition(env.session, "login", env.handle)
	if err != nil {
		t.Fatalf("RemoveRecordDefinition: %v", err)
	}
	if !removal.Removed || !removal.QuarantineCleanupComplete {
		t.Fatalf("removal = %+v", removal)
	}
	if snapshot, err := env.store.ReadRecordSnapshot(env.session, "login"); err != nil || snapshot != nil {
		t.Fatalf("removed record is still readable: %+v, %v", snapshot, err)
	}
	// name 立即可复用，且不保留 tombstone。
	env.createRecord("login")
	if names, err := env.store.ListRecordNames(env.session); err != nil || len(names) != 1 {
		t.Fatalf("names = %v, %v", names, err)
	}
	// 删除不存在的 Record 是 absent，不是失败。
	absent, err := env.store.RemoveRecordDefinition(env.session, "checkout", env.handle)
	if err != nil || absent.Removed {
		t.Fatalf("absent removal = %+v, %v", absent, err)
	}
}

// TestRemoveRecordDefinitionReportsIncompleteQuarantineCleanup 覆盖“已提交但清理未完成”。
func TestRemoveRecordDefinitionReportsIncompleteQuarantineCleanup(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	env.createRecord("login")
	paths, err := env.store.pathsFor(Scope{sessionID: env.session, recordName: "login"})
	if err != nil {
		t.Fatalf("pathsFor: %v", err)
	}
	// 子树里出现符号链接时 quarantine 清理必须停下（删除本身仍然已提交）。
	if err := os.Symlink(filepath.Join(env.paths.Root(), "elsewhere"),
		filepath.Join(paths.revisionsDir, "0.json.link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	removal, err := env.store.RemoveRecordDefinition(env.session, "login", env.handle)
	if err != nil {
		t.Fatalf("RemoveRecordDefinition: %v", err)
	}
	if !removal.Removed || removal.QuarantineCleanupComplete {
		t.Fatalf("removal = %+v", removal)
	}
}

// TestRecordReadsRejectSymlinkedRecordsDirectory 覆盖祖先目录链被替换成链接的情形。
//
// dev/ino 复核只比较最终目录项，祖先被换成符号链接时按路径读取会落到别人目录里，因此必须在到达
// Record 目录之前逐级拒绝。
func TestRecordReadsRejectSymlinkedRecordsDirectory(t *testing.T) {
	env := newTestEnv(t)
	env.initialize()
	env.createRecord("login")
	sessionDirectory, err := env.store.sessionDirectory(env.session)
	if err != nil {
		t.Fatalf("sessionDirectory: %v", err)
	}
	recordsDirectory := filepath.Join(sessionDirectory, recordsDirectoryName)
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Rename(recordsDirectory, elsewhere); err != nil {
		t.Fatalf("move records directory: %v", err)
	}
	if err := os.Symlink(elsewhere, recordsDirectory); err != nil {
		t.Fatalf("symlink records directory: %v", err)
	}
	if _, err := env.store.ReadRecordSnapshot(env.session, "login"); err == nil {
		t.Fatal("a symlinked records directory was accepted")
	} else {
		assertCode(t, err, CodeStateIOFailed)
	}
	if _, err := env.store.ReadRecordDefinition(env.session, "login"); err == nil {
		t.Fatal("a symlinked records directory was accepted by the definition reader")
	}
	if _, err := env.store.RemoveRecordDefinition(env.session, "login", env.handle); err == nil {
		t.Fatal("a symlinked records directory was accepted by the remover")
	}
	// 真实的定义目录必须还在链接目标里（删除没有穿透链接）。
	if snapshot, err := os.Lstat(filepath.Join(elsewhere, "login")); err != nil || !snapshot.IsDir() {
		t.Fatalf("record directory was touched: %v, %v", snapshot, err)
	}
}
